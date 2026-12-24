"""Bootstrap only the isolated, disposable teetls-line-lab Compose instance."""
import hashlib
import json
import os
from pathlib import Path
import re
import subprocess
import time

from _newapi import call, root_session

if os.environ.get("NEWAPI_URL") != "http://new-api:3000":
    raise RuntimeError("expected isolated Compose network")
for _ in range(30):
    try:
        if call("/api/status")[0] == 200:
            break
    except OSError:
        time.sleep(1)
admin = root_session()


def api(path, method="GET", body=None):
    status, reply, _ = call("/api/" + path, method, body, admin)
    if not reply.get("success"):
        raise RuntimeError((path, status, reply.get("message")))
    return reply.get("data")


os.environ.update(NEWAPI_ADMIN_USER="1", NEWAPI_ADMIN_TOKEN=admin)
subprocess.run(["/bin-test/configure"], check=True, timeout=18)
opts = {row["key"]: row["value"] for row in api("option/")}
print("network option names", [k for k in opts if "fetch" in k.lower() or "ssrf" in k.lower()])
vendors = ("alpha","beta")
for option, additions in [
    ("GroupRatio", {v:1 for v in vendors}),
    ("UserUsableGroups", {v:v for v in vendors}),
]:
    value = json.loads(opts.get(option) or "{}")
    value.update(additions)
    api("option/", "PUT", {"key":option,"value":json.dumps(value)})
channels = api("channel/?p=1&page_size=100")["items"]
tokens = api("token/?p=1&size=100")["items"]
keys = {}
for v in vendors:
    if not any(c["name"] == v for c in channels):
        ch = dict(name=v,type=1,group=v,status=1,models="gpt-4o,whisper-1,tts-1,text-embedding-3-small,gpt-image-1",
                  key="vendor-"+v,base_url="http://egress:8080/"+v,
                  header_override=json.dumps({"X-0G-Proof-Request-Id":"{client_header:X-0G-Proof-Request-Id}"}))
        api("channel/","POST",dict(mode="single",channel=ch))
    if not any(t["name"] == v for t in tokens):
        api("token/","POST",dict(name=v,group=v,unlimited_quota=True,expired_time=-1,remain_quota=0))
    tok = next(t for t in api("token/?p=1&size=100")["items"] if t["name"]==v)
    key = api(f"token/{tok['id']}/key","POST")
    if isinstance(key,dict):
        key=key["key"]
    keys[v]="sk-"+key.removeprefix("sk-")
os.umask(0o077)
Path("/tmp/lines.json").write_text(json.dumps(keys))
if api("user/self")["quota"]<50000000:
    api("user/manage","POST",dict(id=1,action="add_quota",mode="override",value=50000000))
for file in Path("/bin-test/plugins").glob("*.js"):
    source=file.read_text()
    sha=hashlib.sha256(source.encode()).hexdigest()
    key=re.search(r'\bkey:\s*"([^"]+)"',source)[1]
    path=f"plugin/task/{key}/"
    api("plugin/task","PUT",dict(source=source,sourceSha256=sha,enabled=True))
    item=next(v for v in api(path+"versions") if v["source_hash"]==sha)
    if not item.get("active"):
        api(path+"activate","POST",dict(version=item["version"]))
    assert any(v["source_hash"]==sha and v["active"] for v in api(path+"versions"))
    print("active",key)

import tomllib
media = tomllib.loads(Path("/deploy/channels.media.toml").read_text())["channel"]
media = [ch for ch in media if ch["type"]==61]
groups = {ch["group"]:1 for ch in media}
for option, additions in [
    ("GroupRatio", {**groups,"alpha":1,"beta":1}),
    ("UserUsableGroups", {g:g for g in [*groups,"alpha","beta"]}),
    ("ModelPrice",{m:0.001 for ch in media for m in ch["models"]}),
]:
    value=json.loads(opts.get(option) or "{}")
    value.update(additions)
    api("option/","PUT",{"key":option,"value":json.dumps(value)})
for ch in media:
    if not any(c["name"]==ch["name"] for c in channels):
        ch.pop("key_env")
        ch["key"]="vendor-"+ch["group"].removeprefix("teetls-")
        ch["status"]=1
        ch["models"]=",".join(ch["models"])
        for k in ("setting","model_mapping"):
            if k in ch:
                ch[k]=json.dumps(ch[k])
        api("channel/","POST",dict(mode="single",channel=ch))
for g in groups:
    if not any(t["name"]==g for t in tokens):
        api("token/","POST",dict(name=g,group=g,unlimited_quota=True,expired_time=-1,remain_quota=0))
    tok = next(t for t in api("token/?p=1&size=100")["items"] if t["name"]==g)
    key = api(f"token/{tok['id']}/key","POST")
    if isinstance(key,dict):
        key=key["key"]
    keys[g.removeprefix("teetls-")]="sk-"+key.removeprefix("sk-")
Path("/tmp/lines.json").write_text(json.dumps(keys))

# Same channel, separate metering identity for Router traffic.
if not any(t["name"]=="alpha-router" for t in tokens):
    api("token/","POST",dict(name="alpha-router",group="alpha",unlimited_quota=True,expired_time=-1,remain_quota=0))
tok = next(t for t in api("token/?p=1&size=100")["items"] if t["name"]=="alpha-router")
key = api(f"token/{tok['id']}/key","POST")
if isinstance(key,dict):
    key=key["key"]
Path("/tmp/router-line").write_text("sk-"+key.removeprefix("sk-"))

# One shared New API group. Both channels serve the same public model.
names = {f"gpt-4o@{v}": "gpt-4o" for v in vendors}
for option, additions in [
    ("GroupRatio", {"line": 1}),
    ("UserUsableGroups", {"line": "line"}),
    ("ModelRatio", {alias: 1 for alias in names}),
    ("ModelPrice", {"studio-video": 0.001}),
]:
    current = {o["key"]:o["value"] for o in api("option/")}
    value = json.loads(current[option])
    value.update(additions)
    api("option/", "PUT", {"key":option,"value":json.dumps(value)})
for v in vendors:
    alias = "gpt-4o@" + v
    models = alias + (",text-embedding-3-small,tts-1,whisper-1,gpt-image-1" if v == "alpha" else "")
    ch = dict(name="line-"+v,type=1,group="line",status=1,models=models,
              key="vendor-"+v,base_url="http://egress:8080/"+v,
              model_mapping=json.dumps({alias:names[alias]}),
              header_override=json.dumps({"X-0G-Proof-Request-Id":"{client_header:X-0G-Proof-Request-Id}"}))
    if not any(c["name"]==ch["name"] for c in channels):
        api("channel/","POST",dict(mode="single",channel=ch))
if not any(c["name"]=="line-video" for c in channels):
    ch = dict(name="line-video",type=61,group="line",status=1,models="studio-video",
              key="vendor-alpha",base_url="http://egress:8080/alpha",
              setting=json.dumps(dict(task_plugin_key="teetls-openai-video")))
    api("channel/","POST",dict(mode="single",channel=ch))
if not any(t["name"]=="line" for t in tokens):
    api("token/","POST",dict(name="line",group="line",unlimited_quota=True,expired_time=-1,remain_quota=0))
tok=next(t for t in api("token/?p=1&size=100")["items"] if t["name"]=="line")
key=api(f"token/{tok['id']}/key","POST")
if isinstance(key,dict):
    key=key["key"]
Path("/tmp/line-token").write_text("sk-"+key.removeprefix("sk-"))

# On this disposable instance declare endpoint metadata explicitly, as
# Standard does. New API defaults many media models to the chat endpoint.
for model, endpoints in {
    "studio-video": {"openai-video": "/v1/videos"},
    "gpt-image-1": {"image-generation": "/v1/images/generations", "image-edit": "/v1/images/edits"},
    "tts-1": {"audio-speech": "/v1/audio/speech"},
    "whisper-1": {"audio-transcription": "/v1/audio/transcriptions"},
    "text-embedding-3-small": {"embedding": "/v1/embeddings"},
}.items():
    api("models/", "POST", dict(model_name=model, status=1, sync_official=0, endpoints=json.dumps(endpoints)))
