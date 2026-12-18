//go:build rupa

package addons

import (
	"database/sql"
	"fmt"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
	_ "modernc.org/sqlite"

	"whatsbot-go/internal/core"
)

const (
	rupaHardCapMB                = 100
	rupaPruneStartMB             = 90
	rupaPruneStopMB              = 85
	rupaStateTTL                 = 48 * time.Hour
	rupaPruneProtectedImportance = 8
	rupaStorageTargetPct         = 75
	rupaVacuumCooldownDefault    = 6 * time.Hour
)

var (
	rupaMaintainMu   sync.Mutex
	rupaVacuumMu     sync.Mutex
	rupaVacuumLast   time.Time
	rupaVacuumGap    = rupaVacuumCooldownDefault
	rupaVacuumNow    = time.Now
	rupaVacuumDiskFn = rupaDiskFree
)

var (
	rupaHardCap     atomic.Int64
	rupaPruneStart  atomic.Int64
	rupaPruneStop   atomic.Int64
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
	for _, tbl := range []struct {
		name string
		cols []struct{ name, def string }
	}{
		{"rupa_stickers", []struct{ name, def string }{{"hash", "TEXT"}, {"last_used", "INTEGER"}}},
		{"rupa_states", []struct{ name, def string }{{"dedupe", "TEXT"}}},
	} {
		for _, col := range tbl.cols {
			rows, err := db.Query(`PRAGMA table_info(` + tbl.name + `)`)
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
				if _, err := db.Exec(`ALTER TABLE ` + tbl.name + ` ADD COLUMN ` + col.name + ` ` + col.def); err != nil {
					return err
				}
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

func rupaClampAffinity(v int) int {
	if v < -100 {
		return -100
	}
	if v > 100 {
		return 100
	}
	return v
}

func rupaTouchUser(db *sql.DB, jid, name string, delta int) {
	norm, ok := rupaNormalizeUserJIDString(jid)
	if !ok {
		return
	}
	now := time.Now().UnixMilli()
	_, err := db.Exec(`INSERT INTO rupa_users(jid,name,affinity,interactions,updated)
		VALUES(?,?,?,1,?) ON CONFLICT(jid) DO UPDATE SET
		name=CASE WHEN excluded.name<>'' THEN excluded.name ELSE rupa_users.name END,
		affinity=MAX(-100,MIN(100,rupa_users.affinity+excluded.affinity)),
		interactions=rupa_users.interactions+1, updated=excluded.updated`,
		norm, name, rupaClampAffinity(delta), now)
	if err != nil {
		slogRupa("touch user", err)
	}
}

// rupaBumpInteractions registra una interacción sin alterar la afinidad: esa
// sola la decide S2. Debe llamarse una única vez por interacción real.
func rupaBumpInteractions(db *sql.DB, jid, name string) {
	norm, ok := rupaNormalizeUserJIDString(jid)
	if !ok {
		return
	}
	now := time.Now().UnixMilli()
	_, err := db.Exec(`INSERT INTO rupa_users(jid,name,affinity,interactions,updated)
		VALUES(?,?,0,1,?) ON CONFLICT(jid) DO UPDATE SET
		name=CASE WHEN excluded.name<>'' THEN excluded.name ELSE rupa_users.name END,
		interactions=rupa_users.interactions+1, updated=excluded.updated`,
		norm, name, now)
	if err != nil {
		slogRupa("contar interacción", err)
	}
}

// rupaApplyS2User aplica afinidad/nombre/opinión desde S2 sin incrementar
// interacciones (ese contador lo gestiona una sola vez rupaDeliver).
func rupaApplyS2User(db *sql.DB, jid, name string, delta int, opinion string) {
	norm, ok := rupaNormalizeUserJIDString(jid)
	if !ok {
		return
	}
	now := time.Now().UnixMilli()
	_, err := db.Exec(`INSERT INTO rupa_users(jid,name,affinity,opinion,interactions,updated)
		VALUES(?,?,?,?,0,?) ON CONFLICT(jid) DO UPDATE SET
		name=CASE WHEN excluded.name<>'' THEN excluded.name ELSE rupa_users.name END,
		affinity=MAX(-100,MIN(100,rupa_users.affinity+excluded.affinity)),
		opinion=CASE WHEN excluded.opinion<>'' THEN excluded.opinion ELSE rupa_users.opinion END,
		updated=excluded.updated`,
		norm, name, rupaClampAffinity(delta), opinion, now)
	if err != nil {
		slogRupa("aplicar perfil S2", err)
	}
}

func rupaUser(db *sql.DB, jid string) (name, opinion string, affinity, interactions int) {
	norm, ok := rupaNormalizeUserJIDString(jid)
	if !ok {
		return
	}
	_ = db.QueryRow(`SELECT COALESCE(name,''),COALESCE(opinion,''),affinity,interactions FROM rupa_users WHERE jid=?`, norm).
		Scan(&name, &opinion, &affinity, &interactions)
	return
}

func slogRupa(what string, err error) {
	slog.Error("❌ [rupa] "+what, "error", err)
}

func rupaInsertMemory(db *sql.DB, userJID, chatJID, fact string, importance int, embedding []byte) {
	userJID = strings.TrimSpace(userJID)
	chatJID = rupaNormalizeChatJIDString(chatJID)
	fact = strings.TrimSpace(fact)
	if userJID == "" || chatJID == "" || fact == "" {
		slog.Warn("rupa: memoria rechazada", "motivo", "user_jid, chat_jid o fact vacío",
			"user_jid_vacio", userJID == "", "chat_jid_vacio", chatJID == "")
		return
	}
	if utf8.RuneCountInString(fact) > rupaS2MaxFactRunes {
		slog.Warn("rupa: memoria rechazada", "motivo", "fact excede longitud máxima")
		return
	}
	normUser, ok := rupaNormalizeUserJIDString(userJID)
	if !ok {
		slog.Warn("rupa: memoria rechazada", "motivo", "user_jid no es un JID de usuario válido")
		return
	}
	if importance < 1 {
		importance = 1
	}
	if importance > 10 {
		importance = 10
	}
	_, err := db.Exec(`INSERT INTO rupa_memories(user_jid,chat_jid,fact,importance,embedding,created)
		VALUES(?,?,?,?,?,?)`, normUser, chatJID, fact, importance, embedding, time.Now().UnixMilli())
	if err != nil {
		slogRupa("guardar memoria", err)
	}
}

func rupaAddMemory(db *sql.DB, userJID, chatJID, fact string, importance int, embedding []byte) {
	rupaInsertMemory(db, userJID, chatJID, fact, importance, embedding)
	rupaBudgetHook(db)
}

var rupaStopwords = map[string]struct{}{
	"a": {}, "al": {}, "algo": {}, "algun": {}, "alguna": {}, "algunas": {}, "alguno": {}, "algunos": {},
	"ante": {}, "antes": {}, "aquel": {}, "aquella": {}, "aquellas": {}, "aquello": {}, "aquellos": {},
	"aqui": {}, "asi": {}, "aun": {}, "bajo": {}, "bastante": {}, "bien": {}, "cada": {}, "casi": {},
	"como": {}, "con": {}, "contra": {}, "cual": {}, "cuales": {}, "cualquier": {}, "cuando": {},
	"cuanto": {}, "cuanta": {}, "de": {}, "del": {}, "demas": {}, "desde": {}, "donde": {}, "dos": {},
	"el": {}, "ella": {}, "ellas": {}, "ello": {}, "ellos": {}, "en": {}, "entre": {}, "era": {},
	"erais": {}, "eran": {}, "eras": {}, "eres": {}, "es": {}, "esa": {}, "esas": {}, "ese": {},
	"eso": {}, "esos": {}, "esta": {}, "estaba": {}, "estado": {}, "estamos": {}, "estan": {},
	"estar": {}, "estas": {}, "este": {}, "esto": {}, "estos": {}, "estoy": {}, "fue": {}, "fueron": {},
	"ha": {}, "haber": {}, "habia": {}, "han": {}, "has": {}, "hasta": {}, "hay": {}, "he": {},
	"hemos": {}, "hola": {}, "la": {}, "las": {}, "le": {}, "les": {}, "lo": {}, "los": {}, "mas": {},
	"me": {}, "mi": {}, "mis": {}, "mucho": {}, "muy": {}, "nada": {}, "ni": {}, "no": {}, "nos": {},
	"nosotros": {}, "nuestra": {}, "nuestro": {}, "o": {}, "os": {}, "otra": {}, "otras": {}, "otro": {},
	"otros": {}, "para": {}, "pero": {}, "poco": {}, "por": {}, "porque": {}, "que": {}, "quien": {},
	"quienes": {}, "se": {}, "sea": {}, "segun": {}, "ser": {}, "si": {}, "sin": {}, "sobre": {},
	"sois": {}, "somos": {}, "son": {}, "soy": {}, "su": {}, "sus": {}, "tambien": {}, "tanto": {},
	"te": {}, "tiene": {}, "tienen": {}, "todo": {}, "todos": {}, "tu": {}, "tus": {}, "un": {},
	"una": {}, "unas": {}, "uno": {}, "unos": {}, "usted": {}, "ustedes": {}, "vosotros": {},
	"vuestra": {}, "vuestro": {}, "y": {}, "ya": {}, "yo": {},
}

// rupaNormalize pasa a minúsculas, descompone y elimina tildes/diacríticos,
// dejando solo letras y dígitos separados por espacios.
func rupaNormalize(text string) string {
	text = norm.NFD.String(strings.ToLower(text))
	var b strings.Builder
	b.Grow(len(text))
	for _, r := range text {
		switch {
		case unicode.Is(unicode.Mn, r):
			continue
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			b.WriteRune(r)
		default:
			b.WriteByte(' ')
		}
	}
	return b.String()
}

// rupaTokenize conserva repeticiones (para TF) y descarta stopwords.
func rupaTokenize(text string) []string {
	words := strings.Fields(rupaNormalize(text))
	out := make([]string, 0, len(words))
	for _, w := range words {
		if len([]rune(w)) < 2 {
			continue
		}
		if _, stop := rupaStopwords[w]; stop {
			continue
		}
		out = append(out, w)
	}
	return out
}

func rupaUniqueTokens(tokens []string) []string {
	seen := make(map[string]struct{}, len(tokens))
	out := make([]string, 0, len(tokens))
	for _, t := range tokens {
		if _, ok := seen[t]; ok {
			continue
		}
		seen[t] = struct{}{}
		out = append(out, t)
	}
	return out
}

// rupaTokenBlob guarda los tokens normalizados en la columna embedding.
// El scoring real siempre se recalcula desde fact para tolerar blobs viejos.
func rupaTokenBlob(text string) []byte {
	tokens := rupaTokenize(text)
	if len(tokens) == 0 {
		return nil
	}
	return []byte(strings.Join(tokens, " "))
}

type rupaMemoryDoc struct {
	fact       string
	importance int
	created    int64
	tf         map[string]int
	length     int
}

type rupaScoredMemory struct {
	fact  string
	score float64
	imp   int
	at    int64
}

// rupaSearchMemories mantiene la firma histórica, pero exige usuario real y
// descarta filas sin chat_jid. Las rutas de prompt usan rupaSearchMemoriesForChat.
func rupaSearchMemories(db *sql.DB, query, userJID string, limit int) []string {
	return rupaSearchMemoriesInternal(db, query, userJID, "", limit)
}

// rupaSearchMemoriesForChat aísla estrictamente por usuario y chat.
func rupaSearchMemoriesForChat(db *sql.DB, query, userJID, chatJID string, limit int) []string {
	return rupaSearchMemoriesInternal(db, query, userJID, chatJID, limit)
}

func rupaSearchMemoriesInternal(db *sql.DB, query, userJID, chatJID string, limit int) []string {
	if db == nil {
		return nil
	}
	if limit <= 0 {
		limit = 5
	}
	normUser, ok := rupaNormalizeUserJIDString(userJID)
	if !ok {
		return nil
	}
	chatJID = rupaNormalizeChatJIDString(chatJID)
	where := `invalid_at IS NULL AND user_jid=? AND COALESCE(chat_jid,'')<>''`
	args := []any{normUser}
	if chatJID != "" {
		where += ` AND chat_jid=?`
		args = append(args, chatJID)
	}
	rows, err := db.Query(`SELECT fact,importance,COALESCE(created,0) FROM rupa_memories
		WHERE `+where+`
		ORDER BY importance DESC, id DESC LIMIT 2000`, args...)
	if err != nil {
		return nil
	}
	defer rows.Close()

	docs := []rupaMemoryDoc{}
	for rows.Next() {
		var fact string
		var importance int
		var created int64
		if rows.Scan(&fact, &importance, &created) != nil {
			continue
		}
		tokens := rupaTokenize(fact)
		if len(tokens) == 0 {
			continue
		}
		tf := make(map[string]int, len(tokens))
		for _, t := range tokens {
			tf[t]++
		}
		docs = append(docs, rupaMemoryDoc{
			fact: fact, importance: importance, created: created, tf: tf, length: len(tokens),
		})
	}
	if len(docs) == 0 {
		return nil
	}

	now := time.Now().UnixMilli()
	qTokens := rupaUniqueTokens(rupaTokenize(query))
	if len(qTokens) == 0 {
		return rupaRankWithoutQuery(docs, limit)
	}

	const (
		bm25K1     = 1.2
		bm25B      = 0.75
		impWeight  = 0.35
		recWeight  = 0.25
		recHalfDay = 30.0
	)
	df := make(map[string]int, len(qTokens))
	totalLen := 0
	for _, d := range docs {
		totalLen += d.length
		for _, t := range qTokens {
			if d.tf[t] > 0 {
				df[t]++
			}
		}
	}
	n := float64(len(docs))
	avgLen := float64(totalLen) / n
	if avgLen <= 0 {
		avgLen = 1
	}

	scored := make([]rupaScoredMemory, 0, len(docs))
	for _, d := range docs {
		var term float64
		matches := 0
		for _, t := range qTokens {
			tf := float64(d.tf[t])
			if tf == 0 {
				continue
			}
			matches++
			idf := math.Log(1 + (n-float64(df[t])+0.5)/(float64(df[t])+0.5))
			dl := float64(d.length)
			term += idf * (tf * (bm25K1 + 1)) / (tf + bm25K1*(1-bm25B+bm25B*dl/avgLen))
		}
		if matches == 0 {
			continue
		}
		imp := float64(d.importance) / 10.0
		rec := 0.0
		if d.created > 0 {
			ageDays := float64(now-d.created) / float64(24*time.Hour/time.Millisecond)
			if ageDays < 0 {
				ageDays = 0
			}
			rec = math.Exp(-ageDays / recHalfDay)
		}
		scored = append(scored, rupaScoredMemory{
			fact: d.fact, score: term + impWeight*imp + recWeight*rec, imp: d.importance, at: d.created,
		})
	}
	if len(scored) == 0 {
		return nil
	}
	sort.SliceStable(scored, func(i, j int) bool {
		if scored[i].score == scored[j].score {
			if scored[i].imp == scored[j].imp {
				return scored[i].at > scored[j].at
			}
			return scored[i].imp > scored[j].imp
		}
		return scored[i].score > scored[j].score
	})
	out := make([]string, 0, minInt(len(scored), limit))
	for _, s := range scored {
		out = append(out, s.fact)
		if len(out) >= limit {
			break
		}
	}
	return out
}

// rupaRankWithoutQuery devuelve los recuerdos más importantes/recientes cuando
// la consulta no aporta términos útiles (todo stopwords).
func rupaRankWithoutQuery(docs []rupaMemoryDoc, limit int) []string {
	sort.SliceStable(docs, func(i, j int) bool {
		if docs[i].importance == docs[j].importance {
			return docs[i].created > docs[j].created
		}
		return docs[i].importance > docs[j].importance
	})
	out := make([]string, 0, minInt(len(docs), limit))
	for _, d := range docs {
		out = append(out, d.fact)
		if len(out) >= limit {
			break
		}
	}
	return out
}

func rupaActiveStates(db *sql.DB, jids []string) []string {
	if len(jids) == 0 {
		return nil
	}
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(jids)), ",")
	args := make([]any, 0, len(jids)+1)
	args = append(args, time.Now().UnixMilli())
	for _, j := range jids {
		args = append(args, j)
	}
	rows, err := db.Query(`SELECT author,summary FROM rupa_states
		WHERE expires IS NOT NULL AND expires > ? AND author IN (`+placeholders+`)
		ORDER BY created DESC LIMIT 20`, args...)
	if err != nil {
		return nil
	}
	defer rows.Close()
	seen := map[string]struct{}{}
	out := []string{}
	for rows.Next() {
		var author, summary string
		if rows.Scan(&author, &summary) != nil || strings.TrimSpace(summary) == "" {
			continue
		}
		key := author + "\x00" + summary
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, author+": "+summary)
	}
	return out
}

func rupaInvalidateMemory(db *sql.DB, id int64) {
	if id <= 0 {
		return
	}
	_, err := db.Exec(`UPDATE rupa_memories SET invalid_at=? WHERE id=?`, time.Now().UnixMilli(), id)
	if err != nil {
		slogRupa("invalidar memoria", err)
	}
}

func rupaSetPerspective(db *sql.DB, chat, text string) {
	chat = rupaNormalizeChatJIDString(chat)
	text = strings.TrimSpace(text)
	if chat == "" || text == "" {
		if chat == "" {
			slog.Warn("rupa: perspectiva rechazada", "motivo", "chat vacío")
		}
		return
	}
	if utf8.RuneCountInString(text) > rupaS2MaxPerspectiveRunes {
		slog.Warn("rupa: perspectiva rechazada", "motivo", "texto excede longitud máxima")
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
	chat = rupaNormalizeChatJIDString(chat)
	if chat == "" {
		return ""
	}
	var text string
	_ = db.QueryRow(`SELECT COALESCE(perspective,'') FROM rupa_chats WHERE jid=?`, chat).Scan(&text)
	return text
}

func rupaStorageLimits() (limit, target int64) {
	limit = rupaPruneStart.Load()
	if limit <= 0 {
		if cfg := rupaGetConfig(); cfg.Tuning.SoftLimitMB > 0 {
			limit = int64(cfg.Tuning.SoftLimitMB) * 1024 * 1024
		}
	}
	if limit <= 0 {
		limit = int64(rupaPruneStartMB) * 1024 * 1024
	}
	target = rupaPruneStop.Load()
	if target <= 0 || target >= limit {
		target = limit * rupaStorageTargetPct / 100
	}
	if target <= 0 {
		target = limit * rupaStorageTargetPct / 100
	}
	return limit, target
}

// rupaDeleteOldMemories borra primero los recuerdos de menor importancia y
// más antiguos, preservando los protegidos (importance >= 8).
func rupaDeleteOldMemories(db *sql.DB, bytesToFree int64) (int64, int, error) {
	if bytesToFree <= 0 {
		return 0, 0, nil
	}
	rows, err := db.Query(`SELECT id, COALESCE(length(fact),0)+COALESCE(length(embedding),0)+
		COALESCE(length(user_jid),0)+COALESCE(length(chat_jid),0)+128
		FROM rupa_memories WHERE importance < ?
		ORDER BY importance ASC, created ASC, id ASC`, rupaPruneProtectedImportance)
	if err != nil {
		return 0, 0, err
	}
	var ids []int64
	var freed int64
	closed := false
	for rows.Next() {
		var id, sz int64
		if err := rows.Scan(&id, &sz); err != nil {
			continue
		}
		if sz < 1 {
			sz = 1
		}
		ids = append(ids, id)
		freed += sz
		if freed >= bytesToFree {
			closed = true
			_ = rows.Close()
			break
		}
	}
	if !closed {
		_ = rows.Close()
	}
	if len(ids) == 0 {
		return 0, 0, nil
	}
	tx, err := db.Begin()
	if err != nil {
		return 0, 0, err
	}
	deleted := 0
	for _, id := range ids {
		if _, err := tx.Exec(`DELETE FROM rupa_memories WHERE id=?`, id); err != nil {
			_ = tx.Rollback()
			return 0, deleted, err
		}
		deleted++
	}
	if err := tx.Commit(); err != nil {
		return 0, 0, err
	}
	return freed, deleted, nil
}

// rupaDiskFree devuelve bytes libres en la partición del path.
func rupaDiskFree(path string) (int64, error) {
	dir := path
	if info, err := os.Stat(path); err == nil && !info.IsDir() {
		dir = filepath.Dir(path)
	}
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		return 0, err
	}
	return int64(st.Bavail) * int64(st.Bsize), nil
}

// rupaVacuumIfDue ejecuta VACUUM solo si pasó el cooldown (salvo force) y hay
// espacio libre suficiente (tamaño actual de la DB + margen). No mantiene
// ningún lock mientras VACUUM corre.
func rupaVacuumIfDue(db *sql.DB, force bool) (bool, error) {
	if db == nil {
		return false, nil
	}
	rupaVacuumMu.Lock()
	if !force && !rupaVacuumLast.IsZero() && rupaVacuumNow().Sub(rupaVacuumLast) < rupaVacuumGap {
		rupaVacuumMu.Unlock()
		return false, nil
	}
	rupaVacuumLast = rupaVacuumNow()
	rupaVacuumMu.Unlock()

	path := rupaDBPath()
	need := int64(0)
	for _, suffix := range []string{"", "-wal", "-shm"} {
		if info, err := os.Stat(path + suffix); err == nil {
			need += info.Size()
		}
	}
	need += need/10 + 1024*1024
	free, err := rupaVacuumDiskFn(path)
	if err != nil {
		slogRupa("espacio libre para VACUUM", err)
		return false, nil
	}
	if free < need {
		slog.Warn("rupa: VACUUM omitido", "motivo", "espacio libre insuficiente", "libre", free, "necesario", need)
		return false, nil
	}
	if err := rupaVacuumExec(db); err != nil {
		return false, err
	}
	return true, nil
}

var rupaVacuumExec = func(db *sql.DB) error {
	_, err := db.Exec(`VACUUM`)
	return err
}

// rupaMaintainStorage aplica retención determinista y mantiene el uso por
// debajo del umbral configurado (soft_limit_mb, 90 MB por defecto), con
// objetivo interno al 75% del umbral. Solo ejecuta WAL checkpoint/VACUUM cuando
// el tamaño supera el umbral.
func rupaMaintainStorage(db *sql.DB, force bool) (int64, error) {
	if db == nil {
		return 0, nil
	}
	if !rupaMaintainMu.TryLock() {
		_, _, total := rupaUsage(db)
		return total, nil
	}
	defer rupaMaintainMu.Unlock()

	limit, target := rupaStorageLimits()
	now := time.Now().UnixMilli()
	if _, err := db.Exec(`DELETE FROM rupa_states WHERE expires IS NOT NULL AND expires < ?`, now); err != nil {
		slogRupa("limpiar estados", err)
	}
	if _, err := db.Exec(`DELETE FROM rupa_memories WHERE invalid_at IS NOT NULL`); err != nil {
		slogRupa("limpiar memorias invalidadas", err)
	}
	if _, err := db.Exec(`DELETE FROM rupa_memories
		WHERE COALESCE(TRIM(user_jid),'')='' OR COALESCE(TRIM(chat_jid),'')=''`); err != nil {
		slogRupa("limpiar memorias sin chat/usuario", err)
	}

	_, _, total := rupaUsage(db)
	if total <= limit && !force {
		return total, nil
	}
	if total > limit {
		if _, err := db.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
			slogRupa("checkpoint poda", err)
		}
		_, _, total = rupaUsage(db)
		if total <= limit && !force {
			return total, nil
		}
	}
	if total <= limit {
		// force=true con tamaño ya bajo el umbral: solo limpieza barata, sin VACUUM.
		return total, nil
	}

	vacuumSkipped := false
	consolidated := false
	for iter := 0; iter < 32 && total > limit; iter++ {
		before := total
		excess := total - target
		if excess < 1 {
			excess = 1
		}
		if !consolidated {
			consolidated = true
			if n := rupaSummarizeLowMemories(db); n > 0 {
				_, _, total = rupaUsage(db)
				continue
			}
		}
		_, deleted, err := rupaDeleteOldMemories(db, excess)
		if err != nil {
			return total, fmt.Errorf("rupa: borrado de memorias por poda: %w", err)
		}
		if deleted == 0 {
			dbBytes, stickerBytes, _ := rupaUsage(db)
			if stickerBytes > 0 {
				keep := target - dbBytes
				if keep < 0 {
					keep = 0
				}
				rupaEvictStickers(db, rupaStickersDir(), keep)
			}
		}
		if total > limit {
			if _, err := db.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
				slogRupa("checkpoint poda", err)
			}
			// Sobre el techo duro se ignora el cooldown: hay que recuperar
			// espacio ya. El chequeo de disco libre sigue aplicando siempre.
			forceVacuum := total > rupaHardCap.Load()
			executed, err := rupaVacuumIfDue(db, forceVacuum)
			if err != nil {
				slogRupa("VACUUM de poda", err)
			}
			if !executed {
				vacuumSkipped = true
				_, _, total = rupaUsage(db)
				break
			}
		}
		_, _, total = rupaUsage(db)
		if total >= before && deleted == 0 {
			break
		}
	}
	// Emergencia: si aún se supera el techo duro (p. ej. todo son memorias
	// protegidas), se borra por importancia ascendente como último recurso.
	hardCap := rupaHardCap.Load()
	for total > hardCap {
		before := total
		res, err := db.Exec(`DELETE FROM rupa_memories WHERE id IN (
			SELECT id FROM rupa_memories ORDER BY importance ASC, created ASC LIMIT 200)`)
		if err != nil {
			return total, fmt.Errorf("rupa: borrado de emergencia de memorias: %w", err)
		}
		deleted, _ := res.RowsAffected()
		if deleted == 0 {
			rupaEvictStickers(db, rupaStickersDir(), 0)
		}
		if _, err := db.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
			slogRupa("checkpoint de emergencia", err)
		}
		if _, _, total = rupaUsage(db); deleted == 0 && total >= before {
			break
		}
	}
	if total > limit {
		if vacuumSkipped {
			slog.Warn("rupa: poda incompleta sin VACUUM (espacio o cooldown)", "total", total, "limite", limit)
			return total, nil
		}
		return total, fmt.Errorf("rupa supera el umbral de %d MB tras la poda: %d bytes",
			limit/(1024*1024), total)
	}
	return total, nil
}

// rupaMergeIdentityDuplicates fusiona de forma idempotente una identidad
// duplicada (p. ej. @lid antigua) en su JID canónico (PN o LID limpio).
// Es un helper de mantenimiento: no se ejecuta automáticamente en producción.
func rupaMergeIdentityDuplicates(db *sql.DB, oldJID, canonicalJID string) error {
	if db == nil {
		return fmt.Errorf("rupa: db nil")
	}
	oldNorm, ok := rupaNormalizeUserJIDString(oldJID)
	if !ok {
		return fmt.Errorf("rupa: JID antiguo inválido: %q", oldJID)
	}
	newNorm, ok := rupaNormalizeUserJIDString(canonicalJID)
	if !ok {
		return fmt.Errorf("rupa: JID canónico inválido: %q", canonicalJID)
	}
	if oldNorm == newNorm {
		return nil
	}

	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	type userRow struct {
		exists                 bool
		name, opinion, notes   string
		affinity, interactions int
		updated                int64
	}
	loadUser := func(jid string) (userRow, error) {
		var r userRow
		err := tx.QueryRow(`SELECT COALESCE(name,''),COALESCE(opinion,''),COALESCE(notes,''),
			COALESCE(affinity,0),COALESCE(interactions,0),COALESCE(updated,0)
			FROM rupa_users WHERE jid=?`, jid).Scan(&r.name, &r.opinion, &r.notes, &r.affinity, &r.interactions, &r.updated)
		if err == sql.ErrNoRows {
			return r, nil
		}
		if err != nil {
			return r, err
		}
		r.exists = true
		return r, nil
	}
	oldRow, err := loadUser(oldNorm)
	if err != nil {
		return err
	}
	newRow, err := loadUser(newNorm)
	if err != nil {
		return err
	}
	if oldRow.exists {
		if !newRow.exists {
			_, err = tx.Exec(`INSERT INTO rupa_users(jid,name,affinity,notes,opinion,interactions,updated)
				VALUES(?,?,?,?,?,?,?)`, newNorm, oldRow.name, rupaClampAffinity(oldRow.affinity), oldRow.notes,
				oldRow.opinion, oldRow.interactions, oldRow.updated)
		} else {
			name := newRow.name
			if strings.TrimSpace(name) == "" {
				name = oldRow.name
			}
			opinion := newRow.opinion
			if strings.TrimSpace(opinion) == "" {
				opinion = oldRow.opinion
			}
			notes := newRow.notes
			if strings.TrimSpace(notes) == "" {
				notes = oldRow.notes
			}
			updated := newRow.updated
			if oldRow.updated > updated {
				updated = oldRow.updated
			}
			_, err = tx.Exec(`UPDATE rupa_users SET name=?,affinity=?,notes=?,opinion=?,interactions=?,updated=? WHERE jid=?`,
				name, rupaClampAffinity(newRow.affinity+oldRow.affinity), notes, opinion,
				newRow.interactions+oldRow.interactions, updated, newNorm)
		}
		if err != nil {
			return err
		}
		if _, err := tx.Exec(`DELETE FROM rupa_users WHERE jid=?`, oldNorm); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(`UPDATE rupa_memories SET user_jid=? WHERE user_jid=?`, newNorm, oldNorm); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE rupa_states SET author=? WHERE author=?`, newNorm, oldNorm); err != nil {
		return err
	}
	// Fusionar también la fila de chat DM si existía bajo la identidad antigua.
	var oldChatPersp string
	var oldChatUpdated int64
	err = tx.QueryRow(`SELECT COALESCE(perspective,''),COALESCE(updated,0) FROM rupa_chats WHERE jid=?`, oldNorm).
		Scan(&oldChatPersp, &oldChatUpdated)
	if err == nil {
		var newChatPersp string
		var newChatUpdated int64
		err2 := tx.QueryRow(`SELECT COALESCE(perspective,''),COALESCE(updated,0) FROM rupa_chats WHERE jid=?`, newNorm).
			Scan(&newChatPersp, &newChatUpdated)
		if err2 == sql.ErrNoRows {
			if _, err := tx.Exec(`UPDATE rupa_chats SET jid=? WHERE jid=?`, newNorm, oldNorm); err != nil {
				return err
			}
		} else if err2 == nil {
			persp := newChatPersp
			if strings.TrimSpace(persp) == "" {
				persp = oldChatPersp
			}
			upd := newChatUpdated
			if oldChatUpdated > upd {
				upd = oldChatUpdated
			}
			if _, err := tx.Exec(`UPDATE rupa_chats SET perspective=?,updated=? WHERE jid=?`, persp, upd, newNorm); err != nil {
				return err
			}
			if _, err := tx.Exec(`DELETE FROM rupa_chats WHERE jid=?`, oldNorm); err != nil {
				return err
			}
		} else {
			return err2
		}
	} else if err != sql.ErrNoRows {
		return err
	}
	return tx.Commit()
}
