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
for origin in https://a.example/v1 https://b.example/v2 https://retired.example/v3; do
    send "$PUBLISHER" "$REGISTRY" 'addVendor(string,string)' a "$origin"
done
send "$GUARDIAN" "$REGISTRY" 'disableVendor(string,string)' a https://retired.example/v3
send "$PUBLISHER" "$REGISTRY" 'proposePublisher(address)' "$(account 4)"
send "$PUBLISHER" "$REGISTRY" 'proposeGuardian(address)' "$(account 5)"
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
egress_test
snapshot >"$tmp/before"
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
cast rpc --rpc-url "$rpc" evm_increaseTime 172801 >/dev/null
cast rpc --rpc-url "$rpc" anvil_mine 0x1 >/dev/null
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
send "$(account 5)" "$REGISTRY" 'acceptGuardian()'
send "$(account 4)" "$REGISTRY" 'acceptPublisher()'
[[ $(read_address "$REGISTRY" publisher) == "$(account 4)" ]]
[[ $(read_address "$REGISTRY" guardian) == "$(account 5)" ]]
echo "PASS: proxy upgrade, timelock, registry data, pending roles and TeeTLS before/after"
