#!/usr/bin/env bash
# conformance-summary.sh — render a `go test -v` log as a Markdown job summary.
#
# Usage: hack/conformance-summary.sh <log-file>
#
# Counts leaf tests only: a test with subtests passes or fails through them, so
# counting it as well would report one failure two or three times. The
# exception is a parent that fails while none of its subtests do. Always exits
# 0 once it has a path, so a summary problem never changes a job's result.
set -euo pipefail

[[ $# -eq 1 ]] || { echo "usage: $0 <log-file>" >&2; exit 2; }
log="$1"

if [[ ! -f "${log}" ]]; then
  echo "No log was saved: the run stopped before the suite step finished."
  exit 0
fi

awk '
  match($0, /^[[:space:]]*--- (PASS|FAIL|SKIP): /) {
    split(substr($0, RSTART, RLENGTH), head, " ")
    name = substr($0, RSTART + RLENGTH)
    sub(/ \([0-9.]+s\)$/, "", name)
    if (!(name in status)) order[++n] = name
    status[name] = substr(head[2], 1, 4)
    prefix = name
    while (sub(/\/[^\/]*$/, "", prefix)) {
      parent[prefix] = 1
      if (status[name] == "FAIL") covered[prefix] = 1
    }
  }
  /^(ERROR: |panic: )/ { errors[++e] = $0 }
  END {
    for (i = 1; i <= n; i++) {
      if (order[i] in parent && !(status[order[i]] == "FAIL" && !(order[i] in covered))) continue
      count[status[order[i]]]++
      if (status[order[i]] == "FAIL") failed[++f] = order[i]
    }
    if (n == 0) {
      print "No test results in the log: the run stopped before the suite reported a test."
    } else {
      print "| Result | Count |"
      print "| --- | --- |"
      printf "| PASS | %d |\n| FAIL | %d |\n| SKIP | %d |\n", count["PASS"], count["FAIL"], count["SKIP"]
      if (f > 0) {
        print ""
        print "### Failed tests"
        print ""
        for (i = 1; i <= f; i++) printf "- `%s`\n", failed[i]
      }
    }
    if (e > 0) {
      print ""
      print "```text"
      for (i = (e > 20 ? e - 19 : 1); i <= e; i++) print errors[i]
      print "```"
    }
  }
' "${log}"
