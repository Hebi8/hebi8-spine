# hebi8/spine (`hebi8-spine` · `h8s`)

Universal memory and identity structure layer (`github.com/Hebi8/hebi8-spine`, default branch `main`, Apache-2.0).

Read [docs/design/README.md](docs/design/README.md) before changing data structures, SQLite schema, compilation rules, or CLI/MCP interfaces.

## Design Map

- [docs/design/README.md](docs/design/README.md): Design goals (`G1`–`G5`), structural derivation, profile presets (`craft` / `companion` / `autonomous` / `custom`), and `local` vs `hub-edge` topology.
- [docs/design/01-content-structure.md](docs/design/01-content-structure.md): Kernel invariants, provenance anchor syntax, six content blocks, XDG paths, and full SQLite v1 DDL.
- [docs/design/02-lifecycle-and-llm.md](docs/design/02-lifecycle-and-llm.md): `source.Reader`, envelope stripping pipeline, arithmetic `Surprise(E)`, monotonic timestamp guards, wake safeguards, and thin `llm.Generator` layer.
- [docs/design/03-opening-and-interfaces.md](docs/design/03-opening-and-interfaces.md): Deterministic `h8s open` protocol, rendered opening samples, CLI commands, and 3-tool MCP contract.
- `.local/` (gitignored, optional): Local environment rollout notes and migration checklists, when present on the developer's machine.

## Engineering & Privacy Rules

- **Pure Go, zero CGO**: All targets must compile cleanly with `CGO_ENABLED=0` across Linux and macOS.
- **Hot-path zero network & zero LLM**: `h8s open`, `h8s hook`, and `h8s recall` read exclusively from the local read-only `snapshot.db` + `outbox.jsonl` (plus optional bounded local socket tail) and must never block on remote calls.
- **Neutrality**: Never hardcode personal character names, fixed model vendors, or user-specific prompt regexes into core engine code; keep them in profile templates or `config.json`.
- **Public repo hygiene (Apache-2.0)**: Never commit real usernames, personal paths, private hostnames, Tailscale CGNAT IPs (`100.64.0.0/10`), `*.ts.net` domains, emails, or secrets into tracked files. Keep environment-specific rollout files strictly inside `.local/` (covered by `.gitignore`).
- **Code discipline**: Follow Conventional Commits. Do not add speculative fallback branches or defensive wrappers for impossible internal states.
