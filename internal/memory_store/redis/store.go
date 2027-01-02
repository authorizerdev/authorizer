package redis

import (
	"context"
	"errors"
	"fmt"
	"time"

	goredis "github.com/redis/go-redis/v9"

	"github.com/authorizerdev/authorizer/internal/constants"
	"github.com/authorizerdev/authorizer/internal/memory_store/memerr"
)

var (
	// state store prefix
	stateStorePrefix = "authorizer_state:"
)

const mfaSessionPrefix = "mfa_session_"

// mfaOwnerPrefix keys the user id owning an MFA session by the session's key.
// It must not start with mfaSessionPrefix: releases before it was added resolve
// the owner with the glob "mfa_session_*:<key>", and would match both keys
// while sharing this Redis during a rolling deploy.
const mfaOwnerPrefix = "authorizer_mfa_owner:"
const stateTTL = 10 * time.Minute

// SetUserSession sets the user session for given user identifier in form recipe:user_id
func (p *provider) SetUserSession(userId, key, token string, expiration int64) error {
	currentTime := time.Now()
	expireTime := time.Unix(expiration, 0)
	duration := expireTime.Sub(currentTime)
	err := p.store.Set(p.ctx, fmt.Sprintf("%s:%s", userId, key), token, duration).Err()
	if err != nil {
		p.dependencies.Log.Debug().Err(err).Msg("Error saving user session to redis")
		return err
	}
	return nil
}

// GetUserSession returns the user session from redis store.
func (p *provider) GetUserSession(userId, key string) (string, error) {
	data, err := p.store.Get(p.ctx, fmt.Sprintf("%s:%s", userId, key)).Result()
	if err != nil {
		return "", err
	}
	return data, nil
}

// DeleteUserSession deletes the user session from redis store.
// ClaimRefreshToken atomically consumes the refresh-token entry for this nonce
// and reports whether this call consumed it (see memory_store.Provider). Redis
// DEL is atomic and returns the number of keys it actually removed, so exactly
// one concurrent caller can see a non-zero count.
func (p *provider) ClaimRefreshToken(userId, nonce string) (bool, error) {
	key := fmt.Sprintf("%s:%s_%s", userId, constants.TokenTypeRefreshToken, nonce)
	removed, err := p.store.Del(p.ctx, key).Result()
	if err != nil {
		return false, err
	}
	return removed > 0, nil
}

func (p *provider) DeleteUserSession(userId, key string) error {
	keys := []string{
		constants.TokenTypeSessionToken + "_" + key,
		constants.TokenTypeAccessToken + "_" + key,
		constants.TokenTypeRefreshToken + "_" + key,
	}
	// One failure does not stop the rest, but the caller must know that part of
	// the session is still valid.
	var errs []error
	for _, k := range keys {
		if err := p.store.Del(p.ctx, fmt.Sprintf("%s:%s", userId, k)).Err(); err != nil {
			p.dependencies.Log.Debug().Err(err).Msg("Error deleting user session from redis")
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// DeleteAllUserSessions deletes all of a user's sessions from redis.
//
// Session keys are stored as "<sessionStoreKey>:<type>_<nonce>" where
// sessionStoreKey is "<loginMethod>:<userID>" (see token/auth_token.go and
// login.go). The userID is therefore the MIDDLE segment, not the prefix — a
// bare "<userID>:*" glob (the previous pattern) never matched, so revocation
// was a silent no-op on Redis. Match on the colon-bounded ":<userID>:" segment
// so held access tokens and renewable refresh tokens are actually dropped. The
// legacy "<userID>:*" form is also scanned in case any caller stores a session
// keyed directly by user id.
//
// Pending MFA sessions are keyed "<mfaSessionPrefix><userID>:<key>"; neither
// glob above matches those, so they have their own.
//
// A failed scan or delete does not stop the rest, and any failure is reported.
func (p *provider) DeleteAllUserSessions(userID string) error {
	patterns := []string{
		fmt.Sprintf("*:%s:*", userID),                   // "<loginMethod>:<userID>:<type>_<nonce>"
		fmt.Sprintf("%s:*", userID),                     // legacy: keyed directly by user id
		fmt.Sprintf("%s%s:*", mfaSessionPrefix, userID), // pending MFA sessions
	}
	// SCAN covers only the node it is sent to, and a cluster client sends it to
	// a random one, so on a cluster every master has to be scanned.
	if cluster, ok := p.store.(*goredis.ClusterClient); ok {
		return cluster.ForEachMaster(p.ctx, func(_ context.Context, node *goredis.Client) error {
			return p.deleteMatching(node, patterns)
		})
	}
	return p.deleteMatching(p.store, patterns)
}

// deleteMatching deletes every key on node that matches one of patterns.
func (p *provider) deleteMatching(node RedisClient, patterns []string) error {
	var errs []error
	for _, pattern := range patterns {
		var cursor uint64
		for {
			keys, nextCursor, err := node.Scan(p.ctx, cursor, pattern, 100).Result()
			if err != nil {
				p.dependencies.Log.Debug().Err(err).Msg("Error scanning user sessions from redis")
				errs = append(errs, err)
				break
			}
			for _, key := range keys {
				if err := p.store.Del(p.ctx, key).Err(); err != nil {
					p.dependencies.Log.Debug().Err(err).Msg("Error deleting user session from redis")
					errs = append(errs, err)
				}
			}
			cursor = nextCursor
			if cursor == 0 {
				break
			}
		}
	}
	return errors.Join(errs...)
}

// DeleteSessionForNamespace to delete session for a given namespace example google,github
func (p *provider) DeleteSessionForNamespace(namespace string) error {
	res := p.store.Keys(p.ctx, fmt.Sprintf("%s:*", namespace))
	if res.Err() != nil {
		p.dependencies.Log.Debug().Err(res.Err()).Msg("Error getting all user sessions from redis")
		return res.Err()
	}
	keys := res.Val()
	for _, key := range keys {
		err := p.store.Del(p.ctx, key).Err()
		if err != nil {
			p.dependencies.Log.Debug().Err(err).Msg("Error deleting all user sessions from redis")
			continue
		}
	}
	return nil
}

// SetMfaSession sets the mfa session, storing purpose as its value, and its
// owner for GetMfaSessionOwner. The owner goes first, so a session that exists
// always resolves; on its own it grants nothing. They are separate commands
// because the two keys can live on different nodes of a cluster.
func (p *provider) SetMfaSession(userId, key, purpose string, expiration int64) error {
	currentTime := time.Now()
	expireTime := time.Unix(expiration, 0)
	duration := expireTime.Sub(currentTime)
	if err := p.store.Set(p.ctx, mfaOwnerPrefix+key, userId, duration).Err(); err != nil {
		p.dependencies.Log.Debug().Err(err).Msg("Error saving mfa session owner to redis")
		return err
	}
	err := p.store.Set(p.ctx, fmt.Sprintf("%s%s:%s", mfaSessionPrefix, userId, key), purpose, duration).Err()
	if err != nil {
		p.dependencies.Log.Debug().Err(err).Msg("Error saving mfa session to redis")
		return err
	}
	return nil
}

// GetMfaSession returns value of given mfa session
func (p *provider) GetMfaSession(userId, key string) (string, error) {
	data, err := p.store.Get(p.ctx, fmt.Sprintf("%s%s:%s", mfaSessionPrefix, userId, key)).Result()
	if err != nil {
		return "", err
	}
	return data, nil
}

// GetAllMfaSessions returns all mfa sessions for given userId
func (p *provider) GetAllMfaSessions(userId string) ([]string, error) {
	res := p.store.Keys(p.ctx, fmt.Sprintf("%s%s:*", mfaSessionPrefix, userId))
	if res.Err() != nil {
		p.dependencies.Log.Debug().Err(res.Err()).Msg("Error getting all mfa sessions from redis")
		return nil, res.Err()
	}
	keys := res.Val()
	for i := 0; i < len(keys); i++ {
		keys[i] = keys[i][len(mfaSessionPrefix)+len(userId)+1:]
	}
	return keys, nil
}

// DeleteMfaSession deletes given mfa session from in-memory store.
func (p *provider) DeleteMfaSession(userId, key string) error {
	// The session decides; its owner entry alone proves nothing.
	err := p.store.Del(p.ctx, fmt.Sprintf("%s%s:%s", mfaSessionPrefix, userId, key)).Err()
	if err != nil {
		p.dependencies.Log.Debug().Err(err).Msg("Error deleting mfa session from redis")
	}
	if err := p.store.Del(p.ctx, mfaOwnerPrefix+key).Err(); err != nil {
		p.dependencies.Log.Debug().Err(err).Msg("Error deleting mfa session owner from redis")
	}
	return err
}

// GetMfaSessionOwner resolves the userID and purpose for a bare mfa session
// key, without knowing the owning userID. The owner key only says where to
// look: the session key decides whether the session is live, so an owner key
// that outlives a revoked session (DeleteAllUserSessions) resolves nothing.
func (p *provider) GetMfaSessionOwner(key string) (string, string, error) {
	userID, err := p.store.Get(p.ctx, mfaOwnerPrefix+key).Result()
	if err != nil {
		return "", "", mfaOwnerErr(err)
	}
	purpose, err := p.GetMfaSession(userID, key)
	if err != nil {
		return "", "", mfaOwnerErr(err)
	}
	return userID, purpose, nil
}

func mfaOwnerErr(err error) error {
	if errors.Is(err, goredis.Nil) {
		return memerr.ErrNotFound
	}
	return err
}

// SetState sets the state in redis store.
func (p *provider) SetState(key, value string) error {
	// OAuth state should be short-lived; keeping it forever leaks keys in Redis.
	err := p.store.Set(p.ctx, stateStorePrefix+key, value, stateTTL).Err()
	if err != nil {
		p.dependencies.Log.Debug().Err(err).Msg("Error saving state to redis")
		return err
	}

	return nil
}

// GetState gets the state from redis store.
func (p *provider) GetState(key string) (string, error) {
	data, err := p.store.Get(p.ctx, stateStorePrefix+key).Result()
	if err != nil {
		p.dependencies.Log.Debug().Err(err).Msg("Error getting state from redis")
		return "", err
	}

	return data, nil
}

// RemoveState removes the state from redis store.
func (p *provider) RemoveState(key string) error {
	err := p.store.Del(p.ctx, stateStorePrefix+key).Err()
	if err != nil {
		p.dependencies.Log.Debug().Err(err).Msg("Error deleting state from redis")
		return err
	}

	return nil
}

// GetAndRemoveState atomically retrieves and deletes the state from redis.
// Uses a Lua script to guarantee atomicity across GET and DEL.
func (p *provider) GetAndRemoveState(key string) (string, error) {
	fullKey := stateStorePrefix + key
	// Lua script: atomic GET + DEL. Returns nil if key does not exist.
	script := `local v = redis.call('GET', KEYS[1])
if v then redis.call('DEL', KEYS[1]) end
return v`
	result, err := p.store.Eval(p.ctx, script, []string{fullKey}).Result()
	if err != nil {
		p.dependencies.Log.Debug().Err(err).Msg("Error getting and removing state from redis")
		return "", err
	}
	data, ok := result.(string)
	if !ok || data == "" {
		return "", memerr.ErrNotFound
	}
	return data, nil
}

// GetAllData returns all the data from the session store
// This is used for testing purposes only
func (p *provider) GetAllData() (map[string]string, error) {
	res := p.store.Keys(p.ctx, "*")
	if res.Err() != nil {
		p.dependencies.Log.Debug().Err(res.Err()).Msg("Error getting all data from redis")
		return nil, res.Err()
	}
	keys := res.Val()
	data := make(map[string]string)
	for _, key := range keys {
		val, err := p.store.Get(p.ctx, key).Result()
		if err != nil {
			p.dependencies.Log.Debug().Err(err).Msg("Error getting all data from redis")
			continue
		}
		data[key] = val
	}
	return data, nil
}
