# AGENTS.md — Logos Guide for AI Agents

**Logos** is an LLM Engineering Platform: an intelligent proxy between LLM consumers and multiple LLM providers (self-hosted GPU workers, Azure, OpenAI), with usage logging, billing, central resource management, policy-based model selection, scheduling, GPU capacity planning, and monitoring.

`logos/` is a multi-service directory, not a single project.

## Components

| Directory | Stack | Role |
|-----------|-------|------|
| `logos-orchestrator/` | Python 3.13, FastAPI, `uv` | Local GPU scheduling, automatic model selection, worker routing and request logging. See its own `AGENTS.md`. |
| `logos-webservice/` | Java 25, Spring Boot, Maven | Admin/management REST API. **Owns the Postgres schema** via Liquibase. See its own `AGENTS.md`. |
| `logos-gateway/` | Go | Public inference API for `/v1`, `/v2`, `/openai`, `/jobs` and native inference endpoints, including cloud admission, relay and billing. |
| `logos-ui/` | Angular 22, npm | Web application for teams, keys, models, stats. See its own `AGENTS.md`. |
| `logos-workernode/` | Go (Linux container), Python (vLLM and native macOS worker) | GPU worker-node control plane: vLLM lane lifecycle, calibration, websocket bridge to the orchestrator. See its own `AGENTS.md`. |
| `logos-agent/` | Go, Python | Runs coding agents in isolated containers on spare serving capacity. Go runs the Core APIs, repository pollers, dedicated worker, workspace entrypoint and model relays. The egress proxy uses Python. See its own `AGENTS.md` and `README.md`. |
| `logos-node-manager/` | Go | Handles GPU worker node deployments. See its own `AGENTS.md` and `README.md`. |
| `e2e/` | pytest, Playwright | GPU-less end-to-end suite. See its own `AGENTS.md` and `README.md`. |
| `agent-gateway/`, `rate-limit-gateway/` | nginx | Edge proxies around the agent runner and the orchestrator. |
| `keycloak/` | — | Dev realm seed (`tum-realm.json`); all seeded dev users have password `password`. |
| `db/` | — | Plain `postgres:17` + pg_cron Dockerfile — **no schema here**. |
| `docs/` | Docusaurus | User/admin/developer documentation site. Role-guide screenshot refresh + demo seed: see `docs/AGENTS.md`. |
| `benchmarks/` | Python | Scheduler/throughput benchmarking scripts. |
| `scripts/` | bash | Core-node ops scripts, e.g. `gateway-failover-demo.sh` (see [deployment](docs/deployment.md#failover-verification)). |

## Cross-Cutting Rules (Not Inferable From the Code)

### Schema ownership

The Postgres schema is owned by `logos-webservice` and migrated via Liquibase changelogs in `logos-webservice/src/main/resources/liquibase/changelog/`. A changelog is only applied if it is `<include>`-ed in `master.xml` — a file left out is silently never run. The orchestrator and agent only read/write tables (raw SQL, no migrations); `db/` has no `init.sql`.

### Cloud requests stay in the gateway

An explicitly named cloud model must work with the orchestrator stopped. The public Go gateway owns the cloud request, including provider selection among authorized deployments, spend limits, forwarding, streaming and settlement. The orchestrator owns local GPU scheduling. When the caller leaves the model unspecified or requests a virtual `logos-v*` model, the orchestrator may select and invoke a cloud deployment. This is the deliberate exception. It checks admission for that specific provider only on selection. An idle orchestrator and local inference must not poll cloud limits.

### Entity hierarchy

```text
User (role: app_developer | app_admin | logos_admin)
  └── Team(s), via team_members (is_owner flag)
        └── API Key(s) (key_type: developer | application | service)
              └── Model/Provider access:
                    use_custom_permissions=true  → key's own api_key_*_permissions
                    use_custom_permissions=false → team's team_*_permissions (default)
```

Team permissions are only the **default** that keys with `use_custom_permissions=false` (typically developer keys) inherit — they are **not a ceiling**. A key with custom permissions (typically an application or production key) may hold any model or provider allowed by the team’s mandatory privacy setting, including ones the team default does not contain, and a team owner (`app_admin`) granting that to a key of their own team is intended behavior, not a privilege escalation. Changing team permissions does not prune stored custom key grants; only removing a provider from a key drops that key's models of the provider. A worker marked Reserved is an additional access boundary: even custom keys can only use it if their own team has an explicit provider grant.

The older Process/Profile hierarchy (`process`, `profiles`, `profile_model_permissions`, `model_api_keys` tables) **no longer exists** — never design against it.

### Git workflow (MANDATORY)

- **PR title**: a short, descriptive title that starts with a capital letter — e.g. `Add team management endpoints`.
- Never merge to `main` without a PR. After opening a PR, check `gh pr checks` and fix failures immediately.
- **Every PR that changes the UI must include full-page desktop AND mobile screenshots** in the PR description (never committed to the repo). The exact capture/hosting procedure is the `ui-screenshots` skill (see below).
- **Every PR that changes how a documented page looks** must also refresh the matching committed role-guide PNGs under `docs/static/img/roles/` in that same PR (layout, chrome, empty/error states, sidebar — anything a reader would notice). Follow `docs/AGENTS.md`: one shot per distinct UI state (tabs / steps / modals), no near-duplicate per-role pages, every PNG explained in the flow with UI-consistent names.

### Shared branches (MANDATORY)

A branch that another active session (human or agent) is using to resolve open review findings is **frozen for you**:

- No reverts, no "restore" or "answer the question" commits, no rebases of the branch.
- No force pushes, no branch deletion.
- If a change on that branch is needed: do not push it — comment on the PR or the tracking issue and wait for the active session to apply it.
- The authoritative state is always the latest commit of the active session. When in doubt whether a commit is wanted: do nothing.

Conflicting pushes force manual merge/revert cycles and full CI re-runs, and can leave the PR head in exactly the state a reviewer just rejected.

This section is a behavioral rule, not a technical control — the repository cannot block force pushes or branch deletions on its own. The matching technical enforcement (force pushes and deletion disabled, optionally push access via the rule's `restrictions` field) must be set per branch in the branch-protection settings.

### Conventions

- Avoid the imprecise terms `frontend` and `backend` in comments and documentation — name the actual component (user interface, web application, application server, feature service, data service, infrastructure service).
- Keep comments, docstrings, and test names focused on current behavior and implementation constraints; leave out issue and PR history.
- Never disclose real provider or worker names, hostnames, aliases, or deployment IDs in source, comments, tests, documentation, commits, screenshots, or GitHub issue and PR text or discussions. Use synthetic labels and IDs, including in performance examples.
- Pre-commit hooks (autoflake, isort, black 120 cols, flake8) gate Python code — see `README.md` for setup and manual runs.

### Notifications

- Use a bold title for every notification. Keep the inbox preview under three lines, including its title, and keep destination links visible. Put longer explanations in the details.
- Clicking anywhere on a notification marks it as read for the current user. This includes the title, icon, body, whitespace and destination link. Preserve keyboard access and normal link navigation.
- Keep notifications in the inbox history. Do not offer a cancel or dismiss action. When the underlying condition is resolved, automatically mark the obsolete notification as read for every affected recipient, including users who were offline. For role-bound tasks, completion by one person resolves the task for the role. Opening a notification alone only marks it read for that person.

### Dependencies

- **Do not add dependencies by default.** Before adding one, check that the standard library, the framework already in use, or existing code cannot do the job; keep it only if removing it demonstrably breaks something.
- **Verify existing dependencies too.** When touching a manifest, test whether each entry is still needed (grep imports, runtime `subprocess` calls, Dockerfiles, workflows, then remove it, re-lock, and run the build and tests). Remove what is unused, including transitive security-floor pins nothing needs anymore.
- **Never install anything without an exact version (MANDATORY).** Python environments install from `uv.lock` (`uv sync --locked`) or a hash-pinned `requirements.lock` (`--no-deps --require-hashes`; inputs and locks are regenerated by `scripts/lock-requirements.sh`, whose `--check` runs in CI). base images are pinned by digest, distribution packages (apt) come unpinned from the current archive of that base (the distributions drop superseded versions, and the snapshot archives that keep them failed builds for hours; pin one only for a compatibility reason, with a comment), npm installs use `npm ci` or exact `@version`s, and workflow tool setups (`setup-uv`, `setup-python`, …) name exact versions. `scripts/check-pinned-installs.py` enforces this in pre-commit and the lint job; its `EXEMPT` list holds the few reviewed exceptions.
- **Pin exact versions.** Never use range operators (`^`, `~`, `>=`, `*`) in a manifest or an `overrides` entry; write the specific version (`==1.2.3` in Python, `1.2.3` in `package.json`). Upgrades are explicit edits that re-lock.
- **Keep lock files current.** Re-lock to the latest versions that satisfy the manifest (`uv lock --upgrade`, `npm update`) instead of only editing the manifest, and commit the lock file with it.
- **Watch security alerts.** Check `gh api repos/LogosOSS/Logos/dependabot/alerts?state=open` for the packages you touch, fix them in the same change (upgrade, or an `overrides` entry when a transitive parent caps the version), and say in the PR which alerts remain because no patched release exists.
- **Report every new dependency in the PR description (MANDATORY).** Any PR that adds a direct dependency, a security-floor pin, an `overrides` / `resolutions` entry, a vendored / `file:` package, or a build-system requirement that was not on `main` must include a dedicated **New dependencies** section in the PR body. For each entry list: package name, exact version, manifest path (e.g. `logos-ui/package.json`), and a one-line reason (feature need, peer requirement, or which Dependabot / CVE alert it closes). Bumping an existing pin is not “new”; adding a package or pin that `main` did not declare is. Do not open or merge such a PR without that section.

### Running the full stack

```bash
docker compose -f docker-compose.dev.yaml up --build   # from logos/
cd logos-ui && ng serve                                 # web application on :4200
```

Log in with a seeded Keycloak user (e.g. `tobias.wasner` / `password` — logos admin). See `README.md` for roles and team provisioning.

## Skills

Task-specific playbooks live in `.agents/skills/<name>/SKILL.md`, in the [Agent Skills](https://agentskills.io) format, and are mirrored by a frontmatter-only stub under `.claude/skills/<name>/` because clients scan different directories. Before adding, renaming or removing one, read [`.agents/skills/AGENTS.md`](.agents/skills/AGENTS.md) — it has the mirroring rules. An agent that discovers neither location can read the file directly.

| Skill | Use it for |
|-------|------------|
| [`ui-screenshots`](.agents/skills/ui-screenshots/SKILL.md) | Full-page desktop + mobile screenshots of the web application for PRs and documentation. |
| [`docs/AGENTS.md`](docs/AGENTS.md) | Role-guide PNGs under `docs/static/img/roles/` (committed): principles (no near-duplicate per-role shots; capture tabs/steps/modals; explain every shot), seed, and shot matrix. |
