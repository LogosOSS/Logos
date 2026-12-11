"""The PyTorch nightly pins of the macOS installer and the tool that moves them."""

from __future__ import annotations

import datetime as dt

import mlx_torch_pins as tool
import pytest


def _page(package: str, *versions: str, tags: str = "py3-none") -> str:
    links = [f'<a href="/whl/nightly/{package}-{v}-{tags}-macosx_14_0_arm64.whl#sha256=0">x</a>' for v in versions]
    # Builds for other platforms and Python versions must not count.
    links.append(f'<a href="/whl/nightly/{package}-{versions[-1]}-cp311-cp311-macosx_14_0_arm64.whl">x</a>')
    links.append(f'<a href="/whl/nightly/{package}-9.9.9.dev20991231-{tags}-manylinux_2_28_x86_64.whl">x</a>')
    return "\n".join(links)


PAGES = {
    "torch": _page("torch", "2.16.0.dev20261013", "2.17.0.dev20261209", "2.17.0.dev20261210", tags="cp312-cp312"),
    "torchvision": _page("torchvision", "0.30.0.dev20261209", "0.30.0.dev20261210"),
    # 20261210 is missing for torchaudio, so the newest complete date is 20261209.
    "torchaudio": _page("torchaudio", "2.11.0.dev20261013", "2.11.0.dev20261209"),
}
PINS = {"torch": "2.17.0.dev20261209", "torchvision": "0.30.0.dev20261209", "torchaudio": "2.11.0.dev20261209"}


def test_installer_pins_are_three_exact_nightlies_of_one_date() -> None:
    text = tool.INSTALLER.read_text(encoding="utf-8")
    pins = tool.parse_pins(text)
    assert set(pins) == set(tool.PACKAGES)
    assert tool.parse_index_url(text).startswith("https://download.pytorch.org/whl/nightly/")


@pytest.mark.parametrize(
    "line",
    [
        'TORCH_PINS="torch==2.17.0.dev20261210 torchvision==0.30.0.dev20261209 torchaudio==2.11.0.dev20261210"',
        'TORCH_PINS="torch==2.17.0.dev20261210 torchvision==0.30.0.dev20261210"',
        'TORCH_PINS="torch>=2.17 torchvision==0.30.0.dev20261210 torchaudio==2.11.0.dev20261210"',
    ],
)
def test_parse_pins_rejects_mixed_dates_missing_packages_and_ranges(line: str) -> None:
    with pytest.raises(ValueError):
        tool.parse_pins(line)


def test_newest_complete_needs_every_package() -> None:
    builds = tool.available_builds(PAGES)
    assert tool.newest_complete(builds) == ("20261209", PINS)


def test_current_pins_stay() -> None:
    builds = tool.available_builds(PAGES)
    assert tool.decide(PINS, builds, dt.date(2026, 12, 20), max_age_days=35) is None


def test_old_pins_move_before_they_expire() -> None:
    builds = tool.available_builds(PAGES)
    old = {"torch": "2.16.0.dev20261013", "torchvision": "0.30.0.dev20261013", "torchaudio": "2.11.0.dev20261013"}
    reason, date, new = tool.decide(old, builds, dt.date(2026, 11, 30), max_age_days=35)
    # torchvision 20261013 is gone, which is reported before the age.
    assert "torchvision==0.30.0.dev20261013" in reason
    assert (date, new) == ("20261209", PINS)


def test_age_alone_triggers_an_update() -> None:
    pages = dict(PAGES, torchvision=_page("torchvision", "0.30.0.dev20261013", "0.30.0.dev20261209"))
    builds = tool.available_builds(pages)
    old = {"torch": "2.16.0.dev20261013", "torchvision": "0.30.0.dev20261013", "torchaudio": "2.11.0.dev20261013"}
    reason, date, _ = tool.decide(old, builds, dt.date(2026, 12, 1), max_age_days=35)
    assert "days old" in reason and date == "20261209"


def test_no_newer_complete_date_is_an_error() -> None:
    builds = tool.available_builds(PAGES)
    gone = {"torch": "2.17.0.dev20261209", "torchvision": "0.30.0.dev20261209", "torchaudio": "2.11.0.dev20261208"}
    with pytest.raises(RuntimeError):
        tool.decide(gone, builds, dt.date(2026, 12, 20), max_age_days=35)


def test_write_replaces_only_the_pins(tmp_path, monkeypatch) -> None:
    installer = tmp_path / "install-macos.sh"
    installer.write_text(
        'TORCH_INDEX_URL="https://download.pytorch.org/whl/nightly/cpu"\n'
        'TORCH_PINS="torch==2.16.0.dev20261013 torchvision==0.30.0.dev20261013 torchaudio==2.11.0.dev20261013"\n'
        "echo unchanged\n",
        encoding="utf-8",
    )
    monkeypatch.setattr(tool, "_fetch", lambda url: PAGES[url.rstrip("/").rsplit("/", 1)[1]])
    monkeypatch.delenv("GITHUB_OUTPUT", raising=False)
    assert tool.main(["--installer", str(installer), "--write"]) == 0
    assert installer.read_text(encoding="utf-8").splitlines() == [
        'TORCH_INDEX_URL="https://download.pytorch.org/whl/nightly/cpu"',
        'TORCH_PINS="torch==2.17.0.dev20261209 torchvision==0.30.0.dev20261209 torchaudio==2.11.0.dev20261209"',
        "echo unchanged",
    ]
