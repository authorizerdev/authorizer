package in_memory

import (
	"github.com/authorizerdev/authorizer/internal/constants"
	"github.com/authorizerdev/authorizer/internal/memory_store/memerr"
)

// SetUserSession sets the user session for given user identifier in form recipe:user_id
func (c *provider) SetUserSession(userId, key, token string, expiration int64) error {
	c.sessionStore.Set(userId, key, token, expiration)
	return nil
}

// GetUserSession returns value for given session token
func (c *provider) GetUserSession(userId, key string) (string, error) {
	val := c.sessionStore.Get(userId, key)
	if val == "" {
		return "", memerr.ErrNotFound
	}
	return val, nil
}

// DeleteAllUserSessions deletes all the user sessions, pending MFA sessions
// included, from in-memory store.
func (c *provider) DeleteAllUserSessions(userId string) error {
	c.sessionStore.RemoveAll(userId)
	c.mfasessionStore.RemoveAll(userId)
	return nil
}

// DeleteUserSession deletes the user session from the in-memory store.
// ClaimRefreshToken atomically consumes the refresh-token entry for this nonce
// and reports whether this call consumed it (see memory_store.Provider).
func (c *provider) ClaimRefreshToken(userId, nonce string) (bool, error) {
	return c.sessionStore.Claim(userId, constants.TokenTypeRefreshToken+"_"+nonce), nil
}

func (c *provider) DeleteUserSession(userId, key string) error {
	keys := []string{
		constants.TokenTypeSessionToken + "_" + key,
		constants.TokenTypeAccessToken + "_" + key,
		constants.TokenTypeRefreshToken + "_" + key,
	}

	for _, k := range keys {
		c.sessionStore.Remove(userId, k)
	}
	return nil
}

// DeleteSessionForNamespace to delete session for a given namespace example google,github
func (c *provider) DeleteSessionForNamespace(namespace string) error {
	_ = c.sessionStore.RemoveByNamespace(namespace)
	return nil
}

// SetMfaSession sets the mfa session, storing purpose as its value.
func (c *provider) SetMfaSession(userId, key, purpose string, expiration int64) error {
	c.mfasessionStore.Set(userId, key, purpose, expiration)
	return nil
}

// GetMfaSession returns value of given mfa session
func (c *provider) GetMfaSession(userId, key string) (string, error) {
	val := c.mfasessionStore.Get(userId, key)
	if val == "" {
		return "", memerr.ErrNotFound
	}
	return val, nil
}

// GetAllMfaSessions returns all mfa sessions for given userId
func (c *provider) GetAllMfaSessions(userId string) ([]string, error) {
	values := c.mfasessionStore.GetAll(userId)
	if len(values) == 0 {
		return nil, memerr.ErrNotFound
	}
	return values, nil
}

// DeleteMfaSession deletes given mfa session from in-memory store.
func (c *provider) DeleteMfaSession(userId, key string) error {
	c.mfasessionStore.Remove(userId, key)
	return nil
}

// GetMfaSessionOwner resolves the userID and purpose for a bare mfa session key.
func (c *provider) GetMfaSessionOwner(key string) (string, string, error) {
	ownerKey, value, found := c.mfasessionStore.FindOwnerBySuffix(key)
	if !found {
		return "", "", memerr.ErrNotFound
	}
	return ownerKey, value, nil
}

// SetState sets the state in the in-memory store.
func (c *provider) SetState(key, state string) error {
	c.mutex.Lock()
	defer c.mutex.Unlock()

	c.stateStore.Set(key, state)

	return nil
}

// GetState gets the state from the in-memory store.
func (c *provider) GetState(key string) (string, error) {
	return c.stateStore.Get(key), nil
}

// RemoveState removes the state from the in-memory store.
func (c *provider) RemoveState(key string) error {
	c.stateStore.Remove(key)
	return nil
}

// GetAndRemoveState atomically retrieves and deletes the state from the in-memory store.
func (c *provider) GetAndRemoveState(key string) (string, error) {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	val := c.stateStore.GetAndRemove(key)
	if val == "" {
		return "", memerr.ErrNotFound
	}
	return val, nil
}

// GetAllData returns all the data from the in-memory store
// This is used for testing purposes only
func (c *provider) GetAllData() (map[string]string, error) {
	// Get all data from the session store and mfa session store
	// and merge them into a single map
	data := make(map[string]string)
	for k, v := range c.sessionStore.GetAllData() {
		data[k] = v
	}
	for k, v := range c.mfasessionStore.GetAllData() {
		data[k] = v
	}
	return data, nil
}
