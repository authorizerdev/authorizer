# AGENTS.md

Project instructions for AI coding tools (Claude Code, Cursor, Gemini, Copilot).

Detailed conventions live in `.claude/skills/authorizer-*/SKILL.md` and load on demand when matching files are touched. Role-specific expertise lives in `.claude/agents/`.

## What is Authorizer

Open-source, self-hosted authentication and authorization server. Supports 13+ databases, OAuth2/OIDC, social logins, MFA, magic links, role-based access, webhooks, and email templating.

**Stack**: Go 1.27+, Gin, gqlgen, GORM, zerolog, Cobra CLI, JWT, OAuth2/OIDC, gRPC (+ grpc-gateway REST), buf/protobuf.
**v2**: CLI flags for all config — no `.env` or OS env vars.

## Make Commands

### Dev & build

```bash
make dev                  # Run server locally (SQLite, embedded dev RSA keys)
make build                # Cross-compile server binary → build/{os}/{arch}/authorizer
make build-app            # Build login UI (web/app)
make build-dashboard      # Build admin UI (web/dashboard)
make all                  # build + build-app + build-dashboard
make bootstrap            # Install gox (required by make build)
make clean                # Remove build/
```

### Docker

```bash
make build-local-image    # docker build (IMAGE defaults to quay.io/authorizer/authorizer:$(VERSION))
make build-push-image     # Multi-arch buildx push
make trivy-scan           # Scan Docker image for HIGH/CRITICAL CVEs (IMAGE= override)
```

`VERSION` defaults to `0.1.0-local`; override with `make build VERSION=1.2.3`.

### Code generation

```bash
make generate-graphql     # Regenerate gqlgen output after schema.graphqls change; runs go mod tidy
make generate-db-template # Scaffold new storage provider: make generate-db-template dbname=foo

make proto-gen            # buf generate → gen/ (installs buf if missing)
make proto-lint           # buf lint on proto/
make proto-breaking       # Breaking-change check vs origin/main (override: BUF_BREAKING_AGAINST)
make proto-check          # proto-gen + fail if gen/ is stale (CI)
make proto-tools          # Install buf only
```

After editing `internal/graph/schema.graphqls` → `make generate-graphql`.
After editing `proto/` → `make proto-gen` and commit `gen/`.

### Format & lint

```bash
make fmt                  # fmt-go + fmt-ts
make fmt-go               # gofmt -s (excludes gen/)
make fmt-ts               # Prettier on web/app and web/dashboard

make lint                 # lint-go + lint-ts
make lint-go              # golangci-lint (installs if missing; excludes gen/ via .golangci.yml)
make lint-ts              # Prettier --check on both web apps
make lint-tools           # Install golangci-lint only
```

Run `make fmt` before committing; CI runs `make lint`.

### Tests

```bash
make test                 # Full module test run; TEST_DBS=sqlite (integration tests always SQLite)
make test-sqlite          # Same as test — explicit SQLite-only, no Docker
make test-all-db          # All 15 DBs via Docker (postgres, serenedb, surrealdb, cockroachdb, mysql, mariadb, sqlserver, sqlite, libsql, mongodb, arangodb, scylladb, cassandradb, dynamodb, couchbase)
make smoke                # Release e2e smoke tests (build tag `smoke`, 5m timeout)

# Single-DB targets (each spins up Docker, runs tests, tears down)
make test-redis           # Redis memory-store tests (also runs in CI)
make test-postgres
make test-serenedb
make test-surrealdb
make test-cockroachdb
make test-mysql
make test-mariadb
make test-mongodb
make test-scylladb
make test-cassandradb
make test-arangodb
make test-dynamodb
make test-couchbase
make test-sqlserver

# Docker helpers for test-all-db
make test-docker-up       # Start all test DB containers + Redis
make test-cleanup         # Remove all test containers
make test-cleanup-postgres | test-cleanup-serenedb | test-cleanup-surrealdb | test-cleanup-cockroachdb | test-cleanup-mysql | test-cleanup-mariadb
make test-cleanup-mongodb | test-cleanup-scylladb | test-cleanup-cassandradb
make test-cleanup-arangodb | test-cleanup-dynamodb | test-cleanup-couchbase
make test-cleanup-sqlserver
```

**Test env vars**:
- `TEST_DBS` — comma-separated list for storage provider tests (e.g. `sqlite`, `postgres,mongodb`). Defaults to all when unset in storage tests.
- `TEST_ENABLE_REDIS=1` — include Redis memory_store tests (skipped by default).
- `TEST_ENABLE_REDIS_CLUSTER=1` — include the Redis Cluster test; start the cluster first with `scripts/redis-cluster.sh`.

**Single test** (integration tests use SQLite via `getTestConfig()`):

```bash
go clean --testcache && TEST_DBS="sqlite" go test -p 1 -v -run TestSignup ./internal/integration_tests/
```

Use `-p 1` for integration tests (shared state). Storage tests honour `TEST_DBS`.

**Verifying a change before calling it done** — run these, in order, and only report success after they actually pass in this session:

1. `go build ./...` — compiles.
2. `go vet ./...` — catches suspicious constructs (nil-deref-prone patterns, unreachable code, struct-copy issues).
3. `make test` (or the single-test command above for a targeted case) — SQLite integration suite passes.
4. **Storage-layer changes only**: also run at least one non-SQL backend (`make test-mongodb`, `make test-arangodb`, etc.) or `make test-all-db` — a fix verified only on SQLite has not verified cross-DB parity, and this repo's whole storage layer is defined by that parity holding.
5. `make lint` — must be clean before opening a PR; CI enforces it.

**Smoke tests** (`make smoke` → `internal/e2e/smoke_test.go`, build tag `smoke`): black-box tests that build the real `authorizer` binary, boot it as a subprocess, and exercise every public API surface (GraphQL, REST, gRPC, MCP) end to end, including an authenticated FGA decision on each surface. Excluded from normal `go test ./...` runs (separate build tag) because they compile a binary and bind real ports — run them before a release, or whenever touching startup/wiring (`cmd/root.go`, `internal/server/`, `internal/grpcsrv/`).

**E2E tests**: `internal/e2e/` *is* the e2e suite, run via `make smoke` — there is no separate e2e target in this repo; "e2e" and "release smoke" are the same tests.

## Architecture (Quick Reference)

**Initialization order** (`cmd/root.go`): Config → Storage → MemoryStore → Token → Email/SMS → OAuth → Events → HTTP/GraphQL → gRPC → Server

**Key paths**:
- GraphQL schema: `internal/graph/schema.graphqls` | Resolvers: `internal/graphql/` | Business logic: `internal/service/`
- gRPC: `proto/authorizer/v1/` → `gen/` | Server: `internal/grpcsrv/` | REST via grpc-gateway
- gRPC auth docs: authorizer-docs repo, `specs/GRPC_REST_API_SPEC.md` (§2.3 client metadata)
- Request principal (gRPC interceptor): `internal/authctx/`
- Storage interface: `internal/storage/provider.go` | SQL: `internal/storage/db/sql/` | NoSQL: `mongodb/`, `arangodb/`, `cassandradb/`, `dynamodb/`, `couchbase/`, `surrealdb/`
- FGA engine: `internal/authorization/`
- OAuth/OIDC endpoints: `internal/http_handlers/`
- Token management: `internal/token/`
- Tests: `internal/integration_tests/` | Release smoke: `internal/e2e/`
- Frontend: `web/app/` (user UI) | `web/dashboard/` (admin UI)

**Transport pattern**: Handlers (GraphQL, gRPC, REST) are thin; shared logic lives in `internal/service/` behind `Provider` / `AdminProvider` interfaces. gRPC uses `transport.MetaFromGRPC` to build `RequestMetadata`; the auth interceptor attaches `authctx.Principal` before handlers run.

**Provider pattern**: Every subsystem uses `Dependencies` struct + `New()` → `Provider` interface.

## Background Work (Goroutines)

Request handlers and service methods fire side effects (email/SMS send, webhook events, audit logs) as detached goroutines so the response isn't blocked. **Never use a bare `go func() { ... }()` for this** — use `asyncutil.Go(log *zerolog.Logger, fn func())` (`internal/asyncutil/`) instead:

- Tracks the goroutine so `internal/server/server.go`'s graceful shutdown (`asyncutil.Wait`) drains in-flight background work before the process exits. A bare `go func()` is invisible to shutdown and gets killed mid-flight.
- Recovers any panic in `fn` and logs it. A bare `go func()` that panics takes down the **entire process** — Go's default behavior for an unrecovered goroutine panic is to crash the whole binary, not just the request.
- Pass the call site's `*zerolog.Logger` (`p.Log` / `h.Log`), not a local `log` value, so a recovered panic is still logged correctly.

Only wrap **detached, request-scoped, one-shot** work this way (fire once, no further caller interaction). Do NOT wrap long-running loops already tied to `ctx` (HTTP/gRPC listeners, ticker-based cache eviction) — those have their own lifecycle via `ctx.Done()`/`Shutdown()` and don't need draining.

When the background closure needs a context, use `context.WithoutCancel(ctx)` (not `context.Background()`) so log/trace correlation carries over without inheriting the request's cancellation — this is the existing convention throughout `internal/service/`.

## Database Conventions (GORM / Storage)

- Every `*gorm.DB` call must use `.WithContext(ctx)` — never a bare `p.db.Where(...)` with no context — so cancellation, timeouts, and tracing propagate.
- **Multi-step writes that must be atomic** (cascade deletes, multi-table inserts) **MUST** be wrapped in `p.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error { ... })`, and every call inside the callback must use `tx`, never the outer `p.db` — reaching for the outer handle inside a transaction silently escapes it and defeats the atomicity.
- Bulk operations (e.g. an `UpdateUsers`-style method) must **reject** an empty/unscoped filter rather than silently applying to every row — verify this contract holds identically across **all** provider implementations (SQL, MongoDB, ArangoDB, Cassandra/ScyllaDB, DynamoDB, Couchbase), not just SQL. A safety guard present in one backend and missing in another is a parity bug.
- Any indexed lookup added to one provider (e.g. `GetUserByExternalID`) needs the matching index/equivalent in every other provider — a method that's O(1) in one backend and a full collection/table scan in another is a parity bug, not a perf nit.
- Never build a query by string-concatenating or `fmt.Sprintf`-ing request-derived values into a WHERE/SET/CQL clause, even for NoSQL backends — always parameterize/bind, and never let a map of column names sourced from a request reach a query builder without an explicit allow-list.

### The not-found contract (all 7 backends must agree)

"The row does not exist" and "the query failed" are **different outcomes** and must stay distinguishable. Getting this wrong has already caused two classes of production bug in this repo: a nil-dereference panic on one backend only, and a database outage being reported to end users as an invalid credential.

**Writing a storage method:**

- A single-entity getter reports an absent row as an **error** — the driver's own value (`gorm.ErrRecordNotFound`, `mongo.ErrNoDocuments`, `gocql.ErrNotFound`, `gocb.ErrDocumentNotFound`). Backends with no canonical driver sentinel (ArangoDB, DynamoDB) wrap their package-level `ErrNotFound`: `fmt.Errorf("authenticator not found: %w", ErrNotFound)`.
- **Never return `(nil, nil)` from a single-entity getter.** Callers branch on `err` and then dereference the pointer, so `(nil, nil)` panics — and because it usually diverges on only one backend, CI (SQLite-only) stays green while production crashes. This is exactly how three DynamoDB methods broke the TOTP and email-verification paths.
- `List*` methods return `(nil, nil)` for an empty result. A nil slice ranges zero times, so no caller guard is needed.
- The single documented exception is `GetClientByClientID`, which **must** return `(nil, nil)` — its callers distinguish absent from unavailable by `err` alone. Treat it as legacy, not as a pattern to copy; new code uses the error form.
- Implement the same behaviour in **all seven** backends (SQL, MongoDB, ArangoDB, Cassandra/ScyllaDB, DynamoDB, Couchbase, SurrealDB). `TestNotFoundContractIsUniform` (`internal/storage`) compares them statically and fails on divergence, so a one-backend slip is caught without needing all six databases running.

**Consuming a storage method:**

Use `storage.IsNotFound(err)` — never `err != nil` alone — wherever the two outcomes should differ:

```go
org, err := p.StorageProvider.GetOrganizationByID(ctx, id)
switch {
case storage.IsNotFound(err):
    return nil, nil, NotFound("organization not found")  // 404, permanent
case err != nil:
    return nil, nil, err                                 // 500, retryable
}
```

Returning the raw storage error maps to `codes.Internal` (HTTP 500), so a missing row surfaces as a server fault; conversely, collapsing everything into a "not found"/"invalid" response tells a user their input was wrong during what is really an outage. Both are wrong, and both are silent.

Do **not** apply this mechanically to auth paths. Turning a lookup failure into a distinct 404 on an unauthenticated endpoint can create an account-existence oracle — `VerifyEmail`'s `GetUserByEmail` is deliberately left conflated for exactly this reason. Org-scoped admin resolvers route their not-found through `maskNonSuperAdminError` so a tenant admin cannot probe another org.

## Critical Rules (Top of Mind)

1. **Admin GraphQL ops prefixed with `_`** — not for public use. Same for `AuthorizerAdminService` gRPC.
2. **Schema changes MUST update all 13+ database providers.** SereneDB does not use GORM AutoMigrate: a new model field also needs an appended migration in `internal/storage/db/serenedb/schema.go` (`TestSchemaDDLMatchesModels` fails in `make test` until it has one). SurrealDB is schemaless, but a new GORM index needs a matching migration in `internal/storage/db/surrealdb/schema.go` (`TestSchemaMatchesSQLIndexes`).
3. **Run `make generate-graphql`** after editing `schema.graphqls`.
4. **Run `make proto-gen`** (or `make proto-check`) after editing `proto/`; commit `gen/`.
5. **NEVER commit to main** — always use a feature branch (`feat/`, `fix/`, `security/`, `chore/`), push, open a PR. Main must stay deployable.
6. **Fire-and-forget side effects go through `asyncutil.Go`, never a bare `go func()`** — see Background Work above.
7. **Never return `(nil, nil)` from a single-entity storage getter**, and use `storage.IsNotFound(err)` rather than `err != nil` when absent and unavailable should differ — see [The not-found contract](#the-not-found-contract-all-7-backends-must-agree).
8. **No subcommands, and MCP lives only in the main server.** The `authorizer` binary is one server; every capability is an endpoint of it, switched on by a root flag. MCP is served only at `POST <url>/mcp` (`--mcp-enabled`) by the running server, sharing its providers. See [MCP](#mcp).

Detailed rules load via skills (see below) — don't restate them here.

## MCP

MCP is part of the main server and nothing else. Every change to `internal/mcp/`, the `/mcp` route or MCP docs must keep these true:

- **One transport: Streamable HTTP at `POST <url>/mcp`**, mounted by the server when `--mcp-enabled` is set. Never add a stdio transport, a separate process, or an `authorizer <something>` subcommand for it. A separate process duplicates every provider (storage, memory store, FGA engine) and cannot be deployed. A stdio `authorizer mcp` existed once, was removed, and must not come back or be documented, recommended or used in examples.
- **Identity comes only from the request.** Each tool call carries the caller's own bearer token, whose audience must be exactly `<url>/mcp` (`token.ValidateMCPAccessToken`). Never add a process-wide or configured credential (a `--*-bearer` flag, an env token, a default user). The bridge forwards only the request's `Authorization` header: no cookies, no admin secret, no `x-authorizer-url`.
- **The issuer comes from `--url`**, which MCP requires. Never add a flag or header that overrides the host used for issuer validation.
- **Audience boundary both ways.** A token for `<url>/mcp` is refused everywhere else, and tokens for other surfaces are refused at `/mcp`. Keep `TestMCPHTTPSurface` and the release smoke's `mcp http` / `mcp delegated` subtests passing.
- **Tools are read-only and curated** through the proto annotation `(authorizer.v1.mcp_tool).exposed`. Never expose credential-issuing, destructive or admin methods.
- **Docs, examples and skills** show only `--mcp-enabled` and a client connecting to `<url>/mcp` (OAuth discovery via the `401`, or a resource-bound token).

## Security Advisory Triage

`SECURITY.md` promises a triage decision within 7 days. That promise was broken once,
badly: twelve advisories sat in `triage` from April to August 2026, **four of which
described live, exploitable vulnerabilities** — including token theft that had been
reported twice and flagged as an incomplete fix of an already-published CVE. Nineteen
release candidates shipped with it.

The cost of triage is low; the cost of skipping it was that. Working the queue:

```bash
gh api --paginate /repos/authorizerdev/authorizer/security-advisories \
  --jq '.[]|select(.state=="triage")|"\(.ghsa_id) \(.severity) \(.summary)"'
```

For each report, **write a probe before forming an opinion.** A ten-line `_test.go`
against current `main` settles almost every one, and a reported vulnerability is not
fixed until a test fails without the fix. Then:

- **Confirmed** → fix it, ship the failing-test-turned-regression-test with the patch,
  and only publish the advisory once a release actually contains the fix. An advisory
  naming an unreleased commit tells people they are vulnerable with nowhere to go.
- **Invalid** → close it with a written reason and keep the original report under a
  `<details>` fold. Say what would change your mind.
- Confirm the reporter's affected/patched range yourself with `git log -S <symbol>` and
  `git tag --contains`. Submitted ranges are frequently wrong — three of the six
  published on 2026-08-13 had a stale or missing patched version.

**Fix a live, high-severity, unpatched issue in a private fork** (GitHub creates one
from the draft advisory), not a public PR. A public fix PR discloses the bug the moment
it is pushed, which is fine for already-public or low-severity issues and wrong for the
rest.

## AI Agents

| Agent | Model | Focus |
|---|---|---|
| `principal-engineer` | opus | Full SDLC: Plan → Execute → Test → Review across Go, storage, GraphQL, HTTP, gRPC. Use for any change touching >1 subsystem. |
| `security-engineer` | opus | OAuth2/OIDC, JWT, MFA, vulnerability audit. Second-pass on auth-sensitive PRs. |
| `doc-writer` | haiku | API docs, guides, migration docs. |
| `authz-researcher` | opus | Deep, adversarially-verified research on authz standards (OpenFGA, RFC 8693/8707/9728, MCP, CIBA, AuthZEN). Run before designing/building any authz capability. |
| `fga-engineer` | opus | Implements the OpenFGA migration (Wave 1) per specs/FGA_OPENFGA_MIGRATION_PLAN.md (authorizer-docs repo). |
| `delegation-engineer` | opus | Implements the agentic delegation chain (Wave 2) per specs/AGENTIC_DELEGATION_DESIGN.md (authorizer-docs repo). Security-critical. |

## Project Skills (auto-load on matching files)

| Skill | Fires when editing |
|---|---|
| `authorizer-go-conventions` | any `*.go` file |
| `authorizer-graphql` | `internal/graph/`, `internal/graphql/`, `schema.graphqls` |
| `authorizer-storage` | `internal/storage/` (any provider) |
| `authorizer-http-handlers` | `internal/http_handlers/` |
| `authorizer-security` | auth-sensitive code or `security/` branches |
| `authorizer-testing` | any `*_test.go` |
| `authorizer-frontend` | `web/app/`, `web/dashboard/` |
| `openfga-modeling` | FGA engine (`internal/authorization/`), authz models/tuples, `check_permissions`/`list_permissions`/`_fga_*` GraphQL |
| `agentic-auth-standards` | token exchange, delegation, MCP, agent-identity (`internal/token/`, `internal/http_handlers/`) |

## Token Optimization Notes

- Detailed rules live in skills — they only load when relevant files are touched.
- Agent definitions only load when invoked via the `Task` tool.
- Go files auto-formatted on save via hook (no formatting discussion needed).
- Use `Grep`/`Glob` before exploring — avoid speculative file reads.
- Prefer reading specific line ranges over full files.

---

# Behavioral Guidelines

Behavioral guidelines to reduce common LLM coding mistakes.

## 1. Think Before Coding
**Don't assume. Don't hide confusion. Surface tradeoffs.**
Before implementing:
- State your assumptions explicitly. If uncertain, ask.
- If multiple interpretations exist, present them - don't pick silently.
- If a simpler approach exists, say so. Push back when warranted.
- If something is unclear, stop. Name what's confusing. Ask.

## 2. Simplicity First
**Minimum code that solves the problem. Nothing speculative.**
- No features beyond what was asked.
- No abstractions for single-use code.
- No "flexibility" or "configurability" that wasn't requested.
- No error handling for impossible scenarios.
- If you write 200 lines and it could be 50, rewrite it.
Ask yourself: "Would a senior engineer say this is overcomplicated?" If yes, simplify.

## 3. Surgical Changes
**Touch only what you must. Clean up only your own mess.**
When editing existing code:
- Don't "improve" adjacent code, comments, or formatting.
- Don't refactor things that aren't broken.
- Match existing style, even if you'd do it differently.
- If you notice unrelated dead code, mention it - don't delete it.
When your changes create orphans:
- Remove imports/variables/functions that YOUR changes made unused.
- Don't remove pre-existing dead code unless asked.

## 4. Goal-Driven Execution
**Define success criteria. Loop until verified.**
Transform tasks into verifiable goals:
- "Add validation" → "Write tests for invalid inputs, then make them pass"
- "Fix the bug" → "Write a test that reproduces it, then make it pass"
- "Refactor X" → "Ensure tests pass before and after"

For multi-step tasks, state a brief plan:
1. [Step] → verify: [check]
2. [Step] → verify: [check]
3. [Step] → verify: [check]
