"""Interoperability of LOGOS_REPO_CREDENTIALS_KEY decoding with Java Base64."""

from __future__ import annotations

import base64

import pytest

from app import repo_credentials


def test_aes_key_accepts_url_safe_alphabet(monkeypatch):
    # 32 bytes whose standard encoding would contain +/; use URL-safe form
    # with -/_ so Java Locale.ROOT Base64 URL decoder accepts it too.
    raw = bytes([0xFF, 0xFF, 0xFF]) + bytes(29)
    url_safe = base64.urlsafe_b64encode(raw).decode("ascii")
    assert "-" in url_safe or "_" in url_safe
    monkeypatch.setenv(repo_credentials.ENV_KEY, url_safe)
    monkeypatch.delenv(repo_credentials.ENV_DEV_FALLBACK, raising=False)
    key = repo_credentials._aes_key()
    assert key == raw


def test_aes_key_rejects_without_secret(monkeypatch, tmp_path):
    monkeypatch.delenv(repo_credentials.ENV_KEY, raising=False)
    monkeypatch.delenv(repo_credentials.ENV_DEV_FALLBACK, raising=False)
    monkeypatch.setattr(repo_credentials, "KEY_FILE", tmp_path / "missing.key")
    assert repo_credentials._aes_key() is None


def test_aes_key_reads_generated_key_file(monkeypatch, tmp_path):
    raw = bytes(range(32))
    key_file = tmp_path / "aes.key"
    key_file.write_text(base64.b64encode(raw).decode("ascii") + "\n", encoding="ascii")
    monkeypatch.delenv(repo_credentials.ENV_KEY, raising=False)
    monkeypatch.delenv(repo_credentials.ENV_DEV_FALLBACK, raising=False)
    monkeypatch.setattr(repo_credentials, "KEY_FILE", key_file)
    assert repo_credentials._aes_key() == raw


def test_aes_key_rejects_malformed_key_file(monkeypatch, tmp_path):
    key_file = tmp_path / "aes.key"
    key_file.write_text(base64.b64encode(bytes(16)).decode("ascii"), encoding="ascii")
    monkeypatch.delenv(repo_credentials.ENV_KEY, raising=False)
    monkeypatch.delenv(repo_credentials.ENV_DEV_FALLBACK, raising=False)
    monkeypatch.setattr(repo_credentials, "KEY_FILE", key_file)
    with pytest.raises(ValueError, match="32 bytes"):
        repo_credentials._aes_key()


def test_decrypt_pem_without_key_names_the_missing_sources(monkeypatch, tmp_path):
    monkeypatch.delenv(repo_credentials.ENV_KEY, raising=False)
    monkeypatch.delenv(repo_credentials.ENV_DEV_FALLBACK, raising=False)
    monkeypatch.setattr(repo_credentials, "KEY_FILE", tmp_path / "missing.key")
    with pytest.raises(ValueError, match="does not exist"):
        repo_credentials.decrypt_pem("Y2lwaGVydGV4dA==")
