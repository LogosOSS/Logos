# Logos Deployment

Logos publishes prebuilt images to public GitHub Container Registry (GHCR) at `ghcr.io/logososs`.
The tag `latest` follows `main`. Each build of `main` also has the tag of its full
commit hash. Releases use version tags.
A deployment consists of a compose file and a `.env` file on each node.
All deployment workflows use GHCR. No registry login is required.
See the [installation guide](admin/installation.md) for a self-hosted installation.
To update, run `docker compose pull` and `docker compose up -d`.
The deploy workflows copy the compose file and `.env` to each selected node.
A worker node needs no inbound port (see the [architecture overview](developer/architecture)).

A deployment consists of:

- One **core node** that runs the core stack: Traefik, the rate-limit gateway,
  the orchestrator, the web service, the UI, and PostgreSQL.
- Zero or more **worker nodes**. A worker node is a GPU machine that runs local
  vLLM models and connects out to the core node (see the
  [worker node guide](admin/worker-node.md)).
- Optionally, one **dedicated agent worker** per environment. It connects to Core over HTTPS and runs the session containers.
  Set `COMPOSE_PROFILES=agent` on Core to enable the queue and API. Start the worker on its own VM.
  Follow the [dedicated agent worker guide](admin/agent-worker.md).

If a change requires no worker update, then set **deploy-workers** to `false` in **Logos - Deploy to Dev**.
This option updates the central Dev server and leaves the GPU worker unchanged. The default updates both.

## Deployment credentials

Store each host's credentials in its `.env` file.
Core hosts need the database, Valkey, internal-service, repository, optional agent, Keycloak sync, metrics, and Hugging Face credentials.
A core host with a deployer also needs `LOGOS_DEPLOYER_KEY`.
`LOGOS_DEPLOYMENTS_GITHUB_TOKEN` is optional (see [Deployments from Logos](#deployments-from-logos)).
GPU worker hosts need only `LOGOS_API_KEY` in `.env`.
The GPU worker obtains its Hugging Face token from the orchestrator when it starts.
Restrict access to the file with `chmod 600 .env`.

### Data service passwords

Set `LOGOS_DB_PASSWORD` and `LOGOS_REDIS_PASSWORD` in the core host's `.env` before you start production compose.
For a new installation, use separate random values, for example the output of `openssl rand -hex 32`.
Compose stops if either value is empty.
Local development and e2e stacks keep their seed credentials.

PostgreSQL stores the database password in its data volume.
The value of `LOGOS_DB_PASSWORD` in `.env` must match that password.
A change to `.env` does not change the database role.

If you choose to change the database password, schedule a maintenance period and follow these steps:

1. Back up the database.
2. Stop the application services with `docker compose stop logos-gateway logos-orchestrator logos-webservice`.
3. If the agent profile is active, stop `logos-agent` too.
4. Open a database shell with `docker exec -it logos-db psql -U postgres -d logosdb`.
5. Run `\password postgres` and enter the new database password twice.
6. Set the same value for `LOGOS_DB_PASSWORD` in `.env`.
7. Run `docker compose --env-file .env up -d` with your usual profiles and web service replica count.
8. Check the service health and complete a test inference request.

The SQL equivalent is `ALTER USER postgres WITH PASSWORD '<new-password>';`.
Prefer `\password`: it keeps the cleartext value out of command history and SQL logs.
See the [PostgreSQL password instructions](https://www.postgresql.org/docs/17/sql-alterrole.html).
Do not delete the volume to change its password.

Valkey uses `requirepass`. The web service and the Valkey health check use the same `LOGOS_REDIS_PASSWORD`.
To change the Valkey password, update `.env`, then recreate Valkey and the web service together.

On upgrade from Redis, the core deployment replaces the existing `logos-redis` container in place. Keep the
existing credentials and Compose project. No backup or import of shared state is necessary: the service
does not write snapshots or an append-only file. The cache restart clears up to 60 seconds of rate-limit
history. Requests with a configured limit can temporarily return HTTP 503 while the store is unavailable.
Live notification pushes between replicas can pause; the persisted inbox remains available. To roll back,
deploy the previous Logos release with its matching Compose file and the same credentials.

## Residency policy

`LOGOS_RESIDENCY_POLICY` selects the orchestrator policy. The default is `simple`.
Missing, empty, and invalid values select `simple`. Invalid values produce a warning.

| Value | Routing and residency |
|---|---|
| `simple` | Shares requests across ready replicas by relative load and fair turns. Activates residency for the oldest waiting request and releases idle lanes by LRU. |
| `demand` | ETTFT routing; demand-based residency, victim selection, and competitive activation gates; automatic drains of busy lanes. |
| `lru` | ETTFT routing and demand-based residency; LRU victims; no competitive activation gates; automatic drains of busy lanes. |

Simple prefers sleep to stop. It does not create speculative demand replicas or displace busy lanes.
FIFO applies to residency activations. Existing request priorities within each model still apply.
All policies retain GPU and host-RAM limits, locks, checks for active requests, minimum hold times, and failure cooldowns.

The production and local development Compose files pass this variable to the orchestrator.
Check host environment variables and additional Compose files for overrides before a policy change.
The benchmark topology retains its explicit `E2E_RESIDENCY_POLICY` default of `demand`.
The simulation workflow selects each policy explicitly.
Deploy workflows copy GitHub configuration variables into `.env`.
For these workflows, set `LOGOS_RESIDENCY_POLICY` in the matching GitHub environment to retain an explicit selection across deployments.

The orchestrator reads the policy at startup. It does not reload the policy during operation.
To return to Demand with production Compose:

1. Set `LOGOS_RESIDENCY_POLICY=demand` in the core host's `.env` file.
2. Remove or update any conflicting shell environment or Compose override.
3. Recreate the orchestrator with the command below.
4. Check the startup log for `residency_policy=demand` and complete a test inference request.

```bash
docker compose --env-file .env -f docker-compose.yaml up -d --no-deps --force-recreate logos-orchestrator
docker compose -f docker-compose.yaml logs --since=5m logos-orchestrator
```

Use `lru` or `simple` instead of `demand` to select another policy.
For local development, use `-f docker-compose.dev.yaml` in both commands.
A plain `docker compose restart` does not apply changes to the container environment.
When the planner is enabled, its startup log reports the selected policy.
The internal `/logosdb/scheduler_state` response also reports `residency_policy`.

The inspected benchmark favored Simple. This result does not establish that Simple performs best for all production workloads.
The deployed production policy requires a separate check on the target host.

## Container privileges

The orchestrator and web service images run as UID `10001`.
Their production containers drop all Linux capabilities and enable `no-new-privileges`.
Traefik uses the same capability restrictions.
The agent runner retains only `CHOWN`, `DAC_OVERRIDE`, and `FOWNER` for session files.
It also enables `no-new-privileges`.

On Core, Traefik discovers services through the private Unix socket of `traefik-discovery`.
The discovery proxy mounts the host Docker socket and has only a loopback network interface.
Its policy selects containers labelled `traefik.enable=true` in the same Compose project,
redacts container environment variables and restricts Docker operations to service discovery.
The runner on the dedicated worker uses its own host's Docker socket to manage session containers.
PostgreSQL, Valkey, nginx, and GPU worker images use their own startup users and capabilities.

## Images and Registry

| Image | Contents |
|---|---|
| `logos-orchestrator` | orchestrator |
| `logos-webservice` | Spring management/statistics service and Liquibase schema migrations |
| `logos-gateway` | Go public inference gateway (`/v1`, `/openai`, `/jobs`) |
| `logos-ui` | Angular web application |
| `logos-db` | PostgreSQL 17 plus `pg_cron` |
| `logos-rate-gateway` | per-IP rate limiting (nginx) |
| `logos-agent`, `logos-agent-gateway` | Agent API and model gateways on Core (`agent` profile) |
| `logos-agent`, `logos-agent-workspace` | Dedicated agent worker and workspace on a separate Docker engine |
| `logos-workernode-vllm` | the worker node runtime (on the GPU host) |
| `logos-workernode-mlx` | files for the native Apple Silicon worker (see the MLX section below) |
| `logos-node-manager` | worker deployment control plane |

For the agent worker connection, credentials, data migration and rollback, see the [dedicated agent worker guide](admin/agent-worker.md).

`REGISTRY` defaults to `ghcr.io/logososs`, and `IMAGE_TAG` defaults to `latest`.
Deployment workflows write this registry and the selected tag into each node's `.env`.
They ignore legacy registry variables. Remove unused `LOGOS_HARBOR_*` variables and secrets from GitHub environments after the migration.

All images use these tags in GHCR:

- Pushes to `main` update `latest` and publish the full commit hash.
- Releases publish their version tag without changing `latest`. The version tag has no `v`. For example, the release `v1.0.2` has the tag `1.0.2`.
- Same-repository pull requests publish `pr-<number>` and `pr-<number>-<commit hash>`. Dependabot builds without publishing.
- A pull request build that changes nothing of the vLLM worker does not build it again. It tags the last worker image of the pull request with the new commit.

When a PR closes, cleanup deletes versions whose tags all belong to that PR.
Versions with other tags remain available. Untagged manifests also remain because live image indexes can reference them.
Cleanup uses trusted default-branch code and the workflow's `GITHUB_TOKEN`.
The repository needs admin access to each package for version deletion.
See [GitHub's container registry permissions](https://docs.github.com/en/packages/working-with-a-github-packages-registry/working-with-the-container-registry).

When a package first appears, set **Package settings → Change visibility → Public**.
New GHCR packages start private. Deployments cannot pull a private package without credentials.
Check that every image required by a deployment has the selected tag before deploying.
Existing tags in another registry are not copied automatically.

## Local development ports

The development compose file publishes all ports on `127.0.0.1`.
Use the existing `localhost` URLs for the web application, Keycloak, and the database.
For an application outside Compose, set `DB_PASSWORD=root` to use the development database.
Also set `DB_HOST=localhost` for the orchestrator or agent.
The e2e stack uses its own compose file and ports.
For access from another computer, use an SSH tunnel to the development host.

## Updating

The core node updates in place. Change the tag:

```bash
# in the .env next to docker-compose.yaml
IMAGE_TAG=<new tag>   # or keep "latest"
```

```bash
docker compose --env-file .env pull
docker compose --env-file .env up -d
```

The web service applies pending Liquibase migrations at startup, so a version
jump is a normal event. First, back up the persistent volumes (see the
[installation guide](admin/installation.md#persistent-data-and-upgrades)).

Worker nodes update in the same way from their worker directory. Change
`IMAGE_TAG` in the `.env` of the worker. Then run `docker compose pull` and
`docker compose up -d`. The lane configuration stays in the `data/` volume of
the worker, and the calibrated model profiles stay in the Logos database. An
update does not reset them. Update the core node first: a worker does not start
any lane until Logos hands it its profiles.

Each worker image has the commit that it was built from. The Statistics page
shows the commit beside the name of the worker as `version: <commit>`. To see the
full commit and a button to copy it, hover over the info icon next to it, or tap
it on a touch screen. Compare the versions of the workers to find the workers
that did not get an update. A worker that was built outside CI, or that is older
than this function, shows `version: unknown`. To give your own build a commit,
pass `--build-arg GIT_SHA=$(git rev-parse HEAD)`. For a pull-request build, the
version is the commit of the pull request. The image is that pull request merged
into `main` as of the build.

### Update a Worker Node with the Node Manager

The node manager is an optional service on a worker host. It replaces the worker
container with a new image. It then checks the new container. If the new
container does not become healthy, the node manager starts the previous version
again.

A worker uses the node manager if its entry in the matrix of the deploy workflow
has `node-manager: true`. For such a worker, the workflow does these steps:

1. The workflow writes `COMPOSE_PROFILES=node-manager` to the `.env` file of the
   worker.
2. The workflow pulls and starts the `logos-node-manager` service.
3. The workflow sends a deploy request to the node manager and waits for the
   result.

The node manager does the work on the host. If the connection of the workflow
ends, the deployment continues.

The result of a deployment is one of these values:

| Result | Meaning |
|---|---|
| `succeeded` | The new container is healthy and stays healthy for 60 s. |
| `unchanged` | The container already runs the requested image. |
| `rolled_back` | The new container failed. The previous version runs again. |
| `failed` | The deployment failed. The message gives the reason. |

The check uses the health check of Docker. It shows that the worker started and
answers on its port. It does not show that the worker is connected to the
orchestrator. It also does not show that the models are loaded.

The node manager keeps the previous worker image on the host. When a deployment
ends, the node manager removes the image that is two versions old. It also
removes the image of a release that does not run. If the rollback fails, the node
manager removes no image.

When the new node manager answers, the workflow removes every image of the
node manager that no container uses. It finds them by the label
`io.logos.component=node-manager`, so images that piled up earlier go too.
If the new node manager does not start, the old image stays on the host.
Images from before the label existed have no label. Remove them once with
`docker rmi`. A host without the workflow keeps its old node manager images
and needs the same command.

The node manager writes the record of each deployment to the directory
`node-manager/` in the worker directory. The image `logos-node-manager` is in GHCR,
as are the other images.

CAUTION: On a host with the node manager, do not run `docker compose up` for the
worker service. Use the node manager instead.

To use the node manager on a host without the deploy workflow, do these steps:

1. Add `COMPOSE_PROFILES=node-manager` to the `.env` file of the worker.
2. To pull a version tag or a pull request build, set `IMAGE_TAG` in the `.env`
   file of the worker. The default is `latest`.
3. In the worker directory, run `docker compose up -d logos-node-manager`.

GHCR needs no login. If `REGISTRY` names another registry that needs a login,
run `DOCKER_CONFIG=<worker directory>/.docker docker login <registry>` on the
host. The node manager reads the login from the directory `.docker` of the worker
directory. A new login is visible at once.

To send a deploy request, run this command:

```bash
docker exec logos-node-manager node-manager deploy --id manual-1 --tag latest --wait
```

The node manager reserves the tags `previous` and `prefetched`. Do not deploy
these tags.

To see the latest deployment, run `docker exec logos-node-manager node-manager status`.

### Let the Node Manager Get the Compose File

The node manager can take the compose file of a deployment out of the image of
the tag. Without this, a person or a workflow copies the compose file to each
host. A new version can then run with old settings.

You set this in the `.env` file of the host. The node manager reads that file at
the start of each deployment, so it needs no restart. The same line works on a
core host.

1. Add this line to the `.env` file of the host:

   ```bash
   NODE_MANAGER_COMPOSE_FROM_TAG=true
   ```

The image `logos-node-manager` of each tag holds the compose files of the commit
that built it. At the start of a deployment, the node manager takes the compose
file of its host out of the image of the tag. It checks the file with the `.env`
file of the host. Then it uses the file for the whole deployment, also after a
restart. A worker that rolls back uses the compose file that ran before.

* If the image of the tag has no compose file, the node manager uses the compose
  file of the host. The record of the deployment says so.
* If the file does not work with the `.env` file, the deployment fails and the
  host does not change. A variable that the file needs but the `.env` file does
  not have is one such case.
* The `.env` file, `config.yml`, `certs` and `chat-templates` stay on the host.

CAUTION: With this switch, the registry decides which compose file runs on the
host. Limit who can push images to the registry.

To see which compose file a deployment used, run
`docker exec logos-node-manager node-manager status`. To repair the host by hand,
use that file. The copy on the host can be different.

A deployment does not replace the node manager. To update the node manager,
see [Let the Node Manager Update Itself](#let-the-node-manager-update-itself).

### Let the Node Manager Update Itself

The node manager can replace its own container with a newer version. A container
cannot do this alone. Docker stops the old container before it starts the new
one, and that stops the process that does the work. A second container, the
helper, does the swap.

**Update by request.** This always works. Use it first, on the Dev host.

1. Run `docker exec logos-node-manager node-manager self-update --tag <tag>`.
   On a core host, the container is `logos-deployer`.
2. Wait about two minutes. The node manager restarts during the update, so the
   command does not wait.
3. Run `docker exec logos-node-manager node-manager self-update-status`.

The result is `succeeded`, `unchanged`, `rolled_back` or `failed`. `unchanged`
means that the tag has the version that already runs.

**Update after each deployment.** Add this line to the `.env` file of the host:

```bash
NODE_MANAGER_SELF_UPDATE=true
```

The switch is off by default. The node manager reads it each time, so it needs no
restart. When a deployment ends as `succeeded` or `unchanged`, the node manager
updates itself to the tag of that deployment. A deployment that fails or rolls
back does not start an update.

What happens during an update:

1. The node manager pulls the image of the tag. If this is the image that
   already runs, nothing changes.
2. The node manager starts the helper from its own image. The helper has the
   same volumes and the same limits as the node manager, and no network.
3. The node manager starts no deployment while the helper works. An order from
   Logos waits.
4. The helper replaces the container of the node manager and waits until the
   new container is healthy.
5. If the new container does not become healthy, the helper starts the old
   version again. The result is `rolled_back`.
6. The new node manager removes the helper and the old image.

If the compose file of the tag is on (see the section before), the service of the
node manager also gets its compose file from the image of the tag. A core host
uses `deployer.yml` of the image. An older image does not have it, and the node
manager then uses the compose file of the host.

NOTE: A node manager without this feature cannot update itself. Update it one
time by hand with `docker compose up -d`. After that, it can update itself.

If a host loses power during an update, it can stay without a node manager. The
worker and Logos keep running. Start the node manager by hand:

```bash
docker compose -p <project> -f <compose file> --env-file .env up -d --no-deps <service>
```

The README of the node manager gives the names for `<project>`, `<compose file>`
and `<service>`.

### Drain a Worker Node During an Update

By default, the node manager replaces the worker container at once. This stops
the requests that run on the worker. The drain prevents this. With the drain,
the node manager first asks the orchestrator to cordon the worker. A cordoned
worker gets no new requests. The requests that run on it finish. Then the node
manager replaces the container.

A worker drains if its entry in the matrix of the deploy workflow has
`drain: true`, in addition to `node-manager: true`. For such a worker, the
workflow does these steps:

1. The workflow writes `NODE_MANAGER_DRAIN_ENABLED=true` to the `.env` file of
   the worker.
2. The workflow sends a deploy request to the node manager.
3. The workflow waits until the image is on the host. Then the job ends.

The drain, the replacement and the checks continue on the host. The job is green
when the image is on the host. It does not show how the deployment ends.

CAUTION: Give `drain: true` to every worker of the workflow, or put the workers
without it first. A worker without the drain replaces its container at once,
also if another worker still drains.

The orchestrator lets only one worker at a time out of service. The node manager
of a second worker waits for its turn. It waits for up to 2 hours. The worker
serves requests as usual while it waits.

For a cordoned worker, the orchestrator does these things:

- It sends new requests to another worker that serves the model.
- If no other worker serves the model, the requests wait in a queue. They wait
  for 20 minutes, or for the `timeout_s` of the client. After this time, the
  request fails with the status 503.
- It places no model on the worker.

The worker has drained if no request runs on it for 10 s. If the worker does not
drain in 15 minutes, the node manager ends the deployment with the result
`failed`. The cordon ends. The running container stays and serves again.

After the replacement, the node manager waits until the orchestrator sees the new
worker. If this does not happen in 5 minutes, the node manager starts the
previous version again. If the node manager cannot ask the orchestrator, it
replaces the container without the drain and writes a note in the record.

To see how a deployment ended, use one of these methods:

- Look at the step `Show how the previous deployment ended` in the next run of
  the workflow. It prints the events of the last deployment on each worker.
- Run `docker exec logos-node-manager node-manager status --logs` on the host.
  The command also prints the log of a failed container.

These limits apply to the drain:

- The orchestrator keeps the cordon in memory. A restart of the orchestrator ends
  all cordons. The node manager asks again before it replaces a container.
- A model that only one worker serves has no worker during the update. Its
  requests wait, as described above.
- The models of the worker load again after the deployment. The next worker
  can start before the first worker has its models back.

For all limits, see the README of the node manager.

## Deployments from Logos

The page **Deployments** deploys Logos from Logos itself (see
[Who can deploy](#who-can-deploy)). A program on each host, the *deployer*,
takes the orders. The deployer is the node
manager. Logos never calls a host. The deployer asks Logos for orders and tells
Logos how they go.

A deployment has two stages:

1. The core deployer replaces the services of the core. It checks that all
   services run and that Logos answers.
2. If the core succeeded, all worker deployers start. Each GPU worker drains its
   node first. If the new container fails, the worker starts the previous
   version again.

A registered dedicated agent worker updates the runner, workspace image and relays from the same build. Its node manager reports the outcome on **Deployments**. See [Deploy a build from Logos](admin/agent-worker.md#deploy-a-build-from-logos) for enrollment and upgrades.

During stage 1, each GPU worker already downloads the new image. The page
**Deployments** shows this download in the part **Pull** of the worker. The
download does not change the worker that runs. Then stage 2 is shorter. The core
and the node manager of the worker need a version that can do this. If one of
them is older, the worker downloads the image in stage 2.

If the core fails, the workers do not start. A core deployment has no automatic
rollback. The new web service changes the database structure when it starts. The
previous version may not work with the new structure. After a failure, fix the
cause and deploy again, or restore a backup.

A Logos that you install from the installation guide has no deployers. Its page
**Deployments** shows no deployer, and the button **Deploy** is off. The feature
does nothing until you set up a deployer.

### One Logos for each environment

Each environment has its own Logos, and a Logos deploys only itself. The hosts of
an environment obey the Logos of that environment and no other.

* The Logos on Prod deploys Prod only.
* The Logos on Dev deploys Dev only.
* The Logos on Test deploys Test only.

Dev and Test cannot deploy Prod, because no Prod host obeys them. Thus a person
who can deploy on Dev cannot deploy Prod. The Logos on Prod cannot deploy Dev or
Test. To deploy Dev, use the page **Deployments** of the Logos on Dev.

### Who can deploy

A Logos Admin can deploy on each Logos. On a Logos that is not protected, App
Admins and App Developers can also deploy. Dev and Test are not protected. Prod
is protected. Thus, only Logos Admins can deploy on Prod. The variable
`LOGOS_DEPLOYMENTS_PROTECTED` sets the protection.

| Action on the page **Deployments** | Logos Admin | App Admin or App Developer on Dev or Test |
|---|---|---|
| See the current deployment, the history and the deployers | Yes | Yes |
| Start a deployment | Yes | Yes |
| Abandon a deployment | Yes, each deployment | Only a deployment that this person started |
| Add or remove a deployer, or give it a new key | Yes | No |

A deployment records the name of the person who started it. The
[Audit Log](roles/logos-admin.md#audit-log) shows this name. When a step of a
deployment ends, Logos sends a notification to the Logos Admins and to the person
who started the deployment.

CAUTION: Logos gives each new user the role App Developer. Thus each person who
can sign in to Dev or Test can deploy there. A deployment of a bad build can
stop the environment. Before you remove the protection, look at the users on the
page **Users** of the environment.

### Install the deployers

Do these steps once for each environment. Start with Test and Dev. The core host
and a worker host need different steps, because a worker needs no key of its own.

1. On Dev and Test, set the variable `LOGOS_DEPLOYMENTS_PROTECTED` to `false` in
   the GitHub environment of the core host. Do not set it on Prod. A protected
   Logos asks for a confirmation in a dialog. It accepts only builds of `main`
   and release versions such as `1.0.2`. Every Logos is protected unless you set
   the variable. On a Logos that is not protected, App Admins and App Developers
   can also deploy (see [Who can deploy](#who-can-deploy)).
2. Make sure that the core of the environment runs a version of Logos that has the
   page **Deployments**. If it does not, deploy it with the deploy workflow of the
   environment, for example **Logos - Deploy to Dev**. The page shows no deployer
   yet.
3. On the page, click **Add a deployer** and select **Core node**. Enter the name of the core host.
   Copy the key. Logos shows the key once.
4. In the GitHub environment of the core host, set the secret `LOGOS_DEPLOYER_KEY`
   to the key.
5. Give the key to the core host. Run the deploy workflow of the environment
   again. It installs the deployer on a core host that has the key. It starts the
   deployer as the compose project `logos-deployer`.
6. For each worker host, run the deploy workflow of the environment. A worker
   already has the node manager. The workflow replaces it with a new one, and then
   deploys the worker.

A worker needs no deployer key. Its node manager uses the address `LOGOS_URL` and
the worker key `LOGOS_API_KEY` of the `.env` file of the worker. The worker uses
the same key with the orchestrator. When the new node manager asks Logos for
orders for the first time, the worker appears on the page **Deployments**. If a
worker does not appear, check its node manager. Make sure that it runs. Make sure
that the `.env` file of the worker has `LOGOS_URL` and `LOGOS_API_KEY`.

A host obeys the Logos of its own environment only. Use the key that this Logos
made for the core host. Do not give a host a key of another environment.

| Variable | Where | Meaning |
|---|---|---|
| `LOGOS_DEPLOYMENTS_PROTECTED` | Core | `true` (default) or `false`. A protected Logos shows a warning and asks you to confirm in a dialog. It lists only builds of `main`. It accepts only these and release versions such as `1.0.2`. It refuses a build that lacks a database change. Only Logos Admins can deploy on it. Set it to `false` on Dev and Test. Then App Admins and App Developers can also deploy. |
| `LOGOS_DEPLOYMENTS_GITHUB_TOKEN` | Core | Optional. A GitHub token for the list of builds and the database check. Without a token, GitHub allows 60 requests per hour from the host. With a token, it allows 5,000. The token needs no permissions. Add it to the `.env` file of the core host. |
| `LOGOS_DEPLOYMENTS_SILENCE_LIMIT` | Core | How long a started step can stay silent before Logos ends it. Default: `30m`. |
| `LOGOS_DEPLOYER_KEY` | Core or dedicated agent worker | The deployment key issued for this host and node type. |
| `LOGOS_DEPLOYMENTS_AGENT_WORKER_REQUIRED` | Core | Set to `true` to require an agent deployer before first enrollment. A bound agent worker also requires its deployer. |
| `LOGOS_API_KEY` | Worker host | The worker key. The node manager of the worker uses it to ask the Logos of the environment for orders. A worker needs no `LOGOS_DEPLOYER_KEY`. |

### Change the settings of a host

A deployment from Logos carries only an image tag. The settings of a host stay in
the `.env` file of the host. To change a setting, change the `.env` file on the
host. A new `.env` file takes effect at the next deployment of the host. Compose
then replaces the services whose settings changed.

CAUTION: Each run of a deploy workflow replaces the `.env` file on the host with
a new one. The new file has the variables of the GitHub environment of the host
and the secrets that the host needs (see
[Deployment credentials](#deployment-credentials)). Anything else that you added
to the file by hand is gone. Set the same value in the GitHub environment, or add
it again after the run.

A new compose file can need a variable that the `.env` file does not have. If the
compose file comes from the image of the tag (see
[Let the Node Manager Get the Compose File](#let-the-node-manager-get-the-compose-file))
and the variable is required, the deployment fails before it changes anything.
The error names the variable. Add the variable to the `.env` file, and deploy
again.

### Deploy from GitHub

The workflows **Logos - Deploy to Test**, **Logos - Deploy to Dev** and **Logos -
Deploy to Prod** stay. Use them if Logos cannot deploy itself, for example if the
new web service does not start. These workflows do not use the page
**Deployments**.

A workflow of a core host also installs or updates the deployer. It does this
only if the secret `LOGOS_DEPLOYER_KEY` is set in the GitHub environment of the
host. The deployer is a compose project of its own, so a
deployment of the core does not replace it. The workflow installs the deployer
last. A problem with the deployer does not stop the deployment.

* The deployer gets the image tag that you deploy. To keep the deployer on
  another tag, set the variable `NODE_MANAGER_IMAGE_TAG` in the GitHub
  environment of the host.
* If the deployer still runs a deployment, the workflow does not replace it. A
  deployer that restarts continues its old order. That order can replace the
  services that the workflow started. The workflow shows a warning. Wait until
  the deployment ends, then run the workflow again.
* A host without the secret `LOGOS_DEPLOYER_KEY` is not changed.

### Start a deployment

1. Open the page **Deployments** of the Logos of the environment that you want to
   deploy.
2. Choose a build in **Build or image tag**. The field starts with the newest
   build of `main`. The list shows the published builds. The newest commit is
   first. Each build has its title, its time and its short commit hash. To search,
   type a part of the title, the commit hash or the pull request number. To read
   the list again, click the refresh button.
3. Click **Deploy**. Logos checks the tag first. On Prod, a dialog asks you to
   confirm. Click **Deploy** in the dialog to start the deployment, or click
   **Cancel** to not start it. Dev and Test start at once, unless the check has a
   warning for you. Then the dialog shows it.
4. Logos opens the page of the new deployment.

You can also type a tag that is not on the list, for example a release version.
For the release `v1.0.2`, enter `1.0.2`. Prod lists the builds of `main` only. It
accepts only these and release versions. A deployment of a build records its full
commit hash. Dev and Test also list the builds of open pull requests. There, you
can type `latest` or `pr-<number>`. Logos then deploys the newest build of `main`
or of the pull request, and records its commit hash. If Logos cannot find that
build, it deploys your tag and shows a warning.

Logos reads the builds from GitHub: the successful runs of the workflow
**Logos - Build**. It also checks that `ghcr.io/logososs` has the image. A newer
push to `main` cancels the build of the push before it. Thus, not every commit is
on the list.

### Builds that lack a database change

The new web service changes the database when it starts. Logos does not undo
these changes. Thus, an older build can fail with the newer database. Before a
deployment, Logos compares the database changes (the Liquibase changelog files)
of the build with those of the version that runs.

* Prod refuses a build that lacks one of them.
* Dev and Test warn you. You decide.
* If Logos cannot compare the build, for example because GitHub does not answer,
  it warns you and does not refuse.

The check is strict. It also refuses a build if the missing change is harmless.
To undo a release that changed the database, revert its code. Keep its changelog
file. Then deploy the new build. Prod also warns about a build that is older than
the one deployed last.

CAUTION: In an emergency, the node manager on the core host can deploy a refused
build. It does not check the database, so Logos can fail to start:

```bash
docker exec logos-deployer node-manager deploy --id <new id> --tag <tag> --wait
```

Logos refuses a deployment in these cases:

* A deployment runs. Wait for it, or abandon it.
* The core deployer is not online, or Logos has no core deployer yet. The button
  is off and the page shows why. A worker can be on the page before the core
  deployer is, but the core goes first. A worker deployer that is not online does
  not block the start.
* The tag is not a Docker tag, or a protected Logos does not accept it.
* A protected Logos finds that the build lacks a database change.

### A deployment that does not move

A deployment can stop moving. The new web service can crash while it starts. A
host can be off. A report can be lost. Two rules end such a deployment:

* **The silence limit.** A deployer sends a report when its deployment changes
  and at least every 20 seconds. If a started step is silent for 30 minutes,
  Logos ends the step as failed with the reason "timed out". If the core step
  ends this way, the workers do not start. After a long stop of Logos, Logos
  closes an old plan before it looks at the first report. Then an old plan cannot
  release the workers.
* **Abandon.** The person who started the deployment, or a Logos Admin, clicks
  **Abandon deployment**. Steps that did not start never will.
  Logos cannot take back an order that a deployer already fetched. That deployer
  finishes its deployment. A host that was replaced stays replaced.

An ended step can still change: a host that Logos ended as timed out can report
its real result later. The page then shows the real result.

### Keys of the deployers

* A deployer authenticates with a key, not with a login.
* The core deployer has a key of its own. Logos shows the key once and stores
  only its hash. If you lose the key, click **New key** for the core deployer. The
  old key stops working at once.
* A worker deployer has no key of its own. It uses the worker key of its
  provider, `LOGOS_API_KEY`: the key that the worker also uses with the
  orchestrator. Logos stores this key as plain text, and each Logos Admin can read
  it on the page **Providers**. To change it, change the key of the provider and
  `LOGOS_API_KEY` in the `.env` file of the worker.
* A key lets a host fetch its own orders and report for itself. It cannot place
  an order or read anything else.
* If you remove a provider, Logos removes its worker from the page
  **Deployments**. The history of its deployments stays.

### Audit Log of other environments

The [Audit Log](roles/logos-admin.md#audit-log) of an environment lists the
deployments of that environment. It can also list the deployments of other
environments. On Prod, the Audit Log then shows who started each deployment on
Prod, Dev and Test. It shows when each deployment started and which version it
used.

Prod only reads the other environments. It does not start a deployment on them
and does not change them. Prod asks each other environment for new deployments
every minute. It keeps a copy of each deployment in its own database. A copy
stays in the Audit Log after the other environment loses its data. A copy does
not stop a deployment of Prod.

The function is off until you set a token. A token has at least 24 characters.
In a token, use only the characters `A`–`Z`, `a`–`z`, `0`–`9`, `-`, `.`, `_`, `~`,
`+` and `/`. A token can end with one or more `=`. Use a different token for each
environment.

1. Make a token for each environment that Prod reads, for example with
   `openssl rand -hex 32`.
2. On Dev and Test, add `LOGOS_AUDIT_PEER_TOKEN` to the `.env` file of the core
   host. Use the token of that environment.
3. Deploy Dev and Test again. A new `.env` file takes effect at the next
   deployment (see [Change the settings of a host](#change-the-settings-of-a-host)).
4. On Prod, add `LOGOS_AUDIT_PEER_1_NAME=Dev`, `LOGOS_AUDIT_PEER_1_URL` and
   `LOGOS_AUDIT_PEER_1_TOKEN` to the `.env` file of the core host. Use the
   address and the token of Dev.
5. Add `LOGOS_AUDIT_PEER_2_NAME=Test`, `LOGOS_AUDIT_PEER_2_URL` and
   `LOGOS_AUDIT_PEER_2_TOKEN` in the same way for Test.
6. On Prod, add `LOGOS_ENVIRONMENT_NAME=Prod`.
7. Deploy Prod again.
8. Open the Audit Log of Prod. After 1 minute, the log lists the deployments of
   Dev and Test.

| Variable | Where | Meaning |
|---|---|---|
| `LOGOS_ENVIRONMENT_NAME` | Core of each environment | The name of this environment in its own Audit Log, for example `Prod`. If it is empty (default), the Audit Log shows the host name. |
| `LOGOS_AUDIT_PEER_TOKEN` | Core of the environments that others read (Dev, Test) | The token that another environment must show to read the deployments of this environment. If it is empty (default), this environment serves nobody. |
| `LOGOS_AUDIT_PEER_<n>_NAME` | Core of the environment that reads (Prod) | The name of the other environment in the Audit Log, for example `Dev`. If it is empty (default), the Audit Log shows the host name of its address. |
| `LOGOS_AUDIT_PEER_<n>_URL` | Core of the environment that reads (Prod) | The address of the management API of another environment, with `/api`, for example `https://logos-dev.example.org/api`. The number `<n>` is 1 or 2. If it is empty (default), the slot is not in use. |
| `LOGOS_AUDIT_PEER_<n>_TOKEN` | Core of the environment that reads (Prod) | The `LOGOS_AUDIT_PEER_TOKEN` of that other environment. |

These rules apply to the values:

* The address must start with `https://`. Only an address on the same host
  (`localhost`, `127.0.0.1` or `[::1]`) can start with `http://`. Logos never sends
  a token in clear text to another host.
* A name only changes what the Audit Log shows. The name comes from the settings
  of the environment that reads, so another environment cannot show itself as
  Prod. The host name stays in the Audit Log next to the name.
* The Audit Log keeps the copies under the host name of the address, in lower
  case and with the port if the address has one. Thus a new name does not change
  the history.
* A name has 40 characters or less. Two environments cannot have the same name.
  If two names are the same, the Audit Log shows the second environment by its
  host name.
* Logos follows no redirect and refuses an answer that is larger than 2 MB.
* If a value is wrong, Logos still starts. It leaves the setting out and writes a
  warning in the log of the web service. The warning names the host and the
  reason. It never contains a token.

There are two slots. To read a third environment, copy the three lines of slot 2
in `logos-webservice/src/main/resources/application.properties` and in the
service `logos-webservice` of `docker-compose.yaml` and `docker-compose.dev.yaml`.
Change the numbers to slot 3 (`peers[2]`, `LOGOS_AUDIT_PEER_3_...`). Then deploy
a new build. A slot that is only in the `.env` file has no effect.

A token lets an environment read the list of deployments and nothing else. The
list has these data for each deployment: the number, the image tag, the status,
the times, the name of the person who started it, and the first line of the
message of a failed step. A token gives no access to a user, a team, an API key
or a model.

The end of the Audit Log has the list **Other environments**. It shows when Prod
read each environment for the last time. If the last read failed, the list shows
the reason. Prod tries again every minute and loses no data. The next read starts
a few minutes before the newest deployment that Prod already has.

| Message | Cause and action |
|---|---|
| The other environment refused the token (401/403). | The token on Prod is not the `LOGOS_AUDIT_PEER_TOKEN` of that environment. Set the same value on both. |
| The other environment has no audit feed (404). | That environment has no token, or it runs a version without the function. Set `LOGOS_AUDIT_PEER_TOKEN` there and deploy it. |
| No answer from the other environment. | The address is wrong, the host is off or the network blocks the request. |
| The other environment failed (5xx). | The web service of that environment has an error. Read its log. |
| The other environment answered with a status code that is not 2xx. | Read the log of that environment. A proxy in front of it can refuse the request. |
| The answer was too large. The answer was not valid. | That environment runs an incompatible version. Deploy the same version on both. |

The copies have these limits:

* A copy has the status that the other environment reported at the last read. If
  the other environment loses its database, a deployment that ran at that time
  stays at **No outcome yet** on Prod.
* The clocks of the hosts must differ by no more than a few minutes. If another
  environment reports a time in the future, Prod uses its own time.
* If you remove an environment from the settings, its copies stay in the Audit
  Log under its host name. The list **Other environments** then shows
  **No longer set** for it.
* The Audit Log lists the deployments that a person started on the page
  **Deployments**. It does not list other changes of a host.

## Nightly Benchmarks

To retain a fixed Dev workload, leave `LOGOS_NIGHTLY_REQUEST_USERNAME` empty.
To freeze 50 recent requests on Prod, set this variable to the exact Prod username.
See [deployment-specific request sources](admin/nightly-benchmarks.md#deployment-specific-request-sources) for selection and failure rules.
This setting reads the deployment's own database. It does not copy Prod requests to Dev.

Nightly benchmarks require updates to the webservice, orchestrator, web application and selected workers.
Deploy the webservice before the orchestrator so the database schema is ready for the scheduler.
Workers report `supports_benchmark_restart` and `supports_nightly_gpu_budget` in their runtime status.
These capabilities allow Logos to reserve the benchmark lane's GPUs and check capacity before each restart.
All schedules default to disabled.
Automatic calibration and all enabled pairs share one window. Logos Admins can change it under **Statistics → Maintenance**. The deployment default is 05:00–08:00 Europe/Berlin.

Logos selects 1 vLLM lane or starts a temporary lane when needed.
`LOGOS_MAINTENANCE_MAX_NODES` limits simultaneous maintenance workers. Its default is `1`.
A value of `2` permits 2 workers at the same time.
This limit also applies to manual calibration and benchmarks.
The scheduler waits for existing requests for the benchmarked model to finish.
Other models on that worker keep serving. The round waits when the GPU group has insufficient memory for warm-up.
The old `LOGOS_NIGHTLY_ALLOW_SINGLE_WORKER` variable no longer controls admission.

Each night selects at most `LOGOS_NIGHTLY_MAX_PAIRS` enabled model/worker pairs.
Untested pairs come first, followed by the oldest previous attempt.
Unavailable pairs do not consume a place in that night's limit.
Failed or cancelled plans consume a place after admission.
The limit persists across restarts and changes to activation.

New configurations and retries start between 05:00 and 08:00 in `Europe/Berlin`.
At 08:00, a run continues only if at least 50% of its requests completed successfully.
A run stops after 5 minutes without output content or a successful request completion.
A stalled configuration gets at most 1 retry before 08:00.
The existing 2-hour measurement timeout also applies.

The scheduler tests the selected models on each worker in sequence, with a trial budget for that worker.
Each model keeps its lane and GPU reservation across rounds.
At block end, Logos restores the serving configuration or removes the temporary lane and releases the reservation.
The daily limit counts distinct pairs.
Completion is reported only after the final restoration.
If restoration fails, the worker remains reserved and further plans stop until recovery succeeds.
The recovery journal stays in PostgreSQL until the original configuration is ready.
Do not delete the journal to release a worker.

Before activation:

1. Deploy the matching components to a test environment.
2. Confirm that the migration succeeds and the workers report restart support.
3. Test a benchmark, result storage, cancellation, retry and restoration.
4. Test the time limits and rotation with a controlled test clock.
5. Check that another worker still accepts production requests.

Automatic calibration runs first, from 05:00 to 08:00 in `Europe/Berlin` by default.
Benchmarks use the remaining time and start new configurations only while the window is open.
`LOGOS_MAINTENANCE_MAX_NODES` limits simultaneous maintenance workers, including manual starts. The default `1` keeps runs sequential.
Apply `065_nightly_benchmarks.xml` and update workers for the `get_calibration_status` command.
The coordinator releases calibration claims only after worker confirmation.
The `LOGOS_MAINTENANCE_WINDOW_*` variables provide the default until a shared schedule is saved.
`LOGOS_MAINTENANCE_TIMEZONE` controls their shared timezone.

See the [nightly benchmark guide](admin/nightly-benchmarks.md)
for activation, the fixed workload, parameter values, API requests and diagnostic states.

## Security & Rate Limiting

The API surface of the orchestrator has tiers:

- **User-facing** (`/v1`, `/openai`, `/jobs`) — any valid Logos API key.
  Traefik sends these requests to **logos-gateway**. The
  gateway answers pure-cloud named-model requests. It reverse-proxies local/logosnode
  traffic and mixed traffic to the orchestrator on the compose network.
- **Cluster-internal** (`/logosdb/scheduler_state`, `/internal/*`) — the shared
  `LOGOS_INTERNAL_SECRET`, never a user key. In the past, `/logosdb/scheduler_state`
  accepted any Logos API key and had a public route. Now the secret protects it,
  and only a client inside the stack can reach it (the agent runner polls it).
- **Operator** (`/logosdb/providers/logosnode/*`) — the root key, TLS only.
- **Monitoring** (`/metrics`) — `PROMETHEUS_API_KEY`. If it is not set, all
  requests are denied.

The API docs (`/docs`, `/redoc`, `/openapi.json`) publish the full endpoint map.
They are **off by default**. Set `LOGOS_DOCS_ENABLED=1` in `.env` only where
necessary (the dev compose enables it).

### Layer 1: Per-IP Limits (nginx Rate Gateway, In-Stack)

The `logos-rate-gateway` container is an nginx. Every public request (443 and
8080) passes it first. It enforces a request budget **for each client IP**.
Traefik cannot do this natively, because its `rateLimit` middleware counts for
each service and not for each client. Then the gateway forwards the request to
the *internal* entrypoint of Traefik (`:8090`, no published host port). The
normal routers apply there. The public entrypoint terminates TLS and signals it
again with `X-Forwarded-Proto`, so services continue to see `https`.

There are two budget classes. When a client exceeds a budget, the answer is 429:

| Class | Paths | Default (avg rps / burst) |
|---|---|---|
| model | `/v1`, `/openai`, `/logosdb/...`, the UI, everything else | 30 / 60 |
| control | `/jobs`, `/api`, `/docs`, `/metrics`, `/health`, `/ws` | 5 / 20 |

Tune the limits for each deployment in the `.env` of the node (all optional):

- `LOGOS_IP_RATE_LIMIT_AVG` / `LOGOS_IP_RATE_LIMIT_BURST` — the model budget.
- `LOGOS_IP_CONTROL_RATE_LIMIT_AVG` / `LOGOS_IP_CONTROL_RATE_LIMIT_BURST` —
  the control-plane budget.
- `LOGOS_RATE_LIMIT_WHITELISTED_IPS` — frees specific IPs from **all**
  limits, for example the benchmark rig of the chair or an office egress IP.
  Use IPv4 addresses and CIDRs that a space separates:

  ```env
  # .env on the core node
  LOGOS_RATE_LIMIT_WHITELISTED_IPS="129.79.32.0/20 1.2.3.4"
  ```

  The gateway skips malformed entries and writes a line to `docker logs
  logos-rate-gateway`. A typo in the `.env` gives "no whitelist". It cannot
  crash-loop the gateway (and with it the whole stack).
- `LOGOS_RATE_LIMIT_TRUSTED_PROXY_CIDRS` — the proxy ranges trusted by the orchestrator and web service.
  Both services select the rightmost untrusted address in `X-Forwarded-For`.
  The default is the private address space (`10.0.0.0/8,172.16.0.0/12,192.168.0.0/16`).
  The proxy in front of the services is a container of the stack. Docker takes its address from the network pool,
  and that address is not necessarily in `172.16.0.0/12`. Neither service publishes a host port.
  If the default does not match the proxy, then the orchestrator refuses every worker node with
  "TLS is required for logosnode auth/session endpoints".
  Untrusted peers cannot supply a client address or the orchestrator's TLS signal.
  The rate-limit gateway forwards its resolved address. The agent gateway replaces the header with the session address.
- `LOGOS_GATEWAY_TRUSTED_PROXY_CIDRS` — the source ranges that can carry
  `X-Forwarded-For`. The default is `172.16.0.0/12` (the Docker bridge ranges).
  This range matches no public client. A header that someone forges from the
  internet is therefore removed before it reaches the gateway. **If the node is
  behind the nginx of the chair (or any other reverse proxy), then add the CIDR
  of that proxy here too.** If you do not, every client counts as that one proxy
  IP, and the isolation for each IP is lost. **Use a comma to separate the
  values.** Logos passes the value directly to `--forwardedHeaders.trustedIPs` of
  Traefik. The CLI of Traefik expects a comma list. A value that a space separates
  leaves the outer proxy untrusted, or makes the static config of Traefik
  invalid. The nginx gateway in the stack changes commas to spaces itself, so the
  same value works for both:

  ```env
  LOGOS_GATEWAY_TRUSTED_PROXY_CIDRS="172.16.0.0/12,129.79.32.0/20"
  ```

  This value covers the **public** entrypoints only. The hop from the gateway to
  Traefik has its own list (below). A new value here can therefore not cut the
  chain in the stack.
- `LOGOS_INTERNAL_HOP_TRUSTED_CIDRS` — the sources that the internal entrypoint
  (`:8090`) trusts, that is, the rate gateway. The default is the private
  address space (`10.0.0.0/8,172.16.0.0/12,192.168.0.0/16`). The address of the
  gateway comes from the network pool of Docker, and it is not necessarily in
  `172.16.0.0/12`. Do not change it, unless the networks of the stack use known
  subnets. The entrypoint has no published host port, so only containers of this
  stack can reach it.
- `LOGOS_GATEWAY_UPSTREAM` — the address where the gateway forwards (default
  `traefik:8090`). Change it only if the internal entrypoint moves.

**Symptom to watch for:** If Traefik does not trust the internal hop, then Traefik
changes the `X-Forwarded-Proto` of the gateway to `http`. Every service then
loses the TLS signal. The most visible result is that worker nodes fail to
attach in a loop:

```text
BRIDGE ERROR ══ /auth rejected with HTTP 400:
{"error":{"message":"TLS is required for logosnode auth/session endpoints ...
```

The 400 body names the scheme and the `X-Forwarded-Proto` that the orchestrator
saw. To verify the chain, check the address of the gateway and the trusted list:

```bash
docker inspect -f '{{range .NetworkSettings.Networks}}{{.IPAddress}} {{end}}' logos-rate-gateway
docker inspect traefik | grep -- '--entrypoints.internal8090.forwardedHeaders'
```

The dev compose runs the same gateway with higher defaults (300/600 and 50/100).
This prevents throttling during local benchmarks. The direct ports 18080 and
18082 bypass the gateway completely (for debugging).

### Layer 2: Per-Service Limits (Traefik)

Both compose files attach generous Traefik `rateLimit` middleware to the API
routers (429 when exceeded). These limits count for each service and not for
each client. They limit one service when many IPs share the same key. The
per-IP layer above cannot see this case. The higher-priority routers that serve
`/api/*` (webservice, agent, the logosnode operator paths) carry the limiter
together with their strip-prefix middleware. No request therefore reaches a
service without a limit:

| Middleware | Routers | Default (avg rps / burst) |
|---|---|---|
| `rl-model` | `/v1`, `/openai`, `/api/agent/worker/v1/` | 100 / 200 |
| `rl-jobs` | `/jobs` | 50 / 100 |
| `rl-admin` | `/health`, `/docs`, `/metrics`, `/logosdb/providers/logosnode`, the orchestrator's `/api` fallback, and the higher-priority `/api/*` routers (webservice identity/config/admin/WebSocket, logosnode operator actions and agent operator API) | 20 / 40 |

The limiters are defined on the Traefik container itself and not on one of the
services. Every app container references at least one of them. They must
therefore stay when a single service restarts (`strip-api` is there for the same
reason).

Tune the limits for each deployment in `.env`: `LOGOS_RATE_LIMIT_MODEL_AVG`,
`LOGOS_RATE_LIMIT_MODEL_BURST`, `LOGOS_RATE_LIMIT_JOBS_AVG`,
`LOGOS_RATE_LIMIT_JOBS_BURST`, `LOGOS_RATE_LIMIT_ADMIN_AVG`,
`LOGOS_RATE_LIMIT_ADMIN_BURST`. The dev compose uses higher defaults
(500/1000, 250/500, 100/200). This prevents throttling during local benchmarks.

The orchestrator enforces the request budgets for each API key on the model
paths (from the `cloud_rl`/`local_rl` of the key). The limits in the stack are
the backstop against abuse with unauthenticated requests or leaked keys.

### Optional Per-Client Limits in the Upstream nginx

The stack does not *need* limits for each client in the nginx ingress of the
chair. The limits are now in the stack and move with the deployment. You can
still add a second brake there. Use it to protect other vhosts on the same
machine, or to stop a flood before it reaches the IP of the node. The same nginx
pattern applies:

```nginx
# Per-client flood protection for the Logos API. Generous on purpose:
# real clients (coding assistants, benchmark drivers) stay far below these
# rates; this is a brake, not a budget.
limit_req_zone $binary_remote_addr zone=logos_api:10m rate=30r/s;

server {
    # ...
    location / {
        proxy_pass http://logos-core:443;
        limit_req zone=logos_api burst=60 nodelay;
    }
}
```

Adjust the zone and the rate to the traffic of the deployment. Use
`limit_req_status 429;` to keep the status code the same as the limits in the
stack.

## Apple Silicon (MLX) Worker Nodes

MLX nodes do not use the compose-based deploy path above. Metal cannot pass into
a container. Docker on macOS runs a Linux VM with no GPU passthrough, so a
containerized lane would use the CPU without a warning.

Here, the image is a distribution artifact. On the Mac, `scripts/bootstrap-macos.sh`
pulls the image and extracts the payload with `docker cp` to
`~/logos-workernode-mlx`. Then it runs the worker natively under a launchd
agent. A native run also keeps the orchestrator in control, because a native
process can fork `vllm serve` on command. A container cannot do this.

To update to a new version, run the bootstrap script on the node again. Do not
use `docker compose pull`. The script is idempotent and keeps `config.yml`,
`.env` and `data/`.

The orchestrator treats these nodes as ordinary vLLM workers. The protocol did
not change. Sleep/wake is not available, because it needs CUDA virtual memory.
The server therefore frees memory when it stops and restarts lanes.

Full setup, sizing and troubleshooting: `logos-workernode/MACOS.md`.

## Inference Gateway Replicas

Traefik sends public inference traffic to the Go service `logos-gateway`, including
`/v1`, `/v2`, `/openai`, `/jobs` and the unversioned pooling, scoring, classification
and tokenization paths.
A running gateway needs PostgreSQL with the Liquibase schema already applied. Rate-limited
cloud traffic also uses Valkey. Local inference and automatic model selection require the orchestrator.

Set `LOGOS_GATEWAY_REPLICAS=2` in the core node's `.env` and run
`docker compose --env-file .env up -d`. `LOGOS_GATEWAY_REPLICAS` and
`LOGOS_WEBSERVICE_REPLICAS` independently default to one. The gateway can serve named
cloud models while the Java management service is stopped. Open streams and short-lived
budget snapshots belong to individual gateway instances. All replicas share the sliding rate-limit window in Valkey.

Gateway settings include the following.

- `LOGOS_REF_CACHE_TTL_S` (default `1`) controls how long each gateway and orchestrator process reuses a successful API key lookup.
  PostgreSQL sends a notification after a key rotation, deactivation or owner role change commits.
  Each process discards cached key data when it receives the signal. If the connection drops, cached keys still expire within 1 s of the original lookup.
  The webservice installs the notification triggers in Liquibase migration 129.
  Set the value to `0` for a database lookup on each request. The orchestrator also uses this setting for other reference data.
- `REDIS_HOST` / `REDIS_PORT` (default `logos-redis` / `6379` in compose) —
  the shared rate-limit store for the inference gateway. It is ephemeral. A
  Valkey restart clears the window (the limits reset for up to 60 s). If a per-key
  limit is set and Valkey is not reachable, then cloud admission fails closed
  (503).
- `LOGOS_GATEWAY_MAX_IN_FLIGHT` (default `0`) — the concurrent request limit for
  each gateway replica. The value `0` disables this limit. A positive value
  includes provider work after a client disconnects. Excess requests receive
  HTTP `503` without a gateway queue.

  Select a limit for the available memory,
  sockets and database capacity. Each request can retain a 51 MiB body and an
  8 MiB cloud response buffer. The benchmark does not establish production capacity.
- `LOGOS_GATEWAY_BUDGET_CACHE_TTL_SECONDS` (default `15`) — the approximate
  limit of the budget overshoot. When a budget
  snapshot is older than this, the gateway reloads it in the background. Until
  the reload completes, requests use the old snapshot and do not wait.
- `LOGOS_GATEWAY_BUDGET_CACHE_MAX_STALE_SECONDS` (default `60`) — the maximum
  age of a budget snapshot. If a snapshot is older (for example, because
  background reloads fail), the request waits for a reload.
- `LOGOS_GATEWAY_BUDGET_RESERVATION_MICRO_CENTS` (default `1000000`) — the flat
  cost that the gateway reserves in `log_entry` before each direct-cloud
  forward. Concurrent admissions then see the spend. When Logos can price the
  reported usage, it records that amount, including zero. If a successful cloud
  request outside a batch has no calculable charge, Logos records the positive
  configured amount as an estimate. With reservations disabled, the estimate is
  0.01 USD per request. See [batch billing](batch-processing.md#billing) for batch lines.
  Admission takes no lock. It does no work that grows with the size of
  the log. Requests on one key run in parallel on every replica. The budget is
  approximate within the cache TTL.
- `LOGOS_GATEWAY_BUDGET_RESERVATION_STALE_MINUTES` (default `30`) — if a
  reservation is still in progress after this time, it belongs to a process that
  is gone. The gateway sets it to zero.
- `LOGOS_GATEWAY_BUDGET_RESERVATION_RECONCILE_SECONDS` (default `60`) — the
  interval at which each replica looks for such stale reservations.
- `LOGOS_WEBSERVICE_DB_POOL_SIZE` (default `100`) and
  `LOGOS_WEBSERVICE_DB_POOL_MIN_IDLE` (default `10`) — the maximum and the
  idle floor of the database connection pool of each webservice replica.
- `LOGOS_GATEWAY_DB_POOL_SIZE` (default `10`) sets the maximum database connections per Go gateway replica.
- `LOGOS_DB_MAX_CONNECTIONS` (default `200`) — `max_connections` of `logos-db`.
  It must be larger than the sum of all pools at their maximum: the replicas
  times their respective webservice and gateway pool sizes, the orchestrator pools
  (`LOGOS_DB_POOL_SIZE` + `LOGOS_DB_MAX_OVERFLOW` per process) and
  `logos-agent`. When the key cache is enabled, allow one additional PostgreSQL connection per gateway and orchestrator process for notifications.
  Each connection uses memory, so do not set a value far above
  that sum. If you add webservice replicas, then increase this value.
- `LOGOS_DB_SHARED_BUFFERS` (default `2GB`) — `shared_buffers` of `logos-db`,
  the page cache of Postgres. Use approximately 25 % of the host memory.
- A change to `LOGOS_DB_MAX_CONNECTIONS` or `LOGOS_DB_SHARED_BUFFERS` takes
  effect only after `logos-db` restarts.

Set `LOGOS_GATEWAY_MAX_IN_FLIGHT` in the core host's `.env` and recreate the gateway
containers with `docker compose --env-file .env up -d --no-deps --force-recreate logos-gateway`.

### Failover Verification

A configuration with 2 replicas does not prove that a kill of one replica is
harmless for every request. Run `scripts/gateway-failover-demo.sh` against a
stack that has 2 or more gateway replicas. The script sends a steady stream
of short unauthenticated requests to `/v1/models`. During the run, it kills one
replica with `docker kill`. The script fails unless every probe returns the
expected `401` (no API key) of the gateway. These results count as failures:
connection errors (`000`), `5xx`, and other statuses (including rate-gateway
`429`). This check covers new requests only. A killed replica can lose an
inference stream that it holds. The check does not test client recovery. The
script restarts the killed container on exit.

The gateway concurrency benchmark also tests active inference streams. CI requires
successful new requests after a fixed 5 s allowance for the routing update.
The report includes all interrupted streams. This recovery check does not prove
that an active stream survives a replica failure.

Run the check locally with two gateway replicas.

```bash
docker compose -f docker-compose.dev.yaml up -d --build --scale logos-gateway=2
scripts/gateway-failover-demo.sh http://localhost:18081 30
```

Run the script again against the core `docker-compose.yaml` stack (or a staging
deployment) before you use 2 or more replicas in PROD. Set `COMPOSE_FILE`
explicitly. The script then does not kill a replica from the default dev
compose while it probes a different URL:

```bash
COMPOSE_FILE=docker-compose.yaml \
  scripts/gateway-failover-demo.sh https://logos.example.org 30
```

## Health Endpoint

`GET /health` on the orchestrator is the health signal for external monitors.
It does not need a credential. A per-IP rate limit applies to it. The body
contains states and counts only, and no model names, provider names or errors.

| Field | Values | Meaning |
|---|---|---|
| `status` | `UP`, `DEGRADED`, `DOWN` | `UP` if the instance serves completely. `DEGRADED` if a part still serves. `DOWN` if nothing serves. |
| `local_models` | `UP`, `DOWN` | `UP` if an online worker node has 1 or more capable models. |
| `cloud_models` | `UP`, `DEGRADED`, `DOWN` | The state of the cloud providers that have a model deployment. |
| `cloud_providers_total` | number | The number of cloud providers that the inference gateway checks. |
| `cloud_providers_down` | number | The number of these providers that are down. |
| `detail` | text | The reason if `status` is not `UP`. |

The value of `cloud_models` comes from the inference gateway. The gateway
sends the cloud requests, so only the gateway knows the result. If a cloud
provider has no requests and no checks yet, then the gateway counts the
provider as up.

| `cloud_models` | Condition |
|---|---|
| `UP` | No cloud provider is down. |
| `DEGRADED` | Some cloud providers are down. |
| `DOWN` | All cloud providers are down, or the orchestrator cannot read the state from the gateway in 2 s. |
| `DOWN` | No cloud deployment exists. In this case, `cloud_models` has no effect on `status`. |

The HTTP status is `200` only if `local_models` is `UP` and `cloud_models` is
`UP`. If no cloud deployment exists, `local_models` alone sets the HTTP status.
In all other conditions, the HTTP status is `503`.

### Cloud Provider State

The gateway keeps a state for each cloud provider. It uses these results:

- **Requests.** A cloud request fails if the connection to the provider fails,
  or if the provider sends HTTP `401`, `403` or a status of `500` or more. A
  request also fails if the response body stops with a connection error. All
  other requests are a success. If the client stops the request before the
  response is complete, the gateway does not count the request.
- **Checks.** Every 60 s, the gateway checks each provider without a request
  in the last 5 min. A check sends a `GET` without credentials to the scheme
  and host of each model deployment of the provider. The gateway finds this
  host with the same rules as for requests: the endpoint of the deployment if
  it is a full URL, else the provider URL. A check uses the same connection
  settings as a request. An HTTP status below `500`, also `401` or `404`, is a
  success. A connection error, a status of `500` or more, or no answer in
  10 s is a failure. If one host fails, the check of the provider fails.

These rules prevent a fast change between up and down:

1. A provider is down after 2 failures in sequence.
2. A successful request makes the provider up again.
3. If a provider is down, 2 successful checks in sequence make it up again.
4. A check does not send credentials. Thus, a check never clears a failure
   that contains an HTTP `401` or `403` from a request. Send a request to a
   model of the provider to clear this failure.

The orchestrator reads the state from `GET /internal/cloud_health` on the
gateway. This endpoint needs `Authorization: Bearer <LOGOS_INTERNAL_SECRET>`.
Thus, set the same `LOGOS_INTERNAL_SECRET` for the orchestrator and the
gateway. Without it, `cloud_models` is `DOWN`. The endpoint shows the state,
the number of failures in sequence, the time of the last success and failure,
and a short error class for each provider. It does not show URLs or
credentials. The gateway `GET /health` stays a liveness check: it always
returns `200` while the gateway runs.

The authenticated `/metrics` endpoint of the orchestrator shows the gauge
`logos_cloud_provider_up{provider="<name>"}`. The value is `1` if the provider
is up and `0` if it is down. If the orchestrator cannot read the state from
the gateway, the gauge has no series.

## Environment Variables

All runtime configuration is in the `.env` file next to the compose file. The
[`.env.example` in the repository](https://github.com/LogosOSS/Logos/blob/main/.env.example)
documents every variable with its default. A new deployment must set these
variables:

| Variable | Core node | Worker node |
|---|---|---|
| `LOGOS_DOMAIN` | the core node's fully qualified domain. The web service also records it as the host of each deployment in the [Audit Log](roles/logos-admin.md#audit-log) | — |
| `ACME_EMAIL` | the Let's Encrypt contact address | — |
| `LOGOS_DB_PASSWORD` | required — PostgreSQL password; see Data service passwords above | — |
| `LOGOS_REDIS_PASSWORD` | required — Valkey password (legacy key name) | — |
| `LOGOS_INTERNAL_SECRET` | a strong random string — the shared secret between web service, orchestrator and inference gateway | — |
| `KEYCLOAK_ISSUER_URI` | your identity provider's issuer (`https://<idp>/realms/<realm>`) | — |
| `PROMETHEUS_API_KEY` | optional — gates `/metrics`; unset denies all | — |
| `HF_TOKEN` | optional — HuggingFace token for gated models; also distributed to connected workers | or set per worker |
| `LOGOS_URL` | — | the core node's URL, e.g. `https://logos.example.org` |
| `LOGOS_API_KEY` | — | the worker's shared key from the registration response |

These optional variables change the behavior of the capacity planner:

| Variable | Default | Effect |
|---|---|---|
| `LOGOS_IDLE_SLEEP_L1_S` | `1800` | The number of seconds that a lane can stay idle before the capacity planner puts it to sleep. A locked lane never sleeps. |

The hardware configuration of the worker is in its `config.yml`, never in `.env`.
It includes the models, the lane port range and the vLLM overrides. See the
[worker node guide](admin/worker-node.md) and the
[detailed worker setup](https://github.com/LogosOSS/Logos/blob/main/logos-orchestrator/docs/node-provider-setup.md)
for the registration request and troubleshooting.
