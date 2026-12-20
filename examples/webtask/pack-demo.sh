#!/bin/bash
# Assemble a private demo from prebuilt binaries. No services or live data.
set -eu
cd "$(dirname "$0")"
: "${H8C_TEST_BIN:?}" "${H8S_TEST_BIN:?}" "${WEBCHAT_TEST_BIN:?}" "${ORBIT_TEST_BIN:?}"
bundle="${1:?pass an absolute destination directory for the demo}"
case "$bundle" in /*) ;; *) echo 'Expected absolute path' >&2; exit 1;; esac
mkdir -m 700 "$bundle"
mkdir "$bundle/bin"
cp Demo.command demo.cjs fixture.cjs model-fixture.cjs page.cjs worker.cjs package.json package-lock.json "$bundle/"
cp -R node_modules "$bundle/"
for name in h8o-hub h8o-runner; do cp "$ORBIT_TEST_BIN/$name" "$bundle/bin/"; done
cp "$H8S_TEST_BIN" "$bundle/bin/h8s"
cp "$H8C_TEST_BIN" "$bundle/bin/h8c"
cp "$WEBCHAT_TEST_BIN" "$bundle/bin/h8s-webchat"
cp ../../LICENSE "$bundle/LICENSE"
cp DEMO.md "$bundle/README.md"
