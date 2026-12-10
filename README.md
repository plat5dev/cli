# Plat5 CLI

Run Plat5 locally and manage deployment config. Everything runs in Docker; the CLI is a single binary with no other dependencies.

```bash
plat5 init my-app       # start a project from integrations, templates, or an example (wizard or flags)
cd my-app
plat5 start             # Plat5 and its modules; applies the config; runs your apps; prints links, logins, a key
```

`plat5 init` scaffolds a project you own from the built-in `organization → project` starter `plat5.yml`, optional **integrations** (`idp`, `authorizer`, `observability`, `ci`, `deploy`), and starter **templates** (`service`, `customer-console`, `operator-console`) — or copies a standalone runnable **example** with `--example <id>` ([`docs/concepts/composition.md`](docs/concepts/composition.md)). Run without flags for the interactive wizard, pass `--example tasks-saas -y` for the full B2B SaaS tasks demo, or pass `-y` alone for bare Plat5. With `--service go-fiber-service:api --customer-console solid-customer-console --operator-console solid-operator-console -y`:

```
my-app/
  plat5.yml               the deployment's config: kinds, roles (or authorizer), identity/audit, and service files
  services/               per-service route files for your own APIs
  plat5.local.yml         how plat5 start runs the stack on your machine
  api/                    your API service plugin (add more anytime with plat5 add)
  customer-console/       your customers' console (--customer-console none to omit)
  operator-console/       your operators' console (--operator-console none to omit)
  docker-compose.yml      runs your apps: includes each app folder's compose file
  docker-compose.infra.yml  project-owned local infra (Cerbos, Topaz, Keycloak), stays up with -x app
  operator.yml            portable operator gateway config (services, authorizer mode, policy_claims)
  .env.local              local secrets and runtime env vars (mode 0600, gitignored) + .env.example template
  README.md               what's here, and how to run it
```

Every generated service, console, policy, and workflow belongs to your project with no runtime lock-in. Official integrations, starter templates, and standalone examples live in [`plat5dev/registry`](https://github.com/plat5dev/registry) and [`plat5dev/templates`](https://github.com/plat5dev/templates) (`go-fiber-service`, `bun-effect-service`, `node-fastify-service`, `solid-customer-console`, `solid-operator-console`; examples: `tasks-saas`, `topaz-documents`, `user-first-topaz`, `enterprise-sso`). Entries can also be resolved from `owner/repo//subdir@ref`, git URLs, `.tar.gz` URLs, or local directories ([Plugins](#plugins)).

`plat5 init my-app -y` (with no selection flags) writes bare Plat5: a `plat5.yml` with the default `tenancy:` (`organization → project` hierarchy and starter roles `admin`, `member`, `developer`, `viewer`) and declarative `identity: true` / `audit: true` exposure, plus `plat5.local.yml` and a portable `operator.yml` (`services: {}`). Pass `--tenancy none` for a **user-first** `plat5.yml` with no `tenancy:` block (or copy `--example user-first-topaz`). Built-in `identity` and `audit` routes are expanded natively by `control-plane` (and validated or listed offline via `plat5/pkg/config`), so there are no generated `services/identity.yml` or `services/audit.yml` files to maintain. Edit `plat5.yml` anytime to reshape your hierarchy, add integrations or starter templates with `plat5 add`, or add your own service file in `services/`, list it under `services` in `plat5.yml`, and include it in `docker-compose.yml`. A service file's routes sit in a kind's scope relative to its node (`/orgs/{organization}/…`), in the `user` scope for the caller's own data or AuthZEN-gated shared resources (receiving `X-Plat5-User-Id`), or in `public` ([plat5 `plat5.yml` reference](https://github.com/plat5dev/plat5/blob/master/docs/reference/config/plat5-yml.md)).

New to Plat5? Start with [plat5 quickstart](https://github.com/plat5dev/plat5/blob/master/docs/quickstart.md). For self-hosted production deployments, use Compose directly rather than this CLI: [plat5 deploy](https://github.com/plat5dev/plat5/blob/master/docs/guides/deploy.md).

## Install

```bash
brew install plat5dev/tap/plat5
# or
curl -fsSL https://plat5.com/install.sh | sh
```

macOS and Linux, amd64 and arm64 (use WSL2 on Windows). The install script verifies the release checksum and installs to `/usr/local/bin` (or `~/.local/bin`); set `PLAT5_CLI_VERSION=v0.21.0` to pin a release and `PLAT5_INSTALL_DIR` to pick the directory. Tarballs are also available on [GitHub Releases](https://github.com/plat5dev/cli/releases). `plat5 --version` prints `plat5 0.21.0` (no leading `v`); `plat5 version` adds the image versions pinned by the project.

From source: `go install github.com/plat5dev/cli/cmd/plat5@latest`.

## What `plat5 start` runs

Starts one Compose project, `plat5-<project_id>`, with a shared Postgres instance (one database per plane), followed by your app's Compose file as its own project, `<project_id>` ([State](#state)).

| Module | What | Port | Login |
|--------|------|------|-------|
| core (always) | Gateway | 5400 | |
| | Control plane (admin API) | 5402 | admin token `dev-admin-token` |
| `auth` | Plat5 Auth, the customer IdP, in dev mode | 5401 | `dev@example.com` / `password` |
| `observability` | Grafana (grafana/otel-lgtm: Loki, Tempo, Prometheus) | 5403 | none |
| | OTLP (Alloy, which also reads every container's logs) | 4318 HTTP, 4317 gRPC | |
| `operator` | Operator gateway ([operator](https://github.com/plat5dev/operator)) on `operator.yml`, and operator-audit, the operator audit log | 5410 | a dev token from its IdP |
| | Operator IdP: a second Plat5 Auth, in dev mode, never the customer IdP | 5411 | `operator@example.com` / `password` |
| | Operator console (`operator.console`, in your app's compose file) | 5412 | `operator@example.com` / `password` |
| your app (`app.compose`) | whatever its compose file runs | its own | |

`auth`, `observability`, and `operator` are enabled unless `plat5.local.yml` turns them off. Pass `plat5 start -x observability` to skip a module for one run, or `-x app` to run the platform stack without your app so you can run your app directly on your machine.

The operator module mirrors operator's dev compose (`compose/docker-compose.yml`): it runs the operator gateway on Plat5's network with `IDENTITY_URL` pointing at identity, mounts your project's `operator.yml` as `CONFIG_FILE`, runs `operator-audit` in its own database on the shared Postgres, and starts the operator IdP at the project's auth pin. The operator console is project-owned (`docker-compose.yml` includes its compose file) and only starts with the operator module — disabling the module or passing `-x operator` leaves the folder intact without running it. `start` restarts the operator gateway whenever `operator.yml` changes.

A busy port fails with an error naming the port rather than silently shifting it; stop whatever holds it or pin another under `ports:`. When another Plat5 project holds the port, the error names that project and how to stop it. Running `plat5 start` again updates the stack in place.

`start` prints each step and pulled image one per line. Docker Compose output goes to `start.log` in the stack directory; on failure, `start` prints the trailing lines and log path. Pass `-v` / `--verbose` to stream full output instead.

Once the control plane is ready, `start` applies `plat5.yml` non-interactively using the same validation and plan rules as `plat5 apply`. A blocked plan (such as removing a kind or changing its parent while nodes exist) is printed and refused, and any gateway replica that refuses the new revision fails `start`. A role may grant any permission, and a route permission granted by no role is valid (only a `"*"` role holds it).

Next, `start` seeds a usable dev caller through the gateway's identity routes, just like any client: it creates the dev user (`dev@example.com`, authenticated with a dev token from local Auth via `GET /user`), sets their display name to "Dev Person" via `PATCH /user` if unset (local Auth tokens carry no name; an existing name is kept), ensures a `Dev` node exists for each root kind (`GET /user/nodes?kind=organization` or `POST /orgs`, yielding `/orgs/dev`), and mints one personal key (`POST /user/keys`) that acts as them in every tree. Tokens and keys are both sent as `Authorization: Bearer` and reused while valid. Configs without those routes emit a warning. Finally, `start` prints all links, logins, and keys (`plat5 status` prints them again).

```
my-app is running.

  Web app           http://localhost:3001  dev@example.com / password
  Operator console  http://localhost:5412  operator@example.com / password

Plat5
  Gateway           http://localhost:5400
  Auth              http://localhost:5401  sign-up codes: plat5 logs auth | grep code
  Control plane     http://localhost:5402  admin token dev-admin-token
  Operator gateway  http://localhost:5410  config: operator.yml
  Operator IdP      http://localhost:5411
  Grafana           http://localhost:5403  Plat5 folder: Service Health, Auth, Debug

Dev person  dev@example.com
  Personal key      plat5-uk-1-…           acts as them in every tree

Open http://localhost:3001 and sign in as dev@example.com / password.
```

Consoles appear first with their logins; disabled modules and skipped apps omit their rows. `start` ends by pointing at the customer console; `status` lists container health instead.

The operator gateway routes by service name (`/services/{service}/{path…}`) and takes node IDs rather than slugs (operator [`docs/reference/config.md`](https://github.com/plat5dev/operator/blob/master/docs/reference/config.md)). Every call through it is recorded in the operator audit log (`GET /services/operator-audit/operator-audit-events?node_id=…`).

Local Auth runs in dev mode: `POST /dev/token` mints a token for any email, and sign-up codes appear in `plat5 logs auth | grep code`. The sign-in page identifies the local stack and displays the dev login. The operator IdP runs the same way at `:5411` with its own colors and users.

## Commands

| Command | |
|---------|--|
| `plat5 init [dir] [flags]` | Create a Plat5 project. Without selection flags, launches the interactive wizard; `-y` uses the built-in `organization → project` starting config. Flags: `--example` (`tasks-saas`, `topaz-documents`, `enterprise-sso`), `--service <ref>[:alias]` (repeatable), `--idp`, `--authorizer`, `--operator`, `--operator-idp`, `--operator-authorizer`, `--customer-console`, `--operator-console`, `--observability`, `--ci`, `--deploy`, `--set`, `--set-env`, `--set-file`, `--verify` / `--no-verify`, `--dry-run`. Pass `none` to disable any optional layer. `--project-id <id>` sets the project id ([State](#state)); `--sources <dir>` resolves sibling checkouts ([contributors](#contributors-run-checkouts)) |
| `plat5 add <plugin>[:alias] [flags]` | Add or switch a service, IdP, authorizer, console, observability, CI, or deploy plugin in an existing project (`--slot`, `--as <name>` or inline `:alias` for services, `--set`, `--set-env`, `--set-file`, `--verify` / `--no-verify`, `--dry-run`, `-y`) |
| `plat5 registry <list\|add\|remove\|update\|search\|validate>` | Manage plugin registries and validate a local registry directory |
| `plat5 start [-x target,…] [-v]` | Run the stack, project infra, and your apps; apply `plat5.yml`; seed the dev user; print the summary |
| `plat5 status` | The summary again, and container health |
| `plat5 stop` | Stop everything. Data (volumes) is kept |
| `plat5 reset [-y]` | Stop everything and delete the project's volumes: Plat5's and the operator's databases, your apps' volumes, Grafana's data. The next `start` seeds a fresh dev user. Asks first unless `-y` |
| `plat5 logs [service…]` | Container logs. Follows on a terminal; piped, prints and exits. `--app` for your apps, `--infra` for project infra; `-f` / `-f=false` to choose |
| `plat5 doctor` | Check Docker, `plat5.local.yml`, `plat5.yml`, `operator.yml`, `.env.local` hygiene, and ports (naming the Plat5 project that holds a busy one) |
| `plat5 validate [-f file …] [plat5.yml]` | Check a deployment's config against the schema and semantic rules offline (`--auth-config <file>` validates `AUTH_CONFIG_FILE`; `--idp-config <file>` validates `IDP_CONFIG_FILE`) |
| `plat5 routes list [-f file …] [plat5.yml] [--live]` | Every service's expanded routes, built-in `identity` and `audit` included: method, public path, scope, upstream, permissions. Runs **offline by default** via `plat5/pkg/config`; pass `--live` to dry-run against a running control plane |
| `plat5 plan [-f file …] [plat5.yml] [-out plan.json] [--detailed-exitcode]` | Dry run against the control plane. `-out` saves a typed `plat5-plan/v1` plan file (refused if blocked); `--detailed-exitcode` exits `0` (no changes), `2` (changes), or `1` (error) |
| `plat5 apply [-f file …] [plat5.yml \| plan.json] [--auto-approve] [--reason <text>] [--ref <ref>]` | Plan, confirm, and apply, or apply a saved `plat5-plan/v1` plan file (detected by content, applied with no prompt against its saved revision precondition). Attaches optional `X-Plat5-Change-Reason` / `X-Plat5-Change-Ref` (`--ref` auto-filled from `GITHUB_SHA`/`CI_COMMIT_SHA`), waits up to 10s for gateway and identity replicas, and exits 1 if any refused |
| `plat5 login [--issuer <name>] [--device-code] [--no-browser]` | Sign in to an OIDC-enabled control plane (RFC 8252 PKCE or RFC 8628 Device Flow) and cache tokens in `$XDG_STATE_HOME/plat5/credentials.json` (`0600`) |
| `plat5 logout [--all]` | Remove cached control-plane login credentials |
| `plat5 whoami` | Show the verified control-plane identity and `read` / `apply` access level (`GET /auth/whoami`) |
| `plat5 config pull [--revision n] [dir]` | Write an applied revision as `plat5.yml` and `services/<service>.yml` |
| `plat5 version` / `--version` | The CLI version, and the image versions `plat5.local.yml` pins |

`validate` and `routes list` (without `--live`) run offline using `plat5/pkg/config`. `plan`, `apply`, `routes list --live`, `config pull`, `login`, `logout`, and `whoami` talk to the control plane (`--control-plane-url` / `PLAT5_CONTROL_PLANE_URL`, else `plat5.local.yml`, else `http://localhost:5402`). Mutating `plat5 apply` is CWD-explicit (never walks up to a parent `plat5.yml`).

Control-plane credentials resolve in order (remote non-loopback control planes fail closed if none is present):
1. `--token` / `PLAT5_TOKEN`
2. `--token-file` / `PLAT5_TOKEN_FILE` (e.g., Kubernetes projected ServiceAccount JWT)
3. `--token-cmd` / `PLAT5_TOKEN_CMD` (external credential helper printing a token to stdout)
4. Cached `plat5 login` OIDC session for the target URL (auto-refreshed via `refresh_token`)
5. Native CI OIDC: GitHub Actions (`ACTIONS_ID_TOKEN_REQUEST_URL` + `ACTIONS_ID_TOKEN_REQUEST_TOKEN`, audience from `--oidc-audience` / `PLAT5_OIDC_AUDIENCE` / control-plane URL) or GitLab CI (`PLAT5_OIDC_TOKEN`)
6. Loopback URLs only: local `plat5.local.yml` `admin_token` / `dev-admin-token`

Pass `-f` / `--file` multiple times to layer environment overlays over a base `plat5.yml` (cannot be combined with a positional file argument):

```bash
plat5 validate    -f plat5.yml -f plat5.prod.yml
plat5 routes list -f plat5.yml -f plat5.prod.yml
plat5 plan        -f plat5.yml -f plat5.prod.yml -out plan.json
plat5 apply       plan.json
```

Overlays merge left-to-right with RFC 7396 merge-patch semantics: maps merge recursively, scalars and lists (such as `reserved_slugs`) replace, and `null` deletes a key. An overlay's `services:` may be a mapping (e.g. `services: { api: { url: http://api.prod.internal:3000 } }`) or a list of service files resolved relative to the overlay file. Validation and control-plane errors name the exact file that set the failing field.

## Local config (`plat5.local.yml` & `.env.local`)

`plat5.local.yml` holds local orchestration only (project ID, `cli:` version floor, ports, modules, versions/checkouts, compose files, and `idp_config` paths) and is never read in production. Runtime service settings and secrets (`SECRET_BRAND`, `AUTHORIZER_*`, `OPERATOR_AUTHORIZER_*`, `AUDIT_MODE`, `RATE_LIMIT_ENABLED`, `UPSTREAM_SIGNING_KEY`, `OPERATOR_UPSTREAM_SIGNING_KEY`, `CORS_*`) live in `.env.local` (mode `0600`, gitignored) using the same container environment variable names as production. All published stack ports bind `${PLAT5_BIND_HOST:-127.0.0.1}` (loopback by default).

- Full `plat5.local.yml`, `.env.local`, multi-client `auth.clients` (`AUTH_CLIENTS_FILE`), per-plane signing keys, and `AppEnv` reference: **[`docs/reference/local-config.md`](docs/reference/local-config.md)**.

### Your app and its url

A service file's `url` is the address the gateway reaches both locally and in production, so `plat5 start` and `plat5 apply` use the same config. Use your app's Compose service name, e.g. `url: http://api:3000`.

When `plat5 start` runs `app.compose` or `infra.compose`, it attaches each referenced service to the Plat5 network via a generated override (`app-override.yml` / `infra-override.yml` in the stack dir), so the gateway resolves it by name on every OS. With `plat5 start -x app`, `infra.compose` stays up while app containers are skipped; `start` maps the service name to your host on the gateway (`extra_hosts: api:host-gateway`), so on Linux your local app must listen beyond loopback on that port.

**Reserved compose service names:** Project services in `app.compose` and `infra.compose` cannot share a name with any embedded Plat5 stack service (`gateway`, `control-plane`, `identity`, `audit`, `postgres`, `valkey`, `db-init`, `auth`, `operator`, `operator-audit`, `operator-audit-migrate`, `operator-auth`, `lgtm`, `alloy`).

`plat5 start` runs project apps and consoles with `docker compose -p <project_id> up -d --build --wait` and injects standard `PLAT5_*` / `OTEL_*` variables (while stripping private platform secrets such as `UPSTREAM_SIGNING_KEY`, `OPERATOR_UPSTREAM_SIGNING_KEY`, `ADMIN_TOKEN`, `PLAT5_TOKEN`, and `AUTH_KEY_ENCRYPTION_KEY`) — see [`docs/reference/local-config.md`](docs/reference/local-config.md#app-and-infra-environment-variables).

## Plugins

Every integration (`idp`, `authorizer`, `observability`, `ci`, `deploy`) and starter template (`service`, `customer-console`, `operator-console`) is a declarative **plugin** directory with a `plat5.plugin.yml` manifest at its root; standalone **examples** (`type: example` in `registry.yml`) are plain runnable Plat5 project directories. First-party entries in [`plat5dev/registry`](https://github.com/plat5dev/registry) and [`plat5dev/templates`](https://github.com/plat5dev/templates) use the exact same format as community registries.

- Project composition, slots, and pipeline: [`docs/concepts/composition.md`](docs/concepts/composition.md)
- Plugin manifest reference (`plat5.plugin.yml`): [`docs/reference/plugin.md`](docs/reference/plugin.md)
- Registry format (`registry.yml`): [`docs/reference/registry.md`](docs/reference/registry.md)
- Local config reference (`plat5.local.yml`): [`docs/reference/local-config.md`](docs/reference/local-config.md)

## Contributors: run checkouts

`source:` builds a module's images from a local checkout instead of pulling published images, using the same embedded stack and production build targets. Keys match `versions:`; a sourced module needs no version pin.

`plat5 init --sources <dir>` resolves `plat5`, `auth`, `operator`, `registry`, and `templates` from sibling checkouts under `<dir>`, writing `source:` entries for present runtime repos and resolving plugins directly from local checkouts.

```bash
plat5 init scratch --sources .. --project-id scratch-cli --example tasks-saas -y
cd scratch && plat5 start     # builds, then runs; the first Rust build takes a while
```

A CLI built from this checkout with no version flag runs as a dev build ([`docs/reference/local-config.md`](docs/reference/local-config.md)) and accepts any project, so `go build -o plat5 ./cmd/plat5` is all `--sources` needs.

The embedded Compose files (`internal/bundle/stack`) track `plat5` HEAD, so a `plat5` checkout at HEAD runs as it will ship. For hot-reloading a single service, use that repo's own dev Compose stack.

Config validation and built-in route expansion import `github.com/plat5dev/plat5/pkg/config` directly with no duplicated schemas or validators. Embedded stack Compose files are tested against sibling checkouts when present:
- `internal/bundle/stack/{core,operator,operator-auth}.yml` ↔ `plat5/compose/` & `operator/compose/`

## State

State lives in `$XDG_STATE_HOME/plat5/projects/<project_id>/` (default `~/.local/state/plat5/…`, including on macOS): `state.json` (owning directory, last start state, and dev keys; mode `0600`) and `stack/` (Compose files, generated overrides, and sign-in themes including the operator IdP's).

Each `project_id` maps to one folder: it names both Compose projects (`plat5-<project_id>` for the stack and `<project_id>` for your app), their volumes, images, and this state directory. By default, `project_id` is the normalized directory name Docker Compose uses, so plain `docker compose` sees your app's containers (pass `-p <project_id>` when using a custom ID). `state.json` records the owning folder (absolute, symlinks resolved) on the first `plat5 start`; subsequent `start`, `stop`, `reset`, `status`, `logs`, and `init` commands from any other folder with the same ID are refused with both paths named, and `doctor` reports it as a failed check. An unowned state directory is claimed by the next `start`. To run both side by side, give one its own ID with `plat5 init --project-id b-work` or in `plat5.local.yml`:

```yaml
project_id: b-work
```
