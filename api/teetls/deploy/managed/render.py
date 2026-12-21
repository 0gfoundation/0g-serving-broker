"""Render a staging-preview candidate using a published, immutable TeeTLS image."""
import argparse
import re
from pathlib import Path

parser = argparse.ArgumentParser()
parser.add_argument("digest")
parser.add_argument("destination", type=Path)
drain = parser.add_mutually_exclusive_group()
drain.add_argument("--preview-drain", action="store_true", help="use both read and proof credentials for staging-preview only")
drain.add_argument("--enable-drain", action="store_true", help="include the operator token and persistent drain volume")
args = parser.parse_args()

if not re.fullmatch(r"sha256:[a-f0-9]{64}", args.digest):
    parser.error("expected sha256:<64 lowercase hex digits>")
base = Path(__file__).parent
compose = (base / "compose.yaml.in").read_text().replace("@IMAGE@", "ghcr.io/0gfoundation/teetls-preview@" + args.digest)
manifest = (base / "cvm.yaml").read_text()
if re.fullmatch(r"teetls-staging-v[1-9][0-9]*", args.destination.name):
    manifest = manifest.replace("name: teetls-staging-v1", f"name: {args.destination.name}")
if args.enable_drain or args.preview_drain:
    # Expand only the drain-specific lines. Older manifests need no new secret.
    compose = compose.replace("# drain: ", "")
    if args.preview_drain:
        compose = compose.replace("TEETLS_DRAIN_TOKEN: ${TEETLS_DRAIN_TOKEN}", 'TEETLS_PREVIEW_DRAIN: "true"')
    else:
        manifest += "  - TEETLS_DRAIN_TOKEN\n"
else:
    compose = "".join(line for line in compose.splitlines(keepends=True) if "# drain: " not in line)
args.destination.mkdir(parents=True, exist_ok=False)
(args.destination / "docker-compose.yml").write_text(compose)
(args.destination / "cvm.yaml").write_text(manifest)
