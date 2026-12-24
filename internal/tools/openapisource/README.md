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

The caller supplies a `FetchDocument` function that sends a context-bound GET
with redirects disabled. It resolves and authorizes the calendar connection
for the first request. The second entry has no connection reference, so its
request uses no connection credentials. URLs appearing inside either document
do not create new requests. Inline root content and supplied bundle entries
use their stored JSON bytes directly.

Provide a per-document byte limit, a total byte limit, a reference count limit,
and a timeout for the acquisition. An invalid declaration or failed fetch
returns an error with no capture. The caller can pass the byte capture to the
importer or private snapshot storage. Document addresses can contain private
queries and belong in the private capture.
