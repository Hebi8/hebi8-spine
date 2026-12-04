# hebi8/spine (`hebi8-spine` · `h8s`)

Universal subject and continuity structure layer (`github.com/Hebi8/hebi8-spine`, default branch `main`, Apache-2.0).

Read [docs/design/README.md](docs/design/README.md) before changing data structures, SQLite schema, compilation rules, or CLI/MCP interfaces.

## Design Map

- [docs/design/README.md](docs/design/README.md): Cross-shell subject vs resident agent positioning, design goals (`G1`–`G5`), structural derivation, profile presets (`companion` / `craft` / `custom`), and `local` vs `hub-edge` topology.
- [docs/design/01-content-structure.md](docs/design/01-content-structure.md): Eight kernel invariants, provenance anchor syntax (`h8c://...@g<gen>#id<msg_id>`, `legacy://...#L<line>`), six content blocks, XDG paths, and full SQLite v1 DDL (`spine.db`, 14 standard tables, zero FTS5).
- [docs/design/02-lifecycle-and-llm.md](docs/design/02-lifecycle-and-llm.md): `source.Reader` + `episodes` per-session watermarks, all-turn envelope stripping, per-note human authority hard lock, dual-channel extraction gate & `Friction(E)`, two-stage `h8s compile` with collision-driven `iterate_subject` (zero idle wake), monotonic `decided_at` guards, and thin 2-driver `llm.Generator`.
- [docs/design/03-opening-and-interfaces.md](docs/design/03-opening-and-interfaces.md): Subject-first deterministic `h8s open` protocol, `work` / `life` domain isolation, non-negotiable redline budget, rendered opening samples, CLI commands (`stdio-sync` + `outbox` reconciliation), and 2-tool MCP contract (`h8s_recall`, `h8s_record`).
- `.local/` (gitignored, optional): Local environment rollout notes and migration checklists, when present on the developer's machine.

## Engineering & Privacy Rules

- **Pure Go, zero CGO**: All targets must compile cleanly with `CGO_ENABLED=0` across Linux and macOS.
- **Hot-path zero network & zero LLM**: `h8s open`, `h8s hook`, and `h8s recall` read exclusively from the local read-only `snapshot.db` (`mode=ro&immutable=1`) + local `outbox.jsonl` (plus `< 10ms` local cache) and must never block on remote calls.
- **Single-writer discipline**: `spine.db` is mutated exclusively by serialized `h8s compile` under an exclusive file lock; all runtimes and embedded packages read `snapshot.db` and append idempotent operations to `outbox.jsonl`.
- **Neutrality**: Never hardcode personal character names, fixed model vendors, or user-specific prompt regexes into core engine code; keep them in profile templates or `config.json`.
- **Public repo hygiene (Apache-2.0)**: Never commit real usernames, personal paths, private hostnames, Tailscale CGNAT IPs (`100.64.0.0/10`), `*.ts.net` domains, emails, or secrets into tracked files. Keep environment-specific rollout files strictly inside `.local/` (covered by `.gitignore`).
- **Code discipline**: Follow Conventional Commits. Do not add speculative fallback branches or defensive wrappers for impossible internal states.
