#!/usr/bin/env bash
# push-manifest-list_test.sh — tests for push-manifest-list.sh.
#
# docker is replaced by a stub on PATH. Each call takes the next line of a
# plan file: `ok` succeeds, `fail` exits 1 at once, `hang` sleeps past the
# attempt timeout. Plain bash, no test framework.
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
  *) exit 1 ;;
esac
EOF
chmod +x "${work}/bin/docker"

fail=0

# run <plan-lines...>: run the script against a fresh stub state; sets
# status, output, calls and elapsed.
run() {
  rm -rf "${work}/state" && mkdir -p "${work}/state/digests"
  printf '%s\n' "$@" > "${work}/state/plan"
  : > "${work}/state/docker.calls"
  [[ "${NO_DIGESTS:-}" == 1 ]] || touch "${work}/state/digests/aaaa" "${work}/state/digests/bbbb"
  local start=${SECONDS}
  status=0
  output="$(STUB_DIR="${work}/state" PATH="${work}/bin:${PATH}" \
    MANIFEST_ATTEMPT_TIMEOUT=2 MANIFEST_RETRY_DELAY=0 \
    bash "${push}" ttl.sh/img "${work}/state/${DIGESTS_SUBDIR:-digests}" t1 t2 2>&1)" || status=$?
  elapsed=$((SECONDS - start))
  calls="$(wc -l < "${work}/state/docker.calls")"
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

run fail fail fail fail
expect "three failures fail the push without a fourth call" fail 3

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

# A rerun of only the failed jobs after the one-day artifact retention
# downloads nothing, and download-artifact still succeeds.
NO_DIGESTS=1 run ok
expect "an empty digests directory fails before calling docker" fail 0
expect_output "it says to re-run the whole workflow" "re-run the whole workflow"

DIGESTS_SUBDIR=missing run ok
expect "a missing digests directory fails before calling docker" fail 0
expect_output "it says to re-run the whole workflow" "re-run the whole workflow"

exit "${fail}"
