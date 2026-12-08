import logging
import os
import pickle
from typing import Optional

import torch
from sentence_transformers import util

from logos.classification.embedding_model import MODEL_ID, EmbeddingModel, shared_embedding_model


class EmbeddingModelUnavailable(RuntimeError):
    """The embedding model is still loading or could not be loaded."""


# noinspection PyTypeChecker
class LauraEmbeddingClassifier:
    """Ranks models by the similarity of a prompt to each model's description.

    The embedding model loads in the background (see
    :mod:`logos.classification.embedding_model`); construction never waits for
    it. Until it is ready, :attr:`ready` is False, :meth:`register_model` only
    skips (AIClassifier embeds missing models on its next run) and
    :meth:`classify_prompt` returns no ranking.
    """

    def __init__(
        self,
        model_name=MODEL_ID,
        db_path="laura_embeddings.pkl",
        allowed=None,
        embedding_model: Optional[EmbeddingModel] = None,
    ):
        self._embedding_model = embedding_model or shared_embedding_model(model_name)
        self._embedding_model.start()
        self.db_path = db_path
        self.model_db = self.load_db()
        self.allowed = allowed if allowed else []

    @property
    def model(self):
        """The ``SentenceTransformer``, or None while it is loading or unavailable."""
        return self._embedding_model.model

    @property
    def ready(self) -> bool:
        """Whether the embedding model is loaded."""
        return self.model is not None

    def remove_db(self):
        if os.path.exists(self.db_path):
            os.remove(self.db_path)
        self.model_db = {}

    def load_db(self):
        if os.path.exists(self.db_path):
            with open(self.db_path, "rb") as f:
                return pickle.load(f)
        return {}

    def save_db(self):
        with open(self.db_path, "wb") as f:
            pickle.dump(self.model_db, f)

    def encode_text(self, text: str | None, prefix="query:") -> torch.Tensor:
        # Model descriptions can come from nullable DB fields; treat missing text as empty input.
        normalized = text.strip() if isinstance(text, str) else ""
        full_text = f"{prefix} {normalized}".strip()
        model = self.model
        if model is None:
            raise EmbeddingModelUnavailable(f"embedding model {self._embedding_model.model_name} is not loaded")
        embedding = model.encode(
            full_text,
            convert_to_tensor=True,
            normalize_embeddings=True,
            show_progress_bar=False,
        )
        return embedding

    def register_model(self, model_id: str, description: str):
        """Register or update a model with a 'passage:' embedding; skipped while the model is not loaded."""
        if not self.ready:
            return
        embedding = self.encode_text(description, prefix="passage:")
        self.model_db[model_id] = embedding
        self.save_db()

    def remove_model(self, model_id: str):
        if model_id in self.model_db:
            del self.model_db[model_id]
            self.save_db()

    def classify_prompt(self, prompt: str, top_k: int = 1):
        """Returns top-k most similar model IDs for a given prompt.

        Empty while the model is not loaded, and when no registered model is
        allowed: models are embedded on demand once the model is ready, so
        the database can hold only models other requests were allowed.
        """
        if not self.model_db or not self.ready:
            return []
        logging.debug(f"Allowed: {self.allowed}")
        logging.debug(f"Keys: {list(self.model_db.keys())}")
        model_ids = list(i for i in self.model_db.keys() if i in self.allowed or not self.allowed)
        if not model_ids:
            return []
        query_emb = self.encode_text(prompt, prefix="query:")
        model_matrix = torch.stack([self.model_db[mid] for mid in model_ids])
        sims = util.cos_sim(query_emb, model_matrix).squeeze(0)  # shape: (N,)
        top_indices = torch.topk(sims, k=min(top_k, len(model_ids))).indices.tolist()
        return [(model_ids[i], sims[i].item()) for i in top_indices]

    def update_feedback(self, prompt: str, correct_model_id: str, alpha: float = 0.05):
        """Adjusts the embedding of a model based on positive feedback using weighted average."""
        if correct_model_id not in self.model_db:
            return
        prompt_emb = self.encode_text(prompt, prefix="query:")
        existing_emb = self.model_db[correct_model_id]
        updated_emb = torch.nn.functional.normalize((1 - alpha) * existing_emb + alpha * prompt_emb, p=2, dim=0)
        self.model_db[correct_model_id] = updated_emb
        self.save_db()

    def update_negative_feedback(self, prompt: str, wrong_model_id: str, alpha: float = 0.05):
        """Reduces the similarity of a model with a prompt through negative feedback."""
        if wrong_model_id not in self.model_db:
            return
        prompt_emb = self.encode_text(prompt, prefix="query:")
        model_emb = self.model_db[wrong_model_id]
        updated_emb = torch.nn.functional.normalize((1 + alpha) * model_emb - alpha * prompt_emb, p=2, dim=0)
        self.model_db[wrong_model_id] = updated_emb
        self.save_db()
