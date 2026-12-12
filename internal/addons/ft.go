// ft.go convierte un sticker citado a documento/imagen/video conservando
// transparencia. Usa ffmpeg en vez de ImageMagick (menos RAM y más rápido).
package addons

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"go.mau.fi/whatsmeow/proto/waE2E"

	"whatsbot-go/internal/core"
)

var (
	ftCacheDir = func() string { return core.DataPath("cache") }
	ftDownload = func(ctx *core.Context) ([]byte, error) { return ctx.DownloadQuoted() }
	ftNow      = time.Now
	ftRun      = ftRunFFmpeg
	ftAudioDL  = func(ctx *core.Context, audio *waE2E.AudioMessage) ([]byte, error) {
		if ctx.Client == nil || audio == nil {
			return nil, fmt.Errorf("sin cliente o audio")
		}
		c, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		return ctx.Client.Download(c, audio)
	}
)

// ftConvert mantiene el nombre inyectable que usaban los tests, pero ahora
// ejecuta ffmpeg con recursos acotados.
var ftConvert = func(parent context.Context, args ...string) error {
	return ftRun(parent, args...)
}

func ftRunFFmpeg(parent context.Context, args ...string) error {
	ctx, cancel := context.WithTimeout(parent, 30*time.Second)
	defer cancel()
	base := []string{"-y", "-threads", "1", "-filter_threads", "1",
		"-filter_complex_threads", "1", "-probesize", "1M", "-analyzeduration", "1M"}
	cmd := exec.CommandContext(ctx, "ffmpeg", append(base, args...)...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("ffmpeg: %w: %s", err, stderr.String())
	}
	return nil
}

type Ft struct{}

func init() { core.Register(Ft{}) }

func (Ft) Commands() []string { return []string{"ft"} }
func (Ft) IsHeavy() bool      { return true }

// ftHasAlpha detecta el canal alfa en VP8X/VP8L sin decodificar el WebP.
func ftHasAlpha(buf []byte) bool {
	if len(buf) < 30 || string(buf[0:4]) != "RIFF" || string(buf[8:12]) != "WEBP" {
		return false
	}
	switch string(buf[12:16]) {
	case "VP8X":
		return len(buf) > 20 && buf[20]&0x10 != 0
	case "VP8L":
		if len(buf) < 25 || buf[20] != 0x2f {
			return false
		}
		bits := uint32(buf[21]) | uint32(buf[22])<<8 | uint32(buf[23])<<16 | uint32(buf[24])<<24
		return bits>>28&1 == 1
	}
	return false
}

func (f Ft) Handle(ctx *core.Context) error {
	if ctx == nil {
		return nil
	}
	quoted := saUnwrapMessage(ctx.QuotedMessage())
	if quoted == nil || quoted.GetStickerMessage() == nil {
		return ctx.React("❓")
	}
	sticker := quoted.GetStickerMessage()

	cacheDir := ftCacheDir()
	if err := os.MkdirAll(cacheDir, 0o755); err != nil {
		return ftFail(ctx, err)
	}
	if err := ctx.React("⏳"); err != nil {
		return err
	}

	id := ftNow().UnixMilli()
	inPath := filepath.Join(cacheDir, fmt.Sprintf("ft_in_%d.webp", id))
	files := []string{inPath}
	defer func() {
		for _, p := range files {
			if p != "" {
				_ = os.RemoveAll(p)
			}
		}
	}()

	buffer, err := ftDownload(ctx)
	if err != nil || len(buffer) == 0 {
		if ctx.Client != nil {
			c, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			buffer, err = ctx.Client.Download(c, sticker)
			cancel()
		}
		if err != nil || len(buffer) == 0 {
			return ftFail(ctx, fmt.Errorf("no se pudo descargar el sticker"))
		}
	}
	if err := os.WriteFile(inPath, buffer, 0o600); err != nil {
		return ftFail(ctx, err)
	}

	animated := saWebPIsAnimated(buffer) || sticker.GetIsAnimated()
	hasAlpha := ftHasAlpha(buffer)

	// Sticker sonoro: se entrega como vídeo con el audio original.
	if audio := sticker.GetAudioMessage(); audio != nil {
		ogg, err := ftAudioDL(ctx, audio)
		if err != nil || len(ogg) == 0 {
			return ftFail(ctx, fmt.Errorf("no se pudo descargar el audio del sticker"))
		}
		audioPath := filepath.Join(cacheDir, fmt.Sprintf("ft_audio_%d.ogg", id))
		files = append(files, audioPath)
		if err := os.WriteFile(audioPath, ogg, 0o600); err != nil {
			return ftFail(ctx, err)
		}
		videoPath := filepath.Join(cacheDir, fmt.Sprintf("ft_video_%d.mp4", id))
		files = append(files, videoPath)
		args := []string{"-i", inPath, "-i", audioPath,
			"-c:v", "libx264", "-preset", "veryfast", "-pix_fmt", "yuv420p",
			"-c:a", "aac", "-shortest", "-movflags", "+faststart", videoPath}
		if err := ftConvert(context.Background(), args...); err != nil {
			return ftFail(ctx, err)
		}
		data, err := os.ReadFile(videoPath)
		if err != nil {
			return ftFail(ctx, err)
		}
		if err := ctx.SendVideo(data, "", false); err != nil {
			return ftFail(ctx, err)
		}
		return ctx.React("✅")
	}

	// El documento siempre conserva el WebP original (rápido y sin pérdida).
	if err := ctx.SendDocument(buffer, fmt.Sprintf("sticker_%d.webp", id), ""); err != nil {
		return ftFail(ctx, err)
	}

	// Solo los stickers con transparencia se reenvían como imagen.
	if !hasAlpha {
		return ctx.React("✅")
	}

	outPath := filepath.Join(cacheDir, fmt.Sprintf("ft_out_%d.%s", id, "png"))
	files = append(files, outPath)
	if animated {
		outPath = filepath.Join(cacheDir, fmt.Sprintf("ft_out_%d.gif", id))
		files[len(files)-1] = outPath
		graph := "[0:v]split[a][b];[a]palettegen=reserve_transparent=1[p];[b][p]paletteuse=dither=bayer"
		if err := ftConvert(context.Background(), "-i", inPath, "-filter_complex", graph, "-loop", "0", outPath); err != nil {
			return ftFail(ctx, err)
		}
		data, err := os.ReadFile(outPath)
		if err != nil {
			return ftFail(ctx, err)
		}
		if err := ctx.SendVideo(data, "", true); err != nil {
			return ftFail(ctx, err)
		}
	} else {
		if err := ftConvert(context.Background(), "-i", inPath, "-frames:v", "1", "-pix_fmt", "rgba", outPath); err != nil {
			return ftFail(ctx, err)
		}
		data, err := os.ReadFile(outPath)
		if err != nil {
			return ftFail(ctx, err)
		}
		if err := ctx.SendImage(data, ""); err != nil {
			return ftFail(ctx, err)
		}
	}
	return ctx.React("✅")
}

func ftFail(ctx *core.Context, err error) error {
	fmt.Printf("Error en addon .ft: %v\n", err)
	return ctx.React("❌")
}
