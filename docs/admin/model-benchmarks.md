---
title: Model Benchmarks
---

# Model Benchmarks

Use **Model Details → Performance** to measure a model on a specific provider.
You need the **Logos Admin** role to start a benchmark.
Benchmarks measure speed and throughput. They do not grade the generated answers.

## Before You Start

- A Logos worker must be connected and must report its status. The orchestrator must have capacity planning available.
- A Logos worker needs no separate benchmark endpoint or API key.
- An external provider uses its configured endpoint and credential.
- Only one benchmark job can run on a provider at a time.

## Configure a Run

1. Open **Models → Model Management**.
2. Select the model.
3. Open **Performance → Benchmarks**.
4. Check the selected online worker, or select another available provider.
5. Set the sample size.
6. Select **Review benchmark**.

To change the test setup, select **Customize**. Change the dataset, request profile, output limit or worker parameters.
Select **Done** to keep the settings and return.
To compare configurations, open **Repeat or compare settings** in the same dialog.

Logos selects an online worker when available. Offline workers cannot be selected.
Your explicit provider selection remains unchanged when the status updates.

The default dataset is `openai/gsm8k`, variant `main`, split `test`, with the `question` prompt column.
The default run uses 50 samples, a sequential profile, seed 42 and at most 512 output tokens per request.
One warm-up request runs before measurement. Its result is not part of the measurement.

| Setting | Supported values |
| --- | --- |
| Sample size | 1–100 for public datasets, or all requests in a saved dataset (up to 500) |
| Maximum output tokens | 1–4096 per request |
| Concurrent requests | 1–32 |
| Dataset | Public Hugging Face dataset with a plain-text prompt column |
| vLLM overrides | Logos workers only |

Open **Dataset preview** to show up to 5 example rows.
**View on Hugging Face** opens the selected dataset variant and split.
Private datasets, gated datasets and structured conversation columns are not supported by this editor.
The orchestrator starts GuideLLM for each public dataset benchmark. GuideLLM downloads the dataset when the job starts.
A small sample size does not necessarily limit the dataset download size.

### Saved Request Datasets

For a Logos worker, **Customize → Input dataset** also lists saved request datasets for that model.
Select a dataset to replay all its saved requests. The sample size becomes fixed at the saved request count.
The Go orchestrator replays these requests directly on the selected worker.
Each run preserves the source prompts, inference controls and output limits.
The Hugging Face dataset, prompt column, seed and output-limit controls do not apply to these runs.
Select **Concurrent** and set **Concurrent requests** to use the same load for each configuration.
Batch configurations keep the selected saved dataset. They cannot vary its request count, seed or output limits.
Under **Performance → Overview → Workers**, select a worker and open **Edit schedule**.
Create a saved dataset under **Request workload** before selecting it here.

![Manual benchmark with a saved request dataset](/img/roles/logos-admin-benchmark-saved-requests.png)

### Desktop Example

In **Performance → Overview**, select a worker under **Workers** to change **Currently deployed** and **Timeline** together.
Read **Currently deployed** for the selected worker's reported state and settings.
Select **Edit model settings** to compare the saved and reported settings in the node model editor.
Select **View performance** to return to the same worker.
The open overview updates the worker report automatically.
The chart shows the dataset, requests per run and concurrency. Select a trial to compare it with its baseline.
Select **Benchmarks** to configure a manual run.
Select **Request measurements** for production request times, or **Analysis** for comparisons and saved configurations.
Expand **Overview → All benchmark runs** for the history. Active jobs remain visible in every section.
Each saved dataset has one timeline. Select the info icon above a dashed line to compare the saved settings of the two adjacent runs.
Select a run in **Timeline** or **All benchmark runs** to open its details in a dialog.

The screenshots show the local application with example data, navigation and complete page content.
They demonstrate the interface, not a live benchmark measurement.
Provider names and measured values depend on your deployment.
Select an image to view it at full size.

[![Performance overview with worker status, deployed settings and the timeline](/img/roles/logos-admin-nightly-results.png)](/img/roles/logos-admin-nightly-results.png)

## Confirm the Start

1. Select **Review benchmark**, or **Review batch** for a batch.
2. Check the provider, dataset, sample size, run count and production traffic information.
3. Select **Start benchmark** to submit the job, or **Cancel** to close the dialog.

Closing the dialog does not start a job.
Closing the browser after confirmation does not stop a submitted job.
After a successful start, the setup closes and **Performance** shows the job status.
If the start fails, **Benchmarks** keeps your settings and shows the error.

[![Desktop benchmark confirmation dialog](/img/roles/logos-admin-benchmark-confirmation.png)](/img/roles/logos-admin-benchmark-confirmation.png)

## Production Traffic During a Benchmark

The **orchestrator** reserves all lanes for the selected model on the selected worker.
It reserves the worker/model pair, even if no lane exists yet.
The worker node loads the model and executes requests. The orchestrator controls which requests can use the reserved lanes.

The reservation starts before benchmark preparation and remains active until job cleanup.
It covers newly created lanes, replacement lanes and the intervals between batch runs.
There is no permanent benchmark-only lane setting.
Other models on the same worker remain available.

Requests admitted before the reservation finish before measurement starts.
New production requests wait or use another eligible provider, subject to normal request limits and timeouts.
Authenticated benchmark requests can use the reserved lanes.
The capacity planner does not reclaim those lanes during the job.

Completion, failure and cancellation release the reservation.
A drain timeout fails preparation instead of starting measurement with existing requests still active.

External provider benchmarks do not reserve provider capacity.
Other traffic on that provider can affect the measurements.

## Run a Batch

1. Select **Customize**, open **Repeat or compare settings**, and enable **Run a batch**.
2. Set the repetitions per configuration.
3. Add the parameters to vary.
4. Enter each value list or numeric range.
5. Check the configuration preview.
6. Select **Done**, then select **Review batch** and confirm the batch.

One confirmation starts the complete batch.
Each configuration repeats before the next configuration starts.
Multiple varied parameters produce all combinations.
The limits are 1,000 configurations and 10,000 total runs.
The sample count applies separately to each run.
If the configurations use different sample counts, the confirmation shows their minimum and maximum.

The reservation remains active between configurations and repetitions.
The first failed run stops the remaining batch. Completed measurements remain stored.
Use the run's cancel action to stop the batch.
Worker disconnects and orchestrator restarts stop the job. Batches do not resume automatically after a restart.

## Read the Comparison Charts

Expand **Performance → All benchmark runs** to see runs, changed parameters, measurement times and throughput.
Open **Performance → Analysis → Compare parameter values**.
Select a **Reference run**, **Parameter** and **Metric**.
The chart shows one parameter at a time. Select the sequence limit, batch token limit, tensor parallelism, concurrent requests, prefix caching or N-gram decoding.
Prefix caching and N-gram decoding appear when the reference has matching runs with different values for that setting.
Other captured settings must match the reference.
The dashed line marks the reference measurement. Labels show recorded values and percentage changes.
For repeated runs, the box shows the middle 50% and the line marks the median.
A single run appears as a point.
If only one parameter value exists, then the view explains why it cannot show a parameter comparison.
**Individual runs** contains only the selected parameter's matching measurements.

The summary shows reference throughput, the best recorded median and the observed change.
These observations do not establish statistical significance.
A result must be successful and complete, with the required configuration metadata.
If a result is absent, check its completion state and recorded configuration.
Saved request workloads require the same workload identity and captured environment.

**All benchmark runs** lists changed parameters, measurement times and output throughput.
**Before** uses the production baseline from the same nightly round.
Expand **Inspect saved runs** for the saved benchmark and serving settings.

[![Parameter comparison with reference line](/img/roles/logos-admin-benchmark-comparison.png)](/img/roles/logos-admin-benchmark-comparison.png)

## Change Settings and Retry a Failed Model

**Use for next benchmark** copies a historical run's settings and opens **Benchmarks**.
It does not change the stored result.
Blank vLLM fields preserve the current worker values. Explicit `false` values remain overrides.

1. Open **View error details & configuration** for the failed run.
2. Correct the cause, such as an offline worker, insufficient GPU memory or incompatible settings.
3. Apply the required settings and start another run.

Logos applies the selected settings before another startup attempt.
This also applies when you explicitly submit the failed lane's current settings.
Measurement starts only after the worker reports the applied configuration and a ready lane.
There is no automatic retry.

**Changes to worker settings**

Applied vLLM settings remain active after completion, failure or cancellation.
Logos does not restore the previous settings automatically.
**Reset vLLM changes** clears draft overrides only. **Stop varying** removes a parameter from the batch.
Restore the intended worker settings explicitly when necessary.

## Verify on Dev

For deployment checks, use the [developer verification checklist](https://github.com/LogosOSS/Logos/blob/main/logos-orchestrator/docs/benchmark-configuration.md#dev-verification).

## Reload Worker GPU Limits

1. Open **Benchmarks → Customize → vLLM settings for the next run**.
2. Select **Reload GPU limits**.
3. If the GPU count stays unknown, wait for a worker status update.
4. Select **Reload GPU limits** again.

The button stays available after a failed request or an unknown GPU count.
Reload preserves your draft settings. Parameter warnings appear below the relevant fields.
Use **Reset vLLM changes** to discard draft overrides and keep the current worker configuration.

[![Desktop view of the GPU limits reload button](/img/roles/logos-admin-benchmark-worker-settings.png)](/img/roles/logos-admin-benchmark-worker-settings.png)

### Dark Mode

Use the theme button at the top right to change between light and dark mode.
The controls, charts and parameter hints use the selected theme.
