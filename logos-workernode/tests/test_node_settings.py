"""Node-wide settings: reading, importing, applying."""

from __future__ import annotations

import logging

import pytest

from logos_worker_node import main as worker_main
from logos_worker_node.models import AppConfig, LogosConfig
from logos_worker_node.node_settings import (
    RESTART_KEYS,
    apply_node_settings,
    normalize_node_settings,
    settings_from_yaml,
    settings_from_yaml_file,
    usable,
)


def _cfg(enabled: bool = True) -> AppConfig:
    return AppConfig(logos=LogosConfig(enabled=enabled, logos_url="https://logos.example:8080", shared_key="secret"))


def test_logos_answer_keeps_the_known_settings_and_their_revision():
    body = {"revision": "4", "yaml_imported": 1, "settings": {"gpu_devices": "0", "colour": "red"}}

    assert normalize_node_settings(body) == {"revision": 4, "yaml_imported": True, "settings": {"gpu_devices": "0"}}


@pytest.mark.parametrize("body", [None, [], {"revision": 1}, {"settings": []}])
def test_an_unusable_answer_raises(body):
    with pytest.raises(RuntimeError, match="settings mapping"):
        normalize_node_settings(body)


def test_the_yaml_settings_are_taken_as_written(tmp_path):
    raw = {
        "engines": {"vllm": {"global_extra_args": ["--a=1", 2]}},
        "worker": {
            "gpu_devices": "0,1",
            "auto_reboot_on_stuck_gpu": False,
            "gpu_poll_interval": 7,
            "gpu_performance_score": 40,
            "port": 80,
        },
    }

    assert settings_from_yaml(raw) == {
        "global_extra_args": ["--a=1", "2"],
        "gpu_devices": "0,1",
        "auto_reboot_on_stuck_gpu": False,
        "gpu_poll_interval": 7,
        "gpu_performance_score": 40,
    }
    assert settings_from_yaml({}) == {}
    assert settings_from_yaml({"engines": "x", "worker": []}) == {}

    path = tmp_path / "config.yml"
    path.write_text("worker:\n  gpu_devices: none\n")
    assert settings_from_yaml_file(path) == {"gpu_devices": "none"}


@pytest.mark.parametrize(
    "key, value, ok",
    [
        ("global_extra_args", ["--a"], True),
        ("global_extra_args", ["--a", ""], False),
        ("global_extra_args", "--a", False),
        ("gpu_devices", "all", True),
        ("gpu_devices", "none", True),
        ("gpu_devices", "0,2", True),
        ("gpu_devices", "x", False),
        ("auto_reboot_on_stuck_gpu", True, True),
        ("auto_reboot_on_stuck_gpu", 1, False),
        ("prefetch_missing_models", False, True),
        ("prefetch_missing_models", "no", False),
        ("gpu_poll_interval", 5, True),
        ("gpu_poll_interval", 0, False),
        ("gpu_poll_interval", True, False),
        ("gpu_poll_interval", 301, False),
        ("gpu_performance_score", 40, True),
        ("gpu_performance_score", 10000, True),
        ("gpu_performance_score", 0, False),
        ("gpu_performance_score", 10001, False),
        ("gpu_performance_score", True, False),
        ("gpu_performance_score", "40", False),
        ("heartbeat_interval_seconds", 15, True),
        ("heartbeat_interval_seconds", 16, False),
        ("reconnect_backoff_seconds", 300, True),
        ("reconnect_backoff_seconds", 0, False),
        ("status_refresh_interval_seconds", 1, True),
        ("status_refresh_interval_seconds", 301, False),
        ("vllm_metrics_interval_seconds", 15, True),
        ("vllm_metrics_interval_seconds", True, False),
        ("disable_sleep_mode", True, True),
        ("disable_sleep_mode", "true", False),
        ("nccl_p2p_available", False, True),
        ("sharded_checkpoint_enabled", 1, False),
        ("sharded_checkpoint_convert_on_spawn", False, True),
        ("flashinfer_loglevel", 0, True),
        ("flashinfer_loglevel", 10, True),
        ("flashinfer_loglevel", 11, False),
        ("sharded_checkpoint_min_tensor_parallel_size", 1, False),
        ("sharded_checkpoint_min_tensor_parallel_size", 2, True),
        ("sharded_checkpoint_max_file_size_bytes", 5 * 1024**3, True),
        ("sharded_checkpoint_max_file_size_bytes", 0, False),
        ("nccl_debug", "", True),
        ("nccl_debug", " info ", True),
        ("nccl_debug", "LOUD", False),
        ("nccl_debug", 1, False),
        ("nccl_debug_subsys", "", True),
        ("nccl_debug_subsys", "init, coll", True),
        ("nccl_debug_subsys", "INIT,NOPE", False),
        ("nccl_debug_subsys", ["INIT"], False),
        ("allowed_media_domains", [], True),
        ("allowed_media_domains", ["Media.Example.com"], True),
        ("allowed_media_domains", ["https://x.example"], False),
        ("allowed_media_domains", ["*.example.com"], False),
        ("allowed_media_domains", "media.example.com", False),
        ("allowed_media_domains", [1], False),
        ("memory_fraction", 0.8, True),
        ("memory_fraction", 1, True),
        ("memory_fraction", 0, False),
        ("memory_fraction", 1.1, False),
        ("memory_fraction", True, False),
        ("memory_fraction", "0.8", False),
        ("use_paged_attention", False, True),
        ("use_paged_attention", 1, False),
        ("multimodal_mode", "auto", True),
        ("multimodal_mode", "multimodal-native", True),
        ("multimodal_mode", "", False),
        ("multimodal_mode", ["auto"], False),
        ("metrics_path", "/x", False),
        ("colour", "red", False),
    ],
)
def test_which_values_the_worker_can_use(key, value, ok):
    assert usable(key, value) is ok


def test_applying_changes_only_what_is_set_and_reports_it():
    cfg = _cfg()
    cfg.worker.gpu_devices = "all"

    changed = apply_node_settings(cfg, {"gpu_devices": "all", "global_extra_args": ["--x"], "gpu_poll_interval": 9}, 5)

    assert changed == ["global_extra_args", "gpu_poll_interval"]
    assert cfg.engines.vllm.global_extra_args == ["--x"]
    assert cfg.worker.gpu_poll_interval == 9
    assert cfg.worker.gpu_devices == "all"
    assert cfg.logos.node_settings_revision == 5


def test_the_performance_score_applies_at_once_and_returns_to_the_yaml_value():
    cfg = _cfg()
    cfg.worker.gpu_performance_score = 100

    changed = apply_node_settings(cfg, {"gpu_performance_score": 40}, 1)

    assert changed == ["gpu_performance_score"]
    assert cfg.worker.gpu_performance_score == 40
    assert "gpu_performance_score" not in RESTART_KEYS
    assert apply_node_settings(cfg, {}, 2) == ["gpu_performance_score"]
    assert cfg.worker.gpu_performance_score == 100


def test_the_prefetch_flag_applies_at_once_and_returns_to_the_yaml_value():
    cfg = _cfg()
    assert cfg.worker.prefetch_missing_models is True

    assert apply_node_settings(cfg, {"prefetch_missing_models": False}, 1) == ["prefetch_missing_models"]
    assert cfg.worker.prefetch_missing_models is False
    assert "prefetch_missing_models" not in RESTART_KEYS
    assert apply_node_settings(cfg, {}, 2) == ["prefetch_missing_models"]
    assert cfg.worker.prefetch_missing_models is True
    assert settings_from_yaml({"worker": {"prefetch_missing_models": False}}) == {"prefetch_missing_models": False}


def test_the_engine_settings_apply_normalized_and_return_to_the_yaml_values():
    cfg = _cfg()
    vllm = cfg.engines.vllm
    start = vllm.model_copy(deep=True)
    values = {
        "disable_sleep_mode": True,
        "nccl_p2p_available": True,
        "sharded_checkpoint_enabled": False,
        "sharded_checkpoint_convert_on_spawn": False,
        "flashinfer_loglevel": 5,
        "sharded_checkpoint_min_tensor_parallel_size": 4,
        "sharded_checkpoint_max_file_size_bytes": 1 << 30,
        "nccl_debug": " info ",
        "nccl_debug_subsys": "init, coll",
        "allowed_media_domains": ["Media.Example.com", "media.example.com"],
    }

    changed = apply_node_settings(cfg, values, 1)

    assert sorted(changed) == sorted(values)
    assert (vllm.nccl_debug, vllm.nccl_debug_subsys) == ("INFO", "INIT,COLL")
    assert vllm.allowed_media_domains == ["media.example.com"]
    assert vllm.disable_sleep_mode is True and vllm.sharded_checkpoint_min_tensor_parallel_size == 4
    assert RESTART_KEYS >= {"allowed_media_domains"} and "disable_sleep_mode" not in RESTART_KEYS

    apply_node_settings(cfg, {"nccl_debug": "LOUD", "flashinfer_loglevel": 11}, 2)
    assert vllm.flashinfer_loglevel == 5 and vllm.nccl_debug == "INFO"
    assert vllm.disable_sleep_mode is False

    apply_node_settings(cfg, {}, 3)
    assert vllm == start


def test_the_metal_settings_apply_to_the_metal_engine_and_return_to_unset():
    cfg = _cfg()
    metal = cfg.engines.metal
    assert (metal.memory_fraction, metal.use_paged_attention, metal.multimodal_mode) == (None, None, "")

    changed = apply_node_settings(
        cfg, {"memory_fraction": 0.8, "use_paged_attention": False, "multimodal_mode": "auto"}, 1
    )

    assert sorted(changed) == ["memory_fraction", "multimodal_mode", "use_paged_attention"]
    assert (metal.memory_fraction, metal.use_paged_attention, metal.multimodal_mode) == (0.8, False, "auto")
    assert not {"memory_fraction", "use_paged_attention", "multimodal_mode"} & RESTART_KEYS

    apply_node_settings(cfg, {}, 2)
    assert (metal.memory_fraction, metal.use_paged_attention, metal.multimodal_mode) == (None, None, "")
    raw = {"engines": {"metal": {"memory_fraction": 0.5, "vllm_binary": "/x", "env_overrides": {"A": "1"}}}}
    assert settings_from_yaml(raw) == {"memory_fraction": 0.5}


def test_the_yaml_reads_the_engine_settings_and_leaves_the_metrics_on_the_host():
    raw = {
        "engines": {
            "vllm": {"disable_sleep_mode": True, "nccl_debug": "WARN", "metrics_path": "/m", "flashinfer_logdest": "/x"}
        }
    }

    assert settings_from_yaml(raw) == {"disable_sleep_mode": True, "nccl_debug": "WARN"}


def test_the_logos_intervals_apply_to_the_logos_section_and_need_a_restart():
    cfg = _cfg()
    values = {
        "heartbeat_interval_seconds": 9,
        "reconnect_backoff_seconds": 4,
        "status_refresh_interval_seconds": 20,
        "vllm_metrics_interval_seconds": 25,
    }

    changed = apply_node_settings(cfg, values, 3)

    assert sorted(changed) == sorted(values)
    assert (cfg.logos.heartbeat_interval_seconds, cfg.logos.reconnect_backoff_seconds) == (9, 4)
    assert (cfg.logos.status_refresh_interval_seconds, cfg.logos.vllm_metrics_interval_seconds) == (20, 25)
    assert set(values) <= RESTART_KEYS
    assert sorted(apply_node_settings(cfg, {}, 4)) == sorted(values)
    assert cfg.logos.heartbeat_interval_seconds == 5
    assert cfg.logos.vllm_metrics_interval_seconds == 15


def test_the_yaml_reads_the_logos_intervals_from_the_logos_section():
    raw = {"logos": {"heartbeat_interval_seconds": 7, "vllm_metrics_interval_seconds": 20, "logos_url": "x"}}

    assert settings_from_yaml(raw) == {"heartbeat_interval_seconds": 7, "vllm_metrics_interval_seconds": 20}


def test_a_key_the_document_lacks_keeps_the_yaml_value():
    cfg = _cfg()
    cfg.worker.auto_reboot_on_stuck_gpu = False

    assert apply_node_settings(cfg, {}, 2) == []
    assert cfg.worker.auto_reboot_on_stuck_gpu is False


def test_a_key_removed_from_the_document_goes_back_to_the_yaml_value():
    cfg = _cfg()
    cfg.worker.gpu_devices = "0,1"
    cfg.engines.vllm.global_extra_args = ["--yaml"]

    assert apply_node_settings(cfg, {"gpu_devices": "none", "global_extra_args": ["--a"]}, 1) == [
        "global_extra_args",
        "gpu_devices",
    ]
    assert apply_node_settings(cfg, {"gpu_devices": "all"}, 2) == ["global_extra_args", "gpu_devices"]
    assert cfg.engines.vllm.global_extra_args == ["--yaml"]
    assert cfg.worker.gpu_devices == "all"

    assert apply_node_settings(cfg, {}, 3) == ["gpu_devices"]
    assert cfg.worker.gpu_devices == "0,1"
    assert apply_node_settings(cfg, {}, 4) == []


def test_the_first_value_logos_sets_is_the_one_that_comes_back():
    cfg = _cfg()
    cfg.worker.gpu_poll_interval = 11

    apply_node_settings(cfg, {"gpu_poll_interval": 5}, 1)
    apply_node_settings(cfg, {"gpu_poll_interval": 7}, 2)
    apply_node_settings(cfg, {}, 3)

    assert cfg.worker.gpu_poll_interval == 11


def test_a_value_the_worker_cannot_use_is_skipped_not_fatal(caplog):
    cfg = _cfg()

    changed = apply_node_settings(cfg, {"gpu_devices": "left", "gpu_poll_interval": 8}, 3)

    assert changed == ["gpu_poll_interval"]
    assert cfg.worker.gpu_devices == "all"
    assert "Ignoring gpu_devices" in caplog.text


class _SettingsBridge:
    """Logos side of the first start: empty until something is imported."""

    def __init__(self, stored=None, failures=0, old=False):
        self.stored = stored or {"revision": 0, "yaml_imported": False, "settings": {}}
        self.failures = failures
        self.old = old
        self.fetches = 0
        self.imported: list = []

    async def fetch_node_settings(self):
        self.fetches += 1
        if self.fetches <= self.failures:
            raise RuntimeError("Logos unreachable")
        return None if self.old else self.stored

    async def import_node_settings(self, settings):
        self.imported.append(settings)
        self.stored = {"revision": 1, "yaml_imported": True, "settings": settings}


@pytest.fixture
def _yaml(tmp_path, monkeypatch):
    path = tmp_path / "config.yml"
    path.write_text("worker:\n  gpu_devices: '0'\n  gpu_poll_interval: 11\n")
    monkeypatch.setenv("LOGOS_WORKER_NODE_CONFIG", str(path))


@pytest.mark.asyncio
async def test_the_first_start_imports_the_yaml_settings_and_reads_them_back(_yaml):
    bridge = _SettingsBridge()
    cfg = _cfg()

    await worker_main._load_central_node_settings(cfg, bridge)  # noqa: SLF001

    assert bridge.imported == [{"gpu_devices": "0", "gpu_poll_interval": 11}]
    assert bridge.fetches == 2
    assert cfg.worker.gpu_devices == "0"
    assert cfg.logos.node_settings_revision == 1


@pytest.mark.asyncio
async def test_stored_settings_win_and_are_not_imported_again(_yaml):
    bridge = _SettingsBridge({"revision": 6, "yaml_imported": True, "settings": {"gpu_devices": "1"}})
    cfg = _cfg()

    await worker_main._load_central_node_settings(cfg, bridge)  # noqa: SLF001

    assert bridge.imported == []
    assert cfg.worker.gpu_devices == "1"
    assert cfg.worker.gpu_poll_interval == 5
    assert cfg.logos.node_settings_revision == 6


@pytest.mark.asyncio
async def test_a_logos_without_settings_leaves_config_yml_in_force(_yaml, caplog):
    caplog.set_level(logging.INFO)
    cfg = _cfg()

    await worker_main._load_central_node_settings(cfg, _SettingsBridge(old=True))  # noqa: SLF001

    assert cfg.worker.gpu_devices == "all"
    assert "config.yml stays in force" in caplog.text


@pytest.mark.asyncio
async def test_the_worker_waits_for_logos_to_answer(_yaml, monkeypatch):
    async def _no_sleep(_seconds):
        return None

    monkeypatch.setattr(worker_main.asyncio, "sleep", _no_sleep)
    bridge = _SettingsBridge({"revision": 2, "yaml_imported": True, "settings": {}}, failures=2)

    await worker_main._load_central_node_settings(_cfg(), bridge)  # noqa: SLF001

    assert bridge.fetches == 3


@pytest.mark.asyncio
async def test_with_the_bridge_switched_off_nothing_is_fetched(_yaml):
    bridge = _SettingsBridge()

    await worker_main._load_central_node_settings(_cfg(enabled=False), bridge)  # noqa: SLF001

    assert bridge.fetches == 0
