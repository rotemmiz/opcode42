"""Expected prompt skill content and receipt normalization for paired fixtures."""


def skill_prompt_text(name, instructions, directory, files=()):
    return "\n".join([
        f'<skill_content name="{name}">', f"# Skill: {name}", "", instructions, "",
        f"Base directory for this skill: {directory}",
        "Relative paths in this skill (e.g., scripts/, reference/) are relative to this base directory.",
        "Note: file list is sampled.", "", "<skill_files>", *(f"<file>{file}</file>" for file in files),
        "</skill_files>", "</skill_content>",
    ])


def normalize_prompt_receipt(reply):
    body = reply.get("body", {})
    row = body.get("data", {})
    time = row.get("time", {})
    if isinstance(time, dict) and set(time) == {"created"} and type(time["created"]) is int and time["created"] > 0:
        return {**reply, "body": {**body, "data": {key: value for key, value in row.items() if key != "time"}}}
    return reply
