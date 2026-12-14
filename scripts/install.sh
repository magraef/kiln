#!/bin/sh
set -eu

REPO="magraef/kiln"
BINARY="kiln"
VERSION="${VERSION:-}"
INSTALL_DIR="${INSTALL_DIR:-}"

usage() {
	cat <<EOF
Install ${BINARY} from GitHub Releases (Linux & macOS, amd64 & arm64).

Usage:
  curl -fsSL https://raw.githubusercontent.com/${REPO}/main/scripts/install.sh | sh
  curl -fsSL https://raw.githubusercontent.com/${REPO}/main/scripts/install.sh | sh -s -- [-v <version>] [-b <dir>]

Options:
  -v <version>   Release version to install (e.g. v0.1.0 or 0.1.0; default: latest)
  -b <dir>       Install directory (default: /usr/local/bin if writable, else ~/.local/bin)
  -h             Show this help message

Environment variables:
  VERSION        Same as -v
  INSTALL_DIR    Same as -b
EOF
}

log() {
	printf '[kiln-install] %s\n' "$*"
}

fail() {
	printf '[kiln-install] error: %s\n' "$*" >&2
	exit 1
}

need_cmd() {
	command -v "$1" >/dev/null 2>&1 || fail "required command not found: $1"
}

while getopts "v:b:h" opt; do
	case "$opt" in
		v) VERSION="$OPTARG" ;;
		b) INSTALL_DIR="$OPTARG" ;;
		h) usage; exit 0 ;;
		*) usage >&2; exit 1 ;;
	esac
done

need_cmd curl
need_cmd tar
need_cmd uname

OS="$(uname -s | tr '[:upper:]' '[:lower:]')"
case "$OS" in
	linux|darwin) ;;
	*) fail "unsupported OS: $OS (supported: linux, darwin)" ;;
esac

ARCH_RAW="$(uname -m)"
case "$ARCH_RAW" in
	x86_64|amd64) ARCH="amd64" ;;
	arm64|aarch64) ARCH="arm64" ;;
	*) fail "unsupported architecture: $ARCH_RAW (supported: amd64, arm64)" ;;
esac

if [ -z "$VERSION" ]; then
	log "resolving latest release tag for ${REPO}..."
	LATEST_URL="$(curl -fsSL -o /dev/null -w '%{url_effective}' "https://github.com/${REPO}/releases/latest")" \
		|| fail "failed to resolve latest release from GitHub"
	TAG="${LATEST_URL##*/}"
	case "$TAG" in
		v*) ;;
		*) fail "could not determine latest release tag (got '${TAG}'); pass -v <tag> explicitly" ;;
	esac
else
	case "$VERSION" in
		v*) TAG="$VERSION" ;;
		*)  TAG="v${VERSION}" ;;
	esac
fi

VER_NO_V="${TAG#v}"
ARCHIVE="${BINARY}_${VER_NO_V}_${OS}_${ARCH}.tar.gz"
BASE_URL="https://github.com/${REPO}/releases/download/${TAG}"

TMP_DIR="$(mktemp -d)"
cleanup() {
	rm -rf "$TMP_DIR"
}
trap cleanup EXIT INT TERM

log "downloading ${ARCHIVE} (${TAG})..."
curl -fsSL "${BASE_URL}/${ARCHIVE}" -o "${TMP_DIR}/${ARCHIVE}" \
	|| fail "failed to download ${BASE_URL}/${ARCHIVE}"
curl -fsSL "${BASE_URL}/checksums.txt" -o "${TMP_DIR}/checksums.txt" \
	|| fail "failed to download ${BASE_URL}/checksums.txt"

EXPECTED_SHA="$(awk -v f="$ARCHIVE" '$2 == f { print $1 }' "${TMP_DIR}/checksums.txt")"
[ -n "$EXPECTED_SHA" ] || fail "checksum entry for ${ARCHIVE} not found in checksums.txt"

if command -v sha256sum >/dev/null 2>&1; then
	ACTUAL_SHA="$(sha256sum "${TMP_DIR}/${ARCHIVE}" | awk '{ print $1 }')"
elif command -v shasum >/dev/null 2>&1; then
	ACTUAL_SHA="$(shasum -a 256 "${TMP_DIR}/${ARCHIVE}" | awk '{ print $1 }')"
else
	fail "neither sha256sum nor shasum found to verify archive checksum"
fi

if [ "$ACTUAL_SHA" != "$EXPECTED_SHA" ]; then
	fail "SHA-256 checksum mismatch for ${ARCHIVE} (expected ${EXPECTED_SHA}, got ${ACTUAL_SHA})"
fi
log "verified SHA-256 checksum"

tar -xzf "${TMP_DIR}/${ARCHIVE}" -C "${TMP_DIR}"
[ -f "${TMP_DIR}/${BINARY}" ] || fail "binary '${BINARY}' not found inside ${ARCHIVE}"

if [ -z "$INSTALL_DIR" ]; then
	if [ -w "/usr/local/bin" ]; then
		INSTALL_DIR="/usr/local/bin"
	else
		INSTALL_DIR="${HOME}/.local/bin"
	fi
fi

mkdir -p "$INSTALL_DIR"
install -m 0755 "${TMP_DIR}/${BINARY}" "${INSTALL_DIR}/${BINARY}"

log "installed ${BINARY} ${TAG} to ${INSTALL_DIR}/${BINARY}"

case ":${PATH}:" in
	*":${INSTALL_DIR}:"*) ;;
	*)
		printf '\nAdd %s to your PATH to run %s:\n  export PATH="%s:$PATH"\n' \
			"$INSTALL_DIR" "$BINARY" "$INSTALL_DIR"
		;;
esac
