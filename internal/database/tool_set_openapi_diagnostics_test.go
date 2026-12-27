package database

import (
	"context"
	"testing"
	"time"

	"github.com/rmorlok/authproxy/internal/apctx"
	toolsetschema "github.com/rmorlok/authproxy/internal/schema/resources/toolsets"
	"github.com/rmorlok/authproxy/internal/util"
	"github.com/stretchr/testify/require"
)

// toolSetImportFailureForTest includes a root pointer to exercise optional
// diagnostic location data on both database providers.
func toolSetImportFailureForTest() []toolsetschema.SourceDiagnostic {
	return []toolsetschema.SourceDiagnostic{{
		Severity: toolsetschema.SourceDiagnosticSeverityError,
		Code:     "invalid-document",
		Message:  "The OpenAPI source document is invalid.",
		Location: &toolsetschema.SourceDiagnosticLocation{JSONPointer: util.ToPtr("")},
	}}
}

// toolSetRefreshWriteForTest captures both revisions before an import attempt.
func toolSetRefreshWriteForTest(draft *ToolSetGeneration, diagnostics []toolsetschema.SourceDiagnostic, snapshot *ToolSetOpenAPISnapshotContent) ToolSetReleaseWrite {
	return ToolSetReleaseWrite{
		DraftGeneration:      draft.Generation,
		DraftRevision:        draft.Revision,
		DraftOpenAPISnapshot: snapshot,
		DraftOpenAPIRefresh: &ToolSetOpenAPIRefresh{
			ExpectedRevision: draft.OpenAPIRefreshRevision,
			Diagnostics:      diagnostics,
		},
	}
}

// requireStoredOpenAPIRefresh checks the returned generation against a later
// read. Database timestamps may use different timezone representations.
func requireStoredOpenAPIRefresh(t *testing.T, ctx context.Context, db DB, generation *ToolSetGeneration) {
	t.Helper()
	stored, err := db.GetToolSetGeneration(ctx, generation.ToolSetId, generation.Generation)
	require.NoError(t, err)
	require.Equal(t, generation.Revision, stored.Revision)
	require.Equal(t, generation.OpenAPIRefreshRevision, stored.OpenAPIRefreshRevision)
	require.Equal(t, generation.ImportDiagnostics, stored.ImportDiagnostics)
	require.True(t, generation.UpdatedAt.Equal(stored.UpdatedAt))
}

// TestToolSetOpenAPIDiagnosticsNULRoundTrip verifies that both database
// providers preserve escaped NUL characters in OpenAPI diagnostic fields.
func TestToolSetOpenAPIDiagnosticsNULRoundTrip(t *testing.T) {
	ctx, db, parent, draft := toolSetGenerationForDatabaseTest(t)
	diagnostics := toolSetImportFailureForTest()
	diagnostics[0].SourceKey = "operation\x00name"
	diagnostics[0].Message = "Invalid property a\x00b."
	diagnostics[0].Location.JSONPointer = util.ToPtr("/properties/a\x00b")

	// Store the report, then read it back to verify the message, source
	// identity, and pointer retain the original strings.
	failed, err := db.WriteToolSetRelease(ctx, parent.Id, toolSetRefreshWriteForTest(draft, diagnostics, nil))
	require.NoError(t, err)
	require.Equal(t, diagnostics, failed.Generation.ImportDiagnostics)
	requireStoredOpenAPIRefresh(t, ctx, db, failed.Generation)
}

// TestToolSetOpenAPIDiagnosticsLifecycle verifies that refresh status tracks
// failures and recoveries independently of the last good artifact.
func TestToolSetOpenAPIDiagnosticsLifecycle(t *testing.T) {
	ctx, db, parent, draft := toolSetGenerationForDatabaseTest(t)
	start := time.Date(2026, 10, 15, 12, 0, 1, 123456789, time.UTC)
	ctx = apctx.WithFixedClock(ctx, start)
	drain := func() []ResourceChangeRecord {
		return drainChanges(t, ctx, db.(*service), ResourceChangeKindToolSet)
	}
	change := func(aspects ResourceChangeAspects) []ResourceChangeRecord {
		return []ResourceChangeRecord{changeOf(ResourceChangeKindToolSet, parent.Id, parent.Namespace, aspects)}
	}
	drain()

	// An initial failure records status even though no snapshot exists.
	require.Zero(t, draft.OpenAPIRefreshRevision)
	require.Empty(t, draft.ImportDiagnostics)
	diagnostics := toolSetImportFailureForTest()
	failed, err := db.WriteToolSetRelease(ctx, parent.Id, toolSetRefreshWriteForTest(draft, diagnostics, nil))
	require.NoError(t, err)
	require.Nil(t, failed.OpenAPISnapshot)
	require.Equal(t, draft.Revision, failed.Generation.Revision)
	require.Equal(t, uint64(1), failed.Generation.OpenAPIRefreshRevision)
	require.Equal(t, diagnostics, failed.Generation.ImportDiagnostics)
	require.True(t, apctx.GetNowMicrosecond(ctx).Equal(failed.Generation.UpdatedAt))
	requireStoredOpenAPIRefresh(t, ctx, db, failed.Generation)
	_, err = db.GetToolSetOpenAPISnapshot(ctx, parent.Id, draft.Generation)
	require.ErrorIs(t, err, ErrNotFound)
	require.Equal(t, change(ResourceChangeAspectState), drain())

	// Repeating the same failure advances the private fence without changing
	// resource timestamps or emitting an event.
	later := apctx.WithFixedClock(ctx, start.Add(time.Minute))
	repeated, err := db.WriteToolSetRelease(later, parent.Id, toolSetRefreshWriteForTest(failed.Generation, diagnostics, nil))
	require.NoError(t, err)
	require.Equal(t, uint64(2), repeated.Generation.OpenAPIRefreshRevision)
	require.Equal(t, failed.Generation.Revision, repeated.Generation.Revision)
	require.Equal(t, diagnostics, repeated.Generation.ImportDiagnostics)
	require.True(t, failed.Generation.UpdatedAt.Equal(repeated.Generation.UpdatedAt))
	requireStoredOpenAPIRefresh(t, ctx, db, repeated.Generation)
	require.Empty(t, drain())

	// The first success attaches a snapshot and clears the failure together.
	success, err := db.WriteToolSetRelease(later, parent.Id, toolSetRefreshWriteForTest(repeated.Generation, nil, snapshotContentForDatabaseTest("a")))
	require.NoError(t, err)
	require.Equal(t, uint64(3), success.Generation.OpenAPIRefreshRevision)
	require.Equal(t, repeated.Generation.Revision+1, success.Generation.Revision)
	require.Empty(t, success.Generation.ImportDiagnostics)
	requireStoredOpenAPIRefresh(t, ctx, db, success.Generation)
	stored, err := db.GetToolSetOpenAPISnapshot(ctx, parent.Id, draft.Generation)
	require.NoError(t, err)
	requireStoredOpenAPISnapshot(t, success.OpenAPISnapshot, stored)
	require.Equal(t, success.Generation.Revision, stored.GenerationRevision)
	require.Equal(t, change(ResourceChangeAspectSpec|ResourceChangeAspectState), drain())

	// A later failure reports its findings while retaining the successful
	// snapshot and its generation revision.
	failed, err = db.WriteToolSetRelease(later, parent.Id, toolSetRefreshWriteForTest(success.Generation, diagnostics, nil))
	require.NoError(t, err)
	require.Equal(t, uint64(4), failed.Generation.OpenAPIRefreshRevision)
	require.Equal(t, success.Generation.Revision, failed.Generation.Revision)
	require.Equal(t, diagnostics, failed.Generation.ImportDiagnostics)
	stored, err = db.GetToolSetOpenAPISnapshot(ctx, parent.Id, draft.Generation)
	require.NoError(t, err)
	requireStoredOpenAPISnapshot(t, success.OpenAPISnapshot, stored)
	require.Equal(t, change(ResourceChangeAspectState), drain())

	// Recovering with the same digest clears the report without rewriting
	// or rebinding the snapshot.
	unchanged := snapshotContentForDatabaseTest("a")
	recovered, err := db.WriteToolSetRelease(later, parent.Id, toolSetRefreshWriteForTest(failed.Generation, nil, unchanged))
	require.NoError(t, err)
	require.Equal(t, uint64(5), recovered.Generation.OpenAPIRefreshRevision)
	require.Equal(t, success.Generation.Revision, recovered.Generation.Revision)
	require.Empty(t, recovered.Generation.ImportDiagnostics)
	requireStoredOpenAPISnapshot(t, success.OpenAPISnapshot, recovered.OpenAPISnapshot)
	require.Equal(t, change(ResourceChangeAspectState), drain())

	// A success with no visible changes still fences an overlapping failure
	// that captured the same draft and snapshot revision before it committed.
	last := apctx.WithFixedClock(ctx, start.Add(2*time.Minute))
	noOp, err := db.WriteToolSetRelease(last, parent.Id, toolSetRefreshWriteForTest(recovered.Generation, nil, unchanged))
	require.NoError(t, err)
	require.Equal(t, uint64(6), noOp.Generation.OpenAPIRefreshRevision)
	require.Equal(t, recovered.Generation.Revision, noOp.Generation.Revision)
	require.True(t, recovered.Generation.UpdatedAt.Equal(noOp.Generation.UpdatedAt))
	requireStoredOpenAPISnapshot(t, recovered.OpenAPISnapshot, noOp.OpenAPISnapshot)
	_, err = db.WriteToolSetRelease(last, parent.Id, toolSetRefreshWriteForTest(recovered.Generation, diagnostics, nil))
	require.ErrorIs(t, err, ErrToolSetGenerationRevisionConflict)
	requireStoredOpenAPIRefresh(t, ctx, db, noOp.Generation)
	require.Empty(t, drain())
}

// TestToolSetOpenAPIDiagnosticsClone checks that a failed attempt can create
// an editable report without touching the published generation or artifact.
func TestToolSetOpenAPIDiagnosticsClone(t *testing.T) {
	ctx, db, parent, draft := toolSetGenerationForDatabaseTest(t)
	released, err := db.WriteToolSetRelease(ctx, parent.Id, ToolSetReleaseWrite{
		DraftGeneration:      draft.Generation,
		DraftRevision:        draft.Revision,
		DraftOpenAPISnapshot: snapshotContentForDatabaseTest("a"),
		Publish:              true,
	})
	require.NoError(t, err)
	primary := released.Generation
	drainChanges(t, ctx, db.(*service), ResourceChangeKindToolSet)
	diagnostics := toolSetImportFailureForTest()

	// A refresh cannot record diagnostics on an addressed published generation.
	_, err = db.WriteToolSetRelease(ctx, parent.Id, toolSetRefreshWriteForTest(primary, diagnostics, nil))
	require.ErrorIs(t, err, ErrToolSetGenerationRevisionConflict)
	require.Empty(t, drainChanges(t, ctx, db.(*service), ResourceChangeKindToolSet))

	// A clone pins the current published definition and records the failure in
	// the new draft without creating an executable artifact for it.
	write := ToolSetReleaseWrite{
		CloneLatestDraft:    &ToolSetGenerationVersion{Generation: primary.Generation, Revision: primary.Revision},
		DraftOpenAPIRefresh: &ToolSetOpenAPIRefresh{Diagnostics: diagnostics},
	}
	cloned, err := db.WriteToolSetRelease(ctx, parent.Id, write)
	require.NoError(t, err)
	created := cloned.Generation
	require.Equal(t, primary.Generation+1, created.Generation)
	require.Equal(t, uint64(1), created.Revision)
	require.Equal(t, uint64(1), created.OpenAPIRefreshRevision)
	require.Equal(t, toolsetschema.ToolSetReleaseStateDraft, created.State)
	require.Equal(t, primary.EncryptedDefinition, created.EncryptedDefinition)
	require.Equal(t, diagnostics, created.ImportDiagnostics)
	require.Nil(t, cloned.OpenAPISnapshot)
	requireStoredOpenAPIRefresh(t, ctx, db, created)
	_, err = db.GetToolSetOpenAPISnapshot(ctx, parent.Id, created.Generation)
	require.ErrorIs(t, err, ErrNotFound)
	require.Equal(t, []ResourceChangeRecord{
		changeOf(ResourceChangeKindToolSet, parent.Id, parent.Namespace, ResourceChangeAspectSpec|ResourceChangeAspectState),
	}, drainChanges(t, ctx, db.(*service), ResourceChangeKindToolSet))

	// A stale competing clone cannot displace the new draft. The source
	// generation and snapshot still describe the prior published release.
	_, err = db.WriteToolSetRelease(ctx, parent.Id, write)
	require.ErrorIs(t, err, ErrToolSetGenerationRevisionConflict)
	requireStoredOpenAPIRefresh(t, ctx, db, primary)
	stored, err := db.GetToolSetOpenAPISnapshot(ctx, parent.Id, primary.Generation)
	require.NoError(t, err)
	requireStoredOpenAPISnapshot(t, released.OpenAPISnapshot, stored)
	require.Empty(t, drainChanges(t, ctx, db.(*service), ResourceChangeKindToolSet))

	// Deletion hides both generations and prevents a pending attempt from
	// recording any further report on the draft.
	require.NoError(t, db.DeleteToolSet(ctx, parent.Id))
	_, err = db.WriteToolSetRelease(ctx, parent.Id, toolSetRefreshWriteForTest(created, diagnostics, nil))
	require.ErrorIs(t, err, ErrNotFound)
	_, err = db.GetToolSetGeneration(ctx, parent.Id, created.Generation)
	require.ErrorIs(t, err, ErrNotFound)
}

// TestToolSetOpenAPIDiagnosticsDraftEdit prevents reports for old definitions
// from appearing on a newly edited draft.
func TestToolSetOpenAPIDiagnosticsDraftEdit(t *testing.T) {
	ctx, db, parent, draft := toolSetGenerationForDatabaseTest(t)
	diagnostics := toolSetImportFailureForTest()
	failed, err := db.WriteToolSetRelease(ctx, parent.Id, toolSetRefreshWriteForTest(draft, diagnostics, nil))
	require.NoError(t, err)
	drainChanges(t, ctx, db.(*service), ResourceChangeKindToolSet)

	// A definition replacement discards the previous definition's report and
	// records both aspects in the same outbox change.
	definition := draft.EncryptedDefinition
	definition.Data = "ZWRpdGVk"
	edited, err := db.UpdateToolSetGenerationDraft(ctx, parent.Id, draft.Generation, failed.Generation.Revision, definition)
	require.NoError(t, err)
	require.Empty(t, edited.ImportDiagnostics)
	require.Equal(t, failed.Generation.Revision+1, edited.Revision)
	requireStoredOpenAPIRefresh(t, ctx, db, edited)
	require.Equal(t, []ResourceChangeRecord{
		changeOf(ResourceChangeKindToolSet, parent.Id, parent.Namespace, ResourceChangeAspectSpec|ResourceChangeAspectState),
	}, drainChanges(t, ctx, db.(*service), ResourceChangeKindToolSet))

	// An otherwise valid attempt based on the previous definition cannot
	// restore its diagnostics after the edit.
	_, err = db.WriteToolSetRelease(ctx, parent.Id, toolSetRefreshWriteForTest(failed.Generation, diagnostics, nil))
	require.ErrorIs(t, err, ErrToolSetGenerationRevisionConflict)
	requireStoredOpenAPIRefresh(t, ctx, db, edited)
	require.Empty(t, drainChanges(t, ctx, db.(*service), ResourceChangeKindToolSet))
}
