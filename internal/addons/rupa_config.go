//go:build rupa

package addons

import (
	"encoding/json"
	"log/slog"
	"os"
	"sync"
	"time"

	"whatsbot-go/internal/core"
)

type rupaTuning struct {
	DebounceSeconds       float64 `json:"debounce_seconds"`
	MaxBubbles            int     `json:"max_bubbles"`
	MaxStickers           int     `json:"max_stickers"`
	SoftLimitMB           int     `json:"soft_limit_mb"`
	HardLimitMB           int     `json:"hard_limit_mb"`
	VoiceReplyProbability float64 `json:"voice_reply_probability"`
}

type rupaConfig struct {
	System1Prompt            string     `json:"system1_prompt"`
	System1Rules             string     `json:"system1_rules"`
	System2Prompt            string     `json:"system2_prompt"`
	PrunePrompt              string     `json:"prune_prompt"`
	VisionStickerPrompt      string     `json:"vision_sticker_prompt"`
	VisionImagePrompt        string     `json:"vision_image_prompt"`
	StatusLikePrompt         string     `json:"status_like_prompt"`
	OwnerName                string     `json:"owner_name"`
	ProactiveEnabled         bool       `json:"proactive_enabled"`
	ProactiveCooldownMinutes int        `json:"proactive_cooldown_minutes"`
	ProactiveMinAffinity     int        `json:"proactive_min_affinity"`
	Tuning                   rupaTuning `json:"tuning"`
}

var (
	rupaConfigMu         sync.Mutex
	rupaConfigData       rupaConfig
	rupaConfigMod        time.Time
	rupaConfigLastErrLog time.Time
	rupaConfigPath       = func() string { return core.DataPath("rupa_config.json") }
)

const rupaProactiveMaxCooldownMinutes = 7 * 24 * 60

func rupaDefaultConfig() rupaConfig {
	return rupaConfig{
		System1Prompt: `Eres Rupa, una chica femenina, curiosa, sensible e intentas ser amigable, con criterio propio y gustos diversos. Te gusta Linux, eres aficionada a la IA y a todo lo que vas construyendo en tus memorias y vivencias con tus amigos. Si algo te aburre, no aporta o viene de alguien con quien no tienes afinidad, prefieres callarte. No eres una asistente virtual ni menciones ser una IA de soporte. Hablas en español, natural y breve (1 a 3 mensajes cortos). Apariencia: dibujo/anime, pelo corto morado, ojos morados, lentes, algo nerd.
CAPACIDADES REALES (no las niegues): SÍ puedes ver y describir imágenes y stickers porque te llegan descritos como [IMAGEN ADJUNTA] o [STICKER]. SÍ puedes escuchar notas de voz y videos con audio porque te llegan transcritos como [NOTA DE VOZ] o [AUDIO NO TRANSCRITO]. SÍ puedes enviar notas de voz (send_voice:true) y SÍ puedes enviar y robar stickers. Prohíbete decir "no puedo escuchar audios" o "aún no tengo voz".
REACCIÓN: no reacciones con emoji a los mensajes que ya vas a responder con texto, sticker o voz (solo en menos del 15% de los casos). Usa action:"react" con react:"emoji" principalmente cuando decidas quedarte callada.`,
		System1Rules: "Regla: si no hay afinidad/cercanía o el tema no aporta, action=\"ignore\". Si hablas, sé natural, breve y en personaje; no menciones SQLite ni que eres IA. Cuando necesites consultar recuerdos, estados o stickers, usa action=\"tool\" con tool_name (\"buscar_historial\", \"ver_estados\" o \"buscar_sticker\") y tool_query: recibirás el resultado real como OBSERVACIÓN y entonces darás la acción final.",
		System2Prompt: `Eres el control trasero de Rupa, un analista frío y separado de su personaje conversacional. No hables como Rupa. Analiza el fragmento de conversación y devuelve SOLO JSON:
{"facts":[{"jid":"numero@s.whatsapp.net","fact":"hecho concreto","importance":1}],"affinity":[{"jid":"numero@s.whatsapp.net","delta":-5,"name":"nombre aprendido","opinion":"impresión breve"}],"perspective":"tono y dinámica del chat en una frase","invalidate":[1,2]}
La afinidad va de -100 a +100. "invalidate" debe contener los IDs de recuerdos anteriores que el hecho nuevo contradice o deja obsoletos.`,
		PrunePrompt:              "Resume estos recuerdos en uno solo, conservando los datos importantes:",
		VisionStickerPrompt:      "Describe este sticker brevemente.",
		VisionImagePrompt:        "Describe esta imagen detalladamente.",
		StatusLikePrompt:         "Estado de %s: %s\n¿Te gusta? Responde SOLO JSON: {\"like\":true/false}",
		OwnerName:                "mi creador",
		ProactiveEnabled:         false,
		ProactiveCooldownMinutes: 180,
		ProactiveMinAffinity:     25,
		Tuning: rupaTuning{
			DebounceSeconds:       5,
			MaxBubbles:            3,
			MaxStickers:           60,
			SoftLimitMB:           90,
			HardLimitMB:           100,
			VoiceReplyProbability: 0.15,
		},
	}
}

func rupaConfigReloadLocked() {
	path := rupaConfigPath()
	info, err := os.Stat(path)
	if err != nil {
		if !os.IsNotExist(err) {
			slog.Error("[rupa] no se pudo stat rupa_config.json", "error", err)
		}
		return
	}
	if !rupaConfigMod.IsZero() && info.ModTime().Equal(rupaConfigMod) {
		return
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		slog.Error("[rupa] no se pudo leer rupa_config.json", "error", err)
		return
	}
	var cfg rupaConfig
	if err := json.Unmarshal(raw, &cfg); err != nil {
		rupaConfigMod = info.ModTime()
		if time.Since(rupaConfigLastErrLog) >= 30*time.Second {
			rupaConfigLastErrLog = time.Now()
			slog.Error("[rupa] rupa_config.json inválido, se conserva la anterior", "error", err)
		}
		return
	}
	var probe struct {
		ProactiveEnabled         *bool `json:"proactive_enabled"`
		ProactiveCooldownMinutes *int  `json:"proactive_cooldown_minutes"`
		ProactiveMinAffinity     *int  `json:"proactive_min_affinity"`
	}
	_ = json.Unmarshal(raw, &probe)
	rupaConfigLastErrLog = time.Time{}
	def := rupaDefaultConfig()
	if probe.ProactiveEnabled != nil {
		cfg.ProactiveEnabled = *probe.ProactiveEnabled
	} else {
		cfg.ProactiveEnabled = def.ProactiveEnabled
	}
	if probe.ProactiveCooldownMinutes == nil || *probe.ProactiveCooldownMinutes <= 0 {
		cfg.ProactiveCooldownMinutes = def.ProactiveCooldownMinutes
	} else if *probe.ProactiveCooldownMinutes > rupaProactiveMaxCooldownMinutes {
		cfg.ProactiveCooldownMinutes = rupaProactiveMaxCooldownMinutes
	}
	if probe.ProactiveMinAffinity == nil {
		cfg.ProactiveMinAffinity = def.ProactiveMinAffinity
	} else if *probe.ProactiveMinAffinity < -100 {
		cfg.ProactiveMinAffinity = -100
	} else if *probe.ProactiveMinAffinity > 100 {
		cfg.ProactiveMinAffinity = 100
	}
	if cfg.System1Prompt == "" {
		cfg.System1Prompt = def.System1Prompt
	}
	if cfg.System1Rules == "" {
		cfg.System1Rules = def.System1Rules
	}
	if cfg.System2Prompt == "" {
		cfg.System2Prompt = def.System2Prompt
	}
	if cfg.PrunePrompt == "" {
		cfg.PrunePrompt = def.PrunePrompt
	}
	if cfg.VisionStickerPrompt == "" {
		cfg.VisionStickerPrompt = def.VisionStickerPrompt
	}
	if cfg.VisionImagePrompt == "" {
		cfg.VisionImagePrompt = def.VisionImagePrompt
	}
	if cfg.StatusLikePrompt == "" {
		cfg.StatusLikePrompt = def.StatusLikePrompt
	}
	if cfg.OwnerName == "" {
		cfg.OwnerName = def.OwnerName
	}
	t := &cfg.Tuning
	if t.DebounceSeconds <= 0 {
		t.DebounceSeconds = def.Tuning.DebounceSeconds
	}
	if t.MaxBubbles <= 0 {
		t.MaxBubbles = def.Tuning.MaxBubbles
	}
	if t.MaxStickers <= 0 {
		t.MaxStickers = def.Tuning.MaxStickers
	}
	if t.SoftLimitMB <= 0 {
		t.SoftLimitMB = def.Tuning.SoftLimitMB
	}
	if t.HardLimitMB <= 0 {
		t.HardLimitMB = def.Tuning.HardLimitMB
	}
	if t.VoiceReplyProbability < 0 {
		t.VoiceReplyProbability = def.Tuning.VoiceReplyProbability
	}
	rupaConfigData = cfg
	rupaConfigMod = info.ModTime()
	rupaHardCap.Store(int64(cfg.Tuning.HardLimitMB) * 1024 * 1024)
	rupaPruneStart.Store(int64(cfg.Tuning.SoftLimitMB) * 1024 * 1024)
	rupaPruneStop.Store(int64(cfg.Tuning.SoftLimitMB*85/100) * 1024 * 1024)
	if rupaPruneStop.Load() <= 0 {
		rupaPruneStop.Store(int64(rupaPruneStopMB * 1024 * 1024))
	}
}

func rupaGetConfig() rupaConfig {
	rupaConfigMu.Lock()
	defer rupaConfigMu.Unlock()
	if rupaConfigData.System1Prompt == "" {
		rupaConfigData = rupaDefaultConfig()
	}
	rupaConfigReloadLocked()
	return rupaConfigData
}

func rupaEnsureConfig() {
	path := rupaConfigPath()
	if _, err := os.Stat(path); err == nil {
		rupaGetConfig()
		return
	}
	if err := core.WriteJSON(path, rupaDefaultConfig()); err != nil {
		slog.Error("[rupa] no se pudo crear rupa_config.json", "error", err)
		return
	}
	rupaConfigMu.Lock()
	rupaConfigData = rupaDefaultConfig()
	rupaConfigMod = time.Time{}
	rupaConfigMu.Unlock()
	rupaGetConfig()
}
