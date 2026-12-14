package addons

import (
	"strings"
	"testing"

	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"

	"whatsbot-go/internal/core"
)

type xstCapture struct {
	msgs      []*waE2E.Message
	reactions []string
}

func xstCtx(cmd string, args ...string) (*core.Context, *xstCapture) {
	c := &xstCapture{}
	ctx := &core.Context{
		Command: cmd,
		Args:    args,
		Message: &events.Message{
			Info:    types.MessageInfo{MessageSource: types.MessageSource{Chat: types.NewJID("1", types.DefaultUserServer)}},
			Message: &waE2E.Message{Conversation: proto.String(cmd + " " + strings.Join(args, " "))},
		},
		SendHook:  func(m *waE2E.Message) error { c.msgs = append(c.msgs, m); return nil },
		ReactHook: func(e string) error { c.reactions = append(c.reactions, e); return nil },
	}
	return ctx, c
}

func xstTweet() *twitterTweet {
	return &twitterTweet{Media: twitterMediaBag{Videos: []twitterMedia{{
		Type: "video", Variants: []twitterVariant{{URL: "https://video.twimg.com/x.mp4", ContentType: "video/mp4", Bitrate: 100}},
	}}}}
}

func TestXstCommands(t *testing.T) {
	got := Xst{}.Commands()
	if len(got) != 2 || got[0] != "xst" || got[1] != "xsa" {
		t.Fatalf("comandos=%#v", got)
	}
}

func TestXstVideoURL(t *testing.T) {
	if url := xstVideoURL(xstTweet()); url != "https://video.twimg.com/x.mp4" {
		t.Fatalf("url=%q", url)
	}
	if url := xstVideoURL(&twitterTweet{Media: twitterMediaBag{}}); url != "" {
		t.Fatalf("esperaba vacío, got=%q", url)
	}
}

func TestXstArgs(t *testing.T) {
	ctx, _ := xstCtx("xst", "https://x.com/u/status/123", "b", "f")
	flags, raw := xstArgs(ctx)
	if len(flags) != 2 || flags[0] != "b" || flags[1] != "f" {
		t.Fatalf("flags=%#v", flags)
	}
	if id, _ := twitterStatusID(raw); id == "" {
		t.Fatal("no detectó el status ID")
	}
}

func TestXstConvierteSinEnviarVideo(t *testing.T) {
	prevFetch, prevDL, prevSticker := xstFetch, xstDownload, xstSticker
	xstFetch = func(id string) (*twitterTweet, error) {
		if id != "123" {
			t.Fatalf("id=%q", id)
		}
		return xstTweet(), nil
	}
	xstDownload = func(url string, limite int64) ([]byte, error) {
		if url != "https://video.twimg.com/x.mp4" {
			t.Fatalf("url=%q", url)
		}
		return []byte("video-falso"), nil
	}
	var shape, mode string
	var stretch bool
	xstSticker = func(buf []byte, m string, crop, rev bool, sh, _, _, _ string, _ int, _ bool, st bool) ([]byte, error) {
		shape, mode, stretch = sh, m, st
		return []byte("RIFFfakeWEBP"), nil
	}
	t.Cleanup(func() { xstFetch, xstDownload, xstSticker = prevFetch, prevDL, prevSticker })

	ctx, c := xstCtx("xst", "https://x.com/u/status/123", "b", "f")
	if err := (Xst{}).Handle(ctx); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	if shape != "border" || mode != "fluid" || stretch {
		t.Fatalf("flags shape=%q mode=%q stretch=%v", shape, mode, stretch)
	}
	if len(c.msgs) != 1 || c.msgs[0].GetStickerMessage() == nil {
		t.Fatalf("esperaba solo sticker: %#v", c.msgs)
	}
	if len(c.reactions) == 0 || c.reactions[len(c.reactions)-1] != "✅" {
		t.Fatalf("reacciones=%#v", c.reactions)
	}
}

func TestXsaUsaMismoParser(t *testing.T) {
	prevFetch, prevDL, prevAudio := xstFetch, xstDownload, xstAudio
	xstFetch = func(string) (*twitterTweet, error) { return xstTweet(), nil }
	xstDownload = func(string, int64) ([]byte, error) { return []byte("video-falso"), nil }
	var args saArgs
	xstAudio = func(ctx *core.Context, video []byte, a saArgs) error {
		args = a
		return nil
	}
	t.Cleanup(func() { xstFetch, xstDownload, xstAudio = prevFetch, prevDL, prevAudio })

	ctx, c := xstCtx("xsa", "https://x.com/u/status/123", "s", "2", "3")
	if err := (Xst{}).Handle(ctx); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	if args.Shape != "spherical" || !args.Crop || args.Start != 2 || args.Duration != 3 {
		t.Fatalf("args=%+v", args)
	}
	if len(c.msgs) != 0 {
		t.Fatalf("xstAudio se encarga de enviar: %#v", c.msgs)
	}
}

func TestXstVideoURLVxtwitter(t *testing.T) {
	tw := &twitterTweet{MediaExtendedSnake: []twitterMedia{{
		Type: "gif", URL: "https://video.twimg.com/tweet_video/abc.mp4",
	}}}
	if url := xstVideoURL(tw); url != "https://video.twimg.com/tweet_video/abc.mp4" {
		t.Fatalf("url=%q", url)
	}
	if len(tw.medias()) != 1 {
		t.Fatalf("medias=%#v", tw.medias())
	}
}

func TestXsaFlagBorder(t *testing.T) {
	prevFetch, prevDL, prevAudio := xstFetch, xstDownload, xstAudio
	xstFetch = func(string) (*twitterTweet, error) { return xstTweet(), nil }
	xstDownload = func(string, int64) ([]byte, error) { return []byte("video-falso"), nil }
	var got saArgs
	xstAudio = func(_ *core.Context, _ []byte, a saArgs) error { got = a; return nil }
	t.Cleanup(func() { xstFetch, xstDownload, xstAudio = prevFetch, prevDL, prevAudio })

	ctx, _ := xstCtx("xsa", "https://x.com/u/status/123", "b")
	if err := (Xst{}).Handle(ctx); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	if got.Shape != "border" || got.Crop || got.Stretch {
		t.Fatalf("args=%+v", got)
	}
}

func TestXstConImagen(t *testing.T) {
	prevFetch, prevDL, prevStatic := xstFetch, xstDownload, xstStickerStatic
	xstFetch = func(string) (*twitterTweet, error) {
		return &twitterTweet{Media: twitterMediaBag{All: []twitterMedia{{
			Type: "photo", URL: "https://pbs.twimg.com/media/x.jpg",
		}}}}, nil
	}
	xstDownload = func(url string, _ int64) ([]byte, error) {
		if !strings.Contains(url, "pbs.twimg.com") {
			t.Fatalf("url=%q", url)
		}
		return []byte("imagen-falsa"), nil
	}
	var ext string
	xstStickerStatic = func(_ []byte, _ bool, _, _, _ string, _ int, e string, _ bool) ([]byte, error) {
		ext = e
		return []byte("RIFFfakeWEBP"), nil
	}
	t.Cleanup(func() { xstFetch, xstDownload, xstStickerStatic = prevFetch, prevDL, prevStatic })

	ctx, c := xstCtx("xst", "https://x.com/u/status/123", "b")
	if err := (Xst{}).Handle(ctx); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	if ext != "jpg" {
		t.Fatalf("ext=%q", ext)
	}
	if len(c.msgs) != 1 || c.msgs[0].GetStickerMessage() == nil {
		t.Fatalf("esperaba sticker estático: %#v", c.msgs)
	}
	if c.msgs[0].GetStickerMessage().GetIsAnimated() {
		t.Fatal("no debía ser animado")
	}
}

func TestXsaImagenSinAudio(t *testing.T) {
	prevFetch := xstFetch
	xstFetch = func(string) (*twitterTweet, error) {
		return &twitterTweet{Media: twitterMediaBag{All: []twitterMedia{{
			Type: "photo", URL: "https://pbs.twimg.com/media/x.jpg",
		}}}}, nil
	}
	t.Cleanup(func() { xstFetch = prevFetch })

	ctx, c := xstCtx("xsa", "https://x.com/u/status/123")
	if err := (Xst{}).Handle(ctx); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	if len(c.msgs) != 1 || !strings.Contains(messageText(c.msgs[0]), "no tiene audio") {
		t.Fatalf("textos=%#v", c.msgs)
	}
}
