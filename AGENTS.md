# hebi8/spine (`hebi8-spine` · `h8s`)

Universal subject and continuity structure layer (`github.com/Hebi8/hebi8-spine`, default branch `master`, Apache-2.0).

Read [docs/design/README.md](docs/design/README.md) before changing data structures, SQLite schema, compilation rules, or CLI/MCP interfaces.

## Design Map (Spec v2 Final)

- [docs/design/README.md](docs/design/README.md): Cross-shell subject vs resident agent positioning, design goals (`G1`–`G5`), structural derivation, profile presets (`companion` / `craft` / `custom`), and `local` vs `hub-edge` topology.
- [docs/design/01-content-structure.md](docs/design/01-content-structure.md): Eight kernel invariants, provenance anchor syntax (`h8c://<node>/<session_key>[@r<rev>]#id<msg_id>`, `cli://<node>@t<unix_ms>`, `legacy://...#L<line>`), six content blocks, Go single-writer quota table, XDG paths, and full SQLite `schema_version = 1` DDL (`spine.db`, 14 standard tables: 10 snapshot contract + 4 compiler-internal, zero FTS5, 7 constitutional triggers).
- [docs/design/02-lifecycle-and-llm.md](docs/design/02-lifecycle-and-llm.md): `source.Reader` (pure `h8c` `control.sock` including `/v1/sessions/purged` tombstones, zero direct `sessions.db` access) + seq-based `episodes` watermarks (`after=last_msg_id` with `seq` fallback), all-turn envelope stripping, per-note human authority hard lock & deferred MCP back-binding, dual-channel extraction gate & `Friction(E)`, three-stage `h8s compile` (Stage 0 fast ledger + Stage 1 extract/fold + Stage 2 collision-driven `iterate_subject`, zero idle wake), in-place redaction + cascade, monotonic `decided_at` guards, and thin 2-driver `llm.Generator`.
- [docs/design/03-opening-and-interfaces.md](docs/design/03-opening-and-interfaces.md): Subject-first deterministic `h8s open` protocol, extensible `domain` routing & visibility isolation, non-negotiable redline budget, rendered opening samples, CLI commands (unidirectional `local` / `http` / `ssh` / `none` sync, `stdio-sync`, `H8S_SYNC_URL` override, lock-free `session_bind` dedup & tiered-`fsync` `outbox` + `processed_ops` reconciliation), linearizable `pkg/spine` read order, and 2-tool MCP contract (`h8s_recall`, `h8s_record`).
- `.local/` (gitignored, optional): Local environment rollout notes and migration checklists, when present on the developer's machine.

## Engineering & Privacy Rules

- **Pure Go, zero CGO**: All targets must compile cleanly with `CGO_ENABLED=0` across Linux and macOS.
- **Hot-path zero network & zero LLM**: `h8s open`, `h8s hook`, and `h8s recall` read exclusively from the local read-only `snapshot.db` (`mode=ro&immutable=1`) + local `outbox.jsonl` and must never block on remote calls.
- **Single-writer discipline & SQLite trigger integrity**: `spine.db` is mutated exclusively by serialized `h8s compile` under an exclusive file lock (`compile.lock`); write connections MUST enable `_pragma=recursive_triggers(1)&_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)` and MUST NEVER use `INSERT OR REPLACE`. All runtimes and embedded packages read only the 10 snapshot-contract tables from `snapshot.db` and append idempotent operations to `outbox.jsonl` under `outbox.lock`.
- **Neutrality**: Never hardcode personal character names, fixed model vendors, or user-specific prompt regexes into core engine code; keep them in profile templates or `config.json`.
- **Public repo hygiene (Apache-2.0)**: Never commit real usernames, personal paths, private hostnames, Tailscale CGNAT IPs (`100.64.0.0/10`), `*.ts.net` domains, emails, or secrets into tracked files. Keep environment-specific rollout files strictly inside `.local/` (covered by `.gitignore`).
- **Code discipline**: Follow Conventional Commits. Do not add speculative fallback branches or defensive wrappers for impossible internal states.
