#!/usr/bin/env bash
# push-manifest-list.sh — assemble the per-arch images a build pushed by digest
# into one multi-arch manifest list and push it under every given tag.
#
# Usage: push-manifest-list.sh <image> <digests-dir> <tag>...
#
# <digests-dir> holds one empty file per pushed image, named by its sha256
# digest without the algorithm prefix.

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

# The push to ttl.sh can drop writes transiently (issue #423), so retry a
# couple of times before failing the job.
for attempt in 1 2 3; do
  if timeout "${MANIFEST_ATTEMPT_TIMEOUT:-120}" docker buildx imagetools create \
    "${tag_args[@]}" "${images[@]}"; then
    exit 0
  fi
  if [[ "${attempt}" -lt 3 ]]; then
    echo "imagetools create failed (attempt ${attempt}); retrying in 5s..."
    sleep "${MANIFEST_RETRY_DELAY:-5}"
  fi
done
exit 1
