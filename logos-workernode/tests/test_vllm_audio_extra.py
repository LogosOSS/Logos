"""Static guards for the worker image's vLLM audio dependencies.

The speech-to-text endpoints (/v1/audio/transcriptions, /v1/audio/translations)
decode uploads through ``vllm.multimodal.media.audio.load_audio``, which has
exactly two backends and both are optional: ``soundfile`` (primary) and
``av``/PyAV (fallback, and the resampler to Whisper's 16 kHz). They ship solely
in vLLM's ``[audio]`` extra, so a pin without it turns *every* transcription
request into the same opaque 400, "Invalid or unsupported audio file." because
the pin does not carry the required extra.

The pin is not only hand-edited: ``.github/workflows/logos_update-vllm.yml``
rewrites it on every vLLM release. These tests therefore cover both halves of
the regression — the pin itself, and the automation that would otherwise strip
the extra on the next version bump (or, having read the extra as part of the
version, open the same update PR every hour).
"""

from __future__ import annotations

import re
from pathlib import Path

_WORKERNODE = Path(__file__).resolve().parent.parent
_REPO = _WORKERNODE.parent

DOCKERFILE = _WORKERNODE / "Dockerfile"
LOCK = _WORKERNODE / "requirements.lock"
COMPOSE_DEV = _WORKERNODE / "docker-compose.dev.yml"
WORKFLOW = _REPO / ".github" / "workflows" / "logos_update-vllm.yml"

# PEP 508 puts extras before the version specifier: "vllm[audio]==v0.29.0"
# parses, "vllm==v0.29.0[audio]" does not (pip rejects it as an invalid
# specifier). Asserting the shape — not just that "audio" appears somewhere —
# is what keeps the well-meant-but-unbuildable spelling out of the image.
_PIN_RE = re.compile(
    r'^ARG VLLM_PIP_SPEC="vllm(?P<extras>\[[^]]*\])?'
    r'(?:==(?P<version>v?[0-9][0-9a-z.]*)| @ (?P<url>https://[^"\s]+\.whl))"$',
    re.M,
)
# A direct wheel pin ("vllm[audio] @ https://…/vllm-<version>-….whl") installs
# a build PyPI does not carry; the lock then names that URL instead of a version.


def _read(path: Path) -> str:
    assert path.is_file(), f"expected file not found: {path}"
    return path.read_text(encoding="utf-8")


def _extras_of_pin() -> str:
    match = _PIN_RE.search(_read(DOCKERFILE))
    assert match, (
        "no parseable 'ARG VLLM_PIP_SPEC=\"vllm[extras]==<version>\"' (or 'vllm[extras] @ <wheel URL>') "
        "default in the Dockerfile — extras must precede the version specifier (PEP 508)"
    )
    return match.group("extras") or ""


def _locked_version(package: str) -> str | None:
    match = re.search(rf"^{re.escape(package)}==(\S+)", _read(LOCK), re.M)
    return match.group(1) if match else None


def _locked_url(package: str) -> str | None:
    match = re.search(rf"^{re.escape(package)} @ (\S+)", _read(LOCK), re.M)
    return match.group(1) if match else None


def test_worker_image_pins_vllm_with_the_audio_extra() -> None:
    extras = _extras_of_pin()
    assert "audio" in extras.strip("[]").split(","), (
        f"VLLM_PIP_SPEC extras are {extras or '(none)'}: without [audio] neither soundfile nor av is "
        "installed and every /v1/audio/transcriptions upload fails with 'Invalid or unsupported audio file.'"
    )


def test_dev_compose_builds_the_locked_vllm() -> None:
    """A dev build must use the Dockerfile pin (and its lock), not an override without [audio]."""
    assert not re.search(r"^\s*VLLM_PIP_SPEC:", _read(COMPOSE_DEV), re.M), (
        "docker-compose.dev.yml overrides VLLM_PIP_SPEC — the image installs only requirements.lock, so an "
        "override can only fail the build or hide that the dev worker differs from production"
    )


def _sed_substitution(assignment: str) -> tuple[re.Pattern[str], int]:
    """Return the ERE and capture group of a ``VAR=$(sed -nE 's/…/\\N/p' …)`` line.

    The pattern is compiled from the workflow verbatim, so these tests exercise
    the expression the workflow actually runs rather than a copy of it. ERE and
    Python's syntax coincide for the constructs used here (groups, ``?``,
    character classes, anchors).
    """
    match = re.search(
        rf"{assignment}=\$\(sed -nE 's/(?P<ere>[^/]+)/\\(?P<group>\d+)/p'",
        _read(WORKFLOW),
    )
    assert match, f"the update workflow no longer extracts {assignment} with a single sed substitution"
    return re.compile(match.group("ere")), int(match.group("group"))


def test_update_workflow_reads_the_version_past_any_extras() -> None:
    """A pin carrying extras must still compare equal to the PyPI version.

    Otherwise "Check whether an update is needed" reads the current pin as
    e.g. "0.29.0[audio]", never matches the release it just looked up, and the
    hourly schedule opens a fresh update PR on every single run.
    """
    pattern, group = _sed_substitution("CURRENT")
    cases = {
        'ARG VLLM_PIP_SPEC="vllm[audio]==v0.29.0"': "0.29.0",
        'ARG VLLM_PIP_SPEC="vllm==v0.29.0"': "0.29.0",  # control: bare pin still works
        'ARG VLLM_PIP_SPEC="vllm[audio]==v0.30.0rc1"': "0.30.0rc1",
        'ARG VLLM_PIP_SPEC="vllm[audio,video]==0.29.0"': "0.29.0",  # optional "v", several extras
    }
    for line, expected in cases.items():
        match = pattern.search(line)
        assert match, f"version not recognised in {line!r}"
        assert match.group(group) == expected, f"read {match.group(group)!r} instead of {expected!r} from {line!r}"

    # The live Dockerfile must be readable by the same expression, or the
    # workflow silently treats it as "no pin found" and bumps unconditionally.
    live = _PIN_RE.search(_read(DOCKERFILE))
    assert live is not None
    match = pattern.search(live.group(0))
    if live.group("url"):
        assert match is None, "a direct wheel pin must not be read as a PyPI version"
    else:
        assert match and match.group(group) == live.group("version").lstrip("v")


def test_update_workflow_keeps_a_direct_wheel_pin_until_pypi_catches_up() -> None:
    """A direct wheel pin has no PyPI version to compare against.

    Without its own check the workflow reads "no pin", and the hourly schedule
    replaces the wheel with whatever PyPI release is latest, even an older one.
    """
    match = re.search(
        r"WHEEL_BASE=\$\(sed -nE 's\|(?P<ere>[^|]+)\|\\(?P<group>\d+)\|p'",
        _read(WORKFLOW),
    )
    assert match, "the update workflow no longer reads the release a direct wheel pin was built towards"
    pattern, group = re.compile(match.group("ere")), int(match.group("group"))
    cases = {
        'ARG VLLM_PIP_SPEC="vllm[audio] @ https://example.org/w/vllm-0.35.0rc1.dev9+gabc1234-cp38-abi3-linux.whl"': (
            "0.35.0"
        ),
        'ARG VLLM_PIP_SPEC="vllm @ https://example.org/vllm-0.36.1-cp38-abi3-linux.whl"': "0.36.1",
    }
    for line, expected in cases.items():
        found = pattern.search(line)
        assert found, f"wheel release not recognised in {line!r}"
        assert found.group(group) == expected, f"read {found.group(group)!r} instead of {expected!r} from {line!r}"
    assert pattern.search('ARG VLLM_PIP_SPEC="vllm[audio]==v0.29.0"') is None
    assert "sort -V | tail -n1" in _read(WORKFLOW), "the wheel pin is no longer compared against the PyPI release"


def test_update_workflow_reads_the_full_version_of_a_direct_wheel() -> None:
    """The build commit and carried pull requests come from the wheel's full version.

    A release with a higher version number can lack both: vLLM releases from a
    branch cut at the first release candidate, so a wheel built from main
    later holds commits the release does not.
    """
    match = re.search(
        r"WHEEL_VERSION=\$\(sed -nE 's\|(?P<ere>[^|]+)\|\\(?P<group>\d+)\|p'",
        _read(WORKFLOW),
    )
    assert match, "the update workflow no longer reads the full version of a direct wheel pin"
    pattern, group = re.compile(match.group("ere")), int(match.group("group"))
    cases = {
        'ARG VLLM_PIP_SPEC="vllm[audio] @ https://example.org/vllm-0.35.0rc1.dev9%2Bgabc1234.pr42-cp38-linux.whl"': (
            "0.35.0rc1.dev9%2Bgabc1234.pr42"
        ),
        'ARG VLLM_PIP_SPEC="vllm @ https://example.org/vllm-0.36.1-cp38-abi3-linux.whl"': "0.36.1",
    }
    for line, expected in cases.items():
        found = pattern.search(line)
        assert found, f"wheel version not recognised in {line!r}"
        assert found.group(group) == expected, f"read {found.group(group)!r} instead of {expected!r} from {line!r}"
    assert pattern.search('ARG VLLM_PIP_SPEC="vllm[audio]==v0.29.0"') is None

    workflow = _read(WORKFLOW)
    assert "sed -E 's/%2[Bb]/+/'" in workflow, "the URL-encoded '+' of the local version is no longer decoded"
    assert r"sed -nE 's/^g([0-9a-f]{7,40})$/\1/p'" in workflow, "the build commit is no longer read"
    assert r"sed -nE 's/^pr([0-9]+)$/\1/p'" in workflow, "the carried pull requests are no longer read"
    assert "compare/$1...v$VERSION" in workflow, "the release tag is no longer checked for the wheel's commits"


def test_update_workflow_preserves_extras_when_bumping_the_pin() -> None:
    """The rewrite must re-attach the extras it found, not hardcode a bare pin."""
    workflow = _read(WORKFLOW)
    assert 'ARG VLLM_PIP_SPEC=\\"vllm==v$VERSION\\"' not in workflow, (
        "the pin rewrite hardcodes a bare 'vllm==v$VERSION' and drops every extra — "
        "the next vLLM release would silently undo the [audio] fix"
    )
    assert (
        'ARG VLLM_PIP_SPEC=\\"vllm${EXTRA}==v$VERSION\\"' in workflow
    ), "the pin rewrite no longer re-attaches ${EXTRA}"
    assert 'grep -F "vllm${EXTRA}==v$VERSION"' in workflow, "the post-rewrite guard no longer accounts for extras"

    pattern, group = _sed_substitution("EXTRA")
    cases = {
        'ARG VLLM_PIP_SPEC="vllm[audio]==v0.29.0"': "[audio]",
        'ARG VLLM_PIP_SPEC="vllm[audio,video]==v0.29.0"': "[audio,video]",
        'ARG VLLM_PIP_SPEC="vllm[audio] @ https://example.org/vllm-0.35.0-cp38-abi3-linux.whl"': "[audio]",
    }
    for line, expected in cases.items():
        match = pattern.search(line)
        assert match, f"extras not recognised in {line!r}"
        assert match.group(group) == expected, f"read {match.group(group)!r} instead of {expected!r} from {line!r}"

    # A bare pin yields an empty EXTRA, so the rewrite stays "vllm==v<version>".
    match = pattern.search('ARG VLLM_PIP_SPEC="vllm==v0.29.0"')
    assert match, "a pin without extras is no longer matched at all"
    assert (match.group(group) or "") == ""


def test_image_lock_pins_the_dockerfile_vllm_and_both_audio_backends() -> None:
    """The image installs only requirements.lock, so the pin and extra must be in it."""
    match = _PIN_RE.search(_read(DOCKERFILE))
    assert match
    stale = "requirements.lock pins a different vLLM than VLLM_PIP_SPEC: run scripts/lock-requirements.sh"
    if match.group("url"):
        assert _locked_url("vllm") == match.group("url"), stale
    else:
        assert _locked_version("vllm") == match.group("version").lstrip("v"), stale
    for backend in ("soundfile", "av"):
        assert _locked_version(backend), f"requirements.lock lacks {backend}, so the [audio] extra is not installed"
