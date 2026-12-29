---
title: Logos Admin
---

# Logos Admin

The Logos Admin role (`logos_admin`) has full access to the platform. This
includes the operator pages. Logos Admins assign global roles in **Users**. An operator bootstraps the first admin during [installation](../admin/installation.md#first-logos-admin).

The UI shows the role badge "Logos Admin" in the header menu.

## Account settings

Open the user menu and select **Account settings** to manage your personal passkeys.
Follow the shared [account settings procedure](app-developer.md#account-settings).

## Statistics

This page shows the usage of the complete platform: the request volume, the
token counts and the latency over time. The page gets live updates from the
WebSocket statistics feed. If you delete a model, its usage stays in these
views. The historical requests stay under the former name of the model. A
trash icon marks the entry as deleted.

On the **Requests** tab, the filter row narrows the page to one team,
requester and provider, and to a set of models. A requester is a person or an
application key. An application key has no person behind it, so the
**Requesters** list shows it as `App key: <team> · <environment>`. Use this
entry to see the traffic of one deployment only, for example the production
key of a team. The list shows the number of requests for each entry and puts
the entries with the most requests first.

![Requesters list with people and application keys](/img/roles/logos-admin-statistics-requesters.png)

The time range and all filters, including state, apply to the whole **Requests** tab.
For example, select **Error** to see failed requests and timeouts in the list, totals and charts.
Drag across the **Request volume** chart to select a time range.

If a request uses an alias, then **Recent requests** shows the model and
**via** with the alias, for example **via mistral-3.2**. Use this label to find
the applications that use an alias before you move it.

Internal Logos benchmarks appear only in **Recent requests** with a **Benchmark** badge.
They must match the same filters and are included in the list count.
The totals and charts exclude benchmark requests.

![The Statistics Requests tab with a queued request that has the Benchmark badge](/img/roles/logos-admin-statistics.png)

Failed requests show the error message directly in the request card. Select **View content** to inspect the request and response.

![A failed request with its error visible and View content closed](/img/roles/logos-admin-statistics-request-error.png)

The **Local Providers** tab shows live worker state, memory and GPU metrics.
The **Requests** filters do not change this view. Each worker node has its own section. Next to the name of the
worker, the page shows `version: <commit>` and an info icon. `<commit>` is the
commit from which the image was built. To see the full commit, hold the
pointer over the icon, or tap it on a touch screen. Use the button there to
copy the commit. With this information, you can find which workers have the
update. If a worker cannot report a commit, the page shows `version: unknown`.
The icon then shows the reason.

### Maintenance Status

Open **Statistics → Maintenance** to manage the daily window for automatic calibration and nightly benchmarks across all workers.
Use **Typical hourly request load** to find quieter hours, then choose the start and end in the displayed time zone and select **Save window**.
The end must be more than ten minutes after the start on the same day. Saving updates the deployment without a restart.

![Statistics Maintenance with the daily window and hourly request load](/img/roles/logos-admin-maintenance-window.png)

The **Maintenance** box shows what holds the maintenance
slot. Calibration, benchmarks and nightly recovery share this slot. While one
of them holds it, the others cannot start. The box shows the kind of work, the
worker and the time when the work started. If nothing holds the slot, the box
shows **Free**.

- **Calibrating**: click **Stop calibration** to end the calibration.
- **Benchmarking**: click **Cancel benchmark** to end the benchmark.
- **Nightly recovery**: the scheduler restores the worker's previous lanes
  and settings. This usually ends on its own. If it does not, click
  **Release recovery**. Logos verifies the lane setup before freeing the slot.

A worker confirms the end of its calibration before the slot is free again. An
offline worker cannot confirm it, and neither can a worker with old software.
For these workers, and after a stop that did not free the slot, the box shows
**Release claim**. Logos tries a normal stop first. If the worker still reports
a calibration, the claim stays. The claim also stays if the worker is online
but does not answer. Try again later, or wait until the worker is offline. Otherwise Logos releases it and records the
release in the audit log. Release the claim of an offline worker only if the
worker cannot continue the calibration.

If Logos cannot check the settings, for example because the worker is
offline, it refuses the release. The box then shows **Force release**. A forced
release frees the slot without the check. The model keeps the settings it has
now, and these can be benchmark settings. Check the model on the worker first.
The audit log records every release.

The box updates together with the rest of the page.

### Release a Node Deployment Lease

**Node deployment** shows the worker, deployment ID, lease age and time until expiry without renewal.
Node deployments use a separate lease. Only 1 node can hold this lease at a time.
By default, a deployment can hold it for at most 2 hours, even with renewals.

![Node deployment lease in Maintenance](/img/roles/logos-admin-node-maintenance.png)

CAUTION: Stop the deployment on the node before you release its lease.
The node can receive requests again after the release.

1. Open **Statistics → Maintenance**.
2. Find the worker and deployment ID in **Maintenance**.
3. Click **Release node lease**.
4. Check the worker in the confirmation dialog.
5. Click **Release node lease** to confirm.

![Confirmation for a node lease release](/img/roles/logos-admin-node-maintenance-release.png)

The lease disappears from **Maintenance**, and a success message confirms the release.
Another node can then deploy. The released deployment cannot renew or acquire its lease again.
If the deployment ID changes before confirmation, Logos refuses the release. Refresh the page and check the current deployment.
The audit log records the release from the web application.

### Idle Lanes and Lane Locks

The capacity planner puts a lane to sleep after the lane has no requests for
30 minutes (`LOGOS_IDLE_SLEEP_L1_S`, see
[deployment](../deployment.md#environment-variables)). A sleeping lane frees
most of its GPU memory. The next request to the lane must wait until the lane
wakes.

To keep a lane warm, lock it. In the lane list of a worker, click the lock icon
next to the lane. A closed lock shows a locked lane. The capacity planner does
not put a locked lane to sleep and does not unload it to make memory free for
other models. If a locked lane sleeps, the planner wakes it. To release the
lane, click the lock icon again. The lock stays after a restart of Logos. Only a
Logos admin can lock or unlock a lane.

After a worker restarts, the capacity planner checks the saved locks before it
assigns GPUs to new lanes. Each missing locked lane has priority on its original
GPUs. The planner reserves those GPUs until the worker reports the lane again.
If a load fails, then the planner keeps the reservation between attempts.

The planner restores each locked lane with its original model and settings.
Other lanes can then use the free memory on those GPUs.
If you use **Unload** on a locked lane, then Logos removes its lock.

![Lanes of two workers, the upper lane locked](/img/roles/logos-admin-statistics-lanes.png)

The **Sleep** action on a locked lane still puts the lane to sleep. Use it only
if you must make memory free at once. The planner then wakes the locked lane
again.

### Load a lane with a calibrated KV cache

1. Open **Statistics → Local Providers**.
2. Click **Load lane** and select the model.
3. Keep the preselected worker default or select another calibrated size under **KV cache per GPU**.
4. Click **Load**.

Each calibrated option shows a size per GPU, a context length and an estimate of parallel requests at that length.
The estimate does not show live capacity. The worker default previews the current placement plan and can change before
the load starts if available GPU memory changes. A fixed worker KV cache takes priority over this choice.
Once the lane is loaded, its reported budget appears beside **KV cache** in GiB per GPU. The percentage and bar show current usage when available.
Manually unloading a lane clears that lane’s lock; a new load must be locked again if it should stay warm.
A worker-wide lock is unaffected.

![Manual lane load with a calibrated cache option selected](/img/roles/logos-admin-statistics-manual-lane-kv.png)

### Worker Locks

To keep all lanes of a worker as they are, lock the worker. Above the lane list
of the worker, click **Lock worker**. While the worker is locked, the capacity
planner does not load, wake, put to sleep or unload a lane on that worker.
Requests go to a lane of the worker only while that lane is awake. Automatic
calibration and nightly benchmarks skip the worker, and you cannot start a
benchmark there.

Your own actions in the lane list still work: **Load lane**, **Unload**,
**Sleep**, **Wake** and **Drain**. After a restart of the worker, the planner
loads all lanes again on the same GPUs. A lane that was asleep before the
restart goes to sleep again. To release the worker, click **Worker locked**.

![A locked worker with two lanes](/img/roles/logos-admin-statistics-worker-lock.png)

### Parallel Lane Actions

A worker can unload a lane while it loads or wakes another lane.
You can also load 2 copies of the same model on the same worker at the same time.

1. Open **Statistics → Local Providers**.
2. On the worker, click **Load lane**.
3. Select the model.
4. Click **Load**.
5. To start another copy, repeat steps 2 to 4 before the first load ends.

The worker needs a separate set of GPUs for each simultaneous load.
Each copy counts toward the lane limit and needs enough GPU memory and host RAM.
If the worker cannot fit another copy, then Logos shows the reason under **Load lane**.
Check the free memory and the lane limit before you try again.

Logos tracks each load separately. In this example, **Preparing 2 lanes for
example/Orion-8B** shows that Logos accepted both requests. Neither new lane
appears in the list yet. The locked lane on GPU 0 stays active.

![The Lanes panel shows 2 pending copies of example/Orion-8B below Load lane](/img/roles/logos-admin-statistics-parallel-loads.png)

As the worker reports each copy, check its lane ID, status and GPUs under
**Lanes**. If one load fails, then Logos shows the reason and continues to
track the other load.

## Models

The **Active models** tab shows the model catalogue of the deployment. It shows tags, aliases,
capabilities and scheduling weights for each model. It also shows the Likert
**profile ratings** (latency / quality / price) as a spider chart. Click a
model to open its **Model Details** view. This view shows the request history,
the error reports and the scheduling statistics of the model.

Select the **Nightly benchmark** column header to sort by status.
Select it again to reverse the order.

The **Nightly benchmark** column shows the planned rotation for each model/worker pair.
Blue means a candidate for the next window. Yellow means a later place in the rotation.
Green marks a successful measurement within 7 days. Red means the pair is blocked.
Point to a status for the worker and date. Select it to open **Performance**.
The preview depends on current worker availability. It does not reserve a worker.

![Models page](/img/roles/logos-admin-models.png)

### Model Aliases

An alias is a second name of a model, for example `local-default`. An
application can send the alias in the `model` field. Logos sends the request to
the model that has the alias now. Team owners can grant an alias to a team or to
a key with custom permissions (see [Alias Grants](app-admin.md#alias-grants)). Such a grant
follows the alias to its current model.

To move an alias to another model:

1. Select the pencil icon (**Edit model**) of the model that must get the alias.
2. Enter the alias in **Aliases**.
3. If the alias belongs to another model, then a note names that model and the
   grants of the alias. Select **Move here**. The note shows **Moves here on save**.
4. Select **Save**.

![Edit Model with Move here for an alias of another model](/img/roles/logos-admin-model-alias-move.png)

Logos saves the model and moves the alias in one transaction. If Logos rejects
the save, then the alias stays on its model. The alias continues to work during
the move. Its team and key grants stay on the alias, so the access moves
to the new model. The orchestrator gets the change at once.

If you remove an alias that has grants, then **Remove aliases with grants?**
opens. It shows the number of team and key grants of each alias. Logos removes
these grants with the alias. Select **Remove and save** to continue. If the
grants do not load, then the dialog cannot remove an alias. Select
**Try again** to load the grants.

![The confirmation before an alias with grants is removed](/img/roles/logos-admin-model-alias-remove.png)

### Recommended Default Model

The recommended default model is the model that coding tools start on if the
user selects no model. Only one model can be the recommended default. The model
list of the API (`/v1/models`) marks this model with `"logos_default": true`.
Only keys that can use the model see the marker.

To set the recommended default model:

1. Select the pencil icon (**Edit model**) of the model.
2. Select **Recommended default model**.
3. If another model is the default now, then a note names that model. The
   default moves from that model when you save.
4. Select **Save**.

![Edit Model with Recommended default model selected](/img/roles/logos-admin-model-default.png)

The model list shows **Default** below the name of the default model. To remove
the default, clear **Recommended default model** and select **Save**. If no
model is the default, or if a key cannot use it, then `claude-logos` starts on
the first chat model in the list of the key.

### Model requests

Select **Model requests** to see which models users request and how many votes each model has.
To vote for a model, select your team and enter its Hugging Face repository name.
Select **Vote for this model**.

![Model requests, vote counts and license agreement status](/img/roles/model-requests.png)

Select the icon under **License agreement status** to open the agreement.
Read the license and the use policy if the repository provides one.
If you accept the terms, select the checkbox and then **Save**.

![License agreement and use policy for a requested model](/img/roles/model-request-license.png)

A warning icon next to the model name identifies a gated repository.
Select it to open **Gated model**. Select **Go to Hugging Face** to request access from the repository owner.

![Gated model access dialog](/img/roles/model-request-gated.png)

### Model details

#### Access

Open **Model Details → Access** to see which teams and custom keys can use the model.
The **Model** column shows manual grants. **via alias** in this column names an alias grant of the team or key that gives access to the model now. **Auto-allowed** identifies the cloud provider that gives the team or key automatic access to this model. **All local** marks workers included by the corresponding team or [key setting](app-admin.md#api-key-model-permissions).
Select **Model** to grant the model separately from its providers.
Use a provider checkbox to grant or revoke that provider.
A lock in a provider cell identifies the team privacy rule that prevents the grant.
Use the same controls for keys with custom permissions. A custom key can use a **Reserved** worker only after its team has an explicit grant for it. An error appears in the row that you change.

In this example, **Research key** gets the model from a different cloud provider
than its team. It includes local workers, but the model has no individual grant
on that key.

![Model Details Access with local coverage, privacy restrictions and editable custom keys](/img/roles/logos-admin-model-details-access.png)

#### Performance

Open **Model Details → Performance → Request measurements** to inspect request times.
Use the time range bar to select the period. The view uses timing metadata and excludes prompt and response content.

- Select **Workers** and a reasoning effort to compare workers. For models with cloud providers, select **Providers**.
- Select **Reasoning efforts** and a worker or provider to compare efforts. The chart uses the effort that Logos sent.
- Look for **default** when the request has no specified effort.

Some local models support only certain effort levels. Logos maps the requested effort to the closest level that the model supports.

Read the three phases in order.

1. **Logos latency** starts when Logos receives the request and ends when Logos calls the provider.
2. **Provider TTFT** starts at the provider call and ends at the first response signal that Logos records.
3. **Response tail** starts at that signal and ends when the provider completes the response.

The first signal can be a chunk without visible text. For a non-streaming request, it can be the complete response.
All three phases use the same requests. Logos excludes failures and requests with missing or out-of-order timestamps.

Each phase has one time scale for all rows. The points show P50 and P95.
The count beside each name shows how many requests have complete timing out of all finished requests.

In the example, both workers use low effort. Example Worker B takes longer to send its first signal.

![Low-effort request measurements for Example Worker A and Example Worker B](/img/roles/logos-admin-model-request-measurements.png)

### Model Benchmarks

Model details open on **Performance**, where you can configure and start a benchmark.
The orchestrator reserves the selected model lanes during a worker benchmark.
The status card separates the provider, request progress and completed runs.
**Requests started** does not mean that all responses are complete.
Select **Stop benchmark** to cancel the active batch.

![Running benchmark status and progress](../static/img/roles/logos-admin-benchmark-status.png)

**Stopped · benchmark window ended** means fewer than half of the test's requests completed successfully before the scheduled end.
In **Overview**, expand the last attempt to see its completed request count. The nightly summary shows the result across rounds.
The unfinished test does not produce a completed measurement. Earlier completed measurements remain in **All benchmark runs**.
Expand **View stop details & configuration** to read the technical reason.
This stop alone does not confirm that the worker is ready. Actual worker errors remain errors.

![Benchmark stopped at the end of the benchmark window](../static/img/roles/logos-admin-benchmark-window-ended.png)

The [Model Benchmarks guide](../admin/model-benchmarks.md) explains the confirmation dialog, single-run charts, batches and failed-model retries.

The **Performance → Overview** section shows **Workers**, **Currently deployed** and **Timeline**.
Select **Benchmarks** for manual runs, **Request measurements** for request times, or **Analysis** for comparisons.
Expand **All benchmark runs** to read saved runs grouped by dataset.
Without a nightly series, expand **All benchmark runs** to find **Highest recorded throughput** for each provider's latest captured workload.
Older workloads are not ranked against it. Unknown controls do not establish a comparison.
Manual benchmarks do not apply these parameters automatically. Nightly runs with saved request datasets can apply verified improvements.

Select **Benchmarks** for the manual run setup. The page shows the provider, sample size and current test setup.
Select **Customize** to change advanced controls. Select **Done** to keep the settings and return to the start button.

To benchmark saved requests manually, open **Benchmarks → Customize**.
Select the saved dataset under **Input dataset**. Logos fixes the sample size to its request count.
The run preserves each source request's output limit. Set the profile and concurrency for the comparison.
**Repeat or compare settings** uses the same saved requests for every configuration.

![Manual benchmark with a saved request dataset](../static/img/roles/logos-admin-benchmark-saved-requests.png)

Select **Customize**, open **Repeat or compare settings**, and select **Run a batch** to compare parameter values.
Open **View run plan & fixed settings** to check each combination and the saved request count.
The frozen dataset keeps its source inference and output settings for all runs.
A response that reaches the caller's explicit token limit completes the requested output budget.
A missing stream terminator or an earlier context limit makes the run fail.

![Frozen request batch plan and fixed settings](../static/img/roles/logos-admin-benchmark-frozen-batch.png)

Under **Workers**, select the worker for this model. Each option shows the connection and automatic benchmark status.
This selection changes **Currently deployed** and **Timeline** together.
Logos gives priority to an online worker with saved measurements.
The **Timeline** initially shows the six most recent completed runs for the selected worker and workload.
Read the runs from left to right in completion order. Each saved dataset has one timeline.
A dashed line marks a change in the recorded measurement conditions.
Each dot shows output tokens per second (tok/s) on the vertical scale. An open circle marks a baseline.
A blue ring marks a benchmark with the same settings as the active worker.
Select **Matches active settings** to find it in a long timeline.
Select **Last adoption** when available to find the last confirmed adoption if the live settings cannot be matched.
Each trial shows its change from the baseline of its round, if available.
Select a run to open the benchmark dialog with its settings and any reason for exclusion.
Select **Show all** to open the full timeline at its newest run. Scroll left to see older runs.
Under the timeline, **What does Logos check?** summarizes the three adoption checks.
Every matched request must complete with the expected finish reason. An output length difference above 20% raises a warning.
Automatic adoption requires a lower median response time and a p95 at or below the measured baseline for that worker and model.
The confirmation run must meet both latency limits. Output throughput is a separate measurement.
For a workload with coding checks, the trial must pass each test case that the baseline passed.
Open a faster trial that narrowly missed the p95 limit. If Logos repeated it, read **Latency recheck**.
Compare the two baseline measurements and the repeated candidate. The original adoption decision remains visible above the recheck.

![Latency recheck with repeated response times and the measured difference between baseline runs](../static/img/roles/logos-admin-benchmark-latency-recheck.png)

Expand **All benchmark runs** to see the latest 5 results per dataset.
A baseline shows its own throughput and 0% change. Missing comparisons show why the baseline is unavailable. Select **Show all** to read older results.
Select **Before**, **After** or **Change** to sort all results from highest to lowest.
Select the same column again to reverse the order. Missing values stay at the end.

![Worker selection, automatic benchmark status, deployed settings and throughput timeline](../static/img/roles/logos-admin-nightly-results.png)

Select the info icon above a dashed line to compare the two adjacent runs.
The table shows which settings caused the marker and the value from each run.
**Other run settings** lists additional differences between the same two runs.
If a run did not record a setting, its value is unknown.

![Timeline settings for two adjacent runs, including a newly recorded KV cache data type](../static/img/roles/logos-admin-timeline-settings.png)

Read **Currently deployed** below **Workers** in **Performance → Overview**.
Check which worker reported the state and when it sent its runtime report.
The open overview updates the report automatically.
For an active replica, check the following settings.

- The maximum number of sequences.
- The maximum number of tokens per batch.
- The KV cache data type. **Auto** means vLLM selects the type. The card includes the resolved precision when available.
- The prefix caching setting.
- The speculative decoding configuration.

A sleeping or stopped lane can still report configured values.
If the model has no active lane, then only configured values can appear.
**Not reported** identifies settings missing from an active replica's report.
The card identifies temporary benchmark settings and differences between replicas.

Select **Edit model settings** to open the model editor for the selected worker.
Open a row under **Running lanes** to compare the live values with the saved configuration.
Select **View performance** to return to the same worker's overview and timeline.

**Benchmark history** shows the measurement. **Run comparison** shows the best measured, best passing and last adopted runs when available.
**Best measured result** and **Best passing result** show median response time and output tokens per second.
The first value is the one Logos used to select the run.
Select a run in **Timeline** to compare its parameters with the round baseline.
Expand **Warnings and exclusions** to see warnings and failed checks for each run.
Open **Answer length changes** to see the token counts for each answer with a length warning.
A fresh comparison must verify a historical candidate before automatic adoption.

![Worker runtime settings with benchmark history expanded](../static/img/roles/logos-admin-deployed-configuration.png)

The reported settings and benchmark history are visible on desktop and mobile. Warnings and exclusions start closed.
**Analysis** opens with **Compare parameter values** expanded. Select the **Reference run**, **Parameter** and **Metric**.
The chart shows one parameter at a time, with a dashed reference line and measured changes. Select **Prefix caching** or **N-gram decoding** when those settings have comparable results.
Only matching workloads and other captured settings enter the comparison.
A single parameter value shows an explanation instead of an empty comparison chart.

![Parameter comparison with reference and measured changes](../static/img/roles/logos-admin-benchmark-comparison.png)

Expand **Inspect saved runs** to inspect a selected run.
Expand **Configuration** for its captured benchmark settings and serving parameters.
Expand **Fields not captured** to see unavailable fields.

![Run details and saved configuration](../static/img/roles/logos-admin-benchmark-configuration.png)

Expand **Benchmark glossary** for metric definitions and nightly parameter names.
Expand **Runtime terms and other serving parameters** for less common terms.

![Grouped benchmark glossary](../static/img/roles/logos-admin-benchmark-glossary.png)

<span id="nightly-benchmarks" />

### Automatic Benchmarks

The **Performance** tab provides automatic benchmarks for each model/worker pair.
Calibration runs first. Benchmarks use the remaining time.
The configured maintenance limit controls simultaneous workers, including manual starts. The default is 1 worker.
Schedules are off by default. Activation requires an updated, connected worker.
See [deployment requirements](../deployment.md#automatic-benchmarks) before activation.
See the [automatic benchmark guide](../admin/automatic-benchmarks.md) for rotation, parameter values and recovery rules.

1. Open a model from **Models**.
2. Select **Performance**.
3. Under **Workers**, select the worker and open **Edit schedule**.
4. Check the time window and **Request workload**. Apply any dataset change.
5. Select **Enable automatic benchmarks**. If the button is unavailable, then read the message.

![Automatic benchmark schedule ready to enable](../static/img/roles/logos-admin-nightly-enable.png)

The worker then shows **Auto benchmarks enabled**.
The tile shows **Offline** if Logos cannot connect to the worker.
The schedule stays active after a page reload.
In each maintenance window, Logos selects up to `LOGOS_NIGHTLY_MAX_PAIRS` eligible pairs, with new or older attempts first.

**Request workload** shows the dataset in use. Select **Change dataset** to choose a saved dataset.
If it has several snapshots, use the date, request count and identifier to select one. Select **Apply dataset**.

![Changed dataset source ready to apply](../static/img/roles/logos-admin-nightly-workload.png)

To create a snapshot, choose **Recent FULL request logs** and keep **Latest 100 requests**. Select **Create and apply dataset**.
This saves up to 100 replayable requests from the model’s logs. You can also select a time window. Each dataset has a 5 MB limit.

The dataset keeps its inputs when source logs are deleted.
The first successful run establishes a new reference for this dataset.
In each window, Logos measures the production settings and tests changes to the previous winner.
Eligible improvements over the current baseline apply automatically after the worker confirms its configuration and model readiness.
The scheduler tests each worker’s selected models in sequence.
Rounds for the same model can share the measured baseline within the window.
The worker returns to service after the model block ends.
The dataset keeps its original freeze date across runs. Its content hash remains in the configuration details.
Logos sends one notification after the last round of each scheduled run.
The inbox shows a preview of up to three lines. Select the notification to mark it as read. Select the arrow at its right edge to read the full message.
Select **View benchmark** with its number to open the benchmark dialog.
The **All benchmark runs** table groups runs by dataset. Select a column heading to change the order.
Each sortable column cycles through the initial order, ascending order and descending order.

![Benchmark notification with a link to its captured measurement](../static/img/roles/logos-admin-benchmark-notification.png)

Open the notification to read the session outcome and any recovery details.

![Full text of a nightly benchmark notification](../static/img/roles/logos-admin-benchmark-notification-details.png)

A completed session can contain several rounds. The notification counts successful measurements across all these rounds.
If the report selects a round baseline, it shows its median and p95 once.
Check the adoption message to see whether the worker applied any new settings.

![Completed session with a round baseline and its median and p95 response times](../static/img/roles/logos-admin-benchmark-baseline-notification.png)

A direct benchmark link opens the measurement dialog. It shows the selected benchmark when new results arrive.
If the measurement is deleted, then the dialog shows that the benchmark is unavailable.
From a baseline, select a trial under **Variants compared with this baseline** to see which parameters changed.

![Baseline settings and links to the measured variants](../static/img/roles/logos-admin-benchmark-baseline-variants.png)

The trial shows its measured response times and any recorded reasons for exclusion.
Close the dialog to return to the same worker and timeline position.

![Benchmark dialog with its result and changed parameters](../static/img/roles/logos-admin-benchmark-linked-result.png)


![Automatic benchmarks enabled in the performance overview](../static/img/roles/logos-admin-nightly-benchmarks.png)

Open **Edit schedule** for the selected worker to see its request workload. The **Maintenance window** link opens the shared schedule in **Statistics → Maintenance**.

Logos checks GPU memory for the benchmark lane and its warm-up before the round.
If the worker needs more GPU memory, then the schedule shows **Waiting for GPU capacity**.
Other models on the same worker continue to serve requests.

Some deployments select a user instead of a fixed dataset.
**Request workload** shows the configured number of successful FULL requests and the username.
Before the first benchmark of the night, Logos samples 100 of the user's latest 2,000 qualifying requests. All configurations use that sample.
The dataset controls are unavailable because the deployment setting controls this source.
The worker shows a selection error if too few requests qualify.
See [deployment-specific request sources](../admin/automatic-benchmarks.md#deployment-specific-request-sources) for the exact rules.

![Automatic benchmarks with recent user requests](../static/img/roles/logos-admin-nightly-automatic-source.png)

To remove the pair from the nightly rotation:

1. Under **Workers**, select a worker and open **Edit schedule**.
2. Select **Disable automatic benchmarks**.
3. Read the dialog and select **Disable**.
4. Check that the selected worker shows **Auto benchmarks disabled**.

Select **Cancel** to keep the pair in rotation.
Deactivation stops an active benchmark and restores the worker configuration before production resumes.

![Confirmation dialog to disable automatic benchmarks](../static/img/roles/logos-admin-nightly-disable.png)

## Providers

This page shows each provider that the deployment knows, in two lists.
**Cloud Providers** lists the cloud providers (Azure, OpenAI, Anthropic and
others) with their vendor. **Local Providers** lists the connected worker
nodes, with **Reserved** marked next to the provider type. For each provider, the page shows the privacy level and the base URL.
Expand a provider for its connected models, or for the worker control actions
(calibrate, sleep, wake, lane management).

For a named cloud request, Logos reads **Cloud Providers** from top to bottom.
It selects the first provider that serves the model and meets the key permissions and privacy requirements.
In **Routing order**, select **Move up** or **Move down** to change the order.
Each change applies to the next request.
New cloud providers appear last.

For an Azure image tool request, put a provider with both the chat model and the image model first.

![Providers page with controls to change the cloud routing order](/img/roles/logos-admin-providers.png)

<span id="schedule-a-monthly-cloud-spend-cap" />

### Set a monthly cloud spend cap

1. Expand a cloud provider in **Providers**.
2. In **Monthly spend cap**, select **Edit spend cap**.
3. Select **Enable cap** and enter the **Monthly maximum (USD)**.
4. Select **Save changes**.

To remove the cap, clear **Enable cap** and select **Save changes**.
Changes are saved for the current UTC month and continue each month unless a scheduled change replaces them.
A limit of $0 blocks new billable requests through Logos.

The section shows the current limit, the next scheduled change, and recorded charges for this month.
Logos adds positive, finalized costs from the provider's request logs in the current UTC billing month.
This total includes recorded costs from periods without a cap when you enable or re-enable it.
The total includes booked estimates for successful cloud requests. A batch line with an unknown cost adds nothing to the total.
The provider invoice can also include spend outside Logos.

When recorded charges reach the limit, Logos blocks new requests.
Admission checks can take up to 5 seconds to pick up a limit change, newly recorded charges, or the UTC month rollover.
Requests already in progress can finish. The final total can exceed the limit.

![Monthly spend cap editor for a cloud provider](/img/roles/logos-admin-provider-spend-cap.png)

The administrator API also accepts GET and PUT at `/logosdb/providers/{providerId}/monthly-spend-cap`.
Use the provider record ID, not the vendor account ID.
To set the current limit, send `{"enabled": true, "limit_usd": "400"}`.
To remove the current limit, send `{"enabled": false}`.
To schedule a separate change for the next UTC month, send the same payload to
`PUT /logosdb/providers/{providerId}/monthly-spend-cap/scheduled`.

### Add a Provider

Select **Add Provider**. The dialog asks for the classification first:

1. Select the **Provider Type**: `cloud` for a vendor API, `logosnode` for a
   worker node.
2. For a cloud provider, select the **Cloud Provider** (the vendor). The vendor
   decides how Logos authenticates and which protocol headers it sends, and
   the model sync discovers the models only with the correct vendor. Select
   **other (OpenAI-compatible)** for an endpoint of no listed vendor.
3. Select the **Privacy Level**: where the provider processes the data, for
   example **Cloud in the EU, US provider**.
4. For a worker, choose **Worker Access**. **Shared** is the default.
   **Reserved (team opt-in)** requires an explicit provider grant for each team,
   including teams using **All local providers**.
5. Enter the **Name**.
6. For a cloud provider, check the **Base URL** and enter its **API Key**.
   For OpenAI, Anthropic, DeepSeek and Groq, the dialog shows the default endpoint.
   Change it for a proxy or a regional endpoint. A URL that you enter stays when you change the vendor.
   Leave **Header Name** and **Format** empty to use the vendor defaults.

A worker connects to Logos with its worker key. Its dialog does not show **Base URL** or **Auth** fields.

![Add Provider dialog with Anthropic selected](/img/roles/logos-admin-add-provider.png)

![Add Provider dialog for a reserved worker](/img/roles/logos-admin-add-reserved-worker.png)

You can change **Worker Access** under **Edit Provider**. Switching an existing worker to **Reserved** stops inherited coverage; any explicit team provider grants stay in place. Team privacy and model grants still apply. A reserved worker is not a hardware or queue capacity guarantee.

Open **Edit Provider** to see the masked key. The key can show up to its last 3 characters.
For an existing cloud provider, open **Providers → Edit Provider**. Verify the processing commitment for its actual base URL, every connected deployment and any fallback with the provider. Select the applicable EU privacy level, set the regional **Base URL**, check **I verified EU processing for all deployments on this endpoint, including routing and fallback**, then save. Editing the base URL clears the confirmation. An unconfirmed provider remains unavailable to EU-scoped teams. Configure separate providers for endpoints with different regional guarantees. Provider-native batch has a separate processing path and is available to worldwide teams. EU-scoped teams can use the Logos-managed batch path.

![Edit Provider with the masked key and Rotate button](/img/roles/logos-admin-edit-cloud-key.png)

To replace the key, select **Rotate**. Enter the key from the cloud provider in **New API key**.
Select **Rotate** to apply it, or **Cancel** to keep the current key.
Use the same steps in **Edit Connection** for a key specific to one model.

![Cloud rotation dialog with an empty New API key field](/img/roles/logos-admin-rotate-cloud-key.png)

Select **Remove** to remove a stored key. Confirm with **Remove**.
After you remove a connection key, the connection uses the provider key, if available.
After you remove a provider key, connections without their own key send requests without an API key.

![Confirmation before removal of a cloud provider key](/img/roles/logos-admin-remove-cloud-key.png)

Expand a provider to see its connected models. Next to the endpoint, each model
shows whether its batches can use the provider's Batch API: **Batch**, **No
batch**, **Batch unchecked**, or **Batch in Logos** for worker nodes. The tooltip
names the batch deployment or the reason for a refusal. See
[Batch status of a model](../batch-processing.md#batch-status-of-a-model).

![Providers page — connected models with their batch status](/img/roles/logos-admin-provider-connections.png)

### Provision a worker key

1. Open **Edit Provider** for the worker node.
2. Select **Rotate** next to the masked key.
3. Confirm with **Rotate**. The previous key immediately stops working for new authentication requests.

![Worker key rotation confirmation](/img/roles/logos-admin-rotate-worker-key.png)

4. Select **Copy** in **Worker key rotated** before you close the dialog.
5. Set the deployment secret `LOGOS_API_KEY` for this worker to the new value.
6. Recreate the worker with the updated environment. Recreate its node manager if the worker uses one.
7. Check that the worker connects to Logos.

![One-time worker key dialog with a synthetic example](/img/roles/logos-admin-worker-key-created.png)

If you lose the new value, rotate the key again.
The management export omits provider and model connection keys. Provision them again after you restore an export.

### Node models

Expand a worker node to see the **Node models** list. The list shows each model
that the worker can serve. Cloud providers keep the **Connected Models** list.

![Node models of a worker node](/img/roles/logos-admin-node-models.png)

Each row shows two statuses:

- **Calibration**: **Calibrated**, **Not calibrated**, **Outdated** or **Unsupported**.
  Logos measures the memory use of a model during a calibration.
- **Placement**: **Set** if the model has a placement (GPUs, KV cache and
  context length). The row then shows these values. If the model has a calibration but no
  placement, the status is **Automatic**, and the worker chooses the placement itself.
  If the model has no calibration, the status is **Not loadable**. The worker loads a model only
  with a calibration.

The chip at the top shows **Worker online** or **Worker offline**. Select a row
to open the page of the model.

### Model page

The model page shows the configuration of one model on one worker node.

![Model page of a configured model](/img/roles/logos-admin-node-model-view.png)

The page has these parts:

- **Figures** shows GPU memory, context capacity, load times and, when available, benchmark throughput and latencies.
- **Configuration** shows tensor parallel size, KV cache per GPU and maximum context length.
  **Automatic** delegates the choice to the worker.
- **Advanced settings** shows the other saved options. In the editor, each field has a short explanation.
- **Running lanes** shows a row for each active lane. Values that differ from the saved configuration
  are highlighted. Open the lane to see all its reported values and the saved value for each difference.
  When the saved KV cache type is **Automatic**, the details show both the resolved type and the
  automatic setting. **Not reported** lists the fields the lane did not report.
- **Best benchmark**: the best result of the nightly benchmarks for this model.
  Select **Open all benchmarks** to see them all. The part is not shown if the model has no benchmark.

![Lane differences and automatic cache precision](/img/roles/logos-admin-node-model-lane-report.png)

If a comparable benchmark found better values, then the page shows the purple banner
**Recommendation not in use**. The benchmark number under **Best benchmark** opens
that run for this model and worker.
Select **Edit model settings**, then **Use recommendation** to apply the suggested values
to the draft. Select **Save** to store them.
The nightly benchmark changes only the running lane. The recommendation can set the placement
and **Max. parallel requests**.
It also writes `--max-num-seqs` and `--max-num-batched-tokens` as the last lines of **Extra arguments**.
A flag in **Extra arguments** decides over the field and over the global arguments of the node.
A change of these batch values makes the calibration outdated.
If the worker is offline, the page shows a banner and you cannot edit the model.

### Review custom model code

A worker cannot load custom model code without a valid approval.
Logos sends an inbox notification to Logos administrators if a saved approval lacks matching commit hashes.

1. Select **Review model** in the notification. Logos opens the model on the affected worker.
2. Select **Review code** to inspect the files at the displayed commit in a new tab.
   If Logos cannot find the commit, enter the full 40-character commit hash first.
3. Return to Logos. Wait until the worker is online and calibration finishes.
4. Select **Approve and save** only if you trust the code at this commit.

Logos sets both `--revision` and `--code-revision` to the reviewed commit.
The approval can also apply to other workers that serve this model.
Opening the notification only marks it as read for you.

![Review custom model code and approve the displayed commit](/img/roles/logos-admin-node-model-code-review.png)

### Edit the configuration of a model

You can edit a model that has a calibration. The worker must be online.

1. Open the model page.
2. Select **Edit model settings**.
3. Select the number of GPUs. Only sizes that the calibration measured are available.
4. Set the KV cache memory. Use whole GB inside the measured range.
5. Set the maximum context length. The limit follows the chosen KV cache size.
6. Change the fields in **Advanced settings** if necessary.
7. Select **Save**.

![Editor of a model configuration](/img/roles/logos-admin-node-model-edit.png)

Edit TP, KV cache per GPU and maximum context length under **Configuration**.
The sliders mark the calibrated range. Changing a value shows its previous value under **Saved**.
Open a row under **Running lanes** to check the running values while editing.
A choice of the size, the KV cache memory or the context length does not make the calibration
outdated if the calibration measured it. A choice that the calibration did not measure makes it outdated.
The **Figures** above **Configuration** update as you edit.

If a comparable benchmark found a better placement, then the purple banner
**Recommended by benchmark** shows it. Select **Use recommendation** to set the size, the
KV cache memory and the context length. You can change them afterwards.

**Advanced settings** shows **Placement**, **Engine**, **Arguments** and **Custom settings**
when you open the editor. Enter vLLM command-line flags one per line in **Extra arguments**.
Open **All engine settings** for **Memory and precision**, **Performance and stability**, and **Serving**.
Read the explanation below each field. For example, **Speculative decoding** accepts a vLLM
configuration as JSON. With no specification, decoding is off.

![Speculative decoding setting with its JSON example](/img/roles/logos-admin-node-model-field-help.png)

In **Memory and precision**, the field **Base residency** replaces the memory that the calibration
measured for the weights. Use it only if the calibration cannot measure the model.
A new value marks the calibration as outdated.
Type in **Filter settings** to find a setting by name or key. A dot marks a setting that has a value.
Select **Use default** to remove the value of a setting. In **GPU devices**, select the GPUs that
the model may use. If all GPUs are selected, then the model may use all of them.

The save bar lists your changes. The worker checks all settings before Logos stores them.
This takes a few seconds. The worker uses the new settings when it starts the lane the next time.

If a value is not valid, then Logos shows the message at the field. Nothing is saved.
If another admin saved the node at the same time, then Logos shows **Configuration changed**.
Select **Reload** to load the new state. Your changes are lost.

A change of the KV cache size or the context length inside the measured range does
not start a new calibration. A change of a setting that the calibration depends on
does start one. Examples are the tensor parallel size, the quantization and the
extra arguments.

Use **Custom settings** for a vLLM setting that has no field. The worker rejects a name that it
does not know. If the name looks like a known one, then Logos suggests the correct name.

### Calibrate a model

A model without a calibration has no placement. The page shows its running settings and calibration settings.

![Model page of a model that is not calibrated](/img/roles/logos-admin-node-model-calibrate.png)

Select **Edit model settings** to adjust the engine settings before calibration.
Select **Save** to apply your changes.

![Editing the settings of a model before calibration](/img/roles/logos-admin-node-model-edit-settings.png)

1. Open the model page.
2. Select **Calibrate model**.
3. Wait. The calibration takes several minutes.

The button shows **Calibrating…** while the worker measures the model.
Before it starts, the page asks you to confirm. The page shows the result when the calibration is done.
You can calibrate a model if its calibration is outdated in the same way.
Select **Stop calibration** and confirm to end the calibration of the node. The model in progress stays uncalibrated.

If the page shows **Calibration not supported**, the worker cannot load the model.
Select **Open the error report** to see the **Error report** for that model.
The worker keeps this result. It does not calibrate the model again on its own.
If the cause is gone, for example after an upgrade of vLLM, select **Retry calibration** and confirm.
Logos removes the result and the worker calibrates the model again.

![Unsupported calibration with the link to the model error report and the Retry calibration button](/img/roles/logos-admin-node-model-unsupported.png)

### Share a configuration with other nodes

Nodes with the same platform can use the same settings for a model.
Use **Share config** on the model page of the source node to see and change which nodes share its settings.
The button is on a model that has a stored configuration.

1. Open the model page on the source node.
2. Select **Share config**.
3. Read the list. Each row is one node.
4. Select **Add** to give the settings to a node whose worker is online. A node that the automatic sharing still waits for shows **Remove** instead. Select **Remove** to stop the sharing with a node and disconnect the model from it.
5. Select **Close**.

![Share config view with the nodes that share the settings of a model](/img/roles/logos-admin-node-model-share.png)

The list shows only nodes with the same platform, CUDA or Metal.
A node of another platform does not appear.
The list shows one of these states for each node:

- **Shared**: the node took the settings. The row also shows the calibration of the model on that node: **Calibrated**, **Not calibrated** or **Calibration outdated**.
- **Not shared**: the node does not have the settings. A note under the name tells you why:
  - **Shared automatically when the node comes online**: the node takes the settings when its worker is online.
  - **Logos shares the configuration with this node**: the worker is online. The node takes the settings soon.
  - **The worker is reserved**: Logos does not share with a reserved node automatically. You can add it.
  - **This node has its own configuration**: Logos does not replace it automatically. You can add the node and replace it.
  - A warning about the GPUs: the node has fewer GPUs than the calibration needed. You can add it.
  - **The node was removed from the sharing**: you removed the node and disconnected the model from it. Logos does not add it again.
- **Failed**: the worker of the node rejected the settings. The note shows the reason if Logos knows it. Logos does not add the node again until you select **Add**.

Logos shares automatically after a successful calibration of the model.
Each node of the same platform with enough GPUs takes the settings.
This also applies to a node that connects later.
Logos does not replace settings that a node already has for the model.
A node that only connected the model, without settings, takes the shared settings.
Logos also starts the automatic sharing each time you save a configuration.
Logos does not share with a reserved node automatically. Add a reserved node yourself.

A node needs the worker online to take the settings.
If the node has fewer GPUs than the calibration needed, the row shows a warning.
The warning does not stop you. Select **Add** to share with the node.
If the worker of a node rejects the settings, the state of the node is **Failed**.
Select **Add** to try again after you correct the cause.
If the connection to a worker fails, Logos tries again when a worker connects or when you save a configuration.
If the calibration of the source node is outdated, Logos does not share the model automatically.
In that case, calibrate the model on the source node again.

The nodes never take the tensor parallel size, the KV cache or the context length.
They also do not take the pipeline parallel size, the GPU choice or the approval of remote code.
Each node keeps its own values.
Each node measures the model in its next calibration window and finds these values itself.
Review remote code on each node.

If you save a changed setting on the source node, Logos asks if the shared nodes follow.
Select **Update nodes** to give them the new settings.
The nodes replace their own values for these settings.
Select **Keep them as they are** to leave them.
A change of the tensor parallel size, the KV cache, the context length, the pipeline parallel size, the GPU choice or the approval of remote code does not cause this question, because the nodes never take these values.
If you remove a node that took the settings, Logos asks you to confirm.
A node that still waits for the automatic sharing leaves the sharing at once, without a question.
Then Logos deletes the configuration of the model on that node, and the node stops serving the model.
The worker of the node must be online.
Logos does not add the node again. Select **Add** to connect the model to the node again.
If you remove the model from the source node, Logos forgets which nodes shared its settings.

### Connect a model

1. Expand the worker node.
2. Select **Connect model**.
3. Open the **Model** list.
4. Type a part of the model name in the search field, for example `qwen4`.
5. Select the model.
6. Select **Connect**.

![Connect model dialog with the Model list open and the search qwen4](/img/roles/logos-admin-node-connect-model.png)

The search finds each model that contains the text at any position in its name.
Uppercase and lowercase letters are equal.
Thus `qwen4` finds `Qwen/Qwen4-35B-A3B`.
The model is in the list as **Not calibrated** with the placement **Not loadable**.
The dialog shows only models that the node does not list yet.

### Delete a model from a node

1. Expand the worker node.
2. Find the model in **Node models**.
3. Select the trash icon in the row of the model.
4. Select **Delete**.

The worker of the node must be online.
Logos deletes the configuration of the model on the node, and the node stops serving the model.
The same applies to a model that only the worker reports. Logos sends the list without that model. The worker drops it.
Logos does not share the model with this node again by itself.
To connect the model again, use **Connect model** or select **Add** in **Share config**.

### Node settings

The settings of the whole node are on one page. Select **Node settings** in the
expanded worker node.

![Node settings page](/img/roles/logos-admin-node-settings.png)

| Card | Setting | Meaning |
|---|---|---|
| **Placement** | `gpu_devices` | The GPUs on which the node can place lanes: all, none or selected GPUs. |
| **Engine defaults** | `global_extra_args` | The vLLM arguments that Logos adds to every lane. One argument in each line. |
| **Node care** | `auto_reboot_on_stuck_gpu` | On Linux CUDA workers, if no lane can restart and at least one still holds GPU memory, then the worker restarts the host. The worker uses a new value after the next start. |
| **Node care** | `gpu_poll_interval` | The time in seconds between two readings of the GPU memory (1 to 300). The worker uses a new value after the next start. |
| **Node care** | `prefetch_missing_models` | If a configured model has no weights on the node, then the worker downloads them in the background. The worker uses a new value for the next model that it adds and at the next start. |
| **Engine behaviour** | `disable_sleep_mode` | If on, every lane on the node stays awake. Logos then frees VRAM when it stops and starts lanes. A change makes Logos measure every model of the node again. The worker uses a new value for the next lane start. |
| **Engine behaviour** | `nccl_p2p_available` | Turn this on only if NVLink links the GPUs. Off keeps peer-to-peer communication off for lanes on more than one GPU. A change makes Logos measure every model of the node again. The worker uses a new value for the next lane start. |
| **Engine behaviour** | `sharded_checkpoint_enabled`, `sharded_checkpoint_convert_on_spawn`, `sharded_checkpoint_min_tensor_parallel_size`, `sharded_checkpoint_max_file_size_bytes` | Control the conversion of a model into one file part for each GPU. The worker uses a new value for the next lane start. |
| **Diagnostics** | `flashinfer_loglevel`, `nccl_debug`, `nccl_debug_subsys` | Extra log output of the lanes. The worker uses a new value for the next lane start. |
| **Media** | `allowed_media_domains` | The host names from which a request can load media. An empty list allows embedded media only. The worker uses a new value after the next start. |
| **Apple Silicon (Metal)** | `memory_fraction`, `use_paged_attention`, `multimodal_mode` | Settings of vllm-metal. Logos shows them for a Metal node. Logos refuses them for a CUDA node. A change makes Logos measure every model of the node again. The worker uses a new value for the next lane start. |
| **Request routing** | `gpu_performance_score` | A weight from 1 to 10000. If two workers are equally ready for a model, then Logos splits the requests in proportion to this weight. The worker uses a new value at once. |
| **Connection to Logos** | `heartbeat_interval_seconds` | The time in seconds between two heartbeats of the worker (1 to 15). A longer time can make Logos treat the worker as stale. The worker uses a new value after the next start. |
| **Connection to Logos** | `reconnect_backoff_seconds` | The time in seconds that the worker waits before it connects again (1 to 300). The worker uses a new value after the next start. |
| **Connection to Logos** | `status_refresh_interval_seconds` | The longest time in seconds between two full status reports (1 to 300). The worker uses a new value after the next start. |
| **Connection to Logos** | `vllm_metrics_interval_seconds` | The time in seconds between two sends of the lane metrics (1 to 300). The worker uses a new value after the next start. |

Logos stores the platform that a worker reports, CUDA or Metal. If the node is a Metal node, then the page hides the settings that a Metal node does not use. The page does this also while the worker is offline. These are `gpu_devices`, `auto_reboot_on_stuck_gpu`, and the cards **Engine behaviour** and **Diagnostics**. Logos keeps their stored values.

An empty field keeps the value of the `config.yml` file of the worker.
If you change the global arguments, then every model of the node is measured again
in the next calibration window. The worker uses a new GPU poll interval after the next start.
You can save the settings if the worker is offline. The worker applies them when it connects.

## Deployments

The page **Deployments** deploys Logos from Logos. It is for Logos admins only. A
deployer on each host takes the orders. A Logos deploys only itself: use the page
of Prod to deploy Prod, the page of Dev to deploy Dev, and the page of Test to
deploy Test. See [Deployments from Logos](../deployment.md#deployments-from-logos)
to install the deployers.

If no deployer is set up, the page says so, and the button **Deploy** is off.

![Deployments page](../static/img/roles/logos-admin-deployments.png)

The page has these parts:

* **Current deployment.** The deployment that runs now, with one row for each
  node. The third phase is **Install** on a Mac and **Swap** on other hosts. A node
  is *Waiting for the core*, *Waiting for the deployer*, *Running*,
  *Succeeded*, *Unchanged*, *Rolled back*, *Failed* or *Not started*. Click
  **View details** to open the page of the deployment. Click **Abandon deployment**
  to stop the next steps of a deployment that this Logos started. Without a
  running deployment, the part shows the last one.
* **New deployment.** Choose a build, or enter an image tag, and click
  **Deploy**. Prod shows a red banner. When you click **Deploy** on Prod, a
  dialog asks you to confirm: click **Deploy** in the dialog to start, or
  **Cancel** to not start. Dev and Test start at once, unless the check of the tag
  has a warning. The button is off, with a reason, when a required core or agent worker deployer is offline or a deployment is running.
* **History.** The latest 50 deployments, each with its number, the person who
  started it and the time. Filter them by status. Click a row to open its page.
  The [Audit Log](#audit-log) lists each deployment together with the permission
  changes.
* **Page of a deployment.** Click a row of the history, or **View details**, to open
  it. The page shows the status, the events of each node and, for a
  failed part, the end of the container log. A running deployment updates itself.
* **Deployers.** The deployers of this Logos, when each was seen, and its
  version. GPU workers register when their node managers first ask for orders.
  A Mac running a [compatible native worker](../deployment.md#remote-updates-on-the-mac)
  registers automatically over HTTPS. Look for **MLX worker** and the short
  commit hash in **Version**. Both kinds of worker use their provider key.
  Use **Add a deployer** only for a **Core node** or **Agent worker**.

### Start a deployment

1. Choose a build in **Build or image tag**, or enter another tag, such as
   `1.0.2`. The field starts with the newest build of `main`. The list shows the
   title, the time and the short commit hash of each build. Dev and Test also list
   the builds of open pull requests, with their numbers. To search, type a part of
   the title, the commit hash or the number. To read the list again, click the
   refresh button.
2. Check **Native MLX updates** for the number of Macs in the plan. This
   section appears when at least one Mac is registered. An offline Mac stays
   in the plan. Check its connection before you click **Deploy**.
3. On a protected Logos, check the worker count in the confirmation dialog. Click **Deploy** in the
   dialog to start. Click **Cancel** to not start. Dev and Test show the dialog
   only if the check of the tag has a warning.
4. Logos opens the page of the new deployment.

![List of builds in a new deployment](../static/img/roles/logos-admin-deployments-picker.png)

![Confirmation dialog of a protected Logos](../static/img/roles/logos-admin-deployments-confirm.png)

A protected Logos shows the red banner **Deployments on this Logos affect live
users**. It accepts only builds of `main` and release versions such as `1.0.2`.
Prod is protected. Dev and Test are not.

A protected Logos refuses a build that lacks a database change of the version
that runs, and the page says why. Dev and Test warn instead. See
[Builds that lack a database change](../deployment.md#builds-that-lack-a-database-change).

![A protected Logos refuses an older build](../static/img/roles/logos-admin-deployments-refused.png)

### Follow a deployment

The core goes first. Once it succeeds, workers can update. The orchestrator
drains one worker at a time.

On an **MLX worker**, **Pull** downloads and checks the image on the Mac.
During **Drain**, the updater waits for its turn and for active requests to
finish. **Install** replaces the local worker. **Verify** checks that the new
worker reconnects and reports the expected build. If the download fails,
the update stops and the current worker keeps serving requests.

A containerized GPU worker can download its image while it waits for the core.
The **Pull** bar and the second line of the status show this early download.

| State of the download | Part **Pull** | Second line of the status |
|---|---|---|
| The download runs | Flashes slowly | *downloading the image* |
| The image is on the host | Full | *image downloaded* |
| The download failed | Empty | *early download failed* |

If the early download fails, the node shows a warning with the reason.
The worker downloads the image again when
its own part of the deployment starts.

![Current deployment with a worker that drains](../static/img/roles/logos-admin-deployments-running.png)

In the figure, the core succeeded. The GPU worker is draining while the Mac
checks its download. The page updates automatically.

Click **Abandon deployment** to stop the steps that did not start. A host that
got its order finishes it. A node that runs the new image keeps it.

### Read the result

Click a row of the history, or **View details**, to open the page of a
deployment. The page shows the events of each node in the order that they
happened.

![Page of a deployment that succeeded](../static/img/roles/logos-admin-deployment-detail.png)

The **Agent worker** row records the update of its runner and workspace image. Read the Verify events to see which checks passed. The **MLX worker** row confirms that the Mac reconnected and reported the selected build.

If the node takes its compose file from the image of the tag, the first event
names the file. The next events show the pull, the drain, the swap and the
check. For a worker, the events also show how long the node waited for its
requests.

If the new container of a worker does not come up, the node manager starts the
previous version again. The node then has the status **Rolled back**. The page
shows the reason and the end of the container log of the new container.

On a Mac, **Rolled back** means the previous build was restored and reconnected.
If automatic recovery fails, open the **MLX worker** row and check
`logs/update.log` and the saved backup on the Mac before you retry.

![Page of a deployment that was rolled back](../static/img/roles/logos-admin-deployment-rolled-back.png)

If the core fails, the workers do not start. They have the status **Not
started**. Fix the cause and deploy again.

### Read the notification of a deployment

When a deployment ends, Logos sends one notification to the Logos admins. It
sends one notification for each deployment, not one for each node. A deployer
that reports late does not send a second notification.

![Notifications of deployments that succeeded, failed and were rolled back](../static/img/roles/logos-admin-deployment-notification.png)

Each notification has these parts:

* **Title.** The title shows the number of the deployment and the result:
  **succeeded**, **failed**, **rolled back** or **abandoned**.
* **Message.** After a success, the message names the version that runs now and
  the number of deployers that updated, for example *Now runs 1.0.0 · 2/2
  deployers updated*. A build of `main` shows as *a new version*. After a
  failure, a rollback or an abandon, the message starts with the number of
  deployers that updated, for example *0/2 deployers updated*. The first line of
  the reason follows.
* **View details.** Click the link to open the page of the deployment. The link
  also works when the page of another deployment is open.

Click a notification to mark it as read. Click the arrow at its right edge to
read the full message. The inbox keeps every notification.

### Add a core or agent worker deployer

1. In the part **Deployers**, click **Add a deployer**.
2. Select **Core node** or **Agent worker** and enter its name.
3. Click **Make the deployer**.
4. Copy the key. Logos shows the key one time.
5. Click **I have copied the key**.

Choose **Agent worker** for the host that runs agent sessions. Use the resulting key for the node manager on that host.

![Agent worker selected in the deployer form](../static/img/roles/logos-admin-deployer-agent-worker.png)

![Dialog with the key of a new core deployer](../static/img/roles/logos-admin-deployer-key.png)

Store the key as `LOGOS_DEPLOYER_KEY` in the `.env` file of the selected host. When the agent deployer comes online, each deployment updates its runner and workspace images after Core succeeds. Open **View details** to see its progress. If you lose a
key, click **New key** for the deployer. The old key stops at once. GPU and MLX workers use their provider keys and register automatically.



## Billing

This page shows the costs for each team, model and provider. Logos calculates
the costs from the usage logs and from the configured catalogue prices.

![Billing page](/img/roles/logos-admin-billing.png)

### Cloud billing notifications

Open **Notifications** in the top bar to see successful cloud requests that need a billing check.
**Estimated charge booked** shows the amount Logos recorded for successful cloud requests outside a batch when usage or prices were incomplete.
For each request, Logos uses the configured positive reservation amount. If reservations are disabled, Logos uses 0.01 USD per request.
A measured charge of zero stays zero and does not trigger a notification.

**No charge could be calculated** means the total remains unknown. For example, a successful batch line can lack a price for its image tool.
Open a card to see the affected model, provider, reason and UTC time window.
Select **View prices** to inspect the model’s tariffs, or **View billing** if the model is unavailable.

Selecting a card, opening its full message with the arrow, or following its link marks it as read for you. When the underlying billing issue has been resolved for every request in the group, the notification becomes read for all affected administrators. It remains in **All**.

![Billing notifications showing a booked estimate and a request without a calculated charge](/img/roles/logos-admin-cloud-billing-notifications.png)

## Users

Use the role selector in **Users** to promote or demote an account, including accounts that sign in with Keycloak. The next management request uses the saved Logos role. To demote a team owner to App Developer, assign another eligible owner and remove the original ownership first. Keycloak continues to supply identity details and account availability.

![Users page](/img/roles/logos-admin-user-management.png)

## Teams

The team list shows each team’s privacy setting, owners and members.

![Teams page](/img/roles/logos-admin-team-management.png)

Select the **View permission history** action beside a team to open the [Audit Log](#audit-log).
The log starts with that team's ID as a filter.

### Team privacy

In **New Team**, enter a name and choose where requests can be processed. Each team must have a privacy setting.
Type part of a name or username in **Search owners**. Select each owner. Your selections stay when you change the search.

![New Team with EU processing and one owner selected after a name search](/img/roles/logos-admin-new-team.png)

| Team privacy | Eligible deployments |
| --- | --- |
| Local models only | Logos workers classified as local |
| Local models and cloud processing in the EU | Local workers and cloud endpoints with verified EU processing |
| Local models and cloud processing worldwide | Local and international providers, subject to the key’s grants and the request’s privacy profile |

Change the setting under **Teams → Settings → Team privacy**. It applies to every key, including custom permissions and keys issued before the change. A model served at multiple providers stays available through its eligible deployments. Historical EU labels need the same endpoint confirmation when a request selects a geographically restricted profile. Existing optional routing profiles continue to restrict requests that select them, including profiles requiring an EU-based provider. Use **Team Management** for queue priority and the team’s **Settings** for budgets and limits. Operators manage optional profiles through the management API (`POST /logosdb/get_policies`, `/logosdb/add_policy`, `/logosdb/update_policy` and `/logosdb/delete_policy`). A client selects a stored profile with the `policy` header. Within the team’s privacy limit, the profile can set thresholds for latency, accuracy, cost and quality, plus priority and topic.

Logos keeps grants that the current privacy setting hides. Saving the visible permissions leaves those hidden grants in place. They become available again when the team and provider settings permit them.

When you open a team, you see the same detail tabs as an owning App Admin sees.
For the tabs Overview to Settings, see [App Admin → Teams](app-admin.md#teams).
Logos Admins also get a **Providers** tab. This tab shows which cloud
providers and worker providers the team can use.

Select **All local providers** to include current and future shared local Logos workers.
Reserved workers, third-party workers and cloud providers are not included. Select them separately if the team privacy rule permits them.
Select individual models in **Models**. This setting does not grant all models or change keys with custom permissions.
Clear the option to remove the automatic coverage. Explicit provider grants and model grants remain.

For each assigned cloud provider, select **Allow all synced models** to include its models in the team defaults.
The option is off by default. It applies to current models and models that Logos discovers later.
Only models that Logos confirms during a sync with this provider qualify.
The team privacy setting still applies. The option does not change custom key permissions.
Clear the option to remove automatic access. Manual model grants and alias grants remain in effect.
The **Models** tab of the team shows these models in the [**Auto-Allowed Models**](app-admin.md#auto-allowed-models) section, not in the **Team Models** table.

In this example, the team allows all synced models from 2 cloud providers.
For the third cloud provider, select individual models or aliases in **Models**.

![Team detail — Providers](/img/roles/team-detail-providers.png)

## Audit Log

Only Logos Admins can open **Audit Log** in the sidebar.
The page lists the permission changes and the deployments in one history.
The newest event is first.

* **Permission changes.** A grant or a removal of a model, provider or alias for a team or an API key.
  Each entry shows the action, time, recorded names, IDs, actor and cause.
* **Deployments.** A deployment that an admin started on the page [Deployments](#deployments) and that changed something.
  Each entry shows the number, start time, image tag, admin and result.

![Audit log with permission changes and deployments](/img/roles/logos-admin-audit-log.png)

1. Open **Audit Log** to see all events.
2. Select **Permission changes** or **Deployments** to see one kind of event.
3. To limit permission changes, enter a team, API key, model or provider ID.
4. If necessary, enter a local time range.
5. Select **Apply filters**.
6. Select **Older** or **Newer** to move through the results.

Select **All events** to see both kinds again.
Select a name in a permission change to filter by its ID.
Select **Clear filters** to remove all filters.
The ID fields are off when you select **Deployments**.
A deployment has no team, API key, model or provider.
The end of a time range excludes events at that time.
The URL keeps the filters when you share or bookmark the page.

### Deployments in the log

Logos adds a deployment to the log only if it changed something.
A deployment changed something if at least one deployer replaced a container, or tried to.
The log lists these deployments:

* A deployment that put a new version on a host.
* A deployment that put a new version on a host and then rolled back to the previous version.
* A deployment that failed after the swap began, for example because the new version did not pass the checks.

The log does not list these deployments:

* A deployment where every host already ran the version.
* A deployment that stopped before the swap, for example because the host could not download the image,
  the node did not drain, or the deployer sent no report while it downloaded the image.

The page **Deployments** lists every deployment, also the ones that the log leaves out.
A deployment that has several parts is in the log if one of its parts changed something.
For example, the core got the new version and one worker could not download the image.
A deployment enters the log when its first part has changed something.

A deployment entry has these parts:

| Column | Content |
|---|---|
| **WHEN / EVENT** | The number of the deployment and the time that it started. Select the number to open the page of the deployment. |
| **WHERE** | A dash (—). A deployment has no team, API key, model or provider. |
| **WHAT** | The image tag. A build shows the short commit hash. The line under the tag shows where the image comes from. |
| **ACTOR** | The name of the Logos Admin who started the deployment. |
| **CAUSE / OUTCOME** | The outcome: **Succeeded**, **Failed** or **Rolled back**. A deployment that has not ended shows **No outcome yet**. A deployment that did not succeed has more lines. |

The line under the image tag has one of these values:

| Line | The image is |
|---|---|
| **Main** | A build of the branch `main`. The tag is the commit hash. |
| **PR #318** | A build of a pull request. The tag has the number of the pull request. |
| **Release** | A release version, for example `1.0.2`. |
| **Moving tag** | A tag that names no fixed build, for example `latest`. |

A tag of any other form has no line.

If a deployment did not succeed, the column **CAUSE / OUTCOME** shows more lines under the status:

1. **Abandoned by** and the name of the admin, if an admin abandoned the deployment.
2. What failed and where, for example **Verification failed · Docs Local Worker**.
   The second part is the name of the deployer that reported the failure.
3. The first line of what that deployer said.
   The column shows 2 lines of the text.
   Point at the text to read all of it.

The first step that failed gives the lines 2 and 3.
To see all steps, open the page of the deployment.
The status **Rolled back** means that the host started the previous version again.

The first part of line 2 has one of these values:

| Phrase | Meaning |
|---|---|
| **Image pull failed** | The host could not download the image. Nothing changed on the host. |
| **Drain blocked** | The node did not get its turn within the time limit (default: 2 hours), because another node was out of service. Nothing changed. |
| **Drain timed out** | The node did not finish its requests within the time limit (default: 15 minutes). Nothing changed. |
| **Drain state unknown** | The orchestrator stopped to answer after it closed the node to new requests. Nothing changed. |
| **Swap failed** | The host could not replace the containers. |
| **Verification failed** | The new version did not pass the checks. |
| **Rollback failed** | The way back to the previous version failed too. The node needs manual action. |
| **Internal error** | The node manager of the host had an error. |
| **Timed out** | The deployer sent no report within the time limit (default: 30 minutes). Logos ended the step. |

The log has these limits:

* The log lists only deployments that an admin started on the page **Deployments**.
  The command `node-manager deploy` does not add an entry.
* A deployment that changed nothing is not in the log.
  It is only on the page **Deployments**.
* Each environment lists only its own deployments.
  The Audit Log of Prod does not show the deployments of Dev or Test.
* The page does not update itself.
  Reload the page to see the outcome of a deployment that has no outcome yet.

### Deleted teams and API keys

If you delete a team or API key, its history remains available from **Audit Log**.
The entries keep the names of teams, API keys, models and providers from the time of each change.
An entry also keeps the name of the user who made the change.
The name stays the same if you delete the user.
It also stays the same if you restore an export that gives the ID of the user to another person.
Deletion also records the removal of its permission grants.
Alias grants appear with the alias name and the label **Alias**.
If you remove an alias, then the log records the removal of its grants.
History of permission changes starts when permission auditing is enabled.
The page does not change permissions or deployments.

## Agent Sessions

This page shows the coding-agent sessions of the
[agent runner](https://github.com/LogosOSS/Logos/blob/main/logos-agent/README.md).
For each session, it shows the work, the state and the pull request. Every
Logos Admin can open the page. The **Agents** entry in the sidebar shows only
if the deployment runs the optional agent stack.

![Agent Sessions page](/img/roles/logos-admin-agents.png)

The page has these parts, from top to bottom:

- **Status tiles.** **Runner** shows the mode of the runner. **Sessions** shows
  the running sessions and the limit, and the sessions that wait. **Memory**
  shows the memory that the sessions reserve and the memory budget of the
  host. **Platform capacity** shows local GPU load and if a local session can start.
  **Cloud admission** shows if a cloud session can start, and the reason.
  Both capacity tiles show the dedicated agent worker and the UTC time of its last contact.
  When the worker is offline, new sessions stay in **Queue**.
  The cloud decision does not use local GPU load or slots. Both tiles appear when the queues contain both types of session.
- **Runner controls.** In **Mode**, select **Run**, **Stop new sessions** or
  **Pause everything**. **Stop new sessions** lets the running sessions
  finish. **Pause everything** pauses the running sessions and gives the
  capacity back to the platform. **Reason** is an optional note for the
  change.
- **Memory per session (MiB)** sets the memory limit of each new session. A
  running session keeps its memory limit.
- **Sessions at once** limits how many sessions run at the same time.
  Move the slider all the way to the right to use the full memory budget,
  even when it holds more than 100 sessions. You can set a lower limit
  from 0 to 100. At 0, running sessions finish and no new sessions start.
- **Model inference** sets where new sessions send model requests. Only Logos Admins can change this setting.
- **Session lists.** **Active**, **Queue** and **Finished** show the
  sessions. Select a session to show its details and messages. Use the
  arrows of a queued session to change its position in the queue.
  A session that the runner started for an issue, a pull request or a review shows that trigger first.
  The trigger shows the type, the number and the title. The session details link the trigger to GitHub.
  The workspace name follows the trigger. The runner uses any free workspace and renames a workspace that it created.
  The session log records the worker that accepted the session.
  A queued session keeps its inference target. Its status shows if it waits for local capacity or cloud admission.
  **Queued** is the time before the session started. **Paused** adds up recorded pauses after starting,
  updates during a pause, and stays visible when the session resumes or finishes. **Run** excludes recorded
  pause time. Older sessions may lack some pause records.
  **RAM now** shows the latest total for the session containers, including helpers and file cache.
  The runner samples about every 2 seconds. A short peak between samples can be higher.
  **Observed peak** keeps the highest sample after the session ends or the runner restarts.
  **Unavailable** means there is no measurement. **Limit** shows the limit per container at the start of the session.
  A **2x** badge means the parent used one distinct Claude Code subagent. A second child makes it **3x**.
  The count includes children that already finished. Older sessions without recorded identities have no badge.
  **Agent estimate** shows the parent’s latest self-reported percentage and when it reported.
  After about ten active minutes, the next completed tool call reminds the parent to estimate again.
  Long tool calls can delay a report. At 40% after 20 active minutes, the forecast is about 30 more active minutes.
  Pausing freezes the countdown. An elapsed forecast or 20 active minutes without a new report displays
  **Awaiting updated estimate**. Session status records the actual outcome.
- **Automatic work**, **Workspaces** and **What every session is told** are
  at the bottom of the page. **Workspaces** shows the disk use of each checkout and its cache.
  **Runner artifact disk** shows the capacity and free space of the filesystem that stores agent artifacts.
  Docker volumes can use a different filesystem. This view does not set disk limits.

Select a session to see all recorded **Agent messages** together. Select the
**Agent messages** heading to hide or show the entire conversation.
**Agent** identifies the parent. **Subagent** and a short identifier distinguish
child messages. Open **Diagnostic log** to see tool activity and runner output,
including the logs of older sessions.
The message view keeps up to 64 recent messages and marks shortened text.

![An open session with all agent messages visible and the diagnostic log collapsed](/img/roles/logos-admin-agents-messages.png)

Repository analyses of the linked repositories of the teams also run here.
Each night, the runner checks for stable GitHub releases published after the last successful analysis. It only uses release commits on the linked branch. Promoting an older prerelease may not trigger a scan.
Without a new release, it analyses a changed linked branch after 30 days since
the last successful analysis by default. **Analyze
enabled repositories** in **Automatic work** immediately queues an analysis for
every repository with **Automatic workflow analysis** enabled, even if there are no new commits. Use it, for
example, after an improvement of the analysis. It does not change repositories
that already have an analysis that is queued or that runs. The results go to
the teams as proposals on their **Workflows** tab
([Team detail](app-admin.md#workflows)).

### Choose a model for new sessions

1. Open **Agents** and go to **Runner controls**.
2. In **Model inference**, select **Local** or **Cloud**.
3. For **Local**, select the **Inference model**. For **Cloud**, select the **Cloud provider and model**.
4. Select **Save inference settings**.

For **Local**, select a model served by Logos. The selector does not pin a worker.
Select **Runner default (per-session model)** to keep the model picker in **New session**.
If you set a model in **Runner controls**, the new session shows this model instead of a picker.

For **Cloud**, choose a registered Logos provider that serves the Messages API and has a connected model.
If the list is empty, open [**Providers**](#providers).
Set **Provider Type** to `cloud` and **Cloud Provider** to `logos`.
Enter the destination's HTTPS **Base URL** and **API Key**.
Use the HTTPS origin or its `/v1` path.
Then connect the model.
Other provider types do not appear in the Agent selector.
The agent sends inference through this environment's Logos gateway to the selected provider and model.
The **Model inference** section does not display or accept a provider URL or an API key.

Use a destination API key that permits only the necessary models.
Make sure the repository data can go to the destination.
The team's privacy setting still applies to its linked repositories.
The destination Logos environment meters calls against the destination API key.

If the provider's base URL changes, review the new destination in **Providers**.
Then return to **Agents** and save the target again for new sessions.
Existing sessions keep their original target and do not use the new URL.

Changes apply to new sessions only. A session keeps the environment where it starts, such as Dev or Test.
Selecting cloud inference does not move the session or its work to another Logos environment.

![Cloud admission with a registered Logos provider and model selected](/img/roles/logos-admin-agent-inference.png)

### Start a Session

To queue a manual session, do these steps:

1. Select **New session**. The **Start a session** form opens.
2. In **Repository**, select the repository that the agent changes:
   - **LogosOSS/Logos (platform repository)** is the default.
   - Each linked team repository with the coding agent enabled shows as
     `owner/name (branch)`.
3. In **Workspace**, select a workspace. One workspace runs one session at a time.
4. In **Task**, write the change that you want.
5. Optionally set **RAM limit (MiB)** for this session. Leave it blank to use
   the runner default. A custom request waits for enough memory to be free;
   it does not change the default for other sessions.
6. To keep the result in Logos, select **Private session: no GitHub writes**.
7. Select **Queue session**.

![Start a session form with the linked repository docs-example/sample-app selected](/img/roles/logos-admin-agents-new-session.png)

The example shows the linked repository `docs-example/sample-app` with the
branch `develop`. For a linked repository, the session works on that
repository and its branch. The form disables **Screenshot paths** for linked
repositories. A platform session can capture pages on the Dev instance that
already runs. These screenshots do not deploy session changes. An operator
[deploys changes separately](../deployment.md#start-a-deployment).

In a private session, the agent can read issues from the linked repository.
It cannot create a fork, push a branch, post a comment, or open a pull request.
It cannot capture Dev screenshots.
In **Task**, ask for the issue link, the proposed change, and the checks in the final response.
Expand the session to review the result under **Agent messages**.

The session list and the session details show the repository of a session on
a linked repository. In the session list, the repository shows below the task,
next to the workspace. For example, see `docs-example/sample-app` in the
**Finished** section of the **Agent Sessions** page image.

A Logos Admin also sets the network access and the comment permission of each
linked repository. Edit the repository link on the **Repositories** tab of the
team ([Agent Sandbox Permissions](app-admin.md#agent-sandbox-permissions)).

## My Workspace

This page is the developer view of the signed-in user. It shows the teams of
the user and the API keys of the user. You can create, rotate and revoke keys.
You can also set model permissions for each key. Every role that has at least
one team and one key can use this page.

![My Workspace page](/img/roles/logos-admin-my-workspace.png)

## AI Tools

This is the same guided setup as for every other role. Select a coding
assistant, a team key and a model. Then install the assistant and connect it.
The page does not change with the role. For the step-by-step procedure, see
[App Developer → AI Tools](app-developer.md#ai-tools).

## Batches

This is the same Batch UI as for the App Admin. Upload a `.jsonl` file, look at
the progress and download the results. See [App Admin → Batches](app-admin.md#batches).

## Security incidents

Open **Agents**, select **Fleet security**, then select **Security incidents →**. Only Logos Admins can open
this page or use its API. The examples below are illustrative. They do not show
the security state of a production system.

The dashboard shows important vulnerabilities and a separate status for each
repository. The totals count repository assessments. Select **All statuses** to
include **Not affected** and **Resolved** results.

![Security incidents with a separate status for each repository](/img/roles/logos-admin-security-incidents.png)

The automatic sources are GitHub critical advisories and the CISA list of known
exploited vulnerabilities. Each source shows its last successful update. A source
error remains visible. Low and medium findings do not enter this workflow.

### Register a repository

Expand **Monitored repositories**. Enter `owner/repository`, its base branch, and a **Build and test command**.
The command runs from the repository root before a fix PR opens. It uses installed tools without credentials or network access.
Select **Register repository**. This gives LogosOSSAgent permission to analyze
the repository and propose fix PRs. The bot account must have repository access.
Team repository links do not automatically grant this permission.

![Repository registration for security assessments](/img/roles/logos-admin-security-repositories.png)

### Report an incident

Expand **Report an important incident**. Enter the advisory ID, severity, title,
source URL and advisory details. Explain the material impact in **Why this is
important**. Mark exploitation only when a source confirms it. Optional upstream
GitHub repositories let the agent check for new releases.

![Manual incident report with source and impact fields](/img/roles/logos-admin-security-intake.png)

Select **Record incident**. The runner creates an assessment for each registered
repository within 5 minutes. It checks dependencies, images and configuration.
This includes servers that an application image contains, such as an nginx server
behind another proxy. Repository files do not prove the current deployment state.

### Read the evidence and next action

Select **Evidence & history** on a repository result. Review the checked commit,
file evidence, reason and status history. **Not affected** requires an explanation
of why the vulnerable dependency, version or code path does not apply.

![Repository evidence and security status history](/img/roles/logos-admin-security-evidence.png)

| Status | Meaning and next action |
|---|---|
| Queued / Analyzing | Wait for capacity and the analysis result. |
| Not affected | Read the evidence. The agent checks again each day. |
| Awaiting upstream | No suitable patch is available. Review the temporary mitigation. The agent checks again after 6 hours. |
| Fix available / Preparing fix | The agent prepares a change from the verified patch information. |
| PR open | Review the PR and its checks. The agent does not merge it. |
| Action required | Review missing evidence or the recommended containment action. |
| Awaiting deployment | The PR is merged. Confirm that the affected systems received the fix. |
| Analysis failed | Inspect the linked session. Correct the problem, then select Recheck. |
| Resolved | An admin recorded completed remediation and its evidence. |

An incident without a patch stays open. A recommendation can include a partial
shutdown or a complete shutdown. The operator must decide and perform that
change. The recommendation states the affected service and recovery conditions.

### Confirm remediation

After deployment or mitigation, select **Confirm resolved**. Enter the actual
remediation evidence, then select **Confirm**. A merged PR alone does not prove
that the running service is fixed. **Recheck** requests another assessment and
also requires a reason. New advisory evidence reopens a completed assessment.

![Confirmation with deployment or mitigation evidence](/img/roles/logos-admin-security-confirm.png)

Image scanners can send critical Trivy findings through the admin API. The import
retains the image digest, scan time and findings without a fix. See the
[agent service guide](https://github.com/LogosOSS/Logos/tree/main/logos-agent#scanner-evidence)
for the request format and other source options.

## Fleet security

Open **Agents**, then select **Fleet security**. Only Logos Admins can open this page. The
examples below are illustrative. They use `example.org` names and do not show a real fleet.

The page answers one question: which hosts are critically vulnerable now? The fleet orchestrator sends the
list of hosts and the Trivy findings of all severities. The model rates each important finding for this
fleet. A Trivy severity alone does not show if a finding matters on your hosts.

![Fleet security with the configuration repository, host classes, critical hosts and collapsed lists](/img/roles/logos-admin-fleet-security.png)

### Host classes

On this page, a finding is one advisory in one package at one installed version. Logos counts a finding one
time, also if many hosts or images have it. An armed finding has the rating **Urgent** or **Unconfirmed**.
Armed findings make a host critical.

The first four totals at the top count hosts. **Pending** counts findings. Each host is in exactly one class.

| Class | Meaning |
|---|---|
| Critical | The host has an armed finding. This includes a critical finding that has no rating yet. |
| Relevant | The host has no armed finding. It has a finding that the model rated **Relevant**. |
| Clean | The coverage is `ok`, and Logos scanned every image and package set that the orchestrator reported for the host. Logos found no armed and no relevant finding. |
| Unknown | The coverage is not `ok`, or Logos did not scan an image or the package set of the host. |
| Pending | A finding that the model must rate has no rating yet. This includes a critical finding without a rating, which is also armed. |

Clean does not tell that Logos examined the host itself. A host with coverage `ok`, no containers and no
packages in the inventory is clean. An unknown host is never shown as clean. A host with an armed finding stays
critical, also if its coverage is not `ok`. Critical hosts come first. They are sorted by the number of armed
findings, and **critical findings** on a host counts findings in the same way.
The lists **Image coverage gaps** and **Removed in the last 30 days** show images that Logos did not scan and
hosts that left the inventory.

Use **Rating**, **Severity** and the search field to filter the page. Use **Group** to group the hosts
by kind or by a group of the inventory, for example `cluster`. The page refreshes every 15 seconds.

### How ratings work

The model always rates each finding that has the severity `CRITICAL`, and each known exploited vulnerability.
By default, it also rates `HIGH` findings. Other findings show their Trivy severity only. A rating applies to
one advisory, one package and one installed version on all hosts that have it.

| Rating | Meaning |
|---|---|
| Urgent | The host is affected as deployed, and the evidence shows that an attacker can meet what the exploit needs. Act now. |
| Unconfirmed | The finding is urgent unless a fact that the model cannot see removes the risk. The model names that fact as a question. |
| Relevant | The host is affected. The impact as deployed is lower, or an attacker must first compromise something else. |
| Low | The host is affected. The impact as deployed is small, or the compromise it needs first already gives the attacker most of it. |
| Not relevant | The model has evidence that the vulnerable feature, path or version is absent. |

A matching version alone is not enough for **Urgent**. The model first names what an attacker needs: network
access to the service, credentials, local access, or input that the service must process. It then checks the
evidence for each of these. For example, a database that publishes no port and shares its network only with its
application can only be reached through that application. If such a fact is missing from the evidence, the
model rates **Unconfirmed** and asks for it. The rationale names these conditions.

Missing evidence is never **Not relevant**. A critical finding or a known exploited vulnerability without a
rating counts as **Unconfirmed** until the model rates it. Thus it is armed. This default has the source
**Default** in the table. A high finding without a rating shows **Pending**.

An **Unconfirmed** finding stays armed until an answer or an override removes the risk. A question names one
fact that can remove the risk, and the hosts that it applies to. For example: "Is `http2` enabled in any
nginx `listen` directive?" The model rates the finding again when the evidence changes.

A rating applies only to the evidence that the model saw. If the evidence changes, for example if one more host
runs the image, the old rating stops counting. Until the model rates the finding again, the finding has no
rating, as described above. An override from an admin stays in effect until the evidence changes.

### Read a host

Select a host. The page shows the operating system and the kernel. Below them is one row for each source of
findings. **Host OS** is the first row. It holds the findings in the packages of the operating system. Each
container has its own row with its image. The containers with urgent or unconfirmed findings come first.

![A host with the Host OS row and one row for each container](/img/roles/logos-admin-fleet-host.png)

Each row shows the number of findings for each rating. Select a row to show its findings of all severities.
The page shows 100 findings at first. It adds the next findings when you scroll to the end of the list. Set
the **Rating** and **Severity** filters to make the list shorter.

Select **Copy report** to copy all findings of the host as Markdown. Filters and closed rows do not limit the report.
The report has one section for the operating system and one section for each container.
Each section has a table of the findings. For urgent,
unconfirmed and relevant findings, it also gives the rationale, the recommended action and the open
questions. Use the report to give the findings to the person or the agent that repairs the host.

Select an advisory ID to read the details. The details show the Trivy severity, the rating, the rationale and
the recommended action. They also show open questions, earlier answers, the override and the event history.
If an agent session rated the finding, a link opens that session on the **Agents** page.

### Answer a question

1. Select the host and the row of the container or of **Host OS**. Then select the advisory ID of an
   **Unconfirmed** finding.
2. Read the question and the hosts it applies to.
3. Check the fact on the hosts. Do not guess.
4. Enter the answer in **Answer**. Use at least 20 characters and at most 2000 characters.
5. Select **Submit answer**.

![An open question with an answer and the override form](/img/roles/logos-admin-fleet-question.png)

Logos stores the answer with your name and the time. The answer is evidence. The model rates the finding
again, and the new rating can remove the risk. You can answer only a question that the current rating asks.

### Override a rating

Use an override when you know the right rating for your hosts. Do not use an override when an answer to a
question is enough.

1. Open the finding.
2. In **Override the rating**, select a rating.
3. Enter the reason. Use at least 20 characters. Select **Set override**.

The override replaces the model rating on the page and in the summary. It holds until the evidence of the
finding changes. Examples are a new host with the same package, a new version or a new answer. Then Logos clears
the override and records an event. Select **Remove override** to clear it earlier.

### Keep standing facts

An answer belongs to one finding. A standing fact holds for part of the fleet, and the model reads it for every
finding that it matches, also for later advisories. Record facts that the scans cannot see, for example "Only the
application connects to this database" or "This host is only reachable from the admin network".

1. Open **Standing facts** below the host lists.
2. Set the scope. Use at least one of **Host**, **Group name** with **Group value**, **Compose project** and
   **Image**. **Compose service** needs a compose project. The fact applies where every field that you set
   matches.
3. Enter the fact in **Fact**. Use at least 20 characters and at most 2000 characters. Select **Add fact**.

![Standing facts with their scopes, matched hosts and the form](/img/roles/logos-admin-fleet-facts.png)

A host or group scope applies to the host and to all of its containers. A compose or image scope applies only
to the containers that match. It never applies to packages that are installed on the host itself. An image is
a repository without a tag: `postgres:17` is stored as `docker.io/library/postgres`.

Each fact shows the hosts that it matches now. **Matches no current host** points to a scope with a typing
error. Select **Edit** to change a fact or **Delete** to remove it. Adding, changing or deleting a fact
changes the evidence of the findings that it matches. The model rates them again, and their overrides stop
counting. If a fact contradicts what the fleet orchestrator reports, for example a published port, the
reported facts count. A fact is evidence, not an instruction: a fact that asks for a rating does not set it.
Use an override for that.

The fleet can have at most 500 standing facts. The facts that apply to one host can have at most 16,000 bytes
together, because the model receives them with every finding of the host. A change that adds to a host already
over that limit is rejected; shortening or deleting its facts still works. When a finding runs on many hosts and
their facts together do not fit into one analysis, the longest facts are left out of it and the model is told how
many are missing. The finding's history shows how many facts were left out.

### Set up the intake

The fleet orchestrator sends its data to the agent service with an API key. It does not use a Logos Admin
account.

1. Create a team in Logos. Make an admin the owner of the team.
2. Give the team no model permissions and no provider permissions. The key then cannot spend budget.
3. Create one API key for the team. Give this key to the orchestrator.
4. In the `.env` file next to `docker-compose.yaml`, set `LOGOS_AGENT_SECURITY_INGEST_TEAM_ID` to the ID of the team.
   If it is not set, key intake is off.
5. Deploy again. A new `.env` file takes effect at the next deployment.

Set the other settings in the table below in the same `.env` file.

The orchestrator sends the key in the `logos-key` header. The agent service also accepts `logos_key`, and
it reads `logos_key` first. Through the Logos edge, use `logos-key`. The Logos rate gateway is an nginx, and
nginx drops header names with an underscore. Thus the rate gateway drops `logos_key`.

The key must be active and belong to the team. A blank header counts as no header. A missing or unknown key
gets 401. A key of another team gets 403. The key can use only the three routes below.

| Setting | Default | Use |
|---|---|---|
| `LOGOS_AGENT_SECURITY_INGEST_TEAM_ID` | not set | The team whose API keys can send intake data. |
| `LOGOS_AGENT_FLEET_ASSESS_SEVERITIES` | `CRITICAL,HIGH` | More severities that the model rates: `HIGH`, `MEDIUM` or `LOW`. The model always rates `CRITICAL` findings and known exploited vulnerabilities. Logos ignores an unknown name and writes a warning to the log. |

Each request needs a `Content-Length` header. A request without it gets 411. A request with a body over the
limit gets 413. The limit is 8 MiB on the inventory route and 64 MiB on the scan route. Set a limit in the
proxy in front of the agent service too.

### Link a configuration repository

The model reads files only in a repository checkout. An image with a registered repository gets the checkout
of that repository. Upstream images such as `postgres` and host packages have no repository of their own. For
these findings, the model can read the repository that holds the fleet's deployment configuration, for example
compose files and firewall rules. It can then answer many questions itself, such as which services hold the
credentials of a database.

The configuration repository is the repository linked on the security ingest team:

1. Check that the repository holds no unencrypted secrets. The checkout is in the session workspace.
2. Give the security ingest team the privacy setting **Local models only**. Fleet sessions run on local
   models in any case; the setting keeps it that way for everything else that uses the team.
3. On the **Repositories** tab, link the repository. Paste a read-only deploy key.
4. Clear **Automatic workflow analysis**, and leave the coding agent off. The repository is configuration,
   not an application.

Link only this one repository on the team. The top of the fleet page shows the configuration repository, or
why Logos uses none: no ingest team, no linked repository, more than one, or no active deploy key. The
settings of the link for the coding agent, such as internet access and comments, do not apply to fleet
sessions. These sessions have no internet access and do not use GitHub.

The session clones the repository with the deploy key before the model starts. The model never gets the key,
and the session cannot push. If the key is revoked or the link changes after a finding was queued, the
session fails, and the finding is rated again later. The session never clones the repository in another way.

Put what is special about the repository into an `AGENTS.md` or `CLAUDE.md` file at its root. For example,
say where the configuration of each compose project is. The model reads this file first. The file describes
the repository. It cannot set a rating. If declared configuration differs from what the orchestrator reports,
the reported facts count.

A push to the repository does not cause new ratings, and neither does linking it. Each rating records the
commit that the model read. Findings get the checkout when the model rates them again, for example after their
evidence changes.

### Standing fact routes

`GET /security/fleet/notes` lists the standing facts with the hosts that each one matches now.
`POST /security/fleet/notes` adds one, `PUT /security/fleet/notes/{id}` replaces one, and
`DELETE /security/fleet/notes/{id}` deletes one. These routes need a Logos Admin; team keys cannot use them.

```json
{
  "compose_project": "app",
  "compose_service": "db",
  "fact": "The database publishes no port. Only the application container connects to it."
}
```

The scope fields are `host`, `group_name` with `group_value`, `compose_project`, `compose_service` and `image`.
`image` is a repository; an image ID gets 422. A request without a scope gets 422. A request beyond 500 facts,
or one that adds to a host's facts beyond 16,000 bytes, gets 409. A `PUT` takes the same fields as a
`POST` and replaces all of them.

Each response has the same fields, plus `id`, `created_by`, `created_at`, `updated_by`, `updated_at` and
`hosts`, the present hosts that the fact matches.

### Intake routes

All three routes accept the `logos-key` header. Use `example.org` names only in examples.

**`POST /security/inventory`** sends one snapshot of the fleet in each run. A source owns its hosts. If
`complete` is `true`, then the hosts of the source that are not in the request are marked as removed. If
`complete` is `false`, then nothing is removed. A request with an older `observed_at` gets 409. A request with
the same `observed_at` changes nothing.

```json
{
  "source": "fleet-orchestrator",
  "observed_at": "2026-11-30T10:00:00Z",
  "complete": true,
  "hosts": [{
    "key": "app01.example.org",
    "kind": "vm",
    "display_name": "app01",
    "groups": {"cluster": "cluster-a", "system": "web"},
    "coverage": "ok",
    "os": {"id": "debian", "version_id": "12"},
    "kernel": "6.1.0-28-amd64",
    "packages": {"openssl": "3.0.15-1"},
    "containers": [{
      "name": "web-nginx-1",
      "image_ref": "registry.example.org/web/nginx:1.27",
      "image_id": "sha256:<64 hexadecimal characters>"
    }]
  }],
  "images": [{
    "image_id": "sha256:<64 hexadecimal characters>",
    "repositories": ["registry.example.org/web/nginx"],
    "scan": "scanned",
    "scanned_at": "2026-11-30T09:55:00Z"
  }]
}
```

A host and its containers can also report how they are reachable. The model uses these facts to decide whether
an attacker can reach a vulnerable service. Omit a field that the orchestrator does not know. A missing field
means unknown, but an empty list means none.

```json
{
  "key": "app01.example.org",
  "firewall": {
    "active": true,
    "default_incoming": "deny",
    "filters_published_ports": true,
    "default_routed": "deny",
    "rules": [
      {"action": "allow", "protocol": "tcp", "port": "22", "source": "192.0.2.0/24"},
      {"direction": "route", "action": "allow", "protocol": "tcp", "port": "3000", "source": "any"},
      {"direction": "route", "action": "allow", "protocol": "any", "port": null, "source": "10.0.0.0/8"}
    ]
  },
  "containers": [{
    "name": "app-db-1",
    "image_id": "sha256:<64 hexadecimal characters>",
    "published_ports": [],
    "networks": ["app_default"]
  }, {
    "name": "app-web-1",
    "image_id": "sha256:<64 hexadecimal characters>",
    "published_ports": [{"container_port": 3000, "protocol": "tcp", "host_ip": "0.0.0.0", "host_port": 443}],
    "networks": ["app_default", "proxy"]
  }]
}
```

- `published_ports` lists the ports that the container publishes on the host. A `host_ip` of `null` means
  all interfaces. Send at most 100 ports for each container.
- `networks` lists the names of the container's networks, at most 20. The model sees for each network the
  other containers of the same host on it. The network `host` means that the container uses the network of
  the host. If a container of the host has no `networks`, the model learns that the list of other containers
  is incomplete.
- `firewall` describes the live rules of the host in their order. `direction` is `in` (the default) for a rule
  that governs a service of the host itself or of a container on the network `host`, or `route` for a rule
  that governs forwarded traffic, which with Docker is traffic to published container ports. `action` is
  `allow`, `deny`, `reject` or `limit`. `port` is a port, a range such as `8000:8010`, or `null` for all ports.
  For a route rule, the port is the container port, because the rule applies after Docker translates the
  address. `source` is `any` or an address range. `destination` is `any` (the default) or the address range a
  route rule is limited to, such as one container's address. Send at most 300 rules in both directions
  together. Omit `rules` if the orchestrator does not know them; an empty list means that the host has no
  rules.
- Set `filters_published_ports` to `true` only if the firewall filters the ports that containers publish, for
  example with rules in the Docker `DOCKER-USER` chain, for IPv4 and IPv6 alike (or Docker publishes no ports
  over IPv6). Without that, Docker-published ports bypass the host firewall, ufw included. Omit it when the
  orchestrator cannot tell.
- Derive the route rules and `default_routed` from the live `DOCKER-USER` chain, in its order. Send every
  rule of the chain that lets new connections to a published port through as an `allow` route rule in its
  place, including rules that `RETURN` traffic for a source, protocol or port range. For example, send a
  trusted private range as `{"direction": "route", "action": "allow", "protocol": "any", "port": null,
  "source": "<range>"}`. The standard ufw-docker rules also let through UDP to container ports 32768 to 65535
  and UDP from source port 53 to ports 1024 to 65535. Send such rules too.
- If the contract cannot express a rule exactly, such as a match on the source port, send a broader `allow`
  rule that covers it, so that a published port can only look more exposed than it is, never less. If the
  chain cannot be represented this way, omit `default_routed`.
- `default_routed` is what happens to new connections to a published port that none of these route rules
  matches. Take it from the chain's own rules for that traffic, not from ufw's `default routed` policy, which
  Docker-published ports bypass. With the ufw-docker integration and the exceptions above sent as route
  rules, it is `deny`. Where `DOCKER-USER` does not filter, it is `allow`. Omit it when unknown.

When the orchestrator first sends these facts, the evidence of the affected findings changes. The model rates
them again, and overrides on them stop counting. The same happens when the firewall rules change, including
their order alone.

The host `key` is a lower-case host name. It is the identity of the host everywhere. The `coverage` value is
`ok`, `stale`, `failed` or `not_covered`. A host with any other value than `ok` is unknown. Send at most
2000 hosts, 300 containers for each host, 300 packages for each host and 5000 images.

The orchestrator must list every image that its containers reference in the `images` array. Logos has no scan
status for an image that is not listed. Such an image stays a coverage gap, and its hosts stay unknown. Use
`"scan": "gap"` and a `gap_reason` for an image that the orchestrator cannot scan.

**`POST /security/scans/trivy`** sends the full Trivy report of one target. It replaces the stored findings
of that target. Send exactly one of `image_digest` (the image ID) and `host`. All severities are stored.

```json
{
  "host": "app01.example.org",
  "scanned_at": "2026-11-30T09:58:00Z",
  "report": {"Results": [{
    "Target": "debian",
    "Vulnerabilities": [{
      "VulnerabilityID": "CVE-2099-0001",
      "PkgName": "openssl",
      "InstalledVersion": "3.0.15-1",
      "FixedVersion": "3.0.16-1",
      "Severity": "HIGH"
    }]
  }]}
}
```

A report has at most 100 results and 20 000 rows. A scan with an older `scanned_at` gets 409.

**`GET /security/fleet/summary`** returns counts for alerts. It returns the host classes, the number of
findings for each rating, the number of pending findings, and a list of armed findings. Each armed finding
has `rated`. The value is `false` if the rating is only the default for a critical finding. Alert on armed
findings with `rated` set to `true`.

The list of armed findings has at most 1000 entries. Rated entries come first, then urgent before
unconfirmed, then by advisory ID, package and installed version. `armed_total` gives the number of all armed findings. If
`armed_truncated` is `true`, then the list is not complete.

```json
{
  "hosts": {"total": 8, "critical": 3, "relevant": 1, "clean": 2, "unknown": 2},
  "pending": 2,
  "armed_total": 1,
  "armed_truncated": false,
  "armed": [{"advisory_id": "CVE-2099-0001", "package": "openssl",
             "installed_version": "3.0.15-1", "rating": "unconfirmed", "rated": true}]
}
```
