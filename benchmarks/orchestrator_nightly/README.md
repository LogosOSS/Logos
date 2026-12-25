# Nightly operator API replay

The workload calls the same authenticated HTTP endpoints as the management service. Four independent clients read the maintenance window and store an immutable workload from a successful synthetic FULL inference. Each arm uses a fresh database and verifies a stale edit returns 409, reverts a successful edit, and checks that every repeated snapshot returns the same metadata and creates exactly one database row. No real GPU deployment is used.

The report's `settled` count includes 256 measured operations and 12 warm-ups. It counts operator requests. The single synthetic inference that provides the input is outside the timings.

Run `python3 benchmarks/orchestrator_nightly/measure.py --help` for the shared replay options. Supply the immutable worker fixture, original orchestrator image, disposable integration network and database container, and simulator executable. Use `--before` for the original-only reference, then supply the candidate orchestrator image and Go worker binary to run three alternating pairs. Each report includes immutable image and fixture hashes, raw nanosecond samples, CPU assignments and per-arm throughput and percentiles. The snapshot golden can be regenerated with `golden.py --source <reference>/logos-orchestrator/src --output logos-orchestrator/go/nightly/testdata/workload.json` using the reference service's Python environment.

The separate `lifecycle.py` run starts a continued nightly session on a simulated GPU worker. It holds the shared maintenance lease during setup and checks from another PostgreSQL session that the continuation is committed before releasing the lease. It records the activation delay separately from the time between the first recovery journal and the restored lane. Each successful arm must finish the baseline and trial jobs, use one trial, clear the recovery journal and record one completion event. For each job, the client verifies a finalized, ownerless inference receipt for both warmup and measurement, including positive prompt and completion tokens. A winning trial can trigger an additional confirmation job, which is reported separately. After timing stops, the restored lane must answer the original production request again.

## Comparing recovery times

Use the release comparison for the current PR head and current main. Check the two revisions in `results.json` before using the figures. Each arm contributes one lifecycle duration. The comparison reports their median. Three observations per version cannot estimate a tail percentile.

Check `non_comparable.journal_to_restored` before interpreting the duration. A baseline, trial and confirmation take more work than a baseline and trial alone. If any rounds ran different job sequences, the comparison flags the mismatch and keeps every timing gate active. Do not infer a speedup from those medians.

Use `samples.json.gz` to trace the decision. Each measurement records the job kind, replay tool, successful requests, p50 and p95 in milliseconds, selection eligibility and rejection reasons. The arm records whether the scheduler adopted a configuration. The fixture uses one request per measurement, so p50 and p95 reflect the same observation. A separate [scheduler test](../../logos-orchestrator/go/nightly/confirmation_test.go) controls the latencies to verify the decision, the final worker configuration and release of the GPU reservation.

Earlier [fixture results](results/) remain available for investigating the replay harness and worker restart behavior.
