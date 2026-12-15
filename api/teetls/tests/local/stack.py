"""Run on the isolated runner only, using Hardhat's public development account."""
import os
import json
import subprocess
import socket
import time
from pathlib import Path

assert os.environ['NETWORK'] == 'hardhat'
lines = json.loads(Path('/tmp/lines.json').read_text())
vendors = {}
for name in ('alpha','beta'):
    key = 'LINE_' + name.upper()
    os.environ[key] = lines[name]
    vendors[name] = dict(Origin='https://'+name+'.test',TokenEnv=key,AllowConversion=True,
                         Models={'gpt-4o':'gpt-4o'},Operations={'/chat/completions':'/chat/completions'})
config = dict(NewAPI=os.environ['NEWAPI_URL'],Socket='/tmp/p1.sock',Vendors=vendors)
if os.getenv("VIDEO") == "1":
    os.environ["TEETLS_REGISTRATION_KEY"] = "bc"*32
    os.environ["TEETLS_REGISTRATION_DIR"] = "/tmp/registrations"
    media = json.loads(Path("/deploy/plugins.example.json").read_text())
    config["TaskDirectory"] = "/tmp/tasks"
    for name in ("minimax","bailian"):
        v = media["Vendors"][name]
        os.environ[v["TokenEnv"]] = lines[name]
        vendors[name] = dict(v,Origin="https://"+name+".test",AssetHosts=[name+".test"])
    cfg=Path("/suite/config.yaml").read_text().split("service:")[0]+Path("/suite/video.yaml").read_text()
    Path("/tmp/video.yaml").write_text(cfg)
    os.environ["CONFIG_FILE"]="/tmp/video.yaml"
billing = os.getenv("MEDIA_BILLING")
if billing:
    kind, model, path = {
        "speech": ("speech-to-text","whisper-1","/audio/transcriptions"),
        "edit": ("image-editing","gpt-image-1","/images/edits"),
    }[billing]
    vendors["alpha"].update(Models={model:model},Operations={path:path})
    price_in,price_out = ("1000000000","0") if billing=="speech" else ("0","2000000000")
    cfg = Path("/suite/config.yaml").read_text().split("service:")[0]+f"""allowTokenBilledSpeechToText: true
service:
  type: {kind}
  model: {model}
  providerType: centralized
  providerIdentity: alpha
  verifiability: TeeML
  targetUrl: https://alpha.test
  servingUrl: http://runner:3080
  inputPrice: "{price_in}"
  outputPrice: "{price_out}"
"""
    Path("/tmp/media.yaml").write_text(cfg)
    os.environ["CONFIG_FILE"]="/tmp/media.yaml"
Path('/tmp/routes.json').write_text(json.dumps(config))
os.environ['ZG_TEETLS_CONFIG']='/tmp/routes.json'
for app in (('shell',) if billing else ('shell','0g-inference-event')):
    with open('/tmp/'+app+'.log','w') as f:
        proc = subprocess.Popen(['/bin-test/'+app],stdout=f,stderr=f)
    if app == 'shell':
        # The Shell runs MySQL migrations. Event must not start before them.
        for _ in range(60):
            if proc.poll() is not None:
                raise RuntimeError("Shell exited, see /tmp/shell.log")
            try:
                with socket.create_connection(('127.0.0.1', 3080), timeout=1):
                    break
            except OSError:
                time.sleep(0.5)
        else:
            raise RuntimeError("Shell readiness timeout")
