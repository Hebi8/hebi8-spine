#!/bin/sh
set -eu

fail() {
    printf 'h8s install failed: %s\n' "$*" >&2
    exit 1
}

download() {
    case "$1" in
        http://127.0.0.1:*|http://localhost:*) protocols='=http,https' ;;
        *) protocols='=https' ;;
    esac
    curl -q -fsSL --proto "$protocols" --proto-redir "$protocols" "$1" -o "$2"
}

install_h8s() {
    case "$(uname -s)" in
        Linux) os=linux ;;
        Darwin) os=darwin ;;
        *) fail "unsupported operating system" ;;
    esac
    case "$(uname -m)" in
        x86_64|amd64) arch=amd64 ;;
        arm64|aarch64) arch=arm64 ;;
        *) fail "unsupported architecture" ;;
    esac

    repo=${H8S_REPO:-Hebi8/hebi8-spine}
    api=${H8S_API_BASE:-https://api.github.com}
    base=${H8S_RELEASE_BASE:-https://github.com/${repo}/releases/download}
    dest=${H8S_INSTALL_DIR:-"$HOME/.local/bin"}
    temp=$(mktemp -d "${TMPDIR:-/tmp}/h8s-install.XXXXXXXX")
    staged=
    trap 'rm -rf "$temp"; if [ -n "$staged" ]; then rm -f "$staged"; fi' EXIT
    trap 'exit 1' HUP INT TERM

    tag=${H8S_VERSION:-}
    if [ -z "$tag" ]; then
        download "${api%/}/repos/$repo/releases/latest" "$temp/release"
        tag=$(tr ',' '\n' < "$temp/release" |
            sed -n 's/.*"tag_name"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' | head -n 1)
    fi
    tag="v${tag#v}"
    case "$tag" in *[!0-9A-Za-z.-]*) fail "invalid release tag" ;; esac
    printf '%s\n' "$tag" | LC_ALL=C grep -Eq '^v[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?$' || fail "invalid release tag"

    archive="h8s_${tag}_${os}_${arch}.tar.gz"
    download "${base%/}/$tag/checksums.txt" "$temp/checksums"
    expected=$(tr -d '\r' < "$temp/checksums" |
        awk -v name="$archive" '$2 == name || $2 == "*"name {print tolower($1); exit}')
    printf '%s\n' "$expected" | LC_ALL=C grep -Eq '^[0-9a-f]{64}$' ||
        fail "missing valid SHA-256 entry for $archive in checksums.txt"

    if command -v sha256sum >/dev/null 2>&1; then
        set -- sha256sum
    elif command -v shasum >/dev/null 2>&1; then
        set -- shasum -a 256
    else
        fail "sha256sum or shasum is required"
    fi
    download "${base%/}/$tag/$archive" "$temp/archive"
    digest=$("$@" "$temp/archive")
    [ "${digest%% *}" = "$expected" ] || fail "SHA-256 mismatch for $archive"

    mkdir -p "$dest"
    staged=$(mktemp "$dest/.h8s.XXXXXXXX")
    tar -xOzf "$temp/archive" h8s > "$staged"
    [ -s "$staged" ] || fail "empty binary"
    chmod 0755 "$staged"
    if [ "$os" = darwin ] && ! codesign --verify "$staged" 2>/dev/null; then
        codesign -s - -f --identifier io.github.hebi8.h8s "$staged"
        codesign --verify "$staged"
    fi
    mv -f "$staged" "$dest/h8s"
    staged=
    case ":$PATH:" in
        *":$dest:"*) ;;
        *) printf 'Add %s to PATH.\n' "$dest" ;;
    esac
    printf '%s\n' 'Run h8s init --preset explorer or browse h8s init --list-presets.' \
        'Run h8s setup to connect detected coding CLIs.'
}

install_h8s
