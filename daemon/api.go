package main

// The daemon's GUI HTTP surface: loopback-only listener that serves the live
// config and the last monitoring cycle's row state as JSON.

import (
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

// defaultAPIPort is the GUI API's port; --port N overrides it.
const defaultAPIPort = 21002

// snapshot is the last monitoring cycle's row state, cloned under
// daemonState.snapMu so the /api/state handler can read it from its own
// goroutine without racing the monitoring loop. Source rows are indexed
// parallel to config.sourceList (row 0 is the unused placeholder); fan rows
// parallel to config.fans. The monitoring loop replaces the whole snapshot
// every cycle and never mutates one in place, so a reader that copied the
// struct keeps a consistent view of its own copy.
type snapshot struct {
	// Temps/Sampled are per source row: the combined temperature and whether
	// the row sampled at all this cycle (an unreadable or all-glitch source
	// leaves its row unsampled).
	Temps   []int  `json:"temps"`
	Sampled []bool `json:"sampled"`
	// PrevFanSpeeds[fan row][channel] is the last commanded speed, config
	// space (fan-offsets excluded).
	PrevFanSpeeds [][]int `json:"prev-fan-speeds"`
	// PrevCommanded[fan row][channel] is the last value actually written to
	// the hardware (fan-offsets applied; a manual override writes verbatim).
	PrevCommanded [][]int `json:"prev-commanded"`
	// FanRPMs[fan row][channel] is the last cycle's actual tach reading, -1
	// when the chip does not expose one (NVML rows: nvmlDeviceGetFanSpeedRPM;
	// hwmon rows: the sysfs fan%d_input).
	FanRPMs [][]int `json:"fan-rpms"`
	// CriticalActive/FloorAuto[fan row] say whether the row is in emergency
	// cooling or was last left to driver/firmware control.
	CriticalActive []bool `json:"critical-active"`
	FloorAuto      []bool `json:"floor-auto"`
	// SourceAddrs[i] identifies source row i by its address string (row 0 is
	// the unused placeholder, ""): the GUI's join key between a fan input's
	// source: and the temps row. Static per fleet, so it rides along in every
	// snapshot instead of the GUI re-deriving the row order.
	SourceAddrs []string `json:"source-addrs"`
}

// recordSnapshot stores this cycle's row state for the /api/state reader.
// Called by the monitoring loop at the end of every cycle; the slices are
// cloned because the loop keeps mutating the originals in place next cycle.
func (s *daemonState) recordSnapshot(temps []int, sampled []bool) {
	speeds := make([][]int, len(s.prevFanSpeeds))
	for i := range speeds {
		speeds[i] = slices.Clone(s.prevFanSpeeds[i])
	}
	commanded := make([][]int, len(s.prevCommanded))
	for i := range commanded {
		commanded[i] = slices.Clone(s.prevCommanded[i])
	}
	rpms := make([][]int, len(s.fanRPMs))
	for i := range rpms {
		rpms[i] = slices.Clone(s.fanRPMs[i])
	}
	snap := snapshot{
		Temps:          slices.Clone(temps),
		Sampled:        slices.Clone(sampled),
		PrevFanSpeeds:  speeds,
		PrevCommanded: commanded,
		FanRPMs:        rpms,
		CriticalActive: slices.Clone(s.criticalActive),
		FloorAuto:      slices.Clone(s.floorAuto),
		// Immutable after newDaemonState: no clone needed, same as the struct.
		SourceAddrs: s.sourceAddrs,
	}
	s.snapMu.Lock()
	s.snap = snap
	s.snapMu.Unlock()
}

// liveSnapshot returns the last recorded cycle state.
func (s *daemonState) liveSnapshot() snapshot {
	s.snapMu.Lock()
	defer s.snapMu.Unlock()
	return s.snap
}

// setSnapshotSpeed records an out-of-loop write (a manual override) in the
// last recorded snapshot, so /api/state and /api/stream show it before the
// next cycle. The row is replaced, not mutated in place: a liveSnapshot
// reader may still be holding the previous row slice.
func (s *daemonState) setSnapshotSpeed(row, dim, pct int) {
	s.snapMu.Lock()
	defer s.snapMu.Unlock()
	if row >= len(s.snap.PrevFanSpeeds) || dim >= len(s.snap.PrevFanSpeeds[row]) {
		return
	}
	speeds := slices.Clone(s.snap.PrevFanSpeeds[row])
	speeds[dim] = pct
	s.snap.PrevFanSpeeds[row] = speeds
	if dim < len(s.snap.PrevCommanded[row]) {
		commanded := slices.Clone(s.snap.PrevCommanded[row])
		commanded[dim] = pct
		s.snap.PrevCommanded[row] = commanded
	}
}

// stateResponse is the /api/state payload: the live config (the same struct
// the YAML expresses, via its json: tags) plus the last cycle's row state.
type stateResponse struct {
	Config Config   `json:"config"`
	State  snapshot `json:"state"`
}

// sensorsResponse is the /api/sensors payload: the JSON form of the three
// enumeration flags (--list-hwmon, --list-gpus, --list-powercap). A section
// the agent cannot answer comes back empty (null) rather than as an HTTP
// error: the daemon already fails at startup when the agent is unreachable,
// so a mid-run agent outage is a logged warning, not a status code.
type sensorsResponse struct {
	Hwmon    []pwmFanDevice `json:"hwmon"`
	GPUs     []gpuSensor    `json:"gpus"`
	Powercap []string       `json:"powercap"`
}

// gpuSensor is one NVIDIA device's identity plus its live temperature and
// power-limit figures: the JSON form of one --list-gpus block. -1 figures
// mean "unavailable", the same sentinel gpuIdentity uses.
type gpuSensor struct {
	Index     int    `json:"index"`
	UUID      string `json:"uuid"`
	Name      string `json:"name"`
	FanCount  int    `json:"fan-count"`
	TempC     int    `json:"temp-c"`
	MinPowerW int    `json:"min-power-w"`
	MaxPowerW int    `json:"max-power-w"`
	CurPowerW int    `json:"cur-power-w"`
	// FanRPMs[channel] is each fan's actual tach reading in RPM, parallel to
	// FanCount; nil when the card has no controllable fans, -1 entries where
	// the driver does not answer nvmlDeviceGetFanSpeedRPM.
	FanRPMs []int `json:"fan-rpms"`
}

// gpuSensors enumerates the GPUs for /api/sensors, mirroring the
// --list-gpus listing: identity via gpuIdentity, temperature via the
// gpu-temp op. Devices whose identity cannot be read are skipped, like
// every other caller of gpuIdentity.
func gpuSensors() []gpuSensor {
	countText, err := agent.do("list-gpus")
	if err != nil {
		dedupedLog.logf("WARN: gpu enumeration failed: %v", err)
		return nil
	}
	count, err := strconv.Atoi(countText)
	if err != nil {
		dedupedLog.logf("WARN: agent reported a bad device count %q", countText)
		return nil
	}
	sensors := make([]gpuSensor, 0, count)
	for i := range count {
		uuid, name, fanCount, minMW, maxMW, curMW, err := gpuIdentity(i)
		if err != nil {
			dedupedLog.logf("WARN: unable to read identity for GPU %d: %v", i, err)
			continue
		}
		g := gpuSensor{
			Index:     i,
			UUID:      uuid,
			Name:      name,
			FanCount:  fanCount,
			TempC:     -1,
			MinPowerW: watts(minMW),
			MaxPowerW: watts(maxMW),
			CurPowerW: watts(curMW),
		}
		if v, err := agentInt("gpu-temp", strconv.Itoa(i)); err == nil {
			g.TempC = v
		}
		for f := range fanCount {
			rpm := -1
			if v, err := agentInt("gpu-fan-rpm", strconv.Itoa(i), strconv.Itoa(f)); err == nil {
				rpm = v
			}
			g.FanRPMs = append(g.FanRPMs, rpm)
		}
		sensors = append(sensors, g)
	}
	return sensors
}

// watts converts the agent's milliwatt figures to watts, keeping -1 as
// "unavailable" (integer division would fold -1 mW into 0 W).
func watts(mw int) int {
	if mw < 0 {
		return -1
	}
	return mw / 1000
}

// maxConfigBody caps the POST /api/config body: configs are kilobytes, and a
// runaway paste must not be able to eat the daemon's memory.
const maxConfigBody = 1 << 20

// applyMu serializes config applies so two concurrent POSTs cannot interleave
// their backup-then-rename. SIGHUP readers need no lock: persistConfig's
// rename means they only ever see a whole file.
var applyMu sync.Mutex

// newAPIMux routes the GUI API. Method-aware patterns are all Go 1.22's
// ServeMux gives us. configPath is the file POST /api/config persists to.
func newAPIMux(live *atomic.Pointer[fleet], configPath string) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/state", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		f := live.Load()
		if err := json.MarshalWrite(w, stateResponse{
			Config: f.config,
			State:  f.state.liveSnapshot(),
		}); err != nil {
			// The response is already being written; the client sees a
			// truncated body either way.
			log.Printf("ERROR: /api/state: encoding: %v", err)
		}
	})
	mux.HandleFunc("GET /api/sensors", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if err := json.MarshalWrite(w, sensorsResponse{
			Hwmon:    scanHwmonDevices(),
			GPUs:     gpuSensors(),
			Powercap: powercapDomains(),
		}); err != nil {
			log.Printf("ERROR: /api/sensors: encoding: %v", err)
		}
	})
	mux.HandleFunc("GET /api/stream", streamHandler(live))
	// The GUI page itself: the embedded frontend directory, served at "/".
	mux.Handle("GET /", http.FileServerFS(webFS))
	mux.HandleFunc("POST /api/fans/manual", func(w http.ResponseWriter, r *http.Request) {
		var req manualFanRequest
		body := http.MaxBytesReader(w, r.Body, 1<<16)
		if err := json.UnmarshalRead(body, &req, json.RejectUnknownMembers(true)); err != nil {
			writeAPIError(w, http.StatusBadRequest, err)
			return
		}
		if err := applyManualFan(live.Load(), req); err != nil {
			writeAPIError(w, http.StatusBadRequest, err)
		}
	})
	mux.HandleFunc("POST /api/config", func(w http.ResponseWriter, r *http.Request) {
		applyMu.Lock()
		defer applyMu.Unlock()

		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxConfigBody))
		if err != nil {
			writeAPIError(w, http.StatusBadRequest, err)
			return
		}
		// The same bringUp the SIGHUP path uses: any rejection keeps the
		// previous fleet running, so a bad apply can never take the daemon
		// down or leave it without a config.
		f, err := bringUp(body, live.Load())
		if err != nil {
			writeAPIError(w, http.StatusBadRequest, err)
			return
		}
		live.Store(f)
		log.Println("INFO: Configuration applied via POST /api/config; live from the next cycle.")
		if err := persistConfig(configPath, body); err != nil {
			// The fleet is live; only persistence failed. The contract is
			// "200 on swap", so this stays a logged ERROR, not a status.
			log.Printf("ERROR: config applied but saving %s failed: %v", configPath, err)
		}
	})
	return guardCrossOrigin(mux)
}

// guardCrossOrigin rejects a CSRF request initiated from another web page
// and DNS rebinding
func guardCrossOrigin(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Sec-Fetch-Site") == "cross-site" || !loopbackHost(r.Host) {
			writeAPIError(w, http.StatusForbidden, errors.New("cross-origin request rejected: the GUI API serves the loopback address only"))
			return
		}
		next.ServeHTTP(w, r)
	})
}

// loopbackHost reports whether an HTTP Host header names the local machine
// ("127.0.0.1:port", "[::1]:port", "localhost" or "localhost:port").
func loopbackHost(host string) bool {
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	return host == "localhost" || net.ParseIP(host).IsLoopback()
}

// manualFanRequest is the POST /api/fans/manual body: it names one fans:
// entry by row index, optionally a subset of its channel dimensions, and
// either commands a speed (0-100, overriding the curve for those channels)
// or releases them back to curve control (speed null or absent).
type manualFanRequest struct {
	Fan      int   `json:"fan"`
	Channels []int `json:"channels"`
	Speed    *int  `json:"speed"`
}

// applyManualFan is the POST /api/fans/manual body: it commands the named
// channels of one fan item outright (test-mode parity) or releases them back
// to curve control. agentMu serializes against the monitoring loop so the
// override and the speed bookkeeping never race a cycle; the loop itself
// skips overridden channels (see processDevices). An applied override is
// immediate and lasts until released or the config is hot-reloaded (which
// builds a fresh daemonState); the override outranks critical-temp and
// floor policy.
func applyManualFan(f *fleet, req manualFanRequest) error {
	config := f.config
	if req.Fan < 0 || req.Fan >= len(config.Fans) {
		return fmt.Errorf("fan %d: the live config has %d fans: entries", req.Fan, len(config.Fans))
	}
	fan := &config.Fans[req.Fan]
	if fan.disabled {
		return fmt.Errorf("fan %d (%s) is disabled; its channels are not under daemon control", req.Fan, fan.label(req.Fan))
	}
	if req.Speed != nil && (*req.Speed < 0 || *req.Speed > 100) {
		return fmt.Errorf("speed %d%% is outside 0-100", *req.Speed)
	}
	dims := req.Channels
	if dims == nil {
		dims = make([]int, fan.channelCount)
		for c := range dims {
			dims[c] = c
		}
	}
	s := f.state
	s.agentMu.Lock()
	defer s.agentMu.Unlock()
	for _, dim := range dims {
		if dim < 0 || dim >= fan.channelCount {
			return fmt.Errorf("channel %d: fan %d drives %d channel(s)", dim, req.Fan, fan.channelCount)
		}
		if req.Speed == nil {
			if err := releaseManualChannel(f, req.Fan, dim); err != nil {
				return err
			}
			s.manual[req.Fan][dim] = -1
			s.prevFanSpeeds[req.Fan][dim] = -1
			s.prevCommanded[req.Fan][dim] = -1
			s.setSnapshotSpeed(req.Fan, dim, -1)
			continue
		}
		if !s.writeChannel(config, req.Fan, dim, *req.Speed) {
			return fmt.Errorf("fan %d channel %d: the write failed (see the daemon log)", req.Fan, dim)
		}
		s.manual[req.Fan][dim] = *req.Speed
		s.prevFanSpeeds[req.Fan][dim] = *req.Speed
		s.prevCommanded[req.Fan][dim] = *req.Speed
		s.setSnapshotSpeed(req.Fan, dim, *req.Speed)
	}
	return nil
}

// releaseManualChannel returns one channel to driver/firmware control, the
// same write test mode's release performs: sysfs channels get their startup
// pwmN_enable value back, NVML channels the temperature-continuous policy.
// Curve control resumes on the next monitoring cycle (the loop sees the
// channel's speed as unknown again and rewrites it).
func releaseManualChannel(f *fleet, fanRow, dim int) error {
	fan := &f.config.Fans[fanRow]
	if fan.Hwmon != nil {
		return fan.releaseSysfsChannel(dim)
	}
	_, err := agent.do("release-gpu-fan", strconv.Itoa(fan.hwIdx), strconv.Itoa(fan.nvmlChan(dim)))
	return err
}

// writeAPIError answers with the error as a JSON {"error": ...} body, the
// shape the GUI's inline validation display consumes.
func writeAPIError(w http.ResponseWriter, status int, err error) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if encErr := json.MarshalWrite(w, struct {
		Error string `json:"error"`
	}{err.Error()}); encErr != nil {
		log.Printf("ERROR: writing API error response: %v", encErr)
	}
}

// persistConfig saves an accepted config body to configPath: the previous file
// is backed up first to config.yaml.bak-<ns>, then the new content lands via
// a temp file + rename so readers (SIGHUP, restarts) only ever see a whole
// file.
func persistConfig(configPath string, data []byte) error {
	mode := os.FileMode(0o644)
	old, err := os.ReadFile(configPath)
	switch {
	case err == nil:
		if st, serr := os.Stat(configPath); serr == nil {
			mode = st.Mode().Perm()
		}
		backup := fmt.Sprintf("%s.bak-%s", configPath, time.Now().Format("20060102-150405.000000000"))
		if werr := os.WriteFile(backup, old, mode); werr != nil {
			return fmt.Errorf("backing up %s to %s: %w", configPath, backup, werr)
		}
	case !errors.Is(err, os.ErrNotExist):
		return fmt.Errorf("reading %s for backup: %w", configPath, err)
	}

	tmp, err := os.CreateTemp(filepath.Dir(configPath), ".config.yaml-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name()) // no-op once the rename succeeded
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(mode); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), configPath)
}

// streamHandler serves GET /api/stream: the last monitoring cycle's snapshot
// (the same shape /api/state's "state" key carries) as SSE data events, one
// event per update-ms tick. It reads the recorded snapshot rather than being
// pushed into by the monitoring loop, so the loop stays unaware of the API;
// EventSource reconnects on its own if the daemon restarts. The push rate
// follows the live config's update-ms, so a hot reload changes it without a
// reconnect.
func streamHandler(live *atomic.Pointer[fleet]) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		flusher, ok := w.(http.Flusher)
		if !ok {
			http.Error(w, "streaming unsupported", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Connection", "keep-alive")

		interval := time.Duration(live.Load().config.TimeToUpdate) * time.Millisecond
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-r.Context().Done():
				return // client gone
			case <-ticker.C:
			}
			f := live.Load()
			data, err := json.Marshal(f.state.liveSnapshot())
			if err != nil {
				log.Printf("ERROR: /api/stream: encoding: %v", err)
				return
			}
			if _, err := fmt.Fprintf(w, "data: %s\n\n", data); err != nil {
				return // client gone
			}
			flusher.Flush()
			if next := time.Duration(f.config.TimeToUpdate) * time.Millisecond; next != interval {
				interval = next
				ticker.Reset(next)
			}
		}
	}
}

// startAPI brings up the loopback GUI API on port. A bind failure is fatal
// for the daemon: a port clash must be noticed, not silently leave the GUI
// without data.
func startAPI(live *atomic.Pointer[fleet], configPath string, port int) error {
	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
	srv := &http.Server{
		Addr:              addr,
		Handler:           newAPIMux(live, configPath),
		ReadHeaderTimeout: 5 * time.Second,
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("GUI API on %s: %w", addr, err)
	}
	log.Printf("INFO: GUI API listening on http://%s", addr)
	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Printf("ERROR: GUI API server: %v", err)
		}
	}()
	return nil
}

// httpDisabled reports whether --disable-http was passed: the daemon then
// monitors and hot-reloads as usual but never listens on the GUI API.
func httpDisabled(args []string) bool {
	return slices.Contains(args, "--disable-http")
}

// apiPort extracts the --port N override from the daemon-mode arguments;
// absent means defaultAPIPort.
func apiPort(args []string) (int, error) {
	for i, arg := range args {
		if arg != "--port" {
			continue
		}
		if i+1 >= len(args) {
			return 0, errors.New("--port requires a value")
		}
		port, err := strconv.Atoi(args[i+1])
		if err != nil || port <= 0 || port > 65535 {
			return 0, fmt.Errorf("--port %q is not a valid port number", args[i+1])
		}
		return port, nil
	}
	return defaultAPIPort, nil
}
