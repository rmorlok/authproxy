"""Translate public AuthProxy outcomes to model-visible tool content."""

import base64
from collections.abc import Awaitable, Callable, Iterable
from inspect import isawaitable
import json
import re
from typing import Any

from .errors import APIError, AuthProxyError, CredentialError, ProtocolError, TransportError

DEFAULT_SUPPORTED_IMAGE_TYPES = frozenset(
    {"image/jpeg", "image/png", "image/gif", "image/webp"}
)
ImageConversionResult = tuple[str, bytes] | None
# A host converter receives a source MIME type, decoded bytes and accepted
# target types. Returning None declines conversion for that image.
ImageConverter = Callable[
    [str, bytes, frozenset[str]],
    ImageConversionResult | Awaitable[ImageConversionResult],
]

# A concrete MIME type has two tokens. Wildcards are valid in media ranges,
# but cannot identify an image format for rendering.
_MEDIA_TYPE = re.compile(r"[a-z0-9!#$%&'+.^_`|~-]+/[a-z0-9!#$%&'+.^_`|~-]+")

_API_ERROR_CODES = {
    400: "invalid_request",
    401: "authentication_failed",
    403: "permission_denied",
    404: "tool_not_found",
    409: "TOOL_REVISION_CHANGED",
    413: "request_too_large",
}


def _normalize_media_type(value: object) -> str | None:
    """Return the concrete MIME type without parameters, if valid."""
    if not isinstance(value, str):
        return None
    media_type = value.partition(";")[0].strip().lower()
    return media_type if _MEDIA_TYPE.fullmatch(media_type) else None


def normalize_supported_image_types(types: Iterable[str] | None) -> frozenset[str]:
    """Capture the loader's normalized supported image types or its defaults."""
    if types is None:
        return DEFAULT_SUPPORTED_IMAGE_TYPES
    if isinstance(types, (str, bytes)):
        raise ValueError("supported_image_types must be an iterable of image media types")
    try:
        values = iter(types)
    except TypeError:
        raise ValueError("supported_image_types must be an iterable of image media types") from None

    supported = set()
    for value in values:
        media_type = _normalize_media_type(value)
        if media_type is None or not media_type.startswith("image/"):
            raise ValueError("supported_image_types must contain concrete image media types")
        supported.add(media_type)
    return frozenset(supported)


def _text_block(text: str) -> dict[str, Any]:
    """Build a model-visible text block in LangChain's content format."""
    return {"type": "text", "text": text}


def _fallback(description: str) -> dict[str, Any]:
    """Refer to unsupported content without putting its raw bytes in the prompt."""
    return _text_block(
        f"[{description}. Original content retained in ToolResult artifact.]"
    )


async def _render_image(
    block: dict[str, Any],
    supported_image_types: frozenset[str],
    image_converter: ImageConverter | None,
) -> dict[str, Any]:
    """Render a supported image or attempt the loader's conversion hook."""
    media_type = _normalize_media_type(block.get("mimeType"))
    data = block.get("data")
    if media_type is None or not isinstance(data, str) or not data.strip("\r\n"):
        return _fallback("Unsupported image content")
    if media_type in supported_image_types:
        return {"type": "image", "base64": data, "mime_type": media_type}
    if image_converter is not None and supported_image_types:
        try:
            # The server accepts padded base64 with CR/LF line breaks.
            original = base64.b64decode(
                data.replace("\r", "").replace("\n", ""), validate=True
            )
            if not original:
                return _fallback("Unsupported image content")
            converted = image_converter(media_type, original, supported_image_types)
            if isawaitable(converted):
                converted = await converted
        except Exception:
            # A local conversion failure must not discard an executed Tool's
            # result. Cancellation still propagates through this await.
            return _fallback("Unsupported image content")

        if isinstance(converted, tuple) and len(converted) == 2:
            output_type = _normalize_media_type(converted[0])
            output_data = converted[1]
            if (
                output_type in supported_image_types
                and isinstance(output_data, bytes)
                and output_data
            ):
                return {
                    "type": "image",
                    "base64": base64.b64encode(output_data).decode("ascii"),
                    "mime_type": output_type,
                }
    return _fallback("Unsupported image content")


async def _render_block(
    block: Any,
    supported_image_types: frozenset[str],
    image_converter: ImageConverter | None,
) -> dict[str, Any]:
    """Translate a public content block without dereferencing any resource URI."""
    if not isinstance(block, dict):
        return _fallback("Malformed content block")
    kind = block.get("type")
    if kind == "text":
        if isinstance(block.get("text"), str):
            return _text_block(block["text"])
        return _fallback("Malformed text content")
    if kind == "image":
        return await _render_image(block, supported_image_types, image_converter)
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


async def result_content(
    result: dict[str, Any],
    *,
    supported_image_types: frozenset[str] = DEFAULT_SUPPORTED_IMAGE_TYPES,
    image_converter: ImageConverter | None = None,
) -> list[dict[str, Any]]:
    """Render ordered result blocks and JSON content, retaining no hidden state.

    The caller keeps the full result as the ToolMessage artifact, including all
    original content blocks, provider extensions, and execution evidence.
    """
    blocks = [
        await _render_block(block, supported_image_types, image_converter)
        for block in result["content"]
    ]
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


def failure_diagnostic(
    error: AuthProxyError | ValueError, *, invocation: bool = True
) -> dict[str, Any]:
    """Produce a safe diagnostic for a failed discovery or invocation request.

    Invocation may have reached an upstream system. Discovery is read-only,
    so its diagnostics always indicate that Tool execution has not started.
    """
    operation = "invocation" if invocation else "discovery"
    code = f"{operation}_failed"
    message = f"AuthProxy Tool {operation} failed."
    may_have_executed = (
        invocation and isinstance(error, AuthProxyError) and error.may_have_executed
    )
    if isinstance(error, APIError):
        code = _API_ERROR_CODES.get(error.status_code, code)
        message = f"AuthProxy API returned HTTP {error.status_code}."
        if error.status_code == 409:
            if invocation:
                message = (
                    "Tool revision changed. Refresh the Tool descriptor before trying again."
                )
            else:
                code = "discovery_conflict"
                message = "AuthProxy Tool discovery returned a conflict."
    elif isinstance(error, CredentialError):
        code = "authentication_failed"
        message = "Could not obtain an AuthProxy bearer token."
    elif isinstance(error, TransportError):
        message = f"Could not transfer the AuthProxy {operation} request or response."
    elif isinstance(error, ProtocolError):
        message = f"AuthProxy returned an unusable or mismatched {operation} response."
    elif isinstance(error, ValueError):
        code = "local_error"
        message = f"Invalid Tool {operation} arguments."

    diagnostic = {
        "code": code,
        "message": message,
        "mayHaveExecuted": may_have_executed,
        "executionState": "mayHaveExecuted" if may_have_executed else "notStarted",
    }
    if isinstance(error, APIError):
        diagnostic["httpStatus"] = error.status_code
    return diagnostic
