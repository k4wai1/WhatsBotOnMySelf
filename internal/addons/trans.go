package addons

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"os"
	"strings"
	"time"

	"go.mau.fi/whatsmeow/proto/waE2E"

	"whatsbot-go/internal/core"
)

// Variables inyectables para pruebas sin red.
var (
	transHTTPClient    = &http.Client{Timeout: 60 * time.Second}
	transOpenRouterURL = "https://openrouter.ai/api/v1/audio/transcriptions"
	transGroqURL       = "https://api.groq.com/openai/v1/audio/transcriptions"
	transDeepSeekURL   = "https://api.deepseek.com/chat/completions"
	// Groq separa cuota diaria por modelo: se prueban los dos.
	transGroqModels = []string{"whisper-large-v3-turbo", "whisper-large-v3"}

	transDownloadMedia = func(ctx *core.Context, msg *waE2E.Message) ([]byte, error) {
		return ctx.Download(msg)
	}
)

// transConfigured indica si hay alguna API key para transcribir.
func transConfigured() bool {
	return strings.TrimSpace(os.Getenv("OPENROUTER_API_KEY")) != "" ||
		strings.TrimSpace(os.Getenv("GROQ_API_KEY")) != ""
}

const transDeepSeekSystemPrompt = "Eres un editor de texto experto. Tu única tarea es tomar la transcripción de voz proporcionada y limpiarla: elimina muletillas, tartamudeos y repeticiones innecesarias, y corrige errores gramaticales. Es de suma importancia que mantengas estrictamente el mismo idioma en el que está hablada la transcripción original. No añadas introducciones, explicaciones, ni comentarios extra. Solo devuelve el texto limpio."

// Trans porta addons/trans.js: .tr y .tri.
type Trans struct{}

// Commands cumple core.Addon.
func (Trans) Commands() []string { return []string{"tr", "tri"} }

const (
	transMaxAudioBytes = 16 << 20
	transHTTPTimeout   = 60 * time.Second
)

type transAttempt struct {
	label string
	url   string
	key   string
	model string
}

// transAttempts arma la cadena de proveedores para transcribir:
// OpenRouter (whisper-large-v3-turbo) y Groq (turbo y large-v3) según las
// claves configuradas. Así un 429 diario de un modelo no deja a Rupa sorda.
func transAttempts() []transAttempt {
	out := []transAttempt{}
	if key := strings.TrimSpace(os.Getenv("OPENROUTER_API_KEY")); key != "" {
		out = append(out, transAttempt{
			label: "openrouter", url: transOpenRouterURL, key: key,
			model: "openai/whisper-large-v3-turbo",
		})
	}
	if key := strings.TrimSpace(os.Getenv("GROQ_API_KEY")); key != "" {
		for _, model := range transGroqModels {
			out = append(out, transAttempt{label: "groq", url: transGroqURL, key: key, model: model})
		}
	}
	if len(out) == 0 {
		out = append(out, transAttempt{
			label: "openrouter", url: transOpenRouterURL,
			model: "openai/whisper-large-v3-turbo",
		})
	}
	return out
}

// transTranscribir sube el audio y devuelve la transcripción, rotando de
// proveedor/modelo ante 429, 5xx, red o respuestas vacías.
func transTranscribir(data []byte) (string, error) {
	if len(data) == 0 {
		return "", fmt.Errorf("audio vacío")
	}
	if len(data) > transMaxAudioBytes {
		return "", fmt.Errorf("audio excede %d bytes", transMaxAudioBytes)
	}
	var lastErr error
	for _, attempt := range transAttempts() {
		text, err := transTranscribirAttempt(data, attempt)
		if err == nil && strings.TrimSpace(text) != "" {
			return text, nil
		}
		if err == nil {
			err = fmt.Errorf("%s (%s) no devolvió texto", attempt.label, attempt.model)
		}
		lastErr = err
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("transcripción no disponible")
	}
	return "", lastErr
}

func transTranscribirAttempt(data []byte, attempt transAttempt) (string, error) {
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	file, err := writer.CreateFormFile("file", "audio.ogg")
	if err != nil {
		return "", err
	}
	if _, err := file.Write(data); err != nil {
		return "", err
	}
	if err := writer.WriteField("model", attempt.model); err != nil {
		return "", err
	}
	if err := writer.WriteField("response_format", "json"); err != nil {
		return "", err
	}
	if err := writer.Close(); err != nil {
		return "", err
	}

	ctx, cancel := context.WithTimeout(context.Background(), transHTTPTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, attempt.url, &body)
	if err != nil {
		return "", err
	}
	if attempt.key != "" {
		req.Header.Set("Authorization", "Bearer "+attempt.key)
	}
	req.Header.Set("Content-Type", writer.FormDataContentType())

	res, err := transHTTPClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("%s (%s): %w", attempt.label, attempt.model, err)
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		detail, _ := io.ReadAll(io.LimitReader(res.Body, 512))
		return "", fmt.Errorf("%s (%s) HTTP %d: %s", attempt.label, attempt.model, res.StatusCode, strings.TrimSpace(string(detail)))
	}

	var parsed struct {
		Text string `json:"text"`
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&parsed); err != nil {
		return "", err
	}
	if strings.TrimSpace(parsed.Text) == "" {
		return "", fmt.Errorf("%s (%s) no devolvió texto", attempt.label, attempt.model)
	}
	return parsed.Text, nil
}

// transLimpiar pide al LLM la limpieza del texto (lógica .tri).
func transLimpiar(texto string) (string, error) {
	return llmChat(context.Background(), llmRequest{
		Messages: []any{
			map[string]any{"role": "system", "content": transDeepSeekSystemPrompt},
			map[string]any{"role": "user", "content": texto},
		},
		Timeout:       60 * time.Second,
		HTTP:          transHTTPClient,
		FallbackURL:   transDeepSeekURL,
		FallbackModel: "deepseek-v4-flash",
	})
}

// transProcesar ejecuta el flujo una vez detectado el audio.
func transProcesar(ctx *core.Context, target *waE2E.Message, cmd string) error {
	if err := ctx.React("⏳"); err != nil {
		return err
	}

	buffer, err := transDownloadMedia(ctx, target)
	if err != nil {
		return err
	}

	transcription, err := transTranscribir(buffer)
	if err != nil {
		return err
	}

	if cmd == "tr" {
		if err := ctx.SendQuoted(core.TextMessage("🎙️ \n"+transcription), ctx.Message); err != nil {
			return err
		}
		return ctx.React("✅")
	}

	if cmd == "tri" {
		cleanText, dsErr := transLimpiar(transcription)
		if dsErr != nil {
			fmt.Fprintf(os.Stderr, "Error en DeepSeek: %v\n", dsErr)
			return ctx.SendQuoted(core.TextMessage("⚠️ (Fallback a transcripción cruda)\n\n"+transcription), ctx.Message)
		}
		if err := ctx.SendQuoted(core.TextMessage("✨ \n"+cleanText), ctx.Message); err != nil {
			return err
		}
		return ctx.React("✅")
	}

	return nil
}

// Handle replica el addon original, reaccionando con ❌ ante cualquier fallo.
func (t Trans) Handle(ctx *core.Context) error {
	if ctx == nil {
		return nil
	}

	var audio *waE2E.AudioMessage
	var target *waE2E.Message
	if ctx.Message != nil && ctx.Message.Message != nil {
		audio = ctx.Message.Message.GetAudioMessage()
		if audio != nil {
			target = ctx.Message.Message
		}
	}
	if audio == nil {
		if quoted := ctx.QuotedMessage(); quoted != nil {
			if qa := quoted.GetAudioMessage(); qa != nil {
				audio = qa
				target = quoted
			}
		}
	}

	if audio == nil {
		return ctx.React("❓")
	}

	if err := transProcesar(ctx, target, ctx.Command); err != nil {
		fmt.Fprintf(os.Stderr, "Error en addon de transcripción: %v\n", err)
		return ctx.React("❌")
	}
	return nil
}

func init() {
	core.Register(Trans{})
}
