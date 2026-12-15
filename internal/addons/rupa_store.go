package addons

import (
	"database/sql"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync/atomic"
	"time"
	"unicode"

	"golang.org/x/text/unicode/norm"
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

// rupaBumpInteractions registra una interacción sin alterar la afinidad: esa
// sola la decide el delta de S2.
func rupaBumpInteractions(db *sql.DB, jid, name string) {
	if jid == "" {
		return
	}
	now := time.Now().UnixMilli()
	_, err := db.Exec(`INSERT INTO rupa_users(jid,name,affinity,interactions,updated)
		VALUES(?,?,0,1,?) ON CONFLICT(jid) DO UPDATE SET
		name=CASE WHEN excluded.name<>'' THEN excluded.name ELSE rupa_users.name END,
		interactions=rupa_users.interactions+1, updated=excluded.updated`,
		jid, name, now)
	if err != nil {
		slogRupa("contar interacción", err)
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

func rupaInsertMemory(db *sql.DB, userJID, chatJID, fact string, importance int, embedding []byte) {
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

// rupaSearchMemories implementa BM25 sobre el texto `fact` de los recuerdos
// válidos, combinado con importancia y recencia.
func rupaSearchMemories(db *sql.DB, query, userJID string, limit int) []string {
	if limit <= 0 {
		limit = 5
	}
	rows, err := db.Query(`SELECT fact,importance,COALESCE(created,0) FROM rupa_memories
		WHERE invalid_at IS NULL AND (?='' OR user_jid=?)
		ORDER BY importance DESC, id DESC LIMIT 2000`, userJID, userJID)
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
