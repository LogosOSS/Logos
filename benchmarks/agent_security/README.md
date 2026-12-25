# Agent Core security inventory

The baseline is the Python Agent Core at `cfd5f149e`. Each arm starts a fresh PostgreSQL 17 instance and applies the four production security Liquibase changesets. A team-scoped intake key writes one synthetic VM inventory and authenticates the fleet summary. The other views use the fixture operator. The benchmark disables background polling, seeds no external feeds and runs in an isolated network namespace.

Four clients send 16 warm-up requests and 256 measured requests per route in each round. The API has one CPU and 768 MiB. The database and clients use CPU 10 and the API uses CPU 11. The comparison uses the median of three rounds per implementation in Python/Go, Go/Python, Python/Go order. The gate flags p95 or p99 increases exceeding both 10% and 1 ms, and throughput losses above 10%.

| Route | Python p95 / p99 | Go p95 / p99 | Python → Go requests/s |
| --- | ---: | ---: | ---: |
| `/security` | 2.54 / 3.10 ms | 1.63 / 2.61 ms | 1,781 → 3,680 |
| `/security/fleet` | 3.22 / 3.38 ms | 1.04 / 2.09 ms | 1,455 → 6,700 |
| `/security/fleet/summary` | 3.58 / 3.87 ms | 0.96 / 1.35 ms | 1,211 → 5,321 |

The first Go implementation issued separate queries per view. A single-snapshot implementation removed the overview regression, but the fleet p99 and summary p95 still crossed the gate. The final implementation keeps a prepared PostgreSQL statement for the two fleet views. Each call reads the current committed data. All three final scenarios passed. The fixture measures warm inventory reads with one host. The PostgreSQL contract test separately exercises findings, checkout-bound reports, operator actions, history, retention, team authorization and cursor recovery.

[Before](results/before/results.json) · [First comparison](results/initial/results.json) · [Single snapshot](results/single-snapshot/results.json) · [Final comparison](results/final/results.json) · [Final request samples](results/final/samples.json.gz)

From the repository root, build the candidate using the Agent Core Dockerfile and pass the base Python image used by the coding-agent worker.

```sh
docker build -t agent-security:go -f logos-agent/go/Dockerfile logos-agent/go
python3 benchmarks/agent_security/replay.py --baseline "$PYTHON_IMAGE" --candidate agent-security:go --out /tmp/agent-security-results
```

## Fleet exposure and standing facts

The extended workload uses the Python application from `dd5b07aa1`, which introduced host firewall, port and network inventories and scoped operator notes. Its Python dependency manifest and lock match the earlier reference image. Each run seeds 16 synthetic hosts and 17 notes. All requests validate their responses, including the resolved host scope. Four clients list the notes, update individual host notes and create and delete image-scoped notes. A single client submits strictly increasing inventory observations, checking that the normalized exposure data stays unchanged.

```sh
python3 benchmarks/agent_security/replay.py --standing-facts --baseline "$PYTHON_IMAGE" \
  --baseline-revision dd5b07aa1 --candidate agent-security:go --out /tmp/agent-security-notes
```
