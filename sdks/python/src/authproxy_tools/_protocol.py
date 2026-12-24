"""Shared wire-format helpers for the async and synchronous REST clients."""

import json
import math
import unicodedata
from typing import Any
from urllib.parse import quote, urlsplit

from .errors import CredentialError, ProtocolError


_API_VERSION = "authproxy.net/v1alpha1"
_MAX_TOKEN_BYTES = 64 * 1024
_MAX_UINT64 = (1 << 64) - 1
_SCHEMA_DETAILS = ("none", "compact", "full")


def validate_base_url(base_url: str) -> str:
    """Validate a service URL and append the API prefix after any base path."""
    message = (
        "base_url must be an absolute HTTP or HTTPS service URL "
        "without credentials, query, or fragment"
    )
    if (
        not isinstance(base_url, str)
        or any(char.isspace() or unicodedata.category(char) == "Cc" for char in base_url)
        or any(char in base_url for char in "\\?#")
    ):
        raise ValueError(message)
    try:
        parsed = urlsplit(base_url)
        port = parsed.port
        if (
            parsed.scheme not in ("http", "https")
            or not parsed.hostname
            or parsed.username is not None
            or parsed.password is not None
            or parsed.netloc.endswith(":")
            or port == 0
        ):
            raise ValueError(message)
    except ValueError:
        raise ValueError(message) from None
    return base_url.rstrip("/") + "/api/v1/"


def validate_token(raw: object) -> str:
    """Validate a callback's token before sending any request."""
    if not isinstance(raw, str):
        raise CredentialError("token provider must return a bearer token string")
    # Bound the raw token before trimming, including any whitespace from a
    # mounted token file. Only visible ASCII is permitted in the header value.
    if len(raw) > _MAX_TOKEN_BYTES:
        raise CredentialError("bearer token exceeds the 64 KiB token limit")
    try:
        if len(raw.encode("utf-8")) > _MAX_TOKEN_BYTES:
            raise CredentialError("bearer token exceeds the 64 KiB token limit")
    except UnicodeError:
        raise CredentialError("token provider returned an invalid bearer token") from None
    token = raw.strip()
    if not token or any(not (33 <= ord(char) <= 126) for char in token):
        raise CredentialError("token provider returned an invalid bearer token")
    return token


def _validate_schema(schema: str) -> None:
    """Require one of the descriptor detail modes supported by the API."""
    if schema not in _SCHEMA_DETAILS:
        raise ValueError("schema must be none, compact, or full")


def search_params(
    query: str | None,
    *,
    label_selector: str | None,
    tool_set_id: str | None,
    schema: str,
    include_unavailable: bool,
    limit: int,
    order_by: str | None,
    continuation: str | None,
) -> dict[str, str]:
    """Encode one discovery page request, retaining the opaque cursor exactly."""
    _validate_schema(schema)
    if type(limit) is not int or not 1 <= limit <= 100:
        raise ValueError("limit must be an integer between 1 and 100")
    if type(include_unavailable) is not bool:
        raise ValueError("include_unavailable must be a boolean")
    params = {"schema": schema, "limit": str(limit)}
    for name, value in (
        ("query", query),
        ("labelSelector", label_selector),
        ("toolSetId", tool_set_id),
        ("continue", continuation),
        ("orderBy", order_by),
    ):
        if value is not None and not isinstance(value, str):
            raise ValueError(f"{name} must be a string")
        if value is not None and (value != "" or name == "orderBy"):
            params[name] = value
    if include_unavailable:
        params["includeUnavailable"] = "true"
    return params


def _has_id_prefix(value: object, prefix: str) -> bool:
    """Check the resource kind without imposing a particular ID suffix."""
    return isinstance(value, str) and value.startswith(prefix)


def _tool_path_segment(tool_id: str) -> str:
    """Check the resource kind and put the ID into exactly one URL segment."""
    if not _has_id_prefix(tool_id, "tol_") or "/" in tool_id or "\\" in tool_id:
        raise ValueError("a valid Tool ID is required")
    if any(unicodedata.category(char) == "Cc" for char in tool_id):
        raise ValueError("a valid Tool ID is required")
    try:
        return quote(tool_id, safe="")
    except UnicodeError:
        raise ValueError("a valid Tool ID is required") from None


def describe_request(tool_id: str, schema: str) -> tuple[str, dict[str, str]]:
    """Construct the discovery route and query for an individual Tool."""
    _validate_schema(schema)
    return "agent/tools/" + _tool_path_segment(tool_id), {"schema": schema}


def _positive_uint64(value: object) -> bool:
    """Recognize a positive revision integer, excluding Python booleans."""
    return type(value) is int and 1 <= value <= _MAX_UINT64


def _target(tool_id: str) -> dict[str, str]:
    """Create the generation-free reference identifying an invocation target."""
    return {"apiVersion": _API_VERSION, "kind": "Tool", "id": tool_id}


def _validate_json_keys(value: Any) -> None:
    """Reject non-string keys that the JSON encoder could otherwise coerce."""
    if isinstance(value, dict):
        for key, item in value.items():
            if not isinstance(key, str):
                raise ValueError("JSON object keys must be strings")
            _validate_json_keys(item)
    elif isinstance(value, (list, tuple)):
        for item in value:
            _validate_json_keys(item)


def invoke_request(
    tool_id: str, arguments: dict[str, Any], expected_revision: int | None
) -> tuple[str, bytes]:
    """Encode exactly one invocation action before the client sends it."""
    path = "tools/" + _tool_path_segment(tool_id) + "/_invoke"
    if not isinstance(arguments, dict):
        raise ValueError("arguments must be a JSON object")
    if expected_revision is not None and not _positive_uint64(expected_revision):
        raise ValueError("expected_revision must be a positive unsigned 64-bit integer")
    spec: dict[str, Any] = {"arguments": arguments}
    if expected_revision is not None:
        spec["expectedRevision"] = expected_revision
    action = {
        "apiVersion": _API_VERSION,
        "kind": "ToolInvoke",
        "metadata": {"target": _target(tool_id)},
        "spec": spec,
    }
    try:
        _validate_json_keys(arguments)
        body = json.dumps(action, allow_nan=False, ensure_ascii=False).encode("utf-8")
    except (TypeError, ValueError, OverflowError, RecursionError):
        raise ValueError("arguments must be a JSON object with valid JSON values") from None
    return path, body


def _reject_json_constant(_: str) -> Any:
    """Reject the non-JSON numeric constants accepted by Python by default."""
    raise ValueError("invalid JSON constant")


def _finite_float(value: str) -> float:
    """Reject JSON numbers that exceed Python's finite float range."""
    number = float(value)
    if not math.isfinite(number):
        raise ValueError("number exceeds the finite float range")
    return number


def decode_json(data: bytes, *, invocation: bool) -> dict[str, Any]:
    """Decode one UTF-8 JSON object without exposing malformed response data."""
    try:
        document = json.loads(
            data.decode("utf-8"),
            parse_constant=_reject_json_constant,
            parse_float=_finite_float,
        )
    except (UnicodeError, ValueError, RecursionError):
        raise ProtocolError(
            "invalid AuthProxy API JSON response", may_have_executed=invocation
        ) from None
    if not isinstance(document, dict):
        raise ProtocolError(
            "AuthProxy API response must be a JSON object", may_have_executed=invocation
        )
    return document


def _has_type(document: dict[str, Any], kind: str) -> bool:
    """Match the v1alpha1 type metadata of a response or reference."""
    return document.get("apiVersion") == _API_VERSION and document.get("kind") == kind


def _nonblank(value: object) -> bool:
    """Recognize nonempty human-readable text without normalizing it."""
    return isinstance(value, str) and bool(value.strip())


def validate_descriptor(
    doc: dict[str, Any], *, schema: str, tool_id: str | None = None
) -> dict[str, Any]:
    """Check the essential descriptor shape and correlation, retaining its JSON."""
    if (
        not isinstance(doc, dict)
        or not _has_type(doc, "ToolDescriptor")
        or not _has_id_prefix(doc.get("toolId"), "tol_")
        or (tool_id is not None and doc.get("toolId") != tool_id)
        or not _positive_uint64(doc.get("revision"))
        or not _nonblank(doc.get("name"))
        or not _nonblank(doc.get("description"))
        or doc.get("schema") != schema
    ):
        raise ProtocolError("invalid Tool descriptor response")

    connection = doc.get("connection")
    readiness = doc.get("readiness")
    if (
        not isinstance(connection, dict)
        or not _has_id_prefix(connection.get("id"), "cxn_")
        or not _nonblank(connection.get("name"))
        or not isinstance(readiness, dict)
        or readiness.get("state") not in ("ready", "unavailable", "unknown")
    ):
        raise ProtocolError("invalid Tool descriptor connection or readiness")

    if schema == "none":
        if "inputSchema" in doc or "outputSchema" in doc:
            raise ProtocolError("unexpected Tool descriptor schema detail")
    else:
        if not isinstance(doc.get("inputSchema"), dict):
            raise ProtocolError("Tool descriptor is missing its input schema")
        if "outputSchema" in doc and not isinstance(doc["outputSchema"], (dict, bool)):
            raise ProtocolError("invalid Tool descriptor output schema")
    return doc


def validate_page(doc: dict[str, Any], *, schema: str, limit: int) -> dict[str, Any]:
    """Check one complete page, including every descriptor and its continuation."""
    metadata = doc.get("metadata") if isinstance(doc, dict) else None
    items = doc.get("items") if isinstance(doc, dict) else None
    if (
        not isinstance(doc, dict)
        or not _has_type(doc, "ToolDescriptorList")
        or not isinstance(metadata, dict)
        or ("continue" in metadata and not isinstance(metadata["continue"], str))
        or not isinstance(items, list)
        or len(items) > limit
    ):
        raise ProtocolError("invalid Tool discovery page response")
    for item in items:
        validate_descriptor(item, schema=schema)
    return doc


def validate_invocation(
    doc: dict[str, Any], *, tool_id: str, expected_revision: int | None
) -> dict[str, Any]:
    """Check the action response and return its complete, unmodified Tool result."""
    message = "invalid or mismatched Tool invocation response"
    if not isinstance(doc, dict) or not _has_type(doc, "ToolInvoke") or doc.get("spec") != {}:
        raise ProtocolError(message, may_have_executed=True)
    metadata = doc.get("metadata")
    target = metadata.get("target") if isinstance(metadata, dict) else None
    if (
        not isinstance(target, dict)
        or not _has_type(target, "Tool")
        or target.get("id") != tool_id
        or target.get("name", "") != ""
        or target.get("namespace", "") != ""
        or target.get("generation", 0) != 0
    ):
        raise ProtocolError(message, may_have_executed=True)

    status = doc.get("status")
    result = status.get("result") if isinstance(status, dict) else None
    if (
        not isinstance(result, dict)
        or result.get("toolId") != tool_id
        or not _positive_uint64(result.get("revision"))
        or (expected_revision is not None and result.get("revision") != expected_revision)
        or not _has_id_prefix(result.get("invocationId"), "tiv_")
        or type(result.get("isError")) is not bool
        or not isinstance(result.get("content"), list)
    ):
        raise ProtocolError(message, may_have_executed=True)

    result_metadata = result.get("metadata")
    if not isinstance(result_metadata, dict) or not _has_id_prefix(
        result_metadata.get("connectionId"), "cxn_"
    ):
        raise ProtocolError(message, may_have_executed=True)
    for block in result["content"]:
        if not isinstance(block, dict) or not _nonblank(block.get("type")):
            raise ProtocolError(message, may_have_executed=True)

    # A formed Tool error remains a result. Validate its execution evidence so
    # callers can distinguish it from transport failures and revision conflicts.
    error = result.get("error")
    if result["isError"]:
        if (
            not isinstance(error, dict)
            or not _nonblank(error.get("code"))
            or not _nonblank(error.get("message"))
            or type(error.get("retryable")) is not bool
            or error.get("executionState") not in ("notStarted", "mayHaveExecuted", "completed")
        ):
            raise ProtocolError(message, may_have_executed=True)
    elif error is not None:
        raise ProtocolError(message, may_have_executed=True)
    return result
