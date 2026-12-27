# Batch Processing

Use batch processing when you send many requests and nobody waits for the
answers. Logos serves the OpenAI Batch API for this purpose. Logos runs a batch
in one of two places:

- **At the provider.** In `auto` mode, Logos prefers a permitted provider that can run all models in the file.
  The provider sets the batch rate for each model.
- **In Logos.** This applies in all other cases. A model on a worker node has no
  upstream Batch API. A cloud model can be missing from the batch offer of its
  provider. For example, Azure adds models to Batch long after Standard, so the
  newest models cannot be batched there for months. In this case, Logos schedules
  the requests of the file itself in the BACKGROUND tier, behind all other
  BACKGROUND traffic. The requests
  use the capacity that interactive traffic does not use. They finish as fast as
  that capacity allows.

Team privacy applies to new uploads and batches. Local and EU teams use the Logos-managed
batch path, where each request follows the team's provider restrictions. If a team tightens
its setting after submitting a provider-native batch, the team can still cancel that batch
and delete its files. Logos continues to record the provider's usage for the existing job.

Both places use the same API. A script uploads a file, polls, and starts the
next batch. The script does not need to know which place Logos used.

- [Supported routes](#supported-routes)
- [Batch lifecycle](#batch-lifecycle)
- [Execution at the provider or in Logos](#execution-at-the-provider-or-in-logos)
- [Permission, ownership and budget checks](#permission-ownership-and-budget-checks)
- [Billing](#billing)
- [Azure specifics](#azure-specifics)
- [Batches page](#batches-page)
- [Limits and unsupported features](#limits-and-unsupported-features)
- [Async job API](#async-job-api)

## Supported Routes

| Operation | Route |
| --- | --- |
| Upload a batch input file | `POST /v1/files` (`purpose=batch`) |
| List your files | `GET /v1/files` |
| Retrieve a file object | `GET /v1/files/{file_id}` |
| Download file content | `GET /v1/files/{file_id}/content` |
| Delete a file | `DELETE /v1/files/{file_id}` |
| Create a batch | `POST /v1/batches` |
| List your batches | `GET /v1/batches` |
| Retrieve a batch | `GET /v1/batches/{batch_id}` |
| Cancel a batch | `POST /v1/batches/{batch_id}/cancel` |

Logos also serves every route under the `/openai/`, `/jobs/v1/` and
`/jobs/openai/` mirrors. The `/v2/` (Cohere) surface has no batch routes.

Logos returns the objects and errors of the provider without change. The OpenAI
SDKs therefore work with Logos without modification.

## Batch Lifecycle

```python
from openai import OpenAI

client = OpenAI(base_url="https://logos.ase.cit.tum.de/v1", api_key=LOGOS_KEY)

# One JSON object per line. `model` is the Logos model name, exactly as in a
# normal request — Logos translates it to whatever the provider calls it.
batch_input = client.files.create(file=open("requests.jsonl", "rb"), purpose="batch")

batch = client.batches.create(
    input_file_id=batch_input.id,
    endpoint="/v1/chat/completions",
    completion_window="24h",
)

# Poll until terminal, then read the results.
batch = client.batches.retrieve(batch.id)
results = client.files.content(batch.output_file_id)
```

This is an example of a request line:

```json
{"custom_id": "q-1", "method": "POST", "url": "/v1/chat/completions",
 "body": {"model": "gpt-4.1", "messages": [{"role": "user", "content": "…"}]}}
```

This is an example of a polling script:

```python
import time

while batch.status not in ("completed", "failed", "expired", "cancelled"):
    time.sleep(120)
    batch = client.batches.retrieve(batch.id)
```

### Direct image generation

Use an image model directly if each request has its own prompt.
You need access to the image model only. The [submission role](#permission-ownership-and-budget-checks) still applies.

**If you need a discount, check the batch rate for your model before you upload the file.**
For example, check the [OpenAI image prices](https://developers.openai.com/api/docs/pricing?multimodal-image-pricing=batch).
Azure has [separate requirements](#azure-specifics).
Send `X-Logos-Batch-Execution: provider` with **both** the upload and the batch creation request to prevent execution in Logos.
If several providers support batches, then select the provider with `X-Logos-Provider` at upload.

1. Replace `example-image` with an image model that your key can use.
2. Write 1 JSON object per line. Give each line a unique `custom_id`.

   ```json
   {"custom_id":"coast-1","method":"POST","url":"/v1/images/generations","body":{"model":"example-image","prompt":"A lighthouse at sunset","size":"1024x1024","n":1}}
   ```

3. Upload the file to `POST /v1/files` with `purpose=batch`.
4. Send the file ID to `POST /v1/batches`.

   ```json
   {"input_file_id":"file-example","endpoint":"/v1/images/generations","completion_window":"24h"}
   ```

5. Check `logos_execution` on the batch. If Logos runs the batch, then the standard rate applies.
6. Poll `GET /v1/batches/{batch_id}`. Download the result from `GET /v1/files/{output_file_id}/content`.
7. Match each result to its `custom_id`. The output order can differ from the input order.
   For base64 output, decode `response.body.data[0].b64_json`.

An asynchronous job under `/jobs/` uses the ordinary request rate.

## Execution at the Provider or in Logos

Logos selects the initial destination when you upload the **input file**.
The file identifies the models that the batch needs.
Logos checks the permissions again when you create the batch.

1. A batch body has no `model`. Logos cannot select the provider in the way it
   does for an inference request. Logos uses the provider permissions of the key
   instead. If exactly one provider that the key can use serves a Batch API, then
   this provider is the candidate. If the key can use more than one such
   provider, then name one in the `X-Logos-Provider` header (name or id). Without
   the header, Logos refuses the request with `multiple_batch_providers`. Logos
   does not guess.
2. Logos uses the candidate only if it serves **every** model that the file
   names. A provider cannot run a request for a model that it does not host, and
   a batch is one job in one place.
3. If no provider can run the batch in `auto` mode and you did not select a provider, then Logos runs it.

Logos probes a provider to find out if it serves a Batch API. A flag that you
set by hand would become wrong with time. For example, a self-hosted
OpenAI-shaped inference endpoint answers `/chat/completions` and no other
route. Logos caches the result for `LOGOS_BATCH_CAPABILITY_TTL_HOURS` (default
24).

A provider that serves a Batch API does not necessarily batch a *given model*.
On Azure, each model needs its own Global-Batch deployment. A model that exists
only as a Standard deployment cannot be batched there, although the resource
serves the Batch API.

**Azure deployment checks.** The deployment list that Logos can read with the resource key does not show the deployment type.
During each sync, Logos checks new or changed deployments with a 1-line batch.
Logos requests cancellation after the check. It repeats the check after `LOGOS_AZURE_BATCH_PROBE_TTL_DAYS` (default 7 days).
Set `LOGOS_AZURE_BATCH_PROBE_ENABLED=false` to disable these checks.

The image check omits the prompt to prevent a charge for a test image.
If Azure still validates the file, then Logos checks the status once before it requests cancellation.
An incomplete check or a missing prompt error does not confirm batch support.
For a new model without confirmation, Logos runs the batch at the standard rate in `auto` mode.

On Azure, a batch goes to the provider **only** for a model with a confirmed
batch deployment. Logos never sends any other model to the Azure Batch API: in
`auto` mode it runs the batch itself, and with `X-Logos-Batch-Execution:
provider` it refuses the upload with `model_not_available_for_batch` before
anything reaches Azure. Azure also runs one model per batch, so a file that names
several models runs in Logos as well. The **Providers** page shows the result for
each connected model (see [Batch status of a model](#batch-status-of-a-model)).

If a provider rejects a model or endpoint for batches, then Logos records the refusal.
In `auto` mode, Logos can run the requests at the standard rate if the provider refuses the upload or batch creation.
If you select a provider or require provider execution on that request, then Logos returns the error.
The headers on the upload do not apply to the batch creation request.
If the provider reports a failure later, then Logos does not repeat the failed batch.
The refusal affects subsequent uploads for that model until the record expires after `LOGOS_BATCH_MODEL_ELIGIBILITY_TTL_DAYS` (default 90 days).

### Batch Status of a Model

On the **Providers** page, expand a provider. Each connected model shows one of
these labels:

| Label | Meaning |
| --- | --- |
| **Batch** | The provider's Batch API accepted a deployment of the model. The tooltip names the deployment that forwarded batches use. |
| **No batch** | The provider refused to batch the model. The tooltip shows the reason, for example the SKU of the deployment. Logos runs the model's batches itself. |
| **Batch unchecked** | No answer yet. On Azure, Logos runs the model's batches itself until a probe confirms a batch deployment. |
| **Batch in Logos** | A worker node. It has no Batch API, so Logos always runs these batches. |

The header `X-Logos-Batch-Execution` overrides the choice:

| Value | Effect |
| --- | --- |
| `auto` (default) | Forward when possible, run here otherwise. |
| `logos` | Run here even when a provider could have taken it. |
| `provider` | Require provider execution. If no provider supports batches, then Logos returns `501 batch_api_not_supported`. If the selected provider cannot batch the model, then Logos returns `400 model_not_available_for_batch`. |

The `logos_execution` field shows who runs the batch.
With `"logos"`, the standard rate applies. With `"provider"`, the rate depends on the provider and model.
This field does not confirm a discount. See [Billing](#billing) for the cost calculation.

**What a Logos-run batch does.** Logos schedules each request line through the
ordinary pipeline. The lines have no workflow step tag, so they are BACKGROUND
traffic, and they trail all other BACKGROUND requests. Logos runs `LOGOS_BATCH_LOCAL_CONCURRENCY`
(default 8) lines at the same time. Each line is an ordinary request. Logos
authorizes, routes, logs and meters it in the same way as a request from a
client. The batch therefore shows in the statistics and budgets request by
request while it runs.

`LOGOS_GATEWAY_ASYNC_TIMEOUT_MS` sets the time limit for each cloud request
attempt. The default is 30 minutes. The 24-hour completion window can end the
attempt earlier. If a request exceeds either limit, Logos records HTTP 504 for
that line in the output file.

Logos holds the input files and result files in the
database. The UI can serve them, and a redeploy does not delete them. Logos
publishes the progress while the batch runs, so `request_counts.completed`
changes during the run.
A cancel stops the batch before the next line. It does
not stop the line that is in progress. A restart can leave a batch in the
running state. The runner continues this batch in its next pass
(`LOGOS_BATCH_LOCAL_POLL_INTERVAL_S`, default 15 s). The same pass also starts a
batch that a client submitted while the process was down.

## Permission, Ownership and Budget Checks

Permission to use a provider does not give permission for everything that the
provider can do. Logos therefore does not pass requests through without checks:

- **Submission role.** To create a batch, use your active developer key as an
  App Admin or Logos Admin. Team application keys and service keys cannot
  create batches. This rule also applies to the API mirrors. It does not
  change the ownership checks for files or for existing batches.
- **Model permissions per request line.** Each line of the input file names its
  own model. Before Logos accepts the file, it checks every line against the
  model permissions of the key on the target provider. If a line names a model
  that the key cannot use, then the upload fails with `403 model_not_permitted`
  and the line number. A line can address only `/v1/chat/completions`,
  `/v1/responses`, `/v1/embeddings` and `/v1/images/generations`.
- **Ownership.** File ids and batch ids stay in use for hours after the call that
  created them. Every key that can use the provider shares one provider
  credential. Logos therefore records each id with its owner. The owner is the
  creating team. For a personal key without a team, the owner is the creating
  user and key. If a lifecycle call uses an id that another owner has, then
  Logos answers `404`, the same as for an id that never existed. Logos answers
  `GET /v1/batches` and `GET /v1/files` from its own record and does not forward
  them. The answer shows the objects of the team of the caller and no other
  objects. It also includes the batches that Logos ran itself, which no provider
  knows. The answer is one page, and `has_more` is always `false`. The paging
  cursors of the provider describe its own unfiltered list. They would mislead a
  client that walks the list of Logos.
- **Budget.** If the key or its team is already over its monthly budget, then
  Logos refuses the creation of a batch with `402`. This check uses only costs that Logos already settled.

  Provider batches do not reserve budget. A provider batch does not count against the budget until it finishes and Logos settles its costs.
  Thus, a key with little budget left can start many batches, each with up to 50,000 request lines.
  These batches can exceed the key or team budget. This is a known limit of the budget check.

  Logos-run batches count request by request, as described above.

Logos limits an upload to `LOGOS_MAX_BATCH_FILE_BYTES` (default 50 MiB) and to
`LOGOS_MAX_BATCH_REQUESTS` lines (default 50 000, the limit of the provider).
Logos accepts only `purpose="batch"`. Logos serves the Files API as the
transport of the Batch API. It is not a general-purpose object store.

## Billing

A **Logos-run** batch needs no special handling. Its lines are ordinary
requests, and Logos meters them while they run, at the ordinary rate. The
provider never saw a batch, so no batch rate applies. For a model on a worker
node, there is no cost to pay.

Logos meters a **forwarded** batch when it finishes. The batch reaches a
terminal state when the client polls it, or when the background reconciler finds
it (`LOGOS_BATCH_RECONCILE_INTERVAL_S`, default 300 s). Then Logos reads the
output file once. Logos books **one usage row for each result line**, with the
owning key, team, model and provider. The batch spend therefore shows in the
same budget, statistics and export surfaces as all other spend.

For each request, Logos keeps the `custom_id`, endpoint and model names until
settlement. For image requests, it also keeps the specified image dimensions.
These data exclude prompts and image content. If you delete the input file,
then Logos can still calculate the cost from the results.

These rows have `service_tier = 'batch'`. This makes the price lookup use the
batch rate of the provider. Logos imports this rate from the `*_batches` prices
of the model catalogue. If a model has no published batch rate, Logos uses
its standard rate when available.

For a Responses line that generates an image, Logos records the chat tokens from
`usage` and the image model tokens from `tool_usage.image_gen`. It applies the
catalog price of each model on the serving provider, then adds the two amounts.
If Logos cannot calculate the charge for a successful cloud batch line, it keeps
the reported usage and leaves the cost empty. A Logos Admin receives a
**No charge could be calculated** notification. A measured cost of zero stays zero.

Logos latches the settlement in the database. A batch is metered exactly once,
also when the poll of the client and the reconciler reach it at the same time.
If a settlement fails (for example, the output file is unreadable), then Logos
releases the latch and tries again.

Note: Logos books what the *result rows* report. The provider is the source of
truth for the invoice. These rows are the attribution of the invoice by Logos.

## Azure Specifics

Azure serves Batch at the resource level (`{resource}/openai/v1/batches`) and
not under a deployment. Logos therefore addresses Batch there. For inference,
Logos uses the deployment URLs. To use the dated data-plane format
(`{resource}/openai/batches?api-version=…`), set `LOGOS_AZURE_BATCH_API_VERSION`.
Note: the version `2024-02-01`, which some documents still name, does **not**
serve these routes.

Azure identifies models by *deployment*. On upload, Logos changes the `model`
field of each request line from the Logos model name to the id of the **batch
deployment** that the probe confirmed. This deployment is usually not the
Standard deployment that serves interactive requests. When Logos meters the
results, it changes the id back. Clients continue to use Logos model names.
Logos does not use a confirmed batch deployment for interactive requests when the
model has another deployment.

**Two operational prerequisites exist. Both are outside Logos:**

1. **A Global-Batch (or Data Zone Batch) deployment must exist** on the Azure
   resource for each model that you want to batch. Batch is a separate
   deployment type with its own quota. A Standard deployment of the same model
   cannot run batch jobs.
2. **Azure must offer the model for batch.** Check the [Global Batch and Data Zone Batch tables](https://learn.microsoft.com/en-us/azure/foundry/foundry-models/concepts/models-sold-directly-by-azure-region-availability#global-batch)
   for the model and region. Support for a model in the OpenAI Batch API does not guarantee support on Azure.

Run time: `completion_window` must be `"24h"`. This is a **service goal and not
a deadline**. Azure tries to finish in 24 hours, but it does not expire jobs that
take longer. These jobs continue until they complete or you cancel them. A
cancel bills the work that is already done. If the service cannot finish a job
in the window, then it reports the job as `expired`.

Sources: [Azure OpenAI global batch](https://learn.microsoft.com/en-us/azure/ai-foundry/openai/how-to/batch),
[model region availability](https://learn.microsoft.com/en-us/azure/foundry/foundry-models/concepts/models-sold-directly-by-azure-region-availability),
[pricing](https://azure.microsoft.com/pricing/details/cognitive-services/openai-service/).

## Batches Page

**Batches** under *Management* does the same three things without a script. Select
one of your API keys, upload a `.jsonl` file, and look at the list. A running
batch shows its progress. A finished batch offers its results as a download. You
can cancel a batch that is not finished. The page refreshes every 30 seconds
while a batch is in progress.

If you are using an agent to prepare the file, select **Copy the batch setup prompt**
under **Input file (.jsonl)**. Paste the prompt into your agent with your task and
non-secret inputs. It asks the agent to prepare and validate the file locally,
explain the cost assumptions, and leave uploading and starting the batch to
you. Do not paste API keys or other credentials. Verify the file and choose
the matching **Endpoint** before starting.

The **New batch** form reads model names and counts request lines in the input file.
For each model it multiplies that count by the average finalized cost of comparable
successful requests on the selected key, then adds the estimates. The sample covers
up to 20,000 recent requests in the last 30 days and requires at least three eligible
observations per model and execution mode. An estimate is unavailable if any model
has insufficient history; the form does not silently assume zero.

Provider batch uses settled costs from native batch results. Logos replay uses ordinary
request costs as a proxy. Automatic mode shows both scenarios separately because the
actual route is decided at submission. The estimate does not reserve budget, set a
spending cap, or change request bodies. Actual costs can be higher.

The page is an admin function. Only app admins and logos admins see the menu
item, and the endpoints behind it refuse all other users. Script use does not
change. A script uses the Batch API directly and not the page.

The page forwards to the same API. The webservice calls the Batch API of the
orchestrator with the key that you selected. The per-line permission check, the
ownership rule and the budget guard are therefore the same as for a script. The
browser never sees the value of the key. It names a key by id, and the webservice
refuses a key that is not yours.

## Limits and Unsupported Features

- **No cross-provider batches.** One batch runs in one place. If the models of a
  file are not all on one provider that has a Batch API, then Logos runs the
  file itself. Logos does not split it.
- **A Logos-run batch gets no discount.** No discount exists, because the
  requests are ordinary requests. The batch gives the API and the low-priority
  scheduling, but not a lower rate.
- **No rate-limit accounting.** A batch uses the separate enqueued-token quota of
  the provider. Logos does not model this quota. The provider refuses an
  oversized batch, and Logos passes this error through.
- **Image counts** include only the images that the provider delivers.
  If the result and the request both omit the image dimensions, then Logos
  cannot calculate the pixel count.
- **`purpose` values other than `batch`** are refused. You cannot use the Files
  API as general storage through Logos.

## Async Job API

Use the async job API for work that can wait but is not large. It frees the
client from the wait and does not need the machinery of the Batch API.
`POST /jobs/v1/chat/completions` returns `202` with a `Location` header pointing to the job on the same origin.
In Compose the JSON `status_url` uses the configured public origin. Set
`LOGOS_GATEWAY_PUBLIC_ORIGIN` when serving the API under a different hostname
or port. A standalone gateway without a public origin returns a relative URL.
`GET /jobs/{job_id}` polls for the result. These jobs run the ordinary pipeline.
Logos bills them at the **standard** per-token rate. The batch discount comes
from the batch endpoint of the provider, and only the routes above use it.
