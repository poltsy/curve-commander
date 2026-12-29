package main

// The /api/state contract the GUI depends on: the live config expressed with
// the JSON names, plus the last cycle's row state. The fake agent stands in
// for the root agent, so the whole bringUp → processDevices → HTTP path runs
// for real.

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestAPIState(t *testing.T) {
	dir := useFakeHwmonRoot(t)
	devDir := filepath.Join(dir, "hwmon0")
	if err := os.Mkdir(devDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{
		"name":        "fakefan\n",
		"pwm1":        "0\n",
		"pwm1_enable": "0\n",
		"temp1_input": "45000\n",
		"fan1_input":  "1234\n",
	} {
		if err := os.WriteFile(filepath.Join(devDir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	cfg := []byte(`update-ms: 10
fans:
  - hwmon: fakefan
    channels: [1]
    source: fakefan:temp1_input
    temperature-ranges:
      - max: 60
        fan: 50
`)
	f, err := bringUp(cfg, nil)
	if err != nil {
		t.Fatalf("bringUp failed: %v", err)
	}
	var live atomic.Pointer[fleet]
	live.Store(f)
	// One monitoring cycle: the fake source reads 45°C, the fan is commanded
	// to its 50% band.
	processDevices(f.config, f.state, true)

	srv := httptest.NewServer(newAPIMux(&live, filepath.Join(t.TempDir(), "config.yaml")))
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/api/state")
	if err != nil {
		t.Fatalf("GET /api/state: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if got := resp.Header.Get("Content-Type"); got != "application/json" {
		t.Errorf("Content-Type = %q", got)
	}

	var payload struct {
		Config map[string]any `json:"config"`
		State  struct {
			Temps         []int   `json:"temps"`
			Sampled       []bool  `json:"sampled"`
			PrevFanSpeeds [][]int `json:"prev-fan-speeds"`
			FanRPMs       [][]int `json:"fan-rpms"`
		} `json:"state"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		t.Fatalf("decoding /api/state: %v", err)
	}

	// The config side: the JSON names mirror the YAML ones.
	if got := payload.Config["update-ms"]; got != float64(10) {
		t.Errorf("config update-ms = %v", got)
	}
	fans, ok := payload.Config["fans"].([]any)
	if !ok || len(fans) != 1 {
		t.Fatalf("config fans = %v, want one entry", payload.Config["fans"])
	}
	fan := fans[0].(map[string]any)
	if fan["hwmon"] != "fakefan" {
		t.Errorf("fans[0].hwmon = %v", fan["hwmon"])
	}
	if chans, ok := fan["channels"].([]any); !ok || len(chans) != 1 || chans[0] != float64(1) {
		t.Errorf("fans[0].channels = %v", fan["channels"])
	}
	inputs, ok := fan["inputs"].([]any)
	if !ok || len(inputs) != 1 {
		t.Fatalf("fans[0].inputs = %v, want the folded-in single input", fan["inputs"])
	}
	in := inputs[0].(map[string]any)
	if in["source"] != "fakefan:temp1_input" {
		t.Errorf("inputs[0].source = %v", in["source"])
	}
	ranges, ok := in["temperature-ranges"].([]any)
	if !ok || len(ranges) != 1 {
		t.Fatalf("inputs[0].temperature-ranges = %v", in["temperature-ranges"])
	}
	r := ranges[0].(map[string]any)
	if r["max"] != float64(60) || r["fan"] != float64(50) {
		t.Errorf("ranges[0] = %v", r)
	}
	// The derived floor must be visible to a curve editor without a re-parse.
	if r["min-temperature"] != float64(0) {
		t.Errorf("ranges[0].min-temperature = %v, want the derived floor 0", r["min-temperature"])
	}
	// Runtime-only state must stay out of the config JSON.
	for _, key := range []string{"hw-idx", "channel-count", "disabled", "hwmon-dir"} {
		if _, present := fan[key]; present {
			t.Errorf("config fans[0] leaked runtime key %q", key)
		}
	}

	// The state side: source row 1 sampled at 45°C, the fan commanded to 50%.
	if len(payload.State.Temps) < 2 || payload.State.Temps[1] != 45 {
		t.Errorf("state.temps = %v, want row 1 at 45", payload.State.Temps)
	}
	if len(payload.State.Sampled) < 2 || !payload.State.Sampled[1] {
		t.Errorf("state.sampled = %v, want row 1 sampled", payload.State.Sampled)
	}
	if len(payload.State.PrevFanSpeeds) != 1 || len(payload.State.PrevFanSpeeds[0]) != 1 || payload.State.PrevFanSpeeds[0][0] != 50 {
		t.Errorf("state.prev-fan-speeds = %v, want [[50]]", payload.State.PrevFanSpeeds)
	}
	if len(payload.State.FanRPMs) != 1 || len(payload.State.FanRPMs[0]) != 1 || payload.State.FanRPMs[0][0] != 1234 {
		t.Errorf("state.fan-rpms = %v, want [[1234]]", payload.State.FanRPMs)
	}
}

func TestAPISensors(t *testing.T) {
	hwmonRoot := useFakeHwmonRoot(t)
	devDir := filepath.Join(hwmonRoot, "hwmon0")
	if err := os.Mkdir(devDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{
		"name":        "fakefan\n",
		"pwm1":        "0\n",
		"pwm2":        "0\n",
		"temp1_input": "45000\n",
		"temp2_input": "40000\n",
		"temp1_label": "Tctl\n",
		"fan1_input":  "5000\n",
	} {
		if err := os.WriteFile(filepath.Join(devDir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	powercapRoot := useFakePowercapRoot(t)
	if err := os.Mkdir(filepath.Join(powercapRoot, "intel-rapl:0"), 0o755); err != nil {
		t.Fatal(err)
	}

	var live atomic.Pointer[fleet]
	srv := httptest.NewServer(newAPIMux(&live, filepath.Join(t.TempDir(), "config.yaml")))
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/api/sensors")
	if err != nil {
		t.Fatalf("GET /api/sensors: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if got := resp.Header.Get("Content-Type"); got != "application/json" {
		t.Errorf("Content-Type = %q", got)
	}

	var payload sensorsResponse
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		t.Fatalf("decoding /api/sensors: %v", err)
	}

	if len(payload.Hwmon) != 1 {
		t.Fatalf("hwmon = %v, want one device", payload.Hwmon)
	}
	dev := payload.Hwmon[0]
	if dev.Dir != "hwmon0" || dev.Name != "fakefan" {
		t.Errorf("hwmon[0] = %+v", dev)
	}
	if !slices.Equal(dev.Channels, []int{1, 2}) {
		t.Errorf("hwmon[0].channels = %v, want [1 2]", dev.Channels)
	}
	if !slices.Equal(dev.Temps, []int{1, 2}) {
		t.Errorf("hwmon[0].temps = %v, want [1 2]", dev.Temps)
	}
	if !slices.Equal(dev.Fans, []int{1}) {
		t.Errorf("hwmon[0].fans = %v, want [1]", dev.Fans)
	}
	if dev.TempFile != "temp1_input" {
		t.Errorf("hwmon[0].temp-file = %q", dev.TempFile)
	}
	// The wire shape the frontend's source datalist consumes: temp-labels is
	// an object keyed by temp input number (JSON keys are strings).
	if dev.TempLabels[1] != "Tctl" {
		t.Errorf("hwmon[0].temp-labels = %v, want {1: Tctl}", dev.TempLabels)
	}
	if _, ok := dev.TempLabels[2]; ok {
		t.Errorf("hwmon[0].temp-labels = %v: temp2 has no label file", dev.TempLabels)
	}

	if !slices.Equal(payload.Powercap, []string{"intel-rapl:0"}) {
		t.Errorf("powercap = %v, want [intel-rapl:0]", payload.Powercap)
	}

	// The GPU section needs NVML; on a machine without it the fake agent
	// errors and the section is null, which the contract allows.
	if count := requireNVML(t); len(payload.GPUs) != count {
		t.Errorf("gpus = %v, want %d entries", payload.GPUs, count)
	}
}

func TestAPIStream(t *testing.T) {
	dir := useFakeHwmonRoot(t)
	devDir := filepath.Join(dir, "hwmon0")
	if err := os.Mkdir(devDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{
		"name":        "fakefan\n",
		"pwm1":        "0\n",
		"pwm1_enable": "0\n",
		"temp1_input": "45000\n",
	} {
		if err := os.WriteFile(filepath.Join(devDir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	cfg := []byte(`update-ms: 10
fans:
  - hwmon: fakefan
    channels: [1]
    source: fakefan:temp1_input
    temperature-ranges:
      - max: 60
        fan: 50
`)
	f, err := bringUp(cfg, nil)
	if err != nil {
		t.Fatalf("bringUp failed: %v", err)
	}
	var live atomic.Pointer[fleet]
	live.Store(f)
	stop := make(chan struct{})
	go runMonitoringLoop(&live, stop)
	defer close(stop)

	srv := httptest.NewServer(newAPIMux(&live, filepath.Join(t.TempDir(), "config.yaml")))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/api/stream", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET /api/stream: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if got := resp.Header.Get("Content-Type"); got != "text/event-stream" {
		t.Errorf("Content-Type = %q", got)
	}

	// Collect data events until three have arrived; the last one must carry
	// the fake source's 45°C and the fan's commanded 50%.
	sc := bufio.NewScanner(resp.Body)
	var events int
	var last snapshot
	for sc.Scan() {
		data, ok := strings.CutPrefix(sc.Text(), "data: ")
		if !ok {
			continue
		}
		if err := json.Unmarshal([]byte(data), &last); err != nil {
			t.Fatalf("decoding stream event %q: %v", data, err)
		}
		events++
		if events == 3 {
			break
		}
	}
	if err := sc.Err(); err != nil {
		t.Fatalf("reading stream: %v", err)
	}
	if events < 3 {
		t.Fatalf("got %d stream events, want 3", events)
	}
	if len(last.Temps) < 2 || last.Temps[1] != 45 {
		t.Errorf("stream temps = %v, want row 1 at 45", last.Temps)
	}
	if len(last.Sampled) < 2 || !last.Sampled[1] {
		t.Errorf("stream sampled = %v, want row 1 sampled", last.Sampled)
	}
	if len(last.PrevFanSpeeds) != 1 || len(last.PrevFanSpeeds[0]) != 1 || last.PrevFanSpeeds[0][0] != 50 {
		t.Errorf("stream prev-fan-speeds = %v, want [[50]]", last.PrevFanSpeeds)
	}
}

func TestAPIConfigPOST(t *testing.T) {
	hwmonRoot := useFakeHwmonRoot(t)
	devDir := filepath.Join(hwmonRoot, "hwmon0")
	if err := os.Mkdir(devDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{
		"name":        "fakefan\n",
		"pwm1":        "0\n",
		"pwm1_enable": "0\n",
		"temp1_input": "45000\n",
	} {
		if err := os.WriteFile(filepath.Join(devDir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	configPath := filepath.Join(t.TempDir(), "config.yaml")
	original := []byte("update-ms: 999\n")
	if err := os.WriteFile(configPath, original, 0o644); err != nil {
		t.Fatal(err)
	}

	var live atomic.Pointer[fleet]
	srv := httptest.NewServer(newAPIMux(&live, configPath))
	defer srv.Close()

	valid := []byte(`update-ms: 10
fans:
  - hwmon: fakefan
    channels: [1]
    source: fakefan:temp1_input
    temperature-ranges:
      - max: 60
        fan: 50
`)

	// A valid apply swaps the live fleet and persists it, backing the old
	// file up first.
	if resp := postConfig(t, srv.URL, valid); resp.StatusCode != http.StatusOK {
		t.Fatalf("valid apply: status = %d, want 200", resp.StatusCode)
	}
	if got := liveUpdateMs(t, srv.URL); got != 10 {
		t.Errorf("live update-ms after apply = %d, want 10", got)
	}
	saved, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatalf("reading the persisted config: %v", err)
	}
	if !bytes.Equal(saved, valid) {
		t.Errorf("config.yaml = %q, want the accepted body", saved)
	}
	backups, err := filepath.Glob(configPath + ".bak-*")
	if err != nil {
		t.Fatal(err)
	}
	if len(backups) != 1 {
		t.Fatalf("backups = %v, want one", backups)
	}
	if backed, err := os.ReadFile(backups[0]); err != nil || !bytes.Equal(backed, original) {
		t.Errorf("backup %s = %q, err %v; want the replaced file's content", backups[0], backed, err)
	}

	// A rejected apply keeps the previous fleet and writes nothing.
	resp := postConfig(t, srv.URL, []byte("fans: [\n"))
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("invalid apply: status = %d, want 400", resp.StatusCode)
	}
	var errBody struct {
		Error string `json:"error"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&errBody); err != nil {
		t.Fatalf("decoding the error body: %v", err)
	}
	if errBody.Error == "" {
		t.Error("error body carried no message")
	}
	if got := liveUpdateMs(t, srv.URL); got != 10 {
		t.Errorf("live update-ms after a rejected apply = %d, want the old 10", got)
	}
	if backups, err = filepath.Glob(configPath + ".bak-*"); err != nil {
		t.Fatal(err)
	}
	if len(backups) != 1 {
		t.Errorf("backups = %v after a rejected apply, want still one", backups)
	}

	// Every accepted apply adds one more backup; none is ever removed.
	if resp := postConfig(t, srv.URL, valid); resp.StatusCode != http.StatusOK {
		t.Fatalf("second valid apply: status = %d, want 200", resp.StatusCode)
	}
	if backups, err = filepath.Glob(configPath + ".bak-*"); err != nil {
		t.Fatal(err)
	}
	if len(backups) != 2 {
		t.Errorf("backups = %v after two applies, want two", backups)
	}
}

// postConfig POSTs a raw YAML body to /api/config; the caller checks status.
func postConfig(t *testing.T, baseURL string, body []byte) *http.Response {
	t.Helper()
	resp, err := http.Post(baseURL+"/api/config", "application/yaml", bytes.NewReader(body))
	if err != nil {
		t.Fatalf("POST /api/config: %v", err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	return resp
}

// liveUpdateMs reads the live config's update-ms through /api/state.
func liveUpdateMs(t *testing.T, baseURL string) int {
	t.Helper()
	resp, err := http.Get(baseURL + "/api/state")
	if err != nil {
		t.Fatalf("GET /api/state: %v", err)
	}
	defer resp.Body.Close()
	var payload struct {
		Config struct {
			TimeToUpdate int `json:"update-ms"`
		} `json:"config"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		t.Fatalf("decoding /api/state: %v", err)
	}
	return payload.Config.TimeToUpdate
}

func TestAPIManualFan(t *testing.T) {
	hwmonRoot := useFakeHwmonRoot(t)
	devDir := filepath.Join(hwmonRoot, "hwmon0")
	if err := os.Mkdir(devDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{
		"name":        "fakefan\n",
		"pwm1":        "0\n",
		"pwm1_enable": "0\n",
		"temp1_input": "45000\n",
	} {
		if err := os.WriteFile(filepath.Join(devDir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	cfg := []byte(`update-ms: 10
fans:
  - hwmon: fakefan
    channels: [1]
    source: fakefan:temp1_input
    temperature-ranges:
      - max: 60
        fan: 50
`)
	f, err := bringUp(cfg, nil)
	if err != nil {
		t.Fatalf("bringUp failed: %v", err)
	}
	var live atomic.Pointer[fleet]
	live.Store(f)
	// One monitoring cycle: the curve commands the fan's 50% band.
	processDevices(f.config, f.state, true)

	srv := httptest.NewServer(newAPIMux(&live, filepath.Join(t.TempDir(), "config.yaml")))
	defer srv.Close()

	pwmPath := filepath.Join(devDir, "pwm1")
	if got := readFakeFileInt(t, pwmPath); got != 128 {
		t.Fatalf("pwm1 after the first cycle = %d, want 128 (50%% of 255, rounded)", got)
	}

	// The override writes the hardware outright and the snapshot shows it
	// before the next cycle.
	resp := postManual(t, srv.URL, `{"fan":0,"speed":80}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("manual set: status = %d, want 200", resp.StatusCode)
	}
	if got := readFakeFileInt(t, pwmPath); got != 204 {
		t.Errorf("pwm1 after the override = %d, want 204 (80%% of 255, rounded)", got)
	}
	if got := stateFanSpeed(t, srv.URL); got != 80 {
		t.Errorf("state prev-fan-speeds[0][0] = %d, want 80", got)
	}
	if got := stateSpeedField(t, srv.URL, "prev-commanded"); got != 80 {
		t.Errorf("state prev-commanded[0][0] = %d, want 80", got)
	}

	// The monitoring loop leaves the overridden channel alone: the curve still
	// demands 50%, but pwm1 keeps the override.
	processDevices(f.config, f.state, true)
	if got := readFakeFileInt(t, pwmPath); got != 204 {
		t.Errorf("pwm1 after another cycle = %d, want the override's 204", got)
	}

	// Release (no speed): the next cycle resumes curve control.
	resp = postManual(t, srv.URL, `{"fan":0}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("manual release: status = %d, want 200", resp.StatusCode)
	}
	processDevices(f.config, f.state, true)
	if got := readFakeFileInt(t, pwmPath); got != 128 {
		t.Errorf("pwm1 after the release = %d, want the curve's 128", got)
	}

	// Rejections: unknown fan row, out-of-range speed/channel, malformed and
	// unknown-field bodies all answer 400 and change nothing.
	for _, body := range []string{
		`{"fan":1,"speed":50}`,
		`{"fan":-1,"speed":50}`,
		`{"fan":0,"speed":101}`,
		`{"fan":0,"speed":-1}`,
		`{"fan":0,"channels":[1],"speed":50}`,
		`{"fan":0,"channels":[-1],"speed":50}`,
		`{"fan":0,"speed":50,}`,
		`{"fan":0,"nope":1}`,
	} {
		resp := postManual(t, srv.URL, body)
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("POST %s: status = %d, want 400", body, resp.StatusCode)
		}
		resp.Body.Close()
	}
	if got := readFakeFileInt(t, pwmPath); got != 128 {
		t.Errorf("pwm1 after the rejected bodies = %d, want the curve's 128", got)
	}
}

// postManual POSTs a JSON body to /api/fans/manual; the caller checks status.
func postManual(t *testing.T, baseURL, body string) *http.Response {
	t.Helper()
	resp, err := http.Post(baseURL+"/api/fans/manual", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatalf("POST /api/fans/manual %s: %v", body, err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	return resp
}

// readFakeFileInt reads a fake-sysfs file the fake agent wrote, as an int.
func readFakeFileInt(t *testing.T, path string) int {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("reading %s: %v", path, err)
	}
	v, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		t.Fatalf("parsing %s = %q: %v", path, data, err)
	}
	return v
}

// stateFanSpeed reads state.prev-fan-speeds[0][0] through /api/state.
func stateFanSpeed(t *testing.T, baseURL string) int {
	return stateSpeedField(t, baseURL, "prev-fan-speeds")
}

// stateSpeedField reads state.<field>[0][0] through /api/state.
func stateSpeedField(t *testing.T, baseURL, field string) int {
	t.Helper()
	resp, err := http.Get(baseURL + "/api/state")
	if err != nil {
		t.Fatalf("GET /api/state: %v", err)
	}
	defer resp.Body.Close()
	var payload struct {
		State struct {
			PrevFanSpeeds [][]int `json:"prev-fan-speeds"`
			PrevCommanded [][]int `json:"prev-commanded"`
		} `json:"state"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		t.Fatalf("decoding /api/state: %v", err)
	}
	rows := payload.State.PrevFanSpeeds
	if field == "prev-commanded" {
		rows = payload.State.PrevCommanded
	}
	if len(rows) != 1 || len(rows[0]) != 1 {
		t.Fatalf("state.%s = %v, want one row of one channel", field, rows)
	}
	return rows[0][0]
}

func TestAPIPortFlag(t *testing.T) {
	if port, err := apiPort(nil); err != nil || port != defaultAPIPort {
		t.Errorf("apiPort(nil) = %d, %v, want the default", port, err)
	}
	if port, err := apiPort([]string{"--port", "21002"}); err != nil || port != 21002 {
		t.Errorf("apiPort(--port 21002) = %d, %v", port, err)
	}
	for _, bad := range [][]string{
		{"--port"},
		{"--port", "abc"},
		{"--port", "0"},
		{"--port", "-1"},
		{"--port", "65536"},
	} {
		if _, err := apiPort(bad); err == nil {
			t.Errorf("apiPort(%v) accepted a bad port", bad)
		}
	}
}

func TestAPICrossOriginGuard(t *testing.T) {
	var live atomic.Pointer[fleet]
	live.Store(&fleet{config: Config{TimeToUpdate: 1000}, state: &daemonState{}})
	srv := httptest.NewServer(newAPIMux(&live, filepath.Join(t.TempDir(), "config.yaml")))
	defer srv.Close()

	// A local client (the GUI, curl): loopback Host, no Sec-Fetch-Site.
	resp, err := http.Get(srv.URL + "/api/state")
	if err != nil {
		t.Fatalf("GET /api/state: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("local GET /api/state status = %d, want 200", resp.StatusCode)
	}

	// A CSRF request from another web page: browsers mark it cross-site.
	req, err := http.NewRequest("GET", srv.URL+"/api/state", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("cross-site GET: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("cross-site GET status = %d, want 403", resp.StatusCode)
	}

	// DNS rebinding: the request reaches the loopback listener but carries
	// the attacker's Host.
	req, err = http.NewRequest("GET", srv.URL+"/api/state", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Host = "evil.example"
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("rebound GET: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("rebound GET status = %d, want 403", resp.StatusCode)
	}

	// The Host parser accepts the loopback names and nothing else.
	for _, good := range []string{"127.0.0.1:21002", "127.0.0.2:21002", "[::1]:21002", "localhost", "localhost:21002", "127.0.0.1"} {
		if !loopbackHost(good) {
			t.Errorf("loopbackHost(%q) = false, want true", good)
		}
	}
	for _, bad := range []string{"evil.example", "", "localhost.evil.example", "192.168.1.1:21002"} {
		if loopbackHost(bad) {
			t.Errorf("loopbackHost(%q) = true, want false", bad)
		}
	}
}

func TestAPIFrontendAndSourceAddrs(t *testing.T) {
	dir := useFakeHwmonRoot(t)
	devDir := filepath.Join(dir, "hwmon0")
	if err := os.Mkdir(devDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{
		"name":        "fakefan\n",
		"pwm1":        "0\n",
		"pwm1_enable": "0\n",
		"temp1_input": "45000\n",
	} {
		if err := os.WriteFile(filepath.Join(devDir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	cfg := []byte(`update-ms: 10
fans:
  - hwmon: fakefan
    channels: [1]
    source: fakefan:temp1_input
    temperature-ranges:
      - max: 60
        fan: 50
`)
	f, err := bringUp(cfg, nil)
	if err != nil {
		t.Fatalf("bringUp failed: %v", err)
	}
	var live atomic.Pointer[fleet]
	live.Store(f)
	processDevices(f.config, f.state, true)

	srv := httptest.NewServer(newAPIMux(&live, filepath.Join(t.TempDir(), "config.yaml")))
	defer srv.Close()

	// The GUI page itself: "/" serves the embedded index.html, "/app.js" the
	// script, and anything else under the catch-all 404s.
	resp, err := http.Get(srv.URL + "/")
	if err != nil {
		t.Fatalf("GET /: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET / status = %d, want 200", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
		t.Errorf("GET / Content-Type = %q, want text/html", ct)
	}
	if !strings.Contains(string(body), "<title>curve-commander</title>") {
		t.Errorf("GET / body does not look like the GUI page: %.80q", body)
	}

	resp, err = http.Get(srv.URL + "/app.js")
	if err != nil {
		t.Fatalf("GET /app.js: %v", err)
	}
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /app.js status = %d, want 200", resp.StatusCode)
	}
	if !strings.Contains(string(body), "function toYAML") {
		t.Errorf("GET /app.js body does not look like the GUI script: %.80q", body)
	}

	resp, err = http.Get(srv.URL + "/missing")
	if err != nil {
		t.Fatalf("GET /missing: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("GET /missing status = %d, want 404", resp.StatusCode)
	}

	// The join key: source row 0 is the placeholder, row 1 the fan's source.
	var payload struct {
		State struct {
			SourceAddrs []string `json:"source-addrs"`
		} `json:"state"`
	}
	resp, err = http.Get(srv.URL + "/api/state")
	if err != nil {
		t.Fatalf("GET /api/state: %v", err)
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		t.Fatalf("decoding /api/state: %v", err)
	}
	resp.Body.Close()
	if !slices.Equal(payload.State.SourceAddrs, []string{"", "fakefan:temp1_input"}) {
		t.Errorf("state.source-addrs = %q, want [\"\" fakefan:temp1_input]", payload.State.SourceAddrs)
	}
}
