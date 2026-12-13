package sampler

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/skobkin/amdgputop-web/internal/gpu"
)

const (
	drmClassPath          = "class/drm"
	gpuBusyFilename       = "gpu_busy_percent"
	memBusyFilename       = "mem_busy_percent"
	ppDpmSclkFilename     = "pp_dpm_sclk"
	ppDpmMclkFilename     = "pp_dpm_mclk"
	debugPmInfoFilename   = "amdgpu_pm_info"
	hwmonTempFile         = "temp1_input"
	hwmonHotspotLabel     = "junction"
	hwmonMaxTempChannels  = 8
	hwmonFanFile          = "fan1_input"
	hwmonPowerAverageFile = "power1_average"
	hwmonPowerInputFile   = "power1_input"
	memInfoVRAMUsedFile   = "mem_info_vram_used"
	memInfoVRAMTotalFile  = "mem_info_vram_total"
	memInfoGTTUsedFile    = "mem_info_gtt_used"
	memInfoGTTTotalFile   = "mem_info_gtt_total"
)

// Reader fetches telemetry metrics for a single GPU.
type Reader struct {
	cardID        string
	cardIndex     int
	logger        *slog.Logger
	sysRoot       *os.Root
	debugRoot     *os.Root
	deviceRoot    *os.Root
	debugCardRoot *os.Root
	hwmonRoot     *os.Root
	fanRoot       *os.Root
	// hotspotTempFile is the hwmon tempN_input carrying the junction
	// (hotspot) sensor, resolved once by label; empty when absent.
	hotspotTempFile string
	capabilities    *gpu.Capabilities
	mu              sync.RWMutex
	closeOnce       sync.Once
	closeErr        error
}

// NewReader constructs a Reader for the provided card identifier (e.g. "card0").
func NewReader(cardID, sysfsRoot, debugfsRoot string, logger *slog.Logger) (*Reader, error) {
	if logger == nil {
		logger = slog.Default()
	}

	cardIndex, err := parseCardIndex(cardID)
	if err != nil {
		return nil, err
	}

	sysRoot, err := os.OpenRoot(sysfsRoot)
	if err != nil {
		return nil, fmt.Errorf("open sysfs root: %w", err)
	}

	deviceRoot, err := sysRoot.OpenRoot(filepath.Join(drmClassPath, cardID, "device"))
	if err != nil {
		_ = sysRoot.Close()

		return nil, fmt.Errorf("open device root: %w", err)
	}

	var debugRoot *os.Root
	var debugCardRoot *os.Root
	if debugfsRoot != "" {
		if dbgRoot, err := os.OpenRoot(debugfsRoot); err == nil {
			debugRoot = dbgRoot
			if sub, err := dbgRoot.OpenRoot(filepath.Join("dri", strconv.Itoa(cardIndex))); err == nil {
				debugCardRoot = sub
			}
		}
	}

	hwmonRoot := detectHwmon(deviceRoot)

	// Steam Deck quirk: the chassis fan is exposed by the platform
	// steamdeck_hwmon device rather than the GPU's amdgpu hwmon. Generic
	// sources win; the quirk only fills the gap, and only for the Deck's
	// own APU.
	var fanRoot *os.Root
	if !fileExists(hwmonRoot, hwmonFanFile) && isSteamDeck(sysRoot) && isDeckAPU(deviceRoot) {
		fanRoot = findHwmonByName(sysRoot, steamdeckHwmonName, hwmonFanFile)
	}

	reader := &Reader{
		cardID:          cardID,
		cardIndex:       cardIndex,
		logger:          logger.With("card", cardID),
		sysRoot:         sysRoot,
		debugRoot:       debugRoot,
		deviceRoot:      deviceRoot,
		debugCardRoot:   debugCardRoot,
		hwmonRoot:       hwmonRoot,
		fanRoot:         fanRoot,
		hotspotTempFile: findHwmonTempByLabel(hwmonRoot, hwmonHotspotLabel),
	}
	reader.capabilities = reader.detectCapabilities()

	return reader, nil
}

// Sample collects metrics for the GPU. Non-fatal read errors result in nil fields.
func (r *Reader) Sample() Sample {
	r.mu.RLock()
	defer r.mu.RUnlock()
	now := time.Now().UTC()
	metrics := Metrics{}

	metrics.GPUBusyPct = r.readPercent(gpuBusyFilename)
	metrics.MemBusyPct = r.readPercent(memBusyFilename)

	metrics.SCLKMHz = r.readCurrentClock(ppDpmSclkFilename)
	metrics.MCLKMHz = r.readCurrentClock(ppDpmMclkFilename)

	metrics.VRAMUsedBytes = r.readUint(memInfoVRAMUsedFile)
	metrics.VRAMTotalBytes = r.readUint(memInfoVRAMTotalFile)
	metrics.GTTUsedBytes = r.readUint(memInfoGTTUsedFile)
	metrics.GTTTotalBytes = r.readUint(memInfoGTTTotalFile)

	if r.hwmonRoot != nil {
		metrics.TempC = r.readScaledFloat(r.hwmonRoot, hwmonTempFile, 1000)
		if r.hotspotTempFile != "" {
			metrics.TempHotspotC = r.readScaledFloat(r.hwmonRoot, r.hotspotTempFile, 1000)
		}
		metrics.PowerW = r.readScaledFloat(r.hwmonRoot, hwmonPowerAverageFile, 1_000_000)
		if metrics.PowerW == nil {
			metrics.PowerW = r.readScaledFloat(r.hwmonRoot, hwmonPowerInputFile, 1_000_000)
		}
	}
	metrics.FanRPM = r.readFanRPM()

	// Optional debugfs fallback for select metrics.
	if metrics.GPUBusyPct == nil || metrics.SCLKMHz == nil || metrics.MCLKMHz == nil || metrics.PowerW == nil || metrics.TempC == nil {
		info := r.readDebugFSInfo()
		if metrics.GPUBusyPct == nil && info.gpuLoad != nil {
			metrics.GPUBusyPct = info.gpuLoad
		}
		if metrics.SCLKMHz == nil && info.sclkMHz != nil {
			metrics.SCLKMHz = info.sclkMHz
		}
		if metrics.MCLKMHz == nil && info.mclkMHz != nil {
			metrics.MCLKMHz = info.mclkMHz
		}
		if metrics.PowerW == nil && info.powerW != nil {
			metrics.PowerW = info.powerW
		}
		if metrics.TempC == nil && info.tempC != nil {
			metrics.TempC = info.tempC
		}
	}

	return Sample{
		GPUId:     r.cardID,
		Timestamp: now,
		Metrics:   metrics,
	}
}

// Capabilities reports which metric sources were detected for this GPU.
// The result is computed once at construction and is safe for concurrent
// use. It returns nil for a Reader built without NewReader.
func (r *Reader) Capabilities() *gpu.Capabilities {
	return r.capabilities
}

// readFanRPM reads the fan speed from the quirk-provided platform hwmon
// source when present, falling back to the GPU's own hwmon device.
func (r *Reader) readFanRPM() *float64 {
	if r.fanRoot != nil {
		return r.readFloat(r.fanRoot, hwmonFanFile)
	}

	return r.readFloat(r.hwmonRoot, hwmonFanFile)
}

func (r *Reader) readPercent(name string) *float64 {
	value, err := r.readFloatValue(r.deviceRoot, name)
	if err != nil {
		return nil
	}
	if value < 0 {
		return nil
	}
	if value > 100 {
		// Some kernels report busy % scaled by 100.
		value = clamp(value/100, 0, 100)
	}

	return float64Ptr(value)
}

func (r *Reader) readCurrentClock(filename string) *float64 {
	if r.deviceRoot == nil {
		return nil
	}

	raw, err := r.deviceRoot.ReadFile(filename)
	if err != nil {
		return nil
	}

	scanner := bufio.NewScanner(bytes.NewReader(raw))
	for scanner.Scan() {
		line := scanner.Text()
		if !strings.Contains(line, "*") {
			continue
		}
		if clock, ok := extractClockMHz(line); ok {
			return float64Ptr(clock)
		}
	}

	return nil
}

func (r *Reader) readUint(path string) *uint64 {
	if r.deviceRoot == nil {
		return nil
	}

	data, err := r.deviceRoot.ReadFile(path)
	if err != nil {
		return nil
	}
	valueStr := strings.TrimSpace(string(data))
	if valueStr == "" {
		return nil
	}
	value, err := strconv.ParseUint(valueStr, 10, 64)
	if err != nil {
		r.logger.Debug("failed to parse uint value", "path", path, "value", valueStr, "err", err)

		return nil
	}

	return uint64Ptr(value)
}

func (r *Reader) readScaledFloat(root *os.Root, name string, divisor float64) *float64 {
	value, err := r.readFloatValue(root, name)
	if err != nil {
		return nil
	}

	return float64Ptr(value / divisor)
}

func (r *Reader) readFloat(root *os.Root, name string) *float64 {
	value, err := r.readFloatValue(root, name)
	if err != nil {
		return nil
	}

	return float64Ptr(value)
}

func (r *Reader) readFloatValue(root *os.Root, name string) (float64, error) {
	if root == nil {
		return 0, fs.ErrNotExist
	}
	data, err := root.ReadFile(name)
	if err != nil {
		return 0, err
	}
	valueStr := strings.TrimSpace(string(data))
	if valueStr == "" {
		return 0, fmt.Errorf("empty value")
	}
	value, err := strconv.ParseFloat(valueStr, 64)
	if err != nil {
		return 0, fmt.Errorf("parse float: %w", err)
	}

	return value, nil
}

func (r *Reader) readDebugFSInfo() debugInfo {
	if r.debugCardRoot == nil {
		return debugInfo{}
	}
	data, err := r.debugCardRoot.ReadFile(debugPmInfoFilename)
	if err != nil {
		return debugInfo{}
	}

	return parseDebugFSInfo(data)
}

// parseDebugFSInfo extracts metric values from amdgpu_pm_info contents.
// The first line exposing a field wins.
func parseDebugFSInfo(data []byte) debugInfo {
	info := debugInfo{}
	scanner := bufio.NewScanner(bytes.NewReader(data))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}

		switch classifyDebugFSLine(strings.ToLower(line)) {
		case debugFieldGPULoad:
			if val, ok := extractFirstFloat(line); ok && info.gpuLoad == nil {
				info.gpuLoad = float64Ptr(val)
			}
		case debugFieldSCLK:
			if val, ok := extractFirstFloat(line); ok && info.sclkMHz == nil {
				info.sclkMHz = float64Ptr(val)
			}
		case debugFieldMCLK:
			if val, ok := extractFirstFloat(line); ok && info.mclkMHz == nil {
				info.mclkMHz = float64Ptr(val)
			}
		case debugFieldTempC:
			if val, ok := extractFirstFloat(line); ok && info.tempC == nil {
				info.tempC = float64Ptr(val)
			}
		case debugFieldPowerW:
			if val, ok := extractFirstFloat(line); ok && info.powerW == nil {
				info.powerW = float64Ptr(val)
			}
		}
	}

	return info
}

type debugInfo struct {
	gpuLoad *float64
	sclkMHz *float64
	mclkMHz *float64
	tempC   *float64
	powerW  *float64
}

type debugField int

const (
	debugFieldNone debugField = iota
	debugFieldGPULoad
	debugFieldSCLK
	debugFieldMCLK
	debugFieldTempC
	debugFieldPowerW
)

// classifyDebugFSLine maps an amdgpu_pm_info line (lowercased) to the
// metric field it exposes, or debugFieldNone when unrecognized. It is the
// single source of truth for the file's field layout, shared by value
// parsing and capability detection.
func classifyDebugFSLine(lower string) debugField {
	switch {
	case strings.HasPrefix(lower, "gpu load"):
		return debugFieldGPULoad
	case strings.HasPrefix(lower, "sclk"), strings.HasPrefix(lower, "average gfxclk"):
		return debugFieldSCLK
	case strings.HasPrefix(lower, "mclk"), strings.HasPrefix(lower, "average memclk"):
		return debugFieldMCLK
	case strings.HasPrefix(lower, "gpu temperature"):
		return debugFieldTempC
	case strings.HasPrefix(lower, "gpu power"), strings.HasPrefix(lower, "power:"):
		return debugFieldPowerW
	case strings.Contains(lower, "gpu load"):
		return debugFieldGPULoad
	}

	return debugFieldNone
}

// findHwmonTempByLabel returns the tempN_input file whose tempN_label
// matches label (case-insensitive, exact), or "" when no channel does.
// Channels are identified by label rather than number because the
// numbering is not guaranteed to be the same on every ASIC.
func findHwmonTempByLabel(root *os.Root, label string) string {
	if root == nil {
		return ""
	}
	for i := 1; i <= hwmonMaxTempChannels; i++ {
		value, err := readRootTrimmed(root, fmt.Sprintf("temp%d_label", i))
		if err != nil {
			continue
		}
		if strings.EqualFold(value, label) {
			return fmt.Sprintf("temp%d_input", i)
		}
	}

	return ""
}

func detectHwmon(deviceRoot *os.Root) *os.Root {
	if deviceRoot == nil {
		return nil
	}

	hwmonRoot, err := deviceRoot.OpenRoot("hwmon")
	if err != nil {
		return nil
	}
	defer func() {
		_ = hwmonRoot.Close()
	}()

	entries, err := fs.ReadDir(hwmonRoot.FS(), ".")
	if err != nil {
		return nil
	}
	for _, entry := range entries {
		if entry.IsDir() || entry.Type()&fs.ModeSymlink != 0 {
			subRoot, err := hwmonRoot.OpenRoot(entry.Name())
			if err == nil {
				return subRoot
			}
		}
	}

	return nil
}

// Close releases any file descriptors held by the reader. It is safe to call
// multiple times; subsequent calls return the same error result.
func (r *Reader) Close() error {
	r.closeOnce.Do(func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		var errs []error
		if r.hwmonRoot != nil {
			if err := r.hwmonRoot.Close(); err != nil {
				errs = append(errs, fmt.Errorf("close hwmon root: %w", err))
			}
			r.hwmonRoot = nil
		}
		if r.fanRoot != nil {
			if err := r.fanRoot.Close(); err != nil {
				errs = append(errs, fmt.Errorf("close fan root: %w", err))
			}
			r.fanRoot = nil
		}
		if r.debugCardRoot != nil {
			if err := r.debugCardRoot.Close(); err != nil {
				errs = append(errs, fmt.Errorf("close debug root: %w", err))
			}
			r.debugCardRoot = nil
		}
		if r.deviceRoot != nil {
			if err := r.deviceRoot.Close(); err != nil {
				errs = append(errs, fmt.Errorf("close device root: %w", err))
			}
			r.deviceRoot = nil
		}
		if r.debugRoot != nil {
			if err := r.debugRoot.Close(); err != nil {
				errs = append(errs, fmt.Errorf("close debugfs root: %w", err))
			}
			r.debugRoot = nil
		}
		if r.sysRoot != nil {
			if err := r.sysRoot.Close(); err != nil {
				errs = append(errs, fmt.Errorf("close sysfs root: %w", err))
			}
			r.sysRoot = nil
		}
		r.closeErr = errors.Join(errs...)
	})

	return r.closeErr
}

func parseCardIndex(cardID string) (int, error) {
	if !strings.HasPrefix(cardID, "card") {
		return 0, fmt.Errorf("invalid card id %q", cardID)
	}
	indexStr := cardID[len("card"):]
	index, err := strconv.Atoi(indexStr)
	if err != nil {
		return 0, fmt.Errorf("parse card index: %w", err)
	}

	return index, nil
}

func extractClockMHz(line string) (float64, bool) {
	line = strings.TrimSpace(strings.TrimSuffix(line, "*"))
	fields := strings.Fields(line)
	for _, field := range fields {
		field = strings.TrimSuffix(field, "*")
		if strings.HasSuffix(strings.ToLower(field), "mhz") {
			valueStr := strings.TrimSuffix(strings.ToLower(field), "mhz")
			value, err := strconv.ParseFloat(valueStr, 64)
			if err != nil {
				continue
			}

			return value, true
		}
	}

	return 0, false
}

func extractFirstFloat(line string) (float64, bool) {
	var buf strings.Builder
	var seen bool
	for i, r := range line {
		if unicode.IsDigit(r) || r == '.' || (r == '-' && !seen) {
			buf.WriteRune(r)
			seen = true

			continue
		}
		if seen {
			// Allow decimal separators like '.' or continue for thousands separators.
			if r == ',' {

				continue
			}

			break
		}
		// Special case: skip spaces in prefix.
		_ = i
	}
	if !seen {
		return 0, false
	}
	value, err := strconv.ParseFloat(buf.String(), 64)
	if err != nil {
		return 0, false
	}

	return value, true
}

func clamp(value, minValue, maxValue float64) float64 {
	return math.Max(minValue, math.Min(maxValue, value))
}

func float64Ptr(value float64) *float64 {
	v := value

	return &v
}

func uint64Ptr(value uint64) *uint64 {
	v := value

	return &v
}
