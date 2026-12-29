// curve-commander-agent is the hardware proxy for curve-commander.
//
// It must run as root for write access to hwmon and NVML, it listens
// on a Unix socket.
//
// Protocol (one line per request, one line per response):
//
//   request:  <op> <arg>...       space-separated; args must not contain spaces or newlines
//   response: OK <payload>        payload is op-specific, may be empty
//             or ERR <message>    single-line error the daemon can act on

package main

import (
	"bufio"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"os"
	"os/signal"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/tmc/lib/nvidia/nvml"
)

const (
	// nvmlInitRetryInterval is how long to wait between attempts to initialize
	// NVML while the driver is still coming up (early boot, module loading).
	nvmlInitRetryInterval = 2 * time.Second
	// nvmlInitTimeout is how long a GPU op keeps retrying nvml.Init before
	// answering ERR; the next GPU op starts a fresh window.
	nvmlInitTimeout = 60 * time.Second

	defaultSocket = "/run/curve-commander-agent.sock"

	// The two sysfs class roots the file ops are confined to. The daemon
	// never names a path: it names a device directory base name and a
	// channel number, and the agent builds every path from those.
	hwmonClassPath    = "/sys/class/hwmon"
	powercapClassPath = "/sys/class/powercap"
)

var (
	nvmlReady  atomic.Bool // NVML init succeeded; false until the first GPU op loads it
	nvmlMu     sync.Mutex  // serialize NVML calls across connections
	nvmlInitMu sync.Mutex  // serializes the lazy init retry window across connections
)

func main() {
	socketPath := flag.String("socket", defaultSocket, "Unix socket to listen on")
	socketUser := flag.String("socket-user", "curve-commander", "user allowed to connect to the socket (via group ownership)")
	flag.Parse()
	log.SetPrefix("agent: ")

	os.Remove(*socketPath)
	ln, err := net.Listen("unix", *socketPath)
	if err != nil {
		log.Fatalf("FATAL: listening on %s: %v", *socketPath, err)
	}
	// Only the daemon's user may connect
	if err := restrictSocket(*socketPath, *socketUser); err != nil {
		log.Fatalf("FATAL: unable to restrict socket permissions: %v", err)
	}
	// Peer authentication: SO_PEERCRED is the second gate behind the socket
	// file permissions. -1 when -socket-user doesn't exist (dev mode), where
	// the 0600 file mode is the only gate.
	expectedUID := -1
	if u, err := user.Lookup(*socketUser); err == nil {
		if uid, uerr := strconv.Atoi(u.Uid); uerr == nil {
			expectedUID = uid
		}
	}
	log.Printf("INFO: listening on %s", *socketPath)

	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		sig := <-sigChan
		log.Printf("INFO: received %v, shutting down...", sig)
		if nvmlReady.Swap(false) {
			if err := nvml.Shutdown(); err != nil {
				log.Printf("ERROR: unable to shutdown NVML cleanly: %v", err)
			}
		}
		os.Remove(*socketPath)
		os.Exit(0)
	}()

	for {
		conn, err := ln.Accept()
		if err != nil {
			log.Printf("ERROR: accept: %v", err)
			continue
		}
		go handleConn(conn, expectedUID)
	}
}

// peerAllowed is the agent's second access gate: even when the socket file
// permissions admit a connection, only the expected user (or root) may issue
// ops. expectedUID < 0 disables the check (dev mode: -socket-user does not
// exist and the 0600 file mode is the gate).
func peerAllowed(conn net.Conn, expectedUID int) bool {
	if expectedUID < 0 {
		return true
	}
	uc, ok := conn.(*net.UnixConn)
	if !ok {
		return false
	}
	raw, err := uc.SyscallConn()
	if err != nil {
		return false
	}
	var ucred *syscall.Ucred
	var cerr error
	raw.Control(func(fd uintptr) {
		ucred, cerr = syscall.GetsockoptUcred(int(fd), syscall.SOL_SOCKET, syscall.SO_PEERCRED)
	})
	if cerr != nil || ucred == nil {
		return false
	}
	return int(ucred.Uid) == expectedUID || int(ucred.Uid) == 0
}

// ensureNVML initializes NVML on first use: an hwmon-only machine never gets
// a GPU op, so libnvidia-ml is never loaded. The first GPU op absorbs an
// early-boot driver load by retrying nvml.Init until nvmlInitTimeout elapses,
// waiting nvmlInitRetryInterval between attempts.
func ensureNVML() error {
	if nvmlReady.Load() {
		return nil
	}
	nvmlInitMu.Lock()
	defer nvmlInitMu.Unlock()
	if nvmlReady.Load() {
		return nil
	}
	deadline := time.Now().Add(nvmlInitTimeout)
	for {
		err := nvml.Init()
		if err == nil {
			nvmlReady.Store(true)
			log.Println("INFO: NVML initialized successfully (on first GPU op).")
			return nil
		}
		if !time.Now().Before(deadline) {
			return fmt.Errorf("unable to initialize NVML after %v of retries: %w", nvmlInitTimeout, err)
		}
		log.Printf("WARN: NVML not ready yet (%s); retrying in %v...", err, nvmlInitRetryInterval)
		time.Sleep(nvmlInitRetryInterval)
	}
}

func handleConn(conn net.Conn, expectedUID int) {
	defer conn.Close()
	if !peerAllowed(conn, expectedUID) {
		log.Printf("WARN: rejected connection: peer uid is not the expected user (uid %d) or root", expectedUID)
		return
	}
	scanner := bufio.NewScanner(conn)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		line := scanner.Text()
		payload, err := dispatch(line)
		resp := "ERR " + errText(err)
		if err == nil {
			resp = "OK"
			if payload != "" {
				resp += " " + payload
			}
		}
		if _, werr := fmt.Fprintf(conn, "%s\n", resp); werr != nil {
			return // client hung up
		}
	}
}

// errText flattens an error to one line for the protocol.
func errText(err error) string {
	if err == nil {
		return ""
	}
	return strings.TrimSpace(strings.ReplaceAll(err.Error(), "\n", " "))
}

// dispatch routes one request line to its op.
func dispatch(line string) (string, error) {
	fields := strings.Fields(line)
	if len(fields) == 0 {
		return "", errors.New("empty request")
	}
	op, args := fields[0], fields[1:]
	switch op {
	case "ping":
		return "", nil
	case "list-gpus":
		return opListGPUs()
	case "gpu-info":
		return opGPUInfo(args)
	case "gpu-temp":
		return opGPURead(args, func(d nvml.Device) (any, error) {
			// Deprecated-in-header v1 read on purpose: the replacement
			// (TemperatureV) needs a newer driver
			temp, err := d.Temperature(nvml.TemperatureGpu)
			if err != nil {
				return nil, nvmlError("GPU temperature unavailable", err)
			}
			return temp, nil
		})
	case "gpu-energy":
		return opGPURead(args, func(d nvml.Device) (any, error) {
			e, err := d.TotalEnergyConsumption()
			if err != nil {
				return nil, nvmlError("board energy counter unavailable", err)
			}
			return e, nil
		})
	case "gpu-fan-speed":
		return opGPUFanSpeed(args)
	case "gpu-fan-rpm":
		return opGPUFanRPM(args)
	case "set-gpu-fan":
		return opSetGPUFan(args)
	case "release-gpu-fan":
		return opReleaseGPUFan(args)
	case "gpu-thresholds":
		return opGPUThresholds(args)
	case "set-power-limit":
		return opSetPowerLimit(args)
	case "kill-gpu-procs":
		return opKillGPUProcs(args)
	case "hwmon-temp":
		return hwmonFileOp(args, "temp%d_input")
	case "hwmon-fan":
		return hwmonFileOp(args, "fan%d_input")
	case "hwmon-pwm":
		return hwmonFileOp(args, "pwm%d")
	case "hwmon-pwm-enable":
		return hwmonFileOp(args, "pwm%d_enable")
	case "powercap-list":
		return powercapListOp(args)
	case "powercap-read":
		return powercapReadOp(args)
	case "scan-hwmon":
		return opScanHwmon(args)
	default:
		return "", fmt.Errorf("unknown op %q", op)
	}
}

// nvmlError decorates an NVML error with the operation that hit it
func nvmlError(what string, err error) error {
	return fmt.Errorf("%s: %w", what, err)
}

// withGPU locks NVML, checks readiness and bounds, and hands fn the device.
func withGPU(idxArg string, fn func(nvml.Device) (any, error)) (string, error) {
	idx, err := strconv.Atoi(idxArg)
	if err != nil {
		return "", fmt.Errorf("bad GPU index %q", idxArg)
	}
	if err := ensureNVML(); err != nil {
		return "", err
	}
	nvmlMu.Lock()
	defer nvmlMu.Unlock()
	count, err := nvml.DeviceGetCount()
	if err != nil {
		return "", nvmlError("unable to get NVIDIA device count", err)
	}
	if idx < 0 || idx >= int(count) {
		return "", fmt.Errorf("GPU index %d out of range (0-%d)", idx, count-1)
	}
	device, err := nvml.NewDeviceByIndex(uint32(idx))
	if err != nil {
		return "", nvmlError(fmt.Sprintf("unable to get handle for GPU %d", idx), err)
	}
	v, err := fn(device)
	if err != nil {
		return "", err
	}
	return fmt.Sprint(v), nil
}

func opGPURead(args []string, read func(nvml.Device) (any, error)) (string, error) {
	if len(args) != 1 {
		return "", fmt.Errorf("expected 1 arg, got %d", len(args))
	}
	return withGPU(args[0], read)
}

func opListGPUs() (string, error) {
	if err := ensureNVML(); err != nil {
		return "", err
	}
	nvmlMu.Lock()
	defer nvmlMu.Unlock()
	count, err := nvml.DeviceGetCount()
	if err != nil {
		return "", nvmlError("unable to get NVIDIA device count", err)
	}
	return strconv.Itoa(int(count)), nil
}

// opGPUInfo returns one tab-separated line: uuid, name, fanCount, minMW,
// maxMW, curMW. fanCount and the power-limit values are -1 when unavailable.
func opGPUInfo(args []string) (string, error) {
	if len(args) != 1 {
		return "", errors.New("expected 1 arg")
	}
	return withGPU(args[0], func(d nvml.Device) (any, error) {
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
}

func opGPUFanSpeed(args []string) (string, error) {
	if len(args) != 2 {
		return "", errors.New("expected 2 args: <gpu> <fan>")
	}
	idx, ferr := strconv.Atoi(args[1])
	if ferr != nil {
		return "", fmt.Errorf("bad fan index %q", args[1])
	}
	return withGPU(args[0], func(d nvml.Device) (any, error) {
		speed, err := d.FanSpeedV2(uint32(idx))
		if err != nil && idx == 0 {
			// legacy API for fan 0
			if legacy, legacyErr := d.FanSpeed(); legacyErr == nil {
				return legacy, nil
			}
		}
		if err != nil {
			return nil, nvmlError(fmt.Sprintf("unable to read fan %d speed", idx), err)
		}
		return speed, nil
	})
}

// opGPUFanRPM reads one fan's actual tachometer speed in RPM through NVML's
// nvmlDeviceGetFanSpeedRPM (driver r570+/CUDA 12.8+). A driver without the
// call answers exactly "not-supported" so the daemon can treat it as unknown
// without log spam, the same sentinel opSetGPUFan uses.
func opGPUFanRPM(args []string) (string, error) {
	if len(args) != 2 {
		return "", errors.New("expected 2 args: <gpu> <fan>")
	}
	fanIdx, ferr := strconv.Atoi(args[1])
	if ferr != nil {
		return "", fmt.Errorf("bad fan index %q", args[1])
	}
	if err := ensureNVML(); err != nil {
		return "", err
	}
	if !nvml.HasDeviceGetFanSpeedRPM() {
		return "", errors.New("not-supported")
	}
	return withGPU(args[0], func(d nvml.Device) (any, error) {
		info := nvml.FanSpeedInfo{Version: nvml.FanSpeedInfoV1Version, Fan: uint32(fanIdx)}
		if err := d.FanSpeedRPM(&info); err != nil {
			return nil, nvmlError(fmt.Sprintf("unable to read fan %d RPM", fanIdx), err)
		}
		return info.Speed, nil
	})
}

// opSetGPUFan puts one fan under manual control and commands a speed. A
// driver that rejects the MANUAL policy answers exactly "not-supported" so
// the daemon can log it as a WARN instead of an ERROR.
func opSetGPUFan(args []string) (string, error) {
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
	_, err = withGPU(args[0], func(d nvml.Device) (any, error) {
		if err := d.SetFanControlPolicy(uint32(fanIdx), nvml.FanPolicyManual); err != nil {
			if nvml.IsUnsupported(err) {
				return nil, errors.New("not-supported")
			}
			return nil, nvmlError(fmt.Sprintf("unable to set manual fan control policy for GPU %d Fan %d", idx, fanIdx), err)
		}
		if err := d.SetFanSpeed(uint32(fanIdx), uint32(pct)); err != nil {
			return nil, nvmlError(fmt.Sprintf("unable to set fan speed for GPU %d Fan %d to %d%%", idx, fanIdx, pct), err)
		}
		return "", nil
	})
	return "", err
}

// opReleaseGPUFan returns one fan to driver/firmware control. A driver that
// does not support the policy is not an error
func opReleaseGPUFan(args []string) (string, error) {
	if len(args) != 2 {
		return "", errors.New("expected 2 args: <gpu> <fan>")
	}
	fanIdx, err := strconv.Atoi(args[1])
	if err != nil {
		return "", fmt.Errorf("bad fan index %q", args[1])
	}
	_, err = withGPU(args[0], func(d nvml.Device) (any, error) {
		if err := d.SetFanControlPolicy(uint32(fanIdx), nvml.FanPolicyTemperatureContinousSw); err != nil && !nvml.IsUnsupported(err) {
			return nil, nvmlError(fmt.Sprintf("unable to set auto fan control policy for fan %d", fanIdx), err)
		}
		return "", nil
	})
	return "", err
}

// opGPUThresholds returns "slowdown shutdown" in °C; 0 means unsupported.
func opGPUThresholds(args []string) (string, error) {
	if len(args) != 1 {
		return "", errors.New("expected 1 arg")
	}
	return withGPU(args[0], func(d nvml.Device) (any, error) {
		read := func(kind nvml.TemperatureThresholds) int {
			if v, err := d.TemperatureThreshold(kind); err == nil {
				return int(v)
			}
			return 0 // unsupported or unreadable: 0 means unknown
		}
		return fmt.Sprintf("%d %d", read(nvml.TemperatureThresholdSlowdown), read(nvml.TemperatureThresholdShutdown)), nil
	})
}

// opSetPowerLimit clamps the requested watts to the card's constraints and
// sets the limit; the payload is the applied value in watts.
func opSetPowerLimit(args []string) (string, error) {
	if len(args) != 2 {
		return "", errors.New("expected 2 args: <gpu> <watts>")
	}
	watts, err := strconv.Atoi(args[1])
	if err != nil {
		return "", fmt.Errorf("bad watt value %q", args[1])
	}
	return withGPU(args[0], func(d nvml.Device) (any, error) {
		var minMW, maxMW uint32
		if err := d.PowerManagementLimitConstraints(&minMW, &maxMW); err != nil {
			return nil, nvmlError("unable to get power limit constraints", err)
		}
		limitMW := max(int64(watts)*1000, int64(minMW))
		limitMW = min(limitMW, int64(maxMW))
		if err := d.SetPowerManagementLimit(uint32(limitMW)); err != nil {
			return nil, nvmlError(fmt.Sprintf("unable to set power limit to %d W", limitMW/1000), err)
		}
		return strconv.FormatInt(limitMW/1000, 10), nil
	})
}

// opKillGPUProcs lists the PIDs NVML reports on the device
func opKillGPUProcs(args []string) (string, error) {
	if len(args) != 1 {
		return "", errors.New("expected 1 arg")
	}
	return withGPU(args[0], func(d nvml.Device) (any, error) {
		var pids []uint32
		seen := make(map[uint32]bool)
		for _, get := range []func(nvml.Device, []nvml.ProcessInfo) (int, error){
			nvml.Device.ComputeRunningProcessesInto,
			nvml.Device.GraphicsRunningProcessesInto,
		} {
			// The Into-style APIs need a caller-owned buffer; grow it by
			// doubling until the driver accepts it, as go-nvml's slice
			// getters did internally.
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
				return nil, nvmlError("unable to list GPU processes", err)
			}
		}
		texts := make([]string, len(pids))
		for i, pid := range pids {
			texts[i] = strconv.FormatUint(uint64(pid), 10)
		}
		return strings.Join(texts, " "), nil
	})
}

// restrictSocket makes the socket connectable only by the daemon's user:
// group-owned by that user with mode 0660. When the user does not exist
// (dev mode, agent and daemon run as the same user), fall back to 0600 so
// only the owner can connect.
func restrictSocket(path, userName string) error {
	mode := os.FileMode(0o600)
	if u, err := user.Lookup(userName); err == nil {
		gid, err := strconv.Atoi(u.Gid)
		if err != nil {
			return fmt.Errorf("group id for user %q: %w", userName, err)
		}
		if err := os.Chown(path, -1, gid); err != nil {
			return fmt.Errorf("chgrp socket to %q: %w", userName, err)
		}
		mode = 0o660
	} else {
		log.Printf("WARN: user %q not found; socket is owner-only (0600)", userName)
	}
	return os.Chmod(path, mode)
}

// validSysfsName reports whether name is a single safe path element: the
// agent joins names onto its own class roots, so a name must not contain a
// separator or climb out with "..". The kernel resolves sysfs symlinks
// during the syscall itself, so this string check is the whole boundary.
func validSysfsName(name string) bool {
	return name != "" && name != "." && name != ".." &&
		!strings.Contains(name, "/") && filepath.Clean(name) == name
}

// hwmonFileOp serves the four hwmon ops (hwmon-temp, hwmon-fan, hwmon-pwm,
// hwmon-pwm-enable): the daemon names a device directory base name and a
// 1-based channel number, the agent builds the sysfs file path and reads or
// writes it. Two args read, three write (the third is the value).
func hwmonFileOp(args []string, fileFmt string) (string, error) {
	if len(args) < 2 || len(args) > 3 {
		return "", fmt.Errorf("expected <dir> <n> [<value>]")
	}
	if !validSysfsName(args[0]) {
		return "", fmt.Errorf("invalid hwmon directory name %q", args[0])
	}
	n, err := strconv.Atoi(args[1])
	if err != nil || n < 1 {
		return "", fmt.Errorf("invalid channel number %q", args[1])
	}
	path := filepath.Join(hwmonClassPath, args[0], fmt.Sprintf(fileFmt, n))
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
			// Sentinel the daemon matches exactly: some hwmon chips expose a
			// writable pwm%d but no pwm%d_enable, and that ENOENT is expected.
			return "", errors.New("ENOENT")
		}
		return "", err
	}
	return "", nil
}

// powercapListOp lists the RAPL/powercap domain directories under the class
// root, joined by ";" as the scan-hwmon payload is.
func powercapListOp(args []string) (string, error) {
	if len(args) != 0 {
		return "", fmt.Errorf("expected no args, got %d", len(args))
	}
	entries, err := os.ReadDir(powercapClassPath)
	if err != nil {
		return "", err
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return strings.Join(names, ";"), nil
}

// powercapReadOp reads one counter file (energy_uj, max_energy_range_uj,
// ...) of one powercap domain.
func powercapReadOp(args []string) (string, error) {
	if len(args) != 2 {
		return "", fmt.Errorf("expected <domain> <counter>")
	}
	if !validSysfsName(args[0]) || !validSysfsName(args[1]) {
		return "", fmt.Errorf("invalid powercap domain %q or counter %q", args[0], args[1])
	}
	data, err := os.ReadFile(filepath.Join(powercapClassPath, args[0], args[1]))
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(data)), nil
}

// opScanHwmon lists every hwmonN directory under /sys/class/hwmon that
// exposes a name, pwm channels, temperature inputs or tachometer inputs.
// Payload: one "dir\tname\tdevice\tchans,temps:fans\ttempLabels" tuple per
// device, devices joined by ";", in directory order. Fields are tab-separated
// because the device field is a PCI ID (0000:00:18.3) or name that can
// contain colons. The tempLabels field is "N=label,N=label" pairs (the driver's
// tempN_label contents, in temps order) and may be empty.
func opScanHwmon(_ []string) (string, error) {
	// The class root is the agent's to choose: any argument is ignored.
	entries, err := os.ReadDir(hwmonClassPath)
	if err != nil {
		return "", err
	}
	var parts []string
	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name(), "hwmon") {
			continue
		}
		dir := filepath.Join(hwmonClassPath, entry.Name())
		name := ""
		if data, err := os.ReadFile(filepath.Join(dir, "name")); err == nil {
			name = strings.TrimSpace(string(data))
		}
		device := ""
		if target, err := os.Readlink(filepath.Join(dir, "device")); err == nil {
			device = filepath.Base(target)
		}
		chans, temps, fans, tempLabels := scanHWMonFiles(dir)
		if name == "" && len(chans) == 0 && len(temps) == 0 && len(fans) == 0 {
			continue
		}
		parts = append(parts, strings.Join([]string{
			entry.Name(), name, device,
			joinInts(chans), joinInts(temps), joinInts(fans),
			joinTempLabels(temps, tempLabels),
		}, "\t"))
	}
	return strings.Join(parts, ";"), nil
}

// scanHWMonFiles collects the pwmN, tempN_input and fanN_input numbers of one
// hwmon directory, sorted, plus the contents of each tempN_label file it has
// (keyed by temp input number; absent when the driver publishes no label).
func scanHWMonFiles(dir string) (chans, temps, fans []int, tempLabels map[int]string) {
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
							tempLabels[n] = sanitizeLabel(strings.TrimSpace(string(data)))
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

// sanitizeLabel replaces the payload's separators with spaces so a driver-
// published label cannot corrupt the tab/comma-joined scan payload.
func sanitizeLabel(label string) string {
	return strings.NewReplacer("\t", " ", "\n", " ", "\r", " ").Replace(label)
}

// joinTempLabels encodes the tempN_label contents as "N=label" pairs in temps
// order, comma-joined; temps the driver labels with nothing contribute nothing.
func joinTempLabels(temps []int, labels map[int]string) string {
	pairs := make([]string, 0, len(labels))
	for _, n := range temps {
		if label, ok := labels[n]; ok {
			pairs = append(pairs, strconv.Itoa(n)+"="+label)
		}
	}
	return strings.Join(pairs, ",")
}

func joinInts(values []int) string {
	texts := make([]string, len(values))
	for i, v := range values {
		texts[i] = strconv.Itoa(v)
	}
	return strings.Join(texts, ",")
}
