// anime.go: descarga episodios de jkanime con el CLI jkanime-scrapper y
// los envía como vídeo o documento (si pasan de 63 MB).
package addons

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"whatsbot-go/internal/core"
)

const (
	anTimeout  = 15 * time.Minute
	anMaxConns = 16
)

var anDocLimit = int64(63 * 1024 * 1024)

var (
	anBin            = func() string { return os.Getenv("JKANIME_BIN") }
	anTemp           = func() string { return filepath.Join(os.TempDir(), "jkanime") }
	anRunner         = func(dir string, args ...string) ([]byte, error) { return anRunCLI(dir, args...) }
	anMu             sync.Mutex
	anSearchSessions = map[string]*anSearchSession{}
	anSessionTTL     = 10 * time.Minute
)

type anSearchSession struct {
	Items     []anSearchItem
	CreatedAt time.Time
}

type anSearchItem struct {
	Title  string `json:"title"`
	Slug   string `json:"slug"`
	URL    string `json:"url"`
	Type   string `json:"type"`
	Status string `json:"status"`
	Image  string `json:"image"`
}
type anSearch struct {
	Items []anSearchItem `json:"items"`
}
type anEpisode struct {
	Number     int    `json:"number"`
	Output     string `json:"output"`
	Resolution string `json:"resolution"`
	Status     string `json:"status"`
	Error      string `json:"error"`
}
type anDownload struct {
	Title    string      `json:"title"`
	Episodes []anEpisode `json:"episodes"`
	Error    string      `json:"error"`
}

type Anime struct{}

func init() { core.Register(Anime{}) }

func (Anime) Commands() []string { return []string{"an", "anime"} }
func (Anime) IsHeavy() bool      { return true }

func anBinary() string {
	if b := strings.TrimSpace(anBin()); b != "" {
		return b
	}
	return "jkanime"
}

func anRunCLI(dir string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), anTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, anBinary(), args...)
	cmd.Dir = dir
	var stdout, stderr strings.Builder
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("jkanime: %w: %s", err, anTail(stderr.String(), 300))
	}
	return []byte(stdout.String()), nil
}

func anTail(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) <= n {
		return s
	}
	return s[len(s)-n:]
}

// anParseArgs separa la consulta, el episodio y el número de conexiones.
func anParseArgs(args []string) (query, ep string, conns int) {
	ep, conns, queryParts := "1", anMaxConns, []string{}
	for _, a := range args {
		l := strings.ToLower(strings.TrimSpace(a))
		switch {
		case strings.HasPrefix(l, "--ep="):
			ep = a[len("--ep="):]
		case strings.HasPrefix(l, "-ep="):
			ep = a[len("-ep="):]
		case strings.HasPrefix(l, "--connections="):
			conns, _ = strconv.Atoi(a[len("--connections="):])
		case strings.HasPrefix(l, "connections="):
			conns, _ = strconv.Atoi(a[len("connections="):])
		case strings.HasPrefix(l, "http://") || strings.HasPrefix(l, "https://") ||
			l == "all" || l == "todos" || strings.Contains(l, "-") || anIsNumber(l):
			if anIsNumber(l) || l == "all" || l == "todos" || strings.Contains(l, "-") {
				ep = l
			} else {
				queryParts = append(queryParts, a)
			}
		default:
			queryParts = append(queryParts, a)
		}
	}
	if conns < 1 || conns > 32 {
		conns = anMaxConns
	}
	return strings.Join(queryParts, " "), ep, conns
}

func anIsNumber(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

func anSessionKey(ctx *core.Context) string {
	if ctx == nil {
		return ""
	}
	sender := ctx.SenderJID().String()
	if sender == "" {
		sender = ctx.ChatJID().String()
	}
	return sender
}

func anStoreSearch(ctx *core.Context, items []anSearchItem) {
	anMu.Lock()
	defer anMu.Unlock()
	for key, sess := range anSearchSessions {
		if time.Since(sess.CreatedAt) > anSessionTTL {
			delete(anSearchSessions, key)
		}
	}
	anSearchSessions[anSessionKey(ctx)] = &anSearchSession{Items: items, CreatedAt: time.Now()}
}

func anTakeSearch(ctx *core.Context) ([]anSearchItem, bool) {
	anMu.Lock()
	defer anMu.Unlock()
	sess, ok := anSearchSessions[anSessionKey(ctx)]
	if !ok || time.Since(sess.CreatedAt) > anSessionTTL {
		delete(anSearchSessions, anSessionKey(ctx))
		return nil, false
	}
	delete(anSearchSessions, anSessionKey(ctx))
	return sess.Items, true
}

func anMenuText(items []anSearchItem, prefix string) string {
	lines := []string{"🔍 *Resultados de jkanime:*", ""}
	for i, it := range items {
		if i >= 8 {
			break
		}
		extra := strings.TrimSpace(it.Type + " · " + it.Status)
		if extra == "·" {
			extra = ""
		}
		lines = append(lines, fmt.Sprintf("%d 〉*%s*%s", i+1, it.Title, func() string {
			if extra != "" {
				return " (" + extra + ")"
			}
			return ""
		}()))
	}
	lines = append(lines, "", "Responde con el número para descargar, ej: `"+prefix+" 1`.")
	return strings.Join(lines, "\n")
}

func anSendMenu(ctx *core.Context, items []anSearchItem, prefix string) error {
	results := make([]ytdlSearchResult, 0, len(items))
	for _, it := range items {
		results = append(results, ytdlSearchResult{Title: it.Title, URL: it.URL, Channel: it.Type, Thumbnail: it.Image})
	}
	caption := anMenuText(items, prefix)
	mosaic, err := ytdlBuildMosaic(results, &http.Client{})
	if err != nil || len(mosaic) == 0 {
		return ctx.SendText(caption)
	}
	return ctx.SendImage(mosaic, caption)
}

func anPrefix(ctx *core.Context) string {
	if ctx == nil {
		return ".an"
	}
	p := strings.TrimSpace(ctx.Prefix + ctx.Command)
	if p == "" {
		return ".an"
	}
	return p
}

func (Anime) Handle(ctx *core.Context) error {
	if ctx == nil {
		return nil
	}
	prefix := anPrefix(ctx)

	slug := ""
	query, ep, conns := "", "1", anMaxConns
	if len(ctx.Args) > 0 && anIsNumber(ctx.Args[0]) {
		items, ok := anTakeSearch(ctx)
		if !ok {
			return ctx.Reply("❌ No tienes una búsqueda activa. Usa `" + prefix + " <nombre>` primero.")
		}
		idx, _ := strconv.Atoi(ctx.Args[0])
		if idx < 1 || idx > len(items) {
			return ctx.Reply(fmt.Sprintf("❌ Elige entre 1 y %d.", len(items)))
		}
		slug = items[idx-1].Slug
		query, ep, conns = anParseArgs(ctx.Args[1:])
	} else {
		query, ep, conns = anParseArgs(ctx.Args)
	}

	if slug == "" && strings.TrimSpace(query) == "" {
		if err := ctx.React("❓"); err != nil {
			return err
		}
		return ctx.SendText("🎬 Uso: `" + prefix + " <nombre>` para buscar y elegir un resultado.\nEj: `" + prefix + " frieren`, luego `" + prefix + " 1`.")
	}
	if err := ctx.React("⏳"); err != nil {
		return err
	}

	dir, err := os.MkdirTemp(anTemp(), "an-")
	if err != nil {
		if err := os.MkdirAll(anTemp(), 0o700); err == nil {
			dir, err = os.MkdirTemp(anTemp(), "an-")
		}
	}
	if err != nil {
		return anFail(ctx, err)
	}
	defer os.RemoveAll(dir)

	if slug == "" {
		searchRaw, err := anRunner(dir, "--json", "search", query)
		if err != nil {
			return anFail(ctx, err)
		}
		var found anSearch
		if err := json.Unmarshal(searchRaw, &found); err != nil {
			return anFail(ctx, fmt.Errorf("respuesta de búsqueda inválida: %w", err))
		}
		if len(found.Items) == 0 {
			_ = ctx.React("❌")
			return ctx.SendText("❌ No encontré ese anime en jkanime.")
		}
		if len(found.Items) > 1 {
			anStoreSearch(ctx, found.Items)
			if err := anSendMenu(ctx, found.Items, prefix); err != nil {
				return anFail(ctx, err)
			}
			return ctx.React("✅")
		}
		slug = found.Items[0].Slug
	}
	if slug == "" {
		return anFail(ctx, fmt.Errorf("el resultado no trae slug"))
	}

	dlArgs := []string{"--json", "download", slug, "--ep", ep, "--connections", strconv.Itoa(conns), "-o", dir}
	dlRaw, err := anRunner(dir, dlArgs...)
	if err != nil {
		return anFail(ctx, err)
	}
	var result anDownload
	if err := json.Unmarshal(dlRaw, &result); err != nil {
		return anFail(ctx, fmt.Errorf("respuesta de descarga inválida: %w", err))
	}
	if result.Error != "" {
		return anFail(ctx, fmt.Errorf("%s", result.Error))
	}
	if len(result.Episodes) == 0 || result.Episodes[0].Output == "" {
		return anFail(ctx, fmt.Errorf("jkanime no devolvió archivo"))
	}
	first := result.Episodes[0]
	if first.Error != "" {
		return anFail(ctx, fmt.Errorf("%s", first.Error))
	}
	path := first.Output
	if !filepath.IsAbs(path) {
		path = filepath.Join(dir, path)
	}
	info, err := os.Stat(path)
	if err != nil {
		return anFail(ctx, err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return anFail(ctx, err)
	}
	titulo := result.Title
	caption := fmt.Sprintf("🎬 *%s* — Episodio %d", titulo, first.Number)
	if info.Size() > anDocLimit {
		err = ctx.SendDocument(data, filepath.Base(path), caption)
	} else {
		err = ctx.SendVideo(data, caption, false)
	}
	if err != nil {
		return anFail(ctx, err)
	}
	return ctx.React("✅")
}

func anFail(ctx *core.Context, err error) error {
	slog.Error("❌ [an]", "error", err)
	_ = ctx.React("❌")
	return ctx.SendText("❌ No pude descargar el episodio: " + err.Error())
}
