#!/bin/sh
set -eu

REPO="NessDan/android-messages-pruning"
NO_LAUNCH=0
VERSION=""

while [ $# -gt 0 ]; do
    case "$1" in
        --no-launch)
            NO_LAUNCH=1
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

download() {
    url="$1"
    dest="$2"
    if command -v curl >/dev/null 2>&1; then
        curl -fsSL -H "User-Agent: msgprune-installer" "$url" -o "$dest"
    elif command -v wget >/dev/null 2>&1; then
        wget -qO "$dest" --header="User-Agent: msgprune-installer" "$url"
    else
        fail "curl or wget is required to download msgprune."
    fi
}

fetch_text() {
    url="$1"
    if command -v curl >/dev/null 2>&1; then
        curl -fsSL -H "User-Agent: msgprune-installer" "$url"
    elif command -v wget >/dev/null 2>&1; then
        wget -qO- --header="User-Agent: msgprune-installer" "$url"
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

resolve_tag() {
    if [ -n "$VERSION" ]; then
        case "$VERSION" in
            v*) echo "$VERSION" ;;
            *)  echo "v$VERSION" ;;
        esac
        return
    fi
    api_url="https://api.github.com/repos/$REPO/releases/latest"
    tag="$(fetch_text "$api_url" | sed -n 's/.*"tag_name"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' | head -n 1)"
    if [ -z "$tag" ]; then
        fail "Could not determine the latest msgprune release from $api_url."
    fi
    echo "$tag"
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

OS="$(detect_os)"
ARCH="$(detect_arch)"
TAG="$(resolve_tag)"

TMPDIR_WORK="$(mktemp -d "${TMPDIR:-/tmp}/msgprune-install.XXXXXX")"
trap 'rm -rf "$TMPDIR_WORK"' EXIT INT TERM

BASE_URL="https://github.com/$REPO/releases/download/$TAG"
SUMS_PATH="$TMPDIR_WORK/SHA256SUMS.txt"

if [ "$OS" = "darwin" ]; then
    ASSET="msgprune-${TAG}-darwin-${ARCH}-app.zip"
else
    ASSET="msgprune-${TAG}-linux-${ARCH}.tar.gz"
fi

ARCHIVE_PATH="$TMPDIR_WORK/$ASSET"

echo "Downloading msgprune $TAG ($OS/$ARCH)..."
download "$BASE_URL/$ASSET" "$ARCHIVE_PATH"
download "$BASE_URL/SHA256SUMS.txt" "$SUMS_PATH"

echo "Verifying SHA-256 checksum..."
verify_checksum "$SUMS_PATH" "$ASSET" "$ARCHIVE_PATH"

BIN_DIR="$HOME/.local/bin"
mkdir -p "$BIN_DIR"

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

    BIN_PATH="$BIN_DIR/msgprune"
    cp "$FOUND_BIN" "$BIN_PATH"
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
    echo "Installed msgprune $TAG to $BIN_PATH"
    echo "Installed launcher at $DESKTOP_FILE"

    if [ "$NO_LAUNCH" -eq 0 ]; then
        echo "Launching msgprune..."
        nohup "$BIN_PATH" >/dev/null 2>&1 </dev/null &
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
