// ft.go convierte un sticker citado a documento/imagen/video conservando
// transparencia. Usa ffmpeg en vez de ImageMagick (menos RAM y más rápido).
package addons

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/png"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"go.mau.fi/whatsmeow/proto/waE2E"

	"whatsbot-go/internal/core"
)

var (
	ftCacheDir     = func() string { return core.DataPath("cache") }
	ftDownload     = func(ctx *core.Context) ([]byte, error) { return ctx.DownloadQuoted() }
	ftNow          = time.Now
	ftRun          = ftRunFFmpeg
	ftDecodeFrames = stickerDecodeWebPFrames
	ftAudioDL      = func(ctx *core.Context, audio *waE2E.AudioMessage) ([]byte, error) {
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

// ftAlphaInfo clasifica la transparencia del primer frame.
// border: alfa solo en el borde (contenido cuadrado) -> recortar y hacer vídeo.
// shape: alfa dentro del dibujo -> conservar en WebP/GIF.
type ftAlphaInfo struct {
	Kind string
	Rect image.Rectangle
}

func ftInspectAlpha(inputPath, framesDir string) (ftAlphaInfo, error) {
	if err := ftDecodeFrames(inputPath, framesDir); err != nil {
		return ftAlphaInfo{}, err
	}
	matches, err := filepath.Glob(filepath.Join(framesDir, "f_*.png"))
	if err != nil || len(matches) == 0 {
		return ftAlphaInfo{}, fmt.Errorf("no se pudo decodificar el WebP")
	}
	f, err := os.Open(matches[0])
	if err != nil {
		return ftAlphaInfo{}, err
	}
	img, err := png.Decode(f)
	_ = f.Close()
	if err != nil {
		return ftAlphaInfo{}, err
	}
	b := img.Bounds()
	minX, minY, maxX, maxY := b.Max.X, b.Max.Y, b.Min.X-1, b.Min.Y-1
	for y := b.Min.Y; y < b.Max.Y; y++ {
		for x := b.Min.X; x < b.Max.X; x++ {
			_, _, _, a := img.At(x, y).RGBA()
			if a>>8 <= 8 {
				continue
			}
			if x < minX {
				minX = x
			}
			if y < minY {
				minY = y
			}
			if x > maxX {
				maxX = x
			}
			if y > maxY {
				maxY = y
			}
		}
	}
	if maxX < minX {
		return ftAlphaInfo{Kind: "none"}, nil
	}
	rect := image.Rect(minX, minY, maxX+1, maxY+1)
	if rect == b {
		return ftAlphaInfo{Kind: "none", Rect: rect}, nil
	}
	transparentInside := 0
	for y := rect.Min.Y; y < rect.Max.Y; y++ {
		for x := rect.Min.X; x < rect.Max.X; x++ {
			_, _, _, a := img.At(x, y).RGBA()
			if a>>8 <= 8 {
				transparentInside++
			}
		}
	}
	total := rect.Dx() * rect.Dy()
	if total > 0 && transparentInside*100 < total {
		return ftAlphaInfo{Kind: "border", Rect: rect}, nil
	}
	return ftAlphaInfo{Kind: "shape", Rect: rect}, nil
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
		framesDir := filepath.Join(cacheDir, fmt.Sprintf("ft_frames_%d", id))
		files = append(files, framesDir)
		if err := ftDecodeFrames(inPath, framesDir); err != nil {
			return ftFail(ctx, err)
		}
		pattern := filepath.Join(framesDir, "f_%04d.png")
		videoPath := filepath.Join(cacheDir, fmt.Sprintf("ft_video_%d.mp4", id))
		files = append(files, videoPath)
		args := []string{"-framerate", "12", "-i", pattern, "-i", audioPath,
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

	framesDir := filepath.Join(cacheDir, fmt.Sprintf("ft_frames_%d", id))
	files = append(files, framesDir)
	info, err := ftInspectAlpha(inPath, framesDir)
	if err != nil {
		return ftFail(ctx, err)
	}

	switch info.Kind {
	case "border":
		// La transparencia es solo relleno: recortar y entregar como vídeo.
		videoPath := filepath.Join(cacheDir, fmt.Sprintf("ft_crop_%d.mp4", id))
		files = append(files, videoPath)
		pattern := filepath.Join(framesDir, "f_%04d.png")
		vf := fmt.Sprintf("crop=%d:%d:%d:%d,format=yuv420p", info.Rect.Dx(), info.Rect.Dy(), info.Rect.Min.X, info.Rect.Min.Y)
		if err := ftConvert(context.Background(), "-y", "-framerate", "12", "-i", pattern,
			"-vf", vf, "-c:v", "libx264", "-preset", "veryfast", "-an",
			"-movflags", "+faststart", videoPath); err != nil {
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
	case "none":
		if err := ctx.SendDocument(buffer, fmt.Sprintf("sticker_%d.webp", id), ""); err != nil {
			return ftFail(ctx, err)
		}
		return ctx.React("✅")
	}

	// Alfa real dentro del dibujo: WebP original + GIF con transparencia.
	if err := ctx.SendDocument(buffer, fmt.Sprintf("sticker_%d.webp", id), ""); err != nil {
		return ftFail(ctx, err)
	}
	pattern := filepath.Join(framesDir, "f_%04d.png")
	outPath := filepath.Join(cacheDir, fmt.Sprintf("ft_out_%d.gif", id))
	files = append(files, outPath)
	graph := "[0:v]format=rgb24,split[a][b];[a]palettegen[p];[b][p]paletteuse=dither=bayer"
	if err := ftConvert(context.Background(), "-y", "-framerate", "12", "-i", pattern,
		"-filter_complex", graph, "-loop", "0", outPath); err != nil {
		return ftFail(ctx, err)
	}
	data, err := os.ReadFile(outPath)
	if err != nil {
		return ftFail(ctx, err)
	}
	if animated {
		if err := ctx.SendVideo(data, "", true); err != nil {
			return ftFail(ctx, err)
		}
	} else if err := ctx.SendImage(data, ""); err != nil {
		return ftFail(ctx, err)
	}
	return ctx.React("✅")
}

func ftFail(ctx *core.Context, err error) error {
	fmt.Printf("Error en addon .ft: %v\n", err)
	return ctx.React("❌")
}
