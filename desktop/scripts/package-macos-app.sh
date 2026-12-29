#!/usr/bin/env bash
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "$0")/.." && pwd)"
REPO_ROOT="$(cd "${ROOT_DIR}/.." && pwd)"
cd "$ROOT_DIR"

RAW_VERSION="${VERSION:-0.1.0}"
CLEAN_VER="${RAW_VERSION#v}"
if [[ "$RAW_VERSION" == "devel" ]]; then
  BUILD_VERSION="devel"
  CLEAN_VER="0.1.0"
else
  BUILD_VERSION="v${CLEAN_VER}"
fi
COMMIT="${COMMIT:-$(git -C "$REPO_ROOT" rev-parse --short=12 HEAD 2>/dev/null || echo unknown)}"
GOARCH="${GOARCH:-arm64}"
OUT_DIR="${OUT_DIR:-dist}"
SKIP_NOTARIZE="${SKIP_NOTARIZE:-0}"

mkdir -p "$OUT_DIR"
ABS_OUT_DIR="$(cd "$OUT_DIR" && pwd -P)"
APP_DIR="${ABS_OUT_DIR}/Spine.app"

# Under GitHub Actions (especially macOS self-hosted LaunchAgent runners), skip
# ~/Library/Application Support/go/env so TCC-protected paths cannot block `go`.
if [[ "${GITHUB_ACTIONS:-}" == "true" ]]; then
  export GOENV=off
fi

probe_abs_writable_dir() {
  local dir="$1" probe=""
  [[ -n "$dir" && "$dir" != "off" && "$dir" == /* ]] || return 1
  mkdir -p "$dir" >/dev/null 2>&1 || return 1
  probe="$(mktemp "${dir%/}/.spine-probe.XXXXXX" 2>/dev/null)" || return 1
  rm -f "$probe" >/dev/null 2>&1 || true
  return 0
}

FALLBACK_SCRATCH=""
cleanup_scratch() {
  if [[ -n "$FALLBACK_SCRATCH" ]]; then
    chmod -R u+w "$FALLBACK_SCRATCH" >/dev/null 2>&1 || true
    rm -rf "$FALLBACK_SCRATCH" >/dev/null 2>&1 || true
  fi
}
trap cleanup_scratch EXIT

ensure_fallback_scratch() {
  if [[ -n "$FALLBACK_SCRATCH" ]]; then
    return 0
  fi
  local cand="" dir=""
  for cand in "${RUNNER_TEMP:-}" "${TMPDIR:-}" "/private/tmp" "/tmp"; do
    [[ -n "$cand" && "$cand" == /* ]] || continue
    mkdir -p "$cand" >/dev/null 2>&1 || continue
    if dir="$(mktemp -d "${cand%/}/spine-pkg.XXXXXX" 2>/dev/null)"; then
      FALLBACK_SCRATCH="$(cd "$dir" && pwd -P)"
      return 0
    fi
  done
  echo "ERROR: Could not allocate a writable scratch directory" >&2
  exit 1
}

eff_gocache="$(go env GOCACHE 2>/dev/null || true)"
if ! probe_abs_writable_dir "$eff_gocache"; then
  ensure_fallback_scratch
  export GOCACHE="${FALLBACK_SCRATCH}/go-cache"
  mkdir -p "$GOCACHE"
fi

eff_gomodcache="$(go env GOMODCACHE 2>/dev/null || true)"
if ! probe_abs_writable_dir "$eff_gomodcache"; then
  ensure_fallback_scratch
  export GOMODCACHE="${FALLBACK_SCRATCH}/go-mod"
  mkdir -p "$GOMODCACHE"
fi

eff_gotmpdir="${GOTMPDIR:-$(go env GOTMPDIR 2>/dev/null || true)}"
probe_tmp_target="${eff_gotmpdir:-${TMPDIR:-/tmp}}"
if ! probe_abs_writable_dir "$probe_tmp_target"; then
  ensure_fallback_scratch
  export GOTMPDIR="${FALLBACK_SCRATCH}/go-tmp"
  mkdir -p "$GOTMPDIR"
fi

if [[ "${SKIP_WEB_BUILD:-0}" != "1" ]] || [[ ! -f "webui/dist/index.html" ]]; then
  echo "==> Building embedded web UI"
  npm --prefix web run build
fi

if [[ ! -f "webui/dist/index.html" ]]; then
  echo "ERROR: webui/dist/index.html missing" >&2
  exit 1
fi

if [[ ! -f "assets/icons/AppIcon.icns" ]]; then
  echo "ERROR: assets/icons/AppIcon.icns missing" >&2
  exit 1
fi

rm -rf "$APP_DIR"
mkdir -p "${APP_DIR}/Contents/MacOS" "${APP_DIR}/Contents/Resources/bin"

H8S_LDFLAGS="-s -w -X main.version=${BUILD_VERSION} -X main.commit=${COMMIT}"
DESKTOP_LDFLAGS="-s -w -X github.com/Hebi8/hebi8-spine/desktop/internal/buildinfo.version=${BUILD_VERSION} -X github.com/Hebi8/hebi8-spine/desktop/internal/buildinfo.commit=${COMMIT}"

echo "==> Building bundled h8s (darwin/${GOARCH}, version=${BUILD_VERSION}, commit=${COMMIT})"
(
  cd "$REPO_ROOT"
  CGO_ENABLED=0 GOOS=darwin GOARCH="${GOARCH}" go build -trimpath -ldflags "$H8S_LDFLAGS" -o "${APP_DIR}/Contents/Resources/bin/h8s" ./cmd/h8s
)

echo "==> Building Spine.app (darwin/${GOARCH}, version=${BUILD_VERSION}, commit=${COMMIT})"
CGO_ENABLED=0 GOOS=darwin GOARCH="${GOARCH}" go build -trimpath -ldflags "$DESKTOP_LDFLAGS" -o "${APP_DIR}/Contents/MacOS/Spine" ./cmd/spine-desktop
CGO_ENABLED=0 GOOS=darwin GOARCH="${GOARCH}" go build -trimpath -ldflags "$DESKTOP_LDFLAGS" -o "${APP_DIR}/Contents/Resources/bin/spine" ./cmd/spine
cp "assets/icons/AppIcon.icns" "${APP_DIR}/Contents/Resources/AppIcon.icns"

cat > "${APP_DIR}/Contents/Info.plist" <<PLIST
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>CFBundleDevelopmentRegion</key>
  <string>en</string>
  <key>CFBundleDisplayName</key>
  <string>Spine</string>
  <key>CFBundleExecutable</key>
  <string>Spine</string>
  <key>CFBundleIconFile</key>
  <string>AppIcon</string>
  <key>CFBundleIdentifier</key>
  <string>com.hebi8.spine-client</string>
  <key>CFBundleInfoDictionaryVersion</key>
  <string>6.0</string>
  <key>CFBundleName</key>
  <string>Spine</string>
  <key>CFBundlePackageType</key>
  <string>APPL</string>
  <key>CFBundleShortVersionString</key>
  <string>${CLEAN_VER}</string>
  <key>CFBundleVersion</key>
  <string>${CLEAN_VER}</string>
  <key>LSMinimumSystemVersion</key>
  <string>13.0</string>
  <key>NSHighResolutionCapable</key>
  <true/>
</dict>
</plist>
PLIST

# Inside-out code signing & optional notarization on macOS.
if [[ "$(uname -s)" == "Darwin" ]] && command -v codesign >/dev/null 2>&1; then
  ensure_fallback_scratch

  sign_bundle_inside_out() {
    local sign_id="$1"
    local kc_path="${2:-}"
    local common_args=(--force --sign "$sign_id")
    if [[ -n "$kc_path" ]]; then
      common_args+=(--keychain "$kc_path")
    fi
    if [[ "$sign_id" != "-" ]]; then
      common_args+=(--options runtime --timestamp)
    fi

    echo "==> Signing bundled h8s, spine CLI, desktop binary, and Spine.app (${sign_id})"
    codesign "${common_args[@]}" --identifier "io.github.hebi8.h8s" "${APP_DIR}/Contents/Resources/bin/h8s"
    codesign "${common_args[@]}" --identifier "com.hebi8.spine-client.cli" "${APP_DIR}/Contents/Resources/bin/spine"
    codesign "${common_args[@]}" "${APP_DIR}/Contents/MacOS/Spine"
    codesign "${common_args[@]}" "$APP_DIR"
    codesign --verify --deep --strict "$APP_DIR"
  }

  USED_SIGN_ID=""
  if [[ -n "${APPLE_CERTIFICATE_P12:-}" ]] && [[ "${CODESIGN_IDENTITY:-}" != "-" ]]; then
    : "${APPLE_CERTIFICATE_PASSWORD:?APPLE_CERTIFICATE_PASSWORD is required when APPLE_CERTIFICATE_P12 is set}"
    LOCK_FILE="${RUNNER_TEMP:-/tmp}/spine-codesign.lock"
    export APP_DIR FALLBACK_SCRATCH APPLE_CERTIFICATE_P12 APPLE_CERTIFICATE_PASSWORD
    /usr/bin/lockf -k "$LOCK_FILE" bash -c '
      set -euo pipefail
      umask 077
      kc="${FALLBACK_SCRATCH}/signing.keychain-db"
      orig_kcs=()
      while IFS= read -r line; do
        line="$(echo "$line" | sed "s/^[[:space:]]*\"//;s/\"[[:space:]]*$//")"
        [[ -n "$line" ]] && orig_kcs+=("$line")
      done < <(security list-keychains -d user)

      cleanup_kc() {
        if (( ${#orig_kcs[@]} > 0 )); then
          security list-keychains -d user -s "${orig_kcs[@]}" >/dev/null 2>&1 || true
        fi
        security delete-keychain "$kc" >/dev/null 2>&1 || true
        rm -f "${FALLBACK_SCRATCH}/cert.p12" >/dev/null 2>&1 || true
      }
      trap cleanup_kc EXIT

      kc_pass="$(openssl rand -hex 24)"
      security create-keychain -p "$kc_pass" "$kc"
      security unlock-keychain -p "$kc_pass" "$kc"
      printf "%s" "$APPLE_CERTIFICATE_P12" | base64 --decode > "${FALLBACK_SCRATCH}/cert.p12"
      security import "${FALLBACK_SCRATCH}/cert.p12" -k "$kc" -f pkcs12 -P "$APPLE_CERTIFICATE_PASSWORD" -T /usr/bin/codesign
      rm -f "${FALLBACK_SCRATCH}/cert.p12"
      security set-key-partition-list -S apple-tool:,apple:,codesign: -s -k "$kc_pass" "$kc" >/dev/null
      if (( ${#orig_kcs[@]} > 0 )); then
        security list-keychains -d user -s "${orig_kcs[@]}" "$kc"
      else
        security list-keychains -d user -s "$kc"
      fi

      identity="$(security find-identity -v -p codesigning "$kc" | awk "/\"Developer ID Application: / {print \$2; exit}")"
      if [[ ! "$identity" =~ ^[[:xdigit:]]{40}$ ]]; then
        echo "ERROR: Expected valid Developer ID Application identity in ephemeral keychain" >&2
        exit 1
      fi
      codesign --force --sign "$identity" --keychain "$kc" --options runtime --timestamp --identifier "io.github.hebi8.h8s" "${APP_DIR}/Contents/Resources/bin/h8s"
      codesign --force --sign "$identity" --keychain "$kc" --options runtime --timestamp --identifier "com.hebi8.spine-client.cli" "${APP_DIR}/Contents/Resources/bin/spine"
      codesign --force --sign "$identity" --keychain "$kc" --options runtime --timestamp "${APP_DIR}/Contents/MacOS/Spine"
      codesign --force --sign "$identity" --keychain "$kc" --options runtime --timestamp "$APP_DIR"
      codesign --verify --deep --strict "$APP_DIR"
    '
    USED_SIGN_ID="Developer ID"
  else
    SIGN_ID="${CODESIGN_IDENTITY:-}"
    if [[ -z "$SIGN_ID" ]]; then
      DETECTED_ID="$(security find-identity -v -p codesigning 2>/dev/null | awk '/"Developer ID Application: / {print $2; exit}' || true)"
      if [[ -n "$DETECTED_ID" ]]; then
        SIGN_ID="$DETECTED_ID"
      else
        SIGN_ID="-"
      fi
    fi
    sign_bundle_inside_out "$SIGN_ID"
    USED_SIGN_ID="$SIGN_ID"
  fi

  if [[ "$USED_SIGN_ID" != "-" ]] && [[ "$SKIP_NOTARIZE" != "1" ]]; then
    NOTARY_ARGS=()
    if [[ -n "${APPLE_NOTARY_PROFILE:-}" ]]; then
      NOTARY_ARGS=(--keychain-profile "$APPLE_NOTARY_PROFILE")
    elif [[ -n "${APPLE_API_KEY_P8_BASE64:-}" ]] && [[ -n "${APPLE_API_KEY_ID:-}" ]] && [[ -n "${APPLE_API_ISSUER_ID:-}" ]]; then
      umask 077
      NOTARY_KEY="${FALLBACK_SCRATCH}/notary-key.p8"
      printf '%s' "$APPLE_API_KEY_P8_BASE64" | base64 --decode > "$NOTARY_KEY"
      NOTARY_ARGS=(--key "$NOTARY_KEY" --key-id "$APPLE_API_KEY_ID" --issuer "$APPLE_API_ISSUER_ID")
    fi

    if (( ${#NOTARY_ARGS[@]} > 0 )); then
      echo "==> Submitting Spine.app for Apple notarization"
      NOTARY_ZIP="${FALLBACK_SCRATCH}/Spine-notary.zip"
      NOTARY_JSON="${FALLBACK_SCRATCH}/notary-result.json"
      ditto --noqtn -c -k --keepParent "$APP_DIR" "$NOTARY_ZIP"
      xcrun notarytool submit "$NOTARY_ZIP" "${NOTARY_ARGS[@]}" --wait --timeout 30m --output-format json | tee "$NOTARY_JSON"
      NOTARY_STATUS="$(plutil -extract status raw -o - "$NOTARY_JSON" 2>/dev/null || true)"
      if [[ "$NOTARY_STATUS" != "Accepted" ]]; then
        echo "ERROR: Apple notarization failed (status=${NOTARY_STATUS})" >&2
        exit 1
      fi
      echo "==> Stapling notarization ticket to ${APP_DIR}"
      xcrun stapler staple "$APP_DIR"
      xcrun stapler validate "$APP_DIR"
    fi
  fi
fi

echo "==> Packaged ${APP_DIR}"
