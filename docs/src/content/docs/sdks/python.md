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
and compact schemas. `describe(tool_id)` defaults to the full descriptor. Both
search and describe include the full input JSON Schema and any authored usage
guidance or examples when `schema="full"` is requested. See the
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

## LangGraph integration

Install the optional integration to load authorized AuthProxy Tools as native
LangChain `StructuredTool` objects.

```bash
python -m pip install './sdks/python[langchain]'
```

The following example accepts a configured LangChain chat model that supports
tool calls. Bind the loaded Tools to the model and pass the same objects to
LangGraph's `ToolNode` so it can execute the model's calls.

```python
import os

from authproxy_tools import AuthProxyClient
from authproxy_tools.langchain import load_tools
from langgraph.graph import START, MessagesState, StateGraph
from langgraph.prebuilt import ToolNode, tools_condition


async def run_agent(model, prompt):
    async with AuthProxyClient(
        base_url="https://authproxy.example.com",
        token_provider=lambda: os.environ["AUTHPROXY_TOKEN"],
    ) as client:
        tools = await load_tools(client)
        model_with_tools = model.bind_tools(tools)

        async def call_model(state: MessagesState):
            response = await model_with_tools.ainvoke(state["messages"])
            return {"messages": [response]}

        graph = StateGraph(MessagesState)
        graph.add_node("model", call_model)
        graph.add_node("tools", ToolNode(tools))
        graph.add_edge(START, "model")
        graph.add_conditional_edges("model", tools_condition)
        graph.add_edge("tools", "model")
        return await graph.compile().ainvoke({"messages": [("user", prompt)]})
```

`load_tools(client)` loads every Tool the JWT permits
across all connections and ToolSets. It follows every discovery continuation,
requesting pages of five full descriptors with input schemas, authored usage
guidance and examples, including permitted Tools that are currently unavailable.
Unavailable Tools carry their readiness metadata. If a page or schema cannot be
loaded, the loader raises an error.

Use a Tool label selector to narrow the authorized set. For example, select a
single connection using its identity label.

```python
tools = await load_tools(
    client,
    label_selector="apxy/cxn/-/id=cxn_01example0000001",
)
```

Passing `None` or an empty selector applies no additional restriction. An empty
match returns an empty list. An invalid selector raises an error.

Each wrapper captures the Tool ID and revision, while the model supplies the
arguments. Authorization and argument validation take place on the server at
invocation. If AuthProxy reports a revision conflict, refresh the affected
wrapper before invoking again.

An invocation through a model tool call returns a `ToolMessage`. Its content
contains model-facing text, supported image blocks, and structured JSON when
the content blocks have not already conveyed it. This includes explicit JSON
`null` and empty objects or arrays. Audio or other unsupported blocks have
text references, and the full Tool result remains available in `message.artifact`.
Formed Tool errors carry error status and execution state. Inspect the execution
state before deciding whether another invocation is safe.

Calling an individual wrapper directly with `await tool.ainvoke(arguments)`
returns its model-facing content and raises `ToolException` for a formed Tool
error. Use a full model tool call or the REST client's `invoke()` method to
access the complete result. Keep the async client open while its wrappers are
in use.

### Refresh native Tools

When a Tool changes after loading, an invocation pinned to its old revision
can return `TOOL_REVISION_CHANGED`. Use `refresh_tools()` to retrieve its
current descriptor and create an updated wrapper with the new schema and
revision.

```python
from authproxy_tools.langchain import refresh_tools

tools = await refresh_tools(tools, tool_ids=["tol_01example0000001"])
model_with_tools = model.bind_tools(tools)
tool_node = ToolNode(tools)
```

Perform refreshes between graph executions. Build and compile the graph again
with the new model binding and ToolNode so the model sees the same schema
that the execution node uses. Refreshing Tools does not replay an invocation.

Omit `tool_ids` to refresh all AuthProxy wrappers in the list. An empty
collection of IDs refreshes none. Each selected wrapper uses its original
client's current credentials to request the full descriptor, checks that the
Tool still refers to the same connection, and retains its image rendering
settings. Host-set LangChain options such as callbacks, `return_direct`, error
handlers, extra tags, and metadata are retained. The refreshed descriptor
supplies the Tool's new schema, description, and AuthProxy tags and metadata.
Unselected wrappers and ordinary LangChain tools in the list are reused. The
function returns a new list and raises an error if any requested refresh fails,
leaving the original list and wrappers intact.

Call `load_tools()` again instead to reapply a label selector or discover
newly available Tools.

### Progressive Tool discovery

Use `create_meta_tools()` to let the model discover AuthProxy Tools as needed.
The synchronous factory creates three asynchronous LangChain `StructuredTool`
wrappers without making an HTTP request. Bind those same wrappers to the model
and the ToolNode in the graph above.

```python
from authproxy_tools.langchain import create_meta_tools
from langgraph.prebuilt import ToolNode

tools = create_meta_tools(client)
model_with_tools = model.bind_tools(tools)
tool_node = ToolNode(tools)
```

For example, the model can find a calendar Tool, inspect its input schema, and
then decide to invoke it through a sequence of separate tool calls.

1. Call `authproxy_search_tools` with `{"query": "calendar"}` to get matching
   Tool descriptors, including their IDs and compact schemas.
2. Call `authproxy_describe_tool` with `{"tool_id": "tol_01example0000001"}` to
   get the full schema, current revision, and authored usage and examples.
3. Call `authproxy_invoke_tool` with the selected Tool's ID, described revision,
   and arguments, for example
   `{"tool_id": "tol_01example0000001", "expected_revision": 7, "arguments": {"calendar": "engineering"}}`.

Search returns one page of up to five Tools by default, including unavailable
Tools. Their readiness fields can tell the model why a Tool is unavailable.
Pass `include_unavailable: false` to search only ready Tools. The model can
also supply `query`, `label_selector`, `tool_set_id`, `limit`, and `order_by`.
For subsequent pages, pass the exact opaque token from `metadata.continue` as
`continuation` and repeat the same query, filters, order, and page size.
AuthProxy checks the client's current JWT permissions separately for every
search, description, and invocation.

Search and describe calls return model-facing JSON with the complete response
in the message artifact. Invoke requires a positive `expected_revision` and
an `arguments` object. If the revision has changed, the model receives
`TOOL_REVISION_CHANGED` and must describe the Tool again before deciding
whether to invoke with the updated schema. Each invocation requires a separate
model call, and the model and ToolNode retain the same three wrappers throughout
the discovery process.

Invocation uses the same rich results, execution-aware errors, and image
rendering policy as loaded native Tools. `create_meta_tools()` also accepts
`supported_image_types` and `image_converter` as described below. Keep its
client open while using the wrappers.

### Configure model-facing images

By default, the adapter sends JPEG, PNG, GIF, and WebP images as model-facing
image blocks. Use `supported_image_types` to supply the media types accepted by
your model. Passing `None` uses `DEFAULT_SUPPORTED_IMAGE_TYPES`, exported by
`authproxy_tools.langchain`. An empty collection keeps all images in the artifact
with text references in the model-facing content.

Provide an `image_converter` callback to convert an image whose media type is
unsupported. The callback receives the normalized source MIME type, decoded
image bytes, and the immutable set of supported image types. Return a tuple of
the converted MIME type and bytes, or `None` to decline. For example, a host
with Pillow installed can convert TIFF images for a model that accepts PNG and
JPEG.

```python
from io import BytesIO
from PIL import Image


def convert_image(mime_type, data, supported_types):
    if mime_type != "image/tiff" or "image/png" not in supported_types:
        return None
    with Image.open(BytesIO(data)) as source, BytesIO() as output:
        source.convert("RGBA").save(output, format="PNG")
        return "image/png", output.getvalue()


tools = await load_tools(
    client,
    supported_image_types={"image/png", "image/jpeg"},
    image_converter=convert_image,
)
```

The callback can also be asynchronous. A declined or failed conversion, or an
unsupported converted MIME type, produces the normal text reference. The full
original ToolResult, including its original image data and MIME type, stays in
the message artifact.
