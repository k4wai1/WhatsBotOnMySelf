package addons

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"

	"whatsbot-go/internal/core"
)

type tkCapture struct {
	texts     []string
	reactions []string
}

type tkClientStub struct{}

func (tkClientStub) RemoveEventHandler(uint32) bool { return true }

func tkNewCtx(c *tkCapture, jid, cmd string, args ...string) *core.Context {
	chat, _ := types.ParseJID(jid)
	msg := &events.Message{
		Info:    types.MessageInfo{MessageSource: types.MessageSource{Chat: chat, Sender: chat}},
		Message: &waE2E.Message{Conversation: proto.String(cmd)},
	}
	return &core.Context{
		Command: cmd,
		Args:    args,
		Message: msg,
		SendHook: func(m *waE2E.Message) error {
			c.texts = append(c.texts, messageText(m))
			return nil
		},
		ReactHook: func(e string) error {
			c.reactions = append(c.reactions, e)
			return nil
		},
	}
}

func tkSetup(t *testing.T) {
	t.Helper()
	core.SetRoot(t.TempDir())
	tkPath = func() string { return filepath.Join(core.Root(), "assets", "tickets.json") }
	prevNow, prevSum := tkNow, tkSummarize
	tkNow = func() time.Time { return time.Date(2026, 12, 12, 12, 0, 0, 0, time.Local) }
	tkSummarize = func(lines []string) (string, string) { return "Título de prueba", strings.Join(lines, "\n") }
	t.Cleanup(func() {
		tkNow, tkSummarize = prevNow, prevSum
		tkMu.Lock()
		tkState = tkData{NextID: 1}
		for k, s := range tkSessions {
			if s.Timer != nil {
				s.Timer.Stop()
			}
			delete(tkSessions, k)
		}
		tkMu.Unlock()
	})
}

func TestTkCommands(t *testing.T) {
	got := Tickets{}.Commands()
	if len(got) != 2 || got[0] != "tk" || got[1] != "ticket" {
		t.Fatalf("comandos=%#v", got)
	}
}

func TestTkListaVacia(t *testing.T) {
	tkSetup(t)
	c := &tkCapture{}
	if err := (Tickets{}).Handle(tkNewCtx(c, "111@s.whatsapp.net", "tk", "a")); err != nil {
		t.Fatal(err)
	}
	if len(c.texts) != 1 || !strings.Contains(c.texts[0], "No hay tickets") {
		t.Fatalf("textos=%#v", c.texts)
	}
}

func TestTkCreaYListaTicket(t *testing.T) {
	tkSetup(t)
	chat, _ := types.ParseJID("111@s.whatsapp.net")
	key := tkKey(chat, chat)
	tkMu.Lock()
	tkSessions[key] = &tkSession{Chat: chat, Sender: chat, Lines: []string{"el addon .st falla con webp animado"}}
	tkMu.Unlock()
	tkFinish(tkClientStub{}, key, false)

	c := &tkCapture{}
	if err := (Tickets{}).Handle(tkNewCtx(c, "111@s.whatsapp.net", "tk", "a")); err != nil {
		t.Fatal(err)
	}
	if len(c.texts) != 1 || !strings.Contains(c.texts[0], "Título de prueba") || !strings.Contains(c.texts[0], "#1") {
		t.Fatalf("listado=%#v", c.texts)
	}
}

func TestTkSoloOwnerBorra(t *testing.T) {
	tkSetup(t)
	t.Setenv("OWNER_NUMBERS", "58412345678")
	if _, err := tkCreate(types.NewJID("111", types.DefaultUserServer), types.NewJID("111", types.DefaultUserServer), "prob", "detalle"); err != nil {
		t.Fatal(err)
	}

	noOwner := &tkCapture{}
	_ = (Tickets{}).Handle(tkNewCtx(noOwner, "111@s.whatsapp.net", "tk", "e", "1"))
	if len(noOwner.reactions) != 1 || noOwner.reactions[0] != "⛔" {
		t.Fatalf("reacciones=%#v", noOwner.reactions)
	}

	owner := &tkCapture{}
	_ = (Tickets{}).Handle(tkNewCtx(owner, "58412345678@s.whatsapp.net", "tk", "e", "1"))
	if len(owner.texts) != 1 || !strings.Contains(owner.texts[0], "eliminado") {
		t.Fatalf("textos=%#v", owner.texts)
	}
	lista := &tkCapture{}
	_ = (Tickets{}).Handle(tkNewCtx(lista, "111@s.whatsapp.net", "tk", "a"))
	if !strings.Contains(lista.texts[0], "No hay tickets") {
		t.Fatalf("no se borró: %#v", lista.texts)
	}
}
