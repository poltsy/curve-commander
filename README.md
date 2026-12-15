# Nvidia Fan Control

A lightweight Linux utility for monitoring GPU temperatures and dynamically controlling NVIDIA GPU fan speeds using NVML.

**Contents**

- [Requirements](#requirements)
- [Build](#build)
- [Installation](#installation)
- [Configuration](#configuration)
  - [Temperature Range Object](#temperature-range-object)
  - [Listing GPUs (`--list-gpus`)](#listing-gpus---list-gpus)
  - [Passively cooled / fanless GPUs](#passively-cooled--fanless-gpus)

## Requirements
- NVIDIA GPUs with NVML support
- NVIDIA drivers 520 or higher

## Build

### Prerequisites

- **Go 1.21 or newer**: install via your distro:

  ```bash
  # Debian/Ubuntu
  sudo apt install golang-go

  # Fedora
  sudo dnf install golang
  ```

  ...or grab an official tarball from [go.dev/dl](https://go.dev/dl/).

- **A C toolchain**: go-nvml uses cgo, so a working C compiler is required even though this project is pure Go:

  ```bash
  # Debian/Ubuntu
  sudo apt install build-essential

  # Fedora
  sudo dnf install gcc
  ```

  Keep `CGO_ENABLED=1` (the default on Linux); `CGO_ENABLED=0` will fail to build.

The first build downloads `github.com/NVIDIA/go-nvml` from the module proxy, so network access (or a warm module cache) is needed once.

### Building

```bash
go build -o nvidia-fan-control
```

## Installation

### Installer script

```bash
sudo ./service_install.sh
```

The installer builds the binary (if needed), installs it to `/usr/local/bin/nvidia-fan-control`, and generates the config (`nvidia-fan-control --write-config`, UUIDs filled in from this system) at `/etc/nvidia-fan-control/config.yaml` if one does not exist.

If the config did not exist before install the service is deliberately *not* started: the generated config only has UUIDs filled in, review and edit it before starting the service (or just re-run the installer once the config is tuned; it then enables and starts it).

### Uninstalling

```bash
sudo ./service_install.sh --uninstall
```

Stops and removes the service, the unit, and the binary.

**Config files are never removed!** delete it manually if you really want it gone.

### Manual installation

| File | Location |
|------|----------|
| Binary | `/usr/local/bin/nvidia-fan-control` |
| Config | `/etc/nvidia-fan-control/config.yaml` |
| systemd unit | `/etc/systemd/system/nvidia-fan-control.service` |

1. **Build the binary:**
   ```bash
   go build -o nvidia-fan-control .
   ```
2. **Install the binary:**
   ```bash
   sudo install -Dm755 nvidia-fan-control /usr/local/bin/nvidia-fan-control
   ```
3. **Install the config:** The daemon reads `config.yaml` from its working directory, see [Configuration](#configuration) for the available fields:
   ```bash
   sudo mkdir -p /etc/nvidia-fan-control
   sudo nvidia-fan-control --write-config > /etc/nvidia-fan-control/config.yaml
   ```
4. **Install the systemd unit:** 
   ```bash
   sudo install -m644 nvidia-fan-control.service /etc/systemd/system/nvidia-fan-control.service
   ```
5. **Enable and start the service, then verify:**
   ```bash
   sudo systemctl daemon-reload
   sudo systemctl enable --now nvidia-fan-control.service
   sudo systemctl status nvidia-fan-control.service
   sudo journalctl -u nvidia-fan-control.service -f
   ```

## Configuration

### Fields

Everything except `time_to_update` is set **per GPU**: the `gpus:` list must contain one entry per card, matched by its NVML UUID. GPUs that are not listed are left unmanaged.

Use `nvidia-fan-control --write-config > config.yaml` (also `-w`), to generate a complete config with one entry per detected GPU, UUIDs already filled in.

| Field | Type | Required | Description |
|-------|------|----------|-------------|
| `time_to_update` | int | No (5) | Daemon-wide: seconds between temperature checks. Values ≤ 0 are warned about and replaced with the default. |

Each entry of the top-level `gpus:` list:

| Field | Type | Required | Description |
|-------|------|----------|-------------|
| `uuid` | string | Yes | The card's NVML UUID (from `--list-gpus`). Must be non-empty and unique within the config. Only GPUs whose UUID matches an entry are ever managed. |
| `min_hold_time` | int | No | Minimum time in **seconds** a raised fan speed is held before it is allowed to drop. Speed increases always apply immediately; decreases are suppressed until at least this long has passed since the last increase. Each increase resets the window, so a workload whose temperature keeps swinging holds the higher speed instead of ramping up and down. Negative values are rejected and set to 0. |
| `temperature_ranges` | array of objects | Yes | Ordered ranges that map GPU temp to fan speed %. Each `max_temperature` must be greater than the previous range's. Lower bounds are derived, not configured: the first range covers everything below the second range's max, and each later range starts where the previous one ends. |
| `floor_temperature` | int | No (0) | Lowest temperature the daemon manages. Below it, fan control is left to the driver/firmware (AUTO policy) and the daemon only watches the temperature; at or above it, normal range logic applies identically in step, ramp and curve mode. Setting it above the first range's `max_temperature` is clamped (with a warning) to that max, which consumes the first range entirely. Negative values clamp to 0. At the default 0 the feature is inert: NVML cannot report sub-zero temperatures. If it ends up at or above `critical_temp`, the control band is empty: the daemon applies configured power limits, then exits cleanly unless `kill_processes` is enabled, in which case it keeps running to terminate GPU processes at `critical_temp`. |
| `ramp` | bool | No (false) | Ramped control: fan speed interpolates in a straight lines between the ranges' lower-bound anchors. Speed is a function of temperature => `hysteresis` unused. Mutually exclusive with `curve`. |
| `curve` | bool | No (false) | True curve: each segment is eased with a smoothstep S-curve, slower near each anchor, fastest mid-segment. Speed is a function of temperature => `hysteresis` unused. Mutually exclusive with `ramp`. |
| `min_fan_speed` | int | No (0) | Lowest fan speed % the daemon will ever command, in any mode. Setting to whatever % your GPU cuts off/starts at prevents fans from stopping, ignoring any configured ranges |
| `critical_temp` | int | No (88) | Temperature at which emergency cooling kicks in and fans go to 100 % (and running processes are terminated if `kill_processes` is enabled). Values ≤ 0 fall back to the default. When the driver exposes hardware thermal thresholds via NVML, `critical_temp` is clamped to stay below the shutdown threshold, and a warning is logged if it is at or above the slowdown threshold. Set this explicitly for your card. |
| `kill_processes` | bool | No (false) | When a GPU reaches `critical_temp`, terminate all compute and graphics processes using it, in addition to pinning fans to 100 %. Off by default, because killing processes can take down a desktop session. When enabled, processes get SIGTERM first, escalating to SIGKILL if they survive a 10-second grace period. |
| `limit_power` | int | No | Maximum power draw for this card in **watts** (e.g., 250 = 250 W). Values outside the device's supported range are clamped automatically. Omit, set to 0, or leave the GPU out of `gpus:` to skip power management for it. Negative values are rejected. Power limits are applied once at startup and persist in the driver until the next reboot or driver reload: they are **not** reverted when the service stops or restarts. |

### Temperature Range Object

Per-GPU: `temperature_ranges` is a list inside each `gpus:` entry.

| Field | Type | Required | Description |
|-------|------|----------|-------------|
| `max_temperature` | int | Yes | Upper bound (exclusive), ranges are half-open `[min, max)` with the lower bound derived as above. For the last range the upper bound is unbounded: any temperature ≥ its lower bound maps to it. |
| `fan_speed` | int | Yes | Fan speed percentage: 0–100. |
| `hysteresis` | int | No | Deadband in °C to prevent fan oscillation when temperature hovers at a boundary. Applied to **both** directions unless overridden per direction. |
| `hysteresis_up` | int | No | Optional per-direction override: deadband in °C applied when temperature **rises** into a hotter range. Set to `0` to make rising transitions immediate regardless of `hysteresis`. Must be ≥ 0. |
| `hysteresis_down` | int | No | Optional per-direction override: deadband in °C applied when temperature **falls** into a cooler range. Set to `0` to make falling transitions immediate regardless of `hysteresis`. Must be ≥ 0. |

> **YAML gotcha:** integers with a leading zero are parsed as octal, so `min_fan_speed: 010` means 8, not 10.

### Sample `config.yaml`:

```yaml
time_to_update: 5

# DRY via plain YAML anchors: both cards share the same ranges below.
default_ranges: &ranges
  - max_temperature: 40
    fan_speed: 30
    hysteresis: 3
  - max_temperature: 60
    fan_speed: 40
    hysteresis: 3
  - max_temperature: 80
    fan_speed: 70
    hysteresis: 3
  - max_temperature: 100
    fan_speed: 100
    hysteresis: 3

gpus:
  - uuid: GPU-8f2b1c4d-...
    floor_temperature: 0
    critical_temp: 88
    kill_processes: false
    limit_power: 450
    ramp: false
    curve: false
    min_fan_speed: 0
    min_hold_time: 0
    temperature_ranges: *ranges
  - uuid: GPU-1a2b3c4d-...
    critical_temp: 90
    limit_power: 150
    temperature_ranges:      # fully independent config
      - max_temperature: 50
        fan_speed: 20
        hysteresis: 3
      - max_temperature: 100
        fan_speed: 100
        hysteresis: 3
```
> **Note (ramp/curve modes):** each `fan_speed` is an anchor at the lower bound, and the speed interpolates between, so the configured value is only commanded exactly at the boundary temperature. The first range's speed is only seen at or below its lower bound (0 °C by default), so at idle you'll read interpolated values above it.
>
> Consecutive ranges with the **same** `fan_speed` can be used to produce a constant plateau spanning both (e.g. `{max: 40, speed: 50}` + `{max: 47, speed: 50}` holds 50 % up to 47 °C).


### Passively cooled / fanless GPUs
If no GPU on the system exposes controllable fans (e.g. passively cooled cards), the tool degrades to **power-limit-only mode**: configured power limits are applied once (persisting in the driver exactly as they do in fan-control mode), then the process exits successfully with status 0. The shipped systemd unit uses `Restart=on-failure`, so a clean exit is *not* restarted so there is no restart loop. If you write your own unit with `Restart=always`, systemd will keep restarting a fanless system forever; use `Restart=on-failure` instead.

