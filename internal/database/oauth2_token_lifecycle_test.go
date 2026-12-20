package database

import (
	"context"
	"database/sql"
	"testing"
	"time"

	sq "github.com/Masterminds/squirrel"
	"github.com/rmorlok/authproxy/internal/apctx"
	"github.com/rmorlok/authproxy/internal/apid"
	"github.com/rmorlok/authproxy/internal/encfield"
	"github.com/rmorlok/authproxy/internal/sqlh"
	"github.com/stretchr/testify/require"
)

// insertOAuth2TokenForTest persists a token with opaque fixture data and, for a
// refresh, links it back to the previous token.
func insertOAuth2TokenForTest(ctx context.Context, db DB, connectionId apid.ID, refreshedFrom *apid.ID) (*OAuth2Token, error) {
	return db.InsertOAuth2Token(ctx, connectionId, refreshedFrom,
		encfield.EncryptedField{ID: "dek_test", Data: "encryptedRefreshToken"},
		encfield.EncryptedField{ID: "dek_test", Data: "encryptedAccessToken"},
		nil, OAuth2RefreshTokenExpiry{}, "", "", nil)
}

// TestConnectionOAuth2TokenRetention checks timestamps and purge behavior
// through rotation, deletion, and a late provider revocation.
func TestConnectionOAuth2TokenRetention(t *testing.T) {
	_, db, rawDB := MustApplyBlankTestDbConfigRaw(t, nil)
	s := db.(*service)
	start := time.Date(2026, time.December, 1, 12, 0, 0, 123456789, time.UTC)
	ctx := apctx.WithFixedClock(context.Background(), start)
	connection := standaloneToolConnectionForTest(t, ctx, db, "root")
	other := standaloneToolConnectionForTest(t, ctx, db, "root")

	// Persist tokens on two live connections and compare the first write's
	// returned timestamp with a read on providers with different precision.
	first, err := insertOAuth2TokenForTest(ctx, db, connection.Id, nil)
	require.NoError(t, err)
	got, err := db.GetOAuth2Token(ctx, connection.Id)
	require.NoError(t, err)
	require.True(t, first.CreatedAt.Equal(got.CreatedAt))
	unrelated, err := insertOAuth2TokenForTest(ctx, db, other.Id, nil)
	require.NoError(t, err)

	// Refreshing retires the first token. Deleting the parent a day later
	// retires the replacement, and late revocation preserves that timestamp.
	refreshedAt := start.Truncate(time.Second).Add(24 * time.Hour)
	current, err := insertOAuth2TokenForTest(apctx.WithFixedClock(ctx, refreshedAt), db, connection.Id, &first.Id)
	require.NoError(t, err)
	deletedAt := refreshedAt.Add(24 * time.Hour)
	require.NoError(t, db.DeleteConnection(apctx.WithFixedClock(ctx, deletedAt), connection.Id))
	lateCtx := apctx.WithFixedClock(ctx, deletedAt.Add(time.Hour))
	require.NoError(t, db.DeleteOAuth2Token(lateCtx, current.Id))
	_, err = db.GetOAuth2Token(ctx, connection.Id)
	require.ErrorIs(t, err, ErrNotFound)

	tokenDeletedAt := func(id apid.ID) (time.Time, error) {
		var at time.Time
		err := s.sq.Select("deleted_at").
			From(OAuth2TokensTable).
			Where(sq.Eq{"id": id}).
			RunWith(rawDB).
			QueryRowContext(ctx).
			Scan(&at)
		return at, err
	}
	firstDeletedAt, err := tokenDeletedAt(first.Id)
	require.NoError(t, err)
	require.True(t, refreshedAt.Equal(firstDeletedAt))
	currentDeletedAt, err := tokenDeletedAt(current.Id)
	require.NoError(t, err)
	require.True(t, deletedAt.Equal(currentDeletedAt))

	// Sweep between the two timestamps, then after the connection deletion.
	purged, err := db.PurgeSoftDeletedRecords(ctx, refreshedAt.Add(time.Hour))
	require.NoError(t, err)
	require.EqualValues(t, 1, purged)
	_, err = tokenDeletedAt(first.Id)
	require.ErrorIs(t, err, sql.ErrNoRows)
	_, err = tokenDeletedAt(current.Id)
	require.NoError(t, err)

	purged, err = db.PurgeSoftDeletedRecords(ctx, deletedAt.Add(time.Hour))
	require.NoError(t, err)
	require.EqualValues(t, 2, purged)
	_, err = db.GetConnection(ctx, connection.Id)
	require.ErrorIs(t, err, ErrNotFound)
	remaining, err := db.GetOAuth2Token(ctx, other.Id)
	require.NoError(t, err)
	require.Equal(t, unrelated.Id, remaining.Id)

	// A stale refresh after the parent has been purged cannot recreate a row.
	_, err = insertOAuth2TokenForTest(ctx, db, connection.Id, &current.Id)
	require.ErrorIs(t, err, ErrNotFound)
	require.Equal(t, 1, sqlh.MustCount(rawDB, "SELECT COUNT(*) FROM oauth2_tokens"))
}

// TestOAuth2TokenRefreshWaitsForConnectionDeletion overlaps a refresh with a
// deleting parent, then verifies that deletion leaves only the retired token.
func TestOAuth2TokenRefreshWaitsForConnectionDeletion(t *testing.T) {
	_, db, rawDB := MustApplyBlankTestDbConfigRaw(t, nil)
	ctx := context.Background()
	connection := standaloneToolConnectionForTest(t, ctx, db, "root")
	token, err := insertOAuth2TokenForTest(ctx, db, connection.Id, nil)
	require.NoError(t, err)

	// Resume deletion before the waiting refresh can persist its replacement.
	err = writeDuringConnectionDeletion(t, db.(*service), connection.Id, func(ctx context.Context) error {
		_, err := insertOAuth2TokenForTest(ctx, db, connection.Id, &token.Id)
		return err
	})
	require.ErrorIs(t, err, ErrNotFound)
	_, err = db.GetOAuth2Token(ctx, connection.Id)
	require.ErrorIs(t, err, ErrNotFound)
	require.Equal(t, 1, sqlh.MustCount(rawDB, "SELECT COUNT(*) FROM oauth2_tokens"))
}
