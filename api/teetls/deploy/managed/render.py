"""Render a staging-preview candidate using a published, immutable TeeTLS image."""
import argparse
import re
from pathlib import Path

parser = argparse.ArgumentParser()
parser.add_argument("digest")
parser.add_argument("destination", type=Path)
args = parser.parse_args()
if not re.fullmatch(r"sha256:[a-f0-9]{64}", args.digest):
    parser.error("expected sha256:<64 lowercase hex digits>")
base = Path(__file__).parent
compose = (base / "compose.yaml.in").read_text().replace("@IMAGE@", "ghcr.io/0gfoundation/teetls-preview@" + args.digest)
args.destination.mkdir(parents=True, exist_ok=False)
(args.destination / "docker-compose.yml").write_text(compose)
(args.destination / "cvm.yaml").write_bytes((base / "cvm.yaml").read_bytes())
