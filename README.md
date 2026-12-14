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
edit the file `config.json` with the following structure
```
{
    "time_to_update": 5,
    "temperature_ranges": [
      { "min_temperature": 0, "max_temperature": 40, "fan_speed": 30, "hysteresis": 3 },
      { "min_temperature": 40, "max_temperature": 60, "fan_speed": 40, "hysteresis": 3 },
      { "min_temperature": 60, "max_temperature": 80, "fan_speed": 70, "hysteresis": 3 },
      { "min_temperature": 80, "max_temperature": 100, "fan_speed": 100, "hysteresis": 3 },
      { "min_temperature": 100, "max_temperature": 200, "fan_speed": 100, "hysteresis": 0 }
    ]
  }
```

## Service
```bash
sudo nano /etc/systemd/system/nvidia-fan-control.service
```
update WorkingDirectory and set the path to your config file
```
[Unit]
Description=NVIDIA Fan Control Service
After=network.target

[Service]
ExecStart=/usr/bin/sudo /usr/local/bin/nvidia-fan-control
WorkingDirectory=/path/to/your/config
StandardOutput=journal
StandardError=journal
Restart=always
User=root
Group=root

[Install]
WantedBy=multi-user.target
```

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
