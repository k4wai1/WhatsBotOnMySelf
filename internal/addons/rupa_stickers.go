//go:build rupa

package addons

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"log/slog"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"go.mau.fi/whatsmeow/types/events"

	"whatsbot-go/internal/core"
)

var rupaVision = func(dataURL, prompt string) (string, error) {
	return imgChat(dataURL, prompt)
}

var (
	rupaStickerMu    sync.Mutex
	rupaStickerSeq   uint64
	rupaStickerCand  = map[string][]byte{}
	rupaStickerSeen  = map[string]rupaVisionCacheEntry{}
	rupaStickerSeenT = 24 * time.Hour
	rupaStickerMaxSz = 1 << 20
)

type rupaVisionCacheEntry struct {
	desc string
	at   time.Time
}

// rupaVisionOnce evita pagar dos veces la visión del mismo sticker (mismo
// SHA-256) dentro de la ventana de retención. Devuelve la descripción cacheada
// si ya existía (cached=true) y no llama al LLM.
func rupaVisionOnce(data []byte, prompt string) (desc string, cached bool) {
	if len(data) == 0 {
		return "", false
	}
	hash := rupaStickerHash(data)
	now := time.Now()
	rupaStickerMu.Lock()
	for h, e := range rupaStickerSeen {
		if now.Sub(e.at) > rupaStickerSeenT {
			delete(rupaStickerSeen, h)
		}
	}
	if e, ok := rupaStickerSeen[hash]; ok && e.desc != "" {
		rupaStickerMu.Unlock()
		return e.desc, true
	}
	rupaStickerMu.Unlock()

	d, err := rupaVision("data:image/webp;base64,"+base64.StdEncoding.EncodeToString(data), prompt)
	if err != nil || strings.TrimSpace(d) == "" {
		return "", false
	}
	d = strings.TrimSpace(d)
	rupaStickerMu.Lock()
	rupaStickerSeen[hash] = rupaVisionCacheEntry{desc: d, at: now}
	rupaStickerMu.Unlock()
	return d, false
}

// rupaValidSticker comprueba cabecera RIFF/WEBP, MIME real y animación (ANMF).
func rupaValidSticker(data []byte) (animated bool, err error) {
	if len(data) < 16 {
		return false, fmt.Errorf("sticker demasiado corto")
	}
	if len(data) > rupaStickerMaxSz {
		return false, fmt.Errorf("sticker excede %d bytes", rupaStickerMaxSz)
	}
	if string(data[0:4]) != "RIFF" || string(data[8:12]) != "WEBP" {
		return false, fmt.Errorf("cabecera WebP inválida")
	}
	chunks, perr := parseWebPChunks(data)
	if perr != nil {
		return false, perr
	}
	if !webpHasChunk(chunks, "VP8 ") && !webpHasChunk(chunks, "VP8L") {
		return false, fmt.Errorf("WebP sin imagen")
	}
	return webpHasChunk(chunks, "ANMF"), nil
}

func rupaStickerCatalog(db *sql.DB) []string {
	rows, err := db.Query(`SELECT description FROM rupa_stickers ORDER BY uses DESC, id DESC LIMIT ?`, rupaGetConfig().Tuning.MaxStickers)
	if err != nil {
		return nil
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var d string
		if rows.Scan(&d) == nil && d != "" {
			out = append(out, d)
		}
	}
	return out
}

// rupaSearchStickerDescriptions devuelve descripciones reales de los stickers
// guardados que coinciden con la consulta de la herramienta.
func rupaSearchStickerDescriptions(db *sql.DB, query string) []string {
	q := `SELECT description FROM rupa_stickers WHERE description<>''`
	args := []any{}
	if strings.TrimSpace(query) != "" {
		q += ` AND description LIKE ?`
		args = append(args, "%"+strings.TrimSpace(query)+"%")
	}
	q += ` ORDER BY uses DESC, id DESC LIMIT 5`
	rows, err := db.Query(q, args...)
	if err != nil {
		return nil
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var d string
		if rows.Scan(&d) == nil && d != "" {
			out = append(out, d)
		}
	}
	return out
}

func rupaSendSticker(ctx *core.Context, db *sql.DB, desc string) bool {
	var file, idstr string
	var id int64
	query := `SELECT id,file,description FROM rupa_stickers ORDER BY uses DESC, id DESC LIMIT 1`
	args := []any{}
	if strings.TrimSpace(desc) != "" {
		query = `SELECT id,file,description FROM rupa_stickers WHERE description LIKE ? ORDER BY uses DESC, id DESC LIMIT 1`
		args = append(args, "%"+desc+"%")
	}
	// Si la entrada elegida está corrupta o ausente, se prueba la siguiente.
	for tries := 0; tries < 5; tries++ {
		err := db.QueryRow(query, args...).Scan(&id, &file, &idstr)
		if err != nil {
			return false
		}
		data, err := os.ReadFile(file)
		animated, verr := rupaValidSticker(data)
		if err != nil || verr != nil {
			slog.Warn("rupa: sticker inválido, se omite", "file", file, "error", err, "validación", verr)
			if _, derr := db.Exec(`DELETE FROM rupa_stickers WHERE id=?`, id); derr != nil {
				return false
			}
			continue
		}
		if err := ctx.SendSticker(data, animated); err != nil {
			return false
		}
		now := time.Now().UnixMilli()
		_, _ = db.Exec(`UPDATE rupa_stickers SET uses=uses+1,last_used=? WHERE id=?`, now, id)
		return true
	}
	return false
}

func rupaStickerHash(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// rupaSaveSticker guarda un sticker con dedup por SHA-256 y tope estricto de 60.
func rupaSaveSticker(db *sql.DB, data []byte, description string) bool {
	if _, err := rupaValidSticker(data); err != nil {
		slog.Warn("rupa: sticker rechazado", "motivo", err)
		return false
	}
	hash := rupaStickerHash(data)

	// El hook se ejecuta fuera de rupaStickerMu: rupaPrune -> rupaEvictStickers
	// retoma ese mutex y, de llamarlo aquí dentro, se produciría un deadlock.
	saved := func() bool {
		rupaStickerMu.Lock()
		defer rupaStickerMu.Unlock()
		now := time.Now().UnixMilli()
		rupaStickerSeq++

		var existing int64
		err := db.QueryRow(`SELECT id FROM rupa_stickers WHERE hash=? LIMIT 1`, hash).Scan(&existing)
		if err == nil {
			_, _ = db.Exec(`UPDATE rupa_stickers SET last_used=?,uses=uses+1 WHERE id=?`, now, existing)
			return false
		}
		if err := os.MkdirAll(rupaStickersDir(), 0o700); err != nil {
			return false
		}
		name := fmt.Sprintf("rupa_%d_%d.webp", now, rupaStickerSeq)
		path := filepath.Join(rupaStickersDir(), name)
		if err := os.WriteFile(path, data, 0o600); err != nil {
			return false
		}
		if _, err := db.Exec(`INSERT INTO rupa_stickers(file,description,uses,hash,last_used,created) VALUES(?,?,0,?,?,?)`,
			path, description, hash, now, now); err != nil {
			_ = os.Remove(path)
			return false
		}
		rupaEvictStickersLocked(db, rupaStickersDir(), math.MaxInt64)
		return true
	}()
	rupaBudgetHook(db)
	return saved
}

func rupaFirstFrame(data []byte) []byte {
	if !strings.Contains(string(data[:minInt(len(data), 64)]), "ANMF") &&
		!strings.Contains(string(data[:minInt(len(data), 64)]), "ANIM") {
		return data
	}
	dir, err := os.MkdirTemp("", "rupa_frame_")
	if err != nil {
		return data
	}
	defer os.RemoveAll(dir)
	in, out := filepath.Join(dir, "in.webp"), filepath.Join(dir, "first.png")
	if err := os.WriteFile(in, data, 0o600); err != nil {
		return data
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "ffmpeg", "-y", "-threads", "1", "-filter_threads", "1",
		"-filter_complex_threads", "1", "-probesize", "1M", "-analyzeduration", "1M",
		"-i", in, "-frames:v", "1", "-c:v", "png", out)
	if _, err := cmd.CombinedOutput(); err == nil {
		if frame, err := os.ReadFile(out); err == nil && len(frame) > 0 {
			return frame
		}
	}
	raw := filepath.Join(dir, "f1.webp")
	if _, err := stickerWebpmux("-get", "frame", "1", in, "-o", raw); err == nil {
		if _, err := stickerDwebp("-quiet", raw, "-o", out); err == nil {
			if frame, err := os.ReadFile(out); err == nil && len(frame) > 0 {
				return frame
			}
		}
	}
	return data
}

func rupaMaybeSteal(ctx *core.Context, db *sql.DB, msg *events.Message) {
	if ctx.Client == nil || msg == nil || msg.Message == nil {
		return
	}
	data := rupaTakeStickerCandidate(msg.Info.Chat.String())
	var err error
	if len(data) == 0 {
		dlCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		data, err = ctx.Client.Download(dlCtx, msg.Message.GetStickerMessage())
		cancel()
	}
	if err != nil || len(data) == 0 {
		return
	}
	if _, err := rupaValidSticker(data); err != nil {
		slog.Warn("rupa: sticker entrante rechazado", "motivo", err)
		return
	}
	desc := "sticker"
	if rupaVision != nil && llmAvailable() {
		frame := rupaFirstFrame(data)
		if d, _ := rupaVisionOnce(frame, rupaGetConfig().VisionStickerPrompt); d != "" {
			desc = d
		}
	}
	rupaSaveSticker(db, data, desc)
}

func rupaCacheStickerCandidate(chat string, data []byte) {
	rupaStickerMu.Lock()
	rupaStickerCand[chat] = append([]byte(nil), data...)
	rupaStickerMu.Unlock()
}

func rupaTakeStickerCandidate(chat string) []byte {
	rupaStickerMu.Lock()
	defer rupaStickerMu.Unlock()
	data := rupaStickerCand[chat]
	delete(rupaStickerCand, chat)
	return data
}
