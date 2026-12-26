#!/usr/bin/env python3
"""Build a runtime-only WebExtension zip with manifest.json at its root."""

import argparse
import json
from pathlib import Path
from zipfile import ZIP_DEFLATED, ZipFile, ZipInfo

root = Path(__file__).resolve().parent
parser = argparse.ArgumentParser(description=__doc__)
parser.add_argument("output", type=Path)
parser.add_argument("--firefox", action="store_true")
args = parser.parse_args()
manifest = json.loads((root / "manifest.json").read_text(encoding="utf-8"))
worker = manifest["background"]["service_worker"]
files = {worker, "popup.html", "popup.css", "popup.js"}
for script in manifest["content_scripts"]:
    files.update(script["js"])

if args.firefox:
    manifest["background"] = {"scripts": ["shared.js", worker]}
    manifest["browser_specific_settings"] = {
        "gecko": {
            "id": "{9ed17e21-becd-4e16-8a22-d29909f05488}",
            "strict_min_version": "140.0",
            "data_collection_permissions": {
                "required": [
                    "personallyIdentifyingInfo",
                    "personalCommunications",
                    "websiteContent",
                    "browsingActivity",
                ]
            },
        },
        "gecko_android": {"strict_min_version": "142.0"},
    }

assets = {name: (root / name).read_bytes() for name in sorted(files)}
assets["manifest.json"] = json.dumps(manifest, ensure_ascii=False, indent=2).encode()
args.output.parent.mkdir(parents=True, exist_ok=True)
with ZipFile(args.output, "w") as archive:
    for name, data in assets.items():
        info = ZipInfo(name)
        info.external_attr = 0o644 << 16
        archive.writestr(info, data, compress_type=ZIP_DEFLATED)
print(args.output)
