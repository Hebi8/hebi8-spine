#!/bin/bash
set -eu
cd "$(dirname "$0")"
export PATH="/opt/homebrew/bin:/usr/local/bin:$PATH"
export TMPDIR=/private/tmp
export H8C_TEST_BIN="$PWD/bin/h8c" H8S_TEST_BIN="$PWD/bin/h8s"
export WEBCHAT_TEST_BIN="$PWD/bin/h8s-webchat" ORBIT_TEST_BIN="$PWD/bin"
export CHROME_PATH="${CHROME_PATH:-/Applications/Google Chrome.app/Contents/MacOS/Google Chrome}"
if ! command -v node >/dev/null || ! node -e 'process.exit(+process.versions.node.split(".")[0] < 22 ? 1 : 0)'; then
  echo "请先安装 Node.js 22 或更高版本。"
  exit 1
fi
if ! test -x "$CHROME_PATH" || ! test -x "$WEBCHAT_TEST_BIN"; then
  echo "没有找到 Chrome 或演示二进制，请先解压整个目录。"
  exit 1
fi
echo "Orbit × Spine · 临时离线演示"
echo "请使用虚构任务，不要输入个人信息。演示不会登录 Gemini。"
if [[ "${1:-}" = "--check" ]]; then
  exec node demo.cjs
fi
exec node demo.cjs --serve --open
