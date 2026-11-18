# Priority Queue Subsystem

## Overview

The Priority Queue subsystem provides multi-level priority queue management for request scheduling. It maintains separate queues for each priority level (LOW, NORMAL, HIGH) per model.

**Design Philosophy:** The queue is a **pure data structure** - it provides queue operations but does NOT implement scheduling policy or automatic escalation. Schedulers control when and how tasks are escalated.

### Key Features

- **Three Priority Levels**: LOW=1, NORMAL=5, HIGH=10
- **Thread-Safe**: All operations protected with RLock for concurrent access
- **Per-Model Queues**: Independent queues for each model
- **Escalation Support**: Methods to move tasks between priority levels exist on the queue, but no scheduler calls them, so entries never change tier while queued
- **Metadata Tracking**: Enqueue time, escalation count, wait time

### Ordering

Inside the queue, entries are ordered by:

1. **Bucket** — the `Priority` level the entry's `raw_priority` maps to
   (`Priority.from_int`: 10→HIGH, 1→LOW, everything else→NORMAL). A HIGH
   entry always dequeues before any NORMAL entry, regardless of the values
   below.
2. **Raw priority** — the full-precision integer the request resolved to on
   the 1..10 scale: the value of its SLO tier (`request_slo.SloTier`).
3. **Caller rank** — `request_slo.environment_rank`: production key (7),
   test key (6), logos admin (5), app admin (4), app developer (3), service
   or unknown (1). The key's environment type decides: `production` and
   `test` rank 7 and 6 whatever their owner's role is; `development`, `other`
   and every key of another kind rank by the owner's role. Only a key
   without a type falls back to its free-text environment (`production`/`prod`,
   `test`/`testing`). Local
   batch lines carry rank -1 (`request_slo.BATCH_ENVIRONMENT_RANK`), so they
   trail all of them.
4. **Team priority** — the team's application ranking set by a Logos admin
   (higher first; unset counts as Normal, 5). It orders teams inside one tier
   and caller rank, so a production key of a low-ranked team still beats a
   test key of a high-ranked team.
5. **FIFO** — enqueue time breaks remaining ties.

`enqueue` takes `raw_priority` (defaults to the bucket's level) and
`environment_rank` (default 0) and `team_priority` (default 5, Normal). `move_priority` keeps the entry's caller rank and
team priority across the escalated bucket. Note that log/monitoring consumers report the *bucket*
name (low/normal/high), so entries are logged by tier bucket.

### Queue Metrics Logging

Queue depths and request priorities are **logged to the database** by the pipeline (not by the queue itself):
- `pipeline.py` records queue metrics at enqueue and schedule events via the monitoring module
- Data is written to `log_entry`
- This enables analysis of queueing behavior and scheduler performance

## Core Components

### Priority (Enum)
Three priority levels: `Priority.LOW` (1), `Priority.NORMAL` (5), `Priority.HIGH` (10)

### QueueEntry (Data Class)
Metadata wrapper for queued tasks with tracking of enqueue time, escalation
count, wait time, the entry's `raw_priority` (full-precision queue value) and
`environment_rank` (environment tiebreak rank).

### QueueStatePerPriority (Data Class)
Queue depth breakdown: `low`, `normal`, `high` counts plus `total` property.

### PriorityQueueManager (Main Class)
Thread-safe queue manager providing:

```python
# Core Operations
entry_id = queue_mgr.enqueue(task, model_id, priority,
                             raw_priority=5, environment_rank=0)
task = queue_mgr.dequeue(model_id)  # Highest priority
task, entry = queue_mgr.dequeue_with_entry(model_id)

# Escalation
queue_mgr.move_priority(entry_id, new_priority)
entries = queue_mgr.get_entries_for_priority(model_id, priority)

# State Queries
state = queue_mgr.get_state(model_id)  # QueueStatePerPriority
total = queue_mgr.get_total_depth_by_deployment(model_id)
is_empty = queue_mgr.is_empty()
```

## Usage Example

```python
from logos.queue import PriorityQueueManager, Priority

queue_mgr = PriorityQueueManager()

# Enqueue with different priorities
queue_mgr.enqueue(task1, model_id=1, priority=Priority.LOW)
queue_mgr.enqueue(task2, model_id=1, priority=Priority.NORMAL)
queue_mgr.enqueue(task3, model_id=1, priority=Priority.HIGH)

# Dequeue returns highest priority first
task = queue_mgr.dequeue(model_id=1)  # Returns task3 (HIGH)

# Escalation (scheduler's responsibility)
low_entries = queue_mgr.get_entries_for_priority(model_id=1, Priority.LOW)
for entry in low_entries:
    if entry.wait_time_seconds > 300:  # 5 minutes
        queue_mgr.move_priority(entry.entry_id, Priority.NORMAL)

# Monitor queue state
state = queue_mgr.get_state(model_id=1)
print(f"Queue: {state.low}/{state.normal}/{state.high} (total={state.total})")
```

## Integration

**Schedulers** (`../pipeline/`): Use queue manager for request queuing
**SDI Facades** (`../sdi/`): Query queue state for availability decisions
**Pipeline** (`../pipeline/pipeline.py`): Logs queue depths to database for analysis
