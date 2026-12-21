#!/usr/bin/env bash
# Exercise the exact native-receipt reader without GitHub credentials.
set -euo pipefail
root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT

mkdir "$work/bin"
export FIXTURE_DIR="$work"
export PATH="$work/bin:$PATH"
export GH_TOKEN=fixture-token GITHUB_REPOSITORY=devantler-tech/bookkeeper GITHUB_EVENT_NAME=pull_request
export GITHUB_EVENT_PATH="$work/event.json"
export FIXTURE_HEAD=1111111111111111111111111111111111111111
export FIXTURE_SOURCE=4444444444444444444444444444444444444444

jq -n --arg head "$FIXTURE_HEAD" '{
  repository: {id: 42, full_name: "devantler-tech/bookkeeper", default_branch: "main"},
  pull_request: {number: 7, base: {repo: {id: 42}, ref: "main"},
    head: {repo: {id: 42}, ref: "codex/example", sha: $head}}
}' >"$GITHUB_EVENT_PATH"
jq -n --arg head "$FIXTURE_HEAD" '{
  id: 21, node_id: "WFR_Test", workflow_id: 61, check_suite_id: 31, run_attempt: 1,
  path: ".github/workflows/validate-go-project.yaml", event: "pull_request",
  created_at: "2026-12-21T01:22:22Z", status: "completed", conclusion: "success",
  repository: {id: 42, full_name: "devantler-tech/bookkeeper"},
  head_repository: {id: 42}, head_branch: "codex/example", head_sha: $head,
  workflow_url: "https://api.github.com/repos/devantler-tech/bookkeeper/actions/required_workflows/61",
  pull_requests: [{number: 7, base: {ref: "main", repo: {id: 42}},
    head: {sha: "2222222222222222222222222222222222222222"}}]
}' >"$work/run.json"

cat >"$work/bin/gh" <<'GH'
#!/usr/bin/env bash
set -euo pipefail
[[ "$1 $2 $3" == "api --hostname github.com" ]]
shift 3
work="$FIXTURE_DIR"
case "$1" in
  repos/devantler-tech/bookkeeper/pulls/7)
    if [[ "$FIXTURE_CASE" == superseded && -e "$work/source-read" ]]; then
      jq '.pull_request | .state = "open" | .head.sha = "3333333333333333333333333333333333333333"' "$GITHUB_EVENT_PATH"
    else
      jq '.pull_request | .state = "open"' "$GITHUB_EVENT_PATH"
    fi
    ;;
  'repos/devantler-tech/bookkeeper/rules/branches/main?per_page=100')
    if [[ "$FIXTURE_CASE" == missing-rule ]]; then
      printf '[]\n'
    else
      cat <<'RULES'
[
  {"ruleset_source_type":"Organization","ruleset_source":"devantler-tech","type":"workflows",
   "parameters":{"workflows":[{"path":".github/workflows/validate-go-project.yaml","ref":"refs/heads/main","repository_id":933213756}]}},
  {"ruleset_source_type":"Organization","ruleset_source":"devantler-tech","type":"required_status_checks",
   "parameters":{"strict_required_status_checks_policy":true,"required_status_checks":[{"context":"CI - Required Checks"}]}}
]
RULES
    fi
    ;;
  --method)
    [[ "$2" == GET && "$3" == repos/devantler-tech/bookkeeper/actions/runs ]]
    count="$(cat "$work/list-count")"
    printf '%s\n' "$((count + 1))" >"$work/list-count"
    jq -c --arg case "$FIXTURE_CASE" --argjson count "$count" '
      . as $run
      | (if $case == "waiting" and $count == 0 then .status = "queued" | .conclusion = null
         elif $case == "failure" then .conclusion = "failure"
         elif $case == "rerun" and $count > 0 then .run_attempt = 2
         else . end) as $native
      | ($run | .id = 22 | .workflow_url |= sub("/required_workflows/"; "/workflows/")) as $local
      | if $case == "ambiguous" then
          {total_count: 2, workflow_runs: [$native, ($native | .id = 23 | .workflow_id = 62
            | .workflow_url |= sub("/61$"; "/62"))]}
        elif $case == "incomplete" then
          {total_count: 3, workflow_runs: [$local, $native]}
        elif $case == "absent" then
          {total_count: 1, workflow_runs: [$local]}
        else {total_count: 2, workflow_runs: [$local, $native]} end
    ' "$work/run.json"
    ;;
  graphql)
    [[ "$2" == -f && "$3" == 'query=query($run: ID!) {'* && "$4" == -f && "$5" == run=WFR_Test ]]
    touch "$work/source-read"
    count="$(cat "$work/list-count")"
    jq -cn --arg case "$FIXTURE_CASE" --arg head "$FIXTURE_HEAD" \
      --arg source "$FIXTURE_SOURCE" --argjson count "$count" '{
      data: {node: {id: "WFR_Test", databaseId: 21, event: "pull_request",
        runAttempt: (if $case == "rerun" and $count > 1 then 2 else 1 end),
        workflow: {databaseId: 61}, checkSuite: {databaseId: 31,
          repository: {nameWithOwner: "devantler-tech/bookkeeper"}, commit: {oid: $head}},
        file: {path: ".github/workflows/validate-go-project.yaml",
          repositoryName: (if $case == "wrong-source" then "devantler-tech/bookkeeper" else "devantler-tech/.github" end),
          repositoryFileUrl: ("https://github.com/devantler-tech/.github/blob/" + $source + "/.github/workflows/validate-go-project.yaml")}}}
    }'
    ;;
  "repos/devantler-tech/.github/compare/$FIXTURE_SOURCE...main?per_page=1")
    jq -cn --arg case "$FIXTURE_CASE" --arg source "$FIXTURE_SOURCE" '{
      status: "ahead", merge_base_commit: {sha: $source},
      base_commit: {sha: $source, commit: {verification: {verified: ($case != "unsigned-source")}}}
    }'
    ;;
  'repos/devantler-tech/.github/rules/branches/main?per_page=100')
    jq -cn --arg scenario "$FIXTURE_CASE" '
      [{type: "non_fast_forward"}, {type: "pull_request"},
       {type: "required_status_checks", parameters: {
         strict_required_status_checks_policy: true,
         required_status_checks: [{context: "CI - Required Checks"}]
       }}]
      | map(. + {ruleset_source_type: "Organization", ruleset_source: "devantler-tech"})
      | if $scenario == "unprotected-source" then map(select(.type != "pull_request"))
        elif $scenario == "unchecked-source" then map(select(.type != "required_status_checks"))
        else . end
    '
    ;;
  *) printf 'Unexpected API route %s\n' "$1" >&2; exit 64 ;;
esac
GH

chmod +x "$work/bin/gh"

# Keep the polling fixtures fast and expire the absent case in the verifier's shell.
sleep() {
	if [[ "${FIXTURE_CASE:-}" == absent ]]; then SECONDS=$((SECONDS + 1500)); fi
}
export -f sleep

check() {
	local scenario="$1" expected_status="$2" expected_output="$3" status=0
	printf '0\n' >"$work/list-count"
	rm -f "$work/source-read"
	FIXTURE_CASE="$scenario" bash "$root/scripts/verify-required-go.sh" >"$work/log" 2>&1 || status=$?
	if [[ "$status" != "$expected_status" ]] || ! grep -Fq "$expected_output" "$work/log"; then
		printf 'FAIL: %s exited %s, expected %s and %s\n' "$scenario" "$status" "$expected_status" "$expected_output" >&2
		cat "$work/log" >&2
		exit 1
	fi
	printf 'PASS: %s\n' "$scenario"
}

check success 0 'Verified required Go run 21, attempt 1'
check waiting 0 'Verified required Go run 21, attempt 1'
[[ "$(cat "$work/list-count")" == 3 ]]
check failure 1 'the required Go workflow did not succeed'
check absent 1 'the required Go workflow did not finish in time'
check rerun 0 'Verified required Go run 21, attempt 2'
check ambiguous 1 'required Go run discovery was incomplete or ambiguous'
check incomplete 1 'required Go run discovery was incomplete or ambiguous'
check missing-rule 1 'the branch does not require the expected organization workflow and current CI'
check wrong-source 1 'native source evidence did not match'
check unsigned-source 1 'the workflow source is not a signed ancestor of catalogue main'
check unprotected-source 1 'the workflow source branch is missing its required protection'
check unchecked-source 1 'the workflow source branch is missing its required protection'
check superseded 1 'the PR revision or target changed'

jq '.pull_request.head.repo.id = 43' "$GITHUB_EVENT_PATH" >"$work/fork.json"
GITHUB_EVENT_PATH="$work/fork.json" check fork 1 'this event did not identify a same-repository default-branch PR'
jq '.pull_request.base.ref = "stack-parent"' "$GITHUB_EVENT_PATH" >"$work/stacked.json"
GITHUB_EVENT_PATH="$work/stacked.json" check stacked 1 'this event did not identify a same-repository default-branch PR'
