#!/usr/bin/env bash
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

usage() {
    cat <<'EOF'
Usage: sudo ./service_install.sh [--uninstall]

Builds and installs the curve-commander binary, config, and systemd
service.

If no existing config is found, a template config is generated from this
system's GPUs (--write-config) and the service is deliberately NOT started:
review and edit it first.

Options:
  --uninstall      Remove the installation. Config files are NEVER removed.
  -h, --help       Show this help.

Layout:
  Binary:   /usr/local/bin/curve-commander
  Config:   /etc/curve-commander/config.yaml
  Unit:     /etc/systemd/system/curve-commander.service
EOF
}

UNINSTALL=0

while [[ $# -gt 0 ]]; do
    case "$1" in
        --uninstall)
            UNINSTALL=1
            shift
            ;;
        -h|--help)
            usage
            exit 0
            ;;
        *)
            echo "error: unknown option: $1" >&2
            usage >&2
            exit 1
            ;;
    esac
done

# --- build -------------------------------------------------------------------

# Build if the binary is missing or any source/module file is newer than it,
# so re-running the installer after editing code never installs a stale binary.
if [[ "$UNINSTALL" -eq 0 ]]; then
    if [ ! -f "$SCRIPT_DIR/curve-commander" ] || \
       find "$SCRIPT_DIR" -maxdepth 1 \( -name '*.go' -o -name 'go.mod' -o -name 'go.sum' \) \
           -newer "$SCRIPT_DIR/curve-commander" -print -quit | grep -q .; then
        echo "==> Building curve-commander binary..."
        cd "$SCRIPT_DIR"
        go build -o curve-commander .
    fi
fi

# --- root check ------------------------------------------------------------------

if [[ "$(id -u)" -ne 0 ]]; then
    echo "==> Re-running as root (sudo)..."
    exec sudo -- "$0" "$@"
fi

# --- uninstall --------------------------------------------------------------------

# Older versions of this project were named nvidia_fan_control (underscore)
# and then nvidia-fan-control (hyphen). Stop and remove them on upgrade or
# uninstall, so an old daemon can't fight the new one over the fans.
LEGACY_UNITS=(nvidia-fan-control.service)
LEGACY_BINARIES=(/usr/local/bin/nvidia_fan_control /usr/local/bin/nvidia-fan-control)

legacy_present() {
    local p u
    for u in "${LEGACY_UNITS[@]}"; do
        [[ -e "/etc/systemd/system/$u" ]] && return 0
    done
    for p in "${LEGACY_BINARIES[@]}"; do
        [[ -e "$p" ]] && return 0
    done
    return 1
}

remove_legacy_names() {
    local removed=0 p u
    for u in "${LEGACY_UNITS[@]}"; do
        if [[ -e "/etc/systemd/system/$u" ]]; then
            echo "    removing legacy unit:  /etc/systemd/system/$u"
            systemctl disable --now "$u" 2>/dev/null || true
            rm -f "/etc/systemd/system/$u"
            removed=1
        fi
    done
    for p in "${LEGACY_BINARIES[@]}"; do
        if [[ -e "$p" ]]; then
            echo "    removing legacy binary: $p"
            rm -f "$p"
            removed=1
        fi
    done
    [[ "$removed" -eq 1 ]] && systemctl daemon-reload
    return 0
}

uninstall() {
    local unit="/etc/systemd/system/curve-commander.service"
    local binary="/usr/local/bin/curve-commander"
    local config_dir="/etc/curve-commander"

    local found=0
    if [[ -e "$unit" ]] || [[ -e "$binary" ]] || legacy_present; then found=1; fi

    echo "==> Checking what is installed..."
    [[ -e "$unit" ]] && echo "    unit:     $unit"
    [[ -e "$binary" ]] && echo "    binary:   $binary"
    if [[ "$found" -eq 0 ]]; then
        echo "==> Nothing to uninstall."
        return 0
    fi

    echo "==> Stopping and removing the service..."
    systemctl disable --now curve-commander.service 2>/dev/null || true
    rm -f "$unit" "$binary"
    remove_legacy_names
    systemctl daemon-reload
    echo "    installation removed."

    # Config is never removed: it holds your tuned fan curves.
    if [[ -d "$config_dir" ]]; then
        echo ""
        echo "Config was NOT removed: $config_dir/config.yaml"
        echo "Delete it manually if you really want it gone."
    fi
    echo "Uninstall complete."
}

# --- install ----------------------------------------------------------------------

if [[ "$UNINSTALL" -eq 1 ]]; then
    uninstall
    exit 0
fi

FRESH_CONFIG=0

# Upgrade from an older release: clear the old names first, so the old
# daemon isn't still running alongside the new one.
remove_legacy_names

echo "==> Installing binary to /usr/local/bin/curve-commander..."
install -Dm755 "$SCRIPT_DIR/curve-commander" /usr/local/bin/curve-commander

echo "==> Creating config directory /etc/curve-commander/..."
mkdir -p /etc/curve-commander
if [[ ! -f /etc/curve-commander/config.yaml ]]; then
    # Generate the config from the running system: UUIDs filled in, sane
    # defaults for everything else. Logs go to stderr, YAML to stdout.
    # A failed redirect still leaves an empty file behind, which later
    # installs would mistake for an existing config, so clean it up.
    if ! /usr/local/bin/curve-commander --write-config > /etc/curve-commander/config.yaml; then
        rm -f /etc/curve-commander/config.yaml
        echo "Failed to generate config.yaml (see errors above)." >&2
        exit 1
    fi
    FRESH_CONFIG=1
    echo "    config.yaml generated from this system's GPUs."
else
    echo "    config.yaml already exists, skipping to avoid overwriting."
fi

echo "==> Installing systemd service..."
install -m644 "$SCRIPT_DIR/curve-commander.service" /etc/systemd/system/curve-commander.service

echo "==> Reloading systemd daemon..."
systemctl daemon-reload

if [[ "$FRESH_CONFIG" -eq 1 ]]; then
    echo ""
    echo "First install: the service is NOT started yet."
    echo "  1. Review and edit the config (UUIDs are filled in, tune the rest):"
    echo "         /etc/curve-commander/config.yaml"
    echo "     (every option is documented in the README's Configuration section)"
    echo "  2. Start it when you're happy with it:"
    echo "         systemctl enable --now curve-commander.service"
    echo "     (or just run sudo ./service_install.sh again, it will then start the service)"
    echo "  3. Watch it work:"
    echo "         journalctl -u curve-commander.service -f"
else
    echo "==> Enabling and (re)starting curve-commander service..."
    # Clear any failed state first: the unit has a start limit, and once it
    # trips, systemd refuses starts until this is reset.
    systemctl reset-failed curve-commander.service 2>/dev/null || true
    # Restart only if it was already running, so `enable --now` doesn't
    # start it just to immediately restart it on first start.
    if systemctl is-active --quiet curve-commander.service; then
        systemctl restart curve-commander.service
    else
        systemctl enable --now curve-commander.service
    fi
    echo ""
    echo "==> Service status:"
    # `systemctl status` exits non-zero for a failed/inactive unit; the
    # install itself succeeded, so don't let that turn into a script failure.
    systemctl status curve-commander.service --no-pager || true
    echo ""
    echo "Done. View logs with: journalctl -u curve-commander.service -f"
fi
