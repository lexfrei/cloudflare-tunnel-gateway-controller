#!/usr/bin/env bash
# push-manifest-list_test.sh — tests for push-manifest-list.sh and the
# publish.sh retry loop it runs.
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
# status, result (the status= line it wrote), output, calls, probes and
# elapsed.
run() {
  rm -rf "${work}/state" && mkdir -p "${work}/state/digests"
  printf '%s\n' "$@" > "${work}/state/plan"
  : > "${work}/state/docker.calls"
  : > "${work}/state/curl.calls"
  : > "${work}/state/github-output"
  [[ "${NO_DIGESTS:-}" == 1 ]] || touch "${work}/state/digests/aaaa" "${work}/state/digests/bbbb"
  local start=${SECONDS}
  status=0
  output="$(STUB_DIR="${work}/state" PATH="${EXTRA_PATH:+${EXTRA_PATH}:}${work}/bin:${PATH}" \
    GITHUB_OUTPUT="${work}/state/github-output" \
    PROBE_CODE="${PROBE_CODE:-202}" PUBLISH_PROBE_DELAY=0 PUBLISH_ATTEMPT_TIMEOUT=2 \
    PUBLISH_ATTEMPTS="${PUBLISH_ATTEMPTS:-}" \
    PUBLISH_RETRY_DELAY="${PUBLISH_RETRY_DELAY:-0}" \
    PUBLISH_RETRY_JITTER="${PUBLISH_RETRY_JITTER:-0}" \
    bash "${push}" ttl.sh/img "${work}/state/${DIGESTS_SUBDIR:-digests}" t1 t2 2>&1)" || status=$?
  elapsed=$((SECONDS - start))
  calls="$(wc -l < "${work}/state/docker.calls")"
  probes="$(wc -l < "${work}/state/curl.calls")"
  result="$(sed -n 's/^status=//p' "${work}/state/github-output")"
}

# expect <label> <exit:ok|fail> <docker-calls> <status-written> [max-seconds]
# A registry outcome of any kind exits 0; only a local fault exits non-zero.
expect() {
  local label="$1" want="$2" want_calls="$3" want_result="$4" max="${5:-}" good=1
  case "${want}" in
    ok) [[ ${status} -eq 0 ]] || good=0 ;;
    fail) [[ ${status} -ne 0 ]] || good=0 ;;
  esac
  [[ ${calls} -eq ${want_calls} ]] || good=0
  [[ "${result}" == "${want_result}" ]] || good=0
  [[ -z "${max}" || ${elapsed} -le ${max} ]] || good=0
  if [[ ${good} -eq 1 ]]; then
    echo "ok   - ${label} (${elapsed}s)"
  else
    echo "FAIL - ${label} (exit=${status} calls=${calls} status=${result:-none} elapsed=${elapsed}s)"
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
expect "an answering registry takes one call and reports published" ok 1 published
want="buildx imagetools create --tag ttl.sh/img:t1 --tag ttl.sh/img:t2 ttl.sh/img@sha256:aaaa ttl.sh/img@sha256:bbbb"
if [[ "$(cat "${work}/state/docker.calls")" == "${want}" ]]; then
  echo "ok   - both tags and both digests reach one imagetools create"
else
  echo "FAIL - imagetools create got: $(cat "${work}/state/docker.calls")"
  fail=1
fi

run fail ok
expect "a failure then an answer succeed on the second call" ok 2 published

run hang ok
expect "an attempt that hangs is cut at its timeout and retried" ok 2 published 8
expect_output "a cut attempt is reported as a slow registry" "ttl.sh is slow"
[[ ${probes} -eq 1 ]] || { echo "FAIL - expected an upload probe before the retry, got ${probes}"; fail=1; }
if grep -q -- '--request POST https://ttl.sh/v2/img/blobs/uploads/$' "${work}/state/curl.calls"; then
  echo "ok   - the probe starts an upload in the image's own repository"
else
  echo "FAIL - unexpected probe call: $(head -n 1 "${work}/state/curl.calls")"
  fail=1
fi

run stubborn ok
expect "an attempt that ignores TERM is killed and retried" ok 2 published 20

# The budget is two attempts: a registry that keeps refusing is reported, not
# failed on, and gets no third call.
run fail fail ok
expect "two refusals end publishing without a third call" ok 2 failed:refused
[[ ${probes} -eq 1 ]] || { echo "FAIL - expected one probe between the attempts, got ${probes}"; fail=1; }
expect_output "the final warning names the attempt count" "not published after 2 attempts"
expect_output "a failure that is not a timeout gives the exit code" "imagetools create exited 1"

run hang hang ok
expect "a registry that never answers is reported slow after two cut attempts" ok 2 failed:slow 8
expect_output "the final warning says the registry is slow" "ttl.sh is slow"
[[ ${probes} -eq 1 ]] || { echo "FAIL - expected no probe after the last attempt, got ${probes} probes"; fail=1; }
if [[ "${output}" == *"::error::"* ]]; then
  echo "FAIL - a registry outcome must not raise an error annotation"
  fail=1
else
  echo "ok   - a registry outcome raises a warning, not an error"
fi

PROBE_CODE=000 run hang ok
expect "a registry that stopped taking uploads is reported without a retry" ok 1 failed:slow 5
expect_output "it says uploads stopped" "stopped accepting uploads"
[[ ${probes} -eq 2 ]] || { echo "FAIL - expected the probe to be tried twice, got ${probes}"; fail=1; }

PROBE_CODE=000 run fail ok
expect "a refusal followed by a dead probe is reported as refused" ok 1 failed:refused 5

PROBE_CODE="000 202" run hang ok
expect "one missed probe answer does not stop the retry" ok 2 published 5

# CI saw upload initiation answer in 10-15 s while ttl.sh was storing blobs.
PROBE_CODE="slow:30" run hang ok
expect "a slow probe answer still leads to a retry" ok 2 published 5

PROBE_CODE="slow:120" run hang ok
expect "a probe with no answer within the bound stops the retries" ok 1 failed:slow 5

PUBLISH_ATTEMPTS=3 PUBLISH_RETRY_DELAY=1 run fail fail ok
expect "a growing pause still succeeds" ok 3 published
if [[ "${output}" == *"attempt 1 of 3); retrying in 1s"* && "${output}" == *"attempt 2 of 3); retrying in 2s"* ]]; then
  echo "ok   - the pause grows with the attempt"
else
  echo "FAIL - unexpected pauses:"
  printf '%s\n' "${output}" | sed 's/^/    /'
  fail=1
fi

# The pause is recorded by a sleep stub instead of slept. RANDOM % 41 lands
# on 0 once in 41 draws; three tries make a false failure about one in 69000.
jittered() {
  EXTRA_PATH="${work}/fastbin" PUBLISH_RETRY_JITTER=40 run fail ok
  local pause
  pause="$(cat "${work}/state/sleep.calls")"
  [[ "${pause}" =~ ^[0-9]+$ ]] && (( pause > 0 && pause <= 40 ))
}
if jittered || jittered || jittered; then
  echo "ok   - the pause carries bounded jitter"
else
  echo "FAIL - no jitter in the pause: $(paste -sd' ' "${work}/state/sleep.calls")"
  fail=1
fi

# A rerun of only the failed jobs after the one-day artifact retention
# downloads nothing, and download-artifact still succeeds. That is not a
# registry outcome, so it exits non-zero and writes no status.
NO_DIGESTS=1 run ok
expect "an empty digests directory fails before calling docker" fail 0 ""
expect_output "it says to re-run the whole workflow" "re-run the whole workflow"

DIGESTS_SUBDIR=missing run ok
expect "a missing digests directory fails before calling docker" fail 0 ""
expect_output "it says to re-run the whole workflow" "re-run the whole workflow"

# --- publish.sh called directly, as the image and chart pushes call it -------
publish="${script_dir}/publish.sh"

# direct <command...>: run publish.sh for ttl.sh/chart; sets status and result.
direct() {
  : > "${work}/state/github-output"
  : > "${work}/state/curl.calls"
  status=0
  output="$(STUB_DIR="${work}/state" PATH="${work}/bin:${PATH}" PROBE_CODE=202 \
    GITHUB_OUTPUT="${work}/state/github-output" PUBLISH_PROBE_DELAY=0 \
    PUBLISH_ATTEMPT_TIMEOUT=2 PUBLISH_RETRY_DELAY=0 PUBLISH_RETRY_JITTER=0 \
    PUBLISH_LABEL="helm push" bash "${publish}" ttl.sh/chart "$@" 2>&1)" || status=$?
  result="$(sed -n 's/^status=//p' "${work}/state/github-output")"
}

direct true
if [[ ${status} -eq 0 && "${result}" == published ]]; then
  echo "ok   - a command that succeeds is reported published"
else
  echo "FAIL - a command that succeeds is reported published (exit=${status} status=${result:-none})"
  fail=1
fi

direct sleep 30
if [[ ${status} -eq 0 && "${result}" == failed:slow && "${output}" == *"helm push did not finish within 2s"* ]] \
  && grep -q -- 'https://ttl.sh/v2/chart/blobs/uploads/$' "${work}/state/curl.calls"; then
  echo "ok   - a command that hangs past the budget exits 0 and is reported slow"
else
  echo "FAIL - a command that hangs past the budget exits 0 and is reported slow (exit=${status} status=${result:-none})"
  printf '%s\n' "${output}" | sed 's/^/    /'
  fail=1
fi

direct false
if [[ ${status} -eq 0 && "${result}" == failed:refused && "${output}" == *"helm push exited 1"* ]]; then
  echo "ok   - a command the registry refuses exits 0 and is reported refused"
else
  echo "FAIL - a command the registry refuses exits 0 and is reported refused (exit=${status} status=${result:-none})"
  fail=1
fi

# A tool that is not there is a fault of the job, not of the registry.
direct no-such-command-anywhere
if [[ ${status} -ne 0 && -z "${result}" ]]; then
  echo "ok   - a missing command exits non-zero and reports no status"
else
  echo "FAIL - a missing command exits non-zero and reports no status (exit=${status} status=${result:-none})"
  fail=1
fi

if env --unset=GITHUB_OUTPUT bash "${publish}" ttl.sh/chart true >/dev/null 2>&1; then
  echo "FAIL - publish.sh without GITHUB_OUTPUT must refuse to run"
  fail=1
else
  echo "ok   - publish.sh without GITHUB_OUTPUT refuses to run"
fi

exit "${fail}"
