import json
import logging

import pytest

from logos_worker_node.host_resident_tables import (
    HOST_TABLE_ARCHITECTURES,
    LearnedHostTables,
    detect_weight_drift,
    host_table_candidates,
)

GIB = 1024**3
MIB = 1024**2
_TABLE = "model.layers.{}.ple.ple_embedding.ngram_embedding.shard_0.weight"
_WEIGHT_MAP = {
    _TABLE.format(1): "t1.safetensors",
    _TABLE.format(2): "t2.safetensors",
    **{f"model.layers.{i}.mlp.up_proj.weight": "g1.safetensors" for i in range(40)},
    # lm_head fills a whole shard but always lives in VRAM.
    "lm_head.weight": "head.safetensors",
    # A mixed shard: the table name next to GPU tensors.
    _TABLE.format(3): "mixed.safetensors",
    "model.layers.3.mlp.down_proj.weight": "mixed.safetensors",
}
_SIZES = {
    "t1.safetensors": 20 * GIB,
    "t2.safetensors": 18 * GIB,
    "g1.safetensors": 40 * GIB,
    "head.safetensors": 5 * GIB,
    "mixed.safetensors": 30 * GIB,
}


def test_candidates_name_the_tensor_group_that_fills_whole_shards():
    # The mixed shard is not counted: only whole shards are certain.
    found = host_table_candidates({"weight_map": _WEIGHT_MAP}, _SIZES, 113 * GIB)

    assert found == [{"fragment": ".ngram_embedding.", "bytes": 38 * GIB}]


def test_candidates_skip_gpu_resident_tensors_tiny_groups_and_whole_checkpoints():
    only_head = {"weight_map": {"lm_head.weight": "head.safetensors"}}
    assert host_table_candidates(only_head, _SIZES, None) == []
    gpu = {f"layers.{i}.mlp.weight": "g.safetensors" for i in range(20)}
    small = {"weight_map": {**gpu, "a.table.weight": "s.safetensors"}}
    assert host_table_candidates(small, {"s.safetensors": 100, "g.safetensors": 5 * GIB}, None) == []
    big = {"weight_map": {**gpu, "a.table.weight": "s.safetensors"}}
    assert host_table_candidates(big, {"s.safetensors": 95 * GIB, "g.safetensors": 5 * GIB}, 100 * GIB) == []


def test_candidates_need_an_index_and_known_sizes():
    assert host_table_candidates(None, _SIZES, None) == []
    assert host_table_candidates({"weight_map": _WEIGHT_MAP}, {}, None) == []


def _drift(estimated, measured, candidates):
    return detect_weight_drift("org/m", ["AForCausalLM"], estimated, measured, candidates)


def test_drift_names_the_candidate_that_matches_the_excess():
    drift = _drift(108_382, 70_000, [{"fragment": ".ple_embedding.", "bytes": 38 * GIB}])

    assert drift is not None
    assert drift.explained_by == {"fragment": ".ple_embedding.", "bytes": 38 * GIB}
    assert ".ple_embedding." in drift.message and "AForCausalLM" in drift.message


def test_drift_without_a_matching_candidate_says_what_was_found():
    other = _drift(108_382, 70_000, [{"fragment": ".x.", "bytes": 5 * GIB}])
    none = _drift(108_382, 70_000, None)

    assert other is not None and other.explained_by is None and ".x." in other.message
    assert none is not None and none.explained_by is None and "No tensor group" in none.message


@pytest.mark.parametrize(
    ("estimated", "measured"),
    [(70_000, 79_000), (80_000, 79_000), (6_000, 3_000), (108_000, 0), (0, 5_000)],
)
def test_drift_stays_quiet_for_estimates_that_match_or_are_small(estimated, measured):
    assert _drift(estimated, measured, None) is None


def test_learned_rule_survives_a_restart_and_follows_the_vllm_version(tmp_path):
    learned = LearnedHostTables(tmp_path, lambda: "0.33.0")
    assert learned.learn(["AForCausalLM", "B"], ".t.") is True
    assert learned.learn(["AForCausalLM"], ".t.") is False

    assert LearnedHostTables(tmp_path, lambda: "0.33.0").fragments_for(["B", "AForCausalLM"]) == [".t."]
    assert LearnedHostTables(tmp_path, lambda: "0.34.0").fragments_for(["B"]) == []
    assert LearnedHostTables(tmp_path, lambda: "").fragments_for(["B"]) == []


def test_learned_rule_never_replaces_a_shipped_one(tmp_path):
    learned = LearnedHostTables(tmp_path, lambda: "1")
    shipped = next(iter(HOST_TABLE_ARCHITECTURES))

    assert learned.learn([shipped], ".t.") is False
    assert learned.fragments_for([shipped]) == []


@pytest.mark.parametrize("content", ["not json", "{}", '{"rules": {"A": {"fragment": ".t."}}}', '{"rules": []}'])
def test_unreadable_learned_file_leaves_no_rules_and_is_replaced_on_learning(tmp_path, content, caplog):
    (tmp_path / "learned_host_tables.json").write_text(content)
    learned = LearnedHostTables(tmp_path, lambda: "1")

    with caplog.at_level(logging.WARNING):
        assert learned.fragments_for(["A"]) == []
    assert learned.learn(["A"], ".t.") is True
    assert json.loads((tmp_path / "learned_host_tables.json").read_text())["rules"]["A"]["fragment"] == ".t."


def test_learning_without_a_state_directory_stays_in_memory():
    learned = LearnedHostTables(None, lambda: "1")

    assert learned.learn(["A"], ".t.") is True
    assert learned.fragments_for(["A"]) == [".t."]
