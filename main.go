package main

import (
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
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
	SensorSamples int `yaml:"sensor-samples"`
	// Sources is the optional named-source map: only needed for per-source
	// behavior (smoothing) or a nickname.
	Sources map[string]SourceSpec `yaml:"sources"`
	// Curves has the optional named curve graphs: the temp→% shape can be shared
	// by many fans. Resolved into the referencing fan at validation time.
	Curves map[string]CurveGraph `yaml:"curves"`
	// GPUs has card-level actions only (critical-temp, kill-processes,
	// limit-power). Curve keys under gpus: are a validation error.
	GPUs []CardAction `yaml:"gpus"`
	// Fans is the flat fan list: either gpu: or hwmon: which physical fan(s) it drives.
	Fans []FanConfig `yaml:"fans"`

	// sourceList is the resolved, deduplicated list of distinct temperature
	// sources every fan row references by index (FanConfig.sourceIdx). Built
	// by validateConfig; row 0 exists even for a fans-only config so indices
	// are never ambiguous.
	sourceList []SourceSpec
}

// CardAction holds the card-level actions for one NVIDIA GPU, Identified by NVML UUID
type CardAction struct {
	UUID string `yaml:"uuid"`
	// CriticalTemp: at or above this temperature the fans that follow this
	// GPU go to 100%. reconcileCriticalTemp adjusts this at startup when the
	// hardware reports thermal thresholds.
	CriticalTemp int `yaml:"critical-temp"`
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
}

// curveKeysUnderGpus are rejected
var curveKeysUnderGpus = map[string]bool{
	"temperature-ranges": true, "curve": true, "gamma": true, "curve-ref": true,
	"min-fan-speed": true, "fan-offset": true, "floor-temperature": true,
	"min-hold-s": true, "min-hold-w": true,
}

// UnmarshalYAML rejects the curve keys
func (c *CardAction) UnmarshalYAML(value *yaml.Node) error {
	type cardAction CardAction // shadow type: no method set, no recursion
	var raw cardAction
	if err := value.Decode(&raw); err != nil {
		return err
	}
	if value.Kind == yaml.MappingNode {
		for i := 0; i < len(value.Content); i += 2 {
			if key := value.Content[i].Value; curveKeysUnderGpus[key] {
				return fmt.Errorf("gpus: does not accept %q: curve and fan-speed keys belong to fans:)", key)
			}
		}
	}
	*c = CardAction(raw)
	return nil
}

// CurveGraph is a named temp→% shape: the temperature ranges plus the curve
// mode and gamma. Referenced by fans via curve-ref; resolved into the fan at
// validation time
type CurveGraph struct {
	TemperatureRanges []TemperatureRange `yaml:"temperature-ranges"`
	// Curve: step (default), ramp, scurve or gcurve.
	Curve string `yaml:"curve"`
	// Gamma is the exponent for "gcurve" only: < 1 front-loads speed (fans
	// respond early), > 1 back-loads it (quiet until near the top). <= 0 means
	// the default of 2. Ignored unless curve is "gcurve".
	Gamma float64 `yaml:"gamma"`
}

// FanConfig is one flat fan item: either GPU or Hwmon which physical fan(s)
// it drives; everything else describes how the fan translates its source
// temperature into speed.
type FanConfig struct {
	// GPU is the NVML UUID of the card whose fans this item drives; nil for
	// hwmon items. Hwmon and GPU are mutually exclusive.
	GPU *string `yaml:"gpu"`
	// Hwmon is the hwmon device name (e.g. it8686_80060607) whose pwmN
	// channels this item drives; nil for GPU items.
	Hwmon *string `yaml:"hwmon"`
	// Channels selects the physical channels: NVML fan indices on GPU items
	// (nil = all fans on the card; NVML indices are 0-based), 1-based pwmN
	// file numbers on hwmon items. required; channel N drives pwmN, matching
	// sysfs naming.
	Channels []int `yaml:"channels"`
	// Source is a name from sources: or a bare address string:
	// gpu:<uuid> | <hwmon-name>:<filename> | /absolute/path/to/hwmon/temp/file
	Source string `yaml:"source"`
	// CurveRef names a graph in curves: resolved into the inline curve keys
	// at validation time. Mutually exclusive with inline curve keys.
	CurveRef string `yaml:"curve-ref"`
	// Inline curve keys: the resolved temp→% shape
	TemperatureRanges []TemperatureRange `yaml:"temperature-ranges"`
	Curve             string             `yaml:"curve"`
	Gamma             float64            `yaml:"gamma"`
	// MinFanSpeed is the lowest fan speed % the daemon commands for any
	// channel of this item. Many fans have a stall point below which the fan
	// stops.
	MinFanSpeed int `yaml:"min-fan-speed"`
	// FanOffset optionally shifts the commanded speed of each channel by a
	// fixed percentage, applied after curve evaluation with the min-fan-speed
	// floor re-imposed. Extra entries are ignored, missing = 0.
	FanOffset []int `yaml:"fan-offset"`
	// FloorTemperature is the lowest temperature the daemon manages for this
	// item. Below it the fan is set to driver/firmware control.
	FloorTemperature int `yaml:"floor-temperature"`
	MinHoldS         int `yaml:"min-hold-s"`
	// MinHoldW is the minimum drop, in watts, from the level at the last fan-
	// speed raise that must be observed before a decrease is allowed. The
	// power comes from the fan's source: NVML board power for gpu: sources,
	// the sysfs counter at the source's power: address otherwise.
	MinHoldW int `yaml:"min-hold-w"`
	// sourceIdx indexes config.sourceList; -1 means the source could not be
	// resolved and this item is never written. Set during
	// validation/resolution.
	sourceIdx int `yaml:"-"`
	// resolvedSource is the item's resolved temperature source. runtime
	// fields below are startup-resolved; disabled items are never written.
	resolvedSource SourceSpec `yaml:"-"`
	hwIdx          int        `yaml:"-"` // NVML device index for gpu items; -1 = not resolved
	channelCount   int        `yaml:"-"` // number of physical channels driven
	disabled       bool       `yaml:"-"`
	// sysfsDir is the resolved hwmon directory for hwmon items; "" otherwise.
	sysfsDir string `yaml:"-"`
	// pwmEnableMemo tracks the sysfs manual-mode bookkeeping per channel: the
	// value read from pwmN_enable before the first write (so shutdown can
	// restore it) and whether enable=1 has been written yet. Index-aligned
	// with Channels; nil for GPU items.
	pwmEnableMemo []int  `yaml:"-"`
	pwmManualSet  []bool `yaml:"-"`
}

// sourceKind says how a temperature source is addressed.
type sourceKind int

const (
	sourceGPU   sourceKind = iota // NVML board temperature, keyed by UUID
	sourceHwmon                   // <hwmon-name>:<filename> under /sys/class/hwmon
	sourcePath                    // absolute sysfs path
)

const (
	smoothingMean   = "mean"
	smoothingMedian = "median"
)

// SourceSpec addresses one temperature source. The YAML form is either a
// scalar address string (gpu:<uuid> | <hwmon-name>:<filename> | /abs/path,
// same grammar as a fan's source:) or a map with hwmon/file/smoothing/power.
// smoothing applies to the per-source sample combine; power names an optional
// cumulative energy-counter file whose deltas gate min-hold-w.
type SourceSpec struct {
	Kind      sourceKind `yaml:"-"`
	GPUUUID   string     `yaml:"-"`
	Hwmon     string     `yaml:"-"`
	File      string     `yaml:"-"`
	Path      string     `yaml:"-"`
	Smoothing string     `yaml:"smoothing"`
	Power     string     `yaml:"power"`
}

// describe is a short label for the source, used in log messages.
func (s SourceSpec) describe() string {
	switch s.Kind {
	case sourceGPU:
		return "gpu:" + s.GPUUUID
	case sourceHwmon:
		return s.Hwmon + ":" + s.File
	default:
		return s.Path
	}
}

// UnmarshalYAML accepts both the scalar address form and the map form.
func (s *SourceSpec) UnmarshalYAML(value *yaml.Node) error {
	if value.Kind == yaml.ScalarNode {
		spec, err := parseSourceAddress(value.Value)
		if err != nil {
			return err
		}
		*s = spec
		return nil
	}
	type rawSource struct {
		Hwmon     string `yaml:"hwmon"`
		File      string `yaml:"file"`
		Smoothing string `yaml:"smoothing"`
		Power     string `yaml:"power"`
	}
	var raw rawSource
	if err := value.Decode(&raw); err != nil {
		return err
	}
	if raw.Hwmon == "" || raw.File == "" {
		return fmt.Errorf("sources: map form needs both hwmon: and file:")
	}
	*s = SourceSpec{Kind: sourceHwmon, Hwmon: raw.Hwmon, File: raw.File, Smoothing: raw.Smoothing, Power: raw.Power}
	return nil
}

// suppliesPower reports whether this source can gate min-hold-w: GPU sources
// supply NVML board power; sysfs sources only with a power: counter address.
func (s SourceSpec) suppliesPower() bool {
	return s.Kind == sourceGPU || s.Power != ""
}

// parseSourceAddress parses a bare source address:
// gpu:<uuid> | <hwmon-name>:<filename> | /absolute/path
// unqualified bare filename has no context to resolve against and is rejected
func parseSourceAddress(ref string) (SourceSpec, error) {
	ref = strings.TrimSpace(ref)
	if strings.HasPrefix(ref, "gpu:") {
		uuid := strings.TrimSpace(strings.TrimPrefix(ref, "gpu:"))
		if uuid == "" {
			return SourceSpec{}, fmt.Errorf("gpu: source has an empty UUID (%q)", ref)
		}
		return SourceSpec{Kind: sourceGPU, GPUUUID: uuid}, nil
	}
	if strings.HasPrefix(ref, "/") {
		return SourceSpec{Kind: sourcePath, Path: ref}, nil
	}
	if hwmon, file, ok := strings.Cut(ref, ":"); ok && hwmon != "" && file != "" && !strings.Contains(file, ":") {
		return SourceSpec{Kind: sourceHwmon, Hwmon: hwmon, File: file}, nil
	}
	return SourceSpec{}, fmt.Errorf("cannot resolve %q: expected gpu:<uuid>, <hwmon-name>:<filename>, or /absolute/path", ref)
}

// readIntFile reads one sysfs integer file, the unit every hwmon attribute uses for temperatures (milli-°C).
func readIntFile(path string) (int, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, err
	}
	text := strings.TrimSpace(string(data))
	value, err := strconv.Atoi(text)
	if err != nil {
		return 0, fmt.Errorf("%s: %q is not an integer: %w", path, text, err)
	}
	return value, nil
}

// resolveHwmonDirs maps hwmon device names to their sysfs directories by
// reading /sys/class/hwmon/hwmon*/name. Duplicate names are common (one name
// per chip instance); the first directory wins and the duplicate is warned
// about. classPath is a parameter so tests can point at a fake tree.
func resolveHwmonDirs(classPath string) (map[string]string, error) {
	paths, err := filepath.Glob(filepath.Join(classPath, "hwmon*", "name"))
	if err != nil {
		return nil, err
	}
	dirs := make(map[string]string, len(paths))
	for _, path := range paths {
		data, err := os.ReadFile(path)
		if err != nil {
			dedupedLog.logf("WARN: unable to read %s: %v", path, err)
			continue
		}
		name := strings.TrimSpace(string(data))
		if name == "" {
			continue
		}
		if _, dup := dirs[name]; dup {
			dedupedLog.logf("WARN: duplicate hwmon name %q (%s and earlier); using the first match.", name, path)
			continue
		}
		dirs[name] = filepath.Dir(path)
	}
	return dirs, nil
}

// sampleReadings reads temperatures samples times, spaced evenly across the
// window, dropping readings above the plausible ceiling before combining: a
// glitched sample cannot poison the window. A read error fails the whole
// sample set (the source is skipped for this cycle). 1 sample is a single
// read with no sleep.
func sampleReadings(read func() (int, error), samples, windowMs, ceiling int) ([]int, error) {
	gap := samplingGap(windowMs, samples)
	kept := make([]int, 0, samples)
	for n := 0; n < samples; n++ {
		if n > 0 {
			time.Sleep(gap)
		}
		temp, err := read()
		if err != nil {
			return nil, err
		}
		if plausible, _ := plausibleTemperature(temp, ceiling); plausible {
			kept = append(kept, temp)
		}
	}
	return kept, nil
}

// combineSmoothing merges one source's kept readings into a single
// temperature: mean preserves the magnitude of genuine ramps, median kills
// impulse spikes (single-sample sensor glitches inside the plausibility
// ceiling). Anything unrecognized falls back to median.
func combineSmoothing(values []int, smoothing string) int {
	if len(values) == 0 {
		return 0
	}
	if smoothing == smoothingMean {
		sum := 0
		for _, v := range values {
			sum += v
		}
		return int(math.Round(float64(sum) / float64(len(values))))
	}
	sorted := slices.Clone(values)
	slices.Sort(sorted)
	mid := len(sorted) / 2
	if len(sorted)%2 == 0 {
		return int(math.Round(float64(sorted[mid-1]+sorted[mid]) / 2))
	}
	return sorted[mid]
}

// counterPowerW derives the average power in watts over the interval since
// the previous call for one counter row, from a cumulative energy counter.
// raw is the counter reading; scale divides it down to joules (NVML mJ:
// 1000, sysfs µJ: 1e6); wrap is the counter's modulo (sibling
// max_energy_range_uj, 0 = none). The first call establishes a baseline and
// reports unknown; a counter that went backwards with no known wrap is
// re-baselined and also reports unknown. Unknown means the min-hold-w gate
// must not block.
func counterPowerW(st *energyState, raw uint64, wrap uint64, scale float64) (int, bool) {
	now := time.Now()
	if !st.known {
		st.raw, st.at, st.known = raw, now, true
		return 0, false
	}
	var delta uint64
	if wrap > 0 && raw < st.raw {
		// Counter wrapped: continue past the modulo boundary.
		delta = wrap - st.raw + raw
	} else if raw < st.raw {
		dedupedLog.logf("WARN: energy counter went backwards (%d -> %d); re-baselining.", st.raw, raw)
		st.raw, st.at = raw, now
		return 0, false
	} else {
		delta = raw - st.raw
	}
	elapsed := now.Sub(st.at)
	st.raw, st.at = raw, now
	if elapsed <= 0 {
		return 0, false
	}
	return int(math.Round(float64(delta) / scale / elapsed.Seconds())), true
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
	log.SetFlags(0)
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

	for name, graph := range config.Curves {
		if err := validateCurveKeys(&graph.TemperatureRanges, &graph.Curve, &graph.Gamma, firstRangeFloorC, fmt.Sprintf("curves[%q]", name)); err != nil {
			return config, err
		}
		config.Curves[name] = graph
	}

	// Only GPUs listed here by UUID get card actions, so a duplicate UUID
	// would silently leave one card out: reject it.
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
		if err := validateCardAction(g, i); err != nil {
			return config, err
		}
	}

	config.sourceList = []SourceSpec{{}} // row 0 exists so a fans-only config still has distinct rows
	for i := range config.Fans {
		if err := validateFanItem(&config, i); err != nil {
			return config, err
		}
	}
	// Cross-checks between a gpu fan's ranges and the card action governing
	// its source: degenerate configs that span the gpus:/fans: split.
	for i := range config.Fans {
		f := &config.Fans[i]
		ca := f.cardAction(config)
		if ca == nil {
			continue
		}
		// Degenerate-but-valid, warned about rather than rejected: step mode
		// only. There, critical-temp at or below the first range's max makes
		// later ranges unreachable; in eased modes speed is a pure function of
		// temperature, so every range stays reachable and critical merely caps
		// the top. (Ranges are known non-empty: validateFanItem passed.)
		if f.Curve == "step" && ca.CriticalTemp <= f.TemperatureRanges[0].MaxTemperature {
			log.Printf("WARN: fans[%d]: critical-temp (%d°C) is at or below the first range's max (%d°C): later ranges are unreachable.", i, ca.CriticalTemp, f.TemperatureRanges[0].MaxTemperature)
		}
		if f.FloorTemperature >= ca.CriticalTemp {
			return config, fmt.Errorf("fans[%d]: floor-temperature (%d°C) must be below critical-temp (%d°C) of the card action governing its source", i, f.FloorTemperature, ca.CriticalTemp)
		}
	}
	if len(config.Fans) == 0 && len(config.GPUs) == 0 {
		return config, fmt.Errorf("config is empty: it needs at least one fans: entry or one gpus: card action")
	}

	log.Println("INFO: Configuration loaded and validated.")
	return config, nil
}

// validateCardAction normalizes one gpus: entry: critical-temp default and
// limit-power sanity. Fan-speed keys are rejected at unmarshal time.
func validateCardAction(g *CardAction, idx int) error {
	prefix := fmt.Sprintf("gpus[%d] (%s)", idx, g.UUID)

	if g.CriticalTemp <= 0 {
		g.CriticalTemp = defaultCriticalTemp
		log.Printf("INFO: %s: critical-temp not set, defaulting to %d°C.", prefix, g.CriticalTemp)
	}
	if g.PowerLimitW < 0 {
		return fmt.Errorf("%s: limit-power (%d) must be an absolute number to limit to, not a negative offset", prefix, g.PowerLimitW)
	}
	return nil
}

// validateFanItem resolves one fans: entry in place: curve-ref expansion,
// source resolution and every cross-field check. After it succeeds the item
// is fully normalized (curve mode, gamma, ranges contiguity, sourceIdx).
func validateFanItem(config *Config, idx int) error {
	f := &config.Fans[idx]
	identity := 0
	if f.GPU != nil {
		identity++
	}
	if f.Hwmon != nil {
		identity++
	}
	if identity != 1 {
		return fmt.Errorf("fans[%d]: exactly one of gpu:/hwmon: is required", idx)
	}
	for _, c := range f.Channels {
		// hwmon channels are 1-based pwmN so the sysfs file numbers match
		// NVML fan indices on gpu items are 0-based
		if f.Hwmon != nil && c < 1 {
			return fmt.Errorf("fans[%d]: hwmon channels are the 1-based pwmN file numbers, must be >= 1 (got %d)", idx, c)
		}
		if f.Hwmon == nil && c < 0 {
			return fmt.Errorf("fans[%d]: channels must be >= 0 (got %d)", idx, c)
		}
	}

	prefix := fmt.Sprintf("fans[%d]", idx)
	if f.Hwmon != nil {
		prefix = fmt.Sprintf("fans[%d] (hwmon %s)", idx, *f.Hwmon)
	} else {
		prefix = fmt.Sprintf("fans[%d] (gpu %s)", idx, *f.GPU)
	}
	// hwmon items have no implicit channel set (a gpu item defaults to all fans
	// on its card); the pwm channels a header fan drives must be named.
	if f.Hwmon != nil && len(f.Channels) == 0 {
		return fmt.Errorf("%s: hwmon items require channels: (which pwmN headers to drive)", prefix)
	}

	// Source resolution: gpu items default to their own GPU's temperature.
	sourceRef := strings.TrimSpace(f.Source)
	if f.GPU != nil && sourceRef == "" {
		sourceRef = "gpu:" + strings.TrimSpace(*f.GPU)
	}
	spec, err := resolveSourceRef(sourceRef, config.Sources)
	if err != nil {
		return fmt.Errorf("%s: source: %w", prefix, err)
	}

	// min-hold-w gates on the source's power; a source that supplies none can
	// never release a hold, so asking for it is a config mistake.
	if f.MinHoldW > 0 && !spec.suppliesPower() {
		return fmt.Errorf("%s: min-hold-w is set but the source %q supplies no power (gpu: sources supply NVML board power; sysfs sources need a power: address in sources:)", prefix, sourceRef)
	}

	if f.MinHoldS < 0 {
		log.Printf("WARN: %s: min-hold-s is negative, clamping to 0 (hold disabled).", prefix)
		f.MinHoldS = 0
	}
	if f.MinHoldW < 0 {
		log.Printf("INFO: %s: min-hold-w is negative (%d); using its magnitude %d.", prefix, f.MinHoldW, -f.MinHoldW)
		f.MinHoldW = -f.MinHoldW
	}
	if f.MinFanSpeed < 0 || f.MinFanSpeed > 100 {
		log.Printf("WARN: %s: min-fan-speed (%d) is outside 0-100, clamping.", prefix, f.MinFanSpeed)
		f.MinFanSpeed = max(0, min(100, f.MinFanSpeed))
	}
	if f.FloorTemperature < 0 {
		log.Printf("WARN: %s: floor-temperature is negative, clamping to %d.", prefix, firstRangeFloorC)
		f.FloorTemperature = firstRangeFloorC
	}

	if f.CurveRef != "" {
		if len(f.TemperatureRanges) > 0 || f.Curve != "" || f.Gamma != 0 {
			return fmt.Errorf("%s: curve-ref and inline curve keys are mutually exclusive", prefix)
		}
		graph, ok := config.Curves[f.CurveRef]
		if !ok {
			return fmt.Errorf("%s: curve-ref (%q) does not name a graph in curves:", prefix, f.CurveRef)
		}
		f.TemperatureRanges = slices.Clone(graph.TemperatureRanges)
		f.Curve = graph.Curve
		f.Gamma = graph.Gamma
	}
	if err := validateCurveKeys(&f.TemperatureRanges, &f.Curve, &f.Gamma, f.FloorTemperature, prefix); err != nil {
		return err
	}

	f.sourceIdx = addSource(config, spec)
	f.resolvedSource = spec
	f.hwIdx = -1
	f.disabled = false
	return nil
}

// resolveSourceRef turns a source: string into a SourceSpec: a name from the
// sources: map, or a bare address (same grammar as parseSourceAddress).
func resolveSourceRef(ref string, sources map[string]SourceSpec) (SourceSpec, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return SourceSpec{}, fmt.Errorf("must not be empty")
	}
	if spec, ok := sources[ref]; ok {
		return spec, nil
	}
	spec, err := parseSourceAddress(ref)
	if err != nil {
		return SourceSpec{}, fmt.Errorf("%w (a name from sources: also works)", err)
	}
	return spec, nil
}

// addSource registers a spec in config.sourceList, deduplicating identical
// specs, and returns its row index. Smoothing defaults to median here so every
// consumer sees the same value.
func addSource(config *Config, spec SourceSpec) int {
	if spec.Smoothing == "" {
		spec.Smoothing = smoothingMedian
	}
	for i, existing := range config.sourceList {
		if existing == spec {
			return i
		}
	}
	config.sourceList = append(config.sourceList, spec)
	return len(config.sourceList) - 1
}

// validateCurveKeys normalizes the temp→% shape of one curve definition in
// place: curve mode, gamma, ranges contiguity and per-range sanity. Shared by
// named graphs in curves: and inline curves on fans: items. floor is the
// implicit lower bound of the first range (floor-temperature); MinTemperature
// of every range is derived here.
func validateCurveKeys(ranges *[]TemperatureRange, curve *string, gamma *float64, floor int, prefix string) error {
	switch *curve {
	case "", "step":
		*curve = "step"
	case "ramp", "scurve", "gcurve":
	default:
		return fmt.Errorf("%s: curve (%q) must be one of: step, ramp, scurve, gcurve", prefix, *curve)
	}
	if *curve == "gcurve" && !(*gamma > 0) { // (!(x > 0)) catches NaN
		*gamma = 2
	}

	if len(*ranges) == 0 {
		return fmt.Errorf("%s: temperature-ranges must not be empty", prefix)
	}
	// Ranges can't have gaps: each range starts where the previous one ends
	// and the first starts at floor. This also rejects a floor at or above
	// the first range's max: such a range could never be usable.
	for i := range *ranges {
		r := &(*ranges)[i]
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
	return nil
}

// managedByUUID maps each hardware GPU index to its entry in config.GPUs, or
// -1 when no config entry matches: those GPUs are never commanded.
func managedByUUID(configGPUs []CardAction, hardwareUUIDs []string) []int {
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
// managed GPU, and adjusts that GPU's CriticalTemp so emergency cooling can
// engage before the hardware shuts down. Unmanaged GPUs are never queried.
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

// gpuCardInfo is the per-device summary the template needs: the stable UUID
// and the controllable fan count NVML reports.
type gpuCardInfo struct {
	UUID     string
	FanCount int
}

// FanOffsetExample renders the commented-out fan-offset example for the
// template: one value per controllable fan on the card, cycling the -1/+4
// pattern. Without a known count it falls back to a generic pair.
func (g gpuCardInfo) FanOffsetExample() string {
	if g.FanCount <= 0 {
		return "[-1, 4]"
	}
	values := make([]string, g.FanCount)
	for i := range values {
		values[i] = []string{"-1", "4"}[i%2]
	}
	return "[" + strings.Join(values, ", ") + "]"
}

// collectUUIDs returns one entry per visible NVIDIA device, indexed by
// hardware index, with the UUID and controllable fan count. Devices whose
// handle or UUID cannot be read get fallback; an empty UUID never matches a
// config entry, so such devices are simply left unmanaged.
func collectUUIDs(fallback string) ([]gpuCardInfo, error) {
	count, ret := nvml.DeviceGetCount()
	if ret != nvml.SUCCESS {
		return nil, fmt.Errorf("unable to get NVIDIA device count: %v", nvml.ErrorString(ret))
	}
	cards := make([]gpuCardInfo, count)
	for i := 0; i < count; i++ {
		cards[i] = gpuCardInfo{UUID: fallback}
		device, ret := nvml.DeviceGetHandleByIndex(i)
		if ret != nvml.SUCCESS {
			log.Printf("WARN: unable to get handle for device %d: %v", i, nvml.ErrorString(ret))
			continue
		}
		if uuid, ret := device.GetUUID(); ret == nvml.SUCCESS {
			cards[i].UUID = strings.TrimSpace(uuid)
		} else {
			log.Printf("WARN: unable to read UUID for device %d: %v", i, nvml.ErrorString(ret))
		}
		if n, ret := nvml.DeviceGetNumFans(device); ret == nvml.SUCCESS {
			cards[i].FanCount = n
		}
	}
	return cards, nil
}

func initializeDevices() (count int, fanCounts []int, prevFanSpeeds [][]int, hardwareUUIDs []string, err error) {
	cards, err := collectUUIDs("")
	if err != nil {
		return 0, nil, nil, nil, err
	}
	hardwareUUIDs = make([]string, len(cards))
	for i, card := range cards {
		hardwareUUIDs[i] = card.UUID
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

// resetFansToAuto leaves every fan the daemon ever commanded to
// driver/firmware control: NVML channels get the temperature-continuous
// policy, sysfs channels get their startup enable value back.
func resetFansToAuto(config Config, s *daemonState) {
	log.Println("INFO: Resetting managed fans to automatic control...")
	for i := range config.Fans {
		if f := &config.Fans[i]; !f.disabled {
			f.releaseToDriver()
		}
	}
	log.Println("INFO: Fan reset complete.")
}

// killEscalationGrace is how long a process gets to exit on its own after
// receiving SIGTERM during emergency cooling before we escalate to SIGKILL.
const killEscalationGrace = 10 * time.Second

// sourceRuntime is the runtime state of one source row, indexed parallel to
// config.sourceList. It holds everything needed to read the source's
// temperature and (when it supplies power) its energy counter.
type sourceRuntime struct {
	dev     nvml.Device    // gpu sources: resolved NVML device; nil otherwise
	ceiling int            // plausible-temperature ceiling; <=0 means the fallback
	path    string         // sysfs sources: resolved absolute temp file; "" for gpu
	counter *sourceCounter // non-nil only when the source supplies power
}

// sourceCounter derives the average power in watts over the interval since the
// previous powerW call from one cumulative energy counter. read returns the raw
// counter; scale divides it down to joules (NVML mJ: 1000, sysfs µJ: 1e6);
// wrap is the counter's modulo (sibling max_energy_range_uj, 0 = none).
type sourceCounter struct {
	read  func() (uint64, error)
	scale float64
	wrap  uint64
	st    energyState
}

func (c *sourceCounter) powerW() (int, bool) {
	raw, err := c.read()
	if err != nil {
		dedupedLog.logf("WARN: energy counter unreadable (%v); the min-hold-w power gate is inactive until it reads again.", err)
		return 0, false
	}
	return counterPowerW(&c.st, raw, c.wrap, c.scale)
}

// daemonState is all the runtime state of the managed fleet: per-fan-row
// speed/floor/critical bookkeeping and per-source-row sampling state. It is
// sized from the runtime-resolved config by newDaemonState. Everything in it
// belongs to the monitoring loop's goroutine except nvmlMu, which the
// forced-exit cleanup path in run() also takes so no NVML call can race
// nvml.Shutdown(). Always pass it by pointer: the struct contains a mutex and
// must never be copied.
type daemonState struct {
	managedByIndex []int // hardware index -> config.GPUs index; -1 = unmanaged, never commanded
	fanCounts      []int // hardware index -> NVML fan count
	// prevFanSpeeds[fan row][channel], config space (fan-offsets excluded).
	// A -1 entry means "unknown": step-mode range inference then maps the
	// temperature straight to its range on the first cycle.
	prevFanSpeeds [][]int
	// criticalActive[fan row] records whether the previous cycle was already in
	// emergency mode, so the threshold-crossing CRITICAL message is logged on
	// entry only and again whenever the condition recovers and re-crosses.
	criticalActive []bool
	// floorAuto[fan row] records whether the fans were last left to
	// driver/firmware control (temperature below floor-temperature).
	floorAuto    []bool
	sources      []sourceRuntime      // parallel to config.sourceList
	killAttempts map[uint32]time.Time // PID -> first SIGTERM time; see killGPUProcesses
	hold         *speedHoldTracker
	nvmlMu       sync.Mutex
}

// newDaemonState sizes all per-fan-row state from the resolved config: the
// hold tracker's windows and power gates come from each fan item's min-hold-s
// / min-hold-w, and prevFanSpeeds starts at -1 (unknown) everywhere.
func newDaemonState(config Config, managedByIndex []int, fanCounts []int) *daemonState {
	rows := len(config.Fans)
	holdS := make([]int, rows)
	holdW := make([]int, rows)
	chans := make([]int, rows)
	for i, f := range config.Fans {
		holdS[i] = f.MinHoldS
		holdW[i] = f.MinHoldW
		chans[i] = f.channelCount
	}
	s := &daemonState{
		managedByIndex: managedByIndex,
		fanCounts:      fanCounts,
		prevFanSpeeds:  make([][]int, rows),
		criticalActive: make([]bool, rows),
		floorAuto:      make([]bool, rows),
		sources:        make([]sourceRuntime, len(config.sourceList)),
		killAttempts:   make(map[uint32]time.Time),
		hold:           newSpeedHoldTracker(holdS, holdW, rows, chans),
	}
	// Every speed starts -1 (unknown): step-mode range inference then maps
	// the first cycle's temperature straight to its range. run() upgrades
	// gpu-backed rows to the NVML current speeds afterwards.
	for i := range s.prevFanSpeeds {
		s.prevFanSpeeds[i] = make([]int, chans[i])
		for c := range s.prevFanSpeeds[i] {
			s.prevFanSpeeds[i][c] = -1
		}
	}
	return s
}

// uuidIndexMap maps NVML UUIDs to hardware device indices; an empty UUID never
// identifies a card, so it is never mapped.
func uuidIndexMap(hardwareUUIDs []string) map[string]int {
	idx := make(map[string]int, len(hardwareUUIDs))
	for i, uuid := range hardwareUUIDs {
		if uuid != "" {
			idx[uuid] = i
		}
	}
	return idx
}

// cardActionForUUID returns the gpus: entry for a UUID, or nil.
func cardActionForUUID(config Config, uuid string) *CardAction {
	for j := range config.GPUs {
		if config.GPUs[j].UUID == uuid {
			return &config.GPUs[j]
		}
	}
	return nil
}

// resolveFanRows resolves each fans: entry's runtime identity in place: the
// NVML hardware index and channel count for gpu sources, the sysfs directory
// and enable memo for hwmon items. Entries whose identity cannot be resolved
// (unknown UUID, missing hwmon name, unreadable source file, fanless GPU the
// item itself would drive) are disabled with a deduped warning: their channels
// are never written, so they stay in whatever state BIOS/EC left them.
func resolveFanRows(config *Config, uuidIdx map[string]int, hwmonDirs map[string]string, fanCounts []int) {
	for i := range config.Fans {
		f := &config.Fans[i]
		f.hwIdx = -1
		f.sysfsDir = ""
		f.disabled = false
		f.pwmEnableMemo = nil
		f.pwmManualSet = nil

		switch f.resolvedSource.Kind {
		case sourceGPU:
			idx, ok := uuidIdx[f.resolvedSource.GPUUUID]
			if !ok {
				dedupedLog.logf("WARN: fans[%d]: source %q matches no NVIDIA device on this system; disabling the entry (its channels are left to driver/EC control).", i, f.resolvedSource.describe())
				f.disabled = true
				continue
			}
			f.hwIdx = idx
			if f.GPU != nil {
				// A gpu item drives its own card's fans: with no controllable
				// fans on that card there is nothing to command.
				nvmlFans := 0
				if idx < len(fanCounts) {
					nvmlFans = fanCounts[idx]
				}
				if len(f.Channels) == 0 && nvmlFans == 0 {
					dedupedLog.logf("WARN: fans[%d]: GPU %d (%s) reports no controllable fans (passively cooled or unsupported); disabling the entry.", i, idx, f.resolvedSource.describe())
					f.disabled = true
					continue
				}
			}
			if len(f.Channels) > 0 {
				f.channelCount = len(f.Channels)
			} else {
				f.channelCount = fanCounts[f.hwIdx]
			}
		case sourceHwmon, sourcePath:
			path := ""
			if f.resolvedSource.Kind == sourceHwmon {
				var ok bool
				f.sysfsDir, ok = hwmonDirs[*f.Hwmon]
				if !ok {
					dedupedLog.logf("WARN: fans[%d]: hwmon %q has no directory under /sys/class/hwmon (is the driver loaded?); disabling the entry.", i, *f.Hwmon)
					f.disabled = true
					continue
				}
				path = filepath.Join(f.sysfsDir, f.resolvedSource.File)
			} else {
				path = f.resolvedSource.Path
			}
			f.channelCount = len(f.Channels)
			// Check the source reads now: an entry that cannot read its source
			// would otherwise warn every cycle and do nothing forever.
			if _, err := readIntFile(path); err != nil {
				dedupedLog.logf("WARN: fans[%d]: source %q is unreadable (%v); disabling the entry.", i, f.resolvedSource.describe(), err)
				f.disabled = true
				continue
			}
			if f.Hwmon != nil {
				// Memo the startup enable values so floor transitions and
				// shutdown can restore firmware/EC control.
				f.pwmEnableMemo = make([]int, f.channelCount)
				f.pwmManualSet = make([]bool, f.channelCount)
				for c := range f.pwmEnableMemo {
					f.pwmEnableMemo[c] = -1
					if v, err := readIntFile(filepath.Join(f.sysfsDir, fmt.Sprintf("pwm%d_enable", f.pwmFileN(c)))); err == nil {
						f.pwmEnableMemo[c] = v
					}
				}
			}
		}

		if extra := len(f.FanOffset) - f.channelCount; extra > 0 && !f.disabled {
			dedupedLog.logf("WARN: fans[%d]: fan-offset lists %d more entries than the %d channel(s) it drives; extras ignored.", i, extra, f.channelCount)
		}
	}
}

// wireSourceRuntimes fills daemonState.sources: the NVML handle and
// plausibility ceiling per gpu source row, the resolved sysfs path per sysfs
// source row, and one energy counter per power-supplying source. A gpu source
// row whose UUID matches no device keeps a nil handle (its fans were disabled
// by resolveFanRows); a counter that cannot be built now stays nil, which the
// min-hold-w gate reads as "power unknown" (holds never release on power).
func wireSourceRuntimes(config Config, s *daemonState, uuidIdx map[string]int, hwmonDirs map[string]string) {
	for row := 1; row < len(config.sourceList); row++ {
		spec := config.sourceList[row]
		var rt sourceRuntime
		switch spec.Kind {
		case sourceGPU:
			if idx, ok := uuidIdx[spec.GPUUUID]; ok {
				if dev, ret := nvml.DeviceGetHandleByIndex(idx); ret == nvml.SUCCESS {
					rt.dev = dev
				}
				// The matched card action's shutdown threshold is the natural
				// plausibility ceiling; 0 falls back to 125 in
				// plausibleTemperature.
				if card := cardActionForUUID(config, spec.GPUUUID); card != nil {
					rt.ceiling = card.ShutdownTemp
				}
			}
		case sourceHwmon:
			if dir, ok := hwmonDirs[spec.Hwmon]; ok {
				rt.path = filepath.Join(dir, spec.File)
			}
		case sourcePath:
			rt.path = spec.Path
		}
		if spec.suppliesPower() {
			rt.counter = newSourceCounter(spec, rt, hwmonDirs)
		}
		s.sources[row] = rt
	}
}

// newSourceCounter builds the energy-counter reader for one power-supplying
// source, or nil when it cannot be built: gpu sources use NVML's cumulative
// board energy (mJ); sysfs sources read a counter file (µJ) and wrap at the
// sibling max_energy_range_uj when that file exists.
func newSourceCounter(spec SourceSpec, rt sourceRuntime, hwmonDirs map[string]string) *sourceCounter {
	if spec.Kind == sourceGPU {
		if rt.dev == nil {
			dedupedLog.logf("WARN: min-hold-w on source %q is inactive: no NVML device resolved for it.", spec.describe())
			return nil
		}
		dev := rt.dev
		return &sourceCounter{
			read: func() (uint64, error) {
				e, ret := dev.GetTotalEnergyConsumption()
				if ret != nvml.SUCCESS {
					return 0, fmt.Errorf("board energy counter unavailable: %v", nvml.ErrorString(ret))
				}
				return e, nil
			},
			scale: 1000, // NVML reports cumulative board energy in mJ
		}
	}

	addr, err := parseSourceAddress(spec.Power)
	if err != nil {
		dedupedLog.logf("WARN: source %q: unparseable power: address %q (%v); min-hold-w stays inactive.", spec.describe(), spec.Power, err)
		return nil
	}
	var path, wrapPath string
	switch addr.Kind {
	case sourcePath:
		path = addr.Path
		wrapPath = filepath.Join(filepath.Dir(addr.Path), "max_energy_range_uj")
	case sourceHwmon:
		if dir, ok := hwmonDirs[addr.Hwmon]; ok {
			path = filepath.Join(dir, addr.File)
			wrapPath = filepath.Join(dir, "max_energy_range_uj")
		}
	}
	if path == "" {
		dedupedLog.logf("WARN: source %q: power: address %q resolved to nothing on this system; min-hold-w stays inactive.", spec.describe(), spec.Power)
		return nil
	}
	var wrap uint64
	if v, err := readIntFile(wrapPath); err == nil && v > 0 {
		wrap = uint64(v)
	}
	return &sourceCounter{
		read: func() (uint64, error) {
			v, err := readIntFile(path)
			if err != nil {
				return 0, err
			}
			return uint64(v), nil
		},
		scale: 1e6, // sysfs energy counters are µJ
		wrap:  wrap,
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

// energyState tracks one cumulative energy counter (NVML board energy, or a
// sysfs energy_uj file) so each cycle can derive the average power over the
// elapsed interval.
type energyState struct {
	raw   uint64
	at    time.Time
	known bool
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

// sampleAllSources samples every distinct temperature source once per cycle,
// concurrently: each source's readings are paced across the update-ms window
// (sampleReadings), then combined with the source's smoothing (median by
// default). A source whose read fails or whose samples are all implausible is
// left unsampled for this cycle; the fans following it keep their last state.
func sampleAllSources(config Config, s *daemonState) (temps []int, sampled []bool) {
	temps = make([]int, len(config.sourceList))
	sampled = make([]bool, len(config.sourceList))
	var wg sync.WaitGroup
	for row := 1; row < len(config.sourceList); row++ {
		spec := config.sourceList[row]
		rt := s.sources[row]
		var read func() (int, error)
		switch {
		case spec.Kind == sourceGPU:
			if rt.dev == nil {
				continue // unresolvable gpu source: its fans were disabled at startup
			}
			dev := rt.dev
			read = func() (int, error) {
				temp, ret := nvml.DeviceGetTemperature(dev, nvml.TEMPERATURE_GPU)
				if ret != nvml.SUCCESS {
					return 0, fmt.Errorf("GPU temperature unavailable: %v", nvml.ErrorString(ret))
				}
				return int(temp), nil
			}
		case rt.path != "":
			path := rt.path
			read = func() (int, error) {
				milli, err := readIntFile(path)
				if err != nil {
					return 0, err
				}
				return milli / 1000, nil // hwmon temperatures are milli-°C
			}
		default:
			continue
		}
		ceiling := rt.ceiling
		wg.Add(1)
		go func(row int, read func() (int, error)) {
			defer wg.Done()
			kept, err := sampleReadings(read, config.SensorSamples, config.TimeToUpdate, ceiling)
			if err != nil {
				dedupedLog.logf("WARN: source %q: %v; skipping the fans that follow it this cycle.", spec.describe(), err)
				return
			}
			if len(kept) == 0 {
				dedupedLog.logf("WARN: source %q: all %d sample(s) above the plausible ceiling were dropped as glitches.", spec.describe(), config.SensorSamples)
				return
			}
			temps[row] = combineSmoothing(kept, spec.Smoothing)
			sampled[row] = true
		}(row, read)
	}
	wg.Wait()
	return temps, sampled
}

func processDevices(config Config, s *daemonState, forceUpdate bool) {
	s.nvmlMu.Lock()
	defer s.nvmlMu.Unlock()

	temps, sampled := sampleAllSources(config, s)

	// Average power per source row for the min-hold-w gates; -1 = unknown.
	// One derivation per cycle per source, however many fans follow it.
	power := make([]int, len(config.sourceList))
	for i := range power {
		power[i] = -1
	}
	for row := 1; row < len(config.sourceList); row++ {
		if s.sources[row].counter != nil {
			if watts, known := s.sources[row].counter.powerW(); known {
				power[row] = watts
			}
		}
	}

	for i := range config.Fans {
		f := &config.Fans[i]
		if f.disabled || f.sourceIdx < 0 || !sampled[f.sourceIdx] {
			continue
		}
		temp := temps[f.sourceIdx]

		// Precedence chain: critical-temp overrides the floor's firmware
		// control, the floor overrides any configured ranges.
		card := f.cardAction(config)
		if card != nil && temp >= card.CriticalTemp {
			if !s.criticalActive[i] {
				s.criticalActive[i] = true
				log.Printf("CRITICAL: fans[%d] source %q at %d°C is at or above critical-temp (%d°C)! Activating emergency cooling.", i, f.resolvedSource.describe(), temp, card.CriticalTemp)
			}
			s.floorAuto[i] = false // manual control now owns the fans; floor tracking is stale
			for c := 0; c < f.channelCount; c++ {
				// Record the speed only on a successful write, so a channel whose
				// write keeps failing retries every cycle instead of being
				// remembered as emergency-cooled.
				if s.writeChannel(config, i, c, CriticalFanSpeed) {
					if s.prevFanSpeeds[i][c] != CriticalFanSpeed {
						dedupedLog.logf("CRITICAL: fans[%d] channel %d set to %d%% (emergency)", i, c, CriticalFanSpeed)
					}
					s.prevFanSpeeds[i][c] = CriticalFanSpeed
				}
			}
			if card.KillProcesses {
				s.killGPUProcesses(s.sources[f.sourceIdx].dev, f.hwIdx)
			} else {
				dedupedLog.logf("INFO: kill-processes is disabled; running processes on the source GPU of fans[%d] are not terminated.", i)
			}
			continue
		}
		s.criticalActive[i] = false

		if temp < f.FloorTemperature {
			// Below the configured floor the driver/firmware owns the fans;
			// the daemon only watches. The release is commanded on the
			// transition only, not every cycle.
			if !s.floorAuto[i] {
				s.floorAuto[i] = true
				dedupedLog.logf("INFO: fans[%d] at %d°C is below floor-temperature (%d°C): leaving fan(s) to driver/firmware control.", i, temp, f.FloorTemperature)
				f.releaseToDriver()
			}
			continue
		}
		if s.floorAuto[i] {
			// Back at or above the floor: resume manual control immediately, so
			// the first in-range speed is commanded even if it equals the stale
			// last manual speed.
			s.floorAuto[i] = false
			forceUpdate = true
			dedupedLog.logf("INFO: fans[%d] back at or above floor-temperature (%d°C): resuming manual fan control.", i, f.FloorTemperature)
		}

		if f.MinHoldW > 0 {
			s.hold.setPower(i, power[f.sourceIdx], power[f.sourceIdx] >= 0)
		}

		for c := 0; c < f.channelCount; c++ {
			var newFanSpeed int
			switch f.Curve {
			case "scurve":
				newFanSpeed = curveSpeedForTemperature(temp, f.TemperatureRanges)
			case "ramp":
				newFanSpeed = rampSpeedForTemperature(temp, f.TemperatureRanges)
			case "gcurve":
				newFanSpeed = gcurveSpeedForTemperature(temp, f.TemperatureRanges, f.Gamma)
			default:
				newFanSpeed = getFanSpeedForTemperature(temp, s.prevFanSpeeds[i][c], f.TemperatureRanges)
			}
			if newFanSpeed < f.MinFanSpeed {
				newFanSpeed = f.MinFanSpeed
			}
			newFanSpeed = s.hold.resolve(i, c, s.prevFanSpeeds[i][c], newFanSpeed, time.Now())
			// The offset shifts only the commanded value: prevFanSpeeds stays in
			// config space so step-mode range inference and the hold gates keep
			// seeing the configured speeds.
			commanded := newFanSpeed
			if c < len(f.FanOffset) {
				commanded = applyFanOffset(newFanSpeed, f.FanOffset[c], f.MinFanSpeed)
			}

			if forceUpdate || newFanSpeed != s.prevFanSpeeds[i][c] {
				if s.writeChannel(config, i, c, commanded) {
					log.Printf("INFO: Updated fans[%d] channel %d: Temp=%d°C, PrevSpeed=%d%%, NewSpeed=%d%%", i, c, temp, s.prevFanSpeeds[i][c], commanded)
					s.prevFanSpeeds[i][c] = newFanSpeed
				}
			}
		}
	}
}

// cardAction returns the gpus: card action matching this fan's gpu: source, or
// nil when the source isn't a GPU or no card action names it.
func (f *FanConfig) cardAction(config Config) *CardAction {
	if f.resolvedSource.Kind != sourceGPU {
		return nil
	}
	return cardActionForUUID(config, f.resolvedSource.GPUUUID)
}

// nvmlChan maps channel c to its NVML fan index: the explicit channels:
// entry when given, otherwise the identity (all fans on the card).
func (f *FanConfig) nvmlChan(c int) int {
	if len(f.Channels) > 0 {
		return f.Channels[c]
	}
	return c
}

// writeChannel commands one fan channel to speedPct: an NVML fan for gpu
// items, a sysfs pwm file for hwmon items. It is the only place a fan speed
// is ever written outside the config-space math.
func (s *daemonState) writeChannel(config Config, fanRow, channel, speedPct int) bool {
	f := &config.Fans[fanRow]
	if f.Hwmon != nil {
		if err := f.writeSysfsChannel(channel, speedPct); err != nil {
			dedupedLog.logf("ERROR: fans[%d]: unable to write pwm%d for %d%%: %v", fanRow, f.pwmFileN(channel), speedPct, err)
			return false
		}
		return true
	}
	if f.hwIdx < 0 {
		dedupedLog.logf("ERROR: fans[%d]: no NVML device for its gpu source; cannot command a fan.", fanRow)
		return false
	}
	device, ret := nvml.DeviceGetHandleByIndex(f.hwIdx)
	if ret != nvml.SUCCESS {
		dedupedLog.logf("ERROR: fans[%d]: unable to get handle for GPU %d: %v", fanRow, f.hwIdx, nvml.ErrorString(ret))
		return false
	}
	return setFanSpeed(device, f.hwIdx, f.nvmlChan(channel), speedPct)
}

// pwmFileN maps a channel dimension index to the pwmN file it drives: the
// item's channels: entry when given (1-based, matching sysfs naming),
// otherwise the identity 1, 2, 3….
func (f *FanConfig) pwmFileN(dim int) int {
	if dim < len(f.Channels) {
		return f.Channels[dim]
	}
	return dim + 1
}

// writeSysfsChannel commands one pwm channel of the hwmon device
// channel dim drives pwm{pwmFileN(dim)} and the first write flips that channel's
// pwmN_enable to manual (1)
// our config space is 0-100%, while the driver's sysfs is 0-255
func (f *FanConfig) writeSysfsChannel(channel, speedPct int) error {
	fileN := f.pwmFileN(channel)
	enablePath := filepath.Join(f.sysfsDir, fmt.Sprintf("pwm%d_enable", fileN))
	pwmPath := filepath.Join(f.sysfsDir, fmt.Sprintf("pwm%d", fileN))
	if !f.pwmManualSet[channel] {
		if err := os.WriteFile(enablePath, []byte("1\n"), 0o644); err != nil {
			return err
		}
		f.pwmManualSet[channel] = true
	}
	return os.WriteFile(pwmPath, []byte(fmt.Sprintf("%d\n", speedPct*255/100)), 0o644)
}

// releaseToDriver leaves every channel of this fan item to driver/firmware
// control: NVML channels get the temperature-continuous policy, sysfs channels
// get their startup enable value back.
func (f *FanConfig) releaseToDriver() {
	if f.Hwmon != nil {
		f.restoreSysfsEnable()
		return
	}
	if f.hwIdx < 0 {
		return
	}
	device, ret := nvml.DeviceGetHandleByIndex(f.hwIdx)
	if ret != nvml.SUCCESS {
		dedupedLog.logf("ERROR: Unable to get handle for GPU %d during fan release: %v", f.hwIdx, nvml.ErrorString(ret))
		return
	}
	for c := 0; c < f.channelCount; c++ {
		if ret := nvml.DeviceSetFanControlPolicy(device, f.nvmlChan(c), nvml.FAN_POLICY_TEMPERATURE_CONTINOUS_SW); ret != nvml.SUCCESS && ret != nvml.ERROR_NOT_SUPPORTED {
			dedupedLog.logf("ERROR: Unable to set auto fan control policy for GPU %d Fan %d: %v", f.hwIdx, f.nvmlChan(c), nvml.ErrorString(ret))
		}
	}
}

// restoreSysfsEnable puts each pwm channel's enable file back to the value it
// had at startup, undoing the manual-mode flip writeSysfsChannel made. An
// unknown or already-manual startup value means there is nothing to restore.
func (f *FanConfig) restoreSysfsEnable() {
	for c, memo := range f.pwmEnableMemo {
		if memo < 0 || memo == 1 || !f.pwmManualSet[c] {
			continue
		}
		enablePath := filepath.Join(f.sysfsDir, fmt.Sprintf("pwm%d_enable", f.pwmFileN(c)))
		if err := os.WriteFile(enablePath, []byte(fmt.Sprintf("%d\n", memo)), 0o644); err != nil {
			dedupedLog.logf("ERROR: unable to restore pwm%d_enable to %d: %v", f.pwmFileN(c), memo, err)
			continue
		}
		// The channel is back in firmware mode: clear the manual flag so the
		// next writeSysfsChannel re-flips enable to 1 when manual control
		// resumes (a pwm write in firmware mode fails with -EBUSY).
		f.pwmManualSet[c] = false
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
func previewSpeed(ranges []TemperatureRange, curve string, gamma float64, temp int) int {
	switch curve {
	case "ramp":
		return rampSpeedForTemperature(temp, ranges)
	case "scurve":
		return curveSpeedForTemperature(temp, ranges)
	case "gcurve":
		return gcurveSpeedForTemperature(temp, ranges, gamma)
	default: // step: the constant speed of whichever range contains temp
		for i, r := range ranges {
			if i == len(ranges)-1 || temp < r.MaxTemperature {
				if temp >= r.MinTemperature {
					return r.FanSpeed
				}
			}
		}
		return 0 // below floor
	}
}

// presenceMark renders an identity-match marker (UUID or hwmon presence) next
// to a preview header. Colored only when stdout is a terminal.
func presenceMark(found, tty bool, label string) string {
	symbol := "✗"
	word := " " + label + " not found"
	if found {
		symbol = "✓"
		word = " " + label + " present"
	}
	if tty {
		color := "\x1b[31m"
		if found {
			color = "\x1b[32m"
		}
		return " " + symbol + color + word + "\x1b[0m"
	}
	return " " + symbol + word
}

// stdoutIsTTY reports whether os.Stdout is a terminal (character device).
func stdoutIsTTY() bool {
	info, err := os.Stdout.Stat()
	return err == nil && (info.Mode()&os.ModeCharDevice) != 0
}

// renderCurvePreview draws the --read-config preview: for each configured GPU,
func renderCurvePreview(config Config, hardwareUUIDs []string, hwmonDirs map[string]string) string {
	var b strings.Builder
	for i := range config.Fans {
		f := &config.Fans[i]
		mode := f.Curve
		if mode == "gcurve" {
			mode = fmt.Sprintf("gcurve gamma=%g", f.Gamma)
		}
		// Identity marks only when the live identity data was readable; nil
		// (missing /sys/class/hwmon, no NVML) skips the check, same as before.
		mark := ""
		switch {
		case f.GPU != nil && hardwareUUIDs != nil:
			mark = presenceMark(slices.Contains(hardwareUUIDs, *f.GPU), stdoutIsTTY(), "uuid")
		case f.Hwmon != nil && hwmonDirs != nil:
			_, found := hwmonDirs[*f.Hwmon]
			mark = presenceMark(found, stdoutIsTTY(), "hwmon")
		}
		fmt.Fprintf(&b, "fans[%d] %s%s (curve: %s)\n", i, f.resolvedSource.describe(), mark, mode)
		if f.Curve == "step" {
			b.WriteString("  step mode: bands as configured; real switching varies within ±hysteresis\n")
		}
		if len(f.FanOffset) > 0 {
			b.WriteString("  fan-offset: preview shows the unshifted curve\n")
		}
		for temp := 0; temp < 100; temp += 4 {
			speed := previewSpeed(f.TemperatureRanges, f.Curve, f.Gamma, temp)
			if speed < f.MinFanSpeed {
				speed = f.MinFanSpeed
			}
			blocks := int(math.Round(float64(speed) * previewBarWidth / 100))
			fmt.Fprintf(&b, "%3d°C %3d%% %s\n", temp, speed, strings.Repeat("█", blocks))
		}
	}
	return b.String()
}

// readHwmonDirs returns the hwmon name→dir map for the preview's identity
// checks, or nil when /sys/class/hwmon is not present: the hwmon check is then
// skipped (warned about elsewhere) rather than failing the whole preview.
func readHwmonDirs() map[string]string {
	if _, err := os.Stat("/sys/class/hwmon"); err != nil {
		return nil
	}
	dirs, err := resolveHwmonDirs("/sys/class/hwmon")
	if err != nil {
		return nil
	}
	return dirs
}

// pwmFanDevice is one hwmon device exposing pwmN control channels and/or
// tempN_input files: what --write-config and --list-hwmon scan for.
type pwmFanDevice struct {
	Dir      string // the device's directory base name under the class path (e.g. hwmon11)
	Name     string // hwmon device name (from the device's name file); "" when nameless
	Channels []int  // sorted 1-based pwmN file numbers (channel N drives pwmN, matching sysfs)
	Temps    []int  // sorted tempN numbers of the device's tempN_input files
	TempFile string // lowest-numbered tempN_input file name, "" if none
}

// scanHwmonDevices lists every hwmonN directory under a class path (e.g.
// /sys/class/hwmon) that exposes at least one pwmN or tempN_input file, in
// directory order, nameless devices included (they are real temperature
// sources, addressable by absolute path). classPath is a parameter so tests
// can point at a fake tree.
func scanHwmonDevices(classPath string) []pwmFanDevice {
	entries, err := os.ReadDir(classPath)
	if err != nil {
		return nil
	}
	var devices []pwmFanDevice
	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name(), "hwmon") {
			continue
		}
		if dev, ok := scanHwmonPWMDevice(filepath.Join(classPath, entry.Name())); ok {
			devices = append(devices, dev)
		}
	}
	return devices
}

// findHwmonPWMDevices returns the addressable-by-name subset of
// scanHwmonDevices: named devices with pwmN channels, which is what
// --write-config seeds fans: entries from. Devices sharing a name are
// collapsed to the first: name-based sysfs addressing cannot tell them apart
// anyway (resolveHwmonDirs makes the same choice).
func findHwmonPWMDevices(classPath string) []pwmFanDevice {
	var devices []pwmFanDevice
	seen := make(map[string]bool)
	for _, dev := range scanHwmonDevices(classPath) {
		if len(dev.Channels) == 0 || dev.Name == "" || seen[dev.Name] {
			continue
		}
		seen[dev.Name] = true
		devices = append(devices, dev)
	}
	return devices
}

// scanHwmonPWMDevice reports whether one hwmon directory exposes any pwmN
// control or tempN_input file and, if so, which. Nameless devices are
// reported with an empty Name: they cannot be addressed by name, only by
// absolute path.
func scanHwmonPWMDevice(dir string) (pwmFanDevice, bool) {
	dev := pwmFanDevice{Dir: filepath.Base(dir)}
	if nameData, err := os.ReadFile(filepath.Join(dir, "name")); err == nil {
		dev.Name = strings.TrimSpace(string(nameData))
	}
	files, err := os.ReadDir(dir)
	if err != nil {
		return pwmFanDevice{}, false
	}
	for _, f := range files {
		fname := f.Name()
		// pwmN control files: bare pwm<digits> only (not pwm1_enable etc).
		// Stored as-is: channel N in config space IS pwmN.
		if rest, ok := strings.CutPrefix(fname, "pwm"); ok {
			if n, err := strconv.Atoi(rest); err == nil {
				dev.Channels = append(dev.Channels, n)
				continue
			}
		}
		// tempN_input temperature files.
		if rest, ok := strings.CutPrefix(fname, "temp"); ok {
			if base, suffix, ok := strings.Cut(rest, "_"); ok && suffix == "input" {
				if n, err := strconv.Atoi(base); err == nil {
					dev.Temps = append(dev.Temps, n)
				}
			}
		}
	}
	if len(dev.Channels) == 0 && len(dev.Temps) == 0 {
		return pwmFanDevice{}, false
	}
	slices.Sort(dev.Channels)
	slices.Sort(dev.Temps)
	if len(dev.Temps) > 0 {
		dev.TempFile = fmt.Sprintf("temp%d_input", dev.Temps[0])
	}
	return dev, true
}

// listHwmon implements the --list-hwmon mode: a read-only listing of every
// hwmon device exposing pwm channels or temperature inputs, in --list-gpus
// style.
func listHwmon() int {
	devices := scanHwmonDevices("/sys/class/hwmon")
	if len(devices) == 0 {
		fmt.Println("No hwmon devices with pwm channels or temperature inputs found.")
		return 0
	}
	fmt.Printf("Found %d hwmon device(s).\n", len(devices))
	for _, dev := range devices {
		name := dev.Name
		if name == "" {
			name = "<unnamed>"
		}
		fmt.Printf("\n%s: %s\n", dev.Dir, name)
		if len(dev.Channels) > 0 {
			chans := make([]string, len(dev.Channels))
			for i, c := range dev.Channels {
				chans[i] = strconv.Itoa(c)
			}
			fmt.Printf("  pwm channels: %s\n", strings.Join(chans, ", "))
		}
		if len(dev.Temps) > 0 {
			temps := make([]string, len(dev.Temps))
			for i, n := range dev.Temps {
				temps[i] = fmt.Sprintf("temp%d_input", n)
			}
			fmt.Printf("  temperatures: %s\n", strings.Join(temps, ", "))
		}
	}
	return 0
}

// readHardwareUUIDs returns every visible NVIDIA device's UUID, or nil when
// NVML is unavailable or no device exists: the UUID check is then skipped
// (warned about) rather than fatal, so --read-config still previews on a
// GPU-less machine.
func readHardwareUUIDs() []string {
	var uuids []string
	err := withNVML(func() error {
		var err error
		cards, err := collectUUIDs("")
		if err != nil {
			return err
		}
		uuids = make([]string, len(cards))
		for i, card := range cards {
			uuids[i] = card.UUID
		}
		return nil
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
	os.Stdout.WriteString(renderCurvePreview(config, readHardwareUUIDs(), readHwmonDirs()))
	return 0
}

const usageText = `usage: curve-commander [--list-gpus | --list-hwmon | --write-config | --read-config]

  (no flags)         run the daemon; reads config.yaml from the working directory
  --list-gpus        print each GPU's device index, name, UUID, fan count,
                     temperature, energy counter and supported power-limit
                     range, then exit.
  --list-hwmon       print every hwmon device under /sys/class/hwmon that
                     exposes pwm channels or temperature inputs, then exit.
  -w, --write-config print a fully commented template config.yaml to stdout
                     with one fans: entry per detected GPU and per pwm-
                     controlled hwmon device under /sys/class/hwmon, filled
                     in from this system; redirect it to a file, e.g. > config.yaml.
  --read-config      read a config from stdin, validate it and print a fan
                     curve preview per fans: entry; e.g. --read-config < config.yaml.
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
	case "--list-hwmon":
		return "list-hwmon"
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
const configTemplate = `# curve-commander configuration
# Generated by: curve-commander --write-config
#
# Each fans: entry below drives real hardware detected on this system: one
# per NVIDIA GPU (matched by NVML UUID) and one per pwm-controlled hwmon
# device under /sys/class/hwmon. Validate with:
#   ./curve-commander --read-config < config.yaml

# Milliseconds between temperature checks.
update-ms: 1000
# How many temperature readings to combine within each update-ms window,
# sampled evenly across it (median by default). Default is 1 (no smoothing).
sensor-samples: 1

# --- optional named sources: per-source smoothing or a power counter ---------
# Only needed for a nickname or per-source behavior; any fan's source: can
# instead be a bare address: gpu:<uuid> | <hwmon-name>:<filename> | /abs/path
# sources:
#   cpu:
#     hwmon: k10temp               # device name: contents of /sys/class/hwmon/hwmon*/name (--list-hwmon shows name→dir)
#     file: temp1_input            # temperature file in that device's dir
#     # smoothing: median          # mean or median (default median)
#     # power: /sys/class/powercap/intel-rapl/intel-rapl:0/energy_uj
#                                 # cumulative energy counter gating min-hold-w

# --- optional named curve graphs: the temp→% shape shared by many fans ------
# curves:
#   quiet:
#     temperature-ranges:
#       - max: 40
#         fan: 30
#       - max: 60
#         fan: 40
#       - max: 80
#         fan: 70
#       - max: 100
#         fan: 100
#     curve: scurve

# --- optional card-level actions: behaviors that are not fan speed ----------
# Keyed by NVML UUID; curve keys under gpus: are a validation error (they
# belong on fans: items).
# gpus:
#   - uuid: GPU-...
#     # At or above this temperature the fans following this GPU go to 100%.
#     # Clamped below the hardware shutdown threshold when NVML reports one.
#     critical-temp: 88
#     # Terminate all compute and graphics processes during emergency cooling.
#     kill-processes: false
#     # Power limit in watts; 0 leaves the card's limit untouched.
#     limit-power: 0

# Fans: one uniform item type. The gpu: entries drive all of one GPU's fans
# and follow that card's temperature. An hwmon: item additionally requires
# channels: (1-based pwmN file numbers: channel N drives pwmN) and a source:
fans:
{{range .UUIDs}}  - gpu: {{.UUID}}
    # Lowest temperature the daemon manages. Fans are left to driver/firmware
    # control below this. Default 0 (disabled): NVML can't report sub-zero.
    floor-temperature: 0
    # How fan speed maps across the ranges:
    # step    constant per range, only mode where hysteresis applies;
    #         fan is the speed for temps below max
    # ramp    straight lines between control points
    # scurve  smoothstep S-curve through the control points
    # gcurve  power curve frac^gamma through the control points;
    #         in these three modes fan is the speed AT max
    curve: step
    # gcurve exponent only; <1 front-loads speed, >1 back-loads it.
    # Default 2; 1 is identical to ramp.
    gamma: 2
    # Ordered ranges mapping temperature to fan speed. No gaps; each starts
    # where the previous one ends, the first at floor-temperature. The last
    # range is unbounded above. In eased modes each range is a control point
    # (max, fan) the curve passes through; step treats fan as the band value
    # for temps below max.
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
    # Lowest fan speed % the daemon will ever set, in any mode. Many GPUs have
    # a stall point below which the fans do not spin at all. Default 0.
    min-fan-speed: 0
    # Optional per-channel speed offsets in +/- %, one value per controllable
    # fan on this card (NVML reports {{.FanCount}}); the min-fan-speed floor is
    # re-imposed after the offset.
    # fan-offset: {{.FanOffsetExample}}
    # Seconds a raised speed is held before the daemon may lower it again;
    # increases always apply. Default 0.
    min-hold-s: 0
    # Minimum source-power drop, in watts, from the level at the last raise
    # that must be observed before a decrease is allowed. Stable power holds
    # the raised speed indefinitely. Needs a power-supplying source (gpu: and
    # power: sources are). Default 0.
    min-hold-w: 0
{{end}}{{range .HwmonFans}}  # pwm-controlled hwmon device detected: {{.Name}} at /sys/class/hwmon/{{.Dir}} (pwm channels {{range $i, $c := .Channels}}{{if $i}}, {{end}}{{$c}}{{end}}).
  - hwmon: {{.Name}}
    channels: [{{range $i, $c := .Channels}}{{if $i}}, {{end}}{{$c}}{{end}}]
{{if .TempFile}}    source: {{.Name}}:{{.TempFile}}
{{else}}    # No tempN_input file found for {{.Name}}; the guessed source below
    # will not resolve at startup (its fans get disabled with a warning)
    # point it at a real temperature source, e.g. another device's temp
    # or a gpu:<uuid>.
    source: {{.Name}}:temp1_input
{{end}}    # Curve keys here are a conservative starting point; tune the ranges,
    # curve, hysteresis, min-fan-speed etc. per the full docs on a gpu: entry.
    temperature-ranges:
      - max: 40
        fan: 30
        hysteresis: 3
      - max: 60
        fan: 40
        hysteresis: 3
      - max: 80
        fan: 70
        hysteresis: 3
      - max: 100
        fan: 100
        hysteresis: 3
    curve: step
    min-fan-speed: 0
{{end}}`

// configTemplateData is what configTemplate is executed with.
type configTemplateData struct {
	UUIDs     []gpuCardInfo
	HwmonFans []pwmFanDevice
}

// configTemplateTmpl is the parsed configTemplate. Parse errors are a
// programmer bug, caught by the template round-trip test, not a runtime condition.
var configTemplateTmpl = template.Must(template.New("config").Parse(configTemplate))

// renderConfigTemplate fills configTemplate with the given GPU cards and
// pwm-controlled hwmon devices, one fans: entry each.
func renderConfigTemplate(cards []gpuCardInfo, hwmonFans []pwmFanDevice) string {
	var b strings.Builder
	// Execute on a strings.Builder cannot fail after a successful Parse.
	_ = configTemplateTmpl.Execute(&b, configTemplateData{UUIDs: cards, HwmonFans: hwmonFans})
	return b.String()
}

// writeConfigTemplate implements the -w/--write-config mode: prints a fully
// commented template config.yaml to stdout, with one entry per detected GPU
// and per pwm-controlled hwmon device
func writeConfigTemplate() int {
	var cards []gpuCardInfo
	err := withNVML(func() error {
		var err error
		cards, err = collectUUIDs("GPU-UNREADABLE")
		return err
	})
	if err != nil {
		log.Printf("WARN: %v; generating template without GPU entries.", err)
		cards = nil
	}
	hwmonFans := findHwmonPWMDevices("/sys/class/hwmon")
	if len(cards) == 0 && len(hwmonFans) == 0 {
		log.Printf("FATAL: nothing manageable found: no NVIDIA devices and no pwm-controlled hwmon device under /sys/class/hwmon.")
		return 1
	}

	os.Stdout.WriteString(renderConfigTemplate(cards, hwmonFans))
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
	case "list-hwmon":
		return listHwmon()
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

	// NVML is touched only when the config actually names GPUs: a hwmon-only
	// config runs fine without a driver at all.
	needNVML := len(config.GPUs) > 0
	needHwmon := false
	for _, spec := range config.sourceList {
		if spec.Kind == sourceGPU {
			needNVML = true
		}
	}
	for _, f := range config.Fans {
		if f.Hwmon != nil {
			needHwmon = true
		}
	}

	var nvmlCleanup = func() {}
	var fanCounts []int
	var prevFanSpeeds [][]int
	var hardwareUUIDs []string
	if needNVML {
		var cleanup func()
		cleanup, err = initializeNVML()
		if err != nil {
			log.Printf("FATAL: %v", err)
			return 1
		}
		nvmlCleanup = cleanup
		defer nvmlCleanup()

		_, fanCounts, prevFanSpeeds, hardwareUUIDs, err = initializeDevices()
		if err != nil {
			log.Printf("FATAL: %v", err)
			return 1
		}
	}
	managedByIndex := managedByUUID(config.GPUs, hardwareUUIDs)
	for i, j := range managedByIndex {
		if j >= 0 && hardwareUUIDs[i] != "" {
			log.Printf("INFO: GPU %d (%s) is managed as gpus[%d] in the config.", i, hardwareUUIDs[i], j)
		}
	}
	var hwmonDirs map[string]string
	if needHwmon {
		hwmonDirs, err = resolveHwmonDirs("/sys/class/hwmon")
		if err != nil {
			log.Printf("FATAL: %v", err)
			return 1
		}
	}

	// Resolve each fans: entry's runtime identity; unresolvable entries are
	// disabled with a warning, never fatal on their own.
	uuidIdx := uuidIndexMap(hardwareUUIDs)
	resolveFanRows(&config, uuidIdx, hwmonDirs, fanCounts)

	state := newDaemonState(config, managedByIndex, fanCounts)
	// Reconcile first: it fills in ShutdownTemp, which wireSourceRuntimes
	// copies as the gpu sources' plausibility ceiling.
	reconcileCriticalTemp(&config, state)
	wireSourceRuntimes(config, state, uuidIdx, hwmonDirs)

	// Upgrade gpu-backed rows to the NVML current speeds so step-mode range
	// inference and the hold gates start from reality, not from -1.
	for i := range config.Fans {
		f := &config.Fans[i]
		if f.disabled || f.hwIdx < 0 || f.hwIdx >= len(prevFanSpeeds) {
			continue
		}
		for c := range state.prevFanSpeeds[i] {
			if nvmlIdx := f.nvmlChan(c); nvmlIdx >= 0 && nvmlIdx < len(prevFanSpeeds[f.hwIdx]) {
				state.prevFanSpeeds[i][c] = prevFanSpeeds[f.hwIdx][nvmlIdx]
			}
		}
	}

	applyPowerLimit(config, state)

	for i := range config.Fans {
		f := &config.Fans[i]
		if f.disabled {
			continue
		}
		if f.MinHoldS > 0 {
			dedupedLog.logf("INFO: fans[%d]: speed decreases are held for at least %d second(s) after each raise.", i, f.MinHoldS)
		}
		if f.MinHoldW > 0 {
			dedupedLog.logf("INFO: fans[%d]: speed decreases also require source power to drop at least %d W from the last raise.", i, f.MinHoldW)
		}
	}

	// Fatal only when nothing at all is manageable: no enabled fan entry and no
	// matched card action.
	enabledFans := 0
	for _, f := range config.Fans {
		if !f.disabled {
			enabledFans++
		}
	}
	matchedCards := 0
	for _, j := range state.managedByIndex {
		if j >= 0 {
			matchedCards++
		}
	}
	if enabledFans == 0 && matchedCards == 0 {
		log.Printf("FATAL: nothing is manageable: every fans: entry is disabled and no gpus: card action matches a device on this system; refusing to run.")
		return 1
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
		resetFansToAuto(config, state)
		nvmlCleanup()
		os.Exit(1)
	}()

	runMonitoringLoop(config, state, stopChan)

	// Note: power limits are intentionally NOT reset on shutdown.
	resetFansToAuto(config, state)

	log.Println("INFO: Graceful shutdown complete.")
	return 0
}

func main() {
	os.Exit(run())
}
