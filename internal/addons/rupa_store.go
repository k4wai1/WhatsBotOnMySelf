package addons

import (
	"database/sql"
	"encoding/binary"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	_ "modernc.org/sqlite"

	"whatsbot-go/internal/core"
)

const (
	rupaHardCapMB    = 100
	rupaPruneStartMB = 90
	rupaPruneStopMB  = 85
	rupaStateTTL     = 48 * time.Hour
)

var (
	rupaHardCap     atomic.Int64
	rupaPruneStart  atomic.Int64
	rupaPruneStop   atomic.Int64
	rupaMaxStickers = 60
	rupaDBPath      = func() string { return core.DataPath("rupa.db") }
	rupaStickersDir = func() string { return core.DataPath("assets", "stickers_rupa") }
	rupaOpenDB      = openRupaDB
)

func init() {
	rupaHardCap.Store(int64(rupaHardCapMB) * 1024 * 1024)
	rupaPruneStart.Store(int64(rupaPruneStartMB) * 1024 * 1024)
	rupaPruneStop.Store(int64(rupaPruneStopMB) * 1024 * 1024)
}

func openRupaDB() (*sql.DB, error) {
	path := rupaDBPath()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	dsn := "file:" + path + "?_pragma=busy_timeout(10000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	if err := db.Ping(); err != nil {
		_ = db.Close()
		return nil, err
	}
	if err := rupaMigrate(db); err != nil {
		_ = db.Close()
		return nil, err
	}
	return db, nil
}

func rupaMigrate(db *sql.DB) error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS rupa_settings (key TEXT PRIMARY KEY, value INTEGER NOT NULL)`,
		`CREATE TABLE IF NOT EXISTS rupa_users (jid TEXT PRIMARY KEY, name TEXT, affinity INTEGER DEFAULT 0,
			notes TEXT, opinion TEXT, interactions INTEGER DEFAULT 0, updated INTEGER)`,
		`CREATE TABLE IF NOT EXISTS rupa_chats (jid TEXT PRIMARY KEY, enabled INTEGER DEFAULT 0,
			perspective TEXT, updated INTEGER)`,
		`CREATE TABLE IF NOT EXISTS rupa_memories (id INTEGER PRIMARY KEY AUTOINCREMENT, user_jid TEXT,
			chat_jid TEXT, fact TEXT, importance INTEGER DEFAULT 5, embedding BLOB,
			invalid_at INTEGER, created INTEGER)`,
		`CREATE TABLE IF NOT EXISTS rupa_stickers (id INTEGER PRIMARY KEY AUTOINCREMENT, file TEXT,
			description TEXT, uses INTEGER DEFAULT 0, created INTEGER)`,
		`CREATE TABLE IF NOT EXISTS rupa_states (id INTEGER PRIMARY KEY AUTOINCREMENT, author TEXT,
			summary TEXT, liked INTEGER DEFAULT 0, created INTEGER, expires INTEGER)`,
	}
	for _, q := range stmts {
		if _, err := db.Exec(q); err != nil {
			return err
		}
	}
	for _, col := range []struct{ name, def string }{
		{"hash", "TEXT"}, {"last_used", "INTEGER"},
	} {
		rows, err := db.Query(`PRAGMA table_info(rupa_stickers)`)
		if err != nil {
			return err
		}
		found := false
		for rows.Next() {
			var cid int
			var name, ctype string
			var notnull, pk int
			var dflt any
			if rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk) == nil && name == col.name {
				found = true
			}
		}
		_ = rows.Close()
		if !found {
			if _, err := db.Exec(`ALTER TABLE rupa_stickers ADD COLUMN ` + col.name + ` ` + col.def); err != nil {
				return err
			}
		}
	}
	return nil
}

func rupaSetting(db *sql.DB, key string, def bool) bool {
	var v int
	if err := db.QueryRow(`SELECT value FROM rupa_settings WHERE key=?`, key).Scan(&v); err != nil {
		return def
	}
	return v != 0
}

func rupaSetSetting(db *sql.DB, key string, value bool) error {
	_, err := db.Exec(`INSERT INTO rupa_settings(key,value) VALUES(?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`,
		key, rupaBoolInt(value))
	return err
}

func rupaBoolInt(v bool) int {
	if v {
		return 1
	}
	return 0
}

func rupaChatEnabled(db *sql.DB, chat string) bool {
	return rupaSetting(db, "chat:"+chat, false)
}

func rupaSetChat(db *sql.DB, chat string, enabled bool) error {
	return rupaSetSetting(db, "chat:"+chat, enabled)
}

func rupaTouchUser(db *sql.DB, jid, name string, delta int) {
	if jid == "" {
		return
	}
	now := time.Now().UnixMilli()
	_, err := db.Exec(`INSERT INTO rupa_users(jid,name,affinity,interactions,updated)
		VALUES(?,?,?,1,?) ON CONFLICT(jid) DO UPDATE SET
		name=CASE WHEN excluded.name<>'' THEN excluded.name ELSE rupa_users.name END,
		affinity=MAX(-100,MIN(100,rupa_users.affinity+excluded.affinity)),
		interactions=rupa_users.interactions+1, updated=excluded.updated`,
		jid, name, delta, now)
	if err != nil {
		slogRupa("touch user", err)
	}
}

func rupaUser(db *sql.DB, jid string) (name, opinion string, affinity, interactions int) {
	_ = db.QueryRow(`SELECT COALESCE(name,''),COALESCE(opinion,''),affinity,interactions FROM rupa_users WHERE jid=?`, jid).
		Scan(&name, &opinion, &affinity, &interactions)
	return
}

func slogRupa(what string, err error) {
	slog.Error("❌ [rupa] "+what, "error", err)
}

func rupaAddMemory(db *sql.DB, userJID, chatJID, fact string, importance int, embedding []byte) {
	if strings.TrimSpace(fact) == "" {
		return
	}
	if importance < 1 {
		importance = 1
	}
	if importance > 10 {
		importance = 10
	}
	_, err := db.Exec(`INSERT INTO rupa_memories(user_jid,chat_jid,fact,importance,embedding,created)
		VALUES(?,?,?,?,?,?)`, userJID, chatJID, fact, importance, embedding, time.Now().UnixMilli())
	if err != nil {
		slogRupa("guardar memoria", err)
	}
}

func rupaSearchMemories(db *sql.DB, query, userJID string, limit int) []string {
	if limit <= 0 {
		limit = 5
	}
	like := "%" + strings.TrimSpace(query) + "%"
	rows, err := db.Query(`SELECT fact FROM rupa_memories WHERE invalid_at IS NULL AND (?='' OR user_jid=?)
		AND fact LIKE ? ORDER BY importance DESC, id DESC LIMIT ?`, userJID, userJID, like, limit)
	if err != nil {
		return nil
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var fact string
		if rows.Scan(&fact) == nil {
			out = append(out, fact)
		}
	}
	if len(out) == 0 && strings.TrimSpace(query) != "" {
		out = rupaSearchByEmbedding(db, query, userJID, limit)
	}
	return out
}

func rupaSearchByEmbedding(db *sql.DB, query, userJID string, limit int) []string {
	q := rupaEmbed(query)
	if len(q) == 0 {
		return nil
	}
	rows, err := db.Query(`SELECT fact,embedding FROM rupa_memories WHERE invalid_at IS NULL AND embedding IS NOT NULL
		AND (?='' OR user_jid=?) ORDER BY importance DESC, id DESC LIMIT 200`, userJID, userJID)
	if err != nil {
		return nil
	}
	defer rows.Close()
	type scored struct {
		fact  string
		score float64
	}
	all := []scored{}
	for rows.Next() {
		var fact string
		var blob []byte
		if rows.Scan(&fact, &blob) != nil || len(blob) != len(q) {
			continue
		}
		all = append(all, scored{fact: fact, score: rupaCosine(q, blob)})
	}
	sort.Slice(all, func(i, j int) bool { return all[i].score > all[j].score })
	out := []string{}
	for _, s := range all {
		if s.score <= 0.01 {
			break
		}
		out = append(out, s.fact)
		if len(out) >= limit {
			break
		}
	}
	return out
}

func rupaCosine(a, b []byte) float64 {
	var dot, na, nb float64
	for i := 0; i+4 <= len(a) && i+4 <= len(b); i += 4 {
		x := float64(math.Float32frombits(binary.LittleEndian.Uint32(a[i:])))
		y := float64(math.Float32frombits(binary.LittleEndian.Uint32(b[i:])))
		dot += x * y
		na += x * x
		nb += y * y
	}
	if na == 0 || nb == 0 {
		return 0
	}
	return dot / (math.Sqrt(na) * math.Sqrt(nb))
}

func rupaInvalidateMemory(db *sql.DB, id int64) {
	_, err := db.Exec(`UPDATE rupa_memories SET invalid_at=? WHERE id=?`, time.Now().UnixMilli(), id)
	if err != nil {
		slogRupa("invalidar memoria", err)
	}
}

func rupaSetPerspective(db *sql.DB, chat, text string) {
	if strings.TrimSpace(text) == "" {
		return
	}
	_, err := db.Exec(`INSERT INTO rupa_chats(jid,enabled,perspective,updated) VALUES(?,0,?,?)
		ON CONFLICT(jid) DO UPDATE SET perspective=excluded.perspective, updated=excluded.updated`,
		chat, text, time.Now().UnixMilli())
	if err != nil {
		slogRupa("guardar perspectiva", err)
	}
}

func rupaPerspective(db *sql.DB, chat string) string {
	var text string
	_ = db.QueryRow(`SELECT COALESCE(perspective,'') FROM rupa_chats WHERE jid=?`, chat).Scan(&text)
	return text
}

func rupaEmbed(text string) []byte {
	const dims = 32
	vec := make([]float32, dims)
	for _, r := range strings.ToLower(text) {
		if r >= 'a' && r <= 'z' {
			vec[int(r-'a')%dims]++
		}
	}
	buf := make([]byte, dims*4)
	for i, v := range vec {
		binary.LittleEndian.PutUint32(buf[i*4:], math.Float32bits(v))
	}
	return buf
}

func rupaInvalidateSimilar(db *sql.DB, fact string) {
	words := strings.Fields(strings.ToLower(fact))
	if len(words) == 0 {
		return
	}
	key := words[0]
	if len(key) < 4 {
		return
	}
	_, _ = db.Exec(`UPDATE rupa_memories SET invalid_at=? WHERE invalid_at IS NULL AND fact LIKE ?`,
		time.Now().UnixMilli(), "%"+key+"%")
}
