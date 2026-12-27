"""Versioned functional checks for two SQL tasks in the synthetic coding replay."""

import re
import sqlite3

# These follow-ups reuse the conversation history of the two reviewed coding scenarios.
CURSOR = "cursor-page-v1"
PARTS = "upload-parts-v1"
QUERY_FORMAT = (
    " Beginne mit SELECT. Nutze nur die angegebene Tabelle, keine SQL-Funktionen und keine weiteren Anweisungen."
)
PROMPTS = {
    CURSOR: (
        f"Aufgabe {CURSOR}. Implementiere ausschließlich die SQLite-Leseabfrage für die nächste Cursor-Seite. "
        "Die Tabelle events(tenant_id TEXT, project_id INTEGER, created_at INTEGER, id INTEGER) enthält Events. "
        "Beschränke die Zeilen auf :tenant und :project. Gib nur die Spalte id zurück, absteigend nach "
        "created_at, dann id. Berücksichtige nur Schlüssel strikt nach dem bisherigen Cursor "
        "(:time, :id) in dieser absteigenden Reihenfolge. Begrenze das Ergebnis auf :limit Zeilen. "
        "Antworte mit genau einer SELECT-Abfrage mit den genannten benannten Parametern, ohne Erklärung." + QUERY_FORMAT
    ),
    PARTS: (
        f"Aufgabe {PARTS}. Implementiere ausschließlich die SQLite-Leseabfrage für den Resume-Endpunkt. Die Tabelle "
        "upload_parts(session_id TEXT, part_number INTEGER, byte_size INTEGER, sha256 TEXT) enthält nur "
        "gespeicherte Parts. Gib für :session die Spalten part_number, byte_size und sha256 in dieser "
        "Reihenfolge aus, aufsteigend nach part_number. Lücken bleiben erhalten. Liefere bei unbekannter "
        "Session keine Zeilen. Antworte mit genau einer SELECT-Abfrage mit dem genannten benannten "
        "Parameter, ohne Erklärung." + QUERY_FORMAT
    ),
}
SCHEMAS = {
    CURSOR: "CREATE TABLE events(tenant_id TEXT, project_id INTEGER, created_at INTEGER, id INTEGER)",
    PARTS: "CREATE TABLE upload_parts(session_id TEXT, part_number INTEGER, byte_size INTEGER, sha256 TEXT)",
}
TABLES = {CURSOR: "events", PARTS: "upload_parts"}
# Table contents, bound inputs, and the complete ordered result form one independent test.
CASES = {
    CURSOR: (
        (
            [("a", 1, 12, 8), ("a", 1, 12, 6), ("a", 1, 11, 9), ("a", 1, 12, 4), ("a", 1, 10, 7)],
            {"tenant": "a", "project": 1, "time": 12, "id": 8, "limit": 2},
            [(6,), (4,)],
        ),
        (
            [("b", 9, 3, 5), ("a", 9, 3, 7), ("a", 8, 3, 9), ("a", 9, 2, 8)],
            {"tenant": "a", "project": 9, "time": 4, "id": 1, "limit": 6},
            [(7,), (8,)],
        ),
        ([("b", 1, 5, 2), ("b", 1, 6, 1)], {"tenant": "b", "project": 1, "time": 5, "id": 2, "limit": 3}, []),
    ),
    PARTS: (
        ([("a", 7, 12, "ab"), ("a", 2, 24, "cd"), ("b", 1, 6, "ef")], {"session": "a"}, [(2, 24, "cd"), (7, 12, "ab")]),
        ([("c", 1, 0, "aa"), ("b", 1, 20, "bc"), ("b", 6, 0, "de")], {"session": "b"}, [(1, 20, "bc"), (6, 0, "de")]),
        ([("a", 1, 1, "00")], {"session": "missing"}, []),
    ),
}


def workload_checks(snapshot):
    """Match only the exact, reviewed final user instructions of a synthetic chat replay."""
    if snapshot.get("provenance") != "synthetic":
        return {}
    checks = {}
    for entry in snapshot.get("requests", ()):
        messages = entry["body"].get("messages") or []
        if not messages or entry.get("operation", "chat/completions") != "chat/completions":
            continue
        for task, prompt in PROMPTS.items():
            if messages[-1] == {"role": "user", "content": prompt}:
                checks[str(entry["source_log_id"])] = task
    return checks


def _passes(task, statement, case):
    rows, parameters, expected = case
    table = TABLES[task]
    connection = sqlite3.connect(":memory:")
    try:
        connection.execute(SCHEMAS[task])
        connection.executemany(f"INSERT INTO {table} VALUES (?, ?, ?, ?)", rows)
        connection.execute("PRAGMA temp_store=MEMORY")
        connection.execute("PRAGMA query_only=ON")

        # No writes, functions, schema inspection, recursive queries, other databases or files.
        def authorize(action, name, column, database, origin):
            if action == sqlite3.SQLITE_SELECT or (
                action == sqlite3.SQLITE_READ and name == table and database == "main" and origin is None
            ):
                return sqlite3.SQLITE_OK
            return sqlite3.SQLITE_DENY

        connection.set_authorizer(authorize)
        for limit, value in (
            (sqlite3.SQLITE_LIMIT_LENGTH, 4096),
            (sqlite3.SQLITE_LIMIT_SQL_LENGTH, 4096),
            (sqlite3.SQLITE_LIMIT_EXPR_DEPTH, 24),
            (sqlite3.SQLITE_LIMIT_COLUMN, 16),
            (sqlite3.SQLITE_LIMIT_COMPOUND_SELECT, 2),
            (sqlite3.SQLITE_LIMIT_VDBE_OP, 500),
            (sqlite3.SQLITE_LIMIT_VARIABLE_NUMBER, 8),
        ):
            connection.setlimit(limit, value)
        # Bound joins/sorts as well as result rows. sqlite3.execute accepts exactly one statement.
        connection.set_progress_handler(lambda: 1, 5000)
        cursor = connection.execute(statement, parameters)
        columns = 1 if task == CURSOR else 3
        return len(cursor.description) == columns and cursor.fetchmany(len(expected) + 1) == expected
    except (sqlite3.Error, MemoryError, UnicodeError, ValueError):
        return False
    finally:
        connection.close()


def check_answer(task, output):
    """Evaluate the visible answer after measurement. Never persist SQL, provider text, or test data."""
    statement = ""
    if isinstance(output, str) and len(output) <= 4096:
        statement = output.strip()
        fence = re.fullmatch(r"```(?:sql|sqlite)?[ \t]*\r?\n(.+?)\r?\n```", statement, re.I | re.S)
        if fence:
            statement = fence[1].strip()
    query = re.match(r"SELECT\b", statement, re.I)
    return {"task": task, "cases": [bool(query) and _passes(task, statement, case) for case in CASES[task]]}


def comparison_issues(candidate, baseline, trials, references):
    """Each recorded pass must hold for the same task and case in the candidate."""
    required = baseline["configuration"].get("workload", {}).get("coding_checks", {})
    trial_required = candidate["configuration"].get("workload", {}).get("coding_checks", {})
    if (
        not required
        and not trial_required
        and not any("coding_check" in row for row in (*trials.values(), *references.values()))
    ):
        return []
    missing = "Comparable functional coding test results are missing"
    if not isinstance(required, dict) or not required or required != trial_required:
        return [missing]
    regressions = 0
    observed = set()
    for source, original in references.items():
        task = required.get(str(source))
        before, after = original.get("coding_check"), trials[source].get("coding_check")
        if task is None and before is None and after is None:
            continue
        if not isinstance(task, str) or task not in CASES:
            return [missing]
        for record in (before, after):
            if not isinstance(record, dict) or record.get("task") != task:
                return [missing]
            outcomes = record.get("cases")
            if (
                not isinstance(outcomes, list)
                or len(outcomes) != len(CASES[task])
                or any(type(v) is not bool for v in outcomes)
            ):
                return [missing]
        observed.add(str(source))
        regressions += sum(passed and not now for passed, now in zip(before["cases"], after["cases"]))
    if observed != required.keys():
        return [missing]
    if regressions:
        noun = "case" if regressions == 1 else "cases"
        return [f"{regressions} previously passing functional coding test {noun} failed"]
    return []
