# FOCUS — Hebi8/hebi8-spine

## Now
- **Universal cross-shell subject & continuity kernel (`h8s`)**:
  - Pure Go (`CGO_ENABLED=0`) single binary delivering `<20ms` offline snapshot opening (`pkg/opening`: epoch-adaptive Beat-1 `4000/1400` token budgets, static/delta tiers, L2 radar, pure-Go intent ranker) and Beat-2 `<=350 tok` `<spine_turn_recall>`.
  - Dual-beat coding-CLI hooks (`internal/hook`), three-stage single-writer compilation (`h8s compile`), unidirectional `sync`, local 2-tool MCP (`h8s mcp`), and OAuth 2.1 read-only remote MCP (`h8s serve-mcp` on `127.0.0.1:17881`).
- **Decoupled desktop workbench (`desktop/`)**:
  - Independent Go module (`desktop/go.mod`, `CGO_ENABLED=0`) providing `Spine.app` & `spine` CLI on loopback `127.0.0.1:17880`.
  - Five-Bone FlightStage UI (`desktop/web/`), Opening Prism inspector, serialized CLI hook + `h8c` skill sync, 4-component GitHub Release stack manager, and zero-daemon `?preview=1` offline preview mode.

## Keep (Non-Negotiable Invariants)
- **Single-writer SQLite + constitutional triggers**: only serialized `h8s compile` (`compile.lock`) mutates `spine.db` (14 tables, 0 FTS5, 7 constitutional triggers, `recursive_triggers(1)`, zero `INSERT OR REPLACE`); runtimes read only the 10-table immutable `snapshot.db` (`mode=ro&immutable=1`) overlaid with `outbox.jsonl`.
- **Pure `h8c` `control.sock` reader & mandatory provenance**: never open `h8c`'s private `sessions.db`; every durable `decided` note and `slot_rules` entry requires a verifiable `authority_anchor`.
- **Hard domain visibility isolation**: `scope_visibility` filters all snapshot tables and outbox overlays deterministically so private domains never leak into code repositories or worker sub-sessions.
- **Hot-path offline determinism**: `h8s open`, `h8s hook`, and `h8s recall` perform zero network calls and zero LLM calls.
- **Zero host or vendor lock-in**: neutral Apache-2.0 engine with zero hardcoded personas, personal topology, host names, or proprietary SDK dependencies.

## Parked (Explicit Non-Goals)
- **Resident autonomous agent loops / idle wake timers**: no background self-reflection on wall-clock timers; Stage 2 self-iteration triggers strictly on real collision thresholds.
- **Embedded browser-capture daemons inside `h8s`**: browser WebChat ingestion is delegated to optional external sidecars (e.g., `Hebi8/h8c-webchat` feeding `h8c` `control.sock`).
- **FTS5 or vector embedding stores**: recall remains zero-index lexical expansion + substring matching on compact snapshots; raw transcript search delegates to `h8c`.
- **Multi-tenant cloud databases**: `hebi8-spine` serves single-subject local and unidirectional hub-edge topologies.

## Conflict Precedence
When instructions, comments, or legacy assumptions disagree, resolve strictly in this order:
1. `FOCUS.md` (this file)
2. Root `AGENTS.md` and the nearest domain `AGENTS.md` (`internal/AGENTS.md`, `desktop/AGENTS.md`)
3. Authoritative design specifications in `docs/design/01-content-structure.md` through `docs/design/04-desktop-and-stack.md`
