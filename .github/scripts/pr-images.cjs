const DEPENDABOT = 49699333;
const BUILD = '.github/workflows/logos_build-and-push-docker.yml';
const CLEANUP = '.github/workflows/logos_cleanup-pr-builds.yml';

function validId(id) {
  return Number.isSafeInteger(id) && id > 0;
}

// A run title is only a lookup hint. Bind a build to the one PR in GitHub's
// event so that the publisher's run name also identifies the correct worker.
function requestNumber(run, event, cleanup) {
  const pattern = cleanup ? /^close-([1-9]\d*)$/ : /^pr-([1-9]\d*)-([a-f0-9]{40})$/;
  const match = pattern.exec(run.display_title);
  const number = Number(match?.[1]);
  if (!validId(number) || (!cleanup && match[2] !== run.head_sha)) return null;
  if (!Array.isArray(event.pull_requests)) return null;
  if (cleanup && event.pull_requests.length === 0) return number;
  return event.pull_requests.length === 1 && event.pull_requests[0]?.number === number ? number : null;
}

function matchesPull(run, pull, repoId, cleanup) {
  if (pull.base?.repo?.id !== repoId || pull.base.ref !== 'main' ||
      pull.head?.repo?.id !== repoId || pull.state !== (cleanup ? 'closed' : 'open')) return false;
  if (!/^[a-f0-9]{40}$/.test(pull.head.sha)) return false;
  if (run.head_sha === pull.head.sha && run.head_branch === pull.head.ref) return true;
  // A merged close event can refer to the merge on main and have no PR list.
  return cleanup && pull.merged === true && run.head_branch === 'main' && run.head_sha === pull.merge_commit_sha;
}

async function resolvePullRequest({ github, context }) {
  const { repository, workflow_run: event } = context.payload;
  const repoId = repository?.id;
  if (!validId(repoId) || !validId(event?.id) || event.head_repository?.id !== repoId) return null;

  // Fetch the original workflow path, actors and title from GitHub. Never
  // consume a file or a checkout from the requesting run.
  const { data: run } = await github.rest.actions.getWorkflowRun({ ...context.repo, run_id: event.id });
  if (run.event !== 'pull_request' || run.conclusion !== 'success' || run.head_repository?.id !== repoId ||
      run.head_sha !== event.head_sha || run.run_attempt !== event.run_attempt) return null;
  const cleanup = run.path === CLEANUP;
  if (!cleanup && run.path !== BUILD) return null;
  const number = requestNumber(run, event, cleanup);
  if (!number) return null;

  const { data: pull } = await github.rest.pulls.get({ ...context.repo, pull_number: number });
  if (pull.number !== number || !matchesPull(run, pull, repoId, cleanup)) return null;
  const actors = [run.actor, pull.user];
  if (run.triggering_actor !== undefined) actors.push(run.triggering_actor);
  if (!actors.every(actor => validId(actor?.id))) return null;
  const publish = !cleanup && !actors.some(actor => actor.id === DEPENDABOT);
  return { number, sha: pull.head.sha, operation: cleanup ? 'cleanup' : 'build', publish };
}

module.exports = { resolvePullRequest };
