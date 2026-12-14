// tickets.go: addon .tk para dejar reportes de problemas con resumen por LLM.
package addons

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"

	"whatsbot-go/internal/core"
)

const (
	tkSessionTTL = 3 * time.Minute
	tkMaxLines   = 120
	tkMaxChars   = 24000
	tkMaxTickets = 100
)

type tkTicket struct {
	ID      int64  `json:"id"`
	Chat    string `json:"chat"`
	Sender  string `json:"sender"`
	Title   string `json:"title"`
	Body    string `json:"body"`
	Created int64  `json:"created"`
}

type tkData struct {
	NextID  int64      `json:"nextId"`
	Tickets []tkTicket `json:"tickets"`
}

type tkSession struct {
	Chat    types.JID
	Sender  types.JID
	Lines   []string
	Handler uint32
	Timer   *time.Timer
	mu      sync.Mutex
}

var (
	tkMu        sync.Mutex
	tkState     = tkData{NextID: 1}
	tkSessions  = map[string]*tkSession{}
	tkNow       = time.Now
	tkPath      = func() string { return core.DataPath("assets", "tickets.json") }
	tkSummarize = tkSummarizeLLM
)

type Tickets struct{}

func init() {
	core.Register(Tickets{})
}

func (Tickets) Commands() []string { return []string{"tk", "ticket"} }
func (Tickets) IsHeavy() bool      { return true }

func tkLoad() {
	raw, err := os.ReadFile(tkPath())
	if err != nil {
		tkMu.Lock()
		tkState = tkData{NextID: 1}
		tkMu.Unlock()
		return
	}
	var data tkData
	if err := json.Unmarshal(raw, &data); err != nil {
		slog.Error("❌ [tk] tickets.json corrupto, iniciando vacío", "error", err)
		tkMu.Lock()
		tkState = tkData{NextID: 1}
		tkMu.Unlock()
		return
	}
	if data.NextID <= 0 {
		data.NextID = 1
	}
	tkMu.Lock()
	tkState = data
	tkMu.Unlock()
}

func tkSave() {
	tkMu.Lock()
	snapshot := tkData{NextID: tkState.NextID, Tickets: append([]tkTicket(nil), tkState.Tickets...)}
	tkMu.Unlock()
	if err := core.WriteJSON(tkPath(), snapshot); err != nil {
		slog.Error("❌ [tk] no se pudo guardar", "error", err)
	}
}

var tkSummarySystem = `Eres el asistente de un bot de WhatsApp. El usuario describe un problema técnico para que el desarrollador lo corrija.
Devuelve SOLO un JSON válido con: {"title":"titulo corto","body":"descripcion completa y accionable"}.
Conserva TODOS los detalles importantes: comandos usados, mensajes de error, archivos, pasos para reproducirlo y lo que esperaba el usuario.
No recortes ni resumas en exceso: el desarrollador necesita el contexto completo. No inventes datos. No incluyas markdown.
El campo "title" está limitado a 120 caracteres; el "body" puede ser tan largo como sea necesario.`

func tkSummarizeLLM(lines []string) (string, string) {
	if !llmAvailable() {
		return tkFallbackSummary(lines)
	}
	temp := 0.2
	content, err := llmChat(context.Background(), llmRequest{
		Messages: []any{
			map[string]any{"role": "system", "content": tkSummarySystem},
			map[string]any{"role": "user", "content": strings.Join(lines, "\n")},
		},
		Temperature: &temp,
		MaxTokens:   8192,
		Timeout:     90 * time.Second,
	})
	if err != nil {
		slog.Warn("[tk] LLM no disponible, usando resumen simple", "error", err)
		return tkFallbackSummary(lines)
	}
	var parsed struct {
		Title string `json:"title"`
		Body  string `json:"body"`
	}
	content = strings.TrimSpace(strings.ReplaceAll(strings.ReplaceAll(content, "```json", ""), "```", ""))
	if err := json.Unmarshal([]byte(content), &parsed); err == nil && strings.TrimSpace(parsed.Title) != "" {
		return tkCut(parsed.Title, 120), tkCut(parsed.Body, tkMaxChars)
	}
	return tkFallbackSummary(lines)
}

func tkFallbackSummary(lines []string) (string, string) {
	if len(lines) == 0 {
		return "(sin descripción)", ""
	}
	title := tkCut(strings.TrimSpace(lines[0]), 80)
	if title == "" {
		title = "(sin título)"
	}
	return title, tkCut(strings.Join(lines, "\n"), tkMaxChars)
}

func tkKey(chat, sender types.JID) string { return chat.String() + "|" + sender.String() }

func tkStartSession(ctx *core.Context) error {
	if ctx.Client == nil {
		return ctx.React("❌")
	}
	key := tkKey(ctx.ChatJID(), ctx.SenderJID())
	tkMu.Lock()
	if old, ok := tkSessions[key]; ok {
		if old.Timer != nil {
			old.Timer.Stop()
		}
		ctx.Client.RemoveEventHandler(old.Handler)
		delete(tkSessions, key)
	}
	tkMu.Unlock()

	s := &tkSession{Chat: ctx.ChatJID(), Sender: ctx.SenderJID()}
	client := ctx.Client
	s.Handler = client.AddEventHandler(func(evt any) {
		msg, ok := evt.(*events.Message)
		if !ok || msg == nil || msg.Message == nil {
			return
		}
		if msg.Info.Chat.ToNonAD() != s.Chat.ToNonAD() {
			return
		}
		if msg.Info.Sender.ToNonAD() != s.Sender.ToNonAD() &&
			(msg.Info.SenderAlt.IsEmpty() || msg.Info.SenderAlt.ToNonAD() != s.Sender.ToNonAD()) {
			return
		}
		text := strings.TrimSpace(core.ExtractText(msg.Message))
		if text == "" {
			return
		}
		s.mu.Lock()
		if len(s.Lines) < tkMaxLines {
			s.Lines = append(s.Lines, tkCut(text, 1000))
		}
		s.mu.Unlock()
	})
	s.Timer = time.AfterFunc(tkSessionTTL, func() { tkFinish(ctx.Client, key, true) })

	tkMu.Lock()
	tkSessions[key] = s
	tkMu.Unlock()
	return ctx.SendText("🎫 *Ticket abierto*\nCuéntame el problema en los próximos mensajes y termina con `.tk ok`.\n_(se cierra solo en 3 minutos)_")
}

func tkFinish(client interface {
	RemoveEventHandler(uint32) bool
}, key string, auto bool) *tkTicket {
	tkMu.Lock()
	s, ok := tkSessions[key]
	if ok {
		delete(tkSessions, key)
	}
	tkMu.Unlock()
	if !ok {
		return nil
	}
	if s.Timer != nil {
		s.Timer.Stop()
	}
	client.RemoveEventHandler(s.Handler)
	s.mu.Lock()
	lines := append([]string(nil), s.Lines...)
	s.mu.Unlock()
	filtered := make([]string, 0, len(lines))
	for _, line := range lines {
		t := strings.TrimSpace(line)
		if strings.HasPrefix(t, ".") || strings.HasPrefix(t, "!") {
			continue
		}
		filtered = append(filtered, t)
	}
	if len(filtered) == 0 {
		return nil
	}
	title, body := tkSummarize(filtered)
	item, err := tkCreate(s.Chat, s.Sender, title, body)
	if err != nil {
		slog.Error("❌ [tk] no se pudo guardar", "error", err)
		return nil
	}
	return &item
}

func tkCreate(chat, sender types.JID, title, body string) (tkTicket, error) {
	tkLoad()
	tkMu.Lock()
	if len(tkState.Tickets) >= tkMaxTickets {
		tkMu.Unlock()
		return tkTicket{}, fmt.Errorf("límite de tickets alcanzado")
	}
	item := tkTicket{
		ID:      tkState.NextID,
		Chat:    chat.String(),
		Sender:  sender.String(),
		Title:   title,
		Body:    body,
		Created: tkNow().UnixMilli(),
	}
	tkState.NextID++
	tkState.Tickets = append(tkState.Tickets, item)
	tkMu.Unlock()
	tkSave()
	return item, nil
}

func (Tickets) Handle(ctx *core.Context) error {
	if ctx == nil {
		return nil
	}
	sub := "c"
	if len(ctx.Args) > 0 {
		sub = strings.ToLower(ctx.Args[0])
	}

	switch {
	case sub == "c" || sub == "chat" || sub == "new":
		return tkStartSession(ctx)
	case sub == "ok" || sub == "done":
		key := tkKey(ctx.ChatJID(), ctx.SenderJID())
		tkMu.Lock()
		_, active := tkSessions[key]
		tkMu.Unlock()
		if !active {
			return ctx.SendText("❌ No tienes un ticket abierto.")
		}
		var item *tkTicket
		if ctx.Client != nil {
			item = tkFinish(ctx.Client, key, false)
		}
		if item == nil {
			return ctx.SendText("✅ Ticket registrado. El desarrollador lo revisará.")
		}
		return ctx.SendText(fmt.Sprintf("✅ *Ticket #%d guardado:* %s\n\n%s", item.ID, item.Title, tkCut(item.Body, 800)))
	case sub == "cancel":
		key := tkKey(ctx.ChatJID(), ctx.SenderJID())
		tkMu.Lock()
		if s, ok := tkSessions[key]; ok {
			if s.Timer != nil {
				s.Timer.Stop()
			}
			if ctx.Client != nil {
				ctx.Client.RemoveEventHandler(s.Handler)
			}
			delete(tkSessions, key)
		}
		tkMu.Unlock()
		return ctx.SendText("🗑️ Ticket cancelado.")
	case sub == "a" || sub == "all" || sub == "list":
		return tkList(ctx)
	case sub == "e" || sub == "del" || sub == "rm" || sub == "delete":
		return tkDelete(ctx)
	default:
		return ctx.SendText(tkHelp(ctx))
	}
}

func tkList(ctx *core.Context) error {
	tkLoad()
	tkMu.Lock()
	items := append([]tkTicket(nil), tkState.Tickets...)
	tkMu.Unlock()
	if len(items) == 0 {
		return ctx.SendText("🎫 No hay tickets pendientes.")
	}
	sort.SliceStable(items, func(i, j int) bool { return items[i].ID < items[j].ID })
	lines := make([]string, 0, len(items))
	for _, it := range items {
		lines = append(lines, fmt.Sprintf("*#%d* %s\n   %s", it.ID, it.Title, tkCut(it.Body, 160)))
	}
	return ctx.SendText("🎫 *Tickets pendientes (" + strconv.Itoa(len(items)) + "):*\n\n" + strings.Join(lines, "\n\n"))
}

func tkDelete(ctx *core.Context) error {
	if !saIsOwner(ctx) {
		return ctx.React("⛔")
	}
	num := 0
	if len(ctx.Args) > 1 {
		num = tkParseInt(ctx.Args[1])
	}
	if num <= 0 {
		return ctx.SendText("Uso: `.tk e <número>`")
	}
	tkLoad()
	tkMu.Lock()
	found := -1
	for i, it := range tkState.Tickets {
		if it.ID == int64(num) {
			found = i
			break
		}
	}
	if found >= 0 {
		tkState.Tickets = append(tkState.Tickets[:found], tkState.Tickets[found+1:]...)
	}
	tkMu.Unlock()
	if found < 0 {
		return ctx.SendText("❌ No existe el ticket #" + strconv.Itoa(num))
	}
	tkSave()
	return ctx.SendText("🗑️ Ticket #" + strconv.Itoa(num) + " eliminado.")
}

func tkHelp(ctx *core.Context) string {
	p := ".tk"
	if ctx != nil && strings.TrimSpace(ctx.Prefix+ctx.Command) != "" {
		p = strings.TrimSpace(ctx.Prefix + ctx.Command)
	}
	return "🎫 *Tickets*\n\n" +
		"• `" + p + " c` — abre un chat para explicar el problema\n" +
		"• `" + p + " ok` — cierra y guarda el ticket\n" +
		"• `" + p + " a` — ver tickets pendientes\n" +
		"• `" + p + " e <n>` — borrar ticket (solo dueño)"
}

func tkParseInt(s string) int {
	n, err := strconv.Atoi(strings.TrimSpace(s))
	if err != nil {
		return 0
	}
	return n
}

func tkCut(s string, max int) string {
	r := []rune(strings.TrimSpace(s))
	if len(r) <= max {
		return string(r)
	}
	return string(r[:max])
}
