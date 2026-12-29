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
# says so and exits 0.
#
# Usage: bash Scripts/tests/bootstrap_template_check_test.sh
# Exit 0 when every case passes, 1 otherwise. KEEP_WORK=1 keeps the temp dir.
################################################################################

set -euo pipefail

SCRIPT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)/jmdn_v3base_node_bootstrap.sh"
[ -f "${SCRIPT}" ] || { echo "jmdn_v3base_node_bootstrap.sh not found at ${SCRIPT}" >&2; exit 1; }
if ! python3 -c 'import yaml' 2>/dev/null; then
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
BASE=$'consensus:\n  tx_gas_rules_height: 0\n  reward_split_from_height: 0\n  header_binding_from_height: 24800\n'

fails=0
# check NAME WANT BODY: WANT is "ok" (the check prints nothing) or a substring
# the check must print.
check() {
    local name="$1" want="$2" body="$3" out
    printf '%s' "${body}" > "${WORK}/t.yaml"
    if ! out="$(EXPECT="${EXPECT}" python3 "${CHECK}" "${WORK}/t.yaml" 2>&1)"; then
        out="EXIT!=0: ${out}"
    fi
    if [ "${want}" = ok ]; then
        if [ -n "${out}" ]; then echo "FAIL ${name}: want no finding, got: ${out}"; fails=$((fails + 1)); return; fi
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
check "height null" "consensus.tx_gas_rules_height: template has None" "${BASE}"$'  tx_gas_rules_height:\n'
check "height dotted only" ok $'consensus.header_binding_from_height: 24800\n'
check "height dotted wrong" "consensus.reward_split_from_height: template has 5, this release needs 0" "${BASE}consensus.reward_split_from_height: 5"$'\n'
check "height mixed-case wrong" "consensus.reward_split_from_height: template has 5, this release needs 0" $'Consensus:\n  Reward_Split_From_Height: 5\n  header_binding_from_height: 24800\n'
check "height nested right, dotted wrong" "consensus.header_binding_from_height: template has 1, this release needs 24800" "${BASE}consensus.header_binding_from_height: 1"$'\n'
# Not a mapping: the check fails, so the bootstrap stops.
check "template is a list" "EXIT!=0" $'- a\n- b\n'

if [ "${fails}" -ne 0 ]; then
    echo "${fails} case(s) failed"
    exit 1
fi
echo "all cases passed"
