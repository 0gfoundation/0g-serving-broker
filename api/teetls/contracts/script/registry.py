#!/usr/bin/env python3
"""Read the TeeTLS registry or simulate and print unsigned transactions. Never broadcast."""
import argparse
import ipaddress
import json
import os
import re
import subprocess
import sys
from pathlib import Path

from upgrade import address, cast, check, rpc

ZERO = "0x" + "00" * 20
ROOT = "0x" + "00" * 32
ROLES = ("PROPOSER_ROLE", "CANCELLER_ROLE", "EXECUTOR_ROLE")
SLOTS = ("publisher", "guardian", "pendingPublisher", "pendingGuardian")


def unique_fields(pairs):
    obj = dict(pairs)
    check(len(obj) == len(pairs), "duplicate manifest field")
    return obj


def manifest(filename):
    rows = json.loads(Path(filename).read_text(), object_pairs_hook=unique_fields)
    check(isinstance(rows, list) and rows, "expected a nonempty array of identity/origin pairs")
    result = []
    for i, row in enumerate(rows):
        check(isinstance(row, dict) and set(row) == {"identity", "origin"}
              and all(isinstance(v, str) for v in row.values()), f"invalid fields at row {i}")
        pair = row["identity"], row["origin"]
        check(pair not in result, f"duplicate pair at row {i}")
        result.append(pair)
    return result


def validate_add(identity, origin):
    # Restrict newly published values to public DNS names and literal, clean paths.
    check(len(identity) <= 50 and re.fullmatch(r"[a-z0-9]+(-[a-z0-9]+)*", identity), "invalid identity")
    host, *path = origin.removeprefix("https://").split("/")
    check(origin.startswith("https://") and len(origin) <= 512 and len(host) <= 253
          and all(re.fullmatch(r"[a-zA-Z0-9]([a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?", s)
                  for s in host.split("."))
          and all(s not in (".", "..") and re.fullmatch(r"[a-zA-Z0-9._~-]+", s) for s in path),
          "invalid HTTPS origin or unsupported path")
    try:
        ipaddress.ip_address(host)
    except ValueError:
        return
    raise ValueError("IP origin not allowed")


class Registry:
    def __init__(self, finalized):
        self.chain = int(os.environ["EXPECTED_CHAIN_ID"])
        check(self.chain > 0 and int(rpc("chain-id")) == self.chain, "unexpected chain")
        self.block = rpc("block", "finalized" if finalized else "latest", "--field", "number")
        self.registry = address("REGISTRY")
        self.impl = address("CURRENT_IMPLEMENTATION")
        self.lock = address("TIMELOCK")
        check(self.read("implementation", self.registry).lower() == self.impl, "unexpected implementation")
        self.admin = self.read("admin", self.registry).lower()
        check(self.call(self.admin, "owner()(address)").lower() == self.lock, "unexpected timelock")
        self.meta = dict(chainId=self.chain, block=int(self.block), registry=self.registry,
                         implementation=self.impl, proxyAdmin=self.admin, timelock=self.lock)

    def read(self, *args):
        return rpc(*args, "--block", self.block)

    def call(self, *args):
        return self.read("call", *args)

    def slots(self):
        return {k: self.call(self.registry, k + "()(address)").lower() for k in SLOTS}

    def successor(self, value):
        actor = validated_address(value)
        check(actor not in (self.registry, self.admin, self.lock, self.impl, address("DEPLOYER")),
              "cannot nominate deployment or contract addresses")
        for role in [ROOT] + [cast("keccak", name) for name in ROLES]:
            check(not self.has(role, actor), "successor already has timelock privileges")
        return actor

    def delay(self):
        return int(self.call(self.lock, "getMinDelay()(uint256)").split()[0])

    def has(self, role, actor):
        return self.call(self.lock, "hasRole(bytes32,address)(bool)", role, actor) == "true"

    def verify(self, initial, former, artifact):
        code = json.loads(Path(artifact).read_text())["deployedBytecode"]["object"]
        check(len(code) > 2 and self.read("code", self.impl) == code, "implementation bytecode mismatch")
        publisher, guardian, governor = map(address, ("PUBLISHER", "GUARDIAN", "UPGRADE_GOVERNOR"))
        deployer = address("DEPLOYER")
        check(len({publisher, guardian, governor}) == 3, "roles must be distinct")
        slots = self.slots()
        check(slots == dict(publisher=publisher, guardian=guardian, pendingPublisher=ZERO,
                            pendingGuardian=ZERO), "unexpected current or pending registry role")
        delay = self.delay()
        check(delay == 172800 if initial else delay >= 172800, "unexpected timelock delay")
        check(self.has(ROOT, self.lock), "timelock is not self-administered")
        former = {validated_address(s) for s in former}
        retired = former | {deployer}
        check(not retired.intersection({publisher, guardian, governor}), "deployer or former operator still active")
        subjects = retired | {publisher, guardian, governor, ZERO}
        for actor in subjects:
            check(not self.has(ROOT, actor), f"unexpected admin: {actor}")
        for name in ROLES:
            role = cast("keccak", name)
            for actor in subjects:
                check(self.has(role, actor) == (actor == governor), f"unexpected {name}: {actor}")
        rows = self.vendors()
        if initial:
            check(not rows, "initial registry is not empty")
        return dict(self.meta, **slots, governor=governor, delay=delay, vendorCount=len(rows),
                    checkedInactive=sorted(retired), verified=True)

    def vendors(self):
        rows, = json.loads(self.call(self.registry, "getAllVendors()((string,string,bool)[])", "--json"))
        return {(identity, origin): enabled for identity, origin, enabled in rows}

    def transaction(self, sender, target, signature, *args):
        data = cast("calldata", signature, *args)
        self.call(target, "--from", sender, "--data", data)
        return dict(self.meta, sender=sender, to=target, value=0, method=signature, args=args, data=data)

    def vendor(self, args):
        rows = self.vendors()
        if args.action == "list":
            return dict(self.meta, vendors=[dict(identity=i, origin=o, enabled=e) for (i, o), e in rows.items()])
        batch = args.action in ("init", "check")
        pairs = manifest(args.file) if batch else [(args.identity, args.origin)]
        if args.action != "check":
            role = "guardian" if getattr(args, "guardian", False) else "publisher"
            sender = address(role.upper())
            check(self.call(self.registry, role + "()(address)").lower() == sender, "unexpected " + role)
        txs = []
        for i, pair in enumerate(pairs):
            state = rows.get(pair)
            if args.action == "check":
                check(state is True, f"row {i} missing or disabled")
                continue
            if args.action == "init" and state is True:
                continue
            if args.action in ("add", "init"):
                check(state is None, f"row {i} already registered, use explicit enable if disabled")
                validate_add(*pair)
                method = "addVendor"
            else:
                check(state is not None, "unknown vendor")
                enable = args.action == "enable"
                check(state != enable, "vendor already in requested state")
                method = "enableVendor" if enable else "disableVendor"
            txs.append(self.transaction(sender, self.registry, method + "(string,string)", *pair))
        if args.action == "check":
            return dict(self.meta, authorized=len(pairs))
        if batch:
            return dict(self.meta, skipped=len(pairs) - len(txs), transactions=txs)
        return txs[0]

    def handover(self, args):
        slots = self.slots()
        governor = address("UPGRADE_GOVERNOR")
        role = args.role.capitalize()
        pending = slots["pending" + role]
        if args.action == "accept":
            actor = self.successor(args.nominee)
            check(actor == pending, "nominee does not match pending role")
            check(actor != governor and list(slots.values()).count(actor) == 1, "role collision")
            return self.transaction(actor, self.registry, f"accept{role}()")
        actor = address("PUBLISHER")
        check(actor == slots["publisher"], "unexpected publisher")
        if args.action == "cancel":
            check(pending != ZERO, "no pending nomination")
            target = ZERO
        else:
            check(pending == ZERO, "cancel existing nomination first")
            target = self.successor(args.nominee)
            check(target not in slots.values() and target != governor, "role collision")
        return self.transaction(actor, self.registry, f"propose{role}(address)", target)

    def govern(self, args):
        # One timelock batch gives all three roles to the successor and retires the old governor.
        old, new = address("UPGRADE_GOVERNOR"), self.successor(args.nominee)
        check(new != old and new not in self.slots().values(), "role collision")
        check(self.has(ROOT, self.lock) and not self.has(ROOT, old),
              "unexpected timelock admin")
        delay = self.delay()
        check(delay >= 172800, "upgrade delay below 48 hours")
        roles = [cast("keccak", name) for name in ROLES]
        for role in roles:
            check(self.has(role, old), "unexpected governor roles")
        calls = [cast("calldata", method + "(bytes32,address)", role, actor)
                 for method, actor in (("grantRole", new), ("revokeRole", old)) for role in roles]
        salt = validated_bytes32(args.salt)
        values = ["[" + ",".join(xs) + "]" for xs in ([self.lock] * len(calls), ["0"] * len(calls), calls)]
        params = [*values, ROOT, salt]
        types = "address[],uint256[],bytes[],bytes32,bytes32"
        op = self.call(self.lock, f"hashOperationBatch({types})(bytes32)", *params)
        if args.action == "schedule-governor":
            tx = self.transaction(old, self.lock, f"scheduleBatch({types},uint256)", *params, str(delay))
        else:
            check(op == validated_bytes32(args.operation), "unexpected operation id")
            tx = self.transaction(old, self.lock, f"executeBatch({types})", *params)
        return dict(tx, successor=new, operation=op, delay=delay)


def validated_address(value):
    check(re.fullmatch(r"0x[0-9a-fA-F]{40}", value) and int(value, 16), "invalid address")
    return value.lower()


def validated_bytes32(value):
    check(re.fullmatch(r"0x[0-9a-fA-F]{64}", value), "invalid bytes32")
    return value.lower()


def main():
    cli = argparse.ArgumentParser(description=__doc__)
    sub = cli.add_subparsers(dest="action", required=True)
    for name in ("verify", "list", "check"):
        cmd = sub.add_parser(name)
        cmd.add_argument("--finalized", action="store_true")
        if name == "verify":
            cmd.add_argument("--artifact", default="out/TeeTLSVendorRegistry.sol/TeeTLSVendorRegistry.json")
            cmd.add_argument("--initial", action="store_true")
            cmd.add_argument("--former", action="append", default=[])
        if name == "check":
            cmd.add_argument("file")
    sub.add_parser("init").add_argument("file")
    for name in ("add", "disable", "remove", "enable"):
        cmd = sub.add_parser(name)
        cmd.add_argument("identity")
        cmd.add_argument("origin")
        if name in ("remove", "disable"):
            cmd.add_argument("--guardian", action="store_true")
    for name in ("propose", "cancel", "accept"):
        cmd = sub.add_parser(name)
        cmd.add_argument("role", choices=["publisher", "guardian"])
        if name != "cancel":
            cmd.add_argument("nominee")
    for name in ("schedule-governor", "execute-governor"):
        cmd = sub.add_parser(name)
        cmd.add_argument("nominee")
        cmd.add_argument("salt")
        if name == "execute-governor":
            cmd.add_argument("operation")
    sub.add_parser("cancel-operation").add_argument("operation")
    args = cli.parse_args()
    reg = Registry(getattr(args, "finalized", False))
    if args.action == "verify":
        return reg.verify(args.initial, args.former, args.artifact)
    if args.action in ("propose", "accept", "cancel"):
        return reg.handover(args)
    if args.action == "cancel-operation":
        return reg.transaction(address("UPGRADE_GOVERNOR"), reg.lock, "cancel(bytes32)",
                               validated_bytes32(args.operation))
    if args.action.endswith("-governor"):
        return reg.govern(args)
    return reg.vendor(args)


if __name__ == "__main__":
    try:
        print(json.dumps(main(), indent=2))
    except (OSError, ValueError, KeyError, subprocess.CalledProcessError) as exc:
        sys.exit("registry refused: " + ("cast failed" if isinstance(exc, subprocess.CalledProcessError) else str(exc)))
