// anime.go: descarga episodios de jkanime con el CLI jkanime-scrapper y
// los envía como vídeo o documento (si pasan de 63 MB).
package addons

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"whatsbot-go/internal/core"
)

const (
	anTimeout  = 15 * time.Minute
	anMaxConns = 16
)

var anDocLimit = int64(63 * 1024 * 1024)

var (
	anBin    = func() string { return os.Getenv("JKANIME_BIN") }
	anTemp   = func() string { return filepath.Join(os.TempDir(), "jkanime") }
	anRunner = func(dir string, args ...string) ([]byte, error) { return anRunCLI(dir, args...) }
)

type anSearchItem struct {
	Title string `json:"title"`
	Slug  string `json:"slug"`
	URL   string `json:"url"`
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

func (Anime) Handle(ctx *core.Context) error {
	if ctx == nil {
		return nil
	}
	query, ep, conns := anParseArgs(ctx.Args)
	if strings.TrimSpace(query) == "" {
		if err := ctx.React("❓"); err != nil {
			return err
		}
		return ctx.SendText("🎬 Uso: `.an <nombre> [episodio]`\nEj: `.an frieren 1`, `.an one piece 1-12 connections=16`")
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
	slug := found.Items[0].Slug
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
	if titulo == "" {
		titulo = found.Items[0].Title
	}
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
