# Dedicated agent worker

Each Logos environment has one dedicated Linux Docker engine for agent jobs. Use Docker Engine 26 or later (API 1.45). Core serves the operator API and stores the queue, session status and events in PostgreSQL. The worker runs checkout, workspace, verification, publication and screenshot containers. Its local engine stores their files. GPU inference workers use their existing connection.

## Connection contract

| Setting | Value |
|---|---|
| Core origin | `https://<environment-host>:443` by default. A private Dev ingress can use an explicit HTTPS port. |
| Worker base URL | `LOGOS_AGENT_CORE_URL=https://<environment-host>/api/agent` |
| Protocol | `/worker/v1/` relative to the base URL. Use the same release of Core, worker, gateways and workspace. |
| Authentication on every request | `Authorization: Bearer <worker-key>`, `X-Logos-Environment: dev`, `X-Logos-Worker: dev-agent`, `X-Logos-Installation: <uuid>` |
| Environment | Set `LOGOS_AGENT_ENVIRONMENT` to `dev`, `test` or `prod` on both hosts. Use a separate key per worker and environment. |
| Worker name | Set `LOGOS_AGENT_WORKER_ID`. Use 1–63 ASCII letters, digits, periods, underscores or hyphens. Start with a letter or digit. |
| TLS trust | The worker checks the server certificate and hostname. For a private CA, mount its PEM bundle with the key. Set `LOGOS_AGENT_CA_FILE=/run/secrets/ca.pem`. |
| Availability | The worker sends a heartbeat every 5 s. A ready heartbeat remains valid for 30 s. The queue stays available during an outage. |

Route `/api/agent` to one Core `logos-agent` API process. That process holds pending operator requests until the worker replies. The Java web service can retain its existing replica count.

The first heartbeat binds the installation UUID to the worker name and environment. The worker stores this UUID and the Docker engine ID on `logos_agent_worker_identity`. It also labels an empty local volume, `logos_agent_worker_engine_owner`, with that UUID. Keep both volumes during restart or key rotation. A concurrent installation receives HTTP `409`. Invalid credentials or an incorrect environment receive `401`. A disconnected installation retains its jobs. An expired heartbeat never transfers ownership to a different engine.

Core accepts a new write request for 24 h after its timestamp. The maximum clock difference into the future is 5 min. Core retains committed receipts for at least 48 h. A retry of a known request returns the committed result while its receipt exists. If Core first sees a write after its 24 h window, it returns `409` with `X-Logos-Worker-Error: expired-write`. The runner then restarts and reconciles the durable assignments and container labels before resuming work.

All paths below start with `/api/agent/worker/v1`. The worker initiates each connection. The Core ingress streams requests and responses. Its request body limit is 100 MiB by default. It applies the model traffic rate budget to this prefix. Use a 30 min inactivity timeout or longer on the outer ingress for model responses. Keep the clocks on both hosts synchronized.

| Method and path | Request and result |
|---|---|
| `POST /heartbeat` | Send `ready` and `resources` in JSON. The reply contains pending operator requests, including bounded artifact reads. |
| `POST /store/{operation}` | Send named JSON arguments for an allowed operation. Core atomically assigns a queued session and records the worker name. Session updates carry the outcome and publication details. Writes use `_request_id` (UUID) and `_issued_at` (Unix seconds). A replay returns the stored result. Conflicting reuse returns `409`. |
| `POST /replies/{uuid}?code=<status>` | Return the bytes for an operator request. Core limits the payload for each operation. |
| `POST /volumes/pending` and `POST /volumes/{id}/removed` | Read workspace deletions and acknowledge local volume cleanup. |
| `POST /capacity/snapshot` | Return the Core scheduler snapshot for admission. |
| `/model/local/v1/...` | Relay model traffic to the managed local model gateway on Core. |
| `POST /model/cloud/v1/messages` | Relay an eligible cloud model request with its separate session grant. |
| `POST /model/cancel` | Cancel a model request for the worker client address. |

Core stores the assignment before the worker starts the session container. The worker reconciles its labeled containers and stored receipts on restart. A failed result acknowledgement can be replayed. When the runner reattaches to a container, historical stdout lines may reappear in the session log. Use the Docker container ID and the Git ref to verify execution and publication. A new job stays queued until the assigned environment has a healthy worker and capacity.

## Provision both hosts

1. On the worker, create the project directory `/opt/logos-agent-worker`. For an existing installation, use its original project directory and volumes.
2. Create `agent-worker-key` in that directory. Give root and group `65534` read and traverse access to the directory.
3. Generate a random key in this directory. The trusted model and egress services run with group `65534`.

   ```sh
   install -d -o root -g 65534 -m 0750 agent-worker-key
   (umask 077 && openssl rand -hex 32 > agent-worker-key/agent_worker_key)
   chown root:65534 agent-worker-key/agent_worker_key
   chmod 0440 agent-worker-key/agent_worker_key
   tr -d '\n' < agent-worker-key/agent_worker_key | sha256sum
   ```

4. On Core, create `agent-worker-identities/agent_worker_keys` beside `docker-compose.yaml`. Restrict access to the operator and the Core service.
5. Store a JSON map in this file. For `dev-agent`, use `{"dev-agent":"<64 lowercase hex digits from sha256sum>"}`. Core needs only the digest.
6. Set `COMPOSE_PROFILES=agent` and `LOGOS_AGENT_ENVIRONMENT` in the Core `.env`. Set `LOGOS_AGENT_IDENTITIES_DIR` to use another directory. On an installation that requires an agent worker, set `LOGOS_DEPLOYMENTS_AGENT_WORKER_REQUIRED=true` before first enrollment. Logos also requires the deployer once the runtime worker is bound.
7. On Core, open **Deployments → Add a deployer**. Choose **Agent worker**, name the host and copy its one-time deployer key. On the worker, protect the project `.env` and configure both connections. Set `LOGOS_AGENT_KEY_DIR` to use another key directory.

   ```dotenv
   LOGOS_URL=https://logos-dev.example.org
   LOGOS_DEPLOYER_KEY=<agent worker deployer key>
   LOGOS_AGENT_CORE_URL=https://logos-dev.example.org/api/agent
   LOGOS_AGENT_ENVIRONMENT=dev
   LOGOS_AGENT_WORKER_ID=dev-agent
   LOGOS_AGENT_MAX_PARALLEL_SESSIONS=2
   LOGOS_AGENT_SESSION_CPUS=2
   LOGOS_AGENT_SESSION_MEMORY_MB=4096
   LOGOS_AGENT_MEMORY_BUDGET_MB=8192
   LOGOS_AGENT_SESSION_PIDS_LIMIT=512
   ```

   Configure the runner GitHub account and tokens on the worker for tasks that publish. Keep Core GitHub credentials for operator and trigger operations. Set the repository URL, slug, default model and reviewer settings on both hosts. To disable workspace internet access, set `LOGOS_AGENT_EGRESS_PROXY_URL` to an empty value on the worker.

8. Permit the connections in the table below. Make the Core ingress certificate available before the worker starts. The local `docker-compose.dev.yaml` entrypoint uses HTTP on `127.0.0.1:18081` and needs a trusted TLS proxy.

| Source | Destination |
|---|---|
| Worker daemon | Container registry and its blob hosts on TCP 443 to pull pinned images |
| Runner and relay services | Environment Core on TCP 443, or the configured HTTPS port. Permit DNS resolution. |
| Trusted checkout and publication helpers | Configured Git hosts on HTTPS 443 or SSH 22, as required by the repository. Permit GitHub API and the configured Dev origin for requested screenshots. |
| Workspace | Internal model relay on TCP 80. The egress proxy on TCP 3128 permits authenticated `CONNECT` to approved public destinations on TCP 443. |
| Verifier | Network mode `none` |

The model relays listen on the internal sandbox bridges. On Core, the agent API contacts the local and cloud gateways through separate Unix sockets mounted at `/run/logos-agent-local/gateway.sock` and `/run/logos-agent-cloud/gateway.sock`. The worker publishes zero host ports. Only the runner mounts its host's `/var/run/docker.sock`. It uses local named volumes `logos_agent_worker_identity`, `logos_agent_state`, `logos_agent_artifacts`, `logos_agent_verifier_scratch`, and per-workspace checkout and cache volumes. Only the model relays also read the identity and key. The egress proxy has no database credentials. It asks the runner for the authenticated session’s policy over a private Unix socket, so it needs no worker key or access to the control network. Deploy the worker Compose file and its pinned runner image together. Each workspace receives its own directories. Set `LOGOS_AGENT_VERIFICATION_SCRATCH_MAX_GIB` and `LOGOS_AGENT_VERIFICATION_SCRATCH_MIN_FREE_GIB` to control scratch usage. The worker needs enough RAM for the configured limits and disk space for releases, workspaces, caches and verification.

## Deploy a build from Logos

On an older installation, upgrade Core to a build that supports the **Agent worker** deployer. On a new dedicated host, install its polling node manager once from that build. Use a published release version or full build tag.

```sh
sudo logos-node-manager/install-agent-worker-deployer.sh <build-tag> /opt/logos-agent-worker
```

Wait until **Deployments → Deployers** shows the agent worker online. Choose a build and click **Deploy**. Core updates first. The agent deployer pins the runner, workspace and model relay images for that build. It updates the existing Compose project. The step succeeds when the workspace image has been installed and the runner and its relays are healthy. Open **View details** for the step outcome. If it fails, correct the reported cause and deploy again. Keep the same project directory, worker identity and volumes across updates.

During the first update, an older deployer starts the Go relays from the pinned runner image. After its automatic update, the deployer selects the dedicated relay image for subsequent deployments.

The runtime connects to the dedicated HTTPS path `/api/agent/worker/v1/`. The node manager polls the deployment API with its own credential. Neither service needs an inbound listener on the worker.

## Cut over and verify

1. On the existing Core, set the Agents admission mode to **Stop new sessions**. Allow paused sessions to resume and finish.
2. Wait until this query returns zero. Keep queued rows in place.

   ```sql
   SELECT count(*) FROM agent_sessions
   WHERE status IN ('starting', 'running', 'paused', 'finalizing');
   ```

   Wait for pending check watches, replies and retries on the old runner. Run this read-only check on the old release. Continue when all counts are zero.

   ```sh
   docker compose exec -T logos-agent python - <<'PYTHON'
   import asyncio
   from datetime import datetime, timedelta, timezone
   from app import db, sessions

   async def inspect_pending():
       since = datetime.now(timezone.utc) - timedelta(seconds=sessions.RETRY_HORIZON_S)
       watches = await db.sessions_awaiting_checks()
       replies = await db.sessions_owing_a_reply(sessions._MAX_REPLY_ATTEMPTS)
       retries = await db.sessions_owing_a_replacement(max_attempts=sessions._MAX_ATTEMPTS_PER_REQUEST, since=since)
       print({"check_watches": len(watches), "replies": len(replies), "retries": len(retries)})
       await db.dispose()

   asyncio.run(inspect_pending())
   PYTHON
   ```

3. Stop the old `logos-agent` service. Confirm `docker ps --filter label=logos.agent.managed=true` shows no active container on Core.
4. Back up PostgreSQL and all agent volumes. Record the current image digests and Compose configuration. Keep backups encrypted and preserve numeric UIDs, modes and symlinks.
5. Transfer the stopped workspace and cache volumes to the dedicated engine under their original names. Query `SELECT id, volume_name FROM agent_workspaces` and inspect the old engine's volume labels.
6. Restore the original runner state into `logos_agent_state` on the worker. Preserve workspace publication receipts and SSH host keys.
7. Keep the original Core Compose project name and artifact volume. Core mounts that volume and the original `logos_agent_state` volume read-only for historical sessions. Keep the original volumes and the database backup until verification is complete.
8. Apply the new webservice Liquibase migrations. Start the new Core profile and remove the stopped legacy egress proxy. Confirm the Core agent service has no Docker socket mount.
9. Install the polling deployer on the restored host and deploy the selected build from **Deployments** as described above. Wait for the agent worker step to succeed.
10. Check the worker name and last contact in Agents capacity and in the Core log. Check a previous session transcript and screenshot.
11. Set admission to **Run**. Submit a test session. Verify its model output, transcript and artifact. Inspect its `logos.agent.session` label on the worker and confirm Core has no container with that label.

## Rotate, revoke or replace

Replace the digest for the same worker name on Core and the plaintext file on the same worker. Write each replacement to a temporary file in the same directory. Set its original ownership and mode, then use `mv` to replace it atomically. The directory mounts make both replacements visible. The next request reads the new credential. A brief `401` during rotation can occur until both files match.

To revoke access, remove that worker from the Core JSON map and replace the map atomically. Every subsequent worker request must authenticate again. To stop ongoing execution, stop the worker and its active session containers on the dedicated host. Revocation controls access to Core. Disconnecting a worker alone does not stop its local processes.

To move to a new engine, drain the old installation first. Stop the old worker and revoke its key. Verify zero active sessions and transfer the stopped workspace, state and artifact volumes. A new engine needs a fresh identity volume and a new credential. Preserve the old worker name so historical artifact requests find the transferred data. An administrator can remove the drained binding in a database transaction before starting the replacement.

```sql
BEGIN;
LOCK TABLE agent_worker_registry IN EXCLUSIVE MODE;
DELETE FROM agent_worker_registry AS w
WHERE w.worker_id = 'dev-agent' AND w.environment = 'dev'
  AND NOT EXISTS (SELECT 1 FROM agent_sessions WHERE status IN ('starting','running','paused','finalizing'));
COMMIT;
```

## Roll back

1. Drain new work on Core. Wait for all assigned sessions to finish and for the worker to return their results.
2. Stop the dedicated worker. Revoke its key on Core. Verify that all its workspace and helper containers stopped.
3. Back up the current database, artifacts, workspace volumes and trusted runner state. Keep the original Core backup.
4. For a rollback to local execution, restore the latest checkout, cache and state volumes to the stopped old engine. Merge completed session artifact directories into the historical volume by session ID. Verify ownership and checksums before restart.
   Read `SELECT name, volume_name FROM agent_workspaces WHERE archived_at IS NULL` to identify current workspaces. Restore each checkout under its stored `volume_name`. For `logos_agent_ws_<suffix>`, copy the worker cache `logos_agent_cache_<suffix>` to `logos_agent_cache_<workspace.name>` on the old host. For other checkout names, both releases use `logos_agent_cache_<workspace.name>`.

5. Restore the previous Compose file and pinned release on Core. Preserve the current database and logs. Keep the admission mode **Stop new sessions** while confirming the previous release can read them.
6. Verify transcripts, artifacts and published commits from both sides of the cutover. Then enable admission on the one selected runner. Keep the worker volumes until the rollback verification passes.

## Repeat the two-engine Dev check

Use two disposable Docker engines on the Dev network. Set `CORE_CONTEXT` and `WORKER_CONTEXT` to their Docker CLI contexts on the test operator's machine. The contexts are for test administration. The worker always uses its *local* Docker socket and the Core HTTPS URL. Confirm the daemon IDs differ before starting the test.

```sh
docker --context "$CORE_CONTEXT" info --format '{{.ID}}'
docker --context "$WORKER_CONTEXT" info --format '{{.ID}}'
```

1. Start Dev Core with the current webservice migrations, `COMPOSE_PROFILES=agent`, the key digest and a trusted TLS ingress. Use the same PR or release image versions on both hosts.
2. Provide an available local Dev model and grant access to the agent identity. Select this model in Agents. Obtain a Dev operator bearer token. Keep automated triggers off for the test.
3. Prepare the worker `.env` and key directory as above. Set `WORKER_ENV` to the path of this `.env` file on the operator computer. For an SSH Docker context, supply absolute host paths for the key directory. Bind sources resolve on the daemon host.
4. From the repository root, build the test workspace in the **worker** engine. Set `WORKSPACE_IMAGE` to the full workspace image reference with `@sha256:` and its digest.

   ```sh
   docker --context "$WORKER_CONTEXT" build --build-arg WORKSPACE_IMAGE="$WORKSPACE_IMAGE" \
     -t fixture-workspace:acceptance logos-agent/tests/worker-smoke
   ```

5. Start the worker with both Compose files. Wait for healthy registration. The test stops this worker before it queues a job. The overlay supplies a private disposable Git repository and clears the GitHub tokens.

   ```sh
   docker --context "$WORKER_CONTEXT" compose --env-file "$WORKER_ENV" \
     -f logos-agent/compose.worker.yaml -f logos-agent/tests/worker-smoke/compose.fixture.yaml up -d
   ```

6. Follow the [worker smoke test](https://github.com/LogosOSS/Logos/tree/main/logos-agent/tests/worker-smoke) for the fault injection and observations. Interrupt TLS, restart Core and the runner, then interrupt the finalizer after Git accepts the update. Verify the same container ID, one workspace execution, one model call and one accepted Git ref update. A retried finalizer can return twice. Verify the model reply through the operator artifact API.
7. On the test worker, probe a read operation with the enrolled identity. Save this as `probe.py` on the test operator's machine. Supply `test` as an argument to check rejection of a Dev credential in the wrong environment.

   ```python
   import sys
   import httpx
   from app import worker_client

   headers = worker_client.headers()
   if len(sys.argv) > 1:
       headers["X-Logos-Environment"] = sys.argv[1]
   with httpx.Client(verify=worker_client.ssl_context(), trust_env=False) as client:
       reply = client.post(worker_client.url("store/get_controls"), headers=headers, json={})
       print(reply.status_code)
   ```

   ```sh
   runner=$(docker --context "$WORKER_CONTEXT" ps -q --filter label=com.docker.compose.service=agent-worker)
   docker --context "$WORKER_CONTEXT" exec -i "$runner" python - < probe.py
   docker --context "$WORKER_CONTEXT" exec -i "$runner" python - test < probe.py
   ```

8. Expect `200` with the correct environment and `401` with the wrong environment. Remove the test key digest on Core. Repeat the correct-environment probe and expect `401`. Install a fresh digest. Confirm the old key still receives `401`. Replace the worker key. Confirm the same installation receives `200` again.
