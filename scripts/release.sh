#!/bin/sh
set -eu

if [ "$#" -gt 0 ]; then
	VERSION="$1"
else
	VERSION="${VERSION:-v0.1.1}"
fi
OUT_DIR="${OUT_DIR:-dist}"
GO_BIN="${GO:-go}"

NL='
'
TAB=$(printf '\t')
case "$VERSION" in
	""|-*|*" "*|*"$TAB"*|*"$NL"*|*/*)
		echo "release.sh: invalid VERSION '$VERSION'" >&2
		exit 1
		;;
esac
if ! printf '%s\n' "$VERSION" | LC_ALL=C grep -Eq '^[A-Za-z0-9][A-Za-z0-9._+-]*$'; then
	echo "release.sh: invalid VERSION '$VERSION'" >&2
	exit 1
fi

SCRIPT_DIR=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)
REPO_ROOT=$(CDPATH= cd -- "$SCRIPT_DIR/.." && pwd)

cd "$REPO_ROOT"

for req in README.md LICENSE; do
	if [ ! -f "$req" ]; then
		echo "release.sh: required file missing: $req" >&2
		exit 1
	fi
done

if ! command -v "$GO_BIN" >/dev/null 2>&1; then
	echo "release.sh: go binary not found: $GO_BIN" >&2
	exit 1
fi
if ! command -v tar >/dev/null 2>&1; then
	echo "release.sh: tar is required but not installed" >&2
	exit 1
fi
if command -v zip >/dev/null 2>&1; then
	ZIP_MODE="zip"
elif command -v python3 >/dev/null 2>&1; then
	ZIP_MODE="python3"
else
	echo "release.sh: neither zip nor python3 is installed" >&2
	exit 1
fi
if command -v sha256sum >/dev/null 2>&1; then
	HASH_CMD="sha256sum"
elif command -v shasum >/dev/null 2>&1; then
	HASH_CMD="shasum -a 256"
else
	echo "release.sh: neither sha256sum nor shasum is installed" >&2
	exit 1
fi

mkdir -p -- "$OUT_DIR"
OUT_ABS=$(CDPATH= cd -- "$OUT_DIR" && pwd)
OUT_PARENT=$(dirname -- "$OUT_ABS")

STAGE_ROOT=$(mktemp -d "${OUT_PARENT}/.treelane-release.XXXXXX")
cleanup() {
	rm -rf -- "$STAGE_ROOT"
}
trap cleanup EXIT
trap 'cleanup; exit 130' INT
trap 'cleanup; exit 143' TERM

STAGE_OUT="${STAGE_ROOT}/out"
mkdir -p -- "$STAGE_OUT"

ARCHIVES_LIST="${STAGE_ROOT}/archives.txt"
: > "$ARCHIVES_LIST"

TARGETS="darwin/arm64 darwin/amd64 linux/amd64 linux/arm64 windows/amd64"
LDFLAGS="-s -w -X main.version=${VERSION}"

for target in $TARGETS; do
	goos="${target%/*}"
	goarch="${target#*/}"
	pkg_name="treelane_${VERSION}_${goos}_${goarch}"
	stage_dir="${STAGE_ROOT}/${pkg_name}"
	bin_name="treelane"
	if [ "$goos" = "windows" ]; then
		bin_name="treelane.exe"
	fi

	mkdir -p -- "$stage_dir"
	GOOS="$goos" GOARCH="$goarch" CGO_ENABLED=0 \
		"$GO_BIN" build -trimpath -ldflags "$LDFLAGS" -o "${stage_dir}/${bin_name}" ./cmd/treelane
	cp README.md LICENSE "${stage_dir}/"
	if [ -f README.zh-CN.md ]; then
		cp README.zh-CN.md "${stage_dir}/"
	fi

	if [ "$goos" = "windows" ]; then
		archive="${pkg_name}.zip"
		if [ "$ZIP_MODE" = "zip" ]; then
			(cd "$STAGE_ROOT" && zip -qr "${STAGE_OUT}/${archive}" "$pkg_name")
		else
			python3 - "$STAGE_ROOT" "$pkg_name" "${STAGE_OUT}/${archive}" <<'PY'
import os
import sys
import zipfile

stage_root, pkg_name, out_zip = sys.argv[1], sys.argv[2], sys.argv[3]
pkg_path = os.path.join(stage_root, pkg_name)
with zipfile.ZipFile(out_zip, "w", compression=zipfile.ZIP_DEFLATED) as zf:
    for root, dirs, files in os.walk(pkg_path):
        dirs.sort()
        files.sort()
        for name in files:
            full = os.path.join(root, name)
            rel = os.path.relpath(full, stage_root).replace(os.sep, "/")
            zf.write(full, rel)
PY
		fi
	else
		archive="${pkg_name}.tar.gz"
		COPYFILE_DISABLE=1 tar -czf "${STAGE_OUT}/${archive}" -C "$STAGE_ROOT" "$pkg_name"
	fi

	printf '%s\n' "$archive" >> "$ARCHIVES_LIST"
done

ARCHIVES_SORTED="${STAGE_ROOT}/archives.sorted"
LC_ALL=C sort "$ARCHIVES_LIST" > "$ARCHIVES_SORTED"

(
	cd "$STAGE_OUT"
	while IFS= read -r archive; do
		# shellcheck disable=SC2086
		$HASH_CMD "$archive"
	done < "$ARCHIVES_SORTED"
) > "${STAGE_OUT}/checksums.txt"

rm -f -- "${OUT_ABS}"/treelane_*.tar.gz "${OUT_ABS}"/treelane_*.zip "${OUT_ABS}/checksums.txt"
mv -- "${STAGE_OUT}"/* "${OUT_ABS}/"

echo "Release ${VERSION} packaged in ${OUT_DIR}/ (checksums: ${OUT_DIR}/checksums.txt)"
