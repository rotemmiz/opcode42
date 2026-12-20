#!/usr/bin/env python3
"""Pair V2 web-search routes with local providers and pinned upstream wire contracts."""

import contextlib
import json
import sys
import time
from urllib.parse import urlsplit

sys.dont_write_bytecode = True
from capture import normalize, probe
from capture_v2_persistent_restart import until
from loopback_tls_fixture import loopback_tls_proxy
from released_process_fixture import isolated_environment
from v2_bootstrap_fixture import FixtureHTTPHandler, PASSWORD, USER, loopback_http, pair_checks, prepare, server
from v2_mcp_fixture import scoped

ROUTE = "/api/websearch"
PROVIDERS = ROUTE + "/provider"
URL = "https://result.example.invalid/"
HIT = {"url": URL, "title": "Fixture result", "content": "A useful result", "time": {}}
HOSTS = dict(exa="mcp.exa.ai", firecrawl="mcp.firecrawl.dev", parallel="search.parallel.ai",
             tavily="api.tavily.com", tinyfish="agent.tinyfish.ai")
TOOLS = dict(exa="web_search_exa", firecrawl="firecrawl_search", parallel="web_search", tinyfish="search")
OUTPUT = {
    "exa": "Title: Fixture result\nURL: " + URL + "\nPublished: 2025-08-01\nHighlights:\nA useful result",
    "firecrawl": json.dumps({"success": True, "data": {"web": [{"url": URL, "title": "Fixture result",
                                                             "description": "A useful result"}]}}),
    "tinyfish": json.dumps({"results": [{"url": URL, "title": "Fixture result", "snippet": "A useful result"}]}),
}


@contextlib.contextmanager
def providers(state, calls):
    """Serve the product's fixed hostnames with a fixture CA. Never open an upstream connection."""
    ids = {host: identifier for identifier, host in HOSTS.items()}

    class Provider(FixtureHTTPHandler):
        def do_POST(self):
            identifier = ids[self.headers["Host"]]
            body = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
            route = urlsplit(self.path)
            relevant = ("Authorization", "Mcp-Session-Id", "X-API-Key", "X-Client-Name",
                        "X-Tavily-Access-Mode", "X-TinyFish-Access-Mode")
            calls.append([identifier, route.path, route.query, body,
                          {name: self.headers[name] for name in relevant if self.headers.get(name)}])
            args = body.get("params", {}).get("arguments", body)
            query = args.get("query", args.get("objective", ""))
            if query == "limited-" + identifier:
                self.reply(429, {})
                return
            if identifier == "tavily":
                self.reply(200, {"results": [{key: HIT[key] for key in ("url", "title", "content")}]})
                return
            method = body["method"]
            if method == "initialize":
                self.send_response(200)
                self.send_header("Mcp-Session-Id", "fixture-search-session")
                self.send_header("Content-Type", "application/json")
                self.end_headers()
                self.wfile.write(b'{}')
                return
            if method == "notifications/initialized":
                self.reply(202, {})
                return
            if body["params"]["name"] != TOOLS[identifier]:
                self.reply(400, {})
                return
            if query == "unauthorized":
                self.reply(401, {})
                return
            result = {"content": [{"type": "text", "text": OUTPUT.get(identifier, "structured")}]}
            if query == "tool error":
                result["isError"] = True
            if identifier == "parallel":
                result["structuredContent"] = {"search_id": "search-fixture", "session_id": "session-fixture", "results": [
                    {"url": URL, "title": "Fixture result", "excerpts": ["A useful result"], "publish_date": "2025-08-01"},
                ]}
            payload = {"jsonrpc": "2.0", "id": 1, "result": result}
            if identifier == "exa":
                notification = '{"jsonrpc":"2.0","method":"notifications/progress","id":9}'
                sse = f"data: {notification}\n\nevent: message\ndata: {json.dumps(payload)}\n\n"
                self.reply(200, sse.encode(), "text/event-stream")
            else:
                self.reply(200, payload)

    with loopback_tls_proxy(state, ids, Provider) as proxy:
        yield proxy


def exercise(daemon, state):
    env = isolated_environment(state)
    workspace, linked, nested, _, disabled, *_ = prepare(state, env)
    (linked / "opencode.json").write_text('{"websearch":{"provider":"parallel"}}')
    (disabled / "opencode.json").write_text('{"websearch":false}')
    (nested / "opencode.json").write_text(json.dumps({"websearch": {"provider": "exa"}, "policies": [
        {"action": "websearch.use", "resource": "exa", "effect": "deny"},
        {"action": "integration.use", "resource": "parallel", "effect": "deny"},
    ]}))
    random_scope = state / "random workspace"
    random_scope.mkdir()
    (random_scope / "opencode.json").write_text(json.dumps({"websearch": {"provider": "random"}, "policies": [
        {"action": "websearch.use", "resource": identifier, "effect": "deny"}
        for identifier in ("firecrawl", "parallel", "tinyfish", "opencode")
    ]}))
    plugin_scope = state / "plugin workspace"
    plugin_scope.mkdir()
    plugin = state / "search-plugin"
    plugin.mkdir()
    (plugin / "package.json").write_text('{"name":"fixture-search","type":"module","exports":"./index.js"}')
    (plugin_scope / "opencode.json").write_text(json.dumps({"plugins": [{"package": str(plugin)}]}))
    (plugin / "index.js").write_text("""
export default {
  id: "fixture-search",
  async setup(ctx) {
    await ctx.websearch.transform((editor) => {
      editor.add({
        id: "fixture",
        name: "Fixture Search",
        async execute({query}, {signal}) {
          if (query === "invalid result") return [{ url: "https://example.invalid/" }]
          if (query === "failure") throw new Error("private error detail")
          return [{ url: "https://plugin.example.invalid/", title: query, time: { published: 0 } }]
        },
      })
      editor.default.set("fixture")
    })
  },
}
""")
    checks, request_log = {}, []
    paths = {str(directory): f"<{directory.name}>" for directory in (workspace, linked, nested, disabled, plugin_scope, random_scope)}

    def call(label, route, *, body=None, status=200, auth=USER, post=False, record=True):
        response = probe(port, "POST" if post or body is not None else "GET", route, auth, body, password=PASSWORD)
        if response["status"] != status:
            raise ValueError(f"{daemon.source} {label}: expected {status}, got {response!r}")
        if record:
            checks[label] = normalize(response, paths)
        return (response.get("body") or {}).get("data")

    def await_provider(route, identifier):
        for _ in range(80):
            if any(item["id"] == identifier for item in call("providers ready", route, record=False)):
                return
            time.sleep(0.05)
        raise ValueError(f"{daemon.source}: provider {identifier} did not become available")

    class Console(FixtureHTTPHandler):
        def do_GET(self):
            status = 200 if self.path == "/console/api/v2/config" else 404
            self.reply(status, {"websearch": {"provider": "opencode"}} if status == 200 else {})

        def do_POST(self):
            body = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
            request_log.append(["console", self.path, body, self.headers.get("Authorization"), self.headers.get("X-Org-Id")])
            self.reply(200, {"providerID": "opencode", "results": [HIT]})

    env.update(EXA_API_KEY="fixture-exa-env", TINYFISH_API_KEY="fixture-tinyfish")
    with providers(state, request_log) as proxy, loopback_http(Console) as console:
        env.update(proxy)
        with server(daemon, state, workspace, env) as (port, _, _):
            call("list authentication", PROVIDERS, status=401, auth=None)
            call("query authentication", ROUTE, body={"query": "fixture"}, status=401, auth=None)
            await_provider(PROVIDERS, "tavily")
            for directory, identifier in ((workspace, "tavily"), (linked, "parallel"), (nested, "tavily"),
                                          (disabled, "tavily"), (plugin_scope, "fixture")):
                await_provider(scoped(PROVIDERS, directory), identifier)
            catalog = call("provider catalog", PROVIDERS)
            if [item["id"] for item in catalog] != list(HOSTS):
                raise ValueError(f"Unexpected search catalog {catalog!r}")
            paths[str(state / "missing")] = "<missing>"
            call("missing location", scoped(PROVIDERS, state / "missing"), status=404)
            call("missing body", ROUTE, post=True, status=400)
            call("invalid query", ROUTE, body={"query": False}, status=400)
            call("invalid provider", ROUTE, body={"query": "fixture", "providerID": 3}, status=400)
            call("unknown provider", ROUTE, body={"query": "fixture", "providerID": "missing"}, status=400)
            call("required provider", ROUTE, body={"query": "fixture"}, status=400)
            call("disabled default", scoped(ROUTE, disabled), body={"query": "fixture"}, status=400)
            call("disabled explicit override", scoped(ROUTE, disabled), body={"query": "fixture", "providerID": "tavily"})
            call("configured provider", scoped(ROUTE, linked), body={"query": "fixture"})
            call("managed provider catalog", scoped(PROVIDERS, nested))
            call("managed search denial", scoped(ROUTE, nested), body={"query": "fixture", "providerID": "exa"}, status=400)
            call("managed integration denial", scoped(ROUTE, nested), body={"query": "fixture", "providerID": "parallel"}, status=400)
            call("managed removed default", scoped(ROUTE, nested), body={"query": "fixture"}, status=400)
            for identifier in HOSTS:
                data = call("query " + identifier, ROUTE, body={"query": "fixture", "providerID": identifier})
                hit = {**HIT, "time": {"published": 1754006400000} if identifier in ("exa", "parallel") else {}}
                if data != {"providerID": identifier, "results": [hit]}:
                    raise ValueError(f"Unexpected {identifier} result {data!r}")
            call("explicit auth failure", ROUTE, body={"query": "unauthorized", "providerID": "exa"}, status=503)
            call("MCP tool failure", ROUTE, body={"query": "tool error", "providerID": "exa"}, status=503)
            call("saved key", "/api/integration/exa/connect/key", body={"key": "fixture-exa-saved"}, status=204)
            call("selected key search", ROUTE, body={"query": "saved", "providerID": "exa"})
            call("plugin catalog", scoped(PROVIDERS, plugin_scope))
            call("plugin default", scoped(ROUTE, plugin_scope), body={"query": "λ plugin"})
            call("plugin invalid output", scoped(ROUTE, plugin_scope), body={"query": "invalid result"}, status=503)
            call("plugin error", scoped(ROUTE, plugin_scope), body={"query": "failure"}, status=503)
            call("plugin scoped away", ROUTE, body={"query": "fixture", "providerID": "fixture"}, status=400)
            # Built-in providers can appear before the location's search policy is applied.
            random_catalog = scoped(PROVIDERS, random_scope)
            until(lambda: [item["id"] for item in call("random providers", random_catalog, record=False)]
                  == ["exa", "tavily"], "random search policy", timeout=4)
            random_query = scoped(ROUTE, random_scope)
            before = len(request_log)
            initial = call("random initial", random_query, body={"query": "first"}, record=False)["providerID"]
            other = {"exa": "tavily", "tavily": "exa"}[initial]
            request = {"query": "limited-" + initial}
            fallback = call("random fallback", random_query, body=request, record=False)["providerID"]
            preferred = call("random affinity", random_query, body={"query": "again"}, record=False)["providerID"]
            forced = call("explicit selection in cooldown", random_query, body={
                "providerID": initial, "query": "explicit",
            }, record=False)["providerID"]
            attempted = [row[0] for row in request_log[before:]]
            if (fallback, preferred, forced) != (other, other, initial) or attempted != [initial, initial, other, other, initial]:
                raise ValueError(f"Unexpected rate-limit failover: {attempted!r}")
            checks["random failover and explicit override"] = True
            del request_log[before:]
            call("console key", "/api/credential", body={"id": "search-console", "integrationID": "opencode", "value": {
                "type": "key", "key": "fixture-console", "metadata": {"server": console + "/console", "orgID": "search-org"},
            }}, record=False)
            await_provider(PROVIDERS, "opencode")
            call("console catalog", PROVIDERS)
            call("console explicit query", ROUTE, body={"query": "through console", "providerID": "opencode"})
            call("console default", ROUTE, body={"query": "console default"})
            call("local selection over Console", scoped(ROUTE, linked), body={"query": "local selection"})
        with server(daemon, state, workspace, env) as (port, _, _):
            await_provider(PROVIDERS, "exa")
            call("saved key after restart", ROUTE, body={"query": "after restart", "providerID": "exa"})
    if not any(row[0] == "exa" and row[2] == "exaApiKey=fixture-exa-env" for row in request_log):
        raise ValueError("Exa did not receive its environment key")
    if not any(row[0] == "exa" and row[2] == "exaApiKey=fixture-exa-saved" for row in request_log):
        raise ValueError("Exa did not receive its selected key")
    if not any(row[0] == "tinyfish" and row[-1].get("Mcp-Session-Id") == "fixture-search-session" for row in request_log):
        raise ValueError("TinyFish did not carry the initialized session")
    if not all(row[-2:] == ["Bearer fixture-console", "search-org"] for row in request_log if row[0] == "console"):
        raise ValueError("Console did not receive its selected credential")
    checks["provider wire requests"] = request_log
    return {**daemon.evidence(), "checks": checks}


if __name__ == "__main__":
    pair_checks(exercise, "V2 web search", __doc__)
