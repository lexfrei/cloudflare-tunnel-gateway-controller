// dependency-check.js — the decisions of .github/workflows/dependency-check.yaml.
//
// Pure functions: the workflow fetches the pull request's files and reviews
// and passes them in, so this file is unit-testable with stdlib `node --test`.

'use strict';

// On a repository owned by a person every collaborator can push. Under an
// organization COLLABORATOR also names read-only outside collaborators, and
// this set has to be replaced by a permission lookup.
const WRITE_ACCESS = new Set(['OWNER', 'COLLABORATOR']);
const DECIDING_STATES = new Set(['APPROVED', 'CHANGES_REQUESTED', 'DISMISSED']);
const DEPENDENCY_BOT = 'renovate[bot]';
// The pull request files API stops here, so a list this long may be cut short.
const FILE_LIST_LIMIT = 3000;
const LEAK_WINDOW = 12;

// files holds a renamed file under both names, so the limit is checked on changedFiles,
// the number of entries the API returned.
function touchesDependencies(files, changedFiles = files.length) {
  return changedFiles >= FILE_LIST_LIMIT
    || files.some((file) => file === 'go.mod' || file === 'go.sum' || file.startsWith('vendor/'));
}

// entry is a pull request or a review: both carry user and author_association.
function isPersonWithWriteAccess(entry) {
  return entry.user?.type === 'User' && WRITE_ACCESS.has(entry.author_association);
}

function isDependencyBotBranch(pullRequest) {
  return pullRequest.user?.type === 'Bot'
    && pullRequest.user.login === DEPENDENCY_BOT
    && pullRequest.head?.repo?.full_name === pullRequest.base?.repo?.full_name;
}

// reviews must be in the order the API returns them, oldest first.
function approvers(reviews, headSha) {
  const latest = new Map();
  for (const review of reviews) {
    if (isPersonWithWriteAccess(review) && DECIDING_STATES.has(review.state)) {
      latest.set(review.user.login, review);
    }
  }
  return [...latest.values()]
    .filter((review) => review.state === 'APPROVED' && review.commit_id === headSha)
    .map((review) => review.user.login);
}

// action is 'pass', 'ask' (get a verdict from the model) or 'refuse' (fail without one).
function plan({ files, changedFiles, pullRequest, reviews }) {
  if (!touchesDependencies(files, changedFiles)) {
    return { action: 'pass', reason: 'no dependency files changed' };
  }
  if (isPersonWithWriteAccess(pullRequest)) {
    return { action: 'pass', reason: `opened by maintainer ${pullRequest.user.login}` };
  }
  const approvedBy = approvers(reviews, pullRequest.head.sha);
  if (approvedBy.length > 0) {
    return { action: 'pass', reason: `head commit approved by ${approvedBy.join(', ')}` };
  }
  if (isDependencyBotBranch(pullRequest)) {
    return { action: 'ask', reason: `dependency files changed by ${DEPENDENCY_BOT}` };
  }
  return {
    action: 'refuse',
    reason: `dependency files changed by ${pullRequest.user?.login}; this needs an approval from a maintainer`,
  };
}

function decide(raw) {
  let verdict;
  try {
    verdict = JSON.parse(raw);
  } catch {
    verdict = null;
  }
  const result = verdict?.result;
  const findings = verdict?.findings;
  if (!Array.isArray(findings) || (result !== 'unchanged' && result !== 'changed')) {
    return { pass: false, reason: 'the check returned no usable verdict', findings: [] };
  }
  if (result === 'unchanged' && findings.length === 0) {
    return { pass: true, reason: 'the update changes nothing a caller can observe', findings };
  }
  return { pass: false, reason: 'the update changes behaviour or API text', findings };
}

// Whether text carries a recognisable piece of secret: as written or reversed,
// in hex, or in base64 at any byte alignment, with or without separators
// between the characters. A model that is talked into it can still encode a
// secret in a form this does not know, so this backs up the file confinement
// of the run and does not replace it.
function leaks(text, secret) {
  if (!secret) {
    return false;
  }
  const squeeze = (value) => value.replace(/[^A-Za-z0-9+/=]/g, '').toLowerCase();
  const reversed = [...secret].reverse().join('');
  // Base64 depends on where the secret starts within a 3-byte group. Padding it
  // to each alignment and dropping the group that holds the padding leaves the
  // characters that are the same wherever the secret sits.
  const base64 = (value) => [0, 1, 2].map(
    (shift) => Buffer.from('x'.repeat(shift) + value).toString('base64').slice(shift === 0 ? 0 : 4, -4),
  );
  const forms = [
    secret,
    reversed,
    Buffer.from(secret).toString('hex'),
    ...base64(secret),
    ...base64(reversed),
  ].map(squeeze);
  const haystack = squeeze(text);
  return forms.some((form) => {
    for (let start = 0; start + LEAK_WINDOW <= form.length; start += 1) {
      if (haystack.includes(form.slice(start, start + LEAK_WINDOW))) {
        return true;
      }
    }
    return false;
  });
}

// Whether a diff is more than a model can be trusted to have read whole: too
// much of it, or a line so long that the tool reading the file may not return
// all of it. Both are counted in bytes, which is never fewer than the
// characters the reading tool counts in.
function tooLong(diff, { maxBytes, maxLineBytes }) {
  // A comparison with NaN is false, so a limit that is missing would let every diff through.
  if (!Number.isFinite(maxBytes) || !Number.isFinite(maxLineBytes)) {
    throw new TypeError('tooLong needs a number for maxBytes and for maxLineBytes');
  }
  return Buffer.byteLength(diff) > maxBytes
    || diff.split('\n').some((line) => Buffer.byteLength(line) > maxLineBytes);
}

// The findings quote text a dependency's authors wrote. Escaped this way the
// result is still the same JSON and cannot close the block it is shown in.
function renderFindings(findings) {
  const escapes = { '<': '\\u003c', '>': '\\u003e', '&': '\\u0026' };
  return JSON.stringify(findings, null, 2).replace(/[<>&]/g, (character) => escapes[character]);
}

module.exports = { FILE_LIST_LIMIT, touchesDependencies, approvers, plan, decide, leaks, tooLong, renderFindings };
