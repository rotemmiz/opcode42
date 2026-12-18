#!/usr/bin/env python3
"""Extract the schemas used to decode native session writes from the pinned OpenAPI."""

import argparse
import json
from pathlib import Path

ROOT = Path(__file__).resolve().parents[2]
SOURCE = ROOT / "conformance/rewrite/openapi/v2.4.5.json"
TARGET = ROOT / "internal/serverv2/session_write_schema.json"
COMPONENT = "#/components/schemas/"
DEFINITION = "#/$defs/"


def generate():
    api = json.loads(SOURCE.read_bytes())
    components = api["components"]["schemas"]
    definitions = {}

    # The pinned source uses DateTimeUtcFromMillis for these fields, while
    # OpenAPI exposes their encoded type as a plain number.
    for name, component in components.items():
        if name == "Session.Info" or name.startswith("Session.Message."):
            time = component.get("properties", {}).get("time")
            if time is not None:
                for field in time["properties"].values():
                    field["$comment"] = "DateTimeUtcFromMillis"
    components["Session.Message.Assistant.Retry"]["properties"]["at"]["$comment"] = "DateTimeUtcFromMillis"

    def include(name, schema):
        if name not in definitions:
            definitions[name] = None
            definitions[name] = extract(schema)

    def extract(value):
        if isinstance(value, list):
            return [extract(item) for item in value]
        if not isinstance(value, dict):
            return value
        result = {}
        for key, item in value.items():
            if key == "$ref":
                if not item.startswith(COMPONENT):
                    raise ValueError(f"unsupported schema reference {item}")
                name = item.removeprefix(COMPONENT)
                include(name, components[name])
                result[key] = DEFINITION + name
            elif key == "properties":
                result[key] = {name: extract(schema) for name, schema in item.items()}
            elif key not in {"description", "examples", "example"}:
                result[key] = extract(item)
        # Effect strips extra keys and reports the first invalid field in declaration order.
        # Keep the property list for projecting structs and preserving that error ordering.
        if value.get("additionalProperties") is False:
            result["$comment"] = ",".join(value["properties"])
        return result

    def request(path, method="post"):
        return api["paths"][path][method]["requestBody"]["content"]["application/json"]["schema"]

    create = request("/api/session")
    imported = request("/api/experimental/session/import")
    # The import wire schema allows any JSON here. After the legacy aliases are
    # upgraded, the pinned protocol decodes those values as the public export union.
    exported = components["SessionTransfer.Data"]["properties"]["messages"]
    imported["properties"]["messages"] = exported
    # The Effect runtime rejects null for this optional key even though the
    # OpenAPI emitter represents the output schema as nullable.
    location = components["Session.Message.LocationSwitched"]["properties"]
    location["previous"] = {**location["previous"]["anyOf"][0], "title": "object | undefined"}
    include("create", create)
    include("import", imported)
    include("update", request("/api/session/{sessionID}", "patch"))
    include("fork", request("/api/session/{sessionID}/fork"))
    include("selectAgent", request("/api/session/{sessionID}/agent"))
    include("selectModel", request("/api/session/{sessionID}/model"))
    include("viewSession", request("/api/session/{sessionID}/view"))
    include("command", request("/api/session/{sessionID}/command"))
    include("prompt", request("/api/session/{sessionID}/prompt"))
    include("generate", request("/api/session/{sessionID}/generate"))
    include("generateText", request("/api/experimental/generate/text"))
    include("generateDecisions", request("/api/experimental/generate/decisions"))
    include("blobUpdate", request("/api/experimental/blob/{blobID}", "patch"))
    for action in ("write", "sync", "subscribe", "unsubscribe"):
        include("space" + action.capitalize(), request("/api/experimental/space/" + action))
    include("automationCreate", request("/api/experimental/automation"))
    include("machineAdd", request("/api/experimental/machine"))
    include("machineUpdate", request("/api/experimental/machine/{name}/update"))
    include("wellKnownAdd", request("/api/experimental/integration/wellknown"))
    include("voiceSession", request("/api/experimental/voice/session"))
    include("webSearch", request("/api/websearch"))
    include("artifactCreate", request("/api/experimental/artifacts"))
    include("artifactUpdate", request("/api/experimental/artifacts/{artifactID}", "patch"))
    include("generateVideo", request("/api/experimental/generate/video"))
    include("generateImage", request("/api/experimental/generate/image"))
    include("sessionMove", request("/api/session/{sessionID}/move"))
    include("sessionCompact", request("/api/session/{sessionID}/compact"))
    include("synthetic", request("/api/session/{sessionID}/synthetic"))
    include("sessionSkill", request("/api/experimental/session/{sessionID}/skill"))
    include("revertStage", request("/api/session/{sessionID}/revert/stage"))
    include("projectUpdate", request("/api/project/{projectID}", "patch"))
    include("worktreeCreate", request("/api/worktree"))
    include("worktreeRemove", request("/api/worktree", "delete"))
    include("worktreeRefresh", request("/api/worktree/refresh"))
    include("delivery", request("/api/session/{sessionID}/inbox/{inboxID}", "patch"))
    include("formCreate", request("/api/session/{sessionID}/form"))
    include("formReply", request("/api/session/{sessionID}/form/{formID}/reply"))
    include("permissionCreate", request("/api/session/{sessionID}/permission"))
    include("permissionReply", request("/api/session/{sessionID}/permission/{requestID}/reply"))
    include("permissionSavedUpdate", request("/api/permission/saved/{id}", "patch"))
    include("shellCreate", request("/api/shell"))
    include("sessionShell", request("/api/session/{sessionID}/shell"))
    include("sessionEnvironment", request("/api/session/{sessionID}/environment", "put"))
    include("ptyCreate", request("/api/pty"))
    include("ptyUpdate", request("/api/pty/{ptyID}", "put"))
    include("persistentPTYCreate", request("/api/experimental/session/{sessionID}/terminal"))
    include("persistentPTYUpdate", request("/api/experimental/persistent-pty/{ptyID}", "put"))
    include("mcpAdd", request("/api/experimental/mcp/{server}", "put"))
    include("configPatch", request("/api/experimental/config", "patch"))
    include("filesystemWatch", request("/api/experimental/fs/watch"))
    components["Credential.Value"]["title"] = "Credential.Value"
    include("credentialCreate", request("/api/credential"))
    include("credentialUpdate", request("/api/credential/{credentialID}", "patch"))
    include("integrationKey", request("/api/integration/{integrationID}/connect/key"))
    include("integrationExternal", request("/api/integration/{integrationID}/connect/external"))
    include("integrationCommand", request("/api/integration/{integrationID}/connect/command"))
    include("oauthStart", request("/api/integration/{integrationID}/connect/oauth"))
    include("oauthComplete", request("/api/integration/{integrationID}/connect/oauth/{attemptID}/complete"))
    include("pluginCheck", request("/api/plugin/check"))
    include("pluginUpdate", request("/api/plugin/update"))
    push = "/api/experimental/push"
    include("pushRegister", request(push + "/device/{deviceID}", "put"))
    include("pushDeviceUpdate", request(push + "/device/{deviceID}", "patch"))
    include("pushBell", request(push + "/session/{sessionID}", "put"))
    include("pushSettings", request(push + "/settings", "put"))
    schema = {
        "$schema": "https://json-schema.org/draft/2020-12/schema",
        "$comment": "Generated from conformance/rewrite/openapi/v2.4.5.json by generate_session_write_schema.py",
        "$defs": definitions,
    }
    return json.dumps(schema, ensure_ascii=False, indent=2) + "\n"


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--check", action="store_true")
    args = parser.parse_args()
    content = generate()
    if args.check:
        if TARGET.read_text() != content:
            parser.exit(1, f"{TARGET.relative_to(ROOT)} is stale. Run {Path(__file__).relative_to(ROOT)}.\n")
    else:
        TARGET.write_text(content)


if __name__ == "__main__":
    main()
