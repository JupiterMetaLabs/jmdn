#!/usr/bin/env bash
################################################################################
# bootstrap_template_check_test.sh - tests for the config template check in
# Scripts/jmdn_v3base_node_bootstrap.sh (step 1: consensus heights and removed
# keys).
#
# Self-contained: it extracts the check's Python (the heredoc that starts at
# `python3 - "$CANARY_YAML" <<'PY'`) from the script, runs it on temp
# templates, and touches nothing outside a temp directory. The bootstrap is not
# run. Needs python3 with PyYAML, as the bootstrap does; without it the test
# fails in CI (CI set, as GitHub Actions sets it) and elsewhere says so and
# exits 0.
#
# Usage: bash Scripts/tests/bootstrap_template_check_test.sh
# Exit 0 when every case passes, 1 otherwise. KEEP_WORK=1 keeps the temp dir.
################################################################################

set -euo pipefail

SCRIPT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)/jmdn_v3base_node_bootstrap.sh"
[ -f "${SCRIPT}" ] || { echo "jmdn_v3base_node_bootstrap.sh not found at ${SCRIPT}" >&2; exit 1; }
if ! python3 -c 'import yaml' 2>/dev/null; then
    if [ -n "${CI:-}" ]; then
        echo "FAIL: python3 with PyYAML is required in CI (the bootstrap installs python3-yaml)" >&2
        exit 1
    fi
    echo "SKIP: python3 with PyYAML is not available (the bootstrap needs it too)"
    exit 0
fi

WORK="$(mktemp -d "${TMPDIR:-/tmp}/bootstrap_template_check_test.XXXXXX")"
if [ "${KEEP_WORK:-}" = 1 ]; then
    echo "work dir kept: ${WORK}"
else
    trap 'rm -rf "${WORK}"' EXIT
fi

CHECK="${WORK}/check.py"
awk '
    index($0, "python3 - \"$CANARY_YAML\" <<'"'"'PY'"'"'") { on = 1; n++; next }
    on && $0 == "PY" { on = 0; next }
    on { print }
    END { if (n != 1) exit 1 }
' "${SCRIPT}" > "${CHECK}" || { echo "could not find exactly one template check heredoc in ${SCRIPT}" >&2; exit 1; }
grep -q 'def values' "${CHECK}" || { echo "extracted check has no values(): ${CHECK}" >&2; exit 1; }

EXPECT="tx_gas_rules_height=0 reward_split_from_height=0 header_binding_from_height=24800"
SET_KEYS="$(sed -n 's/^BOOTSTRAP_SET_KEYS="\(.*\)"$/\1/p' "${SCRIPT}")"
[ -n "${SET_KEYS}" ] || { echo "BOOTSTRAP_SET_KEYS not found in ${SCRIPT}" >&2; exit 1; }
BASE=$'consensus:\n  tx_gas_rules_height: 0\n  reward_split_from_height: 0\n  header_binding_from_height: 24800\n'

fails=0
# check NAME WANT BODY: WANT is "ok" (the check prints nothing), "warn:TEXT"
# (no finding; TEXT on stderr, where the bootstrap shows it and goes on) or a
# substring the check must print as a finding.
check() {
    local name="$1" want="$2" body="$3" out err
    printf '%s' "${body}" > "${WORK}/t.yaml"
    if ! out="$(EXPECT="${EXPECT}" SET_KEYS="${SET_KEYS}" python3 "${CHECK}" "${WORK}/t.yaml" 2>"${WORK}/err")"; then
        out="EXIT!=0: ${out}$(cat "${WORK}/err")"
    fi
    err="$(cat "${WORK}/err")"
    if [ "${want}" = ok ]; then
        if [ -n "${out}${err}" ]; then echo "FAIL ${name}: want no finding, got: ${out}${err}"; fails=$((fails + 1)); return; fi
    elif [[ "${want}" == warn:* ]]; then
        if [ -n "${out}" ] || [[ "${err}" != *"${want#warn:}"* ]]; then
            echo "FAIL ${name}: want only the warning '${want#warn:}', got: ${out} | ${err}"; fails=$((fails + 1)); return
        fi
    elif [[ "${out}" != *"${want}"* ]]; then
        echo "FAIL ${name}: want output containing '${want}', got: ${out}"; fails=$((fails + 1)); return
    fi
    echo "ok   ${name}"
}

RM="consensus.reward_split_enabled: removed"

check "clean template" ok "${BASE}"
# The removed key, in every form jmdn reads, true or false.
check "nested true" "${RM}" "${BASE}  reward_split_enabled: true"$'\n'
check "nested false" "${RM}" "${BASE}  reward_split_enabled: false"$'\n'
check "nested null" "${RM}" "${BASE}  reward_split_enabled:"$'\n'
check "dotted true" "${RM}" "${BASE}consensus.reward_split_enabled: true"$'\n'
check "dotted false" "${RM}" "${BASE}consensus.reward_split_enabled: false"$'\n'
check "dotted null" "${RM}" "${BASE}consensus.reward_split_enabled:"$'\n'
check "mixed-case leaf" "${RM}" "${BASE}  Reward_Split_Enabled: true"$'\n'
check "mixed-case dotted" "${RM}" "${BASE}Consensus.Reward_Split_Enabled: false"$'\n'
check "upper-case section" "${RM}" "${BASE}CONSENSUS:"$'\n'"  REWARD_SPLIT_ENABLED: false"$'\n'
# Not the key.
check "leaf at top level" ok "${BASE}reward_split_enabled: true"$'\n'
check "under another section" ok "${BASE}network:"$'\n'"  reward_split_enabled: true"$'\n'
check "dotted prefix only" ok "${BASE}consensus.reward_split: true"$'\n'
# Heights: absent reads as 0, and every occurrence must match.
check "height absent reads 0" ok $'consensus:\n  header_binding_from_height: 24800\n'
check "height absent, want non-zero" "consensus.header_binding_from_height: template has 0, this release needs 24800" $'consensus:\n  tx_gas_rules_height: 0\n'
check "height nested wrong" "consensus.header_binding_from_height: template has 1, this release needs 24800" $'consensus:\n  header_binding_from_height: 1\n'
check "height null" "consensus.tx_gas_rules_height: template has None" $'consensus:\n  tx_gas_rules_height:\n  reward_split_from_height: 0\n  header_binding_from_height: 24800\n'
check "height dotted only" ok $'consensus.header_binding_from_height: 24800\n'
check "height dotted wrong" "consensus.reward_split_from_height: template has 5, this release needs 0" "${BASE}consensus.reward_split_from_height: 5"$'\n'
check "height mixed-case wrong" "consensus.reward_split_from_height: template has 5, this release needs 0" $'Consensus:\n  Reward_Split_From_Height: 5\n  header_binding_from_height: 24800\n'
check "height nested right, dotted wrong" "consensus.header_binding_from_height: template has 1, this release needs 24800" "${BASE}consensus.header_binding_from_height: 1"$'\n'
# One setting written twice, in any spelling (two letter cases, or nested and
# dotted), in either order, at the top level and nested: jmdn keeps only one
# (for letter case a whole section) and refuses the file.
T="(at the top level)"
UC="(under consensus)"
check "case-variant section after, right value" "keys 'Consensus' ${T} and 'consensus' ${T} both set consensus;" "${BASE}Consensus:"$'\n'"  header_binding_from_height: 24800"$'\n'
check "case-variant section after, other key" "keys 'Consensus' ${T} and 'consensus' ${T} both set consensus;" "${BASE}Consensus:"$'\n'"  max_validators: 7"$'\n'
check "case-variant section first" "keys 'CONSENSUS' ${T} and 'consensus' ${T} both set consensus;" $'CONSENSUS:\n  max_validators: 7\n'"${BASE}"
check "case-variant leaf, same value" "keys 'Tx_Gas_Rules_Height' ${UC} and 'tx_gas_rules_height' ${UC} both set consensus.tx_gas_rules_height;" "${BASE}  Tx_Gas_Rules_Height: 0"$'\n'
check "case-variant leaf first" "keys 'TX_GAS_RULES_HEIGHT' ${UC} and 'tx_gas_rules_height' ${UC} both set consensus.tx_gas_rules_height;" $'consensus:\n  TX_GAS_RULES_HEIGHT: 0\n  tx_gas_rules_height: 0\n  reward_split_from_height: 0\n  header_binding_from_height: 24800\n'
check "case-variant dotted keys" "keys 'Consensus.Tx_Gas_Rules_Height' ${T} and 'consensus.tx_gas_rules_height' ${T} both set consensus.tx_gas_rules_height;" "${BASE}consensus.tx_gas_rules_height: 0"$'\n'"Consensus.Tx_Gas_Rules_Height: 0"$'\n'
check "case-variant keys deeper" "keys 'Explorer_API' (under security.services) and 'explorer_api' (under security.services) both set security.services.explorer_api;" "${BASE}"$'security:\n  services:\n    explorer_api:\n      tls: true\n    Explorer_API:\n      tls: false\n'
check "nested then dotted, same value" "keys 'tx_gas_rules_height' ${UC} and 'consensus.tx_gas_rules_height' ${T} both set consensus.tx_gas_rules_height;" "${BASE}consensus.tx_gas_rules_height: 0"$'\n'
check "dotted then nested" "keys 'tx_gas_rules_height' ${UC} and 'consensus.tx_gas_rules_height' ${T} both set consensus.tx_gas_rules_height;" $'consensus.tx_gas_rules_height: 0\n'"${BASE}"
check "nested and dotted, a key no check reads" "keys 'tls' (under security.services.explorer_api) and 'security.services.explorer_api.tls' ${T} both set security.services.explorer_api.tls;" "${BASE}"$'security:\n  services:\n    explorer_api:\n      tls: true\nsecurity.services.explorer_api.tls: true\n'
check "dotted inside a section" "keys 'tls' (under security.services.explorer_api) and 'services.explorer_api.tls' (under security) both set security.services.explorer_api.tls;" "${BASE}"$'security:\n  services.explorer_api.tls: true\n  services:\n    explorer_api:\n      tls: true\n'
check "one mixed-case section only" ok $'Consensus:\n  Tx_Gas_Rules_Height: 0\n  reward_split_from_height: 0\n  header_binding_from_height: 24800\n'
check "nested and dotted, other settings" ok "${BASE}"$'consensus.flags.enforce_block_linkage: true\nsecurity:\n  services:\n    explorer_api:\n      tls: true\nsecurity.services.explorer_api.auth_type: hybrid\n'
# Two sections of one setting in different mappings (a dotted consensus.flags:
# beside the nested one): jmdn reads both, so only a setting written in both
# stops the bootstrap.
FLAGS=$'  flags:\n    committee_v2: false\n'
check "dotted section after, distinct settings" ok "${BASE}${FLAGS}"$'consensus.flags:\n  enforce_block_linkage: false\n'
check "dotted section first, distinct settings" ok $'consensus.flags:\n  enforce_block_linkage: false\n'"${BASE}${FLAGS}"
check "dotted section, same setting" "keys 'committee_v2' (under consensus.flags) and 'committee_v2' (under \"consensus.flags\") both set consensus.flags.committee_v2;" "${BASE}${FLAGS}"$'consensus.flags:\n  committee_v2: true\n'
# One section in two letter cases inside one mapping, after the setting was
# seen from another mapping: jmdn keeps one of the two.
check "case sections in one mapping, after a nested one" "keys 'consensus.Flags' ${T} and 'consensus.flags' ${T} both set consensus.flags;" "${BASE}${FLAGS}"$'consensus.Flags:\n  enforce_block_linkage: false\nconsensus.flags:\n  enforce_body_binding: false\n'
check "case sections in one mapping, after a dotted one" "keys 'Flags' ${UC} and 'flags' ${UC} both set consensus.flags;" $'Consensus.flags:\n  agg_cert: false\n'"${BASE}"$'  Flags:\n    enforce_block_linkage: false\n  flags:\n    enforce_body_binding: false\n'
check "case sections in one mapping, deeper" "keys 'security.Services' ${T} and 'security.services' ${T} both set security.services;" "${BASE}"$'security:\n  services:\n    explorer_api:\n      tls: true\nsecurity.Services:\n  cli_admin:\n    rate_limit: 7\nsecurity.services:\n  did_service:\n    rate_limit: 9\n'
check "dotted value beside a section" "keys 'flags' (under consensus) and 'consensus.flags' ${T} both set consensus.flags;" "${BASE}${FLAGS}"$'consensus.flags: 5\n'
# consensus.legacy_follow.enabled, jmdn's rule: any value that is not off
# stops the bootstrap; at its off value it goes on with a warning.
LF="consensus.legacy_follow.enabled: removed (jmdn refuses to start unless it is false)"
LFW="warn:consensus.legacy_follow.enabled is false in the template"
check "legacy follow nested true" "${LF}" "${BASE}"$'  legacy_follow:\n    enabled: true\n    main_sequencer: ""\n'
check "legacy follow dotted true" "${LF}" "${BASE}"$'consensus.legacy_follow.enabled: true\n'
check "legacy follow mixed case true" "${LF}" "${BASE}"$'  Legacy_Follow:\n    Enabled: TRUE\n'
check "legacy follow yes (a string to jmdn)" "${LF}" "${BASE}"$'  legacy_follow:\n    enabled: yes\n'
check "legacy follow off (a string to jmdn)" "${LF}" "${BASE}"$'  legacy_follow:\n    enabled: off\n'
check "legacy follow nested false" "${LFW}" "${BASE}"$'  legacy_follow:\n    enabled: false\n    main_sequencer: ""\n    until_height: 0\n'
check "legacy follow dotted false" "${LFW}" "${BASE}"$'consensus.legacy_follow.enabled: false\n'
check "legacy follow null" "${LFW}" "${BASE}"$'  legacy_follow:\n    enabled:\n'
check "legacy follow rest of the block only" ok "${BASE}"$'  legacy_follow:\n    main_sequencer: ""\n'
# A null or scalar key for a section beside a dotted key below it: jmdn reads
# the null or scalar over the dotted value on some starts, and refuses it.
check "empty section, dotted child" "keys 'consensus' ${T} and 'consensus.header_binding_from_height' ${T} both set consensus;" $'consensus:\n  # header_binding_from_height: 24800\nconsensus.header_binding_from_height: 24800\nconsensus.tx_gas_rules_height: 0\nconsensus.reward_split_from_height: 0\n'
check "null section, dotted child" "keys 'consensus' ${T} and 'consensus.header_binding_from_height' ${T} both set consensus;" $'consensus: ~\nconsensus.header_binding_from_height: 24800\nconsensus.tx_gas_rules_height: 0\nconsensus.reward_split_from_height: 0\n'
check "scalar section, dotted child" "keys 'consensus' ${T} and 'consensus.header_binding_from_height' ${T} both set consensus;" $'consensus: 5\nconsensus.header_binding_from_height: 24800\nconsensus.tx_gas_rules_height: 0\nconsensus.reward_split_from_height: 0\n'
check "dotted child first, null section" "keys 'Consensus.Header_Binding_From_Height' ${T} and 'consensus' ${T} both set consensus;" $'Consensus.Header_Binding_From_Height: 24800\nconsensus:\n'
check "null subsection, deeper dotted child" "keys 'services' (under security) and 'security.services.cli_admin.rate_limit' ${T} both set security.services;" "${BASE}"$'security:\n  services: ~\nsecurity.services.cli_admin.rate_limit: 7\n'
check "mapping section, dotted child at another leaf" ok "${BASE}"$'consensus.flags.enforce_block_linkage: false\n'
check "empty-map section, dotted child" ok $'consensus: {}\nconsensus.header_binding_from_height: 24800\nconsensus.tx_gas_rules_height: 0\nconsensus.reward_split_from_height: 0\n'
for f in jmdn_default.yaml jmdn_exchange.yaml; do
    SHIPPED="$(cd "$(dirname "${SCRIPT}")" && pwd)/../${f}"
    out="$(EXPECT="" SET_KEYS="${SET_KEYS}" python3 "${CHECK}" "${SHIPPED}" 2>&1)" || out="EXIT!=0: ${out}"
    if [ -n "${out}" ]; then echo "FAIL shipped ${f}: want no finding, got: ${out}"; fails=$((fails + 1)); else echo "ok   shipped ${f}"; fi
done
# The per-node keys the bootstrap writes as nested lines (steps 3 and 7): any
# other spelling in the template would get a nested twin, so it stops here.
SETK="this script sets it as a nested line"
check "node-local key dotted" "checkpoint.boot_fail_closed: written dotted or in another letter case; ${SETK}" "${BASE}"$'checkpoint.boot_fail_closed: false\n'
check "node-local key, section in another case" "checkpoint.signer_bls_pub: written dotted or in another letter case; ${SETK}" "${BASE}"$'Checkpoint:\n  signer_bls_pub: ""\n'
check "node-local key, leaf in another case" "consensus.reward_address: written dotted or in another letter case; ${SETK}" "${BASE}"$'  Reward_Address: ""\n'
check "node-local key, three levels dotted" "database.redis.password: written dotted or in another letter case; ${SETK}" "${BASE}"$'database.redis.password: ""\n'
check "node-local keys nested" ok "${BASE}"$'  reward_address: ""\ncheckpoint:\n  signer_bls_pub: ""\n  boot_fail_closed: false\ndatabase:\n  redis:\n    password: ""\n'
# A key repeated exactly in one mapping: jmdn's parser refuses it, so the
# bootstrap does too (PyYAML alone keeps the last value). A merge key's
# override is not a repeat.
check "exact repeated key" "key 'node' repeated in one mapping (jmdn refuses such a config): keep one" "${BASE}"$'node:\n  alias: a\nnode:\n  alias: b\n'
check "exact repeated leaf" "key 'tx_gas_rules_height' repeated in one mapping" "${BASE}"$'  tx_gas_rules_height: 0\n'
check "yes and Yes keys" "repeated in one mapping" "${BASE}"$'x:\n  yes: 1\n  Yes: 2\n'
check "chained merge with an override, anchor deeper" ok "${BASE}"$'x-defaults: &d\n  auth_type: none\nsecurity:\n  services:\n    cli: &cli\n      <<: *d\n      auth_type: token\nx-copy:\n  <<: *cli\n'
check "merge key override" ok $'defaults: &d\n  tx_gas_rules_height: 5\nconsensus:\n  <<: *d\n  tx_gas_rules_height: 0\n  reward_split_from_height: 0\n  header_binding_from_height: 24800\n'
# Not a mapping: the check fails, so the bootstrap stops.
check "template is a list" "EXIT!=0" $'- a\n- b\n'

# The real step-1 block (from the template parse to its die), with die stubbed:
# a duplicate of a setting no height check reads must end in the generic
# template message, not in one about consensus heights.
STEP1="${WORK}/step1.sh"
awk '
    index($0, "python3 -c '"'"'import yaml,sys; yaml.safe_load(open(sys.argv[1]))'"'"' \"$CANARY_YAML\"") { on = 1 }
    on { print }
    on && index($0, "[ -z \"$findings\" ]") { exit }
' "${SCRIPT}" > "${STEP1}"
grep -q 'findings' "${STEP1}" || { echo "could not extract the step-1 block from ${SCRIPT}" >&2; exit 1; }
step1() {
    local name="$1" want="$2" body="$3" out
    printf '%s' "${body}" > "${WORK}/t.yaml"
    out="$(CANARY_YAML="${WORK}/t.yaml" EXPECT_CONSENSUS="${EXPECT}" BOOTSTRAP_SET_KEYS="${SET_KEYS}" CONFIG_S3=s3://bucket/template.yaml \
        bash -c 'die() { echo "DIE: $*"; exit 3; }; set -euo pipefail; source "$1"; echo "PASSED"' _ "${STEP1}" 2>&1)" || true
    if [[ "${out}" != *"${want}"* ]] || { [ "${want}" != PASSED ] && [[ "${out}" == *"consensus heights differ"* ]]; }; then
        echo "FAIL ${name}: want output containing '${want}', got: ${out}"; fails=$((fails + 1)); return
    fi
    echo "ok   ${name}"
}
step1 "step 1: clean template passes" "PASSED" "${BASE}"
step1 "step 1: unrelated duplicate, generic message" "DIE: the config template does not match what this release accepts (above)" "${BASE}"$'security:\n  services:\n    explorer_api:\n      tls: true\n    Explorer_API:\n      tls: false\n'
step1 "step 1: wrong height, generic message" "DIE: the config template does not match what this release accepts" $'consensus:\n  header_binding_from_height: 1\n'

if [ "${fails}" -ne 0 ]; then
    echo "${fails} case(s) failed"
    exit 1
fi
echo "all cases passed"
