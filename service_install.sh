#!/usr/bin/env bash
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

# --- installed layout ---------------------------------------------------------

AGENT_BIN=/usr/local/bin/curve-commander-agent
DAEMON_BIN=/usr/local/bin/curve-commander
AGENT_UNIT=curve-commander-agent.service
SYSTEM_DAEMON_UNIT=curve-commander.service
USER_DAEMON_UNIT=curve-commander-user.service
SYSTEM_USER=curve-commander
CONFIG_DIR=/etc/curve-commander

usage() {
    cat <<'EOF'
Usage: sudo ./service_install.sh [--system | --user NAME] [--uninstall]

Builds and installs curve-commander in its split-daemon form:

  * curve-commander-agent (this unit: root, system service) is the only
    process that touches NVML/hwmon; the daemon does every read and write
    through its Unix socket.
  * The curve-commander daemon (config, curves, monitoring loop) runs
    unprivileged, in one of two modes:

  --system     Installs the daemon as the dedicated system user
               'curve-commander' (created if missing) via the system unit
               curve-commander.service (User=curve-commander).
               Note: the critical-temp "kill GPU processes" feature is off
               by default and could not signal other users' processes from
               this mode anyway.

  (no flag)    Installs the daemon as a user-level systemd service for
               the invoking user ($SUDO_USER, or --user NAME when that
               can't be detected) and asks whether lingering should be
               enabled so it keeps running without a login session.
               The user mode config lives in
               ~/.config/curve-commander/, not /etc/.

The root agent is installed in both modes. Switching modes removes the
other mode's daemon unit, so two daemons never talk to the agent socket
at the same time.

Options:
  --system       Install the daemon as the curve-commander system user.
  --user NAME    User mode: install the user-level daemon for NAME,
                 instead of the user detected via sudo ($SUDO_USER).
  --uninstall    Remove all installed units and both binaries (whichever
                 modes are present). Config files are NEVER removed.
  -h, --help     Show this help.

Layout:
  Binaries:  /usr/local/bin/curve-commander        (daemon, unprivileged)
             /usr/local/bin/curve-commander-agent   (root agent)
  Config:    /etc/curve-commander/config.yaml
  Units:     curve-commander-agent.service      (system, both modes)
             curve-commander.service             (system mode, --system)
             curve-commander-user.service        (user mode, in the user's
                                                 ~/.config/systemd/user/)
EOF
}

SYSTEM=0
UNINSTALL=0
USER_OPT=""

while [[ $# -gt 0 ]]; do
    case "$1" in
        --system)
            SYSTEM=1
            shift
            ;;
        --user)
            [[ $# -ge 2 ]] || { echo "error: --user needs a username" >&2; exit 1; }
            USER_OPT="$2"
            shift 2
            ;;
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

if [[ "$SYSTEM" -eq 1 && -n "$USER_OPT" ]]; then
    echo "error: --user and --system are mutually exclusive" >&2
    exit 1
fi

# --- build -------------------------------------------------------------------

# Build both binaries if either is missing or any file the build consumes is
# newer than them, so re-running the installer after editing code never
# installs a stale binary. Consumed inputs: *.go, go.mod/go.sum, and the
# go:embed-ed daemon/frontend/ assets (deeper than maxdepth 2 and not .go,
# so they need their own path match). (go build -o, not go build ./agent:
# the output name would collide with the package directory.)
needs_build=0
for b in curve-commander curve-commander-agent; do
    if [ ! -f "$SCRIPT_DIR/$b" ] || \
       find "$SCRIPT_DIR" -name .git -prune -o \
           \( -name '*.go' -o -name 'go.mod' -o -name 'go.sum' -o -path '*/frontend/*' \) \
           -newer "$SCRIPT_DIR/$b" -print -quit | grep -q .; then
        needs_build=1
        break
    fi
done
if [[ "$needs_build" -eq 1 && "$UNINSTALL" -eq 0 ]]; then
    echo "==> Building curve-commander + curve-commander-agent..."
    cd "$SCRIPT_DIR"
    go build -o curve-commander ./daemon
    go build -o curve-commander-agent ./agent
fi

# --- root check ------------------------------------------------------------------

if [[ "$(id -u)" -ne 0 ]]; then
    echo "==> Re-running as root (sudo)..."
    exec sudo -- "$0" "$@"
fi

# --- mode selection ------------------------------------------------------------------

# Which daemon mode to install (install path only; uninstall cleans up both).
# DAEMON_USER is the user the user-mode daemon runs as: --user wins, else
# the invoking user sudo saw.
DAEMON_USER="${USER_OPT:-${SUDO_USER:-}}"
if [[ "$SYSTEM" -eq 1 ]]; then
    MODE=system
    DAEMON_USER="$SYSTEM_USER"
elif [[ "$UNINSTALL" -eq 0 ]]; then
    # Without --system the daemon runs as the real (pre-sudo) user.
    if [[ -z "$DAEMON_USER" || "$DAEMON_USER" == "root" ]]; then
        echo "error: user mode needs the invoking user: run as a normal user with" >&2
        echo "       sudo (so \$SUDO_USER is set), pass --user NAME, or use" >&2
        echo "       --system to install the daemon as the 'curve-commander' system user." >&2
        exit 1
    fi
    if ! id -u "$DAEMON_USER" >/dev/null 2>&1; then
        echo "error: no such user: $DAEMON_USER" >&2
        exit 1
    fi
    MODE=user
    # User mode keeps its config in the user's own ~/.config: the daemon
    # needs no write permission to /etc/.
    CONFIG_DIR="$(getent passwd "$DAEMON_USER" | cut -d: -f6)/.config/curve-commander"
fi

# --- legacy + mode-switch cleanup -----------------------------------------------------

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

# systemctl --user for another user: works when that user's systemd manager
# is running (session open, or lingering enabled). Failures propagate to the
# caller, which decides whether they matter.
systemd_user() {
    local u="$1"; shift
    local uid
    uid="$(id -u "$u" 2>/dev/null)" || return 0
    sudo -u "$u" XDG_RUNTIME_DIR="/run/user/$uid" systemctl --user "$@"
}

# Stop and remove every user-level daemon unit found under /home. Called on
# mode switches and on user-mode install, so exactly one daemon ever talks to
# the agent socket.
remove_all_user_mode_units() {
    local found=0 h u unit
    for h in /home/*; do
        unit="$h/.config/systemd/user/$USER_DAEMON_UNIT"
        [[ -e "$unit" ]] || continue
        u="$(basename "$h")"
        echo "==> Removing user-level daemon unit for '$u' (one daemon at a time)..."
        systemd_user "$u" disable --now "$USER_DAEMON_UNIT" 2>/dev/null || true
        rm -f "$unit"
        systemd_user "$u" daemon-reload 2>/dev/null || true
        found=1
    done
    [[ "$found" -eq 1 ]] && echo "    ...removed."
    return 0
}

# Stop and remove the system-mode daemon unit, if present.
remove_system_daemon_unit() {
    local unit="/etc/systemd/system/$SYSTEM_DAEMON_UNIT"
    [[ -e "$unit" ]] || return 0
    echo "==> Removing system-mode daemon unit (one daemon at a time)..."
    systemctl disable --now "$SYSTEM_DAEMON_UNIT" 2>/dev/null || true
    rm -f "$unit"
    systemctl daemon-reload
    echo "    ...removed."
}

# --- uninstall --------------------------------------------------------------------

uninstall() {
    local found=0 h u unit uid linger_note=0

    echo "==> Checking what is installed..."

    # User-mode daemon(s): stop and remove from every home directory that has
    # one, whichever user installed it.
    for h in /home/*; do
        unit="$h/.config/systemd/user/$USER_DAEMON_UNIT"
        [[ -e "$unit" ]] || continue
        u="$(basename "$h")"
        echo "    user-mode daemon unit: $unit"
        uid="$(id -u "$u" 2>/dev/null)" || true
        if [[ -n "$uid" ]]; then
            systemd_user "$u" disable --now "$USER_DAEMON_UNIT" 2>/dev/null || true
            systemd_user "$u" daemon-reload 2>/dev/null || true
        fi
        rm -f "$unit"
        found=1
        [[ "$u" == "$DAEMON_USER" ]] && linger_note=1
    done
    if [[ "$linger_note" -eq 1 ]]; then
        echo "    (note: lingering may still be enabled for '$DAEMON_USER'; disable with: sudo loginctl disable-linger $DAEMON_USER)"
    fi

    for unit in "/etc/systemd/system/$SYSTEM_DAEMON_UNIT" "/etc/systemd/system/$AGENT_UNIT"; do
        if [[ -e "$unit" ]]; then
            echo "    system unit:        $unit"
            systemctl disable --now "$(basename "$unit")" 2>/dev/null || true
            rm -f "$unit"
            found=1
        fi
    done

    for unit in "$AGENT_BIN" "$DAEMON_BIN"; do
        [[ -e "$unit" ]] && { echo "    binary:             $unit"; rm -f "$unit"; found=1; }
    done

    remove_legacy_names

    if [[ "$found" -eq 0 ]]; then
        echo "==> Nothing to uninstall."
        return 0
    fi

    systemctl daemon-reload
    echo "    installation removed."

    # Config is never removed: it holds your tuned fan curves.
    if [[ -d "$CONFIG_DIR" ]]; then
        echo ""
        echo "Config was NOT removed: $CONFIG_DIR/config.yaml"
        echo "Delete it manually if you really want it gone."
    fi
    # user-mode installs keep their config under the user's home
    for h in /home/*; do
        if [[ -d "$h/.config/curve-commander" ]]; then
            echo "User-mode config was NOT removed: $h/.config/curve-commander/config.yaml"
            echo "Delete it manually if you really want it gone."
        fi
    done
    # The curve-commander system user is left in place too: removing users
    # from a script is asking for trouble.
    if id -u "$SYSTEM_USER" >/dev/null 2>&1; then
        echo "System user '$SYSTEM_USER' was left in place; remove it manually if you want it gone."
    fi
    echo "Uninstall complete."
}

if [[ "$UNINSTALL" -eq 1 ]]; then
    uninstall
    exit 0
fi

# --- install ----------------------------------------------------------------------

# in system mode create the daemon's user before the agent starts
if [[ "$MODE" == "system" ]] && ! id -u "$SYSTEM_USER" >/dev/null 2>&1; then
    echo "==> Creating system user '$SYSTEM_USER'..."
    useradd --system --shell /usr/sbin/nologin "$SYSTEM_USER"
fi

remove_legacy_names

# One daemon at a time: drop the other mode's daemon unit before installing.
if [[ "$MODE" == "system" ]]; then
    remove_all_user_mode_units
else
    remove_system_daemon_unit
    remove_all_user_mode_units
fi

# 1. Root agent: installed and started first, because the daemon binary
#    needs it running for --write-config (GPU UUIDs, hwmon scan) below.
echo "==> Installing agent binary to $AGENT_BIN..."
install -Dm755 "$SCRIPT_DIR/curve-commander-agent" "$AGENT_BIN"

echo "==> Installing agent unit..."
install -m644 "$SCRIPT_DIR/$AGENT_UNIT" "/etc/systemd/system/$AGENT_UNIT"
if [[ "$MODE" != "system" ]]; then
    # User-mode daemon connects as the installing user, not 'curve-commander':
    # tell the agent to restrict the socket to that user instead.
    sed -i "s|^ExecStart=.*|ExecStart=$AGENT_BIN -socket-user $DAEMON_USER|" "/etc/systemd/system/$AGENT_UNIT"
fi
systemctl daemon-reload
systemctl reset-failed "$AGENT_UNIT" 2>/dev/null || true
if systemctl is-active --quiet "$AGENT_UNIT"; then
    systemctl restart "$AGENT_UNIT"
else
    systemctl enable --now "$AGENT_UNIT"
fi

# 2. Daemon binary (unprivileged in both modes).
echo "==> Installing daemon binary to $DAEMON_BIN..."
install -Dm755 "$SCRIPT_DIR/curve-commander" "$DAEMON_BIN"

# 3. Config: generated from this system's GPUs, with the agent already
#    running so --write-config can read the hardware.
echo "==> Creating config directory $CONFIG_DIR/..."
mkdir -p "$CONFIG_DIR"
if [[ ! -f "$CONFIG_DIR/config.yaml" ]]; then
    # Logs go to stderr, YAML to stdout. A failed redirect still leaves an
    # empty file behind, which later installs would mistake for an existing
    # config, so clean it up.
    if ! "$DAEMON_BIN" --write-config > "$CONFIG_DIR/config.yaml"; then
        rm -f "$CONFIG_DIR/config.yaml"
        echo "Failed to generate config.yaml (see errors above)." >&2
        exit 1
    fi
    echo "    config.yaml generated from this system's hardware."
else
    echo "    config.yaml already exists, skipping to avoid overwriting."
fi
if [[ "$MODE" == "user" ]]; then
    # Generated as root (the agent socket needs root): hand it to the user.
    chown "$DAEMON_USER:" "$CONFIG_DIR" "$CONFIG_DIR/config.yaml"
fi

# 4. The daemon itself, per mode.
if [[ "$MODE" == "system" ]]; then
    echo "==> Installing system daemon unit (User=$SYSTEM_USER)..."
    install -m644 "$SCRIPT_DIR/$SYSTEM_DAEMON_UNIT" "/etc/systemd/system/$SYSTEM_DAEMON_UNIT"
    systemctl daemon-reload
    systemctl reset-failed "$SYSTEM_DAEMON_UNIT" 2>/dev/null || true
    if systemctl is-active --quiet "$SYSTEM_DAEMON_UNIT"; then
        systemctl restart "$SYSTEM_DAEMON_UNIT"
    else
        systemctl enable --now "$SYSTEM_DAEMON_UNIT"
    fi
else
    home="$(getent passwd "$DAEMON_USER" | cut -d: -f6)"
    unit_dir="$home/.config/systemd/user"
    echo "==> Installing user-level daemon unit for '$DAEMON_USER'..."
    install -Dm644 -o "$DAEMON_USER" "$SCRIPT_DIR/$USER_DAEMON_UNIT" "$unit_dir/$USER_DAEMON_UNIT"
    # The shipped unit points at /etc/curve-commander (system mode layout):
    # user mode reads its config from ~/.config/curve-commander/ instead.
    sed -i "s|^WorkingDirectory=.*|WorkingDirectory=$CONFIG_DIR|" "$unit_dir/$USER_DAEMON_UNIT"
    systemd_user "$DAEMON_USER" daemon-reload 2>/dev/null || true
    systemd_user "$DAEMON_USER" reset-failed "${USER_DAEMON_UNIT%.service}" 2>/dev/null || true
    # The user manager may not be running yet (fresh boot, no session): the
    # enable below then fails, and the warning tells the user how to recover.
    systemd_user "$DAEMON_USER" enable --now "${USER_DAEMON_UNIT%.service}" || {
        echo "    warning: could not reach '$DAEMON_USER's systemd manager;" >&2
        echo "             start it by logging in once, then re-run this script." >&2
    }
    # Lingering: without it the user unit dies with the last login session.
    if [[ "$(loginctl show-user "$DAEMON_USER" -p Linger --value 2>/dev/null || echo no)" != "yes" ]]; then
        if [[ -t 0 ]]; then
            read -r -p "==> Enable lingering for '$DAEMON_USER' so the daemon runs without a login? [Y/n] " reply
            case "${reply,,}" in
                n|N|no|NO) loginctl disable-linger "$DAEMON_USER" 2>/dev/null || true ;;
                *)          loginctl enable-linger "$DAEMON_USER" ;;
            esac
        else
            loginctl enable-linger "$DAEMON_USER" 2>/dev/null || true
        fi
    fi
fi

echo ""
echo "==> Agent status:"
systemctl status "$AGENT_UNIT" --no-pager || true
if [[ "$MODE" == "system" ]]; then
    echo ""
    echo "==> Daemon status:"
    systemctl status "$SYSTEM_DAEMON_UNIT" --no-pager || true
    echo ""
    echo "Done. View logs with: journalctl -u $SYSTEM_DAEMON_UNIT -f"
else
    echo ""
    echo "Done. View logs with: journalctl --user -u $USER_DAEMON_UNIT -f (as '$DAEMON_USER')"
fi
