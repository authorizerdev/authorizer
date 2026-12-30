PROJECT := authorizer
DEFAULT_VERSION=0.1.0-local
VERSION := $(or $(VERSION),$(DEFAULT_VERSION))
DOCKER_IMAGE ?= quay.io/authorizer/authorizer:$(VERSION)

# Full module test run. Storage provider tests honour TEST_DBS (defaults to all).
# Integration tests and memory_store/db tests always use SQLite.
# Redis memory_store tests run only when TEST_ENABLE_REDIS=1.
GO_TEST_ALL := go test -p 1 -v -timeout 30m ./...
# Pinned to a release line so the suite does not move under us.
COCKROACH_IMAGE := cockroachdb/cockroach:latest-v24.3
MYSQL_IMAGE := mysql:8.0.40
MARIADB_IMAGE := mariadb:11
SQLSERVER_IMAGE := mcr.microsoft.com/mssql/server:2022-latest
SERENEDB_IMAGE := serenedb/serenedb:26.11.2
SURREALDB_IMAGE := surrealdb/surrealdb:v4.0.1
REDIS_IMAGE := redis:7.4-alpine
SQLSERVER_PASSWORD := Str0ng!Passw0rd

.PHONY: all bootstrap build build-app build-dashboard build-local-image build-push-image trivy-scan

all: build build-app build-dashboard

bootstrap:
	go install github.com/mitchellh/gox@latest

build:
	CGO_ENABLED=0 gox \
		-mod=readonly \
		-osarch="linux/amd64 linux/arm64 darwin/amd64 darwin/arm64" \
		-ldflags="-w -X github.com/authorizerdev/authorizer/internal/constants.VERSION=$(VERSION)" \
		-output="./build/{{.OS}}/{{.Arch}}/$(PROJECT)" \
		-tags="netgo" \
		./...
build-app:
	cd web/app && npm ci && npm run build
build-dashboard:
	cd web/dashboard && npm ci && npm run build
build-local-image:
	docker build --build-arg VERSION=$(VERSION) -t $(DOCKER_IMAGE) .
build-push-image:
	docker buildx build --platform linux/amd64,linux/arm64 --push \
		-t $(DOCKER_IMAGE) \
		--build-arg VERSION=$(VERSION) \
		.
# Run Trivy vulnerability scan on the Docker image (default: $(DOCKER_IMAGE)). Use IMAGE=myimage:tag to scan another image.
trivy-scan:
	docker run --rm -v /var/run/docker.sock:/var/run/docker.sock \
		aquasec/trivy:latest image $(or $(IMAGE),$(DOCKER_IMAGE)) \
		--severity HIGH,CRITICAL --ignore-unfixed --exit-code 1
clean:
	rm -rf build
# Local-only dev overrides. Create local.mk (gitignored) and set DEV_FLAGS to
# extra `make dev` flags — real OAuth client IDs/secrets, SMTP creds, etc.
# Example local.mk:
#   DEV_FLAGS = --github-client-id=xxx --github-client-secret=yyy
-include local.mk

dev:
	@PRIVATE_KEY=$$(printf '%s\n' \
		"-----BEGIN RSA PRIVATE KEY-----" \
		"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" \
		"-----END RSA PRIVATE KEY-----") && \
	PUBLIC_KEY=$$(printf '%s\n' \
		"-----BEGIN RSA PUBLIC KEY-----" \
		"MIIBigKCAYEA6jpwU175JA5W8WKMMigglFX5T/kbGxhwtcB2ZwufXEHeSI9FeH6J" \
		"mk6Jkr9ITkFV3xShoDJDeBV7ewvhbjSX7qjtxbhUAjKGNlmIB1hCBdrTkj3vDfcA" \
		"ijcNA5gnUqrQQN5Bn0H25lVF1WP5UHok2I7xnHDLg9J7JVFsrEOTFsty/ubjrgmm" \
		"BLL8WSYva2408yiqOGXqpdWzhq1z9FusdqFrcBkvNS5yKAIYWqbAtaKOEhnfupRm" \
		"pjul5UXTBZ/lwsglAR7HUZKfxIfjjNXaiNwha83OWwz2cICf+Qm7GDOitqI0ELb/" \
		"kBylFNL/RAAVulLMT3L+GGGHOEFG7XFbg36qzmYc8Bw0DO0vRp6zpxZFKzubh25W" \
		"nIYfxuCLdVtB5t91O4B/LulR4xubHIGb/m1rVvxfwwdLRy7beDQiFYrQninLa1dI" \
		"BFBnv1QFS07yyjEDXZ7lmrsR/rTzCKL3U2ywclWihn/um2BeMCctiXK37Oa687wv" \
		"Wmubs/PYv3pxAgMBAAE=" \
		"-----END RSA PUBLIC KEY-----") && \
	go run main.go \
		--database-type=sqlite \
		--database-url=test.db \
		--jwt-type=RS256 \
		--jwt-private-key="$$PRIVATE_KEY" \
		--jwt-public-key="$$PUBLIC_KEY" \
		--admin-secret=admin \
		--encryption-key=dev-encryption-key-not-for-production \
		--client-id=kbyuFDidLLm280LIwVFiazOqjO3ty8KH \
		--client-secret=60Op4HFM0I8ajz0WdiStAbziZ-VFQttXuxixHHs2R7r7-CW8GR79l-mmLqMhc-Sa \
		--allowed-origins=localhost:8080,localhost:8090,localhost:9091,localhost:5173,localhost:5174 \
		--url=http://localhost:8080 \
		$(DEV_FLAGS)

test:
	go clean --testcache && TEST_DBS="sqlite" $(GO_TEST_ALL)

# Release smoke tests: build the real binary and exercise every public API
# surface (GraphQL, REST, gRPC, MCP) end to end, including an authenticated
# FGA decision on each. Gated behind the `smoke` build tag so regular test
# runs skip them. CI runs this on every release.
.PHONY: smoke
smoke:
	go test -tags smoke -count=1 -v -timeout 5m ./internal/e2e/

# Opt-in: the smoke's core lifecycle against a real database in Docker, for the
# backends `make smoke` (SQLite only, no Docker) cannot reach:
#   make smoke-db DB=serenedb|surrealdb|sqlserver
.PHONY: smoke-db
smoke-db:
	SERENEDB_IMAGE=$(SERENEDB_IMAGE) SURREALDB_IMAGE=$(SURREALDB_IMAGE) \
		SQLSERVER_IMAGE=$(SQLSERVER_IMAGE) SQLSERVER_PASSWORD='$(SQLSERVER_PASSWORD)' \
		sh scripts/smoke-db.sh $(DB)

test-postgres: test-cleanup-postgres
	docker run -d --name authorizer_postgres -p 5434:5432 -e POSTGRES_PASSWORD=postgres -e POSTGRES_DB=postgres postgres
	@# Wait for readiness, then ALWAYS tear the container down — including when
	@# the tests fail — and exit with the TESTS' status, not the teardown's.
	@# Previously `sleep N` guessed at readiness and `docker rm` sat on its own
	@# recipe line, so a failing test aborted the recipe before teardown and left
	@# the port bound, breaking the NEXT run for an unrelated reason.
	sh scripts/wait-for-test-dbs.sh postgres && \
	{ go clean --testcache; TEST_DBS="postgres" $(GO_TEST_ALL); }; \
	status=$$?; \
	docker rm -vf authorizer_postgres; \
	exit $$status

test-serenedb: test-cleanup-serenedb
	docker run -d --name authorizer_serenedb -p 7890:7890 -e POSTGRES_PASSWORD=postgres $(SERENEDB_IMAGE)
	sh scripts/wait-for-sql.sh authorizer_serenedb serenedb && \
	{ go clean --testcache; TEST_DBS="serenedb" $(GO_TEST_ALL); }; \
	status=$$?; \
	docker rm -vf authorizer_serenedb; \
	exit $$status

test-surrealdb: test-cleanup-surrealdb
	docker run -d --name authorizer_surrealdb -p 8002:8000 $(SURREALDB_IMAGE) start --user root --pass root rocksdb:/tmp/authorizer.db
	sh scripts/wait-for-sql.sh authorizer_surrealdb surrealdb && \
	{ go clean --testcache; TEST_DBS="surrealdb" $(GO_TEST_ALL); }; \
	status=$$?; \
	docker rm -vf authorizer_surrealdb; \
	exit $$status

# CockroachDB is Postgres-wire compatible and runs through the same GORM SQL
# provider, so this target exists to prove that compatibility actually holds
# (AutoMigrate, transactions, LIKE anchoring) rather than being assumed.
test-cockroachdb: test-cleanup-cockroachdb
	docker run -d --name authorizer_cockroachdb -p 26257:26257 $(COCKROACH_IMAGE) start-single-node --insecure
	sh scripts/wait-for-sql.sh authorizer_cockroachdb cockroachdb && \
	{ go clean --testcache; TEST_DBS="cockroachdb" $(GO_TEST_ALL); }; \
	status=$$?; \
	docker rm -vf authorizer_cockroachdb; \
	exit $$status

test-mysql: test-cleanup-mysql
	docker run -d --name authorizer_mysql -p 3306:3306 -e MYSQL_ROOT_PASSWORD=password -e MYSQL_DATABASE=authorizer_test $(MYSQL_IMAGE)
	sh scripts/wait-for-sql.sh authorizer_mysql mysql && \
	{ go clean --testcache; TEST_DBS="mysql" $(GO_TEST_ALL); }; \
	status=$$?; \
	docker rm -vf authorizer_mysql; \
	exit $$status

test-mariadb: test-cleanup-mariadb
	docker run -d --name authorizer_mariadb -p 3307:3306 -e MARIADB_ROOT_PASSWORD=password -e MARIADB_DATABASE=authorizer_test $(MARIADB_IMAGE)
	sh scripts/wait-for-sql.sh authorizer_mariadb mariadb && \
	{ go clean --testcache; TEST_DBS="mariadb" $(GO_TEST_ALL); }; \
	status=$$?; \
	docker rm -vf authorizer_mariadb; \
	exit $$status

# The tests that depend on how Redis stores and matches keys. `make test` runs
# them on the in-memory and DB-backed stores only.
test-redis: test-cleanup-redis
	docker run -d --name authorizer_redis -p 6380:6379 $(REDIS_IMAGE)
	timeout=30; until docker exec authorizer_redis redis-cli ping >/dev/null 2>&1; do \
		timeout=$$((timeout - 1)); [ $$timeout -gt 0 ] || break; sleep 1; done; \
	TEST_ENABLE_REDIS=1 go test -count=1 -p 1 -v -timeout 10m \
		./internal/memory_store/... ./internal/service/ ./internal/token/; \
	status=$$?; \
	docker rm -vf authorizer_redis; \
	exit $$status

test-sqlite:
	go clean --testcache && TEST_DBS="sqlite" $(GO_TEST_ALL)

test-mongodb: test-cleanup-mongodb
	docker run -d --name authorizer_mongodb_db -p 27017:27017 mongo:4.4.15
	@# Wait for readiness, then ALWAYS tear the container down — including when
	@# the tests fail — and exit with the TESTS' status, not the teardown's.
	@# Previously `sleep N` guessed at readiness and `docker rm` sat on its own
	@# recipe line, so a failing test aborted the recipe before teardown and left
	@# the port bound, breaking the NEXT run for an unrelated reason.
	sh scripts/wait-for-test-dbs.sh mongodb && \
	{ go clean --testcache; TEST_DBS="mongodb" $(GO_TEST_ALL); }; \
	status=$$?; \
	docker rm -vf authorizer_mongodb_db; \
	exit $$status

test-scylladb: test-cleanup-scylladb
	docker run -d --name authorizer_scylla_db -p 9042:9042 scylladb/scylla
	@# Wait for readiness, then ALWAYS tear the container down — including when
	@# the tests fail — and exit with the TESTS' status, not the teardown's.
	@# Previously `sleep N` guessed at readiness and `docker rm` sat on its own
	@# recipe line, so a failing test aborted the recipe before teardown and left
	@# the port bound, breaking the NEXT run for an unrelated reason.
	sh scripts/wait-for-test-dbs.sh scylladb && \
	sh scripts/wait-for-cql.sh authorizer_scylla_db && \
	{ go clean --testcache; TEST_DBS="scylladb" $(GO_TEST_ALL); }; \
	status=$$?; \
	docker rm -vf authorizer_scylla_db; \
	exit $$status

# The cassandradb and scylladb providers share one implementation but take
# different keyspace-replication CQL, and only the ScyllaDB path was ever
# tested. The first run of this target against real Apache Cassandra failed:
# CQL LIKE needs a SASI index there, so three queries this provider issues were
# rejected outright. Different port from scylladb on purpose, so both can run.
test-cassandradb: test-cleanup-cassandradb
	docker run -d --name authorizer_cassandra_db -p 9142:9042 -e MAX_HEAP_SIZE=512M -e HEAP_NEWSIZE=128M cassandra:4.1
	sh scripts/wait-for-test-dbs.sh cassandradb && \
	sh scripts/wait-for-cql.sh authorizer_cassandra_db && \
	{ go clean --testcache; TEST_DBS="cassandradb" $(GO_TEST_ALL); }; \
	status=$$?; \
	docker rm -vf authorizer_cassandra_db; \
	exit $$status

test-arangodb: test-cleanup-arangodb
	docker run -d --name authorizer_arangodb -p 8529:8529 -e ARANGO_NO_AUTH=1 arangodb/arangodb:3.10.3
	@# Wait for readiness, then ALWAYS tear the container down — including when
	@# the tests fail — and exit with the TESTS' status, not the teardown's.
	@# Previously `sleep N` guessed at readiness and `docker rm` sat on its own
	@# recipe line, so a failing test aborted the recipe before teardown and left
	@# the port bound, breaking the NEXT run for an unrelated reason.
	sh scripts/wait-for-test-dbs.sh arangodb && \
	{ go clean --testcache; TEST_DBS="arangodb" $(GO_TEST_ALL); }; \
	status=$$?; \
	docker rm -vf authorizer_arangodb; \
	exit $$status

test-dynamodb: test-cleanup-dynamodb
	docker run -d --name authorizer_dynamodb -p 8000:8000 amazon/dynamodb-local:latest
	@# Wait for readiness, then ALWAYS tear the container down — including when
	@# the tests fail — and exit with the TESTS' status, not the teardown's.
	@# Previously `sleep N` guessed at readiness and `docker rm` sat on its own
	@# recipe line, so a failing test aborted the recipe before teardown and left
	@# the port bound, breaking the NEXT run for an unrelated reason.
	sh scripts/wait-for-test-dbs.sh dynamodb && \
	{ go clean --testcache; TEST_DBS="dynamodb" $(GO_TEST_ALL); }; \
	status=$$?; \
	docker rm -vf authorizer_dynamodb; \
	exit $$status

test-couchbase: test-cleanup-couchbase
	docker run -d --name authorizer_couchbase -p 8091-8097:8091-8097 -p 11210:11210 -p 11207:11207 -p 18091-18095:18091-18095 -p 18096:18096 -p 18097:18097 couchbase:latest
	@# couchbase-test.sh already provisions and waits, so no readiness poll
	@# here — but the teardown still has to survive a failing test run.
	sh scripts/couchbase-test.sh && \
	{ go clean --testcache; TEST_DBS="couchbase" $(GO_TEST_ALL); }; \
	status=$$?; \
	docker rm -vf authorizer_couchbase; \
	exit $$status

# Prerequisites are `test-cleanup test-docker-up`, NOT
# `test-cleanup test-docker-up test-cleanup`. The trailing duplicate looked like
# "tear down afterwards" but never did anything: make deduplicates prerequisites,
# so it silently collapsed into the leading one. Teardown belongs in the recipe,
# below, where it can also run when the tests FAIL.
test-all-db: test-cleanup test-docker-up
	@# Always tear the containers down, including on failure, and exit with the
	@# TESTS' status rather than the teardown's.
	@#
	@# `go test ... ; make test-cleanup` (two recipe lines) aborted the recipe on
	@# a failing test and never reached cleanup, leaking seven containers and
	@# leaving ports 5434/27017/9042/8529/8000/8091 bound — so the NEXT run
	@# failed to start them and produced a second, misleading failure. Same
	@# capture-status-then-clean shape the e2e-playground target already uses.
	@# The CQL waits belong HERE and not in test-docker-up: that is a
	@# prerequisite target, and a failure on one of its standalone recipe lines
	@# aborts make before this recipe -- and $(MAKE) test-cleanup below -- ever
	@# runs, leaking all eight containers and leaving every port bound. Inside
	@# the && chain a probe failure is captured by status and still cleans up.
	sh scripts/wait-for-cql.sh authorizer_scylla_db && \
	sh scripts/wait-for-cql.sh authorizer_cassandra_db && \
	sh scripts/wait-for-sql.sh authorizer_mysql mysql && \
	sh scripts/wait-for-sql.sh authorizer_mariadb mariadb && \
	sh scripts/wait-for-sql.sh authorizer_cockroachdb cockroachdb && \
	sh scripts/wait-for-sql.sh authorizer_serenedb serenedb && \
	sh scripts/wait-for-sql.sh authorizer_surrealdb surrealdb && \
	sh scripts/wait-for-sql.sh authorizer_sqlserver sqlserver && \
	docker exec authorizer_sqlserver /opt/mssql-tools18/bin/sqlcmd -C -S localhost -U sa \
		-P '$(SQLSERVER_PASSWORD)' -Q "IF DB_ID('authorizer_test') IS NULL CREATE DATABASE authorizer_test" && \
	{ go clean --testcache; TEST_DBS="couchbase,postgres,serenedb,surrealdb,cockroachdb,mysql,mariadb,sqlserver,sqlite,libsql,mongodb,arangodb,scylladb,cassandradb,dynamodb" $(GO_TEST_ALL); }; \
	status=$$?; \
	$(MAKE) test-cleanup; \
	exit $$status

# Start all test database containers
test-docker-up:
	docker run -d --name authorizer_redis -p 6380:6379 redis
	docker run -d --name authorizer_postgres -p 5434:5432 -e POSTGRES_PASSWORD=postgres -e POSTGRES_DB=postgres postgres
	docker run -d --name authorizer_serenedb -p 7890:7890 -e POSTGRES_PASSWORD=postgres $(SERENEDB_IMAGE)
	docker run -d --name authorizer_surrealdb -p 8002:8000 $(SURREALDB_IMAGE) start --user root --pass root rocksdb:/tmp/authorizer.db
	@# Only 26257 (SQL) is published. Cockroach's admin UI is on 8080, which is
	@# the port `make dev` binds.
	docker run -d --name authorizer_cockroachdb -p 26257:26257 $(COCKROACH_IMAGE) start-single-node --insecure
	docker run -d --name authorizer_mysql -p 3306:3306 -e MYSQL_ROOT_PASSWORD=password -e MYSQL_DATABASE=authorizer_test $(MYSQL_IMAGE)
	docker run -d --name authorizer_mariadb -p 3307:3306 -e MARIADB_ROOT_PASSWORD=password -e MARIADB_DATABASE=authorizer_test $(MARIADB_IMAGE)
	docker run -d --name authorizer_sqlserver -p 1433:1433 \
		-e ACCEPT_EULA=Y -e MSSQL_SA_PASSWORD='$(SQLSERVER_PASSWORD)' $(SQLSERVER_IMAGE)
	docker run -d --name authorizer_mongodb_db -p 27017:27017 mongo:4.4.15
	docker run -d --name authorizer_scylla_db -p 9042:9042 scylladb/scylla
	docker run -d --name authorizer_cassandra_db -p 9142:9042 -e MAX_HEAP_SIZE=512M -e HEAP_NEWSIZE=128M cassandra:4.1
	docker run -d --name authorizer_arangodb -p 8529:8529 -e ARANGO_NO_AUTH=1 arangodb/arangodb:3.10.3
	docker run -d --name authorizer_dynamodb -p 8000:8000 amazon/dynamodb-local:latest
	docker run -d --name authorizer_couchbase -p 8091-8097:8091-8097 -p 11210:11210 -p 11207:11207 -p 18091-18095:18091-18095 -p 18096:18096 -p 18097:18097 couchbase:latest
	sh scripts/couchbase-test.sh
	sh scripts/wait-for-test-dbs.sh
	@# Advisory here, authoritative inside test-all-db. `make test-docker-up` is
	@# also a standalone target, so it has to leave the stack actually usable --
	@# without these, a user running it and then `go test` gets a Cassandra that
	@# is still booting, which is the flake the probe exists to prevent. But a
	@# hard failure on a prerequisite recipe line aborts make before
	@# test-all-db's cleanup runs, so the `-` keeps a slow boot from leaking
	@# eight containers. The enforcing copy in test-all-db is inside the &&
	@# chain, where a failure is captured and still cleans up. Re-running it
	@# there costs nothing: the probe returns in 0s once CQL answers.
	-sh scripts/wait-for-cql.sh authorizer_scylla_db
	-sh scripts/wait-for-cql.sh authorizer_cassandra_db
	-sh scripts/wait-for-sql.sh authorizer_mysql mysql
	-sh scripts/wait-for-sql.sh authorizer_mariadb mariadb
	-sh scripts/wait-for-sql.sh authorizer_cockroachdb cockroachdb
	-sh scripts/wait-for-sql.sh authorizer_serenedb serenedb
	-sh scripts/wait-for-sql.sh authorizer_surrealdb surrealdb
	-sh scripts/wait-for-sql.sh authorizer_sqlserver sqlserver
	@# The mssql image has no MSSQL_DATABASE equivalent; create the test DB.
	-docker exec authorizer_sqlserver /opt/mssql-tools18/bin/sqlcmd -C -S localhost -U sa \
		-P '$(SQLSERVER_PASSWORD)' -Q "IF DB_ID('authorizer_test') IS NULL CREATE DATABASE authorizer_test"

# Remove all test database containers
test-cleanup:
	-docker rm -vf authorizer_postgres
	-docker rm -vf authorizer_serenedb
	-docker rm -vf authorizer_surrealdb
	-docker rm -vf authorizer_cockroachdb
	-docker rm -vf authorizer_mysql
	-docker rm -vf authorizer_mariadb
	-docker rm -vf authorizer_sqlserver
	-docker rm -vf authorizer_scylla_db
	-docker rm -vf authorizer_cassandra_db
	-docker rm -vf authorizer_mongodb_db
	-docker rm -vf authorizer_arangodb
	-docker rm -vf authorizer_dynamodb
	-docker rm -vf authorizer_couchbase
	-docker rm -vf authorizer_redis

test-cleanup-redis:
	-docker rm -vf authorizer_redis
test-cleanup-postgres:
	-docker rm -vf authorizer_postgres
test-cleanup-serenedb:
	-docker rm -vf authorizer_serenedb
test-cleanup-surrealdb:
	-docker rm -vf authorizer_surrealdb
test-cleanup-cockroachdb:
	-docker rm -vf authorizer_cockroachdb
test-sqlserver: test-cleanup-sqlserver
	@# Also part of test-all-db. The driver builds its upsert MERGE from the
	@# primary key and ignores clause.OnConflict.Columns; sqlServerCreate in
	@# internal/storage/db/sql/sqlserver.go builds it from the conflict columns.
	docker run -d --name authorizer_sqlserver -p 1433:1433 \
		-e ACCEPT_EULA=Y -e MSSQL_SA_PASSWORD='$(SQLSERVER_PASSWORD)' $(SQLSERVER_IMAGE)
	sh scripts/wait-for-sql.sh authorizer_sqlserver sqlserver && \
	docker exec authorizer_sqlserver /opt/mssql-tools18/bin/sqlcmd -C -S localhost -U sa \
		-P '$(SQLSERVER_PASSWORD)' -Q "CREATE DATABASE authorizer_test" && \
	{ go clean --testcache; TEST_DBS="sqlserver" $(GO_TEST_ALL); }; \
	status=$$?; \
	docker rm -vf authorizer_sqlserver; \
	exit $$status

test-cleanup-mysql:
	-docker rm -vf authorizer_mysql
test-cleanup-mariadb:
	-docker rm -vf authorizer_mariadb
test-cleanup-mongodb:
	-docker rm -vf authorizer_mongodb_db
test-cleanup-scylladb:
	-docker rm -vf authorizer_scylla_db
test-cleanup-cassandradb:
	-docker rm -vf authorizer_cassandra_db
test-cleanup-arangodb:
	-docker rm -vf authorizer_arangodb
test-cleanup-dynamodb:
	-docker rm -vf authorizer_dynamodb
test-cleanup-couchbase:
	-docker rm -vf authorizer_couchbase
test-cleanup-sqlserver:
	-docker rm -vf authorizer_sqlserver
generate-graphql:
	go run github.com/99designs/gqlgen --verbose generate && go mod tidy
generate-db-template:
	cp -rf internal/storage/db/provider_template internal/storage/db/${dbname}
	find internal/storage/db/${dbname} -type f -exec sed -i -e 's/provider_template/${dbname}/g' {} \;

# ----------------------------------------------------------------------------
# Protobuf (Phase 0+): public-API source of truth under ./proto.
# `buf` is installed on demand into $(GOBIN) if missing.
# ----------------------------------------------------------------------------
BUF ?= $(shell command -v buf 2>/dev/null)
BUF_VERSION ?= v1.47.2

.PHONY: proto-tools proto-lint proto-breaking proto-gen proto-check proto-gen-clients proto-check-clients

proto-tools:
	@if [ -z "$(BUF)" ]; then \
		echo "Installing buf $(BUF_VERSION) via go install"; \
		go install github.com/bufbuild/buf/cmd/buf@$(BUF_VERSION); \
	fi

proto-lint: proto-tools
	cd proto && buf lint

# Compare the working tree's proto against origin/main; fails on breaking changes.
# Override BUF_BREAKING_AGAINST for local runs (e.g. "main" or a SHA).
# The `#` must stay escaped: make treats a bare one as a comment, which silently
# truncated this to `.git` — no subdir, so every import failed to resolve, and
# no branch, so it compared against the working tree rather than origin/main.
BUF_BREAKING_AGAINST ?= .git\#branch=origin/main,subdir=proto
proto-breaking: proto-tools
	cd proto && buf breaking --against '../$(BUF_BREAKING_AGAINST)'

proto-gen: proto-tools
	cd proto && buf dep update && buf generate

# Fail when proto sources changed but gen/ was not regenerated and committed.
proto-check: proto-gen
	@git diff --exit-code -- gen/ || (echo "gen/ is stale; run make proto-gen and commit the result" && exit 1)

# Client-SDK stub generation (separate template from proto-gen above). Outputs
# gen/ts, vendored into authorizer-js. Go and Python stubs are no longer
# generated here — they live in the dedicated authorizer-proto-go /
# authorizer-proto-python packages (BSR-driven, consumed as real dependencies).
# NOT covered by proto-gen/proto-check, so gen/ts needs its own staleness gate.
proto-gen-clients: proto-tools
	cd proto && buf dep update && buf generate --template buf.gen.clients.yaml --include-imports

# Fail when proto sources changed but the vendored TS stubs were not
# regenerated and committed.
proto-check-clients: proto-gen-clients
	@git diff --exit-code -- gen/ts || (echo "client SDK stubs (gen/ts) are stale; run make proto-gen-clients and commit the result" && exit 1)

# ----------------------------------------------------------------------------
# Formatting & linting (Go + TypeScript). `make fmt` before committing,
# `make lint` in CI. golangci-lint is installed on demand if missing.
# ----------------------------------------------------------------------------
GOLANGCI_LINT ?= $(shell command -v golangci-lint 2>/dev/null)
GOLANGCI_LINT_VERSION ?= v2.15.0

.PHONY: fmt fmt-go fmt-ts lint lint-go lint-ts lint-tools

# Format everything.
fmt: fmt-go fmt-ts

# gofmt -s over all hand-written Go sources (generated protobuf output under
# gen/ is excluded — it is owned by buf).
fmt-go:
	@gofmt -s -w $(shell find . -type f -name '*.go' -not -path './gen/*')

# Prettier over both web apps via their configured format scripts.
fmt-ts:
	cd web/app && npm run format
	cd web/dashboard && npm run format

# Lint everything.
lint: lint-go lint-ts

lint-tools:
	@if [ -z "$(GOLANGCI_LINT)" ]; then \
		echo "Installing golangci-lint $(GOLANGCI_LINT_VERSION)"; \
		go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@$(GOLANGCI_LINT_VERSION); \
	fi

# golangci-lint over the module. Generated code under gen/ is excluded via
# .golangci.yml.
lint-go: lint-tools
	golangci-lint run ./...

# Scan the module for known vulnerabilities. Fails on any reachable finding that
# .govulncheck-allow does not list; CI runs this exact target.
.PHONY: vulncheck
vulncheck: ## Run govulncheck, gated on the .govulncheck-allow allowlist
	./scripts/govulncheck.sh

# Prettier in --check mode: fails (non-zero) if any web source is unformatted.
lint-ts:
	cd web/app && npx prettier --check 'src/**/*.(ts|tsx|js|jsx)'
	cd web/dashboard && npx prettier --check 'src/**/*.(ts|tsx|js|jsx)'

# --- Performance testing (see perf/README.md) ---
# BASE_URL/VUS/DURATION/ADMIN_SECRET/CLIENT_ID/CLIENT_SECRET/TUPLES are read
# from the environment by the underlying k6 scripts; export before invoking.

# Embedded FGA engine in-process ceiling — no HTTP/DB round trip.
# Override background tuple volume: FGA_BENCH_TUPLES=1000000 make perf-fga-bench
.PHONY: perf-fga-bench
perf-fga-bench:
	go test ./internal/authorization/engine/openfga/... -run '^$$' -bench . -benchmem

.PHONY: perf-seed
perf-seed:
	k6 run perf/k6/seed_fga.js

.PHONY: perf-k6-login
perf-k6-login:
	k6 run perf/k6/login.js

.PHONY: perf-k6-s2s
perf-k6-s2s:
	k6 run perf/k6/s2s_client_credentials.js

.PHONY: perf-k6-validate
perf-k6-validate:
	k6 run perf/k6/validate_jwt.js

.PHONY: perf-k6-check
perf-k6-check:
	k6 run perf/k6/fga_check.js

.PHONY: test-k8s
test-k8s: ## Run the Kubernetes workload-identity e2e suite against a throwaway kind/k3d cluster
	@./scripts/k8s-e2e.sh

.PHONY: e2e-playground
e2e-playground: ## Run the live-playground e2e suite (OIDC/SAML/SCIM/SSO/OAuth/MFA) against an ephemeral docker-compose stack
# The explicit `build` below is load-bearing: `docker compose up` builds an image
# only when one does not already exist, so without it a second run silently
# reuses the image from the FIRST run and the whole suite tests stale server
# code. `down -v` at the end removes containers and volumes, never images, so a
# stale image survives indefinitely. Building every service (rather than adding
# --build to the `up` list) covers the instances started implicitly through the
# playwright service's depends_on — authorizer-webauthn, -magic-link,
# -mfa-enforced, -mfa-magic-link, -replica-a/-b, webhook-sink — which are never
# named in the `up` line and so would otherwise never be rebuilt. Layer caching
# makes this close to free when nothing changed.
	export DOCKER_DEFAULT_PLATFORM=linux/$$(uname -m | sed -e 's/x86_64/amd64/' -e 's/aarch64/arm64/'); \
	docker compose -f e2e-playground/docker-compose.yml build; \
	status=$$?; \
	if [ $$status -eq 0 ]; then \
		docker compose -f e2e-playground/docker-compose.yml up -d --wait authorizer authorizer-sso authorizer-email-verify mock-oauth mock-saml-idp mailpit sms-sink; \
		status=$$?; \
	fi; \
	if [ $$status -eq 0 ]; then \
		docker compose -f e2e-playground/docker-compose.yml run --rm --build playwright npx playwright test; \
		status=$$?; \
	fi; \
	docker compose -f e2e-playground/docker-compose.yml down -v; \
	exit $$status

.PHONY: e2e-playground-sdk
e2e-playground-sdk: ## Run the SDK-driven Go suite (drives authorizer-go over the enterprise/MFA surface) against an ephemeral docker-compose stack
	export DOCKER_DEFAULT_PLATFORM=linux/$$(uname -m | sed -e 's/x86_64/amd64/' -e 's/aarch64/arm64/'); \
	docker compose -f e2e-playground/docker-compose.yml up -d --wait --build authorizer authorizer-webauthn authorizer-mfa-enforced authorizer-mfa-magic-link mock-oauth mock-saml-idp mailpit sms-sink webhook-sink; \
	status=$$?; \
	if [ $$status -eq 0 ]; then \
		docker compose -f e2e-playground/docker-compose.yml run --rm --build go-sdk-tests; \
		status=$$?; \
	fi; \
	docker compose -f e2e-playground/docker-compose.yml down -v; \
	exit $$status
