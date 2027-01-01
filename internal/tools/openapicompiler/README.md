# OpenAPI operation compiler

## Operation discovery

`DiscoverOperations` reads the `paths` object from a normalized capture. It
returns the operations sorted by path and exact HTTP method. Each entry keeps
the authored `operationId` when present. IDs must be unique across the discovered
operations so filters can identify them unambiguously.

Swagger 2.0 supports seven fixed method fields. OpenAPI 3.0 and 3.1 add `TRACE`,
and 3.2 also supports `QUERY` and case-sensitive `additionalOperations`. For
example, this path discovers both `GET /items/{id}` and `COPY /items/{id}`.

```yaml
openapi: 3.2.1
info:
  title: Items API
  version: '1'
paths:
  /items/{id}:
    parameters:
      - name: id
        in: path
        required: true
        schema:
          type: string
    get:
      operationId: getItem
      responses:
        '200':
          description: Item loaded
    additionalOperations:
      COPY:
        operationId: copyItem
        responses:
          '201':
            description: Item copied
```

Both operations retain their Path Item so the compiler can read the inherited
parameters. If a Path Item uses `$ref`, discovery follows the chain inside the
capture and keeps the original route and the physical locations of the resolved
Path Item and its operations. For example, a reference from `/items/{id}` to a
component keeps `/items/{id}` as the route and uses the component's document
and base URI for relative references. A referenced Path Item can carry extension
siblings. Other sibling fields return an error because they would require
combining details from multiple source locations.

Discovery rejects cycles and applies the capture's depth and byte limits to
Path Item traversal. Copied source pointers, resolved base URIs, and operation
JSON also count toward the shared byte allowance. Error messages use fixed
field names and path entry ordinals so raw paths, operation IDs, reference URIs,
and document content stay private.

[Swagger 2.0 Path Item](https://spec.openapis.org/oas/v2.0.html#path-item-object)
· [OpenAPI 3.2.1 Path Item](https://spec.openapis.org/oas/v3.2.1.html#path-item-object)

## Operation selection and source keys

`SelectOperations` reads the discovered inventory in order. The ToolSet's
`includeOperationIds` and `excludeOperationIds` match exact authored IDs. Either
list returns an error if it names an ID missing from the inventory. Omit the
include list to include operations without an ID. When both lists name an ID,
the exclusion wins.

An operation's source key comes from its matching `sourceKeyOverrides` entry,
then its `operationId`, then its exact method and route separated by a space.
For example, an unnamed `GET` operation on `/items/{id}` gets the key
`GET /items/{id}`. The compiler limits the total bytes it allocates for these
fallback keys.

If the provider renames `getItem` to `getItemV2`, use the new ID in the filter
and pin the source key to `getItem` using the operation's method and path.

```yaml
# Under source.openapi, alongside document
operations:
  includeOperationIds: [getItemV2]
sourceKeyOverrides:
  - method: GET
    path: /items/{id}
    sourceKey: getItem
```

Every override must match a discovered operation. Final source keys must be
unique across the inventory, including operations excluded by the filter.
The selected operations and their source keys feed typed request compilation.

## Swagger 2.0 and OpenAPI 3.0 schemas

`NormalizeLegacySchema` translates a Schema Object to the keyword forms used
by JSON Schema 2020-12. It takes the version of the document that contains
the schema and preserves exact JSON numbers. For example, this OpenAPI 3.0
schema accepts `null` or an integer greater than `0`.

```yaml
type: integer
nullable: true
minimum: 0
exclusiveMinimum: true
```

The converted schema expresses the same rules.

```yaml
type: [integer, 'null']
exclusiveMinimum: 0
```

`nullable` adds `null` only to a type declared in the same Schema Object.
Other constraints still apply. For example, `enum: [1, 2]` would exclude
`null` in either schema above. Swagger extension fields such as `x-nullable`
remain metadata. Conversion recurses into schema positions such as `properties`
and `items`, with values in `default`, `example`, and extensions kept as data.
Swagger tuple schemas use an array of schemas under `items`. Conversion moves
that array to `prefixItems`, preserving validation by position.
Converted Swagger `integer` types follow the native 2020-12 definition, which
accepts whole numbers such as `1.0` and `1e0`.

Legacy `$ref` objects keep the original reference string and discard ignored
sibling fields. Resolve references against the original capture before
compiling a validator. For example, a pointer to a Swagger tuple position uses
`items/0` in the capture. Format, discriminator, `readOnly`, and `writeOnly`
annotations remain available for request and response compilation.
Swagger file schemas need media type handling and return an unsupported-schema
error from this conversion.

[Swagger 2.0 Schema Object](https://spec.openapis.org/oas/v2.0.html#schema-object)
· [OpenAPI 3.0 Schema Object](https://spec.openapis.org/oas/v3.0.4.html#schema-object)
· [Draft 4 integer definition](https://json-schema.org/draft-04/draft-zyp-json-schema-04#rfc.section.3.5)
