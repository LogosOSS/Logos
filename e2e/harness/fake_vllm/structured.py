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


def decision_completion(body):
    """Emit first-token logprobs only for the simulated decision adapter."""
    ids = body["allowed_token_ids"]
    assert ids in ([3721, 1802], [32, 33], [15, 16, 17])
    assert body["logprobs"] == len(ids) and body["max_tokens"] == 1
    assert body["return_tokens_as_token_ids"] and body["prompt"].endswith("[decision]:")
    return {
        "object": "text_completion",
        "model": body["model"],
        "choices": [{"logprobs": {"top_logprobs": [{f"token_id:{token}": -(i + 0.1) for i, token in enumerate(ids)}]}}],
        "usage": {"prompt_tokens": 13, "completion_tokens": 1, "total_tokens": 14},
    }
