#!/usr/bin/env bash
# scrub-secrets_test.sh — tests for scrub-secrets.sh.
#
# The scrub is what keeps secret values out of an artifact anyone with read
# access can download, so each way a value could slip through is pinned here.
# Plain bash, no test framework.
set -euo pipefail

script_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
scrub="${script_dir}/scrub-secrets.sh"

tmp="$(mktemp -d)"
trap 'rm -rf "${tmp}"' EXIT

fail=0

# check <label> <input> <expected> <VAR>... ; the variables come from the caller's env.
check() {
  local label="$1" input="$2" expected="$3" actual status=0
  shift 3
  printf '%s\n' "${input}" > "${tmp}/in"
  rm -f "${tmp}/out"
  bash "${scrub}" "${tmp}/in" "${tmp}/out" "$@" 2> "${tmp}/err" || status=$?
  actual="$(cat "${tmp}/out" 2>/dev/null || true)"
  if [[ "${status}" -eq 0 && "${actual}" == "${expected}" ]]; then
    echo "ok   - ${label}"
  else
    echo "FAIL - ${label} (exit ${status}: $(cat "${tmp}/err"))"
    echo "  expected: $(printf '%q' "${expected}")"
    echo "  actual:   $(printf '%q' "${actual}")"
    fail=1
  fi
}

export S_TOKEN=tok123 S_HOST=edge.example.test S_ID=abc-1
check "every named value is replaced" \
  "token tok123 host edge.example.test id abc-1 again tok123" \
  "token *** host *** id *** again ***" S_TOKEN S_HOST S_ID

export S_SHORT=abc S_LONG=abcdef
check "a value containing another is replaced whole" \
  "x abcdef y abc" "x *** y ***" S_SHORT S_LONG

export S_REGEX='a.b*c'
check "a value is matched literally, not as a pattern" \
  "axbbc a.b*c" "axbbc ***" S_REGEX

export S_EMPTY=''
unset S_UNSET
check "an empty or unset variable replaces nothing" \
  "plain text" "plain text" S_EMPTY S_UNSET

export S_OTHER=plain
check "a variable that is not named is left alone" \
  "plain tok123" "plain ***" S_TOKEN

missing_status=0
bash "${scrub}" "${tmp}/absent" "${tmp}/out2" S_TOKEN 2>/dev/null || missing_status=$?
if [[ "${missing_status}" -ne 0 && ! -e "${tmp}/out2" ]]; then
  echo "ok   - a missing source fails and writes nothing"
else
  echo "FAIL - a missing source fails and writes nothing (exit ${missing_status})"
  fail=1
fi

exit "${fail}"
