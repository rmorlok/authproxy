# OpenAPI source acquisition and normalization

`Acquire` captures the root document and the additional documents declared for
an OpenAPI import. It returns the document bytes, root retrieval URI, effective
base URI, and reference documents keyed by their declared URIs.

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

## Normalize captured documents

`Normalize` converts each captured JSON or UTF-8 YAML document to deterministic
JSON. It recognizes Swagger `2.0`, OpenAPI `3.0.x`, `3.1.x`, and `3.2.0` through
`3.2.1` from the root version field. The result records both that source version
and `NormalizationVersion`, which identifies the conversion rules.

For example, a captured YAML schema value `maximum: 9007199254740993` becomes
`{"maximum":9007199254740993}` without rounding. A reference document containing
`false` stays a boolean. A root `$ref` of `models.yaml#/Calendar` keeps its exact
value and the base URI needed to resolve it during import.

YAML documents may start with a `%YAML 1.2` directive followed by `---`. Plain
integer values with leading zeros are decimal, so `default: 0644` becomes
`{"default":644}`. To keep the zeros in a string value, write `default: "0644"`
or `default: !!str 0644`. YAML scalar mapping keys keep their original text.

Use aggregate input and normalized output byte limits and per-document depth
and value limits. YAML keys and expanded aliases count toward traversal work,
including the scalar bytes repeated by each alias. Duplicate keys, additional
YAML documents, and recursive aliases fail normalization. The normalized
capture is ready for offline reference resolution and operation compilation.
