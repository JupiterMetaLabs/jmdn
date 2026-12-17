#!/usr/bin/env bash
################################################################################
# setup_needrestart.sh - stop needrestart from restarting jmdn and its databases
#
# USAGE:
#   sudo ./Scripts/setup_needrestart.sh             # install or update the override
#   ./Scripts/setup_needrestart.sh --check          # report present / absent / differs; change nothing
#   ./Scripts/setup_needrestart.sh --print          # print the file this release installs
#   ./Scripts/setup_needrestart.sh --validate FILE  # check that FILE loads as this override
#
# On Ubuntu and Debian, unattended-upgrades installs package updates every day
# and needrestart then restarts every service that still uses an old library.
# Every node upgrades in the same window, so jmdn, PostgreSQL and Redis restart
# on many nodes at nearly the same time (on 2026-12-09 this restarted jmdn on
# most validators and the sequencer of one network within minutes). This script
# installs
#   /etc/needrestart/conf.d/50-jmdn-no-autorestart.conf   (0644 root:root)
# which sets needrestart's override_rc to 0 for jmdn.service,
# orchestrator.service (the sequencer's orchestrator unit; also
# jmdt-orchestrator.service, the name the first version of the file used),
# postgresql[@...].service and redis[-server].service:
# needrestart never restarts them and lists them as deferred instead
# (`sudo needrestart -r l`); the operator restarts them, one node at a time.
# needrestart reads /etc/needrestart/conf.d/*.conf after its main config
# (https://github.com/liske/needrestart/blob/master/ex/needrestart.conf).
# The managed fleet gets the same file from jmdt-ops.
#
# install_services.sh (full install, systemd) and deploy.sh (systemd) run this
# script. It never starts, stops or restarts a service.
#
# Install (no argument):
#   - does nothing, with a one-line note, when needrestart is not installed
#     (no /etc/needrestart and no needrestart command) or when
#     JMDN_NEEDRESTART_OVERRIDE=0 (opt-out; also false/no/off). An existing
#     file is left in place on opt-out; remove it by hand.
#   - leaves the file alone when its override lines already match (comment
#     lines are not compared, so the jmdt-ops copy counts as present); fixes
#     only the mode and owner when just those differ.
#   - otherwise writes the file to a temp file next to it (name not ending in
#     .conf, so needrestart never reads a partial file), checks it with perl
#     the way needrestart loads it, and renames it into place. A file that
#     fails the check is not installed. Creates conf.d when needed.
#   - needs root, except with JMDN_NEEDRESTART_DIR (below).
#
# --check (read-only, root not needed): prints whether the file is present (as
# this release installs it), absent, or differs (override lines, mode or
# owner; the diff of the override lines is shown). Writes nothing at all.
#
# Exit codes:
#    0  installed, already in place, or skipped (install); present (--check);
#       the file is valid (--validate)
#    3  --check: skipped, needrestart is not installed or the override is
#       turned off (JMDN_NEEDRESTART_OVERRIDE=0)
#   10  --check: absent (an install would write it)
#   11  --check: differs (an install would rewrite it, or fix its mode/owner)
#    1  error: the check failed (nothing installed), not root, unreadable
#       file, unknown argument, ...
#
# Environment:
#   JMDN_NEEDRESTART_OVERRIDE=0   do not install (opt-out). sudo drops variables
#                                 from your shell: pass it on the sudo line,
#                                 e.g. sudo JMDN_NEEDRESTART_OVERRIDE=0 ./Scripts/deploy.sh
#   JMDN_NEEDRESTART_DIR=DIR      use DIR instead of /etc/needrestart (tests,
#                                 scratch runs). needrestart counts as installed
#                                 when DIR exists, no root is needed, and the
#                                 file is expected to be owned by the caller.
################################################################################

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=lib/platform.sh
source "${SCRIPT_DIR}/lib/platform.sh"

NR_FILE_NAME="50-jmdn-no-autorestart.conf"
NR_DEFAULT_DIR="/etc/needrestart"
if [ -n "${JMDN_NEEDRESTART_DIR:-}" ]; then
    NR_DIR="${JMDN_NEEDRESTART_DIR}"
    NR_SCRATCH=true
else
    NR_DIR="${NR_DEFAULT_DIR}"
    NR_SCRATCH=false
fi
NR_CONF_D="${NR_DIR}/conf.d"
NR_FILE="${NR_CONF_D}/${NR_FILE_NAME}"
NR_MODE="644"

EXIT_CHECK_SKIPPED=3
EXIT_CHECK_ABSENT=10
EXIT_CHECK_DIFFERS=11

usage() { sed -n '3,9p' "${BASH_SOURCE[0]}" | sed 's/^# \{0,1\}//'; }

ACTION="install"
VALIDATE_FILE=""
case "${1:-}" in
    "") ;;
    --check) ACTION="check" ;;
    --print) ACTION="print" ;;
    --validate)
        ACTION="validate"
        VALIDATE_FILE="${2:-}"
        [ -n "${VALIDATE_FILE}" ] || log_die "--validate needs a FILE."
        shift
        ;;
    -h|--help) usage; exit 0 ;;
    *) log_die "Unknown argument '$1'. Usage: $0 [--check | --print | --validate FILE]" ;;
esac
[ "$#" -le 1 ] || log_die "Too many arguments. Usage: $0 [--check | --print | --validate FILE]"

# The file this release installs. The four override lines must stay identical
# to the jmdt-ops copy (the managed fleet); the comments may differ.
render_override() {
    cat <<'EOF'
# /etc/needrestart/conf.d/50-jmdn-no-autorestart.conf
#
# Managed by jmdn (Scripts/setup_needrestart.sh; run by install_services.sh and
# deploy.sh) and, on the managed fleet, by jmdt-ops. Changes to the four lines
# below are reverted at the next install or deploy.
#
# Why: unattended-upgrades upgrades packages every day and needrestart then
# restarts services that use an upgraded library. Every node upgrades in the
# same window, so jmdn and its databases restarted on many nodes at nearly the
# same time (2026-12-09). With override_rc 0, needrestart never restarts these
# services and lists them as deferred instead. Restart them yourself, one node
# at a time:
#   sudo needrestart -r l          # list what is pending
#   sudo systemctl restart jmdn    # then the next node, once this one is in sync
#
# Remove: sudo rm /etc/needrestart/conf.d/50-jmdn-no-autorestart.conf
# and run jmdn's scripts with JMDN_NEEDRESTART_OVERRIDE=0 so they do not put it
# back (on the managed fleet, change it in jmdt-ops instead).
# See GETTING_STARTED.md, "Automatic restarts after package upgrades".
$nrconf{override_rc}{qr(^jmdn\.service$)} = 0;
$nrconf{override_rc}{qr(^(jmdt-)?orchestrator\.service$)} = 0;
$nrconf{override_rc}{qr(^postgresql(@.+)?\.service$)} = 0;
$nrconf{override_rc}{qr(^redis(-server)?\.service$)} = 0;
EOF
}

# validate_override FILE: loads FILE as needrestart loads a conf.d snippet
# (eval do, into %nrconf with an override_rc hashref) and fails on a load
# error, a missing, extra or non-zero override key, or a service name the
# overrides do not cover.
validate_override() {
    local file="$1"
    command -v perl >/dev/null 2>&1 || { log_error "perl not found; cannot check ${file} (needrestart itself needs perl)."; return 1; }
    perl -e '
        use strict;
        use warnings;
        our %nrconf = (override_rc => {});
        my $fn = shift @ARGV;
        -r $fn or die "cannot read $fn\n";
        # As needrestart loads /etc/needrestart/conf.d/*.conf.
        eval do { local(@ARGV, $/) = $fn; <> };
        die "does not load: $@" if $@;
        my $o = $nrconf{override_rc};
        ref($o) eq "HASH" or die "override_rc is not a hash reference\n";
        my @want = (
            qr(^jmdn\.service$),
            qr(^(jmdt-)?orchestrator\.service$),
            qr(^postgresql(@.+)?\.service$),
            qr(^redis(-server)?\.service$),
        );
        my %want = map { ("$_" => 1) } @want;
        for my $k (map { "$_" } @want) {
            exists $o->{$k} or die "missing override_rc key $k\n";
            defined $o->{$k} && $o->{$k} eq "0" or die "override_rc $k is not 0\n";
        }
        for my $k (keys %$o) {
            $want{$k} or die "unexpected override_rc key $k\n";
        }
        # needrestart takes the first matching regex in lexical order.
        for my $svc (qw(jmdn.service orchestrator.service jmdt-orchestrator.service postgresql.service
                        postgresql@18-main.service redis.service redis-server.service)) {
            my ($m) = grep { $svc =~ /$_/ } sort keys %$o;
            defined $m or die "no override_rc entry matches $svc\n";
            $o->{$m} eq "0" or die "$svc is matched by $m, which is not 0\n";
        }
        for my $svc (qw(jmdn-other.service xjmdn.service postgresql-x.service redis-sentinel.service ssh.service
                        orchestrator-x.service xorchestrator.service jmdt-orchestrator-x.service)) {
            !grep({ $svc =~ /$_/ } keys %$o) or die "an override_rc entry also matches $svc\n";
        }
    ' "${file}"
}

# The lines needrestart acts on: comments, blank lines and trailing
# whitespace dropped.
override_lines() { grep -vE '^[[:space:]]*(#|$)' | sed 's/[[:space:]]*$//'; }

expected_owner() {
    if [ "${NR_SCRATCH}" = true ]; then echo "$(id -u):$(id -g)"; else echo "0:0"; fi
}

# nr_state: prints "absent", "present", or "differs: <reasons>" (content,
# mode, owner, not a regular file). Fails when the file cannot be read.
nr_state() {
    local reasons=() mode owner
    if [ ! -e "${NR_FILE}" ] && [ ! -L "${NR_FILE}" ]; then echo "absent"; return 0; fi
    if [ -d "${NR_FILE}" ] && [ ! -L "${NR_FILE}" ]; then log_error "${NR_FILE} is a directory; move it away first."; return 1; fi
    if [ -L "${NR_FILE}" ] || [ ! -f "${NR_FILE}" ]; then echo "differs: not a regular file"; return 0; fi
    [ -r "${NR_FILE}" ] || { log_error "cannot read ${NR_FILE}. Run as root, or as a user that can read it."; return 1; }
    if [ "$(override_lines < "${NR_FILE}")" != "$(render_override | override_lines)" ]; then reasons+=("content"); fi
    mode="$(stat -c '%a' "${NR_FILE}")"
    [ "${mode}" = "${NR_MODE}" ] || reasons+=("mode ${mode}, want ${NR_MODE}")
    owner="$(stat -c '%u:%g' "${NR_FILE}")"
    [ "${owner}" = "$(expected_owner)" ] || reasons+=("owner ${owner}, want $(expected_owner)")
    if [ "${#reasons[@]}" -eq 0 ]; then echo "present"; return 0; fi
    printf 'differs: %s' "${reasons[0]}"
    if [ "${#reasons[@]}" -gt 1 ]; then printf '; %s' "${reasons[@]:1}"; fi
    echo
}

override_disabled() {
    case "$(printf '%s' "${JMDN_NEEDRESTART_OVERRIDE:-}" | tr '[:upper:]' '[:lower:]')" in
        0|false|no|off) return 0 ;;
        *) return 1 ;;
    esac
}

needrestart_installed() {
    [ -d "${NR_DIR}" ] && return 0
    [ "${NR_SCRATCH}" = true ] && return 1
    command -v needrestart >/dev/null 2>&1 || [ -x /usr/sbin/needrestart ]
}

# needrestart reads conf.d only if its main config has the conf.d loop (all
# packaged versions do); warn when a main config without it is found.
warn_if_conf_d_not_read() {
    local main="${NR_DIR}/needrestart.conf"
    if [ -f "${main}" ] && [ -r "${main}" ] && ! grep -q 'conf\.d' "${main}"; then
        log_warn "${main} does not read conf.d, so needrestart will ignore ${NR_FILE}. Add the conf.d loop from the packaged needrestart.conf."
    fi
}

case "${ACTION}" in
print)
    render_override
    exit 0
    ;;
validate)
    if validate_override "${VALIDATE_FILE}"; then
        log_ok "${VALIDATE_FILE} loads as the jmdn needrestart override."
        exit 0
    fi
    log_error "${VALIDATE_FILE} is not a valid jmdn needrestart override (above)."
    exit 1
    ;;
check)
    if override_disabled; then
        log_info "needrestart override: skipped (JMDN_NEEDRESTART_OVERRIDE=${JMDN_NEEDRESTART_OVERRIDE}); ${NR_FILE} is $( [ -e "${NR_FILE}" ] && echo present || echo absent ). Nothing was changed."
        exit "${EXIT_CHECK_SKIPPED}"
    fi
    if ! needrestart_installed; then
        log_info "needrestart override: skipped (needrestart is not installed: no ${NR_DIR}). Nothing was changed."
        exit "${EXIT_CHECK_SKIPPED}"
    fi
    state="$(nr_state)" || exit 1
    case "${state}" in
        present)
            log_ok "needrestart override: present (${NR_FILE}). Nothing was changed."
            warn_if_conf_d_not_read
            exit 0
            ;;
        absent)
            log_info "needrestart override: absent (${NR_FILE}); an install would write it. Nothing was changed."
            exit "${EXIT_CHECK_ABSENT}"
            ;;
        *)
            log_info "needrestart override: ${state} (${NR_FILE}); an install would fix it. Nothing was changed."
            if [[ "${state}" == *content* ]]; then
                diff -u --label "${NR_FILE} (installed, override lines)" --label "${NR_FILE} (this release, override lines)" \
                    <(override_lines < "${NR_FILE}") <(render_override | override_lines) || true
            fi
            exit "${EXIT_CHECK_DIFFERS}"
            ;;
    esac
    ;;
esac

# ── install ───────────────────────────────────────────────────────────────────
if override_disabled; then
    if [ -e "${NR_FILE}" ]; then
        log_info "needrestart override not installed (JMDN_NEEDRESTART_OVERRIDE=${JMDN_NEEDRESTART_OVERRIDE}); the existing ${NR_FILE} was left in place (remove it with: sudo rm ${NR_FILE})."
    else
        log_info "needrestart override not installed (JMDN_NEEDRESTART_OVERRIDE=${JMDN_NEEDRESTART_OVERRIDE})."
    fi
    exit 0
fi
if ! needrestart_installed; then
    log_info "needrestart is not installed (no ${NR_DIR}); no needrestart override needed."
    exit 0
fi
if [ "${NR_SCRATCH}" != true ]; then
    require_root
fi

state="$(nr_state)" || exit 1
case "${state}" in
present)
    log_ok "needrestart override already in place: ${NR_FILE}"
    warn_if_conf_d_not_read
    exit 0
    ;;
"differs: mode"*|"differs: owner"*)
    # Override lines match: fix only the mode/owner, keep the file (and its
    # comments, e.g. the jmdt-ops header).
    chmod "${NR_MODE}" "${NR_FILE}"
    if [ "$(id -u)" -eq 0 ]; then chown 0:0 "${NR_FILE}"; fi
    state="$(nr_state)" || exit 1
    [ "${state}" = present ] || log_die "could not fix ${NR_FILE}: ${state}"
    log_ok "needrestart override: fixed the mode/owner of ${NR_FILE}"
    warn_if_conf_d_not_read
    exit 0
    ;;
esac

if [ ! -d "${NR_CONF_D}" ]; then
    mkdir -p "${NR_CONF_D}"
    chmod 755 "${NR_CONF_D}"
fi
# Not *.conf, so needrestart never reads it while it is being written.
NR_TMP="$(mktemp "${NR_FILE}.XXXXXX")"
trap 'rm -f "${NR_TMP}"' EXIT
render_override > "${NR_TMP}"
if ! validate_override "${NR_TMP}"; then
    log_error "the needrestart override failed its check (above); ${NR_FILE} was not changed."
    exit 1
fi
chmod "${NR_MODE}" "${NR_TMP}"
if [ "$(id -u)" -eq 0 ]; then chown 0:0 "${NR_TMP}"; fi
if [ "${state}" != absent ]; then
    log_info "needrestart override: ${state}; replacing ${NR_FILE}:"
    if [ -f "${NR_FILE}" ] && [ -r "${NR_FILE}" ]; then
        diff -u --label "${NR_FILE} (old)" --label "${NR_FILE} (new)" "${NR_FILE}" "${NR_TMP}" || true
    fi
fi
mv -f "${NR_TMP}" "${NR_FILE}"
trap - EXIT
log_ok "Installed ${NR_FILE}: needrestart will not restart jmdn, the orchestrator, PostgreSQL or Redis (it lists them as deferred). No service was restarted."
warn_if_conf_d_not_read
exit 0
