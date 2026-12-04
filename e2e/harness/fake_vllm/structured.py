"""Small deterministic engine for GPU-less structured inference routing tests."""


def reply(path, body):
    """Use the caller's actual inputs so that the HTTP replay detects a wrong route or body."""
    if path == "/tokenize":
        tokens = list(body["prompt"].encode())
        return {"tokens": tokens, "count": len(tokens), "max_model_len": 32000}
    if path == "/detokenize":
        return {"prompt": bytes(body["tokens"]).decode()}
    if path.endswith("/rerank"):
        query = set(body["query"].split())
        ranked = sorted(
            (
                {"index": i, "relevance_score": len(query & set(document.split())) / len(query)}
                for i, document in enumerate(body["documents"])
            ),
            key=lambda row: -row["relevance_score"],
        )
        return {"model": body["model"], "results": ranked}
    if path.endswith("/score"):
        query = set(body["text_1"].split())
        return {
            "object": "list",
            "model": body["model"],
            "data": [
                {"index": i, "object": "score", "score": len(query & set(doc.split())) / len(query)}
                for i, doc in enumerate(body["text_2"])
            ],
        }
    if path == "/v2/embed":
        return {
            "response_type": "embeddings_by_type",
            "embeddings": {"float": [[len(x), len(x.split())] for x in body["texts"]]},
        }
    if path == "/pooling":
        return {"object": "list", "data": [{"index": 0, "data": [len(body["input"])]}]}
    if path == "/classify":
        return {
            "object": "list",
            "data": [{"index": 0, "label": "question" if body["input"].endswith("?") else "statement"}],
        }
    raise ValueError(f"unknown structured operation {path}")
