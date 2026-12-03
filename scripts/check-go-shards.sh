#!/usr/bin/env bash
# Guard (#3664): every top-level Test*/Example*/Fuzz* func of each partitioned Go
# package (api, rule, maintenance) runs in exactly one "<base>-<n>" shard, and
# the matrix's bucket count is the one the packer used.
#
# Two layers, and what each does and does NOT prove:
#
#  1. Shell-vs-packer (always). The test-name set comes from ONE extractor,
#     `go-shard-pack.py names <base>` (the same function the packer buckets
#     with; it fails loudly on any `func Test...` line whose name it cannot
#     capture whole). The guard asks the packer for every shard's `-run` regex
#     from ci.yml's full test_matrix and re-derives membership with plain
#     sort/comm: a test in zero buckets is dropped, in two is duplicated, a
#     bucket naming a test that is not declared is a ghost, a matrix with a
#     missing bucket index or an empty regex fails. This layer shares the
#     extractor with the packer, so it is NOT independent on "which tests
#     exist".
#
#  2. Compiler cross-check (always, Go is a hard dependency of the gate).
#     `go test -list '.*' ./<dir>/...` is Go's own answer to "which tests
#     exist"; every name it prints must land in a bucket. This is the
#     independent check: an extractor blind spot (an unusual name form) is
#     caught here. Names behind build tags are visible to the extractor but not
#     to a tagless `go test -list`; they are harmless extras. GO_SHARD_GOLIST
#     selects: require (default: FAIL if `go` is not on PATH, never skip) | off
#     (self-test fixtures only, which are not compilable modules).
#
# Run by scripts/pre-push-gate.sh and gate.yml's Gate Invariant job (which sets
# up Go for the harness boot-site guard before this step): both layers.
set -euo pipefail
ROOT="${GO_SHARD_ROOT:-$(cd "$(dirname "$0")/.." && pwd)}"
export GO_SHARD_ROOT="$ROOT"
CI_YML="${GO_SHARD_CI_YML:-$ROOT/.github/workflows/ci.yml}"
export GO_SHARD_CI_YML="$CI_YML"
PACK="${GO_SHARD_PACK:-$ROOT/scripts/go-shard-pack.py}"
GOLIST="${GO_SHARD_GOLIST:-require}"

case "$GOLIST" in
  require | off) ;;
  *) echo "FAIL: GO_SHARD_GOLIST must be require|off, got '$GOLIST'" >&2; exit 2 ;;
esac
use_go=0
if [ "$GOLIST" = require ]; then
  if ! command -v go > /dev/null 2>&1; then
    echo "FAIL: go is not on PATH; the go test -list cross-check is required" >&2
    exit 1
  fi
  use_go=1
fi

fail=0
python3 -I "$PACK" check || fail=1

# Full matrix = the test_matrix= line with the most shards.
matrix=$(grep -o 'test_matrix={"shard":\[[^]]*\]}' "$CI_YML" | awk '{print length($0) "\t" $0}' | sort -rn | head -1 | cut -f2-)
[ -n "$matrix" ] || { echo "FAIL: no test_matrix line in $CI_YML" >&2; exit 1; }
shards=$(printf '%s' "$matrix" | grep -oE '"(api|rule|maintenance)-[0-9]+"' | tr -d '"')

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
for base in api rule maintenance; do
  dir=$(grep -E "^[[:space:]]*\[$base\]=" "$CI_YML" | head -1 | sed -E 's/.*="([^"]+)".*/\1/')
  [ -n "$dir" ] || { echo "FAIL: no [$base] in SHARDS map" >&2; fail=1; continue; }
  python3 -I "$PACK" names "$base" | LC_ALL=C sort -u > "$tmp/$base.names" \
    || { echo "FAIL: could not extract test names for $base" >&2; fail=1; continue; }
  : > "$tmp/$base.hits"
  for s in $(printf '%s\n' "$shards" | grep -E "^$base-[0-9]+$"); do
    rx=$(python3 -I "$PACK" run "$s") || { echo "FAIL: packer refused $s" >&2; fail=1; continue; }
    # Anchored ^( a|b )$ : strip the wrapper and match names exactly. Names are
    # \w-only, so re.escape leaves them unchanged and a plain '|' split is exact.
    body=${rx#^(}; body=${body%)\$}
    printf '%s' "$body" | tr '|' '\n' | LC_ALL=C sort -u > "$tmp/$s.members"
    [ -s "$tmp/$s.members" ] || { echo "FAIL: $s selects no tests" >&2; fail=1; }
    cat "$tmp/$s.members" >> "$tmp/$base.hits"
  done
  LC_ALL=C sort "$tmp/$base.hits" | uniq -d | sed "s/^/FAIL: duplicated across $base buckets: /" > "$tmp/$base.dup"
  LC_ALL=C comm -23 "$tmp/$base.names" <(LC_ALL=C sort -u "$tmp/$base.hits") | sed "s/^/FAIL: dropped from every $base bucket: /" > "$tmp/$base.drop"
  LC_ALL=C comm -13 "$tmp/$base.names" <(LC_ALL=C sort -u "$tmp/$base.hits") | sed "s/^/FAIL: $base bucket names a test that does not exist: /" > "$tmp/$base.ghost"
  : > "$tmp/$base.golist"
  if [ "$use_go" -eq 1 ]; then
    # Compiler-derived list. Only Test/Example/Fuzz lines count (go prints
    # package "ok" lines and Benchmark names too).
    if (cd "$ROOT" && go test -list '.*' "./$dir/..." > "$tmp/$base.golist.raw" 2> "$tmp/$base.golist.err"); then
      grep -E '^(Test|Example|Fuzz)[^[:space:]]*$' "$tmp/$base.golist.raw" | LC_ALL=C sort -u > "$tmp/$base.golistn" || true
      LC_ALL=C comm -23 "$tmp/$base.golistn" <(LC_ALL=C sort -u "$tmp/$base.hits") | sed "s/^/FAIL: go test -list shows a $base test that runs in no bucket: /" > "$tmp/$base.golist"
    else
      echo "FAIL: go test -list failed for ./$dir/..." >&2
      head -20 "$tmp/$base.golist.err" >&2
      fail=1
    fi
  fi
  for k in dup drop ghost golist; do
    if [ -s "$tmp/$base.$k" ]; then head -5 "$tmp/$base.$k"; fail=1; fi
  done
  echo "$base: $(wc -l < "$tmp/$base.names" | tr -d ' ') tests, buckets: $(printf '%s\n' "$shards" | grep -cE "^$base-[0-9]+$")"
done
if [ "$fail" -eq 0 ]; then
  echo "OK: every partitioned Go test runs in exactly one shard"
else
  echo "FAIL: Go shard partition is not exact" >&2
  exit 1
fi
