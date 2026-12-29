package main

import (
	"os"
	"path/filepath"
	"testing"
)

// The fan-offset shifts the speed the daemon actually writes: a config with
// fan-offset: [50] and a 20%-demanding source must write 70% to pwm1.
func TestProcessDevices_FanOffsetShiftsWrittenSpeed(t *testing.T) {
	fakeClass := useFakeHwmonRoot(t)
	devDir := filepath.Join(fakeClass, "hwmon0")
	if err := os.Mkdir(devDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{
		"name":         "fakefan",
		"temp1_input":  "55000",
		"pwm1":         "0",
		"pwm1_enable":  "1",
	} {
		if err := os.WriteFile(filepath.Join(devDir, name), []byte(content+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	config, err := loadConfiguration(createTempConfig(t, `update-ms: 5
sensor-samples: 1
fans:
  - hwmon: fakefan
    channels: [1]
    fan-offset: [50]
    inputs:
      - source: fakefan:temp1_input
        temperature-ranges:
          - max: 60
            fan: 20
`))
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
	if got := config.Fans[0].FanOffset; len(got) != 1 || got[0] != 50 {
		t.Fatalf("FanOffset = %v, want [50]", got)
	}
	state := newDaemonState(config, nil, nil)
	wireSourceRuntimes(config, state, nil, hwmonDirs, nil)

	captureLogOutput(t, func() {
		processDevices(config, state, false)
	})

	// 20% + 50 offset = 70% commanded: (70*255+50)/100 = 178.5 → 179.
	got, err := agentInt("hwmon-pwm", "hwmon0", "1")
	if err != nil {
		t.Fatalf("reading pwm1: %v", err)
	}
	if got != 179 {
		t.Errorf("pwm1 = %d, want 179 (70%% = 20%% base + 50 offset)", got)
	}
}

// An offset-only config change must reach the hardware even when the
// config-space speed is unchanged
func TestProcessDevices_FanOffsetAppliedWithSeededPrev(t *testing.T) {
	fakeClass := useFakeHwmonRoot(t)
	devDir := filepath.Join(fakeClass, "hwmon0")
	if err := os.Mkdir(devDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{
		"name":        "fakefan",
		"temp1_input": "55000", // 55°C: inside the single max-60 range at 20%
		"pwm1":        "51",    // 20% on the 0-255 driver contract
	} {
		if err := os.WriteFile(filepath.Join(devDir, name), []byte(content+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	config, err := loadConfiguration(createTempConfig(t, `update-ms: 5
sensor-samples: 1
fans:
  - hwmon: fakefan
    channels: [1]
    fan-offset: [50]
    inputs:
      - source: fakefan:temp1_input
        temperature-ranges:
          - max: 60
            fan: 20
`))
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
	// What every bringUp (startup, POST /api/config, SIGHUP) does: seed the
	// previous-speed state from the live hardware before the first cycle.
	seedHwmonPrevSpeeds(&config, state)

	captureLogOutput(t, func() {
		processDevices(config, state, false)
	})

	got, err := agentInt("hwmon-pwm", "hwmon0", "1")
	if err != nil {
		t.Fatalf("reading pwm1: %v", err)
	}
	if got != 179 {
		t.Errorf("pwm1 = %d, want 179 (70%% = 20%% base + 50 offset, seeded from hardware)", got)
	}
}
