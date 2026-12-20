package database

import (
	"context"
	"fmt"
	"testing"
	"time"

	sq "github.com/Masterminds/squirrel"
	"github.com/rmorlok/authproxy/internal/apctx"
	"github.com/rmorlok/authproxy/internal/apid"
	"github.com/rmorlok/authproxy/internal/encfield"
	"github.com/rmorlok/authproxy/internal/migration"
	"github.com/rmorlok/authproxy/internal/sqlh"
	"github.com/rmorlok/authproxy/internal/util"
	"github.com/rmorlok/authproxy/internal/util/pagination"
	"github.com/stretchr/testify/require"
	clock "k8s.io/utils/clock/testing"
)

func TestOAuth2Token_IsAccessTokenExpired(t *testing.T) {
	t.Run("table-driven tests", func(t *testing.T) {
		now := time.Date(2023, time.November, 5, 6, 29, 0, 0, time.UTC)
		clock := clock.NewFakeClock(now)
		ctx := apctx.NewBuilderBackground().WithClock(clock).Build()

		testCases := []struct {
			name               string
			accessTokenExpires *time.Time
			expected           bool
		}{
			{
				name:               "no expiration time",
				accessTokenExpires: nil,
				expected:           false,
			},
			{
				name:               "expires in the past",
				accessTokenExpires: util.ToPtr(now.Add(-1 * time.Hour)),
				expected:           true,
			},
			{
				name:               "expires in the future",
				accessTokenExpires: util.ToPtr(now.Add(1 * time.Hour)),
				expected:           false,
			},
			{
				name:               "expires inside buffer",
				accessTokenExpires: util.ToPtr(now.Add(OAuth2AccessTokenExpiryBuffer - time.Second)),
				expected:           true,
			},
			{
				name:               "expires exactly at buffer",
				accessTokenExpires: util.ToPtr(now.Add(OAuth2AccessTokenExpiryBuffer)),
				expected:           true,
			},
			{
				name:               "expires outside buffer",
				accessTokenExpires: util.ToPtr(now.Add(OAuth2AccessTokenExpiryBuffer + time.Second)),
				expected:           false,
			},
		}

		for _, tc := range testCases {
			t.Run(tc.name, func(t *testing.T) {
				token := &OAuth2Token{
					AccessTokenExpiresAt: tc.accessTokenExpires,
				}
				result := token.IsAccessTokenExpired(ctx)
				require.Equal(t, tc.expected, result)
			})
		}
	})
}

func TestOAuth2Token_Validate(t *testing.T) {
	t.Run("valid token", func(t *testing.T) {
		tok := &OAuth2Token{
			Id:           apid.New(apid.PrefixOAuth2Token),
			ConnectionId: apid.New(apid.PrefixConnection),
		}
		require.NoError(t, tok.Validate())
	})
	t.Run("missing id", func(t *testing.T) {
		tok := &OAuth2Token{
			ConnectionId: apid.New(apid.PrefixConnection),
		}
		require.Error(t, tok.Validate())
	})
	t.Run("wrong prefix on id", func(t *testing.T) {
		tok := &OAuth2Token{
			Id:           apid.New(apid.PrefixActor),
			ConnectionId: apid.New(apid.PrefixConnection),
		}
		require.Error(t, tok.Validate())
	})
	t.Run("wrong prefix on connection id", func(t *testing.T) {
		tok := &OAuth2Token{
			Id:           apid.New(apid.PrefixOAuth2Token),
			ConnectionId: apid.New(apid.PrefixActor),
		}
		require.Error(t, tok.Validate())
	})
	t.Run("wrong prefix on refreshed from id", func(t *testing.T) {
		wrongId := apid.New(apid.PrefixActor)
		tok := &OAuth2Token{
			Id:              apid.New(apid.PrefixOAuth2Token),
			ConnectionId:    apid.New(apid.PrefixConnection),
			RefreshedFromId: &wrongId,
		}
		require.Error(t, tok.Validate())
	})
	t.Run("valid with refreshed from id", func(t *testing.T) {
		refreshId := apid.New(apid.PrefixOAuth2Token)
		tok := &OAuth2Token{
			Id:              apid.New(apid.PrefixOAuth2Token),
			ConnectionId:    apid.New(apid.PrefixConnection),
			RefreshedFromId: &refreshId,
		}
		require.NoError(t, tok.Validate())
	})
	t.Run("wrong prefix on created by actor id", func(t *testing.T) {
		wrongId := apid.New(apid.PrefixConnection)
		tok := &OAuth2Token{
			Id:               apid.New(apid.PrefixOAuth2Token),
			ConnectionId:     apid.New(apid.PrefixConnection),
			CreatedByActorId: &wrongId,
		}
		require.Error(t, tok.Validate())
	})
	t.Run("valid with created by actor id", func(t *testing.T) {
		actorId := apid.New(apid.PrefixActor)
		tok := &OAuth2Token{
			Id:               apid.New(apid.PrefixOAuth2Token),
			ConnectionId:     apid.New(apid.PrefixConnection),
			CreatedByActorId: &actorId,
		}
		require.NoError(t, tok.Validate())
	})
}

func TestOAuth2Tokens(t *testing.T) {
	t.Run("round trip", func(t *testing.T) {
		_, db := MustApplyBlankTestDbConfig(t, nil)
		now := time.Date(1955, time.November, 5, 6, 29, 0, 0, time.UTC)
		ctx := apctx.NewBuilderBackground().WithClock(clock.NewFakeClock(now)).Build()

		connectionId := standaloneToolConnectionForTest(t, ctx, db, "root").Id

		tok, err := db.InsertOAuth2Token(
			ctx,
			connectionId,
			nil,
			encfield.EncryptedField{ID: "dek_test", Data: "encryptedRefreshToken"},
			encfield.EncryptedField{ID: "dek_test", Data: "encryptedAccessToken"},
			nil,
			OAuth2RefreshTokenExpiry{},
			"scope1 scope2",
			"scope1 scope2",
			nil,
		)
		require.NoError(t, err)
		require.NotNil(t, tok)
		require.Equal(t, connectionId, tok.ConnectionId)
		require.Nil(t, tok.RefreshedFromId)
		require.Equal(t, encfield.EncryptedField{ID: "dek_test", Data: "encryptedRefreshToken"}, tok.EncryptedRefreshToken)
		require.Equal(t, encfield.EncryptedField{ID: "dek_test", Data: "encryptedAccessToken"}, tok.EncryptedAccessToken)
		require.Equal(t, now, tok.CreatedAt)

		tok2, err := db.GetOAuth2Token(ctx, connectionId)
		require.NoError(t, err)
		require.NotNil(t, tok2)
		require.Equal(t, connectionId, tok2.ConnectionId)
		require.Nil(t, tok2.RefreshedFromId)
		require.Equal(t, encfield.EncryptedField{ID: "dek_test", Data: "encryptedRefreshToken"}, tok2.EncryptedRefreshToken)
		require.Equal(t, encfield.EncryptedField{ID: "dek_test", Data: "encryptedAccessToken"}, tok2.EncryptedAccessToken)
	})
	t.Run("no tokens", func(t *testing.T) {
		_, db := MustApplyBlankTestDbConfig(t, nil)
		now := time.Date(1955, time.November, 5, 6, 29, 0, 0, time.UTC)
		ctx := apctx.NewBuilderBackground().WithClock(clock.NewFakeClock(now)).Build()

		connectionId1 := standaloneToolConnectionForTest(t, ctx, db, "root").Id
		connectionId2 := standaloneToolConnectionForTest(t, ctx, db, "root").Id

		_, err := db.InsertOAuth2Token(
			ctx,
			connectionId1,
			nil,
			encfield.EncryptedField{ID: "dek_test", Data: "encryptedRefreshToken"},
			encfield.EncryptedField{ID: "dek_test", Data: "encryptedAccessToken"},
			nil,
			OAuth2RefreshTokenExpiry{},
			"scope1 scope2",
			"scope1 scope2",
			nil,
		)
		require.NoError(t, err)

		tok, err := db.GetOAuth2Token(ctx, connectionId2)
		require.ErrorIs(t, err, ErrNotFound)
		require.Nil(t, tok)
	})
	t.Run("replaces previous when tagging previous", func(t *testing.T) {
		_, db := MustApplyBlankTestDbConfig(t, nil)
		now := time.Date(1955, time.November, 5, 6, 29, 0, 0, time.UTC)
		ctx := apctx.NewBuilderBackground().WithClock(clock.NewFakeClock(now)).Build()

		connectionId := standaloneToolConnectionForTest(t, ctx, db, "root").Id

		tok1, err := db.InsertOAuth2Token(
			ctx,
			connectionId,
			nil,
			encfield.EncryptedField{ID: "dek_test", Data: "encryptedRefreshToken"},
			encfield.EncryptedField{ID: "dek_test", Data: "encryptedAccessToken"},
			nil,
			OAuth2RefreshTokenExpiry{},
			"scope1 scope2",
			"scope1 scope2",
			nil,
		)
		require.NoError(t, err)
		require.NotNil(t, tok1)
		require.Equal(t, connectionId, tok1.ConnectionId)
		require.Nil(t, tok1.RefreshedFromId)
		require.Equal(t, encfield.EncryptedField{ID: "dek_test", Data: "encryptedRefreshToken"}, tok1.EncryptedRefreshToken)
		require.Equal(t, encfield.EncryptedField{ID: "dek_test", Data: "encryptedAccessToken"}, tok1.EncryptedAccessToken)
		require.Equal(t, now, tok1.CreatedAt)

		tok2, err := db.InsertOAuth2Token(
			ctx,
			connectionId,
			&tok1.Id,
			encfield.EncryptedField{ID: "dek_test", Data: "encryptedRefreshToken2"},
			encfield.EncryptedField{ID: "dek_test", Data: "encryptedAccessToken2"},
			nil,
			OAuth2RefreshTokenExpiry{},
			"scope1 scope2",
			"scope1 scope2",
			nil,
		)
		require.NoError(t, err)
		require.NotNil(t, tok2)
		require.Equal(t, connectionId, tok2.ConnectionId)
		require.Equal(t, &tok1.Id, tok2.RefreshedFromId)
		require.Equal(t, encfield.EncryptedField{ID: "dek_test", Data: "encryptedRefreshToken2"}, tok2.EncryptedRefreshToken)
		require.Equal(t, encfield.EncryptedField{ID: "dek_test", Data: "encryptedAccessToken2"}, tok2.EncryptedAccessToken)
		require.Equal(t, now, tok2.CreatedAt)

		tok3, err := db.GetOAuth2Token(ctx, connectionId)
		require.NoError(t, err)
		require.NotNil(t, tok2)
		require.Equal(t, connectionId, tok3.ConnectionId)
		require.Equal(t, &tok1.Id, tok2.RefreshedFromId)
		require.Equal(t, encfield.EncryptedField{ID: "dek_test", Data: "encryptedRefreshToken2"}, tok2.EncryptedRefreshToken)
		require.Equal(t, encfield.EncryptedField{ID: "dek_test", Data: "encryptedAccessToken2"}, tok2.EncryptedAccessToken)
	})
	t.Run("replaces previous when not tagging previous", func(t *testing.T) {
		_, db := MustApplyBlankTestDbConfig(t, nil)
		now := time.Date(1955, time.November, 5, 6, 29, 0, 0, time.UTC)
		ctx := apctx.NewBuilderBackground().WithClock(clock.NewFakeClock(now)).Build()

		connectionId := standaloneToolConnectionForTest(t, ctx, db, "root").Id

		tok1, err := db.InsertOAuth2Token(
			ctx,
			connectionId,
			nil,
			encfield.EncryptedField{ID: "dek_test", Data: "encryptedRefreshToken"},
			encfield.EncryptedField{ID: "dek_test", Data: "encryptedAccessToken"},
			nil,
			OAuth2RefreshTokenExpiry{},
			"scope1 scope2",
			"scope1 scope2",
			nil,
		)
		require.NoError(t, err)
		require.NotNil(t, tok1)
		require.Equal(t, connectionId, tok1.ConnectionId)
		require.Nil(t, tok1.RefreshedFromId)
		require.Equal(t, encfield.EncryptedField{ID: "dek_test", Data: "encryptedRefreshToken"}, tok1.EncryptedRefreshToken)
		require.Equal(t, encfield.EncryptedField{ID: "dek_test", Data: "encryptedAccessToken"}, tok1.EncryptedAccessToken)
		require.Equal(t, now, tok1.CreatedAt)

		tok2, err := db.InsertOAuth2Token(
			ctx,
			connectionId,
			nil, // not tagging previous
			encfield.EncryptedField{ID: "dek_test", Data: "encryptedRefreshToken2"},
			encfield.EncryptedField{ID: "dek_test", Data: "encryptedAccessToken2"},
			nil,
			OAuth2RefreshTokenExpiry{},
			"scope1 scope2",
			"scope1 scope2",
			nil,
		)
		require.NoError(t, err)
		require.NotNil(t, tok2)
		require.Equal(t, connectionId, tok2.ConnectionId)
		require.Nil(t, tok2.RefreshedFromId)
		require.Equal(t, encfield.EncryptedField{ID: "dek_test", Data: "encryptedRefreshToken2"}, tok2.EncryptedRefreshToken)
		require.Equal(t, encfield.EncryptedField{ID: "dek_test", Data: "encryptedAccessToken2"}, tok2.EncryptedAccessToken)
		require.Equal(t, now, tok2.CreatedAt)

		tok3, err := db.GetOAuth2Token(ctx, connectionId)
		require.NoError(t, err)
		require.NotNil(t, tok2)
		require.Equal(t, connectionId, tok3.ConnectionId)
		require.Nil(t, tok2.RefreshedFromId)
		require.Equal(t, encfield.EncryptedField{ID: "dek_test", Data: "encryptedRefreshToken2"}, tok2.EncryptedRefreshToken)
		require.Equal(t, encfield.EncryptedField{ID: "dek_test", Data: "encryptedAccessToken2"}, tok2.EncryptedAccessToken)
	})
	t.Run("persists created by actor id", func(t *testing.T) {
		_, db := MustApplyBlankTestDbConfig(t, nil)
		now := time.Date(1955, time.November, 5, 6, 29, 0, 0, time.UTC)
		ctx := apctx.NewBuilderBackground().WithClock(clock.NewFakeClock(now)).Build()

		connectionId := standaloneToolConnectionForTest(t, ctx, db, "root").Id
		actorId := apid.New(apid.PrefixActor)

		tok, err := db.InsertOAuth2Token(
			ctx,
			connectionId,
			nil,
			encfield.EncryptedField{ID: "dek_test", Data: "encryptedRefreshToken"},
			encfield.EncryptedField{ID: "dek_test", Data: "encryptedAccessToken"},
			nil,
			OAuth2RefreshTokenExpiry{},
			"scope1",
			"scope1",
			&actorId,
		)
		require.NoError(t, err)
		require.NotNil(t, tok.CreatedByActorId)
		require.Equal(t, actorId, *tok.CreatedByActorId)

		fetched, err := db.GetOAuth2Token(ctx, connectionId)
		require.NoError(t, err)
		require.NotNil(t, fetched.CreatedByActorId)
		require.Equal(t, actorId, *fetched.CreatedByActorId)
	})
	t.Run("delete token", func(t *testing.T) {
		_, db, rawDb := MustApplyBlankTestDbConfigRaw(t, nil)
		now := time.Date(1955, time.November, 5, 6, 29, 0, 0, time.UTC)
		ctx := apctx.NewBuilderBackground().WithClock(clock.NewFakeClock(now)).Build()

		connectionId := standaloneToolConnectionForTest(t, ctx, db, "root").Id

		tok, err := db.InsertOAuth2Token(
			ctx,
			connectionId,
			nil,
			encfield.EncryptedField{ID: "dek_test", Data: "encryptedRefreshToken"},
			encfield.EncryptedField{ID: "dek_test", Data: "encryptedAccessToken"},
			nil,
			OAuth2RefreshTokenExpiry{},
			"scope1 scope2",
			"scope1 scope2",
			nil,
		)
		require.NoError(t, err)

		connectionId2 := standaloneToolConnectionForTest(t, ctx, db, "root").Id
		_, err = db.InsertOAuth2Token(
			ctx,
			connectionId2,
			nil,
			encfield.EncryptedField{ID: "dek_test", Data: "encryptedRefreshToken2"},
			encfield.EncryptedField{ID: "dek_test", Data: "encryptedAccessToken2"},
			nil,
			OAuth2RefreshTokenExpiry{},
			"scope1",
			"scope1",
			nil,
		)
		require.NoError(t, err)

		require.Equal(t, 2, sqlh.MustCount(rawDb, "SELECT COUNT(*) FROM oauth2_tokens"))

		tok2, err := db.GetOAuth2Token(ctx, connectionId)
		require.NoError(t, err)
		require.NotNil(t, tok2)

		err = db.DeleteOAuth2Token(ctx, tok.Id)
		require.NoError(t, err)

		tok3, err := db.GetOAuth2Token(ctx, connectionId)
		require.ErrorIs(t, err, ErrNotFound)
		require.Nil(t, tok3)

		require.Equal(t, 1, sqlh.MustCount(rawDb, "SELECT COUNT(*) FROM oauth2_tokens WHERE deleted_at IS NOT NULL"))

		tok4, err := db.GetOAuth2Token(ctx, connectionId2)
		require.NoError(t, err)
		require.NotNil(t, tok4)
	})
	t.Run("delete all tokens for connection", func(t *testing.T) {
		_, db, rawDb := MustApplyBlankTestDbConfigRaw(t, nil)
		now := time.Date(1955, time.November, 5, 6, 29, 0, 0, time.UTC)
		ctx := apctx.NewBuilderBackground().WithClock(clock.NewFakeClock(now)).Build()

		connectionId := standaloneToolConnectionForTest(t, ctx, db, "root").Id

		tok, err := db.InsertOAuth2Token(
			ctx,
			connectionId,
			nil,
			encfield.EncryptedField{ID: "dek_test", Data: "encryptedRefreshToken"},
			encfield.EncryptedField{ID: "dek_test", Data: "encryptedAccessToken"},
			nil,
			OAuth2RefreshTokenExpiry{},
			"scope1 scope2",
			"scope1 scope2",
			nil,
		)
		require.NoError(t, err)

		tok2, err := db.InsertOAuth2Token(
			ctx,
			connectionId,
			&tok.Id,
			encfield.EncryptedField{ID: "dek_test", Data: "encryptedRefreshToken2"},
			encfield.EncryptedField{ID: "dek_test", Data: "encryptedAccessToken2"},
			nil,
			OAuth2RefreshTokenExpiry{},
			"scope1 scope2",
			"scope1 scope2",
			nil,
		)
		require.NoError(t, err)

		connectionId2 := standaloneToolConnectionForTest(t, ctx, db, "root").Id
		_, err = db.InsertOAuth2Token(
			ctx,
			connectionId2,
			nil,
			encfield.EncryptedField{ID: "dek_test", Data: "encryptedRefreshToken3"},
			encfield.EncryptedField{ID: "dek_test", Data: "encryptedAccessToken3"},
			nil,
			OAuth2RefreshTokenExpiry{},
			"scope1",
			"scope1",
			nil,
		)
		require.NoError(t, err)

		require.Equal(t, 3, sqlh.MustCount(rawDb, "SELECT COUNT(*) FROM oauth2_tokens"))

		tok3, err := db.GetOAuth2Token(ctx, connectionId)
		require.NoError(t, err)
		require.NotNil(t, tok3)
		require.Equal(t, tok2.Id, tok3.Id)

		err = db.DeleteAllOAuth2TokensForConnection(ctx, connectionId)
		require.NoError(t, err)

		tok4, err := db.GetOAuth2Token(ctx, connectionId)
		require.ErrorIs(t, err, ErrNotFound)
		require.Nil(t, tok4)

		require.Equal(t, 2, sqlh.MustCount(rawDb, "SELECT COUNT(*) FROM oauth2_tokens WHERE deleted_at IS NOT NULL"))

		tok5, err := db.GetOAuth2Token(ctx, connectionId2)
		require.NoError(t, err)
		require.NotNil(t, tok5)
	})
}

func TestEnumerateOAuth2TokensExpiringWithin(t *testing.T) {
	t.Run("table-driven tests", func(t *testing.T) {
		now := time.Date(2023, time.November, 5, 6, 0, 0, 0, time.UTC)
		ctx := apctx.NewBuilderBackground().WithClock(clock.NewFakeClock(now)).Build()

		createdConnection := Connection{
			Id:                  apid.MustParse("cxn_test0000000000001"),
			State:               ConnectionStateSetup,
			ConnectorId:         apid.MustParse("cxr_test0000000000001"),
			ConnectorGeneration: 1,
			CreatedAt:           apctx.GetClock(ctx).Now().Add(-1 * time.Hour),
			UpdatedAt:           apctx.GetClock(ctx).Now().Add(-1 * time.Hour),
		}

		readyConnection1 := Connection{
			Id:                  apid.MustParse("cxn_test0000000000002"),
			State:               ConnectionStateConfigured,
			ConnectorId:         apid.MustParse("cxr_test0000000000001"),
			ConnectorGeneration: 1,
			CreatedAt:           apctx.GetClock(ctx).Now().Add(-1 * time.Hour),
			UpdatedAt:           apctx.GetClock(ctx).Now().Add(-1 * time.Hour),
		}

		readyConnection2 := Connection{
			Id:                  apid.MustParse("cxn_test0000000000003"),
			State:               ConnectionStateConfigured,
			ConnectorId:         apid.MustParse("cxr_test0000000000001"),
			ConnectorGeneration: 1,
			CreatedAt:           apctx.GetClock(ctx).Now().Add(-1 * time.Hour),
			UpdatedAt:           apctx.GetClock(ctx).Now().Add(-1 * time.Hour),
		}

		disabledConnection := Connection{
			Id:                  apid.MustParse("cxn_test0000000000004"),
			State:               ConnectionStateDisabled,
			ConnectorId:         apid.MustParse("cxr_test0000000000001"),
			ConnectorGeneration: 1,
			CreatedAt:           apctx.GetClock(ctx).Now().Add(-1 * time.Hour),
			UpdatedAt:           apctx.GetClock(ctx).Now().Add(-1 * time.Hour),
		}

		deletedConnection := Connection{
			Id:                  apid.MustParse("cxn_test0000000000005"),
			State:               ConnectionStateConfigured,
			ConnectorId:         apid.MustParse("cxr_test0000000000001"),
			ConnectorGeneration: 1,
			CreatedAt:           apctx.GetClock(ctx).Now().Add(-1 * time.Hour),
			UpdatedAt:           apctx.GetClock(ctx).Now().Add(-1 * time.Hour),
		}

		manyReadyConnections := make([]Connection, 0)
		for i := 0; i < 200; i++ {
			manyReadyConnections = append(manyReadyConnections, Connection{
				Id:                  apid.New(apid.PrefixConnection),
				State:               ConnectionStateConfigured,
				ConnectorId:         apid.MustParse("cxr_test0000000000001"),
				ConnectorGeneration: 1,
				CreatedAt:           apctx.GetClock(ctx).Now().Add(-1 * time.Hour),
				UpdatedAt:           apctx.GetClock(ctx).Now().Add(-1 * time.Hour),
			})
		}

		tokens150AllExpiring := make([]*OAuth2Token, 0)
		for i := 0; i < 150; i++ {
			tokens150AllExpiring = append(tokens150AllExpiring, &OAuth2Token{
				ConnectionId:         manyReadyConnections[i].Id,
				AccessTokenExpiresAt: util.ToPtr(now.Add(15 * time.Minute)),
			})
		}

		connections := []Connection{
			createdConnection,
			readyConnection1,
			readyConnection2,
			disabledConnection,
			deletedConnection,
		}

		connections = append(connections, manyReadyConnections...)

		testCases := []struct {
			name           string
			tokens         []*OAuth2Token
			duration       time.Duration
			callbackError  bool
			expectedTokens int
		}{
			{
				name:           "no tokens in database",
				tokens:         nil,
				duration:       time.Hour,
				callbackError:  false,
				expectedTokens: 0,
			},
			{
				name: "one token expiring within duration",
				tokens: []*OAuth2Token{
					{
						ConnectionId:         readyConnection1.Id,
						AccessTokenExpiresAt: util.ToPtr(now.Add(30 * time.Minute)),
					},
				},
				duration:       time.Hour,
				callbackError:  false,
				expectedTokens: 1,
			},
			{
				name: "one token already expired",
				tokens: []*OAuth2Token{
					{
						ConnectionId:         readyConnection1.Id,
						AccessTokenExpiresAt: util.ToPtr(now.Add(-30 * time.Minute)),
					},
				},
				duration:       time.Hour,
				callbackError:  false,
				expectedTokens: 1,
			},
			{
				name: "multiple tokens expiring within duration",
				tokens: []*OAuth2Token{
					{
						ConnectionId:         readyConnection1.Id,
						AccessTokenExpiresAt: util.ToPtr(now.Add(15 * time.Minute)),
					},
					{
						ConnectionId:         readyConnection2.Id,
						AccessTokenExpiresAt: util.ToPtr(now.Add(45 * time.Minute)),
					},
				},
				duration:       time.Hour,
				callbackError:  false,
				expectedTokens: 2,
			},
			{
				name: "tokens expiring beyond provided duration",
				tokens: []*OAuth2Token{
					{
						ConnectionId:         readyConnection1.Id,
						AccessTokenExpiresAt: util.ToPtr(now.Add(2 * time.Hour)),
					},
				},
				duration:       time.Hour,
				callbackError:  false,
				expectedTokens: 0,
			},
			{
				name: "ignores tokens for disabled connections",
				tokens: []*OAuth2Token{
					{
						ConnectionId:         disabledConnection.Id,
						AccessTokenExpiresAt: util.ToPtr(now.Add(30 * time.Minute)),
					},
				},
				duration:       time.Hour,
				callbackError:  false,
				expectedTokens: 0,
			},
			{
				name: "ignores tokens for deleted connections",
				tokens: []*OAuth2Token{
					{
						ConnectionId:         deletedConnection.Id,
						AccessTokenExpiresAt: util.ToPtr(now.Add(30 * time.Minute)),
					},
				},
				duration:       time.Hour,
				callbackError:  false,
				expectedTokens: 0,
			},
			{
				name: "refresh token due for proactive refresh",
				tokens: []*OAuth2Token{
					{
						// Access token far from expiry (or no expiry at all),
						// but the refresh token's refresh-at has passed.
						ConnectionId:          readyConnection1.Id,
						AccessTokenExpiresAt:  util.ToPtr(now.Add(30 * 24 * time.Hour)),
						RefreshTokenExpiresAt: util.ToPtr(now.Add(12 * time.Hour)),
						RefreshTokenRefreshAt: util.ToPtr(now.Add(-time.Minute)),
					},
					{
						ConnectionId:          readyConnection2.Id,
						RefreshTokenExpiresAt: util.ToPtr(now.Add(12 * time.Hour)),
						RefreshTokenRefreshAt: util.ToPtr(now.Add(-time.Minute)),
					},
				},
				duration:       time.Hour,
				callbackError:  false,
				expectedTokens: 2,
			},
			{
				name: "refresh token not yet due or without refresh-at",
				tokens: []*OAuth2Token{
					{
						ConnectionId:          readyConnection1.Id,
						AccessTokenExpiresAt:  util.ToPtr(now.Add(30 * 24 * time.Hour)),
						RefreshTokenExpiresAt: util.ToPtr(now.Add(48 * time.Hour)),
						RefreshTokenRefreshAt: util.ToPtr(now.Add(24 * time.Hour)),
					},
					{
						// Known expiry but a refresh cannot extend it.
						ConnectionId:          readyConnection2.Id,
						AccessTokenExpiresAt:  util.ToPtr(now.Add(30 * 24 * time.Hour)),
						RefreshTokenExpiresAt: util.ToPtr(now.Add(12 * time.Hour)),
					},
				},
				duration:       time.Hour,
				callbackError:  false,
				expectedTokens: 0,
			},
			{
				name:           "multiple pages of tokens",
				tokens:         tokens150AllExpiring,
				duration:       time.Hour,
				callbackError:  false,
				expectedTokens: 150,
			},
			{
				name: "callback returns error",
				tokens: []*OAuth2Token{
					{
						ConnectionId:         readyConnection1.Id,
						AccessTokenExpiresAt: util.ToPtr(now.Add(15 * time.Minute)),
					},
				},
				duration:       time.Hour,
				callbackError:  true,
				expectedTokens: 0,
			},
		}

		for _, tc := range testCases {
			t.Run(tc.name, func(t *testing.T) {
				cfg, db := MustApplyBlankTestDbConfig(t, nil)
				err := RunMigrations(
					ctx,
					cfg.GetRoot().Database,
					cfg.GetRoot().GetRootLogger(),
					migration.DirectionUp,
					nil,
				)
				require.NoError(t, err)

				dbRaw := db.(*service)

				for _, connection := range connections {
					connection.normalize()
					_, err := dbRaw.sq.
						Insert(ConnectionsTable).
						Columns(connection.cols()...).
						Values(connection.values()...).
						RunWith(dbRaw.db).
						Exec()
					require.NoError(t, err)
				}

				for _, token := range tc.tokens {
					_, err := db.InsertOAuth2Token(
						ctx,
						token.ConnectionId,
						nil,
						encfield.EncryptedField{ID: "dek_test", Data: "refreshToken"},
						encfield.EncryptedField{ID: "dek_test", Data: "accessToken"},
						token.AccessTokenExpiresAt,
						OAuth2RefreshTokenExpiry{ExpiresAt: token.RefreshTokenExpiresAt, RefreshAt: token.RefreshTokenRefreshAt},
						"scope1 scope2",
						"scope1 scope2",
						nil,
					)
					require.NoError(t, err)
				}

				// Simulate a legacy connection tombstone that left its token
				// active so the scan still exercises its parent filter.
				_, err = dbRaw.sq.Update(ConnectionsTable).
					Set("deleted_at", now.Add(-30*time.Minute)).
					Where(sq.Eq{"id": deletedConnection.Id}).
					RunWith(dbRaw.db).
					ExecContext(ctx)
				require.NoError(t, err)

				count := 0
				err = db.EnumerateOAuth2TokensExpiringWithin(ctx, tc.duration, func(tokens []*OAuth2TokenWithConnection, lastPage bool) (pagination.KeepGoing, error) {
					if tc.callbackError {
						return pagination.Stop, fmt.Errorf("callback error")
					}
					count += len(tokens)
					return pagination.Continue, nil
				})

				if tc.callbackError {
					require.Error(t, err)
				} else {
					require.NoError(t, err)
					require.Equal(t, tc.expectedTokens, count)
				}
			})
		}
	})
}

// TestOAuth2Tokens_RefreshTokenExpiryRoundTrip checks the refresh-token
// expiry columns are written and read back on both providers.
func TestOAuth2Tokens_RefreshTokenExpiryRoundTrip(t *testing.T) {
	_, db := MustApplyBlankTestDbConfig(t, nil)
	ctx := context.Background()
	connId := standaloneToolConnectionForTest(t, ctx, db, "root").Id
	expiresAt := time.Date(2027, time.April, 14, 12, 0, 0, 0, time.UTC)
	refreshAt := expiresAt.Add(-24 * time.Hour)

	inserted, err := db.InsertOAuth2Token(
		ctx,
		connId,
		nil,
		encfield.EncryptedField{ID: "dek_test", Data: "refreshToken"},
		encfield.EncryptedField{ID: "dek_test", Data: "accessToken"},
		nil,
		OAuth2RefreshTokenExpiry{ExpiresAt: &expiresAt, RefreshAt: &refreshAt},
		"",
		"",
		nil,
	)
	require.NoError(t, err)

	got, err := db.GetOAuth2Token(ctx, connId)
	require.NoError(t, err)
	require.Equal(t, inserted.Id, got.Id)
	require.NotNil(t, got.RefreshTokenExpiresAt)
	require.NotNil(t, got.RefreshTokenRefreshAt)
	require.True(t, expiresAt.Equal(*got.RefreshTokenExpiresAt))
	require.True(t, refreshAt.Equal(*got.RefreshTokenRefreshAt))
}

// TestEnumerateOAuth2TokensExpiringWithinWhileRefreshing covers a scan whose tokens
// are refreshed while it runs, as refresh workers do once the scan enqueues them. A
// refresh replaces the token with one that no longer expires soon, taking it out of
// the scan's filter, so an offset scan skips the tokens that move up.
func TestEnumerateOAuth2TokensExpiringWithinWhileRefreshing(t *testing.T) {
	now := time.Date(2023, time.November, 5, 6, 0, 0, 0, time.UTC)
	ctx := apctx.NewBuilderBackground().WithClock(clock.NewFakeClock(now)).Build()
	_, db := MustApplyBlankTestDbConfig(t, nil)

	// Each configured connection has a token expiring within the scan's window.
	const connectionCount = 10
	insertToken := func(connectionId apid.ID, expiresAt time.Time) {
		_, err := db.InsertOAuth2Token(
			ctx,
			connectionId,
			nil,
			encfield.EncryptedField{ID: "dek_test", Data: "refreshToken"},
			encfield.EncryptedField{ID: "dek_test", Data: "accessToken"},
			&expiresAt,
			OAuth2RefreshTokenExpiry{},
			"scope1",
			"scope1",
			nil,
		)
		require.NoError(t, err)
	}
	for i := 0; i < connectionCount; i++ {
		connectionId := apid.New(apid.PrefixConnection)
		require.NoError(t, db.CreateConnection(ctx, &Connection{
			Id:                  connectionId,
			Namespace:           "root",
			ConnectorId:         apid.New(apid.PrefixConnector),
			ConnectorGeneration: 1,
			State:               ConnectionStateConfigured,
		}))
		insertToken(connectionId, now.Add(15*time.Minute))
	}

	// Each page's tokens are refreshed to a far expiry before the next page is read.
	visits := make(map[apid.ID]int)
	s := db.(*service)
	err := s.enumerateOAuth2TokensExpiringWithin(ctx, time.Hour, 3, func(tokens []*OAuth2TokenWithConnection, _ bool) (pagination.KeepGoing, error) {
		for _, token := range tokens {
			visits[token.Token.ConnectionId]++
			insertToken(token.Token.ConnectionId, now.Add(24*time.Hour))
		}
		return pagination.Continue, nil
	})
	require.NoError(t, err)

	// One scan reaches every connection's token exactly once.
	require.Len(t, visits, connectionCount)
	for connectionId, count := range visits {
		require.Equal(t, 1, count, connectionId)
	}
}
