"""Exercise the Python SDK's public clients against an in-memory HTTP transport."""

import asyncio
import json
import traceback
import unittest

import httpx

from authproxy_tools import (
    APIError,
    AuthProxyClient,
    CredentialError,
    ProtocolError,
    SyncAuthProxyClient,
    TransportError,
)

VERSION = "authproxy.net/v1alpha1"
TOOL_ID = "tol_01example0000001"
CONNECTION_ID = "cxn_01example0000001"
TOOL_SET_ID = "tls_01example0000001"
BASE_URL = "https://authproxy.example.test/mounted/"
TOKEN = "private-test-token"
CURSOR = "opaque+/= &cursor"


def descriptor(schema="compact"):
    """Return a permitted but currently unavailable Tool from an MCP ToolSet."""
    value = {
        "apiVersion": VERSION,
        "kind": "ToolDescriptor",
        "toolId": TOOL_ID,
        "revision": 7,
        "name": "calendar-list",
        "description": "Find upcoming events.",
        "connection": {"id": CONNECTION_ID, "name": "calendar"},
        "toolSet": {"id": TOOL_SET_ID, "name": "calendar-tools", "generation": 2},
        "catalogRevision": 4,
        "readiness": {"state": "unavailable", "reason": "ConnectionNotReady"},
        "schema": schema,
    }
    if schema != "none":
        value["inputSchema"] = {
            "type": "object", "properties": {"limit": {"maximum": 9007199254740993}}
        }
        value["outputSchema"] = True
    if schema == "full":
        value["usage"] = "Use the calendar slug."
        value["examples"] = [{"calendar": "engineering", "limit": 5}]
    return value


def page(*items, continuation=None):
    """Build a discovery page with an optional opaque continuation."""
    return {
        "apiVersion": VERSION,
        "kind": "ToolDescriptorList",
        "metadata": {} if continuation is None else {"continue": continuation},
        "items": list(items),
    }


def target():
    """Return the wire action's immutable Tool target."""
    return {"apiVersion": VERSION, "kind": "Tool", "id": TOOL_ID}


def result(**overrides):
    """Build a formed Tool result, allowing tests to vary rich result fields."""
    return {
        "toolId": TOOL_ID,
        "revision": 7,
        "invocationId": "tiv_01example0000001",
        "isError": False,
        "content": [],
        "metadata": {
            "connectionId": CONNECTION_ID,
            "toolSetGeneration": 2,
            "catalogRevision": 4,
        },
        **overrides,
    }


def action_response(outcome):
    """Wrap a formed result in the public invocation action response."""
    return {
        "apiVersion": VERSION,
        "kind": "ToolInvoke",
        "metadata": {"target": target()},
        "spec": {},
        "status": {"result": outcome},
    }


class OversizedStream(httpx.AsyncByteStream, httpx.SyncByteStream):
    """Generate an over-limit response in chunks to detect unbounded reads."""

    def __init__(self):
        self.chunks = 0
        self.closed = False

    def __iter__(self):
        for _ in range(18):
            self.chunks += 1
            yield b" " * (1 << 20)

    async def __aiter__(self):
        for chunk in self:
            yield chunk

    def close(self):
        self.closed = True

    async def aclose(self):
        self.close()


class AsyncClientTests(unittest.IsolatedAsyncioTestCase):
    """Cover async request encoding, credential isolation, and error outcomes."""

    async def test_search_one_page_and_opaque_continuation(self):
        requests = []
        tokens = iter(["first-token", "rotated-token", "third-token"])
        first = page(descriptor(), continuation=CURSOR)
        empty = page()

        async def token_provider():
            return next(tokens)

        def handle(request):
            requests.append(request)
            if len(requests) == 1:
                return httpx.Response(
                    200, json=first, headers={"Set-Cookie": "session=previous-identity"}
                )
            return httpx.Response(200, json=empty)

        # Every page is a separate request. Preserve the user's selector and
        # opaque continuation, including characters requiring URL encoding.
        filters = {
            "label_selector": "apxy/cxn/-/id=" + CONNECTION_ID + ",env in (prod,test)",
            "tool_set_id": TOOL_SET_ID,
            "include_unavailable": True,
            "limit": 2,
            "order_by": "created_at desc",
        }
        async with AuthProxyClient(
            BASE_URL, token_provider, transport=httpx.MockTransport(handle)
        ) as client:
            self.assertEqual(await client.search("calendar & events", **filters), first)
            self.assertEqual(len(requests), 1)
            self.assertEqual(
                await client.search("calendar & events", continuation=CURSOR, **filters),
                empty,
            )
            self.assertEqual(
                await client.search(label_selector="", schema="none"), empty
            )

        expected_query = {
            "query": "calendar & events",
            "labelSelector": filters["label_selector"],
            "toolSetId": TOOL_SET_ID,
            "includeUnavailable": "true",
            "schema": "compact",
            "limit": "2",
            "orderBy": "created_at desc",
        }
        self.assertEqual(len(requests), 3)
        for request, token in zip(
            requests, ["first-token", "rotated-token", "third-token"]
        ):
            self.assertEqual(request.method, "GET")
            self.assertEqual(request.url.path, "/mounted/api/v1/agent/tools")
            self.assertEqual(request.headers["Authorization"], "Bearer " + token)
            self.assertEqual(request.headers["Accept"], "application/json")
            self.assertNotIn("Cookie", request.headers)
        self.assertEqual(dict(requests[0].url.params), expected_query)
        self.assertEqual(
            dict(requests[1].url.params), {**expected_query, "continue": CURSOR}
        )
        self.assertEqual(dict(requests[2].url.params), {"schema": "none", "limit": "5"})

    async def test_describe_defaults_to_full_and_preserves_wire_fields(self):
        requests = []

        def handle(request):
            requests.append(request)
            return httpx.Response(200, json=descriptor(request.url.params["schema"]))

        async with AuthProxyClient(
            BASE_URL, lambda: TOKEN, transport=httpx.MockTransport(handle)
        ) as client:
            # Full detail preserves an unavailable Tool's usage, example
            # arguments, exact integer schema limits, and generation metadata.
            self.assertEqual(await client.describe(TOOL_ID), descriptor("full"))
            self.assertEqual(
                await client.describe(TOOL_ID, schema="none"), descriptor("none")
            )
        self.assertEqual(len(requests), 2)
        self.assertEqual(requests[0].url.path, "/mounted/api/v1/agent/tools/" + TOOL_ID)
        self.assertEqual(dict(requests[0].url.params), {"schema": "full"})
        self.assertEqual(dict(requests[1].url.params), {"schema": "none"})

    async def test_tool_id_cannot_inject_query_fragment_or_path(self):
        requests = []

        def handle(request):
            requests.append(request)
            return httpx.Response(404)

        # Treat the ID as one opaque segment rather than letting its encoded
        # query, fragment, or percent escape become part of the URL syntax.
        tool_id = "tol_example?q=1#fragment%2F"
        encoded = b"tol_example%3Fq%3D1%23fragment%252F"
        async with AuthProxyClient(
            BASE_URL, lambda: TOKEN, transport=httpx.MockTransport(handle)
        ) as client:
            with self.assertRaises(APIError):
                await client.describe(tool_id)
            with self.assertRaises(APIError):
                await client.invoke(tool_id, {})
        self.assertEqual(len(requests), 2)
        self.assertEqual(
            requests[0].url.raw_path, b"/mounted/api/v1/agent/tools/" + encoded + b"?schema=full"
        )
        self.assertEqual(
            requests[1].url.raw_path, b"/mounted/api/v1/tools/" + encoded + b"/_invoke"
        )
        self.assertEqual(json.loads(requests[1].content)["metadata"]["target"]["id"], tool_id)

    async def test_invocation_wraps_request_and_preserves_formed_results(self):
        arguments = {"limit": 9007199254740993, "calendar": "engineering", "filter": None}
        rich = result(
            structuredContent=None,
            content=[
                {"type": "text", "text": ""},
                {"type": "image", "data": "aW1hZ2U=", "mimeType": "image/png"},
                {"type": "audio", "data": "YXVkaW8=", "mimeType": "audio/wav"},
                {"type": "resource_link", "name": "report", "uri": "urn:example:report"},
                {
                    "type": "resource",
                    "resource": {"uri": "urn:example:inline", "text": "inline data"},
                },
            ],
            provider={"largeNumber": 9007199254740993},
        )
        formed_error = result(
            isError=True,
            error={
                "code": "PENDING",
                "message": "Connection setup is required.",
                "details": None,
                "retryable": False,
                "executionState": "notStarted",
            },
        )
        outcomes = iter([rich, formed_error])
        requests = []

        def handle(request):
            requests.append(request)
            return httpx.Response(200, json=action_response(next(outcomes)))

        # Formed errors are returned intact, including their execution state.
        # JSON null must remain distinguishable from an absent key.
        async with AuthProxyClient(
            BASE_URL, lambda: TOKEN, transport=httpx.MockTransport(handle)
        ) as client:
            self.assertEqual(await client.invoke(TOOL_ID, arguments, expected_revision=7), rich)
            returned = await client.invoke(TOOL_ID, {})
            self.assertEqual(returned, formed_error)
            self.assertNotIn("structuredContent", returned)

        self.assertEqual(len(requests), 2)
        for request in requests:
            self.assertEqual(request.method, "POST")
            self.assertEqual(request.url.path, "/mounted/api/v1/tools/" + TOOL_ID + "/_invoke")
            self.assertEqual(request.headers["Authorization"], "Bearer " + TOKEN)
            self.assertEqual(request.headers["Content-Type"], "application/json")
        common = {"apiVersion": VERSION, "kind": "ToolInvoke", "metadata": {"target": target()}}
        self.assertEqual(
            json.loads(requests[0].content),
            {**common, "spec": {"arguments": arguments, "expectedRevision": 7}},
        )
        self.assertEqual(json.loads(requests[1].content), {**common, "spec": {"arguments": {}}})

    async def test_concurrent_clients_keep_credentials_and_endpoint_isolated(self):
        requests = []

        async def handle(request):
            await asyncio.sleep(0)
            requests.append((request.url.host, request.headers["Authorization"]))
            return httpx.Response(200, json=page())

        # Separate host clients share neither a cached token nor an API URL.
        async with (
            AuthProxyClient(
                "https://tenant-one.example.test",
                lambda: "token-one",
                transport=httpx.MockTransport(handle),
            ) as first,
            AuthProxyClient(
                "https://tenant-two.example.test",
                lambda: "token-two",
                transport=httpx.MockTransport(handle),
            ) as second,
        ):
            await asyncio.gather(first.search(), second.search())

        self.assertCountEqual(requests, [
            ("tenant-one.example.test", "Bearer token-one"),
            ("tenant-two.example.test", "Bearer token-two"),
        ])

    async def test_local_validation_and_credentials_prevent_dispatch(self):
        def unexpected_request(request):
            self.fail("invalid local input or credentials reached the transport")

        # Reject invalid identity paths, argument shapes, revisions, and search
        # options before opening a connection.
        transport = httpx.MockTransport(unexpected_request)
        async with AuthProxyClient(BASE_URL, lambda: TOKEN, transport=transport) as client:
            for tool_id in (
                "../escape", "cxn_01example0000001", "tol_abc/../escape", "tol_abc\\escape"
            ):
                with self.subTest(tool_id=tool_id), self.assertRaises(ValueError):
                    await client.describe(tool_id)
            for revision in (0, -1, 1 << 64, True):
                with self.subTest(revision=revision), self.assertRaises(ValueError):
                    await client.invoke(TOOL_ID, {}, expected_revision=revision)
            for arguments in ([], None, {"limit": float("nan")}, {"secret": object()}):
                with self.subTest(arguments=arguments), self.assertRaises(ValueError):
                    await client.invoke(TOOL_ID, arguments)
            for limit in (0, 101, True):
                with self.subTest(limit=limit), self.assertRaises(ValueError):
                    await client.search(limit=limit)
            with self.assertRaises(ValueError):
                await client.describe(TOOL_ID, schema="unsupported")

        def failing_provider():
            raise RuntimeError("private-key-material")

        # Credential callbacks and invalid bearer values must fail locally
        # without exposing their contents through diagnostics or traceback.
        for provider in (
            lambda: "",
            lambda: "private-key-material\nX-Secret: injection",
            lambda: "x" * (64 * 1024 + 1),
            lambda: None,
            failing_provider,
        ):
            async with AuthProxyClient(BASE_URL, provider, transport=transport) as client:
                with self.assertRaises(CredentialError) as caught:
                    await client.invoke(TOOL_ID, {})
                self.assertFalse(caught.exception.may_have_executed)
                self.assertNotIn(
                    "private-key-material", "".join(traceback.format_exception(caught.exception))
                )

    async def test_http_refusals_and_uncertain_failure_do_not_retry_or_leak(self):
        # All documented pre-admission refusals are known unsent. Other
        # failures, including an unexpected redirect, cannot establish that
        # upstream side effects did not occur.
        cases = [(code, False) for code in (400, 401, 403, 404, 409, 413)]
        cases += [(500, True), (429, True), (307, True)]
        for status, uncertain in cases:
            with self.subTest(status=status):
                requests = []

                def handle(request):
                    requests.append(request)
                    return httpx.Response(
                        status,
                        headers={"Location": "https://untrusted.example.test"},
                        content=b"sensitive-provider-error",
                    )

                async with AuthProxyClient(
                    BASE_URL, lambda: TOKEN, transport=httpx.MockTransport(handle)
                ) as client:
                    with self.assertRaises(APIError) as caught:
                        await client.invoke(TOOL_ID, {})
                self.assertEqual(caught.exception.status_code, status)
                self.assertEqual(caught.exception.may_have_executed, uncertain)
                self.assertNotIn("sensitive-provider-error", str(caught.exception))
                self.assertNotIn(TOKEN, str(caught.exception))
                self.assertEqual(len(requests), 1)

    async def test_argument_keys_are_not_coerced_before_dispatch(self):
        requests = []
        token_calls = []

        def token_provider():
            token_calls.append(True)
            return TOKEN

        def handle(request):
            requests.append(request)
            return httpx.Response(200, json=action_response(result()))

        # Python's JSON encoder normally coerces integer and Boolean dictionary
        # keys to strings. Reject that lossy conversion even in nested arrays
        # before obtaining credentials.
        async with AuthProxyClient(
            BASE_URL, token_provider, transport=httpx.MockTransport(handle)
        ) as client:
            for arguments in (
                {1: "number", "1": "string"},
                {"nested": [{False: "boolean"}]},
                {"nested": ({None: "null"},)},
            ):
                with self.subTest(arguments=arguments), self.assertRaises(ValueError):
                    await client.invoke(TOOL_ID, arguments)
            self.assertEqual(token_calls, [])
            self.assertEqual(requests, [])
            # Tuples use the encoder's ordinary JSON array representation.
            await client.invoke(TOOL_ID, {"nested": ("text", {"count": 2})})
        self.assertEqual(len(token_calls), 1)
        self.assertEqual(len(requests), 1)
        self.assertEqual(
            json.loads(requests[0].content)["spec"],
            {"arguments": {"nested": ["text", {"count": 2}]}},
        )

    async def test_transport_error_keeps_execution_uncertainty(self):
        requests = []

        def handle(request):
            requests.append(request)
            raise httpx.ReadTimeout("private-transport-detail", request=request)

        async with AuthProxyClient(
            BASE_URL, lambda: TOKEN, transport=httpx.MockTransport(handle)
        ) as client:
            # A delayed or lost response may come after provider side effects.
            with self.assertRaises(TransportError) as caught:
                await client.invoke(TOOL_ID, {})
            self.assertTrue(caught.exception.may_have_executed)
            self.assertNotIn(
                "private-transport-detail", "".join(traceback.format_exception(caught.exception))
            )
            self.assertEqual(len(requests), 1)
            with self.assertRaises(TransportError) as caught:
                await client.search()
            self.assertFalse(caught.exception.may_have_executed)

    async def test_rejects_mismatched_discovery_and_invocation_responses(self):
        malformed_descriptor = descriptor("full")
        del malformed_descriptor["inputSchema"]
        wrong_tool = descriptor("full") | {"toolId": "tol_different"}
        bad_result = action_response(result(revision=8))
        wrong_target = action_response(result())
        wrong_target["metadata"]["target"]["id"] = "tol_different"
        for doc, invocation in (
            (descriptor("compact"), False),
            (malformed_descriptor, False),
            (wrong_tool, False),
            (bad_result, True),
            (wrong_target, True),
            (action_response(result(toolId="tol_different")), True),
            (action_response(result(content=None)), True),
            (action_response(result(isError=True)), True),
            ("not-a-document", True),
        ):
            with self.subTest(doc=doc):
                transport = httpx.MockTransport(lambda _: httpx.Response(200, json=doc))
                async with AuthProxyClient(BASE_URL, lambda: TOKEN, transport=transport) as client:
                    with self.assertRaises(ProtocolError) as caught:
                        if invocation:
                            await client.invoke(TOOL_ID, {}, expected_revision=7)
                        else:
                            await client.describe(TOOL_ID)
                self.assertEqual(caught.exception.may_have_executed, invocation)

        # An excessive page or non-string cursor cannot be consumed safely.
        for doc in (
            page(descriptor(), descriptor()),
            page(continuation=123),
            page(descriptor("none")),
        ):
            transport = httpx.MockTransport(lambda _: httpx.Response(200, json=doc))
            async with AuthProxyClient(BASE_URL, lambda: TOKEN, transport=transport) as client:
                with self.assertRaises(ProtocolError) as caught:
                    await client.search(limit=1)
                self.assertFalse(caught.exception.may_have_executed)

    async def test_malformed_json_response_is_protocol_failure_after_send(self):
        # JSON's non-finite constants and truncated encoding cannot constitute
        # a valid action result. Treat them conservatively after the request.
        for body in (b'{"documents":', b'{"value":NaN}', b'{"value":"\xff"}'):
            transport = httpx.MockTransport(lambda _: httpx.Response(200, content=body))
            async with AuthProxyClient(BASE_URL, lambda: TOKEN, transport=transport) as client:
                with self.assertRaises(ProtocolError) as caught:
                    await client.invoke(TOOL_ID, {})
                self.assertTrue(caught.exception.may_have_executed)

    async def test_response_limit_stops_stream_and_closes_response(self):
        stream = OversizedStream()
        transport = httpx.MockTransport(lambda _: httpx.Response(200, stream=stream))
        async with AuthProxyClient(BASE_URL, lambda: TOKEN, transport=transport) as client:
            with self.assertRaises(ProtocolError) as caught:
                await client.invoke(TOOL_ID, {})
            self.assertTrue(caught.exception.may_have_executed)
            self.assertTrue(stream.closed)
            self.assertLessEqual(stream.chunks, 17)

    async def test_cancellation_propagates_without_replay(self):
        entered = asyncio.Event()
        calls = 0

        async def handle(request):
            nonlocal calls
            calls += 1
            entered.set()
            await asyncio.Event().wait()

        async with AuthProxyClient(
            BASE_URL, lambda: TOKEN, transport=httpx.MockTransport(handle)
        ) as client:
            invoking = asyncio.create_task(client.invoke(TOOL_ID, {}))
            await entered.wait()
            invoking.cancel()
            with self.assertRaises(asyncio.CancelledError):
                await invoking
            self.assertEqual(calls, 1)


class SyncClientTests(unittest.TestCase):
    """Verify the synchronous client uses the same HTTP and validation contract."""

    def test_sync_search_describe_invoke_and_token_rotation(self):
        requests = []
        tokens = iter(["one", "two", "three"])
        documents = iter([
            page(descriptor(), continuation=CURSOR),
            descriptor("full"),
            action_response(result(structuredContent=[])),
        ])

        def handle(request):
            requests.append(request)
            return httpx.Response(200, json=next(documents))

        with SyncAuthProxyClient(
            BASE_URL, lambda: next(tokens), transport=httpx.MockTransport(handle)
        ) as client:
            self.assertEqual(
                client.search(label_selector="env=prod", continuation=CURSOR),
                page(descriptor(), continuation=CURSOR),
            )
            self.assertEqual(client.describe(TOOL_ID), descriptor("full"))
            self.assertEqual(
                client.invoke(TOOL_ID, {}, expected_revision=7), result(structuredContent=[])
            )

        self.assertEqual([request.method for request in requests], ["GET", "GET", "POST"])
        self.assertEqual([request.url.path for request in requests], [
            "/mounted/api/v1/agent/tools",
            "/mounted/api/v1/agent/tools/" + TOOL_ID,
            "/mounted/api/v1/tools/" + TOOL_ID + "/_invoke",
        ])
        self.assertEqual(
            [request.headers["Authorization"] for request in requests],
            ["Bearer one", "Bearer two", "Bearer three"],
        )
        self.assertEqual(dict(requests[0].url.params), {
            "labelSelector": "env=prod", "continue": CURSOR,
            "schema": "compact", "limit": "5",
        })
        self.assertEqual(
            json.loads(requests[2].content)["spec"], {"arguments": {}, "expectedRevision": 7}
        )

    def test_invalid_base_urls_fail_before_use(self):
        for url in (
            "", "example.test", "ftp://example.test", "https://",
            "https://user:secret@example.test", "https://example.test?query=1",
            "https://example.test?", "https://example.test#fragment",
            "https://example.test#", "https://example.test:invalid",
        ):
            for client in (AuthProxyClient, SyncAuthProxyClient):
                with self.subTest(url=url, client=client.__name__), self.assertRaises(ValueError):
                    client(url, lambda: TOKEN)

    def test_sync_client_requires_a_synchronous_provider(self):
        async def token_provider():
            return TOKEN

        def unexpected_request(request):
            self.fail("async token callback reached the synchronous transport")

        # A coroutine is not a usable bearer value in the blocking interface.
        with SyncAuthProxyClient(
            BASE_URL, token_provider, transport=httpx.MockTransport(unexpected_request)
        ) as client:
            with self.assertRaises(CredentialError) as caught:
                client.invoke(TOOL_ID, {})
            self.assertFalse(caught.exception.may_have_executed)

    def test_sync_errors_and_response_limit(self):
        # Sync callers see the same safe API statuses and failure uncertainty.
        requests = []

        def handle(request):
            requests.append(request)
            return httpx.Response(409, content=b"sensitive-provider-error")

        with SyncAuthProxyClient(
            BASE_URL, lambda: TOKEN, transport=httpx.MockTransport(handle)
        ) as client:
            with self.assertRaises(APIError) as caught:
                client.invoke(TOOL_ID, {}, expected_revision=7)
            self.assertEqual(caught.exception.status_code, 409)
            self.assertFalse(caught.exception.may_have_executed)
            self.assertNotIn("sensitive-provider-error", str(caught.exception))
        self.assertEqual(len(requests), 1)
        stream = OversizedStream()
        transport = httpx.MockTransport(lambda _: httpx.Response(200, stream=stream))
        with SyncAuthProxyClient(BASE_URL, lambda: TOKEN, transport=transport) as client:
            with self.assertRaises(ProtocolError) as caught:
                client.search()
            self.assertFalse(caught.exception.may_have_executed)
            self.assertTrue(stream.closed)
            self.assertLessEqual(stream.chunks, 17)
