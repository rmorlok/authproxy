// Package openapisource captures the documents declared for an OpenAPI import.
package openapisource

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"time"

	"github.com/rmorlok/authproxy/internal/schema/resources/toolsets"
)

// ErrAcquisitionInput identifies an invalid source declaration or a source
// that exceeds the acquisition limits. Its details are safe to show callers.
var ErrAcquisitionInput = errors.New("invalid OpenAPI source")

// ErrFetchTimeout identifies a deadline reached after the source fetch plan
// was prepared. It wraps DeadlineExceeded for refresh callers.
var ErrFetchTimeout = fmt.Errorf("OpenAPI source fetch timed out: %w", context.DeadlineExceeded)

// FetchError describes a failed document fetch without exposing the URL,
// response body, or transport error.
type FetchError string

// Error reports the redacted fetch failure.
func (e FetchError) Error() string { return string(e) }

// Limits bounds a single acquisition. Byte limits count supplied JSON and
// fetched body bytes as delivered by the transport. MaxReferences counts
// additional documents and may be zero. Timeout covers validation and all
// fetches together.
type Limits struct {
	MaxDocumentBytes int64
	MaxTotalBytes    int64
	MaxReferences    int
	Timeout          time.Duration
}

// FetchDocument performs one context-bound GET of an explicitly declared URL.
// The caller provides a transport authorized for this entry's optional
// connection, disables redirects, and does not inherit credentials from another
// entry. Both the request and body reads must honor the context. Acquire
// owns and closes every returned response body.
type FetchDocument func(context.Context, toolsets.OpenAPIReferenceFetch) (*http.Response, error)

// PrepareFetches authorizes and configures transports for all declared fetches
// before any source request is sent. The entries are read-only and ordered with
// the root URL first, when present, followed by the explicit reference URLs.
// Preparation shares the acquisition context and must not dispatch source
// requests. Its errors are returned as supplied and may include internal
// details. Callers must classify them before writing a public response.
type PrepareFetches func(context.Context, []toolsets.OpenAPIReferenceFetch) (FetchDocument, error)

// Acquired contains detached source bytes and their authored document identities.
// Addresses can contain private query parameters. Keep this data in the private
// source snapshot rather than projecting it into public diagnostics.
type Acquired struct {
	// Document holds the root content, which can still need YAML conversion.
	Document []byte
	// DocumentURI is the root retrieval URI, empty for an inline document.
	DocumentURI string
	// BaseURI is the configured reference context, defaulting to DocumentURI.
	BaseURI string
	// References holds supplied and fetched documents keyed by their literal URI.
	References map[string][]byte
}

// Acquire captures the root and every explicitly supplied or fetched reference.
// It returns no partial capture on error. It does not interpret OpenAPI fields,
// resolve references, or fetch additional URLs found in the documents. The
// caller must stop mutating the supplied definitions until Acquire returns.
// The complete declaration is validated before prepare is called. If every
// document is supplied inline or in the bundle, prepare can be nil and is skipped.
func Acquire(
	ctx context.Context,
	document *toolsets.OpenAPIDocument,
	references *toolsets.OpenAPIReferenceConfig,
	limits Limits,
	prepare PrepareFetches,
) (*Acquired, error) {
	if limits.MaxDocumentBytes <= 0 ||
		limits.MaxDocumentBytes == math.MaxInt64 ||
		limits.MaxTotalBytes <= 0 ||
		limits.MaxReferences < 0 ||
		limits.Timeout <= 0 {
		return nil, fmt.Errorf("invalid OpenAPI acquisition limits")
	}

	ctx, cancel := context.WithTimeout(ctx, limits.Timeout)
	defer cancel()

	remaining, err := validateInputs(ctx, document, references, limits)
	if err != nil {
		return nil, err
	}

	// Copy supplied content and connection references before handing control
	// to the fetcher. Neither the fetcher's request nor the returned snapshot
	// retains aliases to the authored resource.
	document = document.Clone()
	references = references.Clone()
	result := &Acquired{
		References: make(map[string][]byte),
	}
	var entries []toolsets.OpenAPIReferenceFetch

	if document.Inline != nil {
		result.Document = *document.Inline
	} else {
		result.DocumentURI = *document.URL
		entries = append(entries, toolsets.OpenAPIReferenceFetch{
			URL:                result.DocumentURI,
			FetchConnectionRef: document.FetchConnectionRef,
		})
	}

	result.BaseURI = result.DocumentURI

	if references != nil {
		if references.BaseURI != nil {
			result.BaseURI = *references.BaseURI
		}
		for uri, content := range references.Bundle {
			result.References[uri] = content
		}
		entries = append(entries, references.Fetch...)
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(entries) == 0 {
		return result, nil
	}
	if prepare == nil {
		return nil, fmt.Errorf("OpenAPI acquisition requires a document fetcher")
	}
	fetch, err := prepare(ctx, entries)
	if err != nil {
		return nil, err
	}
	if fetch == nil {
		return nil, fmt.Errorf("OpenAPI acquisition requires a document fetcher")
	}

	if document.URL != nil {
		result.Document, err = readDocument(
			ctx,
			fetch,
			entries[0],
			min(limits.MaxDocumentBytes, remaining),
			"document", // location
		)
		if err != nil {
			return nil, err
		}

		remaining -= int64(len(result.Document))
		entries = entries[1:]
	}

	for index, entry := range entries {
		location := fmt.Sprintf("references.fetch[%d]", index)
		content, err := readDocument(
			ctx,
			fetch,
			entry,
			min(limits.MaxDocumentBytes, remaining),
			location,
		)
		if err != nil {
			return nil, err
		}

		result.References[entry.URL] = content
		remaining -= int64(len(content))
	}
	if err := sourceFetchContextError(ctx); err != nil {
		return nil, err
	}

	return result, nil
}

// validateInputs admits supplied bytes before schema validation scans them and
// checks the whole declaration before any request can use a connection.
func validateInputs(
	ctx context.Context,
	document *toolsets.OpenAPIDocument,
	references *toolsets.OpenAPIReferenceConfig,
	limits Limits,
) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if document == nil {
		return 0, fmt.Errorf("%w: document is required", ErrAcquisitionInput)
	}

	remaining := limits.MaxTotalBytes
	if document.Inline != nil {
		size := int64(len(*document.Inline))
		if size > min(remaining, limits.MaxDocumentBytes) {
			return 0, fmt.Errorf("%w: document exceeds acquisition byte limit", ErrAcquisitionInput)
		}
		remaining -= size
	}
	if references != nil {
		if len(references.Bundle) > limits.MaxReferences ||
			len(references.Fetch) > limits.MaxReferences-len(references.Bundle) {
			return 0, fmt.Errorf("%w: references exceed acquisition document limit", ErrAcquisitionInput)
		}

		for uri, content := range references.Bundle {
			if err := ctx.Err(); err != nil {
				return 0, err
			}

			size := int64(len(content))
			if size > min(remaining, limits.MaxDocumentBytes) {
				return 0, fmt.Errorf("%w: reference bundle exceeds acquisition byte limit", ErrAcquisitionInput)
			}

			if isRootURI(uri, document, references) {
				return 0, fmt.Errorf("%w: reference bundle repeats the root document URI", ErrAcquisitionInput)
			}

			remaining -= size
		}

		for index, entry := range references.Fetch {
			if isRootURI(entry.URL, document, references) {
				return 0, fmt.Errorf("%w: references.fetch[%d] repeats the root document URI", ErrAcquisitionInput, index)
			}
		}
	}

	// The resource validators include authored field details. Use fixed
	// messages here because reference keys may contain private URL queries.
	if err := document.Validate(nil); err != nil {
		return 0, fmt.Errorf("%w: invalid document configuration", ErrAcquisitionInput)
	}
	if err := references.Validate(nil); err != nil {
		return 0, fmt.Errorf("%w: invalid reference configuration", ErrAcquisitionInput)
	}
	return remaining, ctx.Err()
}

// isRootURI detects exact authored root identity collisions. Effective
// OpenAPI and JSON Schema identifiers are resolved during document import.
func isRootURI(
	uri string,
	document *toolsets.OpenAPIDocument,
	references *toolsets.OpenAPIReferenceConfig,
) bool {
	return (document.URL != nil && *document.URL == uri) ||
		(references.BaseURI != nil && *references.BaseURI == uri)
}

// sourceFetchContextError distinguishes a deadline reached after authorization
// from errors validating the declaration or preparing transports.
func sourceFetchContextError(ctx context.Context) error {
	err := ctx.Err()
	if errors.Is(err, context.DeadlineExceeded) {
		return ErrFetchTimeout
	}
	return err
}

// readDocument reads one bounded, complete HTTP representation. It surfaces
// cancellation and safe failure details without returning transport errors,
// response bodies, or addresses as error text.
func readDocument(
	ctx context.Context,
	fetch FetchDocument,
	entry toolsets.OpenAPIReferenceFetch,
	limit int64,
	location string,
) ([]byte, error) {
	if err := sourceFetchContextError(ctx); err != nil {
		return nil, err
	}
	if limit == 0 {
		return nil, fmt.Errorf("%w: %s exceeds acquisition byte limit", ErrAcquisitionInput, location)
	}

	response, err := fetch(ctx, entry)
	if response != nil && response.Body != nil {
		defer response.Body.Close()
	}
	if contextErr := sourceFetchContextError(ctx); contextErr != nil {
		return nil, contextErr
	}
	if err != nil || response == nil {
		return nil, FetchError(fmt.Sprintf("OpenAPI %s fetch failed", location))
	}

	if response.StatusCode != http.StatusOK {
		return nil, FetchError(fmt.Sprintf("OpenAPI %s fetch returned HTTP %d", location, response.StatusCode))
	}
	if response.Body == nil {
		return nil, FetchError(fmt.Sprintf("OpenAPI %s fetch returned no body", location))
	}
	if response.ContentLength > limit {
		return nil, fmt.Errorf("%w: %s exceeds acquisition byte limit", ErrAcquisitionInput, location)
	}

	// Read one extra byte to distinguish an exact fit from a truncated source.
	content, err := io.ReadAll(io.LimitReader(response.Body, limit+1))
	if contextErr := sourceFetchContextError(ctx); contextErr != nil {
		return nil, contextErr
	}
	if err != nil {
		return nil, FetchError(fmt.Sprintf("OpenAPI %s response could not be read", location))
	}

	if int64(len(content)) > limit {
		return nil, fmt.Errorf("%w: %s exceeds acquisition byte limit", ErrAcquisitionInput, location)
	}
	if len(bytes.TrimSpace(content)) == 0 {
		return nil, FetchError(fmt.Sprintf("OpenAPI %s fetch returned an empty document", location))
	}

	return content, nil
}
