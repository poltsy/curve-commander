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
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"text/template"
	"time"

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
	TimeToUpdate int `yaml:"update-ms" json:"update-ms"`
	// SensorSamples is how many temperature readings are averaged within one
	// update-ms window. 0/unset means 1, no smoothing.
	SensorSamples int `yaml:"sensor-samples" json:"sensor-samples"`
	// Sources is the optional named-source map: only needed for per-source
	// behavior (smoothing) or a nickname.
	Sources map[string]SourceSpec `yaml:"sources" json:"sources"`
	// Curves has the optional named curve graphs: the temp→% shape can be shared
	// by many fans. Resolved into the referencing fan at validation time.
	Curves map[string]CurveGraph `yaml:"curves" json:"curves"`
	// GPUs has card-level actions only (critical-temp, kill-processes,
	// limit-power).
	GPUs []CardAction `yaml:"gpus" json:"gpus"`
	// Fans is the flat fan list: either gpu: or hwmon: which physical fan(s) it drives.
	Fans []FanConfig `yaml:"fans" json:"fans"`

	// sourceList is the resolved, deduplicated list of distinct temperature
	// sources every input references by index (fanInput.sourceIdx). Built
	// by validateConfig; row 0 exists even for a fans-only config so indices
	// are never ambiguous.
	sourceList []SourceSpec
}

// CardAction holds the card-level actions for one NVIDIA GPU, Identified by NVML UUID
type CardAction struct {
	UUID string `yaml:"uuid" json:"uuid"`
	// CriticalTemp: at or above this temperature the fans that follow this
	// GPU go to 100%. reconcileCriticalTemp adjusts this at startup when the
	// hardware reports thermal thresholds.
	CriticalTemp int `yaml:"critical-temp" json:"critical-temp"`
	// ShutdownTemp is the lowest hardware shutdown threshold NVML reported for
	// this GPU (0 = unsupported), a temperature reading above it is rejected
	// as a glitch. Set by reconcileCriticalTemp at startup.
	ShutdownTemp int `yaml:"-" json:"-"`
	// KillProcesses opts into terminating GPU processes during emergency
	// cooling. Off by default: killing processes can take down a desktop
	// session, so it must be asked for explicitly.
	KillProcesses bool `yaml:"kill-processes" json:"kill-processes"`
	// PowerLimitW is the power limit in watts (NVML APIs take milliwatts);
	// 0 (default) leaves the card's power limit untouched.
	PowerLimitW int `yaml:"limit-power" json:"limit-power"`
}

// CurveGraph is a named temp→% shape: the temperature ranges plus the curve
// mode and gamma. Referenced by fans via curve-ref; resolved into the fan at
// validation time
type CurveGraph struct {
	TemperatureRanges []TemperatureRange `yaml:"temperature-ranges" json:"temperature-ranges"`
	// Curve: step (default), ramp, scurve or gcurve.
	Curve string `yaml:"curve" json:"curve"`
	// Gamma is the exponent for "gcurve" only: < 1 front-loads speed (fans
	// respond early), > 1 back-loads it (quiet until near the top). <= 0 means
	// the default of 2. Ignored unless curve is "gcurve".
	Gamma float64 `yaml:"gamma" json:"gamma"`
}

// fanInput is one temperature input of a fan item: a source plus the curve
// that turns that source's temperature into a demanded fan speed. A fan item
// drives its channels at the max of its inputs' demanded speeds, so case fans
// can react to whichever of CPU or GPU is hotter. The single-input form is
// written flat on the FanConfig and folded into Inputs at validation time,
// so after validation Inputs is the only place these live.
type fanInput struct {
	// Source is a name from sources: or a bare address string:
	// gpu:<uuid> | <hwmon-name>[@<device>]:tempN_input
	Source string `yaml:"source" json:"source"`
	// CurveRef names a graph in curves: resolved into the inline curve keys
	// at validation time. Mutually exclusive with inline curve keys.
	CurveRef string `yaml:"curve-ref" json:"curve-ref"`
	// Curve keys: the resolved temp→% shape of this input.
	TemperatureRanges []TemperatureRange `yaml:"temperature-ranges" json:"temperature-ranges"`
	Curve             string             `yaml:"curve" json:"curve"`
	Gamma             float64            `yaml:"gamma" json:"gamma"`
	// FloorTemperature is the lowest temperature this input manages. Only when
	// every sampled input is below its floor do the fans go to driver control.
	FloorTemperature int `yaml:"floor-temperature" json:"floor-temperature"`
	// MinHoldW is the minimum drop, in watts, from the level at the last fan-
	// speed raise this input caused that must be observed before a decrease is
	// allowed. The power comes from this input's source: NVML board power for
	// gpu: sources, the sysfs counter at the source's power: address otherwise.
	MinHoldW int `yaml:"min-hold-w" json:"min-hold-w"`
	// Runtime state below is set during validation/resolution and mutated
	// while monitoring; never read from YAML.
	sourceIdx int        `yaml:"-" json:"-"` // index into config.sourceList
	resolved  SourceSpec `yaml:"-" json:"-"`
	hwIdx     int        `yaml:"-" json:"-"` // NVML device index of a gpu: source; -1 = unresolved
	disabled  bool       `yaml:"-" json:"-"` // source unresolvable/unreadable: contributes nothing
	// powerAtRaise is the W-gate state: source power in watts recorded when
	// this input last raised the fan with a known power reading; 0 = never.
	powerAtRaise int `yaml:"-" json:"-"`
}

// cardAction returns the gpus: card action matching this input's gpu: source,
// or nil when the source isn't a GPU or no card action names it.
func (in *fanInput) cardAction(config Config) *CardAction {
	if in.resolved.Kind != sourceGPU {
		return nil
	}
	return cardActionForUUID(config, in.resolved.GPUUUID)
}

// demand maps this input's sampled temperature to the fan speed it demands:
// curve evaluation, the item's min-fan-speed floor, then this input's min-hold-w
// power gate. prevSpeed is the fan's last commanded speed (step mode uses it
// for hysteresis inference); curPower (-1 = unknown) arms the W gate.
func (in *fanInput) demand(prevSpeed, temp, minFanSpeed, curPower int) int {
	var speed int
	switch in.Curve {
	case "scurve":
		speed = curveSpeedForTemperature(temp, in.TemperatureRanges)
	case "ramp":
		speed = rampSpeedForTemperature(temp, in.TemperatureRanges)
	case "gcurve":
		speed = gcurveSpeedForTemperature(temp, in.TemperatureRanges, in.Gamma)
	default:
		speed = getFanSpeedForTemperature(temp, prevSpeed, in.TemperatureRanges)
	}
	if speed < minFanSpeed {
		speed = minFanSpeed
	}
	return in.gateW(prevSpeed, speed, curPower)
}

// gateW applies this input's min-hold-w power gate: a raise records the
// current power as the level that needed it; a decrease is held at prevSpeed
// while the source power stays within MinHoldW watts of that level.
// MinHoldW 0 never gates
func (in *fanInput) gateW(prevSpeed, proposed, curPower int) int {
	if in.MinHoldW <= 0 {
		return proposed
	}
	if proposed > prevSpeed {
		if curPower >= 0 {
			in.powerAtRaise = curPower
		}
		return proposed
	}
	if in.powerAtRaise > 0 && curPower >= 0 && in.powerAtRaise-curPower < in.MinHoldW {
		return prevSpeed
	}
	return proposed
}

// FanConfig is one fan item: exactly one of gpu:/hwmon: says which physical
// fan(s) it drives; Inputs holds its temperature sources (one, written flat
// on the item, or several, written as an inputs: list). The channels run at
// the max of the inputs' demanded speeds.
type FanConfig struct {
	// GPU is the NVML UUID of the card whose fans this item drives; nil for
	// hwmon items. Hwmon and GPU are mutually exclusive.
	GPU *string `yaml:"gpu" json:"gpu"`
	// Hwmon is the hwmon device name (e.g. it8686_80060607) whose pwmN
	// channels this item drives; nil for GPU items.
	Hwmon *string `yaml:"hwmon" json:"hwmon"`
	// Name is an optional human label for the logs: when set, log lines
	// identifying this item say <name> instead of the positional fans[i]
	// tag. Purely cosmetic: duplicates and empties are fine.
	Name string `yaml:"name" json:"name"`
	// Channels selects the physical channels: NVML fan indices on GPU items
	// (nil = all fans on the card; NVML indices are 0-based), 1-based pwmN
	// file numbers on hwmon items. required; channel N drives pwmN, matching
	// sysfs naming.
	Channels []int `yaml:"channels" json:"channels"`
	// Flat sugar for the single-input form: source:, curve-ref:, curve keys,
	// floor-temperature: and min-hold-w:. Validation folds them into the one
	// Inputs entry and zeroes them, so Inputs is the single source of truth.
	Source            string             `yaml:"source" json:"source"`
	CurveRef          string             `yaml:"curve-ref" json:"curve-ref"`
	TemperatureRanges []TemperatureRange `yaml:"temperature-ranges" json:"temperature-ranges"`
	Curve             string             `yaml:"curve" json:"curve"`
	Gamma             float64            `yaml:"gamma" json:"gamma"`
	FloorTemperature  int                `yaml:"floor-temperature" json:"floor-temperature"`
	MinHoldW          int                `yaml:"min-hold-w" json:"min-hold-w"`
	// Inputs holds every temperature input of this fan: one entry for the flat
	// form (folded in at validation), or one per inputs: entry when mixing. The
	// channels run at the max of the inputs' demanded speeds.
	Inputs []fanInput `yaml:"inputs" json:"inputs"`
	// MinFanSpeed is the lowest fan speed % the daemon commands for any
	// channel of this item. Many fans have a stall point below which the fan
	// stops.
	MinFanSpeed int `yaml:"min-fan-speed" json:"min-fan-speed"`
	// FanOffset optionally shifts the commanded speed of each channel by a
	// fixed percentage, applied after curve evaluation with the min-fan-speed
	// floor re-imposed. Extra entries are ignored, missing = 0.
	FanOffset []int `yaml:"fan-offset" json:"fan-offset"`
	MinHoldS  int   `yaml:"min-hold-s" json:"min-hold-s"`
	// Runtime fields below are startup-resolved; disabled items are never
	// written. hwIdx is the NVML index of the item's gpu identity (which card's
	// fans are driven), independent of where the inputs read temperature from.
	hwIdx        int  `yaml:"-" json:"-"`
	channelCount int  `yaml:"-" json:"-"`
	disabled     bool `yaml:"-" json:"-"`
	// hwmonDir is the resolved hwmon device directory base name (hwmonN) for
	// hwmon items; "" otherwise. The agent turns it plus a channel number into
	// the sysfs path; the daemon never builds one.
	hwmonDir string `yaml:"-" json:"-"`
	// pwmEnableMemo tracks the sysfs manual-mode bookkeeping per channel: the
	// value read from pwmN_enable before the first write (so shutdown can
	// restore it) and whether enable=1 has been written yet. Index-aligned
	// with Channels; nil for GPU items.
	pwmEnableMemo []int  `yaml:"-" json:"-"`
	pwmManualSet  []bool `yaml:"-" json:"-"`
}

// sourceKind says how a temperature source is addressed.
type sourceKind int

const (
	sourceGPU   sourceKind = iota // NVML board temperature, keyed by UUID
	sourceHwmon                   // <hwmon-name>[@<device>]:tempN_input under /sys/class/hwmon
)

const (
	smoothingMean   = "mean"
	smoothingMedian = "median"
)

// SourceSpec addresses one temperature source. The YAML form is either a
// scalar address string: gpu:<uuid> | <hwmon-name>[@<device>]:tempN_input
// or a map with hwmon/file/smoothing/power, smoothing applies to the per-source
// sample combine, power names an optional powercap:<domain> address for min-hold-w
type SourceSpec struct {
	Kind      sourceKind `yaml:"-" json:"kind"`
	GPUUUID   string     `yaml:"-" json:"gpu-uuid"`
	Hwmon     string     `yaml:"-" json:"hwmon"`
	File      string     `yaml:"-" json:"file"`
	Smoothing string     `yaml:"smoothing" json:"smoothing"`
	Power     string     `yaml:"power" json:"power"`
}

// describe is a short label for the source, used in log messages.
func (s SourceSpec) describe() string {
	switch s.Kind {
	case sourceGPU:
		return "gpu:" + s.GPUUUID
	default:
		return s.Hwmon + ":" + s.File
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
// gpu:<uuid> | <hwmon-name>[@<device>]:tempN_input
// unqualified bare filename has no context to resolve against and is rejected
// the optional @<device> discriminator picks one instance when several hwmon
// chips share the same name. The file part may also be a driver-published
// temp label (tempN_label content); resolveFanInput resolves it to its input
// number when the label names exactly one input.
func parseSourceAddress(ref string) (SourceSpec, error) {
	ref = strings.TrimSpace(ref)
	if strings.HasPrefix(ref, "gpu:") {
		uuid := strings.TrimSpace(strings.TrimPrefix(ref, "gpu:"))
		if uuid == "" {
			return SourceSpec{}, fmt.Errorf("gpu: source has an empty UUID (%q)", ref)
		}
		return SourceSpec{Kind: sourceGPU, GPUUUID: uuid}, nil
	}
	if strings.HasPrefix(ref, "powercap:") {
		return SourceSpec{}, fmt.Errorf("powercap: addresses belong in a power: field, not a temperature source (%q)", ref)
	}
	if strings.Contains(ref, "/") {
		return SourceSpec{}, fmt.Errorf("cannot resolve %q: absolute paths are gone; use gpu:<uuid> or <hwmon-name>[@<device>]:tempN_input", ref)
	}
	// Only the last colon separates the hwmon key from the file part: the
	// key's optional @<device> discriminator can be a PCI address that
	// itself contains colons (0000:00:18.3).
	// A key that names no real device is not a parse error: row resolution
	// warns and disables it like any unknown hwmon.
	if before, after, found := strings.CutLast(ref, ":"); found && before != "" && after != "" {
		return SourceSpec{Kind: sourceHwmon, Hwmon: before, File: after}, nil
	}
	return SourceSpec{}, fmt.Errorf("cannot resolve %q: expected gpu:<uuid> or <hwmon-name>[@<device>]:tempN_input", ref)
}

// tempInputN parses a hwmon temperature file name (temp1_input) into its
// input number: the agent's hwmon-temp op takes the number, never a file name.
func tempInputN(file string) (int, bool) {
	rest, ok := strings.CutPrefix(file, "temp")
	if !ok {
		return 0, false
	}
	num, ok := strings.CutSuffix(rest, "_input")
	if !ok {
		return 0, false
	}
	n, err := strconv.Atoi(num)
	if err != nil || n < 1 {
		return 0, false
	}
	return n, true
}

// agentInt runs one agent op and parses its integer answer: every hwmon and
// powercap numeric read has that shape.
func agentInt(op string, args ...string) (int, error) {
	text, err := agent.do(op, args...)
	if err != nil {
		return 0, err
	}
	value, err := strconv.Atoi(strings.TrimSpace(text))
	if err != nil {
		return 0, fmt.Errorf("%s %s: %q is not an integer: %w", op, strings.Join(args, " "), text, err)
	}
	return value, nil
}

// resolveHwmonDirs maps hwmon device names to their sysfs location using the
// agent's /sys/class/hwmon scan. Duplicate name resolves to the first directory,
// and is warned about only when the config references that name. Each named
// device whose sysfs dir has a device symlink also gets a "name@device" key,
// identifying same-name instances by bus address. It also returns each device's
// temp labels (tempN number → tempN_label content) under the same keys.
func resolveHwmonDirs(used map[string]bool) (map[string]string, map[string]map[int]string, error) {
	payload, err := agent.do("scan-hwmon")
	if err != nil {
		// A missing or unreadable class path is not fatal: the scan simply found no devices
		dedupedLog.logf("WARN: agent hwmon scan failed: %v", err)
		return make(map[string]string), make(map[string]map[int]string), nil
	}
	dirs := make(map[string]string)
	labels := make(map[string]map[int]string)
	for _, devText := range strings.Split(payload, ";") {
		if devText == "" {
			continue
		}
		// Tab-separated fields: the device field can be a PCI ID with colons.
		fields := strings.Split(devText, "\t")
		if len(fields) < 6 || len(fields) > 7 {
			dedupedLog.logf("WARN: malformed scan-hwmon entry %q; skipping.", devText)
			continue
		}
		name, dev := fields[1], fields[2]
		if name == "" {
			continue
		}
		// The map value is the device's directory base name (hwmonN): the
		// agent turns it plus a channel number into the sysfs path.
		dir := fields[0]
		var devLabels map[int]string
		if len(fields) == 7 {
			devLabels = parseTempLabels(fields[6])
		}
		if dev != "" && dev != "." {
			dirs[name+"@"+dev] = dir
			if len(devLabels) > 0 {
				labels[name+"@"+dev] = devLabels
			}
		}
		if _, dup := dirs[name]; dup {
			if used[name] {
				dedupedLog.logf("WARN: duplicate hwmon name %q (%s); use <name>@<device>.", name, dir)
			}
			continue
		}
		dirs[name] = dir
		if len(devLabels) > 0 {
			labels[name] = devLabels
		}
	}
	return dirs, labels, nil
}

// hwmonNamesInConfig returns the set of hwmon keys the config references (fan
// targets and hwmon source addresses), so sysfs scanning only warns about
// duplicates that can actually affect the config.
func hwmonNamesInConfig(config Config) map[string]bool {
	used := make(map[string]bool)
	for _, f := range config.Fans {
		if f.Hwmon != nil {
			used[*f.Hwmon] = true
		}
	}
	for _, spec := range config.sourceList {
		if spec.Kind == sourceHwmon && spec.Hwmon != "" {
			used[spec.Hwmon] = true
		}
	}
	return used
}

// sampleReadings reads temperatures samples times, spaced evenly across the
// window, dropping readings above the plausible ceiling before combining: a
// glitched sample cannot poison the window. A read error fails the whole
// sample set (the source is skipped for this cycle). 1 sample is a single
// read with no sleep.
func sampleReadings(read func() (int, error), samples, windowMs, ceiling int) ([]int, error) {
	gap := samplingGap(windowMs, samples)
	kept := make([]int, 0, samples)
	for n := range samples {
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
	MinTemperature int `yaml:"-" json:"min-temperature"`
	MaxTemperature int `yaml:"max" json:"max"`
	FanSpeed       int `yaml:"fan" json:"fan"`
	Hysteresis     int `yaml:"hysteresis" json:"hysteresis"`
	// HysteresisUp/HysteresisDown optionally override Hysteresis per
	// direction. A nil pointer means "unset" and falls back to Hysteresis;
	// an explicit value (including 0) is honored, so one direction can switch
	// immediately even while the other keeps a deadband.
	HysteresisUp   *int `yaml:"hysteresis-up" json:"hysteresis-up"`
	HysteresisDown *int `yaml:"hysteresis-down" json:"hysteresis-down"`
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
	for i := range len(ranges) - 1 {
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
	speed = max(0, min(100, speed+offset))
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
		clear(d.seen)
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
	// Cross-checks between a gpu input's ranges and the card action governing
	// its source: degenerate configs that span the gpus:/fans: split.
	for i := range config.Fans {
		f := &config.Fans[i]
		for j := range f.Inputs {
			in := &f.Inputs[j]
			ca := in.cardAction(config)
			if ca == nil {
				continue
			}
			iprefix := inputPrefix(f.label(i), j, len(f.Inputs))
			// Degenerate-but-valid, warned about rather than rejected: step mode
			// only. There, critical-temp at or below the first range's max makes
			// later ranges unreachable; in eased modes speed is a pure function of
			// temperature, so every range stays reachable and critical merely caps
			// the top. (Ranges are known non-empty: validateFanInput passed.)
			if in.Curve == "step" && ca.CriticalTemp <= in.TemperatureRanges[0].MaxTemperature {
				log.Printf("WARN: %s: critical-temp (%d°C) is at or below the first range's max (%d°C): later ranges are unreachable.", iprefix, ca.CriticalTemp, in.TemperatureRanges[0].MaxTemperature)
			}
			if in.FloorTemperature >= ca.CriticalTemp {
				return config, fmt.Errorf("%s: floor-temperature (%d°C) must be below critical-temp (%d°C) of the card action governing its source", iprefix, in.FloorTemperature, ca.CriticalTemp)
			}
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

// inputPrefix labels errors from a fan item's inputs: the bare fan prefix for
// the single-input form, an inputs[%d] suffix when the item mixes several sources.
func inputPrefix(base string, j, n int) string {
	if n > 1 {
		return fmt.Sprintf("%s inputs[%d]", base, j)
	}
	return base
}

// validateFanItem resolves one fans: entry in place: curve-ref expansion,
// source resolution and every cross-field check. After it succeeds the item
// is fully normalized (curve mode, gamma, ranges contiguity, sourceIdx) and
// the flat source/curve sugar has been folded into Inputs as the single place
// those exist from here on.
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
		return fmt.Errorf("%s: exactly one of gpu:/hwmon: is required", f.label(idx))
	}
	for _, c := range f.Channels {
		// hwmon channels are 1-based pwmN so the sysfs file numbers match
		// NVML fan indices on gpu items are 0-based
		if f.Hwmon != nil && c < 1 {
			return fmt.Errorf("%s: hwmon channels are the 1-based pwmN file numbers, must be >= 1 (got %d)", f.label(idx), c)
		}
		if f.Hwmon == nil && c < 0 {
			return fmt.Errorf("%s: channels must be >= 0 (got %d)", f.label(idx), c)
		}
	}

	// f.label already carries the optional name:, so validation errors
	// name the fan the user configured.
	prefix := f.label(idx)
	if f.Hwmon != nil {
		prefix = fmt.Sprintf("%s (hwmon %s)", prefix, *f.Hwmon)
	} else {
		prefix = fmt.Sprintf("%s (gpu %s)", prefix, *f.GPU)
	}
	// hwmon items have no implicit channel set (a gpu item defaults to all fans
	// on its card); the pwm channels a header fan drives must be named.
	if f.Hwmon != nil && len(f.Channels) == 0 {
		return fmt.Errorf("%s: hwmon items require channels: (which pwmN headers to drive)", prefix)
	}

	// The mixing form has its source and curve keys on each inputs: entry;
	// the flat sugar form must not mix the two shapes.
	if len(f.Inputs) > 0 {
		if f.Source != "" || f.CurveRef != "" || len(f.TemperatureRanges) > 0 || f.Curve != "" || f.Gamma != 0 || f.FloorTemperature != 0 || f.MinHoldW != 0 {
			return fmt.Errorf("%s: with inputs: the flat source/curve keys (source:, curve-ref:, temperature-ranges:, curve:, gamma:, floor-temperature:, min-hold-w:) belong on each inputs: entry, not on the fan", prefix)
		}
	} else {
		// Fold the flat form into the one-input mixing form so every later path
		// sees a single shape.
		f.Inputs = []fanInput{{
			Source:            f.Source,
			CurveRef:          f.CurveRef,
			TemperatureRanges: f.TemperatureRanges,
			Curve:             f.Curve,
			Gamma:             f.Gamma,
			FloorTemperature:  f.FloorTemperature,
			MinHoldW:          f.MinHoldW,
		}}
		f.Source, f.CurveRef, f.TemperatureRanges, f.Curve, f.Gamma, f.FloorTemperature, f.MinHoldW = "", "", nil, "", 0, 0, 0
	}

	for j := range f.Inputs {
		if err := validateFanInput(config, f, prefix, j); err != nil {
			return err
		}
	}

	if f.MinHoldS < 0 {
		log.Printf("WARN: %s: min-hold-s is negative, clamping to 0 (hold disabled).", prefix)
		f.MinHoldS = 0
	}
	if f.MinFanSpeed < 0 || f.MinFanSpeed > 100 {
		log.Printf("WARN: %s: min-fan-speed (%d) is outside 0-100, clamping.", prefix, f.MinFanSpeed)
		f.MinFanSpeed = max(0, min(100, f.MinFanSpeed))
	}
	return nil
}

// validateFanInput resolves one input of a fan item in place: source
// resolution, curve-ref expansion, curve-key validation and the runtime
// bookkeeping (sourceIdx, resolved spec). A gpu item's input with no source:
// defaults to its own card's temperature.
func validateFanInput(config *Config, f *FanConfig, prefix string, j int) error {
	in := &f.Inputs[j]
	iprefix := inputPrefix(prefix, j, len(f.Inputs))

	sourceRef := strings.TrimSpace(in.Source)
	if f.GPU != nil && sourceRef == "" {
		sourceRef = "gpu:" + strings.TrimSpace(*f.GPU)
	}
	spec, err := resolveSourceRef(sourceRef, config.Sources)
	if err != nil {
		return fmt.Errorf("%s: source: %w", iprefix, err)
	}

	// min-hold-w gates on the source's power; a source that supplies none can
	// never release a hold, so asking for it is a config mistake.
	if in.MinHoldW > 0 && !spec.suppliesPower() {
		return fmt.Errorf("%s: min-hold-w is set but the source %q supplies no power (gpu: sources supply NVML board power; sysfs sources need a power: address in sources:)", iprefix, sourceRef)
	}
	if in.MinHoldW < 0 {
		log.Printf("INFO: %s: min-hold-w is negative (%d); using its magnitude %d.", iprefix, in.MinHoldW, -in.MinHoldW)
		in.MinHoldW = -in.MinHoldW
	}
	if in.FloorTemperature < 0 {
		log.Printf("WARN: %s: floor-temperature is negative, clamping to %d.", iprefix, firstRangeFloorC)
		in.FloorTemperature = firstRangeFloorC
	}

	if in.CurveRef != "" {
		if len(in.TemperatureRanges) > 0 || in.Curve != "" || in.Gamma != 0 {
			return fmt.Errorf("%s: curve-ref and inline curve keys are mutually exclusive", iprefix)
		}
		graph, ok := config.Curves[in.CurveRef]
		if !ok {
			return fmt.Errorf("%s: curve-ref (%q) does not name a graph in curves:", iprefix, in.CurveRef)
		}
		in.TemperatureRanges = slices.Clone(graph.TemperatureRanges)
		in.Curve = graph.Curve
		in.Gamma = graph.Gamma
	}
	if err := validateCurveKeys(&in.TemperatureRanges, &in.Curve, &in.Gamma, in.FloorTemperature, iprefix); err != nil {
		return err
	}

	in.sourceIdx = addSource(config, spec)
	in.resolved = spec
	in.hwIdx = -1
	in.disabled = false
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
	if i := slices.Index(config.sourceList, spec); i >= 0 {
		return i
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

		thresholds, err := agent.do("gpu-thresholds", strconv.Itoa(i))
		if err != nil {
			log.Printf("WARN: Unable to query thermal thresholds for GPU %d while reconciling critical-temp: %v", i, err)
			return
		}

		var worstSlowdown, worstShutdown int
		fmt.Sscanf(thresholds, "%d %d", &worstSlowdown, &worstShutdown)
		if worstSlowdown > 0 {
			log.Printf("INFO: GPU %d (%s) reports slowdown threshold %d°C.", i, g.UUID, worstSlowdown)
		}
		if worstShutdown > 0 {
			log.Printf("INFO: GPU %d (%s) reports shutdown threshold %d°C.", i, g.UUID, worstShutdown)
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
	// agentInitRetryInterval is how long to wait between attempts to reach the
	// hardware agent while it (and the driver behind it) is still coming up.
	agentInitRetryInterval = 2 * time.Second
	// agentInitTimeout is how long to keep trying before giving up.
	agentInitTimeout = 60 * time.Second
)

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

// gpuIdentity reads one GPU's identity from the agent: UUID, name, controllable
// fan count and the power-limit constraints in milliwatts (-1 = unavailable).
func gpuIdentity(idx int) (uuid, name string, fanCount, minMW, maxMW, curMW int, err error) {
	payload, err := agent.do("gpu-info", strconv.Itoa(idx))
	if err != nil {
		return "", "", -1, -1, -1, -1, err
	}
	fields := strings.Split(payload, "\t")
	if len(fields) != 6 {
		return "", "", -1, -1, -1, -1, fmt.Errorf("malformed gpu-info payload from agent: %q", payload)
	}
	uuid, name = fields[0], fields[1]
	fanCount, _ = strconv.Atoi(fields[2])
	minMW, _ = strconv.Atoi(fields[3])
	maxMW, _ = strconv.Atoi(fields[4])
	curMW, _ = strconv.Atoi(fields[5])
	return uuid, name, fanCount, minMW, maxMW, curMW, nil
}

// collectUUIDs returns one entry per visible NVIDIA device, indexed by
// hardware index, with the UUID and controllable fan count. Devices whose
// identity cannot be read get fallback; an empty UUID never matches a
// config entry, so such devices are simply left unmanaged.
func collectUUIDs(fallback string) ([]gpuCardInfo, error) {
	countText, err := agent.do("list-gpus")
	if err != nil {
		return nil, err
	}
	count, err := strconv.Atoi(countText)
	if err != nil {
		return nil, fmt.Errorf("agent reported a bad device count %q", countText)
	}
	cards := make([]gpuCardInfo, count)
	for i := range count {
		cards[i] = gpuCardInfo{UUID: fallback}
		uuid, _, fanCount, _, _, _, err := gpuIdentity(i)
		if err != nil {
			log.Printf("WARN: unable to read identity for device %d: %v", i, err)
			continue
		}
		if uuid != "" {
			cards[i].UUID = uuid
		}
		if fanCount >= 0 {
			cards[i].FanCount = fanCount
		}
	}
	return cards, nil
}

func initializeDevices() (count int, fanCounts []int, prevFanSpeeds [][]int, hardwareUUIDs []string, err error) {
	countText, err := agent.do("list-gpus")
	if err != nil {
		return 0, nil, nil, nil, err
	}
	count, err = strconv.Atoi(countText)
	if err != nil {
		return 0, nil, nil, nil, fmt.Errorf("agent reported a bad device count %q", countText)
	}
	if count == 0 {
		return 0, nil, nil, nil, fmt.Errorf("no NVIDIA devices found")
	}
	log.Printf("INFO: Found %d NVIDIA device(s).", count)

	hardwareUUIDs = make([]string, count)
	fanCounts = make([]int, count)
	prevFanSpeeds = make([][]int, count)
	initializedDevices := 0

	for i := range count {
		uuid, _, numFansInt, _, _, _, err := gpuIdentity(i)
		if err != nil {
			log.Printf("WARN: Unable to read identity for device %d: %v. Skipping device.", i, err)
			fanCounts[i] = 0
			continue
		}
		hardwareUUIDs[i] = uuid

		if numFansInt < 0 {
			log.Printf("WARN: Unable to get fan count for device %d. Assuming 0 fans or fan control not supported.", i)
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

		initialTemp := -1
		if v, err := agent.do("gpu-temp", strconv.Itoa(i)); err == nil {
			initialTemp, _ = strconv.Atoi(v)
		} else {
			log.Printf("WARN: Failed to get initial temperature for device %d: %v", i, err)
		}

		for fanIdx := range fanCounts[i] {
			if v, err := agent.do("gpu-fan-speed", strconv.Itoa(i), strconv.Itoa(fanIdx)); err == nil {
				prevFanSpeeds[i][fanIdx], _ = strconv.Atoi(v)
			} else {
				log.Printf("WARN: Failed to get initial speed for device %d Fan %d: %v. Using 0.", i, fanIdx, err)
				prevFanSpeeds[i][fanIdx] = 0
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

		// The agent clamps to the card's constraints and reports the applied
		// value; the daemon logs it.
		appliedW, err := agent.do("set-power-limit", strconv.Itoa(i), strconv.Itoa(g.PowerLimitW))
		if err != nil {
			log.Printf("ERROR: Unable to set power limit for GPU %d (%s) to %d W: %v", i, g.UUID, g.PowerLimitW, err)
		} else {
			log.Printf("INFO: Set power limit for GPU %d (%s) to %s W.", i, g.UUID, appliedW)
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
			f.releaseToDriver(nil)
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
	devIdx   int            // gpu sources: NVML hardware index; -1 otherwise
	ceiling  int            // plausible-temperature ceiling; <=0 means the fallback
	hwmonDir string         // hwmon temperature sources: device dir base name; "" when unresolved
	tempN    int            // hwmon temperature sources: temp input number; 0 when unresolved
	counter  *sourceCounter // non-nil only when the source supplies power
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
// belongs to the monitoring loop's goroutine except agentMu, which the
// forced-exit cleanup path in run() also takes so no hardware request is in
// flight when the fans are released. Always pass it by pointer: the struct
// contains a mutex and must never be copied.
type daemonState struct {
	managedByIndex []int // hardware index -> config.GPUs index; -1 = unmanaged, never commanded
	fanCounts      []int // hardware index -> NVML fan count
	// prevFanSpeeds[fan row][channel], config space (fan-offsets excluded).
	// A -1 entry means "unknown": step-mode range inference then maps the
	// temperature straight to its range on the first cycle.
	prevFanSpeeds [][]int
	// prevCommanded[fan row][channel] is the last value actually written to the
	// hardware, command space (fan-offsets applied); -1 means "unknown". The
	// write gate compares against this, not prevFanSpeeds: an offset-only
	// config change leaves the config-space speed untouched, and the gate must
	// still fire so the shifted value reaches the hardware.
	prevCommanded [][]int
	// fanRPMs[fan row][channel] is the last cycle's actual tach reading, -1
	// when the chip does not expose one (NVML rows: nvmlDeviceGetFanSpeedRPM;
	// hwmon rows: the sysfs fan%d_input).
	fanRPMs [][]int
	// criticalActive[fan row] records whether the previous cycle was already in
	// emergency mode, so the threshold-crossing CRITICAL message is logged on
	// entry only and again whenever the condition recovers and re-crosses.
	criticalActive []bool
	// floorAuto[fan row] records whether the fans were last left to
	// driver/firmware control (temperature below floor-temperature).
	floorAuto []bool
	// manual[fan row][channel] is the GUI manual override speed % set via
	// POST /api/fans/manual (-1 = no override). The monitoring loop skips
	// overridden channels in its curve path; the override route writes the
	// hardware itself. Overrides do not survive a config hot reload (a new
	// daemonState is built). An override outranks critical-temp and floor
	// policy: whatever speed the GUI commands is what the hardware runs,
	// until released.
	manual       [][]int
	sourceAddrs  []string             // parallel to config.sourceList; row 0 is "" (see snapshot.SourceAddrs)
	sources      []sourceRuntime      // parallel to config.sourceList
	killAttempts map[uint32]time.Time // PID -> first SIGTERM time; see killGPUProcesses
	hold         *speedHoldTracker
	agentMu      sync.Mutex
	// snapMu guards snap: the last monitoring cycle's row state, cloned for
	// the GUI's /api/state handler to read from its own goroutine (see api.go).
	snapMu sync.Mutex
	snap   snapshot
}

// newDaemonState sizes all per-fan-row state from the resolved config: the
// hold tracker's windows come from each fan item's min-hold-s, and
// prevFanSpeeds starts at -1 (unknown) everywhere.
func newDaemonState(config Config, managedByIndex []int, fanCounts []int) *daemonState {
	rows := len(config.Fans)
	holdS := make([]int, rows)
	chans := make([]int, rows)
	for i, f := range config.Fans {
		holdS[i] = f.MinHoldS
		chans[i] = f.channelCount
	}
	s := &daemonState{
		managedByIndex: managedByIndex,
		fanCounts:      fanCounts,
		prevFanSpeeds:  make([][]int, rows),
		prevCommanded:  make([][]int, rows),
		fanRPMs:        make([][]int, rows),
		criticalActive: make([]bool, rows),
		floorAuto:      make([]bool, rows),
		manual:         make([][]int, rows),
		sources:        make([]sourceRuntime, len(config.sourceList)),
		killAttempts:   make(map[uint32]time.Time),
		hold:           newSpeedHoldTracker(holdS, rows, chans),
	}
	// Row 0 is the unused placeholder; the GUI joins its inputs' source: to
	// the live temps rows through these address strings.
	s.sourceAddrs = make([]string, len(config.sourceList))
	for i := 1; i < len(config.sourceList); i++ {
		s.sourceAddrs[i] = config.sourceList[i].describe()
	}
	// Every speed starts -1 (unknown): step-mode range inference then maps
	// the first cycle's temperature straight to its range. run() upgrades
	// gpu-backed rows to the NVML current speeds afterwards.
	for i := range s.prevFanSpeeds {
		s.prevFanSpeeds[i] = make([]int, chans[i])
		s.manual[i] = make([]int, chans[i])
		s.fanRPMs[i] = make([]int, chans[i])
		s.prevCommanded[i] = make([]int, chans[i])
		for c := range s.prevFanSpeeds[i] {
			s.prevFanSpeeds[i][c] = -1
			s.prevCommanded[i][c] = -1
			s.manual[i][c] = -1
			s.fanRPMs[i][c] = -1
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
// NVML hardware index and channel count for gpu items, the sysfs directory and
// enable memo for hwmon items. Identity (which physical fan(s) are driven) is
// resolved from the item's gpu:/hwmon:, independently of where its inputs read
// temperature from since a hwmon pwm fan can follow a gpu: source and a gpu item
// can watch an hwmon sensor. Each input's source resolves on its own: an
// unresolvable source disables that input alone; the item is disabled when its
// identity does not resolve or no input is left. Disabled channels are never
// written, so they stay in whatever state BIOS/EC left them.
func resolveFanRows(config *Config, uuidIdx map[string]int, hwmonDirs map[string]string, hwmonLabels map[string]map[int]string, fanCounts []int) {
	for i := range config.Fans {
		f := &config.Fans[i]
		f.hwIdx = -1
		f.hwmonDir = ""
		f.disabled = false
		f.pwmEnableMemo = nil
		f.pwmManualSet = nil

		switch {
		case f.GPU != nil:
			idx, ok := uuidIdx[strings.TrimSpace(*f.GPU)]
			if !ok {
				dedupedLog.logf("WARN: %s: GPU %s matches no NVIDIA device on this system; disabling the entry (its channels are left to driver/EC control).", f.label(i), strings.TrimSpace(*f.GPU))
				f.disabled = true
				continue
			}
			f.hwIdx = idx
			// A gpu item drives its own card's fans: with no controllable fans
			// on that card there is nothing to command.
			nvmlFans := 0
			if idx < len(fanCounts) {
				nvmlFans = fanCounts[idx]
			}
			if len(f.Channels) == 0 && nvmlFans == 0 {
				dedupedLog.logf("WARN: %s: GPU %d (%s) reports no controllable fans (passively cooled or unsupported); disabling the entry.", f.label(i), idx, strings.TrimSpace(*f.GPU))
				f.disabled = true
				continue
			}
			if len(f.Channels) > 0 {
				f.channelCount = len(f.Channels)
			} else {
				f.channelCount = fanCounts[f.hwIdx]
			}
		default: // hwmon item: drives pwmN channels of one hwmon device
			var ok bool
			f.hwmonDir, ok = hwmonDirs[*f.Hwmon]
			if !ok {
				dedupedLog.logf("WARN: %s: hwmon %q has no directory under /sys/class/hwmon (is the driver loaded?); disabling the entry.", f.label(i), *f.Hwmon)
				f.disabled = true
				continue
			}
			f.channelCount = len(f.Channels)
			// Memo the startup enable values so floor transitions and shutdown
			// can restore firmware/EC control.
			f.pwmEnableMemo = make([]int, f.channelCount)
			f.pwmManualSet = make([]bool, f.channelCount)
			for c := range f.pwmEnableMemo {
				f.pwmEnableMemo[c] = -1
				if v, err := agentInt("hwmon-pwm-enable", f.hwmonDir, strconv.Itoa(f.pwmFileN(c))); err == nil {
					f.pwmEnableMemo[c] = v
				}
			}
		}

		for j := range f.Inputs {
			resolveFanInput(config, f, hwmonDirs, hwmonLabels, uuidIdx, i, j)
		}
		alive := false
		for j := range f.Inputs {
			if !f.Inputs[j].disabled {
				alive = true
				break
			}
		}
		if !alive {
			f.disabled = true
		}

		if extra := len(f.FanOffset) - f.channelCount; extra > 0 && !f.disabled {
			dedupedLog.logf("WARN: %s: fan-offset lists %d more entries than the %d channel(s) it drives; extras ignored.", f.label(i), extra, f.channelCount)
		}
	}
}

// resolveFanInput resolves one input's source against the live system: gpu
// sources need a matching NVML device, hwmon/path sources need their temp file
// to read now. An input whose source cannot be resolved is disabled: it
// contributes nothing instead of warning every cycle.
func resolveFanInput(config *Config, f *FanConfig, hwmonDirs map[string]string, hwmonLabels map[string]map[int]string, uuidIdx map[string]int, i, j int) {
	in := &f.Inputs[j]
	in.disabled = false
	switch in.resolved.Kind {
	case sourceGPU:
		idx, ok := uuidIdx[in.resolved.GPUUUID]
		if !ok {
			dedupedLog.logf("WARN: %s: input source %q matches no NVIDIA device on this system; disabling that input.", f.label(i), in.resolved.describe())
			in.disabled = true
			return
		}
		in.hwIdx = idx
	case sourceHwmon:
		dir, ok := hwmonDirs[in.resolved.Hwmon]
		if !ok {
			dedupedLog.logf("WARN: %s: input source hwmon %q has no directory under /sys/class/hwmon (is the driver loaded?); disabling that input.", f.label(i), in.resolved.Hwmon)
			in.disabled = true
			return
		}
		// The agent's hwmon ops take a temp input number, never a file name:
		// a source file that is neither tempN_input nor a unique temp label
		// can never resolve.
		n, ok := tempInputN(in.resolved.File)
		if !ok {
			n, ok = tempLabelN(hwmonLabels[in.resolved.Hwmon], in.resolved.File)
		}
		if !ok {
			dedupedLog.logf("WARN: %s: input source %q is not a tempN_input name or a unique temp label; disabling that input.", f.label(i), in.resolved.describe())
			in.disabled = true
			return
		}
		// Check the source reads now: an input that cannot read its source
		// would otherwise warn every cycle and do nothing forever.
		if _, err := agentInt("hwmon-temp", dir, strconv.Itoa(n)); err != nil {
			dedupedLog.logf("WARN: %s: input source %q is unreadable (%v); disabling that input.", f.label(i), in.resolved.describe(), err)
			in.disabled = true
		}
	}
}

// wireSourceRuntimes fills daemonState.sources: the NVML handle and
// plausibility ceiling per gpu source row, the resolved sysfs path per sysfs
// source row, and one energy counter per power-supplying source. A gpu source
// row whose UUID matches no device keeps a nil handle (its fans were disabled
// by resolveFanRows); a counter that cannot be built now stays nil, which the
// min-hold-w gate reads as "power unknown" (holds never release on power).
func wireSourceRuntimes(config Config, s *daemonState, uuidIdx map[string]int, hwmonDirs map[string]string, hwmonLabels map[string]map[int]string) {
	for row := 1; row < len(config.sourceList); row++ {
		spec := config.sourceList[row]
		var rt sourceRuntime
		rt.devIdx = -1
		switch spec.Kind {
		case sourceGPU:
			if idx, ok := uuidIdx[spec.GPUUUID]; ok {
				rt.devIdx = idx
				// The matched card action's shutdown threshold is the natural
				// plausibility ceiling; 0 falls back to 125 in
				// plausibleTemperature.
				if card := cardActionForUUID(config, spec.GPUUUID); card != nil {
					rt.ceiling = card.ShutdownTemp
				}
			}
		case sourceHwmon:
			if dir, has := hwmonDirs[spec.Hwmon]; has {
				n, isTemp := tempInputN(spec.File)
				if !isTemp {
					n, isTemp = tempLabelN(hwmonLabels[spec.Hwmon], spec.File)
				}
				if isTemp {
					rt.hwmonDir = dir
					rt.tempN = n
				}
			}
		}
		if spec.suppliesPower() {
			rt.counter = newSourceCounter(spec, rt, hwmonDirs)
		}
		s.sources[row] = rt
	}
}

// newSourceCounter builds the energy-counter reader for one power-supplying
// source, or nil when it cannot be built: gpu sources use NVML's cumulative
// board energy (mJ); powercap sources read a powercap:<domain> energy_uj
// counter (µJ) and wrap at its max_energy_range_uj when that exists.
func newSourceCounter(spec SourceSpec, rt sourceRuntime, hwmonDirs map[string]string) *sourceCounter {
	if spec.Kind == sourceGPU {
		if rt.devIdx < 0 {
			dedupedLog.logf("WARN: min-hold-w on source %q is inactive: no NVML device resolved for it.", spec.describe())
			return nil
		}
		idx := rt.devIdx
		return &sourceCounter{
			read: func() (uint64, error) {
				v, err := agent.do("gpu-energy", strconv.Itoa(idx))
				if err != nil {
					return 0, fmt.Errorf("board energy counter unavailable: %w", err)
				}
				e, aerr := strconv.ParseUint(strings.TrimSpace(v), 10, 64)
				if aerr != nil {
					return 0, fmt.Errorf("board energy counter unreadable: %q: %w", v, aerr)
				}
				return e, nil
			},
			scale: 1000, // NVML reports cumulative board energy in mJ
		}
	}

	// Power addresses name a powercap domain: everything under /sys/class/
	// powercap is the agent's to reach, the daemon only knows the domain.
	domain, ok := strings.CutPrefix(spec.Power, "powercap:")
	if !ok || domain == "" {
		dedupedLog.logf("WARN: source %q: power: address %q is not a powercap:<domain> address; min-hold-w stays inactive.", spec.describe(), spec.Power)
		return nil
	}
	var wrap uint64
	if v, err := agentInt("powercap-read", domain, "max_energy_range_uj"); err == nil && v > 0 {
		wrap = uint64(v)
	}
	return &sourceCounter{
		read: func() (uint64, error) {
			v, err := agentInt("powercap-read", domain, "energy_uj")
			if err != nil {
				return 0, err
			}
			return uint64(v), nil
		},
		scale: 1e6, // powercap energy counters are µJ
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

// setFanSpeed puts one fan under manual control and commands a speed, through
// the agent. It is the single path through which the daemon ever writes a fan
// speed, shared by normal range control and emergency cooling. A fan whose
// driver rejects the MANUAL policy is left to the driver: commanding a speed
// on it would do nothing either way.
func setFanSpeed(deviceIdx, fanIdx, speed int) bool {
	if _, err := agent.do("set-gpu-fan", strconv.Itoa(deviceIdx), strconv.Itoa(fanIdx), strconv.Itoa(speed)); err != nil {
		if isNotSupported(err) {
			dedupedLog.logf("WARN: Manual fan control policy not supported for GPU %d Fan %d; leaving it to the driver.", deviceIdx, fanIdx)
		} else {
			dedupedLog.logf("ERROR: Unable to set fan speed for GPU %d Fan %d to %d%%: %v", deviceIdx, fanIdx, speed, err)
		}
		return false
	}
	return true
}

// isNotSupported reports whether an agent error is the driver refusing manual
// fan control: the agent answers exactly "not-supported" for that case.
func isNotSupported(err error) bool {
	return err != nil && err.Error() == "not-supported"
}

// killGPUProcesses terminates every process NVML reports on the device.
// s.killAttempts records when each PID was first SIGTERM'd: this runs on every
// monitoring cycle while a GPU stays at or above critical-temp, and the map
// ensures each process is signalled at most twice (SIGTERM, then SIGKILL once
// the grace period elapses) instead of being re-signalled every cycle.
func (s *daemonState) killGPUProcesses(deviceIdx int) {
	var pidsToKill []uint32

	// The agent enumerates what NVML reports on the device; the daemon owns
	// the signalling below.
	pidText, err := agent.do("kill-gpu-procs", strconv.Itoa(deviceIdx))
	switch {
	case err != nil:
		dedupedLog.logf("ERROR: Unable to list processes for GPU %d: %v", deviceIdx, err)
	case pidText != "":
		for _, field := range strings.Fields(pidText) {
			pid, perr := strconv.ParseUint(field, 10, 32)
			if perr != nil {
				continue
			}
			pidsToKill = append(pidsToKill, uint32(pid))
			dedupedLog.logf("CRITICAL: Found process PID %d on GPU %d", pid, deviceIdx)
		}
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

// speedHoldTracker gates fan speed decreases by time: a minimum hold
// (min-hold-s) since the last raise, per channel. The min-hold-w power gate
// is a property of each temperature input (fanInput.gateW), not of the fan.
type speedHoldTracker struct {
	minHold   []time.Duration // per device index; 0 disables the hold
	lastRaise [][]time.Time   // [device][fan]; zero value = never raised
}

func newSpeedHoldTracker(minHoldSeconds []int, count int, fanCounts []int) *speedHoldTracker {
	lastRaise := make([][]time.Time, count)
	minHold := make([]time.Duration, count)
	for i := range count {
		lastRaise[i] = make([]time.Time, fanCounts[i])
		minHold[i] = time.Duration(minHoldSeconds[i]) * time.Second
	}
	return &speedHoldTracker{minHold: minHold, lastRaise: lastRaise}
}

// Raises always pass through and reset the hold window; drops are allowed once
// the window has elapsed.
func (t *speedHoldTracker) resolve(deviceIdx, fanIdx, prevSpeed, proposed int, now time.Time) int {
	if proposed > prevSpeed {
		t.lastRaise[deviceIdx][fanIdx] = now
		return proposed
	}
	if proposed < prevSpeed && t.minHold[deviceIdx] > 0 && now.Sub(t.lastRaise[deviceIdx][fanIdx]) < t.minHold[deviceIdx] {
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
			if rt.devIdx < 0 {
				continue // unresolvable gpu source: its fans were disabled at startup
			}
			idx := rt.devIdx
			read = func() (int, error) {
				v, err := agent.do("gpu-temp", strconv.Itoa(idx))
				if err != nil {
					return 0, err
				}
				temp, aerr := strconv.Atoi(strings.TrimSpace(v))
				if aerr != nil {
					return 0, fmt.Errorf("GPU temperature unreadable: %q: %w", v, aerr)
				}
				return temp, nil
			}
		case rt.hwmonDir != "":
			dir, n := rt.hwmonDir, rt.tempN
			read = func() (int, error) {
				milli, err := agentInt("hwmon-temp", dir, strconv.Itoa(n))
				if err != nil {
					return 0, err
				}
				return milli / 1000, nil // hwmon temperatures are milli-°C
			}
		default:
			continue
		}
		ceiling := rt.ceiling
		wg.Go(func() {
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
		})
	}
	wg.Wait()
	return temps, sampled
}

func processDevices(config Config, s *daemonState, forceUpdate bool) {
	s.agentMu.Lock()
	defer s.agentMu.Unlock()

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
		if f.disabled {
			continue
		}

		// Survey this cycle's inputs once: which sampled, whether any tripped
		// emergency cooling, whether any is at or above its floor, and the
		// hottest sampled temperature (for the log lines below).
		sampledCount, aboveFloor, criticalIdx, hottest := 0, 0, -1, math.MinInt
		for j := range f.Inputs {
			in := &f.Inputs[j]
			if in.disabled || in.sourceIdx < 0 || !sampled[in.sourceIdx] {
				continue
			}
			sampledCount++
			temp := temps[in.sourceIdx]
			if temp > hottest {
				hottest = temp
			}
			if criticalIdx < 0 {
				if card := in.cardAction(config); card != nil && temp >= card.CriticalTemp {
					criticalIdx = j
				}
			}
			if temp >= in.FloorTemperature {
				aboveFloor++
			}
		}
		if sampledCount == 0 {
			continue // nothing sampled this cycle: the fans keep their last state
		}

		// Precedence chain: a GUI manual override outranks everything; below
		// it, critical-temp overrides the floor's firmware control, and the
		// floor overrides any configured ranges.
		if criticalIdx >= 0 {
			in := &f.Inputs[criticalIdx]
			card := in.cardAction(config)
			if !s.criticalActive[i] {
				s.criticalActive[i] = true
				log.Printf("CRITICAL: %s input %d source %q at %d°C is at or above critical-temp (%d°C)! Activating emergency cooling.", f.label(i), criticalIdx, in.resolved.describe(), temps[in.sourceIdx], card.CriticalTemp)
			}
			s.floorAuto[i] = false // manual control now owns the fans; floor tracking is stale
			for c := range f.channelCount {
				if s.manual[i][c] >= 0 {
					continue // manual mode outranks critical-temp
				}
				// Record the speed only on a successful write, so a channel whose
				// write keeps failing retries every cycle instead of being
				// remembered as emergency-cooled.
				if s.writeChannel(config, i, c, CriticalFanSpeed) {
					if s.prevFanSpeeds[i][c] != CriticalFanSpeed {
						dedupedLog.logf("CRITICAL: %s channel %d set to %d%% (emergency)", f.label(i), c, CriticalFanSpeed)
					}
					s.prevFanSpeeds[i][c] = CriticalFanSpeed
					s.prevCommanded[i][c] = CriticalFanSpeed
				}
			}
			if card.KillProcesses {
				s.killGPUProcesses(in.hwIdx)
			} else {
				dedupedLog.logf("INFO: kill-processes is disabled; running processes on the source GPU of %s are not terminated.", f.label(i))
			}
			continue
		}
		s.criticalActive[i] = false

		if aboveFloor == 0 {
			// Every sampled input is below its floor: the driver/firmware owns
			// the fans, the daemon only watches. The release is commanded on
			// the transition only, not every cycle. When every channel is under
			// GUI manual control there is nothing to hand back: stay quiet and
			// leave floorAuto alone, so recovery cannot claim a resume that
			// never happened.
			if !s.floorAuto[i] && !allChannelsManual(s.manual[i]) {
				s.floorAuto[i] = true
				dedupedLog.logf("INFO: %s: every source is below floor-temperature (hottest %d°C): leaving fan(s) to driver/firmware control.", f.label(i), hottest)
				f.releaseToDriver(s.manual[i])
			}
			continue
		}
		if s.floorAuto[i] {
			// Back at or above a floor: resume manual control immediately, so
			// the first in-range speed is commanded even if it equals the stale
			// last manual speed.
			s.floorAuto[i] = false
			forceUpdate = true
			dedupedLog.logf("INFO: %s back at or above floor-temperature: resuming manual fan control.", f.label(i))
		}

		for c := range f.channelCount {
			if s.manual[i][c] >= 0 {
				continue // POST /api/fans/manual owns this channel; the route commands it
			}
			// The fan runs the max of its inputs' demanded speeds: each input
			// translates its own source's temperature through its own curve, and
			// whichever demands more cooling wins. Step-mode hysteresis inference
			// in every input sees the same last commanded speed.
			best := 0
			for j := range f.Inputs {
				in := &f.Inputs[j]
				if in.disabled || in.sourceIdx < 0 || !sampled[in.sourceIdx] {
					continue
				}
				if temps[in.sourceIdx] < in.FloorTemperature {
					continue // below this input's floor: it demands no manual speed
				}
				if demanded := in.demand(s.prevFanSpeeds[i][c], temps[in.sourceIdx], f.MinFanSpeed, power[in.sourceIdx]); demanded > best {
					best = demanded
				}
			}
			newFanSpeed := s.hold.resolve(i, c, s.prevFanSpeeds[i][c], best, time.Now())
			// The offset shifts only the commanded value: prevFanSpeeds stays in
			// config space so step-mode range inference and the hold gates keep
			// seeing the configured speeds.
			commanded := newFanSpeed
			if c < len(f.FanOffset) {
				commanded = applyFanOffset(newFanSpeed, f.FanOffset[c], f.MinFanSpeed)
			}

			if forceUpdate || commanded != s.prevCommanded[i][c] {
				if s.writeChannel(config, i, c, commanded) {
					log.Printf("INFO: Updated %s channel %d: Temp=%d°C, PrevSpeed=%d%%, NewSpeed=%d%%", f.label(i), c, hottest, s.prevFanSpeeds[i][c], commanded)
					s.prevFanSpeeds[i][c] = newFanSpeed
					s.prevCommanded[i][c] = commanded
				}
			}
		}
	}

	// Tach read-back: each non-disabled row's actual fan RPMs, read from the
	// hardware every cycle regardless of what the curve commanded (NVML's
	// nvmlDeviceGetFanSpeedRPM for gpu items, the sysfs fan%d_input for
	// hwmon items).
	for i := range config.Fans {
		f := &config.Fans[i]
		if f.disabled {
			continue
		}
		for c := range s.fanRPMs[i] {
			s.fanRPMs[i][c] = fanRPM(f, c)
		}
	}

	// Publish this cycle's row state for the GUI's /api/state reader.
	s.recordSnapshot(temps, sampled)
}

// fanRPM reads one channel's actual tach speed, or -1 when the chip does not
// expose one: NVML's FanSpeedRPM for gpu items (needs a driver that answers
// nvmlDeviceGetFanSpeedRPM), the sysfs fan%d_input for hwmon items. The
// hwmon pairing follows the pwm channel number, the same shortcut test mode
// uses: sysfs does not state the pwmN↔fanN mapping.
func fanRPM(f *FanConfig, c int) int {
	if f.Hwmon != nil && f.hwmonDir != "" {
		if v, err := agentInt("hwmon-fan", f.hwmonDir, strconv.Itoa(f.pwmFileN(c))); err == nil {
			return v
		}
		return -1
	}
	if f.hwIdx >= 0 {
		if v, err := agentInt("gpu-fan-rpm", strconv.Itoa(f.hwIdx), strconv.Itoa(f.nvmlChan(c))); err == nil {
			return v
		}
	}
	return -1
}

// label identifies this fan item in log lines: the optional config name:
// when set, otherwise the positional fans[i] tag.
func (f *FanConfig) label(i int) string {
	if n := strings.TrimSpace(f.Name); n != "" {
		return n
	}
	return fmt.Sprintf("fans[%d]", i)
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
			dedupedLog.logf("ERROR: %s: unable to write pwm%d for %d%%: %v", f.label(fanRow), f.pwmFileN(channel), speedPct, err)
			return false
		}
		return true
	}
	if f.hwIdx < 0 {
		dedupedLog.logf("ERROR: %s: no NVML device for its gpu source; cannot command a fan.", f.label(fanRow))
		return false
	}
	return setFanSpeed(f.hwIdx, f.nvmlChan(channel), speedPct)
}

// pwmFileN maps a channel dimension index to the pwmN file it drives: the
// item's channels: entry when given (1-based, matching sysfs naming),
// otherwise the identity 1, 2, 3...
func (f *FanConfig) pwmFileN(dim int) int {
	if dim < len(f.Channels) {
		return f.Channels[dim]
	}
	return dim + 1
}

// writeSysfsChannel commands one pwm channel of the hwmon device channel dim drives
// pwm{pwmFileN(dim)} and the first write flips that channel's pwmN_enable to manual (1)
// our config space is 0-100%, while every in-tree hwmon driver that accepts a writable
// pwm%d input (it87, nct6775, f71805f, dme1737, the platform/USB fan controllers) is
// 0-255 rescaling to its own hardware internally. nct6775's pwm%d_max is a separate
// chip register, not a scale for pwm%d, so scaling writes by it would be wrong
func (f *FanConfig) writeSysfsChannel(channel, speedPct int) error {
	fileN := f.pwmFileN(channel)
	if !f.pwmManualSet[channel] {
		// Some hwmon devices (corsair-cpro, aquacomputer, max6639, ...)
		// expose a writable pwm%d but no pwm%d_enable, ENOENT is fine here
		if _, err := agent.do("hwmon-pwm-enable", f.hwmonDir, strconv.Itoa(fileN), "1"); err != nil && !isENOENT(err) {
			return err
		}
		f.pwmManualSet[channel] = true
	}
	// Round, don't truncate: truncation loses up to a whole % on readback
	// (floor(floor(2.55p)/2.55) < p for most p) and under-speeds the fan.
	_, err := agent.do("hwmon-pwm", f.hwmonDir, strconv.Itoa(fileN), strconv.Itoa((speedPct*255+50)/100))
	return err
}

// allChannelsManual reports whether every channel is under GUI manual control.
func allChannelsManual(manual []int) bool {
	for _, m := range manual {
		if m < 0 {
			return false
		}
	}
	return true
}

// releaseToDriver leaves every channel of this fan item to driver/firmware
// control: NVML channels get the temperature-continuous policy, sysfs channels
// get their startup enable value back. Channels under GUI manual control
// (manual[c] >= 0) keep their override; pass nil to release every channel.
func (f *FanConfig) releaseToDriver(manual []int) {
	if f.Hwmon != nil {
		f.restoreSysfsEnable(manual)
		return
	}
	if f.hwIdx < 0 {
		return
	}
	for c := range f.channelCount {
		if len(manual) > c && manual[c] >= 0 {
			continue // manual mode outranks the release
		}
		if _, err := agent.do("release-gpu-fan", strconv.Itoa(f.hwIdx), strconv.Itoa(f.nvmlChan(c))); err != nil {
			dedupedLog.logf("ERROR: Unable to set auto fan control policy for GPU %d Fan %d: %v", f.hwIdx, f.nvmlChan(c), err)
		}
	}
}

// restoreSysfsEnable puts every pwm channel's enable file back to the value it
// had at startup, undoing the manual-mode flip writeSysfsChannel made. Chips
// with no enable file (memo -1) latch the last commanded speed in hardware;
// there is nothing to restore and no sysfs knob that could take it back.
// Channels under GUI manual control (manual[c] >= 0) are left alone; pass nil
// to restore every channel.
func (f *FanConfig) restoreSysfsEnable(manual []int) {
	for c := range f.pwmEnableMemo {
		if len(manual) > c && manual[c] >= 0 {
			continue // manual mode outranks the release
		}
		if err := f.releaseSysfsChannel(c); err != nil {
			dedupedLog.logf("ERROR: unable to restore pwm%d_enable: %v", f.pwmFileN(c), err)
		}
	}
}

// releaseSysfsChannel puts one pwm channel's enable file back to the value it
// had at startup, undoing the manual-mode flip writeSysfsChannel made. An
// unknown or already-manual startup value means there is nothing to restore.
func (f *FanConfig) releaseSysfsChannel(channel int) error {
	memo := f.pwmEnableMemo[channel]
	if memo < 0 || memo == 1 || !f.pwmManualSet[channel] {
		return nil
	}
	if _, err := agent.do("hwmon-pwm-enable", f.hwmonDir, strconv.Itoa(f.pwmFileN(channel)), strconv.Itoa(memo)); err != nil {
		return err
	}
	// The channel is back in firmware mode: clear the manual flag so the
	// next writeSysfsChannel re-flips enable to 1 when manual control
	// resumes (a pwm write in firmware mode fails with -EBUSY).
	f.pwmManualSet[channel] = false
	return nil
}

// fleet is the daemon's live pair: the current validated config and the
// runtime state sized from it. A hot reload swaps one in for another between
// monitoring cycles; consumers hold one fleet pointer per cycle.
type fleet struct {
	config Config
	state  *daemonState
}

// hotReloadConfig re-reads the config file and swaps the live fleet. Any
// failure keeps the previous fleet running.
func hotReloadConfig(configPath string, live *atomic.Pointer[fleet]) {
	// applyMu serializes against POST /api/config: that handler Stores the
	// new fleet before persisting it, so a reload racing an apply could
	// otherwise Store the older fleet last, leaving live != file.
	applyMu.Lock()
	defer applyMu.Unlock()
	data, err := os.ReadFile(configPath)
	if err != nil {
		log.Printf("ERROR: SIGHUP reload: reading %s: %v; keeping the previous config.", configPath, err)
		return
	}
	f, err := bringUp(data, live.Load())
	if err != nil {
		log.Printf("ERROR: SIGHUP reload rejected: %v; keeping the previous config.", err)
		return
	}
	live.Store(f)
	log.Println("INFO: Configuration hot-reloaded (SIGHUP); live from the next cycle.")
}

// bringUp turns raw config bytes into a live fleet: parse and validate,
// resolve every fan row's hardware identity, size the runtime state, wire the
// source runtimes, seed previous speeds from the hardware and apply power
// limits. prev is the fleet being replaced, nil on first startup; when
// non-nil, bringUp carries the previous fleet's irreplaceable runtime state
// over (see carryOverPwmEnableMemo and the killAttempts handoff). On any
// error nothing is swapped and prev keeps running.
func bringUp(data []byte, prev *fleet) (*fleet, error) {
	config, err := parseConfig(data)
	if err != nil {
		return nil, err
	}

	// GPU queries are only made when the config actually names GPUs: a
	// hwmon-only config runs fine without a driver at all.
	needNVML := len(config.GPUs) > 0
	for _, spec := range config.sourceList {
		if spec.Kind == sourceGPU {
			needNVML = true
		}
	}
	needHwmon := false
	for _, f := range config.Fans {
		if f.Hwmon != nil {
			needHwmon = true
		}
	}

	var fanCounts []int
	var nvmlPrevSpeeds [][]int
	var hardwareUUIDs []string
	if needNVML {
		_, fanCounts, nvmlPrevSpeeds, hardwareUUIDs, err = initializeDevices()
		if err != nil {
			return nil, err
		}
	}
	managedByIndex := managedByUUID(config.GPUs, hardwareUUIDs)
	for i, j := range managedByIndex {
		if j >= 0 && hardwareUUIDs[i] != "" {
			log.Printf("INFO: GPU %d (%s) is managed as gpus[%d] in the config.", i, hardwareUUIDs[i], j)
		}
	}
	var hwmonDirs map[string]string
	var hwmonLabels map[string]map[int]string
	if needHwmon {
		hwmonDirs, hwmonLabels, err = resolveHwmonDirs(hwmonNamesInConfig(config))
		if err != nil {
			return nil, err
		}
	}

	// Resolve each fans: entry's runtime identity; unresolvable entries are
	// disabled with a warning, never fatal on their own.
	uuidIdx := uuidIndexMap(hardwareUUIDs)
	resolveFanRows(&config, uuidIdx, hwmonDirs, hwmonLabels, fanCounts)
	carryOverPwmEnableMemo(prev, &config)

	state := newDaemonState(config, managedByIndex, fanCounts)
	if prev != nil {
		// PID-keyed and config-independent: the SIGTERM→SIGKILL escalation
		// state must survive a reload, or a still-running emergency would be
		// signalled from scratch.
		state.killAttempts = prev.state.killAttempts
	}
	// Reconcile first: it fills in ShutdownTemp, which wireSourceRuntimes
	// copies as the gpu sources' plausibility ceiling.
	reconcileCriticalTemp(&config, state)
	wireSourceRuntimes(config, state, uuidIdx, hwmonDirs, hwmonLabels)

	// Seed previous speeds from the hardware so step-mode range inference and
	// the hold gates start from reality, not from -1.
	seedGpuPrevSpeeds(&config, state, nvmlPrevSpeeds)
	seedHwmonPrevSpeeds(&config, state)

	applyPowerLimit(config, state)

	for i := range config.Fans {
		f := &config.Fans[i]
		if f.disabled {
			continue
		}
		if f.MinHoldS > 0 {
			dedupedLog.logf("INFO: %s: speed decreases are held for at least %d second(s) after each raise.", f.label(i), f.MinHoldS)
		}
		for j := range f.Inputs {
			if f.Inputs[j].MinHoldW > 0 {
				dedupedLog.logf("INFO: %s input source %q: speed decreases also require source power to drop at least %d W from the last raise.", f.label(i), f.Inputs[j].resolved.describe(), f.Inputs[j].MinHoldW)
			}
		}
	}

	// Only fatal when nothing at all is manageable: no enabled fan entry and no
	// matched card action. A reload rejects such a config and keeps the old one.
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
		return nil, errors.New("nothing is manageable: every fans: entry is disabled and no gpus: card action matches a device on this system")
	}
	return &fleet{config: config, state: state}, nil
}

// carryOverPwmEnableMemo restores the startup pwm-enable values memoized on
// the previous fleet's hwmon rows onto the new config's rows, matched per
// physical pwmN file. Without this a reload would re-read the enable file
// after the daemon itself flipped channels to manual (1), memo the manual
// value as the startup value, and leave the channels manual after shutdown
// instead of restoring firmware control.
func carryOverPwmEnableMemo(prev *fleet, config *Config) {
	if prev == nil {
		return
	}
	type memoEntry struct {
		enable int
		manual bool
	}
	byFile := make(map[string]map[int]memoEntry)
	for i := range prev.config.Fans {
		f := &prev.config.Fans[i]
		if f.Hwmon == nil || f.hwmonDir == "" || f.pwmEnableMemo == nil {
			continue
		}
		for c := range f.pwmEnableMemo {
			if byFile[f.hwmonDir] == nil {
				byFile[f.hwmonDir] = make(map[int]memoEntry)
			}
			byFile[f.hwmonDir][f.pwmFileN(c)] = memoEntry{f.pwmEnableMemo[c], f.pwmManualSet[c]}
		}
	}
	for i := range config.Fans {
		f := &config.Fans[i]
		if f.Hwmon == nil || f.hwmonDir == "" || f.pwmEnableMemo == nil {
			continue
		}
		for c := range f.pwmEnableMemo {
			if m, ok := byFile[f.hwmonDir][f.pwmFileN(c)]; ok {
				f.pwmEnableMemo[c] = m.enable
				f.pwmManualSet[c] = m.manual
			}
		}
	}
}

// seedGpuPrevSpeeds copies NVML's current fan speeds into the previous-speed
// state of gpu-backed rows, so step-mode range inference and the hold gates
// start from reality, not from -1.
func seedGpuPrevSpeeds(config *Config, s *daemonState, nvmlPrev [][]int) {
	for i := range config.Fans {
		f := &config.Fans[i]
		if f.disabled || f.hwIdx < 0 || f.hwIdx >= len(nvmlPrev) {
			continue
		}
		for c := range s.prevFanSpeeds[i] {
			if nvmlIdx := f.nvmlChan(c); nvmlIdx >= 0 && nvmlIdx < len(nvmlPrev[f.hwIdx]) {
				s.prevFanSpeeds[i][c] = nvmlPrev[f.hwIdx][nvmlIdx]
				s.prevCommanded[i][c] = nvmlPrev[f.hwIdx][nvmlIdx]
			}
		}
	}
}

// seedHwmonPrevSpeeds reads each hwmon row's live pwm value back into its
// previous-speed state (the same seeding gpu rows get from NVML): the chips
// report 0-255, config space is 0-100%. An unreadable pwm file leaves that
// channel at -1 (unknown).
func seedHwmonPrevSpeeds(config *Config, s *daemonState) {
	for i := range config.Fans {
		f := &config.Fans[i]
		if f.disabled || f.Hwmon == nil || f.hwmonDir == "" {
			continue
		}
		for c := range s.prevFanSpeeds[i] {
			if v, err := agentInt("hwmon-pwm", f.hwmonDir, strconv.Itoa(f.pwmFileN(c))); err == nil {
				s.prevFanSpeeds[i][c] = (v*100 + 127) / 255
				s.prevCommanded[i][c] = s.prevFanSpeeds[i][c]
			}
		}
	}
}

func runMonitoringLoop(live *atomic.Pointer[fleet], stopChan <-chan struct{}) {
	log.Println("INFO: Starting monitoring loop...")

	f := live.Load()
	processDevices(f.config, f.state, true)

	interval := time.Duration(f.config.TimeToUpdate) * time.Millisecond
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-stopChan:
			log.Println("INFO: Received shutdown signal, stopping monitoring loop...")
			return
		case <-ticker.C:
			// A hot reload swaps the fleet between cycles; every cycle runs
			// against one consistent config/state pair.
			f = live.Load()
			processDevices(f.config, f.state, false)
			if next := time.Duration(f.config.TimeToUpdate) * time.Millisecond; next != interval {
				interval = next
				ticker.Reset(next)
			}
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
		// two distinct facts when needed: idMark, next to the fans[i] tag, says whether the
		// device this entry drives exists; srcMark, next to an input's source address, says
		// whether that source resolves. gpus running their own fans from their own
		// temperature is marked once.
		idMark := ""
		switch {
		case f.GPU != nil && hardwareUUIDs != nil:
			idMark = presenceMark(slices.Contains(hardwareUUIDs, *f.GPU), stdoutIsTTY(), "fan")
		case f.Hwmon != nil && hwmonDirs != nil:
			_, found := hwmonDirs[*f.Hwmon]
			idMark = presenceMark(found, stdoutIsTTY(), "fan")
		}
		for j := range f.Inputs {
			in := &f.Inputs[j]
			srcMark := ""
			switch in.resolved.Kind {
			case sourceGPU:
				if hardwareUUIDs != nil && (f.GPU == nil || *f.GPU != in.resolved.GPUUUID) {
					srcMark = presenceMark(slices.Contains(hardwareUUIDs, in.resolved.GPUUUID), stdoutIsTTY(), "uuid")
				}
			case sourceHwmon:
				if hwmonDirs != nil && (f.Hwmon == nil || *f.Hwmon != in.resolved.Hwmon) {
					_, found := hwmonDirs[in.resolved.Hwmon]
					srcMark = presenceMark(found, stdoutIsTTY(), in.resolved.Hwmon)
				}
			}
			mode := in.Curve
			if mode == "gcurve" {
				mode = fmt.Sprintf("gcurve gamma=%g", in.Gamma)
			}
			label := f.label(i)
			if len(f.Inputs) > 1 {
				label += fmt.Sprintf(" inputs[%d]", j)
			}
			fmt.Fprintf(&b, "%s%s %s%s (curve: %s)\n", label, idMark, in.resolved.describe(), srcMark, mode)
			if in.Curve == "step" {
				b.WriteString("  step mode: bands as configured; real switching varies within ±hysteresis\n")
			}
			if j == 0 && len(f.FanOffset) > 0 {
				b.WriteString("  fan-offset: preview shows the unshifted curve\n")
			}
			for temp := 0; temp < 100; temp += 4 {
				speed := previewSpeed(in.TemperatureRanges, in.Curve, in.Gamma, temp)
				if speed < f.MinFanSpeed {
					speed = f.MinFanSpeed
				}
				blocks := int(math.Round(float64(speed) * previewBarWidth / 100))
				fmt.Fprintf(&b, "%3d°C %3d%% %s\n", temp, speed, strings.Repeat("█", blocks))
			}
		}
	}
	return b.String()
}

// readHwmonDirs returns the hwmon name→dir map for the preview's identity
// checks, or nil when /sys/class/hwmon is not present: the hwmon check is then
// skipped (warned about elsewhere) rather than failing the whole preview.
func readHwmonDirs(config Config) map[string]string {
	if _, err := os.Stat("/sys/class/hwmon"); err != nil {
		return nil
	}
	dirs, _, err := resolveHwmonDirs(hwmonNamesInConfig(config))
	if err != nil {
		return nil
	}
	return dirs
}

// pwmFanDevice is one hwmon device exposing pwmN control channels and/or
// tempN_input files: what --write-config and --list-hwmon scan for.
type pwmFanDevice struct {
	Dir      string `json:"dir"`      // the device's directory base name under the class path (e.g. hwmon11)
	Name     string `json:"name"`     // hwmon device name (from the device's name file); "" when nameless
	Device   string `json:"device"`   // bus-address discriminator; "" when absent
	Channels []int  `json:"channels"` // sorted 1-based pwmN file numbers (channel N drives pwmN, matching sysfs)
	Temps    []int  `json:"temps"`    // sorted tempN numbers of the device's tempN_input files
	// TempLabels maps a tempN number to the driver's tempN_label content, when
	// the driver publishes one; /api/sensors consumers show it instead of the
	// tempN_input filename in source pickers.
	TempLabels map[int]string `json:"temp-labels,omitempty"`
	Fans       []int          `json:"fans"`      // sorted fanN numbers of the device's fanN_input tachometer files
	TempFile   string         `json:"temp-file"` // lowest-numbered tempN_input file name, "" if none
}

// scanHwmonDevices lists every hwmonN directory under /sys/class/hwmon that
// exposes at least one pwmN, tempN_input or fanN_input file, in directory
// order, via the agent's scan-hwmon op.
func scanHwmonDevices() []pwmFanDevice {
	payload, err := agent.do("scan-hwmon")
	if err != nil {
		dedupedLog.logf("WARN: agent hwmon scan failed: %v", err)
		return nil
	}
	var devices []pwmFanDevice
	for _, devText := range strings.Split(payload, ";") {
		if devText == "" {
			continue
		}
		// Tab-separated: the device field is a PCI ID (0000:00:18.3) and can
		// contain colons, which is why the agent does not use ':' as a field
		// separator here.
		fields := strings.Split(devText, "\t")
		if len(fields) < 6 || len(fields) > 7 {
			continue
		}
		dev := pwmFanDevice{Dir: fields[0], Name: fields[1], Device: fields[2]}
		dev.Channels = parseIntList(fields[3])
		dev.Temps = parseIntList(fields[4])
		dev.Fans = parseIntList(fields[5])
		if len(fields) == 7 {
			dev.TempLabels = parseTempLabels(fields[6])
		}
		if len(dev.Channels) == 0 && len(dev.Temps) == 0 && len(dev.Fans) == 0 {
			continue
		}
		if len(dev.Temps) > 0 {
			dev.TempFile = fmt.Sprintf("temp%d_input", dev.Temps[0])
		}
		devices = append(devices, dev)
	}
	return devices
}

// parseIntList parses the agent's comma-joined int lists ("1,2,3", possibly
// empty) into a slice.
func parseIntList(s string) []int {
	if s == "" {
		return nil
	}
	parts := strings.Split(s, ",")
	out := make([]int, len(parts))
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil {
			return nil
		}
		out[i] = n
	}
	return out
}

// parseTempLabels parses the agent's "N=label,N=label" temp-label field into
// an N→label map. Malformed parts are skipped: a label containing a comma
// degrades to the tempN_input filename fallback, never to a wrong resolution.
func parseTempLabels(field string) map[int]string {
	if field == "" {
		return nil
	}
	out := make(map[int]string)
	for _, part := range strings.Split(field, ",") {
		nText, label, ok := strings.Cut(part, "=")
		if !ok {
			continue
		}
		if n, err := strconv.Atoi(nText); err == nil {
			out[n] = label
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// tempLabelN resolves a driver-published temp label to its input number:
// only a label shared by exactly one input resolves; a label several inputs
// share is ambiguous and stays unresolved.
func tempLabelN(labels map[int]string, label string) (int, bool) {
	if label == "" {
		return 0, false
	}
	found, hits := 0, 0
	for n, l := range labels {
		if l == label {
			found, hits = n, hits+1
		}
	}
	if hits != 1 {
		return 0, false
	}
	return found, true
}

// findHwmonPWMDevices returns the addressable-by-name subset of
// scanHwmonDevices: named devices with pwmN channels, which is what
// --write-config seeds fans: entries from. Devices sharing a name are
// collapsed to the first: name-based sysfs addressing cannot tell them apart
// anyway (resolveHwmonDirs makes the same choice).
func findHwmonPWMDevices() []pwmFanDevice {
	var devices []pwmFanDevice
	seen := make(map[string]bool)
	for _, dev := range scanHwmonDevices() {
		if len(dev.Channels) == 0 || dev.Name == "" || seen[dev.Name] {
			continue
		}
		seen[dev.Name] = true
		devices = append(devices, dev)
	}
	return devices
}

// listHwmon implements the --list-hwmon mode: a read-only listing of every
// hwmon device exposing pwm channels or temperature inputs, in --list-gpus
// style.
func listHwmon() int {
	devices := scanHwmonDevices()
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
		if dev.Device != "" {
			fmt.Printf("  device: %s\n", dev.Device)
		}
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
		if len(dev.Fans) > 0 {
			fans := make([]string, len(dev.Fans))
			for i, n := range dev.Fans {
				fans[i] = fmt.Sprintf("fan%d_input", n)
			}
			fmt.Printf("  tachometers: %s\n", strings.Join(fans, ", "))
		}
	}
	return 0
}

// powercapDomains lists the powercap (RAPL) domain directory names under the
// class root, via the agent's powercap-list op. The daemon never builds a path.
func powercapDomains() []string {
	payload, err := agent.do("powercap-list")
	if err != nil {
		dedupedLog.logf("WARN: agent powercap list failed: %v", err)
		return nil
	}
	var domains []string
	for _, d := range strings.Split(payload, ";") {
		if d != "" {
			domains = append(domains, d)
		}
	}
	return domains
}

// listPowerCap implements the --list-powercap mode.
func listPowerCap() int {
	domains := powercapDomains()
	if len(domains) == 0 {
		fmt.Println("No powercap domains found.")
		return 0
	}
	fmt.Printf("Found %d powercap domain(s):\n", len(domains))
	for _, d := range domains {
		fmt.Printf("  powercap:%s\n", d)
	}
	fmt.Println("\nA fan's power: field takes one of these addresses (powercap:<domain>) to gate min-hold-w on its energy counter.")
	return 0
}

// readHardwareUUIDs returns every visible NVIDIA device's UUID, or nil when
// no device exists or the agent reports an error: the UUID check is then
// skipped (warned about) rather than fatal, so --read-config still previews on
// a machine without NVML GPUs.
func readHardwareUUIDs() []string {
	cards, err := collectUUIDs("")
	if err != nil {
		log.Printf("WARN: %v; skipping UUID check.", err)
		return nil
	}
	uuids := make([]string, len(cards))
	for i, card := range cards {
		uuids[i] = card.UUID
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
	os.Stdout.WriteString(renderCurvePreview(config, readHardwareUUIDs(), readHwmonDirs(config)))
	return 0
}

const usageText = `usage: curve-commander [--list-gpus | --list-hwmon | --list-powercap | --write-config | --read-config | --test-mode]

  (no flags)         run the daemon; reads config.yaml from the working
                     directory
  --port N           daemon mode: serve the GUI JSON API on 127.0.0.1:N
                     (default 21002)
  --disable-http     never serve the GUI JSON API
  --test-mode        interactive TUI to audition fan sound: every controllable
                     fan channel (GPU + hwmon pwm) as a row; type a speed %, or
                     step with +/-, and listen. Stop the daemon service first.
  --list-gpus        print each GPU's device index, name, UUID, fan count,
                     temperature, energy counter and supported power-limit
                     range, then exit.
  --list-hwmon       print every hwmon device under /sys/class/hwmon that
                     exposes pwm channels or temperature inputs, then exit.
  --list-powercap    print every powercap (RAPL) domain under
                     /sys/class/powercap: the addresses power: config fields
                     take (powercap:<domain>), then exit.
  -w, --write-config print a fully commented template config.yaml to stdout
                     with one fans: entry per detected GPU and per pwm-
                     controlled hwmon device under /sys/class/hwmon, filled
                     in from this system; redirect it to a file, e.g. > config.yaml.
  --read-config      read a config from stdin, validate it and print a fan
                     curve preview per fans: entry; e.g. --read-config < config.yaml.
  -h, --help         show this help
`

// resolveCommand maps CLI arguments to what run() should do. Unknown arguments
// are rejected so a typo fails loudly instead of silently starting the daemon.
func resolveCommand(args []string) string {
	if len(args) == 0 {
		return "daemon"
	}
	switch args[0] {
	case "--port":
		// Daemon mode with an API port override; run() parses the value.
		return "daemon"
	case "--disable-http":
		// Daemon mode without the GUI API; run() checks via httpDisabled.
		return "daemon"
	case "--list-gpus":
		return "list-gpus"
	case "--list-hwmon":
		return "list-hwmon"
	case "--list-powercap":
		return "list-powercap"
	case "-w", "--write-config":
		return "write-config"
	case "--read-config":
		return "read-config"
	case "--test-mode":
		return "test-mode"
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
# instead be a bare address: gpu:<uuid> | <hwmon-name>[@<device>]:tempN_input
# (@<device> is the bus address --list-hwmon prints; use it when several chips share a name)
# sources:
#   cpu:
#     hwmon: k10temp               # device name: contents of /sys/class/hwmon/hwmon*/name (--list-hwmon shows name→dir)
#     file: temp1_input            # temperature file in that device's dir
#     # smoothing: median          # mean or median (default median)
#     # power: powercap:intel-rapl:0
#                                 # RAPL energy counter gating min-hold-w (--list-powercap)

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
# Keyed by NVML UUID.
# gpus:
#   - uuid: GPU-...
#     # At or above this temperature the fans following this GPU go to 100%.
#     # Clamped below the hardware shutdown threshold when NVML reports one.
#     critical-temp: 88
#     # Terminate compute and graphics processes during emergency cooling.
#     # Only processes the daemon's user may signal: in --system mode the
#     # daemon is unprivileged, so processes owned by other users survive
#     # (each failed SIGTERM is logged as an ERROR).
#     kill-processes: false
#     # Power limit in watts; 0 leaves the card's limit untouched.
#     limit-power: 0

# --- optional multi-source mixing: one fan with several sources -------
# A fans: entry may mix temperature sources with an inputs: list: each input
# has its own source:, its own curve keys (curve:, gamma:
# temperature-ranges:, or curve-ref:), and its own floor-temperature: and
# min-hold-w:. Each input turns its source's temperature into a percentage
# through its own curve, and the fan runs at the highest percentage any input
# demands, meaning case fans can react to CPU or GPU, each source with its
# own idea of what counts as hot.
#
# With inputs: present, the flat source/curve
# keys (source:, curve-ref:, temperature-ranges:, curve:, gamma:,
# floor-temperature:, min-hold-w:) are a validation error: they move onto the
# inputs. Fan-level min-hold-s:, min-fan-speed:, fan-offset: and channels:
# still apply to the whole fan.
# fans:
#   - hwmon: it8686        # which fan headers this entry drives
#     channels: [1, 2]
#     inputs:
#       - source: k10temp:temp1_input   # the CPU's temperature, CPU curve
#         curve: scurve
#         temperature-ranges: [...]      # tuned for how CPUs climb
#       - source: gpu:GPU-...            # the GPU's temperature, its curve
#         curve: step
#         temperature-ranges: [...]      # tuned for how GPUs cook
# A gpu: entry's inputs may also mix in hwmon sources the same way.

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
	cards, err := collectUUIDs("GPU-UNREADABLE")
	if err != nil {
		log.Printf("WARN: %v; generating template without GPU entries.", err)
		cards = nil
	}
	hwmonFans := findHwmonPWMDevices()
	if len(cards) == 0 && len(hwmonFans) == 0 {
		log.Printf("FATAL: nothing manageable found: no NVIDIA devices and no pwm-controlled hwmon device under /sys/class/hwmon.")
		return 1
	}

	os.Stdout.WriteString(renderConfigTemplate(cards, hwmonFans))
	return 0
}

// listGPUs implements the --list-gpus mode: a read-only summary of each GPU,
// read through the agent.
func listGPUs() int {
	countText, err := agent.do("list-gpus")
	if err != nil {
		log.Printf("FATAL: %v", err)
		return 1
	}
	count, err := strconv.Atoi(countText)
	if err != nil {
		log.Printf("FATAL: agent reported a bad device count %q", countText)
		return 1
	}
	if count == 0 {
		fmt.Println("No NVIDIA devices found.")
		return 0
	}

	fmt.Printf("Found %d NVIDIA device(s).\n", count)
	for i := range count {
		fmt.Println()
		printGPUSummary(i)
	}
	return 0
}

// printGPUSummary prints the fields a config cares about for one GPU, each
// read through the agent.
func printGPUSummary(idx int) {
	uuid, name, fanCount, minMW, maxMW, curMW, err := gpuIdentity(idx)
	if err != nil {
		fmt.Printf("GPU %d: unavailable (%v)\n", idx, err)
		return
	}
	if name == "" {
		name = "<unknown>"
	}
	fmt.Printf("GPU %d: %s\n", idx, name)

	if uuid != "" {
		fmt.Printf("  uuid:        %s\n", uuid)
	} else {
		fmt.Printf("  uuid:        unavailable\n")
	}

	switch {
	case fanCount < 0:
		fmt.Printf("  fans:        unavailable\n")
	case fanCount <= 0:
		fmt.Println("  fans:        0 controllable")
	default:
		speeds := make([]string, fanCount)
		rpms := make([]string, fanCount)
		for f := range fanCount {
			if v, err := agent.do("gpu-fan-speed", strconv.Itoa(idx), strconv.Itoa(f)); err == nil {
				speeds[f] = v + "%"
			} else {
				speeds[f] = "?"
			}
			if v, err := agent.do("gpu-fan-rpm", strconv.Itoa(idx), strconv.Itoa(f)); err == nil {
				rpms[f] = v + " RPM"
			} else {
				rpms[f] = "?"
			}
		}
		fmt.Printf("  fans:        %d controllable (current: %s)\n", fanCount, strings.Join(speeds, ", "))
		fmt.Printf("  fan rpm:     %s\n", strings.Join(rpms, ", "))
	}

	if v, err := agent.do("gpu-temp", strconv.Itoa(idx)); err == nil {
		fmt.Printf("  temperature: %s\u00b0C\n", v)
	} else {
		fmt.Printf("  temperature: unavailable (%v)\n", err)
	}

	// The agent reports NVML's cumulative board energy counter in mJ; it
	// resets when the driver reloads.
	if v, err := agent.do("gpu-energy", strconv.Itoa(idx)); err == nil {
		if mj, aerr := strconv.ParseUint(strings.TrimSpace(v), 10, 64); aerr == nil {
			joules := float64(mj) / 1000
			fmt.Printf("  energy:      %.0f J (%.4f kWh) since driver load\n", joules, joules/3.6e6)
		} else {
			fmt.Printf("  energy:      unavailable (%v)\n", aerr)
		}
	} else {
		fmt.Printf("  energy:      unavailable (%v)\n", err)
	}

	if minMW >= 0 {
		current := ""
		if curMW >= 0 {
			current = fmt.Sprintf(" (current: %d W)", curMW/1000)
		}
		fmt.Printf("  power limit: %d-%d W supported%s\n", minMW/1000, maxMW/1000, current)
	} else {
		fmt.Printf("  power limit: unavailable\n")
	}
}

func run() int {
	cmd := resolveCommand(os.Args[1:])
	switch cmd {
	case "help":
		fmt.Print(usageText)
		return 0
	case "unknown":
		fmt.Fprintf(os.Stderr, "unknown argument %q\n\n%s\n", os.Args[1], usageText)
		return 2
	}

	// A bad --port is a usage error: fail before dialing the agent.
	port := defaultAPIPort
	if cmd == "daemon" {
		var err error
		port, err = apiPort(os.Args[1:])
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 2
		}
	}

	setupLogging()

	// Every mode touches hardware, and this daemon never does: it dials the
	// root agent and sends every read and write through it.
	var err error
	agent, err = dialAgent(agentSocketPath(), agentInitTimeout, agentInitRetryInterval)
	if err != nil {
		if errors.Is(err, os.ErrPermission) {
			log.Printf("FATAL: cannot connect to the hardware agent on %s: %v; run as a user that may connect to it (see the agent's --socket-user)", agentSocketPath(), err)
		} else {
			log.Printf("FATAL: unable to reach the hardware agent on %s: %v", agentSocketPath(), err)
			log.Printf("FATAL: start the agent first, as root: curve-commander-agent")
		}
		return 1
	}
	defer agent.Close()

	switch cmd {
	case "list-gpus":
		return listGPUs()
	case "list-hwmon":
		return listHwmon()
	case "list-powercap":
		return listPowerCap()
	case "write-config":
		return writeConfigTemplate()
	case "read-config":
		return readConfigPreview()
	case "test-mode":
		return runTestMode()
	}

	// "Logging setup complete" belongs to the long-running monitor only:
	// one-shot modes speak in fmt.Printf and never log.
	log.Println("INFO: Logging setup complete (journald).")

	configPath := "config.yaml"
	data, err := os.ReadFile(configPath)
	if err != nil {
		log.Printf("FATAL: failed to load config %s: %v", configPath, err)
		return 1
	}
	initial, err := bringUp(data, nil)
	if err != nil {
		log.Printf("FATAL: failed to load config %s: %v", configPath, err)
		return 1
	}

	// The live fleet: a hot reload swaps it between monitoring cycles.
	var live atomic.Pointer[fleet]
	live.Store(initial)

	// The GUI's HTTP surface, loopback only;
	// --disable-http turns the whole surface off.
	if !httpDisabled(os.Args[1:]) {
		if err := startAPI(&live, configPath, port); err != nil {
			log.Printf("FATAL: %v", err)
			return 1
		}
	}

	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)

	stopChan := make(chan struct{})
	go func() {
		stopping := false
		for {
			sig := <-sigChan
			if sig == syscall.SIGHUP {
				if stopping {
					log.Printf("WARN: Ignoring SIGHUP during shutdown.")
					continue
				}
				hotReloadConfig(configPath, &live)
				continue
			}
			if !stopping {
				log.Printf("INFO: Received signal %v, initiating graceful shutdown...", sig)
				stopping = true
				close(stopChan)
			}
			sig = <-sigChan
			log.Printf("WARN: Received second signal %v during shutdown; attempting best-effort cleanup, then forcing exit.", sig)
			// Best effort: restore fans to automatic control so the GPUs aren't left
			// in MANUAL policy at the last commanded speed. Wait for any in-flight
			// monitoring cycle to finish first, so no hardware request is in flight
			// when the fans are released. If the agent or driver is wedged mid-call
			// the lock is never released and we hang here, SIGKILL (kill -9) remains
			// the only hard escape.
			cur := live.Load()
			cur.state.agentMu.Lock()
			resetFansToAuto(cur.config, cur.state)
			os.Exit(1)
		}
	}()

	runMonitoringLoop(&live, stopChan)

	// Note: power limits are intentionally NOT reset on shutdown.
	cur := live.Load()
	resetFansToAuto(cur.config, cur.state)

	log.Println("INFO: Graceful shutdown complete.")
	return 0
}

func main() {
	os.Exit(run())
}
