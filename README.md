# hebi8/spine (`h8s`)

Universal memory and identity structure layer between immutable session streams (such as `h8c`) and agent runtimes (coding CLIs, multi-machine workbenches, and autonomous agents).

Single pure-Go (`CGO_ENABLED=0`) binary `h8s` + embeddable Go packages. Zero-copy provenance anchors, bounded anti-entropy folding, mechanism-keyed intuition marks, local `< 20ms` offline snapshot opening, and configurable profiles (`craft`, `companion`, `autonomous`, `custom`).

## Design Specification

All architecture, content anatomy, lifecycle rules, and CLI/MCP contracts live in [`docs/design/`](docs/design/README.md):

- **[Overview, Goals & Profiles](docs/design/README.md)** — Five design goals (`G1`–`G5`), goal-to-structure derivation, profile matrix, and `local` / `hub-edge` snapshot topology.
- **[01 · Content Structure & Schema](docs/design/01-content-structure.md)** — Eight invariants, provenance anchor URI syntax, six structural blocks (`Core`, `Slot Rules`, `Trunk`, `Event Notes`, `Marks`, `Threads & Wake`), XDG layout, and SQLite v1 schema.
- **[02 · Lifecycle & LLM Layer](docs/design/02-lifecycle-and-llm.md)** — `source.Reader`, deterministic envelope stripping, arithmetic surprise score `Surprise(E)`, out-of-order offline backfill guards, pressure-gated wake, and stateless `llm.Generator`.
- **[03 · Opening & Interfaces](docs/design/03-opening-and-interfaces.md)** — Prompt-cache-friendly opening assembly, token budget degradation, rendered examples across `companion` / `craft` / `worker`, `h8s` CLI surface, and 3-tool stdio MCP.

## License

Apache-2.0
