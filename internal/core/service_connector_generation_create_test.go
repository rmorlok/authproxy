package core

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/golang/mock/gomock"
	"github.com/rmorlok/authproxy/internal/apctx"
	"github.com/rmorlok/authproxy/internal/apid"
	"github.com/rmorlok/authproxy/internal/core/mock"
	"github.com/rmorlok/authproxy/internal/database"
	"github.com/rmorlok/authproxy/internal/encfield"
	scommon "github.com/rmorlok/authproxy/internal/schema/common"
	cschema "github.com/rmorlok/authproxy/internal/schema/resources/connectors"
	"github.com/rmorlok/authproxy/internal/schema/resources/meta"
	"github.com/stretchr/testify/require"
)

// connectorResourceForMock builds a generation whose release determines the
// mock connector's lifecycle unless the fixture supplies an explicit status.
func connectorResourceForMock(
	id apid.ID,
	generation uint64,
	generationState database.ConnectorGenerationState,
	labels map[string]string,
	definition cschema.ConnectorDefinition,
) *cschema.Connector {
	return &cschema.Connector{
		TypeMeta: meta.NewTypeMeta(cschema.ConnectorKind),
		Metadata: meta.ObjectMeta{
			ID:         id.String(),
			Namespace:  "root",
			Generation: generation,
			Labels:     labels,
		},
		Spec: cschema.ConnectorSpec{
			Release:    cschema.ConnectorReleaseSpec{DesiredState: cschema.ConnectorReleaseState(generationState)},
			Definition: definition,
		},
	}
}

// activeConnectorDraftForMock represents a draft alongside an existing primary.
// The primary keeps the connector active even when reading the draft directly.
func activeConnectorDraftForMock(
	id apid.ID,
	generation uint64,
	labels map[string]string,
	definition cschema.ConnectorDefinition,
) *cschema.Connector {
	draft := connectorResourceForMock(id, generation, database.ConnectorGenerationStateDraft, labels, definition)
	draft.Status = &cschema.ConnectorStatus{
		State:   cschema.ConnectorStateActive,
		Release: cschema.ConnectorReleaseStatus{State: cschema.ConnectorReleaseStateDraft},
	}
	return draft
}

func TestCreateConnector(t *testing.T) {
	t.Run("success", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		s, db, _, _, _, e := FullMockService(t, ctrl)

		fixedId := apid.MustParse("cxr_testaaaaaaaaaaaa")
		ctx := apctx.WithFixedIdGenerator(context.Background(), fixedId)

		definition := &cschema.ConnectorDefinition{
			DisplayName: "New Connector",
			Description: "A new connector",
		}
		labels := map[string]string{"env": "test"}

		// Build step encrypts the definition
		e.EXPECT().
			EncryptStringForEntity(gomock.Any(), gomock.Any(), gomock.Any()).
			Return(encfield.EncryptedField{ID: "dek_test", Data: "encrypted-def"}, nil)

		// Upsert is called
		db.EXPECT().
			UpsertConnectorGeneration(gomock.Any(), gomock.Any()).
			Return(nil)

		// Re-fetch after upsert
		mock.MockConnectorRetrival(ctx, db, e, connectorResourceForMock(fixedId, 1, database.ConnectorGenerationStateDraft, labels, cschema.ConnectorDefinition{
			DisplayName: "New Connector",
			Description: "A new connector",
		}))

		resource := cschema.NewConnector()
		resource.Metadata.Namespace = "root"
		resource.Metadata.Labels = labels
		resource.Spec.Definition = *definition

		result, err := s.CreateConnector(ctx, resource)
		require.NoError(t, err)
		// The first unpublished generation makes its logical connector a draft.
		require.Equal(t, fixedId, result.GetId())
		require.Equal(t, uint64(1), result.GetGeneration())
		require.Equal(t, database.ConnectorStateDraft, result.GetState())
		require.Equal(t, database.ConnectorGenerationStateDraft, result.GetGenerationState())
		require.Equal(t, "test", result.GetLabels()["env"])
	})

	t.Run("upsert error", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		s, db, _, _, _, e := FullMockService(t, ctrl)

		fixedId := apid.MustParse("cxr_testbbbbbbbbbbbb")
		ctx := apctx.WithFixedIdGenerator(context.Background(), fixedId)

		definition := &cschema.ConnectorDefinition{
			DisplayName: "Test",
		}

		e.EXPECT().
			EncryptStringForEntity(gomock.Any(), gomock.Any(), gomock.Any()).
			Return(encfield.EncryptedField{ID: "dek_test", Data: "encrypted-def"}, nil)

		db.EXPECT().
			UpsertConnectorGeneration(gomock.Any(), gomock.Any()).
			Return(errors.New("db write failed"))

		resource := cschema.NewConnector()
		resource.Metadata.Namespace = "root"
		resource.Spec.Definition = *definition

		_, err := s.CreateConnector(ctx, resource)
		require.Error(t, err)
		require.Contains(t, err.Error(), "failed to upsert connector generation")
	})
}

// TestCreateConnectorValidationErrors preserves cancellation for both creation
// entry points and reserves invalid-argument classification for authored errors.
func TestCreateConnectorValidationErrors(t *testing.T) {
	for _, generation := range []bool{false, true} {
		name := "connector"
		if generation {
			name = "generation"
		}
		t.Run(name, func(t *testing.T) {
			for _, tt := range []struct {
				name       string
				javascript string
				canceled   bool
				wantErr    error
			}{
				{name: "canceled without javascript", canceled: true, wantErr: context.Canceled},
				{name: "canceled javascript validation", javascript: "for (;;) {} // private source", canceled: true, wantErr: context.Canceled},
				{name: "deadline during javascript validation", javascript: "for (;;) {} // private source", wantErr: context.DeadlineExceeded},
				{name: "invalid javascript", javascript: "function ( // private source", wantErr: ErrInvalidArgument},
			} {
				t.Run(tt.name, func(t *testing.T) {
					// Strict mocks forbid encryption or persistence after validation stops.
					s, _, _, _, _, _ := FullMockService(t, gomock.NewController(t))
					resource := cschema.NewConnector()
					resource.Metadata.Namespace = "root"
					resource.Spec.Definition.Javascript = tt.javascript
					ctx, cancel := context.WithCancel(context.Background())
					if tt.wantErr == context.DeadlineExceeded {
						cancel()
						ctx, cancel = context.WithTimeout(context.Background(), 50*time.Millisecond)
					}
					defer cancel()
					if tt.canceled {
						cancel()
					}

					// Caller cancellation stays distinct from an invalid definition.
					var err error
					if generation {
						_, err = s.CreateConnectorGeneration(ctx, apid.New(apid.PrefixConnector), resource)
					} else {
						_, err = s.CreateConnector(ctx, resource)
					}
					require.ErrorIs(t, err, tt.wantErr)
					if tt.wantErr != ErrInvalidArgument {
						require.Equal(t, tt.wantErr, err)
						require.NotErrorIs(t, err, ErrInvalidArgument)
					} else {
						require.ErrorContains(t, err, "$.spec.definition.javascript")
					}
					require.NotContains(t, err.Error(), "private")
				})
			}
		})
	}
}

func TestUpdateConnectorName(t *testing.T) {
	t.Run("renames without queueing propagation directly", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		// The queue mock has no expectations, so any direct enqueue fails the
		// test: the database records the change and a subscriber propagates it.
		s, db, _, _, _, _ := FullMockService(t, ctrl)
		id := apid.MustParse("cxr_testrename000001")

		db.EXPECT().UpdateConnectorName(gomock.Any(), id, scommon.ResourceName("renamed")).Return(nil)

		require.NoError(t, s.UpdateConnectorName(context.Background(), id, "renamed"))
	})

	t.Run("maps a missing connector to not found", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		s, db, _, _, _, _ := FullMockService(t, ctrl)
		id := apid.MustParse("cxr_testrename000002")

		db.EXPECT().UpdateConnectorName(gomock.Any(), id, scommon.ResourceName("renamed")).Return(database.ErrNotFound)

		require.ErrorIs(t, s.UpdateConnectorName(context.Background(), id, "renamed"), ErrNotFound)
	})
}

func TestCreateDraftConnectorGeneration(t *testing.T) {
	t.Run("success with provided definition", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		s, db, _, _, _, e := FullMockService(t, ctrl)

		id := apid.MustParse("cxr_testcccccccccccc")
		ctx := context.Background()

		// No existing draft
		db.EXPECT().
			GetConnectorGenerationForState(gomock.Any(), id, database.ConnectorGenerationStateDraft).
			Return(nil, database.ErrNotFound)

		// Latest generation is generation 1
		db.EXPECT().
			NewestConnectorGenerationForId(gomock.Any(), id).
			Return(&database.ConnectorWithDefinition{
				Id:              id,
				Generation:      1,
				Namespace:       "root",
				State:           database.ConnectorStateActive,
				GenerationState: database.ConnectorGenerationStatePrimary,
				Labels:          map[string]string{"type": "test"},
			}, nil)

		// Build encrypts
		e.EXPECT().
			EncryptStringForEntity(gomock.Any(), gomock.Any(), gomock.Any()).
			Return(encfield.EncryptedField{ID: "dek_test", Data: "encrypted-def"}, nil)

		// Upsert
		db.EXPECT().
			UpsertConnectorGeneration(gomock.Any(), gomock.Any()).
			Return(nil)

		// The newly created draft shares the lifecycle of its existing primary.
		newLabels := map[string]string{"env": "staging"}
		definition := &cschema.ConnectorDefinition{
			DisplayName: "Updated Def",
		}
		mock.MockConnectorRetrival(ctx, db, e, activeConnectorDraftForMock(id, 2, newLabels, *definition))

		result, err := s.CreateDraftConnectorGeneration(ctx, id, definition, newLabels, nil)
		require.NoError(t, err)
		require.Equal(t, id, result.GetId())
		require.Equal(t, uint64(2), result.GetGeneration())
		require.Equal(t, database.ConnectorStateActive, result.GetState())
		require.Equal(t, database.ConnectorGenerationStateDraft, result.GetGenerationState())
	})

	t.Run("success with nil definition clones latest", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		s, db, _, _, _, e := FullMockService(t, ctrl)

		id := apid.MustParse("cxr_testdddddddddddd")
		ctx := context.Background()
		encryptedDef := encfield.EncryptedField{ID: "dek_test", Data: "latest-encrypted-def"}

		// No existing draft
		db.EXPECT().
			GetConnectorGenerationForState(gomock.Any(), id, database.ConnectorGenerationStateDraft).
			Return(nil, database.ErrNotFound)

		latestDef := &cschema.ConnectorDefinition{
			DisplayName: "Latest Connector",
		}

		// Latest generation
		db.EXPECT().
			NewestConnectorGenerationForId(gomock.Any(), id).
			Return(&database.ConnectorWithDefinition{
				Id:                  id,
				Generation:          3,
				Namespace:           "root.child",
				State:               database.ConnectorStateActive,
				GenerationState:     database.ConnectorGenerationStatePrimary,
				Labels:              map[string]string{"type": "original"},
				EncryptedDefinition: encryptedDef,
			}, nil)

		// Decrypt latest definition
		latestDefJson, _ := json.Marshal(latestDef)
		e.EXPECT().
			DecryptString(gomock.Any(), encryptedDef).
			Return(string(latestDefJson), nil)

		// Build encrypts the new generation
		e.EXPECT().
			EncryptStringForEntity(gomock.Any(), gomock.Any(), gomock.Any()).
			Return(encfield.EncryptedField{ID: "dek_test", Data: "new-encrypted-def"}, nil)

		// Upsert
		db.EXPECT().
			UpsertConnectorGeneration(gomock.Any(), gomock.Any()).
			Return(nil)

		// Cloning the primary adds a draft without changing the connector lifecycle.
		mock.MockConnectorRetrival(ctx, db, e, activeConnectorDraftForMock(id, 4, map[string]string{"type": "original"}, *latestDef))

		result, err := s.CreateDraftConnectorGeneration(ctx, id, nil, nil, nil)
		require.NoError(t, err)
		require.Equal(t, id, result.GetId())
		require.Equal(t, uint64(4), result.GetGeneration())
		require.Equal(t, database.ConnectorStateActive, result.GetState())
		require.Equal(t, database.ConnectorGenerationStateDraft, result.GetGenerationState())
		require.Equal(t, "Latest Connector", result.GetDefinition().DisplayName)
		require.Equal(t, "original", result.GetLabels()["type"])
	})

	t.Run("draft already exists", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		s, db, _, _, _, _ := FullMockService(t, ctrl)

		id := apid.MustParse("cxr_testeeeeeeeeeeee")
		ctx := context.Background()

		db.EXPECT().
			GetConnectorGenerationForState(gomock.Any(), id, database.ConnectorGenerationStateDraft).
			Return(&database.ConnectorWithDefinition{
				Id:              id,
				Generation:      2,
				State:           database.ConnectorStateActive,
				GenerationState: database.ConnectorGenerationStateDraft,
			}, nil)

		_, err := s.CreateDraftConnectorGeneration(ctx, id, nil, nil, nil)
		require.Error(t, err)
		require.ErrorIs(t, err, ErrDraftAlreadyExists)
	})

	t.Run("connector not found", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		s, db, _, _, _, _ := FullMockService(t, ctrl)

		id := apid.MustParse("cxr_testffffffffffff")
		ctx := context.Background()

		// No draft
		db.EXPECT().
			GetConnectorGenerationForState(gomock.Any(), id, database.ConnectorGenerationStateDraft).
			Return(nil, database.ErrNotFound)

		// No generations at all
		db.EXPECT().
			NewestConnectorGenerationForId(gomock.Any(), id).
			Return(nil, database.ErrNotFound)

		_, err := s.CreateDraftConnectorGeneration(ctx, id, nil, nil, nil)
		require.Error(t, err)
		require.ErrorIs(t, err, ErrNotFound)
	})

	t.Run("db error checking for draft", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		s, db, _, _, _, _ := FullMockService(t, ctrl)

		id := apid.New(apid.PrefixActor)
		ctx := context.Background()

		db.EXPECT().
			GetConnectorGenerationForState(gomock.Any(), id, database.ConnectorGenerationStateDraft).
			Return(nil, errors.New("connection refused"))

		_, err := s.CreateDraftConnectorGeneration(ctx, id, nil, nil, nil)
		require.Error(t, err)
		require.Contains(t, err.Error(), "failed to check for existing draft")
	})

	t.Run("db error getting newest generation", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		s, db, _, _, _, _ := FullMockService(t, ctrl)

		id := apid.New(apid.PrefixActor)
		ctx := context.Background()

		db.EXPECT().
			GetConnectorGenerationForState(gomock.Any(), id, database.ConnectorGenerationStateDraft).
			Return(nil, database.ErrNotFound)

		db.EXPECT().
			NewestConnectorGenerationForId(gomock.Any(), id).
			Return(nil, errors.New("timeout"))

		_, err := s.CreateDraftConnectorGeneration(ctx, id, nil, nil, nil)
		require.Error(t, err)
		require.Contains(t, err.Error(), "failed to get latest connector generation")
	})

	t.Run("upsert error", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		s, db, _, _, _, e := FullMockService(t, ctrl)

		id := apid.New(apid.PrefixActor)
		ctx := context.Background()

		db.EXPECT().
			GetConnectorGenerationForState(gomock.Any(), id, database.ConnectorGenerationStateDraft).
			Return(nil, database.ErrNotFound)

		db.EXPECT().
			NewestConnectorGenerationForId(gomock.Any(), id).
			Return(&database.ConnectorWithDefinition{
				Id:              id,
				Generation:      1,
				Namespace:       "root",
				State:           database.ConnectorStateActive,
				GenerationState: database.ConnectorGenerationStatePrimary,
			}, nil)

		e.EXPECT().
			EncryptStringForEntity(gomock.Any(), gomock.Any(), gomock.Any()).
			Return(encfield.EncryptedField{ID: "dek_test", Data: "encrypted"}, nil)

		db.EXPECT().
			UpsertConnectorGeneration(gomock.Any(), gomock.Any()).
			Return(errors.New("constraint violation"))

		_, err := s.CreateDraftConnectorGeneration(ctx, id, &cschema.ConnectorDefinition{DisplayName: "Test"}, nil, nil)
		require.Error(t, err)
		require.Contains(t, err.Error(), "failed to upsert connector generation")
	})
}
