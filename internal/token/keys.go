package token

import "sync"

// keyCache keeps the configured signing and verification keys once parsed.
// Parsing a private key also validates it, and every refresh signs three
// tokens. Only keys from the server's own configuration may be looked up here:
// entries are never removed, and the configuration does not change while it runs.
type keyCache struct{ keys sync.Map }

// cachedKey returns the key parse makes of pem, parsing it only once. kind keeps
// keys of different types apart. A failure is not kept.
func cachedKey[K any](c *keyCache, kind, pem string, parse func(string) (K, error)) (K, error) {
	id := kind + "\x00" + pem
	if k, ok := c.keys.Load(id); ok {
		return k.(K), nil
	}
	k, err := parse(pem)
	if err != nil {
		return k, err
	}
	c.keys.Store(id, k)
	return k, nil
}
