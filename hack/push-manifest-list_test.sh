#!/usr/bin/env bash
# push-manifest-list_test.sh — tests for push-manifest-list.sh.
#
# docker and curl are replaced by stubs on PATH. Each docker call takes the
# next line of a plan file: `ok` succeeds, `fail` exits 1 at once, `hang`
# sleeps past the attempt timeout, `stubborn` also ignores the TERM that
# timeout sends first. curl stands in for the upload probe: its n-th call
# answers with the n-th entry in PROBE_CODE, and with the last one once the
# list runs out. An entry is an HTTP code, or "slow:N" for a 202 that takes N
# seconds and so comes back as 000 if N exceeds the probe's --max-time; no
# real time passes. Plain bash, no test framework.
set -euo pipefail

script_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
push="${script_dir}/push-manifest-list.sh"

work="$(mktemp -d)"
trap 'rm -rf "${work}"' EXIT

mkdir -p "${work}/bin"
cat > "${work}/bin/docker" <<'EOF'
#!/usr/bin/env bash
echo "$*" >> "${STUB_DIR}/docker.calls"
step="$(head -n 1 "${STUB_DIR}/plan")"
sed -i '1d' "${STUB_DIR}/plan"
case "${step}" in
  ok) exit 0 ;;
  hang) exec sleep 60 ;;
  stubborn) trap '' TERM; exec sleep 60 ;;
  *) exit 1 ;;
esac
EOF
cat > "${work}/bin/curl" <<'EOF'
#!/usr/bin/env bash
echo "$*" >> "${STUB_DIR}/curl.calls"
read -r -a codes <<< "${PROBE_CODE}"
n="$(wc -l < "${STUB_DIR}/curl.calls")"
(( n <= ${#codes[@]} )) || n=${#codes[@]}
code="${codes[n - 1]}"
if [[ "${code}" == slow:* ]]; then
  max=0
  while [[ $# -gt 0 ]]; do
    [[ "$1" == "--max-time" ]] && max="$2"
    shift
  done
  if (( ${code#slow:} > max )); then code=000; else code=202; fi
fi
printf '%s' "${code}"
EOF
mkdir -p "${work}/fastbin"
cat > "${work}/fastbin/sleep" <<'EOF'
#!/usr/bin/env bash
echo "$1" >> "${STUB_DIR}/sleep.calls"
EOF
chmod +x "${work}/bin/docker" "${work}/bin/curl" "${work}/fastbin/sleep"

fail=0

# run <plan-lines...>: run the script against a fresh stub state; sets
# status, output, calls, probes and elapsed.
run() {
  rm -rf "${work}/state" && mkdir -p "${work}/state/digests"
  printf '%s\n' "$@" > "${work}/state/plan"
  : > "${work}/state/docker.calls"
  : > "${work}/state/curl.calls"
  [[ "${NO_DIGESTS:-}" == 1 ]] || touch "${work}/state/digests/aaaa" "${work}/state/digests/bbbb"
  local start=${SECONDS}
  status=0
  output="$(STUB_DIR="${work}/state" PATH="${EXTRA_PATH:+${EXTRA_PATH}:}${work}/bin:${PATH}" \
    PROBE_CODE="${PROBE_CODE:-202}" MANIFEST_PROBE_DELAY=0 MANIFEST_ATTEMPT_TIMEOUT=2 \
    MANIFEST_RETRY_DELAY="${MANIFEST_RETRY_DELAY:-0}" \
    MANIFEST_RETRY_JITTER="${MANIFEST_RETRY_JITTER:-0}" \
    bash "${push}" ttl.sh/img "${work}/state/${DIGESTS_SUBDIR:-digests}" t1 t2 2>&1)" || status=$?
  elapsed=$((SECONDS - start))
  calls="$(wc -l < "${work}/state/docker.calls")"
  probes="$(wc -l < "${work}/state/curl.calls")"
}

# expect <label> <ok|fail> <docker-calls> [max-seconds]
expect() {
  local label="$1" want="$2" want_calls="$3" max="${4:-}" good=1
  case "${want}" in
    ok) [[ ${status} -eq 0 ]] || good=0 ;;
    fail) [[ ${status} -ne 0 ]] || good=0 ;;
  esac
  [[ ${calls} -eq ${want_calls} ]] || good=0
  [[ -z "${max}" || ${elapsed} -le ${max} ]] || good=0
  if [[ ${good} -eq 1 ]]; then
    echo "ok   - ${label} (${elapsed}s)"
  else
    echo "FAIL - ${label} (status=${status} calls=${calls} elapsed=${elapsed}s)"
    printf '%s\n' "${output}" | sed 's/^/    /'
    fail=1
  fi
}

# expect_output <label> <substring>
expect_output() {
  if [[ "${output}" == *"$2"* ]]; then
    echo "ok   - $1"
  else
    echo "FAIL - $1: output lacks '$2'"
    printf '%s\n' "${output}" | sed 's/^/    /'
    fail=1
  fi
}

run ok
expect "an answering registry takes one call" ok 1
want="buildx imagetools create --tag ttl.sh/img:t1 --tag ttl.sh/img:t2 ttl.sh/img@sha256:aaaa ttl.sh/img@sha256:bbbb"
if [[ "$(cat "${work}/state/docker.calls")" == "${want}" ]]; then
  echo "ok   - both tags and both digests reach one imagetools create"
else
  echo "FAIL - imagetools create got: $(cat "${work}/state/docker.calls")"
  fail=1
fi

run fail fail ok
expect "two failures then an answer succeed on the third call" ok 3

run hang hang ok
expect "an attempt that hangs is cut at its timeout and retried" ok 3 10
expect_output "a cut attempt is reported as a slow registry" "ttl.sh is slow"
[[ ${probes} -eq 2 ]] || { echo "FAIL - expected an upload probe before each retry, got ${probes}"; fail=1; }
if grep -q -- '--request POST https://ttl.sh/v2/img/blobs/uploads/$' "${work}/state/curl.calls"; then
  echo "ok   - the probe starts an upload in the image's own repository"
else
  echo "FAIL - unexpected probe call: $(head -n 1 "${work}/state/curl.calls")"
  fail=1
fi

run stubborn ok
expect "an attempt that ignores TERM is killed and retried" ok 2 20
expect_output "a killed attempt is reported as a slow registry" "ttl.sh is slow"

run fail fail fail fail
expect "three failures fail the push without a fourth call" fail 3
[[ ${probes} -eq 2 ]] || { echo "FAIL - expected one probe per retry, got ${probes}"; fail=1; }
expect_output "the final failure names the attempt count" "not pushed after 3 attempts"
expect_output "a failure that is not a timeout gives the exit code" "imagetools create exited 1"

run hang hang hang
expect "a registry that never answers fails after three cut attempts" fail 3 12
expect_output "the final failure says the registry is slow" "ttl.sh is slow"
[[ ${probes} -eq 2 ]] || { echo "FAIL - expected no probe after the last attempt, got ${probes} probes"; fail=1; }

PROBE_CODE=000 run hang ok
expect "a registry that stopped taking uploads fails without a retry" fail 1 5
expect_output "it says uploads stopped" "stopped accepting uploads"
[[ ${probes} -eq 2 ]] || { echo "FAIL - expected the probe to be tried twice, got ${probes}"; fail=1; }

PROBE_CODE="000 202" run hang ok
expect "one missed probe answer does not stop the retries" ok 2 5

# CI saw upload initiation answer in 10-15 s while ttl.sh was storing blobs.
PROBE_CODE="slow:30" run hang ok
expect "a slow probe answer still leads to a retry" ok 2 5

PROBE_CODE="slow:120" run hang ok
expect "a probe with no answer within the bound stops the retries" fail 1 5

MANIFEST_RETRY_DELAY=1 run fail fail ok
expect "a growing pause still succeeds" ok 3
if [[ "${output}" == *"attempt 1 of 3); retrying in 1s"* && "${output}" == *"attempt 2 of 3); retrying in 2s"* ]]; then
  echo "ok   - the pause grows with the attempt"
else
  echo "FAIL - unexpected pauses:"
  printf '%s\n' "${output}" | sed 's/^/    /'
  fail=1
fi

# The pauses are recorded by a sleep stub instead of slept. RANDOM % 41
# lands on 0 once in 41 draws, so both pauses being 0 happens about once in
# 1700 runs; a second try makes a false failure about one in three million.
jittered() {
  EXTRA_PATH="${work}/fastbin" MANIFEST_RETRY_JITTER=40 run fail fail ok
  local pauses
  pauses="$(paste -sd' ' "${work}/state/sleep.calls")"
  [[ "${pauses}" =~ ^([0-9]+)\ ([0-9]+)$ ]] || return 1
  local a="${BASH_REMATCH[1]}" b="${BASH_REMATCH[2]}"
  (( a <= 40 && b <= 40 && a + b > 0 ))
}
if jittered || jittered; then
  echo "ok   - the pause carries bounded jitter"
else
  echo "FAIL - no jitter in the pauses: $(paste -sd' ' "${work}/state/sleep.calls")"
  fail=1
fi

# A rerun of only the failed jobs after the one-day artifact retention
# downloads nothing, and download-artifact still succeeds.
NO_DIGESTS=1 run ok
expect "an empty digests directory fails before calling docker" fail 0
expect_output "it says to re-run the whole workflow" "re-run the whole workflow"

DIGESTS_SUBDIR=missing run ok
expect "a missing digests directory fails before calling docker" fail 0
expect_output "it says to re-run the whole workflow" "re-run the whole workflow"

exit "${fail}"
