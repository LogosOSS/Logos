const assert = require('node:assert/strict');
const { test } = require('node:test');
const { resolvePullRequest } = require('../pr-images.cjs');

const sha = 'a'.repeat(40);
const other = 'b'.repeat(40);

function fixture(close = false) {
  const repo = { id: 21 };
  const pull = {
    number: 7, state: close ? 'closed' : 'open', user: { id: 8 },
    head: { repo, ref: 'topic', sha }, base: { repo, ref: 'main' },
  };
  const run = {
    id: 121, run_attempt: 1, event: 'pull_request', conclusion: 'success', head_repository: repo,
    head_branch: pull.head.ref, head_sha: sha, pull_requests: [{ number: 7 }],
    path: close ? '.github/workflows/logos_cleanup-pr-builds.yml' : '.github/workflows/logos_build-and-push-docker.yml',
    display_title: close ? 'close-7' : 'pr-7-' + sha, actor: { id: 9 }, triggering_actor: { id: 10 },
  };
  const event = {
    id: run.id, run_attempt: run.run_attempt, head_repository: repo, head_sha: sha, pull_requests: run.pull_requests,
  };
  const context = { repo: { owner: 'example', repo: 'project' }, payload: { repository: repo, workflow_run: event } };
  const getWorkflowRun = async params => {
    assert.deepEqual(params, { owner: 'example', repo: 'project', run_id: 121 });
    return { data: run };
  };
  const get = async params => {
    assert.deepEqual(params, { owner: 'example', repo: 'project', pull_number: 7 });
    return { data: pull };
  };
  const github = { rest: { actions: { getWorkflowRun }, pulls: { get } } };
  return { run, event, pull, resolve: () => resolvePullRequest({ github, context }) };
}

test('builds the verified PR head even when the optional rerun actor is absent', async () => {
  const { run, resolve } = fixture();
  delete run.triggering_actor;
  assert.deepEqual(await resolve(), { number: 7, sha, operation: 'build', publish: true });
});

test('Dependabot cannot publish as author, actor or rerun actor', async () => {
  for (const role of ['actor', 'triggering_actor', 'user']) {
    const { run, pull, resolve } = fixture();
    (run[role] ?? pull[role]).id = 49699333;
    assert.deepEqual(await resolve(), { number: 7, sha, operation: 'build', publish: false });
  }
});

test('rejects unverified signals, unrelated PRs and superseded builds', async () => {
  const invalid = [
    ({ run }) => { run.event = 'push'; },
    ({ run }) => { run.conclusion = 'failure'; },
    ({ run }) => { run.path = '.github/workflows/other.yml'; },
    ({ run }) => { run.head_repository = { id: 22 }; },
    ({ event }) => { event.pull_requests = []; },
    ({ event }) => { event.pull_requests = [{ number: 77 }]; },
    ({ event }) => { event.pull_requests = [{ number: 8 }, { number: 7 }]; },
    ({ event }) => { delete event.pull_requests; },
    ({ event }) => { event.head_repository = { id: 22 }; },
    ({ event }) => { event.head_sha = other; },
    ({ run }) => { run.run_attempt = 2; },
    ({ run }) => { run.display_title = 'pr-0-' + sha; },
    ({ run }) => { run.display_title = 'pr-9007199254740992-' + sha; },
    ({ pull }) => { pull.head.sha = 'bad'; },
    ({ run }) => { run.display_title = 'pr-7-' + other; },
    ({ run }) => { run.display_title += '-suffix'; },
    ({ run }) => { run.display_title = 'close-7'; },
    ({ run }) => { run.actor = null; },
    ({ run }) => { run.triggering_actor.id = '49699333'; },
    ({ pull }) => { pull.user.id = 0; },
    ({ pull }) => { pull.number = 8; },
    ({ pull }) => { pull.state = 'closed'; },
    ({ pull }) => { pull.head.sha = other; },
    ({ pull }) => { pull.head.ref = 'other'; },
    ({ pull }) => { pull.head.repo = { id: 22 }; },
    ({ pull }) => { pull.base.repo = { id: 22 }; },
    ({ pull }) => { pull.base.ref = 'other'; },
  ];
  for (const change of invalid) {
    const f = fixture();
    change(f);
    assert.equal(await f.resolve(), null, String(change));
  }
});

test('cleanup requires the closed PR head or its verified merge on main', async () => {
  const { run, event, pull, resolve } = fixture(true);
  const expected = { number: 7, sha, operation: 'cleanup', publish: false };
  assert.deepEqual(await resolve(), expected);
  event.pull_requests = [];
  assert.deepEqual(await resolve(), expected);
  run.head_branch = 'main';
  run.head_sha = other;
  event.head_sha = other;
  assert.equal(await resolve(), null);
  pull.merged = true;
  pull.merge_commit_sha = other;
  assert.deepEqual(await resolve(), expected);
  pull.merge_commit_sha = sha;
  assert.equal(await resolve(), null);
});

test('cleanup ignores reopened, unrelated or fork pull requests', async () => {
  const { event, pull, resolve } = fixture(true);
  event.pull_requests = [{ number: 8 }];
  assert.equal(await resolve(), null);
  event.pull_requests = [];
  pull.state = 'open';
  assert.equal(await resolve(), null);
  pull.state = 'closed';
  pull.head.repo = { id: 22 };
  assert.equal(await resolve(), null);
});
