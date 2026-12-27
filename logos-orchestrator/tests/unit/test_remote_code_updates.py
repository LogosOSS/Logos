from datetime import datetime, timezone

from logos import remote_code_updates as updates
from logos.notifications import remote_code

OLD = "a" * 40
NEW = "b" * 40


def _entry(model, provider_id, commit=OLD):
    return {"model_name": model, "provider_id": provider_id, "commit": commit}


def _names(provider_id):
    return f"worker-{provider_id}"


async def _run(entries, latest, rejected=None):
    sent = []

    async def _latest(model):
        return latest.get(model)

    async def _emit(**kwargs):
        sent.append(kwargs)
        return True

    count = await updates.check_for_newer_commits(_names, _latest, _emit, entries, rejected or {})
    return count, sent


async def test_a_newer_commit_is_announced_once_per_model_to_the_logos_admins():
    count, sent = await _run([_entry("acme/a", 2), _entry("acme/a", 1)], {"acme/a": NEW})

    assert count == 1
    notice = sent[0]
    assert notice["notification_type"] == "trust_remote_code_update"
    assert notice["targets"] == [{"kind": "role", "role": "logos_admin"}]
    assert notice["payload"] == {
        "provider_id": 1,
        "node": "worker-1",
        "model": "acme/a",
        "pinned": OLD,
        "latest": NEW,
    }
    assert notice["event_key"] == f"trust-remote-code-update:acme/a:{NEW}"
    assert OLD[:12] in notice["body"] and NEW[:12] in notice["body"]


async def test_nothing_is_announced_when_the_pinned_commit_is_the_newest_or_the_hub_cannot_say():
    count, sent = await _run([_entry("acme/a", 1, NEW), _entry("acme/b", 1)], {"acme/a": NEW})

    assert (count, sent) == (0, [])


async def test_the_worker_named_is_one_that_is_behind():
    count, sent = await _run([_entry("acme/a", 1, NEW), _entry("acme/a", 3)], {"acme/a": NEW})

    assert count == 1 and sent[0]["payload"]["provider_id"] == 3


async def test_a_commit_an_admin_declined_is_not_announced_but_a_later_one_is():
    entries = [_entry("acme/a", 1)]

    assert await _run(entries, {"acme/a": NEW}, {"acme/a": NEW}) == (0, [])
    count, sent = await _run(entries, {"acme/a": NEW}, {"acme/a": "c" * 40})
    assert count == 1 and sent[0]["payload"]["latest"] == NEW


async def test_a_notice_that_was_not_delivered_is_not_counted():
    async def _latest(model):
        return NEW

    async def _emit(**kwargs):
        return False

    assert await updates.check_for_newer_commits(_names, _latest, _emit, [_entry("acme/a", 1)], {}) == 0


def test_the_next_check_is_at_six_in_the_morning_of_the_maintenance_timezone(monkeypatch):
    monkeypatch.setenv("LOGOS_MAINTENANCE_TIMEZONE", "Europe/Berlin")
    # 04:00 UTC is 05:00 in Berlin in winter: one hour to go.
    assert updates.seconds_until_next_check(datetime(2026, 12, 12, 4, 0, tzinfo=timezone.utc)) == 3600
    # Just after 06:00 Berlin time: almost a full day.
    assert updates.seconds_until_next_check(datetime(2026, 12, 12, 5, 1, tzinfo=timezone.utc)) == 24 * 3600 - 60


def test_the_wait_across_a_change_of_summer_time_is_measured_in_real_hours(monkeypatch):
    monkeypatch.setenv("LOGOS_MAINTENANCE_TIMEZONE", "Europe/Berlin")
    # 06:00 on 28 March is the last time before the clocks go forward: the next 06:00 is 23 hours away.
    assert updates.seconds_until_next_check(datetime(2026, 3, 28, 5, 0, tzinfo=timezone.utc)) == 23 * 3600
    # And back in October it is 25.
    assert updates.seconds_until_next_check(datetime(2026, 10, 24, 4, 0, tzinfo=timezone.utc)) == 25 * 3600


def test_only_flagged_and_pinned_rows_are_checked(monkeypatch):
    class _DB:
        def __enter__(self):
            return self

        def __exit__(self, *exc):
            return False

        def remote_code_entries(self):
            return [
                {
                    "provider_id": 1,
                    "model_name": "m",
                    "capability": {},
                    "overrides": {"extra_args": ["--trust-remote-code", f"--revision={OLD}", f"--code-revision={OLD}"]},
                },
                {
                    "provider_id": 3,
                    "model_name": "m",
                    "capability": {},
                    "overrides": {"extra_args": ["--trust-remote-code", f"--revision={OLD}"]},
                },
                {
                    "provider_id": 2,
                    "model_name": "m",
                    "capability": {},
                    "overrides": {"extra_args": ["--trust-remote-code"]},
                },
            ]

    monkeypatch.setattr(updates, "DBManager", lambda: _DB())

    assert [(e["provider_id"], e["commit"]) for e in updates._approved_entries()] == [(1, OLD)]


class _Response:
    def __init__(self, status, body):
        self.status_code, self._body = status, body

    def json(self):
        return self._body


class _Client:
    def __init__(self, response=None, error=None):
        self.response, self.error, self.urls = response, error, []

    async def get(self, url, timeout):
        self.urls.append(url)
        if self.error:
            raise self.error
        return self.response


async def test_the_hub_answer_is_read_and_anything_else_is_no_answer():
    ok = _Client(_Response(200, {"sha": NEW}))
    assert await updates.fetch_latest_commit(ok, "acme/a") == NEW
    assert ok.urls == ["https://huggingface.co/api/models/acme/a"]
    assert await updates.fetch_latest_commit(_Client(_Response(401, {})), "acme/a") is None
    assert await updates.fetch_latest_commit(_Client(_Response(200, {"sha": "main"})), "acme/a") is None
    assert await updates.fetch_latest_commit(_Client(error=RuntimeError("offline")), "acme/a") is None
    assert await updates.fetch_latest_commit(_Client(_Response(200, {"sha": NEW})), "bad\x00name") is None


def test_an_approval_moves_to_a_newer_commit_only_from_the_commit_it_replaces():
    entry = {
        "capability": {},
        "overrides": {"extra_args": ["--trust-remote-code", f"--revision={OLD}", f"--code-revision={OLD}"]},
    }
    moved = remote_code.with_remote_code(entry, True, NEW, replacing=OLD)
    assert remote_code.pinned_commit(moved) == NEW and remote_code.entry_allows_remote_code(moved)
    assert remote_code.with_remote_code(entry, True, NEW) is None
    assert remote_code.with_remote_code(entry, True, NEW, replacing="c" * 40) is None
