import copy

import pytest

from logos.benchmarks import coding_quality as quality
from logos.benchmarks import optimization

PAGE = (
    "SELECT id FROM events WHERE tenant_id=:tenant AND project_id=:project AND "
    "(created_at, id) < (:time, :id) ORDER BY created_at DESC, id DESC LIMIT :limit"
)
PARTS = "SELECT part_number, byte_size, sha256 FROM upload_parts WHERE session_id=:session ORDER BY part_number"


def test_saved_workload_checks_only_exact_synthetic_task_prompts():
    snapshot = {
        "provenance": "synthetic",
        "requests": [
            {"source_log_id": source_id, "body": {"messages": [{"role": "user", "content": prompt}]}}
            for source_id, prompt in [(51, quality.PROMPTS[quality.CURSOR]), (52, quality.PROMPTS[quality.PARTS])]
        ],
    }
    assert quality.workload_checks(snapshot) == {"51": quality.CURSOR, "52": quality.PARTS}
    assert quality.workload_checks({**snapshot, "provenance": "production"}) == {}
    snapshot["requests"][-1]["body"]["messages"][-1]["content"] += " different task"
    assert quality.workload_checks(snapshot) == {"51": quality.CURSOR}


def test_sql_answers_are_scored_by_ordered_results_only():
    assert quality.check_answer(quality.CURSOR, PAGE)["cases"] == [True] * 3
    assert quality.check_answer(quality.PARTS, f"```sql\n{PARTS}\n```")["cases"] == [True] * 3
    wrong = PAGE.replace(" AND project_id=:project", "")
    assert quality.check_answer(quality.CURSOR, wrong)["cases"] == [True, False, True]
    assert quality.check_answer(quality.PARTS, PARTS.replace("ORDER BY part_number", "ORDER BY sha256"))["cases"] == [
        False,
        True,
        True,
    ]


@pytest.mark.parametrize(
    "answer",
    [
        None,
        "",
        "SELECT id FROM another_table",
        "DELETE FROM events",
        "SELECT 1; SELECT 2",
        "SELECT length(tenant_id) FROM events",
        "SELECT :other FROM events",
        "SELECT 1" + " " * 4096,
    ],
)
def test_ungradable_or_unsupported_queries_fail_each_case(answer):
    assert quality.check_answer(quality.CURSOR, answer) == {"task": quality.CURSOR, "cases": [False] * 3}


def measured(number, outcomes):
    checks = {"51": quality.CURSOR}
    return {
        "id": number,
        "sample_size": 1,
        "configuration": {
            "workload": {"id": "test", "coding_checks": checks},
            "nightly": {"selection_policy": optimization.SELECTION_POLICY, "series_key": "test", "baseline_id": 1},
        },
        "metrics": {
            "request_totals": {"total": 1, "successful": 1, "errored": 0, "incomplete": 0},
            "request_latency_ms": {"successful": {"percentiles": {"p50": 700 - number, "p95": 900}}},
            "replay_samples": [
                {
                    "source_log_id": 51,
                    "output_tokens": 15,
                    "finish_reason": "stop",
                    "coding_check": {"task": quality.CURSOR, "cases": outcomes},
                }
            ],
        },
    }


def test_adoption_compares_individual_cases_even_when_the_aggregate_score_does_not_change():
    baseline = measured(1, [True, False, True])
    candidate = measured(2, [False, True, True])
    assert optimization.eligible(baseline, baseline)
    assert optimization.eligibility_issues(candidate, baseline) == [
        "1 previously passing functional coding test case failed"
    ]
    candidate["metrics"]["replay_samples"][0]["coding_check"]["cases"][0] = True
    assert optimization.eligible(candidate, baseline)


def test_missing_changed_or_incomplete_coding_evidence_is_never_counted_as_passing():
    old = measured(1, [True] * 3)
    del old["configuration"]["workload"]["coding_checks"]
    del old["metrics"]["replay_samples"][0]["coding_check"]
    assert optimization.eligible(old, old)
    trial = measured(2, [True] * 3)
    assert not optimization.eligible(trial, old)
    missing = measured(1, [True] * 3)
    del missing["metrics"]["replay_samples"][0]["coding_check"]
    assert not optimization.eligible(missing, missing)
    for record in [
        None,
        {"task": quality.PARTS, "cases": [True] * 3},
        {"task": quality.CURSOR, "cases": [1, 0, 1]},
        {"task": quality.CURSOR, "cases": [True]},
    ]:
        invalid = copy.deepcopy(trial)
        invalid["metrics"]["replay_samples"][0]["coding_check"] = record
        assert not optimization.eligible(invalid, measured(1, [True] * 3))
