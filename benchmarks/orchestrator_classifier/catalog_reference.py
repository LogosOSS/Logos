"""Generate scheduler ranking fixtures with the Python reference image."""

import json

from logos.classification.classification_balancer import Balancer
from logos.classification.classification_manager import ClassificationManager

models = [
    dict(ID=3, Latency=32, Accuracy=18, Cost=12, Quality=14, Tags="Code python", Description="Python code and tests"),
    dict(ID=7, Latency=18, Accuracy=30, Cost=40, Quality=18, Tags=None, Description="Café recommendations in Paris"),
    dict(ID=9, Latency=18, Accuracy=30, Cost=40, Quality=18, Tags="", Description=None),
    dict(ID=11, Latency=5, Accuracy=11, Cost=1, Quality=7, Tags="data  sql", Description="SQL and data science"),
]
manager = ClassificationManager(
    [
        {
            "id": m["ID"],
            "description": m["Description"],
            "tags": m["Tags"],
            "classification_weight": Balancer(),
            **{f"weight_{k.lower()}": m[k] for k in ("Latency", "Accuracy", "Cost", "Quality")},
        }
        for m in models
    ]
)
cases = []
for prompt, system, allowed, thresholds, named in [
    ("  Où trouver un café? ", "Guide", None, [0, 0, -1024, 0], False),
    ("debug a method", "PYTHON code", [3, 11], [1024, -1024, -1024, 1024], True),
    ("select a table", "DATABASE", [3, 7, 9, 11], [-1024, 1024, 12, 4], False),
    ("", "", [9], [-1024, 1024, 1024, -1024], False),
    ("private request", "", [], [0, 0, 0, 0], True),
    ("exceeds our cost", "", None, [0, 0, 100, 0], True),
]:
    p = dict(zip(("Latency", "Accuracy", "Cost", "Quality"), thresholds, strict=True))
    policy = {"id": 1, "priority": 5, **{f"threshold_{k.lower()}": v for k, v in p.items()}}
    result = manager.classify(prompt, policy, allowed=allowed, system=system, skip_laura=named)
    cases.append(
        {
            "Prompt": prompt,
            "System": system,
            "Allowed": allowed,
            "Named": named,
            "Threshold": p,
            "Expected": [dict(ModelID=mid, Weight=w, Priority=priority) for mid, w, priority in result],
        }
    )
print(json.dumps({"Models": models, "Cases": cases}, indent=2))
