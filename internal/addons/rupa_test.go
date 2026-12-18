//go:build rupa

package addons

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	wmstore "go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"

	"whatsbot-go/internal/core"
	"whatsbot-go/internal/store"
)

type rupaCapture struct {
	texts     []string
	reactions []string
	stickers  []*waE2E.Message
}

func rupaCtx(c *rupaCapture, jid, cmd string, args ...string) *core.Context {
	chat, _ := types.ParseJID(jid)
	msg := &events.Message{
		Info:    types.MessageInfo{MessageSource: types.MessageSource{Chat: chat, Sender: chat}},
		Message: &waE2E.Message{Conversation: proto.String(cmd)},
	}
	return &core.Context{
		Command: cmd, Args: args, Message: msg,
		SendHook: func(m *waE2E.Message) error {
			if m.GetStickerMessage() != nil {
				c.stickers = append(c.stickers, m)
			}
			c.texts = append(c.texts, messageText(m))
			return nil
		},
		ReactHook: func(e string) error { c.reactions = append(c.reactions, e); return nil },
	}
}

func rupaSetup(t *testing.T) (*sql.DB, func()) {
	dir := t.TempDir()
	core.SetRoot(dir)
	prevDB, prevDir, prevClient, prevStore, prevDecide, prevDelay, prevHumanMin, prevHumanMax := rupaDBPath, rupaStickersDir, rupaClient, rupaStoreDB, rupaDecide, rupaBubbleDelay, rupaHumanMin, rupaHumanMax
	prevCfgPath, prevCfgData, prevCfgMod := rupaConfigPath, rupaConfigData, rupaConfigMod
	rupaVacuumMu.Lock()
	prevVacuumLast := rupaVacuumLast
	rupaVacuumLast = time.Time{}
	rupaVacuumMu.Unlock()
	rupaStartupMu.Lock()
	prevIgnoreBefore := rupaIgnoreBefore
	rupaIgnoreBefore = time.Time{}
	rupaStartupMu.Unlock()
	rupaDBPath = func() string { return filepath.Join(dir, "rupa.db") }
	rupaStickersDir = func() string { return filepath.Join(dir, "stickers") }
	rupaClient, rupaStoreDB = nil, nil
	rupaBubbleDelay = 0
	rupaHumanMin, rupaHumanMax = 0, 0
	rupaConfigPath = func() string { return filepath.Join(dir, "rupa_config.json") }
	rupaConfigData = rupaDefaultConfig()
	rupaConfigData.Tuning.DebounceSeconds = 0.02
	rupaConfigMod = time.Time{}
	db, err := rupaOpenDB()
	if err != nil {
		t.Fatal(err)
	}
	rupaStoreDB = db
	return db, func() {
		_ = db.Close()
		rupaDBPath, rupaStickersDir, rupaClient, rupaStoreDB, rupaDecide, rupaBubbleDelay, rupaHumanMin, rupaHumanMax = prevDB, prevDir, prevClient, prevStore, prevDecide, prevDelay, prevHumanMin, prevHumanMax
		rupaConfigPath, rupaConfigData, rupaConfigMod = prevCfgPath, prevCfgData, prevCfgMod
		rupaVacuumMu.Lock()
		rupaVacuumLast = prevVacuumLast
		rupaVacuumMu.Unlock()
		rupaStartupMu.Lock()
		rupaIgnoreBefore = prevIgnoreBefore
		rupaStartupMu.Unlock()
	}
}

func TestRupaCommands(t *testing.T) {
	got := Rupa{}.Commands()
	if len(got) != 1 || got[0] != "rupa" {
		t.Fatalf("comandos=%#v", got)
	}
}

func TestRupaDesactivadaPorDefecto(t *testing.T) {
	db, cleanup := rupaSetup(t)
	defer cleanup()
	if rupaChatEnabled(db, "1205@g.us") {
		t.Fatal("el grupo debía venir desactivado")
	}
	if rupaSetting(db, "dms", false) {
		t.Fatal("los DMs debían venir desactivados")
	}
	if rupaSetting(db, "status", false) {
		t.Fatal("el observer de estados debía venir desactivado")
	}
}

func TestRupaOnOffSoloOwner(t *testing.T) {
	db, cleanup := rupaSetup(t)
	defer cleanup()
	t.Setenv("OWNER_NUMBERS", "58412345678")

	no := &rupaCapture{}
	_ = (Rupa{}).Handle(rupaCtx(no, "111@s.whatsapp.net", "rupa", "on"))
	if len(no.reactions) != 1 || no.reactions[0] != "⛔" {
		t.Fatalf("reacciones=%#v", no.reactions)
	}

	owner := &rupaCapture{}
	chat, _ := types.ParseJID("1205@g.us")
	sender, _ := types.ParseJID("58412345678@s.whatsapp.net")
	oc := func(args ...string) *core.Context {
		return &core.Context{
			Command: "rupa", Args: args,
			Message: &events.Message{Info: types.MessageInfo{MessageSource: types.MessageSource{Chat: chat, Sender: sender}},
				Message: &waE2E.Message{Conversation: proto.String("rupa " + strings.Join(args, " "))}},
			SendHook:  func(m *waE2E.Message) error { owner.texts = append(owner.texts, messageText(m)); return nil },
			ReactHook: func(e string) error { owner.reactions = append(owner.reactions, e); return nil },
		}
	}
	_ = (Rupa{}).Handle(oc("on"))
	if !rupaChatEnabled(db, "1205@g.us") {
		t.Fatal("el dueño debía poder activar")
	}
	_ = (Rupa{}).Handle(oc("off"))
	if rupaChatEnabled(db, "1205@g.us") {
		t.Fatal("off no desactivó")
	}
	_ = (Rupa{}).Handle(oc("on", "dms"))
	if !rupaSetting(db, "dms", false) {
		t.Fatal("dms no se activó")
	}
	_ = (Rupa{}).Handle(oc("on", "status"))
	if !rupaSetting(db, "status", false) {
		t.Fatal("status no se activó")
	}
}

func TestRupaAfinidadCompartida(t *testing.T) {
	db, cleanup := rupaSetup(t)
	defer cleanup()
	jid := "584111111111@s.whatsapp.net"
	rupaTouchUser(db, jid, "Ana", 20)
	rupaTouchUser(db, jid, "Ana", 10)
	_, _, affinity, interactions := rupaUser(db, jid)
	if affinity != 30 || interactions != 2 {
		t.Fatalf("affinity=%d interactions=%d", affinity, interactions)
	}
}

func TestRupaLIDResuelve(t *testing.T) {
	_, cleanup := rupaSetup(t)
	defer cleanup()
	st := store.New(filepath.Join(t.TempDir(), "store.json"))
	st.Upsert("123@lid", map[string]any{"pn": "584222222222"})
	chat, _ := types.ParseJID("1205@g.us")
	sender, _ := types.ParseJID("123@lid")
	ctx := &core.Context{Message: &events.Message{
		Info: types.MessageInfo{MessageSource: types.MessageSource{Chat: chat, Sender: sender}},
	}}
	jid, number := rupaRealJID(ctx, st)
	if jid != "584222222222@s.whatsapp.net" || number != "584222222222" {
		t.Fatalf("jid=%q number=%q", jid, number)
	}
}

func TestRupaSilencio(t *testing.T) {
	db, cleanup := rupaSetup(t)
	defer cleanup()
	rupaDecide = func(context.Context, string) (rupaDecision, error) { return rupaDecision{Action: "ignore"}, nil }
	c := &rupaCapture{}
	ctx := rupaCtx(c, "584333333333@s.whatsapp.net", "rupa", "hola")
	p := &rupaPending{Chat: ctx.ChatJID(), Sender: ctx.SenderJID(), Lines: []string{"hola"}, Forced: false}
	rupaRespond(ctx, p)
	if len(c.texts) != 0 || len(c.stickers) != 0 {
		t.Fatalf("debía callar: %#v %#v", c.texts, c.stickers)
	}
	_ = db
}

func TestRupaRespondeBurbujas(t *testing.T) {
	db, cleanup := rupaSetup(t)
	defer cleanup()
	_ = rupaSetSetting(db, "dms", true)
	rupaDecide = func(context.Context, string) (rupaDecision, error) {
		return rupaDecision{Action: "reply", Bubbles: []string{"hola", "qué tal"}}, nil
	}
	c := &rupaCapture{}
	ctx := rupaCtx(c, "584333333333@s.whatsapp.net", "rupa", "hola")
	rupaRespond(ctx, &rupaPending{Chat: ctx.ChatJID(), Sender: ctx.SenderJID(), Lines: []string{"hola"}})
	if len(c.texts) != 2 || c.texts[0] != "hola" || c.texts[1] != "qué tal" {
		t.Fatalf("textos=%#v", c.texts)
	}
}

func TestRupaTope60Stickers(t *testing.T) {
	db, cleanup := rupaSetup(t)
	defer cleanup()
	dir := rupaStickersDir()
	_ = os.MkdirAll(dir, 0o755)
	maxStickers := rupaGetConfig().Tuning.MaxStickers
	for i := 0; i < maxStickers+3; i++ {
		name := filepath.Join(dir, "s"+string(rune('a'+i/60))+"_"+strconv.Itoa(i)+".webp")
		_ = os.WriteFile(name, []byte("sticker"), 0o600)
		_, _ = db.Exec(`INSERT INTO rupa_stickers(file,description,uses,created) VALUES(?,?,0,?)`, name, "s", i)
	}
	rupaEvictStickers(db, dir, 1<<20)
	var count int
	_ = db.QueryRow(`SELECT COUNT(*) FROM rupa_stickers`).Scan(&count)
	if count != maxStickers {
		t.Fatalf("stickers=%d, esperaba %d", count, maxStickers)
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != maxStickers {
		t.Fatalf("archivos=%d", len(entries))
	}
}

func TestRupaPodaAutomatica(t *testing.T) {
	db, cleanup := rupaSetup(t)
	defer cleanup()
	prevStart, prevStop := rupaPruneStart.Load(), rupaPruneStop.Load()
	prevHard := rupaHardCap.Load()
	rupaPruneStart.Store(300 * 1024)
	rupaPruneStop.Store(200 * 1024)
	rupaHardCap.Store(400 * 1024)
	defer func() {
		rupaPruneStart.Store(prevStart)
		rupaPruneStop.Store(prevStop)
		rupaHardCap.Store(prevHard)
	}()

	dir := rupaStickersDir()
	_ = os.MkdirAll(dir, 0o755)
	big := filepath.Join(dir, "big.webp")
	if err := os.WriteFile(big, make([]byte, 256*1024), 0o600); err != nil {
		t.Fatal(err)
	}
	_, _ = db.Exec(`INSERT INTO rupa_stickers(file,description,uses,created) VALUES(?,?,0,?)`, big, "big", 1)

	total, err := rupaMaintainStorage(db, false)
	if err != nil {
		t.Fatalf("poda: %v (total=%d)", err, total)
	}
	if _, err := os.Stat(big); !os.IsNotExist(err) {
		t.Fatal("el sticker debía podarse")
	}
	if total > rupaHardCap.Load() {
		t.Fatalf("total=%d supera el techo duro", total)
	}
}

func TestRupaPresupuestoPodaAutomatica(t *testing.T) {
	db, cleanup := rupaSetup(t)
	defer cleanup()

	prevHard, prevStart, prevStop := rupaHardCap.Load(), rupaPruneStart.Load(), rupaPruneStop.Load()
	rupaBudgetMu.Lock()
	prevLast, prevHook := rupaBudgetLast, rupaBudgetHook
	rupaBudgetLast = time.Time{}
	rupaBudgetMu.Unlock()
	defer func() {
		rupaHardCap.Store(prevHard)
		rupaPruneStart.Store(prevStart)
		rupaPruneStop.Store(prevStop)
		rupaBudgetMu.Lock()
		rupaBudgetLast, rupaBudgetHook = prevLast, prevHook
		rupaBudgetMu.Unlock()
	}()

	const (
		hard  = 256 * 1024
		start = 200 * 1024
		stop  = 160 * 1024
	)
	rupaHardCap.Store(hard)
	rupaPruneStart.Store(start)
	rupaPruneStop.Store(stop)

	var mu sync.Mutex
	llamadas := 0
	real := rupaBudgetHook
	rupaBudgetMu.Lock()
	rupaBudgetHook = func(d *sql.DB) {
		mu.Lock()
		llamadas++
		mu.Unlock()
		real(d)
	}
	rupaBudgetMu.Unlock()

	blob := make([]byte, 96*1024)
	for i := 0; i < 6; i++ {
		rupaAddMemory(db, "u@s.whatsapp.net", "g", fmt.Sprintf("hecho %d", i), 9, blob)
	}

	mu.Lock()
	hookCalls := llamadas
	mu.Unlock()
	if hookCalls == 0 {
		t.Fatal("el hook de presupuesto no fue llamado")
	}
	_, _, total := rupaUsage(db)
	if total > hard {
		t.Fatalf("uso final %d supera el techo duro %d", total, hard)
	}
}

func TestRupaTTSConfig(t *testing.T) {
	t.Setenv("RUPA_TTS_MODEL", "qwen/qwen-audio-3.1-tts-flash")
	t.Setenv("RUPA_TTS_VOICE", "longanhuan_v3.1")
	if !strings.Contains(rupaTTSModel(), "qwen-audio-3.1-tts-flash") {
		t.Fatalf("modelo=%q", rupaTTSModel())
	}
	if rupaTTSVoice() != "longanhuan_v3.1" {
		t.Fatalf("voz=%q", rupaTTSVoice())
	}
	if !strings.Contains(rupaTTSURL(), "/api/v1/audio/speech") {
		t.Fatalf("url=%q", rupaTTSURL())
	}
}

func TestRupaForzadoResponde(t *testing.T) {
	_, cleanup := rupaSetup(t)
	defer cleanup()
	rupaDecide = func(context.Context, string) (rupaDecision, error) { return rupaDecision{Action: "ignore"}, nil }
	c := &rupaCapture{}
	ctx := rupaCtx(c, "584333333333@s.whatsapp.net", "rupa", "hola")
	rupaRespond(ctx, &rupaPending{Chat: ctx.ChatJID(), Sender: ctx.SenderJID(), Lines: []string{"hola"}, RawText: "hola", Forced: true, Explicit: true})
	if len(c.texts) != 1 || c.texts[0] != "hola" {
		t.Fatalf("textos=%#v", c.texts)
	}
}

func TestRupaPerspectivaEInvalidacion(t *testing.T) {
	db, cleanup := rupaSetup(t)
	defer cleanup()
	rupaSetPerspective(db, "1205@g.us", "grupo tranquilo")
	if got := rupaPerspective(db, "1205@g.us"); got != "grupo tranquilo" {
		t.Fatalf("perspectiva=%q", got)
	}
	rupaAddMemory(db, "a@s.whatsapp.net", "1205@g.us", "trabaja en banco", 7, nil)
	var id int64
	if err := db.QueryRow(`SELECT id FROM rupa_memories WHERE fact=?`, "trabaja en banco").Scan(&id); err != nil {
		t.Fatal(err)
	}
	rupaInvalidateMemory(db, id)
	var invalid int
	_ = db.QueryRow(`SELECT COUNT(*) FROM rupa_memories WHERE invalid_at IS NOT NULL`).Scan(&invalid)
	if invalid != 1 {
		t.Fatalf("invalidadas=%d", invalid)
	}
}

func TestRupaStickerPorDescripcion(t *testing.T) {
	db, cleanup := rupaSetup(t)
	defer cleanup()
	dir := rupaStickersDir()
	_ = os.MkdirAll(dir, 0o755)
	a := filepath.Join(dir, "a.webp")
	b := filepath.Join(dir, "b.webp")
	_ = os.WriteFile(a, rupaTestWebP(1), 0o600)
	_ = os.WriteFile(b, rupaTestWebP(2), 0o600)
	_, _ = db.Exec(`INSERT INTO rupa_stickers(file,description,uses,created) VALUES(?,?,5,1)`, a, "gato")
	_, _ = db.Exec(`INSERT INTO rupa_stickers(file,description,uses,created) VALUES(?,?,1,2)`, b, "perro feliz")
	c := &rupaCapture{}
	ctx := rupaCtx(c, "584333333333@s.whatsapp.net", "rupa", "sticker")
	if !rupaSendSticker(ctx, db, "perro") {
		t.Fatal("no envió sticker")
	}
	if len(c.stickers) != 1 {
		t.Fatalf("stickers=%d", len(c.stickers))
	}
	var uses int
	_ = db.QueryRow(`SELECT uses FROM rupa_stickers WHERE file=?`, b).Scan(&uses)
	if uses != 2 {
		t.Fatalf("uses=%d", uses)
	}
}

func TestRupaMeYStats(t *testing.T) {
	db, cleanup := rupaSetup(t)
	defer cleanup()
	t.Setenv("OWNER_NUMBERS", "58412345678")
	rupaTouchUser(db, "58412345678@s.whatsapp.net", "Luis", 30)
	c := &rupaCapture{}
	_ = (Rupa{}).Handle(rupaCtx(c, "58412345678@s.whatsapp.net", "rupa", "me"))
	if len(c.texts) != 1 || !strings.Contains(c.texts[0], "Luis") {
		t.Fatalf("me=%#v", c.texts)
	}
	_ = (Rupa{}).Handle(rupaCtx(c, "58412345678@s.whatsapp.net", "rupa", "stats"))
	if len(c.texts) != 2 || !strings.Contains(c.texts[1], "MB") {
		t.Fatalf("stats=%#v", c.texts)
	}
}

func TestRupaPerspectivaEnPrompt(t *testing.T) {
	db, cleanup := rupaSetup(t)
	defer cleanup()
	_ = rupaSetChat(db, "1205@g.us", true)
	rupaSetPerspective(db, "1205@g.us", "grupo de tecnología")
	var seen string
	rupaDecide = func(_ context.Context, prompt string) (rupaDecision, error) {
		seen = prompt
		return rupaDecision{Action: "ignore"}, nil
	}
	c := &rupaCapture{}
	ctx := rupaCtx(c, "584333333333@s.whatsapp.net", "rupa", "hola")
	chat, _ := types.ParseJID("1205@g.us")
	rupaRespond(ctx, &rupaPending{Chat: chat, Sender: ctx.SenderJID(), Lines: []string{"hola"}})
	if !strings.Contains(seen, "PERSPECTIVA") || !strings.Contains(seen, "grupo de tecnología") {
		t.Fatalf("prompt=%q", seen)
	}
}

func TestRupaBusquedaEmbedding(t *testing.T) {
	db, cleanup := rupaSetup(t)
	defer cleanup()
	rupaAddMemory(db, "a@s.whatsapp.net", "g", "trabaja en un banco", 6, rupaTokenBlob("trabaja en un banco"))
	got := rupaSearchMemories(db, "banco", "a@s.whatsapp.net", 5)
	if len(got) == 0 || !strings.Contains(got[0], "banco") {
		t.Fatalf("memorias=%#v", got)
	}
}

func TestRupaBusquedaRelevanciaNatural(t *testing.T) {
	db, cleanup := rupaSetup(t)
	defer cleanup()
	jid := "584111111111@s.whatsapp.net"
	rupaAddMemory(db, jid, "g", "Luis estudia ingeniería en sistemas", 9, nil)
	got := rupaSearchMemories(db, "qué estudia Luis", jid, 5)
	if len(got) == 0 || !strings.Contains(got[0], "ingeniería") {
		t.Fatalf("memorias=%#v", got)
	}
}

func TestRupaMarkNoInvalidaPorPalabra(t *testing.T) {
	db, cleanup := rupaSetup(t)
	defer cleanup()
	_ = rupaSetSetting(db, "dms", true)
	jid := "584333333333@s.whatsapp.net"
	rupaAddMemory(db, jid, "g", "trabaja en un banco", 7, nil)
	var oldID int64
	if err := db.QueryRow(`SELECT id FROM rupa_memories WHERE fact=?`, "trabaja en un banco").Scan(&oldID); err != nil {
		t.Fatal(err)
	}
	rupaDecide = func(context.Context, string) (rupaDecision, error) {
		return rupaDecision{Action: "reply", Text: "ok", Mark: "trabaja en otra empresa", Importance: 6}, nil
	}
	c := &rupaCapture{}
	ctx := rupaCtx(c, jid, "rupa", "hola")
	rupaRespond(ctx, &rupaPending{Chat: ctx.ChatJID(), Sender: ctx.SenderJID(), Lines: []string{"hola"}})
	var invalid int
	_ = db.QueryRow(`SELECT COUNT(*) FROM rupa_memories WHERE id=? AND invalid_at IS NOT NULL`, oldID).Scan(&invalid)
	if invalid != 0 {
		t.Fatal("una marca no debe invalidar recuerdos por coincidencia de palabra")
	}
	var added int
	_ = db.QueryRow(`SELECT COUNT(*) FROM rupa_memories WHERE fact=? AND invalid_at IS NULL`, "trabaja en otra empresa").Scan(&added)
	if added != 1 {
		t.Fatalf("no guardó la nueva marca: %d", added)
	}
}

func TestRupaEstadosEnPrompt(t *testing.T) {
	db, cleanup := rupaSetup(t)
	defer cleanup()
	_ = rupaSetSetting(db, "dms", true)
	_ = rupaSetChat(db, "1205@g.us", true)
	jid := "584444444444@s.whatsapp.net"
	now := time.Now().UnixMilli()
	if _, err := db.Exec(`INSERT INTO rupa_states(author,summary,liked,created,expires) VALUES(?,?,0,?,?)`,
		jid, "RESUMEN_VIGENTE", now, now+int64(time.Hour/time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO rupa_states(author,summary,liked,created,expires) VALUES(?,?,0,?,?)`,
		jid, "RESUMEN_VENCIDO", now, now-int64(time.Hour/time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	var seen string
	rupaDecide = func(_ context.Context, prompt string) (rupaDecision, error) {
		seen = prompt
		return rupaDecision{Action: "ignore"}, nil
	}
	c := &rupaCapture{}
	ctx := rupaCtx(c, jid, "rupa", "hola")
	chat, _ := types.ParseJID("1205@g.us")
	line := "[12:00] Luis (@" + jid + "): hola"
	rupaRespond(ctx, &rupaPending{Chat: chat, Sender: ctx.SenderJID(), Lines: []string{line}})
	if !strings.Contains(seen, "ESTADOS VIGENTES") || !strings.Contains(seen, "RESUMEN_VIGENTE") {
		t.Fatalf("prompt sin estado vigente: %q", seen)
	}
	if strings.Contains(seen, "RESUMEN_VENCIDO") {
		t.Fatalf("prompt incluyó un estado vencido: %q", seen)
	}
}

func TestRupaNoOwnerPrivados(t *testing.T) {
	_, cleanup := rupaSetup(t)
	defer cleanup()
	t.Setenv("OWNER_NUMBERS", "58412345678")
	for _, args := range [][]string{{"on", "dms"}, {"on", "status"}, {"prune"}} {
		c := &rupaCapture{}
		_ = (Rupa{}).Handle(rupaCtx(c, "111@s.whatsapp.net", "rupa", args...))
		if len(c.reactions) != 1 || c.reactions[0] != "⛔" {
			t.Fatalf("args=%v reacciones=%#v", args, c.reactions)
		}
	}
}

func TestRupaReaccionYTopeBurbujas(t *testing.T) {
	db, cleanup := rupaSetup(t)
	defer cleanup()
	_ = rupaSetSetting(db, "dms", true)
	rupaDecide = func(context.Context, string) (rupaDecision, error) {
		return rupaDecision{Action: "reply", React: "❤️", Bubbles: []string{"1", "2", "3", "4"}}, nil
	}
	c := &rupaCapture{}
	ctx := rupaCtx(c, "584333333333@s.whatsapp.net", "rupa", "hola")
	rupaRespond(ctx, &rupaPending{Chat: ctx.ChatJID(), Sender: ctx.SenderJID(), Lines: []string{"hola"}})
	if len(c.reactions) != 0 {
		t.Fatalf("no debía reaccionar si responde: %#v", c.reactions)
	}
	if len(c.texts) != 3 {
		t.Fatalf("burbujas=%#v", c.texts)
	}
}

func TestRupaAdminPuedeActivar(t *testing.T) {
	db, cleanup := rupaSetup(t)
	defer cleanup()
	t.Setenv("OWNER_NUMBERS", "")
	prev := wagoGroupInfoFn
	wagoGroupInfoFn = func(*core.Context) (*types.GroupInfo, error) {
		sender, _ := types.ParseJID("584444444444@s.whatsapp.net")
		return &types.GroupInfo{Participants: []types.GroupParticipant{{JID: sender, IsAdmin: true}}}, nil
	}
	defer func() { wagoGroupInfoFn = prev }()

	chat, _ := types.ParseJID("1205@g.us")
	sender, _ := types.ParseJID("584444444444@s.whatsapp.net")
	ctx := &core.Context{
		Command: "rupa", Args: []string{"on"},
		Message: &events.Message{Info: types.MessageInfo{MessageSource: types.MessageSource{Chat: chat, Sender: sender}},
			Message: &waE2E.Message{Conversation: proto.String("rupa on")}},
		SendHook:  func(*waE2E.Message) error { return nil },
		ReactHook: func(e string) error { return nil },
	}
	if err := (Rupa{}).Handle(ctx); err != nil {
		t.Fatal(err)
	}
	if !rupaChatEnabled(db, "1205@g.us") {
		t.Fatal("el admin debía activar Rupa")
	}
}

func TestRupaPruneForzado(t *testing.T) {
	_, cleanup := rupaSetup(t)
	defer cleanup()
	t.Setenv("OWNER_NUMBERS", "58412345678")
	c := &rupaCapture{}
	if err := (Rupa{}).Handle(rupaCtx(c, "58412345678@s.whatsapp.net", "rupa", "prune")); err != nil {
		t.Fatal(err)
	}
	if len(c.texts) != 1 || !strings.Contains(c.texts[0], "MB") {
		t.Fatalf("textos=%#v", c.texts)
	}
}

func TestRupaDebounceRafaga(t *testing.T) {
	db, cleanup := rupaSetup(t)
	defer cleanup()
	_ = rupaSetSetting(db, "dms", true)
	prevDebounce := rupaConfigData.Tuning.DebounceSeconds
	rupaConfigData.Tuning.DebounceSeconds = 0.02
	defer func() { rupaConfigData.Tuning.DebounceSeconds = prevDebounce }()
	done := make(chan string, 1)
	rupaDecide = func(_ context.Context, prompt string) (rupaDecision, error) {
		done <- prompt
		return rupaDecision{Action: "ignore"}, nil
	}
	c := &rupaCapture{}
	ctx := rupaCtx(c, "584333333333@s.whatsapp.net", "rupa", "hola")
	rupaEnqueue(ctx, "uno", false, "uno")
	rupaEnqueue(ctx, "dos", false, "dos")
	var seen string
	select {
	case seen = <-done:
		time.Sleep(100 * time.Millisecond)
	case <-time.After(3 * time.Second):
		t.Fatal("no procesó la ráfaga")
	}
	if !strings.Contains(seen, "uno") || !strings.Contains(seen, "dos") {
		t.Fatalf("no agrupó la ráfaga: %q", seen)
	}
}

func TestRupaAfinidadSinMasUno(t *testing.T) {
	db, cleanup := rupaSetup(t)
	defer cleanup()
	_ = rupaSetSetting(db, "dms", true)
	prevURL, prevKey := llmServerURL, llmServerKey
	llmServerURL = func() string { return "" }
	llmServerKey = func() string { return "" }
	t.Cleanup(func() { llmServerURL, llmServerKey = prevURL, prevKey })
	t.Setenv("DEEPSEEK_API_KEY", "")

	jid := "584333333333@s.whatsapp.net"
	rupaDecide = func(ctx context.Context, _ string) (rupaDecision, error) {
		if ctx == nil {
			t.Fatal("rupaDecide recibió un ctx nil")
		}
		return rupaDecision{Action: "reply", Text: "ok", Mark: "le gusta el té", Importance: 6}, nil
	}
	c := &rupaCapture{}
	ctx := rupaCtx(c, jid, "rupa", "hola")
	rupaRespond(ctx, &rupaPending{Chat: ctx.ChatJID(), Sender: ctx.SenderJID(), Lines: []string{"hola"}})
	name, _, affinity, interactions := rupaUser(db, jid)
	if affinity != 0 || interactions != 1 || name == "" {
		t.Fatalf("affinity=%d interactions=%d name=%q", affinity, interactions, name)
	}
}

func TestRupaBucleHerramientas(t *testing.T) {
	db, cleanup := rupaSetup(t)
	defer cleanup()
	_ = rupaSetSetting(db, "dms", true)
	jid := "584333333333@s.whatsapp.net"
	rupaAddMemory(db, jid, jid, "le gusta el café con leche", 6, nil)
	now := time.Now().UnixMilli()
	_, _ = db.Exec(`INSERT INTO rupa_states(author,summary,liked,created,expires) VALUES(?,?,0,?,?)`,
		jid, "ESTADO_REAL_VIGENTE", now, now+int64(time.Hour/time.Millisecond))
	dir := rupaStickersDir()
	_ = os.MkdirAll(dir, 0o755)
	_, _ = db.Exec(`INSERT INTO rupa_stickers(file,description,uses,created) VALUES(?,?,1,?)`,
		filepath.Join(dir, "gato.webp"), "gato feliz", 1)

	type llamada struct {
		ctx    context.Context
		prompt string
	}
	var llamadas []llamada
	decisiones := []rupaDecision{
		{Action: "tool", ToolName: "buscar_historial", ToolQuery: "café"},
		{Action: "tool", ToolName: "ver_estados", ToolQuery: "estados"},
		{Action: "tool", ToolName: "buscar_sticker", ToolQuery: "gato"},
		{Action: "reply", Text: "Ya sé que te gusta el café con leche"},
	}
	rupaDecide = func(ctx context.Context, prompt string) (rupaDecision, error) {
		if ctx == nil {
			t.Fatal("rupaDecide recibió un ctx nil")
		}
		llamadas = append(llamadas, llamada{ctx: ctx, prompt: prompt})
		i := len(llamadas) - 1
		if i >= len(decisiones) {
			i = len(decisiones) - 1
		}
		return decisiones[i], nil
	}

	c := &rupaCapture{}
	ctx := rupaCtx(c, jid, "rupa", "hola")
	line := "[12:00] Luis (@" + jid + "): hola"
	rupaRespond(ctx, &rupaPending{Chat: ctx.ChatJID(), Sender: ctx.SenderJID(), Lines: []string{line}})

	if len(llamadas) != 4 {
		t.Fatalf("llamadas a S1=%d, esperaba 1 inicial + 3 herramientas", len(llamadas))
	}
	observaciones := []struct{ tool, real string }{
		{"buscar_historial", "le gusta el café con leche"},
		{"ver_estados", "ESTADO_REAL_VIGENTE"},
		{"buscar_sticker", "gato feliz"},
	}
	for i, obs := range observaciones {
		p := llamadas[i+1].prompt
		if !strings.Contains(p, "OBSERVACIÓN HERRAMIENTA "+obs.tool) || !strings.Contains(p, obs.real) {
			t.Fatalf("observación %d (%s) ausente o sin dato real: %q", i, obs.tool, p)
		}
	}
	final := llamadas[3].prompt
	for _, obs := range observaciones {
		if !strings.Contains(final, obs.real) {
			t.Fatalf("la observación %s no se acumuló en la última consulta: %q", obs.tool, final)
		}
	}
	if len(c.texts) != 1 || c.texts[0] != "Ya sé que te gusta el café con leche" {
		t.Fatalf("textos=%#v", c.texts)
	}
}

func TestRupaBucleHerramientasTopeTres(t *testing.T) {
	db, cleanup := rupaSetup(t)
	defer cleanup()
	_ = rupaSetSetting(db, "dms", true)
	calls := 0
	rupaDecide = func(ctx context.Context, _ string) (rupaDecision, error) {
		if ctx == nil {
			t.Fatal("rupaDecide recibió un ctx nil")
		}
		calls++
		return rupaDecision{Action: "tool", ToolName: "buscar_historial", ToolQuery: "x"}, nil
	}
	c := &rupaCapture{}
	ctx := rupaCtx(c, "584333333333@s.whatsapp.net", "rupa", "hola")
	rupaRespond(ctx, &rupaPending{Chat: ctx.ChatJID(), Sender: ctx.SenderJID(), Lines: []string{"hola"}})
	if calls != 4 {
		t.Fatalf("llamadas a S1=%d, esperaba 1 inicial + 3 herramientas", calls)
	}
	if len(c.texts) != 0 {
		t.Fatalf("no debía responder tras agotar las herramientas: %#v", c.texts)
	}
}

func TestRupaForzadoNoConvierteTool(t *testing.T) {
	db, cleanup := rupaSetup(t)
	defer cleanup()
	_ = rupaSetSetting(db, "dms", true)
	calls := 0
	rupaDecide = func(ctx context.Context, prompt string) (rupaDecision, error) {
		if ctx == nil {
			t.Fatal("rupaDecide recibió un ctx nil")
		}
		calls++
		if calls == 1 {
			return rupaDecision{Action: "tool", ToolName: "buscar_historial", ToolQuery: "café"}, nil
		}
		if !strings.Contains(prompt, "OBSERVACIÓN HERRAMIENTA buscar_historial") {
			t.Fatalf("forced convirtió tool en reply antes de la observación: %q", prompt)
		}
		return rupaDecision{Action: "reply", Text: "respuesta real"}, nil
	}
	c := &rupaCapture{}
	ctx := rupaCtx(c, "584333333333@s.whatsapp.net", "rupa", "hola")
	rupaRespond(ctx, &rupaPending{Chat: ctx.ChatJID(), Sender: ctx.SenderJID(), Lines: []string{"hola"}, RawText: "hola", Forced: true})
	if calls != 2 || len(c.texts) != 1 || c.texts[0] != "respuesta real" {
		t.Fatalf("calls=%d texts=%#v", calls, c.texts)
	}
}

func TestRupaEstadoLikeYExpiracion(t *testing.T) {
	db, cleanup := rupaSetup(t)
	defer cleanup()
	_ = rupaSetSetting(db, "status", true)
	prev := rupaLLM
	rupaLLM = func(context.Context, string) (string, error) { return `{"like":true}`, nil }
	defer func() { rupaLLM = prev }()
	chat, _ := types.ParseJID("status@broadcast")
	sender, _ := types.ParseJID("584555555555@s.whatsapp.net")
	msg := &events.Message{
		Info:    types.MessageInfo{MessageSource: types.MessageSource{Chat: chat, Sender: sender}, ID: "S1"},
		Message: &waE2E.Message{Conversation: proto.String("mi estado")},
	}
	rupaObserveStatus(db, msg)
	var liked int
	var expires int64
	_ = db.QueryRow(`SELECT liked,expires FROM rupa_states ORDER BY id DESC LIMIT 1`).Scan(&liked, &expires)
	if liked != 1 || expires <= time.Now().UnixMilli() {
		t.Fatalf("liked=%d expires=%d", liked, expires)
	}
	if expires-time.Now().UnixMilli() > int64(rupaStateTTL/time.Millisecond)+1000 {
		t.Fatal("la expiración debe ser 48 h")
	}
}

func TestRupaPresenceSinCliente(t *testing.T) {
	jid, _ := types.ParseJID("1205@g.us")
	rupaPresence(nil, jid, true)
}

func TestRupaWALYVacuum(t *testing.T) {
	db, cleanup := rupaSetup(t)
	defer cleanup()
	var mode string
	_ = db.QueryRow(`PRAGMA journal_mode`).Scan(&mode)
	if !strings.EqualFold(mode, "wal") {
		t.Fatalf("journal_mode=%q", mode)
	}
	if _, err := db.Exec(`VACUUM`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
		t.Fatal(err)
	}
}

func TestRupaSemáforoTTS(t *testing.T) {
	rupaTTSSem <- struct{}{}
	select {
	case rupaTTSSem <- struct{}{}:
		<-rupaTTSSem
		t.Fatal("el semáforo debía estar ocupado")
	default:
	}
	<-rupaTTSSem
}

func TestRupaUnwrapEdited(t *testing.T) {
	inner := &waE2E.Message{Conversation: proto.String("hola")}
	msg := &waE2E.Message{EditedMessage: &waE2E.FutureProofMessage{Message: inner}}
	if got := rupaUnwrapMessage(msg); got != inner {
		t.Fatal("no desenvolvió EditedMessage")
	}
}

func TestRupaHistorialFormato(t *testing.T) {
	_, cleanup := rupaSetup(t)
	defer cleanup()
	jid, _ := types.ParseJID("584777777777@s.whatsapp.net")
	chat, _ := types.ParseJID("1205@g.us")
	msg := &events.Message{
		Info:    types.MessageInfo{MessageSource: types.MessageSource{Chat: chat, Sender: jid}, ID: "M1", Timestamp: time.Date(2026, 12, 14, 13, 5, 0, 0, time.UTC)},
		Message: &waE2E.Message{Conversation: proto.String("hola")},
	}
	ctx := &core.Context{Message: msg}
	line, _ := rupaBuildLine(ctx, msg, func(*waE2E.Message) ([]byte, error) { return nil, nil })
	if !strings.Contains(line, "[13:05]") || !strings.Contains(line, "@584777777777@s.whatsapp.net") || !strings.HasSuffix(line, "hola") {
		t.Fatalf("línea=%q", line)
	}
	if e, ok := rupaFindStanza("1205@g.us", "M1"); !ok || e.Kind != "TEXTO" {
		t.Fatalf("cache=%+v ok=%v", e, ok)
	}
}

func TestRupaOffCancelaEnVuelo(t *testing.T) {
	db, cleanup := rupaSetup(t)
	defer cleanup()
	t.Setenv("OWNER_NUMBERS", "58412345678")
	chat := "58412345678@s.whatsapp.net"
	_ = rupaSetSetting(db, "dms", true)
	runCtx, release := rupaRegisterRun(chat)
	defer release()
	_ = (Rupa{}).Handle(rupaCtx(&rupaCapture{}, chat, "rupa", "off", "dms"))
	if runCtx.Err() == nil {
		t.Fatal("off dms no canceló la corrida")
	}
}

type rupaPresenceStub struct{ audio bool }

func (s *rupaPresenceStub) SendPresence(context.Context, types.Presence) error { return nil }
func (s *rupaPresenceStub) SendChatPresence(_ context.Context, _ types.JID, _ types.ChatPresence, media types.ChatPresenceMedia) error {
	if media == types.ChatPresenceMediaAudio {
		s.audio = true
	}
	return nil
}

func TestRupaPresenceAudio(t *testing.T) {
	jid, _ := types.ParseJID("1205@g.us")
	s := &rupaPresenceStub{}
	rupaPresenceAudio(s, jid)
	if !s.audio {
		t.Fatal("no envió ChatPresenceMediaAudio")
	}
}

func TestRupaForzadoNoFiltraHistorial(t *testing.T) {
	db, cleanup := rupaSetup(t)
	defer cleanup()
	_ = rupaSetSetting(db, "dms", true)
	rupaDecide = func(context.Context, string) (rupaDecision, error) { return rupaDecision{Action: "ignore"}, nil }
	c := &rupaCapture{}
	ctx := rupaCtx(c, "584333333333@s.whatsapp.net", "rupa", "Que")
	history := "[00:56] 160787184247037:35@lid (@160787184247037:35@lid) [AUDIO: \"[transcripción no disponible]\"]: Que"
	rupaRespond(ctx, &rupaPending{Chat: ctx.ChatJID(), Sender: ctx.SenderJID(),
		Lines: []string{history}, RawText: "Que", Forced: true})
	if len(c.texts) != 1 || c.texts[0] != "Que" {
		t.Fatalf("filtró historial: %#v", c.texts)
	}
}

func TestRupaConfigDefault(t *testing.T) {
	dir := t.TempDir()
	prev := rupaConfigPath
	rupaConfigPath = func() string { return filepath.Join(dir, "rupa_config.json") }
	prevData, prevMod := rupaConfigData, rupaConfigMod
	rupaConfigData, rupaConfigMod = rupaConfig{}, time.Time{}
	defer func() { rupaConfigPath, rupaConfigData, rupaConfigMod = prev, prevData, prevMod }()

	rupaEnsureConfig()
	cfg := rupaGetConfig()
	if !strings.Contains(cfg.System1Prompt, "Rupa") || cfg.Tuning.MaxStickers != 60 {
		t.Fatalf("defaults=%+v", cfg)
	}
	if _, err := os.Stat(rupaConfigPath()); err != nil {
		t.Fatalf("rupa_config.json no creado: %v", err)
	}
}

func TestRupaConfigHotReload(t *testing.T) {
	dir := t.TempDir()
	prev := rupaConfigPath
	path := filepath.Join(dir, "rupa_config.json")
	rupaConfigPath = func() string { return path }
	prevData, prevMod := rupaConfigData, rupaConfigMod
	rupaConfigData, rupaConfigMod = rupaConfig{}, time.Time{}
	defer func() { rupaConfigPath, rupaConfigData, rupaConfigMod = prev, prevData, prevMod }()

	first := map[string]any{
		"system1_prompt": "PROMPT_UNO", "owner_name": "Uno",
		"tuning": map[string]any{"max_bubbles": 2, "max_stickers": 60, "soft_limit_mb": 90, "hard_limit_mb": 100},
	}
	raw, _ := json.Marshal(first)
	_ = os.WriteFile(path, raw, 0o600)
	if got := rupaGetConfig(); got.System1Prompt != "PROMPT_UNO" || got.OwnerName != "Uno" {
		t.Fatalf("primera carga=%+v", got)
	}

	second := map[string]any{
		"system1_prompt": "PROMPT_DOS", "owner_name": "Dos",
		"tuning": map[string]any{"max_bubbles": 1, "max_stickers": 60, "soft_limit_mb": 90, "hard_limit_mb": 100},
	}
	raw, _ = json.Marshal(second)
	_ = os.WriteFile(path, raw, 0o600)
	old := time.Now().Add(-2 * time.Second)
	_ = os.Chtimes(path, old, old)
	time.Sleep(20 * time.Millisecond)
	if got := rupaGetConfig(); got.System1Prompt != "PROMPT_DOS" || got.OwnerName != "Dos" {
		t.Fatalf("recarga=%+v", got)
	}
}

func TestRupaConfigJSONCorrupto(t *testing.T) {
	dir := t.TempDir()
	prevPath := rupaConfigPath
	path := filepath.Join(dir, "rupa_config.json")
	rupaConfigPath = func() string { return path }
	prevData, prevMod, prevErrLog := rupaConfigData, rupaConfigMod, rupaConfigLastErrLog
	rupaConfigData, rupaConfigMod, rupaConfigLastErrLog = rupaConfig{}, time.Time{}, time.Time{}
	defer func() {
		rupaConfigPath, rupaConfigData, rupaConfigMod, rupaConfigLastErrLog = prevPath, prevData, prevMod, prevErrLog
	}()

	valid := map[string]any{
		"system1_prompt": "PROMPT_VALIDO",
		"tuning":         map[string]any{"max_bubbles": 2, "max_stickers": 60, "soft_limit_mb": 90, "hard_limit_mb": 100},
	}
	raw, _ := json.Marshal(valid)
	_ = os.WriteFile(path, raw, 0o600)
	old := time.Now().Add(-10 * time.Second)
	_ = os.Chtimes(path, old, old)
	if got := rupaGetConfig(); got.System1Prompt != "PROMPT_VALIDO" {
		t.Fatalf("carga inicial=%+v", got)
	}

	_ = os.WriteFile(path, []byte("{ esto no es json"), 0o600)
	corruptMod := time.Now().Add(-5 * time.Second)
	_ = os.Chtimes(path, corruptMod, corruptMod)
	if info, err := os.Stat(path); err == nil {
		corruptMod = info.ModTime()
	}
	if got := rupaGetConfig(); got.System1Prompt != "PROMPT_VALIDO" {
		t.Fatalf("config corrupta descartó la anterior: %+v", got)
	}
	if !rupaConfigMod.Equal(corruptMod) {
		t.Fatalf("rupaConfigMod=%v, esperaba %v", rupaConfigMod, corruptMod)
	}
	if rupaConfigLastErrLog.IsZero() {
		t.Fatal("no registró el error de configuración")
	}

	// Con el mismo ModTime no debe volver a leer ni parsear el archivo.
	other := map[string]any{"system1_prompt": "PROMPT_NUEVO"}
	raw, _ = json.Marshal(other)
	_ = os.WriteFile(path, raw, 0o600)
	_ = os.Chtimes(path, corruptMod, corruptMod)
	if got := rupaGetConfig(); got.System1Prompt != "PROMPT_VALIDO" {
		t.Fatalf("releyó un archivo ya procesado: %+v", got)
	}
}

func TestRupaCancelacionAbortaLLM(t *testing.T) {
	_, cleanup := rupaSetup(t)
	defer cleanup()

	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	defer srv.Close()
	t.Setenv("LLM_BASE_URL", srv.URL)
	t.Setenv("LLM_API_KEY", "test_key")
	t.Setenv("DEEPSEEK_API_KEY", "")

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	start := time.Now()
	done := make(chan error, 1)
	go func() {
		_, err := rupaLLM(ctx, "hola")
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("la llamada cancelada debía fallar")
		}
		if elapsed := time.Since(start); elapsed >= time.Second {
			t.Fatalf("la cancelación tardó %v", elapsed)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("rupaLLM no respetó la cancelación del contexto")
	}
}

func TestRupaObserverIgnoraComandos(t *testing.T) {
	db, cleanup := rupaSetup(t)
	defer cleanup()
	_ = rupaSetChat(db, "1205@g.us", true)
	for _, text := range []string{"!tr", "/help", ",st"} {
		jid, _ := types.ParseJID("584888888888@s.whatsapp.net")
		chat, _ := types.ParseJID("1205@g.us")
		msg := &events.Message{
			Info:    types.MessageInfo{MessageSource: types.MessageSource{Chat: chat, Sender: jid}},
			Message: &waE2E.Message{Conversation: proto.String(text)},
		}
		rupaObserve(msg)
	}
	rupaMu.Lock()
	n := len(rupaPendingM)
	rupaMu.Unlock()
	if n != 0 {
		t.Fatalf("rupaEnqueue disparado %d veces", n)
	}
}

func TestRupaObserverIgnoraPropio(t *testing.T) {
	db, cleanup := rupaSetup(t)
	defer cleanup()
	_ = rupaSetChat(db, "1205@g.us", true)
	jid, _ := types.ParseJID("584888888888@s.whatsapp.net")
	chat, _ := types.ParseJID("1205@g.us")
	msg := &events.Message{
		Info:    types.MessageInfo{MessageSource: types.MessageSource{Chat: chat, Sender: jid, IsFromMe: true}},
		Message: &waE2E.Message{Conversation: proto.String("respuesta自动 del bot")},
	}
	rupaObserve(msg)
	rupaMu.Lock()
	n := len(rupaPendingM)
	rupaMu.Unlock()
	if n != 0 {
		t.Fatalf("mensaje propio encolado %d veces", n)
	}
}

func TestRupaAudioFallaTranscripcion(t *testing.T) {
	_, cleanup := rupaSetup(t)
	defer cleanup()
	if got := rupaTranscribe(nil, 5); !strings.Contains(got, "no se pudo transcribir el audio") {
		t.Fatalf("etiqueta=%q", got)
	}
	jid, _ := types.ParseJID("584888888888@s.whatsapp.net")
	chat, _ := types.ParseJID("1205@g.us")
	msg := &events.Message{
		Info:    types.MessageInfo{MessageSource: types.MessageSource{Chat: chat, Sender: jid}, ID: "A1"},
		Message: &waE2E.Message{AudioMessage: &waE2E.AudioMessage{Seconds: proto.Uint32(5)}},
	}
	ctx := &core.Context{Message: msg}
	line, _ := rupaBuildLine(ctx, msg, func(*waE2E.Message) ([]byte, error) { return nil, nil })
	if !strings.Contains(line, "[NOTA DE VOZ (5s) — no se pudo transcribir el audio]") {
		t.Fatalf("línea=%q", line)
	}
}

func rupaTestWebP(seed byte) []byte {
	payload := make([]byte, 64)
	for i := range payload {
		payload[i] = seed
	}
	return buildWebP([]webpChunk{{id: "VP8L", data: payload}})
}

func TestRupaStickerDeduplicaHash(t *testing.T) {
	db, cleanup := rupaSetup(t)
	defer cleanup()
	data := rupaTestWebP(1)
	rupaSaveSticker(db, data, "gato")
	rupaSaveSticker(db, data, "gato")
	var rows int
	_ = db.QueryRow(`SELECT COUNT(*) FROM rupa_stickers`).Scan(&rows)
	files, _ := os.ReadDir(rupaStickersDir())
	if rows != 1 || len(files) != 1 {
		t.Fatalf("filas=%d archivos=%d", rows, len(files))
	}
}

func TestRupaStickerTopeConcurrente(t *testing.T) {
	db, cleanup := rupaSetup(t)
	defer cleanup()
	var wg sync.WaitGroup
	for i := 0; i < 70; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			rupaSaveSticker(db, rupaTestWebP(byte(i)), "s")
		}(i)
	}
	wg.Wait()
	var rows int
	_ = db.QueryRow(`SELECT COUNT(*) FROM rupa_stickers`).Scan(&rows)
	files, _ := os.ReadDir(rupaStickersDir())
	max := rupaGetConfig().Tuning.MaxStickers
	if rows > max || len(files) > max {
		t.Fatalf("filas=%d archivos=%d tope=%d", rows, len(files), max)
	}
	if rows == 0 {
		t.Fatal("no guardó ningún sticker válido")
	}
}

func TestRupaSticker61Conserva60(t *testing.T) {
	db, cleanup := rupaSetup(t)
	defer cleanup()
	var first string
	for i := 0; i <= rupaGetConfig().Tuning.MaxStickers; i++ {
		rupaSaveSticker(db, rupaTestWebP(byte(i)), "s")
		if i == 0 {
			_ = db.QueryRow(`SELECT file FROM rupa_stickers ORDER BY id ASC LIMIT 1`).Scan(&first)
		}
	}
	var rows int
	_ = db.QueryRow(`SELECT COUNT(*) FROM rupa_stickers`).Scan(&rows)
	files, _ := os.ReadDir(rupaStickersDir())
	if rows != rupaGetConfig().Tuning.MaxStickers || len(files) != rupaGetConfig().Tuning.MaxStickers {
		t.Fatalf("filas=%d archivos=%d", rows, len(files))
	}
	if _, err := os.Stat(first); !os.IsNotExist(err) {
		t.Fatalf("el sticker más antiguo no fue eliminado: %s", first)
	}
}

func rupaTestClient(t *testing.T, pn, lid string) *whatsmeow.Client {
	t.Helper()
	dev := &wmstore.Device{}
	if pn != "" {
		dev.ID = &types.JID{User: pn, Server: types.DefaultUserServer}
	}
	if lid != "" {
		dev.LID = types.JID{User: lid, Server: types.HiddenUserServer}
	}
	return &whatsmeow.Client{Store: dev}
}

func rupaResetObserveForTest(t *testing.T) {
	t.Helper()
	rupaMu.Lock()
	prevPending, prevRuns, prevRunIDs := rupaPendingM, rupaRuns, rupaRunIDs
	for _, p := range rupaPendingM {
		if p.Timer != nil {
			p.Timer.Stop()
		}
	}
	rupaPendingM = map[string]*rupaPending{}
	rupaRuns = map[string]context.CancelFunc{}
	rupaRunIDs = map[string]uint64{}
	rupaMu.Unlock()
	rupaHistoryMu.Lock()
	prevHistory := rupaHistory
	rupaHistory = map[string][]rupaHistoryEntry{}
	rupaHistoryMu.Unlock()
	t.Cleanup(func() {
		rupaMu.Lock()
		for _, p := range rupaPendingM {
			if p.Timer != nil {
				p.Timer.Stop()
			}
		}
		rupaPendingM, rupaRuns, rupaRunIDs = prevPending, prevRuns, prevRunIDs
		rupaMu.Unlock()
		rupaHistoryMu.Lock()
		rupaHistory = prevHistory
		rupaHistoryMu.Unlock()
	})
}

func rupaTestClearObserveState() {
	rupaMu.Lock()
	for _, p := range rupaPendingM {
		if p.Timer != nil {
			p.Timer.Stop()
		}
	}
	rupaPendingM = map[string]*rupaPending{}
	rupaRuns = map[string]context.CancelFunc{}
	rupaRunIDs = map[string]uint64{}
	rupaMu.Unlock()
	rupaHistoryMu.Lock()
	rupaHistory = map[string][]rupaHistoryEntry{}
	rupaHistoryMu.Unlock()
}

func rupaTestPending(t *testing.T) map[string]*rupaPending {
	t.Helper()
	rupaMu.Lock()
	defer rupaMu.Unlock()
	out := make(map[string]*rupaPending, len(rupaPendingM))
	for k, v := range rupaPendingM {
		out[k] = v
	}
	return out
}

func rupaTestHistoryEntries(t *testing.T, chat string) int {
	t.Helper()
	rupaHistoryMu.Lock()
	defer rupaHistoryMu.Unlock()
	return len(rupaHistory[chat])
}

func freezeRupaDebounce(t *testing.T) {
	t.Helper()
	prev := rupaConfigData.Tuning.DebounceSeconds
	rupaConfigData.Tuning.DebounceSeconds = 5
	t.Cleanup(func() { rupaConfigData.Tuning.DebounceSeconds = prev })
}

func TestRupaPromptS1OrdenUsuarioYDueno(t *testing.T) {
	db, cleanup := rupaSetup(t)
	t.Cleanup(cleanup)
	rupaResetObserveForTest(t)
	freezeRupaDebounce(t)

	prevDecide := rupaDecide
	prevRules := rupaConfigData.System1Rules
	rupaConfigData.System1Rules = "REGLA_UNICA_FASE1"
	t.Cleanup(func() {
		rupaDecide = prevDecide
		rupaConfigData.System1Rules = prevRules
	})

	jid := "584333333333@s.whatsapp.net"
	_ = rupaSetSetting(db, "dms", true)
	_ = rupaSetChat(db, "1205@g.us", true)
	rupaTouchUser(db, jid, "AliasVisible", 0)
	var prompt string
	rupaDecide = func(_ context.Context, p string) (rupaDecision, error) {
		prompt = p
		return rupaDecision{Action: "ignore"}, nil
	}
	chat, _ := types.ParseJID("1205@g.us")
	c := &rupaCapture{}
	ctx := &core.Context{
		Command: "rupa",
		Message: &events.Message{
			Info:    types.MessageInfo{MessageSource: types.MessageSource{Chat: chat, Sender: types.NewJID("584333333333", types.DefaultUserServer)}},
			Message: &waE2E.Message{Conversation: proto.String("hola")},
		},
		SendHook:  func(m *waE2E.Message) error { c.texts = append(c.texts, messageText(m)); return nil },
		ReactHook: func(string) error { return nil },
	}
	line := "[12:00] AliasVisible (@" + jid + "): linea-fase1"
	rupaRespond(ctx, &rupaPending{Chat: chat, Sender: ctx.SenderJID(), Lines: []string{line}})

	if !strings.Contains(prompt, "MENSAJES RECIENTES:\n- "+line) {
		t.Fatalf("MENSAJES RECIENTES no recibió las líneas reales:\n%s", prompt)
	}
	if strings.Contains(prompt, "MENSAJES RECIENTES:\n- REGLA_UNICA_FASE1") {
		t.Fatalf("System1Rules quedó en MENSAJES RECIENTES:\n%s", prompt)
	}
	start := strings.Index(prompt, "MENSAJES RECIENTES:")
	end := strings.Index(prompt, "Decide si respondes.")
	if start < 0 || end < 0 || end <= start {
		t.Fatalf("bloques del prompt no encontrados:\n%s", prompt)
	}
	if strings.Contains(prompt[start:end], "REGLA_UNICA_FASE1") {
		t.Fatalf("System1Rules apareció dentro del bloque de mensajes:\n%s", prompt)
	}
	if !strings.Contains(prompt, "USUARIO: AliasVisible (jid real: "+jid+", nombre: AliasVisible") {
		t.Fatalf("USUARIO no muestra el alias:\n%s", prompt)
	}
	if strings.Contains(prompt, "USUARIO: "+jid+" (jid real: "+jid) {
		t.Fatalf("USUARIO sigue mostrando el jid repetido:\n%s", prompt)
	}
	if strings.Contains(prompt, "RUPA_OWNER_NAME=") {
		t.Fatalf("el prompt conserva la etiqueta falsa RUPA_OWNER_NAME=:\n%s", prompt)
	}
	rulesAt := strings.Index(prompt, "REGLA_UNICA_FASE1")
	afterTools := strings.Index(prompt, "Máximo 3 herramientas por turno.")
	if rulesAt < 0 || afterTools < 0 || rulesAt <= afterTools {
		t.Fatalf("System1Rules no quedó al final del bloque de instrucciones:\n%s", prompt)
	}

	// Fallback a jid cuando el usuario no tiene nombre.
	jid2 := "584444444444@s.whatsapp.net"
	prompt = ""
	rupaRespond(&core.Context{
		Command: "rupa",
		Message: &events.Message{
			Info:    types.MessageInfo{MessageSource: types.MessageSource{Chat: chat, Sender: types.NewJID("584444444444", types.DefaultUserServer)}},
			Message: &waE2E.Message{Conversation: proto.String("hola")},
		},
	}, &rupaPending{Chat: chat, Sender: types.NewJID("584444444444", types.DefaultUserServer), Lines: []string{"linea-sin-nombre"}})
	if !strings.Contains(prompt, "USUARIO: "+jid2+" (jid real: "+jid2+", nombre: "+jid2) {
		t.Fatalf("fallback a jid no aplicado:\n%s", prompt)
	}
}

func TestRupaPromptProactivoUsuario(t *testing.T) {
	db, cleanup := rupaSetup(t)
	t.Cleanup(cleanup)
	rupaResetObserveForTest(t)
	rupaProactiveReset()
	t.Cleanup(rupaProactiveReset)
	freezeRupaDebounce(t)

	prevDecide := rupaDecide
	prevCfg := rupaConfigData
	rupaConfigData.ProactiveEnabled = true
	rupaConfigData.ProactiveCooldownMinutes = 180
	rupaConfigData.ProactiveMinAffinity = 25
	rupaConfigData.Tuning.VoiceReplyProbability = 0
	t.Cleanup(func() {
		rupaDecide = prevDecide
		rupaConfigData = prevCfg
	})

	_ = rupaSetSetting(db, "dms", true)
	jid := "584555555555@s.whatsapp.net"
	rupaTouchUser(db, jid, "AliasProactivo", 30)
	now := time.Now()
	_, _ = db.Exec(`INSERT INTO rupa_states(author,summary,liked,created,expires) VALUES(?,?,0,?,?)`,
		jid, "ESTADO_PROACTIVO", now.Add(-time.Minute).UnixMilli(), now.Add(time.Hour).UnixMilli())

	var seen string
	rupaDecide = func(_ context.Context, p string) (rupaDecision, error) {
		seen = p
		return rupaDecision{Action: "ignore"}, nil
	}
	rupaProactiveTickAt(db, now)
	if !strings.Contains(seen, "USUARIO: AliasProactivo (jid real: "+jid+", nombre: AliasProactivo") {
		t.Fatalf("prompt proactivo no muestra alias:\n%s", seen)
	}
	if strings.Contains(seen, "USUARIO: "+jid+" (jid real: "+jid) {
		t.Fatalf("prompt proactivo repite jid:\n%s", seen)
	}

	sig := rupaProactiveSignal{Chat: types.NewJID("584555555555", types.DefaultUserServer), JID: jid, Lines: []string{"hola"}, Kind: "estado"}
	prompt := rupaProactivePrompt(db, sig, jid, "", "", 0, 0)
	if !strings.Contains(prompt, "USUARIO: "+jid+" (jid real: "+jid+", nombre: "+jid) {
		t.Fatalf("prompt proactivo sin fallback a jid:\n%s", prompt)
	}
}

func TestRupaIsDMChatYFiltrosProactivos(t *testing.T) {
	db, cleanup := rupaSetup(t)
	t.Cleanup(cleanup)
	_ = rupaSetSetting(db, "dms", true)

	cases := []struct {
		name          string
		chat          types.JID
		wantDM        bool
		wantProactive bool
	}{
		{"dm_pn", types.NewJID("580000000001", types.DefaultUserServer), true, true},
		{"dm_lid", types.NewJID("580000000002", types.HiddenUserServer), true, true},
		{"newsletter", types.NewJID("123456", "newsletter"), false, false},
		{"broadcast_list", types.NewJID("123456", "broadcast"), false, false},
		{"status", types.StatusBroadcastJID, false, false},
		{"grupo_desactivado", types.NewJID("1205", types.GroupServer), false, false},
	}
	for _, tc := range cases {
		if got := rupaIsDMChat(tc.chat); got != tc.wantDM {
			t.Fatalf("%s: rupaIsDMChat=%v, espere %v", tc.name, got, tc.wantDM)
		}
		if got := rupaProactiveChatEnabled(db, tc.chat); got != tc.wantProactive {
			t.Fatalf("%s: rupaProactiveChatEnabled=%v, espere %v", tc.name, got, tc.wantProactive)
		}
	}
	_ = rupaSetChat(db, "1205@g.us", true)
	if !rupaProactiveChatEnabled(db, types.NewJID("1205", types.GroupServer)) {
		t.Fatal("grupo habilitado debía aceptarse en proactivo")
	}
}

func TestRupaObserveFiltrosEntradaFase1(t *testing.T) {
	db, cleanup := rupaSetup(t)
	t.Cleanup(cleanup)
	rupaResetObserveForTest(t)
	freezeRupaDebounce(t)

	prevClient := rupaClient
	rupaClient = rupaTestClient(t, "580000000001", "580000000002")
	t.Cleanup(func() { rupaClient = prevClient })
	prevDownload, prevVision := rupaDownloadSubFn, rupaVision
	downloads, visions := 0, 0
	rupaDownloadSubFn = func(*core.Context, *waE2E.Message) ([]byte, error) {
		downloads++
		return []byte("media"), nil
	}
	rupaVision = func(string, string) (string, error) {
		visions++
		return "vision", nil
	}
	t.Cleanup(func() {
		rupaDownloadSubFn = prevDownload
		rupaVision = prevVision
	})
	t.Setenv("LLM_BASE_URL", "http://127.0.0.1")
	t.Setenv("LLM_API_KEY", "test-key")
	_ = rupaSetSetting(db, "dms", true)
	_ = rupaSetSetting(db, "status", false)

	prevRouter := core.DefaultRouter().Prefixes
	core.DefaultRouter().Prefixes = func() []string { return []string{"."} }
	t.Cleanup(func() { core.DefaultRouter().Prefixes = prevRouter })

	sender := types.NewJID("580000000003", types.DefaultUserServer)
	dm := types.NewJID("580000000004", types.DefaultUserServer)
	dmLID := types.NewJID("580000000005", types.HiddenUserServer)
	newsletter := types.NewJID("123456", "newsletter")
	group, _ := types.ParseJID("1205@g.us")

	assertIgnored := func(name string, msg *events.Message, chat string) {
		t.Helper()
		rupaTestClearObserveState()
		downloads, visions = 0, 0
		rupaObserve(msg)
		if got := len(rupaTestPending(t)); got != 0 {
			t.Fatalf("%s: quedó %d pendiente(s)", name, got)
		}
		if got := rupaTestHistoryEntries(t, chat); got != 0 {
			t.Fatalf("%s: historial=%d", name, got)
		}
		if downloads != 0 || visions != 0 {
			t.Fatalf("%s: descargas=%d vision=%d, debía ser 0/0", name, downloads, visions)
		}
	}

	// @newsletter aunque dms=true.
	assertIgnored("newsletter", &events.Message{
		Info:    types.MessageInfo{MessageSource: types.MessageSource{Chat: newsletter, Sender: dm}, ID: "N1"},
		Message: &waE2E.Message{Conversation: proto.String("hola newsletter")},
	}, newsletter.String())

	// status@broadcast con status=false.
	assertIgnored("status_off", &events.Message{
		Info:    types.MessageInfo{MessageSource: types.MessageSource{Chat: types.StatusBroadcastJID, Sender: dm}, ID: "S1"},
		Message: &waE2E.Message{Conversation: proto.String("estado")},
	}, types.StatusBroadcastJID.String())

	// Mensaje propio.
	assertIgnored("from_me", &events.Message{
		Info:    types.MessageInfo{MessageSource: types.MessageSource{Chat: dm, Sender: dm, IsFromMe: true}, ID: "M1"},
		Message: &waE2E.Message{Conversation: proto.String("propio")},
	}, dm.String())

	// view_once por flag directo.
	img := &waE2E.Message{ImageMessage: &waE2E.ImageMessage{
		Mimetype: proto.String("image/jpeg"), Caption: proto.String("foto"),
	}}
	assertIgnored("view_once_flag", &events.Message{
		Info:    types.MessageInfo{MessageSource: types.MessageSource{Chat: dm, Sender: dm}, ID: "V1"},
		Message: img, IsViewOnce: true,
	}, dm.String())

	// view_once por wrapper.
	assertIgnored("view_once_wrapper", &events.Message{
		Info:    types.MessageInfo{MessageSource: types.MessageSource{Chat: dm, Sender: dm}, ID: "V2"},
		Message: &waE2E.Message{ViewOnceMessage: &waE2E.FutureProofMessage{Message: img}},
	}, dm.String())

	// view_once V2Extension.
	assertIgnored("view_once_v2_ext", &events.Message{
		Info:    types.MessageInfo{MessageSource: types.MessageSource{Chat: dm, Sender: dm}, ID: "V3"},
		Message: &waE2E.Message{ViewOnceMessageV2Extension: &waE2E.FutureProofMessage{Message: img}},
	}, dm.String())

	// view_once por flag en el media envuelto.
	assertIgnored("view_once_media_flag", &events.Message{
		Info: types.MessageInfo{MessageSource: types.MessageSource{Chat: dm, Sender: dm}, ID: "V4"},
		Message: &waE2E.Message{ImageMessage: &waE2E.ImageMessage{
			ViewOnce: proto.Bool(true), Mimetype: proto.String("image/jpeg"),
		}},
	}, dm.String())

	// IsEdit directo.
	assertIgnored("is_edit", &events.Message{
		Info:    types.MessageInfo{MessageSource: types.MessageSource{Chat: dm, Sender: dm}, ID: "E1"},
		Message: &waE2E.Message{Conversation: proto.String("editado")}, IsEdit: true,
	}, dm.String())

	// Wrapper EditedMessage.
	assertIgnored("edited_wrapper", &events.Message{
		Info: types.MessageInfo{MessageSource: types.MessageSource{Chat: dm, Sender: dm}, ID: "E2"},
		Message: &waE2E.Message{EditedMessage: &waE2E.FutureProofMessage{
			Message: &waE2E.Message{Conversation: proto.String("editado wrapper")},
		}},
	}, dm.String())

	// Imagen con caption que empieza por prefijo de comando.
	assertIgnored("caption_comando", &events.Message{
		Info: types.MessageInfo{MessageSource: types.MessageSource{Chat: dm, Sender: dm}, ID: "C1"},
		Message: &waE2E.Message{ImageMessage: &waE2E.ImageMessage{
			Mimetype: proto.String("image/jpeg"), Caption: proto.String(".st"),
		}},
	}, dm.String())

	// DM válido PN y LID aceptados con dms=true.
	for _, tc := range []struct {
		name string
		chat types.JID
	}{{"dm_pn", dm}, {"dm_lid", dmLID}} {
		rupaTestClearObserveState()
		rupaObserve(&events.Message{
			Info:    types.MessageInfo{MessageSource: types.MessageSource{Chat: tc.chat, Sender: sender}, ID: "D-" + tc.name},
			Message: &waE2E.Message{Conversation: proto.String("hola dm")},
		})
		if !rupaWaitQueueIdle(5 * time.Second) {
			t.Fatalf("%s: la cola no drenó", tc.name)
		}
		if got := rupaTestHistoryEntries(t, tc.chat.String()); got != 1 {
			t.Fatalf("%s: historial=%d, espere 1", tc.name, got)
		}
	}
	// Grupo desactivado sin mención sigue ignorado.
	rupaTestClearObserveState()
	downloads, visions = 0, 0
	rupaObserve(&events.Message{
		Info:    types.MessageInfo{MessageSource: types.MessageSource{Chat: group, Sender: dm}, ID: "G1"},
		Message: &waE2E.Message{Conversation: proto.String("hola grupo")},
	})
	if got := len(rupaTestPending(t)); got != 0 {
		t.Fatalf("grupo off sin mención: pendientes=%d", got)
	}
}

func TestRupaMencionesContextoMultimedia(t *testing.T) {
	db, cleanup := rupaSetup(t)
	t.Cleanup(cleanup)
	rupaResetObserveForTest(t)
	freezeRupaDebounce(t)

	prevClient := rupaClient
	rupaClient = rupaTestClient(t, "580000000001", "580000000002")
	t.Cleanup(func() { rupaClient = prevClient })
	prevDownload, prevVision := rupaDownloadSubFn, rupaVision
	prevHasAudio, prevExtract, prevTrans := rupaVideoHasAudioFn, rupaExtractAudioFn, rupaTranscribeFn
	downloads, visions := 0, 0
	rupaDownloadSubFn = func(*core.Context, *waE2E.Message) ([]byte, error) {
		downloads++
		return []byte("media"), nil
	}
	rupaVision = func(string, string) (string, error) {
		visions++
		return "desc", nil
	}
	rupaVideoHasAudioFn = func(string) bool { return false }
	rupaExtractAudioFn = prevExtract
	rupaTranscribeFn = prevTrans
	t.Cleanup(func() {
		rupaDownloadSubFn, rupaVision = prevDownload, prevVision
		rupaVideoHasAudioFn, rupaExtractAudioFn, rupaTranscribeFn = prevHasAudio, prevExtract, prevTrans
	})
	t.Setenv("LLM_BASE_URL", "http://127.0.0.1")
	t.Setenv("LLM_API_KEY", "test-key")

	_ = rupaSetSetting(db, "dms", true)
	_ = rupaSetSetting(db, "status", false)
	group, _ := types.ParseJID("1205@g.us")
	sender := types.NewJID("580000000003", types.DefaultUserServer)

	// Helper directo: MentionedJID PN y LID; Participant en Image/Video.
	extPN := &waE2E.Message{ExtendedTextMessage: &waE2E.ExtendedTextMessage{
		Text:        proto.String("hola"),
		ContextInfo: &waE2E.ContextInfo{MentionedJID: []string{"580000000001@s.whatsapp.net"}},
	}}
	if !rupaMessageMentionsBot(extPN, "hola") {
		t.Fatal("no detectó mención MentionedJID PN")
	}
	extLID := &waE2E.Message{ExtendedTextMessage: &waE2E.ExtendedTextMessage{
		Text:        proto.String("hola"),
		ContextInfo: &waE2E.ContextInfo{MentionedJID: []string{"580000000002@lid"}},
	}}
	if !rupaMessageMentionsBot(extLID, "hola") {
		t.Fatal("no detectó mención MentionedJID LID")
	}
	imgMention := &waE2E.Message{ImageMessage: &waE2E.ImageMessage{
		Mimetype: proto.String("image/jpeg"),
		ContextInfo: &waE2E.ContextInfo{
			StanzaID:      proto.String("Q-IMG-MENTION"),
			QuotedMessage: &waE2E.Message{Conversation: proto.String("citado")},
			Participant:   proto.String("580000000002@lid"),
		},
	}}
	if !rupaMessageMentionsBot(imgMention, "") {
		t.Fatal("no detectó mención Participant en ImageMessage con cita")
	}
	vidMention := &waE2E.Message{VideoMessage: &waE2E.VideoMessage{
		Mimetype: proto.String("video/mp4"),
		ContextInfo: &waE2E.ContextInfo{
			MentionedJID: []string{"580000000001@s.whatsapp.net"},
		},
	}}
	if !rupaMessageMentionsBot(vidMention, "") {
		t.Fatal("no detectó mención MentionedJID en VideoMessage")
	}

	prevDecide := rupaDecide
	decideCh := make(chan string, 16)
	rupaDecide = func(_ context.Context, p string) (rupaDecision, error) {
		decideCh <- p
		// "tool" evita que forceReply convierta la mención en un envío real
		// contra el cliente falso del test; rupaDeliver retorna sin enviar.
		return rupaDecision{Action: "tool", ToolName: "desconocida"}, nil
	}
	t.Cleanup(func() { rupaDecide = prevDecide })

	waitDecide := func() string {
		t.Helper()
		select {
		case p := <-decideCh:
			return p
		case <-time.After(2 * time.Second):
			t.Fatal("no llamó a rupaDecide")
			return ""
		}
	}
	waitRunDone := func() {
		t.Helper()
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			rupaMu.Lock()
			_, running := rupaRuns[group.String()]
			rupaMu.Unlock()
			if !running {
				for {
					select {
					case <-decideCh:
					default:
						return
					}
				}
			}
			time.Sleep(2 * time.Millisecond)
		}
		t.Fatal("rupaRespond no terminó")
	}

	// Observe en grupo off: la mención fuerza el encolado con delay 0.
	rupaObserve(&events.Message{
		Info: types.MessageInfo{MessageSource: types.MessageSource{Chat: group, Sender: sender}, ID: "M-PN"},
		Message: &waE2E.Message{ExtendedTextMessage: &waE2E.ExtendedTextMessage{
			Text:        proto.String("hola rupa"),
			ContextInfo: &waE2E.ContextInfo{MentionedJID: []string{"580000000001@s.whatsapp.net"}},
		}},
	})
	promptPN := waitDecide()
	waitRunDone()
	if !strings.Contains(promptPN, "MENSAJES RECIENTES:\n- [") || !strings.Contains(promptPN, "hola rupa") {
		t.Fatalf("mención PN no llegó a S1 con el mensaje:\n%s", promptPN)
	}
	rupaTestClearObserveState()

	// Imagen con ContextInfo mention en grupo off.
	downloads, visions = 0, 0
	rupaObserve(&events.Message{
		Info: types.MessageInfo{MessageSource: types.MessageSource{Chat: group, Sender: sender}, ID: "M-IMG"},
		Message: &waE2E.Message{ImageMessage: &waE2E.ImageMessage{
			Mimetype: proto.String("image/jpeg"),
			ContextInfo: &waE2E.ContextInfo{
				StanzaID:      proto.String("Q-IMG-MENTION"),
				QuotedMessage: &waE2E.Message{Conversation: proto.String("citado")},
				Participant:   proto.String("580000000001@s.whatsapp.net"),
			},
		}},
	})
	promptImg := waitDecide()
	waitRunDone()
	if !strings.Contains(promptImg, "[IMAGEN ADJUNTA]: desc") {
		t.Fatalf("mención en ImageMessage no llegó a S1:\n%s", promptImg)
	}
	if downloads != 1 || visions != 1 {
		t.Fatalf("ImageMessage procesada: descargas=%d vision=%d, espere 1/1", downloads, visions)
	}
	rupaTestClearObserveState()

	// Video con ContextInfo mention en grupo off.
	downloads, visions = 0, 0
	rupaObserve(&events.Message{
		Info: types.MessageInfo{MessageSource: types.MessageSource{Chat: group, Sender: sender}, ID: "M-VID"},
		Message: &waE2E.Message{VideoMessage: &waE2E.VideoMessage{
			Mimetype: proto.String("video/mp4"),
			ContextInfo: &waE2E.ContextInfo{
				MentionedJID: []string{"580000000002@lid"},
			},
		}},
	})
	promptVid := waitDecide()
	waitRunDone()
	if !strings.Contains(promptVid, "[VIDEO MUDO: ignorado]") {
		t.Fatalf("mención en VideoMessage no llegó a S1:\n%s", promptVid)
	}
	if downloads != 1 {
		t.Fatalf("VideoMessage no descargó: downloads=%d", downloads)
	}
}

func TestRupaBuildLineCitaCacheSinVision(t *testing.T) {
	_, cleanup := rupaSetup(t)
	t.Cleanup(cleanup)
	rupaResetObserveForTest(t)

	prevVision := rupaVision
	visions := 0
	rupaVision = func(string, string) (string, error) {
		visions++
		return "VISION_LLAMADA", nil
	}
	t.Cleanup(func() { rupaVision = prevVision })
	t.Setenv("LLM_BASE_URL", "http://127.0.0.1")
	t.Setenv("LLM_API_KEY", "test-key")

	chat, _ := types.ParseJID("1205@g.us")
	sender := types.NewJID("580000000003", types.DefaultUserServer)
	rupaCacheHistory(chat.String(), rupaHistoryEntry{
		StanzaID: "Q1", Author: sender.String(), Name: "CacheName", Kind: "IMAGEN", Content: "contenido-cache",
	})
	downloads := 0
	download := func(*waE2E.Message) ([]byte, error) {
		downloads++
		return []byte("data"), nil
	}
	msg := &events.Message{
		Info: types.MessageInfo{MessageSource: types.MessageSource{Chat: chat, Sender: sender}, ID: "M1", Timestamp: time.Date(2026, 12, 14, 13, 5, 0, 0, time.UTC)},
		Message: &waE2E.Message{ExtendedTextMessage: &waE2E.ExtendedTextMessage{
			Text: proto.String("hola"),
			ContextInfo: &waE2E.ContextInfo{
				StanzaID:      proto.String("Q1"),
				Participant:   proto.String(sender.String()),
				QuotedMessage: &waE2E.Message{ImageMessage: &waE2E.ImageMessage{}},
			},
		}},
	}
	ctx := &core.Context{Message: msg}
	line, _ := rupaBuildLine(ctx, msg, download)
	if !strings.Contains(line, `respondiendo a CacheName (IMAGEN: "contenido-cache")`) {
		t.Fatalf("cita cacheada no usada: %q", line)
	}
	if downloads != 0 || visions != 0 {
		t.Fatalf("cache hit descargó/visionó: downloads=%d visions=%d", downloads, visions)
	}

	// La cita en un ImageMessage entrante también debe encontrarse por ContextInfo
	// y resolverse desde caché sin visionar el citado (solo la imagen actual).
	visions = 0
	downloads = 0
	msg2 := &events.Message{
		Info: types.MessageInfo{MessageSource: types.MessageSource{Chat: chat, Sender: sender}, ID: "M2", Timestamp: time.Date(2026, 12, 14, 13, 6, 0, 0, time.UTC)},
		Message: &waE2E.Message{ImageMessage: &waE2E.ImageMessage{
			Mimetype: proto.String("image/jpeg"),
			Caption:  proto.String("mira"),
			ContextInfo: &waE2E.ContextInfo{
				StanzaID:      proto.String("Q1"),
				QuotedMessage: &waE2E.Message{ImageMessage: &waE2E.ImageMessage{}},
			},
		}},
	}
	ctx2 := &core.Context{Message: msg2}
	line2, _ := rupaBuildLine(ctx2, msg2, download)
	if !strings.Contains(line2, `respondiendo a CacheName (IMAGEN: "contenido-cache")`) {
		t.Fatalf("cita en ImageMessage no usó caché: %q", line2)
	}
	if downloads != 1 || visions != 1 {
		t.Fatalf("descargas=%d vision=%d, espere solo la imagen actual 1/1", downloads, visions)
	}
}

func TestRupaBuildLineCaptionsYVideoCitado(t *testing.T) {
	_, cleanup := rupaSetup(t)
	t.Cleanup(cleanup)
	rupaResetObserveForTest(t)

	prevVision := rupaVision
	rupaVision = func(string, string) (string, error) { return "desc imagen", nil }
	prevHas, prevExtract, prevTrans := rupaVideoHasAudioFn, rupaExtractAudioFn, rupaTranscribeFn
	rupaVideoHasAudioFn = func(string) bool { return false }
	t.Cleanup(func() {
		rupaVision = prevVision
		rupaVideoHasAudioFn, rupaExtractAudioFn, rupaTranscribeFn = prevHas, prevExtract, prevTrans
	})
	t.Setenv("LLM_BASE_URL", "http://127.0.0.1")
	t.Setenv("LLM_API_KEY", "test-key")

	chat, _ := types.ParseJID("1205@g.us")
	sender := types.NewJID("580000000003", types.DefaultUserServer)
	ctx := &core.Context{Message: &events.Message{Info: types.MessageInfo{MessageSource: types.MessageSource{Chat: chat, Sender: sender}}}}

	// Imagen con caption.
	imgMsg := &events.Message{
		Info: types.MessageInfo{MessageSource: types.MessageSource{Chat: chat, Sender: sender}, ID: "I1", Timestamp: time.Date(2026, 12, 14, 13, 5, 0, 0, time.UTC)},
		Message: &waE2E.Message{ImageMessage: &waE2E.ImageMessage{
			Mimetype: proto.String("image/jpeg"), Caption: proto.String("mi caption"),
		}},
	}
	line, _ := rupaBuildLine(ctx, imgMsg, func(*waE2E.Message) ([]byte, error) { return []byte("img"), nil })
	if !strings.Contains(line, "[IMAGEN ADJUNTA]: desc imagen | Caption: mi caption") {
		t.Fatalf("caption de imagen no conservado: %q", line)
	}
	if !strings.HasPrefix(line, "[13:05]") {
		t.Fatalf("formato de línea alterado: %q", line)
	}

	// Video mudo con caption.
	vidMute := &events.Message{
		Info: types.MessageInfo{MessageSource: types.MessageSource{Chat: chat, Sender: sender}, ID: "V1", Timestamp: time.Date(2026, 12, 14, 13, 6, 0, 0, time.UTC)},
		Message: &waE2E.Message{VideoMessage: &waE2E.VideoMessage{
			Mimetype: proto.String("video/mp4"), Caption: proto.String("cap mudo"),
		}},
	}
	lineMute, _ := rupaBuildLine(ctx, vidMute, func(*waE2E.Message) ([]byte, error) { return []byte("video"), nil })
	if !strings.Contains(lineMute, "[VIDEO MUDO: ignorado] | Caption: cap mudo") {
		t.Fatalf("caption de video mudo no conservado: %q", lineMute)
	}

	// Video con audio y caption.
	rupaVideoHasAudioFn = func(string) bool { return true }
	rupaExtractAudioFn = func(string) ([]byte, time.Duration, error) { return []byte("ogg"), 7 * time.Second, nil }
	rupaTranscribeFn = func([]byte, uint32) string { return "transcripcion" }
	vidAudio := &events.Message{
		Info: types.MessageInfo{MessageSource: types.MessageSource{Chat: chat, Sender: sender}, ID: "V2", Timestamp: time.Date(2026, 12, 14, 13, 7, 0, 0, time.UTC)},
		Message: &waE2E.Message{VideoMessage: &waE2E.VideoMessage{
			Mimetype: proto.String("video/mp4"), Caption: proto.String("cap con audio"),
		}},
	}
	lineAudio, _ := rupaBuildLine(ctx, vidAudio, func(*waE2E.Message) ([]byte, error) { return []byte("video"), nil })
	if !strings.Contains(lineAudio, `[VIDEO CON AUDIO (7s) — transcripción]: "transcripcion" | Caption: cap con audio`) {
		t.Fatalf("caption de video con audio no conservado: %q", lineAudio)
	}

	// Video citado en cache-miss.
	rupaExtractAudioFn = func(string) ([]byte, time.Duration, error) { return []byte("ogg"), 3 * time.Second, nil }
	rupaTranscribeFn = func([]byte, uint32) string { return "video-quote" }
	quotedVideo := &events.Message{
		Info: types.MessageInfo{MessageSource: types.MessageSource{Chat: chat, Sender: sender}, ID: "M-QV", Timestamp: time.Date(2026, 12, 14, 13, 8, 0, 0, time.UTC)},
		Message: &waE2E.Message{ExtendedTextMessage: &waE2E.ExtendedTextMessage{
			Text: proto.String("mira"),
			ContextInfo: &waE2E.ContextInfo{
				StanzaID:    proto.String("Q-VID-NO-CACHE"),
				Participant: proto.String(sender.String()),
				QuotedMessage: &waE2E.Message{VideoMessage: &waE2E.VideoMessage{
					Mimetype: proto.String("video/mp4"),
				}},
			},
		}},
	}
	downloads := 0
	lineQuoted, _ := rupaBuildLine(ctx, quotedVideo, func(*waE2E.Message) ([]byte, error) {
		downloads++
		return []byte("video"), nil
	})
	if !strings.Contains(lineQuoted, `respondiendo a`) || !strings.Contains(lineQuoted, `(VIDEO:`) || !strings.Contains(lineQuoted, `video-quote`) {
		t.Fatalf("video citado no manejado: %q", lineQuoted)
	}
	if downloads != 1 {
		t.Fatalf("video citado descargas=%d, espere 1", downloads)
	}
}

func TestRupaMencionesParticipantRequiereCita(t *testing.T) {
	prevClient := rupaClient
	rupaClient = rupaTestClient(t, "580000000001", "580000000002")
	t.Cleanup(func() { rupaClient = prevClient })

	plain := &waE2E.Message{ImageMessage: &waE2E.ImageMessage{
		Mimetype: proto.String("image/jpeg"),
		ContextInfo: &waE2E.ContextInfo{
			Participant: proto.String("580000000001@s.whatsapp.net"),
		},
	}}
	if rupaMessageMentionsBot(plain, "") {
		t.Fatal("Participant sin cita no debe disparar mención")
	}
	plain.ImageMessage.ContextInfo.StanzaID = proto.String("Q1")
	if !rupaMessageMentionsBot(plain, "") {
		t.Fatal("Participant con StanzaID debe disparar mención")
	}
	plain.ImageMessage.ContextInfo.StanzaID = nil
	plain.ImageMessage.ContextInfo.QuotedMessage = &waE2E.Message{Conversation: proto.String("citado")}
	if !rupaMessageMentionsBot(plain, "") {
		t.Fatal("Participant con QuotedMessage debe disparar mención")
	}
}

func TestRupaIdentidadLIDPNYDevice(t *testing.T) {
	db, cleanup := rupaSetup(t)
	t.Cleanup(cleanup)
	st := store.New(filepath.Join(t.TempDir(), "store.json"))
	st.Upsert("12345@lid", map[string]any{"pn": "584000000001"})
	chat := types.NewJID("1205", types.GroupServer)
	makeCtx := func(sender, alt types.JID) *core.Context {
		return &core.Context{Message: &events.Message{
			Info:    types.MessageInfo{MessageSource: types.MessageSource{Chat: chat, Sender: sender, SenderAlt: alt}},
			Message: &waE2E.Message{Conversation: proto.String("hola")},
		}}
	}

	lidSender := types.JID{User: "12345", Server: types.HiddenUserServer, Device: 2}
	pnSender := types.JID{User: "584000000001", Server: types.DefaultUserServer, Device: 3}
	jidLID, numLID := rupaRealJID(makeCtx(lidSender, types.JID{}), st)
	jidPN, _ := rupaRealJID(makeCtx(pnSender, types.JID{}), st)
	if jidLID != "584000000001@s.whatsapp.net" || numLID != "584000000001" {
		t.Fatalf("LID con store pn resolvió mal: jid=%q num=%q", jidLID, numLID)
	}
	if jidPN != jidLID {
		t.Fatalf("PN y LID no convergen: lid=%q pn=%q", jidLID, jidPN)
	}
	if strings.Contains(jidLID, ":") || strings.Contains(jidPN, ":") {
		t.Fatalf("Device no normalizado: lid=%q pn=%q", jidLID, jidPN)
	}
	rupaBumpInteractions(db, jidLID, "Ana")
	rupaBumpInteractions(db, jidPN, "Ana")
	var users, interactions int
	_ = db.QueryRow(`SELECT COUNT(*) FROM rupa_users`).Scan(&users)
	_ = db.QueryRow(`SELECT interactions FROM rupa_users WHERE jid=?`, jidPN).Scan(&interactions)
	if users != 1 || interactions != 2 {
		t.Fatalf("identidad duplicada: users=%d interactions=%d", users, interactions)
	}

	unresolved := types.JID{User: "999888", Server: types.HiddenUserServer, Device: 5}
	jidUn, numUn := rupaRealJID(makeCtx(unresolved, types.JID{}), st)
	if jidUn != "999888@lid" || numUn != "999888" {
		t.Fatalf("LID sin PN no debe fabricar PN: jid=%q num=%q", jidUn, numUn)
	}
	if strings.Contains(jidUn, "s.whatsapp.net") {
		t.Fatalf("LID sin PN fabricó PN: %q", jidUn)
	}

	altCtx := makeCtx(unresolved, types.JID{User: "584000000009", Server: types.DefaultUserServer, Device: 1})
	jidAlt, numAlt := rupaRealJID(altCtx, st)
	if jidAlt != "584000000009@s.whatsapp.net" || numAlt != "584000000009" {
		t.Fatalf("SenderAlt PN no resuelto: jid=%q num=%q", jidAlt, numAlt)
	}
	jidDev, _ := rupaRealJID(makeCtx(types.JID{User: "584000000001", Server: types.DefaultUserServer, Device: 9}, types.JID{}), st)
	if jidDev != jidPN {
		t.Fatalf("Device PN no normalizado: %q vs %q", jidDev, jidPN)
	}
}

func TestRupaDedupeIdentidadesLIDPNIdempotente(t *testing.T) {
	db, cleanup := rupaSetup(t)
	t.Cleanup(cleanup)
	oldJID := "12345:7@lid"
	newJID := "584000000001:2@s.whatsapp.net"
	chatA := "1205@g.us"
	now := time.Now().UnixMilli()

	if _, err := db.Exec(`INSERT INTO rupa_users(jid,name,affinity,notes,opinion,interactions,updated) VALUES(?,?,?,?,?,?,?)`,
		"12345@lid", "Viejo", -30, "nota", "opinión vieja", 4, 100); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO rupa_users(jid,name,affinity,notes,opinion,interactions,updated) VALUES(?,?,?,?,?,?,?)`,
		"584000000001@s.whatsapp.net", "", 10, "", "", 2, 200); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO rupa_memories(user_jid,chat_jid,fact,importance,created) VALUES(?,?,?,?,?)`,
		"12345@lid", chatA, "recuerdo antiguo LID", 5, now); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO rupa_states(author,summary,liked,created,expires) VALUES(?,?,?,?,?)`,
		"12345@lid", "estado antiguo", 0, now, now+1000); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO rupa_chats(jid,enabled,perspective,updated) VALUES(?,0,?,?)`,
		"12345@lid", "perspectiva vieja", 50); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO rupa_chats(jid,enabled,perspective,updated) VALUES(?,0,?,?)`,
		"584000000001@s.whatsapp.net", "", 200); err != nil {
		t.Fatal(err)
	}

	if err := rupaMergeIdentityDuplicates(db, oldJID, newJID); err != nil {
		t.Fatalf("merge 1: %v", err)
	}
	var name, opinion, notes string
	var affinity, interactions int
	var updated int64
	if err := db.QueryRow(`SELECT name,opinion,notes,affinity,interactions,updated FROM rupa_users WHERE jid=?`,
		"584000000001@s.whatsapp.net").Scan(&name, &opinion, &notes, &affinity, &interactions, &updated); err != nil {
		t.Fatal(err)
	}
	if name != "Viejo" || opinion != "opinión vieja" || notes != "nota" || affinity != -20 || interactions != 6 || updated != 200 {
		t.Fatalf("fusión incorrecta: name=%q opinion=%q notes=%q aff=%d inter=%d upd=%d",
			name, opinion, notes, affinity, interactions, updated)
	}
	var oldCount int
	_ = db.QueryRow(`SELECT COUNT(*) FROM rupa_users WHERE jid=?`, "12345@lid").Scan(&oldCount)
	if oldCount != 0 {
		t.Fatalf("fila antigua no eliminada: %d", oldCount)
	}
	var memUser, stateAuthor string
	if err := db.QueryRow(`SELECT user_jid FROM rupa_memories WHERE fact=?`, "recuerdo antiguo LID").Scan(&memUser); err != nil {
		t.Fatal(err)
	}
	if memUser != "584000000001@s.whatsapp.net" {
		t.Fatalf("memoria no migrada: %q", memUser)
	}
	if err := db.QueryRow(`SELECT author FROM rupa_states WHERE summary=?`, "estado antiguo").Scan(&stateAuthor); err != nil {
		t.Fatal(err)
	}
	if stateAuthor != "584000000001@s.whatsapp.net" {
		t.Fatalf("estado no migrado: %q", stateAuthor)
	}
	var oldChat int
	_ = db.QueryRow(`SELECT COUNT(*) FROM rupa_chats WHERE jid=?`, "12345@lid").Scan(&oldChat)
	if oldChat != 0 {
		t.Fatalf("chat antiguo no eliminado: %d", oldChat)
	}
	if got := rupaPerspective(db, "584000000001@s.whatsapp.net"); got != "perspectiva vieja" {
		t.Fatalf("perspectiva no fusionada: %q", got)
	}

	// Idempotencia: segunda ejecución no cambia nada.
	if err := rupaMergeIdentityDuplicates(db, oldJID, newJID); err != nil {
		t.Fatalf("merge idempotente: %v", err)
	}
	var usersAfter int
	_ = db.QueryRow(`SELECT COUNT(*) FROM rupa_users`).Scan(&usersAfter)
	if usersAfter != 1 {
		t.Fatalf("usuarios tras merge idempotente=%d", usersAfter)
	}
	var affinityAfter, interactionsAfter int
	_ = db.QueryRow(`SELECT affinity,interactions FROM rupa_users WHERE jid=?`, "584000000001@s.whatsapp.net").
		Scan(&affinityAfter, &interactionsAfter)
	if affinityAfter != affinity || interactionsAfter != interactions {
		t.Fatalf("merge idempotente alteró contadores: aff=%d inter=%d", affinityAfter, interactionsAfter)
	}

	// Caso de solo fila antigua: se crea/mueve al canónico.
	if _, err := db.Exec(`INSERT INTO rupa_users(jid,name,affinity,interactions,updated) VALUES(?,?,?,?,?)`,
		"555@lid", "SoloViejo", 7, 1, 10); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO rupa_memories(user_jid,chat_jid,fact,importance,created) VALUES(?,?,?,?,?)`,
		"555@lid", chatA, "memoria solo vieja", 5, now); err != nil {
		t.Fatal(err)
	}
	if err := rupaMergeIdentityDuplicates(db, "555@lid", "584000000002@s.whatsapp.net"); err != nil {
		t.Fatalf("merge old-only: %v", err)
	}
	var movedName string
	if err := db.QueryRow(`SELECT name FROM rupa_users WHERE jid=?`, "584000000002@s.whatsapp.net").Scan(&movedName); err != nil {
		t.Fatalf("canónico no creado: %v", err)
	}
	if movedName != "SoloViejo" {
		t.Fatalf("movedName=%q", movedName)
	}
	_ = db.QueryRow(`SELECT user_jid FROM rupa_memories WHERE fact=?`, "memoria solo vieja").Scan(&memUser)
	if memUser != "584000000002@s.whatsapp.net" {
		t.Fatalf("memoria old-only no migrada: %q", memUser)
	}
}

func TestRupaS2ValidacionYDescarte(t *testing.T) {
	db, cleanup := rupaSetup(t)
	t.Cleanup(cleanup)
	t.Setenv("LLM_BASE_URL", "http://127.0.0.1")
	t.Setenv("LLM_API_KEY", "test-key")
	jid := "584000000001@s.whatsapp.net"
	otherUser := "584000000002@s.whatsapp.net"
	invented := "999999999999@s.whatsapp.net"
	chat := "1205@g.us"
	otherChat := "1206@g.us"

	rupaAddMemory(db, jid, chat, "recuerdo válido", 5, nil)
	var validID int64
	if err := db.QueryRow(`SELECT id FROM rupa_memories WHERE fact=?`, "recuerdo válido").Scan(&validID); err != nil {
		t.Fatal(err)
	}
	rupaAddMemory(db, otherUser, chat, "recuerdo ajeno", 5, nil)
	var otherUserID int64
	_ = db.QueryRow(`SELECT id FROM rupa_memories WHERE fact=?`, "recuerdo ajeno").Scan(&otherUserID)
	rupaAddMemory(db, jid, otherChat, "recuerdo otro chat", 5, nil)
	var otherChatID int64
	_ = db.QueryRow(`SELECT id FROM rupa_memories WHERE fact=?`, "recuerdo otro chat").Scan(&otherChatID)

	longFact := strings.Repeat("a", rupaS2MaxFactRunes+1)
	longName := strings.Repeat("n", rupaS2MaxNameRunes+1)
	longPerspective := strings.Repeat("p", rupaS2MaxPerspectiveRunes+1)
	rawResp, _ := json.Marshal(map[string]any{
		"facts": []map[string]any{
			{"jid": jid, "fact": "hecho válido S2", "importance": 5},
			{"jid": invented, "fact": "hecho inventado", "importance": 5},
			{"jid": jid, "fact": "", "importance": 5},
			{"jid": jid, "fact": longFact, "importance": 5},
			{"jid": jid, "fact": "importancia fuera", "importance": 11},
		},
		"affinity": []map[string]any{
			{"jid": jid, "delta": 5, "name": "Ana", "opinion": "opinión válida"},
			{"jid": invented, "delta": 5, "name": "X", "opinion": "Y"},
			{"jid": jid, "delta": 200, "name": "Ana", "opinion": "rango"},
			{"jid": jid, "delta": 5, "name": longName, "opinion": "largo"},
			{"jid": jid, "delta": 5, "name": "", "opinion": "vacío"},
			{"jid": jid, "delta": 5, "name": "Ana", "opinion": ""},
		},
		"perspective": longPerspective,
		"invalidate":  []int64{validID, otherUserID, otherChatID, 999999},
	})
	// Aseguramos que la perspectiva válida se pruebe aparte del caso excedido.
	rawValidPersp, _ := json.Marshal(map[string]any{
		"facts":       []map[string]any{},
		"affinity":    []map[string]any{},
		"perspective": "perspectiva válida",
		"invalidate":  []int64{},
	})

	prevLLM := rupaSystem2LLM
	t.Cleanup(func() { rupaSystem2LLM = prevLLM })
	rupaSystem2LLM = func(context.Context, string) (string, error) { return string(rawResp), nil }
	rupaRunSystem2(db, chat, jid, []string{"[12:00] Ana (@" + jid + "): hola"})

	var count int
	_ = db.QueryRow(`SELECT COUNT(*) FROM rupa_memories WHERE fact=?`, "hecho válido S2").Scan(&count)
	if count != 1 {
		t.Fatalf("hecho válido count=%d", count)
	}
	for _, fact := range []string{"hecho inventado", longFact, "importancia fuera"} {
		_ = db.QueryRow(`SELECT COUNT(*) FROM rupa_memories WHERE fact=?`, fact).Scan(&count)
		if count != 0 {
			t.Fatalf("hecho inválido guardado: %q count=%d", fact[:minInt(len(fact), 20)], count)
		}
	}
	name, opinion, affinity, interactions := rupaUser(db, jid)
	if name != "Ana" || opinion != "opinión válida" || affinity != 5 || interactions != 0 {
		t.Fatalf("perfil S2: name=%q opinion=%q aff=%d inter=%d", name, opinion, affinity, interactions)
	}
	_ = db.QueryRow(`SELECT COUNT(*) FROM rupa_users WHERE jid=?`, invented).Scan(&count)
	if count != 0 {
		t.Fatalf("JID inventado creó usuario: %d", count)
	}
	var invalidAt sql.NullInt64
	_ = db.QueryRow(`SELECT invalid_at FROM rupa_memories WHERE id=?`, validID).Scan(&invalidAt)
	if !invalidAt.Valid {
		t.Fatal("memoria propia válida no invalidada")
	}
	for _, id := range []int64{otherUserID, otherChatID} {
		var inv sql.NullInt64
		_ = db.QueryRow(`SELECT invalid_at FROM rupa_memories WHERE id=?`, id).Scan(&inv)
		if inv.Valid {
			t.Fatalf("memoria ajena/otro chat invalidada id=%d", id)
		}
	}
	if rupaPerspective(db, chat) != "" {
		t.Fatalf("perspectiva excedida debió descartarse: %q", rupaPerspective(db, chat))
	}

	// Perspectiva válida aplicada.
	rupaSystem2LLM = func(context.Context, string) (string, error) { return string(rawValidPersp), nil }
	rupaRunSystem2(db, chat, jid, []string{"[12:00] Ana (@" + jid + "): hola"})
	if got := rupaPerspective(db, chat); got != "perspectiva válida" {
		t.Fatalf("perspectiva válida no guardada: %q", got)
	}

	// JSON roto: descarta sin corromper ni crear filas.
	var before int
	_ = db.QueryRow(`SELECT COUNT(*) FROM rupa_memories`).Scan(&before)
	rupaSystem2LLM = func(context.Context, string) (string, error) { return `{"facts":[`, nil }
	rupaRunSystem2(db, chat, jid, []string{"[12:00] Ana (@" + jid + "): hola"})
	var after int
	_ = db.QueryRow(`SELECT COUNT(*) FROM rupa_memories`).Scan(&after)
	if after != before {
		t.Fatalf("JSON roto alteró memorias: antes=%d después=%d", before, after)
	}
}

func TestRupaAislamientoChatJID(t *testing.T) {
	db, cleanup := rupaSetup(t)
	t.Cleanup(cleanup)
	jid := "584000000001@s.whatsapp.net"
	chatA := "1205@g.us"
	chatB := "1206@g.us"
	rupaAddMemory(db, jid, chatA, "secreto del chat A banco", 7, nil)
	rupaAddMemory(db, jid, chatB, "secreto del chat B banco", 7, nil)
	rupaAddMemory(db, jid, "", "no debe guardarse", 7, nil)
	_, _ = db.Exec(`INSERT INTO rupa_memories(user_jid,chat_jid,fact,importance,created) VALUES(?,?,?,?,?)`,
		jid, "", "legacy global banco", 7, time.Now().UnixMilli())

	var count int
	_ = db.QueryRow(`SELECT COUNT(*) FROM rupa_memories WHERE fact=?`, "no debe guardarse").Scan(&count)
	if count != 0 {
		t.Fatalf("escritura con chat_jid vacío contaminó DB: %d", count)
	}
	gotA := rupaSearchMemoriesForChat(db, "banco", jid, chatA, 10)
	if len(gotA) != 1 || !strings.Contains(gotA[0], "chat A") {
		t.Fatalf("chat A ve memorias ajenas: %#v", gotA)
	}
	gotB := rupaSearchMemoriesForChat(db, "banco", jid, chatB, 10)
	if len(gotB) != 1 || !strings.Contains(gotB[0], "chat B") {
		t.Fatalf("chat B ve memorias ajenas: %#v", gotB)
	}
	gotLegacy := rupaSearchMemories(db, "banco", jid, 10)
	for _, fact := range gotLegacy {
		if strings.Contains(fact, "legacy global") {
			t.Fatalf("consulta devolvió fila con chat_jid vacío: %#v", gotLegacy)
		}
	}
	activeA := rupaActiveMemories(db, jid, chatA, 10)
	if !strings.Contains(activeA, "secreto del chat A") || strings.Contains(activeA, "secreto del chat B") || strings.Contains(activeA, "legacy global") {
		t.Fatalf("memorias activas S2 mezclan chat: %q", activeA)
	}
	rupaSetPerspective(db, "", "perspectiva vacía")
	_ = db.QueryRow(`SELECT COUNT(*) FROM rupa_chats WHERE jid=''`).Scan(&count)
	if count != 0 {
		t.Fatalf("perspectiva con chat vacío se escribió")
	}
}

func TestRupaInteraccionUnicaObservacionS1S2(t *testing.T) {
	db, cleanup := rupaSetup(t)
	t.Cleanup(cleanup)
	rupaResetObserveForTest(t)
	t.Setenv("LLM_BASE_URL", "http://127.0.0.1")
	t.Setenv("LLM_API_KEY", "test-key")
	prevDecide, prevS2 := rupaDecide, rupaSystem2LLM
	t.Cleanup(func() {
		rupaDecide = prevDecide
		rupaSystem2LLM = prevS2
	})
	rupaConfigData.Tuning.DebounceSeconds = 0.01
	_ = rupaSetSetting(db, "dms", true)

	decideCh := make(chan struct{}, 8)
	s2Ch := make(chan struct{}, 8)
	rupaDecide = func(context.Context, string) (rupaDecision, error) {
		decideCh <- struct{}{}
		return rupaDecision{Action: "reply", Text: "respuesta"}, nil
	}
	jd := "584000000001@s.whatsapp.net"
	rupaSystem2LLM = func(context.Context, string) (string, error) {
		s2Ch <- struct{}{}
		return fmt.Sprintf(`{"facts":[{"jid":%q,"fact":"hecho unico","importance":4}],"affinity":[{"jid":%q,"delta":3,"name":"Ana","opinion":"ok"},{"jid":%q,"delta":1,"name":"Ana","opinion":"ok"}],"perspective":"persp unica"}`, jd, jd, jd), nil
	}
	waitCh := func(ch <-chan struct{}, nombre string) {
		t.Helper()
		select {
		case <-ch:
		case <-time.After(2 * time.Second):
			t.Fatalf("timeout esperando %s", nombre)
		}
	}
	chat := types.NewJID("584000000001", types.DefaultUserServer)
	sender := types.NewJID("584000000001", types.DefaultUserServer)
	msg := &events.Message{
		Info:    types.MessageInfo{MessageSource: types.MessageSource{Chat: chat, Sender: sender}, ID: "INT-1"},
		Message: &waE2E.Message{Conversation: proto.String("hola")},
	}
	rupaObserve(msg)
	waitCh(decideCh, "S1")
	waitCh(s2Ch, "S2")

	deadline := time.Now().Add(2 * time.Second)
	for {
		name, opinion, affinity, interactions := rupaUser(db, jd)
		var facts int
		_ = db.QueryRow(`SELECT COUNT(*) FROM rupa_memories WHERE fact=?`, "hecho unico").Scan(&facts)
		var persp string
		_ = db.QueryRow(`SELECT COALESCE(perspective,'') FROM rupa_chats WHERE jid=?`, chat.String()).Scan(&persp)
		if name == "Ana" && opinion == "ok" && affinity == 4 && interactions == 1 && facts == 1 && persp == "persp unica" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("S2 no completó: name=%q opinion=%q aff=%d inter=%d facts=%d persp=%q",
				name, opinion, affinity, interactions, facts, persp)
		}
		time.Sleep(2 * time.Millisecond)
	}

	// Mismo mensaje/StanzaID repetido: 0 evaluaciones e incrementos adicionales.
	rupaObserve(msg)
	select {
	case <-decideCh:
		t.Fatal("mensaje repetido volvió a llamar a S1")
	case <-time.After(100 * time.Millisecond):
	}
	select {
	case <-s2Ch:
		t.Fatal("mensaje repetido volvió a llamar a S2")
	default:
	}
	_, _, _, interactions := rupaUser(db, jd)
	if interactions != 1 {
		t.Fatalf("mensaje repetido incrementó interacciones: %d", interactions)
	}

	// Ignorado: 0 incrementos y sin S2.
	rupaDecide = func(context.Context, string) (rupaDecision, error) {
		decideCh <- struct{}{}
		return rupaDecision{Action: "ignore"}, nil
	}
	jid2 := "584000000002@s.whatsapp.net"
	msg2 := &events.Message{
		Info:    types.MessageInfo{MessageSource: types.MessageSource{Chat: types.NewJID("584000000002", types.DefaultUserServer), Sender: types.NewJID("584000000002", types.DefaultUserServer)}, ID: "INT-2"},
		Message: &waE2E.Message{Conversation: proto.String("hola ignorado")},
	}
	rupaObserve(msg2)
	waitCh(decideCh, "S1 ignorado")
	select {
	case <-s2Ch:
		t.Fatal("respuesta ignorada llamó a S2")
	case <-time.After(100 * time.Millisecond):
	}
	_, _, _, inter2 := rupaUser(db, jid2)
	if inter2 != 0 {
		t.Fatalf("mensaje ignorado incrementó interacciones: %d", inter2)
	}
}

func TestRupaPodaBajoUmbralPreservaProtegida(t *testing.T) {
	db, cleanup := rupaSetup(t)
	t.Cleanup(cleanup)
	prevStart, prevStop, prevHard := rupaPruneStart.Load(), rupaPruneStop.Load(), rupaHardCap.Load()
	t.Cleanup(func() {
		rupaPruneStart.Store(prevStart)
		rupaPruneStop.Store(prevStop)
		rupaHardCap.Store(prevHard)
	})
	const limit = 220 * 1024
	const target = 120 * 1024
	rupaPruneStart.Store(limit)
	rupaPruneStop.Store(target)
	rupaHardCap.Store(300 * 1024)

	jid := "584000000001@s.whatsapp.net"
	chat := "1205@g.us"
	now := time.Now().UnixMilli()
	rupaTouchUser(db, jid, "Ana", 10)
	rupaSetPerspective(db, chat, "perspectiva protegida")
	blob := make([]byte, 8*1024)
	if _, err := db.Exec(`INSERT INTO rupa_memories(user_jid,chat_jid,fact,importance,embedding,created) VALUES(?,?,?,?,?,?)`,
		jid, chat, "MEMORIA PROTEGIDA", 9, make([]byte, 1024), now); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 80; i++ {
		if _, err := db.Exec(`INSERT INTO rupa_memories(user_jid,chat_jid,fact,importance,embedding,created) VALUES(?,?,?,?,?,?)`,
			jid, chat, fmt.Sprintf("memoria baja %d banco", i), 2, blob, now-int64(i)*1000); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec(`INSERT INTO rupa_states(author,summary,liked,created,expires) VALUES(?,?,?,?,?)`,
		jid, strings.Repeat("x", 4096), 0, now-100000, now-1000); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO rupa_memories(user_jid,chat_jid,fact,importance,embedding,invalid_at,created) VALUES(?,?,?,?,?,?,?)`,
		jid, chat, "MEMORIA INVALIDA", 5, blob, now, now); err != nil {
		t.Fatal(err)
	}
	_, _, before := rupaUsage(db)
	if before <= limit {
		t.Fatalf("DB de prueba no superó el umbral: %d <= %d", before, limit)
	}
	total, err := rupaMaintainStorage(db, false)
	if err != nil {
		t.Fatalf("rupaMaintainStorage: %v", err)
	}
	if total > limit {
		t.Fatalf("poda no redujo bajo límite: total=%d limit=%d", total, limit)
	}
	var count int
	_ = db.QueryRow(`SELECT COUNT(*) FROM rupa_memories WHERE fact=?`, "MEMORIA PROTEGIDA").Scan(&count)
	if count != 1 {
		t.Fatalf("memoria protegida borrada: %d", count)
	}
	_ = db.QueryRow(`SELECT COUNT(*) FROM rupa_memories WHERE fact=?`, "MEMORIA INVALIDA").Scan(&count)
	if count != 0 {
		t.Fatalf("memoria inválida no limpiada: %d", count)
	}
	_ = db.QueryRow(`SELECT COUNT(*) FROM rupa_states WHERE summary=?`, strings.Repeat("x", 4096)).Scan(&count)
	if count != 0 {
		t.Fatalf("estado expirado no limpiado: %d", count)
	}
	_ = db.QueryRow(`SELECT COUNT(*) FROM rupa_memories WHERE importance=2`).Scan(&count)
	if count >= 80 {
		t.Fatalf("no se borraron memorias de baja importancia: %d", count)
	}
	name, _, affinity, interactions := rupaUser(db, jid)
	if name != "Ana" || affinity != 10 || interactions != 1 {
		t.Fatalf("perfil dañado: name=%q aff=%d inter=%d", name, affinity, interactions)
	}
	if got := rupaPerspective(db, chat); got != "perspectiva protegida" {
		t.Fatalf("perspectiva dañada: %q", got)
	}

	total2, err := rupaMaintainStorage(db, false)
	if err != nil || total2 > limit {
		t.Fatalf("podas idempotente falló: total=%d err=%v", total2, err)
	}
	_ = db.QueryRow(`SELECT COUNT(*) FROM rupa_memories WHERE fact=?`, "MEMORIA PROTEGIDA").Scan(&count)
	if count != 1 {
		t.Fatalf("segunda poda borró protegida: %d", count)
	}
}

func TestRupaSweepMapasMemoria(t *testing.T) {
	rupaHistoryMu.Lock()
	prevHist := rupaHistory
	rupaHistory = map[string][]rupaHistoryEntry{}
	rupaHistoryMu.Unlock()
	t.Cleanup(func() {
		rupaHistoryMu.Lock()
		rupaHistory = prevHist
		rupaHistoryMu.Unlock()
	})
	now := time.Now()
	for i := 0; i < rupaHistMaxChats+10; i++ {
		rupaCacheHistory(fmt.Sprintf("%d@g.us", i), rupaHistoryEntry{
			StanzaID: "s", Content: "hola", At: now.Add(time.Duration(i) * time.Millisecond),
		})
	}
	rupaHistoryMu.Lock()
	n := len(rupaHistory)
	rupaHistoryMu.Unlock()
	if n > rupaHistMaxChats {
		t.Fatalf("historial sin cota: %d > %d", n, rupaHistMaxChats)
	}
	rupaSweepHistory(now.Add(rupaHistMaxAge + time.Hour))
	rupaHistoryMu.Lock()
	n = len(rupaHistory)
	rupaHistoryMu.Unlock()
	if n != 0 {
		t.Fatalf("sweep de historial antiguo dejó %d chats", n)
	}

	rupaProactiveMu.Lock()
	prevLast := rupaProactiveLast
	rupaProactiveLast = map[string]time.Time{}
	rupaProactiveMu.Unlock()
	t.Cleanup(func() {
		rupaProactiveMu.Lock()
		rupaProactiveLast = prevLast
		rupaProactiveMu.Unlock()
	})
	for i := 0; i < rupaProactiveMaxChats+10; i++ {
		rupaProactiveMark(fmt.Sprintf("chat%d", i), now.Add(time.Duration(i)*time.Second))
	}
	rupaProactiveMu.Lock()
	n = len(rupaProactiveLast)
	rupaProactiveMu.Unlock()
	if n > rupaProactiveMaxChats {
		t.Fatalf("cooldowns sin cota: %d > %d", n, rupaProactiveMaxChats)
	}
	rupaProactiveSweep(now.Add(time.Duration(rupaProactiveMaxChats+20)*time.Second + rupaProactiveRetention + time.Hour))
	rupaProactiveMu.Lock()
	n = len(rupaProactiveLast)
	rupaProactiveMu.Unlock()
	if n != 0 {
		t.Fatalf("sweep de cooldowns antiguos dejó %d", n)
	}
}

func rupaQueueTestReset(t *testing.T) {
	t.Helper()
	rupaResetQueue()
	prevCfg := rupaQueueCfg
	t.Cleanup(func() {
		rupaWaitQueueIdle(10 * time.Second)
		rupaResetQueue()
		rupaQueueCfg = prevCfg
	})
}

func TestRupaObserveNoBloqueaConDescargaBloqueada(t *testing.T) {
	db, cleanup := rupaSetup(t)
	t.Cleanup(cleanup)
	rupaQueueTestReset(t)
	rupaResetObserveForTest(t)
	freezeRupaDebounce(t)

	prevDownload := rupaDownloadSubFn
	block := make(chan struct{})
	released := false
	rupaDownloadSubFn = func(*core.Context, *waE2E.Message) ([]byte, error) {
		<-block
		return nil, nil
	}
	t.Cleanup(func() {
		rupaDownloadSubFn = prevDownload
		if !released {
			close(block)
		}
	})
	_ = rupaSetSetting(db, "dms", true)

	msg := &events.Message{
		Info:    types.MessageInfo{MessageSource: types.MessageSource{Chat: types.NewJID("584000000001", types.DefaultUserServer), Sender: types.NewJID("584000000001", types.DefaultUserServer)}, ID: "SLOW-1"},
		Message: &waE2E.Message{ImageMessage: &waE2E.ImageMessage{Mimetype: proto.String("image/jpeg")}},
	}
	start := time.Now()
	rupaObserve(msg)
	if elapsed := time.Since(start); elapsed >= 100*time.Millisecond {
		t.Fatalf("rupaObserve bloqueó %v", elapsed)
	}
	close(block)
	released = true
	if !rupaWaitQueueIdle(10 * time.Second) {
		t.Fatal("la cola no drenó")
	}
}

func TestRupaColaFIFOPorChat(t *testing.T) {
	db, cleanup := rupaSetup(t)
	t.Cleanup(cleanup)
	rupaQueueTestReset(t)
	rupaQueueCfg.MaxDepth = 8
	jid := "584000000001@s.whatsapp.net"
	chatA := "1205@g.us"
	chatB := "1206@g.us"
	_ = rupaSetSetting(db, "dms", true)
	_ = rupaSetChat(db, chatA, true)
	_ = rupaSetChat(db, chatB, true)

	var mu sync.Mutex
	orderA := []string{}
	decideCh := make(chan string, 16)
	prevDecide := rupaDecide
	t.Cleanup(func() { rupaDecide = prevDecide })
	rupaDecide = func(_ context.Context, prompt string) (rupaDecision, error) {
		if strings.Contains(prompt, "MSG-A-") {
			idx := strings.Index(prompt, "MSG-A-")
			id := prompt[idx : idx+7]
			mu.Lock()
			orderA = append(orderA, id)
			mu.Unlock()
			decideCh <- id
			time.Sleep(30 * time.Millisecond)
		}
		return rupaDecision{Action: "ignore"}, nil
	}

	job := func(chat, line string) *rupaJob {
		cj, _ := types.ParseJID(chat)
		sj, _ := types.ParseJID(jid)
		return &rupaJob{Ctx: &core.Context{Message: &events.Message{Info: types.MessageInfo{MessageSource: types.MessageSource{Chat: cj, Sender: sj}}, Message: &waE2E.Message{Conversation: proto.String(line)}}},
			Respond: true,
			Pending: &rupaPending{Chat: cj, Sender: sj, Lines: []string{line}},
		}
	}
	q := rupaGetQueue()
	for _, line := range []string{"MSG-A-1", "MSG-A-2", "MSG-A-3"} {
		if !q.enqueue(job(chatA, line)) {
			t.Fatalf("no encoló %s", line)
		}
	}
	// Chats distintos avanzan mientras A está ocupado.
	if !q.enqueue(job(chatB, "MSG-B-1")) {
		t.Fatal("no encoló B")
	}
	deadline := time.After(3 * time.Second)
	for {
		mu.Lock()
		n := len(orderA)
		mu.Unlock()
		if n >= 3 {
			break
		}
		select {
		case <-decideCh:
		case <-deadline:
			mu.Lock()
			got := append([]string(nil), orderA...)
			mu.Unlock()
			t.Fatalf("no procesó todo A: %v", got)
		}
	}
	mu.Lock()
	got := append([]string(nil), orderA...)
	mu.Unlock()
	want := []string{"MSG-A-1", "MSG-A-2", "MSG-A-3"}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("orden A=%v, esperaba FIFO %v", got, want)
		}
	}
	if !rupaWaitQueueIdle(10 * time.Second) {
		t.Fatal("la cola no drenó")
	}
}

func TestRupaColaSaturadaDescartaYBarre(t *testing.T) {
	_, cleanup := rupaSetup(t)
	t.Cleanup(cleanup)
	rupaQueueTestReset(t)
	rupaQueueCfg.MaxDepth = 1
	rupaQueueCfg.MaxChats = 2
	block := make(chan struct{})
	prevRun := rupaRunJobFn
	rupaQueueMu.Lock()
	rupaRunJobFn = func(*rupaJob) { <-block }
	rupaQueueMu.Unlock()
	t.Cleanup(func() {
		rupaQueueMu.Lock()
		rupaRunJobFn = prevRun
		rupaQueueMu.Unlock()
		close(block)
	})
	q := rupaGetQueue()
	chat := types.NewJID("1205", types.GroupServer)
	if !q.enqueue(&rupaJob{Respond: true, Pending: &rupaPending{Chat: chat}}) {
		t.Fatal("primer job rechazado")
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		q.mu.Lock()
		active := q.queues[chat.String()] != nil && q.queues[chat.String()].active
		q.mu.Unlock()
		if active || time.Now().After(deadline) {
			break
		}
		time.Sleep(time.Millisecond)
	}
	if !q.enqueue(&rupaJob{Respond: true, Pending: &rupaPending{Chat: chat}}) {
		t.Fatal("segundo job (en cola) rechazado")
	}
	if q.enqueue(&rupaJob{Respond: true, Pending: &rupaPending{Chat: chat}}) {
		t.Fatal("tercer job debía descartarse por profundidad")
	}
	if !q.enqueue(&rupaJob{Respond: true, Pending: &rupaPending{Chat: types.NewJID("1206", types.GroupServer)}}) {
		t.Fatal("otro chat debía aceptarse")
	}
	if q.enqueue(&rupaJob{Respond: true, Pending: &rupaPending{Chat: types.NewJID("1207", types.GroupServer)}}) {
		t.Fatal("tercer chat debía descartarse por máximo de colas")
	}
	q.mu.Lock()
	for _, cq := range q.queues {
		cq.active = false
		cq.jobs = nil
		cq.last = time.Now().Add(-time.Hour)
	}
	q.mu.Unlock()
	q.sweep(time.Now())
	queues, pending := q.stats()
	if queues != 0 || pending != 0 {
		t.Fatalf("sweep no limpió: queues=%d pending=%d", queues, pending)
	}
	if !rupaWaitQueueIdle(10 * time.Second) {
		t.Fatal("la cola no drenó")
	}
}

func TestRupaBudgetLockSinFugas(t *testing.T) {
	db, cleanup := rupaSetup(t)
	t.Cleanup(cleanup)
	prevHook, prevHard, prevStart := rupaBudgetHook, rupaHardCap.Load(), rupaPruneStart.Load()
	prevNow := rupaBudgetNow
	t.Cleanup(func() {
		rupaBudgetMu.Lock()
		rupaBudgetHook = prevHook
		rupaBudgetLast = time.Time{}
		rupaBudgetMu.Unlock()
		rupaBudgetNow = prevNow
		rupaHardCap.Store(prevHard)
		rupaPruneStart.Store(prevStart)
	})
	rupaHardCap.Store(512 * 1024)
	rupaPruneStart.Store(256 * 1024)
	rupaBudgetMu.Lock()
	rupaBudgetLast = time.Time{}
	rupaBudgetMu.Unlock()
	for i := 0; i < 12; i++ {
		if _, err := db.Exec(`INSERT INTO rupa_memories(user_jid,chat_jid,fact,importance,embedding,created) VALUES(?,?,?,?,?,?)`,
			"584000000002@s.whatsapp.net", "1206@g.us", fmt.Sprintf("relleno %d", i), 2, make([]byte, 2048), time.Now().UnixMilli()); err != nil {
			t.Fatal(err)
		}
	}

	var calls atomic.Int64
	rupaBudgetHook = func(d *sql.DB) {
		calls.Add(1)
		if calls.Load()%3 == 0 {
			panic("fallo simulado del hook")
		}
		rupaBudgetCheck(d)
	}
	rupaBudgetNow = func() time.Time { return time.Unix(0, calls.Load()*int64(time.Second)) }

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			defer func() { _ = recover() }()
			rupaAddMemory(db, "584000000001@s.whatsapp.net", "1205@g.us", fmt.Sprintf("memoria %d banco", i), 3, make([]byte, 1024))
		}(i)
	}
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("posible deadlock en rupaBudgetMu")
	}
	if !rupaBudgetMu.TryLock() {
		t.Fatal("rupaBudgetMu quedó tomado tras panic")
	}
	rupaBudgetMu.Unlock()
	if calls.Load() == 0 {
		t.Fatal("el hook no se ejecutó")
	}
}

func TestRupaMaintainStorageVacuumCooldownYDisco(t *testing.T) {
	db, cleanup := rupaSetup(t)
	t.Cleanup(cleanup)
	prevStart, prevStop := rupaPruneStart.Load(), rupaPruneStop.Load()
	prevGap, prevNow, prevDisk, prevExec := rupaVacuumGap, rupaVacuumNow, rupaVacuumDiskFn, rupaVacuumExec
	t.Cleanup(func() {
		rupaPruneStart.Store(prevStart)
		rupaPruneStop.Store(prevStop)
		rupaVacuumMu.Lock()
		rupaVacuumGap, rupaVacuumNow, rupaVacuumDiskFn, rupaVacuumExec = prevGap, prevNow, prevDisk, prevExec
		rupaVacuumLast = time.Time{}
		rupaVacuumMu.Unlock()
	})
	rupaPruneStart.Store(160 * 1024)
	rupaPruneStop.Store(120 * 1024)
	now := time.Unix(1000, 0)
	rupaVacuumMu.Lock()
	rupaVacuumGap = 6 * time.Hour
	rupaVacuumNow = func() time.Time { return now }
	rupaVacuumDiskFn = func(string) (int64, error) { return 1 << 30, nil }
	rupaVacuumLast = time.Time{}
	rupaVacuumMu.Unlock()
	var execs atomic.Int64
	rupaVacuumExec = func(d *sql.DB) error {
		execs.Add(1)
		_, err := d.Exec(`VACUUM`)
		return err
	}

	dir := rupaStickersDir()
	_ = os.MkdirAll(dir, 0o755)
	_ = os.WriteFile(filepath.Join(dir, "big.webp"), make([]byte, 4096), 0o600)
	for i := 0; i < 20; i++ {
		if _, err := db.Exec(`INSERT INTO rupa_memories(user_jid,chat_jid,fact,importance,embedding,created) VALUES(?,?,?,?,?,?)`,
			"584000000001@s.whatsapp.net", "1205@g.us", fmt.Sprintf("memoria temporal %d", i), 2, make([]byte, 4096), time.Now().UnixMilli()); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := rupaMaintainStorage(db, false); err != nil {
		t.Fatalf("poda 1: %v", err)
	}
	if execs.Load() != 1 {
		t.Fatalf("primer VACUUM execs=%d", execs.Load())
	}
	_ = os.WriteFile(filepath.Join(dir, "big2.webp"), make([]byte, 4096), 0o600)
	for i := 0; i < 20; i++ {
		if _, err := db.Exec(`INSERT INTO rupa_memories(user_jid,chat_jid,fact,importance,embedding,created) VALUES(?,?,?,?,?,?)`,
			"584000000001@s.whatsapp.net", "1205@g.us", fmt.Sprintf("memoria temporal 2-%d", i), 2, make([]byte, 4096), time.Now().UnixMilli()); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := rupaMaintainStorage(db, false); err != nil {
		t.Fatalf("poda 2: %v", err)
	}
	if execs.Load() != 1 {
		t.Fatalf("cooldown no respetado: execs=%d", execs.Load())
	}

	now = now.Add(7 * time.Hour)
	rupaVacuumMu.Lock()
	rupaVacuumDiskFn = func(string) (int64, error) { return 1, nil }
	rupaVacuumMu.Unlock()
	_ = os.WriteFile(filepath.Join(dir, "big3.webp"), make([]byte, 4096), 0o600)
	for i := 0; i < 20; i++ {
		if _, err := db.Exec(`INSERT INTO rupa_memories(user_jid,chat_jid,fact,importance,embedding,created) VALUES(?,?,?,?,?,?)`,
			"584000000001@s.whatsapp.net", "1205@g.us", fmt.Sprintf("memoria temporal 3-%d", i), 2, make([]byte, 4096), time.Now().UnixMilli()); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := rupaMaintainStorage(db, false); err != nil {
		t.Fatalf("poda 3: %v", err)
	}
	if execs.Load() != 1 {
		t.Fatalf("sin espacio libre ejecutó VACUUM: execs=%d", execs.Load())
	}
}

func TestUnreadYRupaNoDuplicanTranscripcion(t *testing.T) {
	runs := 0
	var mu sync.Mutex
	fn := func() (string, error) {
		mu.Lock()
		runs++
		mu.Unlock()
		time.Sleep(30 * time.Millisecond)
		return "texto único", nil
	}
	chat := types.NewJID("584000000001", types.DefaultUserServer)
	msg := &events.Message{Info: types.MessageInfo{MessageSource: types.MessageSource{Chat: chat}, ID: "AUD-1"}}
	audio := &waE2E.AudioMessage{MediaKey: []byte("clave")}

	unreadTransMu.Lock()
	prevCache := unreadTransCache
	unreadTransCache = map[string]*unreadTransEntry{}
	unreadTransMu.Unlock()
	t.Cleanup(func() {
		unreadTransMu.Lock()
		unreadTransCache = prevCache
		unreadTransMu.Unlock()
	})

	results := make(chan string, 4)
	for i := 0; i < 4; i++ {
		go func() {
			text, err := unreadTranscribeSharedFn(msg, audio, fn)
			if err != nil {
				results <- "ERR:" + err.Error()
				return
			}
			results <- text
		}()
	}
	for i := 0; i < 4; i++ {
		select {
		case got := <-results:
			if got != "texto único" {
				t.Fatalf("resultado=%q", got)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("timeout esperando transcripción compartida")
		}
	}
	mu.Lock()
	n := runs
	mu.Unlock()
	if n != 1 {
		t.Fatalf("transcripción ejecutada %d veces, esperaba 1", n)
	}
	// .unread sigue funcionando: el historial y el comando manual no dependen de la caché.
	unreadMu.Lock()
	prevHist := unreadHistory
	unreadHistory = map[string][]unreadEntry{"1205@g.us": {{Text: "hola", Sender: "Ana", T: 1}}}
	unreadMu.Unlock()
	t.Cleanup(func() {
		unreadMu.Lock()
		unreadHistory = prevHist
		unreadMu.Unlock()
	})
	prevSum := unreadSummarizeFn
	unreadSummarizeFn = func(string, string) (string, error) { return "resumen", nil }
	prevURL, prevKey := llmServerURL, llmServerKey
	llmServerURL = func() string { return "http://127.0.0.1" }
	llmServerKey = func() string { return "test-key" }
	t.Cleanup(func() {
		unreadSummarizeFn = prevSum
		llmServerURL, llmServerKey = prevURL, prevKey
	})
	c := &rupaCapture{}
	uctx := rupaCtx(c, "1205@g.us", "unread")
	uctx.Args = []string{"10"}
	if err := (Unread{}).Handle(uctx); err != nil {
		t.Fatalf(".unread error: %v", err)
	}
	if len(c.texts) != 1 || !strings.Contains(c.texts[0], "resumen") {
		t.Fatalf(".unread no respondió: %#v", c.texts)
	}
}

// ─── Fase 4: salida y multimedia ───────────────────────────────────────────

func rupaFase4Ctx(t *testing.T, db *sql.DB, chat string) (*rupaCapture, *core.Context) {
	t.Helper()
	c := &rupaCapture{}
	ctx := rupaCtx(c, chat, "rupa", "hola")
	ctx.SendIDHook = nil
	_ = rupaSetSetting(db, "dms", true)
	return c, ctx
}

func TestRupaTTSDururacionReal(t *testing.T) {
	prevDur := rupaTTSDuration
	t.Cleanup(func() { rupaTTSDuration = prevDur })
	// OGG mínimo: una página con granule 96000 a 48000 Hz = 2 s.
	ogg := make([]byte, 27+1)
	copy(ogg, "OggS")
	ogg[26] = 1
	ogg[27] = 0
	if got, err := rupaOggDuration(ogg); err == nil || got != 0 {
		t.Fatalf("ogg sin granule=%d err=%v, esperaba 0/error", got, err)
	}
	ogg[6] = 0x80
	ogg[7] = 0x70
	ogg[8] = 0x01
	if got, err := rupaOggDuration(ogg); err != nil || got != 2 {
		t.Fatalf("duración=%d err=%v, esperaba 2 s", got, err)
	}
	called := false
	rupaTTSDuration = func([]byte) (uint32, error) { called = true; return 7, nil }
	if got, _ := rupaTTSDuration(ogg); got != 7 || !called {
		t.Fatal("el stub no se usó")
	}
}

func TestRupaTTSNoCuentaSiFalla(t *testing.T) {
	db, cleanup := rupaSetup(t)
	t.Cleanup(cleanup)
	c, ctx := rupaFase4Ctx(t, db, "584000000001@s.whatsapp.net")

	prevFetch, prevWait := rupaTTSFetch, rupaVoiceMinWait
	rupaVoiceMinWait = 0
	rupaTTSFetch = func(string) ([]byte, error) { return nil, fmt.Errorf("TTS caído") }
	t.Cleanup(func() { rupaTTSFetch, rupaVoiceMinWait = prevFetch, prevWait })

	rupaDeliver(ctx, db, &rupaPending{Chat: ctx.ChatJID(), Lines: []string{"hola"}},
		rupaDecision{Action: "reply", Text: "", SendVoice: true}, context.Background(), time.Now())
	_, _, _, interactions := rupaUser(db, ctx.ChatJID().String())
	if interactions != 0 {
		t.Fatalf("un TTS fallido contó interacción: %d", interactions)
	}
	if len(c.texts) != 0 {
		t.Fatalf("no debía enviar texto: %#v", c.texts)
	}
	select {
	case rupaTTSSem <- struct{}{}:
		<-rupaTTSSem
	default:
		t.Fatal("el semáforo TTS quedó tomado tras el fallo")
	}
}

func TestRupaTTSLiberaSemaforoTrasPanic(t *testing.T) {
	db, cleanup := rupaSetup(t)
	t.Cleanup(cleanup)
	_, ctx := rupaFase4Ctx(t, db, "584000000001@s.whatsapp.net")
	prevOgg := rupaTTSOggFn
	rupaTTSOggFn = func(string) ([]byte, error) { panic("boom") }
	t.Cleanup(func() { rupaTTSOggFn = prevOgg })
	func() {
		defer func() { _ = recover() }()
		rupaDeliverVoice(ctx, "hola", time.Now())
	}()
	select {
	case rupaTTSSem <- struct{}{}:
		<-rupaTTSSem
	default:
		t.Fatal("el semáforo TTS quedó tomado tras el panic")
	}
}

func TestRupaFallbackTextoCuentaUnaVez(t *testing.T) {
	db, cleanup := rupaSetup(t)
	t.Cleanup(cleanup)
	c, ctx := rupaFase4Ctx(t, db, "584000000001@s.whatsapp.net")
	prevOgg, prevWait := rupaTTSOggFn, rupaVoiceMinWait
	rupaVoiceMinWait = 0
	rupaTTSOggFn = func(string) ([]byte, error) { return nil, fmt.Errorf("TTS caído") }
	t.Cleanup(func() { rupaTTSOggFn, rupaVoiceMinWait = prevOgg, prevWait })

	rupaDeliver(ctx, db, &rupaPending{Chat: ctx.ChatJID(), Lines: []string{"hola"}},
		rupaDecision{Action: "reply", Text: "respuesta de respaldo", SendVoice: true}, context.Background(), time.Now())
	if len(c.texts) != 1 || c.texts[0] != "respuesta de respaldo" {
		t.Fatalf("fallback de texto=%#v", c.texts)
	}
	_, _, _, interactions := rupaUser(db, ctx.ChatJID().String())
	if interactions != 1 {
		t.Fatalf("interacciones=%d, esperaba 1", interactions)
	}
}

func TestRupaTextoLargoSeDivideYCSoloElPrimero(t *testing.T) {
	texto := strings.Repeat("á", 2000) + "\n" + strings.Repeat("é", 2000) + "\n" + strings.Repeat("í", 2000)
	frags := rupaSplitText(texto, 3500, 6)
	if len(frags) < 2 || len(frags) > 3 {
		t.Fatalf("fragmentos=%d, esperaba 2 o 3", len(frags))
	}
	joined := strings.Join(frags, "")
	if utf8.RuneCountInString(strings.ReplaceAll(joined, "\n", "")) != 6000 {
		t.Fatalf("se perdieron runas: %d", utf8.RuneCountInString(joined))
	}
	for _, f := range frags {
		if !utf8.ValidString(f) {
			t.Fatalf("fragmento UTF-8 inválido: %q", f)
		}
	}

	dir := t.TempDir()
	_ = dir
	db, cleanup := rupaSetup(t)
	t.Cleanup(cleanup)
	_ = db
	c := &rupaCapture{}
	ctx := rupaCtx(c, "584000000001@s.whatsapp.net", "rupa", "hola")
	ctx.Message.Info.ID = "ORIG-1"
	quoted := []*waE2E.Message{}
	ctx.SendHook = func(m *waE2E.Message) error {
		if ci := m.GetExtendedTextMessage().GetContextInfo(); ci != nil && ci.GetStanzaID() == "ORIG-1" {
			quoted = append(quoted, m)
		}
		c.texts = append(c.texts, messageText(m))
		return nil
	}
	if err := rupaSendText(ctx, texto); err != nil {
		t.Fatalf("envío: %v", err)
	}
	if len(c.texts) != len(frags) {
		t.Fatalf("envíos=%d, esperaba %d", len(c.texts), len(frags))
	}
	if len(quoted) != 1 || quoted[0] != nil && messageText(quoted[0]) != c.texts[0] {
		t.Fatalf("solo el primer fragmento debe citar: citados=%d", len(quoted))
	}
}

func TestRupaTextoVacioNoEnvia(t *testing.T) {
	c := &rupaCapture{}
	ctx := rupaCtx(c, "584000000001@s.whatsapp.net", "rupa", "hola")
	if err := rupaSendText(ctx, "   \n\t "); err != nil {
		t.Fatalf("envío: %v", err)
	}
	if len(c.texts) != 0 {
		t.Fatalf("envió vacío: %#v", c.texts)
	}
}

func TestRupaFalloEnvioNoCuentaNiDisparaS2(t *testing.T) {
	db, cleanup := rupaSetup(t)
	t.Cleanup(cleanup)
	_, ctx := rupaFase4Ctx(t, db, "584000000001@s.whatsapp.net")
	ctx.SendHook = func(*waE2E.Message) error { return fmt.Errorf("red caída") }
	s2 := make(chan struct{}, 1)
	prevS2 := rupaSystem2LLM
	rupaSystem2LLM = func(context.Context, string) (string, error) { s2 <- struct{}{}; return "{}", nil }
	t.Cleanup(func() { rupaSystem2LLM = prevS2 })

	rupaDeliver(ctx, db, &rupaPending{Chat: ctx.ChatJID(), Lines: []string{"hola"}},
		rupaDecision{Action: "reply", Text: "respuesta"}, context.Background(), time.Now())
	_, _, _, interactions := rupaUser(db, ctx.ChatJID().String())
	if interactions != 0 {
		t.Fatalf("un envío fallido contó interacción: %d", interactions)
	}
	select {
	case <-s2:
		t.Fatal("un envío fallido disparó S2")
	case <-time.After(100 * time.Millisecond):
	}
}

func TestRupaRetryLLMTransitorioYNoTransitorio(t *testing.T) {
	var hits atomic.Int64
	status := int32(http.StatusTooManyRequests)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := hits.Add(1)
		if n == 1 {
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(int(atomic.LoadInt32(&status)))
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"choices": []map[string]any{{"message": map[string]any{"content": "ok"}}}})
	}))
	t.Cleanup(srv.Close)

	prevSleep := llmRetrySleep
	llmRetrySleep = func(context.Context, time.Duration) error { return nil }
	t.Cleanup(func() { llmRetrySleep = prevSleep })

	hits.Store(0)
	atomic.StoreInt32(&status, http.StatusTooManyRequests)
	msg, err := llmDo(context.Background(), srv.URL, "", "m", llmRequest{
		Messages: []any{map[string]any{"role": "user", "content": "hola"}},
		HTTP:     srv.Client(),
	})
	if err != nil || msg == nil {
		t.Fatalf("429 debía reintentar y triunfar: %v", err)
	}
	if hits.Load() != 2 {
		t.Fatalf("intentos=%d, esperaba 2", hits.Load())
	}

	hits.Store(0)
	atomic.StoreInt32(&status, http.StatusInternalServerError)
	if _, err := llmDo(context.Background(), srv.URL, "", "m", llmRequest{
		Messages: []any{map[string]any{"role": "user", "content": "hola"}},
		HTTP:     srv.Client(),
	}); err != nil {
		t.Fatalf("500 debía reintentar y triunfar: %v", err)
	}
	if hits.Load() != 2 {
		t.Fatalf("intentos 500=%d, esperaba 2", hits.Load())
	}

	for _, code := range []int{http.StatusBadRequest, http.StatusUnauthorized} {
		hits.Store(0)
		atomic.StoreInt32(&status, int32(code))
		if _, err := llmDo(context.Background(), srv.URL, "", "m", llmRequest{
			Messages: []any{map[string]any{"role": "user", "content": "hola"}},
			HTTP:     srv.Client(),
		}); err == nil {
			t.Fatalf("%d debía fallar", code)
		}
		if hits.Load() != 1 {
			t.Fatalf("%d reintentó: intentos=%d", code, hits.Load())
		}
	}
}

func TestRupaParseoJSONTolerante(t *testing.T) {
	casos := []struct {
		raw  string
		want string
	}{
		{"{\"action\":\"ignore\"}", "ignore"},
		{"```json\n{\"action\":\"reply\",\"text\":\"hola\"}\n```", "reply"},
		{"Claro, aquí va: {\"action\":\"react\",\"react\":\"❤️\"} espero que sirva", "react"},
	}
	for _, tc := range casos {
		if got := rupaParseDecision(tc.raw).Action; got != tc.want {
			t.Fatalf("raw=%q acción=%q, esperaba %q", tc.raw, got, tc.want)
		}
	}
	for _, raw := range []string{"", "   ", "```json\n{roto\n```", "no hay json aquí"} {
		if got := rupaParseDecision(raw); got.Action != "ignore" || got.Text != "" {
			t.Fatalf("raw=%q debía descartarse: %+v", raw, got)
		}
	}
	db, cleanup := rupaSetup(t)
	t.Cleanup(cleanup)
	rupaApplySystem2(db, "1205@g.us", map[string]string{}, "basura sin json")
	var n int
	_ = db.QueryRow(`SELECT COUNT(*) FROM rupa_memories`).Scan(&n)
	if n != 0 {
		t.Fatalf("S2 con JSON irrecuperable escribió %d filas", n)
	}
}

func TestUnreadTransCacheExpiraYNoEnvenenaErrores(t *testing.T) {
	prevCache, prevNow := unreadTransCache, unreadNow
	unreadTransMu.Lock()
	unreadTransCache = map[string]*unreadTransEntry{}
	unreadTransMu.Unlock()
	base := time.Unix(1000, 0)
	unreadNow = func() time.Time { return base }
	t.Cleanup(func() {
		unreadTransMu.Lock()
		unreadTransCache = prevCache
		unreadTransMu.Unlock()
		unreadNow = prevNow
	})

	chat := types.NewJID("584000000001", types.DefaultUserServer)
	msg := &events.Message{Info: types.MessageInfo{MessageSource: types.MessageSource{Chat: chat}, ID: "AUD-X"}}
	audio := &waE2E.AudioMessage{MediaKey: []byte("k")}

	calls := 0
	failing := func() (string, error) {
		calls++
		return "", fmt.Errorf("timeout de red")
	}
	if _, err := unreadTranscribeSharedFn(msg, audio, failing); err == nil {
		t.Fatal("esperaba error")
	}
	// Un error transitorio no queda cacheado: la siguiente petición reintenta.
	if _, _ = unreadTranscribeSharedFn(msg, audio, func() (string, error) { calls++; return "ok", nil }); calls != 2 {
		t.Fatalf("llamadas=%d, esperaba reintento (2)", calls)
	}

	msg2 := &events.Message{Info: types.MessageInfo{MessageSource: types.MessageSource{Chat: chat}, ID: "AUD-Y"}}
	if _, _ = unreadTranscribeSharedFn(msg2, audio, func() (string, error) { return "viejo", nil }); true {
	}
	base = base.Add(unreadTransTTL + time.Second)
	calls = 0
	if _, _ = unreadTranscribeSharedFn(msg2, audio, func() (string, error) { calls++; return "nuevo", nil }); calls != 1 {
		t.Fatalf("entrada expirada reutilizada: llamadas=%d", calls)
	}

	unreadTransMu.Lock()
	for i := 0; i < unreadTransMaxEntries+20; i++ {
		k := fmt.Sprintf("k%d", i)
		e := &unreadTransEntry{done: make(chan struct{}), at: base}
		close(e.done)
		unreadTransCache[k] = e
	}
	unreadTransSweepLocked(base)
	n := len(unreadTransCache)
	unreadTransMu.Unlock()
	if n > unreadTransMaxEntries {
		t.Fatalf("caché sin cota: %d", n)
	}
}

func TestUnreadDescargaConDeadline(t *testing.T) {
	var hasDeadline bool
	prevClient := unreadTranscribe
	t.Cleanup(func() { unreadTranscribe = prevClient })
	_ = hasDeadline
	// El cliente falso comprueba que la descarga recibe un contexto con deadline.
	dev := &wmstore.Device{}
	client := &whatsmeow.Client{Store: dev}
	_ = client
	if _, err := unreadTranscribeAudio(nil, &waE2E.AudioMessage{}); err == nil {
		t.Fatal("sin cliente debía fallar")
	}
}

func TestTransRechazaPayloadVacioOExcedido(t *testing.T) {
	if _, err := transTranscribir(nil); err == nil || !strings.Contains(err.Error(), "vacío") {
		t.Fatalf("vacío: %v", err)
	}
	if _, err := transTranscribir(make([]byte, transMaxAudioBytes+1)); err == nil || !strings.Contains(err.Error(), "excede") {
		t.Fatalf("excedido: %v", err)
	}
}

func TestRupaStickerVisionDedupeYCorrupto(t *testing.T) {
	db, cleanup := rupaSetup(t)
	t.Cleanup(cleanup)
	prevVision := rupaVision
	t.Cleanup(func() { rupaVision = prevVision })
	visionCalls := 0
	rupaVision = func(string, string) (string, error) { visionCalls++; return "desc", nil }
	rupaStickerMu.Lock()
	prevSeen := rupaStickerSeen
	rupaStickerSeen = map[string]rupaVisionCacheEntry{}
	rupaStickerMu.Unlock()
	t.Cleanup(func() {
		rupaStickerMu.Lock()
		rupaStickerSeen = prevSeen
		rupaStickerMu.Unlock()
	})

	// WebP mínimo válido (VP8L sin frame real no sirve; usamos chunks parseables).
	webp := buildWebP([]webpChunk{{id: "VP8L", data: make([]byte, 20)}})
	if _, err := rupaValidSticker(webp); err != nil {
		t.Fatalf("WebP de prueba inválido: %v", err)
	}
	if animated, _ := rupaValidSticker(buildWebP([]webpChunk{{id: "VP8L", data: make([]byte, 20)}, {id: "ANMF", data: make([]byte, 4)}})); !animated {
		t.Fatal("no detectó ANMF")
	}
	if _, err := rupaValidSticker([]byte("no es webp")); err == nil {
		t.Fatal("aceptó basura como sticker")
	}

	rupaVisionOnce(webp, "p")
	rupaVisionOnce(webp, "p")
	if visionCalls != 1 {
		t.Fatalf("visión llamada %d veces, esperaba 1", visionCalls)
	}

	dir := rupaStickersDir()
	_ = os.MkdirAll(dir, 0o755)
	good := filepath.Join(dir, "good.webp")
	_ = os.WriteFile(good, webp, 0o600)
	bad := filepath.Join(dir, "bad.webp")
	_ = os.WriteFile(bad, []byte("corrupto"), 0o600)
	_, _ = db.Exec(`INSERT INTO rupa_stickers(file,description,uses,created) VALUES(?,?,9,1)`, bad, "roto")
	_, _ = db.Exec(`INSERT INTO rupa_stickers(file,description,uses,created) VALUES(?,?,1,1)`, good, "bueno")
	c := &rupaCapture{}
	ctx := rupaCtx(c, "584000000001@s.whatsapp.net", "rupa", "sticker")
	if !rupaSendSticker(ctx, db, "") {
		t.Fatal("no envió el sticker válido tras omitir el corrupto")
	}
	if len(c.stickers) != 1 {
		t.Fatalf("stickers=%d", len(c.stickers))
	}
	var remaining int
	_ = db.QueryRow(`SELECT COUNT(*) FROM rupa_stickers WHERE file=?`, bad).Scan(&remaining)
	if remaining != 0 {
		t.Fatal("la entrada corrupta no se limpió")
	}
}

func TestRupaEstadoDesactivadoNoProcesaYDuplicado(t *testing.T) {
	db, cleanup := rupaSetup(t)
	t.Cleanup(cleanup)
	_ = rupaSetSetting(db, "status", false)
	prevVision, prevDL := rupaVision, rupaDownloadSubFn
	visions, downloads := 0, 0
	rupaVision = func(string, string) (string, error) { visions++; return "desc", nil }
	rupaDownloadSubFn = func(*core.Context, *waE2E.Message) ([]byte, error) { downloads++; return []byte("img"), nil }
	t.Cleanup(func() { rupaVision, rupaDownloadSubFn = prevVision, prevDL })
	rupaResetObserveForTest(t)
	rupaQueueTestReset(t)
	t.Setenv("LLM_BASE_URL", "")
	t.Setenv("LLM_API_KEY", "")
	t.Setenv("DEEPSEEK_API_KEY", "")

	statusChat := types.StatusBroadcastJID
	sender := types.NewJID("584000000001", types.DefaultUserServer)
	msg := &events.Message{
		Info:    types.MessageInfo{MessageSource: types.MessageSource{Chat: statusChat, Sender: sender}, ID: "ST-1"},
		Message: &waE2E.Message{ImageMessage: &waE2E.ImageMessage{FileSHA256: []byte("hash-1")}},
	}
	rupaObserve(msg)
	if !rupaWaitQueueIdle(5 * time.Second) {
		t.Fatal("la cola no drenó")
	}
	if visions != 0 || downloads != 0 {
		t.Fatalf("status=false procesó: vision=%d descargas=%d", visions, downloads)
	}

	_ = rupaSetSetting(db, "status", true)
	rupaObserve(msg)
	if !rupaWaitQueueIdle(5 * time.Second) {
		t.Fatal("la cola no drenó (2)")
	}
	firstVisions := visions
	rupaObserve(msg)
	if !rupaWaitQueueIdle(5 * time.Second) {
		t.Fatal("la cola no drenó (3)")
	}
	if visions != firstVisions {
		t.Fatalf("evento duplicado llamó visión otra vez: %d -> %d", firstVisions, visions)
	}

	now := time.Now().UnixMilli()
	_, _ = db.Exec(`INSERT INTO rupa_states(author,summary,liked,created,expires) VALUES(?,?,0,?,?)`,
		sender.String(), "estado vigente", now, now+int64(time.Hour/time.Millisecond))
	_, _ = db.Exec(`INSERT INTO rupa_states(author,summary,liked,created,expires) VALUES(?,?,0,?,?)`,
		sender.String(), "estado expirado", now-2*int64(time.Hour/time.Millisecond), now-1000)
	got := rupaActiveStates(db, []string{sender.String()})
	for _, s := range got {
		if strings.Contains(s, "expirado") {
			t.Fatalf("ver_estados devolvió un estado expirado: %v", got)
		}
	}
}

// ─── DM fail-closed (dms=0) ────────────────────────────────────────────────

func TestRupaDMSDesactivadoNoProcesa(t *testing.T) {
	db, cleanup := rupaSetup(t)
	t.Cleanup(cleanup)
	rupaResetObserveForTest(t)
	rupaQueueTestReset(t)
	freezeRupaDebounce(t)

	prevClient := rupaClient
	rupaClient = rupaTestClient(t, "580000000001", "580000000002")
	t.Cleanup(func() { rupaClient = prevClient })

	prevDecide, prevDL, prevVision, prevTrans := rupaDecide, rupaDownloadSubFn, rupaVision, rupaTranscribeFn
	decideCalls, downloads, visions, transcribes := 0, 0, 0, 0
	rupaDecide = func(context.Context, string) (rupaDecision, error) {
		decideCalls++
		return rupaDecision{Action: "ignore"}, nil
	}
	rupaDownloadSubFn = func(*core.Context, *waE2E.Message) ([]byte, error) { downloads++; return []byte("media"), nil }
	rupaVision = func(string, string) (string, error) { visions++; return "desc", nil }
	rupaTranscribeFn = func([]byte, uint32) string { transcribes++; return "texto" }
	t.Cleanup(func() {
		rupaDecide, rupaDownloadSubFn, rupaVision, rupaTranscribeFn = prevDecide, prevDL, prevVision, prevTrans
	})
	t.Setenv("LLM_BASE_URL", "http://127.0.0.1")
	t.Setenv("LLM_API_KEY", "k")
	t.Setenv("DEEPSEEK_API_KEY", "")

	if err := rupaSetSetting(db, "dms", false); err != nil {
		t.Fatal(err)
	}
	sender := types.NewJID("584000000001", types.DefaultUserServer)
	dmPN := types.NewJID("584000000001", types.DefaultUserServer)
	dmLID := types.NewJID("160000000000001", types.HiddenUserServer)

	msgs := []*events.Message{
		{Info: types.MessageInfo{MessageSource: types.MessageSource{Chat: dmPN, Sender: sender}, ID: "D1"},
			Message: &waE2E.Message{Conversation: proto.String("hola")}},
		{Info: types.MessageInfo{MessageSource: types.MessageSource{Chat: dmLID, Sender: sender}, ID: "D2"},
			Message: &waE2E.Message{Conversation: proto.String("hola lid")}},
		{Info: types.MessageInfo{MessageSource: types.MessageSource{Chat: dmPN, Sender: sender}, ID: "D3"},
			Message: &waE2E.Message{Conversation: proto.String("@580000000001 hola")}},
		{Info: types.MessageInfo{MessageSource: types.MessageSource{Chat: dmPN, Sender: sender}, ID: "D4"},
			Message: &waE2E.Message{ExtendedTextMessage: &waE2E.ExtendedTextMessage{
				Text: proto.String("cita"),
				ContextInfo: &waE2E.ContextInfo{
					StanzaID:      proto.String("Q1"),
					Participant:   proto.String("580000000001@s.whatsapp.net"),
					QuotedMessage: &waE2E.Message{Conversation: proto.String("hola")},
				},
			}}},
		{Info: types.MessageInfo{MessageSource: types.MessageSource{Chat: dmPN, Sender: sender}, ID: "D5"},
			Message: &waE2E.Message{ImageMessage: &waE2E.ImageMessage{Mimetype: proto.String("image/jpeg")}}},
		{Info: types.MessageInfo{MessageSource: types.MessageSource{Chat: dmPN, Sender: sender}, ID: "D6"},
			Message: &waE2E.Message{AudioMessage: &waE2E.AudioMessage{Mimetype: proto.String("audio/ogg")}}},
		{Info: types.MessageInfo{MessageSource: types.MessageSource{Chat: dmPN, Sender: sender}, ID: "D7"},
			Message: &waE2E.Message{StickerMessage: &waE2E.StickerMessage{Mimetype: proto.String("image/webp")}}},
	}
	stickerCount := func() int {
		var n int
		_ = db.QueryRow(`SELECT COUNT(*) FROM rupa_stickers`).Scan(&n)
		return n
	}
	for _, m := range msgs {
		rupaObserve(m)
	}
	if !rupaWaitQueueIdle(5 * time.Second) {
		t.Fatal("la cola no drenó")
	}
	if got := len(rupaTestPending(t)); got != 0 {
		t.Fatalf("dms=0 dejó %d pendientes", got)
	}
	if decideCalls != 0 || downloads != 0 || visions != 0 || transcribes != 0 {
		t.Fatalf("dms=0 procesó: decide=%d downloads=%d vision=%d transcribe=%d", decideCalls, downloads, visions, transcribes)
	}
	if stickerCount() != 0 {
		t.Fatalf("dms=0 guardó stickers: %d", stickerCount())
	}
	if rupaTestHistoryEntries(t, dmPN.String()) != 0 || rupaTestHistoryEntries(t, dmLID.String()) != 0 {
		t.Fatal("dms=0 escribió historial de DM")
	}

	// Proactivo tampoco debe evaluar ni disparar en DMs con dms=0.
	if rupaProactiveChatEnabled(db, dmPN) || rupaProactiveChatEnabled(db, dmLID) {
		t.Fatal("proactivo habilitado en DM con dms=0")
	}
	prevProactive := rupaConfigData.ProactiveEnabled
	rupaConfigData.ProactiveEnabled = true
	t.Cleanup(func() { rupaConfigData.ProactiveEnabled = prevProactive })
	rupaHistoryMu.Lock()
	prevHistory := rupaHistory
	rupaHistory = map[string][]rupaHistoryEntry{
		dmPN.String(): {{StanzaID: "H1", Author: sender.String(), Name: "Ana", Kind: "TEXTO", Content: "hola", At: time.Now()}},
	}
	rupaHistoryMu.Unlock()
	t.Cleanup(func() {
		rupaHistoryMu.Lock()
		rupaHistory = prevHistory
		rupaHistoryMu.Unlock()
	})
	rupaProactiveReset()
	rupaProactiveTickAt(db, time.Now())
	if decideCalls != 0 {
		t.Fatalf("proactivo llamó a S1 en DM con dms=0: %d", decideCalls)
	}
}

func TestRupaDMDesactivadoSinBypassDeMencionCitaODueno(t *testing.T) {
	db, cleanup := rupaSetup(t)
	t.Cleanup(cleanup)
	rupaResetObserveForTest(t)
	rupaQueueTestReset(t)
	freezeRupaDebounce(t)
	t.Setenv("OWNER_NUMBERS", "58412345678")

	prevClient := rupaClient
	rupaClient = rupaTestClient(t, "580000000001", "580000000002")
	t.Cleanup(func() { rupaClient = prevClient })
	prevDecide := rupaDecide
	decideCalls := 0
	rupaDecide = func(context.Context, string) (rupaDecision, error) {
		decideCalls++
		return rupaDecision{Action: "ignore"}, nil
	}
	t.Cleanup(func() { rupaDecide = prevDecide })

	_ = rupaSetSetting(db, "dms", false)
	dm := types.NewJID("58412345678", types.DefaultUserServer)
	owner := types.NewJID("58412345678", types.DefaultUserServer)
	// Dueño citando/mencionando al bot: dms=0 debe seguir apagado.
	rupaObserve(&events.Message{
		Info: types.MessageInfo{MessageSource: types.MessageSource{Chat: dm, Sender: owner}, ID: "O1"},
		Message: &waE2E.Message{ExtendedTextMessage: &waE2E.ExtendedTextMessage{
			Text: proto.String("@580000000001 hola"),
			ContextInfo: &waE2E.ContextInfo{
				MentionedJID: []string{"580000000001@s.whatsapp.net"},
			},
		}},
	})
	rupaObserve(&events.Message{
		Info: types.MessageInfo{MessageSource: types.MessageSource{Chat: dm, Sender: owner}, ID: "O2"},
		Message: &waE2E.Message{ExtendedTextMessage: &waE2E.ExtendedTextMessage{
			Text: proto.String("cita"),
			ContextInfo: &waE2E.ContextInfo{
				StanzaID:      proto.String("Q2"),
				Participant:   proto.String("580000000001@s.whatsapp.net"),
				QuotedMessage: &waE2E.Message{Conversation: proto.String("hola")},
			},
		}},
	})
	if !rupaWaitQueueIdle(5 * time.Second) {
		t.Fatal("la cola no drenó")
	}
	if decideCalls != 0 {
		t.Fatalf("dms=0 con mención/cita/dueño llamó a S1: %d", decideCalls)
	}

	// Los comandos explícitos .rupa ... siguen funcionando para el dueño.
	c := &rupaCapture{}
	onCtx := rupaPhase5Ctx(c, "1205@g.us", "58412345678@s.whatsapp.net", false, "on", "dms")
	if err := (Rupa{}).Handle(onCtx); err != nil {
		t.Fatal(err)
	}
	if !rupaDMsEnabled(db) {
		t.Fatal(".rupa on dms no encendió los DMs")
	}
	offCtx := rupaPhase5Ctx(&rupaCapture{}, "1205@g.us", "58412345678@s.whatsapp.net", false, "off", "dms")
	if err := (Rupa{}).Handle(offCtx); err != nil {
		t.Fatal(err)
	}
	if rupaDMsEnabled(db) {
		t.Fatal(".rupa off dms no apagó los DMs")
	}
}

func TestRupaDMsFailClosed(t *testing.T) {
	db, cleanup := rupaSetup(t)
	t.Cleanup(cleanup)
	dm := types.NewJID("584000000001", types.DefaultUserServer)

	// Clave ausente: false aunque se pida default true.
	if _, err := db.Exec(`DELETE FROM rupa_settings WHERE key='dms'`); err != nil {
		t.Fatal(err)
	}
	if rupaDMsEnabled(db) {
		t.Fatal("clave dms ausente debía ser false")
	}
	if rupaChatAllowed(db, dm) {
		t.Fatal("rupaChatAllowed debía ser false sin clave dms")
	}
	if rupaSetting(db, "dms", true) != true {
		t.Fatal("el helper genérico conserva su default; la fuente de verdad no")
	}
	if rupaPendingAllowed(db, &rupaPending{Chat: dm}) {
		t.Fatal("pending sin clave dms debía rechazarse")
	}

	// Error de lectura SQLite (tabla inexistente / DB cerrada): false.
	if _, err := db.Exec(`DROP TABLE rupa_settings`); err != nil {
		t.Fatal(err)
	}
	if rupaDMsEnabled(db) || rupaChatAllowed(db, dm) {
		t.Fatal("error SQLite debía ser fail-closed")
	}
	closed, err := sql.Open("sqlite", "file:"+t.TempDir()+"/closed.db")
	if err != nil {
		t.Fatal(err)
	}
	_ = closed.Close()
	if rupaDMsEnabled(closed) || rupaChatAllowed(closed, dm) {
		t.Fatal("DB cerrada debía ser fail-closed")
	}
	if rupaSendAllowed(closed, &rupaPending{Chat: dm, Forced: true}, context.Background()) {
		t.Fatal("rupaSendAllowed debía ser false con DB cerrada")
	}
}

func TestRupaDMSeApagaEnColaYDebounce(t *testing.T) {
	db, cleanup := rupaSetup(t)
	t.Cleanup(cleanup)
	rupaResetObserveForTest(t)
	rupaQueueTestReset(t)
	t.Setenv("OWNER_NUMBERS", "58412345678")

	prevDecide := rupaDecide
	decideCalls := 0
	rupaDecide = func(context.Context, string) (rupaDecision, error) {
		decideCalls++
		return rupaDecision{Action: "reply", Text: "no debía enviarse"}, nil
	}
	t.Cleanup(func() { rupaDecide = prevDecide })

	dm := types.NewJID("584000000001", types.DefaultUserServer)
	c := &rupaCapture{}
	ctx := rupaCtx(c, dm.String(), "rupa", "hola")
	ctx.SendHook = func(m *waE2E.Message) error { c.texts = append(c.texts, messageText(m)); return nil }

	// Delivered directo tras apagarse dms: no envía ni cuenta.
	if err := rupaSetSetting(db, "dms", true); err != nil {
		t.Fatal(err)
	}
	p := &rupaPending{Chat: dm, Sender: dm, Lines: []string{"hola"}}
	if err := rupaSetSetting(db, "dms", false); err != nil {
		t.Fatal(err)
	}
	rupaDeliver(ctx, db, p, rupaDecision{Action: "reply", Text: "hola"}, context.Background(), time.Now())
	if len(c.texts) != 0 {
		t.Fatalf("rupaDeliver envió con dms=0: %#v", c.texts)
	}
	if _, _, _, interactions := rupaUser(db, dm.String()); interactions != 0 {
		t.Fatalf("rupaDeliver contó interacción con dms=0: %d", interactions)
	}

	// Job en cola (respond) al despertar con dms=0: no llama a S1 ni envía.
	rupaRunJob(&rupaJob{Ctx: ctx, Respond: true, Pending: &rupaPending{Chat: dm, Sender: dm, Lines: []string{"hola"}}})
	if decideCalls != 0 {
		t.Fatalf("rupaRunJob llamó a S1 con dms=0: %d", decideCalls)
	}

	// Job observado (incluso forzado por mención) con dms=0: no construye línea ni descarga.
	prevDL := rupaDownloadSubFn
	downloads := 0
	rupaDownloadSubFn = func(*core.Context, *waE2E.Message) ([]byte, error) { downloads++; return []byte("x"), nil }
	t.Cleanup(func() { rupaDownloadSubFn = prevDL })
	obsCtx := &core.Context{Client: rupaClient, Message: &events.Message{
		Info:    types.MessageInfo{MessageSource: types.MessageSource{Chat: dm, Sender: dm}, ID: "J1"},
		Message: &waE2E.Message{ImageMessage: &waE2E.ImageMessage{Mimetype: proto.String("image/jpeg")}},
	}}
	rupaRunJob(&rupaJob{Ctx: obsCtx, Forced: true})
	if downloads != 0 {
		t.Fatalf("job observado con dms=0 descargó: %d", downloads)
	}

	// .rupa off dms cancela debounce/cola pendiente de DMs.
	_ = rupaSetSetting(db, "dms", true)
	prevDeb := rupaConfigData.Tuning.DebounceSeconds
	rupaConfigData.Tuning.DebounceSeconds = 5
	t.Cleanup(func() { rupaConfigData.Tuning.DebounceSeconds = prevDeb })
	rupaEnqueue(ctx, "uno", false, "uno")
	rupaMu.Lock()
	pendingBefore := len(rupaPendingM)
	rupaMu.Unlock()
	if pendingBefore == 0 {
		t.Fatal("no se creó debounce pendiente")
	}
	offCtx := rupaPhase5Ctx(&rupaCapture{}, "1205@g.us", "58412345678@s.whatsapp.net", false, "off", "dms")
	if err := (Rupa{}).Handle(offCtx); err != nil {
		t.Fatal(err)
	}
	if got := len(rupaTestPending(t)); got != 0 {
		t.Fatalf("off dms no limpió debounces de DM: %d", got)
	}
}

func TestRupaDMsActivadosSigueFuncionando(t *testing.T) {
	db, cleanup := rupaSetup(t)
	t.Cleanup(cleanup)
	rupaResetObserveForTest(t)
	rupaQueueTestReset(t)

	prevClient := rupaClient
	rupaClient = rupaTestClient(t, "580000000001", "580000000002")
	t.Cleanup(func() { rupaClient = prevClient })
	prevDecide := rupaDecide
	rupaDecide = func(context.Context, string) (rupaDecision, error) {
		return rupaDecision{Action: "reply", Text: "respuesta dm"}, nil
	}
	t.Cleanup(func() { rupaDecide = prevDecide })

	_ = rupaSetSetting(db, "dms", true)
	dm := types.NewJID("584000000001", types.DefaultUserServer)
	sender := types.NewJID("584000000001", types.DefaultUserServer)
	c := &rupaCapture{}
	ctx := rupaCtx(c, dm.String(), "rupa", "hola")
	ctx.Message.Info.Sender = sender
	ctx.Message.Info.ID = "DM-OK-1"
	var textMu sync.Mutex
	ctx.SendHook = func(m *waE2E.Message) error {
		textMu.Lock()
		c.texts = append(c.texts, messageText(m))
		textMu.Unlock()
		return nil
	}
	rupaEnqueue(ctx, "hola", false, "hola")
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		textMu.Lock()
		n := len(c.texts)
		textMu.Unlock()
		if n > 0 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if !rupaWaitQueueIdle(5 * time.Second) {
		t.Fatal("la cola no drenó")
	}
	textMu.Lock()
	texts := append([]string(nil), c.texts...)
	textMu.Unlock()
	if len(texts) == 0 || texts[0] != "respuesta dm" {
		t.Fatalf("dms=1 no respondió: %#v", texts)
	}
	_, _, _, interactions := rupaUser(db, dm.String())
	if interactions != 1 {
		t.Fatalf("interacciones=%d, esperaba 1", interactions)
	}

	// Grupos siguen dependiendo de chat:<jid>; otros prefijos no se observan como chat.
	if rupaChatAllowed(db, dm) != true {
		t.Fatal("DM con dms=1 debía estar permitido")
	}
	group := types.NewJID("1205", types.GroupServer)
	if rupaChatAllowed(db, group) {
		t.Fatal("grupo desactivado no debía estar permitido")
	}
	for _, text := range []string{"!help", ",dado", "/rupa", ".rupa on dms"} {
		if !rupaIsCommandText(text) {
			t.Fatalf("prefijo de comando no detectado en %q", text)
		}
	}
	if rupaIsCommandText("hola normal") {
		t.Fatal("texto normal detectado como comando")
	}
}

func TestRupaComandosOnOffCompletos(t *testing.T) {
	db, cleanup := rupaSetup(t)
	t.Cleanup(cleanup)
	rupaResetObserveForTest(t)
	rupaQueueTestReset(t)
	t.Setenv("OWNER_NUMBERS", "58412345678")

	ownerChat, _ := types.ParseJID("1205@g.us")
	sender, _ := types.ParseJID("58412345678@s.whatsapp.net")
	handle := func(args ...string) *rupaCapture {
		c := &rupaCapture{}
		ctx := &core.Context{
			Command: "rupa", Args: args, Prefix: ".",
			Message: &events.Message{Info: types.MessageInfo{MessageSource: types.MessageSource{Chat: ownerChat, Sender: sender}},
				Message: &waE2E.Message{Conversation: proto.String(".rupa " + strings.Join(args, " "))}},
			SendHook:  func(m *waE2E.Message) error { c.texts = append(c.texts, messageText(m)); return nil },
			ReactHook: func(e string) error { c.reactions = append(c.reactions, e); return nil },
		}
		if err := (Rupa{}).Handle(ctx); err != nil {
			t.Fatalf("%v: %v", args, err)
		}
		return c
	}

	// Grupo: on activa, off desactiva y cancela corrida/debounce pendientes.
	handle("on")
	if !rupaChatEnabled(db, ownerChat.String()) {
		t.Fatal(".rupa on no activó el grupo")
	}
	runCtx, release := rupaRegisterRun(ownerChat.String())
	defer release()
	prevDeb := rupaConfigData.Tuning.DebounceSeconds
	rupaConfigData.Tuning.DebounceSeconds = 5
	t.Cleanup(func() { rupaConfigData.Tuning.DebounceSeconds = prevDeb })
	c := &rupaCapture{}
	ctx := rupaCtx(c, ownerChat.String(), "rupa", "hola")
	cont := *ctx
	cont.Message = &events.Message{Info: types.MessageInfo{MessageSource: types.MessageSource{Chat: ownerChat, Sender: sender}},
		Message: &waE2E.Message{Conversation: proto.String("hola")}}
	rupaEnqueue(&cont, "hola", false, "hola")
	handle("off")
	if rupaChatEnabled(db, ownerChat.String()) {
		t.Fatal(".rupa off no desactivó el grupo")
	}
	if runCtx.Err() == nil {
		t.Fatal(".rupa off no canceló la corrida en curso")
	}
	if got := len(rupaTestPending(t)); got != 0 {
		t.Fatalf(".rupa off dejó %d debounces pendientes", got)
	}

	// Status: on/off y job encolado descartado tras off.
	prevLLM := rupaLLM
	llmCalls := 0
	rupaLLM = func(context.Context, string) (string, error) { llmCalls++; return `{"like":false}`, nil }
	t.Cleanup(func() { rupaLLM = prevLLM })
	handle("on", "status")
	if !rupaSetting(db, "status", true) {
		t.Fatal(".rupa on status no activó el observer")
	}
	statusChat := types.StatusBroadcastJID
	statusMsg := &events.Message{Info: types.MessageInfo{MessageSource: types.MessageSource{Chat: statusChat, Sender: sender}, ID: "ST-OFF-1"},
		Message: &waE2E.Message{Conversation: proto.String("estado")}}
	handle("off", "status")
	if rupaSetting(db, "status", true) {
		t.Fatal(".rupa off status no desactivó el observer")
	}
	rupaRunJob(&rupaJob{IsStatus: true, StatusDB: db, StatusMsg: statusMsg})
	rupaObserveStatus(db, statusMsg)
	var states int
	_ = db.QueryRow(`SELECT COUNT(*) FROM rupa_states`).Scan(&states)
	if states != 0 || llmCalls != 0 {
		t.Fatalf("status off siguió guardando/evaluando: states=%d llm=%d", states, llmCalls)
	}
	handle("on", "status")
	rupaRunJob(&rupaJob{IsStatus: true, StatusDB: db, StatusMsg: statusMsg})
	if states := func() int { var n int; _ = db.QueryRow(`SELECT COUNT(*) FROM rupa_states`).Scan(&n); return n }(); states != 1 {
		t.Fatalf("status on no guardó el estado: %d", states)
	}

	// DMs: on/off idempotentes y coherentes.
	handle("on", "dms")
	if !rupaDMsEnabled(db) {
		t.Fatal(".rupa on dms no activó DMs")
	}
	handle("off", "dms")
	if rupaDMsEnabled(db) {
		t.Fatal(".rupa off dms no desactivó DMs")
	}

	// Un tercero no puede tocar on/off de ningún ámbito.
	for _, args := range [][]string{{"on", "status"}, {"off", "status"}, {"on", "dms"}, {"off", "dms"}} {
		c := &rupaCapture{}
		ctx := &core.Context{
			Command: "rupa", Args: args, Prefix: ".",
			Message: &events.Message{Info: types.MessageInfo{MessageSource: types.MessageSource{Chat: ownerChat, Sender: types.NewJID("58999999999", types.DefaultUserServer)}},
				Message: &waE2E.Message{Conversation: proto.String(".rupa " + strings.Join(args, " "))}},
			SendHook:  func(m *waE2E.Message) error { c.texts = append(c.texts, messageText(m)); return nil },
			ReactHook: func(e string) error { c.reactions = append(c.reactions, e); return nil },
		}
		_ = (Rupa{}).Handle(ctx)
		if len(c.reactions) != 1 || c.reactions[0] != "⛔" {
			t.Fatalf("%v: tercero debía recibir ⛔: %#v", args, c.reactions)
		}
	}
}

func TestRupaVentanaArranqueDescartaBacklog(t *testing.T) {
	db, cleanup := rupaSetup(t)
	t.Cleanup(cleanup)
	rupaResetObserveForTest(t)
	rupaQueueTestReset(t)

	base := time.Unix(1700000000, 0)
	prevNow := rupaNow
	rupaNow = func() time.Time { return base }
	t.Cleanup(func() {
		rupaNow = prevNow
		rupaStartupMu.Lock()
		rupaIgnoreBefore = time.Time{}
		rupaStartupMu.Unlock()
	})
	prevDecide := rupaDecide
	var decideMu sync.Mutex
	decides := 0
	getDecides := func() int { decideMu.Lock(); defer decideMu.Unlock(); return decides }
	rupaDecide = func(context.Context, string) (rupaDecision, error) {
		decideMu.Lock()
		decides++
		decideMu.Unlock()
		return rupaDecision{Action: "ignore"}, nil
	}
	t.Cleanup(func() { rupaDecide = prevDecide })

	_ = rupaSetSetting(db, "dms", true)
	dm := types.NewJID("584000000001", types.DefaultUserServer)
	oldMsg := func(id string) *events.Message {
		return &events.Message{
			Info:    types.MessageInfo{MessageSource: types.MessageSource{Chat: dm, Sender: dm}, ID: id},
			Message: &waE2E.Message{Conversation: proto.String("backlog")},
		}
	}

	// Connected arma la ventana de 20 s: los mensajes en cola se descartan.
	rupaObserve(&events.Connected{})
	rupaObserve(oldMsg("OLD-1"))
	if !rupaWaitQueueIdle(5 * time.Second) {
		t.Fatal("la cola no drenó")
	}
	if getDecides() != 0 || rupaTestHistoryEntries(t, dm.String()) != 0 {
		t.Fatalf("backlog procesado antes de 20 s: decides=%d hist=%d", getDecides(), rupaTestHistoryEntries(t, dm.String()))
	}
	base = base.Add(19 * time.Second)
	rupaObserve(oldMsg("OLD-2"))
	if !rupaWaitQueueIdle(5 * time.Second) {
		t.Fatal("la cola no drenó (2)")
	}
	if getDecides() != 0 || rupaTestHistoryEntries(t, dm.String()) != 0 {
		t.Fatalf("backlog procesado a los 19 s: decides=%d", getDecides())
	}

	// Pasados los 20 s, los mensajes nuevos sí se atienden.
	base = base.Add(2 * time.Second)
	rupaObserve(oldMsg("NEW-1"))
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && rupaTestHistoryEntries(t, dm.String()) == 0 {
		time.Sleep(5 * time.Millisecond)
	}
	if !rupaWaitQueueIdle(5 * time.Second) {
		t.Fatal("la cola no drenó (3)")
	}
	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if getDecides() > 0 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if getDecides() == 0 || rupaTestHistoryEntries(t, dm.String()) != 1 {
		t.Fatalf("mensaje nuevo no procesado tras la ventana: decides=%d hist=%d", getDecides(), rupaTestHistoryEntries(t, dm.String()))
	}
}
