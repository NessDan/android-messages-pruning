#!/bin/sh
set -eu

REPO="NessDan/android-messages-pruning"
NO_LAUNCH=0
FROM_SOURCE=0
VERSION=""

while [ $# -gt 0 ]; do
    case "$1" in
        --no-launch)
            NO_LAUNCH=1
            shift
            ;;
        --from-source)
            FROM_SOURCE=1
            shift
            ;;
        --version)
            if [ $# -lt 2 ]; then
                echo "Error: --version requires a value (e.g. v0.2.0)" >&2
                exit 1
            fi
            VERSION="$2"
            shift 2
            ;;
        --version=*)
            VERSION="${1#--version=}"
            shift
            ;;
        -h|--help)
            cat <<'EOF'
Install msgprune for macOS or Linux.

Options:
  --version <tag>  Install a specific release tag (default: latest)
  --from-source    Build and install from a local git checkout (requires Go)
  --no-launch      Install without launching msgprune afterwards
  -h, --help       Show this help
EOF
            exit 0
            ;;
        *)
            echo "Unknown option: $1" >&2
            exit 1
            ;;
    esac
done

fail() {
    echo "Error: $*" >&2
    exit 1
}

auth_token() {
    if [ -n "${GH_TOKEN:-}" ]; then
        printf '%s' "$GH_TOKEN"
    elif [ -n "${GITHUB_TOKEN:-}" ]; then
        printf '%s' "$GITHUB_TOKEN"
    fi
}

download() {
    url="$1"
    dest="$2"
    accept="${3:-}"
    token="$(auth_token)"
    if command -v curl >/dev/null 2>&1; then
        if [ -n "$token" ] && [ -n "$accept" ]; then
            curl -fsSL -H "User-Agent: msgprune-installer" -H "Authorization: Bearer $token" -H "Accept: $accept" "$url" -o "$dest"
        elif [ -n "$token" ]; then
            curl -fsSL -H "User-Agent: msgprune-installer" -H "Authorization: Bearer $token" "$url" -o "$dest"
        else
            curl -fsSL -H "User-Agent: msgprune-installer" "$url" -o "$dest"
        fi
    elif command -v wget >/dev/null 2>&1; then
        if [ -n "$token" ] && [ -n "$accept" ]; then
            wget -qO "$dest" --header="User-Agent: msgprune-installer" --header="Authorization: Bearer $token" --header="Accept: $accept" "$url"
        elif [ -n "$token" ]; then
            wget -qO "$dest" --header="User-Agent: msgprune-installer" --header="Authorization: Bearer $token" "$url"
        else
            wget -qO "$dest" --header="User-Agent: msgprune-installer" "$url"
        fi
    else
        fail "curl or wget is required to download msgprune."
    fi
}

fetch_text() {
    url="$1"
    token="$(auth_token)"
    if command -v curl >/dev/null 2>&1; then
        if [ -n "$token" ]; then
            curl -fsSL -H "User-Agent: msgprune-installer" -H "Authorization: Bearer $token" -H "Accept: application/vnd.github+json" "$url"
        else
            curl -fsSL -H "User-Agent: msgprune-installer" -H "Accept: application/vnd.github+json" "$url"
        fi
    elif command -v wget >/dev/null 2>&1; then
        if [ -n "$token" ]; then
            wget -qO- --header="User-Agent: msgprune-installer" --header="Authorization: Bearer $token" --header="Accept: application/vnd.github+json" "$url"
        else
            wget -qO- --header="User-Agent: msgprune-installer" --header="Accept: application/vnd.github+json" "$url"
        fi
    else
        fail "curl or wget is required to download msgprune."
    fi
}

sha256_file() {
    file="$1"
    if command -v sha256sum >/dev/null 2>&1; then
        sha256sum "$file" | awk '{print $1}'
    elif command -v shasum >/dev/null 2>&1; then
        shasum -a 256 "$file" | awk '{print $1}'
    else
        fail "sha256sum or shasum is required to verify the download."
    fi
}

detect_os() {
    raw_os="$(uname -s)"
    case "$raw_os" in
        Darwin) echo "darwin" ;;
        Linux)  echo "linux" ;;
        *)      fail "Unsupported operating system: $raw_os (use install.ps1 on Windows)." ;;
    esac
}

detect_arch() {
    raw_arch="$(uname -m)"
    case "$raw_arch" in
        x86_64|amd64)   echo "amd64" ;;
        arm64|aarch64)  echo "arm64" ;;
        *)              fail "Unsupported CPU architecture: $raw_arch (msgprune builds for amd64 and arm64)." ;;
    esac
}

normalize_tag() {
    case "$1" in
        v*) echo "$1" ;;
        *)  echo "v$1" ;;
    esac
}

find_local_source_root() {
    script_dir=""
    case "$0" in
        */*)
            script_dir="$(CDPATH='' cd -- "$(dirname -- "$0")/.." 2>/dev/null && pwd || true)"
            ;;
    esac
    for candidate in "$script_dir" "$PWD"; do
        if [ -n "$candidate" ] && [ -f "$candidate/go.mod" ] && [ -f "$candidate/cmd/msgprune/main.go" ]; then
            if head -n 1 "$candidate/go.mod" | grep -q "android-messages-pruning"; then
                echo "$candidate"
                return 0
            fi
        fi
    done
    return 1
}

find_go_bin() {
    if command -v go >/dev/null 2>&1; then
        command -v go
        return 0
    fi
    for candidate in /usr/local/go/bin/go "$HOME"/sdk/go*/go/bin/go "$HOME"/sdk/go*/bin/go; do
        if [ -x "$candidate" ]; then
            echo "$candidate"
            return 0
        fi
    done
    return 1
}

verify_checksum() {
    sums_file="$1"
    asset_name="$2"
    archive_path="$3"

    expected="$(awk -v target="$asset_name" '{
        file = $2
        sub(/^\*/, "", file)
        if (file == target) {
            print tolower($1)
            exit
        }
    }' "$sums_file")"

    if [ -z "$expected" ]; then
        fail "Checksum for $asset_name was not found in SHA256SUMS.txt."
    fi

    actual="$(sha256_file "$archive_path" | tr '[:upper:]' '[:lower:]')"
    if [ "$actual" != "$expected" ]; then
        fail "SHA-256 mismatch for $asset_name: expected $expected, got $actual."
    fi
}

install_macos_app_from_bin() {
    bin_src="$1"
    ver_label="$2"
    ver_short="$3"

    APP_PARENT="$HOME/Applications"
    APP_DIR="$APP_PARENT/msgprune.app"
    STAGE_APP="$TMPDIR_WORK/msgprune.app"
    mkdir -p "$APP_PARENT" "$STAGE_APP/Contents/MacOS" "$STAGE_APP/Contents/Resources"
    cp "$bin_src" "$STAGE_APP/Contents/MacOS/msgprune"
    chmod 0755 "$STAGE_APP/Contents/MacOS/msgprune"
    cat >"$STAGE_APP/Contents/Info.plist" <<EOF
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>CFBundleDevelopmentRegion</key>
  <string>en</string>
  <key>CFBundleDisplayName</key>
  <string>msgprune</string>
  <key>CFBundleExecutable</key>
  <string>msgprune</string>
  <key>CFBundleIdentifier</key>
  <string>dev.nessdan.msgprune</string>
  <key>CFBundleInfoDictionaryVersion</key>
  <string>6.0</string>
  <key>CFBundleName</key>
  <string>msgprune</string>
  <key>CFBundlePackageType</key>
  <string>APPL</string>
  <key>CFBundleShortVersionString</key>
  <string>${ver_short}</string>
  <key>CFBundleVersion</key>
  <string>${ver_short}</string>
  <key>LSMinimumSystemVersion</key>
  <string>12.0</string>
  <key>LSUIElement</key>
  <true/>
  <key>NSHighResolutionCapable</key>
  <true/>
</dict>
</plist>
EOF
    rm -rf "$APP_DIR"
    mv "$STAGE_APP" "$APP_DIR"
    if command -v xattr >/dev/null 2>&1; then
        xattr -dr com.apple.quarantine "$APP_DIR" 2>/dev/null || true
    fi
    ln -sf "$APP_DIR/Contents/MacOS/msgprune" "$BIN_DIR/msgprune"

    echo ""
    echo "Installed msgprune $ver_label to $APP_DIR"
    echo "Symlinked CLI at $BIN_DIR/msgprune"

    if [ "$NO_LAUNCH" -eq 0 ]; then
        echo "Opening msgprune.app..."
        open "$APP_DIR"
    fi
}

install_linux_from_bin() {
    bin_src="$1"
    ver_label="$2"

    BIN_PATH="$BIN_DIR/msgprune"
    cp "$bin_src" "$BIN_PATH"
    chmod 0755 "$BIN_PATH"

    DESKTOP_DIR="$HOME/.local/share/applications"
    DESKTOP_FILE="$DESKTOP_DIR/msgprune.desktop"
    mkdir -p "$DESKTOP_DIR"
    cat >"$DESKTOP_FILE" <<EOF
[Desktop Entry]
Type=Application
Name=msgprune
Comment=Free up space in Google Messages
Exec=$BIN_PATH
Terminal=false
Categories=Utility;
StartupNotify=false
EOF
    chmod 0644 "$DESKTOP_FILE"

    echo ""
    echo "Installed msgprune $ver_label to $BIN_PATH"
    echo "Installed launcher at $DESKTOP_FILE"

    if [ "$NO_LAUNCH" -eq 0 ]; then
        echo "Launching msgprune..."
        nohup "$BIN_PATH" >/dev/null 2>&1 </dev/null &
    fi
}

build_and_install_from_source() {
    src_root="$1"
    go_bin="$2"
    built_bin="$TMPDIR_WORK/msgprune"

    echo "Building msgprune from local source ($src_root)..."
    (cd "$src_root" && CGO_ENABLED=0 "$go_bin" build -trimpath -ldflags "-s -w" -o "$built_bin" ./cmd/msgprune)
    [ -s "$built_bin" ] || fail "Local build did not produce a valid msgprune binary."

    ver_short="0.2.0"
    ver_out="$("$built_bin" version 2>/dev/null || true)"
    case "$ver_out" in
        "msgprune "*) ver_short="${ver_out#msgprune }" ;;
    esac
    ver_label="${ver_short} (local build)"

    if [ "$OS" = "darwin" ]; then
        install_macos_app_from_bin "$built_bin" "$ver_label" "$ver_short"
    else
        install_linux_from_bin "$built_bin" "$ver_label"
    fi
}

try_download_release() {
    tag=""
    used_gh=0

    if [ -n "$VERSION" ]; then
        tag="$(normalize_tag "$VERSION")"
    else
        api_url="https://api.github.com/repos/$REPO/releases/latest"
        json="$(fetch_text "$api_url" 2>/dev/null || true)"
        tag="$(printf '%s\n' "$json" | sed -n 's/.*"tag_name"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' | head -n 1)"
    fi

    if [ -n "$tag" ]; then
        if [ "$OS" = "darwin" ]; then
            ASSET="msgprune-${tag}-darwin-${ARCH}-app.zip"
        else
            ASSET="msgprune-${tag}-linux-${ARCH}.tar.gz"
        fi
        BASE_URL="https://github.com/$REPO/releases/download/$tag"
        ARCHIVE_PATH="$TMPDIR_WORK/$ASSET"
        SUMS_PATH="$TMPDIR_WORK/SHA256SUMS.txt"

        echo "Downloading msgprune $tag ($OS/$ARCH)..."
        if download "$BASE_URL/$ASSET" "$ARCHIVE_PATH" 2>/dev/null && download "$BASE_URL/SHA256SUMS.txt" "$SUMS_PATH" 2>/dev/null; then
            TAG="$tag"
            return 0
        fi
        rm -f "$ARCHIVE_PATH" "$SUMS_PATH"
    fi

    if command -v gh >/dev/null 2>&1; then
        if [ -n "$VERSION" ]; then
            gh_tag="$(normalize_tag "$VERSION")"
            gh_tag="$(gh release view "$gh_tag" --repo "$REPO" --json tagName --jq .tagName 2>/dev/null || true)"
        else
            gh_tag="$(gh release view --repo "$REPO" --json tagName --jq .tagName 2>/dev/null || true)"
        fi
        if [ -n "$gh_tag" ]; then
            if [ "$OS" = "darwin" ]; then
                ASSET="msgprune-${gh_tag}-darwin-${ARCH}-app.zip"
            else
                ASSET="msgprune-${gh_tag}-linux-${ARCH}.tar.gz"
            fi
            ARCHIVE_PATH="$TMPDIR_WORK/$ASSET"
            SUMS_PATH="$TMPDIR_WORK/SHA256SUMS.txt"
            echo "Downloading msgprune $gh_tag ($OS/$ARCH) via GitHub CLI..."
            if gh release download "$gh_tag" --repo "$REPO" --dir "$TMPDIR_WORK" --pattern "$ASSET" --pattern "SHA256SUMS.txt" --clobber >/dev/null 2>&1; then
                if [ -f "$ARCHIVE_PATH" ] && [ -f "$SUMS_PATH" ]; then
                    TAG="$gh_tag"
                    used_gh=1
                    return 0
                fi
            fi
        fi
    fi

    return 1
}

OS="$(detect_os)"
ARCH="$(detect_arch)"

TMPDIR_WORK="$(mktemp -d "${TMPDIR:-/tmp}/msgprune-install.XXXXXX")"
trap 'rm -rf "$TMPDIR_WORK"' EXIT INT TERM

BIN_DIR="$HOME/.local/bin"
mkdir -p "$BIN_DIR"

if [ "$FROM_SOURCE" -eq 1 ]; then
    SRC_ROOT="$(find_local_source_root || true)"
    [ -n "$SRC_ROOT" ] || fail "Could not find a local msgprune source checkout (go.mod + cmd/msgprune/main.go)."
    GO_BIN="$(find_go_bin || true)"
    [ -n "$GO_BIN" ] || fail "Go is required for --from-source, but go was not found on PATH."
    build_and_install_from_source "$SRC_ROOT" "$GO_BIN"
elif try_download_release; then
    echo "Verifying SHA-256 checksum..."
    verify_checksum "$SUMS_PATH" "$ASSET" "$ARCHIVE_PATH"

    if [ "$OS" = "darwin" ]; then
        command -v unzip >/dev/null 2>&1 || fail "unzip is required to extract $ASSET."
        APP_PARENT="$HOME/Applications"
        APP_DIR="$APP_PARENT/msgprune.app"
        EXTRACT_DIR="$TMPDIR_WORK/extract"
        mkdir -p "$APP_PARENT" "$EXTRACT_DIR"

        unzip -q "$ARCHIVE_PATH" -d "$EXTRACT_DIR"
        if [ ! -d "$EXTRACT_DIR/msgprune.app" ]; then
            fail "msgprune.app was not found inside $ASSET."
        fi

        rm -rf "$APP_DIR"
        mv "$EXTRACT_DIR/msgprune.app" "$APP_DIR"
        chmod 0755 "$APP_DIR/Contents/MacOS/msgprune"
        if command -v xattr >/dev/null 2>&1; then
            xattr -dr com.apple.quarantine "$APP_DIR" 2>/dev/null || true
        fi

        ln -sf "$APP_DIR/Contents/MacOS/msgprune" "$BIN_DIR/msgprune"

        echo ""
        echo "Installed msgprune $TAG to $APP_DIR"
        echo "Symlinked CLI at $BIN_DIR/msgprune"

        if [ "$NO_LAUNCH" -eq 0 ]; then
            echo "Opening msgprune.app..."
            open "$APP_DIR"
        fi
    else
        EXTRACT_DIR="$TMPDIR_WORK/extract"
        mkdir -p "$EXTRACT_DIR"
        tar -xzf "$ARCHIVE_PATH" -C "$EXTRACT_DIR"

        FOUND_BIN="$(find "$EXTRACT_DIR" -type f -name msgprune | head -n 1)"
        if [ -z "$FOUND_BIN" ]; then
            fail "msgprune binary was not found inside $ASSET."
        fi

        install_linux_from_bin "$FOUND_BIN" "$TAG"
    fi
else
    SRC_ROOT="$(find_local_source_root || true)"
    GO_BIN="$(find_go_bin || true)"
    if [ -z "$VERSION" ] && [ -n "$SRC_ROOT" ] && [ -n "$GO_BIN" ]; then
        echo "No published GitHub release reachable for $REPO yet - building from local source..."
        build_and_install_from_source "$SRC_ROOT" "$GO_BIN"
    else
        fail "No published GitHub release was found for $REPO (https://github.com/$REPO/releases). Either no v* release tag has finished building on GitHub yet, or the repository is private (sign in with 'gh auth login' or set GH_TOKEN, or run ./scripts/install.sh --from-source inside a local checkout with Go installed)."
    fi
fi

case ":${PATH:-}:" in
    *":$BIN_DIR:"*) ;;
    *)
        echo ""
        echo "Note: add $BIN_DIR to your PATH to run 'msgprune' from a terminal:"
        echo "  export PATH=\"\$HOME/.local/bin:\$PATH\""
        ;;
esac
