//go:build rupa

package addons

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"

	"whatsbot-go/internal/core"
)

type rupaHistoryEntry struct {
	StanzaID string
	Author   string
	Name     string
	Kind     string
	Content  string
	At       time.Time
}

const (
	rupaHistLimit    = 150
	rupaHistMaxChats = 200
	rupaHistMaxAge   = 7 * 24 * time.Hour
)

var (
	rupaHistoryMu       sync.Mutex
	rupaHistory         = map[string][]rupaHistoryEntry{}
	rupaTranscribeFn    = rupaTranscribe
	rupaVideoHasAudioFn = rupaVideoHasAudio
	rupaExtractAudioFn  = rupaExtractAudio
	rupaDownloadSubFn   = rupaDownloadSub
)

func rupaUnwrapMessage(msg *waE2E.Message) *waE2E.Message {
	for i := 0; i < 10 && msg != nil; i++ {
		switch {
		case msg.GetEphemeralMessage() != nil:
			msg = msg.GetEphemeralMessage().GetMessage()
		case msg.GetViewOnceMessage() != nil:
			msg = msg.GetViewOnceMessage().GetMessage()
		case msg.GetViewOnceMessageV2() != nil:
			msg = msg.GetViewOnceMessageV2().GetMessage()
		case msg.GetViewOnceMessageV2Extension() != nil:
			msg = msg.GetViewOnceMessageV2Extension().GetMessage()
		case msg.GetDocumentWithCaptionMessage() != nil:
			msg = msg.GetDocumentWithCaptionMessage().GetMessage()
		case msg.GetEditedMessage() != nil:
			msg = msg.GetEditedMessage().GetMessage()
		case msg.GetAudioStickerMessage() != nil:
			msg = msg.GetAudioStickerMessage().GetMessage()
		case msg.GetSpoilerMessage() != nil:
			msg = msg.GetSpoilerMessage().GetMessage()
		case msg.GetLottieStickerMessage() != nil:
			msg = msg.GetLottieStickerMessage().GetMessage()
		case msg.GetStatusMentionMessage() != nil:
			msg = msg.GetStatusMentionMessage().GetMessage()
		case msg.GetBotInvokeMessage() != nil:
			msg = msg.GetBotInvokeMessage().GetMessage()
		default:
			return msg
		}
	}
	return msg
}

func rupaContextInfo(msg *waE2E.Message) *waE2E.ContextInfo {
	if msg == nil {
		return nil
	}
	if ext := msg.GetExtendedTextMessage(); ext != nil {
		return ext.GetContextInfo()
	}
	if img := msg.GetImageMessage(); img != nil {
		return img.GetContextInfo()
	}
	if vid := msg.GetVideoMessage(); vid != nil {
		return vid.GetContextInfo()
	}
	if audio := msg.GetAudioMessage(); audio != nil {
		return audio.GetContextInfo()
	}
	if st := msg.GetStickerMessage(); st != nil {
		return st.GetContextInfo()
	}
	if doc := msg.GetDocumentMessage(); doc != nil {
		return doc.GetContextInfo()
	}
	return nil
}

func rupaContactDisplayName(ctx *core.Context, candidates ...string) string {
	if ctx == nil || ctx.Store == nil {
		return ""
	}
	try := func(c map[string]any) string {
		for _, k := range []string{"verifiedName", "name", "notify"} {
			if v, ok := c[k].(string); ok && strings.TrimSpace(v) != "" {
				return v
			}
		}
		return ""
	}
	for _, cand := range candidates {
		if cand == "" {
			continue
		}
		if c, ok := ctx.Store.Get(cand); ok {
			if name := try(c); name != "" {
				return name
			}
		}
	}
	candidateUsers := map[string]bool{}
	for _, cand := range candidates {
		if norm, ok := rupaNormalizeUserJIDString(cand); ok {
			if j, err := types.ParseJID(norm); err == nil {
				candidateUsers[j.User] = true
			}
		}
	}
	for key, contact := range ctx.Store.Snapshot() {
		if strings.TrimSpace(key) == "" {
			continue
		}
		matched := false
		for _, alias := range rupaContactAliasJIDs(key, contact) {
			if j, err := types.ParseJID(alias); err == nil && candidateUsers[j.User] {
				matched = true
				break
			}
		}
		if matched {
			if name := try(contact); name != "" {
				return name
			}
		}
	}
	return ""
}

func rupaAuthorLabel(ctx *core.Context, jid string) string {
	if ctx == nil {
		return "(" + jid + ")"
	}
	clean := rupaNormalizeChatJIDString(jid)
	real := clean
	if canonical := rupaCanonicalUserJIDString(ctx, ctx.Store, clean); canonical != "" {
		real = canonical
	}
	name := rupaContactDisplayName(ctx, clean, real)
	if name == "" {
		name = real
	}
	return name + " (@" + real + ")"
}

func rupaStamp(t time.Time) string {
	if t.IsZero() {
		t = time.Now()
	}
	return t.Format("15:04")
}

func rupaSweepHistoryLocked(now time.Time) {
	if now.IsZero() {
		now = time.Now()
	}
	for chat, entries := range rupaHistory {
		if len(entries) == 0 {
			delete(rupaHistory, chat)
			continue
		}
		cut := 0
		for cut < len(entries) && !entries[cut].At.IsZero() && now.Sub(entries[cut].At) > rupaHistMaxAge {
			cut++
		}
		if cut > 0 {
			entries = entries[cut:]
			if len(entries) == 0 {
				delete(rupaHistory, chat)
				continue
			}
			rupaHistory[chat] = entries
		}
	}
	if len(rupaHistory) <= rupaHistMaxChats {
		return
	}
	type chatLast struct {
		chat string
		last time.Time
	}
	list := make([]chatLast, 0, len(rupaHistory))
	for chat, entries := range rupaHistory {
		last := time.Time{}
		if len(entries) > 0 {
			last = entries[len(entries)-1].At
		}
		list = append(list, chatLast{chat: chat, last: last})
	}
	sort.Slice(list, func(i, j int) bool {
		if !list[i].last.Equal(list[j].last) {
			return list[i].last.Before(list[j].last)
		}
		return list[i].chat < list[j].chat
	})
	for _, item := range list {
		if len(rupaHistory) <= rupaHistMaxChats {
			break
		}
		delete(rupaHistory, item.chat)
	}
}

func rupaSweepHistory(now time.Time) {
	rupaHistoryMu.Lock()
	rupaSweepHistoryLocked(now)
	rupaHistoryMu.Unlock()
}

func rupaCacheHistory(chat string, e rupaHistoryEntry) {
	chat = rupaNormalizeChatJIDString(chat)
	if chat == "" {
		return
	}
	rupaHistoryMu.Lock()
	defer rupaHistoryMu.Unlock()
	history := rupaHistory[chat]
	if e.StanzaID != "" {
		for i := range history {
			if history[i].StanzaID == e.StanzaID {
				history[i] = e
				rupaHistory[chat] = history
				return
			}
		}
	}
	history = append(history, e)
	if len(history) > rupaHistLimit {
		history = history[len(history)-rupaHistLimit:]
	}
	rupaHistory[chat] = history
	if len(rupaHistory) > rupaHistMaxChats {
		rupaSweepHistoryLocked(time.Now())
	}
}

func rupaFindStanza(chat, id string) (rupaHistoryEntry, bool) {
	chat = rupaNormalizeChatJIDString(chat)
	if chat == "" || id == "" {
		return rupaHistoryEntry{}, false
	}
	rupaHistoryMu.Lock()
	defer rupaHistoryMu.Unlock()
	for _, e := range rupaHistory[chat] {
		if e.StanzaID == id {
			return e, true
		}
	}
	return rupaHistoryEntry{}, false
}

func rupaVisionDescribe(data []byte, prompt string) string {
	if len(data) == 0 || rupaVision == nil || !llmAvailable() {
		return "[no se pudo cargar]"
	}
	if desc, _ := rupaVisionOnce(data, prompt); desc != "" {
		return desc
	}
	return "[no se pudo cargar]"
}

func rupaTranscribe(data []byte, seconds uint32) string {
	fail := fmt.Sprintf("[NOTA DE VOZ (%ds) — no se pudo transcribir el audio]", seconds)
	if len(data) == 0 {
		return fail
	}
	text, err := transTranscribir(data)
	if err != nil || strings.TrimSpace(text) == "" {
		return fail
	}
	return strings.TrimSpace(text)
}

// rupaTranscribeMsg comparte la transcripción con unread cuando el mensaje
// tiene ID: un solo consumidor descarga/transcribe y el resto reutiliza.
func rupaTranscribeMsg(msg *events.Message, audio *waE2E.AudioMessage, data []byte, seconds uint32) string {
	fail := fmt.Sprintf("[NOTA DE VOZ (%ds) — no se pudo transcribir el audio]", seconds)
	if len(data) == 0 {
		return fail
	}
	text, err := unreadTranscribeSharedFn(msg, audio, func() (string, error) {
		return transTranscribir(data)
	})
	if err != nil || strings.TrimSpace(text) == "" {
		return fail
	}
	return strings.TrimSpace(text)
}

func rupaVideoHasAudio(path string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "ffprobe", "-v", "error", "-select_streams", "a",
		"-show_entries", "stream=codec_type", "-of", "csv=p=0", path).Output()
	return err == nil && strings.Contains(string(out), "audio")
}

func rupaExtractAudio(path string) ([]byte, time.Duration, error) {
	dur, _ := stickerProbeFile(path)
	dir, err := os.MkdirTemp("", "rupa_vid_")
	if err != nil {
		return nil, 0, err
	}
	defer os.RemoveAll(dir)
	out := filepath.Join(dir, "a.ogg")
	if err := stickerRunFFmpeg("-y", "-i", path, "-vn", "-map", "0:a:0",
		"-c:a", "libopus", "-ac", "1", "-ar", "48000", out); err != nil {
		return nil, 0, err
	}
	data, err := os.ReadFile(out)
	return data, time.Duration(dur * float64(time.Second)), err
}

// rupaBuildLine construye la línea enriquecida y devuelve bytes del sticker si aplica.
func rupaBuildLine(ctx *core.Context, msg *events.Message, download func(*waE2E.Message) ([]byte, error)) (string, []byte) {
	plain := rupaUnwrapMessage(msg.Message)
	dl := func(m *waE2E.Message) []byte { b, _ := download(m); return b }
	chatKey := rupaNormalizeChatJIDString(msg.Info.Chat.String())
	jid := rupaNormalizeChatJIDString(msg.Info.Sender.String())
	if canonical := rupaCanonicalUserJIDString(ctx, ctx.Store, jid); canonical != "" {
		jid = canonical
	}
	label := rupaAuthorLabel(ctx, jid)
	stamp := rupaStamp(msg.Info.Timestamp)
	stanza := msg.Info.ID

	quoted := ""
	if ci := rupaContextInfo(plain); ci != nil && ci.GetQuotedMessage() != nil {
		cached := false
		if stanzaID := ci.GetStanzaID(); stanzaID != "" {
			if e, ok := rupaFindStanza(chatKey, stanzaID); ok {
				quoted = fmt.Sprintf(" [respondiendo a %s (%s: %q)]", e.Name, e.Kind, e.Content)
				cached = true
			}
		}
		if !cached {
			q := rupaUnwrapMessage(ci.GetQuotedMessage())
			qAuthor := ci.GetParticipant()
			qName := rupaAuthorLabel(ctx, qAuthor)
			qText := core.ExtractText(q)
			qKind := "TEXTO"
			if q.GetImageMessage() != nil {
				qKind = "IMAGEN"
				qText = rupaVisionDescribe(dl(q), rupaGetConfig().VisionImagePrompt)
			} else if q.GetStickerMessage() != nil {
				qKind = "STICKER"
				qText = rupaVisionDescribe(dl(q), rupaGetConfig().VisionStickerPrompt)
			} else if q.GetAudioMessage() != nil {
				qKind = "AUDIO"
				qText = rupaTranscribeFn(dl(q), q.GetAudioMessage().GetSeconds())
			} else if q.GetVideoMessage() != nil {
				qKind = "VIDEO"
				qText = rupaDescribeVideo(ctx, q, download)
			}
			quoted = fmt.Sprintf(" [respondiendo a %s (%s: %q)]", qName, qKind, qText)
		}
	}

	caption := strings.TrimSpace(core.ExtractText(plain))
	text := caption
	var stickerBytes []byte
	switch {
	case plain.GetImageMessage() != nil:
		text = "[IMAGEN ADJUNTA]: " + rupaVisionDescribe(dl(plain), rupaGetConfig().VisionImagePrompt)
		if caption != "" {
			text += " | Caption: " + caption
		}
	case plain.GetStickerMessage() != nil:
		stickerBytes = dl(plain)
		text = "[STICKER]: " + rupaVisionDescribe(stickerBytes, rupaGetConfig().VisionStickerPrompt)
	case plain.GetAudioMessage() != nil:
		data := dl(plain)
		trans := rupaTranscribeMsg(msg, plain.GetAudioMessage(), data, plain.GetAudioMessage().GetSeconds())
		if strings.HasPrefix(trans, "[NOTA DE VOZ (") {
			text = trans
		} else {
			text = fmt.Sprintf("[NOTA DE VOZ — transcripción]: %q", trans)
		}
	case plain.GetVideoMessage() != nil:
		text = rupaDescribeVideo(ctx, plain, download)
		if caption != "" {
			text += " | Caption: " + caption
		}
	}
	if strings.TrimSpace(text) == "" {
		return "", stickerBytes
	}
	line := fmt.Sprintf("[%s] %s%s: %s", stamp, label, quoted, text)
	kind := "TEXTO"
	if strings.Contains(line, "[IMAGEN") {
		kind = "IMAGEN"
	} else if strings.Contains(line, "[STICKER]") {
		kind = "STICKER"
	} else if strings.Contains(line, "[NOTA DE VOZ") || strings.Contains(line, "[VIDEO CON AUDIO") {
		kind = "AUDIO"
	}
	rupaCacheHistory(chatKey, rupaHistoryEntry{
		StanzaID: stanza, Author: jid, Name: label, Kind: kind, Content: text, At: time.Now(),
	})
	return line, stickerBytes
}

func rupaDescribeVideo(ctx *core.Context, plain *waE2E.Message, download func(*waE2E.Message) ([]byte, error)) string {
	_ = ctx
	dl := func(m *waE2E.Message) []byte { b, _ := download(m); return b }
	data := dl(plain)
	if len(data) == 0 {
		return "[VIDEO: no se pudo cargar]"
	}
	dir, err := os.MkdirTemp("", "rupa_vid_")
	if err != nil {
		return "[VIDEO: no se pudo cargar]"
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "v.mp4")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		return "[VIDEO: no se pudo cargar]"
	}
	if !rupaVideoHasAudioFn(path) {
		return "[VIDEO MUDO: ignorado]"
	}
	audio, dur, err := rupaExtractAudioFn(path)
	if err == nil && len(audio) > 0 {
		seconds := int(dur / time.Second)
		return fmt.Sprintf("[VIDEO CON AUDIO (%ds) — transcripción]: %q", seconds, rupaTranscribeFn(audio, uint32(seconds)))
	}
	return "[VIDEO CON AUDIO: transcripción no disponible]"
}

func rupaDownloadSub(ctx *core.Context, m *waE2E.Message) ([]byte, error) {
	if ctx == nil || ctx.Client == nil || m == nil {
		return nil, nil
	}
	var target any
	switch {
	case m.GetImageMessage() != nil:
		target = m.GetImageMessage()
	case m.GetStickerMessage() != nil:
		target = m.GetStickerMessage()
	case m.GetAudioMessage() != nil:
		target = m.GetAudioMessage()
	case m.GetVideoMessage() != nil:
		target = m.GetVideoMessage()
	default:
		return nil, nil
	}
	c, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var data []byte
	var err error
	switch t := target.(type) {
	case *waE2E.ImageMessage:
		data, err = ctx.Client.Download(c, t)
	case *waE2E.StickerMessage:
		data, err = ctx.Client.Download(c, t)
	case *waE2E.AudioMessage:
		data, err = ctx.Client.Download(c, t)
	case *waE2E.VideoMessage:
		data, err = ctx.Client.Download(c, t)
	}
	if err != nil {
		return nil, err
	}
	if len(data) > rupaMaxMediaBytes {
		return nil, fmt.Errorf("medio excede %d bytes", rupaMaxMediaBytes)
	}
	return data, nil
}

// rupaMaxMediaBytes acota lo que Rupa descarga para visión/transcripción.
const rupaMaxMediaBytes = 32 << 20
