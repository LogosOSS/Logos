"""Configuration for the agent runner.

Every knob is an environment variable so the service is configured the same way
as the rest of the stack (docker-compose passes them through). Defaults are the
values that are safe on a developer machine; production overrides them in
`.env`.
"""

from __future__ import annotations

import logging
import os
from dataclasses import dataclass, field
from urllib.parse import quote


def _int(name: str, default: int) -> int:
    raw = os.getenv(name, "")
    try:
        return int(raw) if raw else default
    except ValueError:
        return default


def _analysis_refresh_days() -> int:
    default = 30
    days = _int("LOGOS_AGENT_ANALYSIS_REFRESH_DAYS", default)
    return days if 1 <= days <= 36500 else default


def _optional_int(name: str) -> int | None:
    raw = os.getenv(name, "").strip()
    try:
        return int(raw) if raw else None
    except ValueError:
        return None


def _float(name: str, default: float) -> float:
    raw = os.getenv(name, "")
    try:
        return float(raw) if raw else default
    except ValueError:
        return default


def _bool(name: str, default: bool) -> bool:
    raw = os.getenv(name, "").strip().lower()
    if not raw:
        return default
    return raw in ("1", "true", "yes", "on")


def _csv(name: str, default: tuple[str, ...]) -> tuple[str, ...]:
    raw = os.getenv(name, "").strip()
    if not raw:
        return default
    return tuple(part.strip() for part in raw.split(",") if part.strip())


SEVERITY_NAMES = ("UNKNOWN", "LOW", "MEDIUM", "HIGH", "CRITICAL")


def _severities(name: str, default: tuple[str, ...]) -> tuple[str, ...]:
    """Upper-cased known severity names of a comma-separated setting; unknown names are logged and dropped."""
    values = tuple(s.upper() for s in _csv(name, default))
    unknown = [s for s in values if s not in SEVERITY_NAMES]
    if unknown:
        logging.getLogger(__name__).warning(
            "%s: ignoring unknown severities %s (known: %s)", name, ", ".join(unknown), ", ".join(SEVERITY_NAMES)
        )
    return tuple(s for s in values if s in SEVERITY_NAMES)


# The file a session writes an answer into, relative to its artefact
# directory. Shared contract: the task text tells the agent to write it, the
# runner reads it and posts what it finds. It lives here rather than in
# either of those modules so neither has to import the other.
REPLY_FILE = "reply.md"

# The directory a session answers a review's inline comments in: one file
# per comment, named after the comment's id, so the runner can post each
# answer into the thread it belongs to rather than one big comment that
# answers every thread somewhere none of them was asked.
REPLY_DIR = "replies"

# The inline comments of a review the agent was asked for: a JSON list of
# ``{"path", "line", "body"}`` objects, ``line`` being a line of the new
# file inside the diff. The runner posts them with the verdict in
# ``REPLY_FILE`` as one pull-request review, so each remark sits on the code
# it is about.
REVIEW_COMMENTS_FILE = "review-comments.json"
REVIEW_FINDING_CHARS = 500

# The commit a requested review read, relative to the session's state
# directory: recorded by the runner right after the trusted checkout, before
# the agent runs, and sent as the review's ``commit_id`` so its line numbers
# are read against that commit even when the pull request moved on since.
REVIEWED_SHA_FILE = "reviewed-sha"

# The file the runner appends to whenever it freezes a session, relative to
# the session's state directory — not the artefact directory: the state
# directory is the runner's own, mounted into the session read-only, so the
# session can read the mark but not add to it. The other half of the same
# contract, in the other direction: the runner is the one that cuts a
# session off the model, and this is how it says so to the session that has
# to survive it. Read by the session on the way out of an invocation, never
# by the agent.
INTERRUPTION_FILE = "interruptions"
# The one line the agent writes about what it changed. The runner commits
# with it, because the agent is the only one that knows what the change is —
# and because a commit subject derived from the task reads like the task.
COMMIT_FILE = "commit.txt"
# Issues the agent asks its pull request to close, one number per line. The
# runner keeps only open issues assigned to the agent account.
CLOSES_FILE = "closes.txt"


@dataclass(frozen=True)
class Settings:
    security_enabled: bool = _bool("LOGOS_AGENT_SECURITY_ENABLED", True)
    security_feeds_enabled: bool = _bool("LOGOS_AGENT_SECURITY_FEEDS_ENABLED", True)

    # --- database ---------------------------------------------------------
    db_host: str = os.getenv("DB_HOST", "logos-db")
    db_port: int = _int("DB_PORT", 5432)
    db_name: str = os.getenv("DB_NAME", "logosdb")
    db_user: str = os.getenv("DB_USER", "postgres")
    db_password: str = os.getenv("DB_PASSWORD", "")

    # --- identity ---------------------------------------------------------
    keycloak_jwks_uri: str = os.getenv("KEYCLOAK_JWKS_URI", "")
    keycloak_issuer_uri: str = os.getenv("KEYCLOAK_ISSUER_URI", "")
    keycloak_audience: str = os.getenv("KEYCLOAK_AUDIENCE", "") or os.getenv("KEYCLOAK_CLIENT_ID", "logos")
    required_role: str = "logos_admin"
    # Set to skip token verification. Only ever for local development; the
    # service refuses to start with this on unless LOGOS_AGENT_DEV_MODE is set.
    auth_disabled: bool = _bool("LOGOS_AGENT_AUTH_DISABLED", False)
    dev_mode: bool = _bool("LOGOS_AGENT_DEV_MODE", False)

    # The team whose API keys may submit fleet-security data (host inventory,
    # findings, model ratings). Unset refuses every key; operators still pass.
    security_ingest_team_id: int | None = _optional_int("LOGOS_AGENT_SECURITY_INGEST_TEAM_ID")
    # Severities the model rates in the fleet view, in addition to CRITICAL and known-exploited
    # advisories, which are always rated.
    fleet_assess_severities: tuple[str, ...] = _severities("LOGOS_AGENT_FLEET_ASSESS_SEVERITIES", ("CRITICAL", "HIGH"))
    fleet_max_active: int = _int("LOGOS_AGENT_FLEET_MAX_ACTIVE", 2)

    # --- the platform this runner serves ---------------------------------
    # This service (on the stack's internal network) reads capacity and
    # dispatches deploys from here.
    orchestrator_url: str = os.getenv("LOGOS_ORCHESTRATOR_URL", "http://logos-orchestrator:8080")
    # Where a *session container* sends its model traffic. Sessions live on
    # the session network, which must not reach the orchestrator itself (that
    # would hand a bypassPermissions agent the whole internal API), so they
    # are pointed at a gateway that forwards only the /v1 model surface and
    # injects the model credential — the container sends none of its own.
    # The default is the compose service name of that gateway.
    session_model_url: str = os.getenv("LOGOS_AGENT_SESSION_MODEL_URL", "http://logos-agent-gateway")
    # The allowlisting HTTPS proxy on the session network (app/egress_proxy).
    # Sessions of a linked repository reach the hosts an administrator
    # allowed for it through this address; empty turns the route off.
    egress_proxy_url: str = os.getenv("LOGOS_AGENT_EGRESS_PROXY_URL", "http://logos-agent-egress-proxy:3128")
    # Shared orchestrator internal secret. Capacity reads present it instead
    # of a Logos key: the scheduler_state payload carries cluster internals
    # (queue depth, lane state) that a user key must not be able to read.
    internal_secret: str = os.getenv("LOGOS_INTERNAL_SECRET", "")
    # Which model drives a session that does not name one. Optional: when it
    # is unset and the key reaches exactly one locally served model, that one
    # is the default — a single-model deployment then needs no model
    # configuration at all. With several reachable, the session names one
    # (the UI lists them) or the runner says which are available.
    default_model: str = os.getenv("LOGOS_AGENT_DEFAULT_MODEL", "")

    # --- container execution ---------------------------------------------
    docker_socket: str = os.getenv("LOGOS_AGENT_DOCKER_SOCKET", "/var/run/docker.sock")
    # Compose passes ${REGISTRY}/logos-agent-workspace:${IMAGE_TAG}; the
    # fallback matches the compose default, the public GHCR mirror, so a
    # runner started outside compose reaches the same image.
    workspace_image: str = os.getenv(
        "LOGOS_AGENT_WORKSPACE_IMAGE",
        "ghcr.io/logososs/logos-agent-workspace:latest",
    )
    # The network the untrusted agent phase is attached to. It is an
    # *internal* bridge: no external egress at all, so the only reachable
    # peer is the credential-injecting model gateway on the same network.
    session_network: str = os.getenv("LOGOS_AGENT_SESSION_NETWORK", "logos-agent-net")
    remote_inference_network: str = os.getenv("LOGOS_AGENT_REMOTE_NETWORK", "logos-agent-remote-net")
    # The network the trusted helper containers run on — checkout
    # preparation, post-agent commit/push, screenshots. Unlike the session
    # network it may reach the outside (GitHub, the dev environment); the
    # agent itself never runs there.
    session_egress_network: str = os.getenv("LOGOS_AGENT_SESSION_EGRESS_NETWORK", "logos-agent-egress-net")
    session_memory_mb: int = _int("LOGOS_AGENT_SESSION_MEMORY_MB", 4096)
    # The memory all sessions together may claim (see app/memory_budget.py).
    # Zero derives it as host_memory_share of the Docker host's memory. The
    # parallel ceiling never exceeds this budget divided by session_memory_mb.
    memory_budget_mb: int = _int("LOGOS_AGENT_MEMORY_BUDGET_MB", 0)
    host_memory_share: float = _float("LOGOS_AGENT_HOST_MEMORY_SHARE", 0.5)
    session_cpus: float = _float("LOGOS_AGENT_SESSION_CPUS", 2.0)
    session_pids_limit: int = _int("LOGOS_AGENT_SESSION_PIDS_LIMIT", 512)
    # The unprivileged user the session image runs as. The runner creates the
    # per-session artefact directory on the host as root, so it must hand it
    # over to this UID or the session cannot write its own output.
    session_uid: int = _int("LOGOS_AGENT_SESSION_UID", 10001)
    # Whose word the agent acts on. A session pushes branches and answers on
    # behalf of this repository, so what may direct it is a decision about
    # people, not about permissions that happen to be attached to a fork or
    # a triage role. Named teams in the repository's own organisation; the
    # runner falls back to "may write to this repository" when it cannot ask
    # (a token without `read:org`), which is the older, coarser rule.
    trusted_teams: tuple[str, ...] = tuple(
        team.strip()
        for team in os.getenv("LOGOS_AGENT_TRUSTED_TEAMS", "logos-developers,logos-maintainers").split(",")
        if team.strip()
    )
    # The review apps this repository runs on its own pull requests. What
    # they wrote travels with a task somebody trusted has already directed
    # — without that, a handover dropped the review itself. On a pull
    # request this runner already owns they may also direct: a
    # CHANGES_REQUESTED or @mention from one of them is the ordinary next
    # step after the agent opened the work, not a stranger injecting
    # direction. Strangers still cannot.
    #
    # Named accounts rather than "any bot": this is a list of apps this
    # repository chose, and it is emptied by setting the variable to
    # nothing.
    review_bots: tuple[str, ...] = tuple(
        name.strip().lower()
        for name in os.getenv("LOGOS_AGENT_REVIEW_BOTS", "coderabbitai[bot],Claudia-Anthropica").split(",")
        if name.strip()
    )
    # Who is asked to review a pull request this runner just opened. Separate
    # from ``review_bots``: that list is who may *direct* the agent on its
    # own work; this one is who GitHub is asked to review it. Default is
    # Claudia alone — CodeRabbit reviews via its own app installation and
    # does not need a review request.
    pr_reviewers: tuple[str, ...] = tuple(
        name.strip() for name in os.getenv("LOGOS_AGENT_PR_REVIEWERS", "Claudia-Anthropica").split(",") if name.strip()
    )
    # Team review requests that mean this account. GitHub lists teams and
    # people separately on a pull request; asking ``logos-maintainers`` does
    # not put ``LogosOSSAgent`` in ``requested_reviewers``, so the runner
    # never saw the request until this list existed.
    review_teams: tuple[str, ...] = tuple(
        slug.strip().lower()
        for slug in os.getenv("LOGOS_AGENT_REVIEW_TEAMS", "logos-maintainers,logos-developers").split(",")
        if slug.strip()
    )
    # Wall-clock ceiling for one session, or 0 for none — which is the
    # default. A clock is the wrong thing to stop an agent with: a session
    # that has read the repository for two hours and is halfway through a
    # change is not stuck, and killing it throws away everything it has done
    # without committing any of it. What this runner actually protects is
    # capacity, and that is protected by the things that measure capacity —
    # the pause and the parallel ceiling — neither of which
    # care how long a session has been at it. A session that really is stuck
    # is a thing a person can see on the page and cancel.
    session_timeout_s: int = _int("LOGOS_AGENT_SESSION_TIMEOUT_S", 0)
    # One helper container (checkout preparation, finalization) must not
    # outlive the session budget either: these are git and GitHub
    # round-trips, not agent work, and a stuck helper would pin its session
    # in 'starting' forever.
    helper_timeout_s: int = _int("LOGOS_AGENT_HELPER_TIMEOUT_S", 600)

    # --- concurrency and capacity ----------------------------------------
    # Hard ceiling regardless of how idle the platform looks. Ten is what the
    # platform is expected to carry when it is otherwise idle; the capacity
    # observations below decide how many of them actually run at any moment,
    # and each still needs a free workspace of its own.
    max_parallel_sessions: int = _int("LOGOS_AGENT_MAX_PARALLEL_SESSIONS", 10)
    # How many live workspaces the trigger poller may leave so assigned work
    # can wait its turn. Execution stays capped at max_parallel_sessions; the
    # extras only hold queued (and paused) sessions so a long pause does not
    # lose comments to the lookback window. Zero means five times the parallel
    # ceiling. Never below max_parallel_sessions.
    max_queue_workspaces: int = _int("LOGOS_AGENT_MAX_QUEUE_WORKSPACES", 0)
    # Legacy payloads without engine observations use these ratio thresholds.
    start_below_load: float = _float("LOGOS_AGENT_START_BELOW_LOAD", 0.60)
    # Must exceed start_below_load to keep the legacy fallback stable.
    pause_above_load: float = _float("LOGOS_AGENT_PAUSE_ABOVE_LOAD", 0.85)
    scheduler_interval_s: float = _float("LOGOS_AGENT_SCHEDULER_INTERVAL_S", 2.0)
    capacity_timeout_s: float = _float("LOGOS_AGENT_CAPACITY_TIMEOUT_S", 1.0)
    capacity_stale_after_s: float = _float("LOGOS_AGENT_CAPACITY_STALE_AFTER_S", 30.0)
    capacity_resume_quiet_s: float = _float("LOGOS_AGENT_CAPACITY_RESUME_QUIET_S", 10.0)

    # --- what a session may do -------------------------------------------
    repo_url: str = os.getenv("LOGOS_AGENT_REPO_URL", "https://github.com/LogosOSS/Logos.git")
    repo_slug: str = os.getenv("LOGOS_AGENT_REPO_SLUG", "LogosOSS/Logos")
    # The GitHub account every token here must belong to. Agent work is
    # supposed to be recognisable and revocable as one identity: one account
    # whose pushes, pull requests, and comments are visibly the platform's
    # own, whose access can be withdrawn in one place, and which owns nothing
    # a human contributor owns. Both tokens are checked against it at
    # startup, and the finalizer checks again inside the container before it
    # pushes — a token belonging to a person would otherwise commit agent
    # work under that person's name.
    github_login: str = os.getenv("LOGOS_AGENT_GITHUB_LOGIN", "LogosOSSAgent")
    # Held by this service only. Needs `workflow` scope to dispatch the dev
    # deploy; it is never passed into a session container.
    github_token: str = os.getenv("LOGOS_AGENT_GITHUB_TOKEN", "")
    # Handed to session containers. Best issued as a second token of the same
    # account without `workflow` scope, so a session cannot dispatch a deploy
    # or edit a workflow file even if it tries. Falling back to the runner's
    # token keeps a one-token deployment working — the runner says so at
    # startup, because that fallback gives up the scope boundary between the
    # two phases.
    session_github_token: str = os.getenv("LOGOS_AGENT_SESSION_GITHUB_TOKEN", "") or os.getenv(
        "LOGOS_AGENT_GITHUB_TOKEN", ""
    )
    dev_base_url: str = os.getenv("LOGOS_AGENT_DEV_BASE_URL", "https://logos-dev.aet.cit.tum.de")

    # The prefix of branches this runner *creates*. Everything in this
    # repository lives under `logos/`, and agent work is a subtree of that,
    # so a glance at a branch name says both what it belongs to and who made
    # it. A branch the runner did not create — a pull request handed to it by
    # a person — keeps its own name: renaming it would abandon the pull
    # request it belongs to.
    branch_prefix: str = os.getenv("LOGOS_AGENT_BRANCH_PREFIX", "logos/agent/")
    protected_branches: tuple[str, ...] = field(
        default_factory=lambda: _csv("LOGOS_AGENT_PROTECTED_BRANCHES", ("main", "develop"))
    )

    # --- reacting to the repository --------------------------------------
    # Whether the runner queues sessions of its own when something happens on
    # GitHub. On by default: starting this service at all is already the
    # deliberate decision (it lives behind a compose profile), and the real
    # consent is per item — an issue or pull request only becomes agent work
    # by carrying the label or being assigned to the agent account. A second,
    # invisible switch on top of those would only be a way to have the
    # feature deployed and quietly not working. It remains configurable as a
    # kill switch: turning it off stops the automation without taking the
    # runner and its UI down with it.
    #
    # Everything else about the feature — poll interval, how far back a
    # restarted runner looks, how many self-queued sessions may be active —
    # is a constant in `triggers.py`, derived where it depends on anything.
    triggers_enabled: bool = _bool("LOGOS_AGENT_TRIGGERS_ENABLED", True)
    # UTC hour of the nightly re-analysis of linked team repositories; -1
    # turns it off. A repository whose branch head is still the commit its
    # latest analysis described is not analysed again.
    analysis_nightly_hour_utc: int = _int("LOGOS_AGENT_ANALYSIS_NIGHTLY_HOUR_UTC", 0)
    analysis_refresh_days: int = field(default_factory=_analysis_refresh_days)

    # --- storage ----------------------------------------------------------
    verification_scratch_volume: str = os.getenv("LOGOS_AGENT_VERIFICATION_SCRATCH_VOLUME", "")
    # Shared-filesystem pressure guard, not a kernel disk quota.
    verification_scratch_max_gib: str = os.getenv("LOGOS_AGENT_VERIFICATION_SCRATCH_MAX_GIB", "20")
    verification_scratch_min_free_gib: str = os.getenv("LOGOS_AGENT_VERIFICATION_SCRATCH_MIN_FREE_GIB", "10")
    # Where session artefacts (logs, screenshots) are kept, on a volume shared
    # with the session containers.
    artifact_root: str = os.getenv("LOGOS_AGENT_ARTIFACT_ROOT", "/var/lib/logos-agent/artifacts")
    artifact_max_bytes: int = _int("LOGOS_AGENT_ARTIFACT_MAX_BYTES", 1024 * 1024)
    # Full-page screenshots are far larger than the text artifacts above.
    screenshot_max_bytes: int = _int("LOGOS_AGENT_SCREENSHOT_MAX_BYTES", 25 * 1024 * 1024)
    artifact_volume: str = os.getenv("LOGOS_AGENT_ARTIFACT_VOLUME", "logos_agent_artifacts")
    # Where the runner keeps per-session state and persistent SSH host keys.
    # Deliberately not on the artefact volume: session containers mount their
    # state read-only, so a mark the runner writes cannot be written back
    # by the agent that reads it.
    state_root: str = os.getenv("LOGOS_AGENT_STATE_ROOT", "/var/lib/logos-agent/state")
    # The volume backing `state_root`. Named like the artefact volume and kept
    # off it for the same reason: the session container mounts it read-only,
    # so a mark the runner writes into it cannot be written back by the agent
    # that reads it. The child's bind source is resolved to this volume's
    # daemon-visible mountpoint, not the runner's in-container path — see the
    # launch in `sessions.py`.
    state_volume: str = os.getenv("LOGOS_AGENT_STATE_VOLUME", "logos_agent_state")

    @property
    def session_token_is_runner_token(self) -> bool:
        """Whether session containers hold the runner's own token.

        True when no separate session token was configured. The token then
        carries `workflow` scope, so the scope boundary between the agent
        phase and the runner is gone and the finalizer enforces the part
        that matters — CI files — by itself.
        """
        return bool(self.session_github_token) and self.session_github_token == self.github_token

    @property
    def database_url(self) -> str:
        return (
            f"postgresql+asyncpg://{quote(self.db_user, safe='')}:{quote(self.db_password, safe='')}"
            f"@{self.db_host}:{self.db_port}/{self.db_name}"
        )


settings = Settings()
