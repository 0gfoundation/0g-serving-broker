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
    media = json.loads(Path("/deploy/plugins.example.json").read_text())
    config["TaskDirectory"] = "/tmp/tasks"
    for name in ("minimax","bailian"):
        v = media["Vendors"][name]
        os.environ[v["TokenEnv"]] = lines[name]
        vendors[name] = dict(v,Origin="https://"+name+".test",AssetHosts=[name+".test"])
    cfg=Path("/suite/config.yaml").read_text().split("service:")[0]+Path("/suite/video.yaml").read_text()
    Path("/tmp/video.yaml").write_text(cfg)
    os.environ["CONFIG_FILE"]="/tmp/video.yaml"
Path('/tmp/routes.json').write_text(json.dumps(config))
os.environ['ZG_TEETLS_CONFIG']='/tmp/routes.json'
for app in ('shell','0g-inference-event'):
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
