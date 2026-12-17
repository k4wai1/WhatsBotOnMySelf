package addons

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"sync"
	"time"

	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"

	"whatsbot-go/internal/core"
)

type rupaProactiveSignal struct {
	Chat  types.JID
	JID   string
	Lines []string
	Kind  string
}

var (
	rupaProactiveMu      sync.Mutex
	rupaProactiveLast    = map[string]time.Time{}
	rupaProactiveNow     = func() time.Time { return time.Now() }
	rupaProactiveCollect = rupaProactiveCollectDefault
	rupaProactiveContext = rupaProactiveContextDefault
)

func rupaProactiveReset() {
	rupaProactiveMu.Lock()
	rupaProactiveLast = map[string]time.Time{}
	rupaProactiveMu.Unlock()
	rupaHistoryMu.Lock()
	rupaHistory = map[string][]rupaHistoryEntry{}
	rupaHistoryMu.Unlock()
}

func rupaProactiveContextDefault(chat, sender types.JID) *core.Context {
	return &core.Context{
		Client: rupaClient, Store: rupaCurrentStore(),
		Message: &events.Message{Info: types.MessageInfo{MessageSource: types.MessageSource{Chat: chat, Sender: sender}}},
	}
}

func rupaProactiveChatEnabled(db *sql.DB, chat types.JID) bool {
	if chat.String() == types.StatusBroadcastJID.String() {
		return false
	}
	if wagoIsGroupJID(chat) {
		return rupaChatEnabled(db, chat.String())
	}
	if !rupaIsDMChat(chat) {
		return false
	}
	return rupaSetting(db, "dms", false)
}

func rupaProactiveCollectDefault(db *sql.DB, since time.Time) []rupaProactiveSignal {
	out := []rupaProactiveSignal{}

	rupaHistoryMu.Lock()
	byChat := map[string][]rupaHistoryEntry{}
	for chat, entries := range rupaHistory {
		for _, e := range entries {
			if e.At.After(since) {
				byChat[chat] = append(byChat[chat], e)
			}
		}
	}
	rupaHistoryMu.Unlock()

	for chatStr, entries := range byChat {
		chat, err := types.ParseJID(chatStr)
		if err != nil || !rupaProactiveChatEnabled(db, chat) {
			continue
		}
		lines := make([]string, 0, len(entries))
		jid := ""
		for _, e := range entries {
			lines = append(lines, fmt.Sprintf("[%s] %s: %s", rupaStamp(e.At), e.Name, e.Content))
			if e.Author != "" {
				jid = e.Author
			}
		}
		out = append(out, rupaProactiveSignal{Chat: chat, JID: jid, Lines: lines, Kind: "actividad"})
	}

	minAffinity := rupaGetConfig().ProactiveMinAffinity
	rows, err := db.Query(`SELECT author,summary,created FROM rupa_states
		WHERE expires > ? AND created >= ? ORDER BY created DESC LIMIT 50`,
		time.Now().UnixMilli(), since.UnixMilli())
	if err == nil {
		for rows.Next() {
			var author, summary string
			var created int64
			if rows.Scan(&author, &summary, &created) != nil || strings.TrimSpace(summary) == "" {
				continue
			}
			_, _, affinity, _ := rupaUser(db, author)
			if affinity < minAffinity {
				continue
			}
			parsed, err := types.ParseJID(author)
			if err != nil || parsed.User == "" {
				continue
			}
			chat := types.JID{User: parsed.User, Server: types.DefaultUserServer}
			if !rupaProactiveChatEnabled(db, chat) {
				continue
			}
			out = append(out, rupaProactiveSignal{
				Chat: chat, JID: author,
				Lines: []string{fmt.Sprintf("[%s] %s: [estado] %s", rupaStamp(time.UnixMilli(created)), author, summary)},
				Kind:  "estado",
			})
		}
		_ = rows.Close()
	}
	return out
}

func rupaProactiveTick(db *sql.DB) {
	rupaProactiveTickAt(db, rupaProactiveNow())
}

func rupaProactiveTickAt(db *sql.DB, now time.Time) {
	cfg := rupaGetConfig()
	if db == nil || !cfg.ProactiveEnabled {
		return
	}
	cooldown := time.Duration(cfg.ProactiveCooldownMinutes) * time.Minute
	if cooldown <= 0 {
		return
	}

	since := now.Add(-cooldown)
	seen := map[string]struct{}{}
	for _, sig := range rupaProactiveCollect(db, since) {
		chatStr := sig.Chat.String()
		if _, dup := seen[chatStr]; dup {
			continue
		}
		seen[chatStr] = struct{}{}
		if !rupaProactiveChatEnabled(db, sig.Chat) || !rupaProactiveCooldownOK(chatStr, now, cooldown) {
			continue
		}
		rupaProactiveMark(chatStr, now)
		rupaProactiveEvaluate(db, sig)
	}
}

func rupaProactiveCooldownOK(chat string, now time.Time, cooldown time.Duration) bool {
	rupaProactiveMu.Lock()
	last := rupaProactiveLast[chat]
	rupaProactiveMu.Unlock()
	return last.IsZero() || now.Sub(last) >= cooldown
}

func rupaProactiveMark(chat string, now time.Time) {
	rupaProactiveMu.Lock()
	rupaProactiveLast[chat] = now
	rupaProactiveMu.Unlock()
}

func rupaProactivePrompt(db *sql.DB, sig rupaProactiveSignal, jid, name, opinion string, affinity, interactions int) string {
	if strings.TrimSpace(name) == "" {
		name = jid
	}
	memories := rupaSearchMemories(db, strings.Join(sig.Lines, " "), jid, 5)
	states := rupaActiveStates(db, []string{jid})
	stickers := rupaStickerCatalog(db)
	perspective := rupaPerspective(db, sig.Chat.String())
	return fmt.Sprintf(`CHAT: %s
MODO INICIATIVA PROPIA: nadie te ha escrito ahora. Evalúa en silencio si tienes algo natural, breve y oportuno que decir; si no, calla.
PERSPECTIVA DE RUPA SOBRE ESTE CHAT: %s
USUARIO: %s (jid real: %s, nombre: %s, afinidad: %d, interacciones: %d, opinión: %s)
DUEÑO: %s (%s)
RECUERDOS: %s
ESTADOS VIGENTES: %s
STICKERS DISPONIBLES: %s
SEÑAL QUE DISPARÓ ESTA EVALUACIÓN (%s):
- %s

Decide en silencio. Devuelve SOLO JSON con {"action":"reply|ignore","text":"respuesta corta","bubbles":["..."],"react":"","sticker":"","send_voice":false,"mark":"","importance":1,"perspective":"..."}.
Si no tienes nada natural que decir, devuelve SOLO {"action":"ignore"}.
%s`,
		sig.Chat.String(), perspective, name, jid, name, affinity, interactions, opinion,
		rupaOwnerPrompt(), rupaOwnerName(),
		strings.Join(memories, " | "), strings.Join(states, " | "), strings.Join(stickers, " | "),
		sig.Kind, strings.Join(sig.Lines, "\n- "), rupaGetConfig().System1Rules)
}

func rupaProactiveEvaluate(db *sql.DB, sig rupaProactiveSignal) {
	jid := sig.JID
	name, opinion, affinity, interactions := rupaUser(db, jid)
	if name == "" {
		name = jid
	}
	prompt := rupaProactivePrompt(db, sig, jid, name, opinion, affinity, interactions)

	llmCtx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	decision, err := rupaDecide(llmCtx, prompt)
	if err != nil || decision.Action != "reply" {
		return
	}

	sender, _ := types.ParseJID(jid)
	ctx := rupaProactiveContext(sig.Chat, sender)
	p := &rupaPending{Chat: sig.Chat, Sender: sender, Lines: sig.Lines}
	rupaDeliver(ctx, db, p, decision, llmCtx, time.Now())
}

func rupaDeliver(ctx *core.Context, db *sql.DB, p *rupaPending, decision rupaDecision, runCtx context.Context, start time.Time) {
	if decision.Action == "tool" || decision.Action == "ignore" {
		return
	}
	jid, number := rupaRealJID(ctx, rupaCurrentStore())
	name, _, _, _ := rupaUser(db, jid)
	if name == "" {
		name = number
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
		prob := rupaGetConfig().Tuning.VoiceReplyProbability
		if prob > 0 && time.Now().UnixNano()%1000 < int64(prob*1000) {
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
