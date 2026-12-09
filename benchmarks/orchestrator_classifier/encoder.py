"""Time the production Python encoder on the gateway's golden question set."""

import importlib.util
import json
import os
import time
from pathlib import Path

# Import just the measured module. Importing the application package starts
# unrelated database initialization before the encoder is constructed.
spec = importlib.util.spec_from_file_location("laura", "/app/src/logos/classification/laura_embedding_classifier.py")
laura = importlib.util.module_from_spec(spec)
spec.loader.exec_module(laura)

rows = json.loads(Path(os.environ["CORPUS"]).read_text())
model = laura.LauraEmbeddingClassifier(os.environ["MODEL_DIR"], "/tmp/replay-embeddings.pkl")
for r in range(-2, 24):
    for i, row in enumerate(rows):
        start = time.perf_counter_ns()
        vector = model.encode_text(row["text"])
        elapsed = (time.perf_counter_ns() - start) // 1000
        if r >= 0:
            print(json.dumps({"Case": i, "Micros": elapsed, "Vector": vector.tolist()}))
