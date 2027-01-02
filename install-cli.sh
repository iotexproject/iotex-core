#!/bin/sh

# This install script is intended to download and install the latest available
# release of the ioctl CLI tool.
#
# It attempts to identify the current platform and an error will be thrown if
# the platform is not supported.
#
# Environment variables:
# - INSTALL_DIRECTORY (optional): defaults to /usr/local/bin
# - CLI_RELEASE_TAG (optional): defaults to fetching the latest release
# - EXPECTED_SHA256 (optional): expected SHA-256 hex digest for the downloaded binary
# - VERIFY_SIGNATURE_URL (optional): HTTPS URL of a detached GPG signature (.asc/.sig)
#
# You can install using this script:
# $ curl -fsSL https://raw.githubusercontent.com/iotexproject/iotex-core/master/install-cli.sh | sh

set -eu

RELEASES_URL="https://github.com/iotexproject/iotex-core/releases"
S3URL="https://s3-ap-southeast-1.amazonaws.com/ioctl"
INSTALL_DIRECTORY="${INSTALL_DIRECTORY:-/usr/local/bin}"
CHANNEL="${1:-}"
CLI_RELEASE_TAG="${CLI_RELEASE_TAG:-}"
EXPECTED_SHA256="${EXPECTED_SHA256:-}"
VERIFY_SIGNATURE_URL="${VERIFY_SIGNATURE_URL:-}"

DOWNLOAD_FILE=""
SIG_FILE=""
cleanup() {
    if [ -n "${DOWNLOAD_FILE:-}" ]; then
        rm -f "$DOWNLOAD_FILE" || true
    fi
    if [ -n "${SIG_FILE:-}" ]; then
        rm -f "$SIG_FILE" || true
    fi
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

requireHTTPS() {
    case "$1" in
        https://*) ;;
        *)
            echo "Refusing non-HTTPS URL: $1" >&2
            exit 1
            ;;
    esac
}

fetchJSON() {
    url="$1"
    requireHTTPS "$url"

    echo "Fetching $url.." >&2
    if command -v curl >/dev/null 2>&1; then
        curl -fsSL -H 'Accept: application/json' "$url"
    elif command -v wget >/dev/null 2>&1; then
        wget -q --header='Accept: application/json' -O - "$url"
    else
        echo "Neither curl nor wget was available to perform http requests." >&2
        exit 1
    fi
}

extractTagName() {
    json="$1"
    if command -v jq >/dev/null 2>&1; then
        printf '%s' "$json" | jq -r '.tag_name // empty'
    else
        printf '%s' "$json" | tr -d '\n' | sed -n 's/.*"tag_name"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p'
    fi
}

validateTag() {
    tag="$1"
    case "$tag" in
        ""|.|..|-*|*..*|*[!A-Za-z0-9._+-]*)
            echo "Invalid or empty release tag: $tag" >&2
            exit 1
            ;;
        *) ;;
    esac
}

downloadFile() {
    url="$1"
    destination="$2"
    requireHTTPS "$url"

    echo "Fetching $url.."
    if command -v curl >/dev/null 2>&1; then
        curl -fsSL "$url" -o "$destination"
    elif command -v wget >/dev/null 2>&1; then
        wget -q -O "$destination" "$url"
    else
        echo "Neither curl nor wget was available to perform http requests." >&2
        exit 1
    fi

    if [ ! -s "$destination" ]; then
        echo "Downloaded file is empty: $url" >&2
        exit 1
    fi
}

computeSHA256() {
    file="$1"
    if command -v sha256sum >/dev/null 2>&1; then
        sha256sum "$file" | awk '{print $1}'
    elif command -v shasum >/dev/null 2>&1; then
        shasum -a 256 "$file" | awk '{print $1}'
    else
        return 1
    fi
}

verifyDownload() {
    file="$1"
    actual=""
    if actual=$(computeSHA256 "$file"); then
        echo "SHA-256: $actual"
    elif [ -n "$EXPECTED_SHA256" ]; then
        echo "EXPECTED_SHA256 is set, but neither sha256sum nor shasum is available." >&2
        exit 1
    fi

    if [ -n "$EXPECTED_SHA256" ]; then
        expected_lower=$(printf '%s' "$EXPECTED_SHA256" | tr '[:upper:]' '[:lower:]')
        actual_lower=$(printf '%s' "$actual" | tr '[:upper:]' '[:lower:]')
        if [ "$actual_lower" != "$expected_lower" ]; then
            echo "SHA-256 mismatch: expected $expected_lower, got $actual_lower" >&2
            exit 1
        fi
        echo "SHA-256 checksum verified."
    fi

    if [ -n "$VERIFY_SIGNATURE_URL" ]; then
        if ! command -v gpg >/dev/null 2>&1; then
            echo "VERIFY_SIGNATURE_URL is set, but gpg is not available." >&2
            exit 1
        fi
        SIG_FILE=$(mktemp)
        downloadFile "$VERIFY_SIGNATURE_URL" "$SIG_FILE"
        gpg --verify "$SIG_FILE" "$file"
    fi
}

initArch() {
    ARCH=$(uname -m)
    case "$ARCH" in
        amd64|x86_64) ARCH="amd64";;
        i386) ARCH="386";;
        ppc64) ARCH="ppc64";;
        ppc64le) ARCH="ppc64le";;
        s390x) ARCH="s390x";;
        armv6*|armv7*) ARCH="arm";;
        aarch64|arm64) ARCH="arm64";;
        *) echo "Architecture ${ARCH} is not supported by this installation script" >&2; exit 1;;
    esac
    echo "ARCH = $ARCH"
}

initOS() {
    OS=$(uname | tr '[:upper:]' '[:lower:]')
    case "$OS" in
        darwin) OS='darwin';;
        linux) OS='linux';;
        freebsd) OS='freebsd';;
        mingw*|msys*|cygwin*) OS='windows';;
        *) echo "OS ${OS} is not supported by this installation script" >&2; exit 1;;
    esac
    echo "OS = $OS"
}

# identify platform based on uname output
initArch
initOS

# assemble expected release artifact name
if [ "${OS}" != "linux" ] && { [ "${ARCH}" = "ppc64" ] || [ "${ARCH}" = "ppc64le" ]; }; then
    # ppc64 and ppc64le are only supported on Linux.
    echo "${OS}-${ARCH} is not supported by this installation script" >&2
    exit 1
fi
BINARY="ioctl-${OS}-${ARCH}"

if [ "${OS}" = "darwin" ]; then
    if command -v brew >/dev/null 2>&1; then
        if [ "$CHANNEL" = "unstable" ]; then
            if command -v ioctl-unstable >/dev/null 2>&1; then
                brew reinstall ioctl-unstable
            else
                brew tap iotexproject/ioctl-unstable && brew install iotexproject/ioctl-unstable/ioctl-unstable
            fi
            echo "Command-line tools is installed to $(command -v ioctl-unstable)"
        else
            if command -v ioctl >/dev/null 2>&1; then
                brew update && brew reinstall ioctl
            else
                brew update && brew install ioctl
            fi
            echo "Command-line tools is installed to $(command -v ioctl)"
        fi
        exit 0
    else
        echo "No command 'brew' is available to perform install." >&2
        exit 1
    fi
fi

# add .exe if on windows
if [ "$OS" = "windows" ]; then
    BINARY="$BINARY.exe"
fi

if [ "$CHANNEL" = "unstable" ]; then
    BINARY_URL="$S3URL/$BINARY"
else
    if [ -z "$CLI_RELEASE_TAG" ]; then
        LATEST_RELEASE=$(fetchJSON "$RELEASES_URL/latest")
        CLI_RELEASE_TAG=$(extractTagName "$LATEST_RELEASE")
    fi
    validateTag "$CLI_RELEASE_TAG"
    # fetch the real release data to make sure it exists before we attempt a download
    fetchJSON "$RELEASES_URL/tag/$CLI_RELEASE_TAG" >/dev/null
    BINARY_URL="$RELEASES_URL/download/$CLI_RELEASE_TAG/$BINARY"
fi

DOWNLOAD_FILE=$(mktemp)

downloadFile "$BINARY_URL" "$DOWNLOAD_FILE"
verifyDownload "$DOWNLOAD_FILE"

echo "Setting executable permissions."
chmod +x "$DOWNLOAD_FILE"

INSTALL_NAME="ioctl"

if [ "$OS" = "windows" ]; then
    INSTALL_NAME="$INSTALL_NAME.exe"
    echo "Moving executable to $HOME/$INSTALL_NAME"
    mv "$DOWNLOAD_FILE" "$HOME/$INSTALL_NAME"
else
    echo "Moving executable to $INSTALL_DIRECTORY/$INSTALL_NAME"
    sudo mv "$DOWNLOAD_FILE" "$INSTALL_DIRECTORY/$INSTALL_NAME"
fi
DOWNLOAD_FILE=""
