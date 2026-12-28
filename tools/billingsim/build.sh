#!/usr/bin/env bash
# Builds orders at a git ref with every external_payments URL pointed at the
# local fake, for tools/billingsim/run.sh. See README.md.
#
#   tools/billingsim/build.sh <git-ref> <output-binary>
#
# The external_payments base URL is a constant (pkg/pelecard/types.go), not
# configuration, so a binary built from the tree as is charges real cards. This
# rewrites it in a throwaway worktree, builds there, and deletes the binary
# again if a real payment host is left anywhere in it: kbb1.com, or pelecard.biz,
# which orders called directly before #13.
set -euo pipefail

if [ $# -ne 2 ]; then
  echo "usage: $0 <git-ref> <output-binary>" >&2
  exit 2
fi
ref=$1
mkdir -p "$(dirname "$2")"
out_dir=$(cd "$(dirname "$2")" && pwd)
out="$out_dir/$(basename "$2")"
fake_url=${SIM_FAKE_URL:-http://127.0.0.1:18990}
case "$fake_url" in
  http://127.0.0.1:*|http://localhost:*) ;;
  *) echo "refusing SIM_FAKE_URL=$fake_url: the fake runs on this machine" >&2; exit 2 ;;
esac

repo=$(git rev-parse --show-toplevel)
work=$(mktemp -d)
cleanup() {
  cd "$repo"
  git -C "$repo" worktree remove --force "$work/src" 2>/dev/null || true
  rm -rf "$work"
}
trap cleanup EXIT

git -C "$repo" worktree add --detach -q "$work/src" "$ref"
cd "$work/src"

patched=0
while IFS= read -r file; do
  sed -i.orig "s#https://checkout\.kbb1\.com#$fake_url#g" "$file"
  rm "$file.orig"
  patched=$((patched + 1))
done < <(grep -rl --include='*.go' --exclude='*_test.go' 'https://checkout\.kbb1\.com' . || true)
echo "pointed $patched file(s) at $fake_url"

CGO_ENABLED=0 go build -o "$out" .

if grep -a -qE 'kbb1\.com|pelecard\.biz' "$out"; then
  rm -f "$out"
  echo "REFUSING: the build of $ref still names a kbb1.com or pelecard.biz host; extend the patch above" >&2
  exit 1
fi
echo "built $out from $(git rev-parse --short HEAD)"
