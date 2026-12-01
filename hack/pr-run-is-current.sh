#!/usr/bin/env bash
# pr-run-is-current.sh — decide whether a finished CI run built the PR's
# current head, for the privileged workflow that acts on that PR.
#
# Usage: pr-run-is-current.sh <pr-number> <run-head-sha> <run-head-repository>
#
# pr-number.txt comes out of the pull_request run, which a fork's own copy of
# pr.yaml produces, so it can name any PR. And runs finish in any order: a run
# for an older head can end after a newer head's run, and what it says would
# then overwrite what the newer one said. Acting only on a run whose head
# commit and head repository are the PR's current ones rules out both.
#
# Writes current=true|false to $GITHUB_OUTPUT. A PR that cannot be read exits
# non-zero rather than guessing.

set -euo pipefail

: "${GITHUB_OUTPUT:?GITHUB_OUTPUT must name the step output file}"
: "${GITHUB_REPOSITORY:?GITHUB_REPOSITORY must name the repository}"
[[ $# -eq 3 && "$1" =~ ^[0-9]+$ ]] \
  || { echo "usage: $0 <pr-number> <run-head-sha> <run-head-repository>" >&2; exit 2; }

pr_number="$1"
run_head="$2 $3"

pr_head="$(gh api "repos/${GITHUB_REPOSITORY}/pulls/${pr_number}" --jq '"\(.head.sha) \(.head.repo.full_name)"')"
[[ -n "${pr_head}" ]] || { echo "PR #${pr_number} reports no head" >&2; exit 1; }

if [[ "${pr_head}" == "${run_head}" ]]; then
  echo "current=true" >> "${GITHUB_OUTPUT}"
else
  echo "::notice::PR #${pr_number} is at '${pr_head}', this run built '${run_head}'; skipping"
  echo "current=false" >> "${GITHUB_OUTPUT}"
fi
