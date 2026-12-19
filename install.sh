#!/bin/sh
set -eu

REPO="koshou9/treelane"
BIN_NAME="treelane"
VERSION="${TREELANE_VERSION:-}"
INSTALL_DIR="${TREELANE_INSTALL_DIR:-}"

say() {
	printf '%s\n' "$*"
}

err() {
	printf 'install.sh: %s\n' "$*" >&2
	exit 1
}

need_cmd() {
	command -v "$1" >/dev/null 2>&1 || err "required command not found: $1"
}

validate_version() {
	v="$1"
	NL='
'
	TAB=$(printf '\t')
	case "$v" in
		""|-*|*" "*|*"$TAB"*|*"$NL"*|*/*)
			err "invalid version '$v'"
			;;
	esac
	if ! printf '%s\n' "$v" | LC_ALL=C grep -Eq '^v?[0-9]+\.[0-9]+\.[0-9]+([.-][A-Za-z0-9.]+)?$'; then
		err "invalid version '$v' (expected e.g. v0.1.1)"
	fi
}

download() {
	url="$1"
	out="$2"
	if command -v curl >/dev/null 2>&1; then
		curl -fsSL --retry 3 --connect-timeout 15 --max-time 300 -o "$out" "$url"
	elif command -v wget >/dev/null 2>&1; then
		wget -qO "$out" "$url"
	else
		err "neither curl nor wget is installed"
	fi
}

resolve_latest_version() {
	# Follow /releases/latest redirect first to avoid unauthenticated API rate limits.
	if command -v curl >/dev/null 2>&1; then
		latest_url=$(curl -fsSL --connect-timeout 15 --max-time 30 -o /dev/null -w '%{url_effective}' "https://github.com/${REPO}/releases/latest" 2>/dev/null || true)
		case "$latest_url" in
			*/releases/tag/*)
				printf '%s\n' "${latest_url##*/releases/tag/}"
				return 0
				;;
		esac
	fi

	api_tmp="${TMP_DIR}/latest.json"
	if download "https://api.github.com/repos/${REPO}/releases/latest" "$api_tmp"; then
		tag=$(sed -n 's/.*"tag_name"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' "$api_tmp" | head -n 1)
		if [ -n "$tag" ]; then
			printf '%s\n' "$tag"
			return 0
		fi
	fi

	err "failed to determine latest release tag from GitHub; set TREELANE_VERSION=v0.1.1 and retry"
}

detect_os() {
	raw_os=$(uname -s)
	case "$raw_os" in
		Darwin) printf '%s\n' "darwin" ;;
		Linux) printf '%s\n' "linux" ;;
		MINGW*|MSYS*|CYGWIN*)
			err "Windows shell detected (${raw_os}). Download the windows_amd64 zip from https://github.com/${REPO}/releases/latest or run: go install github.com/${REPO}/cmd/treelane@latest"
			;;
		*)
			err "unsupported operating system: ${raw_os}"
			;;
	esac
}

detect_arch() {
	raw_arch=$(uname -m)
	case "$raw_arch" in
		x86_64|amd64) printf '%s\n' "amd64" ;;
		arm64|aarch64) printf '%s\n' "arm64" ;;
		*)
			err "unsupported architecture: ${raw_arch}"
			;;
	esac
}

sha256_file() {
	file="$1"
	if command -v sha256sum >/dev/null 2>&1; then
		sha256sum "$file" | awk '{print $1}'
	elif command -v shasum >/dev/null 2>&1; then
		shasum -a 256 "$file" | awk '{print $1}'
	elif command -v openssl >/dev/null 2>&1; then
		openssl dgst -sha256 "$file" | awk '{print $NF}'
	else
		err "no SHA-256 tool found (need sha256sum, shasum, or openssl)"
	fi
}

pick_install_dir() {
	if [ -n "$INSTALL_DIR" ]; then
		if [ ! -d "$INSTALL_DIR" ]; then
			mkdir -p -- "$INSTALL_DIR" 2>/dev/null || err "cannot create TREELANE_INSTALL_DIR: $INSTALL_DIR"
		fi
		[ -w "$INSTALL_DIR" ] || err "TREELANE_INSTALL_DIR is not writable: $INSTALL_DIR"
		printf '%s\n' "$INSTALL_DIR"
		return 0
	fi

	if [ -d "/usr/local/bin" ] && [ -w "/usr/local/bin" ]; then
		printf '%s\n' "/usr/local/bin"
		return 0
	fi

	fallback="${XDG_BIN_HOME:-${HOME}/.local/bin}"
	mkdir -p -- "$fallback" 2>/dev/null || err "cannot create install directory: $fallback (set TREELANE_INSTALL_DIR to a writable path)"
	[ -w "$fallback" ] || err "install directory is not writable: $fallback"
	printf '%s\n' "$fallback"
}

main() {
	need_cmd uname
	need_cmd tar
	need_cmd mktemp
	need_cmd awk
	need_cmd sed

	OS=$(detect_os)
	ARCH=$(detect_arch)
	DEST_DIR=$(pick_install_dir)

	TMP_DIR=$(mktemp -d "${TMPDIR:-/tmp}/treelane-install.XXXXXX")
	cleanup() {
		rm -rf -- "$TMP_DIR"
	}
	trap cleanup EXIT
	trap 'cleanup; exit 130' INT
	trap 'cleanup; exit 143' TERM

	if [ -z "$VERSION" ]; then
		VERSION=$(resolve_latest_version)
	else
		validate_version "$VERSION"
		case "$VERSION" in
			v*) ;;
			*) VERSION="v${VERSION}" ;;
		esac
	fi
	validate_version "$VERSION"

	PKG_NAME="treelane_${VERSION}_${OS}_${ARCH}"
	ARCHIVE="${PKG_NAME}.tar.gz"
	BASE_URL="https://github.com/${REPO}/releases/download/${VERSION}"

	say "Downloading ${ARCHIVE}..."
	download "${BASE_URL}/${ARCHIVE}" "${TMP_DIR}/${ARCHIVE}" || err "failed to download ${BASE_URL}/${ARCHIVE}"
	download "${BASE_URL}/checksums.txt" "${TMP_DIR}/checksums.txt" || err "failed to download checksums.txt"

	EXPECTED=$(awk -v f="$ARCHIVE" '$2 == f || $2 == "*" f { print $1; exit }' "${TMP_DIR}/checksums.txt")
	[ -n "$EXPECTED" ] || err "checksum entry not found for ${ARCHIVE} in checksums.txt"
	ACTUAL=$(sha256_file "${TMP_DIR}/${ARCHIVE}")
	[ "$ACTUAL" = "$EXPECTED" ] || err "checksum mismatch for ${ARCHIVE}: expected ${EXPECTED}, got ${ACTUAL}"

	tar -xzf "${TMP_DIR}/${ARCHIVE}" -C "$TMP_DIR"
	SRC_BIN="${TMP_DIR}/${PKG_NAME}/${BIN_NAME}"
	[ -f "$SRC_BIN" ] || err "binary not found in archive: ${PKG_NAME}/${BIN_NAME}"

	DEST_BIN="${DEST_DIR}/${BIN_NAME}"
	TMP_DEST="${DEST_DIR}/.${BIN_NAME}.tmp.$$"

	cp "$SRC_BIN" "$TMP_DEST"
	chmod 0755 "$TMP_DEST"
	mv -f "$TMP_DEST" "$DEST_BIN"

	say "Installed ${BIN_NAME} ${VERSION} to ${DEST_BIN}"
	case ":${PATH}:" in
		*":${DEST_DIR}:"*) ;;
		*)
			say "Note: ${DEST_DIR} is not in your PATH. Add it with:"
			say "  export PATH=\"${DEST_DIR}:\$PATH\""
			;;
	esac
	"$DEST_BIN" version
}

main "$@"
