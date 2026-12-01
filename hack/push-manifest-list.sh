#!/usr/bin/env bash
# push-manifest-list.sh — assemble the per-arch images a build pushed by digest
# into one multi-arch manifest list and push it under every given tag.
#
# Usage: push-manifest-list.sh <image> <digests-dir> <tag>...
#
# <digests-dir> holds one empty file per pushed image, named by its sha256
# digest without the algorithm prefix. Publishing is best-effort: the push runs
# through publish.sh, which reports a registry failure as a status instead of
# failing on it.

set -euo pipefail

image="$1"
digests_dir="$2"
shift 2

images=()
for digest_file in "${digests_dir}"/*; do
  [[ -f "${digest_file}" ]] || continue
  images+=("${image}@sha256:$(basename "${digest_file}")")
done

# The digest artifacts live for one day, and re-running only the failed jobs
# after that downloads nothing without failing the download step.
if [[ ${#images[@]} -eq 0 ]]; then
  echo "::error::No per-arch digests in ${digests_dir}. The digest artifacts are kept for one day, so re-running only the failed jobs after that finds none; re-run the whole workflow instead."
  exit 1
fi

tag_args=()
for tag in "$@"; do
  tag_args+=(--tag "${image}:${tag}")
done

# ttl.sh drops a write now and then (issue #423), which one more attempt
# fixes, and it also goes slow. imagetools create spends most of its time
# copying the children into the target repository before it writes the index
# once per tag; a failed attempt keeps none of it, so a retry repeats all of
# it. Against ttl.sh the whole call took 60-95 s on a normal day, so an attempt
# gets more than twice that: a retry of an attempt cut short only reruns the
# same race. Splitting the tags into two calls would repeat the copying too.
PUBLISH_ATTEMPT_TIMEOUT="${PUBLISH_ATTEMPT_TIMEOUT:-240}" PUBLISH_LABEL="imagetools create" \
  exec "$(dirname "${BASH_SOURCE[0]}")/publish.sh" "${image}" \
  docker buildx imagetools create "${tag_args[@]}" "${images[@]}"
