package database

import (
	"strings"
	"testing"
	"time"

	sq "github.com/Masterminds/squirrel"
	"github.com/rmorlok/authproxy/internal/apctx"
	"github.com/rmorlok/authproxy/internal/apid"
	"github.com/rmorlok/authproxy/internal/encfield"
	"github.com/rmorlok/authproxy/internal/schema/config"
	toolsetschema "github.com/rmorlok/authproxy/internal/schema/resources/toolsets"
	"github.com/stretchr/testify/require"
)

// snapshotContentForDatabaseTest supplies opaque ciphertext and a valid digest.
func snapshotContentForDatabaseTest(digit string) *ToolSetOpenAPISnapshotContent {
	return &ToolSetOpenAPISnapshotContent{
		EncryptedSnapshot: encfield.EncryptedField{ID: apid.New(apid.PrefixDataEncryptionKey), Data: "c25hcHNob3Q="},
		Digest:            strings.Repeat(digit, 64),
	}
}

// requireStoredOpenAPISnapshot checks the returned row against a later read.
// Time comparisons accept provider-specific timezone representations.
func requireStoredOpenAPISnapshot(t *testing.T, want, stored *ToolSetOpenAPISnapshot) {
	t.Helper()
	require.NotNil(t, want)
	require.NotNil(t, stored)
	require.Equal(t, want.ToolSetId, stored.ToolSetId)
	require.Equal(t, want.Generation, stored.Generation)
	require.Equal(t, want.GenerationRevision, stored.GenerationRevision)
	require.Equal(t, want.ToolSetOpenAPISnapshotContent, stored.ToolSetOpenAPISnapshotContent)
	require.True(t, want.CreatedAt.Equal(stored.CreatedAt))
	require.True(t, want.UpdatedAt.Equal(stored.UpdatedAt))
	require.NotNil(t, want.EncryptedAt)
	require.NotNil(t, stored.EncryptedAt)
	require.True(t, want.EncryptedAt.Equal(*stored.EncryptedAt))
	require.Nil(t, stored.DeletedAt)
}

// TestToolSetOpenAPISnapshotLifecycle covers attachment, unchanged content,
// definition edits, and retention after publishing another generation.
func TestToolSetOpenAPISnapshotLifecycle(t *testing.T) {
	ctx, db, parent, draft := toolSetGenerationForDatabaseTest(t)
	start := time.Date(2026, 10, 15, 12, 0, 0, 123456789, time.UTC)
	ctx = apctx.WithFixedClock(ctx, start)
	drainChanges(t, ctx, db.(*service), ResourceChangeKindToolSet)

	// A draft starts without a snapshot. Attaching the first artifact advances
	// the generation revision and stores database-precision timestamps.
	_, err := db.GetToolSetOpenAPISnapshot(ctx, parent.Id, draft.Generation)
	require.ErrorIs(t, err, ErrNotFound)
	content := snapshotContentForDatabaseTest("a")
	write := ToolSetReleaseWrite{DraftGeneration: draft.Generation, DraftRevision: draft.Revision, DraftOpenAPISnapshot: content}
	release, err := db.WriteToolSetRelease(ctx, parent.Id, write)
	require.NoError(t, err)
	first := release.OpenAPISnapshot
	require.NotNil(t, first)
	require.Equal(t, parent.Id, first.ToolSetId)
	require.Equal(t, draft.Generation, first.Generation)
	require.Equal(t, uint64(2), first.GenerationRevision)
	require.Equal(t, first.GenerationRevision, release.Generation.Revision)
	require.Equal(t, draft.EncryptedDefinition, release.Generation.EncryptedDefinition)
	require.True(t, apctx.GetNowMicrosecond(ctx).Equal(first.CreatedAt))
	stored, err := db.GetToolSetOpenAPISnapshot(ctx, parent.Id, draft.Generation)
	require.NoError(t, err)
	requireStoredOpenAPISnapshot(t, first, stored)
	storedDraft, err := db.GetToolSetGeneration(ctx, parent.Id, draft.Generation)
	require.NoError(t, err)
	require.Equal(t, release.Generation.Revision, storedDraft.Revision)
	require.True(t, release.Generation.UpdatedAt.Equal(storedDraft.UpdatedAt))
	require.Equal(t, []ResourceChangeRecord{changeOf(ResourceChangeKindToolSet, parent.Id, parent.Namespace, ResourceChangeAspectSpec)}, drainChanges(t, ctx, db.(*service), ResourceChangeKindToolSet))

	// A competing write based on the old revision cannot displace the snapshot.
	_, err = db.WriteToolSetRelease(ctx, parent.Id, write)
	require.ErrorIs(t, err, ErrToolSetGenerationRevisionConflict)

	// The same content at the current revision retains ciphertext and metadata
	// even when the caller encrypted another copy under a different key.
	later := apctx.WithFixedClock(ctx, start.Add(time.Minute))
	write.DraftRevision = first.GenerationRevision
	write.DraftOpenAPISnapshot = snapshotContentForDatabaseTest("a")
	release, err = db.WriteToolSetRelease(later, parent.Id, write)
	require.NoError(t, err)
	require.Equal(t, first.GenerationRevision, release.Generation.Revision)
	requireStoredOpenAPISnapshot(t, first, release.OpenAPISnapshot)
	require.Empty(t, drainChanges(t, ctx, db.(*service), ResourceChangeKindToolSet))

	// A definition edit leaves the last successful snapshot readable under its
	// former revision. Refreshing the same content associates it with the new
	// draft revision without replacing ciphertext or resetting encryption time.
	definition := draft.EncryptedDefinition
	definition.Data = "ZWRpdGVk"
	edited, err := db.UpdateToolSetGenerationDraft(later, parent.Id, draft.Generation, first.GenerationRevision, definition)
	require.NoError(t, err)
	stored, err = db.GetToolSetOpenAPISnapshot(ctx, parent.Id, draft.Generation)
	require.NoError(t, err)
	requireStoredOpenAPISnapshot(t, first, stored)
	write.DraftRevision = edited.Revision
	release, err = db.WriteToolSetRelease(later, parent.Id, write)
	require.NoError(t, err)
	rebound := release.OpenAPISnapshot
	require.NotNil(t, rebound)
	require.Equal(t, edited.Revision+1, release.Generation.Revision)
	require.Equal(t, release.Generation.Revision, rebound.GenerationRevision)
	require.Equal(t, first.EncryptedSnapshot, rebound.EncryptedSnapshot)
	require.True(t, first.EncryptedAt.Equal(*rebound.EncryptedAt))
	require.Equal(t, definition, release.Generation.EncryptedDefinition)

	// A combined definition edit and new snapshot advance only once. A stale
	// publication cannot publish the earlier artifact after that write.
	write.DraftRevision = rebound.GenerationRevision
	write.DraftDefinition = &definition
	write.DraftOpenAPISnapshot = snapshotContentForDatabaseTest("b")
	release, err = db.WriteToolSetRelease(later, parent.Id, write)
	require.NoError(t, err)
	final := release.OpenAPISnapshot
	require.NotNil(t, final)
	require.Equal(t, rebound.GenerationRevision+1, final.GenerationRevision)
	require.Equal(t, final.GenerationRevision, release.Generation.Revision)
	require.Equal(t, *write.DraftOpenAPISnapshot, final.ToolSetOpenAPISnapshotContent)
	_, err = db.PublishToolSetGeneration(ctx, parent.Id, draft.Generation, rebound.GenerationRevision)
	require.ErrorIs(t, err, ErrToolSetGenerationRevisionConflict)
	_, err = db.PublishToolSetGeneration(ctx, parent.Id, draft.Generation, final.GenerationRevision)
	require.NoError(t, err)
	_, err = db.WriteToolSetRelease(ctx, parent.Id, ToolSetReleaseWrite{
		DraftGeneration: draft.Generation, DraftRevision: final.GenerationRevision, DraftOpenAPISnapshot: snapshotContentForDatabaseTest("c"),
	})
	require.ErrorIs(t, err, ErrToolSetGenerationRevisionConflict)

	// Creating and publishing a replacement with its own snapshot keeps the
	// old generation's artifact available to existing bindings.
	next, err := db.WriteToolSetRelease(later, parent.Id, ToolSetReleaseWrite{
		NewDraftDefinition: &definition, DraftOpenAPISnapshot: snapshotContentForDatabaseTest("c"), Publish: true,
	})
	require.NoError(t, err)
	require.NotNil(t, next.OpenAPISnapshot)
	require.Equal(t, draft.Generation+1, next.Generation.Generation)
	require.Equal(t, uint64(1), next.OpenAPISnapshot.GenerationRevision)
	require.Equal(t, toolsetschema.ToolSetReleaseStatePrimary, next.Generation.State)
	previousGeneration, err := db.GetToolSetGeneration(ctx, parent.Id, draft.Generation)
	require.NoError(t, err)
	require.Equal(t, toolsetschema.ToolSetReleaseStateActive, previousGeneration.State)
	stored, err = db.GetToolSetOpenAPISnapshot(ctx, parent.Id, draft.Generation)
	require.NoError(t, err)
	requireStoredOpenAPISnapshot(t, final, stored)
}

// TestToolSetOpenAPISnapshotCloneLatestDraft checks that a refresh can clone
// only the published definition it read before preparing the snapshot.
func TestToolSetOpenAPISnapshotCloneLatestDraft(t *testing.T) {
	ctx, db, parent, first := toolSetGenerationForDatabaseTest(t)
	s := db.(*service)
	first, err := db.PublishToolSetGeneration(ctx, parent.Id, first.Generation, first.Revision)
	require.NoError(t, err)
	write := ToolSetReleaseWrite{
		CloneLatestDraft:     &ToolSetGenerationVersion{Generation: first.Generation, Revision: first.Revision},
		DraftOpenAPISnapshot: snapshotContentForDatabaseTest("a"),
	}

	// Another editor creates and publishes a new definition while refresh
	// prepares a snapshot from the first generation. The draft slot is free
	// again, but cloning its old definition must conflict.
	newDefinition := first.EncryptedDefinition
	newDefinition.Data = "ZWRpdGVk"
	newer, err := db.WriteToolSetRelease(ctx, parent.Id, ToolSetReleaseWrite{
		NewDraftDefinition: &newDefinition,
		Publish:            true,
	})
	require.NoError(t, err)
	drainChanges(t, ctx, s, ResourceChangeKindToolSet)
	_, err = db.WriteToolSetRelease(ctx, parent.Id, write)
	require.ErrorIs(t, err, ErrToolSetGenerationRevisionConflict)
	_, err = db.GetToolSetGenerationByState(ctx, parent.Id, toolsetschema.ToolSetReleaseStateDraft)
	require.ErrorIs(t, err, ErrNotFound)
	require.Empty(t, drainChanges(t, ctx, s, ResourceChangeKindToolSet))

	// A caller with the right generation but a different revision also
	// cannot attach a prepared snapshot.
	latest := newer.Generation
	write.CloneLatestDraft = &ToolSetGenerationVersion{Generation: latest.Generation, Revision: latest.Revision + 1}
	_, err = db.WriteToolSetRelease(ctx, parent.Id, write)
	require.ErrorIs(t, err, ErrToolSetGenerationRevisionConflict)

	// Cloning from the observed latest revision stores the source definition
	// and the prepared snapshot together without changing the primary.
	write.CloneLatestDraft.Revision = latest.Revision
	cloned, err := db.WriteToolSetRelease(ctx, parent.Id, write)
	require.NoError(t, err)
	created := cloned.Generation
	require.Equal(t, latest.Generation+1, created.Generation)
	require.Equal(t, uint64(1), created.Revision)
	require.Equal(t, toolsetschema.ToolSetReleaseStateDraft, created.State)
	require.Equal(t, newDefinition, created.EncryptedDefinition)
	stored, err := db.GetToolSetOpenAPISnapshot(ctx, parent.Id, created.Generation)
	require.NoError(t, err)
	requireStoredOpenAPISnapshot(t, cloned.OpenAPISnapshot, stored)
	require.Equal(t, *write.DraftOpenAPISnapshot, stored.ToolSetOpenAPISnapshotContent)
	require.Equal(t, created.Revision, stored.GenerationRevision)
	primary, err := db.GetToolSetGenerationByState(ctx, parent.Id, toolsetschema.ToolSetReleaseStatePrimary)
	require.NoError(t, err)
	require.Equal(t, latest.Generation, primary.Generation)

	// An open draft cannot be cloned even when its observed version matches.
	write.CloneLatestDraft = &ToolSetGenerationVersion{Generation: created.Generation, Revision: created.Revision}
	_, err = db.WriteToolSetRelease(ctx, parent.Id, write)
	require.ErrorIs(t, err, ErrToolSetGenerationRevisionConflict)
}

// TestToolSetOpenAPISnapshotConcurrentWrites verifies that different source
// content admitted at the same draft revision has only one winner.
func TestToolSetOpenAPISnapshotConcurrentWrites(t *testing.T) {
	ctx, db, parent, draft := toolSetGenerationForDatabaseTest(t)
	start := make(chan struct{})
	type outcome struct {
		result *ToolSetReleaseResult
		err    error
	}
	results := make(chan outcome, 2)
	for _, digit := range []string{"a", "b"} {
		content := snapshotContentForDatabaseTest(digit)
		go func() {
			<-start
			result, err := db.WriteToolSetRelease(ctx, parent.Id, ToolSetReleaseWrite{
				DraftGeneration: draft.Generation, DraftRevision: draft.Revision, DraftOpenAPISnapshot: content,
			})
			results <- outcome{result, err}
		}()
	}

	// Release both writers together. One commits and the other sees a conflict.
	close(start)
	var winner *ToolSetOpenAPISnapshot
	for range 2 {
		result := <-results
		if result.err != nil {
			require.ErrorIs(t, result.err, ErrToolSetGenerationRevisionConflict)
			continue
		}
		require.Nil(t, winner)
		winner = result.result.OpenAPISnapshot
	}
	require.NotNil(t, winner)
	require.Equal(t, draft.Revision+1, winner.GenerationRevision)
	stored, err := db.GetToolSetOpenAPISnapshot(ctx, parent.Id, draft.Generation)
	require.NoError(t, err)
	requireStoredOpenAPISnapshot(t, winner, stored)
}

// TestToolSetOpenAPISnapshotRotationAndDeletion exercises namespace key
// rotation and visibility through both sides of the generation ownership.
func TestToolSetOpenAPISnapshotRotationAndDeletion(t *testing.T) {
	ctx, db, parent, draft := toolSetGenerationForDatabaseTest(t)
	s := db.(*service)
	content := snapshotContentForDatabaseTest("a")
	write := ToolSetReleaseWrite{DraftGeneration: draft.Generation, DraftRevision: draft.Revision, DraftOpenAPISnapshot: content}
	first, err := db.WriteToolSetRelease(ctx, parent.Id, write)
	require.NoError(t, err)
	write.DraftRevision = first.Generation.Revision
	drainChanges(t, ctx, s, ResourceChangeKindToolSet)

	// Rotation finds the snapshot by composite key under the parent's namespace
	// and writes only encryption fields.
	target := setNamespaceTargetKeyForTest(t, ctx, db, parent.Namespace)
	rotationCtx := apctx.WithFixedClock(ctx, apctx.GetClock(ctx).Now().Add(time.Minute))
	require.Len(t, rotateTableForTest(t, rotationCtx, db, ToolSetOpenAPISnapshotsTable), 1)
	rotated, err := db.GetToolSetOpenAPISnapshot(ctx, parent.Id, draft.Generation)
	require.NoError(t, err)
	require.Equal(t, target, rotated.EncryptedSnapshot.ID)
	require.Equal(t, content.Digest, rotated.Digest)
	require.Equal(t, first.Generation.Revision, rotated.GenerationRevision)
	require.True(t, first.OpenAPISnapshot.UpdatedAt.Equal(rotated.UpdatedAt))
	require.NotNil(t, rotated.EncryptedAt)
	require.True(t, apctx.GetClock(rotationCtx).Now().Equal(*rotated.EncryptedAt))
	require.Empty(t, drainChanges(t, ctx, s, ResourceChangeKindToolSet))

	// A retired generation hides the artifact while retaining the row until
	// hard deletion. A new draft owns a different artifact.
	where := sq.Eq{"tool_set_id": parent.Id, "generation": draft.Generation}
	_, err = s.sq.Update(ToolSetGenerationsTable).Set("deleted_at", apctx.GetClock(ctx).Now()).Where(where).RunWith(s.db).ExecContext(ctx)
	require.NoError(t, err)
	_, err = db.GetToolSetOpenAPISnapshot(ctx, parent.Id, draft.Generation)
	require.ErrorIs(t, err, ErrNotFound)
	_, err = db.WriteToolSetRelease(ctx, parent.Id, write)
	require.ErrorIs(t, err, ErrNotFound)
	next, err := db.WriteToolSetRelease(ctx, parent.Id, ToolSetReleaseWrite{
		NewDraftDefinition: &draft.EncryptedDefinition, DraftOpenAPISnapshot: snapshotContentForDatabaseTest("b"),
	})
	require.NoError(t, err)

	// Hard-deleting the first generation cascades only to its own artifact.
	_, err = s.sq.Delete(ToolSetGenerationsTable).Where(where).RunWith(s.db).ExecContext(ctx)
	require.NoError(t, err)
	var count int
	require.NoError(t, s.sq.Select("COUNT(*)").From(ToolSetOpenAPISnapshotsTable).Where(where).RunWith(s.db).QueryRowContext(ctx).Scan(&count))
	require.Zero(t, count)
	stored, err := db.GetToolSetOpenAPISnapshot(ctx, parent.Id, next.Generation.Generation)
	require.NoError(t, err)
	requireStoredOpenAPISnapshot(t, next.OpenAPISnapshot, stored)

	// Soft-deleting the ToolSet hides the remaining artifact and rejects edits.
	require.NoError(t, db.DeleteToolSet(ctx, parent.Id))
	_, err = db.GetToolSetOpenAPISnapshot(ctx, parent.Id, next.Generation.Generation)
	require.ErrorIs(t, err, ErrNotFound)
	_, err = db.WriteToolSetRelease(ctx, parent.Id, ToolSetReleaseWrite{
		DraftGeneration: next.Generation.Generation, DraftRevision: next.Generation.Revision, DraftOpenAPISnapshot: content,
	})
	require.ErrorIs(t, err, ErrNotFound)
}

// TestToolSetOpenAPISnapshotPublicationRollback checks that a failure after
// writing the candidate retains the prior snapshot and release state.
func TestToolSetOpenAPISnapshotPublicationRollback(t *testing.T) {
	ctx, db, parent, primary := toolSetGenerationForDatabaseTest(t)
	_, err := db.PublishToolSetGeneration(ctx, parent.Id, primary.Generation, primary.Revision)
	require.NoError(t, err)
	prior, err := db.WriteToolSetRelease(ctx, parent.Id, ToolSetReleaseWrite{
		NewDraftDefinition: &primary.EncryptedDefinition, DraftOpenAPISnapshot: snapshotContentForDatabaseTest("a"),
	})
	require.NoError(t, err)
	s := db.(*service)
	drainChanges(t, ctx, s, ResourceChangeKindToolSet)

	// Reject the promotion after the snapshot write and the former primary's
	// demotion run in the same transaction.
	statements := []string{`CREATE TRIGGER reject_snapshot_publication BEFORE UPDATE OF state ON tool_set_generations
		WHEN NEW.generation = 2 AND NEW.state = 'primary'
		BEGIN SELECT RAISE(ABORT, 'test snapshot publication failure'); END`}
	if s.cfg.GetProvider() == config.DatabaseProviderPostgres {
		statements = []string{
			`CREATE FUNCTION reject_snapshot_publication() RETURNS trigger LANGUAGE plpgsql AS $$
			BEGIN
				IF NEW.generation = 2 AND NEW.state = 'primary' THEN
					RAISE EXCEPTION 'test snapshot publication failure';
				END IF;
				RETURN NEW;
			END; $$`,
			`CREATE TRIGGER reject_snapshot_publication BEFORE UPDATE OF state ON tool_set_generations
			FOR EACH ROW EXECUTE FUNCTION reject_snapshot_publication()`,
		}
	}
	for _, statement := range statements {
		_, err = s.db.ExecContext(ctx, statement)
		require.NoError(t, err)
	}
	later := apctx.WithFixedClock(ctx, apctx.GetClock(ctx).Now().Add(time.Hour))
	result, err := db.WriteToolSetRelease(later, parent.Id, ToolSetReleaseWrite{
		DraftGeneration:      prior.Generation.Generation,
		DraftRevision:        prior.Generation.Revision,
		DraftOpenAPISnapshot: snapshotContentForDatabaseTest("b"),
		Publish:              true,
	})
	require.ErrorContains(t, err, "test snapshot publication failure")
	require.Nil(t, result)

	// Rollback restores the old ciphertext and revision together and does not
	// announce a resource change.
	stored, err := db.GetToolSetOpenAPISnapshot(ctx, parent.Id, prior.Generation.Generation)
	require.NoError(t, err)
	requireStoredOpenAPISnapshot(t, prior.OpenAPISnapshot, stored)
	draft, err := db.GetToolSetGenerationByState(ctx, parent.Id, toolsetschema.ToolSetReleaseStateDraft)
	require.NoError(t, err)
	require.Equal(t, prior.Generation.Revision, draft.Revision)
	current, err := db.GetToolSetGenerationByState(ctx, parent.Id, toolsetschema.ToolSetReleaseStatePrimary)
	require.NoError(t, err)
	require.Equal(t, primary.Generation, current.Generation)
	require.Empty(t, drainChanges(t, ctx, s, ResourceChangeKindToolSet))
}

// TestToolSetOpenAPISnapshotRejectsInvalidWrites keeps invalid content out of
// the transaction and leaves an existing draft unchanged.
func TestToolSetOpenAPISnapshotRejectsInvalidWrites(t *testing.T) {
	ctx, db, parent, draft := toolSetGenerationForDatabaseTest(t)
	for _, fixture := range []struct {
		name   string
		change func(*ToolSetReleaseWrite)
	}{
		{"missing generation", func(w *ToolSetReleaseWrite) { w.DraftGeneration = 0 }},
		{"missing revision", func(w *ToolSetReleaseWrite) { w.DraftRevision = 0 }},
		{"missing ciphertext", func(w *ToolSetReleaseWrite) { w.DraftOpenAPISnapshot.EncryptedSnapshot.Data = "" }},
		{"uppercase digest", func(w *ToolSetReleaseWrite) { w.DraftOpenAPISnapshot.Digest = strings.Repeat("A", 64) }},
		{"nonhex digest", func(w *ToolSetReleaseWrite) { w.DraftOpenAPISnapshot.Digest = strings.Repeat("x", 64) }},
		{"short digest", func(w *ToolSetReleaseWrite) { w.DraftOpenAPISnapshot.Digest = "aaaa" }},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			// Change one field of an otherwise valid attachment.
			write := ToolSetReleaseWrite{
				DraftGeneration: draft.Generation, DraftRevision: draft.Revision, DraftOpenAPISnapshot: snapshotContentForDatabaseTest("a"),
			}
			fixture.change(&write)
			_, err := db.WriteToolSetRelease(ctx, parent.Id, write)
			require.Error(t, err)
		})
	}

	// Rejected candidates never attach a snapshot or advance the draft revision.
	_, err := db.GetToolSetOpenAPISnapshot(ctx, parent.Id, draft.Generation)
	require.ErrorIs(t, err, ErrNotFound)
	stored, err := db.GetToolSetGeneration(ctx, parent.Id, draft.Generation)
	require.NoError(t, err)
	require.Equal(t, draft.Revision, stored.Revision)
}
