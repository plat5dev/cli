# Plat5 CLI docs

`docs/` is authoritative for the CLI's composable project scaffolding, registries, and local stack contract: concepts define the rules, reference defines exact shapes. Command reference: [`../README.md`](../README.md).

## Concepts

| Doc | What it decides |
|-----|-----------------|
| [composition](concepts/composition.md) | `type` vs. `slot` vs. Plat5 `kinds`, DDD service slices, managed core vs. project infra/apps, Day-2 switch-backs, secret hygiene |

## Reference

| Doc | Contents |
|-----|----------|
| [local-config](reference/local-config.md) | `plat5.local.yml` schema, `.env.local` (`0600`), `auth.clients` (`AUTH_CLIENTS_FILE`), `PLAT5_BIND_HOST`, per-plane signing keys, `AppEnv` |
| [plugin](reference/plugin.md) | `plat5.plugin.yml`: plugin types, prompts (`--set`/`--set-env`/`--set-file`), `verify` probes, `[[ ]]` rendering, fragments |
| [registry](reference/registry.md) | `registry.yml`: version matching, reference syntax, caching, private repos, `plat5 registry` commands |

Related Plat5 docs: [quickstart](https://github.com/plat5dev/plat5/blob/master/docs/quickstart.md) · [`plat5.yml` reference](https://github.com/plat5dev/plat5/blob/master/docs/reference/config/plat5-yml.md) · [standards](https://github.com/plat5dev/plat5/blob/master/docs/reference/standards.md).
