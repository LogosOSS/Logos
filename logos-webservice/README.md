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
├── notifications/                — /me/notifications/*, event processing, fan-out and channels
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
and the deployments of this environment that changed something in one history,
newest first. Each environment lists only its own deployments. The old address
`/permission-audit-log` redirects to `/audit-log` and keeps the filters.
The log records outcomes, so the page shows a deployment that has not ended as
**No outcome yet**, not as **Running**.

`GET /api/admin/audit-events` returns this history. Only Logos admins can query
it. It is read-only: no endpoint can edit or delete entries. A permission change
comes from `permission_audit_log` and a deployment from `deployment_plans`. Each
kind is read to one entry more than a page and the two are merged, so a page
costs two short queries. The order is time (newest first), then permission
changes before deployments, then the higher ID first. A deployment is listed at
the time that it started. The `next_cursor` is
`<microseconds since the epoch>-<rank>-<id>` of the last entry of the page, with
the rank 0 for a permission change and 1 for a deployment (its number). A client
hands it back as it got it.

| Query parameter | Meaning |
| --- | --- |
| `type` | `permission` or `deployment`; omit it for both kinds |
| `team_id` | Team whose grants and key grants to include |
| `api_key_id` | Only this key's explicit grants |
| `model_id` / `provider_id` | Only changes to that target type and ID |
| `from` / `to` | ISO-8601 timestamps with offsets; inclusive start, exclusive end |
| `cursor` | The `next_cursor` of the previous page |
| `limit` | Page size, 1–200; default 50 |

A team, key, model or provider filter names permissions. A deployment has none of
them, so such a filter leaves the deployments out, also with `type=deployment`.
A `type`, time range, cursor or limit that is not valid returns 400.
Authenticate with the same Keycloak bearer token as other management APIs.

The response holds `events` and `next_cursor` (`null` on the last page). Each
event has `type`, `occurred_at` and `actor` (`user_id`, `name`, `role`), plus the
part of its type:

* `permission`: `id`, team ID/name, scope (`team` or `api_key`) ID/name, target
  (`model` or `provider`) ID/name, `action` (`grant` or `revoke`), and `cause`
  (`direct`, `cascade`, `migration`, or `repair`). The actor name is the name that
  the user had when the change was made. The change stores it
  (`permission_audit_log.actor_name`), so it does not follow the user ID if a
  configuration import gives that ID to another person, or if the user is deleted.
  It is `null` if no name was recorded: a change of the system, or an old change of
  a user who was already gone when the names were first stored. A change that Logos
  made itself has no user and the role `system`.
* `deployment`: `id`, `number`, `tag`, `commit`, `build`, `status` (`running`,
  `succeeded`, `failed` or `rolled_back`), `failure`, `failed_deployer`,
  `failure_message`, `abandoned_by` and `finished_at`.
  The actor is the admin who started it, with the name that they had at the start;
  it has no role. `commit` is the full hash that the tag names (`<hash>` and
  `pr-<number>-<hash>` tags) and `null` for a release or a moving tag. `build` has
  a `kind` and a `pull_request`: `main` for a commit hash, `pull_request` for
  `pr-<number>-<hash>` (with the number), `release` for a version such as `1.0.2`,
  `moving` for `latest` and `pr-<number>`, and `other` for any other tag.
  `failure`, `failed_deployer` and `failure_message` come from the first step by
  position that failed or was rolled back: the kind of failure that its deployer
  reported (or `timed_out`, which Logos sets for a deployer that went silent), the
  name of the deployer, and the first line of its message, cut to 200 characters.
  They are `null` if no step failed. `abandoned_by` is the admin who abandoned the
  plan.

### Deployments in the log

`POST /api/deployments/plans` writes the plan that the log lists. The plan keeps
the name and the ID of the admin who started it.

The log lists a plan only if it changed something (`DeploymentChanges`, one
condition in the deployment query of `AuditEventService`). A plan changed
something if at least one of its steps did:

* a step that ended `succeeded` or `rolled_back` replaced a container;
* a step that ended `failed` counts if its deployer reported the phase
  `swapping`, `verifying` or `rolling_back`. The condition looks for these phases
  in the `events` of the step, which keep the latest phases (the last 60 events).
  So a swap that failed, a new version that failed its checks, a rollback that
  failed, a manager that gave up after the swap and a deployer that went silent
  there are listed;
* a step that ended `unchanged` or `cancelled`, or `failed` before the swap (a
  failed pull, a node that did not drain, an order that a deployer refused, a
  deployer that went silent while it pulled or never took the order), did not.

The condition reads the steps at every request. It needs no column and no
migration, and it also applies to plans from before it existed. A plan that still
runs is listed as soon as one step has changed something, and shows **No outcome
yet** until all steps ended. A plan that changed nothing stays on the page
Deployments (`GET /api/deployments/plans`). The rule lists a little too much rather
than too little: a deployer does not report whether it replaced a container, so a
swap that failed while the old container kept running, and a core that was
already current but failed its health check, are listed.

Only the Deployments page and its API create a plan. A deployment that the
command `node-manager deploy` starts leaves no plan and no entry in the log.

The plans and their steps keep their rows when a configuration import replaces
the data. Changelog 136 drops the foreign keys from `deployment_plans` to `users`
and from `deployment_steps` to `deployers`, because `TRUNCATE ... CASCADE` empties
every table that references a truncated table, even through a nullable column. A
deployer that the import removes leaves its steps with an ID that matches no row.
The import still removes the deployer rows themselves, as it did before changelog 136.
The import also sets `initiator_user_id` to `NULL` in every plan: the export brings
the users with their IDs, so after the import an ID can belong to another person.
`initiator` keeps the name, so the log still names the admin, without an ID.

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
Application mutations set trusted transaction-local actor (ID, role and name)
and cause metadata and flush Hibernate before changing it. The name is read from
`users` once, before the mutation runs, and the triggers store it as it is. They
never read `users` themselves: a configuration import replaces the users before
it changes the permission tables, so a lookup in a trigger would find the people
of the export. Cascades record `system` with cause `cascade`; the initiating
direct edit retains its user ID, role and name. The atomic provider-add endpoint
records `repair`.

A change from before the name was stored has the name that its user had when the
column `actor_name` was added, or none if the user was already gone. That is all
that is known of it.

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

### Notifications from worker activity

The orchestrator authenticates the node manager, checks its lease and report budget, and records the standalone
replacement result in `node_deployment_reports`. An accepted report is durable. Spring processes these reports
every five seconds and consumes each report in the transaction that creates its inbox item. Managed deployment
plans keep their existing single summary.

Spring also reads the existing `benchmark_completion_events` every 15 seconds and marks results delivered in the
same transaction. Spring selects the type, text and recipients for both flows. The event keys stay scoped to
`orchestrator` so retries across an upgrade find the same inbox items. Neither flow needs an internal HTTP
endpoint or a notification secret. Approval handlers resolve shared tasks in Spring through `NotificationService`.
