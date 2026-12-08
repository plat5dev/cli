# Local config (`plat5.local.yml`, `.env.local`, and `idp.yml`)

Canonical reference for `plat5.local.yml` and `.env.local` in `plat5 start` and `plat5 doctor`.

`plat5.local.yml` is strictly **laptop orchestration** (project ID, `cli:` floor, ports, modules, versions/source checkouts, local compose files, and trust file paths). A deployment never reads it; found by walking up from the working directory (`plat5.yml` sits beside it; relative paths resolve against its directory; unknown keys are errors). Portable deployment config lives in `plat5.yml` and `operator.yml`; runtime service settings and secrets use standard container environment variables in `.env.local`, and external OIDC/JWT issuers use portable `IDP_CONFIG_FILE` YAML files (`idp.yml`).

The minimum CLI schema version (`cli: ">=0.21.0"`) is tracked in [`internal/config/cliversion.go`](../../internal/config/cliversion.go). Every command checks `cli:` first so an older CLI reports an upgrade hint instead of failing on an unknown key; dev builds (no release version) pass every valid floor with a one-line notice.

## `.env.local` secret and runtime env loading

1. When `plat5 start` (or `plat5 doctor`) loads `plat5.local.yml`, it reads `.env.local` in the same directory if present (or the path in `env_file:` if overridden).
2. String values in `plat5.local.yml` support `${VAR}` and `${VAR:-default}` expansion sourced from process env first, then `.env.local`. Unresolved `${VAR}` without a default is a startup error naming the key and variable.
3. `.env.local` variables flow directly into the stack, infra, and app compose environments (process environment variables win over `.env.local` on conflict). Secrets such as `UPSTREAM_SIGNING_KEY`, `OPERATOR_UPSTREAM_SIGNING_KEY`, and `OTEL_EXPORTER_OTLP_HEADERS` flow strictly through runtime compose env and are never written in plaintext to generated `override.yml` files.
4. `plat5 init` / `plat5 add` always create `.env.local` with permissions `0600` and ensure `.env.local` is listed in `.gitignore`.
5. `plat5 doctor` warns if `.env.local` exists and is not ignored by git (when inside a git repo).

## `plat5.local.yml` schema

```yaml
project_id: my-app                 # plat5 init --project-id, else the directory name
cli: ">=0.21.0"                    # oldest plat5 CLI that reads this file
env_file: .env.local               # optional; default .env.local if present

versions:                          # image tags; plat5 init writes the latest of each
  plat5: v0.22.0
  auth: v0.6.0                     # also used by operator-auth
  operator: v0.12.0

source:                            # optional contributor overrides: build images from local checkouts
  plat5: ../plat5                  # keys match versions:; sourced modules need no version

modules:                           # auth, operator default true
  auth: true                       # set false when using idp_config: or AUTH_* in .env.local
  operator: true

infra:                             # project-owned infra (authorizers, local IdPs)
  compose: ./docker-compose.infra.yml   # stays running on `plat5 start -x app`

app:                               # your apps & consoles; skipped on `plat5 start -x app`
  compose: ./docker-compose.yml
  web: http://localhost:3001       # browser origin: wires local Auth redirects & Gateway CORS

compose_overrides: []              # optional extra compose files merged onto the core stack

idp_config: ./idp/idp.yml          # portable IDP_CONFIG_FILE for gateway (when modules.auth: false)
operator_idp_config: ./operator-idp/idp.yml  # portable IDP_CONFIG_FILE for operator (turns off operator-auth)

operator:
  config: ./operator.yml           # operator gateway's CONFIG_FILE; required with modules.operator: true
  auth: true                       # set false when using operator_idp_config or OPERATOR_AUTH_* in .env.local
  console:
    compose: ./operator-console/docker-compose.yml
    web: http://localhost:5412     # allowed on operator IdP and operator gateway CORS
  origins: []                      # additional origins (+ <origin>/callback) for operator IdP & gateway

auth:                              # local Plat5 Auth overrides beyond app.web
  clients: [plat5]                 # OAuth client IDs & gateway audiences (>1 switches to AUTH_CLIENTS_FILE)
  origins: []                      # additional browser origins (each also allows <origin>/callback)
  redirect_uris: []                # additional exact redirect URIs
  theme_file: ./theme.json         # optional Theme JSON for the local sign-in UI

ports:                             # host ports bound on ${PLAT5_BIND_HOST:-127.0.0.1}
  gateway: 5400
  auth: 5401
  control_plane: 5402
  grafana: 5403
  otlp_grpc: 4317
  otlp_http: 4318
  operator: 5410
  operator_auth: 5411

admin_token: dev-admin-token       # local loopback control-plane token only

observability:                     # controls local observability containers
  mode: local                      # local (lgtm + alloy, default) | alloy-only | off

otel:
  endpoint: https://otlp-gateway-prod-us-east-0.grafana.net/otlp
  headers:                         # passed as OTEL_EXPORTER_OTLP_HEADERS (comma-separated k=v)
    Authorization: "Basic ${GRAFANA_CLOUD_OTLP_AUTH}"
```

### Field & runtime rules

#### Loopback binding (`PLAT5_BIND_HOST`)
- Every embedded stack port (`gateway`, `auth`, `control_plane`, `grafana`, `otlp_grpc`, `otlp_http`, `operator`, `operator_auth`) publishes on `${PLAT5_BIND_HOST:-127.0.0.1}` by default so local dev services are not exposed on LAN interfaces.
- Set `PLAT5_BIND_HOST` in your environment (for example `0.0.0.0`) only when intentionally exposing local dev ports to another host or VM.

#### Multi-client local Auth (`auth.clients` & `AUTH_CLIENTS_FILE`)
- When `auth.clients` has a single entry (default `[plat5]`), `plat5 start` passes flat `AUTH_CLIENTS` / `AUTH_REDIRECT_URIS` env vars to local Plat5 Auth.
- When `auth.clients` has **more than one** client ID, `plat5 start` generates `auth-clients.json` (mode `0600`, giving each client the configured redirect URIs and `[client_id]` audience), mounts it read-only via `AUTH_CLIENTS_FILE`, and clears the flat env vars (which Plat5 Auth treats as mutually exclusive with `AUTH_CLIENTS_FILE`).

#### `infra.compose`
- Optional path to a project-owned Compose file (typically `./docker-compose.infra.yml`) for local infrastructure containers such as AuthZEN PDPs (`cerbos`, `topaz`) or local IdPs (`keycloak`).
- Runs under compose project `<project_id>-infra`, starts **before** `app.compose` (after core Plat5), and auto-joins any service referenced by URL hosts onto the `plat5` network.
- Unlike `app.compose`, `infra.compose` **stays running** when you pass `plat5 start -x app`. Pass `-x infra` to skip it explicitly.

#### `idp_config` and `operator_idp_config`
- Paths to portable YAML/JSON files matching `plat5/schema/idp_auth.json` (validated offline via `plat5 validate --idp-config idp.yml`, and automatically by `plat5 start` and `plat5 doctor`).
- Mounted read-only at `/config/idp.yml` into `gateway` (`idp_config`) or `operator` (`operator_idp_config`) with `IDP_CONFIG_FILE=/config/idp.yml`.
- Mutually exclusive with single-issuer `AUTH_*` env vars.
- When `modules.auth: false` and `idp_config:` is unset, `AUTH_ISSUER` and `AUTH_ALLOWED_AUDIENCES` (no `*` wildcard) must be set in `.env.local`.
- When `operator.auth: false` and `operator_idp_config:` is unset, `OPERATOR_AUTH_ISSUER` and `OPERATOR_AUTH_AUDIENCES` (no `*` wildcard) must be set in `.env.local`.

#### Standard runtime variables in `.env.local`
- **Customer authorizer:** `AUTHORIZER_URL`, `AUTHORIZER_TOKEN`, `AUTHORIZER_AUTH_SCHEME`, `AUTHORIZER_TIMEOUT`, `AUTHORIZER_CACHE_TTL`, `AUTHORIZER_NEGATIVE_CACHE_TTL`.
- **Operator authorizer:** `OPERATOR_AUTHORIZER_URL`, `OPERATOR_AUTHORIZER_TOKEN`, `OPERATOR_AUTHORIZER_AUTH_SCHEME`, `OPERATOR_AUTHORIZER_TIMEOUT`.
- **Per-plane upstream request signing (`X-Plat5-Signature` v2):**
  - Customer gateway (`plane=customer`): `UPSTREAM_SIGNING_KEY` and optional `UPSTREAM_SIGNING_KEY_ID`. Automatically derives `UPSTREAM_SIGNING_PUBLIC_KEYS` for core services (`identity`, `audit`) as well as `PLAT5_UPSTREAM_SIGNING_PUBLIC_KEY` and `UPSTREAM_SIGNING_PUBLIC_KEYS` for app/infra containers.
  - Operator gateway (`plane=operator`): `OPERATOR_UPSTREAM_SIGNING_KEY` and optional `OPERATOR_UPSTREAM_SIGNING_KEY_ID` (keep strictly distinct from `UPSTREAM_SIGNING_KEY`). Automatically derives `OPERATOR_SIGNING_PUBLIC_KEYS` for core services (`identity`, `audit`, `operator-audit`) as well as `PLAT5_OPERATOR_SIGNING_PUBLIC_KEY` and `OPERATOR_SIGNING_PUBLIC_KEYS` for app/infra containers.
  - Optional verification overrides: `UPSTREAM_SIGNING_PUBLIC_KEYS` / `OPERATOR_SIGNING_PUBLIC_KEYS` (multi-key rotation), `UPSTREAM_SIGNING_AUTHORITIES`, `REQUIRE_UPSTREAM_SIGNATURE`. Note that `REQUIRE_UPSTREAM_SIGNATURE=true` in `.env.local` applies to both planes (`identity`, `audit`, and `operator-audit`), so when `modules.operator: true` you must also set `OPERATOR_UPSTREAM_SIGNING_KEY` and include `operator-audit:5005` in `UPSTREAM_SIGNING_AUTHORITIES` (if overridden).
- **Gateway & identity:** `SECRET_BRAND` (default `plat5`), `AUDIT_MODE` (`sync` | `async` | `off`), `OPERATOR_AUDIT_MODE` (`sync` | `off`), `RATE_LIMIT_ENABLED`, `CORS_ALLOWED_ORIGINS`, `CORS_ALLOWED_HEADERS`, `LOG_LEVEL`.
- **Console OAuth client IDs:** `PLAT5_AUTH_CLIENT_ID`, `PLAT5_OPERATOR_CLIENT_ID`.

## Auto-networking

`plat5 start` joins compose services whose names appear as hostnames in `plat5.yml` (`services.*.url`), `operator.yml` (`services.*.url`, `services.*.internal_url`), `idp_config` / `operator_idp_config` (`issuers[].jwks_uri`, `issuers[].issuer`), `.env.local` (`AUTHORIZER_URL`, `OPERATOR_AUTHORIZER_URL`, `AUTH_JWKS_URI`, `OPERATOR_AUTH_JWKS_URI`), and `otel.endpoint` onto the `plat5` Docker network.

## App and infra environment variables

`plat5 start` injects the following variables into `app.compose` (`AppEnv`) and `infra.compose` (`InfraEnv`), while **stripping** private platform secrets (`UPSTREAM_SIGNING_KEY`, `OPERATOR_UPSTREAM_SIGNING_KEY`, `ADMIN_TOKEN`, `PLAT5_TOKEN`, `AUTH_KEY_ENCRYPTION_KEY`, `GRAFANA_CLOUD_OTLP_AUTH`) from both environments and additionally stripping `AUTHORIZER_TOKEN` and `OPERATOR_AUTHORIZER_TOKEN` from `app.compose` (`AppEnv`, while leaving them available to `infra.compose` PDPs) so application containers receive only public verification material:

| Env | Value |
|-----|-------|
| `PLAT5_GATEWAY_URL` | Customer gateway origin as the browser reaches it (`http://localhost:5400`) |
| `PLAT5_AUTH_URL` | Local Auth URL, or first issuer from `idp_config` / `AUTH_ISSUER` |
| `PLAT5_AUTH_CLIENT_ID` | `plat5` with local Auth, or `.env.local` `PLAT5_AUTH_CLIENT_ID` |
| `PLAT5_AUTH_AUDIENCE` | First audience from `idp_config` / `AUTH_ALLOWED_AUDIENCES` (empty with local Auth) |
| `PLAT5_AUTH_SUBJECT_CLAIM` | `sub` with local Auth, or first issuer's `subject_claim` |
| `PLAT5_OPERATOR_URL` | Operator gateway origin as the browser reaches it (`http://localhost:5410`) |
| `PLAT5_OPERATOR_AUTH_URL` | Local operator-auth URL, or first issuer from `operator_idp_config` / `OPERATOR_AUTH_ISSUER` |
| `PLAT5_OPERATOR_CLIENT_ID` | `operator-console` with local operator-auth, or `.env.local` `PLAT5_OPERATOR_CLIENT_ID` |
| `PLAT5_OPERATOR_AUDIENCE` | First audience from `operator_idp_config` / `OPERATOR_AUTH_AUDIENCES` |
| `PLAT5_UPSTREAM_SIGNING_PUBLIC_KEY` / `UPSTREAM_SIGNING_PUBLIC_KEYS` | Base64url Ed25519 public key (and optional `<kid>=<pub>`) derived from `.env.local` `UPSTREAM_SIGNING_KEY` |
| `PLAT5_OPERATOR_SIGNING_PUBLIC_KEY` / `OPERATOR_SIGNING_PUBLIC_KEYS` | Base64url Ed25519 public key (and optional `<kid>=<pub>`) derived from `.env.local` `OPERATOR_UPSTREAM_SIGNING_KEY` |
| `OTEL_EXPORTER_OTLP_ENDPOINT` | Local Alloy (`http://host.docker.internal:4318`) or configured `otel.endpoint` (empty if off) |
| `OTEL_EXPORTER_OTLP_HEADERS` | Comma-separated `k=v` headers from `otel.headers` (empty when routing through local Alloy or unset) |
