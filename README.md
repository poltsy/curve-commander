# Nvidia Fan Control

A lightweight Linux utility for monitoring GPU temperatures and dynamically controlling NVIDIA GPU fan speeds using NVML.

## Requirements
- NVIDIA GPUs with NVML support
- NVIDIA drivers 520 or higher

## Build
```bash
go build -o nvidia-fan-control
```

## Installation
```bash
sudo mv nvidia-fan-control /usr/local/bin/
```

## Configuration
edit the file `config.json` with the following structure:
```
{
    "time_to_update": 5,
    "temperature_ranges": [
      { "min_temperature": 0,   "max_temperature": 40, "fan_speed": 30, "hysteresis": 3 },
      { "min_temperature": 40,  "max_temperature": 60, "fan_speed": 40, "hysteresis": 3 },
      { "min_temperature": 60,  "max_temperature": 80, "fan_speed": 70, "hysteresis": 3 },
      { "min_temperature": 80,  "max_temperature": 100,"fan_speed": 100,"hysteresis": 3 }
    ],
    "critical_temp": 95,
    "kill_processes": false,
    "power_limits": [
      { "gpu_index": 0, "limit_w": 250 },
      { "gpu_index": 1, "limit_w": 300 }
    ]
}
```

### Fields
| Field | Type | Required | Description |
|-------|------|----------|-------------|
| `time_to_update` | int | Yes (default: 5) | Seconds between temperature checks. Must be > 0. |
| `min_hold_time` | int | No (default: 0 = disabled) | Minimum time in **seconds** a raised fan speed is held before it is allowed to drop. Speed increases always apply immediately; decreases are suppressed until at least this long has passed since the last increase. Each increase resets the window, so a workload whose temperature keeps swinging holds the higher speed instead of ramping up and down (the acoustically less annoying option). Must be ≥ 0. Complements `hysteresis` (temperature-domain damping) with time-domain damping. |
| `temperature_ranges` | array of objects | Yes | Contiguous, non-overlapping ranges that map GPU temp to fan speed %. Each range must start where the previous one ends (`min_temperature == prev.max_temperature`). |
| `critical_temp` | int | No (default: 88) | Temperature at which emergency cooling kicks in and fans go to 100 % (and running processes are terminated if `kill_processes` is enabled). Must be > 0. When the driver exposes hardware thermal thresholds via NVML, `critical_temp` is clamped to stay below the shutdown threshold, and a warning is logged if it is at or above the slowdown threshold. Set this explicitly for your card. |
| `kill_processes` | bool | No (default: false) | When a GPU reaches `critical_temp`, terminate all compute and graphics processes using it, in addition to pinning fans to 100 %. Off by default, because killing processes can take down a desktop session. When enabled, processes get SIGTERM first, escalating to SIGKILL if they survive a 10-second grace period. |
| `power_limits` | array of objects | No | Per-GPU power limit overrides. Each entry specifies a GPU index and the desired maximum power draw in **watts**. Values outside the device's supported range are clamped automatically. Omit or leave empty to skip power management entirely. Power limits are applied once at startup and persist in the driver until the next reboot or driver reload: they are **not** reverted when the service stops or restarts. |

### Temperature Range Object
| Field | Type | Description |
|-------|------|-------------|
| `min_temperature` | int | Lower bound (inclusive). Must equal previous range's max, except for the first entry. |
| `max_temperature` | int | Upper bound (exclusive). Ranges are half-open `[min, max)`. For the last range the upper bound is unbounded: any temperature ≥ its `min_temperature` maps to it. |
| `fan_speed` | int | Fan speed percentage: 0–100. |
| `hysteresis` | int | Deadband in °C to prevent fan oscillation when temperature hovers at a boundary. Applied to **both** directions unless overridden per direction. |
| `hysteresis_up` | int | No (default: `hysteresis`) | Optional per-direction override: deadband in °C applied when temperature **rises** into a hotter range. Set to `0` to make rising transitions immediate regardless of `hysteresis`. Must be ≥ 0. |
| `hysteresis_down` | int | No (default: `hysteresis`) | Optional per-direction override: deadband in °C applied when temperature **falls** into a cooler range. Set to `0` to make falling transitions immediate regardless of `hysteresis`. Must be ≥ 0. |

### Power Limit Object
| Field | Type | Description |
|-------|------|-------------|
| `gpu_index` | int | GPU device index (0-based, as reported by NVML). Must be ≥ 0 and < total GPUs detected. |
| `limit_w` | int | Maximum power draw in **watts** (e.g., 250 = 250 W). Must be > 0. Automatically clamped to the GPU's supported min/max range.

> **Tip:** Find supported power ranges for your GPU(s) with `nvidia-smi -q -d POWER` or by checking each card in nvidia-settings.

### Passively cooled / fanless GPUs
If no GPU on the system exposes controllable fans (e.g. passively cooled cards), the tool degrades to **power-limit-only mode**: configured power limits are applied once (persisting in the driver exactly as they do in fan-control mode), then the process exits successfully with status 0. The shipped systemd unit uses `Restart=on-failure`, so a clean exit is *not* restarted so there is no restart loop. If you write your own unit with `Restart=always`, systemd will keep restarting a fanless system forever; use `Restart=on-failure` instead.

## Service
The easiest way is `sudo ./service_install.sh`: it builds, installs the binary, config, and unit, and starts the service. To set it up by hand, create `/etc/systemd/system/nvidia-fan-control.service` with the following (this is exactly the shipped [nvidia-fan-control.service](nvidia-fan-control.service); adjust `WorkingDirectory` if your config lives elsewhere):
```
[Unit]
Description=NVIDIA Fan Control - GPU fan speed manager

[Service]
Type=simple
ExecStart=/usr/local/bin/nvidia-fan-control
WorkingDirectory=/etc/nvidia-fan-control
StandardOutput=journal
StandardError=journal
Restart=on-failure
RestartSec=10

[Install]
WantedBy=multi-user.target
```
Notes:
- `Restart=on-failure`, not `Restart=always`: on a fanless system the tool exits successfully (see above), and `Restart=always` would turn that into an endless restart loop.
- No `sleep` or `nvidia-persistenced` dependency: the binary probes NVML itself at startup and retries for up to 60 s, so an early boot just waits for the driver to answer instead of guessing.

```bash
sudo systemctl daemon-reload
sudo systemctl enable nvidia-fan-control.service
sudo systemctl start nvidia-fan-control.service
sudo systemctl status nvidia-fan-control.service
```

### Check Logs
```bash
sudo journalctl -u nvidia-fan-control.service -f
```
