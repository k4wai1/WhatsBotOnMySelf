package addons

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"regexp"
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
	Reaction string
	Timer    *time.Timer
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
)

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

	go func() {
		ticker := time.NewTicker(rupaHeartbeat)
		defer ticker.Stop()
		for range ticker.C {
			func() {
				defer func() { _ = recover() }()
				db := rupaCurrentDB()
				if db != nil {
					if _, err := rupaPrune(db, false); err != nil {
						slogRupa("poda periódica", err)
					}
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
				rupaCancelChat(ctx.ChatJID().String())
			}
			return ctx.SendText("✅ DMs de Rupa " + rupaOnOff(enabled) + ".")
		case "status":
			if !rupaIsOwner(ctx) {
				return ctx.React("⛔")
			}
			_ = rupaSetSetting(db, "status", enabled)
			if !enabled {
				rupaCancelChat(ctx.ChatJID().String())
			}
			return ctx.SendText("✅ Observer de estados " + rupaOnOff(enabled) + ".")
		default:
			if !isGroup || !(rupaIsOwner(ctx) || wagoSenderIsAdminOrOwner(ctx, rupaGroupInfo(ctx))) {
				return ctx.React("⛔")
			}
			_ = rupaSetChat(db, ctx.ChatJID().String(), enabled)
			if !enabled {
				rupaCancelChat(ctx.ChatJID().String())
			}
			return ctx.SendText("✅ Rupa " + rupaOnOff(enabled) + " en este grupo.")
		}
	case "me":
		return rupaHandleMe(ctx, db)
	case "stats", "prune":
		if !rupaIsOwner(ctx) {
			return ctx.React("⛔")
		}
		total, err := rupaPrune(db, sub == "prune")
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
	rupaEnqueue(ctx, raw, true, raw)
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
		"• `" + p + " stats` / `prune` — uso y poda (dueño)\n\n" +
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

func rupaEnqueue(ctx *core.Context, line string, forced bool, rawText string) {
	chat := ctx.ChatJID().String()
	sender := ctx.SenderJID().String()
	key := chat + "|" + sender
	rupaMu.Lock()
	p := rupaPendingM[key]
	if p == nil {
		p = &rupaPending{Chat: ctx.ChatJID(), Sender: ctx.SenderJID()}
		rupaPendingM[key] = p
	}
	p.Forced = p.Forced || forced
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
		go func() {
			defer func() { _ = recover() }()
			rupaRespond(&ctxCopy, cur)
		}()
	})
	rupaMu.Unlock()
}

func rupaIsCommandText(text string) bool {
	t := strings.TrimSpace(text)
	if t == "" {
		return false
	}
	prefixes := []string{",", "!", "/"}
	if router := core.DefaultRouter(); router != nil && router.Prefixes != nil {
		if p := router.Prefixes(); len(p) > 0 {
			prefixes = p
		}
	}
	for _, p := range prefixes {
		if p != "" && strings.HasPrefix(t, p) {
			return true
		}
	}
	return false
}

func rupaObserve(evt any) {
	msg, ok := evt.(*events.Message)
	if !ok || msg == nil || msg.Message == nil {
		return
	}
	if msg.Info.IsFromMe {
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
		go func() {
			defer func() { _ = recover() }()
			rupaObserveStatus(db, msg)
		}()
		return
	}

	enabled := false
	if wagoIsGroupJID(msg.Info.Chat) {
		enabled = rupaChatEnabled(db, msg.Info.Chat.String())
	} else {
		enabled = rupaSetting(db, "dms", false)
	}
	plain := rupaUnwrapMessage(msg.Message)
	if plain == nil {
		return
	}
	text := strings.TrimSpace(core.ExtractText(plain))
	if rupaIsCommandText(text) {
		return
	}
	mentioned := false
	if rupaClient != nil && rupaClient.Store.ID != nil {
		mentioned = strings.Contains(text, "@"+rupaClient.Store.ID.User)
	}
	if ci := plain.GetExtendedTextMessage().GetContextInfo(); ci != nil && ci.GetQuotedMessage() != nil {
		q := rupaUnwrapMessage(ci.GetQuotedMessage())
		if rupaClient != nil && rupaClient.Store.ID != nil {
			botUser := rupaClient.Store.ID.User
			if ci.GetParticipant() != "" && strings.Contains(ci.GetParticipant(), botUser) {
				mentioned = true
			}
			if q != nil && strings.Contains(core.ExtractText(q), "@"+botUser) {
				mentioned = true
			}
		}
	}
	if !enabled && !mentioned {
		return
	}

	ctx := &core.Context{Client: rupaClient, Message: msg, Store: rupaCurrentStore()}
	download := func(m *waE2E.Message) ([]byte, error) { return rupaDownloadSub(ctx, m) }
	line, stickerBytes := rupaBuildLine(ctx, msg, download)
	if strings.TrimSpace(line) == "" {
		return
	}
	if stickerBytes != nil && enabled {
		rupaCacheStickerCandidate(msg.Info.Chat.String(), stickerBytes)
		go func() {
			defer func() { _ = recover() }()
			rupaMaybeSteal(ctx, db, msg)
		}()
	}
	rupaEnqueue(ctx, line, mentioned, text)

}

func wagoIsGroupJID(j types.JID) bool { return strings.HasSuffix(j.String(), "@g.us") }

func rupaObserveStatus(db *sql.DB, msg *events.Message) {
	plain := rupaUnwrapMessage(msg.Message)
	if plain == nil {
		return
	}
	cctx := &core.Context{Client: rupaClient, Message: msg, Store: rupaCurrentStore()}
	dl := func(m *waE2E.Message) []byte { b, _ := rupaDownloadSub(cctx, m); return b }
	summary := strings.TrimSpace(core.ExtractText(plain))
	switch {
	case plain.GetImageMessage() != nil:
		summary = "[IMAGEN]: " + rupaVisionDescribe(dl(plain), rupaGetConfig().VisionImagePrompt)
	case plain.GetStickerMessage() != nil:
		summary = "[STICKER]: " + rupaVisionDescribe(dl(plain), rupaGetConfig().VisionStickerPrompt)
	case plain.GetAudioMessage() != nil:
		summary = "[AUDIO]: " + rupaTranscribe(dl(plain), plain.GetAudioMessage().GetSeconds())
	case plain.GetVideoMessage() != nil:
		summary = rupaDescribeVideo(cctx, plain, func(m *waE2E.Message) ([]byte, error) { return rupaDownloadSub(cctx, m) })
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
	_, _ = db.Exec(`INSERT INTO rupa_states(author,summary,liked,created,expires) VALUES(?,?,?,?,?)`,
		author, summary, rupaBoolInt(liked), time.Now().UnixMilli(), time.Now().Add(rupaStateTTL).UnixMilli())
	if !liked || rupaClient == nil {
		return
	}
	sendCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	reaction := rupaClient.BuildReaction(msg.Info.Chat, msg.Info.Sender, msg.Info.ID, "❤️")
	_, _ = rupaClient.SendMessage(sendCtx, msg.Info.Chat, reaction)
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
		found := rupaSearchMemories(db, decision.ToolQuery, jid, 5)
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

func rupaRespond(ctx *core.Context, p *rupaPending) {
	db := rupaCurrentDB()
	if db == nil || len(p.Lines) == 0 {
		return
	}
	runCtx, release := rupaRegisterRun(p.Chat.String())
	defer release()
	defer rupaPresence(rupaClient, p.Chat, false)
	start := time.Now()
	rupaPresence(rupaClient, p.Chat, true)

	jid, number := rupaRealJID(ctx, rupaCurrentStore())
	name, opinion, affinity, interactions := rupaUser(db, jid)
	if name == "" {
		name = number
	}
	memories := rupaSearchMemories(db, strings.Join(p.Lines, " "), jid, 5)
	states := rupaActiveStates(db, rupaParticipantJIDs(p.Lines))
	stickers := rupaStickerCatalog(db)
	perspective := rupaPerspective(db, p.Chat.String())
	owner := rupaOwnerPrompt()
	prompt := fmt.Sprintf(`CHAT: %s
PERSPECTIVA DE RUPA SOBRE ESTE CHAT: %s
USUARIO: %s (jid real: %s, nombre: %s, afinidad: %d, interacciones: %d, opinión: %s)
DUEÑO: %s (RUPA_OWNER_NAME=%s)
RECUERDOS: %s
ESTADOS VIGENTES: %s
STICKERS DISPONIBLES: %s
MENSAJES RECIENTES:
- %s

Decide si respondes. Devuelve SOLO JSON con:
{"action":"reply|react|ignore|tool","tool_name":"buscar_historial|ver_estados|buscar_sticker","tool_query":"consulta","text":"respuesta corta","bubbles":["burbuja1","burbuja2"],"react":"emoji opcional","sticker":"descripcion o vacio","send_voice":false,"want_voice":false,"mark":"hecho importante o vacio","importance":1,"perspective":"tu perspectiva actual de este chat"}
Si necesitas memoria, estados vigentes o stickers, elige action:"tool" con tool_name y tool_query; recibirás el resultado real como OBSERVACIÓN y entonces darás la acción final (reply/react/ignore). Máximo 3 herramientas por turno.
%s`,
		p.Chat.String(), perspective, jid, jid, name, affinity, interactions, opinion, owner, rupaOwnerName(),
		strings.Join(memories, " | "), strings.Join(states, " | "), strings.Join(stickers, " | "), rupaGetConfig().System1Rules, strings.Join(p.Lines, "\n- "))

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
	if decision.Action == "tool" || decision.Action == "ignore" {
		return
	}
	if decision.Perspective != "" {
		rupaSetPerspective(db, p.Chat.String(), decision.Perspective)
	}
	if decision.Mark != "" {
		rupaAddMemory(db, jid, p.Chat.String(), decision.Mark, decision.Importance, rupaTokenBlob(decision.Mark))
	}
	explicitVoice := false
	for _, line := range p.Lines {
		l := strings.ToLower(line)
		if strings.Contains(l, "a ver tu voz") || strings.Contains(l, "manda audio") || strings.Contains(l, "habla") {
			explicitVoice = true
		}
	}
	wantVoice := decision.SendVoice || decision.WantVoice || decision.Voice || explicitVoice
	if !wantVoice {
		p := rupaGetConfig().Tuning.VoiceReplyProbability
		if p > 0 && time.Now().UnixNano()%1000 < int64(p*1000) {
			wantVoice = true
		}
	}
	if !rupaSendAllowed(db, p, runCtx) {
		return
	}
	if decision.Action == "react" && decision.React != "" {
		_ = ctx.React(decision.React)
		return
	}
	decision.React = ""
	if decision.Sticker != "" && rupaSendAllowed(db, p, runCtx) {
		rupaHumanDelay(start, rupaHumanMin, rupaHumanMax)
		rupaSendSticker(ctx, db, decision.Sticker)
	}
	if wantVoice && rupaSendAllowed(db, p, runCtx) {
		voiceStart := time.Now()
		rupaPresenceAudio(rupaClient, p.Chat)
		select {
		case rupaTTSSem <- struct{}{}:
			if ogg, err := rupaTTSOgg(decision.Text); err == nil && rupaSendAllowed(db, p, runCtx) {
				if time.Since(voiceStart) < 3*time.Second {
					time.Sleep(3*time.Second - time.Since(voiceStart))
				}
				_ = ctx.SendAudioWithWaveform(ogg, "audio/ogg; codecs=opus", true, uint32(len(ogg)/12000)+1, rupaWaveform(ogg))
				<-rupaTTSSem
				return
			}
			<-rupaTTSSem
		default:
		}
	}
	bubbles := decision.Bubbles
	if len(bubbles) == 0 && strings.TrimSpace(decision.Text) != "" {
		bubbles = []string{decision.Text}
	}
	if max := rupaGetConfig().Tuning.MaxBubbles; len(bubbles) > max {
		bubbles = bubbles[:max]
	}
	if len(bubbles) > 0 {
		rupaHumanDelay(start, rupaHumanMin, rupaHumanMax)
	}
	for i, b := range bubbles {
		if !rupaSendAllowed(db, p, runCtx) {
			return
		}
		if i > 0 {
			time.Sleep(rupaBubbleDelay)
		}
		_ = ctx.SendText(strings.TrimSpace(b))
	}
	if !rupaSendAllowed(db, p, runCtx) {
		return
	}
	rupaBumpInteractions(db, jid, name)
	go func() {
		defer func() { _ = recover() }()
		rupaRunSystem2(db, p.Chat.String(), jid, p.Lines)
	}()
}

func rupaGroupInfo(ctx *core.Context) *types.GroupInfo {
	info, _ := wagoGroupInfo(ctx)
	return info
}

func rupaCancelChat(chat string) {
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

func rupaSendAllowed(db *sql.DB, p *rupaPending, runCtx context.Context) bool {
	if runCtx.Err() != nil {
		return false
	}
	if p.Forced {
		return true
	}
	if wagoIsGroupJID(p.Chat) {
		return rupaChatEnabled(db, p.Chat.String())
	}
	return rupaSetting(db, "dms", false)
}
