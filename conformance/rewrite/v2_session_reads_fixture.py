#!/usr/bin/env python3
"""Compare the V2 session list, detail, and active routes with pinned OpenCode."""

import argparse
import base64
from contextlib import closing
from copy import deepcopy
import http.client
import json
from pathlib import Path
import re
import sqlite3
import sys
import tempfile

sys.dont_write_bytecode = True
from released_process_fixture import isolated_environment
from v2_bootstrap_fixture import (
    CHALLENGE, DIRECTORY, HOST, LOCATION, UNAUTHORIZED, credential, git, initialize_repository,
    location_body, prepare, query, request, server,
)
from v2_daemon import select_daemon


SESSION = "/api/session"
ACTIVE = SESSION + "/active"
IMPORT = "/api/experimental/session/import"
TIMESTAMP = 1_730_000_000_000
BASIC = f"Basic {credential()}"


def response(body, status=200):
    return {"status": status, "media_type": "application/json", "body": body}


AUTH_REQUIRED = {
    **response(UNAUTHORIZED, 401), "www_authenticate": CHALLENGE,
    "wire_body": json.dumps(UNAUTHORIZED, separators=(",", ":")),
}
INVALID_CURSOR = response({"_tag": "InvalidCursorError", "message": "Invalid cursor"}, 400)
UNKNOWN_ERROR = response({
    "_tag": "UnknownError", "message": "Server failed to handle the request. Check server logs for details.",
    "ref": "<error-ref>",
}, 500)


def invalid(field, message, kind="Query"):
    return response({
        "_tag": "InvalidRequestError", "message": f'{message}\n  at ["{field}"]', "kind": kind,
    }, 400)


def missing(session_id):
    return response({
        "_tag": "SessionNotFoundError", "sessionID": session_id, "message": f"Session not found: {session_id}",
    }, 404)


def session(suffix, title, project, directory, updated, *, subpath=None, parent=None, archived=None, rich=False):
    info = {
        "id": f"ses_session_reads_{suffix}", "projectID": project,
        "cost": 0, "tokens": {"input": 0, "output": 0, "reasoning": 0, "cache": {"read": 0, "write": 0}},
        "time": {"created": TIMESTAMP - updated, "updated": TIMESTAMP + updated},
        "title": title, "location": {"directory": str(directory)},
    }
    if subpath is not None:
        info["subpath"] = subpath
    if parent is not None:
        info["parentID"] = parent
    if archived is not None:
        info["time"]["archived"] = TIMESTAMP + archived
    if rich:
        info.update({
            "agent": "fixture-agent", "model": {"id": "fixture-model", "providerID": "fixture-provider", "variant": "default"},
            "cost": 1.25, "tokens": {"input": 2, "output": 3, "reasoning": 4, "cache": {"read": 5, "write": 6}},
        })
    return info


def stock_import(port, rows, database):
    with closing(http.client.HTTPConnection(HOST, port, timeout=5)) as conn:
        for row in rows:
            payload = {"info": row, "messages": [], "location": row["location"]}
            conn.request("POST", IMPORT, json.dumps(payload), {
                "Authorization": BASIC, "Accept": "application/json", "Content-Type": "application/json",
            })
            reply = conn.getresponse()
            body = reply.read()
            if reply.status != 200 or json.loads(body).get("data", {}).get("id") != row["id"]:
                raise ValueError(f"stock import of {row['id']} returned status {reply.status}: {body!r}")
    # Import records the wall clock. Pin the one rewritten field to exercise
    # deterministic timestamp ties across processes and across both stores.
    with closing(sqlite3.connect(database.as_uri() + "?mode=rw", uri=True)) as db, db:
        result = db.executemany(
            "UPDATE session_v2 SET time_updated = ? WHERE id = ?",
            [(row["time"]["updated"], row["id"]) for row in rows],
        )
        if result.rowcount != len(rows):
            raise ValueError(f"expected to pin {len(rows)} imported sessions, updated {result.rowcount}")


def candidate_seed(database, rows):
    # Meet the Go schema through its persisted representation. The V2 read
    # candidate does not expose the stock import route in this slice.
    with closing(sqlite3.connect(database.as_uri() + "?mode=rw", uri=True)) as db, db:
        db.execute("PRAGMA foreign_keys = ON")
        for row in rows:
            tokens = row["tokens"]
            model = row.get("model", {})
            db.execute("""
                INSERT INTO session (
                    id, project_id, slug, directory, path, parent_id, title, agent, model_id, provider_id,
                    cost, tokens_input, tokens_output, tokens_reasoning, tokens_cache_read, tokens_cache_write,
                    time_created, time_updated, time_archived
                ) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
            """, (
                row["id"], row["projectID"], row["id"], row["location"]["directory"], row.get("subpath"),
                row.get("parentID"), row["title"], row.get("agent"), model.get("id"), model.get("providerID"),
                row["cost"], tokens["input"], tokens["output"], tokens["reasoning"],
                tokens["cache"]["read"], tokens["cache"]["write"], row["time"]["created"],
                row["time"]["updated"], row["time"].get("archived"),
            ))


def decode_token(token):
    if token is None:
        return None
    if not isinstance(token, str) or not re.fullmatch(r"[A-Za-z0-9_-]+", token):
        raise ValueError(f"cursor is not unpadded Base64URL: {token!r}")
    return json.loads(base64.urlsafe_b64decode(token + "=" * (-len(token) % 4)))


def encode_token(data):
    return base64.urlsafe_b64encode(json.dumps(data, separators=(",", ":")).encode()).decode().rstrip("=")


def page_body(rows, cursor_scope):
    cursors = dict.fromkeys(("previous", "next"))
    if rows:
        for direction, row in (("previous", rows[0]), ("next", rows[-1])):
            cursors[direction] = {
                **cursor_scope,
                "anchor": {"id": row["id"], "time": row["time"]["updated"], "direction": direction},
            }
    return {"data": rows, "cursor": cursors}


def normalize_paths(value, fixture):
    if isinstance(value, dict):
        return {name: normalize_paths(item, fixture) for name, item in value.items()}
    if isinstance(value, list):
        return [normalize_paths(item, fixture) for item in value]
    if isinstance(value, str):
        return value.replace(str(fixture), "<fixture>")
    return value


def difference(actual, expected, path=""):
    if isinstance(actual, dict) and isinstance(expected, dict):
        if actual.keys() != expected.keys():
            return f"{path or 'response'} has keys {list(actual)}, expected {list(expected)}"
        for key in expected:
            if (result := difference(actual[key], expected[key], f"{path}.{key}")) is not None:
                return result
    elif isinstance(actual, list) and isinstance(expected, list):
        if len(actual) != len(expected):
            return f"{path} has {len(actual)} entries, expected {len(expected)}"
        for i, (left, right) in enumerate(zip(actual, expected)):
            if (result := difference(left, right, f"{path}[{i}]")) is not None:
                return result
    elif actual != expected or isinstance(actual, bool) != isinstance(expected, bool):
        return f"{path} is {actual!r}, expected {expected!r}"
    return None


def collect(daemon, state):
    env = isolated_environment(state)
    workspace, _, _, _, plain, _, root_id = prepare(state, env)
    alternate = state / "independent Git workspace"
    initialize_repository(alternate, env)
    git(alternate, env, "commit", "--quiet", "--amend", "--allow-empty", "-m", "V2 Session Fixture")
    alternate_id = git(alternate, env, "rev-parse", "HEAD")
    nested = alternate / "nested + λ"
    nested.mkdir()
    root = session("root", "Alpha 31", root_id, workspace, 30)
    archive = session("archive", "alpha 21", root_id, workspace, 30, archived=99)
    child = session("child", "Alpha 11 — Ä[*]?", alternate_id, nested, 40, subpath=nested.name, rich=True)
    leaf = session(
        "leaf", "alpha 01", alternate_id, nested, 30, subpath=nested.name,
        parent=child["id"],
    )
    beta = session("beta", "Beta", alternate_id, alternate, 50)
    beta.update({"agent": "", "model": {"id": "", "providerID": "", "variant": "default"}})
    filler = [session(f"bulk_{i:02}", f"Bulk {i:02}", root_id, workspace, i + 100) for i in range(53)]
    # Insert the ties out of their expected result order.
    seeded = [beta, archive, child, root, leaf, *filler]
    alpha_desc = [child, root, leaf, archive]
    descending = [*reversed(filler), beta, *alpha_desc]
    observations = {}
    failures = []

    def record(label, path, expected, *, auth=BASIC, pairs=()):
        actual = request(port, query(path, pairs) if pairs else path, auth)
        observed = deepcopy(actual)
        body = observed.get("body")
        if isinstance(body, dict):
            cursors = body.get("cursor")
            if isinstance(cursors, dict):
                try:
                    body["cursor"] = {direction: decode_token(token) for direction, token in cursors.items()}
                except ValueError as error:
                    failures.append(f"{label}: {error}")
            if body.get("_tag") == "UnknownError" and re.fullmatch(r"err_[a-f0-9]{8}", str(body.get("ref"))):
                body["ref"] = "<error-ref>"
        observations[label] = normalize_paths(observed, state)
        result = difference(observations[label], normalize_paths(expected, state))
        if result is not None:
            failures.append(f"{label}: {result}")
        return actual

    def page(label, rows, pairs=(), cursor_scope=None, *, path=SESSION):
        actual = record(label, path, response(page_body(rows, cursor_scope or {})), pairs=pairs)
        body = actual.get("body")
        cursor = body.get("cursor") if isinstance(body, dict) else None
        return cursor if isinstance(cursor, dict) else {}

    def turn(label, cursors, direction, rows, pairs=(), cursor_scope=None):
        token = cursors.get(direction)
        if isinstance(token, str):
            return page(label, rows, [("cursor", token), *pairs], cursor_scope)
        failures.append(f"{label}: missing {direction} source cursor")
        return {}

    with server(daemon, state, workspace, env) as (port, pid, ready):
        if ready["status"] != 200 or not isinstance(ready.get("body"), dict) or ready["body"].get("pid") != pid:
            raise ValueError(f"discovery did not confirm the launched daemon: {ready!r}")
        page("list-empty-before-seed", [])
        for label, path, pairs in (
            ("list", SESSION, ()), ("detail", f"{SESSION}/{root['id']}", ()), ("active", ACTIVE, ()),
            ("invalid-list", SESSION, [("limit", "no")]), ("invalid-detail", f"{SESSION}/invalid", ()),
        ):
            record(f"unauthenticated-{label}", path, AUTH_REQUIRED, auth=None, pairs=pairs)
        record("incorrect-password", SESSION, AUTH_REQUIRED, auth=f"Basic {credential(password='wrong')}")
        record("active-before-seed", ACTIVE, response({"data": {}}))
        for label, directory, project, checkout in (
            ("default", workspace, root_id, workspace),
            ("alternate", alternate, alternate_id, alternate),
            ("nested", nested, alternate_id, alternate),
        ):
            expected = response(location_body(directory, project, checkout, checkout))
            actual = record(f"location-{label}", LOCATION, expected, pairs=() if label == "default" else [(DIRECTORY, directory)])
            if actual != expected:
                return observations, failures

        if daemon.source == "pinned-release":
            stock_import(port, seeded, state / "data" / "opencode" / "opencode.db")
        else:
            candidate_seed(state / "data" / "opcode42" / "opcode42.db", seeded)

        page("list-default", descending[:50])
        page("list-trailing-slash", descending[:50], path=SESSION + "/")
        page("list-unbounded-above-200", descending, [("limit", "999999")])
        page("list-largest-safe-limit", descending, [("limit", "9007199254740991")])
        page("list-exponent-limit", descending[:1], [("limit", "1e0")])
        page("list-hex-limit", descending[:1], [("limit", "0x1")])
        first = page("list-first", descending[:2], [("limit", 2)])
        second = turn("list-cursor-only-defaults-to-50", first, "next", descending[2:52])
        tail = turn("list-short-tail", second, "next", descending[52:])
        turn("list-empty-after-tail", tail, "next", [])
        turn("list-empty-before-first", first, "previous", [])
        turn("list-previous-before-tail", tail, "previous", descending[2:52])
        turn("list-previous-with-limit", second, "previous", descending[:2], [("limit", 2)])

        scope = {"order": "desc", "search": "ALPHA"}
        first = page("list-descending-ties-first", alpha_desc[:2], [*scope.items(), ("limit", 2)], scope)
        second = turn("list-descending-ties-next", first, "next", alpha_desc[2:], [("limit", 2)], scope)
        turn("list-descending-ties-previous", second, "previous", alpha_desc[:2], [("limit", 2)], scope)
        turn("list-cursor-owns-order-and-filters", first, "next", alpha_desc[2:], [
            ("order", "asc"), ("search", "Beta"), ("archived", "true"), ("parentID", "null"),
            ("directory", str(plain)), ("project", root_id), ("subpath", "other"),
        ], scope)
        record("list-validates-query-before-cursor", SESSION, invalid("order", 'Expected "asc" | "desc"'),
               pairs=[("cursor", first.get("next", "garbage")), ("order", "invalid")])
        scope = {"order": "asc", "search": "alpha"}
        alpha_asc = list(reversed(alpha_desc))
        first = page("list-ascending-ties-first", alpha_asc[:2], [*scope.items(), ("limit", 2)], scope)
        second = turn("list-ascending-ties-next", first, "next", alpha_asc[2:], [("limit", 2)], scope)
        turn("list-ascending-ties-previous", second, "previous", alpha_asc[:2], [("limit", 2)], scope)
        turn("list-ascending-empty-after-tail", second, "next", [], cursor_scope=scope)
        turn("list-ascending-empty-before-first", first, "previous", [], cursor_scope=scope)

        filters = [
            ("search-wildcards", [child], {"search": "aLPhA 1_"}),
            ("search-percent-and-single-character", [leaf], {"search": "alpha%0_"}),
            ("search-unicode-and-literal-glob", [child], {"search": "ä[*]?"}),
            ("search-empty", descending[:50], {"search": ""}),
            ("search-no-match", [], {"search": "qqq"}),
            ("archived-only", [archive], {"archived": "true"}),
            ("unarchived-only", [child, root, leaf], {"archived": "false", "search": "alpha"}),
            ("roots", [beta, child, root, archive], {"parentID": "null", "search": "%a%"}),
            ("children", [leaf], {"parentID": child["id"]}),
            ("unknown-parent", [], {"parentID": "ses_missing"}),
            ("directory", [child, leaf], {"directory": str(nested)}),
            ("directory-exact", [], {"directory": f"{nested}/."}),
            ("directory-empty", [], {"directory": ""}),
            ("project", [beta, child, leaf], {"project": alternate_id}),
            ("project-unknown", [], {"project": "missing"}),
            ("project-empty", [], {"project": ""}),
            ("project-root", [beta], {"project": alternate_id, "subpath": ""}),
            ("project-subpath", [child, leaf], {"project": alternate_id, "subpath": nested.name}),
            ("project-subpath-exact", [], {"project": alternate_id, "subpath": f"./{nested.name}"}),
        ]
        for label, rows, scope in filters:
            page(f"list-filter-{label}", rows, list(scope.items()), scope)
        page("list-ignores-unscoped-subpath", descending[:50], [("subpath", nested.name)])
        page("list-ignores-unknown-query", descending[:50], [("unknown", "yes")])
        scope = {"directory": str(nested), "search": "alpha"}
        combined = [*scope.items(), ("project", alternate_id), ("subpath", nested.name), ("limit", 1)]
        first = page("list-both-scopes-cursor-prefers-directory", [child], combined, scope)
        turn("list-continue-with-directory-only-token", first, "next", [leaf], cursor_scope=scope)
        page("list-both-scopes-must-match", [], [("directory", str(nested)), ("project", root_id)])
        page("list-directory-and-subpath-must-match", [], [
            ("directory", str(nested)), ("project", alternate_id), ("subpath", ""),
        ])
        anchor = {"id": child["id"], "time": child["time"]["updated"] + 0.5, "direction": "next"}
        page("list-cursor-directory-ignores-invalid-project", [child, leaf], [
            ("cursor", encode_token({"directory": str(nested), "project": 17, "subpath": "x", "anchor": anchor})),
        ], {"directory": str(nested)})
        page("list-cursor-project-follows-invalid-directory", [child, leaf], [
            ("cursor", encode_token({"directory": None, "project": alternate_id, "subpath": nested.name, "anchor": anchor})),
        ], {"project": alternate_id, "subpath": nested.name})
        page("list-cursor-invalid-project-scope-falls-back-to-global", descending[:2], [
            ("cursor", encode_token({"project": alternate_id, "subpath": 17, "anchor": {**anchor, "time": 1e25}})),
            ("limit", 2),
        ])

        invalid_queries = [
            ("order", [("order", "ASC")], invalid("order", 'Expected "asc" | "desc"')),
            ("archived", [("archived", "yes")], invalid("archived", 'Expected "true" | "false"')),
            ("parent", [("parentID", "invalid")], invalid("parentID", 'Expected a string starting with "ses"')),
            ("zero-limit", [("limit", "0")], invalid("limit", "Expected a value greater than 0")),
            ("empty-limit", [("limit", "")], invalid("limit", "Expected a value greater than 0")),
            ("fractional-limit", [("limit", "2.5")], invalid("limit", "Expected an integer")),
            ("unsafe-integer-limit", [("limit", "9007199254740992")], invalid("limit", "Expected an integer")),
            ("nonnumeric-limit", [("limit", "words")], invalid("limit", "Expected an integer")),
            ("duplicate-limit", [("limit", "1"), ("limit", "2")], invalid("limit", "Expected string")),
            ("duplicate-search", [("search", "a"), ("search", "b")], invalid("search", "Expected string")),
            ("relative-directory", [("directory", "relative")], UNKNOWN_ERROR),
            ("empty-cursor", [("cursor", "")], INVALID_CURSOR),
            ("malformed-cursor", [("cursor", "garbage")], INVALID_CURSOR),
            ("incomplete-cursor", [("cursor", encode_token({}))], INVALID_CURSOR),
            ("invalid-cursor-direction", [("cursor", encode_token({
                "anchor": {"id": child["id"], "time": child["time"]["updated"], "direction": "backward"},
            }))], INVALID_CURSOR),
            ("invalid-cursor-anchor-field-case", [("cursor", encode_token({
                "anchor": {key.upper(): value for key, value in anchor.items()},
            }))], INVALID_CURSOR),
            ("invalid-cursor-common-fields", [("cursor", encode_token({
                "search": None, "anchor": anchor,
            }))], INVALID_CURSOR),
        ]
        for label, pairs, expected in invalid_queries:
            record(f"list-invalid-{label}", SESSION, expected, pairs=pairs)

        for label, row in (("root", root), ("archived", archive), ("rich-alternate", child),
                           ("child", leaf), ("explicit-empty-metadata", beta)):
            record(f"detail-{label}", f"{SESSION}/{row['id']}", response({"data": row}))
        record("detail-missing", f"{SESSION}/ses_missing", missing("ses_missing"))
        record("detail-valid-id-prefix", f"{SESSION}/ses", missing("ses"))
        record("detail-escaped-slash-id", f"{SESSION}/ses%2F", missing("ses/"))
        record("detail-escaped-slash-id-with-trailing-slash", f"{SESSION}/ses%2F/", missing("ses/"))
        record("detail-invalid-utf8-path", f"{SESSION}/ses%80", {"status": 404, "media_type": None})
        record("detail-invalid-id", f"{SESSION}/invalid", invalid(
            "sessionID", 'Expected a string starting with "ses"', "Params",
        ))
        record("active-idle-with-saved-sessions", ACTIVE, response({"data": {}}))
        record("active-trailing-slash", ACTIVE + "/", response({"data": {}}))

    return observations, failures


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--oracle", required=True, type=Path, help="pinned OpenCode executable or platform archive")
    parser.add_argument("--candidate", required=True, type=Path, help="native V2 executable or pinned release for a self-check")
    parser.add_argument("--candidate-config", type=Path, help="native daemon settings, omit to verify a second stock binary")
    parser.add_argument("--output", required=True, type=Path, help="write normalized observations and failures")
    args = parser.parse_args()
    results = {}
    failures = []
    with tempfile.TemporaryDirectory(prefix="opcode42-v2-session-reads-") as tmp:
        root = Path(tmp).resolve()
        for label, binary, config in (
            ("oracle", args.oracle, None), ("candidate", args.candidate, args.candidate_config),
        ):
            daemon = select_daemon(binary, config, root)
            records, errors = collect(daemon, root / label)
            results[label] = {**daemon.evidence(), "observations": records}
            failures.extend(f"{label} {error}" for error in errors)

    if not failures:
        left = results["oracle"]["observations"]
        right = results["candidate"]["observations"]
        for label in sorted(set(left) | set(right)):
            if (result := difference(left.get(label), right.get(label))) is not None:
                failures.append(f"{label}: {result}")

    args.output.parent.mkdir(parents=True, exist_ok=True)
    args.output.write_text(json.dumps({**results, "failures": failures}, ensure_ascii=False, indent=2) + "\n")
    if failures:
        print("\n".join(failures), file=sys.stderr)
        return 1
    print(f"V2 session reads passed {len(left)} paired probes. Evidence: {args.output}")
    return 0


if __name__ == "__main__":
    sys.exit(main())
