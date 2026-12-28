# Kernel & CLI Guidance (`internal/`, `pkg/`, `cmd/h8s/`)

Applies to `internal/`, `pkg/`, and `cmd/h8s/` in `Hebi8/hebi8-spine`.

## Core Kernel Invariants

- **Pure Go, zero CGO**: every package in the root module must compile cleanly with `CGO_ENABLED=0` on Linux and macOS.
- **Single-writer SQLite discipline**: `spine.db` is mutated exclusively by serialized `h8s compile` under `compile.lock`. Writer connections MUST enable `_pragma=recursive_triggers(1)&_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)` and MUST NEVER use `INSERT OR REPLACE`. `spine.db` has 14 standard tables (10 snapshot-contract + 4 compiler-internal), zero FTS5 virtual tables, and 7 constitutional triggers (`root.md` immutability, anti-delete, redaction locks).
- **Linearizable read order (`pkg/spine`)**: every hot-path reader (`h8s open`, `h8s hook`, `h8s recall`, `h8s mcp`, `h8s serve-mcp`, and embedded callers) MUST follow `read outbox.jsonl -> Stat(dev, ino) -> open/query immutable snapshot.db (mode=ro&immutable=1)` with zero network and zero LLM calls.
- **Epoch-adaptive dual-beat opening & hooks (`pkg/opening`, `internal/hook`)**:
  - Beat 1 (`SessionStart` / `h8s open`): deterministic subject-first assembly with epoch-adaptive token budgets (`4000` interactive / `1400` worker ceiling across static/delta tiers), L2 historical decision radar, pure-Go `<2ms` intent ranking (`--query`), non-negotiable redline budget, and hard `scope_visibility` domain filtering across all tables and outbox overlays.
  - Beat 2 (`PreInvocation` / turn recall): `<spine_turn_recall>` transient injection capped at `<=350 tokens`, zero network, zero mutation of durable ledger state.
  - Lock-free `session_bind` deduplication and tiered `fsync` (`session_bind` skips hardware `fsync`; explicit `record` / `core edit` and `sync` reconciliation require `fsync`), always locking `outbox.lock` before opening `outbox.jsonl`.
- **Per-note human authority hard lock & envelope hygiene (`internal/envelope`, `internal/compile`)**:
  - Strip `<spine_context>`, `<spine_turn_recall>`, `<turn_presence>`, and `<!-- h8s:compiler-internal -->` unconditionally on every turn (`seq >= 0`) to prevent echo self-excitation.
  - Every `decided` note and `slot_rules` write requires a verified `authority_anchor` pointing to a human-authored message (`author_kind == 'human'`), CLI operation, approved proposal, legacy archive line, or 6h back-bound MCP receipt. Only active non-redacted `decided` notes may supersede prior `decided` notes via `supersedes_id`.
- **Pure `h8c` `control.sock` source (`internal/source`)**: read sessions, messages, and explicit forget tombstones (`/v1/sessions/purged`) exclusively over Unix `control.sock`; never open `h8c`'s private `sessions.db`, and never confuse 30-day source expiration (`deleted`/`gone`) with explicit purge/forget redaction.
- **Remote OAuth 2.1 MCP (`internal/remotemcp`)**: `h8s serve-mcp` exposes read-only snapshot tools (`h8s_open`, `h8s_recall`, plus optional local `h8c` Unix socket read tools) with OAuth 2.1 + PKCE + refresh rotation and optional WebAuthn passkey approval, storing OAuth state strictly outside `spine.db` / `snapshot.db`.

## Mandatory Step-In Specification Routing

Before modifying behavior or data contracts, read the matching section:

- Schema, 8 invariants, provenance anchor grammar, Go quota table, 7 triggers -> [../docs/design/01-content-structure.md](../docs/design/01-content-structure.md)
- `source.Reader`, `episodes` watermarks, all-turn envelope stripping, authority lock, Stage 0/1/2 compile, redaction cascade, `llm.Generator` -> [../docs/design/02-lifecycle-and-llm.md](../docs/design/02-lifecycle-and-llm.md)
- Opening assembly, `domain` isolation, CLI commands, unidirectional `sync` / `outbox` reconciliation, `pkg/spine`, local & remote MCP -> [../docs/design/03-opening-and-interfaces.md](../docs/design/03-opening-and-interfaces.md)

## Canonical Primitives & Test Harness Map

Reuse these canonical building blocks rather than inventing parallel helpers:

| Package | Canonical Primitives | Responsibility |
|---|---|---|
| `internal/spinetest` | `NewEnv`, `WithProfile`, `WithNowMs`, `WithRoot`, `WithNode`, `Env.WithWriter`, `Env.Seed`, `Env.SeedAndExport`, `Env.Reader`, `Env.MakeGitRepo`, `ListenUnixHTTP`, `NewFakeSource`, `FakeGenerator` | Primary test harness. Always use `ListenUnixHTTP` (keeps macOS Unix socket paths `< 104` bytes) and `Env.SeedAndExport` instead of raw `store.OpenWriter` or `net.Listen("unix", ...)`. |
| `internal/store` | `OpenWriter`, `ExportSnapshot`, `ApplyOutboxOps`, `Redact*` (`store.go`, `store_governance.go`, `apply.go`, `redact.go`, `snapshot.go`) | Single-writer SQLite mutations, governance/iteration persistence, 10-table `VACUUM INTO` snapshot export, and cascade redaction. |
| `internal/outbox` | `Append`, `ReadAll`, `Prune`, `WriteInboxOp`, `ReadInbox`, `recent_sessions.go` | Lock-ordered `outbox.jsonl` append/pruning, `inbox/` atomic drops, and non-exported local `recent_sessions.json` cache. |
| `pkg/spine` | `NewReader`, `NewSnapshotReader`, `LoadState`, `LoadOpeningState`, `LoadOpeningStateWithReceipts`, `Recall`, `HasOpIDLockFree` (`reader.go`, `reader_recall.go`, `overlay.go`) | Linearizable read-only snapshot + outbox overlay access (including pending proposals recall) for CLI, MCP, remote MCP, and `desktop/`. |
| `pkg/opening` | `opening.go`, `select.go`, `format.go`, `rank.go`, `rank_query.go`, `tier.go`, `turn_recall.go` | Deterministic Beat-1 opening renderer, candidate selection/formatting, tiering (`full\|static\|delta`), pure-Go intent ranker, and Beat-2 turn recall. |
| `internal/compile` | `compile.go`, `stage0.go`, `stage1.go`, `stage1_apply.go`, `stage1_rewrite.go`, `stage2.go`, `fold.go`, `gate.go`, `authority.go`, `receipt.go`, `verify.go`, `watermarks.go` | Three-stage compiler, dual-channel gate, prefix/tail rewrite reconciliation, domain trunk folding, authority/receipt verification, and collision-driven Stage 2 iteration. |
| `internal/envelope` | `envelope.go` | Deterministic all-turn author classification, system/quote stripping, and scope extraction. |
| `internal/hook` | `hook.go` | Stdin JSON hook binding (`claude`, `codex`, `antigravity`), dual-beat emission, and detached `Setsid` background sync. |
| `internal/remotemcp` | `server.go`, `oauth.go`, `passkey.go`, `transport.go`, `tools.go`, `h8c_tools.go` | Loopback OAuth 2.1 remote MCP server (`h8s serve-mcp`). |

## Testing & Size Discipline

- **Architecture-aligned tests**: extend existing domain files (`stage0_test.go`, `stage1_test.go`, `stage2_test.go`, `dual_beat_test.go`, `epoch_test.go`, `session_resolve_test.go`, etc.) using table-driven tests and package `harness_test.go`. Do not create per-ticket files or `TestB*`/`TestIssue*` names.
- **Explicit injection & parallelism**: inject `config.Paths`, `*config.Config`, `Getenv`, and clocks (`NowMs`/`NowFn`) instead of `t.Setenv` or `time.Sleep`, and mark isolated tests `t.Parallel()`. Never combine `t.Parallel()` with `Setenv`/`Chdir`.
- **Contracts over prose cement**: assert behavioral invariants, token/quota bounds, and schema contracts rather than literal prompt prose.
- **Ratchet ceilings (`scripts/check-test-health.sh`)**: every `*_test.go` `<= 850` lines; every `func Test*` `<= 250` lines; every production file `<= 1200` lines (`LEGACY_PROD_FILE_CEILINGS` cleared to zero exceptions). Run `make check` before committing.
