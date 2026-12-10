package metrics

import (
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vektah/gqlparser/v2"
	"github.com/vektah/gqlparser/v2/ast"
	"github.com/vektah/gqlparser/v2/parser"
	"github.com/vektah/gqlparser/v2/validator/rules"
)

const labelTestSchema = `
type Query { meta: String, session: String }
type Mutation { login(email: String): String }
`

func validatedOp(t *testing.T, query string) *ast.OperationDefinition {
	t.Helper()
	schema := gqlparser.MustLoadSchema(&ast.Source{Name: "s.graphql", Input: labelTestSchema})
	doc, errs := gqlparser.LoadQueryWithRules(schema, query, rules.NewDefaultRules())
	require.Empty(t, errs)
	require.Len(t, doc.Operations, 1)
	return doc.Operations[0]
}

func TestGraphQLOperationLabel(t *testing.T) {
	cases := []struct {
		name, query, want string
	}{
		{"anonymous_query", `{ meta }`, "meta"},
		{"named_operation_name_is_ignored", `query WhateverTheClientLikes { meta }`, "meta"},
		{"mutation", `mutation { login(email: "a@b.c") }`, "login"},
		{"alias_is_ignored", `{ x: meta }`, "meta"},
		{"same_field_twice", `{ a: meta b: meta }`, "meta"},
		{"multiple_root_fields", `{ meta session }`, GraphQLOperationMultiple},
		{"introspection_schema", `{ __schema { queryType { name } } }`, GraphQLOperationIntrospection},
		{"introspection_typename", `{ __typename }`, GraphQLOperationIntrospection},
		{"introspection_only_mixed", `{ __typename __schema { queryType { name } } }`, GraphQLOperationIntrospection},
		{"field_plus_introspection", `{ meta __typename }`, GraphQLOperationMultiple},
		{"inline_fragment", `{ ... on Query { session } }`, "session"},
		{"fragment_spread", `query { ...F } fragment F on Query { meta }`, "meta"},
		{"fragment_spread_multi", `query { meta ...F } fragment F on Query { session }`, GraphQLOperationMultiple},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			assert.Equal(t, c.want, GraphQLOperationLabel(validatedOp(t, c.query)))
		})
	}
}

func TestGraphQLOperationLabelUnvalidated(t *testing.T) {
	assert.Equal(t, GraphQLOperationOther, GraphQLOperationLabel(nil))
	// Parsed but never validated against a schema: fields carry no Definition,
	// so a client-chosen field name can never become a label.
	doc, err := parser.ParseQuery(&ast.Source{Input: `{ attackerChosenName }`})
	require.NoError(t, err)
	assert.Equal(t, GraphQLOperationOther, GraphQLOperationLabel(doc.Operations[0]))
	// An operation with no selections.
	assert.Equal(t, GraphQLOperationOther, GraphQLOperationLabel(&ast.OperationDefinition{}))
}

func TestSkipHTTPRequestMetrics(t *testing.T) {
	tests := []struct {
		path string
		skip bool
	}{
		{path: "", skip: false},
		{path: "/api/v1", skip: false},
		{path: "/app", skip: true},
		{path: "/app/", skip: true},
		{path: "/app/static/chunk-abc.js", skip: true},
		{path: "/dashboard", skip: true},
		{path: "/dashboard/", skip: true},
		{path: "/dashboard/users", skip: true},
		{path: "/metrics", skip: true},
		{path: "/static/chunk-vendors.js", skip: true},
		{path: "/assets/chunk-main.hash.js", skip: true},
		{path: "/favicon.ico", skip: true},
		{path: "/icons/favicon-32x32.png", skip: true},
		{path: "/apple-touch-icon.png", skip: true},
		{path: "/PWA/android-chrome-192x192.png", skip: true},
		{path: "/file.woff2", skip: true},
		{path: "/site.webmanifest", skip: true},
		{path: "/app/bundle.js.map", skip: true},
		{path: "/robots.txt", skip: true},
		{path: "/sitemap.xml", skip: true},
		{path: "/humans.txt", skip: true},
		{path: "/security.txt", skip: true},
		{path: "/logo.PNG", skip: true},
		{path: "/image.JPG?query=1", skip: true},
		{path: "/path?query=/app/foo", skip: false},
	}
	for _, tt := range tests {
		name := tt.path
		if name == "" {
			name = "(empty)"
		}
		t.Run(name, func(t *testing.T) {
			got := SkipHTTPRequestMetrics(tt.path)
			assert.Equal(t, tt.skip, got, "path=%q", tt.path)
		})
	}
}

func TestSkipHTTPRequestMetrics_chunkSegment(t *testing.T) {
	// Path segment must be prefixed with "chunk-", not merely contain it.
	assert.False(t, SkipHTTPRequestMetrics("/foo/mychunk-file.js"))
	assert.True(t, SkipHTTPRequestMetrics("/chunk-xyz"))
}

func TestRecordFgaCheck(t *testing.T) {
	// RecordFgaCheckResult maps the boolean decision to the right label.
	allowBefore := testutil.ToFloat64(FgaChecksTotal.WithLabelValues(FgaOpCheckPermissions, FgaResultAllowed))
	RecordFgaCheckResult(FgaOpCheckPermissions, true)
	assert.Equal(t, allowBefore+1,
		testutil.ToFloat64(FgaChecksTotal.WithLabelValues(FgaOpCheckPermissions, FgaResultAllowed)))

	denyBefore := testutil.ToFloat64(FgaChecksTotal.WithLabelValues(FgaOpCheckPermissions, FgaResultDenied))
	RecordFgaCheckResult(FgaOpCheckPermissions, false)
	assert.Equal(t, denyBefore+1,
		testutil.ToFloat64(FgaChecksTotal.WithLabelValues(FgaOpCheckPermissions, FgaResultDenied)))

	errBefore := testutil.ToFloat64(FgaChecksTotal.WithLabelValues(FgaOpCheckPermissions, FgaResultError))
	RecordFgaCheck(FgaOpCheckPermissions, FgaResultError)
	assert.Equal(t, errBefore+1,
		testutil.ToFloat64(FgaChecksTotal.WithLabelValues(FgaOpCheckPermissions, FgaResultError)))
}

func TestRecordFgaOperation(t *testing.T) {
	before := testutil.ToFloat64(FgaOperationsTotal.WithLabelValues(FgaOpWriteModel, FgaResultSuccess))
	RecordFgaOperation(FgaOpWriteModel, FgaResultSuccess)
	assert.Equal(t, before+1,
		testutil.ToFloat64(FgaOperationsTotal.WithLabelValues(FgaOpWriteModel, FgaResultSuccess)))

	errBefore := testutil.ToFloat64(FgaOperationsTotal.WithLabelValues(FgaOpReset, FgaResultError))
	RecordFgaOperation(FgaOpReset, FgaResultError)
	assert.Equal(t, errBefore+1,
		testutil.ToFloat64(FgaOperationsTotal.WithLabelValues(FgaOpReset, FgaResultError)))
}

func TestObserveFgaCheckDuration(t *testing.T) {
	ObserveFgaCheckDuration(FgaOpListPermissions, 0.01)
	ObserveFgaCheckDuration(FgaOpCheckPermissions, 0.02)
	// At least the two observed series are present in the histogram vec.
	assert.GreaterOrEqual(t, testutil.CollectAndCount(FgaCheckDuration), 1)
}
