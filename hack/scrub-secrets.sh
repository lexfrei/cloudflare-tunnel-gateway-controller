#!/usr/bin/env bash
# scrub-secrets.sh — copy a file with the values of the named environment
# variables replaced by ***.
#
# Usage: hack/scrub-secrets.sh <source> <destination> <VAR>...
#
# For files leaving a job as artifacts, which GitHub does not mask the way it
# masks the job log. Matching is literal: a value written in another form
# (encoded, split across lines) is not found.
set -euo pipefail

[[ $# -ge 3 ]] || { echo "usage: $0 <source> <destination> <VAR>..." >&2; exit 2; }
src="$1" dst="$2"
shift 2
[[ -f "${src}" ]] || { echo "ERROR: ${src} does not exist" >&2; exit 1; }

# Longest first, so a value containing another is replaced whole.
SCRUB_VARS="$*" perl -pe '
  BEGIN {
    @s = sort { length $b <=> length $a }
      grep { defined && length } @ENV{ split " ", $ENV{SCRUB_VARS} };
  }
  for my $s (@s) { s/\Q$s\E/***/g }
' "${src}" > "${dst}"
