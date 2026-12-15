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
	"testing"
	"time"

	"go.mau.fi/whatsmeow/proto/waE2E"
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
	rupaPruneStart.Store(1024)
	rupaPruneStop.Store(512)
	defer func() { rupaPruneStart.Store(prevStart); rupaPruneStop.Store(prevStop) }()

	dir := rupaStickersDir()
	_ = os.MkdirAll(dir, 0o755)
	big := filepath.Join(dir, "big.webp")
	_ = os.WriteFile(big, make([]byte, 4096), 0o600)
	_, _ = db.Exec(`INSERT INTO rupa_stickers(file,description,uses,created) VALUES(?,?,0,?)`, big, "big", 1)

	total, err := rupaPrune(db, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(big); !os.IsNotExist(err) {
		t.Fatal("el sticker debía podarse")
	}
	if total > int64(rupaHardCapMB)*1024*1024 {
		t.Fatalf("total=%d", total)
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
	rupaRespond(ctx, &rupaPending{Chat: ctx.ChatJID(), Sender: ctx.SenderJID(), Lines: []string{"hola"}, RawText: "hola", Forced: true})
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
	_ = os.WriteFile(a, []byte("aaaa"), 0o600)
	_ = os.WriteFile(b, []byte("bbbb"), 0o600)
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
	_, cleanup := rupaSetup(t)
	defer cleanup()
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
	rupaAddMemory(db, jid, "g", "le gusta el café con leche", 6, nil)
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

func TestRupaStickerDeduplicaHash(t *testing.T) {
	db, cleanup := rupaSetup(t)
	defer cleanup()
	data := []byte("mismo-webp")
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
			rupaSaveSticker(db, []byte(fmt.Sprintf("sticker-%d", i)), "s")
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
}

func TestRupaSticker61Conserva60(t *testing.T) {
	db, cleanup := rupaSetup(t)
	defer cleanup()
	var first string
	for i := 0; i <= rupaGetConfig().Tuning.MaxStickers; i++ {
		rupaSaveSticker(db, []byte(fmt.Sprintf("secuencial-%d", i)), "s")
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
