#!/usr/bin/env bash
# live-tunnel-workflows_test.sh — pins the workflows that run against the
# shared live test tunnel.
#
# Two runs on one tunnel split its traffic between two clusters and both
# flake, so every such workflow must sit in one concurrency group. Each also
# holds the Cloudflare secrets and runs repository code, so the secrets stay in
# step environments and the manual conformance run must report the suite's own
# result. Requires yq (mikefarah). Plain bash, no test framework.
set -euo pipefail

script_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
repo_root="$(cd "${script_dir}/.." && pwd)"
scheduled="${SCHEDULED_WORKFLOW:-${repo_root}/.github/workflows/scheduled-e2e.yaml}"
conformance="${CONFORMANCE_WORKFLOW:-${repo_root}/.github/workflows/conformance.yaml}"

fail=0

pass() { echo "ok   - $1"; }
flunk() { echo "FAIL - $1"; fail=1; }

# A group built from ${{ github.workflow }} or any other expression differs
# per workflow, which is exactly how the two used to run side by side.
group="$(yq '.concurrency.group' "${scheduled}")"
if [[ "${group}" != "null" && "${group}" != *"\${{"* ]] \
  && [[ "$(yq '.concurrency.group' "${conformance}")" == "${group}" ]]; then
  pass "both live-tunnel workflows share the literal concurrency group '${group}'"
else
  flunk "both live-tunnel workflows share one literal concurrency group (scheduled: ${group}, conformance: $(yq '.concurrency.group' "${conformance}"))"
fi

for wf in "${scheduled}" "${conformance}"; do
  name="${wf##*/}"
  if [[ "$(yq '.concurrency["cancel-in-progress"]' "${wf}")" == "false" ]]; then
    pass "${name} never cancels a run already on the tunnel"
  else
    flunk "${name} never cancels a run already on the tunnel"
  fi

  # Workflow- or job-level env would hand the secrets to every step, and an
  # expression inside run: pastes the value into the script's source.
  in_run="$(yq '.jobs[].steps[] | select((.run // "") | test("\\$\\{\\{[^}]*secrets\\.")) | .name' "${wf}")"
  wide="$(yq '[.env, .jobs[].env] | .[] | select(. != null) | to_entries[] | select(.value | test("secrets\.")) | .key' "${wf}")"
  if [[ -z "${in_run}" && -z "${wide}" ]]; then
    pass "${name} passes secrets only through step env"
  else
    flunk "${name} passes secrets only through step env (run: ${in_run//$'\n'/, } wide: ${wide//$'\n'/, })"
  fi

  if [[ "$(yq '.jobs[].if' "${wf}")" == *"github.repository == 'lexfrei/cloudflare-tunnel-gateway-controller'"* ]]; then
    pass "${name} runs only in this repository"
  else
    flunk "${name} runs only in this repository"
  fi
done

# --- conformance.yaml only ---------------------------------------------------

triggers="$(yq '.on | keys | join(",")' "${conformance}")"
if [[ "${triggers}" == "workflow_dispatch" ]]; then
  pass "conformance.yaml starts only by manual dispatch"
else
  flunk "conformance.yaml starts only by manual dispatch (on: ${triggers})"
fi

writes="$(yq '[.permissions, .jobs[].permissions] | .[] | select(. != null) | to_entries[] | select(.value != "read") | .key' "${conformance}")"
if [[ -z "${writes}" ]] && ! grep --quiet 'gh issue' "${conformance}"; then
  pass "conformance.yaml holds no write permission and files no issue"
else
  flunk "conformance.yaml holds no write permission and files no issue (${writes//$'\n'/, })"
fi

# The job's result is the suite's: the step is not masked, `script | tee`
# keeps the script's status under pipefail, that status is captured rather
# than discarded, and the step ends by exiting with it.
suite="$(yq '.jobs[].steps[] | select((.run // "") | test("hack/conformance-setup\.sh"))' "${conformance}")"
# Continuation lines joined, so one command is one line.
suite_run="$(yq '.run' <<< "${suite}" | sed -e ':a' -e '/\\$/{N;s/\\\n//;ba}')"
if [[ -n "${suite}" ]] \
  && [[ "$(yq '.["continue-on-error"] // false' <<< "${suite}")" == "false" ]] \
  && grep --quiet '^set -euo pipefail$' <<< "${suite_run}" \
  && grep --quiet 'hack/conformance-setup\.sh .*| tee .* || status=\$?$' <<< "${suite_run}" \
  && [[ "$(grep --invert-match '^[[:space:]]*$' <<< "${suite_run}" | tail -n 1)" == "exit \"\${status}\"" ]]; then
  pass "conformance.yaml reports the suite's own exit status"
else
  flunk "conformance.yaml reports the suite's own exit status"
fi

# Every secret the suite step holds is scrubbed from what it uploads.
unscrubbed=""
for var in $(yq '.env | to_entries[] | select(.value | test("secrets\.")) | .key' <<< "${suite}"); do
  grep --quiet "scrub-secrets\.sh .*\b${var}\b" <<< "${suite_run}" || unscrubbed+=" ${var}"
done
if grep --quiet 'scrub-secrets\.sh' <<< "${suite_run}" && [[ -z "${unscrubbed}" ]]; then
  pass "conformance.yaml scrubs every secret of the suite step"
else
  flunk "conformance.yaml scrubs every secret of the suite step (missing:${unscrubbed:- the scrub call})"
fi

# A dispatch from the default branch runs in its cache scope, which every
# branch and pull request restores from, while the tested branch's code runs
# before any cache post-step saves. So nothing in this job may save a cache.
caching="$(yq '.jobs[].steps[] | select(((.uses // "") | test("actions/(setup-go|cache)@")) and .with.cache != false) | .name' "${conformance}")"
if [[ -z "${caching}" ]]; then
  pass "conformance.yaml saves no Actions cache"
else
  flunk "conformance.yaml saves no Actions cache (${caching//$'\n'/, })"
fi

# An artifact is not masked the way the job log is, so only the scrubbed copy
# of the log may be uploaded.
upload_paths="$(yq '.jobs[].steps[] | select((.uses // "") | test("actions/upload-artifact")) | .with.path' "${conformance}")"
if [[ -n "${upload_paths}" ]] && ! grep --quiet --invert-match 'RESULTS_DIR\|results' <<< "${upload_paths}"; then
  pass "conformance.yaml uploads only the scrubbed results directory"
else
  flunk "conformance.yaml uploads only the scrubbed results directory (${upload_paths//$'\n'/, })"
fi

exit "${fail}"
