# AGENTS.md — plat5 CLI

Guidance for agents and contributors working in `cli`.

## What this repo is

The `plat5` CLI manages local Plat5 stacks (`start`, `stop`, `status`, `logs`, `reset`, `doctor`), interactive and non-interactive project scaffolding (`init`, `add`, `registry`), and declarative config lifecycle against a Plat5 control plane (`validate`, `plan`, `apply`, `routes`, `config`, `auth`).

## Architectural rules

1. **Reuse `github.com/plat5dev/plat5/pkg/config/...` for platform schemas and DTOs.** Do not duplicate control-plane plan/revision/apply DTOs or `plat5.yml` validation logic locally.
2. **Never trust remote plugin/registry inputs.** Validate paths, git refs, hostnames, symlink targets, tar entries/permissions, and HTTP redirects (`http.ErrUseLastResponse`) at every boundary.
3. **Never write secrets into compose overrides or logs.** Pass secrets via environment interpolation from `0600` `.env.local` or `0600` XDG state files (`0700` state dirs). Never expose `UPSTREAM_SIGNING_KEY` or `ADMIN_TOKEN` to application containers (`stack.AppEnv()`).
4. **Loopback-only by default.** Local dev ports bind `${PLAT5_BIND_HOST:-127.0.0.1}:`. Local `admin_token` / `"dev-admin-token"` fallback is restricted strictly to loopback control-plane URLs; remote URLs fail closed without valid credentials.
5. **Atomic state & deterministic tests.** Write `state.json`, `credentials.json`, and generated config files via `internal/fsutil.WriteFileAtomic`. Keep commands free of package-global mutable Cobra flag state (`new*Cmd()` constructors) and propagate root `context.Context`.

## Local verification

```bash
go vet ./...
go test -race -count=1 ./...
```

When `../registry` and `../templates` sibling checkouts are present, blueprint and registry integration tests automatically run against them. In CI (`CI=true`), missing sibling checkouts fail fast instead of skipping.
