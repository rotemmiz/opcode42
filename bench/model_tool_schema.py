"""Conservatively validate tool arguments against an advertised schema."""

from decimal import Decimal, DecimalException
import json
import math
import re

from model_provider_usage import parse_json


TYPES = {"object", "array", "string", "boolean", "integer", "number", "null"}
SIZES = {"minLength", "maxLength", "minItems", "maxItems"}
BOUNDS = {"minimum", "maximum", "exclusiveMinimum", "exclusiveMaximum"}
KEYWORDS = {
    "type", "properties", "required", "additionalProperties", "description",
    "items", "enum", "const", "pattern",
} | SIZES | BOUNDS
# The stock tool catalog uses ^ses. Accept literal ASCII patterns with an
# optional start anchor without assuming Python regex and ECMA-262 agree.
LITERAL_PATTERN = re.compile(r"\^?[A-Za-z0-9_ -]*", re.ASCII)


def number(value):
    return type(value) is int or (type(value) is float and math.isfinite(value))


def representable(value):
    if type(value) is float:
        return math.isfinite(value)
    if isinstance(value, list):
        return all(representable(item) for item in value)
    if isinstance(value, dict):
        return all(representable(item) for item in value.values())
    return True


def precise_float(text):
    value = float(text)
    if not math.isfinite(value) or Decimal(text) != Decimal(str(value)):
        raise ValueError("JSON number cannot be compared without losing precision")
    return value


def string_array(value):
    return (isinstance(value, list) and all(isinstance(item, str) for item in value)
            and len(set(value)) == len(value))


def schema_supported(schema):
    if type(schema) is bool:
        return True
    if not isinstance(schema, dict) or schema.keys() - KEYWORDS:
        return False
    kinds = schema.get("type", list(TYPES))
    if isinstance(kinds, str):
        kinds = [kinds]
    if not string_array(kinds) or not kinds or not set(kinds) <= TYPES:
        return False
    if "description" in schema and not isinstance(schema["description"], str):
        return False
    properties = schema.get("properties", {})
    if not isinstance(properties, dict) or not all(schema_supported(child) for child in properties.values()):
        return False
    if not string_array(schema.get("required", [])):
        return False
    if not all(schema_supported(schema[key]) for key in ("items", "additionalProperties") if key in schema):
        return False
    if "enum" in schema and (not isinstance(schema["enum"], list) or not schema["enum"]):
        return False
    if not all(representable(schema[key]) for key in ("enum", "const") if key in schema):
        return False
    if "pattern" in schema and (not isinstance(schema["pattern"], str)
                                or LITERAL_PATTERN.fullmatch(schema["pattern"]) is None):
        return False
    if any(type(schema[key]) is not int or schema[key] < 0 for key in SIZES & schema.keys()):
        return False
    return all(number(schema[key]) for key in BOUNDS & schema.keys())


def equal_json(left, right):
    if number(left) and number(right):
        return left == right
    if type(left) is not type(right):
        return False
    if isinstance(left, list):
        return len(left) == len(right) and all(equal_json(x, y) for x, y in zip(left, right))
    if isinstance(left, dict):
        return left.keys() == right.keys() and all(equal_json(value, right[key]) for key, value in left.items())
    return left == right


def argument_valid(value, schema):
    if type(schema) is bool:
        return schema
    types = {
        "object": isinstance(value, dict),
        "array": isinstance(value, list),
        "string": isinstance(value, str),
        "boolean": type(value) is bool,
        "integer": type(value) is int or (type(value) is float and value.is_integer()),
        "number": number(value),
        "null": value is None,
    }
    kinds = schema.get("type", TYPES)
    if isinstance(kinds, str):
        kinds = [kinds]
    if not any(types[kind] for kind in kinds):
        return False
    if "const" in schema and not equal_json(value, schema["const"]):
        return False
    if "enum" in schema and not any(equal_json(value, choice) for choice in schema["enum"]):
        return False
    if isinstance(value, dict):
        properties = schema.get("properties", {})
        additional = schema.get("additionalProperties", True)
        return (all(key in value for key in schema.get("required", []))
                and all(argument_valid(item, properties.get(key, additional)) for key, item in value.items()))
    if isinstance(value, list):
        return (schema.get("minItems", 0) <= len(value) <= schema.get("maxItems", len(value))
                and all(argument_valid(item, schema.get("items", True)) for item in value))
    if isinstance(value, str):
        if not schema.get("minLength", 0) <= len(value) <= schema.get("maxLength", len(value)):
            return False
        pattern = schema.get("pattern", "")
        return value.startswith(pattern[1:]) if pattern.startswith("^") else pattern in value
    if number(value):
        return (
            schema.get("minimum", value) <= value <= schema.get("maximum", value)
            and ("exclusiveMinimum" not in schema or value > schema["exclusiveMinimum"])
            and ("exclusiveMaximum" not in schema or value < schema["exclusiveMaximum"])
        )
    return True


def check_arguments(name, raw_arguments, tools):
    """Return True for checked-valid calls, False for invalid, None if unknown.

    Arguments must be a JSON object string. Unavailable argument bytes, unknown
    schemas, and ambiguous tool catalogs never establish a valid call.
    """
    if raw_arguments is None:
        return None
    if not isinstance(raw_arguments, (str, bytes, bytearray)):
        return False
    try:
        encoded = raw_arguments if isinstance(raw_arguments, str) else raw_arguments.decode("utf-8")
        arguments = parse_json(encoded)
    except (UnicodeError, ValueError):
        return False
    except RecursionError:
        return None
    if not isinstance(arguments, dict):
        return False
    if not isinstance(name, str) or not name or not isinstance(tools, list):
        return None

    functions = {}
    for tool in tools:
        if not isinstance(tool, dict) or tool.get("type") != "function":
            return None
        function = tool.get("function")
        if not isinstance(function, dict) or not isinstance(function.get("name"), str) or not function["name"]:
            return None
        if function["name"] in functions:
            return None
        functions[function["name"]] = function
    if name not in functions:
        return False
    schema = functions[name].get("parameters")
    try:
        if not isinstance(schema, dict) or not schema_supported(schema):
            return None
        # Strict parsing above rejected duplicate keys and non-JSON literals.
        # This pass detects decimal rounding before checking numeric bounds.
        json.loads(encoded, parse_float=precise_float)
        return argument_valid(arguments, schema)
    except (DecimalException, ValueError, RecursionError):
        return None
