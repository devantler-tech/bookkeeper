#!/usr/bin/env bash
# Observe the organization-required Go run for one still-current Bookkeeper PR.
set -euo pipefail

repository=devantler-tech/bookkeeper
catalogue=devantler-tech/.github
workflow=.github/workflows/validate-go-project.yaml

fail() {
	printf '::error title=Required Go validation::%s\n' "$1" >&2
	exit 1
}

read_github() {
	timeout 30s gh api --hostname github.com "$@"
}

[[ "${GITHUB_REPOSITORY:-}" == "$repository" && "${GITHUB_EVENT_NAME:-}" == pull_request &&
	-n "${GITHUB_EVENT_PATH:-}" && -n "${GH_TOKEN:-}" ]] || fail 'missing the protected PR context or reader token'

subject="$(jq -ce '
  def positive_integer: type == "number" and . > 0 and floor == .;
  select(.repository.full_name == "devantler-tech/bookkeeper")
  | select(.repository.id | positive_integer)
  | .repository as $repository
  | .pull_request
  | select((.number | positive_integer) and .base.repo.id == $repository.id)
  | select(.base.ref == $repository.default_branch and (.base.ref | length > 0))
  | select(.head.repo.id == $repository.id and (.head.ref | length > 0))
  | select(.head.sha | test("^[0-9a-f]{40}$"))
  | {number, base: .base.ref, repo: .base.repo.id, head: .head.sha,
     head_ref: .head.ref, head_repo: .head.repo.id}
' "$GITHUB_EVENT_PATH")" || fail 'this event did not identify a same-repository default-branch PR'

number="$(jq -r '.number' <<<"$subject")"
head="$(jq -r '.head' <<<"$subject")"
base="$(jq -r '.base | @uri' <<<"$subject")"

verify_subject_and_policy() {
	local pull rules
	pull="$(read_github "repos/$repository/pulls/$number")" || fail 'could not read the current PR'
	jq -e --argjson subject "$subject" '
    .state == "open" and .number == $subject.number and .base.ref == $subject.base
    and .base.repo.id == $subject.repo and .head.repo.id == $subject.head_repo
    and .head.ref == $subject.head_ref and .head.sha == $subject.head
  ' <<<"$pull" >/dev/null || fail 'the PR revision or target changed'

	rules="$(read_github "repos/$repository/rules/branches/$base?per_page=100")" ||
		fail 'could not read the effective branch rules'
	jq -e --arg workflow "$workflow" '
    select(type == "array" and length < 100)
    | [.[] | select(.ruleset_source_type == "Organization" and .ruleset_source == "devantler-tech")] as $org
    | ([$org[] | select(.type == "workflows") | .parameters.workflows[] | select(.path == $workflow)]
        == [{path: $workflow, ref: "refs/heads/main", repository_id: 933213756}])
    and any($org[]; .type == "required_status_checks"
        and .parameters.strict_required_status_checks_policy == true
        and any(.parameters.required_status_checks[]; .context == "CI - Required Checks"))
  ' <<<"$rules" >/dev/null || fail 'the branch does not require the expected organization workflow and current CI'
}

find_run() {
	read_github --method GET "repos/$repository/actions/runs" -f event=pull_request -f "head_sha=$head" -F per_page=100 |
		jq -ce --argjson subject "$subject" --arg repository "$repository" --arg workflow "$workflow" '
      select(.workflow_runs | type == "array") | select(.total_count == (.workflow_runs | length))
      | [.workflow_runs[]
        | select(.path == $workflow and .event == "pull_request" and .head_sha == $subject.head)
        | select(.repository.id == $subject.repo and .repository.full_name == $repository
            and .head_repository.id == $subject.head_repo and .head_branch == $subject.head_ref)
        | select(.workflow_id | type == "number" and . > 0)
        | select(.workflow_url == ("https://api.github.com/repos/" + $repository
            + "/actions/required_workflows/" + (.workflow_id | tostring)))
        # The PR association can change after a run. Only the top-level run head
        # and the workflow run check suite bind the revision that was checked.
        | select(any(.pull_requests[]?; .number == $subject.number
            and .base.repo.id == $subject.repo and .base.ref == $subject.base))
        | {id, node_id, workflow_id, check_suite_id, run_attempt, created_at, status, conclusion}]
      | select((map(.workflow_id) | unique | length) <= 1)
      | {run: (sort_by(.created_at, .id) | last // null)}
    '
}

verify_source() {
	local run="$1" node observed source ancestry rules
	node="$(jq -er '
    def positive_integer: type == "number" and . > 0 and floor == .;
    select(all(.id, .workflow_id, .check_suite_id, .run_attempt; positive_integer))
    | .node_id | select(test("^[A-Za-z0-9_+=/-]{1,256}$"))
  ' <<<"$run")" ||
		fail 'the native run has no valid GraphQL identity'
	# The query keeps its GraphQL variable and passes the native node ID separately.
	# shellcheck disable=SC2016
	observed="$(read_github graphql -f 'query=query($run: ID!) {
    node(id: $run) { ... on WorkflowRun {
      id databaseId event runAttempt
      file { path repositoryName repositoryFileUrl }
      workflow { databaseId }
      checkSuite { databaseId repository { nameWithOwner } commit { oid } }
    } }
  }' -f "run=$node")" || fail 'could not read the native workflow source'
	source="$(jq -er --argjson run "$run" --arg repository "$repository" --arg catalogue "$catalogue" \
		--arg workflow "$workflow" --arg head "$head" '
    select((.errors // []) | length == 0) | .data.node
    | select(.id == $run.node_id and .databaseId == $run.id and .event == "pull_request"
        and .runAttempt == $run.run_attempt and .workflow.databaseId == $run.workflow_id)
    | select(.checkSuite.databaseId == $run.check_suite_id and .checkSuite.repository.nameWithOwner == $repository
        and .checkSuite.commit.oid == $head)
    | select(.file.path == $workflow and .file.repositoryName == $catalogue)
    | .file.repositoryFileUrl
    | capture("^https://github[.]com/devantler-tech/[.]github/blob/(?<sha>[0-9a-f]{40})/[.]github/workflows/validate-go-project[.]yaml$").sha
  ' <<<"$observed")" || fail 'native source evidence did not match the exact run, attempt and PR head'
	ancestry="$(read_github "repos/$catalogue/compare/$source...main?per_page=1")" ||
		fail 'could not verify the protected source revision'
	jq -e --arg source "$source" '
    (.status == "ahead" or .status == "identical")
    and .base_commit.sha == $source and .merge_base_commit.sha == $source
    and .base_commit.commit.verification.verified == true
  ' <<<"$ancestry" >/dev/null || fail 'the workflow source is not a signed ancestor of catalogue main'

	rules="$(read_github "repos/$catalogue/rules/branches/main?per_page=100")" ||
		fail 'could not read the effective workflow source rules'
	jq -e '
    select(type == "array" and length < 100)
    | [.[] | select(.ruleset_source_type == "Organization" and .ruleset_source == "devantler-tech")]
    | any(.[]; .type == "pull_request") and any(.[]; .type == "non_fast_forward")
      and any(.[]; .type == "required_status_checks"
        and .parameters.strict_required_status_checks_policy == true
        and any(.parameters.required_status_checks[]; .context == "CI - Required Checks"))
  ' <<<"$rules" >/dev/null || fail 'the workflow source branch is missing its required protection'
}

verify_subject_and_policy
deadline=$((SECONDS + 1500))
printf 'Waiting for required Go validation on PR #%s at %s.\n' "$number" "$head"
while ((SECONDS < deadline)); do
	selection="$(find_run)" || fail 'required Go run discovery was incomplete or ambiguous'
	run="$(jq -c '.run' <<<"$selection")"
	case "$(jq -r 'if . == null then "absent" else .status end' <<<"$run")" in
	absent | queued | requested | pending | waiting | in_progress) ;;
	completed)
		[[ "$(jq -r '.conclusion' <<<"$run")" == success ]] || fail 'the required Go workflow did not succeed'
		verify_source "$run"
		verify_subject_and_policy
		current="$(find_run)" || fail 'could not confirm the same native run after source verification'
		if [[ "$current" == "$selection" ]]; then
			printf 'Verified required Go run %s, attempt %s, at %s.\n' \
				"$(jq -r '.id' <<<"$run")" "$(jq -r '.run_attempt' <<<"$run")" "$head"
			exit 0
		fi
		;;
	*) fail 'the required Go workflow reported an unknown state' ;;
	esac
	sleep 10
done
fail 'the required Go workflow did not finish in time'
