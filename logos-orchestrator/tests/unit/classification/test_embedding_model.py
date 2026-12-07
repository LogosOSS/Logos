"""The embedding model loads in the background, and its users degrade cleanly without it."""

from __future__ import annotations

import functools
import logging
import sys
import threading
import time
from types import SimpleNamespace

import numpy as np
import pytest

import logos as main
from logos.answer_reuse.service import AnswerCache, ReuseRequest
from logos.classification import classification_manager as classification_manager_module
from logos.classification import laura_embedding_classifier as laura_module
from logos.classification.classification_balancer import Balancer
from logos.classification.classification_manager import ClassificationManager
from logos.classification.embedding_model import (
    MODEL_DIR_ENV,
    MODEL_ID,
    MODEL_REVISION,
    EmbeddingModel,
    load_embedding_model,
)
from logos.classification.laura_embedding_classifier import EmbeddingModelUnavailable, LauraEmbeddingClassifier

# A load that would take far longer than any assertion here waits.
SLOW = 30.0


class _FakeSentenceTransformer:
    """Embeds texts about code as (1, 0) and everything else as (0, 1)."""

    def encode(self, text, **_options):
        return np.asarray([1.0, 0.0] if "code" in text else [0.0, 1.0], dtype=np.float32)


@pytest.fixture
def numpy_torch(monkeypatch):
    """The few torch operations the Laura ranking uses, on numpy (torch is stubbed in unit tests)."""

    def topk(values, k):
        return SimpleNamespace(indices=np.argsort(-values, kind="stable")[:k])

    monkeypatch.setattr(laura_module, "torch", SimpleNamespace(stack=np.stack, topk=topk))
    monkeypatch.setattr(laura_module, "util", SimpleNamespace(cos_sim=lambda query, matrix: (matrix @ query)[None, :]))


class _BlockingLoad:
    """A load that hangs until released, like a Hub download stuck at 0 bytes."""

    def __init__(self, model=None):
        self.release = threading.Event()
        self.model = model or _FakeSentenceTransformer()

    def __call__(self, _name):
        self.release.wait(SLOW)
        return self.model, "test"


class _FailingLoad:
    def __init__(self, failures=None):
        self.calls = 0
        self.failures = failures

    def __call__(self, _name):
        self.calls += 1
        if self.failures is None or self.calls <= self.failures:
            raise OSError("no model files and no network")
        return _FakeSentenceTransformer(), "test"


def _wait_until(condition, timeout=5.0):
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        if condition():
            return True
        time.sleep(0.01)
    return False


@pytest.fixture
def loaders():
    created = []

    def make(load, retry_delays_s=(0.01,)):
        loader = EmbeddingModel(MODEL_ID, load=load, retry_delays_s=retry_delays_s)
        created.append(loader)
        return loader

    yield make
    for loader in created:
        loader.stop()


def _models():
    return [
        {
            "id": 1,
            "name": "coder",
            "weight_latency": 0,
            "weight_accuracy": 0,
            "weight_cost": 0,
            "weight_quality": 0,
            "tags": "",
            "description": "writes code",
            "classification_weight": Balancer(),
        },
        {
            "id": 2,
            "name": "chat",
            "weight_latency": 0,
            "weight_accuracy": 0,
            "weight_cost": 0,
            "weight_quality": 0,
            "tags": "",
            "description": "small talk",
            "classification_weight": Balancer(),
        },
    ]


POLICY = {
    "id": 1,
    "priority": 5,
    "threshold_latency": 0,
    "threshold_accuracy": 0,
    "threshold_cost": 0,
    "threshold_quality": 0,
}


@pytest.fixture
def manager_with(monkeypatch, tmp_path):
    """Build a fresh ClassificationManager (not the process singleton) on a given loader."""

    def build(loader, models=None):
        monkeypatch.setattr(
            classification_manager_module,
            "LauraEmbeddingClassifier",
            functools.partial(LauraEmbeddingClassifier, db_path=str(tmp_path / "laura.pkl"), embedding_model=loader),
        )
        return ClassificationManager.__wrapped__(models if models is not None else _models())

    return build


# loading


def test_starting_the_load_returns_while_the_load_hangs(loaders):
    load = _BlockingLoad()
    loader = loaders(load)

    started = time.monotonic()
    loader.start()

    assert time.monotonic() - started < 1.0
    assert loader.model is None
    load.release.set()
    assert loader.wait(5.0)
    assert loader.model is load.model


def test_starting_twice_loads_once(loaders):
    calls = []

    def load(name):
        calls.append(name)
        return _FakeSentenceTransformer(), "test"

    loader = loaders(load)
    loader.start()
    loader.start()

    assert loader.wait(5.0)
    assert calls == [MODEL_ID]


def test_a_failing_load_never_raises_and_warns_once(loaders, caplog):
    load = _FailingLoad()
    loader = loaders(load)

    with caplog.at_level(logging.DEBUG, logger="logos.classification.embedding_model"):
        loader.start()
        assert _wait_until(lambda: load.calls >= 3)
        loader.stop()

    assert loader.model is None
    warnings = [r for r in caplog.records if r.levelno == logging.WARNING]
    assert len(warnings) == 1
    assert "unavailable" in warnings[0].getMessage()


def test_a_load_that_fails_first_succeeds_on_a_retry(loaders):
    loader = loaders(_FailingLoad(failures=2))

    loader.start()

    assert loader.wait(5.0)
    assert loader.model is not None


def test_a_loader_returning_nothing_counts_as_a_failure(loaders):
    calls = []

    def load(_name):
        calls.append(1)
        return None, "test"

    loader = loaders(load)
    loader.start()

    assert _wait_until(lambda: len(calls) >= 2)
    assert loader.model is None


# where the model comes from


@pytest.fixture
def sentence_transformer_calls(monkeypatch):
    calls = []

    class _Model:
        def __init__(self, name, **options):
            calls.append((name, options))
            if options.get("local_files_only") and fail_cache_lookup:
                raise OSError("not in the cache")

    fail_cache_lookup = False

    def failing_cache():
        nonlocal fail_cache_lookup
        fail_cache_lookup = True

    monkeypatch.setitem(sys.modules, "sentence_transformers", SimpleNamespace(SentenceTransformer=_Model))
    monkeypatch.delenv(MODEL_DIR_ENV, raising=False)
    return SimpleNamespace(calls=calls, fail_cache_lookup=failing_cache)


def test_the_baked_directory_loads_without_network(monkeypatch, tmp_path, sentence_transformer_calls):
    monkeypatch.setenv(MODEL_DIR_ENV, str(tmp_path))

    _, source = load_embedding_model(MODEL_ID, device="cpu")

    assert sentence_transformer_calls.calls == [(str(tmp_path), {"device": "cpu", "local_files_only": True})]
    assert source == str(tmp_path)


def test_without_a_baked_directory_the_cache_is_read_offline_first(sentence_transformer_calls):
    _, source = load_embedding_model(MODEL_ID, device="cpu")

    assert sentence_transformer_calls.calls == [
        (MODEL_ID, {"device": "cpu", "revision": MODEL_REVISION, "local_files_only": True})
    ]
    assert source == "the Hugging Face cache"


def test_a_missing_baked_directory_falls_back_to_a_pinned_download(monkeypatch, tmp_path, sentence_transformer_calls):
    monkeypatch.setenv(MODEL_DIR_ENV, str(tmp_path / "missing"))
    sentence_transformer_calls.fail_cache_lookup()

    _, source = load_embedding_model(MODEL_ID, device="cpu")

    assert sentence_transformer_calls.calls == [
        (MODEL_ID, {"device": "cpu", "revision": MODEL_REVISION, "local_files_only": True}),
        (MODEL_ID, {"device": "cpu", "revision": MODEL_REVISION}),
    ]
    assert source == "a Hugging Face download"


# the classifier


def test_building_the_classifier_does_not_wait_for_the_model(loaders, manager_with):
    load = _BlockingLoad()
    loader = loaders(load)

    started = time.monotonic()
    manager = manager_with(loader)

    assert time.monotonic() - started < 1.0
    assert not manager.laura.ready
    assert manager.laura.model_db == {}
    load.release.set()


def test_building_the_classifier_survives_a_model_that_cannot_load(loaders, manager_with):
    manager = manager_with(loaders(_FailingLoad()))

    assert not manager.laura.ready
    with pytest.raises(EmbeddingModelUnavailable):
        manager.laura.encode_text("hello")
    assert manager.laura.classify_prompt("hello") == []


def test_startup_builds_the_classifier_while_the_model_load_hangs(monkeypatch, loaders, manager_with):
    class _DB:
        def __enter__(self):
            return self

        def __exit__(self, *exc):
            return False

        def get_all_models(self):
            return [1, 2]

        def get_model(self, model_id):
            return {k: v for k, v in _models()[model_id - 1].items() if k != "classification_weight"}

    load = _BlockingLoad()
    loader = loaders(load)
    manager_with(loader, models=[])  # installs the loader for the classifier main.classifier() builds
    monkeypatch.setattr(main, "DBManager", _DB)
    monkeypatch.setattr(main, "ClassificationManager", ClassificationManager.__wrapped__)

    started = time.monotonic()
    manager = main.classifier()

    assert time.monotonic() - started < 1.0
    assert [m["id"] for m in manager.models] == [1, 2]
    assert not manager.laura.ready
    load.release.set()


def test_classify_without_the_model_skips_the_laura_stage(loaders, manager_with):
    manager = manager_with(loaders(_FailingLoad()))

    ranking = manager.classify("fix my code", POLICY, classifier="laura")

    assert sorted(model_id for model_id, _, _ in ranking) == [1, 2]
    assert all(m["classification_weight"].weights["ai"] == [] for m in manager.models)


def test_classify_uses_the_model_once_it_is_ready(loaders, manager_with, numpy_torch):
    load = _BlockingLoad()
    loader = loaders(load)
    manager = manager_with(loader)

    before = manager.classify("fix my code", POLICY, classifier="laura")
    assert all(m["classification_weight"].weights["ai"] == [] for m in manager.models)

    load.release.set()
    assert loader.wait(5.0)
    after = manager.classify("fix my code", POLICY, classifier="laura")

    assert len(before) == 2
    assert after[0][0] == 1
    assert all(len(m["classification_weight"].weights["ai"]) == 1 for m in manager.models)
    assert set(manager.laura.model_db) == {1, 2}


def test_proxy_mode_still_skips_the_laura_stage_with_the_model_ready(loaders, manager_with):
    loader = loaders(lambda _name: (_FakeSentenceTransformer(), "test"))
    manager = manager_with(loader)
    assert loader.wait(5.0)

    manager.classify("fix my code", POLICY, classifier="laura", skip_laura=True)

    assert all(m["classification_weight"].weights["ai"] == [] for m in manager.models)


def test_a_policy_rejection_after_a_late_load_is_an_empty_ranking(loaders, manager_with, numpy_torch):
    # The model loads after startup, so only models a request was allowed get embedded.
    load = _BlockingLoad()
    loader = loaders(load)
    manager = manager_with(loader)
    load.release.set()
    assert loader.wait(5.0)
    assert manager.classify("fix my code", POLICY, allowed=[1])[0][0] == 1
    assert set(manager.laura.model_db) == {1}

    # Model 2 (weight_cost 0) fails this cost threshold, so no model reaches the Laura stage.
    ranking = manager.classify("fix my code", {**POLICY, "threshold_cost": 1}, allowed=[2])

    assert ranking == []


# answer reuse


def _entries(n=3):
    vector = [1.0, 0.0]
    return [
        {
            "id": i,
            "intent": "track_order",
            "answer_template": f"answer {i}",
            "source": "seed",
            "source_model_id": None,
            "embedding": vector,
        }
        for i in range(n)
    ]


def test_answer_reuse_without_the_model_is_a_miss(monkeypatch):
    pipeline = SimpleNamespace(classifier=SimpleNamespace(laura=SimpleNamespace(model=None)))
    monkeypatch.setattr(main, "_pipeline", pipeline, raising=False)
    cache = AnswerCache(lambda _scope: _entries(), main._encode_for_answer_reuse)

    answer, match = cache.find(ReuseRequest(scope="team:3:shop-a", question="Where is my package?"))

    assert answer is None
    assert not match.accepted
    assert match.entry_id is None


def test_answer_reuse_uses_the_model_once_it_is_ready(monkeypatch, loaders, manager_with):
    class _Model:
        def encode(self, text, **_options):
            return np.asarray([1.0, 0.0], dtype=np.float32)

    load = _BlockingLoad(model=_Model())
    loader = loaders(load)
    manager = manager_with(loader, models=[])
    monkeypatch.setattr(main, "_pipeline", SimpleNamespace(classifier=manager), raising=False)
    cache = AnswerCache(lambda _scope: _entries(), main._encode_for_answer_reuse, ttl_seconds=0)
    request = ReuseRequest(scope="team:3:shop-a", question="Where is my package?")

    assert cache.find(request)[0] is None
    load.release.set()
    assert loader.wait(5.0)
    answer, match = cache.find(request)

    assert match.accepted
    assert answer.entry_id == 0
