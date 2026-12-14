// xst.go: convierte el vídeo de un tweet en sticker (.xst) o sticker con
// audio (.xsa) usando las mismas reglas de .st y .sa.
package addons

import (
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"whatsbot-go/internal/core"
)

var (
	xstFetch    = func(id string) (*twitterTweet, error) { return twitterFetchFn(id) }
	xstDownload = func(url string, limite int64) ([]byte, error) { return twitterDownload(url, limite) }
	xstSticker  = stickersProcessAnimated
	xstAudio    = saSendVideoSticker
	errXstVideo = errors.New("el tweet no tiene vídeo")
)

type Xst struct{}

func init() { core.Register(Xst{}) }

func (Xst) Commands() []string { return []string{"xst", "xsa"} }
func (Xst) IsHeavy() bool      { return true }

// xstArgs separa el enlace de X de los flags que se pasan a .st/.sa.
func xstArgs(ctx *core.Context) ([]string, string) {
	flags := make([]string, 0, len(ctx.Args))
	for _, a := range ctx.Args {
		if id, _ := twitterStatusID(a); id != "" {
			continue
		}
		if strings.HasPrefix(strings.ToLower(a), "http://") || strings.HasPrefix(strings.ToLower(a), "https://") {
			continue
		}
		flags = append(flags, a)
	}
	if len(flags) == len(ctx.Args) && ctx.Message != nil && ctx.Message.Message != nil {
		text := core.ExtractText(ctx.Message.Message)
		if id, _ := twitterStatusID(text); id != "" {
			return flags, text
		}
	}
	return flags, strings.Join(ctx.Args, " ")
}

// xstVideoURL obtiene la mejor URL de vídeo del tweet vía embed de X.
func xstVideoURL(tweet *twitterTweet) string {
	if tweet == nil {
		return ""
	}
	listas := [][]twitterMedia{tweet.Media.Videos, tweet.Media.All, tweet.Media.PhotosAndVideos,
		tweet.MediaExtended, tweet.MediaExtendedSnake}
	for _, lista := range listas {
		for _, m := range lista {
			if !twitterMediaEsVideo(m) {
				continue
			}
			if url := m.bestURL(); url != "" {
				return url
			}
		}
	}
	for _, url := range tweet.MediaURLs {
		if strings.Contains(strings.ToLower(url), ".mp4") {
			return url
		}
	}
	if len(tweet.Media.All) > 0 {
		if url := tweet.Media.All[0].bestURL(); url != "" {
			return url
		}
	}
	if len(tweet.MediaExtendedSnake) > 0 {
		if url := tweet.MediaExtendedSnake[0].bestURL(); url != "" {
			return url
		}
	}
	return ""
}

func (Xst) Handle(ctx *core.Context) error {
	if ctx == nil {
		return nil
	}
	flags, raw := xstArgs(ctx)
	statusID, _ := twitterStatusID(raw)
	if statusID == "" {
		return ctx.Reply("🐦 Pasa un enlace de X con vídeo: `.xst <url>` o `.xsa <url>`")
	}

	tweet, err := xstFetch(statusID)
	if err != nil {
		return xstFail(ctx, fmt.Errorf("no pude leer el tweet: %w", err))
	}
	videoURL := xstVideoURL(tweet)
	if videoURL == "" {
		return ctx.Reply("❌ Ese tweet no tiene un vídeo descargable.")
	}

	if err := ctx.React("⏳"); err != nil {
		return err
	}
	video, err := xstDownload(videoURL, 100<<20)
	if err != nil || len(video) == 0 {
		if err == nil {
			err = errXstVideo
		}
		return xstFail(ctx, err)
	}

	if strings.EqualFold(ctx.Command, "xsa") {
		if err := xstAudio(ctx, video, saParseArgs(flags)); err != nil {
			return xstFail(ctx, err)
		}
		return ctx.React("✅")
	}

	parsed := stickersParseArgs(flags)
	out, err := xstSticker(video, parsed.Mode, parsed.Crop, parsed.Reverse, parsed.Shape,
		"", stickersUniqueID(), "mp4", stickersAnimatedLimit, false, parsed.Stretch)
	if err != nil {
		return xstFail(ctx, err)
	}
	final := stickersApplyExif(out, stickersAnimatedLimit)
	if len(final) == 0 || len(final) > stickersAnimatedLimit {
		return xstFail(ctx, fmt.Errorf("sticker fuera del límite"))
	}
	if err := ctx.SendSticker(final, true); err != nil {
		return xstFail(ctx, err)
	}
	return ctx.React("✅")
}

func xstFail(ctx *core.Context, err error) error {
	slog.Error("❌ [xst]", "error", err)
	_ = ctx.React("❌")
	return ctx.Reply("❌ No pude convertir el vídeo de X: " + err.Error())
}
