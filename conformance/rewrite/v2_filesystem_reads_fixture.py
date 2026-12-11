#!/usr/bin/env python3
"""Compare V2 filesystem listing and streaming reads with pinned OpenCode."""

import argparse
import base64
import http.client
import json
import os
from pathlib import Path
import sys
import tempfile
from urllib.parse import quote, urlencode

sys.dont_write_bytecode = True
from released_process_fixture import isolated_environment
from v2_bootstrap_fixture import DIRECTORY, HOST, credential, git, server
from v2_daemon import select_daemon


TIMESTAMP = 1_700_000_000
TEXT = b"alpha\n0123456789\n"
BINARY = b"\x00\xff\xfe\x80image"
UNICODE_NAME = "greet λ #%.txt"
UNICODE_TEXT = "héllo λ\n".encode()
HEADERS = (
    "Content-Type", "Content-Length", "ETag", "Last-Modified", "Accept-Ranges",
    "Content-Range", "Cache-Control", "Content-Disposition",
)
UNSATISFIABLE = {"range-out", "range-reversed", "range-empty-suffix"}
NOT_MODIFIED = {"etag-match", "etag-wildcard", "etag-list", "modified-match"}
AUTHORIZATION = f"Basic {credential()}"


def encoded(data):
    return base64.b64encode(data).decode("ascii")


def request(port, route, query=None, headers=None):
    path = "/api/fs/" + route
    if query:
        path += "?" + urlencode(query)
    connection = http.client.HTTPConnection(HOST, port, timeout=5)
    try:
        connection.request("GET", path, headers={"Authorization": AUTHORIZATION, **(headers or {})})
        response = connection.getresponse()
        raw = response.read()
        observed_headers = {name: response.getheader(name) for name in HEADERS if response.getheader(name) is not None}
        body = json.loads(raw) if response.headers.get_content_type() == "application/json" else encoded(raw)
        return {"status": response.status, "headers": observed_headers, "body": body}
    finally:
        connection.close()


def prepare(state):
    env = isolated_environment(state / "home")
    workspace = state / "workspace λ"
    sibling = state / "sibling"
    workspace.mkdir()
    sibling.mkdir()
    git(workspace, env, "init", "--quiet", "--object-format=sha1")
    for directory in ("nested", "empty", ".hidden", "ignored-dir", "node_modules"):
        (workspace / directory).mkdir()
    files = {
        "alpha.txt": TEXT, "ALPHAbeta.txt": b"ab", UNICODE_NAME: UNICODE_TEXT, "binary.bin": BINARY,
        "nested/zeta.txt": b"zeta", "nested/alpha.txt": b"nested alpha", ".dot.txt": b"dot",
        ".hidden/note.txt": b"hidden", "ignored.txt": b"ignored", "ignored-dir/note.txt": b"ignored dir",
        "node_modules/note.txt": b"module", ".gitignore": b"ignored.txt\nignored-dir/\n",
        "deleted.txt": b"soon gone", "image.svg": b"<svg/>", "no-ext": b"printable",
    }
    for path, content in [(workspace / name, data) for name, data in files.items()] + [
        (sibling / "sibling.txt", b"sibling content"),
    ]:
        path.write_bytes(content)
        os.utime(path, (TIMESTAMP, TIMESTAMP))
    (workspace / "inside-link").symlink_to(workspace / "alpha.txt")
    (workspace / "outside-link").symlink_to(sibling / "sibling.txt")
    (workspace / "outside-directory").symlink_to(sibling, target_is_directory=True)
    (workspace / "dangling").symlink_to(workspace / "missing")
    return env, workspace, sibling


def collect(daemon, state):
    env, workspace, sibling = prepare(state)
    records = {}
    with server(daemon, state, workspace, env) as (port, pid, ready):
        if ready["status"] != 200 or ready.get("body", {}).get("pid") != pid:
            raise ValueError("discovery did not confirm the launched daemon")
        (workspace / "deleted.txt").unlink()
        added = workspace / "new.txt"
        added.write_bytes(b"new")
        os.utime(added, (TIMESTAMP, TIMESTAMP))
        list_queries = {
            "root": {}, "empty": {"path": ""}, "dot": {"path": "."}, "nested": {"path": "nested"},
            "empty-dir": {"path": "empty"}, "ignored": {"path": "ignored-dir"}, "file": {"path": "alpha.txt"},
            "missing": {"path": "nope"}, "parent": {"path": ".."}, "sibling": {"path": "../sibling"},
            "absolute-sibling": {"path": str(sibling)}, "link-dir": {"path": "outside-directory"},
            "loc-sibling": {DIRECTORY: str(sibling)}, "loc-missing": {DIRECTORY: str(state / "absent")},
            "loc-relative": {DIRECTORY: "nested"},
        }
        for label, query in list_queries.items():
            records[f"list-{label}"] = request(port, "list", query)

        read_paths = {
            "text": "alpha.txt", "binary": "binary.bin", "unicode": quote(UNICODE_NAME),
            "encoded-slash": "nested%2Fzeta.txt", "missing": "nope", "deleted": "deleted.txt", "dir": "nested",
            "empty": "", "inside-link": "inside-link", "outside-link": "outside-link",
            "link-dir-file": "outside-directory/sibling.txt", "parent": "../sibling/sibling.txt",
            "parent-encoded": "%2e%2e/sibling/sibling.txt", "parent-encoded-slash": "..%2Fsibling%2Fsibling.txt",
            "absolute": quote(str(sibling / "sibling.txt"), safe=""), "ignored": "ignored.txt", "dot": ".dot.txt",
            "svg": "image.svg", "extensionless": "no-ext", "percent-bad": "%ZZ",
            "absolute-inside": quote(str(workspace / "alpha.txt"), safe=""), "encoded-nul": "alpha.txt%00",
        }
        for label, path in read_paths.items():
            records[f"read-{label}"] = request(port, "read/" + path)
        records["read-missing-location"] = request(port, "read/alpha.txt", {DIRECTORY: str(state / "absent")})
        records["read-sibling-location"] = request(port, "read/sibling.txt", {DIRECTORY: str(sibling)})

        ranges = {
            "first": "bytes=0-4", "suffix": "bytes=-3", "open": "bytes=12-", "out": "bytes=999-1000",
            "over-end": "bytes=10-999", "reversed": "bytes=4-1", "multi": "bytes=0-0,2-2",
            "invalid": "bytes=a-b", "other": "chars=0-1", "empty-suffix": "bytes=-0",
        }
        for label, value in ranges.items():
            records[f"range-{label}"] = request(port, "read/alpha.txt", headers={"Range": value})

        etag = f'W/"{len(TEXT):x}-{TIMESTAMP * 1000:x}"'
        modified = "Tue, 14 Nov 2023 22:13:20 GMT"
        conditions = {
            "etag-match": {"If-None-Match": etag},
            "etag-weak": {"If-None-Match": "W/" + etag},
            "etag-wildcard": {"If-None-Match": "*"},
            "etag-list": {"If-None-Match": '"bad", ' + etag},
            "modified-match": {"If-Modified-Since": modified},
            "etag-precedence": {"If-None-Match": '"bad"', "If-Modified-Since": modified},
            "if-range-match": {"Range": "bytes=1-2", "If-Range": etag},
            "if-range-bad": {"Range": "bytes=1-2", "If-Range": '"bad"'},
        }
        for label, headers in conditions.items():
            records[label] = request(port, "read/alpha.txt", headers=headers)
    return scrub(records, state)


def scrub(value, state):
    if isinstance(value, str):
        return value.replace(str(state), "<fixture>").replace(quote(str(state), safe=""), "%3Cfixture%3E")
    if isinstance(value, dict):
        return {key: scrub(item, state) for key, item in value.items()}
    if isinstance(value, list):
        return [scrub(item, state) for item in value]
    return value


def transport_difference(label, oracle, candidate):
    if label == "read-percent-bad":
        if oracle == {"status": 404, "headers": {}, "body": ""} and candidate == {
            "status": 400, "headers": {"Content-Type": "text/plain; charset=utf-8"}, "body": encoded(b"400 Bad Request"),
        }:
            return "Malformed percent escape returns 400 from Go HTTP parsing and 404 from Bun."
    if label in UNSATISFIABLE and oracle["status"] == 416 and oracle["body"] == "":
        if candidate == {**oracle, "headers": {**oracle["headers"], "Content-Length": "0"}}:
            return "Go includes Content-Length: 0 on empty 416 responses."
    if label in NOT_MODIFIED and oracle["status"] == 304 and oracle["body"] == "":
        headers = {name: value for name, value in oracle["headers"].items() if name != "Content-Type"}
        if oracle["headers"].get("Content-Type") == "text/plain" and candidate == {**oracle, "headers": headers}:
            return "Go omits Content-Type on 304 responses."
    return None


def check_oracle(records):
    failures = []

    def expect(label, *, status, body=None, headers=None):
        observed = records[label]
        if (observed["status"] != status or (body is not None and observed["body"] != body)
                or any(observed["headers"].get(key) != value for key, value in (headers or {}).items())):
            failures.append(f"{label}: pinned oracle no longer matches the expected response")

    root_location = {"directory": "<fixture>/workspace λ"}
    expect("list-nested", status=200, body={"location": root_location, "data": [
        {"path": "nested/alpha.txt", "type": "file"}, {"path": "nested/zeta.txt", "type": "file"},
    ]})
    expect("list-sibling", status=200, body={"location": root_location, "data": [
        {"path": "../sibling/sibling.txt", "type": "file"},
    ]})
    expect("list-empty-dir", status=200, body={"location": root_location, "data": []})
    expect("list-file", status=404, body={
        "_tag": "FileNotFoundError", "path": "alpha.txt", "message": "Directory not found: alpha.txt",
    })
    for label, path in (
        ("read-deleted", "deleted.txt"), ("read-outside-link", "outside-link"),
        ("read-link-dir-file", "outside-directory/sibling.txt"),
        ("read-parent-encoded-slash", "../sibling/sibling.txt"),
    ):
        expect(label, status=404, body={"_tag": "FileNotFoundError", "path": path, "message": f"File not found: {path}"})
    expect("read-text", status=200, body=encoded(TEXT), headers={
        "Content-Type": "text/plain", "Content-Length": str(len(TEXT)), "Accept-Ranges": "bytes",
        "Cache-Control": "private, no-cache, no-transform", "ETag": f'W/"{len(TEXT):x}-{TIMESTAMP * 1000:x}"',
        "Last-Modified": "Tue, 14 Nov 2023 22:13:20 GMT",
    })
    expect("read-binary", status=200, body=encoded(BINARY), headers={"Content-Type": "application/octet-stream"})
    expect("read-unicode", status=200, body=encoded(UNICODE_TEXT), headers={
        "Content-Disposition": "attachment; filename=\"greet _ #_.txt\"; filename*=UTF-8''greet%20%CE%BB%20%23%25.txt",
    })
    expect("read-svg", status=200, body=encoded(b"<svg/>"), headers={"Content-Type": "text/plain; charset=utf-8"})
    expect("range-first", status=206, body=encoded(TEXT[:5]), headers={"Content-Range": f"bytes 0-4/{len(TEXT)}"})
    expect("range-multi", status=200, body=encoded(TEXT))
    for label in sorted(UNSATISFIABLE):
        expect(label, status=416, body="", headers={
            "Accept-Ranges": "bytes", "Content-Range": f"bytes */{len(TEXT)}", "Cache-Control": "private, no-store",
        })
    for label in sorted(NOT_MODIFIED):
        expect(label, status=304, body="")
    return failures


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--oracle", type=Path, required=True, help="pinned OpenCode executable or platform archive")
    parser.add_argument("--candidate", type=Path, required=True, help="native V2 executable")
    parser.add_argument("--candidate-config", type=Path, required=True, help="native daemon launch settings")
    parser.add_argument("--output", type=Path, required=True, help="write paired observations and failures")
    args = parser.parse_args()
    results = {}
    failures = []
    differences = {}
    with tempfile.TemporaryDirectory(prefix="opcode42-v2-fs-") as scratch:
        root = Path(scratch).resolve()
        for label, directory, binary, config in (
            ("oracle", "stock", args.oracle, None), ("candidate", "local", args.candidate, args.candidate_config),
        ):
            try:
                # The stock extraction lives outside both filesystem fixtures.
                daemon = select_daemon(binary, config, root)
                results[label] = {**daemon.evidence(), "observations": collect(daemon, root / directory)}
            except (ValueError, RuntimeError, OSError, http.client.HTTPException) as error:
                failures.append(f"{label}: {scrub(str(error), root)}")

    if not failures:
        oracle = results["oracle"]["observations"]
        candidate = results["candidate"]["observations"]
        failures.extend(check_oracle(oracle))
        for label in sorted(oracle.keys() | candidate.keys()):
            left, right = oracle.get(label), candidate.get(label)
            if left == right:
                continue
            if left is not None and right is not None and (reason := transport_difference(label, left, right)):
                differences[label] = reason
                continue
            failures.append(f"{label}: oracle={left!r}, candidate={right!r}")

    args.output.parent.mkdir(parents=True, exist_ok=True)
    evidence = {**results, "transport_differences": differences, "failures": failures}
    args.output.write_text(json.dumps(evidence, ensure_ascii=False, indent=2) + "\n")
    if failures:
        print("\n".join(failures), file=sys.stderr)
        return 1
    print(f"V2 filesystem reads passed {len(oracle)} paired probes. Evidence: {args.output}")
    return 0


if __name__ == "__main__":
    sys.exit(main())
