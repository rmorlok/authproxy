---
title: Python Tools SDK
description: Discover and invoke permitted AuthProxy Tools using asynchronous or synchronous Python clients.
---

Use `authproxy-tools` to discover Tools available to an AuthProxy JWT and invoke
individual Tools by ID. Each client has its own API endpoint and token provider.
The host application supplies the JWT, and AuthProxy checks its
[Tool permissions](/security/permission-resources-and-verbs/#tool-permissions)
and applies the connection credentials during invocation.

## Install

Use Python 3.11 or newer. Install the package from the repository checkout.

```bash
python -m pip install ./sdks/python
```

## Asynchronous client

Pass a token provider that returns the current host-issued JWT. The provider
may be a synchronous function or an asynchronous coroutine function. The
client calls it for every request, allowing the host to rotate the token.

```python
import asyncio
import os

from authproxy_tools import AuthProxyClient


async def main():
    async with AuthProxyClient(
        base_url="https://authproxy.example.com",
        token_provider=lambda: os.environ["AUTHPROXY_TOKEN"],
    ) as client:
        page = await client.search("calendar")
        print([tool["name"] for tool in page["items"]])

        descriptor = await client.describe("tol_01example0000001")
        result = await client.invoke(
            descriptor["toolId"],
            {"calendar": "engineering"},
            expected_revision=descriptor["revision"],
        )
        print(result["isError"])


asyncio.run(main())
```

Set `base_url` to the service URL, including any deployment path prefix. The
client appends `/api/v1` to that URL. Replace the example Tool ID and arguments
with those for your Tool.

`expected_revision` ensures that the Tool still has the described revision at
admission. Omitting it selects the current revision. Pass an empty dictionary
for a Tool without inputs.

Use the async context manager to close the client when finished.

## Synchronous client

Use `SyncAuthProxyClient` for a synchronous application. It exposes the same
methods and accepts a synchronous token provider.

```python
import os

from authproxy_tools import SyncAuthProxyClient

with SyncAuthProxyClient(
    base_url="https://authproxy.example.com",
    token_provider=lambda: os.environ["AUTHPROXY_TOKEN"],
) as client:
    page = client.search("calendar", limit=5)
    print(page["items"])
```

Both clients use a positive `timeout` in seconds, defaulting to 90 seconds
for each HTTPX network operation. Both limit each response to 16 MiB.

## Discovery and pagination

`search()` returns one page of permitted Tool descriptors as a
[`ToolDescriptorList`](/reference/api/#agent-tool-discovery) dictionary. Pass
`label_selector` to narrow the search by Tool label. The following example
retrieves two pages of Tools for a single connection if a second page exists.

```python
filters = {
    "label_selector": "apxy/cxn/-/id=cxn_01example0000001",
    "include_unavailable": True,
    "schema": "full",
    "limit": 20,
}

first = await client.search(**filters)
continuation = first["metadata"].get("continue")
if continuation:
    second = await client.search(**filters, continuation=continuation)
```

Repeat the same query, filters, order and page size with the opaque continuation
token to retrieve each subsequent page. Use `include_unavailable=True` to
include Tools that cannot currently be invoked. Discovery defaults to ready Tools
and compact schemas. `describe(tool_id)` defaults to the full descriptor, including
the input JSON Schema and any usage guidance. See the
[discovery API reference](/reference/api/#agent-tool-discovery) for available
filters and schema options.

## Invocation results and failures

`invoke()` returns the complete `ToolResult` dictionary from the action response,
including `structuredContent` when present, the ordered `content` blocks, the
invocation ID, and error metadata. Explicit JSON `null` values appear as Python
`None`, and omitted fields remain absent.

When a Tool returns a formed error result, `invoke()` returns the dictionary with
`isError` set to `True`. Inspect `result["error"]["executionState"]` to determine
what AuthProxy knows about upstream execution. HTTP-level errors raise `APIError`
with a `status_code`, including `409` when the supplied revision is stale. The
client exposes `CredentialError` for credential failures and `TransportError` or
`ProtocolError` for transport or invalid response failures. These inherit from
`AuthProxyError`. Invalid local arguments raise `ValueError` before sending a
request.

For invocation failures reported by `AuthProxyError`, inspect the exception's
`may_have_executed` attribute before deciding whether additional action is safe.
A request can have reached the upstream even if a response was unavailable or
the awaiting task was cancelled. The clients do not follow redirects or
automatically retry a request. See the
[invocation API reference](/reference/api/#tool-invocation) for result fields and
HTTP statuses.
