package sql

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"

	"github.com/authorizerdev/authorizer/internal/storage/schemas"
)

// UpsertOTP to add or update otp
func (p *provider) UpsertOTP(ctx context.Context, otpParam *schemas.OTP) (*schemas.OTP, error) {
	if otpParam.ID == "" {
		otpParam.ID = uuid.New().String()
	}
	// check if email or phone number is present
	if otpParam.Email == "" && otpParam.PhoneNumber == "" {
		return nil, errors.New("email or phone_number is required")
	}
	uniqueField := schemas.FieldNameEmail
	if otpParam.Email == "" && otpParam.PhoneNumber != "" {
		uniqueField = schemas.FieldNamePhoneNumber
	}
	// ponytail: check-then-create race — two concurrent UpsertOTP calls for the
	// same email/phone can both miss the lookup below and both Create, leaving a
	// duplicate short-lived OTP row. Left as-is: OTPs expire in minutes and a
	// duplicate is low-impact (GetOTPBy* returns one; the other lapses). Upgrade
	// path: add a unique index on email/phone_number and route Create through
	// clause.OnConflict, the way AddAuthenticator now does for (user_id, method).
	var otp *schemas.OTP
	if uniqueField == schemas.FieldNameEmail {
		otp, _ = p.GetOTPByEmail(ctx, otpParam.Email)
	} else {
		otp, _ = p.GetOTPByPhoneNumber(ctx, otpParam.PhoneNumber)
	}
	shouldCreate := false
	if otp == nil {
		id := uuid.NewString()
		otp = &schemas.OTP{
			ID:          id,
			Key:         id,
			Otp:         otpParam.Otp,
			Email:       otpParam.Email,
			PhoneNumber: otpParam.PhoneNumber,
			ExpiresAt:   otpParam.ExpiresAt,
			CreatedAt:   time.Now().Unix(),
		}
		shouldCreate = true
	} else {
		// The row now belongs to the account this code is issued to, so it must
		// not keep the email or phone number of an earlier issue.
		otp.Email = otpParam.Email
		otp.PhoneNumber = otpParam.PhoneNumber
		otp.Otp = otpParam.Otp
		otp.ExpiresAt = otpParam.ExpiresAt
	}
	otp.UpdatedAt = time.Now().Unix()
	if shouldCreate {
		result := p.db.WithContext(ctx).Create(&otp)
		if result.Error != nil {
			return nil, result.Error
		}
	} else {
		result := p.db.WithContext(ctx).Save(&otp)
		if result.Error != nil {
			return nil, result.Error
		}
	}
	return otp, nil
}

// GetOTPByEmail to get otp for a given email address
func (p *provider) GetOTPByEmail(ctx context.Context, emailAddress string) (*schemas.OTP, error) {
	var otp schemas.OTP
	result := p.db.WithContext(ctx).Where("email = ?", emailAddress).First(&otp)
	if result.Error != nil {
		return nil, result.Error
	}
	return &otp, nil
}

// GetOTPByPhoneNumber to get otp for a given phone number
func (p *provider) GetOTPByPhoneNumber(ctx context.Context, phoneNumber string) (*schemas.OTP, error) {
	var otp schemas.OTP
	result := p.db.WithContext(ctx).Where("phone_number = ?", phoneNumber).First(&otp)
	if result.Error != nil {
		return nil, result.Error
	}
	return &otp, nil
}

// DeleteOTP to delete otp
func (p *provider) DeleteOTP(ctx context.Context, otp *schemas.OTP) error {
	result := p.db.WithContext(ctx).Delete(&schemas.OTP{
		ID: otp.ID,
	})
	if result.Error != nil {
		return result.Error
	}
	return nil
}
