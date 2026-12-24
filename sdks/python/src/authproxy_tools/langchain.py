"""Load and refresh AuthProxy Tools as asynchronous LangChain tools."""

from collections.abc import Iterable, Sequence
from copy import deepcopy
from dataclasses import dataclass
from hashlib import sha256
import json
import re
from typing import Any, TypeVar, cast

try:
    from langchain_core.messages import ToolMessage
    from langchain_core.tools import BaseTool, StructuredTool, ToolException
    from pydantic import PrivateAttr
except ModuleNotFoundError as error:
    if error.name == "langchain_core":
        raise ImportError("Install authproxy-tools[langchain] to load LangChain Tools") from None
    raise

from ._langchain_result import (
    DEFAULT_SUPPORTED_IMAGE_TYPES,
    ImageConverter,
    diagnostic_content,
    failure_diagnostic,
    normalize_supported_image_types,
    result_content,
)
from ._protocol import describe_request
from .client import AuthProxyClient
from .errors import AuthProxyError, ProtocolError

__all__ = ["DEFAULT_SUPPORTED_IMAGE_TYPES", "ImageConverter", "load_tools", "refresh_tools"]

_PAGE_SIZE = 5
_MAX_NAME_LENGTH = 64
_ToolT = TypeVar("_ToolT", StructuredTool, BaseTool)


@dataclass(frozen=True)
class _ToolBinding:
    """Capture the identity, client, and rendering policy of one native wrapper.

    Invocation and refresh both use this binding instead of the mutable public
    metadata. The client obtains current credentials for each request.
    """

    client: AuthProxyClient
    tool_id: str
    revision: int
    connection_id: str
    supported_image_types: frozenset[str]
    image_converter: ImageConverter | None
    # Capture generated tags so refresh can replace them while retaining host tags.
    generated_tags: tuple[str, ...]

    def __deepcopy__(self, memo: dict[int, Any]) -> "_ToolBinding":
        """Keep the captured client and policy shared when LangChain copies a tool.

        The invocation coroutine retains this same binding. Copying the client
        would also attempt to copy its HTTP transport and credential provider.
        """
        return self


class _AuthProxyStructuredTool(StructuredTool):
    """Keep the captured binding and model arguments separate from public metadata."""

    # Exclude the client and runtime rendering policy from model serialization.
    _binding: _ToolBinding = PrivateAttr()

    def _to_args_and_kwargs(
        self, tool_input: str | dict[str, Any], tool_call_id: str | None
    ) -> tuple[tuple[Any, ...], dict[str, Any]]:
        """Pass authored arguments and the framework call ID as separate values.

        StructuredTool normally expands the JSON object into kwargs, where
        names such as config and run_manager collide with framework arguments.
        Preserve the original object and let AuthProxy validate its schema.
        """
        if not isinstance(tool_input, dict):
            raise ToolException("Tool arguments must be a JSON object")
        return (tool_input.copy(), tool_call_id), {}


def _tool_name(name: str, tool_id: str) -> str:
    """Generate a provider-compatible name with a stable Tool ID suffix."""
    stem = re.sub(r"[^A-Za-z0-9_-]+", "_", name).strip("_-") or "tool"
    suffix = tool_id.removeprefix("tol_")
    # AuthProxy allocates 16-character alphanumeric ID suffixes. Hash unusual
    # IDs instead of truncating or replacing characters that distinguish them.
    if not re.fullmatch(r"[A-Za-z0-9]{1,16}", suffix):
        suffix = sha256(tool_id.encode("utf-8")).hexdigest()[:16]
    return f"{stem[:_MAX_NAME_LENGTH - len(suffix) - 1]}_{suffix}"


def _metadata(descriptor: dict[str, Any]) -> dict[str, Any]:
    """Project known public descriptor fields into metadata, without secrets."""
    connection = descriptor["connection"]
    readiness = {
        key: descriptor["readiness"][key]
        for key in ("state", "reason", "message")
        if key in descriptor["readiness"]
    }
    if any(not isinstance(value, str) for value in readiness.values()):
        raise ProtocolError("invalid Tool readiness metadata")
    metadata = {
        "toolId": descriptor["toolId"],
        "revision": descriptor["revision"],
        "name": descriptor["name"],
        "connection": {"id": connection["id"], "name": connection["name"]},
        "readiness": readiness,
    }

    tool_set = descriptor.get("toolSet")
    if tool_set is not None:
        if (
            not isinstance(tool_set, dict)
            or not isinstance(tool_set.get("id"), str)
            or not tool_set["id"].startswith("tls_")
            or not isinstance(tool_set.get("name"), str)
            or not tool_set["name"].strip()
            or type(tool_set.get("generation")) is not int
            or tool_set["generation"] <= 0
        ):
            raise ProtocolError("invalid ToolSet identity in descriptor")
        metadata["toolSet"] = {
            key: tool_set[key] for key in ("id", "name", "generation")
        }
    if "catalogRevision" in descriptor:
        revision = descriptor["catalogRevision"]
        if tool_set is None or type(revision) is not int or revision <= 0:
            raise ProtocolError("invalid Tool catalog revision in descriptor")
        metadata["catalogRevision"] = revision

    health = descriptor.get("connectionHealth")
    if health is not None:
        if not isinstance(health, dict) or health.get("state") not in (
            "healthy", "unhealthy"
        ):
            raise ProtocolError("invalid Tool connection health metadata")
        metadata["connectionHealth"] = {"state": health["state"]}

    hints = descriptor.get("hints")
    if hints is not None:
        if not isinstance(hints, dict):
            raise ProtocolError("invalid Tool descriptor hints")
        public_hints = {}
        for key in ("readOnly", "destructive", "idempotent"):
            if key not in hints:
                continue
            hint = hints[key]
            if (
                not isinstance(hint, dict)
                or type(hint.get("value")) is not bool
                or hint.get("provenance") not in ("administrator", "provider")
            ):
                raise ProtocolError("invalid Tool descriptor hint")
            public_hints[key] = {
                "value": hint["value"], "provenance": hint["provenance"]
            }
        metadata["hints"] = public_hints
    return metadata


def _description(descriptor: dict[str, Any], metadata: dict[str, Any]) -> str:
    """Include account identity and authored guidance in model-visible prose."""
    connection = metadata["connection"]
    paragraphs = [
        descriptor["description"],
        f"Connection {connection['name']} ({connection['id']}).",
    ]
    tool_set = metadata.get("toolSet")
    if tool_set is not None:
        paragraphs.append(
            f"ToolSet {tool_set['name']} ({tool_set['id']}), "
            f"generation {tool_set['generation']}."
        )
    readiness = metadata["readiness"]
    if readiness["state"] != "ready":
        paragraphs.append(f"Current availability: {readiness['state']}.")
        if readiness.get("message"):
            paragraphs.append(readiness["message"])

    if "usage" in descriptor:
        usage = descriptor["usage"]
        if not isinstance(usage, str):
            raise ProtocolError("invalid Tool descriptor usage")
        if usage:
            paragraphs.append(f"Usage\n{usage}")
    if "examples" in descriptor:
        examples = descriptor["examples"]
        if not isinstance(examples, list) or not all(
            isinstance(example, dict) for example in examples
        ):
            raise ProtocolError("invalid Tool descriptor examples")
        if examples:
            paragraphs.append(f"Examples\n{json.dumps(examples, ensure_ascii=False)}")
    return "\n\n".join(paragraphs)


def _wrap_tool(
    client: AuthProxyClient,
    descriptor: dict[str, Any],
    *,
    supported_image_types: frozenset[str],
    image_converter: ImageConverter | None,
) -> _AuthProxyStructuredTool:
    """Capture a Tool revision, bound connection, and client in a native wrapper."""
    tool_id = descriptor["toolId"]
    try:
        # Reuse the REST client's local ID validation before making a wrapper.
        describe_request(tool_id, "full")
    except ValueError:
        raise ProtocolError("invalid Tool ID in descriptor") from None

    metadata = _metadata(descriptor)
    connection_id = metadata["connection"]["id"]
    name = _tool_name(descriptor["name"], tool_id)
    tags = ["authproxy", f"connection:{connection_id}"]
    if "toolSet" in metadata:
        tags.append(f"toolset:{metadata['toolSet']['id']}")
    binding = _ToolBinding(
        client=client,
        tool_id=tool_id,
        revision=descriptor["revision"],
        connection_id=connection_id,
        supported_image_types=supported_image_types,
        image_converter=image_converter,
        generated_tags=tuple(tags),
    )

    async def execute(
        arguments: dict[str, Any], tool_call_id: str | None
    ) -> tuple[Any, dict[str, Any]]:
        """Invoke the captured revision once and correlate the framework result."""
        try:
            result = await binding.client.invoke(
                binding.tool_id, arguments, expected_revision=binding.revision
            )
            if result["metadata"]["connectionId"] != binding.connection_id:
                raise ProtocolError(
                    "Tool invocation returned a different connection",
                    may_have_executed=True,
                )
        except (AuthProxyError, ValueError) as error:
            if tool_call_id is None:
                raise
            diagnostic = failure_diagnostic(error)
            return ToolMessage(
                content=diagnostic_content(diagnostic),
                artifact=diagnostic,
                tool_call_id=tool_call_id,
                name=name,
                status="error",
            ), diagnostic

        content = await result_content(
            result,
            supported_image_types=binding.supported_image_types,
            image_converter=binding.image_converter,
        )
        if tool_call_id is None:
            # LangChain's direct dict invocation returns content without an
            # artifact. Preserve its error semantics for direct callers too.
            if result["isError"]:
                raise ToolException(diagnostic_content(result["error"])[0]["text"])
            return content, result

        # A ToolMessage returned as the content bypasses LangChain's default
        # success formatting. Retain the real call ID and full rich result on
        # both success and formed errors, including in tool-end callbacks.
        return ToolMessage(
            content=content,
            artifact=result,
            tool_call_id=tool_call_id,
            name=name,
            status="error" if result["isError"] else "success",
        ), result

    tool = _AuthProxyStructuredTool(
        name=name,
        description=_description(descriptor, metadata),
        args_schema=deepcopy(descriptor["inputSchema"]),
        coroutine=execute,
        response_format="content_and_artifact",
        tags=tags,
        metadata={"authproxy": metadata},
    )
    tool._binding = binding
    return tool


def _copy_host_options(
    original: _AuthProxyStructuredTool, replacement: _AuthProxyStructuredTool
) -> None:
    """Carry LangChain settings to a refreshed wrapper without changing either binding.

    Keep callback handlers and host metadata values shared, but copy their
    containers. AuthProxy-generated tags and metadata describe the new revision.
    """
    replacement.return_direct = original.return_direct
    replacement.verbose = original.verbose
    replacement.handle_tool_error = original.handle_tool_error
    replacement.handle_validation_error = original.handle_validation_error
    replacement.callbacks = (
        original.callbacks.copy() if isinstance(original.callbacks, list) else original.callbacks
    )
    if original.extras is not None:
        replacement.extras = original.extras.copy()
    host_tags = [
        tag for tag in original.tags or [] if tag not in original._binding.generated_tags
    ]
    replacement.tags = list(dict.fromkeys([*(replacement.tags or []), *host_tags]))
    replacement.metadata = {**(original.metadata or {}), **(replacement.metadata or {})}


async def load_tools(
    client: AuthProxyClient,
    *,
    label_selector: str | None = None,
    supported_image_types: Iterable[str] | None = None,
    image_converter: ImageConverter | None = None,
) -> list[StructuredTool]:
    """Load every authorized Tool, including temporarily unavailable Tools.

    Request full descriptors on every page with an optional label selector.
    The returned native tools capture the discovered revision and use the
    client's current credentials for invocation. Discovery failures raise
    without returning a partial collection or invoking any Tool.

    ``supported_image_types`` replaces the default JPEG, PNG, GIF, and WebP
    allowlist when supplied. Capture an immutable copy for these wrappers.
    ``image_converter`` receives the normalized source MIME type, decoded
    image bytes, and immutable set of supported types. The sync or async hook
    returns a supported MIME type and converted bytes, or None to decline.
    Failed or declined conversion yields a text reference to the original
    result artifact.
    """
    image_types = normalize_supported_image_types(supported_image_types)
    if image_converter is not None and not callable(image_converter):
        raise ValueError("image_converter must be callable")

    tools: list[StructuredTool] = []
    seen_ids: set[str] = set()
    seen_names: set[str] = set()
    seen_cursors: set[str] = set()
    continuation: str | None = None

    while True:
        page = await client.search(
            label_selector=label_selector,
            schema="full",
            include_unavailable=True,
            limit=_PAGE_SIZE,
            continuation=continuation,
        )
        for descriptor in page["items"]:
            tool_id = descriptor["toolId"]
            if tool_id in seen_ids:
                raise ProtocolError("Tool discovery returned a duplicate Tool ID")
            tool = _wrap_tool(
                client,
                descriptor,
                supported_image_types=image_types,
                image_converter=image_converter,
            )
            if tool.name in seen_names:
                raise ProtocolError("Tool discovery returned a duplicate function name")
            seen_ids.add(tool_id)
            seen_names.add(tool.name)
            tools.append(tool)

        continuation = page["metadata"].get("continue")
        if not continuation:
            return tools
        if continuation in seen_cursors:
            raise ProtocolError("Tool discovery returned a repeated continuation")
        seen_cursors.add(continuation)


async def refresh_tools(
    tools: Sequence[_ToolT], *, tool_ids: Iterable[str] | None = None
) -> list[_ToolT]:
    """Return a new collection with selected AuthProxy wrappers refreshed.

    By default refresh every native AuthProxy wrapper in the collection. An
    explicit iterable selects Tool IDs, and an empty iterable selects none.
    Unselected wrappers and ordinary LangChain tools retain their identity
    and position. Duplicate wrapper IDs and unknown selected IDs are errors.

    Each refresh describes the Tool using its original client and current
    credentials, checks the bound connection, and builds a new wrapper with
    the current revision and schema, original image policy, and host LangChain
    settings. Failures leave the supplied collection intact. Use the returned
    list for both the model binding and the execution registry at a safe point
    in the graph.
    Refresh never invokes a Tool or automatically retries a failed invocation.
    To re-evaluate discovery filters and membership, call load_tools instead.
    """
    # Snapshot the collection before awaiting network requests, and validate
    # selection using the captured bindings rather than public metadata.
    if isinstance(tools, (str, bytes, BaseTool)):
        raise ValueError("tools must be a collection of LangChain BaseTool instances")
    try:
        originals: list[BaseTool] = list(tools)
    except TypeError:
        raise ValueError("tools must be a collection of LangChain BaseTool instances") from None
    available: set[str] = set()
    for tool in originals:
        if not isinstance(tool, BaseTool):
            raise ValueError("tools must contain only LangChain BaseTool instances")
        if isinstance(tool, _AuthProxyStructuredTool):
            tool_id = tool._binding.tool_id
            if tool_id in available:
                raise ValueError(f"duplicate AuthProxy Tool ID: {tool_id}")
            available.add(tool_id)

    if tool_ids is None:
        selected = available
    else:
        if isinstance(tool_ids, (str, bytes)):
            raise ValueError("tool_ids must be an iterable of Tool IDs")
        try:
            ids = iter(tool_ids)
        except TypeError:
            raise ValueError("tool_ids must be an iterable of Tool IDs") from None
        selected = set()
        for tool_id in ids:
            if not isinstance(tool_id, str) or tool_id not in available:
                raise ValueError("tool_ids must identify AuthProxy wrappers in the collection")
            selected.add(tool_id)

    # Detect collisions in the tools that will retain their names before
    # any network request. Selected tools may be renamed by the server.
    names: set[str] = set()
    for tool in originals:
        if isinstance(tool, _AuthProxyStructuredTool) and tool._binding.tool_id in selected:
            continue
        if tool.name in names:
            raise ValueError(f"duplicate function name in refreshed tools: {tool.name}")
        names.add(tool.name)

    refreshed: list[BaseTool] = []
    for tool in originals:
        if isinstance(tool, _AuthProxyStructuredTool) and tool._binding.tool_id in selected:
            binding = tool._binding
            descriptor = await binding.client.describe(binding.tool_id, schema="full")
            if descriptor["connection"]["id"] != binding.connection_id:
                raise ProtocolError("Tool refresh returned a different connection")
            replacement = _wrap_tool(
                binding.client,
                descriptor,
                supported_image_types=binding.supported_image_types,
                image_converter=binding.image_converter,
            )
            _copy_host_options(tool, replacement)
            # A renamed Tool must not shadow any retained or refreshed tool.
            if replacement.name in names:
                raise ValueError(f"duplicate function name in refreshed tools: {replacement.name}")
            names.add(replacement.name)
            tool = replacement
        refreshed.append(tool)
    # A StructuredTool collection stays homogeneous because all replacements
    # are StructuredTools. Mixed collections retain the BaseTool return type.
    return cast(list[_ToolT], refreshed)
