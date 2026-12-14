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
	xstFetch         = func(id string) (*twitterTweet, error) { return twitterFetchFn(id) }
	xstDownload      = func(url string, limite int64) ([]byte, error) { return twitterDownload(url, limite) }
	xstSticker       = stickersProcessAnimated
	xstStickerStatic = stickersProcessStatic
	xstAudio         = saSendVideoSticker
	errXstVideo      = errors.New("el tweet no tiene vídeo")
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
	return ""
}

func xstMediaExt(raw string) string {
	u := strings.ToLower(raw)
	if i := strings.IndexByte(u, '?'); i >= 0 {
		u = u[:i]
	}
	switch {
	case strings.Contains(u, ".webp"):
		return "webp"
	case strings.Contains(u, ".png"):
		return "png"
	case strings.Contains(u, ".gif"):
		return "gif"
	case strings.Contains(u, ".jpeg"), strings.Contains(u, ".jpg"):
		return "jpg"
	}
	return "jpg"
}

// xstPickMedia elige vídeo primero y luego imagen, con su tipo y extensión.
func xstPickMedia(tweet *twitterTweet) (string, string, string) {
	if url := xstVideoURL(tweet); url != "" {
		return url, "video", "mp4"
	}
	if tweet == nil {
		return "", "", ""
	}
	listas := [][]twitterMedia{tweet.Media.All, tweet.Media.PhotosAndVideos, tweet.Media.Photos,
		tweet.MediaExtended, tweet.MediaExtendedSnake}
	for _, lista := range listas {
		for _, m := range lista {
			url := m.bestURL()
			if url == "" {
				continue
			}
			tipo := strings.ToLower(m.Type + " " + m.ContentType)
			if strings.Contains(tipo, "gif") || strings.Contains(tipo, "animated") {
				return url, "gif", "gif"
			}
			return url, "image", xstMediaExt(url)
		}
	}
	for _, url := range tweet.MediaURLs {
		if url != "" {
			return url, "image", xstMediaExt(url)
		}
	}
	return "", "", ""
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
	mediaURL, kind, ext := xstPickMedia(tweet)
	if mediaURL == "" {
		return ctx.Reply("❌ Ese tweet no tiene imagen ni vídeo descargable.")
	}
	isAudio := strings.EqualFold(ctx.Command, "xsa")
	if isAudio && kind != "video" {
		if err := ctx.React("⚠️"); err != nil {
			return err
		}
		return ctx.Reply("❌ Ese tweet no tiene audio; usa `.xst` para hacer el sticker.")
	}

	animated := kind == "video" || kind == "gif"
	limite := int64(100 << 20)
	if !animated {
		limite = int64(twitterMaxImage)
	}
	if err := ctx.React("⏳"); err != nil {
		return err
	}
	media, err := xstDownload(mediaURL, limite)
	if err != nil || len(media) == 0 {
		if err == nil {
			err = errXstVideo
		}
		return xstFail(ctx, err)
	}

	if isAudio {
		if err := xstAudio(ctx, media, saParseArgs(flags)); err != nil {
			return xstFail(ctx, err)
		}
		return ctx.React("✅")
	}

	parsed := stickersParseArgs(flags)
	uid := stickersUniqueID()
	var out []byte
	var limit int
	if animated {
		out, err = xstSticker(media, parsed.Mode, parsed.Crop, parsed.Reverse, parsed.Shape,
			"", uid, ext, stickersAnimatedLimit, kind == "gif", parsed.Stretch)
		limit = stickersAnimatedLimit
	} else {
		out, err = xstStickerStatic(media, parsed.Crop, parsed.Shape, "", uid, stickersStaticLimit, ext, parsed.Stretch)
		limit = stickersStaticLimit
	}
	if err != nil {
		return xstFail(ctx, err)
	}
	final := stickersApplyExif(out, limit)
	if len(final) == 0 || len(final) > limit {
		return xstFail(ctx, fmt.Errorf("sticker fuera del límite"))
	}
	if err := ctx.SendSticker(final, animated); err != nil {
		return xstFail(ctx, err)
	}
	return ctx.React("✅")
}

func xstFail(ctx *core.Context, err error) error {
	slog.Error("❌ [xst]", "error", err)
	_ = ctx.React("❌")
	return ctx.Reply("❌ No pude convertir el vídeo de X: " + err.Error())
}
