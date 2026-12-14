package storage

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"

	"github.com/authorizerdev/authorizer/internal/constants"
	"github.com/authorizerdev/authorizer/internal/storage/schemas"
)

// assertOTPsCoexist: pending OTPs of different users must coexist. An email
// OTP carries no phone number and an SMS OTP no email; uniqueness on those
// fields must ignore the empty value, or one user's pending OTP blocks every
// other user's (MongoDB's sparse indexes did exactly that: a sparse index
// skips a missing field, not an empty string).
func assertOTPsCoexist(t *testing.T, p Provider) {
	t.Helper()
	ctx := context.Background()
	exp := time.Now().Add(5 * time.Minute).Unix()
	run := uuid.NewString()[:8]
	emails := []string{"otp-a-" + run + "@example.com", "otp-b-" + run + "@example.com"}
	phones := []string{"+1555" + run[:4] + "001", "+1555" + run[:4] + "002"}
	// Remove what this test stored: test packages share one database per
	// backend, and leftover OTP rows with an empty phone_number break a later
	// test that adds a UNIQUE constraint on that column.
	t.Cleanup(func() {
		for _, e := range emails {
			if o, err := p.GetOTPByEmail(ctx, e); err == nil {
				_ = p.DeleteOTP(ctx, o)
			}
		}
		for _, ph := range phones {
			if o, err := p.GetOTPByPhoneNumber(ctx, ph); err == nil {
				_ = p.DeleteOTP(ctx, o)
			}
		}
	})
	for i, e := range emails {
		_, err := p.UpsertOTP(ctx, &schemas.OTP{Email: e, Otp: "11111" + string(rune('0'+i)), ExpiresAt: exp})
		require.NoError(t, err, "email OTP %d must be stored while others are pending", i)
	}
	for i, ph := range phones {
		_, err := p.UpsertOTP(ctx, &schemas.OTP{PhoneNumber: ph, Otp: "22222" + string(rune('0'+i)), ExpiresAt: exp})
		require.NoError(t, err, "SMS OTP %d must be stored while others are pending", i)
	}
	for i, e := range emails {
		got, err := p.GetOTPByEmail(ctx, e)
		require.NoError(t, err)
		require.Equal(t, "11111"+string(rune('0'+i)), got.Otp)
	}
	for i, ph := range phones {
		got, err := p.GetOTPByPhoneNumber(ctx, ph)
		require.NoError(t, err)
		require.Equal(t, "22222"+string(rune('0'+i)), got.Otp)
	}
	// Re-issuing for the same address still updates in place.
	_, err := p.UpsertOTP(ctx, &schemas.OTP{Email: emails[0], Otp: "333333", ExpiresAt: exp})
	require.NoError(t, err)
	got, err := p.GetOTPByEmail(ctx, emails[0])
	require.NoError(t, err)
	require.Equal(t, "333333", got.Otp)
}

func TestPendingOTPsOfDifferentUsersCoexist(t *testing.T) {
	for _, dbType := range getTestDBTypes() {
		t.Run(dbType, func(t *testing.T) {
			p, _ := identityTestProvider(t, dbType)
			assertOTPsCoexist(t, p)
		})
	}
}

// TestMongoOTPIndexesUpgradeFromSparse: a database created by an earlier
// release already holds sparse unique indexes named email_1 and phone_number_1.
// Creating an index with the same name and different options fails, so start-up
// must replace them, not merely declare the new ones.
func TestMongoOTPIndexesUpgradeFromSparse(t *testing.T) {
	if !containsDB(getTestDBTypes(), constants.DbTypeMongoDB) {
		t.Skip("mongodb not in TEST_DBS")
	}
	cfg := getTestDBConfig(constants.DbTypeMongoDB)
	cfg.DatabaseName = "otp_upgrade_" + uuid.NewString()[:8]
	ctx := context.Background()
	client, err := mongo.Connect(ctx, options.Client().ApplyURI(cfg.DatabaseURL))
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = client.Database(cfg.DatabaseName).Drop(context.Background())
		_ = client.Disconnect(context.Background())
	})
	otps := client.Database(cfg.DatabaseName).Collection(schemas.Collections.OTP)
	for _, k := range []string{"email", "phone_number"} {
		_, err := otps.Indexes().CreateOne(ctx, mongo.IndexModel{
			Keys:    bson.M{k: 1},
			Options: options.Index().SetUnique(true).SetSparse(true),
		})
		require.NoError(t, err)
	}
	logger := zerolog.New(zerolog.NewTestWriter(t)).Level(zerolog.WarnLevel)
	p, err := New(cfg, &Dependencies{Log: &logger})
	require.NoError(t, err)
	t.Cleanup(func() { _ = p.Close() })
	assertOTPsCoexist(t, p)

	// Starting again on the upgraded database is a no-op.
	p2, err := New(cfg, &Dependencies{Log: &logger})
	require.NoError(t, err)
	t.Cleanup(func() { _ = p2.Close() })
	assertOTPsCoexist(t, p2)
}

func containsDB(dbs []string, want string) bool {
	for _, d := range dbs {
		if d == want {
			return true
		}
	}
	return false
}
