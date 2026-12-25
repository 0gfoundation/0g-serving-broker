"""Render a staging candidate using a published, immutable TeeTLS image."""
import argparse
import re
from pathlib import Path

parser = argparse.ArgumentParser()
parser.add_argument("digest")
parser.add_argument("destination", type=Path)
parser.add_argument("--upstream-key", action="append", metavar="ENV_NAME",
                    help="repeat for each Egress credential alias, omit for disabled channels")
parser.add_argument("--isolate-egress", action="store_true", help="remove public egress network for injection-only tests")
parser.add_argument("--enable-drain", action="store_true", help="include the operator token and persistent drain volume")
parser.add_argument("--enable-admin", action="store_true", help="enable volatile chat catalog management")
args = parser.parse_args()

if not re.fullmatch(r"sha256:[a-f0-9]{64}", args.digest):
    parser.error("expected sha256:<64 lowercase hex digits>")
base = Path(__file__).parent
compose = (base / "compose.yaml.in").read_text().replace("@IMAGE@", "ghcr.io/0gfoundation/teetls@" + args.digest)
manifest = (base / "cvm.yaml").read_text()
if args.isolate_egress:
    compose = compose.replace("networks: [vendor, internet]", "networks: [vendor]").replace("  internet: {}\n", "")
    if "internet" in compose or "networks: [vendor]" not in compose:
        parser.error("could not isolate Egress")
if args.upstream_key:
    keys = sorted(set(args.upstream_key))
    if len(keys) != len(args.upstream_key) or any(
            k == "TEETLS_UPSTREAM_0G_PC_KEY" or len(k) > 64 or not re.fullmatch(r"TEETLS_UPSTREAM_[A-Z0-9]+(?:_[A-Z0-9]+)*_KEY", k) for k in keys):
        parser.error("expected distinct upstream credential environment names")
    anchor = "      TEETLS_UPSTREAMS: ${TEETLS_UPSTREAMS}"
    compose = compose.replace(anchor, anchor + "".join(f"\n      {k}: ${{{k}}}" for k in keys))
    manifest += "".join(f"  - {k}\n" for k in keys)
if re.fullmatch(r"teetls-staging-v[1-9][0-9]*", args.destination.name):
    manifest = manifest.replace("name: teetls-staging-v1", f"name: {args.destination.name}")
if args.enable_admin:
    if args.isolate_egress:
        parser.error("runtime requires access to the vendor registry")
    compose = compose.replace('"/usr/local/bin/configure", "provision"', '"/usr/local/bin/configure", "manage"')
    compose = compose.replace('configure: {condition: service_completed_successfully}', 'configure: {condition: service_healthy}')
    compose = compose.replace('    restart: "no"\n  egress:', '    healthcheck:\n      test: ["CMD", "/usr/bin/test", "-S", "/tokens/configure.sock"]\n      interval: 2s\n      retries: 30\n    restart: unless-stopped\n  egress:')
    compose = compose.replace('      TEETLS_UPSTREAMS:', '      TEETLS_RUNTIME: "1"\n      TEETLS_UPSTREAMS:')
    compose = compose.replace('      TEETLS_LINE_TOKEN:', '      TEETLS_RUNTIME: "1"\n      TEETLS_ADMIN_TOKEN: ${TEETLS_ADMIN_TOKEN}\n      TEETLS_LINE_TOKEN:')
    manifest += "  - TEETLS_ADMIN_TOKEN\n"
if args.enable_drain:
    compose = compose.replace("# drain: ", "")
    manifest += "  - TEETLS_DRAIN_TOKEN\n"
else:
    compose = "".join(line for line in compose.splitlines(keepends=True) if "# drain: " not in line)
args.destination.mkdir(parents=True, exist_ok=False)
(args.destination / "docker-compose.yml").write_text(compose)
(args.destination / "cvm.yaml").write_text(manifest)
