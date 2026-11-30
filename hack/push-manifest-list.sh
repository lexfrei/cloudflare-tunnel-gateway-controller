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

# ttl.sh drops a write now and then (issue #423), which one more attempt
# fixes, and it also goes slow. imagetools create spends most of its time
# copying the children into the target repository before it writes the index
# once per tag; a failed attempt keeps none of it, so a retry repeats all of
# it. Against ttl.sh the whole call took 60-95 s on a normal day, so an attempt
# gets more than twice that: a retry of an attempt cut short only reruns the
# same race. Splitting the tags into two calls would repeat the copying too.
#
# Between attempts, starting an upload is probed (see probe-ttlsh.sh). ttl.sh
# can keep answering reads while uploads hang, and once uploads hang no retry
# can succeed, so the job stops there instead of waiting out every attempt.
# The pause before a retry grows with the attempt and carries jitter, so the
# many runs a mass rebase starts at once do not all retry together.
attempts=3
attempt_timeout="${MANIFEST_ATTEMPT_TIMEOUT:-240}"
retry_delay="${MANIFEST_RETRY_DELAY:-10}"
retry_jitter="${MANIFEST_RETRY_JITTER:-20}"
probe_delay="${MANIFEST_PROBE_DELAY:-5}"
registry="${image%%/*}"
upload_url="https://${registry}/v2/${image#*/}/blobs/uploads/"

reason=""
for attempt in $(seq "${attempts}"); do
  rc=0
  timeout --kill-after=10 "${attempt_timeout}" docker buildx imagetools create \
    "${tag_args[@]}" "${images[@]}" || rc=$?
  [[ ${rc} -eq 0 ]] && exit 0

  # 124: timeout sent TERM; 137: it had to follow up with KILL.
  if [[ ${rc} -eq 124 || ${rc} -eq 137 ]]; then
    reason="${registry} is slow: imagetools create did not finish within ${attempt_timeout}s"
  else
    reason="imagetools create exited ${rc}"
  fi
  [[ ${attempt} -lt ${attempts} ]] || break

  # Two tries with the same bound as probe-ttlsh.sh: one lost answer must not
  # end a push that a plain retry would have finished, and a slow ttl.sh has
  # been seen taking 10-15 s to start an upload while still storing blobs.
  for probe in 1 2; do
    code="$(curl --silent --output /dev/null --write-out '%{http_code}' \
      --max-time 45 --request POST "${upload_url}" || true)"
    [[ "${code}" == "202" || ${probe} -eq 2 ]] && break
    sleep "${probe_delay}"
  done
  if [[ "${code}" != "202" ]]; then
    echo "::error::${reason} (attempt ${attempt} of ${attempts}), and ${registry} stopped accepting uploads (POST ${upload_url} answered '${code:-nothing}'); not retrying. Re-run the workflow once it recovers."
    exit 1
  fi

  delay=$((retry_delay * attempt + RANDOM % (retry_jitter + 1)))
  echo "::warning::${reason} (attempt ${attempt} of ${attempts}); retrying in ${delay}s"
  sleep "${delay}"
done

echo "::error::Manifest list not pushed after ${attempts} attempts; last: ${reason}. Re-run the workflow later."
exit 1
