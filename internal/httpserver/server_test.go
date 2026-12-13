package httpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	dto "github.com/prometheus/client_model/go"
	"github.com/prometheus/common/expfmt"
	"github.com/prometheus/common/model"
	"github.com/skobkin/amdgputop-web/internal/config"
	"github.com/skobkin/amdgputop-web/internal/gpu"
	"github.com/skobkin/amdgputop-web/internal/procscan"
	"github.com/skobkin/amdgputop-web/internal/sampler"
	"github.com/skobkin/amdgputop-web/internal/version"
)

func TestHealthzOK(t *testing.T) {
	t.Parallel()

	ts := newTestHTTPServer(t, config.Config{}, nil, nil, nil)
	defer ts.Close()

	resp, err := http.Get(ts.URL + "/healthz")
	if err != nil {
		t.Fatalf("GET /healthz failed: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected status 200, got %d", resp.StatusCode)
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}

	if strings.TrimSpace(string(body)) != `{"status":"ok"}` {
		t.Fatalf("unexpected body %q", string(body))
	}

	// Ensure legacy path also works.
	respAPI, err := http.Get(ts.URL + "/api/healthz")
	if err != nil {
		t.Fatalf("GET /api/healthz failed: %v", err)
	}
	_ = respAPI.Body.Close()
	if respAPI.StatusCode != http.StatusOK {
		t.Fatalf("expected status 200 for /api/healthz, got %d", respAPI.StatusCode)
	}

}

func TestStaticIndexOnlyServedAtRoot(t *testing.T) {
	t.Parallel()

	ts := newTestHTTPServer(t, config.Config{}, nil, nil, nil)
	defer ts.Close()

	resp, err := http.Get(ts.URL + "/")
	if err != nil {
		t.Fatalf("GET / failed: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected status 200 for /, got %d", resp.StatusCode)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	if !strings.Contains(string(body), `id="root"`) {
		t.Fatalf("index body missing root element")
	}

	resp404, err := http.Get(ts.URL + "/not-a-route")
	if err != nil {
		t.Fatalf("GET /not-a-route failed: %v", err)
	}
	_ = resp404.Body.Close()
	if resp404.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 for unknown route, got %d", resp404.StatusCode)
	}
}

func TestReadyzStates(t *testing.T) {
	t.Parallel()

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	cfg := defaultTestConfig()
	gpus := []gpu.Info{{ID: "card0"}}

	// Sampler not configured -> degraded.
	ts := newTestHTTPServer(t, cfg, gpus, nil, nil)
	defer ts.Close()

	assertReadyz(t, ts.URL+"/readyz", http.StatusServiceUnavailable, "degraded", "sampler_not_configured")
	assertReadyz(t, ts.URL+"/api/readyz", http.StatusServiceUnavailable, "degraded", "sampler_not_configured")

	// Sampler configured but not ready -> initializing.
	sysfsRoot := t.TempDir()
	debugRoot := t.TempDir()
	devicePath := createDeviceTree(t, sysfsRoot)
	writeFile(t, filepath.Join(devicePath, "gpu_busy_percent"), "12\n")

	reader, err := sampler.NewReader("card0", sysfsRoot, debugRoot, logger)
	if err != nil {
		t.Fatalf("NewReader error: %v", err)
	}

	lazyManager, err := sampler.NewManager(10*time.Millisecond, map[string]*sampler.Reader{"card0": reader}, logger)
	if err != nil {
		t.Fatalf("NewManager error: %v", err)
	}
	t.Cleanup(func() { _ = lazyManager.Close() })
	if err := lazyManager.EnableLazy(cfg.LazySamplerIdleTTL); err != nil {
		t.Fatalf("EnableLazy error: %v", err)
	}

	// Lazy idle sampler should still be reported ready.
	tsInit := newTestHTTPServer(t, cfg, gpus, lazyManager, nil)
	defer tsInit.Close()

	assertReadyz(t, tsInit.URL+"/readyz", http.StatusOK, "ok", "")

	// Eager sampler without samples should remain initializing.
	cfg.LazySampler = false
	eagerManager, err := sampler.NewManager(10*time.Millisecond, map[string]*sampler.Reader{"card0": reader}, logger)
	if err != nil {
		t.Fatalf("NewManager error: %v", err)
	}
	t.Cleanup(func() { _ = eagerManager.Close() })

	tsEager := newTestHTTPServer(t, cfg, gpus, eagerManager, nil)
	defer tsEager.Close()

	assertReadyz(t, tsEager.URL+"/readyz", http.StatusServiceUnavailable, "initializing", "waiting_for_samples")

	// Now run the sampler and expect ready.
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() {
		_ = eagerManager.Run(ctx)
	}()

	waitFor(t, 2*time.Second, eagerManager.Ready)
	assertReadyz(t, tsEager.URL+"/readyz", http.StatusOK, "ok", "")

}

func TestVersionEndpoint(t *testing.T) {
	t.Parallel()

	version.Set(version.Info{Version: "v0.0.1", Commit: "abc123", BuildTime: "now"})

	cfg := defaultTestConfig()
	ts := newTestHTTPServer(t, cfg, nil, nil, nil)
	defer ts.Close()

	resp, err := http.Get(ts.URL + "/api/version")
	if err != nil {
		t.Fatalf("GET /api/version failed: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected status 200, got %d", resp.StatusCode)
	}

	var info version.Info
	if err := json.NewDecoder(resp.Body).Decode(&info); err != nil {
		t.Fatalf("decode: %v", err)
	}

	if info.Version != "v0.0.1" || info.Commit != "abc123" || info.BuildTime != "now" {
		t.Fatalf("unexpected version payload %+v", info)
	}

}

func TestStaticIndexServed(t *testing.T) {
	t.Parallel()

	cfg := defaultTestConfig()
	ts := newTestHTTPServer(t, cfg, nil, nil, nil)
	defer ts.Close()

	resp, err := http.Get(ts.URL + "/")
	if err != nil {
		t.Fatalf("GET / failed: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected status 200, got %d", resp.StatusCode)
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	content := string(body)
	if !strings.Contains(content, `<div id="root"></div>`) {
		t.Fatalf("index missing root mount point")
	}
	if !strings.Contains(content, `<script type="module"`) {
		t.Fatalf("index missing module script tag")
	}

}

func TestAPIDocsServed(t *testing.T) {
	t.Parallel()

	cfg := defaultTestConfig()
	ts := newTestHTTPServer(t, cfg, nil, nil, nil)
	defer ts.Close()

	resp, err := http.Get(ts.URL + "/api")
	if err != nil {
		t.Fatalf("GET /api failed: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected status 200, got %d", resp.StatusCode)
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	content := string(body)
	if !strings.Contains(content, "API Reference") {
		t.Fatalf("api docs header missing")
	}
	if !strings.Contains(content, "/api/gpus") {
		t.Fatalf("api docs missing endpoint list")
	}
}

func TestPrometheusMetrics(t *testing.T) {
	t.Parallel()

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	sysfsRoot := t.TempDir()
	devicePath := createDeviceTree(t, sysfsRoot)
	writeFile(t, filepath.Join(devicePath, "gpu_busy_percent"), "12\n")
	writeFile(t, filepath.Join(devicePath, "mem_busy_percent"), "24\n")
	writeFile(t, filepath.Join(devicePath, "pp_dpm_sclk"), "0: 1200Mhz *\n")
	writeFile(t, filepath.Join(devicePath, "pp_dpm_mclk"), "0: 800Mhz *\n")
	writeFile(t, filepath.Join(devicePath, "mem_info_vram_used"), "1048576\n")
	writeFile(t, filepath.Join(devicePath, "mem_info_vram_total"), "4194304\n")
	writeFile(t, filepath.Join(devicePath, "mem_info_gtt_used"), "524288\n")
	writeFile(t, filepath.Join(devicePath, "mem_info_gtt_total"), "8388608\n")

	hwmonRoot := filepath.Join(devicePath, "hwmon", "hwmon0")
	if err := os.MkdirAll(hwmonRoot, 0o750); err != nil {
		t.Fatalf("mkdir hwmon: %v", err)
	}
	writeFile(t, filepath.Join(hwmonRoot, "temp1_input"), "43000\n")
	writeFile(t, filepath.Join(hwmonRoot, "temp2_input"), "57000\n")
	writeFile(t, filepath.Join(hwmonRoot, "temp2_label"), "junction\n")
	writeFile(t, filepath.Join(hwmonRoot, "fan1_input"), "1500\n")
	writeFile(t, filepath.Join(hwmonRoot, "power1_average"), "25000000\n")

	reader, err := sampler.NewReader("card0", sysfsRoot, "", logger)
	if err != nil {
		t.Fatalf("NewReader: %v", err)
	}

	manager, err := sampler.NewManager(50*time.Millisecond, map[string]*sampler.Reader{"card0": reader}, logger)
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	t.Cleanup(func() { _ = manager.Close() })

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() { _ = manager.Run(ctx) }()

	waitFor(t, 2*time.Second, manager.Ready)

	cfg := defaultTestConfig()
	cfg.EnablePrometheus = true
	gpus := []gpu.Info{{ID: "card0"}}

	ts := newTestHTTPServer(t, cfg, gpus, manager, nil)
	defer ts.Close()

	resp, err := http.Get(ts.URL + "/metrics")
	if err != nil {
		t.Fatalf("GET /metrics failed: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected status 200, got %d", resp.StatusCode)
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}

	bodyStr := string(body)
	if !strings.Contains(bodyStr, "amdgputop_ws_active_connections") {
		t.Fatalf("metrics response missing ws gauge: %s", bodyStr)
	}

	parser := expfmt.NewTextParser(model.LegacyValidation)
	families, err := parser.TextToMetricFamilies(bytes.NewReader(body))
	if err != nil {
		t.Fatalf("parse metrics: %v", err)
	}

	if got := metricGaugeValue(t, families, "amdgputop_gpu_busy_percent"); got != 12 {
		t.Fatalf("unexpected busy percent: %v", got)
	}
	if got := metricGaugeValue(t, families, "amdgputop_gpu_mem_busy_percent"); got != 24 {
		t.Fatalf("unexpected mem busy percent: %v", got)
	}
	if got := metricGaugeValue(t, families, "amdgputop_gpu_sclk_mhz"); got != 1200 {
		t.Fatalf("unexpected sclk: %v", got)
	}
	if got := metricGaugeValue(t, families, "amdgputop_gpu_mclk_mhz"); got != 800 {
		t.Fatalf("unexpected mclk: %v", got)
	}
	if got := metricGaugeValue(t, families, "amdgputop_gpu_temperature_celsius"); got != 43 {
		t.Fatalf("unexpected temperature: %v", got)
	}
	if got := metricGaugeValue(t, families, "amdgputop_gpu_hotspot_temperature_celsius"); got != 57 {
		t.Fatalf("unexpected hotspot temperature: %v", got)
	}
	if got := metricGaugeValue(t, families, "amdgputop_gpu_fan_rpm"); got != 1500 {
		t.Fatalf("unexpected fan rpm: %v", got)
	}
	if got := metricGaugeValue(t, families, "amdgputop_gpu_power_watts"); got != 25 {
		t.Fatalf("unexpected power: %v", got)
	}
	if got := metricGaugeValue(t, families, "amdgputop_gpu_vram_used_bytes"); got != 1048576 {
		t.Fatalf("unexpected vram used: %v", got)
	}
	if got := metricGaugeValue(t, families, "amdgputop_gpu_vram_total_bytes"); got != 4194304 {
		t.Fatalf("unexpected vram total: %v", got)
	}
	if got := metricGaugeValue(t, families, "amdgputop_gpu_gtt_used_bytes"); got != 524288 {
		t.Fatalf("unexpected gtt used: %v", got)
	}
	if got := metricGaugeValue(t, families, "amdgputop_gpu_gtt_total_bytes"); got != 8388608 {
		t.Fatalf("unexpected gtt total: %v", got)
	}
	if got := metricGaugeValue(t, families, "amdgputop_gpu_sample_timestamp_seconds"); got == 0 {
		t.Fatalf("expected sample timestamp, got 0")
	}
	if age := metricGaugeValue(t, families, "amdgputop_gpu_sample_age_seconds"); age > 5 {
		t.Fatalf("unexpected sample age: %v", age)
	}
}

func TestAPIGPUs(t *testing.T) {
	t.Parallel()

	cfg := defaultTestConfig()
	gpus := []gpu.Info{
		{
			ID:           "card0",
			PCI:          "0000:01:00.0",
			PCIID:        "1002:73df",
			RenderNode:   "/dev/dri/renderD128",
			Capabilities: &gpu.Capabilities{GPUBusyPct: true, FanRPM: false, MemBusyPct: false, VRAM: true, GTT: true},
		},
		{ID: "card1", PCI: "0000:02:00.0", PCIID: "1002:73e0", RenderNode: "/dev/dri/renderD129"},
	}

	ts := newTestHTTPServer(t, cfg, gpus, nil, nil)
	defer ts.Close()

	resp, err := http.Get(ts.URL + "/api/gpus")
	if err != nil {
		t.Fatalf("GET /api/gpus failed: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected status 200, got %d", resp.StatusCode)
	}

	// Decoded as raw JSON to pin the wire format: capabilities serialize as
	// an object when detected and as null when unknown (no reader).
	var payload []map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		t.Fatalf("decode: %v", err)
	}

	if len(payload) != 2 {
		t.Fatalf("unexpected gpu payload %+v", payload)
	}
	if payload[0]["id"] != "card0" || payload[1]["id"] != "card1" {
		t.Fatalf("unexpected gpu ids %+v", payload)
	}

	caps, ok := payload[0]["capabilities"].(map[string]any)
	if !ok {
		t.Fatalf("expected capabilities object for card0, got %v", payload[0]["capabilities"])
	}
	if busy, _ := caps["gpu_busy_pct"].(bool); !busy {
		t.Fatalf("expected card0 gpu_busy_pct capability true, got %v", caps["gpu_busy_pct"])
	}
	if fan, _ := caps["fan_rpm"].(bool); fan {
		t.Fatalf("expected card0 fan_rpm capability false, got %v", caps["fan_rpm"])
	}

	if _, ok := payload[1]["capabilities"]; !ok {
		t.Fatalf("expected capabilities key to be present for card1")
	}
	if caps := payload[1]["capabilities"]; caps != nil {
		t.Fatalf("expected null capabilities for card1, got %v", caps)
	}
}

func TestWebSocketHelloCarriesGPUCapabilities(t *testing.T) {
	t.Parallel()

	cfg := defaultTestConfig()
	gpus := []gpu.Info{
		{ID: "card0", Capabilities: &gpu.Capabilities{GPUBusyPct: true, MemBusyPct: false}},
	}

	ts := newTestHTTPServer(t, cfg, gpus, nil, nil)
	defer ts.Close()

	wsURL := toWebsocketURL(ts.URL + "/ws")
	cctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	conn, resp, err := websocket.Dial(cctx, wsURL, nil)
	if err != nil {
		t.Fatalf("websocket dial: %v", err)
	}
	if resp != nil && resp.Body != nil {
		defer resp.Body.Close()
	}
	defer closeWebsocket(nil, conn)

	hello, err := expectHelloMessage(cctx, conn)
	if err != nil {
		t.Fatalf("hello message error: %v", err)
	}

	gpusPayload, ok := hello["gpus"].([]any)
	if !ok || len(gpusPayload) != 1 {
		t.Fatalf("expected one gpu in hello, got %v", hello["gpus"])
	}
	gpuPayload, ok := gpusPayload[0].(map[string]any)
	if !ok {
		t.Fatalf("expected gpu object in hello, got %v", gpusPayload[0])
	}
	caps, ok := gpuPayload["capabilities"].(map[string]any)
	if !ok {
		t.Fatalf("expected capabilities object in hello gpu, got %v", gpuPayload["capabilities"])
	}
	if busy, _ := caps["gpu_busy_pct"].(bool); !busy {
		t.Fatalf("expected gpu_busy_pct capability true, got %v", caps["gpu_busy_pct"])
	}
	if fan, _ := caps["fan_rpm"].(bool); fan {
		t.Fatalf("expected fan_rpm capability false, got %v", caps["fan_rpm"])
	}
}

func TestServerGracefulShutdown(t *testing.T) {
	t.Parallel()

	cfg := defaultTestConfig()
	cfg.ListenAddr = freeLoopbackAddress(t)

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	srv := New(cfg, logger, nil, nil, nil)

	errCh := make(chan error, 1)
	go func() {
		errCh <- srv.Start()
	}()

	waitFor(t, 5*time.Second, func() bool {
		conn, err := net.DialTimeout("tcp", cfg.ListenAddr, 100*time.Millisecond)
		if err != nil {
			return false
		}
		if err := conn.Close(); err != nil {
			t.Fatalf("close dialed conn: %v", err)
		}

		return true
	})

	wsURL := "ws://" + cfg.ListenAddr + "/ws"
	cctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	conn, resp, err := websocket.Dial(cctx, wsURL, nil)
	if err != nil {
		t.Fatalf("websocket dial: %v", err)
	}
	if resp != nil && resp.Body != nil {
		defer resp.Body.Close()
	}
	defer closeWebsocket(nil, conn)

	if _, err := expectHelloMessage(cctx, conn); err != nil {
		t.Fatalf("expect hello: %v", err)
	}

	msgCtx, msgCancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer msgCancel()
	if _, data, err := conn.Read(msgCtx); err == nil {
		var payload map[string]any
		if err := json.Unmarshal(data, &payload); err != nil {
			t.Fatalf("decode initial message: %v", err)
		}
	}

	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer shutdownCancel()

	if err := srv.Shutdown(shutdownCtx); err != nil {
		t.Fatalf("shutdown error: %v", err)
	}

	if err := <-errCh; err != nil {
		t.Fatalf("server start returned error: %v", err)
	}

	readCtx, readCancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer readCancel()

	if _, _, err := conn.Read(readCtx); err == nil {
		t.Fatalf("expected websocket read error after shutdown")
	}
}

func TestAPIGPUMetricsUnavailable(t *testing.T) {
	t.Parallel()

	cfg := defaultTestConfig()
	gpus := []gpu.Info{{ID: "card0"}}

	tsNoSampler := newTestHTTPServer(t, cfg, gpus, nil, nil)
	defer tsNoSampler.Close()

	resp, err := http.Get(tsNoSampler.URL + "/api/gpus/card0/metrics")
	if err != nil {
		t.Fatalf("GET metrics without sampler failed: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 when sampler missing, got %d", resp.StatusCode)
	}
	if !strings.Contains(string(body), "metrics sampler unavailable") {
		t.Fatalf("expected error body about sampler unavailable, got %q", string(body))
	}

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	manager, err := sampler.NewManager(10*time.Millisecond, map[string]*sampler.Reader{}, logger)
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	t.Cleanup(func() { _ = manager.Close() })

	tsNoSample := newTestHTTPServer(t, cfg, gpus, manager, nil)
	defer tsNoSample.Close()

	resp2, err := http.Get(tsNoSample.URL + "/api/gpus/card0/metrics")
	if err != nil {
		t.Fatalf("GET metrics without sample failed: %v", err)
	}
	body2, _ := io.ReadAll(resp2.Body)
	_ = resp2.Body.Close()
	if resp2.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 when no sample available, got %d", resp2.StatusCode)
	}
	if !strings.Contains(string(body2), "metrics sampler unavailable") {
		t.Fatalf("expected error body about missing sample, got %q", string(body2))
	}
}

func TestWebSocketSubscribeUnknownGPU(t *testing.T) {
	t.Parallel()

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	manager, err := sampler.NewManager(5*time.Millisecond, map[string]*sampler.Reader{}, logger)
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	t.Cleanup(func() { _ = manager.Close() })

	cfg := defaultTestConfig()
	cfg.DefaultGPU = "auto"

	ts := newTestHTTPServer(t, cfg, nil, manager, nil)
	defer ts.Close()

	wsURL := toWebsocketURL(ts.URL + "/ws")
	cctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	conn, resp, err := websocket.Dial(cctx, wsURL, nil)
	if err != nil {
		t.Fatalf("websocket dial: %v", err)
	}
	if resp != nil && resp.Body != nil {
		defer resp.Body.Close()
	}
	defer closeWebsocket(nil, conn)

	if _, err := expectHelloMessage(cctx, conn); err != nil {
		t.Fatalf("expect hello: %v", err)
	}

	expectErrorMessage(cctx, t, conn, "no GPUs detected")

	subscribeMsg := map[string]string{
		"type":   "subscribe",
		"gpu_id": "card0",
	}
	data, err := json.Marshal(subscribeMsg)
	if err != nil {
		t.Fatalf("marshal subscribe: %v", err)
	}

	writeCtx, writeCancel := context.WithTimeout(context.Background(), 2*time.Second)
	if err := conn.Write(writeCtx, websocket.MessageText, data); err != nil {
		writeCancel()
		t.Fatalf("write subscribe: %v", err)
	}
	writeCancel()

	expectErrorMessage(cctx, t, conn, "unknown gpu")
}

func TestAPIGPUMetrics(t *testing.T) {
	t.Parallel()

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	sysfsRoot := t.TempDir()
	debugRoot := t.TempDir()
	devicePath := createDeviceTree(t, sysfsRoot)
	writeFile(t, filepath.Join(devicePath, "gpu_busy_percent"), "9\n")

	reader, err := sampler.NewReader("card0", sysfsRoot, debugRoot, logger)
	if err != nil {
		t.Fatalf("NewReader error: %v", err)
	}

	manager, err := sampler.NewManager(5*time.Millisecond, map[string]*sampler.Reader{"card0": reader}, logger)
	if err != nil {
		t.Fatalf("NewManager error: %v", err)
	}
	t.Cleanup(func() { _ = manager.Close() })

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() { _ = manager.Run(ctx) }()

	waitFor(t, 2*time.Second, manager.Ready)

	cfg := defaultTestConfig()
	gpus := []gpu.Info{{ID: "card0"}}

	ts := newTestHTTPServer(t, cfg, gpus, manager, nil)
	defer ts.Close()

	resp, err := http.Get(ts.URL + "/api/gpus/card0/metrics")
	if err != nil {
		t.Fatalf("GET metrics failed: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected status 200, got %d", resp.StatusCode)
	}

	var sample sampler.Sample
	if err := json.NewDecoder(resp.Body).Decode(&sample); err != nil {
		t.Fatalf("decode metrics: %v", err)
	}

	if sample.GPUId != "card0" {
		t.Fatalf("unexpected gpu id %q", sample.GPUId)
	}
	if sample.Metrics.GPUBusyPct == nil {
		t.Fatalf("expected gpu_busy_pct in metrics")
	}

	resp2, err := http.Get(ts.URL + "/api/gpus/unknown/metrics")
	if err != nil {
		t.Fatalf("GET unknown metrics failed: %v", err)
	}
	_ = resp2.Body.Close()
	if resp2.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 for unknown gpu, got %d", resp2.StatusCode)
	}
}

func TestAPIGPUProcs(t *testing.T) {
	t.Parallel()

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	sysfsRoot := t.TempDir()
	debugRoot := t.TempDir()
	devicePath := createDeviceTree(t, sysfsRoot)
	writeFile(t, filepath.Join(devicePath, "gpu_busy_percent"), "9\n")

	reader, err := sampler.NewReader("card0", sysfsRoot, debugRoot, logger)
	if err != nil {
		t.Fatalf("NewReader error: %v", err)
	}

	samplerManager, err := sampler.NewManager(5*time.Millisecond, map[string]*sampler.Reader{"card0": reader}, logger)
	if err != nil {
		t.Fatalf("NewManager error: %v", err)
	}
	t.Cleanup(func() { _ = samplerManager.Close() })

	samplerCtx, samplerCancel := context.WithCancel(context.Background())
	t.Cleanup(samplerCancel)
	go func() { _ = samplerManager.Run(samplerCtx) }()

	waitFor(t, 2*time.Second, samplerManager.Ready)

	procRoot := t.TempDir()
	pidDir := filepath.Join(procRoot, "3100")
	if err := os.MkdirAll(filepath.Join(pidDir, "fdinfo"), 0o750); err != nil {
		t.Fatalf("mkdir fdinfo: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(pidDir, "fd"), 0o750); err != nil {
		t.Fatalf("mkdir fd: %v", err)
	}
	writeFile(t, filepath.Join(pidDir, "comm"), "proc\n")
	writeFile(t, filepath.Join(pidDir, "cmdline"), "proc\x00--gpu\x00")
	writeFile(t, filepath.Join(pidDir, "status"), "Name:\tproc\nUid:\t0\t0\t0\t0\n")
	fdinfoData, err := os.ReadFile(filepath.Join("..", "procscan", "testdata", "fdinfo_mem_engine.txt"))
	if err != nil {
		t.Fatalf("read fdinfo fixture: %v", err)
	}
	writeFile(t, filepath.Join(pidDir, "fdinfo", "5"), string(fdinfoData))
	if err := os.Symlink("/dev/dri/renderD128", filepath.Join(pidDir, "fd", "5")); err != nil {
		t.Fatalf("symlink fd: %v", err)
	}

	procCfg := config.ProcConfig{
		Enable:       true,
		ScanInterval: 25 * time.Millisecond,
		MaxPIDs:      16,
		MaxFDsPerPID: 16,
	}

	gpus := []gpu.Info{{ID: "card0", RenderNode: "/dev/dri/renderD128"}}

	procManager, err := procscan.NewManager(procCfg, procRoot, gpus, logger)
	if err != nil {
		t.Fatalf("NewProcManager error: %v", err)
	}
	t.Cleanup(func() { _ = procManager.Close() })

	procCtx, procCancel := context.WithCancel(context.Background())
	t.Cleanup(procCancel)
	go func() { _ = procManager.Run(procCtx) }()

	waitFor(t, 2*time.Second, procManager.Ready)

	cfg := defaultTestConfig()
	cfg.Proc = procCfg
	cfg.ProcRoot = procRoot

	ts := newTestHTTPServer(t, cfg, gpus, samplerManager, procManager)
	defer ts.Close()

	resp, err := http.Get(ts.URL + "/api/gpus/card0/procs")
	if err != nil {
		t.Fatalf("GET procs failed: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected status 200, got %d", resp.StatusCode)
	}

	var payload procscan.Snapshot
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		t.Fatalf("decode procs: %v", err)
	}

	if payload.GPUId != "card0" {
		t.Fatalf("unexpected gpu id %q", payload.GPUId)
	}
	if !payload.Capabilities.VRAMGTTFromFDInfo {
		t.Fatalf("expected memory capability")
	}
	if len(payload.Processes) == 0 {
		t.Fatalf("expected processes in snapshot")
	}

	// Requesting procs when manager is nil should yield 503.
	tsNoProc := newTestHTTPServer(t, cfg, gpus, samplerManager, nil)
	defer tsNoProc.Close()

	resp2, err := http.Get(tsNoProc.URL + "/api/gpus/card0/procs")
	if err != nil {
		t.Fatalf("GET procs without manager failed: %v", err)
	}
	_ = resp2.Body.Close()
	if resp2.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 when proc manager unavailable, got %d", resp2.StatusCode)
	}
}

func TestWebSocketHelloAndStats(t *testing.T) {
	t.Parallel()

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	sysfsRoot := t.TempDir()
	debugRoot := t.TempDir()
	devicePath := createDeviceTree(t, sysfsRoot)
	busyPath := filepath.Join(devicePath, "gpu_busy_percent")
	writeFile(t, busyPath, "5\n")

	reader, err := sampler.NewReader("card0", sysfsRoot, debugRoot, logger)
	if err != nil {
		t.Fatalf("NewReader error: %v", err)
	}

	manager, err := sampler.NewManager(5*time.Millisecond, map[string]*sampler.Reader{"card0": reader}, logger)
	if err != nil {
		t.Fatalf("NewManager error: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() { _ = manager.Run(ctx) }()

	waitFor(t, 2*time.Second, manager.Ready)

	cfg := defaultTestConfig()
	cfg.SampleInterval = 5 * time.Millisecond
	gpus := []gpu.Info{{ID: "card0"}}

	ts := newTestHTTPServer(t, cfg, gpus, manager, nil)
	defer ts.Close()

	wsURL := toWebsocketURL(ts.URL + "/ws")
	cctx, ccancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer ccancel()

	conn, resp, err := websocket.Dial(cctx, wsURL, nil)
	if err != nil {
		t.Fatalf("websocket dial: %v", err)
	}
	if resp != nil && resp.Body != nil {
		defer resp.Body.Close()
	}
	defer closeWebsocket(nil, conn)

	helloType, helloData, err := conn.Read(cctx)
	if err != nil {
		t.Fatalf("read hello: %v", err)
	}
	if helloType != websocket.MessageText {
		t.Fatalf("unexpected hello type %v", helloType)
	}

	var helloMsg map[string]interface{}
	if err := json.Unmarshal(helloData, &helloMsg); err != nil {
		t.Fatalf("decode hello: %v", err)
	}
	if helloMsg["type"] != "hello" {
		t.Fatalf("expected hello message, got %q", helloMsg["type"])
	}

	// Next message should be stats broadcast.
	statsType, statsData, err := conn.Read(cctx)
	if err != nil {
		t.Fatalf("read stats: %v", err)
	}
	if statsType != websocket.MessageText {
		t.Fatalf("unexpected stats type %v", statsType)
	}

	var statsMsg map[string]interface{}
	if err := json.Unmarshal(statsData, &statsMsg); err != nil {
		t.Fatalf("decode stats: %v", err)
	}
	if statsMsg["type"] != "stats" {
		t.Fatalf("expected stats message, got %q", statsMsg["type"])
	}

	metrics, ok := statsMsg["metrics"].(map[string]interface{})
	if !ok {
		t.Fatalf("metrics payload missing or wrong type")
	}
	if _, ok := metrics["gpu_busy_pct"]; !ok {
		t.Fatalf("expected gpu_busy_pct value in stats")
	}
}

func TestWebSocketStatsAndProcs(t *testing.T) {
	t.Parallel()

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	sysfsRoot := t.TempDir()
	debugRoot := t.TempDir()
	devicePath := createDeviceTree(t, sysfsRoot)
	busyPath := filepath.Join(devicePath, "gpu_busy_percent")
	writeFile(t, busyPath, "7\n")

	reader, err := sampler.NewReader("card0", sysfsRoot, debugRoot, logger)
	if err != nil {
		t.Fatalf("NewReader error: %v", err)
	}

	samplerManager, err := sampler.NewManager(5*time.Millisecond, map[string]*sampler.Reader{"card0": reader}, logger)
	if err != nil {
		t.Fatalf("NewManager error: %v", err)
	}

	samplerCtx, samplerCancel := context.WithCancel(context.Background())
	t.Cleanup(samplerCancel)
	go func() { _ = samplerManager.Run(samplerCtx) }()

	waitFor(t, 2*time.Second, samplerManager.Ready)

	procRoot := t.TempDir()
	pidDir := filepath.Join(procRoot, "2200")
	if err := os.MkdirAll(filepath.Join(pidDir, "fdinfo"), 0o750); err != nil {
		t.Fatalf("mkdir proc fdinfo: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(pidDir, "fd"), 0o750); err != nil {
		t.Fatalf("mkdir proc fd: %v", err)
	}
	writeFile(t, filepath.Join(pidDir, "comm"), "proc\n")
	writeFile(t, filepath.Join(pidDir, "cmdline"), "proc\x00--gpu\x00")
	writeFile(t, filepath.Join(pidDir, "status"), "Name:\tproc\nUid:\t0\t0\t0\t0\n")
	fdinfoData, err := os.ReadFile(filepath.Join("..", "procscan", "testdata", "fdinfo_mem_engine.txt"))
	if err != nil {
		t.Fatalf("read fdinfo fixture: %v", err)
	}
	writeFile(t, filepath.Join(pidDir, "fdinfo", "5"), string(fdinfoData))
	if err := os.Symlink("/dev/dri/renderD128", filepath.Join(pidDir, "fd", "5")); err != nil {
		t.Fatalf("symlink fd: %v", err)
	}

	procCfg := config.ProcConfig{
		Enable:       true,
		ScanInterval: 25 * time.Millisecond,
		MaxPIDs:      16,
		MaxFDsPerPID: 16,
	}

	gpus := []gpu.Info{{ID: "card0", RenderNode: "/dev/dri/renderD128"}}

	procManager, err := procscan.NewManager(procCfg, procRoot, gpus, logger)
	if err != nil {
		t.Fatalf("NewProcManager error: %v", err)
	}

	procCtx, procCancel := context.WithCancel(context.Background())
	t.Cleanup(procCancel)
	go func() { _ = procManager.Run(procCtx) }()

	waitFor(t, 2*time.Second, procManager.Ready)

	cfg := defaultTestConfig()
	cfg.SampleInterval = 5 * time.Millisecond
	cfg.Proc = procCfg
	cfg.ProcRoot = procRoot

	ts := newTestHTTPServer(t, cfg, gpus, samplerManager, procManager)
	defer ts.Close()

	wsURL := toWebsocketURL(ts.URL + "/ws")
	cctx, ccancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer ccancel()

	conn, resp, err := websocket.Dial(cctx, wsURL, nil)
	if err != nil {
		t.Fatalf("websocket dial: %v", err)
	}
	if resp != nil && resp.Body != nil {
		defer resp.Body.Close()
	}
	defer closeWebsocket(nil, conn)

	helloMsg, err := expectHelloMessage(cctx, conn)
	if err != nil {
		t.Fatalf("hello message error: %v", err)
	}
	features, ok := helloMsg["features"].(map[string]any)
	if !ok {
		t.Fatalf("hello features missing")
	}
	if procs, ok := features["procs"].(bool); !ok || !procs {
		t.Fatalf("expected procs feature true")
	}
	if charts, ok := features["charts"].(bool); !ok || !charts {
		t.Fatalf("expected charts feature true")
	}
	if maxPoints, ok := helloMsg["charts_max_points"].(float64); !ok || int(maxPoints) != cfg.Charts.MaxPoints {
		t.Fatalf("expected charts max points %d", cfg.Charts.MaxPoints)
	}

	gotStats := false
	gotProcs := false
	deadline := time.Now().Add(2 * time.Second)

	for time.Now().Before(deadline) && (!gotStats || !gotProcs) {
		timeout := time.Until(deadline)
		if timeout <= 0 {
			break
		}
		readCtx, cancel := context.WithTimeout(context.Background(), timeout)
		msgType, data, err := conn.Read(readCtx)
		cancel()
		if err != nil {
			t.Fatalf("read message: %v", err)
		}
		if msgType != websocket.MessageText {
			continue
		}
		var envelope struct {
			Type string `json:"type"`
		}
		if err := json.Unmarshal(data, &envelope); err != nil {
			t.Fatalf("decode envelope: %v", err)
		}
		switch envelope.Type {
		case "stats":
			gotStats = true
		case "procs":
			var msg struct {
				Type         string                `json:"type"`
				GPUId        string                `json:"gpu_id"`
				Capabilities procscan.Capabilities `json:"capabilities"`
				Processes    []procscan.Process    `json:"processes"`
			}
			if err := json.Unmarshal(data, &msg); err != nil {
				t.Fatalf("decode procs message: %v", err)
			}
			if msg.GPUId != "card0" {
				t.Fatalf("unexpected gpu id %q", msg.GPUId)
			}
			if !msg.Capabilities.VRAMGTTFromFDInfo {
				t.Fatalf("expected vram capability true")
			}
			if !msg.Capabilities.EngineTimeFromFDInfo {
				t.Fatalf("expected engine capability true")
			}
			if len(msg.Processes) == 0 {
				t.Fatalf("expected at least one process")
			}
			proc := msg.Processes[0]
			if proc.RenderNode != "renderD128" {
				t.Fatalf("unexpected render node %q", proc.RenderNode)
			}
			if proc.VRAMBytes == nil || *proc.VRAMBytes == 0 {
				t.Fatalf("expected vram metric")
			}
			gotProcs = true
		}
	}

	if !gotStats {
		t.Fatalf("did not receive stats message")
	}
	if !gotProcs {
		t.Fatalf("did not receive procs message")
	}
}

func newTestHTTPServer(t *testing.T, cfg config.Config, gpus []gpu.Info, samplerManager *sampler.Manager, procManager *procscan.Manager) *httptest.Server {
	t.Helper()

	if cfg.ListenAddr == "" {
		cfg = defaultTestConfig()
	}

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	srv := New(cfg, logger, gpus, samplerManager, procManager)
	ts := httptest.NewServer(srv.httpServer.Handler)
	t.Cleanup(ts.Close)

	return ts
}

func freeLoopbackAddress(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	addr := l.Addr().String()
	if err := l.Close(); err != nil {
		t.Fatalf("close listener: %v", err)
	}

	return addr
}

func assertReadyz(t *testing.T, url string, expectedStatus int, expected string, reason string) {
	t.Helper()

	// #nosec G107 -- test helper requests local server URLs.
	resp, err := http.Get(url)
	if err != nil {
		t.Fatalf("GET %s failed: %v", url, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != expectedStatus {
		t.Fatalf("expected status %d for %s, got %d", expectedStatus, url, resp.StatusCode)
	}

	var payload readyResponse
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		t.Fatalf("decode readyz response: %v", err)
	}

	if payload.Status != expected {
		t.Fatalf("expected status %q, got %q", expected, payload.Status)
	}
	if reason == "" {
		if payload.Reason != "" {
			t.Fatalf("expected empty reason, got %q", payload.Reason)
		}
	} else if payload.Reason != reason {
		t.Fatalf("expected reason %q, got %q", reason, payload.Reason)
	}
}

func createDeviceTree(t *testing.T, root string) string {
	t.Helper()
	devicePath := filepath.Join(root, "class", "drm", "card0", "device")
	if err := mkdirAll(devicePath); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	return devicePath
}

func mkdirAll(path string) error {
	return os.MkdirAll(path, 0o750)
}

func writeFile(t *testing.T, path, contents string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	// gosec G703 taints paths derived from t.TempDir() fixture trees; they
	// are local test data, not user input.
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil { //nolint:gosec
		t.Fatalf("write file: %v", err)
	}
}

func expectHelloMessage(ctx context.Context, conn *websocket.Conn) (map[string]any, error) {
	msgType, data, err := conn.Read(ctx)
	if err != nil {
		return nil, err
	}
	if msgType != websocket.MessageText {
		return nil, fmt.Errorf("expected text message, got %v", msgType)
	}
	var payload map[string]any
	if err := json.Unmarshal(data, &payload); err != nil {
		return nil, err
	}
	if payload["type"] != "hello" {
		return nil, fmt.Errorf("expected hello message, got %v", payload["type"])
	}

	return payload, nil
}

func expectErrorMessage(baseCtx context.Context, t *testing.T, conn *websocket.Conn, wantSubstring string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(baseCtx, time.Second)
	defer cancel()

	msgType, data, err := conn.Read(ctx)
	if err != nil {
		t.Fatalf("read error message: %v", err)
	}
	if msgType != websocket.MessageText {
		t.Fatalf("expected text message, got %v", msgType)
	}

	var payload struct {
		Type    string `json:"type"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(data, &payload); err != nil {
		t.Fatalf("decode error payload: %v", err)
	}
	if payload.Type != "error" {
		t.Fatalf("expected error type, got %q", payload.Type)
	}
	if wantSubstring != "" && !strings.Contains(payload.Message, wantSubstring) {
		t.Fatalf("expected error message to contain %q, got %q", wantSubstring, payload.Message)
	}
}

func waitFor(t *testing.T, timeout time.Duration, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if condition() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("condition not satisfied within %s", timeout)
}

func defaultTestConfig() config.Config {
	return config.Config{
		ListenAddr:         ":0",
		SampleInterval:     2 * time.Second,
		LazySampler:        true,
		LazySamplerIdleTTL: 30 * time.Second,
		AllowedOrigins:     []string{"*"},
		DefaultGPU:         "auto",
		ProcRoot:           "/proc",
		WS: config.WebsocketConfig{
			MaxClients:   1024,
			WriteTimeout: 3 * time.Second,
			ReadTimeout:  30 * time.Second,
		},
		Proc: config.ProcConfig{
			Enable:       true,
			ScanInterval: 2 * time.Second,
			MaxPIDs:      5000,
			MaxFDsPerPID: 64,
		},
		Charts: config.ChartsConfig{
			Enable:    true,
			MaxPoints: 7200,
		},
	}
}

func metricGaugeValue(t *testing.T, families map[string]*dto.MetricFamily, name string) float64 {
	t.Helper()
	family, ok := families[name]
	if !ok {
		t.Fatalf("metric %s missing", name)
	}
	for _, metric := range family.Metric {
		for _, label := range metric.Label {
			if label.GetName() != "gpu_id" || label.GetValue() != "card0" {
				continue
			}
			if metric.Gauge == nil || metric.Gauge.Value == nil {
				t.Fatalf("metric %s missing gauge value for gpu %s", name, "card0")
			}

			return metric.Gauge.GetValue()
		}
	}
	t.Fatalf("metric %s missing gpu_id=%s", name, "card0")

	return 0
}

func toWebsocketURL(httpURL string) string {
	u, err := url.Parse(httpURL)
	if err != nil {
		return httpURL
	}
	switch u.Scheme {
	case "http":
		u.Scheme = "ws"
	case "https":
		u.Scheme = "wss"
	}

	return u.String()
}
