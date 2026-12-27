package openapisource

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/rmorlok/authproxy/internal/apid"
	"github.com/rmorlok/authproxy/internal/schema/common"
	"github.com/rmorlok/authproxy/internal/schema/resources/connection"
	"github.com/rmorlok/authproxy/internal/schema/resources/toolsets"
	"github.com/rmorlok/authproxy/internal/util"
	"github.com/stretchr/testify/require"
)

// acquisitionLimits provides finite ceilings large enough for the test documents.
func acquisitionLimits() Limits {
	return Limits{MaxDocumentBytes: 1024, MaxTotalBytes: 4096, MaxReferences: 5, Timeout: time.Minute}
}

// prepareTestFetcher supplies a fixed transport to tests concerned with reads.
func prepareTestFetcher(fetch FetchDocument) PrepareFetches {
	return func(context.Context, []toolsets.OpenAPIReferenceFetch) (FetchDocument, error) {
		return fetch, nil
	}
}

// observedBody records read and close operations on a fetcher's response body.
type observedBody struct {
	io.Reader
	readBytes  int
	closeCalls int
}

// Read captures the number of bytes consumed by the importer.
func (b *observedBody) Read(p []byte) (int, error) {
	n, err := b.Reader.Read(p)
	b.readBytes += n
	return n, err
}

// Close lets tests verify ownership on success and failure paths.
func (b *observedBody) Close() error {
	b.closeCalls++
	return nil
}

// bodyReader permits a test to control when a response reader fails or unblocks.
type bodyReader func([]byte) (int, error)

// Read runs the test's response-reader behavior.
func (r bodyReader) Read(p []byte) (int, error) {
	return r(p)
}

// TestAcquireInlineBundlePreservesBytes verifies the exact byte and document
// count boundaries and ensures the result owns the supplied document buffers.
func TestAcquireInlineBundlePreservesBytes(t *testing.T) {
	inline := common.RawJSON(" \n{\"openapi\":\"3.1.0\",\"x-large\":9007199254740993} ")
	bundled := common.RawJSON(" true\n")
	document := &toolsets.OpenAPIDocument{Inline: &inline}
	references := &toolsets.OpenAPIReferenceConfig{
		BaseURI: util.ToPtr("urn:provider:root"),
		Bundle:  map[string]common.RawJSON{"urn:provider:bool": bundled},
	}
	limits := Limits{
		MaxDocumentBytes: int64(len(inline)),
		MaxTotalBytes:    int64(len(inline) + len(bundled)),
		MaxReferences:    1,
		Timeout:          time.Minute,
	}

	// Supplied documents require no fetcher and preserve exact bytes at the limit.
	result, err := Acquire(t.Context(), document, references, limits, nil)
	require.NoError(t, err)
	require.Empty(t, result.DocumentURI)
	require.Equal(t, "urn:provider:root", result.BaseURI)
	require.Equal(t, []byte(inline), result.Document)
	require.Equal(t, map[string][]byte{"urn:provider:bool": []byte(bundled)}, result.References)

	// Changes on either side of the acquisition boundary stay local.
	inline[0] = 'x'
	result.References["urn:provider:bool"][0] = 'x'
	require.Equal(t, byte(' '), result.Document[0])
	require.Equal(t, byte(' '), bundled[0])
}

// TestAcquireFetchesOnlyDeclaredDocuments checks that references in content
// do not schedule additional fetches or inherit an acquisition connection.
func TestAcquireFetchesOnlyDeclaredDocuments(t *testing.T) {
	const (
		rootURL     = "https://provider.example/openapi.yaml?version=next"
		externalURL = "https://public.example/schemas/public.json"
		privateURL  = "https://private.example/schemas/account.yaml"
	)
	root := connection.NewConnectionReference(apid.ID("cxn_01example0000001"))
	private := connection.NewConnectionReference(apid.ID("cxn_01example0000002"))
	document := &toolsets.OpenAPIDocument{URL: util.ToPtr(rootURL), FetchConnectionRef: &root}
	references := &toolsets.OpenAPIReferenceConfig{
		Bundle: map[string]common.RawJSON{"urn:provider:record": common.RawJSON(`{"type":"object"}`)},
		Fetch: []toolsets.OpenAPIReferenceFetch{
			{URL: externalURL},
			{URL: privateURL, FetchConnectionRef: &private},
		},
	}
	requests := []struct {
		url, connectionID, content string
	}{
		{rootURL, string(root.ID), "openapi: 3.1.0\ncomponents:\n  schemas:\n    Unlisted:\n      $ref: https://unlisted.example/extra.json\n"},
		{externalURL, "", "false\n"},
		{privateURL, string(private.ID), "type: string\n"},
	}

	// Return one tracked body per explicit address. Each acquisition gets its
	// own reference value, including the unauthenticated external document.
	var responses []*observedBody
	limits := acquisitionLimits()
	fetch := func(ctx context.Context, request toolsets.OpenAPIReferenceFetch) (*http.Response, error) {
		require.Less(t, len(responses), len(requests), "only authored addresses may be fetched")
		expected := requests[len(responses)]
		require.Equal(t, expected.url, request.URL)
		_, hasDeadline := ctx.Deadline()
		require.True(t, hasDeadline, "every fetch must carry the acquisition deadline")
		if expected.connectionID == "" {
			require.Nil(t, request.FetchConnectionRef)
		} else {
			require.NotNil(t, request.FetchConnectionRef)
			require.Equal(t, expected.connectionID, request.FetchConnectionRef.ID)
			request.FetchConnectionRef.ID = "changed-by-fetcher"
		}
		body := &observedBody{Reader: strings.NewReader(expected.content)}
		responses = append(responses, body)
		return &http.Response{StatusCode: http.StatusOK, Body: body}, nil
	}
	preparations := 0
	prepare := func(ctx context.Context, entries []toolsets.OpenAPIReferenceFetch) (FetchDocument, error) {
		// The whole input plan is available under the acquisition deadline
		// before the transport sends a single request.
		preparations++
		require.Empty(t, responses)
		_, hasDeadline := ctx.Deadline()
		require.True(t, hasDeadline)
		require.Equal(t, []toolsets.OpenAPIReferenceFetch{
			{URL: rootURL, FetchConnectionRef: &root},
			{URL: externalURL},
			{URL: privateURL, FetchConnectionRef: &private},
		}, entries)
		require.NotSame(t, &root, entries[0].FetchConnectionRef)
		require.NotSame(t, &private, entries[2].FetchConnectionRef)
		return fetch, nil
	}
	result, err := Acquire(t.Context(), document, references, limits, prepare)

	// Raw YAML and JSON are retained for later normalization, with no extra
	// retrieval or changes to the original source configuration.
	require.NoError(t, err)
	require.Equal(t, 1, preparations)
	require.Len(t, responses, len(requests))
	require.Equal(t, rootURL, result.DocumentURI)
	require.Equal(t, rootURL, result.BaseURI)
	require.Equal(t, requests[0].content, string(result.Document))
	require.Equal(t, map[string][]byte{
		"urn:provider:record": []byte(`{"type":"object"}`),
		externalURL:           []byte(requests[1].content),
		privateURL:            []byte(requests[2].content),
	}, result.References)
	require.Equal(t, requests[0].connectionID, root.ID)
	require.Equal(t, requests[2].connectionID, private.ID)
	for _, body := range responses {
		require.Equal(t, 1, body.closeCalls)
	}
}

// TestAcquireRejectsInvalidPlansBeforeFetching verifies that invalid authored
// data and limits prevent even the root request from dispatching.
func TestAcquireRejectsInvalidPlansBeforeFetching(t *testing.T) {
	const rootURL = "https://provider.example/openapi.json?secret=private-query"
	const baseURI = "urn:provider:root"
	for _, test := range []struct {
		name   string
		change func(*toolsets.OpenAPIDocument, *toolsets.OpenAPIReferenceConfig, *Limits)
	}{
		{"missing document source", func(d *toolsets.OpenAPIDocument, _ *toolsets.OpenAPIReferenceConfig, _ *Limits) {
			d.URL = nil
		}},
		{"invalid root URL", func(d *toolsets.OpenAPIDocument, _ *toolsets.OpenAPIReferenceConfig, _ *Limits) {
			d.URL = util.ToPtr(rootURL + "#fragment")
		}},
		{"invalid bundle identity", func(_ *toolsets.OpenAPIDocument, r *toolsets.OpenAPIReferenceConfig, _ *Limits) {
			r.Bundle[rootURL+"#private-fragment"] = common.RawJSON("true")
		}},
		{"invalid bundle JSON", func(_ *toolsets.OpenAPIDocument, r *toolsets.OpenAPIReferenceConfig, _ *Limits) {
			r.Bundle["urn:provider:private-content"] = common.RawJSON("private-content")
		}},
		{"root retrieval collision", func(_ *toolsets.OpenAPIDocument, r *toolsets.OpenAPIReferenceConfig, _ *Limits) {
			r.Fetch[0].URL = rootURL
		}},
		{"root base collision", func(_ *toolsets.OpenAPIDocument, r *toolsets.OpenAPIReferenceConfig, _ *Limits) {
			r.Bundle[baseURI] = common.RawJSON("true")
		}},
		{"reference count", func(_ *toolsets.OpenAPIDocument, _ *toolsets.OpenAPIReferenceConfig, l *Limits) {
			l.MaxReferences = 1
		}},
		{"document byte limit", func(_ *toolsets.OpenAPIDocument, _ *toolsets.OpenAPIReferenceConfig, l *Limits) {
			l.MaxDocumentBytes = 1
		}},
		{"aggregate supplied byte limit", func(_ *toolsets.OpenAPIDocument, _ *toolsets.OpenAPIReferenceConfig, l *Limits) {
			l.MaxTotalBytes = 1
		}},
		{"negative reference limit", func(_ *toolsets.OpenAPIDocument, _ *toolsets.OpenAPIReferenceConfig, l *Limits) {
			l.MaxReferences = -1
		}},
		{"zero time limit", func(_ *toolsets.OpenAPIDocument, _ *toolsets.OpenAPIReferenceConfig, l *Limits) {
			l.Timeout = 0
		}},
		{"zero document byte limit", func(_ *toolsets.OpenAPIDocument, _ *toolsets.OpenAPIReferenceConfig, l *Limits) {
			l.MaxDocumentBytes = 0
		}},
		{"zero aggregate byte limit", func(_ *toolsets.OpenAPIDocument, _ *toolsets.OpenAPIReferenceConfig, l *Limits) {
			l.MaxTotalBytes = 0
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			document := &toolsets.OpenAPIDocument{URL: util.ToPtr(rootURL)}
			references := &toolsets.OpenAPIReferenceConfig{
				BaseURI: util.ToPtr(baseURI),
				Bundle:  map[string]common.RawJSON{"urn:provider:schema": common.RawJSON("true")},
				Fetch:   []toolsets.OpenAPIReferenceFetch{{URL: "https://provider.example/schema.json"}},
			}
			limits := acquisitionLimits()
			test.change(document, references, &limits)

			// Locally detectable errors never invoke the transport or disclose
			// private URI or document content in the returned error.
			result, err := Acquire(t.Context(), document, references, limits, func(context.Context, []toolsets.OpenAPIReferenceFetch) (FetchDocument, error) {
				t.Fatal("invalid acquisition requested preparation")
				return nil, nil
			})
			require.Nil(t, result)
			require.Error(t, err)
			require.NotContains(t, err.Error(), "private-query")
			require.NotContains(t, err.Error(), "private-fragment")
			require.NotContains(t, err.Error(), "private-content")
		})
	}

	// A caller must explicitly supply a transport for any configured URL.
	result, err := Acquire(t.Context(), &toolsets.OpenAPIDocument{URL: util.ToPtr(rootURL)}, nil, acquisitionLimits(), nil)
	require.Error(t, err)
	require.Nil(t, result)
}

// TestAcquirePreparationError checks that no source request is sent if the
// caller refuses to prepare any entry in the validated acquisition plan.
func TestAcquirePreparationError(t *testing.T) {
	rootURL := "https://provider.example/openapi.json"
	referenceURL := "https://provider.example/private.json"
	document := &toolsets.OpenAPIDocument{URL: &rootURL}
	references := &toolsets.OpenAPIReferenceConfig{
		Fetch: []toolsets.OpenAPIReferenceFetch{{URL: referenceURL}},
	}
	denied := errors.New("acquisition denied")

	// Preparation can reject a later entry even after accepting the root. A
	// transport returned alongside an error is never used for either request.
	result, err := Acquire(t.Context(), document, references, acquisitionLimits(), func(_ context.Context, entries []toolsets.OpenAPIReferenceFetch) (FetchDocument, error) {
		require.Equal(t, []toolsets.OpenAPIReferenceFetch{{URL: rootURL}, {URL: referenceURL}}, entries)
		return func(context.Context, toolsets.OpenAPIReferenceFetch) (*http.Response, error) {
			t.Fatal("failed preparation dispatched a source request")
			return nil, nil
		}, denied
	})
	require.Nil(t, result)
	require.Same(t, denied, err)

	// A missing transport is also rejected before dispatch.
	result, err = Acquire(t.Context(), document, references, acquisitionLimits(), func(context.Context, []toolsets.OpenAPIReferenceFetch) (FetchDocument, error) {
		return nil, nil
	})
	require.Nil(t, result)
	require.ErrorContains(t, err, "requires a document fetcher")
}

// TestAcquireClosesFailedResponseBodies exercises failure ownership for
// unsuccessful HTTP responses, read failures, and bounded reads.
func TestAcquireClosesFailedResponseBodies(t *testing.T) {
	for _, test := range []struct {
		name       string
		status     int
		reader     io.Reader
		fetchError error
		wantRead   int
		inputError bool
	}{
		{"redirect", http.StatusFound, strings.NewReader("private-body"), nil, 0, false},
		{"partial response", http.StatusPartialContent, strings.NewReader("private-body"), nil, 0, false},
		{"unauthorized", http.StatusUnauthorized, strings.NewReader("private-body"), nil, 0, false},
		{"fetch error with body", http.StatusOK, strings.NewReader("private-body"), errors.New("private-fetch-error"), 0, false},
		{"read error", http.StatusOK, bodyReader(func([]byte) (int, error) { return 0, errors.New("private-read-error") }), nil, 0, false},
		{"oversized chunked response", http.StatusOK, strings.NewReader(strings.Repeat("x", 4096)), nil, 5, true},
		{"whitespace-only response", http.StatusOK, strings.NewReader(" \n"), nil, 2, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			document := &toolsets.OpenAPIDocument{URL: util.ToPtr("https://provider.example/spec?secret=private-url")}
			body := &observedBody{Reader: test.reader}
			limits := acquisitionLimits()
			limits.MaxDocumentBytes = 4

			// Reject any unsuccessful or unusable response, keeping response
			// details out of diagnostics and closing the body exactly once.
			result, err := Acquire(t.Context(), document, nil, limits, prepareTestFetcher(func(context.Context, toolsets.OpenAPIReferenceFetch) (*http.Response, error) {
				return &http.Response{StatusCode: test.status, Body: body, ContentLength: -1}, test.fetchError
			}))
			require.Nil(t, result)
			if test.inputError {
				require.ErrorIs(t, err, ErrAcquisitionInput)
			} else {
				var fetchErr FetchError
				require.ErrorAs(t, err, &fetchErr)
			}
			require.NotContains(t, err.Error(), "private-")
			require.Equal(t, 1, body.closeCalls)
			require.Equal(t, test.wantRead, body.readBytes)
		})
	}
}

// TestAcquireSharesTotalBudgetAcrossDocuments proves that supplied documents
// and successive network responses consume the same allowance.
func TestAcquireSharesTotalBudgetAcrossDocuments(t *testing.T) {
	document := &toolsets.OpenAPIDocument{Inline: util.ToPtr(common.RawJSON("{}"))}
	references := &toolsets.OpenAPIReferenceConfig{
		Bundle: map[string]common.RawJSON{"urn:provider:bool": common.RawJSON("true")},
		Fetch: []toolsets.OpenAPIReferenceFetch{
			{URL: "https://provider.example/first"},
			{URL: "https://provider.example/second"},
			{URL: "https://provider.example/third"},
		},
	}
	first := &observedBody{Reader: strings.NewReader("null")}
	second := &observedBody{Reader: strings.NewReader("[]")}
	limits := acquisitionLimits()
	limits.MaxTotalBytes = 11
	calls := 0

	// Ten bytes are used before the second fetch. Its two-byte response
	// exceeds the one byte left and aborts the whole acquisition.
	result, err := Acquire(t.Context(), document, references, limits, prepareTestFetcher(func(_ context.Context, request toolsets.OpenAPIReferenceFetch) (*http.Response, error) {
		require.Less(t, calls, 2, "no request follows the failed budget check")
		require.Equal(t, references.Fetch[calls].URL, request.URL)
		body := []*observedBody{first, second}[calls]
		calls++
		return &http.Response{StatusCode: http.StatusOK, Body: body}, nil
	}))
	require.ErrorIs(t, err, ErrAcquisitionInput)
	require.Nil(t, result)
	require.Equal(t, 2, calls)
	require.Equal(t, 1, first.closeCalls)
	require.Equal(t, 1, second.closeCalls)
	require.Equal(t, 2, second.readBytes)
}

// TestAcquireContext verifies a canceled caller prevents dispatch and a
// deadline reached during a response read propagates through acquisition.
func TestAcquireContext(t *testing.T) {
	document := &toolsets.OpenAPIDocument{URL: util.ToPtr("https://provider.example/openapi.json")}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	// Reject cancellation before opening a response body.
	result, err := Acquire(ctx, document, nil, acquisitionLimits(), func(context.Context, []toolsets.OpenAPIReferenceFetch) (FetchDocument, error) {
		t.Fatal("canceled acquisition requested preparation")
		return nil, nil
	})
	require.ErrorIs(t, err, context.Canceled)
	require.Nil(t, result)

	// A deadline during transport preparation leaves authorization unfinished.
	// The caller must receive the deadline without a source fetch diagnosis.
	synctest.Test(t, func(t *testing.T) {
		limits := acquisitionLimits()
		limits.Timeout = time.Second
		result, err := Acquire(t.Context(), document, nil, limits, func(ctx context.Context, _ []toolsets.OpenAPIReferenceFetch) (FetchDocument, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		})
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.NotErrorIs(t, err, ErrFetchTimeout)
		require.Nil(t, result)
	})

	// Advance simulated time while a response read waits for the same
	// acquisition context. Expiry is a fetch timeout and releases the body.
	synctest.Test(t, func(t *testing.T) {
		limits := acquisitionLimits()
		limits.Timeout = time.Second
		var body *observedBody
		result, err := Acquire(t.Context(), document, nil, limits, prepareTestFetcher(func(ctx context.Context, _ toolsets.OpenAPIReferenceFetch) (*http.Response, error) {
			body = &observedBody{Reader: bodyReader(func([]byte) (int, error) {
				<-ctx.Done()
				return 0, ctx.Err()
			})}
			return &http.Response{StatusCode: http.StatusOK, Body: body}, nil
		}))
		require.ErrorIs(t, err, ErrFetchTimeout)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.Nil(t, result)
		require.NotNil(t, body)
		require.Equal(t, 1, body.closeCalls)
	})
}
