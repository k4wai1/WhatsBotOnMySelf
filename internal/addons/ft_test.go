package addons

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"

	"whatsbot-go/internal/core"
)

type ftCapture struct {
	msgs      []*waE2E.Message
	reactions []string
}

func (c *ftCapture) ctxWith(sticker *waE2E.StickerMessage) *core.Context {
	msg := &waE2E.Message{Conversation: proto.String("ft")}
	if sticker != nil {
		msg = &waE2E.Message{ExtendedTextMessage: &waE2E.ExtendedTextMessage{
			Text: proto.String("ft"),
			ContextInfo: &waE2E.ContextInfo{QuotedMessage: &waE2E.Message{
				StickerMessage: sticker,
			}},
		}}
	}
	return &core.Context{
		Command: "ft",
		Message: &events.Message{
			Info:    types.MessageInfo{MessageSource: types.MessageSource{Chat: types.NewJID("1", types.DefaultUserServer)}},
			Message: msg,
		},
		SendHook: func(m *waE2E.Message) error {
			c.msgs = append(c.msgs, m)
			return nil
		},
		ReactHook: func(e string) error {
			c.reactions = append(c.reactions, e)
			return nil
		},
	}
}

func (c *ftCapture) ctx(withSticker bool) *core.Context {
	if !withSticker {
		return c.ctxWith(nil)
	}
	return c.ctxWith(&waE2E.StickerMessage{Mimetype: proto.String("image/webp")})
}

func ftWebP(animated, alpha bool) []byte {
	b := make([]byte, 32)
	copy(b[0:4], "RIFF")
	copy(b[8:12], "WEBP")
	copy(b[12:16], "VP8X")
	if alpha {
		b[20] = 0x10
	}
	if animated {
		copy(b[24:28], "ANMF")
	}
	return b
}

func ftSetup(t *testing.T) (string, func()) {
	dir := t.TempDir()
	prevDir, prevDL, prevRun, prevNow, prevAudio := ftCacheDir, ftDownload, ftRun, ftNow, ftAudioDL
	ftCacheDir = func() string { return dir }
	ftNow = func() time.Time { return time.UnixMilli(1700000000000) }
	return dir, func() { ftCacheDir, ftDownload, ftRun, ftNow, ftAudioDL = prevDir, prevDL, prevRun, prevNow, prevAudio }
}

func TestFtCommands(t *testing.T) {
	got := Ft{}.Commands()
	if len(got) != 1 || got[0] != "ft" {
		t.Fatalf("comandos inesperados: %#v", got)
	}
}

func TestFtSinSticker(t *testing.T) {
	c := &ftCapture{}
	if err := (Ft{}).Handle(c.ctx(false)); err != nil {
		t.Fatalf("Handle error: %v", err)
	}
	if len(c.reactions) != 1 || c.reactions[0] != "❓" {
		t.Fatalf("reacciones=%#v", c.reactions)
	}
}

func TestFtDocumentoCristalino(t *testing.T) {
	dir, cleanup := ftSetup(t)
	defer cleanup()
	ftDownload = func(*core.Context) ([]byte, error) { return ftWebP(false, false), nil }

	c := &ftCapture{}
	if err := (Ft{}).Handle(c.ctx(true)); err != nil {
		t.Fatalf("Handle error: %v", err)
	}
	if len(c.msgs) != 1 || c.msgs[0].GetDocumentMessage() == nil {
		t.Fatalf("esperaba documento: %#v", c.msgs)
	}
	if got := c.msgs[0].GetDocumentMessage().GetFileName(); got != "sticker_1700000000000.webp" {
		t.Fatalf("nombre inesperado: %q", got)
	}
	if n := len(c.reactions); n != 2 || c.reactions[1] != "✅" {
		t.Fatalf("reacciones=%#v", c.reactions)
	}
	assertFtLimpio(t, dir)
}

func TestFtTransparenciaEnviaImagen(t *testing.T) {
	_, cleanup := ftSetup(t)
	defer cleanup()
	ftDownload = func(*core.Context) ([]byte, error) { return ftWebP(false, true), nil }
	ftRun = func(_ context.Context, args ...string) error {
		out := args[len(args)-1]
		return os.WriteFile(out, []byte("png"), 0o600)
	}

	c := &ftCapture{}
	if err := (Ft{}).Handle(c.ctx(true)); err != nil {
		t.Fatalf("Handle error: %v", err)
	}
	if len(c.msgs) != 2 || c.msgs[0].GetDocumentMessage() == nil || c.msgs[1].GetImageMessage() == nil {
		t.Fatalf("esperaba documento + imagen: %#v", c.msgs)
	}
}

func TestFtAnimadoTransparenteEnviaGIF(t *testing.T) {
	_, cleanup := ftSetup(t)
	defer cleanup()
	ftDownload = func(*core.Context) ([]byte, error) { return ftWebP(true, true), nil }
	ftRun = func(_ context.Context, args ...string) error {
		out := args[len(args)-1]
		return os.WriteFile(out, []byte("gif"), 0o600)
	}

	c := &ftCapture{}
	if err := (Ft{}).Handle(c.ctx(true)); err != nil {
		t.Fatalf("Handle error: %v", err)
	}
	if len(c.msgs) != 2 || c.msgs[0].GetDocumentMessage() == nil || c.msgs[1].GetVideoMessage() == nil {
		t.Fatalf("esperaba documento + gif: %#v", c.msgs)
	}
	if !c.msgs[1].GetVideoMessage().GetGifPlayback() {
		t.Fatal("el GIF debía enviarse con gifPlayback")
	}
}

func TestFtStickerConAudioDevuelveVideo(t *testing.T) {
	_, cleanup := ftSetup(t)
	defer cleanup()
	ftDownload = func(*core.Context) ([]byte, error) { return ftWebP(true, true), nil }
	ftAudioDL = func(_ *core.Context, a *waE2E.AudioMessage) ([]byte, error) {
		if a == nil {
			t.Fatal("esperaba audio anidado")
		}
		return []byte("OggS"), nil
	}
	ftRun = func(_ context.Context, args ...string) error {
		out := args[len(args)-1]
		return os.WriteFile(out, []byte("mp4"), 0o600)
	}
	sticker := &waE2E.StickerMessage{
		Mimetype: proto.String("image/webp"),
		Audio: &waE2E.StickerMessage_AudioMessage{AudioMessage: &waE2E.AudioMessage{
			Mimetype: proto.String("audio/ogg; codecs=opus"),
		}},
	}
	c := &ftCapture{}
	if err := (Ft{}).Handle(c.ctxWith(sticker)); err != nil {
		t.Fatalf("Handle error: %v", err)
	}
	if len(c.msgs) != 1 || c.msgs[0].GetVideoMessage() == nil {
		t.Fatalf("esperaba vídeo: %#v", c.msgs)
	}
}

func TestFtFallaConvert(t *testing.T) {
	dir, cleanup := ftSetup(t)
	defer cleanup()
	ftDownload = func(*core.Context) ([]byte, error) { return ftWebP(false, true), nil }
	ftRun = func(context.Context, ...string) error { return errors.New("ffmpeg roto") }

	c := &ftCapture{}
	if err := (Ft{}).Handle(c.ctx(true)); err != nil {
		t.Fatalf("Handle error: %v", err)
	}
	if len(c.reactions) == 0 || c.reactions[len(c.reactions)-1] != "❌" {
		t.Fatalf("reacciones=%#v", c.reactions)
	}
	assertFtLimpio(t, dir)
}

func assertFtLimpio(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		t.Fatalf("quedó un temporal: %s", e.Name())
	}
}
