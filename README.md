# Nvidia Fan Control

A lightweight Linux utility for monitoring GPU temperatures and dynamically controlling NVIDIA GPU fan speeds using NVML.

**Contents**

- [Requirements](#requirements)
- [Build](#build)
- [Installation](#installation)
- [Configuration](#configuration)
  - [Inside temperature range object](#inside-temperature-range-object)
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

The first build downloads the two module dependencies, `github.com/NVIDIA/go-nvml` and `gopkg.in/yaml.v3`, from the module proxy, so network access (or a warm module cache) is needed once.

### Building

```bash
go build -o nvidia-fan-control
```

## Installation

### Installer script

```bash
sudo ./service_install.sh
```

The installer builds the binary (if needed), installs it, and generates the config if one does not exist.

The service is deliberately *not* started after installing the config template: review and edit it before starting the service, or just re-run the installer once the config is tuned.

### Uninstalling

```bash
sudo ./service_install.sh --uninstall
```

Stops and removes the service, the unit and the binary files.

**Config files are never removed!** delete manually when you want it gone.

### Manual installation

| File | Location |
|------|----------|
| Binary | `/usr/local/bin/nvidia-fan-control` |
| Config | `/etc/nvidia-fan-control/config.yaml` |
| systemd unit | `/etc/systemd/system/nvidia-fan-control.service` |

1. **Build the binary:**
   ```bash
   go build -o nvidia-fan-control
   ```
2. **Install the binary:**
   ```bash
   sudo install -Dm755 nvidia-fan-control /usr/local/bin/nvidia-fan-control
   ```
3. **Generate the config file:** see [Configuration](#configuration) for the available fields:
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

Use `nvidia-fan-control --write-config > config.yaml` to generate a config with one entry per detected GPU, UUIDs already filled in.

### Set daemon-wide

| Field | Type | Required | Description |
|-------|------|----------|-------------|
| `update-ms` | int | No (1000) | Milliseconds between temperature checks. Values ≤ 0 are warned about and replaced with the default. |
| `sensor-samples` | int | No (1) | How many temperature readings to average within each `update-ms` window, sampled evenly across it to smooth sensor noise. 1 = no smoothing. Negative setting is warned about and replaced with 1; sampling is limited to 100Hz. |

### Set for each GPU

| Field | Type | Required | Description |
|-------|------|----------|-------------|
| `uuid` | string | **Yes** | The NVML UUID (see `--list-gpus`). Must be non-empty and unique within the config. Only GPUs whose UUID matches an entry are managed. |
| `min-hold-s` | int | No | Minimum time in **seconds** a raised fan speed is held before it is allowed to drop. Speed increases always apply immediately; decreases are suppressed until at least this long has passed since the last increase. Each increase resets the window, preventing flapping inside the window. Negative values are rejected and set to 0. |
| `min-hold-w` | int | No | Minimum board power drop in **watts**, before a fan speed decrease is allowed. Complements `min-hold-s`: with stable power the raised speed is held indefinitely, suppressing sawtooth pattern. Negative values are rejected and set to 0. |
| `curve` | string | No (step) | How fan speed maps across the ranges: `step` (constant per range, `hysteresis` applies), `ramp` (straight lines between the control points), `scurve` (smoothstep S-curve per segment: slower near each control point, fastest mid-segment) or `gcurve` (power curve `frac^gamma` per segment, see `gamma`). In the eased modes each range is a control point at its `max`: the curve passes exactly through (max, fan), flat below the first and above the last point. In `step`, fan is instead the constant speed for the whole band below `max`. Anything but `step` makes speed a pure function of temperature => `hysteresis` unused. Unknown values are rejected. |
| `gamma` | float | No (2) | `gcurve` exponent only: < 1 front-loads speed (fans respond early, then ease off), > 1 back-loads it (quiet until near the top). Ignored unless `curve: gcurve`. |
| `fan-offset` | list of int | No | Per-fan-control percentage offsets, applied to speed after curve evaluation. See `--list-gpus` for how many controls a card exposes. Can be negative. Results are clamped to 0–100. Missing entries default to 0, extra entries give a warning. |
| `limit-power` | int | No | Maximum power draw for this card in **watts**. Values outside the device's supported range are clamped automatically. Omit or set to 0 to leave at default. Negative values are rejected. Power limits are applied once at startup and persist in the driver until the next reboot or driver reload: they are **not** reverted when the service stops or restarts. |
| `floor-temperature` | int | No (0) | Lowest temperature the daemon manages. Below it, fan control is set to auto (driver/firmware policy), and the daemon only watches the temperature. Every range whose `max` the floor meets or exceeds is consumed entirely (with a warning): those temperatures are left to driver/firmware control. A floor above every range's `max` is valid: the daemon never commands a configured speed, firmware owns the fans until `critical-temp` pins them at 100%. Precedence: `critical-temp` overrides the floor's firmware control, the floor overrides any configured ranges. Negative values clamp to 0. At the default 0 the feature is inert: NVML cannot report sub-zero temperatures. If set equal to or above `critical-temp`, the ranges are unreachable and the firmware controls the fans at all times below `critical-temp`. |
| `min-fan-speed` | int | No (0) | Lowest fan speed % the daemon will ever command, in any mode. Setting to whatever % your GPU cuts off/starts at prevents fans from stopping, ignoring any configured ranges. **Note: does not prevent `floor-temperature` from handing over control to firmware below the floor.** |
| `critical-temp` | int | No (88) | Temperature at which fans are set to 100 %. Values ≤ 0 fall back to the default. When the driver exposes hardware thermal thresholds via NVML, `critical-temp` is clamped to stay below the shutdown threshold, and a warning is logged if it is at or above the slowdown threshold. |
| `kill-processes` | bool | No (false) | When a GPU reaches `critical-temp`, terminate all compute and graphics processes using it. Off by default. When enabled, processes get SIGTERM first, escalating to SIGKILL if they survive a 10-second grace period. **Note: killing processes can take down a desktop session.** |
| `temperature-ranges` | array of objects | Yes | Ordered ranges that map GPU temp to fan speed %. Each `max` must be greater than the previous range's. No gaps; lower bound is always the max of the previous range, with `floor-temperature` as the lowest. |

### In temperature range object

| Field | Type | Required | Description |
|-------|------|----------|-------------|
| `max` | int | Yes | Upper bound (exclusive), ranges are half-open `[min, max)` with the lower bound derived; for the first range the lower bound is `floor-temperature`. For the last range the upper bound is unbounded: any temperature ≥ its lower bound maps to it. |
| `fan` | int | Yes | Fan speed percentage: 0–100. In `step` it is the speed for the whole band `[min, max)`; in the eased modes it is the speed at `max` (a control point the curve passes through). |
| `hysteresis` | int | No | Deadband in °C to prevent fan oscillation when temperature hovers at a boundary. Applied to **both** directions unless overridden per direction. |
| `hysteresis-up` | int | No | Optional per-direction override: deadband in °C applied when temperature **rises** into a hotter range. Set to `0` to make rising transitions immediate regardless of `hysteresis`. Must be ≥ 0. |
| `hysteresis-down` | int | No | Optional per-direction override: deadband in °C applied when temperature **falls** into a cooler range. Set to `0` to make falling transitions immediate regardless of `hysteresis`. Must be ≥ 0. |

> **YAML gotcha:** integers with a leading zero are parsed as octal, so `min-fan-speed: 010` means 8, not 10.

> Using consecutive ranges with the **same** `fan` can produce a constant plateau spanning both (e.g. `max: 1 and speed: 50` + `max: 47 and speed: 50` holds 50 % up to 47 °C).

All curve modes for the same ranges (`max: 30/45/60/75/80`, `fan: 15/30/50/70/80`).

![Fan curve modes](fan-curve-modes.png)

### Sample `config.yaml`:

```yaml
update-ms: 1000

# DRY via plain YAML anchors: both cards can share these ranges below,
# or you can define ranges inside each gpu uuid.
default-ranges: &ranges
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

gpus:
  - uuid: GPU-8f2b1c4d-REPLACE-ME
    floor-temperature: 0
    critical-temp: 88
    kill-processes: false
    limit-power: 450
    temperature-ranges: *ranges
  - uuid: GPU-1a2b3c4d-REPLACE-ME
    critical-temp: 86
    min-fan-speed: 50
    min-hold-s: 25
    temperature-ranges:      # independent range config
      - max: 50
        fan: 20
      - max: 80
        fan: 77
```

### Listing GPUs (`--list-gpus`)

```
nvidia-fan-control --list-gpus
```

Prints each GPU's device index, name, UUID, fan count, current temperature, cumulative board energy (J and kWh since driver load) and supported power-limit range, then exits. Use it to find the UUIDs for your `gpus:` entries.

### Validating and previewing a config (`--read-config`)

```
nvidia-fan-control --read-config < config.yaml
```

Reads a config from stdin, validates it (errors go to stderr, exit status is non-zero when invalid) and prints a fan-curve preview per GPU to stdout.

### Passively cooled / fanless GPUs
If no GPU on the system exposes controllable fans (e.g. passively cooled cards), the tool degrades to **power-limit-only mode**: configured power limits are applied once (persisting in the driver exactly as they do in fan-control mode), then the process exits successfully with status 0. The shipped systemd unit uses `Restart=on-failure`, so a clean exit is *not* restarted so there is no restart loop. If you write your own unit with `Restart=always`, systemd will keep restarting a fanless system forever; use `Restart=on-failure` instead.

