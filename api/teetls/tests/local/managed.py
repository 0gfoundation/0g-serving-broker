"""Run only the private bootstrap/DB/New API portion, using test binaries and synthetic routes."""
import json
from pathlib import Path
import sys
import yaml

base = Path(__file__).resolve().parents[2] / "deploy"
root = Path(sys.argv[1]).resolve()
routes = json.loads((base / "line.example.json").read_text())
pricing = {}
routes["Vendors"] = {}
for name in ("alpha", "beta"):
    caps = {"gpt-4o@" + name: ["/chat/completions"]}
    if name == "alpha":
        caps.update({"tts-1": ["/audio/speech"], "whisper-1": ["/audio/transcriptions"],
                     "text-embedding-3-small": ["/embeddings"],
                     "gpt-image-1": ["/images/generations", "/images/edits"]})
    routes["Vendors"][name] = {
        "Auth": {"Type": "bearer", "KeyEnv": "TEETLS_UPSTREAM_" + name.upper() + "_KEY"},
        "Origin": "https://" + name + ".test", "AllowConversion": True,
        "Models": {k: k.split("@")[0] for k in caps}, "Capabilities": caps,
        "Operations": {op: op for paths in caps.values() for op in paths}
    }
    for alias in caps:
        pricing[alias] = {"Ratio": 1, "Completion": 1}
runtime = "--runtime" in sys.argv
if runtime:
    del routes["Vendors"]
    routes["UpstreamEnvironment"] = "staging"
    routes["ChatModels"] = {"alpha": {"gpt-4o@alpha": "gpt-4o"}}
    pricing = {"gpt-4o@alpha": {"Ratio": 1, "Completion": 1, "cache_divisor": 4}}
(root / "config").mkdir(exist_ok=True)
if not runtime:
    pricing["gpt-4o@alpha"].update(cache_divisor=5, tiers=[
        {"max_in": 32000, "in": "1", "out": "1"}, {"max_in": 0, "in": "2", "out": "2"}])
    pricing["tts-1"] = {"SpeechRatio": 0.1}
(root / "config/line.json").write_text(json.dumps(routes))
(root / "config/pricing.json").write_text(json.dumps(pricing))
doc = yaml.safe_load((base / "managed/compose.yaml.in").read_text().replace("@IMAGE@", "python:3.12-alpine"))
for name in ["ingress", "egress", "shell"]:
    del doc["services"][name]
for name in ["bootstrap", "configure"]:
    service = doc["services"][name]
    service["command"][0] = "/bin-test/" + name
    service["volumes"].append(str(root / "bin") + ":/bin-test:ro")
configure = doc["services"]["configure"]
del configure["depends_on"]["egress"]
configure["environment"]["ZG_TEETLS_CONFIG"] = "/etc/teetls/line.json"
configure["volumes"].append(str(root / "config") + ":/etc/teetls:ro")
doc["services"]["runner"] = {
    "image": "python:3.12-alpine", "command": ["sleep", "infinity"],
    "volumes": [str(root / "bin") + ":/bin-test:ro", "tokens:/tokens:ro",
                str(base) + ":/deploy:ro", str(root / "config") + ":/etc/teetls:ro"],
    "networks": {"vendor": {"aliases": ["egress"]}},
    "environment": {"TEETLS_LINE_TEST": "1", "TEETLS_MANAGED_TEST": "1",
                    "TEETLS_UPSTREAM_ALPHA_KEY": "vendor-alpha", "TEETLS_UPSTREAM_BETA_KEY": "vendor-beta"}
}
if runtime:
    configure["volumes"].remove("evidence:/run/teetls:ro")
    configure["command"][1] = "manage"
    doc["services"]["runner"]["environment"]["TEETLS_UPSTREAM_ALPHA_KEY"] = "runtime-vendor-alpha"
    doc["services"]["runner"]["environment"]["TEETLS_RUNTIME_TEST"] = "1"
    for network in doc["networks"]:
        doc["networks"][network] = {"internal": True}
(root / "lab.yaml").write_text(yaml.safe_dump(doc))
