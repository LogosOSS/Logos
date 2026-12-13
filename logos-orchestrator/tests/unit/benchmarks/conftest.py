"""Unit scheduler tests use deployment defaults as the persisted settings test double."""

import pytest

from logos.maintenance_window import MaintenanceWindow


@pytest.fixture(autouse=True)
def maintenance_window_defaults(monkeypatch):
    monkeypatch.setattr(MaintenanceWindow, "current", MaintenanceWindow.from_env)
