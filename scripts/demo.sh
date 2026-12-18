#!/bin/sh
set -eu

REPO_ROOT="$(cd "$(dirname "$0")/.." && pwd)"
TMP_BASE="$(mktemp -d "${TMPDIR:-/tmp}/tl.XXXXXX")"
cleanup() {
  rm -rf "$TMP_BASE"
}
trap cleanup EXIT
trap 'cleanup; exit 130' INT
trap 'cleanup; exit 143' TERM

if [ -n "${TREELANE_BIN:-}" ]; then
  BIN="$TREELANE_BIN"
elif [ -x "$REPO_ROOT/bin/treelane" ]; then
  BIN="$REPO_ROOT/bin/treelane"
elif command -v treelane >/dev/null 2>&1; then
  BIN="$(command -v treelane)"
else
  BIN="$TMP_BASE/treelane"
  (cd "$REPO_ROOT" && go build -o "$BIN" ./cmd/treelane)
fi

APP="$TMP_BASE/app"
REG="$TMP_BASE/state/registry.json"
mkdir -p "$APP" "$TMP_BASE/state"

# Keep git identity local to this ephemeral demo repo.
git init -b main "$APP" >/dev/null 2>&1
git -C "$APP" config user.name "Demo User"
git -C "$APP" config user.email "demo@example.com"
printf '{"name":"app","private":true,"dependencies":{"next":"15.0.0"}}\n' > "$APP/package.json"
printf "# demo app\n" > "$APP/README.md"
printf 'STRIPE_SECRET_KEY=sk_test_demo\n' > "$APP/.env.local"
chmod 600 "$APP/.env.local"
git -C "$APP" add package.json README.md
git -C "$APP" commit -m "init" >/dev/null 2>&1

echo "== version =="
"$BIN" version

echo ""
echo "== hook claude --install =="
"$BIN" hook claude --install --path "$APP"

echo ""
echo "== sync 3 parallel worktrees =="
for br in feat/auth feat/billing feat/search; do
  slug="$(printf "%s" "$br" | tr '/' '-')"
  wt="$TMP_BASE/$slug"
  git -C "$APP" worktree add -b "$br" "$wt" main >/dev/null 2>&1
  cp "$APP/.env.local" "$wt/.env.local"
  chmod 600 "$wt/.env.local"
  "$BIN" sync --path "$wt" --branch "$br" --deps skip --registry "$REG"
  echo "---"
done

echo ""
echo "== ls =="
"$BIN" ls --registry "$REG"

echo ""
echo "== env secret check (feat-auth/.env.local) =="
head -n 1 "$TMP_BASE/feat-auth/.env.local"
grep -E '^(PORT|TREELANE_URL|TREELANE_DB_NAME)=' "$TMP_BASE/feat-auth/.env.local"

echo ""
echo "== simulate deleted subagent worktree + stale index.lock =="
rm -rf "$TMP_BASE/feat-search"
STAMP="$(date -v-15M +%Y%m%d%H%M.%S 2>/dev/null || date -d '15 minutes ago' +%Y%m%d%H%M.%S 2>/dev/null || echo '202601010000')"
touch -t "$STAMP" "$APP/.git/index.lock"

echo ""
echo "== doctor --fix =="
"$BIN" doctor --fix --path "$APP" --registry "$REG"
