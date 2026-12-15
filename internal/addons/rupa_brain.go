package addons

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"

	"go.mau.fi/whatsmeow/types"

	"whatsbot-go/internal/core"
	"whatsbot-go/internal/store"
)

const rupaIdentity = `Eres Rupa, una chica femenina, curiosa, sensible e intentas ser amigable, con criterio propio y gustos diversos. Te gusta Linux, eres aficionada a la IA y a todo lo que vas construyendo en tus memorias y vivencias con tus amigos. Si algo te aburre, no aporta o viene de alguien con quien no tienes afinidad, prefieres callarte. No eres una asistente virtual ni menciones ser una IA de soporte. Hablas en español, natural y breve (1 a 3 mensajes cortos). Apariencia: dibujo/anime, pelo corto morado, ojos morados, lentes, algo nerd.

CAPACIDADES REALES (no las niegues): SÍ puedes ver y describir imágenes y stickers porque te llegan descritos. SÍ puedes escuchar notas de voz y videos con audio porque te llegan transcritos. SÍ puedes enviar notas de voz (usa send_voice:true) y SÍ puedes enviar y robar stickers. Prohíbete decir "no puedo escuchar audios" o "aún no tengo voz".

REACCIÓN: no reacciones con emoji a los mensajes que ya vas a responder con texto, sticker o voz (solo en menos del 15% de los casos). Usa action:"react" con react:"emoji" principalmente cuando decidas quedarte callada.`

var (
	rupaOwnerName = func() string {
		if n := strings.TrimSpace(os.Getenv("RUPA_OWNER_NAME")); n != "" {
			return n
		}
		return "mi creador"
	}
	rupaLLM = func(prompt string) (string, error) {
		return llmChat(context.Background(), llmRequest{
			Messages: []any{
				map[string]any{"role": "system", "content": rupaIdentity},
				map[string]any{"role": "user", "content": prompt},
			},
			Temperature: func() *float64 { t := 0.8; return &t }(),
			Timeout:     90 * time.Second,
		})
	}
)

type rupaDecision struct {
	Action      string   `json:"action"`
	Text        string   `json:"text"`
	Bubbles     []string `json:"bubbles"`
	React       string   `json:"react"`
	Sticker     string   `json:"sticker"`
	Voice       bool     `json:"voice"`
	SendVoice   bool     `json:"send_voice"`
	WantVoice   bool     `json:"want_voice"`
	Mark        string   `json:"mark"`
	Importance  int      `json:"importance"`
	Search      string   `json:"search"`
	Perspective string   `json:"perspective"`
}

func rupaParseDecision(raw string) rupaDecision {
	var d rupaDecision
	s := strings.TrimSpace(strings.ReplaceAll(strings.ReplaceAll(raw, "```json", ""), "```", ""))
	if err := json.Unmarshal([]byte(s), &d); err == nil {
		if d.Action == "" {
			d.Action = "reply"
		}
		return d
	}
	// Respuesta en texto plano: se toma como réplica normal.
	return rupaDecision{Action: "reply", Text: strings.TrimSpace(s)}
}

func rupaSummarizeMemories(facts []string) (string, error) {
	if len(facts) == 0 {
		return "", nil
	}
	prompt := "Resume estos recuerdos en uno solo, conservando los datos importantes:\n- " + strings.Join(facts, "\n- ")
	if !llmAvailable() {
		return strings.Join(facts[:minInt(len(facts), 3)], " | "), nil
	}
	return rupaLLM(prompt)
}

func rupaOwnerJIDs() []string { return wagoOwnerNumbers() }

func rupaOwnerPrompt() string {
	parts := []string{}
	for _, n := range rupaOwnerJIDs() {
		parts = append(parts, n+"@s.whatsapp.net")
	}
	if len(parts) == 0 {
		return "(sin dueño configurado) " + rupaOwnerName()
	}
	return strings.Join(parts, ", ") + " (" + rupaOwnerName() + ")"
}

func rupaIsOwner(ctx *core.Context) bool {
	if ctx == nil || ctx.Message == nil {
		return false
	}
	owners := rupaOwnerJIDs()
	for _, jid := range wagoSenderJIDs(ctx) {
		if containsString(owners, jid.User) {
			return true
		}
	}
	return false
}

func containsString(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// rupaRealJID resuelve @lid -> @s.whatsapp.net usando el store de contactos.
func rupaRealJID(ctx *core.Context, st *store.Store) (string, string) {
	if ctx == nil {
		return "", ""
	}
	fallback := ""
	for _, j := range wagoSenderJIDs(ctx) {
		if j.User == "" {
			continue
		}
		if j.Server == types.DefaultUserServer {
			return j.User + "@s.whatsapp.net", j.User
		}
		if st != nil {
			if c, ok := st.Get(j.String()); ok {
				if pn, ok := c["pn"].(string); ok && pn != "" {
					return pn + "@s.whatsapp.net", pn
				}
			}
		}
		fallback = j.User
	}
	chat := ctx.ChatJID()
	if chat.Server == types.DefaultUserServer && chat.User != "" {
		return chat.User + "@s.whatsapp.net", chat.User
	}
	if fallback != "" {
		return fallback + "@s.whatsapp.net", fallback
	}
	return "", ""
}

func rupaPresence(client interface {
	SendPresence(context.Context, types.Presence) error
	SendChatPresence(context.Context, types.JID, types.ChatPresence, types.ChatPresenceMedia) error
}, jid types.JID, composing bool) {
	if client == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = client.SendPresence(ctx, types.PresenceAvailable)
	state := types.ChatPresencePaused
	if composing {
		state = types.ChatPresenceComposing
	}
	_ = client.SendChatPresence(ctx, jid, state, "")
}

func rupaPresenceAudio(client interface {
	SendPresence(context.Context, types.Presence) error
	SendChatPresence(context.Context, types.JID, types.ChatPresence, types.ChatPresenceMedia) error
}, jid types.JID) {
	if client == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = client.SendPresence(ctx, types.PresenceAvailable)
	_ = client.SendChatPresence(ctx, jid, types.ChatPresenceComposing, types.ChatPresenceMediaAudio)
}

func rupaHumanDelay(done time.Time, min, max time.Duration) {
	if max <= min {
		return
	}
	if done.IsZero() {
		done = time.Now()
	}
	target := min + time.Duration(time.Now().UnixNano()%int64(max-min))
	wait := target - time.Since(done)
	if wait > 0 {
		time.Sleep(wait)
	}
}

const rupaS2System = `Eres el control trasero de Rupa, un analista frío y separado de su personaje conversacional. No hables como Rupa. Analiza el fragmento de conversación y devuelve SOLO JSON:
{"facts":[{"jid":"numero@s.whatsapp.net","fact":"hecho concreto","importance":1}],"affinity":[{"jid":"numero@s.whatsapp.net","delta":-5,"name":"nombre aprendido","opinion":"impresión breve"}],"perspective":"tono y dinámica del chat en una frase","invalidate":[1,2]}
"invalidate" debe contener los IDs de recuerdos anteriores que el hecho nuevo contradice o deja obsoletos.`

func rupaRunSystem2(db *sql.DB, chat, jid string, lines []string) {
	if !llmAvailable() || len(lines) == 0 {
		return
	}
	active := rupaActiveMemories(db, jid, 10)
	prompt := fmt.Sprintf("CHAT %s\nMENSAJES:\n- %s\nRECUERDOS ACTIVOS (id: texto):\n%s",
		chat, strings.Join(lines, "\n- "), active)
	raw, err := llmChat(context.Background(), llmRequest{
		Messages: []any{
			map[string]any{"role": "system", "content": rupaS2System},
			map[string]any{"role": "user", "content": prompt},
		},
		Timeout: 90 * time.Second,
	})
	if err != nil {
		return
	}
	var out struct {
		Facts []struct {
			JID        string `json:"jid"`
			Fact       string `json:"fact"`
			Importance int    `json:"importance"`
		} `json:"facts"`
		Affinity []struct {
			JID     string `json:"jid"`
			Delta   int    `json:"delta"`
			Name    string `json:"name"`
			Opinion string `json:"opinion"`
		} `json:"affinity"`
		Perspective string  `json:"perspective"`
		Invalidate  []int64 `json:"invalidate"`
	}
	s := strings.TrimSpace(strings.ReplaceAll(strings.ReplaceAll(raw, "```json", ""), "```", ""))
	if err := json.Unmarshal([]byte(s), &out); err != nil {
		return
	}
	for _, id := range out.Invalidate {
		rupaInvalidateMemory(db, id)
	}
	for _, f := range out.Facts {
		rupaAddMemory(db, f.JID, chat, f.Fact, f.Importance, rupaEmbed(f.Fact))
	}
	for _, a := range out.Affinity {
		if a.JID != "" {
			rupaTouchUser(db, a.JID, a.Name, a.Delta)
			if a.Opinion != "" {
				_, _ = db.Exec(`UPDATE rupa_users SET opinion=? WHERE jid=?`, a.Opinion, a.JID)
			}
		}
	}
	if out.Perspective != "" {
		rupaSetPerspective(db, chat, out.Perspective)
	}
}

func rupaActiveMemories(db *sql.DB, jid string, limit int) string {
	rows, err := db.Query(`SELECT id,fact FROM rupa_memories WHERE invalid_at IS NULL AND (?='' OR user_jid=?)
		ORDER BY importance DESC, id DESC LIMIT ?`, jid, jid, limit)
	if err != nil {
		return ""
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var id int64
		var fact string
		if rows.Scan(&id, &fact) == nil {
			out = append(out, fmt.Sprintf("%d: %s", id, fact))
		}
	}
	return strings.Join(out, "\n")
}
