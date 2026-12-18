package addons

// llm.go centraliza las llamadas a modelos de lenguaje.
//
// Orden de uso:
//  1. Servidor de IA propio (compatible con OpenAI), configurado con
//     LLM_BASE_URL + LLM_API_KEY (y opcionalmente LLM_MODEL).
//  2. Respaldo con la API oficial de DeepSeek usando DEEPSEEK_API_KEY.
//
// Los addons solo llaman a llmChat / llmChatMessage y no se preocupan por
// cuál proveedor respondió.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

const (
	llmDefaultModel    = "deepseek-v4.1-flash-free"
	llmFallbackURLReal = "https://api.deepseek.com/chat/completions"
	llmFallbackModel   = "deepseek-chat"
)

var (
	llmHTTP = &http.Client{Timeout: 120 * time.Second}

	llmRetryMax     = 2
	llmRetryBase    = 500 * time.Millisecond
	llmRetryMaxWait = 8 * time.Second
	llmRetrySleep   = func(ctx context.Context, d time.Duration) error {
		timer := time.NewTimer(d)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
			return nil
		}
	}
	llmRetryJitter = func(max int64) int64 {
		if max <= 0 {
			return 0
		}
		return time.Now().UnixNano() % max
	}
	llmMaxBodyBytes int64 = 8 << 20

	llmServerURL = func() string {
		base := strings.TrimSpace(os.Getenv("LLM_BASE_URL"))
		return strings.TrimRight(base, "/")
	}
	llmServerKey = func() string {
		return strings.TrimSpace(os.Getenv("LLM_API_KEY"))
	}
	llmServerModel = func() string {
		if m := strings.TrimSpace(os.Getenv("LLM_MODEL")); m != "" {
			return m
		}
		return llmDefaultModel
	}
)

// llmRetryableStatus indica errores transitorios: 429 y 5xx.
func llmRetryableStatus(code int) bool {
	return code == http.StatusTooManyRequests || (code >= 500 && code <= 599)
}

// llmRetryAfter parsea Retry-After numérico (segundos).
func llmRetryAfter(h string) (time.Duration, bool) {
	h = strings.TrimSpace(h)
	if h == "" {
		return 0, false
	}
	if n, err := strconv.Atoi(h); err == nil && n >= 0 {
		return time.Duration(n) * time.Second, true
	}
	return 0, false
}

// llmBackoff calcula la espera exponencial con jitter para el intento i (0-based).
func llmBackoff(attempt int) time.Duration {
	if attempt < 0 {
		attempt = 0
	}
	d := llmRetryBase << uint(attempt)
	if d > llmRetryMaxWait {
		d = llmRetryMaxWait
	}
	jitter := llmRetryJitter(int64(d / 2))
	return d + time.Duration(jitter)
}

// llmRequest describe una petición de chat completions.
type llmRequest struct {
	Messages      []any
	Temperature   *float64
	MaxTokens     int
	JSONMode      bool
	Tools         []map[string]any
	ToolChoice    any
	Timeout       time.Duration
	HTTP          *http.Client
	FallbackURL   string
	FallbackKey   string
	FallbackModel string
}

// llmAvailable indica si hay al menos un proveedor configurado.
func llmAvailable() bool {
	if llmServerURL() != "" && llmServerKey() != "" {
		return true
	}
	return strings.TrimSpace(os.Getenv("DEEPSEEK_API_KEY")) != ""
}

// llmChat devuelve el texto de la respuesta del asistente.
func llmChat(ctx context.Context, req llmRequest) (string, error) {
	msg, err := llmChatMessage(ctx, req)
	if err != nil {
		return "", err
	}
	return llmContent(msg), nil
}

// llmChatMessage devuelve el mensaje completo del asistente. Es útil para
// conservar tool_calls en addons como chat.
func llmChatMessage(ctx context.Context, req llmRequest) (map[string]any, error) {
	if len(req.Messages) == 0 {
		return nil, errors.New("llm: no hay mensajes")
	}

	var primaryErr error
	if base := llmServerURL(); base != "" && llmServerKey() != "" {
		msg, err := llmDo(ctx, base+"/chat/completions", llmServerKey(), llmServerModel(), req)
		if err == nil {
			return msg, nil
		}
		primaryErr = err
		slog.Warn("LLM: falló el servidor de IA, usando respaldo DeepSeek", "error", err)
	}

	fbURL := strings.TrimSpace(req.FallbackURL)
	usingRealFallback := fbURL == ""
	if usingRealFallback {
		fbURL = llmFallbackURLReal
	}
	fbKey := strings.TrimSpace(req.FallbackKey)
	if fbKey == "" {
		fbKey = strings.TrimSpace(os.Getenv("DEEPSEEK_API_KEY"))
	}
	if usingRealFallback && fbKey == "" {
		if primaryErr != nil {
			return nil, fmt.Errorf("llm: servidor de IA: %w; DEEPSEEK_API_KEY no configurada", primaryErr)
		}
		return nil, errors.New("llm: configura LLM_BASE_URL/LLM_API_KEY o DEEPSEEK_API_KEY")
	}

	fbModel := strings.TrimSpace(req.FallbackModel)
	if fbModel == "" {
		fbModel = llmFallbackModel
	}
	return llmDo(ctx, fbURL, fbKey, fbModel, req)
}

func llmDo(ctx context.Context, url, key, model string, req llmRequest) (map[string]any, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if req.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, req.Timeout)
		defer cancel()
	}

	body := map[string]any{"model": model, "messages": req.Messages}
	if req.Temperature != nil {
		body["temperature"] = *req.Temperature
	}
	if req.MaxTokens > 0 {
		body["max_tokens"] = req.MaxTokens
	}
	if req.JSONMode {
		body["response_format"] = map[string]any{"type": "json_object"}
	}
	if len(req.Tools) > 0 {
		body["tools"] = req.Tools
		choice := req.ToolChoice
		if choice == nil {
			choice = "auto"
		}
		body["tool_choice"] = choice
	}

	raw, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}

	client := req.HTTP
	if client == nil {
		client = llmHTTP
	}

	var lastErr error
	retryWait := time.Duration(0)
	for attempt := 0; attempt <= llmRetryMax; attempt++ {
		if attempt > 0 {
			wait := retryWait
			if wait <= 0 {
				wait = llmBackoff(attempt - 1)
			}
			if err := llmRetrySleep(ctx, wait); err != nil {
				return nil, lastErr
			}
		}
		retryWait = 0
		msg, retryAfter, retryable, err := llmDoOnce(ctx, client, url, key, raw)
		if err == nil {
			return msg, nil
		}
		lastErr = err
		if !retryable || ctx.Err() != nil {
			return nil, err
		}
		retryWait = retryAfter
	}
	return nil, lastErr
}

// llmDoOnce hace una petición y clasifica el fallo como reintentable o no.
func llmDoOnce(ctx context.Context, client *http.Client, url, key string, raw []byte) (map[string]any, time.Duration, bool, error) {
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(raw))
	if err != nil {
		return nil, 0, false, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if key != "" {
		httpReq.Header.Set("Authorization", "Bearer "+key)
	}
	res, err := client.Do(httpReq)
	if err != nil {
		// Errores de red/timeout: reintentables salvo cancelación del contexto.
		return nil, 0, ctx.Err() == nil, err
	}
	defer res.Body.Close()

	payload, err := io.ReadAll(io.LimitReader(res.Body, llmMaxBodyBytes))
	if err != nil {
		return nil, 0, true, err
	}
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		httpErr := fmt.Errorf("llm: HTTP %d: %s", res.StatusCode, llmSnippet(payload))
		retryAfter, _ := llmRetryAfter(res.Header.Get("Retry-After"))
		return nil, retryAfter, llmRetryableStatus(res.StatusCode), httpErr
	}

	var parsed struct {
		Choices []struct {
			Message map[string]any `json:"message"`
		} `json:"choices"`
		Error *struct {
			Message string `json:"message"`
			Code    any    `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(payload, &parsed); err != nil {
		return nil, 0, false, fmt.Errorf("llm: respuesta inválida: %w", err)
	}
	if parsed.Error != nil && parsed.Error.Message != "" {
		return nil, 0, false, fmt.Errorf("llm: %s", parsed.Error.Message)
	}
	if len(parsed.Choices) == 0 || parsed.Choices[0].Message == nil {
		return nil, 0, false, fmt.Errorf("llm: respuesta sin choices: %s", llmSnippet(payload))
	}
	return parsed.Choices[0].Message, 0, false, nil
}

// llmContent extrae el texto de un mensaje del asistente.
func llmContent(msg map[string]any) string {
	if msg == nil {
		return ""
	}
	switch c := msg["content"].(type) {
	case string:
		return strings.TrimSpace(c)
	case []any:
		var b strings.Builder
		for _, part := range c {
			if m, ok := part.(map[string]any); ok {
				if text, ok := m["text"].(string); ok {
					b.WriteString(text)
				}
			}
		}
		return strings.TrimSpace(b.String())
	}
	return ""
}

func llmSnippet(raw []byte) string {
	s := strings.TrimSpace(string(raw))
	s = strings.ReplaceAll(s, "\n", " ")
	if len(s) > 300 {
		s = s[:300] + "…"
	}
	return s
}
