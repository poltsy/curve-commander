package main

import (
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"os"
	"os/signal"
	"slices"
	"strings"
	"sync"
	"syscall"
	"text/template"
	"time"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
	"gopkg.in/yaml.v3"
)

const (
	CriticalFanSpeed = 100
	// firstRangeFloorC is the default floor-temperature: the implicit lower
	// bound of the first temperature range.
	firstRangeFloorC = 0
	// defaultCriticalTemp is used when critical-temp is unset. reconcileCriticalTemp
	// adjusts this value at startup when the hardware reports thresholds.
	defaultCriticalTemp = 88
)

type Config struct {
	TimeToUpdate int `yaml:"update-ms"`
	// SensorSamples is how many temperature readings are averaged within one
	// update-ms window. 0/unset means 1, no smoothing.
	SensorSamples int         `yaml:"sensor-samples"`
	GPUs          []GPUConfig `yaml:"gpus"`
}

// GPUConfig holds every setting for one managed GPU, identified by its NVML
// UUID (stable across reboots and driver reloads, unlike the device index).
// Only GPUs listed here by UUID are ever managed; every other card is left
// entirely to the driver.
type GPUConfig struct {
	UUID        string `yaml:"uuid"`
	MinHoldTime int    `yaml:"min-hold-s"`
	// MinHoldW is the minimum board-power drop, in watts, from the level at
	// the last fan-speed raise that must be observed before a decrease is
	// allowed.
	MinHoldW          int                `yaml:"min-hold-w"`
	TemperatureRanges []TemperatureRange `yaml:"temperature-ranges"`
	CriticalTemp      int                `yaml:"critical-temp"`
	// ShutdownTemp is the lowest hardware shutdown threshold NVML reported for
	// this GPU (0 = unsupported), a temperature reading above it is rejected
	// as a glitch. Set by reconcileCriticalTemp at startup.
	ShutdownTemp int `yaml:"-"`
	// KillProcesses opts into terminating GPU processes during emergency
	// cooling. Off by default: killing processes can take down a desktop
	// session, so it must be asked for explicitly.
	KillProcesses bool `yaml:"kill-processes"`
	// PowerLimitW is the power limit in watts (NVML APIs take milliwatts);
	// 0 (default) leaves the card's power limit untouched.
	PowerLimitW int `yaml:"limit-power"`
	// Curve selects how fan speed maps across the ranges:
	// step (default: constant per range, hysteresis applies)
	// ramp (straight lines between anchors)
	// scurve (smoothstep S-curve per segment)
	// gcurve (power curve frac^gamma per segment)
	// Only 'step' uses hysteresis; for all other modes speed is a function
	// of temperature, with MinHoldTime still applying.
	Curve string `yaml:"curve"`
	// Gamma is the exponent for "gcurve" only: < 1 front-loads speed (fans
	// respond early), > 1 back-loads it (quiet until near the top). <= 0 means
	// the default of 2. Ignored unless curve is "gcurve".
	Gamma float64 `yaml:"gamma"`
	// MinFanSpeed is the lowest fan speed percentage the daemon commands
	// (applies to step, ramp and curve modes alike). Many GPUs have a stall
	// point below which the fans do not spin at all; commanding anything under
	// it lets the GPU heat until it is exceeded and the fans kick back in,
	// cycling forever. Set this to the stall point to keep fans spinning.
	// 0 disables the floor (default).
	MinFanSpeed int `yaml:"min-fan-speed"`
	// FanOffset optionally shifts the commanded speed of each fan control by
	// a fixed percentage. Applied after curve evaluation, the min-fan-speed
	// floor is re-imposed. Entries beyond the controllable fan count are
	// ignored; missing entries default to 0.
	FanOffset []int `yaml:"fan-offset"`
	// FloorTemperature is the lowest temperature the daemon manages. Below
	// it, fan policy is left at driver/firmware control (AUTO).
	// Default 0
	FloorTemperature int `yaml:"floor-temperature"`
}

type TemperatureRange struct {
	// MinTemperature is derived during validation, never read from YAML:
	// ranges are contiguous by construction (the first starts at
	// floor-temperature, each later one where the previous ends), so configs
	// only need max.
	MinTemperature int `yaml:"-"`
	MaxTemperature int `yaml:"max"`
	FanSpeed       int `yaml:"fan"`
	Hysteresis     int `yaml:"hysteresis"`
	// HysteresisUp/HysteresisDown optionally override Hysteresis per
	// direction. A nil pointer means "unset" and falls back to Hysteresis;
	// an explicit value (including 0) is honored, so one direction can switch
	// immediately even while the other keeps a deadband.
	HysteresisUp   *int `yaml:"hysteresis-up"`
	HysteresisDown *int `yaml:"hysteresis-down"`
}

func (r TemperatureRange) hysteresisUp() int {
	if r.HysteresisUp != nil {
		return *r.HysteresisUp
	}
	return r.Hysteresis
}

func (r TemperatureRange) hysteresisDown() int {
	if r.HysteresisDown != nil {
		return *r.HysteresisDown
	}
	return r.Hysteresis
}

// parseConfig validates raw config bytes: YAML decode plus every default,
// clamp and cross-field check. Both loadConfiguration (daemon path) and
// --read-config (stdin path) go through it, so there is one validation
// implementation.
func parseConfig(data []byte) (Config, error) {
	var config Config
	if err := yaml.Unmarshal(data, &config); err != nil {
		return config, err
	}
	return validateConfig(config)
}

// rampSpeedForTemperature maps temperature to a fan speed by linearly
// interpolating between the ranges' control points (max ->
// fan).
func rampSpeedForTemperature(temp int, ranges []TemperatureRange) int {
	return easedSpeedForTemperature(temp, ranges, func(frac float64) float64 { return frac })
}

// curveSpeedForTemperature maps temperature to a fan speed along a true
// S-curve: each segment's fraction is eased with a smoothstep (3f^2-2f^3),
// so speed eases in and out at every control point. Bounded and monotonic
// like the ramp, just not at a constant rate.
func curveSpeedForTemperature(temp int, ranges []TemperatureRange) int {
	return easedSpeedForTemperature(temp, ranges, func(frac float64) float64 {
		return frac * frac * (3 - 2*frac)
	})
}

// gcurveSpeedForTemperature applies a one-sided power curve per segment:
// speed eases as lo + (hi-lo) * frac^gamma. gamma < 1 front-loads speed
// (fans respond early), gamma > 1 back-loads it (quiet until near the top).
// gamma > 0 is guaranteed by config validation.
func gcurveSpeedForTemperature(temp int, ranges []TemperatureRange, gamma float64) int {
	return easedSpeedForTemperature(temp, ranges, func(frac float64) float64 {
		return math.Pow(frac, gamma)
	})
}

// easedSpeedForTemperature is the shared skeleton for the eased modes: each
// range's fan is a control point placed at its max, and the curve passes
// exactly through those points statelessly: the speed is a pure function of
// temperature, so no hysteresis or previous speed is needed.
func easedSpeedForTemperature(temp int, ranges []TemperatureRange, ease func(float64) float64) int {
	if len(ranges) == 0 {
		return 0
	}
	if temp <= ranges[0].MaxTemperature {
		return ranges[0].FanSpeed
	}
	if temp >= ranges[len(ranges)-1].MaxTemperature {
		return ranges[len(ranges)-1].FanSpeed
	}
	for i := 0; i < len(ranges)-1; i++ {
		lo, hi := ranges[i].MaxTemperature, ranges[i+1].MaxTemperature
		if temp < hi {
			frac := ease(float64(temp-lo) / float64(hi-lo))
			return int(math.Round(float64(ranges[i].FanSpeed) + frac*float64(ranges[i+1].FanSpeed-ranges[i].FanSpeed)))
		}
	}
	return ranges[len(ranges)-1].FanSpeed
}

// applyFanOffset shifts a speed by a per-controllable-fan percentage offset,
// clamps the result to 0-100 and re-imposes the min-fan-speed floor, so
// negative offsets can never command a fan below its floor.
func applyFanOffset(speed, offset, minFanSpeed int) int {
	speed += offset
	if speed < 0 {
		speed = 0
	}
	if speed > 100 {
		speed = 100
	}
	if speed < minFanSpeed {
		speed = minFanSpeed
	}
	return speed
}

func getFanSpeedForTemperature(temp, prevSpeed int, ranges []TemperatureRange) int {
	if len(ranges) == 0 {
		return prevSpeed
	}

	// Infer the currently active range from the previously applied fan speed.
	// If several ranges share that speed, prefer the hottest one whose min is
	// below temp (last match wins); otherwise fall back to the first match.
	currentRangeIdx := -1
	for i, r := range ranges {
		if prevSpeed == r.FanSpeed {
			if temp > r.MinTemperature {
				currentRangeIdx = i
			} else if currentRangeIdx == -1 {
				currentRangeIdx = i
			}
		}
	}

	// Ranges are treated as half-open intervals [min, max): a temperature
	// belongs to the range whose [MinTemperature, MaxTemperature) interval
	// contains it. The last range is [MinTemperature, +inf) so temperatures
	// above its max still map to it.
	targetRangeIdx := -1
	for i, r := range ranges {
		isLast := i == len(ranges)-1
		if temp >= r.MinTemperature && (isLast || temp < r.MaxTemperature) {
			targetRangeIdx = i
			break
		}
	}

	if targetRangeIdx == -1 {
		return prevSpeed
	}

	if currentRangeIdx == -1 {
		return ranges[targetRangeIdx].FanSpeed
	}

	if currentRangeIdx == targetRangeIdx {
		return ranges[currentRangeIdx].FanSpeed
	}

	currentRange := ranges[currentRangeIdx]

	if targetRangeIdx > currentRangeIdx {
		if temp > currentRange.MaxTemperature+currentRange.hysteresisUp() {
			return ranges[targetRangeIdx].FanSpeed
		}
	} else {
		if temp <= currentRange.MinTemperature-currentRange.hysteresisDown() {
			return ranges[targetRangeIdx].FanSpeed
		}
	}

	return currentRange.FanSpeed
}

func setupLogging() {
	log.SetOutput(os.Stderr)
	log.SetFlags(log.LstdFlags | log.Lshortfile)
	log.Println("INFO: Logging setup complete (journald).")
}

// maxDedupEntries caps the dedup table so a pathological message source (e.g.
// PID churn during emergency cooling) can't grow memory without bound; when
// the cap is hit the table is cleared and messages start being logged once
// again.
const maxDedupEntries = 8192

// logDeduper suppresses log messages that would otherwise repeat every
// monitoring cycle, keyed on the fully formatted message. It is the safety net
// for error paths that can repeat with varying content; stateful conditions
// (like the critical-temp threshold) are gated at the source instead, so a
// condition that recurs after recovery is logged again.
type logDeduper struct {
	mu   sync.Mutex
	seen map[string]bool
}

func newLogDeduper() *logDeduper {
	return &logDeduper{seen: make(map[string]bool)}
}

func (d *logDeduper) logf(format string, args ...any) {
	key := fmt.Sprintf(format, args...)
	if d.remember(key) {
		log.Printf(format, args...)
	}
}

// remember records the key and reports whether it was new (true = caller
// should emit the message; false = already seen, suppress it).
func (d *logDeduper) remember(key string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.seen[key] {
		return false
	}
	if len(d.seen) >= maxDedupEntries {
		d.seen = make(map[string]bool)
	}
	d.seen[key] = true
	return true
}

// dedupedLog is used for messages emitted from loops that repeat: the
// monitoring loop (every update-ms milliseconds) and the startup NVML retry.
var dedupedLog = newLogDeduper()

func loadConfiguration(configPath string) (Config, error) {
	data, err := os.ReadFile(configPath)
	if err != nil {
		return Config{}, fmt.Errorf("failed to load config %s: %w", configPath, err)
	}
	config, err := parseConfig(data)
	if err != nil {
		return config, fmt.Errorf("failed to load config %s: %w", configPath, err)
	}
	return config, nil
}

// validateConfig applies every default, clamp and cross-field check to a
// decoded config. It is the single validation implementation behind both
// loadConfiguration (daemon, file) and --read-config (stdin).
func validateConfig(config Config) (Config, error) {
	if config.TimeToUpdate <= 0 {
		log.Printf("WARN: update-ms (%d) is invalid, defaulting to 1000 milliseconds.", config.TimeToUpdate)
		config.TimeToUpdate = 1000
	}

	// 0 (key absent) simply means 1: no smoothing; only a negative value is
	// a mistake worth warning about.
	if config.SensorSamples < 1 {
		if config.SensorSamples < 0 {
			log.Printf("WARN: sensor-samples (%d) is negative, defaulting to 1.", config.SensorSamples)
		}
		config.SensorSamples = 1
	}

	if len(config.GPUs) == 0 {
		return config, fmt.Errorf("gpus must not be empty: every GPU to manage needs an entry with its uuid")
	}

	// Only GPUs listed here by UUID are ever managed, so a duplicate UUID
	// would silently leave one card unmanaged: reject it.
	seen := make(map[string]int, len(config.GPUs))
	for i := range config.GPUs {
		g := &config.GPUs[i]
		g.UUID = strings.TrimSpace(g.UUID)
		if g.UUID == "" {
			return config, fmt.Errorf("gpus[%d]: uuid must not be empty", i)
		}
		if prev, dup := seen[g.UUID]; dup {
			return config, fmt.Errorf("gpus[%d]: duplicate uuid %q (first seen at gpus[%d])", i, g.UUID, prev)
		}
		seen[g.UUID] = i
		if err := validateGPUConfig(g, i); err != nil {
			return config, err
		}
	}

	log.Println("INFO: Configuration loaded and validated.")
	return config, nil
}

// validateGPUConfig normalizes one GPU's settings in place: clamping what has
// a sane default and rejecting what cannot work.
func validateGPUConfig(g *GPUConfig, idx int) error {
	prefix := fmt.Sprintf("gpus[%d] (%s)", idx, g.UUID)

	if g.MinHoldTime < 0 {
		log.Printf("WARN: %s: min-hold-s is negative, clamping to 0 (hold disabled).", prefix)
		g.MinHoldTime = 0
	}

	// the power gate only cares about magnitude, so the sign is ignored
	if g.MinHoldW < 0 {
		log.Printf("INFO: %s: min-hold-w is negative (%d); using its magnitude %d.", prefix, g.MinHoldW, -g.MinHoldW)
		g.MinHoldW = -g.MinHoldW
	}

	if g.MinFanSpeed < 0 || g.MinFanSpeed > 100 {
		log.Printf("WARN: %s: min-fan-speed (%d) is outside 0-100, clamping.", prefix, g.MinFanSpeed)
		if g.MinFanSpeed < 0 {
			g.MinFanSpeed = 0
		}
		if g.MinFanSpeed > 100 {
			g.MinFanSpeed = 100
		}
	}

	switch g.Curve {
	case "", "step":
		g.Curve = "step"
	case "ramp", "scurve", "gcurve":
	default:
		return fmt.Errorf("%s: curve (%q) must be one of: step, ramp, scurve, gcurve", prefix, g.Curve)
	}
	if g.Curve == "gcurve" && (!(g.Gamma > 0)) { // (!(x > 0)) catches NaN
		g.Gamma = 2
	}

	if len(g.TemperatureRanges) == 0 {
		return fmt.Errorf("%s: temperature-ranges must not be empty", prefix)
	}

	if g.PowerLimitW < 0 {
		return fmt.Errorf("%s: limit-power (%d) must not be negative (0 leaves the limit untouched)", prefix, g.PowerLimitW)
	}

	if g.FloorTemperature < 0 {
		log.Printf("WARN: %s: floor-temperature is negative, clamping to %d.", prefix, firstRangeFloorC)
		g.FloorTemperature = firstRangeFloorC
	}
	// Ranges can't have gaps: each range starts where the previous one ends
	// and the first starts at floor-temperature, so configs only need max.
	// The check below also rejects a floor at or above the first range's max:
	// such a range could never be consulted (temps below the floor get AUTO),
	// so it is a config mistake, not something to silently trim.
	floor := g.FloorTemperature
	for i := range g.TemperatureRanges {
		r := &g.TemperatureRanges[i]
		if r.MaxTemperature <= floor {
			return fmt.Errorf("%s: range %d: max (%d) must be greater than %d", prefix, i, r.MaxTemperature, floor)
		}
		if r.FanSpeed < 0 || r.FanSpeed > 100 {
			return fmt.Errorf("%s: range %d: fan (%d) must be between 0 and 100", prefix, i, r.FanSpeed)
		}
		if r.Hysteresis < 0 {
			return fmt.Errorf("%s: range %d: hysteresis (%d) must not be negative", prefix, i, r.Hysteresis)
		}
		if r.HysteresisUp != nil && *r.HysteresisUp < 0 {
			return fmt.Errorf("%s: range %d: hysteresis-up (%d) must not be negative", prefix, i, *r.HysteresisUp)
		}
		if r.HysteresisDown != nil && *r.HysteresisDown < 0 {
			return fmt.Errorf("%s: range %d: hysteresis-down (%d) must not be negative", prefix, i, *r.HysteresisDown)
		}
		r.MinTemperature = floor
		floor = r.MaxTemperature
	}

	if g.CriticalTemp <= 0 {
		g.CriticalTemp = defaultCriticalTemp
		log.Printf("INFO: %s: critical-temp not set, defaulting to %d°C.", prefix, g.CriticalTemp)
	}

	// Degenerate-but-valid, warned about rather than rejected: step mode only.
	// There, critical-temp at or below the first range's max makes later
	// ranges unreachable; in eased modes speed is a pure function of
	// temperature, so every range stays reachable and critical merely caps
	// the top. (Ranges are known non-empty: validated above.)
	if g.Curve == "step" && g.CriticalTemp <= g.TemperatureRanges[0].MaxTemperature {
		log.Printf("WARN: %s: critical-temp (%d°C) is at or below the first range's max (%d°C): later ranges are unreachable.", prefix, g.CriticalTemp, g.TemperatureRanges[0].MaxTemperature)
	}
	if g.FloorTemperature >= g.CriticalTemp {
		return fmt.Errorf("%s: floor-temperature (%d°C) must be below critical-temp (%d°C).", prefix, g.FloorTemperature, g.CriticalTemp)
	}

	return nil
}

// managedByUUID maps each hardware GPU index to its entry in config.GPUs, or
// -1 when no config entry matches: those GPUs are never commanded.
func managedByUUID(configGPUs []GPUConfig, hardwareUUIDs []string) []int {
	configIdx := make(map[string]int, len(configGPUs))
	for j, g := range configGPUs {
		if g.UUID != "" { // an empty UUID never identifies a card, so it must never match
			configIdx[g.UUID] = j
		}
	}
	managed := make([]int, len(hardwareUUIDs))
	for i, uuid := range hardwareUUIDs {
		managed[i] = -1
		if j, ok := configIdx[uuid]; ok {
			managed[i] = j
		}
	}
	return managed
}

// clampCriticalTempToHardware adjusts a configured critical temperature
// against hardware-reported thermal thresholds (°C). A threshold of 0 means
// it is unsupported/unknown.
func clampCriticalTempToHardware(critical, slowdown, shutdown int) int {
	if shutdown > 0 && critical >= shutdown {
		return shutdown - 1
	}
	return critical
}

// reconcileCriticalTemp queries the thermal thresholds NVML exposes for each
// managed GPU (best effort) and adjusts that GPU's CriticalTemp so emergency
// cooling can engage before the hardware shuts down. Unmanaged GPUs are never
// queried.
func reconcileCriticalTemp(config *Config, s *daemonState) {
	forManaged(s.managedByIndex, func(i, j int) {
		g := &config.GPUs[j]

		device, ret := nvml.DeviceGetHandleByIndex(i)
		if ret != nvml.SUCCESS {
			log.Printf("WARN: Unable to get handle for GPU %d while reconciling critical-temp: %v", i, nvml.ErrorString(ret))
			return
		}

		var worstSlowdown, worstShutdown int
		if v, retS := nvml.DeviceGetTemperatureThreshold(device, nvml.TEMPERATURE_THRESHOLD_SLOWDOWN); retS == nvml.SUCCESS {
			log.Printf("INFO: GPU %d (%s) reports slowdown threshold %d°C.", i, g.UUID, v)
			worstSlowdown = int(v)
		} else if retS != nvml.ERROR_NOT_SUPPORTED {
			log.Printf("WARN: Unable to query slowdown threshold for GPU %d: %v", i, nvml.ErrorString(retS))
		}

		if v, retS := nvml.DeviceGetTemperatureThreshold(device, nvml.TEMPERATURE_THRESHOLD_SHUTDOWN); retS == nvml.SUCCESS {
			log.Printf("INFO: GPU %d (%s) reports shutdown threshold %d°C.", i, g.UUID, v)
			worstShutdown = int(v)
		} else if retS != nvml.ERROR_NOT_SUPPORTED {
			log.Printf("WARN: Unable to query shutdown threshold for GPU %d: %v", i, nvml.ErrorString(retS))
		}

		g.ShutdownTemp = worstShutdown

		if worstSlowdown == 0 && worstShutdown == 0 {
			log.Printf("INFO: GPU %d (%s): NVML reports no hardware thermal thresholds (common on GeForce cards); using critical-temp=%d°C from config.", i, g.UUID, g.CriticalTemp)
			return
		}

		adjusted := clampCriticalTempToHardware(g.CriticalTemp, worstSlowdown, worstShutdown)
		if adjusted != g.CriticalTemp {
			log.Printf("WARN: GPU %d (%s): critical-temp %d°C is at or above the hardware shutdown threshold (%d°C); clamped to %d°C so emergency cooling can fire before shutdown.", i, g.UUID, g.CriticalTemp, worstShutdown, adjusted)
			g.CriticalTemp = adjusted
		}
		if worstSlowdown > 0 && g.CriticalTemp >= worstSlowdown {
			log.Printf("WARN: GPU %d (%s): critical-temp (%d°C) is at or above the hardware slowdown threshold (%d°C); the driver may begin thermal throttling before emergency cooling engages. Consider lowering critical-temp.", i, g.UUID, g.CriticalTemp, worstSlowdown)
		}
	})
}

// fallbackMaxPlausibleTempC is the ceiling used when NVML reports no
// hardware shutdown threshold: above this the system would have shut down or
// crashed already, so any reading above it is a glitch.
const fallbackMaxPlausibleTempC = 125

// plausibleTemperature reports whether a temperature reading can be trusted,
// along with the ceiling it was checked against.
func plausibleTemperature(temp, shutdownThreshold int) (bool, int) {
	ceiling := shutdownThreshold
	if ceiling <= 0 {
		ceiling = fallbackMaxPlausibleTempC
	}
	return temp <= ceiling, ceiling
}

const (
	// nvmlInitRetryInterval is how long to wait between attempts to initialize
	// NVML while the driver is still coming up (early boot, module loading).
	nvmlInitRetryInterval = 2 * time.Second
	// nvmlInitTimeout is how long to keep trying before giving up. Probing
	// NVML directly is the only trustworthy readiness signal.
	nvmlInitTimeout = 60 * time.Second
)

// retryNVMLInit calls initFn until it succeeds or timeout elapses, waiting
// interval between attempts. Used at startup so an early-boot service start
// waits for the driver instead of failing or sleeping blind.
func retryNVMLInit(initFn func() nvml.Return, timeout, interval time.Duration) nvml.Return {
	deadline := time.Now().Add(timeout)
	for {
		ret := initFn()
		if ret == nvml.SUCCESS {
			return nvml.SUCCESS
		}
		if !time.Now().Before(deadline) {
			return ret
		}
		dedupedLog.logf("WARN: NVML not ready yet (%s); retrying in %v...", nvml.ErrorString(ret), interval)
		time.Sleep(interval)
	}
}

func initializeNVML() (cleanupFunc func(), err error) {
	ret := retryNVMLInit(nvml.Init, nvmlInitTimeout, nvmlInitRetryInterval)
	if ret != nvml.SUCCESS {
		return nil, fmt.Errorf("unable to initialize NVML after %v of retries: %v", nvmlInitTimeout, nvml.ErrorString(ret))
	}

	// Idempotent: the forced-exit path in run() may call cleanup concurrently
	// with the deferred cleanup on the main path; NVML must only be shut down
	// once.
	var once sync.Once
	cleanupFunc = func() {
		once.Do(func() {
			log.Println("INFO: Shutting down NVML...")
			ret := nvml.Shutdown()
			if ret != nvml.SUCCESS {
				log.Printf("ERROR: Unable to shutdown NVML cleanly: %v", nvml.ErrorString(ret))
			} else {
				log.Println("INFO: NVML Shutdown complete.")
			}
		})
	}

	log.Println("INFO: NVML initialized successfully.")
	return cleanupFunc, nil
}

// withNVML initializes NVML, runs fn, and shuts NVML down afterwards, even
// on error. Used by the one-shot CLI commands, which fail fast on a missing
// driver instead of blocking for nvmlInitTimeout the way the daemon's startup
// retry does.
func withNVML(fn func() error) error {
	if ret := nvml.Init(); ret != nvml.SUCCESS {
		return fmt.Errorf("unable to initialize NVML: %v", nvml.ErrorString(ret))
	}
	defer nvml.Shutdown()
	return fn()
}

// collectUUIDs returns one UUID per visible NVIDIA device, indexed by hardware
// index. Devices whose handle or UUID cannot be read get fallback; an empty
// UUID never matches a config entry, so such devices are simply left
// unmanaged.
func collectUUIDs(fallback string) ([]string, error) {
	count, ret := nvml.DeviceGetCount()
	if ret != nvml.SUCCESS {
		return nil, fmt.Errorf("unable to get NVIDIA device count: %v", nvml.ErrorString(ret))
	}
	uuids := make([]string, count)
	for i := 0; i < count; i++ {
		uuids[i] = fallback
		device, ret := nvml.DeviceGetHandleByIndex(i)
		if ret != nvml.SUCCESS {
			log.Printf("WARN: unable to get handle for device %d: %v", i, nvml.ErrorString(ret))
			continue
		}
		if uuid, ret := device.GetUUID(); ret == nvml.SUCCESS {
			uuids[i] = strings.TrimSpace(uuid)
		} else {
			log.Printf("WARN: unable to read UUID for device %d: %v", i, nvml.ErrorString(ret))
		}
	}
	return uuids, nil
}

func initializeDevices() (count int, fanCounts []int, prevFanSpeeds [][]int, hardwareUUIDs []string, err error) {
	hardwareUUIDs, err = collectUUIDs("")
	if err != nil {
		return 0, nil, nil, nil, err
	}
	count = len(hardwareUUIDs)
	if count == 0 {
		return 0, nil, nil, nil, fmt.Errorf("no NVIDIA devices found")
	}
	log.Printf("INFO: Found %d NVIDIA device(s).", count)

	fanCounts = make([]int, count)
	prevFanSpeeds = make([][]int, count)
	initializedDevices := 0

	for i := 0; i < count; i++ {
		device, ret := nvml.DeviceGetHandleByIndex(i)
		if ret != nvml.SUCCESS {
			log.Printf("WARN: Unable to get handle for device %d: %v. Skipping device.", i, nvml.ErrorString(ret))
			fanCounts[i] = 0
			continue
		}

		var numFansInt int
		numFansInt, ret = nvml.DeviceGetNumFans(device)
		if ret != nvml.SUCCESS {
			log.Printf("WARN: Unable to get fan count for device %d: %v. Assuming 0 fans or fan control not supported.", i, nvml.ErrorString(ret))
			fanCounts[i] = 0
			continue
		}
		fanCounts[i] = numFansInt

		if fanCounts[i] <= 0 {
			log.Printf("INFO: Device %d reports %d controllable fans. Skipping fan initialization.", i, fanCounts[i])
			continue
		}

		log.Printf("INFO: Device %d has %d controllable fan(s). Initializing state.", i, fanCounts[i])
		prevFanSpeeds[i] = make([]int, fanCounts[i])

		var initialTemp int
		temp, ret := nvml.DeviceGetTemperature(device, nvml.TEMPERATURE_GPU)
		if ret == nvml.SUCCESS {
			initialTemp = int(temp)
		} else {
			log.Printf("WARN: Failed to get initial temperature for device %d: %v", i, nvml.ErrorString(ret))
			initialTemp = -1
		}

		for fanIdx := 0; fanIdx < fanCounts[i]; fanIdx++ {
			speed, ret := nvml.DeviceGetFanSpeed_v2(device, fanIdx)
			if ret == nvml.SUCCESS {
				prevFanSpeeds[i][fanIdx] = int(speed)
			} else {
				speedLegacy, retLegacy := nvml.DeviceGetFanSpeed(device)
				if retLegacy == nvml.SUCCESS && fanIdx == 0 {
					log.Printf("WARN: Using legacy DeviceGetFanSpeed for initial speed for device %d Fan %d.", i, fanIdx)
					prevFanSpeeds[i][fanIdx] = int(speedLegacy)
				} else {
					log.Printf("WARN: Failed to get initial speed for device %d Fan %d using v2 (%v) or legacy (%v). Using 0.", i, fanIdx, nvml.ErrorString(ret), nvml.ErrorString(retLegacy))
					prevFanSpeeds[i][fanIdx] = 0
				}
			}
		}
		log.Printf("INFO: Initial state for device %d: Temp=%d°C, Fan Speeds=%v%%", i, initialTemp, prevFanSpeeds[i])
		initializedDevices++
	}

	fanless := initializedDevices == 0 && count > 0
	if fanless {
		log.Printf("WARN: Found %d NVIDIA device(s), but none report controllable fans (passively cooled or unsupported). Continuing in power-limit-only mode.", count)
	}

	log.Printf("INFO: Device initialization complete. %d device(s) with fan control; %d device(s) without controllable fans.", initializedDevices, count-initializedDevices)
	return count, fanCounts, prevFanSpeeds, hardwareUUIDs, nil
}

func applyPowerLimit(config Config, s *daemonState) {
	applied := false
	forManaged(s.managedByIndex, func(i, j int) {
		g := &config.GPUs[j]
		if g.PowerLimitW <= 0 {
			return
		}
		applied = true

		device, ret := nvml.DeviceGetHandleByIndex(i)
		if ret != nvml.SUCCESS {
			log.Printf("WARN: Unable to get handle for GPU %d: cannot set power limit. %v", i, nvml.ErrorString(ret))
			return
		}

		minMW, maxMW, ret := nvml.DeviceGetPowerManagementLimitConstraints(device)
		if ret != nvml.SUCCESS {
			log.Printf("WARN: Unable to get power limit constraints for GPU %d: cannot set power limit. %v", i, nvml.ErrorString(ret))
			return
		}

		limitMW := int64(g.PowerLimitW) * 1000 // convert user-specified watts → milliwatts for NVML
		if limitMW < int64(minMW) {
			log.Printf("INFO: Requested power limit %d W for GPU %d (%s) is below minimum (%d mW). Clamping to minimum.", g.PowerLimitW, i, g.UUID, minMW)
			limitMW = int64(minMW)
		} else if limitMW > int64(maxMW) {
			log.Printf("INFO: Requested power limit %d W for GPU %d (%s) exceeds maximum (%d mW). Clamping to maximum.", g.PowerLimitW, i, g.UUID, maxMW)
			limitMW = int64(maxMW)
		}

		// Read the current limit before overwriting it: NVML does not tell us
		// what the old value was, and the log should show it honestly.
		originalMW, limRet := nvml.DeviceGetPowerManagementLimit(device)

		ret = nvml.DeviceSetPowerManagementLimit(device, uint32(limitMW))
		if ret != nvml.SUCCESS {
			log.Printf("ERROR: Unable to set power limit for GPU %d (%s) to %d W (%s).", i, g.UUID, g.PowerLimitW, nvml.ErrorString(ret))
		} else if limRet == nvml.SUCCESS && int64(originalMW) != limitMW {
			log.Printf("INFO: Set power limit for GPU %d (%s) to %d W (was %d W).", i, g.UUID, limitMW/1000, originalMW/1000)
		} else {
			log.Printf("INFO: Set power limit for GPU %d (%s) to %d W.", i, g.UUID, limitMW/1000)
		}
	})
	if !applied {
		log.Println("INFO: No power limits configured for any managed GPU.")
	}
}

func resetFansToAuto(s *daemonState) {
	log.Println("INFO: Resetting managed fans to automatic control...")
	forManaged(s.managedByIndex, func(i, j int) {
		if s.fanCounts[i] == 0 {
			return
		}

		device, ret := nvml.DeviceGetHandleByIndex(i)
		if ret != nvml.SUCCESS {
			log.Printf("ERROR: Unable to get handle for device %d during reset: %v", i, nvml.ErrorString(ret))
			return
		}

		for fanIdx := 0; fanIdx < s.fanCounts[i]; fanIdx++ {
			ret = nvml.DeviceSetFanControlPolicy(device, fanIdx, nvml.FAN_POLICY_TEMPERATURE_CONTINOUS_SW)
			if ret != nvml.SUCCESS {
				log.Printf("ERROR: Unable to reset fan %d on GPU %d to auto: %v", fanIdx, i, nvml.ErrorString(ret))
			} else {
				log.Printf("INFO: Reset GPU %d Fan %d to automatic control", i, fanIdx)
			}
		}
	})
	log.Println("INFO: Fan reset complete.")
}

// killEscalationGrace is how long a process gets to exit on its own after
// receiving SIGTERM during emergency cooling before we escalate to SIGKILL.
const killEscalationGrace = 10 * time.Second

// daemonState is all the per-device state of the managed fleet, indexed by
// hardware device index. Everything in it belongs to the monitoring loop's
// goroutine except nvmlMu, which the forced-exit cleanup path in run() also
// takes so no NVML call can race nvml.Shutdown(). Always pass it by pointer:
// the struct contains a mutex and must never be copied.
type daemonState struct {
	managedByIndex []int // hardware index -> config index; -1 = unmanaged, never commanded
	fanCounts      []int
	prevFanSpeeds  [][]int // [device][fan], config space (fan-offsets excluded)
	// criticalActive[device] records whether the previous cycle was already in
	// emergency mode, so the threshold-crossing CRITICAL message is logged on
	// entry only and again whenever the condition recovers and re-crosses.
	criticalActive []bool
	// floorAuto[device] records whether the fans were last left to
	// driver/firmware control (temperature below floor-temperature).
	floorAuto    []bool
	energy       []energyState        // NVML energy-counter baselines for the min-hold-w gate
	killAttempts map[uint32]time.Time // PID -> first SIGTERM time; see killGPUProcesses
	hold         *speedHoldTracker
	nvmlMu       sync.Mutex
}

// newDaemonState sizes all per-device state for the fleet described by
// managedByIndex. fanCounts and prevFanSpeeds come from initializeDevices.
func newDaemonState(managedByIndex []int, fanCounts []int, prevFanSpeeds [][]int) *daemonState {
	count := len(managedByIndex)
	return &daemonState{
		managedByIndex: managedByIndex,
		fanCounts:      fanCounts,
		prevFanSpeeds:  prevFanSpeeds,
		criticalActive: make([]bool, count),
		floorAuto:      make([]bool, count),
		energy:         make([]energyState, count),
		killAttempts:   make(map[uint32]time.Time),
	}
}

// forManaged calls fn(hwIdx, cfgIdx) for every hardware device index that a
// config entry manages; unmanaged devices are skipped.
func forManaged(managedByIndex []int, fn func(hwIdx, cfgIdx int)) {
	for i, j := range managedByIndex {
		if j >= 0 {
			fn(i, j)
		}
	}
}

// setFanSpeed puts one fan under manual control and commands a speed. It is
// the single path through which the daemon ever writes a fan speed, shared by
// normal range control and emergency cooling. A fan whose driver rejects the
// MANUAL policy is left to the driver: commanding a speed on it would do
// nothing either way.
func setFanSpeed(device nvml.Device, deviceIdx, fanIdx, speed int) bool {
	if ret := nvml.DeviceSetFanControlPolicy(device, fanIdx, nvml.FAN_POLICY_MANUAL); ret != nvml.SUCCESS {
		if ret != nvml.ERROR_NOT_SUPPORTED {
			dedupedLog.logf("ERROR: Unable to set manual fan control policy for GPU %d Fan %d: %v", deviceIdx, fanIdx, nvml.ErrorString(ret))
		} else {
			dedupedLog.logf("WARN: Manual fan control policy not supported for GPU %d Fan %d; leaving it to the driver.", deviceIdx, fanIdx)
		}
		return false
	}
	if ret := nvml.DeviceSetFanSpeed_v2(device, fanIdx, speed); ret != nvml.SUCCESS {
		dedupedLog.logf("ERROR: Unable to set fan speed for GPU %d Fan %d to %d%%: %v", deviceIdx, fanIdx, speed, nvml.ErrorString(ret))
		return false
	}
	return true
}

func (s *daemonState) handleCriticalTemperature(device nvml.Device, deviceIdx int, killEnabled bool) {
	for fanIdx := 0; fanIdx < s.fanCounts[deviceIdx]; fanIdx++ {
		if s.prevFanSpeeds[deviceIdx][fanIdx] == CriticalFanSpeed {
			// Already at emergency speed; skip the redundant NVML writes and
			// their per-cycle log lines.
			continue
		}
		if setFanSpeed(device, deviceIdx, fanIdx, CriticalFanSpeed) {
			dedupedLog.logf("CRITICAL: GPU %d Fan %d set to %d%% (emergency)", deviceIdx, fanIdx, CriticalFanSpeed)
			s.prevFanSpeeds[deviceIdx][fanIdx] = CriticalFanSpeed
		}
	}

	if killEnabled {
		s.killGPUProcesses(device, deviceIdx)
	} else {
		dedupedLog.logf("INFO: kill-processes is disabled; running processes on GPU %d are not terminated.", deviceIdx)
	}
}

// killGPUProcesses terminates every process NVML reports on the device.
// s.killAttempts records when each PID was first SIGTERM'd: this runs on every
// monitoring cycle while a GPU stays at or above critical-temp, and the map
// ensures each process is signalled at most twice (SIGTERM, then SIGKILL once
// the grace period elapses) instead of being re-signalled every cycle.
func (s *daemonState) killGPUProcesses(device nvml.Device, deviceIdx int) {
	var pidsToKill []uint32

	computeProcesses, ret := nvml.DeviceGetComputeRunningProcesses(device)
	if ret == nvml.SUCCESS {
		for _, proc := range computeProcesses {
			pidsToKill = append(pidsToKill, proc.Pid)
			dedupedLog.logf("CRITICAL: Found compute process PID %d on GPU %d", proc.Pid, deviceIdx)
		}
	} else if ret != nvml.ERROR_NOT_SUPPORTED {
		dedupedLog.logf("ERROR: Unable to get compute processes for GPU %d: %v", deviceIdx, nvml.ErrorString(ret))
	}

	graphicsProcesses, ret := nvml.DeviceGetGraphicsRunningProcesses(device)
	if ret == nvml.SUCCESS {
		for _, proc := range graphicsProcesses {
			alreadyAdded := false
			for _, pid := range pidsToKill {
				if pid == proc.Pid {
					alreadyAdded = true
					break
				}
			}
			if !alreadyAdded {
				pidsToKill = append(pidsToKill, proc.Pid)
				dedupedLog.logf("CRITICAL: Found graphics process PID %d on GPU %d", proc.Pid, deviceIdx)
			}
		}
	} else if ret != nvml.ERROR_NOT_SUPPORTED {
		dedupedLog.logf("ERROR: Unable to get graphics processes for GPU %d: %v", deviceIdx, nvml.ErrorString(ret))
	}

	if len(pidsToKill) == 0 {
		dedupedLog.logf("INFO: No processes found on GPU %d to terminate", deviceIdx)
		return
	}

	dedupedLog.logf("CRITICAL: Terminating %d process(es) on GPU %d", len(pidsToKill), deviceIdx)

	now := time.Now()
	for _, pid := range pidsToKill {
		firstSeen, tracked := s.killAttempts[pid]
		if !tracked {
			s.killAttempts[pid] = now
			if err := syscall.Kill(int(pid), syscall.SIGTERM); err != nil {
				dedupedLog.logf("ERROR: Failed to send SIGTERM to PID %d: %v", pid, err)
				continue
			}
			dedupedLog.logf("CRITICAL: Sent SIGTERM to PID %d", pid)
			continue
		}

		if now.Sub(firstSeen) < killEscalationGrace {
			// Still within the grace period; don't re-signal every cycle.
			continue
		}

		if err := syscall.Kill(int(pid), syscall.SIGKILL); err != nil {
			if errors.Is(err, syscall.ESRCH) {
				// Process is already gone; stop tracking it.
				delete(s.killAttempts, pid)
				continue
			}
			dedupedLog.logf("ERROR: Failed to escalate PID %d to SIGKILL: %v", pid, err)
			continue
		}
		dedupedLog.logf("CRITICAL: Sent SIGKILL to PID %d", pid)
		delete(s.killAttempts, pid)
	}
}

// speedHoldTracker gates fan speed decreases two ways: a minimum hold time
// (min-hold-s) since the last raise, and optionally a minimum board-power drop
// (min-hold-w) from the level the last raise served. Stable power means stable
// heat: dropping the fan speed would only make temperature climb again, so the
// drop waits until the load has actually gone away.
type speedHoldTracker struct {
	minHold   []time.Duration // per device index; 0 disables the hold
	minHoldW  []int           // per device index; 0 disables the power gate
	lastRaise [][]time.Time   // [device][fan]; zero value = never raised
	// curPower[i] is the latest average board power for device i in watts, or
	// -1 when unknown (no reading yet, unreadable, or counter reset). The
	// power gate only ever blocks on a known value.
	curPower []int
	// powerAtRaise[i] is the board power in watts recorded when device i's
	// speed was last raised with a known power reading; 0 = no such raise yet.
	powerAtRaise []int
}

func newSpeedHoldTracker(minHoldSeconds []int, minHoldW []int, count int, fanCounts []int) *speedHoldTracker {
	lastRaise := make([][]time.Time, count)
	minHold := make([]time.Duration, count)
	holdW := make([]int, count)
	curPower := make([]int, count)
	powerAtRaise := make([]int, count)
	for i := range curPower {
		curPower[i] = -1 // unknown until the first power reading
	}
	copy(holdW, minHoldW) // nil or short input leaves the gate disabled
	for i := 0; i < count; i++ {
		lastRaise[i] = make([]time.Time, fanCounts[i])
		minHold[i] = time.Duration(minHoldSeconds[i]) * time.Second
	}
	return &speedHoldTracker{minHold: minHold, minHoldW: holdW, lastRaise: lastRaise, curPower: curPower, powerAtRaise: powerAtRaise}
}

// setPower records device i's latest average board power in watts; known=false
// marks it unknown, which disables the power gate for that device.
func (t *speedHoldTracker) setPower(deviceIdx, watts int, known bool) {
	if known {
		t.curPower[deviceIdx] = watts
	} else {
		t.curPower[deviceIdx] = -1
	}
}

// Raises always pass through and reset the hold window; drops are allowed once
// the window has elapsed and, when min-hold-w is set, once board power has
// dropped by at least that many watts from the level the last raise served.
func (t *speedHoldTracker) resolve(deviceIdx, fanIdx, prevSpeed, proposed int, now time.Time) int {
	if proposed > prevSpeed {
		t.lastRaise[deviceIdx][fanIdx] = now
		if t.curPower[deviceIdx] >= 0 {
			t.powerAtRaise[deviceIdx] = t.curPower[deviceIdx]
		}
		return proposed
	}
	if proposed < prevSpeed && t.minHold[deviceIdx] > 0 && now.Sub(t.lastRaise[deviceIdx][fanIdx]) < t.minHold[deviceIdx] {
		return prevSpeed
	}
	// min-hold-w: hold the raised speed while power stays at the level that
	// needed it; only a real load drop (>= min-hold-w watts) releases it.
	if proposed < prevSpeed && t.minHoldW[deviceIdx] > 0 && t.curPower[deviceIdx] >= 0 && t.powerAtRaise[deviceIdx] > 0 &&
		t.powerAtRaise[deviceIdx]-t.curPower[deviceIdx] < t.minHoldW[deviceIdx] {
		return prevSpeed
	}
	return proposed
}

// energyState tracks NVML's cumulative energy counter (mJ) for one device so
// each cycle can derive the average board power over the elapsed interval.
type energyState struct {
	mJ    uint64
	at    time.Time
	known bool
}

// cyclePowerW returns the average board power in watts over the interval since
// the previous call for this device, derived from NVML's cumulative energy
// counter. The first call establishes a baseline and reports unknown; a counter
// that went backwards (driver reload) is re-baselined and also reports unknown.
// Unknown means the min-hold-w gate must not block.
func (s *daemonState) cyclePowerW(deviceIdx int, device nvml.Device) (int, bool) {
	e, ret := device.GetTotalEnergyConsumption()
	if ret != nvml.SUCCESS {
		dedupedLog.logf("WARN: GPU %d: energy counter unavailable (%s); min-hold-w gate inactive.", deviceIdx, nvml.ErrorString(ret))
		return 0, false
	}
	now := time.Now()
	st := &s.energy[deviceIdx]
	if !st.known {
		st.mJ, st.at, st.known = e, now, true
		return 0, false
	}
	if e < st.mJ {
		dedupedLog.logf("WARN: GPU %d: energy counter went backwards (%d -> %d mJ); re-baselining.", deviceIdx, st.mJ, e)
		st.mJ, st.at = e, now
		return 0, false
	}
	deltaMJ := e - st.mJ
	secs := now.Sub(st.at).Seconds()
	st.mJ, st.at = e, now
	if secs <= 0 {
		return 0, false
	}
	return int(math.Round(float64(deltaMJ) / 1000 / secs)), true
}

// samplingGap is the delay between consecutive samples: the window divided
// evenly, floored at 10ms because reading faster than that just returns
// cached driver data (and sensor-samples has no upper bound).
func samplingGap(windowMs, samples int) time.Duration {
	gap := time.Duration(windowMs/samples) * time.Millisecond
	if gap < 10*time.Millisecond {
		gap = 10 * time.Millisecond
	}
	return gap
}

// sampledTemperature reads the GPU temperature samples times, spaced evenly
// across the update-ms window, and returns the rounded average of the
// readings that passed the plausibility check: Readings above the plausible
// ceiling (implausible by definition: the GPU shuts down before it ever gets
// that hot) are dropped before averaging, so glitched sample cannot poison
// the window. The caller is told how many were dropped and skips the cycle
// when every sample was a glitch. samples is >= 1 (config validation);
// 1 is a single read with no sleep.
func sampledTemperature(device nvml.Device, samples, windowMs, shutdownTemp int) (int, int, nvml.Return) {
	gap := samplingGap(windowMs, samples)
	sum := 0.0
	count := 0
	for n := 0; n < samples; n++ {
		if n > 0 {
			time.Sleep(gap)
		}
		temp, ret := nvml.DeviceGetTemperature(device, nvml.TEMPERATURE_GPU)
		if ret != nvml.SUCCESS {
			return 0, 0, ret
		}
		if plausible, _ := plausibleTemperature(int(temp), shutdownTemp); plausible {
			sum += float64(temp)
			count++
		}
	}
	if count == 0 {
		return 0, samples, nvml.SUCCESS
	}
	return int(math.Round(sum / float64(count))), samples - count, nvml.SUCCESS
}

func processDevices(config Config, s *daemonState, forceUpdate bool) {
	s.nvmlMu.Lock()
	defer s.nvmlMu.Unlock()

	managedByIndex, fanCounts := s.managedByIndex, s.fanCounts
	count := len(managedByIndex)
	prevFanSpeeds, hold, floorAuto := s.prevFanSpeeds, s.hold, s.floorAuto
	criticalActive := s.criticalActive

	// Sample all GPUs concurrently
	devices := make([]nvml.Device, count)
	temps := make([]int, count)
	sampled := make([]bool, count)
	var wg sync.WaitGroup
	for i := 0; i < count; i++ {
		if managedByIndex[i] < 0 || fanCounts[i] == 0 {
			continue
		}
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			device, ret := nvml.DeviceGetHandleByIndex(i)
			if ret != nvml.SUCCESS {
				dedupedLog.logf("ERROR: Unable to get handle for device %d during update: %v. Skipping cycle for this device.", i, nvml.ErrorString(ret))
				return
			}
			tempInt, dropped, ret := sampledTemperature(device, config.SensorSamples, config.TimeToUpdate, config.GPUs[managedByIndex[i]].ShutdownTemp)
			if ret != nvml.SUCCESS {
				dedupedLog.logf("ERROR: Unable to get temperature for device %d: %v. Skipping cycle for this device.", i, nvml.ErrorString(ret))
				return
			}
			if dropped > 0 {
				dedupedLog.logf("WARN: GPU %d: %d of %d temperature sample(s) above the plausible ceiling were dropped as glitches.", i, dropped, config.SensorSamples)
			}
			if dropped == config.SensorSamples {
				return // every sample was a glitch; the warning above says why
			}
			devices[i] = device
			temps[i] = tempInt
			sampled[i] = true
		}(i)
	}
	wg.Wait()

	var ret nvml.Return
	for i := 0; i < count; i++ {
		// Only GPUs listed in the config by UUID are ever commanded.
		j := managedByIndex[i]
		if j < 0 || fanCounts[i] == 0 {
			continue
		}
		g := &config.GPUs[j]
		if !sampled[i] {
			continue
		}
		device := devices[i]
		tempInt := temps[i]

		// Precedence chain: critical-temp overrides the floor's firmware
		// control, the floor overrides any configured ranges.
		if tempInt >= g.CriticalTemp {
			if !criticalActive[i] {
				criticalActive[i] = true
				log.Printf("CRITICAL: GPU %d temperature %d°C exceeds critical threshold! Activating emergency cooling.", i, tempInt)
			}
			floorAuto[i] = false // manual policy now owns the fans; floor tracking is stale
			s.handleCriticalTemperature(device, i, g.KillProcesses)
			continue
		}
		criticalActive[i] = false

		if tempInt < g.FloorTemperature {
			// Below the configured floor the driver/firmware owns the fans;
			// the daemon only watches. The AUTO policy is commanded on the
			// transition only, not every cycle.
			if !floorAuto[i] {
				floorAuto[i] = true
				dedupedLog.logf("INFO: GPU %d at %d°C is below floor-temperature (%d°C): leaving fan(s) to driver/firmware control.", i, tempInt, g.FloorTemperature)
				for fanIdx := 0; fanIdx < fanCounts[i]; fanIdx++ {
					ret = nvml.DeviceSetFanControlPolicy(device, fanIdx, nvml.FAN_POLICY_TEMPERATURE_CONTINOUS_SW)
					if ret != nvml.SUCCESS && ret != nvml.ERROR_NOT_SUPPORTED {
						dedupedLog.logf("ERROR: Unable to set auto fan control policy for GPU %d Fan %d: %v", i, fanIdx, nvml.ErrorString(ret))
					}
				}
			}
			continue
		}
		if floorAuto[i] {
			// Back at or above the floor: resume manual control immediately, so
			// the first in-range speed is commanded even if it equals the stale
			// last manual speed.
			floorAuto[i] = false
			forceUpdate = true
			dedupedLog.logf("INFO: GPU %d back at or above floor-temperature (%d°C): resuming manual fan control.", i, g.FloorTemperature)
		}

		if g.MinHoldW > 0 {
			watts, known := s.cyclePowerW(i, device)
			hold.setPower(i, watts, known)
		}

		for fanIdx := 0; fanIdx < fanCounts[i]; fanIdx++ {
			var newFanSpeed int
			switch g.Curve {
			case "scurve":
				newFanSpeed = curveSpeedForTemperature(tempInt, g.TemperatureRanges)
			case "ramp":
				newFanSpeed = rampSpeedForTemperature(tempInt, g.TemperatureRanges)
			case "gcurve":
				newFanSpeed = gcurveSpeedForTemperature(tempInt, g.TemperatureRanges, g.Gamma)
			default:
				newFanSpeed = getFanSpeedForTemperature(tempInt, prevFanSpeeds[i][fanIdx], g.TemperatureRanges)
			}
			if newFanSpeed < g.MinFanSpeed {
				newFanSpeed = g.MinFanSpeed
			}
			newFanSpeed = hold.resolve(i, fanIdx, prevFanSpeeds[i][fanIdx], newFanSpeed, time.Now())
			// The offset shifts only the commanded value: prevFanSpeeds stays in
			// config space so step-mode range inference and the hold gates keep
			// seeing the configured speeds.
			commanded := newFanSpeed
			if fanIdx < len(g.FanOffset) {
				commanded = applyFanOffset(newFanSpeed, g.FanOffset[fanIdx], g.MinFanSpeed)
			}

			if forceUpdate || newFanSpeed != prevFanSpeeds[i][fanIdx] {
				if setFanSpeed(device, i, fanIdx, commanded) {
					log.Printf("INFO: Updated GPU %d Fan %d: Temp=%d°C, PrevSpeed=%d%%, NewSpeed=%d%%", i, fanIdx, tempInt, prevFanSpeeds[i][fanIdx], commanded)
					prevFanSpeeds[i][fanIdx] = newFanSpeed
				}
			}
		}
	}
}

func runMonitoringLoop(config Config, s *daemonState, stopChan <-chan struct{}) {
	log.Println("INFO: Starting monitoring loop...")

	processDevices(config, s, true)

	ticker := time.NewTicker(time.Duration(config.TimeToUpdate) * time.Millisecond)
	defer ticker.Stop()

	for {
		select {
		case <-stopChan:
			log.Println("INFO: Received shutdown signal, stopping monitoring loop...")
			return
		case <-ticker.C:
			processDevices(config, s, false)
		}
	}
}

// previewBarWidth is the character width of the fan bar in the
// --read-config preview; speed maps linearly onto it.
const previewBarWidth = 50

// previewSpeed is the speed the preview shows for one temperature: the eased
// curve functions for the eased modes, the plain configured band for step.
// Step is deliberately naive (no hysteresis simulation): the preview says so.
func previewSpeed(g GPUConfig, temp int) int {
	switch g.Curve {
	case "ramp":
		return rampSpeedForTemperature(temp, g.TemperatureRanges)
	case "scurve":
		return curveSpeedForTemperature(temp, g.TemperatureRanges)
	case "gcurve":
		return gcurveSpeedForTemperature(temp, g.TemperatureRanges, g.Gamma)
	default: // step: the constant speed of whichever range contains temp
		for i, r := range g.TemperatureRanges {
			if i == len(g.TemperatureRanges)-1 || temp < r.MaxTemperature {
				if temp >= r.MinTemperature {
					return r.FanSpeed
				}
			}
		}
		return 0 // below floor
	}
}

// uuidMark renders the UUID-match marker next to a preview header
// Colored only when stdout is a terminal.
func uuidMark(matched, tty bool) string {
	symbol := "✗"
	if matched {
		symbol = "✓"
	}
	word := " UUID not found"
	if matched {
		word = " UUID valid"
	}
	if tty {
		if matched {
			return " \x1b[32m" + symbol + word + "\x1b[0m"
		}
		return " \x1b[31m" + symbol + word + "\x1b[0m"
	}
	return " " + symbol + word
}

// stdoutIsTTY reports whether os.Stdout is a terminal (character device).
func stdoutIsTTY() bool {
	info, err := os.Stdout.Stat()
	return err == nil && (info.Mode()&os.ModeCharDevice) != 0
}

// renderCurvePreview draws the --read-config preview: for each configured GPU,
func renderCurvePreview(config Config, hardwareUUIDs []string) string {
	var b strings.Builder
	for _, g := range config.GPUs {
		mode := g.Curve
		if mode == "gcurve" {
			mode = fmt.Sprintf("gcurve gamma=%g", g.Gamma)
		}
		mark := ""
		if hardwareUUIDs != nil {
			mark = uuidMark(slices.Contains(hardwareUUIDs, g.UUID), stdoutIsTTY())
		}
		fmt.Fprintf(&b, "%s%s (curve: %s)\n", g.UUID, mark, mode)
		if g.Curve == "step" {
			b.WriteString("  step mode: bands as configured; real switching varies within ±hysteresis\n")
		}
		if len(g.FanOffset) > 0 {
			b.WriteString("  fan-offset: preview shows the unshifted curve\n")
		}
		for temp := 0; temp < 100; temp += 4 {
			speed := previewSpeed(g, temp)
			if speed < g.MinFanSpeed {
				speed = g.MinFanSpeed
			}
			blocks := int(math.Round(float64(speed) * previewBarWidth / 100))
			fmt.Fprintf(&b, "%3d°C %3d%% %s\n", temp, speed, strings.Repeat("█", blocks))
		}
	}
	return b.String()
}

// readHardwareUUIDs returns every visible NVIDIA device's UUID, or nil when
// NVML is unavailable or no device exists: the UUID check is then skipped
// (warned about) rather than fatal, so --read-config still previews on a
// GPU-less machine.
func readHardwareUUIDs() []string {
	var uuids []string
	err := withNVML(func() error {
		var err error
		uuids, err = collectUUIDs("")
		return err
	})
	if err != nil {
		log.Printf("WARN: %v; skipping UUID check.", err)
		return nil
	}
	return uuids
}

// readConfigPreview implements the --read-config mode: reads a config from
// stdin, validates it (errors go to stderr, non-zero exit)
func readConfigPreview() int {
	data, err := io.ReadAll(os.Stdin)
	if err != nil {
		log.Printf("FATAL: reading stdin: %v", err)
		return 1
	}
	config, err := parseConfig(data)
	if err != nil {
		log.Printf("FATAL: %v", err)
		return 1
	}
	os.Stdout.WriteString(renderCurvePreview(config, readHardwareUUIDs()))
	return 0
}

const usageText = `usage: nvidia-fan-control [--list-gpus | --write-config | --read-config]

  (no flags)         run the daemon; reads config.yaml from the working directory
  --list-gpus        print each GPU's device index, name, UUID, fan count,
                     temperature, energy counter and supported power-limit
                     range, then exit.
  -w, --write-config print a fully commented template config.yaml to stdout
                     with one entry per detected GPU, UUIDs filled in from this
                     system; redirect it to a file, e.g. > config.yaml.
  --read-config      read a config from stdin, validate it and print a fan
                     curve preview per GPU; e.g. --read-config < config.yaml.
  -h, --help         show this help`

// resolveCommand maps CLI arguments to what run() should do. Unknown arguments
// are rejected so a typo fails loudly instead of silently starting the daemon.
func resolveCommand(args []string) string {
	if len(args) == 0 {
		return "daemon"
	}
	switch args[0] {
	case "--list-gpus":
		return "list-gpus"
	case "-w", "--write-config":
		return "write-config"
	case "--read-config":
		return "read-config"
	case "-h", "--help":
		return "help"
	default:
		return "unknown"
	}
}

// configTemplate is the -w/--write-config output: every option documented
// inline, one entry per detected GPU with its real UUID filled in. It is
// hand-written rather than yaml.Marshal'd precisely because YAML comments
// (and the commented-out hysteresis overrides) are the point. main_test.go
// round-trips it back through loadConfiguration so it can't drift into an
// invalid config unnoticed.
const configTemplate = `# nvidia-fan-control configuration
# Generated by: nvidia-fan-control --write-config
#
# Only GPUs listed below are managed, matched by NVML UUID.
# The UUIDs below were read from the system.

# Milliseconds between temperature checks.
update-ms: 1000
# How many temperature readings to average within each update-ms window,
# sampled evenly across it. Default is no smoothing (1). 100Hz limit.
sensor-samples: 1

gpus:
{{range .UUIDs}}  - uuid: {{.}}
    # Lowest temperature the daemon manages. Fans are set to auto below this.
    # Default 0 (disabled): NVML can't report sub-zero temperatures.
    floor-temperature: 0
    # At or above this temperature the fans go to 100%. If the driver exposes
    # hardware thermal thresholds this is clamped to stay below the shutdown
    # threshold. Default 88.
    critical-temp: 88
    # When hitting critical temperature, terminate all compute and graphics
    # processes using this GPU. Off by default.
    kill-processes: false
    # Power limit in watts. 0 (default) leaves the card's limit untouched.
    # Applied once at startup; persists until the next reboot or driver reload.
    limit-power: 0
    # How fan speed maps across the ranges:
    # step    constant per range, only mode where hysteresis applies;
    #         fan is the speed for temps below max
    # ramp    straight lines between control points
    # scurve  smoothstep S-curve through the control points
    # gcurve  power curve frac^gamma through the control points;
    #         in these three modes fan is the speed AT max
    curve: step
    # gcurve exponent only, ignored if curve is not set to gcurve
    # set to <1 to front-load, speed response immediately curves up and slows
    # set to >1 to back-load, starts slow and curves up quickly at the end
    # Default is 2, setting to 1 is identical to ramp.
    gamma: 2
    # Lowest fan speed % the daemon will ever set, in any mode.
    # Does not override floor-temperature; does not apply when in auto mode
    # Default 0.
    min-fan-speed: 0
    # Seconds a raised fan speed is held before the daemon is allowed to lower
    # it again, increases always apply. Default 0.
    min-hold-s: 0
    # Minimum board power drop, in watts, from the level at the last raise that
    # must be observed before a decrease is allowed. Stable power holds the
    # raised speed indefinitely, to prevent sawtoothing with min-hold-s.
    # Needs NVML's energy counter; falls back to time-only holds when unavailable.
    # Default 0.
    min-hold-w: 0
    # Optional per-controllable-fan speed offsets in +/- %
    # negative offset will keep to the floor set by min-fan-speed
    # fan-offset: [-1, 4]
    # Ordered ranges mapping temperature to fan speed. No gaps; each starts
    # where the previous one ends, the first at floor-temperature. The last
    # range is unbounded above. In eased modes each range is a control point
    # (max, fan) the curve passes through; step treats
    # fan as the band value for temps below max.
    temperature-ranges:
      - max: 40
        fan: 30
        # Deadband in degrees C, applied in both directions, to stop the fans
        # oscillating while temperature hovers at a boundary. Default 0.
        hysteresis: 3
        # Optional per-direction overrides of hysteresis
        # hysteresis-up: 3    # deadband when temperature rises into a hotter range
        # hysteresis-down: 3  # deadband when temperature falls into a cooler range
      - max: 60
        fan: 40
        hysteresis: 3
      - max: 80
        fan: 70
        hysteresis: 3
      - max: 100
        fan: 100
        hysteresis: 3
{{end}}`

// configTemplateTmpl is the parsed configTemplate. Parse errors are a
// programmer bug, caught by the template round-trip test, not a runtime condition.
var configTemplateTmpl = template.Must(template.New("config").Parse(configTemplate))

// renderConfigTemplate fills configTemplate with the given UUIDs, one GPU
// entry each.
func renderConfigTemplate(uuids []string) string {
	var b strings.Builder
	// Execute on a strings.Builder cannot fail after a successful Parse.
	_ = configTemplateTmpl.Execute(&b, struct{ UUIDs []string }{uuids})
	return b.String()
}

// writeConfigTemplate implements the -w/--write-config mode: prints a fully
// commented template config.yaml to stdout, with one entry per detected GPU
// and its real NVML UUID filled in.
func writeConfigTemplate() int {
	var uuids []string
	err := withNVML(func() error {
		var err error
		uuids, err = collectUUIDs("GPU-UNREADABLE")
		return err
	})
	if err != nil {
		log.Printf("FATAL: %v", err)
		return 1
	}
	if len(uuids) == 0 {
		log.Printf("FATAL: no NVIDIA devices found; cannot fill in UUIDs.")
		return 1
	}

	os.Stdout.WriteString(renderConfigTemplate(uuids))
	return 0
}

// listGPUs implements the --list-gpus mode: a read-only summary of each GPU
func listGPUs() int {
	if err := withNVML(listGPUGroup); err != nil {
		log.Printf("FATAL: %v", err)
		return 1
	}
	return 0
}

// listGPUGroup prints the read-only summary of every visible GPU. Runs with
// NVML already initialized (see withNVML).
func listGPUGroup() error {
	count, ret := nvml.DeviceGetCount()
	if ret != nvml.SUCCESS {
		return fmt.Errorf("unable to get NVIDIA device count: %v", nvml.ErrorString(ret))
	}
	if count == 0 {
		fmt.Println("No NVIDIA devices found.")
		return nil
	}

	fmt.Printf("Found %d NVIDIA device(s).\n", count)
	for i := 0; i < count; i++ {
		fmt.Println()
		printGPUSummary(i)
	}
	return nil
}

// printGPUSummary prints the fields a config cares about for one GPU.
func printGPUSummary(idx int) {
	device, ret := nvml.DeviceGetHandleByIndex(idx)
	if ret != nvml.SUCCESS {
		fmt.Printf("GPU %d: unavailable (%s)\n", idx, nvml.ErrorString(ret))
		return
	}

	name, ret := nvml.DeviceGetName(device)
	if ret != nvml.SUCCESS {
		name = fmt.Sprintf("<unknown: %s>", nvml.ErrorString(ret))
	}
	fmt.Printf("GPU %d: %s\n", idx, name)

	if uuid, ret := device.GetUUID(); ret == nvml.SUCCESS {
		fmt.Printf("  uuid:        %s\n", uuid)
	} else {
		fmt.Printf("  uuid:        unavailable (%s)\n", nvml.ErrorString(ret))
	}

	fanCount, ret := nvml.DeviceGetNumFans(device)
	switch {
	case ret != nvml.SUCCESS:
		fmt.Printf("  fans:        unavailable (%s)\n", nvml.ErrorString(ret))
	case fanCount <= 0:
		fmt.Println("  fans:        0 controllable")
	default:
		speeds := make([]string, fanCount)
		for f := 0; f < fanCount; f++ {
			if speed, ret := nvml.DeviceGetFanSpeed_v2(device, f); ret == nvml.SUCCESS {
				speeds[f] = fmt.Sprintf("%d%%", speed)
			} else {
				speeds[f] = "?"
			}
		}
		fmt.Printf("  fans:        %d controllable (current: %s)\n", fanCount, strings.Join(speeds, ", "))
	}

	if temp, ret := nvml.DeviceGetTemperature(device, nvml.TEMPERATURE_GPU); ret == nvml.SUCCESS {
		fmt.Printf("  temperature: %d\u00b0C\n", temp)
	} else {
		fmt.Printf("  temperature: unavailable (%s)\n", nvml.ErrorString(ret))
	}

	// NVML reports the cumulative board energy counter in mJ; it resets when
	// the driver reloads.
	if e, ret := device.GetTotalEnergyConsumption(); ret == nvml.SUCCESS {
		joules := float64(e) / 1000
		fmt.Printf("  energy:      %.0f J (%.4f kWh) since driver load\n", joules, joules/3.6e6)
	} else {
		fmt.Printf("  energy:      unavailable (%s)\n", nvml.ErrorString(ret))
	}

	minMW, maxMW, ret := nvml.DeviceGetPowerManagementLimitConstraints(device)
	if ret != nvml.SUCCESS {
		fmt.Printf("  power limit: unavailable (%s)\n", nvml.ErrorString(ret))
		return
	}
	current := ""
	if cur, ret := nvml.DeviceGetPowerManagementLimit(device); ret == nvml.SUCCESS {
		current = fmt.Sprintf(" (current: %d W)", cur/1000)
	}
	fmt.Printf("  power limit: %d-%d W supported%s\n", minMW/1000, maxMW/1000, current)
}

func run() int {
	switch resolveCommand(os.Args[1:]) {
	case "list-gpus":
		return listGPUs()
	case "write-config":
		return writeConfigTemplate()
	case "read-config":
		return readConfigPreview()
	case "help":
		fmt.Println(usageText)
		return 0
	case "unknown":
		fmt.Fprintf(os.Stderr, "unknown argument %q\n\n%s\n", os.Args[1], usageText)
		return 2
	}

	setupLogging()

	config, err := loadConfiguration("config.yaml")
	if err != nil {
		log.Printf("FATAL: %v", err)
		return 1
	}

	nvmlCleanup, err := initializeNVML()
	if err != nil {
		log.Printf("FATAL: %v", err)
		return 1
	}
	defer nvmlCleanup()

	count, fanCounts, prevFanSpeeds, hardwareUUIDs, err := initializeDevices()
	if err != nil {
		log.Printf("FATAL: %v", err)
		return 1
	}

	// Only GPUs matched by UUID are managed; everything else is left to the
	// driver.
	managedByIndex := managedByUUID(config.GPUs, hardwareUUIDs)
	matched := make(map[int]bool)
	managedCount := 0
	for i, j := range managedByIndex {
		if j < 0 {
			if hardwareUUIDs[i] != "" {
				log.Printf("INFO: GPU %d (%s) is not in the config; leaving its fans and power limit to the driver.", i, hardwareUUIDs[i])
			}
			continue
		}
		matched[j] = true
		managedCount++
		log.Printf("INFO: GPU %d (%s) is managed as gpus[%d] in the config.", i, hardwareUUIDs[i], j)
	}
	for j, g := range config.GPUs {
		if !matched[j] {
			log.Printf("WARN: config gpus[%d] (%s) matches no GPU on this system; it will not be managed.", j, g.UUID)
		}
	}
	if managedCount == 0 {
		log.Printf("FATAL: no configured GPU UUID matches any device on this system; refusing to manage anything.")
		return 1
	}

	state := newDaemonState(managedByIndex, fanCounts, prevFanSpeeds)

	reconcileCriticalTemp(&config, state)
	applyPowerLimit(config, state)

	// min-hold-s and min-hold-w are per GPU: build the per-device slices the
	// tracker wants.
	minHold := make([]int, count)
	minHoldW := make([]int, count)
	forManaged(managedByIndex, func(i, j int) {
		minHold[i] = config.GPUs[j].MinHoldTime
		minHoldW[i] = config.GPUs[j].MinHoldW
		if config.GPUs[j].MinHoldTime > 0 {
			dedupedLog.logf("INFO: Fan speed decreases on GPU %d are held for at least %d second(s) after each raise.", i, config.GPUs[j].MinHoldTime)
		}
		if config.GPUs[j].MinHoldW > 0 {
			dedupedLog.logf("INFO: Fan speed decreases on GPU %d also require board power to drop at least %d W from the last raise.", i, config.GPUs[j].MinHoldW)
		}
		if extra := len(config.GPUs[j].FanOffset) - fanCounts[i]; extra > 0 {
			dedupedLog.logf("WARN: GPU %d: fan-offset lists %d more entries than the %d controllable fan(s); extras ignored.", i, extra, fanCounts[i])
		}
	})
	state.hold = newSpeedHoldTracker(minHold, minHoldW, count, fanCounts)

	hasControllableFans := false
	forManaged(managedByIndex, func(i, j int) {
		if fanCounts[i] > 0 {
			hasControllableFans = true
		}
	})

	if !hasControllableFans {
		log.Println("INFO: No managed devices with controllable fans found; running in power-limit-only mode. Exiting cleanly.")
		return 0
	}

	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, syscall.SIGINT, syscall.SIGTERM)

	stopChan := make(chan struct{})
	go func() {
		sig := <-sigChan
		log.Printf("INFO: Received signal %v, initiating graceful shutdown...", sig)
		close(stopChan)

		sig = <-sigChan
		log.Printf("WARN: Received second signal %v during shutdown; attempting best-effort cleanup, then forcing exit.", sig)
		// Best effort: restore fans to automatic control so the GPUs aren't left
		// in MANUAL policy at the last commanded speed. Wait for any in-flight
		// monitoring cycle to finish first, so no NVML call can race with
		// nvml.Shutdown(). If the driver is wedged mid-call the lock is never
		// released and we hang here, SIGKILL (kill -9) remains the only hard escape.
		state.nvmlMu.Lock()
		resetFansToAuto(state)
		nvmlCleanup()
		os.Exit(1)
	}()

	runMonitoringLoop(config, state, stopChan)

	// Note: power limits are intentionally NOT reset on shutdown.
	resetFansToAuto(state)

	log.Println("INFO: Graceful shutdown complete.")
	return 0
}

func main() {
	os.Exit(run())
}
