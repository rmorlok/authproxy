# OpenAPI source acquisition

`Acquire` captures the root document and the additional documents declared for
an OpenAPI import. It returns the document bytes, root retrieval URI, effective
base URI, and reference documents keyed by their declared URIs. Parsing document
versions and resolving references happen after acquisition.

For example, an importer can acquire a private calendar specification and one
public shared schema from these source settings.

```yaml
document:
  url: https://calendar.example.com/openapi.yaml
  fetchConnectionRef:
    apiVersion: authproxy.net/v1alpha1
    kind: Connection
    id: cxn_01example0000001
references:
  fetch:
    - url: https://schemas.example.com/common.json
```

`Acquire` validates the declarations and passes the complete, ordered fetch plan
to `PrepareFetches` before requesting source documents. The core ToolSet
acquisition path checks update permission on the ToolSet and prepares a client
for each declared URL. The calendar request uses the configured connection
client after a proxy permission check on that connection. The shared schema
request uses the instrumented direct HTTP client, attributed to the ToolSet's
namespace and the caller. Each client stops at the first redirect response.

`PrepareFetches` returns a `FetchDocument` function that sends context-bound
GET requests through those clients. Preparation and fetching share the
acquisition deadline. Only explicitly declared URLs enter the plan. Inline root
content and supplied bundle entries use their stored JSON bytes directly.

Provide a per-document byte limit, a total byte limit, a reference count limit,
and a timeout for the acquisition. An invalid declaration or failed fetch
returns an error with no capture. The caller can pass the byte capture to the
importer or private snapshot storage. Document addresses can contain private
queries and belong in the private capture.
