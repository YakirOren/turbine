

# turbine

[![Go Reference](https://pkg.go.dev/badge/github.com/YakirOren/turbine.svg)](https://pkg.go.dev/github.com/YakirOren/turbine)
[![Go Report Card](https://goreportcard.com/badge/github.com/YakirOren/turbine)](https://goreportcard.com/report/github.com/YakirOren/turbine)
[![Test](https://github.com/YakirOren/turbine/actions/workflows/test.yml/badge.svg)](https://github.com/YakirOren/turbine/actions/workflows/test.yml)

SQLite-based durable workflow engine for Go. No external dependencies, single binary.

[![Dashboard screenshot](docs/screenshots/steps-page-logs.png)](https://turbine.yakir.io/)

## Install

```bash
go get github.com/YakirOren/turbine
```

## Features

**Durability**
- **Durable workflows**, survive crashes, restart where they left off
- **Steps**, record intermediate results, replay on recovery
- **Step retries**, automatic retries with exponential backoff
- **Durable sleep**, `turbine.Sleep` survives restarts and resumes with only the remaining time

**Coordination**
- **Queues**, concurrency control, priority, rate limiting, partitioning
- **Scheduled workflows**, cron expressions via the built-in scheduler
- **Send/Receive**, inter-workflow messaging, or suspend a workflow until an event arrives
- **Events**, key-value signaling between workflows

**Lifecycle**
- **Timeout/Deadline**, cancel workflows after a duration or at a specific time
- **Garbage collection**, automatic cleanup of completed workflows

## Dashboard: OIDC login and base path

`dashboard.Mount(app, rt, opts...)` serves the SPA at `/_/turbine/` and the API at `/api/pt/`. By default every data route requires a PocketBase superuser. Two options change that.

```go
dashboard.Mount(app, rt,
	dashboard.WithBasePath(dashboard.BasePath{Path: "/turbine"}),
	dashboard.WithOIDC(dashboard.OIDC{
		IssuerURL:     "https://sso.example.com/auth/realms/acme", // Keycloak 17+: https://host/realms/acme
		ClientID:      "turbine-painel",
		ViewerRoles:   []string{"turbine-viewer"},
		OperatorRoles: []string{"turbine-operator"},
	}),
)
```

Invalid options (bad `Path`, empty `IssuerURL`/`ClientID`, no roles) make the `OnServe` hook fail, so `app.Start` returns the error.

### WithOIDC

The SPA runs the Authorization Code + PKCE flow against RH-SSO or Keycloak and sends the access token on every request. The server is stateless: it validates the signature through the JWKS found by discovery (cached, refreshed on key rotation), `iss`, `exp`/`nbf` (with `ClockSkew`, default 30s) and that `aud` contains `ClientID` or `azp` equals it. Only the issuer URL differs between products.

- Roles are read from `RoleClaim` (default `realm_access.roles`) and always also from `realm_access.roles` and `resource_access.<ClientID>.roles`.
- `GET`/`HEAD` need a viewer or operator role; every other method needs an operator role. No role: 403. Missing or invalid token: 401.
- Protected: everything under `/api/` (`/api/pt/*`, `/api/collections/*`, `/api/realtime`, `/api/files/*`, `/api/batch`, ...). Open: the SPA static files under `/_/turbine/` and `/api/health`.
- Realtime: the SSE connect (`GET /api/realtime`) is open, because `EventSource` cannot send headers and the stream carries nothing until `POST /api/realtime` sets subscriptions. That `POST` requires a valid token and is treated as a read (viewers may subscribe). `OPTIONS` (CORS preflight) is not checked either.
- An authorized request runs as a synthetic superuser (`oidc@turbine.local`, random password, created at startup), so `RequireSuperuserAuth`, collection rules and realtime work unchanged. PocketBase's own token is ignored on `/api/` while OIDC is on.
- Password, OTP, OAuth2 and refresh login of `_superusers` return 403.
- Only the routes the dashboard uses are reachable with an OIDC token: `/api/pt/*`, records of the `pt_*` collections (`/api/collections/pt_*/records`), `/api/files/*` and `/api/realtime`. The rest of the PocketBase API (settings, backups, logs, collection schema, batch, other collections) returns 403, so the synthetic superuser never acts as a PocketBase administrator.
- Every write is audited through `app.Logger()` (`sub`, `preferred_username`, `method`, `route`, `path`, `workflow_id` when present). The claims are on the request as `e.Get("oidc_claims")`.
- Discovery is lazy: if the IdP is down at startup the app still boots and requests get 503 until discovery succeeds (retried at most every 3s).

Keycloak / RH-SSO client:

- Public client (client authentication off), Standard Flow on, PKCE method `S256` required.
- Valid redirect URI `https://<host><basePath>/_/turbine/callback`; valid post-logout redirect URI `https://<host><basePath>/_/turbine/`; web origin `https://<host>`.
- Client roles `turbine-viewer` and `turbine-operator` (or realm roles, in which case `realm_access.roles` already works).
- Add an audience mapper that puts `ClientID` in `aud`, or rely on `azp`, which Keycloak sets to the client id.
- Issuer: RH-SSO 7.x `https://<host>/auth/realms/<realm>`, Keycloak 17+ `https://<host>/realms/<realm>`.

### WithBasePath

`BasePath{Path: "/turbine"}` is a public prefix, since PocketBase's `/api` prefix is fixed: the SPA lives at `/turbine/_/turbine/`, the API at `/turbine/api/pt/*`, `/turbine/api/collections/*`, `/turbine/api/realtime` and `/turbine/api/files/*`. `Path` starts with `/` and has no trailing `/`; empty means root.

- Default: the dashboard strips the prefix itself. It wraps `se.Server.Handler` after `se.Next()` in the `OnServe` hook, which works because PocketBase's `apis.Serve` assigns the handler in the last step of the chain and serves after the trigger returns. Requests outside the prefix get 404; the bare `/turbine` redirects to the SPA. This only works when the app is served by `apis.Serve`; any other host must apply `http.StripPrefix` itself.
- `ProxyStripsPrefix: true`: the reverse proxy already removes the prefix; the server only uses `Path` to build URLs (SPA, `<base href>`, OIDC redirect) and does not strip.

### Runtime config injected in index.html

Every `index.html` response (also the SPA fallback) gets, right after `<head>`, a `<base href>` and `<meta name="turbine-config" content="...">` (HTML-escaped JSON), and `Cache-Control: no-store`. An existing `<base>` is replaced. Without OIDC: `{"basePath":"","auth":"pocketbase"}`; with OIDC the JSON also carries `issuer`, `clientId`, `viewerRoles`, `operatorRoles` and `roleClaim`. With a base path, root-relative `src`/`href` attributes under `/_/turbine/` are prefixed too. The same UI build serves any base path and login mode.

## [Documentation](https://turbine.yakir.io/)

- Concepts: [workflows](https://turbine.yakir.io/concepts/workflows), [steps](https://turbine.yakir.io/concepts/steps), [checkpoints](https://turbine.yakir.io/concepts/checkpoints), [queues](https://turbine.yakir.io/concepts/queues), [scheduling](https://turbine.yakir.io/concepts/scheduling), [communication](https://turbine.yakir.io/concepts/communication), [kv-store](https://turbine.yakir.io/concepts/kv-store), [lifecycle](https://turbine.yakir.io/concepts/lifecycle), [errors](https://turbine.yakir.io/concepts/errors)
- API reference: [workflows](https://turbine.yakir.io/api/workflows), [steps](https://turbine.yakir.io/api/steps), [queues](https://turbine.yakir.io/api/queues), [configuration](https://turbine.yakir.io/api/configuration)

## Examples

Every feature has a runnable example under [`examples/`](examples/). Start with [`basic`](examples/basic/) for a minimal workflow.

| Example | What it shows |
|---|---|
| [`basic`](examples/basic/) | Minimal workflow |
| [`steps`](examples/steps/) | Multi-step order processing |
| [`concurrent`](examples/concurrent/) | Parallel steps with `DoAsync` |
| [`retry`](examples/retry/) | Step retries with exponential backoff |
| [`sleep`](examples/sleep/) | Durable sleep |
| [`queue`](examples/queue/) | Queue with concurrency and rate limiting |
| [`scheduled`](examples/scheduled/) | Cron-scheduled workflows |
| [`events`](examples/events/) | Key-value events and `Send`/`Receive` |
| [`onboarding`](examples/onboarding/) | Event-driven onboarding with `Recv` and `Sleep` |
| [`lifecycle`](examples/lifecycle/) | Cancel, resume, and inspect workflows |
| [`app-access`](examples/app-access/) | Access the app from within workflow steps |
| [`products`](examples/products/) | Generate files and deliver them via a `ProductSender` |
| [`connector`](examples/connector/) | Live connections with `WithoutCheckpoint` |
| [`dashboard`](examples/dashboard/) | Full demo with the dashboard UI mounted |
