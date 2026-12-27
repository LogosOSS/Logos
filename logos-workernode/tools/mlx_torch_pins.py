"""Keep the PyTorch nightly pins of the macOS installer installable.

``scripts/install-macos.sh`` pins torch, torchvision and torchaudio nightlies
(``TORCH_PINS``) for the Metal lanes. PyTorch deletes nightlies after about two
months. This tool checks the pins against the nightly index and, when a pinned
build is missing or older than ``--max-age-days``, selects the newest nightly
date that has a macOS arm64 build of all three packages for the installer's
Python version.

    python3 tools/mlx_torch_pins.py              # report only
    python3 tools/mlx_torch_pins.py --write      # also rewrite TORCH_PINS

Results go to stdout and, in GitHub Actions, to ``$GITHUB_OUTPUT``
(``needed``, ``reason``, ``date``, ``pins``). Standard library only.
"""

from __future__ import annotations

import argparse
import datetime as dt
import os
import re
import sys
import urllib.request
from pathlib import Path

PACKAGES = ("torch", "torchvision", "torchaudio")
INSTALLER = Path(__file__).resolve().parent.parent / "scripts" / "install-macos.sh"
# vllm-metal publishes cp312 wheels only, so the venv runs Python 3.12.
PYTHON_TAG = "cp312"

_PINS_LINE = re.compile(r'^TORCH_PINS="([^"]*)"$', re.M)
_INDEX_LINE = re.compile(r'^TORCH_INDEX_URL="([^"]*)"$', re.M)
_PIN = re.compile(r"^(torch|torchvision|torchaudio)==([0-9.]+\.dev(\d{8}))$")


def _wheel_pattern(package: str) -> re.Pattern[str]:
    # torch builds per Python version; torchvision and torchaudio ship either
    # per-version or pure "py3-none" wheels, depending on the release.
    tags = rf"(?:{PYTHON_TAG}-{PYTHON_TAG}|py3-none)"
    return re.compile(rf"{package}-([0-9.]+\.dev(\d{{8}}))-{tags}-macosx_\d+_\d+_arm64\.whl")


def parse_pins(installer_text: str) -> dict[str, str]:
    """TORCH_PINS as {package: version}; raises if it is not three exact nightly pins of one date."""
    match = _PINS_LINE.search(installer_text)
    if not match:
        raise ValueError("TORCH_PINS is missing from install-macos.sh")
    pins: dict[str, str] = {}
    dates = set()
    for item in match.group(1).split():
        pin = _PIN.match(item)
        if not pin:
            raise ValueError(f"TORCH_PINS entry is not an exact nightly pin: {item!r}")
        pins[pin.group(1)] = pin.group(2)
        dates.add(pin.group(3))
    if set(pins) != set(PACKAGES):
        raise ValueError(f"TORCH_PINS must pin exactly {', '.join(PACKAGES)}; found {', '.join(sorted(pins))}")
    if len(dates) != 1:
        raise ValueError(f"TORCH_PINS must use one nightly date for all packages; found {', '.join(sorted(dates))}")
    return pins


def parse_index_url(installer_text: str) -> str:
    match = _INDEX_LINE.search(installer_text)
    if not match:
        raise ValueError("TORCH_INDEX_URL is missing from install-macos.sh")
    return match.group(1)


def available_builds(index_pages: dict[str, str]) -> dict[str, dict[str, str]]:
    """{package: {date: version}} of the macOS arm64 builds listed on the index pages."""
    return {
        package: {m.group(2): m.group(1) for m in _wheel_pattern(package).finditer(index_pages[package])}
        for package in PACKAGES
    }


def newest_complete(builds: dict[str, dict[str, str]]) -> tuple[str, dict[str, str]] | None:
    """The newest date that has a build of every package, with those versions."""
    common = set.intersection(*(set(builds[package]) for package in PACKAGES))
    if not common:
        return None
    date = max(common)
    return date, {package: builds[package][date] for package in PACKAGES}


def decide(
    pins: dict[str, str], builds: dict[str, dict[str, str]], today: dt.date, max_age_days: int
) -> tuple[str, str, dict[str, str]] | None:
    """None when the pins can stay; otherwise (reason, date, new pins)."""
    pinned_date = next(iter(pins.values())).rsplit("dev", 1)[1]
    missing = [f"{package}=={version}" for package, version in pins.items() if version not in builds[package].values()]
    age = (today - dt.datetime.strptime(pinned_date, "%Y%m%d").date()).days
    if missing:
        reason = f"the index no longer has {', '.join(missing)}"
    elif age > max_age_days:
        reason = f"the pinned nightlies are {age} days old (limit {max_age_days}); PyTorch deletes them after about 60"
    else:
        return None
    newest = newest_complete(builds)
    if newest is None or newest[0] <= pinned_date:
        raise RuntimeError(f"Update needed because {reason}, but the index has no newer date with all of {PACKAGES}")
    return reason, newest[0], newest[1]


def _fetch(url: str) -> str:
    request = urllib.request.Request(url, headers={"User-Agent": "logos-mlx-torch-pins"})
    with urllib.request.urlopen(request, timeout=60) as response:  # noqa: S310 - fixed https index URL
        return response.read().decode("utf-8")


def _github_output(values: dict[str, str]) -> None:
    path = os.environ.get("GITHUB_OUTPUT")
    if path:
        with open(path, "a", encoding="utf-8") as f:
            for key, value in values.items():
                f.write(f"{key}={value}\n")


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    parser.add_argument("--installer", type=Path, default=INSTALLER)
    parser.add_argument("--max-age-days", type=int, default=35)
    parser.add_argument("--write", action="store_true", help="rewrite TORCH_PINS when an update is needed")
    args = parser.parse_args(argv)

    text = args.installer.read_text(encoding="utf-8")
    pins = parse_pins(text)
    index = parse_index_url(text).rstrip("/")
    builds = available_builds({package: _fetch(f"{index}/{package}/") for package in PACKAGES})
    result = decide(pins, builds, dt.date.today(), args.max_age_days)

    if result is None:
        print(f"TORCH_PINS are current: {' '.join(f'{p}=={v}' for p, v in pins.items())}")
        _github_output({"needed": "false"})
        return 0

    reason, date, new = result
    new_pins = " ".join(f"{package}=={new[package]}" for package in PACKAGES)
    print(f"Update needed: {reason}")
    print(f"New TORCH_PINS: {new_pins}")
    if args.write:
        args.installer.write_text(_PINS_LINE.sub(f'TORCH_PINS="{new_pins}"', text, count=1), encoding="utf-8")
    _github_output({"needed": "true", "reason": reason, "date": date, "pins": new_pins})
    return 0


if __name__ == "__main__":
    sys.exit(main())
