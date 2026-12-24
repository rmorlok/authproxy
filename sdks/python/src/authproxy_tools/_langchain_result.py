"""Translate public AuthProxy outcomes to model-visible tool content."""

import json
from typing import Any

from .errors import APIError, AuthProxyError, CredentialError, ProtocolError, TransportError

_API_ERROR_CODES = {
    400: "invalid_request",
    401: "authentication_failed",
    403: "permission_denied",
    404: "tool_not_found",
    409: "TOOL_REVISION_CHANGED",
    413: "request_too_large",
}


def _text_block(text: str) -> dict[str, Any]:
    """Build a model-visible text block in LangChain's content format."""
    return {"type": "text", "text": text}


def _fallback(description: str) -> dict[str, Any]:
    """Refer to unsupported content without putting its raw bytes in the prompt."""
    return _text_block(
        f"[{description}. Original content retained in ToolResult artifact.]"
    )


def _render_block(block: Any) -> dict[str, Any]:
    """Translate a public content block without dereferencing any resource URI."""
    if not isinstance(block, dict):
        return _fallback("Malformed content block")
    kind = block.get("type")
    if kind == "text":
        if isinstance(block.get("text"), str):
            return _text_block(block["text"])
        return _fallback("Malformed text content")
    if kind == "image":
        mime_type = block.get("mimeType")
        if (
            isinstance(block.get("data"), str)
            and isinstance(mime_type, str)
            and mime_type.lower().startswith("image/")
        ):
            return {"type": "image", "base64": block["data"], "mime_type": mime_type}
        return _fallback("Unsupported image content")
    if kind == "audio":
        # The pinned ToolNode does not accept audio content blocks. Keep audio
        # out of text model context and let the host access it via the artifact.
        return _fallback("Audio content")
    if kind == "resource_link":
        if (
            isinstance(block.get("name"), str)
            and isinstance(block.get("uri"), str)
            and block["uri"]
        ):
            return _text_block(f"[Resource link: {block['name']} ({block['uri']})]")
        return _fallback("Malformed resource link")
    if kind == "resource":
        resource = block.get("resource")
        if (
            isinstance(resource, dict)
            and isinstance(resource.get("uri"), str)
            and resource["uri"]
        ):
            uri = resource["uri"]
            if isinstance(resource.get("text"), str) and "blob" not in resource:
                return _text_block(f"[Embedded resource: {uri}]\n{resource['text']}")
            if isinstance(resource.get("blob"), str) and "text" not in resource:
                return _fallback(f"Binary resource: {uri}")
        return _fallback("Malformed embedded resource")
    return _fallback("Unsupported content block")


def _canonical_json(value: Any) -> str:
    """Encode JSON values deterministically for rendering and comparison."""
    return json.dumps(
        value, ensure_ascii=False, allow_nan=False, sort_keys=True, separators=(",", ":")
    )


def _text_conveys_value(text: str, value: Any, encoded: str) -> bool:
    """Recognize equivalent text without Python's bool/int equality coercion."""
    if isinstance(value, str) and text == value:
        return True
    try:
        return _canonical_json(json.loads(text)) == encoded
    except (ValueError, TypeError, RecursionError, OverflowError):
        # Ordinary prose, unsupported numbers, and overly deep JSON text can
        # coexist with structured content. Render the structured value as well.
        return False


def diagnostic_content(diagnostic: dict[str, Any]) -> list[dict[str, Any]]:
    """Make the safe public error code, message, and execution state visible."""
    return [
        _text_block(
            f"{diagnostic['code']}: {diagnostic['message']}\n"
            f"Execution state: {diagnostic['executionState']}"
        )
    ]


def result_content(result: dict[str, Any]) -> list[dict[str, Any]]:
    """Render ordered result blocks and JSON content, retaining no hidden state.

    The caller keeps the full result as the ToolMessage artifact, including all
    original content blocks, provider extensions, and execution evidence.
    """
    blocks = [_render_block(block) for block in result["content"]]
    if "structuredContent" in result:
        value = result["structuredContent"]
        try:
            encoded = _canonical_json(value)
        except (ValueError, TypeError, RecursionError, OverflowError):
            blocks.append(_fallback("Structured JSON content could not be rendered"))
        else:
            if not any(
                block["type"] == "text"
                and _text_conveys_value(block["text"], value, encoded)
                for block in blocks
            ):
                blocks.append(_text_block(encoded))
    if result["isError"]:
        # The server has already redacted and validated the public error.
        # Lead with its outcome so partial content cannot imply success.
        return diagnostic_content(result["error"]) + blocks
    return blocks or [_text_block("Tool completed with no content.")]


def failure_diagnostic(error: AuthProxyError | ValueError) -> dict[str, Any]:
    """Produce a safe diagnostic when the client did not receive a ToolResult."""
    code = "invocation_failed"
    message = "AuthProxy Tool invocation failed."
    may_have_executed = False
    if isinstance(error, AuthProxyError):
        may_have_executed = error.may_have_executed
    if isinstance(error, APIError):
        code = _API_ERROR_CODES.get(error.status_code, code)
        message = f"AuthProxy API returned HTTP {error.status_code}."
        if error.status_code == 409:
            message = (
                "Tool revision changed. Refresh the Tool descriptor before trying again."
            )
    elif isinstance(error, CredentialError):
        code = "authentication_failed"
        message = "Could not obtain an AuthProxy bearer token."
    elif isinstance(error, TransportError):
        message = "Could not transfer the AuthProxy invocation request or response."
    elif isinstance(error, ProtocolError):
        message = "AuthProxy returned an unusable or mismatched invocation response."
    elif isinstance(error, ValueError):
        code = "local_error"
        message = "Invalid Tool invocation arguments."

    diagnostic = {
        "code": code,
        "message": message,
        "mayHaveExecuted": may_have_executed,
        "executionState": "mayHaveExecuted" if may_have_executed else "notStarted",
    }
    if isinstance(error, APIError):
        diagnostic["httpStatus"] = error.status_code
    return diagnostic
