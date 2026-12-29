# CurveCommander

A lightweight Linux utility for monitoring hardware temperatures and controlling fan speeds: NVIDIA GPUs via NVML, plus any hwmon sensor/PWM channel via sysfs.

**Contents**

- [Requirements](#requirements)
- [Build](#build)
- [Installation](#installation)
- [Configuration](#configuration)
  - [Fields](#fields)
  - [Listing GPUs (`--list-gpus`)](#listing-gpus---list-gpus)
  - [Listing hwmon devices (`--list-hwmon`)](#listing-hwmon-devices---list-hwmon)
  - [Listing powercap domains (`--list-powercap`)](#listing-powercap-domains---list-powercap)
  - [Auditioning fan sound (`--test-mode`)](#auditioning-fan-sound---test-mode)
  - [HTTP API](#http-api)

## Requirements

- NVIDIA GPUs with NVML support
- NVIDIA drivers 520 or higher

## Build

### Prerequisites

- **Go 1.27 or newer:** install via your distribution's package management:

  ```bash
  # Debian 13 trixie-backports
  sudo apt install golang-go

  # Ubuntu
  sudo add-apt-repository ppa:longsleep/golang-backports
  sudo apt install golang-go

  # Fedora
  sudo dnf install golang
  ```

  or from the official go website [go.dev/dl](https://go.dev/dl/).

The NVML bindings (`github.com/tmc/lib/nvidia`) load `libnvidia-ml.so` at runtime via purego.

The first build downloads the module dependencies (`github.com/tmc/lib/nvidia`, `golang.org/x/term`, `gopkg.in/yaml.v3`) from the module proxy, so network access (or a warm module cache) is needed once.

### Building

Two binaries

```bash
go build -o curve-commander-agent ./agent   # root: the only thing touching hardware
go build -o curve-commander ./daemon        # everything else, unprivileged
```

## Installation

### Installer script

```bash
sudo ./service_install.sh
```

The installer builds both binaries (when needed), installs the root agent and the daemon, and generates the config if one does not exist. The daemon runs unprivileged.

- `default`: installs the daemon to run as a user-level systemd service for the invoking user (`$SUDO_USER`); prompts to enable lingering so it survives logout.
- `--user NAME`: supply the user name to install for
- `--system`: installs the daemon to run as a dedicated system user `curve-commander` via the system unit.
- `--uninstall`: stop services, remove units, remove daemon binaries.

### Uninstalling

```bash
sudo ./service_install.sh --uninstall
```

Stops and removes the installed units (agent and whichever daemon mode is present) and both binaries.

**Config files are never removed!** delete manually when you want it gone.

### Manual installation

| File                 | Location                                              |
| -------------------- | ----------------------------------------------------- |
| Agent binary         | `/usr/local/bin/curve-commander-agent`                |
| Daemon binary        | `/usr/local/bin/curve-commander`                      |
| Config (system)      | `/etc/curve-commander/config.yaml`                    |
| Config (user)        | `~/.config/curve-commander/config.yaml`               |
| Agent unit           | `/etc/systemd/system/curve-commander-agent.service`   |
| Daemon unit (system) | `/etc/systemd/system/curve-commander.service`         |
| Daemon unit (user)   | `~/.config/systemd/user/curve-commander-user.service` |

1. **Build both binaries:**
   ```bash
   go build -o curve-commander-agent ./agent
   go build -o curve-commander ./daemon
   ```
2. **Install the binaries:**
   ```bash
   sudo install -Dm755 curve-commander-agent /usr/local/bin/curve-commander-agent
   sudo install -Dm755 curve-commander /usr/local/bin/curve-commander
   ```
3. **Generate the config file:**
   ```bash
   sudo install -m644 curve-commander-agent.service /etc/systemd/system/curve-commander-agent.service
   sudo systemctl daemon-reload
   sudo systemctl enable --now curve-commander-agent.service
   sudo mkdir -p /etc/curve-commander
   sudo curve-commander --write-config > /etc/curve-commander/config.yaml
   ```
4. **Install the daemon unit**:
   ```bash
   sudo install -m644 curve-commander.service /etc/systemd/system/curve-commander.service
   ```
5. **Enable and start the service, then verify:**
   ```bash
   sudo systemctl daemon-reload
   sudo systemctl enable --now curve-commander.service
   sudo systemctl status curve-commander.service
   sudo journalctl -u curve-commander.service -f
   ```

## Configuration

The daemon reads `config.yaml` from its working directory at startup and hot-reloads it on `SIGHUP` (`systemctl reload curve-commander`, or `kill -HUP <pid>`). If the new config fails validation, an error is logged and the old config is kept running.

### Fields

Use `curve-commander --write-config > config.yaml` to generate a config with all detected GPUs and hwmon pwm controls.

```yaml
update-ms:
sensor-samples:

sources:
  name:
    hwmon:
    file:
    smoothing:
    power:

curves:
  name:
    curve:
    gamma:
    temperature-ranges:
      - max:
        fan:
        hysteresis:
        hysteresis-up:
        hysteresis-down:

gpus:
  - uuid:
    critical-temp:
    kill-processes:
    limit-power:

fans:
  - gpu:
  - hwmon:
    name:
    channels: []
    source:
    curve-ref:
    curve:
    gamma:
    floor-temperature:
    min-fan-speed:
    fan-offset: []
    min-hold-s:
    min-hold-w:
    inputs:
      - source:
        curve:
        gamma:
        curve-ref:
        floor-temperature:
        min-hold-w:
        temperature-ranges:
          - max:
            fan:
            hysteresis:
            hysteresis-up:
            hysteresis-down:
    temperature-ranges:
      - max:
        fan:
        hysteresis:
        hysteresis-up:
        hysteresis-down:
```

#### Daemon-wide
- **`update-ms:`** (int, optional, default 1000) Milliseconds between temperature checks. Values ≤ 0 are warned about and replaced with the default.
- **`sensor-samples:`** (int, optional, default 1): How many temperature readings to combine within each `update-ms` window, sampled evenly across it to smooth sensor noise. 1 = no smoothing. Negative setting is warned about and replaced with 1.

#### Top-level collections (`sources` and `curves`)

- **`sources:`** (optional): named temperature sources (hwmon files, powercap counters) with per-source smoothing; a fan's `source:` can also be a bare address string, so this section is only needed for nicknames, smoothing overrides or power counters.
    - **`name:`** (required): name of the shared source
    - **`power:`** (string, optional): a `powercap:<domain>` address (see `--list-powercap`) naming the energy counter this source's power comes from; required for `min-hold-w:` on an hwmon source.
- **`curves:`** (optional): named temp→% curve graphs shared by many fans.
    - **`name:`** (required): name of the shared curve-ref
#### Each `gpus:` entry

- **`gpus:`** (optional): **card-level actions only** (critical-temp, kill-processes, limit-power).
- **`- uuid:`** (string, required): The NVML UUID (see `--list-gpus`). Must be non-empty and unique within the config. Only GPUs whose UUID matches an entry are managed.
- **`critical-temp:`** (int, optional, default 88): Temperature at which fans are set to 100 %. Values ≤ 0 fall back to the default. When the driver exposes hardware thermal thresholds via NVML, `critical-temp` is clamped to stay below the shutdown threshold, and a warning is logged if it is at or above the slowdown threshold.
- **`kill-processes:`** (bool, optional, default false): When a GPU reaches `critical-temp`, terminate all compute and graphics processes using it. Off by default. When enabled, processes get SIGTERM first, escalating to SIGKILL if they survive a 10-second grace period. **Note: killing processes can take down a desktop session.** Only processes the daemon's user may signal are killed: in `--system` mode the daemon runs unprivileged, so processes owned by other users survive (each failed signal is logged).
- **`limit-power:`** (int, optional): Maximum power draw for this card in **watts**. Values outside the device's supported range are clamped automatically. Omit or set to 0 to leave at default. Negative values are rejected. Power limits are applied once at startup and persist in the driver until the next reboot or driver reload: they are **not** reverted when the service stops or restarts.

#### Each `fans:` entry

- **`fans:`** the fan list: one uniform item type, exactly one of `gpu:` / `hwmon:` saying which physical fan(s) it drives.
- **`- gpu:`** (string): The NVML UUID of the card whose fans this item drives; drives all fans on the card by default. Mutually exclusive with `hwmon:`.
- **`- hwmon:`** (string): The hwmon device name (see `--list-hwmon` or `/sys/class/hwmon/*/name`) whose `pwmN` channels this item drives. Mutually exclusive with `gpu:`.
- **`name:`** (string, optional): Label for this fan entry, used in log to identify the fan by name (`sys-fan channel 1: ...`) instead of positionally (`fans[0] channel 1: ...`).
- **`channels:`** (list of int, optional): Which physical channels to drive. GPU items take NVML fan indices (default: all fans on the card); hwmon items take 1-based pwmN file numbers (required; channel N drives `pwmN`, matching sysfs).
- **`inputs:`** (list, optional): Mix several temperature sources into one fan: each input has its own `source:` and its own curve keys (`curve:`, `gamma:`, `temperature-ranges:` or `curve-ref:`), plus its own `floor-temperature:` and `min-hold-w:`. Each input turns its source's temperature into a percentage through its own curve; the fan runs at the **highest percentage any input demands**, the common case being case fans reacting to whichever of CPU or GPU is hotter, each source with its own idea of what counts as hot. With `inputs:` present, the entry's flat `source:` / `curve-ref:` / `temperature-ranges:` / `curve:` / `gamma:` / `floor-temperature:` / `min-hold-w:` keys are a validation error: they belong on the inputs. The fan-level `min-hold-s:`, `min-fan-speed:`, `fan-offset:` and `channels:` still apply to the whole fan. The flat form (no `inputs:`) remains exactly as documented above.
- **`- source:`** (string, optional): The temperature this fan reacts to: a name from `sources:`, or a bare address `gpu:<uuid>` or `<hwmon-name>[@<device>]:tempN_input`. The file part may also be a driver-published temperature label (a `tempN_label` file's content) when it names exactly one input of that device, e.g. `k10temp:Tctl`. GPU items default to the card's own temperature.
- **`curve-ref:`** (string, optional): Name a graph from `curves:` to use as this fan's temp→% shape. Mutually exclusive with inline curve keys.
- **`curve:`** (string, optional, default step): How fan speed maps across the ranges: `step` (constant per range, `hysteresis` applies), `ramp` (straight lines between the control points), `scurve` (smoothstep S-curve per segment: slower near each control point, fastest mid-segment) or `gcurve` (power curve `frac^gamma` per segment, see `gamma`). In the eased modes each range is a control point at its `max`: the curve passes exactly through (max, fan), flat below the first and above the last point. In `step`, fan is instead the constant speed for the whole band below `max`. Anything but `step` makes speed a pure function of temperature => `hysteresis` unused. Unknown values are rejected.
- **`gamma:`** (float, optional, default 2): `gcurve` exponent only: < 1 front-loads speed (fans respond early, then ease off), > 1 back-loads it (quiet until near the top). Ignored unless `curve: gcurve`.
- **`min-fan-speed:`** (int, optional, default 0): Lowest fan speed % the daemon will ever command, in any mode. Setting to whatever % your fan cuts off/starts at prevents fans from stopping, ignoring any configured ranges. **Note: does not prevent `floor-temperature` from handing over control to firmware below the floor.**
- **`fan-offset:`** (list of int, optional): Per-fan-control percentage offsets, applied to speed after curve evaluation. Can be negative. Results are clamped to 0–100. Missing entries default to 0, extra entries give a warning.
- **`floor-temperature:`** (int, optional, default 0): Lowest temperature the daemon manages. Below it, fan control is set to auto (driver/firmware policy), and the daemon only watches the temperature; ranges are only consulted at or above the floor. Every range's `max` must therefore exceed the floor: a floor at or above the first range's `max` is rejected at validation. A floor at or above a matching `gpus:` entry's `critical-temp` is likewise rejected. Negative values are set to 0. At the default 0 the feature is disabled.
- **`min-hold-s:`** (int, optional): Minimum time in **seconds** a raised fan speed is held before it is allowed to drop. Speed increases always apply immediately; decreases are suppressed until at least this long has passed since the last increase. Each increase resets the window, preventing flapping inside the window. Negative values are set to 0.
- **`min-hold-w:`** (int, optional): Minimum power drop in **watts**, before a fan speed decrease is allowed. Complements `min-hold-s`: with stable power the raised speed is held indefinitely, suppressing sawtooth pattern. The sign is ignored: a negative value is treated as its magnitude. Validation error unless the fan's source supplies power (gpu: sources do, via NVML; hwmon sources only with a `power:` address in `sources:`).

#### Each `temperature-ranges:` entry

These keys also appear inside `inputs:` entries and inside `curves:` entries.

- **`temperature-ranges:`** (array of objects): Ordered ranges that map temperature to fan speed %. Each `max` must be greater than the previous range's. No gaps; lower bound is always the max of the previous range, with `floor-temperature` as the lowest.
- **`- max:`** (int, required): Upper bound (exclusive), ranges are half-open `[min, max)` with the lower bound derived; for the first range the lower bound is `floor-temperature`. For the last range the upper bound is unbounded: any temperature ≥ its lower bound maps to it.
- **`fan:`** (int, required): Fan speed percentage: 0–100. In `step` it is the speed for the whole band `[min, max)`; in the eased modes it is the speed at `max` (a control point the curve passes through).
- **`hysteresis:`** (int, optional): Deadband in °C to prevent fan oscillation when temperature hovers at a boundary. Applied to **both** directions unless overridden per direction.
- **`hysteresis-up:`** (int, optional): Optional per-direction override: deadband in °C applied when temperature **rises** into a hotter range. Set to `0` to make rising transitions immediate regardless of `hysteresis`. Must be ≥ 0.
- **`hysteresis-down:`** (int, optional): Optional per-direction override: deadband in °C applied when temperature **falls** into a cooler range. Set to `0` to make falling transitions immediate regardless of `hysteresis`. Must be ≥ 0.

---

***YAML gotcha:*** integers with a leading zero are parsed as octal, so `min-fan-speed: 010` means 8, not 10.

 Using consecutive ranges with the **same `fan`** can produce a constant plateau spanning both (e.g. `max: 1 and speed: 50` + `max: 47 and speed: 50` holds 50 % up to 47 °C).

All curve modes for the same ranges (`max: 30/45/60/75/80`, `fan: 15/30/50/70/80`).

![Fan curve modes](fan-curve-modes.png)

### Sample `config.yaml`:

Minimum config, one GPU controlling its own fans, everything left to default.

```yaml
fans:
  - gpu: GPU-UUID-CHANGE-ME-1
    temperature-ranges:
      - max: 35
        fan: 35
      - max: 80
        fan: 75
      - max: 84
        fan: 100
```

Or control everything with anything

```yaml
update-ms: 1500
sensor-samples: 3

sources:
   cpu:
     hwmon: k10temp
     file: temp1_input
     smoothing: median
     power: powercap:intel-rapl:0

curves:
  shared:
    temperature-ranges:
      - max: 40
        fan: 30
      - max: 80
        fan: 70
    curve: gcurve
    gamma: 1.7
  case-fans:
    curve: step
    temperature-ranges:
      - max: 50
        fan: 30
        hysteresis-up: 5
        hysteresis-down: 5
      - max: 70
        fan: 60
        hysteresis-up: 5
        hysteresis-down: 5
      - max: 90
        fan: 100

gpus:
  - uuid: GPU-UUID-1
    critical-temp: 86
    kill-processes: false
    limit-power: 425
  - uuid: GPU-UUID-2
    critical-temp: 86
    kill-processes: false
    limit-power: 350

fans:
  - gpu: GPU-UUID-1
    curve-ref: shared
    min-fan-speed: 10
    fan-offset: [-2, 1]
    min-hold-s: 60
    min-hold-w: 25
  - hwmon: it8686_80060607
    channels: [1, 2]
    source: gpu:GPU-UUID-2
    curve-ref: case-fans
    min-fan-speed: 20

# these fans listen to the CPU's temperature
  - hwmon: it8686_80060607
    channels: [3, 4]
    source: cpu
    min-fan-speed: 0
    curve: gcurve
    gamma: 3.5
    temperature-ranges:  # curve points can be defined in-line
      - max: 1           # or with curve-ref, not both
        fan: 1
      - max: 85
        fan: 45
      - max: 95
        fan: 60
# these hwmon fans listen to multiple temperatures from different sources
  - hwmon: it8686_80060607
    channels: [5, 6]
    inputs:
      - source: cpu           # the CPU's temperature curve
        curve: gcurve
        gamma: 1.7
        temperature-ranges:
          - max: 70
            fan: 30
          - max: 95
            fan: 80
      - source: gpu:GPU-UUID-1  # the GPU's temperature curve
        curve: step
        temperature-ranges:
          - max: 60
            fan: 30
          - max: 85
            fan: 100
```

### Listing GPUs (`--list-gpus`)

```
curve-commander --list-gpus
```

Prints each GPU's device index, name, UUID, fan count, current temperature, cumulative board energy (J and kWh since driver load) and supported power-limit range, then exits. Use it to find the UUIDs for your `gpus:` entries.

### Listing hwmon devices (`--list-hwmon`)

```
curve-commander --list-hwmon
```

Prints every device under `/sys/class/hwmon` exposing pwm channels or `tempN_input` file. Devices are addressed by their `name` file; every in-tree driver has one, but an out-of-tree driver without a `name` file shows up as `<unnamed>` and cannot be addressed from a config (fix the driver to publish a name). When a device has one, its `device:` line shows the bus address: that is the `<device>` discriminator when several chips share a name.

### Listing powercap domains (`--list-powercap`)

```
curve-commander --list-powercap
```

Prints every domain under `/sys/class/powercap` (RAPL and friends) as a `powercap:<domain>` address, then exits: these are the addresses a source's `power:` field takes to feed `min-hold-w:` from an energy counter.

### Auditioning fan sound (`--test-mode`)

```
curve-commander --test-mode
```

Opens an interactive TUI listing every controllable gpu and hwmon fan channel the system exposes, with their current speed% and rpm readings. Select a row with up/down, type a speed % and press Enter to put it in manual control, or step it by 1% with `+`/`-`. `a` returns the selected row to automatic control; `q` (or Ctrl-C) quits and returns every touched channel to its startup control mode. When there are more rows than fit on screen, the list scrolls to keep the selected row visible (the footer shows the visible range). Device header rows are selectable too: typing a speed, stepping with `+`/`-`, or pressing `a` on a header acts on every channel of that device at once.

### HTTP API

The daemon serves a loopback-only JSON API on `127.0.0.1:21002`.

`--port N` overrides the port and `--disable-http` turns the API off entirely.

| request                 | description                                                     |
| ----------------------- | --------------------------------------------------------------- |
| `GET /api/state`        | the live config as JSON plus the last monitoring cycle's state  |
| `GET /api/sensors`      | the enumeration flags as JSON                                   |
| `GET /api/stream`       | SSE telemetry per tick                                          |
| `POST /api/config`      | validate + apply + persist a YAML body                          |
| `POST /api/fans/manual` | manual fan override                                             |

### Validating and previewing a config (`--read-config`)

```
curve-commander --read-config < config.yaml
```

Reads a config from stdin, validates it (errors go to stderr, exit status is non-zero when invalid) and prints a fan-curve preview per `fans:` entry to stdout.
