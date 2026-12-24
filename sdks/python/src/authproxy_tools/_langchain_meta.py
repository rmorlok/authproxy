"""Expose progressive Tool discovery and invocation through a fixed tool list."""

from collections.abc import Awaitable, Callable, Iterable
import json
from typing import Any

from langchain_core.tools import StructuredTool

from ._langchain_result import ImageConverter, normalize_supported_image_types
from ._langchain_tool import RawArgumentsStructuredTool, invoke_tool, tool_failure, tool_message
from .client import AuthProxyClient
from .errors import AuthProxyError


_Operation = Callable[[dict[str, Any], str | None], Awaitable[tuple[Any, dict[str, Any]]]]
_SEARCH_NAME = "authproxy_search_tools"
_DESCRIBE_NAME = "authproxy_describe_tool"
_INVOKE_NAME = "authproxy_invoke_tool"


def _meta_tool(
    name: str,
    description: str,
    properties: dict[str, Any],
    required: list[str],
    operation: _Operation,
    *,
    invocation: bool = False,
) -> StructuredTool:
    """Build a native async meta-tool with an explicit model argument contract.

    Validate the outer object before dispatch. The REST client validates
    individual request values and AuthProxy validates authored Tool inputs.
    """
    allowed_fields = frozenset(properties)
    required_fields = frozenset(required)

    async def execute(
        arguments: dict[str, Any], tool_call_id: str | None
    ) -> tuple[Any, dict[str, Any]]:
        """Validate and execute one requested meta-tool operation."""
        if (
            arguments.keys() - allowed_fields
            or required_fields - arguments.keys()
            or any(value is None for value in arguments.values())
        ):
            return tool_failure(
                name, tool_call_id, ValueError("invalid meta-tool arguments"), invocation=invocation
            )

        # The shared invocation helper distinguishes failures before and after
        # sending a request. Leave post-invocation rendering exceptions intact.
        if invocation:
            return await operation(arguments, tool_call_id)
        try:
            return await operation(arguments, tool_call_id)
        except (AuthProxyError, ValueError) as error:
            return tool_failure(name, tool_call_id, error, invocation=False)

    return RawArgumentsStructuredTool(
        name=name,
        description=description,
        args_schema={
            "type": "object",
            "properties": properties,
            "required": required,
            "additionalProperties": False,
        },
        coroutine=execute,
        response_format="content_and_artifact",
        tags=["authproxy"],
    )


def _discovery_result(
    name: str, tool_call_id: str | None, document: dict[str, Any]
) -> tuple[Any, dict[str, Any]]:
    """Expose the authorized response as visible JSON and an intact artifact."""
    return tool_message(
        name,
        tool_call_id,
        json.dumps(document, ensure_ascii=False, separators=(",", ":")),
        document,
    )


def create_meta_tools(
    client: AuthProxyClient,
    *,
    supported_image_types: Iterable[str] | None = None,
    image_converter: ImageConverter | None = None,
) -> list[StructuredTool]:
    """Build three async tools for progressive discovery without making requests.

    Search returns one authorized compact page and includes unavailable Tools
    by default. Describe returns a full descriptor, and invoke requires an
    explicit Tool ID, expected revision, and JSON arguments. Each request
    uses the client's current credentials.
    The caller can bind this fixed list to both the model and its ToolNode.

    Invocation shares native Tool rich result rendering and the same optional
    image policy as load_tools. Discovery never invokes a found Tool, and a
    stale revision requires a separate describe and new invocation decision.
    """
    image_types = normalize_supported_image_types(supported_image_types)
    if image_converter is not None and not callable(image_converter):
        raise ValueError("image_converter must be callable")

    async def search(
        arguments: dict[str, Any], tool_call_id: str | None
    ) -> tuple[Any, dict[str, Any]]:
        """Retrieve one page, including unavailable Tools unless explicitly filtered."""
        options = {"include_unavailable": True, **arguments}
        document = await client.search(schema="compact", **options)
        return _discovery_result(_SEARCH_NAME, tool_call_id, document)

    async def describe(
        arguments: dict[str, Any], tool_call_id: str | None
    ) -> tuple[Any, dict[str, Any]]:
        """Retrieve the current full descriptor for the specified Tool ID."""
        document = await client.describe(arguments["tool_id"], schema="full")
        return _discovery_result(_DESCRIBE_NAME, tool_call_id, document)

    async def invoke(
        arguments: dict[str, Any], tool_call_id: str | None
    ) -> tuple[Any, dict[str, Any]]:
        """Execute exactly one explicit revision-pinned invocation."""
        return await invoke_tool(
            client,
            arguments["tool_id"],
            arguments["arguments"],
            expected_revision=arguments["expected_revision"],
            name=_INVOKE_NAME,
            tool_call_id=tool_call_id,
            supported_image_types=image_types,
            image_converter=image_converter,
        )

    tool_id = {"type": "string", "description": "Exact AuthProxy Tool ID (tol_...)."}
    return [
        _meta_tool(
            _SEARCH_NAME,
            "Find authorized AuthProxy Tools. Returns one page of compact descriptors "
            "with Tool IDs, revisions, connection identities and readiness. Results include "
            "unavailable Tools by default so you can report when a connection needs attention. Use "
            "authproxy_describe_tool for the full schema and usage. If the response "
            "has metadata.continue, pass it as continuation with the same search parameters "
            "to retrieve the next page.",
            {
                "query": {"type": "string", "description": "Keywords to search Tool descriptions and names."},
                "label_selector": {
                    "type": "string",
                    "description": "Restrict results by Tool labels, such as apxy/cxn/-/id=cxn_01example0000001.",
                },
                "tool_set_id": {"type": "string", "description": "Restrict results to a ToolSet ID (tls_...)."},
                "include_unavailable": {
                    "type": "boolean", "default": True,
                    "description": "Set to false to return only ready Tools.",
                },
                "limit": {"type": "integer", "minimum": 1, "maximum": 100, "default": 5},
                "order_by": {
                    "type": "string",
                    "description": "Sort by id, created_at, updated_at, or relevance with optional asc/desc. "
                    "Relevance requires a query; the default is relevance for a query or id otherwise.",
                },
                "continuation": {
                    "type": "string",
                    "description": "Opaque metadata.continue from the preceding page with the same parameters.",
                },
            },
            [],
            search,
        ),
        _meta_tool(
            _DESCRIBE_NAME,
            "Get the current full descriptor for an authorized AuthProxy Tool, including "
            "its revision, input and output schemas when available, usage and examples. "
            "Use that revision and input schema when preparing an invocation.",
            {"tool_id": tool_id.copy()},
            ["tool_id"],
            describe,
        ),
        _meta_tool(
            _INVOKE_NAME,
            "Execute an authorized AuthProxy Tool by ID with its described revision and "
            "JSON arguments. If TOOL_REVISION_CHANGED is returned, call authproxy_describe_tool "
            "again and decide whether to invoke using the updated schema and revision. "
            "Inspect the execution state before attempting another invocation after an error.",
            {
                "tool_id": tool_id.copy(),
                "expected_revision": {
                    "type": "integer", "minimum": 1,
                    "description": "The revision from the Tool descriptor.",
                },
                "arguments": {
                    "type": "object", "additionalProperties": True,
                    "description": "JSON object matching the Tool's input schema. Use {} when it has no inputs.",
                },
            },
            ["tool_id", "expected_revision", "arguments"],
            invoke,
            invocation=True,
        ),
    ]
