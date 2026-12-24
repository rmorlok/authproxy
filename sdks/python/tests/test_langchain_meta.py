"""Exercise progressive AuthProxy discovery and invocation in a LangGraph ToolNode."""

import asyncio
import base64
import json
import unittest

import httpx

# Reuse the graph and wire fixtures, including the optional dependency skip
# and tracing setup used by the native Tool integration tests.
from test_langchain import (
    BASE_URL,
    CONNECTION_ID,
    CURSOR,
    TOKEN,
    TOOL_ID,
    TOOL_SET_ID,
    action_response,
    descriptor,
    outcome,
    page,
    run_node,
    setUpModule,
    text_content,
)

from langchain_core.tools import StructuredTool
from langchain_core.utils.function_calling import convert_to_openai_tool

from authproxy_tools import AuthProxyClient
from authproxy_tools.langchain import create_meta_tools, refresh_tools

SEARCH = "authproxy_search_tools"
DESCRIBE = "authproxy_describe_tool"
INVOKE = "authproxy_invoke_tool"


async def call(tools, name, args, call_id="meta-call"):
    """Run a single model tool call through the compiled framework graph."""
    return (await run_node(tools, [{"name": name, "args": args, "id": call_id}]))[0]


def invoke_args(revision, arguments):
    """Construct a meta-invocation with explicit target, revision, and inputs."""
    return {"tool_id": TOOL_ID, "expected_revision": revision, "arguments": arguments}


class MetaToolTests(unittest.IsolatedAsyncioTestCase):
    """Exercise progressive discovery, scoped credentials, and rich execution."""

    async def test_search_and_describe_have_static_schemas_and_explicit_paging(self):
        compact = descriptor(schema="compact")
        del compact["usage"], compact["examples"]
        full = descriptor()
        first = page(compact, continuation=CURSOR)
        unavailable = page(compact)
        empty = page()
        requests = []
        tokens = iter([
            "search-token", "page-token", "describe-token", "default-token", "ready-token",
        ])

        def handle(request):
            requests.append(request)
            self.assertEqual(request.method, "GET")
            if request.url.path.endswith(f"/agent/tools/{TOOL_ID}"):
                return httpx.Response(200, json=full)
            if request.url.params.get("query") == "calendar":
                result = unavailable if request.url.params.get("includeUnavailable") == "true" else empty
                return httpx.Response(200, json=result)
            return httpx.Response(200, json=(first if len(requests) == 1 else empty))

        async with AuthProxyClient(
            BASE_URL, lambda: next(tokens), transport=httpx.MockTransport(handle)
        ) as client:
            tools = create_meta_tools(client)
            self.assertEqual({tool.name for tool in tools}, {SEARCH, DESCRIBE, INVOKE})
            for tool in tools:
                self.assertIsInstance(tool, StructuredTool)
                schema = convert_to_openai_tool(tool)["function"]["parameters"]
                self.assertFalse(schema["additionalProperties"])
                required = set(schema.get("required", []))
                self.assertEqual(required, {
                    SEARCH: set(), DESCRIBE: {"tool_id"},
                    INVOKE: {"tool_id", "expected_revision", "arguments"},
                }[tool.name])
                if tool.name == SEARCH:
                    self.assertIs(schema["properties"]["include_unavailable"]["default"], True)
            # Meta-tools need no discovery at creation or refresh and do not
            # gain or lose model functions as individual descriptors change.
            refreshed = await refresh_tools(tools)
            self.assertEqual(len(refreshed), len(tools))
            for original, current in zip(tools, refreshed, strict=True):
                self.assertIs(current, original)
            self.assertEqual(requests, [])

            filters = {
                "query": "calendar & events",
                "label_selector": f"apxy/cxn/-/id={CONNECTION_ID},env in (prod,test)",
                "tool_set_id": TOOL_SET_ID,
                "include_unavailable": True,
                "limit": 2,
                "order_by": "created_at desc",
            }
            found = await call(tools, SEARCH, filters, "first-page")
            self.assertEqual(len(requests), 1)
            # The graph sees the compact page and its exact continuation in
            # text and artifact, without the adapter advancing the page itself.
            self.assertEqual(json.loads(text_content(found.content)), first)
            self.assertEqual(found.artifact, first)
            self.assertEqual(found.tool_call_id, "first-page")
            self.assertEqual(found.status, "success")
            next_page = await call(tools, SEARCH, {
                **filters, "continuation": found.artifact["metadata"]["continue"],
            })
            self.assertEqual(json.loads(text_content(next_page.content)), empty)
            self.assertEqual(next_page.artifact, empty)

            # Describing one selected Tool requests the full schema and exposes
            # authored usage and examples before the model decides to invoke it.
            described = await call(tools, DESCRIBE, {"tool_id": TOOL_ID})
            self.assertEqual(described.status, "success")
            self.assertEqual(described.artifact, full)
            self.assertEqual(json.loads(text_content(described.content)), full)

            # Normal discovery exposes why the calendar Tool is unavailable
            # to the model. An explicit opt-out searches only ready Tools.
            default = await call(tools, SEARCH, {"query": "calendar"})
            self.assertEqual(default.artifact, unavailable)
            self.assertEqual(json.loads(text_content(default.content)), unavailable)
            ready = await call(tools, SEARCH, {"query": "calendar", "include_unavailable": False})
            self.assertEqual(ready.artifact, empty)

        params = {
            "schema": "compact", "limit": "2", "query": filters["query"],
            "labelSelector": filters["label_selector"], "toolSetId": TOOL_SET_ID,
            "includeUnavailable": "true", "orderBy": "created_at desc",
        }
        self.assertEqual(len(requests), 5)
        self.assertEqual([request.headers["Authorization"] for request in requests], [
            "Bearer search-token", "Bearer page-token", "Bearer describe-token", "Bearer default-token",
            "Bearer ready-token",
        ])
        self.assertEqual(dict(requests[0].url.params), params)
        self.assertEqual(dict(requests[1].url.params), {**params, "continue": CURSOR})
        self.assertEqual(dict(requests[2].url.params), {"schema": "full"})
        default_params = {"schema": "compact", "limit": "5", "query": "calendar"}
        self.assertEqual(dict(requests[3].url.params), {**default_params, "includeUnavailable": "true"})
        self.assertEqual(dict(requests[4].url.params), default_params)
        self.assertEqual([request.url.path for request in requests], [
            "/mounted/api/v1/agent/tools", "/mounted/api/v1/agent/tools",
            f"/mounted/api/v1/agent/tools/{TOOL_ID}",
            "/mounted/api/v1/agent/tools", "/mounted/api/v1/agent/tools",
        ])

    async def test_invocation_conflict_requires_an_explicit_describe_and_retry(self):
        latest = descriptor(revision=8)
        result = outcome(latest, structuredContent={"events": []})
        requests = []
        tokens = iter(["stale-token", "describe-token", "invoke-token"])

        def handle(request):
            requests.append(request)
            if request.method == "GET":
                return httpx.Response(200, json=latest)
            if json.loads(request.content)["spec"]["expectedRevision"] == 7:
                return httpx.Response(409, text=TOKEN)
            return httpx.Response(200, json=action_response(result))

        # Authored argument names are independent of meta-tool routing and the
        # model's call ID, even when they coincide with framework field names.
        args = {"tool_id": "other", "expected_revision": 100, "config": {"n": 1}}
        async with AuthProxyClient(
            BASE_URL, lambda: next(tokens), transport=httpx.MockTransport(handle)
        ) as client:
            tools = create_meta_tools(client)
            stale = await call(tools, INVOKE, invoke_args(7, args), "stale")
            self.assertEqual(stale.status, "error")
            self.assertEqual(stale.tool_call_id, "stale")
            self.assertEqual(stale.artifact["code"], "TOOL_REVISION_CHANGED")
            self.assertEqual(stale.artifact["executionState"], "notStarted")
            self.assertFalse(stale.artifact["mayHaveExecuted"])
            self.assertIn("TOOL_REVISION_CHANGED", text_content(stale.content))
            self.assertNotIn(TOKEN, stale.model_dump_json())
            self.assertEqual(len(requests), 1)

            # A revision conflict does not trigger discovery or replay on its
            # own. The model makes distinct describe and invocation calls.
            described = await call(tools, DESCRIBE, {"tool_id": TOOL_ID})
            self.assertEqual(described.artifact, latest)
            self.assertEqual(len(requests), 2)
            fresh = await call(
                tools, INVOKE, invoke_args(described.artifact["revision"], args), "fresh",
            )
        self.assertEqual(fresh.status, "success")
        self.assertEqual(fresh.tool_call_id, "fresh")
        self.assertEqual(fresh.artifact, result)
        self.assertEqual(json.loads(text_content(fresh.content)), result["structuredContent"])
        self.assertEqual([request.method for request in requests], ["POST", "GET", "POST"])
        self.assertEqual([request.headers["Authorization"] for request in requests], [
            "Bearer stale-token", "Bearer describe-token", "Bearer invoke-token",
        ])
        for request, revision in ((requests[0], 7), (requests[2], 8)):
            self.assertEqual(request.url.path, f"/mounted/api/v1/tools/{TOOL_ID}/_invoke")
            self.assertEqual(json.loads(request.content)["spec"], {
                "expectedRevision": revision, "arguments": args,
            })

    async def test_invalid_meta_arguments_do_not_resolve_credentials_or_dispatch(self):
        token_reads = []
        requests = []

        def unexpected_token():
            token_reads.append(True)
            return TOKEN

        def unexpected_request(request):
            requests.append(request)
            self.fail("Invalid arguments sent an HTTP request")

        async with AuthProxyClient(
            BASE_URL, unexpected_token, transport=httpx.MockTransport(unexpected_request)
        ) as client:
            tools = create_meta_tools(client)
            cases = [
                (SEARCH, {"schema": "full"}), (SEARCH, {"limit": 0}),
                (SEARCH, {"limit": 101}), (SEARCH, {"limit": True}),
                (SEARCH, {"include_unavailable": "yes"}),
                (SEARCH, {"query": 3}), (SEARCH, {"continuation": None}),
                (DESCRIBE, {}), (DESCRIBE, {"tool_id": "cxn_wrong"}),
                (DESCRIBE, {"tool_id": TOOL_ID, "schema": "compact"}),
                (INVOKE, {"tool_id": TOOL_ID, "arguments": {}}),
                (INVOKE, {"expected_revision": 7, "arguments": {}}),
                (INVOKE, {"tool_id": TOOL_ID, "expected_revision": 7}),
                (INVOKE, {**invoke_args(7, {}), "token": TOKEN}),
                (INVOKE, invoke_args(7, [])),
                *((INVOKE, invoke_args(revision, {})) for revision in (
                    None, True, "7", 0, -1, 1 << 64,
                )),
            ]
            # Invalid model calls become correlated non-executing errors. All
            # arguments are validated before the JWT provider can be called.
            for index, (name, args) in enumerate(cases):
                with self.subTest(name=name, args=args):
                    message = await call(tools, name, args, f"invalid-{index}")
                    self.assertEqual(message.status, "error")
                    self.assertEqual(message.tool_call_id, f"invalid-{index}")
                    self.assertEqual(message.artifact["executionState"], "notStarted")
                    self.assertFalse(message.artifact["mayHaveExecuted"])
                    self.assertNotIn(TOKEN, message.model_dump_json())
            # The same local validation is exposed as ValueError without a
            # framework tool call envelope.
            describe = next(tool for tool in tools if tool.name == DESCRIBE)
            with self.assertRaises(ValueError):
                await describe.ainvoke({})
        self.assertEqual(token_reads, [])
        self.assertEqual(requests, [])

    async def test_get_errors_and_invocation_errors_keep_distinct_send_evidence(self):
        requests = []

        def handle(request):
            requests.append(request)
            if request.url.path.endswith("/agent/tools"):
                return httpx.Response(409, text=TOKEN)
            if request.method == "GET":
                return httpx.Response(403, text=TOKEN)
            return httpx.Response(403, text=TOKEN)

        async with AuthProxyClient(
            BASE_URL, lambda: TOKEN, transport=httpx.MockTransport(handle)
        ) as client:
            tools = create_meta_tools(client)
            search = await call(tools, SEARCH, {})
            described = await call(tools, DESCRIBE, {"tool_id": TOOL_ID})
            invoked = await call(tools, INVOKE, invoke_args(7, {}))

        # A failed search page cannot imply that a Tool invocation ran or has
        # a stale revision. All three operations report server authorization or
        # API failures without including private response bodies.
        self.assertNotEqual(search.artifact["code"], "TOOL_REVISION_CHANGED")
        for message, status in ((search, 409), (described, 403), (invoked, 403)):
            self.assertEqual(message.status, "error")
            self.assertEqual(message.artifact["httpStatus"], status)
            self.assertEqual(message.artifact["executionState"], "notStarted")
            self.assertFalse(message.artifact["mayHaveExecuted"])
            self.assertNotIn(TOKEN, message.model_dump_json())
        self.assertEqual([request.method for request in requests], ["GET", "GET", "POST"])

    async def test_concurrent_clients_keep_separate_credentials_and_image_policies(self):
        async def run(account, revision, image_type):
            """Invoke separate client-bound meta-tools against the same Tool ID."""
            item = descriptor(revision=revision, connection={
                "id": f"cxn_{account}", "name": account,
            })
            content = [
                {"type": "image", "mimeType": "image/svg+xml", "data": "c3Zn"},
                {"type": "audio", "mimeType": "audio/wav", "data": "YXVkaW8="},
            ]
            result = outcome(item, content=content, structuredContent={"account": account})
            if account == "second":
                result.update(isError=True, error={
                    "code": "PARTIAL_FAILURE", "message": "Report incomplete.",
                    "retryable": False, "executionState": "mayHaveExecuted",
                })
            requests = []
            conversions = []
            tokens = iter([f"{account}-describe", f"{account}-invoke"])

            async def token_provider():
                await asyncio.sleep(0)
                return next(tokens)

            async def convert(mime_type, data, supported_types):
                conversions.append((mime_type, data, supported_types))
                return image_type, account.encode()

            async def handle(request):
                requests.append(request)
                await asyncio.sleep(0)
                return httpx.Response(200, json=(item if request.method == "GET"
                                                 else action_response(result)))

            async with AuthProxyClient(
                f"https://{account}.example.test", token_provider,
                transport=httpx.MockTransport(handle),
            ) as client:
                image_types = [image_type]
                tools = create_meta_tools(
                    client, supported_image_types=image_types, image_converter=convert,
                )
                # Image policy is captured when the host creates the tools.
                image_types[:] = ["image/svg+xml"]
                described = await call(tools, DESCRIBE, {"tool_id": TOOL_ID})
                message = await call(tools, INVOKE, invoke_args(described.artifact["revision"], {}))
            return message, result, requests, conversions

        accounts = (("first", 7, "image/png"), ("second", (1 << 64) - 1, "image/jpeg"))
        runs = await asyncio.gather(*(run(*account) for account in accounts))
        for (account, revision, image_type), (message, result, requests, conversions) in zip(
            accounts, runs, strict=True,
        ):
            # Each instance uses its own current credentials, rendering policy,
            # and expected revision, including the maximum valid uint64 revision.
            self.assertEqual([request.url.host for request in requests], [f"{account}.example.test"] * 2)
            self.assertEqual([request.headers["Authorization"] for request in requests], [
                f"Bearer {account}-describe", f"Bearer {account}-invoke",
            ])
            self.assertEqual(json.loads(requests[1].content)["spec"]["expectedRevision"], revision)
            self.assertEqual(conversions, [("image/svg+xml", b"svg", frozenset({image_type}))])
            self.assertEqual(message.artifact, result)
            self.assertEqual(message.status, "error" if result["isError"] else "success")
            self.assertEqual([block for block in message.content if block["type"] == "image"], [{
                "type": "image", "mime_type": image_type,
                "base64": base64.b64encode(account.encode()).decode(),
            }])
            self.assertIn("Audio content", text_content(message.content))
            self.assertIn(account, text_content(message.content))
            if result["isError"]:
                self.assertIn("PARTIAL_FAILURE", text_content(message.content))
                self.assertIn("mayHaveExecuted", text_content(message.content))
