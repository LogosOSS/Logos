"""SLO tier and environment rank derivation for incoming requests.

A request carries an optional workflow tag header. The team's SLO for that tag maps to a tier whose values equal the
queue priorities, so a tier can be used directly as a queue priority.
"""

import logging
import re
from dataclasses import dataclass
from enum import IntEnum
from typing import Callable, Mapping, Optional

from logos.queue import Priority

logger = logging.getLogger(__name__)

# Queue ranks inside one tier, highest first: production key, test key, logos admin, app admin, app developer,
# service or unknown caller, local batch line.
PRODUCTION_RANK = 7
TEST_RANK = 6
LOGOS_ADMIN_RANK = 5
APP_ADMIN_RANK = 4
APP_DEVELOPER_RANK = 3
SERVICE_RANK = 1
# Local batch lines rank below every interactive caller, so batch work trails all other traffic inside its tier.
BATCH_ENVIRONMENT_RANK = -1

_ROLE_RANKS = {
    "logos_admin": LOGOS_ADMIN_RANK,
    "app_admin": APP_ADMIN_RANK,
    "app_developer": APP_DEVELOPER_RANK,
}

_WORKFLOW_TAG_HEADERS = ("x-logos-workflow-tag", "logos-workflow-tag")
_WORKFLOW_TAG_PATTERN = re.compile(r"[A-Za-z0-9._:-]{1,128}")


class SloTier(IntEnum):
    """Request tier; values equal the corresponding queue priorities."""

    BACKGROUND = Priority.LOW
    NORMAL = Priority.NORMAL
    CRITICAL = Priority.HIGH


_SLO_TIERS = {
    "ux-critical": SloTier.CRITICAL,
    "ux-high-prio": SloTier.NORMAL,
    "ux-background": SloTier.BACKGROUND,
}


def parse_workflow_tag_header(headers: Optional[Mapping[str, str]]) -> Optional[str]:
    """Return the trimmed workflow tag from the headers, or None if absent, blank or unsafe.

    Header names are case-insensitive. A tag must be 1 to 128 characters from ``[A-Za-z0-9._:-]``;
    ``X-Logos-Workflow-Tag`` wins over the other spelling unless it is blank or unsafe.
    """
    if not headers:
        return None
    by_name = {str(name).lower(): value for name, value in headers.items()}
    for name in _WORKFLOW_TAG_HEADERS:
        if name in by_name:
            tag = str(by_name[name]).strip()
            if _WORKFLOW_TAG_PATTERN.fullmatch(tag):
                return tag
    return None


def tier_for_slo(slo: Optional[str]) -> SloTier:
    """Map an SLO name to its tier; unknown or missing SLOs map to BACKGROUND."""
    return _SLO_TIERS.get(slo or "", SloTier.BACKGROUND)


def environment_rank(environment_type: Optional[str], environment: Optional[str], role: Optional[str] = None) -> int:
    """Rank a caller inside a tier: production 7, test 6, then the key owner's role.

    The key's environment type decides: ``production`` ranks 7, ``test`` 6. Keys without a type fall back to the
    free-text ``environment`` (``prod``/``production``, ``test``/``testing``). Every other key ranks by the owner's
    role: ``logos_admin`` 5, ``app_admin`` 4, ``app_developer`` 3; service keys and unknown roles rank 1.
    """
    kind = (environment_type or "").strip().lower() or (environment or "").strip().lower()
    if kind in ("production", "prod"):
        return PRODUCTION_RANK
    if kind in ("test", "testing"):
        return TEST_RANK
    return _ROLE_RANKS.get((role or "").strip().lower(), SERVICE_RANK)


@dataclass(frozen=True)
class SloResolution:
    """Outcome of resolving a request's workflow step.

    ``tier`` is always set. ``tag``, ``workflow_id``, ``step_id`` and ``slo`` are filled only when the request's
    tag matched a confirmed workflow step of its team.
    """

    tier: SloTier = SloTier.BACKGROUND
    tag: Optional[str] = None
    workflow_id: Optional[int] = None
    step_id: Optional[int] = None
    slo: Optional[str] = None

    @property
    def attributed(self) -> bool:
        """Whether a confirmed workflow step was found for the request."""
        return self.step_id is not None


BACKGROUND_RESOLUTION = SloResolution()


def resolve_slo_tier(
    headers: Optional[Mapping[str, str]],
    team_id: Optional[int],
    lookup_step: Callable[[int, str], Optional[dict]],
) -> SloResolution:
    """Resolve a request's tier and workflow step from its tag header and the team's confirmed steps.

    ``lookup_step`` returns ``{"step_id", "workflow_id", "confirmed_slo"}`` or None. Falls back to the BACKGROUND
    resolution without a valid tag, team or confirmed step, or if the lookup fails.
    """
    tag = parse_workflow_tag_header(headers)
    if tag is None or team_id is None:
        return BACKGROUND_RESOLUTION
    try:
        step = lookup_step(team_id, tag)
        if not step:
            return BACKGROUND_RESOLUTION
        slo = step["confirmed_slo"]
        return SloResolution(
            tier=tier_for_slo(slo),
            tag=tag,
            workflow_id=step["workflow_id"],
            step_id=step["step_id"],
            slo=slo,
        )
    except Exception:
        logger.warning("Workflow step lookup failed for team %s and workflow tag %s", team_id, tag, exc_info=True)
        return BACKGROUND_RESOLUTION
