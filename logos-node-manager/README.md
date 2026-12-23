# Logos Node Manager

The node manager replaces the worker node container on a GPU host. It pulls the new image, starts the new container,
checks that the container comes up, and starts the previous version again if it does not. It runs as a container next to the worker, in the same compose project.

On a host that drains, the manager first asks the orchestrator to cordon the node. A cordoned node gets no new
requests, so the requests that run on it finish before the container goes. See "Draining" below.

The manager also runs on the *core* host, where Logos itself runs. There it replaces the services of the whole Logos
compose project (see "Core host"). Deployments come from the command line and, if the host obeys a Logos, from the
page Deployments of that Logos (see "Orders from Logos"). On a dedicated [agent-worker host](#dedicated-agent-worker-host),
the manager deploys the runner, workspace and relays as an independent project.

## What a deployment does

A deployment is one request to run a given image tag. The daemon takes requests one at a time, oldest first.

Before the first phase, the manager takes the compose file out of the image of the tag, if the host is set up for it (see
"Compose file from the tag"). If that fails, the deployment ends as `failed` (`pull_failed`) before it touches anything.
A deployment that goes on after a restart of the manager keeps the compose file it began with.

| Phase | What happens |
|---|---|
| `pulling` | Notes the running container, then pulls the new image. If the pull fails, nothing else happens and the running container is not touched. |
| `draining` | Asks the orchestrator to cordon the node and waits until the node has drained (see "Draining"). Without `DRAIN_ENABLED`, or without an orchestrator to ask, the phase passes at once. If Compose would leave the running container alone, the deployment ends as `unchanged` here, before the cordon (see "Draining"). |
| `swapping` | If the new image differs from the running one, keeps the running image under the name `<image>:previous`. Then runs `docker compose up -d --no-deps` for the worker service. Compose recreates the container when its image or its configuration changed. If nothing changed, the deployment ends as `unchanged`. |
| `verifying` | Waits until the container is healthy and stays healthy for the stability window (60 s). It fails if the container exits, restarts, reports `unhealthy`, runs another image, or is not healthy after `VERIFY_TIMEOUT_S` (10 minutes by default, 11 minutes in the worker compose file). After a drain it also waits until the orchestrator sees the new worker (see "Draining"). |
| `rolling_back` | Runs the previous image again. It points the compose image name back at it and recreates the container without a pull, then runs the same check. If the recreation fails, it tries again after 5 s and once more after 10 s, three attempts in all: a replacement that was cut off can leave containers behind that make the first attempt fail. |

The result of a deployment is one of these:

| Outcome | Meaning | Exit code of `deploy --wait` |
|---|---|---|
| `succeeded` | The new container runs and is healthy. | 0 |
| `unchanged` | The container already ran the requested image. | 0 |
| `rolled_back` | The new container failed, or the manager itself failed three times in a row after the swap. The previous version runs again. | 10 |
| `failed` | The deployment failed. See `failure` in the record: `pull_failed`, `drain_timeout` (the node did not drain), `drain_blocked` (the node never got its turn), `drain_unknown` (the orchestrator stopped answering after the cordon), `swap_failed`, `verify_failed` (no previous version to restore), `rollback_failed`, `internal_error`. | 11 |

`deploy --wait` ends with exit code 12 if the wait runs out before the deployment ends. The deployment itself keeps
running. Attach to it again with `node-manager wait <id>`. `deploy --until-pulled` ends with exit code 0 as soon as the
image is on the host: that code says the pull worked, not how the deployment ends. A deployment that is already over
returns its own exit code, and a failed pull returns 11.

If the manager itself fails three times in a row in one phase, for example because Docker does not answer, it gives up
on that phase. Before the swap nothing was replaced, so the deployment ends as `failed` (`internal_error`). From the
swap on, the worker may run an image that nobody checked, so the manager restores the previous version first and the
deployment ends as `rolled_back` (`internal_error`). The rollback has three attempts of its own. If they fail as well,
the deployment ends as `failed` (`rollback_failed`) and every image stays on the host.

The log of a failed container is saved in the record before the rollback removes the container. `deploy --wait`
prints it unless it is called with `--no-logs`.

### Draining

A deployment that drains does not cut the requests that run on the node. The manager works with the orchestrator,
because only the orchestrator can keep new requests from reaching the node, and it sees every request on its way to the
node.

Before it asks for anything, the manager checks whether Compose would replace the container at all. If the container
runs, runs the pulled image, and was made from the configuration that Compose would make it from now, nothing is
replaced, and the deployment ends as `unchanged`. The node is not cordoned, does not wait for its turn, and keeps
serving. The image alone does not decide this: Compose also recreates a container when a variable of the `.env` file,
the compose file or the image name changed, so such a deployment drains and replaces the container as usual. The
manager reads the hash of the configuration with `docker compose config --hash` and compares it with the hash that
Compose put on the container. It only skips the drain if it can read both and they are equal. Compose can also
recreate a container for reasons that the hash does not show, such as a changed network or volume. The next deployment
with a change applies those. Otherwise, the steps are:

1. The manager asks the orchestrator for the cordon of its node. The orchestrator knows the node from the key of the
   worker (`NODE_KEY`), so the manager can cordon its own node and no other.
2. The orchestrator grants the cordon to one node at a time. If another node is being replaced, or this node runs a
   calibration session, holds a calibration claim or hosts a benchmark, the manager asks again every `POLL_INTERVAL_S`. This goes on until the cordon is granted or
   `TURN_TIMEOUT_S` (2 hours) is over. In that case the deployment ends as `failed` (`drain_blocked`), and the
   container is not touched. The node serves as usual while it waits.
3. A cordoned node gets no new requests. The scheduler sends them to another node that serves the model. If no other
   connected node serves a model, its requests wait in the queue of the orchestrator until the node is back. They wait for
   20 minutes, or for the `timeout_s` of the client if the client sets one. The capacity planner places nothing on a
   cordoned node, and no calibration or nightly benchmark starts on it.
4. The manager asks until the node has drained. A node has drained when the orchestrator tracks no request for it (this
   includes a request that is scheduled but has not reached the worker) and the worker reports none, for 10 s in a row.
   Every call also renews the cordon, and takes it again if the orchestrator forgot it.
5. If the node has not drained after `DRAIN_TIMEOUT_S` (15 minutes from the grant), the manager gives the cordon back.
   The deployment ends as `failed` (`drain_timeout`). The running container was not touched, and it serves again.
6. When the node has drained, the swap and the checks follow. The cordon stays until the deployment ends, and then the
   manager gives it back, whatever the outcome. A cordon that its manager no longer renews expires after 30 minutes.
7. After the Docker checks, the manager waits until the orchestrator sees the new worker: connected through a new
   session, with its first status. If that does not happen within `RECONNECT_TIMEOUT_S` (5 minutes), the deployment is
   rolled back.

The record keeps the times of the drain, so a restart of the manager does not extend a limit. The events name what the
node waits for, for example the node that holds the cordon, or the number of requests that still run. That number is the
larger of the two counts, not their sum: the orchestrator tracks a request from its scheduling to its end, so a request
that runs on the worker is in both counts. The orchestrator alone knows a request that is scheduled but has not reached
the worker, and the worker alone knows one the orchestrator lost track of, for example after its restart. The record
keeps the number of requests the node still had when the cordon was granted. No new request arrives after that, so these
are the requests the drain waited for. The record also lists the models that no other node could serve while this node
was cordoned. Their requests waited for this node.

The manager skips the drain and replaces the container as before, with a note "draining skipped" in the record, if it
cannot ask the orchestrator: the address or the key is missing, the orchestrator does not know the endpoint (an older
version) or the key, or it did not answer for `ORCHESTRATOR_RETRY_WINDOW_S` (2 minutes). An orchestrator problem must not
stop the deployments that may repair it. `DRAIN_ENABLED=false` switches the whole phase off.

This holds only until the cordon is granted. After that, requests may still run, and the manager never replaces the
container without an answer that the node has drained. If the orchestrator stops answering, the manager keeps asking
until `DRAIN_TIMEOUT_S` is over. An answer that asking again cannot change (for example an unknown key) ends it at once.
The deployment then ends as `failed` (`drain_unknown`), and the running container was not touched. The manager gives the
cordon back as far as the orchestrator answers. Otherwise it expires after 30 minutes.

If the orchestrator revokes a cordon, the manager waits for another grant and a new confirmation that
the worker has drained. This applies even when the previous grant recorded zero requests. The record
survives a restart. Missing credentials or disabling the drain after a grant ends the order with
`drain_unknown` and leaves the worker in place. A retryable error after revocation uses the time
since the manager started waiting for a new grant to enforce `DRAIN_TIMEOUT_S`.

When the manager resumes `swapping` after a drain, it checks that the same deployment still holds the lease and
the same worker session is online, has reported its status and is still drained before replacing a running worker.
If the check fails or another worker has taken its place, the manager leaves the running worker in place and
reports `drain_unknown`. If Compose already replaced the old container with the target image, the manager
continues with verification. If repeated errors prevent the manager from confirming the swap, it checks the
container identity again before a forced rollback. A running original worker or an unrelated container stays
in place. If inspection keeps failing, the manager reports `rollback_failed` for manual recovery. A rollback
uses the previous Compose configuration even when the rejected release's file has disappeared.

### Reports

When a deployment has ended, the manager tells the orchestrator how, and the orchestrator notifies the Logos admins in
the web application (the bell in the header). This closes the gap of a node that drains: its job is green when the image
is pulled, and what happens later on the host would otherwise show up in the next run only.

Only the ending is reported, never the phases in between. Those stay in the record (`node-manager status`).

| Outcome | Notification | Content |
|---|---|---|
| `succeeded` | `deployment` | The title names the node and the tag. The body says how many requests were still running when the node was cordoned, how long the drain took, how many models no other node served meanwhile, and the CI run. |
| `rolled_back` | `deployment_failed` | The title says that the node was rolled back. The body gives the reason and the CI run. |
| `failed` | `deployment_failed` | The reason, for example that the node did not drain or that the pull failed, and the CI run. A `rollback_failed` says in the title that the node needs manual action. |
| `unchanged` | `deployment` | The title says that the node already runs the tag, so nothing was replaced. It is reported all the same: an admin who waits for the result of a deployment should get one, and silence would look like a failure. |

The notification goes to the role Logos admin, one per node and deployment. A rollout over several nodes therefore sends
one notification per node.

The inbox shows two lines of the body, so the body holds the short facts only. For a failure it is the first sentence of
the message of the manager, cut to 100 characters. The whole message is part of the payload of the notification, and the
events of the deployment stay in `node-manager status --logs`.

* There is no switch. The manager reports whenever it has `ORCHESTRATOR_URL` and `NODE_KEY`, with or without the drain.
  Without them it cannot reach the orchestrator, and it logs once at the start that nothing is reported.
* The call is `POST /logosdb/providers/logosnode/node-maintenance/report`. The orchestrator knows the node from the key,
  so the manager can only report for its own node. The notification is named by the node and the deployment, and the
  application server stores one notification per name. A repeated report of the same deployment is answered like the
  first one and adds no second notification, also after a restart of the orchestrator.
* The report is made after the record says the deployment is over, and it never changes the outcome. Each pass of the
  manager makes one try for a report that is due and goes on, so a report that fails does not hold up the next
  deployment. An orchestrator that does not answer is asked again after 15 seconds, then after 30, 60, 120 and 240
  seconds, and then every 5 minutes. The manager stops when the report was accepted, when the orchestrator refuses it
  in a way that asking again will not change, or when the ending is more than one hour old. The record keeps
  `reported_at` once the orchestrator has accepted it, so a stop between the end and the report does not lose it. After a
  restart the manager looks at the records once and reports the endings that were not reported, again only for one
  hour. This keeps the old records from being announced all at once when a manager that did not report yet is updated.

### What the check can see

The check uses what Docker shows from outside: the container runs, its health check passes, it does not restart, and it
runs the expected image. The health check of the worker only shows that the worker started and answers on its port. It
does not show that the worker connected to the orchestrator or loaded its models.

On a host that drains, the manager also asks the orchestrator whether the new worker connected (see "Draining"). It does
not compare the version that the worker reports, because the check of the image ID already shows which image runs. It
does not wait for the models: the capacity planner loads them when requests ask for them.

### Images on the host

Docker keeps every image it has pulled, so a host that is updated often fills up. When a deployment has ended, the
manager removes the two images it no longer needs:

* the image that the name `previous` pointed to before this deployment, which is now two versions old;
* the image that the deployment pulled, if no container runs it. This is the failed release after a rollback or a
  failed swap.

Nothing is removed before the end, because a rollback may still need the images. The previous version always stays.
After a failed rollback every image stays, so that a person can repair the host by hand. A deployment that ends at a
failed pull, or as `unchanged`, removes nothing. A deployment that ends at the drain (`drain_timeout`, `drain_blocked`)
removes the image it pulled, because no container runs it. The next try pulls it again.

The manager removes an image by its ID (`docker rmi`), so an image that a container uses, or that has more than one
name, stays. A problem during the removal is logged and does not change the result of the deployment.

An early download (see "Orders from Logos") keeps one image under the name `<image>:prefetched`. The deployment that
pulls this image takes the name away, and the rules above then apply to it. An image that no deployment takes, for
example because the core failed, stays until the next early download replaces it.

To remove every image of the manager that no container uses, run
`docker image prune -a --filter label=io.logos.component=node-manager`. A pull takes the name from the old image, so
only the label finds it, and the same call removes images that piled up in earlier updates. An image that a container
uses stays. Run it only when the new manager answers `node-manager ping`: until then, the old image is the way back.

Images built before the label existed have none: remove them once by ID with `docker rmi`.

## Compose file from the tag

Every host has a copy of its compose file, and a release that needs a new entry in it ran with the old settings until
somebody replaced the copy. With this switch the file travels with the tag instead:

```bash
# in the .env of the host
NODE_MANAGER_COMPOSE_FROM_TAG=true
```

The switch is off by default. It is read at the start of every deployment, so a change needs no restart.

* The image of the manager, `<REGISTRY>/logos-node-manager:<tag>`, carries the compose files of the commit it was built
  from: `/compose/core.yaml` for a core host, `/compose/worker.yml` for a GPU worker and `/compose/agent-worker.yaml`
  for a dedicated agent worker. It also carries `/compose/agent-worker-deployer.yml` for the agent deployer and
  `/compose/deployer.yml`, the file of the core deployer, which the self-update reads (see "Self-update"). The label
  `io.logos.compose-bundle` says so. Its value is the version of the layout, which is `1`: a new file in the layout does
  not change it, because a manager that does not know the file does not read it. The build of the image has the root of
  the repository as its context for this reason.
* At the start of a deployment, the manager pulls that image, makes a container from it that it never starts, copies the
  file of its host kind out of it and removes the container. It keeps the file in `<state dir>/compose/<deployment id>/`.
  Then it checks the file with `docker compose config -q` and the `.env` file of the host. A missing variable that the
  file requires shows up here, before anything runs.
* The manager uses the same Compose file to pull, replace and verify the deployment. It keeps using that file after
  a restart, even if the tag has moved.
* Core and GPU worker rollbacks use the last successful Compose file in `<state dir>/compose/.current` when available.
  The manager saves the successful outcome before replacing that file or switching back to the host file. A pending
  marker in `<state dir>/deployments` ties the change to the order. After a restart the manager checks the saved
  outcome and finishes any pending change before processing another deployment. If the file cannot be updated, the
  manager keeps reporting and retries. The previous file stays available while verification is incomplete.
* A relative path in the file, for example `./config.yml`, means the project directory of the host. The manager passes it
  with `--project-directory`.
* A core or GPU-worker deployer can use its host Compose file when an older image has no bundle. An agent-worker
  deployer requires both application and deployer definitions from a build that supports dedicated workers.
* Any other problem ends the deployment as `failed` (`pull_failed`) before it touches anything: the image cannot be
  downloaded, it has a layout that this manager does not know (update the node manager), the file is empty or far too
  large, or the file does not work with the `.env` file.
* `node-manager status <id>` shows which file a deployment used. A person who repairs a host by hand must use that file
  and not the copy on the host, or Compose recreates the services with the settings of the copy.
* These files are not part of it, and stay on the host: the `.env`, and what the worker compose file mounts from the
  project directory (`config.yml`, `certs`, `chat-templates`, `data`).

## Self-update

The manager can replace itself with the image of a tag. A container cannot do that alone: Compose stops the old container
before it starts the new one, and that stops the process that does the work, so the replacement would end half done. A
second container, the **helper**, does the swap.

```bash
# in the .env of the host: update the manager after each deployment that went well (off by default)
NODE_MANAGER_SELF_UPDATE=true
```

The switch is read from the `.env` file every time, so a change needs no restart. Without it nothing happens on its own.
A person can always ask for an update:

```bash
docker exec logos-node-manager node-manager self-update --tag <tag>
docker exec logos-node-manager node-manager self-update-status
```

On a core host the container is `logos-deployer`. The first command returns at once: the manager restarts during the
update, so a command that waited in its container would end with it. Run the second command afterwards. It asks the new
manager.

How it goes:

1. **The request** is a record in `<state dir>/self-update/`. It comes from the command, or from the end of a deployment
   that ended as `succeeded` or `unchanged`. A deployment that failed or was rolled back is not followed by one. A
   request runs when no deployment waits, and its id is the id of the deployment. If a newer request waits, the older
   one ends as `unchanged` at once: only the tag of the last one matters, and the manager swaps once.
2. **The checks.** The manager must run in the container named for it (`logos-node-manager`, on a core host
   `logos-deployer`), and Compose must have made that container as the service of the project. Otherwise `docker compose`
   would start a second container with the same name. If not, the request ends as `failed` (`not_eligible`) before
   anything is touched.
3. **The image.** The manager takes the compose file of its service out of the image of the tag if the host is set to
   (see "Compose file from the tag"), pulls the image that its service names for the tag, and compares it with the one
   it runs. The same image ends the request as `unchanged`. A `NODE_MANAGER_IMAGE_TAG` in the
   `.env` file keeps the service on that tag, as before, so the tag of the update does not change it.
4. **The hand-over.** For another image, the manager saves the record and starts the helper: a container named
   `nm-self-update`, made from the image that the manager runs now, the version that is known to work. It has the volumes of
   the manager (the Docker socket, the project directory and the state directory, with the same modes), the same
   hardening, and no network. The settings of the manager reach it as variables, without the keys. From now on the manager
   starts no deployment until the helper is done. An order that arrives meanwhile waits in the queue.
5. **The swap.** The helper gives the old image the name `<image>:previous`, recreates the service with
   `docker compose up -d --no-deps` and no pull (the image is on the host already), and waits until the new container is
   healthy and stays so for `STABILITY_WINDOW_S`. `SELF_VERIFY_TIMEOUT_S` limits the wait for the first healthy state.
6. **The way back.** If the new manager does not come up, the helper restores the old image the way the rollback of a
   worker does, with the compose file that made the old manager. The request ends as `rolled_back`, and its `failure`
   says why (`verify_failed`, `swap_failed` or `internal_error`). If the way back fails too, it ends as `failed`
   (`rollback_failed`) and every image stays.
7. **The clean-up.** The new manager removes the stopped helper, and after a success the old image. After a rollback it
   removes the image that did not run. A success that nobody checked (see below) is the exception: the old image stays
   as the way back, held by a container that is never started (`nm-self-update-kept-<id>`), until a later request ends
   as `succeeded` after its checks and removes the container and the image. Then the manager deletes the oldest
   finished records beyond the 10 newest, with the compose files that they took out of images. A record stays while the
   running manager was made from a compose file of its directory, because the way back of the next update starts from
   that file, and while it keeps an old image.

Every step can be repeated, and every step is in the record. If the helper ends without a result, for example because the
host restarts, the manager that runs then (the old one or the new one) finishes the record from what Docker shows, and
says so in the record. If it finds the new manager running, the request ends as `succeeded`, but nobody checked the new
manager for the stability window: the record has `previous_kept: true`, and a container that is never started
(`nm-self-update-kept-<id>`) holds the old image on the host, so that no image prune removes it. A helper that runs
longer than an hour is removed and the request ends as `failed` (`timed_out`), so a stuck helper cannot hold the
deployments for ever.

The compose file of the manager's own service comes from the image of the tag, if `NODE_MANAGER_COMPOSE_FROM_TAG` is on:
on a worker host it is `worker.yml`, which holds the service of the manager next to the worker, and on a core host it is
`deployer.yml`. An image without it, for example an older one, is no error: the update then uses the compose file of the
host (`SELF_COMPOSE_FILE`). The manager checks the file with `docker compose config -q` first.

**The first update by hand.** A manager without this code cannot update itself. Update it once by hand, with
`docker compose up -d` for its service. After that it can do it itself.

**If a host is left in between.** The helper keeps the swap short, but a host that restarts at the wrong moment can be left
with no manager container. The worker, or Logos on a core host, is not touched by this. Look at the record
(`<state dir>/self-update/<id>.json`) and at the images (`docker images`, the name `<image>:previous` is the old manager),
then start the service by hand:

```bash
docker compose -p <project> -f <compose file> --env-file <.env> up -d --no-deps <service>
```

The project, the compose file and the service are the ones of the manager's own service (see `SELF_*` under
"Configuration"). Use `IMAGE_TAG=<tag>` in front of the command to choose the tag.

**If the new manager misbehaves after a success that nobody checked.** The record has `previous_kept: true` and names the
old image (`previous_image_id`). The name `<image>:previous` points to it until another swap moves the name. Start the
service as above with `NODE_MANAGER_IMAGE_TAG=previous` in front of the command (it wins over the `.env` file). If the
name has moved, give the old image a name first (`docker tag <previous_image_id> <image>:rescue`) and use that tag
instead. Compose does not pull an image that is on the host already. The container `nm-self-update-kept-<id>` holds that
image against every image prune. A later request that ends as `succeeded` after its checks removes the container and the
image. Remove the container by hand (`docker rm`) if you do not want to wait for that.

## Orders from Logos

A host obeys one Logos: the Logos of its own environment. The manager asks that Logos for orders, and tells it how the
deployments go. A host never obeys the Logos of another environment, so Dev cannot deploy Prod, and Prod cannot deploy
Dev. Nothing calls into the host: the manager only makes outgoing requests, so it still has no port and no server. The
address is `NODE_MANAGER_LOGOS_URL`. The key depends on the kind of host:

* A **worker** is known to Logos by its worker key, `LOGOS_API_KEY`. This is the key that the worker also uses with the
  orchestrator, and the manager already has it as `NODE_MANAGER_NODE_KEY`. A worker has no deployer key, and its manager
  does not read `NODE_MANAGER_DEPLOYER_KEY`. Its row on the page Deployments appears when its manager asks Logos for
  orders for the first time. The worker compose file builds the address from `LOGOS_URL`.
* A **core host** has no worker key. It has a deployer key that its Logos made on the page Deployments:
  `NODE_MANAGER_DEPLOYER_KEY`. The core compose file builds it from `LOGOS_DEPLOYER_KEY`, and the address from the domain
  of the host (`LOGOS_DOMAIN`). Inside the core deployer container, Docker maps that domain to the host gateway.
  Polls reach the HTTPS proxy on the same host and use the configured domain for TLS verification.
* An **agent worker** has its own registered deployer key in `LOGOS_DEPLOYER_KEY` and polls the instance at `LOGOS_URL`.
  The worker process authenticates inference and session traffic separately using its relay key file.

Without the address and the key, the host takes no orders from Logos.

* **Orders.** One thread sends `POST /api/deployments/deployer/poll` with the key in the header
  `Authorization: Bearer`. Logos holds the request until an order appears or `ORDER_WAIT_S` (25 s) pass. An order starts
  within seconds, and an idle host makes about 3 requests a minute. The request also tells Logos that the host is
  alive: the page greys out the button while the core deployer was not seen for 90 s.
* **The order.** An order is a deployment id, a tag, who started it and the kind of host it is for. The manager checks
  the id and the tag with the same patterns as for the command line, and checks that the kind of host fits (a worker
  takes no order for a core). The kind shows that a host has the key of another host. It writes the order to the state
  directory like any other request, so the queue, the phases and the time limits are the same. An order that is
  repeated gives the same deployment, even when the state directory no longer accepts writes. Invalid orders are
  refused in the next report, and Logos ends the step as failed. After a storage error the manager asks Logos again
  with the same backoff as for a failed poll. An order that was never saved must still be offered by Logos before
  it can run. A previously saved order stays in the queue, even after a timeout in Logos.
* **Early download.** A worker gets its order only when the core of the deployment succeeded, and its manager can
  download the new image while it waits. A worker sends `known_prefetch` with each request for orders: the id of the
  last announcement it got, empty before the first one. While the worker waits for a core, Logos answers with an
  announcement (`prefetch`: the id of the deployment and the tag), at once if it is new. It is no order. When no
  deployment is queued, the manager runs `docker compose pull` for the worker service, with the compose file that ran
  last. A deployment that is ordered during the download starts when the download ends. The name of the tag goes back to
  the image that it had before, so a `docker compose up` by hand starts what it would have started before. The new image
  is kept as `<image>:prefetched` (see "Images on the host"). The log of the deployment that takes this image says that
  it was downloaded early. If the pull times out or fails, the manager checks for a changed tag and restores the
  previous image reference. If the manager cannot verify the tag, it leaves the tag in place and reports the error.
  Only the manager should write release tags during an early download. Docker cannot detect a concurrent change
  when it restores a tag. A core host receives its order first and does not download early.
* **Recovery of a release tag.** After the manager verifies a tag change, it saves the previous and downloaded
  image IDs in `.prefetch-restore` in the state directory. An empty previous ID means that the tag was absent.
  On restart the manager checks the Compose reference, the current tag and the worker container before it retries
  restoration. A new tag owner or a worker that already uses the new image under this name takes precedence.
  If the old Compose configuration cannot be read, the manager clears the marker only when Docker confirms
  that the tag already has its original image or is absent as before. Otherwise, queued orders wait for recovery.
  The manager retains an invalid record or a record for a missing previous image as `.prefetch-restore.manual-*`
  and logs a warning. Check the image before a manual restart in these cases. Also check it if the manager stopped
  during the pull or before it could save the verified change. The manager cannot identify a change in that interval.
* **State of an early download.** The recovery file contains no deployment order. The manager sends `early_download` with its report,
  the id of the announcement, the state (`downloading`, `downloaded` or `failed`) and, for a failed download, the reason.
  Only the newest state is sent, until a report reaches Logos. Logos shows it on the step of the worker as long as that
  step has nothing else to show. A download that fails ends no deployment, because the deployment pulls again.
* **Reports.** One thread sends `POST /api/deployments/deployer/report`. A report carries the whole state of a
  deployment (phase, outcome, message, events, the end of a failure log), so a lost report is made up by the next one. A
  deployment in progress is reported when it changes and at least every `REPORT_INTERVAL_S` (20 s): Logos reads the
  reports as a sign of life, and ends a step that stays silent for 30 minutes as timed out. The first report of an order
  also tells Logos that the order was taken. A finished deployment is reported until Logos took it, for up to 24 hours.
  If Logos does not answer, the manager asks again after 5 s, then after twice as long each time, up to 5 minutes. A
  report never changes how a deployment ends.
* **Notifications.** A deployment that came from Logos is not reported to the orchestrator (see "Reports"): Logos
  notifies its admins itself. A deployment from the command line is reported to the orchestrator as before.

## Core host

With `NODE_MANAGER_KIND=core` the manager replaces the services of the Logos compose project instead of one worker
container. The compose file `docker-compose.core.yml` of this directory starts it as a project of its own
(`logos-deployer`), next to the project `logos`. This is required: the command `docker compose up -d --remove-orphans`
of a deployment would otherwise restart the manager in the middle of its own deployment, or remove it as an orphan.

| Phase | What happens |
|---|---|
| `pulling` | Notes the containers of the project and keeps their images under the local tag `node-manager-rollback`. Then runs `docker compose pull` for every service and checks that the host has the source of every bind mount that says `create_host_path: false`: Docker would refuse such a container only after Compose stopped the old one. If the pull or this check fails, the running services are not touched. |
| `draining` | Passes at once. The core has no node to cordon. |
| `swapping` | Runs `docker compose up -d --remove-orphans --scale <service>=<n>`. The number comes from `LOGOS_WEBSERVICE_REPLICAS` in the `.env` (1 if it is missing or not a number). If every container is the one that ran before, nothing is replaced and the phase `verifying` follows. |
| `verifying` | Waits until each active service has its configured number of running containers, including separate webservice and gateway replica counts, until every health check reports `healthy`, until no new container restarted, exited with an error or reports `unhealthy`, and until `NODE_MANAGER_CORE_HEALTH_URL` answers. All of it must hold for the stability window. The time limit is `CORE_VERIFY_TIMEOUT_S` (15 minutes). The new webservice applies its database migrations first, and the orchestrator counts as healthy once it answers at all. A container that the deployment did not replace and that reports `unhealthy` is waited for like one that is not ready yet. If nothing was replaced, the deployment ends as `unchanged` when all of this holds. |
| `rolling_back` | Runs `docker compose up` with the compose file that ran before and checks the services like a new version. `IMAGE_TAG` is the tag that ran before while it still names the kept images on the host: Compose then leaves the containers alone that the failed deployment did not replace, and a later deployment of that tag has nothing to replace. If the tag has moved on (`latest`), `IMAGE_TAG` is `node-manager-rollback`, and Compose makes every service anew. The deployment ends as `rolled_back`, or as `failed` (`rollback_failed`) when the previous version does not come up either. |

* **A failed core rolls back.** When `docker compose up` fails or the check does not pass, the manager starts the
  images that ran before with the compose file that ran before. The record keeps the reason (`swap_failed` or
  `verify_failed`) and the end of the log of the services that failed. The workers of the plan do not start.
* **A rollback is not a restore.** The new webservice may already have changed the database structure. Its migrations
  only add to the structure, so the previous version usually runs on it, and its check decides. A deployment cannot
  roll back when the images could not be kept or when it is unknown which compose file ran (the first deployment that
  takes its compose file from the tag, before any deployment ended well). It then ends as `failed`, and a person decides
  whether to fix forward or restore a backup.
* **After a success** the core manager removes unused images. A legacy core runner that starts local sessions
  still receives the workspace image configured in its running container. With dedicated agent workers the core
  hosts the relay and each worker downloads its own workspace image.
* **The address that must answer** is `<Logos>/api/info` by default (`NODE_MANAGER_LOGOS_URL`). It
  shows that the whole way, from the proxy to the webservice, works. Set `NODE_MANAGER_CORE_HEALTH_URL` to check another
  address. The check cannot be switched off.
* **The registry login** is read from the directory `.docker` of the Logos directory (the compose file sets
  `DOCKER_CONFIG` to it). GHCR needs no login. To pull from another registry that needs one (`REGISTRY` in the `.env`
  file), run `DOCKER_CONFIG=/opt/logos/.docker docker login <registry>` on the host. A new login is visible at once. A
  pull from a registry that needs a login fails without it, and the running services are not touched.

## Dedicated agent-worker host

A dedicated Linux Docker engine runs one agent worker. Its deployer polls Logos with its own `agent_worker` key.
Provision the worker identity, key file and host settings as described in the [agent-worker guide](../docs/admin/agent-worker.md).
In the same project directory add these settings to the worker's existing `.env`:

```dotenv
LOGOS_URL=https://logos.example
LOGOS_DEPLOYER_KEY=<deployer key issued by this Logos for the agent-worker host>
```

The relay key lives in `LOGOS_AGENT_KEY_DIR/agent_worker_key` and authenticates worker operations. Register the
deployment credential separately on **Deployments**. Use the same environment and Logos instance for both.
If the registry requires authentication, run `DOCKER_CONFIG=/opt/logos-agent-worker/.docker docker login <registry>`
on the worker and set `REGISTRY` in its `.env`.

Run the installer on the worker with a published build that includes the dedicated worker bundle:

```bash
sudo logos-node-manager/install-agent-worker-deployer.sh <build-tag> /opt/logos-agent-worker
```

Use a full commit tag, a `pr-<number>-<full-commit>` tag, or a release version. The installer extracts both definitions
from the chosen node-manager image, validates the host configuration and starts the independent
`logos-agent-worker-deployer` project. An existing standalone worker can be adopted in its original project directory;
retain its `.env`, key directory, Compose project name `logos-agent-worker` and named volumes. The installer leaves
the running worker in place. A fresh worker starts on its first deployment order.

The build selects the Agent layout once for the whole Compose bundle. A publisher that builds the dedicated API and
relay images sets `AGENT_IMAGE_LAYOUT=split` when building the manager. Publishers with only the combined runner image
use the default `combined` layout. In this layout Core runs the API from the selected runner tag and both relays use
the same immutable digest as the worker. They retain their separate entry points, networks and health checks.
A failed image pull never switches layouts.

Once the deployer is online, start the deployment in Logos. After the core step succeeds, the worker takes its own
step, pulls `logos-agent`, `logos-agent-workspace` and, for a split bundle, `logos-agent-model-relay`. It records
their distribution digests before updating containers. Older bundles use the runner image for their relays. On the first
upgrade, an older deployer starts the Go relays from the runner image and then updates itself. Its next order with a
split bundle pins the separate image for the local and cloud model relays. The egress proxy uses the runner image.
Every attempt for the same order uses those immutable image references and its saved Compose bundle. The workspace
preparation job must exit successfully. The runner and all three relays must report healthy.
The runner's health includes its authenticated heartbeat, Docker connectivity, recovered session assignments, and the
presence of the workspace image. A failed step records its service logs; fix the host and start another deployment.
Worker identity and workspace volumes survive replacement. The worker host performs no GPU drain or global image prune.

The agent deployer takes `agent-worker.yaml` and its own `agent-worker-deployer.yml` from the build. A build predating
this layout fails before any worker services are replaced. Self-update follows a successful deployment by default.
Set `NODE_MANAGER_SELF_UPDATE=false` in the host's `.env` to hold the existing manager version.

## Use

On a worker host, the manager is the service `logos-node-manager` in `logos-workernode/docker-compose.yml`. It belongs
to the compose profile `node-manager`, so it only exists on hosts that enable that profile:

```bash
# in the .env of the worker
COMPOSE_PROFILES=node-manager
```

Set `NODE_MANAGER_DRAIN_ENABLED` in the same file: `true` drains the node before each swap, `false` replaces the
container at once. The orchestrator keeps at most one node out of service. Set the drain on every worker: a worker
without it does not wait for a node that still drains.

The image of the service is `${REGISTRY}/logos-node-manager`. The default registry is `ghcr.io/logososs`, the public GHCR
namespace of Logos. It carries the images of `main` (tags `latest` and the full commit hash), of pull requests (tags
`pr-<number>` and `pr-<number>-<commit hash>`) and of releases (a version such as `1.0.2`). Set `IMAGE_TAG` in the
`.env` of the worker to pull a tag other than `latest`.

The service needs two things from the host:

* the Docker socket, so it can run `docker`;
* the worker directory, mounted at the same path as on the host (Compose turns relative bind mounts into absolute host
  paths before it sends them to the Docker engine).

GHCR needs no login. To pull from another registry that needs one (`REGISTRY` in the `.env` file), the manager reads the
login from the directory `.docker` of the worker directory. The compose file sets `DOCKER_CONFIG` to this directory.
Because the directory is part of the mount of the worker directory, the login does not depend on the user who runs
`docker compose`. A new login is visible at once. Run this command on the host:

```bash
DOCKER_CONFIG=/opt/logos-workernode/.docker docker login <registry>
```

A host without a login still starts the service. Only a pull from a registry that needs a login fails, and the
deployment ends as `pull_failed`. The running worker is not touched. At the start, the log of the manager shows whether
it finds a login file.

The socket is root on the host. "Security model" below says what that allows and how the container is limited.

Commands (run them with `docker exec logos-node-manager node-manager …`):

| Command | Purpose |
|---|---|
| `run` | Start the daemon. This is the main process of the container. |
| `deploy --id ID --tag TAG [--wait \| --until-pulled] [--timeout S] [--requested-by TEXT] [--no-logs]` | Queue a deployment. With `--wait`, follow it and exit with its result. With `--until-pulled`, follow it until the image is on the host and exit then. Repeating an id attaches to the existing deployment. |
| `wait ID [--timeout S]` | Follow a deployment that is already queued. |
| `status [ID] [--json] [--logs]` | Show a deployment with its events. Without an id, the latest one. `--logs` adds the log of a failed container. |
| `ping` | Exit 0 if the daemon is alive. The container health check uses it. |
| `self-update --tag TAG [--id ID] [--requested-by TEXT]` | Queue the replacement of the manager itself with the image of a tag (see "Self-update"). It returns at once. |
| `self-update-status [ID] [--json]` | Show a self-update with its events. Without an id, the latest one. |
| `self-update-run ID` | The command of the helper that does the swap. The manager starts it, and nobody needs to. |

The requested tag reaches Compose as the `IMAGE_TAG` process variable. A process variable beats the `.env` file, so a
later rewrite of that file cannot change what an earlier request deploys.

The tags `previous` and `prefetched` cannot be deployed. The manager uses the local name `<image>:previous` for the
version that ran before, and it moves that name to the running image before the swap. It uses `<image>:prefetched` for
an image that it downloaded early (see "Images on the host"). `deploy` refuses both tags with exit code 2.

## State

The state directory is `<worker directory>/node-manager`. It holds one JSON file per deployment in `deployments/`, one
for each self-update in `self-update/`, and a `heartbeat` file. Every write replaces the file atomically. The record is
the memory of the manager: if the manager stops in the middle of a deployment, for example because its own container is
recreated, the next start continues from the recorded phase. Every step can be repeated. The record also holds the
events of the deployment and, after a failure, the end of the log of the failed container. This is where to look when a
deployment ended after the job that asked for it, and `docker logs logos-node-manager` is gone because a later run
recreated the service. The manager keeps the 30 newest finished deployment records and the 10 newest finished self-update records. A file in `deployments/` whose name is not a
valid deployment id is ignored and logged once.

If a manager connected to Logos restarts with a readable deployment queue but cannot write its first heartbeat,
it reports the pending deployments as paused. It retries the heartbeat every five seconds. It starts no download,
accepts no new order and leaves the containers alone until that write succeeds. A cancelled plan or a timeout
in the web application does not remove a pending order from disk.

## Configuration

All settings are environment variables with the prefix `NODE_MANAGER_`.

| Variable | Default | Meaning |
|---|---|---|
| `PROJECT_DIR` | `/opt/logos-workernode` | The compose project of the worker. |
| `COMPOSE_FILE`, `ENV_FILE` | `<PROJECT_DIR>/docker-compose.yml`, `<PROJECT_DIR>/.env` | |
| `PROJECT_NAME` | derived from the directory name | The compose project name. |
| `SERVICE`, `CONTAINER` | `logos-workernode` | The worker service and its container. |
| `STATE_DIR` | `<PROJECT_DIR>/node-manager` | |
| `PULL_TIMEOUT_S` | 1800 | |
| `SWAP_TIMEOUT_S` | 300 | The old container can take 2 minutes to stop. |
| `VERIFY_TIMEOUT_S` | 600 | How long to wait for the first healthy state. The worker compose file sets 660: it must stay at least 35 s above the start period of the worker health check (10 minutes). |
| `ROLLBACK_VERIFY_TIMEOUT_S` | 300 | |
| `STABILITY_WINDOW_S` | 60 | How long the container must stay healthy. 0 switches the wait off. |
| `POLL_INTERVAL_S`, `LOOP_INTERVAL_S` | 5, 2 | |
| `DRAIN_ENABLED` | false | Whether a deployment drains the node before it replaces the container (see "Draining"). It needs `ORCHESTRATOR_URL` and `NODE_KEY`. The worker compose file sets it from `NODE_MANAGER_DRAIN_ENABLED` in the `.env` of the worker. |
| `ORCHESTRATOR_URL`, `NODE_KEY` | empty | The address of the orchestrator and the key of the worker. The worker compose file passes `LOGOS_URL` and `LOGOS_API_KEY` of the `.env`. The drain needs them, and the report of the end of a deployment (see "Reports") as well. On a worker, `NODE_KEY` is also the key for the orders from Logos (see `DEPLOYER_KEY`). |
| `DRAIN_TIMEOUT_S` | 900 | How long the node may take to drain, counted from the grant of the cordon. |
| `TURN_TIMEOUT_S` | 7200 | How long the manager waits for the cordon while another node is being replaced. |
| `ORCHESTRATOR_RETRY_WINDOW_S` | 120 | How long the manager asks one call again while the orchestrator does not answer. Before the cordon is granted, the drain is skipped after that. After the cordon is granted, the manager asks again until `DRAIN_TIMEOUT_S` is over. |
| `ORCHESTRATOR_TIMEOUT_S` | 15 | The time limit of one call to the orchestrator. |
| `RECONNECT_TIMEOUT_S` | 300 | How long the new worker may take to show up at the orchestrator after the Docker checks passed. |
| `LOG_LEVEL` | `INFO` | |
| `KIND` | `worker` | `worker`, `core` or `agent_worker`. Anything else counts as `worker`. A core host has other defaults: `PROJECT_DIR` is `/opt/logos` and `COMPOSE_FILE` is `<PROJECT_DIR>/docker-compose.yaml`. |
| `LOGOS_URL`, `DEPLOYER_KEY` | empty | The Logos that this host obeys: its address, and the key that this Logos made for the deployer of a core or agent-worker host (see "Orders from Logos"). A worker has no deployer key and does not read `DEPLOYER_KEY`: it uses `NODE_KEY`, the worker key. A core host does not read `NODE_KEY`. Without the address and the key, only the command line gives orders. |
| `ORDER_WAIT_S`, `ORDER_TIMEOUT_MARGIN_S` | 25, 15 | How long a request for orders waits at Logos, and the margin that the connection gets on top of it. |
| `REPORT_INTERVAL_S` | 20 | How often a deployment in progress is reported to Logos when nothing changed. |
| `SCALE_SERVICE`, `REPLICAS_VARIABLE` | `logos-webservice`, `LOGOS_WEBSERVICE_REPLICAS` | Core host: the service scaled explicitly by the deployer and its replica count. The readiness check also waits for every Go inference gateway configured by `LOGOS_GATEWAY_REPLICAS`, which defaults to one. |
| `CORE_VERIFY_TIMEOUT_S` | 900 | Core host: how long the services get to come up. |
| `CORE_HEALTH_URL` | `<Logos>/api/info` | Core host: the address that must answer after a deployment. Empty or not set: the default. The check cannot be switched off. |
| `SELF_PROJECT_NAME`, `SELF_SERVICE`, `SELF_CONTAINER` | worker: the project of the worker, `logos-node-manager`, `logos-node-manager`. Core: `logos-deployer` for all three | The manager's own service, which a self-update replaces (see "Self-update"). |
| `SELF_COMPOSE_FILE` | worker: `COMPOSE_FILE`. Core: `<PROJECT_DIR>/docker-compose.deployer.yml` | The compose file that defines that service. |
| `SELF_VERIFY_TIMEOUT_S` | 180 | How long the new manager gets to become healthy after the swap. Its health check runs every 30 s, and the first run comes one interval after the start. |

A missing, malformed or non-positive timeout falls back to its default.

A few settings are not environment variables of the container. The manager reads them from the `.env` file of the host
at the start of every deployment, so a change needs no restart: `REGISTRY`, `NODE_MANAGER_COMPOSE_FROM_TAG` (see
"Compose file from the tag") and `NODE_MANAGER_SELF_UPDATE` (see "Self-update").

## Rules the code keeps

* Only `docker compose` creates the worker container, so Compose stays the one definition of its GPUs, volumes and
  limits.
* `docker compose config` is only called with `--images`. Its normal output contains the resolved environment, which
  holds secrets. No output of it is logged, and neither is the environment of a command.
* A command that runs out of time is stopped together with every process it started: the group gets SIGTERM, and
  SIGKILL after 10 s. No old command goes on while the manager moves to the next step. What the Docker engine has
  already begun, for example stopping a container, goes on and is not undone. The rollback tries again for this reason.
* The manager of a worker host never runs a global image prune. When a deployment has ended it removes only the images
  listed under "Images on the host", by ID. An early download removes only the image of an earlier one that no
  deployment took. The core deployer prunes the images that no container uses after a success (see "Core host").
* The container is replaced only after a fresh answer of the orchestrator that the node has drained. The record is saved
  with that answer before the swap begins.
* A deployment that held the cordon gives it back on every ending, before the record says it is over. The key of the
  node is sent in the body of a request and is never written to a log or to a record.
* A report of the ending is made after the record is over and never changes the outcome. The record keeps when the
  orchestrator accepted it, so an ending is reported once.

## Security model

The manager controls the Docker engine of the host through the mounted socket. That socket is root on the host: a
process that can use it can start any container with any mount. A read-only mount does not change this, because the
engine API is not read-only. The manager cannot do its job without the socket, because its job is to run `docker compose`
for the worker. The risk is accepted for these reasons:

* The manager has no way in from the network. It publishes no port and runs no server. It is reached with
  `docker exec`, which needs access to `docker` on the host (root-equivalent anyway), and through the files in its state
  directory. Whoever can write there can queue a deployment of any tag that exists in the registry.
* The lines out are the HTTPS calls to the orchestrator for the drain, and, if the host has a key for it, the calls to
  its Logos for orders and reports (see "Orders from Logos"). Nothing is reached from outside. The manager of a worker
  authenticates with the key of the worker, which Compose passes in its environment, for the drain and for the calls to
  Logos. The container can read the `.env` with that key anyway, so it gains no secret. The key lets it cordon its own
  node, fetch the orders of its own host and report on them, and nothing else: Logos ignores a report about the step of
  another host. A person with the key can do the same from any machine, as they could already connect as the worker.
  The manager of a core host has no worker key. It authenticates with the deployer key that Logos made for it.
* Every command is an argument list and never goes through a shell. The command line checks a deployment id and a tag
  against strict patterns before it accepts a request. The free text of `--requested-by` is only stored in the record.
  An order from Logos goes through the same checks, and the manager takes nothing else from it that reaches a command.
  A Logos can therefore order any tag that exists in the registry for its own hosts, and nothing more. Prod accepts
  only builds of `main` and release versions such as `1.0.2`, which Logos checks before it makes the order. A host obeys its
  own Logos only, so no other Logos can order anything on it.
* The key that a Logos made for a host fetches the orders of that host and reports for that host only. It cannot place
  an order or read anything else. Logos stores only a hash of the key.
* The container sees little of the host: the worker directory (read-only), its own state directory and the socket. The
  worker directory includes the `.env` with the secrets of the worker, because Compose needs that file, and the Docker
  login in `.docker`. No output of `docker compose config` and no environment is logged (see "Rules the code keeps").
* With `NODE_MANAGER_COMPOSE_FROM_TAG`, the compose file comes from the registry (see "Compose file from the tag").
  Compose treats a compose file as trusted input: it can ask for privileged containers and for any host mount. Whoever
  can push an image to the tag of the registry then decides what runs as root on that host. This is already true of the
  image of the manager itself, which holds the socket, but that image changes only when a person updates it. Keep push
  access to the registry limited, and let Prod take only builds of `main` and release versions such as `1.0.2` (Logos
  checks that before it makes the order). The manager checks the file with `docker compose config -q` and does not judge what
  it asks for.
* A self-update starts a second container, the helper, which also holds the socket. It has no more than the manager has:
  the volumes of the manager with the same modes (`--volumes-from`), the same hardening and no network. It gets the
  settings of the manager as variables, and no key: a name that ends in `KEY`, `PASSWORD`, `TOKEN` or `SECRET` stays out,
  and a variable is named on the command line without its value. The helper runs the image that the manager runs, so
  no other code gets the socket. It exists for the time of a swap. The compose file that it uses is checked, not judged,
  as for a deployment.

The container gets nothing more than that. It starts with `no-new-privileges`, drops all Linux capabilities except
`DAC_OVERRIDE`, and has a read-only root filesystem with a 16 MB `/tmp`. `DAC_OVERRIDE` stays because the manager runs
as root and must read files of the deploy user, for example a `.env` with mode 600, and write a state directory that the
deploy user owns. Without it, root cannot do either. This hardening limits what a compromised manager can do inside its
own container. It does not limit what the socket allows. The smoke test runs the manager with the same options.

A socket proxy that allows only some API calls was considered and not added. It filters by URL and method, not by the
content of a request. The manager has to create containers, and a request to create one can mount the whole disk of the
host. A proxy would add a second container that holds the socket and would not remove the root access.

For operators:

* Use a registry account that can pull but not push, for the login in `.docker` of the project directory. The manager
  can read it, and so can every user who can read the project directory.
* Limit who can run `docker` and `docker exec` on the host, and who can write to the state directory. These users are
  root-equivalent with or without the manager.

For people who change the code:

* Do not publish a port or add a network listener.
* Do not start a command through a shell. Check every value that comes from outside before it reaches a command.
* Do not write the key of the node, or a request that carries it, to a log or a record.
* Do not mount more of the host into the container, and do not add capabilities.
* Do not give the helper of the self-update more than the manager has: no other mount, no network, no secret.

## Tests

The production image runs the Go binary in `go/`. Its tests exercise the daemon, CLI, persisted records, Docker commands and HTTP protocols. Run them with a local Go toolchain:

```bash
cd logos-node-manager/go
go test -race ./...
```

The Go unit tests simulate Docker and exercise persisted deployment records without a running engine.

`tests/smoke/run-smoke.sh` runs the real manager container against a dummy worker, with real Docker, a local registry
and no GPU. It covers a normal deployment, a broken release that is rolled back, a tag that does not exist, a deployment
with nothing to change, a manager that restarts in the middle of a deployment, and a later release that removes the
image from two versions back. After each of them it counts the images on the host, to see that none is left without a
purpose. Four more checks use real Docker for the parts that the unit tests can only simulate: the compose file taken out
of the image of a tag (including that a relative path in it still means the project directory of the host, and the
fallback for a tag without such an image), the replacement of the manager by the image of another tag (the manager that
runs afterwards, a worker that stays as it was, a helper that is gone), the way back to the old manager when the new
image does not come up, and the update that follows a deployment on its own. The script builds the image of the manager
from the root of the repository, like the build of the image. It needs a running Docker engine and network access to pull
the base images.

The [container benchmark](../benchmarks/node_manager/README.md) compares command latency, daemon startup and idle memory for both images.

## Limits of this version

Without the drain (`DRAIN_ENABLED` false, or no orchestrator to ask), running requests are not waited for. A deployment
replaces the container at once, as a manual `docker compose up` does. With the drain:

* **The cordon lives in the memory of the orchestrator.** A restart of the orchestrator forgets it. The manager asks
  again and never replaces the container without a fresh answer that the node has drained. If the restart comes while
  the container is replaced or checked, another node can start its deployment at that time, and two nodes are out of
  service for a while.
* **A model that only this node serves has no node during the deployment.** Its requests wait for the node, for up to
  20 minutes or the `timeout_s` of the client, and then fail with a 503. The wait is the rest of the drain, the swap, the
  checks and the load of the model. A drain that takes the full 15 minutes can leave too little time. The record lists
  these models. The deployment does not wait for another node to be available, and it is not blocked by this case.
* **The models of the node load again after the deployment.** The cordon lasts until the new container is checked, and the
  capacity planner places nothing on a cordoned node. The next node can start before the first one has its models back.
  Requests for a model that both nodes serve then wait for the load on the first node.
* **A request that the orchestrator never closes blocks the drain.** If the orchestrator keeps a request that never ended in
  its books, the node cannot drain, and the deployment ends as `drain_timeout`. The events show how many requests the
  orchestrator and the worker count.
* **A mix of nodes with and without the drain breaks the one-at-a-time rule** (see "Use"). A node without the drain does
  not wait for a node that still drains.
* **A deployment waits behind an earlier one of the same host.** The daemon takes deployments one at a time. A new
  deployment is not pulled while the earlier one waits for its turn or drains. `deploy --until-pulled` can then run out
  of time (exit code 12), and the deployment goes on. If the host gets two deployments in a row, it replaces the container
  twice.
* **A newer run can change the files of an older deployment.** Each run copies the compose file and the `.env` to the
  host. A deployment that still waits for its turn uses the files of the newer run when it replaces the container. With
  the compose file from the tag, a deployment keeps the compose file it took at its start, but it still reads the `.env`
  file when it replaces the container.
* **A deployment does not replace the manager.** A deployment replaces the services of Logos, or the worker. The manager
  updates itself only through the self-update (see "Self-update"), which is off until the host sets
  `NODE_MANAGER_SELF_UPDATE`. A manager without that code is updated once by hand.
* **A host takes no deployment while the helper has the swap.** That is the swap and the checks, about a minute with the
  health check of the repository. An order that arrives waits in the queue. A deployment that is already running
  finishes first: the update begins when none waits.
* **A swap that is cut off can leave a host without a manager.** The helper and the manager that runs afterwards finish
  the record from what Docker shows. A host that restarts between the stop of the old container and the start of the new
  one has no manager until a person starts the service (see "Self-update"). The worker and Logos are not touched.
* **The new manager is checked from outside.** The checks are those of a deployment: the container runs, is healthy
  and does not restart. They do not show that the new manager can take orders from Logos or report to the orchestrator.
* **The compose file from the tag is checked, not judged.** `docker compose config -q` finds a file that does not work
  with the `.env` file of the host. It does not find a file that asks for more than it should.
* **A failure after the job ended shows up in the next run.** The job is green when the image is pulled. The step "Show
  how the previous deployment ended" of the next run prints the events and the log of a failed container, and
  `node-manager status --logs` shows them on the host. The Logos admins also get a notification when the
  deployment ends (see "Reports").
* **The reports are one per node.** There is no notification for a whole rollout.
* **A core deployment has no drain.** The users of the environment notice the restart of the webservice, and a rollback
  restarts it once more.
  With one copy of the webservice there is a gap with no page and no API, while the new one starts and applies its
  migrations. A report that Logos cannot take during that time is sent again after the restart.
* **An abandoned plan does not recall an order.** Logos cannot take back an order that the manager already fetched.
  The node manager has no command to cancel a deployment. A deployment that is queued or started finishes, or goes back,
  on its own.
* **A drain figure is an estimate.** The status of the worker is a few seconds old, and a request that the orchestrator
  and the worker both count is counted once, so the figure is the larger of the two counts.
* **The version of the worker is not compared.** The check of the new worker is the new session and its first status. The
  image ID of the container already shows which image runs.

The removal of old images starts after the result is saved. `deploy --wait` can return a moment before it ends, and a
manager that stops in between leaves those images on the host. `docker rmi` removes them.
