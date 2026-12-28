# hebi8/spine (`hebi8-spine` · `h8s` + `Spine.app`)

Universal cross-shell subject and continuity structure layer (`github.com/Hebi8/hebi8-spine`, default branch `master`, Apache-2.0).

Read [FOCUS.md](FOCUS.md) for current scope, non-negotiables, and conflict precedence, and [docs/design/README.md](docs/design/README.md) before changing schemas, compilation semantics, opening budgets, or desktop/stack contracts.

## Domain Guidance

Load the matching domain guide before editing files under its subtree (`CLAUDE.md` symlinks to `AGENTS.md` at each level):

- **[internal/AGENTS.md](internal/AGENTS.md)** — covers `internal/`, `pkg/`, and `cmd/h8s/`: kernel invariants, single-writer SQLite discipline, linearizable `pkg/spine` reads, epoch-adaptive dual-beat opening/hooks, OAuth 2.1 remote MCP, and `internal/spinetest` harnesses.
- **[desktop/AGENTS.md](desktop/AGENTS.md)** — covers `desktop/` and `desktop/web/`: decoupled `Spine.app` / `spine` loopback daemon (`127.0.0.1:17880`), Five-Bone FlightStage visual & UX taste, 4-component stack boundaries, macOS bundle signing integrity, and zero-daemon `?preview=1` verification.

## Design Map

- [docs/design/README.md](docs/design/README.md): Positioning, goals (`G1`–`G5`), profiles (`companion` / `craft` / `custom`), and `local` vs `hub-edge` topology.
- [docs/design/01-content-structure.md](docs/design/01-content-structure.md): Kernel invariants, provenance anchors, 6 content blocks, Go quota truth, XDG paths, and full `spine.db` `schema_version = 1` DDL (14 tables, 0 FTS5, 7 constitutional triggers).
- [docs/design/02-lifecycle-and-llm.md](docs/design/02-lifecycle-and-llm.md): Pure `h8c` `control.sock` `source.Reader`, `episodes` watermarks, all-turn envelope stripping, per-note human authority lock, 3-stage `h8s compile`, redaction cascade, and 2-driver `llm.Generator`.
- [docs/design/03-opening-and-interfaces.md](docs/design/03-opening-and-interfaces.md): Deterministic `h8s open`, domain visibility isolation, CLI/sync/`outbox` reconciliation, `pkg/spine` read order, local 2-tool MCP, and remote OAuth 2.1 MCP.
- [docs/design/04-desktop-and-stack.md](docs/design/04-desktop-and-stack.md): Decoupled `Spine.app` / `spine` architecture (`desktop/`), loopback pairing & WS invalidation, Five-Bone FlightStage & Opening Prism, CLI hook + `h8c` skill sync serialization, 4-component stack manager, and `?preview=1` offline preview contract.

## 3-Repo Companion Seams

| Repository | Primary Surface / Port | Contract Seam |
|---|---|---|
| `Hebi8/hebi8XC` (`h8c`) | Local Unix `control.sock` | Immutable raw session capture, cross-machine archive sync, search, and explicit forget tombstones (`/v1/sessions`, `/v1/sessions/messages`, `/v1/sessions/purged`, `/v1/search`, `/v1/sessions/forget`). `h8s` and `Spine.app` never open `h8c`'s private SQLite DB directly. |
| `Hebi8/h8c-webchat` (`h8c-webchat`, optional) | Loopback `127.0.0.1:17890` | External browser WebChat capture sidecar and managed extension bridge; ingests `webchat:*` transcripts into `h8c` `control.sock`. `Spine.app` optionally manages its install/status/actions without coupling `h8s` to browser runtimes. |
| `Hebi8/hebi8-spine` (`h8s` & `Spine.app`) | `h8s serve-mcp` `127.0.0.1:17881` · `Spine.app` `127.0.0.1:17880` | Compiles raw transcripts from `h8c` into `spine.db` / 10-table `snapshot.db`; serves `<20ms` offline opening/hooks/recall, local & remote MCP, and the decoupled Five-Bone FlightStage workbench. |

## Commands

- `make check` — full repository gate (`check-privacy`, `check-test-health`, `check-attribution`, `fmt-check`, `vet`, `build`, race `test`, and `desktop-check`).
- `make test-fast` — fast non-race unit tests across root and `desktop/` (`CGO_ENABLED=0`).
- `make test` — race-enabled Go test suite (`go test -race -parallel=4 ./...`).
- `make desktop-check` — shell syntax check for `desktop/scripts/*.sh`, web tests & production build (`desktop/web`), and `desktop/` `vet`, `build`, and `-race` tests.
- `make check-privacy` — scans tracked and staged files for personal paths, private networks, credentials, and host-adapter leaks.
- `make check-test-health` — enforces Go/web test hygiene, anti-cement rules, and non-increasing production file-size ratchets.
- `make check-attribution` — rejects AI assistant names in git author, committer, or `Co-authored-by` trailers.
- `npm --prefix desktop/web run dev` — starts local Vite dev server; append `?preview=1` to inspect `Spine.app` UI with zero local daemon or network calls.

## Engineering & Privacy Rules

- **Pure Go, zero CGO**: all root and `desktop/` Go binaries must build cleanly with `CGO_ENABLED=0` on Linux and macOS.
- **Hot-path zero network & zero LLM**: `h8s open`, `h8s hook`, and `h8s recall` read exclusively from local `snapshot.db` (`mode=ro&immutable=1`) + `outbox.jsonl`.
- **Neutrality & public repo hygiene (Apache-2.0)**: never commit real usernames, personal paths, private hostnames, Tailscale CGNAT IPs (`100.64.0.0/10`), `*.ts.net` domains, emails, secrets, or hardcoded personas/host names into tracked files. Keep machine-specific notes inside gitignored `.local/`.
- **Conventional Commits & clean attribution**: follow Conventional Commits (`feat(...)`, `fix(...)`, `docs(...)`, `chore(...)`). Never add AI assistant names to git author/committer fields or `Co-authored-by` trailers.

## Outcome-Complete Execution Discipline

- Resolve drift and stale assumptions directly toward `FOCUS.md` and the design specs—do not stack speculative compatibility shims, fallback state machines, or defensive wrappers for impossible internal states.
- Verify outcomes end-to-end before finishing: run `make check` and `make check-attribution`, and verify UI changes against the `?preview=1` fixture surface.
- Pause and ask only for irreversible/external actions (e.g., `git push`, tagging, publishing releases, mutating production instances) or genuine specification contradictions.
