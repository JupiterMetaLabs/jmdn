#!/usr/bin/env bash
################################################################################
# setup_needrestart_test.sh - tests for Scripts/setup_needrestart.sh
#
# Self-contained; runs as a normal user and refuses real root, like
# install_services_unit_check_test.sh. It touches nothing outside a temp
# directory:
#   - JMDN_NEEDRESTART_DIR points at a temp directory standing in for
#     /etc/needrestart (the script then needs no root and never reads /etc);
#   - systemctl, needrestart, service and apt-get are fakes on PATH that only
#     record the call, and any call fails the case (the script restarts
#     nothing);
#   - mktemp is a fake that logs its template, then runs the real one.
#
# Usage: bash Scripts/tests/setup_needrestart_test.sh   (not as root)
# Exit 0 when every case passes, 1 otherwise. KEEP_WORK=1 keeps the temp dir.
# JMDN_TEST_ALLOW_ROOT=1 allows real root (throwaway containers only).
################################################################################
# The needrestart snippets below are Perl: their $nrconf must not expand.
# shellcheck disable=SC2016

set -euo pipefail

REAL_UID="$(command id -u)"
if [ "${REAL_UID}" -eq 0 ] && [ "${JMDN_TEST_ALLOW_ROOT:-}" != 1 ]; then
    echo "Run this test as a normal user (set JMDN_TEST_ALLOW_ROOT=1 only in a throwaway container)." >&2
    exit 1
fi

SCRIPT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)/setup_needrestart.sh"
[ -f "${SCRIPT}" ] || { echo "setup_needrestart.sh not found at ${SCRIPT}" >&2; exit 1; }
command -v perl >/dev/null 2>&1 || { echo "perl is required for this test" >&2; exit 1; }

WORK="$(mktemp -d "${TMPDIR:-/tmp}/setup_needrestart_test.XXXXXX")"
if [ "${KEEP_WORK:-}" = 1 ]; then
    echo "work dir kept: ${WORK}"
else
    trap 'rm -rf "${WORK}"' EXIT
fi

BIN="${WORK}/bin"
NR="${WORK}/etc-needrestart"
CONFD="${NR}/conf.d"
FILE="${CONFD}/50-jmdn-no-autorestart.conf"
GUARD_LOG="${WORK}/guard.log"
MKTEMP_LOG="${WORK}/mktemp.log"
OUT="${WORK}/out"
mkdir -p "${BIN}"

REAL_MKTEMP="$(command -v mktemp)"
cat > "${BIN}/mktemp" <<EOF
#!/usr/bin/env bash
echo "\$*" >> "${MKTEMP_LOG}"
exec "${REAL_MKTEMP}" "\$@"
EOF
chmod +x "${BIN}/mktemp"
for cmd in systemctl needrestart service apt-get; do
    cat > "${BIN}/${cmd}" <<EOF
#!/usr/bin/env bash
echo "${cmd} \$*" >> "${GUARD_LOG}"
exit 97
EOF
    chmod +x "${BIN}/${cmd}"
done

# The four lines of the contract with jmdt-ops, verbatim.
CONTRACT_LINES='$nrconf{override_rc}{qr(^jmdn\.service$)} = 0;
$nrconf{override_rc}{qr(^(jmdt-)?orchestrator\.service$)} = 0;
$nrconf{override_rc}{qr(^postgresql(@.+)?\.service$)} = 0;
$nrconf{override_rc}{qr(^redis(-server)?\.service$)} = 0;'

# run [VAR=value ...] -- ARGS...: runs setup_needrestart.sh with the fakes; sets RC.
run() {
    local envs=()
    while [ "$#" -gt 0 ] && [ "$1" != "--" ]; do envs+=("$1"); shift; done
    shift
    : > "${GUARD_LOG}"
    : > "${MKTEMP_LOG}"
    RC=0
    (
        cd "${WORK}"
        env -u JMDN_NEEDRESTART_OVERRIDE \
            PATH="${BIN}:${PATH}" \
            JMDN_NEEDRESTART_DIR="${NR}" \
            ${envs[@]+"${envs[@]}"} \
            bash "${SCRIPT}" "$@"
    ) > "${OUT}" 2>&1 < /dev/null || RC=$?
}

FAILS=0
PASSES=0
fail() { echo "  FAIL: $*"; FAILS=$((FAILS + 1)); CASE_OK=false; }
begin() { CASE_OK=true; echo "== $1"; }
end() {
    if [ -s "${GUARD_LOG}" ]; then fail "service commands were called: $(tr '\n' ';' < "${GUARD_LOG}")"; fi
    if [ "${CASE_OK}" = true ]; then
        PASSES=$((PASSES + 1)); echo "  ok"
    else
        echo "  --- output of the last run ---"; sed 's/^/  | /' "${OUT}"
    fi
}
expect_rc()      { [ "${RC}" -eq "$1" ] || fail "exit ${RC}, expected $1"; }
expect_out()     { grep -qF -- "$1" "${OUT}" || fail "output lacks: $1"; }
expect_not_out() { if grep -qF -- "$1" "${OUT}"; then fail "output has: $1"; fi; }
expect_no_mktemp() { [ ! -s "${MKTEMP_LOG}" ] || fail "mktemp was called (a write): $(tr '\n' ';' < "${MKTEMP_LOG}")"; }
# Only the override itself in conf.d: no temp file left behind.
expect_no_side_files() {
    local extra
    [ -d "${CONFD}" ] || return 0
    extra="$(find "${CONFD}" -mindepth 1 ! -name 50-jmdn-no-autorestart.conf -print)"
    [ -z "${extra}" ] || fail "unexpected files in conf.d: ${extra}"
}
expect_installed() {
    [ -f "${FILE}" ] || { fail "${FILE} not installed"; return; }
    cmp -s "${FILE}" "${WORK}/release.conf" || fail "${FILE} is not this release's file"
    [ "$(stat -c '%a' "${FILE}")" = 644 ] || fail "mode $(stat -c '%a' "${FILE}"), expected 644"
}
fingerprint() { stat -c '%i %Y %s' "$1"; }
reset_nr() { rm -rf "${NR}"; }

# ── Reference: the file this release installs ────────────────────────────────
run -- --print
[ "${RC}" -eq 0 ] || { echo "--print failed:" >&2; cat "${OUT}" >&2; exit 1; }
cp "${OUT}" "${WORK}/release.conf"

# ── Cases ─────────────────────────────────────────────────────────────────────
begin "--print: the four contract lines verbatim, a header, nothing else active"
expect_rc 0
[ "$(grep -vE '^[[:space:]]*(#|$)' "${WORK}/release.conf")" = "${CONTRACT_LINES}" ] \
    || fail "active lines are not exactly the four contract lines"
grep -q '^# Managed by jmdn' "${WORK}/release.conf" || fail "no 'Managed by' header"
grep -q 'needrestart -r l' "${WORK}/release.conf" || fail "header does not say how to list pending restarts"
grep -q 'sudo rm /etc/needrestart/conf.d/50-jmdn-no-autorestart.conf' "${WORK}/release.conf" || fail "header does not say how to remove it"
end

begin "--validate: this release's file passes"
run -- --validate "${WORK}/release.conf"
expect_rc 0
expect_out "loads as the jmdn needrestart override"
end

bad() { # NAME CONTENT: --validate must reject CONTENT
    printf '%s\n' "$2" > "${WORK}/bad-$1.conf"
    begin "--validate rejects: $1"
    # A fixture that does not change the file would test nothing.
    if [ "$(grep -vE '^[[:space:]]*(#|$)' "${WORK}/bad-$1.conf")" = "${CONTRACT_LINES}" ]; then
        fail "fixture '$1' did not change the override lines"
    fi
    run -- --validate "${WORK}/bad-$1.conf"
    expect_rc 1
    expect_out "is not a valid jmdn needrestart override"
    end
}
bad "syntax error" "$(sed 's/ = 0;$/ = 0/' "${WORK}/release.conf")"
bad "missing key" "$(grep -v 'redis' "${WORK}/release.conf")"
bad "value not 0" "$(sed '0,/ = 0;$/s// = 1;/' "${WORK}/release.conf")"
bad "extra key" "$(cat "${WORK}/release.conf"; echo '$nrconf{override_rc}{qr(^ssh\.service$)} = 0;')"
bad "override_rc replaced by a non-hash" "$(cat "${WORK}/release.conf"; echo '$nrconf{override_rc} = 1;')"
bad "regex changed" "$(sed 's/qr(^jmdn\\.service\$)/qr(jmdn)/' "${WORK}/release.conf")"
# The first version of the file (jmdn v3.0.0-beta.8): its orchestrator entry named only
# jmdt-orchestrator.service, which misses the sequencer's unit orchestrator.service.
FIRST_VERSION_LINE='$nrconf{override_rc}{qr(^jmdt-orchestrator\.service$)} = 0;'
sed 's/qr(^(jmdt-)?orchestrator\\.service\$)/qr(^jmdt-orchestrator\\.service$)/' "${WORK}/release.conf" > "${WORK}/first-version.conf"
bad "first version (jmdt-orchestrator only)" "$(cat "${WORK}/first-version.conf")"
bad "dies" "$(cat "${WORK}/release.conf"; echo 'die "boom";')"

begin "needrestart not installed: install is a no-op with a note, exit 0"
reset_nr
run --
expect_rc 0
expect_out "needrestart is not installed"
[ ! -e "${NR}" ] || fail "${NR} was created"
expect_no_mktemp
end

begin "needrestart not installed: --check exits 3 (skipped)"
reset_nr
run -- --check
expect_rc 3
expect_out "skipped (needrestart is not installed"
[ ! -e "${NR}" ] || fail "${NR} was created"
end

begin "--check, absent: exits 10, writes nothing"
reset_nr; mkdir -p "${NR}"
run -- --check
expect_rc 10
expect_out "needrestart override: absent"
[ ! -e "${CONFD}" ] || fail "--check created conf.d"
expect_no_mktemp
end

begin "install: creates conf.d and the file (0644), validates it, restarts nothing"
reset_nr; mkdir -p "${NR}"
run --
expect_rc 0
expect_out "Installed ${FILE}"
expect_out "No service was restarted."
expect_installed
[ "$(stat -c '%a' "${CONFD}")" = 755 ] || fail "conf.d mode $(stat -c '%a' "${CONFD}"), expected 755"
grep -q "^${FILE}\.XXXXXX\$" "${MKTEMP_LOG}" || fail "temp file not next to the target (not *.conf): $(cat "${MKTEMP_LOG}")"
expect_no_side_files
end

begin "install, rerun: idempotent, the file is not touched"
before="$(fingerprint "${FILE}")"
sleep 1
run --
expect_rc 0
expect_out "needrestart override already in place"
[ "$(fingerprint "${FILE}")" = "${before}" ] || fail "file was rewritten"
expect_no_mktemp
expect_no_side_files
end

begin "--check, present: exits 0, writes nothing"
run -- --check
expect_rc 0
expect_out "needrestart override: present"
expect_no_mktemp
end

begin "install into an existing conf.d with other snippets: they are left alone"
reset_nr; mkdir -p "${CONFD}"; echo '$nrconf{restart} = "l";' > "${CONFD}/10-other.conf"
run --
expect_rc 0
expect_installed
[ "$(cat "${CONFD}/10-other.conf")" = '$nrconf{restart} = "l";' ] || fail "another snippet was changed"
rm -f "${CONFD}/10-other.conf"
end

begin "comments differ (e.g. the jmdt-ops header): present, not rewritten"
reset_nr; mkdir -p "${CONFD}"
{ echo "# Managed by jmdt-ops (another header)"; printf '%s\n' "${CONTRACT_LINES}"; } > "${FILE}"
chmod 644 "${FILE}"
before="$(fingerprint "${FILE}")"
run -- --check
expect_rc 0
run --
expect_rc 0
expect_out "already in place"
[ "$(fingerprint "${FILE}")" = "${before}" ] || fail "file was rewritten"
end

begin "--check, override lines differ: exits 11, diff shown, file unchanged"
reset_nr; mkdir -p "${CONFD}"
grep -v redis "${WORK}/release.conf" > "${FILE}"; chmod 644 "${FILE}"
cp "${FILE}" "${WORK}/edited.before"
run -- --check
expect_rc 11
expect_out "needrestart override: differs: content"
expect_out '+$nrconf{override_rc}{qr(^redis(-server)?\.service$)} = 0;'
cmp -s "${FILE}" "${WORK}/edited.before" || fail "--check changed the file"
expect_no_mktemp
end

begin "install, override lines differ: rewritten to this release's file"
run --
expect_rc 0
expect_out "replacing ${FILE}"
expect_installed
expect_no_side_files
end

begin "the first version installed (jmdt-orchestrator only): --check exits 11 showing the orchestrator line, install rewrites it"
reset_nr; mkdir -p "${CONFD}"
cp "${WORK}/first-version.conf" "${FILE}"; chmod 644 "${FILE}"
grep -qxF "${FIRST_VERSION_LINE}" "${FILE}" || fail "fixture is not the first version"
run -- --check
expect_rc 11
expect_out "differs: content"
expect_out "-${FIRST_VERSION_LINE}"
expect_out '+$nrconf{override_rc}{qr(^(jmdt-)?orchestrator\.service$)} = 0;'
run --
expect_rc 0
expect_out "replacing ${FILE}"
expect_installed
expect_no_side_files
end

begin "--check, mode 0600: exits 11 (mode), file unchanged"
chmod 600 "${FILE}"
run -- --check
expect_rc 11
expect_out "differs: mode 600, want 644"
[ "$(stat -c '%a' "${FILE}")" = 600 ] || fail "--check changed the mode"
end

begin "install, only the mode differs: mode fixed in place, content not rewritten"
before_inode="$(stat -c '%i' "${FILE}")"
run --
expect_rc 0
expect_out "fixed the mode/owner"
expect_installed
[ "$(stat -c '%i' "${FILE}")" = "${before_inode}" ] || fail "file was replaced instead of chmod"
expect_no_mktemp
end

begin "check fails (perl rejects it): nothing installed, no temp file left, exit 1"
reset_nr; mkdir -p "${NR}"
PERLBIN="${WORK}/perlbin"; mkdir -p "${PERLBIN}"
printf '#!/usr/bin/env bash\necho "fake perl: load failed" >&2\nexit 255\n' > "${PERLBIN}/perl"; chmod +x "${PERLBIN}/perl"
run PATH="${PERLBIN}:${BIN}:${PATH}" --
expect_rc 1
expect_out "failed its check"
[ ! -e "${FILE}" ] || fail "${FILE} was installed despite the failed check"
expect_no_side_files
end

begin "check fails on update: the existing file is kept"
reset_nr; mkdir -p "${CONFD}"
grep -v redis "${WORK}/release.conf" > "${FILE}"; chmod 644 "${FILE}"
cp "${FILE}" "${WORK}/edited.before"
run PATH="${PERLBIN}:${BIN}:${PATH}" --
expect_rc 1
cmp -s "${FILE}" "${WORK}/edited.before" || fail "the existing file was changed"
expect_no_side_files
end

begin "opt-out (JMDN_NEEDRESTART_OVERRIDE=0): install writes nothing, exit 0"
reset_nr; mkdir -p "${NR}"
run JMDN_NEEDRESTART_OVERRIDE=0 --
expect_rc 0
expect_out "needrestart override not installed (JMDN_NEEDRESTART_OVERRIDE=0)"
[ ! -e "${CONFD}" ] || fail "conf.d created despite the opt-out"
expect_no_mktemp
end

begin "opt-out (false/off/no, any case) works too"
for v in false OFF No; do
    run JMDN_NEEDRESTART_OVERRIDE="${v}" --
    [ "${RC}" -eq 0 ] || fail "exit ${RC} for ${v}"
    [ ! -e "${CONFD}" ] || fail "conf.d created despite JMDN_NEEDRESTART_OVERRIDE=${v}"
done
end

begin "opt-out with the file present: left in place, removal hint, --check exits 3"
reset_nr; mkdir -p "${CONFD}"; cp "${WORK}/release.conf" "${FILE}"; chmod 644 "${FILE}"
before="$(fingerprint "${FILE}")"
run JMDN_NEEDRESTART_OVERRIDE=0 --
expect_rc 0
expect_out "was left in place (remove it with: sudo rm ${FILE})"
[ "$(fingerprint "${FILE}")" = "${before}" ] || fail "file was changed"
run JMDN_NEEDRESTART_OVERRIDE=0 -- --check
expect_rc 3
expect_out "skipped (JMDN_NEEDRESTART_OVERRIDE=0)"
end

begin "JMDN_NEEDRESTART_OVERRIDE=1 installs as usual"
reset_nr; mkdir -p "${NR}"
run JMDN_NEEDRESTART_OVERRIDE=1 --
expect_rc 0
expect_installed
end

begin "main needrestart.conf without the conf.d loop: warning"
reset_nr; mkdir -p "${NR}"; echo '$nrconf{verbosity} = 1;' > "${NR}/needrestart.conf"
run --
expect_rc 0
expect_out "does not read conf.d"
end

begin "main needrestart.conf with the conf.d loop: no warning"
reset_nr; mkdir -p "${NR}"
printf '%s\n' 'if(-d q(/etc/needrestart/conf.d)) {' '  foreach my $fn (sort </etc/needrestart/conf.d/*.conf>) {' '  }' '}' > "${NR}/needrestart.conf"
run --
expect_rc 0
expect_not_out "does not read conf.d"
end

begin "target path is a directory: error, nothing changed"
reset_nr; mkdir -p "${FILE}"
run --
expect_rc 1
expect_out "is a directory"
[ -d "${FILE}" ] || fail "the directory was replaced"
end

begin "unknown argument / extra argument: exit 1"
run -- --bogus
expect_rc 1
expect_out "Unknown argument '--bogus'"
run -- --check extra
expect_rc 1
expect_out "Too many arguments"
end

echo
echo "${PASSES} passed, ${FAILS} failed check(s)"
[ "${FAILS}" -eq 0 ]
