package addons

import (
	"context"
	"database/sql"
	"encoding/base64"
	"fmt"
	"os"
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

func rupaSendSticker(ctx *core.Context, db *sql.DB, desc string) bool {
	var file, idstr string
	var id int64
	query := `SELECT id,file,description FROM rupa_stickers ORDER BY uses DESC, id DESC LIMIT 1`
	args := []any{}
	if strings.TrimSpace(desc) != "" {
		query = `SELECT id,file,description FROM rupa_stickers WHERE description LIKE ? ORDER BY uses DESC, id DESC LIMIT 1`
		args = append(args, "%"+desc+"%")
	}
	err := db.QueryRow(query, args...).Scan(&id, &file, &idstr)
	if err != nil {
		return false
	}
	data, err := os.ReadFile(file)
	if err != nil {
		return false
	}
	animated := strings.Contains(string(data[:minInt(len(data), 64)]), "ANMF")
	if err := ctx.SendSticker(data, animated); err != nil {
		return false
	}
	_, _ = db.Exec(`UPDATE rupa_stickers SET uses=uses+1 WHERE id=?`, id)
	return true
}

func rupaMaybeSteal(ctx *core.Context, db *sql.DB, msg *events.Message) {
	var count int
	if err := db.QueryRow(`SELECT COUNT(*) FROM rupa_stickers`).Scan(&count); err != nil {
		return
	}
	if count >= rupaMaxStickers {
		rupaEvictStickers(db, rupaStickersDir(), 0)
	}
	data := rupaTakeStickerCandidate(msg.Info.Chat.String())
	var err error
	if len(data) == 0 {
		data, err = ctx.Client.Download(context.Background(), msg.Message.GetStickerMessage())
	}
	if err != nil || len(data) == 0 {
		return
	}
	desc := "sticker"
	if rupaVision != nil && llmAvailable() {
		dataURL := "data:image/webp;base64," + base64.StdEncoding.EncodeToString(data)
		if d, err := rupaVision(dataURL, rupaGetConfig().VisionStickerPrompt); err == nil && d != "" {
			desc = d
		}
	}
	if err := os.MkdirAll(rupaStickersDir(), 0o700); err != nil {
		return
	}
	name := fmt.Sprintf("rupa_%d.webp", time.Now().UnixMilli())
	path := filepath.Join(rupaStickersDir(), name)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		return
	}
	_, _ = db.Exec(`INSERT INTO rupa_stickers(file,description,uses,created) VALUES(?,?,0,?)`, path, desc, time.Now().UnixMilli())
	_, _ = rupaPrune(db, false)
}

var (
	rupaStickerCandMu sync.Mutex
	rupaStickerCands  = map[string][]byte{}
)

func rupaCacheStickerCandidate(chat string, data []byte) {
	rupaStickerCandMu.Lock()
	rupaStickerCands[chat] = append([]byte(nil), data...)
	rupaStickerCandMu.Unlock()
}

func rupaTakeStickerCandidate(chat string) []byte {
	rupaStickerCandMu.Lock()
	defer rupaStickerCandMu.Unlock()
	data := rupaStickerCands[chat]
	delete(rupaStickerCands, chat)
	return data
}
