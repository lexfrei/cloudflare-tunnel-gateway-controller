#!/usr/bin/env bash
# conformance-summary_test.sh — tests for conformance-summary.sh.
#
# Pins what the conformance workflow's job summary says about a `go test -v`
# log: leaf-test counts, the failed leaves, and a reason when no test ran.
# Plain bash, no test framework.
set -euo pipefail

script_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
summary="${script_dir}/conformance-summary.sh"

tmp="$(mktemp -d)"
trap 'rm -rf "${tmp}"' EXIT

fail=0
bt='`'

# check <label> <log-content|-> <expected-substring>... ; "-" means no log file.
check() {
  local label="$1" content="$2" log="${tmp}/conformance.log" actual status=0 want
  shift 2
  rm -f "${log}"
  [[ "${content}" == "-" ]] || printf '%s\n' "${content}" > "${log}"
  actual="$(bash "${summary}" "${log}" 2>&1)" || status=$?
  if [[ "${status}" -ne 0 ]]; then
    echo "FAIL - ${label} (exit ${status}): ${actual}"
    fail=1
    return
  fi
  for want in "$@"; do
    if [[ "${want}" == '!'* ]]; then
      if grep --quiet --fixed-strings -- "${want#!}" <<< "${actual}"; then
        echo "FAIL - ${label}: output contains '${want#!}'"
        printf '    %s\n' "${actual}"
        fail=1
        return
      fi
    elif ! grep --quiet --fixed-strings -- "${want}" <<< "${actual}"; then
      echo "FAIL - ${label}: output lacks '${want}'"
      printf '    %s\n' "${actual}"
      fail=1
      return
    fi
  done
  echo "ok   - ${label}"
}

mixed='==> Running conformance tests against edge.example.com...
=== RUN   TestConformance
=== RUN   TestConformance/HTTPRouteSimple
=== PAUSE TestConformance/HTTPRouteSimple
=== RUN   TestConformance/HTTPRouteBroken
--- FAIL: TestConformance (120.00s)
    --- PASS: TestConformance/HTTPRouteSimple (3.10s)
        --- PASS: TestConformance/HTTPRouteSimple/0_request_to_/ (0.20s)
        --- PASS: TestConformance/HTTPRouteSimple/1_request_to_/x (0.20s)
    --- FAIL: TestConformance/HTTPRouteBroken (9.00s)
        --- PASS: TestConformance/HTTPRouteBroken/0_request_to_/ (0.20s)
        --- FAIL: TestConformance/HTTPRouteBroken/1_request_to_/y (8.00s)
    --- SKIP: TestConformance/MeshSomething (0.00s)
    --- FAIL: TestConformance/GatewayInvalid (30.00s)
FAIL
FAIL	github.com/lexfrei/cloudflare-tunnel-gateway-controller/test/conformance	121.000s'

check "leaf tests are counted, parents are not" "${mixed}" \
  "| PASS | 3 |" "| FAIL | 2 |" "| SKIP | 1 |"
check "every failed leaf is listed" "${mixed}" \
  "- ${bt}TestConformance/HTTPRouteBroken/1_request_to_/y${bt}" \
  "- ${bt}TestConformance/GatewayInvalid${bt}"
check "a parent failing through its subtest is not listed again" "${mixed}" \
  "!- ${bt}TestConformance/HTTPRouteBroken${bt}" "!- ${bt}TestConformance${bt}"

passing='--- PASS: TestConformance (60.00s)
    --- PASS: TestConformance/A (1.00s)
    --- PASS: TestConformance/B (1.00s)
PASS
ok  	github.com/lexfrei/cloudflare-tunnel-gateway-controller/test/conformance	61.000s'

check "a green log reports no failures" "${passing}" \
  "| PASS | 2 |" "| FAIL | 0 |" "| SKIP | 0 |" '!### Failed tests'

setup_failed='==> Checking prerequisites...
==> Validating Cloudflare API token against tunnel ***...
ERROR: CF_API_TOKEN cannot read tunnel *** (HTTP 403). Refresh the token.'

check "a run that stopped before the suite says so and shows why" "${setup_failed}" \
  "No test results" "ERROR: CF_API_TOKEN cannot read tunnel *** (HTTP 403)" '!| PASS |'

timed_out='=== RUN   TestConformance
    --- PASS: TestConformance/A (1.00s)
panic: test timed out after 1h0m0s
	running tests:
		TestConformance/B (59m0s)'

check "a suite timeout is shown next to the counts" "${timed_out}" \
  "| PASS | 1 |" "panic: test timed out after 1h0m0s"

check "a missing log is reported, not an error" "-" "No log was saved"

parent_only='--- FAIL: TestConformance (5.00s)
    --- PASS: TestConformance/A (1.00s)
    --- FAIL: TestConformance/B (2.00s)
        --- PASS: TestConformance/B/0 (1.00s)
FAIL'

check "a parent failing with every subtest green is counted and listed" "${parent_only}" \
  "| PASS | 2 |" "| FAIL | 1 |" "- ${bt}TestConformance/B${bt}" "!- ${bt}TestConformance${bt}"

exit "${fail}"
