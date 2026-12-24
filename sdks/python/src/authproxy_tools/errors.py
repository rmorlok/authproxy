"""Safe public errors for requests that do not produce a usable API response."""


class AuthProxyError(Exception):
    """An SDK request failure, with conservative invocation send evidence."""

    def __init__(self, message: str, *, may_have_executed: bool = False) -> None:
        super().__init__(message)
        self.may_have_executed = may_have_executed


class APIError(AuthProxyError):
    """An unsuccessful HTTP status without the potentially sensitive body."""

    def __init__(self, status_code: int, *, may_have_executed: bool = False) -> None:
        super().__init__(
            f"AuthProxy API returned HTTP {status_code}",
            may_have_executed=may_have_executed,
        )
        self.status_code = status_code


class TransportError(AuthProxyError):
    """The request or response could not be transferred."""


class ProtocolError(AuthProxyError):
    """The server returned an unusable or mismatched response."""


class CredentialError(AuthProxyError):
    """The host did not supply a usable bearer token for the request."""
