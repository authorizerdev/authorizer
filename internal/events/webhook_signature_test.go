package events

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/authorizerdev/authorizer/internal/config"
	"github.com/authorizerdev/authorizer/internal/constants"
	"github.com/authorizerdev/authorizer/internal/storage"
	"github.com/authorizerdev/authorizer/internal/storage/schemas"
)

type webhookTestStore struct {
	storage.Provider
	hooks []*schemas.Webhook
}

func (s *webhookTestStore) GetWebhookByEventName(_ context.Context, _ string) ([]*schemas.Webhook, error) {
	return s.hooks, nil
}

func (s *webhookTestStore) AddWebhookLog(_ context.Context, l *schemas.WebhookLog) (*schemas.WebhookLog, error) {
	return l, nil
}

type webhookDelivery struct {
	body []byte
	hdr  http.Header
}

// deliverTwice sends two identical user.login events to a loopback sink and
// returns what the sink received. customHeaders is the webhook's admin-set
// header JSON. Env=e2e only so the delivery may reach the httptest loopback
// sink; the signing path is the same as in production.
func deliverTwice(t *testing.T, secret, customHeaders string) []webhookDelivery {
	t.Helper()
	var mu sync.Mutex
	var deliveries []webhookDelivery
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		deliveries = append(deliveries, webhookDelivery{b, r.Header.Clone()})
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)

	log := zerolog.Nop()
	cfg := &config.Config{Env: constants.E2EEnv, ClientSecret: secret}
	st := &webhookTestStore{hooks: []*schemas.Webhook{{
		ID: "wh1", EventName: constants.UserLoginWebhookEvent, EndPoint: srv.URL, Enabled: true, Headers: customHeaders,
	}}}
	p, err := New(cfg, &Dependencies{Log: &log, StorageProvider: st})
	require.NoError(t, err)

	email := "user@example.com"
	user := &schemas.User{ID: "u1", Email: &email, CreatedAt: 1, UpdatedAt: 1}
	require.NoError(t, p.RegisterEvent(context.Background(), constants.UserLoginWebhookEvent, "basic_auth", user))
	require.NoError(t, p.RegisterEvent(context.Background(), constants.UserLoginWebhookEvent, "basic_auth", user))
	require.Len(t, deliveries, 2)
	return deliveries
}

// verifyStandardWebhook is a receiver-side check written from the documented
// procedure, not from the sender's helper.
func verifyStandardWebhook(secret string, h http.Header, body []byte, now time.Time, tolerance time.Duration) bool {
	id, ts, sigs := h.Get("webhook-id"), h.Get("webhook-timestamp"), h.Get("webhook-signature")
	if id == "" || ts == "" || sigs == "" {
		return false
	}
	unix, err := strconv.ParseInt(ts, 10, 64)
	if err != nil {
		return false
	}
	if d := now.Sub(time.Unix(unix, 0)); d > tolerance || d < -tolerance {
		return false
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(id + "." + ts + "." + string(body)))
	want := base64.StdEncoding.EncodeToString(mac.Sum(nil))
	for _, s := range strings.Split(sigs, " ") {
		if v, sig, ok := strings.Cut(s, ","); ok && v == "v1" && hmac.Equal([]byte(sig), []byte(want)) {
			return true
		}
	}
	return false
}

func TestWebhookDeliveriesCarryTimestampedSignature(t *testing.T) {
	const secret = "client-secret"
	d := deliverTwice(t, secret, "{}")
	now := time.Now()

	t.Run("each delivery has a unique id and signature", func(t *testing.T) {
		for _, x := range d {
			assert.NotEmpty(t, x.hdr.Get("webhook-id"))
			assert.NotEmpty(t, x.hdr.Get("webhook-timestamp"))
			assert.True(t, strings.HasPrefix(x.hdr.Get("webhook-signature"), "v1,"))
		}
		assert.NotEqual(t, d[0].hdr.Get("webhook-id"), d[1].hdr.Get("webhook-id"))
		assert.NotEqual(t, d[0].hdr.Get("webhook-signature"), d[1].hdr.Get("webhook-signature"),
			"two distinct deliveries must not carry identical signatures")
	})

	t.Run("signature verifies", func(t *testing.T) {
		for _, x := range d {
			assert.True(t, verifyStandardWebhook(secret, x.hdr, x.body, now, 5*time.Minute))
		}
	})

	t.Run("wrong secret fails", func(t *testing.T) {
		assert.False(t, verifyStandardWebhook("other-secret", d[0].hdr, d[0].body, now, 5*time.Minute))
	})

	t.Run("tampered timestamp fails", func(t *testing.T) {
		h := d[0].hdr.Clone()
		ts, err := strconv.ParseInt(h.Get("webhook-timestamp"), 10, 64)
		require.NoError(t, err)
		h.Set("webhook-timestamp", strconv.FormatInt(ts+1, 10))
		assert.False(t, verifyStandardWebhook(secret, h, d[0].body, now, 5*time.Minute))
	})

	t.Run("id swapped from another delivery fails", func(t *testing.T) {
		h := d[0].hdr.Clone()
		h.Set("webhook-id", d[1].hdr.Get("webhook-id"))
		assert.False(t, verifyStandardWebhook(secret, h, d[0].body, now, 5*time.Minute))
	})

	t.Run("tampered body fails", func(t *testing.T) {
		body := append([]byte{}, d[0].body...)
		body[len(body)-2] ^= 1
		assert.False(t, verifyStandardWebhook(secret, d[0].hdr, body, now, 5*time.Minute))
	})

	t.Run("replay outside the tolerance window fails", func(t *testing.T) {
		assert.False(t, verifyStandardWebhook(secret, d[0].hdr, d[0].body, now.Add(10*time.Minute), 5*time.Minute))
	})

	t.Run("legacy X-Authorizer-Signature is unchanged", func(t *testing.T) {
		for _, x := range d {
			mac := hmac.New(sha256.New, []byte(secret))
			mac.Write(x.body)
			assert.Equal(t, hex.EncodeToString(mac.Sum(nil)), x.hdr.Get("X-Authorizer-Signature"))
		}
	})
}

// Admin-configured webhook headers must not replace the signature headers.
func TestWebhookTimestampedSignatureNotOverriddenByCustomHeaders(t *testing.T) {
	const secret = "client-secret"
	d := deliverTwice(t, secret, `{"webhook-id":"fixed","webhook-timestamp":"1","webhook-signature":"v1,forged","X-Custom":"kept"}`)
	for _, x := range d {
		assert.Equal(t, "kept", x.hdr.Get("X-Custom"))
		assert.NotEqual(t, "fixed", x.hdr.Get("webhook-id"))
		assert.True(t, verifyStandardWebhook(secret, x.hdr, x.body, time.Now(), 5*time.Minute))
	}
}

// The signature format matches the Standard Webhooks reference vector
// (https://github.com/standard-webhooks/standard-webhooks/blob/main/spec/standard-webhooks.md).
func TestTimestampedWebhookSignatureFormat(t *testing.T) {
	key, err := base64.StdEncoding.DecodeString("MfKQ9r8GKYqrTwjUPD8ILPZIo2LaLaSw")
	require.NoError(t, err)
	got := timestampedWebhookSignature(key, "msg_p5jXN8AQM9LWM0D4loKWxJek", "1614265330", []byte(`{"test": 2432232314}`))
	assert.Equal(t, "v1,g0hM9SsE+OTPJTGt/tmIKtSyZlE3uFJELVlNIOLJ1OE=", got)
}

// TestLegacyWebhookSignatureBindsDelivery: receivers that verify only the
// X-Authorizer-Signature header sign-check the body alone. The body therefore
// carries the delivery id and timestamp, so two deliveries of the same event
// never share a signature and a receiver can reject a stale or repeated one.
func TestLegacyWebhookSignatureBindsDelivery(t *testing.T) {
	const secret = "client-secret"
	d := deliverTwice(t, secret, "{}")

	assert.NotEqual(t, d[0].hdr.Get("X-Authorizer-Signature"), d[1].hdr.Get("X-Authorizer-Signature"),
		"two deliveries of the same event must not carry the same legacy signature")
	for _, x := range d {
		var body map[string]any
		require.NoError(t, json.Unmarshal(x.body, &body))
		assert.Equal(t, x.hdr.Get("webhook-id"), body["delivery_id"], "body delivery_id matches the webhook-id header")
		ts, ok := body["timestamp"].(float64)
		require.True(t, ok, "body carries a numeric timestamp")
		assert.Equal(t, x.hdr.Get("webhook-timestamp"), strconv.FormatInt(int64(ts), 10), "body timestamp matches the header")
		assert.InDelta(t, time.Now().Unix(), int64(ts), 60)
		// The existing fields are still there, unchanged.
		assert.Equal(t, "wh1", body["webhook_id"])
		assert.Equal(t, constants.UserLoginWebhookEvent, body["event_name"])
		assert.NotNil(t, body["user"])
	}
}
