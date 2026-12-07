"""Validate and normalize released V2 shell automation observations."""


def require_fields(row, expected):
    for field, wanted in expected.items():
        if field not in row or row[field] != wanted:
            raise RuntimeError(f"Automation {field}: expected {wanted!r}, got {row.get(field)!r}")


def timestamp(value, field):
    if type(value) is not int or value <= 0:
        raise RuntimeError(f"Automation {field} is not an epoch-millisecond timestamp: {value!r}")
    return value


def check_row(row, *, row_id, owner, workspace, spec, status, run_count):
    required = {"id", "name", "projectID", "sessionID", "directory", "trigger", "tz", "action", "status", "runCount", "time"}
    optional = {"nextDueAt", "lastRunAt", "lastOutcome", "lastOutput"}
    if not isinstance(row, dict) or not required <= row.keys() or row.keys() - required - optional:
        fields = sorted(row) if isinstance(row, dict) else type(row).__name__
        raise RuntimeError(f"Unexpected automation row fields: {fields}")

    identifier = row["id"]
    if not isinstance(identifier, str) or not identifier.startswith("aut_") or len(identifier) <= 4:
        raise RuntimeError(f"Unexpected automation identifier: {identifier!r}")
    require_fields(row, {
        "id": identifier if row_id is None else row_id,
        "name": spec["name"],
        "projectID": owner["projectID"],
        "sessionID": owner["id"],
        "directory": str(workspace),
        "trigger": spec["trigger"],
        "tz": spec["trigger"]["tz"],
        "action": spec["action"],
        "status": status,
        "runCount": run_count,
    })
    if owner["id"] != spec["sessionID"] or owner["location"]["directory"] != str(workspace):
        raise RuntimeError("Automation owner does not match the creating session and workspace")
    if type(row["runCount"]) is not int or run_count < 0:
        raise RuntimeError(f"Unexpected automation run count: {row['runCount']!r}")

    times = row["time"]
    if not isinstance(times, dict) or times.keys() != {"created", "updated"}:
        raise RuntimeError(f"Unexpected automation time fields: {times!r}")
    created = timestamp(times["created"], "time.created")
    updated = timestamp(times["updated"], "time.updated")
    if created > updated:
        raise RuntimeError("Automation was updated before it was created")

    if status == "done":
        if "nextDueAt" in row:
            raise RuntimeError("Completed automation still has a due time")
    elif timestamp(row.get("nextDueAt"), "nextDueAt") <= created:
        raise RuntimeError("Automation is due at or before its creation time")

    if run_count == 0:
        if {"lastRunAt", "lastOutcome", "lastOutput"} & row.keys():
            raise RuntimeError("Unrun automation already exposes a run result")
    else:
        ran = timestamp(row.get("lastRunAt"), "lastRunAt")
        if not created <= ran <= updated:
            raise RuntimeError("Automation run time lies outside the row lifetime")
        if "lastOutcome" in row or "lastOutput" in row:
            if row.get("lastOutcome") != "fired" or not isinstance(row.get("lastOutput"), str):
                raise RuntimeError(f"Unexpected automation result: {row.get('lastOutcome')!r}, {row.get('lastOutput')!r}")


def check_fired(row, workspace, filename, marker, *, expected_due=None):
    require_fields(row, {"runCount": 1, "lastOutcome": "fired", "lastOutput": f"Exit code: 0\n{marker}\n"})
    ran = timestamp(row.get("lastRunAt"), "lastRunAt")
    if expected_due is not None and ran < expected_due:
        raise RuntimeError(f"Automation fired before its due time: {ran} < {expected_due}")
    output = workspace / filename
    expected = f"{marker}\n".encode()
    if not output.is_file() or output.is_symlink() or output.read_bytes() != expected:
        raise RuntimeError(f"Automation did not write exactly one marker line to {filename}")


def normalize_row(row, label, owner_label, *, scope="primary"):
    normalized = {
        **row,
        "id": f"<automation:{label}>",
        "sessionID": f"<session:{owner_label}>",
        "projectID": f"<project:{scope}>",
        "directory": f"<workspace:{scope}>",
        "time": {"created": "<created>", "updated": "<updated>"},
    }
    if row["trigger"]["type"] == "at":
        normalized["trigger"] = {**row["trigger"], "at": "<scheduled-at>"}
    for field, placeholder in (("nextDueAt", "<next-due>"), ("lastRunAt", "<last-run>")):
        if field in row:
            normalized[field] = placeholder
    return normalized
