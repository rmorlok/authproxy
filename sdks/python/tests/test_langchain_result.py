"""Verify model-visible result mapping without requiring the optional framework."""

import asyncio
import base64
import copy
import json
import unittest
from unittest.mock import patch

from authproxy_tools import APIError, CredentialError, ProtocolError, TransportError
from authproxy_tools._langchain_result import (
    DEFAULT_SUPPORTED_IMAGE_TYPES,
    diagnostic_content,
    failure_diagnostic,
    normalize_supported_image_types,
    result_content,
)


class ResultContentTests(unittest.IsolatedAsyncioTestCase):
    """Verify that rendering preserves information without modifying the artifact."""

    async def test_ordered_content_blocks_and_explicit_fallbacks(self):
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
        blocks = await result_content(result)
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

    async def test_malformed_blocks_get_a_reference(self):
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
        blocks = await result_content({"isError": False, "content": content})
        self.assertEqual(len(blocks), len(content))
        for block in blocks:
            self.assertEqual(block["type"], "text")
            self.assertIn("ToolResult artifact", block["text"])

    async def test_structured_content_is_visible_even_when_empty(self):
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
                    await result_content({
                        "isError": False,
                        "content": [],
                        "structuredContent": structured,
                    }),
                    [{"type": "text", "text": expected}],
                )
        self.assertEqual(
            await result_content({"isError": False, "content": []}),
            [{"type": "text", "text": "Tool completed with no content."}],
        )

    async def test_equivalent_json_text_not_duplicated(self):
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
                    await result_content({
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
                blocks = await result_content({
                    "isError": False,
                    "content": [{"type": "text", "text": text}],
                    "structuredContent": 0,
                })
                self.assertEqual(len(blocks), 2)
                self.assertEqual(blocks[-1]["text"], "0")

    async def test_unrenderable_structured_content_has_an_artifact_reference(self):
        # Python versions have different JSON encoder recursion limits. Model
        # an encoder failure directly to verify the fallback on all versions.
        with patch(
            "authproxy_tools._langchain_result._canonical_json",
            side_effect=RecursionError,
        ):
            blocks = await result_content({
                "isError": False, "content": [], "structuredContent": [[None]],
            })
        self.assertEqual(len(blocks), 1)
        self.assertIn("Structured JSON content", blocks[0]["text"])
        self.assertIn("ToolResult artifact", blocks[0]["text"])

    async def test_formed_error_leads_with_execution_state(self):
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
        blocks = await result_content(result)
        self.assertEqual(
            blocks[0]["text"],
            "UPSTREAM_FAILURE: Unable to finish\nExecution state: mayHaveExecuted",
        )
        self.assertEqual(blocks[1]["text"], "Partial progress")
        self.assertEqual(blocks[2]["text"], '{"partial":true}')
        self.assertNotIn("artifact-only", json.dumps(blocks))


class ImagePolicyTests(unittest.TestCase):
    """Verify that each loader captures a concrete, normalized image allowlist."""

    def test_defaults_and_overrides_are_immutable(self):
        self.assertEqual(
            normalize_supported_image_types(None),
            {"image/jpeg", "image/png", "image/gif", "image/webp"},
        )
        # Explicit empty configuration disables model-visible images.
        self.assertEqual(normalize_supported_image_types([]), frozenset())
        configured = [" IMAGE/TIFF; name=a.tif ", "image/tiff", "image/png"]
        supported = normalize_supported_image_types(configured)
        configured.clear()
        self.assertIsInstance(supported, frozenset)
        self.assertEqual(supported, {"image/tiff", "image/png"})

    def test_invalid_image_type_overrides_are_rejected(self):
        for invalid in (
            "image/png",
            b"image/png",
            42,
            [None],
            ["text/plain"],
            ["image/*"],
            ["image/"],
            ["image/p ng"],
            ["image/png/invalid"],
        ):
            with self.subTest(invalid=invalid):
                with self.assertRaises(ValueError):
                    normalize_supported_image_types(invalid)


class ImageRenderingTests(unittest.IsolatedAsyncioTestCase):
    """Exercise image conversion without modifying the original Tool result."""

    async def test_supported_images_use_normalized_media_types(self):
        result = {
            "isError": False,
            "content": [
                {"type": "image", "data": "YQ==", "mimeType": media_type}
                for media_type in (
                    " IMAGE/JPEG ; name=a.jpeg",
                    "image/png; profile=sRGB",
                    "image/gif",
                    "Image/WebP",
                    "image/svg+xml",
                    "image/tiff",
                )
            ],
        }
        original = copy.deepcopy(result)
        # The default formats are passed to the model with parameters removed.
        blocks = await result_content(result)
        self.assertEqual(
            blocks[:4],
            [
                {"type": "image", "base64": "YQ==", "mime_type": media_type}
                for media_type in ("image/jpeg", "image/png", "image/gif", "image/webp")
            ],
        )
        for block in blocks[4:]:
            self.assertIn("Unsupported image content", block["text"])
            self.assertIn("ToolResult artifact", block["text"])

        # A replacement allowlist opts into otherwise unsupported types.
        override = normalize_supported_image_types(["image/svg+xml"])
        blocks = await result_content(result, supported_image_types=override)
        self.assertEqual(
            blocks[4],
            {"type": "image", "base64": "YQ==", "mime_type": "image/svg+xml"},
        )
        for index in (0, 1, 2, 3, 5):
            self.assertEqual(blocks[index]["type"], "text")
        self.assertEqual(result, original)

    async def test_sync_converter_receives_source_bytes_and_allowlist(self):
        supported = normalize_supported_image_types(["image/png"])
        result = {
            "isError": False,
            "content": [
                {"type": "text", "text": "before"},
                {"type": "image", "mimeType": "IMAGE/PNG; name=a.png", "data": "YQ=="},
                {"type": "image", "mimeType": " IMAGE/SVG+XML ; charset=utf-8", "data": "YWJj\r\nZA=="},
                {"type": "text", "text": "after"},
            ],
        }
        original = copy.deepcopy(result)
        calls = []

        def converter(media_type, data, target_types):
            calls.append((media_type, data, target_types))
            return " IMAGE/PNG; name=converted.png ", b"converted"

        # Only the unsupported block is converted and the block order survives.
        blocks = await result_content(
            result, supported_image_types=supported, image_converter=converter
        )
        self.assertEqual(calls, [("image/svg+xml", b"abcd", supported)])
        self.assertEqual(
            blocks,
            [
                {"type": "text", "text": "before"},
                {"type": "image", "mime_type": "image/png", "base64": "YQ=="},
                {
                    "type": "image",
                    "mime_type": "image/png",
                    "base64": base64.b64encode(b"converted").decode("ascii"),
                },
                {"type": "text", "text": "after"},
            ],
        )
        self.assertEqual(result, original)

    async def test_async_converter_can_convert_or_decline(self):
        result = {
            "isError": False,
            "content": [
                {"type": "image", "mimeType": "image/svg+xml", "data": "YQ=="},
                {"type": "image", "mimeType": "image/tiff", "data": "Yg=="},
            ],
        }
        original = copy.deepcopy(result)
        calls = []

        async def converter(media_type, data, target_types):
            await asyncio.sleep(0)
            calls.append((media_type, data, target_types))
            if media_type == "image/svg+xml":
                return "image/webp", b"c"
            return None

        blocks = await result_content(result, image_converter=converter)
        self.assertEqual(
            calls,
            [
                ("image/svg+xml", b"a", DEFAULT_SUPPORTED_IMAGE_TYPES),
                ("image/tiff", b"b", DEFAULT_SUPPORTED_IMAGE_TYPES),
            ],
        )
        self.assertEqual(
            blocks[0], {"type": "image", "mime_type": "image/webp", "base64": "Yw=="}
        )
        self.assertIn("Unsupported image content", blocks[1]["text"])
        self.assertIn("ToolResult artifact", blocks[1]["text"])
        self.assertEqual(result, original)

    async def test_unsuccessful_conversions_fall_back_to_artifact_reference(self):
        result = {
            "isError": False,
            "content": [
                {"type": "image", "mimeType": "image/svg+xml", "data": "YQ=="}
            ],
        }
        supported = normalize_supported_image_types(["image/png"])
        original = copy.deepcopy(result)
        for replacement in (
            None,
            ("image/webp", b"converted"),
            ("image/*", b"converted"),
            ("text/plain", b"converted"),
            ("image/png", b""),
            ("image/png", "converted"),
            ("image/png",),
            "converted",
        ):
            with self.subTest(replacement=replacement):
                blocks = await result_content(
                    result,
                    supported_image_types=supported,
                    image_converter=lambda *_: replacement,
                )
                self.assertIn("Unsupported image content", blocks[0]["text"])
                self.assertIn("ToolResult artifact", blocks[0]["text"])

        async def failed_conversion(*_):
            raise RuntimeError("private codec diagnostic")

        failed = await result_content(
            result, supported_image_types=supported, image_converter=failed_conversion
        )
        self.assertIn("Unsupported image content", failed[0]["text"])
        self.assertNotIn("private codec diagnostic", failed[0]["text"])

        # A converter cannot re-enable image rendering with an empty allowlist.
        calls = []
        disabled = await result_content(
            result,
            supported_image_types=normalize_supported_image_types([]),
            image_converter=lambda *args: calls.append(args),
        )
        self.assertIn("ToolResult artifact", disabled[0]["text"])
        self.assertEqual(calls, [])
        self.assertEqual(result, original)

    async def test_hook_skips_invalid_payloads_and_supported_images(self):
        content = [
            {"type": "image", "mimeType": "image/svg+xml", "data": "Y!Q=="},
            {"type": "image", "mimeType": "image/svg+xml", "data": "YQ"},
            {"type": "image", "mimeType": "image/svg+xml", "data": ""},
            {"type": "image", "mimeType": "image/", "data": "YQ=="},
            {"type": "image", "mimeType": "image/*", "data": "YQ=="},
            {"type": "image", "mimeType": "image/svg+xml", "data": None},
            {"type": "image", "mimeType": "image/png", "data": ""},
            {"type": "image", "mimeType": "image/png", "data": "\r\n"},
            {"type": "image", "mimeType": "image/png", "data": "YQ=="},
        ]
        calls = []

        def converter(*args):
            calls.append(args)
            return ("image/png", b"converted")

        blocks = await result_content(
            {"isError": False, "content": content}, image_converter=converter
        )
        self.assertEqual(calls, [])
        for block in blocks[:-1]:
            self.assertIn("ToolResult artifact", block["text"])
        self.assertEqual(
            blocks[-1], {"type": "image", "mime_type": "image/png", "base64": "YQ=="}
        )

    async def test_cancellation_propagates_through_converter(self):
        started = asyncio.Event()

        async def converter(*_):
            started.set()
            await asyncio.Future()

        result = {
            "isError": False,
            "content": [
                {"type": "image", "mimeType": "image/svg+xml", "data": "YQ=="}
            ],
        }
        task = asyncio.create_task(result_content(result, image_converter=converter))
        await started.wait()
        task.cancel()
        with self.assertRaises(asyncio.CancelledError):
            await task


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

    def test_discovery_failures_do_not_indicate_upstream_execution(self):
        # Search and describe perform read-only requests. A discovery conflict
        # cannot establish that a Tool revision changed or that it executed.
        for error, code in (
            (APIError(409), "discovery_conflict"),
            (APIError(403), "permission_denied"),
            (APIError(500, may_have_executed=True), "discovery_failed"),
            (TransportError("private-network", may_have_executed=True), "discovery_failed"),
            (ProtocolError("private-response"), "discovery_failed"),
            (ValueError("private-input"), "local_error"),
        ):
            with self.subTest(error=type(error).__name__, code=code):
                diagnostic = failure_diagnostic(error, invocation=False)
                self.assertEqual(diagnostic["code"], code)
                self.assertFalse(diagnostic["mayHaveExecuted"])
                self.assertEqual(diagnostic["executionState"], "notStarted")
                self.assertNotIn("private-", json.dumps(diagnostic))
                self.assertNotIn("invocation", diagnostic["message"])
