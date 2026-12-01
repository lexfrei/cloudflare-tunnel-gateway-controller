#!/usr/bin/env bash
# publish-status_test.sh — tests for publish-status.sh and the two scripts the
# privileged PR workflow runs on a pull-request run's output:
# read-publish-status.sh and pr-run-is-current.sh.
#
# gh is a stub on PATH that answers from fixture files. Plain bash, no test
# framework.
set -euo pipefail

script_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
status_sh="${script_dir}/publish-status.sh"
reader="${script_dir}/read-publish-status.sh"
current_sh="${script_dir}/pr-run-is-current.sh"

work="$(mktemp -d)"
trap 'rm -rf "${work}"' EXIT

fail=0
pass() { echo "ok   - $1"; }
flunk() { echo "FAIL - $1"; fail=1; }

# --- publish-status.sh record ----------------------------------------------

# record <args...>: run `publish-status.sh record`; sets word (the status=
# line), file (what it left for the artifact) and summary.
record() {
  rm -rf "${work}/rec" && mkdir -p "${work}/rec"
  : > "${work}/rec/out"
  : > "${work}/rec/summary"
  rc=0
  GITHUB_OUTPUT="${work}/rec/out" GITHUB_STEP_SUMMARY="${work}/rec/summary" \
    PUBLISH_STATUS_DIR="${work}/rec/dir" bash "${status_sh}" record "$@" >/dev/null 2>&1 || rc=$?
  word="$(sed -n 's/^status=//p' "${work}/rec/out")"
  file="$(cat "${work}/rec/dir/$1" 2>/dev/null || true)"
  summary="$(cat "${work}/rec/summary")"
}

# check_record <label> <want-word> <args...>
check_record() {
  local label="$1" want="$2"
  shift 2
  record "$@"
  if [[ ${rc} -eq 0 && "${word}" == "${want}" && "${file}" == "${want}" && "${summary}" == *"$1"* ]]; then
    pass "${label}"
  else
    flunk "${label} (exit=${rc} status=${word:-none} file=${file:-none} summary=${summary})"
  fi
}

check_record "a push that succeeded is recorded as published" published controller-amd64 true published
check_record "a probe that said no is recorded as skipped" skipped:probe controller-amd64 false ""
check_record "the probe answer wins over a stale status" skipped:probe chart false published
check_record "a slow push is recorded as slow" failed:slow proxy-arm64 true failed:slow
check_record "a refused push is recorded as refused" failed:refused chart true failed:refused
check_record "a publish step that left no status is recorded as an error" failed:error chart true ""
check_record "a status outside the vocabulary is recorded as an error" failed:error chart true 'published;id'
check_record "a pushed list that was read back is published" published controller true published success
check_record "a pushed list that could not be read back is unverified" failed:unverified controller true published failure
check_record "a read-back that never ran leaves a non-published status alone" failed:slow proxy true failed:slow skipped

record '../evil' true published
if [[ ${rc} -ne 0 && -z "${word}" ]]; then
  pass "a unit name that is not a plain word is refused"
else
  flunk "a unit name that is not a plain word is refused (exit=${rc})"
fi

# --- publish-status.sh describe --------------------------------------------

describe() { bash "${status_sh}" describe "$1"; }
for w in published skipped:probe failed:slow failed:refused failed:unverified failed:error; do
  text="$(describe "${w}")"
  if [[ -n "${text}" && "${text}" != *"not recorded"* ]]; then
    pass "'${w}' has a description of its own"
  else
    flunk "'${w}' has a description of its own (got: ${text})"
  fi
done
if [[ "$(describe published)" == *"published to ttl.sh"* ]]; then
  pass "published is described as published"
else
  flunk "published is described as published"
fi
if [[ "$(describe skipped:probe)" == *"not accepting uploads"* ]]; then
  pass "skipped:probe says the probe said no"
else
  flunk "skipped:probe says the probe said no"
fi
if [[ "$(describe failed:slow)" == *"did not finish"* ]]; then
  pass "failed:slow says the registry was slow"
else
  flunk "failed:slow says the registry was slow"
fi
if [[ "$(describe failed:refused)" == *"error"* ]]; then
  pass "failed:refused says the registry refused"
else
  flunk "failed:refused says the registry refused"
fi
for w in '' 'unknown' 'published ' $'published\nfailed:slow' '<img src=x>'; do
  text="$(describe "${w}")"
  if [[ "${text}" == *"not recorded"* && "${text}" != *"<img"* ]]; then
    pass "'${w//$'\n'/\\n}' is described as not recorded"
  else
    flunk "'${w//$'\n'/\\n}' is described as not recorded (got: ${text})"
  fi
done

# --- read-publish-status.sh ------------------------------------------------
#
# What it reads comes out of a pull-request run, which a fork's own copy of
# pr.yaml produces: every byte of those artifacts is attacker-chosen.

mkdir -p "${work}/bin"
cat > "${work}/bin/gh" <<'STUB'
#!/usr/bin/env bash
[[ "$1" == api ]] || exit 1
echo "$2" >> "${FIXTURE_DIR}/gh.calls"
[[ -z "${GH_FAILS:-}" ]] || { echo "gh: HTTP 502" >&2; exit 1; }
case "$2" in
  */artifacts\?name=*)
    name="${2##*name=}"
    if [[ -f "${FIXTURE_DIR}/${name}.json" ]]; then cat "${FIXTURE_DIR}/${name}.json"
    else printf '{"total_count":0,"artifacts":[]}'; fi ;;
  */artifacts/*/zip)
    id="${2%/zip}"; id="${id##*/}"
    cat "${FIXTURE_DIR}/${id}.zip" ;;
  *) exit 1 ;;
esac
STUB
chmod +x "${work}/bin/gh"

# artifact <name> <id> <size> [expired]: list entry for one artifact.
artifact() {
  printf '{"total_count":1,"artifacts":[{"id":%s,"name":"%s","size_in_bytes":%s,"expired":%s}]}' \
    "$2" "$1" "$3" "${4:-false}" > "${fixture}/$1.json"
}
# status_zip <id> <entry-name> <content>: an artifact zip holding one file.
status_zip() {
  python3 -c 'import sys, zipfile
with zipfile.ZipFile(sys.argv[1], "w") as z: z.writestr(sys.argv[2], sys.argv[3])' \
    "${fixture}/$1.zip" "$2" "$3"
}

# read_run: run the reader against ${fixture}; sets out (its GITHUB_OUTPUT).
read_run() {
  : > "${fixture}/gh.calls"
  : > "${fixture}/out"
  rc=0
  FIXTURE_DIR="${fixture}" PATH="${work}/bin:${PATH}" GITHUB_REPOSITORY=o/r GH_FAILS="${GH_FAILS:-}" \
    GITHUB_OUTPUT="${fixture}/out" bash "${reader}" 4242 >/dev/null 2>&1 || rc=$?
  out="$(cat "${fixture}/out")"
}
value() { sed -n "s/^$1=//p" <<< "${out}"; }

new_fixture() { fixture="${work}/fx-$1"; mkdir -p "${fixture}"; }

new_fixture healthy
artifact image-ref-controller 11 120
artifact image-ref-proxy 12 120
artifact publish-status-controller 21 160; status_zip 21 controller published
artifact publish-status-proxy 22 160; status_zip 22 proxy published
artifact publish-status-chart 23 160; status_zip 23 chart failed:slow
read_run
if [[ ${rc} -eq 0 && "$(value published)" == true && "$(value controller)" == published \
  && "$(value proxy)" == published && "$(value chart)" == failed:slow \
  && "$(value chart_reason)" == "$(bash "${status_sh}" describe failed:slow)" ]]; then
  pass "a run that published both images reads as published, with each unit's status"
else
  flunk "a run that published both images reads as published (exit=${rc}, got: ${out//$'\n'/ | })"
fi

new_fixture partial
artifact image-ref-controller 11 120
artifact publish-status-controller 21 160; status_zip 21 controller published
artifact publish-status-proxy 22 160; status_zip 22 proxy failed:refused
read_run
if [[ ${rc} -eq 0 && "$(value published)" == false && "$(value proxy)" == failed:refused \
  && "$(value chart)" == unrecorded ]]; then
  pass "a run with one image reference is not published, and a missing status reads as unrecorded"
else
  flunk "a run with one image reference is not published (exit=${rc}, got: ${out//$'\n'/ | })"
fi

new_fixture expired
artifact image-ref-controller 11 120 true
artifact image-ref-proxy 12 120
read_run
if [[ "$(value published)" == false ]]; then
  pass "an expired image reference does not count as published"
else
  flunk "an expired image reference does not count as published (got: ${out//$'\n'/ | })"
fi

new_fixture hostile
artifact publish-status-controller 21 200
status_zip 21 controller $'published\n::set-output name=published::true'
artifact publish-status-proxy 22 200
status_zip 22 proxy "\$(touch /tmp/pwned)failed:slow"
artifact publish-status-chart 23 200
status_zip 23 other-entry published
read_run
if [[ ${rc} -eq 0 && "$(value controller)" == unrecorded && "$(value proxy)" == unrecorded \
  && "$(value chart)" == unrecorded && "$(value published)" == false \
  && "$(grep --count '^published=' "${fixture}/out")" -eq 1 ]]; then
  pass "status content outside the vocabulary reads as unrecorded and adds no output"
else
  flunk "status content outside the vocabulary reads as unrecorded (exit=${rc}, got: ${out//$'\n'/ | })"
fi

new_fixture oversize
artifact publish-status-controller 21 5000000
read_run
if [[ "$(value controller)" == unrecorded ]] && ! grep --quiet '/zip$' "${fixture}/gh.calls"; then
  pass "an oversized status artifact is not downloaded"
else
  flunk "an oversized status artifact is not downloaded (calls: $(paste -sd' ' "${fixture}/gh.calls"))"
fi

new_fixture badid
printf '{"total_count":1,"artifacts":[{"id":"1/../../x","name":"publish-status-chart","size_in_bytes":10,"expired":false}]}' \
  > "${fixture}/publish-status-chart.json"
read_run
if [[ "$(value chart)" == unrecorded ]] && ! grep --quiet '/zip$' "${fixture}/gh.calls"; then
  pass "an artifact id that is not a number is not used"
else
  flunk "an artifact id that is not a number is not used (calls: $(paste -sd' ' "${fixture}/gh.calls"))"
fi

# An API that does not answer says nothing about what the run published. The
# step must fail rather than report "not published", which would take the
# label off and overwrite the comment of a run that did publish.
new_fixture apidown
artifact image-ref-controller 11 120
artifact image-ref-proxy 12 120
GH_FAILS=1 read_run
if [[ ${rc} -ne 0 ]] && ! grep --quiet '^published=' "${fixture}/out"; then
  pass "an artifacts API that fails stops the step without reporting"
else
  flunk "an artifacts API that fails stops the step without reporting (exit=${rc}, got: ${out//$'\n'/ | })"
fi

# The same holds when the listing answers and the download of a status
# artifact does not: that unit's status is unknown, not "not recorded".
new_fixture zipdown
artifact image-ref-controller 11 120
artifact image-ref-proxy 12 120
artifact publish-status-controller 21 160
read_run
if [[ ${rc} -ne 0 && "$(value controller)" == "" ]]; then
  pass "a status download that fails stops the step"
else
  flunk "a status download that fails stops the step (exit=${rc}, got: ${out//$'\n'/ | })"
fi

if GITHUB_OUTPUT=/dev/null bash "${reader}" 'abc;id' >/dev/null 2>&1; then
  flunk "a run id that is not a number is refused"
else
  pass "a run id that is not a number is refused"
fi

# --- pr-run-is-current.sh --------------------------------------------------
#
# A run may finish after a newer push to the PR; its outcome then describes a
# commit nobody is reviewing, and must not overwrite what the newer run said.

cat > "${work}/bin/gh-pr" <<'STUB'
#!/usr/bin/env bash
[[ "$1" == api && "$2" == repos/o/r/pulls/* ]] || exit 1
[[ -n "${PR_HEAD:-}" ]] || exit 1
printf '%s\n' "${PR_HEAD}"
STUB
mkdir -p "${work}/prbin"
cp "${work}/bin/gh-pr" "${work}/prbin/gh"
chmod +x "${work}/prbin/gh"

old_sha="$(printf 'a%.0s' {1..40})"
new_sha="$(printf 'b%.0s' {1..40})"

# is_current <pr-head> <run-sha> <run-repo>: sets rc and cur.
is_current() {
  : > "${work}/cur"
  rc=0
  PR_HEAD="$1" PATH="${work}/prbin:${PATH}" GITHUB_REPOSITORY=o/r GITHUB_OUTPUT="${work}/cur" \
    bash "${current_sh}" 7 "$2" "$3" >/dev/null 2>&1 || rc=$?
  cur="$(sed -n 's/^current=//p' "${work}/cur")"
}

is_current "${new_sha} o/r" "${new_sha}" o/r
if [[ ${rc} -eq 0 && "${cur}" == true ]]; then
  pass "a run for the PR's current head is current (exit=${rc} current=${cur:-none})"
else
  flunk "a run for the PR's current head is current (exit=${rc} current=${cur:-none})"
fi

is_current "${new_sha} o/r" "${old_sha}" o/r
if [[ ${rc} -eq 0 && "${cur}" == false ]]; then
  pass "a run for an older head that finishes after a newer one is not current (exit=${rc} current=${cur:-none})"
else
  flunk "a run for an older head that finishes after a newer one is not current (exit=${rc} current=${cur:-none})"
fi

is_current "${new_sha} fork/r" "${new_sha}" o/r
if [[ ${rc} -eq 0 && "${cur}" == false ]]; then
  pass "a run from another head repository is not current (exit=${rc} current=${cur:-none})"
else
  flunk "a run from another head repository is not current (exit=${rc} current=${cur:-none})"
fi

is_current "" "${new_sha}" o/r
if [[ ${rc} -ne 0 && -z "${cur}" ]]; then
  pass "a PR that cannot be read stops the job instead of guessing (exit=${rc} current=${cur:-none})"
else
  flunk "a PR that cannot be read stops the job instead of guessing (exit=${rc} current=${cur:-none})"
fi

if [[ ${fail} -eq 0 ]]; then
  echo "publish-status tests passed"
else
  echo "publish-status tests FAILED"
fi
exit "${fail}"
