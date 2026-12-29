"""Reconstruct the paper's offered traffic using synthetic token counts.

The order and clock streams follow the replication package's prepare_benchmark
and benchmark_anontool drivers. Timestamps exclude client scheduling jitter.
"""

import math
import random

PAPER_REQUESTS = 1500
# Order is part of the seeded shuffle. Context windows are the frozen engine
# settings from the three paper runs, independent of local fixture overrides.
PAPER_CONTEXT = {
    "Qwen/Qwen3.6-35B-A3B": 262_144,
    "meta-llama/Llama-3.1-8B-Instruct": 131_072,
    "google/gemma-3-12b-it": 131_072,
    "microsoft/Phi-4-reasoning": 32_768,
    "google/gemma-3-4b-it": 131_072,
}


def _arrival_times(pattern: str, seed: int, rate: float) -> list[float]:
    """Return ideal open-loop dispatch times in original request order."""
    if not math.isfinite(rate) or rate <= 0:
        raise ValueError("rate must be finite and positive")
    if pattern not in ("burst", "poisson", "sequential", "mixed"):
        raise ValueError(f"unknown paper workload pattern {pattern!r}")

    mixed = pattern == "mixed"
    count = PAPER_REQUESTS // 3 if mixed else PAPER_REQUESTS
    stream_rate = rate / 3 if mixed else rate
    times = []
    if mixed or pattern == "burst":
        times.extend((i // 5) * (5 / stream_rate) for i in range(count))
    if mixed or pattern == "poisson":
        rng = random.Random(f"{seed}:poisson:[P]" if mixed else f"{seed}:poisson")
        elapsed = 0.0
        for i in range(count):
            if i:
                elapsed += rng.expovariate(stream_rate)
            # Only the Poisson driver also waits for each row's original CSV
            # offset (milliseconds, three decimals). In mixed traffic the first
            # such row is at index 500. Waiting never shifts the RNG clock.
            earliest = round(len(times) * (1000.0 / rate), 3) / 1000.0
            times.append(max(elapsed, earliest))
    if mixed or pattern == "sequential":
        times.extend(i / stream_rate for i in range(count))
    return times


def validate_paper_profile(profile: dict) -> None:
    """Reject malformed samples even if the requested seed would not draw them."""
    models = profile.get("models") if isinstance(profile, dict) else None
    for model, limit in PAPER_CONTEXT.items():
        entry = models.get(model) if isinstance(models, dict) else None
        pairs = entry.get("pairs") if isinstance(entry, dict) else None
        if not isinstance(pairs, list) or not pairs:
            raise ValueError(f"no token pairs for {model}")
        for pair in pairs:
            if not isinstance(pair, (list, tuple)) or len(pair) != 2 or any(type(n) is not int for n in pair):
                raise ValueError(f"invalid token pair for {model}")
            if not 0 < pair[0] < limit or pair[1] < 1:
                raise ValueError(f"invalid token counts for {model}")


def build_paper_schedule(pattern: str, seed: int, profile: dict, rate: float = 0.3) -> list[dict]:
    """Pair each shuffled request with a joint length draw, then order by arrival."""
    arrivals = _arrival_times(pattern, seed, rate)
    validate_paper_profile(profile)
    assignment = list(PAPER_CONTEXT) * (PAPER_REQUESTS // len(PAPER_CONTEXT))
    random.Random(seed).shuffle(assignment)

    # One draw per model occurrence, stable across policies, arrival patterns,
    # and profiles with different sample counts. Preserve each pair intact.
    lengths = {model: random.Random(f"{seed}:lengths:{model}") for model in PAPER_CONTEXT}
    control = profile.get("control_lengths")
    if control is not None:
        patterns = control.get(str(seed)) if isinstance(control, dict) else None
        rows = patterns.get(pattern) if isinstance(patterns, dict) else None
        if not isinstance(rows, list) or len(rows) != PAPER_REQUESTS:
            raise ValueError("Missing or incomplete control workload")
    schedule = []
    for index, (model, arrival) in enumerate(zip(assignment, arrivals, strict=True)):
        if control is None:
            pairs = profile["models"][model]["pairs"]
            prompt, output = pairs[int(lengths[model].random() * len(pairs))]
        else:
            if not isinstance(rows[index], list) or len(rows[index]) != 3:
                raise ValueError("Malformed control length")
            expected, prompt, output = rows[index]
            if model != expected or type(prompt) is not int or not 0 < prompt < PAPER_CONTEXT[model]:
                raise ValueError("Invalid control input")
            if output is None:
                # Sensitivity assumption for censored long-running decodes.
                output = PAPER_CONTEXT[model] - prompt
            if type(output) is not int or not 0 < output <= PAPER_CONTEXT[model] - prompt:
                raise ValueError("Invalid control output")
        remaining = PAPER_CONTEXT[model] - prompt
        schedule.append(
            {
                "index": index,
                "model": model,
                "arrival_s": arrival,
                "prompt_tokens": prompt,
                "output_tokens": min(output, remaining),
                "context_limit": output >= remaining,
            }
        )
    return sorted(schedule, key=lambda row: (row["arrival_s"], row["index"]))
