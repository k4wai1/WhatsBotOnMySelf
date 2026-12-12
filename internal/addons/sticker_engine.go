package addons

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"log/slog"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"whatsbot-go/internal/core"
)

const (
	stickerTempRootName  = "whatsbot-stickers"
	stickerTempMaxAge    = 10 * time.Minute
	stickerFFmpegTimeout = 60 * time.Second
	stickerProbeTimeout  = 30 * time.Second
	stickerMaskSize      = 512
)

var (
	stickerSweepOnce sync.Once
	stickerMaskMu    sync.Mutex
	stickerMaskCache = map[string][]byte{}
)

// ─── Directorios de trabajo y limpieza ─────────────────────────────────────

func stickerTempRoot() string { return filepath.Join(os.TempDir(), stickerTempRootName) }

func stickerNewWorkDir() (string, error) {
	root := stickerTempRoot()
	if err := os.MkdirAll(root, 0o700); err != nil {
		return "", err
	}
	return os.MkdirTemp(root, "run-")
}

func stickerRemoveWorkDir(dir string) {
	if dir != "" {
		_ = os.RemoveAll(dir)
	}
}

// stickerSweepStart lanza el barrido al arrancar y cada 10 minutos.
func stickerSweepStart() {
	stickerSweepOnce.Do(func() {
		stickerSweepNow()
		go func() {
			ticker := time.NewTicker(stickerTempMaxAge)
			defer ticker.Stop()
			for range ticker.C {
				stickerSweepNow()
			}
		}()
	})
}

// stickerSweepNow elimina restos antiguos de este bot y de versiones previas.
func stickerSweepNow() {
	cutoff := time.Now().Add(-stickerTempMaxAge)
	sweepDir(stickerTempRoot(), cutoff, func(string) bool { return true })

	legacy := []string{
		filepath.Join(os.TempDir(), "stk_*"),
		filepath.Join(os.TempDir(), "sa_*"),
	}
	for _, pattern := range legacy {
		paths, _ := filepath.Glob(pattern)
		for _, path := range paths {
			removeIfOlder(path, cutoff)
		}
	}

	cache := cacheDirPath()
	legacyCache := []string{
		filepath.Join(cache, "in_static_*"),
		filepath.Join(cache, "out_static_*"),
	}
	for _, pattern := range legacyCache {
		paths, _ := filepath.Glob(pattern)
		for _, path := range paths {
			removeIfOlder(path, cutoff)
		}
	}
}

func cacheDirPath() string { return core.DataPath("cache") }

func sweepDir(dir string, cutoff time.Time, keep func(string) bool) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if !keep(entry.Name()) {
			continue
		}
		removeIfOlder(filepath.Join(dir, entry.Name()), cutoff)
	}
}

func removeIfOlder(path string, cutoff time.Time) {
	info, err := os.Lstat(path)
	if err != nil {
		return
	}
	if info.ModTime().After(cutoff) {
		return
	}
	_ = os.RemoveAll(path)
}

// ─── FFmpeg / ffprobe con recursos acotados ────────────────────────────────

func stickerFFmpegBase() []string {
	return []string{
		"-hide_banner", "-loglevel", "error",
		"-threads", "1", "-filter_threads", "1", "-filter_complex_threads", "1",
		"-probesize", "1M", "-analyzeduration", "1M",
	}
}

func stickerRunFFmpeg(args ...string) error {
	ctx, cancel := context.WithTimeout(context.Background(), stickerFFmpegTimeout)
	defer cancel()
	full := append(stickerFFmpegBase(), args...)
	out, err := stickersExec(ctx, "ffmpeg", full...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("ffmpeg: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func stickerProbeFile(path string) (duration float64, fps int) {
	duration, fps = 9.9, 24
	ctx, cancel := context.WithTimeout(context.Background(), stickerProbeTimeout)
	defer cancel()
	out, err := stickersExec(ctx, "ffprobe", "-v", "error", "-probesize", "1M", "-analyzeduration", "1M",
		"-print_format", "json", "-show_format", "-show_streams", path).Output()
	if err != nil {
		return duration, fps
	}
	var parsed struct {
		Format struct {
			Duration string `json:"duration"`
		} `json:"format"`
		Streams []struct {
			CodecType  string `json:"codec_type"`
			RFrameRate string `json:"r_frame_rate"`
		} `json:"streams"`
	}
	if err := json.Unmarshal(out, &parsed); err != nil {
		return duration, fps
	}
	if v, err := strconv.ParseFloat(parsed.Format.Duration, 64); err == nil && v > 0 {
		duration = v
	}
	for _, s := range parsed.Streams {
		if s.CodecType != "video" || s.RFrameRate == "" {
			continue
		}
		parts := strings.Split(s.RFrameRate, "/")
		if len(parts) == 2 && parts[1] != "0" {
			a, errA := strconv.ParseFloat(parts[0], 64)
			b, errB := strconv.ParseFloat(parts[1], 64)
			if errA == nil && errB == nil && b != 0 {
				fps = int(math.Round(a / b))
			}
		}
		break
	}
	if fps <= 0 {
		fps = 24
	}
	return duration, fps
}

// ─── Máscaras precalculadas ────────────────────────────────────────────────

func stickerMaskKind(shape string) string {
	switch shape {
	case "spherical", "border":
		return shape
	}
	return ""
}

// stickerMaskPNG devuelve una máscara en escala de grises 512x512.
func stickerMaskPNG(kind string) ([]byte, error) {
	if kind == "" {
		return nil, nil
	}
	stickerMaskMu.Lock()
	defer stickerMaskMu.Unlock()
	if cached, ok := stickerMaskCache[kind]; ok {
		return cached, nil
	}
	img := image.NewGray(image.Rect(0, 0, stickerMaskSize, stickerMaskSize))
	half := float64(stickerMaskSize) / 2
	radius := half
	borderR := float64(stickerMaskSize) * 0.1
	for y := 0; y < stickerMaskSize; y++ {
		for x := 0; x < stickerMaskSize; x++ {
			cx := float64(x) + 0.5 - half
			cy := float64(y) + 0.5 - half
			var inside bool
			switch kind {
			case "spherical":
				inside = cx*cx+cy*cy <= radius*radius
			case "border":
				dx := math.Max(0, math.Abs(cx)-(half-borderR))
				dy := math.Max(0, math.Abs(cy)-(half-borderR))
				inside = dx*dx+dy*dy <= borderR*borderR
			}
			if inside {
				img.SetGray(x, y, color.Gray{Y: 0xff})
			} else {
				img.SetGray(x, y, color.Gray{Y: 0x00})
			}
		}
	}
	var buf bytes.Buffer
	enc := png.Encoder{CompressionLevel: png.BestSpeed}
	if err := enc.Encode(&buf, img); err != nil {
		return nil, err
	}
	out := buf.Bytes()
	stickerMaskCache[kind] = out
	return out, nil
}

func stickerWriteMask(workDir, kind string) (string, error) {
	data, err := stickerMaskPNG(kind)
	if err != nil || len(data) == 0 {
		return "", err
	}
	path := filepath.Join(workDir, "mask_"+kind+".png")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		return "", err
	}
	return path, nil
}

// ─── Filtros visuales ──────────────────────────────────────────────────────

func stickerVisualFilter(isCrop bool, shapeMode string, isStretch bool) string {
	if isStretch {
		return "scale=512:512,format=rgba"
	}
	if isCrop {
		return "scale='max(512,iw*512/ih)':'max(512,ih*512/iw)',format=rgba,crop=512:512"
	}
	base := "scale=512:512:force_original_aspect_ratio=decrease,format=rgba"
	if stickerMaskBeforePad(shapeMode, isCrop, isStretch) {
		return base
	}
	return base + ",pad=512:512:(ow-iw)/2:(oh-ih)/2:color=0x00000000"
}

func stickerMaskBeforePad(shapeMode string, isCrop, isStretch bool) bool {
	return shapeMode == "border" && !isCrop && !isStretch
}

func stickerMaskGraph(base string, fps int, maskBeforePad bool) string {
	mask := fmt.Sprintf("[1:v]format=gray,loop=-1:size=1:start=0,fps=%d[m]", fps)
	if maskBeforePad {
		return fmt.Sprintf("[0:v]%s[img];%s;[m][img]scale2ref[ms][im];[im][ms]alphamerge[am];[am]pad=512:512:(ow-iw)/2:(oh-ih)/2:color=0x00000000[out]", base, mask)
	}
	return fmt.Sprintf("[0:v]%s[v];%s;[v][m]alphamerge[out]", base, mask)
}

// ─── Perfiles de modo (fps + calidad) ──────────────────────────────────────

// stickerModeProfile agrupa la curva de fps y el rango de calidad de cada
// modo. Es la única fuente de verdad para `.st` y `.sa`.
type stickerModeProfile struct {
	FPS      int
	StartQ   int
	MinQ     int
	MaxQ     int
	LowRatio float64
}

// stickerCalcMode devuelve el perfil del modo para una duración final. Orden
// de fps: high < default < fluid (y a la inversa en nitidez por cuadro).
func stickerCalcMode(mode string, duration, sourceFps float64) stickerModeProfile {
	var fps, startQ, minQ int
	switch mode {
	case "fluid":
		startQ, minQ = 65, 15
		switch {
		case duration < 2.0:
			fps = 30
		case duration < 4.0:
			fps = 24
		case duration < 6.0:
			fps = 18
		default:
			fps = 12
		}
	case "high":
		startQ, minQ = 90, 45
		switch {
		case duration < 2.0:
			fps = 15
		case duration < 4.0:
			fps = 10
		case duration < 6.0:
			fps = 8
		default:
			fps = 6
		}
	default:
		startQ, minQ = 75, 20
		switch {
		case duration < 2.0:
			fps = 24
		case duration < 4.0:
			fps = 16
		case duration < 6.0:
			fps = 12
		default:
			fps = 8
		}
	}
	if sourceFps > 0 {
		cap := int(math.Round(sourceFps))
		if cap < 5 && sourceFps >= 5 {
			cap = 5
		}
		if cap < 1 {
			cap = 1
		}
		if fps > cap {
			fps = cap
		}
	}
	return stickerModeProfile{FPS: fps, StartQ: startQ, MinQ: minQ, MaxQ: 100, LowRatio: 0.85}
}

// ─── Búsqueda de calidad acotada ───────────────────────────────────────────

type stickerQualitySearch struct {
	OutputPath string
	Budget     int
	Start      int
	Min        int
	Max        int
	LowRatio   float64
	Encode     func(q int) error
}

type stickerQualitySample struct {
	q    int
	size int
}

func (s stickerQualitySearch) Run() ([]byte, error) {
	q := clampInt(s.Start, s.Min, s.Max)
	low := s.LowRatio
	if low <= 0 {
		low = 0.85
	}
	targetLow := int(float64(s.Budget) * low)
	var best []byte
	bestSize := -1
	samples := make([]stickerQualitySample, 0, 3)

	encode := func(quality int) (int, error) {
		if err := s.Encode(quality); err != nil {
			return 0, err
		}
		info, err := os.Stat(s.OutputPath)
		if err != nil {
			return 0, err
		}
		size := int(info.Size())
		samples = append(samples, stickerQualitySample{q: quality, size: size})
		if size <= s.Budget && size > bestSize {
			data, err := os.ReadFile(s.OutputPath)
			if err != nil {
				return 0, err
			}
			best, bestSize = data, size
		}
		return size, nil
	}

	size, err := encode(q)
	if err != nil {
		return nil, err
	}
	if size <= s.Budget && (size >= targetLow || q >= s.Max) {
		return best, nil
	}

	// Segundo punto: mitad del rango restante, para acotar la curva.
	var q2 int
	if size > s.Budget {
		q2 = (q + s.Min) / 2
	} else {
		q2 = (q + s.Max) / 2
	}
	if q2 == q {
		if size > s.Budget {
			q2 = q - 1
		} else {
			q2 = q + 1
		}
	}
	q2 = clampInt(q2, s.Min, s.Max)
	size2, err := encode(q2)
	if err != nil {
		return nil, err
	}
	if size2 <= s.Budget && (size2 >= targetLow || q2 >= s.Max) {
		return best, nil
	}

	// Tercer punto: interpolación logarítmica tamaño↔calidad.
	q3 := s.estimateQuality(samples)
	if q3 == q || q3 == q2 {
		if size2 > s.Budget {
			q3 = clampInt(q2-1, s.Min, s.Max)
		} else {
			q3 = clampInt(q2+1, s.Min, s.Max)
		}
	}
	size3, err := encode(q3)
	if err != nil {
		return nil, err
	}
	if size3 <= s.Budget && (size3 >= targetLow || q3 >= s.Max) {
		return best, nil
	}

	if best != nil {
		return best, nil
	}
	if q3 != s.Min && q2 != s.Min && q != s.Min {
		if err := s.Encode(s.Min); err != nil {
			return nil, err
		}
		info, err := os.Stat(s.OutputPath)
		if err != nil {
			return nil, err
		}
		if int(info.Size()) <= s.Budget {
			return os.ReadFile(s.OutputPath)
		}
	}
	return nil, fmt.Errorf("no se pudo ajustar el sticker al tamaño permitido")
}

func (s stickerQualitySearch) estimateQuality(samples []stickerQualitySample) int {
	if len(samples) < 2 {
		return s.Start
	}
	a := samples[len(samples)-2]
	b := samples[len(samples)-1]
	if a.q == b.q || a.size <= 0 || b.size <= 0 || s.Budget <= 0 {
		return b.q
	}
	la := math.Log(float64(a.size))
	lb := math.Log(float64(b.size))
	if math.Abs(lb-la) < 1e-9 {
		return b.q
	}
	ratio := (math.Log(float64(s.Budget)) - la) / (lb - la)
	q := int(math.Round(float64(a.q) + ratio*float64(b.q-a.q)))
	if q < s.Min {
		q = s.Min
	}
	if q > s.Max {
		q = s.Max
	}
	return q
}

func clampInt(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

// ─── Codificación estática ─────────────────────────────────────────────────

func stickerEncodeStaticFile(inputPath, outputPath, filter, maskKind string, maskBeforePad bool, budget int, workDir string) ([]byte, error) {
	maskPath := ""
	if maskKind != "" {
		var err error
		maskPath, err = stickerWriteMask(workDir, maskKind)
		if err != nil {
			return nil, err
		}
	}
	search := stickerQualitySearch{
		OutputPath: outputPath,
		Budget:     budget,
		Start:      85,
		Min:        10,
		Max:        100,
		LowRatio:   0.88,
	}
	search.Encode = func(q int) error {
		return stickerEncodeStaticOnce(inputPath, outputPath, filter, maskPath, maskBeforePad, q)
	}
	return search.Run()
}

func stickerEncodeStaticOnce(inputPath, outputPath, filter, maskPath string, maskBeforePad bool, q int) error {
	args := []string{"-y", "-err_detect", "ignore_err", "-i", inputPath}
	if maskPath != "" {
		graph := fmt.Sprintf("[0:v]%s[v];[1:v]format=gray[m];[v][m]alphamerge[out]", filter)
		if maskBeforePad {
			graph = fmt.Sprintf("[0:v]%s[img];[1:v]format=gray[m];[m][img]scale2ref[ms][im];[im][ms]alphamerge[am];[am]pad=512:512:(ow-iw)/2:(oh-ih)/2:color=0x00000000[out]", filter)
		}
		args = append(args, "-i", maskPath, "-filter_complex", graph, "-map", "[out]")
	} else {
		args = append(args, "-vf", filter)
	}
	args = append(args,
		"-vcodec", "libwebp", "-lossless", "0", "-q:v", strconv.Itoa(q),
		"-compression_level", "6", "-frames:v", "1", "-an", outputPath)
	return stickerRunFFmpeg(args...)
}

// ─── Codificación animada ──────────────────────────────────────────────────

type stickerAnimatedOptions struct {
	InputPath     string
	OutputPath    string
	FramesDir     string
	WorkDir       string
	Filter        string
	MaskKind      string
	MaskBeforePad bool
	FPS           int
	Start         float64
	Duration      float64
	Reverse       bool
	Budget        int
	StartQ        int
	MinQ          int
	MaxQ          int
	LowRatio      float64
}

// ─── WebP animado sin ffmpeg ───────────────────────────────────────────────

var (
	stickerWebpmux = func(args ...string) ([]byte, error) {
		ctx, cancel := context.WithTimeout(context.Background(), stickerFFmpegTimeout)
		defer cancel()
		return exec.CommandContext(ctx, "webpmux", args...).CombinedOutput()
	}
	stickerDwebp = func(args ...string) ([]byte, error) {
		ctx, cancel := context.WithTimeout(context.Background(), stickerFFmpegTimeout)
		defer cancel()
		return exec.CommandContext(ctx, "dwebp", args...).CombinedOutput()
	}
)

func stickerIsAnimatedWebP(path string) bool {
	if !strings.EqualFold(filepath.Ext(path), ".webp") {
		return false
	}
	data, err := os.ReadFile(path)
	return err == nil && bytes.Contains(data, []byte("ANMF"))
}

// stickerWebPMeta cuenta frames y duración leyendo los chunks ANMF del WebP.
func stickerWebPMeta(path string) (int, float64) {
	data, err := os.ReadFile(path)
	if err != nil || len(data) < 12 {
		return 0, 0
	}
	frames, delayMS, pos := 0, 0, 12
	for pos+8 <= len(data) {
		typ := string(data[pos : pos+4])
		size := int(binary.LittleEndian.Uint32(data[pos+4 : pos+8]))
		if pos+8+size > len(data) {
			break
		}
		if typ == "ANMF" && size >= 27 {
			off := pos + 8
			delayMS += (int(data[off+24]) | int(data[off+25])<<8 | int(data[off+26])<<16) + 1
			frames++
		}
		pos += 8 + size + (size & 1)
	}
	if frames == 0 {
		return 0, 0
	}
	return frames, float64(delayMS) / 1000
}

// stickerDecodeWebPFrames extrae los frames a PNG con webpmux + dwebp.
func stickerDecodeWebPFrames(inputPath, rawDir string) error {
	if err := os.RemoveAll(rawDir); err != nil {
		return err
	}
	if err := os.MkdirAll(rawDir, 0o755); err != nil {
		return err
	}
	if !stickerIsAnimatedWebP(inputPath) {
		out := filepath.Join(rawDir, "f_0001.png")
		if outBytes, err := stickerDwebp("-quiet", inputPath, "-o", out); err != nil {
			return fmt.Errorf("dwebp: %w: %s", err, outBytes)
		}
		return nil
	}
	for i := 1; i < 10000; i++ {
		frameWebP := filepath.Join(rawDir, fmt.Sprintf("f_%04d.webp", i))
		if outBytes, err := stickerWebpmux("-get", "frame", strconv.Itoa(i), inputPath, "-o", frameWebP); err != nil {
			if i == 1 {
				return fmt.Errorf("webpmux: %w: %s", err, outBytes)
			}
			break
		}
		outPNG := filepath.Join(rawDir, fmt.Sprintf("f_%04d.png", i))
		if outBytes, err := stickerDwebp("-quiet", frameWebP, "-o", outPNG); err != nil {
			_ = os.Remove(frameWebP)
			return fmt.Errorf("dwebp: %w: %s", err, outBytes)
		}
		_ = os.Remove(frameWebP)
	}
	return nil
}

// stickerWebPExtractFrames aplica el filtro y la máscara a los frames ya
// decodificados, sin pedirle a ffmpeg que lea WebP animado.
func stickerWebPExtractFrames(inputPath, framesDir, filter, maskPath string, maskBeforePad bool, fps int) (string, error) {
	rawDir := filepath.Join(framesDir, "raw")
	if err := stickerDecodeWebPFrames(inputPath, rawDir); err != nil {
		return "", err
	}
	if err := os.RemoveAll(framesDir + "_out"); err != nil {
		return "", err
	}
	outDir := filepath.Join(framesDir, "out")
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return "", err
	}
	pattern := filepath.Join(rawDir, "f_%04d.png")
	vs := fmt.Sprintf("fps=%d,%s", fps, filter)
	args := []string{"-y", "-framerate", strconv.Itoa(fps), "-i", pattern}
	if maskPath != "" {
		args = append(args, "-i", maskPath, "-filter_complex", stickerMaskGraph(vs, fps, maskBeforePad), "-map", "[out]")
	} else {
		args = append(args, "-vf", vs)
	}
	args = append(args, "-c:v", "png", filepath.Join(outDir, "frame_%04d.png"))
	if err := stickerRunFFmpeg(args...); err != nil {
		return "", err
	}
	return filepath.Join(outDir, "frame_%04d.png"), nil
}

func stickerEncodeAnimatedFile(opts stickerAnimatedOptions) ([]byte, error) {
	if opts.Duration <= 0 {
		opts.Duration = 10
	}
	if opts.FPS <= 0 {
		opts.FPS = 12
	}
	if opts.StartQ == 0 {
		opts.StartQ = 75
	}
	if opts.MaxQ == 0 {
		opts.MaxQ = 100
	}
	if opts.LowRatio <= 0 {
		opts.LowRatio = 0.85
	}
	maskPath := ""
	if opts.MaskKind != "" {
		var err error
		maskPath, err = stickerWriteMask(opts.WorkDir, opts.MaskKind)
		if err != nil {
			return nil, err
		}
	}

	floor := 5
	if opts.MinQ > 20 {
		floor = 4
	}
	if opts.FPS < floor {
		floor = opts.FPS
	}
	if floor < 1 {
		floor = 1
	}
	minQ := opts.MinQ
	if minQ <= 0 {
		minQ = 10
	}

	fps := opts.FPS
	webpPattern := ""
	if stickerIsAnimatedWebP(opts.InputPath) {
		pattern, err := stickerWebPExtractFrames(opts.InputPath, opts.FramesDir, opts.Filter, maskPath, opts.MaskBeforePad, fps)
		if err != nil {
			return nil, err
		}
		webpPattern = pattern
		if opts.Reverse {
			if err := stickersReverseFrames(filepath.Dir(pattern)); err != nil {
				return nil, err
			}
			webpPattern = filepath.Join(filepath.Dir(pattern), "loop_%04d.png")
		}
	}
	for attempt := 0; attempt < 12; attempt++ {
		var encode func(q int) error
		switch {
		case webpPattern != "":
			pattern := webpPattern
			encode = func(q int) error {
				return stickerEncodeFramesOnce(pattern, opts.OutputPath, fps, q)
			}
		case opts.Reverse:
			framesPattern, err := stickerExtractFrames(opts.InputPath, opts.FramesDir, opts.Filter, maskPath, opts.MaskBeforePad, fps, opts.Start, opts.Duration)
			if err != nil {
				return nil, err
			}
			if err := stickersReverseFrames(opts.FramesDir); err != nil {
				return nil, err
			}
			pattern := filepath.Join(opts.FramesDir, "loop_%04d.png")
			encode = func(q int) error {
				return stickerEncodeFramesOnce(pattern, opts.OutputPath, fps, q)
			}
			_ = framesPattern
		default:
			encode = func(q int) error {
				return stickerEncodeAnimatedOnce(opts.InputPath, opts.OutputPath, opts.Filter, maskPath, opts.MaskBeforePad, fps, opts.Start, opts.Duration, q)
			}
		}
		search := stickerQualitySearch{
			OutputPath: opts.OutputPath,
			Budget:     opts.Budget,
			Start:      opts.StartQ,
			Min:        minQ,
			Max:        opts.MaxQ,
			LowRatio:   opts.LowRatio,
			Encode:     encode,
		}
		data, err := search.Run()
		if err == nil {
			return data, nil
		}
		next := int(math.Floor(float64(fps) * 0.8))
		if next >= fps {
			next = fps - 1
		}
		if next < floor {
			next = floor
		}
		if next == fps {
			// Ya estamos en el fps mínimo: último intento bajando MinQ a 20.
			if minQ > 20 {
				minQ = 20
				slog.Info("Sticker animado: reintentando con MinQ 20 en el fps mínimo", "fps", fps)
				continue
			}
			break
		}
		fps = next
		slog.Info("Sticker animado: reintentando con menos fps", "fps", fps, "error", err)
	}
	return nil, fmt.Errorf("no se pudo ajustar el sticker animado al tamaño permitido")
}

func stickerEncodeAnimatedOnce(inputPath, outputPath, filter, maskPath string, maskBeforePad bool, fps int, start, duration float64, q int) error {
	args := []string{"-y", "-err_detect", "ignore_err"}
	if start > 0 {
		args = append(args, "-ss", strconv.FormatFloat(start, 'f', -1, 64))
	}
	ext := strings.ToLower(filepath.Ext(inputPath))
	if ext == ".png" || ext == ".jpg" || ext == ".jpeg" || (ext == ".webp" && !stickerIsAnimatedWebP(inputPath)) {
		args = append(args, "-loop", "1", "-framerate", strconv.Itoa(fps))
	}
	args = append(args, "-i", inputPath)
	vs := fmt.Sprintf("fps=%d,%s", fps, filter)
	if maskPath != "" {
		args = append(args, "-i", maskPath, "-filter_complex", stickerMaskGraph(vs, fps, maskBeforePad), "-map", "[out]")
	} else {
		args = append(args, "-vf", vs)
	}
	args = append(args, "-t", strconv.FormatFloat(duration, 'f', -1, 64),
		"-c:v", "libwebp", "-lossless", "0", "-q:v", strconv.Itoa(q),
		"-compression_level", "4", "-loop", "0", "-an", outputPath)
	return stickerRunFFmpeg(args...)
}

func stickerExtractFrames(inputPath, framesDir, filter, maskPath string, maskBeforePad bool, fps int, start, duration float64) (string, error) {
	if err := os.RemoveAll(framesDir); err != nil {
		return "", err
	}
	if err := os.MkdirAll(framesDir, 0o755); err != nil {
		return "", err
	}
	pattern := filepath.Join(framesDir, "frame_%04d.png")
	args := []string{"-y", "-err_detect", "ignore_err"}
	if start > 0 {
		args = append(args, "-ss", strconv.FormatFloat(start, 'f', -1, 64))
	}
	if strings.EqualFold(filepath.Ext(inputPath), ".webp") {
		args = append(args, "-vcodec", "libwebp_anim")
	}
	args = append(args, "-i", inputPath)
	vs := fmt.Sprintf("fps=%d,%s", fps, filter)
	if maskPath != "" {
		args = append(args, "-i", maskPath, "-filter_complex", stickerMaskGraph(vs, fps, maskBeforePad), "-map", "[out]")
	} else {
		args = append(args, "-vf", vs)
	}
	args = append(args, "-t", strconv.FormatFloat(duration, 'f', -1, 64),
		"-c:v", "png", "-pix_fmt", "rgba", pattern)
	if err := stickerRunFFmpeg(args...); err != nil {
		return "", err
	}
	return pattern, nil
}

func stickerEncodeFramesOnce(pattern, outputPath string, fps, q int) error {
	args := []string{
		"-y", "-framerate", strconv.Itoa(fps), "-i", pattern,
		"-c:v", "libwebp", "-lossless", "0", "-q:v", strconv.Itoa(q),
		"-compression_level", "4", "-loop", "0", "-an", outputPath,
	}
	return stickerRunFFmpeg(args...)
}
