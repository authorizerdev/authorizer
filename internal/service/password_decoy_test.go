package service

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/bcrypt"

	"github.com/authorizerdev/authorizer/internal/config"
	"github.com/authorizerdev/authorizer/internal/constants"
	"github.com/authorizerdev/authorizer/internal/crypto"
	"github.com/authorizerdev/authorizer/internal/graph/model"
	"github.com/authorizerdev/authorizer/internal/memory_store"
	"github.com/authorizerdev/authorizer/internal/refs"
	"github.com/authorizerdev/authorizer/internal/storage/schemas"
)

// recordCompareCosts replaces the decoy comparison with one that only records
// the bcrypt cost it was asked to spend, and returns the recorded costs.
func recordCompareCosts(t *testing.T) *[]int {
	t.Helper()
	var costs []int
	orig := compareHashAndPassword
	compareHashAndPassword = func(hash, _ []byte) error {
		c, err := bcrypt.Cost(hash)
		require.NoError(t, err)
		costs = append(costs, c)
		return bcrypt.ErrMismatchedHashAndPassword // as for a wrong password
	}
	t.Cleanup(func() { compareHashAndPassword = orig })
	return &costs
}

// work is the relative bcrypt work of checking a hash at each cost: it
// doubles with every cost step.
func work(costs ...int) int {
	total := 0
	for _, c := range costs {
		total += 1 << c
	}
	return total
}

// The decoy hash checked for an unknown account must cost the same as a real
// password hash. A cheaper decoy answers faster for accounts that do not exist,
// which lets anyone enumerate registered emails and phone numbers by timing.
func TestLoginDecoyCostMatchesPasswordHashCost(t *testing.T) {
	cost, err := bcrypt.Cost(decoyHash(crypto.PasswordHashCost))
	require.NoError(t, err)
	assert.Equal(t, crypto.PasswordHashCost, cost)

	costs := recordCompareCosts(t)
	(&provider{Config: &config.Config{}}).performDecoyLoginCheck("anything")
	assert.Equal(t, []int{crypto.PasswordHashCost}, *costs)
}

// Signup's "address already registered" path uses the same decoy.
func TestSignupDecoyCostMatchesPasswordHashCost(t *testing.T) {
	costs := recordCompareCosts(t)
	(&provider{Config: &config.Config{}}).performDecoySignupHash()
	assert.Equal(t, []int{crypto.PasswordHashCost}, *costs)
}

// Checking a hash written at a lower cost (cost 10 before 2.4.0) is padded so
// the total work equals one check at PasswordHashCost; otherwise older
// accounts answer faster than the decoy for an unknown account.
func TestPasswordCheckIsPaddedToPasswordHashCost(t *testing.T) {
	for _, stored := range []int{bcrypt.MinCost, 10, 11, crypto.PasswordHashCost, crypto.PasswordHashCost + 1} {
		hash, err := bcrypt.GenerateFromPassword([]byte("pw"), stored)
		require.NoError(t, err)
		costs := recordCompareCosts(t)
		padPasswordCheck(hash, "pw")

		want := work(crypto.PasswordHashCost)
		if stored > crypto.PasswordHashCost {
			want = work(stored)
		}
		assert.Equal(t, want, work(append([]int{stored}, *costs...)...), "stored cost %d", stored)
	}
}

// A stored value that is not a bcrypt hash gets no padding (and no panic).
func TestPasswordCheckPaddingIgnoresNonBcrypt(t *testing.T) {
	costs := recordCompareCosts(t)
	padPasswordCheck([]byte("not-a-bcrypt-hash"), "pw")
	assert.Empty(t, *costs)
}

// hashCostStorage holds verified users by email and phone number.
type hashCostStorage struct {
	inviteStorage
	byEmail map[string]*schemas.User
	byPhone map[string]*schemas.User
}

func (s *hashCostStorage) GetUserByEmail(_ context.Context, email string) (*schemas.User, error) {
	if u, ok := s.byEmail[email]; ok {
		return u, nil
	}
	return nil, errors.New("user not found")
}

func (s *hashCostStorage) GetUserByPhoneNumber(_ context.Context, phone string) (*schemas.User, error) {
	if u, ok := s.byPhone[phone]; ok {
		return u, nil
	}
	return nil, errors.New("user not found")
}

// firstAttemptStore counts every login as the first failed attempt.
type firstAttemptStore struct{ memory_store.Provider }

func (firstAttemptStore) IncrementCache(string, int64) (int64, error) { return 1, nil }

// GetCache reports no recent session revocation.
func (firstAttemptStore) GetCache(string) (string, error) { return "", nil }

// Login and SignUp themselves, not only the helpers, spend one cost-12 check's
// worth of bcrypt work on every path an attacker can tell apart: unknown and
// existing accounts at login, whatever the stored hash's cost, and new and
// already-registered addresses at signup. A path that drops the decoy or the
// padding would answer faster and reveal whether the account exists.
func TestLoginAndSignupSpendEqualBcryptWork(t *testing.T) {
	now := time.Now().Unix()
	user := func(id string, cost int) *schemas.User {
		h, err := bcrypt.GenerateFromPassword([]byte("Password@123"), cost)
		require.NoError(t, err)
		return &schemas.User{
			ID: id, Email: refs.NewStringRef(id + "@authorizer.dev"), PhoneNumber: refs.NewStringRef("+1555000" + id),
			Password: refs.NewStringRef(string(h)), EmailVerifiedAt: &now, PhoneNumberVerifiedAt: &now,
			SignupMethods: constants.AuthRecipeMethodBasicAuth + "," + constants.AuthRecipeMethodMobileBasicAuth,
		}
	}
	cost10, cost12 := user("0010", 10), user("0012", crypto.PasswordHashCost)
	st := &hashCostStorage{
		byEmail: map[string]*schemas.User{*cost10.Email: cost10, *cost12.Email: cost12},
		byPhone: map[string]*schemas.User{*cost10.PhoneNumber: cost10, *cost12.PhoneNumber: cost12},
	}
	cfg := inviteConfig()
	cfg.EnableSignup = true
	cfg.EnableMobileBasicAuthentication = true
	cfg.EnableEmailVerification = true
	p := newInviteProvider(cfg, st, inviteToken{})
	p.MemoryStoreProvider = firstAttemptStore{}

	login := func(email, phone string) func() {
		return func() {
			_, _, err := p.Login(context.Background(), inviteMeta(), &model.LoginRequest{
				Email: refs.NewStringRef(email), PhoneNumber: refs.NewStringRef(phone), Password: "Wrong@12345",
			})
			requireKind(t, err, KindUnauthenticated)
		}
	}
	signup := func(email, phone string) func() {
		return func() {
			_, _, _ = p.SignUp(context.Background(), inviteMeta(), &model.SignUpRequest{
				Email: refs.NewStringRef(email), PhoneNumber: refs.NewStringRef(phone),
				Password: "Password@123", ConfirmPassword: "Password@123",
			})
		}
	}
	for name, run := range map[string]func(){
		"login, unknown email":         login("nobody@authorizer.dev", ""),
		"login, cost-10 email account": login(*cost10.Email, ""),
		"login, cost-12 email account": login(*cost12.Email, ""),
		"login, unknown phone":         login("", "+15559999999"),
		"login, cost-10 phone account": login("", *cost10.PhoneNumber),
		"signup, registered email":     signup(*cost10.Email, ""),
		"signup, registered phone":     signup("", *cost12.PhoneNumber),
	} {
		t.Run(name, func(t *testing.T) {
			costs := recordCompareCosts(t)
			run()
			assert.Equal(t, work(crypto.PasswordHashCost), work(*costs...), "bcrypt costs spent: %v", *costs)
		})
	}
}

// With email verification on, signup answers a registered email exactly as it
// answers a new one. Input checks that do not depend on the account, such as
// the requested roles and redirect URI, must therefore run first: checked
// after the existence lookup, they were reported only for a new email, while
// a registered one got "verification email sent", revealing which was which.
// The redirect URI was even checked after the new user row was written.
func TestSignupRejectsBadInputBeforeCheckingTheAddress(t *testing.T) {
	now := time.Now().Unix()
	existing := &schemas.User{ID: "u1", Email: refs.NewStringRef("taken@authorizer.dev"), EmailVerifiedAt: &now}
	st := &hashCostStorage{byEmail: map[string]*schemas.User{*existing.Email: existing}}
	cfg := inviteConfig()
	cfg.EnableSignup = true
	cfg.EnableEmailVerification = true
	cfg.Roles = []string{"user"}
	p := newInviteProvider(cfg, st, inviteToken{})

	cfg.AllowedOrigins = []string{"https://app.authorizer.dev"}
	for _, email := range []string{"taken@authorizer.dev", "new@authorizer.dev"} {
		res, _, err := p.SignUp(context.Background(), inviteMeta(), &model.SignUpRequest{
			Email: refs.NewStringRef(email), Password: "Password@123", ConfirmPassword: "Password@123",
			Roles: []string{"does-not-exist"},
		})
		assert.Nil(t, res, email)
		requireKind(t, err, KindInvalidArgument)
		assert.Contains(t, err.Error(), "invalid roles", email)

		res, _, err = p.SignUp(context.Background(), inviteMeta(), &model.SignUpRequest{
			Email: refs.NewStringRef(email), Password: "Password@123", ConfirmPassword: "Password@123",
			RedirectURI: refs.NewStringRef("https://elsewhere.example/cb"),
		})
		assert.Nil(t, res, email)
		requireKind(t, err, KindInvalidArgument)
		assert.Contains(t, err.Error(), "invalid redirect URI", email)
	}
	assert.Zero(t, st.addUserCalls, "a rejected signup writes no user")
}

// unreachableStore fails every cache operation, as during a Redis outage.
type unreachableStore struct{ memory_store.Provider }

var errStoreDown = errors.New("simulated: memory store unreachable")

func (unreachableStore) IncrementCache(string, int64) (int64, error) { return 0, errStoreDown }
func (unreachableStore) GetCache(string) (string, error)             { return "", errStoreDown }

// TestLoginDoesNotRevealAccountsDuringAnOutage: with the memory store down, a
// wrong password must be answered as an unknown account is, for the same work.
func TestLoginDoesNotRevealAccountsDuringAnOutage(t *testing.T) {
	now := time.Now().Unix()
	h, err := bcrypt.GenerateFromPassword([]byte("Password@123"), crypto.PasswordHashCost)
	require.NoError(t, err)
	email := "known@authorizer.dev"
	known := &schemas.User{ID: "known", Email: &email, Password: refs.NewStringRef(string(h)), EmailVerifiedAt: &now, SignupMethods: constants.AuthRecipeMethodBasicAuth}
	p := newInviteProvider(inviteConfig(), &hashCostStorage{byEmail: map[string]*schemas.User{email: known}}, inviteToken{})
	p.MemoryStoreProvider = unreachableStore{}

	attempt := func(address string) (string, []int) {
		costs := recordCompareCosts(t)
		_, _, err := p.Login(context.Background(), inviteMeta(), &model.LoginRequest{Email: &address, Password: "Wrong@12345"})
		require.Error(t, err)
		return err.Error(), *costs
	}
	unknownErr, unknownCosts := attempt("unknown@authorizer.dev")
	knownErr, knownCosts := attempt(email)
	assert.Equal(t, unknownErr, knownErr)
	assert.Equal(t, work(unknownCosts...), work(knownCosts...))
}
