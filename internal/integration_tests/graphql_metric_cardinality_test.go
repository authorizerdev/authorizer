package integration_tests

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/authorizerdev/authorizer/internal/constants"
	"github.com/authorizerdev/authorizer/internal/metrics"
)

func graphQLMetricsRouter(t *testing.T) *gin.Engine {
	t.Helper()
	cfg := getTestConfig()
	cfg.EnableGraphQLIntrospection = true
	ts := initTestSetup(t, cfg)
	router := gin.New()
	router.Use(ts.HttpProvider.ContextMiddleware())
	router.Use(ts.HttpProvider.CORSMiddleware())
	router.Use(ts.HttpProvider.CSRFMiddleware())
	router.Use(ts.HttpProvider.ClientCheckMiddleware())
	router.POST("/graphql", ts.HttpProvider.GraphqlHandler())
	return router
}

func postGraphQL(t *testing.T, router *gin.Engine, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/graphql", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", "http://localhost:3000")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	return w
}

type graphQLSeriesCount struct{ duration, ops, errs int }

func countGraphQLSeries() graphQLSeriesCount {
	return graphQLSeriesCount{
		duration: testutil.CollectAndCount(metrics.GraphQLRequestDuration),
		ops:      testutil.CollectAndCount(metrics.APIOperationsTotal),
		errs:     testutil.CollectAndCount(metrics.GraphQLErrorsTotal),
	}
}

// Client-chosen operation names must not mint metric label values: an
// unauthenticated caller could otherwise grow server memory without bound.
func TestGraphQLOperationNameDoesNotMintMetricLabels(t *testing.T) {
	router := graphQLMetricsRouter(t)
	before := countGraphQLSeries()
	const n = 5000
	for i := 0; i < n; i++ {
		name := fmt.Sprintf("Op%d", i)
		w := postGraphQL(t, router, fmt.Sprintf(`{"operationName":%q,"query":"query %s { meta { version } }"}`, name, name))
		require.Equal(t, http.StatusOK, w.Code)
	}
	after := countGraphQLSeries()
	assert.LessOrEqual(t, after.duration-before.duration, 1)
	assert.LessOrEqual(t, after.ops-before.ops, 1)
	assert.Equal(t, 0, after.errs-before.errs)
	assert.Greater(t, testutil.ToFloat64(metrics.APIOperationsTotal.WithLabelValues(constants.ProtocolGraphQL, "meta", metrics.OperationStatusOK)), 0.0)
}

func TestGraphQLOperationLabelEdgeCases(t *testing.T) {
	router := graphQLMetricsRouter(t)

	t.Run("anonymous_operation", func(t *testing.T) {
		before := testutil.ToFloat64(metrics.APIOperationsTotal.WithLabelValues(constants.ProtocolGraphQL, "meta", metrics.OperationStatusOK))
		postGraphQL(t, router, `{"query":"{ meta { version } }"}`)
		assert.Equal(t, before+1, testutil.ToFloat64(metrics.APIOperationsTotal.WithLabelValues(constants.ProtocolGraphQL, "meta", metrics.OperationStatusOK)))
	})

	t.Run("multi_root_field_combinations_share_one_label", func(t *testing.T) {
		before := countGraphQLSeries()
		roots := []string{"meta { version }", "__typename", "a: meta { client_id }"}
		for i := 0; i < 50; i++ {
			q := fmt.Sprintf(`query Multi%d { %s %s }`, i, roots[i%3], roots[(i+1)%3])
			postGraphQL(t, router, fmt.Sprintf(`{"operationName":"Multi%d","query":%q}`, i, q))
		}
		after := countGraphQLSeries()
		// At most "multiple" and "meta" (the a: alias pair resolves to meta).
		assert.LessOrEqual(t, after.duration-before.duration, 2)
		assert.Greater(t, testutil.ToFloat64(metrics.APIOperationsTotal.WithLabelValues(constants.ProtocolGraphQL, metrics.GraphQLOperationMultiple, metrics.OperationStatusOK)), 0.0)
	})

	t.Run("introspection", func(t *testing.T) {
		before := testutil.ToFloat64(metrics.APIOperationsTotal.WithLabelValues(constants.ProtocolGraphQL, metrics.GraphQLOperationIntrospection, metrics.OperationStatusOK))
		for i := 0; i < 20; i++ {
			postGraphQL(t, router, fmt.Sprintf(`{"operationName":"I%d","query":"query I%d { __schema { queryType { name } } }"}`, i, i))
		}
		assert.Equal(t, before+20, testutil.ToFloat64(metrics.APIOperationsTotal.WithLabelValues(constants.ProtocolGraphQL, metrics.GraphQLOperationIntrospection, metrics.OperationStatusOK)))
	})

	t.Run("invalid_queries_mint_nothing", func(t *testing.T) {
		before := countGraphQLSeries()
		for i := 0; i < 200; i++ {
			// Unknown root fields and syntax errors never pass validation.
			postGraphQL(t, router, fmt.Sprintf(`{"operationName":"X%d","query":"query X%d { field%d }"}`, i, i, i))
			postGraphQL(t, router, fmt.Sprintf(`{"query":"query { %d"}`, i))
		}
		assert.Equal(t, before, countGraphQLSeries())
	})

	t.Run("error_path_uses_bounded_label", func(t *testing.T) {
		before := countGraphQLSeries()
		for i := 0; i < 10; i++ {
			q := fmt.Sprintf(`mutation L%d { login(params: {email: \"nobody%d@test.com\", password: \"wrong\"}) { message } }`, i, i)
			w := postGraphQL(t, router, fmt.Sprintf(`{"operationName":"L%d","query":"%s"}`, i, q))
			require.Equal(t, http.StatusOK, w.Code)
			require.Contains(t, w.Body.String(), `"errors"`)
		}
		after := countGraphQLSeries()
		assert.LessOrEqual(t, after.errs-before.errs, 1)
		assert.LessOrEqual(t, after.duration-before.duration, 1)
		assert.Greater(t, testutil.ToFloat64(metrics.GraphQLErrorsTotal.WithLabelValues("login")), 0.0)
	})
}
