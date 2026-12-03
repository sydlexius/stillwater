#!/bin/bash
# a11y-apt-seed.sh -- seed apt's archive from the restored a11y .deb cache, but
# ONLY .debs whose name + architecture + version + SHA256 match the freshly
# updated, signed apt index (#3666).
#
# Usage: a11y-apt-seed.sh <cache_dir> [<archive_dir>]
#   cache_dir    user-owned directory holding the restored .debs
#   archive_dir  where verified .debs are copied (default /var/cache/apt/archives)
# Env: A11Y_APT_SEED_SUDO  prefix for the privileged copy (default "sudo"; the
#      self-test sets it to "" to run unprivileged).
#      A11Y_APT_SEED_MAX_BYTES  largest cached .deb accepted (default 209715200,
#      200 MiB: the largest .deb in the Playwright closure is a few MB, so this
#      is far above any real package yet bounds what a poisoned cache can make
#      the copy write; the self-test lowers it).
#
# WHY THIS IS A TRUST BOUNDARY. apt checks only the SIZE of a .deb already in
# its archive, so a seeded file is installed as root without its hash being
# looked at again. Anything that lands in the archive here must therefore have
# been proven identical to what the signed index describes.
#
# FAIL CLOSED. The script never exits non-zero because verification failed, and
# it never seeds a file it could not verify: the caller continues to a normal
# network install either way. Specifically:
#   - GLOBAL failure => seed NOTHING (say why, exit 0; under GitHub Actions the
#     reason is a ::warning:: annotation so a seeder that quietly stopped
#     working is visible): `apt-cache` failing or
#     printing nothing, output that is truncated (no trailing newline), a
#     stanza missing Package/Architecture/Version/SHA256, a duplicated field, a
#     line that is neither `Key: value`, a continuation, nor blank, a SHA256
#     that is not 64 lowercase hex, the same pkg/arch/version listed with two
#     different SHA256s (ambiguous), or a failed or wrongly shaped hashing pass.
#   - PER-FILE failure => that file is skipped with "skipping unverified cached
#     package: <path>" (plain text even under Actions: stale cached versions
#     skip on every run): not a regular file or a symlink (a FIFO would hang the
#     read, a link to /dev/zero would never end), larger than the size cap, a
#     name containing a newline (the cand.tsv / verified bookkeeping is
#     newline-delimited, so one would corrupt it; a TAB or backslash is
#     harmless), unreadable or malformed dpkg-deb metadata, a package the index
#     does not know, a version/architecture the index does not list, or a
#     SHA256 mismatch.
# Nothing is copied until every check has finished (two phases), and each file
# is first copied (bounded to the size cap) into a private temp dir; its
# metadata AND hash are taken from that private copy and the same copy is what
# gets installed, so the cache directory cannot change between the check and the
# use. The destination NAME is built from the VERIFIED package, version and
# architecture exactly as apt names archive files (epoch ':' -> %3a), never from
# the cache file's own name: apt checks only the size of a file already in its
# archive, so a verified OLDER .deb under the candidate's file name would
# otherwise be installed as a signed downgrade.
#
# COST. ONE `apt-cache pkgnames`, ONE `apt-cache show` for every package, ONE
# sha256sum pass; only dpkg-deb runs once per file (a cheap local read).
set -euo pipefail

if [ "$#" -lt 1 ] || [ "$#" -gt 2 ]; then
  echo "usage: a11y-apt-seed.sh <cache_dir> [<archive_dir>]" >&2
  exit 2
fi
cache_dir="$1"
archive_dir="${2:-/var/cache/apt/archives}"
sudo_cmd="${A11Y_APT_SEED_SUDO-sudo}"
TAB=$'\t'

max_bytes="${A11Y_APT_SEED_MAX_BYTES:-209715200}"

say() { echo "a11y-apt-seed: $*"; }
# An annotation under GitHub Actions, plain text elsewhere.
warn() {
  if [ -n "${GITHUB_ACTIONS:-}" ]; then echo "::warning::a11y-apt-seed: $1"; else say "$1"; fi
}
# Global failure: seed nothing (the safe state), let the caller do a normal
# install, but make it visible.
bail() { warn "$1; seeding nothing"; exit 0; }
skip() { echo "skipping unverified cached package: $1"; }

debs=()
for f in "$cache_dir"/*.deb; do
  [ -e "$f" ] || [ -L "$f" ] || continue   # an unmatched glob; a dangling link is kept so it is reported
  debs+=("$f")
done
if [ "${#debs[@]}" -eq 0 ]; then
  say "no cached .debs in $cache_dir"
  exit 0
fi

work=$(mktemp -d) || bail "cannot create a private work dir"
trap 'rm -rf -- "$work"' EXIT
# (mktemp -d creates the directory 0700.)

# ---- phase 1a: private copy + metadata of every candidate ----------------------
# cand.tsv: idx TAB pkg TAB arch TAB version TAB original-path
: > "$work/cand.tsv"
idx=0
for f in "${debs[@]}"; do
  # Only a regular, non-symlink file is ever opened: a FIFO would hang the read
  # and a link to a device would never end.
  if [ ! -f "$f" ] || [ -L "$f" ]; then skip "$f"; continue; fi
  case "$f" in
    *$'\n'*) skip "$f"; continue ;;
  esac
  idx=$((idx + 1))
  priv="$work/$idx.deb"
  # Read at most cap+1 bytes, so even a file swapped after the checks above
  # cannot fill the disk; an over-cap copy is skipped.
  if ! { head -c "$((max_bytes + 1))" < "$f" > "$priv"; } 2>/dev/null; then skip "$f"; continue; fi
  priv_size=$(wc -c < "$priv")
  if [ "$((priv_size))" -gt "$((max_bytes))" ]; then skip "$f"; continue; fi
  # shellcheck disable=SC2016 # dpkg-deb format string, not shell
  if ! meta=$(dpkg-deb -W --showformat='${Package}\t${Architecture}\t${Version}\n' "$priv" 2>/dev/null); then
    skip "$f"; continue
  fi
  # Exactly one line of exactly three non-empty, charset-checked fields.
  if ! [[ "$meta" =~ ^([a-z0-9][a-z0-9.+-]*)$TAB([a-z0-9][a-z0-9-]*)$TAB([A-Za-z0-9][A-Za-z0-9.+~:-]*)$ ]]; then
    skip "$f"; continue
  fi
  printf '%s\t%s\t%s\t%s\t%s\n' "$idx" "${BASH_REMATCH[1]}" "${BASH_REMATCH[2]}" "${BASH_REMATCH[3]}" "$f" >> "$work/cand.tsv"
done
if [ ! -s "$work/cand.tsv" ]; then
  warn "no candidate passed the file and metadata checks; seeding nothing"
  exit 0
fi

# ---- phase 1b: ONE apt-cache pkgnames + ONE apt-cache show ---------------------
# `show` aborts (exit 100) on a name the index does not know, which would void
# the whole batch for one stale package. Filter candidates by the index's own
# name list first, so an unknown package is a per-file skip and the rest are
# still verified.
apt-cache pkgnames > "$work/names.txt" 2>/dev/null || bail "apt-cache pkgnames failed"
[ -s "$work/names.txt" ] || bail "apt-cache pkgnames returned nothing"
if grep -qv '^[a-z0-9][a-z0-9.+-]*$' "$work/names.txt"; then
  bail "apt-cache pkgnames returned an unexpected line"
fi

specs=""
while IFS="$TAB" read -r _ pkg arch _; do
  if grep -qxF -- "$pkg" "$work/names.txt"; then
    specs="$specs$pkg:$arch"$'\n'
  fi
done < "$work/cand.tsv"
: > "$work/index.tsv"
if [ -z "$specs" ]; then
  say "no cached package is known to the apt index"
else
  show_args=()
  while IFS= read -r s; do show_args+=("$s"); done < <(printf '%s' "$specs" | sort -u)
  apt-cache show "${show_args[@]}" > "$work/show.txt" 2>/dev/null || bail "apt-cache show failed"
  [ -s "$work/show.txt" ] || bail "apt-cache show returned nothing"
  # A truncated stream does not end in a newline.
  [ "$(tail -c1 "$work/show.txt" | od -An -c | tr -d ' ')" = '\n' ] || bail "apt-cache show output is truncated"

  # Stanzas -> index.tsv (pkg arch version sha256), strict (see the header). A
  # stanza carrying a dpkg `Status:` field is the local install record, not an
  # index entry: ignored (ignoring can only reduce matches, never add one).
  if ! awk '
    function die(m) { bad = m; print m > "/dev/stderr"; exit 1 }
    function reset() { inst = 0; status = 0; pkg = ""; arch = ""; ver = ""; sha = "" }
    function flush(   key) {
      if (!inst) return
      if (status) { reset(); return }
      if (pkg == "" || arch == "" || ver == "" || sha == "") { die("stanza missing a field") }
      if (length(sha) != 64 || sha ~ /[^0-9a-f]/) { die("malformed SHA256") }
      key = pkg "\t" arch "\t" ver
      if ((key in seen) && seen[key] != sha) { die("ambiguous SHA256 for " key) }
      if (!(key in seen)) print key "\t" sha
      seen[key] = sha
      reset()
    }
    BEGIN { reset() }
    /^$/ { flush(); next }
    /^[ \t]/ { if (!inst) { die("continuation line outside a stanza") } next }
    /^[A-Za-z0-9][A-Za-z0-9-]*:/ {
      inst = 1
      name = $0; sub(/:.*/, "", name)
      val = $0; sub(/^[^:]*: ?/, "", val)
      if (name == "Package")           { if (pkg != "")  { die("duplicate Package") } pkg = val }
      else if (name == "Architecture") { if (arch != "") { die("duplicate Architecture") } arch = val }
      else if (name == "Version")      { if (ver != "")  { die("duplicate Version") } ver = val }
      else if (name == "SHA256")       { if (sha != "")  { die("duplicate SHA256") } sha = val }
      else if (name == "Status")       { status = 1 }
      next
    }
    { die("unexpected line") }
    # `exit` in a rule lands here with bad set (already reported by die()).
    END { if (bad != "") exit 1; flush() }
  ' "$work/show.txt" > "$work/index.tsv" 2> "$work/awk.err"; then
    bail "apt-cache show output rejected ($(head -n1 "$work/awk.err" | tr -c '[:alnum:] .:_+~/=\n-' '?'))"
  fi
fi

# ---- phase 1c: ONE hashing pass over the private copies ------------------------
hash_args=()
while IFS="$TAB" read -r i _; do hash_args+=("$i.deb"); done < "$work/cand.tsv"
hashes=$(cd "$work" && sha256sum -- "${hash_args[@]}") || bail "sha256sum failed"
# Exactly "<64 hex>  <idx>.deb", one line per candidate.
if [ "$(printf '%s\n' "$hashes" | wc -l | tr -d ' ')" != "${#hash_args[@]}" ] \
  || printf '%s\n' "$hashes" | grep -qvE '^[0-9a-f]{64}  [0-9]+\.deb$'; then
  bail "sha256sum output is not the expected shape"
fi

# ---- phase 2: verify each candidate, then copy only the verified ones ----------
# verified: idx TAB pkg TAB arch TAB version (the destination name comes from
# these, never from the cache file's name).
verified=""
while IFS="$TAB" read -r i pkg arch ver f; do
  got=$(printf '%s\n' "$hashes" | sed -n "s/^\([0-9a-f]\{64\}\)  $i\.deb\$/\1/p")
  want=$(awk -F'\t' -v p="$pkg" -v a="$arch" -v v="$ver" '$1 == p && $2 == a && $3 == v { print $4 }' "$work/index.tsv")
  # index.tsv holds at most one hash per pkg/arch/version (the awk step
  # collapses identical repeats and rejects conflicting ones), so `want` is
  # empty (unknown) or exactly one hash; non-empty `want` equal to `got` also
  # makes `got` non-empty.
  if [ -n "$want" ] && [ "$got" = "$want" ]; then
    verified="$verified$i$TAB$pkg$TAB$arch$TAB$ver"$'\n'
  else
    skip "$f"
  fi
done < "$work/cand.tsv"

n=0
while IFS="$TAB" read -r i pkg arch ver; do
  [ -n "$i" ] || continue
  dest="${pkg}_${ver//:/%3a}_${arch}.deb"
  # shellcheck disable=SC2086 # $sudo_cmd is intentionally empty or one word
  $sudo_cmd cp -- "$work/$i.deb" "$archive_dir/$dest"
  n=$((n + 1))
done <<< "$verified"
say "seeded $n of ${#debs[@]} cached packages"
