#!/usr/bin/env bash
# publish.sh — run one upload to a registry as best-effort publishing: retry
# it within a fixed budget, then report the outcome instead of failing on it.
#
# Usage: publish.sh <repository> <command>...
#
# <repository> is the registry repository the command writes to, such as
# ttl.sh/cf-tunnel-gateway-ctrl; its upload endpoint is probed between
# attempts. Writes one status=<word> line to $GITHUB_OUTPUT:
#
#   published        the command succeeded
#   failed:slow      the last attempt was cut at its timeout
#   failed:refused   the last attempt exited non-zero on its own
#
# and exits 0 for each of them, so a slow or refusing registry never fails the
# job. A non-zero exit means publishing could not be attempted at all (bad
# usage, the command is missing) and writes no status.
#
# Environment (defaults in brackets): PUBLISH_ATTEMPT_TIMEOUT seconds per
# attempt [240], PUBLISH_ATTEMPTS [2], PUBLISH_LABEL names the command in
# messages [its first word], PUBLISH_RETRY_DELAY and PUBLISH_RETRY_JITTER
# seconds [10, 20], PUBLISH_PROBE_DELAY seconds [5].

set -euo pipefail

: "${GITHUB_OUTPUT:?GITHUB_OUTPUT must name the step output file}"
[[ $# -ge 2 ]] || { echo "usage: $0 <repository> <command>..." >&2; exit 2; }

repository="$1"
shift
command -v "$1" >/dev/null || { echo "::error::$1 is not installed; nothing was published" >&2; exit 127; }

attempts="${PUBLISH_ATTEMPTS:-2}"
attempt_timeout="${PUBLISH_ATTEMPT_TIMEOUT:-240}"
label="${PUBLISH_LABEL:-$1}"
retry_delay="${PUBLISH_RETRY_DELAY:-10}"
retry_jitter="${PUBLISH_RETRY_JITTER:-20}"
probe_delay="${PUBLISH_PROBE_DELAY:-5}"
registry="${repository%%/*}"
upload_url="https://${registry}/v2/${repository#*/}/blobs/uploads/"

report() {
  echo "status=$1" >> "${GITHUB_OUTPUT}"
  exit 0
}

# ttl.sh can keep answering reads while uploads hang, and once uploads hang no
# retry can succeed, so starting an upload is probed before each retry (see
# probe-ttlsh.sh) and publishing stops there. The pause before a retry grows
# with the attempt and carries jitter, so the many runs a mass rebase starts at
# once do not all retry together.
reason=""
outcome=""
for attempt in $(seq "${attempts}"); do
  rc=0
  timeout --kill-after=10 "${attempt_timeout}" "$@" || rc=$?
  [[ ${rc} -eq 0 ]] && report published

  # 124: timeout sent TERM; 137: it had to follow up with KILL.
  if [[ ${rc} -eq 124 || ${rc} -eq 137 ]]; then
    outcome="failed:slow"
    reason="${registry} is slow: ${label} did not finish within ${attempt_timeout}s"
  else
    outcome="failed:refused"
    reason="${label} exited ${rc}"
  fi
  [[ ${attempt} -lt ${attempts} ]] || break

  # Two tries with the same bound as probe-ttlsh.sh: one lost answer must not
  # end a push that a plain retry would have finished, and a slow ttl.sh has
  # been seen taking 10-15 s to start an upload while still storing blobs.
  for probe in 1 2; do
    code="$(curl --silent --output /dev/null --write-out '%{http_code}' \
      --max-time 45 --request POST "${upload_url}" || true)"
    [[ "${code}" == "202" || ${probe} -eq 2 ]] && break
    sleep "${probe_delay}"
  done
  if [[ "${code}" != "202" ]]; then
    echo "::warning::${reason} (attempt ${attempt} of ${attempts}), and ${registry} stopped accepting uploads (POST ${upload_url} answered '${code:-nothing}'); not published. Re-run the workflow once it recovers."
    report "${outcome}"
  fi

  delay=$((retry_delay * attempt + RANDOM % (retry_jitter + 1)))
  echo "::warning::${reason} (attempt ${attempt} of ${attempts}); retrying in ${delay}s"
  sleep "${delay}"
done

echo "::warning::${label} not published after ${attempts} attempts; last: ${reason}. Re-run the workflow later."
report "${outcome}"
