"""Admit and record one native V2 turn for a paired benchmark attempt."""

from pathlib import Path
import secrets
import socket
from urllib.parse import quote, urlencode

from capture import probe
from model_v2_history import same_path
from released_server_transport_fixture import require_identity, server_info


MODEL = {"providerID": "fixture", "id": "scripted", "variant": "default"}
HTTP_TIMEOUT = 8
PAGE_SIZE = 8
MAX_PAGES = 32
BASE_TIME = 1_730_000_000_000


class TurnTimeout(TimeoutError):
    """A launched server accepted the prompt but did not settle the turn."""


def require(condition, message):
    if not condition:
        raise RuntimeError(message)


class SessionAPI:
    def __init__(self, port, password):
        self.port = port
        self.password = password
        self.probes = []

    def call(self, method, route, body=None, *, status=200, timeout=HTTP_TIMEOUT):
        response = probe(self.port, method, route, "opencode", body, password=self.password, timeout=timeout)
        self.probes.append({"method": method, "path": route, "status": response["status"]})
        require(response["status"] == status, f"{method} {route}: expected HTTP {status}, got {response['status']}")
        if status == 204:
            return None
        require(response["media_type"] == "application/json", f"{method} {route}: expected JSON")
        return response["body"]

    def identity(self, process, version):
        address = ("127.0.0.1", self.port)
        anonymous, _ = server_info(address)
        status, info = server_info(address, password=self.password)
        require(anonymous == 401 and status == 200, "V2 discovery did not require Basic authentication")
        require_identity(info, process.pid, version, "paired model attempt discovery")
        return {"anonymous_status": anonymous, "authenticated_status": status, "info": info}


def seed_payload(case, session_id, project_id, workspace, model=MODEL):
    tokens = {"input": 0, "output": 0, "reasoning": 0, "cache": {"read": 0, "write": 0}}
    messages = []
    for index, entry in enumerate(case.history, 1):
        timestamp = BASE_TIME + index
        row = {"id": f"msg_0000000000{index:02d}modelpair", "time": {"created": timestamp}, "type": entry["role"]}
        if row["type"] == "user":
            row["text"] = entry["text"]
        else:
            row["time"]["completed"] = timestamp
            row.update(agent="build", model=model, cost=0, tokens=tokens, finish="stop",
                       content=[{"type": "text", "text": entry["text"]}])
        messages.append(row)
    return {
        "info": {"id": session_id, "projectID": project_id, "title": "Paired model fixture",
                 "location": {"directory": str(workspace)}, "cost": 0, "tokens": tokens,
                 "time": {"created": BASE_TIME, "updated": BASE_TIME + len(messages)},
                 "agent": "build", "model": model, "permissions": case.permissions},
        "messages": messages,
    }


def open_session(api, case, workspace, model=MODEL):
    scope = urlencode({"location[directory]": str(workspace)})
    location = api.call("GET", "/api/location?" + scope)
    require(same_path(location["directory"], Path("."), workspace), "V2 resolved a different benchmark location")
    session_id = "ses_" + secrets.token_hex(12)
    seed = None
    if case.history:
        seed = seed_payload(case, session_id, location["project"]["id"], workspace, model)
        created = api.call("POST", "/api/experimental/session/import", seed)["data"]
    else:
        created = api.call("POST", "/api/session", {
            "id": session_id, "title": "Paired model fixture",
            "location": {"directory": str(workspace)}, "model": model, "permissions": case.permissions,
        })["data"]
    require(created["id"] == session_id, "session admission changed the fixture ID")
    route = "/api/session/" + quote(session_id, safe="")
    session = api.call("GET", route)["data"]
    require(session["id"] == session_id and session["projectID"] == location["project"]["id"]
            and same_path(session["location"]["directory"], Path("."), workspace),
            "daemon returned a different session or workspace")
    require(session.get("permissions") == case.permissions and session.get("model") == model,
            "daemon returned different session rules or model selection")
    return route, session, seed


def admit_turn(api, route, session_id, prompt):
    message_id = "msg_" + secrets.token_hex(12)
    receipt = api.call("POST", route + "/prompt", {"id": message_id, "text": prompt})["data"]
    require(receipt["id"] == message_id and receipt["sessionID"] == session_id and receipt["type"] == "user"
            and receipt["payload"]["text"] == prompt, "daemon changed the admitted user message")
    return receipt


def wait_for_turn(api, session_id, timeout=HTTP_TIMEOUT):
    try:
        api.call("POST", "/api/experimental/session/" + quote(session_id, safe="") + "/wait", status=204, timeout=timeout)
    except (TimeoutError, socket.timeout) as error:
        raise TurnTimeout("the admitted turn did not settle before the fixture timeout") from error


def collect_history(api, route):
    rows, pages = [], []
    ids, cursors = set(), set()
    path = route + "/message?" + urlencode({"order": "asc", "limit": PAGE_SIZE})
    for _ in range(MAX_PAGES):
        page = api.call("GET", path)
        pages.append(page)
        data = page["data"]
        require(isinstance(data, list) and len(data) <= PAGE_SIZE, "history page exceeds the requested bound")
        for row in data:
            require(row["id"] not in ids, "daemon repeated history message IDs while paging")
            ids.add(row["id"])
        rows.extend(data)
        cursor = (page.get("cursor") or {}).get("next")
        if not data or not cursor:
            return {"data": rows}, pages
        require(cursor not in cursors, "daemon repeated a history cursor")
        cursors.add(cursor)
        path = route + "/message?" + urlencode({"cursor": cursor, "limit": PAGE_SIZE})
    raise RuntimeError("history page limit exceeded")
