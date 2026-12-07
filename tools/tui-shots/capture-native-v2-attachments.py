#!/usr/bin/env python3
"""Verify keyboard file mentions and isolated clipboard PNGs against a pinned V2 release or local candidate."""

import argparse
import base64
import hashlib
import json
from pathlib import Path
import platform
import runpy
import struct
import subprocess
import sys
import tempfile
import zlib

sys.dont_write_bytecode = True
HERE = Path(__file__).resolve().parent
HARNESS = runpy.run_path(str(HERE / "capture-native-v2-editor-mouse.py"))
terminal = HARNESS["terminal"]
request = HARNESS["request"]
create_session = HARNESS["create_session"]
normalize = HARNESS["normalize"]
server = HARNESS["server"]
scripted_model = HARNESS["scripted_model"]
select_daemon = HARNESS["select_daemon"]
terminal_badge = HARNESS["terminal_badge"]
terminal_evidence = HARNESS["terminal_evidence"]

FILENAME = "fixture-λ-𐐷.txt"
FILE_CONTENT = "Native attachment fixture content λ\n"
PREFIX = "𐐷 check "
EDIT = "Δ𐐷 "
PROMPT = "Inspect fixture PNG"
REPLY = "scripted turn complete"


def png_fixture():
    def chunk(kind, content):
        crc = zlib.crc32(kind + content)
        return struct.pack(">I", len(content)) + kind + content + struct.pack(">I", crc)

    return (b"\x89PNG\r\n\x1a\n"
            + chunk(b"IHDR", struct.pack(">IIBBBBB", 2, 1, 8, 6, 0, 0, 0))
            + chunk(b"IDAT", zlib.compress(b"\x00\xff\x11\x00\xff\x00\x77\xff\xff"))
            + chunk(b"IEND", b""))


def clipboard_settings(state, system):
    bin_dir, temp = state / "clipboard-bin", state / "clipboard-temp"
    bin_dir.mkdir()
    temp.mkdir()
    png, witness = state / "fixture.png", state / "clipboard-helper-called"
    png.write_bytes(png_fixture())
    # Constrain PATH for the TUI subprocess so a failed shim cannot fall back
    # to a real clipboard reader. Its helper recognizes only the expected image request.
    helper = bin_dir / ("osascript" if system == "darwin" else "wl-paste")
    helper.write_text(f"""#!{Path(sys.executable).resolve()}
from pathlib import Path
import os
import re
import sys

if sys.argv[1:3] == ["-t", "image/png"] and len(sys.argv) == 3:
    sys.stdout.buffer.write(Path(os.environ["FIXTURE_PNG"]).read_bytes())
elif sys.argv[1:2] == ["-e"] and len(sys.argv) == 3:
    script = sys.argv[2]
    assert "«class PNGf»" in script
    match = re.search(r'^set outPath to "([^"]+)"$', script, re.MULTILINE)
    assert match
    target = Path(match[1]).resolve()
    assert target.parent == Path(os.environ["TMPDIR"]).resolve()
    assert target.name.startswith("opcode42-clipboard-")
    target.write_bytes(Path(os.environ["FIXTURE_PNG"]).read_bytes())
else:
    raise SystemExit("unexpected clipboard request")
with Path(os.environ["FIXTURE_CLIPBOARD_WITNESS"]).open("a") as log:
    log.write("PNG requested\\n")
""")
    helper.chmod(0o700)
    settings = {"PATH": str(bin_dir), "TMPDIR": str(temp), "FIXTURE_PNG": str(png),
                "FIXTURE_CLIPBOARD_WITNESS": str(witness)}
    return settings, witness


def finished_turn(term, port, session):
    path = f"/api/session/{session}"
    term.wait("assistant reply reached the TUI", lambda: REPLY in term.screen)
    term.wait("daemon persisted the completed turn", lambda: request(port, path)["data"].get("outcome") == "succeeded")
    rows = request(port, path + "/message?order=asc")["data"]
    user, = [row for row in rows if row["type"] == "user"]
    assert [part["text"] for row in rows if row["type"] == "assistant"
            for part in row["content"] if part["type"] == "text"] == [REPLY], rows
    term.capture("completed-turn")
    return user


def utf16_units(text):
    return len(text.encode("utf-16-le")) // 2


def verify_mention(output, directory, executable, renderer, port, badge, *, wide=False):
    session = "ses_tui_unicode_mention_wide" if wide else "ses_tui_unicode_mention"
    title = "Unicode file mention"
    create_session(port, directory, session, title)
    token = "@" + FILENAME
    expected_text = EDIT + PREFIX + token
    with terminal(output, directory, executable, renderer, port, session) as term:
        term.wait("attached to the V2 mention fixture", lambda: title in term.screen and badge in term.screen)
        if wide:
            frame = term.resize(28, 120)
            term.wait("120-column terminal layout installed",
                      lambda: term.frame > frame and title in term.screen)
        term.send((PREFIX + "@fixture-").encode())
        term.wait("native search returned the Unicode file and kept the composer visible",
                  lambda: FILENAME in term.screen and PREFIX + "@fixture-" in term.screen)
        if wide:
            term.wait("automatic file preview visible beside the composer",
                      lambda: FILE_CONTENT.strip() in term.screen and PREFIX + "@fixture-" in term.screen)
        else:
            assert FILE_CONTENT.strip() not in term.screen, term.screen
        assert "esc unfocus" not in term.screen, term.screen
        term.capture("file-suggestion")
        term.send(b"\r")
        term.wait("Enter inserted the selected file mention", lambda: PREFIX + token in term.screen)
        term.capture("mention-selected")
        term.send(b"\x01" + EDIT.encode())
        term.wait("caret insertion preserved the selected file mention", lambda: expected_text in term.screen)
        term.capture("mention-caret-edit")
        term.send(b"\r")
        user = finished_turn(term, port, session)
    assert user["text"] == expected_text, user
    file, = user["files"]
    assert file["name"] == FILENAME, file
    assert file["source"] == {"type": "uri", "uri": (directory / FILENAME).as_uri()}, file
    assert base64.b64decode(file["data"], validate=True) == FILE_CONTENT.encode(), file
    start, end = utf16_units(EDIT + PREFIX), utf16_units(expected_text)
    assert file["mention"] == {"start": start, "end": end, "text": token}, file
    assert user["text"].encode("utf-16-le")[2 * start:2 * end].decode("utf-16-le") == token
    rows, columns = term.size
    return {"user_message": user, "terminal": {"columns": columns, "rows": rows},
            "automatic_preview_visible": wide, "selection_input": "Enter"}


def verify_clipboard(output, state, directory, executable, renderer, port, system, badge):
    session, title = "ses_tui_clipboard_png", "Clipboard PNG"
    create_session(port, directory, session, title)
    settings, witness = clipboard_settings(state, system)
    with terminal(output, directory, executable, renderer, port, session, settings=settings) as term:
        term.wait("attached to the V2 image fixture", lambda: title in term.screen and badge in term.screen)
        term.send(b"\x16")
        term.wait("Ctrl+V staged the fixture PNG", lambda: "[Image 1]" in term.screen)
        assert witness.read_text() == "PNG requested\n"
        term.capture("png-staged")
        term.send(PROMPT.encode())
        term.wait("typed prompt with staged image", lambda: "[Image 1] " + PROMPT in term.screen)
        term.send(b"\r")
        user = finished_turn(term, port, session)
    assert user["text"].endswith(PROMPT), user
    file, = user["files"]
    assert file["name"] == "clipboard" and file["mime"] == "image/png", file
    data = base64.b64decode(file["data"], validate=True)
    assert data == png_fixture(), file
    return {"sha256": hashlib.sha256(data).hexdigest(), "user_message": user, "clipboard_helper_calls": 1}


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("archive", type=Path, help="pinned OpenCode archive or candidate executable")
    parser.add_argument("--candidate-config", type=Path, help="launch settings for a local daemon executable")
    parser.add_argument("output", type=Path)
    args = parser.parse_args()
    output = args.output.resolve()
    output.mkdir(parents=True, exist_ok=True)
    system = platform.system().lower()
    if system not in {"darwin", "linux"}:
        parser.error(f"no private clipboard helper for {system}")

    def prepare(directory, _env):
        (directory / FILENAME).write_text(FILE_CONTENT, encoding="utf-8")
        return directory

    with tempfile.TemporaryDirectory(prefix="opcode42-tui-attachments-") as temporary:
        state = Path(temporary).resolve()
        try:
            daemon = select_daemon(args.archive, args.candidate_config, state)
        except (ValueError, OSError) as error:
            parser.error(str(error))
        badge = terminal_badge(daemon.settings)
        executable, renderer = state / "opcode-tui", state / "terminal-screen"
        for target, package in ((executable, "./cmd/opcode-tui"), (renderer, "./tools/tui-shots/terminal-screen")):
            subprocess.run(["go", "build", "-o", target, package], cwd=HARNESS["REPO"], check=True)
        with scripted_model(state / "provider", output / "provider.log", chunk_delays_ms=[150, 250, 250]) as model:
            provider_id, model_id = model["model"].split("/", 1)
            model["providers"][provider_id]["models"][model_id]["capabilities"]["input"].append("image")
            with server(daemon.binary, daemon.settings, state / "daemon", output / "opencode.log",
                        "TUI attachments", model_config=model, prepare=prepare) as (port, directory, _):
                evidence = terminal_evidence(daemon, executable)
                evidence["mention"] = verify_mention(output / "mention", directory, executable, renderer, port, badge)
                replacements = {str(directory): "/fixture/TUI attachments",
                                directory.as_uri(): "file:///fixture/TUI%20attachments"}
                report = output / "evidence.json"
                report.write_text(json.dumps(normalize(evidence, replacements), indent=2) + "\n")
                evidence["mention_wide"] = verify_mention(
                    output / "mention-wide", directory, executable, renderer, port, badge, wide=True)
                report.write_text(json.dumps(normalize(evidence, replacements), indent=2) + "\n")
                evidence["clipboard"] = verify_clipboard(
                    output / "clipboard", state, directory, executable, renderer, port, system, badge)
                report.write_text(json.dumps(normalize(evidence, replacements), indent=2) + "\n")
    print(output)


if __name__ == "__main__":
    main()
