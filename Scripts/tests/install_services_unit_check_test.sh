#!/usr/bin/env bash
################################################################################
# install_services_unit_check_test.sh - tests for
#   Scripts/install_services.sh --unit-only [--check]
#
# Self-contained; runs as a normal user and refuses real root (see below).
# It touches nothing outside a temp directory:
#   - the installed unit is a temp file (JMDN_UNIT_FILE);
#   - systemctl, id, uname, docker and mktemp are fakes on PATH (systemctl
#     only logs its arguments, so the real systemd is never called; mktemp
#     logs its template, then runs the real one);
#   - the commands a full install would run on the host (apt-get, sudo, psql,
#     ...) are fakes that only record the call, and any such call, or a full
#     install starting, fails the case;
#   - JMDN_SYSTEMD_RUN_DIR stands in for /run/systemd/system;
#   - TMPDIR is a temp directory, so a leftover --check temp file is caught;
#   - JMDN_NEEDRESTART_DIR is an empty temp directory: --unit-only must never
#     install the needrestart override (only a full install runs it).
# The fakes detect a host command; only running as a normal user prevents one.
# Run as real root, a regressed script that falls through to the full install
# would write /opt/jmdn, /etc/jmdn and postgresql.conf before a tripwire fires.
# The root path is still tested via the fake id (FAKE_UID=0).
#
# Usage: bash Scripts/tests/install_services_unit_check_test.sh   (not as root)
# Exit 0 when every case passes, 1 otherwise. KEEP_WORK=1 keeps the temp dir.
# JMDN_TEST_ALLOW_ROOT=1 allows real root (throwaway containers only).
################################################################################

set -euo pipefail

REAL_UID="$(command id -u)"
if [ "${REAL_UID}" -eq 0 ] && [ "${JMDN_TEST_ALLOW_ROOT:-}" != 1 ]; then
    echo "Run this test as a normal user: as root, a regressed install_services.sh could change the host." >&2
    echo "Set JMDN_TEST_ALLOW_ROOT=1 only in a throwaway container." >&2
    exit 1
fi

SCRIPT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)/install_services.sh"
[ -f "${SCRIPT}" ] || { echo "install_services.sh not found at ${SCRIPT}" >&2; exit 1; }

WORK="$(mktemp -d "${TMPDIR:-/tmp}/install_services_unit_check_test.XXXXXX")"
if [ "${KEEP_WORK:-}" = 1 ]; then
    echo "work dir kept: ${WORK}"
else
    trap 'rm -rf "${WORK}"' EXIT
fi

BIN="${WORK}/bin"
UNITDIR="${WORK}/systemd-system"
UNIT="${UNITDIR}/jmdn.service"
RUNDIR="${WORK}/run-systemd-system"
TMPD="${WORK}/tmp"
NRDIR="${WORK}/etc-needrestart"
SYSTEMCTL_LOG="${WORK}/systemctl.log"
MKTEMP_LOG="${WORK}/mktemp.log"
GUARD_LOG="${WORK}/guard.log"
OUT="${WORK}/out"
mkdir -p "${BIN}" "${UNITDIR}" "${RUNDIR}" "${TMPD}" "${NRDIR}"

REAL_ID="$(command -v id)"
REAL_UNAME="$(command -v uname)"
REAL_MKTEMP="$(command -v mktemp)"

# ── Fakes ─────────────────────────────────────────────────────────────────────
cat > "${BIN}/systemctl" <<EOF
#!/usr/bin/env bash
echo "\$*" >> "${SYSTEMCTL_LOG}"
exit 0
EOF
cat > "${BIN}/id" <<EOF
#!/usr/bin/env bash
if [ "\${1:-}" = "-u" ]; then echo "\${FAKE_UID:-1000}"; exit 0; fi
exec "${REAL_ID}" "\$@"
EOF
cat > "${BIN}/uname" <<EOF
#!/usr/bin/env bash
case "\${1:-}" in
    -s) echo Linux ;;
    -m) echo x86_64 ;;
    *) exec "${REAL_UNAME}" "\$@" ;;
esac
EOF
cat > "${BIN}/docker" <<'EOF'
#!/usr/bin/env bash
echo "fake docker must not be called by --unit-only" >&2
exit 99
EOF
cat > "${BIN}/mktemp" <<EOF
#!/usr/bin/env bash
echo "\$*" >> "${MKTEMP_LOG}"
exec "${REAL_MKTEMP}" "\$@"
EOF
chmod +x "${BIN}/systemctl" "${BIN}/id" "${BIN}/uname" "${BIN}/docker" "${BIN}/mktemp"
# Tripwires: none of these may run under --unit-only (with or without --check).
for cmd in apt-get sudo psql pg_lsclusters brew launchctl rc-update sysrc service openssl journalctl; do
    cat > "${BIN}/${cmd}" <<EOF
#!/usr/bin/env bash
echo "${cmd} \$*" >> "${GUARD_LOG}"
exit 97
EOF
    chmod +x "${BIN}/${cmd}"
done

# ── Helpers ───────────────────────────────────────────────────────────────────
# run [VAR=value ...] -- ARGS...: runs install_services.sh with the fakes; sets RC.
# Not root (FAKE_UID=1000) unless FAKE_UID=0 is passed.
run() {
    local envs=()
    while [ "$#" -gt 0 ] && [ "$1" != "--" ]; do envs+=("$1"); shift; done
    shift
    : > "${SYSTEMCTL_LOG}"
    : > "${MKTEMP_LOG}"
    : > "${GUARD_LOG}"
    RC=0
    (
        cd "${WORK}"
        env -u SERVICE_USER \
            PATH="${BIN}:${PATH}" \
            JMDN_UNIT_FILE="${UNIT}" \
            JMDN_SYSTEMD_RUN_DIR="${RUNDIR}" \
            TMPDIR="${TMPD}" \
            JMDN_NEEDRESTART_DIR="${NRDIR}" \
            FAKE_UID=1000 \
            ${envs[@]+"${envs[@]}"} \
            bash "${SCRIPT}" "$@"
    ) > "${OUT}" 2>&1 < /dev/null || RC=$?
}

FAILS=0
PASSES=0
CASE=""
fail() { echo "  FAIL: $*"; FAILS=$((FAILS + 1)); CASE_OK=false; }
begin() { CASE="$1"; CASE_OK=true; echo "== ${CASE}"; }
end() {
    if [ -s "${GUARD_LOG}" ]; then fail "host commands were called: $(tr '\n' ';' < "${GUARD_LOG}")"; fi
    if grep -qF "Install mode:" "${OUT}"; then fail "a full install started"; fi
    if [ -n "$(find "${NRDIR}" -mindepth 1 -print)" ]; then fail "the needrestart override step ran: $(find "${NRDIR}" -mindepth 1 -print)"; fi
    if [ "${CASE_OK}" = true ]; then
        PASSES=$((PASSES + 1)); echo "  ok"
    else
        echo "  --- output of the last run ---"; sed 's/^/  | /' "${OUT}"
    fi
}
expect_rc()       { [ "${RC}" -eq "$1" ] || fail "exit ${RC}, expected $1"; }
expect_out()      { grep -qF -- "$1" "${OUT}" || fail "output lacks: $1"; }
expect_not_out()  { if grep -qF -- "$1" "${OUT}"; then fail "output has: $1"; fi; }
expect_same()     { cmp -s "$1" "$2" || fail "$1 differs from $2"; }
expect_no_systemctl() { [ ! -s "${SYSTEMCTL_LOG}" ] || fail "systemctl was called: $(tr '\n' ';' < "${SYSTEMCTL_LOG}")"; }
# Nothing but the unit itself in the unit directory, nothing left in TMPDIR.
expect_no_side_files() {
    local extra
    extra="$(find "${UNITDIR}" -mindepth 1 ! -name jmdn.service -print)"
    [ -z "${extra}" ] || fail "unexpected files next to the unit: ${extra}"
    extra="$(find "${TMPD}" -mindepth 1 -print)"
    [ -z "${extra}" ] || fail "temp files left behind: ${extra}"
}
# Every temp file of the last run was created under TMPDIR (the check never
# writes next to the installed unit, so it needs no write access there).
expect_temp_only_in_tmpdir() {
    local t
    while IFS= read -r t; do
        case "${t}" in "${TMPD}"/*) ;; *) fail "temp file outside TMPDIR: mktemp ${t}" ;; esac
    done < "${MKTEMP_LOG}"
}
reset_unitdir() {
    find "${UNITDIR}" -mindepth 1 -delete
    find "${TMPD}" -mindepth 1 -delete
}

# ── Reference units, rendered by the script itself ────────────────────────────
# Plain --unit-only with --mode and no installed unit writes this release's
# unit (existing behaviour), which gives the exact text to compare against.
render() { # MODE OUTFILE [VAR=value ...]
    local mode="$1" outfile="$2"; shift 2
    reset_unitdir
    run FAKE_UID=0 "$@" -- --unit-only --mode "${mode}"
    if [ "${RC}" -ne 0 ] || [ ! -f "${UNIT}" ]; then
        echo "could not render the ${mode} reference unit (exit ${RC}):" >&2
        cat "${OUT}" >&2
        exit 1
    fi
    cp "${UNIT}" "${outfile}"
    reset_unitdir
}
render local  "${WORK}/release-local.service"
render docker "${WORK}/release-docker.service"
render local  "${WORK}/release-local-jmdn.service" SERVICE_USER=jmdn

# A unit from before RestartPreventExitStatus=65 / TimeoutStopSec: --unit-only updates it.
grep -v -e '^RestartPreventExitStatus=' -e '^TimeoutStopSec=' \
    "${WORK}/release-local.service" > "${WORK}/old-local.service"
# The 2026-12-03 fleet unit: no redis.service in After=/Requires=, so the start
# lines differ and --unit-only refuses.
sed -e 's/^After=.*/After=network.target postgresql.service/' \
    -e 's/^Requires=.*/Requires=postgresql.service/' \
    "${WORK}/old-local.service" > "${WORK}/old-local-no-redis.service"

# A docker unit installed where docker was at another path (root's PATH vs
# the caller's): same unit, docker at /usr/local/bin/docker.
sed -e "s|${BIN}/docker |/usr/local/bin/docker |" \
    "${WORK}/release-docker.service" > "${WORK}/release-docker-otherpath.service"
grep -q '^ExecStartPre=/usr/local/bin/docker compose' "${WORK}/release-docker-otherpath.service" \
    || { echo "could not build the other-path docker unit" >&2; exit 1; }
# ... and the same from before RestartPreventExitStatus=65 / TimeoutStopSec.
grep -v -e '^RestartPreventExitStatus=' -e '^TimeoutStopSec=' \
    "${WORK}/release-docker-otherpath.service" > "${WORK}/old-docker-otherpath.service"

# A unit from before the journald rate-limit pin (the fleet's units as of
# 2026-12-10): the comment block and the two LogRateLimit lines removed.
sed -e '/^# journald rate limit, pinned/,/^LogRateLimitBurst=/d' \
    "${WORK}/release-local.service" > "${WORK}/old-local-nopin.service"
grep -q '^LogRateLimitBurst=' "${WORK}/release-local.service" \
    || { echo "the release unit has no LogRateLimitBurst= line" >&2; exit 1; }
! grep -q '^LogRateLimit' "${WORK}/old-local-nopin.service" \
    || { echo "could not build the pre-pin unit" >&2; exit 1; }

install_unit() { reset_unitdir; cp "$1" "${UNIT}"; cp "$1" "${WORK}/installed.before"; }

# ── Cases ─────────────────────────────────────────────────────────────────────
begin "identical: --unit-only --check exits 0"
install_unit "${WORK}/release-local.service"
run -- --unit-only --check
expect_rc 0
expect_out "Unit unchanged: ${UNIT} already matches this release."
expect_same "${UNIT}" "${WORK}/installed.before"
expect_no_systemctl
expect_no_side_files
expect_temp_only_in_tmpdir
end

begin "identical (docker mode, taken from the unit): exits 0"
install_unit "${WORK}/release-docker.service"
run -- --unit-only --check
expect_rc 0
expect_out "mode 'docker' taken from the installed"
expect_same "${UNIT}" "${WORK}/installed.before"
expect_no_systemctl
expect_no_side_files
expect_temp_only_in_tmpdir
end

begin "docker binary kept from the installed unit: exits 0 when only the caller's docker path differs"
install_unit "${WORK}/release-docker-otherpath.service"
run -- --unit-only --check
expect_rc 0
expect_not_out "starts jmdn differently"
expect_same "${UNIT}" "${WORK}/installed.before"
expect_no_systemctl
expect_no_side_files
expect_temp_only_in_tmpdir
end

begin "docker_bin exported in the caller's environment is ignored (unit has no docker path to keep)"
# A local unit checked with --mode docker: there is no installed docker path,
# so the docker binary comes from PATH, never from an exported docker_bin.
install_unit "${WORK}/release-local.service"
run docker_bin=/opt/elsewhere/docker -- --unit-only --check --mode docker
expect_rc 6
expect_out "> ExecStartPre=${BIN}/docker compose -f"
expect_not_out "/opt/elsewhere/docker"
expect_same "${UNIT}" "${WORK}/installed.before"
expect_no_side_files
end

begin "docker unit at another docker path, missing settings: exits 10 (not 6), docker path not in the diff"
install_unit "${WORK}/old-docker-otherpath.service"
run -- --unit-only --check
expect_rc 10
expect_out "+RestartPreventExitStatus=65"
expect_out "+TimeoutStopSec=150"
expect_not_out "${BIN}/docker"
expect_not_out "starts jmdn differently"
expect_same "${UNIT}" "${WORK}/installed.before"
expect_no_systemctl
expect_no_side_files
expect_temp_only_in_tmpdir
end

begin "plain --unit-only on that docker unit rewrites it and keeps its docker path"
install_unit "${WORK}/old-docker-otherpath.service"
run FAKE_UID=0 -- --unit-only
expect_rc 0
expect_same "${UNIT}" "${WORK}/release-docker-otherpath.service"
grep -qx 'daemon-reload' "${SYSTEMCTL_LOG}" || fail "systemctl daemon-reload was not called"
end

begin "would update: exits 10, unit unchanged, diff shown"
install_unit "${WORK}/old-local.service"
run -- --unit-only --check
expect_rc 10
expect_out "+RestartPreventExitStatus=65"
expect_out "+TimeoutStopSec=30"
expect_out "--unit-only would rewrite ${UNIT} as shown above (the start lines match). Nothing was changed."
expect_not_out "starts jmdn differently"
expect_same "${UNIT}" "${WORK}/installed.before"
expect_no_systemctl
expect_no_side_files
expect_temp_only_in_tmpdir
end

begin "start lines differ (no redis.service): exits 6, unit unchanged, carry-over lines printed"
install_unit "${WORK}/old-local-no-redis.service"
run -- --unit-only --check
expect_rc 6
expect_out "+RestartPreventExitStatus=65"
expect_out "${UNIT} starts jmdn differently from this release's unit (installed: <, release: >):"
expect_out "< After=network.target postgresql.service"
expect_out "> After=network.target postgresql.service redis.service"
expect_out "< Requires=postgresql.service"
expect_out "> Requires=postgresql.service redis.service"
expect_out "Lines to carry over into ${UNIT} by hand"
expect_out "[Service]"
expect_out "RestartPreventExitStatus=65"
expect_out "TimeoutStopSec=30"
expect_out "--unit-only would change nothing (it refuses). Carry the lines in docs/block-apply-halt.md (\"Store diverged\") into your unit by hand, or set SERVICE_USER / reinstall if the difference is wrong."
# The carry-over block lists exactly the two missing settings under [Service].
carry="$(sed -n '/Lines to carry over/,/would change nothing/p' "${OUT}" | sed '1d;$d')"
[ "${carry}" = "$(printf '[Service]\nRestartPreventExitStatus=65\nTimeoutStopSec=30')" ] \
    || fail "carry-over block is not exactly [Service] + the two lines: ${carry}"
expect_same "${UNIT}" "${WORK}/installed.before"
expect_no_systemctl
expect_no_side_files
expect_temp_only_in_tmpdir
end

begin "--check without --unit-only: error, nothing done"
install_unit "${WORK}/old-local.service"
run -- --check --mode local
expect_rc 1
expect_out "--check is only valid with --unit-only"
expect_same "${UNIT}" "${WORK}/installed.before"
expect_no_systemctl
expect_no_side_files
expect_temp_only_in_tmpdir
end

begin "--unit-only --check, no installed unit: error, nothing created"
reset_unitdir
run -- --unit-only --check --mode local
expect_rc 1
expect_out "--unit-only: ${UNIT} not found."
[ ! -e "${UNIT}" ] || fail "${UNIT} was created"
expect_no_systemctl
expect_no_side_files
expect_temp_only_in_tmpdir
end

if [ "${REAL_UID}" -ne 0 ]; then
    begin "--unit-only --check, unit not readable: error, exit 1"
    install_unit "${WORK}/old-local.service"
    chmod 000 "${UNIT}"
    run -- --unit-only --check
    chmod 644 "${UNIT}"
    expect_rc 1
    expect_out "--unit-only: cannot read ${UNIT}."
    expect_not_out "taken from the installed"
    expect_same "${UNIT}" "${WORK}/installed.before"
    expect_no_systemctl
    expect_no_side_files
    expect_temp_only_in_tmpdir
    end
else
    echo "== --unit-only --check, unit not readable: skipped (real root reads any file)"
fi

begin "--unit-only --check, unit removed after the existence check: exit 1, nothing written"
install_unit "${WORK}/old-local.service"
RACEBIN="${WORK}/racebin"
mkdir -p "${RACEBIN}"
# chmod runs right after the render, after the existence check: move the
# unit away there, as if it were removed mid-check.
cat > "${RACEBIN}/chmod" <<RACE
#!/usr/bin/env bash
[ -f "${UNIT}" ] && mv "${UNIT}" "${WORK}/vanished.service"
exec "$(command -v chmod)" "\$@"
RACE
"$(command -v chmod)" +x "${RACEBIN}/chmod"
run PATH="${RACEBIN}:${BIN}:${PATH}" -- --unit-only --check
expect_rc 1
expect_out "disappeared during the check; nothing was changed."
[ ! -e "${UNIT}" ] || fail "${UNIT} was written by --check"
[ -f "${WORK}/vanished.service" ] || fail "the race was not simulated (chmod fake not used)"
expect_no_systemctl
expect_no_side_files
expect_temp_only_in_tmpdir
mv "${WORK}/vanished.service" "${WORK}/vanished.service.done" 2>/dev/null || true
end

begin "--unit-only --check, not systemd: 'systemd only' message, exit 7"
install_unit "${WORK}/old-local.service"
run JMDN_SYSTEMD_RUN_DIR="${WORK}/no-such-dir" -- --unit-only --check
expect_rc 7
expect_out "--unit-only supports systemd only (found "
expect_same "${UNIT}" "${WORK}/installed.before"
expect_no_systemctl
expect_no_side_files
expect_temp_only_in_tmpdir
end

begin "User= kept from the installed unit: exits 0 for a User=jmdn unit"
install_unit "${WORK}/release-local-jmdn.service"
run -- --unit-only --check
expect_rc 0
expect_same "${UNIT}" "${WORK}/installed.before"
expect_no_side_files
expect_temp_only_in_tmpdir
end

begin "SERVICE_USER overrides the installed User=: start lines differ, exit 6"
install_unit "${WORK}/release-local-jmdn.service"
run SERVICE_USER=root -- --unit-only --check
expect_rc 6
expect_out "using SERVICE_USER=root from your environment. sudo drops it"
expect_out "< User=jmdn"
expect_out "> User=root"
expect_out "No lines to carry over besides the start lines above."
expect_same "${UNIT}" "${WORK}/installed.before"
expect_no_side_files
expect_temp_only_in_tmpdir
end

begin "plain --unit-only on the would-update unit still rewrites it (as before)"
install_unit "${WORK}/old-local.service"
run FAKE_UID=0 -- --unit-only
expect_rc 0
expect_out "Rewrote ${UNIT} (mode: local) and reloaded systemd; jmdn was not restarted."
expect_same "${UNIT}" "${WORK}/release-local.service"
backup="$(find "${UNITDIR}" -name 'jmdn.service.before-unit-only-*' -print)"
if [ -z "${backup}" ]; then
    fail "no jmdn.service.before-unit-only-* backup"
else
    expect_same "${backup}" "${WORK}/installed.before"
fi
grep -qx 'daemon-reload' "${SYSTEMCTL_LOG}" || fail "systemctl daemon-reload was not called"
end

begin "plain --unit-only on the no-redis unit still refuses with exit 1 (as before)"
install_unit "${WORK}/old-local-no-redis.service"
run FAKE_UID=0 -- --unit-only
expect_rc 1
expect_out "--unit-only changed nothing. Carry the lines in docs/block-apply-halt.md"
expect_not_out "Lines to carry over"
expect_same "${UNIT}" "${WORK}/installed.before"
expect_no_systemctl
expect_no_side_files
end

begin "unit from before the journald pin: exits 10, pinned lines shown, start lines match"
install_unit "${WORK}/old-local-nopin.service"
run -- --unit-only --check
expect_rc 10
expect_out "+LogRateLimitIntervalSec=30s"
expect_out "+LogRateLimitBurst=10000"
expect_out "--unit-only would rewrite ${UNIT} as shown above (the start lines match). Nothing was changed."
expect_not_out "starts jmdn differently"
expect_same "${UNIT}" "${WORK}/installed.before"
expect_no_systemctl
expect_no_side_files
expect_temp_only_in_tmpdir
end

begin "plain --unit-only adds the journald pin to a unit from before it"
install_unit "${WORK}/old-local-nopin.service"
run FAKE_UID=0 -- --unit-only
expect_rc 0
expect_same "${UNIT}" "${WORK}/release-local.service"
grep -qx 'daemon-reload' "${SYSTEMCTL_LOG}" || fail "systemctl daemon-reload was not called"
end

begin "both release units pin the journald rate limit at the systemd default"
for u in "${WORK}/release-local.service" "${WORK}/release-docker.service"; do
    grep -qx 'LogRateLimitIntervalSec=30s' "${u}" || fail "${u##*/}: no LogRateLimitIntervalSec=30s"
    grep -qx 'LogRateLimitBurst=10000' "${u}" || fail "${u##*/}: no LogRateLimitBurst=10000"
    # In [Service], after SyslogIdentifier= (systemd ignores them elsewhere).
    awk '/^\[/{sec=$0} /^LogRateLimit/ && sec!="[Service]"{bad=1} END{exit bad}' "${u}" \
        || fail "${u##*/}: LogRateLimit outside [Service]"
done
end

echo
echo "${PASSES} passed, ${FAILS} failed check(s)"
[ "${FAILS}" -eq 0 ]
