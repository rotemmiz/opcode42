#!/usr/bin/env python3
"""Capture live keyboard workflows against a pinned release or local V2 candidate."""

import argparse
import copy
from contextlib import ExitStack
import json
import os
from pathlib import Path
import shlex
import subprocess
import sys
import tempfile
from urllib.parse import urlencode

REPO = Path(__file__).resolve().parents[2]
sys.dont_write_bytecode = True
sys.path.insert(0, str(REPO / "conformance" / "rewrite"))
from capture import PASSWORD, probe
from capture_tui_bootstrap import (
    ROOT, seed_decisions, seed_transcript, server, scripted_model, terminal_badge, terminal_evidence,
)
from v2_daemon import select_daemon
from v2_fixture import initialize_workspace
from v2_workspace_fixture import DIRTY_BASE, DIRTY_TEXT, start_workspace_fixture


def capture(output, run, executable, url, directory, name, extra_args, keys):
    run.mkdir()
    command = [str(executable), "--no-anim", "--no-discover", "--url", url, "--dir", str(directory),
               "--theme", "opcode42-dark", *extra_args]
    env = dict(os.environ, HOME=str(run), OPENCODE_PASSWORD=PASSWORD)
    for folder in ("data", "config", "state", "cache"):
        env[f"XDG_{folder.upper()}_HOME"] = str(run / folder)
    (run / "launch").write_text(f"exec {shlex.join(command)}\n")
    tape = f'''Output {name}.gif
Output {name}.ascii
Set Shell "bash"
Set Width 1280
Set Height 800
Set FontSize 14
Set Padding 8
Hide
Type "bash ./launch"
Enter
Sleep 3s
Show
{keys}
Sleep 500ms
'''
    (run / f"{name}.tape").write_text(tape)
    with (output / f"{name}-vhs.log").open("wb") as log:
        subprocess.run(["vhs", f"{name}.tape"], cwd=run, env=env, stdout=log, stderr=subprocess.STDOUT, check=True)
    for name in (f"{name}.gif", f"{name}.ascii", f"{name}.tape", *[path.name for path in run.glob("*.png")]):
        (output / name).write_bytes((run / name).read_bytes())


def assert_rendered(trace, *labels, ordered=False):
    text = trace.read_text()
    position = 0
    for label in labels:
        found = text.find(label, position)
        if found < 0:
            raise RuntimeError(f"{trace} did not render {label!r}")
        if ordered:
            position = found + len(label)


def attach(output, root, executable, binary, settings):
    def nested(workspace, _env):
        scope = workspace / "native scope + λ"
        scope.mkdir()
        return scope

    with server(binary, settings, root / "read-daemon", output / "read-daemon.log", "TUI preview λ",
                prepare=nested) as (port, directory, _env):
        location = probe(port, "GET", "/api/location", "opencode")["body"]
        seed = seed_transcript(location["project"]["id"], str(directory))
        user, assistant = seed["messages"][:2]
        entries = []
        for i in range(24):
            row = copy.deepcopy(user if i % 2 == 0 else assistant)
            row["id"] = f"msg_tui_v2_preview_{i + 1:02d}"
            ts = 1730000000000 + i
            row["time"] = {"created": ts}
            text = {0: "FIRST NATIVE V2 MESSAGE", 23: "LAST NATIVE V2 MESSAGE"}.get(i, f"Native V2 transcript row {i + 1:02d}")
            if row["type"] == "user":
                row["text"] = text
            else:
                row["time"]["completed"] = ts
                row["content"] = [{"type": "text", "text": text}]
            entries.append(row)
        seed["messages"] = entries
        seed["info"]["title"] = "Native V2 terminal preview"
        seed["info"]["time"]["updated"] = entries[-1]["time"]["created"]
        assert probe(port, "POST", "/api/experimental/session/import", "opencode", seed)["status"] == 200
        capture(output, root / "read-client", executable, f"http://127.0.0.1:{port}", directory, "native-attach",
                ["--session", seed["info"]["id"]], '''Ctrl+Alt+G
Sleep 600ms
Screenshot native-tail.png
Ctrl+G
Sleep 500ms
Ctrl+G
Sleep 600ms
Screenshot native-first.png''')
        assert_rendered(output / "native-attach.ascii", terminal_badge(settings), "FIRST NATIVE V2 MESSAGE", "LAST NATIVE V2 MESSAGE")
        capture(output, root / "pty-client", executable, f"http://127.0.0.1:{port}", directory, "native-shell",
                ["--session", seed["info"]["id"]], r'''Ctrl+X
Type "`"
Sleep 700ms
Type `printf 'NATIVE SHELL %s\n' STARTED`
Enter
Sleep 700ms
Screenshot native-shell-running.png
Type "exit 7"
Enter
Sleep 1500ms
Screenshot native-shell-exit.png
Ctrl+C
Ctrl+C''')
        assert_rendered(output / "native-shell.ascii", "NATIVE SHELL STARTED", "shell exited 7")
        assert probe(port, "GET", "/api/pty", "opencode")["body"]["data"] == []



def prompts(output, root, executable, binary, settings):
    with scripted_model(root / "provider", output / "provider.log", chunk_delays_ms=[150, 600, 600]) as model:
        with server(binary, settings, root / "prompt-daemon", output / "prompt-daemon.log", "TUI prompts λ",
                    model_config=model) as (port, directory, _env):
            location = probe(port, "GET", "/api/location", "opencode")["body"]
            seed = seed_transcript(location["project"]["id"], str(directory))
            seed["info"]["title"] = "Unrelated saved session"
            assert probe(port, "POST", "/api/experimental/session/import", "opencode", seed)["status"] == 200
            cases = {"keyboard": "Actual terminal keyboard prompt", "startup": "Fresh startup prompt"}
            for name, prompt in cases.items():
                startup = name == "startup"
                keys = f'Type "{prompt}"\nEnter\n' if not startup else ""
                capture(output, root / f"{name}-client", executable, f"http://127.0.0.1:{port}", directory,
                        name, ["--prompt", prompt] if startup else [], f"{keys}Sleep 3s\nScreenshot {name}.png")
                assert_rendered(output / f"{name}.ascii", prompt, "scripted turn complete", terminal_badge(settings))
            existing_id = seed["info"]["id"]
            listed = probe(port, "GET", "/api/session", "opencode")["body"]["data"]
            assert len(listed) == 3, listed
            observed = []
            for row in listed:
                sid = row["id"]
                stored = probe(port, "GET", f"/api/session/{sid}/message", "opencode")["body"]["data"]
                if sid == existing_id:
                    assert {msg["id"] for msg in stored} == {msg["id"] for msg in seed["messages"]}
                    continue
                user = [msg["text"] for msg in stored if msg["type"] == "user"]
                assert len(user) == 1, stored
                reply = [part["text"] for msg in stored if msg["type"] == "assistant"
                         for part in msg["content"] if part["type"] == "text"]
                assert reply == ["scripted turn complete"], stored
                observed.append(user[0])
            assert sorted(observed) == sorted(cases.values()), observed
            return {"fresh_sessions": sorted(observed), "unchanged_seed_messages": len(seed["messages"])}


def decisions(output, root, executable, binary, settings):
    recording = json.loads((ROOT / "fixtures" / "android-interactions-v2.4.5.json").read_bytes())
    records = {row["name"]: row for row in recording["http"]}
    with server(binary, settings, root / "decision-daemon", output / "decision-daemon.log", "TUI decisions λ") as (
        port, directory, _env,
    ):
        fixture = seed_decisions(port, directory, records, False)
        url = f"http://127.0.0.1:{port}"
        form = next(entry for entry in fixture["forms"] if entry["id"] == "frm_android_conditional")
        permission = fixture["permission"]
        capture(output, root / "permission-client", executable, url, directory, "native-permission",
                ["--session", permission["sessionID"]], '''Wait+Screen /Allow once/
Screenshot native-permission-pending.png
Enter
Sleep 700ms
Screenshot native-permission-settled.png''')
        assert_rendered(output / "native-permission.ascii", "Allow once")
        path = f"/api/session/{permission['sessionID']}/permission"
        assert probe(port, "GET", path, "opencode")["body"]["data"] == []
        capture(output, root / "form-client", executable, url, directory, "native-form",
                ["--session", form["sessionID"]], '''Wait+Screen /Review preferences/
Screenshot native-form-pending.png
Right
Enter
Tab
Enter
Type "Local terminal review"
Enter
Tab
Enter
Type "2"
Enter
Tab
Type "n"
Tab
Space
Type "e"
Type "desktop"
Enter
Screenshot native-form-typed.png
Tab
Enter
Sleep 700ms
Screenshot native-form-settled.png''')
        assert_rendered(output / "native-form.ascii", "Review preferences", "Review passes", "Local terminal review")
        path = f"/api/session/{form['sessionID']}/form/{form['id']}"
        settled = probe(port, "GET", path, "opencode")["body"]["data"]["state"]
        assert settled["status"] == "answered", settled
        assert settled["answer"] == {"mode": "custom", "note": "Local terminal review", "count": 2,
                                     "notify": False, "surfaces": ["android", "desktop"]}, settled
        return {"form_answer": settled["answer"], "permission_owner_checked": True}


def workspace_review(output, root, executable, binary, settings, *, working_tree_only=False):
    fixture = {}
    with ExitStack() as stack:
        port, _ = start_workspace_fixture(stack, server, binary, settings, root, output, fixture)
        workspace = fixture["workspace"]
        directory = Path(workspace["directory"])
        session = workspace["session_id"]
        path = f"/api/session/{session}"
        working_tree = '''Type "/diff"
Enter
Sleep 600ms
Screenshot native-working-diff.png'''
        if working_tree_only:
            capture(output, root / "workspace-client", executable, f"http://127.0.0.1:{port}", directory,
                    "native-workspace", ["--session", session], working_tree)
            assert_rendered(output / "native-workspace.ascii", workspace["dirty_file"],
                            DIRTY_BASE.strip(), DIRTY_TEXT.strip())
            assert (directory / workspace["dirty_file"]).read_text() == DIRTY_TEXT
            return {"working_tree_diff_rendered": True, "workspace_edit_preserved": workspace["dirty_file"]}
        capture(output, root / "workspace-client", executable, f"http://127.0.0.1:{port}", directory,
                "native-workspace", ["--session", session], working_tree + '''
Escape
Type "/review-fixture"
Enter
Sleep 2s
Type "/timeline"
Enter
Sleep 400ms
Enter
Down
Down
Down
Enter
Sleep 600ms
Screenshot native-turn-diff.png
Escape
Type "/timeline"
Enter
Enter
Enter
Sleep 600ms
Screenshot native-staged-revert.png
Enter
Sleep 600ms
Ctrl+A
Ctrl+K
Type "/timeline"
Enter
Enter
Enter
Sleep 600ms
Down
Enter
Down
Enter
Sleep 700ms
Screenshot native-committed-revert.png''')
        trace = output / "native-workspace.ascii"
        assert_rendered(trace, workspace["dirty_file"], workspace["edited_file"], workspace["reply"])
        assert_rendered(trace, "Staged revert", "Stage revert", "Staged revert", "Commit and discard later turns",
                        ordered=True)
        stored = probe(port, "GET", path + "/message", "opencode")["body"]["data"]
        assert stored == [], stored
        assert not (directory / workspace["edited_file"]).exists()
        unrelated = (directory / workspace["dirty_file"]).read_text()
        assert unrelated == "outside fixture changed\n", unrelated
        return {"workspace_turn_committed": True, "unrelated_workspace_edit": workspace["dirty_file"]}


def workspace_switch(output, root, executable, binary, settings):
    with server(binary, settings, root / "workspace-picker", output / "picker-daemon.log", "Alpha Project + λ") as (
        port, primary, env,
    ):
        other = primary.parent / "Beta Project + λ"
        initialize_workspace(other, env)

        def request(path, method="GET", body=None):
            result = probe(port, method, path, "opencode", body)
            if result["status"] != 200:
                raise RuntimeError(f"{method} {path}: {result}")
            return result["body"]

        def location(directory):
            query = urlencode({"location[directory]": str(directory)})
            return request(f"/api/location?{query}")

        primary_project = location(primary)["project"]["id"]
        other_project = location(other)["project"]["id"]
        assert primary_project != other_project
        worktree_root = primary.parent / "Linked Worktree + λ"
        created = request("/api/worktree", "POST", {"projectID": primary_project, "from": str(primary),
                          "directory": str(worktree_root), "name": "linked-picker-fixture"})
        worktree = Path(created["directory"])
        assert worktree.parent == worktree_root, created
        assert location(worktree)["project"]["id"] == primary_project
        listed = request("/api/worktree?" + urlencode({"projectID": primary_project}))
        assert str(worktree) in [entry["directory"] for entry in listed], listed

        titles = {"primary": "Alpha owned session", "other": "Beta owned session", "worktree": "Linked owned session"}
        for key, path, project in [("primary", primary, primary_project), ("other", other, other_project),
                                   ("worktree", worktree, primary_project)]:
            transcript = seed_transcript(project, str(path))
            transcript["info"].update(id=f"ses_picker_{key}", title=titles[key])
            transcript["location"] = {"directory": str(path)}
            transcript["messages"] = [{"id": f"msg_picker_{key}", "type": "user", "text": f"{key} scoped transcript",
                                       "time": {"created": 1730000000001}}]
            request("/api/experimental/session/import", "POST", transcript)

        scopes = {}
        for key, path, project in [("primary", primary, primary_project), ("other", other, other_project),
                                   ("worktree", worktree, primary_project)]:
            query = urlencode({"directory": str(path), "project": project, "parentID": "null", "archived": "false"})
            scopes[key] = request(f"/api/session?{query}")["data"]
        (output / "workspace-scope-observations.json").write_text(json.dumps(scopes, indent=2) + "\n")
        for key, rows in scopes.items():
            assert [row["id"] for row in rows] == [f"ses_picker_{key}"], (key, rows)

        projects = sorted((project for project in request("/api/project") if project.get("canonical")),
                          key=lambda project: project["canonical"])
        primary_down = "Down\n" * next(i for i, project in enumerate(projects) if project["id"] == primary_project)
        other_down = "Down\n" * next(i for i, project in enumerate(projects) if project["id"] == other_project)
        worktree_down = "Down\n" * (1 + [row["directory"] for row in listed if row["directory"] != str(primary)].index(str(worktree)))
        capture(output, root / "workspace-picker-client", executable, f"http://127.0.0.1:{port}", primary,
                "native-workspace-picker", ["--session", "ses_picker_primary"], f'''Type "draft for Alpha"
Ctrl+X
Type "W"
Sleep 700ms
{other_down}Enter
Sleep 700ms
Enter
Sleep 800ms
Type "/sessions"
Enter
Sleep 500ms
Enter
Sleep 700ms
Screenshot native-other-project.png
Ctrl+X
Type "W"
Sleep 700ms
{primary_down}Enter
Sleep 700ms
{worktree_down}Enter
Sleep 800ms
Type "/sessions"
Enter
Sleep 500ms
Enter
Sleep 700ms
Screenshot native-worktree.png
Ctrl+X
Type "W"
Sleep 700ms
{primary_down}Enter
Sleep 700ms
Enter
Sleep 800ms
Type "/sessions"
Enter
Sleep 500ms
Enter
Sleep 700ms
Screenshot native-restored-draft.png''')
        trace = output / "native-workspace-picker.ascii"
        assert_rendered(trace, "Beta Project + λ", "other scoped transcript", "worktree scoped transcript", "primary scoped transcript",
                        "draft for Alpha", ordered=True)
        messages = request("/api/session/ses_picker_primary/message")["data"]
        assert [row["text"] for row in messages if row["type"] == "user"] == ["primary scoped transcript"], messages
        return {"workspace_project_switch": True, "workspace_linked_worktree": True, "workspace_draft_restored": True}


def prompt_controls(output, root, executable, binary, settings):
    with scripted_model(root / "controls-provider", output / "controls-provider.log") as model:
        with server(binary, settings, root / "controls-daemon", output / "controls-daemon.log", "TUI controls λ",
                    model_config=model) as (port, directory, _):
            url = f"http://127.0.0.1:{port}"
            session = "ses_tui_inbox_fixture"
            path = f"/api/session/{session}"

            def request(method, route, body=None):
                result = probe(port, method, route, "opencode", body)
                if result["status"] != 200:
                    raise RuntimeError(f"{method} {route}: {result}")
                return result["body"]["data"]

            def create(id):
                return request("POST", "/api/session", {"id": id, "title": id,
                               "location": {"directory": str(directory)}, "model": {"providerID": "fixture", "id": "scripted"}})

            assert create(session)["id"] == session
            prompt = {"id": "msg_tui_inbox_fixture", "delivery": "queue", "text": "Queued terminal request", "resume": False}
            assert request("POST", path + "/prompt", prompt)["id"] == prompt["id"]
            assert request("GET", path + "/inbox")[0]["delivery"] == "queue"
            capture(output, root / "inbox-client", executable, url, directory, "native-inbox",
                    ["--session", session], '''Ctrl+X
Type "t"
Sleep 600ms
Screenshot native-inbox-queue.png
Enter
Enter
Sleep 2s
Screenshot native-inbox-steered.png''')
            assert_rendered(output / "native-inbox.ascii", "queue · Queued terminal request", "Change delivery to steer",
                            "No queued requests", ordered=True)
            assert request("GET", path + "/inbox") == []
            history = request("GET", path + "/message")
            assert [row["text"] for row in history if row["type"] == "user"] == [prompt["text"]], history
            assert any(row["type"] == "assistant" for row in history), history

            cancel_session = "ses_tui_cancel_fixture"
            cancel_path = f"/api/session/{cancel_session}"
            assert create(cancel_session)["id"] == cancel_session
            canceled = dict(prompt, id="msg_tui_cancel_fixture", text="Cancel this queued request")
            assert request("POST", cancel_path + "/prompt", canceled)["id"] == canceled["id"]
            capture(output, root / "inbox-cancel-client", executable, url, directory, "native-inbox-cancel",
                    ["--session", cancel_session], '''Ctrl+X
Type "t"
Sleep 600ms
Enter
Down
Enter
Sleep 650ms
Screenshot native-inbox-cancelled.png''')
            assert_rendered(output / "native-inbox-cancel.ascii", "queue · Cancel this queued request", "Cancel queued request",
                            "No queued requests", ordered=True)
            assert request("GET", cancel_path + "/inbox") == []
            assert request("GET", cancel_path + "/message") == []

            shell = "ses_tui_composer_shell_fixture"
            assert create(shell)["id"] == shell
            capture(output, root / "shell-mode-client", executable, url, directory, "native-shell-mode",
                    ["--session", shell], r'''Type "!"
Type `printf 'Native composer shell result\n'`
Enter
Sleep 1300ms
Screenshot native-composer-shell.png''')
            history = request("GET", f"/api/session/{shell}/message")
            assert "Native composer shell result" in json.dumps(history), history
            assert_rendered(output / "native-shell-mode.ascii", "Native composer shell result",
                            "Reply, or / for commands", ordered=True)
            return {"inbox_delivery_changed": True, "inbox_cancel_verified": True, "composer_shell_durable": True,
                    "composer_shell_returns_to_prompt": True}


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("archive", type=Path, help="pinned OpenCode archive or candidate executable")
    parser.add_argument("--candidate-config", type=Path, help="launch settings for a local daemon executable")
    parser.add_argument("output", type=Path)
    workflows = parser.add_mutually_exclusive_group()
    workflows.add_argument("--only-workspace-picker", action="store_true")
    workflows.add_argument("--only-working-tree", action="store_true",
                           help="capture a linked worktree diff without editing the checkout")
    workflows.add_argument("--only-prompt-controls", action="store_true")
    workflows.add_argument("--only-decisions", action="store_true",
                           help="capture permission and form replies without other terminal workflows")
    options = parser.parse_args()
    output = options.output.resolve()
    output.mkdir(parents=True, exist_ok=True)
    with tempfile.TemporaryDirectory(prefix="opcode42-tui-v2-terminal-") as temp:
        root = Path(temp).resolve()
        try:
            daemon = select_daemon(options.archive, options.candidate_config, root)
        except (ValueError, OSError) as error:
            parser.error(str(error))
        executable = root / "opcode-tui"
        subprocess.run(["go", "build", "-o", str(executable), "./cmd/opcode-tui"], cwd=REPO, check=True)
        result = {}
        run_all = not (options.only_workspace_picker or options.only_working_tree
                       or options.only_prompt_controls or options.only_decisions)
        if run_all:
            attach(output, root, executable, daemon.binary, daemon.settings)
            result.update(prompts(output, root, executable, daemon.binary, daemon.settings))
        if run_all or options.only_decisions:
            result.update(decisions(output, root, executable, daemon.binary, daemon.settings))
        if run_all or options.only_working_tree:
            result.update(workspace_review(output, root, executable, daemon.binary, daemon.settings,
                                           working_tree_only=options.only_working_tree))
        if run_all or options.only_workspace_picker:
            result.update(workspace_switch(output, root, executable, daemon.binary, daemon.settings))
        if run_all or options.only_prompt_controls:
            result.update(prompt_controls(output, root, executable, daemon.binary, daemon.settings))
        (output / "evidence.json").write_text(json.dumps({**terminal_evidence(daemon, executable), **result}, indent=2) + "\n")
    print(output)


if __name__ == "__main__":
    main()
