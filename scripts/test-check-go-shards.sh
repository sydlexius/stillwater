#!/usr/bin/env bash
# Self-test for scripts/check-go-shards.sh (#3664): the guard must pass on the
# real tree and FAIL on a dropped test, a duplicated test, a ghost test, a
# matrix/bucket mismatch and an empty bucket; accept non-ASCII, bare `Test` and
# generic-style names exactly once; fail loudly on a name it cannot capture whole;
# and the packer must reject malformed / NaN / negative durations. Fixtures are
# copies in a tmpdir. The go test -list layer is off here (fixtures are not
# compilable modules); the real tree exercises it in check-go-shards.sh.
set -euo pipefail
ROOT="$(cd "$(dirname "$0")/.." && pwd)"
tmp=$(mktemp -d); trap 'rm -rf "$tmp"' EXIT
bash "$ROOT/scripts/check-go-shards.sh" >/dev/null || { echo "FAIL: guard fails on the real tree"; exit 1; }
echo "ok: real tree passes"

# GO_SHARD_GOLIST=auto no longer exists: rejected (exit 2).
rc=0; GO_SHARD_GOLIST=auto bash "$ROOT/scripts/check-go-shards.sh" >/dev/null 2>&1 || rc=$?
[ "$rc" -eq 2 ] || { echo "FAIL: GO_SHARD_GOLIST=auto exit $rc, want 2"; exit 1; }
echo "ok: GO_SHARD_GOLIST=auto rejected"
# require with go absent from PATH fails loudly (exit 1), never skips.
mkdir -p "$tmp/nogo"
for t in bash python3 grep awk sort head cut sed tr uniq comm wc mktemp rm cat dirname; do ln -sf "$(command -v "$t")" "$tmp/nogo/$t"; done
rc=0; out=$(PATH="$tmp/nogo" GO_SHARD_GOLIST=require "$tmp/nogo/bash" "$ROOT/scripts/check-go-shards.sh" 2>&1) || rc=$?
if [ "$rc" -ne 1 ] || ! printf '%s' "$out" | grep -qF "go is not on PATH"; then echo "FAIL: require without go: rc=$rc out=$out"; exit 1; fi
echo "ok: require without go fails"

mk() {  # fresh fixture: ci.yml + durations + packages copied from the real tree
  rm -rf "$tmp/fx"; mkdir -p "$tmp/fx/.github/workflows" "$tmp/fx/ci" "$tmp/fx/internal"
  cp "$ROOT/.github/workflows/ci.yml" "$tmp/fx/.github/workflows/"
  cp "$ROOT/ci/go-test-durations.json" "$tmp/fx/ci/"
  for d in api rule maintenance; do cp -R "$ROOT/internal/$d" "$tmp/fx/internal/$d"; done
  find "$tmp/fx/internal" -type f ! -name '*_test.go' -delete
}
run_guard() { GO_SHARD_GOLIST=off GO_SHARD_ROOT="$tmp/fx" GO_SHARD_PACK="$tmp/pack.py" bash "$ROOT/scripts/check-go-shards.sh" 2>&1; }
expect_fail() {  # name, expected-substring
  local out rc=0; out=$(run_guard) || rc=$?
  [ "$rc" -ne 0 ] || { echo "FAIL: $1 was NOT caught"; echo "$out"; exit 1; }
  printf '%s' "$out" | grep -qF -- "$2" || { echo "FAIL: $1 failed but without '$2'"; echo "$out"; exit 1; }
  echo "ok: $1 caught"
}

# Negative 1: packer that drops one test from a bucket.
sed 's|^    return members, load$|    members[0] = members[0][1:]; return members, load|' "$ROOT/scripts/go-shard-pack.py" > "$tmp/pack.py"
mk; expect_fail "dropped test" "dropped from every"
# Negative 2: packer that puts one test in two buckets.
sed 's|^    return members, load$|    members[1].append(members[0][0]); return members, load|' "$ROOT/scripts/go-shard-pack.py" > "$tmp/pack.py"
mk; expect_fail "duplicated test" "duplicated across"
# Negative 3: packer that invents a test.
sed 's|^    return members, load$|    members[0].append("TestGhostNotInTree"); return members, load|' "$ROOT/scripts/go-shard-pack.py" > "$tmp/pack.py"
mk; expect_fail "ghost test" "does not exist"
# Negative 4: matrix lists maintenance-4 but... a 4th bucket is real, so instead
# break contiguity: drop maintenance-2 from the matrix.
cp "$ROOT/scripts/go-shard-pack.py" "$tmp/pack.py"
mk; sed -i.bak 's/"maintenance-2",//' "$tmp/fx/.github/workflows/ci.yml"; rm "$tmp/fx/.github/workflows/ci.yml.bak"
expect_fail "matrix missing a bucket" "not contiguous"
# Negative 5: more buckets than tests in a tiny package -> empty bucket.
mk; sed -i.bak 's/"rule-2",/"rule-2","rule-3","rule-4","rule-5","rule-6","rule-7","rule-8",/' "$tmp/fx/.github/workflows/ci.yml"; rm "$tmp/fx/.github/workflows/ci.yml.bak"
find "$tmp/fx/internal/rule" -name '*_test.go' -delete
printf 'package rule\nfunc TestOnlyA(t *testing.T) {}\nfunc TestOnlyB(t *testing.T) {}\n' > "$tmp/fx/internal/rule/only_test.go"
expect_fail "empty bucket" "empty"
# Positive control on a fixture: an unmeasured new test still lands exactly once.
mk; printf 'package rule\nfunc TestBrandNewUnmeasured(t *testing.T) {}\n' > "$tmp/fx/internal/rule/zz_new_test.go"
out=$(run_guard) || { echo "FAIL: new unmeasured test broke the guard"; echo "$out"; exit 1; }
echo "ok: unmeasured new test accepted"

# Exact-once placement of one named test across every api/rule/maintenance bucket.
bucketed_once() {  # name -> succeeds iff exactly one bucket's -run alternation holds it
  local n=0 s rx
  for s in api-1 api-2 api-3 api-4 rule-1 rule-2 maintenance-1 maintenance-2 maintenance-3; do
    rx=$(GO_SHARD_ROOT="$tmp/fx" GO_SHARD_CI_YML="$tmp/fx/.github/workflows/ci.yml" python3 -I "$ROOT/scripts/go-shard-pack.py" run "$s")
    rx=${rx#^(}; rx=${rx%)\$}
    if printf '%s' "$rx" | tr '|' '\n' | grep -qFx -- "$2"; then n=$((n + 1)); fi
  done
  [ "$n" -eq 1 ] || { echo "FAIL: $1: '$2' is in $n buckets, want exactly 1"; exit 1; }
}
cp "$ROOT/scripts/go-shard-pack.py" "$tmp/pack.py"
# Positive: names the old [A-Za-z0-9_]+ capture truncated or missed.
mk; printf 'package maintenance\nfunc Test_\xc3\xbcnicodeName(t *testing.T) {}\nfunc Test\xc3\x84rger(t *testing.T) {}\nfunc Test(t *testing.T) {}\nfunc TestGen[T any](t *testing.T) {}\nfunc Testing(t *testing.T) {}\n' > "$tmp/fx/internal/maintenance/zz_names_test.go"
out=$(run_guard) || { echo "FAIL: unusual-but-valid names broke the guard"; echo "$out"; exit 1; }
bucketed_once "non-ASCII" "$(printf 'Test_\xc3\xbcnicodeName')"
bucketed_once "non-ASCII prefix-adjacent" "$(printf 'Test\xc3\x84rger')"
bucketed_once "bare Test" "Test"
bucketed_once "generic-style" "TestGen"
echo "ok: non-ASCII, bare Test and generic-style names each in exactly one bucket"
# Testing(...) is not a test (lowercase after the prefix): must not be bucketed.
names=$(GO_SHARD_ROOT="$tmp/fx" GO_SHARD_CI_YML="$tmp/fx/.github/workflows/ci.yml" python3 -I "$ROOT/scripts/go-shard-pack.py" names maintenance)
if printf '%s\n' "$names" | grep -qFx Testing; then echo "FAIL: lowercase-after-prefix Testing treated as a test"; exit 1; fi
echo "ok: Testing() is not a test"
# Negative 6: a declaration whose name cannot be captured whole fails loudly.
mk; printf 'package maintenance\nfunc Test\xe2\x98\x83x(t *testing.T) {}\n' > "$tmp/fx/internal/maintenance/zz_bad_test.go"
expect_fail "uncapturable test name" "cannot extract a complete test name"

# Packer data validation (M-3): malformed JSON, NaN, negative, wrong type.
dur_fail() {  # name, json, expected-substring
  mk; printf '%s' "$2" > "$tmp/fx/ci/go-test-durations.json"
  local out rc=0
  out=$(GO_SHARD_ROOT="$tmp/fx" GO_SHARD_CI_YML="$tmp/fx/.github/workflows/ci.yml" python3 -I "$ROOT/scripts/go-shard-pack.py" run api-1 2>&1) || rc=$?
  [ "$rc" -eq 1 ] || { echo "FAIL: $1 exit $rc, want 1"; echo "$out"; exit 1; }
  printf '%s' "$out" | grep -qF -- "$3" || { echo "FAIL: $1 without '$3'"; echo "$out"; exit 1; }
  printf '%s' "$out" | grep -q Traceback && { echo "FAIL: $1 produced a traceback"; exit 1; }
  echo "ok: $1 rejected"
}
dur_fail "malformed durations JSON" '{"packages": ' "cannot load durations"
dur_fail "NaN duration" '{"packages":{"api":{"default_s":NaN,"tests":{}}}}' "finite number"
dur_fail "negative duration" '{"packages":{"api":{"default_s":1,"tests":{"TestX":-3}}}}' "finite number"
dur_fail "non-numeric duration" '{"packages":{"api":{"default_s":1,"tests":{"TestX":"slow"}}}}' "finite number"
# Durations refresh must fail closed (#3664): no samples, or samples for only
# some partitioned bases, exits non-zero and leaves the output file untouched;
# full samples succeed. Synthetic logs, output redirected via GO_DURATIONS_OUT.
REFRESH="$ROOT/scripts/refresh-go-test-durations.py"
log_line() {  # base, test, secs
  printf 'Test Shard (%s-1)\tRun tests\t2026-01-01T00:00:00Z --- PASS: %s (%ss)\n' "$1" "$2" "$3"
}
refresh_fail() {  # name, log-file
  local before out rc=0
  printf '{"sentinel": true}\n' > "$tmp/out.json"; before=$(cat "$tmp/out.json")
  out=$(GO_DURATIONS_OUT="$tmp/out.json" python3 -I "$REFRESH" --from-logs "$2" 2>&1) || rc=$?
  [ "$rc" -ne 0 ] || { echo "FAIL: refresh with $1 exited 0"; echo "$out"; exit 1; }
  [ "$(cat "$tmp/out.json")" = "$before" ] || { echo "FAIL: refresh with $1 modified the output file"; exit 1; }
  [ ! -e "$tmp/out.json.tmp" ] || { echo "FAIL: refresh with $1 left a temp file"; exit 1; }
  printf '%s' "$out" | grep -qF "no samples for partitioned base" || { echo "FAIL: refresh with $1 gave no diagnostic"; echo "$out"; exit 1; }
  echo "ok: refresh with $1 refused, file untouched"
}
: > "$tmp/empty.log"; refresh_fail "no samples" "$tmp/empty.log"
log_line api TestA 1.5 > "$tmp/one.log"; refresh_fail "samples for one base only" "$tmp/one.log"
{ log_line api TestA 1.5; log_line rule TestB 2.5; log_line maintenance TestC 3.5; } > "$tmp/full.log"
printf '{"sentinel": true}\n' > "$tmp/out.json"
GO_DURATIONS_OUT="$tmp/out.json" python3 -I "$REFRESH" --from-logs "$tmp/full.log" >/dev/null \
  || { echo "FAIL: refresh with samples for every base failed"; exit 1; }
python3 -I -c 'import json,sys; d=json.load(open(sys.argv[1]))["packages"]; assert sorted(d)==["api","maintenance","rule"], d' "$tmp/out.json" \
  || { echo "FAIL: refresh output lacks a base"; exit 1; }
[ ! -e "$tmp/out.json.tmp" ] || { echo "FAIL: refresh left a temp file"; exit 1; }
echo "ok: refresh with samples for every base succeeds"
echo "ALL OK"
