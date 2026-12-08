# logos-webservice

Spring Boot service that handles all management REST APIs for the Logos LLM platform. It runs alongside the Python `logos-orchestrator` - Traefik routes frontend traffic to this service at priority 200, overriding the Python routes at priority 100.

## Architecture overview

```
Browser / logos-ui / API clients
      │
  Traefik :8080
      ├── /v1/*, /openai/*, /jobs/*             → logos-gateway (priority 100)
      │                                            cloud named-model → Azure/OpenAI directly
      │                                            local / mixed → reverse-proxy to orchestrator
      ├── /api/me, /api/users, /api/teams      → logos-webservice (priority 200, strip /api)
      ├── /api/public/stats?days=…              → logos-webservice (priority 200, strip /api;
      │                                            opted-in teams only; default days=30)
      ├── /api/logosdb/*                        → logos-webservice (priority 200, strip /api)
      ├── /api/admin/*                          → logos-webservice (priority 200, strip /api)
      ├── /api/ws/stats, /api/ws/stats/v2       → logos-webservice (priority 200, strip /api)
      └── /docs/*, /metrics/*, logosnode admin  → logos-orchestrator (Python)
```

Spring sees management paths **without** the `/api` prefix (Traefik strips it). Inference paths (`/v1`, …) keep their public prefix. The database is shared with the Python service — schema is managed by Liquibase.

## Prerequisites

| Tool | Version |
|------|---------|
| Java | 25 |
| Maven | 3.9+ |
| Docker + Docker Compose | any recent |
| PostgreSQL | 17 (provided by Docker) |

## Running in Docker (recommended)

From the repo root:

```bash
docker compose -f docker-compose.dev.yaml up --build
```

The service starts on port `18082` (direct) and is reachable through Traefik on port `18081` at `/api/*`.

The amd64 runtime image installs Git and SSH through the kernel.org mirror of
Ubuntu's signed release and security archives. Ubuntu signature verification
remains enabled. ARM64 retains the Ubuntu ports repositories.

## Running locally (outside Docker)

Start the database first:

```bash
docker compose -f docker-compose.dev.yaml up logos-db
```

Then run the Spring app:

```bash
cd logos-webservice
mvn spring-boot:run
```

The app starts on `http://localhost:8081`. Set environment variables to override the defaults:

| Variable | Default | Description |
|----------|---------|-------------|
| `DB_HOST` | `localhost` | PostgreSQL hostname |
| `DB_PORT` | `5432` | PostgreSQL port |
| `DB_NAME` | `logosdb` | Database name |
| `DB_USER` | `postgres` | DB username |
| `DB_PASSWORD` | `root` | DB password |

## Running tests

Tests use Testcontainers — Docker must be running. No external database needed.

```bash
# Run all tests
mvn test -pl logos-webservice

# Run a single test class
mvn test -pl logos-webservice -Dtest=UserControllerTest

# Compile only (fast check)
mvn compile -pl logos-webservice -q
```

Test resources live in `src/test/resources/sql/`: `seed-*.sql` files insert test data before each test, `cleanup-*.sql` files remove it after.

## Package structure

```
src/main/java/.../logoswebservice/
├── auth/
│   ├── AuthContext.java          — record(keyValue, apiKeyId, keyName, keyType, teamId, userId, role)
│   ├── AuthInterceptor.java      — reads X-API-Key header, populates AuthContext per request
│   └── WebConfig.java            — registers AuthInterceptor
├── common/
│   ├── GlobalExceptionHandler.java — @RestControllerAdvice for common error responses
│   └── JacksonConfig.java          — Jackson serialization settings
├── identity/                     — /me, /users/*, /teams/*, /admin/api-keys/*
├── configuration/                — /logosdb/models, providers, policies; /admin/permissions
├── admin/                        — /logosdb/export, /logosdb/import
├── notifications/                — /me/notifications/*, /internal/notifications (event store, fan-out, channels)
├── operations/                   — /logosdb/stats, billing, request logs, VRAM
└── websocket/                    — /ws/stats (v1) and /ws/stats/v2
```

Each domain follows the same structure:

```
<domain>/
├── controller/   — @RestController, injects AuthContext and service
├── service/      — business logic, uses JPA repositories + JdbcTemplate
├── repository/   — Spring Data JPA interfaces
├── entity/       — @Entity classes (JPA, ddl-auto=validate — never auto-creates tables)
└── dto/          — request/response POJOs
```

Note: not every domain has all layers — `admin/` only has a controller and service (no entities or repositories of its own), and `common/` has no sub-packages.

## Authentication

Every request must include a valid `X-API-Key` header. `AuthInterceptor` looks up the key in the database and stores an `AuthContext` record as a request attribute. Controllers access it via:

```java
@RequestAttribute("authContext") AuthContext auth
```

Roles (lowest to highest): `app_developer` → `app_admin` → `logos_admin`.

The deployments API (`/deployments`) is for `logos_admin`. On a Logos with
`logos.deployments.protect=false` (`LOGOS_DEPLOYMENTS_PROTECTED`, Dev and Test),
`app_admin` and `app_developer` may also use the endpoints of the page: overview,
builds, check, plans, start and abandon. The deployer endpoints and their keys
stay `logos_admin`. `DeploymentAccess` holds the rule, and `GET /me` returns it as
`can_deploy`. Each plan has `can_abandon`: it runs, and the caller started it or
is a `logos_admin`.

WebSocket connections authenticate via the same `X-API-Key` query parameter or header, handled by `WebSocketAuthInterceptor`.

## Schema changes (Liquibase)

**Never edit `db/init.sql` or add files to `db/migrations/`.** Those are the old Python-era migration system.

To change the schema:

1. Create a new XML changeset file:
   `src/main/resources/liquibase/changelog/001_your_change.xml`

2. Register it in `master.xml`:
   ```xml
   <include file="liquibase/changelog/001_your_change.xml"/>
   ```

3. Liquibase runs on startup and applies unapplied changesets automatically.

Example changeset:

```xml
<?xml version="1.0" encoding="UTF-8"?>
<databaseChangeLog xmlns="http://www.liquibase.org/xml/ns/dbchangelog"
    xmlns:xsi="http://www.w3.org/2001/XMLSchema-instance"
    xsi:schemaLocation="http://www.liquibase.org/xml/ns/dbchangelog
        http://www.liquibase.org/xml/ns/dbchangelog/dbchangelog-latest.xsd">

    <changeSet id="001" author="logos">
        <addColumn tableName="users">
            <column name="display_name" type="VARCHAR(255)"/>
        </addColumn>
    </changeSet>
</databaseChangeLog>
```

## Public stats (`GET /public/stats`)

Unauthenticated aggregates for the `/usage` page. Rate-limited per source IP, and
cached per window for `logos.public-stats.cache-ttl` (default `PT30M`, `0s`
turns the cache off). The hourly chart uses one delayed four-week release
for all windows.

Query parameter `days` (default `30`): `7`, `30`, `90`, `365`, or `all`. Applied to
every request-derived figure (per-team, key type, lane, active students, average).

**Totals stay consistent with what is shown:** only teams with
`teams.show_on_public_stats = true` (set in team settings) appear by name, and
their traffic alone feeds `successful_requests`, the key-type and lane splits,
and the active-student count. Non-selected teams are never named and never
folded into those totals. `teams` is the count of opted-in teams (including
those with no traffic in the window). `students` are distinct active users with
role `app_developer` (admins count as staff) who made at least one successful
request on an opted-in team inside the window.

Every request figure — the totals above and the usage figures below — comes
from one pass over the successful `log_entry` rows of the opted-in teams, ranged
on `timestamp_request`, so they all count the same requests:

| Field | Window | Meaning |
|-------|--------|---------|
| `tokens`, `local_cloud_tokens` | `days` | Tokens of successful requests, total and by lane. |
| `active_persons`, `active_teams` | `days` | People (any role) and teams with a successful request. |
| `usage_per_person`, `usage_per_team` | `days` | Median and 90th percentile of requests, tokens and active days. Per-person values are `null` (`suppressed: true`) below five active people. |
| `categories` | `days` | Requests, tokens and active teams per `teams.public_category` (free text set in team settings; `null` = uncategorized). |
| `models` | `days` | Top models (`all`, `local`, `cloud`) by requests, with tokens; the tail is one `other` row. |
| `regular_activity` | last 4 complete weeks | People and teams active in at least 3 / all 4 weeks. |
| `monthly` | all time | Active teams, people, students, requests, tokens and Logos Agent sessions per UTC month. |
| `agent` | `days` | Logos Agent sessions, distinct starters, successes and pull requests. |

## Adding a new endpoint

1. **Add a controller** in the appropriate domain's `controller/` package — annotate with `@RestController`, inject `AuthContext` via `@RequestAttribute`.
2. **Add a service** in `service/` with the business logic.
3. **Add a Traefik route** in `docker-compose.dev.yaml` if the path prefix isn't already covered (check the `logos-webservice` labels block).
4. **Add a test** — `@SpringBootTest @Import(TestContainersConfig.class)` for integration tests with a real DB; `@WebMvcTest` for controller-layer tests with a mocked service.
5. **Add SQL seed/cleanup** in `src/test/resources/sql/` if the test needs data.

## Audit log

Logos admins can open **Audit Log** in the navigation or use a team’s
**View permission history** action on the Teams page. Both open the same page;
the team action selects its team filter. The page lists the permission changes
and the deployments of this environment in one history, newest first. The old
address `/permission-audit-log` redirects to `/audit-log` and keeps the filters.
The log records outcomes, so the page shows a deployment that has not ended as
**No outcome yet**, not as **Running**.

`GET /api/admin/audit-events` returns this history. Only Logos admins can query
it. It is read-only: no endpoint can edit or delete entries. A permission change
comes from `permission_audit_log`, a deployment of this environment from
`deployment_plans`, and a copy of a deployment of another environment from
`peer_deployments` (see
[Deployments of other environments](#deployments-of-other-environments)). Each
source is read to one entry more than a page and the three are merged, so a page
costs three short queries. The order is time (newest first), then permission
changes, then deployments of this environment, then copies, then the higher ID
first. A deployment is listed at the time that it started. The `next_cursor` is
`<microseconds since the epoch>-<rank>-<id>` of the last entry of the page, with
the rank 0 for a permission change, 1 for a deployment of this environment (its
number) and 2 for a copy. A client hands it back as it got it.

| Query parameter | Meaning |
| --- | --- |
| `type` | `permission` or `deployment`; omit it for both kinds |
| `source` | `local` for this environment (its permission changes and its deployments), or the host name of another environment for the copies of its deployments; omit it for all. The host names come from `GET /api/admin/audit-events/sources` |
| `team_id` | Team whose grants and key grants to include |
| `api_key_id` | Only this key's explicit grants |
| `model_id` / `provider_id` | Only changes to that target type and ID |
| `from` / `to` | ISO-8601 timestamps with offsets; inclusive start, exclusive end |
| `cursor` | The `next_cursor` of the previous page |
| `limit` | Page size, 1–200; default 50 |

A team, key, model or provider filter names permissions. A deployment has none of
them, so such a filter leaves the deployments out, also with `type=deployment`.
Another environment has no permission changes in this log, so these filters also
leave out every `source` except `local`. A `type`, `source` (blank or longer than
255 characters), time range, cursor or limit that is not valid returns 400. A
`source` that names no environment returns an empty page.
Authenticate with the same Keycloak bearer token as other management APIs.

`GET /api/admin/audit-events/sources` returns `name` and `peers`. `name` is the
name of this environment (`LOGOS_ENVIRONMENT_NAME`, such as Prod) or `null`.
`peers` lists the other environments that this one keeps a copy of, each with `id`
(the host name that is also the `source` of its entries), `name` (from
`LOGOS_AUDIT_PEER_<n>_NAME`, such as Dev, or `null`), `configured` (false if the
settings no longer name it: its copies stay, and it has no name), `last_attempt_at`,
`last_success_at` and `last_error`. An environment that reads none returns an
empty list, and the page then has no source filter.

The response holds `events` and `next_cursor` (`null` on the last page). Each
event has `type`, `occurred_at`, `source` (`local` or the host name of another
environment) and `actor` (`user_id`, `name`, `role`), plus the part of its type:

* `permission`: `id`, team ID/name, scope (`team` or `api_key`) ID/name, target
  (`model` or `provider`) ID/name, `action` (`grant` or `revoke`), and `cause`
  (`direct`, `cascade`, `migration`, or `repair`). The actor name is the current
  name of the user. A change that Logos made itself has the role `system`.
* `deployment`: `id`, `number`, `tag`, `commit`, `build`, `status` (`running`,
  `succeeded`, `failed` or `rolled_back`), `environment`, `environment_name`,
  `failure`, `failed_deployer`, `failure_message`, `abandoned_by`, `finished_at`
  and `link`.
  The actor is the person who started it, with the name that they had at the start;
  it has no role. `commit` is the full hash that the tag names (`<hash>` and
  `pr-<number>-<hash>` tags) and `null` for a release or a moving tag. `build` has
  a `kind` and a `pull_request`: `main` for a commit hash, `pull_request` for
  `pr-<number>-<hash>` (with the number), `release` for a version such as `1.0.2`,
  `moving` for `latest` and `pr-<number>`, and `other` for any other tag.
  `failure`, `failed_deployer` and `failure_message` come from the first step by
  position that failed or was rolled back: the kind of failure that its deployer
  reported (or `timed_out`, which Logos sets for a deployer that went silent), the
  name of the deployer, and the first line of its message, cut to 200 characters.
  They are `null` if no step failed. `abandoned_by` is the person who abandoned the
  plan. `link` is the page of the deployment in the other environment, for a copy
  only. The `id` of a copy is the plan ID in the other environment, and
  `environment` is its host name. `environment_name` is the name that the
  settings of this environment give the environment of the deployment
  (`LOGOS_ENVIRONMENT_NAME` for this one, `LOGOS_AUDIT_PEER_<n>_NAME` for another),
  or `null`: the page then shows the host name. A name only changes the display.
  It never comes from the answer of another environment, and the copies are kept
  under the host name, so a new name changes no history.

### Deployments in the log

`POST /api/deployments/plans` writes the plan that the log lists. The plan keeps
the name and the ID of the person who started it. `environment` is the host name of
this environment, read from `logos.deployments.environment` (`LOGOS_DOMAIN` in
the compose files). An environment deploys only itself, so one log holds one
value. Plans from before changelog 134 have none, and the page says so.

Only the Deployments page and its API create a plan. A deployment that the
GitHub workflows or the command `node-manager deploy` start leaves no plan and
no entry in the log.

The plans and their steps keep their rows when a configuration import replaces
the data. Changelog 134 drops the foreign keys from `deployment_plans` to `users`
and from `deployment_steps` to `deployers`, because `TRUNCATE ... CASCADE` empties
every table that references a truncated table, even through a nullable column. A
deployer that the import removes leaves its steps with an ID that matches no row.
The import still removes the deployer rows themselves, as it did before changelog 134.
The import also sets `initiator_user_id` to `NULL` in every plan: the export brings
the users with their IDs, so after the import an ID can belong to another person.
`initiator` keeps the name. Thus only a `logos_admin` can abandon a plan that
started before the import, and its starter gets no more notifications about it.

### Deployments of other environments

Each environment has its own database, so Prod cannot read the plans of Dev and
Test. Prod asks them instead and keeps a copy (changelog 135). Everything is off
until a token is set.

**Serving.** `GET /api/admin/audit-feed/deployments` (`since`, `cursor`, `limit` up
to 500) lists the plans of this environment, oldest activity first, with `id`,
`number`, `tag`, `status`, `initiator`, `abandoned_by`, `failure`,
`failed_deployer`, `failure_message`, `created_at`, `finished_at` and
`last_activity_at`. The caller is another environment, not a user: it shows
`Authorization: Bearer
<LOGOS_AUDIT_PEER_TOKEN>`, which is not a JWT. So the path has three entries, as
every token endpoint has: `permitAll()` in `SecurityConfig`, an exclusion in
`LogosBearerTokenResolver`, and `excludePathPatterns` in `WebConfig`. The
controller answers 404 to everyone if no token is set (or it is shorter than 24
characters or not a bearer token), and 401 for another token. The comparison of
the tokens takes the same time for any input. The path is under `/admin`, which
Traefik already routes here.

**Reading.** `PeerDeploymentSync` runs every minute (`logos.audit.sync-interval`,
first run after `logos.audit.sync-initial-delay`, both ISO-8601 durations) on its
own single-thread scheduler. For each environment of `LOGOS_AUDIT_PEER_<n>_URL`
and `_TOKEN` it reads up to 50 pages of 200 from the watermark of
`peer_sync_state`, less 5 minutes, and saves each page in a transaction together
with the new watermark. There are two slots (`logos.audit.peers[0]` and `[1]` in
`application.properties`); a third one needs three more lines there and in both
compose files, and a new build. A failure ends the read of that environment,
records a short
message in `last_error` and leaves the others alone. `AuditPeers` checks the values
once at start and leaves a wrong one out with a warning that names only the host.
A token must be a bearer token as RFC 6750 defines it (`A`–`Z`, `a`–`z`, `0`–`9`,
`-._~+/`, and `=` only at the end): the HTTP client of the JDK refuses a line break
or a character outside Latin-1 in a header, and its error quotes the header with
the token. `PeerDeploymentClient` also turns that error into a fixed message
without the token.
A copy holds only what `PeerDeployment.parse` accepts from the answer: other types,
lengths, characters or states are cut or the entry is dropped, and a time in the
future becomes the time of the read.

**What the peer cannot decide.** The `peer` of a copy is the host (with the port)
of the address that this environment reads. It is never a value from the answer,
and neither is the name that the page shows (`LOGOS_AUDIT_PEER_<n>_NAME`, checked
by `AuditPeers`: at most 40 characters, no control characters, and a name that
another environment already has is dropped, so that one environment cannot show up
under the name of another). The client sends the token only over `https` (or
`http` to the same host), follows no redirect and reads at most 2 MB.

**Rewrites.** A copy is unique by `(peer, remote_id)`. What a deployment records at
its start (number, tag, initiator, times) is written once. The outcome (status,
failure, who abandoned it, `finished_at`) follows the other environment at every
read, because a plan that was closed there can change: a deployer that reports
late turns a timeout into a success (`PlanSequencer.refreshAfterLateReport`). An
answer whose `last_activity_at` is older than that of the copy changes nothing:
two replicas of the web service can read one environment at the same time and
save their answers in the wrong order. If
the other environment loses its database, a copy that was running there stays
`running` here.

The copy tables have no foreign keys and no link to `deployment_plans`: nothing
acts on a copy, and the check for a running deployment does not see it. They keep
their rows when a configuration import replaces the data.

### Permission changes

`GET /api/admin/permission-audit-log` still returns the permission history only,
newest ID first, with `before_id` as the cursor. The web application does not use
it any more. Deleted teams and keys stay in the history. The audit table is
excluded from configuration import/export replacement.

Each entry includes `occurred_at`, actor user ID and role, team ID/name, scope
(`team` or `api_key`) ID/name, target (`model` or `provider`) ID/name, `action`
(`grant` or `revoke`), and `cause` (`direct`, `cascade`, `migration`, or `repair`).
IDs and names are snapshots without foreign keys, so deleting a resource does
not erase its history. API-key secrets are never recorded. Team inheritance is
represented by changes to team grants, rather than fabricated per-key changes.

The history begins when changelog 074 is installed. It cannot reconstruct rows
removed by older migrations. To restore access, use the recorded IDs with the
existing permission endpoints; current authorization rules still apply.
Custom key grants stay independent of team defaults. Changing team defaults
does not remove or record revocations for those key grants.

#### Permission changes in data migrations

Postgres triggers record `INSERT`, `DELETE`, `UPDATE` (revoke old, grant new),
and `TRUNCATE` on all four permission tables in the same transaction as the
change. No-op updates and unchanged permission saves produce no entries.
Application mutations set trusted transaction-local actor/cause metadata and
flush Hibernate before changing it. Cascades record `system` with cause
`cascade`; the initiating direct edit retains its user ID and role. The atomic
provider-add endpoint records `repair`.

Future migrations using ordinary permission-table DML need no extra audit
inserts: absent application context, triggers record `system` / `migration`.
Do not disable these triggers or replace/drop the permission tables to rewrite
permissions. Use DML so the old and new grants are recorded. Database cascades
from deleting teams, keys, models or providers preserve their names before the
parent row disappears. Configuration imports also preserve the audit history
and attribute their replacement grants to the importing admin.

## HTTP QUERY searches

The following read-only management endpoints accept HTTP `QUERY` with an
`application/json` body. Existing `POST` requests keep the same behavior.
All paths below are relative to `/api/logosdb` at the public gateway:

- `/latest_requests`, `/request_payloads`, `/request_routing`, `/request_logs`
- `/request_log_stats`, `/request_latency_stats`, `/request_log_scope_options`
- `/billing/team_budget_history`, `/billing/key_budget_history/{teamId}`

```bash
curl --request QUERY 'http://localhost:18081/api/logosdb/latest_requests' \
  --header "Authorization: Bearer $ACCESS_TOKEN" \
  --header 'Content-Type: application/json' \
  --data '{"team_id":42,"limit":25}'
```

The body format and role, team-owner, and per-user restrictions are identical
to the corresponding POST endpoint. Responses retain `Cache-Control: no-store`
because they contain private usage and billing data. `OPTIONS` advertises
`QUERY` in `Allow` and `application/json` in `Accept-Query`. Browser clients
must use an origin in `logos.cors.allowed-origins`.

Write operations and inference endpoints do not accept `QUERY`. Inference
creates billable usage and does not have the safe semantics of a search.

With Spring MVC 7.0, `HttpQueryFilter` adapts QUERY to POST only for methods
marked `@ReadOnlyQuery`, after Spring Security checks the original request.
Normal MVC interceptors, body validation, and method security still run.
Use this marker only on safe, idempotent JSON searches. When upgrading to
Spring Framework 7.1, replace the adapter and markers with native
`RequestMethod.QUERY` mappings alongside the existing POST mappings; retain
the firewall, CORS, discovery, and authorization tests.
