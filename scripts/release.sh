#!/bin/sh
set -eu

VERSION="${1:-${VERSION:-v0.1.0}}"
OUT_DIR="${OUT_DIR:-dist}"
GO_BIN="${GO:-go}"

case "$VERSION" in
	""|*/*|*" "*)
		echo "release.sh: invalid VERSION '$VERSION'" >&2
		exit 1
		;;
esac

SCRIPT_DIR=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)
REPO_ROOT=$(CDPATH= cd -- "$SCRIPT_DIR/.." && pwd)

cd "$REPO_ROOT"

for req in README.md LICENSE; do
	if [ ! -f "$req" ]; then
		echo "release.sh: required file missing: $req" >&2
		exit 1
	fi
done

if command -v sha256sum >/dev/null 2>&1; then
	HASH_CMD="sha256sum"
elif command -v shasum >/dev/null 2>&1; then
	HASH_CMD="shasum -a 256"
else
	echo "release.sh: neither sha256sum nor shasum is installed" >&2
	exit 1
fi

mkdir -p "$OUT_DIR"
OUT_ABS=$(CDPATH= cd -- "$OUT_DIR" && pwd)

STAGE_ROOT=$(mktemp -d "${TMPDIR:-/tmp}/treelane-release.XXXXXX")
cleanup() {
	rm -rf "$STAGE_ROOT"
}
trap cleanup EXIT INT TERM

rm -f "${OUT_ABS}"/treelane_*.tar.gz "${OUT_ABS}"/treelane_*.zip "${OUT_ABS}/checksums.txt"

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

	mkdir -p "$stage_dir"
	GOOS="$goos" GOARCH="$goarch" CGO_ENABLED=0 \
		"$GO_BIN" build -trimpath -ldflags "$LDFLAGS" -o "${stage_dir}/${bin_name}" ./cmd/treelane
	cp README.md LICENSE "${stage_dir}/"
	if [ -f README.zh-CN.md ]; then
		cp README.zh-CN.md "${stage_dir}/"
	fi

	if [ "$goos" = "windows" ]; then
		archive="${pkg_name}.zip"
		if command -v zip >/dev/null 2>&1; then
			(cd "$STAGE_ROOT" && zip -qr "${OUT_ABS}/${archive}" "$pkg_name")
		elif command -v python3 >/dev/null 2>&1; then
			python3 - "$STAGE_ROOT" "$pkg_name" "${OUT_ABS}/${archive}" <<'PY'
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
		else
			echo "release.sh: neither zip nor python3 is installed for ${archive}" >&2
			exit 1
		fi
	else
		archive="${pkg_name}.tar.gz"
		COPYFILE_DISABLE=1 tar -czf "${OUT_ABS}/${archive}" -C "$STAGE_ROOT" "$pkg_name"
	fi

	printf '%s\n' "$archive" >> "$ARCHIVES_LIST"
done

ARCHIVES_SORTED="${STAGE_ROOT}/archives.sorted"
LC_ALL=C sort "$ARCHIVES_LIST" > "$ARCHIVES_SORTED"

(
	cd "$OUT_ABS"
	while IFS= read -r archive; do
		# shellcheck disable=SC2086
		$HASH_CMD "$archive"
	done < "$ARCHIVES_SORTED"
) > "${OUT_ABS}/checksums.txt"

echo "Release ${VERSION} packaged in ${OUT_DIR}/ (checksums: ${OUT_DIR}/checksums.txt)"
