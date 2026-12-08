"""Configure the registry and gateway with the embedded issuer's public key."""

import json
import os
from pathlib import Path
import time
import urllib.error
import urllib.request

LOCAL_ISSUER = "http://localhost:8080"
PUBLIC_ISSUER = os.getenv("ISSUER_PUBLIC", LOCAL_ISSUER)
INTERNAL_ISSUER = "http://subsoil:5000"


def fetch(path):
    with urllib.request.urlopen(INTERNAL_ISSUER + path, timeout=5) as response:
        return response.read()


for attempt in range(120):
    try:
        keys = fetch("/oauth2/jwks")
        public_key = fetch("/oauth2/public-key")
        break
    except (OSError, urllib.error.URLError):
        if attempt == 119:
            raise
        time.sleep(1)

config = {
    "distSpecVersion": "1.1.1",
    "storage": {"rootDirectory": "/var/lib/zot", "maxRepoBytes": 67108864, "maxRepos": 128},
    "http": {
        "address": "0.0.0.0",
        "port": "5000",
        "auth": {"bearer": {
            "realm": PUBLIC_ISSUER + "/oauth2/registry",
            "service": "zot",
            "cert": "/config/public.pem",
        }},
    },
    "log": {"level": "warn"},
}
Path("/config/jwks.json").write_bytes(keys)
Path("/config/public.pem").write_bytes(public_key)
Path("/config/zot.json").write_text(json.dumps(config))
if "FILES_PUBLIC" in os.environ:
    envoy = Path("/demo/envoy.yaml").read_text()
    Path("/envoy/envoy.yaml").write_text(envoy.replace(LOCAL_ISSUER, PUBLIC_ISSUER))
print("Configured Zot and Envoy with the Subsoil issuer's public key.", flush=True)
