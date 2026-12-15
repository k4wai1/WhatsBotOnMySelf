package addons

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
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
	raw, err := rupaTTSFetch(text)
	if err != nil || len(raw) == 0 {
		if err == nil {
			err = fmt.Errorf("TTS vacío")
		}
		return nil, err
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
	if err := ftConvert(context.Background(), "-i", in, "-c:a", "libopus", "-ac", "1", "-ar", "48000", "-b:a", "64k", "-application", "voip", out); err != nil {
		return nil, err
	}
	return os.ReadFile(out)
}
