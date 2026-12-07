"""Seed and independently check released web question and permission replies."""

import json

from capture import ROOT
from v2_fixture import request

QUESTION_TITLE = "Browser question fixture"
PERMISSION_TITLE = "Browser permission fixture"
ANSWER = {"q0": "Thorough", "q1": ["Browser", "Desktop"]}


def seed_decisions(port, workspace, password):
    question = request(port, "POST", "/api/session", {
        "title": QUESTION_TITLE, "location": {"directory": str(workspace)},
    }, password=password)["data"]
    form_path = f"/api/session/{question['id']}/form"
    form = request(port, "POST", form_path, {
        "id": "frm_released_web_question",
        "title": "Questions",
        "metadata": {"kind": "question"},
        "fields": [
            {
                "key": "q0", "title": "Mode", "description": "Which mode should the browser use?",
                "type": "string", "custom": True,
                "options": [{"value": label, "label": label} for label in ("Quick", "Thorough")],
            },
            {
                "key": "q1", "title": "Surfaces", "description": "Which surfaces should the browser check?",
                "type": "multiselect", "custom": True,
                "options": [{"value": label, "label": label} for label in ("Browser", "Desktop")],
            },
        ],
    }, password=password)["data"]
    pending_form = request(port, "GET", f"{form_path}/{form['id']}", password=password)["data"]
    if pending_form["state"] != {"status": "pending"}:
        raise RuntimeError("The seeded browser question was not pending")

    capture = json.loads((ROOT / "fixtures/android-interactions-v2.4.5.json").read_bytes())
    records = {row["name"]: row["request"] for row in capture["http"]}
    permission_session = request(port, "POST", "/api/session", {
        "title": PERMISSION_TITLE, "location": {"directory": str(workspace)},
        "permissions": records["owner-session-create"]["permissions"],
    }, password=password)["data"]
    resource = workspace / "browser-review.txt"
    resource.write_text("Released browser permission fixture\n")
    permission = records["permission-create"]
    permission_path = f"/api/session/{permission_session['id']}/permission"
    read_request = {
        **permission, "id": "per_released_web_read", "resources": [str(resource)], "save": [str(resource)],
    }
    pending = request(port, "POST", permission_path, read_request, password=password)["data"]
    pending_list = request(port, "GET", permission_path, password=password)["data"]
    if pending["effect"] != "ask" or [row["id"] for row in pending_list] != [pending["id"]]:
        raise RuntimeError("The seeded browser file-read permission was not pending")
    return {
        "question": {"title": QUESTION_TITLE, "session": question["id"], "id": form["id"], "answer": ANSWER},
        "permission": {"title": PERMISSION_TITLE, "session": permission_session["id"],
                       "id": pending["id"], "resource": str(resource), "request": read_request},
    }


def verify_decisions(port, decisions, password):
    question, permission = decisions["question"], decisions["permission"]
    answered = request(port, "GET", f"/api/session/{question['session']}/form/{question['id']}",
                       password=password)["data"]
    if answered["state"] != {"status": "answered", "answer": ANSWER}:
        raise RuntimeError("The submitted question answer did not persist on its own session")
    permission_path = f"/api/session/{permission['session']}/permission"
    remaining = request(port, "GET", permission_path, password=password)["data"]
    if remaining:
        raise RuntimeError("The file-read permission remained pending after Allow once")
    repeated = request(port, "POST", permission_path, {
        **permission["request"], "id": "per_released_web_read_repeat",
    }, password=password)["data"]
    if repeated["effect"] != "ask":
        raise RuntimeError("A repeated file read was not asked again after Allow once")
    return {"form": answered["state"], "permission_pending_after_reply": len(remaining),
            "repeated_permission_effect": repeated["effect"]}
