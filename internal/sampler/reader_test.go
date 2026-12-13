package sampler

import (
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
)

func TestReaderSampleSysfs(t *testing.T) {
	t.Parallel()

	sysfsRoot := filepath.Join("testdata", "sysfs_full")
	debugfsRoot := filepath.Join("testdata", "debugfs_fallback")
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	reader, err := NewReader("card0", sysfsRoot, debugfsRoot, logger)
	if err != nil {
		t.Fatalf("NewReader returned error: %v", err)
	}

	sample := reader.Sample()
	if sample.GPUId != "card0" {
		t.Fatalf("unexpected GPU id %q", sample.GPUId)
	}
	if sample.Timestamp.IsZero() {
		t.Fatalf("expected timestamp to be set")
	}

	assertFloatEqual(t, sample.Metrics.GPUBusyPct, 47)
	assertFloatEqual(t, sample.Metrics.MemBusyPct, 31)
	assertFloatEqual(t, sample.Metrics.SCLKMHz, 1000)
	assertFloatEqual(t, sample.Metrics.MCLKMHz, 900)
	assertFloatEqual(t, sample.Metrics.TempC, 65)
	assertFloatEqual(t, sample.Metrics.TempHotspotC, 78)
	assertFloatEqual(t, sample.Metrics.FanRPM, 1200)
	assertFloatEqual(t, sample.Metrics.PowerW, 120)

	assertUintEqual(t, sample.Metrics.VRAMUsedBytes, 104857600)
	assertUintEqual(t, sample.Metrics.VRAMTotalBytes, 2147483648)
	assertUintEqual(t, sample.Metrics.GTTUsedBytes, 52428800)
	assertUintEqual(t, sample.Metrics.GTTTotalBytes, 4294967296)

	caps := reader.Capabilities()
	if caps == nil {
		t.Fatalf("expected capabilities to be detected")
	}
	if !caps.GPUBusyPct || !caps.MemBusyPct || !caps.SCLKMHz || !caps.MCLKMHz ||
		!caps.TempC || !caps.TempHotspotC || !caps.FanRPM || !caps.PowerW || !caps.VRAM || !caps.GTT {
		t.Fatalf("expected a fully capable GPU, got %+v", caps)
	}
}

func TestReaderSampleDebugFallback(t *testing.T) {
	t.Parallel()

	sysfsRoot := filepath.Join("testdata", "sysfs_fallback")
	debugfsRoot := filepath.Join("testdata", "debugfs_fallback")
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	reader, err := NewReader("card1", sysfsRoot, debugfsRoot, logger)
	if err != nil {
		t.Fatalf("NewReader returned error: %v", err)
	}

	sample := reader.Sample()

	assertFloatEqual(t, sample.Metrics.GPUBusyPct, 76)
	assertFloatEqual(t, sample.Metrics.SCLKMHz, 1200)
	assertFloatEqual(t, sample.Metrics.MCLKMHz, 1100)
	assertFloatEqual(t, sample.Metrics.TempC, 70)
	assertFloatEqual(t, sample.Metrics.PowerW, 100)

	if sample.Metrics.MemBusyPct != nil {
		t.Fatalf("expected MemBusyPct to be nil when sysfs metric missing")
	}
	if sample.Metrics.FanRPM != nil {
		t.Fatalf("expected FanRPM to be nil without hwmon data")
	}
	if sample.Metrics.TempHotspotC != nil {
		t.Fatalf("expected TempHotspotC to be nil without hwmon data")
	}

	assertUintEqual(t, sample.Metrics.VRAMTotalBytes, 17179869184)
	assertUintEqual(t, sample.Metrics.GTTTotalBytes, 34359738368)

	caps := reader.Capabilities()
	if caps == nil {
		t.Fatalf("expected capabilities to be detected")
	}
	if caps.MemBusyPct {
		t.Fatalf("expected MemBusyPct to be unsupported without mem_busy_percent")
	}
	if caps.FanRPM {
		t.Fatalf("expected FanRPM to be unsupported without hwmon fan input")
	}
	if caps.TempHotspotC {
		t.Fatalf("expected TempHotspotC to be unsupported without a junction hwmon channel")
	}
	if !caps.GPUBusyPct || !caps.SCLKMHz || !caps.MCLKMHz || !caps.TempC || !caps.PowerW {
		t.Fatalf("expected debugfs-backed capabilities, got %+v", caps)
	}
	if !caps.VRAM || !caps.GTT {
		t.Fatalf("expected memory capabilities, got %+v", caps)
	}
}

func TestReaderSampleWithNilRoots(t *testing.T) {
	t.Parallel()

	reader := &Reader{
		cardID:    "card0",
		cardIndex: 0,
		logger:    slog.New(slog.NewTextHandler(io.Discard, nil)),
	}

	sample := reader.Sample()

	if sample.GPUId != "card0" {
		t.Fatalf("unexpected GPU id %q", sample.GPUId)
	}
	if sample.Timestamp.IsZero() {
		t.Fatalf("expected timestamp to be set")
	}
	if sample.Metrics.GPUBusyPct != nil || sample.Metrics.MemBusyPct != nil {
		t.Fatalf("expected missing utilization metrics when roots are nil")
	}
	if sample.Metrics.SCLKMHz != nil || sample.Metrics.MCLKMHz != nil {
		t.Fatalf("expected missing clock metrics when roots are nil")
	}
	if sample.Metrics.VRAMUsedBytes != nil || sample.Metrics.VRAMTotalBytes != nil {
		t.Fatalf("expected missing VRAM metrics when roots are nil")
	}
	if sample.Metrics.GTTUsedBytes != nil || sample.Metrics.GTTTotalBytes != nil {
		t.Fatalf("expected missing GTT metrics when roots are nil")
	}

	if caps := reader.Capabilities(); caps != nil {
		t.Fatalf("expected nil capabilities when roots are nil, got %+v", caps)
	}
}

func TestFindHwmonTempByLabel(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		labels map[string]string
		want   string
	}{
		{name: "no labels", want: ""},
		{name: "standard junction channel", labels: map[string]string{"temp1_label": "edge\n", "temp2_label": "junction\n", "temp3_label": "mem\n"}, want: "temp2_input"},
		{name: "case and whitespace", labels: map[string]string{"temp2_label": "  Junction \n"}, want: "temp2_input"},
		{name: "non-standard channel", labels: map[string]string{"temp1_label": "edge\n", "temp3_label": "junction\n"}, want: "temp3_input"},
		{name: "no substring match", labels: map[string]string{"temp2_label": "junction2\n"}, want: ""},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			for name, content := range tc.labels {
				writeFile(t, filepath.Join(dir, name), content)
			}
			root, err := os.OpenRoot(dir)
			if err != nil {
				t.Fatalf("open root: %v", err)
			}
			t.Cleanup(func() {
				_ = root.Close()
			})

			if got := findHwmonTempByLabel(root, hwmonHotspotLabel); got != tc.want {
				t.Fatalf("findHwmonTempByLabel = %q, want %q", got, tc.want)
			}
		})
	}

	if got := findHwmonTempByLabel(nil, hwmonHotspotLabel); got != "" {
		t.Fatalf("expected empty result for nil root, got %q", got)
	}
}

func assertFloatEqual(t *testing.T, value *float64, expected float64) {
	t.Helper()
	if value == nil {
		t.Fatalf("expected float value %.2f, got nil", expected)
	}
	if diff := *value - expected; diff < -0.0001 || diff > 0.0001 {
		t.Fatalf("expected %.2f, got %.4f", expected, *value)
	}
}

func assertUintEqual(t *testing.T, value *uint64, expected uint64) {
	t.Helper()
	if value == nil {
		t.Fatalf("expected uint value %d, got nil", expected)
	}
	if *value != expected {
		t.Fatalf("expected %d, got %d", expected, *value)
	}
}
