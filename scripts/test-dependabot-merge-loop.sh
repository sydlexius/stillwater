#!/usr/bin/env bash
# test-dependabot-merge-loop.sh -- behavioural test of the arm loop in
# .github/workflows/dependabot-merge.yml (#3651).
#
# The step's `run:` block is extracted from the YAML at test time (so it cannot
# drift) and executed against a fake `gh` and `sleep` on PATH. Each case scripts
# the per-call output/exit code of `gh pr merge` and asserts on the log lines,
# the recorded call sequence and the exit code. test-dependabot-merge-
# classifiers.sh pins the classifier functions; this pins how the loop uses them.
#
# Run: bash scripts/test-dependabot-merge-loop.sh
# Set WF to point at a scratch copy of the workflow (teeth checks).

set -uo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
WF="${WF:-$ROOT/.github/workflows/dependabot-merge.yml}"
[ -f "$WF" ] || { echo "FATAL: $WF not found" >&2; exit 1; }

WORK="$(mktemp -d)"
trap 'rm -rf "$WORK"' EXIT
mkdir -p "$WORK/bin"

# The sweep step is the one whose env block carries NUMBERS; take its `run: |`
# body (indented 10) up to the next less-indented line, and dedent.
awk '
  /NUMBERS: \$\{\{ steps\.candidates\.outputs\.numbers \}\}/ { seen=1; next }
  seen && !on && /^        run: \|$/ { on=1; next }
  on {
    if ($0 ~ /^ *$/) { print ""; next }
    if ($0 !~ /^          /) exit
    sub(/^          /, ""); print
  }
' "$WF" > "$WORK/step.sh"
[ -s "$WORK/step.sh" ] || { echo "FATAL: could not extract the sweep step from $WF" >&2; exit 1; }

cat > "$WORK/bin/sleep" <<'FAKE'
#!/usr/bin/env bash
echo "sleep $*" >> "$FAKE_DIR/calls.log"
FAKE

# Fake gh. mergeStateStatus polls read FAKE_DIR/states line by line (last line
# repeats); `--json state` reads FAKE_DIR/pr_state; `pr merge` call N reads
# FAKE_DIR/merge.N (first line = exit code, rest = stderr text).
cat > "$WORK/bin/gh" <<'FAKE'
#!/usr/bin/env bash
echo "gh $*" >> "$FAKE_DIR/calls.log"
case "$1 $2" in
  "api repos/"*)
    case "$*" in
      *update-branch*) echo "UPDATE-BRANCH $*" >> "$FAKE_DIR/calls.log"; exit 0 ;;
      *reviews*) echo '[{"user":{"login":"bot"},"submitted_at":"2026-01-01T00:00:00Z","state":"APPROVED"}]'; exit 0 ;;
    esac ;;
  "api -X") echo "UPDATE-BRANCH $*" >> "$FAKE_DIR/calls.log"; exit 0 ;;
  "pr view")
    case "$*" in
      *mergeStateStatus*)
        n=$(cat "$FAKE_DIR/statei" 2>/dev/null || echo 0); n=$((n + 1)); echo "$n" > "$FAKE_DIR/statei"
        v=$(sed -n "${n}p" "$FAKE_DIR/states"); [ -n "$v" ] || v=$(tail -1 "$FAKE_DIR/states")
        echo "$v"; exit 0 ;;
      *state*) cat "$FAKE_DIR/pr_state"; exit 0 ;;
    esac ;;
  "pr merge")
    # Pin the exact argv: a dropped --auto (the round-1 direct-merge defect),
    # --delete-branch or --squash must fail the case, not pass silently.
    [ "$*" = "pr merge 7 --repo o/r --squash --delete-branch --auto" ] \
      || { echo "FAKE: unexpected merge argv: $*" >&2; exit 97; }
    n=$(cat "$FAKE_DIR/mergei" 2>/dev/null || echo 0); n=$((n + 1)); echo "$n" > "$FAKE_DIR/mergei"
    f="$FAKE_DIR/merge.$n"
    [ -f "$f" ] || { echo "FAKE: no scripted merge response $n" >&2; exit 99; }
    rc=$(head -1 "$f"); tail -n +2 "$f" >&2; exit "$rc" ;;
esac
echo "FAKE gh: unhandled $*" >&2; exit 98
FAKE
chmod +x "$WORK/bin/gh" "$WORK/bin/sleep"

CLEAN='GraphQL: Pull request Pull request is in clean status (enablePullRequestAutoMerge)'
INPROG='GraphQL: Merge already in progress (mergePullRequest)'
# shellcheck disable=SC2016  # literal backticks are the gh message under test
WFREF='refusing to allow a Personal Access Token to create or update workflow `.github/workflows/x.yml` without `workflows` permission'
TRANS='GraphQL: Base branch was modified. Review and try the merge again. (mergePullRequest)'
UNKNOWN='GraphQL: Something unexpected and permanent (enablePullRequestAutoMerge)'

pass=0
fail=0
OUT="" CALLS="" RC=0 CASE=""

# run_case <name> <states-csv> <pr-state> <merge response "rc|text">...
run_case() {
  local name="$1" states="$2" prstate="$3" i=0 r
  shift 3
  export FAKE_DIR="$WORK/case-$name"
  rm -rf "$FAKE_DIR"; mkdir -p "$FAKE_DIR"
  tr ',' '\n' <<< "$states" > "$FAKE_DIR/states"
  echo "$prstate" > "$FAKE_DIR/pr_state"
  for r in "$@"; do
    i=$((i + 1))
    { echo "${r%%|*}"; printf '%s\n' "${r#*|}"; } > "$FAKE_DIR/merge.$i"
  done
  RC=0
  PATH="$WORK/bin:$PATH" GH_TOKEN=x UPDATE_TOKEN=pat REPO=o/r EVENT=push NUMBERS=7 \
    GITHUB_OUTPUT=/dev/null bash "$WORK/step.sh" > "$FAKE_DIR/out.log" 2>&1 || RC=$?
  OUT="$(cat "$FAKE_DIR/out.log")"
  CALLS="$(cat "$FAKE_DIR/calls.log")"
}

ok() { pass=$((pass + 1)); }
bad() {
  fail=$((fail + 1))
  echo "FAIL: [$CASE] $1"
  echo "--- output:"; echo "$OUT"; echo "--- calls:"; echo "$CALLS"; echo "---"
}
want_rc() { if [ "$RC" -eq "$1" ]; then ok; else bad "exit $RC, want $1"; fi; }
want_out() { if grep -qF -- "$1" <<< "$OUT"; then ok; else bad "output lacks: $1"; fi; }
no_out() { if grep -qF -- "$1" <<< "$OUT"; then bad "output has unexpected: $1"; else ok; fi; }
# want_n <fixed-string> <count>: occurrences in the recorded call log
want_n() {
  local n
  n=$(grep -cF -- "$1" <<< "$CALLS" || true)
  if [ "$n" -eq "$2" ]; then ok; else bad "calls: '$1' x$n, want x$2"; fi
}

# 1. clean, retry merges it outright (PR now MERGED): notice, no update-branch.
CASE=clean-then-retry-merges
run_case "$CASE" BLOCKED MERGED "1|$CLEAN" "0|"
want_rc 0; want_n "gh pr merge" 2; want_n "UPDATE-BRANCH" 0
want_out "::notice::PR #7 is merged"; no_out "Auto-merge armed"; no_out "::error::"

# 2. clean, retry arms (PR still OPEN, re-polled state BEHIND): the existing
#    post-arm path runs (re-poll, then update-branch).
CASE=clean-then-retry-arms
run_case "$CASE" BLOCKED,BEHIND OPEN "1|$CLEAN" "0|"
want_rc 0; want_n "gh pr merge" 2; want_n "UPDATE-BRANCH" 1
want_out "Auto-merge armed on PR #7"; want_out "merge state after retry: BEHIND"

# 2b. transient, then armed while BEHIND, with no clean refusal involved: the
#     RETRIED flag set by the transient branch alone must trigger the re-poll and
#     update-branch (the #3592 symptom: armed, BEHIND, green job, no update).
CASE=transient-then-armed-behind
run_case "$CASE" BLOCKED,BEHIND OPEN "1|$TRANS" "0|"
want_rc 0; want_n "gh pr merge" 2; want_n "UPDATE-BRANCH" 1; want_n "sleep 10" 1
want_n "json state" 0; want_out "merge state after retry: BEHIND"

# 3. clean on the third attempt, after two transients: still gets its retry.
CASE=clean-on-attempt-3
run_case "$CASE" BLOCKED,CLEAN,CLEAN MERGED "1|$TRANS" "1|$TRANS" "1|$CLEAN" "0|"
want_rc 0; want_n "gh pr merge" 4; want_out "::notice::PR #7 is merged"; no_out "::error::"

# 4. clean twice: warning, job stays green, exactly one extra call.
CASE=clean-twice
run_case "$CASE" BLOCKED OPEN "1|$CLEAN" "1|$CLEAN"
want_rc 0; want_n "gh pr merge" 2
want_out "::warning::PR #7 was refused auto-merge as already clean on both the arm call and its retry"; want_out "merge it by hand"; no_out "::error::"

# 5. clean, then the retry hits a transient and recovers.
CASE=clean-then-transient-then-ok
run_case "$CASE" BLOCKED,BLOCKED OPEN "1|$CLEAN" "1|$TRANS" "0|"
want_rc 0; want_n "gh pr merge" 3; want_n "sleep 10" 1; want_out "Auto-merge armed on PR #7"
want_out "Arm attempt 1/3"; no_out "::error::"

# 6. merge-in-progress on the arm call and on the clean retry: notice.
CASE=in-progress-on-arm
run_case "$CASE" BLOCKED OPEN "1|$INPROG"
want_rc 0; want_n "gh pr merge" 1; want_out "::notice::PR #7 is already being merged"
CASE=in-progress-on-retry
run_case "$CASE" BLOCKED OPEN "1|$CLEAN" "1|$INPROG"
want_rc 0; want_n "gh pr merge" 2; want_out "::notice::PR #7 is already being merged"

# 7. unknown error on the arm call, and on the clean retry: loud failure.
CASE=unknown-on-arm
run_case "$CASE" BLOCKED OPEN "1|$UNKNOWN"
want_rc 1; want_n "gh pr merge" 1; want_out "::error::Could not enable auto-merge on PR #7"
CASE=unknown-on-retry
run_case "$CASE" BLOCKED OPEN "1|$CLEAN" "1|$UNKNOWN"
want_rc 1; want_n "gh pr merge" 2; want_out "::error::Could not enable auto-merge on PR #7"

# 8. workflow-file refusal is unchanged (PAT refresh notice, no retry).
CASE=workflow-refusal
run_case "$CASE" BLOCKED OPEN "1|$WFREF"
want_rc 0; want_n "gh pr merge" 1; want_n "UPDATE-BRANCH" 1
want_out "workflow-file change that likely collides"

# 9. persistent transient: three arm attempts, then a warning, no clean retry.
CASE=transient-exhausted
run_case "$CASE" BLOCKED OPEN "1|$TRANS" "1|$TRANS" "1|$TRANS"
want_rc 0; want_n "gh pr merge" 3
want_out "::warning::Could not enable auto-merge on PR #7: a transient"

# 10. plain arm success: no retry, no state query beyond the polls.
CASE=plain-arm
run_case "$CASE" CLEAN OPEN "0|"
want_rc 0; want_n "gh pr merge" 1; want_out "Auto-merge armed on PR #7"; want_n "json state" 0

echo "dependabot-merge loop: $pass passed, $fail failed"
[ "$fail" -eq 0 ]
