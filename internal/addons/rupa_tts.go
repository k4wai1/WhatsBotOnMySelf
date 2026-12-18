//go:build rupa

package addons

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

var (
	rupaTTSURL = func() string {
		if u := strings.TrimSpace(os.Getenv("RUPA_TTS_URL")); u != "" {
			return u
		}
		return "https://openrouter.ai/api/v1/audio/speech"
	}
	rupaTTSModel = func() string {
		if m := strings.TrimSpace(os.Getenv("RUPA_TTS_MODEL")); m != "" {
			return m
		}
		return "qwen/qwen-audio-3.1-tts-flash"
	}
	rupaTTSVoice = func() string {
		if v := strings.TrimSpace(os.Getenv("RUPA_TTS_VOICE")); v != "" {
			return v
		}
		return "longanhuan_v3.1"
	}
	rupaTTSClient = &http.Client{Timeout: 90 * time.Second}
	rupaTTSFetch  = rupalTTSRequest
	// rupaTTSOggFn se puede sustituir en tests para no invocar ffmpeg.
	rupaTTSOggFn = func(text string) ([]byte, error) { return rupaTTSOgg(text) }
	// rupaTTSDuration se puede sustituir en tests; por defecto lee el OGG real.
	rupaTTSDuration = rupaOggDuration
	rupaTTSMaxBytes = 10 << 20
)

func rupalTTSRequest(text string) ([]byte, error) {
	key := strings.TrimSpace(os.Getenv("OPENROUTER_API_KEY"))
	if key == "" {
		return nil, fmt.Errorf("OPENROUTER_API_KEY no configurada")
	}
	payload, err := json.Marshal(map[string]any{
		"model":           rupaTTSModel(),
		"input":           text,
		"voice":           rupaTTSVoice(),
		"response_format": "mp3",
		"provider":        map[string]any{"only": []string{"alibaba"}},
	})
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, rupaTTSURL(), bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")
	resp, err := rupaTTSClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 2000))
		return nil, fmt.Errorf("TTS HTTP %d: %s", resp.StatusCode, string(body))
	}
	return io.ReadAll(io.LimitReader(resp.Body, 20<<20))
}

func rupaTTSOgg(text string) ([]byte, error) {
	if strings.TrimSpace(text) == "" {
		return nil, fmt.Errorf("TTS sin texto")
	}
	raw, err := rupaTTSFetch(text)
	if err != nil {
		return nil, err
	}
	if len(raw) == 0 {
		return nil, fmt.Errorf("TTS vacío")
	}
	dir, err := os.MkdirTemp("", "rupa_tts_")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	in := filepath.Join(dir, "in.mp3")
	out := filepath.Join(dir, "out.ogg")
	if err := os.WriteFile(in, raw, 0o600); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if err := ftConvert(ctx, "-i", in, "-c:a", "libopus", "-ac", "1", "-ar", "48000", "-b:a", "64k", "-application", "voip", out); err != nil {
		return nil, err
	}
	ogg, err := os.ReadFile(out)
	if err != nil {
		return nil, err
	}
	if len(ogg) == 0 {
		return nil, fmt.Errorf("TTS generó audio vacío")
	}
	if len(ogg) > rupaTTSMaxBytes {
		return nil, fmt.Errorf("TTS excede el tamaño máximo (%d bytes)", len(ogg))
	}
	return ogg, nil
}

// rupaOggDuration lee la duración real de un OGG/Opus usando la granule
// position de la última página. Devuelve segundos redondeados hacia arriba.
func rupaOggDuration(ogg []byte) (uint32, error) {
	if len(ogg) < 27 || string(ogg[0:4]) != "OggS" {
		return 0, fmt.Errorf("ogg inválido")
	}
	rate := uint32(48000)
	offset := 0
	var granule uint64
	pages := 0
	for offset+27 <= len(ogg) {
		if string(ogg[offset:offset+4]) != "OggS" {
			break
		}
		segments := int(ogg[offset+26])
		hdr := offset + 27
		if hdr+segments > len(ogg) {
			break
		}
		bodyLen := 0
		for i := 0; i < segments; i++ {
			bodyLen += int(ogg[hdr+i])
		}
		pageEnd := hdr + segments + bodyLen
		if pageEnd > len(ogg) {
			break
		}
		pageGranule := binary.LittleEndian.Uint64(ogg[offset+6 : offset+14])
		if pageGranule != ^uint64(0) {
			granule = pageGranule
		}
		offset = pageEnd
		pages++
	}
	if pages == 0 || granule == 0 {
		return 0, fmt.Errorf("ogg sin granule position")
	}
	seconds := (granule + uint64(rate) - 1) / uint64(rate)
	if seconds == 0 {
		seconds = 1
	}
	if seconds > 1<<32-1 {
		seconds = 1<<32 - 1
	}
	return uint32(seconds), nil
}

func rupaWaveform(ogg []byte) []byte {
	const bars = 64
	if len(ogg) == 0 {
		return nil
	}
	dir, err := os.MkdirTemp("", "rupa_wave_")
	if err != nil {
		return nil
	}
	defer os.RemoveAll(dir)
	in, out := filepath.Join(dir, "in.ogg"), filepath.Join(dir, "out.pcm")
	if err := os.WriteFile(in, ogg, 0o600); err != nil {
		return nil
	}
	waveCtx, waveCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer waveCancel()
	if err := ftConvert(waveCtx, "-i", in, "-f", "s16le", "-acodec", "pcm_s16le", "-ac", "1", "-ar", "8000", out); err != nil {
		return nil
	}
	pcm, err := os.ReadFile(out)
	if err != nil || len(pcm) < 2 {
		return nil
	}
	samples := len(pcm) / 2
	step := samples / bars
	if step < 1 {
		step = 1
	}
	values := make([]float64, 0, bars)
	max := 0.0
	for i := 0; i < bars; i++ {
		start := i * step
		end := start + step
		if end > samples {
			end = samples
		}
		sum := 0.0
		for j := start; j < end; j++ {
			v := int16(binary.LittleEndian.Uint16(pcm[j*2 : j*2+2]))
			sum += float64(v) * float64(v)
		}
		if end > start {
			sum /= float64(end - start)
		}
		rms := math.Sqrt(sum)
		if rms > max {
			max = rms
		}
		values = append(values, rms)
	}
	wave := make([]byte, bars)
	for i, v := range values {
		if max > 0 {
			wave[i] = byte(math.Min(100, v/max*100))
		}
	}
	return wave
}
