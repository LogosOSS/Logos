---
title: Nightly Benchmarks
---

# Nightly Benchmarks

Logos admins manage each model/worker pair under **Model Details → Performance → Overview → Workers**.
Each worker shows its connection and automatic benchmark status. Select a worker, then open **Edit schedule** to see its workload and maintenance window.
The scheduler measures the worker's current settings first and uses each result to select a trial.

Schedules are off by default and persist in PostgreSQL. The nightly plan is independent
of the manual benchmark editor. Disabling a schedule cancels its active run and
restores the worker before it returns to production.

## Edit, Enable and Disable a Schedule

See the [illustrated admin walkthrough](../roles/logos-admin.md#nightly-benchmarks)
for screenshots of the schedule controls.

![Automatic benchmarks enabled in the performance overview](../static/img/roles/logos-admin-nightly-benchmarks.png)

1. Sign in as a Logos Admin and open **Models**.
2. Open the model's **Model Details → Performance** tab.
3. In **Overview**, select the worker under **Workers** and open **Edit schedule**.
4. Review the time window and **Request workload**. Apply any dataset change before enabling the schedule.
5. Select **Enable automatic benchmarks**. The worker shows any missing prerequisite beside the controls.
6. Check for **Enabled** and a green dot beside the worker.

The schedule persists after a page reload or browser close.
Open **Statistics → Maintenance** to change the daily window for all automatic calibration and nightly benchmarks.
Use **Typical hourly request load** to choose a time of low demand. Select the start and end in the displayed time zone, then **Save window**.
The end must be on the same day and more than 10 minutes after the start.
The new times apply at the next scheduler check, including the end-of-window rule for an active benchmark. Changing the window can admit a previously tested pair again that day within its existing daily quota slot.
To remove one pair from rotation, select **Disable automatic benchmarks** under **Edit schedule**, then confirm **Disable**.
Activation requires
an updated, connected worker. Run admission also checks the lane and the other
available workers.

The scheduler selects eligible pairs at runtime. Use **Benchmarks → Customize** for the manual dataset editor and question previews.

After the nightly run, open **Overview**.
If the model has more than one worker, then select the worker under **Worker**.
Use **Timeline** and **Currently deployed** to inspect the results for that worker.
Open **Analysis → Inspect saved runs** to inspect individual saved measurements.

## Model for parameter suggestions

Nightly uses the environment's model selection from **Agents → Runner controls → Model inference**.

- **Local** uses an eligible worker already serving the selected model and excludes the worker being benchmarked. An automatic local Agent selection keeps the built-in Nightly model, `Qwen/Qwen2.5-Coder-14B-Instruct-AWQ`.
- **Cloud** uses the selected Logos provider and model through the webservice. If the registered provider address changes, confirm the selection again in **Model inference**.

The model receives candidate parameters, aggregate measurements, and GPU limits. Logos asks it to reduce median response time while keeping p95 at or below baseline. The frozen benchmark workload runs on the benchmark worker.
If a suggestion is unavailable or invalid, Logos chooses the next candidate using its tuning rules.
Open the trial in **Timeline**. Under **Changed parameters**, the saved result identifies **Suggested by the Agent model** or **Selected by tuning rules** when the selection source was recorded.
For a cloud suggestion, the scheduler authenticates with the configured provider key. The administrator’s browser account does not identify this request.
The trial stores the selection source and parameters. It does not store the original model request, response or provider request ID.
For the original payload, check the receiving provider’s request logs if its logging policy retained it.

## Results

**Benchmark runs** shows the run, model, changed parameters, measurement times and output throughput.
Nightly trials link to the measured production baseline for that worker, model and maintenance window.
**Before** shows this baseline. **After** shows the measured result. **Change** shows the percentage difference.
The **Benchmark runs** table groups measurements by dataset identity and shows each saved dataset name.
Runs from different comparison references remain together when they use the same frozen dataset.
Select **Run**, **Measured from → to**, **Before**, **After** or **Change** to sort within each dataset.
Each sort control cycles through the initial order, ascending order and descending order.
The third selection restores the initial order. Missing measurements remain last.
A dash means the value or baseline is unavailable. Historical timestamps are not reconstructed.
Under **Performance → Analysis**, open **Compare parameter values** for matching runs or **Inspect saved runs** for individual configurations.

## Automatic Pair Rotation

Each night admits at most `LOGOS_NIGHTLY_MAX_PAIRS` enabled model/worker pairs with capacity.
Pairs without a previous attempt come first, followed by the oldest previous attempt.
The pair ID determines the initial order when previous attempt dates match.
The scheduler tests the selected models on each worker in sequence.
Workers can run in parallel if the maintenance limit permits it.
If no measurement starts because a worker lacks GPU capacity, the next available pair can use its daily place.
The scheduler excludes disabled pairs.

The quota counts admitted pairs, including failed or cancelled plans. All
parameter configurations, further rounds and bounded retries belong to the same pair's slot.
The count persists across application restarts and disabling/re-enabling a
schedule cannot reset it. The next Berlin calendar date has a fresh quota.

The shared admission cutoff can leave fewer than 2 pairs tested. Remaining
pairs keep their priority for the next night. Recovery of an interrupted worker
always happens before selection, even when tonight's quota is already full.

The scheduler divides 12 trial jobs as evenly as possible among the selected models on each worker.
A trial retry that starts a job uses another place in the budget.
Baseline measurements and confirmation runs have separate places.
It allows time to repeat an eligible trial for confirmation.
Within a model block, successive rounds use the same prepared lane and GPU reservation.
The block ends when the budget runs out, no candidates remain, or the worker cannot continue.
Logos restores the serving configuration and releases the reservation before it tests another model.
The daily quota limits distinct pairs, not rounds.
A failed baseline or a round without successful variants does not schedule another round.
If the baseline fails, the scheduler stops the remaining variants and restores the worker.
The round has status `failed` because the variants have no valid comparison baseline.
Disabling a schedule stops further rounds. Pending recovery always takes priority.

## Time and Failure Policy

Window times use the deployment time zone, which defaults to `Europe/Berlin` and follows daylight-saving changes.

- Start configurations and retries from the shared start time inclusive to the end time exclusive.
- At the end of the window, stop an active run with fewer than 50% of its measured requests
  successfully completed. Started requests and output tokens do not count
  toward this percentage. With 50 samples, at least 25 must have completed.
- At or above 50%, let the current configuration finish. Do not start another
  configuration afterwards. The runner's two-hour measurement timeout remains
  an outer limit; the preparation budget is separate.
- During measurement, 5 minutes without output content or a successful
  request completion stops the run. Transport and lease heartbeats do not
  count. This watchdog also applies after the window ends.
- A stalled run gets at most 1 retry with the same configuration, after a
  worker-lane restart, and only before the window ends. A second stall skips that
  configuration. Configuration errors are recorded and skipped without retry.
- Preparation and warm-up have a separate 15-minute budget. Worker draining
  also has a 15-minute budget. Cleanup can finish after the nominal window.

The watchdog checks progress every 1 s. The scheduler checks eligible schedules
every 15 s. These intervals do not guarantee an exact response time.

## Workload and Parameter Plan

The first round measures the current production configuration as the baseline.
Later rounds can use that measurement ID if the dataset snapshot, load profile, serving configuration and measurement environment match.
If evidence is missing or these conditions change, the scheduler measures a new baseline.
Each new maintenance window also requires a new baseline.
The scheduler selects up to 4 trials during the round.
Each trial changes 1 parameter from the best eligible configuration measured in the round.
The scheduler checks worker limits and excludes configurations it already tried.

| Parameter | Trial values |
|---|---|
| `max_num_seqs` | Initial options for an automatic limit include 4 and 8. |
| `max_num_batched_tokens` | Initial options for an automatic limit include 2048 and 4096. |
| `kv_cache_dtype` | `auto` or `fp8` on supported CUDA deployments of Qwen2.5-Coder 7B AWQ, Qwen2.5-Coder 14B AWQ, and Qwen3.8-27B. |
| `enable_prefix_caching` | Enabled or disabled on compatible CUDA deployments. |
| `speculative_config` | Off or N-gram with up to 3 draft tokens on compatible CUDA deployments. MTP with 3 draft tokens is also available on supported Qwen3.8-27B deployments. |

The N-gram preset looks for matching sequences of 2 to 5 tokens in the request and generated text.
Logos automatically makes these variants available to the scheduler based on the GPU, vLLM version and serving configuration.

The scheduler calculates numerical options around the best measured configuration.
It tests in an untried direction or reduces the step within a measured interval.
If a faster trial changes one numeric batching limit and narrowly misses the p95 check, Logos records the midpoint.
If the worker supports that midpoint and has no eligible candidate, Logos can test it in a later trial.
If the scheduler has multiple options, then it asks `Qwen/Qwen2.5-Coder-14B-Instruct-AWQ` to return one candidate ID through the Logos gateway.
The scheduler sends the candidate settings, aggregate measurements, GPU limits, and time left.
The model must be ready on a separate worker and available to the managed Logos agent key.
If the model is unavailable, the call times out, or the response is invalid, then the scheduler selects the candidate by rule.
The rule gives priority to parameters with fewer trials near the best measured configuration.

Without a saved request workload, every configuration uses GSM8K `main/test`, the `question` column, 50 requests,
512 maximum output tokens, concurrent profile with concurrency 4, and seed 42.
Quantization, context length and model weights are not search parameters.
The fixed output cap is not itself an optimization parameter.

Logos stores completed GuideLLM reports in `model_provider_benchmarks` and shows them in the performance comparison.
Internal benchmark requests use the `log_entry` logging path.
The status endpoint shows the baseline in the plan because the scheduler selects later configurations during the round.
The round report records each tested configuration, selection source, outcome, retries, and benchmark ID.
Hugging Face runs retain the original production settings.

## Fixed Request Workloads

Select the worker and open **Edit schedule**. **Request workload** shows the dataset in use for this worker.
Select **Change dataset** to see the available choices. Logos groups saved snapshots by source and the shared part of their name.
If an entry has several snapshots, select a specific snapshot before you apply the change.

1. Choose **Recent FULL request logs** under **Dataset source**.
2. Keep **Latest 100 requests** to use recent traffic regardless of age. For a time window, choose **Last 24 hours**, **Last 3 days** or **Last 7 days**.
3. Select **Create and apply dataset**. Logos shows the number of requests saved. The selection ends when you create the dataset.

On production, Logos reads the selected model’s most recent successful, replayable FULL requests from the production request log. The default selection takes up to 100 requests. A time window can include up to 500. Both selections stop at 5 MB. Benchmark traffic is excluded. Every baseline and candidate uses the same saved inputs until you apply another dataset. An empty window leaves the current selection in place.

The database stores an ordered copy of the inputs and inference settings.
It excludes request headers, API keys, user identities and response bodies.
Deletion of source logs does not remove this copy.
Treat the saved inputs as private data with their own retention requirements.
The content hash identifies the selected requests and their order.
The user interface shows the saved dataset name and its original freeze date.
Repeated use of the same dataset retains its name, identifier and freeze date.
A new benchmark date or comparison reference does not change the dataset date.
The full content hash remains available in the configuration details.
Unsupported inference controls and non-text content cause rejection.
The feature rejects missing, failed, non-FULL or mixed-model source requests.
Benchmark requests cannot become source data.

GuideLLM measures every configuration on the complete snapshot with 4 concurrent requests.
Each request retains its temperature, tools and output limits.
If the source omits an output limit, then Logos adds no output limit.
Worker context limits still apply. A truncated or incomplete response fails the configuration.
Failure details show successful, errored and incomplete request counts.
Known response failures also show the source request ID and a fixed error description.
HTTP failures show the status code. Provider error text, request content and credentials remain excluded.
GuideLLM measures throughput, request latency, TTFT and TPOT.
The result distributions include the maximum observation, shown as p100.
The saved results also contain token counts and completion reasons.
A change of measurement engine starts a new optimization reference.
They do not contain response text.

## Deployment-Specific Request Sources

Dev can retain its manually selected, fixed 10-request pilot workload.
Leave `LOGOS_NIGHTLY_REQUEST_USERNAME` empty on Dev.

For Prod, set `LOGOS_NIGHTLY_REQUEST_USERNAME` to the exact username of the intended source user.
Use the username from the Prod user record. Do not use a display name or a user ID from Dev.
For workflow deployments, add this variable to the **Prod** GitHub environment.
The deploy workflow copies it to the service configuration.
The setting applies to all enabled nightly schedules in that deployment.
The orchestrator reads its own configured database. It does not connect Dev to Prod.
Deploy migration 069, the orchestrator and the user interface together.

Logos stores 1 source selection for the day before calibration or the first Nightly round, whichever comes first.
The cutoff is the start of the shared maintenance window, 05:00 Europe/Berlin by default. Once Logos freezes the day’s selection, later edits to the window keep that selection and its original cutoff.
The selection contains the latest 50 successful FULL requests with stored inputs.
Both request arrival and completion must occur at or before the cutoff.
The recorded `log_entry.user_id` must match exactly 1 user with the configured username.
Shared keys without an individual recorded caller cannot establish this identity.
Benchmark replays, other users, failed requests and requests without FULL inputs cannot enter the selection.
The order is request arrival, newest first. The request ID resolves equal arrival times.
The source model does not restrict selection. All tested models use the same selected inputs.

The scheduler selects a trial after each measurement.
Every configuration uses all 50 saved requests with 4 concurrent requests.
No request is replaced during a plan or after an application restart.
Source-log deletion does not remove the saved inputs.
New requests after the cutoff wait for the next night.
The source selection persists separately from each model's workload hash.

If fewer than 50 requests qualify, then the night has no request dataset.
Unsupported request formats or a snapshot above 5 MB also block the selection.
Chat Completions and native Messages requests can enter the selection.
Messages replay retains the system prompt, thinking controls and client-side tool history.
The benchmark does not execute client tools. Server-side tools and external MCP servers are rejected.
Responses API requests and non-text content remain unsupported.
The system reports this reason and does not substitute Hugging Face or another user's requests.
A blocked selection stays fixed for that date. The next night makes a new selection.
The user interface shows the configured source and its current selection error.
Manual dataset changes are unavailable while this deployment policy is active.

When the selected inputs change, Logos retains candidate parameters for the same source user and captured environment.
The new cohort starts with a fresh measurement of the baseline.
Compare each candidate with that night's baseline on the same request cohort.
The fixed Dev pilot retains its reference across nights while its inputs and captured environment stay unchanged.

## Iterative Optimization and the Fixed Reference

Rounds with comparable conditions use the same measured production baseline within the window.
The first successful production measurement establishes the fixed reference for that workload and environment.
The reference does not reuse measurements from another dataset or an earlier Hugging Face run.
A change to the workload, captured hardware, worker version or other serving settings starts a separate series.
Batching changes remain in the same series.
The search state and reference persist across application restarts.

For a saved workload, Logos matches each trial request to its baseline request. Every request must succeed with the expected finish reason.
A text response with zero output tokens fails the completion check if its baseline produced text.
A difference in output length of more than 20% raises a warning for that request. The warning alone does not exclude the trial.
Workloads with functional coding checks also compare the results of each test case.
A trial must preserve every case that the baseline passes. Both runs must record all expected cases.

Logos measures end-to-end response time from the start of each request to its completion.
The median must decrease. The p95 must stay at or below the p95 of the trial’s baseline.
Equal medians, a higher p95, or missing latency measurements do not qualify. Output tokens per second describe throughput separately.
Among eligible trials, Logos prefers the lowest median response time. A new search starts when the selection policy changes.
Existing runs keep their original decision.

If only the p95 check fails by up to 5%, Logos can repeat the baseline and the candidate on the same frozen workload.
The pair uses 2 available trial slots. The scheduler reserves time to restore the worker.
Open the original trial and read **Latency recheck** to compare both repeats and the difference between the baseline measurements.
The diagnostic result belongs to that trial. Only an eligible trial and its separate confirmation can change live settings.

With a saved request dataset and 1 existing serving replica, Logos repeats the selected trial before automatic adoption.
Both the trial and its confirmation must pass the completion and latency checks against the same baseline.
If confirmation succeeds, then Logos applies the candidate settings. Otherwise, it restores the original settings.
After adoption, the next round measures the new serving settings as its baseline.

The PostgreSQL recovery journal records adoption intent before Logos changes the live lane.
After the worker confirms the lane is ready, Logos stores the adopted benchmark and its parameters in `nightly_benchmarks.optimizer.production_adoption`.
Automatic adoption applies to the running lane. Central node model configuration is managed separately.
Logos allows up to 15 minutes for fresh readiness telemetry after a restart command succeeds.
If adoption fails, then Logos records a separate notification for Logos Admins and tries to restore the original configuration.
The notification links to the eligible benchmark and shows the parameter values, median and p95 response times, and failure reason.
If rollback fails, then the benchmark lane and its GPUs remain reserved until recovery succeeds.
After an application restart, recovery completes the recorded adoption or restores the original settings.
A disabled schedule cancels pending adoption.
The round report identifies an adopted benchmark or an adoption failure.

If the model has more than one worker, then select a worker under **Workers** in **Performance → Overview**.
The selection changes **Currently deployed** and **Timeline**.
Each completed run has one dot. Runs appear from left to right in completion order.
The vertical axis shows output tokens per second (tok/s). Each stem starts at zero. An open circle marks a baseline.
Trials show their change from the linked baseline, if available.
Slower runs and excluded trials remain visible. Select a run to open its configuration and result in a dialog.
The collapsed timeline shows the six most recent runs when available.
A blue ring marks a benchmark with the same settings as the active worker.
Select **Show all** to open the full timeline at the newest run. Scroll left to see earlier runs.
If the live settings cannot be matched, select **Last adoption** to find the last confirmed adoption in its timeline.
Each saved workload has one timeline. Measurements can span worker releases.
Select the info icon at a dashed line to see which settings changed since the previous run.
Expand **What does Logos check?** for the nightly adoption checks and their response time limits.
**Currently deployed** shows the worker's latest runtime report for the selected model.
Check the worker state and the time of its report.
The open overview updates the worker report automatically. A stale report triggers a new request to the worker.

For an active replica, the card shows the reported serving settings. **Auto** means vLLM selects the KV cache data type.
The card can also show the resolved data type when the engine reports it. For N-gram decoding, it shows the number of draft tokens.
A sleeping or stopped lane can still report its configuration.
If the model has no active lane, then the card shows any explicit settings the worker reports for it.
During a benchmark or recovery, the card identifies temporary settings.

Expand **Benchmark history** to inspect saved results and past adoption decisions.
Select a trial in **Timeline** to compare its parameters with the round baseline.
Open **Warnings and exclusions** to see a length warning or the reason Logos excluded a run.
**Answer length changes** shows the baseline and trial token counts for each answer more than 20% shorter or longer. Request numbers follow the saved dataset order.
A completed eligible winner is saved before the next trial starts.
Recovery can apply this saved winner if a later trial is interrupted. Disabling the schedule cancels pending adoption.
These measurements do not establish statistical significance.
Version 3 of the Dev coding pilot uses 50 stored synthetic coding conversations with natural output lengths.
Ten scenarios contain code, schemas, incident logs and specific change requests.
They cover leases, permissions, caching, pagination, streaming, billing, webhooks, uploads, recovery and dependency scheduling.
Forty requests contain an earlier analysis and a follow-up question. Ten requests start a conversation.
The inputs contain approximately 1,070–1,296 Qwen tokens per request, including the chat template.
These counts use the model tokenizer. Deployed counts can differ with another template.
The corpus is `logos-orchestrator/src/logos/benchmarks/dev_coding_workload.json`.
Each replay uses the same inputs, seeds and concurrent request count.
Requests use temperature `0.2` and repetition penalty `1.05`. They contain no `ignore_eos` or explicit output limit.
The model can end each answer naturally. Logos does not force a fixed output length.
The corpus contains no copied production requests.
This pilot does not reproduce the full production request distribution or guarantee a standard deviation below 2%.
Use repeated measurements and a separate evaluation dataset before drawing performance conclusions.

Version 4 adds 2 SQLite tasks and checks the answers against 6 test cases after the timed replay.
The cases check cursor pagination and the order of resumed upload parts on isolated test data.
On the Dev deployment workflow, select **save-quality-workload** to register version 4 in the dataset picker.
To register it inside the Dev orchestrator, run `python -m logos.benchmarks.dev_nightly_pilot --save-quality-workload`.
In **Edit schedule**, select the version 4 snapshot and choose **Apply dataset** to start its comparison series.

To upgrade the Qwen pilot on **Hochbruegge VM2**, select **upgrade-quality-workload** in the Dev deployment workflow.
For the same operation inside the Dev orchestrator, run `python -m logos.benchmarks.dev_nightly_pilot --upgrade-quality-workload`.
The command selects version 4 only when the pilot still uses its exact frozen version 3 dataset.
It preserves the automatic benchmark switch. The output shows the dataset before and after the check.
If the schedule is busy, repeat the operation after the current benchmark finishes.

## Completion Notifications

Logos records the measurements during each model block. A reused baseline keeps its original measurement ID.
The timeline and the completion count include each successful measurement once.
It emits no completion event while another round can start.
After the final configuration check, Logos stores the final state and completion event in one transaction.
The event records the session outcome, completed round count and total successful measurements.
Logos retries failed notification delivery, including outside the maintenance window.
A stable event key prevents duplicate notifications after a retry or application restart.
When a changed window runs again on the same day, that run has its own completion notification and round counts.
Logos Admins receive a notification with the nightly outcome.
The inbox summarizes the outcome in up to three lines. Select the notification to open the full report and mark it as read.
The session count includes baselines, trials and confirmation runs.
The report identifies the selected measurement and separately states whether the worker adopted new settings.
If the report selects the round baseline, it shows the median and p95 of that baseline once.
For latency-based selection, the report includes the number of measured trials in that round when available.
Select **View benchmark** with its number to open the measurement in **Model Details → Performance**.
From a baseline, select a trial under **Variants compared with this baseline** to see its settings and eligibility.
The page selects its dataset and shows the result, baseline, percentage change and changed parameters.
This link remains available after the notification is read.
If the measurement is deleted, then the page identifies the unavailable benchmark.
A recovery that still needs attention does not emit a completed event.

## Worker Ownership and Recovery

After automatic recovery, Logos can start a new round during the same maintenance window.
Each model and worker pair can restart up to 2 times after recovery per night.
After the limit, Logos ends testing for that pair when the worker returns to service.
If the window ends or the schedule is disabled, then Logos completes recovery and stops testing.

One PostgreSQL advisory lock gives 1 scheduler control of each nightly batch.
Each batch uses at most `LOGOS_MAINTENANCE_MAX_NODES` distinct workers.
The lock excludes new manual benchmarks until the batch finishes cleanup. A persisted
local-date claim limits distinct pairs after an application restart.
The scheduler uses the saved progress and remaining trial budget to continue within the same window.
Existing manual benchmarks finish before nightly admission.

The selected worker must be online, healthy and not calibrating. Logos measures one vLLM lane.
If the model has no ready lane with its own GPUs, then Logos can start a temporary lane.
If the model has several replicas on the worker, then Logos directs benchmark requests to the selected lane.
The scheduler lets requests already accepted for that model finish before the round starts.

The worker reserves all GPUs that the benchmark lane needs for its configured parallelism.
It checks the estimated GPU memory for the lane and its warm-up.
The check uses live NVIDIA memory telemetry, an explicit KV-cache budget, and a calibrated or measured lane footprint.
If another compute process uses a selected GPU, then Logos waits and can retry within the maintenance window.
The worker prevents other Logos lanes from starting or waking on the reserved GPUs.
Other models can continue to serve on GPUs outside that group.

Logos saves the benchmark lane configuration before it changes the lane. After testing, it restores that configuration or removes the temporary lane.
Automatic adoption applies to rounds that use one existing serving replica.
Cancellation and recovery use the same saved state.
If restoration fails, then Logos keeps the reservation and journal and pauses further nightly plans.
The scheduler checks for recovery after an application restart.

Recovery uses a separate execution lock to detect an interrupted nightly run.
A live execution, an unrelated job, or a manual benchmark claim prevents recovery.
The scheduler blocks further requests from an interrupted job and requests fresh worker status.
It marks the job as failed only after the worker confirms that its requests ended.
The journal selects the production configuration. Unknown worker status keeps the recovery journal active.
Job age alone never permits recovery.

Recovery waits for the benchmark lane and other lanes of the same model.
If a journal from an earlier version includes additional lanes, then recovery waits for those lanes too.
It reads the request counters from the worker itself.
Production traffic on other lanes of the worker does not hold the recovery back.
The worker also refuses the restart while the lane still has requests.
A lane pinned to its GPUs restarts while holding only that lane and those GPUs, so requests on other lanes finish normally.
The orchestrator's own request counter does not delay a recovery.

### Release a Recovery

A recovery that cannot finish keeps the maintenance slot.
The **Maintenance** status on the statistics page offers **Release recovery** for it.
Logos first asks the worker for its lanes.
It releases the recovery only after the worker confirms the original settings,
the restored lanes and the removal of any temporary benchmark lane.
Then it marks the recovery as `interrupted_recovered` and frees the worker.
Open benchmark jobs of this recovery are marked as failed.

If the worker is offline or the lane inventory differs from the saved state, Logos refuses (HTTP 409).
The box then offers **Force release**.
A forced release leaves the worker in its current state, which can include a
temporary benchmark lane, changed settings or lanes waiting to be restored.
Check or restore the lane on the worker before you force the release.
Logos refuses both actions while a recovery or one of its jobs is running.
The orchestrator log and the audit log (`provider.nightly_recovery_released`) record every release.

Nightly GPU budgets require NVIDIA GPU telemetry. The scheduler checks worker support before it admits a round.
Manual benchmarks on Metal support changes to `max_num_seqs` and `max_num_batched_tokens` with valid measured telemetry.

The application retains its existing single-orchestrator routing architecture;
this feature does not introduce multi-process worker-session sharing.

## Deployment

Model profiles and calibration snapshots use the central Logos database.
Workers fetch their profiles before lanes start and receive central changes through `sync_model_profiles`.
The nightly schedule and recovery journal use the same PostgreSQL database.
Benchmark runs do not restore local profile files.

Apply `058_central_model_profiles.xml` and the nightly migration before workers connect.
A calibration measured under another hardware, vLLM or configuration key is stale until the next calibration succeeds.
Automatic calibration runs first during the maintenance window.
Benchmarks use the remaining time.

Deploy webservice changelog `065_nightly_benchmarks.xml` before the orchestrator update.
Its `065-*` changeSets adopt existing tables through schema preconditions.
Earlier Liquibase history entries remain unchanged.
Before rollback, stop maintenance admission and let active claims finish.
Reverting parallel maintenance restores singleton keys and fails safely if either table contains multiple claims.
A full rollback removes schedule and claim tables, including their data.
Then deploy the orchestrator, web application and updated worker code.
Stop the old orchestrator before the migration changes the maintenance tables. Workers advertise
`supports_benchmark_restart`; activation rejects workers without this feature.
Enable only the desired model/worker pairs after deployment. No schedules are
enabled by the migration or by application startup.

## Calibration Priority and Shared Execution

Automatic calibration remains enabled by default, from 05:00 to 08:00 in `Europe/Berlin`.
The environment supplies the initial start and end times through `LOGOS_MAINTENANCE_WINDOW_START` and `LOGOS_MAINTENANCE_WINDOW_END`.
A saved schedule in **Statistics → Maintenance** takes precedence. `LOGOS_MAINTENANCE_TIMEZONE` defines the time zone.
On upgrade, Logos keeps the previous window if every enabled pair had the same explicit window. With different windows, or no enabled pairs, Logos uses the deployment default until an admin saves the shared window.
The old `LOGOS_CALIB_WINDOW_*` and `LOGOS_CALIB_TIMEZONE` variables no longer control the window.
Replace those deployment settings before the update.
The Performance tab reads the effective times from the status API.
`LOGOS_CALIB_ENABLED=false` disables automatic calibration. It does not disable manual calibration.
The window must end on the same day, more than 10 minutes after its start.
New benchmark configurations stop when the window ends.

Calibration has priority. A healthy worker with pending calibration blocks new benchmarks during the calibration window.
Each worker gets at most 1 automatic calibration attempt per window.
Benchmarks wait for these attempts and may start until the shared window closes.
If new calibration work appears during a benchmark, the current run finishes first.
The scheduler restores the worker and stops the remaining benchmark plan with `calibration_pending`.

`LOGOS_MAINTENANCE_MAX_NODES` limits simultaneous workers in automatic calibration and benchmark runs. The default is `1`.
Set it to `2` to permit 2 automatic calibrations or 2 benchmarks on different workers at the same time.
Calibration and benchmark phases remain separate. Each worker runs only 1 maintenance operation at a time.
Manual benchmarks, including cloud benchmarks, also use the limit. Manual calibrations can run concurrently on distinct workers.
Conflicting manual starts return HTTP 409. They do not enter a queue.
Automatic calibration stops at the end of its window. The 50% completion rule applies only to benchmarks.

PostgreSQL stores the active calibration and manual benchmark claims.
A worker must confirm that calibration ended before the orchestrator releases its claim.
A timeout or a terminal event alone does not release it.
Update workers before use: the coordinator requires the `get_calibration_status` command.
Automatic calibration skips a worker that does not list this command.
Manual benchmarks retain their claim until process cleanup completes.

If the worker refuses calibration because a session is already running, the coordinator requests fresh calibration status.
It releases the claim only when the worker confirms that no calibration is active.
If this status request fails, reconciliation retries later and the claim stays active.
Any other refusal releases the claim at once. The worker did not start a session.

A worker without the `get_calibration_status` command answers it with `Unsupported bridge command`.
The coordinator then uses the calibration state from the worker's status reports.
It releases the claim when the worker reports no calibration session.

If a calibration start has no reply, the claim stays active.
Use the calibration stop action after the worker reconnects.
The stop action confirms worker completion before it releases the claim.
Automatic calibration also sends this stop command after its window closes.

An orchestrator crash can leave a manual benchmark claim or an active manual job record.
Age alone does not release these records.
An operator must stop the original benchmark process and verify worker cleanup before database recovery.
Then mark the affected job as failed and remove its matching `maintenance_benchmark` record.
Keep every nightly recovery journal until the scheduler restores the original worker configuration,
or release it with **Release recovery** (see [Release a recovery](#release-a-recovery)).

## Maintenance Capacity

`LOGOS_MAINTENANCE_MAX_NODES=1` runs automatic calibration and benchmarks sequentially.
A larger positive integer permits parallel maintenance on different workers.
The nightly quota defaults to 2 model/worker pairs per date.
Two pairs on the same worker run sequentially.
Use the same limit on all orchestrators. Invalid values prevent startup.
The old `LOGOS_NIGHTLY_ALLOW_SINGLE_WORKER` variable no longer controls admission.

The configured maintenance limit applies to benchmarks and automatic calibration. An operator can start manual calibration on separate workers concurrently. Each worker accepts one calibration at a time, and active benchmarks or recovery block new calibrations.
The selected worker must still be online, healthy and free of calibration.
Existing requests for the benchmarked model finish first. Other models on the same worker can continue to serve.
All time limits, recovery checks and configuration restoration still apply.
This setting does not enable schedules. Enable each intended model/worker pair separately.

## Offline Calibration Recovery

An offline worker keeps its durable calibration claim.
The scheduler continues its cycle and checks other calibration claims.
Benchmarks remain blocked until all calibration claims are released.
Reconnection and a confirmed calibration stop are the preferred recovery path.

The **Maintenance** status on the statistics page shows every claim.
For an offline worker, or a worker that cannot report its calibration status, it offers **Release claim**.
This action first tries a normal stop. It keeps the claim while the worker still reports a session.
It also keeps the claim of an online worker that does not answer the stop, because no answer does not prove a stop.
Try again, or release the claim once the worker shows as offline.
It keeps an unconfirmed start on an online worker for 20 minutes, because the start can still run.
Otherwise it releases the claim. The orchestrator log and the audit log record the release.
Before you release the claim of an offline worker, make sure that the worker cannot resume calibration.

If the web application is not available, use this procedure with database administrator access.

1. Identify the affected `provider_id` and `token` in `maintenance_calibration`.
2. Stop the worker and its inference processes through the host management system.
3. Disable automatic restarts for that worker.
4. Confirm that the worker processes cannot resume calibration.
5. Record the provider, token and shutdown evidence in the incident record.
6. Open a PostgreSQL session on the central Logos database.
7. Set the variables below to the exact provider and token from step 1.
8. Run the transaction below.
9. Confirm that exactly 1 row was deleted.
10. If no row was deleted, inspect the current claim before another attempt.
11. Keep the worker stopped until its configuration and calibration state are verified.

Do not release a claim based only on an offline indicator or a network timeout.
Do not delete nightly recovery journals or manual benchmark claims through this procedure.
Use **Release recovery** for a nightly recovery journal.
The transaction uses the same maintenance lock as the application.
A changed token prevents deletion of a newer claim.

```sql
-- In psql, replace these example values with the recorded provider and token.
\set provider_id 20
\set claim_token 'recorded-calibration-token'
BEGIN;
SET LOCAL lock_timeout = '5s';
SELECT pg_advisory_xact_lock(125500301);
DELETE FROM maintenance_calibration
WHERE provider_id = :provider_id AND token = :'claim_token'
RETURNING provider_id, token;
COMMIT;
```

A lock timeout aborts the transaction. Run `ROLLBACK` before another attempt.
The next scheduler cycle reads the remaining claims from PostgreSQL.

## Deployment Recovery

A schedule retains its recovery journal independently of the model/provider
deployment. Deleting a deployment must not delete the original settings needed
to restore its worker. Schedules whose deployment no longer exists are disabled.

## Status and Activation API

The webservice requires the `logos_admin` role for these endpoints. The web
application uses the `/api` prefix; the webservice paths below omit that prefix.
The orchestrator's corresponding `/internal/model_benchmarks/nightly/*` routes
require the shared internal secret.

| Webservice endpoint | Request |
|---|---|
| `GET /logosdb/maintenance/window` | Returns the effective window and deployment time zone. |
| `PUT /logosdb/maintenance/window` | `{ "start": "02:00", "end": "05:00", "expected_start": "05:00", "expected_end": "08:00" }`. A concurrent edit returns HTTP 409. |
| `POST /logosdb/model_benchmarks/nightly/overview` | No request body. Returns the next-window candidates and rotation states. |
| `POST /logosdb/model_benchmarks/nightly/status` | `{ "model_provider_id": 31 }` |
| `POST /logosdb/model_benchmarks/nightly/configure` | `{ "model_provider_id": 31, "enabled": true, "expected_enabled": false }` |

`model_provider_id` identifies a deployment pair, not a model ID or provider ID.
To disable an enabled schedule, send `enabled: false` and `expected_enabled: true`.
A stale expected state returns HTTP 409. Enabling also returns 409 if the worker
lacks restart support or the pair still requires recovery.

Status includes `enabled`, `status`, `last_run_date`, `report`,
`recovery_required`, `plan` and `timezone`. A new, unsaved schedule can omit
`last_run_date`. The raw recovery journal is not exposed. The activation response
contains the saved status; use the status endpoint for the parameter plan.
`last_run_date` records admission, including failed attempts, rather than the
last successful measurement. Set `LOGOS_NIGHTLY_MAX_PAIRS` to change the default quota of 2 pairs per date.

## Operational States

| State | Meaning and next action |
|---|---|
| `scheduled` | Enabled and waiting in the rotation. Check the time window and other pairs' priority. |
| `unavailable` | Admission skipped the pair. Read the report for worker, lane or capacity requirements. No nightly slot was consumed. |
| `preparing` / `running` | The scheduler reserves the benchmark lane's GPU group and executes the plan. |
| `waiting_for_capacity` | The round needs more GPU capacity. The scheduler can retry within the current maintenance window. |
| `capacity_deferred` | The maintenance window ended while the round waited for GPU capacity. |
| `continuing` | The schedule has more work in this window. The scheduler uses its saved progress on restart. |
| `completed` | The night finished. Inspect individual outcomes; this does not mean every configuration succeeded. |
| `window_closed` | No further configuration can start after the shared window ends. |
| `window_closed_below_half` | Fewer than half of the current test's requests completed successfully before the benchmark window ended. The UI shows **Stopped · benchmark window ended**. |
| `preparation_timeout` / `stalled` | Preparation exceeded its budget, or measurement stopped making progress. Inspect the attempt report. |
| `recovery_required` | The original configuration is not ready. Resolve the worker error; keep the reservation and journal intact. |
| `interrupted_recovered` | The scheduler restored a worker from its persisted recovery journal. |
| `disabled` | The pair is excluded from future rotation. Check `recovery_required` before assuming cleanup is complete. |

A restart, a failed run or an opt-in change does not clear the nightly quota.
If fewer than 2 pairs run, check eligibility, existing manual jobs, recovery
and the shared cutoff. One long round can use the available admission window.

## Validation

Unit tests cover admission boundaries, daylight-saving transitions, the 50%
threshold, inactivity, disable, cancellation, retries and recovery. PostgreSQL
integration tests in `tests/integration/benchmarks/test_nightly_store.py` use an
explicit `NIGHTLY_TEST_DB_URL` and create an isolated temporary schema. They use
the production database manager's transaction-close behavior.

For a PostgreSQL integration run, use an isolated test database and the full
orchestrator dependencies. Exclude the unit-test conftest, which replaces SQLAlchemy
with stubs:

```bash
# From logos-orchestrator; use a disposable database URL.
NIGHTLY_TEST_DB_URL="$TEST_DATABASE_URL" \
  uv run pytest --noconftest tests/integration/benchmarks/test_nightly_store.py -q
```

Before the first production activation, complete these steps:

1. Deploy the complete change to a test environment with supported workers.
2. Run an actual benchmark on GPU hardware.
3. Verify its stored result.
4. Test both confirmation controls.
5. Verify quota rotation.
6. Test cancellation.
7. Test retry after a stall.
8. Verify restoration of the original configuration.
9. Use a controlled test clock to verify the 08:00 cutoff.
10. Test both sides of the 08:00 completion threshold with that clock.
11. Set the maintenance limit to `2`.
12. Verify parallel runs on different workers and sequential runs on the same worker.
13. Verify that other models on the selected worker still accept production traffic.
14. Fill the selected GPUs and verify that the nightly round waits for capacity.

A UI or database test alone does not verify an overnight run on real GPU hardware.
