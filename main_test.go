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
	if config.TimeToUpdate != 5 || len(config.GPUs) != 2 || len(config.GPUs[0].TemperatureRanges) != 4 {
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

	content := `time_to_update: 10
gpus:
  - uuid: GPU-test-0001
    temperature_ranges:
      - max_temperature: 50
        fan_speed: 30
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
		if _, err := loadConfig(createTempConfig(t, "time_to_update: 5\ntime_to_update: 9\n")); err == nil {
			t.Error("expected error for duplicate keys, got nil")
		}
	})

	t.Run("YAML 1.1 style booleans work", func(t *testing.T) {
		for _, v := range []string{"yes", "Yes", "on", "ON", "True", "TRUE"} {
			content := fmt.Sprintf("time_to_update: 5\ngpus:\n  - uuid: GPU-test-0001\n    kill_processes: %s\n    temperature_ranges:\n      - max_temperature: 100\n        fan_speed: 50\n        hysteresis: 3", v)
			config, err := loadConfiguration(createTempConfig(t, content))
			if err != nil {
				t.Fatalf("kill_processes: %s: loadConfiguration failed: %v", v, err)
			}
			if !config.GPUs[0].KillProcesses {
				t.Errorf("kill_processes: %s did not parse as true", v)
			}
		}
	})

	t.Run("anchors and aliases expand", func(t *testing.T) {
		// DRY via plain YAML anchors: one range list shared by every GPU.
		content := `time_to_update: 5
default_ranges: &ranges
  - max_temperature: 40
    fan_speed: 30
    hysteresis: 3
  - max_temperature: 100
    fan_speed: 100
    hysteresis: 3
gpus:
  - uuid: GPU-test-0001
    temperature_ranges: *ranges
  - uuid: GPU-test-0002
    temperature_ranges: *ranges
`
		config, err := loadConfiguration(createTempConfig(t, content))
		if err != nil {
			t.Fatalf("loadConfiguration failed: %v", err)
		}
		for _, g := range config.GPUs {
			if len(g.TemperatureRanges) != 2 || g.TemperatureRanges[1].MaxTemperature != 100 {
				t.Errorf("alias did not expand into temperature_ranges: %+v", g.TemperatureRanges)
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
	err := os.WriteFile(configPath, []byte("time_to_update: 5: 6"), 0644)
	if err != nil {
		t.Fatalf("Failed to write test config: %v", err)
	}

	_, err = loadConfig(configPath)
	if err == nil {
		t.Error("Expected error for invalid YAML, got nil")
	}
}

func TestLoadConfig_EmptyDocument(t *testing.T) {
	// An empty file and "{}" are both valid, empty YAML documents: the config
	// loads with zero values (loadConfiguration then rejects what it must).
	for _, content := range []string{"", "{}"} {
		tmpDir := t.TempDir()
		configPath := filepath.Join(tmpDir, "config.yaml")

		err := os.WriteFile(configPath, []byte(content), 0644)
		if err != nil {
			t.Fatalf("Failed to write test config: %v", err)
		}

		config, err := loadConfig(configPath)
		if err != nil {
			t.Fatalf("loadConfig failed: %v", err)
		}

		if config.TimeToUpdate != 0 {
			t.Errorf("TimeToUpdate = %d, want 0", config.TimeToUpdate)
		}

		if len(config.GPUs) != 0 {
			t.Errorf("GPUs length = %d, want 0", len(config.GPUs))
		}
	}
}

func TestLoadConfig_MultipleRanges(t *testing.T) {
	tmpDir := t.TempDir()
	configPath := filepath.Join(tmpDir, "config.yaml")

	content := `time_to_update: 5
gpus:
  - uuid: GPU-test-0001
    temperature_ranges:
      - max_temperature: 40
        fan_speed: 30
        hysteresis: 3
      - max_temperature: 60
        fan_speed: 50
        hysteresis: 3
      - max_temperature: 100
        fan_speed: 100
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
	content := `time_to_update: 10
gpus:
  - uuid: GPU-test-0001
    temperature_ranges:
      - max_temperature: 100
        fan_speed: 50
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
	content := `time_to_update: 0
gpus:
  - uuid: GPU-test-0001
    temperature_ranges:
      - max_temperature: 100
        fan_speed: 50
        hysteresis: 3`
	configPath := createTempConfig(t, content)

	config, err := loadConfiguration(configPath)
	if err != nil {
		t.Fatalf("loadConfiguration failed: %v", err)
	}

	if config.TimeToUpdate != 5 {
		t.Errorf("TimeToUpdate = %d, want 5 (default)", config.TimeToUpdate)
	}
}

func TestLoadConfiguration_NegativeTimeToUpdate(t *testing.T) {
	content := `time_to_update: -10
gpus:
  - uuid: GPU-test-0001
    temperature_ranges:
      - max_temperature: 100
        fan_speed: 50
        hysteresis: 3`
	configPath := createTempConfig(t, content)

	config, err := loadConfiguration(configPath)
	if err != nil {
		t.Fatalf("loadConfiguration failed: %v", err)
	}

	if config.TimeToUpdate != 5 {
		t.Errorf("TimeToUpdate = %d, want 5 (default)", config.TimeToUpdate)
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
			content := fmt.Sprintf(`time_to_update: 5
gpus:
  - uuid: GPU-test-0001
    min_fan_speed: %d
    temperature_ranges:
      - max_temperature: 100
        fan_speed: 50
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
	content := `time_to_update: 5
gpus:
  - uuid: GPU-test-0001
    critical_temp: 95
    temperature_ranges:
      - max_temperature: 100
        fan_speed: 50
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
	content := `time_to_update: 5
gpus:
  - uuid: GPU-test-0001
    temperature_ranges:
      - max_temperature: 100
        fan_speed: 50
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
	content := `time_to_update: 5
gpus:
  - uuid: GPU-test-0001
    critical_temp: 0
    temperature_ranges:
      - max_temperature: 100
        fan_speed: 50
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
	content := `time_to_update: 5
gpus:
  - uuid: GPU-test-0001
    critical_temp: -50
    temperature_ranges:
      - max_temperature: 100
        fan_speed: 50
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
	content := `time_to_update: 5
gpus:
  - uuid: GPU-test-0001`
	configPath := createTempConfig(t, content)

	_, err := loadConfiguration(configPath)
	if err == nil {
		t.Error("Expected error for empty temperature_ranges, got nil")
	}
}

func TestLoadConfiguration_DecreasingMaxTemperature(t *testing.T) {
	// Range bounds are derived from max_temperature alone, so a decreasing
	// max_temperature is the only "inverted range" left to reject.
	content := `time_to_update: 5
gpus:
  - uuid: GPU-test-0001
    temperature_ranges:
      - max_temperature: 40
        fan_speed: 50
        hysteresis: 3
      - max_temperature: 30
        fan_speed: 70
        hysteresis: 3`
	configPath := createTempConfig(t, content)

	_, err := loadConfiguration(configPath)
	if err == nil {
		t.Error("Expected error for decreasing max_temperature, got nil")
	}
}

func TestLoadConfiguration_FanSpeedAbove100(t *testing.T) {
	content := `time_to_update: 5
gpus:
  - uuid: GPU-test-0001
    temperature_ranges:
      - max_temperature: 100
        fan_speed: 150
        hysteresis: 3`
	configPath := createTempConfig(t, content)

	_, err := loadConfiguration(configPath)
	if err == nil {
		t.Error("Expected error for fan_speed > 100, got nil")
	}
}

func TestLoadConfiguration_NegativeFanSpeed(t *testing.T) {
	content := `time_to_update: 5
gpus:
  - uuid: GPU-test-0001
    temperature_ranges:
      - max_temperature: 100
        fan_speed: -10
        hysteresis: 3`
	configPath := createTempConfig(t, content)

	_, err := loadConfiguration(configPath)
	if err == nil {
		t.Error("Expected error for negative fan_speed, got nil")
	}
}

func TestLoadConfiguration_NegativeHysteresis(t *testing.T) {
	content := `time_to_update: 5
gpus:
  - uuid: GPU-test-0001
    temperature_ranges:
      - max_temperature: 100
        fan_speed: 50
        hysteresis: -5`
	configPath := createTempConfig(t, content)

	_, err := loadConfiguration(configPath)
	if err == nil {
		t.Error("Expected error for negative hysteresis, got nil")
	}
}

func TestLoadConfiguration_ValidPowerLimits(t *testing.T) {
	content := `time_to_update: 5
gpus:
  - uuid: GPU-test-0001
    limit_power: 250
    temperature_ranges:
      - max_temperature: 100
        fan_speed: 50
        hysteresis: 3
  - uuid: GPU-test-0002
    limit_power: 300
    temperature_ranges:
      - max_temperature: 100
        fan_speed: 50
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
	// limit_power: 0 (or omitted) means "leave the card's limit alone":
	// valid, not an error.
	content := `time_to_update: 5
gpus:
  - uuid: GPU-test-0001
    limit_power: 0
    temperature_ranges:
      - max_temperature: 100
        fan_speed: 50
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
	content := `time_to_update: 5
gpus:
  - uuid: GPU-test-0001
    limit_power: -100
    temperature_ranges:
      - max_temperature: 100
        fan_speed: 50
        hysteresis: 3`
	configPath := createTempConfig(t, content)

	_, err := loadConfiguration(configPath)
	if err == nil {
		t.Error("Expected error for negative limit_power, got nil")
	}
}

func TestLoadConfiguration_EmptyGPUs(t *testing.T) {
	// Only explicitly configured GPUs are ever managed, so a config with no
	// gpus entries is a misconfiguration, not a no-op.
	content := `time_to_update: 5`
	configPath := createTempConfig(t, content)

	_, err := loadConfiguration(configPath)
	if err == nil {
		t.Error("Expected error for empty gpus list, got nil")
	}
}

func TestLoadConfiguration_DuplicateUUID(t *testing.T) {
	content := `time_to_update: 5
gpus:
  - uuid: GPU-test-0001
    temperature_ranges:
      - max_temperature: 100
        fan_speed: 50
  - uuid: GPU-test-0001
    temperature_ranges:
      - max_temperature: 100
        fan_speed: 50`
	configPath := createTempConfig(t, content)

	_, err := loadConfiguration(configPath)
	if err == nil {
		t.Error("Expected error for duplicate uuid, got nil")
	}
}

func TestLoadConfiguration_EmptyUUID(t *testing.T) {
	content := `time_to_update: 5
gpus:
  - temperature_ranges:
      - max_temperature: 100
        fan_speed: 50`
	configPath := createTempConfig(t, content)

	_, err := loadConfiguration(configPath)
	if err == nil {
		t.Error("Expected error for empty uuid, got nil")
	}
}

func ptrInt(v int) *int { return &v }

func TestGetFanSpeedForTemperature_AsymmetricHysteresis(t *testing.T) {
	// Rising requires exceeding max + hysteresis_up (5); falling switches
	// immediately because hysteresis_down is explicitly 0.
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
	// an explicit hysteresis_up=0 makes the rising transition immediate.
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
	content := `time_to_update: 5
gpus:
  - uuid: GPU-test-0001
    temperature_ranges:
      - max_temperature: 40
        fan_speed: 30
        hysteresis_up: 2
        hysteresis_down: 0
      - max_temperature: 100
        fan_speed: 70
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
	content := `time_to_update: 5
gpus:
  - uuid: GPU-test-0001
    temperature_ranges:
      - max_temperature: 40
        fan_speed: 30
        hysteresis_up: -1
      - max_temperature: 100
        fan_speed: 70`
	configPath := createTempConfig(t, content)

	_, err := loadConfiguration(configPath)
	if err == nil {
		t.Error("Expected error for negative hysteresis_up, got nil")
	}
}

func TestLoadConfiguration_NegativeHysteresisDown(t *testing.T) {
	content := `time_to_update: 5
gpus:
  - uuid: GPU-test-0001
    temperature_ranges:
      - max_temperature: 40
        fan_speed: 30
        hysteresis_down: -1
      - max_temperature: 100
        fan_speed: 70`
	configPath := createTempConfig(t, content)

	_, err := loadConfiguration(configPath)
	if err == nil {
		t.Error("Expected error for negative hysteresis_down, got nil")
	}
}

func TestSpeedHoldTracker_Disabled(t *testing.T) {
	// min_hold_time = 0 (default): every proposal passes through, unchanged behavior.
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
	tracker2 := newSpeedHoldTracker([]int{60}, 1, []int{1})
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
			t.Fatalf("drop gap %d = %v, want >= 60s (min_hold_time)", i, gap)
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

func TestLoadConfiguration_MinHoldTimeDefault(t *testing.T) {
	content := `time_to_update: 5
gpus:
  - uuid: GPU-test-0001
    temperature_ranges:
      - max_temperature: 100
        fan_speed: 50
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

func TestLoadConfiguration_MinHoldTimeSet(t *testing.T) {
	content := `time_to_update: 5
gpus:
  - uuid: GPU-test-0001
    min_hold_time: 120
    temperature_ranges:
      - max_temperature: 100
        fan_speed: 50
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
	content := `time_to_update: 5
gpus:
  - uuid: GPU-test-0001
    temperature_ranges:
      - max_temperature: 100
        fan_speed: 50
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
	content := `time_to_update: 5
gpus:
  - uuid: GPU-test-0001
    kill_processes: true
    temperature_ranges:
      - max_temperature: 100
        fan_speed: 50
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
	content := `time_to_update: 5
gpus:
  - uuid: GPU-test-0001
    min_hold_time: -10
    temperature_ranges:
      - max_temperature: 100
        fan_speed: 50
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
	ranges := standardRanges() // anchors: 0°C→30, 40°C→40, 60°C→70, 80°C→100

	tests := []struct {
		name     string
		temp     int
		expected int
	}{
		{"below first anchor clamps", -5, 30},
		{"at first anchor", 0, 30},
		{"midpoint of first segment", 20, 35},
		{"rounds halves away from zero", 30, 38}, // 30 + 0.75*10 = 37.5
		{"at anchor is exact", 40, 40},
		{"midpoint of second segment", 50, 55},
		{"at last anchor clamps to ceiling", 80, 100},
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
	ranges := standardRanges() // anchors: 0°C→30, 40°C→40, 60°C→70, 80°C→100

	// smoothstep(f) = f²(3-2f): eased toward the segment ends, so the curve
	// hugs the cooler/hotter anchor speeds inside each segment.
	tests := []struct {
		name     string
		temp     int
		expected int
	}{
		{"below first anchor clamps", -5, 30},
		{"at first anchor", 0, 30},
		// frac=0.25 → smoothstep=0.15625 → 30 + 1.5625 = 31.5625 (ramp would give 33)
		{"quarter into first segment eases low", 10, 32},
		// smoothstep(0.5) = 0.5: the midpoint is shared with the ramp
		{"midpoint of first segment", 20, 35},
		{"at anchor is exact", 40, 40},
		// frac=0.25 → 40 + 0.15625*30 = 44.6875 (ramp would give 48)
		{"quarter into second segment eases low", 45, 45},
		// frac=0.75 → 40 + 0.84375*30 = 65.3125 (ramp would give 63)
		{"three quarters into second segment eases high", 55, 65},
		{"at last anchor clamps to ceiling", 80, 100},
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

func TestLoadConfiguration_FloorTemperature(t *testing.T) {
	rangesYAML := `    temperature_ranges:
      - max_temperature: 40
        fan_speed: 30
        hysteresis: 3
      - max_temperature: 60
        fan_speed: 40
        hysteresis: 3`

	t.Run("defaults to 0", func(t *testing.T) {
		config, err := loadConfiguration(createTempConfig(t, "time_to_update: 5\ngpus:\n  - uuid: GPU-test-0001\n"+rangesYAML))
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
		config, err := loadConfiguration(createTempConfig(t, "time_to_update: 5\ngpus:\n  - uuid: GPU-test-0001\n    floor_temperature: 30\n"+rangesYAML))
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
		config, err := loadConfiguration(createTempConfig(t, "time_to_update: 5\ngpus:\n  - uuid: GPU-test-0001\n    floor_temperature: -10\n"+rangesYAML))
		if err != nil {
			t.Fatalf("loadConfiguration failed: %v", err)
		}
		if config.GPUs[0].FloorTemperature != 0 {
			t.Errorf("FloorTemperature = %d, want 0 (clamped from negative)", config.GPUs[0].FloorTemperature)
		}
	})

	t.Run("floor above the first range's max clamps to it and consumes the first range", func(t *testing.T) {
		config, err := loadConfiguration(createTempConfig(t, "time_to_update: 5\ngpus:\n  - uuid: GPU-test-0001\n    floor_temperature: 200\n"+rangesYAML))
		if err != nil {
			t.Fatalf("loadConfiguration failed: %v", err)
		}
		if config.GPUs[0].FloorTemperature != 40 {
			t.Errorf("FloorTemperature = %d, want 40 (clamped to first range's max)", config.GPUs[0].FloorTemperature)
		}
		// The first range is now empty: Min == Max == 40.
		if config.GPUs[0].TemperatureRanges[0].MinTemperature != 40 {
			t.Errorf("range 0 MinTemperature = %d, want 40 (eaten first range)", config.GPUs[0].TemperatureRanges[0].MinTemperature)
		}
	})
}

func TestLoadConfiguration_WarnsDegenerateConfigs(t *testing.T) {
	rangesYAML := `    temperature_ranges:
      - max_temperature: 40
        fan_speed: 30
        hysteresis: 3
      - max_temperature: 60
        fan_speed: 40
        hysteresis: 3`

	t.Run("healthy config logs no warnings", func(t *testing.T) {
		out := captureLogOutput(t, func() {
			if _, err := loadConfiguration(createTempConfig(t, "time_to_update: 5\ngpus:\n  - uuid: GPU-test-0001\n    critical_temp: 88\n"+rangesYAML)); err != nil {
				t.Fatalf("loadConfiguration failed: %v", err)
			}
		})
		if strings.Contains(out, "WARN") {
			t.Errorf("healthy config logged warnings: %s", out)
		}
	})

	t.Run("critical at or below the first range's max warns that later ranges are unreachable", func(t *testing.T) {
		out := captureLogOutput(t, func() {
			if _, err := loadConfiguration(createTempConfig(t, "time_to_update: 5\ngpus:\n  - uuid: GPU-test-0001\n    critical_temp: 30\n"+rangesYAML)); err != nil {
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
			if _, err := loadConfiguration(createTempConfig(t, "time_to_update: 5\ngpus:\n  - uuid: GPU-test-0001\n    critical_temp: 30\n    floor_temperature: 50\n"+rangesYAML)); err != nil {
				t.Fatalf("loadConfiguration failed: %v", err)
			}
		})
		if !strings.Contains(out, "never commands a configured speed") {
			t.Errorf("expected floor-vs-critical warning, got: %s", out)
		}
	})
}

func TestLoadConfiguration_CurveField(t *testing.T) {
	content := `time_to_update: 5
gpus:
  - uuid: GPU-test-0001
    curve: true
    temperature_ranges:
      - max_temperature: 100
        fan_speed: 50
        hysteresis: 3`
	configPath := createTempConfig(t, content)

	config, err := loadConfiguration(configPath)
	if err != nil {
		t.Fatalf("loadConfiguration failed: %v", err)
	}
	if !config.GPUs[0].Curve {
		t.Error("Curve = false, want true")
	}

	// Omitted means step mode (the default).
	configPath = createTempConfig(t, `time_to_update: 5
gpus:
  - uuid: GPU-test-0001
    temperature_ranges:
      - max_temperature: 100
        fan_speed: 50
        hysteresis: 3`)
	config, err = loadConfiguration(configPath)
	if err != nil {
		t.Fatalf("loadConfiguration failed: %v", err)
	}
	if config.GPUs[0].Curve {
		t.Error("Curve = true, want false when omitted")
	}
}

func TestLoadConfiguration_RampField(t *testing.T) {
	configPath := createTempConfig(t, `time_to_update: 5
gpus:
  - uuid: GPU-test-0001
    ramp: true
    temperature_ranges:
      - max_temperature: 100
        fan_speed: 50
        hysteresis: 3`)
	config, err := loadConfiguration(configPath)
	if err != nil {
		t.Fatalf("loadConfiguration failed: %v", err)
	}
	if !config.GPUs[0].Ramp {
		t.Error("Ramp = false, want true")
	}
	if config.GPUs[0].Curve {
		t.Error("Curve = true, want false when only ramp is set")
	}
}

func TestLoadConfiguration_RampAndCurveMutuallyExclusive(t *testing.T) {
	configPath := createTempConfig(t, `time_to_update: 5
gpus:
  - uuid: GPU-test-0001
    ramp: true
    curve: true
    temperature_ranges:
      - max_temperature: 100
        fan_speed: 50
        hysteresis: 3`)
	if _, err := loadConfiguration(configPath); err == nil {
		t.Error("loadConfiguration accepted ramp and curve together, want error")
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
