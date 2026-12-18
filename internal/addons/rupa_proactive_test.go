//go:build rupa

package addons

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"

	"whatsbot-go/internal/core"
)

func rupaProactiveSetup(t *testing.T) (*sql.DB, func()) {
	db, cleanup := rupaSetup(t)
	rupaProactiveReset()
	rupaConfigData.ProactiveEnabled = true
	rupaConfigData.ProactiveCooldownMinutes = 180
	rupaConfigData.ProactiveMinAffinity = 25
	rupaConfigData.Tuning.VoiceReplyProbability = 0
	prevCtx, prevCollect, prevNow := rupaProactiveContext, rupaProactiveCollect, rupaProactiveNow
	return db, func() {
		rupaProactiveContext, rupaProactiveCollect, rupaProactiveNow = prevCtx, prevCollect, prevNow
		rupaProactiveReset()
		cleanup()
	}
}

func rupaProactiveCapture(c *rupaCapture) func() {
	prev := rupaProactiveContext
	rupaProactiveContext = func(chat, sender types.JID) *core.Context {
		return &core.Context{
			Client: rupaClient, Store: rupaCurrentStore(),
			Message: &events.Message{Info: types.MessageInfo{MessageSource: types.MessageSource{Chat: chat, Sender: sender}}},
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
	return func() { rupaProactiveContext = prev }
}

func TestRupaProactiveDesactivadoNoDispara(t *testing.T) {
	db, cleanup := rupaProactiveSetup(t)
	defer cleanup()
	rupaConfigData.ProactiveEnabled = false
	_ = rupaSetSetting(db, "dms", true)
	jid := "584333333333@s.whatsapp.net"
	rupaCacheHistory(jid, rupaHistoryEntry{StanzaID: "m1", Author: jid, Name: "Ana", Content: "hola", At: time.Now()})

	calls := 0
	rupaDecide = func(context.Context, string) (rupaDecision, error) {
		calls++
		return rupaDecision{Action: "reply", Text: "hola"}, nil
	}
	c := &rupaCapture{}
	defer rupaProactiveCapture(c)()

	rupaProactiveTick(db)
	if calls != 0 || len(c.texts) != 0 {
		t.Fatalf("proactive desactivado disparó: calls=%d texts=%#v", calls, c.texts)
	}
}

func TestRupaProactiveRespetaCooldownYAfinidad(t *testing.T) {
	db, cleanup := rupaProactiveSetup(t)
	defer cleanup()
	_ = rupaSetSetting(db, "dms", true)
	jid := "584333333333@s.whatsapp.net"
	rupaTouchUser(db, jid, "Ana", 30)
	now := time.Now()
	_, _ = db.Exec(`INSERT INTO rupa_states(author,summary,liked,created,expires) VALUES(?,?,0,?,?)`,
		jid, "ESTADO_NUEVO", now.Add(-time.Minute).UnixMilli(), now.Add(time.Hour).UnixMilli())

	calls := 0
	rupaDecide = func(context.Context, string) (rupaDecision, error) {
		calls++
		return rupaDecision{Action: "reply", Text: "Qué tal"}, nil
	}
	c := &rupaCapture{}
	defer rupaProactiveCapture(c)()

	rupaProactiveTickAt(db, now)
	if calls != 1 || len(c.texts) != 1 || c.texts[0] != "Qué tal" {
		t.Fatalf("primer tick: calls=%d texts=%#v", calls, c.texts)
	}
	rupaProactiveTickAt(db, now)
	if calls != 1 || len(c.texts) != 1 {
		t.Fatalf("cooldown no respetado: calls=%d texts=%#v", calls, c.texts)
	}
	rupaProactiveTickAt(db, now.Add(179*time.Minute))
	if calls != 1 {
		t.Fatalf("cooldown de 180 min no respetado: calls=%d", calls)
	}
}

func TestRupaProactiveAfinidadInsuficiente(t *testing.T) {
	db, cleanup := rupaProactiveSetup(t)
	defer cleanup()
	_ = rupaSetSetting(db, "dms", true)
	jid := "584333333333@s.whatsapp.net"
	rupaTouchUser(db, jid, "Ana", 10)
	now := time.Now()
	_, _ = db.Exec(`INSERT INTO rupa_states(author,summary,liked,created,expires) VALUES(?,?,0,?,?)`,
		jid, "ESTADO_NUEVO", now.Add(-time.Minute).UnixMilli(), now.Add(time.Hour).UnixMilli())

	calls := 0
	rupaDecide = func(context.Context, string) (rupaDecision, error) {
		calls++
		return rupaDecision{Action: "reply", Text: "hola"}, nil
	}
	rupaProactiveTickAt(db, now)
	if calls != 0 {
		t.Fatalf("afinidad 10 < 25 disparó S1: calls=%d", calls)
	}
}

func TestRupaProactiveIgnoreNoEnvia(t *testing.T) {
	db, cleanup := rupaProactiveSetup(t)
	defer cleanup()
	_ = rupaSetSetting(db, "dms", true)
	jid := "584333333333@s.whatsapp.net"
	rupaTouchUser(db, jid, "Ana", 40)
	now := time.Now()
	_, _ = db.Exec(`INSERT INTO rupa_states(author,summary,liked,created,expires) VALUES(?,?,0,?,?)`,
		jid, "ESTADO_NUEVO", now.Add(-time.Minute).UnixMilli(), now.Add(time.Hour).UnixMilli())

	rupaDecide = func(context.Context, string) (rupaDecision, error) {
		return rupaDecision{Action: "ignore"}, nil
	}
	c := &rupaCapture{}
	defer rupaProactiveCapture(c)()

	rupaProactiveTickAt(db, now)
	if len(c.texts) != 0 || len(c.stickers) != 0 || len(c.reactions) != 0 {
		t.Fatalf("ignore envió algo: %#v %#v %#v", c.texts, c.stickers, c.reactions)
	}
}

func TestRupaProactiveGroupOnOff(t *testing.T) {
	db, cleanup := rupaProactiveSetup(t)
	defer cleanup()
	jid := "584777777777@s.whatsapp.net"
	chat := "1205@g.us"
	now := time.Now()
	activity := func(id string, at time.Time) {
		rupaCacheHistory(chat, rupaHistoryEntry{StanzaID: id, Author: jid, Name: "Ana", Content: "mensaje reciente", At: at})
	}
	_ = rupaSetChat(db, chat, true)
	calls := 0
	rupaDecide = func(context.Context, string) (rupaDecision, error) {
		calls++
		return rupaDecision{Action: "reply", Text: "hola"}, nil
	}
	c := &rupaCapture{}
	defer rupaProactiveCapture(c)()

	activity("m1", now)
	rupaProactiveTickAt(db, now)
	if calls != 1 || len(c.texts) != 1 {
		t.Fatalf("grupo activado no disparó: calls=%d texts=%#v", calls, c.texts)
	}

	_ = rupaSetChat(db, chat, false)
	later := now.Add(181 * time.Minute)
	activity("m2", later)
	rupaProactiveTickAt(db, later)
	if calls != 1 || len(c.texts) != 1 {
		t.Fatalf("grupo off disparó: calls=%d texts=%#v", calls, c.texts)
	}
}

func TestRupaProactiveContextoEnPrompt(t *testing.T) {
	db, cleanup := rupaProactiveSetup(t)
	defer cleanup()
	_ = rupaSetSetting(db, "dms", true)
	jid := "584333333333@s.whatsapp.net"
	rupaTouchUser(db, jid, "Ana", 30)
	rupaSetPerspective(db, jid, "chat de tecnología")
	now := time.Now()
	_, _ = db.Exec(`INSERT INTO rupa_states(author,summary,liked,created,expires) VALUES(?,?,0,?,?)`,
		jid, "RESUMEN_ESTADO", now.Add(-time.Minute).UnixMilli(), now.Add(time.Hour).UnixMilli())

	var seen string
	rupaDecide = func(_ context.Context, prompt string) (rupaDecision, error) {
		seen = prompt
		return rupaDecision{Action: "ignore"}, nil
	}
	rupaProactiveTickAt(db, now)
	if !strings.Contains(seen, "INICIATIVA PROPIA") || !strings.Contains(seen, "RESUMEN_ESTADO") || !strings.Contains(seen, "chat de tecnología") {
		t.Fatalf("prompt sin contexto: %q", seen)
	}
}

func TestRupaConfigProactiveFallback(t *testing.T) {
	dir := t.TempDir()
	prevPath, prevData, prevMod := rupaConfigPath, rupaConfigData, rupaConfigMod
	path := filepath.Join(dir, "rupa_config.json")
	rupaConfigPath = func() string { return path }
	rupaConfigData, rupaConfigMod = rupaConfig{}, time.Time{}
	defer func() { rupaConfigPath, rupaConfigData, rupaConfigMod = prevPath, prevData, prevMod }()

	base, _ := json.Marshal(map[string]any{"owner_name": "config antigua"})
	_ = os.WriteFile(path, base, 0o600)
	if cfg := rupaGetConfig(); cfg.ProactiveEnabled || cfg.ProactiveCooldownMinutes != 180 || cfg.ProactiveMinAffinity != 25 {
		t.Fatalf("campos ausentes no cargaron defaults: %+v", cfg)
	}

	bad, _ := json.Marshal(map[string]any{
		"proactive_enabled": true, "proactive_cooldown_minutes": -5, "proactive_min_affinity": 500,
	})
	old := time.Now().Add(-2 * time.Second)
	_ = os.WriteFile(path, bad, 0o600)
	_ = os.Chtimes(path, old, old)
	cfg := rupaGetConfig()
	if !cfg.ProactiveEnabled || cfg.ProactiveCooldownMinutes != 180 || cfg.ProactiveMinAffinity != 100 {
		t.Fatalf("saneamiento incorrecto: %+v", cfg)
	}
}
