#!/usr/bin/env bash
################################################################################
# deploy.sh — Robust Cross-Platform JMDN Updater & Deployer
################################################################################
#
# CHANGELOG:
# 2026-03-02: Complete rewrite for cross-platform support
#   - Replaced shebang with #!/usr/bin/env bash for portability
#   - Integrated lib/platform.sh for platform-agnostic service management
#   - Replaced all systemctl calls with svc_* helpers (systemd, launchd, rcd, openrc)
#   - Replaced hardcoded /usr/local/bin with $JMDN_BIN from platform detection
#   - Replaced journalctl with cross-platform log viewing (journalctl on systemd,
#     log show on launchd, tail on others)
#   - Replaced custom color functions with shared log_* functions
#   - Maintained atomic swap, rollback, and health check logic
#   - Preserved Ansible compatibility
#
# 2026-12-02: A diverged store is never rolled back
#   - jmdn exits 65 when its store diverged (thebedb.ErrDiverged) and records
#     a block-apply halt. A rollback would start the previous binary on that
#     store, and a binary older than v3.0.0-beta.4 writes to it again. On exit
#     65, or the "store diverged" line jmdn prints after this restart, this
#     script stops the service, keeps the new binary, does NOT roll back, and
#     exits 65. The node must be rebuilt (docs/block-apply-halt.md).
#   - That line can be seen on systemd (journal, exit status) and launchd
#     (jmdn.err / jmdn.log, only what was written after the restart).
#     Automatic rollback of a failed start is done on systemd only. On launchd,
#     OpenRC and rc.d a failed start stops the service and prints the manual
#     steps; OpenRC and rc.d, which keep no jmdn output, are watched for
#     SETTLE_TIMEOUT (120 s) before a start counts as good.
#   - Before the restart it updates the systemd unit from this checkout
#     (install_services.sh --unit-only), so RestartPreventExitStatus=65 is in
#     place on installs that predate it.
#
# 2026-12-10: needrestart override (systemd)
#   - Before the restart it installs /etc/needrestart/conf.d/50-jmdn-no-autorestart.conf
#     (Scripts/setup_needrestart.sh), so the daily unattended upgrade no longer
#     restarts jmdn, PostgreSQL and Redis on every node at once (2026-12-09).
#     JMDN_NEEDRESTART_OVERRIDE=0 skips it.
#
# Usage:
#   sudo ./Scripts/deploy.sh
#   (Ansible handles checking out the correct version before calling this)
#
# Supports:
#   - Linux (systemd, OpenRC)
#   - macOS (launchd)
#   - FreeBSD (rc.d)
################################################################################

set -euo pipefail

# 1. PREVENT HANGS
export GIT_TERMINAL_PROMPT=0
export GIT_ASKPASS=/bin/false

# 2. ENVIRONMENT
# Ensure Go is on PATH — critical for build.sh.
# Go is installed to /usr/local/go by setup_dependencies.sh.
export PATH="/usr/local/go/bin:${PATH}"

# 3. SOURCE PLATFORM LIBRARY
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
PROJECT_DIR="$(dirname "$SCRIPT_DIR")"
# shellcheck source=lib/platform.sh
source "${SCRIPT_DIR}/lib/platform.sh"

# 4. CONFIGURATION
APP_NAME="jmdn"
SERVICE_NAME="jmdn"
# Use cross-platform binary destination from platform detection
BINARY_DEST="${JMDN_BIN}/${APP_NAME}"
BINARY_NEW="${APP_NAME}.new"
BINARY_BAK="${BINARY_DEST}.bak"

# 5. DIRECTORY NAVIGATION
cd "$PROJECT_DIR"
log_info "Working directory: $(pwd)"
log_info "Detected platform: ${PLATFORM}"
log_info "Service manager: ${SVC_MANAGER}"

# 6. DEPENDENCIES (Safety Check)
log_info "Checking dependencies..."
if [ -x "./Scripts/setup_dependencies.sh" ]; then
    # Don't suppress output — failures must be visible for debugging
    ./Scripts/setup_dependencies.sh --all || log_warn "Dependency setup exited with code $? (non-fatal, continuing)"
else
    log_warn "setup_dependencies.sh not found, assuming environment is ready."
fi

# 7. BUILD (Using Standardized Build Script)
log_info "Building Binary..."

# Use dedicated build script
if [ -x "./Scripts/build.sh" ]; then
    # Build to temporary file
    if ./Scripts/build.sh .; then
        mv "${APP_NAME}" "${BINARY_NEW}"
        log_ok "Build Successful: ${BINARY_NEW}"
    else
        log_error "Build Script Failed!"
        exit 1
    fi
else
    log_error "Scripts/build.sh not found!"
    exit 1
fi

log_info "Artifact prepared: ${BINARY_NEW}"

# 8. ATOMIC SWAP
log_info "Performing atomic swap..."

# Backup existing deployment
if [ -f "${BINARY_DEST}" ]; then
    cp "${BINARY_DEST}" "${BINARY_BAK}"
    log_info "Backed up previous binary to ${BINARY_BAK}"
fi

# Set permissions before move so destination has correct perms atomically
chmod 755 "${BINARY_NEW}"
mv "${BINARY_NEW}" "${BINARY_DEST}"
log_ok "Binary deployed to ${BINARY_DEST}"

# Update wrapper script if changed
if [ -f "./Scripts/start_jmdn_wrapper.sh" ]; then
    WRAPPER_DEST="${JMDN_BIN}/start_jmdn_wrapper.sh"
    cp ./Scripts/start_jmdn_wrapper.sh "${WRAPPER_DEST}"
    chmod +x "${WRAPPER_DEST}"
    log_ok "Wrapper script updated at ${WRAPPER_DEST}"
fi

# 9. UNIT UPDATE (systemd): bring an existing install's unit to this release's
# template (RestartPreventExitStatus=65 and the stop timeout). It changes the
# unit only; nothing is restarted until step 10.
if [ "${SVC_MANAGER}" = "systemd" ] && [ -f "/etc/systemd/system/${SERVICE_NAME}.service" ] && [ -f ./Scripts/install_services.sh ]; then
    if bash ./Scripts/install_services.sh --unit-only </dev/null; then
        log_ok "systemd unit up to date with this release"
    else
        log_warn "Could not update the systemd unit (install_services.sh --unit-only failed); continuing with the installed unit."
    fi
fi

# 9b. NEEDRESTART (systemd): keep needrestart from restarting jmdn and its
# databases after the daily unattended upgrade (Scripts/setup_needrestart.sh;
# skipped without needrestart or with JMDN_NEEDRESTART_OVERRIDE=0). It restarts
# nothing.
if [ "${SVC_MANAGER}" = "systemd" ] && [ -f ./Scripts/setup_needrestart.sh ]; then
    bash ./Scripts/setup_needrestart.sh </dev/null \
        || log_warn "Could not install the needrestart override (above); continuing. Unattended upgrades may restart jmdn."
fi

# A diverged store (jmdn exit 65, docs/block-apply-halt.md) must never be
# rolled back: the previous binary would write to it again.
DIVERGED_MARKER="store diverged and must be rebuilt"
# launchd: jmdn's stderr and stdout files (install_services.sh plist); only the
# bytes written after the restart count, so an old line can never match.
LAUNCHD_PLIST=""
for f in "/Library/LaunchDaemons/com.jmdn.${SERVICE_NAME}.plist" "${HOME:-/root}/Library/LaunchAgents/com.jmdn.${SERVICE_NAME}.plist"; do
    if [ -f "$f" ]; then LAUNCHD_PLIST="$f"; break; fi
done
file_size() { if [ -f "$1" ]; then wc -c <"$1" | tr -d ' '; else echo 0; fi; }
ERR_OFF=0
LOG_OFF=0
# What jmdn printed since the restart (empty where it cannot be read). Captured
# whole, never piped into `grep -q`: under pipefail, grep stopping early makes
# the writer fail with SIGPIPE and a present line look absent.
new_output() {
    case "${SVC_MANAGER}" in
    systemd) journalctl -u "${SERVICE_NAME}" --since "${RESTART_AT} UTC" --no-pager 2>/dev/null || true ;;
    launchd)
        if [ -f "${JMDN_LOG}/jmdn.err" ]; then tail -c +"$((ERR_OFF + 1))" "${JMDN_LOG}/jmdn.err" 2>/dev/null || true; fi
        if [ -f "${JMDN_LOG}/jmdn.log" ]; then tail -c +"$((LOG_OFF + 1))" "${JMDN_LOG}/jmdn.log" 2>/dev/null || true; fi
        ;;
    *) : ;;
    esac
}
store_diverged() {
    local out
    if [ "${SVC_MANAGER}" = systemd ] && [ "$(systemctl show -p ExecMainStatus --value "${SERVICE_NAME}" 2>/dev/null || true)" = "65" ]; then
        return 0
    fi
    out="$(new_output)"
    grep -qF "${DIVERGED_MARKER}" <<<"${out}"
}
stop_diverged() {
    log_error "jmdn exited because the node's store diverged and must be rebuilt (exit 65)."
    log_error "NOT rolling back: the previous binary would write to the diverged store."
    if [ "${SVC_MANAGER}" = launchd ] && [ -n "${LAUNCHD_PLIST}" ]; then
        launchctl unload -w "${LAUNCHD_PLIST}" >/dev/null 2>&1 || true   # `launchctl stop` would be undone by KeepAlive; -w: also after a reboot
    else
        svc_stop "${SERVICE_NAME}" >/dev/null 2>&1 || true
    fi
    log_error "Service stopped and left stopped. Rebuild the node's store: docs/block-apply-halt.md, \"Store diverged\"."
    if [ "${SVC_MANAGER}" = launchd ] && [ -n "${LAUNCHD_PLIST}" ]; then
        log_error "The launchd job is disabled until you re-enable it after the rebuild: sudo launchctl load -w ${LAUNCHD_PLIST} (the next deploy.sh does this too)."
    fi
    grep -F "${DIVERGED_MARKER}" <<<"$(new_output)" | tail -3 || true
    exit 65
}

# 10. RESTART & HEALTH CHECK
log_info "Restarting ${SERVICE_NAME}..."
RESTART_AT="$(date -u '+%Y-%m-%d %H:%M:%S')"
ERR_OFF="$(file_size "${JMDN_LOG}/jmdn.err")"
LOG_OFF="$(file_size "${JMDN_LOG}/jmdn.log")"

# Reload daemon config (platform-aware)
svc_reload_daemon

# launchd: a job unloaded with -w (a diverged store stopped by an earlier run)
# must be re-enabled before it can start again
if [ "${SVC_MANAGER}" = launchd ] && [ -n "${LAUNCHD_PLIST}" ] && ! svc_status "${SERVICE_NAME}" >/dev/null 2>&1; then
    launchctl load -w "${LAUNCHD_PLIST}"
    log_info "Re-enabled and loaded the launchd job (${LAUNCHD_PLIST})"
fi

# Restart or start the service
if svc_status "${SERVICE_NAME}" >/dev/null 2>&1; then
    svc_restart "${SERVICE_NAME}"
    log_ok "Service restarted"
else
    svc_start "${SERVICE_NAME}"
    log_ok "Service started"
fi

HEALTH_RETRIES=10
HEALTH_DELAY=3
log_info "Waiting for service to stabilize (${HEALTH_RETRIES} retries)..."

SUCCESS=false
for i in $(seq 1 $HEALTH_RETRIES); do
    sleep "$HEALTH_DELAY"
    if store_diverged; then
        stop_diverged
    fi
    if svc_status "${SERVICE_NAME}" >/dev/null 2>&1; then
        log_ok "Deployment Complete! Service is RUNNING (attempt $i)."
        SUCCESS=true
        break
    fi
    log_warn "Health check attempt $i failed, retrying..."
done

# jmdn refuses a diverged store only once it has opened the store (after
# config, KV open and the SQL schema, which the first boot after an upgrade can
# take a while over), so "running" a few seconds after the restart does not
# yet mean the store was accepted. Where jmdn's output can be read (systemd,
# launchd), wait for its "thebedb: db init OK" line (up to STORE_OPEN_TIMEOUT
# seconds) and keep watching for exit 65 meanwhile. If the line never shows
# while the service stays up, warn and keep the deploy: rolling back a running
# node is not safer. (launchd's status only says the job is loaded, so there
# this wait is what notices a diverged store.)
STORE_OPEN_TIMEOUT="${STORE_OPEN_TIMEOUT:-300}"
if [ "$SUCCESS" = true ] && { [ "${SVC_MANAGER}" = "systemd" ] || [ "${SVC_MANAGER}" = "launchd" ]; }; then
    waited=0
    until grep -qF "thebedb: db init OK" <<<"$(new_output)"; do
        if store_diverged; then
            stop_diverged
        fi
        if ! svc_status "${SERVICE_NAME}" >/dev/null 2>&1; then
            log_error "jmdn stopped before opening its store."
            SUCCESS=false
            break
        fi
        if [ "$waited" -ge "$STORE_OPEN_TIMEOUT" ]; then
            if [ "${SVC_MANAGER}" = launchd ]; then
                # launchd's status only says the job is loaded: KeepAlive keeps
                # a crash-looping jmdn "running". No store line means no proof
                # it started: treat it as a failed start (stop + manual steps).
                log_error "jmdn did not log \"thebedb: db init OK\" within ${STORE_OPEN_TIMEOUT}s (launchd cannot tell a crash loop from a running job)."
                SUCCESS=false
            else
                log_warn "jmdn is running but did not log \"thebedb: db init OK\" within ${STORE_OPEN_TIMEOUT}s; check its log before relying on this node."
            fi
            break
        fi
        sleep "$HEALTH_DELAY"
        waited=$((waited + HEALTH_DELAY))
    done
elif [ "$SUCCESS" = true ]; then
    # OpenRC / rc.d: no jmdn output to read, so "running" 3 s after the start
    # proves little (jmdn reaches its store check only after config, KV and
    # Postgres are open). Keep watching for SETTLE_TIMEOUT seconds; a stop in
    # that window takes the no-rollback branch below.
    SETTLE_TIMEOUT="${SETTLE_TIMEOUT:-120}"
    waited=0
    while [ "$waited" -lt "$SETTLE_TIMEOUT" ]; do
        sleep "$HEALTH_DELAY"
        waited=$((waited + HEALTH_DELAY))
        if ! svc_status "${SERVICE_NAME}" >/dev/null 2>&1; then
            log_error "jmdn stopped ${waited}s after the restart."
            SUCCESS=false
            break
        fi
    done
fi

# A unit without RestartPreventExitStatus=65 restarts a diverged node in a
# loop, which can look "running" for a moment: check once more.
if store_diverged; then
    stop_diverged
fi

if [ "$SUCCESS" = true ]; then
    log_ok "Service Stable."
    # Optional: cleanup. Keeping backup for safety.
else
    log_error "Service failed to start after ${HEALTH_RETRIES} attempts!"

    # ROLLBACK, only where a diverged store would have been seen (systemd).
    # OpenRC and rc.d keep no jmdn output, so a store that diverged cannot be
    # told apart from any other failed start: rolling back could put the
    # previous binary on it. Stop and leave the decision to the operator.
    if [ "${SVC_MANAGER}" != "systemd" ]; then
        if [ "${SVC_MANAGER}" = launchd ] && [ -n "${LAUNCHD_PLIST}" ]; then
            launchctl unload -w "${LAUNCHD_PLIST}" >/dev/null 2>&1 || true   # KeepAlive would undo `launchctl stop`; the next deploy re-enables it
        else
            svc_stop "${SERVICE_NAME}" >/dev/null 2>&1 || true
        fi
        log_error "NOT rolling back automatically on ${SVC_MANAGER}: a diverged store cannot be detected here."
        log_error "jmdn is stopped; the new binary is in ${BINARY_DEST}, the previous one in ${BINARY_BAK}."
        log_error "Find out why: as the service's user, run jmdn in the foreground FROM ITS DATA DIRECTORY (its store paths are relative):"
        log_error "  cd ${JMDN_DATA} && env WORK_DIR=${JMDN_DATA} DATA_DIR=${JMDN_DATA}/data ${JMDN_BIN}/start_jmdn_wrapper.sh"
        log_error "The new binary checks the store before writing to it and exits 65 if it diverged; otherwise read why it fails (Ctrl-C to stop):"
        log_error "  - \"${DIVERGED_MARKER}\": rebuild the node's store (docs/block-apply-halt.md); never start the previous binary on it."
        log_error "  - anything else: roll back with: cp ${BINARY_BAK} ${BINARY_DEST}, then start the service."
        exit 1
    elif [ -f "${BINARY_BAK}" ]; then
        log_warn "Rolling back to previous version..."
        cp "${BINARY_BAK}" "${BINARY_DEST}"
        svc_restart "${SERVICE_NAME}"

        sleep 5
        if svc_status "${SERVICE_NAME}" >/dev/null 2>&1; then
            log_ok "Rollback successful. Service running on PREVIOUS version."
        else
            log_error "Rollback failed! Manual intervention required."
        fi
    else
        log_error "No backup available for rollback!"
    fi

    # Display service logs in a cross-platform way
    log_info "Recent service logs:"
    case "${SVC_MANAGER}" in
    systemd)
        journalctl -u "${SERVICE_NAME}" -n 50 --no-pager || true
        ;;
    launchd)
        log show --predicate "process==\"${SERVICE_NAME}\"" --last 1h 2>/dev/null | tail -50 || true
        ;;
    openrc | rcd)
        if [ -f "${JMDN_LOG}/${SERVICE_NAME}.log" ]; then
            tail -50 "${JMDN_LOG}/${SERVICE_NAME}.log" || true
        fi
        ;;
    *)
        log_warn "Unable to display logs for unknown service manager: ${SVC_MANAGER}"
        ;;
    esac

    exit 1
fi
