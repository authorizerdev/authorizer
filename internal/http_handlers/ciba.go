package http_handlers

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// OpenID CIBA Core 1.0, poll mode. Design: authorizerdev/docs
// specs/2026-11-27-ciba-design.md. All request state lives in the memory store
// (no schema change); every key is built from a SHA-256 of the identifier, so
// no hint, handle or auth_req_id is stored in clear.
const (
	cibaKeyPrefix = "ciba:"
	// cibaGraceSeconds keeps a request's record past expires_at so a late poll
	// gets expired_token rather than invalid_grant, and an approval made just
	// before expiry can still be redeemed.
	cibaGraceSeconds = 600
	// cibaAuthReqIDBytes / cibaApprovalIDBytes are the entropy of the two
	// independent handles: auth_req_id (held by the agent) and the approval id
	// (in the link sent to the user).
	cibaAuthReqIDBytes  = 32
	cibaApprovalIDBytes = 16
	// cibaMaxBindingMessage is the binding_message limit in characters. CIBA
	// §7.1: it "SHOULD be relatively short".
	cibaMaxBindingMessage = 64
	// authorization_details limits (RFC 9396).
	cibaMaxAuthDetails      = 5
	cibaMaxAuthDetailsBytes = 4096
	cibaMaxDetailKey        = 64
	cibaMaxDetailString     = 256
	// cibaClientRatePerMinute is the per-client request rate. Over it is
	// access_denied (403): it is independent of the user, so it is no oracle.
	cibaClientRatePerMinute = 60
	// cibaIDTokenHintMaxExpired is how long after exp an id_token_hint is still
	// accepted (CIBA §14: "for some reasonable period").
	cibaIDTokenHintMaxExpired = 30 * 24 * time.Hour
	// Blocks after a deny: 1 hour, or 24 hours for "deny and block".
	cibaDenyBlockSeconds    = 3600
	cibaDenyAndBlockSeconds = 24 * 3600
	// cibaSlowDownStep is the interval increase per slow_down (CIBA §11).
	cibaSlowDownStep = 5
	// cibaFormStatePrefix namespaces the approval page's single-use form token.
	cibaFormStatePrefix = "ciba_form:"
)

// cibaRequest is one backchannel authentication request.
type cibaRequest struct {
	// ClientID is the requesting client's public client_id.
	ClientID   string `json:"client_id"`
	ClientName string `json:"client_name"`
	// UserID is empty for a request that can never be approved (unknown,
	// revoked, out-of-org, capped or blocked user): it still answers like a
	// real one and ends in expired_token, so it is no oracle.
	UserID               string          `json:"user_id,omitempty"`
	Scopes               []string        `json:"scopes"`
	Resource             string          `json:"resource"`
	BindingMessage       string          `json:"binding_message"`
	AuthorizationDetails json.RawMessage `json:"authorization_details,omitempty"`
	Interval             int64           `json:"interval"`
	ExpiresAt            int64           `json:"expires_at"`
	// CreatedAt is when the request was made, for the time-to-decision metric.
	CreatedAt int64 `json:"created_at"`
}

// cibaDecision is the user's decision on a request, written once.
type cibaDecision struct {
	Approved bool `json:"approved"`
	// AuthTime and LoginMethod describe the sign-in that approved, and become
	// the ID token's auth_time and amr.
	AuthTime    int64  `json:"auth_time"`
	LoginMethod string `json:"login_method"`
	DecidedAt   int64  `json:"decided_at"`
}

// cibaFormState is what the approval page stores per render (CSRF token).
type cibaFormState struct {
	ReqHash      string `json:"req_hash"`
	UserID       string `json:"user_id"`
	SessionNonce string `json:"session_nonce"`
}

func cibaHash(v string) string {
	sum := sha256.Sum256([]byte(v))
	return hex.EncodeToString(sum[:])
}

func cibaReqKey(reqHash string) string       { return cibaKeyPrefix + "req:" + reqHash }
func cibaApprovalKey(idHash string) string   { return cibaKeyPrefix + "approval:" + idHash }
func cibaDecisionKey(reqHash string) string  { return cibaKeyPrefix + "decision:" + reqHash }
func cibaRedeemedKey(reqHash string) string  { return cibaKeyPrefix + "redeemed:" + reqHash }
func cibaPollKey(reqHash string) string      { return cibaKeyPrefix + "poll:" + reqHash }
func cibaSlowdownsKey(reqHash string) string { return cibaKeyPrefix + "slowdowns:" + reqHash }
func cibaExpiredKey(reqHash string) string   { return cibaKeyPrefix + "expired:" + reqHash }
func cibaBlockKey(clientID, userHash string) string {
	return cibaKeyPrefix + "block:" + clientID + ":" + userHash
}

// cibaStrongBlockKey holds the 24-hour "deny and block". It is separate from
// the 1-hour block so a later plain deny can never shorten it.
func cibaStrongBlockKey(clientID, userHash string) string {
	return cibaKeyPrefix + "block24:" + clientID + ":" + userHash
}
func cibaCapKey(clientID, userHash string, window int64) string {
	return fmt.Sprintf("%scap:%s:%s:%d", cibaKeyPrefix, clientID, userHash, window)
}
func cibaCapTotalKey(userHash string, window int64) string {
	return fmt.Sprintf("%scaptotal:%s:%d", cibaKeyPrefix, userHash, window)
}

// cibaCapShadowKey is incremented by requests that will not be delivered, in
// place of cibaCapTotalKey, so both paths perform the same storage operation.
func cibaCapShadowKey(userHash string, window int64) string {
	return fmt.Sprintf("%scapshadow:%s:%d", cibaKeyPrefix, userHash, window)
}

// cibaRateKey includes the minute, so IncrementCache refreshing the TTL can
// never slide the window.
func cibaRateKey(clientID string, minute int64) string {
	return fmt.Sprintf("%srate:%s:%d", cibaKeyPrefix, clientID, minute)
}

// cibaRandomHandle returns n random bytes, base64url without padding.
func cibaRandomHandle(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// loadCIBARequest returns the request stored under reqHash, or nil when there
// is none.
func (h *httpProvider) loadCIBARequest(reqHash string) (*cibaRequest, error) {
	raw, err := h.MemoryStoreProvider.GetCache(cibaReqKey(reqHash))
	if err != nil {
		return nil, err
	}
	if raw == "" {
		return nil, nil
	}
	var req cibaRequest
	if err := json.Unmarshal([]byte(raw), &req); err != nil {
		return nil, err
	}
	return &req, nil
}

// loadCIBADecision returns the decision on reqHash, or nil when undecided.
func (h *httpProvider) loadCIBADecision(reqHash string) (*cibaDecision, error) {
	raw, err := h.MemoryStoreProvider.GetCache(cibaDecisionKey(reqHash))
	if err != nil {
		return nil, err
	}
	if raw == "" {
		return nil, nil
	}
	var d cibaDecision
	if err := json.Unmarshal([]byte(raw), &d); err != nil {
		return nil, err
	}
	return &d, nil
}

// cibaUserIDPattern is a canonical lowercase UUID, the form of every
// Authorizer user id. login_hint must match it exactly, so encoding variants
// of one id cannot multiply the per-user caps.
var cibaUserIDPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// cibaSafeText reports whether s is valid UTF-8 with no control (Cc), format
// (Cf) or line/paragraph separator (Zl, Zp) characters. Cf covers bidi
// overrides and zero-width characters, which could make a message display
// differently from what it says.
func cibaSafeText(s string) bool {
	if !utf8.ValidString(s) {
		return false
	}
	for _, r := range s {
		if unicode.Is(unicode.Cc, r) || unicode.Is(unicode.Cf, r) ||
			unicode.Is(unicode.Zl, r) || unicode.Is(unicode.Zp, r) {
			return false
		}
	}
	return true
}

// validBindingMessage checks the binding message rules (required by this
// profile, at most 64 characters, cibaSafeText).
func validBindingMessage(msg string) bool {
	return msg != "" && utf8.RuneCountInString(msg) <= cibaMaxBindingMessage && cibaSafeText(msg)
}

// rfc9396StringArrayFields are the RFC 9396 §2.2 common fields that are
// arrays of strings; identifier (§2.2) is a string.
var rfc9396StringArrayFields = map[string]bool{
	"locations": true, "actions": true, "datatypes": true, "privileges": true,
}

var errInvalidAuthorizationDetails = errors.New("invalid authorization_details")

// parseAuthorizationDetails validates an RFC 9396 authorization_details value
// for a CIBA request and returns it with numbers kept exactly (json.Number).
//
// Every object's type must be one of allowedTypes: RFC 9396 §5, "The AS MUST
// refuse to process any unknown authorization details type". Each listed type
// has the same definition here: the §2.2 common fields with their types, plus
// other fields whose values are strings, numbers, booleans or arrays of
// strings, one level deep.
func parseAuthorizationDetails(raw string, allowedTypes []string) ([]map[string]interface{}, error) {
	if len(raw) > cibaMaxAuthDetailsBytes {
		return nil, errInvalidAuthorizationDetails
	}
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.UseNumber()
	var details []map[string]interface{}
	if err := dec.Decode(&details); err != nil || dec.More() {
		return nil, errInvalidAuthorizationDetails
	}
	if len(details) == 0 || len(details) > cibaMaxAuthDetails {
		return nil, errInvalidAuthorizationDetails
	}
	allowed := map[string]bool{}
	for _, t := range allowedTypes {
		allowed[strings.TrimSpace(t)] = true
	}
	validString := func(s string) bool {
		return utf8.RuneCountInString(s) <= cibaMaxDetailString && cibaSafeText(s)
	}
	for _, d := range details {
		if d == nil {
			return nil, errInvalidAuthorizationDetails
		}
		typ, ok := d["type"].(string)
		if !ok || typ == "" || !allowed[typ] {
			return nil, errInvalidAuthorizationDetails
		}
		for k, v := range d {
			if k == "" || utf8.RuneCountInString(k) > cibaMaxDetailKey || !cibaSafeText(k) {
				return nil, errInvalidAuthorizationDetails
			}
			switch val := v.(type) {
			case string:
				if rfc9396StringArrayFields[k] || !validString(val) {
					return nil, errInvalidAuthorizationDetails
				}
			case json.Number, bool:
				if rfc9396StringArrayFields[k] || k == "type" || k == "identifier" {
					return nil, errInvalidAuthorizationDetails
				}
			case []interface{}:
				if k == "type" || k == "identifier" {
					return nil, errInvalidAuthorizationDetails
				}
				for _, item := range val {
					s, ok := item.(string)
					if !ok || !validString(s) {
						return nil, errInvalidAuthorizationDetails
					}
				}
			default:
				return nil, errInvalidAuthorizationDetails
			}
		}
	}
	return details, nil
}

// decodeAuthorizationDetails reverses the stored form, keeping numbers exact.
func decodeAuthorizationDetails(raw json.RawMessage) []map[string]interface{} {
	if len(raw) == 0 {
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var details []map[string]interface{}
	if err := dec.Decode(&details); err != nil {
		return nil
	}
	return details
}

// cibaDetailRow is one line of the action shown to the user.
type cibaDetailRow struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

// displayAuthorizationDetails flattens authorization_details into rows for
// the approval page and email: type first, then the other fields by name.
func displayAuthorizationDetails(details []map[string]interface{}) []cibaDetailRow {
	var rows []cibaDetailRow
	for _, d := range details {
		rows = append(rows, cibaDetailRow{Key: "type", Value: fmt.Sprint(d["type"])})
		keys := make([]string, 0, len(d))
		for k := range d {
			if k != "type" {
				keys = append(keys, k)
			}
		}
		sort.Strings(keys)
		for _, k := range keys {
			value := ""
			if arr, ok := d[k].([]interface{}); ok {
				parts := make([]string, 0, len(arr))
				for _, item := range arr {
					parts = append(parts, fmt.Sprint(item))
				}
				value = strings.Join(parts, ", ")
			} else {
				value = fmt.Sprint(d[k])
			}
			rows = append(rows, cibaDetailRow{Key: k, Value: value})
		}
	}
	return rows
}

// isUnderAuthorizerURL reports whether resource is this server's own URL or a
// URL under it. CIBA tokens are only for external resource servers: at
// Authorizer's own API they would bypass the two-key rule for authorizer:
// scopes (delegatedscope.go), because CIBA has no user token.
func isUnderAuthorizerURL(resource, base string) bool {
	r, err := url.Parse(resource)
	if err != nil {
		return true
	}
	b, err := url.Parse(base)
	if err != nil {
		return true
	}
	// Same server = same host and port. Letter case and a trailing dot do not
	// make a host different, and the default ports 80 and 443 count as one
	// (a TLS-terminating proxy commonly serves both), so http/https and an
	// explicit :443 cannot dodge the check. A different explicit port is a
	// different server — which is how local development runs an API next to
	// Authorizer on localhost.
	host := func(u *url.URL) string { return strings.TrimSuffix(strings.ToLower(u.Hostname()), ".") }
	port := func(u *url.URL) string {
		if p := u.Port(); p != "" && p != "80" && p != "443" {
			return p
		}
		return "default"
	}
	if host(r) != host(b) || port(r) != port(b) {
		return false
	}
	basePath := strings.TrimRight(b.Path, "/")
	resPath := strings.TrimRight(r.Path, "/")
	return basePath == "" || resPath == basePath || strings.HasPrefix(resPath, basePath+"/")
}

// audContains reports whether a JWT aud claim (string or array) contains v.
func audContains(aud interface{}, v string) bool {
	switch a := aud.(type) {
	case string:
		return a == v
	case []interface{}:
		for _, item := range a {
			if s, ok := item.(string); ok && s == v {
				return true
			}
		}
	}
	return false
}
