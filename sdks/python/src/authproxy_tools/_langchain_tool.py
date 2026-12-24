"""Shared execution and message correlation for native and discovery Tools."""

from typing import Any

from langchain_core.messages import ToolMessage
from langchain_core.tools import StructuredTool, ToolException

from ._langchain_result import (
    ImageConverter,
    diagnostic_content,
    failure_diagnostic,
    result_content,
)
from .client import AuthProxyClient
from .errors import AuthProxyError, ProtocolError


class RawArgumentsStructuredTool(StructuredTool):
    """Preserve the model's JSON arguments separately from framework metadata."""

    def _to_args_and_kwargs(
        self, tool_input: str | dict[str, Any], tool_call_id: str | None
    ) -> tuple[tuple[Any, ...], dict[str, Any]]:
        """Pass authored arguments and the framework call ID as separate values.

        StructuredTool normally expands the JSON object into kwargs, where
        names such as config and run_manager collide with framework arguments.
        Preserve the original object for validation by its consumer.
        """
        if not isinstance(tool_input, dict):
            raise ToolException("Tool arguments must be a JSON object")
        return (tool_input.copy(), tool_call_id), {}


def tool_message(
    name: str,
    tool_call_id: str | None,
    content: Any,
    artifact: dict[str, Any],
    *,
    is_error: bool = False,
) -> tuple[Any, dict[str, Any]]:
    """Keep the full artifact and actual call status in the framework outcome.

    Direct dict invocation returns content without an artifact. For a model's
    tool call, returning a ToolMessage as the content bypasses LangChain's
    default success formatting and preserves the call ID, including in
    tool-end callbacks.
    """
    if tool_call_id is None:
        return content, artifact
    return ToolMessage(
        content=content,
        artifact=artifact,
        tool_call_id=tool_call_id,
        name=name,
        status="error" if is_error else "success",
    ), artifact


def tool_failure(
    name: str,
    tool_call_id: str | None,
    error: AuthProxyError | ValueError,
    *,
    invocation: bool = True,
) -> tuple[Any, dict[str, Any]]:
    """Raise SDK failures for direct callers or return a safe model diagnostic."""
    if tool_call_id is None:
        raise error
    diagnostic = failure_diagnostic(error, invocation=invocation)
    return tool_message(
        name, tool_call_id, diagnostic_content(diagnostic), diagnostic, is_error=True
    )


async def invoke_tool(
    client: AuthProxyClient,
    tool_id: str,
    arguments: dict[str, Any],
    *,
    expected_revision: int,
    name: str,
    tool_call_id: str | None,
    supported_image_types: frozenset[str],
    image_converter: ImageConverter | None,
    connection_id: str | None = None,
) -> tuple[Any, dict[str, Any]]:
    """Invoke exactly one revision and render the result with execution evidence.

    A native wrapper supplies its captured connection ID. A generic invocation
    uses the Tool's server-bound connection for its supplied ID and revision.
    """
    try:
        result = await client.invoke(
            tool_id, arguments, expected_revision=expected_revision
        )
        if (
            connection_id is not None
            and result["metadata"]["connectionId"] != connection_id
        ):
            raise ProtocolError(
                "Tool invocation returned a different connection",
                may_have_executed=True,
            )
    except (AuthProxyError, ValueError) as error:
        return tool_failure(name, tool_call_id, error)

    content = await result_content(
        result,
        supported_image_types=supported_image_types,
        image_converter=image_converter,
    )
    # Direct callers receive formed errors as exceptions because LangChain
    # would otherwise return only the content, losing the error status.
    if tool_call_id is None and result["isError"]:
        raise ToolException(diagnostic_content(result["error"])[0]["text"])

    return tool_message(
        name, tool_call_id, content, result, is_error=result["isError"]
    )
