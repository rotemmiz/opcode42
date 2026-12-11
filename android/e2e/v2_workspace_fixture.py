"""Disposable Git worktree and native write-tool turn for the V2 workspace journey."""

from contextlib import contextmanager
import base64
import json
import os
from pathlib import Path
import re
import select
import subprocess
from time import sleep
from urllib.parse import quote_plus, urlencode

from capture import probe

ROOT = Path(__file__).resolve().parents[2]
BRANCH = "fixture-review"
TITLE = "Android V2 workspace review"
SESSION_ID = "ses_android_v2_workspace"
COMMAND = "review-fixture"
DIRTY_FILE = "outside.txt"
DIRTY_BASE = "outside fixture baseline\n"
DIRTY_TEXT = "outside fixture changed\n"
EDITED_FILE = "review-generated.txt"
EDITED_TEXT = "scripted workspace edit\n"
REPLY = "workspace review complete"


def prepare_worktree(repository, checkout, env):
    git = ["git", "-c", "user.name=Opcode Android Fixture", "-c", "user.email=fixture@example.invalid"]
    (repository / DIRTY_FILE).write_text(DIRTY_BASE, encoding="utf-8")
    subprocess.run([*git, "add", DIRTY_FILE], cwd=repository, env=env, check=True)
    subprocess.run([*git, "commit", "--quiet", "-m", "Track workspace review fixture"], cwd=repository, env=env, check=True)
    subprocess.run([*git, "worktree", "add", "--quiet", "-b", BRANCH, str(checkout)], cwd=repository, env=env, check=True)
    (checkout / DIRTY_FILE).write_text(DIRTY_TEXT, encoding="utf-8")
    return checkout


@contextmanager
def workspace_model(state, output, target=None, *, events=False):
    binary = state / "workspace-model"
    log_file = "events-provider.log" if events else "workspace-provider.log"
    with (output / log_file).open("wb") as log:
        env = {**os.environ, "GOPROXY": "off", "GOSUMDB": "off", "GOTOOLCHAIN": "local"}
        subprocess.run(["go", "build", "-buildvcs=false", "-o", str(binary), "./android/e2e/workspace-model"],
                       cwd=ROOT, env=env, stdout=log, stderr=subprocess.STDOUT, check=True)
        arguments = ["--events"] if events else ["--target", str(target)]
        provider = subprocess.Popen([str(binary), *arguments], stdin=subprocess.DEVNULL,
                                    stdout=subprocess.PIPE, stderr=log, text=True)
        try:
            ready, _, _ = select.select([provider.stdout], [], [], 10)
            base_url = provider.stdout.readline().strip() if ready else ""
            if re.fullmatch(r"http://127\.0\.0\.1:[1-9][0-9]{0,4}/v1", base_url) is None:
                raise RuntimeError(f"Workspace model did not start. See {log.name}.")
            yield {
                "model": "fixture/scripted",
                "snapshots": True,
                "commands": {COMMAND: {"template": "Write the workspace review fixture file.", "description": "Apply the fixture edit"}},
                "providers": {"fixture": {
                    "package": "@opencode/ai/providers/openai-compatible",
                    "settings": {"baseURL": base_url, "apiKey": "loopback-fixture"},
                    "models": {"scripted": {
                        "name": "Scripted",
                        "capabilities": {"tools": True, "input": ["text"], "output": ["text"]},
                        "limit": {"context": 32768, "output": 4096},
                    }},
                }},
            }
        finally:
            if provider.poll() is None:
                provider.terminate()
                try:
                    provider.wait(timeout=5)
                except subprocess.TimeoutExpired:
                    provider.kill()
                    provider.wait()
            provider.stdout.close()


def start_workspace_fixture(stack, server, binary, config, state, output, fixture):
    checkout = state / "workspace" / "review worktree λ"
    model = stack.enter_context(workspace_model(state, output, checkout / EDITED_FILE))
    port, workspace, _ = stack.enter_context(server(
        binary, config, state / "workspace", output / "workspace-backend.log", "repository", model_config=model,
        prepare=lambda path, env: prepare_worktree(path, checkout, env),
    ))
    other_port, destination, _ = stack.enter_context(server(
        binary, config, state / "transfer", output / "transfer-backend.log", "transfer-project",
    ))
    session = checked_request(port, "POST", "/api/session", body={
        "id": SESSION_ID, "title": TITLE, "location": {"directory": str(workspace)},
    })["body"]["data"]
    if session["id"] != SESSION_ID or session["location"]["directory"] != str(workspace):
        raise RuntimeError("OpenCode did not seed the session in the linked worktree")
    vcs_route = "/api/vcs?" + urlencode({"location[directory]": str(workspace)})
    for _ in range(40):
        vcs = checked_request(port, "GET", vcs_route)["body"]["data"]
        if vcs["branch"].get("current") == BRANCH:
            break
        sleep(0.1)
    else:
        raise RuntimeError("OpenCode did not resolve the branch of the linked worktree")
    fixture["workspace"] = {
        "directory": str(workspace),
        "destination": str(destination),
        "branch": BRANCH,
        "session_id": SESSION_ID,
        "title": TITLE,
        "command": COMMAND,
        "dirty_file": DIRTY_FILE,
        "edited_file": EDITED_FILE,
        "reply": REPLY,
    }
    return port, other_port


def checked_request(port, method, path, body=None, status=200):
    result = probe(port, method, path, "opencode", body)
    expected_media = None if status == 204 else "application/json"
    if result["status"] != status or result["media_type"] != expected_media:
        raise RuntimeError(f"{method} {path} expected HTTP {status}, received {result}")
    return result


def verify_workspace_fixture(primary, secondary, output, fixture, *, through_transfer=False):
    setup = fixture["workspace"]
    directory = Path(setup["directory"])
    destination = setup["destination"]
    source = f"/api/session/{SESSION_ID}"
    query = urlencode({"location[directory]": str(directory)})
    dirty, edited = directory / DIRTY_FILE, directory / EDITED_FILE
    observations = []

    def observe(name, method, path, *, body=None, status=200, port=primary):
        result = checked_request(port, method, path, body=body, status=status)
        observations.append({"name": name, "method": method, "path": path, "request": body, **result})
        return (result.get("body") or {}).get("data")

    try:
        assert observe("linked branch", "GET", f"/api/vcs?{query}")["branch"].get("current") == BRANCH
        initial = observe("initial working changes", "GET", f"/api/vcs/diff?mode=working&{query}")
        assert [(row["file"], row["status"]) for row in initial] == [(DIRTY_FILE, "modified")], initial
        assert f"+{DIRTY_TEXT.strip()}" in initial[0]["patch"], initial
        files = observe("file lookup", "GET", f"/api/fs/find?query=outside&type=file&limit=8&{query}")
        assert {"path": DIRTY_FILE, "type": "file"} in files, files
        commands = observe("configured command", "GET", f"/api/command?{query}")
        assert any(command["name"] == COMMAND for command in commands), commands
        observe("command accepted", "POST", f"{source}/command", status=204, body={
            "name": COMMAND, "text": "", "files": [{"uri": dirty.as_uri()}],
        })
        observe("wait for tool turn", "POST", f"/api/experimental/session/{SESSION_ID}/wait", status=204)
        history = observe("completed turn history", "GET", f"{source}/message?order=asc")
        user, = [message for message in history if message["type"] == "user"]
        attachment, = user["files"]
        assert attachment["source"] == {"type": "uri", "uri": dirty.as_uri()}, attachment
        assert base64.b64decode(attachment["data"]).decode() == DIRTY_TEXT
        tools = [part for message in history if message["type"] == "assistant" for part in message["content"] if part["type"] == "tool"]
        assert any(tool["name"] == "write" and tool["state"]["status"] == "completed" for tool in tools), tools
        assert any(part.get("text") == REPLY for message in history if message["type"] == "assistant" for part in message["content"]), history
        assert edited.read_text(encoding="utf-8") == EDITED_TEXT
        tree_diff = observe("both working changes", "GET", f"/api/vcs/diff?mode=working&untracked=files&{query}")
        assert {row["file"] for row in tree_diff} == {DIRTY_FILE, EDITED_FILE}, tree_diff
        user_id = user["id"]
        session_diff = observe("turn-only changes", "GET", f"{source}/diff?{urlencode({'from': user_id})}")
        assert [(row["file"], row["status"]) for row in session_diff] == [(EDITED_FILE, "added")], session_diff

        transcript = observe("export before revert", "GET", f"/api/experimental/session/{SESSION_ID}/export")
        imported = observe("import into isolated store", "POST", "/api/experimental/session/import", port=secondary,
                           body={**transcript, "location": {"directory": destination}})
        assert imported["id"] == SESSION_ID and imported["location"]["directory"] == destination, imported
        imported_history = observe("imported history", "GET", f"{source}/message?order=asc", port=secondary)
        assert imported_history == history
        if through_transfer:
            return

        staged = observe("stage file revert", "POST", f"{source}/revert/stage", body={"messageID": user_id, "files": True})
        assert staged["messageID"] == user_id and not edited.exists(), staged
        assert dirty.read_text(encoding="utf-8") == DIRTY_TEXT
        observe("clear staged revert", "DELETE", f"{source}/revert", status=204)
        assert edited.read_text(encoding="utf-8") == EDITED_TEXT
        assert not observe("session after clear", "GET", source).get("revert")
        observe("stage again", "POST", f"{source}/revert/stage", body={"messageID": user_id, "files": True})
        observe("commit staged revert", "POST", f"{source}/revert/commit", status=204)
        assert not edited.exists() and dirty.read_text(encoding="utf-8") == DIRTY_TEXT
        assert not observe("session after commit", "GET", source).get("revert")
        assert not observe("history after commit", "GET", f"{source}/message?order=asc")
    finally:
        evidence = json.dumps({"oracle": fixture["oracle"], "binary_sha256": fixture["binary_sha256"],
                               "daemon": fixture["daemon"],
                               "probes": observations}, indent=2, ensure_ascii=False)
        for actual, replacement in ((str(directory), "/fixture/review worktree λ"), (destination, "/fixture/transfer")):
            evidence = evidence.replace(actual, replacement).replace(quote_plus(actual), quote_plus(replacement))
            evidence = evidence.replace(Path(actual).as_uri(), Path(replacement).as_uri())
        (output / "workspace-evidence.json").write_text(evidence + "\n", encoding="utf-8")
