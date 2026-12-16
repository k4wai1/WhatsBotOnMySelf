package addons

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"

	"whatsbot-go/internal/core"
)

func TestStickersCommands(t *testing.T) {
	got := Stickers{}.Commands()
	if len(got) != 3 || got[0] != "st" || got[1] != "sticker" || got[2] != "s" {
		t.Fatalf("comandos inesperados: %#v", got)
	}
}

func TestStickersParseArgs(t *testing.T) {
	args := stickersNormalizeArgs([]string{"CROP  High", "reverse", "b", "e"})
	cfg := stickersParseArgs(args)
	if !cfg.Crop || !cfg.Reverse || !cfg.Stretch {
		t.Fatalf("flags inesperados: %#v", cfg)
	}
	if cfg.Shape != "border" {
		t.Fatalf("shape=%q", cfg.Shape)
	}
	if cfg.Mode != "high" {
		t.Fatalf("mode=%q", cfg.Mode)
	}

	porDefecto := stickersParseArgs(stickersNormalizeArgs(nil))
	if porDefecto.Crop || porDefecto.Reverse || porDefecto.Stretch || porDefecto.Shape != "none" || porDefecto.Mode != "default" {
		t.Fatalf("defaults inesperados: %#v", porDefecto)
	}

	fluid := stickersParseArgs(stickersNormalizeArgs([]string{"f"}))
	if fluid.Mode != "fluid" {
		t.Fatalf("f debe activar el modo fluid con más frames: %#v", fluid)
	}
	fluidLargo := stickersParseArgs(stickersNormalizeArgs([]string{"fluid"}))
	if fluidLargo.Mode != "fluid" {
		t.Fatalf("fluid debe activar el modo fluid con más frames: %#v", fluidLargo)
	}

	esferico := stickersParseArgs(stickersNormalizeArgs([]string{"s"}))
	if esferico.Shape != "spherical" {
		t.Fatalf("shape=%q", esferico.Shape)
	}
}

func TestStickersFilterChain(t *testing.T) {
	normal := stickersFilterChain(false, "none", false)
	if !strings.Contains(normal, "scale=512:512:force_original_aspect_ratio=decrease") || !strings.Contains(normal, "pad=512:512") {
		t.Fatalf("filtro normal inesperado: %s", normal)
	}

	crop := stickersFilterChain(true, "none", false)
	if !strings.Contains(crop, "crop=512:512") {
		t.Fatalf("filtro crop inesperado: %s", crop)
	}

	stretch := stickersFilterChain(false, "none", true)
	if !strings.HasPrefix(stretch, "scale=512:512,format=rgba") {
		t.Fatalf("filtro stretch inesperado: %s", stretch)
	}

	esfera := stickersFilterChain(false, "spherical", false)
	if strings.Contains(esfera, "geq=") || stickerMaskKind("spherical") != "spherical" {
		t.Fatalf("máscara esférica inesperada: %s", esfera)
	}

	borde := stickersFilterChain(false, "border", false)
	if strings.Contains(borde, "geq=") || stickerMaskKind("border") != "border" {
		t.Fatalf("máscara borde inesperada: %s", borde)
	}
	if stickerMaskKind("none") != "" {
		t.Fatal("sin forma no debe haber máscara")
	}
}

func TestStickersCalcTargetFps(t *testing.T) {
	casos := []struct {
		mode     string
		duration float64
		source   float64
		want     int
	}{
		{"default", 1, 30, 24},
		{"default", 3, 30, 16},
		{"default", 5, 30, 12},
		{"default", 10, 30, 8},
		{"default", 1, 10, 10},
		{"fluid", 1, 30, 30},
		{"fluid", 3, 30, 24},
		{"fluid", 5, 30, 18},
		{"fluid", 10, 30, 12},
		{"high", 1, 25, 15},
		{"high", 2, 60, 10},
		{"high", 5, 60, 8},
		{"high", 10, 60, 6},
	}
	for _, caso := range casos {
		if got := stickersCalcTargetFps(caso.mode, caso.duration, caso.source); got != caso.want {
			t.Fatalf("fps(%q, %v, %v)=%d, esperaba %d", caso.mode, caso.duration, caso.source, got, caso.want)
		}
	}
}

func TestStickerCalcModeOrdenPerfiles(t *testing.T) {
	for _, dur := range []float64{1, 3, 5, 9} {
		def := stickerCalcMode("default", dur, 0)
		fluid := stickerCalcMode("fluid", dur, 0)
		high := stickerCalcMode("high", dur, 0)
		if !(high.FPS < def.FPS && def.FPS < fluid.FPS) {
			t.Fatalf("fps no ordenados a %.1fs: high=%d default=%d fluid=%d", dur, high.FPS, def.FPS, fluid.FPS)
		}
		if !(high.MinQ > def.MinQ && def.MinQ > fluid.MinQ) {
			t.Fatalf("MinQ no ordenados a %.1fs: high=%d default=%d fluid=%d", dur, high.MinQ, def.MinQ, fluid.MinQ)
		}
		if !(high.StartQ > def.StartQ && def.StartQ > fluid.StartQ) {
			t.Fatalf("StartQ no ordenados a %.1fs: high=%d default=%d fluid=%d", dur, high.StartQ, def.StartQ, fluid.StartQ)
		}
	}
	if p := stickerCalcMode("default", 1, 10); p.FPS != 10 {
		t.Fatalf("el fps debía acotarse a la fuente: %d", p.FPS)
	}
	if p := stickerCalcMode("high", 1, 0); p.MaxQ != 100 || p.StartQ != 90 || p.MinQ != 45 {
		t.Fatalf("perfil high inesperado: %+v", p)
	}
}

func TestStickersReverseFrameSequence(t *testing.T) {
	seq := stickersReverseFrameSequence(20)
	if len(seq) < 2 {
		t.Fatalf("secuencia demasiado corta: %#v", seq)
	}
	if seq[0] != 0 || seq[len(seq)-1] != 0 {
		t.Fatalf("la animación empieza y termina en el primer frame: %#v", seq)
	}
	tope := 0
	for _, v := range seq {
		if v > tope {
			tope = v
		}
	}
	if tope != 19 {
		t.Fatalf("no llega al último frame: %#v", seq)
	}
	if got := stickersReverseFrameSequence(0); got != nil {
		t.Fatalf("total 0 debe devolver nil: %#v", got)
	}
}

func TestStickersArgBuilders(t *testing.T) {
	static := strings.Join(stickersStaticArgs("in.webp", "out.webp", "scale=512:512", 80), " ")
	for _, want := range []string{"-vcodec libwebp", "-q:v 80", "-an", "-vf scale=512:512"} {
		if !strings.Contains(static, want) {
			t.Fatalf("args estáticos sin %q: %s", want, static)
		}
	}

	frames := strings.Join(stickersExtractFramesArgs("in.webp", "f_%04d.png", 16, 3.5, "scale=512:512", "webp"), " ")
	for _, want := range []string{"-t 3.5", "fps=16", "-pix_fmt rgba"} {
		if !strings.Contains(frames, want) {
			t.Fatalf("args de frames sin %q: %s", want, frames)
		}
	}

	encode := strings.Join(stickersEncodeArgs("f_%04d.png", "out.webp", 12, 70), " ")
	for _, want := range []string{"-framerate 12", "-loop 0", "-q:v 70"} {
		if !strings.Contains(encode, want) {
			t.Fatalf("args de encode sin %q: %s", want, encode)
		}
	}
}

func TestStickersProcessAnimatedNuncaExcedeLimite(t *testing.T) {
	if _, err := exec.LookPath("dd"); err != nil {
		t.Skip("dd no disponible")
	}
	prevExec := stickersExec
	stickersExec = func(_ context.Context, name string, arg ...string) *exec.Cmd {
		if name == "ffmpeg" && len(arg) > 0 {
			return exec.Command("dd", "if=/dev/zero", "of="+arg[len(arg)-1], "bs=1048576", "count=2")
		}
		return exec.Command("true")
	}
	t.Cleanup(func() { stickersExec = prevExec })

	out, err := stickersProcessAnimated([]byte("x"), "default", false, false, "none",
		t.TempDir(), "limite", "mp4", 1000, false, false)
	if err == nil {
		t.Fatalf("debía rechazar el WebP sobredimensionado: %d bytes", len(out))
	}
	if len(out) > 0 {
		t.Fatalf("no debe devolver datos cuando no cabe: %d bytes", len(out))
	}
}

func TestStickerSweepEliminaRestosViejos(t *testing.T) {
	root := stickerTempRoot()
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	viejo := filepath.Join(root, "run-test-viejo")
	nuevo := filepath.Join(root, "run-test-nuevo")
	for _, dir := range []string{viejo, nuevo} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	antiguo := time.Now().Add(-time.Hour)
	if err := os.Chtimes(viejo, antiguo, antiguo); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = os.RemoveAll(viejo)
		_ = os.RemoveAll(nuevo)
	})

	stickerSweepNow()

	if _, err := os.Stat(viejo); !os.IsNotExist(err) {
		t.Fatalf("el directorio viejo debía eliminarse: %v", err)
	}
	if _, err := os.Stat(nuevo); err != nil {
		t.Fatalf("el directorio reciente no debía eliminarse: %v", err)
	}
}

func TestStickersEstaticoReservaExif(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg no disponible")
	}
	dir := t.TempDir()
	imgPath := filepath.Join(dir, "in.png")
	cmd := exec.Command("ffmpeg", "-hide_banner", "-loglevel", "error", "-y",
		"-f", "lavfi", "-i", "testsrc2=size=512x512", "-frames:v", "1", imgPath)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Skipf("ffmpeg: %v %s", err, out)
	}
	raw, err := os.ReadFile(imgPath)
	if err != nil {
		t.Fatal(err)
	}
	out, err := stickersProcessStatic(raw, false, "none", "", "exif", stickersStaticLimit, "png", false)
	if err != nil {
		t.Fatalf("stickersProcessStatic: %v", err)
	}
	if len(out) > stickersStaticLimit-saExifReserve() {
		t.Fatalf("el WebP (%d) no reservó EXIF (presupuesto %d)", len(out), stickersStaticLimit-saExifReserve())
	}
	withExif := stickersApplyExif(out, stickersStaticLimit)
	if len(withExif) > stickersStaticLimit {
		t.Fatalf("el estático con EXIF (%d) supera %d", len(withExif), stickersStaticLimit)
	}
	if !bytes.Contains(withExif, []byte("EXIF")) || !bytes.Contains(withExif, []byte("sticker-pack-id")) {
		t.Fatal("el EXIF no se inyectó")
	}
}

func TestStickerDecodeWebPFramesReal(t *testing.T) {
	for _, bin := range []string{"ffmpeg", "webpmux", "dwebp"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skipf("%s no disponible", bin)
		}
	}
	dir := t.TempDir()
	input := filepath.Join(dir, "in.webp")
	cmd := exec.Command("ffmpeg", "-hide_banner", "-loglevel", "error", "-y",
		"-f", "lavfi", "-i", "color=c=red@0.5:s=64x64:d=0.4:r=5",
		"-c:v", "libwebp", "-loop", "0", input)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg: %v %s", err, out)
	}
	raw := filepath.Join(dir, "raw")
	if err := stickerDecodeWebPFrames(input, raw); err != nil {
		t.Fatalf("stickerDecodeWebPFrames: %v", err)
	}
	frames, err := filepath.Glob(filepath.Join(raw, "f_*.png"))
	if err != nil || len(frames) < 2 {
		t.Fatalf("frames=%v err=%v", frames, err)
	}
}

func TestStickersWebPAnimadoCitadoComoDocumento(t *testing.T) {
	prev := stickersDownloadQuoted
	stickersDownloadQuoted = func(*core.Context) ([]byte, string, error) {
		data := make([]byte, 128)
		copy(data, []byte("RIFF"))
		copy(data[8:], []byte("WEBP"))
		copy(data[20:], []byte("ANMF"))
		return data, "image/webp", nil
	}
	defer func() { stickersDownloadQuoted = prev }()

	ctx := &core.Context{Message: &events.Message{Message: &waE2E.Message{
		ExtendedTextMessage: &waE2E.ExtendedTextMessage{ContextInfo: &waE2E.ContextInfo{
			QuotedMessage: &waE2E.Message{DocumentMessage: &waE2E.DocumentMessage{
				Mimetype: proto.String("image/webp"),
			}},
		}},
	}}}
	_, mimetype, animated, err := stickersExtract(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !animated || mimetype != "image/webp" {
		t.Fatalf("webp animado citado: animated=%v mimetype=%q", animated, mimetype)
	}
}
