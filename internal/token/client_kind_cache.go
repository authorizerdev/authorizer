package token

import (
	"sync"
	"time"
)

const (
	// clientKindCacheTTL bounds how long firstPartyAudienceOK trusts an earlier
	// client-registry answer for a token audience. A client's Kind never
	// changes after creation, so a cached Kind is never wrong; the only answer
	// that can go stale is existence. A DELETED client's tokens therefore stay
	// accepted at the first-party APIs for up to this long after the delete (on
	// each instance that had looked the client up) — the same order as the
	// access tokens themselves, and the price of not reading the client row on
	// every authenticated request.
	clientKindCacheTTL = 60 * time.Second
	// clientKindCacheMaxEntries caps memory. Entries are only created for
	// audiences of tokens that already passed signature, session and subject
	// checks, so the set is bounded by real clients; the cap is a backstop.
	clientKindCacheMaxEntries = 4096
)

// clientKindEntry is one cached client-registry answer for an audience.
type clientKindEntry struct {
	exists  bool
	kind    string
	expires time.Time
}

// clientKindCache is a small TTL cache of client_id -> (exists, kind). The
// zero value is ready to use. Lookup FAILURES are never cached: a storage
// error must be retried, not remembered.
type clientKindCache struct {
	mu sync.Mutex
	m  map[string]clientKindEntry
	// now is the clock; nil means time.Now. Tests set it.
	now func() time.Time
}

func (c *clientKindCache) clock() time.Time {
	if c.now != nil {
		return c.now()
	}
	return time.Now()
}

func (c *clientKindCache) get(clientID string) (clientKindEntry, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.m[clientID]
	if !ok {
		return clientKindEntry{}, false
	}
	if !c.clock().Before(e.expires) {
		delete(c.m, clientID)
		return clientKindEntry{}, false
	}
	return e, true
}

func (c *clientKindCache) put(clientID string, exists bool, kind string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.clock()
	if c.m == nil {
		c.m = make(map[string]clientKindEntry)
	}
	if _, ok := c.m[clientID]; !ok && len(c.m) >= clientKindCacheMaxEntries {
		for id, e := range c.m {
			if !now.Before(e.expires) {
				delete(c.m, id)
			}
		}
		if len(c.m) >= clientKindCacheMaxEntries {
			// Still full of live entries: start over rather than track recency.
			// Costs one extra lookup per audience, never a wrong answer.
			c.m = make(map[string]clientKindEntry)
		}
	}
	c.m[clientID] = clientKindEntry{exists: exists, kind: kind, expires: now.Add(clientKindCacheTTL)}
}
