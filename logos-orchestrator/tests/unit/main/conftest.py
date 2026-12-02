"""Shared fixtures for the main.py unit tests."""

from __future__ import annotations

import pytest

from logos.context_windows import _context_cache


@pytest.fixture(autouse=True)
def clear_model_context_cache():
    """Each test supplies its own model context sources."""
    _context_cache.clear()
    yield
    _context_cache.clear()
