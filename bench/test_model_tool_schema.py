from decimal import Decimal
import json
import unittest

from model_tool_schema import check_arguments


def tool(name, fields, required=(), **keywords):
    return {"type": "function", "function": {"name": name, "parameters": {
        "type": "object", "properties": fields, "required": list(required),
        "additionalProperties": False, **keywords,
    }}}


class ToolArgumentSchema(unittest.TestCase):
    def test_stock_read_checks_types_required_keys_bounds_and_known_zero(self):
        catalog = [tool("read", {
            "path": {"type": "string", "description": "File to read"},
            "offset": {"type": "integer", "minimum": 0},
        }, required=["path"])]
        for raw, expected in (
            ('{"path":"marker.txt","offset":0}', True),
            (b'{"path":"marker.txt"}', True),
            ('{"path":"marker.txt","offset":false}', False),
            ('{"path":"marker.txt","offset":-1}', False),
            ('{"path":"marker.txt","offset":1.25}', False),
            ('{"offset":0}', False),
            ('{"path":"marker.txt","invented":true}', False),
        ):
            with self.subTest(raw=raw):
                self.assertIs(check_arguments("read", raw, catalog), expected)

    def test_stock_exclusive_minimum_for_search(self):
        catalog = [tool("grep", {
            "pattern": {"type": "string", "minLength": 1},
            "limit": {"type": "integer", "exclusiveMinimum": 0},
        }, required=["pattern"])]
        for body, expected in (({"pattern": "marker", "limit": 0}, False),
                               ({"pattern": "marker", "limit": 1}, True),
                               ({"pattern": "", "limit": 1}, False)):
            with self.subTest(body=body):
                self.assertIs(check_arguments("grep", json.dumps(body), catalog), expected)

    def test_stock_min_items_and_nested_required_fields(self):
        catalog = [tool("question", {"questions": {
            "type": "array", "minItems": 1,
            "items": {"type": "object", "properties": {"question": {"type": "string"}},
                      "required": ["question"], "additionalProperties": False},
        }}, required=["questions"])]
        for body, expected in (({"questions": []}, False), ({"questions": [{}]}, False),
                               ({"questions": [{"question": "Continue?"}]}, True),
                               ({"questions": [{"question": "Continue?", "extra": True}]}, False)):
            with self.subTest(body=body):
                self.assertIs(check_arguments("question", json.dumps(body), catalog), expected)

    def test_stock_literal_start_pattern(self):
        catalog = [tool("subagent", {"sessionID": {"type": "string", "pattern": "^ses"}})]
        self.assertIs(check_arguments("subagent", '{"sessionID":"ses_123"}', catalog), True)
        self.assertIs(check_arguments("subagent", '{"sessionID":"prefix_ses_123"}', catalog), False)
        self.assertIs(check_arguments("subagent", '{"sessionID":"\u017fes_123"}', catalog), False)

    def test_symmetric_constraints_and_exact_json_equality(self):
        catalog = [tool("test", {
            "short": {"type": "string", "maxLength": 1},
            "items": {"type": "array", "maxItems": 1, "items": {"enum": [1]}},
            "count": {"type": "integer", "exclusiveMaximum": 2},
            "nested": {"const": {"flag": [False, 1]}},
        })]
        self.assertIs(check_arguments("test", '{"short":"x","items":[1.0],"count":1,"nested":{"flag":[false,1]}}',
                                      catalog), True)
        for raw in ('{"short":"xx"}', '{"items":[1,1]}', '{"items":[true]}', '{"count":2}',
                    '{"nested":{"flag":[0,1]}}'):
            with self.subTest(raw=raw):
                self.assertIs(check_arguments("test", raw, catalog), False)

    def test_malformed_arguments_are_invalid_and_missing_bytes_are_unknown(self):
        catalog = [tool("read", {})]
        for raw in ("{", '["marker.txt"]', "null", '{"same":0,"same":0}', '{"offset":NaN}', b'{"x":"\xff"}', {}):
            with self.subTest(raw=raw):
                self.assertIs(check_arguments("read", raw, catalog), False)
        self.assertIsNone(check_arguments("read", None, catalog))

    def test_unadvertised_tool_and_catalog_ambiguity(self):
        read = tool("read", {})
        self.assertIs(check_arguments("unavailable", "{}", [read]), False)
        self.assertIs(check_arguments("read", "{}", []), False)
        self.assertIsNone(check_arguments("read", "{}", None))
        self.assertIsNone(check_arguments("read", "{}", [read, read]))
        self.assertIsNone(check_arguments("read", "{}", [read, {}]))
        self.assertIsNone(check_arguments("read", "{}", [{"type": "function", "function": {"name": "read"}}]))

    def test_unknown_dialect_keywords_patterns_and_invalid_schema_metadata_are_unknown(self):
        for schema in (
            {"$schema": "http://json-schema.org/draft-04/schema#"},
            {"properties": {"path": {"format": "uri"}}},
            {"properties": {"path": {"pattern": "(?i)^ses"}}},
            {"properties": {"path": {"pattern": "[a-z]+"}}},
            {"properties": {"offset": {"exclusiveMinimum": True}}},
            {"properties": {"questions": {"minItems": -1}}},
            {"required": ["path", "path"]},
        ):
            with self.subTest(schema=schema):
                catalog = [tool("read", {}, **schema)]
                self.assertIsNone(check_arguments("read", "{}", catalog))

    def test_decimal_bounds_preserve_wire_precision(self):
        bound = Decimal("0.100000000000000005")
        catalog = [tool("test", {"value": {"type": "number", "minimum": bound}})]
        self.assertIs(check_arguments("test", '{"value":0.1}', catalog), False)
        self.assertIs(check_arguments("test", '{"value":0.100000000000000005}', catalog), True)

        catalog = [tool("test", {"value": {"type": "number", "maximum": 1}})]
        self.assertIs(check_arguments("test", '{"value":1.0000000000000000001}', catalog), False)
        self.assertIs(check_arguments("test", '{"value":1e400}', catalog), False)
        self.assertIs(check_arguments("test", '{"value":0.12}', catalog), True)

    def test_rounded_float_constraints_are_unknown(self):
        for rule in ({"minimum": 0.1}, {"enum": [0.1]}, {"const": {"nested": [0.1]}}):
            with self.subTest(rule=rule):
                self.assertIsNone(check_arguments("test", '{"value":0.1}', [tool("test", {"value": rule})]))

    def test_decimal_enum_and_const_match_exactly_in_nested_values(self):
        bound = Decimal("0.100000000000000005")
        catalog = [tool("test", {
            "value": {"enum": [bound]},
            "nested": {"const": {"rates": [bound, 1, False]}},
        })]
        self.assertIs(check_arguments("test", '{"value":0.1}', catalog), False)
        self.assertIs(check_arguments("test", '{"value":0.100000000000000005}', catalog), True)
        self.assertIs(check_arguments("test", '{"nested":{"rates":[0.100000000000000005,1.0,false]}}', catalog), True)
        self.assertIs(check_arguments("test", '{"nested":{"rates":[0.100000000000000005,1.0,0]}}', catalog), False)


if __name__ == "__main__":
    unittest.main()
