//go:build rupa

package addons

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"log/slog"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"

	"whatsbot-go/internal/core"
	"whatsbot-go/internal/store"
)

type Rupa struct{}

func init() {
	core.Register(Rupa{})
	core.RegisterBackground("rupa", rupaInit)
}

func (Rupa) Commands() []string { return []string{"rupa"} }
func (Rupa) IsHeavy() bool      { return false }

type rupaPending struct {
	Chat     types.JID
	Sender   types.JID
	Lines    []string
	RawText  string
	Forced   bool
	Explicit bool
	Reaction string
	Timer    *time.Timer
}

// rupaJob es una unidad de trabajo por chat. El handler de whatsmeow solo crea
// jobs ligeros; descargas, visión, transcripción, S1 y S2 los ejecuta un worker.
type rupaJob struct {
	Ctx       *core.Context
	Forced    bool
	Enabled   bool
	IsStatus  bool
	StatusDB  *sql.DB
	StatusMsg *events.Message
	Respond   bool
	Pending   *rupaPending
}

type rupaChatQueue struct {
	jobs   []*rupaJob
	active bool
	last   time.Time
}

const (
	rupaQueueDefaultMaxChats = 200
	rupaQueueDefaultMaxDepth = 8
	rupaQueueDefaultWorkers  = 2
	rupaQueueIdleTTL         = 10 * time.Minute
	rupaQueueMaxWorkersLimit = 8
)

type rupaQueueManager struct {
	mu       sync.Mutex
	cond     *sync.Cond
	queues   map[string]*rupaChatQueue
	closed   bool
	maxChats int
	maxDepth int
	workers  int
	idleTTL  time.Duration
	sem      chan struct{}
	semCap   int
	done     chan struct{}
	wg       sync.WaitGroup
}

var (
	rupaMu        sync.Mutex
	rupaPendingM  = map[string]*rupaPending{}
	rupaHandlers  = []uint32{}
	rupaClient    *whatsmeow.Client
	rupaStore     *store.Store
	rupaStoreDB   *sql.DB
	rupaHeartbeat = 15 * time.Minute
	rupaRuns      = map[string]context.CancelFunc{}
	rupaRunIDs    = map[string]uint64{}
	rupaRunSeq    uint64
	rupaQueue     *rupaQueueManager
	rupaQueueMu   sync.Mutex
	rupaQueueCfg  = struct {
		MaxChats int
		MaxDepth int
		Workers  int
		IdleTTL  time.Duration
	}{rupaQueueDefaultMaxChats, rupaQueueDefaultMaxDepth, rupaQueueDefaultWorkers, rupaQueueIdleTTL}
	rupaRunJobFn func(*rupaJob)
)

var rupaHeavySem = make(chan struct{}, 1)

var (
	rupaNow          = time.Now
	rupaStartupGrace = 20 * time.Second
	rupaStartupMu    sync.Mutex
	rupaIgnoreBefore time.Time
)

// rupaArmStartupGrace descarta los mensajes en cola que WhatsApp entrega al
// conectar durante unos segundos, para no responder backlog antiguo al
// arrancar. Los comandos explícitos (.rupa) no pasan por este filtro.
func rupaArmStartupGrace() {
	rupaStartupMu.Lock()
	rupaIgnoreBefore = rupaNow().Add(rupaStartupGrace)
	rupaStartupMu.Unlock()
}

func rupaInStartupGrace() bool {
	rupaStartupMu.Lock()
	defer rupaStartupMu.Unlock()
	return !rupaIgnoreBefore.IsZero() && rupaNow().Before(rupaIgnoreBefore)
}

func rupaClearStartupGrace() {
	rupaStartupMu.Lock()
	rupaIgnoreBefore = time.Time{}
	rupaStartupMu.Unlock()
}

func rupaHeavyAcquire() func() {
	select {
	case rupaHeavySem <- struct{}{}:
	default:
		rupaHeavySem <- struct{}{}
	}
	return func() { <-rupaHeavySem }
}

func rupaRunJob(job *rupaJob) {
	if job == nil {
		return
	}
	if job.IsStatus {
		if job.StatusDB != nil && job.StatusMsg != nil && rupaSetting(job.StatusDB, "status", false) {
			rupaObserveStatus(job.StatusDB, job.StatusMsg)
		}
		return
	}
	if job.Respond {
		if job.Ctx == nil || job.Pending == nil {
			return
		}
		if !rupaPendingAllowed(rupaCurrentDB(), job.Pending) {
			return
		}
		func() {
			release := rupaHeavyAcquire()
			defer release()
			rupaRespond(job.Ctx, job.Pending)
		}()
		return
	}
	if job.Ctx == nil || job.Ctx.Message == nil {
		return
	}
	db := rupaCurrentDB()
	if db == nil {
		return
	}
	msg := job.Ctx.Message
	// En DMs la única fuente de verdad es dms=true: ni menciones ni citas
	// pueden reactivar Rupa con dms=0. En grupos deshabilitados la mención
	// sigue forzando la respuesta.
	if !rupaChatAllowed(db, msg.Info.Chat) {
		if !(wagoIsGroupJID(msg.Info.Chat) && job.Forced) {
			return
		}
	}
	download := func(m *waE2E.Message) ([]byte, error) { return rupaDownloadSubFn(job.Ctx, m) }
	line, stickerBytes := rupaBuildLine(job.Ctx, msg, download)
	if strings.TrimSpace(line) == "" {
		return
	}
	if stickerBytes != nil && job.Enabled {
		rupaCacheStickerCandidate(msg.Info.Chat.String(), stickerBytes)
		rupaMaybeSteal(job.Ctx, db, msg)
	}
	rupaEnqueue(job.Ctx, line, job.Forced, strings.TrimSpace(core.ExtractText(rupaUnwrapMessage(msg.Message))))
}

var (
	rupaJobMu          sync.Mutex
	rupaJobCurrentChat string
)

func rupaQueueWorkers() int {
	workers := rupaQueueCfg.Workers
	if raw := strings.TrimSpace(os.Getenv("RUPA_QUEUE_WORKERS")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			workers = n
		}
	}
	if workers < 1 {
		workers = 1
	}
	if workers > rupaQueueMaxWorkersLimit {
		workers = rupaQueueMaxWorkersLimit
	}
	return workers
}

func rupaQueueMaxChats() int {
	if raw := strings.TrimSpace(os.Getenv("RUPA_QUEUE_MAX_CHATS")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			return n
		}
	}
	return rupaQueueCfg.MaxChats
}

func rupaQueueMaxDepth() int {
	if raw := strings.TrimSpace(os.Getenv("RUPA_QUEUE_MAX_DEPTH")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			return n
		}
	}
	return rupaQueueCfg.MaxDepth
}

func rupaGetQueue() *rupaQueueManager {
	if rupaRunJobFn == nil {
		rupaRunJobFn = rupaRunJob
	}
	rupaQueueMu.Lock()
	defer rupaQueueMu.Unlock()
	if rupaQueue == nil || rupaQueue.closed {
		q := &rupaQueueManager{
			queues:   map[string]*rupaChatQueue{},
			maxChats: rupaQueueMaxChats(),
			maxDepth: rupaQueueMaxDepth(),
			workers:  rupaQueueWorkers(),
			idleTTL:  rupaQueueCfg.IdleTTL,
			semCap:   rupaQueueWorkers(),
			done:     make(chan struct{}),
		}
		q.cond = sync.NewCond(&q.mu)
		q.sem = make(chan struct{}, q.semCap)
		q.wg.Add(q.workers)
		for i := 0; i < q.workers; i++ {
			go q.worker()
		}
		rupaQueue = q
	}
	return rupaQueue
}

func rupaResetQueue() {
	rupaQueueMu.Lock()
	old := rupaQueue
	rupaQueue = nil
	rupaQueueMu.Unlock()
	if old != nil {
		old.shutdown()
	}
}

func (q *rupaQueueManager) shutdown() {
	q.mu.Lock()
	if q.closed {
		q.mu.Unlock()
		return
	}
	q.closed = true
	q.queues = map[string]*rupaChatQueue{}
	q.cond.Broadcast()
	q.mu.Unlock()
	close(q.done)
	q.wg.Wait()
}

func (q *rupaQueueManager) nextLocked() (*rupaJob, string) {
	for {
		if q.closed {
			return nil, ""
		}
		best := ""
		var bestQueue *rupaChatQueue
		for chat, cq := range q.queues {
			if cq.active || len(cq.jobs) == 0 {
				continue
			}
			if bestQueue == nil || cq.last.Before(bestQueue.last) {
				best, bestQueue = chat, cq
			}
		}
		if bestQueue != nil {
			job := bestQueue.jobs[0]
			bestQueue.jobs = bestQueue.jobs[1:]
			bestQueue.active = true
			bestQueue.last = time.Now()
			return job, best
		}
		q.cond.Wait()
	}
}

func (q *rupaQueueManager) worker() {
	defer q.wg.Done()
	for {
		q.mu.Lock()
		job, chat := q.nextLocked()
		q.mu.Unlock()
		if job == nil {
			return
		}
		select {
		case q.sem <- struct{}{}:
		case <-q.done:
			q.finish(chat)
			return
		}
		func() {
			defer func() {
				<-q.sem
				if r := recover(); r != nil {
					slog.Error("❌ [rupa] panic en worker", "error", r)
				}
				q.finish(chat)
			}()
			q.runJob(job)
		}()
	}
}

func (q *rupaQueueManager) runJob(job *rupaJob) {
	rupaQueueMu.Lock()
	fn := rupaRunJobFn
	rupaQueueMu.Unlock()
	if fn == nil {
		fn = rupaRunJob
	}
	fn(job)
}

func (q *rupaQueueManager) finish(chat string) {
	q.mu.Lock()
	if cq := q.queues[chat]; cq != nil {
		cq.active = false
		cq.last = time.Now()
	}
	q.cond.Broadcast()
	q.mu.Unlock()
}

func (q *rupaQueueManager) dropDMQueues() {
	q.mu.Lock()
	for chat, cq := range q.queues {
		if !rupaIsDMChatString(chat) {
			continue
		}
		if !cq.active {
			delete(q.queues, chat)
		} else {
			cq.jobs = nil
		}
	}
	q.mu.Unlock()
}

// dropChat descarta trabajos en cola de un chat; si hay uno activo, su
// contexto de ejecución se cancela aparte con rupaCancelChat.
func (q *rupaQueueManager) dropChat(chat string) {
	q.mu.Lock()
	if cq := q.queues[chat]; cq != nil {
		if !cq.active {
			delete(q.queues, chat)
		} else {
			cq.jobs = nil
		}
	}
	q.mu.Unlock()
}

// enqueue intenta añadir un job sin bloquear el event loop.
func rupaJobChat(job *rupaJob) string {
	if job == nil {
		return ""
	}
	if job.Ctx != nil && job.Ctx.Message != nil {
		return rupaNormalizeChatJIDString(job.Ctx.Message.Info.Chat.String())
	}
	if job.Pending != nil {
		return rupaNormalizeChatJIDString(job.Pending.Chat.String())
	}
	if job.StatusMsg != nil {
		return rupaNormalizeChatJIDString(job.StatusMsg.Info.Chat.String())
	}
	return ""
}

func (q *rupaQueueManager) enqueue(job *rupaJob) bool {
	if job == nil {
		return false
	}
	chat := rupaJobChat(job)
	if chat == "" {
		slog.Warn("rupa: job descartado", "motivo", "chat vacío")
		return false
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed {
		slog.Warn("rupa: job descartado", "motivo", "cola cerrada", "chat", chat)
		return false
	}
	cq := q.queues[chat]
	if cq == nil {
		if len(q.queues) >= q.maxChats {
			q.sweepIdleLocked(time.Now(), 0)
		}
		if len(q.queues) >= q.maxChats {
			slog.Warn("rupa: job descartado", "motivo", "máximo de colas activas", "chat", chat)
			return false
		}
		cq = &rupaChatQueue{last: time.Now()}
		q.queues[chat] = cq
	}
	if len(cq.jobs) >= q.maxDepth {
		slog.Warn("rupa: job descartado", "motivo", "cola del chat llena", "chat", chat, "profundidad", len(cq.jobs))
		cq.last = time.Now()
		return false
	}
	cq.jobs = append(cq.jobs, job)
	cq.last = time.Now()
	q.cond.Signal()
	return true
}

func (q *rupaQueueManager) sweepLocked(now time.Time, ttl time.Duration) {
	for chat, cq := range q.queues {
		if cq.active || len(cq.jobs) > 0 {
			continue
		}
		if ttl == 0 || now.Sub(cq.last) > ttl {
			delete(q.queues, chat)
		}
	}
}

func (q *rupaQueueManager) sweepIdleLocked(now time.Time, ttl time.Duration) {
	q.sweepLocked(now, ttl)
}

func (q *rupaQueueManager) sweep(now time.Time) {
	q.mu.Lock()
	q.sweepLocked(now, q.idleTTL)
	q.mu.Unlock()
}

func (q *rupaQueueManager) stats() (queues int, pending int) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for _, cq := range q.queues {
		pending += len(cq.jobs)
	}
	return len(q.queues), pending
}

// waitIdle espera a que no haya jobs pendientes ni colas activas.
func (q *rupaQueueManager) waitIdle(timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		q.mu.Lock()
		n := len(q.queues)
		busy := false
		for _, cq := range q.queues {
			if cq.active || len(cq.jobs) > 0 {
				busy = true
				break
			}
		}
		q.mu.Unlock()
		if n == 0 || !busy {
			return true
		}
		time.Sleep(2 * time.Millisecond)
	}
	return false
}

func rupaWaitQueueIdle(timeout time.Duration) bool {
	rupaQueueMu.Lock()
	q := rupaQueue
	rupaQueueMu.Unlock()
	if q == nil {
		return true
	}
	return q.waitIdle(timeout)
}

func rupaInit(client *whatsmeow.Client, st *store.Store) error {
	rupaEnsureConfig()
	db, err := rupaOpenDB()
	if err != nil {
		return err
	}
	rupaMu.Lock()
	rupaClient = client
	rupaStoreDB = db
	rupaStore = st
	rupaMu.Unlock()
	rupaArmStartupGrace()

	go func() {
		ticker := time.NewTicker(rupaHeartbeat)
		defer ticker.Stop()
		for range ticker.C {
			func() {
				defer func() { _ = recover() }()
				db := rupaCurrentDB()
				if db != nil {
					if _, err := rupaMaintainStorage(db, false); err != nil {
						slogRupa("poda periódica", err)
					}
					rupaSweepHistory(time.Now())
					rupaProactiveSweep(time.Now())
					if q := rupaGetQueue(); q != nil {
						q.sweep(time.Now())
					}
					rupaProactiveTick(db)
				}
			}()
		}
	}()

	if client != nil {
		h := client.AddEventHandler(func(evt any) {
			func() {
				defer func() {
					if r := recover(); r != nil {
						slog.Error("❌ [rupa] panic en observer", "error", r)
					}
				}()
				rupaObserve(evt)
			}()
		})
		rupaMu.Lock()
		rupaHandlers = append(rupaHandlers, h)
		rupaMu.Unlock()
	}
	return nil
}

func rupaCurrentDB() *sql.DB {
	rupaMu.Lock()
	defer rupaMu.Unlock()
	return rupaStoreDB
}

func (Rupa) Handle(ctx *core.Context) error {
	if ctx == nil {
		return nil
	}
	rupaEnsureConfig()
	db := rupaCurrentDB()
	if db == nil {
		var err error
		db, err = rupaOpenDB()
		if err != nil {
			return ctx.React("❌")
		}
		rupaMu.Lock()
		rupaStoreDB = db
		rupaMu.Unlock()
	}

	sub := ""
	if len(ctx.Args) > 0 {
		sub = strings.ToLower(ctx.Args[0])
	}
	isGroup := wagoIsGroup(ctx)
	switch sub {
	case "on", "off":
		enabled := sub == "on"
		scope := ""
		if len(ctx.Args) > 1 {
			scope = strings.ToLower(ctx.Args[1])
		}
		switch scope {
		case "dms":
			if !rupaIsOwner(ctx) {
				return ctx.React("⛔")
			}
			_ = rupaSetSetting(db, "dms", enabled)
			if !enabled {
				rupaCancelDMs()
			}
			return ctx.SendText("✅ DMs de Rupa " + rupaOnOff(enabled) + ".")
		case "status":
			if !rupaIsOwner(ctx) {
				return ctx.React("⛔")
			}
			_ = rupaSetSetting(db, "status", enabled)
			if !enabled {
				rupaCancelChat(rupaNormalizeChatJIDString(ctx.ChatJID().String()))
			}
			return ctx.SendText("✅ Observer de estados " + rupaOnOff(enabled) + ".")
		default:
			if !isGroup || !(rupaIsOwner(ctx) || wagoSenderIsAdminOrOwner(ctx, rupaGroupInfo(ctx))) {
				return ctx.React("⛔")
			}
			_ = rupaSetChat(db, rupaNormalizeChatJIDString(ctx.ChatJID().String()), enabled)
			if !enabled {
				rupaCancelChat(rupaNormalizeChatJIDString(ctx.ChatJID().String()))
			}
			return ctx.SendText("✅ Rupa " + rupaOnOff(enabled) + " en este grupo.")
		}
	case "me":
		return rupaHandleMe(ctx, db)
	case "dedupe":
		if !rupaIsOwner(ctx) {
			return ctx.React("⛔")
		}
		apply := len(ctx.Args) > 1 && strings.ToLower(ctx.Args[1]) == "apply"
		return rupaHandleDedupe(ctx, db, apply)
	case "stats", "prune":
		if !rupaIsOwner(ctx) {
			return ctx.React("⛔")
		}
		total, err := rupaMaintainStorage(db, sub == "prune")
		if err != nil {
			return ctx.SendText("❌ " + err.Error())
		}
		return ctx.SendText(fmt.Sprintf("📊 Rupa: %.1f MB / %d MB", float64(total)/(1024*1024), rupaGetConfig().Tuning.HardLimitMB))
	}

	raw := strings.TrimSpace(strings.Join(ctx.Args, " "))
	if raw == "" {
		raw = strings.TrimSpace(ctx.RawText)
	}
	if raw == "" {
		if err := ctx.React("❓"); err != nil {
			return err
		}
		return ctx.SendText(rupaHelp(ctx))
	}
	rupaEnqueueExplicit(ctx, raw, raw)
	return nil
}

func rupaOnOff(v bool) string {
	if v {
		return "activada"
	}
	return "desactivada"
}

func rupaHelp(ctx *core.Context) string {
	p := ".rupa"
	if ctx != nil && strings.TrimSpace(ctx.Prefix+ctx.Command) != "" {
		p = strings.TrimSpace(ctx.Prefix + ctx.Command)
	}
	return "🌸 *Rupa*\n\n" +
		"• `" + p + " on/off` — activar/desactivar en el grupo (admins/dueño)\n" +
		"• `" + p + " on/off dms` — conversaciones privadas (dueño)\n" +
		"• `" + p + " on/off status` — observar estados (dueño)\n" +
		"• `" + p + " <texto>` — obligarla a responder\n" +
		"• `" + p + " me` — qué piensa de ti\n" +
		"• `" + p + " stats` / `prune` — uso y poda (dueño)\n" +
		"• `" + p + " dedupe [apply]` — fusiona identidades LID/PN (dueño, con backup)\n\n" +
		"Por defecto está desactivada en grupos y DMs."
}

func rupaHandleMe(ctx *core.Context, db *sql.DB) error {
	jid, _ := rupaRealJID(ctx, rupaCurrentStore())
	name, opinion, affinity, interactions := rupaUser(db, jid)
	if name == "" {
		name = "tú"
	}
	if opinion == "" {
		opinion = "todavía no tengo una opinión formada sobre ti."
	}
	adj := "me caes bien"
	if affinity < -20 {
		adj = "no terminas de convencerme"
	} else if affinity > 40 {
		adj = "te tengo cariño"
	}
	return ctx.SendText(fmt.Sprintf("🌸 Sobre %s: %s. Llevo %d interacciones contigo y %s.", name, opinion, interactions, adj))
}

func rupaCurrentStore() *store.Store {
	rupaMu.Lock()
	defer rupaMu.Unlock()
	return rupaStore
}

// rupaEnqueue agrupa la ráfaga por chat|remitente (debounce) y, al vencer,
// encola la respuesta en la cola serializada del chat.
func rupaEnqueue(ctx *core.Context, line string, forced bool, rawText string) {
	rupaEnqueueInternal(ctx, line, forced, rawText, false)
}

// rupaEnqueueExplicit encola una orden explícita del comando .rupa; solo estas
// pueden responder en un DM con dms=0.
func rupaEnqueueExplicit(ctx *core.Context, line string, rawText string) {
	rupaEnqueueInternal(ctx, line, true, rawText, true)
}

func rupaEnqueueInternal(ctx *core.Context, line string, forced bool, rawText string, explicit bool) {
	if ctx == nil || ctx.Message == nil {
		return
	}
	chatJID := ctx.ChatJID().ToNonAD()
	chat := rupaNormalizeChatJIDString(chatJID.String())
	senderJID := ctx.SenderJID().ToNonAD()
	senderKey := rupaNormalizeChatJIDString(senderJID.String())
	if canonical, _ := rupaRealJID(ctx, rupaCurrentStore()); canonical != "" {
		senderKey = canonical
	}
	key := chat + "|" + senderKey
	rupaMu.Lock()
	p := rupaPendingM[key]
	if p == nil {
		p = &rupaPending{Chat: chatJID, Sender: senderJID}
		rupaPendingM[key] = p
	}
	p.Forced = p.Forced || forced
	p.Explicit = p.Explicit || explicit
	if rawText != "" {
		p.RawText = rawText
	}
	if line != "" {
		p.Lines = append(p.Lines, line)
		if len(p.Lines) > 20 {
			p.Lines = p.Lines[len(p.Lines)-20:]
		}
	}
	if p.Timer != nil {
		p.Timer.Stop()
	}
	ctxCopy := *ctx
	delay := time.Duration(rupaGetConfig().Tuning.DebounceSeconds * float64(time.Second))
	if forced {
		delay = 0
	}
	p.Timer = time.AfterFunc(delay, func() {
		rupaMu.Lock()
		cur := rupaPendingM[key]
		if cur != nil {
			delete(rupaPendingM, key)
		}
		rupaMu.Unlock()
		if cur == nil {
			return
		}
		if !rupaPendingAllowed(rupaCurrentDB(), cur) {
			return
		}
		rupaGetQueue().enqueue(&rupaJob{Ctx: &ctxCopy, Respond: true, Pending: cur})
	})
	rupaMu.Unlock()
}

// rupaCommandPrefixes reúne los prefijos del router vigente y los conocidos
// de ambos bots (., ,, !, /) para que Rupa nunca interprete como chat un
// comando destinado a otro bot.
func rupaCommandPrefixes() []string {
	seen := map[string]bool{}
	out := []string{}
	add := func(p string) {
		p = strings.TrimSpace(p)
		if p == "" || seen[p] {
			return
		}
		seen[p] = true
		out = append(out, p)
	}
	for _, p := range []string{".", ",", "!", "/"} {
		add(p)
	}
	if router := core.DefaultRouter(); router != nil && router.Prefixes != nil {
		for _, p := range router.Prefixes() {
			add(p)
		}
	}
	return out
}

func rupaIsCommandText(text string) bool {
	t := strings.TrimSpace(text)
	if t == "" {
		return false
	}
	for _, p := range rupaCommandPrefixes() {
		if p != "" && strings.HasPrefix(t, p) {
			return true
		}
	}
	return false
}

func rupaObserve(evt any) {
	if _, ok := evt.(*events.Connected); ok {
		rupaArmStartupGrace()
		return
	}
	if rupaInStartupGrace() {
		return
	}
	msg, ok := evt.(*events.Message)
	if !ok || msg == nil || msg.Message == nil {
		return
	}
	if msg.Info.IsFromMe {
		return
	}
	if rupaIsViewOnceEvent(msg) || rupaIsEditEvent(msg) {
		return
	}
	db := rupaCurrentDB()
	if db == nil {
		return
	}
	if msg.Info.Chat.String() == types.StatusBroadcastJID.String() {
		if !rupaSetting(db, "status", false) {
			return
		}
		rupaGetQueue().enqueue(&rupaJob{IsStatus: true, StatusDB: db, StatusMsg: msg})
		return
	}

	isGroup := wagoIsGroupJID(msg.Info.Chat)
	if !isGroup && !rupaIsDMChat(msg.Info.Chat) {
		return
	}
	chatKey := rupaNormalizeChatJIDString(msg.Info.Chat.String())
	enabled := rupaChatAllowed(db, msg.Info.Chat)
	plain := rupaUnwrapMessage(msg.Message)
	if plain == nil {
		return
	}
	text := strings.TrimSpace(core.ExtractText(plain))
	if rupaIsCommandText(text) {
		return
	}
	mentioned := rupaMessageMentionsBot(plain, text)
	// En DMs con dms=0 no hay bypass posible (ni mención, ni cita, ni dueño).
	if !enabled && (!isGroup || !mentioned) {
		return
	}
	if msg.Info.ID != "" {
		if _, ok := rupaFindStanza(chatKey, msg.Info.ID); ok {
			return
		}
	}

	rupaEnqueueMessage(msg, mentioned, enabled)

}

// rupaEnqueueMessage encola el trabajo pesado de un mensaje sin tocar red ni
// reducir medios en el event loop de whatsmeow.
func rupaEnqueueMessage(msg *events.Message, forced, enabled bool) {
	if msg == nil || msg.Message == nil {
		return
	}
	ctx := &core.Context{Client: rupaClient, Message: msg, Store: rupaCurrentStore()}
	rupaGetQueue().enqueue(&rupaJob{Ctx: ctx, Forced: forced, Enabled: enabled})
}

func wagoIsGroupJID(j types.JID) bool { return strings.HasSuffix(j.String(), "@g.us") }

// rupaIsDMChat acepta únicamente chats de usuario reales (@s.whatsapp.net o @lid).
func rupaIsDMChat(chat types.JID) bool {
	if chat.User == "" {
		return false
	}
	return chat.Server == types.DefaultUserServer || chat.Server == types.HiddenUserServer
}

// rupaDMsEnabled es la única fuente de verdad para DMs: fail-closed si la
// clave falta, vale 0 o la lectura de SQLite falla.
func rupaDMsEnabled(db *sql.DB) bool {
	if db == nil {
		return false
	}
	var v int
	if err := db.QueryRow(`SELECT value FROM rupa_settings WHERE key=?`, "dms").Scan(&v); err != nil {
		return false
	}
	return v != 0
}

// rupaChatAllowed centraliza si Rupa puede atender un chat: DMs exigen
// dms=true; grupos exigen estar activados; cualquier otro chat se rechaza.
func rupaChatAllowed(db *sql.DB, chat types.JID) bool {
	if db == nil {
		return false
	}
	if rupaIsDMChat(chat) {
		return rupaDMsEnabled(db)
	}
	if wagoIsGroupJID(chat) {
		return rupaChatEnabled(db, rupaNormalizeChatJIDString(chat.String()))
	}
	return false
}

func rupaMessageHasViewOnce(msg *waE2E.Message) bool {
	for i := 0; i < 12 && msg != nil; i++ {
		if msg.GetViewOnceMessage() != nil || msg.GetViewOnceMessageV2() != nil ||
			msg.GetViewOnceMessageV2Extension() != nil {
			return true
		}
		if msg.GetImageMessage().GetViewOnce() || msg.GetVideoMessage().GetViewOnce() ||
			msg.GetAudioMessage().GetViewOnce() || msg.GetExtendedTextMessage().GetViewOnce() {
			return true
		}
		switch {
		case msg.GetDeviceSentMessage().GetMessage() != nil:
			msg = msg.GetDeviceSentMessage().GetMessage()
		case msg.GetEphemeralMessage().GetMessage() != nil:
			msg = msg.GetEphemeralMessage().GetMessage()
		case msg.GetDocumentWithCaptionMessage().GetMessage() != nil:
			msg = msg.GetDocumentWithCaptionMessage().GetMessage()
		case msg.GetEditedMessage().GetMessage() != nil:
			msg = msg.GetEditedMessage().GetMessage()
		case msg.GetAudioStickerMessage().GetMessage() != nil:
			msg = msg.GetAudioStickerMessage().GetMessage()
		case msg.GetSpoilerMessage().GetMessage() != nil:
			msg = msg.GetSpoilerMessage().GetMessage()
		case msg.GetLottieStickerMessage().GetMessage() != nil:
			msg = msg.GetLottieStickerMessage().GetMessage()
		case msg.GetStatusMentionMessage().GetMessage() != nil:
			msg = msg.GetStatusMentionMessage().GetMessage()
		case msg.GetBotInvokeMessage().GetMessage() != nil:
			msg = msg.GetBotInvokeMessage().GetMessage()
		default:
			return false
		}
	}
	return false
}

func rupaIsViewOnceEvent(evt *events.Message) bool {
	if evt == nil {
		return false
	}
	if evt.IsViewOnce || evt.IsViewOnceV2 || evt.IsViewOnceV2Extension {
		return true
	}
	return rupaMessageHasViewOnce(evt.RawMessage) || rupaMessageHasViewOnce(evt.Message)
}

func rupaMessageHasEditedWrapper(msg *waE2E.Message) bool {
	for i := 0; i < 10 && msg != nil; i++ {
		if msg.GetEditedMessage() != nil {
			return true
		}
		switch {
		case msg.GetDeviceSentMessage().GetMessage() != nil:
			msg = msg.GetDeviceSentMessage().GetMessage()
		case msg.GetEphemeralMessage().GetMessage() != nil:
			msg = msg.GetEphemeralMessage().GetMessage()
		default:
			return false
		}
	}
	return false
}

func rupaIsEditEvent(evt *events.Message) bool {
	if evt == nil {
		return false
	}
	if evt.IsEdit {
		return true
	}
	return rupaMessageHasEditedWrapper(evt.RawMessage) || rupaMessageHasEditedWrapper(evt.Message)
}

func rupaBotUsers() []string {
	if rupaClient == nil || rupaClient.Store == nil {
		return nil
	}
	out := []string{}
	add := func(user string) {
		user = strings.TrimSpace(user)
		if user != "" && !containsString(out, user) {
			out = append(out, user)
		}
	}
	if rupaClient.Store.ID != nil {
		add(rupaClient.Store.ID.User)
	}
	add(rupaClient.Store.LID.User)
	return out
}

func rupaJIDMatchesUser(raw, user string) bool {
	if raw == "" || user == "" {
		return false
	}
	if j, err := types.ParseJID(raw); err == nil {
		return j.User == user
	}
	return strings.Contains(raw, user)
}

func rupaMessageMentionsBot(plain *waE2E.Message, text string) bool {
	botUsers := rupaBotUsers()
	if len(botUsers) == 0 {
		return false
	}
	for _, user := range botUsers {
		if strings.Contains(text, "@"+user) {
			return true
		}
	}
	ci := rupaContextInfo(plain)
	if ci == nil {
		return false
	}
	isQuote := ci.GetStanzaID() != "" || ci.GetQuotedMessage() != nil
	if isQuote {
		if q := rupaUnwrapMessage(ci.GetQuotedMessage()); q != nil {
			qText := core.ExtractText(q)
			for _, user := range botUsers {
				if strings.Contains(qText, "@"+user) {
					return true
				}
			}
		}
		if participant := ci.GetParticipant(); participant != "" {
			for _, user := range botUsers {
				if rupaJIDMatchesUser(participant, user) {
					return true
				}
			}
		}
	}
	for _, raw := range ci.GetMentionedJID() {
		for _, user := range botUsers {
			if rupaJIDMatchesUser(raw, user) {
				return true
			}
		}
	}
	return false
}

func rupaObserveStatus(db *sql.DB, msg *events.Message) {
	if db == nil || msg == nil || msg.Message == nil {
		return
	}
	if !rupaSetting(db, "status", false) {
		return
	}
	if msg.Info.IsFromMe || msg.IsViewOnce || msg.IsViewOnceV2 || msg.IsViewOnceV2Extension || msg.IsEdit {
		return
	}
	plain := rupaUnwrapMessage(msg.Message)
	if plain == nil {
		return
	}
	if plain.GetProtocolMessage() != nil {
		return
	}
	summary := strings.TrimSpace(core.ExtractText(plain))
	hasMedia := plain.GetImageMessage() != nil || plain.GetStickerMessage() != nil ||
		plain.GetAudioMessage() != nil || plain.GetVideoMessage() != nil
	if !hasMedia && summary == "" {
		return
	}

	// Dedupe por stanzaID/mediaHash antes de descargar o llamar a la visión.
	key := strings.TrimSpace(msg.Info.ID)
	if h := rupaStatusMediaHash(plain); h != "" {
		key += "|" + h
	}
	if key != "" {
		var seen int
		_ = db.QueryRow(`SELECT COUNT(*) FROM rupa_states WHERE dedupe=? AND created > ?`,
			key, time.Now().Add(-rupaStateTTL).UnixMilli()).Scan(&seen)
		if seen > 0 {
			return
		}
	}

	cctx := &core.Context{Client: rupaClient, Message: msg, Store: rupaCurrentStore()}
	dl := func(m *waE2E.Message) []byte { b, _ := rupaDownloadSubFn(cctx, m); return b }
	switch {
	case plain.GetImageMessage() != nil:
		summary = "[IMAGEN]: " + rupaVisionDescribe(dl(plain), rupaGetConfig().VisionImagePrompt)
	case plain.GetStickerMessage() != nil:
		summary = "[STICKER]: " + rupaVisionDescribe(dl(plain), rupaGetConfig().VisionStickerPrompt)
	case plain.GetAudioMessage() != nil:
		summary = "[AUDIO]: " + rupaTranscribeMsg(msg, plain.GetAudioMessage(), dl(plain), plain.GetAudioMessage().GetSeconds())
	case plain.GetVideoMessage() != nil:
		summary = rupaDescribeVideo(cctx, plain, func(m *waE2E.Message) ([]byte, error) { return rupaDownloadSubFn(cctx, m) })
	}
	if summary == "" {
		summary = "[estado multimedia]"
	}
	author := msg.Info.Sender.String()
	liked := false
	llmCtx, llmCancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer llmCancel()
	if decision, err := rupaLLM(llmCtx, fmt.Sprintf(rupaGetConfig().StatusLikePrompt, author, summary)); err == nil {
		liked = strings.Contains(strings.ToLower(decision), "\"like\":true")
	}
	_, _ = db.Exec(`INSERT INTO rupa_states(author,summary,liked,created,expires,dedupe) VALUES(?,?,?,?,?,?)`,
		author, summary, rupaBoolInt(liked), time.Now().UnixMilli(), time.Now().Add(rupaStateTTL).UnixMilli(), key)
	rupaTrimStates(db)
	if !liked || rupaClient == nil {
		return
	}
	sendCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	reaction := rupaClient.BuildReaction(msg.Info.Chat, msg.Info.Sender, msg.Info.ID, "❤️")
	_, _ = rupaClient.SendMessage(sendCtx, msg.Info.Chat, reaction)
}

// rupaStatusMediaHash identifica el medio de un estado sin descargarlo.
func rupaStatusMediaHash(m *waE2E.Message) string {
	var raw []byte
	switch {
	case m.GetImageMessage() != nil:
		raw = m.GetImageMessage().GetFileSHA256()
	case m.GetStickerMessage() != nil:
		raw = m.GetStickerMessage().GetFileSHA256()
	case m.GetAudioMessage() != nil:
		raw = m.GetAudioMessage().GetFileSHA256()
	case m.GetVideoMessage() != nil:
		raw = m.GetVideoMessage().GetFileSHA256()
	}
	if len(raw) == 0 {
		return ""
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:8])
}

// rupaTrimStates expira y acota los estados guardados.
func rupaTrimStates(db *sql.DB) {
	const maxStates = 200
	now := time.Now().UnixMilli()
	if _, err := db.Exec(`DELETE FROM rupa_states WHERE expires IS NOT NULL AND expires < ?`, now); err != nil {
		slogRupa("limpiar estados expirados", err)
		return
	}
	if _, err := db.Exec(`DELETE FROM rupa_states WHERE id NOT IN (
		SELECT id FROM rupa_states ORDER BY created DESC LIMIT ?)`, maxStates); err != nil {
		slogRupa("acotar estados", err)
	}
}

var (
	rupaDecide = func(ctx context.Context, prompt string) (rupaDecision, error) {
		raw, err := rupaLLM(ctx, prompt)
		return rupaParseDecision(raw), err
	}
	rupaBubbleDelay = 900 * time.Millisecond
	rupaHumanMin    = 2500 * time.Millisecond
	rupaHumanMax    = 7000 * time.Millisecond
	rupaTTSSem      = make(chan struct{}, 1)
)

var rupaJIDPattern = regexp.MustCompile(`\(@([^)\s]+)\)`)

// rupaParticipantJIDs extrae los JIDs reales de las líneas de historial con
// formato "[HH:MM] nombre (@jid): texto".
func rupaParticipantJIDs(lines []string) []string {
	seen := map[string]struct{}{}
	out := []string{}
	for _, line := range lines {
		for _, m := range rupaJIDPattern.FindAllStringSubmatch(line, -1) {
			j := strings.TrimSpace(m[1])
			if norm, ok := rupaNormalizeUserJIDString(j); ok {
				j = norm
			}
			if j == "" {
				continue
			}
			if _, ok := seen[j]; ok {
				continue
			}
			seen[j] = struct{}{}
			out = append(out, j)
		}
	}
	return out
}

func rupaToolObservation(db *sql.DB, jid string, p *rupaPending, decision rupaDecision) string {
	switch decision.ToolName {
	case "buscar_historial":
		found := rupaSearchMemoriesForChat(db, decision.ToolQuery, jid, p.Chat.String(), 5)
		if len(found) == 0 {
			return "(sin recuerdos coincidentes)"
		}
		return strings.Join(found, " | ")
	case "ver_estados":
		jids := rupaParticipantJIDs(p.Lines)
		if jid != "" && !containsString(jids, jid) {
			jids = append(jids, jid)
		}
		states := rupaActiveStates(db, jids)
		if len(states) == 0 {
			return "(sin estados vigentes)"
		}
		return strings.Join(states, " | ")
	case "buscar_sticker":
		found := rupaSearchStickerDescriptions(db, decision.ToolQuery)
		if len(found) == 0 {
			return "(sin stickers coincidentes)"
		}
		return strings.Join(found, " | ")
	default:
		return "(herramienta desconocida: " + decision.ToolName + ")"
	}
}

type rupaSystem1PromptData struct {
	Chat         string
	Perspective  string
	JID          string
	Name         string
	Affinity     int
	Interactions int
	Opinion      string
	OwnerPrompt  string
	OwnerName    string
	Memories     []string
	States       []string
	Stickers     []string
	Lines        []string
	Rules        string
}

func rupaBuildSystem1Prompt(d rupaSystem1PromptData) string {
	name := strings.TrimSpace(d.Name)
	if name == "" {
		name = d.JID
	}
	return fmt.Sprintf(`CHAT: %s
PERSPECTIVA DE RUPA SOBRE ESTE CHAT: %s
USUARIO: %s (jid real: %s, nombre: %s, afinidad: %d, interacciones: %d, opinión: %s)
DUEÑO: %s (%s)
RECUERDOS: %s
ESTADOS VIGENTES: %s
STICKERS DISPONIBLES: %s
MENSAJES RECIENTES:
- %s

Decide si respondes. Devuelve SOLO JSON con:
{"action":"reply|react|ignore|tool","tool_name":"buscar_historial|ver_estados|buscar_sticker","tool_query":"consulta","text":"respuesta corta","bubbles":["burbuja1","burbuja2"],"react":"emoji opcional","sticker":"descripcion o vacio","send_voice":false,"want_voice":false,"mark":"hecho importante o vacio","importance":1,"perspective":"tu perspectiva actual de este chat"}
Si necesitas memoria, estados vigentes o stickers, elige action:"tool" con tool_name y tool_query; recibirás el resultado real como OBSERVACIÓN y entonces darás la acción final (reply/react/ignore). Máximo 3 herramientas por turno.
%s`,
		d.Chat, d.Perspective, name, d.JID, name, d.Affinity, d.Interactions, d.Opinion,
		d.OwnerPrompt, d.OwnerName, strings.Join(d.Memories, " | "), strings.Join(d.States, " | "),
		strings.Join(d.Stickers, " | "), strings.Join(d.Lines, "\n- "), d.Rules)
}

func rupaRespond(ctx *core.Context, p *rupaPending) {
	db := rupaCurrentDB()
	if db == nil || p == nil || len(p.Lines) == 0 {
		return
	}
	if !rupaPendingAllowed(db, p) {
		return
	}
	runCtx, release := rupaRegisterRun(p.Chat.String())
	defer release()
	defer rupaPresence(rupaClient, p.Chat, false)
	start := time.Now()
	rupaPresence(rupaClient, p.Chat, true)

	jid, _ := rupaRealJID(ctx, rupaCurrentStore())
	name, opinion, affinity, interactions := rupaUser(db, jid)
	chatKey := rupaNormalizeChatJIDString(p.Chat.String())
	memories := rupaSearchMemoriesForChat(db, strings.Join(p.Lines, " "), jid, chatKey, 5)
	states := rupaActiveStates(db, rupaParticipantJIDs(p.Lines))
	stickers := rupaStickerCatalog(db)
	perspective := rupaPerspective(db, chatKey)
	owner := rupaOwnerPrompt()
	prompt := rupaBuildSystem1Prompt(rupaSystem1PromptData{
		Chat:         chatKey,
		Perspective:  perspective,
		JID:          jid,
		Name:         name,
		Affinity:     affinity,
		Interactions: interactions,
		Opinion:      opinion,
		OwnerPrompt:  owner,
		OwnerName:    rupaOwnerName(),
		Memories:     memories,
		States:       states,
		Stickers:     stickers,
		Lines:        p.Lines,
		Rules:        rupaGetConfig().System1Rules,
	})

	decision, err := rupaDecide(runCtx, prompt)
	if err != nil {
		return
	}
	forceReply := func() {
		if p.Forced && decision.Action != "reply" && decision.Action != "tool" {
			decision.Action = "reply"
			if decision.Text == "" && len(decision.Bubbles) == 0 {
				decision.Text = strings.TrimSpace(p.RawText)
				if decision.Text == "" {
					decision.Text = "Sí, dime."
				}
			}
		}
	}
	forceReply()
	for iter := 0; iter < 3 && decision.Action == "tool"; iter++ {
		observation := rupaToolObservation(db, jid, p, decision)
		prompt += "\nOBSERVACIÓN HERRAMIENTA " + decision.ToolName + ": " + observation
		decision, err = rupaDecide(runCtx, prompt)
		if err != nil {
			return
		}
		forceReply()
	}
	rupaDeliver(ctx, db, p, decision, runCtx, start)
}

func rupaGroupInfo(ctx *core.Context) *types.GroupInfo {
	info, _ := wagoGroupInfo(ctx)
	return info
}

func rupaCancelChat(chat string) {
	chat = rupaNormalizeChatJIDString(chat)
	rupaMu.Lock()
	cancel := rupaRuns[chat]
	delete(rupaRuns, chat)
	delete(rupaRunIDs, chat)
	rupaMu.Unlock()
	if cancel != nil {
		cancel()
	}
	key := chat + "|"
	rupaMu.Lock()
	for k, p := range rupaPendingM {
		if strings.HasPrefix(k, key) {
			if p.Timer != nil {
				p.Timer.Stop()
			}
			delete(rupaPendingM, k)
		}
	}
	rupaMu.Unlock()
	rupaQueueMu.Lock()
	q := rupaQueue
	rupaQueueMu.Unlock()
	if q != nil {
		q.dropChat(chat)
	}
}

func rupaIsDMChatString(chat string) bool {
	j, err := types.ParseJID(rupaNormalizeChatJIDString(chat))
	if err != nil {
		return false
	}
	return rupaIsDMChat(j)
}

// rupaCancelDMs cancela corridas y debounces pendientes de todos los DMs
// (usado al ejecutar .rupa off dms).
func rupaCancelDMs() {
	rupaMu.Lock()
	var cancels []context.CancelFunc
	for chat, cancel := range rupaRuns {
		if !rupaIsDMChatString(chat) {
			continue
		}
		delete(rupaRuns, chat)
		delete(rupaRunIDs, chat)
		if cancel != nil {
			cancels = append(cancels, cancel)
		}
	}
	for k, p := range rupaPendingM {
		if p == nil || !rupaIsDMChat(p.Chat) {
			continue
		}
		if p.Timer != nil {
			p.Timer.Stop()
		}
		delete(rupaPendingM, k)
	}
	rupaMu.Unlock()
	for _, cancel := range cancels {
		cancel()
	}
	rupaQueueMu.Lock()
	q := rupaQueue
	rupaQueueMu.Unlock()
	if q != nil {
		q.dropDMQueues()
	}
}

func rupaRegisterRun(chat string) (context.Context, func()) {
	runCtx, cancel := context.WithCancel(context.Background())
	rupaMu.Lock()
	if old := rupaRuns[chat]; old != nil {
		old()
	}
	rupaRunSeq++
	id := rupaRunSeq
	rupaRuns[chat] = cancel
	rupaRunIDs[chat] = id
	rupaMu.Unlock()
	return runCtx, func() {
		rupaMu.Lock()
		if rupaRunIDs[chat] == id {
			delete(rupaRuns, chat)
			delete(rupaRunIDs, chat)
		}
		rupaMu.Unlock()
		cancel()
	}
}

func rupaPendingAllowed(db *sql.DB, p *rupaPending) bool {
	if p == nil || db == nil {
		return false
	}
	// Solo una orden explícita (.rupa <texto>) puede responder en un DM con
	// dms=0; menciones, citas o proactivos jamás.
	if p.Explicit {
		return p.Forced
	}
	if wagoIsGroupJID(p.Chat) {
		return p.Forced || rupaChatEnabled(db, p.Chat.String())
	}
	return rupaDMsEnabled(db)
}

func rupaSendAllowed(db *sql.DB, p *rupaPending, runCtx context.Context) bool {
	if runCtx != nil && runCtx.Err() != nil {
		return false
	}
	return rupaPendingAllowed(db, p)
}
