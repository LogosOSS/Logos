# Local asynchronous inference

The reference runs the Python orchestrator at `cfd5f149ea230b58c5611e14ed18e03e98bdb9b6`. The client submits authorized requests to both `/jobs/v1/chat/completions` and `/jobs/openai/chat/completions`, polls the returned URL, checks the reply and counts finalized usage rows in PostgreSQL. All runs use the same Python GPU worker and deterministic local GPU simulator.

Each run starts with a fresh database cloned from the migrated inference fixture. Three warm-up jobs precede two measured blocks totaling 48 jobs at concurrency four. All 51 jobs must yield exactly four completion tokens, one settled ledger row per job and a consistent team and job ID. A different authenticated key must receive 403 when polling. Missing jobs must return 404. The client also checks that the original bearer is absent from the job history.

The release comparison alternates Python/Go, Go/Python, Python/Go. The latency gate fails a median p95 or p99 increase above both 10% and 1 ms. The throughput gate fails a drop greater than 10%. The reference-only run measured 55.0 jobs/s and 95.39 ms p95 from submission to confirmed result. [Reference report](results/before/results.json) · [Raw reference samples](results/before/samples.json.gz)

| Median across three runs | Python | Go |
| --- | ---: | ---: |
| Completed jobs/s | 50.50 | 53.90 |
| Submission p95 / p99 | 25.12 / 36.19 ms | 5.81 / 16.71 ms |
| Poll p95 / p99 | 13.32 / 29.47 ms | 1.30 / 1.78 ms |
| Submission to result p95 / p99 | 104.45 / 111.29 ms | 82.32 / 84.13 ms |

All 306 warm-up and measured jobs settled exactly once. No median regression gate fired. The per-run p99 is the slowest of 48 observations. One of the three Go runs had higher end-to-end tail latency than its paired Python run. [Release comparison](results/paired/results.json) · [Raw release samples](results/paired/samples.json.gz)

Use the preseeded database, images, isolated Docker network and lane simulator described in the [GPU replay setup](../gpu_worker/warm_inference/README.md).

```sh
python3 benchmarks/orchestrator_inference_jobs/compare.py --before \
  --network "$INTERNAL_NETWORK" --db-container "$DB_CONTAINER" \
  --worker-image "$REFERENCE_WORKER_IMAGE" --orchestrator-image "$REFERENCE_ORCHESTRATOR_IMAGE" \
  --aisim "$AISIM_BINARY" --output /tmp/inference-jobs-before
python3 benchmarks/orchestrator_inference_jobs/compare.py \
  --network "$INTERNAL_NETWORK" --db-container "$DB_CONTAINER" \
  --worker-image "$REFERENCE_WORKER_IMAGE" --orchestrator-image "$REFERENCE_ORCHESTRATOR_IMAGE" \
  --native-orchestrator "$GO_ORCHESTRATOR_IMAGE" --aisim "$AISIM_BINARY" \
  --output /tmp/inference-jobs-pairs
```

## Job ownership and recovery

The native job routes use the same local JSON operations as synchronous inference, including chat, completions, embeddings, Responses and Messages. Batch objects and files follow the gateway's existing Batch API. The measured workload covers local chat with an already loaded lane.

A submission that selects a cloud deployment delegates directly to the gateway with the live request credential. For local jobs, the existing `jobs` table retains the request, its owning API key and team. Workers claim pending rows atomically and confirm the key, team and current deployment grants before execution. Both a worker restart and several orchestrator instances can drain the same queue. An interrupted running job becomes failed after its 90-second lease expires and the next 20-second maintenance check. Running jobs are never resubmitted after losing their owner because inference may already have reached the worker. Historical jobs from Python and gateway remain readable by their original owner.
