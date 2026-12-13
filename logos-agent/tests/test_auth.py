"""Signed tokens establish identity. The current Logos role authorizes the operator."""

from __future__ import annotations

import time
from dataclasses import replace
from types import SimpleNamespace
from unittest.mock import AsyncMock

import pytest
from app import auth
from app.auth import require_agent_operator
from fastapi import HTTPException, Request
from sqlalchemy.exc import DBAPIError


def _settings(monkeypatch, **overrides):
    patched = replace(auth.settings, **overrides)
    monkeypatch.setattr(auth, "settings", patched)
    return patched


class TestTokenAudience:
    """Signed-token validation across the claim shapes Keycloak emits.

    The standard browser flow (authorization code) puts the authorized
    party in ``azp`` and leaves ``aud`` absent; other flows carry it in
    ``aud``. The webservice's resource server accepts the configured
    client ID in either place, and this service must too — otherwise
    every administrator who can use the rest of Logos gets a 401 from
    the agent endpoints. These tests run the full verification path:
    signature against a JWKS stand-in, issuer, and the audience check.
    """

    ISSUER = "https://keycloak.example/realms/logos"

    @pytest.fixture
    def signer(self, monkeypatch):
        from cryptography.hazmat.primitives.asymmetric import rsa

        private = rsa.generate_private_key(public_exponent=65537, key_size=2048)

        class _JwksStandIn:
            def get_signing_key_from_jwt(self, _token):
                return SimpleNamespace(key=private.public_key())

        _settings(
            monkeypatch,
            keycloak_audience="logos",
            keycloak_issuer_uri=self.ISSUER,
            keycloak_jwks_uri=f"{self.ISSUER}/protocol/openid-connect/certs",
        )
        monkeypatch.setattr(auth, "_jwk_client", _JwksStandIn())
        monkeypatch.setattr(auth, "_jwk_client_created_at", time.monotonic())
        monkeypatch.setattr(auth, "active_user_role", AsyncMock(return_value="logos_admin"))
        return private

    def _token(self, signer, **claims) -> str:
        import jwt as pyjwt

        now = int(time.time())
        payload = {
            "iss": self.ISSUER,
            "sub": "00000000-0000-0000-0000-000000000001",
            "preferred_username": "alice",
            "realm_access": {"roles": ["itg-admin"]},
            "iat": now,
            "exp": now + 3600,
            **claims,
        }
        return pyjwt.encode(payload, signer, algorithm="RS256")

    @staticmethod
    def _request(token: str) -> Request:
        return Request({"type": "http", "headers": [(b"authorization", f"Bearer {token}".encode())]})

    async def test_a_token_with_the_client_id_in_aud_is_accepted(self, monkeypatch, signer):
        token = self._token(signer, aud="logos")
        principal = await auth.current_principal(self._request(token))
        assert auth.settings.required_role in principal.roles

    async def test_a_token_with_the_client_id_in_azp_is_accepted(self, monkeypatch, signer):
        # The standard Keycloak browser shape: azp carries the client,
        # aud is absent. Signature and issuer still verified.
        token = self._token(signer, azp="logos")
        principal = await auth.current_principal(self._request(token))
        assert auth.settings.required_role in principal.roles

    async def test_a_token_with_the_client_id_in_an_aud_list_is_accepted(self, monkeypatch, signer):
        token = self._token(signer, aud=["some-tenant", "logos"])
        principal = await auth.current_principal(self._request(token))
        assert auth.settings.required_role in principal.roles

    async def test_demotion_removes_access_with_the_same_signed_token(self, monkeypatch, signer):
        request = self._request(self._token(signer, azp="logos"))
        monkeypatch.setattr(auth, "active_user_role", AsyncMock(side_effect=["logos_admin", "app_developer", None]))
        await require_agent_operator(await auth.current_principal(request))
        for _ in range(2):
            with pytest.raises(HTTPException) as error:
                await require_agent_operator(await auth.current_principal(request))
            assert error.value.status_code == 403

    async def test_a_token_without_the_client_id_in_aud_or_azp_is_rejected(self, monkeypatch, signer):
        token = self._token(signer, aud="other-client", azp="other-client")
        with pytest.raises(HTTPException) as excinfo:
            await auth.current_principal(self._request(token))
        assert excinfo.value.status_code == 401
        assert "audience" in excinfo.value.detail

    async def test_a_token_with_no_audience_claims_at_all_is_rejected(self, monkeypatch, signer):
        token = self._token(signer)
        with pytest.raises(HTTPException) as excinfo:
            await auth.current_principal(self._request(token))
        assert excinfo.value.status_code == 401

    async def test_a_token_for_a_different_issuer_is_still_rejected(self, monkeypatch, signer):
        # The audience work must not have loosened the rest of the
        # verification: a correctly signed token from another issuer is
        # still no good.
        import jwt as pyjwt

        now = int(time.time())
        token = pyjwt.encode(
            {
                "iss": "https://other.example/realms/other",
                "sub": "00000000-0000-0000-0000-000000000001",
                "azp": "logos",
                "exp": now + 3600,
            },
            signer,
            algorithm="RS256",
        )
        with pytest.raises(HTTPException) as excinfo:
            await auth.current_principal(self._request(token))
        assert excinfo.value.status_code == 401


class TestSecurityIngest:
    """Key-based intake authorisation for the designated team."""

    KEY = "lg-secret-key-value"

    @staticmethod
    def _request(**headers):
        return SimpleNamespace(headers={k.lower(): v for k, v in headers.items()})

    def _patch(self, monkeypatch, *, key_id, key_team=None, team=3):
        _settings(monkeypatch, security_ingest_team_id=team)
        monkeypatch.setattr(auth.db, "ingest_key_id", AsyncMock(return_value=key_id))
        monkeypatch.setattr(auth.db, "active_key_team", AsyncMock(return_value=key_team))

    async def test_ingest_key_of_designated_team_is_accepted(self, monkeypatch):
        self._patch(monkeypatch, key_id=7, key_team=3)
        principal = await auth.require_security_ingest(self._request(logos_key=self.KEY))
        assert principal.username == "key:7"
        assert principal.has_role("security_ingest")

    async def test_ingest_key_of_other_team_is_forbidden(self, monkeypatch):
        self._patch(monkeypatch, key_id=None, key_team=9)
        with pytest.raises(HTTPException) as exc:
            await auth.require_security_ingest(self._request(logos_key=self.KEY))
        assert exc.value.status_code == 403

    async def test_inactive_or_unknown_key_is_unauthorized(self, monkeypatch):
        self._patch(monkeypatch, key_id=None, key_team=None)
        with pytest.raises(HTTPException) as exc:
            await auth.require_security_ingest(self._request(logos_key=self.KEY))
        assert exc.value.status_code == 401

    async def test_ingest_key_refused_when_team_unset(self, monkeypatch):
        self._patch(monkeypatch, key_id=7, key_team=3, team=None)
        with pytest.raises(HTTPException) as exc:
            await auth.require_security_ingest(self._request(logos_key=self.KEY))
        assert exc.value.status_code == 401

    async def test_ingest_falls_back_to_operator_bearer(self, monkeypatch):
        admin = auth.Principal(subject="u", username="admin", roles=frozenset({"logos_admin"}))
        monkeypatch.setattr(auth, "current_principal", AsyncMock(return_value=admin))
        assert await auth.require_security_ingest(self._request()) is admin

    async def test_ingest_error_never_echoes_the_key(self, monkeypatch):
        for key_id, key_team, expected in ((None, 9, 403), (None, None, 401)):
            self._patch(monkeypatch, key_id=key_id, key_team=key_team)
            with pytest.raises(HTTPException) as exc:
                await auth.require_security_ingest(self._request(logos_key=self.KEY))
            assert exc.value.status_code == expected
            assert self.KEY not in str(exc.value.detail)

    async def test_hyphenated_ingest_key_header_is_accepted(self, monkeypatch):
        self._patch(monkeypatch, key_id=7, key_team=3)
        principal = await auth.require_security_ingest(self._request(**{"logos-key": f"  {self.KEY} "}))
        assert principal.username == "key:7"
        auth.db.ingest_key_id.assert_awaited_once_with(self.KEY, 3)

    async def test_underscore_header_wins_over_hyphenated_header(self, monkeypatch):
        self._patch(monkeypatch, key_id=7, key_team=3)
        await auth.require_security_ingest(self._request(**{"logos_key": self.KEY, "logos-key": "other"}))
        auth.db.ingest_key_id.assert_awaited_once_with(self.KEY, 3)

    async def test_blank_underscore_header_falls_back_to_hyphenated_header(self, monkeypatch):
        self._patch(monkeypatch, key_id=7, key_team=3)
        await auth.require_security_ingest(self._request(**{"logos_key": "  ", "logos-key": self.KEY}))
        auth.db.ingest_key_id.assert_awaited_once_with(self.KEY, 3)

    async def test_blank_ingest_key_falls_through_like_a_missing_one(self, monkeypatch):
        self._patch(monkeypatch, key_id=7, key_team=3)
        admin = auth.Principal(subject="u", username="admin", roles=frozenset({"logos_admin"}))
        monkeypatch.setattr(auth, "current_principal", AsyncMock(return_value=admin))
        for headers in ({"logos_key": ""}, {"logos-key": "   "}, {"logos_key": " ", "logos-key": ""}):
            assert await auth.require_security_ingest(self._request(**headers)) is admin
        auth.db.ingest_key_id.assert_not_awaited()

    async def test_blank_ingest_key_without_bearer_is_unauthorized(self, monkeypatch):
        self._patch(monkeypatch, key_id=7, key_team=3)
        _settings(monkeypatch, auth_disabled=False)
        with pytest.raises(HTTPException) as exc:
            await auth.require_security_ingest(self._request(**{"logos-key": " "}))
        assert exc.value.status_code == 401
        auth.db.ingest_key_id.assert_not_awaited()

    async def test_database_error_does_not_chain_the_key(self, monkeypatch):
        _settings(monkeypatch, security_ingest_team_id=3)
        error = DBAPIError("SELECT ... WHERE key = :key", {"key": self.KEY}, Exception("down"))
        monkeypatch.setattr(auth.db, "ingest_key_id", AsyncMock(side_effect=error))
        with pytest.raises(HTTPException) as exc:
            await auth.require_security_ingest(self._request(logos_key=self.KEY))
        assert exc.value.status_code == 503
        assert exc.value.__cause__ is None
        assert exc.value.__suppress_context__
