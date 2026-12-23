#!/bin/sh
# Haloy Daemon (haloyd) Installation Script
#
# This script downloads and installs the haloyd daemon on Linux servers.
# It creates a dedicated haloy user, installs the systemd/OpenRC service,
# and starts the daemon.
#
# USAGE:
#   curl -fsSL https://sh.haloy.dev/install-haloyd.sh | sudo sh
#
# OPTIONS:
#   --version=VERSION   - Install specific version (default: latest)
#   --skip-start        - Don't start the service after installation
#   --skip-docker-install - Skip automatic Docker installation
#   --api-domain=DOMAIN - Set API domain during init
#
# Environment variables (alternative):
#   VERSION=v0.1.0          - Install specific version (default: latest)
#   SKIP_START=true         - Don't start the service after installation
#   SKIP_DOCKER_INSTALL=true - Skip automatic Docker installation
#   API_DOMAIN=...          - Set API domain during init
#
# PREREQUISITES:
#   - Linux (Ubuntu, Debian, CentOS, RHEL, Fedora, Alpine)
#   - Root privileges (sudo)
#   - Docker (will be installed automatically if not present)
#
# MORE INFO: https://haloy.dev/docs/server-installation

set -e

# --- Parse arguments ---
for arg in "$@"; do
    case "$arg" in
        --version=*)
            VERSION="${arg#--version=}"
            ;;
        --skip-start)
            SKIP_START=true
            ;;
        --skip-docker-install)
            SKIP_DOCKER_INSTALL=true
            ;;
        --api-domain=*)
            API_DOMAIN="${arg#--api-domain=}"
            ;;
    esac
done

# --- Colors and output helpers ---
setup_colors() {
    if [ -t 1 ] && command -v tput >/dev/null 2>&1; then
        GREEN=$(tput setaf 2)
        YELLOW=$(tput setaf 3)
        RED=$(tput setaf 1)
        BLUE=$(tput setaf 4)
        BOLD=$(tput bold)
        RESET=$(tput sgr0)
    else
        GREEN="" YELLOW="" RED="" BLUE="" BOLD="" RESET=""
    fi
}

STEP=0
TOTAL_STEPS=8

step() {
    STEP=$((STEP + 1))
    printf "\n${BLUE}[%d/%d]${RESET} ${BOLD}%s${RESET}\n" "$STEP" "$TOTAL_STEPS" "$1"
}

success() {
    printf "  ${GREEN}✓${RESET} %s\n" "$1"
}

warn() {
    printf "  ${YELLOW}!${RESET} %s\n" "$1" >&2
}

error() {
    printf "  ${RED}✗${RESET} %s\n" "$1" >&2
}

error_exit() {
    error "$1"
    if [ -n "$2" ]; then
        echo ""
        echo "  Troubleshooting:"
        shift
        for hint in "$@"; do
            echo "    - $hint"
        done
    fi
    echo ""
    echo "  Documentation: https://haloy.dev/docs/server-installation"
    exit 1
}

# --- Detect download tool ---
if command -v curl >/dev/null 2>&1; then
    FETCH="curl"
elif command -v wget >/dev/null 2>&1; then
    FETCH="wget"
else
    echo "Error: either 'curl' or 'wget' is required but neither is installed." >&2
    echo "Install one with your package manager, e.g.: apt install -y curl" >&2
    exit 1
fi

fetch() {
    if [ "$FETCH" = "curl" ]; then
        curl -fsSL "$1"
    else
        wget -qO- "$1"
    fi
}

fetch_to_file() {
    if [ "$FETCH" = "curl" ]; then
        curl -fSL -o "$2" "$1"
    else
        wget -q -O "$2" "$1"
    fi
}

# --- Public IP detection ---
detect_public_ip() {
    if [ "$FETCH" = "curl" ]; then
        curl -sS --max-time 5 https://api.ipify.org 2>/dev/null || echo ""
    else
        wget -qO- --timeout=5 https://api.ipify.org 2>/dev/null || echo ""
    fi
}

# --- Init system detection ---
detect_init_system() {
    if [ -d /run/systemd/system ]; then
        echo "systemd"
    elif [ -f /sbin/openrc-run ]; then
        echo "openrc"
    elif [ -d /etc/init.d ] && [ ! -d /run/systemd/system ]; then
        echo "sysvinit"
    else
        echo "unknown"
    fi
}

# --- Docker installation ---
install_docker() {
    # Fedora 43+ uses dnf5 where older config-manager flags can break.
    # Install Docker via repofile to avoid dnf4/dnf5 CLI differences.
    if [ -f /etc/os-release ]; then
        DISTRO_ID=$(sed -n 's/^ID=//p' /etc/os-release | head -n 1 | tr -d '"')
        if [ "$DISTRO_ID" = "fedora" ]; then
            dnf remove -y docker docker-client docker-client-latest docker-common \
                docker-latest docker-latest-logrotate docker-logrotate docker-selinux \
                docker-engine-selinux docker-engine 2>/dev/null || true
            dnf install -y dnf-plugins-core
            fetch_to_file "https://download.docker.com/linux/fedora/docker-ce.repo" "/etc/yum.repos.d/docker-ce.repo"
            dnf install -y docker-ce docker-ce-cli containerd.io docker-buildx-plugin docker-compose-plugin
            if command -v systemctl >/dev/null 2>&1; then
                systemctl enable docker
                systemctl start docker
            fi
            return 0
        fi
    fi

    fetch https://sh.haloy.dev/install-docker.sh | sh || return 1
}

# --- Main installation ---
main() {
    setup_colors

    echo ""
    echo "=============================================="
    echo "  ${BOLD}Haloy Server Installation${RESET}"
    echo "=============================================="

    # Check root
    if [ "$(id -u)" -ne 0 ]; then
        error_exit "This script must be run as root" \
            "Run with: sudo sh install-haloyd.sh" \
            "Or: curl -fsSL https://sh.haloy.dev/install-haloyd.sh | sudo sh"
    fi

    for cmd in sed awk uname; do
        if ! command -v "$cmd" >/dev/null 2>&1; then
            error_exit "'$cmd' is required but not installed" \
                "Install it with your package manager, e.g.: apt install -y $cmd"
        fi
    done

    # --- Step 1: Detect system ---
    step "Detecting system configuration"

    OS=$(uname -s)
    case "$OS" in
        Linux*)
            success "OS: Linux"
            ;;
        *)
            error_exit "Unsupported OS: $OS" \
                "haloyd only runs on Linux servers" \
                "Use 'haloy' (client CLI) on macOS/Windows to manage remote servers"
            ;;
    esac

    ARCH=$(uname -m)
    case "$ARCH" in
        x86_64)
            ARCH="amd64"
            success "Architecture: amd64 (x86_64)"
            ;;
        arm64|aarch64)
            ARCH="arm64"
            success "Architecture: arm64"
            ;;
        *)
            error_exit "Unsupported architecture: $ARCH" \
                "Haloy supports amd64 (x86_64) and arm64 only"
            ;;
    esac

    INIT_SYSTEM=$(detect_init_system)
    success "Init system: $INIT_SYSTEM"

    # --- Step 2: Check prerequisites ---
    step "Checking prerequisites"

    # Check Docker
    if ! command -v docker >/dev/null 2>&1; then
        if [ "$SKIP_DOCKER_INSTALL" = "true" ]; then
            error_exit "Docker is not installed" \
                "Install Docker manually: curl -fsSL https://sh.haloy.dev/install-docker.sh | sh" \
                "Or remove SKIP_DOCKER_INSTALL to install automatically"
        else
            warn "Docker is not installed - installing automatically"
            install_docker || error_exit "Failed to install Docker"
            success "Docker installed"
        fi
    fi
    DOCKER_VERSION=$(docker --version 2>/dev/null | awk '{print $3}' | tr -d ',')
    success "Docker: $DOCKER_VERSION"

    # Check Docker daemon is running
    if ! docker info >/dev/null 2>&1; then
        error_exit "Docker daemon is not running" \
            "Start Docker with: systemctl start docker" \
            "Or: service docker start"
    fi
    success "Docker daemon: running"

    # Check disk space (at least 500MB free in /var/lib)
    AVAILABLE_MB=$(df -m /var/lib 2>/dev/null | tail -1 | awk '{print $4}')
    if [ -n "$AVAILABLE_MB" ] && [ "$AVAILABLE_MB" -lt 500 ]; then
        warn "Low disk space: ${AVAILABLE_MB}MB available (500MB+ recommended)"
    else
        success "Disk space: ${AVAILABLE_MB}MB available"
    fi

    # --- Step 3: Create haloy user ---
    step "Creating haloy system user"

    if id "haloy" >/dev/null 2>&1; then
        success "User 'haloy' already exists"
    else
        useradd --system --shell /sbin/nologin --home-dir /var/lib/haloy --no-create-home haloy 2>/dev/null || \
        useradd -r -s /bin/false -d /var/lib/haloy haloy 2>/dev/null || \
        adduser -S -D -H -h /var/lib/haloy -s /sbin/nologin haloy 2>/dev/null
        success "Created system user 'haloy'"
    fi

    # Add haloy to docker group
    if getent group docker >/dev/null 2>&1; then
        usermod -aG docker haloy 2>/dev/null || adduser haloy docker 2>/dev/null || true
        success "Added 'haloy' to docker group"
    else
        warn "Docker group not found - haloy may not be able to access Docker"
    fi

    # --- Step 4: Download binaries ---
    step "Downloading haloyd and haloy-proxy"

    # Determine version
    if [ -z "$VERSION" ]; then
        # Get latest release
        VERSION=$(fetch "https://api.github.com/repos/haloydev/haloy/releases/latest" 2>/dev/null | \
            sed -n 's/.*"tag_name": "\([^"]*\)".*/\1/p' || echo "")

        if [ -z "$VERSION" ]; then
            VERSION=$(fetch "https://api.github.com/repos/haloydev/haloy/releases" 2>/dev/null | \
                sed -n 's/.*"tag_name": "\([^"]*\)".*/\1/p' | head -1 || echo "")
        fi
    fi

    if [ -z "$VERSION" ]; then
        error_exit "Could not determine latest version" \
            "Check your internet connection" \
            "Try specifying VERSION=v0.1.0 manually"
    fi

    success "Version: $VERSION"

    BINARY_NAME="haloyd-linux-${ARCH}"
    DOWNLOAD_URL="https://github.com/haloydev/haloy/releases/download/${VERSION}/${BINARY_NAME}"
    INSTALL_PATH="/usr/local/bin/haloyd"

    fetch_to_file "$DOWNLOAD_URL" "$INSTALL_PATH" || \
        error_exit "Failed to download haloyd" \
            "Check if version $VERSION exists" \
            "URL: $DOWNLOAD_URL"

    chmod +x "$INSTALL_PATH"
    success "Installed to $INSTALL_PATH"

    PROXY_BINARY_NAME="haloy-proxy-linux-${ARCH}"
    PROXY_DOWNLOAD_URL="https://github.com/haloydev/haloy/releases/download/${VERSION}/${PROXY_BINARY_NAME}"
    PROXY_INSTALL_PATH="/usr/local/bin/haloy-proxy"

    fetch_to_file "$PROXY_DOWNLOAD_URL" "$PROXY_INSTALL_PATH" || \
        error_exit "Failed to download haloy-proxy" \
            "Check if version $VERSION exists" \
            "URL: $PROXY_DOWNLOAD_URL"

    chmod +x "$PROXY_INSTALL_PATH"
    success "Installed to $PROXY_INSTALL_PATH"

    # Set capabilities for non-systemd systems (allows the proxy to bind
    # ports 80/443 as non-root; haloyd only binds loopback ports)
    if [ "$INIT_SYSTEM" != "systemd" ]; then
        # Install libcap if setcap is not available
        if ! command -v setcap >/dev/null 2>&1; then
            if command -v apk >/dev/null 2>&1; then
                apk add --no-cache libcap >/dev/null 2>&1 || true
            elif command -v apt-get >/dev/null 2>&1; then
                apt-get install -y libcap2-bin >/dev/null 2>&1 || true
            elif command -v yum >/dev/null 2>&1; then
                yum install -y libcap >/dev/null 2>&1 || true
            elif command -v dnf >/dev/null 2>&1; then
                dnf install -y libcap >/dev/null 2>&1 || true
            fi
        fi

        if command -v setcap >/dev/null 2>&1; then
            setcap cap_net_bind_service=+ep "$PROXY_INSTALL_PATH" 2>/dev/null || \
                warn "Failed to set capabilities - service may need to run as root"
            success "Set CAP_NET_BIND_SERVICE capability on haloy-proxy"
        else
            warn "setcap not found - install libcap and run: setcap cap_net_bind_service=+ep $PROXY_INSTALL_PATH"
        fi
    fi

    # --- Step 5: Initialize Haloy ---
    step "Initializing Haloy"

    INIT_ARGS=""
    if [ -n "$API_DOMAIN" ]; then
        INIT_ARGS="$INIT_ARGS --api-domain=$API_DOMAIN"
    fi

    # Run init (may fail if already initialized, that's OK)
    if [ -d /var/lib/haloy ] && [ -d /etc/haloy ]; then
        warn "Haloy directories already exist, skipping init"
        warn "Use 'haloyd init --override' to reinitialize"
    else
        # shellcheck disable=SC2086
        "$INSTALL_PATH" init $INIT_ARGS || error_exit "Failed to initialize Haloy"
        success "Configuration created"
    fi

    # --- Step 6: Set ownership ---
    step "Setting file permissions"

    chown -R haloy:haloy /var/lib/haloy
    chown -R haloy:haloy /etc/haloy
    chmod 700 /var/lib/haloy
    chmod 700 /etc/haloy
    success "Ownership set to haloy:haloy"

    # --- Step 7: Install service ---
    step "Installing service"

    case "$INIT_SYSTEM" in
        systemd)
            install_systemd_service
            ;;
        openrc)
            install_openrc_service
            ;;
        sysvinit)
            install_sysvinit_service
            ;;
        *)
            warn "Unknown init system - skipping service installation"
            warn "You can start haloyd manually with: haloyd serve"
            ;;
    esac

    # --- Step 8: Start services ---
    step "Starting services"

    if [ "$SKIP_START" = "true" ]; then
        warn "Skipping service start (SKIP_START=true)"
    else
        # haloy-proxy starts first so it owns ports 80/443 before haloyd
        # begins pushing routes to it.
        case "$INIT_SYSTEM" in
            systemd)
                systemctl daemon-reload
                systemctl enable haloy-proxy >/dev/null 2>&1
                systemctl start haloy-proxy
                systemctl enable haloyd >/dev/null 2>&1
                systemctl start haloyd
                success "Services started and enabled (haloy-proxy, haloyd)"
                ;;
            openrc)
                rc-update add haloy-proxy default >/dev/null 2>&1
                rc-service haloy-proxy start
                rc-update add haloyd default >/dev/null 2>&1
                rc-service haloyd start
                success "Services started and enabled (haloy-proxy, haloyd)"
                ;;
            sysvinit)
                if command -v update-rc.d >/dev/null 2>&1; then
                    update-rc.d haloy-proxy defaults >/dev/null 2>&1
                    update-rc.d haloyd defaults >/dev/null 2>&1
                elif command -v chkconfig >/dev/null 2>&1; then
                    chkconfig --add haloy-proxy >/dev/null 2>&1
                    chkconfig --add haloyd >/dev/null 2>&1
                fi
                /etc/init.d/haloy-proxy start
                /etc/init.d/haloyd start
                success "Services started (haloy-proxy, haloyd)"
                ;;
            *)
                warn "Start manually: haloy-proxy serve (ports 80/443), then haloyd serve"
                ;;
        esac
    fi

    # --- Done ---
    print_success
}

# --- Service file installers ---

install_systemd_service() {
    # haloy-proxy owns ports 80/443 (hence the bind capability) and keeps
    # serving traffic while haloyd restarts or upgrades. It does not depend
    # on docker: routes come from the snapshot file and the haloyd socket.
    cat > /etc/systemd/system/haloy-proxy.service << 'EOF'
[Unit]
Description=Haloy Proxy
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
User=haloy
Group=haloy
ExecStart=/usr/local/bin/haloy-proxy serve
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

    # haloyd is the control plane; it binds only loopback ports so it needs
    # no capabilities. Wants/After (not Requires) haloy-proxy: restarting
    # one must never restart the other.
    cat > /etc/systemd/system/haloyd.service << 'EOF'
[Unit]
Description=Haloy Daemon
After=network-online.target docker.service haloy-proxy.service
Requires=docker.service
Wants=network-online.target haloy-proxy.service

[Service]
Type=simple
User=haloy
Group=haloy
ExecStart=/usr/local/bin/haloyd serve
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
    success "Installed systemd services (haloy-proxy, haloyd)"
}

install_openrc_service() {
    cat > /etc/init.d/haloy-proxy << 'EOF'
#!/sbin/openrc-run

name="haloy-proxy"
description="Haloy Proxy"
command="/usr/local/bin/haloy-proxy"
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
    chmod +x /etc/init.d/haloy-proxy

    cat > /etc/init.d/haloyd << 'EOF'
#!/sbin/openrc-run

name="haloyd"
description="Haloy Daemon"
command="/usr/local/bin/haloyd"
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
    chmod +x /etc/init.d/haloyd
    success "Installed OpenRC services (haloy-proxy, haloyd)"
}

install_sysvinit_service() {
    write_sysvinit_script "haloy-proxy" "Haloy Proxy" "\$network \$remote_fs" ""
    write_sysvinit_script "haloyd" "Haloy Daemon" "\$network \$remote_fs docker haloy-proxy" "export HALOY_CONFIG_DIR=\"/etc/haloy\""
    success "Installed SysVinit services (haloy-proxy, haloyd)"
}

# write_sysvinit_script NAME DESCRIPTION REQUIRED_START EXTRA_ENV
write_sysvinit_script() {
    SVC_NAME="$1"
    SVC_DESC="$2"
    SVC_REQUIRED_START="$3"
    SVC_EXTRA_ENV="$4"

    cat > "/etc/init.d/${SVC_NAME}" << EOF
#!/bin/sh
### BEGIN INIT INFO
# Provides:          ${SVC_NAME}
# Required-Start:    ${SVC_REQUIRED_START}
# Required-Stop:     \$network \$remote_fs
# Default-Start:     2 3 4 5
# Default-Stop:      0 1 6
# Short-Description: ${SVC_DESC}
### END INIT INFO

NAME="${SVC_NAME}"
DAEMON="/usr/local/bin/${SVC_NAME}"
DAEMON_ARGS="serve"
PIDFILE="/var/run/${SVC_NAME}.pid"
LOGFILE="/var/log/${SVC_NAME}.log"
USER="haloy"

export HALOY_DATA_DIR="/var/lib/haloy"
${SVC_EXTRA_ENV}
EOF

    # Runtime portion: quoted heredoc so nothing expands at install time.
    cat >> "/etc/init.d/${SVC_NAME}" << 'EOF'

start() {
    echo "Starting $NAME..."
    if [ -f "$PIDFILE" ] && kill -0 "$(cat "$PIDFILE")" 2>/dev/null; then
        echo "$NAME is already running"
        return 1
    fi
    # The init script opens both files as root. Only the daemon runs as haloy.
    if ! su -s /bin/sh -c "nohup $DAEMON $DAEMON_ARGS </dev/null >&2 & echo \$!" "$USER" >"$PIDFILE" 2>>"$LOGFILE" ||
       ! kill -0 "$(cat "$PIDFILE")" 2>/dev/null; then
        rm -f "$PIDFILE"
        echo "Failed to start $NAME" >&2
        return 1
    fi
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
    chmod +x "/etc/init.d/${SVC_NAME}"
}

# --- Success message ---
print_success() {
    # Get API token
    API_TOKEN=""
    if [ -f /etc/haloy/.env ]; then
        API_TOKEN=$(grep "HALOY_API_TOKEN" /etc/haloy/.env 2>/dev/null | cut -d'=' -f2 | tr -d '"')
    fi

    # Detect public IP
    PUBLIC_IP=$(detect_public_ip)

    echo ""
    echo "=============================================="
    echo "  ${GREEN}✓${RESET} ${BOLD}Haloy installed successfully!${RESET}"
    echo "=============================================="
    echo ""
    echo "  Version:  $VERSION"
    if [ -n "$PUBLIC_IP" ]; then
        echo "  Server IP: $PUBLIC_IP"
    fi
    if [ -n "$API_DOMAIN" ]; then
        echo "  API:      https://$API_DOMAIN"
    fi
    echo ""
    echo "  User:     haloy"
    echo "  Data:     /var/lib/haloy"
    echo "  Config:   /etc/haloy"
    echo ""

    if [ -n "$API_TOKEN" ]; then
        echo "  ${BOLD}API Token:${RESET}"
        echo "  $API_TOKEN"
        echo ""
    fi

    # Show different output based on whether domain is configured
    if [ -z "$API_DOMAIN" ]; then
        # Unconfigured: show warning and setup instructions
        echo "  ${YELLOW}⚠${RESET} ${BOLD}Configuration Required${RESET}"
        echo ""
        echo "  Choose how to reach the Haloy API:"
        echo ""
        echo "  ${BOLD}1. From this server${RESET}, by running the haloy CLI here:"
        echo "    haloy server add localhost $API_TOKEN"
        echo ""
        echo "  ${BOLD}2. Over a VPN${RESET} such as Tailscale or WireGuard, without a public domain:"
        echo "    https://haloy.dev/docs/private-api-access"
        echo ""
        echo "  ${BOLD}3. Over a public domain${RESET}"
        if [ -n "$PUBLIC_IP" ]; then
            echo "  First, point your domain's DNS A record to: ${BOLD}$PUBLIC_IP${RESET}"
            echo ""
        fi
        echo "  Then configure haloy (run as root):"
        echo "    ${BOLD}haloyd config set api-domain YOUR_DOMAIN${RESET}"
        case "$INIT_SYSTEM" in
            systemd)
                echo "    ${BOLD}systemctl restart haloyd${RESET}"
                ;;
            openrc)
                echo "    ${BOLD}rc-service haloyd restart${RESET}"
                ;;
            *)
                echo "    ${BOLD}/etc/init.d/haloyd restart${RESET}"
                ;;
        esac
        echo ""
        echo "  Or reinstall with configuration:"
        echo "    API_DOMAIN=... curl -fsSL https://sh.haloy.dev/install-haloyd.sh | sh"
        echo ""
        echo "  Once the domain is configured, add this server on your local machine:"
        echo "    haloy server add YOUR_DOMAIN $API_TOKEN"
    else
        # Configured: show useful commands and next step
        echo "  ${BOLD}Useful Commands:${RESET}"
        case "$INIT_SYSTEM" in
            systemd)
                echo "    Check status:   systemctl status haloyd haloy-proxy"
                echo "    View logs:      journalctl -u haloyd -f"
                echo "    Proxy logs:     journalctl -u haloy-proxy -f"
                echo "    Restart:        systemctl restart haloyd"
                ;;
            openrc)
                echo "    Check status:   rc-service haloyd status && rc-service haloy-proxy status"
                echo "    View logs:      tail -f /var/log/haloyd.log"
                echo "    Proxy logs:     tail -f /var/log/haloy-proxy.log"
                echo "    Restart:        rc-service haloyd restart"
                ;;
            *)
                echo "    Check status:   /etc/init.d/haloyd status && /etc/init.d/haloy-proxy status"
                echo "    View logs:      tail -f /var/log/haloyd.log"
                echo "    Proxy logs:     tail -f /var/log/haloy-proxy.log"
                echo "    Restart:        /etc/init.d/haloyd restart"
                ;;
        esac
        echo ""
        echo "  ${BOLD}Next Step:${RESET}"
        echo "    On your local machine, add this server:"
        echo "    haloy server add $API_DOMAIN $API_TOKEN"
    fi
    echo ""
    echo "  Documentation: https://haloy.dev/docs"
    echo ""
}

main "$@"
