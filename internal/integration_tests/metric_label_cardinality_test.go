package integration_tests

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"

	"github.com/authorizerdev/authorizer/internal/metrics"
)

// TestAnonymousCallbacksCannotCreateMetricSeries pins that a value from the URL
// never becomes a Prometheus label. Each new value is a series kept in memory
// until restart, and one that is not valid UTF-8 panics.
func TestAnonymousCallbacksCannotCreateMetricSeries(t *testing.T) {
	ts := initTestSetup(t, getTestConfig())
	r := orgSSORouter(ts)

	hit := func(name string) {
		assert.Equal(t, http.StatusBadRequest, oidcCallback(r, name, "x", "").Code, name)
		serveSSO(r, http.MethodGet, "/oauth_callback/"+name+"?state=x&code=y", nil, "")
	}
	hit("warm-up")
	before := testutil.CollectAndCount(metrics.SecurityEventsTotal)
	for i := range 50 {
		hit(fmt.Sprintf("made-up-%d", i))
	}
	assert.Equal(t, before, testutil.CollectAndCount(metrics.SecurityEventsTotal))
	assert.NotPanics(t, func() { hit("%ff") })
}
