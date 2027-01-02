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

## Look up references in the capture

`NewReferenceResolver` indexes the normalized entry document and the
additional captured documents. Give it a document count limit and JSON
decoding limits. The byte budget covers the entire capture. Depth and value
limits apply to each document.

Suppose the entry document has base URI `https://api.example.com/spec/api.yaml`
and its bundle includes `https://api.example.com/spec/models/calendar.yaml`.
The resolver can follow `models/calendar.yaml#/Calendar` from the entry
document and return the `Calendar` value from that bundle entry.

```go
calendar, err := resolver.Resolve(ctx, "", "models/calendar.yaml#/Calendar")
if err != nil {
    return err
}

// A relative reference inside Calendar starts from calendar.yaml's base.
event, err := resolver.Resolve(ctx, calendar.DocumentURI, "event.yaml#/Event")
```

Each lookup returns detached JSON, the captured document URI, its effective
base URI, and the decoded JSON Pointer. A fragment such as `#/Calendar` stays
in the current document. An empty fragment selects the whole document. A
missing document or pointer returns an error. Even a `file:` URI resolves
only if that document was captured.

The configured base URI supplies the entry document's starting context.
OpenAPI 3.2 documents can declare `$self` to set their effective base. The
resolver recognizes the captured retrieval URIs and these base aliases and
rejects collisions between documents. See the
[OpenAPI base URI rules](https://spec.openapis.org/oas/v3.2.1.html#establishing-the-base-uri).

Lookup stops at the selected value, preserving any references it contains.

## Look up schema references

`IndexSchemas` adds schema-scoped lookup to a `ReferenceResolver`. Supply
the physical locations of the 2020-12-compatible Schema Objects and bundled
schema roots the compiler will use. The index walks schema-valued keywords
such as `properties`, `items`, and `$defs`. Examples, defaults, and extensions
remain data. Supply a limit on the number of schema locations and the bytes
of pointer, identifier, and anchor text used to index them.

When selecting a schema below a root that declares `$id` or `$schema`, include
the declaring schema as a root. The index then records the correct reference
base and inherited dialect. A selection below an unindexed declaration fails
with `ErrUnindexedSchemaScope`. For a standalone bundled schema, use the
document URI with an empty pointer.

`Lookup` and `Resolve` both return the effective source dialect. A standalone
schema or fragment without a dialect uses the entry OpenAPI version's built-in
default. OpenAPI 3.1 and 3.2.0 default to the 3.1 `dialect/base` URI. OpenAPI
3.2.1 defaults to the 3.2 `dialect/2026-02-26` URI. Unsupported declarations
return an error without loading a metaschema.

For example, an entry document retrieved from
`https://api.example.com/spec/api.yaml` has this component.

```yaml
components:
  schemas:
    Calendar:
      $id: models/calendar.json
      $defs:
        Event:
          $anchor: event
          type: object
      properties:
        nextEvent:
          $ref: '#event'
```

Pass `/components/schemas/Calendar` as a schema root. When looking up `#event`
from `/components/schemas/Calendar/properties/nextEvent`, the schema resolver
uses `https://api.example.com/spec/models/calendar.json` as its base. It returns
`/components/schemas/Calendar/$defs/Event` in the original document. References
from other indexed schemas can address the same target with the absolute URI
`https://api.example.com/spec/models/calendar.json#event`.

An anchor belongs to the closest resource that declares `$id`, or to the
containing document when no schema declares it. Duplicate resource IDs and
duplicate anchors within one resource are errors. Both `$anchor` and
`$dynamicAnchor` can be the target of static lookup. The compiler handles
dynamic scope and validation. See the
[JSON Schema resource and anchor rules](https://json-schema.org/draft/2020-12/json-schema-core#section-8.2).

## Prepare a source snapshot

`EncodeSnapshot` packages a normalized capture into a versioned JSON payload
and returns its content digest. The size limit includes the envelope, URIs,
entry document, and reference bundle. The core snapshot adapter encrypts the
payload with the ToolSet's namespace key for storage.

For example, reordering properties or changing indentation in an OpenAPI
document produces the same digest when the normalized capture is identical.
Changing a bundled schema or its URI changes the digest. Import diagnostics
belong to the generation's report, so a new report can accompany the same
source content.

After decryption, `DecodeSnapshot` checks the byte limit and digest, then
restores the source and normalization versions and the captured documents.
It keeps the configured base URI so offline lookup can apply a relative
`$self` once when rebuilding the reference index. The payload, including URI
queries, stays private.

Snapshot storage keeps one encrypted payload and digest per ToolSet
generation. `WriteToolSetRelease` attaches an artifact to a new or existing
draft in the same transaction as its definition changes. A snapshot-only
change advances the draft revision, fencing concurrent refresh and
publication work. An equal digest at the same revision keeps the existing
payload and metadata.

`GetToolSetOpenAPISnapshot` reads the last successful artifact for a live
generation. Compare its `GenerationRevision` with the generation's revision
to see whether it still matches the draft definition. Published generations
keep their artifacts when a new draft is created. Namespace key rotation can
update the ciphertext without changing the digest or generation revision.

`WriteToolSetRelease` also accepts a refresh outcome with redacted import
diagnostics. It can record a failure before the draft has a snapshot, and
it can clear a previous report while attaching a successful snapshot. A
definition edit clears the report for the previous definition.

An outcome checks both the draft revision and the refresh revision observed
before preparation. Even a refresh with identical content and diagnostics
advances the private refresh revision. A changed report also updates the
generation timestamp and records a ToolSet state change. A diagnostic write
leaves the last successful snapshot and its revision intact.

## Refresh an editable draft

Create or edit an OpenAPI ToolSet draft, then send a bodyless
`POST /api/v1/toolsets/{id}/_refreshSource`. The action refreshes the existing
draft, or clones the newest live definition when there is no draft. It returns
the draft as a ToolSet resource. The caller needs `toolsets:update` and
`connections:proxy` for any connection explicitly used in the fetch plan.

Refresh has a 30-second deadline, with up to 20 seconds for source fetches.
It captures up to 32 reference documents, limits any document to 4 MiB, and
limits the total capture to 16 MiB. It checks the captured document identities
offline before encrypting and attaching the snapshot. A failed refresh leaves
the last successful snapshot available. Publication requires a compiled
operation snapshot.

Refresh returns `400` for an invalid source or a document that exceeds a
limit, `502` for a failed upstream fetch, and `504` when refresh times out.
A missing or inaccessible fetch connection returns the same `404`. If the
caller can proxy through the connection but it needs setup or reconnection,
refresh returns `409`.
