#!/usr/bin/env bash
# publish-status.sh — settle and describe the outcome of best-effort
# publishing to ttl.sh.
#
# Usage:
#   publish-status.sh record <unit> <probe-answer> <publish-status> [<read-back-outcome>]
#   publish-status.sh describe <word>
#
# Every outcome is one word of a closed vocabulary:
#
#   published          pushed (and, for a manifest list, read back and verified)
#   skipped:probe      the registry probe said ttl.sh was not taking uploads
#   failed:slow        a push did not finish within its budget
#   failed:refused     a push failed with an error
#   failed:unverified  a manifest list was pushed but not read back and verified
#   failed:error       the publish step ended without reporting an outcome
#
# record settles the word for one unit from the probe's answer, the publish
# step's status output and, for a manifest list, the outcome of reading it
# back. It writes the word to ${PUBLISH_STATUS_DIR}/<unit> (uploaded as the
# publish-status-<unit> artifact), to $GITHUB_OUTPUT as status=<word>, and a
# line to $GITHUB_STEP_SUMMARY.
#
# describe prints the sentence for a word. Anything outside the vocabulary --
# and an artifact from a pull-request run may hold anything -- is described as
# not recorded, so the input never reaches the output.

set -euo pipefail

describe() {
  case "$1" in
    published) echo "published to ttl.sh" ;;
    skipped:probe) echo "not published: ttl.sh was not accepting uploads when the run checked, so nothing was pushed" ;;
    failed:slow) echo "not published: ttl.sh accepted uploads when the run checked, then a push did not finish within its time budget" ;;
    failed:refused) echo "not published: ttl.sh answered a push with an error" ;;
    failed:unverified) echo "not published: the manifest list was pushed, but could not be read back and verified against this run's images" ;;
    failed:error) echo "not published: the publish step ended without reporting an outcome; see the run log" ;;
    *) echo "not recorded: the run left no valid publish status" ;;
  esac
}

in_vocabulary() {
  [[ "$1" =~ ^(published|skipped:probe|failed:(slow|refused|unverified|error))$ ]]
}

case "${1:-}" in
  describe)
    [[ $# -eq 2 ]] || { echo "usage: $0 describe <word>" >&2; exit 2; }
    describe "$2"
    ;;
  record)
    [[ $# -ge 4 && $# -le 5 ]] \
      || { echo "usage: $0 record <unit> <probe-answer> <publish-status> [<read-back-outcome>]" >&2; exit 2; }
    : "${GITHUB_OUTPUT:?GITHUB_OUTPUT must name the step output file}"
    unit="$2" probe="$3" status="$4" read_back="${5:-}"
    [[ "${unit}" =~ ^[a-z0-9]+(-[a-z0-9]+)*$ ]] || { echo "unit must be a plain word, got '${unit}'" >&2; exit 2; }

    if [[ "${probe}" != "true" ]]; then
      word="skipped:probe"
    elif ! in_vocabulary "${status}" || [[ "${status}" == "skipped:probe" ]]; then
      word="failed:error"
    elif [[ "${status}" == "published" && -n "${read_back}" && "${read_back}" != "success" ]]; then
      word="failed:unverified"
    else
      word="${status}"
    fi

    dir="${PUBLISH_STATUS_DIR:-/tmp/publish-status}"
    mkdir -p "${dir}"
    printf '%s\n' "${word}" > "${dir}/${unit}"
    echo "status=${word}" >> "${GITHUB_OUTPUT}"
    if [[ -n "${GITHUB_STEP_SUMMARY:-}" ]]; then
      echo "**${unit}**: $(describe "${word}")" >> "${GITHUB_STEP_SUMMARY}"
    fi
    [[ "${word}" == "published" ]] || echo "::warning::${unit} $(describe "${word}")"
    ;;
  *)
    echo "usage: $0 record|describe ..." >&2
    exit 2
    ;;
esac
