"""Run the standalone integration suite on the disposable internal network."""
import os
import subprocess
import time
from _newapi import call

if os.environ.get("NEWAPI_URL") != "http://new-api:3000":
    raise RuntimeError("isolated test instance required")
from setup import admin

# New API rc.45 caches the anonymous price feed for up to one minute.
for _ in range(40):
    rows = call("/api/pricing")[1].get("data", [])
    types = {t for row in rows if "line" in row.get("enable_groups", [])
             for t in row.get("supported_endpoint_types", [])}
    if {"openai-video", "audio-speech", "embedding", "audio-transcription", "image-edit", "openai"} <= types:
        break
    time.sleep(2)
else:
    raise RuntimeError("line aliases missing from New API pricing")
subprocess.run(
    ["/bin-test/line.test", "-test.run", "^TestLineNewAPI$", "-test.v", "-test.timeout", "120s"],
    env={**os.environ, "TEETLS_LINE_TEST": "1", "TEETLS_TEST_ADMIN": admin},
    check=True,
)
