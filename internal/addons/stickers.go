package addons

import (
	"fmt"
	"log/slog"
	"math"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types/events"

	"whatsbot-go/internal/core"
	"whatsbot-go/internal/store"
)

func init() {
	core.Register(Stickers{})
	core.RegisterBackground("stickers", stickersInit)
}

const (
	stickersStaticLimit   = 100000
	stickersAnimatedLimit = 1000000
	stickersCollectionTTL = 2 * time.Minute
)

var stickersCmds = map[string]bool{"st": true, "sticker": true, "s": true}

// stickersApplyExif inyecta el pack name / publisher sin superar el límite real.
func stickersApplyExif(webp []byte, limit int) []byte {
	if len(webp) == 0 {
		return webp
	}
	if out := saApplyExif(webp); len(out) > 0 && len(out) <= limit {
		return out
	}
	return webp
}

// Inyectables para pruebas.
var (
	stickersExec            = exec.CommandContext
	stickersProbe           = stickersProbeDefault
	stickersMkdirTemp       = func(string, string) (string, error) { return stickerNewWorkDir() }
	stickersRemoveAll       = os.RemoveAll
	stickersNow             = time.Now
	stickersRandN           = rand.IntN
	stickersDownloadCurrent = func(ctx *core.Context) ([]byte, string, error) {
		data, err := ctx.DownloadMedia()
		if err != nil {
			return nil, "", err
		}
		return data, stickersMimetypeOf(ctx.Message.Message), nil
	}
	stickersDownloadQuoted = func(ctx *core.Context) ([]byte, string, error) {
		data, err := ctx.DownloadQuoted()
		if err != nil {
			return nil, "", err
		}
		return data, stickersMimetypeOf(ctx.QuotedMessage()), nil
	}
)

type stickersBuffer struct {
	Buffer            []byte
	Mimetype          string
	IsAnimatedSticker bool
}

type stickersSession struct {
	Buffers  []stickersBuffer
	Args     []string
	IsActive bool
	Client   *whatsmeow.Client
	Invoker  *events.Message
	Timer    *time.Timer
}

type stickersArgs struct {
	Crop    bool
	Reverse bool
	Stretch bool
	Shape   string
	Mode    string
}

var (
	stickersMu       sync.Mutex
	stickersSessions = make(map[string]*stickersSession)

	stickersPrefixMu     sync.Mutex
	stickersPrefixCache  []string
	stickersPrefixCached time.Time
)

// Stickers porta addons/stickers.js: .st/.sticker/.s.
type Stickers struct{}

// Commands cumple core.Addon.
func (Stickers) Commands() []string { return []string{"st", "sticker", "s"} }
func (Stickers) IsHeavy() bool      { return true }

// Handle replica el handler original, incluido el modo colección ('a').
func (Stickers) Handle(ctx *core.Context) error {
	if ctx == nil {
		return nil
	}
	normalizedArgs := stickersNormalizeArgs(ctx.Args)
	jid := ctx.ChatJID().String()

	if stickersHas(normalizedArgs, "a") {
		argsWithoutA := make([]string, 0, len(normalizedArgs))
		for _, a := range normalizedArgs {
			if a != "a" {
				argsWithoutA = append(argsWithoutA, a)
			}
		}

		stickersMu.Lock()
		if prev, ok := stickersSessions[jid]; ok {
			if prev.Timer != nil {
				prev.Timer.Stop()
			}
			delete(stickersSessions, jid)
		}
		session := &stickersSession{
			Args:     argsWithoutA,
			IsActive: true,
			Client:   ctx.Client,
			Invoker:  ctx.Message,
		}
		stickersSessions[jid] = session
		stickersMu.Unlock()

		session.Timer = time.AfterFunc(stickersCollectionTTL, func() {
			stickersMu.Lock()
			session.IsActive = false
			if stickersSessions[jid] == session {
				delete(stickersSessions, jid)
			}
			stickersMu.Unlock()
			stickersProcessCollection(session, jid)
		})

		if err := ctx.SendQuoted(core.TextMessage("📦 Modo colección activado. Envíame imágenes, vídeos o stickers durante el próximo minuto. Cada archivo se convertirá en un sticker individual con los filtros indicados."), ctx.Message); err != nil {
			return err
		}
		return ctx.React("⏳")
	}

	parsed := stickersParseArgs(normalizedArgs)

	if stickersIsViewOnce(ctx.Message.Message) {
		return ctx.React("🚫")
	}

	if err := ctx.React("⏳"); err != nil {
		return err
	}

	data, mimetype, isAnimatedSticker, _ := stickersExtract(ctx)
	if len(data) < 100 || mimetype == "" || (!strings.HasPrefix(mimetype, "image/") && !strings.HasPrefix(mimetype, "video/")) {
		return ctx.React("❓")
	}

	isGif := mimetype == "image/gif"
	isVideo := strings.HasPrefix(mimetype, "video/")
	isAnimatedInput := isGif || isVideo || isAnimatedSticker
	uniqueID := stickersUniqueID()

	var final []byte
	var err error
	if !isAnimatedInput {
		ext := "jpg"
		if strings.Contains(mimetype, "webp") {
			ext = "webp"
		}
		final, err = stickersProcessStatic(data, parsed.Crop, parsed.Shape, "", uniqueID, stickersStaticLimit, ext, parsed.Stretch)
	} else {
		ext := "mp4"
		if isGif {
			ext = "gif"
		} else if isAnimatedSticker {
			ext = "webp"
		}
		final, err = stickersProcessAnimated(data, parsed.Mode, parsed.Crop, parsed.Reverse, parsed.Shape, "", uniqueID, ext, stickersAnimatedLimit, isGif, parsed.Stretch)
	}
	if err != nil {
		slog.Error("Error en addon de stickers", "error", err)
		return ctx.React("❌")
	}

	limit := stickersStaticLimit
	if isAnimatedInput {
		limit = stickersAnimatedLimit
	}
	final = stickersApplyExif(final, limit)
	if len(final) == 0 || len(final) > limit {
		return ctx.React("❌")
	}

	if err := ctx.SendSticker(final, isAnimatedInput); err != nil {
		return err
	}
	return ctx.React("✅")
}

// ─── Parseo de argumentos y estado ──────────────────────────────────────────

func stickersNormalizeArgs(args []string) []string {
	out := make([]string, 0, len(args))
	for _, a := range args {
		for _, part := range strings.Fields(strings.ToLower(a)) {
			out = append(out, part)
		}
	}
	return out
}

func stickersHas(args []string, v string) bool {
	for _, a := range args {
		if a == v {
			return true
		}
	}
	return false
}

func stickersParseArgs(args []string) stickersArgs {
	out := stickersArgs{Mode: "default", Shape: "none"}
	out.Crop = stickersHas(args, "crop") || stickersHas(args, "c")
	out.Reverse = stickersHas(args, "reverse") || stickersHas(args, "r")
	out.Stretch = stickersHas(args, "e") || stickersHas(args, "estirar")
	for _, a := range args {
		if a == "spherical" || a == "s" {
			out.Shape = "spherical"
			break
		}
		if a == "border" || a == "b" {
			out.Shape = "border"
			break
		}
	}
	for _, a := range args {
		if a == "h" || a == "high" {
			out.Mode = "high"
			break
		}
		if a == "f" || a == "fluid" {
			out.Mode = "fluid"
			break
		}
	}
	if out.Shape == "spherical" {
		out.Crop = true
	}
	return out
}

func stickersUniqueID() string {
	return fmt.Sprintf("%d_%05d", stickersNow().UnixNano(), stickersRandN(100000))
}

// ─── Descarga de medios ─────────────────────────────────────────────────────

func stickersMimetypeOf(msg *waE2E.Message) string {
	if msg == nil {
		return ""
	}
	switch {
	case msg.GetImageMessage() != nil:
		return msg.GetImageMessage().GetMimetype()
	case msg.GetVideoMessage() != nil:
		return msg.GetVideoMessage().GetMimetype()
	case msg.GetDocumentMessage() != nil:
		return msg.GetDocumentMessage().GetMimetype()
	case msg.GetStickerMessage() != nil:
		return msg.GetStickerMessage().GetMimetype()
	}
	return ""
}

func stickersExtract(ctx *core.Context) (data []byte, mimetype string, isAnimatedSticker bool, err error) {
	if ctx.Message != nil && ctx.Message.Message != nil {
		m := ctx.Message.Message
		if m.GetImageMessage() != nil || m.GetVideoMessage() != nil || m.GetDocumentMessage() != nil || m.GetStickerMessage() != nil {
			data, mimetype, err = stickersDownloadCurrent(ctx)
			isAnimatedSticker = m.GetStickerMessage().GetIsAnimated() ||
				(strings.Contains(mimetype, "webp") && saWebPIsAnimated(data))
			return
		}
	}
	quoted := ctx.QuotedMessage()
	if quoted == nil {
		return nil, "", false, nil
	}
	if quoted.GetImageMessage() == nil && quoted.GetVideoMessage() == nil && quoted.GetDocumentMessage() == nil && quoted.GetStickerMessage() == nil {
		return nil, "", false, nil
	}
	data, mimetype, err = stickersDownloadQuoted(ctx)
	if err != nil {
		return nil, "", false, err
	}
	isAnimatedSticker = quoted.GetStickerMessage().GetIsAnimated() ||
		(strings.Contains(mimetype, "webp") && saWebPIsAnimated(data))
	return data, mimetype, isAnimatedSticker, nil
}

func stickersIsViewOnce(msg *waE2E.Message) bool {
	if msg == nil {
		return false
	}
	if msg.GetImageMessage().GetViewOnce() || msg.GetVideoMessage().GetViewOnce() {
		return true
	}
	return msg.GetViewOnceMessage() != nil || msg.GetViewOnceMessageV2() != nil
}

// stickersAddToSession añade un medio a la colección activa (usado por el listener).
const (
	stickersMaxCollectionItems = 60
	stickersMaxCollectionBytes = 200 << 20
)

func stickersAddToSession(jid string, data []byte, mimetype string, animated bool) bool {
	stickersMu.Lock()
	defer stickersMu.Unlock()
	session, ok := stickersSessions[jid]
	if !ok || !session.IsActive {
		return false
	}
	if len(session.Buffers) >= stickersMaxCollectionItems {
		return false
	}
	total := 0
	for _, item := range session.Buffers {
		total += len(item.Buffer)
	}
	if total+len(data) > stickersMaxCollectionBytes {
		return false
	}
	session.Buffers = append(session.Buffers, stickersBuffer{Buffer: data, Mimetype: mimetype, IsAnimatedSticker: animated})
	return true
}

// ─── Colección ──────────────────────────────────────────────────────────────

func stickersProcessCollection(session *stickersSession, jid string) {
	stickersMu.Lock()
	buffers := append([]stickersBuffer(nil), session.Buffers...)
	args := append([]string(nil), session.Args...)
	client := session.Client
	invoker := session.Invoker
	session.Buffers = nil
	session.IsActive = false
	stickersMu.Unlock()

	ctx := &core.Context{Client: client, Message: invoker}
	if len(buffers) == 0 {
		_ = ctx.SendText("❌ No se recibieron archivos durante la colección.")
		return
	}

	parsed := stickersParseArgs(args)

	processed := 0
	for i := range buffers {
		item := &buffers[i]
		isGif := item.Mimetype == "image/gif"
		isVideo := strings.HasPrefix(item.Mimetype, "video/")
		isAnimatedInput := isGif || isVideo || item.IsAnimatedSticker
		uniqueID := stickersUniqueID()

		var final []byte
		var err error
		if !isAnimatedInput {
			ext := "jpg"
			if strings.Contains(item.Mimetype, "webp") {
				ext = "webp"
			}
			final, err = stickersProcessStatic(item.Buffer, parsed.Crop, parsed.Shape, "", uniqueID, stickersStaticLimit, ext, parsed.Stretch)
		} else {
			ext := "mp4"
			if isGif {
				ext = "gif"
			} else if item.IsAnimatedSticker {
				ext = "webp"
			}
			final, err = stickersProcessAnimated(item.Buffer, parsed.Mode, parsed.Crop, parsed.Reverse, parsed.Shape, "", uniqueID, ext, stickersAnimatedLimit, isGif, parsed.Stretch)
		}
		item.Buffer = nil

		limit := stickersStaticLimit
		if isAnimatedInput {
			limit = stickersAnimatedLimit
		}
		if err != nil {
			slog.Error("Error procesando un elemento de la colección", "error", err)
			_ = ctx.SendText("❌ Error al procesar uno de los archivos.")
			continue
		}
		final = stickersApplyExif(final, limit)
		if len(final) == 0 || len(final) > limit {
			_ = ctx.SendText(fmt.Sprintf("⚠️ Un archivo supera el límite de tamaño (%d KB) y no se pudo procesar.", limit/1000))
			continue
		}
		if err := ctx.SendSticker(final, isAnimatedInput); err != nil {
			slog.Error("Error enviando sticker de la colección", "error", err)
			continue
		}
		processed++
	}
	_ = ctx.SendText(fmt.Sprintf("✅ Colección completada. Se generaron %d stickers.", processed))
}

// ─── Filtros y fps ──────────────────────────────────────────────────────────

func stickersFilterChain(isCrop bool, shapeMode string, isStretch bool) string {
	return stickerVisualFilter(isCrop, shapeMode, isStretch)
}

func stickersCalcTargetFps(mode string, duration, sourceFps float64) int {
	return stickerCalcMode(mode, duration, sourceFps).FPS
}

// stickersProbeDefault usa ffprobe con recursos y timeout acotados.
func stickersProbeDefault(filePath string) (float64, int) {
	return stickerProbeFile(filePath)
}

// ─── Construcción de argumentos ffmpeg ──────────────────────────────────────

func stickersStaticArgs(input, output, filter string, q int) []string {
	return []string{
		"-y", "-err_detect", "ignore_err", "-i", input,
		"-vcodec", "libwebp", "-lossless", "0", "-q:v", strconv.Itoa(q),
		"-compression_level", "6", "-an", "-vf", filter, output,
	}
}

func stickersExtractFramesArgs(input, framesPattern string, fps int, trim float64, filter, ext string) []string {
	args := []string{"-y"}
	if ext == "webp" {
		args = append(args, "-vcodec", "libwebp_anim")
	}
	args = append(args, "-err_detect", "ignore_err", "-i", input, "-t", strconv.FormatFloat(trim, 'f', -1, 64),
		"-c:v", "png", "-pix_fmt", "rgba", "-vf", fmt.Sprintf("fps=%d,%s", fps, filter), framesPattern)
	return args
}

func stickersEncodeArgs(framesPattern, output string, fps, q int) []string {
	return []string{
		"-y", "-framerate", strconv.Itoa(fps), "-i", framesPattern,
		"-c:v", "libwebp", "-lossless", "0", "-q:v", strconv.Itoa(q),
		"-compression_level", "4", "-loop", "0", "-an", output,
	}
}

// ─── Procesamiento estático ─────────────────────────────────────────────────

func stickersProcessStatic(buffer []byte, isCrop bool, shapeMode, diskDir, uniqueID string, sizeLimit int, ext string, isStretch bool) ([]byte, error) {
	_ = diskDir
	workDir, err := stickerNewWorkDir()
	if err != nil {
		return nil, err
	}
	defer stickerRemoveWorkDir(workDir)

	inputPath := filepath.Join(workDir, "in_"+uniqueID+"."+ext)
	outputPath := filepath.Join(workDir, "out_"+uniqueID+".webp")
	if err := os.WriteFile(inputPath, buffer, 0o600); err != nil {
		return nil, err
	}
	filter := stickerVisualFilter(isCrop, shapeMode, isStretch)
	mask := stickerMaskKind(shapeMode)
	budget := sizeLimit - saExifReserve()
	if budget < sizeLimit/4 {
		budget = sizeLimit / 4
	}
	return stickerEncodeStaticFile(inputPath, outputPath, filter, mask, stickerMaskBeforePad(shapeMode, isCrop, isStretch), budget, workDir)
}

// ─── Procesamiento animado ──────────────────────────────────────────────────

func stickersProcessAnimated(buffer []byte, mode string, isCrop, isReverse bool, shapeMode, diskDir, uniqueID, ext string, sizeLimit int, isGif, isStretch bool) ([]byte, error) {
	_ = diskDir
	_ = isGif
	workDir, err := stickerNewWorkDir()
	if err != nil {
		return nil, err
	}
	defer stickerRemoveWorkDir(workDir)

	inputPath := filepath.Join(workDir, "in_"+uniqueID+"."+ext)
	outputPath := filepath.Join(workDir, "out_"+uniqueID+".webp")
	framesDir := filepath.Join(workDir, "frames")
	if err := os.WriteFile(inputPath, buffer, 0o600); err != nil {
		return nil, err
	}

	sourceDuration, sourceFps := stickersProbe(inputPath)
	if strings.EqualFold(ext, "webp") {
		if frames, seconds := stickerWebPMeta(inputPath); frames > 0 && seconds > 0 {
			sourceDuration = seconds
			sourceFps = int(math.Round(float64(frames) / seconds))
		}
	}
	if sourceDuration <= 0 {
		sourceDuration = 5
	}
	if sourceFps <= 0 {
		sourceFps = 30
	}
	trimDuration := math.Min(sourceDuration, 9.9)
	if isReverse {
		trimDuration = math.Min(sourceDuration, 4.9)
	}
	expectedFinalDuration := trimDuration
	if isReverse {
		expectedFinalDuration = trimDuration * 2
	}
	prof := stickerCalcMode(mode, expectedFinalDuration, float64(sourceFps))

	budget := sizeLimit - saExifReserve()
	if budget < sizeLimit/4 {
		budget = sizeLimit / 4
	}
	return stickerEncodeAnimatedFile(stickerAnimatedOptions{
		InputPath:     inputPath,
		OutputPath:    outputPath,
		FramesDir:     framesDir,
		WorkDir:       workDir,
		Filter:        stickerVisualFilter(isCrop, shapeMode, isStretch),
		MaskKind:      stickerMaskKind(shapeMode),
		MaskBeforePad: stickerMaskBeforePad(shapeMode, isCrop, isStretch),
		FPS:           prof.FPS,
		Start:         0,
		Duration:      trimDuration,
		Reverse:       isReverse,
		Budget:        budget,
		StartQ:        prof.StartQ,
		MinQ:          prof.MinQ,
		MaxQ:          prof.MaxQ,
		LowRatio:      prof.LowRatio,
	})
}

// stickersReverseFrameSequence replica el mapeo de frames del original.
func stickersReverseFrameSequence(total int) []int {
	if total <= 0 {
		return nil
	}
	mapped := make([]int, 0, total)
	current := 0.0
	for current < float64(total-1) {
		mapped = append(mapped, int(math.Round(current)))
		progress := current / float64(total)
		speed := 1.0
		if progress <= 0.25 {
			t := progress / 0.25
			speed = 0.6 + 0.4*math.Sin(t*math.Pi/2)
		} else if progress >= 0.75 {
			t := (progress - 0.75) / 0.25
			speed = 1.0 + 0.4*(1-math.Cos(t*math.Pi/2))
		}
		current += speed
	}
	if len(mapped) == 0 || mapped[len(mapped)-1] != total-1 {
		mapped = append(mapped, total-1)
	}
	final := append([]int(nil), mapped...)
	for i := len(mapped) - 2; i >= 0; i-- {
		final = append(final, mapped[i])
	}
	return final
}

func stickersReverseFrames(framesDir string) error {
	entries, err := os.ReadDir(framesDir)
	if err != nil {
		return err
	}
	frames := make([]string, 0)
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "frame_") {
			frames = append(frames, e.Name())
		}
	}
	sort.Strings(frames)
	seq := stickersReverseFrameSequence(len(frames))
	for i, srcIdx := range seq {
		if srcIdx < 0 || srcIdx >= len(frames) {
			continue
		}
		src := filepath.Join(framesDir, frames[srcIdx])
		dst := filepath.Join(framesDir, fmt.Sprintf("loop_%04d.png", i+1))
		if err := os.Link(src, dst); err == nil {
			continue
		}
		data, err := os.ReadFile(src)
		if err != nil {
			return err
		}
		if err := os.WriteFile(dst, data, 0o600); err != nil {
			return err
		}
	}
	for _, f := range frames {
		_ = os.Remove(filepath.Join(framesDir, f))
	}
	return nil
}

// ─── Prefijos y listener de colección ───────────────────────────────────────

func stickersGetPrefixes() []string {
	stickersPrefixMu.Lock()
	defer stickersPrefixMu.Unlock()
	now := time.Now()
	if stickersPrefixCache != nil && now.Sub(stickersPrefixCached) < 10*time.Second {
		return stickersPrefixCache
	}
	prefixes := []string{",", "!", "/"}
	var cfg struct {
		Prefixes []string `json:"prefixes"`
	}
	if err := core.ReadJSON(core.DataPath("assets", "config.json"), &cfg); err == nil && len(cfg.Prefixes) > 0 {
		prefixes = cfg.Prefixes
	}
	stickersPrefixCache = prefixes
	stickersPrefixCached = now
	return prefixes
}

func stickersIsStickerCommand(text string) bool {
	if text == "" {
		return false
	}
	for _, p := range stickersGetPrefixes() {
		if p == "" || !strings.HasPrefix(text, p) {
			continue
		}
		rest := strings.TrimSpace(text[len(p):])
		fields := strings.Fields(rest)
		if len(fields) == 0 {
			continue
		}
		if stickersCmds[strings.ToLower(fields[0])] {
			return true
		}
	}
	return false
}

func stickersInit(client *whatsmeow.Client, st *store.Store) error {
	stickerSweepStart()
	if client == nil {
		return nil
	}
	client.AddEventHandler(func(evt any) {
		msg, ok := evt.(*events.Message)
		if !ok || msg == nil || msg.Message == nil {
			return
		}
		text := core.ExtractText(msg.Message)
		if stickersIsStickerCommand(text) {
			return
		}
		jid := msg.Info.Chat.String()
		stickersMu.Lock()
		session, ok := stickersSessions[jid]
		active := ok && session.IsActive
		stickersMu.Unlock()
		if !active {
			return
		}

		ctx := &core.Context{Client: client, Message: msg}
		data, mimetype, animated, err := stickersExtract(ctx)
		if err != nil || len(data) <= 100 || mimetype == "" {
			return
		}
		if !strings.HasPrefix(mimetype, "image/") && !strings.HasPrefix(mimetype, "video/") {
			return
		}
		if stickersAddToSession(jid, data, mimetype, animated) {
			_ = ctx.React("📥")
		}
	})
	return nil
}

func stickersResetSessions() {
	stickersMu.Lock()
	for _, s := range stickersSessions {
		if s.Timer != nil {
			s.Timer.Stop()
		}
	}
	stickersSessions = make(map[string]*stickersSession)
	stickersMu.Unlock()
}
