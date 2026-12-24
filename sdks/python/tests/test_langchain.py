"""Exercise discovered Tools through the optional LangChain and LangGraph APIs."""

import asyncio
import base64
import importlib.util
import json
import os
import unittest
from unittest.mock import patch

import httpx

from authproxy_tools import APIError, AuthProxyClient, ProtocolError

if (
    importlib.util.find_spec("langchain_core") is None
    or importlib.util.find_spec("langgraph") is None
):
    raise unittest.SkipTest("LangChain integration extra is not installed")

from langchain_core.callbacks import BaseCallbackHandler
from langchain_core.messages import AIMessage, ToolMessage
from langchain_core.tools import StructuredTool, ToolException
from langchain_core.utils.function_calling import convert_to_openai_tool
from langgraph.graph import END, START, MessagesState, StateGraph
from langgraph.prebuilt import ToolNode

from authproxy_tools.langchain import load_tools, refresh_tools

VERSION = "authproxy.net/v1alpha1"
BASE_URL = "https://authproxy.example.test/mounted/"
TOOL_ID = "tol_01example0000001"
CONNECTION_ID = "cxn_01example0000001"
TOOL_SET_ID = "tls_01example0000001"
TOKEN = "private-test-token"
CURSOR = "opaque+/= &cursor"


def setUpModule():
    """Keep framework tests local even when a developer has tracing configured."""
    tracing = patch.dict(os.environ, {
        "LANGSMITH_TRACING": "false",
        "LANGCHAIN_TRACING_V2": "false",
    })
    tracing.start()
    unittest.addModuleCleanup(tracing.stop)


def descriptor(**overrides):
    """Build a full descriptor with account, source, readiness, and usage guidance."""
    return {
        "apiVersion": VERSION,
        "kind": "ToolDescriptor",
        "toolId": TOOL_ID,
        "revision": 7,
        "name": "Calendar events",
        "description": "Find upcoming events.",
        "connection": {"id": CONNECTION_ID, "name": "Engineering"},
        "toolSet": {"id": TOOL_SET_ID, "name": "calendar-tools", "generation": 2},
        "catalogRevision": 4,
        "readiness": {
            "state": "unavailable",
            "reason": "ConnectionNotReady",
            "message": "Additional setup is needed.",
        },
        "hints": {"readOnly": {"value": True, "provenance": "provider"}},
        "schema": "full",
        "inputSchema": {
            "type": "object",
            "properties": {"calendar": {"type": "string"}},
            "required": ["calendar"],
            "additionalProperties": False,
        },
        "usage": "Use the calendar slug.",
        "examples": [{"calendar": "engineering"}],
        **overrides,
    }


def page(*descriptors, continuation=None):
    """Build a discovery page with an optional opaque continuation token."""
    return {
        "apiVersion": VERSION,
        "kind": "ToolDescriptorList",
        "metadata": {} if continuation is None else {"continue": continuation},
        "items": list(descriptors),
    }


def outcome(tool, **overrides):
    """Build one formed result correlated to a descriptor's immutable identity."""
    return {
        "toolId": tool["toolId"],
        "revision": tool["revision"],
        "invocationId": "tiv_01example0000001",
        "isError": False,
        "content": [],
        "metadata": {"connectionId": tool["connection"]["id"]},
        **overrides,
    }


def action_response(result):
    """Wrap a formed result in its public invocation action envelope."""
    return {
        "apiVersion": VERSION,
        "kind": "ToolInvoke",
        "metadata": {
            "target": {"apiVersion": VERSION, "kind": "Tool", "id": result["toolId"]}
        },
        "spec": {},
        "status": {"result": result},
    }


def text_content(content):
    """Collect the text available to the model without consulting the artifact."""
    if isinstance(content, str):
        return content
    return "\n".join(
        block if isinstance(block, str) else block.get("text", "")
        for block in content
    )


async def run_node(tools, tool_calls):
    """Execute a native ToolNode in a compiled LangGraph message-state graph."""
    graph = (
        StateGraph(MessagesState)
        .add_node("tools", ToolNode(tools))
        .add_edge(START, "tools")
        .add_edge("tools", END)
        .compile()
    )
    state = await graph.ainvoke(
        {"messages": [AIMessage(content="", tool_calls=tool_calls)]}
    )
    return state["messages"][1:]


class LoaderTests(unittest.IsolatedAsyncioTestCase):
    """Cover complete discovery, safe metadata, and failure atomicity."""

    async def test_loads_all_pages_and_preserves_descriptor_guidance(self):
        name = "Événements / " + "Calendar-event_" * 6
        first = descriptor(
            name=name,
            connection={"id": CONNECTION_ID, "name": "Engineering", "secret": TOKEN},
            credentials=TOKEN,
        )
        second = descriptor(
            name=name,
            toolId="tol_01example0000002",
            revision=9,
            connection={"id": "cxn_01example0000002", "name": "Sales"},
            toolSet={"id": "tls_01example0000002", "name": "sales-tools", "generation": 3},
            readiness={"state": "ready"},
        )
        third = descriptor(
            name=name,
            toolId="tol_01example0000003",
            connection={"id": "cxn_01example0000003", "name": "Operations"},
            readiness={"state": "unknown"},
        )
        del third["toolSet"], third["catalogRevision"]
        requests = []

        def handle(request):
            requests.append(request)
            if request.url.params.get("continue") == CURSOR:
                return httpx.Response(200, json=page(second, third))
            return httpx.Response(200, json=page(first, continuation=CURSOR))

        selector = "scope in (prod,test),env=prod"
        async with AuthProxyClient(
            BASE_URL, lambda: TOKEN, transport=httpx.MockTransport(handle)
        ) as client:
            tools = await load_tools(client)
            again = await load_tools(client, label_selector=selector)

        # Full descriptor search is sufficient. Every page uses the same filters.
        self.assertEqual(len(requests), 4)
        defaults = {
            "schema": "full",
            "includeUnavailable": "true",
            "limit": "5",
        }
        for index, request in enumerate(requests):
            self.assertEqual(request.method, "GET")
            self.assertEqual(request.url.path, "/mounted/api/v1/agent/tools")
            self.assertEqual(request.headers["Authorization"], "Bearer " + TOKEN)
            expected = defaults.copy()
            if index >= 2:
                expected["labelSelector"] = selector
            if index % 2 == 1:
                expected["continue"] = CURSOR
            self.assertEqual(dict(request.url.params), expected)

        # All three accounts remain available as distinct model functions.
        self.assertEqual(len(tools), 3)
        self.assertEqual([tool.name for tool in tools], [tool.name for tool in again])
        self.assertEqual(len({tool.name for tool in tools}), 3)
        self.assertEqual(
            [tool.metadata["authproxy"]["toolId"] for tool in tools],
            [item["toolId"] for item in (first, second, third)],
        )
        for tool, item in zip(tools, (first, second, third), strict=True):
            self.assertIsInstance(tool, StructuredTool)
            self.assertRegex(tool.name, r"^[A-Za-z0-9_-]{1,64}$")
            self.assertEqual(tool.args_schema, item["inputSchema"])
            provider_tool = convert_to_openai_tool(tool)["function"]
            self.assertEqual(provider_tool["name"], tool.name)
            self.assertEqual(provider_tool["parameters"], item["inputSchema"])
            self.assertIn(item["description"], provider_tool["description"])
            self.assertIn(item["connection"]["name"], provider_tool["description"])
            self.assertIn(item["usage"], provider_tool["description"])
            self.assertIn("engineering", provider_tool["description"])

            metadata = tool.metadata["authproxy"]
            self.assertEqual(metadata["name"], item["name"])
            self.assertEqual(metadata["revision"], item["revision"])
            self.assertEqual(metadata["connection"], {
                "id": item["connection"]["id"], "name": item["connection"]["name"],
            })
            self.assertEqual(metadata["readiness"], item["readiness"])
            self.assertEqual(metadata["hints"], item["hints"])
            self.assertEqual(metadata.get("toolSet"), item.get("toolSet"))
            self.assertEqual(metadata.get("catalogRevision"), item.get("catalogRevision"))
            self.assertNotIn(TOKEN, json.dumps(tool.metadata))
            self.assertNotIn(TOKEN, provider_tool["description"])

    async def test_default_and_empty_selectors_load_authorized_matches(self):
        requests = []

        def handle(request):
            requests.append(request)
            return httpx.Response(200, json=page())

        async with AuthProxyClient(
            BASE_URL, lambda: TOKEN, transport=httpx.MockTransport(handle)
        ) as client:
            self.assertEqual(await load_tools(client), [])
            self.assertEqual(await load_tools(client, label_selector=None), [])
            self.assertEqual(await load_tools(client, label_selector=""), [])
            self.assertEqual(await load_tools(
                client, label_selector=f"apxy/cxn/-/id={CONNECTION_ID}"
            ), [])

        self.assertEqual(len(requests), 4)
        for request in requests[:3]:
            self.assertEqual(dict(request.url.params), {
                "schema": "full", "includeUnavailable": "true", "limit": "5",
            })
        self.assertEqual(dict(requests[3].url.params), {
            "schema": "full", "includeUnavailable": "true", "limit": "5",
            "labelSelector": f"apxy/cxn/-/id={CONNECTION_ID}",
        })

    async def test_invalid_label_selector_surfaces_api_error(self):
        requests = []

        def handle(request):
            requests.append(request)
            return httpx.Response(400, text="provider detail")

        async with AuthProxyClient(
            BASE_URL, lambda: TOKEN, transport=httpx.MockTransport(handle)
        ) as client:
            with self.assertRaises(APIError) as caught:
                await load_tools(client, label_selector="broken in (")

        self.assertEqual(caught.exception.status_code, 400)
        self.assertEqual(len(requests), 1)
        self.assertEqual(requests[0].url.params["labelSelector"], "broken in (")

    async def test_followup_page_failures_raise_instead_of_returning_partial_tools(self):
        missing_schema = descriptor(toolId="tol_01example0000002")
        del missing_schema["inputSchema"]
        failures = (
            ("api_error", httpx.Response(503), APIError),
            ("compact", httpx.Response(200, json=page(
                descriptor(toolId="tol_01example0000002", schema="compact")
            )), ProtocolError),
            ("missing_schema", httpx.Response(200, json=page(missing_schema)), ProtocolError),
            ("invalid_schema", httpx.Response(200, json=page(
                descriptor(toolId="tol_01example0000002", inputSchema=[])
            )), ProtocolError),
        )
        for name, failure, error in failures:
            with self.subTest(name=name):
                requests = []

                def handle(request):
                    requests.append(request)
                    if len(requests) == 1:
                        return httpx.Response(200, json=page(descriptor(), continuation=CURSOR))
                    return failure

                # The first descriptor is usable. A later failed page still
                # prevents the loader from returning any tools to its caller.
                async with AuthProxyClient(
                    BASE_URL, lambda: TOKEN, transport=httpx.MockTransport(handle)
                ) as client:
                    with self.assertRaises(error):
                        await load_tools(client)
                self.assertEqual(len(requests), 2)

    async def test_repeated_cursor_and_duplicate_tool_ids_are_rejected(self):
        for name, second in (
            ("cursor", page(descriptor(toolId="tol_01example0000002"), continuation=CURSOR)),
            ("duplicate", page(descriptor())),
        ):
            with self.subTest(name=name):
                requests = []

                def handle(request):
                    requests.append(request)
                    if len(requests) == 1:
                        return httpx.Response(200, json=page(descriptor(), continuation=CURSOR))
                    if len(requests) == 2:
                        return httpx.Response(200, json=second)
                    self.fail("loader requested another page after inconsistent discovery")

                async with AuthProxyClient(
                    BASE_URL, lambda: TOKEN, transport=httpx.MockTransport(handle)
                ) as client:
                    with self.assertRaises(ProtocolError):
                        await load_tools(client)
                self.assertEqual(len(requests), 2)

    async def test_invalid_image_options_fail_before_discovery(self):
        def handle(request):
            self.fail("invalid image options triggered an HTTP request")

        async with AuthProxyClient(
            BASE_URL, lambda: TOKEN, transport=httpx.MockTransport(handle)
        ) as client:
            for options in (
                {"supported_image_types": "image/png"},
                {"supported_image_types": ["text/plain"]},
                {"image_converter": object()},
            ):
                with self.subTest(options=options), self.assertRaises(ValueError):
                    await load_tools(client, **options)


class RefreshTests(unittest.IsolatedAsyncioTestCase):
    """Exercise explicit revision refresh with complete replacement collections."""

    async def test_selected_refresh_rebinds_model_schema_and_execution_together(self):
        previous = descriptor()
        latest = descriptor(
            revision=8,
            name="Upcoming events",
            description="Find upcoming events in a date range.",
            inputSchema={
                "type": "object",
                "properties": {"days": {"type": "integer"}},
                "required": ["days"],
                "additionalProperties": False,
            },
            usage="Supply the number of days to search.",
            examples=[{"days": 3}],
            readiness={"state": "ready"},
        )
        other = descriptor(toolId="tol_01example0000002")
        result = outcome(latest, structuredContent={"events": ["one"]})
        requests = []
        tokens = iter(["list", "conflict", "describe", "fresh", "old"])

        def handle(request):
            requests.append(request)
            if request.method == "GET":
                if request.url.path.endswith("/agent/tools"):
                    return httpx.Response(200, json=page(previous, other))
                self.assertEqual(request.url.path, f"/mounted/api/v1/agent/tools/{TOOL_ID}")
                self.assertEqual(dict(request.url.params), {"schema": "full"})
                return httpx.Response(200, json=latest)
            self.assertEqual(request.url.path, f"/mounted/api/v1/tools/{TOOL_ID}/_invoke")
            if json.loads(request.content)["spec"]["expectedRevision"] == 7:
                return httpx.Response(409)
            return httpx.Response(200, json=action_response(result))

        def local_time() -> str:
            """Return a local calendar time."""
            return "noon"

        local = StructuredTool.from_function(local_time)
        async with AuthProxyClient(
            BASE_URL, lambda: next(tokens), transport=httpx.MockTransport(handle)
        ) as client:
            old, unselected = await load_tools(client)
            # Framework model copies must retain the wrapper's client and
            # private refresh identity without copying the live HTTP pool.
            old = old.model_copy(deep=True)
            tools = [local, old, unselected]
            old_function = convert_to_openai_tool(old)["function"]

            # The existing graph observes a pre-admission revision conflict.
            stale_call = {"name": old.name, "args": {"calendar": "eng"}, "id": "stale"}
            stale = (await run_node(tools, [stale_call]))[0]
            self.assertEqual(stale.status, "error")
            self.assertEqual(stale.artifact["code"], "TOOL_REVISION_CHANGED")
            self.assertEqual(stale.artifact["executionState"], "notStarted")
            self.assertEqual(len(requests), 2)

            # Public metadata is mutable. The refresh target and selection must
            # still use the wrapper's original identity, connection and client.
            old.metadata["authproxy"].update({
                "toolId": other["toolId"], "revision": 99,
                "connection": {"id": "cxn_mutated", "name": "wrong account"},
            })
            refreshed = await refresh_tools(tools, tool_ids=iter([TOOL_ID, TOOL_ID]))
            self.assertEqual(len(requests), 3)
            self.assertIsNot(refreshed, tools)
            self.assertEqual(len(refreshed), 3)
            self.assertIs(refreshed[0], local)
            self.assertIsNot(refreshed[1], old)
            self.assertIs(refreshed[2], unselected)
            self.assertIs(tools[1], old)
            fresh = refreshed[1]

            # Rebind both model-visible function definitions and ToolNode with
            # the returned collection. The updated name and schema are usable.
            function = convert_to_openai_tool(fresh)["function"]
            self.assertNotEqual(function["name"], old_function["name"])
            self.assertEqual(function["parameters"], latest["inputSchema"])
            self.assertIn(latest["usage"], function["description"])
            self.assertEqual(fresh.metadata["authproxy"]["revision"], 8)
            self.assertEqual(fresh.metadata["authproxy"]["connection"], latest["connection"])
            self.assertNotIn("_binding", fresh.model_dump())
            success = (await run_node(refreshed, [{
                "name": fresh.name, "args": {"days": 3}, "id": "fresh",
            }]))[0]
            self.assertEqual(success.status, "success")
            self.assertEqual(success.tool_call_id, "fresh")
            self.assertEqual(success.artifact, result)

            # The original collection's wrappers keep their previous identity
            # and schema. An explicit call through it still gets a conflict.
            self.assertEqual(convert_to_openai_tool(old)["function"], old_function)
            old_message = (await run_node(tools, [stale_call]))[0]
            self.assertEqual(old_message.artifact["code"], "TOOL_REVISION_CHANGED")

        self.assertEqual([request.method for request in requests], ["GET", "POST", "GET", "POST", "POST"])
        self.assertEqual([request.headers["Authorization"] for request in requests], [
            "Bearer list", "Bearer conflict", "Bearer describe", "Bearer fresh", "Bearer old",
        ])
        self.assertEqual([json.loads(request.content)["spec"] for request in requests[1::2]], [
            {"expectedRevision": 7, "arguments": {"calendar": "eng"}},
            {"expectedRevision": 8, "arguments": {"days": 3}},
        ])
        self.assertEqual(json.loads(requests[-1].content)["spec"]["expectedRevision"], 7)

    async def test_default_refresh_uses_each_wrappers_client_and_image_policy(self):
        requests = []
        conversions = []

        async def convert(mime_type, data, supported_types):
            conversions.append((mime_type, data, supported_types))
            return "image/tiff", b"converted"

        def account_client(account, tool_id):
            """Provide independent descriptors, transport and rotating credentials."""
            item = descriptor(toolId=tool_id)
            latest = descriptor(toolId=tool_id, revision=8)
            tokens = iter(f"{account}-{stage}" for stage in ("load", "describe", "invoke"))
            result = outcome(latest, content=[
                {"type": "image", "data": "c3Zn", "mimeType": "image/svg+xml"},
            ])

            def handle(request):
                requests.append(request)
                if request.method == "POST":
                    self.assertEqual(json.loads(request.content)["spec"]["expectedRevision"], 8)
                    return httpx.Response(200, json=action_response(result))
                if request.url.path.endswith("/agent/tools"):
                    return httpx.Response(200, json=page(item))
                self.assertEqual(request.url.path, f"/api/v1/agent/tools/{tool_id}")
                self.assertEqual(dict(request.url.params), {"schema": "full"})
                return httpx.Response(200, json=latest)

            return AuthProxyClient(
                f"https://{account}.example.test", lambda: next(tokens),
                transport=httpx.MockTransport(handle),
            )

        async with (
            account_client("first", TOOL_ID) as first,
            account_client("second", "tol_01example0000002") as second,
        ):
            supported = ["image/tiff"]
            tools = await load_tools(first, supported_image_types=supported, image_converter=convert)
            tools += await load_tools(second, supported_image_types=["image/svg+xml"])
            # The captured allowlist and converter survive even if the host's
            # supplied list changes before an all-tools refresh.
            supported[:] = ["image/png"]
            unchanged = await refresh_tools(tools, tool_ids=[])
            self.assertIsNot(unchanged, tools)
            self.assertTrue(all(new is old for new, old in zip(unchanged, tools, strict=True)))
            self.assertEqual(len(requests), 2)
            refreshed = await refresh_tools(tools)
            self.assertTrue(all(new is not old for new, old in zip(refreshed, tools, strict=True)))
            self.assertEqual(len(requests), 4)
            messages = await run_node(refreshed, [{
                "name": tool.name, "args": {"calendar": "eng"}, "id": f"call-{index}",
            } for index, tool in enumerate(refreshed)])

        # Each wrapper retains its original HTTP client and independently
        # captured image rendering policy, including original rich artifacts.
        self.assertEqual(conversions, [("image/svg+xml", b"svg", frozenset({"image/tiff"}))])
        self.assertEqual(messages[0].content, [{
            "type": "image", "base64": base64.b64encode(b"converted").decode(), "mime_type": "image/tiff",
        }])
        self.assertEqual(messages[1].content, [{
            "type": "image", "base64": "c3Zn", "mime_type": "image/svg+xml",
        }])
        for message in messages:
            self.assertEqual(message.status, "success")
            self.assertEqual(message.artifact["revision"], 8)
            self.assertEqual(message.artifact["content"][0]["mimeType"], "image/svg+xml")
        for account in ("first", "second"):
            account_requests = [request for request in requests if request.url.host == f"{account}.example.test"]
            self.assertEqual([request.method for request in account_requests], ["GET", "GET", "POST"])
            self.assertEqual([request.headers["Authorization"] for request in account_requests], [
                f"Bearer {account}-load", f"Bearer {account}-describe", f"Bearer {account}-invoke",
            ])

    async def test_invalid_selection_fails_before_describing_any_tool(self):
        requests = []

        def handle(request):
            requests.append(request)
            self.assertEqual(len(requests), 1)
            return httpx.Response(200, json=page(descriptor()))

        async with AuthProxyClient(
            BASE_URL, lambda: TOKEN, transport=httpx.MockTransport(handle)
        ) as client:
            tools = await load_tools(client)
            # Even when the first requested ID is valid, reject malformed or
            # missing later IDs before issuing a request for any of them.
            for selection in (TOOL_ID, b"tol_example", 123, [TOOL_ID, None], [TOOL_ID, "tol_unknown"]):
                with self.subTest(selection=selection), self.assertRaises(ValueError):
                    await refresh_tools(tools, tool_ids=selection)
            with self.assertRaises(ValueError):
                await refresh_tools(tools + tools)

            def local_time() -> str:
                """Return a local calendar time."""
                return "noon"

            local = StructuredTool.from_function(local_time)
            # Validate the entire input before describing the first Tool,
            # including duplicates among the tools that won't be refreshed.
            for collection in (tools[0], "tool", b"tool", 123, tools + [object()], tools + [local, local]):
                with self.subTest(collection=collection), self.assertRaises(ValueError):
                    await refresh_tools(collection)
        self.assertEqual(len(requests), 1)

    async def test_refresh_preserves_host_tool_options_and_callbacks(self):
        latest = descriptor(
            revision=8,
            toolSet={"id": "tls_01example0000002", "name": "updated-tools", "generation": 1},
            readiness={"state": "ready"},
        )
        result = outcome(latest, structuredContent={"events": []})

        class AuditHandler(BaseCallbackHandler):
            """Record actual ToolNode executions and their monitoring context."""

            def __init__(self):
                self.starts = []
                self.ends = []

            def on_tool_start(self, serialized, input_str, *, tags=None, metadata=None, **kwargs):
                """Capture tags and metadata supplied to the framework."""
                self.starts.append((tags, metadata))

            def on_tool_end(self, output, **kwargs):
                """Capture the correlated outcome sent to the audit handler."""
                self.ends.append(output)

        def handle(request):
            if request.method == "POST":
                self.assertEqual(json.loads(request.content)["spec"]["expectedRevision"], 8)
                return httpx.Response(200, json=action_response(result))
            if request.url.path.endswith("/agent/tools"):
                return httpx.Response(200, json=page(descriptor()))
            return httpx.Response(200, json=latest)

        audit = AuditHandler()
        async with AuthProxyClient(
            BASE_URL, lambda: TOKEN, transport=httpx.MockTransport(handle)
        ) as client:
            original = (await load_tools(client))[0]
            # A host can set LangChain options on a loaded Tool between graph
            # runs. Preserve these settings across a descriptor refresh.
            original.callbacks = [audit]
            original.return_direct = True
            original.handle_tool_error = "tool failed"
            original.handle_validation_error = "invalid arguments"
            original.verbose = True
            original.tags.append("host:audit")
            original.metadata["tenant"] = "engineering"
            original.extras = {"host": "option"}
            original.metadata["authproxy"]["revision"] = 99

            fresh = (await refresh_tools([original]))[0]
            self.assertTrue(fresh.return_direct)
            self.assertEqual(fresh.handle_tool_error, "tool failed")
            self.assertEqual(fresh.handle_validation_error, "invalid arguments")
            self.assertTrue(fresh.verbose)
            self.assertEqual(fresh.callbacks, [audit])
            self.assertIs(fresh.callbacks[0], audit)
            self.assertEqual(fresh.extras, original.extras)
            self.assertEqual(fresh.metadata["tenant"], "engineering")
            self.assertEqual(fresh.metadata["authproxy"]["revision"], 8)
            self.assertEqual(fresh.metadata["authproxy"]["readiness"], latest["readiness"])
            self.assertEqual(fresh.tags, [
                "authproxy", f"connection:{CONNECTION_ID}",
                "toolset:tls_01example0000002", "host:audit",
            ])

            # The original wrapper retains its settings and generated tags.
            self.assertEqual(original.metadata["authproxy"]["revision"], 99)
            self.assertEqual(original.tags, [
                "authproxy", f"connection:{CONNECTION_ID}",
                f"toolset:{TOOL_SET_ID}", "host:audit",
            ])
            self.assertIsNot(fresh.callbacks, original.callbacks)
            self.assertIsNot(fresh.tags, original.tags)
            self.assertIsNot(fresh.metadata, original.metadata)
            self.assertIsNot(fresh.extras, original.extras)

            # Call through a compiled graph to verify that the callback still
            # executes and observes the updated descriptor and host options.
            messages = await run_node([fresh], [{
                "name": fresh.name, "args": {"calendar": "eng"}, "id": "audit-call",
            }])

        self.assertEqual(len(audit.starts), 1)
        tags, metadata = audit.starts[0]
        self.assertIn("host:audit", tags)
        self.assertEqual(metadata["tenant"], "engineering")
        self.assertEqual(metadata["authproxy"]["revision"], 8)
        self.assertEqual(len(audit.ends), 1)
        self.assertEqual(audit.ends[0].artifact, result)
        self.assertEqual(messages[0].artifact, result)

    async def test_failed_describe_leaves_original_collection_intact(self):
        first = descriptor()
        second = descriptor(toolId="tol_01example0000002")
        for name, response, error in (
            ("revoked", httpx.Response(403), APIError),
            ("different connection", httpx.Response(200, json=descriptor(
                toolId=second["toolId"], revision=8,
                connection={"id": "cxn_wrong", "name": "Other"},
            )), ProtocolError),
        ):
            with self.subTest(name=name):
                requests = []

                def handle(request):
                    requests.append(request)
                    self.assertEqual(request.method, "GET")
                    if request.url.path.endswith("/agent/tools"):
                        return httpx.Response(200, json=page(first, second))
                    if request.url.path.endswith(TOOL_ID):
                        return httpx.Response(200, json=descriptor(revision=8))
                    return response

                async with AuthProxyClient(
                    BASE_URL, lambda: TOKEN, transport=httpx.MockTransport(handle)
                ) as client:
                    tools = await load_tools(client)
                    originals = tools.copy()
                    # The first replacement is valid. Failure to refresh the
                    # second must leave both original wrappers untouched.
                    with self.assertRaises(error) as caught:
                        await refresh_tools(tools)
                    self.assertFalse(caught.exception.may_have_executed)
                    self.assertEqual(len(requests), 3)
                    self.assertTrue(all(current is old for current, old in zip(tools, originals, strict=True)))
                    self.assertEqual([tool.metadata["authproxy"]["revision"] for tool in tools], [7, 7])

    async def test_refresh_rejects_model_name_collision(self):
        latest = descriptor(name="Updated events", revision=8)

        def handle(request):
            if request.url.path.endswith("/agent/tools"):
                return httpx.Response(200, json=page(descriptor()))
            return httpx.Response(200, json=latest)

        async with AuthProxyClient(
            BASE_URL, lambda: TOKEN, transport=httpx.MockTransport(handle)
        ) as client:
            tools = await load_tools(client)
            original = tools[0]

            def local_time() -> str:
                """Return the time."""
                return "noon"

            # A renamed Tool would collide with a local tool already bound to
            # the model. Refuse the replacement collection instead of shadowing it.
            tools.append(StructuredTool.from_function(local_time, name="Updated_events_01example0000001"))
            with self.assertRaises(ValueError):
                await refresh_tools(tools)
            self.assertIs(tools[0], original)
            self.assertEqual(original.metadata["authproxy"]["revision"], 7)


class ToolExecutionTests(unittest.IsolatedAsyncioTestCase):
    """Verify the real framework invocation path and captured execution metadata."""

    async def test_toolnode_forwards_only_model_arguments_and_captures_identity(self):
        arguments = {
            "config": {"toolId": "model-config"},
            "run_manager": "model-run-manager",
            "callbacks": ["model-callback"],
            "tool_call_id": "model-call-id",
            "tool_id": "tol_model_target",
            "expected_revision": 999,
            "connection_id": "cxn_model_target",
        }
        item = descriptor(inputSchema={
            "type": "object",
            "properties": {key: {} for key in arguments},
            "required": list(arguments),
            "additionalProperties": False,
        })
        result = outcome(item, structuredContent={"events": ["one"]})
        requests = []
        tokens = iter(["discovery-token", "rotated-invoke-token"])

        async def token_provider():
            return next(tokens)

        def handle(request):
            requests.append(request)
            if request.method == "GET":
                return httpx.Response(200, json=page(item))
            return httpx.Response(200, json=action_response(result))

        async with AuthProxyClient(
            BASE_URL, token_provider, transport=httpx.MockTransport(handle)
        ) as client:
            tools = await load_tools(client)
            tool = tools[0]

            # Visible metadata is mutable by the host, but invocation must use
            # the original immutable target rather than these edited fields.
            tool.metadata["authproxy"].update({
                "toolId": "tol_mutated", "revision": 100,
                "connection": {"id": "cxn_mutated", "name": "wrong account"},
            })
            messages = await run_node(tools, [{
                "name": tool.name, "args": arguments, "id": "actual-call-id",
            }])

        # Reserved framework names and identity-looking arguments are ordinary
        # JSON fields. The framework call ID and routing identity stay separate.
        self.assertEqual(len(requests), 2)
        self.assertEqual(requests[1].url.path, f"/mounted/api/v1/tools/{TOOL_ID}/_invoke")
        self.assertEqual(requests[0].headers["Authorization"], "Bearer discovery-token")
        self.assertEqual(requests[1].headers["Authorization"], "Bearer rotated-invoke-token")
        self.assertEqual(json.loads(requests[1].content), {
            "apiVersion": VERSION,
            "kind": "ToolInvoke",
            "metadata": {"target": {"apiVersion": VERSION, "kind": "Tool", "id": TOOL_ID}},
            "spec": {"expectedRevision": 7, "arguments": arguments},
        })
        self.assertEqual(len(messages), 1)
        message = messages[0]
        self.assertIsInstance(message, ToolMessage)
        self.assertEqual(message.tool_call_id, "actual-call-id")
        self.assertEqual(message.status, "success")
        self.assertEqual(message.artifact, result)
        self.assertEqual(json.loads(text_content(message.content)), {"events": ["one"]})

    async def test_concurrent_clients_keep_independent_credential_providers(self):
        async def run(account, revision):
            requests = []
            identity = f"cxn_{account}"
            item = descriptor(revision=revision, connection={"id": identity, "name": account})
            result = outcome(item, structuredContent={"account": account})
            tokens = iter([f"{account}-list", f"{account}-invoke"])

            async def token_provider():
                await asyncio.sleep(0)
                return next(tokens)

            async def handle(request):
                requests.append(request)
                await asyncio.sleep(0)
                return httpx.Response(200, json=(page(item) if request.method == "GET"
                                                  else action_response(result)))

            async with AuthProxyClient(
                f"https://{account}.example.test", token_provider,
                transport=httpx.MockTransport(handle),
            ) as client:
                tools = await load_tools(client)
                messages = await run_node(tools, [{
                    "name": tools[0].name, "args": {"calendar": account}, "id": f"call-{account}",
                }])
            return messages[0], requests, result

        # Concurrent tenant instances use the same Tool ID without sharing the
        # credential callback, expected revision, endpoint, or result.
        runs = await asyncio.gather(run("first", 7), run("second", 12))
        for account, revision, (message, requests, result) in zip(
            ("first", "second"), (7, 12), runs, strict=True
        ):
            self.assertEqual(message.tool_call_id, f"call-{account}")
            self.assertEqual(message.artifact, result)
            self.assertEqual([request.url.host for request in requests], [f"{account}.example.test"] * 2)
            self.assertEqual([request.headers["Authorization"] for request in requests], [
                f"Bearer {account}-list", f"Bearer {account}-invoke",
            ])
            self.assertEqual(json.loads(requests[1].content)["spec"], {
                "arguments": {"calendar": account}, "expectedRevision": revision,
            })

    async def test_json_only_structured_results_are_visible_and_keep_artifacts(self):
        item = descriptor()
        results = [outcome(item, structuredContent=value) for value in (
            {"events": ["one"], "count": 9007199254740993}, None, {}, [],
        )]

        def handle(request):
            if request.method == "GET":
                return httpx.Response(200, json=page(item))
            index = int(json.loads(request.content)["spec"]["arguments"]["calendar"])
            return httpx.Response(200, json=action_response(results[index]))

        async with AuthProxyClient(
            BASE_URL, lambda: TOKEN, transport=httpx.MockTransport(handle)
        ) as client:
            tools = await load_tools(client)
            messages = await run_node(tools, [{
                "name": tools[0].name, "args": {"calendar": str(index)}, "id": f"call-{index}",
            } for index in range(len(results))])

        # Both a formed JSON-only result and explicit empty/null results carry
        # meaningful model-visible content and the complete original artifact.
        self.assertEqual(len(messages), len(results))
        for index, (message, result) in enumerate(zip(messages, results, strict=True)):
            self.assertEqual(message.tool_call_id, f"call-{index}")
            self.assertEqual(message.status, "success")
            self.assertEqual(message.artifact, result)
            self.assertEqual(json.loads(text_content(message.content)), result["structuredContent"])

    async def test_formed_errors_preserve_partial_effects_and_call_id(self):
        item = descriptor()
        result = outcome(item,
            isError=True,
            structuredContent={"created": 1},
            error={
                "code": "PROVIDER_FAILURE",
                "message": "Second operation failed.",
                "retryable": False,
                "executionState": "mayHaveExecuted",
            },
        )

        def handle(request):
            return httpx.Response(200, json=(page(item) if request.method == "GET"
                                             else action_response(result)))

        async with AuthProxyClient(
            BASE_URL, lambda: TOKEN, transport=httpx.MockTransport(handle)
        ) as client:
            tools = await load_tools(client)
            messages = await run_node(tools, [{
                "name": tools[0].name, "args": {"calendar": "eng"}, "id": "partial-call",
            }])

        message = messages[0]
        self.assertEqual(message.status, "error")
        self.assertEqual(message.tool_call_id, "partial-call")
        self.assertEqual(message.artifact, result)
        text = text_content(message.content)
        self.assertIn("PROVIDER_FAILURE", text)
        self.assertIn("Second operation failed.", text)
        self.assertIn("mayHaveExecuted", text)
        self.assertIn('"created"', text)

    async def test_rich_result_content_survives_tool_node_normalization(self):
        item = descriptor()
        result = outcome(
            item,
            content=[
                {"type": "text", "text": "Calendar report"},
                {"type": "image", "data": "aW1hZ2U=", "mimeType": "image/png"},
                {"type": "audio", "data": "YXVkaW8=", "mimeType": "audio/wav"},
                {"type": "resource_link", "name": "report", "uri": "custom:report"},
            ],
        )

        def handle(request):
            document = page(item) if request.method == "GET" else action_response(result)
            return httpx.Response(200, json=document)

        async with AuthProxyClient(
            BASE_URL, lambda: TOKEN, transport=httpx.MockTransport(handle)
        ) as client:
            tools = await load_tools(client)
            messages = await run_node(tools, [{
                "name": tools[0].name, "args": {"calendar": "eng"}, "id": "rich-call",
            }])

        # The pinned ToolNode accepts image blocks but cannot render audio.
        # Verify the actual graph retains the image and explicit references
        # without stringifying the entire content list or dropping the audio.
        message = messages[0]
        self.assertEqual(message.status, "success")
        self.assertEqual(message.tool_call_id, "rich-call")
        self.assertEqual(message.artifact, result)
        self.assertIsInstance(message.content, list)
        self.assertEqual(message.content[0], {"type": "text", "text": "Calendar report"})
        self.assertEqual(message.content[1], {
            "type": "image", "base64": "aW1hZ2U=", "mime_type": "image/png",
        })
        self.assertIn("Audio content", message.content[2]["text"])
        self.assertIn("ToolResult artifact", message.content[2]["text"])
        self.assertIn("custom:report", message.content[3]["text"])

    async def test_image_allowlists_are_captured_per_loader(self):
        item = descriptor()
        result = outcome(item, content=[
            {"type": "image", "data": "cG5n", "mimeType": "IMAGE/PNG; name=report.png"},
            {"type": "image", "data": "c3Zn", "mimeType": "image/svg+xml"},
            {"type": "image", "data": "dGlmZg==", "mimeType": "image/tiff"},
        ])
        requests = []

        def handle(request):
            requests.append(request)
            document = page(item) if request.method == "GET" else action_response(result)
            return httpx.Response(200, json=document)

        async with AuthProxyClient(
            BASE_URL, lambda: TOKEN, transport=httpx.MockTransport(handle)
        ) as client:
            # Each loader captures its own allowlist. Mutating the host's list
            # after loading only affects wrappers created by a subsequent load.
            types = ["image/svg+xml", "image/tiff"]
            default = await load_tools(client)
            custom = await load_tools(client, supported_image_types=types)
            types[:] = ["image/png"]
            changed = await load_tools(client, supported_image_types=types)
            empty = await load_tools(client, supported_image_types=[])

            async def invoke(tools, name):
                return (await run_node(tools, [{
                    "name": tools[0].name, "args": {"calendar": "eng"}, "id": name,
                }]))[0]

            messages = await asyncio.gather(*(
                invoke(tools, name) for tools, name in (
                    (default, "default"), (custom, "custom"),
                    (changed, "changed"), (empty, "empty"),
                )
            ))

        self.assertEqual([request.method for request in requests].count("GET"), 4)
        self.assertEqual([request.method for request in requests].count("POST"), 4)
        for message, name, mime_types in zip(
            messages, ("default", "custom", "changed", "empty"),
            (("image/png", None, None), (None, "image/svg+xml", "image/tiff"),
             ("image/png", None, None), (None, None, None)),
            strict=True,
        ):
            self.assertEqual(message.tool_call_id, name)
            self.assertEqual(message.status, "success")
            self.assertEqual(message.artifact, result)
            self.assertEqual(len(message.content), 3)
            for content, original, mime_type in zip(
                message.content, result["content"], mime_types, strict=True
            ):
                if mime_type is None:
                    self.assertEqual(content["type"], "text")
                    self.assertIn("ToolResult artifact", content["text"])
                    self.assertNotIn(original["data"], content["text"])
                else:
                    self.assertEqual(content, {
                        "type": "image", "base64": original["data"], "mime_type": mime_type,
                    })

    async def test_image_conversion_hooks_preserve_artifacts_and_execution_status(self):
        item = descriptor()
        content = [
            {"type": "image", "data": "cG5n", "mimeType": "image/png"},
            {"type": "image", "data": "c3Zn", "mimeType": "IMAGE/SVG+XML; charset=utf-8"},
            {"type": "image", "data": "dGlmZg==", "mimeType": "image/tiff"},
            {"type": "image", "data": "aGVpYw==", "mimeType": "image/heic"},
            {"type": "image", "data": "Ym1w", "mimeType": "image/bmp"},
        ]
        success = outcome(item, content=content)
        failure = outcome(item, content=content, isError=True, error={
            "code": "PARTIAL_FAILURE", "message": "Report incomplete.",
            "retryable": False, "executionState": "mayHaveExecuted",
        })

        async def invoke(account, result, target_mime):
            requests = []
            conversions = []
            types = ["image/png", target_mime]

            def convert(mime_type, data, supported_types):
                conversions.append((mime_type, data, supported_types))
                if mime_type == "image/svg+xml":
                    return target_mime.upper() + "; name=converted", account.encode()
                if mime_type == "image/tiff":
                    return None
                if mime_type == "image/heic":
                    return "image/svg+xml", b"still-unsupported"
                raise RuntimeError("conversion failed")

            async def async_convert(mime_type, data, supported_types):
                await asyncio.sleep(0)
                return convert(mime_type, data, supported_types)

            def handle(request):
                requests.append(request)
                document = page(item) if request.method == "GET" else action_response(result)
                return httpx.Response(200, json=document)

            async with AuthProxyClient(
                f"https://{account}.example.test", lambda: TOKEN,
                transport=httpx.MockTransport(handle),
            ) as client:
                tools = await load_tools(
                    client, supported_image_types=types,
                    image_converter=convert if account == "sync" else async_convert,
                )
                message = (await run_node(tools, [{
                    "name": tools[0].name, "args": {"calendar": "eng"}, "id": account,
                }]))[0]
            return message, requests, conversions

        # Real concurrent ToolNodes use the converter and allowlist captured by
        # their own client. Conversion affects only the model-visible blocks.
        runs = await asyncio.gather(
            invoke("sync", success, "image/jpeg"),
            invoke("async", failure, "image/webp"),
        )
        for (message, requests, conversions), account, result, target_mime in zip(
            runs, ("sync", "async"), (success, failure), ("image/jpeg", "image/webp"),
            strict=True,
        ):
            self.assertEqual([request.method for request in requests], ["GET", "POST"])
            self.assertEqual(message.tool_call_id, account)
            self.assertEqual(message.status, "error" if result["isError"] else "success")
            self.assertEqual(message.artifact, result)
            supported = frozenset(("image/png", target_mime))
            self.assertEqual(conversions, [
                ("image/svg+xml", b"svg", supported),
                ("image/tiff", b"tiff", supported),
                ("image/heic", b"heic", supported),
                ("image/bmp", b"bmp", supported),
            ])
            blocks = message.content
            if result["isError"]:
                self.assertIn("mayHaveExecuted", blocks[0]["text"])
                blocks = blocks[1:]
            self.assertEqual(len(blocks), len(content))
            self.assertEqual(blocks[0], {
                "type": "image", "base64": content[0]["data"], "mime_type": "image/png",
            })
            self.assertEqual(blocks[1], {
                "type": "image", "base64": base64.b64encode(account.encode()).decode(),
                "mime_type": target_mime,
            })
            for block, original in zip(blocks[2:], content[2:], strict=True):
                self.assertEqual(block["type"], "text")
                self.assertIn("ToolResult artifact", block["text"])
                self.assertNotIn(original["data"], block["text"])

    async def test_revision_conflict_requires_refresh_without_replay(self):
        requests = []

        def handle(request):
            requests.append(request)
            if request.method == "GET":
                return httpx.Response(200, json=page(descriptor()))
            return httpx.Response(409, text=TOKEN)

        async with AuthProxyClient(
            BASE_URL, lambda: TOKEN, transport=httpx.MockTransport(handle)
        ) as client:
            tools = await load_tools(client)
            messages = await run_node(tools, [{
                "name": tools[0].name, "args": {"calendar": "eng"}, "id": "stale-call",
            }])

        # A stale descriptor cannot execute. Surface the conflict and leave
        # reloading and rebinding tools to the host application.
        self.assertEqual(len(requests), 2)
        message = messages[0]
        self.assertEqual(message.status, "error")
        self.assertEqual(message.tool_call_id, "stale-call")
        self.assertEqual(message.artifact["code"], "TOOL_REVISION_CHANGED")
        self.assertEqual(message.artifact["httpStatus"], 409)
        self.assertEqual(message.artifact["executionState"], "notStarted")
        self.assertFalse(message.artifact["mayHaveExecuted"])
        self.assertIn("TOOL_REVISION_CHANGED", text_content(message.content))
        self.assertIn("refresh", text_content(message.content).lower())
        self.assertNotIn(TOKEN, message.model_dump_json())

    async def test_mismatched_result_connection_retains_execution_uncertainty(self):
        item = descriptor()
        result = outcome(item, metadata={"connectionId": "cxn_wrong"}, structuredContent=TOKEN)

        def handle(request):
            return httpx.Response(200, json=(page(item) if request.method == "GET"
                                             else action_response(result)))

        async with AuthProxyClient(
            BASE_URL, lambda: TOKEN, transport=httpx.MockTransport(handle)
        ) as client:
            tools = await load_tools(client)
            messages = await run_node(tools, [{
                "name": tools[0].name, "args": {"calendar": "eng"}, "id": "mismatch-call",
            }])

        message = messages[0]
        self.assertEqual(message.status, "error")
        self.assertEqual(message.tool_call_id, "mismatch-call")
        self.assertTrue(message.artifact["mayHaveExecuted"])
        self.assertEqual(message.artifact["executionState"], "mayHaveExecuted")
        self.assertNotIn(TOKEN, message.model_dump_json())

    async def test_direct_async_invocation_and_formed_error_without_call_id(self):
        item = descriptor()
        good = outcome(item, structuredContent={"events": []})
        failed = outcome(item, isError=True, error={
            "code": "NOT_AVAILABLE", "message": "Setup required.",
            "executionState": "notStarted", "retryable": False,
        })
        requests = []

        def handle(request):
            requests.append(request)
            if request.method == "GET":
                return httpx.Response(200, json=page(item))
            return httpx.Response(200, json=action_response(good if len(requests) == 2 else failed))

        async with AuthProxyClient(
            BASE_URL, lambda: TOKEN, transport=httpx.MockTransport(handle)
        ) as client:
            tool = (await load_tools(client))[0]
            arguments = {"calendar": "eng"}
            self.assertEqual(json.loads(text_content(await tool.ainvoke(arguments))), {"events": []})
            with self.assertRaises(ToolException):
                await tool.ainvoke(arguments)
            with self.assertRaises(NotImplementedError):
                tool.invoke(arguments)

        # Direct callers receive content or a formed ToolException. A blocking
        # invocation of these async wrappers must never issue an HTTP request.
        self.assertEqual(len(requests), 3)
