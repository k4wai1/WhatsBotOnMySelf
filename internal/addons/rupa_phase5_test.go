//go:build rupa

package addons

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"

	"whatsbot-go/internal/core"
	"whatsbot-go/internal/store"
)

// rupaPhase5Ctx construye un contexto de comando con remitente controlado.
func rupaPhase5Ctx(c *rupaCapture, chat, sender string, fromMe bool, args ...string) *core.Context {
	chatJID, _ := types.ParseJID(chat)
	senderJID, _ := types.ParseJID(sender)
	msg := &events.Message{
		Info: types.MessageInfo{
			MessageSource: types.MessageSource{Chat: chatJID, Sender: senderJID},
			ID:            "P5-1",
		},
		Message: &waE2E.Message{Conversation: proto.String("rupa " + strings.Join(args, " "))},
	}
	if fromMe {
		msg.Info.MessageSource.IsFromMe = true
	}
	return &core.Context{
		Command: "rupa", Args: args, Message: msg,
		SendHook:  func(m *waE2E.Message) error { c.texts = append(c.texts, messageText(m)); return nil },
		ReactHook: func(e string) error { c.reactions = append(c.reactions, e); return nil },
	}
}

func TestRupaPermisosOwnerFase5(t *testing.T) {
	_, cleanup := rupaSetup(t)
	t.Cleanup(cleanup)
	t.Setenv("OWNER_NUMBERS", "58412345678")

	// Tercero: rechazo en stats, prune, on/off dms y dedupe.
	for _, args := range [][]string{{"stats"}, {"prune"}, {"on", "dms"}, {"dedupe"}, {"dedupe", "apply"}} {
		c := &rupaCapture{}
		_ = (Rupa{}).Handle(rupaPhase5Ctx(c, "1205@g.us", "58999999999@s.whatsapp.net", false, args...))
		if len(c.reactions) != 1 || c.reactions[0] != "⛔" {
			t.Fatalf("%v: tercero debía recibir ⛔, obtuve %#v", args, c.reactions)
		}
		if len(c.texts) != 0 {
			t.Fatalf("%v: el tercero no debe ver texto: %#v", args, c.texts)
		}
	}

	// @lid ajeno (no resoluble al dueño): también rechazado.
	prevGroup := rupaGroupInfoFn
	rupaGroupInfoFn = func(*core.Context) (*types.GroupInfo, error) {
		return &types.GroupInfo{Participants: []types.GroupParticipant{
			{LID: types.NewJID("160000000000000", types.HiddenUserServer), PhoneNumber: types.NewJID("58999999999", types.DefaultUserServer)},
		}}, nil
	}
	t.Cleanup(func() { rupaGroupInfoFn = prevGroup })
	c := &rupaCapture{}
	_ = (Rupa{}).Handle(rupaPhase5Ctx(c, "1205@g.us", "160000000000001@lid", false, "stats"))
	if len(c.reactions) != 1 || c.reactions[0] != "⛔" {
		t.Fatalf("@lid ajeno debía recibir ⛔: %#v", c.reactions)
	}

	// @lid del dueño resuelto vía GroupInfo.Participants: permitido.
	ownerLID := "160000000000000@lid"
	rupaGroupLIDMu.Lock()
	rupaGroupLIDCache = map[string]rupaGroupLIDEntry{}
	rupaGroupLIDMu.Unlock()
	t.Cleanup(func() {
		rupaGroupLIDMu.Lock()
		rupaGroupLIDCache = map[string]rupaGroupLIDEntry{}
		rupaGroupLIDMu.Unlock()
	})
	ownerChat, _ := types.ParseJID("1205@g.us")
	ownerSender, _ := types.ParseJID(ownerLID)
	c = &rupaCapture{}
	ownerCtx := rupaPhase5Ctx(c, "1205@g.us", ownerLID, false, "stats")
	ownerCtx.Message.Info.SenderAlt = types.NewJID("58412345678", types.DefaultUserServer)
	ownerCtx.Message.Info.Chat = ownerChat
	ownerCtx.Message.Info.Sender = ownerSender
	_ = (Rupa{}).Handle(ownerCtx)
	if len(c.texts) != 1 || !strings.Contains(c.texts[0], "MB") {
		t.Fatalf("@lid del dueño debía poder stats: textos=%#v reacciones=%#v", c.texts, c.reactions)
	}

	// IsFromMe: dueño aunque no haya OWNER_NUMBERS.
	t.Setenv("OWNER_NUMBERS", "")
	c = &rupaCapture{}
	_ = (Rupa{}).Handle(rupaPhase5Ctx(c, "1205@g.us", "584000000000@s.whatsapp.net", true, "stats"))
	if len(c.texts) != 1 || !strings.Contains(c.texts[0], "MB") {
		t.Fatalf("IsFromMe debía poder stats: %#v", c.texts)
	}
}

func TestRupaDedupeDryRunYApplyConBackup(t *testing.T) {
	db, cleanup := rupaSetup(t)
	t.Cleanup(cleanup)
	t.Setenv("OWNER_NUMBERS", "58412345678")

	oldJID := "111@lid"
	canonical := "584111111111@s.whatsapp.net"
	_, _ = db.Exec(`INSERT INTO rupa_users(jid,name,affinity,interactions,updated) VALUES(?,?,?,?,?)`,
		oldJID, "Ana vieja", 10, 3, 1)
	_, _ = db.Exec(`INSERT INTO rupa_users(jid,name,affinity,interactions,updated) VALUES(?,?,?,?,?)`,
		canonical, "Ana", 5, 2, 2)
	_, _ = db.Exec(`INSERT INTO rupa_memories(user_jid,chat_jid,fact,importance,created) VALUES(?,?,?,?,?)`,
		oldJID, "1205@g.us", "le gusta el café", 5, 1)

	st := store.New(filepath.Join(t.TempDir(), "store.json"))
	st.Upsert(oldJID, map[string]any{"pn": "584111111111"})
	prevStore := rupaStore
	rupaStore = st
	t.Cleanup(func() { rupaStore = prevStore })

	prevBackup := rupaDedupeBackup
	var backups []string
	rupaDedupeBackup = func(d *sql.DB) (string, error) {
		path := filepath.Join(t.TempDir(), "backup.db")
		backups = append(backups, path)
		_, err := d.Exec(`VACUUM INTO '` + path + `'`)
		return path, err
	}
	t.Cleanup(func() { rupaDedupeBackup = prevBackup })

	// Dry-run: reporta y no modifica.
	c := &rupaCapture{}
	_ = (Rupa{}).Handle(rupaPhase5Ctx(c, "1205@g.us", "58412345678@s.whatsapp.net", false, "dedupe"))
	if len(c.texts) != 1 || !strings.Contains(c.texts[0], oldJID) || !strings.Contains(c.texts[0], canonical) {
		t.Fatalf("dry-run inesperado: %#v", c.texts)
	}
	if len(backups) != 0 {
		t.Fatal("dry-run no debe crear backup")
	}
	var count int
	_ = db.QueryRow(`SELECT COUNT(*) FROM rupa_users WHERE jid=?`, oldJID).Scan(&count)
	if count != 1 {
		t.Fatal("dry-run modificó la DB")
	}

	// Apply: backup antes de fusionar.
	c = &rupaCapture{}
	_ = (Rupa{}).Handle(rupaPhase5Ctx(c, "1205@g.us", "58412345678@s.whatsapp.net", false, "dedupe", "apply"))
	if len(backups) != 1 {
		t.Fatalf("backups=%d, esperaba 1", len(backups))
	}
	if _, err := os.Stat(backups[0]); err != nil {
		t.Fatalf("el backup no existe: %v", err)
	}
	_ = db.QueryRow(`SELECT COUNT(*) FROM rupa_users WHERE jid=?`, oldJID).Scan(&count)
	if count != 0 {
		t.Fatal("apply no fusionó la identidad antigua")
	}
	var interactions int
	_ = db.QueryRow(`SELECT interactions FROM rupa_users WHERE jid=?`, canonical).Scan(&interactions)
	if interactions != 5 {
		t.Fatalf("interacciones fusionadas=%d, esperaba 5", interactions)
	}
	var memories int
	_ = db.QueryRow(`SELECT COUNT(*) FROM rupa_memories WHERE user_jid=?`, canonical).Scan(&memories)
	if memories != 1 {
		t.Fatalf("memorias migradas=%d", memories)
	}

	// Idempotente: segundo apply no encuentra nada y no crea otro backup.
	c = &rupaCapture{}
	_ = (Rupa{}).Handle(rupaPhase5Ctx(c, "1205@g.us", "58412345678@s.whatsapp.net", false, "dedupe", "apply"))
	if len(backups) != 1 {
		t.Fatalf("segundo apply creó backup extra: %d", len(backups))
	}
	if len(c.texts) != 1 || !strings.Contains(c.texts[0], "No hay identidades duplicadas") {
		t.Fatalf("segundo apply inesperado: %#v", c.texts)
	}
}

func TestRupaBackupDBReal(t *testing.T) {
	db, cleanup := rupaSetup(t)
	t.Cleanup(cleanup)
	prevNow := rupaDedupeNow
	rupaDedupeNow = func() time.Time { return time.Unix(1700000000, 0) }
	t.Cleanup(func() { rupaDedupeNow = prevNow })

	path, err := rupaBackupDB(db)
	if err != nil {
		t.Fatalf("backup: %v", err)
	}
	t.Cleanup(func() { _ = os.Remove(path) })
	if !strings.Contains(path, ".bak-") {
		t.Fatalf("el backup no tiene timestamp: %s", path)
	}
	if info, err := os.Stat(path); err != nil || info.Size() == 0 {
		t.Fatalf("backup vacío: %v", err)
	}
}

func TestHelpNoExponeRupaEnMenu(t *testing.T) {
	data := helpTestData()
	data.Entries = append(data.Entries, helpEntry{
		Command: "rupa", Title: "Administración de Rupa", Category: "admin",
		Description: "Configuración interna.", AdminOnly: true,
	})
	data.AliasMap = helpBuildAliasMap(data.Entries)
	menu := helpRenderMenu(data, ".")
	if strings.Contains(menu, ".rupa") {
		t.Fatalf("el menú público expone .rupa:\n%s", menu)
	}
	if !helpIsInternal("rupa") {
		t.Fatal("rupa debe estar marcado como interno")
	}
}

func TestRupaLogsSinPrintf(t *testing.T) {
	dirents, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range dirents {
		name := e.Name()
		if !strings.HasPrefix(name, "rupa") || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		raw, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		for _, banned := range []string{"fmt.Printf(", "log.Printf(", "fmt.Println(", "log.Println("} {
			if strings.Contains(string(raw), banned) {
				t.Fatalf("%s contiene %s", name, banned)
			}
		}
	}
}

func TestRupaResolveGroupLIDCacheYTimeout(t *testing.T) {
	db, cleanup := rupaSetup(t)
	t.Cleanup(cleanup)
	_ = db
	prevGroup := rupaGroupInfoFn
	calls := 0
	rupaGroupInfoFn = func(*core.Context) (*types.GroupInfo, error) {
		calls++
		return &types.GroupInfo{Participants: []types.GroupParticipant{
			{LID: types.NewJID("160000000000002", types.HiddenUserServer), PhoneNumber: types.NewJID("584222222222", types.DefaultUserServer)},
		}}, nil
	}
	rupaGroupLIDMu.Lock()
	prevCache := rupaGroupLIDCache
	rupaGroupLIDCache = map[string]rupaGroupLIDEntry{}
	rupaGroupLIDMu.Unlock()
	t.Cleanup(func() {
		rupaGroupInfoFn = prevGroup
		rupaGroupLIDMu.Lock()
		rupaGroupLIDCache = prevCache
		rupaGroupLIDMu.Unlock()
	})

	ctx := &core.Context{Message: &events.Message{Info: types.MessageInfo{MessageSource: types.MessageSource{
		Chat: types.NewJID("1205", types.GroupServer),
	}}}, Client: &whatsmeow.Client{}}
	lid := types.NewJID("160000000000002", types.HiddenUserServer)
	if got := rupaResolveGroupLID(ctx, lid); got != "584222222222" {
		t.Fatalf("pn=%q", got)
	}
	if got := rupaResolveGroupLID(ctx, lid); got != "584222222222" || calls != 1 {
		t.Fatalf("la caché no evitó la segunda consulta: pn=%q calls=%d", got, calls)
	}

	// Un proveedor colgado no bloquea más de 5 s.
	rupaGroupLIDMu.Lock()
	rupaGroupLIDCache = map[string]rupaGroupLIDEntry{}
	rupaGroupLIDMu.Unlock()
	block := make(chan struct{})
	rupaGroupInfoFn = func(*core.Context) (*types.GroupInfo, error) { <-block; return nil, nil }
	t.Cleanup(func() { close(block) })
	start := time.Now()
	other := types.NewJID("160000000000003", types.HiddenUserServer)
	if got := rupaResolveGroupLID(ctx, other); got != "" {
		t.Fatalf("pn=%q", got)
	}
	if elapsed := time.Since(start); elapsed < 4*time.Second || elapsed > 8*time.Second {
		t.Fatalf("timeout inesperado: %v", elapsed)
	}
}

func TestRupaCompactaBajaImportancia(t *testing.T) {
	db, cleanup := rupaSetup(t)
	t.Cleanup(cleanup)
	prevLLM := rupaLLM
	rupaLLM = func(context.Context, string) (string, error) { return "resumen consolidado", nil }
	t.Cleanup(func() { rupaLLM = prevLLM })
	prevURL, prevKey := llmServerURL, llmServerKey
	llmServerURL = func() string { return "http://127.0.0.1" }
	llmServerKey = func() string { return "k" }
	t.Cleanup(func() { llmServerURL, llmServerKey = prevURL, prevKey })
	prevStart, prevHard := rupaPruneStart.Load(), rupaHardCap.Load()
	rupaPruneStart.Store(90 * 1024 * 1024)
	rupaHardCap.Store(100 * 1024 * 1024)
	t.Cleanup(func() {
		rupaPruneStart.Store(prevStart)
		rupaHardCap.Store(prevHard)
	})

	for i := 0; i < 5; i++ {
		rupaAddMemory(db, "584000000001@s.whatsapp.net", "1205@g.us", "detalle "+string(rune('a'+i)), 3, nil)
	}
	n := rupaSummarizeLowMemories(db)
	if n != 5 {
		t.Fatalf("borradas=%d, esperaba 5", n)
	}
	var low, high int
	_ = db.QueryRow(`SELECT COUNT(*) FROM rupa_memories WHERE importance<=5`).Scan(&low)
	_ = db.QueryRow(`SELECT COUNT(*) FROM rupa_memories WHERE fact='resumen consolidado'`).Scan(&high)
	if low != 0 || high != 1 {
		t.Fatalf("baja=%d resumen=%d", low, high)
	}
}
