"""The production HTTP reference and native documentation describe the same methods and schema."""

import json
from pathlib import Path

from logos import main


def test_native_openapi_matches_python(monkeypatch):
    monkeypatch.setattr(main, "_logos_domain", "localhost")
    monkeypatch.setattr(main.app, "openapi_schema", None)
    document = Path(__file__).resolve().parents[2] / "go/apidocs/openapi.json"
    assert json.loads(document.read_bytes()) == main.app.openapi()
