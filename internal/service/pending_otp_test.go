package service

import (
	"context"
	"errors"
	"testing"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"github.com/authorizerdev/authorizer/internal/refs"
	"github.com/authorizerdev/authorizer/internal/storage"
	"github.com/authorizerdev/authorizer/internal/storage/schemas"
)

// otpLookupStub answers both OTP lookups with the same row or error and
// records which key was used.
type otpLookupStub struct {
	storage.Provider
	row *schemas.OTP
	err error
	key string
}

func (s *otpLookupStub) GetOTPByEmail(_ context.Context, email string) (*schemas.OTP, error) {
	s.key = "email:" + email
	return s.row, s.err
}

func (s *otpLookupStub) GetOTPByPhoneNumber(_ context.Context, phone string) (*schemas.OTP, error) {
	s.key = "phone:" + phone
	return s.row, s.err
}

func TestPendingOTP(t *testing.T) {
	const email, phone = "user@example.com", "+15550001111"
	outage := errors.New("connection refused")
	for _, tc := range []struct {
		name        string
		email       string
		phone       string
		row         *schemas.OTP
		err         error
		wantKey     string
		wantFound   bool
		wantFailure error
	}{
		{name: "email and phone match", email: email, phone: phone, row: &schemas.OTP{Email: email, PhoneNumber: phone}, wantKey: "email:" + email, wantFound: true},
		{name: "email matches in another case", email: "User@Example.com", row: &schemas.OTP{Email: email}, wantKey: "email:User@Example.com", wantFound: true},
		{name: "phone-only account", phone: phone, row: &schemas.OTP{PhoneNumber: phone}, wantKey: "phone:" + phone, wantFound: true},
		{name: "row names another account's email", phone: phone, row: &schemas.OTP{Email: email, PhoneNumber: phone}, wantKey: "phone:" + phone},
		{name: "row names another phone", email: email, phone: phone, row: &schemas.OTP{Email: email, PhoneNumber: "+15550002222"}, wantKey: "email:" + email},
		{name: "row names a phone the account lacks", email: email, row: &schemas.OTP{Email: email, PhoneNumber: phone}, wantKey: "email:" + email},
		{name: "absent", phone: phone, err: gorm.ErrRecordNotFound, wantKey: "phone:" + phone},
		{name: "storage fault is reported", phone: phone, err: outage, wantKey: "phone:" + phone, wantFailure: outage},
		{name: "account without identifiers looks nothing up", row: &schemas.OTP{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			log := zerolog.Nop()
			stub := &otpLookupStub{row: tc.row, err: tc.err}
			p := &provider{Dependencies: Dependencies{Log: &log, StorageProvider: stub}}
			user := &schemas.User{ID: "u"}
			if tc.email != "" {
				user.Email = refs.NewStringRef(tc.email)
			}
			if tc.phone != "" {
				user.PhoneNumber = refs.NewStringRef(tc.phone)
			}
			got, err := p.pendingOTP(context.Background(), user)
			require.ErrorIs(t, err, tc.wantFailure)
			require.Equal(t, tc.wantFound, got != nil)
			require.Equal(t, tc.wantKey, stub.key)
		})
	}
}
