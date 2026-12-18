package addons

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestMuestrasStickers(t *testing.T) {
	if testing.Short() {
		t.Skip("muestras de stickers requieren ffmpeg/webpmux y son lentas")
	}
	for _, bin := range []string{"ffmpeg", "ffprobe", "webpmux", "dwebp"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skipf("%s no disponible", bin)
		}
	}
	files := []struct {
		name    string
		ext     string
		gif     bool
		stretch bool
	}{
		{"static_opaque.webp", "webp", false, false},
		{"static_alpha_circle.webp", "webp", false, false},
		{"static_alpha_border.webp", "webp", false, false},
		{"animated_alpha.webp", "webp", false, false},
		{"animated_alpha_lossy.webp", "webp", false, false},
		{"static_alpha_circle.webp", "webp", false, true},
		{"animated_alpha.webp", "webp", false, true},
		{"gif_from_alpha.gif", "gif", true, false},
		{"gif_opaque.gif", "gif", true, false},
	}
	for _, c := range files {
		buf, err := os.ReadFile(filepath.Join("..", "..", "test-stickers", c.name))
		if err != nil {
			t.Fatal(err)
		}
		out, err := stickersProcessAnimated(buf, "default", false, false, "none", "", "m_"+c.name, c.ext, stickersAnimatedLimit, c.gif, c.stretch)
		if err != nil {
			t.Errorf("%s stretch=%v: %v", c.name, c.stretch, err)
			continue
		}
		t.Logf("%s stretch=%v -> %d bytes anim=%v", c.name, c.stretch, len(out), saWebPIsAnimated(out))
		_ = os.WriteFile(filepath.Join(os.TempDir(), "out_"+c.name+".webp"), out, 0o644)
	}
}
