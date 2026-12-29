# AGENTS.md — docs

Docusaurus site for Logos (user / admin / developer guides, architecture,
deployment, and per-role UI guides). Published by the `Build Logos Documentation`
workflow to https://logososs.github.io/Logos/.

## Commands

```bash
cd docs
npm ci
npm start          # local preview (usually :3000)
npm run build      # production build — must succeed before merging docs PRs
```

Sidebar and top-nav live in `sidebars.ts` and `docusaurus.config.ts`. Doc ids
are path-based (`roles/app-developer`, `developer/architecture`, …).

## Writing style (ASD-STE100)

Write all prose in the docs folder in Simplified Technical English
([ASD-STE100](https://www.asd-ste100.org/), current issue). The goal is text
that a non-native reader understands the first time. These rules apply to
`.md` and `.mdx` pages and to image captions. They do not apply to code,
commands, API paths, config keys or UI labels: copy those exactly.

- **Words.** Use only approved words, in the approved part of speech and
  meaning. One word has one meaning, and one thing has one name: do not
  alternate "key", "token" and "credential" for the same object. Names of
  Logos concepts (team, API key, provider, deployment) and UI labels are
  technical names. Use them as the product does, and do not invent synonyms.
- **Sentence length.** Maximum 20 words in a procedure and 25 words in
  descriptive text. One idea in each sentence.
- **Paragraph length.** Maximum 6 sentences. Start with the topic sentence.
- **Procedures.** Write one instruction in each sentence, in the imperative,
  in the order the reader does the work. Use a numbered list for steps. Put
  a WARNING (risk of injury or data loss) or a CAUTION (risk of damage)
  before the step it applies to, never after.
- **Voice and tense.** Use the active voice. Use only the simple present,
  past and future tenses. Do not use the perfect or progressive tenses.
- **Articles and clarity.** Keep "the", "a" and "an". Do not use a noun
  string of more than three nouns. Use "if ... then" for conditions, and put
  the condition before the action.
- **Do not use** contractions, idioms, slang, humor, "-ing" forms as verbs,
  phrasal verbs with more than one meaning ("set up", "hand over"), or marketing
  words ("simply", "easily", "powerful"). Write "do not", "start", "send".
- **Numbers and units.** Use digits for numbers and put a space before the
  unit (`30 s`, `16 GB`). State a limit or a default as a value, not as
  "large" or "short".
- **Lists and tables.** Use a list for 3 or more parallel items. Use a
  table for comparisons. Write full sentences or noun phrases consistently
  in one list.

Check a page before you commit: split every sentence over the limit, replace
every word you cannot find in the STE dictionary with an approved word or a
defined technical name, and keep the same term for the same thing across the
page. All pages are in STE. Write every new or changed text in STE, and keep
the heading anchors that other pages link to.

## Homepage trailer

The homepage plays `static/video/logos-trailer.mp4` (60 s, 1920×1080, with
music). The source files are in `trailer/`: the animated page, the render
script, the music synthesizer, the screenshot capture script and the 2x
screenshots. Re-render the video after you change the trailer, the music or a
screenshot that the trailer shows. The procedure is in
[`trailer/README.md`](trailer/README.md).

## Images: Required Resolution and Layout

Readers use 2x (Retina) displays. The docs content column is **823 CSS px**
wide at a 1440 px window (with the table of contents); the homepage shows its
diagram and video at up to 1050 px and 960 px. Every image must stay sharp and
readable at that size. These rules apply to every image under `static/`:

| Image | Format | Required size |
|---|---|---|
| UI screenshot (page, tab, dialog) | PNG | Viewport 1440 × 900 CSS px, `deviceScaleFactor: 2` → **2880 px wide**. Never a 1x capture, never upscaled. |
| Cropped screenshot (a panel, a dialog only) | PNG | `deviceScaleFactor: 2`; the PNG is at least **2 × the width it is shown at** (a full-column crop ≥ 1646 px). |
| Mobile screenshot | PNG | Viewport 375 CSS px, `deviceScaleFactor: 2` → 750 px wide. |
| Architecture / UML diagram | SVG only, generated | Smallest text ≥ **10 px when shown 823 px wide**: font size ≥ 10 × viewBox width / 823 (`generate.py` derives it). No raster diagrams, no hand-exported drawio files. |
| Logo, favicon | SVG | `static/img/logos-logo.svg` (identical to `logos-ui/public/favicon.svg`). |
| Homepage trailer | MP4 | 1920 × 1080, frames rendered at 2x (see `trailer/README.md`). |

Diagrams must not have layout defects: no text on text, no line or arrow
through text, no box, frame, icon or interface ball cutting through text, no
text outside the drawing. Check every diagram after a change:

```bash
python3 static/img/system-design/generate.py   # from docs/ or the repository root
NODE_PATH=../logos-ui/node_modules node static/img/system-design/check-diagrams.cjs   # from docs/
```

`check-diagrams.cjs` fails on each of these defects and on text that is too
small. Also look at each changed diagram at 823 px: the checker does not judge
whether the picture is clear.

### Diagrams

`static/img/system-design/generate.py` makes all architecture diagrams:
`top-level.svg` (UML component diagram, also on the homepage and in the root
README), `deployment.svg`, `data-model.svg`, `request-flow.svg` and
`../architecture.svg` (request routing and replication, on
`developer/architecture.mdx`). Edit the script, not the SVG. Name components
after the containers in `docker-compose.yaml` and
`logos-workernode/docker-compose.yml`. Exception: `top-level.svg` uses title-case
names without the `logos-` prefix (Webservice, Orchestrator, Worker Node), and
`developer/system-design.mdx` maps them to the containers in a table. Use UML notation (component, deployment,
class and activity diagrams), white background, one accent colour, and short
labels — not dense boxes. Keep the prose of `developer/system-design.mdx` and
`developer/architecture.mdx` aligned with the diagrams.

## Role-guide screenshots (committed PNGs)

The pages under `roles/` embed shots from `static/img/roles/`. These **are**
committed to the repo (exception to the usual "screenshots only in the PR
description" rule). Whenever the UI for a documented surface changes in a way
that makes a shot stale — empty, wrong route, error banner, outdated chrome —
refresh the matching PNG in the **same PR**. A follow-up docs-only PR is
allowed only when the UI change already merged without a docs update (debt
cleanup); never defer the PNG refresh out of a UI PR that changes how a
documented page looks.

`seed/capture-screenshots.cjs` captures the shot matrix at the required 2x
size (see the comment at its top for the seed steps and the run command). It
skips shots that the screenshots stack cannot produce and keeps their old PNG.

Capture technique (unlock `.main-content` scroll, wait for non-skeleton
content, force light theme, use `localhost` not `127.0.0.1`) is the
[`ui-screenshots`](../.agents/skills/ui-screenshots/SKILL.md) skill. Do **not**
gist-host role docs shots — overwrite the files under `static/img/roles/`
directly. Desktop viewport only (1440×900 CSS px at `deviceScaleFactor: 2`,
see "Images: Required Resolution and Layout"); no mobile variants for role
docs.

### Principles (what to shoot and how to write)

Role guides explain **flows**, not a gallery of near-identical full pages.

1. **One shot per distinct UI state — never per role when the UI is the same.**
   If two roles see the same page (same tabs, same form, same wizard), capture
   it **once** and link other roles to that section. Do **not** keep
   `logos-admin-foo.png` / `app-admin-foo.png` / `app-developer-foo.png` that
   differ only by the sidebar role badge or the API-key dropdown value.
   Existing examples: AI Tools (six wizard steps), Batches (one page), Team
   detail (one tab walkthrough + Logos-Admin-only Providers).

2. **Do shoot every meaningful state of a flow.** Prefer depth over
   duplication. For a documented feature, capture and explain:
   - each **wizard / stepper** step
   - each **tab** on a detail view
   - each important **modal / dialog** (create, edit, confirm, reveal-once
     secrets, …)
   - other distinct panes the reader must understand (empty vs filled only
     when the empty state is part of the product story — seeded happy-path
     shots are the default)

3. **Every committed PNG must appear in the docs.** No orphan files under
   `static/img/roles/`. If you add a shot, name it in the shot matrix below
   **and** embed it next to the prose that explains that state. If you remove
   a shot from the guide, delete the PNG in the same change.

4. **Explain the flow thoroughly.** Prose + screenshots walk the reader
   through the task in order (what this step is for → what to click / enter
   → what happens next). Do not dump a page shot with a one-line caption and
   move on when the UI has multiple steps, tabs, or dialogs.

5. **Name concepts consistently.** Use the same labels the UI shows
   (tab titles, button text, field labels, role names like `Logos Admin` /
   `App Admin` / `App Developer`, entities like **Application Keys**,
   **My Workspace**, **Batches**). File names should mirror those concepts
   (`team-detail-application-keys.png`, `ai-tools-step-connect.png`), not
   invent synonyms (`api-keys` vs `application-keys`, `coding-tools` vs
   `ai-tools`).

When a surface is role-specific (different columns, extra tabs, admin-only
actions), keep a **role-prefixed** list/page shot for that role. When only a
slice differs (e.g. Providers on team detail), document the shared flow once
and add the extra shot only where that role is explained.

### When to refresh

- UI layout / labels / sidebar sections for a documented page changed.
- A review says the shot is empty, wrong page, error page, or role-mismatched.
- After merging large UI work into `main`, before a docs release.
- A new modal, tab, or wizard step is part of a documented flow — add a shot
  and prose for it; do not leave it undescribed.

### Stack

Prefer the throwaway parallel stack so a normal `docker-compose.dev.yaml`
session can keep running:

```bash
# from logos/
docker compose -f docker-compose.screenshots.yaml --project-name logos-doks up -d --build

# UI proxies /api → webservice :19082 (no Traefik in this compose):
cat > /tmp/logos-doks-proxy.conf.json <<'EOF'
{"/api": {"target": "http://127.0.0.1:19082", "secure": false, "changeOrigin": true, "pathRewrite": {"^/api": ""}, "ws": true, "logLevel": "warn"}}
EOF
cd logos-ui && ng serve --port 4300 --proxy-config /tmp/logos-doks-proxy.conf.json
```

Open **`http://localhost:4300/`** (CORS allowlist includes that origin). Keycloak
is on `:18085`, DB on `127.0.0.1:15432`. Tear down with
`docker compose -f docker-compose.screenshots.yaml --project-name logos-doks down -v`
when finished.

The screenshots stack does not run the agent runner, so the capture script
skips the Agent Sessions shots unless you name them. For these
shots, serve the `logos-agent` API against `doks-db` (`DB_PORT=15432`)
without its scheduler, because the scheduler starts the seeded sessions. Add a
`/api/agent` entry (path rewrite to `/`) before `/api` in the proxy
configuration. Set `LOGOS_AGENT_API_KEY` to a key of the team **Logos** that
reaches only the models of **Docs Local Worker**; otherwise the page shows a
model policy error. For the expanded message view, copy `docs/seed/agent-messages.json`
to `<fixture-runner-artifact-root>/<seeded-session-id>/messages.json` for the running
`docs-role-screenshots` session whose task starts with “Fix the flaky login spec”.

For the Security incidents and Fleet security shots, run `logos-agent` with the
poller and runner off, so that nothing queues or changes the seeded rows:

```bash
cd logos-agent/go
LOGOS_AGENT_TRIGGERS_ENABLED=false LOGOS_AGENT_SECURITY_ENABLED=false \
DB_HOST=127.0.0.1 DB_PORT=15432 DB_PASSWORD=root \
KEYCLOAK_JWKS_URI=http://localhost:18085/realms/tum/protocol/openid-connect/certs \
KEYCLOAK_ISSUER_URI=http://localhost:18085/realms/tum \
go run -mod=readonly .
```

Add `"/api/agent": {"target": "http://127.0.0.1:8082", "secure": false, "changeOrigin": true,
"pathRewrite": {"^/api/agent": ""}}` before `/api` in the proxy configuration. Apply the
seeds from the repository root with `PGPASSWORD=root psql -X -v ON_ERROR_STOP=1 -h 127.0.0.1 -p 15432 -U postgres -d logosdb -f <file>`,
first `docs/seed/security-incidents.sql`, then `docs/seed/fleet-security.sql`. The capture of these shots
calls no `docker` command (see the comment at the top of `seed/capture-screenshots.cjs`).
`fleet-security.sql` uses `example.org` hosts and the `CVE-2099-` range only. It also
creates the team `Fleet intake` with a placeholder configuration repository. Start
`logos-agent` with `LOGOS_AGENT_SECURITY_INGEST_TEAM_ID` set to the ID of that team, so
that the top of the Fleet security page names the repository.

For `logos-admin-agent-inference.png`, apply `seed/agent-inference.sql` on the
same disposable database after the standard seed. The fixture selects Cloud
from the registered Logos provider and pins the example queued sessions to it.
It does not require an extra runner setting. Its origin does
not resolve, and the fixture never sends inference. Capture this view separately
from the local runner views.

The ordinary `docker-compose.dev.yaml` + `ng serve` on `:4200` also works; point
`psql` at that stack's DB instead of `15432`.

### Prime with example data (required)

A fresh stack has **no teams, models, usage, batches, or agent sessions**.
Empty / error / skeleton shots are not acceptable. Always prime before
capturing.

1. **Log in once** as each role so Keycloak sync creates the `users` rows
   (password for every seeded account is `password` — see `../README.md`):

   | Username | Logos role | Use for |
   |---|---|---|
   | `tobias.wasner` | `logos_admin` | all `logos-admin-*.png` |
   | `alexandra.szuminska` | `app_admin` | all `app-admin-*.png` |
   | `henriette.huhn` | `app_developer` | all `app-developer-*.png` |

2. **Apply the defined seed** (idempotent; tags demo rows with
   `environment = 'docs-role-screenshots'` and wipes the previous run first):

   ```bash
   # screenshots compose DB:
   docker exec -i doks-db psql -U postgres -d logosdb < docs/seed/role-screenshots.sql

   # or against the normal dev DB container name:
   # docker exec -i <logos-db-container> psql -U postgres -d logosdb < docs/seed/role-screenshots.sql
   ```

   The seed creates: team **Logos** with the three users as members; developer
   + application keys with rate-limit settings; cloud + local-looking
   providers and three models (capabilities, aliases, prices), a team grant on
the alias `local-default`, application-key requests sent with an alias, plus one model
   automatically allowed through Azure only; policies;
   priced `log_entry` rows (billing + statistics + My Workspace usage bars);
   one `in_progress` and one `completed` batch; agent workspaces/sessions;
   the linked repository `docs-example/sample-app` with the coding agent,
   2 allowed network hosts and the comment permission, and 1 session on it;
   and team budget / default rate limits for the team-detail overview. It
   also creates a fourth, catalog-only model (`gpt-4o-mini`), gives it usage,
   and deletes it again — the delete trigger keeps that usage under the
   model's former name, so the statistics shot shows a trash-marked
   deleted-model entry.

3. If the seed aborts with `required Keycloak users missing`, finish step 1
   and re-run. Do **not** invent alternate usernames — the role guides and
   shots assume these three.

4. Soft-refresh the UI (or re-login) after seeding so caches pick up the data.

### Team budget example

On the isolated demo stack, open **Settings** for the seeded **Logos** team.
Set **Monthly Member Budget (USD)** to `0` and select **Save Team Limit**.
For **Default Key Budget (USD)**, select **Unlimited**, then **Save Default Limits**.
Capture **Overview**, **Settings**, **Members**, **Application Keys** and the key permissions dialog with these limits.

### Team access to cloud models

Use the disposable database. Apply `seed/team-cloud-access.sql` after the role seed for
`team-detail-providers.png` and `logos-admin-model-details-access.png`.
The example adds 2 cloud providers for the same model. Only 1 of these providers gives automatic access.
The custom key automatically includes shared local workers and the other cloud provider’s synced models.
The second team uses the local worker. For `team-detail-key-permissions.png`, use the same seed.
The capture selects both options on the default application key and leaves the dialog unsaved.

### Nightly benchmark example

Use the isolated screenshots stack for these images. After the seed, start
`node docs/seed/nightly-worker.mjs` with Node.js 22 or later.
Run the seed from the repository root against the screenshots database on local port 15432.
The optional example uses the original benchmark calculations to reproduce the illustrated values.
Extract their pinned source and environment into a temporary directory for this step.

```bash
docs_ref=$(mktemp -d)
git archive 5316071d447d108f95ff00eb9c80be04de461089 logos-orchestrator/{src/logos/benchmarks,pyproject.toml,uv.lock} | tar -x -C "$docs_ref"
uv sync --locked --project "$docs_ref/logos-orchestrator" --no-install-project --python 3.13.18
docs_seed() {
  LOGOS_DOCS_ENABLED=true LOGOS_DB_URL=postgresql://postgres:root@127.0.0.1:15432/logosdb \
    PYTHONPATH="$docs_ref/logos-orchestrator/src" \
    "$docs_ref/logos-orchestrator/.venv/bin/python" "$@"
}
docs_seed docs/seed/request-workload-example.py
```

The example replaces documentation measurements with a saved request workload.
It adds **Docs Secondary Worker** for the worker selection on this model.
The throughput values remain illustrative. They are not GPU results.
This example worker supplies telemetry for **Docs Local Worker** and
the 3 example models. It reports 24 sequences and a batch-token limit of 8192.
The saved benchmark uses 20 sequences and a batch-token limit of 4096.
The seed adds illustrative baseline and variant measurements for 3 nights.
To show a latency recheck, run the workload seed with `LOGOS_DOCS_LATENCY_RECHECK=true` in the same shell:

```bash
LOGOS_DOCS_LATENCY_RECHECK=true docs_seed docs/seed/request-workload-example.py
```

The first candidate has a higher p95. Its repeat passes the checks against the repeat baseline.
For the completed notification and its linked variants, add the optional example after the workload seed:

```bash
docs_seed docs/seed/baseline-notification.py
```

These are not GPU measurements.
It answers runtime queries and rejects inference and lane changes. Authentication, schedule changes,
parameter plans and dataset previews use the local application services.

Open **llama-3.1-8b-instruct → Performance** as `tobias.wasner`.
Capture **Performance → Overview** with the worker selection, nightly participation, deployed result and timeline.
For the schedule states, select **Docs Local Worker** and open **Edit schedule**.
Capture **Disabled**, select **Enable automatic benchmarks**,
and then capture **Enabled** and the **Disable automatic benchmarks?** confirmation.
Open **Benchmarks** for the manual benchmark setup shots.
The example results are illustrative measurements, not a live GPU benchmark.
For the running status card, run the seed with `LOGOS_DOCS_ACTIVE_BENCHMARK=true` with the same shell function.
This flag adds a status row only. It does not execute inference.
After capture, delete jobs whose `request_payload->>'purpose'` equals `docs-performance-status`.
Disable the schedule after capture and stop the example worker with Ctrl+C.
Then stop the screenshots stack.

### Public hourly load example

Use the disposable screenshot stack. Apply `seed/public-hourly-request-load.sql`
to its database after the role seed. This adds 2 example teams and
requests in the latest publication period. Allow the public stats cache to
refresh before capture. Open `/usage` without signing in. Capture **Average local requests by hour** after the chart appears.
Open **Statistics → Maintenance** as a Logos Admin for the maintenance window and the same hourly chart.
The capture script supplies an example node lease for the 2 lease screenshots.

### Shot matrix

Overwrite exactly these files (path relative to `static/img/roles/`). Shared
flows use a **concept** name (no role prefix); role-only list pages keep the
`logos-admin-` / `app-admin-` / `app-developer-` prefix.

| File | Login as | Route / state | Documented in |
|---|---|---|---|
| `account-settings-menu.png` | any authenticated user | `/settings` — user menu with **Account settings** | `roles/app-developer.md#account-settings` |
| `account-settings-passkeys.png` | same | `/settings` — 2 local test passkeys | same |
| `account-settings-add-passkey.png` | same | `/settings` — **Add passkey** dialog | same |
| `account-settings-remove-passkey.png` | same | `/settings` — **Remove passkey?** confirmation | same |
| `logos-admin-maintenance-window.png` | `tobias.wasner` | `/statistics?tab=maintenance` — daily window and **Typical hourly request load** | `roles/logos-admin.md#maintenance-status` |
| `logos-admin-deployments.png` | `tobias.wasner` | **Deployments**, with the MLX worker in **Deployers** after `seed/deployments.sql` | `roles/logos-admin.md#deployments` |
| `logos-admin-deployments-picker.png` | `tobias.wasner` | **New deployment** with the build list open | `roles/logos-admin.md#start-a-deployment` |
| `logos-admin-deployments-confirm.png` | `tobias.wasner` | Protected deployment confirmation with MLX worker count | `roles/logos-admin.md#start-a-deployment` |
| `logos-admin-deployments-refused.png` | `tobias.wasner` | Protected deployment refusing an older build | `roles/logos-admin.md#start-a-deployment` |
| `logos-admin-deployments-running.png` | `tobias.wasner` | Current deployment with GPU worker draining and MLX worker downloading | `roles/logos-admin.md#follow-a-deployment` |
| `logos-admin-deployment-rolled-back.png` | `tobias.wasner` | **View details** after rollback on a GPU worker and a Mac | `roles/logos-admin.md#read-the-result` |
| `logos-admin-deployer-key.png` | `tobias.wasner` | One-time key for a disposable core deployer | `roles/logos-admin.md#add-a-core-or-agent-worker-deployer` |
| `logos-admin-deployer-agent-worker.png` | `tobias.wasner` | **Deployments → Add a deployer** with **Agent worker** selected | `roles/logos-admin.md#add-a-core-or-agent-worker-deployer` |
| `logos-admin-deployment-detail.png` | `tobias.wasner` | **Deployments → View details**, with completed core, agent and MLX worker verification | `roles/logos-admin.md#read-the-result` |
| `logos-admin-deployment-notification.png` | `tobias.wasner` | `/deployments` — open **Notifications** after applying `seed/deployment-notices.sql` | `roles/logos-admin.md#read-the-notification-of-a-deployment` |
| `logos-admin-node-maintenance.png` | `tobias.wasner` | `/statistics?tab=maintenance` — example node deployment lease | `roles/logos-admin.md#release-a-node-deployment-lease` |
| `logos-admin-node-maintenance-release.png` | `tobias.wasner` | `/statistics?tab=maintenance` — **Release node lease** confirmation | `roles/logos-admin.md#release-a-node-deployment-lease` |
| `logos-admin-statistics.png` | `tobias.wasner` | `/statistics?tab=requests` (the plain route opens **Local Providers**), application-key requests **via mistral-3.2** | `roles/logos-admin.md` |
| `logos-admin-statistics-request-error.png` | `tobias.wasner` | **Requests** filtered to **Error**, with the error message visible and **View content** closed | `roles/logos-admin.md#statistics` |
| `logos-admin-statistics-lanes.png` | `tobias.wasner` | `/statistics` — **Local Providers**, a lane locked (needs a connected worker: the e2e stack, `../e2e`, with a lane loaded) | `roles/logos-admin.md#idle-lanes-and-lane-locks` |
| `logos-admin-statistics-worker-lock.png` | `tobias.wasner` | `/statistics` — **Local Providers**, a worker locked with two lanes (e2e stack; capture the lane panel) | `roles/logos-admin.md#worker-locks` |
| `logos-admin-statistics-parallel-loads.png` | any Logos Admin | `/statistics` — **Local Providers**, 1 worker with 1 locked lane and 2 free GPUs. Use **Load lane** twice for the same model. Capture **Preparing 2 lanes** before the worker reports either copy. | `roles/logos-admin.md#parallel-lane-actions` |
| `logos-admin-statistics-requesters.png` | `tobias.wasner` | `/statistics?tab=requests` — **Requesters** list open | `roles/logos-admin.md` |
| `logos-admin-models.png` | `tobias.wasner` | `/models` | `roles/logos-admin.md` |
| `logos-admin-model-alias-move.png` | `tobias.wasner` | `/models` — **Edit Model** of `mistral-small-3.2-24b`, alias `local-default` entered, **Move here** selected (not saved) | `roles/logos-admin.md#model-aliases` |
| `logos-admin-model-default.png` | `tobias.wasner` | `/models` — **Edit Model** of `mistral-small-3.2-24b`, **Recommended default model** selected, the default moves from `qwen-2.5-72b-instruct` (not saved) | `roles/logos-admin.md#recommended-default-model` |
| `logos-admin-model-alias-remove.png` | `tobias.wasner` | `/models` — **Edit Model** of `llama-3.1-8b-instruct` without `local-default`, **Remove aliases with grants?** (not confirmed) | `roles/logos-admin.md#model-aliases` |
| `model-requests.png` | `tobias.wasner` | **Model requests** tab with a team vote | `roles/logos-admin.md#model-requests` |
| `model-request-license.png` | `tobias.wasner` | **License agreement** with a use policy | `roles/logos-admin.md#model-requests` |
| `model-request-gated.png` | `tobias.wasner` | **Gated model** dialog | `roles/logos-admin.md#model-requests` |
| `logos-admin-nightly-enable.png` | `tobias.wasner` | `/models/<id>/details?tab=performance` — nightly schedule ready to enable | `roles/logos-admin.md#automatic-benchmarks` |
| `logos-admin-nightly-benchmarks.png` | `tobias.wasner` | `/models/<id>/details?tab=performance` — **Overview → Workers → Edit schedule** with nightly runs enabled | `roles/logos-admin.md#automatic-benchmarks` |
| `logos-admin-nightly-automatic-source.png` | `tobias.wasner` | `/models/<id>/details?tab=performance` — automatic recent-user source policy | `roles/logos-admin.md#automatic-benchmarks` |
| `logos-admin-nightly-workload.png` | `tobias.wasner` | `/models/<id>/details?tab=performance` — request dataset form | `roles/logos-admin.md#automatic-benchmarks` |
| `logos-admin-nightly-results.png` | `tobias.wasner` | `/models/<id>/details?tab=performance` — **Workers**, **Currently deployed** and **Timeline** with the three adoption checks | `roles/logos-admin.md#model-benchmarks` |
| `logos-admin-timeline-settings.png` | `tobias.wasner` | **Timeline** — open the info icon above a measurement settings change | `roles/logos-admin.md#model-benchmarks` |
| `logos-admin-benchmark-notification.png` | `tobias.wasner` | Notification inbox — benchmark with captured result link | `roles/logos-admin.md#automatic-benchmarks` |
| `logos-admin-benchmark-notification-details.png` | `tobias.wasner` | Open benchmark notification showing its full message | `roles/logos-admin.md#automatic-benchmarks` |
| `logos-admin-benchmark-baseline-notification.png` | `tobias.wasner` | Completed benchmark notification for a session with no adoption and a linked round baseline | `roles/logos-admin.md#automatic-benchmarks` |
| `logos-admin-benchmark-baseline-variants.png` | `tobias.wasner` | **View benchmark** from a round baseline notification — baseline settings and links to measured variants | `roles/logos-admin.md#automatic-benchmarks` |
| `logos-admin-benchmark-linked-result.png` | `tobias.wasner` | `/models/<id>/details?tab=performance&benchmark=<id>` — benchmark dialog with parameter changes | `roles/logos-admin.md#automatic-benchmarks` |
| `logos-admin-benchmark-latency-recheck.png` | `tobias.wasner` | **Latency recheck** in the candidate dialog after the optional workload seed | `roles/logos-admin.md#model-benchmarks` |
| `logos-admin-benchmark-saved-requests.png` | `tobias.wasner` | `/models/<id>/details?tab=performance` — manual benchmark with a saved request dataset | `roles/logos-admin.md#model-benchmarks` |
| `logos-admin-benchmark-frozen-batch.png` | `tobias.wasner` | `/models/<id>/details?tab=performance` — frozen request batch plan and fixed settings | `roles/logos-admin.md#model-benchmarks` |
| `logos-admin-benchmark-status.png` | `tobias.wasner` | `/models/<id>/details?tab=performance` — illustrative running batch status with progress and stop action | `roles/logos-admin.md#model-benchmarks` |
| `logos-admin-benchmark-window-ended.png` | `tobias.wasner` | `/models/<id>/details?tab=performance` — seed `LOGOS_DOCS_WINDOW_ENDED=true` | `roles/logos-admin.md` |
| `logos-admin-benchmark-confirmation.png` | `tobias.wasner` | `/models/<id>/details?tab=performance` — manual benchmark confirmation dialog | `admin/model-benchmarks.md#confirm-the-start` |
| `logos-admin-benchmark-worker-settings.png` | `tobias.wasner` | `/models/<id>/details?tab=performance` — expanded vLLM controls and worker limits | `admin/model-benchmarks.md` |
| `logos-admin-benchmark-comparison.png` | `tobias.wasner` | `/models/<id>/details?tab=performance` — selected parameter comparison with reference | `roles/logos-admin.md#model-benchmarks` |
| `logos-admin-benchmark-configuration.png` | `tobias.wasner` | `/models/<id>/details?tab=performance` — run details and expanded configuration | `roles/logos-admin.md#model-benchmarks` |
| `logos-admin-benchmark-glossary.png` | `tobias.wasner` | `/models/<id>/details?tab=performance` — glossary groups | `roles/logos-admin.md#model-benchmarks` |
| `logos-admin-nightly-disable.png` | `tobias.wasner` | `/models/<id>/details?tab=performance` — deactivation dialog | `roles/logos-admin.md#automatic-benchmarks` |
| `logos-admin-deployed-configuration.png` | `tobias.wasner` | `/models/<id>/details?tab=performance` — **Currently deployed → Benchmark history** with warning details open | `roles/logos-admin.md#model-benchmarks` |
| `logos-admin-model-request-measurements.png` | `tobias.wasner` | `/models/<id>/details` — **Performance → Request measurements** with two example workers at the same reasoning effort | `roles/logos-admin.md#models` |
| `logos-admin-providers.png` | `tobias.wasner` | `/providers` — two cloud providers with their **Routing order** controls | `roles/logos-admin.md` |
| `logos-admin-provider-connections.png` | `tobias.wasner` | `/providers` — a cloud provider expanded, connected models with their **Batch** labels | `roles/logos-admin.md` |
| `logos-admin-provider-spend-cap.png` | `tobias.wasner` | `/providers` — **Monthly spend cap** editor for an expanded cloud provider | `roles/logos-admin.md#schedule-a-monthly-cloud-spend-cap` |
| `logos-admin-add-provider.png` | `tobias.wasner` | `/providers` — **Add Provider** dialog, cloud provider **anthropic** selected, proposed base URL | `roles/logos-admin.md#add-a-provider` |
| `logos-admin-add-reserved-worker.png` | `tobias.wasner` | `/providers` — **Add Provider** dialog, **Worker Access → Reserved (team opt-in)** | `roles/logos-admin.md#add-a-provider` |
| `logos-admin-edit-cloud-key.png` | `tobias.wasner` | **Edit Provider** for a cloud provider with a configured key | `roles/logos-admin.md#add-a-provider` |
| `logos-admin-rotate-cloud-key.png` | `tobias.wasner` | **Rotate** for a cloud provider, empty **New API key** field | `roles/logos-admin.md#add-a-provider` |
| `logos-admin-remove-cloud-key.png` | `tobias.wasner` | **Remove** confirmation for a cloud provider key | `roles/logos-admin.md#add-a-provider` |
| `logos-admin-rotate-worker-key.png` | `tobias.wasner` | **Rotate** confirmation for a worker node | `roles/logos-admin.md#provision-a-worker-key` |
| `logos-admin-worker-key-created.png` | `tobias.wasner` | **Worker key rotated** with a disposable example key | `roles/logos-admin.md#provision-a-worker-key` |
| `logos-admin-node-models.png` | `tobias.wasner` | `/providers` — the documentation worker expanded: **Node models** list, **Node settings** and **Connect model** | `roles/logos-admin.md` |
| `logos-admin-node-model-view.png` | `tobias.wasner` | `/providers/:id/models?model=llama-3.1-8b-instruct` — the model page in view mode | `roles/logos-admin.md` |
| `logos-admin-node-model-share.png` | `tobias.wasner` | **Share config** on the page of `mistral-small-3.2-24b`: shared, automatic, too-few-GPUs, reserved and removed nodes. The capture supplies example nodes in the answer of `node_config/shares`. | `roles/logos-admin.md#share-a-configuration-with-other-nodes` |
| `logos-admin-node-model-edit.png` | `tobias.wasner` | the same page after **Edit model settings**: TP tiles, KV cache, context, **Advanced settings** | `roles/logos-admin.md` |
| `logos-admin-node-model-calibrate.png` | `tobias.wasner` | the page of `mistral-small-3.2-24b`: **Calibration settings** with **Calibrate model** | `roles/logos-admin.md` |
| `logos-admin-node-model-lane-report.png` | `tobias.wasner` | Configured model with a row expanded under **Running lanes** | `roles/logos-admin.md` |
| `logos-admin-node-model-field-help.png` | `tobias.wasner` | **Edit model settings → All engine settings** filtered to **Speculative decoding** | `roles/logos-admin.md#edit-the-configuration-of-a-model` |
| `logos-admin-node-model-edit-settings.png` | `tobias.wasner` | **Edit model settings** on the uncalibrated model page | `roles/logos-admin.md#calibrate-a-model` |
| `logos-admin-node-model-unsupported.png` | `tobias.wasner` | **Calibration not supported** on the model page, with **Open the error report** and **Retry calibration**. The capture supplies an example failure in the node insights response. | `roles/logos-admin.md#calibrate-a-model` |
| `logos-admin-node-connect-model.png` | `tobias.wasner` | the **Connect model** dialog, **Model** list open with the search `qwen4`; the capture adds example catalog models to the answer of `get_models` | `roles/logos-admin.md` |
| `logos-admin-node-settings.png` | `tobias.wasner` | `/providers/:id/node-settings` — all cards of a CUDA worker, from **Placement** to **Node care**. A Metal worker also shows **Apple Silicon (Metal)** and hides the CUDA-only settings. | `roles/logos-admin.md` |
| `logos-admin-billing.png` | `tobias.wasner` | `/billing` | `roles/logos-admin.md` |
| `logos-admin-cloud-billing-notifications.png` | `tobias.wasner` | `/billing` — open **Notifications** after applying `seed/billing-notices.sql` and allowing the webservice to publish the notices | `roles/logos-admin.md#cloud-billing-notifications` |
| `logos-admin-user-management.png` | `tobias.wasner` | `/user-management` | `roles/logos-admin.md` |
| `logos-admin-team-management.png` | `tobias.wasner` | `/team-management` | `roles/logos-admin.md` |
| `logos-admin-audit-log.png` | `tobias.wasner` | `/audit-log` | `roles/logos-admin.md#audit-log` |
| `logos-admin-new-team.png` | `tobias.wasner` | `/team-management` — **New Team** dialog, EU processing and a searched owner selected | `roles/logos-admin.md#team-privacy` |
| `logos-admin-security-incidents.png` | `tobias.wasner` | `/agents/security/incidents` — all statuses; `seed/security-incidents.sql` after the role seed | `roles/logos-admin.md#security-incidents` |
| `logos-admin-security-repositories.png` | `tobias.wasner` | `/agents/security/incidents` — Monitored repositories expanded; `seed/security-incidents.sql` after the role seed | `roles/logos-admin.md#security-incidents` |
| `logos-admin-security-intake.png` | `tobias.wasner` | `/agents/security/incidents` — Report an important incident expanded; `seed/security-incidents.sql` after the role seed | `roles/logos-admin.md#security-incidents` |
| `logos-admin-security-evidence.png` | `tobias.wasner` | `/agents/security/incidents` — Evidence & history expanded; `seed/security-incidents.sql` after the role seed | `roles/logos-admin.md#security-incidents` |
| `logos-admin-security-confirm.png` | `tobias.wasner` | `/agents/security/incidents` — Confirm resolved form; `seed/security-incidents.sql` after the role seed | `roles/logos-admin.md#security-incidents` |
| `logos-admin-fleet-security.png` | `tobias.wasner` | `/agents/security` — class totals, **Critical hosts**, collapsed classes; `seed/fleet-security.sql` (needs the agent runner API on `/api/agent`) | `roles/logos-admin.md#fleet-security` |
| `logos-admin-fleet-host.png` | `tobias.wasner` | `/agents/security` — host `web02.example.org` expanded with the **Host OS** row and the container rows, all collapsed; `seed/fleet-security.sql` | `roles/logos-admin.md#read-a-host` |
| `logos-admin-fleet-question.png` | `tobias.wasner` | `/agents/security` — the rows of host `web02.example.org` expanded, finding `CVE-2099-2001` expanded, open question with a typed answer, override form; `seed/fleet-security.sql` | `roles/logos-admin.md#answer-a-question` |
| `logos-admin-fleet-facts.png` | `tobias.wasner` | `/agents/security` — **Standing facts** opened with the seeded facts (one matching no host), the form filled for a new fact; `seed/fleet-security.sql` | `roles/logos-admin.md#keep-standing-facts` |
| `logos-admin-agents.png` | `tobias.wasner` | `/agents` — current RAM, observed peak, and container limit (needs the agent runner API on `/api/agent`) | `roles/logos-admin.md#agent-sessions` |
| `logos-admin-agent-inference.png` | `tobias.wasner` | `/agents` — **Cloud admission** and **Model inference** with the example cloud gateway active (separate synthetic seed) | `roles/logos-admin.md#choose-a-model-for-new-sessions` |
| `logos-admin-agents-messages.png` | `tobias.wasner` | An open session with **Agent messages** expanded and the **Diagnostic log** collapsed | `roles/logos-admin.md#agent-sessions` |
| `logos-admin-agents-new-session.png` | `tobias.wasner` | `/agents` — **New session**, **Repository** `docs-example/sample-app (develop)` selected (needs the agent runner API on `/api/agent`) | `roles/logos-admin.md#start-a-session` |
| `logos-admin-my-workspace.png` | `tobias.wasner` | `/my-workspace` | `roles/logos-admin.md` |
| `public-stats-hourly-load.png` | no sign-in | `/usage` — **Average local requests by hour**, with `seed/public-hourly-request-load.sql` applied | `roles/app-admin.md#settings` |
| `app-admin-models.png` | `alexandra.szuminska` | `/models` | `roles/app-admin.md` |
| `app-admin-user-management.png` | `alexandra.szuminska` | `/user-management` | `roles/app-admin.md` |
| `app-admin-user-created.png` | `alexandra.szuminska` | **Users → New User → User Created!**, with a team | `roles/app-admin.md#users` |
| `app-admin-team-management.png` | `alexandra.szuminska` | `/team-management` | `roles/app-admin.md` |
| `team-detail-overview.png` | owner or `logos_admin` | `/teams/<id>` — **Overview** | `roles/app-admin.md#teams` |
| `team-members-csv.png` | `alexandra.szuminska` | **Members → Import CSV**, file mapped and existing team selected | `roles/app-admin.md#members` |
| `team-detail-members.png` | same | `/teams/<id>` — **Members** | same |
| `team-add-member.png` | same | **Members → Add Member** with a full email address | same |
| `team-add-owner.png` | same | **Members → Add Owner** with a full email address | same |
| `team-detail-key-permissions.png` | team owner | **Application Keys → Edit key → Override Team Permissions** with automatic cloud and local access and an individual model | same |
| `team-detail-application-keys.png` | owner or `logos_admin` | `/teams/<id>` — **Application Keys**, **Show permissions** for a default key | same |
| `team-detail-repositories.png` | owner or `logos_admin` | `/teams/<id>` — **Repositories** | same |
| `team-detail-repository-agent.png` | same | `/teams/<id>` — **Repositories → Edit**, coding agent enabled and automatic workflow analysis off | `roles/app-admin.md#enable-the-coding-agent` |
| `team-detail-workflows.png` | owner or `logos_admin` | `/teams/<id>` — **Workflows** | same |
| `team-detail-models.png` | owner or `logos_admin` | `/teams/<id>` — **Models**, full page with **Auto-Allowed Models** (the synced model of the role seed), **Aliases** (`local-default` granted) and the **Model requests** section | `roles/app-admin.md#models` |
| `team-detail-models-requests-license.png` | `alexandra.szuminska` (owner) | **License agreement** of an open model request | `roles/app-admin.md#model-requests` |
| `team-detail-activity.png` | owner or `logos_admin` | `/teams/<id>` — **Activity**, one requester selected by name | same |
| `team-detail-cloud-usage.png` | owner or `logos_admin` | `/teams/<id>` — **Cloud Usage** | same |
| `team-detail-settings.png` | owner or `logos_admin` | `/teams/<id>` — **Settings** | same |
| `team-detail-providers.png` | `tobias.wasner` (`logos_admin` only) | `/teams/<id>` — **Providers** | `roles/logos-admin.md#teams` |
| `logos-admin-model-details-access.png` | `tobias.wasner` (`logos_admin` only) | `/models/<id>/details?tab=access` — **Access**, with the Auto-allowed provider label | `roles/logos-admin.md#access` |
| `app-admin-my-workspace.png` | `alexandra.szuminska` | `/my-workspace` | `roles/app-admin.md` |
| `batches.png` | `alexandra.szuminska` | `/batches` — sample file loaded, cost estimates and warning visible | `roles/app-admin.md#batches` (Logos Admin links) |
| `app-developer-models.png` | `henriette.huhn` | `/models` | `roles/app-developer.md` |
| `app-developer-my-workspace.png` | `henriette.huhn` | `/my-workspace` | `roles/app-developer.md` |
| `my-workspace-logging-choice.png` | `henriette.huhn` | `/my-workspace` — **Expand models** on the **Logos** developer key, before a logging choice | `roles/app-developer.md#choose-a-logging-level` |
| `app-developer-my-workspace-budget.png` | `henriette.huhn` | `/my-workspace` — exhausted cloud budget, available models expanded | `roles/app-developer.md#my-workspace` |
| `ai-tools-step-tool.png` | any role with a key | `/ai-tools` — step **Tool** | `roles/app-developer.md#ai-tools` |
| `ai-tools-step-team.png` | same (needs **>1** API key) | `/ai-tools` — step **Team** | same |
| `ai-tools-step-model.png` | same | `/ai-tools` — step **Model** | same |
| `ai-tools-step-install.png` | same | `/ai-tools` — step **Install** | same |
| `ai-tools-step-connect.png` | same | `/ai-tools` — step **Connect** | same |
| `ai-tools-step-verify.png` | same | `/ai-tools` — step **Verify** | same |

Shared flows (document once, link from other roles):

- **Account settings** — passkey list, add dialog, and remove confirmation under
  `roles/app-developer.md#account-settings`; App Admin / Logos Admin link there.
  These shots need a local passkey provider and virtual WebAuthn authenticators.
  Use only a throwaway Keycloak account, never a production passkey.
- **Team detail** — tab walkthrough under `roles/app-admin.md#teams`; Logos
  Admin links there and only adds **Providers**.
- **AI Tools** — step walkthrough under `roles/app-developer.md#ai-tools`;
  App Admin / Logos Admin link there. No per-role `*-ai-tools.png`.
- **Batches** — one shot under `roles/app-admin.md#batches`; Logos Admin
  links there. No per-role `*-batches.png`.

### Acceptance before committing PNGs

- Correct route / state (sidebar highlight, active tab, open modal, wizard
  step) matches the filename and the surrounding prose.
- Real rows / KPIs / charts — **no** empty tables, **no** skeleton shimmer,
  **no** error banners (unless documenting that state on purpose).
- Every PNG in `static/img/roles/` is listed in the matrix **and** embedded
  in a role guide; every embedded shot is explained in the flow, not left as
  an unlabeled figure.
- Concept names in prose, headings, alt text, and filenames match the UI.
- Batches: at least one `in_progress` and one `completed` row.
- My Workspace: rate-limit bars show used/limit (not blank).
- Light theme.
- No near-duplicate per-role shots of the same UI state.

### Extending the seed

Edit `seed/role-screenshots.sql` when a new role page or flow state needs demo
entities. Keep it idempotent (wipe `environment = 'docs-role-screenshots'` /
docs-namespaced demo entities first). Prefer looking up Keycloak-synced
`users.id` by username over hard-coded ids. Update this AGENTS.md shot matrix
**and** the matching role-guide prose in the same change.

Prefer the throwaway screenshots compose DB (`doks-db`). The seed only
deletes docs-namespaced providers/policies and models exclusive to those
providers; it does not overwrite budget/limits on a pre-existing team just
because it is named `Logos`.
