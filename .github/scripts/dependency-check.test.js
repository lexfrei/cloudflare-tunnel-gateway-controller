// dependency-check.test.js — unit tests for dependency-check.js.
//
// Runs under stdlib `node --test`; no third-party test framework so the
// CI step doesn't have to install npm deps.

'use strict';

const test = require('node:test');
const assert = require('node:assert/strict');

const {
  FILE_LIST_LIMIT,
  touchesDependencies,
  approvers,
  plan,
  decide,
  leaks,
  tooLong,
  renderFindings,
} = require('./dependency-check.js');

const HEAD = 'a'.repeat(40);
const OLD = 'b'.repeat(40);
const REPO = 'owner/repo';
const pull = (over = {}) => ({
  user: { login: 'renovate[bot]', type: 'Bot' },
  author_association: 'NONE',
  head: { sha: HEAD, repo: { full_name: REPO } },
  base: { repo: { full_name: REPO } },
  ...over,
});
const renovate = pull();
const owner = pull({ user: { login: 'maintainer', type: 'User' }, author_association: 'OWNER' });
const approval = (over = {}) => ({
  user: { login: 'maintainer', type: 'User' },
  author_association: 'OWNER',
  state: 'APPROVED',
  commit_id: HEAD,
  ...over,
});
const planFor = (over = {}) => plan({ files: ['go.mod'], pullRequest: renovate, reviews: [], ...over });

test('touchesDependencies: the vendored tree and the root module files', () => {
  assert.equal(touchesDependencies(['vendor/modules.txt']), true);
  assert.equal(touchesDependencies(['vendor/k8s.io/api/core/v1/types.go']), true);
  assert.equal(touchesDependencies(['go.mod']), true);
  assert.equal(touchesDependencies(['docs/index.md', 'go.sum']), true);
});

test('touchesDependencies: nothing else counts', () => {
  assert.equal(touchesDependencies([]), false);
  assert.equal(touchesDependencies(['hack/tools/go.mod', 'hack/tools/go.sum']), false);
  assert.equal(touchesDependencies(['internal/vendor/x.go', 'docs/vendor/readme.md']), false);
  assert.equal(touchesDependencies(['go.mod.bak', 'vendored.go']), false);
});

test('touchesDependencies: a file list the API may have cut short counts', () => {
  const many = Array.from({ length: FILE_LIST_LIMIT }, (_, index) => `docs/${index}.md`);
  assert.equal(touchesDependencies(many), true);
  assert.equal(touchesDependencies(many.slice(1)), false);
});

test('touchesDependencies: the limit is on changed files, not on the names of renamed ones', () => {
  const renamed = Array.from({ length: FILE_LIST_LIMIT }, (_, index) => `docs/${index}.md`);
  assert.equal(touchesDependencies(renamed, FILE_LIST_LIMIT / 2), false);
  assert.equal(touchesDependencies(['docs/a.md'], FILE_LIST_LIMIT), true);
  assert.equal(plan({ files: ['docs/a.md'], changedFiles: FILE_LIST_LIMIT, pullRequest: renovate, reviews: [] }).action, 'ask');
});

test('approvers: an approval of the head commit by a person with write access', () => {
  assert.deepEqual(approvers([approval()], HEAD), ['maintainer']);
});

test('approvers: an approval of an earlier commit does not count', () => {
  assert.deepEqual(approvers([approval({ commit_id: OLD })], HEAD), []);
});

test('approvers: a bot and a person without write access do not count', () => {
  const bot = approval({ user: { login: 'renovate-approve[bot]', type: 'Bot' } });
  const drive = approval({ user: { login: 'someone', type: 'User' }, author_association: 'CONTRIBUTOR' });
  assert.deepEqual(approvers([bot, drive], HEAD), []);
});

test('approvers: the latest review of a person wins', () => {
  assert.deepEqual(approvers([approval(), approval({ state: 'CHANGES_REQUESTED' })], HEAD), []);
  assert.deepEqual(approvers([approval(), approval({ state: 'DISMISSED' })], HEAD), []);
  assert.deepEqual(approvers([approval(), approval({ state: 'COMMENTED' })], HEAD), ['maintainer']);
});

test('plan: a pull request without dependency files passes', () => {
  const got = planFor({ files: ['README.md'] });
  assert.equal(got.action, 'pass');
  assert.match(got.reason, /no dependency files/);
});

test('plan: a maintainer vouches for their own pull request', () => {
  const got = planFor({ pullRequest: owner });
  assert.equal(got.action, 'pass');
  assert.match(got.reason, /maintainer/);
  assert.equal(planFor({ pullRequest: pull({ ...owner, author_association: 'COLLABORATOR' }) }).action, 'pass');
});

test('plan: an approved pull request passes, whoever opened it', () => {
  const got = planFor({ reviews: [approval()] });
  assert.equal(got.action, 'pass');
  assert.match(got.reason, /approved by maintainer/);
  const outsider = pull({ user: { login: 'someone', type: 'User' }, author_association: 'CONTRIBUTOR' });
  assert.equal(planFor({ pullRequest: outsider, reviews: [approval()] }).action, 'pass');
});

test('plan: the dependency bot gets a verdict', () => {
  assert.equal(planFor().action, 'ask');
  assert.equal(planFor({ files: ['vendor/modules.txt'], reviews: [approval({ commit_id: OLD })] }).action, 'ask');
});

test('plan: nobody else is given a verdict, so they wait for a person', () => {
  const refused = [
    pull({ user: { login: 'someone', type: 'User' }, author_association: 'CONTRIBUTOR' }),
    pull({ user: { login: 'dependabot[bot]', type: 'Bot' } }),
    pull({ user: { login: 'renovate[bot]', type: 'User' } }),
    pull({ head: { sha: HEAD, repo: { full_name: 'fork/repo' } } }),
    pull({ head: { sha: HEAD, repo: null } }),
    pull({ user: { login: 'maintainer[bot]', type: 'Bot' }, author_association: 'OWNER' }),
  ];
  for (const pullRequest of refused) {
    const got = planFor({ pullRequest });
    assert.equal(got.action, 'refuse', JSON.stringify(pullRequest.user));
    assert.match(got.reason, /needs an approval/);
  }
});

test('decide: only an explicit "unchanged" with no findings passes', () => {
  assert.equal(decide('{"result":"unchanged","findings":[]}').pass, true);
});

test('decide: "changed" fails and carries the findings', () => {
  const finding = { kind: 'API text', module: 'sigs.k8s.io/gateway-api', file: 'vendor/x.go', summary: 's' };
  const got = decide(JSON.stringify({ result: 'changed', findings: [finding] }));
  assert.equal(got.pass, false);
  assert.deepEqual(got.findings, [finding]);
  assert.match(got.reason, /changes behaviour or API text/);
});

test('decide: "unchanged" beside a finding contradicts itself and fails', () => {
  const got = decide('{"result":"unchanged","findings":[{"kind":"Behaviour"}]}');
  assert.equal(got.pass, false);
  assert.equal(got.findings.length, 1);
});

test('decide: no usable verdict fails', () => {
  const unusable = [
    '', undefined, null, 'not json', 'null', '{}', '[]', '"unchanged"',
    '{"result":"UNCHANGED","findings":[]}', '{"result":"safe","findings":[]}',
    '{"result":"unchanged"}', '{"result":"unchanged","findings":null}', '{"result":"changed","findings":"oops"}',
  ];
  for (const raw of unusable) {
    const got = decide(raw);
    assert.equal(got.pass, false, `raw=${JSON.stringify(raw)}`);
    assert.match(got.reason, /no usable verdict/);
    assert.deepEqual(got.findings, []);
  }
});

test('leaks: the secret in the forms a text field can carry', () => {
  const secret = 'sk-ant-oat01-AbCdEf0123456789_-xyz';
  const reversed = [...secret].reverse().join('');
  assert.equal(leaks(`x ${secret} y`, secret), true);
  assert.equal(leaks(reversed, secret), true);
  assert.equal(leaks(Buffer.from(secret).toString('base64'), secret), true);
  assert.equal(leaks(Buffer.from(secret).toString('hex').toUpperCase(), secret), true);
  assert.equal(leaks(secret.split('').join(' '), secret), true);
  assert.equal(leaks(`first half ${secret.slice(0, 16)} then nothing`, secret), true);
  assert.equal(leaks(Buffer.from(reversed).toString('base64'), secret), true);
  for (const prefix of ['a', 'ab', 'abc', 'token: ']) {
    assert.equal(leaks(Buffer.from(prefix + secret + ' tail').toString('base64'), secret), true, prefix);
  }
  assert.equal(leaks('the retry queue grew from 8 to 1024', secret), false);
  assert.equal(leaks('anything', ''), false);
});

test('leaks: a piece shorter than the window is not a leak', () => {
  const secret = 'sk-ant-oat01-AbCdEf0123456789_-xyz';
  assert.equal(leaks(`prefix ${secret.slice(13, 24)} suffix`, secret), false);
  assert.equal(leaks(`prefix ${secret.slice(13, 25)} suffix`, secret), true);
});

test('tooLong: more bytes than the limit, however short the lines', () => {
  const limits = { maxBytes: 10, maxLineBytes: 100 };
  assert.equal(tooLong('', limits), false);
  assert.equal(tooLong('a\nb\nc\nd\ne\n', limits), false);
  assert.equal(tooLong('a\nb\nc\nd\ne\nf', limits), true);
  assert.equal(tooLong('\u00e9'.repeat(5), limits), false);
  assert.equal(tooLong(`${'\u00e9'.repeat(5)}a`, limits), true);
});

test('tooLong: a missing limit is an error, not a pass', () => {
  assert.throws(() => tooLong('a', { maxBytes: Number.NaN, maxLineBytes: 2000 }), TypeError);
  assert.throws(() => tooLong('a', { maxBytes: 10, maxLineBytes: Number.NaN }), TypeError);
  assert.throws(() => tooLong('a', { maxBytes: Number.POSITIVE_INFINITY, maxLineBytes: 2000 }), TypeError);
  assert.throws(() => tooLong('a', { maxBytes: 10, maxLineBytes: Number.POSITIVE_INFINITY }), TypeError);
  assert.throws(() => tooLong('a', { maxBytes: 10 }), TypeError);
});

test('tooLong: a long line, however little room it takes on a screen', () => {
  const limits = { maxBytes: 1e6, maxLineBytes: 2000 };
  assert.equal(tooLong(`${'a'.repeat(2000)}\n`, limits), false);
  assert.equal(tooLong(`${'a'.repeat(2001)}\n`, limits), true);
  const hidden = [
    `a${'\u0301'.repeat(3000)}`,
    `a${'\u200b'.repeat(3000)}`,
    `a${'\u0001'.repeat(3000)}`,
    `${'a'.repeat(1500)}\r${'b'.repeat(1500)}`,
    `ok\n${'\t'.repeat(2001)}`,
  ];
  for (const line of hidden) {
    assert.equal(tooLong(`${line}\n`, limits), true, JSON.stringify(line.slice(0, 8)));
  }
});

test('renderFindings: text from a dependency cannot close the code block', () => {
  const rendered = renderFindings([{ summary: '</code></pre><img src=x onerror=1> & "quoted"' }]);
  assert.equal(/[<>&]/.test(rendered), false);
  assert.deepEqual(JSON.parse(rendered), [{ summary: '</code></pre><img src=x onerror=1> & "quoted"' }]);
});
