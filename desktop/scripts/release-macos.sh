#!/usr/bin/env bash
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "$0")/.." && pwd)"
REPO_ROOT="$(cd "${ROOT_DIR}/.." && pwd)"
cd "$ROOT_DIR"

usage() {
  echo "Usage: $0 <vX.Y.Z> [--dry-run] [--skip-notarize] [--no-publish]" >&2
  exit 1
}

if [[ $# -lt 1 ]]; then
  usage
fi

TAG="$1"
shift

DRY_RUN=0
NO_PUBLISH=0
SKIP_NOTARIZE="${SKIP_NOTARIZE:-0}"
while [[ $# -gt 0 ]]; do
  case "$1" in
    --dry-run) DRY_RUN=1 ;;
    --skip-notarize) SKIP_NOTARIZE=1 ;;
    --no-publish) NO_PUBLISH=1 ;;
    -h|--help) usage ;;
    *) echo "Unknown option: $1" >&2; usage ;;
  esac
  shift
done

SEMVER_RE='^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(-[0-9A-Za-z.-]+)?$'
if [[ ! "$TAG" =~ $SEMVER_RE ]]; then
  echo "ERROR: Invalid SemVer tag: $TAG (expected vX.Y.Z)" >&2
  exit 1
fi

if [[ "$DRY_RUN" != "1" ]] && [[ "${CODESIGN_IDENTITY:-}" == "-" ]]; then
  echo "ERROR: Refusing to build release without Developer ID signature (CODESIGN_IDENTITY=- requires --dry-run)" >&2
  exit 1
fi

GOARCH="${GOARCH:-arm64}"
OUT_DIR="${OUT_DIR:-dist/release-${TAG}}"
APP_ZIP="Spine-${TAG}-darwin-${GOARCH}.zip"
APP_DMG="Spine-${TAG}-darwin-${GOARCH}.dmg"

bash "${REPO_ROOT}/scripts/check-privacy.sh"

rm -rf "$OUT_DIR"
mkdir -p "$OUT_DIR"
ABS_OUT_DIR="$(cd "$OUT_DIR" && pwd -P)"

SCRATCH_DIR=""
cleanup_scratch() {
  if [[ -n "$SCRATCH_DIR" ]]; then
    chmod -R u+w "$SCRATCH_DIR" >/dev/null 2>&1 || true
    rm -rf "$SCRATCH_DIR" >/dev/null 2>&1 || true
  fi
}
trap cleanup_scratch EXIT

ensure_scratch() {
  if [[ -n "$SCRATCH_DIR" ]]; then
    return 0
  fi
  local base="${RUNNER_TEMP:-${TMPDIR:-/tmp}}"
  mkdir -p "$base"
  SCRATCH_DIR="$(cd "$(mktemp -d "${base%/}/spine-rel.XXXXXX")" && pwd -P)"
}

echo "==> Packaging Spine.app for ${TAG} (darwin/${GOARCH})"
VERSION="$TAG" GOARCH="$GOARCH" OUT_DIR="$ABS_OUT_DIR" SKIP_NOTARIZE="$SKIP_NOTARIZE" \
  bash "${ROOT_DIR}/scripts/package-macos-app.sh"

if [[ "$DRY_RUN" != "1" ]]; then
  echo "==> Verifying Apple Developer ID signature on Spine.app"
  DEV_ID_REQ='anchor apple generic and identifier "com.hebi8.spine-client" and certificate 1[field.1.2.840.113635.100.6.2.6] /* exists */ and certificate leaf[field.1.2.840.113635.100.6.1.13] /* exists */'
  codesign --verify --deep --strict -R="$DEV_ID_REQ" "${ABS_OUT_DIR}/Spine.app"
  CS_INFO="$(codesign -dvvv "${ABS_OUT_DIR}/Spine.app" 2>&1)"
  if ! grep -q '^Authority=Developer ID Application:' <<< "$CS_INFO"; then
    echo "ERROR: Refusing release without Apple Developer ID Application signature" >&2
    exit 1
  fi
  if grep -q '^TeamIdentifier=not set$' <<< "$CS_INFO" || ! grep -q '^TeamIdentifier=' <<< "$CS_INFO"; then
    echo "ERROR: Refusing release without valid Apple TeamIdentifier" >&2
    exit 1
  fi
  if [[ "$SKIP_NOTARIZE" != "1" ]]; then
    xcrun stapler validate "${ABS_OUT_DIR}/Spine.app"
  fi
fi

echo "==> Archiving ${APP_ZIP}"
ditto -c -k --keepParent "${ABS_OUT_DIR}/Spine.app" "${ABS_OUT_DIR}/${APP_ZIP}"

echo "==> Creating ${APP_DMG}"
DMG_STAGE="${ABS_OUT_DIR}/.dmg-stage"
rm -rf "$DMG_STAGE" "${ABS_OUT_DIR}/${APP_DMG}"
mkdir -p "$DMG_STAGE"
ditto "${ABS_OUT_DIR}/Spine.app" "${DMG_STAGE}/Spine.app"
ln -s /Applications "${DMG_STAGE}/Applications"
hdiutil create -volname "Spine" -srcfolder "$DMG_STAGE" -ov -format UDZO "${ABS_OUT_DIR}/${APP_DMG}" >/dev/null
rm -rf "$DMG_STAGE"

if [[ "$DRY_RUN" != "1" ]]; then
  echo "==> Signing ${APP_DMG} with Developer ID"
  ensure_scratch
  if [[ -n "${APPLE_CERTIFICATE_P12:-}" ]]; then
    : "${APPLE_CERTIFICATE_PASSWORD:?APPLE_CERTIFICATE_PASSWORD is required when APPLE_CERTIFICATE_P12 is set}"
    LOCK_FILE="${RUNNER_TEMP:-/tmp}/spine-codesign.lock"
    DMG_PATH="${ABS_OUT_DIR}/${APP_DMG}"
    export DMG_PATH SCRATCH_DIR APPLE_CERTIFICATE_P12 APPLE_CERTIFICATE_PASSWORD
    /usr/bin/lockf -k "$LOCK_FILE" bash -c '
      set -euo pipefail
      umask 077
      kc="${SCRATCH_DIR}/dmg-signing.keychain-db"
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
        rm -f "${SCRATCH_DIR}/cert.p12" >/dev/null 2>&1 || true
      }
      trap cleanup_kc EXIT

      kc_pass="$(openssl rand -hex 24)"
      security create-keychain -p "$kc_pass" "$kc"
      security unlock-keychain -p "$kc_pass" "$kc"
      printf "%s" "$APPLE_CERTIFICATE_P12" | base64 --decode > "${SCRATCH_DIR}/cert.p12"
      security import "${SCRATCH_DIR}/cert.p12" -k "$kc" -f pkcs12 -P "$APPLE_CERTIFICATE_PASSWORD" -T /usr/bin/codesign
      rm -f "${SCRATCH_DIR}/cert.p12"
      security set-key-partition-list -S apple-tool:,apple:,codesign: -s -k "$kc_pass" "$kc" >/dev/null
      if (( ${#orig_kcs[@]} > 0 )); then
        security list-keychains -d user -s "${orig_kcs[@]}" "$kc"
      else
        security list-keychains -d user -s "$kc"
      fi

      identity="$(security find-identity -v -p codesigning "$kc" | awk "/\"Developer ID Application: / {print \$2; exit}")"
      if [[ ! "$identity" =~ ^[[:xdigit:]]{40}$ ]]; then
        echo "ERROR: Expected valid Developer ID Application identity for DMG signing" >&2
        exit 1
      fi
      codesign --force --sign "$identity" --keychain "$kc" --timestamp "$DMG_PATH"
    '
  else
    DMG_SIGN_ID="${CODESIGN_IDENTITY:-}"
    if [[ -z "$DMG_SIGN_ID" ]]; then
      DMG_SIGN_ID="$(security find-identity -v -p codesigning 2>/dev/null | awk '/"Developer ID Application: / {print $2; exit}' || true)"
    fi
    if [[ -z "$DMG_SIGN_ID" ]]; then
      echo "ERROR: Could not find Developer ID Application identity for DMG signing" >&2
      exit 1
    fi
    codesign --force --sign "$DMG_SIGN_ID" --timestamp "${ABS_OUT_DIR}/${APP_DMG}"
  fi

  codesign --verify --verbose=2 "${ABS_OUT_DIR}/${APP_DMG}"
  DMG_CS_INFO="$(codesign -dvvv "${ABS_OUT_DIR}/${APP_DMG}" 2>&1)"
  if ! grep -q '^Authority=Developer ID Application:' <<< "$DMG_CS_INFO"; then
    echo "ERROR: Refusing release without Apple Developer ID signature on DMG" >&2
    exit 1
  fi

  if [[ "$SKIP_NOTARIZE" != "1" ]]; then
    NOTARY_ARGS=()
    if [[ -n "${APPLE_NOTARY_PROFILE:-}" ]]; then
      NOTARY_ARGS=(--keychain-profile "$APPLE_NOTARY_PROFILE")
    elif [[ -n "${APPLE_API_KEY_P8_BASE64:-}" ]] && [[ -n "${APPLE_API_KEY_ID:-}" ]] && [[ -n "${APPLE_API_ISSUER_ID:-}" ]]; then
      umask 077
      NOTARY_KEY="${SCRATCH_DIR}/notary-key.p8"
      printf '%s' "$APPLE_API_KEY_P8_BASE64" | base64 --decode > "$NOTARY_KEY"
      NOTARY_ARGS=(--key "$NOTARY_KEY" --key-id "$APPLE_API_KEY_ID" --issuer "$APPLE_API_ISSUER_ID")
    else
      echo "ERROR: Apple notarization credentials are required to notarize ${APP_DMG} (pass --skip-notarize to skip)" >&2
      exit 1
    fi

    echo "==> Submitting ${APP_DMG} for Apple notarization"
    NOTARY_JSON="${SCRATCH_DIR}/dmg-notary-result.json"
    xcrun notarytool submit "${ABS_OUT_DIR}/${APP_DMG}" "${NOTARY_ARGS[@]}" --wait --timeout 30m --output-format json | tee "$NOTARY_JSON"
    NOTARY_STATUS="$(plutil -extract status raw -o - "$NOTARY_JSON" 2>/dev/null || true)"
    if [[ "$NOTARY_STATUS" != "Accepted" ]]; then
      echo "ERROR: Apple notarization failed for ${APP_DMG} (status=${NOTARY_STATUS})" >&2
      exit 1
    fi
    echo "==> Stapling notarization ticket to ${APP_DMG}"
    xcrun stapler staple "${ABS_OUT_DIR}/${APP_DMG}"
    xcrun stapler validate "${ABS_OUT_DIR}/${APP_DMG}"
  fi
fi

echo "==> Generating checksums.txt"
(
  cd "$ABS_OUT_DIR"
  shasum -a 256 "$APP_DMG" "$APP_ZIP" > checksums.txt
  shasum -a 256 -c checksums.txt
)

if [[ "$DRY_RUN" == "1" ]] || [[ "$NO_PUBLISH" == "1" ]]; then
  echo "==> Release artifacts ready in ${ABS_OUT_DIR}:"
  ls -lh "${ABS_OUT_DIR}/${APP_DMG}" "${ABS_OUT_DIR}/${APP_ZIP}" "${ABS_OUT_DIR}/checksums.txt"
  cat "${ABS_OUT_DIR}/checksums.txt"
  exit 0
fi

REPO="${GITHUB_REPOSITORY:-Hebi8/hebi8-spine}"
echo "==> Publishing ${TAG} to ${REPO}"
if gh release view "$TAG" -R "$REPO" >/dev/null 2>&1; then
  gh release upload "$TAG" \
    "${ABS_OUT_DIR}/${APP_DMG}" \
    "${ABS_OUT_DIR}/${APP_ZIP}" \
    "${ABS_OUT_DIR}/checksums.txt" \
    --clobber -R "$REPO"
else
  ARGS=(--verify-tag --generate-notes)
  if [[ "$TAG" == *-* ]]; then
    ARGS+=(--prerelease)
  fi
  gh release create "$TAG" \
    "${ABS_OUT_DIR}/${APP_DMG}" \
    "${ABS_OUT_DIR}/${APP_ZIP}" \
    "${ABS_OUT_DIR}/checksums.txt" \
    "${ARGS[@]}" -R "$REPO"
fi
