package addons

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"

	"whatsbot-go/internal/core"
)

type anCapture struct {
	msgs      []*waE2E.Message
	reactions []string
}

func anCtx(args ...string) (*core.Context, *anCapture) {
	c := &anCapture{}
	ctx := &core.Context{
		Command: "an",
		Args:    args,
		Message: &events.Message{
			Info:    types.MessageInfo{MessageSource: types.MessageSource{Chat: types.NewJID("1", types.DefaultUserServer)}},
			Message: &waE2E.Message{Conversation: proto.String("an " + strings.Join(args, " "))},
		},
		SendHook:  func(m *waE2E.Message) error { c.msgs = append(c.msgs, m); return nil },
		ReactHook: func(e string) error { c.reactions = append(c.reactions, e); return nil },
	}
	return ctx, c
}

func anSetup(t *testing.T) (string, func()) {
	dir := t.TempDir()
	prevTemp, prevRun, prevLimit := anTemp, anRunner, anDocLimit
	anTemp = func() string { return dir }
	anDocLimit = 100
	return dir, func() { anTemp, anRunner, anDocLimit = prevTemp, prevRun, prevLimit }
}

func anFakeRunner() func(string, ...string) ([]byte, error) {
	return func(dir string, args ...string) ([]byte, error) {
		for _, a := range args {
			if a == "search" {
				return []byte(`{"items":[{"title":"Frieren","slug":"frieren","url":"https://jkanime.net/frieren/"}]}`), nil
			}
		}
		out := "Frieren - Episodio 01.mp4"
		if err := os.WriteFile(filepath.Join(dir, out), []byte("video-falso"), 0o600); err != nil {
			return nil, err
		}
		return []byte(`{"title":"Frieren","episodes":[{"number":1,"output":"` + out + `","resolution":"1920x1080","status":"ok"}]}`), nil
	}
}

func TestAnCommands(t *testing.T) {
	got := Anime{}.Commands()
	if len(got) != 2 || got[0] != "an" || got[1] != "anime" {
		t.Fatalf("comandos=%#v", got)
	}
}

func TestAnParseArgs(t *testing.T) {
	q, ep, c := anParseArgs([]string{"one", "piece", "5", "connections=8"})
	if q != "one piece" || ep != "5" || c != 8 {
		t.Fatalf("q=%q ep=%q c=%d", q, ep, c)
	}
}

func TestAnDescargaVideo(t *testing.T) {
	_, cleanup := anSetup(t)
	defer cleanup()
	anRunner = anFakeRunner()

	ctx, c := anCtx("frieren", "1")
	if err := (Anime{}).Handle(ctx); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	if len(c.msgs) != 1 || c.msgs[0].GetVideoMessage() == nil {
		t.Fatalf("esperaba vídeo: %#v", c.msgs)
	}
	if got := c.msgs[0].GetVideoMessage().GetCaption(); !strings.Contains(got, "Frieren") {
		t.Fatalf("caption=%q", got)
	}
}

func TestAnArchivoGrandeComoDocumento(t *testing.T) {
	_, cleanup := anSetup(t)
	defer cleanup()
	anDocLimit = 5
	anRunner = anFakeRunner()

	ctx, c := anCtx("frieren", "1")
	if err := (Anime{}).Handle(ctx); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	if len(c.msgs) != 1 || c.msgs[0].GetDocumentMessage() == nil {
		t.Fatalf("esperaba documento: %#v", c.msgs)
	}
}

func TestAnMenuYSeleccion(t *testing.T) {
	_, cleanup := anSetup(t)
	defer cleanup()
	anRunner = func(dir string, args ...string) ([]byte, error) {
		for _, a := range args {
			if a == "search" {
				return []byte(`{"items":[{"title":"Frieren","slug":"frieren","url":"u1","type":"Serie","status":"En emision"},{"title":"Frieren 2","slug":"frieren-2","url":"u2","type":"Serie","status":"Finalizado"}]}`), nil
			}
		}
		out := "Episodio 01.mp4"
		if err := os.WriteFile(filepath.Join(dir, out), []byte("video-falso"), 0o600); err != nil {
			return nil, err
		}
		return []byte(`{"title":"Frieren","episodes":[{"number":1,"output":"` + out + `","status":"ok"}]}`), nil
	}

	ctx1, c1 := anCtx("frieren")
	if err := (Anime{}).Handle(ctx1); err != nil {
		t.Fatalf("buscar: %v", err)
	}
	if len(c1.msgs) != 1 {
		t.Fatalf("menú=%#v", c1.msgs)
	}
	if c1.msgs[0].GetImageMessage() == nil && !strings.Contains(messageText(c1.msgs[0]), "Resultados de jkanime") {
		t.Fatalf("menú=%#v", c1.msgs)
	}

	ctx2, c2 := anCtx("1")
	if err := (Anime{}).Handle(ctx2); err != nil {
		t.Fatalf("seleccionar: %v", err)
	}
	if len(c2.msgs) != 1 || c2.msgs[0].GetVideoMessage() == nil {
		t.Fatalf("esperaba vídeo tras elegir: %#v", c2.msgs)
	}
}
