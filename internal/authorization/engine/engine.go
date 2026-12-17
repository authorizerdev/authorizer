// Package engine defines the AuthorizationEngine SPI — the abstraction over a
// relationship-based access control (ReBAC) backend used by Authorizer's
// fine-grained authorization (FGA) subsystem.
//
// The interface is deliberately backend-agnostic. The current implementation
// (internal/authorization/engine/openfga) embeds OpenFGA in-process — Authorizer
// IS the engine — and the same contract could front an external OpenFGA service
// in future without touching callers. The engine speaks the OpenFGA tuple
// vocabulary: a tuple relates a user (subject) to an object via a relation,
// e.g. (user:alice, viewer, document:1).
//
// FGA is enabled by configuring a store (--fga-store); when it is empty the
// engine is not constructed and the fga_* resolvers fail closed.
package engine

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

// ErrNoModel is returned (wrapped) by ReadModel when no authorization model has
// been written to the store yet. Callers can use errors.Is to treat this as an
// empty state ("no model yet") rather than a failure — e.g. a fresh store the
// admin has not configured. Distinct from a genuine read failure.
var ErrNoModel = errors.New("no authorization model written yet")

// ContextKeyCurrentTime is the request-context parameter the engine sets on
// every evaluating call (Check, BatchCheck, ListObjects, ListUsers) to the
// server's clock, as an RFC 3339 UTC timestamp. Conditions such as a
// time-limited grant compare against it.
//
// It is server-owned: callers cannot supply it. A caller-asserted time would
// turn an expired grant back into an allowed one, and a missing value makes
// OpenFGA error on any tuple whose condition reads it.
const ContextKeyCurrentTime = "current_time"

// TupleCondition attaches an OpenFGA condition to a stored tuple: the tuple
// only grants access when the named condition (declared in the authorization
// model) evaluates to true. Context holds the condition parameters bound at
// write time, e.g. {"grant_time": "...", "grant_duration": "10m"}; stored
// parameters take precedence over request context at evaluation time.
type TupleCondition struct {
	// Name is the condition name declared in the model.
	Name string
	// Context holds the condition parameters stored with the tuple. May be nil.
	Context map[string]any
}

// TupleKey identifies a single relationship: the subject (User) is related to
// the Object via the Relation. Identifiers are expected to be fully qualified
// in OpenFGA form, e.g. User="user:alice", Relation="viewer",
// Object="document:1". The User field may also be a userset reference such as
// "role:admin#assignee".
type TupleKey struct {
	// User is the subject of the relationship (e.g. "user:alice" or a userset
	// like "role:admin#assignee").
	User string
	// Relation is the relation name connecting the user to the object (e.g.
	// "viewer").
	Relation string
	// Object is the fully qualified object (e.g. "document:1").
	Object string
	// Condition, when set, makes the relationship conditional. Only meaningful
	// on writes and reads; deletes match on (User, Relation, Object) alone.
	Condition *TupleCondition
}

// ContextualTuple is a tuple supplied only for the duration of a single Check
// or BatchCheck call. It is not persisted; it lets callers evaluate
// hypothetical or request-scoped relationships (the OpenFGA contextual-tuples
// feature) without writing to the store.
type ContextualTuple struct {
	// User is the subject of the relationship.
	User string
	// Relation is the relation name.
	Relation string
	// Object is the fully qualified object.
	Object string
}

// CheckRequest is a single relationship-check question: "is User related to
// Object via Relation?". ContextualTuples, if any, are evaluated alongside the
// persisted tuples for this check only.
type CheckRequest struct {
	// User is the subject being checked (e.g. "user:alice").
	User string
	// Relation is the relation to evaluate (e.g. "can_view").
	Relation string
	// Object is the fully qualified object (e.g. "document:1").
	Object string
	// ContextualTuples are request-scoped tuples not persisted to the store.
	ContextualTuples []ContextualTuple
	// Context supplies request-time condition parameters for this check. It
	// must not contain ContextKeyCurrentTime, which the engine always sets.
	Context map[string]any
}

// CheckResult is the answer to a single CheckRequest.
type CheckResult struct {
	// Allowed reports whether the relationship holds.
	Allowed bool
}

// ReadTuplesFilter narrows a ReadTuples query. Any field left empty acts as a
// wildcard for that position. An entirely empty filter reads all tuples (use
// with pagination; this is an enumeration surface).
type ReadTuplesFilter struct {
	// User filters by subject (optional).
	User string
	// Relation filters by relation (optional).
	Relation string
	// Object filters by object (optional); may be a type prefix like
	// "document:" depending on backend support.
	Object string
	// PageSize caps the number of tuples returned in one page. Zero lets the
	// backend choose a default.
	PageSize int32
	// ContinuationToken resumes a previous ReadTuples call; empty starts from
	// the beginning.
	ContinuationToken string
}

// ReadTuplesResult is one page of tuples plus a continuation token for the
// next page (empty when exhausted).
type ReadTuplesResult struct {
	// Tuples is the page of matching relationships.
	Tuples []TupleKey
	// ContinuationToken, when non-empty, can be passed back via
	// ReadTuplesFilter.ContinuationToken to fetch the next page.
	ContinuationToken string
}

// AuthorizationEngine is the SPI for a ReBAC authorization backend.
//
// All decision methods (Check, BatchCheck, ListObjects) are fail-closed at the
// call site: callers must treat a non-nil error as a deny and never as an
// allow. Identifiers follow OpenFGA conventions ("type:id", relation names,
// usersets "type:id#relation").
//
// Implementations are expected to be safe for concurrent use.
type AuthorizationEngine interface {
	// Check reports whether user is related to object via relation. Optional
	// contextual tuples are evaluated for this call only and are not persisted.
	// Returns (false, err) on engine error; callers must fail closed.
	Check(ctx context.Context, user, relation, object string, ctxTuples ...ContextualTuple) (bool, error)

	// BatchCheck evaluates multiple CheckRequests. The returned slice is
	// positionally aligned with the input: result[i] answers requests[i]. An
	// error indicates a whole-batch failure; callers must fail closed for every
	// request in the batch.
	BatchCheck(ctx context.Context, requests []CheckRequest) ([]CheckResult, error)

	// ListObjects returns the IDs of objects of type objType to which user is
	// related via relation. This is the RAG/pre-filter primitive and is an
	// expensive enumeration surface — callers must paginate, cap, and
	// rate-limit. Returned IDs are fully qualified ("document:1").
	ListObjects(ctx context.Context, user, relation, objType string) ([]string, error)

	// ListUsers returns the fully qualified user IDs (e.g. "user:alice") of type
	// userType that have relation on object. It is the inverse of ListObjects:
	// "who can access this object?". This is a powerful enumeration surface that
	// reveals the access graph — callers must admin-gate, cap and audit. Returned
	// users are fully qualified ("user:alice").
	ListUsers(ctx context.Context, object, relation, userType string) ([]string, error)

	// Expand returns the OpenFGA relationship/userset tree for (relation, object)
	// rendered as a JSON string. This is the explainability/"why" primitive: it
	// shows how a relation resolves (direct assignments, usersets, computed
	// relations). It reveals the access graph and must be admin-gated.
	Expand(ctx context.Context, relation, object string) (string, error)

	// WriteTuples persists the given relationship tuples. It is additive;
	// duplicate writes may error depending on the backend.
	WriteTuples(ctx context.Context, tuples []TupleKey) error

	// DeleteTuples removes the given relationship tuples. Deleting a
	// non-existent tuple may error depending on the backend.
	DeleteTuples(ctx context.Context, tuples []TupleKey) error

	// DeleteTuplesIfPresent removes the given tuples, treating one that is
	// already absent as removed (OpenFGA's on_missing "ignore"). For
	// revocations, where two paths may race to delete the same tuple and the
	// one that comes second must not fail.
	DeleteTuplesIfPresent(ctx context.Context, tuples []TupleKey) error

	// ReadTuples returns a page of persisted tuples matching the filter, plus a
	// continuation token. It is an enumeration surface — always paginate.
	ReadTuples(ctx context.Context, filter ReadTuplesFilter) (*ReadTuplesResult, error)

	// WriteModel installs a new authorization model from its DSL form and
	// returns the backend-assigned model ID. Writing a model is powerful (a
	// single edit can re-grant broadly) and must be admin-gated, audited, and
	// staged by callers.
	WriteModel(ctx context.Context, dsl string) (string, error)

	// ReadModel returns the currently active authorization model: its
	// backend-assigned id and its DSL rendering.
	ReadModel(ctx context.Context) (id string, dsl string, err error)

	// TypeRelations returns, for every object type in the active model, the
	// relation names defined on it (type -> sorted relation names). Types with
	// no relations are omitted. It powers "list everything this subject can
	// access" enumeration. Returns ErrNoModel (wrapped) when no model has been
	// written yet.
	TypeRelations(ctx context.Context) (map[string][]string, error)
	// TypeNames returns every object type declared in the active model,
	// sorted. Unlike TypeRelations it INCLUDES types with no relations, which
	// is required to detect a subject-only type such as `agent`.
	TypeNames(ctx context.Context) ([]string, error)
	// StoredObjectTypes returns every type that ANY authorization model in the
	// store declares with at least one relation, sorted, read fresh from the
	// datastore rather than from this replica's cached model. Every stored
	// tuple's object is of one of these types (OpenFGA validates each write
	// against a model), including tuples written under an older model or one
	// another replica wrote moments ago. Empty when no model has been written.
	StoredObjectTypes(ctx context.Context) ([]string, error)

	// ConditionParams returns, for every condition declared in the active
	// model, its parameter names (condition name -> sorted parameter names).
	// Returns ErrNoModel (wrapped) when no model has been written yet.
	ConditionParams(ctx context.Context) (map[string][]string, error)

	// Reset deletes the entire authorization store (the model, all its versions,
	// and all tuples) and starts a fresh, empty store. It is destructive and must
	// be admin-gated by callers; OpenFGA has no per-version delete, so this is the
	// only way to remove a model.
	Reset(ctx context.Context) error
}

// MaxTuplesPerWrite is the most tuples one WriteTuples or DeleteTuples call
// may carry: OpenFGA's default per-write limit, which the embedded server
// keeps. A larger request is refused whole.
const MaxTuplesPerWrite = 100

// DeleteTuplesInBatches revokes tuples in calls of at most MaxTuplesPerWrite,
// with DeleteTuplesIfPresent: a tuple another path already deleted is not an
// error. Unlike one call it is not atomic: if a batch fails, the batches
// before it stay deleted. Use it only where a partial result is safe to retry,
// such as purging every grant of a user, which re-reads what is left.
func DeleteTuplesInBatches(ctx context.Context, eng AuthorizationEngine, tuples []TupleKey) error {
	return inBatches(tuples, func(batch []TupleKey) error { return eng.DeleteTuplesIfPresent(ctx, batch) })
}

// WriteTuplesInBatches writes tuples in calls of at most MaxTuplesPerWrite,
// with the same caveat as DeleteTuplesInBatches: not atomic, so only for
// callers whose retry recomputes what is still missing.
func WriteTuplesInBatches(ctx context.Context, eng AuthorizationEngine, tuples []TupleKey) error {
	return inBatches(tuples, func(batch []TupleKey) error { return eng.WriteTuples(ctx, batch) })
}

// userTuplesPageSize is the ReadTuples page size of UserTuples: OpenFGA's
// maximum.
const userTuplesPageSize = 100

// UserTuples returns every stored tuple that names subject (e.g. "user:<id>")
// as its user or as its object.
//
// OpenFGA's Read accepts a user filter only together with an object type, so
// this reads (subject, "<type>:") once per type of StoredObjectTypes, plus the
// subject's own object once when its type takes relations: indexed lookups of
// this subject's tuples, not a scan of the whole store. With no model written
// there are no types and no reads.
func UserTuples(ctx context.Context, eng AuthorizationEngine, subject string) ([]TupleKey, error) {
	types, err := eng.StoredObjectTypes(ctx)
	if err != nil {
		return nil, fmt.Errorf("read object types: %w", err)
	}
	seen := make(map[[3]string]bool)
	var out []TupleKey
	collect := func(filter ReadTuplesFilter) error {
		filter.PageSize = userTuplesPageSize
		for {
			page, err := eng.ReadTuples(ctx, filter)
			if err != nil {
				return fmt.Errorf("read tuples: %w", err)
			}
			for _, t := range page.Tuples {
				// The subject's own object can also be its user (a tuple
				// relating the account to itself): report it once.
				k := [3]string{t.User, t.Relation, t.Object}
				if !seen[k] {
					seen[k] = true
					out = append(out, t)
				}
			}
			if page.ContinuationToken == "" {
				return nil
			}
			filter.ContinuationToken = page.ContinuationToken
		}
	}
	subjectType, _, _ := strings.Cut(subject, ":")
	for _, typ := range types {
		if err := collect(ReadTuplesFilter{User: subject, Object: typ + ":"}); err != nil {
			return nil, err
		}
		if typ == subjectType {
			if err := collect(ReadTuplesFilter{Object: subject}); err != nil {
				return nil, err
			}
		}
	}
	return out, nil
}

func inBatches(tuples []TupleKey, apply func([]TupleKey) error) error {
	for start := 0; start < len(tuples); start += MaxTuplesPerWrite {
		end := min(start+MaxTuplesPerWrite, len(tuples))
		if err := apply(tuples[start:end]); err != nil {
			return err
		}
	}
	return nil
}
