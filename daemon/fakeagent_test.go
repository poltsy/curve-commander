package main

// fakeagent_test.go stands in for the root agent during the daemon test suite.
//
// fakeAgentServer speaks the real line protocol over a real Unix socket and
// delegates every op to the same backing the production agent uses (NVML
// in-process, the real filesystem), so the daemon-side tests exercise the
// actual client/server path instead of a hand-waved stand-in.
//
// One deliberate relaxation versus the production agent: the class roots the
// semantic ops resolve against (fakeHwmonClass, fakePowercapClass) are vars
// the fake-tree tests point at a t.TempDir() tree. The agent's roots are
// constants; its trust boundary (validSysfsName + its own roots) is the
// agent's to enforce.
//
// If the agent's op semantics ever change, this fixture must change with
// them; the protocol-level invariants (OK/ERR lines, the exact "ENOENT" and
// "not-supported" sentinels, the tab-separated scan-hwmon payload) are
// mirrored here on purpose. The ops below are deliberately a copy of the
// agent/main.go implementations; the agent is a separate main package the
// daemon cannot import, so the mirror lives in tests rather than in shared
// production code.
import (
	"bufio"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/tmc/lib/nvidia/nvml"
)

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "cc-fake-agent")
	if err != nil {
		fmt.Fprintln(os.Stderr, "fake agent: mkdir:", err)
		os.Exit(1)
	}
	addr := filepath.Join(dir, "agent.sock")
	ln, err := net.Listen("unix", addr)
	if err != nil {
		fmt.Fprintln(os.Stderr, "fake agent: listen:", err)
		os.RemoveAll(dir)
		os.Exit(1)
	}
	go serveFakeAgent(ln)

	var derr error
	agent, derr = connectAgent(addr)
	if derr != nil {
		fmt.Fprintln(os.Stderr, "fake agent: connect:", derr)
		ln.Close()
		os.RemoveAll(dir)
		os.Exit(1)
	}

	code := m.Run()
	agent.Close()
	ln.Close()
	os.RemoveAll(dir)
	os.Exit(code)
}

// serveFakeAgent accepts connections and answers each request line with the
// same OK/ERR framing the production agent uses.
func serveFakeAgent(ln net.Listener) {
	for {
		conn, err := ln.Accept()
		if err != nil {
			return // listener closed at test end
		}
		go func() {
			defer conn.Close()
			sc := bufio.NewScanner(conn)
			w := bufio.NewWriter(conn)
			for sc.Scan() {
				payload, ferr := fakeDispatch(sc.Text())
				resp := "ERR " + fakeErrText(ferr)
				if ferr == nil {
					resp = "OK"
					if payload != "" {
						resp += " " + payload
					}
				}
				if _, werr := fmt.Fprintln(w, resp); werr != nil {
					return // client hung up
				}
				w.Flush()
			}
		}()
	}
}

// fakeErrText flattens an error to one line for the protocol, as the agent does.
func fakeErrText(err error) string {
	if err == nil {
		return ""
	}
	return strings.TrimSpace(strings.ReplaceAll(err.Error(), "\n", " "))
}

// fakeNVMLReady / fakeNVMLMu mirror the agent's lazy NVML state: one Init
// attempt (no 60s retry window in tests), NVML calls serialized.
var (
	fakeNVMLReady atomic.Bool
	fakeNVMLMu    sync.Mutex
)

// The class roots the semantic ops resolve against: tests override them with
// a fake tree (and restore it with t.Cleanup).
var (
	fakeHwmonClass    = "/sys/class/hwmon"
	fakePowercapClass = "/sys/class/powercap"
)

// useFakeHwmonRoot points fakeHwmonClass at a fresh temp dir for the duration
// of t (restored via t.Cleanup). Any test whose ops read or write the fake
// tree must call it, or they touch the real /sys/class/hwmon.
func useFakeHwmonRoot(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	setFakeHwmonRoot(t, dir)
	return dir
}

// useFakePowercapRoot does the same for fakePowercapClass.
func useFakePowercapRoot(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	old := fakePowercapClass
	fakePowercapClass = dir
	t.Cleanup(func() { fakePowercapClass = old })
	return dir
}

// setFakeHwmonRoot redirects fakeHwmonClass at an existing path (tests use it
// for the missing-tree cases too).
func setFakeHwmonRoot(t *testing.T, dir string) {
	t.Helper()
	old := fakeHwmonClass
	fakeHwmonClass = dir
	t.Cleanup(func() { fakeHwmonClass = old })
}

func fakeEnsureNVML() error {
	if fakeNVMLReady.Load() {
		return nil
	}
	if err := nvml.Init(); err == nil {
		fakeNVMLReady.Store(true)
		return nil
	} else {
		return fmt.Errorf("unable to initialize NVML: %w", err)
	}
}

// fakeDispatch routes one request line, mirroring the agent's dispatch op for
// op.
func fakeDispatch(line string) (string, error) {
	fields := strings.Fields(line)
	if len(fields) == 0 {
		return "", errors.New("empty request")
	}
	op, args := fields[0], fields[1:]
	switch op {
	case "ping":
		return "", nil
	case "list-gpus":
		return fakeListGPUs()
	case "gpu-info":
		return fakeWithGPU(args, func(d nvml.Device) (any, error) {
			uuid := ""
			if v, err := d.UUID(); err == nil {
				uuid = strings.TrimSpace(v)
			}
			name := ""
			if v, err := d.Name(); err == nil {
				name = v
			}
			fanCount := -1
			if v, err := d.NumFans(); err == nil {
				fanCount = int(v)
			}
			minMW, maxMW, curMW := -1, -1, -1
			var minLim, maxLim uint32
			if err := d.PowerManagementLimitConstraints(&minLim, &maxLim); err == nil {
				minMW, maxMW = int(minLim), int(maxLim)
				if cur, err := d.PowerManagementLimit(); err == nil {
					curMW = int(cur)
				}
			}
			return strings.Join([]string{uuid, name, strconv.Itoa(fanCount),
				strconv.Itoa(minMW), strconv.Itoa(maxMW), strconv.Itoa(curMW)}, "\t"), nil
		})
	case "gpu-temp":
		return fakeGPURead(args, func(d nvml.Device) (any, error) {
			temp, err := d.Temperature(nvml.TemperatureGpu)
			if err != nil {
				return nil, fmt.Errorf("GPU temperature unavailable: %w", err)
			}
			return temp, nil
		})
	case "gpu-energy":
		return fakeGPURead(args, func(d nvml.Device) (any, error) {
			e, err := d.TotalEnergyConsumption()
			if err != nil {
				return nil, fmt.Errorf("board energy counter unavailable: %w", err)
			}
			return e, nil
		})
	case "gpu-fan-speed":
		return fakeGPUFanSpeed(args)
	case "gpu-fan-rpm":
		return fakeGPUFanRPM(args)
	case "set-gpu-fan":
		return fakeSetGPUFan(args)
	case "release-gpu-fan":
		return fakeReleaseGPUFan(args)
	case "gpu-thresholds":
		return fakeGPUThresholds(args)
	case "set-power-limit":
		return fakeSetPowerLimit(args)
	case "kill-gpu-procs":
		return fakeKillGPUProcs(args)
	case "hwmon-temp":
		return fakeHwmonFile(args, "temp%d_input")
	case "hwmon-fan":
		return fakeHwmonFile(args, "fan%d_input")
	case "hwmon-pwm":
		return fakeHwmonFile(args, "pwm%d")
	case "hwmon-pwm-enable":
		return fakeHwmonFile(args, "pwm%d_enable")
	case "powercap-list":
		return fakePowercapList(args)
	case "powercap-read":
		return fakePowercapRead(args)
	case "scan-hwmon":
		return fakeScanHwmon(args)
	default:
		return "", fmt.Errorf("unknown op %q", op)
	}
}

// fakeWithGPU mirrors the agent's withGPU: bounds-check and hand fn the device.
func fakeWithGPU(args []string, fn func(nvml.Device) (any, error)) (string, error) {
	if len(args) != 1 {
		return "", fmt.Errorf("expected 1 arg, got %d", len(args))
	}
	idx, err := strconv.Atoi(args[0])
	if err != nil {
		return "", fmt.Errorf("bad GPU index %q", args[0])
	}
	if err := fakeEnsureNVML(); err != nil {
		return "", err
	}
	fakeNVMLMu.Lock()
	defer fakeNVMLMu.Unlock()
	count, err := nvml.DeviceGetCount()
	if err != nil {
		return "", fmt.Errorf("unable to get NVIDIA device count: %w", err)
	}
	if idx < 0 || idx >= int(count) {
		return "", fmt.Errorf("GPU index %d out of range (0-%d)", idx, count-1)
	}
	device, err := nvml.NewDeviceByIndex(uint32(idx))
	if err != nil {
		return "", fmt.Errorf("unable to get handle for GPU %d: %w", idx, err)
	}
	v, err := fn(device)
	if err != nil {
		return "", err
	}
	return fmt.Sprint(v), nil
}

func fakeGPURead(args []string, read func(nvml.Device) (any, error)) (string, error) {
	return fakeWithGPU(args, read)
}

func fakeListGPUs() (string, error) {
	if err := fakeEnsureNVML(); err != nil {
		return "", err
	}
	fakeNVMLMu.Lock()
	defer fakeNVMLMu.Unlock()
	count, err := nvml.DeviceGetCount()
	if err != nil {
		return "", fmt.Errorf("unable to get NVIDIA device count: %w", err)
	}
	return strconv.Itoa(int(count)), nil
}

func fakeGPUFanSpeed(args []string) (string, error) {
	if len(args) != 2 {
		return "", errors.New("expected 2 args: <gpu> <fan>")
	}
	idx, ferr := strconv.Atoi(args[1])
	if ferr != nil {
		return "", fmt.Errorf("bad fan index %q", args[1])
	}
	return fakeWithGPU(args[:1], func(d nvml.Device) (any, error) {
		speed, err := d.FanSpeedV2(uint32(idx))
		if err != nil && idx == 0 {
			// Mirror the agent's seeding path: legacy API for fan 0.
			if legacy, legacyErr := d.FanSpeed(); legacyErr == nil {
				return legacy, nil
			}
		}
		if err != nil {
			return nil, fmt.Errorf("unable to read fan %d speed: %w", idx, err)
		}
		return speed, nil
	})
}

// fakeGPUFanRPM mirrors the agent's gpu-fan-rpm op, including its exact
// "not-supported" sentinel when the loaded library lacks the call.
func fakeGPUFanRPM(args []string) (string, error) {
	if len(args) != 2 {
		return "", errors.New("expected 2 args: <gpu> <fan>")
	}
	idx, ferr := strconv.Atoi(args[1])
	if ferr != nil {
		return "", fmt.Errorf("bad fan index %q", args[1])
	}
	if err := fakeEnsureNVML(); err != nil {
		return "", err
	}
	if !nvml.HasDeviceGetFanSpeedRPM() {
		return "", errors.New("not-supported")
	}
	return fakeWithGPU(args[:1], func(d nvml.Device) (any, error) {
		info := nvml.FanSpeedInfo{Version: nvml.FanSpeedInfoV1Version, Fan: uint32(idx)}
		if err := d.FanSpeedRPM(&info); err != nil {
			return nil, fmt.Errorf("unable to read fan %d RPM: %w", idx, err)
		}
		return info.Speed, nil
	})
}

func fakeSetGPUFan(args []string) (string, error) {
	if len(args) != 3 {
		return "", errors.New("expected 3 args: <gpu> <fan> <pct>")
	}
	idx, err := strconv.Atoi(args[0])
	if err != nil {
		return "", fmt.Errorf("bad GPU index %q", args[0])
	}
	fanIdx, err := strconv.Atoi(args[1])
	if err != nil {
		return "", fmt.Errorf("bad fan index %q", args[1])
	}
	pct, err := strconv.Atoi(args[2])
	if err != nil {
		return "", fmt.Errorf("bad speed %q", args[2])
	}
	if pct < 0 || pct > 100 {
		return "", fmt.Errorf("speed %d out of range 0-100", pct)
	}
	_, err = fakeWithGPU(args[:1], func(d nvml.Device) (any, error) {
		if err := d.SetFanControlPolicy(uint32(fanIdx), nvml.FanPolicyManual); err != nil {
			if nvml.IsUnsupported(err) {
				return nil, errors.New("not-supported") // the exact sentinel the daemon matches
			}
			return nil, fmt.Errorf("unable to set manual fan control policy for GPU %d Fan %d: %w", idx, fanIdx, err)
		}
		if err := d.SetFanSpeed(uint32(fanIdx), uint32(pct)); err != nil {
			return nil, fmt.Errorf("unable to set fan speed for GPU %d Fan %d to %d%%: %w", idx, fanIdx, pct, err)
		}
		return "", nil
	})
	return "", err
}

func fakeReleaseGPUFan(args []string) (string, error) {
	if len(args) != 2 {
		return "", errors.New("expected 2 args: <gpu> <fan>")
	}
	fanIdx, err := strconv.Atoi(args[1])
	if err != nil {
		return "", fmt.Errorf("bad fan index %q", args[1])
	}
	_, err = fakeWithGPU(args[:1], func(d nvml.Device) (any, error) {
		if err := d.SetFanControlPolicy(uint32(fanIdx), nvml.FanPolicyTemperatureContinousSw); err != nil && !nvml.IsUnsupported(err) {
			return nil, fmt.Errorf("unable to set auto fan control policy for fan %d: %w", fanIdx, err)
		}
		return "", nil
	})
	return "", err
}

func fakeGPUThresholds(args []string) (string, error) {
	if len(args) != 1 {
		return "", errors.New("expected 1 arg")
	}
	return fakeWithGPU(args, func(d nvml.Device) (any, error) {
		read := func(kind nvml.TemperatureThresholds) int {
			if v, err := d.TemperatureThreshold(kind); err == nil {
				return int(v)
			}
			return 0 // unsupported or unreadable: 0 means unknown
		}
		return fmt.Sprintf("%d %d", read(nvml.TemperatureThresholdSlowdown), read(nvml.TemperatureThresholdShutdown)), nil
	})
}

func fakeSetPowerLimit(args []string) (string, error) {
	if len(args) != 2 {
		return "", errors.New("expected 2 args: <gpu> <watts>")
	}
	watts, err := strconv.Atoi(args[1])
	if err != nil {
		return "", fmt.Errorf("bad watt value %q", args[1])
	}
	return fakeWithGPU(args[:1], func(d nvml.Device) (any, error) {
		var minMW, maxMW uint32
		if err := d.PowerManagementLimitConstraints(&minMW, &maxMW); err != nil {
			return nil, fmt.Errorf("unable to get power limit constraints: %w", err)
		}
		limitMW := int64(watts) * 1000
		limitMW = max(limitMW, int64(minMW))
		limitMW = min(limitMW, int64(maxMW))
		if err := d.SetPowerManagementLimit(uint32(limitMW)); err != nil {
			return nil, fmt.Errorf("unable to set power limit to %d W: %w", limitMW/1000, err)
		}
		return strconv.FormatInt(limitMW/1000, 10), nil
	})
}

func fakeKillGPUProcs(args []string) (string, error) {
	if len(args) != 1 {
		return "", errors.New("expected 1 arg")
	}
	return fakeWithGPU(args, func(d nvml.Device) (any, error) {
		var pids []uint32
		seen := make(map[uint32]bool)
		for _, get := range []func(nvml.Device, []nvml.ProcessInfo) (int, error){
			nvml.Device.ComputeRunningProcessesInto,
			nvml.Device.GraphicsRunningProcessesInto,
		} {
			// Mirror the agent's grow-by-doubling buffer loop.
			buf := make([]nvml.ProcessInfo, 1)
			var n int
			var err error
			for {
				n, err = get(d, buf)
				if err == nil || !errors.Is(err, nvml.ErrInsufficientSize) {
					break
				}
				buf = make([]nvml.ProcessInfo, len(buf)*2)
			}
			if err == nil {
				for _, p := range buf[:n] {
					if !seen[p.Pid] {
						seen[p.Pid] = true
						pids = append(pids, p.Pid)
					}
				}
			} else if !nvml.IsUnsupported(err) {
				return nil, fmt.Errorf("unable to list GPU processes: %w", err)
			}
		}
		texts := make([]string, len(pids))
		for i, pid := range pids {
			texts[i] = strconv.FormatUint(uint64(pid), 10)
		}
		return strings.Join(texts, " "), nil
	})
}

// fakeValidName mirrors the agent's validSysfsName: a single safe path
// element, joined onto the fake agent's class root.
func fakeValidName(name string) bool {
	return name != "" && name != "." && name != ".." &&
		!strings.Contains(name, "/") && filepath.Clean(name) == name
}

// fakeHwmonFile mirrors the agent's hwmonFileOp against the overridable
// fakeHwmonClass root: two args read, three write.
func fakeHwmonFile(args []string, fileFmt string) (string, error) {
	if len(args) < 2 || len(args) > 3 {
		return "", errors.New("expected <dir> <n> [<value>]")
	}
	if !fakeValidName(args[0]) {
		return "", fmt.Errorf("invalid hwmon directory name %q", args[0])
	}
	n, err := strconv.Atoi(args[1])
	if err != nil || n < 1 {
		return "", fmt.Errorf("invalid channel number %q", args[1])
	}
	path := filepath.Join(fakeHwmonClass, args[0], fmt.Sprintf(fileFmt, n))
	if len(args) == 2 {
		data, err := os.ReadFile(path)
		if err != nil {
			return "", err
		}
		return strings.TrimSpace(string(data)), nil
	}
	if _, err := strconv.Atoi(args[2]); err != nil {
		return "", fmt.Errorf("invalid value %q", args[2])
	}
	if err := os.WriteFile(path, []byte(args[2]+"\n"), 0o644); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", errors.New("ENOENT") // the sentinel the daemon matches exactly
		}
		return "", err
	}
	return "", nil
}

// fakePowercapList mirrors the agent's powercapListOp against the
// overridable fakePowercapClass root.
func fakePowercapList(args []string) (string, error) {
	if len(args) != 0 {
		return "", fmt.Errorf("expected no args, got %d", len(args))
	}
	entries, err := os.ReadDir(fakePowercapClass)
	if err != nil {
		return "", err
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return strings.Join(names, ";"), nil
}

// fakePowercapRead mirrors the agent's powercapReadOp against the
// overridable fakePowercapClass root.
func fakePowercapRead(args []string) (string, error) {
	if len(args) != 2 {
		return "", errors.New("expected <domain> <counter>")
	}
	if !fakeValidName(args[0]) || !fakeValidName(args[1]) {
		return "", fmt.Errorf("invalid powercap domain %q or counter %q", args[0], args[1])
	}
	data, err := os.ReadFile(filepath.Join(fakePowercapClass, args[0], args[1]))
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(data)), nil
}

// fakeScanHwmon mirrors the agent's opScanHwmon: one "dir\tname\tdevice\tchans,temps:fans\ntempLabels"
// tuple per device, devices joined by ";", in directory order, tab-separated.
// Like the agent it ignores any argument and resolves against the fakeHwmonClass
// root var, so tests redirect it with useFakeHwmonRoot like every other op.
func fakeScanHwmon(_ []string) (string, error) {
	entries, err := os.ReadDir(fakeHwmonClass)
	if err != nil {
		return "", err
	}
	var parts []string
	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name(), "hwmon") {
			continue
		}
		dir := filepath.Join(fakeHwmonClass, entry.Name())
		name := ""
		if data, err := os.ReadFile(filepath.Join(dir, "name")); err == nil {
			name = strings.TrimSpace(string(data))
		}
		device := ""
		if target, err := os.Readlink(filepath.Join(dir, "device")); err == nil {
			device = filepath.Base(target)
		}
		chans, temps, fans, tempLabels := fakeScanHWMonFiles(dir)
		if name == "" && len(chans) == 0 && len(temps) == 0 && len(fans) == 0 {
			continue
		}
		parts = append(parts, strings.Join([]string{
			entry.Name(), name, device,
			fakeJoinInts(chans), fakeJoinInts(temps), fakeJoinInts(fans),
			fakeJoinTempLabels(temps, tempLabels),
		}, "\t"))
	}
	return strings.Join(parts, ";"), nil
}

// fakeScanHWMonFiles mirrors the agent's scanHWMonFiles: pwmN, tempN_input
// and fanN_input numbers of one hwmon directory, sorted, plus the contents of
// each tempN_label file it has (keyed by temp input number).
func fakeScanHWMonFiles(dir string) (chans, temps, fans []int, tempLabels map[int]string) {
	files, err := os.ReadDir(dir)
	if err != nil {
		return nil, nil, nil, nil
	}
	for _, f := range files {
		fname := f.Name()
		if rest, ok := strings.CutPrefix(fname, "pwm"); ok {
			if n, err := strconv.Atoi(rest); err == nil {
				chans = append(chans, n)
				continue
			}
		}
		if rest, ok := strings.CutPrefix(fname, "temp"); ok {
			if base, suffix, ok := strings.Cut(rest, "_"); ok {
				if n, err := strconv.Atoi(base); err == nil {
					switch suffix {
					case "input":
						temps = append(temps, n)
					case "label":
						if data, err := os.ReadFile(filepath.Join(dir, fname)); err == nil {
							if tempLabels == nil {
								tempLabels = make(map[int]string)
							}
							tempLabels[n] = fakeSanitizeLabel(strings.TrimSpace(string(data)))
						}
					}
				}
			}
		}
		if rest, ok := strings.CutPrefix(fname, "fan"); ok {
			if base, suffix, ok := strings.Cut(rest, "_"); ok && suffix == "input" {
				if n, err := strconv.Atoi(base); err == nil {
					fans = append(fans, n)
				}
			}
		}
	}
	slices.Sort(chans)
	slices.Sort(temps)
	slices.Sort(fans)
	return chans, temps, fans, tempLabels
}

func fakeJoinInts(values []int) string {
	texts := make([]string, len(values))
	for i, v := range values {
		texts[i] = strconv.Itoa(v)
	}
	return strings.Join(texts, ",")
}

// fakeSanitizeLabel and fakeJoinTempLabels mirror the agent's same-named
// helpers so the fake scan payload is byte-identical to the real one.
func fakeSanitizeLabel(label string) string {
	return strings.NewReplacer("\t", " ", "\n", " ", "\r", " ").Replace(label)
}

func fakeJoinTempLabels(temps []int, labels map[int]string) string {
	pairs := make([]string, 0, len(labels))
	for _, n := range temps {
		if label, ok := labels[n]; ok {
			pairs = append(pairs, strconv.Itoa(n)+"="+label)
		}
	}
	return strings.Join(pairs, ",")
}
