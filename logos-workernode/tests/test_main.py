from __future__ import annotations

import asyncio
from datetime import datetime, timezone
from os import environ
from pathlib import Path
from types import SimpleNamespace
from unittest.mock import AsyncMock, MagicMock, patch

import pytest
from fastapi import FastAPI

import logos_worker_node.main as worker_main
from logos_worker_node import config as worker_config
from logos_worker_node import metal, profile_fingerprint
from logos_worker_node.models import AppConfig, DeviceSummary, LaneConfig, LogosConfig, VllmConfig, WorkerConfig


class _FakeGpuCollector:
    def __init__(self, poll_interval: int) -> None:  # noqa: ARG002
        self.available = False
        self.device_count = 0
        self.per_gpu_vram_mb = 0.0
        self.stopped = False

    async def start(self) -> None:
        return None

    async def stop(self) -> None:
        self.stopped = True

    async def force_poll(self) -> None:
        return None

    async def get_snapshot(self) -> DeviceSummary:
        return DeviceSummary(
            timestamp=datetime.now(timezone.utc),
            mode="none",
            nvidia_smi_available=False,
        )


def test_estimate_model_download_bytes_sums_the_downloaded_hf_files(monkeypatch) -> None:
    monkeypatch.delenv("HF_TOKEN", raising=False)
    fake_api = MagicMock()
    fake_api.model_info.return_value = SimpleNamespace(
        siblings=[
            SimpleNamespace(rfilename="model.safetensors", size=7),
            SimpleNamespace(rfilename="config.json", size=5),
            SimpleNamespace(rfilename="original/consolidated.00.pth", size=1000),
        ]
    )
    with patch("huggingface_hub.HfApi", return_value=fake_api):
        size_bytes = worker_main._estimate_model_download_bytes("org/model")

    assert size_bytes == 12
    fake_api.model_info.assert_called_once_with(
        "org/model",
        token=None,
        files_metadata=True,
        timeout=15.0,
    )


@pytest.mark.asyncio
async def test_prefetch_selection_only_includes_models_that_fit_with_disk_reserve(tmp_path, monkeypatch) -> None:
    gib = 1024**3
    monkeypatch.setattr(
        worker_main.shutil,
        "disk_usage",
        lambda path: SimpleNamespace(total=100 * gib, used=50 * gib, free=50 * gib),
    )
    sizes = {
        "fits-first": 30 * gib,
        "too-large": 20 * gib,
        "fits-later": 15 * gib,
        "unknown": None,
    }
    monkeypatch.setattr(worker_main, "_estimate_model_download_bytes", lambda model: sizes[model])

    selected = await worker_main._models_that_fit_disk(
        ["fits-first", "too-large", "fits-later", "unknown"],
        str(tmp_path),
    )

    assert selected == ["fits-first", "fits-later"]


@pytest.mark.asyncio
async def test_prefetch_selection_fails_closed_when_disk_space_is_unavailable(tmp_path, monkeypatch) -> None:
    monkeypatch.setattr(worker_main.shutil, "disk_usage", MagicMock(side_effect=OSError("disk unavailable")))
    estimate_size = MagicMock(return_value=1)
    monkeypatch.setattr(worker_main, "_estimate_model_download_bytes", estimate_size)

    selected = await worker_main._models_that_fit_disk(["org/model"], str(tmp_path))

    assert selected == []
    estimate_size.assert_not_called()


@pytest.mark.asyncio
async def test_prefetch_selection_skips_when_the_cache_path_cannot_be_resolved(tmp_path, monkeypatch) -> None:
    real_exists = Path.exists

    def broken_exists(self, *args, **kwargs):
        if self.is_relative_to(tmp_path):
            raise OSError(5, "Input/output error")
        return real_exists(self, *args, **kwargs)

    monkeypatch.setattr(Path, "exists", broken_exists)
    estimate_size = MagicMock(return_value=1)
    monkeypatch.setattr(worker_main, "_estimate_model_download_bytes", estimate_size)

    selected = await worker_main._models_that_fit_disk(["org/model"], str(tmp_path / ".hf_cache"))

    assert selected == []
    estimate_size.assert_not_called()


@pytest.mark.asyncio
async def test_prefetch_rechecks_the_disk_before_each_later_download(tmp_path, monkeypatch) -> None:
    # All fit at selection; by the time "second" is due the disk has filled up.
    fit = AsyncMock(side_effect=[["first", "second", "third"], [], ["third"]])
    monkeypatch.setattr(worker_main, "_models_that_fit_disk", fit)
    download = MagicMock()
    monkeypatch.setattr(worker_main, "_download_one_model", download)

    await worker_main._prefetch_missing_models(["first", "second", "third"], str(tmp_path))

    assert [call.args[0] for call in download.call_args_list] == ["first", "third"]
    assert [call.args[0] for call in fit.call_args_list] == [["first", "second", "third"], ["second"], ["third"]]


def _prepare_app(missing: list[str], prefetch: bool):
    lane_manager = MagicMock()
    lane_manager.validate_capabilities.return_value = missing
    cfg = AppConfig()
    cfg.worker.prefetch_missing_models = prefetch
    state = MagicMock(config=cfg, lane_manager=lane_manager, hf_home="/hf", cache_root="/cache")
    return MagicMock(state=state), lane_manager


@pytest.mark.asyncio
async def test_models_added_while_running_get_their_missing_weights_downloaded(monkeypatch) -> None:
    app, lane_manager = _prepare_app(["org/new"], prefetch=True)
    started = MagicMock()
    monkeypatch.setattr(worker_main, "_run_in_background", started)
    monkeypatch.setattr(worker_main, "_prefetch_missing_models", MagicMock(return_value="prefetch"))

    worker_main._prepare_added_models(app, ["org/new"])  # noqa: SLF001

    lane_manager.validate_capabilities.assert_called_once_with(["org/new"], "/hf", "/cache")
    worker_main._prefetch_missing_models.assert_called_once_with(["org/new"], "/hf")  # noqa: SLF001
    started.assert_called_once_with("prefetch")


@pytest.mark.asyncio
@pytest.mark.parametrize("missing,prefetch", [([], True), (["org/new"], False)])
async def test_added_models_are_not_downloaded_when_present_or_prefetch_is_off(monkeypatch, missing, prefetch) -> None:
    app, _ = _prepare_app(missing, prefetch)
    started = MagicMock()
    monkeypatch.setattr(worker_main, "_run_in_background", started)

    worker_main._prepare_added_models(app, ["org/new"])  # noqa: SLF001

    started.assert_not_called()


@pytest.mark.asyncio
async def test_prefetch_downloads_only_models_selected_by_disk_budget(tmp_path, monkeypatch) -> None:
    monkeypatch.setattr(worker_main, "_models_that_fit_disk", AsyncMock(return_value=["fits"]))
    download = MagicMock()
    monkeypatch.setattr(worker_main, "_download_one_model", download)

    await worker_main._prefetch_missing_models(["fits", "does-not-fit"], str(tmp_path))

    download.assert_called_once_with("fits", str(tmp_path))


@pytest.mark.asyncio
@pytest.mark.parametrize("platform,watchdog_expected", [("darwin", False), ("linux", True)])
async def test_lifespan_fails_startup_when_vllm_configured_without_nvidia_smi(
    tmp_path,
    monkeypatch,
    platform,
    watchdog_expected,
) -> None:
    cfg = AppConfig(
        lanes=[
            LaneConfig(
                lane_id="qwen-vllm",
                model="Qwen/Qwen3-8B",
                vllm=True,
                vllm_config=VllmConfig(),
            )
        ]
    )

    mock_cache = MagicMock()
    mock_cache.enabled = False

    # Selecting CUDA on a Mac may exercise CUDA startup checks, but only Linux
    # workers can start the watchdog that reboots the host on a GPU failure.
    monkeypatch.setenv("LOGOS_WORKER_BACKEND", "cuda")
    monkeypatch.setattr(metal, "sys", SimpleNamespace(platform=platform))
    monkeypatch.setattr(worker_main, "load_config", lambda: cfg)
    monkeypatch.setattr(worker_main, "get_state_dir", lambda: tmp_path)
    monkeypatch.setattr(worker_main, "GpuMetricsCollector", _FakeGpuCollector)
    watchdog = MagicMock(start=AsyncMock(), stop=AsyncMock())
    watchdog_class = MagicMock(return_value=watchdog)
    monkeypatch.setattr(worker_main, "GpuWatchdog", watchdog_class)

    app = FastAPI()
    with (
        patch.object(profile_fingerprint, "cached_vllm_version", return_value=""),
        patch("logos_worker_node.main.create_model_cache", return_value=mock_cache),
        patch.dict("sys.modules", {"logos_worker_node.flashinfer_warmup": MagicMock()}),
    ):
        context = worker_main.lifespan(app)

        with pytest.raises(RuntimeError, match="nvidia-smi"):
            await context.__aenter__()

    if watchdog_expected:
        watchdog_class.assert_called_once_with(state_dir=tmp_path)
        watchdog.start.assert_awaited_once()
    else:
        watchdog_class.assert_not_called()


@pytest.mark.asyncio
async def test_lifespan_bootstraps_central_hf_token_before_startup_model_operations(
    tmp_path,
    monkeypatch,
) -> None:
    cfg = AppConfig(
        logos=LogosConfig(
            enabled=True,
            logos_url="https://logos.example:8080",
            shared_key="secret",
        ),
        lanes=[
            LaneConfig(
                lane_id="qwen-vllm",
                model="Qwen/Qwen3-8B",
                vllm=True,
                vllm_config=VllmConfig(),
            )
        ],
    )

    mock_cache = MagicMock()
    mock_cache.enabled = False

    monkeypatch.delenv("HF_TOKEN", raising=False)
    monkeypatch.setenv("LOGOS_WORKER_BACKEND", "cuda")
    monkeypatch.setattr(worker_main, "load_config", lambda: cfg)
    monkeypatch.setattr(worker_main, "get_state_dir", lambda: tmp_path)
    monkeypatch.setattr(worker_main, "GpuMetricsCollector", _FakeGpuCollector)

    class _Resp:
        status_code = 200
        content = b"{}"

        @staticmethod
        def json():
            return {
                "ws_url": "wss://logos.example/ws",
                "hf_token": "central-token",
                "profiles": {},
                "revision": 0,
                "yaml_imported": True,
                "entries": [],
                "settings": {},
            }

    class _HttpClient:
        async def __aenter__(self):
            return self

        async def __aexit__(self, exc_type, exc, tb):  # noqa: ARG002
            return None

        async def post(self, url: str, json=None):  # noqa: ARG002
            return _Resp()

    app = FastAPI()
    with (
        patch.object(profile_fingerprint, "cached_vllm_version", return_value=""),
        patch("logos_worker_node.main.create_model_cache", return_value=mock_cache),
        patch.dict("sys.modules", {"logos_worker_node.flashinfer_warmup": MagicMock()}),
        patch(
            "logos_worker_node.logos_bridge.httpx.AsyncClient",
            lambda timeout=15.0: _HttpClient(),
        ),
    ):
        context = worker_main.lifespan(app)

        with pytest.raises(RuntimeError, match="nvidia-smi"):
            await context.__aenter__()

    assert environ["HF_TOKEN"] == "central-token"


class TestResolveWorkerCacheRoot:
    """The cache root must resolve exactly as the lane processes do.

    On a Mac the inherited fallback (worker models path) does not exist and
    is not creatable, so the Metal handle overrides the resolver. Startup
    validation and the prefetch must use that same override, otherwise they
    check and download a directory the lanes never read.
    """

    @staticmethod
    def _cfg(models_path: str):
        return SimpleNamespace(worker=WorkerConfig(models_path=models_path))

    def test_metal_backend_uses_the_macos_fallback(self, monkeypatch, tmp_path) -> None:
        monkeypatch.setattr(worker_main, "is_metal_backend", lambda: True)
        monkeypatch.delenv("LOGOS_WORKER_CACHE_ROOT", raising=False)
        root = worker_main._resolve_worker_cache_root(self._cfg(str(tmp_path / "nonexistent-models")))
        assert root == str(Path.home() / "Library" / "Caches" / "logos-workernode")

    def test_metal_backend_keeps_a_writable_models_path(self, monkeypatch, tmp_path) -> None:
        monkeypatch.setattr(worker_main, "is_metal_backend", lambda: True)
        monkeypatch.delenv("LOGOS_WORKER_CACHE_ROOT", raising=False)
        root = worker_main._resolve_worker_cache_root(self._cfg(str(tmp_path)))
        assert root == str(tmp_path)

    def test_env_override_wins_on_every_backend(self, monkeypatch, tmp_path) -> None:
        monkeypatch.setattr(worker_main, "is_metal_backend", lambda: True)
        monkeypatch.setenv("LOGOS_WORKER_CACHE_ROOT", str(tmp_path / "custom"))
        root = worker_main._resolve_worker_cache_root(self._cfg("/nonexistent-ollama"))
        assert root == str(tmp_path / "custom")

    def test_non_metal_keeps_the_inherited_resolver(self, monkeypatch) -> None:
        monkeypatch.setattr(worker_main, "is_metal_backend", lambda: False)
        monkeypatch.delenv("LOGOS_WORKER_CACHE_ROOT", raising=False)
        root = worker_main._resolve_worker_cache_root(self._cfg("/usr/share/logos/models"))
        assert root == "/usr/share/logos/models"


class TestPropagateCachePathToEnv:
    """worker.cache_path is lifted into LOGOS_WORKER_CACHE_ROOT as an
    absolute path.

    The example config ships ``~/logos-workernode-mlx/cache``; the lanes
    expand the same root themselves (vllm_process), so validation and the
    prefetch — which read the lifted env var — must address the identical
    directory. A literal ``~`` would make every model look missing and
    prefetch into a stray ``~`` directory the lanes never read.
    """

    def test_tilde_is_expanded_on_lift(self, monkeypatch) -> None:
        # Pre-seed with the empty string (which the lift treats as unset) so
        # the teardown reliably restores the variable to absent — delenv of an
        # already-absent variable registers no undo, and the lift's write
        # would leak into later tests.
        monkeypatch.setenv("LOGOS_WORKER_CACHE_ROOT", "")
        cfg = SimpleNamespace(worker=SimpleNamespace(cache_path="~/logos-workernode-mlx/cache"))
        worker_config._propagate_cache_path_to_env(cfg)
        assert environ["LOGOS_WORKER_CACHE_ROOT"] == str(Path.home() / "logos-workernode-mlx" / "cache")

    def test_explicit_env_var_still_wins(self, monkeypatch, tmp_path) -> None:
        monkeypatch.setenv("LOGOS_WORKER_CACHE_ROOT", str(tmp_path / "custom"))
        cfg = SimpleNamespace(worker=SimpleNamespace(cache_path="~/ignored"))
        worker_config._propagate_cache_path_to_env(cfg)
        assert environ["LOGOS_WORKER_CACHE_ROOT"] == str(tmp_path / "custom")


class _FakeBridge:
    def __init__(self, failures: int, profiles: dict) -> None:
        self.failures = failures
        self.profiles = profiles
        self.calls: list = []

    async def fetch_model_profiles(self, key_hashes, slice_gpu_counts, config_fingerprints=None):
        self.calls.append(key_hashes)
        if len(self.calls) <= self.failures:
            raise RuntimeError("Logos unreachable")
        return self.profiles


def _central_cfg(enabled: bool) -> AppConfig:
    return AppConfig(
        logos=LogosConfig(
            enabled=enabled,
            logos_url="https://logos.example:8080",
            shared_key="secret",
            capabilities_models=["org/model"],
        )
    )


@pytest.mark.asyncio
async def test_central_profiles_wait_for_logos(tmp_path, monkeypatch) -> None:
    """No lane may start without profiles: the worker retries until Logos
    answers."""
    from logos_worker_node.model_profiles import ModelProfileRegistry

    sleeps: list = []

    async def _sleep(seconds):
        sleeps.append(seconds)

    monkeypatch.setenv("LOGOS_WORKER_BACKEND", "cuda")
    monkeypatch.setattr(worker_main, "get_state_dir", lambda: tmp_path)
    monkeypatch.setattr(profile_fingerprint, "cached_vllm_version", lambda binary: "0.30.0")
    monkeypatch.setattr(worker_main.asyncio, "sleep", _sleep)
    bridge = _FakeBridge(failures=2, profiles={"org/model": {"base_residency_mb": 7.0, "sync_revision": 3}})
    registry = ModelProfileRegistry()

    await worker_main._load_central_profiles(_central_cfg(True), bridge, registry, _FakeGpuCollector(1))  # noqa: SLF001

    assert sleeps == [5.0, 10.0]
    assert set(bridge.calls[0]) == {"org/model"}
    profile = registry.get_profile("org/model")
    assert (profile.base_residency_mb, profile.sync_revision) == (7.0, 3)


@pytest.mark.asyncio
async def test_central_profiles_skip_logos_when_the_bridge_is_disabled(tmp_path, monkeypatch) -> None:
    from logos_worker_node.model_profiles import ModelProfileRegistry

    monkeypatch.setenv("LOGOS_WORKER_BACKEND", "cuda")
    monkeypatch.setattr(worker_main, "get_state_dir", lambda: tmp_path)
    monkeypatch.setattr(profile_fingerprint, "cached_vllm_version", lambda binary: "")
    bridge = _FakeBridge(failures=0, profiles={})
    registry = ModelProfileRegistry()

    await worker_main._load_central_profiles(
        _central_cfg(False), bridge, registry, _FakeGpuCollector(1)
    )  # noqa: SLF001

    assert bridge.calls == []
    assert set(registry.calibration_key_hashes()) == {"org/model"}


async def test_a_background_task_is_held_until_it_finishes() -> None:
    release = asyncio.Event()

    async def prefetch() -> str:
        await release.wait()
        return "done"

    task = worker_main._run_in_background(prefetch())  # noqa: SLF001

    assert task in worker_main._background_tasks  # noqa: SLF001
    release.set()
    assert await task == "done"
    assert task not in worker_main._background_tasks  # noqa: SLF001


_YAML_MODELS = """
logos:
  capabilities_models:
    - org/from-yaml
    - model: org/pinned
      base_residency_mb: 900
engines:
  vllm:
    model_overrides:
      org/pinned:
        quantization: awq
"""


class _ConfigBridge:
    """Logos side of the first-start import: empty until something is imported."""

    def __init__(self, stored: dict | None = None, failures: int = 0, warnings: list | None = None) -> None:
        self.stored = stored or {"revision": 0, "yaml_imported": False, "entries": []}
        self.failures = failures
        self.warnings = warnings or []
        self.fetches = 0
        self.imported: list = []

    async def fetch_node_config(self):
        self.fetches += 1
        if self.fetches <= self.failures:
            raise RuntimeError("Logos unreachable")
        return self.stored

    async def import_node_config(self, entries):
        self.imported.append(entries)
        self.stored = {"revision": 1, "yaml_imported": True, "entries": entries}
        return self.warnings


@pytest.fixture
def _yaml_models(tmp_path, monkeypatch) -> None:
    path = tmp_path / "config.yml"
    path.write_text(_YAML_MODELS)
    monkeypatch.setenv("LOGOS_WORKER_NODE_CONFIG", str(path))


@pytest.mark.asyncio
async def test_the_first_start_imports_config_yml_and_reads_it_back(_yaml_models, caplog) -> None:
    bridge = _ConfigBridge(warnings=["org/pinned: 'x' differs"])
    cfg = _central_cfg(True)

    await worker_main._load_central_node_config(cfg, bridge)  # noqa: SLF001

    assert bridge.imported == [
        [
            {"model_name": "org/from-yaml", "capability": {}, "overrides": {}},
            {
                "model_name": "org/pinned",
                "capability": {"base_residency_mb": 900},
                "overrides": {"quantization": "awq"},
            },
        ]
    ]
    assert bridge.fetches == 2
    assert cfg.logos.capabilities_models == ["org/from-yaml", "org/pinned"]
    assert cfg.engines.vllm.model_overrides["org/pinned"] == {"quantization": "awq"}
    assert cfg.logos.node_config_revision == 1
    assert "org/pinned: 'x' differs" in caplog.text


@pytest.mark.asyncio
async def test_a_config_yml_that_differs_from_what_logos_stores_is_reported(_yaml_models, caplog) -> None:
    stored = {
        "revision": 4,
        "yaml_imported": True,
        "entries": [
            {"model_name": "org/from-yaml", "capability": {}, "overrides": {}},
            {"model_name": "org/pinned", "capability": {}, "overrides": {"quantization": "gptq"}},
        ],
    }

    await worker_main._load_central_node_config(_central_cfg(True), _ConfigBridge(stored))  # noqa: SLF001

    assert "Logos wins" in caplog.text and "org/pinned has other settings in Logos" in caplog.text
    assert "org/from-yaml has other" not in caplog.text


@pytest.mark.asyncio
async def test_a_config_yml_that_matches_logos_is_not_reported(_yaml_models, caplog) -> None:
    await worker_main._load_central_node_config(_central_cfg(True), _ConfigBridge())  # noqa: SLF001

    assert "Logos wins" not in caplog.text


@pytest.mark.asyncio
async def test_a_stored_configuration_is_used_without_an_import(_yaml_models) -> None:
    stored = {
        "revision": 4,
        "yaml_imported": True,
        "entries": [{"model_name": "org/central", "capability": {}, "overrides": {}}],
    }
    bridge = _ConfigBridge(stored)
    cfg = _central_cfg(True)

    await worker_main._load_central_node_config(cfg, bridge)  # noqa: SLF001

    assert bridge.imported == []
    assert cfg.logos.capabilities_models == ["org/central"]
    assert cfg.logos.node_config_revision == 4


@pytest.mark.asyncio
async def test_an_emptied_configuration_is_not_imported_again(_yaml_models) -> None:
    bridge = _ConfigBridge({"revision": 2, "yaml_imported": True, "entries": []})
    cfg = _central_cfg(True)

    await worker_main._load_central_node_config(cfg, bridge)  # noqa: SLF001

    assert bridge.imported == []
    assert cfg.logos.capabilities_models == []


@pytest.mark.asyncio
async def test_the_node_config_waits_for_logos(_yaml_models, monkeypatch) -> None:
    sleeps: list = []

    async def _sleep(seconds):
        sleeps.append(seconds)

    monkeypatch.setattr(worker_main.asyncio, "sleep", _sleep)
    bridge = _ConfigBridge(failures=2)

    await worker_main._load_central_node_config(_central_cfg(True), bridge)  # noqa: SLF001

    assert sleeps == [5.0, 10.0]
    assert len(bridge.imported) == 1


@pytest.mark.asyncio
async def test_without_the_bridge_the_models_stay_those_of_config_yml(_yaml_models) -> None:
    bridge = _ConfigBridge()
    cfg = _central_cfg(False)

    await worker_main._load_central_node_config(cfg, bridge)  # noqa: SLF001

    assert bridge.fetches == 0
    assert cfg.logos.capabilities_models == ["org/model"]
    assert [e["model_name"] for e in cfg.logos.node_entries] == ["org/from-yaml", "org/pinned"]


@pytest.mark.asyncio
async def test_a_missing_config_yml_imports_no_models(tmp_path, monkeypatch) -> None:
    monkeypatch.setenv("LOGOS_WORKER_NODE_CONFIG", str(tmp_path / "absent.yml"))
    bridge = _ConfigBridge()

    await worker_main._load_central_node_config(_central_cfg(True), bridge)  # noqa: SLF001

    assert bridge.imported == [[]]
