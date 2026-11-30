#!/usr/bin/env bash
# test-dependabot-merge-classifiers.sh -- pins the arm-output classifiers in
# .github/workflows/dependabot-merge.yml (#3651).
#
# The classifiers live inside the workflow's `run:` block, so this extracts each
# function definition from the YAML itself (dedented) and evals it. No copy to
# drift: if the workflow's functions change, this tests the changed ones.
#
# Run: bash scripts/test-dependabot-merge-classifiers.sh

set -uo pipefail

WF="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)/.github/workflows/dependabot-merge.yml"
[ -f "$WF" ] || { echo "FATAL: $WF not found" >&2; exit 1; }

# Extract `name() { ... }` (opened and closed at the 10-space indent) and dedent.
extract() {
  awk -v name="$1" '
    $0 ~ "^          "name"\\(\\) \\{$" { on=1 }
    on { sub(/^          /, ""); print }
    on && /^}$/ { exit }
  ' "$WF"
}

for fn in is_rate_limited is_transient is_workflow_refusal is_clean_refusal is_merge_in_progress; do
  body="$(extract "$fn")"
  [ -n "$body" ] || { echo "FATAL: could not extract $fn from the workflow" >&2; exit 1; }
  eval "$body"
done

pass=0
fail=0
# expect <label> <function> <expected-rc> <input>
expect() {
  local rc=0
  "$2" "$4" || rc=$?
  if [ "$rc" -eq "$3" ]; then pass=$((pass + 1)); else
    fail=$((fail + 1)); echo "FAIL: $1 ($2 returned $rc, want $3)"
  fi
}

CLEAN='GraphQL: Pull request Pull request is in clean status (enablePullRequestAutoMerge)'
INPROG='GraphQL: Merge already in progress (mergePullRequest)'
# shellcheck disable=SC2016  # literal backticks are the gh message under test
WFREF='refusing to allow a Personal Access Token to create or update workflow `.github/workflows/x.yml` without `workflows` permission'
BASEMOD='GraphQL: Base branch was modified. Review and try the merge again. (mergePullRequest)'
UNKNOWN='GraphQL: Something unexpected and permanent (enablePullRequestAutoMerge)'
EMBED='GraphQL: Required status check "x is in clean status" is expected.'

expect "clean status is a clean refusal"      is_clean_refusal 0 "$CLEAN"
expect "single-prefix clean status"           is_clean_refusal 0 'GraphQL: Pull request is in clean status (x)'
expect "clean status after a leading line"    is_clean_refusal 0 $'noise\n'"$CLEAN"
expect "embedded phrase is not clean refusal" is_clean_refusal 1 "$EMBED"
expect "unknown is not clean refusal"         is_clean_refusal 1 "$UNKNOWN"
expect "base-modified is not clean refusal"   is_clean_refusal 1 "$BASEMOD"
expect "clean status is not transient"        is_transient 1 "$CLEAN"

expect "in-progress is success"               is_merge_in_progress 0 "$INPROG"
expect "in-progress is not transient"         is_transient 1 "$INPROG"
expect "unknown is not in-progress"           is_merge_in_progress 1 "$UNKNOWN"
expect "clean is not in-progress"             is_merge_in_progress 1 "$CLEAN"

expect "workflow refusal recognised"          is_workflow_refusal 0 "$WFREF"
expect "clean status is not workflow refusal" is_workflow_refusal 1 "$CLEAN"
expect "base-modified is transient"           is_transient 0 "$BASEMOD"
expect "unknown is not transient"             is_transient 1 "$UNKNOWN"
expect "unknown is not workflow refusal"      is_workflow_refusal 1 "$UNKNOWN"

# Ordering contract: the workflow-refusal check must precede the clean-status
# check wherever the clean branch is taken, so a refusal is never reclassified.
# shellcheck disable=SC2016  # literal $ARM_OUT in the grep pattern is the text searched for
if grep -q '! is_workflow_refusal "\$ARM_OUT" && is_clean_refusal "\$ARM_OUT"' "$WF"; then
  pass=$((pass + 1))
else
  fail=$((fail + 1)); echo "FAIL: clean-status branch no longer guards on workflow refusal first"
fi

echo "dependabot-merge classifiers: $pass passed, $fail failed"
[ "$fail" -eq 0 ]
