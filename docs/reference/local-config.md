# Local config (`plat5.local.yml`, `.env.local`, and `idp.yml`)

Reference for `plat5.local.yml` and `.env.local` in `plat5 start`.

`plat5.local.yml` is strictly **laptop orchestration** (project ID, ports, modules, versions/source checkouts, local compose files, and trust file paths). Portable deployment config lives in `plat5.yml` and `operator.yml`; runtime service settings and secrets (`SECRET_BRAND`, `AUTHORIZER_*`, `OPERATOR_AUTHORIZER_*`, `AUDIT_MODE`, `RATE_LIMIT_ENABLED`, `UPSTREAM_SIGNING_KEY`, `CORS_*`, `PLAT5_AUTH_CLIENT_ID`) use standard container environment variables in `.env.local`, and external OIDC/JWT issuers use portable `IDP_CONFIG_FILE` YAML files (`idp.yml`).

The minimum CLI schema version is tracked in [`internal/config/cliversion.go`](../../internal/config/cliversion.go).

## `.env.local` secret and runtime env loading

1. When `plat5 start` (or `plat5 doctor`) loads `plat5.local.yml`, it reads `.env.local` in the same directory if present (or the path in `env_file:` if overridden).
2. String values in `plat5.local.yml` support `${VAR}` and `${VAR:-default}` expansion sourced from process env first, then `.env.local`. Unresolved `${VAR}` without a default is a startup error naming the key and variable.
3. `.env.local` variables flow directly into the stack, infra, and app compose environments (process environment variables win over `.env.local` on conflict).
4. `plat5 init` / `plat5 add` always create `.env.local` with permissions `0600` and ensure `.env.local` is listed in `.gitignore`.
5. `plat5 doctor` warns if `.env.local` exists and is not ignored by git (when inside a git repo).

## `plat5.local.yml` fields

```yaml
project_id: my-app
cli: ">=0.20.0"
env_file: .env.local              # optional; default .env.local if present

versions:                         # or source: { plat5: ../plat5, ... }
  plat5: v0.21.0
  auth: v0.5.0
  operator: v0.11.0

modules:
  auth: true                      # false when using idp_config: or AUTH_* in .env.local
  operator: true

infra:                            # project-owned infra (authorizers, local IdPs)
  compose: ./docker-compose.infra.yml   # stays running on `plat5 start -x app`

app:
  compose: ./docker-compose.yml
  web: http://localhost:3001

compose_overrides:                # optional extra compose files merged onto the core stack
  - ./docker-compose.override.yml

idp_config: ./idp/idp.yml         # portable IDP_CONFIG_FILE for gateway (when modules.auth: false)
operator_idp_config: ./operator-idp/idp.yml  # portable IDP_CONFIG_FILE for operator (turns off local operator-auth)

operator:
  config: ./operator.yml
  auth: true                      # set false when using operator_idp_config or OPERATOR_AUTH_* in .env.local
  console:
    compose: ./operator-console/docker-compose.yml
    web: http://localhost:5412
  origins: []

observability:                    # controls local observability containers
  mode: local                     # local (lgtm + alloy, default) | alloy-only | off

otel:
  endpoint: https://otlp-gateway-prod-us-east-0.grafana.net/otlp
  headers:                        # passed as OTEL_EXPORTER_OTLP_HEADERS (comma-separated k=v)
    Authorization: "Basic ${GRAFANA_CLOUD_OTLP_AUTH}"
```

### Field rules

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
- **Customer authorizer:** `AUTHORIZER_URL`, `AUTHORIZER_TOKEN`, `AUTHORIZER_TIMEOUT`, `AUTHORIZER_CACHE_TTL`, `AUTHORIZER_NEGATIVE_CACHE_TTL`.
- **Operator authorizer:** `OPERATOR_AUTHORIZER_URL`, `OPERATOR_AUTHORIZER_TOKEN`, `OPERATOR_AUTHORIZER_TIMEOUT`.
- **Gateway & identity:** `SECRET_BRAND` (default `plat5`), `AUDIT_MODE` (`sync` | `async` | `off`), `OPERATOR_AUDIT_MODE` (`sync` | `off`), `RATE_LIMIT_ENABLED`, `CORS_ALLOWED_ORIGINS`, `CORS_ALLOWED_HEADERS`, `UPSTREAM_SIGNING_KEY` (automatically derives `PLAT5_UPSTREAM_SIGNING_PUBLIC_KEY` for app containers).
- **Console OAuth client IDs:** `PLAT5_AUTH_CLIENT_ID`, `PLAT5_OPERATOR_CLIENT_ID`.

## Auto-networking

`plat5 start` joins compose services whose names appear as hostnames in `plat5.yml` (`services.*.url`), `operator.yml` (`services.*.url`, `services.*.internal_url`), `idp_config` / `operator_idp_config` (`issuers[].jwks_uri`, `issuers[].issuer`), `.env.local` (`AUTHORIZER_URL`, `OPERATOR_AUTHORIZER_URL`, `AUTH_JWKS_URI`, `OPERATOR_AUTH_JWKS_URI`), and `otel.endpoint` onto the `plat5` Docker network.

## External IdP & OTLP `AppEnv` variables

| Env | Value |
|-----|-------|
| `PLAT5_AUTH_URL` | Local Auth URL, or first issuer from `idp_config` / `AUTH_ISSUER` |
| `PLAT5_AUTH_CLIENT_ID` | `plat5` with local Auth, or `.env.local` `PLAT5_AUTH_CLIENT_ID` |
| `PLAT5_AUTH_AUDIENCE` | First audience from `idp_config` / `AUTH_ALLOWED_AUDIENCES` (empty with local Auth) |
| `PLAT5_AUTH_SUBJECT_CLAIM` | `sub` with local Auth, or first issuer's `subject_claim` |
| `PLAT5_OPERATOR_AUTH_URL` | Local operator-auth URL, or first issuer from `operator_idp_config` / `OPERATOR_AUTH_ISSUER` |
| `PLAT5_OPERATOR_CLIENT_ID` | `operator-console` with local operator-auth, or `.env.local` `PLAT5_OPERATOR_CLIENT_ID` |
| `PLAT5_OPERATOR_AUDIENCE` | First audience from `operator_idp_config` / `OPERATOR_AUTH_AUDIENCES` |
| `PLAT5_UPSTREAM_SIGNING_PUBLIC_KEY` | Ed25519 public key derived from `.env.local` `UPSTREAM_SIGNING_KEY` when set |
| `OTEL_EXPORTER_OTLP_HEADERS` | Comma-separated `k=v` headers from `otel.headers` (empty if unset) |
