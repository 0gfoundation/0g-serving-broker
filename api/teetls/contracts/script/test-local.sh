#!/usr/bin/env bash
# Isolated chain. No wallet, external RPC, real vendor or production config.
set -euo pipefail
cd "$(dirname "$0")/.."
tmp=$(mktemp -d)
cleanup() {
    if [[ -n ${pid:-} ]]; then
        kill "$pid" 2>/dev/null || true
        wait "$pid" 2>/dev/null || true
    fi
    rm -rf "$tmp"
}
trap cleanup EXIT
export FOUNDRY_CACHE_PATH="$tmp/cache"
if [[ ! -f node_modules/@openzeppelin/contracts/package.json ]]; then
    echo "Run npm ci --ignore-scripts in api/teetls/contracts first" >&2
    exit 1
fi
forge fmt --check
forge test
python3 -m unittest discover -s test
port=$(python3 -c 'import socket; s=socket.socket(); s.bind(("127.0.0.1",0)); print(s.getsockname()[1])')
rpc="http://127.0.0.1:$port"
# Start three days behind so advancing through the timelock never puts
# finalized timestamps in the future for the unmodified Go reader.
anvil --timestamp "$(( $(date +%s) - 259200 ))" --silent --host 127.0.0.1 --port "$port" --chain-id 31337 --slots-in-an-epoch 1 >"$tmp/log" 2>&1 &
pid=$!
for ((i=0; i<50; ++i)); do
    if cast chain-id --rpc-url "$rpc" >"$tmp/id" 2>/dev/null; then break; fi
    sleep 0.1
done
kill -0 "$pid"
[[ $(cat "$tmp/id") == 31337 ]]
export EXPECTED_CHAIN_ID=31337
export RPC_URL="$rpc" FOUNDRY_BROADCAST="$tmp/broadcast"
accounts=$(cast rpc --rpc-url "$rpc" eth_accounts)
account() { jq -er ".[$1]" <<<"$accounts"; }
deployer=$(account 0)
PUBLISHER=$(account 1)
GUARDIAN=$(account 2)
UPGRADE_GOVERNOR=$(account 3)
export PUBLISHER GUARDIAN UPGRADE_GOVERNOR
deploy=(forge script script/Deploy.s.sol:Deploy --rpc-url "$rpc" --sender "$deployer" --unlocked --non-interactive)
refuse() {
    if "$@" >"$tmp/error" 2>&1; then
        echo "unexpected success: $1" >&2
        exit 1
    fi
}
refuse env EXPECTED_CHAIN_ID=1 "${deploy[@]}"
grep -q 'unexpected chain' "$tmp/error"
refuse env UPGRADE_GOVERNOR="$PUBLISHER" "${deploy[@]}"
grep -q 'roles must be distinct' "$tmp/error"
"${deploy[@]}" --broadcast
artifact="$tmp/broadcast/Deploy.s.sol/31337/run-latest.json"
created() { jq -er --arg name "$1" '.transactions[] | select(.contractName == $name) | .contractAddress' "$artifact"; }
REGISTRY=$(created TransparentUpgradeableProxy)
CURRENT_IMPLEMENTATION=$(created TeeTLSVendorRegistry)
TIMELOCK=$(created TimelockController)
export REGISTRY CURRENT_IMPLEMENTATION TIMELOCK
admin=$(cast admin "$REGISTRY" --rpc-url "$rpc")
send() { cast send --rpc-url "$rpc" --unlocked --from "$1" "${@:2}" >/dev/null; }
call() { cast call --rpc-url "$rpc" "$@"; }
read_address() { call "$1" "$2()(address)" | tr '[:upper:]' '[:lower:]'; }
[[ $(read_address "$REGISTRY" publisher) == "$PUBLISHER" ]]
[[ $(read_address "$REGISTRY" guardian) == "$GUARDIAN" ]]
[[ $(read_address "$admin" owner) == "$TIMELOCK" ]]
[[ $(call "$TIMELOCK" 'getMinDelay()(uint256)' | cut -d' ' -f1) == 172800 ]]
# Exercise the production unsigned transaction generator with local signers only.
export DEPLOYER="$deployer"
ops() { python3 script/registry.py "$@"; }
transact() {
    local signer="$1"
    shift
    ops "$@" >"$tmp/tx"
    jq -e --arg who "$signer" '.sender==$who and .chainId==31337 and .value==0' "$tmp/tx" >/dev/null
    send "$signer" "$(jq -er .to "$tmp/tx")" "$(jq -er .data "$tmp/tx")"
}
ops verify --initial >"$tmp/verified"
jq -e '.verified and .vendorCount==0' "$tmp/verified" >/dev/null
EXPECTED_CHAIN_ID=1 refuse ops list
CURRENT_IMPLEMENTATION="$TIMELOCK" refuse ops verify
TIMELOCK="$deployer" refuse ops verify
DEPLOYER="$PUBLISHER" refuse ops verify
GUARDIAN="$deployer" refuse ops verify
UPGRADE_GOVERNOR="$(account 7)" refuse ops verify
refuse ops verify --artifact out/Upgrade.t.sol/RegistryV2.json
refuse ops add a 'https://example.org/v1?secret'
refuse ops add a https://127.0.0.1/v1
refuse ops add a https://a.example/../v1
refuse ops add A https://a.example/v1
refuse ops add a https://a.example/v1/
refuse ops disable a https://unknown.example/v1
printf '%s\n' '[{"identity":"a","origin":"https://a.example/v1","key":"forbidden"}]' >"$tmp/bad"
refuse ops init "$tmp/bad"
printf '%s\n' '[{"identity":"a","identity":"b","origin":"https://a.example/v1"}]' >"$tmp/bad"
refuse ops init "$tmp/bad"
jq '.[0:1]+.[0:1]' script/vendors.example.json >"$tmp/bad"
refuse ops init "$tmp/bad"
refuse ops check script/vendors.example.json
ops init script/vendors.example.json >"$tmp/batch"
jq -e --arg who "$PUBLISHER" --arg to "$REGISTRY" '
  (.transactions|length)==2 and all(.transactions[]; .sender==$who and .to==$to and .value==0)
' "$tmp/batch" >/dev/null
for i in 0 1; do
    send "$PUBLISHER" "$REGISTRY" "$(jq -er ".transactions[$i].data" "$tmp/batch")"
done
refuse ops verify --initial
ops init script/vendors.example.json | jq -e '.skipped==2 and .transactions==[]' >/dev/null
cast rpc --rpc-url "$rpc" anvil_mine 0x4 >/dev/null
ops check --finalized script/vendors.example.json | jq -e '.authorized==2' >/dev/null
ops list --finalized | jq -e '.vendors|length==2' >/dev/null
origin=https://api.example.com/v1
refuse ops add demo "$origin"
refuse ops enable demo "$origin"
PUBLISHER="$deployer" refuse ops disable demo "$origin"
transact "$GUARDIAN" remove demo "$origin" --guardian
refuse ops check script/vendors.example.json
refuse ops init script/vendors.example.json
refuse ops disable demo "$origin"
ops list | jq -e '(.vendors[0].enabled|not) and .vendors[1].enabled' >/dev/null
transact "$PUBLISHER" enable demo "$origin"
ops check script/vendors.example.json >/dev/null
transact "$PUBLISHER" disable demo "$origin"
transact "$PUBLISHER" disable demo https://second.example.com/v1
refuse ops propose guardian "$UPGRADE_GOVERNOR"
UPGRADE_GOVERNOR="$(account 7)" refuse ops propose guardian "$(account 3)"
refuse ops propose publisher "$REGISTRY"
refuse ops propose guardian "$TIMELOCK"
refuse ops propose guardian "$GUARDIAN"
refuse ops propose publisher "$DEPLOYER"
transact "$PUBLISHER" propose guardian "$(account 5)"
refuse ops verify
refuse ops accept guardian "$(account 6)"
transact "$PUBLISHER" cancel guardian
refuse ops accept guardian "$(account 5)"
echo "PASS: deployment audit, batch init, vendor lifecycle, invalid changes and cancellation"
for origin in https://a.example/v1 https://b.example/v2 https://retired.example/v3; do
    send "$PUBLISHER" "$REGISTRY" 'addVendor(string,string)' a "$origin"
done
send "$GUARDIAN" "$REGISTRY" 'disableVendor(string,string)' a https://retired.example/v3
transact "$PUBLISHER" propose publisher "$(account 4)"
transact "$PUBLISHER" propose guardian "$(account 5)"
egress_test() (
    cast rpc --rpc-url "$rpc" anvil_mine 0x4 >/dev/null
    cd ..
    GODEBUG=x509usefallbackroots=1 TEETLS_TEST_ANVIL="$rpc" TEETLS_TEST_CONTRACT="$REGISTRY" \
        go test -race -count=1 -run '^TestVendorRegistryAnvil$' -v .
)
snapshot() {
    cast admin "$REGISTRY" --rpc-url "$rpc"
    read_address "$admin" owner
    for role in PROPOSER_ROLE CANCELLER_ROLE EXECUTOR_ROLE; do
        [[ $(call "$TIMELOCK" 'hasRole(bytes32,address)(bool)' "$(cast keccak "$role")" "$UPGRADE_GOVERNOR") == true ]]
    done
    local root active retired
    root=$(call "$TIMELOCK" 'DEFAULT_ADMIN_ROLE()(bytes32)')
    [[ $(call "$TIMELOCK" 'hasRole(bytes32,address)(bool)' "$root" "$TIMELOCK") == true ]]
    for actor in "$deployer" "$PUBLISHER" "$GUARDIAN" "$UPGRADE_GOVERNOR"; do
        [[ $(call "$TIMELOCK" 'hasRole(bytes32,address)(bool)' "$root" "$actor") == false ]]
    done
    active=$(call "$REGISTRY" 'vendorId(string,string)(bytes32)' a https://a.example/v1)
    retired=$(call "$REGISTRY" 'vendorId(string,string)(bytes32)' a https://retired.example/v3)
    [[ $(call "$REGISTRY" 'isAllowedBatch(bytes32[])(bool[])' "[$active,$retired,$root]") == '[true, false, false]' ]]
    for role in publisher guardian pendingPublisher pendingGuardian; do
        read_address "$REGISTRY" "$role"
    done
    for view in getAllVendors getEnabledVendors; do
        call "$REGISTRY" "$view()((string,string,bool)[])"
    done
}
forge create test/Upgrade.t.sol:RegistryV2 --broadcast --unlocked --from "$deployer" \
    --rpc-url "$rpc" --json >"$tmp/candidate.json"
NEW_IMPLEMENTATION=$(jq -er .deployedTo "$tmp/candidate.json")
export NEW_IMPLEMENTATION
upgrade() {
    python3 script/upgrade.py "$1" out/TeeTLSVendorRegistry.sol/TeeTLSVendorRegistry.json out/Upgrade.t.sol/RegistryV2.json
}
submit() {
    [[ $(jq -r .to "$1") == "$TIMELOCK" ]]
    send "$UPGRADE_GOVERNOR" "$TIMELOCK" "$(jq -er .data "$1")"
}
EXPECTED_CHAIN_ID=1 refuse upgrade schedule
grep -q 'unexpected chain' "$tmp/error"
TIMELOCK="$deployer" refuse upgrade schedule
grep -q 'unexpected timelock' "$tmp/error"
NEW_IMPLEMENTATION="$TIMELOCK" refuse upgrade schedule
grep -q 'bytecode mismatch' "$tmp/error"
upgrade schedule >"$tmp/schedule"
op=$(jq -er .operation "$tmp/schedule")
refuse call "$TIMELOCK" --from "$PUBLISHER" --data "$(jq -er .data "$tmp/schedule")"
refuse call "$admin" --from "$UPGRADE_GOVERNOR" 'upgradeAndCall(address,address,bytes)' "$REGISTRY" "$NEW_IMPLEMENTATION" 0x
submit "$tmp/schedule"
send "$UPGRADE_GOVERNOR" "$TIMELOCK" 'cancel(bytes32)' "$op"
[[ $(call "$TIMELOCK" 'isOperation(bytes32)(bool)' "$op") == false ]]
submit "$tmp/schedule"
refuse upgrade execute
grep -q 'cast failed' "$tmp/error"
[[ $(call "$TIMELOCK" 'isOperationReady(bytes32)(bool)' "$op") == false ]]
# Advance past the 48h delay into the real freshness window. Exercise
# Egress immediately before and after the upgrade, without a clock override in Go.
cast rpc --rpc-url "$rpc" evm_setNextBlockTimestamp "$(( $(date +%s) - 25 ))" >/dev/null
egress_test
snapshot >"$tmp/before"
upgrade execute >"$tmp/execute"
[[ $(jq -er .operation "$tmp/execute") == "$op" ]]
submit "$tmp/execute"
[[ $(call "$TIMELOCK" 'isOperationDone(bytes32)(bool)' "$op") == true ]]
actual=$(cast implementation "$REGISTRY" --rpc-url "$rpc" | tr '[:upper:]' '[:lower:]')
[[ "$actual" == "$(tr '[:upper:]' '[:lower:]' <<<"$NEW_IMPLEMENTATION")" ]]
refuse upgrade execute
grep -q 'implementation changed' "$tmp/error"
send "$PUBLISHER" "$REGISTRY" 'setRevision(uint256)' 2
[[ $(call "$REGISTRY" 'revision()(uint256)') == 2 ]]
snapshot >"$tmp/after"
diff -u "$tmp/before" "$tmp/after"
egress_test
export CURRENT_IMPLEMENTATION="$NEW_IMPLEMENTATION"
transact "$(account 5)" accept guardian "$(account 5)"
transact "$(account 4)" accept publisher "$(account 4)"
[[ $(read_address "$REGISTRY" publisher) == "$(account 4)" ]]
[[ $(read_address "$REGISTRY" guardian) == "$(account 5)" ]]
echo "PASS: proxy upgrade, timelock, registry data, pending roles and TeeTLS before/after"
oldpub="$PUBLISHER"
oldguard="$GUARDIAN"
oldgov="$UPGRADE_GOVERNOR"
refuse ops add a https://old.example/v1
refuse call "$REGISTRY" --from "$oldpub" 'addVendor(string,string)' a https://old.example/v1
refuse call "$REGISTRY" --from "$oldguard" 'disableVendor(string,string)' a https://a.example/v1
export PUBLISHER="$(account 4)" GUARDIAN="$(account 5)"
transact "$PUBLISHER" add a https://after.example/v1
transact "$GUARDIAN" disable a https://after.example/v1 --guardian
next=$(account 6)
salt=$(cast keccak 'local handover')
refuse ops schedule-governor "$PUBLISHER" "$salt"
refuse ops schedule-governor "$admin" "$salt"
transact "$oldgov" schedule-governor "$next" "$salt"
transfer=$(jq -er .operation "$tmp/tx")
refuse ops execute-governor "$next" "$salt" "$transfer"
transact "$oldgov" cancel-operation "$transfer"
transact "$oldgov" schedule-governor "$next" "$salt"
cast rpc --rpc-url "$rpc" evm_increaseTime 172801 >/dev/null
cast rpc --rpc-url "$rpc" anvil_mine 0x1 >/dev/null
refuse ops execute-governor "$next" "$salt" "$op"
transact "$oldgov" execute-governor "$next" "$salt" "$transfer"
refuse ops schedule-governor "$(account 7)" "$salt"
export UPGRADE_GOVERNOR="$next"
cast rpc --rpc-url "$rpc" anvil_mine 0x4 >/dev/null
ops verify --finalized --artifact out/Upgrade.t.sol/RegistryV2.json \
    --former "$oldpub" --former "$oldguard" --former "$oldgov" | jq -e '.verified' >/dev/null
transact "$next" schedule-governor "$(account 7)" "$salt"
transact "$next" cancel-operation "$(jq -er .operation "$tmp/tx")"
echo "PASS: all three handovers, old role revocation and new role exercise"
