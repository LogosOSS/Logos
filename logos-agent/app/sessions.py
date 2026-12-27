"""Session lifecycle: start, supervise, pause, resume, finish.

One session is one agent run in one container. The manager here owns three
concerns that have to stay together to be correct:

1. **Admission.** Queued sessions start only while the platform has spare
   serving capacity (see :mod:`capacity`), and never more than the configured
   number in parallel.
2. **Yielding.** Running sessions are paused the moment user traffic needs the
   GPUs back, and resume when it does not. Pausing freezes the process tree,
   so a session resumes mid-task rather than starting over.
3. **Settlement.** When a container exits, its result file is read, the
   outcome recorded, a pull request opened if requested, and the container removed.

The scheduler loop is a single task; per-session supervision runs as one task
each, so a slow session cannot hold up admission of the others.
"""

from __future__ import annotations

import asyncio
import json
import logging
import os
import re
import secrets
import time
from datetime import datetime, timedelta, timezone
from pathlib import Path
from typing import Any
from urllib.parse import quote, urlsplit

from . import (
    attachments,
    capacity,
    controls,
    conventions,
    db,
    disclosure,
    docker_engine,
    egress_proxy,
    github,
    github_broker,
    inference_settings,
    memory_budget,
    memory_usage,
    model_policy,
    repository_context,
    upstream,
    verification_scratch,
    worker_runtime,
)
from .artifacts import read_artifact_text
from .asyncio_tasks import cancel_and_wait
from .config import (
    CLOSES_FILE,
    INTERRUPTION_FILE,
    REPLY_DIR,
    REPLY_FILE,
    REVIEW_COMMENTS_FILE,
    REVIEW_FINDING_CHARS,
    REVIEWED_SHA_FILE,
    settings,
)
from .db import cache_volume_for
from .schemas import TERMINAL_STATUSES, EventKind, SessionStatus

logger = logging.getLogger(__name__)

# How long output may wait before it is written, and how much of it goes into
# one row. Half a second is below what a person notices between the agent
# printing a line and the line appearing; twenty lines keeps a burst from
# writing a row each.
LOG_FLUSH_S = 0.5
LOG_BATCH_LINES = 20
# How many lines may wait to be written before the reader is made to wait.
# Twenty flushes' worth: enough to absorb a burst, small enough that a
# runaway session cannot grow it into a memory problem.
LOG_QUEUE_MAX = 2000

# How long shutdown may spend freezing running sessions. Below the stop
# grace period the compose file gives this service, so the work finishes
# before Docker stops waiting.
STAND_DOWN_S = 20.0
MAINTENANCE_INTERVAL_S = 15.0
# How often running sessions' GitHub requests are looked for (github_broker).
GITHUB_BROKER_INTERVAL_S = 3.0

# What the agent phase prints when it wants its spending known — the only
# channel it has, holding no credential and reaching nothing but the model
# gateway.
# `out=` is absent until the agent's invocation reports its total: the
# usage on an assistant event is the count as the turn began, and the output
# figure only exists at the end of a run.
_USAGE_LINE = re.compile(r"^\[usage\]\s+in=(?P<tin>\d+)(?:\s+out=(?P<tout>\d+))?")

# Container names must be unique and stable so a restarted service can find
# the container belonging to a session again.
_CONTAINER_PREFIX = "logos-agent-session-"

# Deliberately excludes "." and "/": a workspace name is one path segment of
# the branch, and allowing either would let a name like "a/../../main" walk out
# of the prefix. The API sanitises names on the way in as well; this is the
# check that has to hold even if that one is changed.
_BRANCH_SAFE = re.compile(r"[^a-zA-Z0-9_-]")

# How long a cancel waits for an in-flight launch to settle. Long enough for
# a stopped helper container to be reaped, short enough that a wedged Docker
# call cannot hold the cancel API open.
_CANCEL_LAUNCH_WAIT_S = 60.0

# GitHub rejects a comment body longer than 65536 characters; the margin
# leaves room for the truncation note.
_MAX_REPLY_CHARS = 60000

# How often an undelivered answer is retried before it is left alone.
_MAX_REPLY_ATTEMPTS = 5

# What a review reply has already delivered, kept in the session's state
# directory — the runner's own, out of the agent's reach — so an attempt
# that dies halfway resumes where it stopped instead of answering a thread
# twice: the comment ids whose answers are in their threads, the thread
# ids that are dealt with, and whether the summary and the re-requested
# review have gone out.
_REVIEW_REPLY_STATE_FILE = "review_reply_state.json"
_CHECKOUT_BASELINE_FILE = "checkout_baseline.json"

# GraphQL error types that will not change on a retry: the thread is gone,
# or this token may never act on it. Everything else — rate limits, server
# errors, an unparseable query — is handed back to the retry.
_PERMANENT_RESOLUTION_ERRORS = frozenset({"NOT_FOUND", "FORBIDDEN", "UNAUTHENTICATED"})


def _reply_marker(session_id: int, comment_id: int) -> str:
    """The hidden mark that ties a posted answer to the session that wrote it.

    An HTML comment, invisible in the thread. A reply that GitHub accepted
    but whose confirmation never arrived is still in its thread — on the
    next pass, this is how it is recognized as already delivered instead
    of being answered twice.
    """
    return f"<!-- logos reply {session_id} {comment_id} -->"


def _answer_marker(session_id: int) -> str:
    """The hidden mark of a session's single answer, the one that is posted
    as a whole where an answer always went — and of its first chunk, when
    the answer is too long for one comment and is said in order.

    Comment POSTs are not idempotent: a confirmation that never arrived
    leaves the answer posted without the delivery state ever learning of
    it. On the next pass, the mark on the pull request is how it is
    recognized as already delivered instead of being said twice.
    """
    return f"<!-- logos answer {session_id} -->"


def _answer_chunk_marker(session_id: int, chunk: int) -> str:
    """The hidden mark of the session's answer, continuation chunk ``chunk``.

    Deliberately its own mark per chunk, not the answer's: every chunk was
    posted on its own, so every chunk is reconciled on its own — a retry
    resumes after the chunks whose marks are already on the pull request,
    and says none of them twice.
    """
    return f"<!-- logos answer {session_id} chunk {chunk} -->"


def _summary_marker(session_id: int) -> str:
    """The hidden mark of a review's summary.

    Deliberately not the single answer's mark: a session can owe both —
    the summary posted while the review still stood, and the combined
    answer later, when the review is gone. If both carried one mark, the
    first would stand for the second, and the thread answers lost with the
    threads would never be said.
    """
    return f"<!-- logos summary {session_id} -->"


# How many sessions one request may have before the runner stops taking it
# up again. A launch that cannot work, or a task nothing can be made of:
# three attempts survives an accident and is few enough to notice.
_MAX_ATTEMPTS_PER_REQUEST = 3

# How long a workspace the runner created must have existed before it may be
# swept away. It covers the gap between a session being queued into a fresh
# workspace and being claimed, in which neither is active yet.
_WORKSPACE_IDLE_GRACE = timedelta(minutes=10)


def _footer(session_id: int, session: dict[str, Any] | None) -> str:
    """The model disclosure for text a session publishes.

    The launch records the model the session was actually driven by; a row
    from before that record falls back to what the policy resolves now.
    """
    model = str((session or {}).get("model") or "").strip() or model_policy.current().resolve(None)
    return disclosure.footer(model=model, session_id=session_id)


# Memory held for containers whose rows no longer count in the budget: a
# session being cancelled or settled until its container has stopped, and
# the screenshots that run after a session settled. Each holder owns its own
# entry, so one actor can never release what another one holds; two holds
# for the same container only over-reserve for a moment.
_held_memory: dict[object, int] = {}

# Docker states that confirm a container has no running processes.
_STOPPED_CONTAINER_STATES = frozenset({"created", "exited", "dead", "gone"})


def _hold(memory_mb: int) -> object:
    token = object()
    _held_memory[token] = memory_mb
    return token


def _release(token: object | None) -> None:
    if token is not None:
        _held_memory.pop(token, None)


async def _release_when_stopped(
    token: object | None,
    container_id: str | None,
    *,
    helper: _Helper | None = None,
    launch: _Launch | None = None,
    poll_s: float = 5,
) -> None:
    """Return memory only after Docker confirms that every owner has stopped."""
    if token is None:
        return
    try:
        if launch is not None:
            await launch.settled.wait()
        if container_id:
            await _wait_for_container_stop(container_id, poll_s)
        if helper is not None:
            helper_id = await helper.started_container()
            if helper_id:
                await _wait_for_container_stop(helper_id, poll_s)
    finally:
        _release(token)


async def _wait_for_container_stop(container_id: str, poll_s: float) -> None:
    while True:
        try:
            state, _ = await docker_engine.container_state(container_id)
            if state in _STOPPED_CONTAINER_STATES:
                return
        except Exception as exc:
            logger.info("could not inspect container %s: %s", container_id, exc)
        await asyncio.sleep(poll_s)


_release_tasks: set[asyncio.Task] = set()


def _release_in_background(
    token: object | None, container_id: str | None, helper: _Helper | None = None, launch: _Launch | None = None
) -> None:
    """Release a hold once its container stopped, without making the caller wait for it.

    The caller may be a settlement that runs under the admission lock (a
    failed launch); waiting there for a container to stop would stall the
    scheduler.
    """
    if token is None:
        return
    if not container_id and helper is None and launch is None:
        _release(token)
        return
    task = asyncio.create_task(_release_when_stopped(token, container_id, helper=helper, launch=launch))
    _release_tasks.add(task)
    task.add_done_callback(_release_tasks.discard)


async def _remove_held_container(token: object, container_id: str | None) -> None:
    """Return a container's memory after removal or hand the hold to the stop watcher."""
    try:
        if container_id:
            await docker_engine.remove_container(container_id)
            container_id = None
    except Exception as exc:
        logger.warning("could not remove container %s: %s", container_id, exc)
    finally:
        _release_in_background(token, container_id)


def _memory_of(session: dict[str, Any] | None) -> int:
    return int((session or {}).get("memory_mb") or settings.session_memory_mb)


def held_memory_mb() -> int:
    return sum(_held_memory.values())


async def reserved_memory_mb() -> int:
    """The memory live sessions and the held containers of finished ones reserve."""
    return await db.reserved_memory_mb(settings.session_memory_mb) + held_memory_mb()


async def memory_admission_block(control: controls.Controls, *, override_mb: int | None = None) -> str:
    """Why the host's memory budget has no room for one more session, or an empty string."""
    budget = memory_budget.current()
    if override_mb is not None:
        ceiling = memory_budget.override_ceiling_mb()
        if ceiling is None:
            return "the runner memory budget is unavailable for a custom RAM limit"
        if override_mb > ceiling:
            return f"the requested {override_mb} MiB exceeds this runner's {ceiling} MiB limit"
    if budget is None:
        return ""
    return budget.admission_block(
        reserved_mb=await reserved_memory_mb(), session_mb=override_mb or control.session_memory_mb
    )


async def remote_admission_block(control: controls.Controls, *, active: int, override_mb: int | None = None) -> str:
    """Why new remote sessions cannot start; local GPU measurements are irrelevant."""
    if not inference_settings.remote_transport_configured():
        return "The remote inference relay is not configured"
    blocked = control.admission_block(override_mb)
    if blocked:
        return blocked
    if active >= control.parallel_for(override_mb):
        return "The runner has reached its parallel session limit"
    return await memory_admission_block(control, override_mb=override_mb)


# The memory each session was started with, from the claim or, after a
# restart, from its row. Its helpers get the same limit.
_session_memory: dict[int, int] = {}


def _remember_memory(session: dict[str, Any]) -> None:
    value = session.get("memory_mb")
    if value:
        _session_memory[int(session["id"])] = int(value)


async def _session_memory_mb(session_id: int) -> int | None:
    """The memory a session was started with, or None for a row that recorded none."""
    if session_id in _session_memory:
        return _session_memory[session_id]
    value = await db.session_memory_mb(session_id)
    if value:
        _session_memory[session_id] = int(value)
    return value


def _proxy_url(base: str, session_id: int, token: str) -> str:
    """The proxy address with the session's credentials in it."""
    parts = urlsplit(base)
    netloc = f"session-{session_id}:{quote(token, safe='')}@{parts.hostname}"
    if parts.port:
        netloc += f":{parts.port}"
    return f"{parts.scheme or 'http'}://{netloc}"


def resumption_base(session: dict[str, Any]) -> str:
    """Resume a requested review at the PR head and other work at its published branch or base."""
    if session.get("trigger_kind") == "review-request":
        target = re.fullmatch(r"issue:(\d+)", str(session.get("reply_target") or ""))
        if target:
            return f"refs/pull/{target.group(1)}/head"
    branch = str(session.get("branch_name") or "")
    if branch and (session.get("pr_url") or not branch.startswith(settings.branch_prefix)):
        return branch
    return str(session.get("repo_base_branch") or "main")


def _fork_environment(push_repo_slug: str | None) -> dict[str, str]:
    """The finalizer's view of a fork the session pushes to, if any."""
    if not push_repo_slug:
        return {}
    return {
        "LOGOS_PUSH_REPO_URL": f"https://github.com/{push_repo_slug}.git",
        "LOGOS_PUSH_REPO_SLUG": push_repo_slug,
    }


def _uses_repository_sandbox(session: dict[str, Any]) -> bool:
    """Whether a session works on a linked repository (cache, proxy, GitHub requests).

    Never a fleet session: it holds the whole fleet's evidence, and its link only supplies a checkout.
    """
    return (
        bool(session.get("repo_slug"))
        and session.get("team_repository_id") is not None
        and session.get("trigger_kind") != "security-fleet"
    )


def container_name(session_id: int) -> str:
    return f"{_CONTAINER_PREFIX}{session_id}"


def _sessions_lane(
    sessions: list[dict[str, Any]], policy: model_policy.ModelPolicy
) -> frozenset[tuple[str, str]] | None:
    """The deployments these sessions are served by, or None without sessions.

    Whether to hand capacity back is a question about the models the
    runner's sessions use. A model of the key that no session uses — an
    embedding or speech lane that reports no engine observation — must not
    make that reading unknown and pause, or hold back, unrelated work.
    """
    local = [session for session in sessions if not inference_settings.is_remote(session)]
    if not local:
        return None
    lanes = [policy.lane(policy.resolve(session.get("model"))) or frozenset() for session in local]
    return frozenset().union(*lanes)


def _ours_by_model(running: list[dict[str, Any]], policy: model_policy.ModelPolicy) -> dict[str, int]:
    """How many sessions this runner is running, per model they run on.

    Per model rather than in total: subtracting five sessions on one model
    from another model's figures would turn somebody else's busy lane into
    an idle-looking one, which is the opposite of the mistake this exists to
    prevent.
    """
    counted: dict[str, int] = {}
    for session in running:
        if inference_settings.is_remote(session):
            continue
        # Under the name the platform's own figures use: a session created
        # with an alias would otherwise be counted under a key that matches
        # no lane, and the discount would quietly do nothing.
        name = policy.canonical(policy.resolve(session.get("model")))
        if name:
            counted[name] = counted.get(name, 0) + 1
    return counted


def _fallback_subject(session: dict[str, Any]) -> str:
    """A serviceable commit subject for a session that wrote none.

    Says what the session was for, in a sentence — the agent's own line is
    better and is preferred, but a commit should never be titled after the
    first line of the task it was handed.
    """
    ref = repository_context.local_ref(str(session.get("trigger_ref") or ""))
    match = re.match(r"^(issue|pr|thread)-(\d+)", ref)
    if not match:
        return ""
    kind, number = match.group(1), match.group(2)
    if kind == "issue":
        return f"Work on issue #{number}"
    if kind == "thread":
        return f"Answer the question on #{number}"
    if "-review-" in ref:
        return f"Address the review on #{number}"
    return f"Carry on with pull request #{number}"


def branch_for(session_id: int, workspace_name: str) -> str:
    """The only branch a session is permitted to push.

    Derived from the session id rather than from anything the agent chooses,
    so two sessions can never collide and a session cannot aim its push at a
    protected branch.
    """
    safe_ws = _BRANCH_SAFE.sub("-", workspace_name)[:40].strip("-") or "workspace"
    return f"{settings.branch_prefix}{safe_ws}/session-{session_id}"


def artifact_dir(session_id: int) -> Path:
    return Path(settings.artifact_root) / str(session_id)


def state_dir(session_id: int) -> Path:
    """The runner's own per-session state.

    On the runner's filesystem, not on the artefact volume the agent writes
    to: the container mounts this directory read-only, so what the runner
    says into it — the pause mark — cannot be written back by the session.
    """
    return Path(settings.state_root) / str(session_id)


def publication_path(workspace_id: int) -> Path:
    """A successful push survives session retries outside agent-writable mounts."""
    return Path(settings.state_root) / "workspaces" / str(workspace_id) / "publication.json"


SSH_KNOWN_HOSTS = "/logos/ssh_known_hosts"
SSH_COMMAND = (
    "ssh -F /dev/null -o BatchMode=yes -o IdentitiesOnly=yes "
    "-o StrictHostKeyChecking=accept-new -o UpdateHostKeys=no "
    f"-o UserKnownHostsFile={SSH_KNOWN_HOSTS} -o GlobalKnownHostsFile=/dev/null"
)


def _uses_ssh(repo_url: str) -> bool:
    return repo_url.startswith(("ssh://", "git+ssh://", "ssh+git://")) or (
        "://" not in repo_url and bool(re.match(r"[^/]+:.+", repo_url))
    )


def _deploy_key_url(repo_url: str) -> str:
    if _uses_ssh(repo_url):
        return repo_url
    parsed = urlsplit(repo_url)
    if parsed.scheme not in {"https", "http"} or not parsed.hostname:
        raise ValueError("deploy-key checkout requires an SSH or HTTP repository URL")
    host = f"[{parsed.hostname}]" if ":" in parsed.hostname else parsed.hostname
    return f"ssh://git@{host}{parsed.path}"


def _give_to_session_user(path: Path) -> None:
    """Hand a host-side artefact path to the unprivileged session user.

    This service runs as root and creates the directories; the containers
    that write into them (sessions and screenshot containers) do not. Without
    the handover a session cannot create its own output at all. A failure is
    logged, not fatal: on a development machine the service itself runs
    unprivileged and the chown cannot work there.
    """
    try:
        os.chown(path, settings.session_uid, settings.session_uid)
    except OSError as exc:
        logger.warning("could not hand %s to session uid %s: %s", path, settings.session_uid, exc)


class _Helper:
    """One session's trusted helper container, while it is being run.

    The record exists before the create request is even awaited, so a
    cancel can never report success for a session whose credential-bearing
    container is about to exist. ``created`` is set when the create has
    settled — it returned an id, stored in ``container_id``, or raised,
    leaving it None. ``started`` is set when the start phase has resolved:
    the start returned or raised, or was skipped because a cancel landed
    during the create. Cancels wait on these in turn, so a stop always
    runs against a container whose state is known — never the 304 no-op of
    stopping something that is not running yet, and never for a container
    that has not been created at all.
    """

    def __init__(self) -> None:
        self.container_id: str | None = None
        self.created = asyncio.Event()
        self.started = asyncio.Event()

    async def started_container(self) -> str | None:
        """Wait for any in-flight create and start before attempting to stop or inspect the helper."""
        await self.created.wait()
        if self.container_id:
            await self.started.wait()
        return self.container_id


class _Launch:
    """One session's launch, from before its first await until it settles.

    The helper record above covers a container that is being created; this
    one covers the stretch *before* any container exists — resolving the
    workspace, ensuring its volume, resolving the artefact mountpoint. A
    cancel landing in there used to find nothing tracked at all, report a
    clean cancellation, and leave the resumed launch to run the
    credential-bearing prepare helper and start the agent anyway.

    So the launch registers itself synchronously before its first await.
    A cancel marks ``cancelled`` and waits for ``settled``; the launch
    checks the flag at every phase boundary — before the prepare helper,
    before creating the agent container, before starting it — and gives
    back whatever it had created. Cancellation is therefore observed by
    the launch itself rather than raced against its final transition.
    """

    def __init__(self) -> None:
        self.cancelled = False
        self.settled = asyncio.Event()


# How long a pushed commit's checks are worth waiting for. Long enough for
# a queue on a busy morning, short enough that a pull request whose checks
# never ran stops being asked about.
CHECK_WATCH_HORIZON_S = 6 * 60 * 60

# How far back a failure is still worth another attempt. A request that
# failed yesterday and was never taken up again has been overtaken by the
# repository; picking it up now would answer a thread nobody is reading.
RETRY_HORIZON_S = 6 * 60 * 60


def _older_than(moment: Any, seconds: float) -> bool:
    """Whether `moment` is further in the past than `seconds`.

    A row with no timestamp is not old — it is unknown, and giving up on
    the strength of a missing value is how a real follow-up gets dropped.
    """
    if not isinstance(moment, datetime):
        return False
    when = moment if moment.tzinfo else moment.replace(tzinfo=timezone.utc)
    return (datetime.now(timezone.utc) - when).total_seconds() > seconds


def _another_attempt_at(session: dict[str, Any]) -> str:
    """What a replacement session is told about the attempt before it."""
    reason = str(session.get("error") or "").strip()[:4000]
    return (
        "Your last attempt at this did not finish"
        + (f": {reason}" if reason else ".")
        + " This is the same piece of work, once more."
    )


class SessionManager:
    def __init__(self) -> None:
        self._supervisors: dict[int, asyncio.Task] = {}
        # The trusted helper container per session (prepare, finalize), while
        # it is running. Unlike the supervisor task it survives restart
        # reconciliation, where the finalizer runs without a supervisor at
        # all — and a cancel must be able to reach the credential-bearing
        # helper on that path too, not just the one the supervisor is in.
        self._helpers: dict[int, _Helper] = {}
        # The launch in flight per session, from before its first await. A
        # cancel that lands before any container exists is observed here.
        self._launches: dict[int, _Launch] = {}
        # Sessions whose pushed commit is being watched for its checks. The
        # intent itself is on the row; this only keeps a resumed follow-up
        # from starting a second poller for a session already being polled.
        self._watching_checks: set[int] = set()
        # What a helper printed before it failed, kept from the moment its
        # container is read to the moment the failure is raised — the
        # container is removed in between.
        self._last_helper_output: dict[int, str] = {}
        self._scheduler_task: asyncio.Task | None = None
        self._capacity_watch_task: asyncio.Task | None = None
        self._memory_task: asyncio.Task | None = None
        self._maintenance_task: asyncio.Task | None = None
        self._github_broker_task: asyncio.Task | None = None
        self._yield_lock = asyncio.Lock()
        self._capacity_quiet_since: float | None = None
        self._capacity_quiet_sample: tuple = ()
        self._spent_capacity_samples: dict[str, tuple[str, str]] = {}
        # Passes started out of band (see request_scheduler_pass), held until
        # they finish: the event loop keeps only a weak reference to a task.
        self._requested_passes: set[asyncio.Task] = set()
        self._stopping = asyncio.Event()
        # Serialises admission so two scheduler passes cannot both decide there
        # is room for the last slot.
        self._admission_lock = asyncio.Lock()
        # Serialises posting a session's answer: the settlement and the reply
        # sweep can reach the same session at the same moment, and without
        # this both would read reply_posted_at as unset and post twice.
        self._reply_lock = asyncio.Lock()
        self._last_reading: capacity.Reading = capacity.UNKNOWN
        # The platform id of this runner's key, resolved once: the
        # orchestrator splits a model's in-flight requests by that id, and
        # the discounted readings subtract this runner's share of them.
        # Distinct from `_own_api_key_id()` below — caching on the method name
        # would shadow the coroutine and crash every scheduler pass.
        self._cached_own_api_key_id: int | None = None
        # Set once the session image has been seen on this host.
        self._image_present = False

    # --- lifecycle --------------------------------------------------------

    async def start(self) -> None:
        await worker_runtime.bind_engine()
        # The session network is internal: no external egress at all, so the
        # only peer an agent container can reach is the model gateway that
        # sits on the same network. The egress network exists for the
        # trusted helper containers (prepare, finalize, screenshots).
        await docker_engine.ensure_network(settings.session_network, internal=True)
        await docker_engine.ensure_network(settings.session_egress_network)
        await docker_engine.ensure_volume(settings.artifact_volume, labels={"logos.agent": "artifacts"})
        await self._reconcile()
        await self.resume_check_watches()
        await self.resume_retries()
        self._scheduler_task = asyncio.create_task(self._scheduler_loop(), name="agent-scheduler")
        self._capacity_watch_task = asyncio.create_task(self._capacity_watch_loop(), name="agent-capacity-watch")
        self._memory_task = asyncio.create_task(memory_usage.monitor(), name="agent-memory-usage")
        self._maintenance_task = asyncio.create_task(self._maintenance_loop(), name="agent-maintenance")
        self._github_broker_task = asyncio.create_task(self._github_broker_loop(), name="agent-github-broker")

    async def stop(self) -> None:
        self._stopping.set()
        await cancel_and_wait(self._scheduler_task)
        await cancel_and_wait(self._capacity_watch_task)
        await cancel_and_wait(self._memory_task)
        await cancel_and_wait(self._maintenance_task)
        await cancel_and_wait(self._github_broker_task)
        passes = list(self._requested_passes)
        for task in passes:
            task.cancel()
        await asyncio.gather(*passes, return_exceptions=True)
        await self._stand_down()
        supervisors = list(self._supervisors.values())
        for task in supervisors:
            task.cancel()
        # The next worker may acquire the installation lock as soon as stop
        # returns. Finish removing interrupted helpers before that handover.
        await asyncio.gather(*supervisors, return_exceptions=True)
        await db.dispose()

    async def _stand_down(self) -> None:
        """Freeze what is running before this process goes away.

        A deploy replaces the runner and the model gateway together, and a
        session left running keeps talking to a gateway that is being
        restarted underneath it — losing the turn it was in the middle of.
        Frozen first it loses nothing: the container survives the deploy
        (sessions are not part of the compose stack), the row stays paused,
        the new runner adopts it, and the scheduler resumes it as soon as
        there is capacity. Pausing is not cancelling; the work continues
        mid-task.

        Bounded by the grace period Docker gives us. Whatever cannot be
        frozen in time is left running, which is exactly what happened
        before this existed.

        What is running is asked of the database rather than of this
        process's own bookkeeping: a launch cancelled between starting its
        container and registering a supervisor leaves nothing in memory and
        a live agent on the host — the very case the starting half of this
        exists for.
        """
        try:
            await asyncio.wait_for(self._freeze_running(), timeout=STAND_DOWN_S)
        except (TimeoutError, asyncio.TimeoutError):
            logger.warning("ran out of time pausing sessions; the rest keep running through the restart")
        except Exception as exc:
            # Shutdown continues whatever happens here. A session that could
            # not be frozen is a session that runs through the restart,
            # which is what it did before this existed.
            logger.warning("could not stand down cleanly: %s", exc)

    async def _freeze_running(self) -> None:
        running = await db.sessions_in_status(SessionStatus.RUNNING)
        if running:
            logger.info("standing down: pausing %s running session(s)", len(running))
            await asyncio.gather(
                *(self._pause(session, "the runner is restarting") for session in running),
                return_exceptions=True,
            )
        await self._freeze_starting()

    async def _freeze_starting(self) -> None:
        """Freeze containers whose row has not caught up with them yet.

        A launch stores the container id as part of the move to running, so
        between the start and that move there is a live agent the row knows
        nothing about — and `_pause` cannot help, because a starting row may
        not become paused. The container is frozen anyway, without touching
        the row: the restart reconciliation already knows this shape (a
        paused container under a starting row) and normalizes it through
        running, so the session resumes rather than losing its turn to the
        gateway being replaced.
        """
        starting = {int(session["id"]) for session in await db.sessions_in_status(SessionStatus.STARTING)}
        if not starting:
            return
        try:
            containers = await docker_engine.list_managed_containers()
        except Exception as exc:
            logger.warning("could not look for starting containers before shutting down: %s", exc)
            return
        for container in containers:
            labels = container.get("Labels") or {}
            if labels.get("logos.agent.helper"):
                continue
            label = labels.get("logos.agent.session") or ""
            if not label.isdigit() or int(label) not in starting:
                continue
            if (container.get("State") or "").lower() != "running":
                continue
            try:
                await docker_engine.pause_container(container.get("Id", ""))
                logger.info("froze the container of starting session %s for the restart", label)
            except Exception as exc:
                logger.warning("could not freeze the container of starting session %s: %s", label, exc)

    async def _reconcile(self) -> None:
        """Re-attach to reality after a restart.

        Sessions the database believes are running may have exited while the
        service was down, and containers may exist for sessions that were
        cancelled. Both leave the UI lying, so both are fixed here. A
        container that outran its row — the runner restarted between the
        container start and the RUNNING transition — is re-adopted: its id
        and derived branch are persisted into the row before supervision or
        settlement, so a later cancel or cleanup can still reach the
        credential-bearing agent.
        """
        # Enumeration must succeed before any work is resumed or admitted.
        containers = await docker_engine.list_managed_containers()

        # Snapshot the occupying rows before committing any of the
        # transitions: the status queries must see the state as it was at
        # startup, not the state this reconciliation writes. A STARTING row
        # that is normalized to RUNNING here would otherwise be returned by
        # the RUNNING query again — its container is already out of ``live``
        # by then, and the recovered session would be settled as vanished
        # while its supervisor keeps running it.
        occupying: list[tuple[SessionStatus, dict[str, Any]]] = []
        for status in (SessionStatus.STARTING, SessionStatus.RUNNING, SessionStatus.PAUSED, SessionStatus.FINALIZING):
            for session in await db.sessions_in_status(status):
                # Its helpers keep the memory it was started with across a
                # restart of the runner.
                _remember_memory(session)
                occupying.append((status, session))

        # Recover every leftover before any supervisor or finalizer can start.
        # A single session can leave several helpers and screenshots behind.
        active_ids = {session["id"] for _, session in occupying}
        live: dict[int, dict[str, Any]] = {}
        for container in containers:
            labels = container.get("Labels") or {}
            label = labels.get("logos.agent.session", "")
            sid = int(label) if label.isdigit() else None
            helper = labels.get("logos.agent.helper") or labels.get("logos.agent.screenshot")
            if sid in active_ids and not helper:
                if sid in live:
                    raise RuntimeError(f"multiple agent containers for session {sid} during recovery")
                live[sid] = container
            else:
                await self._remove_recovered_leftover(container["Id"], active_session=sid in active_ids)

        unstarted = []
        for status, session in occupying:
            sid = session["id"]
            container = live.pop(sid, None)
            if container is None:
                if (
                    status is SessionStatus.STARTING
                    and worker_runtime.active()
                    and not (state_dir(sid) / "agent-create-intent").exists()
                ):
                    # The claim can commit before the worker receives its reply.
                    # Only preparation may have run. Recover the same assignment
                    # after adopting all the other containers on this engine.
                    unstarted.append(session)
                    continue
                if status is SessionStatus.FINALIZING:
                    # The agent already exited cleanly — finalizing is only
                    # ever claimed on a clean exit — and the restart killed
                    # the first finalizer (its container is swept above by
                    # the helper label). The working copy is intact on the
                    # volume, and the finalizer is idempotent, so settling
                    # through a fresh run either completes the push or
                    # records a real failure; settling it as a vanished
                    # container instead would fail sessions whose work had
                    # in fact landed.
                    await self._settle(sid, exit_code=0, error=None)
                else:
                    await self._settle(sid, exit_code=None, error="container vanished during restart")
                continue
            container_id = container.get("Id", "")
            # Re-adopt the container's identity into the row, but by the
            # same atomic move that claims the state: the id and the
            # derived branch are stored as fields of the transition, so
            # a cancel that lands in the restart window either wins
            # before the id is stored (the transition then loses, and
            # the container is given back below by the id Docker told us
            # about) or reads the stored id and stops it itself. Neither
            # an id written into a terminal row nor a supervisor on a
            # row that is no longer ours is acceptable for a
            # credential-bearing agent.
            fields: dict[str, Any] = {}
            if session.get("container_id") != container_id:
                fields["container_id"] = container_id
            if not session.get("branch_name"):
                fields["branch_name"] = branch_for(sid, session["workspace_name"])
            state = (container.get("State") or "").lower()
            if state == "created":
                # The runner restarted between creating and starting the
                # container: the agent never ran, so there is no exit to
                # settle — settling it would record a success for work
                # that never happened. A 'starting' row continues what
                # the launch began; any other row is inconsistent (the id
                # is only stored once the start succeeded) and is failed
                # instead of trusted.
                if status is SessionStatus.STARTING:
                    try:
                        await docker_engine.start_container(container_id)
                    except Exception as exc:
                        await self._relinquish_container(container_id, _memory_of(session))
                        await self._settle(sid, exit_code=None, error=f"could not start recovered container: {exc}")
                    else:
                        if not await db.transition_session(sid, SessionStatus.RUNNING, **fields):
                            # A cancel that landed in the restart window
                            # owns the row; the agent must not keep
                            # running.
                            await self._relinquish_container(container_id, _memory_of(session))
                        else:
                            self._supervise(sid, container_id)
                else:
                    await self._settle(sid, exit_code=None, error="container was created but never started")
                continue
            if state in ("running", "paused"):
                target = SessionStatus.PAUSED if state == "paused" else SessionStatus.RUNNING
                if status is SessionStatus.STARTING and target is SessionStatus.PAUSED:
                    # starting -> paused is not an edge: a container the
                    # platform paused inside the start window normalizes
                    # through running first.
                    if not await db.transition_session(sid, SessionStatus.RUNNING, **fields):
                        await self._relinquish_container(container_id, _memory_of(session))
                        continue
                    fields = {}
                    if not await db.transition_session(sid, SessionStatus.PAUSED):
                        await self._relinquish_container(container_id, _memory_of(session))
                        continue
                elif status != target:
                    # A validated transition, not a raw update: a cancel
                    # that landed inside the restart window must not be
                    # overwritten with running/paused.
                    if not await db.transition_session(sid, target, **fields):
                        await self._relinquish_container(container_id, _memory_of(session))
                        continue
                self._supervise(sid, container_id)
            else:
                if status is SessionStatus.STARTING:
                    # An exited container found while the row is still
                    # 'starting' has no direct edge to a terminal state;
                    # normalize through running so settlement's
                    # transition is valid and can record the outcome.
                    if not await db.transition_session(sid, SessionStatus.RUNNING, **fields):
                        # A cancel that landed in the restart window owns
                        # the row and saw no container id yet; the
                        # exited container is removed here, by the id
                        # Docker told us about.
                        await self._relinquish_container(container_id, _memory_of(session))
                        continue
                    fields = {}
                # A finalizing row can also land here (the exited agent
                # container survives the restart until cleanup): settlement
                # re-runs the idempotent finalizer and settles from the
                # finalizing edge.
                _, exit_code = await docker_engine.container_state(container_id)
                await self._settle(sid, exit_code=exit_code, error=None)

        if any(not inference_settings.is_remote(session) for session in unstarted):
            # A fresh worker process has no cached local model policy yet.
            await model_policy.refresh()
        for session in unstarted:
            await self._launch(session)

    @staticmethod
    async def _remove_recovered_leftover(container_id: str, *, active_session: bool) -> None:
        try:
            await docker_engine.remove_container(container_id)
            return
        except Exception as exc:
            logger.warning("could not remove leftover container %s during startup: %s", container_id, exc)

        # The original process's holds are gone. Docker's configured cap also
        # covers screenshots, legacy rows and containers whose row was deleted.
        info = await docker_engine.inspect_container(container_id)
        if info is None or info.get("State", {}).get("Status") in _STOPPED_CONTAINER_STATES:
            return
        if active_session:
            # Replaying finalization beside its old helper can repeat its side effects.
            raise RuntimeError(f"helper {container_id} is still active during session recovery")
        limit = info.get("HostConfig", {}).get("Memory")
        if not isinstance(limit, int) or limit <= 0:
            raise RuntimeError(f"cannot establish the memory limit of leftover container {container_id}")
        megabyte = 1024 * 1024
        _release_in_background(_hold((limit + megabyte - 1) // megabyte), container_id)

    # --- scheduling -------------------------------------------------------

    async def _honor_cancel_requests(self) -> None:
        """Apply DB-flagged cancels through the runner-owned cancel path.

        Webservice unlink/retarget cannot stop Docker; it stamps
        ``error`` with ``cancel_requested:`` while leaving active sessions
        occupying their workspace. Honoring that here runs the same
        helper/container cleanup as the cancel API before occupancy frees.
        """
        for status in (
            SessionStatus.STARTING,
            SessionStatus.RUNNING,
            SessionStatus.PAUSED,
            SessionStatus.FINALIZING,
        ):
            for session in await db.sessions_in_status(status):
                error = str(session.get("error") or "")
                if not error.startswith("cancel_requested:"):
                    continue
                sid = int(session["id"])
                logger.info("honoring cancel request for session %s", sid)
                try:
                    await self.cancel(sid)
                except Exception:
                    logger.exception("could not honor cancel request for session %s", sid)

    @property
    def last_reading(self) -> capacity.Reading:
        return self._last_reading

    async def _scheduler_loop(self) -> None:
        while not self._stopping.is_set():
            try:
                await self.scheduler_pass()
            except asyncio.CancelledError:
                raise
            except Exception:
                logger.exception("scheduler pass failed")
            try:
                await asyncio.wait_for(self._stopping.wait(), timeout=max(0.1, settings.scheduler_interval_s))
            except asyncio.TimeoutError:
                pass

    async def _maintenance_loop(self) -> None:
        """Keep network and workspace upkeep off the capacity polling path."""
        while not self._stopping.is_set():
            try:
                # Answers that did not reach GitHub when their session
                # settled. Beside the pass rather than inside it: a pass is
                # about admitting and yielding, and every session creation
                # schedules one of those.
                await self.deliver_pending_replies()
            except asyncio.CancelledError:
                raise
            except Exception:
                logger.exception("retrying undelivered answers failed")
            try:
                await self.sweep_workspaces()
            except asyncio.CancelledError:
                raise
            except Exception:
                logger.exception("removing finished workspaces failed")
            try:
                # Follow-ups on pushed commits whose checks nobody has read
                # yet: the ones a restart interrupted, and the ones whose
                # last look found CI still running.
                await self.resume_check_watches()
            except asyncio.CancelledError:
                raise
            except Exception:
                logger.exception("taking up check follow-ups failed")
            try:
                # Requests whose failed session never got a replacement,
                # because the attempt to create one failed too.
                await self.resume_retries()
            except asyncio.CancelledError:
                raise
            except Exception:
                logger.exception("taking up failed requests again failed")
            try:
                await asyncio.wait_for(self._stopping.wait(), timeout=MAINTENANCE_INTERVAL_S)
            except asyncio.TimeoutError:
                pass

    async def _github_broker_loop(self) -> None:
        """Answer the GitHub requests of running sessions within seconds.

        Its own loop: an agent waiting for "did my claim go through" should
        not wait for the maintenance cadence, and a slow GitHub answer must
        not delay capacity decisions.
        """
        while not self._stopping.is_set():
            try:
                await self.serve_github_requests(await db.sessions_in_status(SessionStatus.RUNNING))
            except asyncio.CancelledError:
                raise
            except Exception:
                logger.exception("answering GitHub requests of sessions failed")
            try:
                await asyncio.wait_for(self._stopping.wait(), timeout=GITHUB_BROKER_INTERVAL_S)
            except asyncio.TimeoutError:
                pass

    async def serve_github_requests(self, sessions: list[dict[str, Any]]) -> None:
        """Carry out what the given sessions asked of GitHub (see github_broker)."""
        for session in sessions:
            link = session.get("team_repository_id")
            if link is None or not session.get("repo_slug") or session.get("trigger_kind") == "security-fleet":
                # The platform repository's sessions answer through the
                # runner's settlement only, as they always have.
                continue
            sid = int(session["id"])
            permissions = await db.sandbox_permissions(int(link), str(session["repo_slug"]))
            # Manual private sessions can discover issues through this broker,
            # but must leave neither commits nor comments on the remote.
            manual_private = bool(session.get("no_push")) and not session.get("trigger_kind")

            async def record(line: str, sid: int = sid) -> None:
                await db.add_event(sid, EventKind.LOG, {"lines": [line]})

            try:
                with repository_context.scope(session):
                    await github_broker.process(
                        session,
                        artifacts=artifact_dir(sid),
                        state=state_dir(sid),
                        may_comment=bool(permissions["agent_may_comment"]) and not manual_private,
                        record=record,
                    )
            except Exception:
                logger.exception("could not answer the GitHub requests of session %s", sid)

    def _observe_capacity(self, reading: capacity.Reading) -> None:
        """Track continuous quiet time without treating pacing as saturation."""
        if not reading.ok or not reading.reclaimable or capacity.pause_decision(reading)[0]:
            self._capacity_quiet_since = None
            self._capacity_quiet_sample = ()
        elif reading.dynamic and self._capacity_quiet_since is None:
            self._capacity_quiet_since = time.monotonic()
            self._capacity_quiet_sample = reading.observation_id

    def _resume_is_stable(self, reading: capacity.Reading) -> bool:
        if not reading.dynamic:
            return True
        baseline = {provider: (session, observed) for provider, session, observed in self._capacity_quiet_sample}
        return (
            self._capacity_quiet_since is not None
            and time.monotonic() - self._capacity_quiet_since >= settings.capacity_resume_quiet_s
            and any(baseline.get(provider) != (session, observed) for provider, session, observed in reading.sample_id)
        )

    def _capacity_sample_available(self, reading: capacity.Reading) -> bool:
        if not reading.dynamic:
            return True
        return bool(reading.sample_id) and any(
            self._spent_capacity_samples.get(provider) != (session, observed)
            for provider, session, observed in reading.sample_id
        )

    def _spend_capacity_sample(self, reading: capacity.Reading) -> None:
        """Called under the admission lock for successful starts or resumes."""
        if reading.dynamic:
            self._spent_capacity_samples.update(
                {provider: (session, observed) for provider, session, observed in reading.sample_id}
            )

    async def _yield_for_capacity(self, reading: capacity.Reading, control, *, running: bool = True) -> bool:
        """Serialize yielding without holding the lock through any launch.

        Without running sessions there is nothing to hand back: only the
        operator's pause stops the pass then.
        """
        should_pause, why = capacity.pause_decision(reading) if running else (False, "")
        if control.paused:
            should_pause, why = True, control.admission_block()
        if not should_pause:
            return False
        self._capacity_quiet_since = None
        self._capacity_quiet_sample = ()
        async with self._yield_lock:
            # A watcher and a scheduler pass may read the same pressure.
            # Re-read rows under the lock so already-paused sessions are not
            # interrupted or cancelled upstream a second time.
            running = await db.sessions_in_status(SessionStatus.RUNNING)
            for session in running:
                if control.paused or not inference_settings.is_remote(session):
                    await self._pause(session, why)
        return True

    async def _capacity_watch_pass(self) -> None:
        """Return capacity promptly even while checkout or launch is slow."""
        policy = await model_policy.refresh()
        control = await controls.current()
        running = await db.sessions_in_status(SessionStatus.RUNNING)
        if control.paused and running:
            await self._yield_for_capacity(capacity.UNKNOWN, control)
            return
        # With nothing running, the watch's observations still update the
        # resume quiet window. Use the scheduler's paused lanes so unrelated
        # waiters elsewhere in the key's policy cannot keep resetting it.
        watched = running or await db.sessions_in_status(SessionStatus.PAUSED)
        lane = _sessions_lane(watched, policy)
        measured, reading = await capacity.read_load_pair(
            lane=lane if lane is not None else policy.lane(),
            ours=_ours_by_model(running, policy),
            own_api_key_id=await self._own_api_key_id(),
        )
        self._last_reading = measured
        self._observe_capacity(reading)
        await self._yield_for_capacity(
            reading, control, running=any(not inference_settings.is_remote(row) for row in running)
        )

    async def _capacity_watch_loop(self) -> None:
        while not self._stopping.is_set():
            try:
                await self._capacity_watch_pass()
            except asyncio.CancelledError:
                raise
            except Exception:
                logger.exception("capacity watch failed")
            try:
                await asyncio.wait_for(self._stopping.wait(), timeout=max(0.1, settings.scheduler_interval_s))
            except asyncio.TimeoutError:
                pass

    async def _own_api_key_id(self) -> int | None:
        """The platform id of this runner's key, resolved once.

        Every session — and every subagent a session starts — talks to the
        models through that one key, so the orchestrator's per-key split of
        a model's in-flight requests is this runner's true share of it,
        which the discounted readings subtract. Resolving again is only
        skipped once a key *was* found: an unresolved one may have been a
        lookup that failed, not a key that is missing, and the readings
        fall back to counting sessions while it is.
        """
        if self._cached_own_api_key_id is None:
            self._cached_own_api_key_id = await db.agent_key_id()
        return self._cached_own_api_key_id

    def request_scheduler_pass(self) -> None:
        """Run a scheduler pass now in the background instead of waiting for the next tick."""
        task = asyncio.create_task(self.scheduler_pass())
        self._requested_passes.add(task)
        task.add_done_callback(self._requested_passes.discard)

    async def scheduler_pass(self) -> None:
        if await db.has_waiting_remote_sessions():
            await self._honor_cancel_requests()
            if await self._advance_remote_sessions():
                return
        await self._schedule_local_capacity()

    async def _advance_remote_sessions(self) -> bool:
        """Use the regular global controls and memory limits, not local GPU load."""
        async with self._admission_lock:
            control = await controls.current()
            if not control.may_resume():
                return False
            running = await db.sessions_in_status(SessionStatus.RUNNING)
            paused = await db.sessions_in_status(SessionStatus.PAUSED)
            for session in paused:
                if inference_settings.is_remote(session) and len(running) < control.parallel_for(
                    session.get("memory_override_mb")
                ):
                    if await self._resume(session, "remote inference does not occupy local GPUs"):
                        return True

            candidate = await db.next_queued_session(remote=True)
            if candidate is None:
                return False
            override_mb = candidate.get("memory_override_mb")
            ceiling = control.parallel_for(override_mb)
            if await remote_admission_block(control, active=len(running) + len(paused), override_mb=override_mb):
                return False
            limit_mb = override_mb or control.session_memory_mb
            budget = memory_budget.current()
            memory_claim = (
                {
                    "memory_budget_mb": budget.budget_mb - sum(_held_memory.values()),
                    "legacy_default_mb": settings.session_memory_mb,
                }
                if budget is not None
                else {}
            )
            taken = await db.claim_session(int(candidate["id"]), max_active=ceiling, memory_mb=limit_mb, **memory_claim)
            if not taken:
                return False
            taken = {**taken, "memory_mb": limit_mb}
            _remember_memory(taken)
            self._register_launch(taken["id"])
            await db.add_event(
                taken["id"], EventKind.CAPACITY, {"decision": "start", "reason": "pinned remote Agent inference"}
            )
            await self._launch(taken)
            return True

    async def _schedule_local_capacity(self) -> None:
        # Permissions first, then the measurement they describe: a key moved
        # to another model — or stripped of its local one while a session was
        # paused — must not have its old lane decide whether that session is
        # resumed.
        policy = await model_policy.refresh()
        # Measured on the lane these sessions are served by, not on the
        # whole fleet: an embedding model being idle says nothing about
        # whether another agent session is safe to start.
        # What an operator has asked for right now — the kill switch and the
        # ceiling they set — read before anything is decided.
        control = await controls.current()

        # External cancel requests (e.g. repository unlink) keep the row
        # occupying its workspace until this runner stops helpers/containers.
        await self._honor_cancel_requests()

        running = await db.sessions_in_status(SessionStatus.RUNNING)
        if control.paused and running:
            await self._yield_for_capacity(capacity.UNKNOWN, control)
            return
        paused = await db.sessions_in_status(SessionStatus.PAUSED)

        # Two readings of the same moment, because the two decisions are
        # not the same question.
        #
        # Whether to *hand capacity back* is a question about other people:
        # counting our own sessions there makes the runner pause itself, and
        # the load it reacted to leaves with them, and it resumes, and does
        # it again. So that decision is made on the platform's load minus
        # our own share of it, per model.
        #
        # Whether to *take more* is a question about the model: it does not
        # matter who filled it, and our own share is an estimate — a running
        # session may be between turns, running tests, making no request at
        # all. Over-subtracting there would let the runner add work to a
        # lane that is genuinely busy, so admission uses the figure as
        # measured. Our own concurrency is bounded by the parallel ceiling,
        # not by this.
        # Both answers use one HTTP snapshot. Attribution is applied while
        # the per-model figures still exist, before aggregation.
        own_key = await self._own_api_key_id()
        # On the models the runner's sessions use; with none, on everything
        # the key reaches, which then only informs the page.
        lane = _sessions_lane(running + paused, policy)
        measured, reading = await capacity.read_load_pair(
            lane=lane if lane is not None else policy.lane(),
            ours=_ours_by_model(running, policy),
            own_api_key_id=own_key,
        )
        self._last_reading = measured
        self._observe_capacity(reading)

        # 1. Give capacity back first. Yielding always takes precedence over
        #    admitting, so a burst of user traffic is never met by the runner
        #    starting another session in the same pass.
        if await self._yield_for_capacity(
            reading, control, running=any(not inference_settings.is_remote(row) for row in running)
        ):
            return

        # 2. Resume what was paused, oldest first.
        paused = [row for row in paused if not inference_settings.is_remote(row)]
        if paused and reading.dynamic:
            # A fresh engine sample buys at most one transition. Quiet time
            # and a newer measurement are both required after yielding.
            async with self._admission_lock:
                policy = await model_policy.refresh()
                control = await controls.current()
                running = await db.sessions_in_status(SessionStatus.RUNNING)
                paused = [
                    row
                    for row in await db.sessions_in_status(SessionStatus.PAUSED)
                    if not inference_settings.is_remote(row)
                ]
                if not policy.ok or not control.may_resume():
                    return
                for session in paused:
                    if len(running) >= control.parallel_for(session.get("memory_override_mb")):
                        continue
                    wanted = policy.resolve(session.get("model"))
                    measured, candidate_reading = await capacity.read_load_pair(
                        lane=policy.lane(wanted), ours=_ours_by_model(running, policy), own_api_key_id=own_key
                    )
                    self._last_reading = measured
                    may_resume, why = capacity.resume_decision(candidate_reading)
                    if (
                        not may_resume
                        or not self._resume_is_stable(candidate_reading)
                        or not self._capacity_sample_available(candidate_reading)
                    ):
                        continue
                    if await self._resume(session, why):
                        self._spend_capacity_sample(candidate_reading)
                        return
                return
        if paused:
            may_resume, why = capacity.resume_decision(reading)
            if may_resume and not control.may_resume():
                may_resume, why = False, control.admission_block()
            if may_resume:
                # Room is counted per session, not once for the batch: with
                # four paused sessions and a ceiling of two, checking only
                # before the loop would resume all four and put the runner
                # over the ceiling an operator just set.
                live = len(running)
                woken = 0
                for session in paused:
                    parallel = control.parallel_for(session.get("memory_override_mb"))
                    if live >= parallel:
                        logger.info(
                            "not resuming session %s: %s sessions is the ceiling in force", session["id"], parallel
                        )
                        continue
                    if not await self._resume(session, why):
                        # It stayed paused, or it was settled because its
                        # container had gone. Either way it took no capacity
                        # and the pass has not spent its turn on it.
                        continue
                    woken += 1
                    live += 1
                    # Re-read after each one, and through the same discount:
                    # the session just resumed is this runner's, and a
                    # reading that counts it would stop the batch on its own
                    # load — leaving the rest paused for nothing.
                    resumed = await db.sessions_in_status(SessionStatus.RUNNING)
                    self._last_reading, reading = await capacity.read_load_pair(
                        lane=policy.lane(),
                        ours=_ours_by_model(resumed, policy),
                        own_api_key_id=own_key,
                    )
                    if not capacity.resume_decision(reading)[0]:
                        break
                if woken:
                    return  # resume before admitting anything new
            elif paused and not may_resume:
                # Held back for a reason that applies to admission too.
                return

        # 3. Admit queued work — at most one session per fresh capacity
        #    reading, taken *inside* the admission lock. A session creation
        #    schedules a pass of its own, so passes overlap: one that
        #    sampled the load before an earlier pass's launch would admit
        #    against a reading the launch predates, and a burst of
        #    creation-triggered passes could each claim one session from
        #    the same pre-launch sample until the ceiling is full without a
        #    single observation made after any of the launches. Re-reading
        #    under the lock makes every claim pay for its own observation;
        #    the backlog drains at one fresh reading per admission.
        async with self._admission_lock:
            # Permissions are data: the agent key can be granted a cloud
            # provider long after this service started, so the local-only
            # policy is re-established on the pass that would spend it, not
            # once at startup. Re-established *before* the load is read,
            # because the policy is what says which lane to read: a key
            # moved from one local model to another would otherwise be
            # admitted against the load of the model it no longer uses.
            admission_policy = await model_policy.refresh()
            if not admission_policy.ok:
                return
            control = await controls.current()
            # Whose lane to measure: the session that would be claimed next.
            # Admitting it against another model's load is how a queued
            # session enters a full lane on an idle one's figure — the
            # launch checks permission afterwards, never capacity.
            # The queue prefers claimable manual work. If none is waiting,
            # automated work can use the same capacity instead of reserving it.
            candidate = await db.next_queued_session()
            if candidate is None or inference_settings.is_remote(candidate):
                return
            wanted = admission_policy.resolve(candidate.get("model"))
            running = await db.sessions_in_status(SessionStatus.RUNNING)
            paused = await db.sessions_in_status(SessionStatus.PAUSED)
            # As measured: adding to a lane is a question about the lane.
            reading = await capacity.read_load(lane=admission_policy.lane(wanted))
            self._last_reading = reading
            override_mb = candidate.get("memory_override_mb")
            max_parallel = control.parallel_for(override_mb)
            blocked = control.admission_block(override_mb)
            if blocked:
                # Draining, paused, or a ceiling of zero: nothing new starts.
                return
            may_start, why = capacity.start_decision(
                reading,
                running=len(running),
                paused=len(paused),
                max_parallel=max_parallel,
            )
            if not may_start:
                return
            # The host's memory: what live sessions reserved, plus this one.
            if await memory_admission_block(control, override_mb=override_mb):
                return
            if not self._capacity_sample_available(reading):
                return
            # The row that was measured, not "the next one": between the
            # peek and here the candidate can be cancelled, or something
            # more urgent on another model can arrive, and either would be
            # started against a reading of somebody else's lane.
            # The claim rechecks both the total ceiling and whether eligible
            # manual work arrived while we measured the automated candidate.
            # The memory is written by the claim itself, so the next admission
            # counts it, and kept for the session's life: a later change of
            # the per-session memory applies to sessions started later.
            limit_mb = override_mb or control.session_memory_mb
            budget = memory_budget.current()
            memory_claim = (
                {
                    "memory_budget_mb": budget.budget_mb - sum(_held_memory.values()),
                    "legacy_default_mb": settings.session_memory_mb,
                }
                if budget is not None
                else {}
            )
            taken = await db.claim_session(
                int(candidate["id"]), max_active=max_parallel, memory_mb=limit_mb, **memory_claim
            )
            if taken:
                self._spend_capacity_sample(reading)
                taken = {**taken, "memory_mb": limit_mb}
                _remember_memory(taken)
            claimed = [taken] if taken else []
            # The claim is what makes these rows this pass's to launch, so
            # the launch record is taken here rather than inside _launch:
            # the event write below is an await, and a cancel landing in it
            # would otherwise find nothing tracked, report success, and be
            # overtaken by a launch that never learned of it. Registration
            # is synchronous, so nothing runs between the claim and it.
            for session in claimed:
                self._register_launch(session["id"])
            for session in claimed:
                await db.add_event(session["id"], EventKind.CAPACITY, {"decision": "start", "reason": why})
                await self._launch(session)

    # --- transitions ------------------------------------------------------

    async def _pause(self, session: dict[str, Any], reason: str) -> None:
        sid, container_id = session["id"], session.get("container_id")
        if not container_id:
            return
        if not await docker_engine.pause_container(container_id):
            # Docker had nothing to freeze: the agent exited between the
            # scheduler's reading and this call. Leaving the row alone is
            # what lets its supervisor settle the exit — a row moved to
            # 'paused' around a container that is gone can never reach a
            # terminal state and would sit there until someone cancels it.
            logger.info("session %s could not be paused; its container is not running", sid)
            return
        # Freezing stops the agent, not the generation it already started:
        # that request runs on upstream capacity, and a frozen client neither
        # cancels it nor closes its socket. The session is cut off from the
        # gateway and its in-flight requests are ended on the orchestrator,
        # so the slots this pause is meant to return are returned now rather
        # than when each answer is done. The agent sees a network error on
        # resume and retries, which is the cheapest possible way to lose an
        # in-flight answer.
        if inference_settings.is_remote(session):
            await self._detach_from_model_gateway(sid, container_id, remote=True)
        else:
            await self._detach_from_model_gateway(sid, container_id)
        self._say_it_was_interrupted(sid)
        if await db.transition_session(sid, SessionStatus.PAUSED, capacity_reason=reason):
            logger.info("paused session %s: %s", sid, reason)

    def _say_it_was_interrupted(self, session_id: int) -> None:
        """Leave a mark the session can read when it thaws.

        The session has to tell "the platform froze me and my answer died
        with it" from "the model refused" — the first is picked up where it
        left off, the second is a failure. It used to tell them apart by
        matching the CLI's own prose, and the CLI changed it: production
        printed "The response stopped arriving", which was in no list, so
        two sessions were failed after an hour of work each and each burned
        one of the three attempts its request had.

        So the runner says so itself. It is the one that froze the session;
        it does not need to recognise a sentence to know that. The mark goes
        into the state directory the container mounts read-only — not into
        the artefacts the agent writes — because a line the agent could
        append would let it reclassify its own failures as platform pauses
        and draw sixty continuations where it is owed three. Best effort,
        because a mark that cannot be written costs only the older, weaker
        signal — and the pause itself must not fail over it.
        """
        marker = state_dir(session_id) / INTERRUPTION_FILE
        try:
            marker.parent.mkdir(parents=True, exist_ok=True)
            # mkdir honours the runner's umask, and under a 077 one the
            # directory comes out 0700: the agent user cannot even
            # traverse it, so the mark sits unread and the session spends
            # its unexplained-interruption budget on a pause the platform
            # is owed sixty of. Traversal is the only right this mount
            # needs to give away — writing stays refused by the read-only
            # mount, not by ownership.
            marker.parent.chmod(0o755)
            with marker.open("a", encoding="utf-8") as handle:
                handle.write("paused\n")
            # The container's agent user has to read the mark; the write
            # protection is the read-only mount, not ownership, so the file
            # only needs to be world-readable, no matter the runner's umask.
            os.chmod(marker, 0o644)  # NOSONAR - the mark holds no secret and is mounted read-only
        except (OSError, ValueError) as exc:
            # ValueError as well as OSError: a state root that is not a
            # usable path at all fails before the filesystem is reached, and
            # giving capacity back matters more than being able to explain it.
            logger.info("could not mark session %s as interrupted: %s", session_id, exc)

    async def _detach_from_model_gateway(self, session_id: int, container_id: str, *, remote: bool = False) -> None:
        if remote:
            # Remote streams need no local worker cancellation request. The
            # detached connection closes and any later binding must be new.
            try:
                await docker_engine.disconnect_network(inference_settings.remote_network(), container_id)
            except Exception:
                logger.warning("Could not detach the remote agent session %s", session_id, exc_info=True)
            try:
                await db.clear_agent_inference_client_tag(session_id)
            except Exception:
                logger.warning("Could not clear the remote Agent client binding for session %s", session_id)
            return
        # The address is read before the detach takes it away: it is what
        # the gateway tagged this session's requests with.
        try:
            address = await docker_engine.container_ip(container_id, settings.session_network)
        except Exception as exc:
            address = None
            logger.warning("could not read the address of paused session %s: %s", session_id, exc)
        try:
            await docker_engine.disconnect_network(settings.session_network, container_id)
        except Exception as exc:
            # Not fatal: the session is frozen either way.
            logger.warning("could not detach paused session %s from the session network: %s", session_id, exc)
        if address is None:
            # Not fatal either: its requests then end on their own, later.
            return
        # After the detach, so nothing new can arrive behind the cancel.
        cancelled = await upstream.cancel_client_requests(address)
        if cancelled:
            logger.info("ended %s in-flight model request(s) of paused session %s", cancelled, session_id)

    async def _resume(self, session: dict[str, Any], reason: str) -> bool:
        """Thaw a paused session. Returns whether it is running again."""
        sid, container_id = session["id"], session.get("container_id")
        if not container_id:
            return False
        state, exit_code = await self._container_now(container_id)
        if state == "gone":
            # Gone while it was paused — removed by a person, or swept with
            # the host. There is nothing to thaw and nothing to wait for:
            # left paused it would be retried every fifteen seconds forever,
            # and it holds a workspace and a place in the queue while it
            # does.
            logger.warning("session %s was paused and its container is gone; settling it", sid)
            await self._settle(sid, exit_code=None, error="the container disappeared while the session was paused")
            return False
        if state == "exited":
            # It ran to its end while the row said paused — a settlement
            # that lost the race to the pauser leaves exactly this. Docker
            # cannot unpause an exited container, so retrying would mean
            # retrying forever; its exit code is what the session is worth,
            # and the ordinary settlement path reads its result file.
            logger.info("session %s exited while it was paused; settling it on its own exit", sid)
            await self._settle(sid, exit_code=exit_code, error=None)
            return False
        # Attach first: a session thawed without its network would fail on
        # its next model call, which is worse than staying paused one more
        # tick.
        remote = inference_settings.is_remote(session)
        try:
            if remote:
                if not await inference_settings.permits_pin(session):
                    await self._settle(sid, exit_code=None, error="The pinned remote Agent model is no longer eligible")
                    return False
                await db.clear_agent_inference_client_tag(sid)
            attached = await docker_engine.connect_network(inference_settings.session_network(session), container_id)
        except Exception as exc:
            logger.error("could not reattach session %s to the session network: %s", sid, exc)
            return False
        if not attached:
            logger.error("session %s could not be reattached to the session network; leaving it paused", sid)
            return False
        if remote and not await db.transition_session(sid, SessionStatus.RUNNING, capacity_reason=reason):
            # On remote sessions the relay checks the row before accepting
            # a request. Publish its running state before thaw, while the
            # authenticated container cannot make a request yet.
            await self._detach_from_model_gateway(sid, container_id, remote=True)
            return False
        if session.get("active_seconds") is not None:
            self._publish_active_origin(sid, time.time() - session["active_seconds"])
        try:
            thawed = await docker_engine.unpause_container(container_id)
        except Exception as exc:
            # A Docker answer nobody expected must not take the scheduler
            # pass down with it: everything behind this session — resuming,
            # admitting, sweeping — would stop with it.
            logger.error("could not resume session %s: %s", sid, exc)
            thawed = False
        if not thawed:
            if remote:
                await db.transition_session(sid, SessionStatus.PAUSED, capacity_reason="Container could not resume")
                await self._detach_from_model_gateway(sid, container_id, remote=True)
            logger.info("session %s could not be resumed; its container is not running", sid)
            return False
        if remote or await db.transition_session(sid, SessionStatus.RUNNING, capacity_reason=reason):
            logger.info("resumed session %s: %s", sid, reason)
            return True
        return False

    @staticmethod
    async def _container_now(container_id: str) -> tuple[str, int | None]:
        """What Docker says about this container, and its exit code if any.

        A daemon that cannot be asked answers "running": an unanswered
        question is not evidence that a session's work should be thrown
        away, and the next pass asks again.
        """
        try:
            return await docker_engine.container_state(container_id)
        except Exception as exc:
            logger.info("could not ask about container %s: %s", container_id, exc)
            return "running", None

    def _register_launch(self, session_id: int) -> _Launch:
        """Take (or find) the launch record for a session.

        Idempotent, and deliberately never replaces an existing record: a
        cancel that already marked one must not be forgotten by a launch
        that starts afterwards. Synchronous, so a caller can claim a row and
        register its launch with no await in between.
        """
        launch = self._launches.get(session_id)
        if launch is None:
            launch = _Launch()
            self._launches[session_id] = launch
        return launch

    async def _launch(self, session: dict[str, Any]) -> None:
        sid = session["id"]
        # Registered before the first await, so a cancel arriving during the
        # workspace and volume lookups below is seen by this launch rather
        # than by nothing at all. The scheduler registers it earlier still,
        # at the moment it claims the row.
        launch = self._register_launch(sid)
        try:
            if launch.cancelled:
                # Cancelled between the claim and here: the row is already
                # terminal and nothing of this session may start.
                logger.info("session %s was cancelled before its launch began", sid)
                return
            await self._launch_tracked(session, launch)
        finally:
            # Whatever happened — success, failure, or an observed cancel —
            # the launch is over, and a cancel waiting on it may proceed.
            self._launches.pop(sid, None)
            launch.settled.set()

    async def _launch_tracked(self, session: dict[str, Any], launch: _Launch) -> None:
        sid = session["id"]
        workspace = await db.get_workspace(session["workspace_id"])
        if workspace is None:
            await self._settle(sid, exit_code=None, error="workspace disappeared")
            return

        # A session queued against an existing branch — a review answered, or
        # a pull request handed over — carries it on the row and keeps that
        # name: renaming somebody's branch would abandon the pull request it
        # belongs to. Everything else gets the branch derived from the
        # session id, under the runner's own prefix.
        taken_over = str(session.get("branch_name") or "")
        branch = taken_over or branch_for(sid, workspace["name"])
        if branch in settings.protected_branches or branch.rsplit("/", 1)[-1] in settings.protected_branches:
            # This is the one place where a bug would push to main.
            await self._settle(sid, exit_code=None, error=f"refusing branch '{branch}'")
            return
        if not taken_over and not branch.startswith(settings.branch_prefix):
            # The prefix binds branches the runner creates; it says nothing
            # about one it was handed.
            await self._settle(sid, exit_code=None, error=f"refusing branch '{branch}'")
            return

        # The image every phase of this session runs. It is published by the
        # build of the default branch, so a deployment can be a few minutes
        # ahead of its registry — and a session that dies with a bare
        # `404: No such image` looks like a broken runner rather than an
        # artefact that is not there yet.
        if not await self._workspace_image_present():
            await self._settle(
                sid,
                exit_code=None,
                error=(
                    f"the session image '{settings.workspace_image}' is not available on this host. "
                    f"It is published by the build of the default branch — wait for that build, or "
                    f"pull the image — and queue the session again."
                ),
            )
            return

        remote = inference_settings.is_remote(session)
        if remote:
            if not await self._remote_pin_is_eligible(session):
                await self._settle(sid, exit_code=None, error="The pinned remote Agent model is no longer eligible")
                return
        else:
            # Local grants may change after the session was queued.
            policy = model_policy.current()
            if not policy.allows(session.get("model")):
                await self._settle(sid, exit_code=None, error=policy.refusal(session.get("model")))
                return
            resolved = policy.resolve(session.get("model"))
            if resolved and resolved != session.get("model"):
                session = {**session, "model": resolved}
                try:
                    await db.update_session(sid, model=resolved)
                except Exception as exc:
                    logger.info("could not record the model of session %s: %s", sid, exc)

        container_id: str | None = None
        try:
            await docker_engine.ensure_volume(
                workspace["volume_name"], labels={"logos.agent.workspace": workspace["name"]}
            )
            if _uses_repository_sandbox(session):
                await docker_engine.ensure_volume(
                    cache_volume_for(workspace), labels={"logos.agent.workspace-cache": workspace["name"]}
                )
            # The state the runner writes for a session (the pause mark) must
            # reach the child container, and a bind source is resolved on the
            # daemon host — so it is backed by a named volume, whose
            # daemon-visible mountpoint is what the child mounts, exactly as
            # the artefact volume is handled below.
            await docker_engine.ensure_volume(settings.state_volume, labels={"logos.agent.state": "session-state"})
            # The per-session artefact directory, resolved to the host path of
            # the volume it lives in: the session sees exactly this directory
            # at /artifacts, never the shared volume around it.
            directory = artifact_dir(sid)
            directory.mkdir(parents=True, exist_ok=True)
            _give_to_session_user(directory)
            # The runner's state for this session, mounted read-only into the
            # container. Best effort, for the same reason the mark itself is:
            # a state directory that cannot be created degrades to the older,
            # weaker signal, and the launch must not fail over it.
            try:
                state_dir(sid).mkdir(parents=True, exist_ok=True)
            except OSError as exc:
                logger.info("could not create the state directory for session %s: %s", sid, exc)
            # The pictures a request carries, fetched by the side that has a
            # token and a network. An issue whose whole description is a
            # screenshot is unreadable to the sandbox otherwise. Analysis
            # tasks embed owner-controlled path text and must not trigger
            # authenticated fetches against the shared bot identity.
            if str(session.get("trigger_kind") or "") in {
                "analysis",
                "security-analysis",
                "security-fix",
                "security-fleet",
            }:
                images: list[str] = []
            else:
                images = await self._collect_attachments(sid, str(session.get("task") or ""))
            artifact_host_path = str(Path(await docker_engine.volume_mountpoint(settings.artifact_volume)) / str(sid))
            # The child's state bind source is the state volume's mountpoint on
            # the daemon host, not `state_dir(sid)` — that is a path inside the
            # runner container, which the daemon would read as a different,
            # host-local directory, so the child would mount a directory the
            # runner never writes the mark into.
            state_host_path = str(Path(await docker_engine.volume_mountpoint(settings.state_volume)) / str(sid))

            # Boundary: the next step hands a GitHub token to a container.
            # A cancel that arrived during the awaits above has already
            # reported the session cancelled, so nothing credential-bearing
            # may start for it. The row is re-read as well as the flag
            # checked: the flag covers a cancel this process saw, the row
            # covers everything else — another replica, a manual database
            # change, or any await added between the claim and here in the
            # future.
            if launch.cancelled or not await self._still_ours(sid):
                logger.info("session %s is no longer ours to launch; not starting its checkout helper", sid)
                return

            # Phase one, trusted: the working copy is prepared by a helper
            # container with egress and the scoped push token. The agent
            # phase that follows has neither — it runs on the internal
            # network with no credentials at all.
            continuing = await self._continues_earlier_work(session, branch)
            await self._prepare_checkout(session, workspace, branch, artifact_host_path, continuing=continuing)

            # Boundary: the agent container is next. A cancel during the
            # prepare helper stops that helper; the launch must not go on to
            # start the agent for a session the API reported cancelled.
            if launch.cancelled:
                logger.info("session %s was cancelled during checkout preparation; not starting the agent", sid)
                return

            # Kept on the row as well as handed over: these are editable,
            # so "the exact prompt this session was given" stops being true
            # the moment somebody edits them. The page reads it from here.
            sandboxed = _uses_repository_sandbox(session) and session.get("trigger_kind") != "analysis"
            permissions = (
                await db.sandbox_permissions(int(session["team_repository_id"]), str(session["repo_slug"]))
                if sandboxed
                else {"agent_egress_hosts": [], "agent_egress_unrestricted": False, "agent_may_comment": False}
            )
            egress_token = ""
            if sandboxed and settings.egress_proxy_url:
                # The session's credential at the egress proxy. Only its hash
                # is stored; the proxy accepts it while the session runs and
                # applies the repository's live host list.
                egress_token = secrets.token_urlsafe(32)
                await db.update_session(sid, egress_token_hash=egress_proxy.token_hash(egress_token))
            notes = (
                conventions.repository_environment_notes(
                    egress_hosts=permissions["agent_egress_hosts"] if egress_token else [],
                    egress_unrestricted=bool(egress_token and permissions["agent_egress_unrestricted"]),
                    may_comment=bool(permissions["agent_may_comment"]),
                    sandboxed=sandboxed,
                )
                if session.get("repo_slug") and session.get("trigger_kind") != "analysis"
                else (await conventions.current()).environment_notes
            )
            try:
                await db.update_session(sid, environment_notes=notes)
            except Exception as exc:
                logger.info("could not record what session %s was told: %s", sid, exc)

            network = {}
            grant_env = {}
            if remote:
                # Checkout can take minutes: revalidate immediately before
                # granting access. The digest commits before the container can
                # connect. The only recipient of the random plaintext is its env.
                if not await self._remote_pin_is_eligible(session):
                    await self._settle(sid, exit_code=None, error="The pinned remote Agent model is no longer eligible")
                    return
                await docker_engine.ensure_network(inference_settings.remote_network(), internal=True)
                if launch.cancelled:
                    return
                grant = await inference_settings.issue_remote_grant(sid)
                if grant is None or launch.cancelled:
                    return
                grant_env = {"inference_grant": grant}
                network = {"network": inference_settings.remote_network()}

            if worker_runtime.active():
                # Recovery may replay an interrupted checkout, but once Docker
                # could have run the agent a missing container is ambiguous.
                # Preserve this runner-owned marker across worker restarts.
                worker_runtime.mark_agent_creation(state_dir(sid))
            container_id = await docker_engine.create_session_container(
                name=container_name(sid),
                image=settings.workspace_image,
                env=self._session_env(
                    session,
                    branch,
                    continuing=continuing,
                    images=images,
                    notes=notes,
                    egress_token=egress_token,
                    sandboxed=sandboxed,
                    **grant_env,
                ),
                workspace_volume=workspace["volume_name"],
                artifact_host_path=artifact_host_path,
                # The agent's container is the one that reads the pause mark;
                # the helper phases never do, and stay without the mount. The
                # source is the state volume's mountpoint, so the mark the
                # runner wrote into its in-container `state_root` is the same
                # directory the child mounts read-only.
                state_host_path=state_host_path,
                session_id=sid,
                cache_volume=cache_volume_for(workspace) if sandboxed else None,
                memory_mb=session.get("memory_mb"),
                **network,
            )
            # Boundary: the container exists but has not run. Give it back
            # rather than starting an agent for a cancelled session.
            if launch.cancelled:
                logger.info("session %s was cancelled before its agent started; removing its container", sid)
                await self._relinquish_container(container_id, _memory_of(session))
                return
            await docker_engine.start_container(container_id)
        except Exception as exc:
            if launch.cancelled:
                # The failure is the cancellation working: the helper was
                # stopped under the launch. The row is already terminal, so
                # settling it again would only record a spurious error.
                logger.info("launch of cancelled session %s ended: %s", sid, type(exc).__name__ if remote else exc)
                if container_id:
                    await self._relinquish_container(container_id, _memory_of(session))
                return
            if remote:
                logger.warning("Failed to launch remote Agent session %s (%s)", sid, type(exc).__name__)
            else:
                logger.exception("failed to launch session %s", sid)
            # Settlement removes the container by the id stored in the
            # database, which is still null on a failed start — remove the
            # created container here or it survives until a reconcile.
            if container_id:
                await _remove_held_container(_hold(_memory_of(session)), container_id)
            error = "remote Agent container launch failed" if remote else f"launch failed: {exc}"
            await self._settle(sid, exit_code=None, error=error)
            return

        if launch.cancelled:
            # The cancel landed between the start and the transition below.
            # The transition would lose anyway, but stopping here keeps the
            # started container from living until that check.
            logger.info("session %s was cancelled as its agent started; removing its container", sid)
            await self._relinquish_container(container_id, _memory_of(session))
            return

        if not await db.transition_session(
            sid,
            SessionStatus.RUNNING,
            container_id=container_id,
            branch_name=branch,
            started_at=datetime.now(timezone.utc),
        ):
            # A cancel that raced the launch already moved the row out of
            # 'starting'. The session is no longer ours to run: stop and
            # remove the container we just started, and do nothing else — no
            # running event, no supervision, no settlement side effects.
            logger.warning("session %s was cancelled during launch; removing its container", sid)
            await self._relinquish_container(container_id, _memory_of(session))
            return

        await db.add_event(sid, EventKind.STATUS, {"status": "running", "branch": branch})
        self._supervise(sid, container_id)
        # The queue acknowledged the request; this says it is being worked
        # on now — the difference a person on the other end of a comment
        # actually wants to know.
        await self._react(session, github.REACTION_RUNNING)

    async def _workspace_image_present(self) -> bool:
        """Whether the session image is on this host, remembered once it is.

        Checked per launch until it succeeds: an image does not vanish, so
        one positive answer stands for the life of the process, while a
        negative one is worth re-asking every time — that is the state that
        changes when the registry catches up.
        """
        if self._image_present:
            return True
        try:
            self._image_present = await docker_engine.image_present(settings.workspace_image)
        except Exception as exc:
            logger.warning("could not check for the session image: %s", exc)
            return True  # let the launch try and report the real error
        return self._image_present

    async def _still_ours(self, session_id: int) -> bool:
        """Whether the row is still the 'starting' one this launch claimed."""
        return await db.session_is_starting(session_id)

    @staticmethod
    async def _collect_attachments(session_id: int, task: str) -> list[str]:
        """Fetch the images this request refers to. Returns their paths in the container.

        Best effort throughout: a picture that cannot be had is a picture the
        agent works without, which is where it was before. It is not worth
        failing a session over, and it is not worth retrying either — the
        agent is told what it has, not what it should have had.
        """
        urls = attachments.urls_in(task)
        if not urls:
            return []
        target = attachments.directory(artifact_dir(session_id))
        paths: list[str] = []
        for index, url in enumerate(urls, start=1):
            try:
                fetched = await github.fetch_image(url, max_bytes=attachments.MAX_BYTES)
            except Exception as exc:
                logger.info("could not fetch the attachment %s of session %s: %s", url, session_id, exc)
                continue
            if fetched is None:
                continue
            body, content_type = fetched
            if not attachments.is_image(content_type):
                logger.info("attachment %s is %s, not an image; leaving it", url, content_type or "untyped")
                continue
            name = attachments.name_for(index, content_type)
            if not name:
                continue
            target.mkdir(parents=True, exist_ok=True)
            _give_to_session_user(target)
            path = target / name
            path.write_bytes(body)
            _give_to_session_user(path)
            paths.append(f"/artifacts/attachments/{name}")
        if paths:
            logger.info("session %s was given %s image(s) from its request", session_id, len(paths))
        return paths

    async def _remote_pin_is_eligible(self, session: dict[str, Any]) -> bool:
        try:
            return await inference_settings.permits_pin(session)
        except Exception:
            # The failure body never contains the endpoint or any credentials.
            logger.warning("Could not verify Agent inference deployment for session %s", session["id"])
            return False

    def _session_env(
        self,
        session: dict[str, Any],
        branch: str,
        *,
        continuing: bool = False,
        images: list[str] | None = None,
        notes: str = "",
        egress_token: str = "",
        sandboxed: bool = False,
        inference_grant: str = "",
    ) -> dict[str, str]:
        """The environment the untrusted agent phase runs with.

        No GitHub or upstream-provider keys. Trusted helpers handle GitHub.
        Local inference uses the credential-injecting gateway. A remote
        session receives only its own short-scope gateway grant.
        """
        # The policy resolves what "no model named" means — the configured
        # default, or the single local model of a one-model deployment — and
        # it has already refused anything that is not served locally.
        remote = inference_settings.is_remote(session)
        if remote and not inference_grant:
            raise ValueError("A pinned remote session requires a gateway grant")
        model = session.get("model") if remote else model_policy.current().resolve(session.get("model"))
        model_url = inference_settings.REMOTE_GATEWAY if remote else settings.session_model_url
        env = {
            "LOGOS_SESSION_PHASE": "agent",
            # Set when the preparation restored this workspace's earlier
            # conversation: the agent continues it rather than meeting the
            # repository as a stranger again.
            "LOGOS_SESSION_CONTINUE": "1" if continuing else "",
            # Where the pictures from the request are. The sandbox cannot
            # fetch them; it can read them.
            "LOGOS_SESSION_IMAGES": ",".join(images or []),
            # The half of the prompt that describes this container. Passed
            # in rather than baked into the session script so an operator
            # can adjust it — and so the page can show exactly what was
            # handed over.
            "LOGOS_SESSION_ENVIRONMENT_NOTES": notes or "",
            # The agent's model traffic goes to Logos itself, so it is
            # authenticated, policy-checked, and billed like any other
            # caller. It is pointed at the gateway, not at the orchestrator:
            # the internal session network reaches only the gateway, and the
            # gateway replaces whatever credential the container sends with
            # the real one — the container holds none.
            "ANTHROPIC_BASE_URL": model_url,
            "ANTHROPIC_AUTH_TOKEN": inference_grant if remote else "injected-by-logos-agent-gateway",
            "ANTHROPIC_API_KEY": "",
            "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC": "1",
            "LOGOS_SESSION_ID": str(session["id"]),
            "LOGOS_SESSION_TASK": session["task"],
            "LOGOS_SESSION_BRANCH": branch,
            # The bind source *is* this session's artefact directory, so
            # /artifacts is its output root; there is no per-session prefix
            # to get wrong.
            "LOGOS_ARTIFACT_DIR": "/artifacts",
            # The runner's own state for this session, mounted read-only.
            # The pause mark lives there rather than in the artefacts: the
            # artefact directory is writable for the agent, and a line it
            # could append would let it reclassify its own failures as
            # platform pauses — sixty continuations where it is owed three.
            "LOGOS_STATE_DIR": "/logos/state",
            # Where an answer goes when the session was asked something. The
            # task text names the same file; this is what makes it available
            # to anything else in the container that wants it.
            "LOGOS_SESSION_REPLY_FILE": f"/artifacts/{REPLY_FILE}",
        }
        if sandboxed:
            # Toolchains and downloads that outlive this session, kept per
            # workspace on a volume of their own.
            env["LOGOS_CACHE_DIR"] = "/cache"
        if egress_token:
            proxy = _proxy_url(settings.egress_proxy_url, int(session["id"]), egress_token)
            gateway = urlsplit(model_url).hostname or ""
            # HTTPS goes through the allowlisting proxy, which refuses hosts
            # the repository was not granted. Plain HTTP is not proxied at all
            # (the proxy only tunnels HTTPS), so the model gateway, reached
            # over plain HTTP, keeps its direct route even for a tool that
            # ignores NO_PROXY.
            bypass = ",".join(host for host in (gateway, "localhost", "127.0.0.1") if host)
            env["HTTPS_PROXY"] = env["https_proxy"] = proxy
            env["NO_PROXY"] = env["no_proxy"] = bypass
        if model:
            for key in (
                "ANTHROPIC_MODEL",
                "ANTHROPIC_DEFAULT_HAIKU_MODEL",
                "ANTHROPIC_DEFAULT_SONNET_MODEL",
                "ANTHROPIC_DEFAULT_OPUS_MODEL",
            ):
                env[key] = model
        return env

    async def _run_helper(
        self,
        *,
        phase: str,
        session_id: int,
        env: dict[str, str],
        workspace_volume: str,
        artifact_host_path: str,
        cache_volume: str | None = None,
    ) -> int | None:
        kwargs = {
            "phase": phase,
            "session_id": session_id,
            "env": env,
            "workspace_volume": workspace_volume,
            "artifact_host_path": artifact_host_path,
            "cache_volume": cache_volume,
        }
        if phase != "verify":
            return await self._run_helper_container(**kwargs)
        try:
            async with verification_scratch.reserve(
                settings.verification_scratch_volume,
                settings.verification_scratch_max_gib,
                settings.verification_scratch_min_free_gib,
                timeout_s=settings.helper_timeout_s,
            ) as scratch:
                return await self._run_helper_container(**kwargs, scratch=scratch)
        except (OSError, RuntimeError) as exc:
            # A failed admission is a failed verification, not a tmpfs
            # retry or permission to mark the tree verified.
            self._last_helper_output[session_id] = f"[verify] disk scratch unavailable: {exc}"
            return 1

    async def _run_helper_container(
        self,
        *,
        phase: str,
        session_id: int,
        env: dict[str, str],
        workspace_volume: str,
        artifact_host_path: str,
        cache_volume: str | None = None,
        scratch: verification_scratch.Scratch | None = None,
    ) -> int | None:
        """Run one trusted one-shot helper container to completion, remove it.

        The helper phases (checkout preparation, finalization) are
        runner-owned containers, never supervised sessions: a fixed
        entrypoint, a short budget, and the exit code is the whole protocol.
        They run on the egress network, the one network a container with
        credentials is allowed to have.
        """
        known_hosts_host_path = None
        ssh_key_host_path = None
        if phase != "verify" and _uses_ssh(env.get("LOGOS_REPO_URL", "")):
            known_hosts = Path(settings.state_root) / "ssh_known_hosts"
            known_hosts.parent.mkdir(parents=True, exist_ok=True)
            known_hosts.touch(exist_ok=True)
            known_hosts.chmod(0o600)
            _give_to_session_user(known_hosts)
            host_root = Path(await docker_engine.volume_mountpoint(settings.state_volume))
            known_hosts_host_path = str(host_root / known_hosts.name)
            env = {**env, "GIT_SSH_COMMAND": SSH_COMMAND}
            if env.get("LOGOS_SSH_DEPLOY_KEY"):
                env["GIT_SSH_COMMAND"] += " -i /logos/deploy_key"
                ssh_key_host_path = str(host_root / str(session_id) / "deploy_key")
            if phase != "ssh-trust":
                # Only this isolated helper may append host keys. It has no
                # workspace or session artefacts from which to execute code.
                code = await self._run_helper(
                    phase="ssh-trust",
                    session_id=session_id,
                    # The helper's result goes to its own private tmpfs.
                    env={**env, "LOGOS_SESSION_PHASE": "ssh-trust", "LOGOS_ARTIFACT_DIR": "/tmp"},  # NOSONAR
                    workspace_volume=workspace_volume,
                    artifact_host_path=artifact_host_path,
                )
                if code != 0:
                    return code
                launch = self._launches.get(session_id)
                if launch and launch.cancelled:
                    return 137
        if phase in {"snapshot", "verify", "finalize"}:
            row = await db.get_session(session_id)
            if not row or row.get("status") in {state.value for state in TERMINAL_STATUSES}:
                return 137
        # Tracked before the create is even awaited: a cancel that lands
        # while the create request is in flight must find the record here
        # and wait for it — not report a clean cancellation for a helper
        # that is about to hold the credential. The assignment is
        # synchronous, so no other coroutine can run between the
        # registration and the create that follows it.
        helper = _Helper()
        self._helpers[session_id] = helper
        try:
            try:
                memory_mb = await _session_memory_mb(session_id)
                container_id = await docker_engine.create_session_container(
                    name=f"logos-agent-{phase}-{session_id}",
                    image=settings.workspace_image,
                    env=env,
                    workspace_volume=workspace_volume,
                    artifact_host_path=artifact_host_path,
                    session_id=session_id,
                    network="none" if phase == "verify" else settings.session_egress_network,
                    labels={"logos.agent.helper": phase, **({verification_scratch.LABEL: "true"} if scratch else {})},
                    ssh_known_hosts_host_path=known_hosts_host_path,
                    ssh_key_host_path=ssh_key_host_path,
                    # Only verification reads the workspace cache, read-only;
                    # credential-bearing helpers never mount it.
                    cache_volume=cache_volume if phase == "verify" else None,
                    memory_mb=memory_mb,
                    **({"verification_scratch": (scratch.volume, scratch.slot, scratch.marker)} if scratch else {}),
                )
                helper.container_id = container_id
            finally:
                # The create has settled: from here on the container either
                # exists, with its id stored in the record, or it does not
                # because the create raised.
                helper.created.set()
            if self._helpers.get(session_id) is not helper:
                # A cancel landed while the create was in flight: it has
                # popped the record and is waiting for the container's fate
                # to settle. The container now exists and holds the
                # credential, but it must never be started for a session
                # the API already reported cancelled; the cancel stops and
                # removes it.
                helper.started.set()
                return 137

            async def start_and_wait() -> int | None:
                try:
                    # Disk admission and scheduling the monitored task can
                    # yield after the initial post-create cancellation check.
                    if self._helpers.get(session_id) is not helper:
                        return 137
                    await docker_engine.start_container(container_id)
                finally:
                    helper.started.set()
                return await docker_engine.wait_container(container_id, timeout_s=settings.helper_timeout_s)

            code = await scratch.monitor(start_and_wait) if scratch else await start_and_wait()
            if code is None:
                logger.warning("helper %s for session %s timed out; stopping it", phase, session_id)
                await docker_engine.stop_container(container_id)
                code = 124
            if code != 0 or phase == "verify":
                # The exit code used to be the whole protocol, and it says
                # nothing: "checkout preparation failed (exit 1)" reached a
                # thread and a page while the one thing that could explain
                # it — what the helper printed — was removed with the
                # container in the block below. Read before that happens,
                # and only on the path where somebody will want it.
                self._last_helper_output[session_id] = await self._what_it_printed(
                    container_id, lines=40 if phase == "verify" else 12
                )
            return code
        finally:
            helper.started.set()
            remaining = helper.container_id
            try:
                if remaining:
                    await docker_engine.remove_container(remaining)
                    remaining = None
            except Exception:
                logger.warning("could not remove %s helper container for session %s", phase, session_id)
            finally:
                if self._helpers.get(session_id) is helper:
                    self._helpers.pop(session_id)
                    if remaining:
                        # Cancellation has not assumed this helper's reservation.
                        _release_in_background(_hold(memory_mb or settings.session_memory_mb), remaining)

    @staticmethod
    async def _what_it_printed(container_id: str, *, lines: int = 12) -> str:
        """The last thing a helper said before it exited, for the error.

        Bounded twice over — the last few lines, each one shortened —
        because this ends up in a session row, on a page, and in a comment
        on a thread. A git failure says what it was in one line; a stack
        trace says it in its last.
        """
        kept: list[str] = []
        try:
            async for line in docker_engine.stream_logs(container_id, follow=False):
                # Some tools spell ESC as the printable pair "^[".
                text = re.sub(r"(?:\x1b|\^\[)\[[0-?]*[ -/]*[@-~]", "", line).strip()
                if text:
                    kept.append(text[:200])
                    del kept[:-lines]
        except Exception as exc:
            return f"(its output could not be read: {exc})"
        return "\n".join(kept)

    @staticmethod
    async def _push_environment(session: dict[str, Any]) -> dict[str, str]:
        """Settle where a linked repository's session pushes, before its checkout.

        The repository itself when the agent account may push to it, else the
        account's own fork. Recorded on the row so that finalization, pull
        request look-ups and later sessions agree on it.
        """
        handed_over = str(session.get("branch_name") or "")
        if (
            not _uses_repository_sandbox(session)
            or session.get("no_push")
            or str(session.get("trigger_kind") or "") == "analysis"
            or not settings.session_github_token
            # A pull request handed over keeps its own branch on the
            # repository; a fork could never update it.
            or (handed_over and not handed_over.startswith(settings.branch_prefix))
        ):
            return {}
        with repository_context.scope(session):
            target = await github.push_target(str(session["repo_slug"]), settings.github_login)
        fork = "" if target.lower() == str(session["repo_slug"]).lower() else target
        await db.update_session(int(session["id"]), push_repo_slug=fork or None)
        session["push_repo_slug"] = fork or None
        if fork:
            await db.add_event(
                int(session["id"]),
                EventKind.LOG,
                {"lines": [f"[github] the agent account cannot push to {session['repo_slug']}; using its fork {fork}"]},
            )
        return _fork_environment(fork)

    @staticmethod
    async def _continues_earlier_work(session: dict[str, Any], branch: str) -> bool:
        """Whether this session carries on what this workspace was doing.

        The same branch is the same piece of work: an issue that became a
        pull request, the review on it, the review after that. Continuing
        means the agent keeps the conversation it already had instead of
        reading the repository from scratch — the difference between a
        feedback round costing a few thousand tokens and a few million.

        A workspace pointed at something else starts clean, and so does a
        session with no branch of its own to compare.
        """
        if not branch:
            return False
        try:
            previous = await db.last_session_branch(int(session["workspace_id"]), before_session_id=int(session["id"]))
        except Exception as exc:
            logger.info("could not establish what session %s continues: %s", session["id"], exc)
            return False
        return bool(previous) and previous == branch

    async def _prepare_checkout(
        self,
        session: dict[str, Any],
        workspace: dict[str, Any],
        branch: str,
        artifact_host_path: str,
        *,
        continuing: bool = False,
    ) -> None:
        """Phase one: the helper that makes the working copy trustworthy."""
        pr_base = ""
        publication = {}
        workspace_id = session.get("workspace_id")
        if workspace_id is not None:
            try:
                publication = json.loads(publication_path(int(workspace_id)).read_text())
            except FileNotFoundError:
                publication = {}
            if publication.get("branch") == branch:
                pr_base = str(publication["pr_base_branch"])
                # Recover a push whose later PR API call failed, including a
                # transient failure to update the workspace row after recording it.
                await db.set_workspace_base_branch(int(workspace_id), branch)
                workspace = {**workspace, "base_branch": branch}
        is_analysis = str(session.get("trigger_kind") or "") == "analysis"
        target = session.get("workflow_analysis_target") if is_analysis else None
        base_branch = str((session.get("repo_base_branch") if target else None) or workspace["base_branch"])
        # Fleet evidence for an image with no registered repository has
        # nothing to clone: the helper builds an empty repository and the
        # session holds no credential at all.
        no_checkout = str(session.get("trigger_kind") or "") == "security-fleet" and not session.get("repo_url")
        # Fleet evidence with the fleet's configuration repository: cloned
        # with that link's read-only deploy key, never with the bot token.
        # The trigger_ref marks it even after the link is deleted and its
        # team_repository_id is NULL; the key request then fails closed.
        fleet_configuration = str(session.get("trigger_kind") or "") == "security-fleet" and (
            session.get("team_repository_id") is not None
            or str(session.get("trigger_ref") or "").endswith(":configuration")
        )
        push_env = {} if no_checkout else await self._push_environment(session)
        checkout_fork = None
        if (
            session.get("no_push")
            and not is_analysis
            and workspace_id is not None
            and _uses_repository_sandbox(session)
        ):
            # Private sessions can read a previously published branch without
            # acquiring a push target or creating another fork.
            checkout_fork = await db.published_checkout_fork(
                int(workspace_id),
                str(session["repo_slug"]),
                base_branch,
                has_publication_receipt=publication.get("branch") == base_branch,
            )
        env = {
            "LOGOS_SESSION_PHASE": "prepare",
            # Carries the conversation across the home wipe, and nothing
            # else: transcripts are data the same agent wrote, hooks and
            # configuration are not.
            "LOGOS_SESSION_CONTINUE": "1" if continuing else "",
            "LOGOS_SESSION_ID": str(session["id"]),
            "LOGOS_SESSION_BRANCH": branch,
            "LOGOS_SESSION_BASE_BRANCH": base_branch,
            "LOGOS_SESSION_PR_BASE_BRANCH": pr_base,
            "LOGOS_SESSION_REPOSITORY_BRANCH": session.get("repo_base_branch") or "",
            "LOGOS_REPO_URL": session.get("repo_url") or settings.repo_url,
            "LOGOS_REPO_SLUG": session.get("repo_slug") or settings.repo_slug,
            "LOGOS_ARTIFACT_DIR": "/artifacts",
            **push_env,
            # A workspace that continues published agent work starts from
            # that branch, which lives on the fork when the session uses one.
            "LOGOS_SESSION_BASE_ON_FORK": (
                "1" if session.get("push_repo_slug") and base_branch.startswith(settings.branch_prefix) else ""
            ),
            # The account the session's commits belong to. The helper
            # configures git with it, and the finalizer refuses to push if
            # the token turns out to be somebody else's.
            "LOGOS_AGENT_GITHUB_LOGIN": settings.github_login,
        }
        if target:
            env["LOGOS_SESSION_ANALYSIS_TARGET_SHA"] = target["sha"]
        if no_checkout:
            env["LOGOS_SESSION_NO_CHECKOUT"] = "1"
            env["LOGOS_REPO_URL"] = ""
            env["LOGOS_REPO_SLUG"] = ""
        if checkout_fork:
            env["LOGOS_CHECKOUT_FORK_URL"] = f"https://github.com/{checkout_fork}.git"
        # Application analysis must not inherit the shared bot token — even
        # after unlink nulls team_repository_id while repo_url/repo_slug remain.
        # Only an active per-link deploy key authenticates private checkout;
        # otherwise the helper uses anonymous HTTPS.
        team_repo_id = session.get("team_repository_id")
        if settings.session_github_token and not is_analysis and not no_checkout and not fleet_configuration:
            env["GITHUB_TOKEN"] = settings.session_github_token

        # Deploy keys live in runner-owned state and are mounted read-only
        # into trusted helpers, then removed before the agent starts.
        key_runner_path: Path | None = None
        if no_checkout:
            pass
        elif fleet_configuration:
            from . import repo_credentials

            pem = None
            if session.get("team_repository_id") is not None:
                pem = await repo_credentials.fleet_configuration_key(int(session["id"]))
            if not pem:
                raise RuntimeError("the fleet configuration repository changed or has no usable deploy key")
            env["LOGOS_REPO_URL"] = _deploy_key_url(env["LOGOS_REPO_URL"])
            key_runner_path = state_dir(int(session["id"])) / "deploy_key"
            repo_credentials.write_deploy_key_file(pem, key_runner_path)
            _give_to_session_user(key_runner_path)
            env["LOGOS_SSH_DEPLOY_KEY"] = "1"
        elif is_analysis and team_repo_id is not None:
            from . import repo_credentials, worker_rpc

            if worker_rpc.enabled:
                pem = await repo_credentials.analysis_checkout_key(int(session["id"]))
            else:
                pem = await repo_credentials.load_deploy_key_pem(int(team_repo_id))
            if pem:
                env["LOGOS_REPO_URL"] = _deploy_key_url(env["LOGOS_REPO_URL"])
                key_runner_path = state_dir(int(session["id"])) / "deploy_key"
                repo_credentials.write_deploy_key_file(pem, key_runner_path)
                _give_to_session_user(key_runner_path)
                env["LOGOS_SSH_DEPLOY_KEY"] = "1"
                logger.info(
                    "session %s checkout uses deploy key for team_repository %s",
                    session["id"],
                    team_repo_id,
                )
            else:
                logger.info(
                    "session %s linked analysis has no active deploy key; anonymous public checkout only",
                    session["id"],
                )
        elif is_analysis:
            logger.info(
                "session %s analysis has no team_repository_id; anonymous public checkout only",
                session["id"],
            )

        try:
            code = await self._run_helper(
                phase="prepare",
                session_id=session["id"],
                env=env,
                workspace_volume=workspace["volume_name"],
                artifact_host_path=artifact_host_path,
            )
        finally:
            if key_runner_path is not None:
                try:
                    key_runner_path.unlink(missing_ok=True)
                except OSError as exc:
                    logger.warning("could not remove deploy key for session %s: %s", session["id"], exc)
        if code != 0:
            said = self._last_helper_output.pop(session["id"], "")
            raise RuntimeError(f"checkout preparation failed (exit {code}){f': {said}' if said else ''}")
        if target and self._read_result(int(session["id"])).get("checkout_sha") != target["sha"]:
            raise RuntimeError("checkout preparation did not prove the pinned analysis commit")
        self._capture_checkout_baseline(int(session["id"]))
        if str(session.get("trigger_kind") or "") == "review-request":
            # Read now, while only the trusted helper has written the result
            # file: the agent phase runs next and could write anything there.
            sha = str(self._read_result(int(session["id"])).get("checkout_sha") or "").strip()
            if sha:
                path = state_dir(int(session["id"])) / REVIEWED_SHA_FILE
                path.parent.mkdir(parents=True, exist_ok=True)
                path.write_text(sha)

    def _capture_checkout_baseline(self, session_id: int) -> None:
        """Keep the preparation's proof before any untrusted process starts."""
        prepared = self._read_result(session_id)
        sha = prepared.get("checkout_sha")
        branch_sha = prepared.get("checkout_branch_sha")
        comparison_sha = prepared.get("checkout_comparison_sha")
        pr_base = prepared.get("checkout_pr_base_branch")
        if not isinstance(sha, str) or not re.fullmatch(r"[0-9a-f]{40}|[0-9a-f]{64}", sha):
            raise RuntimeError("checkout preparation did not report its original commit")
        if not isinstance(branch_sha, str) or (
            branch_sha and not re.fullmatch(r"[0-9a-f]{40}|[0-9a-f]{64}", branch_sha)
        ):
            raise RuntimeError("checkout preparation did not report the original branch tip")
        if not isinstance(comparison_sha, str) or not re.fullmatch(r"[0-9a-f]{40}|[0-9a-f]{64}", comparison_sha):
            raise RuntimeError("checkout preparation did not report the PR comparison commit")
        if not isinstance(pr_base, str) or not pr_base.strip():
            raise RuntimeError("checkout preparation did not report the PR target branch")
        path = state_dir(session_id) / _CHECKOUT_BASELINE_FILE
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_text(
            json.dumps(
                {
                    "checkout_sha": sha,
                    "branch_sha": branch_sha,
                    "comparison_sha": comparison_sha,
                    "pr_base_branch": pr_base,
                }
            )
        )

    async def _verify_before_push(
        self, session_id: int, workspace: dict[str, Any], env: dict[str, str], artifact_host_path: str
    ) -> dict[str, str] | None:
        """Verify the trusted candidate, or return None for a fresh branch with nothing to publish."""
        try:
            baseline = json.loads((state_dir(session_id) / _CHECKOUT_BASELINE_FILE).read_text())
            sha, branch_sha = baseline["checkout_sha"], baseline["branch_sha"]
            comparison_sha = baseline["comparison_sha"]
            pr_base = baseline["pr_base_branch"]
            if (
                not isinstance(branch_sha, str)
                or not re.fullmatch(r"[0-9a-f]{40}|[0-9a-f]{64}", sha)
                or (branch_sha and not re.fullmatch(r"[0-9a-f]{40}|[0-9a-f]{64}", branch_sha))
                or not re.fullmatch(r"[0-9a-f]{40}|[0-9a-f]{64}", comparison_sha)
                or not isinstance(pr_base, str)
                or not pr_base.strip()
            ):
                raise ValueError("invalid commit")
        except (OSError, ValueError, KeyError, TypeError) as exc:
            raise RuntimeError("missing trusted checkout baseline; start a new session before publishing") from exc
        env = {
            **env,
            "LOGOS_SESSION_CHECKOUT_SHA": sha,
            "LOGOS_SESSION_BRANCH_SHA": branch_sha,
            "LOGOS_SESSION_COMPARISON_SHA": comparison_sha,
            "LOGOS_SESSION_PR_BASE_BRANCH": pr_base,
        }
        code = await self._run_helper(
            phase="snapshot",
            session_id=session_id,
            env={**env, "LOGOS_SESSION_PHASE": "snapshot"},
            workspace_volume=workspace["volume_name"],
            artifact_host_path=artifact_host_path,
        )
        if code != 0:
            raise RuntimeError(
                f"candidate snapshot failed (exit {code}): {self._last_helper_output.pop(session_id, '')}"
            )
        candidate = self._read_result(session_id)
        tree = candidate.get("candidate_tree")
        paths = candidate.get("candidate_paths")
        if not isinstance(tree, str) or not re.fullmatch(r"[0-9a-f]{40}|[0-9a-f]{64}", tree):
            raise RuntimeError("snapshot did not report a candidate tree")
        if not isinstance(paths, list) or not all(isinstance(path, str) for path in paths):
            raise RuntimeError("snapshot did not report changed paths")
        row = await db.get_session(session_id)
        if not row or row.get("status") in {state.value for state in TERMINAL_STATUSES}:
            raise RuntimeError("session was cancelled before verification")
        if not branch_sha and sha == comparison_sha and not paths and tree == candidate.get("comparison_tree"):
            output = "No changes against the prepared base; skipping verification and publication."
            (state_dir(session_id) / "verification.json").write_text(
                json.dumps({"tree": tree, "status": "skipped", "exit_code": None, "output": output})
            )
            await db.add_event(session_id, EventKind.LOG, {"text": output})
            return None
        code = await self._run_helper(
            phase="verify",
            session_id=session_id,
            # An allow-list, never a copy of the credential-bearing environment.
            env={
                "LOGOS_SESSION_PHASE": "verify",
                "LOGOS_VERIFICATION_PATHS": json.dumps(paths),
                "LOGOS_VERIFICATION_TREE": tree,
                **(
                    {
                        "LOGOS_VERIFICATION_MODE": "repository",
                        "LOGOS_VERIFICATION_COMMAND": env.get("LOGOS_VERIFICATION_COMMAND", ""),
                    }
                    if env.get("LOGOS_VERIFICATION_MODE") == "repository"
                    else {}
                ),
            },
            workspace_volume=workspace["volume_name"],
            artifact_host_path=artifact_host_path,
            cache_volume=cache_volume_for(workspace) if _uses_repository_sandbox(row) else None,
        )
        output = self._last_helper_output.pop(session_id, "")
        status = "passed" if code == 0 else "failed"
        # Persist diagnostics in runner-owned state. The verifier cannot write this
        # or the candidate, and a restart repeats the checks instead of trusting artefacts.
        (state_dir(session_id) / "verification.json").write_text(
            json.dumps({"tree": tree, "status": status, "exit_code": code, "output": output})
        )
        await db.add_event(session_id, EventKind.LOG, {"text": f"Verification {status} (exit {code})\n{output}"})
        row = await db.get_session(session_id)
        if not row or row.get("status") in {state.value for state in TERMINAL_STATUSES}:
            raise RuntimeError("session was cancelled before publishing")
        return {
            **env,
            "LOGOS_SESSION_VERIFIED_TREE": tree,
            "LOGOS_SESSION_VERIFICATION": status,
            "LOGOS_SESSION_VERIFICATION_OUTPUT": output[-4000:],
        }

    async def _claimed_issues(self, session_id: int, session: dict[str, Any]) -> list[str]:
        """Issues the agent asks its pull request to close, that are its own to close.

        The agent names them in ``closes.txt``; a name alone is not an
        authorization, so only open issues currently assigned to the agent
        account are kept — the ones it was given or claimed through the
        repository's own process.
        """
        try:
            text = read_artifact_text(artifact_dir(session_id), CLOSES_FILE, limit=4096)
        except FileNotFoundError:
            return []
        except OSError as exc:
            logger.info("could not read the issues session %s wants to close: %s", session_id, exc)
            return []
        numbers = list(dict.fromkeys(re.findall(r"#?(\d{1,9})\b", text)))[:50]
        kept: list[str] = []
        with repository_context.scope(session):
            for number in numbers:
                try:
                    issue = await github.issue_summary(int(number))
                except github.GitHubError as exc:
                    logger.info("session %s: could not read #%s: %s", session_id, number, exc)
                    continue
                login = settings.github_login.lower()
                if (
                    not issue["is_pull_request"]
                    and issue["state"] == "open"
                    and login in {assignee.lower() for assignee in issue["assignees"]}
                ):
                    kept.append(number)
                else:
                    await db.add_event(
                        session_id,
                        EventKind.LOG,
                        {"lines": [f"[github] not closing #{number}: it is not an open issue assigned to {login}"]},
                    )
        return kept

    async def _finalize(self, session_id: int) -> bool:
        """Phase three: commit, push, and open the pull request, if asked.

        The agent phase carried no GitHub credential, so the authenticated
        work happens here — in a runner-owned container that gets the scoped
        token and egress, after the agent has exited. A failed check publishes
        only a draft; other failures stop publication. Neither can deploy.
        """
        session = await db.get_session(session_id)
        if not session:
            logger.warning("no session %s to finalize", session_id)
            return False
        if session.get("no_push"):
            # A read-only session: the row says its work is not to reach the
            # repository, so the credentialed finalization is not run at
            # all — not skipped after it started, refused before it did.
            # The launch did give it a local branch to work in, and the
            # checkout it answered from may hold unpushed edits; none of
            # that may travel to the remote. The reply it owes is in the
            # artifact directory, and the runner posts it from there
            # without a push. "The work reached the repository" is true by
            # construction: there is nothing to land.
            logger.info("session %s is read-only; leaving the remote alone", session_id)
            if str(session.get("trigger_kind") or "") == "analysis":
                from . import analysis_ingest

                if session.get("workflow_analysis_target"):
                    try:
                        prepared = json.loads((state_dir(session_id) / _CHECKOUT_BASELINE_FILE).read_text())
                        proof = prepared["checkout_sha"]
                    except (OSError, ValueError, KeyError, TypeError):
                        proof = None
                    await analysis_ingest.ingest_session(session, trusted_sha=proof)
                else:
                    await analysis_ingest.ingest_session(session)
            return True
        if not session.get("branch_name"):
            logger.warning("no branch recorded for session %s; cannot finalize", session_id)
            return False
        workspace = await db.get_workspace(session["workspace_id"])
        if workspace is None:
            logger.warning("workspace of session %s is gone; cannot finalize", session_id)
            return False
        # The issue the fresh pull request closes — the session's own assigned
        # issue, by the number the row carries, not a reference the task text
        # happens to name. The task renders the issue's body and its
        # conversation, and those references do not authorize closure. Only
        # an assigned issue opens a fresh pull request, so only it has a
        # number to give; anything else leaves the body empty.
        closes = ""
        if session.get("open_pull_request") and session.get("trigger_kind") == "issue":
            number = repository_context.local_ref(str(session.get("trigger_ref") or "")).removeprefix("issue-")
            if number.isdigit():
                closes = number
        if session.get("open_pull_request") and _uses_repository_sandbox(session):
            claimed = await self._claimed_issues(session_id, session)
            closes = ",".join(dict.fromkeys([*([closes] if closes else []), *claimed]))
        env = {
            "LOGOS_SESSION_PHASE": "finalize",
            "LOGOS_SESSION_ID": str(session_id),
            "LOGOS_SESSION_BRANCH": session["branch_name"],
            "LOGOS_SESSION_BASE_BRANCH": workspace["base_branch"],
            "LOGOS_SESSION_TASK": str(session.get("task") or ""),
            "LOGOS_SESSION_OPEN_PR": "1" if session.get("open_pull_request") else "0",
            # The issue the pull request closes, see above: the assigned
            # issue's number, or empty when this session opens no issue pull
            # request. The finalizer reads it rather than the task, for the
            # same reason it reads no_push and open_pull_request from the row.
            "LOGOS_SESSION_CLOSES": closes,
            # Who to ask for a review when this session opens (or reuses) a
            # pull request. Empty means nobody beyond CODEOWNERS.
            "LOGOS_SESSION_PR_REVIEWERS": "" if session.get("repo_slug") else ",".join(settings.pr_reviewers),
            "LOGOS_REPO_URL": session.get("repo_url") or settings.repo_url,
            "LOGOS_REPO_SLUG": session.get("repo_slug") or settings.repo_slug,
            "LOGOS_ARTIFACT_DIR": "/artifacts",
            **_fork_environment(session.get("push_repo_slug")),
            "LOGOS_AGENT_GITHUB_LOGIN": settings.github_login,
            # Whether this session's work may include CI workflow files. With
            # a separate session token GitHub decides — a token without
            # `workflow` scope simply cannot push them. With the fallback the
            # token *does* have the scope, so the finalizer refuses instead:
            # a workflow file the agent wrote would otherwise run with the
            # repository's secrets as soon as its pull request opened.
            "LOGOS_AGENT_WORKFLOW_CHANGES": ("deny" if settings.session_token_is_runner_token else "allow"),
            # Only used when the agent wrote no subject of its own: a plain
            # sentence about the request beats a commit titled after the
            # first line of its task.
            "LOGOS_SESSION_SUBJECT": _fallback_subject(session),
            # The model disclosure the pull request description ends with;
            # written by the runner so the agent cannot change it.
            "LOGOS_SESSION_DISCLOSURE": _footer(session_id, session),
        }
        if session.get("repo_slug"):
            env["LOGOS_VERIFICATION_MODE"] = "repository"
            env["LOGOS_VERIFICATION_COMMAND"] = session.get("verification_command") or ""
        if settings.session_github_token:
            env["GITHUB_TOKEN"] = settings.session_github_token
            env["GH_TOKEN"] = settings.session_github_token
        artifact_host_path = str(
            Path(await docker_engine.volume_mountpoint(settings.artifact_volume)) / str(session_id)
        )
        try:
            env = await self._verify_before_push(session_id, workspace, env, artifact_host_path)
        except RuntimeError as exc:
            self._last_helper_output[session_id] = str(exc)
            return False
        if env is None:
            return True
        code = await self._run_helper(
            phase="finalize",
            session_id=session_id,
            env=env,
            workspace_volume=workspace["volume_name"],
            artifact_host_path=artifact_host_path,
        )
        published = self._read_result(session_id)
        if code == 0 and isinstance(closed_pr := published.get("closed_pr_number"), int):
            # The trusted finalizer observed a closed PR, possibly after the
            # retry was already running. A cancellation owes no reply or retry.
            reason = f"Stopped publication because pull request #{closed_pr} was closed."
            moved = await db.transition_session(
                session_id,
                SessionStatus.CANCELLED,
                expected_status=SessionStatus.FINALIZING,
                finished_at=datetime.now(timezone.utc),
                error=reason,
            )
            if moved:
                await db.add_event(session_id, EventKind.STATUS, {"status": "cancelled", "reason": reason})
            return True
        pushed_sha = published.get("pushed_sha")
        published_tree = published.get("published_tree")
        pr_base = published.get("pr_base_branch")
        if (
            isinstance(pushed_sha, str)
            and re.fullmatch(r"[0-9a-f]{40}|[0-9a-f]{64}", pushed_sha)
            and isinstance(published_tree, str)
            and re.fullmatch(r"[0-9a-f]{40}|[0-9a-f]{64}", published_tree)
            and published_tree == env.get("LOGOS_SESSION_VERIFIED_TREE")
            and isinstance(pr_base, str)
            and pr_base.strip()
            and pr_base == env.get("LOGOS_SESSION_PR_BASE_BRANCH")
        ):
            # Snapshot replaced the agent's result; verification had read-only
            # mounts. Only the trusted finalizer can have written this receipt,
            # even when a subsequent PR API operation made it exit nonzero.
            path = publication_path(int(session["workspace_id"]))
            path.parent.mkdir(parents=True, exist_ok=True)
            temporary = path.with_suffix(".tmp")
            temporary.write_text(
                json.dumps(
                    {
                        "branch": session["branch_name"],
                        "pushed_sha": pushed_sha,
                        "tree": published["published_tree"],
                        "pr_base_branch": published["pr_base_branch"],
                    }
                )
            )
            temporary.replace(path)
            # Never point the workspace at a branch without a trusted publication receipt.
            await db.set_workspace_base_branch(int(session["workspace_id"]), str(session["branch_name"]))
        if code == 0 and env.get("LOGOS_SESSION_VERIFICATION") == "failed":
            publication = (
                "changes were published only as a draft for repair"
                if published.get("pr_url")
                else "no draft pull request was published"
            )
            self._last_helper_output[session_id] = f"verification failed; {publication}: " + env.get(
                "LOGOS_SESSION_VERIFICATION_OUTPUT", ""
            )
            return False
        return code == 0

    # --- supervision ------------------------------------------------------

    def _supervise(self, session_id: int, container_id: str) -> None:
        if session_id in self._supervisors and not self._supervisors[session_id].done():
            return
        task = asyncio.create_task(
            self._supervise_session(session_id, container_id), name=f"agent-session-{session_id}"
        )
        self._supervisors[session_id] = task
        task.add_done_callback(lambda _t: self._supervisors.pop(session_id, None))

    @staticmethod
    def _publish_active_origin(session_id: int, origin: float) -> None:
        # Only the runner writes this directory. An immutable origin between
        # transitions lets tool hooks measure active seconds without runner RPCs.
        path = state_dir(session_id) / "active-origin"
        try:
            value = str(origin)
            if path.exists() and path.read_text() == value:
                return
            path.parent.mkdir(parents=True, exist_ok=True)
            path.parent.chmod(0o755)
            temporary = path.with_suffix(".tmp")
            temporary.write_text(value)
            temporary.chmod(0o644)  # NOSONAR - visible on the read-only state mount
            temporary.replace(path)
        except OSError as exc:
            logger.debug("Cannot publish the active clock of session %s: %s", session_id, exc)

    @staticmethod
    async def _collect_activity(session_id: int, row: dict | None = None) -> None:
        try:
            data = json.loads(read_artifact_text(artifact_dir(session_id), "activity.json", limit=1024))
            if not isinstance(data, dict):
                return
            count = data.get("subagent_count")
            if type(count) is not int or not 0 < count < 2**31 or count <= ((row or {}).get("subagent_count") or 0):
                count = None
            percent, elapsed, stamp = (
                data.get(key) for key in ("progress_percent", "progress_active_s", "progress_reported_us")
            )
            reported = None
            if (
                type(percent) is int
                and 0 <= percent <= 100
                and type(elapsed) is int
                and 0 <= elapsed <= 2**31
                and type(stamp) is int
                and 0 < stamp <= (time.time() + 5) * 1_000_000
            ):
                timestamp = datetime.fromtimestamp(stamp / 1_000_000, timezone.utc)
                previous = (row or {}).get("progress_reported_at")
                if previous is None or previous < timestamp:
                    reported = timestamp
            if count is not None or reported is not None:
                await db.record_session_activity(session_id, count, percent, elapsed, reported)
        except FileNotFoundError:
            pass
        except Exception as exc:
            logger.debug("Cannot collect activity for session %s: %s", session_id, exc)

    async def _supervise_session(self, session_id: int, container_id: str) -> None:
        """Follow a container to its end, persisting its output as it goes.

        Time spent paused does not count against the wall-clock budget: the
        deadline is extended by every paused interval, so a session that
        yields while the platform is busy resumes with the time it had,
        instead of being killed for the hours it spent standing by.
        """
        log_task = asyncio.create_task(self._collect_logs(session_id, container_id))
        try:
            loop = asyncio.get_running_loop()
            # No deadline unless one is configured: see `session_timeout_s`.
            # A session is bounded by capacity, not by a clock.
            budget = settings.session_timeout_s
            deadline = loop.time() + budget if budget > 0 else None
            paused_since: float | None = None
            exit_code: int | None = None
            # Why this session ended, when it ended for a reason of ours.
            # An empty one means the agent decided its own ending.
            stopped_because = ""
            while True:
                now = loop.time()
                if paused_since is not None:
                    if deadline is not None:
                        deadline += now - paused_since
                    paused_since = None
                remaining = (deadline - now) if deadline is not None else None
                if remaining is not None and remaining <= 0:
                    await db.add_event(
                        session_id,
                        EventKind.ERROR,
                        {"message": f"session exceeded {settings.session_timeout_s}s, stopping"},
                    )
                    await docker_engine.stop_container(container_id)
                    exit_code = -1
                    # Carried to the settlement, not only into an event: the
                    # row is what the page shows and what the thread is
                    # answered from, and "failed" with nothing beside it is
                    # the least useful thing a session can end as.
                    stopped_because = f"the session ran past its {settings.session_timeout_s}s budget and was stopped"
                    break
                state, code = await docker_engine.container_state(container_id)
                if state == "paused" and paused_since is None:
                    paused_since = now
                if state == "gone":
                    break
                if state == "exited":
                    exit_code = code
                    break
                # External cancel (e.g. repo unlink) may stamp the row while
                # we wait on Docker; stop here so occupancy can free cleanly.
                row = await db.get_session(session_id)
                if row is not None:
                    if row.get("active_since") and state == "running":
                        self._publish_active_origin(session_id, row["active_since"].timestamp() - row["active_seconds"])
                    await self._collect_activity(session_id, row)
                    status_now = str(row.get("status") or "")
                    err_now = str(row.get("error") or "")
                    if status_now == SessionStatus.CANCELLED.value or err_now.startswith("cancel_requested:"):
                        try:
                            await docker_engine.unpause_container(container_id)
                        except Exception:
                            pass
                        try:
                            await docker_engine.stop_container(container_id, timeout_s=5)
                        except Exception:
                            logger.warning(
                                "could not stop container of externally cancelled session %s",
                                session_id,
                            )
                        if status_now != SessionStatus.CANCELLED.value:
                            await self.cancel(session_id)
                        return
                # A paused container never exits; poll rather than block on
                # /wait so the pause/resume cycle stays observable.
                await asyncio.sleep(5.0 if remaining is None else min(5.0, max(1.0, remaining)))
        except asyncio.CancelledError:
            raise
        except Exception as exc:
            logger.exception("supervision of session %s failed", session_id)
            await self._settle(session_id, exit_code=None, error=str(exc))
            return
        finally:
            log_task.cancel()

        await self._settle(session_id, exit_code=exit_code, error=stopped_because or None)

    async def _collect_logs(self, session_id: int, container_id: str) -> None:
        """Persist the container's output as events so the UI can follow it.

        Batched by size *and* by time. Size alone was the bug worth naming:
        an agent that prints a handful of lines a minute — which is what
        reading code and running tests looks like — filled a batch of twenty
        only after several minutes, so a session that was working perfectly
        well looked like a session that had hung. Whatever has arrived is
        written within a couple of seconds, and a chatty agent still gets
        one row per twenty lines rather than one per line.
        """
        # Bounded: a session that prints faster than the database accepts
        # rows must slow its reader down, not grow a queue until the runner
        # runs out of memory. The reader blocking is the backpressure — the
        # container's own log buffer is where the surplus waits, which is
        # what it is for.
        lines: asyncio.Queue[str | None] = asyncio.Queue(maxsize=LOG_QUEUE_MAX)

        reader_done = asyncio.Event()

        async def read() -> None:
            # The stream is followed in its own task so the writer below can
            # wake on a timeout: awaiting the iterator directly would block
            # until the next line, which is exactly the line that is late.
            try:
                async for line in docker_engine.stream_logs(container_id, follow=True):
                    await lines.put(line)
            except asyncio.CancelledError:
                raise
            except Exception as exc:
                logger.warning("log collection for session %s stopped: %s", session_id, exc)
            finally:
                # Never blocking on a full queue: the end-of-stream marker
                # is what lets the writer finish, and waiting for room in a
                # queue nobody is draining any more would hang the task
                # that is trying to end. The flag is what the writer really
                # goes by, because a full queue drops the marker.
                reader_done.set()
                try:
                    lines.put_nowait(None)
                except asyncio.QueueFull:
                    pass

        reader = asyncio.create_task(read())
        batch: list[str] = []

        async def flush() -> None:
            nonlocal batch
            if not batch:
                return
            await db.add_event(session_id, EventKind.LOG, {"lines": batch})
            await self._note_usage(session_id, batch)
            batch = []

        try:
            while True:
                try:
                    line = await asyncio.wait_for(lines.get(), timeout=LOG_FLUSH_S)
                except (TimeoutError, asyncio.TimeoutError):
                    await flush()
                    if reader_done.is_set() and lines.empty():
                        # The stream ended and everything it produced has
                        # been written. Waiting for a marker that a full
                        # queue swallowed would wait forever.
                        return
                    continue
                if line is None:
                    await flush()
                    return
                batch.append(line)
                if len(batch) >= LOG_BATCH_LINES:
                    await flush()
        except asyncio.CancelledError:
            raise
        finally:
            reader.cancel()

    async def _note_usage(self, session_id: int, lines: list[str]) -> None:
        """Carry the usage the agent reports into the session row.

        The authoritative numbers arrive with the result file at the end. A
        session that runs for an hour should not show zero for that hour, so
        the agent reports what it has spent so far on its own transcript and
        the newest of those lines updates the row as it goes.
        """
        for line in reversed(lines):
            match = _USAGE_LINE.match(line)
            if match is None:
                continue
            written = match.group("tout")
            try:
                await db.update_session_usage(
                    session_id,
                    tokens_in=int(match.group("tin")),
                    # Absent until the invocation reports its total. Zero is
                    # the right value to pass — the column only ever moves
                    # upwards, so an unknown figure leaves the last known
                    # one standing.
                    tokens_out=int(written) if written else 0,
                )
            except Exception as exc:
                logger.debug("could not record the usage of session %s: %s", session_id, exc)
            return

    # --- settlement -------------------------------------------------------

    @staticmethod
    async def _may_try_again(session: dict[str, Any]) -> bool:
        """Whether this request has attempts left at all.

        Distinguishes "the replacement failed to be created" from "this
        request has had its three goes": the first is worth waiting for, the
        second would keep a settled session owing an answer forever.
        """
        if session.get("trigger_kind") in {"security-analysis", "security-fix", "security-fleet"}:
            return False
        ref = str(session.get("trigger_ref") or "")
        if not ref:
            return False
        try:
            return await db.attempts_for_trigger(ref) < _MAX_ATTEMPTS_PER_REQUEST
        except Exception as exc:
            # A database that blinked is not an answer. Treated as "yes,
            # there is another attempt", so the reply stays owed and a later
            # sweep decides once the question can be asked again — the
            # alternative loses the request on a transient failure.
            logger.info("could not count the attempts on %s; keeping the answer owed: %s", ref, exc)
            return True

    async def _watch_the_checks(self, session: dict[str, Any], pushed_sha: str) -> None:
        """Follow the checks of what this session pushed, and act on red.

        A session ends minutes before its pull request's checks conclude, so
        it never learns that its change failed them — the linters it could
        not run, a test it did not think to run, a build it broke. Nobody
        told it, and the next thing that happened was a person finding a red
        pull request.

        Written down before it is watched. The watching itself takes minutes
        of an in-memory task, and a runner that is redeployed inside those
        minutes would otherwise forget the pull request entirely; the row
        says the follow-up is owed, and any later pass can pick it up.
        """
        # Security work can target other repositories and owns its assessment
        # lifecycle. The general watcher uses the runner's default repository.
        if session.get("trigger_kind") in {"security-analysis", "security-fix", "security-fleet"}:
            return
        branch = str(session.get("branch_name") or "")
        if not branch or not session.get("trigger_ref"):
            # A session queued by a person is that person's to follow up.
            return
        try:
            await db.update_session(int(session["id"]), checks_sha=pushed_sha, checks_watch="pending")
        except Exception as exc:
            # Worth trying anyway: an unrecorded watch is still a watch, and
            # the only thing lost is surviving a restart.
            logger.info("could not record the check watch of session %s: %s", session.get("id"), exc)
        self._start_watching(session, branch, pushed_sha)

    def _start_watching(self, session: dict[str, Any], branch: str, pushed_sha: str) -> None:
        """Follow one commit's checks, once at a time per session."""
        sid = int(session["id"])
        if sid in self._watching_checks:
            return
        self._watching_checks.add(sid)
        task = asyncio.create_task(self._take_up_a_red_build(session, branch, pushed_sha))
        task.add_done_callback(lambda _: self._watching_checks.discard(sid))

    async def resume_check_watches(self) -> None:
        """Take up the check follow-ups a previous process was in the middle of.

        The row outlives the task that was watching it, which is the point:
        a redeploy in the wrong two minutes used to lose the follow-up for
        good. Also the retry path for a follow-up whose database write
        failed — the intent stays `pending` until it is actually done.
        """
        try:
            owed = await db.sessions_awaiting_checks()
        except Exception as exc:
            logger.info("could not look for check follow-ups: %s", exc)
            return
        for session in owed:
            branch = str(session.get("branch_name") or "")
            sha = str(session.get("checks_sha") or "")
            if not branch or not sha:
                await self._checks_settled(int(session["id"]))
                continue
            if _older_than(session.get("finished_at"), CHECK_WATCH_HORIZON_S):
                # Checks that have not concluded in hours are not going to,
                # and asking about them forever is a poll with no end.
                logger.info("giving up on the checks of session %s; they never concluded", session.get("id"))
                await self._checks_settled(int(session["id"]))
                continue
            if int(session["id"]) not in self._watching_checks:
                logger.info("taking up the check follow-up of session %s again", session.get("id"))
            self._start_watching(session, branch, sha)

    async def resume_retries(self) -> None:
        """Take up the requests whose replacement was never created.

        A settlement queues the next attempt itself. When that fails — a
        database that blinked in the one second it was asked — the request
        is gone for good: its reference counts as handled forever, so no
        poll finds it again, and its reply has been abandoned. Nobody is
        coming back to it.

        So the failure is read off the rows on every pass. What this does is
        the settlement's own retry, one pass later, and the attempt count
        bounds it exactly as it bounds that one.
        """
        try:
            owed = await db.sessions_owing_a_replacement(
                max_attempts=_MAX_ATTEMPTS_PER_REQUEST,
                since=datetime.now(timezone.utc) - timedelta(seconds=RETRY_HORIZON_S),
            )
        except Exception as exc:
            logger.info("could not look for requests owing another attempt: %s", exc)
            return
        for session in owed:
            logger.info(
                "session %s failed without a replacement; taking %s up again",
                session.get("id"),
                session.get("trigger_ref"),
            )
            await self.take_up_again(session, note=_another_attempt_at(session))

    async def _checks_settled(self, session_id: int) -> None:
        """Say that nobody owes this session's checks anything further."""
        try:
            await db.update_session(session_id, checks_watch="done")
        except Exception as exc:
            # Left pending, which costs one more look at a commit whose
            # checks are green by then — and never a second retry, because
            # the attempt count bounds that.
            logger.info("could not close the check watch of session %s: %s", session_id, exc)

    async def _take_up_a_red_build(self, session: dict[str, Any], branch: str, pushed_sha: str) -> None:
        with repository_context.scope(session):
            status, detail = await github.wait_for_checks(pushed_sha)
        if status == "timeout":
            # Not an answer. The checks may still be running, or may never
            # have been queued; either way there is no failure to fix, and
            # queueing a session to fix nothing costs a slot and posts a
            # comment about a pull request that is fine. Still owed, so the
            # next pass asks again.
            logger.info("the checks of session %s have not concluded: %s", session.get("id"), detail)
            return
        if status == "success":
            logger.info("the checks of session %s passed", session.get("id"))
            await self._checks_settled(int(session["id"]))
            return
        number = github.pr_number_from_url(session.get("pr_url"))
        if number is not None:
            try:
                with repository_context.scope(session):
                    pull = await github.pull_request(number)
            except Exception as exc:
                logger.info("could not check PR #%s before retrying CI: %s", number, exc)
                return  # The pending watch will be retried.
            if pull["state"] == "closed" or pull["head"]["sha"] != pushed_sha:
                await self._checks_settled(int(session["id"]))
                return
        logger.info("the checks of session %s did not pass; taking the work up again", session.get("id"))
        taken = await self.take_up_again(
            session,
            note=(
                f"Your last change to `{branch}` is on the pull request, and its checks did not pass. "
                f"This is that same piece of work, one round later:\n\n> {detail[:1500]}\n\n"
                "Fix what the checks are complaining about. The linters CI runs are installed in "
                "this image, so you can run them on what you changed before you finish."
            ),
        )
        if taken is not None or not await self._may_try_again(session):
            # Either the follow-up exists, or this request has had its
            # attempts. What is left pending is the third case: a database
            # that blinked, which the next pass tries again.
            await self._checks_settled(int(session["id"]))

    async def take_up_again(
        self, session: dict[str, Any], *, by: str = "the runner", note: str = "", wake_scheduler: bool = True
    ) -> int | None:
        """Queue this session's work once more, from where it came from.

        The same task, workspace, branch, thread and urgency; a new row, so
        the attempt that failed keeps its transcript and its reason. Bounded
        by how many attempts that one request has already had: a request
        nothing can be made of stops being taken up rather than looping.

        Returns the new session's id, or None when it was not taken up.
        """
        from . import worker_rpc

        if worker_rpc.enabled:
            from .worker_store import retry_session

            return await retry_session(int(session["id"]), note)
        if session.get("trigger_kind") in {"security-analysis", "security-fix", "security-fleet"}:
            return None
        ref = str(session.get("trigger_ref") or "")
        if ref:
            try:
                attempts = await db.attempts_for_trigger(ref)
            except Exception as exc:
                logger.info("could not count the attempts on %s: %s", ref, exc)
                return None
            if attempts >= _MAX_ATTEMPTS_PER_REQUEST:
                logger.info("not taking %s up again: %s attempts is enough", ref, attempts)
                return None
        try:
            new_id = await db.create_session(
                workspace_id=int(session["workspace_id"]),
                task=f"{note.strip()}\n\n{session['task']}" if note.strip() else str(session["task"]),
                model=session.get("model"),
                created_by=by,
                open_pull_request=bool(session.get("open_pull_request")),
                # Read-only is a property of the work, not the attempt: a
                # retried answer still must not push.
                no_push=bool(session.get("no_push")),
                # Deploying is a decision per attempt, not a property of the
                # work.
                deploy_to_dev=False,
                screenshot_paths=[],
                trigger_kind=session.get("trigger_kind"),
                trigger_ref=session.get("trigger_ref"),
                branch=session.get("branch_name"),
                reply_target=session.get("reply_target"),
                reaction_target=session.get("reaction_target"),
                priority=int(session.get("priority") or 50),
                priority_reason=session.get("priority_reason"),
                repo_url=session.get("repo_url"),
                repo_slug=session.get("repo_slug"),
                team_repository_id=session.get("team_repository_id"),
                verification_command=session.get("verification_command"),
                repo_base_branch=session.get("repo_base_branch"),
                workflow_analysis_target=session.get("workflow_analysis_target"),
                retry_analysis_session_id=session.get("id") if session.get("trigger_kind") == "analysis" else None,
                point_workspace_at=resumption_base(session),
                retry_inference_session_id=int(session["id"]),
            )
        except Exception as exc:
            logger.warning("could not take session %s up again: %s", session.get("id"), exc)
            return None
        await db.add_event(new_id, EventKind.STATUS, {"status": "queued", "retry_of": session.get("id")})
        logger.info("session %s queued as another attempt at %s", new_id, ref or session.get("id"))
        if wake_scheduler:
            self.request_scheduler_pass()
        return new_id

    async def _react(self, session: dict[str, Any] | None, content: str) -> None:
        """Show on the thread how far this session's work has got.

        Best effort in both directions: a reaction that does not appear
        costs nothing, and one that is already there is answered with a 200,
        so a resumed or re-settled session leaves no duplicates.
        """
        target = str((session or {}).get("reaction_target") or "")
        if not target:
            return
        try:
            await github.react(target, content)
        except Exception as exc:
            logger.info("could not react on %s: %s", target, exc)

    async def _settle(self, session_id: int, *, exit_code: int | None, error: str | None) -> None:
        """Record the outcome of a finished session and clean up after it.

        The row stops counting in the memory budget when it reaches its
        final state, which can be before its container has stopped (a
        supervision error settles a container that may still run). Its
        memory is held until the container is seen stopped.
        """
        # A request written just before the agent exited — a release note on
        # an issue it gave up — is still carried out.
        try:
            finished = await db.get_session(session_id)
            if finished and finished.get("status") == SessionStatus.RUNNING.value:
                await self.serve_github_requests([finished])
        except Exception as exc:
            logger.info("could not look for last GitHub requests of session %s: %s", session_id, exc)
        await self._collect_activity(session_id)
        if exit_code == 0 and not error:
            # A clean agent exit is not yet a finished session: the agent
            # phase carried no GitHub credential, so the trusted finalizer
            # performs the authenticated work (commit, push, pull request)
            # and updates the result file before settlement reads it.
            status = ((await db.get_session(session_id)) or {}).get("status")
            if status not in (SessionStatus.RUNNING.value, SessionStatus.FINALIZING.value):
                # A competing actor reached the row first: it is no longer
                # ours to finish, and nothing is recorded. Whether the
                # container may be removed depends on *which* actor.
                logger.warning("settlement of session %s found the row in %r; not recording it", session_id, status)
                if status in {state.value for state in TERMINAL_STATUSES}:
                    # Cancelled or already settled: the row is finished and
                    # the container is a leftover.
                    await self._cleanup_container(session_id)
                else:
                    # Paused, or starting again: the session is alive and
                    # somebody else owns it. Removing its container here is
                    # how a paused session ends up with nothing to thaw —
                    # unresumable, holding a workspace, and blocking the
                    # queue behind it. Left alone, whoever owns the row
                    # decides what happens to it.
                    logger.info("leaving the container of session %s alone: its row is %r", session_id, status)
                return
            if status == SessionStatus.RUNNING.value:
                # Claim the non-pausable finalizing state *before* the
                # helper starts: while the row is still running, a
                # scheduler pass can move it to paused — but the agent
                # container is already gone, so Docker ignores the pause
                # (409), and a later resume would return the row to running
                # with no supervisor left to finish it. The claim is the
                # same atomic move the terminal transition is: a cancel
                # that wins it owns the row, and this settlement records
                # nothing.
                if not await db.transition_session(session_id, SessionStatus.FINALIZING):
                    logger.warning(
                        "session %s was claimed by another actor before finalization; only cleaning up",
                        session_id,
                    )
                    await self._cleanup_container(session_id)
                    return
            # The row is already finalizing: a restart interrupted the first
            # finalizer. It repeats verification against the original baseline
            # and recognizes its exact already-pushed snapshot, so restarting
            # neither loses base changes nor overwrites another push.
            # Failed verification may publish a draft but still fails the session.
            if not await self._finalize(session_id):
                said = self._last_helper_output.pop(session_id, "")
                error = "finalization did not pass"
                if said:
                    # The same reason the preparation failure carries one: a
                    # push that was refused says why, and the sentence above
                    # says only that something was.
                    error = f"{error}: {said}"
        result = self._read_result(session_id)
        succeeded = exit_code == 0 and not error

        fields: dict[str, Any] = {
            "finished_at": datetime.now(timezone.utc),
            "exit_code": exit_code,
        }
        if error:
            fields["error"] = error[:4000]
        elif result.get("error"):
            fields["error"] = str(result["error"])[:4000]
        for key in ("tokens_in", "tokens_out"):
            if isinstance(result.get(key), int):
                fields[key] = result[key]
        if isinstance(result.get("cost_usd"), (int, float)):
            fields["cost_usd"] = float(result["cost_usd"])
        if result.get("pr_url"):
            fields["pr_url"] = str(result["pr_url"])

        # The finalizing row covers its helpers. Transfer the agent's memory just
        # before the terminal transition, including on a supervision error.
        row = await db.get_session(session_id)
        container_id = (row or {}).get("container_id")
        token = _hold(_memory_of(row)) if container_id else None
        try:
            moved = await db.transition_session(
                session_id, SessionStatus.SUCCEEDED if succeeded else SessionStatus.FAILED, **fields
            )
            if moved:
                await self._record_outcome(session_id, succeeded, fields, result)
            else:
                logger.warning("settlement of session %s lost the terminal transition; only cleaning up", session_id)
            if await self._cleanup_container(session_id) == container_id:
                container_id = None  # Removal confirmed. Screenshots may use this memory immediately.
        finally:
            _release_in_background(token, container_id)

        if moved and succeeded:
            await self._capture_screenshots(session_id)

    async def _record_outcome(
        self, session_id: int, succeeded: bool, fields: dict[str, Any], result: dict[str, Any]
    ) -> None:
        await db.add_event(
            session_id,
            EventKind.STATUS,
            {
                "status": "succeeded" if succeeded else "failed",
                "exit_code": fields["exit_code"],
                "error": fields.get("error"),
            },
        )
        session_row = (await db.get_session(session_id)) or {}

        if result.get("pr_url"):
            await db.add_event(session_id, EventKind.PULL_REQUEST, {"url": result["pr_url"]})

        if not succeeded:
            # Somebody is looking at a thread that has been marked as picked
            # up and started. Saying that it did not work out belongs there
            # too — an answer that never comes is the worst of the three.
            await self._react(session_row, github.REACTION_FAILED)
            if session_row.get("trigger_ref"):
                # A request the runner took on and could not finish is a
                # request nobody is coming back to: the reference counts as
                # handled forever, so no later pass finds it again, and the
                # only way back was somebody noticing. Taken up again here,
                # bounded by the same three attempts as everything else, so
                # a task that cannot be done stops rather than loops.
                #
                # What comes of this is not checked here on purpose. A
                # database that blinked during the attempt would otherwise
                # lose the request for good, and the row it left behind is
                # exactly what `resume_retries` looks for.
                await self.take_up_again(session_row, note=_another_attempt_at(session_row))

        # A session finds out what its own change did to the checks — the one
        # thing it could never learn from inside the sandbox, and the thing
        # a person would notice within a minute of pushing.
        if succeeded and result.get("pushed_sha"):
            await self._watch_the_checks(session_row, str(result["pushed_sha"]))

        # Somebody asked this session a question. The agent phase holds no
        # GitHub credential, so it wrote the answer into its artefact
        # directory and this is where the answer is posted — by the process
        # that does hold the token. Posted even for a failed session: a
        # partial answer can help someone waiting in a thread. Requested
        # reviews require a successful session before submitting a verdict.
        await self._post_reply(session_id)

    @staticmethod
    async def _still_wanted(workspace: dict[str, Any]) -> bool:
        """Whether a workspace belongs to work that is not finished yet.

        A pull request that is still open is still being worked on, however
        long its checkout has been idle: the next review continues it, and
        removing the volume would take the conversation with it — the whole
        history of the change, re-read from scratch on the next round.

        A branch whose pull request cannot be looked up is kept: losing a
        working copy because GitHub was briefly unreachable is the more
        expensive mistake.
        """
        branch = str(workspace.get("base_branch") or "")
        if not branch or branch in settings.protected_branches:
            return False
        try:
            with repository_context.scope(workspace):
                pull = await github.open_pull_request_for(branch)
        except Exception:
            logger.info("keeping workspace '%s': its pull request could not be looked up", workspace.get("name"))
            return True
        if pull is None:
            return False
        logger.debug(
            "keeping workspace '%s': pull request #%s on '%s' is still open",
            workspace.get("name"),
            pull.get("number"),
            branch,
        )
        return True

    async def sweep_workspaces(self) -> None:
        """Remove the workspaces the runner made for work that is finished.

        A workspace is a Docker volume holding a working copy. One created
        for a piece of triggered work has no meaning once that work is done,
        and left behind they fill the parallel ceiling with checkouts nobody
        is using — the ceiling counts workspaces, not sessions. Operators'
        workspaces are never touched: they made them, they keep them.

        The idle grace is what keeps this from deleting a workspace out from
        under the session it was just created for: between queueing and
        claiming, that session is not active yet either.
        """
        cutoff = datetime.now(timezone.utc) - _WORKSPACE_IDLE_GRACE
        try:
            disposable = await db.disposable_workspaces(cutoff)
        except Exception as exc:
            logger.warning("could not look for finished workspaces: %s", exc)
            return
        for workspace in disposable:
            name, volume = workspace.get("name"), workspace.get("volume_name")
            if await self._still_wanted(workspace):
                continue
            if worker_runtime.active():
                # Core retires this exact volume generation under the queue
                # lock. The worker's cleanup loop retries its removal.
                if await db.archive_workspace(int(workspace["id"]), expected_volume=volume):
                    logger.info("retired finished workspace '%s' and queued its volumes for removal", name)
                continue
            # The volume goes first, the row is retired second: a failure in
            # between leaves the workspace un-archived, so the next sweep
            # finds it again and tries the volume once more. Retiring first
            # would leave a volume nothing knows about.
            try:
                await docker_engine.remove_volume(str(volume), force=True)
                await docker_engine.remove_volume(cache_volume_for(workspace), force=True)
            except Exception as exc:
                logger.warning("could not remove the volume of finished workspace '%s': %s", name, exc)
                continue
            if await db.archive_workspace(int(workspace["id"])):
                logger.info("retired finished workspace '%s' and reclaimed its volume", name)

    async def deliver_pending_replies(self) -> None:
        """Try again for answers that did not reach GitHub the first time.

        Delivery happens once when a session settles, and a timeout or a 5xx
        at that moment would otherwise lose the answer for good: the trigger
        reference counts as handled, so nothing looks at it again. Every
        scheduler pass gives the few outstanding ones another go, until they
        land or the attempts run out.
        """
        try:
            owing = await db.sessions_owing_a_reply(_MAX_REPLY_ATTEMPTS)
        except Exception as exc:
            logger.warning("could not look for undelivered answers: %s", exc)
            return
        for row in owing:
            await self._post_reply(int(row["id"]))

    async def _post_reply(self, session_id: int) -> None:
        """Post the answer a session wrote, if it was asked for one.

        Serialized on ``_reply_lock``: the settlement and the reply sweep can
        both reach the same session at the same moment, and without the lock
        both read ``reply_posted_at`` as unset and both post — the thread then
        shows the answer twice, a second apart. The runner is one worker, so
        one lock is enough, and the row is re-read inside it, so the second
        caller sees the first's stamp and stops.
        """
        async with self._reply_lock:
            await self._post_reply_once(session_id)

    async def _post_reply_once(self, session_id: int) -> None:
        session = await db.get_session(session_id)
        with repository_context.scope(session):
            await self._post_repository_reply(session_id, session)

    async def _post_repository_reply(self, session_id: int, session: dict[str, Any] | None) -> None:
        """The body of :meth:`_post_reply`, run with the reply lock held."""
        target = str((session or {}).get("reply_target") or "")
        if not target:
            return
        if (session or {}).get("reply_posted_at"):
            return
        if str((session or {}).get("trigger_kind") or "") == "review":
            # A review is several questions, one per inline comment: the
            # answers go back thread by thread, each thread resolved after,
            # and the reviewer is asked to look at the pull request again.
            try:
                await self._post_review_reply(session_id, session or {}, target)
            except Exception as exc:
                # Counted, not given up on: the next scheduler pass resumes
                # where this attempt stopped until it lands or the attempts
                # run out.
                await db.record_reply_attempt(session_id, delivered=False)
                logger.warning("could not post the review answer of session %s (will retry): %s", session_id, exc)
                await db.add_event(session_id, EventKind.ERROR, {"error": f"could not post the review reply: {exc}"})
            return
        if str((session or {}).get("trigger_kind") or "") == "review-request":
            await self._post_requested_review(session_id, session or {}, target)
            return
        await self._post_single_reply(session_id, session or {}, target)

    async def _post_requested_review(self, session_id: int, session: dict[str, Any], target: str) -> None:
        """Submit one explicit verdict for a completed review of the current head."""
        match = re.fullmatch(r"issue:(\d+)", target)
        if match is None or session.get("status") != SessionStatus.SUCCEEDED.value:
            # Settlement already handles retries for failed sessions. Never vote on partial output.
            await db.abandon_reply(session_id, attempts=_MAX_REPLY_ATTEMPTS)
            return
        answer = await self._read_answer(session_id)
        if answer is None:
            return
        verdict = answer.capitalize()
        commit_id = self._reviewed_sha(session_id)
        try:
            comments = self._read_review_comments(session_id)
        except (ValueError, RecursionError):
            logger.info("session %s wrote invalid review findings", session_id)
            await self._no_answer(session_id, session)
            return
        if comments is None:
            await db.record_reply_attempt(session_id, delivered=False)
            return
        # A missing answer or a legacy summary must never count as approval.
        if not commit_id or verdict != ("Rejected" if comments else "Accepted"):
            await self._no_answer(session_id, session)
            return

        number = int(match.group(1))
        marker = _answer_marker(session_id)
        try:
            url = ""
            if not await github.pull_review_contains(number, marker):
                pull = await github.pull_request(number)
                if pull["state"] != "open":
                    await db.abandon_reply(session_id, attempts=_MAX_REPLY_ATTEMPTS)
                    return
                if pull["head"]["sha"] != commit_id:
                    logger.info("pull request #%s moved since session %s reviewed it", number, session_id)
                    await self._no_answer(session_id, session)
                    return
                url = await self._submit_verdict(
                    number, verdict, comments, commit_id=commit_id, marker=marker, footer=_footer(session_id, session)
                )
        except Exception as exc:
            await db.record_reply_attempt(session_id, delivered=False)
            logger.warning("could not post the review of session %s (will retry): %s", session_id, exc)
            await db.add_event(session_id, EventKind.ERROR, {"error": f"could not post the review: {exc}"})
            return
        await db.record_reply_attempt(session_id, delivered=True)
        await db.add_event(session_id, EventKind.PULL_REQUEST, {"url": url, "reply": True})
        logger.info("session %s reviewed at %s", session_id, url)

    @staticmethod
    async def _submit_verdict(
        number: int, verdict: str, comments: list[dict[str, Any]], *, commit_id: str, marker: str, footer: str
    ) -> str:
        """Keep the change request even when GitHub cannot anchor an inline finding."""
        try:
            return await github.create_pull_review(
                number,
                f"{verdict}\n\n{marker}",
                comments,
                event="APPROVE" if verdict == "Accepted" else "REQUEST_CHANGES",
                commit_id=commit_id,
                footer=footer,
            )
        except github.GitHubError as exc:
            if exc.status != 422 or not comments:
                raise
        reasons = "\n".join(f"- `{c['path']}:{c['line']}` {c['body']}" for c in comments)
        if len(reasons) > REVIEW_FINDING_CHARS:
            reasons = reasons[: REVIEW_FINDING_CHARS - 1].rstrip() + "…"
        return await github.create_pull_review(
            number,
            f"Rejected\n\n{reasons}\n\n{marker}",
            [],
            event="REQUEST_CHANGES",
            commit_id=commit_id,
            footer=footer,
        )

    @staticmethod
    def _reviewed_sha(session_id: int) -> str:
        """The commit a requested review read, as the trusted checkout recorded it."""
        try:
            return (state_dir(session_id) / REVIEWED_SHA_FILE).read_text().strip()
        except OSError:
            return ""

    def _read_review_comments(self, session_id: int) -> list[dict[str, Any]] | None:
        """Read blocking findings. Malformed output requires a fresh review, I/O errors a retry."""
        try:
            raw = read_artifact_text(artifact_dir(session_id), REVIEW_COMMENTS_FILE, limit=settings.artifact_max_bytes)
        except FileNotFoundError:
            return []
        except OSError as exc:
            logger.warning("could not read the review comments of session %s (will retry): %s", session_id, exc)
            return None
        entries = json.loads(raw)
        if not isinstance(entries, list):
            raise ValueError("review findings must be a list")
        comments: list[dict[str, Any]] = []
        for entry in entries:
            if not isinstance(entry, dict):
                raise ValueError("review finding must be an object")
            file, line, text = entry.get("path"), entry.get("line"), entry.get("body")
            if not isinstance(file, str) or not file.strip():
                raise ValueError("review finding needs a path")
            if not isinstance(text, str) or not 0 < len(text.strip()) <= REVIEW_FINDING_CHARS:
                raise ValueError("review finding needs a short body")
            if not isinstance(line, int) or isinstance(line, bool) or line <= 0:
                raise ValueError("review finding needs a positive line number")
            comments.append({"path": file.strip(), "line": line, "body": text.strip()})
        return comments

    async def _post_single_reply(self, session_id: int, session: dict[str, Any], target: str) -> None:
        """One answer, posted where its question was asked.

        A review whose threads are gone (the review was deleted) owes its
        whole answer at once: the summary and every per-comment answer, in
        whatever mix was written — none of it may be left unsaid in a
        fallback where the threads cannot receive it.

        A comment cannot say more than GitHub's limit, so an answer that
        long is not shortened: it is posted in order, one bounded chunk at
        a time, and every chunk carries its own mark. Each mark is the
        durable record of its chunk — a retry reconciles chunk by chunk,
        resumes where the delivery stopped, and says nothing twice.
        """
        body = await self._read_answer(session_id)
        if body is None:
            return
        answers = await self._combined_review_answers(session_id)
        if answers is None:
            return
        if body and answers:
            body = f"{body}\n\n{answers}"
        elif not body:
            body = answers
        if not body:
            await self._no_answer(session_id, session)
            return
        number = None
        comment_id = None
        if target.startswith("issue:"):
            number = int(target.partition(":")[2])
        elif target.startswith("review_comment:"):
            rest = target.partition(":")[2]
            number, _, comment_text = rest.partition(":")
            number, comment_id = int(number), int(comment_text)
        try:
            # One map for the whole delivery, when the chunks go into a
            # review thread: every chunk's look-up asks it, and rebuilding
            # its pages for each of them would be the delivery paying for
            # its own length twice.
            threads = await github.review_thread_map(number) if comment_id is not None else None
            url = ""
            for index, chunk in enumerate(self._reply_chunks(body)):
                # The chunk's POST is not idempotent, on either target: a
                # confirmation lost on the way back leaves it posted
                # without the state knowing, and its mark — on the pull
                # request, or in the thread it went into — is the answer
                # to whether posting again would say it twice. A chunk
                # already found is the delivery's durable record of
                # itself, and the pass resumes after it. The look-up
                # fails like the POST: the attempt is recorded
                # undelivered, and the next pass tries again.
                marker = _answer_marker(session_id) if index == 0 else _answer_chunk_marker(session_id, index)
                if comment_id is not None:
                    if await github.review_reply_is_in_thread(number, comment_id, marker, threads):
                        logger.info("session %s found its answer chunk %s already at %s", session_id, index, target)
                        continue
                elif number is not None:
                    if await github.issue_comment_contains(number, marker):
                        logger.info("session %s found its answer chunk %s already at %s", session_id, index, target)
                        continue
                chunk += "\n\n" + marker
                url = await self._send_reply(target, chunk, footer=_footer(session_id, session))
        except Exception as exc:
            # Counted, not given up on: the next scheduler pass resumes
            # after the chunks whose marks it finds, and tries again until
            # the answer is whole or the attempts run out.
            await db.record_reply_attempt(session_id, delivered=False)
            logger.warning("could not post the answer of session %s (will retry): %s", session_id, exc)
            await db.add_event(session_id, EventKind.ERROR, {"error": f"could not post the reply: {exc}"})
            return
        await db.record_reply_attempt(session_id, delivered=True)
        await db.add_event(session_id, EventKind.PULL_REQUEST, {"url": url, "reply": True})
        logger.info("session %s answered at %s", session_id, url)

    async def _read_answer(self, session_id: int) -> str | None:
        """The session's summary answer; None when the file could not be read.

        A mount that is not there yet, a permission, a read error: the file
        may well exist and be readable on the next pass, so this counts as
        an attempt rather than as an answer that was never written. Only a
        file that is genuinely absent is final.
        """
        try:
            return read_artifact_text(artifact_dir(session_id), REPLY_FILE, limit=settings.artifact_max_bytes).strip()
        except FileNotFoundError:
            return ""
        except OSError as exc:
            await db.record_reply_attempt(session_id, delivered=False)
            logger.warning("could not read the answer of session %s (will retry): %s", session_id, exc)
            return None

    async def _combined_review_answers(self, session_id: int) -> str | None:
        """The per-comment review answers, combined into one text.

        Where the threads that were to receive them are gone, one comment
        says what all of them said. An unreadable file is an attempt, not
        an absence: the next pass may read it, and combining what is
        readable would deliver an incomplete set as the whole.
        """
        replies_dir = artifact_dir(session_id) / REPLY_DIR
        if not replies_dir.is_dir():
            return ""
        answers: list[tuple[int, str]] = []
        for path in sorted(replies_dir.iterdir()):
            if path.suffix != ".md" or not path.stem.isdigit():
                continue
            try:
                text = read_artifact_text(
                    artifact_dir(session_id), Path(REPLY_DIR) / path.name, limit=settings.artifact_max_bytes
                ).strip()
            except OSError as exc:
                await db.record_reply_attempt(session_id, delivered=False)
                logger.warning(
                    "could not read the answer to comment %s of session %s (will retry): %s",
                    path.stem,
                    session_id,
                    exc,
                )
                return None
            if text:
                answers.append((int(path.stem), text))
        combined = [f"**Answer to review comment {comment_id}:**\n\n{text}" for comment_id, text in sorted(answers)]
        return "\n\n".join(combined)

    async def _no_answer(self, session_id: int, session: dict[str, Any]) -> None:
        """What a session that wrote nothing still owes the request.

        A session that wrote nothing has nothing to say, and a thread is
        the wrong place to say so: "the session failed, run it again from
        the page" is the runner talking about itself in front of people who
        asked about their pull request. What that means is that the request
        was not dealt with — so it is dealt with again, quietly, and the
        thread hears from the attempt that has something to report.
        """
        if str((session or {}).get("status") or "") != SessionStatus.SUCCEEDED.value:
            # A failed session was already taken up again by its settlement;
            # doing it here too would spend two of the three attempts on one
            # failure.
            logger.info("session %s failed and left no answer; the settlement has it", session_id)
            await db.abandon_reply(session_id, attempts=_MAX_REPLY_ATTEMPTS)
            return
        logger.info("session %s left no answer; taking the work up again instead of saying so", session_id)
        if session.get("trigger_kind") == "review-request" and conventions.REVIEW_OUTPUT not in session.get("task", ""):
            # A queued task can still contain the old instructions to publish a summary.
            replacement = await self.take_up_again(
                session,
                note=f"This review format overrides any request for a summary.\n\n{conventions.REVIEW_OUTPUT}",
            )
        else:
            replacement = await self.take_up_again(session)
        if replacement is None and await self._may_try_again(session or {}):
            # The replacement could not be created — a database that blinked,
            # not a decision. Left owing an answer, so the next sweep tries
            # again: abandoning it first is how a request disappears between
            # two failures.
            logger.info("session %s could not be taken up again yet; leaving it owing an answer", session_id)
            return
        await db.abandon_reply(session_id, attempts=_MAX_REPLY_ATTEMPTS)

    @staticmethod
    def _truncate_reply(body: str) -> str:
        """One answer, to a size GitHub will accept.

        GitHub refuses a comment above its length limit outright, and an
        answer nobody receives is worse than a shortened one on a thread
        where somebody is waiting.
        """
        if len(body) > _MAX_REPLY_CHARS:
            logger.info("an answer was truncated to fit a GitHub comment")
            return body[:_MAX_REPLY_CHARS].rstrip() + "\n\n_[answer truncated]_"
        return body

    @staticmethod
    def _reply_chunks(body: str) -> list[str]:
        """An answer split into sizes GitHub will accept, in order.

        GitHub refuses a comment above its length limit outright, so an
        answer that long is not shortened but said across the comments it
        needs, each within the limit and nothing of it dropped. A chunk
        breaks at a line end where it can, the line end staying with the
        chunk that ends there, and no character is consumed at the
        boundary: the chunks concatenated are the answer, exactly. A run
        longer than the limit is cut where it is anyway.
        """
        chunks: list[str] = []
        while len(body) > _MAX_REPLY_CHARS:
            cut = body.rfind("\n", 0, _MAX_REPLY_CHARS)
            if cut <= 0:
                chunks.append(body[:_MAX_REPLY_CHARS])
                body = body[_MAX_REPLY_CHARS:]
            else:
                chunks.append(body[: cut + 1])
                body = body[cut + 1 :]
        if body:
            chunks.append(body)
        return chunks

    async def _post_review_reply(self, session_id: int, session: dict[str, Any], target: str) -> None:
        """Deliver the answer to a changes-requested review, thread by thread.

        Each inline comment gets its answer in its own thread, the threads
        are resolved once they have their answer, and the reviewer is asked
        to look at the pull request again — the "changes requested" state
        stands until they do. What already reached GitHub is recorded as it
        goes, so an attempt that dies halfway resumes instead of answering
        a thread twice.
        """
        reference = re.fullmatch(
            r"pr-(\d+)-review-(\d+)", repository_context.local_ref(str(session.get("trigger_ref") or ""))
        )
        ask = re.fullmatch(r"issue:(\d+)", target)
        if reference is None or ask is None or reference.group(1) != ask.group(1):
            # A review session whose row does not name the review it
            # answered: there are no threads to find, so the answer goes
            # where a single answer always went.
            logger.info("session %s answers a review its row does not name; posting its summary only", session_id)
            await self._post_single_reply(session_id, session, target)
            return
        number = int(ask.group(1))
        review_id = int(reference.group(2))

        try:
            review = await github.review(number, review_id)
        except github.GitHubError as exc:
            if exc.status == 404:
                # The review is gone — deleted by its author or a
                # moderator. Its threads are gone with it, so whatever
                # answer exists — the summary, the per-comment answers, or
                # both — goes where an answer always went.
                logger.info("the review session %s answered no longer exists; posting its answer as one", session_id)
                await self._post_single_reply(session_id, session, target)
                return
            raise
        reviewer = str((review.get("user") or {}).get("login") or "")
        comments = await github.review_comments(number, review_id)
        valid = {c["id"] for c in comments if isinstance(c, dict) and isinstance(c.get("id"), int)}

        state_path = state_dir(session_id) / _REVIEW_REPLY_STATE_FILE
        state = self._read_review_reply_state(state_path)

        # One answer per inline comment, named after the comment it answers.
        per_comment: dict[int, str] = {}
        replies_dir = artifact_dir(session_id) / REPLY_DIR
        if replies_dir.is_dir():
            for path in sorted(replies_dir.iterdir()):
                if path.suffix != ".md" or not path.stem.isdigit():
                    continue
                comment_id = int(path.stem)
                if comment_id not in valid or comment_id in state["replied"]:
                    continue
                try:
                    body = read_artifact_text(
                        artifact_dir(session_id), Path(REPLY_DIR) / path.name, limit=settings.artifact_max_bytes
                    ).strip()
                except OSError as exc:
                    # Unreadable is not absent: the next pass may read it.
                    await db.record_reply_attempt(session_id, delivered=False)
                    logger.warning(
                        "could not read the answer to comment %s of session %s (will retry): %s",
                        comment_id,
                        session_id,
                        exc,
                    )
                    return
                if body:
                    per_comment[comment_id] = body

        summary = await self._read_answer(session_id)
        if summary is None:
            return
        # "Nothing was written" means nothing new *and* nothing delivered in
        # an earlier pass: a retry that resumes after every per-comment
        # answer is in its thread is not an answerless session, whatever
        # happens to the summary file.
        if not per_comment and not summary and not state["summary_posted"] and not state["replied"]:
            await self._no_answer(session_id, session)
            return
        # The review asked more than was answered. Delivering what exists
        # would re-request the reviewer for a review that is not done, so
        # the session is taken up again and the missing comments get their
        # turn. A comment with an empty body is not counted: the task never
        # shows the agent such a comment, and expecting its reply would make
        # the delivery incomplete forever.
        actionable = {
            c["id"]
            for c in comments
            if isinstance(c, dict) and isinstance(c.get("id"), int) and str(c.get("body") or "").strip()
        }
        if actionable - (set(state["replied"]) | set(per_comment)):
            await self._no_answer(session_id, session)
            return

        # One map for the whole delivery: every answer's look-up and the
        # resolution sweep below ask it, and rebuilding its pages for each
        # of them would turn a review with many answers into quadratic
        # GitHub work.
        threads = await github.review_thread_map(number) if per_comment or state["replied"] else None

        for comment_id in sorted(per_comment):
            marker = _reply_marker(session_id, comment_id)
            # The reply may already be in its thread: a previous pass posted
            # it and lost the confirmation on the way back, and the state
            # never learned of it. The marker in the thread is the answer
            # to whether posting again would be a duplicate.
            if await github.review_reply_is_in_thread(number, comment_id, marker, threads):
                state["replied"].append(comment_id)
                self._write_review_reply_state(state_path, state)
                await db.add_event(
                    session_id, EventKind.PULL_REQUEST, {"reply": True, "comment": comment_id, "found": True}
                )
                logger.info("session %s found its answer to comment %s already in the thread", session_id, comment_id)
                continue
            body = self._truncate_reply(per_comment[comment_id]) + "\n\n" + marker
            url = await github.reply_to_review_comment(number, comment_id, body, footer=_footer(session_id, session))
            state["replied"].append(comment_id)
            self._write_review_reply_state(state_path, state)
            await db.add_event(session_id, EventKind.PULL_REQUEST, {"url": url, "reply": True, "comment": comment_id})
            logger.info("session %s answered comment %s on pull request %s", session_id, comment_id, number)

        if state["replied"]:
            await self._resolve_answered_threads(session_id, number, state, state_path, threads)

        if summary and not state["summary_posted"]:
            marker = _summary_marker(session_id)
            # The summary's POST is not idempotent: a confirmation lost on
            # the way back leaves it posted without the state knowing, and
            # the mark on the pull request is the answer to whether
            # posting again would say it twice.
            if await github.issue_comment_contains(number, marker):
                state["summary_posted"] = True
                self._write_review_reply_state(state_path, state)
                logger.info("session %s found its summary already on pull request %s", session_id, number)
            else:
                url = await github.post_issue_comment(
                    number, self._truncate_reply(summary) + "\n\n" + marker, footer=_footer(session_id, session)
                )
                state["summary_posted"] = True
                self._write_review_reply_state(state_path, state)
                await db.add_event(session_id, EventKind.PULL_REQUEST, {"url": url, "reply": True})
                logger.info("session %s posted its summary on pull request %s", session_id, number)

        if (
            not state["review_rerequested"]
            and reviewer
            and str(session.get("status") or "") == SessionStatus.SUCCEEDED.value
        ):
            # The answers are in the threads and the checks have had their
            # turn: the pull request goes back in front of the reviewer.
            await github.request_pull_review(number, [reviewer])
            state["review_rerequested"] = True
            self._write_review_reply_state(state_path, state)
            await db.add_event(session_id, EventKind.PULL_REQUEST, {"review_rerequested": reviewer})
            logger.info("session %s asked %s to review pull request %s again", session_id, reviewer, number)

        await db.record_reply_attempt(session_id, delivered=True)
        logger.info("session %s answered its review on pull request %s", session_id, number)

    async def _resolve_answered_threads(
        self,
        session_id: int,
        number: int,
        state: dict[str, Any],
        state_path: Path,
        threads: dict[int, dict[str, Any]],
    ) -> None:
        """Resolve the threads whose answers just went out.

        ``threads`` is the map the delivery built once for every answer's
        look-up; its ``resolved`` flags are a snapshot of that moment, and
        a thread that changed state meanwhile is handled as the snapshot
        says — the sweep must not re-read GitHub to second-guess it.

        A thread a person already resolved stays as they left it, and a
        comment that is a reply inside somebody else's thread has no thread
        of its own to resolve — it is not in the map, and its thread is
        somebody else's to close. A refusal that will not change on a retry
        (the thread is gone, or the token may never act on it) is recorded
        and left open: the re-requested review must not wait on it. Any
        other failure — a rate limit, a server error, an HTTP failure — is
        handed back, and the sweep is tried again with the whole delivery.
        """
        handled = set(state["resolved_threads"])
        for comment_id in state["replied"]:
            info = threads.get(comment_id) or {}
            thread_id = str(info.get("thread") or "")
            if not thread_id or thread_id in handled:
                continue
            if info.get("resolved"):
                state["resolved_threads"].append(thread_id)
                # Every comment of the thread maps to its id: the one
                # already handled here must not be handled again by the
                # next comment of the same thread.
                handled.add(thread_id)
                self._write_review_reply_state(state_path, state)
                continue
            try:
                await github.resolve_review_threads([thread_id])
            except github.GitHubError as exc:
                # Only a refusal the retry could not fix is swallowed:
                # every other error type — or an unknown one — means the
                # sweep fails and is tried again.
                if exc.status is not None or exc.graphql_type not in _PERMANENT_RESOLUTION_ERRORS:
                    raise
                logger.warning(
                    "could not resolve the thread of comment %s (left open for a person): %s", comment_id, exc
                )
            state["resolved_threads"].append(thread_id)
            # The mutation went out (or the refusal was recorded) for
            # this thread: the next comment that maps to it is a
            # duplicate, not a second resolution.
            handled.add(thread_id)
            self._write_review_reply_state(state_path, state)
            logger.info("session %s resolved the thread of comment %s", session_id, comment_id)

    @staticmethod
    def _read_review_reply_state(path: Path) -> dict[str, Any]:
        """The delivery state of a review reply, empty when it has none yet.

        Corrupt or absent means "nothing delivered" — the same as a session
        that has not started delivering. The alternative, refusing to
        deliver because of a state file that will not parse, would lose an
        answer over its own bookkeeping.
        """
        empty = {"replied": [], "resolved_threads": [], "summary_posted": False, "review_rerequested": False}
        try:
            raw = json.loads(path.read_text())
        except (OSError, ValueError):
            return empty
        if not isinstance(raw, dict):
            return empty
        return {
            "replied": [c for c in raw.get("replied", []) if isinstance(c, int)],
            "resolved_threads": [t for t in raw.get("resolved_threads", []) if isinstance(t, str)],
            "summary_posted": bool(raw.get("summary_posted")),
            "review_rerequested": bool(raw.get("review_rerequested")),
        }

    @staticmethod
    def _write_review_reply_state(path: Path, state: dict[str, Any]) -> None:
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_text(json.dumps(state))

    @staticmethod
    async def _send_reply(target: str, body: str, *, footer: str) -> str:
        """Post one answer where its question was asked.

        ``target`` is what the trigger recorded: ``issue:<n>`` for a thread,
        or ``review_comment:<n>:<id>`` to answer inside an inline review
        thread — where the question was asked, and where its author is
        looking.
        """
        kind, _, rest = target.partition(":")
        if kind == "issue":
            return await github.post_issue_comment(int(rest), body, footer=footer)
        if kind == "review_comment":
            number, _, comment_id = rest.partition(":")
            return await github.reply_to_review_comment(int(number), int(comment_id), body, footer=footer)
        raise ValueError(f"unknown reply target '{target}'")

    def _read_result(self, session_id: int) -> dict[str, Any]:
        """Read the result file the container writes before it exits.

        Missing or malformed output is not an error in itself: a session killed
        for taking too long never gets to write one, and the exit code already
        tells us what happened.
        """
        try:
            result = json.loads(
                read_artifact_text(artifact_dir(session_id), "result.json", limit=settings.artifact_max_bytes)
            )
            if not isinstance(result, dict):
                raise ValueError("result must be a JSON object")
            return result
        except FileNotFoundError:
            return {}
        except Exception as exc:
            logger.warning("unreadable result file for session %s: %s", session_id, exc)
        return {}

    async def _capture_screenshots(self, session_id: int) -> None:
        """Capture the Dev instance already running; never deploy session changes."""
        session = await db.get_session(session_id)
        if not session or session.get("no_push") or session.get("repo_slug"):
            return
        paths = session.get("screenshot_paths") or []
        if not paths:
            return
        if session.get("deploy_to_dev"):
            # Older rows requested screenshots of a specific deploy. Showing
            # the current shared version instead would mislabel their result.
            await db.add_event(
                session_id,
                EventKind.SCREENSHOT,
                {"status": "skipped", "reason": "The requested automatic Dev deployment is no longer supported."},
            )
            return

        for name in await self._take_screenshots(session_id, paths):
            await db.add_event(session_id, EventKind.SCREENSHOT, {"name": name})

    async def _hold_memory(self, memory_mb: int, *, timeout_s: float = 600, poll_s: float = 10) -> object | None:
        """Reserve memory for a container that runs after its session settled.

        Taken under the admission lock, so a session admitted at the same
        moment counts it. Waits while the budget is full and gives up after
        ``timeout_s``.
        """
        loop = asyncio.get_running_loop()
        deadline = loop.time() + timeout_s
        while True:
            async with self._admission_lock:
                budget = memory_budget.current()
                if budget is None or not budget.admission_block(
                    reserved_mb=await reserved_memory_mb(), session_mb=memory_mb
                ):
                    return _hold(memory_mb)
            if loop.time() >= deadline:
                return None
            await asyncio.sleep(poll_s)

    async def _take_screenshots(self, session_id: int, paths: list[str]) -> list[str]:
        """Render each requested page in its own one-shot container.

        One container per page keeps a single slow or hung page from burning
        the budget of the ones after it, and each container is removed as
        soon as it is done.
        """
        base = settings.dev_base_url.rstrip("/")
        directory = artifact_dir(session_id) / "screenshots"
        directory.mkdir(parents=True, exist_ok=True)
        _give_to_session_user(directory)
        artifact_host_path = str(
            Path(await docker_engine.volume_mountpoint(settings.artifact_volume)) / str(session_id)
        )

        memory = await _session_memory_mb(session_id) or settings.session_memory_mb
        taken: list[str] = []
        for index, path in enumerate(paths[:10]):
            name = f"{index:02d}-{re.sub(r'[^a-zA-Z0-9]+', '-', path).strip('-') or 'page'}.png"
            token = await self._hold_memory(memory)
            if token is None:
                await db.add_event(
                    session_id,
                    EventKind.SCREENSHOT,
                    {"status": "skipped", "reason": "the memory budget had no room for the screenshot container"},
                )
                break
            container_id: str | None = None
            try:
                container_id = await docker_engine.create_screenshot_container(
                    name=f"logos-agent-screenshot-{session_id}-{index}",
                    image=settings.workspace_image,
                    url=f"{base}{path}",
                    output_path=f"/artifacts/screenshots/{name}",
                    artifact_host_path=artifact_host_path,
                    session_id=session_id,
                    memory_mb=memory,
                )
                await docker_engine.start_container(container_id)
                exit_code = await docker_engine.wait_container(container_id, timeout_s=180)
                if exit_code == 0:
                    taken.append(name)
                else:
                    logger.warning("screenshot of %s%s failed (exit %s)", base, path, exit_code)
            except Exception as exc:
                logger.warning("screenshot of %s%s failed: %s", base, path, exc)
            finally:
                await _remove_held_container(token, container_id)
        return taken

    async def _cleanup_container(self, session_id: int) -> str | None:
        session = await db.get_session(session_id)
        container_id = (session or {}).get("container_id")
        if container_id:
            try:
                await docker_engine.remove_container(container_id)
                return container_id
            except Exception:
                # Another actor (usually the cancel this cleanup races) may
                # already have removed it.
                logger.debug("could not remove the container of session %s", session_id)
        return None

    async def _relinquish_container(self, container_id: str, memory_mb: int) -> None:
        """Give a container back that a lost transition no longer owns.

        Called when restart reconciliation loses a recovered session's
        state transition — most often to a cancel that landed in the
        restart window and, seeing no container id in the row yet, could
        not stop it itself. The id Docker told us about is all we have, so
        the stop-and-remove happens here: a credential-bearing agent must
        not outlive the row that manages it.
        """
        token = _hold(memory_mb)
        try:
            await docker_engine.stop_container(container_id)
        except Exception:
            logger.debug("could not stop relinquished container %s before removal", container_id)
        finally:
            await _remove_held_container(token, container_id)

    # --- operator actions -------------------------------------------------

    async def cancel(self, session_id: int) -> bool:
        while session := await db.get_session(session_id):
            status = SessionStatus(session["status"])
            if status in TERMINAL_STATUSES:
                return False
            # The claim writes starting and memory_mb together. Compare the status
            # under the row lock so a concurrent claim forces a fresh reservation.
            token = _hold(_memory_of(session)) if status != SessionStatus.QUEUED else None
            container_id = session.get("container_id")
            helper = None
            launch = None
            try:
                moved = await db.transition_session(
                    session_id, SessionStatus.CANCELLED, expected_status=status, finished_at=datetime.now(timezone.utc)
                )
                if not moved:
                    _release(token)
                    token = None
                    continue

                # Mark the launch and capture its current helper before yielding.
                launch = self._launches.get(session_id)
                if launch is not None:
                    launch.cancelled = True
                helper = self._helpers.pop(session_id, None)
                try:
                    await db.add_event(session_id, EventKind.STATUS, {"status": "cancelled"})
                finally:
                    await self._stop_cancelled_session(session_id, container_id, helper, launch)
                return True
            finally:
                _release_in_background(token, container_id, helper, launch)
        return False

    async def _stop_cancelled_session(
        self, session_id: int, container_id: str | None, helper: _Helper | None, launch: _Launch | None
    ) -> None:
        # The credential-bearing helper first: a finalizer mid-push would
        # otherwise keep committing, pushing, or opening a pull request after
        # the API has already reported the session cancelled. It is tracked
        # per session rather than read from the supervisor because restart
        # reconciliation finalizes without one.
        if helper is not None:
            helper_id = await helper.started_container()
            if helper_id:
                try:
                    await docker_engine.stop_container(helper_id, timeout_s=5)
                except Exception:
                    logger.warning("could not stop the helper of cancelled session %s", session_id)
                try:
                    await docker_engine.remove_container(helper_id)
                except Exception:
                    logger.warning("could not remove the helper of cancelled session %s", session_id)
        if launch is not None:
            # The helper (if any) has been stopped, so the launch reaches its
            # next boundary promptly. Waiting for it is what makes the
            # cancellation true rather than merely reported: when this
            # returns, no phase of the launch is still on its way to starting
            # something for this session. The wait is bounded so a wedged
            # Docker call cannot hang the API — the flag is checked at every
            # boundary regardless, so a launch that outlives the wait still
            # starts nothing and gives back what it created.
            try:
                await asyncio.wait_for(launch.settled.wait(), timeout=_CANCEL_LAUNCH_WAIT_S)
            except asyncio.TimeoutError:
                logger.error(
                    "launch of cancelled session %s did not settle within %ss; " "it will stop at its next boundary",
                    session_id,
                    _CANCEL_LAUNCH_WAIT_S,
                )
            finally:
                # The row is terminal, so no launch can legitimately follow:
                # the record has done its work either way.
                self._launches.pop(session_id, None)
        task = self._supervisors.pop(session_id, None)
        # A supervisor that detected cancel_requested calls cancel() itself;
        # cancelling that same task would raise CancelledError before
        # remove_container below, leaving the stopped container on the volume.
        if task is not None and task is not asyncio.current_task():
            task.cancel()
        if container_id:
            try:
                # Unpause first: a paused container cannot process the stop
                # signal, and Docker would otherwise wait out the full grace
                # period.
                await docker_engine.unpause_container(container_id)
                await docker_engine.stop_container(container_id, timeout_s=5)
            except Exception:
                logger.warning("could not stop the container of cancelled session %s", session_id)
            try:
                # A supervisor settling the same exit may remove it first.
                await docker_engine.remove_container(container_id)
            except Exception:
                logger.warning("could not remove the container of cancelled session %s", session_id)

        await self._collect_activity(session_id)


manager = SessionManager()
