package storage

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/authorizerdev/authorizer/internal/refs"
	"github.com/authorizerdev/authorizer/internal/storage/schemas"
)

// otpFixture runs one backend, through storage.New (p) and underneath the
// identity guard (raw), and removes the rows it stored.
type otpFixture struct {
	t      *testing.T
	ctx    context.Context
	p, raw Provider
}

func newOTPFixture(t *testing.T, dbType string) *otpFixture {
	p, raw := identityTestProvider(t, dbType)
	return &otpFixture{t: t, ctx: context.Background(), p: p, raw: raw}
}

func (f *otpFixture) put(p Provider, email, phone, code string) *schemas.OTP {
	f.t.Helper()
	otp, err := p.UpsertOTP(f.ctx, &schemas.OTP{Email: email, PhoneNumber: phone, Otp: code, ExpiresAt: time.Now().Add(time.Minute).Unix()})
	require.NoError(f.t, err)
	f.t.Cleanup(func() { _ = f.raw.DeleteOTP(f.ctx, otp) })
	return otp
}

func (f *otpFixture) requireOTP(got *schemas.OTP, err error, email, phone, code string) {
	f.t.Helper()
	require.NoError(f.t, err)
	require.Equal(f.t, []string{email, phone, code}, []string{got.Email, got.PhoneNumber, got.Otp})
}

func (f *otpFixture) requireGone(_ *schemas.OTP, err error) {
	f.t.Helper()
	require.True(f.t, IsNotFound(err), "expected no row, got err=%v", err)
}

func otpTestEmail(name string) string { return uniqueLocal(name) + "@example.com" }

func forEachOTPBackend(t *testing.T, run func(t *testing.T, f *otpFixture)) {
	for _, dbType := range getTestDBTypes() {
		t.Run(dbType, func(t *testing.T) { run(t, newOTPFixture(t, dbType)) })
	}
}

// TestUpsertOTPReusedRowTakesNewIdentity: a row reused for a new code belongs
// to the account that code was issued to, in every backend. It is run against
// the backend itself, whose reuse the identity guard would partly hide.
func TestUpsertOTPReusedRowTakesNewIdentity(t *testing.T) {
	forEachOTPBackend(t, func(t *testing.T, f *otpFixture) {
		email, oldPhone, newPhone := otpTestEmail("reuse"), uniquePhone(), uniquePhone()

		first := f.put(f.raw, email, oldPhone, "111111")
		second := f.put(f.raw, email, newPhone, "222222")
		require.Equal(t, first.ID, second.ID, "the row for this email must be reused")
		f.requireOTP(second, nil, email, newPhone, "222222")
		got, err := f.raw.GetOTPByEmail(f.ctx, email)
		f.requireOTP(got, err, email, newPhone, "222222")
		got, err = f.raw.GetOTPByPhoneNumber(f.ctx, newPhone)
		f.requireOTP(got, err, email, newPhone, "222222")
		f.requireGone(f.raw.GetOTPByPhoneNumber(f.ctx, oldPhone))

		// Found by phone number: the previous email must go.
		f.put(f.raw, "", newPhone, "333333")
		got, err = f.raw.GetOTPByPhoneNumber(f.ctx, newPhone)
		f.requireOTP(got, err, "", newPhone, "333333")
		f.requireGone(f.raw.GetOTPByEmail(f.ctx, email))

		// Found by email: the previous phone number must go.
		other := otpTestEmail("reuse-other")
		f.put(f.raw, other, oldPhone, "444444")
		f.put(f.raw, other, "", "555555")
		got, err = f.raw.GetOTPByEmail(f.ctx, other)
		f.requireOTP(got, err, other, "", "555555")
		f.requireGone(f.raw.GetOTPByPhoneNumber(f.ctx, oldPhone))
	})
}

// TestUpsertOTPWithParkedRows: rows other accounts left on a phone number
// neither make a new holder's OTP fail to store (MongoDB's index on the number
// is unique) nor hide it.
func TestUpsertOTPWithParkedRows(t *testing.T) {
	forEachOTPBackend(t, func(t *testing.T, f *otpFixture) {
		phone, bystanderPhone := uniquePhone(), uniquePhone()
		bystander := otpTestEmail("bystander")
		f.put(f.p, bystander, bystanderPhone, "777777")
		var parked []string
		park := func() {
			for i := 0; i < 4; i++ {
				parked = append(parked, otpTestEmail(fmt.Sprintf("parked%d", i)))
				f.put(f.p, parked[len(parked)-1], phone, "000000")
			}
		}

		park()
		victim := otpTestEmail("victim")
		f.put(f.p, victim, phone, "111111")
		got, err := f.p.GetOTPByEmail(f.ctx, victim)
		f.requireOTP(got, err, victim, phone, "111111")

		park()
		f.put(f.p, "", phone, "222222")
		got, err = f.p.GetOTPByPhoneNumber(f.ctx, phone)
		f.requireOTP(got, err, "", phone, "222222")
		for _, e := range append(parked, victim) {
			f.requireGone(f.p.GetOTPByEmail(f.ctx, e))
		}

		// Re-issuing updates the account's own row in place.
		f.put(f.p, "", phone, "333333")
		got, err = f.p.GetOTPByPhoneNumber(f.ctx, phone)
		f.requireOTP(got, err, "", phone, "333333")

		got, err = f.p.GetOTPByEmail(f.ctx, bystander)
		f.requireOTP(got, err, bystander, bystanderPhone, "777777")
	})
}

// TestIdentifierChangeDropsPendingOTP: an account that gives up or adds an
// email or phone number leaves no OTP under its previous identity, however the
// change is written; any other update keeps the pending OTP.
func TestIdentifierChangeDropsPendingOTP(t *testing.T) {
	forEachOTPBackend(t, func(t *testing.T, f *otpFixture) {
		addUser := func(email, phone string) *schemas.User {
			var e, ph *string
			if email != "" {
				e = &email
			}
			if phone != "" {
				ph = &phone
			}
			u, err := f.p.AddUser(f.ctx, newTestUser(e, ph))
			require.NoError(t, err)
			t.Cleanup(func() { _ = f.p.DeleteUser(f.ctx, u) })
			return u
		}
		save := func(u *schemas.User) {
			t.Helper()
			_, err := f.p.UpdateUser(f.ctx, u)
			require.NoError(t, err)
		}

		email, phone := otpTestEmail("change"), uniquePhone()
		u := addUser(email, phone)
		f.put(f.p, email, phone, "111111")
		u.GivenName = refs.NewStringRef("Unrelated")
		save(u)
		got, err := f.p.GetOTPByEmail(f.ctx, email)
		f.requireOTP(got, err, email, phone, "111111")

		phone2 := uniquePhone()
		u.PhoneNumber = &phone2
		save(u)
		f.requireGone(f.p.GetOTPByEmail(f.ctx, email))
		f.requireGone(f.p.GetOTPByPhoneNumber(f.ctx, phone))

		f.put(f.p, email, phone2, "222222")
		email2 := otpTestEmail("change2")
		u.Email = &email2
		save(u)
		f.requireGone(f.p.GetOTPByEmail(f.ctx, email))
		f.requireGone(f.p.GetOTPByPhoneNumber(f.ctx, phone2))

		f.put(f.p, email2, phone2, "333333")
		require.NoError(t, f.p.UpdateUsers(f.ctx, map[string]interface{}{"phone_number": uniquePhone()}, []string{u.ID}))
		f.requireGone(f.p.GetOTPByEmail(f.ctx, email2))
		f.requireGone(f.p.GetOTPByPhoneNumber(f.ctx, phone2))

		// A phone-only account that adds an email: its OTPs are keyed by the
		// email from now on.
		phoneOnly := uniquePhone()
		u2 := addUser("", phoneOnly)
		f.put(f.p, "", phoneOnly, "444444")
		added := otpTestEmail("added")
		u2.Email = &added
		save(u2)
		f.requireGone(f.p.GetOTPByPhoneNumber(f.ctx, phoneOnly))
	})
}
