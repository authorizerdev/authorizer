<p align="center">
  <img src="https://authorizer.dev/images/logo.png" alt="Authorizer" width="200" />
</p>

<h1 align="center">Authorizer</h1>

<p align="center">
  Open-source authentication and authorization for your applications.<br />
  Bring your own database and stay in control of user data.
</p>

<p align="center">
  <a href="https://docs.authorizer.dev/">Documentation</a> ·
  <a href="https://docs.authorizer.dev/core/oauth2-oidc">OAuth 2.0 / OIDC</a> ·
  <a href="MIGRATION.md">v1 → v2 migration</a> ·
  <a href="CONTRIBUTING.md">Contributing</a> ·
  <a href="https://discord.gg/Zv2D5h6kkK">Discord</a>
</p>

<p align="center">
  <a href="https://github.com/authorizerdev/authorizer/actions/workflows/ci.yml"><img src="https://github.com/authorizerdev/authorizer/actions/workflows/ci.yml/badge.svg" alt="CI" /></a>
  <a href="https://quay.io/repository/authorizer/authorizer"><img src="https://quay.io/repository/authorizer/authorizer/status" alt="Docker Repository on Quay" /></a>
  <a href="https://goreportcard.com/report/github.com/authorizerdev/authorizer"><img src="https://goreportcard.com/badge/github.com/authorizerdev/authorizer" alt="Go Report Card" /></a>
  <a href="https://bestpractices.coreinfrastructure.org/"><img src="https://img.shields.io/badge/CII%20Best%20Practices-enroll-blue" alt="CII Best Practices" /></a>
  <a href="https://github.com/authorizerdev/authorizer/actions/workflows/govulncheck.yml"><img src="https://github.com/authorizerdev/authorizer/actions/workflows/govulncheck.yml/badge.svg?event=schedule" alt="govulncheck" /></a>
  <a href="https://securityscorecards.dev/viewer/?uri=github.com/authorizerdev/authorizer"><img src="https://api.securityscorecards.dev/projects/github.com/authorizerdev/authorizer/badge" alt="OpenSSF Scorecard" /></a>
</p>

**Authorizer** is an open-source authentication and authorization server you can self-host. Connect any of 17 supported databases ([Postgres](https://www.postgresql.org/), [MySQL](https://www.mysql.com/), [MariaDB](https://mariadb.org/), [SQLite](https://www.sqlite.org/index.html), [libSQL / Turso](https://turso.tech/), [SQL Server](https://www.microsoft.com/en-us/sql-server/), [YugaByte](https://www.yugabyte.com/), [CockroachDB](https://www.cockroachlabs.com/), [PlanetScale](https://planetscale.com/), [SereneDB](https://www.serenedb.com/), [SurrealDB](https://surrealdb.com/), [Cassandra](https://cassandra.apache.org/), [ScyllaDB](https://www.scylladb.com/), [MongoDB](https://mongodb.com/), [ArangoDB](https://www.arangodb.com/), [DynamoDB](https://aws.amazon.com/dynamodb/), and [Couchbase](https://www.couchbase.com/)) and run OAuth2/OIDC, social login, MFA, magic links, RBAC, webhooks, and email templates from one place.

> **v2 note:** Authorizer v2 uses **CLI arguments** for all configuration. The server does **not** read from `.env` or OS environment variables. Pass config when starting the binary (e.g. `./authorizer --client-id=... --client-secret=...`). See [MIGRATION.md](MIGRATION.md).

## Quick start (local)

Prerequisites: [Go](https://golang.org/dl/) ≥ 1.24 (see `go.mod`).

```bash
git clone https://github.com/authorizerdev/authorizer.git
cd authorizer
make dev
```

`make dev` runs the server with SQLite and development defaults (RS256 keys, sample client credentials). Open the URL printed in the logs (default port **8080**) and sign in with `--admin-secret` (`admin` in dev).

For production builds, tests, and Docker, see [Getting Started](#getting-started) below.

## Introduction



#### We offer the following functionality

- ✅ Sign-in / Sign-up with email ID and password
- ✅ Secure session management
- ✅ Email verification
- ✅ OAuth2 and OpenID Connect compatible APIs (IdP, Relying Party/broker, and both simultaneously for multi-tenant SSO)
- ✅ Machine-to-machine (service-to-service) authentication with `client_credentials` grant and secretless workload identity (RFC 7523 client_assertion, Kubernetes projected ServiceAccount tokens, TokenReview). Works out of the box on **EKS, GKE and AKS**, which publish a public OIDC issuer and JWKS by default. Clusters left on the default issuer (`kubernetes.default.svc`, e.g. kubeadm/kind) publish private addresses that Authorizer's SSRF guard refuses — point `jwks_url` at a reachable mirror of `/openid/v1/jwks` (`key_source_type: static_jwks_url`); `issuer_url` only has to match the token's `iss` and is never fetched. Verified by `make test-k8s`. SPIFFE JWT-SVID is **preview**: its draft (`draft-schwenkschuster-oauth-spiffe-client-auth-00`) expired 2026-01-02, is not WG-adopted, and its assertion-type URN is not IANA-registered, so the value may change
- ✅ Agent-to-agent (A2A) delegation via RFC 8693 token-exchange with nested `act` chains and scope attenuation
- ✅ APIs to update profile securely
- ✅ Forgot password flow using email
- ✅ Social logins (Google, GitHub, Facebook, LinkedIn, Apple, Discord, Twitter, Twitch, Roblox, Microsoft)
- ✅ WebAuthn / passkey registration and login (FIDO2 security keys, Windows Hello, Touch ID, Face ID, etc.)
- ✅ Role-based access management
- ✅ Fine-grained authorization (ReBAC via embedded OpenFGA)
- ✅ Password-less login with magic link
- ✅ TOTP-based multi-factor authentication
- ✅ SMS OTP via Twilio
- ✅ Email OTP as an MFA factor
- ✅ Email templating
- ✅ Webhooks
- ✅ Enterprise SSO — SAML 2.0 as Service Provider (upstream IdP) and Identity Provider (downstream SP), OIDC broker, verified email domains, and home realm discovery
- ✅ SCIM 2.0 user and group provisioning with RFC 7644 compliance
- ✅ Multi-tenant / org-scoped admin roles and isolation
- ✅ GraphQL, REST, gRPC, and MCP APIs (all transports share the same service layer for public auth operations)
- ✅ Remote MCP server for AI agents — OAuth 2.1 protected, RFC 9728 discovery, RFC 8707 audience-bound tokens
- ✅ Admin API — user management, webhooks, email templates, audit logs, and FGA model/tuples over GraphQL, gRPC, and REST transports
- ✅ Rate limiting and security hardening (CSRF, CORS, HSTS, CSP, trusted proxies)
- ✅ Prometheus metrics and health/readiness endpoints

## Roadmap

**Shipped**

- ✅ [Go SDK](https://github.com/authorizerdev/authorizer-go) — user + admin client, protocol selection (gRPC / REST / GraphQL)
- ✅ [JavaScript / TypeScript SDK](https://github.com/authorizerdev/authorizer-js) — v3.3.0; user + admin client, GraphQL + REST
- ✅ [Python SDK](https://github.com/authorizerdev/authorizer-py) — `authorizer-py` v0.2.0 (v0.3.0 in pre-release: `pip install --pre authorizer-py`); sync + async clients, admin API
- ✅ [React SDK](https://github.com/authorizerdev/authorizer-react) — v2.0.7 (v2.2.0 on the `rc` tag); `protocol` prop, pre-built login/signup components
- ✅ [Vue SDK](https://github.com/authorizerdev/authorizer-vue) — beta; no admin client or protocol selection yet
- ✅ [Svelte SDK](https://github.com/authorizerdev/authorizer-svelte) — beta; no admin client or protocol selection yet
- ✅ Kubernetes Helm Chart (v2.2.1, appVersion 2.3.0)
- ✅ Render one-click deploy
- ✅ Edge deployment via Fly.io

**Planned**

- [Flutter SDK](https://github.com/authorizerdev/authorizer-flutter-sdk) — repository exists; not yet published to pub.dev
- Migration guides for SSO/SAML/SCIM setup (coming soon)
- React Native SDK
- Android Native SDK
- iOS native SDK
- PHP SDK
- WordPress plugin
- AMI / Digital Ocean Droplet / Azure
- Password-less login with mobile number and OTP SMS (non-Twilio)

# Getting Started

## Step 1: Get Authorizer Instance

### Deploy Production Ready Instance

Deploy production ready Authorizer instance using one click deployment options available below


| **Infra provider** |                                                                                            **One-click link**                                                                                            |               **Additional information**               |
| :----------------: | :------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------: | :----------------------------------------------------: |
|    Railway.app     |                   [![Deploy on Railway](https://railway.com/button.svg)](https://railway.com/deploy/authorizer-1?referralCode=FEF4uT&utm_medium=integration&utm_source=template&utm_campaign=generic)                     | [docs](https://docs.authorizer.dev/deployment/railway) |
|       Heroku       | <a href="https://heroku.com/deploy?template=https://github.com/authorizerdev/authorizer-heroku"><img src="https://www.herokucdn.com/deploy/button.svg" alt="Deploy to Heroku" style="height: 44px;"></a> | [docs](https://docs.authorizer.dev/deployment/heroku)  |
|       Render       |                     [![Deploy to Render](https://render.com/images/deploy-to-render-button.svg)](https://render.com/deploy?repo=https://github.com/authorizerdev/authorizer-render)                      | [docs](https://docs.authorizer.dev/deployment/render)  |
|       Koyeb       | <a target="_blank" href="https://app.koyeb.com/deploy?name=authorizer&type=docker&image=quay.io/authorizer/authorizer&env[PORT]=8000&env[DATABASE_TYPE]=postgres&env[DATABASE_URL]=CHANGE_ME&ports=8000;http;/"><img alt="Deploy to Koyeb" src="https://www.koyeb.com/static/images/deploy/button.svg" /></a> | [docs](https://docs.authorizer.dev/deployment/koyeb)  |
|     RepoCloud     | <a href="https://repocloud.io/details/?app_id=174"><img src="https://d16t0pc4846x52.cloudfront.net/deploy.png" alt="Deploy on RepoCloud"></a> | [docs](https://repocloud.io/details/?app_id=174) |
| Alibaba Cloud| <a target="_blank" href="https://computenest.console.aliyun.com/service/instance/create/default?type=user&ServiceName=Authorizer%E7%A4%BE%E5%8C%BA%E7%89%88"><img src="https://service-info-public.oss-cn-hangzhou.aliyuncs.com/computenest-en.svg" alt="Alibaba Cloud" /></a> | [docs](https://docs.authorizer.dev/deployment/alibaba-cloud) |
| ZopDay | <a target="_blank" href="https://zop.dev/zopday/app/deploy?image=docker.io/lakhansamani/authorizer-oneclick:latest&port=8080&memory=256Mi&utm_source=github&utm_medium=one_click&utm_content=authorizer"><img src="https://zop.dev/deploytozopday-inkhard.svg" alt="Deploy on ZopDay" /></a> | [docs](https://github.com/authorizerdev/authorizer-oneclick) |
| Railyard | <a target="_blank" href="https://app.railyard.run/deploy?repo=https://github.com/authorizerdev/authorizer"><img src="https://app.railyard.run/deploy/badge" alt="Deploy to Railyard" /></a> | [docs](https://railyard.run/docs/deploy-button/) |
| Pethost | <a target="_blank" href="https://pethost.dev/templates/authorizer/"><img src="https://pethost.dev/button.svg" alt="Deploy on Pethost" /></a> | [docs](https://pethost.dev/templates/authorizer/) |
| Simafri | <a target="_blank" href="https://www.simafri.com/en/guides/self-host-authorizer/"><img src="https://www.simafri.com/assets/img/self-host-on-simafri.svg" alt="Self-host on Simafri" /></a> | [docs](https://www.simafri.com/en/guides/self-host-authorizer/) |
| Weeny Cloud | <a target="_blank" href="https://weeny.cloud/deploy/authorizer"><img src="https://weeny.cloud/deploy-on-weeny-cloud.svg" alt="Deploy on Weeny Cloud" /></a> | [docs](https://weeny.cloud/recipes/authorizer) |
| NodeRings | <a target="_blank" href="https://noderings.com/deploy/authorizer"><img src="https://noderings.com/badges/deploy-on-noderings.svg" alt="Deploy on NodeRings" /></a> | [docs](https://noderings.com/deploy/authorizer) |


### Deploy Authorizer Using Source Code

This guide helps you practice using Authorizer to evaluate it before you use it in a production environment. It includes instructions for installing the Authorizer server in local or standalone mode.

#### Prerequisites

- OS: Linux or macOS or Windows
- [Go](https://golang.org/dl/) >= 1.24 (see `go.mod`)
- [Node.js](https://nodejs.org/) >= 18 and npm (only if building the web app and dashboard)

#### Project Setup

1. Fork the [authorizer](https://github.com/authorizerdev/authorizer) repository (**skip if you already have access**)
2. Clone: `git clone https://github.com/authorizerdev/authorizer.git` (or your fork URL)
3. `cd authorizer`
4. **Fastest path:** `make dev` — SQLite, RS256 dev keys, sample OAuth client (see [Quick start](#quick-start-local))
5. **Full build:** `make build` (or `go build -o build/authorizer .`); optionally `make build-app` and `make build-dashboard`
6. **Custom flags** instead of `make dev`:
  ```bash
  ./build/authorizer \
    --database-type=sqlite \
    --database-url=test.db \
    --url=http://localhost:8080 \
    --jwt-type=HS256 \
    --jwt-secret=test \
    --encryption-key=test-encryption-key \
    --admin-secret=admin \
    --client-id=123456 \
    --client-secret=secret
  ```
  > **v2:** The server does **not** read from `.env`. All configuration must be passed as CLI arguments. See [MIGRATION.md](MIGRATION.md) for the full mapping of env vars to flags.

### Run with Docker

```sh
docker run -p 8080:8080 \
  -v authorizer_data:/authorizer/data \
  quay.io/authorizer/authorizer \
  --database-type=sqlite \
  --database-url=/authorizer/data/data.db \
  --url=http://localhost:8080 \
  --client-id=123456 \
  --client-secret=secret \
  --admin-secret=admin \
  --jwt-type=HS256 \
  --jwt-secret=test \
  --encryption-key=test-encryption-key
```

Then open `http://localhost:8080/app` (login) and `http://localhost:8080/dashboard` (admin, secret `admin`). These values are placeholders for local use only.

- `--url` is required: the server refuses to start without it.
- An app on another origin (e.g. a React dev server on `http://localhost:3000`) also needs `--allowed-origins=http://localhost:8080,http://localhost:3000`. List the server's own URL too.
- `HS256` publishes an empty JWKS. If a backend or MCP server verifies tokens through `/.well-known/jwks.json`, use `RS256`/`ES256` with `--jwt-private-key` and `--jwt-public-key`.

The image runs as the non-root user `authorizer` (UID 1000) and ships `/authorizer/data` owned by it, so a named volume mounted there is writable without extra flags. For a bind mount, make the host directory writable by UID 1000 first (`mkdir -p ./data && sudo chown 1000:1000 ./data`). Images older than v2.4.9 lack that directory; add `-u root` for those. See the [Docker deployment guide](https://docs.authorizer.dev/deployment/docker).

- Port **8080** serves the app and GraphQL; use `-p 8080:8080` to expose it.
- Volume `authorizer_data` persists the SQLite DB; use a named volume or a host path (e.g. `-v $(pwd)/data:/authorizer/data`).
- All config is passed as CLI arguments (the image uses `ENTRYPOINT ["./authorizer"]` so args after the image name go to the binary). See [MIGRATION.md](MIGRATION.md) for the full list of flags.

#### Database on your laptop (Postgres, MySQL, etc.)

Inside a container, **`localhost` / `127.0.0.1` is the container itself**, not your machine. Use a host alias instead:

- **Docker Desktop (macOS / Windows):** use `host.docker.internal` in `--database-url` or `--database-host` (built in).

  ```sh
  docker run -p 8080:8080 quay.io/authorizer/authorizer \
    --database-type=postgres \
    --database-url="postgres://user:pass@host.docker.internal:5432/dbname?sslmode=disable" \
    ...
  ```

- **Linux (Docker Engine):** add the same hostname so it resolves to the host:

  ```sh
  docker run -p 8080:8080 --add-host=host.docker.internal:host-gateway \
    quay.io/authorizer/authorizer \
    --database-type=postgres \
    --database-url="postgres://user:pass@host.docker.internal:5432/dbname?sslmode=disable" \
    ...
  ```

- **Alternative on Linux:** use the docker bridge gateway IP (often `172.17.0.1`) if your DB listens on `0.0.0.0`, or run with **`--network host`** so the container shares the host network (then `localhost` works; port mapping `-p` is not used the same way).

Ensure the database accepts **non-localhost** connections (e.g. `listen_addresses` in Postgres, bind address in MySQL) and that your OS firewall allows the Docker subnet.

**Extending the image with env-based config (e.g. Railway):** Authorizer v2 takes CLI flags only, so a platform that injects env vars needs a shell to expand them when the container starts. Override `ENTRYPOINT` with a shell and pass the whole command as **one exec-form `CMD` string**. A shell-form `CMD` does not work here: Docker wraps it in a second `/bin/sh -c`, and the container starts an empty shell instead of Authorizer.

```dockerfile
FROM quay.io/authorizer/authorizer:2.5.3
ENTRYPOINT ["/bin/sh", "-c"]
CMD ["exec ./authorizer \
  --database-type=\"${DATABASE_TYPE:-postgres}\" \
  --database-url=\"${DATABASE_URL}\" \
  --url=\"${AUTHORIZER_URL}\" \
  --client-id=\"${CLIENT_ID}\" \
  --client-secret=\"${CLIENT_SECRET}\" \
  --admin-secret=\"${ADMIN_SECRET}\" \
  --jwt-type=\"${JWT_TYPE:-HS256}\" \
  --jwt-secret=\"${JWT_SECRET}\""]
```

Write `${VAR}`, not `$${VAR}`: Docker does not expand variables in an exec-form `CMD`, so the shell expands them at startup. `exec` makes Authorizer the container's main process, so `docker stop` shuts it down cleanly. Add other flags the same way.

### Deploy Authorizer using binaries

Deploy / Try Authorizer using binaries. With each [Authorizer Release](https://github.com/authorizerdev/authorizer/releases), binaries are baked with required deployment files and bundled. You can download a specific version for the following operating systems:

- macOS (amd64, arm64)
- Linux (amd64, arm64)

#### Download and unzip bundle

- Download the bundle for your OS/arch from the [release page](https://github.com/authorizerdev/authorizer/releases)

> Note: For Windows, we recommend running Authorizer via Docker.

- Unzip (Mac / Linux):
  ```sh
  tar -zxf authorizer-VERSION-OS-ARCH.tar.gz
  cd authorizer-VERSION-OS-ARCH
  ```

#### Start Authorizer

- Run the binary with required CLI arguments:
  ```sh
  ./authorizer \
    --database-type=sqlite \
    --database-url=test.db \
    --url=http://localhost:8080 \
    --jwt-type=HS256 \
    --jwt-secret=test \
    --encryption-key=test-encryption-key \
    --admin-secret=admin \
    --client-id=123456 \
    --client-secret=secret
  ```

> **v2:** The binary is named `authorizer` (not `server`). Configuration is passed via CLI arguments; `.env` is not read. On macOS you may need: `xattr -d com.apple.quarantine authorizer`

## Step 2: Setup Instance

- Open the Authorizer instance endpoint in your browser
- Sign in as admin using the `--admin-secret` you configured at startup

> **v2:** Environment variables are **not** configurable from the dashboard. All configuration is set at startup via CLI arguments. See [MIGRATION.md](MIGRATION.md) for the full list of flags.

### Things to consider

- For social logins, you will need respective social platform key and secret
- For having verified users, you will need an SMTP server with an email address and password using which system can send emails. The system will send a verification link to an email address. Once an email is verified then, only able to access it.
  > Note: One can always disable the email verification to allow open sign up, which is not recommended for production as anyone can use anyone's email address 😅
- For persisting user sessions, you will need Redis URL (not in case of railway app). If you do not configure a Redis server, sessions will be persisted until the instance is up or not restarted. For better response time on authorization requests/middleware, we recommend deploying Redis on the same infra/network as your authorizer server.

## Testing

- Check the testing instructions [here](https://github.com/authorizerdev/authorizer/blob/main/CONTRIBUTING.md#testing)

## Integrating into your website

This example demonstrates how you can use `[@authorizerdev/authorizer-js](/authorizer-js/getting-started)` CDN version and have login ready for your site in few seconds. You can also use the ES module version of `[@authorizerdev/authorizer-js](/authorizer-js/getting-started)` or framework-specific versions like `[@authorizerdev/authorizer-react](/authorizer-react/getting-started)`

### Copy the following code in `html` file

> **Note:** Change AUTHORIZER_URL in the below code with your authorizer URL. Also, you can change the logout button component

```html
<script src="https://unpkg.com/@authorizerdev/authorizer-js/lib/authorizer.min.js"></script>

<script type="text/javascript">
	const authorizerRef = new authorizerdev.Authorizer({
		authorizerURL: `YOUR_AUTHORIZER_INSTANCE_URL`,
		redirectURL: window.location.origin,
		clientID: 'YOUR_CLIENT_ID', // value of --client-id flag used to start the server
	});

	// use the button selector as per your application
	const logoutBtn = document.getElementById('logout');
	logoutBtn.addEventListener('click', async function () {
		await authorizerRef.logout();
		window.location.href = '/';
	});

	async function onLoad() {
		const res = await authorizerRef.authorize({
			response_type: 'code',
			use_refresh_token: false,
		});
		if (res && res.access_token) {
			// you can use user information here, eg:
			const user = await authorizerRef.getProfile({
				Authorization: `Bearer ${res.access_token}`,
			});
			const userSection = document.getElementById('user');
			const logoutSection = document.getElementById('logout-section');
			logoutSection.classList.toggle('hide');
			userSection.innerHTML = `Welcome, ${user.email}`;
		}
	}
	onLoad();
</script>
```

---

### Support my work

