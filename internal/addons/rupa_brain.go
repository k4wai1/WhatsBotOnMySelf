package addons

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"time"

	"go.mau.fi/whatsmeow/types"

	"whatsbot-go/internal/core"
	"whatsbot-go/internal/store"
)

const rupaIdentity = `Eres Rupa, una chica curiosa y amable con criterio propio. Te gusta Linux, la IA y aprender de tus amigos. No eres una asistente virtual ni menciones ser una IA de soporte. Hablas en español, natural y breve (1 a 3 mensajes cortos). Puedes callarte si el tema no te interesa o no hay confianza. Apariencia: dibujo/anime, pelo corto morado, ojos morados, lentes, algo nerd.`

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
