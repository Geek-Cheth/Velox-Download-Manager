"""Prepare a Chrome Web Store upload from a verified local build."""

import json
from pathlib import Path
from zipfile import ZIP_DEFLATED, ZipFile


root = Path(__file__).resolve().parents[1]
package = root / "dist/velox-extension.zip"
output = package.with_name("velox-store.zip")
assets = {
    "manifest.json", "popup.html", "sidepanel.html", "popup.js", "popup.css",
    "background.js", "icons/icon16.png", "icons/icon48.png", "icons/icon128.png",
}

with ZipFile(package) as source:
    if sorted(source.namelist()) != sorted(assets):
        raise SystemExit("Unexpected extension package contents. Check scripts/build.sh.")
    files = {name: source.read(name) for name in sorted(assets)}
    for name, content in files.items():
        if content != (root / "extension" / name).read_bytes():
            raise SystemExit(f"Outdated {name}. Run scripts/build.sh first.")

# The store assigns the item ID. Keep the fixed development key in the
# unpacked build only; register the assigned ID with the desktop app.
manifest = json.loads(files["manifest.json"])
manifest.pop("key", None)
files["manifest.json"] = json.dumps(manifest, indent=2) + "\n"
with ZipFile(output, "w", ZIP_DEFLATED) as archive:
    for name, content in files.items():
        archive.writestr(name, content)
print(f"{output} (version {manifest['version']})")
