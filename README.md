# hebi8/spine (`h8s`)

Universal Subject & Continuity Structure Layer between immutable session streams (such as `h8c`) and temporary compute shells (coding CLIs, multi-machine workbenches, and different underlying models).

Single pure-Go (`CGO_ENABLED=0`) binary `h8s` + read-only embeddable Go packages. Zero-copy provenance anchors, bounded anti-entropy folding, mechanism-keyed intuition marks, collision-driven three-ring self-iteration (zero idle wake), `< 20ms` offline local snapshot opening, zero-port SSH `stdio-sync`, and configurable profiles (`companion`, `craft`, `custom`).

## Design Specification

All architecture, content anatomy, lifecycle rules, and CLI/MCP contracts live in [`docs/design/`](docs/design/README.md):

- **[Overview, Goals & Profiles](docs/design/README.md)** — Cross-shell subject vs resident agent positioning, five design goals (`G1`–`G5`), goal-to-structure derivation, profile matrix (`companion` / `craft` / `custom`), and `local` / `hub-edge` snapshot topology.
- **[01 · Content Structure & Schema](docs/design/01-content-structure.md)** — Eight invariants, provenance anchor URI syntax (`h8c://...@g<gen>#id<msg_id>`, `legacy://...#L<line>`), six structural blocks (`Core`, `Rules & Open Works`, `Trunk`, `Event Notes`, `Marks`, `Threads & Proposals`), XDG layout, and full SQLite v1 DDL (`spine.db`, 14 standard tables, zero FTS5).
- **[02 · Lifecycle & LLM Layer](docs/design/02-lifecycle-and-llm.md)** — `source.Reader` with per-session `episodes` watermarks, all-turn envelope stripping, per-note human authority hard lock, dual-channel extraction gate & deduplicated `Friction(E)`, two-stage `h8s compile` (Stage 1 extract/fold + Stage 2 collision-driven `iterate_subject`), monotonic `decided_at` guards, and thin 2-driver `llm.Generator` (`exec` / `openai_compat`).
- **[03 · Opening & Interfaces](docs/design/03-opening-and-interfaces.md)** — Subject-first deterministic `h8s open` protocol, non-negotiable redline budget, `work` / `life` domain isolation, rendered examples across `companion` / `craft` / `worker`, `h8s` CLI surface (`stdio-sync` + `outbox` reconciliation), and 2-tool stdio MCP (`h8s_recall`, `h8s_record`).

## License

Apache-2.0
