import pytest
from app.security_fleet_models import NoteInput, image_repository
from app.security_fleet_notes import matches, subject_notes
from pydantic import ValidationError

FACT = "Only the application container connects to this database."


@pytest.mark.parametrize(
    "ref, repository",
    [
        ("postgres:17", "docker.io/library/postgres"),
        ("library/postgres", "docker.io/library/postgres"),
        ("docker.io/postgres:17", "docker.io/library/postgres"),
        ("index.docker.io/library/postgres@sha256:" + "a" * 64, "docker.io/library/postgres"),
        ("bitnami/redis:7", "docker.io/bitnami/redis"),
        ("registry.example.org:5000/team/app:1.2", "registry.example.org:5000/team/app"),
        ("localhost/app", "localhost/app"),
        ("Registry.Example.ORG/App", "registry.example.org/app"),
        (None, None),
        ("", None),
    ],
)
def test_image_repository(ref, repository):
    assert image_repository(ref) == repository


def test_note_scope_is_normalised_and_blank_fields_are_unset():
    note = NoteInput(host=" App01.Example.ORG ", image="postgres:17", group_name="", compose_project=" ", fact=FACT)
    assert (note.host, note.image, note.group_name, note.compose_project) == (
        "app01.example.org",
        "docker.io/library/postgres",
        None,
        None,
    )


@pytest.mark.parametrize(
    "fields, message",
    [
        ({}, "Set a host"),
        ({"compose_service": "db"}, "Set a host"),
        ({"group_name": "cluster"}, "both its name and its value"),
        ({"host": "a.example.org", "group_value": "cluster-a"}, "both its name and its value"),
        ({"host": "a.example.org", "compose_service": "db"}, "needs its compose project"),
        ({"host": "not a host"}, "hostname"),
    ],
)
def test_incoherent_scope_is_rejected(fields, message):
    with pytest.raises(ValidationError, match=message):
        NoteInput(fact=FACT, **fields)


def test_short_fact_is_rejected():
    with pytest.raises(ValidationError):
        NoteInput(host="a.example.org", fact="   too short   ")


def note(note_id=1, **fields):
    row = {f: None for f in ("host_key", "group_name", "group_value", "compose_project", "compose_service", "image")}
    return {**row, **fields, "id": note_id, "fact": FACT}


HOST = {"key": "a.example.org", "groups": {"cluster": "cluster-a"}}
DB = {"compose_project": "app", "compose_service": "db", "image_ref": "postgres:17"}


def test_note_matching():
    assert matches(note(host_key="a.example.org"), HOST, None)
    assert matches(note(host_key="a.example.org"), HOST, DB)
    assert not matches(note(host_key="b.example.org"), HOST, DB)
    assert matches(note(group_name="cluster", group_value="cluster-a"), HOST, None)
    assert not matches(note(group_name="cluster", group_value="cluster-b"), HOST, None)
    assert not matches(note(group_name="system", group_value="cluster-a"), HOST, None)
    assert matches(note(compose_project="app", compose_service="db"), HOST, DB)
    assert not matches(note(compose_project="app", compose_service="web"), HOST, DB)
    assert matches(note(image="docker.io/library/postgres"), HOST, DB)
    assert not matches(note(image="docker.io/library/redis"), HOST, DB)
    # A note that scopes containers never applies to the host's own packages.
    assert not matches(note(compose_project="app"), HOST, None)
    assert matches(note(host_key="a.example.org", compose_project="app"), HOST, DB)
    assert not matches(note(host_key="b.example.org", compose_project="app"), HOST, DB)


def test_subject_notes_name_the_hosts_each_note_matched():
    other = {"key": "b.example.org", "groups": {}, "containers": [{**DB, "compose_project": "other"}]}
    subjects = [
        {"kind": "image", "key": "sha256:x", "hosts": [{**HOST, "containers": [DB]}, other]},
        {"kind": "host", "key": "b.example.org", "hosts": [{**other, "containers": []}]},
    ]
    notes = [
        note(1, compose_project="app"),
        note(2, image="docker.io/library/postgres"),
        note(3, host_key="b.example.org"),
        note(4, host_key="c.example.org"),
    ]
    assert subject_notes(notes, subjects) == [
        {"id": 1, "fact": FACT, "scope": {"compose_project": "app"}, "hosts": ["a.example.org"]},
        {
            "id": 2,
            "fact": FACT,
            "scope": {"image": "docker.io/library/postgres"},
            "hosts": ["a.example.org", "b.example.org"],
        },
        {"id": 3, "fact": FACT, "scope": {"host_key": "b.example.org"}, "hosts": ["b.example.org"]},
    ]


def test_task_lists_each_note_once_and_assessments_refer_to_it():
    import json

    from app.security_fleet_assess import SNAPSHOT, _task

    shared = {"id": 7, "fact": FACT, "scope": {"compose_project": "app"}, "hosts": ["a.example.org"]}

    def evidence(advisory):
        return {
            "advisory_id": advisory,
            "package": "postgresql",
            "installed_version": "17.6",
            "known_exploited": False,
            "advisory": {"title": None, "description": None},
            "answers": [],
            "notes": [shared],
            "subjects": [],
        }

    snapshot = json.loads(
        _task(None, [(1, evidence("CVE-2026-0001")), (2, evidence("CVE-2026-0002"))]).split(SNAPSHOT)[1]
    )
    assert snapshot["notes"] == [{"id": 7, "fact": FACT, "scope": {"compose_project": "app"}}]
    assert [a["notes"] for a in snapshot["assessments"]] == [[{"id": 7, "hosts": ["a.example.org"]}]] * 2
