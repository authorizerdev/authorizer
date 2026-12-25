package dynamodb

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/aws/smithy-go/middleware"
	"github.com/google/uuid"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"

	"github.com/authorizerdev/authorizer/internal/storage/schemas"
)

// newLocalProvider returns a provider on its own empty DynamoDB Local database
// plus a counter of the Scan calls it makes. It creates no tables. Skips when
// DynamoDB Local is not running on :8000 (make test-dynamodb).
func newLocalProvider(t *testing.T) (*provider, *atomic.Int64) {
	t.Helper()
	conn, err := net.DialTimeout("tcp", "127.0.0.1:8000", time.Second)
	if err != nil {
		t.Skipf("DynamoDB Local not reachable on :8000: %v", err)
	}
	_ = conn.Close()

	scans := &atomic.Int64{}
	countScans := func(s *middleware.Stack) error {
		return s.Initialize.Add(middleware.InitializeMiddlewareFunc("countScans",
			func(ctx context.Context, in middleware.InitializeInput, next middleware.InitializeHandler) (middleware.InitializeOutput, middleware.Metadata, error) {
				if _, ok := in.Parameters.(*dynamodb.ScanInput); ok {
					scans.Add(1)
				}
				return next.HandleInitialize(ctx, in)
			}), middleware.Before)
	}
	// DynamoDB Local keeps a separate database per access key, so these tests
	// can change table indexes without affecting any other test.
	accessKey := "k" + strings.ReplaceAll(uuid.New().String(), "-", "")
	log := zerolog.Nop()
	return &provider{
		dependencies: &Dependencies{Log: &log},
		client: dynamodb.New(dynamodb.Options{
			Region:       "us-east-1",
			BaseEndpoint: aws.String("http://127.0.0.1:8000"),
			Credentials:  credentials.NewStaticCredentialsProvider(accessKey, "key", ""),
			APIOptions:   []func(*middleware.Stack) error{countScans},
		}),
	}, scans
}

func newToken(storedUserID string) *schemas.SessionToken {
	return &schemas.SessionToken{
		ID:        uuid.New().String(),
		UserID:    storedUserID,
		KeyName:   "session_token_key",
		Token:     "tok",
		ExpiresAt: time.Now().Add(time.Minute).Unix(),
	}
}

// TestMarshalSessionTokenUserKey pins which rows enter the user_key index.
func TestMarshalSessionTokenUserKey(t *testing.T) {
	for storedUserID, want := range map[string]string{
		"basic_auth:u1":        "u1",
		"a:b:u1":               "u1",
		"u1":                   "", // found through the user_id index
		"__authorizer_cache__": "", // must not create a second hot partition
		"basic_auth:":          "", // DynamoDB rejects an empty index key
	} {
		item, err := marshalSessionToken(newToken(storedUserID))
		require.NoError(t, err)
		got, ok := item[sessionTokenUserKeyAttr].(*types.AttributeValueMemberS)
		require.Equal(t, want != "", ok, storedUserID)
		if ok {
			require.Equal(t, want, got.Value, storedUserID)
		}
	}
}

func tokenExists(t *testing.T, p *provider, id string) bool {
	t.Helper()
	res, err := p.client.GetItem(context.Background(), &dynamodb.GetItemInput{
		TableName:      aws.String(schemas.Collections.SessionToken),
		Key:            map[string]types.AttributeValue{"id": &types.AttributeValueMemberS{Value: id}},
		ConsistentRead: aws.Bool(true),
	})
	require.NoError(t, err)
	return len(res.Item) > 0
}

// TestDeleteAllSessionTokensByUserIDDoesNotScan is the regression test for
// issue 980: the delete must find a user's tokens under every login method,
// including tokens stored before user_key existed, without a table scan.
func TestDeleteAllSessionTokensByUserIDDoesNotScan(t *testing.T) {
	p, scans := newLocalProvider(t)
	ctx := context.Background()
	require.NoError(t, p.ensureTables(ctx))
	user, other := uuid.New().String(), uuid.New().String()

	var gone []*schemas.SessionToken
	add := func(storedUserID string) *schemas.SessionToken {
		tok := newToken(storedUserID)
		require.NoError(t, p.AddSessionToken(ctx, tok))
		return tok
	}
	// putItem writes the struct alone, which is what older versions stored.
	addKeyless := func(storedUserID string) *schemas.SessionToken {
		tok := newToken(storedUserID)
		require.NoError(t, p.putItem(ctx, schemas.Collections.SessionToken, tok))
		return tok
	}
	gone = append(gone, add(user), add("basic_auth:"+user), add("a_future_method:"+user), addKeyless(user))
	for _, method := range keylessLoginMethods {
		gone = append(gone, addKeyless(method+":"+user))
	}
	claimed := newToken("google:" + user)
	ok, err := p.ClaimSessionToken(ctx, claimed)
	require.NoError(t, err)
	require.True(t, ok)
	gone = append(gone, claimed)
	kept := []*schemas.SessionToken{add("basic_auth:" + other), addKeyless("basic_auth:" + other)}

	scans.Store(0)
	require.NoError(t, p.DeleteAllSessionTokensByUserID(ctx, user))
	require.Zero(t, scans.Load(), "must not scan the session token table")

	for _, tok := range gone {
		require.False(t, tokenExists(t, p, tok.ID), "%q should be deleted", tok.UserID)
	}
	for _, tok := range kept {
		require.True(t, tokenExists(t, p, tok.ID), "%q belongs to another user", tok.UserID)
	}

	// An id containing ":" shares its last segment with others; only its own
	// tokens may go.
	colon, sibling := add("basic_auth:x:"+other), add("basic_auth:y:"+other)
	require.NoError(t, p.DeleteAllSessionTokensByUserID(ctx, "x:"+other))
	require.False(t, tokenExists(t, p, colon.ID))
	require.True(t, tokenExists(t, p, sibling.ID))
	require.True(t, tokenExists(t, p, kept[0].ID))

	require.NoError(t, p.DeleteAllSessionTokensByUserID(ctx, other))
}

// TestSessionTokenTableUpgrade covers a session token table that predates the
// user_key index: the delete must work while the index is missing, and startup
// must add the index.
func TestSessionTokenTableUpgrade(t *testing.T) {
	p, scans := newLocalProvider(t)
	ctx := context.Background()
	table := schemas.Collections.SessionToken
	require.NoError(t, createTable(ctx, p.client, table, "id", []types.AttributeDefinition{
		{AttributeName: aws.String("id"), AttributeType: types.ScalarAttributeTypeS},
		{AttributeName: aws.String("user_id"), AttributeType: types.ScalarAttributeTypeS},
	}, []types.GlobalSecondaryIndex{gsi("user_id", "user_id")}))

	user := uuid.New().String()
	before, after := newToken("google:"+user), newToken("google:"+uuid.New().String())
	require.NoError(t, p.putItem(ctx, table, before))
	require.NoError(t, p.putItem(ctx, table, after))
	require.NoError(t, p.DeleteAllSessionTokensByUserID(ctx, user))
	require.False(t, tokenExists(t, p, before.ID))
	require.True(t, tokenExists(t, p, after.ID))
	require.NotZero(t, scans.Load(), "without the index the delete falls back to a scan")

	require.NoError(t, p.ensureTables(ctx))
	require.Eventually(t, func() bool {
		desc, err := p.client.DescribeTable(ctx, &dynamodb.DescribeTableInput{TableName: aws.String(table)})
		require.NoError(t, err)
		for _, idx := range desc.Table.GlobalSecondaryIndexes {
			if aws.ToString(idx.IndexName) == sessionTokenUserKeyIndex {
				return idx.IndexStatus == types.IndexStatusActive
			}
		}
		return false
	}, 10*time.Second, 50*time.Millisecond)

	scans.Store(0)
	require.NoError(t, p.DeleteAllSessionTokensByUserID(ctx, strings.TrimPrefix(after.UserID, "google:")))
	require.False(t, tokenExists(t, p, after.ID), "a token stored before the upgrade must be deleted after it")
	require.Zero(t, scans.Load())
}

// TestDeleteAllSessionTokensByUserIDIndexErrors stubs the DynamoDB responses
// for an index that cannot be queried. Whatever the error code, the delete must
// fall back to a scan while the index is missing or being built. Once it is
// ACTIVE an error must reach the caller, or a throttled query would turn into a
// full table scan.
func TestDeleteAllSessionTokensByUserIDIndexErrors(t *testing.T) {
	for _, tc := range []struct {
		name, code string
		// indexes is the DescribeTable answer; "" makes DescribeTable fail.
		indexes   string
		fallsBack bool
	}{
		// What DynamoDB Local answers while it builds the index.
		{"building, InternalFailure", "InternalFailure", `[{"IndexName":"user_key","IndexStatus":"CREATING"}]`, true},
		{"building, unknown code", "SomeOtherException", `[{"IndexName":"user_key","IndexStatus":"CREATING"}]`, true},
		{"missing, unknown code", "SomeOtherException", `[{"IndexName":"user_id","IndexStatus":"ACTIVE"}]`, true},
		{"ValidationException without DescribeTable", "ValidationException", "", true},
		{"ResourceNotFoundException without DescribeTable", "ResourceNotFoundException", "", true},
		{"active, throttled", "ProvisionedThroughputExceededException", `[{"IndexName":"user_key","IndexStatus":"ACTIVE"}]`, false},
		{"active, InternalFailure", "InternalFailure", `[{"IndexName":"user_key","IndexStatus":"ACTIVE"}]`, false},
		{"access denied to both", "AccessDeniedException", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var scans int
			var deleted []string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/x-amz-json-1.0")
				_, op, _ := strings.Cut(r.Header.Get("X-Amz-Target"), ".")
				fail := func(code string) {
					w.WriteHeader(http.StatusBadRequest)
					_ = json.NewEncoder(w).Encode(map[string]string{"__type": "com.amazonaws.dynamodb.v20120810#" + code, "message": "stub"})
				}
				switch op {
				case "Query":
					fail(tc.code)
				case "DescribeTable":
					if tc.indexes == "" {
						fail("AccessDeniedException")
						return
					}
					_, _ = io.WriteString(w, `{"Table":{"GlobalSecondaryIndexes":`+tc.indexes+`}}`)
				case "Scan":
					scans++
					_, _ = io.WriteString(w, `{"Items":[
						{"id":{"S":"mine"},"user_id":{"S":"google:u1"}},
						{"id":{"S":"mine-bare"},"user_id":{"S":"u1"}},
						{"id":{"S":"other"},"user_id":{"S":"google:xu1"}}]}`)
				case "DeleteItem":
					var in struct{ Key map[string]struct{ S string } }
					_ = json.NewDecoder(r.Body).Decode(&in)
					deleted = append(deleted, in.Key["id"].S)
					_, _ = io.WriteString(w, `{}`)
				default:
					w.WriteHeader(http.StatusNotImplemented)
				}
			}))
			defer srv.Close()
			p := &provider{client: dynamodb.New(dynamodb.Options{
				Region:           "us-east-1",
				BaseEndpoint:     aws.String(srv.URL),
				Credentials:      credentials.NewStaticCredentialsProvider("key", "key", ""),
				RetryMaxAttempts: 1,
			})}

			err := p.DeleteAllSessionTokensByUserID(context.Background(), "u1")
			if tc.fallsBack {
				require.NoError(t, err)
				require.Equal(t, 1, scans)
				require.Equal(t, []string{"mine", "mine-bare"}, deleted)
				return
			}
			require.ErrorContains(t, err, tc.code)
			require.Zero(t, scans)
			require.Empty(t, deleted)
		})
	}
}
