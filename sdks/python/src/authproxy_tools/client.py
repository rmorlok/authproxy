"""Instance-scoped clients for AuthProxy's Tool discovery and invocation API."""

from collections.abc import Awaitable, Callable
from inspect import isawaitable, iscoroutine
from types import TracebackType
from typing import Any, Self

import httpx

from ._protocol import (
    decode_json,
    describe_request,
    invoke_request,
    search_params,
    validate_base_url,
    validate_descriptor,
    validate_invocation,
    validate_page,
    validate_token,
)
from .errors import APIError, CredentialError, ProtocolError, TransportError

_MAX_RESPONSE_BYTES = 16 * 1024 * 1024
_PRE_ADMISSION_STATUSES = (400, 401, 403, 404, 409, 413)


def _validate_timeout(timeout: float) -> float:
    """Require a finite, positive HTTP request timeout in seconds."""
    if isinstance(timeout, bool) or not isinstance(timeout, (int, float)):
        raise ValueError("timeout must be a finite positive number of seconds")
    try:
        seconds = float(timeout)
    except OverflowError:
        raise ValueError("timeout must be a finite positive number of seconds") from None
    if not 0 < seconds < float("inf"):
        raise ValueError("timeout must be a finite positive number of seconds")
    return seconds


def _make_request(
    base_url: str,
    method: str,
    path: str,
    token: str,
    params: dict[str, str] | None,
    body: bytes | None,
) -> httpx.Request:
    """Build one authenticated request without applying client cookie state."""
    headers = {
        "Accept": "application/json",
        "Accept-Encoding": "identity",
        "Authorization": f"Bearer {token}",
    }
    if body is not None:
        headers["Content-Type"] = "application/json"
    try:
        return httpx.Request(
            method, base_url + path, params=params, headers=headers, content=body
        )
    except (httpx.InvalidURL, ValueError, TypeError):
        raise ValueError("cannot construct AuthProxy API request") from None


def _check_status(response: httpx.Response, invocation: bool) -> None:
    """Keep HTTP error responses opaque and distinguish pre-admission refusals."""
    if not response.is_success:
        raise APIError(
            response.status_code,
            may_have_executed=(
                invocation and response.status_code not in _PRE_ADMISSION_STATUSES
            ),
        )


def _append_chunk(buffer: bytearray, chunk: bytes, invocation: bool) -> None:
    """Bound the received JSON before accumulating additional response bytes."""
    if len(chunk) > _MAX_RESPONSE_BYTES - len(buffer):
        raise ProtocolError(
            "AuthProxy API response exceeds 16 MiB limit",
            may_have_executed=invocation,
        )
    buffer.extend(chunk)


class AuthProxyClient:
    """Async Tool client with credentials resolved separately for every request.

    ``base_url`` is the AuthProxy service URL, without the /api/v1 suffix.
    ``token_provider`` returns the current scoped bearer JWT, synchronously or
    asynchronously. It is called only after local request validation.
    The client owns its HTTP connection pool and must be closed when finished.
    """

    def __init__(
        self,
        base_url: str,
        token_provider: Callable[[], str | Awaitable[str]],
        *,
        timeout: float = 90.0,
        transport: httpx.AsyncBaseTransport | None = None,
    ) -> None:
        self._base_url = validate_base_url(base_url)
        if not callable(token_provider):
            raise ValueError("token_provider must be callable")
        self._token_provider = token_provider
        self._http = httpx.AsyncClient(
            timeout=_validate_timeout(timeout),
            follow_redirects=False,
            transport=transport,
        )

    async def __aenter__(self) -> Self:
        """Open the client's async HTTP resources for a context-managed scope."""
        await self._http.__aenter__()
        return self

    async def __aexit__(
        self,
        exc_type: type[BaseException] | None,
        exc: BaseException | None,
        traceback: TracebackType | None,
    ) -> None:
        """Release connections and the transport when leaving the scope."""
        await self._http.__aexit__(exc_type, exc, traceback)

    async def aclose(self) -> None:
        """Release the HTTP connection pool when no context manager is used."""
        await self._http.aclose()

    async def search(
        self,
        query: str | None = None,
        *,
        label_selector: str | None = None,
        tool_set_id: str | None = None,
        schema: str = "compact",
        include_unavailable: bool = False,
        limit: int = 5,
        order_by: str | None = None,
        continuation: str | None = None,
    ) -> dict[str, Any]:
        """Return one authorized Tool page, including its opaque continuation."""
        params = search_params(
            query,
            label_selector=label_selector,
            tool_set_id=tool_set_id,
            schema=schema,
            include_unavailable=include_unavailable,
            limit=limit,
            order_by=order_by,
            continuation=continuation,
        )
        document = await self._request("GET", "agent/tools", params=params)
        return validate_page(document, schema=schema, limit=limit)

    async def describe(
        self, tool_id: str, *, schema: str = "full"
    ) -> dict[str, Any]:
        """Return the authorized descriptor for an exact Tool ID."""
        path, params = describe_request(tool_id, schema)
        document = await self._request("GET", path, params=params)
        return validate_descriptor(document, schema=schema, tool_id=tool_id)

    async def invoke(
        self,
        tool_id: str,
        arguments: dict[str, Any],
        *,
        expected_revision: int | None = None,
    ) -> dict[str, Any]:
        """Invoke a Tool once and return its unwrapped rich result.

        The optional revision is checked by AuthProxy before execution. A
        formed result with isError=true is returned to the caller as a result.
        Transport or response failures can occur after upstream side effects.
        """
        path, body = invoke_request(tool_id, arguments, expected_revision)
        document = await self._request("POST", path, body=body, invocation=True)
        return validate_invocation(
            document, tool_id=tool_id, expected_revision=expected_revision
        )

    async def _request(
        self,
        method: str,
        path: str,
        *,
        params: dict[str, str] | None = None,
        body: bytes | None = None,
        invocation: bool = False,
    ) -> dict[str, Any]:
        """Load current credentials and perform one bounded, nonredirected request."""
        if self._http.is_closed:
            raise RuntimeError("AuthProxy client is closed")
        try:
            token = self._token_provider()
            if isawaitable(token):
                token = await token
        except Exception:
            raise CredentialError("AuthProxy token provider failed") from None
        request = _make_request(
            self._base_url, method, path, validate_token(token), params, body
        )

        buffer = bytearray()
        try:
            response = await self._http.send(request, stream=True)
            try:
                _check_status(response, invocation)
                async for chunk in response.aiter_bytes(chunk_size=64 * 1024):
                    _append_chunk(buffer, chunk, invocation)
            finally:
                await response.aclose()
        except httpx.TimeoutException:
            raise TransportError(
                "AuthProxy API request timed out", may_have_executed=invocation
            ) from None
        except httpx.HTTPError:
            raise TransportError(
                "AuthProxy API request failed", may_have_executed=invocation
            ) from None

        return decode_json(bytes(buffer), invocation=invocation)


class SyncAuthProxyClient:
    """Blocking Tool client with the same REST contract as AuthProxyClient.

    The synchronous token provider supplies a fresh bearer JWT on each request.
    Use a context manager or close the client to release its connections.
    """

    def __init__(
        self,
        base_url: str,
        token_provider: Callable[[], str],
        *,
        timeout: float = 90.0,
        transport: httpx.BaseTransport | None = None,
    ) -> None:
        self._base_url = validate_base_url(base_url)
        if not callable(token_provider):
            raise ValueError("token_provider must be callable")
        self._token_provider = token_provider
        self._http = httpx.Client(
            timeout=_validate_timeout(timeout),
            follow_redirects=False,
            transport=transport,
        )

    def __enter__(self) -> Self:
        """Open the client's HTTP resources for a context-managed scope."""
        self._http.__enter__()
        return self

    def __exit__(
        self,
        exc_type: type[BaseException] | None,
        exc: BaseException | None,
        traceback: TracebackType | None,
    ) -> None:
        """Release connections and the transport when leaving the scope."""
        self._http.__exit__(exc_type, exc, traceback)

    def close(self) -> None:
        """Release the HTTP connection pool when no context manager is used."""
        self._http.close()

    def search(
        self,
        query: str | None = None,
        *,
        label_selector: str | None = None,
        tool_set_id: str | None = None,
        schema: str = "compact",
        include_unavailable: bool = False,
        limit: int = 5,
        order_by: str | None = None,
        continuation: str | None = None,
    ) -> dict[str, Any]:
        """Return one authorized Tool page, including its opaque continuation."""
        params = search_params(
            query,
            label_selector=label_selector,
            tool_set_id=tool_set_id,
            schema=schema,
            include_unavailable=include_unavailable,
            limit=limit,
            order_by=order_by,
            continuation=continuation,
        )
        document = self._request("GET", "agent/tools", params=params)
        return validate_page(document, schema=schema, limit=limit)

    def describe(self, tool_id: str, *, schema: str = "full") -> dict[str, Any]:
        """Return the authorized descriptor for an exact Tool ID."""
        path, params = describe_request(tool_id, schema)
        document = self._request("GET", path, params=params)
        return validate_descriptor(document, schema=schema, tool_id=tool_id)

    def invoke(
        self,
        tool_id: str,
        arguments: dict[str, Any],
        *,
        expected_revision: int | None = None,
    ) -> dict[str, Any]:
        """Invoke one Tool with an optional revision check, returning its rich result."""
        path, body = invoke_request(tool_id, arguments, expected_revision)
        document = self._request("POST", path, body=body, invocation=True)
        return validate_invocation(
            document, tool_id=tool_id, expected_revision=expected_revision
        )

    def _request(
        self,
        method: str,
        path: str,
        *,
        params: dict[str, str] | None = None,
        body: bytes | None = None,
        invocation: bool = False,
    ) -> dict[str, Any]:
        """Load current credentials and perform one bounded, nonredirected request."""
        if self._http.is_closed:
            raise RuntimeError("AuthProxy client is closed")
        try:
            token = self._token_provider()
        except Exception:
            raise CredentialError("AuthProxy token provider failed") from None
        # An async callback mistakenly passed to the blocking client must not
        # leave a coroutine to be awaited or logged by the runtime.
        if iscoroutine(token):
            token.close()
        request = _make_request(
            self._base_url, method, path, validate_token(token), params, body
        )

        buffer = bytearray()
        try:
            response = self._http.send(request, stream=True)
            try:
                _check_status(response, invocation)
                for chunk in response.iter_bytes(chunk_size=64 * 1024):
                    _append_chunk(buffer, chunk, invocation)
            finally:
                response.close()
        except httpx.TimeoutException:
            raise TransportError(
                "AuthProxy API request timed out", may_have_executed=invocation
            ) from None
        except httpx.HTTPError:
            raise TransportError(
                "AuthProxy API request failed", may_have_executed=invocation
            ) from None

        return decode_json(bytes(buffer), invocation=invocation)
