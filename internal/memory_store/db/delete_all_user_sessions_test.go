package db

import (
	"context"
	"errors"
	"testing"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"github.com/authorizerdev/authorizer/internal/config"
	"github.com/authorizerdev/authorizer/internal/storage"
	"github.com/authorizerdev/authorizer/internal/storage/schemas"
)

// revokeStorage scripts the three storage calls DeleteAllUserSessions makes.
type revokeStorage struct {
	storage.Provider
	tokensErr, listErr error
	rowErr             map[string]error
	tokensDeleted      bool
	mfaDeleted         []string
}

func (s *revokeStorage) DeleteAllSessionTokensByUserID(context.Context, string) error {
	s.tokensDeleted = s.tokensErr == nil
	return s.tokensErr
}

func (s *revokeStorage) GetAllMFASessionsByUserID(context.Context, string) ([]*schemas.MFASession, error) {
	if s.listErr != nil {
		return nil, s.listErr
	}
	return []*schemas.MFASession{{ID: "m1"}, {ID: "m2"}}, nil
}

func (s *revokeStorage) DeleteMFASession(_ context.Context, id string) error {
	if err := s.rowErr[id]; err != nil {
		return err
	}
	s.mfaDeleted = append(s.mfaDeleted, id)
	return nil
}

// TestDeleteAllUserSessionsReportsFailures: a revocation that did not happen
// must be reported, and a failure in one half must not skip the other.
func TestDeleteAllUserSessionsReportsFailures(t *testing.T) {
	outage := errors.New("simulated: database unreachable")
	run := func(t *testing.T, st *revokeStorage) error {
		log := zerolog.Nop()
		p, err := NewDBProvider(&config.Config{}, &Dependencies{Log: &log, StorageProvider: st})
		require.NoError(t, err)
		return p.DeleteAllUserSessions("u1")
	}

	t.Run("session tokens fail", func(t *testing.T) {
		st := &revokeStorage{tokensErr: outage}
		require.ErrorIs(t, run(t, st), outage)
		require.Equal(t, []string{"m1", "m2"}, st.mfaDeleted)
	})
	t.Run("listing MFA sessions fails", func(t *testing.T) {
		st := &revokeStorage{listErr: outage}
		require.ErrorIs(t, run(t, st), outage)
		require.True(t, st.tokensDeleted)
	})
	t.Run("one MFA session fails", func(t *testing.T) {
		st := &revokeStorage{rowErr: map[string]error{"m1": outage}}
		require.ErrorIs(t, run(t, st), outage)
		require.True(t, st.tokensDeleted)
		require.Equal(t, []string{"m2"}, st.mfaDeleted)
	})
	t.Run("a row already gone is not a failure", func(t *testing.T) {
		st := &revokeStorage{rowErr: map[string]error{"m1": gorm.ErrRecordNotFound}}
		require.NoError(t, run(t, st))
		require.Equal(t, []string{"m2"}, st.mfaDeleted)
	})
}
