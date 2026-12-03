#!/usr/bin/env python3
"""Assign top-level Go tests to the partitioned CI shards by measured duration (#3664).

The Test Shard job in .github/workflows/ci.yml splits each partitioned base
(api / rule / maintenance) into "<base>-<n>" shards. Instead of round-robin by
count, this packs tests by longest-processing-time (LPT): sort tests by median
duration descending (ties by name), give each to the currently lightest bucket
(ties to the lowest index). Durations come from ci/go-test-durations.json
(refresh: scripts/refresh-go-test-durations.py). A test missing from that file
gets the package's `default_s` and still lands in exactly one bucket, so a new
test never needs a data refresh to run. The result is a pure function of the
test names in the tree plus the data file: deterministic and reviewable.

Single source of truth: the bucket count of a base is the number of "<base>-<n>"
entries in the full-matrix `test_matrix=` line of ci.yml, and its package
directory comes from the SHARDS map in the "Resolve shard package list" step;
this script parses both, so they cannot drift from the workflow.

Usage:
  go-shard-pack.py run <base>-<n>   print the -run regex for that bucket
  go-shard-pack.py report           print per-bucket counts and predicted seconds
  go-shard-pack.py check            exit 1 unless every test lands in exactly one
                                    bucket and matrix/data are consistent
  go-shard-pack.py names <base>     print the base's extracted test names, one per
                                    line (the ONE extraction implementation; the
                                    guard scripts call this, none re-implements it)
Env: GO_SHARD_ROOT (repo root), GO_SHARD_CI_YML, GO_SHARD_DURATIONS override the
default locations (used by the guard's self-test fixtures).
"""
import json
import math
import os
import re
import sys
from pathlib import Path

ROOT = Path(os.environ.get("GO_SHARD_ROOT") or Path(__file__).resolve().parent.parent)
CI_YML = Path(os.environ.get("GO_SHARD_CI_YML") or ROOT / ".github/workflows/ci.yml")
DURATIONS = Path(os.environ.get("GO_SHARD_DURATIONS") or ROOT / "ci/go-test-durations.json")
FLOOR_S = 0.01  # keeps zero-cost tests spreading across buckets instead of piling on one
# A top-level test declaration, Go's own identifier rule: the name is
# Test|Example|Fuzz plus any run of Unicode letters/digits/underscore (\w is
# Unicode-aware for str patterns) and must END at `(` (or `[`, generic type
# params). A bare `Test` is a valid name. `go test` ignores a name whose rune
# after the prefix is lowercase (`Testing`), so the extractor does too.
DECL_START_RE = re.compile(r"^func[ \t]+(?:Test|Example|Fuzz)", re.M)
FUNC_RE = re.compile(r"^func[ \t]+((?:Test|Example|Fuzz)\w*)[ \t]*[(\[]", re.M)
PREFIX_RE = re.compile(r"(?:Test|Example|Fuzz)")
BASES = ("api", "rule", "maintenance")


def die(msg):
    print(f"go-shard-pack: {msg}", file=sys.stderr)
    sys.exit(1)


def matrix_shards(text):
    """Shard names from the full (code-changed) test_matrix line: the one with the most shards."""
    best = []
    for m in re.finditer(r"test_matrix=\{\"shard\":\[([^\]]*)\]\}", text):
        names = re.findall(r'"([^"]+)"', m.group(1))
        if len(names) > len(best):
            best = names
    if not best:
        die(f"no test_matrix=... line found in {CI_YML}")
    return best


def bucket_counts(shards):
    counts = {}
    for b in BASES:
        idx = sorted(int(m.group(1)) for s in shards if (m := re.fullmatch(re.escape(b) + r"-(\d+)", s)))
        if not idx:
            die(f"matrix has no {b}-<n> shard")
        if idx != list(range(1, len(idx) + 1)):
            die(f"matrix {b}-<n> shards are not contiguous from 1: {idx}")
        counts[b] = len(idx)
    return counts


def shard_dirs(text):
    dirs = {}
    for b in BASES:
        m = re.search(r"^\s*\[" + b + r"\]=\"([^\"]+)\"", text, re.M)
        if not m:
            die(f"SHARDS map in {CI_YML} has no [{b}] entry")
        if " " in m.group(1):
            die(f"partitioned base {b} must map to ONE directory, got {m.group(1)!r}")
        dirs[b] = m.group(1)
    return dirs


def is_test_name(name):
    """Go rule: after the prefix, the next rune must not be a lowercase letter."""
    rest = name[len(PREFIX_RE.match(name).group(0)):]
    return not rest[:1].islower()


def test_names(directory):
    names = set()
    for f in sorted((ROOT / directory).rglob("*_test.go")):
        text = f.read_text(encoding="utf-8", errors="replace")
        captured = {m.start() for m in FUNC_RE.finditer(text)}
        for m in DECL_START_RE.finditer(text):
            if m.start() not in captured:
                line = text[m.start():text.find("\n", m.start())]
                die(f"{f}: cannot extract a complete test name from {line!r}; "
                    f"the name must end at '(' or '['")
        names.update(n for n in FUNC_RE.findall(text) if is_test_name(n))
    names.discard("TestMain")
    return sorted(names)


def load_durations():
    try:
        data = json.loads(DURATIONS.read_text())["packages"]
    except (OSError, ValueError, KeyError, TypeError) as e:
        die(f"cannot load durations from {DURATIONS}: {type(e).__name__}: {e}")
    if not isinstance(data, dict):
        die(f"{DURATIONS}: 'packages' must be an object")

    def check_num(where, v):
        if isinstance(v, bool) or not isinstance(v, (int, float)) or not math.isfinite(v) or v < 0:
            die(f"{DURATIONS}: {where} must be a finite number >= 0, got {v!r}")

    for b, d in data.items():
        if not isinstance(d, dict):
            die(f"{DURATIONS}: packages.{b} must be an object")
        for k in ("default_s", "overhead_s"):
            if k in d:
                check_num(f"packages.{b}.{k}", d[k])
        tests = d.get("tests", {})
        if not isinstance(tests, dict):
            die(f"{DURATIONS}: packages.{b}.tests must be an object")
        for n, v in tests.items():
            check_num(f"packages.{b}.tests.{n}", v)
    return data


def pack(names, base_data, buckets):
    default = float(base_data.get("default_s", FLOOR_S))
    tests = base_data.get("tests", {})
    weight = {n: max(float(tests.get(n, default)), FLOOR_S) for n in names}
    load = [0.0] * buckets
    members = [[] for _ in range(buckets)]
    for n in sorted(names, key=lambda n: (-weight[n], n)):
        i = min(range(buckets), key=lambda k: (load[k], k))
        members[i].append(n)
        load[i] += weight[n]
    return members, load


def plan():
    text = CI_YML.read_text()
    counts = bucket_counts(matrix_shards(text))
    dirs = shard_dirs(text)
    data = load_durations()
    out = {}
    for b in BASES:
        if b not in data:
            die(f"{DURATIONS} has no data for {b}")
        names = test_names(dirs[b])
        if not names:
            die(f"no tests found under {dirs[b]}")
        members, load = pack(names, data[b], counts[b])
        out[b] = (names, members, load, data[b])
    return out


def regex(members):
    return "^(" + "|".join(re.escape(n) for n in sorted(members)) + ")$"


def main(argv):
    cmd = argv[0] if argv else ""
    if cmd == "run" and len(argv) == 2:
        m = re.fullmatch(r"(\w+)-(\d+)", argv[1])
        if not m or m.group(1) not in BASES:
            die(f"unknown partitioned shard {argv[1]!r}")
        members = plan()[m.group(1)][1]
        i = int(m.group(2)) - 1
        if not 0 <= i < len(members) or not members[i]:
            die(f"empty or out-of-range partition for {argv[1]}")
        print(regex(members[i]))
    elif cmd == "names" and len(argv) == 2:
        if argv[1] not in BASES:
            die(f"unknown partitioned base {argv[1]!r}")
        text = CI_YML.read_text()
        print("\n".join(test_names(shard_dirs(text)[argv[1]])))
    elif cmd == "report" and len(argv) == 1:
        for b, (names, members, load, d) in plan().items():
            print(f"{b}: {len(names)} tests, {len(load)} buckets, overhead ~{d.get('overhead_s', 0)}s")
            for i, (mem, l) in enumerate(zip(members, load), 1):
                print(f"  {b}-{i}: {len(mem):4d} tests  predicted {l:7.1f}s")
    elif cmd == "check" and len(argv) == 1:
        bad = 0
        for b, (names, members, load, _d) in plan().items():
            seen = {}
            for i, mem in enumerate(members, 1):
                if not mem:
                    print(f"FAIL: {b}-{i} is empty"); bad += 1
                for n in mem:
                    if n in seen:
                        print(f"FAIL: {n} in both {b}-{seen[n]} and {b}-{i}"); bad += 1
                    seen[n] = i
            for n in names:
                if n not in seen:
                    print(f"FAIL: {n} ({b}) is in no bucket"); bad += 1
            extra = set(seen) - set(names)
            for n in sorted(extra):
                print(f"FAIL: {n} ({b}) bucketed but not declared"); bad += 1
            # The emitted regex must select exactly the bucket: no member lost to
            # a malformed alternation, none matching a different bucket.
            for i, mem in enumerate(members, 1):
                rx = re.compile(regex(mem))
                hit = {n for n in names if rx.search(n)}
                if hit != set(mem):
                    print(f"FAIL: {b}-{i} regex selects {sorted(hit ^ set(mem))[:3]} wrongly"); bad += 1
            print(f"{b}: {len(names)} tests -> {len(members)} buckets, each in exactly one" if not bad else f"{b}: FAILED")
        sys.exit(1 if bad else 0)
    else:
        print(__doc__, file=sys.stderr)
        sys.exit(2)


if __name__ == "__main__":
    main(sys.argv[1:])
