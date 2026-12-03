#!/bin/bash
# test-a11y-apt-seed.sh -- hermetic tests for a11y-apt-seed.sh (#3666), the
# root-install trust boundary that decides which cached .debs apt may install
# without re-hashing. Fake dpkg-deb / apt-cache / sha256sum / mktemp are put
# first on PATH.
#
# Every check in the seeder has a case that ONLY that check decides: a bail case
# asserts the bail's own message (so a different bail firing instead is a
# failure), and a per-file case is built so no other check would reject it.
# Removing any single check from the seeder therefore fails a case; the
# mutation harness that proves it lives outside the repo.
#
# The fake apt-cache is faithful where it matters: it records its argv
# ($C/argv), prints only the stanzas for the requested pkg:arch specs, and exits
# 100 for a package the index does not know (as the real one does). FAKE_SHOW_RAW=1
# emits the fixture verbatim, to simulate malformed or truncated output.
# Run: bash scripts/test-a11y-apt-seed.sh
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "$0")" && pwd)"
SUT="${SEED_SUT:-$SCRIPT_DIR/a11y-apt-seed.sh}"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
FAKES="$TMP/fakes"
mkdir -p "$FAKES"
REAL_PATH="$PATH"

# A fake .deb is a text file whose FIRST line is "pkg|arch|version" (what the
# fake dpkg-deb reports); a first line of BROKEN makes dpkg-deb fail.
cat > "$FAKES/dpkg-deb" <<'FAKE'
#!/bin/bash
f="${@: -1}"
l=$(head -n1 "$f")
[ "$l" != BROKEN ] || { echo "dpkg-deb: error: not a deb" >&2; exit 2; }
IFS='|' read -r p a v <<<"$l"
printf '%s\t%s\t%s\n' "$p" "$a" "$v"
FAKE
# apt-cache: names from $FAKE_NAMES, `show` from $FAKE_SHOW (see the header).
cat > "$FAKES/apt-cache" <<'FAKE'
#!/bin/bash
fail() { echo "E: apt-cache broke" >&2; exit 100; }
case "${FAKE_APT_FAIL:-}" in
  "") ;;
  pkgnames) [ "$1" != pkgnames ] || fail ;;
  show) [ "$1" != show ] || fail ;;
  *) fail ;;
esac
case "$1" in
  pkgnames)
    echo pkgnames >> "$FAKE_ARGV"
    cat "$FAKE_NAMES" ;;
  show)
    shift
    specs=""
    for s in "$@"; do
      printf 'show %s\n' "$s" >> "$FAKE_ARGV"
      grep -qxF -- "${s%%:*}" "$FAKE_NAMES" || { echo "E: No packages found" >&2; exit 100; }
      specs="$specs$s"$'\n'
    done
    if [ -n "${FAKE_SHOW_RAW:-}" ]; then cat "$FAKE_SHOW"; exit 0; fi
    SPECS="$specs" awk '
      function flush() { if (buf != "" && (pkg ":" arch) in want) printf "%s", buf; buf = ""; pkg = ""; arch = "" }
      BEGIN { n = split(ENVIRON["SPECS"], S, "\n"); for (i = 1; i <= n; i++) want[S[i]] = 1 }
      { buf = buf $0 "\n" }
      /^Package: /      { pkg = substr($0, 10) }
      /^Architecture: / { arch = substr($0, 15) }
      /^$/ { flush() }
      END { flush() }
    ' "$FAKE_SHOW" ;;
  *) exit 64 ;;
esac
FAKE
# mktemp: the real one unless told to fail.
cat > "$FAKES/mktemp" <<'FAKE'
#!/bin/bash
[ -z "${FAKE_MKTEMP_FAIL:-}" ] || exit 1
exec "$(PATH="$REAL_PATH" command -v mktemp)" "$@"
FAKE
# sha256sum: the real one (PATH minus the fakes; shasum when there is none),
# unless told to misbehave (FAKE_SHA_MODE: fail | garbage | empty | short |
# misnamed). `short` drops the last line, `misnamed` keeps the line count and
# shape but names indexes that do not exist.
cat > "$FAKES/sha256sum" <<'FAKE'
#!/bin/bash
real=$(PATH="$REAL_PATH" command -v sha256sum || true)
if [ -n "$real" ]; then out=$("$real" "$@"); else out=$(shasum -a 256 "$@"); fi
case "${FAKE_SHA_MODE:-}" in
  fail) exit 1 ;;
  garbage) echo "not-a-hash  x.deb" ;;
  empty) : ;;
  short) printf '%s\n' "$out" | sed '$d' ;;
  misnamed) printf '%s\n' "$out" | sed 's/  \([0-9]*\)\.deb$/  1\1.deb/' ;;
  *) printf '%s\n' "$out" ;;
esac
FAKE
chmod +x "$FAKES"/*
export REAL_PATH

pass=0 fail=0
ok()  { pass=$((pass + 1)); echo "ok   - $1"; }
bad() { fail=$((fail + 1)); echo "FAIL - $1" >&2; [ -z "${2:-}" ] || echo "       $2" >&2; }
# sha256sum where present (Linux), else Perl shasum (stock macOS).
# (always fed on stdin, so the output carries no file name)
if command -v sha256sum >/dev/null 2>&1; then sha256() { sha256sum; }; else sha256() { shasum -a 256; }; fi
sha_of() { sha256 < "$1" | cut -d' ' -f1; }   # stdin: a file name with a backslash would be escaped
str_sha() { printf '%s' "$1" | sha256 | cut -d' ' -f1; }

# case setup: $C = case dir with cache/ archive/ names show out
newcase() {
  C="$TMP/$1"; rm -rf "$C"; mkdir -p "$C/cache" "$C/archive"
  : > "$C/names"; : > "$C/show"
}
mkdeb() { printf '%s\npayload-%s\n' "$2" "$3" > "$C/cache/$1"; }   # name meta payload-tag
stanza() { printf 'Package: %s\nArchitecture: %s\nVersion: %s\nSHA256: %s\nSize: 1\nDescription: x\n continued\n\n' "$@" >> "$C/show"; }
# run the seeder, bounded: a hang (FIFO) must fail the case, not the suite.
run() {
  OUT="$C/out"; RC=0; rm -f "$C/argv"; find "$C/archive" -mindepth 1 -delete; mkdir -p "$C/tmp"
  local envs=(PATH="$FAKES:$REAL_PATH" FAKE_NAMES="$C/names" FAKE_SHOW="$C/show" FAKE_ARGV="$C/argv" A11Y_APT_SEED_SUDO="" TMPDIR="$C/tmp")
  [ "${CASE_MAX:-}" = default ] || envs+=(A11Y_APT_SEED_MAX_BYTES="${CASE_MAX:-65536}")
  [ -z "${CASE_GHA:-}" ] || envs+=(GITHUB_ACTIONS=true)
  env -u GITHUB_ACTIONS "${envs[@]}" bash "$SUT" "$C/cache" "$C/archive" > "$OUT" 2>&1 &
  local pid=$! i=0
  while kill -0 "$pid" 2>/dev/null; do
    sleep 0.05; i=$((i + 1))
    if [ "$i" -ge 600 ]; then kill -9 "$pid" 2>/dev/null || true; break; fi
  done
  wait "$pid" || RC=$?
}
seeded() { (cd "$C/archive" && printf '%s\n' * | { grep -vxF '*' || true; } | sort | tr '\n' ' '); }
expect_seeded() { # name expected-list
  run
  local got left; got="$(seeded)"; left="$(find "$C/tmp" -mindepth 1 | tr '\n' ' ')"
  if [ "$RC" -eq 0 ] && [ "$got" = "$2" ] && [ -z "$left" ]; then ok "$1"; else bad "$1" "rc=$RC seeded=[$got] want=[$2] leftover-work=[$left] out=$(tr '\n' '|' < "$OUT")"; fi
}
expect_nothing() { expect_seeded "$1 (nothing seeded)" ""; }
out_has() { if grep -qF -- "$2" "$OUT"; then ok "$1"; else bad "$1" "missing [$2] in: $(tr '\n' '|' < "$OUT")"; fi; }
out_lacks() { if grep -qF -- "$2" "$OUT"; then bad "$1" "unexpected [$2] in: $(tr '\n' '|' < "$OUT")"; else ok "$1"; fi; }
# a global bail: nothing seeded AND the bail's own message (not another bail's).
expect_bail() { expect_nothing "$1"; out_has "$1: reports [$2]" "$2"; }
# the full warning line, exactly (a substring match hid a stray '?' where awk's newline was masked).
out_line_is() { if grep -qxF -- "$2" "$OUT"; then ok "$1"; else bad "$1" "no line exactly [$2] in: $(tr '\n' '|' < "$OUT")"; fi; }
# a per-file skip: nothing seeded, the file named in the skip line.
expect_skip() { expect_nothing "$1"; out_has "$1: skip diagnostic" "skipping unverified cached package: $2"; }
argv_is() { # name expected ('|'-joined lines)
  local got; got=""; [ ! -f "$C/argv" ] || got="$(tr '\n' '|' < "$C/argv")"
  if [ "$got" = "$2" ]; then ok "$1"; else bad "$1" "apt-cache argv=[$got] want=[$2]"; fi
}

# ---- usage -----------------------------------------------------------------
rc=0; bash "$SUT" >/dev/null 2>&1 || rc=$?
if [ "$rc" -eq 2 ]; then ok "no arguments is a usage error (rc 2)"; else bad "no arguments is a usage error" "rc=$rc"; fi
rc=0; bash "$SUT" a b c >/dev/null 2>&1 || rc=$?
if [ "$rc" -eq 2 ]; then ok "three arguments is a usage error (rc 2)"; else bad "three arguments is a usage error" "rc=$rc"; fi

# ---- the happy path ----------------------------------------------------------
newcase match; mkdeb a_1.deb "a|amd64|1.0" A; echo a > "$C/names"
H_A="$(sha_of "$C/cache/a_1.deb")"
stanza a amd64 1.0 "$H_A"
# the archive name is built from the VERIFIED triple (a_1.0_amd64.deb), not the cache name (a_1.deb)
expect_seeded "matching SHA seeded under its verified name" "a_1.0_amd64.deb "
out_has "seeded count reported" "seeded 1 of 1 cached packages"
argv_is "apt-cache called once each: pkgnames, then show of the pkg:arch spec" "pkgnames|show a:amd64|"
if cmp -s "$C/cache/a_1.deb" "$C/archive/a_1.0_amd64.deb"; then ok "seeded bytes identical"; else bad "seeded bytes identical"; fi

# ---- I2: the destination name is the VERIFIED triple -----------------------
# Bytes verify for 1.0, but the cache file name claims 2.0 (a signed-older deb
# renamed to the candidate's name): it must land as 1.0, never as 2.0.
newcase rename; mkdeb a_2.0_amd64.deb "a|amd64|1.0" A; echo a > "$C/names"
stanza a amd64 1.0 "$(sha_of "$C/cache/a_2.0_amd64.deb")"
stanza a amd64 2.0 "$(str_sha candidate-bytes)"
expect_seeded "renamed older deb lands under ITS version, never the claimed one" "a_1.0_amd64.deb "
# Epoch versions: ':' is written %3a, exactly as apt names archive files.
newcase epoch; mkdeb whatever.deb "a|all|1:2.3-4" A; echo a > "$C/names"
stanza a all 1:2.3-4 "$(sha_of "$C/cache/whatever.deb")"
expect_seeded "epoch version seeded with %3a" "a_1%3a2.3-4_all.deb "

# ---- the SHA / version / arch / package match -----------------------------
newcase shamis; mkdeb a_1.deb "a|amd64|1.0" A; echo a > "$C/names"
stanza a amd64 1.0 "$(str_sha x)"
expect_skip "SHA mismatch" "$C/cache/a_1.deb"

newcase vermis; mkdeb a_1.deb "a|amd64|1.0" A; echo a > "$C/names"
stanza a amd64 2.0 "$(sha_of "$C/cache/a_1.deb")"
expect_skip "version mismatch (index lists the file's hash under another version)" "$C/cache/a_1.deb"

# the index lists only an i386 stanza (the file's hash, same pkg and version)
newcase armis; mkdeb a_1.deb "a|amd64|1.0" A; echo a > "$C/names"
stanza a i386 1.0 "$(sha_of "$C/cache/a_1.deb")"
FAKE_SHOW_RAW=1 expect_skip "architecture mismatch" "$C/cache/a_1.deb"

# the index lists the file's hash only under ANOTHER package
newcase pkgmis; mkdeb a_1.deb "a|amd64|1.0" A; printf 'a\nb\n' > "$C/names"
stanza b amd64 1.0 "$(sha_of "$C/cache/a_1.deb")"
FAKE_SHOW_RAW=1 expect_skip "package mismatch" "$C/cache/a_1.deb"

newcase absent; mkdeb a_1.deb "a|amd64|1.0" A; echo other > "$C/names"
stanza other amd64 1.0 "$(sha_of "$C/cache/a_1.deb")"
expect_nothing "package absent from index"
out_has "absent: says no cached package is known" "no cached package is known to the apt index"
argv_is "absent: show is never invoked" "pkgnames|"

newcase twover; mkdeb a_1.deb "a|amd64|1.0" A; mkdeb a_2.deb "a|amd64|2.0" B; echo a > "$C/names"
stanza a amd64 2.0 "$(sha_of "$C/cache/a_2.deb")"
stanza a amd64 1.0 "$(str_sha z)"
expect_seeded "two versions: only the index-matching one seeded" "a_2.0_amd64.deb "
argv_is "two versions of one package: ONE deduplicated spec" "pkgnames|show a:amd64|"

# ---- which specs are requested (the pkgnames filter and sort -u) -----------
newcase specs; mkdeb a_1.deb "a|amd64|1.0" A; mkdeb c_1.deb "c|all|3.0" C; mkdeb z_1.deb "z|amd64|9.0" Z
printf 'a\nc\n' > "$C/names"
stanza a amd64 1.0 "$(sha_of "$C/cache/a_1.deb")"; stanza c all 3.0 "$(sha_of "$C/cache/c_1.deb")"
expect_seeded "unknown package skipped, siblings still seeded" "a_1.0_amd64.deb c_3.0_all.deb "
argv_is "specs: sorted, deduplicated, unknown package not requested" "pkgnames|show a:amd64|show c:all|"
# a name that is only a SUBSTRING of an index name must not count as known
newcase specx; mkdeb a_1.deb "a|amd64|1.0" A; mkdeb c_1.deb "c|amd64|1.0" C; printf 'ab\nc\n' > "$C/names"
stanza c amd64 1.0 "$(sha_of "$C/cache/c_1.deb")"
expect_seeded "name match is whole-line (substring is not known)" "c_1.0_amd64.deb "
# a name is matched literally: "." is not a regex wildcard
newcase specF; mkdeb a.b_1.deb "a.b|amd64|1.0" A; mkdeb c_1.deb "c|amd64|1.0" C; printf 'axb\nc\n' > "$C/names"
stanza c amd64 1.0 "$(sha_of "$C/cache/c_1.deb")"
expect_seeded "name match is literal (a regex metacharacter is not a wildcard)" "c_1.0_amd64.deb "

# ---- cache directory shapes ------------------------------------------------
newcase empty; echo a > "$C/names"
expect_nothing "empty cache dir"
out_has "empty cache dir: says so" "no cached .debs in"
if [ ! -e "$C/argv" ]; then ok "empty cache dir: apt-cache never invoked"; else bad "empty cache dir: apt-cache never invoked"; fi

newcase fnames
mkdeb "a 1 (x).deb" "a|amd64|1.0" A; echo a > "$C/names"; stanza a amd64 1.0 "$(sha_of "$C/cache/a 1 (x).deb")"
expect_seeded "filename with spaces seeded" "a_1.0_amd64.deb "
newcase fname_tab; mkdeb "$(printf 'a\t1.deb')" "a|amd64|1.0" A; echo a > "$C/names"; stanza a amd64 1.0 "$(sha_of "$C/cache/$(printf 'a\t1.deb')")"
expect_seeded "filename with a TAB is harmless (seeded)" "a_1.0_amd64.deb "
newcase fname_bs; mkdeb 'a\1.deb' "a|amd64|1.0" A; echo a > "$C/names"; stanza a amd64 1.0 "$(sha_of "$C/cache/"'a\1.deb')"
expect_seeded "filename with a backslash is harmless (seeded)" "a_1.0_amd64.deb "
# a newline would corrupt the line-based bookkeeping: skipped, sibling still seeded
newcase fname_nl; mkdeb "$(printf 'a\nb.deb')" "a|amd64|1.0" A; mkdeb c_1.deb "c|amd64|1.0" C; printf 'a\nc\n' > "$C/names"
stanza a amd64 1.0 "$(sha_of "$C/cache/$(printf 'a\nb.deb')")"; stanza c amd64 1.0 "$(sha_of "$C/cache/c_1.deb")"
expect_seeded "filename with a newline skipped, sibling seeded" "c_1.0_amd64.deb "
out_has "newline name: skip diagnostic" "skipping unverified cached package: $C/cache/a"

# ---- non-regular / oversized cache entries -----------------------------------
newcase symlink; mkdir "$C/outside"; printf 'a|amd64|1.0\npayload-A\n' > "$C/outside/a.deb"; ln -s "$C/outside/a.deb" "$C/cache/link.deb"
echo a > "$C/names"; stanza a amd64 1.0 "$(sha_of "$C/outside/a.deb")"
expect_skip "symlink to a verifiable .deb" "$C/cache/link.deb"
newcase dangling; ln -s "$C/nonexistent" "$C/cache/dangling.deb"; echo a > "$C/names"
expect_skip "dangling symlink" "$C/cache/dangling.deb"
newcase zero; ln -s /dev/zero "$C/cache/zero.deb"; mkdeb a_1.deb "a|amd64|1.0" A; echo a > "$C/names"; stanza a amd64 1.0 "$(sha_of "$C/cache/a_1.deb")"
expect_seeded "symlink to /dev/zero skipped, sibling seeded" "a_1.0_amd64.deb "
out_has "zero: skip diagnostic" "skipping unverified cached package: $C/cache/zero.deb"
newcase fifo; mkfifo "$C/cache/z.deb"; mkdeb a_1.deb "a|amd64|1.0" A; echo a > "$C/names"; stanza a amd64 1.0 "$(sha_of "$C/cache/a_1.deb")"
expect_seeded "FIFO named .deb does not hang (bounded run), sibling seeded" "a_1.0_amd64.deb "
out_has "fifo: skip diagnostic" "skipping unverified cached package: $C/cache/z.deb"
newcase dir; mkdir "$C/cache/d.deb"; mkdeb a_1.deb "a|amd64|1.0" A; echo a > "$C/names"; stanza a amd64 1.0 "$(sha_of "$C/cache/a_1.deb")"
expect_seeded "directory named .deb skipped, sibling seeded" "a_1.0_amd64.deb "
# oversized: cap 100 bytes; the big file is otherwise perfectly valid
newcase big; mkdeb big.deb "a|amd64|1.0" "$(printf 'x%.0s' $(seq 1 200))"; echo a > "$C/names"; stanza a amd64 1.0 "$(sha_of "$C/cache/big.deb")"
CASE_MAX=100 expect_skip "oversized file (cap 100 bytes)" "$C/cache/big.deb"
# the index describes exactly the first cap+1 bytes (what a bounded read keeps):
# only the size check stops that truncated copy from being seeded as if verified
newcase big2; mkdeb big.deb "a|amd64|1.0" "$(printf 'x%.0s' $(seq 1 200))"; echo a > "$C/names"
stanza a amd64 1.0 "$(head -c 101 "$C/cache/big.deb" | sha256 | cut -d' ' -f1)"
CASE_MAX=100 expect_skip "oversized file whose first cap+1 bytes match the index" "$C/cache/big.deb"
# a file of exactly the cap is accepted
newcase edge; mkdeb a_1.deb "a|amd64|1.0" A; echo a > "$C/names"; stanza a amd64 1.0 "$(sha_of "$C/cache/a_1.deb")"
CASE_MAX="$(wc -c < "$C/cache/a_1.deb" | tr -d ' ')" expect_seeded "file of exactly the cap is accepted" "a_1.0_amd64.deb "
# default cap is far above a real deb (a ~1 MB file is accepted)
newcase defcap; mkdeb a_1.deb "a|amd64|1.0" "$(head -c 1000000 /dev/zero | tr '\0' 'y')"; echo a > "$C/names"; stanza a amd64 1.0 "$(sha_of "$C/cache/a_1.deb")"
CASE_MAX=default expect_seeded "default size cap accepts a 1 MB file" "a_1.0_amd64.deb "
# unreadable file (a root user reads anything, so this case needs a non-root user)
newcase unread; mkdeb a_1.deb "a|amd64|1.0" A; mkdeb b_1.deb "b|amd64|1.0" B; printf 'a\nb\n' > "$C/names"
stanza a amd64 1.0 "$(sha_of "$C/cache/a_1.deb")"; stanza b amd64 1.0 "$(sha_of "$C/cache/b_1.deb")"; chmod 000 "$C/cache/a_1.deb"
if [ -r "$C/cache/a_1.deb" ]; then echo "skip - unreadable-file case needs a non-root user"; else
  expect_seeded "unreadable file skipped, sibling seeded" "b_1.0_amd64.deb "
  out_has "unreadable: skip diagnostic" "skipping unverified cached package: $C/cache/a_1.deb"
fi
chmod 600 "$C/cache/a_1.deb"

# ---- dpkg-deb metadata -------------------------------------------------------
newcase nometa; mkdeb bad.deb BROKEN X; mkdeb a_1.deb "a|amd64|1.0" A; echo a > "$C/names"
stanza a amd64 1.0 "$(sha_of "$C/cache/a_1.deb")"
expect_seeded "unreadable dpkg-deb metadata skipped, sibling seeded" "a_1.0_amd64.deb "
out_has "unreadable metadata: skip diagnostic" "skipping unverified cached package: $C/cache/bad.deb"
newcase nometa2; mkdeb bad.deb BROKEN X; echo a > "$C/names"
expect_nothing "only an unreadable .deb"
out_has "only an unreadable .deb: says no candidate passed" "no candidate passed the file and metadata checks"
argv_is "only an unreadable .deb: apt-cache never invoked" ""
# Injected metadata is rejected even though the index carries the SAME string
# and the bytes verify: only the charset check stands between it and apt.
# shellcheck disable=SC2016 # literal metacharacters are the point
INJ='1.0;touch$IFS/tmp/x'
newcase inj_ver; mkdeb a_1.deb "a|amd64|$INJ" A; echo a > "$C/names"; stanza a amd64 "$INJ" "$(sha_of "$C/cache/a_1.deb")"
expect_skip "shell metacharacters in the version" "$C/cache/a_1.deb"
newcase inj_sp; mkdeb a_1.deb 'a|amd64|1.0 x' A; echo a > "$C/names"; stanza a amd64 '1.0 x' "$(sha_of "$C/cache/a_1.deb")"
expect_skip "a space in the version" "$C/cache/a_1.deb"
newcase inj_trav; mkdeb a_1.deb 'a|amd64|1.0/../../evil' A; echo a > "$C/names"; stanza a amd64 '1.0/../../evil' "$(sha_of "$C/cache/a_1.deb")"
expect_skip "path traversal in the version" "$C/cache/a_1.deb"
newcase inj_arch; mkdeb a_1.deb 'a|amd64/../x|1.0' A; echo a > "$C/names"; stanza a 'amd64/../x' 1.0 "$(sha_of "$C/cache/a_1.deb")"
expect_skip "path traversal in the architecture" "$C/cache/a_1.deb"

# ---- apt-cache failures: each its own bail ------------------------------------
newcase aptfail; mkdeb a_1.deb "a|amd64|1.0" A; echo a > "$C/names"; stanza a amd64 1.0 "$(sha_of "$C/cache/a_1.deb")"
FAKE_APT_FAIL=pkgnames expect_bail "apt-cache pkgnames fails" "apt-cache pkgnames failed"
FAKE_APT_FAIL=show expect_bail "apt-cache show fails" "apt-cache show failed"
: > "$C/names"
expect_bail "apt-cache pkgnames prints nothing" "apt-cache pkgnames returned nothing"
printf 'a\nBad Name\n' > "$C/names"
expect_bail "apt-cache pkgnames prints an unexpected line" "apt-cache pkgnames returned an unexpected line"
echo a > "$C/names"
stanza a i386 1.0 "$(str_sha q)"   # only an i386 stanza: show has nothing to print for a:amd64
newcase shownone; mkdeb a_1.deb "a|amd64|1.0" A; echo a > "$C/names"; stanza a i386 1.0 "$(sha_of "$C/cache/a_1.deb")"
expect_bail "apt-cache show prints nothing" "apt-cache show returned nothing"

# ---- malformed show output: each rejection decided by its own check ---------------
newcase badshow; mkdeb a_1.deb "a|amd64|1.0" A; echo a > "$C/names"
h="$(sha_of "$C/cache/a_1.deb")"
export FAKE_SHOW_RAW=1
printf 'Package: a\nArchitecture: amd64\nVersion: 1.0\nSHA256: %s' "$h" > "$C/show"
expect_bail "truncated show output (no trailing newline)" "apt-cache show output is truncated"
printf 'Architecture: amd64\nVersion: 1.0\nSHA256: %s\n\n' "$h" > "$C/show"
expect_bail "stanza missing Package" "stanza missing a field"
printf 'Package: a\nVersion: 1.0\nSHA256: %s\n\n' "$h" > "$C/show"
expect_bail "stanza missing Architecture" "stanza missing a field"
printf 'Package: a\nArchitecture: amd64\nSHA256: %s\n\n' "$h" > "$C/show"
expect_bail "stanza missing Version" "stanza missing a field"
printf 'Package: a\nArchitecture: amd64\nVersion: 1.0\n\n' > "$C/show"
expect_bail "stanza missing SHA256" "stanza missing a field"
out_line_is "stanza missing SHA256: exact bail line, no stray ?" "a11y-apt-seed: apt-cache show output rejected (stanza missing a field); seeding nothing"
printf 'Package: a\nArchitecture: amd64\nVersion: 1.0\nSHA256: %s\nwhat is this line\n\n' "$h" > "$C/show"
expect_bail "garbage line in a stanza" "unexpected line"
printf ' orphan continuation\nPackage: a\nArchitecture: amd64\nVersion: 1.0\nSHA256: %s\n\n' "$h" > "$C/show"
expect_bail "continuation line outside a stanza" "continuation line outside a stanza"
printf 'Package: a\nArchitecture: amd64\nVersion: 1.0\nSHA256: %s\n\n' "${h:0:40}" > "$C/show"
expect_bail "short SHA256" "malformed SHA256"
printf 'Package: a\nArchitecture: amd64\nVersion: 1.0\nSHA256: %s0\n\n' "$h" > "$C/show"
expect_bail "long SHA256" "malformed SHA256"
printf 'Package: a\nArchitecture: amd64\nVersion: 1.0\nSHA256: g%s\n\n' "${h:1}" > "$C/show"
expect_bail "non-hex SHA256 (right length)" "malformed SHA256"
printf 'Package: a\nPackage: a\nArchitecture: amd64\nVersion: 1.0\nSHA256: %s\n\n' "$h" > "$C/show"
expect_bail "duplicate Package field" "duplicate Package"
printf 'Package: a\nArchitecture: amd64\nArchitecture: amd64\nVersion: 1.0\nSHA256: %s\n\n' "$h" > "$C/show"
expect_bail "duplicate Architecture field" "duplicate Architecture"
printf 'Package: a\nArchitecture: amd64\nVersion: 1.0\nVersion: 1.0\nSHA256: %s\n\n' "$h" > "$C/show"
expect_bail "duplicate Version field" "duplicate Version"
printf 'Package: a\nArchitecture: amd64\nVersion: 1.0\nSHA256: %s\nSHA256: %s\n\n' "$h" "$h" > "$C/show"
expect_bail "duplicate SHA256 field" "duplicate SHA256"
unset FAKE_SHOW_RAW

# ---- ambiguity, repeats, local install records --------------------------------
newcase ambig; mkdeb a_1.deb "a|amd64|1.0" A; echo a > "$C/names"
stanza a amd64 1.0 "$(sha_of "$C/cache/a_1.deb")"; stanza a amd64 1.0 "$(str_sha y)"
expect_bail "same pkg/arch/version with two different SHA256s" "ambiguous SHA256"
# the bail reason echoes index text: characters outside a safe set are masked
newcase ambig2; mkdeb a_1.deb "a|amd64|1.0" A; echo a > "$C/names"
stanza a amd64 '1.0<tag>' "$(str_sha 1)"; stanza a amd64 '1.0<tag>' "$(str_sha 2)"
expect_bail "ambiguity with hostile version text" "ambiguous SHA256"
out_lacks "bail reason does not echo '<tag>' raw" "<tag>"
newcase repeat; mkdeb a_1.deb "a|amd64|1.0" A; echo a > "$C/names"
stanza a amd64 1.0 "$(sha_of "$C/cache/a_1.deb")"; stanza a amd64 1.0 "$(sha_of "$C/cache/a_1.deb")"
expect_seeded "the same stanza listed twice (two repositories) is not ambiguous" "a_1.0_amd64.deb "
# apt-cache show also prints the dpkg status record of an installed package: it
# has a Status: field and no SHA256, and must be ignored without voiding the batch.
newcase status; mkdeb a_1.deb "a|amd64|1.0" A; echo a > "$C/names"
printf 'Package: a\nStatus: install ok installed\nArchitecture: amd64\nVersion: 1.0\nDescription: x\n\n' >> "$C/show"
stanza a amd64 1.0 "$(sha_of "$C/cache/a_1.deb")"
expect_seeded "dpkg Status stanza (no SHA256) ignored, index stanza used" "a_1.0_amd64.deb "

# ---- hashing -------------------------------------------------------------------
newcase hash; mkdeb a_1.deb "a|amd64|1.0" A; mkdeb b_1.deb "b|amd64|1.0" B; printf 'a\nb\n' > "$C/names"
stanza a amd64 1.0 "$(sha_of "$C/cache/a_1.deb")"; stanza b amd64 1.0 "$(sha_of "$C/cache/b_1.deb")"
expect_seeded "two matching debs seeded (baseline for the hashing cases)" "a_1.0_amd64.deb b_1.0_amd64.deb "
FAKE_SHA_MODE=fail expect_bail "sha256sum fails" "sha256sum failed"
FAKE_SHA_MODE=garbage expect_bail "sha256sum prints a malformed line" "sha256sum output is not the expected shape"
# one candidate: the line COUNT is right (1), so only the shape check can reject the garbage line
newcase hash1; mkdeb a_1.deb "a|amd64|1.0" A; echo a > "$C/names"; stanza a amd64 1.0 "$(sha_of "$C/cache/a_1.deb")"
FAKE_SHA_MODE=garbage expect_bail "sha256sum prints one malformed line (right count)" "sha256sum output is not the expected shape"
newcase hash2; mkdeb a_1.deb "a|amd64|1.0" A; mkdeb b_1.deb "b|amd64|1.0" B; printf 'a\nb\n' > "$C/names"
stanza a amd64 1.0 "$(sha_of "$C/cache/a_1.deb")"; stanza b amd64 1.0 "$(sha_of "$C/cache/b_1.deb")"
FAKE_SHA_MODE=empty expect_bail "sha256sum prints nothing" "sha256sum output is not the expected shape"
FAKE_SHA_MODE=short expect_bail "sha256sum drops a line (well-shaped, wrong count)" "sha256sum output is not the expected shape"
# right count and shape but naming indexes that do not exist: nothing may be
# seeded for a package the index does not describe (empty hash == empty index entry)
newcase hashnames; mkdeb a_1.deb "a|amd64|1.0" A; echo a > "$C/names"; stanza a amd64 2.0 "$(str_sha q)"
FAKE_SHA_MODE=misnamed expect_skip "sha256sum names the wrong indexes; no index entry either" "$C/cache/a_1.deb"

# ---- environment ---------------------------------------------------------------
newcase mktemp; mkdeb a_1.deb "a|amd64|1.0" A; echo a > "$C/names"; stanza a amd64 1.0 "$(sha_of "$C/cache/a_1.deb")"
FAKE_MKTEMP_FAIL=1 expect_bail "mktemp fails" "cannot create a private work dir"
# a planned bail is an Actions annotation under GITHUB_ACTIONS, plain text otherwise
newcase gha; mkdeb a_1.deb "a|amd64|1.0" A; echo a > "$C/names"; stanza a amd64 1.0 "$(sha_of "$C/cache/a_1.deb")"
FAKE_APT_FAIL=show expect_bail "bail without GITHUB_ACTIONS" "a11y-apt-seed: apt-cache show failed; seeding nothing"
out_lacks "bail without GITHUB_ACTIONS is plain text" "::warning::"
CASE_GHA=1 FAKE_APT_FAIL=show expect_bail "bail under GITHUB_ACTIONS" "::warning::a11y-apt-seed: apt-cache show failed; seeding nothing"
newcase gha2; mkdeb bad.deb BROKEN X; echo a > "$C/names"
CASE_GHA=1 expect_nothing "no-candidate exit under GITHUB_ACTIONS"
out_has "no-candidate exit is an annotation under GITHUB_ACTIONS" "::warning::a11y-apt-seed: no candidate passed"
# per-file skips stay plain text even under Actions (stale cached versions skip on every run)
newcase gha3; mkdeb a_1.deb "a|amd64|1.0" A; echo a > "$C/names"; stanza a amd64 1.0 "$(str_sha x)"
CASE_GHA=1 expect_skip "per-file skip under GITHUB_ACTIONS" "$C/cache/a_1.deb"
out_lacks "per-file skip is not an annotation" "::warning::"

echo "-- $pass passed, $fail failed"
[ "$fail" -eq 0 ]
