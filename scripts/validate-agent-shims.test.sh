#!/usr/bin/env sh
# validate-agent-shims.test.sh — keep tool-specific instruction shims canonical.
#
# AGENTS.md is the durable, cross-tool source of truth. Include-capable agents
# receive it through one import per shim. Copied prose creates a second source
# that can silently drift. Run locally with:
#
#   sh scripts/validate-agent-shims.test.sh
set -eu

repo_root="$(git rev-parse --show-toplevel 2>/dev/null || pwd)"
expected="$(mktemp)"
trap 'rm -f "$expected"' EXIT

failed=0

report_failure() {
	echo "FAIL: $*" >&2
	failed=1
}

validate_shim() {
	shim=$1
	import=$2
	printf '# Project instructions\n\n%s\n' "$import" >"$expected"
	if ! cmp -s "$expected" "$repo_root/$shim"; then
		report_failure "$shim must contain the project instructions heading and only $import"
	fi
}

validate_shim CLAUDE.md '@AGENTS.md'
validate_shim GEMINI.md '@./AGENTS.md'

if [ "$failed" -ne 0 ]; then
	exit 1
fi

echo "PASS: CLAUDE.md and GEMINI.md are canonical AGENTS.md shims"
