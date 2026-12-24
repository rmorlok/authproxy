"""Verify model-visible result mapping without requiring the optional framework."""

import copy
import json
import unittest
from unittest.mock import patch

from authproxy_tools import APIError, CredentialError, ProtocolError, TransportError
from authproxy_tools._langchain_result import (
    diagnostic_content,
    failure_diagnostic,
    result_content,
)


class ResultContentTests(unittest.TestCase):
    """Verify that rendering preserves information without modifying the artifact."""

    def test_ordered_content_blocks_and_explicit_fallbacks(self):
        result = {
            "isError": False,
            "content": [
                {"type": "text", "text": "Ordered text", "provider": {"source": "upstream"}},
                {"type": "image", "data": "aW1hZ2U=", "mimeType": "image/png"},
                {"type": "audio", "data": "YXVkaW8=", "mimeType": "audio/wav"},
                {"type": "resource_link", "name": "agenda", "uri": "custom:agenda"},
                {"type": "resource", "resource": {"uri": "custom:note", "text": "Notes"}},
                {"type": "resource", "resource": {"uri": "custom:blob", "blob": "YmluYXJ5"}},
                {"type": "future_block", "data": "future-provider-data"},
            ],
        }
        original = copy.deepcopy(result)

        # Image content uses the framework representation. Other blocks either
        # show their text/reference or point explicitly to the full artifact.
        blocks = result_content(result)
        self.assertEqual(len(blocks), 7)
        self.assertEqual(blocks[0], {"type": "text", "text": "Ordered text"})
        self.assertEqual(
            blocks[1], {"type": "image", "base64": "aW1hZ2U=", "mime_type": "image/png"}
        )
        self.assertIn("Audio content", blocks[2]["text"])
        self.assertIn("agenda (custom:agenda)", blocks[3]["text"])
        self.assertIn("custom:note", blocks[4]["text"])
        self.assertIn("Notes", blocks[4]["text"])
        self.assertIn("Binary resource: custom:blob", blocks[5]["text"])
        self.assertIn("Unsupported content block", blocks[6]["text"])
        for block in (blocks[2], blocks[5], blocks[6]):
            self.assertIn("ToolResult artifact", block["text"])
        rendered = json.dumps(blocks)
        self.assertNotIn("YXVkaW8=", rendered)
        self.assertNotIn("YmluYXJ5", rendered)
        self.assertNotIn("future-provider-data", rendered)
        self.assertEqual(result, original)

    def test_malformed_blocks_get_a_reference(self):
        # Invalid payload shapes must never become an apparently usable image
        # or resource, but the host can still inspect the original artifact.
        content = [
            None,
            {"type": "text"},
            {"type": "image", "data": "encoded"},
            {"type": "image", "data": [], "mimeType": "image/png"},
            {"type": "resource_link", "name": "no uri"},
            {"type": "resource", "resource": {"uri": "custom:x"}},
            {"type": "resource", "resource": {"uri": "custom:x", "text": "t", "blob": "b"}},
        ]
        blocks = result_content({"isError": False, "content": content})
        self.assertEqual(len(blocks), len(content))
        for block in blocks:
            self.assertEqual(block["type"], "text")
            self.assertIn("ToolResult artifact", block["text"])

    def test_structured_content_is_visible_even_when_empty(self):
        # A JSON-only result, including explicitly null/empty values, remains
        # visible. No structuredContent field means the result is genuinely empty.
        for structured, expected in (
            (None, "null"),
            ({}, "{}"),
            ([], "[]"),
            (False, "false"),
            (0, "0"),
            ("", '""'),
            ({"value": 9007199254740993}, '{"value":9007199254740993}'),
        ):
            with self.subTest(structured=structured):
                self.assertEqual(
                    result_content({
                        "isError": False,
                        "content": [],
                        "structuredContent": structured,
                    }),
                    [{"type": "text", "text": expected}],
                )
        self.assertEqual(
            result_content({"isError": False, "content": []}),
            [{"type": "text", "text": "Tool completed with no content."}],
        )

    def test_equivalent_json_text_not_duplicated(self):
        for text, structured in (
            ('{"b": [1, 2], "a": false}', {"a": False, "b": [1, 2]}),
            ("null", None),
            ("[]", []),
            ("hello", "hello"),
            ('"hello"', "hello"),
        ):
            with self.subTest(text=text):
                original_block = {"type": "text", "text": text}
                self.assertEqual(
                    result_content({
                        "isError": False,
                        "content": [original_block],
                        "structuredContent": structured,
                    }),
                    [original_block],
                )

        # Python compares False == 0, but those are distinct JSON values. Prose
        # and excessively nested JSON text also do not represent this value.
        for text in ("false", "ordinary prose", "[" * 2000 + "0" + "]" * 2000):
            with self.subTest(text=text[:20]):
                blocks = result_content({
                    "isError": False,
                    "content": [{"type": "text", "text": text}],
                    "structuredContent": 0,
                })
                self.assertEqual(len(blocks), 2)
                self.assertEqual(blocks[-1]["text"], "0")

    def test_unrenderable_structured_content_has_an_artifact_reference(self):
        # Python versions have different JSON encoder recursion limits. Model
        # an encoder failure directly to verify the fallback on all versions.
        with patch(
            "authproxy_tools._langchain_result._canonical_json",
            side_effect=RecursionError,
        ):
            blocks = result_content({
                "isError": False, "content": [], "structuredContent": [[None]],
            })
        self.assertEqual(len(blocks), 1)
        self.assertIn("Structured JSON content", blocks[0]["text"])
        self.assertIn("ToolResult artifact", blocks[0]["text"])

    def test_formed_error_leads_with_execution_state(self):
        # Partial content on a Tool error remains available, while the model
        # sees the public error and execution evidence first.
        result = {
            "isError": True,
            "error": {
                "code": "UPSTREAM_FAILURE", "message": "Unable to finish",
                "executionState": "mayHaveExecuted", "details": {"extra": "artifact-only"},
            },
            "content": [{"type": "text", "text": "Partial progress"}],
            "structuredContent": {"partial": True},
        }
        blocks = result_content(result)
        self.assertEqual(
            blocks[0]["text"],
            "UPSTREAM_FAILURE: Unable to finish\nExecution state: mayHaveExecuted",
        )
        self.assertEqual(blocks[1]["text"], "Partial progress")
        self.assertEqual(blocks[2]["text"], '{"partial":true}')
        self.assertNotIn("artifact-only", json.dumps(blocks))


class FailureDiagnosticTests(unittest.TestCase):
    """Verify stable API and local diagnostic codes without leaking failure data."""

    def test_api_status_codes_and_stale_revision(self):
        for status_code, code in (
            (400, "invalid_request"),
            (401, "authentication_failed"),
            (403, "permission_denied"),
            (404, "tool_not_found"),
            (409, "TOOL_REVISION_CHANGED"),
            (413, "request_too_large"),
            (500, "invocation_failed"),
        ):
            with self.subTest(status=status_code):
                uncertain = status_code == 500
                diagnostic = failure_diagnostic(APIError(status_code, may_have_executed=uncertain))
                self.assertEqual(diagnostic["code"], code)
                self.assertEqual(diagnostic["httpStatus"], status_code)
                self.assertEqual(diagnostic["mayHaveExecuted"], uncertain)
                self.assertEqual(
                    diagnostic["executionState"],
                    "mayHaveExecuted" if uncertain else "notStarted",
                )
                if status_code == 409:
                    self.assertIn("Refresh", diagnostic["message"])
                self.assertIn(
                    diagnostic["executionState"], diagnostic_content(diagnostic)[0]["text"]
                )

    def test_sdk_failures_hide_raw_exception_messages(self):
        # These messages could contain sensitive caller data if application
        # code raises a failure directly. The adapter uses its own safe text.
        for error, code, uncertain in (
            (ValueError("private-input"), "local_error", False),
            (CredentialError("private-token"), "authentication_failed", False),
            (TransportError("private-network", may_have_executed=True), "invocation_failed", True),
            (ProtocolError("private-response", may_have_executed=True), "invocation_failed", True),
        ):
            with self.subTest(error=type(error).__name__):
                diagnostic = failure_diagnostic(error)
                self.assertEqual(diagnostic["code"], code)
                self.assertEqual(diagnostic["mayHaveExecuted"], uncertain)
                self.assertNotIn("httpStatus", diagnostic)
                self.assertNotIn("private-", json.dumps(diagnostic))
                self.assertNotIn("private-", json.dumps(diagnostic_content(diagnostic)))
