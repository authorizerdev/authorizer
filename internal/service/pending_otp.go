package service

import (
	"context"
	"strings"

	"github.com/authorizerdev/authorizer/internal/refs"
	"github.com/authorizerdev/authorizer/internal/storage"
	"github.com/authorizerdev/authorizer/internal/storage/schemas"
)

// pendingOTP returns the OTP row issued to user, or nil when there is none.
// The error is non-nil only for a storage fault, never for an absent row.
//
// An OTP row carries no user id, only the email and phone number of the account
// it was issued to, and an address or number can pass from one account to
// another while such a row still exists. So a row is this user's only when BOTH
// its fields equal the user's current ones: a match on the lookup key alone let
// a code issued to a number's previous holder reset the password of its next
// one (GHSA-jfh2-8pm6-6xm3).
//
// The lookup uses the key UpsertOTP stores under: the email if the account has
// one, else the phone number.
func (p *provider) pendingOTP(ctx context.Context, user *schemas.User) (*schemas.OTP, error) {
	email := refs.StringValue(user.Email)
	phone := strings.TrimSpace(refs.StringValue(user.PhoneNumber))
	var otp *schemas.OTP
	var err error
	switch {
	case strings.TrimSpace(email) != "":
		otp, err = p.StorageProvider.GetOTPByEmail(ctx, email)
	case phone != "":
		otp, err = p.StorageProvider.GetOTPByPhoneNumber(ctx, phone)
	default:
		return nil, nil
	}
	if storage.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if schemas.NormalizeEmail(otp.Email) != schemas.NormalizeEmail(email) || strings.TrimSpace(otp.PhoneNumber) != phone {
		p.Log.Debug().Str("func", "pendingOTP").Str("user_id", user.ID).Msg("Ignored an otp that was issued to another account")
		return nil, nil
	}
	return otp, nil
}
