package addons

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"go.mau.fi/whatsmeow/types"

	"whatsbot-go/internal/core"
	"whatsbot-go/internal/store"
)

const (
	rupaS2MaxFactRunes        = 500
	rupaS2MaxNameRunes        = 80
	rupaS2MaxOpinionRunes     = 300
	rupaS2MaxPerspectiveRunes = 300
	rupaS2MaxImportance       = 10
	rupaS2MaxAffinityDelta    = 100
)

var (
	rupaOwnerName = func() string {
		return rupaGetConfig().OwnerName
	}
	rupaLLM = func(ctx context.Context, prompt string) (string, error) {
		return llmChat(ctx, llmRequest{
			Messages: []any{
				map[string]any{"role": "system", "content": rupaGetConfig().System1Prompt},
				map[string]any{"role": "user", "content": prompt},
			},
			Temperature: func() *float64 { t := 0.8; return &t }(),
			Timeout:     90 * time.Second,
		})
	}
	rupaSystem2LLM = func(ctx context.Context, prompt string) (string, error) {
		return llmChat(ctx, llmRequest{
			Messages: []any{
				map[string]any{"role": "system", "content": rupaGetConfig().System2Prompt},
				map[string]any{"role": "user", "content": prompt},
			},
			Timeout: 90 * time.Second,
		})
	}
)

type rupaDecision struct {
	Action      string   `json:"action"`
	Text        string   `json:"text"`
	Bubbles     []string `json:"bubbles"`
	React       string   `json:"react"`
	Sticker     string   `json:"sticker"`
	Voice       bool     `json:"voice"`
	SendVoice   bool     `json:"send_voice"`
	WantVoice   bool     `json:"want_voice"`
	Mark        string   `json:"mark"`
	Importance  int      `json:"importance"`
	ToolName    string   `json:"tool_name"`
	ToolQuery   string   `json:"tool_query"`
	Perspective string   `json:"perspective"`
}

func rupaParseDecision(raw string) rupaDecision {
	var d rupaDecision
	s, ok := rupaExtractJSONObject(raw)
	if !ok {
		slog.Warn("rupa: S1 descartado", "motivo", "sin objeto JSON válido")
		return rupaDecision{Action: "ignore"}
	}
	if err := json.Unmarshal([]byte(s), &d); err != nil {
		slog.Warn("rupa: S1 descartado", "motivo", "JSON inválido", "error", err)
		return rupaDecision{Action: "ignore"}
	}
	if d.Action == "" {
		d.Action = "reply"
	}
	return d
}

// rupaExtractJSONObject acepta un objeto JSON crudo, envuelto en fences
// Markdown o rodeado de texto breve, y lo devuelve limpio. Rechaza salidas
// vacías o sin un único objeto JSON completo.
func rupaExtractJSONObject(raw string) (string, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", false
	}
	s = strings.TrimPrefix(s, "\ufeff")
	if strings.HasPrefix(s, "```") {
		if nl := strings.IndexByte(s, '\n'); nl >= 0 {
			s = s[nl+1:]
		}
		if end := strings.LastIndex(s, "```"); end >= 0 {
			s = s[:end]
		}
		s = strings.TrimSpace(s)
	}
	if json.Valid([]byte(s)) && strings.HasPrefix(s, "{") {
		return s, true
	}
	start := strings.IndexByte(s, '{')
	for start >= 0 {
		dec := json.NewDecoder(strings.NewReader(s[start:]))
		var obj map[string]any
		if err := dec.Decode(&obj); err == nil {
			return s[start : start+int(dec.InputOffset())], true
		}
		next := strings.IndexByte(s[start+1:], '{')
		if next < 0 {
			break
		}
		start += 1 + next
	}
	return "", false
}

func rupaSummarizeMemories(ctx context.Context, facts []string) (string, error) {
	if len(facts) == 0 {
		return "", nil
	}
	prompt := rupaGetConfig().PrunePrompt + "\n- " + strings.Join(facts, "\n- ")
	if !llmAvailable() {
		return strings.Join(facts[:minInt(len(facts), 3)], " | "), nil
	}
	return rupaLLM(ctx, prompt)
}

func rupaOwnerJIDs() []string { return wagoOwnerNumbers() }

func rupaOwnerPrompt() string {
	parts := []string{}
	for _, n := range rupaOwnerJIDs() {
		parts = append(parts, n+"@s.whatsapp.net")
	}
	if len(parts) == 0 {
		return "(sin dueño configurado) " + rupaOwnerName()
	}
	return strings.Join(parts, ", ") + " (" + rupaOwnerName() + ")"
}

func rupaIsOwner(ctx *core.Context) bool {
	if ctx == nil || ctx.Message == nil {
		return false
	}
	owners := rupaOwnerJIDs()
	for _, jid := range wagoSenderJIDs(ctx) {
		if containsString(owners, jid.User) {
			return true
		}
	}
	return false
}

func containsString(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func rupaNormalizeUserJID(j types.JID) types.JID {
	j = j.ToNonAD()
	if j.User == "" {
		return types.JID{}
	}
	if j.Server != types.DefaultUserServer && j.Server != types.HiddenUserServer {
		return types.JID{}
	}
	return types.NewJID(j.User, j.Server)
}

func rupaNormalizeUserJIDString(raw string) (string, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", false
	}
	j, err := types.ParseJID(raw)
	if err != nil {
		return "", false
	}
	j = rupaNormalizeUserJID(j)
	if j.IsEmpty() || j.User == "" {
		return "", false
	}
	return j.String(), true
}

func rupaNormalizeChatJIDString(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if j, err := types.ParseJID(raw); err == nil && j.User != "" {
		return j.ToNonAD().String()
	}
	return raw
}

func rupaContactUserFromValue(v any) string {
	s, ok := v.(string)
	if !ok {
		return ""
	}
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	if strings.Contains(s, "@") {
		if j, err := types.ParseJID(s); err == nil && j.User != "" {
			return j.User
		}
		return ""
	}
	return wagoDigits(s)
}

func rupaLookupPNFromStore(st *store.Store, j types.JID) string {
	if st == nil || j.Server != types.HiddenUserServer {
		return ""
	}
	j = rupaNormalizeUserJID(j)
	if j.IsEmpty() {
		return ""
	}
	if c, ok := st.Get(j.String()); ok {
		if pn := rupaContactUserFromValue(c["pn"]); pn != "" {
			return pn
		}
	}
	return ""
}

// rupaCanonicalUserJID devuelve una identidad de usuario limpia (sin Device).
// Prefiere el PN real cuando el store lo conoce; si no, conserva el @lid.
func rupaCanonicalUserJID(ctx *core.Context, st *store.Store, j types.JID) types.JID {
	if st == nil && ctx != nil {
		st = ctx.Store
	}
	j = rupaNormalizeUserJID(j)
	if j.IsEmpty() {
		return types.JID{}
	}
	if j.Server == types.DefaultUserServer {
		return j
	}
	if pn := rupaLookupPNFromStore(st, j); pn != "" {
		return types.NewJID(pn, types.DefaultUserServer)
	}
	return types.NewJID(j.User, types.HiddenUserServer)
}

func rupaCanonicalUserJIDString(ctx *core.Context, st *store.Store, raw string) string {
	norm, ok := rupaNormalizeUserJIDString(raw)
	if !ok {
		return ""
	}
	j, err := types.ParseJID(norm)
	if err != nil {
		return ""
	}
	canonical := rupaCanonicalUserJID(ctx, st, j)
	if canonical.IsEmpty() {
		return ""
	}
	return canonical.String()
}

// rupaRealJID resuelve la identidad canónica del remitente sin fabricar PN.
func rupaRealJID(ctx *core.Context, st *store.Store) (string, string) {
	if ctx == nil {
		return "", ""
	}
	if st == nil {
		st = ctx.Store
	}
	var lidFallback types.JID
	for _, raw := range wagoSenderJIDs(ctx) {
		j := rupaNormalizeUserJID(raw)
		if j.IsEmpty() {
			continue
		}
		if j.Server == types.DefaultUserServer {
			return j.String(), j.User
		}
		if pn := rupaLookupPNFromStore(st, j); pn != "" {
			return types.NewJID(pn, types.DefaultUserServer).String(), pn
		}
		if lidFallback.IsEmpty() {
			lidFallback = j
		}
	}
	chat := rupaNormalizeUserJID(ctx.ChatJID())
	if chat.Server == types.DefaultUserServer {
		return chat.String(), chat.User
	}
	if !lidFallback.IsEmpty() {
		return lidFallback.String(), lidFallback.User
	}
	if chat.Server == types.HiddenUserServer {
		return chat.String(), chat.User
	}
	return "", ""
}

func rupaPresence(client interface {
	SendPresence(context.Context, types.Presence) error
	SendChatPresence(context.Context, types.JID, types.ChatPresence, types.ChatPresenceMedia) error
}, jid types.JID, composing bool) {
	if client == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = client.SendPresence(ctx, types.PresenceAvailable)
	state := types.ChatPresencePaused
	if composing {
		state = types.ChatPresenceComposing
	}
	_ = client.SendChatPresence(ctx, jid, state, "")
}

func rupaPresenceAudio(client interface {
	SendPresence(context.Context, types.Presence) error
	SendChatPresence(context.Context, types.JID, types.ChatPresence, types.ChatPresenceMedia) error
}, jid types.JID) {
	if client == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = client.SendPresence(ctx, types.PresenceAvailable)
	_ = client.SendChatPresence(ctx, jid, types.ChatPresenceComposing, types.ChatPresenceMediaAudio)
}

func rupaHumanDelay(done time.Time, min, max time.Duration) {
	if max <= min {
		return
	}
	if done.IsZero() {
		done = time.Now()
	}
	target := min + time.Duration(time.Now().UnixNano()%int64(max-min))
	wait := target - time.Since(done)
	if wait > 0 {
		time.Sleep(wait)
	}
}

type rupaS2Fact struct {
	JID        string `json:"jid"`
	Fact       string `json:"fact"`
	Importance int    `json:"importance"`
}

type rupaS2Affinity struct {
	JID     string `json:"jid"`
	Delta   int    `json:"delta"`
	Name    string `json:"name"`
	Opinion string `json:"opinion"`
}

type rupaS2Payload struct {
	Facts       []rupaS2Fact     `json:"facts"`
	Affinity    []rupaS2Affinity `json:"affinity"`
	Perspective string           `json:"perspective"`
	Invalidate  []int64          `json:"invalidate"`
}

func rupaContactAliasJIDs(key string, contact store.Contact) []string {
	out := []string{}
	seen := map[string]bool{}
	add := func(raw string) {
		if norm, ok := rupaNormalizeUserJIDString(raw); ok && !seen[norm] {
			seen[norm] = true
			out = append(out, norm)
		}
	}
	add(key)
	for _, field := range []struct {
		name   string
		server string
	}{
		{"pn", types.DefaultUserServer},
		{"lid", types.HiddenUserServer},
	} {
		raw, _ := contact[field.name].(string)
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		if strings.Contains(raw, "@") {
			add(raw)
			continue
		}
		if digits := wagoDigits(raw); digits != "" {
			add(types.NewJID(digits, field.server).String())
		}
	}
	return out
}

// rupaS2AllowedParticipants construye el mapa alias->JID canónico permitido
// en este lote (remitente y participantes reales de las líneas).
func rupaS2AllowedParticipants(st *store.Store, baseJID string, lines []string) map[string]string {
	allowed := map[string]string{}
	add := func(raw string) {
		norm, ok := rupaNormalizeUserJIDString(raw)
		if !ok {
			return
		}
		canonical := rupaCanonicalUserJIDString(nil, st, norm)
		if canonical == "" {
			return
		}
		allowed[norm] = canonical
		allowed[canonical] = canonical
	}
	add(baseJID)
	for _, raw := range rupaParticipantJIDs(lines) {
		add(raw)
	}
	if st != nil && len(allowed) > 0 {
		for key, contact := range st.Snapshot() {
			aliases := rupaContactAliasJIDs(key, contact)
			target := ""
			for _, alias := range aliases {
				if c, ok := allowed[alias]; ok {
					target = c
					break
				}
			}
			if target == "" {
				continue
			}
			allowed[target] = target
			for _, alias := range aliases {
				allowed[alias] = target
			}
		}
	}
	return allowed
}

func rupaS2LogDrop(campo, motivo string) {
	slog.Warn("rupa: S2 entrada descartada", "campo", campo, "motivo", motivo)
}

func rupaS2ResolveAllowed(raw string, allowed map[string]string) (string, bool) {
	norm, ok := rupaNormalizeUserJIDString(raw)
	if !ok {
		return "", false
	}
	canonical, ok := allowed[norm]
	if !ok || canonical == "" {
		return "", false
	}
	return canonical, true
}

func rupaS2CanInvalidate(db *sql.DB, id int64, chat string, allowed map[string]string) bool {
	var userJID, chatJID string
	var invalidAt sql.NullInt64
	err := db.QueryRow(`SELECT COALESCE(user_jid,''),COALESCE(chat_jid,''),invalid_at FROM rupa_memories WHERE id=?`, id).
		Scan(&userJID, &chatJID, &invalidAt)
	if err != nil {
		return false
	}
	if invalidAt.Valid {
		return false
	}
	if rupaNormalizeChatJIDString(chatJID) != chat {
		return false
	}
	norm, ok := rupaNormalizeUserJIDString(userJID)
	if !ok {
		return false
	}
	_, ok = allowed[norm]
	return ok
}

func rupaApplySystem2(db *sql.DB, chat string, allowed map[string]string, raw string) {
	if db == nil {
		return
	}
	chat = rupaNormalizeChatJIDString(chat)
	if chat == "" {
		rupaS2LogDrop("chat", "chat vacío")
		return
	}
	cleaned, ok := rupaExtractJSONObject(raw)
	if !ok {
		slog.Warn("rupa: S2 descartado", "motivo", "sin objeto JSON válido")
		return
	}
	var payload rupaS2Payload
	if err := json.Unmarshal([]byte(cleaned), &payload); err != nil {
		slog.Warn("rupa: S2 descartado", "motivo", "JSON inválido", "error", err)
		return
	}

	for _, f := range payload.Facts {
		canonical, ok := rupaS2ResolveAllowed(f.JID, allowed)
		if !ok {
			rupaS2LogDrop("fact.jid", "JID inválido o fuera del lote")
			continue
		}
		fact := strings.TrimSpace(f.Fact)
		if fact == "" {
			rupaS2LogDrop("fact.fact", "texto vacío")
			continue
		}
		if utf8.RuneCountInString(fact) > rupaS2MaxFactRunes {
			rupaS2LogDrop("fact.fact", "texto excede longitud máxima")
			continue
		}
		if f.Importance < 1 || f.Importance > rupaS2MaxImportance {
			rupaS2LogDrop("fact.importance", "valor fuera de rango")
			continue
		}
		rupaAddMemory(db, canonical, chat, fact, f.Importance, rupaTokenBlob(fact))
	}

	for _, a := range payload.Affinity {
		canonical, ok := rupaS2ResolveAllowed(a.JID, allowed)
		if !ok {
			rupaS2LogDrop("affinity.jid", "JID inválido o fuera del lote")
			continue
		}
		if a.Delta < -rupaS2MaxAffinityDelta || a.Delta > rupaS2MaxAffinityDelta {
			rupaS2LogDrop("affinity.delta", "valor fuera de rango")
			continue
		}
		name := strings.TrimSpace(a.Name)
		opinion := strings.TrimSpace(a.Opinion)
		if name == "" {
			rupaS2LogDrop("affinity.name", "texto vacío")
			continue
		}
		if opinion == "" {
			rupaS2LogDrop("affinity.opinion", "texto vacío")
			continue
		}
		if utf8.RuneCountInString(name) > rupaS2MaxNameRunes {
			rupaS2LogDrop("affinity.name", "texto excede longitud máxima")
			continue
		}
		if utf8.RuneCountInString(opinion) > rupaS2MaxOpinionRunes {
			rupaS2LogDrop("affinity.opinion", "texto excede longitud máxima")
			continue
		}
		rupaApplyS2User(db, canonical, name, a.Delta, opinion)
	}

	if p := strings.TrimSpace(payload.Perspective); p != "" {
		if utf8.RuneCountInString(p) > rupaS2MaxPerspectiveRunes {
			rupaS2LogDrop("perspective", "texto excede longitud máxima")
		} else {
			rupaSetPerspective(db, chat, p)
		}
	}

	for _, id := range payload.Invalidate {
		if id <= 0 {
			rupaS2LogDrop("invalidate", "ID inválido")
			continue
		}
		if !rupaS2CanInvalidate(db, id, chat, allowed) {
			rupaS2LogDrop("invalidate", "ID inexistente o de otro usuario/chat")
			continue
		}
		rupaInvalidateMemory(db, id)
	}
}

func rupaRunSystem2(db *sql.DB, chat, jid string, lines []string) {
	if !llmAvailable() || len(lines) == 0 {
		return
	}
	chat = rupaNormalizeChatJIDString(chat)
	if chat == "" {
		rupaS2LogDrop("chat", "chat vacío")
		return
	}
	st := rupaCurrentStore()
	allowed := rupaS2AllowedParticipants(st, jid, lines)
	baseJID := jid
	if norm, ok := rupaNormalizeUserJIDString(jid); ok {
		baseJID = norm
		if c, ok := allowed[norm]; ok {
			baseJID = c
		}
	}
	active := rupaActiveMemories(db, baseJID, chat, 10)
	validSet := map[string]bool{}
	validList := []string{}
	for _, c := range allowed {
		if c != "" && !validSet[c] {
			validSet[c] = true
			validList = append(validList, c)
		}
	}
	sort.Strings(validList)
	prompt := fmt.Sprintf("CHAT %s\nJIDS VÁLIDOS DEL LOTE: %s\nMENSAJES:\n- %s\nRECUERDOS ACTIVOS (id: texto):\n%s",
		chat, strings.Join(validList, ", "), strings.Join(lines, "\n- "), active)
	raw, err := func() (string, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
		defer cancel()
		return rupaSystem2LLM(ctx, prompt)
	}()
	if err != nil {
		slog.Warn("rupa: S2 falló", "error", err)
		return
	}
	rupaApplySystem2(db, chat, allowed, raw)
}

func rupaActiveMemories(db *sql.DB, jid, chat string, limit int) string {
	if db == nil || limit <= 0 {
		return ""
	}
	chat = rupaNormalizeChatJIDString(chat)
	normJID, ok := rupaNormalizeUserJIDString(jid)
	if chat == "" || !ok {
		return ""
	}
	rows, err := db.Query(`SELECT id,fact FROM rupa_memories
		WHERE invalid_at IS NULL AND user_jid=? AND chat_jid=? AND COALESCE(chat_jid,'')<>''
		ORDER BY importance DESC, id DESC LIMIT ?`, normJID, chat, limit)
	if err != nil {
		return ""
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var id int64
		var fact string
		if rows.Scan(&id, &fact) == nil {
			out = append(out, fmt.Sprintf("%d: %s", id, fact))
		}
	}
	return strings.Join(out, "\n")
}
