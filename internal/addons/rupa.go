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
					if _, err := rupaMaintainStorage(db, false); err != nil {
						slogRupa("poda periódica", err)
					}
					rupaSweepHistory(time.Now())
					rupaProactiveSweep(time.Now())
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
				rupaCancelChat(rupaNormalizeChatJIDString(ctx.ChatJID().String()))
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
		go func() {
			defer func() { _ = recover() }()
			rupaObserveStatus(db, msg)
		}()
		return
	}

	isGroup := wagoIsGroupJID(msg.Info.Chat)
	if !isGroup && !rupaIsDMChat(msg.Info.Chat) {
		return
	}
	chatKey := rupaNormalizeChatJIDString(msg.Info.Chat.String())
	enabled := false
	if isGroup {
		enabled = rupaChatEnabled(db, chatKey)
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
	mentioned := rupaMessageMentionsBot(plain, text)
	if !enabled && !mentioned {
		return
	}
	if msg.Info.ID != "" {
		if _, ok := rupaFindStanza(chatKey, msg.Info.ID); ok {
			return
		}
	}

	ctx := &core.Context{Client: rupaClient, Message: msg, Store: rupaCurrentStore()}
	download := func(m *waE2E.Message) ([]byte, error) { return rupaDownloadSubFn(ctx, m) }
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

// rupaIsDMChat acepta únicamente chats de usuario reales (@s.whatsapp.net o @lid).
func rupaIsDMChat(chat types.JID) bool {
	if chat.User == "" {
		return false
	}
	return chat.Server == types.DefaultUserServer || chat.Server == types.HiddenUserServer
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
	plain := rupaUnwrapMessage(msg.Message)
	if plain == nil {
		return
	}
	cctx := &core.Context{Client: rupaClient, Message: msg, Store: rupaCurrentStore()}
	dl := func(m *waE2E.Message) []byte { b, _ := rupaDownloadSubFn(cctx, m); return b }
	summary := strings.TrimSpace(core.ExtractText(plain))
	switch {
	case plain.GetImageMessage() != nil:
		summary = "[IMAGEN]: " + rupaVisionDescribe(dl(plain), rupaGetConfig().VisionImagePrompt)
	case plain.GetStickerMessage() != nil:
		summary = "[STICKER]: " + rupaVisionDescribe(dl(plain), rupaGetConfig().VisionStickerPrompt)
	case plain.GetAudioMessage() != nil:
		summary = "[AUDIO]: " + rupaTranscribe(dl(plain), plain.GetAudioMessage().GetSeconds())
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
	if db == nil || len(p.Lines) == 0 {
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
