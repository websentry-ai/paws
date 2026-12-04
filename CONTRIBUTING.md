# Contributing to paws

Issues and pull requests are welcome. Before you open a pull request:

- Run `go test ./...`.
- If you changed `web/src`, rebuild and commit `web/dist`:
  `npm ci --prefix web --ignore-scripts && npm run build --prefix web`. CI fails when the two differ.
- A change to a skill in `catalog-skills/` reaches users as an update once it merges, so keep it to that skill's
  folder (see [catalog-skills/README.md](catalog-skills/README.md)).

Report security problems privately, as [SECURITY.md](SECURITY.md) says, not in an issue.

## Develop

```bash
go test ./...
go run ./cmd/paws validate <dir>                 # a catalog on disk: bindings and packs
go run ./cmd/paws pin <dir>                      # pin upstream skill hashes
python3 .github/release/smoke.py                 # build every archive, test the npm install
```

Releases run manually through the **CI and release** workflow on `main`.
The workflow requires a newer version in `npm/package.json`, runs checks,
then releases binaries and publishes to npm. Pushes and pull requests run
checks only. See [Release paws](docs/releases.md) for the release steps,
npm publishing setup, and installation checks.

## Layout

```
cmd/paws          CLI entrypoint
internal/harness  the interface each agent adapter implements
internal/hook     Claude Code adapter (hook I/O, settings entries)
internal/codex    Codex CLI adapter (hooks.json, per-session ledger)
internal/rule     rule format: parse, match, when-conditions (pure)
internal/gate     decision engine: load, resolve, transcript scan, audit log
internal/outcome  grades what the agent did after a block (expect checks)
internal/history  counts past sessions' tool calls for `unbound-paws scan`
internal/catalog  catalog bindings, pack manifests and trigger cases
internal/pack     unbound-paws add/remove: bindings, skill install, state
internal/cli      the commands
skills/paws       the skill `unbound-paws skill` installs
catalog-skills    the catalog skills this repo maintains (not built into the CLI)
web               the unbound-paws ui React app; web/dist is the committed build
npm               the unbound-paws npm wrapper
docs              install, trust, rules, catalog, telemetry and release references
examples          sample .paws rules
```
