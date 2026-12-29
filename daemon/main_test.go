package main

import (
	"bytes"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/tmc/lib/nvidia/nvml"
)

// The --write-config template is hand-written YAML: this guards that it stays
// a config the daemon actually accepts (parsing + validation + defaults).
func TestWriteConfigTemplateRoundTrip(t *testing.T) {
	// The temp-less device exercises the template's source fallback: the
	// guessed source must still be syntactically valid YAML.
	hwmon := []pwmFanDevice{
		{Name: "it8686_80060607", Channels: []int{1, 4}, TempFile: "temp1_input"},
		{Name: "pwmless", Channels: []int{2}, TempFile: ""},
	}
	// The last card has an unknown fan count (0): its example falls back.
	cards := []gpuCardInfo{
		{UUID: "GPU-test-01", FanCount: 2},
		{UUID: "GPU-test-02", FanCount: 3},
		{UUID: "GPU-test-03", FanCount: 0},
	}
	text := renderConfigTemplate(cards, hwmon)

	// Every detected GPU must appear, exactly once, as a real entry.
	if got := strings.Count(text, "- gpu: GPU-test-01"); got != 1 {
		t.Fatalf("template contains %d entries for the first UUID, want 1", got)
	}
	if !strings.Contains(text, "- gpu: GPU-test-02") {
		t.Fatal("template is missing the second UUID entry")
	}
	// The fan-offset example must carry one value per detected fan.
	if !strings.Contains(text, "# fan-offset: [-1, 4]\n") {
		t.Fatal("2-fan card should get the generic [-1, 4] fan-offset example")
	}
	if !strings.Contains(text, "# fan-offset: [-1, 4, -1]") {
		t.Fatal("3-fan card is missing its per-fan fan-offset example")
	}
	// Every detected pwm hwmon device must appear, with its channels and source.
	if got := strings.Count(text, "- hwmon: it8686_80060607"); got != 1 {
		t.Fatalf("template contains %d entries for the hwmon device, want 1", got)
	}
	if !strings.Contains(text, "source: it8686_80060607:temp1_input") {
		t.Fatal("template is missing the hwmon source line")
	}

	configPath := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(configPath, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	config, err := loadConfiguration(configPath)
	if err != nil {
		t.Fatalf("rendered template failed to load: %v\n%s", err, text)
	}
	if config.TimeToUpdate != 1000 || config.SensorSamples != 1 || len(config.Fans) != 5 || len(config.Fans[0].Inputs[0].TemperatureRanges) != 4 {
		t.Fatalf("unexpected template config: %+v", config)
	}
	// The commented-out hysteresis overrides must default to inheriting the
	// plain hysteresis, not to nil-broken behavior.
	if got := config.Fans[0].Inputs[0].TemperatureRanges[0].hysteresisUp(); got != 3 {
		t.Fatalf("hysteresisUp() = %d, want 3", got)
	}
	// The hwmon entries carry their detected channels and addressable source.
	if f := config.Fans[3]; f.Hwmon == nil || *f.Hwmon != "it8686_80060607" || !reflect.DeepEqual(f.Channels, []int{1, 4}) {
		t.Fatalf("hwmon fans[3] = %+v, want it8686_80060607 channels [1 4]", f)
	}
	if f := config.Fans[4]; f.Hwmon == nil || *f.Hwmon != "pwmless" || !reflect.DeepEqual(f.Channels, []int{2}) {
		t.Fatalf("hwmon fans[4] = %+v, want pwmless channels [2]", f)
	}
}

// The --write-config hwmon scan must count only real pwmN control files and
// only devices that expose them: pwm1_enable/_mode/_freq are not channels,
// temp-only devices are skipped, duplicate names collapse to the first.
func TestFindHwmonPWMDevices_FakeTree(t *testing.T) {
	dir := useFakeHwmonRoot(t)
	mk := func(dirname, name string, files ...string) {
		sub := filepath.Join(dir, dirname)
		if err := os.Mkdir(sub, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", sub, err)
		}
		if err := os.WriteFile(filepath.Join(sub, "name"), []byte(name+"\n"), 0o644); err != nil {
			t.Fatalf("writing name: %v", err)
		}
		for _, f := range files {
			if err := os.WriteFile(filepath.Join(sub, f), []byte("0\n"), 0o644); err != nil {
				t.Fatalf("writing %s: %v", f, err)
			}
		}
	}
	// SuperIO-like: out-of-order channels, decoys that must not count, temps.
	mk("hwmon0", "it8686_80060607",
		"pwm2", "pwm1", "pwm1_enable", "pwm1_mode", "pwm2_freq", "pwm1_auto_point1_temp",
		"temp1_input", "temp3_input", "temp1_label", "fan1_input")
	// Temp-only device (jc42-like): no pwm files, must be skipped.
	mk("hwmon1", "jc42-i2c-0", "temp1_input")
	// Nameless device with pwm files: can never be addressed, must be skipped.
	mk("hwmon2", "", "pwm1")
	// Duplicate name of hwmon0: collapsed to the first directory.
	mk("hwmon3", "it8686_80060607", "pwm1")

	devices := findHwmonPWMDevices()
	if len(devices) != 1 {
		t.Fatalf("findHwmonPWMDevices = %+v, want exactly the one pwm device", devices)
	}
	dev := devices[0]
	if dev.Name != "it8686_80060607" {
		t.Errorf("Name = %q", dev.Name)
	}
	if !reflect.DeepEqual(dev.Channels, []int{1, 2}) {
		t.Errorf("Channels = %v, want sorted [1 2]", dev.Channels)
	}
	if dev.TempFile != "temp1_input" {
		t.Errorf("TempFile = %q, want the lowest-numbered tempN_input", dev.TempFile)
	}
	if !reflect.DeepEqual(dev.Fans, []int{1}) {
		t.Errorf("Fans = %v, want sorted [1] from fan1_input", dev.Fans)
	}

	// scanHwmonDevices (the --list-hwmon view) is broader: every directory
	// with pwm or temp files, in directory order, nameless included.
	all := scanHwmonDevices()
	if len(all) != 4 {
		t.Fatalf("scanHwmonDevices = %+v, want all 4 device dirs", all)
	}
	if all[0].Dir != "hwmon0" || all[1].Dir != "hwmon1" || all[2].Dir != "hwmon2" || all[3].Dir != "hwmon3" {
		t.Errorf("scanHwmonDevices dirs out of order: %+v", all)
	}
	if all[1].Name != "jc42-i2c-0" || len(all[1].Channels) != 0 || len(all[1].Temps) != 1 {
		t.Errorf("temp-only device scanned wrong: %+v", all[1])
	}
	if all[2].Name != "" || len(all[2].Channels) != 1 {
		t.Errorf("nameless pwm device scanned wrong: %+v", all[2])
	}

	// A missing class path yields no devices, not a panic.
	setFakeHwmonRoot(t, filepath.Join(dir, "does-not-exist"))
	if got := findHwmonPWMDevices(); len(got) != 0 {
		t.Errorf("findHwmonPWMDevices on a missing tree = %+v, want empty", got)
	}
}

func TestResolveCommand(t *testing.T) {
	tests := []struct {
		name string
		args []string
		want string
	}{
		{"no args runs the daemon", nil, "daemon"},
		{"empty args runs the daemon", []string{}, "daemon"},
		{"--list-gpus", []string{"--list-gpus"}, "list-gpus"},
		{"--port alone is daemon mode", []string{"--port"}, "daemon"},
		{"--list-hwmon", []string{"--list-hwmon"}, "list-hwmon"},
		{"--test-mode", []string{"--test-mode"}, "test-mode"},
		{"-w", []string{"-w"}, "write-config"},
		{"--write-config", []string{"--write-config"}, "write-config"},
		{"-h", []string{"-h"}, "help"},
		{"--help", []string{"--help"}, "help"},
		{"misspelled flag is rejected", []string{"--list-gpus2"}, "unknown"},
		{"stray word is rejected", []string{"daemon"}, "unknown"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := resolveCommand(tt.args); got != tt.want {
				t.Errorf("resolveCommand(%v) = %q, want %q", tt.args, got, tt.want)
			}
		})
	}
}

func standardRanges() []TemperatureRange {
	return []TemperatureRange{
		{MinTemperature: 0, MaxTemperature: 40, FanSpeed: 30, Hysteresis: 3},
		{MinTemperature: 40, MaxTemperature: 60, FanSpeed: 40, Hysteresis: 3},
		{MinTemperature: 60, MaxTemperature: 80, FanSpeed: 70, Hysteresis: 3},
		{MinTemperature: 80, MaxTemperature: 100, FanSpeed: 100, Hysteresis: 3},
	}
}

func TestGetFanSpeedForTemperature_BasicRangeMatching(t *testing.T) {
	ranges := standardRanges()

	tests := []struct {
		name      string
		temp      int
		prevSpeed int
		expected  int
	}{
		{"Temp 30 in first range", 30, 30, 30},
		{"Temp 50 in second range", 50, 40, 40},
		{"Temp 70 in third range", 70, 70, 70},
		{"Temp 90 in fourth range", 90, 100, 100},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := getFanSpeedForTemperature(tt.temp, tt.prevSpeed, ranges)
			if result != tt.expected {
				t.Errorf("getFanSpeedForTemperature(%d, %d) = %d, want %d", tt.temp, tt.prevSpeed, result, tt.expected)
			}
		})
	}
}

func TestGetFanSpeedForTemperature_BoundaryConditions(t *testing.T) {
	ranges := standardRanges()

	tests := []struct {
		name      string
		temp      int
		prevSpeed int
		expected  int
	}{
		{"Temp exactly 40 (boundary)", 40, 30, 30},
		{"Temp exactly 60 (boundary)", 60, 40, 40},
		{"Temp exactly 80 (boundary)", 80, 70, 70},
		{"Temp exactly 100 (boundary)", 100, 100, 100},
		{"Temp exactly 0 (lower boundary)", 0, 30, 30},
		{"Temp exactly 0 with unmapped prevSpeed", 0, 99, 30},
		{"Temp 40 with unmapped prevSpeed (min-inclusive)", 40, 99, 40},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := getFanSpeedForTemperature(tt.temp, tt.prevSpeed, ranges)
			if result != tt.expected {
				t.Errorf("getFanSpeedForTemperature(%d, %d) = %d, want %d", tt.temp, tt.prevSpeed, result, tt.expected)
			}
		})
	}
}

func TestGetFanSpeedForTemperature_HysteresisCooling(t *testing.T) {
	ranges := standardRanges()

	tests := []struct {
		name      string
		temp      int
		prevSpeed int
		expected  int
	}{
		{"Cooling blocked: 39C with speed 40%", 39, 40, 40},
		{"Cooling blocked: 38C with speed 40%", 38, 40, 40},
		{"Cooling allowed: 37C with speed 40%", 37, 40, 30},
		{"Cooling allowed: 36C with speed 40%", 36, 40, 30},
		{"Cooling blocked: 59C with speed 70%", 59, 70, 70},
		{"Cooling allowed: 57C with speed 70%", 57, 70, 40},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := getFanSpeedForTemperature(tt.temp, tt.prevSpeed, ranges)
			if result != tt.expected {
				t.Errorf("getFanSpeedForTemperature(%d, %d) = %d, want %d", tt.temp, tt.prevSpeed, result, tt.expected)
			}
		})
	}
}

func TestGetFanSpeedForTemperature_HysteresisHeating(t *testing.T) {
	ranges := standardRanges()

	tests := []struct {
		name      string
		temp      int
		prevSpeed int
		expected  int
	}{
		{"Heating blocked: 41C with speed 30%", 41, 30, 30},
		{"Heating blocked: 42C with speed 30%", 42, 30, 30},
		{"Heating blocked: 43C with speed 30%", 43, 30, 30},
		{"Heating allowed: 44C with speed 30%", 44, 30, 40},
		{"Heating allowed: 50C with speed 30%", 50, 30, 40},
		{"Heating blocked: 61C with speed 40%", 61, 40, 40},
		{"Heating allowed: 64C with speed 40%", 64, 40, 70},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := getFanSpeedForTemperature(tt.temp, tt.prevSpeed, ranges)
			if result != tt.expected {
				t.Errorf("getFanSpeedForTemperature(%d, %d) = %d, want %d", tt.temp, tt.prevSpeed, result, tt.expected)
			}
		})
	}
}

func TestGetFanSpeedForTemperature_EmptyRanges(t *testing.T) {
	result := getFanSpeedForTemperature(50, 40, []TemperatureRange{})
	if result != 40 {
		t.Errorf("Empty ranges: got %d, want 40 (prevSpeed)", result)
	}

	result = getFanSpeedForTemperature(50, 40, nil)
	if result != 40 {
		t.Errorf("Nil ranges: got %d, want 40 (prevSpeed)", result)
	}
}

func TestGetFanSpeedForTemperature_UnknownPrevSpeed(t *testing.T) {
	ranges := standardRanges()

	tests := []struct {
		name      string
		temp      int
		prevSpeed int
		expected  int
	}{
		{"Unknown speed 50%, temp in range 2", 50, 50, 40},
		{"Unknown speed 99%, temp in range 1", 30, 99, 30},
		{"Unknown speed 0%, temp in range 3", 70, 0, 70},
		{"Unknown speed 15%, temp in range 4", 90, 15, 100},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := getFanSpeedForTemperature(tt.temp, tt.prevSpeed, ranges)
			if result != tt.expected {
				t.Errorf("getFanSpeedForTemperature(%d, %d) = %d, want %d", tt.temp, tt.prevSpeed, result, tt.expected)
			}
		})
	}
}

func TestGetFanSpeedForTemperature_TempOutOfRange(t *testing.T) {
	ranges := standardRanges()

	// The last range is open above ([min, +inf)), so temps above its max
	// still map to it. Temps below the first range's min match no range and
	// hold prevSpeed.
	tests := []struct {
		name      string
		temp      int
		prevSpeed int
		expected  int
	}{
		{"Temp below all ranges: -10C holds prevSpeed", -10, 40, 40},
		{"Temp above all ranges: 150C maps to last range", 150, 40, 100},
		{"Temp way above: 250C maps to last range", 250, 70, 100},
		{"Temp above all ranges with unmapped prevSpeed", 150, 99, 100},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := getFanSpeedForTemperature(tt.temp, tt.prevSpeed, ranges)
			if result != tt.expected {
				t.Errorf("getFanSpeedForTemperature(%d, %d) = %d, want %d", tt.temp, tt.prevSpeed, result, tt.expected)
			}
		})
	}
}

func TestGetFanSpeedForTemperature_MultiRangeJump(t *testing.T) {
	ranges := standardRanges()

	tests := []struct {
		name      string
		temp      int
		prevSpeed int
		expected  int
	}{
		{"Jump up: 30C->90C from 30%", 90, 30, 100},
		{"Jump up: 30C->70C from 30%", 70, 30, 70},
		{"Jump down: 90C->30C from 100%", 30, 100, 30},
		{"Jump down: 90C->50C from 100%", 50, 100, 40},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := getFanSpeedForTemperature(tt.temp, tt.prevSpeed, ranges)
			if result != tt.expected {
				t.Errorf("getFanSpeedForTemperature(%d, %d) = %d, want %d", tt.temp, tt.prevSpeed, result, tt.expected)
			}
		})
	}
}

func TestGetFanSpeedForTemperature_ZeroHysteresis(t *testing.T) {
	ranges := []TemperatureRange{
		{MinTemperature: 0, MaxTemperature: 50, FanSpeed: 30, Hysteresis: 0},
		{MinTemperature: 50, MaxTemperature: 100, FanSpeed: 70, Hysteresis: 0},
	}

	tests := []struct {
		name      string
		temp      int
		prevSpeed int
		expected  int
	}{
		{"Cross boundary up immediately", 51, 30, 70},
		{"At boundary 50 belongs to the range starting there", 50, 70, 70},
		{"Cross boundary down immediately", 49, 70, 30},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := getFanSpeedForTemperature(tt.temp, tt.prevSpeed, ranges)
			if result != tt.expected {
				t.Errorf("getFanSpeedForTemperature(%d, %d) = %d, want %d", tt.temp, tt.prevSpeed, result, tt.expected)
			}
		})
	}
}

func TestGetFanSpeedForTemperature_DuplicateFanSpeed(t *testing.T) {
	ranges := []TemperatureRange{
		{MinTemperature: 0, MaxTemperature: 40, FanSpeed: 30, Hysteresis: 3},
		{MinTemperature: 40, MaxTemperature: 60, FanSpeed: 30, Hysteresis: 5},
		{MinTemperature: 60, MaxTemperature: 100, FanSpeed: 70, Hysteresis: 3},
	}

	tests := []struct {
		name      string
		temp      int
		prevSpeed int
		expected  int
	}{
		{"Correct hysteresis blocks: 63C stays at 30%", 63, 30, 30},
		{"Correct hysteresis allows: 66C transitions to 70%", 66, 30, 70},
		{"Temp in first duplicate range stays", 35, 30, 30},
		{"Temp in second duplicate range stays", 50, 30, 30},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := getFanSpeedForTemperature(tt.temp, tt.prevSpeed, ranges)
			if result != tt.expected {
				t.Errorf("getFanSpeedForTemperature(%d, %d) = %d, want %d", tt.temp, tt.prevSpeed, result, tt.expected)
			}
		})
	}
}

func TestLoadConfig_YAMLSpecifics(t *testing.T) {
	// Behaviors specific to YAML that the config format has; pinned so a
	// future parser swap can't change them silently.
	t.Run("duplicate keys are rejected", func(t *testing.T) {
		if _, err := loadConfiguration(createTempConfig(t, "update-ms: 5\nupdate-ms: 9\n")); err == nil {
			t.Error("expected error for duplicate keys, got nil")
		}
	})

	t.Run("YAML 1.1 style booleans work", func(t *testing.T) {
		for _, v := range []string{"yes", "Yes", "on", "ON", "True", "TRUE"} {
			content := fmt.Sprintf("update-ms: 5\ngpus:\n  - uuid: GPU-test-0001\n    kill-processes: %s\nfans:\n  - gpu: GPU-test-0001\n    temperature-ranges:\n      - max: 100\n        fan: 50\n        hysteresis: 3", v)
			config, err := loadConfiguration(createTempConfig(t, content))
			if err != nil {
				t.Fatalf("kill-processes: %s: loadConfiguration failed: %v", v, err)
			}
			if !config.GPUs[0].KillProcesses {
				t.Errorf("kill-processes: %s did not parse as true", v)
			}
		}
	})

	t.Run("anchors and aliases expand", func(t *testing.T) {
		// DRY via plain YAML anchors: one range list shared by every GPU.
		content := `update-ms: 5
default-ranges: &ranges
  - max: 40
    fan: 30
    hysteresis: 3
  - max: 100
    fan: 100
    hysteresis: 3
fans:
  - gpu: GPU-test-0001
    temperature-ranges: *ranges
  - gpu: GPU-test-0002
    temperature-ranges: *ranges
`
		config, err := loadConfiguration(createTempConfig(t, content))
		if err != nil {
			t.Fatalf("loadConfiguration failed: %v", err)
		}
		for _, g := range config.Fans {
			if len(g.Inputs) != 1 {
				t.Fatalf("fan has %d inputs, want 1", len(g.Inputs))
			}
			if ranges := g.Inputs[0].TemperatureRanges; len(ranges) != 2 || ranges[1].MaxTemperature != 100 {
				t.Errorf("alias did not expand into temperature-ranges: %+v", ranges)
			}
		}
	})
}

func TestLoadConfiguration_NamesWithSpacesAndUTF8(t *testing.T) {
	// Fan names, curve (graph) names and source names are free text: spaces
	// and non-ASCII must survive. Curve names are YAML map keys and source
	// names are the inputs' source: lookup key, so all three forms are
	// pinned here against the parser.
	content := "update-ms: 5\n" +
		"sources:\n" +
		"  my sensor \U0001F321:\n" +
		"    hwmon: fakefan\n" +
		"    file: temp1_input\n" +
		"curves:\n" +
		"  my curve \U0001F4C8:\n" +
		"    temperature-ranges:\n" +
		"      - max: 80\n" +
		"        fan: 50\n" +
		"fans:\n" +
		"  - hwmon: fakefan\n" +
		"    name: \"\U0001F525 front fan \u00E9 \"\n" +
		"    channels: [1]\n" +
		"    inputs:\n" +
		"      - source: my sensor \U0001F321\n" +
		"        curve-ref: my curve \U0001F4C8\n"
	config, err := loadConfiguration(createTempConfig(t, content))
	if err != nil {
		t.Fatalf("loadConfiguration failed: %v", err)
	}
	if len(config.Fans) != 1 {
		t.Fatalf("got %d fans, want 1", len(config.Fans))
	}
	// The quoted fan name keeps its trailing space verbatim.
	if got := config.Fans[0].Name; got != "\U0001F525 front fan \u00E9 " {
		t.Errorf("fan name = %q, want the spaces and UTF-8 preserved", got)
	}
	// The curve-ref by a spaced, UTF-8 name expanded into the input's ranges.
	in := config.Fans[0].Inputs[0]
	if len(in.TemperatureRanges) != 1 || in.TemperatureRanges[0].MaxTemperature != 80 {
		t.Errorf("curve-ref did not expand: %+v", in.TemperatureRanges)
	}
	// The source resolved by its spaced, UTF-8 name.
	if in.sourceIdx < 0 {
		t.Errorf("source %q did not resolve (sourceIdx = %d)", "my sensor \U0001F321", in.sourceIdx)
	}
}

func TestLoadConfiguration_InvalidYAML(t *testing.T) {
	// "a: b: c" is a YAML syntax error: mapping values are not allowed in this context.
	_, err := loadConfiguration(createTempConfig(t, "update-ms: 5: 6"))
	if err == nil {
		t.Error("Expected error for invalid YAML, got nil")
	}
}

func createTempConfig(t *testing.T, content string) string {
	tmpDir := t.TempDir()
	configPath := filepath.Join(tmpDir, "config.yaml")
	err := os.WriteFile(configPath, []byte(content), 0644)
	if err != nil {
		t.Fatalf("Failed to write test config: %v", err)
	}
	return configPath
}

func TestLoadConfiguration_ValidConfig(t *testing.T) {
	content := `update-ms: 10
fans:
  - gpu: GPU-test-0001
    temperature-ranges:
      - max: 100
        fan: 50
        hysteresis: 3`
	configPath := createTempConfig(t, content)

	config, err := loadConfiguration(configPath)
	if err != nil {
		t.Fatalf("loadConfiguration failed: %v", err)
	}

	if config.TimeToUpdate != 10 {
		t.Errorf("TimeToUpdate = %d, want 10", config.TimeToUpdate)
	}
}

func TestLoadConfiguration_ZeroTimeToUpdate(t *testing.T) {
	content := `update-ms: 0
fans:
  - gpu: GPU-test-0001
    temperature-ranges:
      - max: 100
        fan: 50
        hysteresis: 3`
	configPath := createTempConfig(t, content)

	config, err := loadConfiguration(configPath)
	if err != nil {
		t.Fatalf("loadConfiguration failed: %v", err)
	}

	if config.TimeToUpdate != 1000 {
		t.Errorf("TimeToUpdate = %d, want 1000 (default)", config.TimeToUpdate)
	}
}

func TestLoadConfiguration_NegativeTimeToUpdate(t *testing.T) {
	content := `update-ms: -10
fans:
  - gpu: GPU-test-0001
    temperature-ranges:
      - max: 100
        fan: 50
        hysteresis: 3`
	configPath := createTempConfig(t, content)

	config, err := loadConfiguration(configPath)
	if err != nil {
		t.Fatalf("loadConfiguration failed: %v", err)
	}

	if config.TimeToUpdate != 1000 {
		t.Errorf("TimeToUpdate = %d, want 1000 (default)", config.TimeToUpdate)
	}
}

func TestLoadConfiguration_SensorSamplesDefaults(t *testing.T) {
	// Absent or negative sensor-samples both mean 1 (no smoothing).
	for _, content := range []string{
		"update-ms: 5",
		"update-ms: 5\nsensor-samples: -3",
	} {
		content += "\nfans:\n  - gpu: GPU-test-0001\n    temperature-ranges:\n      - max: 100\n        fan: 50"
		config, err := loadConfiguration(createTempConfig(t, content))
		if err != nil {
			t.Fatalf("loadConfiguration failed: %v", err)
		}
		if config.SensorSamples != 1 {
			t.Errorf("SensorSamples = %d, want 1", config.SensorSamples)
		}
	}
}

func TestSamplingGap(t *testing.T) {
	tests := []struct {
		name     string
		windowMs int
		samples  int
		want     time.Duration
	}{
		{"evenly spread across the window", 1000, 4, 250 * time.Millisecond},
		{"floor clamps over-sampling", 1000, 1000, 10 * time.Millisecond},
		{"floor clamps a tiny window", 5, 2, 10 * time.Millisecond},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := samplingGap(tt.windowMs, tt.samples); got != tt.want {
				t.Errorf("samplingGap(%d, %d) = %v, want %v", tt.windowMs, tt.samples, got, tt.want)
			}
		})
	}
}

func TestLoadConfiguration_MinFanSpeedClamped(t *testing.T) {
	tests := []struct {
		name string
		set  int
		want int
	}{
		{"negative clamps to 0", -30, 0},
		{"above 100 clamps to 100", 140, 100},
		{"in range untouched", 45, 45},
		{"unset defaults to 0", 0, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			content := fmt.Sprintf(`update-ms: 5
fans:
  - gpu: GPU-test-0001
    min-fan-speed: %d
    temperature-ranges:
      - max: 100
        fan: 50
        hysteresis: 3`, tt.set)
			config, err := loadConfiguration(createTempConfig(t, content))
			if err != nil {
				t.Fatalf("loadConfiguration failed: %v", err)
			}
			if config.Fans[0].MinFanSpeed != tt.want {
				t.Errorf("MinFanSpeed = %d, want %d", config.Fans[0].MinFanSpeed, tt.want)
			}
		})
	}
}

func TestLoadConfiguration_MissingFile(t *testing.T) {
	_, err := loadConfiguration("/nonexistent/config.yaml")
	if err == nil {
		t.Error("Expected error for missing file, got nil")
	}
}

func TestLoadConfiguration_CriticalTemp(t *testing.T) {
	tests := []struct {
		name  string
		field string // the critical-temp YAML line; empty omits the key
		want  int
	}{
		{"explicit value is kept", "    critical-temp: 95", 95},
		{"unset defaults", "", defaultCriticalTemp},
		{"zero defaults", "    critical-temp: 0", defaultCriticalTemp},
		{"negative defaults", "    critical-temp: -50", defaultCriticalTemp},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fieldLine := ""
			if tt.field != "" {
				fieldLine = tt.field + "\n"
			}
			content := fmt.Sprintf("update-ms: 5\ngpus:\n  - uuid: GPU-test-0001\n%s", fieldLine)
			config, err := loadConfiguration(createTempConfig(t, content))
			if err != nil {
				t.Fatalf("loadConfiguration failed: %v", err)
			}
			if config.GPUs[0].CriticalTemp != tt.want {
				t.Errorf("CriticalTemp = %d, want %d", config.GPUs[0].CriticalTemp, tt.want)
			}
		})
	}
}

func TestClampCriticalTempToHardware(t *testing.T) {
	tests := []struct {
		name     string
		critical int
		slowdown int
		shutdown int
		expected int
	}{
		{"Unsupported thresholds leave critical unchanged", 90, 0, 0, 90},
		{"Critical below shutdown unchanged", 70, 0, 96, 70},
		{"Critical equal to shutdown clamped", 96, 0, 96, 95},
		{"Critical above shutdown clamped", 105, 0, 96, 95},
		{"Slowdown alone never clamps", 97, 96, 0, 97},
		{"Slowdown and shutdown: shutdown wins", 105, 96, 101, 100},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := clampCriticalTempToHardware(tt.critical, tt.slowdown, tt.shutdown)
			if got != tt.expected {
				t.Errorf("clampCriticalTempToHardware(%d, %d, %d) = %d, want %d",
					tt.critical, tt.slowdown, tt.shutdown, got, tt.expected)
			}
		})
	}
}

func TestLoadConfiguration_EmptyRanges(t *testing.T) {
	content := `update-ms: 5
fans:
  - gpu: GPU-test-0001`
	configPath := createTempConfig(t, content)

	_, err := loadConfiguration(configPath)
	if err == nil {
		t.Error("Expected error for empty temperature-ranges, got nil")
	}
}

func TestLoadConfiguration_DecreasingMaxTemperature(t *testing.T) {
	// Range bounds are derived from max alone, so a decreasing
	// max is the only "inverted range" left to reject.
	content := `update-ms: 5
fans:
  - gpu: GPU-test-0001
    temperature-ranges:
      - max: 40
        fan: 50
        hysteresis: 3
      - max: 30
        fan: 70
        hysteresis: 3`
	configPath := createTempConfig(t, content)

	_, err := loadConfiguration(configPath)
	if err == nil {
		t.Error("Expected error for decreasing max, got nil")
	}
}

func TestLoadConfiguration_FanSpeedAbove100(t *testing.T) {
	content := `update-ms: 5
fans:
  - gpu: GPU-test-0001
    temperature-ranges:
      - max: 100
        fan: 150
        hysteresis: 3`
	configPath := createTempConfig(t, content)

	_, err := loadConfiguration(configPath)
	if err == nil {
		t.Error("Expected error for fan > 100, got nil")
	}
}

func TestLoadConfiguration_NegativeFanSpeed(t *testing.T) {
	content := `update-ms: 5
fans:
  - gpu: GPU-test-0001
    temperature-ranges:
      - max: 100
        fan: -10
        hysteresis: 3`
	configPath := createTempConfig(t, content)

	_, err := loadConfiguration(configPath)
	if err == nil {
		t.Error("Expected error for negative fan, got nil")
	}
}

func TestLoadConfiguration_NegativeHysteresis(t *testing.T) {
	content := `update-ms: 5
fans:
  - gpu: GPU-test-0001
    temperature-ranges:
      - max: 100
        fan: 50
        hysteresis: -5`
	configPath := createTempConfig(t, content)

	_, err := loadConfiguration(configPath)
	if err == nil {
		t.Error("Expected error for negative hysteresis, got nil")
	}
}

func TestLoadConfiguration_ValidPowerLimits(t *testing.T) {
	content := `update-ms: 5
gpus:
  - uuid: GPU-test-0001
    limit-power: 250
  - uuid: GPU-test-0002
    limit-power: 300`
	configPath := createTempConfig(t, content)

	config, err := loadConfiguration(configPath)
	if err != nil {
		t.Fatalf("loadConfiguration failed: %v", err)
	}

	if len(config.GPUs) != 2 {
		t.Fatalf("GPUs length = %d, want 2", len(config.GPUs))
	}
	if config.GPUs[0].PowerLimitW != 250 {
		t.Errorf("gpus[0] PowerLimitW = %d, want 250", config.GPUs[0].PowerLimitW)
	}
	if config.GPUs[1].PowerLimitW != 300 {
		t.Errorf("gpus[1] PowerLimitW = %d, want 300", config.GPUs[1].PowerLimitW)
	}
}

func TestLoadConfiguration_PowerLimitZeroW(t *testing.T) {
	// limit-power: 0 (or omitted) means "leave the card's limit alone":
	// valid, not an error.
	content := `update-ms: 5
gpus:
  - uuid: GPU-test-0001
    limit-power: 0`
	configPath := createTempConfig(t, content)

	config, err := loadConfiguration(configPath)
	if err != nil {
		t.Fatalf("loadConfiguration failed: %v", err)
	}
	if config.GPUs[0].PowerLimitW != 0 {
		t.Errorf("PowerLimitW = %d, want 0 (power management off)", config.GPUs[0].PowerLimitW)
	}
}

func TestLoadConfiguration_PowerLimitNegativeW(t *testing.T) {
	content := `update-ms: 5
gpus:
  - uuid: GPU-test-0001
    limit-power: -100`
	configPath := createTempConfig(t, content)

	_, err := loadConfiguration(configPath)
	if err == nil {
		t.Error("Expected error for negative limit-power, got nil")
	}
}

func TestLoadConfiguration_EmptyConfig(t *testing.T) {
	// Only explicitly configured fans/card actions are ever managed, so a
	// config with no fans: and no gpus: entries is a misconfiguration.
	content := `update-ms: 5`
	configPath := createTempConfig(t, content)

	_, err := loadConfiguration(configPath)
	if err == nil {
		t.Error("Expected error for empty config, got nil")
	}
}

func TestLoadConfiguration_DuplicateUUID(t *testing.T) {
	content := `update-ms: 5
gpus:
  - uuid: GPU-test-0001
    critical-temp: 90
  - uuid: GPU-test-0001
    critical-temp: 85`
	configPath := createTempConfig(t, content)

	_, err := loadConfiguration(configPath)
	if err == nil {
		t.Error("Expected error for duplicate uuid, got nil")
	}
}

func TestLoadConfiguration_EmptyUUID(t *testing.T) {
	content := `update-ms: 5
gpus:
  - critical-temp: 90`
	configPath := createTempConfig(t, content)

	_, err := loadConfiguration(configPath)
	if err == nil {
		t.Error("Expected error for empty uuid, got nil")
	}
}

func ptrInt(v int) *int { return &v }

func TestGetFanSpeedForTemperature_AsymmetricHysteresis(t *testing.T) {
	// Rising requires exceeding max + hysteresis-up (5); falling switches
	// immediately because hysteresis-down is explicitly 0.
	ranges := []TemperatureRange{
		{MinTemperature: 0, MaxTemperature: 40, FanSpeed: 30, HysteresisUp: ptrInt(5), HysteresisDown: ptrInt(0)},
		{MinTemperature: 40, MaxTemperature: 100, FanSpeed: 70, HysteresisUp: ptrInt(5), HysteresisDown: ptrInt(0)},
	}

	tests := []struct {
		name      string
		temp      int
		prevSpeed int
		expected  int
	}{
		{"Rising blocked within deadband: 43C stays 30%", 43, 30, 30},
		{"Rising allowed beyond deadband: 46C -> 70%", 46, 30, 70},
		{"Rising boundary exactly max+up blocked: 45C stays 30%", 45, 30, 30},
		{"Falling immediate with down=0: 39C from 70% -> 30%", 39, 70, 30},
		{"At min boundary 40C stays in the range starting there", 40, 70, 70},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := getFanSpeedForTemperature(tt.temp, tt.prevSpeed, ranges)
			if got != tt.expected {
				t.Errorf("getFanSpeedForTemperature(%d, %d) = %d, want %d", tt.temp, tt.prevSpeed, got, tt.expected)
			}
		})
	}
}

func TestGetFanSpeedForTemperature_ExplicitZeroOverridesFallback(t *testing.T) {
	// Hysteresis=5 would normally create a deadband in both directions, but
	// an explicit hysteresis-up=0 makes the rising transition immediate.
	ranges := []TemperatureRange{
		{MinTemperature: 0, MaxTemperature: 40, FanSpeed: 30, Hysteresis: 5, HysteresisUp: ptrInt(0)},
		{MinTemperature: 40, MaxTemperature: 100, FanSpeed: 70, Hysteresis: 5},
	}

	tests := []struct {
		name      string
		temp      int
		prevSpeed int
		expected  int
	}{
		{"Rising immediate despite Hysteresis=5: 41C from 30% -> 70%", 41, 30, 70},
		{"Falling still uses Hysteresis=5 fallback: 38C from 70% stays", 38, 70, 70},
		{"Falling blocked within fallback: 36C from 70% stays", 36, 70, 70},
		{"Falling beyond fallback: 35C from 70% -> 30%", 35, 70, 30},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := getFanSpeedForTemperature(tt.temp, tt.prevSpeed, ranges)
			if got != tt.expected {
				t.Errorf("getFanSpeedForTemperature(%d, %d) = %d, want %d", tt.temp, tt.prevSpeed, got, tt.expected)
			}
		})
	}
}

func TestLoadConfiguration_AsymmetricHysteresisFields(t *testing.T) {
	content := `update-ms: 5
fans:
  - gpu: GPU-test-0001
    temperature-ranges:
      - max: 40
        fan: 30
        hysteresis-up: 2
        hysteresis-down: 0
      - max: 100
        fan: 70
        hysteresis: 4`
	configPath := createTempConfig(t, content)

	config, err := loadConfiguration(configPath)
	if err != nil {
		t.Fatalf("loadConfiguration failed: %v", err)
	}

	r0 := config.Fans[0].Inputs[0].TemperatureRanges[0]
	if r0.HysteresisUp == nil || *r0.HysteresisUp != 2 {
		t.Errorf("HysteresisUp = %v, want pointer to 2", r0.HysteresisUp)
	}
	if r0.HysteresisDown == nil || *r0.HysteresisDown != 0 {
		t.Errorf("HysteresisDown = %v, want pointer to 0", r0.HysteresisDown)
	}
	if r0.Hysteresis != 0 {
		t.Errorf("Hysteresis = %d, want 0 (unset falls back via accessors)", r0.Hysteresis)
	}
	if r0.hysteresisUp() != 2 || r0.hysteresisDown() != 0 {
		t.Errorf("accessors = (%d, %d), want (2, 0)", r0.hysteresisUp(), r0.hysteresisDown())
	}

	// Range 1 sets only the symmetric field; both accessors must fall
	// back to it (Hysteresis=4).
	r1 := config.Fans[0].Inputs[0].TemperatureRanges[1]
	if r1.HysteresisUp != nil || r1.HysteresisDown != nil {
		t.Errorf("range 1 directional fields should be nil, got (%v, %v)", r1.HysteresisUp, r1.HysteresisDown)
	}
	if r1.hysteresisUp() != 4 || r1.hysteresisDown() != 4 {
		t.Errorf("range 1 accessors = (%d, %d), want (4, 4)", r1.hysteresisUp(), r1.hysteresisDown())
	}
}

func TestLoadConfiguration_NegativeHysteresisUp(t *testing.T) {
	content := `update-ms: 5
fans:
  - gpu: GPU-test-0001
    temperature-ranges:
      - max: 40
        fan: 30
        hysteresis-up: -1
      - max: 100
        fan: 70`
	configPath := createTempConfig(t, content)

	_, err := loadConfiguration(configPath)
	if err == nil {
		t.Error("Expected error for negative hysteresis-up, got nil")
	}
}

func TestLoadConfiguration_NegativeHysteresisDown(t *testing.T) {
	content := `update-ms: 5
fans:
  - gpu: GPU-test-0001
    temperature-ranges:
      - max: 40
        fan: 30
        hysteresis-down: -1
      - max: 100
        fan: 70`
	configPath := createTempConfig(t, content)

	_, err := loadConfiguration(configPath)
	if err == nil {
		t.Error("Expected error for negative hysteresis-down, got nil")
	}
}

func TestSpeedHoldTracker_Disabled(t *testing.T) {
	// min-hold-s = 0 (default): every proposal passes through, unchanged behavior.
	tracker := newSpeedHoldTracker([]int{0}, 1, []int{2})
	base := time.Now()

	if got := tracker.resolve(0, 0, 30, 70, base); got != 70 {
		t.Errorf("raise: got %d, want 70", got)
	}
	if got := tracker.resolve(0, 0, 70, 30, base.Add(time.Second)); got != 30 {
		t.Errorf("immediate drop with hold disabled: got %d, want 30", got)
	}
}

func TestSpeedHoldTracker_DropSuppressedWithinWindow(t *testing.T) {
	tracker := newSpeedHoldTracker([]int{60}, 1, []int{1})
	base := time.Now()

	if got := tracker.resolve(0, 0, 30, 70, base); got != 70 {
		t.Fatalf("raise: got %d, want 70", got)
	}
	// Drops inside the 60s window are suppressed.
	for _, offset := range []time.Duration{time.Second, 30 * time.Second, 59 * time.Second} {
		if got := tracker.resolve(0, 0, 70, 40, base.Add(offset)); got != 70 {
			t.Errorf("drop at +%v: got %d, want 70 (held)", offset, got)
		}
	}
	// Exactly at the window boundary the drop is allowed.
	if got := tracker.resolve(0, 0, 70, 40, base.Add(60*time.Second)); got != 40 {
		t.Errorf("drop at exactly 60s: got %d, want 40", got)
	}
}

func TestSpeedHoldTracker_RaiseResetsWindow(t *testing.T) {
	tracker := newSpeedHoldTracker([]int{60}, 1, []int{1})
	base := time.Now()

	tracker.resolve(0, 0, 30, 70, base)                      // raise to 70 at t=0
	tracker.resolve(0, 0, 70, 100, base.Add(50*time.Second)) // raise to 100 at t=50s

	// The window restarted at the t=50s raise, so a drop at t=70s is still held.
	if got := tracker.resolve(0, 0, 100, 70, base.Add(70*time.Second)); got != 100 {
		t.Errorf("drop 20s after re-raise: got %d, want 100 (held)", got)
	}
	// ...and is allowed once 60s have passed since that raise.
	if got := tracker.resolve(0, 0, 100, 70, base.Add(110*time.Second)); got != 70 {
		t.Errorf("drop 60s after re-raise: got %d, want 70", got)
	}
}

func TestSpeedHoldTracker_OscillationHoldsHighSpeed(t *testing.T) {
	// Simulate a workload whose temp swings across the 40°C boundary every
	// other cycle (30°C / 50°C), with a 30s cycle time.
	ranges := standardRanges() // boundary at 40°C: 30% below, 40% above

	// With a hold larger than the whole simulation, the fan stays pinned at
	// the raised speed: no drop is ever allowed.
	tracker := newSpeedHoldTracker([]int{3600}, 1, []int{1})
	speed := 30
	base := time.Now()
	for cycle := range 20 {
		temp := 30
		if cycle%2 == 1 {
			temp = 50
		}
		proposed := getFanSpeedForTemperature(temp, speed, ranges)
		speed = tracker.resolve(0, 0, speed, proposed, base.Add(time.Duration(cycle)*30*time.Second))
		if cycle >= 1 && speed != 40 {
			t.Fatalf("cycle %d: speed = %d, want pinned at 40", cycle, speed)
		}
	}

	// With a 60s hold and a 60s oscillation period, drops still happen but
	// never closer together than the hold window: record drop times.
	tracker2 := newSpeedHoldTracker([]int{60}, 1, []int{1})
	speed = 30
	var dropTimes []time.Time
	for cycle := range 40 {
		temp := 30
		if cycle%2 == 1 {
			temp = 50
		}
		now := base.Add(time.Duration(cycle) * 30 * time.Second)
		proposed := getFanSpeedForTemperature(temp, speed, ranges)
		next := tracker2.resolve(0, 0, speed, proposed, now)
		if next < speed {
			dropTimes = append(dropTimes, now)
		}
		speed = next
	}
	for i := 1; i < len(dropTimes); i++ {
		if gap := dropTimes[i].Sub(dropTimes[i-1]); gap < 60*time.Second {
			t.Fatalf("drop gap %d = %v, want >= 60s (min-hold-s)", i, gap)
		}
	}
}

func TestSpeedHoldTracker_FirstDropAllowed(t *testing.T) {
	// A fan that was never raised (zero-value timestamp) allows drops immediately,
	// even with a hold configured. The initial state must not be pinned.
	tracker := newSpeedHoldTracker([]int{3600}, 1, []int{1})
	if got := tracker.resolve(0, 0, 70, 40, time.Now()); got != 40 {
		t.Errorf("first drop: got %d, want 40", got)
	}
}

func TestSpeedHoldTracker_PerFanIndependent(t *testing.T) {
	tracker := newSpeedHoldTracker([]int{60}, 1, []int{2})
	base := time.Now()

	tracker.resolve(0, 0, 30, 70, base) // raise fan 0 only

	if got := tracker.resolve(0, 1, 30, 70, base); got != 70 {
		t.Fatalf("fan 1 raise: got %d, want 70", got)
	}
	// Fan 0's drop is held, but fan 1 was raised at the same instant...
	if got := tracker.resolve(0, 0, 70, 40, base.Add(time.Second)); got != 70 {
		t.Errorf("fan 0 drop within window: got %d, want 70", got)
	}
	if got := tracker.resolve(0, 1, 70, 40, base.Add(time.Second)); got != 70 {
		t.Errorf("fan 1 drop within window: got %d, want 70", got)
	}
	// Both allow drops after the window elapses.
	if got := tracker.resolve(0, 0, 70, 40, base.Add(60*time.Second)); got != 40 {
		t.Errorf("fan 0 drop after window: got %d, want 40", got)
	}
	if got := tracker.resolve(0, 1, 70, 40, base.Add(60*time.Second)); got != 40 {
		t.Errorf("fan 1 drop after window: got %d, want 40", got)
	}
}

func TestFanInput_GateWPowerGateBlocksStableLoad(t *testing.T) {
	// min-hold-w: 20 W. A raise stamps the source power level; while power
	// stays within 20 W of that level, drops are held at the raised speed.
	in := fanInput{MinHoldW: 20}

	if got := in.gateW(30, 70, 150); got != 70 {
		t.Fatalf("raise: got %d, want 70", got) // raises pass and stamp powerAtRaise=150
	}
	// Power unchanged: the drop is held by the power gate.
	if got := in.gateW(70, 40, 150); got != 70 {
		t.Errorf("drop with stable power: got %d, want 70 (held by min-hold-w)", got)
	}
	// A drop smaller than the threshold is still held.
	if got := in.gateW(70, 40, 135); got != 70 { // 15 W below, threshold is 20
		t.Errorf("drop with 15 W power drop: got %d, want 70 (held)", got)
	}
	// A drop of at least the threshold releases it.
	if got := in.gateW(70, 40, 130); got != 40 { // exactly 20 W below
		t.Errorf("drop with 20 W power drop: got %d, want 40", got)
	}
}

func TestFanInput_GateWUnknownPowerAllowsDrop(t *testing.T) {
	// Power is never known (counter unsupported or unreadable, curPower < 0):
	// the gate must stay out of the way.
	in := fanInput{MinHoldW: 20}

	in.gateW(30, 70, -1) // raise with unknown power
	if got := in.gateW(70, 40, -1); got != 40 {
		t.Errorf("drop with unknown power: got %d, want 40", got)
	}
}

func TestFanInput_GateWNoPriorRaiseDoesNotGate(t *testing.T) {
	// No raise has ever occurred for this input: MinHoldW must not pin the
	// fan at a stale speed by default.
	in := fanInput{MinHoldW: 20}
	if got := in.gateW(70, 40, 27); got != 40 {
		t.Errorf("drop with no prior raise: got %d, want 40", got)
	}
}

func TestApplyFanOffset(t *testing.T) {
	cases := []struct {
		name        string
		speed, off  int
		minFanSpeed int
		want        int
	}{
		{"zero offset is identity", 60, 0, 0, 60},
		{"negative offset applies", 60, -10, 0, 50},
		{"negative offset never goes below min-fan-speed", 60, -10, 55, 55},
		{"large negative offset floors at min-fan-speed", 30, -100, 55, 55},
		{"negative offset clamps at 0 without floor", 5, -100, 0, 0},
		{"positive offset clamps at 100", 95, 10, 0, 100},
		{"floor of 100 wins over positive offset", 95, 10, 100, 100},
	}
	for _, c := range cases {
		if got := applyFanOffset(c.speed, c.off, c.minFanSpeed); got != c.want {
			t.Errorf("%s: applyFanOffset(%d, %d, %d) = %d, want %d", c.name, c.speed, c.off, c.minFanSpeed, got, c.want)
		}
	}
}

func TestLoadConfiguration_FanOffset(t *testing.T) {
	content := `update-ms: 5
fans:
  - gpu: GPU-test-0001
    fan-offset: [0, 10]
    temperature-ranges:
      - max: 100
        fan: 50
        hysteresis: 3`
	configPath := createTempConfig(t, content)

	config, err := loadConfiguration(configPath)
	if err != nil {
		t.Fatalf("loadConfiguration failed: %v", err)
	}
	if got := config.Fans[0].FanOffset; len(got) != 2 || got[0] != 0 || got[1] != 10 {
		t.Errorf("FanOffset = %v, want [0 10]", got)
	}
}

func TestHysteresisHoldInteraction(t *testing.T) {
	// Drives the same composition the monitoring loop uses: hysteresis
	// proposes against the *applied* speed, then the hold tracker gates drops.
	//
	// Ranges (standardRanges): [0,40)->30, [40,60)->40, hysteresis 3 each.
	// Hold window: 60s; cycle: 30s.
	ranges := standardRanges()
	tracker := newSpeedHoldTracker([]int{60}, 1, []int{1})
	base := time.Now()

	applied := 30 // initial fan speed
	var timeline []int
	for cycle, temp := range []int{
		30, // same range: stays 30
		42, // raise proposed but hysteresis blocks (42 <= 40+3): stays 30, window NOT armed
		45, // hysteresis allows raise (45 > 40+3): 30 -> 40, window armed at t=60s
		36, // hysteresis allows the drop (36 <= 40-3) but hold suppresses: stays 40
		36, // window elapsed (exactly 60s): drop lands in ONE step: 40 -> 30
		42, // hysteresis blocks a raise again, against the dropped speed: stays 30
	} {
		proposed := getFanSpeedForTemperature(temp, applied, ranges)
		applied = tracker.resolve(0, 0, applied, proposed, base.Add(time.Duration(cycle)*30*time.Second))
		timeline = append(timeline, applied)
	}

	want := []int{30, 30, 40, 40, 30, 30}
	for i := range want {
		if timeline[i] != want[i] {
			t.Fatalf("cycle %d: applied speed = %d, want %d (full timeline: %v)", i, timeline[i], want[i], timeline)
		}
	}
}

func TestLoadConfiguration_MinHoldSDefault(t *testing.T) {
	content := `update-ms: 5
fans:
  - gpu: GPU-test-0001
    temperature-ranges:
      - max: 100
        fan: 50
        hysteresis: 3`
	configPath := createTempConfig(t, content)

	config, err := loadConfiguration(configPath)
	if err != nil {
		t.Fatalf("loadConfiguration failed: %v", err)
	}
	if config.Fans[0].MinHoldS != 0 {
		t.Errorf("MinHoldS = %d, want 0 (disabled by default)", config.Fans[0].MinHoldS)
	}
}

func TestLoadConfiguration_MinHoldWSet(t *testing.T) {
	content := `update-ms: 5
fans:
  - gpu: GPU-test-0001
    min-hold-w: 20
    temperature-ranges:
      - max: 100
        fan: 50
        hysteresis: 3`
	configPath := createTempConfig(t, content)

	config, err := loadConfiguration(configPath)
	if err != nil {
		t.Fatalf("loadConfiguration failed: %v", err)
	}
	if config.Fans[0].Inputs[0].MinHoldW != 20 {
		t.Errorf("MinHoldW = %d, want 20", config.Fans[0].Inputs[0].MinHoldW)
	}
}

func TestLoadConfiguration_MinHoldWDefault(t *testing.T) {
	content := `update-ms: 5
fans:
  - gpu: GPU-test-0001
    temperature-ranges:
      - max: 100
        fan: 50
        hysteresis: 3`
	configPath := createTempConfig(t, content)

	config, err := loadConfiguration(configPath)
	if err != nil {
		t.Fatalf("loadConfiguration failed: %v", err)
	}
	if config.Fans[0].Inputs[0].MinHoldW != 0 {
		t.Errorf("MinHoldW = %d, want 0 (disabled by default)", config.Fans[0].Inputs[0].MinHoldW)
	}
}

func TestLoadConfiguration_MinHoldWNegative(t *testing.T) {
	// A negative value is the user thinking of the power *drop*; the gate
	// only cares about magnitude, so the sign is ignored, not the value zeroed.
	content := `update-ms: 5
fans:
  - gpu: GPU-test-0001
    min-hold-w: -10
    temperature-ranges:
      - max: 100
        fan: 50
        hysteresis: 3`
	configPath := createTempConfig(t, content)

	config, err := loadConfiguration(configPath)
	if err != nil {
		t.Fatalf("loadConfiguration failed: %v", err)
	}
	if config.Fans[0].Inputs[0].MinHoldW != 10 {
		t.Errorf("MinHoldW = %d, want 10 (sign ignored, magnitude used)", config.Fans[0].Inputs[0].MinHoldW)
	}
}

func TestLoadConfiguration_MinHoldSSet(t *testing.T) {
	content := `update-ms: 5
fans:
  - gpu: GPU-test-0001
    min-hold-s: 120
    temperature-ranges:
      - max: 100
        fan: 50
        hysteresis: 3`
	configPath := createTempConfig(t, content)

	config, err := loadConfiguration(configPath)
	if err != nil {
		t.Fatalf("loadConfiguration failed: %v", err)
	}
	if config.Fans[0].MinHoldS != 120 {
		t.Errorf("MinHoldS = %d, want 120", config.Fans[0].MinHoldS)
	}
}

func TestLoadConfiguration_KillProcessesDefault(t *testing.T) {
	content := `update-ms: 5
gpus:
  - uuid: GPU-test-0001
    critical-temp: 90`
	configPath := createTempConfig(t, content)

	config, err := loadConfiguration(configPath)
	if err != nil {
		t.Fatalf("loadConfiguration failed: %v", err)
	}
	if config.GPUs[0].KillProcesses {
		t.Error("KillProcesses = true, want false (killing must be opt-in)")
	}
}

func TestLoadConfiguration_KillProcessesOptIn(t *testing.T) {
	content := `update-ms: 5
gpus:
  - uuid: GPU-test-0001
    kill-processes: true
    critical-temp: 90`
	configPath := createTempConfig(t, content)

	config, err := loadConfiguration(configPath)
	if err != nil {
		t.Fatalf("loadConfiguration failed: %v", err)
	}
	if !config.GPUs[0].KillProcesses {
		t.Error("KillProcesses = false, want true")
	}
}

func captureLogOutput(t *testing.T, fn func()) string {
	var buf bytes.Buffer
	old := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(old)
	fn()
	return buf.String()
}

func TestLogDeduper_Logf(t *testing.T) {
	d := newLogDeduper()

	out := captureLogOutput(t, func() {
		d.logf("error on GPU %d: %s", 0, "boom")
		d.logf("error on GPU %d: %s", 0, "boom") // exact duplicate: suppressed
		d.logf("error on GPU %d: %s", 0, "boom") // still suppressed
		d.logf("error on GPU %d: %s", 1, "boom") // different device: logged
		d.logf("error on GPU %d: %s", 0, "bang") // different message: logged
	})

	lines := strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) != 3 {
		t.Fatalf("logf: got %d lines, want 3:\n%s", len(lines), out)
	}
}

func TestLogDeduper_CapClearsTable(t *testing.T) {
	d := newLogDeduper()

	var buf bytes.Buffer
	old := log.Writer()
	log.SetOutput(&buf)

	// Fill the table to its cap.
	for i := range maxDedupEntries {
		d.logf("msg %d", i)
	}
	// The clear fires only when a *new* key arrives at the cap: the seen-key
	// check runs first, so re-logging old keys can never trigger it.
	d.logf("msg %d", maxDedupEntries) // new key at cap -> clears the table
	d.logf("msg 0")                   // logged again because the table was cleared
	d.logf("msg 0")                   // suppressed again (now seen post-clear)

	log.SetOutput(old)

	// 'msg 0' must appear exactly twice: once during the initial fill, and
	// once after the cap cleared the table. A vacuous Contains() check would
	// also pass if the clear never happened, so count occurrences instead.
	if got := strings.Count(buf.String(), "msg 0\n"); got != 2 {
		t.Errorf("'msg 0' logged %d times, want exactly 2 (initial fill + after cap clear)", got)
	}
}

func TestLoadConfiguration_MinHoldSNegative(t *testing.T) {
	content := `update-ms: 5
fans:
  - gpu: GPU-test-0001
    min-hold-s: -10
    temperature-ranges:
      - max: 100
        fan: 50
        hysteresis: 3`
	configPath := createTempConfig(t, content)

	config, err := loadConfiguration(configPath)
	if err != nil {
		t.Fatalf("loadConfiguration failed: %v", err)
	}
	if config.Fans[0].MinHoldS != 0 {
		t.Errorf("MinHoldS = %d, want 0 (clamped from negative)", config.Fans[0].MinHoldS)
	}
}

func TestPlausibleTemperature(t *testing.T) {
	tests := []struct {
		name            string
		temp            int
		shutdownTrigger int
		want            bool
	}{
		{"below shutdown threshold", 90, 101, true},
		{"equal to shutdown threshold", 101, 101, true},
		{"above shutdown threshold is a glitch", 102, 101, false},
		{"absurd reading is a glitch", 127, 101, false},
		{"unsupported threshold: equal to fallback ceiling", 125, 0, true},
		{"unsupported threshold: above fallback ceiling is a glitch", 126, 0, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got, _ := plausibleTemperature(tc.temp, tc.shutdownTrigger); got != tc.want {
				t.Errorf("plausibleTemperature(%d, %d) = %v, want %v", tc.temp, tc.shutdownTrigger, got, tc.want)
			}
		})
	}
}

func TestRampSpeedForTemperature(t *testing.T) {
	ranges := standardRanges() // control points: 40°C→30, 60°C→40, 80°C→70, 100°C→100

	tests := []struct {
		name     string
		temp     int
		expected int
	}{
		{"below first point clamps", -5, 30},
		{"flat below the first point", 0, 30},
		{"midpoint of first segment", 50, 35},
		{"rounds halves away from zero", 45, 33}, // 30 + 0.25*10 = 32.5
		{"at point is exact", 40, 30},
		{"midpoint of second segment", 70, 55},
		{"at last point is the ceiling", 100, 100},
		{"far above ceiling stays at ceiling", 150, 100},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := rampSpeedForTemperature(tt.temp, ranges); got != tt.expected {
				t.Errorf("rampSpeedForTemperature(%d) = %d, want %d", tt.temp, got, tt.expected)
			}
		})
	}
}

func TestRampSpeedForTemperature_Monotonic(t *testing.T) {
	ranges := standardRanges()
	prev := rampSpeedForTemperature(0, ranges)
	for temp := 1; temp <= 200; temp++ {
		got := rampSpeedForTemperature(temp, ranges)
		if got < prev {
			t.Fatalf("ramp speed dropped at %d°C: %d after %d", temp, got, prev)
		}
		if got < 0 || got > 100 {
			t.Fatalf("ramp speed %d out of [0, 100] at %d°C", got, temp)
		}
		prev = got
	}
}

func TestRampSpeedForTemperature_EmptyRanges(t *testing.T) {
	if got := rampSpeedForTemperature(50, nil); got != 0 {
		t.Errorf("rampSpeedForTemperature with empty ranges = %d, want 0", got)
	}
}

func TestCurveSpeedForTemperature(t *testing.T) {
	ranges := standardRanges() // control points: 40°C→30, 60°C→40, 80°C→70, 100°C→100

	// smoothstep(f) = f²(3-2f): eased toward the segment ends, so the curve
	// hugs the cooler/hotter control-point speeds inside each segment.
	tests := []struct {
		name     string
		temp     int
		expected int
	}{
		{"below first point clamps", -5, 30},
		{"flat below the first point", 0, 30},
		// frac=0.25 → smoothstep=0.15625 → 30 + 1.5625 = 31.5625 (ramp would give 33)
		{"quarter into first segment eases low", 45, 32},
		// smoothstep(0.5) = 0.5: the midpoint is shared with the ramp
		{"midpoint of first segment", 50, 35},
		{"at point is exact", 40, 30},
		// frac=0.25 → 40 + 0.15625*30 = 44.6875 (ramp would give 48)
		{"quarter into second segment eases low", 65, 45},
		// frac=0.75 → 40 + 0.84375*30 = 65.3125 (ramp would give 63)
		{"three quarters into second segment eases high", 75, 65},
		{"at last point is the ceiling", 100, 100},
		{"far above ceiling stays at ceiling", 150, 100},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := curveSpeedForTemperature(tt.temp, ranges); got != tt.expected {
				t.Errorf("curveSpeedForTemperature(%d) = %d, want %d", tt.temp, got, tt.expected)
			}
		})
	}
}

func TestCurveSpeedForTemperature_Monotonic(t *testing.T) {
	ranges := standardRanges()
	prev := curveSpeedForTemperature(0, ranges)
	for temp := 1; temp <= 200; temp++ {
		got := curveSpeedForTemperature(temp, ranges)
		if got < prev {
			t.Fatalf("curve speed dropped at %d°C: %d after %d", temp, got, prev)
		}
		if got < 0 || got > 100 {
			t.Fatalf("curve speed %d out of [0, 100] at %d°C", got, temp)
		}
		prev = got
	}
}

func TestCurveSpeedForTemperature_EmptyRanges(t *testing.T) {
	if got := curveSpeedForTemperature(50, nil); got != 0 {
		t.Errorf("curveSpeedForTemperature with empty ranges = %d, want 0", got)
	}
}

func TestPreviewSpeed_StepBands(t *testing.T) {
	configPath := createTempConfig(t, `update-ms: 5
fans:
  - gpu: GPU-test-0001
    curve: step
    temperature-ranges:
      - max: 40
        fan: 30
      - max: 60
        fan: 50
      - max: 100
        fan: 100`)
	config, err := loadConfiguration(configPath)
	if err != nil {
		t.Fatalf("loadConfiguration failed: %v", err)
	}
	f := config.Fans[0].Inputs[0]
	// Step shows the plain configured bands: each row lands on its range's
	// speed, whatever the hysteresis would do at runtime.
	for _, tt := range []struct{ temp, want int }{
		{0, 30}, {35, 30}, {40, 50}, {55, 50}, {60, 100}, {95, 100},
	} {
		if got := previewSpeed(f.TemperatureRanges, f.Curve, f.Gamma, tt.temp); got != tt.want {
			t.Errorf("previewSpeed(step, %d) = %d, want %d", tt.temp, got, tt.want)
		}
	}
}

func TestPreviewSpeed_StepBelowFloorIsUncontrolled(t *testing.T) {
	configPath := createTempConfig(t, `update-ms: 5
fans:
  - gpu: GPU-test-0001
    floor-temperature: 30
    temperature-ranges:
      - max: 40
        fan: 30`)
	config, err := loadConfiguration(configPath)
	if err != nil {
		t.Fatalf("loadConfiguration failed: %v", err)
	}
	f := config.Fans[0].Inputs[0]
	// Below floor-temperature the firmware owns the fans: no band to draw.
	if got := previewSpeed(f.TemperatureRanges, f.Curve, f.Gamma, 25); got != 0 {
		t.Errorf("previewSpeed below floor = %d, want 0", got)
	}
	if got := previewSpeed(f.TemperatureRanges, f.Curve, f.Gamma, 30); got != 30 {
		t.Errorf("previewSpeed at floor = %d, want 30", got)
	}
}

func TestRenderCurvePreview(t *testing.T) {
	configPath := createTempConfig(t, `update-ms: 5
fans:
  - gpu: GPU-test-0001
    curve: gcurve
    gamma: 2
    min-fan-speed: 20
    temperature-ranges:
      - max: 40
        fan: 30
      - max: 60
        fan: 50
      - max: 96
        fan: 100`)
	config, err := loadConfiguration(configPath)
	if err != nil {
		t.Fatalf("loadConfiguration failed: %v", err)
	}
	out := renderCurvePreview(config, nil, nil)

	lines := strings.Split(strings.TrimSuffix(out, "\n"), "\n")
	// Header + 25 grid rows (0..96 °C in 4 °C steps); nothing at 100+ is drawn.
	if len(lines) != 26 {
		t.Fatalf("preview has %d lines, want 26 (header + 25 rows):\n%s", len(lines), out)
	}
	if !strings.Contains(lines[0], "GPU-test-0001") || !strings.Contains(lines[0], "gcurve") {
		t.Errorf("header line = %q, want UUID and curve mode", lines[0])
	}
	// First row: 0 °C, the first range's speed; bars grow monotonically-ish
	// down the grid (speeds are non-decreasing in temp for this config).
	if !strings.HasPrefix(lines[1], "  0°C") {
		t.Errorf("first row = %q, want it to start at 0°C", lines[1])
	}
	if !strings.Contains(lines[25], "100%") {
		t.Errorf("last row = %q, want 100%%", lines[25])
	}
	// Step mode gets the hysteresis caveat; gcurve does not.
	if strings.Contains(out, "hysteresis") {
		t.Error("gcurve preview should not carry the step-mode hysteresis caveat")
	}
}

func TestRenderCurvePreview_UUIDMarks(t *testing.T) {
	configPath := createTempConfig(t, `update-ms: 5
fans:
  - gpu: GPU-here
    temperature-ranges:
      - max: 100
        fan: 50
  - gpu: GPU-not-here
    temperature-ranges:
      - max: 100
        fan: 50`)
	config, err := loadConfiguration(configPath)
	if err != nil {
		t.Fatalf("loadConfiguration failed: %v", err)
	}

	// No hardware UUIDs: no marks at all.
	if out := renderCurvePreview(config, nil, nil); strings.Contains(out, "✓") || strings.Contains(out, "✗") {
		t.Errorf("preview without hardware UUIDs should carry no marks:\n%s", out)
	}

	// With hardware UUIDs: the entry-identity mark ("✓ fan present" after the
	// fans[i] tag) is found for the match, missing for the miss. A gpu entry's
	// default self-source is the identity itself, so it is not marked twice.
	// Tests run with stdout redirected, so marks are uncolored.
	out := renderCurvePreview(config, []string{"GPU-here", "GPU-other"}, nil)
	if !strings.Contains(out, "✓ fan present gpu:GPU-here") {
		t.Errorf("missing identity-present mark on the matched entry:\n%s", out)
	}
	if !strings.Contains(out, "✗ fan not found gpu:GPU-not-here") {
		t.Errorf("missing identity-not-found mark on the unmatched entry:\n%s", out)
	}
}

// An hwmon-driven fan tracking a gpu: source must show two separate facts:
// the entry identity ("fan") and the source itself ("uuid").
func TestRenderCurvePreview_SplitIdentityAndSourceMarks(t *testing.T) {
	configPath := createTempConfig(t, `update-ms: 5
fans:
  - hwmon: fakechip
    channels: [1]
    source: gpu:GPU-here
    temperature-ranges:
      - max: 100
        fan: 50`)
	config, err := loadConfiguration(configPath)
	if err != nil {
		t.Fatalf("loadConfiguration failed: %v", err)
	}
	hwmonDirs := map[string]string{"fakechip": "hwmon99"}

	// Source resolves: identity ✓ (fakechip in hwmonDirs), source ✓ (uuid present)
	out := renderCurvePreview(config, []string{"GPU-here"}, hwmonDirs)
	if !strings.Contains(out, "fans[0] ✓ fan present gpu:GPU-here ✓ uuid present") {
		t.Errorf("expected split identity/source marks:\n%s", out)
	}

	// Source does not resolve: the gpu uuid gets its own ✗, independent of
	// the (healthy) entry identity.
	out = renderCurvePreview(config, []string{"GPU-other"}, hwmonDirs)
	if !strings.Contains(out, "fans[0] ✓ fan present gpu:GPU-here ✗ uuid not found") {
		t.Errorf("expected source ✗ independent of identity:\n%s", out)
	}
}

// The mirror of the above: an NVML-identified fan entry reading an hwmon
// source shows its entry identity ("fan") plus the source's (chip name).
func TestRenderCurvePreview_GpuFanHwmonSourceMarks(t *testing.T) {
	configPath := createTempConfig(t, `update-ms: 5
fans:
  - gpu: GPU-here
    channels: [1]
    source: fakechip:temp1_input
    temperature-ranges:
      - max: 100
        fan: 50`)
	config, err := loadConfiguration(configPath)
	if err != nil {
		t.Fatalf("loadConfiguration failed: %v", err)
	}
	hwmonDirs := map[string]string{"fakechip": "hwmon99"}

	out := renderCurvePreview(config, []string{"GPU-here"}, hwmonDirs)
	if !strings.Contains(out, "fans[0] ✓ fan present fakechip:temp1_input ✓ fakechip present") {
		t.Errorf("expected split identity/source marks:\n%s", out)
	}
}

func TestPreviewCurve_UUIDs_RealHardware(t *testing.T) {
	count := requireNVML(t)

	uuids := make([]string, 0, count)
	for i := range count {
		device, err := nvml.NewDeviceByIndex(uint32(i))
		if err != nil {
			t.Fatalf("GPU %d: NewDeviceByIndex: %v", i, err)
		}
		uuid, err := device.UUID()
		if err != nil {
			t.Fatalf("GPU %d: UUID: %v", i, err)
		}
		uuids = append(uuids, uuid)
	}

	// A config whose UUIDs are all real must render every header marked ✓;
	// one bogus UUID gets exactly one ✗. Tests run with stdout redirected,
	// so marks are uncolored.
	configPath := createTempConfig(t, "update-ms: 5\nfans:\n"+uuidYAML(uuids))
	config, err := loadConfiguration(configPath)
	if err != nil {
		t.Fatalf("loadConfiguration failed: %v", err)
	}
	out := renderCurvePreview(config, uuids, nil)
	if n := strings.Count(out, "✓"); n != len(uuids) {
		t.Errorf("preview has %d ✓ marks, want %d (one per real GPU)", n, len(uuids))
	}
	if n := strings.Count(out, "✗"); n != 0 {
		t.Errorf("preview has %d ✗ marks, want 0 for all-real UUIDs", n)
	}

	bogusPath := createTempConfig(t, "update-ms: 5\nfans:\n"+uuidYAML(append(uuids, "GPU-does-not-exist")))
	bogus, err := loadConfiguration(bogusPath)
	if err != nil {
		t.Fatalf("loadConfiguration failed: %v", err)
	}
	out = renderCurvePreview(bogus, uuids, nil)
	if n := strings.Count(out, "✗"); n != 1 {
		t.Errorf("preview has %d ✗ marks, want 1 for the bogus UUID", n)
	}
}

// uuidYAML renders a fans: body with one flat fan item per UUID.
func uuidYAML(uuids []string) string {
	var b strings.Builder
	for _, uuid := range uuids {
		fmt.Fprintf(&b, "  - gpu: %s\n    temperature-ranges:\n      - max: 100\n        fan: 50\n", uuid)
	}
	return b.String()
}

func TestGcurveSpeedForTemperature(t *testing.T) {
	ranges := standardRanges() // control points: 40°C→30, 60°C→40, 80°C→70, 100°C→100

	tests := []struct {
		name     string
		temp     int
		gamma    float64
		expected int
	}{
		// gamma=2 (back-loaded): frac=0.25 → frac²=0.0625 → 30 + 0.625 = 30.625 → 31
		{"back-loaded quarter into first segment stays low", 45, 2, 31},
		// frac=0.5 → 0.25 → 30 + 2.5 = 32.5, math.Round halves away from zero → 33
		{"back-loaded midpoint", 50, 2, 33},
		// frac=0.75 → 0.5625 → 30 + 5.625 = 35.625 → 36
		{"back-loaded three quarters", 55, 2, 36},
		// second segment: 40 + 0.0625*30 = 41.875 → 42
		{"back-loaded quarter into second segment", 65, 2, 42},
		// gamma=0.5 (front-loaded): frac=0.25 → sqrt=0.5 → 30 + 5 = 35
		{"front-loaded quarter into first segment jumps high", 45, 0.5, 35},
		// frac=0.75 → sqrt≈0.866 → 30 + 8.66 → 39
		{"front-loaded three quarters", 55, 0.5, 39},
		// control points are exact in both directions
		{"first point", 40, 2, 30},
		{"middle point", 60, 0.5, 40},
		{"last point", 100, 2, 100},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := gcurveSpeedForTemperature(tt.temp, ranges, tt.gamma); got != tt.expected {
				t.Errorf("gcurveSpeedForTemperature(%d, gamma=%v) = %d, want %d", tt.temp, tt.gamma, got, tt.expected)
			}
		})
	}
}

func TestGcurveSpeedForTemperature_Monotonic(t *testing.T) {
	ranges := standardRanges()
	for _, gamma := range []float64{0.5, 1, 2} {
		prev := gcurveSpeedForTemperature(0, ranges, gamma)
		for temp := 1; temp <= 200; temp++ {
			got := gcurveSpeedForTemperature(temp, ranges, gamma)
			if got < prev {
				t.Fatalf("gcurve speed dropped at %d°C (gamma=%v): %d after %d", temp, gamma, got, prev)
			}
			if got < 0 || got > 100 {
				t.Fatalf("gcurve speed %d out of [0, 100] at %d°C", got, temp)
			}
			prev = got
		}
	}
}

func TestLoadConfiguration_FloorTemperature(t *testing.T) {
	rangesYAML := `    temperature-ranges:
      - max: 40
        fan: 30
        hysteresis: 3
      - max: 60
        fan: 40
        hysteresis: 3`

	t.Run("defaults to 0", func(t *testing.T) {
		config, err := loadConfiguration(createTempConfig(t, "update-ms: 5\nfans:\n  - gpu: GPU-test-0001\n"+rangesYAML))
		if err != nil {
			t.Fatalf("loadConfiguration failed: %v", err)
		}
		if config.Fans[0].Inputs[0].FloorTemperature != 0 {
			t.Errorf("FloorTemperature = %d, want 0", config.Fans[0].Inputs[0].FloorTemperature)
		}
		if config.Fans[0].Inputs[0].TemperatureRanges[0].MinTemperature != 0 {
			t.Errorf("range 0 MinTemperature = %d, want 0", config.Fans[0].Inputs[0].TemperatureRanges[0].MinTemperature)
		}
	})

	t.Run("valid floor becomes the first range's lower bound", func(t *testing.T) {
		config, err := loadConfiguration(createTempConfig(t, "update-ms: 5\nfans:\n  - gpu: GPU-test-0001\n    floor-temperature: 30\n"+rangesYAML))
		if err != nil {
			t.Fatalf("loadConfiguration failed: %v", err)
		}
		if config.Fans[0].Inputs[0].FloorTemperature != 30 {
			t.Errorf("FloorTemperature = %d, want 30", config.Fans[0].Inputs[0].FloorTemperature)
		}
		if config.Fans[0].Inputs[0].TemperatureRanges[0].MinTemperature != 30 {
			t.Errorf("range 0 MinTemperature = %d, want 30", config.Fans[0].Inputs[0].TemperatureRanges[0].MinTemperature)
		}
		if config.Fans[0].Inputs[0].TemperatureRanges[1].MinTemperature != 40 {
			t.Errorf("range 1 MinTemperature = %d, want 40", config.Fans[0].Inputs[0].TemperatureRanges[1].MinTemperature)
		}
	})

	t.Run("negative floor clamps to 0", func(t *testing.T) {
		config, err := loadConfiguration(createTempConfig(t, "update-ms: 5\nfans:\n  - gpu: GPU-test-0001\n    floor-temperature: -10\n"+rangesYAML))
		if err != nil {
			t.Fatalf("loadConfiguration failed: %v", err)
		}
		if config.Fans[0].Inputs[0].FloorTemperature != 0 {
			t.Errorf("FloorTemperature = %d, want 0 (clamped from negative)", config.Fans[0].Inputs[0].FloorTemperature)
		}
	})

	t.Run("floor above every range's max is rejected", func(t *testing.T) {
		// The floor is a gate, not a range filter: a range whose max the
		// floor meets or exceeds could never be consulted (temps below the
		// floor get AUTO), so this is a config mistake, rejected not trimmed.
		if _, err := loadConfiguration(createTempConfig(t, "update-ms: 5\nfans:\n  - gpu: GPU-test-0001\n    floor-temperature: 200\n"+rangesYAML)); err == nil {
			t.Error("expected error for floor above every range's max, got nil")
		}
	})

	t.Run("floor at or above the first range's max is rejected", func(t *testing.T) {
		threeRanges := `    temperature-ranges:
      - max: 40
        fan: 30
      - max: 60
        fan: 40
      - max: 80
        fan: 70`
		// Floor 50 meets or exceeds the first range's max (40); floor 65
		// likewise. Both are rejected rather than silently trimmed.
		for _, floor := range []int{50, 65} {
			if _, err := loadConfiguration(createTempConfig(t, fmt.Sprintf("update-ms: 5\nfans:\n  - gpu: GPU-test-0001\n    floor-temperature: %d\n", floor)+threeRanges)); err == nil {
				t.Errorf("floor %d: expected error for floor at/above the first range's max, got nil", floor)
			}
		}
	})
}

func TestLoadConfiguration_WarnsDegenerateConfigs(t *testing.T) {
	rangesYAML := `    temperature-ranges:
      - max: 40
        fan: 30
        hysteresis: 3
      - max: 60
        fan: 40
        hysteresis: 3`

	t.Run("healthy config logs no warnings", func(t *testing.T) {
		out := captureLogOutput(t, func() {
			if _, err := loadConfiguration(createTempConfig(t, "update-ms: 5\ngpus:\n  - uuid: GPU-test-0001\n    critical-temp: 88\nfans:\n  - gpu: GPU-test-0001\n"+rangesYAML)); err != nil {
				t.Fatalf("loadConfiguration failed: %v", err)
			}
		})
		if strings.Contains(out, "WARN") {
			t.Errorf("healthy config logged warnings: %s", out)
		}
	})

	t.Run("critical at or below the first range's max warns that later ranges are unreachable (step only)", func(t *testing.T) {
		out := captureLogOutput(t, func() {
			if _, err := loadConfiguration(createTempConfig(t, "update-ms: 5\ngpus:\n  - uuid: GPU-test-0001\n    critical-temp: 30\nfans:\n  - gpu: GPU-test-0001\n"+rangesYAML)); err != nil {
				t.Fatalf("loadConfiguration failed: %v", err)
			}
		})
		if !strings.Contains(out, "later ranges are unreachable") {
			t.Errorf("expected unreachable-ranges warning, got: %s", out)
		}
	})

	t.Run("the same config in an eased mode does not warn: every range stays reachable", func(t *testing.T) {
		for _, curve := range []string{"ramp", "scurve", "gcurve"} {
			out := captureLogOutput(t, func() {
				if _, err := loadConfiguration(createTempConfig(t, "update-ms: 5\ngpus:\n  - uuid: GPU-test-0001\n    critical-temp: 30\nfans:\n  - gpu: GPU-test-0001\n    curve: "+curve+"\n"+rangesYAML)); err != nil {
					t.Fatalf("loadConfiguration failed: %v", err)
				}
			})
			if strings.Contains(out, "later ranges are unreachable") {
				t.Errorf("curve %s: unexpected unreachable-ranges warning, got: %s", curve, out)
			}
		}
	})

	t.Run("floor at or above critical is rejected", func(t *testing.T) {
		// floor >= critical makes every range-managed temperature already
		// critical (emergency 100%): the ranges are unreachable, so reject
		// instead of warning.
		if _, err := loadConfiguration(createTempConfig(t, "update-ms: 5\ngpus:\n  - uuid: GPU-test-0001\n    critical-temp: 30\nfans:\n  - gpu: GPU-test-0001\n    floor-temperature: 30\n"+rangesYAML)); err == nil {
			t.Error("expected error for floor at or above critical, got nil")
		}
		if _, err := loadConfiguration(createTempConfig(t, "update-ms: 5\ngpus:\n  - uuid: GPU-test-0001\n    critical-temp: 30\nfans:\n  - gpu: GPU-test-0001\n    floor-temperature: 20\n"+rangesYAML)); err != nil {
			t.Fatalf("floor below critical must stay valid: %v", err)
		}
	})
}

func TestLoadConfiguration_CurveField(t *testing.T) {
	content := `update-ms: 5
fans:
  - gpu: GPU-test-0001
    curve: scurve
    temperature-ranges:
      - max: 100
        fan: 50
        hysteresis: 3`
	configPath := createTempConfig(t, content)

	config, err := loadConfiguration(configPath)
	if err != nil {
		t.Fatalf("loadConfiguration failed: %v", err)
	}
	if config.Fans[0].Inputs[0].Curve != "scurve" {
		t.Errorf("Curve = %q, want scurve", config.Fans[0].Inputs[0].Curve)
	}

	// Omitted means step mode (the default).
	configPath = createTempConfig(t, `update-ms: 5
fans:
  - gpu: GPU-test-0001
    temperature-ranges:
      - max: 100
        fan: 50
        hysteresis: 3`)
	config, err = loadConfiguration(configPath)
	if err != nil {
		t.Fatalf("loadConfiguration failed: %v", err)
	}
	if config.Fans[0].Inputs[0].Curve != "step" {
		t.Errorf("Curve = %q, want step when omitted", config.Fans[0].Inputs[0].Curve)
	}
}

func TestLoadConfiguration_CurveRampField(t *testing.T) {
	configPath := createTempConfig(t, `update-ms: 5
fans:
  - gpu: GPU-test-0001
    curve: ramp
    temperature-ranges:
      - max: 100
        fan: 50
        hysteresis: 3`)
	config, err := loadConfiguration(configPath)
	if err != nil {
		t.Fatalf("loadConfiguration failed: %v", err)
	}
	if config.Fans[0].Inputs[0].Curve != "ramp" {
		t.Errorf("Curve = %q, want ramp", config.Fans[0].Inputs[0].Curve)
	}
}

func TestLoadConfiguration_InvalidCurveRejected(t *testing.T) {
	configPath := createTempConfig(t, `update-ms: 5
fans:
  - gpu: GPU-test-0001
    curve: squiggle
    temperature-ranges:
      - max: 100
        fan: 50
        hysteresis: 3`)
	if _, err := loadConfiguration(configPath); err == nil {
		t.Error("loadConfiguration accepted an unknown curve mode, want error")
	}
}

func TestLoadConfiguration_GammaDefaults(t *testing.T) {
	// Unset gamma on gcurve means the default of 2.
	configPath := createTempConfig(t, `update-ms: 5
fans:
  - gpu: GPU-test-0001
    curve: gcurve
    temperature-ranges:
      - max: 100
        fan: 50
        hysteresis: 3`)
	config, err := loadConfiguration(configPath)
	if err != nil {
		t.Fatalf("loadConfiguration failed: %v", err)
	}
	if config.Fans[0].Inputs[0].Gamma != 2 {
		t.Errorf("Gamma = %v, want 2 by default", config.Fans[0].Inputs[0].Gamma)
	}

	// An explicit gamma is kept.
	configPath = createTempConfig(t, `update-ms: 5
fans:
  - gpu: GPU-test-0001
    curve: gcurve
    gamma: 0.5
    temperature-ranges:
      - max: 100
        fan: 50
        hysteresis: 3`)
	config, err = loadConfiguration(configPath)
	if err != nil {
		t.Fatalf("loadConfiguration failed: %v", err)
	}
	if config.Fans[0].Inputs[0].Gamma != 0.5 {
		t.Errorf("Gamma = %v, want 0.5", config.Fans[0].Inputs[0].Gamma)
	}

	// NaN gamma is not a usable exponent; it gets the default of 2.
	configPath = createTempConfig(t, `update-ms: 5
fans:
  - gpu: GPU-test-0001
    curve: gcurve
    gamma: .nan
    temperature-ranges:
      - max: 100
        fan: 50
        hysteresis: 3`)
	config, err = loadConfiguration(configPath)
	if err != nil {
		t.Fatalf("loadConfiguration failed: %v", err)
	}
	if config.Fans[0].Inputs[0].Gamma != 2 {
		t.Errorf("Gamma = %v, want 2 for NaN gamma", config.Fans[0].Inputs[0].Gamma)
	}
}

func TestManagedByUUID(t *testing.T) {
	configGPUs := []CardAction{
		{UUID: "GPU-b"},
		{UUID: "GPU-a"},
		{UUID: "GPU-c"},
	}

	// Happy path: config entries out of order relative to hardware order;
	// the mapping points each hardware index at its config index.
	hardware := []string{"GPU-a", "GPU-b", "GPU-c"}
	got := managedByUUID(configGPUs, hardware)
	want := []int{1, 0, 2}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("managedByUUID = %v, want %v", got, want)
	}

	// Unmatched hardware stays unmanaged (-1), even with extra cards present.
	hardware = []string{"GPU-b", "GPU-unknown", "GPU-x"}
	got = managedByUUID(configGPUs, hardware)
	want = []int{0, -1, -1}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("managedByUUID = %v, want %v", got, want)
	}

	// An unreadable hardware UUID (empty string) never matches anything,
	// not even an empty-UUID config entry: unmanaged means unmanaged.
	configGPUs = []CardAction{{UUID: ""}, {UUID: "GPU-real"}}
	hardware = []string{"", "GPU-real"}
	got = managedByUUID(configGPUs, hardware)
	want = []int{-1, 1}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("managedByUUID = %v, want %v", got, want)
	}

	// Empty inputs map to empty output.
	if got := managedByUUID(nil, nil); len(got) != 0 {
		t.Errorf("managedByUUID(nil, nil) = %v, want empty", got)
	}
	if got := managedByUUID(configGPUs, nil); len(got) != 0 {
		t.Errorf("managedByUUID(config, nil) = %v, want empty", got)
	}
}

// --- Hardware tests -------------------------------------------------------
//
// These exercise the NVML paths that cannot be faked: real device handles,
// real UUIDs, and (as root) real fan/power writes. Every test skips itself
// when the driver is unavailable or no NVIDIA device exists, so they are
// harmless on GPU-less machines.

func requireNVML(t *testing.T) int {
	t.Helper()
	if err := nvml.Init(); err != nil {
		t.Skipf("NVML unavailable: %v", err)
	}
	t.Cleanup(func() {
		if err := nvml.Shutdown(); err != nil {
			t.Errorf("nvml.Shutdown during cleanup: %v", err)
		}
	})
	count, err := nvml.DeviceGetCount()
	if err != nil {
		t.Skipf("DeviceGetCount failed: %v", err)
	}
	if count == 0 {
		t.Skip("no NVIDIA devices")
	}
	return int(count)
}

func requireRoot(t *testing.T) {
	t.Helper()
	if os.Geteuid() != 0 {
		t.Skip("writing GPU state requires root")
	}
}

func TestHardware_UUIDsAreUniqueAndMapToConfig(t *testing.T) {
	count := requireNVML(t)

	hardwareUUIDs := make([]string, count)
	seen := make(map[string]bool, count)
	for i := range count {
		device, err := nvml.NewDeviceByIndex(uint32(i))
		if err != nil {
			t.Fatalf("GPU %d: NewDeviceByIndex: %v", i, err)
		}
		uuid, err := device.UUID()
		if err != nil {
			t.Fatalf("GPU %d: UUID: %v", i, err)
		}
		if uuid == "" {
			t.Fatalf("GPU %d reports an empty UUID", i)
		}
		if seen[uuid] {
			t.Fatalf("GPU %d shares UUID %q with an earlier device", i, uuid)
		}
		seen[uuid] = true
		hardwareUUIDs[i] = uuid
	}

	// A config listing exactly these UUIDs in reverse order must map each
	// hardware index back to its own entry, this is the same matching the
	// daemon performs at startup against the real config.
	configGPUs := make([]CardAction, count)
	for i, uuid := range hardwareUUIDs {
		configGPUs[count-1-i] = CardAction{UUID: uuid}
	}
	got := managedByUUID(configGPUs, hardwareUUIDs)
	for i := range got {
		if got[i] != count-1-i {
			t.Errorf("managedByUUID[%d] = %d, want %d", i, got[i], count-1-i)
		}
	}
}

func TestReconcileCriticalTemp_RealHardware(t *testing.T) {
	count := requireNVML(t)

	config := Config{}
	for i := range count {
		config.GPUs = append(config.GPUs, CardAction{
			UUID:         fmt.Sprintf("test-%d", i),
			CriticalTemp: 200, // deliberately above any hardware shutdown threshold
		})
	}
	managed := make([]int, count)
	for i := range managed {
		managed[i] = i
	}
	// Unmanaged hardware must be skipped without panicking or mutating config.
	if count > 1 {
		managed[count-1] = -1
	}

	reconcileCriticalTemp(&config, &daemonState{managedByIndex: managed})

	for i, g := range config.GPUs {
		if managed[i] < 0 {
			continue
		}
		if g.CriticalTemp <= 0 {
			t.Errorf("GPU %d: critical_temp = %d after reconcile", i, g.CriticalTemp)
		}
		if g.ShutdownTemp > 0 && g.CriticalTemp >= g.ShutdownTemp {
			t.Errorf("GPU %d: critical_temp %d not clamped below shutdown threshold %d", i, g.CriticalTemp, g.ShutdownTemp)
		}
		// The reconciled thresholds must make real readings plausible
		// this is the exact check the monitoring loop applies.
		device, err := nvml.NewDeviceByIndex(uint32(i))
		if err != nil {
			t.Fatalf("GPU %d: NewDeviceByIndex: %v", i, err)
		}
		if temp, err := device.Temperature(nvml.TemperatureGpu); err == nil {
			if plausible, _ := plausibleTemperature(int(temp), g.ShutdownTemp); !plausible {
				t.Errorf("GPU %d: real reading %d°C rejected by plausibleTemperature (shutdown=%d)", i, temp, g.ShutdownTemp)
			}
		}
	}
}

func TestHardware_ReadQueriesAreSane(t *testing.T) {
	count := requireNVML(t)
	for i := range count {
		device, err := nvml.NewDeviceByIndex(uint32(i))
		if err != nil {
			t.Fatalf("GPU %d: NewDeviceByIndex: %v", i, err)
		}
		fans, err := device.NumFans()
		if err != nil {
			t.Errorf("GPU %d: NumFans: %v", i, err)
			continue
		}
		for f := range int(fans) {
			speed, err := device.FanSpeedV2(uint32(f))
			if err != nil {
				t.Errorf("GPU %d fan %d: FanSpeedV2: %v", i, f, err)
				continue
			}
			if speed > 100 {
				t.Errorf("GPU %d fan %d: speed %d outside 0-100", i, f, speed)
			}
		}
		var minMW, maxMW uint32
		if err := device.PowerManagementLimitConstraints(&minMW, &maxMW); err == nil {
			if minMW > maxMW {
				t.Errorf("GPU %d: power limit constraints inverted: min %d > max %d", i, minMW, maxMW)
			}
			if cur, err := device.PowerManagementLimit(); err == nil {
				if cur < minMW || cur > maxMW {
					t.Errorf("GPU %d: current power limit %d mW outside [%d, %d]", i, cur, minMW, maxMW)
				}
			}
		}
	}
}

func TestApplyPowerLimit_RealHardware(t *testing.T) {
	requireNVML(t)
	requireRoot(t)

	device, err := nvml.NewDeviceByIndex(0)
	if err != nil {
		t.Fatalf("NewDeviceByIndex: %v", err)
	}
	var minMW, maxMW uint32
	if err := device.PowerManagementLimitConstraints(&minMW, &maxMW); err != nil {
		t.Skipf("power limit constraints unavailable: %v", err)
	}
	origMW, err := device.PowerManagementLimit()
	if err != nil {
		t.Skipf("current power limit unavailable: %v", err)
	}
	t.Cleanup(func() {
		// Best effort: leave the driver exactly as we found it.
		if err := device.SetPowerManagementLimit(origMW); err != nil {
			t.Errorf("restoring power limit to %d mW: %v", origMW, err)
		}
	})

	// A limit far above the hardware maximum must be clamped to it, and a
	// limit far below the minimum clamped up: the same clamping applyPowerLimit
	// performs for user configs.
	applyPowerLimit(Config{GPUs: []CardAction{{UUID: "test", PowerLimitW: int((maxMW + 50000) / 1000)}}}, &daemonState{managedByIndex: []int{0}})
	if got, err := device.PowerManagementLimit(); err != nil {
		t.Fatalf("reading back power limit: %v", err)
	} else if got != maxMW {
		t.Errorf("power limit = %d mW after over-max request, want %d mW (clamped)", got, maxMW)
	}

	if minMW > 1000 {
		applyPowerLimit(Config{GPUs: []CardAction{{UUID: "test", PowerLimitW: 1}}}, &daemonState{managedByIndex: []int{0}})
		if got, err := device.PowerManagementLimit(); err != nil {
			t.Fatalf("reading back power limit: %v", err)
		} else if got != minMW {
			t.Errorf("power limit = %d mW after under-min request, want %d mW (clamped)", got, minMW)
		}
	}
}

func TestFanControlPolicy_RoundTrip(t *testing.T) {
	requireNVML(t)
	requireRoot(t)

	device, err := nvml.NewDeviceByIndex(0)
	if err != nil {
		t.Fatalf("NewDeviceByIndex: %v", err)
	}
	fans, err := device.NumFans()
	if err != nil || fans <= 0 {
		t.Skipf("no controllable fans reported (err=%v)", err)
	}

	origPolicy, err := device.FanControlPolicy(0)
	if err != nil {
		t.Skipf("fan control policy unreadable: %v", err)
	}
	t.Cleanup(func() {
		if err := device.SetFanControlPolicy(0, origPolicy); err != nil {
			t.Errorf("restoring fan policy %v: %v", origPolicy, err)
		}
	})

	// On GeForce cards NVML fan writes are frequently NotSupported: that is a
	// driver fact, not a bug, so a failed write skips rather than fails.
	if err := device.SetFanControlPolicy(0, nvml.FanPolicyManual); err != nil {
		t.Skipf("fan control not supported by this driver/GPU: %v", err)
	}
	// Command 70%, not merely "some speed": most consumer GeForce cards keep
	// their fans stopped below ~50%, so a lower command could leave the
	// tachometer at 0 no matter what the driver accepted.
	const testSpeed = 70
	if err := device.SetFanSpeed(0, testSpeed); err != nil {
		t.Skipf("setting fan speed not supported: %v", err)
	}
	// Verify the write physically took effect: poll the tachometer until the fan
	// actually spins up (the tachometer lags the command by a second or two).
	deadline := time.Now().Add(10 * time.Second)
	for {
		got, err := device.FanSpeedV2(0)
		if err != nil {
			t.Errorf("reading fan speed: %v", err)
			break
		}
		if got > 0 {
			break // fan responded to the command
		}
		if time.Now().After(deadline) {
			t.Errorf("fan still at 0%% after commanding %d%% for 10s: the write did not physically take effect", testSpeed)
			break
		}
		time.Sleep(250 * time.Millisecond)
	}
}

// ---- unified sources/fans shape -------------------

func TestParseSourceAddress(t *testing.T) {
	tests := []struct {
		ref    string
		kind   sourceKind
		uuid   string
		hwmon  string
		file   string
		wantOK bool
	}{
		{ref: "gpu:GPU-abc", kind: sourceGPU, uuid: "GPU-abc", wantOK: true},
		{ref: "k10temp:temp1_input", kind: sourceHwmon, hwmon: "k10temp", file: "temp1_input", wantOK: true},
		{ref: " gpu:GPU-abc ", kind: sourceGPU, uuid: "GPU-abc", wantOK: true}, // trimmed
		{ref: "", wantOK: false},
		{ref: "gpu:", wantOK: false},                                // empty UUID
		{ref: "gpu:  ", wantOK: false},                              // empty UUID after trim
		{ref: "bare-filename", wantOK: false},                       // no context to resolve
		{ref: "/sys/class/hwmon/hwmon0/temp1_input", wantOK: false}, // absolute paths are gone
		{ref: "powercap:intel-rapl:0", wantOK: false},               // belongs in a power: field
		{ref: "jc42@6-0018:temp1_input", kind: sourceHwmon, hwmon: "jc42@6-0018", file: "temp1_input", wantOK: true}, // device discriminator
		{ref: "k10temp@0000:00:18.3:Tccd1", kind: sourceHwmon, hwmon: "k10temp@0000:00:18.3", file: "Tccd1", wantOK: true}, // PCI discriminator + temp label
		{ref: "k10temp@0000:00:18.3:temp1_input", kind: sourceHwmon, hwmon: "k10temp@0000:00:18.3", file: "temp1_input", wantOK: true},
		{ref: "a:b:c", kind: sourceHwmon, hwmon: "a:b", file: "c", wantOK: true},       // only the last colon separates key from file
		{ref: "a:b:c:d", kind: sourceHwmon, hwmon: "a:b:c", file: "d", wantOK: true},   // a PCI discriminator makes this legal; unknown keys fail at resolution, not parsing
		{ref: ":temp1_input", wantOK: false},  // empty hwmon name
		{ref: "hwmon:", wantOK: false},         // empty filename
	}
	for _, tt := range tests {
		spec, err := parseSourceAddress(tt.ref)
		if tt.wantOK {
			if err != nil {
				t.Errorf("parseSourceAddress(%q) error: %v", tt.ref, err)
				continue
			}
			if spec.Kind != tt.kind || spec.GPUUUID != tt.uuid || spec.Hwmon != tt.hwmon || spec.File != tt.file {
				t.Errorf("parseSourceAddress(%q) = %+v, want kind=%v uuid=%q hwmon=%q file=%q", tt.ref, spec, tt.kind, tt.uuid, tt.hwmon, tt.file)
			}
			continue
		}
		if err == nil {
			t.Errorf("parseSourceAddress(%q) = %+v, want error", tt.ref, spec)
		}
	}
}

// The GUI's source dropdown offers k10temp@0000:00:18.3:Tccd1-style
// addresses: a PCI device discriminator that itself contains colons. The
// whole config must load and the label must resolve to its temp input.
func TestLoadConfiguration_PCIAddressedHwmonSource(t *testing.T) {
	fakeClass := useFakeHwmonRoot(t)
	devDir := filepath.Join(fakeClass, "hwmon0")
	if err := os.Mkdir(devDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{
		"name":        "k10temp",
		"temp1_input": "55000",
		"temp1_label": "Tccd1",
		"pwm1":        "0",
	} {
		if err := os.WriteFile(filepath.Join(devDir, name), []byte(content+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// The scan's device field is the base name of the device symlink: a PCI
	// address here is exactly the user's k10temp@0000:00:18.3 discriminator.
	if err := os.Symlink("../../../0000:00:18.3", filepath.Join(devDir, "device")); err != nil {
		t.Fatal(err)
	}

	config, err := loadConfiguration(createTempConfig(t, `update-ms: 5
sensor-samples: 1
fans:
  - hwmon: k10temp@0000:00:18.3
    channels: [1]
    inputs:
      - source: k10temp@0000:00:18.3:Tccd1
        temperature-ranges:
          - max: 60
            fan: 20
`))
	if err != nil {
		t.Fatalf("a PCI-addressed source must parse: %v", err)
	}

	hwmonDirs, hwmonLabels, err := resolveHwmonDirs(hwmonNamesInConfig(config))
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := hwmonDirs["k10temp@0000:00:18.3"]; !ok {
		t.Fatalf("resolveHwmonDirs = %v, want the PCI-addressed key", hwmonDirs)
	}
	resolveFanRows(&config, nil, hwmonDirs, hwmonLabels, nil)
	if config.Fans[0].disabled {
		t.Fatal("the fan should be enabled against the fake tree")
	}
	if in := config.Fans[0].Inputs[0]; in.disabled || in.sourceIdx < 0 {
		t.Fatalf("the label source should resolve: disabled=%v sourceIdx=%d", in.disabled, in.sourceIdx)
	}
	state := newDaemonState(config, nil, nil)
	wireSourceRuntimes(config, state, nil, hwmonDirs, hwmonLabels)

	captureLogOutput(t, func() {
		processDevices(config, state, false)
	})

	// 55°C is within the max-60 range at 20%: (20*255+50)/100 = 51.
	got, err := agentInt("hwmon-pwm", "hwmon0", "1")
	if err != nil {
		t.Fatalf("reading pwm1: %v", err)
	}
	if got != 51 {
		t.Errorf("pwm1 = %d, want 51 (20%%)", got)
	}
}

func TestLoadConfiguration_SourceSpecForms(t *testing.T) {
	// Scalar shorthand: parsing yields the source, and validation defaults
	// its smoothing to median.
	configPath := createTempConfig(t, `update-ms: 5
fans:
  - hwmon: it8686
    channels: [1]
    source: k10temp:temp1_input
    temperature-ranges:
      - max: 100
        fan: 50`)
	config, err := loadConfiguration(configPath)
	if err != nil {
		t.Fatalf("loadConfiguration failed: %v", err)
	}
	if len(config.sourceList) != 2 {
		t.Fatalf("sourceList has %d rows, want 2 (dummy + 1)", len(config.sourceList))
	}
	spec := config.sourceList[1]
	if spec.Kind != sourceHwmon || spec.Hwmon != "k10temp" || spec.File != "temp1_input" {
		t.Errorf("source row = %+v, want hwmon k10temp/temp1_input", spec)
	}
	if spec.Smoothing != smoothingMedian {
		t.Errorf("smoothing = %q, want median default", spec.Smoothing)
	}

	// Map form: explicit smoothing is kept, power rides along.
	configPath = createTempConfig(t, `update-ms: 5
sources:
  cputemp:
    hwmon: k10temp
    file: temp1_input
    smoothing: mean
    power: powercap:intel-rapl:0
fans:
  - hwmon: it8686
    channels: [1]
    source: cputemp
    temperature-ranges:
      - max: 100
        fan: 50`)
	config, err = loadConfiguration(configPath)
	if err != nil {
		t.Fatalf("loadConfiguration failed: %v", err)
	}
	if len(config.sourceList) != 2 {
		t.Fatalf("sourceList has %d rows, want 2 (dummy + 1)", len(config.sourceList))
	}
	spec = config.sourceList[1]
	if spec.Kind != sourceHwmon || spec.Hwmon != "k10temp" || spec.File != "temp1_input" {
		t.Errorf("source row = %+v, want hwmon k10temp/temp1_input", spec)
	}
	if spec.Smoothing != smoothingMean {
		t.Errorf("smoothing = %q, want mean", spec.Smoothing)
	}
	if spec.Power == "" {
		t.Errorf("power = %q, want the counter address", spec.Power)
	}
	if !spec.suppliesPower() {
		t.Errorf("source with a power: address must supply power")
	}

	// Map form missing hwmon: or file: is rejected.
	configPath = createTempConfig(t, `update-ms: 5
sources:
  broken:
    hwmon: k10temp
fans:
  - hwmon: it8686
    channels: [1]
    source: broken
    temperature-ranges:
      - max: 100
        fan: 50`)
	if _, err := loadConfiguration(configPath); err == nil {
		t.Errorf("map source form missing file: should fail")
	}
}

func TestLoadConfiguration_SourceDedupe(t *testing.T) {
	// Two fan items sharing one source: the source resolves to a single row
	// and both rows reference the same SourceSpec.
	configPath := createTempConfig(t, `update-ms: 5
fans:
  - hwmon: it8686
    channels: [1]
    source: k10temp:temp1_input
    temperature-ranges:
      - max: 100
        fan: 50
  - hwmon: it8686
    channels: [2]
    source: k10temp:temp1_input
    temperature-ranges:
      - max: 100
        fan: 50`)
	config, err := loadConfiguration(configPath)
	if err != nil {
		t.Fatalf("loadConfiguration failed: %v", err)
	}
	if len(config.sourceList) != 2 {
		t.Fatalf("sourceList has %d rows, want 2 (dummy + 1 deduped)", len(config.sourceList))
	}
	if config.Fans[0].Inputs[0].sourceIdx != config.Fans[1].Inputs[0].sourceIdx || config.Fans[0].Inputs[0].sourceIdx != 1 {
		t.Errorf("fan rows index sources %d and %d, want both 1", config.Fans[0].Inputs[0].sourceIdx, config.Fans[1].Inputs[0].sourceIdx)
	}

	// Two distinct sources get distinct rows.
	configPath = createTempConfig(t, `update-ms: 5
fans:
  - hwmon: it8686
    channels: [1]
    source: k10temp:temp1_input
    temperature-ranges:
      - max: 100
        fan: 50
  - hwmon: nct6798
    channels: [1]
    source: nct6798:temp1_input
    temperature-ranges:
      - max: 100
        fan: 50`)
	config, err = loadConfiguration(configPath)
	if err != nil {
		t.Fatalf("loadConfiguration failed: %v", err)
	}
	if len(config.sourceList) != 3 {
		t.Fatalf("sourceList has %d rows, want 3 (dummy + 2 distinct)", len(config.sourceList))
	}
	if config.Fans[0].Inputs[0].sourceIdx == config.Fans[1].Inputs[0].sourceIdx {
		t.Errorf("distinct sources share row %d", config.Fans[0].Inputs[0].sourceIdx)
	}
}

func TestLoadConfiguration_InputsMix(t *testing.T) {
	// The mixing form: one fan, two sources, each input resolved to its own
	// source row; inputs sharing a source dedupe as ever.
	configPath := createTempConfig(t, `update-ms: 5
fans:
  - hwmon: it8686_80060607
    channels: [1]
    inputs:
      - source: sensor-a:temp1_input
        temperature-ranges:
          - max: 100
            fan: 50
      - source: sensor-b:temp1_input
        temperature-ranges:
          - max: 100
            fan: 60
      - source: sensor-b:temp1_input
        temperature-ranges:
          - max: 100
            fan: 60`)
	config, err := loadConfiguration(configPath)
	if err != nil {
		t.Fatalf("loadConfiguration failed: %v", err)
	}
	in := config.Fans[0].Inputs
	if len(in) != 3 {
		t.Fatalf("fan has %d inputs, want 3", len(in))
	}
	if in[0].sourceIdx == in[1].sourceIdx {
		t.Errorf("distinct input sources share row %d", in[0].sourceIdx)
	}
	if in[1].sourceIdx != in[2].sourceIdx {
		t.Errorf("identical input sources index rows %d and %d, want equal (dedupe)", in[1].sourceIdx, in[2].sourceIdx)
	}
	if len(config.sourceList) != 3 {
		t.Errorf("sourceList has %d rows, want 3 (dummy + 2 deduped)", len(config.sourceList))
	}
}

func TestLoadConfiguration_InputsMixRejectsFlatKeys(t *testing.T) {
	// With inputs: the flat source/curve sugar is a validation error, not
	// silently ignored.
	for key, val := range map[string]string{
		"source":             "sensor-a:temp1_input",
		"curve-ref":          "nope",
		"temperature-ranges": "[{max: 100, fan: 50}]",
		"curve":              "step",
		"gamma":              "2",
		"floor-temperature":  "10",
		"min-hold-w":         "20",
	} {
		configPath := createTempConfig(t, fmt.Sprintf(`update-ms: 5
fans:
  - hwmon: it8686_80060607
    channels: [1]
    %s: %s
    inputs:
      - source: sensor-a:temp1_input
        temperature-ranges:
          - max: 100
            fan: 50
`, key, val))
		if _, err := loadConfiguration(configPath); err == nil {
			t.Errorf("fan with inputs: and flat %q: should be rejected", key)
		} else if !strings.Contains(err.Error(), key) {
			t.Errorf("fan with inputs: and flat %q: error should name the key: %v", key, err)
		}
	}
}

func TestLoadConfiguration_InputsMinHoldWNeedsPowerfulSource(t *testing.T) {
	// min-hold-w is per input: an input whose source supplies no power is a
	// config mistake even when a sibling input could supply one.
	configPath := createTempConfig(t, `update-ms: 5
sources:
  cpu:
    hwmon: k10temp
    file: temp1_input
    power: powercap:intel-rapl:0
fans:
  - hwmon: it8686_80060607
    channels: [1]
    inputs:
      - source: cpu
        min-hold-w: 20
        temperature-ranges:
          - max: 100
            fan: 50
      - source: sensor-a:temp1_input
        min-hold-w: 20
        temperature-ranges:
          - max: 100
            fan: 50`)
	_, err := loadConfiguration(configPath)
	if err == nil || !strings.Contains(err.Error(), "min-hold-w") {
		t.Fatalf("loadConfiguration err = %v, want rejection naming min-hold-w", err)
	}
	if !strings.Contains(err.Error(), "inputs[1]") {
		t.Errorf("error should point at the offending input: %v", err)
	}
}

func TestAgentIntAndSampleReadings(t *testing.T) {
	dir := useFakeHwmonRoot(t)
	devDir := filepath.Join(dir, "hwmon0")
	if err := os.Mkdir(devDir, 0o755); err != nil {
		t.Fatal(err)
	}
	tempPath := filepath.Join(devDir, "temp1_input")
	if err := os.WriteFile(tempPath, []byte("51250\n"), 0o644); err != nil {
		t.Fatalf("writing fake sysfs file: %v", err)
	}
	got, err := agentInt("hwmon-temp", "hwmon0", "1")
	if err != nil || got != 51250 {
		t.Errorf("agentInt(hwmon-temp) = (%d, %v), want (51250, nil)", got, err)
	}

	// Non-integer content is an error, not a silent zero.
	badPath := filepath.Join(devDir, "pwm1")
	if err := os.WriteFile(badPath, []byte("not-a-number\n"), 0o644); err != nil {
		t.Fatalf("writing fake sysfs file: %v", err)
	}
	if _, err := agentInt("hwmon-pwm", "hwmon0", "1"); err == nil {
		t.Errorf("agentInt on garbage content should fail")
	}
	if _, err := agentInt("hwmon-temp", "hwmon-missing", "1"); err == nil {
		t.Errorf("agentInt on a missing device should fail")
	}

	// sampleReadings drops implausible readings before they reach the
	// combine step; a read error fails the whole window.
	// sampleReadings works in °C, the unit plausibleTemperature compares.
	readings := []int{50, 200, 51} // 200 is a glitch above any ceiling
	i := 0
	kept, err := sampleReadings(func() (int, error) {
		v := readings[i]
		i++
		return v, nil
	}, 3, 0, 125)
	if err != nil {
		t.Fatalf("sampleReadings: %v", err)
	}
	if !reflect.DeepEqual(kept, []int{50, 51}) {
		t.Errorf("kept = %v, want [50 51]", kept)
	}
	if _, err := sampleReadings(func() (int, error) {
		return 0, errors.New("sysfs gone")
	}, 2, 0, 125); err == nil {
		t.Errorf("sampleReadings should propagate read errors")
	}
}

// The number of monitored temperature sources must not multiply the cycle
// time: sampleAllSources samples them concurrently, each paced across the
// update-ms window, so the cycle stays ~one window long regardless of source
// count. Sequential sampling of 8 sources × 4 samples @ 200ms window would
// take ~1.2s; concurrent takes ~150ms.
func TestSampleAllSourcesIsConcurrent(t *testing.T) {
	const sources, samples, windowMs = 8, 4, 200
	dir := useFakeHwmonRoot(t)
	config := Config{TimeToUpdate: windowMs, SensorSamples: samples}
	config.sourceList = make([]SourceSpec, sources+1) // row 0 is the dummy
	for row := 1; row <= sources; row++ {
		devDir := filepath.Join(dir, fmt.Sprintf("hwmon%d", row))
		if err := os.Mkdir(devDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(devDir, "temp1_input"), []byte("50000\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		config.sourceList[row] = SourceSpec{Kind: sourceHwmon}
	}
	s := newDaemonState(config, nil, nil)
	for row := 1; row <= sources; row++ {
		s.sources[row] = sourceRuntime{devIdx: -1, hwmonDir: fmt.Sprintf("hwmon%d", row), tempN: 1}
	}
	start := time.Now()
	temps, sampled := sampleAllSources(config, s)
	elapsed := time.Since(start)
	if elapsed >= 600*time.Millisecond {
		t.Fatalf("sampleAllSources took %v: sampling %d sources appears serialized", elapsed, sources)
	}
	for row := 1; row <= sources; row++ {
		if !sampled[row] || temps[row] != 50 {
			t.Errorf("source row %d: sampled=%v temp=%d, want sampled and 50", row, sampled[row], temps[row])
		}
	}
}

func TestCombineSmoothing(t *testing.T) {
	tests := []struct {
		name      string
		values    []int
		smoothing string
		want      int
	}{
		{"median odd", []int{50, 10, 30}, smoothingMedian, 30},
		{"median even rounds half away from zero", []int{10, 21}, smoothingMedian, 16},
		{"mean rounds", []int{10, 20, 25}, smoothingMean, 18},
		{"unknown falls back to median", []int{50, 10, 30}, "wat", 30},
		{"empty is zero", nil, smoothingMean, 0},
	}
	for _, tt := range tests {
		if got := combineSmoothing(tt.values, tt.smoothing); got != tt.want {
			t.Errorf("combineSmoothing(%v, %q) = %d, want %d", tt.values, tt.smoothing, got, tt.want)
		}
	}
}

func TestCurveRefResolution(t *testing.T) {
	// A curve-ref fills the fan's inline curve keys from the named graph.
	var configPath string
	configPath = createTempConfig(t, `update-ms: 5
curves:
  shared:
    curve: gcurve
    gamma: 1.5
    temperature-ranges:
      - max: 100
        fan: 50
fans:
  - gpu: GPU-test-0001
    curve-ref: shared
`)
	config, err := loadConfiguration(configPath)
	if err != nil {
		t.Fatalf("loadConfiguration failed: %v", err)
	}
	if config.Fans[0].Inputs[0].Curve != "gcurve" || config.Fans[0].Inputs[0].Gamma != 1.5 || len(config.Fans[0].Inputs[0].TemperatureRanges) != 1 {
		t.Errorf("curve-ref did not resolve into the fan: curve=%q gamma=%v ranges=%v", config.Fans[0].Inputs[0].Curve, config.Fans[0].Inputs[0].Gamma, config.Fans[0].Inputs[0].TemperatureRanges)
	}

	// An unknown curve-ref names the problem in the error.
	configPath = createTempConfig(t, `update-ms: 5
fans:
  - gpu: GPU-test-0001
    curve-ref: nope
`)
	if _, err := loadConfiguration(configPath); err == nil || !strings.Contains(err.Error(), "curve-ref") {
		t.Errorf("unknown curve-ref error = %v, want an error mentioning curve-ref", err)
	}

	// curve-ref plus inline curve keys is rejected.
	configPath = createTempConfig(t, `update-ms: 5
curves:
  shared:
    curve: gcurve
    temperature-ranges:
      - max: 100
        fan: 50
fans:
  - gpu: GPU-test-0001
    curve-ref: shared
    curve: step
`)
	if _, err := loadConfiguration(configPath); err == nil || !strings.Contains(err.Error(), "mutually exclusive") {
		t.Errorf("curve-ref + inline curve error = %v, want a mutual-exclusion error", err)
	}
}

func TestMinHoldWRequiresPowerfulSource(t *testing.T) {
	// A sysfs source with no power: address supplies no power, so min-hold-w
	// on it is a config error.
	configPath := createTempConfig(t, `update-ms: 5
sources:
  cputemp:
    hwmon: k10temp
    file: temp1_input
fans:
  - hwmon: it8686
    channels: [1]
    source: cputemp
    min-hold-w: 10
    temperature-ranges:
      - max: 100
        fan: 50`)
	if _, err := loadConfiguration(configPath); err == nil || !strings.Contains(err.Error(), "min-hold-w") {
		t.Errorf("min-hold-w on a powerless source: error = %v, want an error mentioning min-hold-w", err)
	}

	// With a power: address the same config loads.
	configPath = createTempConfig(t, `update-ms: 5
sources:
  cputemp:
    hwmon: k10temp
    file: temp1_input
    power: powercap:intel-rapl:0
fans:
  - hwmon: it8686
    channels: [1]
    source: cputemp
    min-hold-w: 10
    temperature-ranges:
      - max: 100
        fan: 50`)
	if _, err := loadConfiguration(configPath); err != nil {
		t.Errorf("min-hold-w on a powering source: unexpected error: %v", err)
	}
}

func TestCounterPowerW(t *testing.T) {
	// First call establishes the baseline: power unknown.
	st := &energyState{}
	if watts, known := counterPowerW(st, 1000, 0, 1e6); known {
		t.Errorf("first call reported %d W, want unknown", watts)
	}

	// Steady forward motion: 1 J over ~1s at 1e6 scale ≈ 1 W.
	st = &energyState{known: true, raw: 0, at: time.Now().Add(-time.Second)}
	watts, known := counterPowerW(st, 1_000_000, 0, 1e6)
	if !known {
		t.Fatalf("forward delta reported unknown")
	}
	if watts < 0 || watts > 5 {
		t.Errorf("counterPowerW = %d W for 1 J over 1 s, want ~1", watts)
	}

	// A counter with a wrap modulo that went below its last reading continues
	// past the boundary: delta = wrap - old + new.
	st = &energyState{known: true, raw: 900, at: time.Now().Add(-time.Second)}
	watts, known = counterPowerW(st, 400, 1000, 500)
	if !known {
		t.Fatalf("wrapped counter reported unknown")
	}
	if watts < 0 || watts > 5 {
		t.Errorf("counterPowerW = %d W for wrapped 500 units over ~1 s, want ~1", watts)
	}

	// A backwards counter with no known wrap re-baselines and reports unknown.
	st = &energyState{known: true, raw: 500, at: time.Now().Add(-time.Second)}
	if watts, known := counterPowerW(st, 100, 0, 1); known {
		t.Errorf("backwards counter reported %d W, want unknown (re-baselined)", watts)
	}
	if st.raw != 100 {
		t.Errorf("backwards counter baseline = %d, want re-baselined to 100", st.raw)
	}
}

// Some hwmon devices expose a writable pwm%d but no pwm%d_enable file at all
// (corsair-cpro, aquacomputer, max6639, ...); writeSysfsChannel must treat the
// missing enable file as "no manual-mode gate", not a failure. A dangling
// symlink reproduces the ENOENT a plain tmpdir would mask by creating the file.
func TestWriteSysfsChannel_ToleratesMissingEnableFile(t *testing.T) {
	root := useFakeHwmonRoot(t)
	devDir := filepath.Join(root, "hwmon0")
	if err := os.MkdirAll(devDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "no-such-dir", "pwm1_enable"), filepath.Join(devDir, "pwm1_enable")); err != nil {
		t.Fatal(err)
	}
	f := &FanConfig{
		hwmonDir:      "hwmon0",
		pwmEnableMemo: []int{-1}, // enable file absent: nothing to restore
		pwmManualSet:  make([]bool, 1),
	}
	if err := f.writeSysfsChannel(0, 50); err != nil {
		t.Fatalf("writeSysfsChannel with missing enable file: %v", err)
	}
	if got, err := agentInt("hwmon-pwm", "hwmon0", "1"); err != nil || got != 128 {
		t.Errorf("pwm1 after 50%% = (%d, %v), want 128", got, err)
	}
	// Restore is a no-op when there was no startup enable value to put back.
	f.restoreSysfsEnable(nil)
}

func TestWriteSysfsChannel_PercentScalingAndEnableMemo(t *testing.T) {
	root := useFakeHwmonRoot(t)
	for _, name := range []string{"hwmon0", "hwmon1", "hwmon2"} {
		if err := os.Mkdir(filepath.Join(root, name), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	f := &FanConfig{
		hwmonDir:      "hwmon0",
		pwmEnableMemo: []int{2}, // startup value: firmware control
		pwmManualSet:  make([]bool, 1),
	}

	// Config-space percentages map onto the driver's 0-255 contract,
	// rounded to nearest: 0% -> 0, 30% -> 77 (76.5), 50% -> 128 (127.5),
	// 100% -> 255.
	for _, tt := range []struct{ pct, want int }{{0, 0}, {30, 77}, {50, 128}, {100, 255}} {
		if err := f.writeSysfsChannel(0, tt.pct); err != nil {
			t.Fatalf("writeSysfsChannel(%d): %v", tt.pct, err)
		}
		got, err := agentInt("hwmon-pwm", "hwmon0", "1")
		if err != nil || got != tt.want {
			t.Errorf("pwm1 after %d%% = (%d, %v), want %d", tt.pct, got, err, tt.want)
		}
	}
	// The first write flipped the channel to manual, and only once.
	if got, err := agentInt("hwmon-pwm-enable", "hwmon0", "1"); err != nil || got != 1 {
		t.Errorf("pwm1_enable = (%d, %v), want 1", got, err)
	}

	// Restore puts the memoized startup value back, undoing the flip.
	f.restoreSysfsEnable(nil)
	if got, err := agentInt("hwmon-pwm-enable", "hwmon0", "1"); err != nil || got != 2 {
		t.Errorf("pwm1_enable after restore = (%d, %v), want 2", got, err)
	}

	// Floor-release round trip: after a restore puts the channel back in
	// firmware mode, the next write must re-flip enable to manual, or the
	// pwm write lands on a firmware-mode channel (-EBUSY in a real driver).
	f3 := &FanConfig{
		hwmonDir:      "hwmon1",
		pwmEnableMemo: []int{0}, // firmware control at startup
		pwmManualSet:  make([]bool, 1),
	}
	if err := f3.writeSysfsChannel(0, 50); err != nil {
		t.Fatalf("writeSysfsChannel: %v", err)
	}
	f3.restoreSysfsEnable(nil)
	if got, err := agentInt("hwmon-pwm-enable", "hwmon1", "1"); err != nil || got != 0 {
		t.Errorf("pwm1_enable after restore = (%d, %v), want 0", got, err)
	}
	if f3.pwmManualSet[0] {
		t.Error("pwmManualSet still true after restore: resume would skip the enable flip")
	}
	if err := f3.writeSysfsChannel(0, 100); err != nil {
		t.Fatalf("writeSysfsChannel after resume: %v", err)
	}
	if got, err := agentInt("hwmon-pwm-enable", "hwmon1", "1"); err != nil || got != 1 {
		t.Errorf("pwm1_enable after resume = (%d, %v), want 1", got, err)
	}

	// A memo of 1 (already manual at startup) means nothing to restore: the
	// file must not be touched by the restore.
	f2 := &FanConfig{hwmonDir: "hwmon2", pwmEnableMemo: []int{1}, pwmManualSet: make([]bool, 1)}
	if err := f2.writeSysfsChannel(0, 100); err != nil {
		t.Fatalf("writeSysfsChannel: %v", err)
	}
	f2.restoreSysfsEnable(nil) // memo 1: nothing to restore, file keeps the 1
	if got, err := agentInt("hwmon-pwm-enable", "hwmon2", "1"); err != nil || got != 1 {
		t.Errorf("pwm1_enable after restore with memo 1 = (%d, %v), want unchanged 1", got, err)
	}
}

// The critical-temp invariant: critical only ever applies to fans whose
// resolved temperature source is a gpu.
func TestProcessDevices_HwmonSourceNeverCritical(t *testing.T) {
	// Fake /sys/class/hwmon tree: the fan's source reads 95°C.
	fakeClass := useFakeHwmonRoot(t)
	devDir := filepath.Join(fakeClass, "hwmon0")
	if err := os.Mkdir(devDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{"name": "it8686_80060607", "temp1_input": "95000"} {
		if err := os.WriteFile(filepath.Join(devDir, name), []byte(content+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	config, err := loadConfiguration(createTempConfig(t, "update-ms: 5\nsensor-samples: 1\nfans:\n  - hwmon: it8686_80060607\n    channels: [1]\n    source: it8686_80060607:temp1_input\n    temperature-ranges:\n      - max: 40\n        fan: 10\n      - max: 70\n        fan: 70\n"))
	if err != nil {
		t.Fatal(err)
	}

	hwmonDirs, _, err := resolveHwmonDirs(hwmonNamesInConfig(config))
	if err != nil {
		t.Fatal(err)
	}
	resolveFanRows(&config, nil, hwmonDirs, nil, nil)
	if config.Fans[0].disabled {
		t.Fatal("the hwmon fan should be enabled against the fake tree")
	}
	state := newDaemonState(config, nil, nil)
	wireSourceRuntimes(config, state, nil, hwmonDirs, nil)

	captureLogOutput(t, func() {
		processDevices(config, state, false)
	})

	// 95°C lands in the last (unbounded) range at 70%: (70*255+50)/100 = 179
	// on the driver's 0-255 contract (rounded to nearest). Emergency = 255.
	got, err := agentInt("hwmon-pwm", "hwmon0", "1")
	if err != nil {
		t.Fatalf("reading pwm1: %v", err)
	}
	if got != 179 {
		t.Errorf("pwm1 = %d, want 179 (70%%, rounded): an hwmon source must never trigger critical-temp", got)
	}
}

// A fan input's source may name its temp input by the driver-published label
// (the tempN_label file's content) instead of the tempN_input filename; a
// label shared by several inputs of one device is ambiguous and disables it.
func TestResolveFanInput_TempLabelSource(t *testing.T) {
	fakeClass := useFakeHwmonRoot(t)
	mkDev := func(dir string, files map[string]string) {
		devDir := filepath.Join(fakeClass, dir)
		if err := os.Mkdir(devDir, 0o755); err != nil {
			t.Fatal(err)
		}
		for fname, content := range files {
			if err := os.WriteFile(filepath.Join(devDir, fname), []byte(content+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	// hwmon0 labels two inputs "Tctl" (ambiguous); hwmon1 labels one (unique).
	mkDev("hwmon0", map[string]string{
		"name": "it8686_80060607", "temp1_input": "45000", "temp1_label": "Tctl",
		"temp3_input": "45000", "temp3_label": "Tctl",
	})
	mkDev("hwmon1", map[string]string{
		"name": "k10temp", "temp1_input": "45000", "temp1_label": "Tctl",
	})

	config, err := loadConfiguration(createTempConfig(t, "update-ms: 5\nsensor-samples: 1\nfans:\n"+
		"  - hwmon: it8686_80060607\n    channels: [1]\n    source: it8686_80060607:Tctl\n"+
		"    temperature-ranges:\n      - max: 40\n        fan: 10\n"+
		"  - hwmon: k10temp\n    channels: [1]\n    source: k10temp:Tctl\n"+
		"    temperature-ranges:\n      - max: 40\n        fan: 10\n"))
	if err != nil {
		t.Fatal(err)
	}

	hwmonDirs, hwmonLabels, err := resolveHwmonDirs(hwmonNamesInConfig(config))
	if err != nil {
		t.Fatal(err)
	}
	if got := hwmonLabels["k10temp"][1]; got != "Tctl" {
		t.Errorf("hwmonLabels[k10temp][1] = %q, want Tctl", got)
	}

	resolveFanRows(&config, nil, hwmonDirs, hwmonLabels, nil)
	if !config.Fans[0].disabled {
		t.Error("the fan whose label matches two inputs should be disabled")
	}
	if config.Fans[1].disabled {
		t.Error("the fan whose label matches one input should resolve")
	}
}

// Manual mode outranks the floor: a channel under GUI manual control keeps
// its override speed even when every source is below floor-temperature
// (the floor would otherwise hand the channel back to firmware).
func TestProcessDevices_ManualOverrideBeatsFloor(t *testing.T) {
	fakeClass := useFakeHwmonRoot(t)
	devDir := filepath.Join(fakeClass, "hwmon0")
	if err := os.Mkdir(devDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{
		"name":        "it8686_80060607",
		"temp1_input": "30000",
		"pwm1":        "0",
		"pwm1_enable": "0",
	} {
		if err := os.WriteFile(filepath.Join(devDir, name), []byte(content+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	config, err := loadConfiguration(createTempConfig(t, "update-ms: 5\nsensor-samples: 1\nfans:\n  - hwmon: it8686_80060607\n    channels: [1]\n    source: it8686_80060607:temp1_input\n    floor-temperature: 50\n    temperature-ranges:\n      - max: 70\n        fan: 70\n"))
	if err != nil {
		t.Fatal(err)
	}
	hwmonDirs, _, err := resolveHwmonDirs(hwmonNamesInConfig(config))
	if err != nil {
		t.Fatal(err)
	}
	resolveFanRows(&config, nil, hwmonDirs, nil, nil)
	if config.Fans[0].disabled {
		t.Fatal("the hwmon fan should be enabled against the fake tree")
	}
	state := newDaemonState(config, nil, nil)
	wireSourceRuntimes(config, state, nil, hwmonDirs, nil)

	// The GUI manual override: 40% on the only channel.
	if !state.writeChannel(config, 0, 0, 40) {
		t.Fatal("the manual write failed")
	}
	state.manual[0][0] = 40
	state.prevFanSpeeds[0][0] = 40

	out := captureLogOutput(t, func() {
		processDevices(config, state, false)
	})

	// 30°C is below the 50°C floor: the floor branch would hand the channel
	// back to firmware, but the manual override owns it. With every channel
	// manual there is nothing to hand back, so the floor must not log the
	// hand-over either.
	if strings.Contains(out, "leaving fan(s) to driver/firmware control") {
		t.Errorf("floor logged a hand-over it never made:\n%s", out)
	}
	if got, err := agentInt("hwmon-pwm-enable", "hwmon0", "1"); err != nil || got != 1 {
		t.Errorf("pwm1_enable = (%d, %v), want 1: manual mode outranks the floor", got, err)
	}
	if got, err := agentInt("hwmon-pwm", "hwmon0", "1"); err != nil || got != 102 {
		t.Errorf("pwm1 = (%d, %v), want 102 (40%% of 255, rounded)", got, err)
	}

	// Back above the floor, recovery must not claim the daemon "resumed"
	// control it never handed over.
	if err := os.WriteFile(filepath.Join(devDir, "temp1_input"), []byte("60000\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out = captureLogOutput(t, func() {
		processDevices(config, state, false)
	})
	if strings.Contains(out, "resuming manual fan control") {
		t.Errorf("floor logged a resume of control it never held:\n%s", out)
	}
}

// A GUI manual override outranks critical-temp: a channel under manual control
// is not emergency-cooled even when its source reads at or above critical-temp,
// and releasing the override lets the next cycle cool it.
//
// The card action is synthesized by tagging the input's resolved spec as a gpu
// source: cardAction matches on that tag alone, so the emergency branch runs
// without an NVIDIA card, the temperature source staying the fake hwmon one.
func TestProcessDevices_ManualOverrideBeatsCriticalTemp(t *testing.T) {
	fakeClass := useFakeHwmonRoot(t)
	devDir := filepath.Join(fakeClass, "hwmon0")
	if err := os.Mkdir(devDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{
		"name":        "it8686_80060607",
		"temp1_input": "95000",
		"pwm1":        "0",
		"pwm1_enable": "0",
	} {
		if err := os.WriteFile(filepath.Join(devDir, name), []byte(content+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	config, err := loadConfiguration(createTempConfig(t, "update-ms: 5\nsensor-samples: 1\ngpus:\n  - uuid: GPU-manual-test\n    critical-temp: 30\nfans:\n  - hwmon: it8686_80060607\n    channels: [1]\n    source: it8686_80060607:temp1_input\n    temperature-ranges:\n      - max: 70\n        fan: 70\n"))
	if err != nil {
		t.Fatal(err)
	}
	hwmonDirs, _, err := resolveHwmonDirs(hwmonNamesInConfig(config))
	if err != nil {
		t.Fatal(err)
	}
	resolveFanRows(&config, nil, hwmonDirs, nil, nil)
	if config.Fans[0].disabled {
		t.Fatal("the hwmon fan should be enabled against the fake tree")
	}
	config.Fans[0].Inputs[0].resolved.Kind = sourceGPU
	config.Fans[0].Inputs[0].resolved.GPUUUID = "GPU-manual-test"

	state := newDaemonState(config, nil, nil)
	wireSourceRuntimes(config, state, nil, hwmonDirs, nil)

	// The GUI manual override: 40% on the only channel.
	if !state.writeChannel(config, 0, 0, 40) {
		t.Fatal("the manual write failed")
	}
	state.manual[0][0] = 40
	state.prevFanSpeeds[0][0] = 40

	captureLogOutput(t, func() {
		processDevices(config, state, false)
	})

	// 95°C is at or above the 30°C critical-temp: emergency cooling would
	// write 100% (255), but the manual override owns the channel.
	if got, err := agentInt("hwmon-pwm", "hwmon0", "1"); err != nil || got != 102 {
		t.Errorf("pwm1 = (%d, %v), want 102 (40%% of 255): manual mode outranks critical-temp", got, err)
	}

	// Releasing the override hands the channel back: the next cycle
	// emergency-cools it.
	state.manual[0][0] = -1
	captureLogOutput(t, func() {
		processDevices(config, state, false)
	})
	if got, err := agentInt("hwmon-pwm", "hwmon0", "1"); err != nil || got != 255 {
		t.Errorf("pwm1 after release = (%d, %v), want 255 (100%% emergency)", got, err)
	}
}

// The optional name: key labels the fan in the logs instead of the
// positional fans[i] tag.
func TestNamedFanLabelsTheLogs(t *testing.T) {
	fakeClass := useFakeHwmonRoot(t)
	devDir := filepath.Join(fakeClass, "hwmon0")
	if err := os.Mkdir(devDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{"name": "it8686_80060607", "temp1_input": "50000"} {
		if err := os.WriteFile(filepath.Join(devDir, name), []byte(content+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	config, err := loadConfiguration(createTempConfig(t, "update-ms: 5\nsensor-samples: 1\nfans:\n  - name: sys-fan\n    hwmon: it8686_80060607\n    channels: [1]\n    source: it8686_80060607:temp1_input\n    temperature-ranges:\n      - max: 60\n        fan: 50\n"))
	if err != nil {
		t.Fatal(err)
	}
	hwmonDirs, _, err := resolveHwmonDirs(hwmonNamesInConfig(config))
	if err != nil {
		t.Fatal(err)
	}
	resolveFanRows(&config, nil, hwmonDirs, nil, nil)
	if config.Fans[0].disabled {
		t.Fatal("the named fan should be enabled against the fake tree")
	}
	state := newDaemonState(config, nil, nil)
	wireSourceRuntimes(config, state, nil, hwmonDirs, nil)

	out := captureLogOutput(t, func() {
		processDevices(config, state, false)
	})
	if !strings.Contains(out, "Updated sys-fan channel ") {
		t.Errorf("the name: key did not label the log line:\n%s", out)
	}
	if strings.Contains(out, "Updated fans[0]") {
		t.Errorf("the positional fans[0] tag was used despite name::\n%s", out)
	}
}

func TestProcessDevices_InputsMixRunsMaxOfInputs(t *testing.T) {
	// One fan, two hwmon temperature sources, each input with its own curve:
	// the fan channel runs the higher percentage of the two, and follows it as
	// the hotter source changes.
	fakeClass := useFakeHwmonRoot(t)
	mk := func(dirname, name string, temp int) {
		devDir := filepath.Join(fakeClass, dirname)
		if err := os.Mkdir(devDir, 0o755); err != nil {
			t.Fatal(err)
		}
		for file, content := range map[string]string{"name": name, "temp1_input": fmt.Sprintf("%d000", temp)} {
			if err := os.WriteFile(filepath.Join(devDir, file), []byte(content+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	mk("hwmon0", "it8686_80060607", 0) // fan identity's own device; no temp needed
	mk("hwmon1", "sensor-a", 30)
	mk("hwmon2", "sensor-b", 90)

	configPath := createTempConfig(t, `update-ms: 5
sensor-samples: 1
fans:
  - hwmon: it8686_80060607
    channels: [1]
    inputs:
      - source: sensor-a:temp1_input
        temperature-ranges:
          - max: 40
            fan: 20
          - max: 100
            fan: 80
      - source: sensor-b:temp1_input
        temperature-ranges:
          - max: 40
            fan: 30
          - max: 100
            fan: 60`)
	config, err := loadConfiguration(configPath)
	if err != nil {
		t.Fatal(err)
	}
	hwmonDirs, _, err := resolveHwmonDirs(hwmonNamesInConfig(config))
	if err != nil {
		t.Fatal(err)
	}
	resolveFanRows(&config, nil, hwmonDirs, nil, nil)
	if config.Fans[0].disabled {
		t.Fatal("the mixed fan should be enabled against the fake tree")
	}
	state := newDaemonState(config, nil, nil)
	wireSourceRuntimes(config, state, nil, hwmonDirs, nil)

	// 30°C maps to 20%, 90°C to 60%: max is 60% = 153 on the 0-255 contract.
	captureLogOutput(t, func() { processDevices(config, state, false) })
	if got, err := agentInt("hwmon-pwm", "hwmon0", "1"); err != nil {
		t.Fatalf("reading pwm1: %v", err)
	} else if got != 153 {
		t.Errorf("pwm1 = %d, want 153 (60%%, the hotter input)", got)
	}

	// sensor-a climbs to 55°C: its top band demands 80%, which now wins.
	if err := os.WriteFile(filepath.Join(fakeClass, "hwmon1", "temp1_input"), []byte("55000\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	captureLogOutput(t, func() { processDevices(config, state, false) })
	if got, err := agentInt("hwmon-pwm", "hwmon0", "1"); err != nil {
		t.Fatalf("reading pwm1: %v", err)
	} else if got != 204 {
		t.Errorf("pwm1 = %d, want 204 (80%%, the hotter input)", got)
	}
}

// hwmon channels are 1-based: channel N drives pwmN, matching sysfs.
func TestLoadConfiguration_HwmonChannelsAreOneBased(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	err := os.WriteFile(path, []byte("fans:\n  - hwmon: it8686_80060607\n    channels: [0]\n    source: it8686_80060607:temp1_input\n    mode: manual\n    speed: 100\n"), 0o644)
	if err != nil {
		t.Fatal(err)
	}
	_, err = loadConfiguration(path)
	if err == nil || !strings.Contains(err.Error(), "1-based") {
		t.Fatalf("loadConfiguration err = %v, want rejection mentioning 1-based", err)
	}
}

// Duplicate hwmon names are warned about only when the config references the
// name; unused system duplicates are noise.
func TestResolveHwmonDirs_DupWarnOnlyForUsedName(t *testing.T) {
	dir := useFakeHwmonRoot(t)
	for _, hw := range []string{"hwmon0", "hwmon1"} {
		sub := filepath.Join(dir, hw)
		if err := os.Mkdir(sub, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(sub, "name"), []byte("dup\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	var buf strings.Builder
	old := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(old)

	if _, _, err := resolveHwmonDirs(nil); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(buf.String(), "duplicate") {
		t.Fatalf("unused duplicate warned about:\n%s", buf.String())
	}
	buf.Reset()
	if _, _, err := resolveHwmonDirs(map[string]bool{"dup": true}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(buf.String(), "duplicate") {
		t.Fatalf("used duplicate not warned about:\n%s", buf.String())
	}
}

func TestResolveHwmonDirs_FakeTree(t *testing.T) {
	dir := useFakeHwmonRoot(t)
	mk := func(dirname, content string) {
		sub := filepath.Join(dir, dirname)
		if err := os.Mkdir(sub, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", sub, err)
		}
		if err := os.WriteFile(filepath.Join(sub, "name"), []byte(content+"\n"), 0o644); err != nil {
			t.Fatalf("writing name: %v", err)
		}
	}
	mk("hwmon0", "it8686_80060607")
	mk("hwmon1", "nvme")
	mk("hwmon2", "it8686_80060607") // duplicate name: first directory wins
	// Bus-address discriminator symlinks, as sysfs exposes them.
	for link, target := range map[string]string{
		filepath.Join(dir, "hwmon0", "device"): "../../../6-0018",
		filepath.Join(dir, "hwmon1", "device"): "../../../nvme1",
		filepath.Join(dir, "hwmon2", "device"): "../../../6-0019",
	} {
		if err := os.Symlink(target, link); err != nil {
			t.Fatalf("symlink %s: %v", link, err)
		}
	}

	dirs, _, err := resolveHwmonDirs(nil)
	if err != nil {
		t.Fatalf("resolveHwmonDirs: %v", err)
	}
	// 2 bare names + 3 "name@device" discriminators.
	if len(dirs) != 5 {
		t.Fatalf("resolveHwmonDirs = %v, want 2 bare names + 3 device keys", dirs)
	}
	if got := dirs["it8686_80060607@6-0018"]; got != "hwmon0" {
		t.Errorf("it8686_80060607@6-0018 -> %q, want %q", got, "hwmon0")
	}
	if got := dirs["it8686_80060607@6-0019"]; got != "hwmon2" {
		t.Errorf("it8686_80060607@6-0019 -> %q, want %q", got, "hwmon2")
	}
	if got := dirs["nvme@nvme1"]; got != "hwmon1" {
		t.Errorf("nvme@nvme1 -> %q, want %q", got, "hwmon1")
	}
	if got := dirs["it8686_80060607"]; got != "hwmon0" {
		t.Errorf("it8686_80060607 -> %q, want the first match %q", got, filepath.Join(dir, "hwmon0"))
	}
	if got := dirs["nvme"]; got != "hwmon1" {
		t.Errorf("nvme -> %q, want %q", got, "hwmon1")
	}

	// A missing class path yields an empty map, not an error.
	setFakeHwmonRoot(t, filepath.Join(dir, "does-not-exist"))
	dirs, _, err = resolveHwmonDirs(nil)
	if err != nil {
		t.Errorf("resolveHwmonDirs on a missing tree: %v", err)
	}
	if len(dirs) != 0 {
		t.Errorf("resolveHwmonDirs on a missing tree = %v, want empty", dirs)
	}
}

// bringUp is the unit a hot reload (SIGHUP today, the config API later) runs
// through: it must carry the runtime state that cannot be re-derived from the
// config file, re-seed previous speeds from the hardware, and refuse a config
// that would leave nothing manageable without disturbing the previous fleet.
func TestBringUp_HotReloadCarriesRuntimeState(t *testing.T) {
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
	f1, err := bringUp(cfg, nil)
	if err != nil {
		t.Fatalf("first bringUp failed: %v", err)
	}

	// The daemon commands the fan once: this flips pwm1_enable to manual (1)
	// and writes pwm1, exactly like a monitoring cycle would.
	if !f1.state.writeChannel(f1.config, 0, 0, 50) {
		t.Fatal("writeChannel failed")
	}
	f1.state.killAttempts[4242] = time.Now()

	f2, err := bringUp(cfg, f1)
	if err != nil {
		t.Fatalf("reload bringUp failed: %v", err)
	}
	// The startup enable value (0) must survive the reload: a re-resolve would
	// otherwise read the enable file back after the daemon itself flipped it to
	// manual, memo 1, and leave the channel manual after shutdown instead of
	// restoring firmware control.
	if got := f2.config.Fans[0].pwmEnableMemo[0]; got != 0 {
		t.Errorf("pwmEnableMemo after reload = %d, want the carried-over 0", got)
	}
	// Previous speeds are re-seeded from the live pwm value (the 50% write left
	// 128 on the 0-255 scale), not from -1.
	if got := f2.state.prevFanSpeeds[0][0]; got != 50 {
		t.Errorf("prevFanSpeeds after reload = %d, want 50", got)
	}
	// Kill-escalation tracking survives the reload.
	if _, ok := f2.state.killAttempts[4242]; !ok {
		t.Error("killAttempts did not survive the reload")
	}
	// Shutdown on the reloaded fleet still restores firmware control.
	f2.config.Fans[0].releaseToDriver(nil)
	data, err := os.ReadFile(filepath.Join(devDir, "pwm1_enable"))
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(string(data)); got != "0" {
		t.Errorf("pwm1_enable after releaseToDriver = %q, want 0", got)
	}

	// Configs that would leave nothing manageable are rejected...
	for _, bad := range [][]byte{
		[]byte(`update-ms: 10
fans:
  - hwmon: nonexistent-chip
    channels: [1]
    source: nonexistent-chip:temp1_input
    temperature-ranges:
      - max: 60
        fan: 50
`),
		[]byte(`update-ms: 10`),
	} {
		if _, err := bringUp(bad, f2); err == nil {
			t.Error("bringUp accepted a config with nothing manageable")
		}
	}
}
