"""Tests for the router's privacy gate (privacy_allows / PRIVACY_ORDER).

The gate decides which deployments may serve a request given the policy's
threshold_privacy. It is a security decision: the failure mode is not a
misrouting but an over-routing — a deployment receiving more confidential
data than the caller asked to keep away from it.
"""

from types import SimpleNamespace

import pytest

from logos import main
from logos.dbutils.dbmanager import VALID_PRIVACY_LEVELS
from logos.dbutils.dbmodules import PRIVACY_ORDER, ThresholdLevel, privacy_allows


def test_order_is_trust_descending_and_complete() -> None:
    # The declaration order of ThresholdLevel IS the ordering; a copy that
    # drifts from it (or loses a level) fails here.
    assert PRIVACY_ORDER == tuple(level.value for level in ThresholdLevel)
    assert set(PRIVACY_ORDER) == VALID_PRIVACY_LEVELS
    # Most trusted first, third-party hardware last: a Mac lane must never
    # outrank a datacentre box.
    assert PRIVACY_ORDER[0] == "LOCAL"
    assert PRIVACY_ORDER[-1] == "THIRD_PARTY_HARDWARE"


def _auth(scope):
    return SimpleNamespace(team_privacy_scope=scope)


@pytest.mark.parametrize(
    ("scope", "expected"),
    [
        ("LOCAL", "LOCAL"),
        ("EU", "CLOUD_IN_EU_BY_US_PROVIDER"),
        ("WORLDWIDE", "THIRD_PARTY_HARDWARE"),
        ("SOMEWHERE", "LOCAL"),
    ],
)
def test_team_scope_sets_the_privacy_threshold(scope, expected):
    assert main._extract_policy(_auth(scope), {"model": "gpt-x"}) == {"threshold_privacy": expected}


def test_key_without_a_team_gets_the_default_threshold():
    assert main._extract_policy(_auth(None), {"model": "gpt-x"}) is None


@pytest.mark.parametrize(
    ("scope", "requested", "effective"),
    [
        ("WORLDWIDE", "LOCAL", "LOCAL"),
        ("EU", "LOCAL", "LOCAL"),
        ("LOCAL", "CLOUD_NOT_IN_EU_BY_US_PROVIDER", "LOCAL"),
        ("EU", "CLOUD_NOT_IN_EU_BY_US_PROVIDER", "CLOUD_IN_EU_BY_US_PROVIDER"),
    ],
)
def test_model_string_can_only_tighten_the_team_scope(scope, requested, effective):
    body = {"model": f"logos-v1.0__policy_default=false__policy_privacy={requested}"}
    assert main._extract_policy(_auth(scope), body) == {"threshold_privacy": effective}


def test_unknown_privacy_level_in_a_model_string_changes_nothing():
    body = {"model": "logos-v1.0__policy_default=false__policy_privacy=NOWHERE"}
    assert main._extract_policy(_auth("EU"), body) == {"threshold_privacy": "CLOUD_IN_EU_BY_US_PROVIDER"}


def test_local_threshold_is_datacentre_only() -> None:
    # The acute gap: a caller demanding LOCAL must not be routed to a
    # personal Mac, even though LOCAL used to be the *default* provider
    # level.
    assert privacy_allows("LOCAL", "LOCAL")
    assert not privacy_allows("LOCAL", "CLOUD_IN_EU_BY_EU_PROVIDER")
    assert not privacy_allows("LOCAL", "CLOUD_IN_EU_BY_US_PROVIDER")
    assert not privacy_allows("LOCAL", "CLOUD_NOT_IN_EU_BY_US_PROVIDER")
    assert not privacy_allows("LOCAL", "THIRD_PARTY_HARDWARE")


def test_third_party_hardware_is_opt_in_only() -> None:
    # A Mac lane serves only requests whose policy explicitly allows
    # third-party hardware — which, being the least trusted tier, allows
    # every deployment.
    assert privacy_allows("THIRD_PARTY_HARDWARE", "LOCAL")
    assert privacy_allows("THIRD_PARTY_HARDWARE", "CLOUD_NOT_IN_EU_BY_US_PROVIDER")
    assert privacy_allows("THIRD_PARTY_HARDWARE", "THIRD_PARTY_HARDWARE")


def test_intermediate_thresholds_keep_their_ordering() -> None:
    assert privacy_allows("CLOUD_IN_EU_BY_EU_PROVIDER", "LOCAL")
    assert privacy_allows("CLOUD_IN_EU_BY_EU_PROVIDER", "CLOUD_IN_EU_BY_EU_PROVIDER")
    assert not privacy_allows("CLOUD_IN_EU_BY_EU_PROVIDER", "CLOUD_NOT_IN_EU_BY_US_PROVIDER")
    assert not privacy_allows("CLOUD_IN_EU_BY_EU_PROVIDER", "THIRD_PARTY_HARDWARE")


def test_unknown_threshold_fails_closed_to_strictest() -> None:
    # A typo in a policy must not accept every deployment — it may accept
    # only the most trusted ones.
    assert privacy_allows("TYPO_LEVEL", "LOCAL")
    assert not privacy_allows("TYPO_LEVEL", "CLOUD_IN_EU_BY_EU_PROVIDER")
    assert not privacy_allows("TYPO_LEVEL", "THIRD_PARTY_HARDWARE")


def test_unknown_level_fails_closed_to_least_trusted() -> None:
    # A deployment type the router has not been taught about (e.g. a new
    # enum value that reached the DB before the router did) must not
    # qualify for the strictest requests.
    assert not privacy_allows("LOCAL", "FUTURE_LEVEL")
    assert not privacy_allows("CLOUD_IN_EU_BY_US_PROVIDER", "FUTURE_LEVEL")
    assert privacy_allows("THIRD_PARTY_HARDWARE", "FUTURE_LEVEL")
