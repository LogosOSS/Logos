# logos-agent — the agent runner

Runs coding agents in isolated containers, on serving capacity Logos is not
otherwise using, and gives that capacity back the moment a user needs it.

A session is one agent run: it gets a working copy, a task, and a Logos key.
It works unattended, and its results stay in Logos or arrive as a pull request
that a person reviews. An operator deploys changes separately. A platform
session can request screenshots of the **Dev** instance already running.

## Why this exists

Logos knows, at every moment, how much of its local serving fleet is in use.
Outside working hours that number is usually small, and the GPUs are idle
anyway. This service spends that idle capacity on the platform's own backlog —
and stops the moment the capacity is wanted for something else.

## How it is arranged

```text
Core VM                                   Dedicated agent VM
UI/API → queue, logs, status  ←── HTTPS ── runner → local Docker socket
Core model gateway           ←── HTTPS ── relay ← isolated workspace
                                            verifier: offline
```

The Go image `logos-agent-core` serves the operator and worker APIs, polls GitHub and schedules repository analyses and defensive security assessments. Its database schema is owned by logos-webservice. The Core mounts historical artifacts and worker identities read-only. Its interactive API reference loads Swagger UI (`swagger-ui-dist` 5.36.0 at `/docs`) and ReDoc (`redoc` 2.5.4 at `/redoc`). The browser verifies the JavaScript and stylesheet against the SHA-384 digests embedded in the Go image.

The worker connects to its environment and polls the queue. The worker engine applies memory, CPU and PID limits. Each workspace runs without root on a read-only root filesystem. Only its model relay and the allowlisting proxy share its internal network. Core stores the assignment and status. The worker retains the checkout, cache, verifier scratch and new artifacts.

The local and cloud model relays run the same Go binary on separate workspace networks. Each relay streams requests to Core over HTTPS using the worker identity. The cloud relay accepts only a session’s authorized `POST /v1/messages` requests.

Set up the two hosts and migrate existing data with the [dedicated agent worker guide](../docs/admin/agent-worker.md).

Agent model traffic goes to the orchestrator like any other caller's, with a
Logos key. It is authenticated, policy-checked, logged, and billed. The
orchestrator queue does not read the key's LOW priority setting: agent requests
are ordered by tier and caller rank like any other request, so agent work is not
held below users by that setting.

## Capacity, concretely

The runner checks `/logosdb/scheduler_state` every **2 seconds**. Capacity
monitoring has its own task, so a slow checkout, launch or maintenance request
cannot delay returning capacity to users. Reply delivery, workspace cleanup,
check watches and retry maintenance keep their separate 15-second cadence.

Fresh `engine_lanes` observations determine capacity. A ready vLLM lane is
saturated when it has at least one request waiting in its engine queue. The
full-context concurrency guarantee (`lane_parallel`) is not a hard request
limit: shorter requests can run beyond it. The scheduler ledger ceiling and KV
utilization alone do not stop or pause agent work. A compatible ready lane with
an empty engine queue can still serve requests when a sibling is saturated.
The orchestrator's dispatch budget remains a burst safeguard; `awaiting_signal`
means wait before adding work and does not pause running sessions.

The reading covers only provider/model deployments the runner's key can reach.
Idle capacity on an inaccessible provider, an unrelated model or a cloud service
does not count. The orchestrator's model-wide user backlog retains priority,
including a backlog for a currently unloaded or unavailable deployment. Missing,
stale, offline or cordoned observations cannot contribute available slots.

The Agents capacity display shows a **dynamic observation window**, not a
physical maximum: observed running or accepted requests plus the dispatch steps
currently available. Accepted requests remain visible while the engine sample
catches up. The count may grow or shrink as context lengths and traffic change.
No fixed maximum can be inferred from an empty engine queue.

**Minus its own share, where that is the right question.** The orchestrator
reports how busy a model is, and *who* is keeping it busy: how many of the
model's in-flight requests each caller key is making. A session may start
subagents, so one session can hold several of a model's slots at once —
every session's traffic, subagents included, goes through this runner's one
key, and the per-key figure for it is the runner's true share. That is what
comes off the figures. Against an orchestrator that does not report the
split, the runner falls back to an estimate: a running session has at most
one request outstanding, per model, and that many come off.

Whether to *hand capacity back* is a question about other people, so it is
decided on that adjusted figure. Without it a runner reads its own sessions
as user traffic — it pauses itself for them, the load it reacted to leaves
with them, it resumes, and it does it again — and its own sessions queueing
read as "users are queueing", the signal that means stop everything. A real
user waiting still shows, and still stops it.

Whether to *take more on* is a question about the model, and the estimate is
an upper bound: a running session may be between turns, running tests,
making no request at all. Subtracting too much there would add work to a
lane that is genuinely busy, so admission uses the figure as measured. What
bounds the runner's own concurrency is the parallel ceiling, not the load.

| Condition | What happens |
|---|---|
| Fresh, ready lane with dispatch headroom and no relevant queue | One queued session may start per new engine observation |
| All compatible ready lanes have engine waiters, or user requests wait in the orchestrator | Running sessions yield after subtracting the runner's attributable queue |
| At least 10 seconds continuously without user backlog, plus a newer relevant engine observation | At most one paused session resumes per new observation |
| Dispatch budget temporarily exhausted (`awaiting_signal`) | No additional session starts; running sessions continue |
| Orchestrator unreachable or required engine observations stale/unknown | Nothing starts or resumes; running sessions pause |

Internal benchmark requests count toward engine usage, but their scheduler
backlog is not user backlog. A benchmark reservation cannot offer dispatch
headroom. On a reserved deployment the runner excludes only engine waiters
that the benchmark ledger can account for. It treats other waiters as
possible user requests.

Concurrent creation-triggered passes share the same observation budget. Worker
heartbeats and counter-only runtime revisions do not replenish it: the identity
is the worker session and the timestamp of its actual engine observation. A
paused session must have a new observation for its own model; another model's
update cannot resume it. Manual pause takes effect without a stability delay.

When local sessions are running and the capacity request times out, the runner
checks once more for up to 500 ms (or the configured timeout if shorter).
Only a fresh engine reading can recover the timeout. A reported user backlog,
stale observations or a failed second read still cause an immediate pause.
The runner never starts work on a cached reading.

| Setting | Default | Meaning |
|---|---|---|
| `LOGOS_AGENT_SCHEDULER_INTERVAL_S` | `2` | Delay between capacity checks |
| `LOGOS_AGENT_CAPACITY_TIMEOUT_S` | `1` | Timeout for the scheduler-state HTTP request |
| `LOGOS_AGENT_CAPACITY_STALE_AFTER_S` | `30` | Maximum age of an engine observation; increase when workers deliberately report less frequently |
| `LOGOS_AGENT_CAPACITY_RESUME_QUIET_S` | `10` | Continuous quiet period required before resuming paused work |

During a rolling upgrade, payloads without `engine_lanes` retain the legacy
ratio thresholds: start/resume below `LOGOS_AGENT_START_BELOW_LOAD` (60%), pause
at `LOGOS_AGENT_PAUSE_ABOVE_LOAD` (85%) or user backlog. Fresh engine payloads use
the dynamic rules above.

Pausing freezes the process tree through the cgroup freezer, so a resumed
session picks up where it was rather than starting over. Yielding always takes
precedence over admitting: a pass that pauses does not also start something.

Freezing alone would not return the slot: the generation the agent already
started runs upstream, and a frozen client neither cancels it nor closes its
socket — it just stops reading, and the slot stays occupied for as long as the
pause lasts. Detaching the container from the session network does not end
that connection either: the gateway is sent no close and keeps waiting. So
the model gateway tags every request with the session's address
(`X-Logos-Client-Tag`), and a pause detaches the session and then asks the
orchestrator to end every request carrying its tag
(`POST /internal/client_tags/cancel`). Each one goes the way of a client that
left — the upstream generation is aborted and the slot released at once. The
agent meets a network error when it resumes and retries, which is the
cheapest possible way to lose an in-flight answer. A session that cannot be
reattached stays paused rather than being thawed without a way to work.

Two thresholds rather than one, because a single threshold makes sessions flap:
a session resumed at exactly the load that paused it pauses again next tick.

## Workspaces and parallelism

A **workspace** is one working copy on one Docker volume. **One session runs in
a workspace at a time** — two would write over each other. Parallelism comes
from having several workspaces; the *execution* ceiling across running and
paused sessions follows from the memory budget below. The trigger poller may hold more
workspaces than that so assigned work can wait its turn (queued or paused)
without losing comments to the lookback window — capped at
`MAX_QUEUE_WORKSPACES` (default: five times the parallel ceiling). Free
workspaces are reused or re-pointed before any queue-only workspace is
created; a queued session still waits for a real execution slot before it
starts.

### Memory Budget

The capacity signal says whether the serving fleet has room, not whether the
host that runs the containers has. Sessions are therefore also admitted
against a **memory budget**: the memory all sessions together may claim,
`LOGOS_AGENT_MEMORY_BUDGET_MB`, or by default `LOGOS_AGENT_HOST_MEMORY_SHARE`
(50 %) of the memory the Docker host reports. An operator sets the **memory
per session** on the Agents page (default `LOGOS_AGENT_SESSION_MEMORY_MB`).
The dedicated worker requires a known budget to start. Core admits no
sessions until the worker reports its budget. The maximum is the budget
divided by the memory per session. The slider can lower it or restore the
full budget. Local scheduling calculations without a budget use a fallback
of 10 sessions.

Each session keeps the memory it started with and its helper containers
get the same limit. A new session starts only if its memory and the memory
reserved by starting, running, paused and finalizing sessions fit in the
budget (`go/manual_sessions.go` and `worker/cmd/worker/admission.go`).

A manually queued session can request its own limit in MiB in **New session**.
A blank field uses the runner default. A custom limit must fit within the
known host and runner memory budget on its own. It can wait until the
necessary memory is free. For custom limits, the runner checks the actual
reserved memory and any limit set by the operator. Explicit retries keep the override. The runner
default and automated session limits are unchanged.

If Docker cleanup fails, a container keeps its reservation until Docker
confirms it has stopped. On restart the runner inventories managed containers
before starting the scheduler. For a leftover container that still runs after
its session ended, the runner restores the reservation from its Docker memory
limit. Startup fails if the inventory or a required limit is unavailable, or
if a helper from an active session is still running when recovery would
repeat its work.

Workspaces the runner creates for triggered work are named after it —
`issue-812-oom-on-startup`, `pr-772-add-an-agent-runner` — which is also what
appears in the branch (`logos/agent/issue-812-oom-on-startup/session-42`) and
in the workspace list. A session runs in whichever workspace was free, so a
workspace the poller reuses is **renamed** to the request now in it: the name
is a label, the volume behind it is not, and a pooled copy keeping the name of
an earlier issue would label this session — and its branch — with somebody
else's work. Only a workspace the poller created for triggered work is renamed;
a security assessment's pool and an operator's own working copy keep the name
they were given. A name another workspace already holds is refused, and the
session runs in the copy under its older name. Once their work is finished their volume is reclaimed and the workspace is
retired — the row stays, because every finished session hangs off it, and
deleting it would take their history, the trigger references that keep
assigned work from being done twice, and any answer still waiting to be
delivered. An operator's own workspaces are never touched, and a retired one
is revived if the same issue comes back.

Because a workspace name only ever describes the work currently in it, the
Agents page does not use it to say what a session is. Every session the runner
queued itself carries the request it answers — its kind, its issue or pull
request number, its title, and a link to the conversation — and the card leads
with that. The workspace follows it, as the working copy rather than as the
identity.

This is enforced twice: the admission query skips workspaces that are occupied,
and a partial unique index in the schema rejects a second active session for a
workspace outright. The second exists because a scheduler bug should raise
rather than corrupt a checkout.

Ten sessions is the default ceiling. The current dispatch headroom decides how many
of them actually run at any moment.

## What is in the session image

Enough to work on any part of this repository, and nothing else:

| Tool | Version | Why |
|---|---|---|
| Claude Code | Workspace npm manifest | The agent. Driven headless: `claude -p … --output-format stream-json` |
| Node | 22 | logos-ui |
| Python | 3.11 (system) + **3.13 via uv** | Logos targets 3.13; bookworm ships 3.11, and a read-only rootfs cannot download an interpreter at runtime, so it is preinstalled into `/opt/uv-python` |
| Temurin JDK / Maven | 25 / 3.10 | logos-webservice compilation, with Maven and a warm repository available offline |
| gh | Dockerfile pin | Opening the pull request |
| Chromium | Revision selected by locked Playwright | Screenshots of the dev environment |

The workspace's [npm manifest](workspace/package.json) and lockfile pin
Claude Code and Playwright, including the native CLI package and the matching
Chromium revision. Dependabot opens weekly update PRs for these packages.
The weekly platform report still lists candidate versions; for Claude Code it
checks the vendor's `stable` tag. Review Claude Code proposals against that
channel before merging. The workspace image installs with `npm ci` and does
not let Claude Code update itself at runtime.

Java and Angular dependencies are resolved when this image is built. Sessions
can run `python3 /usr/local/lib/verify_checkout.py logos-webservice logos-ui`
(omit unchanged services) without network access. The command compiles Java
production and test sources with Maven `test-compile`, and runs the Angular
production build and tests. A changed lockfile or Maven dependency absent from
the image cache fails visibly; rebuild the workspace image to refresh its cache.

Before publishing, the runner records a candidate Git tree using trusted
metadata, then runs the checks in a separate container with no credentials or
network and read-only mounts of the workspace and artifacts. Builds use a
clean export of that exact Git tree. Ignored and unstaged working-directory
configuration cannot alter the authoritative build. The finalizer checks the
same tree ID before pushing. Neither
the checkout baseline nor the authoritative check outcome comes from an
agent-written result file. Failed or unavailable checks produce a draft PR with
diagnostics and a failed session. Existing PRs
are made drafts before such a push. Successful checks do not automatically
mark an existing draft ready for review. Python and other services still need
their normal tests; this automatic gate covers Java and Angular.

For a continued PR, service selection includes the complete candidate diff
against its target-branch merge base, recorded before the agent starts. A retry
that only edits documentation therefore still checks previously changed Java
or Angular code. Branch leases are checked before changing PR metadata as well
as at push time, so an already-diverged branch cannot receive stale diagnostics.

The runner records the checkout commit and target branch tip before the agent
starts. Finalization commits on that original parent, even if the base branch
has advanced. Independent upstream changes survive the eventual merge, and
overlapping edits remain visible merge conflicts. Existing PR branches must
start from their own current tip; an intervening push is refused by an explicit
lease. An interrupted finalization can reuse its exact already-pushed snapshot.
The finalizer records a successful push before calling PR APIs. If PR creation
fails, the runner retains that publication receipt so the next attempt prepares
the published branch while keeping the original PR target, including non-default
targets such as a release branch.
Sessions prepared by older runners lack trusted baseline evidence and must be
started again before publishing; they are never reattached to a fresh base.

> **Adding a Dockerfile here?** The repository-root `.dockerignore` is a
> *whitelist*. Anything a Dockerfile copies must be listed there, or the build
> fails with `failed to compute cache key: … not found`.

> **Adding a file the gateway or the runner reads at runtime?** Put it in an
> image. A deployment copies exactly one file to its VM — the compose file —
> so a bind mount of anything else resolves to a path that does not exist
> there, and Docker creates an empty *directory* in its place rather than
> failing. That is how the gateway once came up with nginx's stock
> configuration and failed its health check forever.

## Web search

Claude Code's own `WebSearch` works in sessions. It is a server-side tool:
Claude Code asks the API to run the searches, and the orchestrator does,
on DuckDuckGo (see "Web search" in `docs/context-windows.md`). The request
reaches it through the session gateway like any model call, so nothing is
installed or configured in the session.

Searches leave from the orchestrator, which honors the standard
`HTTPS_PROXY`/`HTTP_PROXY`/`NO_PROXY` environment variables for a server or
CIT proxy, and result pages are never fetched. Queries are sent to
DuckDuckGo, so agents should avoid putting credentials or private repository
content in them. Search results are untrusted external data.

## What a session may and may not do

**May:** read and change the working copy, run tests and linters, push a branch
under `logos/agent/`, open a pull request, and request screenshots of the
currently running Dev instance on the platform repository. Sessions of a linked repository may, within
the bounds in [Working the way the repository asks](#working-the-way-the-repository-asks),
reach allowed HTTPS hosts, keep a workspace cache, read issues and — where
allowed — comment.

**May not:** reach the Docker daemon, run as root, push to `main` or any
protected branch, dispatch a workflow, deploy, or touch production. Deployment
is an operator action separate from an agent session.

Branch names are derived from the session id, not chosen by the agent, so two
sessions cannot collide and no workspace name can steer a push at a protected
branch. The exception is a pull request handed to it, which keeps its own
branch — checked against the protected list all the same.

## Stopping it, and slowing it down

Two controls live in the database rather than in the environment, because
they are needed *during* something — an incident, a deploy, a surprise — and
editing an `.env` on a host to restart a service that is mid-session is not
what anybody wants to be doing then. Both are on the Agents page, both
survive a restart, and both are visible to whoever finds the runner stopped.

| Control | What it does |
|---|---|
| **Stop new sessions** (draining) | Nothing new starts. What is running finishes, and a paused session may still resume. Assigned work still queues. |
| **Pause everything** | Running sessions are paused on the next pass and the capacity goes back to the platform. Nothing is cancelled: resuming picks the work up mid-task. Assigned work and analysis still queue so nothing is lost while the runner is stopped. |
| **Sessions at once** | A ceiling for now, overriding the configured one. Zero drains without pausing. |

## What the agent is told, and changing it

Every task carries two standing blocks: the **house rules** — the conventions
the agent works to — and the **environment notes**, which describe the
container it works in. Both ship as defaults in code and can be edited on the
page, taking effect on the next session rather than the next deployment.
They are prompts, and prompts are the part of an unattended agent most worth
adjusting after watching a few sessions: every line in the defaults is there
because a session went wrong without it.

Each session shows the exact text it was handed, so a surprising session can
be read rather than guessed at.

**It can run the repository's own hooks.** `pre-commit`'s hook environments
are installed into the session image at build time, where there is a network
to install them with — a session has none, and without this the instruction
to lint before finishing was one the agent could not follow. Sessions were
pushing unformatted code and learning nothing about it.

**And it finds out when its change turned the checks red.** A session ends
minutes before its pull request's checks conclude, so it never saw the one
verdict a person would notice immediately. The runner follows the checks of
what the session pushed, and a red one becomes another attempt with the
failure in its task.

## What gets worked on first

An operator can overrule it. The queue on the page carries three controls on
every session waiting in it — to the front, up one, down one — because the
order is what the runner works through while the platform is busy, and
which review is holding up a release is something the person watching knows
and the rules do not. A move past a session of equal priority goes one above
it: ties are broken by age, and nothing can make a session older.


A session is admitted per fresh engine observation, so the order of the queue is what
the platform actually works on while it is busy. That order is urgency, not
arrival: a review (which holds a pull request shut) outranks a question,
which outranks new work, and the repository's own labels move it — a
`security fix` to the top, `documentation` down. `blocked`, `wontfix`,
`invalid`, `duplicate` and `stale` are not urgency but an answer: the runner
does not pick that work up at all, and says which label stopped it.

The mapping is in `go/trigger_queue.go`, in one table, for a repository that
labels things differently.

## Configuration

A GitHub token and the stack's existing `LOGOS_INTERNAL_SECRET` are required.
No static model API key is needed. The webservice migration provisions a
low-priority internal agent identity; the gateway obtains a fresh 60-second
inference token for each model request. Already admitted streams may finish
after token expiry. Tokens and the internal secret never enter session
containers. Disabling the internal identity revokes new requests immediately.
Upgrade the webservice (database migration), orchestrator, runner and gateway
together. Existing `LOGOS_AGENT_API_KEY` environment/repository secrets are
unused and can be removed.

| Variable | Default | Meaning |
|---|---|---|
| `LOGOS_INTERNAL_SECRET` | — | Existing internal trust root, shared by orchestrator, runner and model gateway. **Required.** |
| `LOGOS_AGENT_GITHUB_TOKEN` | — | The agent account's token. **Required.** |
| `LOGOS_AGENT_GITHUB_LOGIN` | `LogosOSSAgent` | The account every token must belong to |
| `LOGOS_AGENT_DEFAULT_MODEL` | — | Model when a session does not name one. Optional: without it, the alias `local-most-powerful` is the default when the agent key reaches it locally, and otherwise the only local model, if there is exactly one |
| `LOGOS_AGENT_REMOTE_NETWORK` | `logos-agent-remote-net` | Dedicated internal bridge for cloud-inference sessions. It must not be the local session or helper bridge. |
| `LOGOS_AGENT_TRIGGERS_ENABLED` | `true` | Kill switch for reacting to the repository |
| `LOGOS_AGENT_ANALYSIS_NIGHTLY_HOUR_UTC` | `0` | UTC hour to check linked repositories for new stable GitHub releases or changed branches due for refresh; `-1` turns it off |
| `LOGOS_AGENT_ANALYSIS_REFRESH_DAYS` | `30` | Days since the last successful analysis before a changed linked branch is eligible without a release. Use a positive integer up to 36500; invalid values use the default. Skipped and failed analyses do not reset the clock. |
| `LOGOS_AGENT_MAX_QUEUE_WORKSPACES` | `0` (= 5× parallel) | Cap on live workspaces holding waiting triggered work |
| `LOGOS_AGENT_START_BELOW_LOAD` | `0.60` | Start only below this load |
| `LOGOS_AGENT_PAUSE_ABOVE_LOAD` | `0.85` | Pause at or above this load |
| `LOGOS_AGENT_SESSION_MEMORY_MB` | `4096` | Default memory of one session; the Agents page can change it at runtime |
| `LOGOS_AGENT_MEMORY_BUDGET_MB` | `0` (= host share) | Memory all sessions together may claim |
| `LOGOS_AGENT_HOST_MEMORY_SHARE` | `0.5` | Share of the Docker host's memory used as the budget when no budget is set |
| `LOGOS_AGENT_SESSION_CPUS` | `2` | Per-session CPU ceiling |
| `LOGOS_AGENT_SESSION_TIMEOUT_S` | `0` | Wall-clock ceiling per session; `0` is none, which is the default |
| `LOGOS_AGENT_SESSION_MODEL_URL` | `http://logos-agent-gateway` | Where sessions send model traffic — a gateway that exposes only the orchestrator's `/v1` model surface, so a session never reaches the rest of the internal network |
| `LOGOS_AGENT_SESSION_GITHUB_TOKEN` | falls back to the token above | Given to containers; best without `workflow` scope |
| `LOGOS_AGENT_EGRESS_PROXY_URL` | `http://logos-agent-egress-proxy:3128` | The allowlisting HTTPS proxy for linked-repository sessions; empty turns internet access off for every session |

### The GitHub account

Everything this service does on GitHub happens as one account —
`LogosOSSAgent` by default. One identity whose commits, pull requests, and
comments are visibly the platform's own, whose access is withdrawn in one
place, and which owns nothing a human contributor owns.

A classic personal access token from that account needs **`repo`** to push
branches, open pull requests, and read commit status and checks. Give the
publication token **`workflow`** only if it must publish changes to files under
`.github/workflows/`. The runner does not dispatch deployments.

Nothing else: no `admin:repo_hook` (the runner polls rather than listening for
webhooks, so it needs no inbound door), no package scopes, no organisation
administration. Outside the token, the account needs write access to the
repository, and — if the organisation enforces SAML — the token authorised
for it.

The account is not taken on trust. Both tokens are checked against it when
the service starts, and a token belonging to somebody else stops the service
rather than committing agent work under that person's name. The finalizer
checks again inside the container, immediately before it pushes.

**Two tokens if you can.** A second token of the same account *without*
`workflow` scope, given to session containers, means a session cannot dispatch
a deploy or edit a workflow file even if the agent tries — GitHub refuses such
a push outright.

With one token that scope is present, so the finalizer enforces the part that
matters itself: a session whose diff touches `.github/workflows/` fails
instead of pushing. A workflow file an agent wrote would otherwise run with
the repository's own secrets as soon as its pull request opened, and losing a
session's work is recoverable in a way that is not.

## Never a cloud model

Agent work is paid for in idle GPU time. A cloud deployment bills per token,
so a session must never reach one — not by naming a cloud model, not through
an alias of one, and not because the agent key was granted a cloud provider
by mistake.

The managed identity can reach only registered `logosnode` providers and their
models. User/team grants cannot extend it to cloud. When the same model is
served locally and in the cloud, only the local deployment is eligible.
The gateway overwrites client authorization and strips alternative key headers.

The runner checks the identity and available models at startup and on every
scheduler pass. A missing/disabled identity, missing internal secret, or
unreadable database blocks sessions. No local deployment means no session can
start. The identity keeps a stable id for accounting and LOW queue priority;
its settings can carry the usual local rate/token/budget limits.

## Working with it like a colleague

The agent has a GitHub account (`LogosOSSAgent`), and the point is that you
use it the way you use a person's:

| What you do | What it does |
|---|---|
| assign it an issue | works on it and opens a pull request |
| assign it a pull request | takes it over, on that pull request's own branch |
| request changes on one of its pull requests | addresses that review on its branch |
| add it as a reviewer | approves the pull request or requests changes with short inline findings |
| comment on a pull request it is responsible for | reads the thread and answers (within a day of writing) |
| mention it anywhere by name | answers there (within a day); changes code only if that is what was asked |

**Whose word counts.** A session pushes branches and answers in this
repository's name, so what may direct it is a question about people:
membership of the `logos-developers` or `logos-maintainers` team
(`LOGOS_AGENT_TRUSTED_TEAMS`). Where the runner cannot ask — a token without
`read:org` — it falls back to the coarser rule of write permission on the
repository. Comments from anybody else are left out of the task and the
omission is disclosed, the reporter's own included: anybody can open an
issue on a public repository, and a maintainer can repeat what matters in
their own words.

For assigned issues and pull request handovers, the runner checks who last
assigned it in the complete GitHub timeline. That account must have permission
to direct the runner. A missing, incomplete or revoked assignment cannot
start work. An issue title and body reach the task only if the reporter also
has permission. The runner still includes authorized comments.

The review apps this repository runs on its own pull requests
(`LOGOS_AGENT_REVIEW_BOTS`, `coderabbitai[bot]` and `Claudia-Anthropica`
by default) are readable and, on a pull request this runner already owns,
may also direct: a `CHANGES_REQUESTED` or `@mention` from one of them is
the ordinary next step after the agent opened the work. What they wrote
also travels with a task somebody trusted has already directed, because a
handover that dropped the review left the agent reconstructing one from
the diff. Strangers still cannot start a session or steer a push. Setting
the variable to nothing removes the exception.

**It asks Claudia to review what it opened.** A fresh pull request from an
issue session requests `Claudia-Anthropica` (`LOGOS_AGENT_PR_REVIEWERS`)
in addition to whatever CODEOWNERS already names. A reused pull request
asks again — GitHub treats a repeat as a no-op when she is already
requested. Empty the variable to leave only CODEOWNERS.

**CodeRabbit writes PR summaries.** Install the CodeRabbit GitHub App for
this repository to enable the settings in `.coderabbit.yaml`. It appends a
summary to the description on PRs from human and agent authors. The Logos
agent updates its own verification report when it reuses a PR.

**Team review requests count too.** GitHub requests the `logos-maintainers`
team through CODEOWNERS when a PR is ready for review. The Logos agent
recognizes requests to either `logos-maintainers` or `logos-developers`
(`LOGOS_AGENT_REVIEW_TEAMS`) and checks who requested the review.

**Requested reviews.** The agent reads `refs/pull/<n>/head` without push
access. It writes one word to `reply.md`. **Accepted** approves the pull
request. **Rejected** requests changes and includes one inline comment per
blocking issue in `review-comments.json` (up to 500 characters each). The
agent skips nits and keeps its summary and checks in the session. If GitHub
cannot place the comments, the change request includes up to 500 characters
of findings.

The runner checks that the pull request is still open and its head matches
the reviewed commit before submitting a verdict. A new head or an
incomplete verdict triggers a fresh review within the usual retry limit.
Failed sessions cannot submit a verdict.

**It reads the pull request it is asked about.** A question on somebody
else's pull request used to be answered from a checkout of the default
branch — the agent was asked about a diff it had never seen, and could only
say so. It now starts from that pull request's own code
(`refs/pull/<n>/head`, which exists for forks too). Whether it may *change*
anything is a separate question with a plain answer: it gets the branch when
somebody who may direct this runner asked, and the head is in this
repository and not protected. A fork's branch and a protected one are never
pushed to, whoever asks; there the answer is words.

**It does not take over its own work.** This repository assigns every pull
request to its author, so one the agent opens comes back a moment later as
one assigned to it. Reviews and questions on it still reach the agent; a
handover of what it has just written does not.

No labels and no separate vocabulary — the ordinary gestures. **Consent is
per item:** nothing is picked up because it exists, only because somebody
assigned it, reviewed its work, or asked it something by name. That is why
this needs no service-wide opt-in to be safe; `LOGOS_AGENT_TRIGGERS_ENABLED`
exists as a kill switch, not as a second consent.

**Who may ask for what.** Anybody can comment on a public repository, and a
session that commits does so with the runner's credentials — so the ability
to direct a code change is checked against the repository's own collaborator
permissions. A question from outside is answered in words, with no branch;
a review from outside is left to a person. Assignment needs write access
anyway: GitHub only assigns collaborators.

Only a **changes-requested** review is work — an approval or a plain comment
is not, and an approval submitted after a change request withdraws it.
Comments are read from where the last complete pass stopped — a mark kept in
the database. A pause still queues what it finds, so a question asked while
the runner is stopped becomes a waiting session rather than sitting only in
the lookback window. Assignments and reviews are read from the repository's
current state and need no window; comments are a stream, so a fresh
deployment starts with the last 24 hours and no pass ever reaches back
further than a week.

**It says where your request is.** Three reactions, on the comment you
wrote:

| | |
|---|---|
| 👀 | accepted and in the queue |
| 🚀 | being worked on right now |
| 😕 | it did not work out — the session failed |

👀 is posted *after* the session row exists, so it is never a promise of work
that is not queued; and because the row is what the queue is, a restart
changes nothing about it. GitHub's reaction palette is fixed and has no
hourglass, so these three are the states it can show.

**An issue is its thread, not its body.** A title, an empty body and the
whole report in the first comment is an ordinary way to file one, and a
session handed the title alone can only say so — which is exactly what
happened on an issue whose description was a maintainer's comment. The
comments travel with the task now — the ones from the trusted teams
(`LOGOS_AGENT_TRUSTED_TEAMS`, `logos-developers` and `logos-maintainers` by
default). Everybody else is left out and counted, the person who opened the
issue included: anybody can open one, and the session that reads it will
push a branch. Where the teams cannot be read at all — a token without
`read:org` — the coarser rule stands in for them: whoever may write to the
repository.

**It can see what you attached.** An issue whose whole description is a
screenshot is unreadable to a sandbox with no network — the agent met one of
those with `WebFetch`, was refused, read code for an hour and changed
nothing. The runner has the token and the egress the session deliberately
does not, so it fetches the images a request refers to into the session's
artefact directory and tells the agent where they are. Bounded: five images,
eight megabytes each, and only what arrives as an image.

**It always says something back.** Every triggered session answers on the
thread it came from — including a session that changed nothing, which is the
outcome most easily mistaken for being ignored. The agent writes that answer
itself; when it writes none, the runner posts what it knows instead (what
was attempted, what came of it, where the transcript is), because silence on
a thread somebody is waiting on is the one thing a colleague never does.

**It can answer.** The agent phase holds no GitHub credential, so it writes
its answer into its artefact directory and the runner posts it when the
session settles — in the thread the question was asked in, inline if it was
an inline question. The reply is produced by the untrusted phase; the posting
is done by the trusted one.

**Branches.** Work it starts itself goes on `logos/agent/…`. A pull request
handed to it keeps its own branch name, because renaming it would abandon the
pull request it belongs to. It never pushes to a fork (not ours to push) or
to a protected branch.

**Remembered forever.** Every reaction is recorded on the session as the
thing it reacted to — `issue-812`, `pr-772-assigned`,
`pr-772-review-5085681761`, `thread-772-3910035243`. A reference that already
has a session is never queued again, so an issue that stays assigned does not
produce a second pull request next week, and an answered question is not
answered twice. Only the *newest* changes-requested review of a pull request
counts as work; the older ones were answered by it. A session that failed is
re-queued by a person, who can see why it failed.

**Bounded.** Self-queued sessions can use all available session slots. When
eligible manual work is queued, it is admitted first as capacity becomes
available, without interrupting running work. Model headroom, host RAM,
and workspace and branch locks still apply. What does not fit stays queued
and visible. Bots are ignored:
their findings reach the agent through the next review, not as a session per
note. Workspaces are created on demand up to the ceiling, since a session the
runner queued has nobody to prepare a working copy for it.

## Running it

Enable the Core API after provisioning its environment and worker identity directory:

```bash
cd logos
COMPOSE_PROFILES=agent docker compose up -d logos-agent
```

Start `compose.worker.yaml` on the dedicated agent VM. Without a healthy worker, new sessions stay in the Core queue. Apply the webservice's Liquibase migrations before starting Core.

The UI lives at **Agents** in the sidebar (`logos_admin` only): capacity, all
sessions, live transcripts, screenshots, and pull-request links.

### Local development

```bash
# From logos-agent, with the development database and identity settings configured
(cd go && go run -mod=readonly .)
```

Core listens on port 8082. Use the development stack for local authentication.

```bash
(cd go && go test -mod=readonly -race ./...)
(cd worker && go test -mod=readonly -race ./...)
(cd model-relay && go test -mod=readonly -race ./...)
```

## API

| Method | Path | Purpose |
|---|---|---|
| `GET` | `/capacity` | Current load and whether a session may start |
| `GET` | `/models` | The locally served models a session may use |
| `GET` | `/triggers` | Whether the runner reacts to the repository, and what it queued |
| `GET` | `/repositories` | Linked team repositories with the coding agent enabled, for manual sessions |
| `GET`/`POST` | `/workspaces` | List and create workspaces |
| `GET` | `/workspace-storage` | Read Docker sizes by workspace ID and capacity of the runner artifact filesystem |
| `DELETE` | `/workspaces/{id}` | Remove a workspace (refused while occupied) |
| `GET`/`POST` | `/sessions` | List and queue sessions (`team_repository_id` targets a linked repository) |
| `GET` | `/sessions/{id}` | One session |
| `POST` | `/sessions/{id}/cancel` | Stop a session and remove its container |
| `GET` | `/sessions/{id}/events` | Transcript and status events after an id |
| `GET` | `/sessions/{id}/stream` | The same as server-sent events |
| `GET` | `/sessions/{id}/screenshots/{name}` | A captured page |

The UI polls `/events` rather than using `/stream`: `EventSource` cannot send
an `Authorization` header, and the token is what authorises the read.

## Operating notes

- **Restarts are safe.** On startup the runner reconciles: sessions whose
  containers are gone are settled, live containers are re-adopted, orphaned
  containers are removed.
- **A deploy does not interrupt the work.** Session containers are not part of
  the compose stack — the runner starts them through the Docker socket — so
  they survive a redeploy of the runner and are picked up again by the
  reconciliation above. What a deploy *does* replace alongside the runner is
  the model gateway, and a session talking to a gateway being restarted under
  it loses the turn it is in the middle of. So shutdown freezes what is
  running first: the same pause the capacity logic uses, which detaches the
  container from the session network and ends the upstream generation
  cleanly. The rows stay `paused`, the new runner adopts them, and the
  scheduler resumes them mid-task. `stop_grace_period` is 60 s for this, and
  whatever cannot be frozen in time simply runs through the deploy as it did
  before.
- **A session ends when it is done, not when a clock says so.** There is no
  wall-clock limit unless a deployment sets one. A clock is the wrong
  instrument: a session that has read the repository for two hours and is
  halfway through a change is not stuck, and stopping it throws away
  everything it has done — uncommitted, in a checkout the next session
  resets. One went that way: ninety minutes and thirty-eight million tokens,
  killed at the deadline with nothing to show. What this runner protects is
  capacity, and capacity is protected by the things that measure it — the
  pause and the parallel ceiling — neither of which care how
  long a session has been at it. A session that really is stuck is visible
  on the page and can be cancelled there.
- **Yielding does not cost the work.** Freezing a session and cutting it off
  the model network — which is how capacity is handed back — ends the answer
  it was reading, and the agent meets a dead connection when it thaws. That
  used to end the session: every session that was paused failed with `exit
  code 1`, and every session that was never paused finished. The agent
  phase now recognises the interruption and continues the same conversation
  in the same checkout, up to three times, so a pause costs a retry instead
  of an afternoon.
- **A pull request is one piece of work, not one session per round.** An
  issue becomes a change, a review comes back, then another — and each round
  used to meet the repository as a stranger: the whole checkout read again,
  the reasoning behind the change gone, millions of tokens for a change of
  ten lines. A session that continues what its workspace was doing (the same
  branch) keeps the conversation instead. The working copy stays put, the
  workspace follows the branch its session pushed, and a workspace whose pull
  request is still open is never swept — so the same checkout and the same
  conversation carry the change from assignment to merge.

  Only the conversation is carried. The agent's home is still wiped between
  sessions: `settings.json` hooks, `core.hooksPath`, a global `CLAUDE.md`,
  shell profiles and build caches are executable configuration written by a
  session that held a push token, and the next session must not inherit
  them. Transcripts are data the same agent already authored.
- **A request the runner could not finish comes back by itself.** A trigger
  reference counts as handled the moment a session exists for it — that is
  what keeps an assignment from producing a pull request a week — so a
  failed session used to take its request with it, permanently invisible to
  every later pass. A failure now takes the work up again with the reason
  attached, bounded by the same three attempts as everything else, so a task
  that cannot be done stops rather than loops.
- **Work can be run again.** A failed session keeps its task, its workspace,
  its branch and the thread it came from, and *Run again* queues all of it as
  a new session. This is the only way back for work the runner took on
  itself: a trigger counts as handled the moment a session exists for it, so
  no later pass finds that issue, review or question again.
- **Merging.** The agent can submit a review. A person decides whether to merge.
- **Screenshots show the running Dev instance.** Platform sessions that request
  Dev screenshots capture the current shared instance in one-shot containers.
  The screenshots do not put the session's changes on Dev or prove that they
  are deployed.

### Coding in linked team repositories

On **Team → Repositories**, edit or link a GitHub repository and select
**Enable LogosOSSAgent for this repository**. Links default to analysis only.
Enter a **Build and test command** that runs from the repository root, and
optionally add repository instructions for tooling and coding conventions.
For example, a Make-based project can use `make check && make build`.
The configured branch is the base for new issue work and review comparisons.

Give the configured agent account access to the repository on GitHub; private
repositories need access for both the runner and session tokens. Read-only
deploy keys used for analysis do not grant coding access. Assign an issue or
pull request, request a review, or mention the account in a comment to ask it
for work. Enabling the link does not start work on every issue.

The runner polls enabled repositories every two minutes. Trigger history,
comment cursors, workspaces, replies and CI follow-ups stay with their GitHub
repository. If several teams enable the same repository, it is polled once,
using the settings of the oldest enabled link. The globally configured Logos
repository keeps its existing behavior independently of linked-repository opt-ins.

Build and test commands run against a disposable copy of the candidate in the
existing verification container without credentials or internet access. The
image provides its installed tools and offline Maven/npm caches; other language
tools or dependencies must be in the image or in the workspace cache described
below. Missing tools or
dependencies fail verification and allow only a draft PR. Repository instructions
do not change the container image or install software on the runner. Linked
coding sessions never invoke Logos image-build or deployment workflows.

Disabling the link stops polling for new requests. Sessions already queued or
running, their retries and pending replies retain their original repository and
verification command. Changes to repository settings apply to newly queued work.

A session can also be started by hand for a linked repository: the **Repository**
select of the session form (`team_repository_id` on `POST /sessions`). The task
gets the same build command and repository instructions a triggered session
gets. Deploys and screenshots stay with the platform repository. An idle
workspace that last worked on another repository is moved to the link's branch;
a busy one is refused.

#### Disk scratch for verification

The bundled Compose configuration automatically creates the plain local Docker
volume `logos_agent_verifier_scratch` when the `agent` profile is enabled.
Deploying from Logos does not require a separate disk or host configuration.
The verifier requires Docker Engine 26 or newer to mount only its individual
subdirectory; there is no fallback that mounts the whole volume.
An independently deployed runner must mount that volume at
`/var/lib/logos-agent/verification-scratch` and set
`LOGOS_AGENT_VERIFICATION_SCRATCH_VOLUME` to its actual Docker name.

The verifier mounts only a private directory on that volume and points
`TMPDIR` and Java's temporary directory there. Its root, workspace, cache
and artifacts stay read-only, with no network or credentials. There is no
RAM-backed fallback. Only one verifier may use the volume at a time; a
contender waits up to `LOGOS_AGENT_HELPER_TIMEOUT_S` for the slot. The runner
deletes scratch only after Docker releases its container and reconciles
orphaned helpers on restart.

A verifier will not start unless its volume's filesystem has more than the
configured free-space floor plus 1 GiB, and more than 16,384 free inodes.
While starting and running the verifier, the runner samples space and inodes
every 250 ms. It force-removes the verifier if available space drops by
`LOGOS_AGENT_VERIFICATION_SCRATCH_MAX_GIB` (default 20 GiB) from its admission
sample, hits `LOGOS_AGENT_VERIFICATION_SCRATCH_MIN_FREE_GIB` (default 10 GiB),
or falls to the inode floor. Individual files are limited to 8 GiB by the
verifier's kernel file-size limit; Docker rotates logs separately. Missing
storage, failed checks or exhausted headroom fail verification and allow
only a draft PR.

Docker local volumes share the host filesystem. These checks are **not a hard
aggregate quota**: unrelated writers can trigger them, unrelated deletions can
mask verifier growth, and rapid writes or delayed Docker removal can
overshoot between samples. If the runner crashes, monitoring depends on
restarting it and cleaning up its orphaned containers. Monitor host free
space as usual. Normal agent
sessions are unaffected; a manual check cannot replace the runner's verification.

#### Working the way the repository asks

Repositories have their own contribution process: claim an issue with a
comment, download a toolchain, contribute from a fork. Nothing here is
specific to one repository; each piece is a general capability, bounded so that
an agent steered by text it read cannot turn it against anybody.

| Capability | Who enables it | Bound |
|---|---|---|
| **Internet over HTTPS** to named hosts | A Logos admin, per link (`agent_egress_hosts`) | Only through `logos-agent-egress-proxy`: `CONNECT` to port 443, only listed hosts (`*.example.org` for subdomains), only public addresses, only while the session runs, authenticated by a per-session token whose hash is on the row. The proxy reads its session policy from the dedicated worker over a private Unix socket. The worker authenticates to Core. The proxy has neither a database credential nor the worker key. |
| **Internet over HTTPS** to any public host | A Logos admin, per link, as an explicit opt-in (`agent_egress_unrestricted`) | The host list is not consulted; every other bound of the row above holds. Text an agent reads can then make it send what it sees anywhere, so the session notes tell it to treat such text as data, and the option is meant for repositories where a host list is not practical. |
| **Workspace cache** at `$LOGOS_CACHE_DIR` (`/cache`) | Every linked-repository session | A volume per workspace, removed with it. The agent phase writes it, verification reads it; credential-bearing helpers never mount it. |
| **GitHub reads**: `logos-github issue N`, `logos-github issues --label L --assignee none` | Every linked-repository session | The session's repository only, 500 reads per session. |
| **Comments**: `logos-github comment N "text"` | A Logos admin, per link (`agent_may_comment`) | The session's repository only, 30 per session, mentions neutralised, model disclosure appended, every comment an event on the session. |
| **Fork** | Automatic when the agent account cannot push | The account's own fork, created on first use; a same-named repository that is not a fork of the target is refused. Leases, workflow refusal and token identity checks are unchanged. |
| **Closing references** from `closes.txt` | Every linked-repository session | Only open issues assigned to the agent account, i.e. given to it or claimed through the repository's process. |

For a manual private session, set `no_push` to `true` and `open_pull_request` to `false`
in `POST /sessions`. Leave `screenshot_paths` empty. The legacy
`deploy_to_dev` field can be omitted or set to `false`; `true` returns 400 for
all sessions.
The session keeps linked repository issue reads but cannot post comments, create a fork,
push a branch, or open a pull request. The caller can review the result in **Agent messages**.
This option does not change repository-triggered sessions.

The request files are the whole protocol of `logos-github`: the agent writes
JSON into `/artifacts/github-requests/`, the runner answers into the session's
read-only state directory within seconds (`worker/cmd/worker/broker.go`). A planted
link cannot redirect the runner's write, and a request interrupted half way is
reported rather than repeated.

Verification of a linked repository still runs with no network. Toolchains
and prebuilt dependencies the build and test command needs belong in
`$LOGOS_CACHE_DIR`, which the command can read; a command that needs more than
the default ten minutes needs a larger `LOGOS_AGENT_HELPER_TIMEOUT_S`.

A fresh branch whose trusted candidate tree exactly matches its prepared base
has nothing to publish. The runner records verification as skipped, without
running the build command, pushing a branch, or changing the workspace's base.
Existing branch retries still verify the complete pull request diff.

#### Environment inference selection

Logos Admins can save a local model or a registered Logos cloud provider/model
pair under **Agents → Runner controls → Model inference**. The configured
platform remains the origin of every session. The stored
`agent_inference_settings` singleton is the environment's selection that new
session consumers can read; existing sessions and retries keep their selected
model and provider. No row or a local selection without a model preserves
the previous per-session/default local policy.

Register the destination once using the ordinary **Providers** page: choose
the Logos cloud provider type, its HTTPS base (root or `/v1`), and a dedicated
operating key that can use the intended model on the destination. Link the
model as usual. The Agent selection needs no environment-level allowlist or
second copy of that setup. Registering a provider does not send it Agent
traffic: an administrator must explicitly select the provider and model.
Other cloud types are not Agent options; the current Cloud route uses the
native Messages protocol and does not invoke the orchestrator's dialect
translation.

Both modes enter the environment's local inference gateway on `/v1`. Local
sessions are proxied to the orchestrator with the existing managed local-only
credential. Cloud sessions submit native `POST /v1/messages` through the
separate Agent bridge with an opaque session grant. The gateway resolves the
selected registry deployment and keeps its operating key server-side. It
does not accept a caller's URL, adapt to a different provider, or follow
upstream redirects. Streams are not buffered and are closed when the
session is paused, stopped, or loses its pin. Changing the registered
provider URL requires re-confirming the default and never retargets an
existing session. The destination Logos instance decides how the model is
served and records usage against its operating key.

Choose a destination permitted to process the repository data. Linked
repositories retain their source team's mandatory provider privacy policy.
Existing sandbox and egress restrictions are unchanged. Cloud sessions do
not wait for a local GPU lane but still use the runner's concurrency,
memory budget and controls. Session credentials are opaque grants scoped to
one active session, not operating keys.

#### Model disclosure

Every comment, review, inline review comment, reply and pull request
description the agent account publishes ends with a line naming the model
that wrote it and the session (`worker/cmd/worker/repository.go`). The runner adds it where
the text is published; the GitHub write functions refuse a body without it.
The launch records the model a session actually runs with, so "the default"
is resolved once and stays true after the default changes.

## Important security incidents

Logos Admins open **Agent Sessions → Security incidents**. Register the GitHub
repositories that LogosOSSAgent may assess and patch. Enrollment authorizes
credentialed checkout and verified fix PRs on that repository; team repository
links do not grant this authority. The bot needs read and push access. All
security endpoints use the same active Logos Admin role check as agent controls.

Enrollment requires a **Build and test command**. Each assessment session snapshots
this command; fix sessions run it from the repository root before publication.
Verification has no credentials or network access and uses tools already in the
agent image. A failed check produces only a draft PR and a failed assessment.

The runner checks the queue every 5 minutes and ingests these feeds hourly:

- GitHub-reviewed **critical** advisories, with pagination and a durable cursor.
- CISA Known Exploited Vulnerabilities (KEV), including vulnerabilities without a fix.
- Manual high/critical incidents with a source, advisory details, and an explanation
  of material impact. This covers early vendor notices and infrastructure outside
  package catalogs, such as BMC, BIOS, or PVE advisories.

On first start, feeds cover the previous 7 days, with a one-hour overlap.
The start of each unfinished window is persisted before contacting the source,
including on the first poll. Feed outages and partial pagination are visible in
the dashboard and retain that window across retries and restarts. Only a fully
completed poll advances the successful checkpoint. GitHub search dates truncate
to whole seconds and include the boundary; advisory IDs deduplicate replays.
Registering a repository queues existing incidents for that repository. Reports
of ordinary low/medium findings are rejected. High findings need manual impact
triage or confirmation of exploitation from KEV.

Apply the webservice's migration 094 before updating the agent. For an older
installation that has never successfully polled, the previous implementation
did not retain the first attempted window. Recover its earliest required UTC
timestamp from operational records; the current error alone may describe a
later attempt. To queue an idempotent GitHub backfill, run this SQL against the
management database with the psql variable `feed_since` set to that timestamp:

```sql
INSERT INTO security_feed_state (name, retry_since)
VALUES ('github', :'feed_since'::timestamptz)
ON CONFLICT (name) DO UPDATE SET
    retry_since=LEAST(security_feed_state.retry_since, EXCLUDED.retry_since);
```

This only records an earlier pending boundary; it does not fabricate a successful
poll or remove existing incidents. The next enabled feed poll replays the window
and deduplicates its records, even if the last success was less than an hour ago.
A narrower in-flight poll cannot clear a newly requested earlier boundary. The
20-page limit still applies: an incomplete replay remains pending with a visible
error instead of silently advancing. Changes to source metadata can advance an
incident's revision and trigger reassessment during a backfill.

Each repository has its own assessment, evidence, checked commit, next check,
linked session, PR and status history. Analysis checks lockfiles, transitive
packages, base images, bundled servers, enabled modules, configuration and
protocols across proxy hops. A patched outer nginx does not establish that an
inner nginx is safe. A source-only assessment cannot prove the deployed image or
runtime configuration: supply image digests, scan timestamps and `nginx -T`
evidence where relevant. `not_affected` needs file evidence and a reason.

The isolated analyst writes `security-assessment.json`. The runner checks the
schema and binds its commit SHA to the trusted checkout baseline. A report cannot
claim `resolved`. Outcomes are `not_affected`, `awaiting_upstream`, `fix_available`
or `action_required`. No patch does **not** mean no incident. The report may
recommend mitigation, disabling a component or shutting down a system, with scope,
impact and recovery conditions. These are operator recommendations only.

Waiting and action-required assessments run again every 6 hours. Not-affected
assessments run daily. Changed advisories invalidate completed assessments. The
runner fetches current GitHub release metadata for the upstream repositories in
the intake/report, and refreshes GitHub advisory patch ranges before each run.
An upstream API failure is supplied as missing evidence, never as proof of safety.
The session has no general Internet access; paste vendor facts into manual intake
when the vendor does not expose a GitHub release or advisory.
Any Logos Admin can submit the same advisory ID to update its evidence, including
incidents originally reported by a feed or another admin. Manual incident fields
then take precedence over feed refreshes; confirmed exploitation and image scans
can still add evidence. Resolution records the incident revision confirmed by
the admin, so only evidence received after confirmation reopens that assessment.

A verified patched release queues a separate fix session. The normal isolated
verification and trusted finalizer produce the PR, without merging or deploying.
A failed verifier can produce a draft, which remains a failed assessment with its
PR link. A merged PR moves to `awaiting_deployment`; an admin must confirm the
actual deployment or completed mitigation and record evidence to resolve it.
A closed, unmerged PR requires action. Failed/cancelled assessments stay visible
until an admin requests a recheck or new advisory evidence arrives.

Configuration (also passed through `docker-compose.yaml`):

| Variable | Default | Purpose |
|---|---|---|
| `LOGOS_AGENT_SECURITY_ENABLED` | `true` | Run incident assessment and reconciliation. |
| `LOGOS_AGENT_SECURITY_FEEDS_ENABLED` | `true` | Poll GitHub and CISA. Manual intake still works when disabled. |

The existing runner pause/drain controls and capacity limits govern security
sessions. Turning off the security poller does not cancel sessions already queued;
use the runner controls to stop execution. The API records incoming incidents
while polling is disabled. The dashboard displays the latest 500 incidents.

### Scanner evidence

`POST /api/agent/security/scans/trivy` accepts a Logos Admin bearer token and:

```json
{
  "repository_id": 1,
  "image_digest": "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
  "scanned_at": "2026-11-18T10:00:00Z",
  "report": { "Results": [] }
}
```

`report` is the JSON from `trivy image --format json <image@sha256:digest>`.
Run the scanner in your own CI or inventory service. No scanner is installed by
Logos. Only critical findings are imported automatically; lower-severity findings
need a manually justified incident. Empty `FixedVersion` is retained. Findings
remain tied to the repository, digest and scan time, and fresh evidence causes a
new assessment. A scan is an observation, not a claim about the deployed image.
Do not use `--ignore-unfixed`: that removes the incidents that need containment.
A scan with no findings does not automatically close previous incidents.

Fleet imports keep the full report's findings and the original Trivy targets.
For OS packages on the same immutable image, the assessment compares the
distribution and version across direct registry scans and CycloneDX reports
named `<image-id>.cdx.json`. Switching between these sources alone keeps the
rating and any override. Changed package paths, fixes, exposure, or additional
images still require a new assessment. A failed assessment remains eligible
for its separate retry after six hours.

The fleet poller fills available queue slots with `CRITICAL` findings first.
It uses the highest severity across all current hosts and images for each
advisory, package and installed version. Critical batches get priority 90,
other fleet batches 75. At each sync an existing automatic batch with any
critical finding gets the higher priority too. Manual queue moves, running
sessions, capacity limits and the retry delay still apply.

Apt update lists can supply patch availability, but cannot cover every unfixed
issue. debsecan/Trivy, Trivy Operator, OpenCVE and Dependency-Track can feed
manually normalized incidents through `/security/incidents`. Native adapters,
SBOM generation, VEX import/export, host inventories, scanner deployment and
Renovate configuration are outside this service. Do not treat an unverified VEX
statement or a missing package name as sufficient `not_affected` evidence.

The PostgreSQL lifecycle test uses a temporary schema:

```bash
# Run from the repository root with a dedicated test database.
export LOGOS_AGENT_SECURITY_SCHEMA="$(mktemp)"
python3 benchmarks/agent_security/replay.py --write-schema "$LOGOS_AGENT_SECURITY_SCHEMA"
export LOGOS_AGENT_TEST_DSN='postgresql://postgres@localhost:5432/security_tests?sslmode=disable'
(cd logos-agent/go && go test -mod=readonly -race -count=1 ./...)
```
