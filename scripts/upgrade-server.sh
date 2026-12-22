#!/bin/sh

set -e

# Haloy Server Upgrade Script
# Upgrades native Linux haloy server installs managed by systemd, OpenRC, or SysVinit.
#
# The server runs two daemons:
#   haloyd      - control plane (deployments, certificates, API)
#   haloy-proxy - data plane (ports 80/443), keeps serving while haloyd restarts
#
# USAGE:
#   curl -fsSL https://sh.haloy.dev/upgrade-server.sh | sh
#       Upgrade the Haloy server. A compatible haloy-proxy keeps serving
#       without a restart. If the target haloyd requires a newer proxy
#       generation or schema, the proxy is upgraded first (brief restart).
#       Pre-split installs are migrated first.
#
#   curl -fsSL https://sh.haloy.dev/upgrade-server.sh | sh -s -- --component=proxy
#   curl -fsSL https://sh.haloy.dev/upgrade-server.sh | COMPONENT=proxy sh
#       Upgrade haloy-proxy only (brief restart). Never downgrade.

GITHUB_REPO="${GITHUB_REPO:-haloydev/haloy}"
SERVICE_NAME="${HALOYD_SERVICE_NAME:-haloyd}"
PROXY_SERVICE_NAME="${HALOY_PROXY_SERVICE_NAME:-haloy-proxy}"
SLEEP_SECONDS="${HALOY_UPGRADE_SLEEP_SECONDS:-3}"
SYSTEMD_UNIT_DIR="${HALOY_SYSTEMD_UNIT_DIR:-/etc/systemd/system}"
INIT_D_DIR="${HALOY_INIT_D_DIR:-/etc/init.d}"
PROXY_SOCKET="${HALOY_DATA_DIR:-/var/lib/haloy}/proxy/haloy-proxy.sock"

HALOYD_TMP=""
PROXY_TMP=""
BACKUP_FILE=""
BACKUP_TMP=""
HALOYD_UNIT=""
PROXY_UNIT=""
SERVICE_STOPPED=false
PROXY_STARTED=false

error_exit() {
    echo "Error: $1" >&2
    exit 1
}

warn() {
    echo "Warning: $1" >&2
}

# Compare an installed SemVer with the selected release. Numeric prerelease
# identifiers sort numerically (beta.10 > beta.9), below a final release.
compare_version() {
    LC_ALL=C awk -v installed="${1#v}" -v release="$NORM_LATEST" '
        function compare(a, b,    an, bn) {
            an = a ~ /^[0-9]+$/
            bn = b ~ /^[0-9]+$/
            if (an != bn) return an ? -1 : 1
            if (an && length(a) != length(b)) return length(a) < length(b) ? -1 : 1
            return ("x" a == "x" b) ? 0 : ("x" a < "x" b ? -1 : 1)
        }
        function parse(v, fields) {
            sub(/\+.*/, "", v)
            if (v !~ /^[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z-]+(\.[0-9A-Za-z-]+)*)?$/) exit 1
            sub(/-/, ".", v)
            return split(v, fields, /\./)
        }
        BEGIN {
            n = parse(installed, a)
            m = parse(release, b)
            for (i = 1; i <= n && i <= m; i++) {
                diff = compare(a[i], b[i])
                if (diff) break
            }
            if (!diff && n != m) diff = (n == 3 || (m != 3 && n > m)) ? 1 : -1
            print (diff < 0 ? "older" : (diff > 0 ? "newer" : "same"))
        }
    ' || error_exit "Cannot compare installed version '$1' with release '$LATEST_VERSION'."
}

require_root() {
    if [ "$(id -u)" -ne 0 ]; then
        error_exit "This script must be run as root. Run it with sudo."
    fi
}

require_command() {
    if ! command -v "$1" >/dev/null 2>&1; then
        error_exit "'$1' is required but was not found."
    fi
}

detect_init_system() {
    if [ -n "${HALOY_UPGRADE_INIT_SYSTEM:-}" ]; then
        echo "$HALOY_UPGRADE_INIT_SYSTEM"
    elif [ -d /run/systemd/system ] && command -v systemctl >/dev/null 2>&1; then
        echo "systemd"
    elif [ -f /sbin/openrc-run ] && command -v rc-service >/dev/null 2>&1; then
        echo "openrc"
    elif [ -f "$INIT_D_DIR/haloyd" ]; then
        echo "sysvinit"
    else
        echo "unknown"
    fi
}

# All service helpers take the service name as $1.
service_stop() {
    case "$INIT_SYSTEM" in
        systemd) systemctl stop "$1" ;;
        openrc) rc-service "$1" stop ;;
        sysvinit) "$INIT_D_DIR/$1" stop ;;
        *) return 1 ;;
    esac
}

service_start() {
    case "$INIT_SYSTEM" in
        systemd) systemctl start "$1" ;;
        openrc) rc-service "$1" start ;;
        sysvinit) "$INIT_D_DIR/$1" start ;;
        *) return 1 ;;
    esac
}

service_restart() {
    case "$INIT_SYSTEM" in
        systemd) systemctl restart "$1" ;;
        openrc) rc-service "$1" restart ;;
        sysvinit) "$INIT_D_DIR/$1" restart ;;
        *) return 1 ;;
    esac
}

service_is_active() {
    case "$INIT_SYSTEM" in
        systemd) systemctl is-active --quiet "$1" ;;
        openrc) rc-service "$1" status >/dev/null 2>&1 ;;
        sysvinit) "$INIT_D_DIR/$1" status >/dev/null 2>&1 ;;
        *) return 1 ;;
    esac
}

service_enable() {
    case "$INIT_SYSTEM" in
        systemd) systemctl enable "$1" >/dev/null ;;
        openrc) rc-update add "$1" default >/dev/null ;;
        sysvinit)
            if command -v update-rc.d >/dev/null 2>&1; then
                update-rc.d "$1" defaults >/dev/null
            elif command -v chkconfig >/dev/null 2>&1; then
                chkconfig --add "$1" >/dev/null
            fi
            ;;
    esac
}

service_disable() {
    case "$INIT_SYSTEM" in
        systemd) systemctl disable "$1" >/dev/null 2>&1 || true ;;
        openrc) rc-update del "$1" default >/dev/null 2>&1 || true ;;
        sysvinit)
            if command -v update-rc.d >/dev/null 2>&1; then
                update-rc.d -f "$1" remove >/dev/null 2>&1 || true
            elif command -v chkconfig >/dev/null 2>&1; then
                chkconfig --del "$1" >/dev/null 2>&1 || true
            fi
            ;;
    esac
}

file_mode() {
    if stat -c '%a' "$1" >/dev/null 2>&1; then
        stat -c '%a' "$1"
    elif stat -f '%Lp' "$1" >/dev/null 2>&1; then
        stat -f '%Lp' "$1"
    else
        return 1
    fi
}

fetch_release_tag() {
    # The releases array can be a single line. Match the first tag only.
    curl -fsSL -H "Accept: application/json" "$1" 2>/dev/null |
        awk 'match($0, /"tag_name"[[:space:]]*:[[:space:]]*"[^"]+"/) {
            tag = substr($0, RSTART, RLENGTH)
            split(tag, parts, /"/)
            print parts[4]
            exit
        }'
}

# set_bind_capability BINARY_PATH
# Binding ports 80/443 needs CAP_NET_BIND_SERVICE on non-systemd installs
# (systemd grants it via AmbientCapabilities in the unit). Normally only the
# proxy needs it; a rolled-back pre-split haloyd needs it too.
set_bind_capability() {
    if [ "$INIT_SYSTEM" = "systemd" ]; then
        return 0
    fi

    if ! command -v setcap >/dev/null 2>&1; then
        echo "setcap is required to grant CAP_NET_BIND_SERVICE on $INIT_SYSTEM installs." >&2
        return 1
    fi

    setcap cap_net_bind_service=+ep "$1"
}

# download_and_verify BINARY_BASENAME MODE
# Check the exact asset against the release manifest before executing it.
# Cache the manifest in the private lock directory for two-binary upgrades.
download_and_verify() {
    dv_name="$1"
    dv_mode="$2"
    dv_asset="${dv_name}-${OS}-${ARCH}"
    dv_base="https://github.com/${GITHUB_REPO}/releases/download/${LATEST_VERSION}"
    dv_url="$dv_base/$dv_asset"
    require_command sha256sum
    if [ ! -f "$LOCK_DIR/checksums.txt" ]; then
        curl -fsSL -o "$LOCK_DIR/checksums.txt" "$dv_base/checksums.txt" ||
            error_exit "Failed to download checksums.txt for $LATEST_VERSION."
    fi
    dv_expected=$(awk -v name="$dv_asset" '$2 == name {print $1}' "$LOCK_DIR/checksums.txt")
    if [ "${#dv_expected}" -ne 64 ]; then
        error_exit "Missing or invalid checksum for $dv_asset."
    fi
    dv_tmp=$(mktemp "${HALOYD_DIR}/.${dv_name}-upgrade.XXXXXX") || error_exit "Failed to create temp file in $HALOYD_DIR"

    echo "Downloading ${dv_name}-${OS}-${ARCH}..." >&2
    if ! curl -fsSL -o "$dv_tmp" "$dv_url"; then
        rm -f "$dv_tmp"
        error_exit "Failed to download from $dv_url"
    fi

    if ! dv_actual=$(sha256sum < "$dv_tmp") || [ "${dv_actual%% *}" != "$dv_expected" ]; then
        rm -f "$dv_tmp"
        error_exit "Checksum mismatch for $dv_asset."
    fi
    chmod "$dv_mode" "$dv_tmp" || { rm -f "$dv_tmp"; error_exit "Failed to preserve binary permissions on downloaded file"; }

    echo "Verifying download..." >&2
    if ! dv_version=$("$dv_tmp" version 2>/dev/null) || [ -z "$dv_version" ]; then
        rm -f "$dv_tmp"
        error_exit "Downloaded binary failed verification."
    fi

    if [ "${dv_version#v}" != "$NORM_LATEST" ]; then
        rm -f "$dv_tmp"
        error_exit "Downloaded binary version $dv_version does not match release $LATEST_VERSION."
    fi
    echo "Downloaded version: $dv_version" >&2

    echo "$dv_tmp"
}

# json_integer JSON FIELD
# Extracts a non-negative integer from the small, single-line metadata payloads
# emitted by the version commands. Keeping this parser local avoids requiring
# jq on production servers.
json_integer() {
    echo "$1" | sed -n "s/.*\"$2\"[[:space:]]*:[[:space:]]*\([0-9][0-9]*\).*/\1/p"
}

# read_haloyd_requirements BINARY_PATH
# Sets REQUIRED_PROXY_GENERATION and REQUIRED_PROXY_SCHEMA_VERSION.
read_haloyd_requirements() {
    if ! rh_output=$("$1" version --json 2>&1); then
        # The first split release predates --json. Only accept that specific
        # error from an installed server during a proxy-only upgrade.
        case "${2:-}:$rh_output" in
            allow-legacy:*"unknown flag: --json"*)
                REQUIRED_PROXY_GENERATION=1
                REQUIRED_PROXY_SCHEMA_VERSION=1
                return ;;
        esac
        error_exit "Could not read proxy compatibility metadata from $1."
    fi
    REQUIRED_PROXY_GENERATION=$(json_integer "$rh_output" "required_proxy_generation")
    REQUIRED_PROXY_SCHEMA_VERSION=$(json_integer "$rh_output" "required_proxy_schema_version")

    if [ -z "$REQUIRED_PROXY_GENERATION" ] || [ -z "$REQUIRED_PROXY_SCHEMA_VERSION" ]; then
        error_exit "Could not read proxy compatibility metadata from $1."
    fi
}

# read_proxy_metadata BINARY_PATH
# Sets PROXY_META_GENERATION and PROXY_META_SCHEMA_VERSION. Proxy builds from
# before structured metadata are the generation-1/schema-1 compatibility
# baseline introduced by the initial split release.
read_proxy_metadata() {
    rp_output=$("$1" version --json 2>/dev/null) || error_exit "Failed to read proxy version from $1."
    case "$rp_output" in
        \{*)
            PROXY_META_GENERATION=$(json_integer "$rp_output" "proxy_generation")
            PROXY_META_SCHEMA_VERSION=$(json_integer "$rp_output" "proxy_schema_version")
            if [ -z "$PROXY_META_GENERATION" ] || [ -z "$PROXY_META_SCHEMA_VERSION" ]; then
                error_exit "Could not read proxy compatibility metadata from $1."
            fi
            ;;
        v[0-9]* | [0-9]*)
            PROXY_META_GENERATION=1
            PROXY_META_SCHEMA_VERSION=1
            ;;
        *) error_exit "Could not read proxy compatibility metadata from $1." ;;
    esac
}

check_proxy_requirements() {
    if [ "$PROXY_META_GENERATION" -lt "$REQUIRED_PROXY_GENERATION" ]; then
        error_exit "Downloaded proxy generation $PROXY_META_GENERATION does not satisfy required generation $REQUIRED_PROXY_GENERATION."
    fi
    if [ "$PROXY_META_SCHEMA_VERSION" -lt "$REQUIRED_PROXY_SCHEMA_VERSION" ]; then
        error_exit "Downloaded proxy schema $PROXY_META_SCHEMA_VERSION does not satisfy required schema $REQUIRED_PROXY_SCHEMA_VERSION."
    fi
}

# Check the actual process, including when the binary on disk is unchanged.
# The proxy opens its control socket after binding ports 80 and 443.
verify_proxy() {
    service_is_active "$PROXY_SERVICE_NAME" ||
        error_exit "$PROXY_SERVICE_NAME is not running. Check the service and retry."
    vp_status=$(curl -fsS --max-time 5 --noproxy '*' --unix-socket "$PROXY_SOCKET" http://proxy/v1/status) ||
        error_exit "$PROXY_SERVICE_NAME is not responding on $PROXY_SOCKET."
    vp_version=$(echo "$vp_status" | sed -n 's/.*"version"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p')
    vp_generation=$(json_integer "$vp_status" generation)
    vp_schema=$(json_integer "$vp_status" schema_version)
    # Generation was absent from the original split proxy's status.
    if [ "${vp_version#v}" != "${1#v}" ] ||
       [ "${vp_generation:-1}" != "$PROXY_META_GENERATION" ] ||
       [ "$vp_schema" != "$PROXY_META_SCHEMA_VERSION" ]; then
        error_exit "Running haloy-proxy does not match the installed build ($1). Check the proxy service and retry."
    fi
}

write_proxy_systemd_unit() {
    cat > "$SYSTEMD_UNIT_DIR/haloy-proxy.service" << EOF
[Unit]
Description=Haloy Proxy
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
User=haloy
Group=haloy
ExecStart=${PROXY_PATH} serve
Restart=always
RestartSec=5
Environment=HALOY_DATA_DIR=/var/lib/haloy

# Security hardening
NoNewPrivileges=true
PrivateTmp=true
ProtectHome=true
ProtectSystem=strict
ReadWritePaths=/var/lib/haloy
CapabilityBoundingSet=CAP_NET_BIND_SERVICE
AmbientCapabilities=CAP_NET_BIND_SERVICE
ProtectKernelTunables=true
ProtectKernelModules=true
ProtectControlGroups=true
RestrictSUIDSGID=true
LimitNOFILE=65536

[Install]
WantedBy=multi-user.target
EOF
}

write_haloyd_systemd_unit() {
    cat > "$SYSTEMD_UNIT_DIR/haloyd.service" << EOF
[Unit]
Description=Haloy Daemon
After=network-online.target docker.service haloy-proxy.service
Requires=docker.service
Wants=network-online.target haloy-proxy.service

[Service]
Type=simple
User=haloy
Group=haloy
ExecStart=${HALOYD_PATH} serve
Restart=always
RestartSec=5
Environment=HALOY_DATA_DIR=/var/lib/haloy
Environment=HALOY_CONFIG_DIR=/etc/haloy

# Security hardening
NoNewPrivileges=true
PrivateTmp=true
ProtectHome=true
ProtectSystem=strict
ReadWritePaths=/var/lib/haloy
ReadOnlyPaths=/etc/haloy
ProtectKernelTunables=true
ProtectKernelModules=true
ProtectControlGroups=true
RestrictSUIDSGID=true
LimitNOFILE=65536

[Install]
WantedBy=multi-user.target
EOF
}

write_proxy_openrc_script() {
    cat > "$INIT_D_DIR/haloy-proxy" << EOF
#!/sbin/openrc-run

name="haloy-proxy"
description="Haloy Proxy"
command="${PROXY_PATH}"
command_args="serve"
command_background="yes"
command_user="haloy:haloy"
pidfile="/run/haloy-proxy/haloy-proxy.pid"
output_log="/var/log/haloy-proxy.log"
error_log="/var/log/haloy-proxy.log"

export HALOY_DATA_DIR="/var/lib/haloy"

depend() {
    need net
    after firewall
}

start_pre() {
    checkpath --directory --owner haloy:haloy --mode 0755 /run/haloy-proxy
    checkpath --file --owner haloy:haloy --mode 0644 /var/log/haloy-proxy.log
}
EOF
    chmod +x "$INIT_D_DIR/haloy-proxy"
}

# Migrated installs get the same haloyd init script as fresh installs
# (ordered after haloy-proxy; no bind capability needed anymore).
write_haloyd_openrc_script() {
    cat > "$INIT_D_DIR/haloyd" << EOF
#!/sbin/openrc-run

name="haloyd"
description="Haloy Daemon"
command="${HALOYD_PATH}"
command_args="serve"
command_background="yes"
command_user="haloy:haloy"
pidfile="/run/haloyd/haloyd.pid"
output_log="/var/log/haloyd.log"
error_log="/var/log/haloyd.log"

export HALOY_DATA_DIR="/var/lib/haloy"
export HALOY_CONFIG_DIR="/etc/haloy"

depend() {
    need net docker
    use haloy-proxy
    after firewall haloy-proxy
}

start_pre() {
    checkpath --directory --owner haloy:haloy --mode 0755 /run/haloyd
    checkpath --file --owner haloy:haloy --mode 0644 /var/log/haloyd.log
}
EOF
    chmod +x "$INIT_D_DIR/haloyd"
}

write_proxy_sysvinit_script() {
    cat > "$INIT_D_DIR/haloy-proxy" << EOF
#!/bin/sh
### BEGIN INIT INFO
# Provides:          haloy-proxy
# Required-Start:    \$network \$remote_fs
# Required-Stop:     \$network \$remote_fs
# Default-Start:     2 3 4 5
# Default-Stop:      0 1 6
# Short-Description: Haloy Proxy
### END INIT INFO

NAME="haloy-proxy"
DAEMON="${PROXY_PATH}"
DAEMON_ARGS="serve"
PIDFILE="/var/run/haloy-proxy.pid"
LOGFILE="/var/log/haloy-proxy.log"
USER="haloy"

export HALOY_DATA_DIR="/var/lib/haloy"
EOF
    append_sysvinit_runtime "$INIT_D_DIR/haloy-proxy"
}

# Migrated installs get the same haloyd init script as fresh installs
# (ordered after haloy-proxy; no bind capability needed anymore).
write_haloyd_sysvinit_script() {
    cat > "$INIT_D_DIR/haloyd" << EOF
#!/bin/sh
### BEGIN INIT INFO
# Provides:          haloyd
# Required-Start:    \$network \$remote_fs docker haloy-proxy
# Required-Stop:     \$network \$remote_fs
# Default-Start:     2 3 4 5
# Default-Stop:      0 1 6
# Short-Description: Haloy Daemon
### END INIT INFO

NAME="haloyd"
DAEMON="${HALOYD_PATH}"
DAEMON_ARGS="serve"
PIDFILE="/var/run/haloyd.pid"
LOGFILE="/var/log/haloyd.log"
USER="haloy"

export HALOY_DATA_DIR="/var/lib/haloy"
export HALOY_CONFIG_DIR="/etc/haloy"
EOF
    append_sysvinit_runtime "$INIT_D_DIR/haloyd"
}

sysvinit_launch() {
    cat << 'EOF'
    # The init script opens both files as root. Only the daemon runs as haloy.
    if ! su -s /bin/sh -c "nohup $DAEMON $DAEMON_ARGS </dev/null >&2 & echo \$!" "$USER" >"$PIDFILE" 2>>"$LOGFILE" ||
       ! kill -0 "$(cat "$PIDFILE")" 2>/dev/null; then
        rm -f "$PIDFILE"
        echo "Failed to start $NAME" >&2
        return 1
    fi
EOF
}

# Preserve local edits on already split SysVinit installs. Only replace the
# exact launch line emitted by the old installer, before restarting a daemon.
repair_sysvinit_launch() {
    # shellcheck disable=SC2016 # Match literal variables in the old init script.
    legacy='    su -s /bin/sh -c "nohup $DAEMON $DAEMON_ARGS >> $LOGFILE 2>&1 & echo \$! > $PIDFILE" "$USER"'
    if ! grep -Fqx "$legacy" "$1"; then return 0; fi
    BACKUP_TMP=$(mktemp "$1.upgrade.XXXXXX")
    cp -p "$1" "$BACKUP_TMP"
    while IFS= read -r line; do
        if [ "$line" = "$legacy" ]; then
            sysvinit_launch
        else
            printf '%s\n' "$line"
        fi
    done < "$1" > "$BACKUP_TMP"
    mv -f "$BACKUP_TMP" "$1"
    BACKUP_TMP=""
}

# Shared start/stop/status body of the SysVinit scripts. Quoted heredoc so
# nothing expands at install time.
append_sysvinit_runtime() {
    {
        cat << 'EOF'

start() {
    echo "Starting $NAME..."
    if [ -f "$PIDFILE" ] && kill -0 "$(cat "$PIDFILE")" 2>/dev/null; then
        echo "$NAME is already running"
        return 1
    fi
EOF
        sysvinit_launch
        cat << 'EOF'
    echo "$NAME started"
}

stop() {
    echo "Stopping $NAME..."
    if [ ! -f "$PIDFILE" ]; then
        echo "$NAME is not running"
        return 1
    fi
    kill "$(cat "$PIDFILE")" 2>/dev/null
    rm -f "$PIDFILE"
    echo "$NAME stopped"
}

status() {
    if [ -f "$PIDFILE" ] && kill -0 "$(cat "$PIDFILE")" 2>/dev/null; then
        echo "$NAME is running (PID: $(cat "$PIDFILE"))"
    else
        echo "$NAME is not running"
        return 1
    fi
}

case "$1" in
    start)   start ;;
    stop)    stop ;;
    restart) stop; start ;;
    status)  status ;;
    *)       echo "Usage: $0 {start|stop|restart|status}" ;;
esac
EOF
    } >> "$1"
    chmod +x "$1"
}

# Publish a backup only after the entire copy has succeeded. Back up before
# stopping the service so a full disk never forces downtime.
backup_file() {
    if [ -e "$1.backup" ]; then
        error_exit "Backup file already exists: $1.backup. Check the previous upgrade before retrying."
    fi
    if [ -f "$1" ]; then
        BACKUP_TMP=$(mktemp "$1.backup.XXXXXX")
        cp -p "$1" "$BACKUP_TMP" || error_exit "Failed to back up $1."
        mv -f "$BACKUP_TMP" "$1.backup" || error_exit "Failed to save backup of $1."
        BACKUP_TMP=""
    fi
}

# A nonempty BACKUP_FILE arms the EXIT trap for this component. Proxy and
# haloyd upgrades commit independently, with migration as one transaction.
begin_upgrade() {
    TARGET_SERVICE="$1"
    TARGET_PATH="$2"
    backup_file "$TARGET_PATH"
    BACKUP_FILE="$TARGET_PATH.backup"
    if [ "$INIT_SYSTEM" = "sysvinit" ] && [ "$MODE" != "migrate" ]; then
        repair_sysvinit_launch "$INIT_D_DIR/$TARGET_SERVICE"
    fi
}

install_proxy_service() {
    case "$INIT_SYSTEM" in
        systemd)
            daemon_unit="$SYSTEMD_UNIT_DIR/haloyd.service"
            proxy_unit="$SYSTEMD_UNIT_DIR/haloy-proxy.service"
            ;;
        *)
            daemon_unit="$INIT_D_DIR/haloyd"
            proxy_unit="$INIT_D_DIR/haloy-proxy"
            ;;
    esac
    backup_file "$daemon_unit"
    HALOYD_UNIT="$daemon_unit"
    backup_file "$proxy_unit"
    PROXY_UNIT="$proxy_unit"

    case "$INIT_SYSTEM" in
        systemd)
            write_proxy_systemd_unit
            write_haloyd_systemd_unit
            systemctl daemon-reload
            ;;
        openrc)
            write_proxy_openrc_script
            write_haloyd_openrc_script
            ;;
        sysvinit)
            write_proxy_sysvinit_script
            write_haloyd_sysvinit_script
            ;;
    esac
}

restore_unit() {
    [ -n "$1" ] || return 0
    if [ -f "$1.backup" ]; then
        mv -f "$1.backup" "$1" || warn "Failed to restore $1."
    else
        rm -f "$1" || warn "Failed to remove $1."
    fi
}

rollback() {
    echo ""
    echo "Upgrade failed, attempting rollback..."

    if [ "$PROXY_STARTED" = "true" ]; then
        # Old haloyd binds 80/443 itself; the proxy must release them first.
        service_stop "$PROXY_SERVICE_NAME" 2>/dev/null || warn "Failed to stop $PROXY_SERVICE_NAME during rollback"
        service_disable "$PROXY_SERVICE_NAME"
    fi

    if [ "$MODE" = "migrate" ]; then
        rm -f "$PROXY_PATH" || warn "Failed to remove $PROXY_PATH."
        restore_unit "$PROXY_UNIT"
        restore_unit "$HALOYD_UNIT"
        if [ "$INIT_SYSTEM" = "systemd" ]; then
            systemctl daemon-reload || warn "Failed to reload restored service definitions."
        fi
    fi

    if [ "$SERVICE_STOPPED" = "true" ]; then
        if mv -f "$BACKUP_FILE" "$TARGET_PATH"; then
            # cp -p does not preserve the capability xattr.
            if [ "$TARGET_PATH" = "$PROXY_PATH" ] || [ "$MODE" = "migrate" ]; then
                set_bind_capability "$TARGET_PATH" || warn "Failed to restore bind capability during rollback"
            fi
            echo "Restored $TARGET_SERVICE from backup"
        else
            warn "Failed to restore $TARGET_SERVICE from $BACKUP_FILE"
        fi
        service_restart "$TARGET_SERVICE" || warn "Failed to restart service during rollback"
    else
        # The original binary is still in place.
        rm -f "$BACKUP_FILE"
    fi

    echo "Rollback completed. Please check service status manually."
}

commit_upgrade() {
    BACKUP_FILE=""
    SERVICE_STOPPED=false
    PROXY_STARTED=false
    rm -f "$TARGET_PATH.backup"
    if [ -n "$HALOYD_UNIT" ]; then rm -f "$HALOYD_UNIT.backup"; fi
    if [ -n "$PROXY_UNIT" ]; then rm -f "$PROXY_UNIT.backup"; fi
}

stop_target() {
    # A signal can arrive while the service manager is stopping the daemon.
    SERVICE_STOPPED=true
    if ! service_stop "$TARGET_SERVICE"; then
        SERVICE_STOPPED=false
        error_exit "Failed to stop $TARGET_SERVICE service."
    fi
}

start_target() {
    echo "Starting $TARGET_SERVICE service..."
    service_start "$TARGET_SERVICE" || error_exit "Failed to start $TARGET_SERVICE service."
    if [ "$SLEEP_SECONDS" != "0" ]; then
        echo "Waiting for $TARGET_SERVICE to start..."
        sleep "$SLEEP_SECONDS"
    fi

    new_version=$("$TARGET_PATH" version)
    echo "$TARGET_SERVICE version: $new_version"
    if [ "${new_version#v}" != "$NORM_LATEST" ]; then
        error_exit "Installed $TARGET_SERVICE version does not match $LATEST_VERSION."
    fi
    if [ "$TARGET_PATH" = "$HALOYD_PATH" ]; then
        service_is_active "$TARGET_SERVICE" || error_exit "$TARGET_SERVICE is not running."
    fi
}

upgrade_proxy_binary() {
    if [ "$PROXY_COMPARISON" = "newer" ]; then
        error_exit "Refusing to downgrade haloy-proxy from $PROXY_CURRENT_VERSION to $LATEST_VERSION."
    fi
    proxy_mode=$(file_mode "$PROXY_PATH") || error_exit "Failed to read permissions for $PROXY_PATH"
    PROXY_TMP=$(download_and_verify haloy-proxy "$proxy_mode")
    read_proxy_metadata "$PROXY_TMP"
    check_proxy_requirements

    begin_upgrade "$PROXY_SERVICE_NAME" "$PROXY_PATH"
    echo "Stopping haloy-proxy service (traffic pauses briefly)..."
    stop_target
    mv -f "$PROXY_TMP" "$PROXY_PATH"
    PROXY_TMP=""
    set_bind_capability "$PROXY_PATH" || error_exit "Failed to grant bind capability to haloy-proxy."
    start_target
    verify_proxy "$LATEST_VERSION"
    commit_upgrade
    PROXY_CURRENT_VERSION="$LATEST_VERSION"
    echo "haloy-proxy upgrade completed successfully."
}

cleanup() {
    # Roll back on explicit errors, set -e failures and handled signals.
    trap - EXIT
    trap '' HUP INT TERM
    set +e
    if [ -n "$BACKUP_FILE" ]; then rollback; fi
    if [ -n "$BACKUP_TMP" ]; then rm -f "$BACKUP_TMP"; fi
    if [ -n "$HALOYD_TMP" ]; then rm -f "$HALOYD_TMP"; fi
    if [ -n "$PROXY_TMP" ]; then rm -f "$PROXY_TMP"; fi
    rm -f "$LOCK_DIR/checksums.txt"
    rmdir "$LOCK_DIR" || warn "Failed to remove upgrade lock at $LOCK_DIR."
}

COMPONENT="${COMPONENT:-haloyd}"
for arg in "$@"; do
    case "$arg" in
        --component=*) COMPONENT="${arg#--component=}" ;;
    esac
done
case "$COMPONENT" in
    haloyd | proxy) ;;
    *) error_exit "Unknown component '$COMPONENT' (use haloyd or proxy)" ;;
esac

echo "Starting Haloy server upgrade..."

require_root
require_command haloyd
require_command curl
require_command sed
require_command awk
require_command uname
require_command mktemp
require_command dirname
require_command stat

INIT_SYSTEM=$(detect_init_system)
case "$INIT_SYSTEM" in
    systemd | openrc | sysvinit) ;;
    *) error_exit "Could not detect a supported init system for haloyd." ;;
esac
echo "Detected init system: $INIT_SYSTEM"

OS=$(uname -s | tr '[:upper:]' '[:lower:]')
case "$OS" in
    linux) ;;
    *) error_exit "Unsupported OS: $OS. haloyd server upgrades only run on Linux." ;;
esac

ARCH=$(uname -m)
case "$ARCH" in
    x86_64) ARCH="amd64" ;;
    aarch64 | arm64) ARCH="arm64" ;;
    *) error_exit "Unsupported architecture: $ARCH" ;;
esac

HALOYD_PATH=$(command -v haloyd)
HALOYD_DIR=$(dirname "$HALOYD_PATH")
PROXY_PATH="${HALOYD_DIR}/haloy-proxy"

if [ ! -f "$HALOYD_PATH" ]; then
    error_exit "haloyd path is not a regular file: $HALOYD_PATH"
fi

if [ ! -w "$HALOYD_DIR" ]; then
    error_exit "Install directory is not writable: $HALOYD_DIR"
fi

# Both component upgrades share the same binaries and service definitions.
# mkdir is atomic and works on minimal systems without flock.
LOCK_DIR="$HALOYD_DIR/.haloy-upgrade.lock"
if ! mkdir -m 700 "$LOCK_DIR"; then
    error_exit "Cannot acquire upgrade lock at $LOCK_DIR. Check for another upgrade before removing a stale lock."
fi
trap cleanup EXIT
trap 'exit 1' HUP INT TERM

# Pre-split installs have no haloy-proxy: migrate by installing it first.
MODE="$COMPONENT"
if [ ! -f "$PROXY_PATH" ]; then
    MODE="migrate"
fi

echo "Checking for updates..."
LATEST_VERSION=$(fetch_release_tag "https://api.github.com/repos/${GITHUB_REPO}/releases/latest")

if [ -z "$LATEST_VERSION" ]; then
    echo "No stable release found, checking for prereleases..."
    LATEST_VERSION=$(fetch_release_tag "https://api.github.com/repos/${GITHUB_REPO}/releases?per_page=1")
fi

if [ -z "$LATEST_VERSION" ]; then
    error_exit "Could not determine latest version from GitHub."
fi

echo "Latest version: $LATEST_VERSION"
NORM_LATEST=${LATEST_VERSION#v}

if [ "$MODE" != "migrate" ]; then
    PROXY_CURRENT_VERSION=$("$PROXY_PATH" version)
    PROXY_COMPARISON=$(compare_version "$PROXY_CURRENT_VERSION")
    read_proxy_metadata "$PROXY_PATH"
fi

if [ "$MODE" = "proxy" ]; then
    echo "Current haloy-proxy version: $PROXY_CURRENT_VERSION"
    read_haloyd_requirements "$HALOYD_PATH" allow-legacy
    if [ "$PROXY_COMPARISON" = "older" ] ||
       [ "$PROXY_META_GENERATION" -lt "$REQUIRED_PROXY_GENERATION" ] ||
       [ "$PROXY_META_SCHEMA_VERSION" -lt "$REQUIRED_PROXY_SCHEMA_VERSION" ]; then
        upgrade_proxy_binary
    else
        verify_proxy "$PROXY_CURRENT_VERSION"
        echo "haloy-proxy is already running $PROXY_CURRENT_VERSION. No upgrade needed."
    fi
    echo "Haloy server upgrade completed successfully!"
    exit 0
fi

CURRENT_MODE=$(file_mode "$HALOYD_PATH") || error_exit "Failed to read permissions for $HALOYD_PATH"
CURRENT_VERSION=$("$HALOYD_PATH" version)
echo "Current haloyd version: $CURRENT_VERSION"
HALOYD_COMPARISON=$(compare_version "$CURRENT_VERSION")
if [ "$HALOYD_COMPARISON" = "newer" ] && [ "$MODE" = "migrate" ]; then
    error_exit "Refusing to downgrade haloyd from $CURRENT_VERSION to $LATEST_VERSION during migration."
fi

if [ "$HALOYD_COMPARISON" = "older" ] || [ "$MODE" = "migrate" ]; then
    HALOYD_TMP=$(download_and_verify haloyd "$CURRENT_MODE")
    read_haloyd_requirements "$HALOYD_TMP"
else
    read_haloyd_requirements "$HALOYD_PATH"
fi

if [ "$MODE" = "migrate" ]; then
    echo "haloy-proxy is not installed yet: migrating to the split proxy setup."
    echo "Ports 80/443 move from haloyd to haloy-proxy. Expect a few seconds of downtime."

    # Validate both downloads and back up haloyd before changing the install.
    PROXY_TMP=$(download_and_verify haloy-proxy "$CURRENT_MODE")
    read_proxy_metadata "$PROXY_TMP"
    check_proxy_requirements
    begin_upgrade "$SERVICE_NAME" "$HALOYD_PATH"
    echo "Installing haloy-proxy binary and service..."
    mv -f "$PROXY_TMP" "$PROXY_PATH"
    PROXY_TMP=""
    set_bind_capability "$PROXY_PATH" || error_exit "Failed to grant bind capability to haloy-proxy."
    install_proxy_service

    # Minimize the interval between releasing and rebinding ports 80/443.
    echo "Stopping haloyd service..."
    stop_target
    echo "Starting haloy-proxy service..."
    PROXY_STARTED=true
    service_start "$PROXY_SERVICE_NAME" || error_exit "Failed to start haloy-proxy service."
    service_enable "$PROXY_SERVICE_NAME"
    PROXY_CURRENT_VERSION="$LATEST_VERSION"
else
    echo "Proxy compatibility: generation ${PROXY_META_GENERATION}/${REQUIRED_PROXY_GENERATION}, schema ${PROXY_META_SCHEMA_VERSION}/${REQUIRED_PROXY_SCHEMA_VERSION}"
    if [ "$PROXY_META_GENERATION" -lt "$REQUIRED_PROXY_GENERATION" ] ||
       [ "$PROXY_META_SCHEMA_VERSION" -lt "$REQUIRED_PROXY_SCHEMA_VERSION" ]; then
        echo "haloy-proxy is below the target server requirements; upgrading it first."
        upgrade_proxy_binary
    else
        verify_proxy "$PROXY_CURRENT_VERSION"
        echo "haloy-proxy is compatible; leaving it running."
        if [ "$PROXY_COMPARISON" = "older" ]; then
            echo "Note: haloy-proxy is running $PROXY_CURRENT_VERSION (release is $LATEST_VERSION)."
            echo "      It is compatible, but it will not pick up proxy changes from newer releases."
            echo "      To upgrade it (brief traffic pause): curl -fsSL https://sh.haloy.dev/upgrade-server.sh | sh -s -- --component=proxy"
        fi
    fi

    if [ "$HALOYD_COMPARISON" != "older" ]; then
        service_is_active "$SERVICE_NAME" || error_exit "$SERVICE_NAME is not running."
        echo "haloyd is already running $CURRENT_VERSION. No upgrade needed."
        echo "Haloy server upgrade completed successfully!"
        exit 0
    fi

    begin_upgrade "$SERVICE_NAME" "$HALOYD_PATH"
    echo "Stopping haloyd service (haloy-proxy keeps serving traffic)..."
    stop_target
fi

echo "Installing new haloyd binary..."
mv -f "$HALOYD_TMP" "$HALOYD_PATH"
HALOYD_TMP=""
start_target
verify_proxy "$PROXY_CURRENT_VERSION"
commit_upgrade

echo ""
echo "Haloy server upgrade completed successfully!"
if [ "$MODE" = "migrate" ]; then
    echo "Future haloyd upgrades will not interrupt traffic."
    echo "To upgrade the proxy itself later: curl -fsSL https://sh.haloy.dev/upgrade-server.sh | sh -s -- --component=proxy"
fi
