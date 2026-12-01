#!/usr/bin/env bash
# read-publish-status.sh — read what a "PR Checks and Build" run published, for
# the privileged workflow that comments on the PR.
#
# Usage: read-publish-status.sh <run-id>
#
# The artifacts read here come out of a pull-request run, which a fork's own
# copy of pr.yaml produces, so their names are all that is trusted. Each is
# looked up by its exact name; a status artifact is downloaded only when its
# id is a number and it is no bigger than a status file needs, and only its
# first bytes are read. Whatever they hold is reduced to a word of the
# publish-status.sh vocabulary, or "unrecorded", before it is written out.
#
# A failing API exits non-zero, so the step fails and nothing it wrote is
# acted on. Writes to $GITHUB_OUTPUT:
#   published=true|false   both image-ref artifacts are present
#   <unit>=<word>           for controller, proxy and chart
#   <unit>_reason=<text>    publish-status.sh's sentence for that word

set -euo pipefail

: "${GITHUB_OUTPUT:?GITHUB_OUTPUT must name the step output file}"
: "${GITHUB_REPOSITORY:?GITHUB_REPOSITORY must name the repository}"
[[ $# -eq 1 && "$1" =~ ^[0-9]+$ ]] || { echo "usage: $0 <numeric-run-id>" >&2; exit 2; }

run_id="$1"
status_sh="$(dirname "${BASH_SOURCE[0]}")/publish-status.sh"
max_status_bytes=4096

work="$(mktemp -d)"
trap 'rm -rf "${work}"' EXIT

# live_artifact <name>: "<id> <size>" of the run's unexpired artifact of that
# name, or nothing. A failing API fails the caller's assignment, so set -e
# stops the step: an unanswered query says nothing about what was published.
live_artifact() {
  gh api "repos/${GITHUB_REPOSITORY}/actions/runs/${run_id}/artifacts?name=$1" \
    | jq --raw-output --arg name "$1" \
      '[.artifacts[]? | select(.name == $name and (.expired | not))] | first // empty | "\(.id) \(.size_in_bytes)"'
}

read_word() {
  local unit="$1" found id size word=""
  found="$(live_artifact "publish-status-${unit}")"
  read -r id size <<< "${found}" || true
  if [[ "${id:-}" =~ ^[0-9]+$ && "${size:-}" =~ ^[0-9]+$ ]] && (( size <= max_status_bytes )); then
    gh api "repos/${GITHUB_REPOSITORY}/actions/artifacts/${id}/zip" > "${work}/${unit}.zip"
    word="$(unzip -p "${work}/${unit}.zip" "${unit}" 2>/dev/null | head --bytes=64 || true)"
    word="${word%$'\n'}"
  fi
  # describe is the vocabulary check: its catch-all is the only sentence that
  # says "not recorded".
  if [[ "$("${status_sh}" describe "${word}")" == "not recorded:"* ]]; then
    word="unrecorded"
  fi
  echo "${unit}=${word}" >> "${GITHUB_OUTPUT}"
  echo "${unit}_reason=$("${status_sh}" describe "${word}")" >> "${GITHUB_OUTPUT}"
}

published=true
for component in controller proxy; do
  ref="$(live_artifact "image-ref-${component}")"
  [[ -n "${ref}" ]] || published=false
done
echo "published=${published}" >> "${GITHUB_OUTPUT}"

for unit in controller proxy chart; do
  read_word "${unit}"
done
