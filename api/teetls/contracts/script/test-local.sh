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
forge fmt --check
forge test
port=$(python3 -c 'import socket; s=socket.socket(); s.bind(("127.0.0.1",0)); print(s.getsockname()[1])')
rpc="http://127.0.0.1:$port"
anvil --silent --host 127.0.0.1 --port "$port" --chain-id 31337 --slots-in-an-epoch 1 >"$tmp/log" 2>&1 &
pid=$!
for ((i=0; i<50; ++i)); do
    if cast chain-id --rpc-url "$rpc" >"$tmp/id" 2>/dev/null; then break; fi
    sleep 0.1
done
kill -0 "$pid"
[[ $(cat "$tmp/id") == 31337 ]]
export EXPECTED_CHAIN_ID=31337
export PUBLISHER=0xf39fd6e51aad88f6f4ce6ab8827279cfffb92266
export GUARDIAN=0x70997970c51812dc3a010c7d01b50e0d17dc79c8
export FOUNDRY_BROADCAST="$tmp/broadcast"
deploy=(forge script script/Deploy.s.sol:Deploy --rpc-url "$rpc" --sender "$PUBLISHER" --unlocked --non-interactive)
if EXPECTED_CHAIN_ID=1 "${deploy[@]}" >"$tmp/wrong-chain" 2>&1; then
    echo "deployment simulation accepted the wrong chain" >&2
    exit 1
fi
grep -q 'unexpected chain' "$tmp/wrong-chain"
"${deploy[@]}" --broadcast
addr=$(python3 -c 'import json,sys;print(json.load(open(sys.argv[1]))["transactions"][0]["contractAddress"])' "$tmp/broadcast/Deploy.s.sol/31337/run-latest.json")
[[ $(cast call "$addr" 'publisher()(address)' --rpc-url "$rpc" | tr '[:upper:]' '[:lower:]') == "$PUBLISHER" ]]
[[ $(cast call "$addr" 'guardian()(address)' --rpc-url "$rpc" | tr '[:upper:]' '[:lower:]') == "$GUARDIAN" ]]
for origin in https://a.example/v1 https://b.example/v2; do
    cast send "$addr" 'addVendor(string,string)' a "$origin" --unlocked --from "$PUBLISHER" --rpc-url "$rpc" >/dev/null
done
cast rpc --rpc-url "$rpc" anvil_mine 0x4 >/dev/null
for view in getAllVendors getEnabledVendors; do
    cast call "$addr" "$view()((string,string,bool)[])" --rpc-url "$rpc" >"$tmp/list"
    grep -Fq 'https://a.example/v1' "$tmp/list"
    grep -Fq 'https://b.example/v2' "$tmp/list"
done
cd ..
GODEBUG=x509usefallbackroots=1 TEETLS_TEST_ANVIL="$rpc" TEETLS_TEST_CONTRACT="$addr" go test -race -count=1 -run '^TestVendorRegistryAnvil$' -v .
