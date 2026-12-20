#!/usr/bin/env python3
"""Compare automation timers, prompt delivery and Code Mode state with stock V2."""

from concurrent.futures import ThreadPoolExecutor
from contextlib import ExitStack, contextmanager
from datetime import datetime
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
import sys
from threading import Event, Thread
from zoneinfo import ZoneInfo

sys.dont_write_bytecode = True
from capture import probe
from capture_v2_persistent_restart import process, until, vanished
from released_process_fixture import isolated_environment
from v2_bootstrap_fixture import PASSWORD, USER, pair_checks, prepare, server
from v2_instruction_fixture import message_text, provider
from v2_mcp_fixture import ECHO

BASE = "/api/experimental/automation"
SESSION = "/api/session"
OWNER = "ses_automation_prompt"
TEXT = "Write a short workspace status line."
MODEL = {"providerID": "fixture", "id": "scripted", "variant": "default"}
ANSWER = "The fixture workspace is ready."


@contextmanager
def fetch_fixture(release=None):
    calls = []
    release = release or Event()

    class Handler(BaseHTTPRequestHandler):
        def log_message(self, *_):
            pass

        def handle_fixture(self):
            body = self.rfile.read(int(self.headers.get("Content-Length", "0"))).decode()
            calls.append((self.path, self.command, body, self.headers.get("Authorization"), self.headers.get("Content-Type")))
            if self.path in ("/submit", "/denied-redirect"):
                self.send_response(303 if self.path == "/submit" else 302)
                self.send_header("Location", sink + ("/reply" if self.path == "/submit" else "/denied"))
                self.end_headers()
                return
            if self.path == "/hold":
                release.wait(timeout=10)
            payload = b'{"fixture":true}'
            self.send_response(200)
            self.send_header("Content-Type", "application/json")
            self.send_header("X-Fixture", "worker")
            self.send_header("Content-Length", str(len(payload)))
            self.end_headers()
            try:
                self.wfile.write(payload)
            except (BrokenPipeError, ConnectionResetError):
                if self.path != "/hold":
                    raise

        do_GET = do_POST = handle_fixture

    with ExitStack() as stack:
        def listener():
            server = stack.enter_context(ThreadingHTTPServer(("127.0.0.1", 0), Handler))
            thread = Thread(target=server.serve_forever, daemon=True)
            thread.start()
            stack.callback(server.shutdown)
            return f"http://127.0.0.1:{server.server_port}"

        sink = listener()
        origin = listener()
        stack.callback(release.set)
        yield origin, sink, calls


def exercise(daemon, state):
    env = isolated_environment(state)
    workspace, *_ = prepare(state, env)
    checks, model_calls = {}, []

    def chat(text, _):
        model_calls.append(text)
        return {"role": "assistant", "content": ANSWER}, "stop"

    def call(label, method, route, body=None, status=200, *, auth=True):
        reply = probe(port, method, route, USER if auth else None, body, password=PASSWORD)
        if reply["status"] != status:
            raise ValueError(f"{daemon.source} {label}: expected {status}, got {reply!r}")
        if status == 401:
            checks[label] = reply
        elif status >= 400:
            checks[label] = reply["body"]
        return (reply.get("body") or {}).get("data")

    def check(label, value, expected):
        if value != expected:
            raise ValueError(f"{daemon.source} {label}: expected {expected!r}, got {value!r}")
        checks[label] = value

    def transcripts(session):
        route = f"{SESSION}/{session}/message?order=asc"
        return call("read transcript", "GET", route)

    def delivery(row, target, text, due, agent=None, *, run=1, suffix=""):
        def finished():
            result = transcripts(target)
            for index, message in enumerate(result):
                if message.get("text") == text and any(message_text(later) == ANSWER for later in result[index + 1:]):
                    return result
            return None

        messages = until(finished, "automated prompt finished")
        received = next(message for message in messages if message.get("text") == text)
        metadata = received["metadata"]["automation"]
        expected_id = f"msg_{row['id']}_{run}{suffix}"
        check("run ID is deterministic " + text, received["id"] == expected_id, True)
        check("prompt run metadata " + text, {**metadata, "id": metadata["id"] == row["id"],
                                               "dueAt": metadata["dueAt"] == due}, {
            "id": True, "name": row["name"], "run": run, "dueAt": True, "late": False,
        })
        if agent:
            session = call("read child", "GET", SESSION + "/" + target)
            check("child inherits agent, parent and model", (session["agent"], session["parentID"], session["model"]),
                  (agent, OWNER, MODEL))

    with provider(*(Event() for _ in range(4)), chat_override=chat) as (config, _, _), fetch_fixture() as (origin, sink, http_calls):
        echo_log = state / "automation-mcp.jsonl"
        echo = {"type": "local", "command": [sys.executable, str(ECHO), "automation", str(echo_log)]}
        settings = {**config, "timezone": "America/New_York", "mcp": {"servers": {"fixture-echo": echo}}}
        env["OPENCODE_FLAGS"] = "full_codemode,machines"
        env["OPENCODE_CONFIG_CONTENT"] = json.dumps(settings)
        with server(daemon, state, workspace, env) as (port, _, _):
            call("create owner", "POST", SESSION, {
                "id": OWNER, "title": "Automation parent", "agent": "build", "model": MODEL,
                "location": {"directory": str(workspace)},
                "permissions": [{"action": "shell", "resource": "*", "effect": "deny"}],
            })
            base = {"name": "Scheduled status", "sessionID": OWNER,
                    "trigger": {"type": "every", "every": "1 hour"}, "action": {"type": "prompt", "prompt": TEXT}}
            call("create requires authentication", "POST", BASE, base, 401, auth=False)
            call("create with missing owner", "POST", BASE, {**base, "sessionID": "ses_automation_missing"}, 404)
            call("run rejects an invalid ID", "POST", BASE + "/invalid/run", status=400)
            call("run with missing ID", "POST", BASE + "/aut_missing/run", status=404)
            call("assignment-only shell still needs permission", "POST", BASE, {**base, "action": {
                "type": "shell", "command": "fixture_variable=never",
            }}, 403)
            for label, trigger in (
                ("nonpositive duration", {"type": "every", "every": "0 minutes"}),
                ("short duration", {"type": "every", "every": "30 seconds"}),
                ("malformed duration", {"type": "every", "every": "none"}),
                ("invalid zone", {"type": "every", "every": "1 hour", "tz": "No/Such_Zone"}),
                ("invalid at", {"type": "at", "at": "last Tuesday"}),
                ("invalid cron arity", {"type": "cron", "cron": "0 8 *"}),
                ("too frequent cron", {"type": "cron", "cron": "*/5 * * * * *"}),
                ("unreachable cron", {"type": "cron", "cron": "0 0 31 2 *"}),
                ("event requires a tool", {"type": "event", "server": "test", "event": "fixture"}),
            ):
                call(label, "POST", BASE, {**base, "trigger": trigger}, 400)
            call("expiration before schedule", "POST", BASE, {**base, "expires": "in 10 minutes"}, 400)
            call("prompt needs a recipient", "POST", BASE, {key: value for key, value in base.items()
                                                           if key != "sessionID"}, 400)
            call("contradictory targets", "POST", BASE, {**base, "action": {
                **base["action"], "to": {"session": OWNER, "subagent": "explore"},
            }}, 400)
            cron = call("configured cron", "POST", BASE, {**base, "trigger": {"type": "cron", "cron": "0 9 * * Mon"}})
            next_due = datetime.fromtimestamp(cron["nextDueAt"] / 1000, ZoneInfo("America/New_York"))
            check("cron uses named timezone", (cron["tz"], next_due.weekday(), next_due.hour, next_due.minute),
                  ("America/New_York", 0, 9, 0))
            call("remove cron", "DELETE", BASE + "/" + cron["id"], status=204)

            default = call("create direct prompt", "POST", BASE, base)
            default_run = f"{BASE}/{default['id']}/run"
            call("run requires authentication", "POST", default_run, status=401, auth=False)
            run = call("run direct prompt", "POST", default_run)
            check("manual prompt preserves schedule", (run["nextDueAt"], run["runCount"], run["lastOutput"]),
                  (default["nextDueAt"], 1, "Prompted " + OWNER))
            checks["manual prompt preserves schedule"] = True
            delivery(default, OWNER, TEXT, run["lastRunAt"])

            child_text = "Check the README and report its title."
            child = call("create subagent prompt", "POST", BASE, {**base, "name": "Scheduled child",
                         "action": {"type": "prompt", "prompt": child_text, "to": {"subagent": "explore"}}})
            child_run = call("run subagent prompt", "POST", BASE + "/" + child["id"] + "/run")
            child_id = "ses_" + child["id"] + "_1"
            check("deterministic child launched", child_run["lastOutput"] == "Started subagent " + child_id, True)
            delivery(child, child_id, child_text, child_run["lastRunAt"], "explore")
            check("child does not report to parent", [row["type"] for row in transcripts(OWNER) if row["type"] == "subagent"], [])

            one_text = "Confirm the requested one-shot ran."
            one = call("relative one-shot", "POST", BASE, {**base, "name": "Once",
                       "trigger": {"type": "at", "at": "in 400 millis"},
                       "action": {"type": "prompt", "prompt": one_text}})
            due = one["nextDueAt"]
            check("relative trigger stored as an instant", datetime.fromisoformat(one["trigger"]["at"].replace("Z", "+00:00")).timestamp()
                  == due / 1000, True)
            delivery(one, OWNER, one_text, due)
            completed = call("read consumed one-shot", "GET", BASE + "/" + one["id"])
            check("one-shot stays complete", (completed["status"], completed["runCount"], "nextDueAt" in completed),
                  ("done", 1, False))
            call("run rejects a completed timer", "POST", f"{BASE}/{one['id']}/run", status=400)
            def code(name, source, **fields):
                return {**base, "name": name, "action": {"type": "code", "code": source, **fields}}

            payload = code("State and handoff", """
                const value = (input.state?.value ?? 0) + args.step;
                console.log("run=" + runs + " value=" + value);
                if (input.now !== now) throw new Error("inconsistent clock");
                if (runs === 0) return {state: {value}};
                return {state: {value}, done: true, send: {prompt: args.message}};
            """, args={"step": 3, "message": "Summarize the computed status."})
            script = call("create Code Mode automation", "POST", BASE, payload)
            path = BASE + "/" + script["id"]
            first = call("record first Code Mode run", "POST", path + "/run")
            check("state and logs without a model call",
                  (first["state"], first["lastOutput"], first["runCount"], len(model_calls)),
                  ({"value": 3}, "run=0 value=3", 1, 3))
            check("manual Code Mode preserves next timer", first["nextDueAt"] == script["nextDueAt"], True)
            missed = call("create timer Code Mode automation", "POST", BASE, {
                **code("Run once", 'console.log("timer"); return {state: {runs}};'),
                "trigger": {"type": "at", "at": "in 400 millis"},
            })
            def timer_finished():
                observed = call("read Code Mode timer", "GET", BASE + "/" + missed["id"])
                return observed if observed["status"] == "done" else None
            timed = until(timer_finished, "scheduled Code Mode execution")
            check("timer runs Code Mode once and completes", (timed["runCount"], timed["state"], timed["lastOutput"]),
                  (1, {"runs": 0}, "timer"))

            ask_owner = "ses_automation_tool_ask"
            ask_path = SESSION + "/" + ask_owner
            call("create owner with a scoped ask", "POST", SESSION, {
                "id": ask_owner, "title": "Tools approval", "agent": "build", "model": MODEL,
                "location": {"directory": str(workspace)},
                "permissions": [{"action": "edit", "resource": "restricted.txt", "effect": "ask"}],
            })
            restricted_code = code("Restricted edit", """
                await tools.write({path: "restricted.txt", content: "must remain absent"});
                return {state: true};
            """)
            call("HTTP cannot approve a scoped ask", "POST", BASE, {**restricted_code, "sessionID": ask_owner}, 403)
            check("HTTP creation leaves no pending approval", call("pending asks", "GET", ask_path + "/permission"), [])

            native_code = code("Native effects", """
                const shell = await tools.shell({command: "printf automation"});
                const write = await tools.write({path: "automation.txt", content: shell.output});
                return {state: {exit: shell.exitCode, wrote: write.includes("automation.txt")}};
            """)
            native_owner = "ses_automation_native"
            native_path = SESSION + "/" + native_owner
            call("create tools owner", "POST", SESSION, {
                "id": native_owner, "title": "Native tools", "agent": "build", "model": MODEL,
                "location": {"directory": str(workspace)},
            })
            tools = call("create approved tools", "POST", BASE, {**native_code, "sessionID": native_owner})
            tools_path = BASE + "/" + tools["id"]
            result = call("run approved tools", "POST", tools_path + "/run")
            check("shell and edit run with existing permission",
                  (result["runCount"], result.get("state"), (workspace / "automation.txt").read_text()),
                  (1, {"exit": 0, "wrote": True}, "automation"))
            restricted = call("create before policy change", "POST", BASE, {**restricted_code, "sessionID": native_owner})

            file_owner = "ses_automation_files"
            call("create Code Mode file owner", "POST", SESSION, {
                "id": file_owner, "title": "File globals", "agent": "build", "model": MODEL,
                "location": {"directory": str(workspace)},
                "permissions": [{"action": "read", "resource": "*", "effect": "allow"},
                                {"action": "external_directory", "resource": "*", "effect": "allow"},
                                {"action": "read", "resource": "private.txt", "effect": "deny"},
                                {"action": "read", "resource": "glob-fixture/private", "effect": "deny"}],
            })
            literal = '{"note":"await tools.automation.create({})",\n"value":42}'
            source = "\n".join(["// @input: document <<'EOF'", literal, "EOF", """
                import { write as writeFile } from "bun";
                const name = path.resolve("automation-file.json");
                const count = await Bun.write(name, inputs.document);
                const file = Bun.file(name);
                const absent = Bun.file("unwritten-code-file");
                const stats = await file.stat();
                const first = await file.slice(0, 1).bytes();
                const binary = Bun.file("automation-file.bin");
                await binary.write(new Uint8Array([0, 255, 127]));
                const copied = await writeFile("automation-copy.bin", binary);
                let missingError;
                try { await writeFile("automation-missing/file", "ignored", {createPath: false}); }
                catch (error) { missingError = error.code; }
                return {state: {copied, missingError, name: path.relative(path.resolve("."), file.name), json: await file.json(),
                                count, type: file.type, first: first[0], isFile: stats.isFile(),
                                absent: !(await absent.exists())}};
            """])
            file_code = call("create automation with a multiline input and file global", "POST", BASE, {
                **code("File globals", source), "sessionID": file_owner,
            })
            file_run = call("run automation with file global", "POST", BASE + "/" + file_code["id"] + "/run")
            check("multiline data reaches the file instead of the tool catalog",
                  (file_run.get("lastOutcome"), file_run.get("state"), (workspace / "automation-file.json").read_text()),
                  ("fired", {"name": "automation-file.json", "json": json.loads(literal), "count": len(literal),
                             "type": "application/json;charset=utf-8", "first": 123, "isFile": True, "absent": True,
                             "copied": 3, "missingError": "ENOENT"}, literal))
            check("Bun preserves binary bytes and createPath false",
                  (list((workspace / "automation-copy.bin").read_bytes()), (workspace / "automation-missing").exists()),
                  ([0, 255, 127], False))
            (workspace / "private.txt").write_text("restricted input")
            protected = call("create automation with scoped read denial", "POST", BASE, {
                **code("Protected read", 'return {state: await Bun.file("private.txt").text()};'),
                "sessionID": file_owner,
            })
            read_denied = call("run protected file read", "POST", BASE + "/" + protected["id"] + "/run")
            check("Bun file obeys scoped read denial",
                  (read_denied["lastOutcome"], read_denied["runCount"], "state" in read_denied), ("failed", 0, False))
            call("reject broken multiline input", "POST", BASE, code("Broken input", "// @input: x <<'EOF'\nunfinished"), 400)
            file_restricted = call("create Bun edit before scoped ask", "POST", BASE, {
                **code("Restricted Bun write", 'await Bun.write("restricted.txt", "must remain absent");'),
                "sessionID": file_owner,
            })

            glob_root = workspace / "glob-fixture"
            for name in ("src/main.ts", "src/sub/helper.ts", ".hidden/note.ts", "src/readme.md", "private/secret.txt"):
                file = glob_root / name
                file.parent.mkdir(parents=True, exist_ok=True)
                file.write_text(name)
            (glob_root / "empty").mkdir()
            (glob_root / "link.ts").symlink_to(glob_root / "src/main.ts")
            (glob_root / "linked-dir").symlink_to(glob_root / "src", target_is_directory=True)
            glob = call("create Bun glob automation", "POST", BASE, {**code("Glob results", """
                const glob = new Bun.Glob("**/*.ts");
                const paths = glob.scanSync({cwd: "glob-fixture"}).sort();
                const hidden = (await glob.scan({cwd: "glob-fixture", dot: true})).sort();
                const absolute = glob.scanSync({cwd: "glob-fixture", absolute: true})
                    .map((name) => path.relative(path.resolve("glob-fixture"), name)).sort();
                const literal = new Bun.Glob("link.ts").scanSync({cwd: "glob-fixture", onlyFiles: false});
                const local = new Bun.Glob("local:" + path.resolve("glob-fixture/src") + "/*.ts").scanSync();
                return {state: {paths, hidden, absolute, literal, local: local.map((name) => name.startsWith("local:") && path.basename(name)),
                                matchesHidden: glob.match(".hidden/note.ts")}};
            """), "sessionID": file_owner})
            glob_run = call("run Bun glob", "POST", BASE + "/" + glob["id"] + "/run")
            regular = ["src/main.ts", "src/sub/helper.ts"]
            check("Bun glob respects dot options, absolute results and non-followed symlinks",
                  (glob_run["lastOutcome"], glob_run.get("state")),
                  ("fired", {"paths": regular, "hidden": [".hidden/note.ts", *regular], "absolute": regular,
                             "literal": ["link.ts"], "local": ["main.ts"], "matchesHidden": True}))
            restricted_glob = call("create glob for a denied root", "POST", BASE, {
                **code("Denied glob", 'return {state: new Bun.Glob("**/*").scanSync({cwd: "glob-fixture/private"})};'),
                "sessionID": file_owner,
            })
            rejected_glob = call("glob denied root", "POST", BASE + "/" + restricted_glob["id"] + "/run")
            check("a denied glob root exposes no entries",
                  (rejected_glob["lastOutcome"], rejected_glob["runCount"], "state" in rejected_glob),
                  ("failed", 0, False))

            mcp_script = call("create namespaced MCP automation", "POST", BASE, code("MCP result", """
                return {state: await tools["fixture-echo"].echo({text: "marker"})};
            """))
            mcp_path = BASE + "/" + mcp_script["id"] + "/run"
            mcp_run = call("run namespaced MCP tool", "POST", mcp_path)
            check("automation receives MCP output", (mcp_run["runCount"], mcp_run.get("state")),
                  (1, "automation:marker"))

            fetch_owner = "ses_automation_fetch"
            call("create fetch owner", "POST", SESSION, {
                "id": fetch_owner, "title": "Fetch globals", "agent": "build", "model": MODEL,
                "location": {"directory": str(workspace)},
                "permissions": [
                    {"action": action, "resource": "*", "effect": "allow"}
                    for action in ("read", "external_directory", "webfetch")
                ] + [{"action": "webfetch", "resource": sink + "/denied", "effect": "deny"}],
            })
            (workspace / "fetch-body.txt").write_text("fixture upload")
            fetching = call("create automation with fetch", "POST", BASE, {**code("Fetch response", """
                const response = await fetch(args + "/submit#ignore", {
                    method: "POST", headers: {Authorization: "fixture-only"}, body: Bun.file("fetch-body.txt"),
                });
                return {state: {status: response.status, path: new URL(response.url).pathname,
                                redirected: response.redirected, marker: response.headers.get("x-fixture"),
                                json: await response.json()}};
            """, args=origin), "sessionID": fetch_owner})
            fetched = call("run fetch automation", "POST", BASE + "/" + fetching["id"] + "/run")
            check("fetch returns the streaming response and redirect metadata",
                  (fetched["lastOutcome"], fetched.get("state")),
                  ("fired", {"status": 200, "path": "/reply", "redirected": True,
                             "marker": "worker", "json": {"fixture": True}}))
            check("cross-origin redirect drops credentials, body and content type", http_calls[:],
                  [("/submit", "POST", "fixture upload", "fixture-only", "text/plain;charset=utf-8"),
                   ("/reply", "GET", "", None, None)])

            for label, target, reason in (
                ("redirect target", origin + "/denied-redirect", "Permission denied: webfetch"),
                ("credentialed URL", origin.replace("http://", "http://demo:fixture@"), "credentials in the URL"),
                ("file URL", (workspace / "fetch-body.txt").as_uri(), "filesystem access"),
            ):
                restricted_fetch = call("create " + label, "POST", BASE, {
                    **code("Fetch " + label, "return {state: await (await fetch(args)).text()};", args=target),
                    "sessionID": fetch_owner,
                })
                blocked_fetch = call("run " + label, "POST", BASE + "/" + restricted_fetch["id"] + "/run")
                check("fetch rejects " + label, (blocked_fetch["lastOutcome"], blocked_fetch["runCount"],
                      reason in blocked_fetch.get("lastOutput", "")), ("failed", 0, True))
            check("denied targets never receive a request", [row[0] for row in http_calls],
                  ["/submit", "/reply", "/denied-redirect"])

            (workspace / "sink.txt").write_text("previous content")
            sink_script = call("create writer and unlink automation", "POST", BASE, {**code("File mutations", """
                const file = Bun.file("sink.txt");
                const writer = file.writer({highWaterMark: 3});
                const first = writer.write("ab");
                const second = writer.write(new Uint8Array([99]));
                const third = writer.write("d");
                const flushed = writer.flush();
                const ended = writer.end();
                const copied = await Bun.write("stream-copy.json", await fetch(args + "/reply"));
                await Bun.file("glob-fixture/link.ts").unlink();
                let directoryError;
                try { await Bun.file("glob-fixture/empty").delete(); } catch (error) { directoryError = error.code; }
                return {state: {first, second, third, flushed, ended, copied, directoryError, text: await file.text()}};
            """, args=origin), "sessionID": file_owner})
            sink_run = call("run writer and unlink automation", "POST", BASE + "/" + sink_script["id"] + "/run")
            check("Bun writer replaces, appends, and writes a response",
                  (sink_run["lastOutcome"], sink_run.get("state"), json.loads((workspace / "stream-copy.json").read_text())),
                  ("fired", {"first": 2, "second": 1, "third": 1, "flushed": 1, "ended": 0,
                             "copied": 16, "directoryError": "EISDIR", "text": "abcd"}, {"fixture": True}))
            check("unlink removes only the symlink and never a directory",
                  ((glob_root / "link.ts").is_symlink(), (glob_root / "src/main.ts").is_file(), (glob_root / "empty").is_dir()),
                  (False, True, True))

            api_code = code("Edit and read current session", """
                const path = "opencode:///api/session/current";
                const updated = await fetch(path, {method: "PATCH", headers: {"content-type": "application/json"},
                                                  body: JSON.stringify({title: "Fetch current session"})});
                const response = await fetch(path);
                const stream = response.body.getReader();
                const decode = new TextDecoder();
                let text = "";
                while (true) {
                    const part = await stream.read();
                    if (part.done) break;
                    text += decode.decode(part.value, {stream: true});
                }
                text += decode.decode();
                return {state: {updated: updated.status, status: response.status, session: JSON.parse(text).data.title}};
            """)
            internal = call("create current-session API automation", "POST", BASE, {**api_code, "sessionID": fetch_owner})
            received = call("run authenticated current-session API request", "POST", BASE + "/" + internal["id"] + "/run")
            check("opencode URL dispatches inside the server for the owning session",
                  (received["lastOutcome"], received.get("state")), ("fired", {"updated": 204, "status": 200, "session": "Fetch current session"}))
            restricted_api = call("create API script with denied shell permission", "POST", BASE, api_code)
            denied_api = call("run API with denied shell permission", "POST", BASE + "/" + restricted_api["id"] + "/run")
            check("opencode URL obeys the equivalent shell permission",
                  (denied_api["lastOutcome"], denied_api["runCount"], "Permission denied: shell" in denied_api["lastOutput"]),
                  ("failed", 0, True))

            failure = call("create invalid-result automation", "POST", BASE, code(
                "Invalid result", "return {state: {unexpected: true}, send: {prompt: 'hello', to: {session: 'ses_other'}}};"))
            failed = call("run invalid-result automation", "POST", BASE + "/" + failure["id"] + "/run")
            check("invalid result leaves state and run count intact",
                  (failed["status"], failed["runCount"], "state" in failed, failed["lastOutcome"],
                   failed["lastOutput"].startswith("An automation must return nothing or { state?, done?, send? }:")),
                  ("active", 0, False, "failed", True))
            call("reject dynamic tool call", "POST", BASE, code(
                "Dynamic", 'const name = "shell"; return tools[name]({command: "echo unused"});'), 400)
            call("reject forbidden tool", "POST", BASE, code(
                "Forbidden", "return tools.automation.create({});"), 400)
            call("create denied owner", "POST", SESSION, {
                "id": "ses_automation_denied", "title": "Denied owner", "agent": "build", "model": MODEL,
                "location": {"directory": str(workspace)},
                "permissions": [{"action": "execute", "resource": "*", "effect": "deny"}],
            })
            call("deny Code Mode creation", "POST", BASE, {**payload, "sessionID": "ses_automation_denied"}, 403)

        env["OPENCODE_FLAGS"] = "full_codemode"
        env["OPENCODE_CONFIG_CONTENT"] = json.dumps({**settings,
            "permissions": [{"action": "edit", "resource": "restricted.txt", "effect": "ask"}],
            "mcp": {"servers": {"fixture-echo": {**echo, "codemode": False}}}})
        with server(daemon, state, workspace, env) as (port, _, _):
            second = call("run Code Mode after restart", "POST", path + "/run")
            check("restored state and completed run",
                  (second["state"], second["lastOutput"], second["runCount"], second["status"], "nextDueAt" in second),
                  ({"value": 6}, "Prompted " + OWNER + "\nrun=1 value=6", 2, "done", False))
            delivery(script, OWNER, payload["action"]["args"]["message"], second["lastRunAt"], run=2, suffix="_send")
            retried = call("run approved native tools after restart", "POST", tools_path + "/run")
            check("automation-specific approval survives restart",
                  (retried["runCount"], retried.get("state"), call("no stale approvals", "GET", native_path + "/permission")),
                  (2, {"exit": 0, "wrote": True}, []))
            rejected = call("run scoped edit", "POST", BASE + "/" + restricted["id"] + "/run")
            check("new scoped ask blocks the file change without an interactive request",
                  (rejected["runCount"], rejected["lastOutcome"], (workspace / "restricted.txt").exists(),
                   call("scoped approval requests", "GET", native_path + "/permission")),
                  (0, "failed", False, []))
            disabled_paths = call("run glob with machines flag off", "POST", BASE + "/" + glob["id"] + "/run")
            check("disabled machine paths do not interpret a local prefix",
                  (disabled_paths["lastOutcome"], disabled_paths.get("state", {}).get("local")), ("fired", []))
            file_denied = call("run Bun edit under new scoped ask", "POST", BASE + "/" + file_restricted["id"] + "/run")
            check("the Bun write leaves a scoped ask intact",
                  (file_denied["runCount"], file_denied["lastOutcome"], (workspace / "restricted.txt").exists(),
                   call("Bun permission requests", "GET", SESSION + "/" + file_owner + "/permission")),
                  (0, "failed", False, []))
            skipped = call("run after MCP tool leaves the catalog", "POST", mcp_path)
            check("removed MCP capability skips the run",
                  (skipped["runCount"], skipped["lastOutcome"], skipped["lastOutput"], skipped.get("state")),
                  (1, "skipped", "skipped: fixture-echo.echo unavailable", "automation:marker"))
            calls = [event["arguments"] for line in echo_log.read_text().splitlines()
                     if (event := json.loads(line))["method"] == "tools/call"]
            check("removed MCP capability does not dispatch again", calls, [{"text": "marker"}])
        env["OPENCODE_CONFIG_CONTENT"] = json.dumps({**config, "timezone": "America/New_York",
                                                    "permissions": [{"action": "execute", "resource": "*", "effect": "deny"}]})
        with server(daemon, state, workspace, env) as (port, _, _):
            rerun = call("deny execute after restart", "POST", BASE + "/" + failure["id"] + "/run")
            check("new execute denial is enforced during a run",
                  (rerun["lastOutcome"], rerun["runCount"], "state" in rerun,
                   "permission" in rerun["lastOutput"].lower()),
                  ("failed", 0, False, True))
    check("provider received all scheduled prompts exactly once", model_calls,
          [TEXT, child_text, one_text, payload["action"]["args"]["message"]])
    evidence = {**daemon.evidence(), "checks": checks}
    if daemon.source == "candidate-executable":
        env["OPENCODE_CONFIG_CONTENT"] = json.dumps(settings)
        def shell_started():
            pid = workspace / "interrupted.pid"
            return process(int(pid.read_text())) if pid.exists() and pid.stat().st_size else None

        common = {"trigger": {"type": "every", "every": "1 hour"}}
        shell = {**common, "sessionID": native_owner, "name": "Interrupted shell", "action": {"type": "code", "code": """
            await tools.shell({command: "echo started >> interrupted.starts; echo $$ > interrupted.pid; sleep 60"});
            return {state: true};
        """}}
        interrupted, child = interrupted_action(daemon, state, workspace, env, shell, shell_started)
        until(lambda: vanished([child]), "interrupted automation shell exit")
        if (workspace / "interrupted.starts").read_text() != "started\n":
            raise ValueError("the interrupted automation ran the shell again")
        evidence["interrupted_tool"] = {**interrupted, "shell_exited": True, "single_start": True}

        with fetch_fixture() as (endpoint, _, requests):
            post = {**common, "sessionID": fetch_owner, "name": "Interrupted fetch", "action": {
                "type": "code", "args": endpoint + "/hold", "code": """
                    await fetch(args, {method: "POST", body: "start"});
                    return {state: true};
                """,
            }}
            interrupted, _ = interrupted_action(daemon, state, workspace, env, post, lambda: list(requests))
            if [(path, method, body) for path, method, body, *_ in requests] != [("/hold", "POST", "start")]:
                raise ValueError(f"the interrupted automation repeated its POST: {requests!r}")
            evidence["interrupted_fetch"] = {**interrupted, "single_post": True}
    return evidence


def interrupted_action(daemon, state, workspace, env, payload, effect_started):
    """An interrupted Go run must pause before its schedule can repeat a side effect."""
    def api(port, method, route, body=None):
        reply = probe(port, method, route, USER, body, password=PASSWORD)
        if reply["status"] != 200:
            raise ValueError(f"automation restart {route}: {reply!r}")
        return reply["body"]["data"]

    with ThreadPoolExecutor() as client:
        with server(daemon, state, workspace, env, crash_on_exit=True) as (port, _, _):
            script = api(port, "POST", BASE, payload)
            path = BASE + "/" + script["id"]
            running = client.submit(api, port, "POST", path + "/run")

            def started():
                if running.done():
                    raise ValueError(f"automation finished before the crash: {running.result()!r}")
                return effect_started()

            effect = until(started, "interrupted automation effect")

        try:
            running.result()
        except (ConnectionError, OSError):
            pass
        else:
            raise ValueError("the interrupted request completed normally")

        with server(daemon, state, workspace, env) as (port, _, _):
            def paused():
                row = api(port, "GET", path)
                return row if row["status"] == "paused" else None

            settled = until(paused, "automation marked interrupted")
            if settled["lastOutcome"] != "failed" or settled["runCount"] or "state" in settled:
                raise ValueError(f"automation replayed or committed partial state: {settled!r}")
            return {"status": settled["status"], "outcome": settled["lastOutcome"],
                    "run_count": settled["runCount"]}, effect



if __name__ == "__main__":
    pair_checks(exercise, "V2 prompt and Code Mode automations", __doc__)
