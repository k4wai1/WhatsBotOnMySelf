package addons

import (
	"context"
	"database/sql"
	"encoding/base64"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"go.mau.fi/whatsmeow"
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
	rupaDebounce  = 5 * time.Second
)

func rupaInit(client *whatsmeow.Client, st *store.Store) error {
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
					_, _ = rupaPrune(db, false)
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
			return ctx.SendText("✅ DMs de Rupa " + rupaOnOff(enabled) + ".")
		case "status":
			if !rupaIsOwner(ctx) {
				return ctx.React("⛔")
			}
			_ = rupaSetSetting(db, "status", enabled)
			return ctx.SendText("✅ Observer de estados " + rupaOnOff(enabled) + ".")
		default:
			if !isGroup || !(rupaIsOwner(ctx) || wagoSenderIsAdminOrOwner(ctx, rupaGroupInfo(ctx))) {
				return ctx.React("⛔")
			}
			_ = rupaSetChat(db, ctx.ChatJID().String(), enabled)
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
		return ctx.SendText(fmt.Sprintf("📊 Rupa: %.1f MB / 100 MB", float64(total)/(1024*1024)))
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
	rupaEnqueue(ctx, raw, true)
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

func rupaEnqueue(ctx *core.Context, line string, forced bool) {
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
	delay := rupaDebounce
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

func rupaObserve(evt any) {
	msg, ok := evt.(*events.Message)
	if !ok || msg == nil || msg.Message == nil {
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
	text := strings.TrimSpace(core.ExtractText(msg.Message))
	mentioned := false
	if rupaClient != nil && rupaClient.Store.ID != nil {
		mentioned = strings.Contains(text, "@"+rupaClient.Store.ID.User)
	}
	if !enabled && !mentioned {
		return
	}

	ctx := &core.Context{Client: rupaClient, Message: msg, Store: rupaCurrentStore()}
	line := text
	if line == "" {
		switch {
		case msg.Message.GetImageMessage() != nil:
			line = "[imagen] " + rupaMediaHint(ctx, "image")
		case msg.Message.GetStickerMessage() != nil:
			line = "[sticker] " + rupaMediaHint(ctx, "sticker")
			if enabled {
				go func() {
					defer func() { _ = recover() }()
					rupaMaybeSteal(ctx, db, msg)
				}()
			}
		case msg.Message.GetAudioMessage() != nil:
			line = "[audio] " + rupaMediaHint(ctx, "audio")
		case msg.Message.GetVideoMessage() != nil:
			line = "[video]"
		default:
			return
		}
	}
	rupaEnqueue(ctx, line, mentioned)
}

func wagoIsGroupJID(j types.JID) bool { return strings.HasSuffix(j.String(), "@g.us") }

func rupaObserveStatus(db *sql.DB, msg *events.Message) {
	summary := strings.TrimSpace(core.ExtractText(msg.Message))
	if summary == "" {
		summary = "[estado multimedia]"
	}
	author := msg.Info.Sender.String()
	liked := false
	if decision, err := rupaLLM("Estado de " + author + ": " + summary + "\n¿Te gusta? Responde SOLO JSON: {\"like\":true/false}"); err == nil {
		liked = strings.Contains(strings.ToLower(decision), "\"like\":true")
	}
	_, _ = db.Exec(`INSERT INTO rupa_states(author,summary,liked,created,expires) VALUES(?,?,?,?,?)`,
		author, summary, rupaBoolInt(liked), time.Now().UnixMilli(), time.Now().Add(rupaStateTTL).UnixMilli())
	if !liked || rupaClient == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	reaction := rupaClient.BuildReaction(msg.Info.Chat, msg.Info.Sender, msg.Info.ID, "❤️")
	_, _ = rupaClient.SendMessage(ctx, msg.Info.Chat, reaction)
}

var (
	rupaDecide = func(prompt string) (rupaDecision, error) {
		raw, err := rupaLLM(prompt)
		return rupaParseDecision(raw), err
	}
	rupaBubbleDelay = 900 * time.Millisecond
	rupaTTSSem      = make(chan struct{}, 1)
)

func rupaRespond(ctx *core.Context, p *rupaPending) {
	db := rupaCurrentDB()
	if db == nil || len(p.Lines) == 0 {
		return
	}
	rupaPresence(rupaClient, p.Chat, true)
	defer rupaPresence(rupaClient, p.Chat, false)

	jid, number := rupaRealJID(ctx, rupaCurrentStore())
	name, opinion, affinity, interactions := rupaUser(db, jid)
	if name == "" {
		name = number
	}
	memories := rupaSearchMemories(db, strings.Join(p.Lines, " "), jid, 5)
	stickers := rupaStickerCatalog(db)
	perspective := rupaPerspective(db, p.Chat.String())
	owner := strings.Join(rupaOwnerJIDs(), ",")
	prompt := fmt.Sprintf(`CHAT: %s
PERSPECTIVA DE RUPA SOBRE ESTE CHAT: %s
USUARIO: %s (jid real: %s, nombre: %s, afinidad: %d, interacciones: %d, opinión: %s)
DUEÑO: %s (RUPA_OWNER_NAME=%s)
RECUERDOS: %s
STICKERS DISPONIBLES: %s
MENSAJES RECIENTES:
- %s

Decide si respondes. Devuelve SOLO JSON con:
{"action":"reply|ignore","text":"respuesta corta","bubbles":["burbuja1","burbuja2"],"react":"emoji opcional","sticker":"descripcion o vacio","voice":false,"mark":"hecho importante o vacio","importance":1,"perspective":"tu perspectiva actual de este chat"}
Regla: si no hay afinidad/cercanía o el tema no aporta, action="ignore". Si hablas, sé natural, breve y en personaje; no menciones SQLite ni que eres IA.`,
		p.Chat.String(), perspective, jid, jid, name, affinity, interactions, opinion, owner, rupaOwnerName(),
		strings.Join(memories, " | "), strings.Join(stickers, " | "), strings.Join(p.Lines, "\n- "))

	decision, err := rupaDecide(prompt)
	if err != nil {
		return
	}
	forceReply := func() {
		if p.Forced && decision.Action != "reply" {
			decision.Action = "reply"
			if decision.Text == "" && len(decision.Bubbles) == 0 {
				decision.Text = strings.Join(p.Lines, " ")
			}
		}
	}
	forceReply()
	for iter := 0; iter < 3 && decision.Action != "ignore" && decision.Search != ""; iter++ {
		found := rupaSearchMemories(db, decision.Search, jid, 5)
		prompt += "\nHERRAMIENTA buscar_historial: " + strings.Join(found, " | ")
		decision, err = rupaDecide(prompt)
		if err != nil {
			return
		}
		forceReply()
	}
	if decision.Action == "ignore" {
		return
	}
	if decision.Perspective != "" {
		rupaSetPerspective(db, p.Chat.String(), decision.Perspective)
	}
	if decision.Mark != "" {
		rupaInvalidateSimilar(db, decision.Mark)
		rupaAddMemory(db, jid, p.Chat.String(), decision.Mark, decision.Importance, rupaEmbed(decision.Mark))
	}
	if decision.React != "" {
		_ = ctx.React(decision.React)
	}
	if decision.Sticker != "" {
		rupaSendSticker(ctx, db, decision.Sticker)
	}
	if decision.Voice {
		select {
		case rupaTTSSem <- struct{}{}:
			if ogg, err := rupaTTSOgg(decision.Text); err == nil {
				_ = ctx.SendAudio(ogg, "audio/ogg; codecs=opus", true, uint32(len(ogg)/12000)+1)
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
	if len(bubbles) > 3 {
		bubbles = bubbles[:3]
	}
	for i, b := range bubbles {
		if i > 0 {
			time.Sleep(rupaBubbleDelay)
		}
		_ = ctx.SendText(strings.TrimSpace(b))
	}
	rupaTouchUser(db, jid, name, 1)
}

func rupaMediaHint(ctx *core.Context, kind string) string {
	data, err := ctx.DownloadMedia()
	if err != nil || len(data) == 0 {
		return "(no disponible)"
	}
	switch kind {
	case "audio":
		if text, err := transTranscribir(data); err == nil && text != "" {
			return text
		}
	case "image", "sticker":
		if rupaVision != nil && llmAvailable() {
			url := "data:image/webp;base64," + base64.StdEncoding.EncodeToString(data)
			if desc, err := rupaVision(url, "Describe brevemente qué muestra esta imagen o sticker."); err == nil && desc != "" {
				return desc
			}
		}
	}
	return "(sin detalle)"
}

func rupaGroupInfo(ctx *core.Context) *types.GroupInfo {
	info, _ := wagoGroupInfo(ctx)
	return info
}
