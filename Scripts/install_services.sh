#!/usr/bin/env bash
################################################################################
# install_services.sh - Cross-Platform Service Installation for JMDN
#
# CHANGELOG:
# v4.0 (2026-06-19): Dual-mode: local (native) + docker
#   - --mode local  : install Postgres + Redis natively, register system services
#   - --mode docker : generate docker-compose.yml, start containers, register JMDN
#   - Removed ImmuDB entirely (replaced by ThebeDB/Postgres)
#   - DuckDB is embedded — no daemon required
# v3.0 (2026-06-19): Replace ImmuDB with Postgres + Redis
# v2.0 (2026-03-02): Cross-platform support (systemd/launchd/openrc/rc.d)
#
# USAGE:
#   sudo ./install_services.sh --mode local    # native install
#   sudo ./install_services.sh --mode docker   # docker-compose install
#   sudo ./install_services.sh                 # prompts for mode
#   sudo ./install_services.sh --unit-only     # rewrite only the jmdn systemd unit
#   ./install_services.sh --unit-only --check  # show what --unit-only would do; change nothing
#
# --unit-only (existing installs, systemd only): rewrites
# /etc/systemd/system/jmdn.service from this checkout's template and reloads
# systemd. It installs no packages, copies no binary, starts or restarts
# nothing and asks nothing, so an upgrade can bring an existing node's unit up
# to date (for example RestartPreventExitStatus=65, docs/block-apply-halt.md).
# The mode (local or docker) is taken from --mode, else from the current unit;
# the User= from SERVICE_USER, else from the current unit; in docker mode the
# docker binary from the current unit's ExecStartPre. It refuses, changing
# nothing, when the new unit would start jmdn differently (ExecStart, User,
# WorkingDirectory, Environment, ...); otherwise it keeps the old unit as
# jmdn.service.before-unit-only-<UTC time> and prints the diff.
# The change takes effect at the next (re)start of jmdn.
#
# --unit-only --check (read-only; root not needed): renders this release's unit
# exactly as --unit-only does (same mode, User= and docker rules), prints the
# unified diff against the installed unit and, when the start lines differ, the
# same start-line diff and carry-over advice as the refusal, plus the lines to
# carry over by hand. It writes nothing but a temp file it removes (a SIGKILL
# can leave it in ${TMPDIR:-/tmp}), and runs no daemon-reload or restart.
# --check without --unit-only is an error. A SERVICE_USER from the caller's
# environment is used but warned about (sudo drops it). Exit codes:
#    0  the installed unit already matches this release
#   10  --unit-only would rewrite the unit (only non-start lines differ)
#    6  --unit-only would refuse: the start lines differ (carry them by hand)
#    7  the service manager is not systemd (--unit-only supports systemd only)
#    1  error (no installed unit, unit not readable, unknown --mode, --check
#       alone, ...); any other non-zero code is an unexpected failure of a
#       command it ran
# Without --check, every error exits 1, as before. JMDN_UNIT_FILE overrides
# the unit path (default /etc/systemd/system/jmdn.service; used by the tests
# in Scripts/tests/).
#
# A full install on systemd also runs Scripts/setup_needrestart.sh, which keeps
# needrestart from restarting jmdn, PostgreSQL and Redis after unattended
# upgrades (JMDN_NEEDRESTART_OVERRIDE=0 skips it). --unit-only and
# --unit-only --check do not run it; run it, or its --check, on its own.
# ============================================================================

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
source "${SCRIPT_DIR}/lib/platform.sh"

APP_NAME="jmdn"
SERVICE_USER_GIVEN="${SERVICE_USER:+yes}"   # --unit-only keeps the installed unit's User= unless SERVICE_USER is set
SERVICE_USER="${SERVICE_USER:-root}"
INSTALL_MODE=""
UNIT_ONLY=false
UNIT_CHECK=false
UNIT_FILE="${JMDN_UNIT_FILE:-/etc/systemd/system/${APP_NAME}.service}"

# --unit-only --check exit codes (see USAGE above; 1 stays the generic error).
EXIT_CHECK_WOULD_REFUSE=6
EXIT_CHECK_NOT_SYSTEMD=7
EXIT_CHECK_WOULD_UPDATE=10
# Shared by --unit-only and --unit-only --check, so both say the same thing.
UNIT_ONLY_SYSTEMD_ONLY_MSG="--unit-only supports systemd only (found ${SVC_MANAGER}); carry the settings in docs/block-apply-halt.md over by hand."
UNIT_ONLY_CARRY_OVER_MSG="Carry the lines in docs/block-apply-halt.md (\"Store diverged\") into your unit by hand, or set SERVICE_USER / reinstall if the difference is wrong."
UNIT_ONLY_START_KEYS='^(Type|User|Group|WorkingDirectory|Environment|EnvironmentFile|ExecStartPre|ExecStart|ExecStop|ExecStopPost|Requires|After)='

# ── Parse args ────────────────────────────────────────────────────────────────
while [[ $# -gt 0 ]]; do
    case "$1" in
        --mode=local|--mode=docker) INSTALL_MODE="${1#--mode=}"; shift ;;
        --mode) INSTALL_MODE="${2:-}"; shift 2 ;;
        --unit-only) UNIT_ONLY=true; shift ;;
        --check) UNIT_CHECK=true; shift ;;
        *) shift ;;
    esac
done

if [ "${UNIT_CHECK}" = true ] && [ "${UNIT_ONLY}" != true ]; then
    log_die "--check is only valid with --unit-only (--unit-only --check shows what --unit-only would change, and changes nothing)."
fi
if [ "${UNIT_CHECK}" = true ] && [ "${SVC_MANAGER}" != "systemd" ]; then
    log_error "${UNIT_ONLY_SYSTEMD_ONLY_MSG}"
    exit "${EXIT_CHECK_NOT_SYSTEMD}"
fi

# --unit-only: the installed unit must exist to take the mode from it (when
# --mode is not given) and, with --check, to compare against.
if [ "${UNIT_ONLY}" = true ] && { [ -z "${INSTALL_MODE}" ] || [ "${UNIT_CHECK}" = true ]; } && [ ! -f "${UNIT_FILE}" ]; then
    log_die "--unit-only: ${UNIT_FILE} not found. This is for existing installs; run a full install (--mode local|docker) instead."
fi
# Without root (--check), an unreadable unit would otherwise be taken as local
# mode and fail later with a raw read error.
if [ "${UNIT_ONLY}" = true ] && [ -f "${UNIT_FILE}" ] && [ ! -r "${UNIT_FILE}" ]; then
    log_die "--unit-only: cannot read ${UNIT_FILE}. Run as root, or as a user that can read it."
fi
# --unit-only: the mode comes from the installed unit when not given; never prompt.
if [ "${UNIT_ONLY}" = true ] && [ -z "${INSTALL_MODE}" ]; then
    if grep -q 'compose -f' "${UNIT_FILE}"; then INSTALL_MODE="docker"; else INSTALL_MODE="local"; fi
    log_info "--unit-only: mode '${INSTALL_MODE}' taken from the installed ${UNIT_FILE}"
fi
# --unit-only: keep the user the node already runs as (a non-root install must
# not become root on an upgrade).
if [ "${UNIT_ONLY}" = true ] && [ -z "${SERVICE_USER_GIVEN}" ] && [ -f "${UNIT_FILE}" ]; then
    installed_user="$(sed -n 's/^User=//p' "${UNIT_FILE}" | tail -1)"
    if [ -n "${installed_user}" ]; then SERVICE_USER="${installed_user}"; fi
fi
# --unit-only (docker mode): keep the docker binary the installed unit runs.
# Otherwise it comes from the caller's PATH, which differs between root
# (sudo's secure_path) and a non-root --check, and a different path in
# ExecStartPre/ExecStopPost reads as a start-line change.
# Never from the environment: sudo drops it, so a non-root --check would not
# match the real --unit-only.
docker_bin=""
if [ "${UNIT_ONLY}" = true ] && [ -f "${UNIT_FILE}" ]; then
    installed_docker="$(sed -n 's/^ExecStartPre=\([^ ]*\) compose -f .*/\1/p' "${UNIT_FILE}" | tail -1)"
    if [ -n "${installed_docker}" ]; then docker_bin="${installed_docker}"; fi
fi
# A SERVICE_USER exported in the caller's shell is dropped by sudo, so the real
# --unit-only (under sudo) would keep the installed User= instead.
if [ "${UNIT_CHECK}" = true ] && [ -n "${SERVICE_USER_GIVEN}" ]; then
    log_warn "--check: using SERVICE_USER=${SERVICE_USER} from your environment. sudo drops it: plain 'sudo ./install_services.sh --unit-only' keeps the installed User= unless you run 'sudo SERVICE_USER=${SERVICE_USER} ./install_services.sh --unit-only'."
fi

if [ -z "${INSTALL_MODE}" ]; then
    echo ""
    echo "Select installation mode:"
    echo "  1) local   — install Postgres + Redis natively, register system services"
    echo "  2) docker  — run Postgres + Redis in Docker containers"
    echo ""
    read -r -p "Enter choice [1/2]: " choice
    case "${choice}" in
        1|local)  INSTALL_MODE="local"  ;;
        2|docker) INSTALL_MODE="docker" ;;
        *) echo "Invalid choice. Use 1 (local) or 2 (docker)."; exit 1 ;;
    esac
fi

# --unit-only --check only reads the installed unit (0644) and writes a temp
# file under ${TMPDIR:-/tmp}, so it does not need root. Both flags are tested
# here, not --check alone, so nothing else can ever run without the root check.
if [ "${UNIT_ONLY}" != true ] || [ "${UNIT_CHECK}" != true ]; then
    require_root
fi

################################################################################
# Common: directories + binary (not with --unit-only)
################################################################################

if [ "${UNIT_ONLY}" != true ]; then
log_info "Creating directories..."
ensure_dir "${JMDN_DATA}" "755"
ensure_dir "${JMDN_DATA}/data" "755"
ensure_dir "${JMDN_DATA}/config" "755"
ensure_dir "${JMDN_LOG}" "755"
ensure_dir "${JMDN_ETC}" "755"

if [ ! -f "${JMDN_ETC}/jmdn.yaml" ]; then
    log_warn "Config not found at ${JMDN_ETC}/jmdn.yaml"
    log_warn "Copy jmdn_default.yaml to ${JMDN_ETC}/jmdn.yaml before starting."
fi

log_info "Installing binaries to ${JMDN_BIN}..."
for wrapper in "Scripts/start_jmdn_wrapper.sh" "start_jmdn_wrapper.sh"; do
    if [ -f "${wrapper}" ]; then
        cp "${wrapper}" "${JMDN_BIN}/start_jmdn_wrapper.sh"
        chmod +x "${JMDN_BIN}/start_jmdn_wrapper.sh"
        log_ok "Installed start_jmdn_wrapper.sh"
        break
    fi
done
if [ -f "${APP_NAME}" ]; then
    cp "${APP_NAME}" "${JMDN_BIN}/${APP_NAME}"
    chmod +x "${JMDN_BIN}/${APP_NAME}"
    log_ok "Installed ${APP_NAME} binary"
else
    log_warn "${APP_NAME} binary not found — run 'make build' first."
fi
fi # UNIT_ONLY

################################################################################
# jmdn systemd units: one template per mode, used by the full install and by
# --unit-only, so an existing node gets exactly the unit a new install gets.
################################################################################

write_jmdn_systemd_unit_local() {
    cat > "${UNIT_OUT:-${UNIT_FILE}}" <<EOF
[Unit]
Description=JMDT Decentralized Network Node (jmdn)
After=network.target postgresql.service redis.service
Requires=postgresql.service redis.service

[Service]
Type=simple
User=${SERVICE_USER}
WorkingDirectory=${JMDN_DATA}
Environment="WORK_DIR=${JMDN_DATA}"
Environment="DATA_DIR=${JMDN_DATA}/data"
ExecStart=${JMDN_BIN}/start_jmdn_wrapper.sh
Restart=always
RestartSec=10
# 65: the store diverged (thebedb.ErrDiverged) and must be rebuilt; a
# restart cannot fix it, so systemd leaves the node stopped (main.go
# exitStoreDiverged, docs/block-apply-halt.md).
RestartPreventExitStatus=65
# jmdn bounds its own shutdown at 25s; give it 30s before SIGKILL (default 90s).
TimeoutStopSec=30
StandardOutput=journal
StandardError=journal
SyslogIdentifier=${APP_NAME}
# journald rate limit, pinned at journald's default (10000 messages per 30s,
# which journald scales up with free disk space) so a host journald.conf
# change cannot silently remove it. jmdn stays far below this; hitting it
# means a logging bug (the 2026-12-10 handler-leak flood), not a limit to
# raise. Needs systemd >= 240; older versions warn and ignore the keys.
LogRateLimitIntervalSec=30s
LogRateLimitBurst=10000
LimitNOFILE=65536
LimitNPROC=32768

[Install]
WantedBy=multi-user.target
EOF
}

write_jmdn_systemd_unit_docker() {
    local compose_file="${JMDN_DATA}/docker/docker-compose.yml"
    local docker_bin="${docker_bin:-$(command -v docker || echo /usr/bin/docker)}"
    cat > "${UNIT_OUT:-${UNIT_FILE}}" <<EOF
[Unit]
Description=JMDT Decentralized Network Node (jmdn)
After=network.target docker.service
Requires=docker.service

[Service]
Type=simple
User=${SERVICE_USER}
WorkingDirectory=${JMDN_DATA}
Environment="WORK_DIR=${JMDN_DATA}"
Environment="DATA_DIR=${JMDN_DATA}/data"
ExecStartPre=${docker_bin} compose -f ${compose_file} up -d
ExecStart=${JMDN_BIN}/start_jmdn_wrapper.sh
ExecStopPost=${docker_bin} compose -f ${compose_file} stop
Restart=always
RestartSec=10
# 65: the store diverged (thebedb.ErrDiverged) and must be rebuilt; a
# restart cannot fix it, so systemd leaves the node stopped (main.go
# exitStoreDiverged, docs/block-apply-halt.md).
RestartPreventExitStatus=65
# TimeoutStopSec bounds the jmdn stop AND the ExecStopPost compose stop. jmdn
# bounds its own shutdown at 25s; compose gives Postgres up to 120s
# (stop_grace_period in docker-compose.yml) so it is never SIGKILLed mid-WAL
# write. 150s covers both; 30s here would cut the compose stop short.
TimeoutStopSec=150
StandardOutput=journal
StandardError=journal
SyslogIdentifier=${APP_NAME}
# journald rate limit, pinned at journald's default (10000 messages per 30s,
# which journald scales up with free disk space) so a host journald.conf
# change cannot silently remove it. jmdn stays far below this; hitting it
# means a logging bug (the 2026-12-10 handler-leak flood), not a limit to
# raise. Needs systemd >= 240; older versions warn and ignore the keys.
LogRateLimitIntervalSec=30s
LogRateLimitBurst=10000
LimitNOFILE=65536
LimitNPROC=32768

[Install]
WantedBy=multi-user.target
EOF
}

################################################################################
# MODE: DOCKER
################################################################################

# yaml_get_redis_password FILE — prints database.redis.password from a jmdn
# YAML (two-space indentation, as in jmdn_default.yaml), or nothing.
yaml_get_redis_password() {
    awk '
        /^[^[:space:]#]/        { db = ($0 ~ /^database:/); r = 0; next }
        db && /^  [^[:space:]#]/ { r = ($0 ~ /^  redis:/); next }
        db && r && /^    password:/ {
            v = $0; sub(/^    password:[[:space:]]*/, "", v); sub(/[[:space:]]+#.*$/, "", v)
            gsub(/^["\x27]|["\x27]$/, "", v); print v; exit
        }
    ' "$1"
}

# yaml_set_redis_password FILE VALUE — sets database.redis.password in place.
# Fails if the key is not present.
yaml_set_redis_password() {
    local file="$1" value="$2" tmp
    tmp="$(mktemp)"
    if ! awk -v pw="${value}" '
        /^[^[:space:]#]/        { db = ($0 ~ /^database:/); r = 0 }
        db && /^  [^[:space:]#]/ { r = ($0 ~ /^  redis:/) }
        db && r && !done && /^    password:/ { print "    password: \"" pw "\""; done = 1; next }
        { print }
        END { exit done ? 0 : 1 }
    ' "${file}" > "${tmp}"; then
        rm -f "${tmp}"
        return 1
    fi
    cat "${tmp}" > "${file}"   # keep the file's owner and mode
    rm -f "${tmp}"
}

install_docker() {
    log_info "Installing in Docker mode..."

    # Configure Journald Limits to prevent disk exhaustion
    log_info "Configuring journald log limits..."
    mkdir -p /etc/systemd/journald.conf.d
    cat > /etc/systemd/journald.conf.d/jmdn-limits.conf <<EOF
[Journal]
SystemMaxUse=${JMDN_JOURNALD_MAX_USE:-5G}
MaxRetentionSec=${JMDN_JOURNALD_MAX_RETENTION:-30d}
EOF
    systemctl restart systemd-journald
    log_ok "Applied journald limits (Max: ${JMDN_JOURNALD_MAX_USE:-5G}, Retention: ${JMDN_JOURNALD_MAX_RETENTION:-30d})"

    # Verify docker + compose are available
    if ! command -v docker &>/dev/null; then
        log_die "Docker not found. Install Docker Desktop or Docker Engine first."
    fi
    if ! docker compose version &>/dev/null 2>&1; then
        log_die "Docker Compose v2 not found. Update Docker or install the compose plugin."
    fi

    local compose_dir="${JMDN_DATA}/docker"
    ensure_dir "${compose_dir}" "755"
    local compose_file="${compose_dir}/docker-compose.yml"
    local docker_bin
    docker_bin="$(command -v docker)"

    # Redis password. jmdn reads it from database.redis.password in its YAML;
    # the redis container reads it from the compose .env. Source of truth, in
    # order: the value already in jmdn.yaml, the one already in the compose
    # .env, else a newly generated one. Both are then set to the same value.
    local node_yaml="${JMDN_ETC}/jmdn.yaml"
    [ -f "${node_yaml}" ] || log_die "${node_yaml} not found. Copy jmdn_default.yaml there first, then re-run."
    local env_file="${compose_dir}/.env"
    local redis_password
    redis_password="$(yaml_get_redis_password "${node_yaml}")"
    if [ -z "${redis_password}" ] && [ -f "${env_file}" ]; then
        redis_password="$(grep -E '^REDIS_PASSWORD=' "${env_file}" | head -1 | cut -d= -f2-)"
    fi
    if [ -z "${redis_password}" ]; then
        command -v openssl &>/dev/null || log_die "openssl is required to generate the Redis password."
        redis_password="$(openssl rand -hex 32)"
        log_ok "Generated a Redis password"
    fi
    yaml_set_redis_password "${node_yaml}" "${redis_password}" \
        || log_die "Could not set database.redis.password in ${node_yaml} (expected database: / redis: / password: keys)."
    chmod o-rwx "${node_yaml}"
    if [ "${SERVICE_USER}" != "root" ] && id "${SERVICE_USER}" &>/dev/null; then
        chown "${SERVICE_USER}" "${node_yaml}"
    fi
    log_ok "Set database.redis.password in ${node_yaml}"
    touch "${env_file}"
    chmod 600 "${env_file}"
    if grep -qE '^REDIS_PASSWORD=' "${env_file}"; then
        sed -i.bak "s|^REDIS_PASSWORD=.*|REDIS_PASSWORD=${redis_password}|" "${env_file}" && rm -f "${env_file}.bak"
    else
        echo "REDIS_PASSWORD=${redis_password}" >> "${env_file}"
    fi

    log_info "Writing ${compose_file}..."
    cat > "${compose_file}" <<'COMPOSE'
# JMDN infrastructure — Postgres + Redis
# Postgres is configured for logical replication (required for CDC/ThebeDB WAL consumer).
# DuckDB is embedded in the jmdn binary — no container needed.
# Both ports are published on 127.0.0.1 only: Docker-published ports bypass
# host firewalls such as ufw, so a 0.0.0.0 mapping would expose them publicly.

services:
  postgres:
    image: postgres:16-alpine
    container_name: jmdn-postgres
    restart: unless-stopped
    environment:
      POSTGRES_USER: jmdn
      POSTGRES_PASSWORD: ${POSTGRES_PASSWORD:?set POSTGRES_PASSWORD in the compose .env (see DOCKER.md)}
      POSTGRES_DB: jmdn
    # wal_level=logical is required for ThebeDB CDC (WAL consumer).
    # max_slot_wal_keep_size caps the WAL a stalled or abandoned slot can hold.
    command: >
      postgres
        -c wal_level=logical
        -c max_replication_slots=4
        -c max_wal_senders=4
        -c max_slot_wal_keep_size=2GB
    ports:
      - "127.0.0.1:5430:5432"
    volumes:
      - jmdn_postgres:/var/lib/postgresql/data
    healthcheck:
      test: ["CMD-SHELL", "pg_isready -U jmdn -d jmdn"]
      interval: 10s
      timeout: 5s
      retries: 5

  redis:
    image: redis:7-alpine
    container_name: jmdn-redis
    restart: unless-stopped
    command: >
      redis-server
      --requirepass ${REDIS_PASSWORD:?}
      --appendonly yes
    ports:
      - "127.0.0.1:6379:6379"
    volumes:
      - jmdn_redis:/data
    healthcheck:
      test: ["CMD", "redis-cli", "-a", "${REDIS_PASSWORD:?}", "ping"]
      interval: 10s
      timeout: 5s
      retries: 5

volumes:
  jmdn_postgres:
  jmdn_redis:
COMPOSE
    log_ok "Created ${compose_file}"

    log_info "Starting containers..."
    docker compose -f "${compose_file}" up -d
    log_ok "Postgres (127.0.0.1:5430) and Redis (127.0.0.1:6379, password-protected) are running."

    # One-time DB setup: create publication for CDC
    log_info "Waiting for Postgres to be ready..."
    local retries=0
    until docker exec jmdn-postgres pg_isready -U jmdn -d jmdn &>/dev/null; do
        retries=$((retries + 1))
        if [ "${retries}" -ge 30 ]; then
            log_die "Postgres did not become ready in time."
        fi
        sleep 2
    done
    log_info "Creating Postgres publication for CDC (thebe_pub)..."
    docker exec jmdn-postgres psql -U jmdn -d jmdn \
        -c "CREATE PUBLICATION thebe_pub FOR ALL TABLES;" 2>/dev/null \
        || log_warn "thebe_pub already exists — skipping."
    log_ok "CDC publication ready."

    # Register JMDN as a system service (depends on docker being up)
    install_jmdn_service_docker
}

# Register JMDN as a system service that starts after docker
install_jmdn_service_docker() {
    local compose_dir="${JMDN_DATA}/docker"
    local compose_file="${compose_dir}/docker-compose.yml"

    case "${SVC_MANAGER}" in
    systemd)
        write_jmdn_systemd_unit_docker
        svc_reload_daemon
        svc_enable "${APP_NAME}"
        log_ok "Created systemd ${APP_NAME}.service (docker mode)"
        ;;

    launchd)
        local launchd_dir
        [ "${IS_ROOT}" = true ] && launchd_dir="/Library/LaunchDaemons" \
                                || launchd_dir="${HOME}/Library/LaunchAgents"
        ensure_dir "${launchd_dir}" "755"
        cat > "${launchd_dir}/com.jmdn.jmdn.plist" <<PLIST
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
    <key>Label</key>           <string>com.jmdn.jmdn</string>
    <key>ProgramArguments</key>
    <array>
        <string>${JMDN_BIN}/start_jmdn_wrapper.sh</string>
    </array>
    <key>WorkingDirectory</key> <string>${JMDN_DATA}</string>
    <key>RunAtLoad</key>        <true/>
    <key>KeepAlive</key>        <true/>
    <key>StandardOutPath</key>  <string>${JMDN_LOG}/jmdn.log</string>
    <key>StandardErrorPath</key><string>${JMDN_LOG}/jmdn.err</string>
    <key>EnvironmentVariables</key>
    <dict>
        <key>WORK_DIR</key>  <string>${JMDN_DATA}</string>
        <key>DATA_DIR</key>  <string>${JMDN_DATA}/data</string>
    </dict>
</dict>
</plist>
PLIST
        chmod 644 "${launchd_dir}/com.jmdn.jmdn.plist"
        launchctl load "${launchd_dir}/com.jmdn.jmdn.plist" || true
        log_ok "Created launchd com.jmdn.jmdn.plist (docker mode)"
        ;;

    openrc)
        cat > /etc/init.d/jmdn <<OPENRC
#!/sbin/openrc-run
description="JMDT Decentralized Network Node (jmdn)"
command="${JMDN_BIN}/start_jmdn_wrapper.sh"
command_background="true"
pidfile="/var/run/jmdn.pid"
directory="${JMDN_DATA}"
depend() { need net docker; }
start_pre() { docker compose -f ${compose_file} up -d; }
OPENRC
        chmod 755 /etc/init.d/jmdn
        rc-update add jmdn boot
        log_ok "Created OpenRC jmdn service (docker mode)"
        ;;

    rcd)
        sysrc jmdn_enable=YES
        cat > /usr/local/etc/rc.d/jmdn <<RCD
#!/bin/sh
# PROVIDE: jmdn
# REQUIRE: NETWORKING docker
# KEYWORD: shutdown
. /etc/rc.subr
name="jmdn"; rcvar="jmdn_enable"
pidfile="/var/run/\${name}.pid"
load_rc_config \${name}
: \${jmdn_enable:="NO"}
command="${JMDN_BIN}/start_jmdn_wrapper.sh"
start_precmd="docker compose -f ${compose_file} up -d"
run_rc_command "\$1"
RCD
        chmod 755 /usr/local/etc/rc.d/jmdn
        log_ok "Created rc.d jmdn service (docker mode)"
        ;;
    esac
}

################################################################################
# MODE: LOCAL (native)
################################################################################

install_local() {
    log_info "Installing in local (native) mode..."

    case "${SVC_MANAGER}" in
    systemd)   install_local_systemd ;;
    launchd)   install_local_launchd ;;
    openrc)    install_local_openrc  ;;
    rcd)       install_local_rcd     ;;
    *) log_die "Unsupported service manager: ${SVC_MANAGER}" ;;
    esac
}

install_local_systemd() {
    # Install Postgres
    if command -v psql &>/dev/null; then
        log_ok "PostgreSQL already installed"
    else
        log_info "Installing PostgreSQL (apt)..."
        apt-get update -qq && apt-get install -y postgresql postgresql-client
    fi
    # Enable + configure wal_level=logical for CDC
    PG_VER=$(pg_lsclusters -h 2>/dev/null | awk '{print $1}' | head -1 || ls /usr/lib/postgresql/ 2>/dev/null | sort -V | tail -1)
    PG_CLUSTER=$(pg_lsclusters -h 2>/dev/null | awk '{print $2}' | head -1 || echo "main")
    PG_CONF="/etc/postgresql/${PG_VER}/${PG_CLUSTER}/postgresql.conf"
    if [ -f "${PG_CONF}" ]; then
        sed -i "s/^#*wal_level\s*=.*/wal_level = logical/" "${PG_CONF}" \
            || echo "wal_level = logical" >> "${PG_CONF}"
        # Cap the WAL a stalled or abandoned replication slot can hold (see jmdn_default.yaml thebe.cdc).
        grep -q "^max_slot_wal_keep_size" "${PG_CONF}" \
            && sed -i "s/^max_slot_wal_keep_size.*/max_slot_wal_keep_size = 2GB/" "${PG_CONF}" \
            || echo "max_slot_wal_keep_size = 2GB" >> "${PG_CONF}"
        log_ok "wal_level=logical, max_slot_wal_keep_size=2GB set in ${PG_CONF} (restart postgres to apply)"
    fi
    systemctl enable postgresql
    systemctl start postgresql || true
    log_ok "PostgreSQL enabled"

    # Create publication for CDC (after postgres is up)
    sleep 2
    sudo -u postgres psql -c "CREATE PUBLICATION thebe_pub FOR ALL TABLES;" 2>/dev/null \
        || log_warn "thebe_pub already exists — skipping."

    # Install Redis
    if command -v redis-server &>/dev/null; then
        log_ok "Redis already installed"
    else
        log_info "Installing Redis (apt)..."
        apt-get update -qq && apt-get install -y redis-server
    fi
    svc_reload_daemon
    local redis_unit
    redis_unit=$(systemctl list-unit-files | grep -E "^redis" | awk '{print $1}' | head -1)
    redis_unit="${redis_unit:-redis-server.service}"
    systemctl enable "${redis_unit}"
    systemctl start "${redis_unit}" || true
    log_ok "Redis enabled (${redis_unit})"

    # JMDN service
    write_jmdn_systemd_unit_local
    svc_reload_daemon
    svc_enable "${APP_NAME}"
    log_ok "Created systemd ${APP_NAME}.service"
}

install_local_launchd() {
    if ! command -v brew &>/dev/null; then
        log_die "Homebrew not found. Install it first: https://brew.sh"
    fi

    # Install + start Postgres
    brew list postgresql@16 &>/dev/null || brew install postgresql@16
    brew services start postgresql@16
    log_ok "postgresql@16 started via brew services"

    # Set wal_level=logical for CDC
    local pg_data
    pg_data="$(brew --prefix)/var/postgresql@16"
    local pg_conf="${pg_data}/postgresql.conf"
    if [ -f "${pg_conf}" ]; then
        grep -q "^wal_level" "${pg_conf}" \
            && sed -i '' "s/^wal_level.*/wal_level = logical/" "${pg_conf}" \
            || echo "wal_level = logical" >> "${pg_conf}"
        # Cap the WAL a stalled or abandoned replication slot can hold (see jmdn_default.yaml thebe.cdc).
        grep -q "^max_slot_wal_keep_size" "${pg_conf}" \
            && sed -i '' "s/^max_slot_wal_keep_size.*/max_slot_wal_keep_size = 2GB/" "${pg_conf}" \
            || echo "max_slot_wal_keep_size = 2GB" >> "${pg_conf}"
        brew services restart postgresql@16
        log_ok "wal_level=logical, max_slot_wal_keep_size=2GB set — postgresql@16 restarted"
    fi

    # Create publication for CDC
    sleep 3
    "$(brew --prefix)/opt/postgresql@16/bin/psql" -U "$(whoami)" -d postgres \
        -c "CREATE PUBLICATION thebe_pub FOR ALL TABLES;" 2>/dev/null \
        || log_warn "thebe_pub already exists — skipping."

    # Install + start Redis
    brew list redis &>/dev/null || brew install redis
    brew services start redis
    log_ok "redis started via brew services"

    # JMDN launchd plist
    local launchd_dir
    [ "${IS_ROOT}" = true ] && launchd_dir="/Library/LaunchDaemons" \
                            || launchd_dir="${HOME}/Library/LaunchAgents"
    ensure_dir "${launchd_dir}" "755"
    cat > "${launchd_dir}/com.jmdn.jmdn.plist" <<PLIST
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
    <key>Label</key>           <string>com.jmdn.jmdn</string>
    <key>ProgramArguments</key>
    <array>
        <string>${JMDN_BIN}/start_jmdn_wrapper.sh</string>
    </array>
    <key>WorkingDirectory</key> <string>${JMDN_DATA}</string>
    <key>RunAtLoad</key>        <true/>
    <key>KeepAlive</key>        <true/>
    <key>StandardOutPath</key>  <string>${JMDN_LOG}/jmdn.log</string>
    <key>StandardErrorPath</key><string>${JMDN_LOG}/jmdn.err</string>
    <key>EnvironmentVariables</key>
    <dict>
        <key>WORK_DIR</key>  <string>${JMDN_DATA}</string>
        <key>DATA_DIR</key>  <string>${JMDN_DATA}/data</string>
    </dict>
</dict>
</plist>
PLIST
    chmod 644 "${launchd_dir}/com.jmdn.jmdn.plist"
    launchctl load "${launchd_dir}/com.jmdn.jmdn.plist" || true
    log_ok "Created launchd com.jmdn.jmdn.plist"
}

install_local_openrc() {
    # Install Postgres
    if ! command -v psql &>/dev/null; then
        apk add --no-cache postgresql postgresql-client
    fi
    rc-update add postgresql boot
    rc-service postgresql start || true
    # wal_level for CDC — Alpine stores data under /var/lib/postgresql/data/
    local pg_conf=""
    for candidate in \
        "/var/lib/postgresql/data/postgresql.conf" \
        "/etc/postgresql/postgresql.conf"; do
        [ -f "${candidate}" ] && { pg_conf="${candidate}"; break; }
    done
    if [ -n "${pg_conf}" ]; then
        grep -q "^wal_level" "${pg_conf}" \
            && sed -i "s/^wal_level.*/wal_level = logical/" "${pg_conf}" \
            || echo "wal_level = logical" >> "${pg_conf}"
        grep -q "^max_replication_slots" "${pg_conf}" \
            && sed -i "s/^max_replication_slots.*/max_replication_slots = 4/" "${pg_conf}" \
            || echo "max_replication_slots = 4" >> "${pg_conf}"
        grep -q "^max_wal_senders" "${pg_conf}" \
            && sed -i "s/^max_wal_senders.*/max_wal_senders = 4/" "${pg_conf}" \
            || echo "max_wal_senders = 4" >> "${pg_conf}"
        # Cap the WAL a stalled or abandoned replication slot can hold (see jmdn_default.yaml thebe.cdc).
        grep -q "^max_slot_wal_keep_size" "${pg_conf}" \
            && sed -i "s/^max_slot_wal_keep_size.*/max_slot_wal_keep_size = 2GB/" "${pg_conf}" \
            || echo "max_slot_wal_keep_size = 2GB" >> "${pg_conf}"
        rc-service postgresql restart || true
        log_ok "WAL settings patched in ${pg_conf}"
    else
        log_warn "postgresql.conf not found — patch wal_level=logical manually before enabling CDC."
    fi
    sleep 2
    psql -U postgres -c "CREATE PUBLICATION thebe_pub FOR ALL TABLES;" 2>/dev/null \
        || log_warn "thebe_pub already exists — skipping."
    log_ok "PostgreSQL enabled"

    # Install Redis
    if ! command -v redis-server &>/dev/null; then
        apk add --no-cache redis
    fi
    rc-update add redis boot
    rc-service redis start || true
    log_ok "Redis enabled"

    # JMDN OpenRC service
    cat > /etc/init.d/jmdn <<OPENRC
#!/sbin/openrc-run
description="JMDT Decentralized Network Node (jmdn)"
command="${JMDN_BIN}/start_jmdn_wrapper.sh"
command_background="true"
pidfile="/var/run/jmdn.pid"
directory="${JMDN_DATA}"
depend() { need net postgresql redis; }
start_pre() { checkpath -d -m 0755 "\$directory"; }
OPENRC
    chmod 755 /etc/init.d/jmdn
    rc-update add jmdn boot
    log_ok "Created OpenRC jmdn service"
}

install_local_rcd() {
    # Postgres + Redis assumed installed via pkg; just enable them
    if [ -f "/usr/local/etc/rc.d/postgresql" ]; then
        sysrc postgresql_enable=YES
        service postgresql start || true
        # WAL patch for CDC — FreeBSD path
        local pg_conf="/usr/local/etc/postgresql/postgresql.conf"
        if [ -f "${pg_conf}" ]; then
            grep -q "^wal_level" "${pg_conf}" \
                && sed -i '' "s/^wal_level.*/wal_level = logical/" "${pg_conf}" \
                || echo "wal_level = logical" >> "${pg_conf}"
            grep -q "^max_replication_slots" "${pg_conf}" \
                && sed -i '' "s/^max_replication_slots.*/max_replication_slots = 4/" "${pg_conf}" \
                || echo "max_replication_slots = 4" >> "${pg_conf}"
            grep -q "^max_wal_senders" "${pg_conf}" \
                && sed -i '' "s/^max_wal_senders.*/max_wal_senders = 4/" "${pg_conf}" \
                || echo "max_wal_senders = 4" >> "${pg_conf}"
            # Cap the WAL a stalled or abandoned replication slot can hold (see jmdn_default.yaml thebe.cdc).
            grep -q "^max_slot_wal_keep_size" "${pg_conf}" \
                && sed -i '' "s/^max_slot_wal_keep_size.*/max_slot_wal_keep_size = 2GB/" "${pg_conf}" \
                || echo "max_slot_wal_keep_size = 2GB" >> "${pg_conf}"
            service postgresql restart || true
            log_ok "WAL settings patched in ${pg_conf}"
        else
            log_warn "${pg_conf} not found — patch wal_level=logical manually before enabling CDC."
        fi
        log_ok "PostgreSQL enabled"
    else
        log_warn "postgresql rc.d not found — install via: pkg install postgresql16-server"
    fi
    if [ -f "/usr/local/etc/rc.d/redis" ]; then
        sysrc redis_enable=YES
        service redis start || true
        log_ok "Redis enabled"
    else
        log_warn "redis rc.d not found — install via: pkg install redis"
    fi

    # JMDN rc.d service
    cat > /usr/local/etc/rc.d/jmdn <<RCD
#!/bin/sh
# PROVIDE: jmdn
# REQUIRE: NETWORKING postgresql redis
# KEYWORD: shutdown
. /etc/rc.subr
name="jmdn"; rcvar="jmdn_enable"
pidfile="/var/run/\${name}.pid"
load_rc_config \${name}
: \${jmdn_enable:="NO"}
: \${jmdn_workdir:="${JMDN_DATA}"}
command="${JMDN_BIN}/start_jmdn_wrapper.sh"
start_cmd="\${name}_start"
stop_cmd="\${name}_stop"
jmdn_start() {
    /usr/sbin/daemon -u root -p \${pidfile} -f -D \${jmdn_workdir} \
        env WORK_DIR="\${jmdn_workdir}" DATA_DIR="\${jmdn_workdir}/data" \
        \${command}
}
jmdn_stop() { [ -f \${pidfile} ] && kill -TERM \$(cat \${pidfile}); }
run_rc_command "\$1"
RCD
    chmod 755 /usr/local/etc/rc.d/jmdn
    sysrc jmdn_enable=YES
    log_ok "Created rc.d jmdn service"
}

################################################################################
# Main
################################################################################

log_info "Detected platform: ${PLATFORM} (service manager: ${SVC_MANAGER})"
if [ "${UNIT_ONLY}" = true ]; then
    [ "${SVC_MANAGER}" = "systemd" ] || log_die "${UNIT_ONLY_SYSTEMD_ONLY_MSG}"
    # Render this release's unit next to the installed one, then:
    #   - refuse (nothing written) when it would start jmdn differently from the
    #     installed unit: a local change to those lines is the operator's to
    #     carry over (docs/block-apply-halt.md lists the lines this adds);
    #   - otherwise keep the installed unit as <unit>.before-unit-only-<UTC
    #     time> (not *.service, so systemd ignores it), show the diff, and move
    #     the new unit into place in one rename (a full disk cannot leave a
    #     truncated unit).
    # With --check, render into a temp file outside the unit directory, report
    # which of those three outcomes --unit-only would have, and stop.
    if [ "${UNIT_CHECK}" = true ]; then
        UNIT_OUT="$(mktemp "${TMPDIR:-/tmp}/${APP_NAME}.service.check.XXXXXX")"
    else
        UNIT_OUT="$(mktemp "${UNIT_FILE}.new.XXXXXX")"
    fi
    trap 'rm -f "${UNIT_OUT}"' EXIT
    case "${INSTALL_MODE}" in
        local)  write_jmdn_systemd_unit_local ;;
        docker) write_jmdn_systemd_unit_docker ;;
        *) log_die "Unknown mode '${INSTALL_MODE}'. Use --mode local or --mode docker." ;;
    esac
    chmod 0644 "${UNIT_OUT}"
    # --check must never reach the write below, even if the unit vanished
    # after the existence check above.
    if [ "${UNIT_CHECK}" = true ] && [ ! -f "${UNIT_FILE}" ]; then
        log_die "--unit-only --check: ${UNIT_FILE} disappeared during the check; nothing was changed."
    fi
    if [ -f "${UNIT_FILE}" ]; then
        if cmp -s "${UNIT_FILE}" "${UNIT_OUT}"; then
            log_ok "Unit unchanged: ${UNIT_FILE} already matches this release."
            exit 0
        fi
        start_keys="${UNIT_ONLY_START_KEYS}"
        if [ "${UNIT_CHECK}" = true ]; then
            log_info "--unit-only --check: ${UNIT_FILE} differs from this release's unit (mode: ${INSTALL_MODE}); nothing is changed:"
            diff -u --label "${UNIT_FILE} (installed)" --label "${UNIT_FILE} (this release)" "${UNIT_FILE}" "${UNIT_OUT}" || true
        fi
        if ! start_diff="$(diff <(grep -E "${start_keys}" "${UNIT_FILE}" || true) <(grep -E "${start_keys}" "${UNIT_OUT}" || true))"; then
            log_error "${UNIT_FILE} starts jmdn differently from this release's unit (installed: <, release: >):"
            printf '%s\n' "${start_diff}" >&2
            if [ "${UNIT_CHECK}" = true ]; then
                # The lines of this release's unit that the installed one lacks,
                # other than the start lines (shown above), by section: what
                # the operator carries over by hand.
                carry_over="$(awk -v keys="${start_keys}" '
                    FNR == 1 { sec = "" }
                    /^\[.*\]$/ { sec = $0; next }
                    /^[ \t]*([#;].*)?$/ { next }
                    FILENAME == ARGV[1] { have[sec SUBSEP $0] = 1; next }
                    ($0 ~ keys) || ((sec SUBSEP $0) in have) { next }
                    { if (sec != last) { print sec; last = sec } print }
                ' "${UNIT_FILE}" "${UNIT_OUT}")"
                if [ -n "${carry_over}" ]; then
                    log_error "Lines to carry over into ${UNIT_FILE} by hand (in this release's unit, not in yours; the start lines are above):"
                    printf '%s\n' "${carry_over}" >&2
                else
                    log_error "No lines to carry over besides the start lines above."
                fi
                log_error "--unit-only would change nothing (it refuses). ${UNIT_ONLY_CARRY_OVER_MSG}"
                exit "${EXIT_CHECK_WOULD_REFUSE}"
            fi
            log_die "--unit-only changed nothing. ${UNIT_ONLY_CARRY_OVER_MSG}"
        fi
        if [ "${UNIT_CHECK}" = true ]; then
            log_info "--unit-only would rewrite ${UNIT_FILE} as shown above (the start lines match). Nothing was changed."
            exit "${EXIT_CHECK_WOULD_UPDATE}"
        fi
        prev_unit="${UNIT_FILE}.before-unit-only-$(date -u +%Y%m%dT%H%M%SZ)"
        cp -p "${UNIT_FILE}" "${prev_unit}"
        log_info "Changes to ${UNIT_FILE} (previous copy: ${prev_unit}):"
        diff -u "${prev_unit}" "${UNIT_OUT}" || true
    fi
    # Second guard: --check exits above on every path; never write with it.
    [ "${UNIT_CHECK}" != true ] || log_die "--unit-only --check reached the write step; refusing (nothing was changed)."
    mv -f "${UNIT_OUT}" "${UNIT_FILE}"
    trap - EXIT
    svc_reload_daemon
    log_ok "Rewrote ${UNIT_FILE} (mode: ${INSTALL_MODE}) and reloaded systemd; jmdn was not restarted."
    log_info "The new unit applies at jmdn's next (re)start. Check: systemctl show ${APP_NAME} -p RestartPreventExitStatus"
    exit 0
fi

log_info "Install mode: ${INSTALL_MODE}"
log_info "Note: DuckDB is embedded — no daemon required."

case "${INSTALL_MODE}" in
    local)  install_local  ;;
    docker) install_docker ;;
    *) log_die "Unknown mode '${INSTALL_MODE}'. Use --mode local or --mode docker." ;;
esac

log_ok "Services installed (mode: ${INSTALL_MODE})"

# needrestart must not restart jmdn or its databases after the daily unattended
# upgrade (Scripts/setup_needrestart.sh; JMDN_NEEDRESTART_OVERRIDE=0 skips it).
# Full install only: --unit-only and --unit-only --check exit above, untouched.
if [ "${SVC_MANAGER}" = "systemd" ]; then
    bash "${SCRIPT_DIR}/setup_needrestart.sh" </dev/null \
        || log_warn "needrestart override not installed (above); unattended upgrades may restart jmdn. Retry: sudo ${SCRIPT_DIR}/setup_needrestart.sh"
fi

# ── Run Postgres DB setup ─────────────────────────────────────────────────────
echo ""
echo "━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━"
echo " Next: Postgres DB setup"
echo "━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━"
echo ""
echo "  Creates the jmdn user/database, sets WAL config, wires CDC and caps replication-slot WAL."
read -r -p "Run setup_postgres.sh now? (Y/n): " run_pg
if [[ "${run_pg}" != "n" && "${run_pg}" != "N" ]]; then
    bash "${SCRIPT_DIR}/setup_postgres.sh" --mode "${INSTALL_MODE}"
else
    log_info "Skipped. Run manually:"
    log_info "  sudo ${SCRIPT_DIR}/setup_postgres.sh --mode ${INSTALL_MODE}"
fi
