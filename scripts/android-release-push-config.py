#!/usr/bin/env python3
"""Generate opt-in Firebase and relay resources for the production Android APK."""

import argparse
import ipaddress
import json
import os
from pathlib import Path
import re
from urllib.parse import urlsplit
import xml.etree.ElementTree as ET


PACKAGE = "dev.opcode42.app"
CONFIG_ENV = "ANDROID_RELEASE_FIREBASE_CONFIG_JSON"
RELAY_ENV = "ANDROID_RELEASE_PUSH_RELAY_PROVISION_URL"
RESOURCE_FILE = "opcode42_release_push.xml"


class ConfigError(ValueError):
    """A build-input error safe for release logs."""


def object_field(parent, name, expected):
    value = parent.get(name) if isinstance(parent, dict) else None
    if not isinstance(value, expected):
        raise ConfigError(f"Missing or invalid Firebase field: {name}")
    return value


def text_field(parent, name):
    value = object_field(parent, name, str)
    if not value.strip() or value != value.strip() or any(not char.isprintable() for char in value):
        raise ConfigError(f"Missing or invalid Firebase field: {name}")
    return value


def package_name(client):
    info = client.get("client_info") if isinstance(client, dict) else None
    android = info.get("android_client_info") if isinstance(info, dict) else None
    return android.get("package_name") if isinstance(android, dict) else None


def firebase_resources(raw):
    try:
        document = json.loads(raw)
    except (ValueError, RecursionError):
        raise ConfigError(f"{CONFIG_ENV} must contain valid google-services.json") from None

    project = object_field(document, "project_info", dict)
    project_id = text_field(project, "project_id")
    sender = text_field(project, "project_number")
    if not re.fullmatch(r"[1-9][0-9]*", sender):
        raise ConfigError("Missing or invalid Firebase field: project_number")

    clients = object_field(document, "client", list)
    release_clients = [client for client in clients if package_name(client) == PACKAGE]
    if len(release_clients) != 1:
        raise ConfigError("Firebase field client must contain exactly one dev.opcode42.app Android client")
    client, = release_clients
    app_id = text_field(object_field(client, "client_info", dict), "mobilesdk_app_id")
    if not re.fullmatch(rf"1:{sender}:android:[0-9a-fA-F]+", app_id):
        raise ConfigError("Firebase field mobilesdk_app_id must be an Android app ID for project_number")

    keys = object_field(client, "api_key", list)
    key = next((item for item in keys if isinstance(item, dict) and "current_key" in item), None)
    return {
        "firebase_project_id": project_id,
        "firebase_application_id": app_id,
        "firebase_api_key": text_field(key, "current_key"),
        "firebase_messaging_sender_id": sender,
    }


def valid_host(host):
    if host.startswith("["):
        try:
            ipaddress.IPv6Address(host[1:-1])
            return "%" not in host
        except ValueError:
            return False
    labels = host.removesuffix(".").split(".")
    if len(labels) > 1 and not labels[-1][:1].isalpha():
        try:
            ipaddress.IPv4Address(host)
            return True
        except ValueError:
            return False
    return all(re.fullmatch(r"[a-zA-Z0-9](?:[a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?", label) for label in labels)


def relay_url(value):
    error = ConfigError(f"{RELAY_ENV} must be an absolute HTTPS URL without credentials or a fragment")
    if (any(char.isspace() or not char.isprintable() for char in value)
            or any(char in value for char in '"<>\\^`{|}#')
            or re.search(r"%(?![0-9a-fA-F]{2})", value)):
        raise error
    try:
        parts = urlsplit(value)
        authority = re.fullmatch(r"(\[[0-9a-fA-F:.]+\]|[a-zA-Z0-9.-]+)(?::[0-9]+)?", parts.netloc)
        port = parts.port
    except ValueError:
        raise error from None
    if (parts.scheme != "https" or not authority or not valid_host(authority[1])
            or any(char in parts.path for char in "[]") or (port is not None and not 1 <= port <= 65535)):
        raise error
    return value


def write_resources(destination, resources):
    root = ET.Element("resources")
    for name, value in resources.items():
        # XML and Android's string resource parser each apply their own escaping.
        literal = value.replace("\\", "\\\\").replace('"', '\\"')
        ET.SubElement(root, "string", name=name, translatable="false", formatted="false").text = f'"{literal}"'
    output = destination / "values" / RESOURCE_FILE
    output.parent.mkdir(parents=True, exist_ok=True)
    ET.indent(root)
    ET.ElementTree(root).write(output, encoding="utf-8", xml_declaration=True)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("res_directory", type=Path)
    args = parser.parse_args()
    try:
        if not (config := os.environ.get(CONFIG_ENV)):
            raise ConfigError(f"{CONFIG_ENV} is required")
        if not (relay := os.environ.get(RELAY_ENV)):
            raise ConfigError(f"{RELAY_ENV} is required")

        resources = firebase_resources(config)
        resources["opcode42_push_relay_provision_url"] = relay_url(relay)
        write_resources(args.res_directory, resources)
    except ConfigError as error:
        parser.exit(1, f"{error}\n")
    except OSError:
        parser.exit(1, "Could not write Android release push resources\n")


if __name__ == "__main__":
    main()
