"""The sentence-embedding model behind the Laura classifier stage and answer reuse.

Loading the model never blocks the caller: :class:`EmbeddingModel` loads it in a
daemon thread, and its users ask :attr:`EmbeddingModel.model`, which stays None
until the model is ready. While it is None the Laura stage is skipped and answer
reuse finds no match; everything else serves requests as usual.

Where the model comes from, first match wins:

1. ``LOGOS_CLASSIFIER_MODEL_DIR``: a directory holding the model files. The
   orchestrator image bakes the pinned revision there, so it loads without any
   network access.
2. The Hugging Face cache (``HF_HOME``), read without network access.
3. A download of the pinned revision into that cache, for runs outside the
   image (development, ``uv run``). Later starts find it in step 2.

The revision is pinned so that every embedding (classifier, stored answer-cache
vectors, the gateway's encoder) comes from the same weights.
"""

from __future__ import annotations

import logging
import os
import threading
import time
from typing import Any, Callable, Optional, Sequence

logger = logging.getLogger(__name__)

MODEL_ID = "sentence-transformers/all-MiniLM-L6-v2"
MODEL_REVISION = "1110a243fdf4706b3f48f1d95db1a4f5529b4d41"
MODEL_DIR_ENV = "LOGOS_CLASSIFIER_MODEL_DIR"

# Seconds between load attempts after a failure; the last value repeats.
RETRY_DELAYS_S: tuple[float, ...] = (30.0, 60.0, 120.0, 300.0, 600.0)


_logged_once: set[str] = set()


def _log_once(level: int, message: str, *args: Any) -> None:
    """Log ``message`` the first time only, so background retries do not repeat it."""
    if message in _logged_once:
        return
    _logged_once.add(message)
    logger.log(level, message, *args)


def _quiet_model_libraries() -> None:
    """Silence download progress bars and info logs of the model libraries."""
    try:
        from huggingface_hub.utils import disable_progress_bars

        disable_progress_bars()
    except ImportError:  # pragma: no cover
        pass
    try:
        from transformers.utils import logging as transformers_logging
    except ImportError:  # pragma: no cover
        return
    transformers_logging.set_verbosity_error()
    disable_progress = getattr(transformers_logging, "disable_progress_bar", None)
    if callable(disable_progress):
        disable_progress()


def _default_device() -> str:
    import torch

    return "cuda" if torch.cuda.is_available() else "cpu"


def load_embedding_model(model_name: str = MODEL_ID, device: Optional[str] = None) -> tuple[Any, str]:
    """Load the sentence-embedding model, blocking until it is loaded.

    Params:
        model_name: Hugging Face model id. The pinned revision applies to
            :data:`MODEL_ID` only.
        device: Torch device; defaults to CUDA when available, else CPU.

    Returns:
        The ``SentenceTransformer`` and a short description of where it came from.

    Raises:
        Exception: Whatever ``SentenceTransformer`` raises when the model can
            be neither found locally nor downloaded.
    """
    from sentence_transformers import SentenceTransformer

    _quiet_model_libraries()
    device = device or _default_device()

    model_dir = os.environ.get(MODEL_DIR_ENV, "").strip()
    if model_dir and model_name == MODEL_ID:
        if os.path.isdir(model_dir):
            return SentenceTransformer(model_dir, device=device, local_files_only=True), model_dir
        _log_once(
            logging.WARNING,
            "%s=%s is not a directory; looking for the model in the Hugging Face cache",
            MODEL_DIR_ENV,
            model_dir,
        )

    revision = MODEL_REVISION if model_name == MODEL_ID else None
    try:
        return (
            SentenceTransformer(model_name, device=device, revision=revision, local_files_only=True),
            "the Hugging Face cache",
        )
    except Exception:  # noqa: BLE001 — not cached yet; download it below
        _log_once(logging.INFO, "Embedding model %s is not in the Hugging Face cache; downloading it", model_name)
    return SentenceTransformer(model_name, device=device, revision=revision), "a Hugging Face download"


class EmbeddingModel:
    """Loads the embedding model in the background and hands it out once ready.

    Params:
        model_name: Hugging Face model id passed to ``load``.
        load: Blocking loader returning ``(model, source)``; replaceable in tests.
        retry_delays_s: Seconds to wait after each failed attempt; the last
            value repeats until a load succeeds.
    """

    def __init__(
        self,
        model_name: str = MODEL_ID,
        load: Callable[[str], tuple[Any, str]] = load_embedding_model,
        retry_delays_s: Sequence[float] = RETRY_DELAYS_S,
    ) -> None:
        self.model_name = model_name
        self._load = load
        self._retry_delays_s = tuple(retry_delays_s) or (RETRY_DELAYS_S[-1],)
        self._model: Any = None
        self._thread: Optional[threading.Thread] = None
        self._lock = threading.Lock()
        self._ready = threading.Event()
        self._stopped = threading.Event()

    @property
    def model(self) -> Any:
        """The loaded model, or None while it is loading or unavailable."""
        return self._model

    def start(self) -> None:
        """Start loading in a daemon thread; later calls do nothing."""
        with self._lock:
            if self._thread is not None:
                return
            self._thread = threading.Thread(target=self._run, name="embedding-model-loader", daemon=True)
            self._thread.start()

    def wait(self, timeout: Optional[float] = None) -> bool:
        """Block until the model is loaded or ``timeout`` passes; return whether it is loaded."""
        return self._ready.wait(timeout)

    def stop(self) -> None:
        """Stop retrying after a failed attempt (an attempt in progress still finishes)."""
        self._stopped.set()

    def _run(self) -> None:
        logger.info(
            "Loading embedding model %s in the background; the Laura stage and answer reuse wait for it",
            self.model_name,
        )
        attempt = 0
        while not self._stopped.is_set():
            started = time.monotonic()
            try:
                model, source = self._load(self.model_name)
                if model is None:
                    raise RuntimeError("the loader returned no model")
            except Exception as exc:  # noqa: BLE001 — a missing model must never stop the service
                delay = self._retry_delays_s[min(attempt, len(self._retry_delays_s) - 1)]
                if attempt == 0:
                    logger.warning(
                        "Embedding model %s is unavailable (%s: %s); the Laura stage and answer reuse are "
                        "skipped until it loads. Retrying in the background, first in %.0f s.",
                        self.model_name,
                        type(exc).__name__,
                        exc,
                        delay,
                    )
                else:
                    logger.debug("Embedding model %s still unavailable: %s", self.model_name, exc)
                attempt += 1
                self._stopped.wait(delay)
                continue
            self._model = model
            self._ready.set()
            logger.info(
                "Embedding model %s loaded from %s in %.1f s", self.model_name, source, time.monotonic() - started
            )
            return


_shared: dict[str, EmbeddingModel] = {}
_shared_lock = threading.Lock()


def shared_embedding_model(model_name: str = MODEL_ID) -> EmbeddingModel:
    """Return the process-wide loader for ``model_name``, so the model is loaded once."""
    with _shared_lock:
        loader = _shared.get(model_name)
        if loader is None:
            loader = _shared[model_name] = EmbeddingModel(model_name)
        return loader
