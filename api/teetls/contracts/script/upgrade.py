#!/usr/bin/env python3
"""Validate an append-only upgrade and prepare one unsigned Timelock transaction."""
import argparse
import json
import os
import re
import subprocess
import sys
from pathlib import Path


def check(condition, message):
    if not condition:
        raise ValueError(message)


def layout(artifact):
    """Compare actual slots and nested types, ignoring compiler-generated AST IDs."""
    storage = artifact["storageLayout"]
    types = storage["types"]

    def field(entry):
        return entry["label"], entry["slot"], entry["offset"], shape(entry["type"])

    def shape(key):
        t = types[key]
        return (
            t["label"], t["encoding"], t["numberOfBytes"],
            [shape(t[k]) for k in ("base", "key", "value") if k in t],
            [field(member) for member in t.get("members", [])],
        )

    return [field(entry) for entry in storage["storage"]]


def compatible(old, new):
    before = layout(old)
    check(before and layout(new)[:len(before)] == before, "incompatible storage layout")
    # Conservatively retain names, tuple fields, mutability, indexed fields and outputs.
    check(all(entry in new["abi"] for entry in old["abi"] if entry["type"] != "constructor"),
          "registry ABI changed")
    check(not any(e.get("name") in ("upgradeTo", "upgradeToAndCall", "proxiableUUID")
                  for e in new["abi"]), "unexpected implementation upgrade interface")


def cast(*args):
    # An RPC diagnostic may include the URL with its access token.
    return subprocess.check_output(["cast", *args], text=True, stderr=subprocess.PIPE).strip()


def rpc(*args):
    return cast(*args, "--rpc-url", os.environ["RPC_URL"])


def address(name):
    value = os.environ[name]
    check(re.fullmatch(r"0x[0-9a-fA-F]{40}", value) and int(value, 16), "invalid " + name)
    return value.lower()


def prepare(action, old, new):
    compatible(old, new)
    chain = int(os.environ["EXPECTED_CHAIN_ID"])
    check(chain > 0 and int(rpc("chain-id")) == chain, "unexpected chain")
    proxy = address("REGISTRY")
    owner = address("TIMELOCK")
    governor = address("UPGRADE_GOVERNOR")
    current = address("CURRENT_IMPLEMENTATION")
    candidate = address("NEW_IMPLEMENTATION")
    check(rpc("implementation", proxy).lower() == current, "implementation changed")
    admin = rpc("admin", proxy).lower()
    check(rpc("call", admin, "owner()(address)").lower() == owner, "unexpected timelock")
    check(current != candidate, "same implementation")
    for target, artifact in [(current, old), (candidate, new)]:
        code = artifact["deployedBytecode"]["object"]
        check(len(code) > 2 and rpc("code", target) == code, "bytecode mismatch at " + target)

    delay = int(rpc("call", owner, "getMinDelay()(uint256)").split()[0])
    check(delay >= 2 * 86400, "upgrade delay below 48 hours")
    # Only upgrades with no migration call are supported. Never replay initialize().
    upgrade = cast("calldata", "upgradeAndCall(address,address,bytes)", proxy, candidate, "0x")
    rpc("call", admin, "--from", owner, "--data", upgrade)
    salt = cast("keccak", cast("abi-encode", "f(uint256,address,address,address)", str(chain),
                               proxy, current, candidate))
    args = [admin, "0", upgrade, "0x" + "00" * 32, salt]
    fields = "address,uint256,bytes,bytes32,bytes32"
    operation = rpc("call", owner, "hashOperation(" + fields + ")(bytes32)", *args)
    if action == "schedule":
        data = cast("calldata", "schedule(" + fields + ",uint256)", *args, str(delay))
    else:
        data = cast("calldata", "execute(" + fields + ")", *args)
    # Also check governor permissions, operation state and the actual time delay.
    rpc("call", owner, "--from", governor, "--data", data)
    return dict(action=action, chainId=chain, registry=proxy, proxyAdmin=admin, governor=governor,
                current=current, candidate=candidate, operation=operation, delay=delay,
                to=owner, value=0, data=data)


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("action", choices=["schedule", "execute"])
    parser.add_argument("current_artifact", type=Path)
    parser.add_argument("candidate_artifact", type=Path)
    options = parser.parse_args()
    try:
        tx = prepare(options.action, json.loads(options.current_artifact.read_text()),
                     json.loads(options.candidate_artifact.read_text()))
        print(json.dumps(tx, indent=2))
    except (OSError, KeyError, ValueError, subprocess.CalledProcessError) as exc:
        # Don't echo the subprocess command, which may contain the RPC URL.
        sys.exit("upgrade refused: " + ("cast failed" if isinstance(exc, subprocess.CalledProcessError) else str(exc)))
