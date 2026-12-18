package main

import (
	"bytes"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
)

// The --write-config template is hand-written YAML: this guards that it stays
// a config the daemon actually accepts (parsing + validation + defaults).
func TestWriteConfigTemplateRoundTrip(t *testing.T) {
	text := renderConfigTemplate([]string{"GPU-test-01", "GPU-test-02"})

	// Every detected GPU must appear, exactly once, as a real entry.
	if got := strings.Count(text, "uuid: GPU-test-01"); got != 1 {
		t.Fatalf("template contains %d entries for the first UUID, want 1", got)
	}
	if !strings.Contains(text, "uuid: GPU-test-02") {
		t.Fatal("template is missing the second UUID entry")
	}

	configPath := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(configPath, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	config, err := loadConfiguration(configPath)
	if err != nil {
		t.Fatalf("rendered template failed to load: %v\n%s", err, text)
	}
	if config.TimeToUpdate != 1000 || config.SensorSamples != 1 || len(config.GPUs) != 2 || len(config.GPUs[0].TemperatureRanges) != 4 {
		t.Fatalf("unexpected template config: %+v", config)
	}
	// The commented-out hysteresis overrides must default to inheriting the
	// plain hysteresis, not to nil-broken behavior.
	if got := config.GPUs[0].TemperatureRanges[0].hysteresisUp(); got != 3 {
		t.Fatalf("hysteresisUp() = %d, want 3", got)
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

func TestGetFanSpeedForTemperature_OscillationPrevention(t *testing.T) {
	ranges := standardRanges()

	initialSpeed := 40
	temperatures := []int{41, 39, 41, 39, 41, 39}
	expectedSpeeds := []int{40, 40, 40, 40, 40, 40}

	currentSpeed := initialSpeed
	for i, temp := range temperatures {
		newSpeed := getFanSpeedForTemperature(temp, currentSpeed, ranges)
		if newSpeed != expectedSpeeds[i] {
			t.Errorf("Oscillation test step %d: temp=%d, prevSpeed=%d, got=%d, want=%d",
				i, temp, currentSpeed, newSpeed, expectedSpeeds[i])
		}
		currentSpeed = newSpeed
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

func TestLoadConfig_ValidFile(t *testing.T) {
	tmpDir := t.TempDir()
	configPath := filepath.Join(tmpDir, "config.yaml")

	content := `update-ms: 10
gpus:
  - uuid: GPU-test-0001
    temperature-ranges:
      - max: 50
        fan: 30
        hysteresis: 5`

	err := os.WriteFile(configPath, []byte(content), 0644)
	if err != nil {
		t.Fatalf("Failed to write test config: %v", err)
	}

	config, err := loadConfig(configPath)
	if err != nil {
		t.Fatalf("loadConfig failed: %v", err)
	}

	if config.TimeToUpdate != 10 {
		t.Errorf("TimeToUpdate = %d, want 10", config.TimeToUpdate)
	}

	if len(config.GPUs[0].TemperatureRanges) != 1 {
		t.Fatalf("TemperatureRanges length = %d, want 1", len(config.GPUs[0].TemperatureRanges))
	}

	r := config.GPUs[0].TemperatureRanges[0]
	if r.MinTemperature != 0 || r.MaxTemperature != 50 || r.FanSpeed != 30 || r.Hysteresis != 5 {
		t.Errorf("Range = %+v, want {0, 50, 30, 5}", r)
	}
}

func TestLoadConfig_YAMLSpecifics(t *testing.T) {
	// Behaviors specific to YAML that the config format now has; pinned so a
	// future parser swap can't change them silently.
	t.Run("duplicate keys are rejected", func(t *testing.T) {
		if _, err := loadConfig(createTempConfig(t, "update-ms: 5\nupdate-ms: 9\n")); err == nil {
			t.Error("expected error for duplicate keys, got nil")
		}
	})

	t.Run("YAML 1.1 style booleans work", func(t *testing.T) {
		for _, v := range []string{"yes", "Yes", "on", "ON", "True", "TRUE"} {
			content := fmt.Sprintf("update-ms: 5\ngpus:\n  - uuid: GPU-test-0001\n    kill-processes: %s\n    temperature-ranges:\n      - max: 100\n        fan: 50\n        hysteresis: 3", v)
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
gpus:
  - uuid: GPU-test-0001
    temperature-ranges: *ranges
  - uuid: GPU-test-0002
    temperature-ranges: *ranges
`
		config, err := loadConfiguration(createTempConfig(t, content))
		if err != nil {
			t.Fatalf("loadConfiguration failed: %v", err)
		}
		for _, g := range config.GPUs {
			if len(g.TemperatureRanges) != 2 || g.TemperatureRanges[1].MaxTemperature != 100 {
				t.Errorf("alias did not expand into temperature-ranges: %+v", g.TemperatureRanges)
			}
		}
	})
}

func TestLoadConfig_MissingFile(t *testing.T) {
	_, err := loadConfig("/nonexistent/path/config.yaml")
	if err == nil {
		t.Error("Expected error for missing file, got nil")
	}
}

func TestLoadConfig_InvalidYAML(t *testing.T) {
	tmpDir := t.TempDir()
	configPath := filepath.Join(tmpDir, "config.yaml")

	// "a: b: c" is a YAML syntax error: mapping values are not allowed in this context.
	err := os.WriteFile(configPath, []byte("update-ms: 5: 6"), 0644)
	if err != nil {
		t.Fatalf("Failed to write test config: %v", err)
	}

	_, err = loadConfig(configPath)
	if err == nil {
		t.Error("Expected error for invalid YAML, got nil")
	}
}

func TestLoadConfig_EmptyDocument(t *testing.T) {
	// An empty file and "{}" are valid, empty YAML documents, but validation
	// rejects them: a config with no GPU entries manages nothing, so it must
	// never load. loadConfig now validates (one implementation, shared with
	// --read-config), so both paths must fail.
	for _, content := range []string{"", "{}"} {
		tmpDir := t.TempDir()
		configPath := filepath.Join(tmpDir, "config.yaml")

		err := os.WriteFile(configPath, []byte(content), 0644)
		if err != nil {
			t.Fatalf("Failed to write test config: %v", err)
		}

		if _, err := loadConfig(configPath); err == nil {
			t.Error("loadConfig accepted an empty config, want error")
		}
	}
}

func TestLoadConfig_MultipleRanges(t *testing.T) {
	tmpDir := t.TempDir()
	configPath := filepath.Join(tmpDir, "config.yaml")

	content := `update-ms: 5
gpus:
  - uuid: GPU-test-0001
    temperature-ranges:
      - max: 40
        fan: 30
        hysteresis: 3
      - max: 60
        fan: 50
        hysteresis: 3
      - max: 100
        fan: 100
        hysteresis: 3`

	err := os.WriteFile(configPath, []byte(content), 0644)
	if err != nil {
		t.Fatalf("Failed to write test config: %v", err)
	}

	config, err := loadConfig(configPath)
	if err != nil {
		t.Fatalf("loadConfig failed: %v", err)
	}

	if len(config.GPUs[0].TemperatureRanges) != 3 {
		t.Errorf("TemperatureRanges length = %d, want 3", len(config.GPUs[0].TemperatureRanges))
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
gpus:
  - uuid: GPU-test-0001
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
gpus:
  - uuid: GPU-test-0001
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
gpus:
  - uuid: GPU-test-0001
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
		content += "\ngpus:\n  - uuid: GPU-test-0001\n    temperature-ranges:\n      - max: 100\n        fan: 50"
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
gpus:
  - uuid: GPU-test-0001
    min-fan-speed: %d
    temperature-ranges:
      - max: 100
        fan: 50
        hysteresis: 3`, tt.set)
			config, err := loadConfiguration(createTempConfig(t, content))
			if err != nil {
				t.Fatalf("loadConfiguration failed: %v", err)
			}
			if config.GPUs[0].MinFanSpeed != tt.want {
				t.Errorf("MinFanSpeed = %d, want %d", config.GPUs[0].MinFanSpeed, tt.want)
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

func TestLoadConfiguration_CriticalTempSet(t *testing.T) {
	content := `update-ms: 5
gpus:
  - uuid: GPU-test-0001
    critical-temp: 95
    temperature-ranges:
      - max: 100
        fan: 50
        hysteresis: 3`
	configPath := createTempConfig(t, content)

	config, err := loadConfiguration(configPath)
	if err != nil {
		t.Fatalf("loadConfiguration failed: %v", err)
	}

	if config.GPUs[0].CriticalTemp != 95 {
		t.Errorf("CriticalTemp = %d, want 95", config.GPUs[0].CriticalTemp)
	}
}

func TestLoadConfiguration_CriticalTempDefault(t *testing.T) {
	content := `update-ms: 5
gpus:
  - uuid: GPU-test-0001
    temperature-ranges:
      - max: 100
        fan: 50
        hysteresis: 3`
	configPath := createTempConfig(t, content)

	config, err := loadConfiguration(configPath)
	if err != nil {
		t.Fatalf("loadConfiguration failed: %v", err)
	}

	if config.GPUs[0].CriticalTemp != defaultCriticalTemp {
		t.Errorf("CriticalTemp = %d, want %d (default)", config.GPUs[0].CriticalTemp, defaultCriticalTemp)
	}
}

func TestLoadConfiguration_CriticalTempZero(t *testing.T) {
	content := `update-ms: 5
gpus:
  - uuid: GPU-test-0001
    critical-temp: 0
    temperature-ranges:
      - max: 100
        fan: 50
        hysteresis: 3`
	configPath := createTempConfig(t, content)

	config, err := loadConfiguration(configPath)
	if err != nil {
		t.Fatalf("loadConfiguration failed: %v", err)
	}

	if config.GPUs[0].CriticalTemp != defaultCriticalTemp {
		t.Errorf("CriticalTemp = %d, want %d (default for zero)", config.GPUs[0].CriticalTemp, defaultCriticalTemp)
	}
}

func TestLoadConfiguration_CriticalTempNegative(t *testing.T) {
	content := `update-ms: 5
gpus:
  - uuid: GPU-test-0001
    critical-temp: -50
    temperature-ranges:
      - max: 100
        fan: 50
        hysteresis: 3`
	configPath := createTempConfig(t, content)

	config, err := loadConfiguration(configPath)
	if err != nil {
		t.Fatalf("loadConfiguration failed: %v", err)
	}

	if config.GPUs[0].CriticalTemp != defaultCriticalTemp {
		t.Errorf("CriticalTemp = %d, want %d (default for negative)", config.GPUs[0].CriticalTemp, defaultCriticalTemp)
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

func TestDefaultCriticalTempSane(t *testing.T) {
	// The default must be below typical consumer thermal slowdown points so
	// emergency cooling can engage on GeForce cards.
	if defaultCriticalTemp < 70 || defaultCriticalTemp > 95 {
		t.Errorf("defaultCriticalTemp = %d, expected a sane consumer value in [70, 95]", defaultCriticalTemp)
	}
}

func TestLoadConfiguration_EmptyRanges(t *testing.T) {
	content := `update-ms: 5
gpus:
  - uuid: GPU-test-0001`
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
gpus:
  - uuid: GPU-test-0001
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
gpus:
  - uuid: GPU-test-0001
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
gpus:
  - uuid: GPU-test-0001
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
gpus:
  - uuid: GPU-test-0001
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
    temperature-ranges:
      - max: 100
        fan: 50
        hysteresis: 3
  - uuid: GPU-test-0002
    limit-power: 300
    temperature-ranges:
      - max: 100
        fan: 50
        hysteresis: 3`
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
    limit-power: 0
    temperature-ranges:
      - max: 100
        fan: 50
        hysteresis: 3`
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
    limit-power: -100
    temperature-ranges:
      - max: 100
        fan: 50
        hysteresis: 3`
	configPath := createTempConfig(t, content)

	_, err := loadConfiguration(configPath)
	if err == nil {
		t.Error("Expected error for negative limit-power, got nil")
	}
}

func TestLoadConfiguration_EmptyGPUs(t *testing.T) {
	// Only explicitly configured GPUs are ever managed, so a config with no
	// gpus entries is a misconfiguration, not a no-op.
	content := `update-ms: 5`
	configPath := createTempConfig(t, content)

	_, err := loadConfiguration(configPath)
	if err == nil {
		t.Error("Expected error for empty gpus list, got nil")
	}
}

func TestLoadConfiguration_DuplicateUUID(t *testing.T) {
	content := `update-ms: 5
gpus:
  - uuid: GPU-test-0001
    temperature-ranges:
      - max: 100
        fan: 50
  - uuid: GPU-test-0001
    temperature-ranges:
      - max: 100
        fan: 50`
	configPath := createTempConfig(t, content)

	_, err := loadConfiguration(configPath)
	if err == nil {
		t.Error("Expected error for duplicate uuid, got nil")
	}
}

func TestLoadConfiguration_EmptyUUID(t *testing.T) {
	content := `update-ms: 5
gpus:
  - temperature-ranges:
      - max: 100
        fan: 50`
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
gpus:
  - uuid: GPU-test-0001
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

	r0 := config.GPUs[0].TemperatureRanges[0]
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
	r1 := config.GPUs[0].TemperatureRanges[1]
	if r1.HysteresisUp != nil || r1.HysteresisDown != nil {
		t.Errorf("range 1 directional fields should be nil, got (%v, %v)", r1.HysteresisUp, r1.HysteresisDown)
	}
	if r1.hysteresisUp() != 4 || r1.hysteresisDown() != 4 {
		t.Errorf("range 1 accessors = (%d, %d), want (4, 4)", r1.hysteresisUp(), r1.hysteresisDown())
	}
}

func TestLoadConfiguration_NegativeHysteresisUp(t *testing.T) {
	content := `update-ms: 5
gpus:
  - uuid: GPU-test-0001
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
gpus:
  - uuid: GPU-test-0001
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
	tracker := newSpeedHoldTracker([]int{0}, nil, 1, []int{2})
	base := time.Now()

	if got := tracker.resolve(0, 0, 30, 70, base); got != 70 {
		t.Errorf("raise: got %d, want 70", got)
	}
	if got := tracker.resolve(0, 0, 70, 30, base.Add(time.Second)); got != 30 {
		t.Errorf("immediate drop with hold disabled: got %d, want 30", got)
	}
}

func TestSpeedHoldTracker_DropSuppressedWithinWindow(t *testing.T) {
	tracker := newSpeedHoldTracker([]int{60}, nil, 1, []int{1})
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
	tracker := newSpeedHoldTracker([]int{60}, nil, 1, []int{1})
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
	tracker := newSpeedHoldTracker([]int{3600}, nil, 1, []int{1})
	speed := 30
	base := time.Now()
	for cycle := 0; cycle < 20; cycle++ {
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
	tracker2 := newSpeedHoldTracker([]int{60}, nil, 1, []int{1})
	speed = 30
	var dropTimes []time.Time
	for cycle := 0; cycle < 40; cycle++ {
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
	tracker := newSpeedHoldTracker([]int{3600}, nil, 1, []int{1})
	if got := tracker.resolve(0, 0, 70, 40, time.Now()); got != 40 {
		t.Errorf("first drop: got %d, want 40", got)
	}
}

func TestSpeedHoldTracker_PerFanIndependent(t *testing.T) {
	tracker := newSpeedHoldTracker([]int{60}, nil, 1, []int{2})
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

func TestSpeedHoldTracker_PowerGateBlocksStableLoad(t *testing.T) {
	// min-hold-w: 20 W. A raise at t=0 stamps the power level; while power
	// stays within 20 W of that level, drops are held even after min-hold-s
	// has elapsed.
	tracker := newSpeedHoldTracker([]int{60}, []int{20}, 1, []int{1})
	base := time.Now()

	tracker.setPower(0, 150, true)
	tracker.resolve(0, 0, 30, 70, base) // raise at t=0 stamps powerAtRaise=150

	// Hold time elapsed but power unchanged: drop is held by the power gate.
	if got := tracker.resolve(0, 0, 70, 40, base.Add(120*time.Second)); got != 70 {
		t.Errorf("drop with stable power: got %d, want 70 (held by min-hold-w)", got)
	}
	// A drop smaller than the threshold is still held.
	tracker.setPower(0, 135, true) // 15 W below the raise level, threshold is 20
	if got := tracker.resolve(0, 0, 70, 40, base.Add(120*time.Second)); got != 70 {
		t.Errorf("drop with 15 W power drop: got %d, want 70 (held)", got)
	}
	// A drop of at least the threshold releases it.
	tracker.setPower(0, 130, true) // exactly 20 W below
	if got := tracker.resolve(0, 0, 70, 40, base.Add(120*time.Second)); got != 40 {
		t.Errorf("drop with 20 W power drop: got %d, want 40", got)
	}
}

func TestSpeedHoldTracker_PowerGateUnknownPowerAllowsDrop(t *testing.T) {
	// Power never becomes known (counter unsupported or unreadable): the gate
	// must stay out of the way, leaving time-only behavior.
	tracker := newSpeedHoldTracker([]int{0}, []int{20}, 1, []int{1})
	base := time.Now()

	tracker.setPower(0, 0, false)
	tracker.resolve(0, 0, 30, 70, base) // raise with unknown power

	if got := tracker.resolve(0, 0, 70, 40, base.Add(time.Second)); got != 40 {
		t.Errorf("drop with unknown power: got %d, want 40", got)
	}
}

func TestSpeedHoldTracker_PowerGateRaiseBeforeFirstReading(t *testing.T) {
	// A raise that happens before any power reading must not arm the gate with
	// a bogus baseline (the "hold forever at idle" trap): powerAtRaise stays 0,
	// so drops pass until a raise occurs with a known power level.
	tracker := newSpeedHoldTracker([]int{0}, []int{20}, 1, []int{1})
	base := time.Now()

	tracker.resolve(0, 0, 30, 70, base) // raise before any power reading
	tracker.setPower(0, 27, true)       // first reading arrives later

	if got := tracker.resolve(0, 0, 70, 40, base.Add(time.Second)); got != 40 {
		t.Errorf("drop after raise-without-power: got %d, want 40", got)
	}
	// A subsequent raise with known power arms the gate.
	tracker.resolve(0, 0, 30, 70, base.Add(2*time.Second))
	if got := tracker.resolve(0, 0, 70, 40, base.Add(3*time.Second)); got != 70 {
		t.Errorf("drop with stable power after armed raise: got %d, want 70", got)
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
gpus:
  - uuid: GPU-test-0001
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
	if got := config.GPUs[0].FanOffset; len(got) != 2 || got[0] != 0 || got[1] != 10 {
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
	tracker := newSpeedHoldTracker([]int{60}, nil, 1, []int{1})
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

func TestLoadConfiguration_MinHoldTimeDefault(t *testing.T) {
	content := `update-ms: 5
gpus:
  - uuid: GPU-test-0001
    temperature-ranges:
      - max: 100
        fan: 50
        hysteresis: 3`
	configPath := createTempConfig(t, content)

	config, err := loadConfiguration(configPath)
	if err != nil {
		t.Fatalf("loadConfiguration failed: %v", err)
	}
	if config.GPUs[0].MinHoldTime != 0 {
		t.Errorf("MinHoldTime = %d, want 0 (disabled by default)", config.GPUs[0].MinHoldTime)
	}
}

func TestLoadConfiguration_MinHoldWSet(t *testing.T) {
	content := `update-ms: 5
gpus:
  - uuid: GPU-test-0001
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
	if config.GPUs[0].MinHoldW != 20 {
		t.Errorf("MinHoldW = %d, want 20", config.GPUs[0].MinHoldW)
	}
}

func TestLoadConfiguration_MinHoldWDefault(t *testing.T) {
	content := `update-ms: 5
gpus:
  - uuid: GPU-test-0001
    temperature-ranges:
      - max: 100
        fan: 50
        hysteresis: 3`
	configPath := createTempConfig(t, content)

	config, err := loadConfiguration(configPath)
	if err != nil {
		t.Fatalf("loadConfiguration failed: %v", err)
	}
	if config.GPUs[0].MinHoldW != 0 {
		t.Errorf("MinHoldW = %d, want 0 (disabled by default)", config.GPUs[0].MinHoldW)
	}
}

func TestLoadConfiguration_MinHoldWNegative(t *testing.T) {
	content := `update-ms: 5
gpus:
  - uuid: GPU-test-0001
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
	if config.GPUs[0].MinHoldW != 0 {
		t.Errorf("MinHoldW = %d, want 0 (clamped from negative)", config.GPUs[0].MinHoldW)
	}
}

func TestLoadConfiguration_MinHoldTimeSet(t *testing.T) {
	content := `update-ms: 5
gpus:
  - uuid: GPU-test-0001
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
	if config.GPUs[0].MinHoldTime != 120 {
		t.Errorf("MinHoldTime = %d, want 120", config.GPUs[0].MinHoldTime)
	}
}

func TestRetryNVMLInit_SuccessOnFirstTry(t *testing.T) {
	calls := 0
	ret := retryNVMLInit(func() nvml.Return {
		calls++
		return nvml.SUCCESS
	}, time.Second, 10*time.Millisecond)
	if ret != nvml.SUCCESS {
		t.Errorf("ret = %v, want SUCCESS", ret)
	}
	if calls != 1 {
		t.Errorf("calls = %d, want 1", calls)
	}
}

func TestRetryNVMLInit_EventuallySucceeds(t *testing.T) {
	calls := 0
	ret := retryNVMLInit(func() nvml.Return {
		calls++
		if calls < 4 {
			return nvml.ERROR_DRIVER_NOT_LOADED
		}
		return nvml.SUCCESS
	}, 5*time.Second, 10*time.Millisecond)
	if ret != nvml.SUCCESS {
		t.Errorf("ret = %v, want SUCCESS", ret)
	}
	if calls != 4 {
		t.Errorf("calls = %d, want 4", calls)
	}
}

func TestRetryNVMLInit_GivesUpAfterTimeout(t *testing.T) {
	calls := 0
	ret := retryNVMLInit(func() nvml.Return {
		calls++
		return nvml.ERROR_DRIVER_NOT_LOADED
	}, 150*time.Millisecond, 10*time.Millisecond)
	if ret == nvml.SUCCESS {
		t.Error("expected failure after timeout, got SUCCESS")
	}
	// Bounded work: with a 150ms timeout and 10ms interval we expect roughly
	// timeout/interval attempts, not an endless stream.
	if calls < 2 || calls > 50 {
		t.Errorf("calls = %d, expected a bounded retry count", calls)
	}
}

func TestLoadConfiguration_KillProcessesDefault(t *testing.T) {
	content := `update-ms: 5
gpus:
  - uuid: GPU-test-0001
    temperature-ranges:
      - max: 100
        fan: 50
        hysteresis: 3`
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
    temperature-ranges:
      - max: 100
        fan: 50
        hysteresis: 3`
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
	for i := 0; i < maxDedupEntries; i++ {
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

func TestLoadConfiguration_MinHoldTimeNegative(t *testing.T) {
	content := `update-ms: 5
gpus:
  - uuid: GPU-test-0001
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
	if config.GPUs[0].MinHoldTime != 0 {
		t.Errorf("MinHoldTime = %d, want 0 (clamped from negative)", config.GPUs[0].MinHoldTime)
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
gpus:
  - uuid: GPU-test-0001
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
	g := config.GPUs[0]
	// Step shows the plain configured bands: each row lands on its range's
	// speed, whatever the hysteresis would do at runtime.
	for _, tt := range []struct{ temp, want int }{
		{0, 30}, {35, 30}, {40, 50}, {55, 50}, {60, 100}, {95, 100},
	} {
		if got := previewSpeed(g, tt.temp); got != tt.want {
			t.Errorf("previewSpeed(step, %d) = %d, want %d", tt.temp, got, tt.want)
		}
	}
}

func TestPreviewSpeed_StepBelowFloorIsUncontrolled(t *testing.T) {
	configPath := createTempConfig(t, `update-ms: 5
gpus:
  - uuid: GPU-test-0001
    floor-temperature: 30
    temperature-ranges:
      - max: 40
        fan: 30`)
	config, err := loadConfiguration(configPath)
	if err != nil {
		t.Fatalf("loadConfiguration failed: %v", err)
	}
	g := config.GPUs[0]
	// Below floor-temperature the firmware owns the fans: no band to draw.
	if got := previewSpeed(g, 25); got != 0 {
		t.Errorf("previewSpeed below floor = %d, want 0", got)
	}
	if got := previewSpeed(g, 30); got != 30 {
		t.Errorf("previewSpeed at floor = %d, want 30", got)
	}
}

func TestRenderCurvePreview(t *testing.T) {
	configPath := createTempConfig(t, `update-ms: 5
gpus:
  - uuid: GPU-test-0001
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
	out := renderCurvePreview(config, nil)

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
gpus:
  - uuid: GPU-here
    temperature-ranges:
      - max: 100
        fan: 50
  - uuid: GPU-not-here
    temperature-ranges:
      - max: 100
        fan: 50`)
	config, err := loadConfiguration(configPath)
	if err != nil {
		t.Fatalf("loadConfiguration failed: %v", err)
	}

	// No hardware UUIDs: no marks at all.
	if out := renderCurvePreview(config, nil); strings.Contains(out, "✓") || strings.Contains(out, "✗") {
		t.Errorf("preview without hardware UUIDs should carry no marks:\n%s", out)
	}

	// With hardware UUIDs: "✓ UUID valid" next to the match, "✗ UUID not
	// found" next to the miss. Tests run with stdout redirected, so marks are
	// uncolored.
	out := renderCurvePreview(config, []string{"GPU-here", "GPU-other"})
	if !strings.Contains(out, "GPU-here ✓ UUID valid") {
		t.Errorf("missing UUID-valid mark next to matched UUID:\n%s", out)
	}
	if !strings.Contains(out, "GPU-not-here ✗ UUID not found") {
		t.Errorf("missing UUID-not-found mark next to unmatched UUID:\n%s", out)
	}
}

func TestCheckUUIDs_RealHardware(t *testing.T) {
	count := requireNVML(t)

	uuids := make([]string, 0, count)
	for i := 0; i < count; i++ {
		device, ret := nvml.DeviceGetHandleByIndex(i)
		if ret != nvml.SUCCESS {
			t.Fatalf("GPU %d: DeviceGetHandleByIndex: %s", i, nvml.ErrorString(ret))
		}
		uuid, ret := device.GetUUID()
		if ret != nvml.SUCCESS {
			t.Fatalf("GPU %d: GetUUID: %s", i, nvml.ErrorString(ret))
		}
		uuids = append(uuids, uuid)
	}

	// A config whose UUIDs are all real must render every header marked ✓;
	// one bogus UUID gets exactly one ✗. Tests run with stdout redirected,
	// so marks are uncolored.
	config := Config{}
	for _, uuid := range uuids {
		config.GPUs = append(config.GPUs, GPUConfig{
			UUID:              uuid,
			TemperatureRanges: []TemperatureRange{{MaxTemperature: 100, FanSpeed: 50}},
		})
	}
	out := renderCurvePreview(config, uuids)
	if n := strings.Count(out, "✓"); n != len(uuids) {
		t.Errorf("preview has %d ✓ marks, want %d (one per real GPU)", n, len(uuids))
	}
	if n := strings.Count(out, "✗"); n != 0 {
		t.Errorf("preview has %d ✗ marks, want 0 for all-real UUIDs", n)
	}

	bogus := Config{}
	bogus.GPUs = append(config.GPUs, GPUConfig{
		UUID:              "GPU-does-not-exist",
		TemperatureRanges: []TemperatureRange{{MaxTemperature: 100, FanSpeed: 50}},
	})
	out = renderCurvePreview(bogus, uuids)
	if n := strings.Count(out, "✗"); n != 1 {
		t.Errorf("preview has %d ✗ marks, want 1 for the bogus UUID", n)
	}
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
		config, err := loadConfiguration(createTempConfig(t, "update-ms: 5\ngpus:\n  - uuid: GPU-test-0001\n"+rangesYAML))
		if err != nil {
			t.Fatalf("loadConfiguration failed: %v", err)
		}
		if config.GPUs[0].FloorTemperature != 0 {
			t.Errorf("FloorTemperature = %d, want 0", config.GPUs[0].FloorTemperature)
		}
		if config.GPUs[0].TemperatureRanges[0].MinTemperature != 0 {
			t.Errorf("range 0 MinTemperature = %d, want 0", config.GPUs[0].TemperatureRanges[0].MinTemperature)
		}
	})

	t.Run("valid floor becomes the first range's lower bound", func(t *testing.T) {
		config, err := loadConfiguration(createTempConfig(t, "update-ms: 5\ngpus:\n  - uuid: GPU-test-0001\n    floor-temperature: 30\n"+rangesYAML))
		if err != nil {
			t.Fatalf("loadConfiguration failed: %v", err)
		}
		if config.GPUs[0].FloorTemperature != 30 {
			t.Errorf("FloorTemperature = %d, want 30", config.GPUs[0].FloorTemperature)
		}
		if config.GPUs[0].TemperatureRanges[0].MinTemperature != 30 {
			t.Errorf("range 0 MinTemperature = %d, want 30", config.GPUs[0].TemperatureRanges[0].MinTemperature)
		}
		if config.GPUs[0].TemperatureRanges[1].MinTemperature != 40 {
			t.Errorf("range 1 MinTemperature = %d, want 40", config.GPUs[0].TemperatureRanges[1].MinTemperature)
		}
	})

	t.Run("negative floor clamps to 0", func(t *testing.T) {
		config, err := loadConfiguration(createTempConfig(t, "update-ms: 5\ngpus:\n  - uuid: GPU-test-0001\n    floor-temperature: -10\n"+rangesYAML))
		if err != nil {
			t.Fatalf("loadConfiguration failed: %v", err)
		}
		if config.GPUs[0].FloorTemperature != 0 {
			t.Errorf("FloorTemperature = %d, want 0 (clamped from negative)", config.GPUs[0].FloorTemperature)
		}
	})

	t.Run("floor above every range's max consumes them all", func(t *testing.T) {
		// Valid, if degenerate: firmware owns the fans until critical-temp.
		config, err := loadConfiguration(createTempConfig(t, "update-ms: 5\ngpus:\n  - uuid: GPU-test-0001\n    floor-temperature: 200\n"+rangesYAML))
		if err != nil {
			t.Fatalf("loadConfiguration failed: %v", err)
		}
		if got := len(config.GPUs[0].TemperatureRanges); got != 0 {
			t.Errorf("kept %d ranges, want 0 (floor consumed them all)", got)
		}
		if got := config.GPUs[0].FloorTemperature; got != 200 {
			t.Errorf("FloorTemperature = %d, want 200 (stays as configured)", got)
		}
	})

	t.Run("floor consumes every range it overlaps", func(t *testing.T) {
		// Ranges 40/60/80 with floor 50: the 40 band is consumed, the floor
		// stays as configured and becomes the first surviving range's min.
		threeRanges := `    temperature-ranges:
      - max: 40
        fan: 30
      - max: 60
        fan: 40
      - max: 80
        fan: 70`
		config, err := loadConfiguration(createTempConfig(t, "update-ms: 5\ngpus:\n  - uuid: GPU-test-0001\n    floor-temperature: 50\n"+threeRanges))
		if err != nil {
			t.Fatalf("loadConfiguration failed: %v", err)
		}
		if got := len(config.GPUs[0].TemperatureRanges); got != 2 {
			t.Fatalf("kept %d ranges, want 2 (the 40 band consumed)", got)
		}
		if got := config.GPUs[0].TemperatureRanges[0].MinTemperature; got != 50 {
			t.Errorf("first surviving range MinTemperature = %d, want 50 (the floor)", got)
		}

		// Floor 65 consumes both the 40 and 60 bands.
		config, err = loadConfiguration(createTempConfig(t, "update-ms: 5\ngpus:\n  - uuid: GPU-test-0001\n    floor-temperature: 65\n"+threeRanges))
		if err != nil {
			t.Fatalf("loadConfiguration failed: %v", err)
		}
		if got := len(config.GPUs[0].TemperatureRanges); got != 1 {
			t.Fatalf("kept %d ranges, want 1 (the 40 and 60 bands consumed)", got)
		}
		if got := config.GPUs[0].TemperatureRanges[0].MinTemperature; got != 65 {
			t.Errorf("surviving range MinTemperature = %d, want 65 (the floor)", got)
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
			if _, err := loadConfiguration(createTempConfig(t, "update-ms: 5\ngpus:\n  - uuid: GPU-test-0001\n    critical-temp: 88\n"+rangesYAML)); err != nil {
				t.Fatalf("loadConfiguration failed: %v", err)
			}
		})
		if strings.Contains(out, "WARN") {
			t.Errorf("healthy config logged warnings: %s", out)
		}
	})

	t.Run("critical at or below the first range's max warns that later ranges are unreachable", func(t *testing.T) {
		out := captureLogOutput(t, func() {
			if _, err := loadConfiguration(createTempConfig(t, "update-ms: 5\ngpus:\n  - uuid: GPU-test-0001\n    critical-temp: 30\n"+rangesYAML)); err != nil {
				t.Fatalf("loadConfiguration failed: %v", err)
			}
		})
		if !strings.Contains(out, "later ranges are unreachable") {
			t.Errorf("expected unreachable-ranges warning, got: %s", out)
		}
	})

	t.Run("floor at or above critical warns that no configured speed is ever commanded", func(t *testing.T) {
		// floor 50 stays as configured (below the first range's max 60);
		// critical 30 sits below the floor, so nothing is ever manually commanded.
		out := captureLogOutput(t, func() {
			if _, err := loadConfiguration(createTempConfig(t, "update-ms: 5\ngpus:\n  - uuid: GPU-test-0001\n    critical-temp: 30\n    floor-temperature: 50\n"+rangesYAML)); err != nil {
				t.Fatalf("loadConfiguration failed: %v", err)
			}
		})
		if !strings.Contains(out, "never commands a configured speed") {
			t.Errorf("expected floor-vs-critical warning, got: %s", out)
		}
	})
}

func TestLoadConfiguration_CurveField(t *testing.T) {
	content := `update-ms: 5
gpus:
  - uuid: GPU-test-0001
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
	if config.GPUs[0].Curve != "scurve" {
		t.Errorf("Curve = %q, want scurve", config.GPUs[0].Curve)
	}

	// Omitted means step mode (the default).
	configPath = createTempConfig(t, `update-ms: 5
gpus:
  - uuid: GPU-test-0001
    temperature-ranges:
      - max: 100
        fan: 50
        hysteresis: 3`)
	config, err = loadConfiguration(configPath)
	if err != nil {
		t.Fatalf("loadConfiguration failed: %v", err)
	}
	if config.GPUs[0].Curve != "step" {
		t.Errorf("Curve = %q, want step when omitted", config.GPUs[0].Curve)
	}
}

func TestLoadConfiguration_CurveRampField(t *testing.T) {
	configPath := createTempConfig(t, `update-ms: 5
gpus:
  - uuid: GPU-test-0001
    curve: ramp
    temperature-ranges:
      - max: 100
        fan: 50
        hysteresis: 3`)
	config, err := loadConfiguration(configPath)
	if err != nil {
		t.Fatalf("loadConfiguration failed: %v", err)
	}
	if config.GPUs[0].Curve != "ramp" {
		t.Errorf("Curve = %q, want ramp", config.GPUs[0].Curve)
	}
}

func TestLoadConfiguration_InvalidCurveRejected(t *testing.T) {
	configPath := createTempConfig(t, `update-ms: 5
gpus:
  - uuid: GPU-test-0001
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
gpus:
  - uuid: GPU-test-0001
    curve: gcurve
    temperature-ranges:
      - max: 100
        fan: 50
        hysteresis: 3`)
	config, err := loadConfiguration(configPath)
	if err != nil {
		t.Fatalf("loadConfiguration failed: %v", err)
	}
	if config.GPUs[0].Gamma != 2 {
		t.Errorf("Gamma = %v, want 2 by default", config.GPUs[0].Gamma)
	}

	// An explicit gamma is kept.
	configPath = createTempConfig(t, `update-ms: 5
gpus:
  - uuid: GPU-test-0001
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
	if config.GPUs[0].Gamma != 0.5 {
		t.Errorf("Gamma = %v, want 0.5", config.GPUs[0].Gamma)
	}

	// NaN gamma is not a usable exponent; it gets the default of 2.
	configPath = createTempConfig(t, `update-ms: 5
gpus:
  - uuid: GPU-test-0001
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
	if config.GPUs[0].Gamma != 2 {
		t.Errorf("Gamma = %v, want 2 for NaN gamma", config.GPUs[0].Gamma)
	}
}

func TestManagedByUUID(t *testing.T) {
	configGPUs := []GPUConfig{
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
	configGPUs = []GPUConfig{{UUID: ""}, {UUID: "GPU-real"}}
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
	if ret := nvml.Init(); ret != nvml.SUCCESS {
		t.Skipf("NVML unavailable: %s", nvml.ErrorString(ret))
	}
	t.Cleanup(func() {
		if ret := nvml.Shutdown(); ret != nvml.SUCCESS {
			t.Errorf("nvml.Shutdown during cleanup: %s", nvml.ErrorString(ret))
		}
	})
	count, ret := nvml.DeviceGetCount()
	if ret != nvml.SUCCESS {
		t.Skipf("DeviceGetCount failed: %s", nvml.ErrorString(ret))
	}
	if count == 0 {
		t.Skip("no NVIDIA devices")
	}
	return count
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
	for i := 0; i < count; i++ {
		device, ret := nvml.DeviceGetHandleByIndex(i)
		if ret != nvml.SUCCESS {
			t.Fatalf("GPU %d: DeviceGetHandleByIndex: %s", i, nvml.ErrorString(ret))
		}
		uuid, ret := device.GetUUID()
		if ret != nvml.SUCCESS {
			t.Fatalf("GPU %d: GetUUID: %s", i, nvml.ErrorString(ret))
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
	configGPUs := make([]GPUConfig, count)
	for i, uuid := range hardwareUUIDs {
		configGPUs[count-1-i] = GPUConfig{UUID: uuid}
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
	for i := 0; i < count; i++ {
		config.GPUs = append(config.GPUs, GPUConfig{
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

	reconcileCriticalTemp(&config, managed)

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
		device, ret := nvml.DeviceGetHandleByIndex(i)
		if ret != nvml.SUCCESS {
			t.Fatalf("GPU %d: DeviceGetHandleByIndex: %s", i, nvml.ErrorString(ret))
		}
		if temp, ret := nvml.DeviceGetTemperature(device, nvml.TEMPERATURE_GPU); ret == nvml.SUCCESS {
			if plausible, _ := plausibleTemperature(int(temp), g.ShutdownTemp); !plausible {
				t.Errorf("GPU %d: real reading %d°C rejected by plausibleTemperature (shutdown=%d)", i, temp, g.ShutdownTemp)
			}
		}
	}
}

func TestHardware_ReadQueriesAreSane(t *testing.T) {
	count := requireNVML(t)
	for i := 0; i < count; i++ {
		device, ret := nvml.DeviceGetHandleByIndex(i)
		if ret != nvml.SUCCESS {
			t.Fatalf("GPU %d: DeviceGetHandleByIndex: %s", i, nvml.ErrorString(ret))
		}
		fans, ret := nvml.DeviceGetNumFans(device)
		if ret != nvml.SUCCESS {
			t.Errorf("GPU %d: DeviceGetNumFans: %s", i, nvml.ErrorString(ret))
			continue
		}
		for f := 0; f < fans; f++ {
			speed, ret := nvml.DeviceGetFanSpeed_v2(device, f)
			if ret != nvml.SUCCESS {
				t.Errorf("GPU %d fan %d: DeviceGetFanSpeed_v2: %s", i, f, nvml.ErrorString(ret))
				continue
			}
			if speed < 0 || speed > 100 {
				t.Errorf("GPU %d fan %d: speed %d outside 0-100", i, f, speed)
			}
		}
		minMW, maxMW, ret := nvml.DeviceGetPowerManagementLimitConstraints(device)
		if ret == nvml.SUCCESS {
			if minMW > maxMW {
				t.Errorf("GPU %d: power limit constraints inverted: min %d > max %d", i, minMW, maxMW)
			}
			if cur, ret := nvml.DeviceGetPowerManagementLimit(device); ret == nvml.SUCCESS {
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

	device, ret := nvml.DeviceGetHandleByIndex(0)
	if ret != nvml.SUCCESS {
		t.Fatalf("DeviceGetHandleByIndex: %s", nvml.ErrorString(ret))
	}
	minMW, maxMW, ret := nvml.DeviceGetPowerManagementLimitConstraints(device)
	if ret != nvml.SUCCESS {
		t.Skipf("power limit constraints unavailable: %s", nvml.ErrorString(ret))
	}
	origMW, ret := nvml.DeviceGetPowerManagementLimit(device)
	if ret != nvml.SUCCESS {
		t.Skipf("current power limit unavailable: %s", nvml.ErrorString(ret))
	}
	t.Cleanup(func() {
		// Best effort: leave the driver exactly as we found it.
		if ret := nvml.DeviceSetPowerManagementLimit(device, uint32(origMW)); ret != nvml.SUCCESS {
			t.Errorf("restoring power limit to %d mW: %s", origMW, nvml.ErrorString(ret))
		}
	})

	// A limit far above the hardware maximum must be clamped to it, and a
	// limit far below the minimum clamped up: the same clamping applyPowerLimit
	// performs for user configs.
	applyPowerLimit(Config{GPUs: []GPUConfig{{UUID: "test", PowerLimitW: int((maxMW + 50000) / 1000)}}}, []int{0})
	if got, ret := nvml.DeviceGetPowerManagementLimit(device); ret != nvml.SUCCESS {
		t.Fatalf("reading back power limit: %s", nvml.ErrorString(ret))
	} else if got != uint32(maxMW) {
		t.Errorf("power limit = %d mW after over-max request, want %d mW (clamped)", got, maxMW)
	}

	if minMW > 1000 {
		applyPowerLimit(Config{GPUs: []GPUConfig{{UUID: "test", PowerLimitW: 1}}}, []int{0})
		if got, ret := nvml.DeviceGetPowerManagementLimit(device); ret != nvml.SUCCESS {
			t.Fatalf("reading back power limit: %s", nvml.ErrorString(ret))
		} else if got != uint32(minMW) {
			t.Errorf("power limit = %d mW after under-min request, want %d mW (clamped)", got, minMW)
		}
	}
}

func TestFanControlPolicy_RoundTrip(t *testing.T) {
	requireNVML(t)
	requireRoot(t)

	device, ret := nvml.DeviceGetHandleByIndex(0)
	if ret != nvml.SUCCESS {
		t.Fatalf("DeviceGetHandleByIndex: %s", nvml.ErrorString(ret))
	}
	fans, ret := nvml.DeviceGetNumFans(device)
	if ret != nvml.SUCCESS || fans <= 0 {
		t.Skipf("no controllable fans reported (ret=%v)", ret)
	}

	origPolicy, ret := nvml.DeviceGetFanControlPolicy_v2(device, 0)
	if ret != nvml.SUCCESS {
		t.Skipf("fan control policy unreadable: %s", nvml.ErrorString(ret))
	}
	t.Cleanup(func() {
		if ret := nvml.DeviceSetFanControlPolicy(device, 0, origPolicy); ret != nvml.SUCCESS {
			t.Errorf("restoring fan policy %v: %s", origPolicy, nvml.ErrorString(ret))
		}
	})

	// On GeForce cards NVML fan writes are frequently NotSupported: that is a
	// driver fact, not a bug, so a failed write skips rather than fails.
	if ret := nvml.DeviceSetFanControlPolicy(device, 0, nvml.FAN_POLICY_MANUAL); ret != nvml.SUCCESS {
		t.Skipf("fan control not supported by this driver/GPU: %s", nvml.ErrorString(ret))
	}
	// Command 70%, not merely "some speed": most consumer GeForce cards keep
	// their fans stopped below ~50%, so a lower command could leave the
	// tachometer at 0 no matter what the driver accepted.
	const testSpeed = 70
	if ret := nvml.DeviceSetFanSpeed_v2(device, 0, testSpeed); ret != nvml.SUCCESS {
		t.Skipf("setting fan speed not supported: %s", nvml.ErrorString(ret))
	}
	// Verify the write physically took effect: poll the tachometer until the fan
	// actually spins up (the tachometer lags the command by a second or two).
	deadline := time.Now().Add(10 * time.Second)
	for {
		got, ret := nvml.DeviceGetFanSpeed_v2(device, 0)
		if ret != nvml.SUCCESS {
			t.Errorf("reading fan speed: %s", nvml.ErrorString(ret))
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
