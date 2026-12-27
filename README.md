# hebi8/spine (`h8s` & `Spine.app`)

Universal Subject & Continuity Structure Layer between immutable session streams (such as [`h8c`](https://github.com/Hebi8/hebi8XC)) and temporary compute shells (coding CLIs, multi-machine workbenches, and different underlying models).

This repository ships two tightly aligned surfaces from one codebase:

- **`h8s` (root Go module, pure Go `CGO_ENABLED=0`)**: Single-binary continuity kernel, stdio/HTTP MCP server, deterministic `< 20ms` offline snapshot opening, zero-copy provenance anchors, bounded anti-entropy folding, mechanism-keyed intuition marks, collision-driven three-ring self-iteration (zero idle wake), zero-port SSH `stdio-sync`, and read-only embeddable Go packages (`pkg/spine`, `pkg/opening`).
- **`Spine.app` & `spine` CLI (`desktop/`, independent Go module)**: Native macOS Five-Bone Flight Stage desktop workbench and unified stack installer. Bundles `spine` and `h8s`, runs its local workbench server on `127.0.0.1:17880`, and manages external companion components from GitHub Releases without pulling GUI or browser-capture bloat into the core `h8s` kernel.

## Ecosystem Architecture

| Component | Repository | Role |
| --- | --- | --- |
| **Spine Kernel (`h8s`) & Desktop (`Spine.app`)** | [`Hebi8/hebi8-spine`](https://github.com/Hebi8/hebi8-spine) | Subject structure compiler, snapshot/opening protocol, MCP server, macOS desktop workbench (`127.0.0.1:17880`), and unified stack updater |
| **H8C Raw Transcript Mesh (`h8c`)** | [`Hebi8/hebi8XC`](https://github.com/Hebi8/hebi8XC) | Cross-machine immutable session transcript collector & local `control.sock` archive service (external GitHub Release component) |
| **H8C WebChat Sidecar (`h8c-webchat`)** | [`Hebi8/h8c-webchat`](https://github.com/Hebi8/h8c-webchat) | Optional WebChat browser capture sidecar for `h8c` (Gemini, ChatGPT, Claude web transcripts -> `h8c`, local daemon on `127.0.0.1:17890`, installed on demand from `Spine.app` or GitHub Releases) |

## Install

### macOS Desktop App (`Spine.app`, Recommended)

Download the signed and notarized **`Spine-<tag>-darwin-arm64.dmg`** (or `.zip`) from [GitHub Releases](https://github.com/Hebi8/hebi8-spine/releases), drag **Spine.app** into `/Applications`, and launch it.

- On first launch, `Spine.app` links `~/.local/bin/spine` (and `~/.local/bin/h8s` if not already installed).
- Open **Access & Stack** inside `Spine.app` to inspect, install, or update `Spine.app`, `h8s`, `h8c` (`Hebi8/hebi8XC`), and the optional `h8c-webchat` (`Hebi8/h8c-webchat`) browser capture sidecar directly from public GitHub Releases.

### CLI Only (`h8s`)

On Linux or macOS, install the latest `h8s` release into `~/.local/bin` and verify its SHA-256 checksum.

```sh
curl -fsSL https://raw.githubusercontent.com/Hebi8/hebi8-spine/master/scripts/install.sh | sh
```

Set `H8S_INSTALL_DIR` to change the destination or `H8S_VERSION` to pin a tag. For example, replace the final `sh` with `H8S_VERSION=v0.3.0 H8S_INSTALL_DIR="$HOME/bin" sh`.

For a manual install, download the Linux, macOS or Windows archive for `amd64` or `arm64` from [GitHub Releases](https://github.com/Hebi8/hebi8-spine/releases), verify it against `checksums.txt`, then extract `h8s` or `h8s.exe` onto your `PATH`.

```sh
h8s version         # Show the build, commit and schema version
h8s update --check  # Check without installing
h8s update          # Verify the archive and replace the executable
```

To build the CLI from source with Go 1.27 or later, run:

```sh
CGO_ENABLED=0 go install github.com/Hebi8/hebi8-spine/cmd/h8s@latest
```

To embed the read-only [snapshot reader](pkg/spine) and [opening renderer](pkg/opening) in a Go application, add the module and import `github.com/Hebi8/hebi8-spine/pkg/spine` and `github.com/Hebi8/hebi8-spine/pkg/opening`.

```sh
go get github.com/Hebi8/hebi8-spine@latest
```

## Quick Start

```bash
# Inspect built-in depersonalized neutral root.md presets (zero side effects)
h8s init --list-presets

# Initialize with a built-in neutral preset (auto-selects its recommended --type unless --type is passed)
h8s init --preset explorer    # companion profile
h8s init --preset sparring    # companion profile
h8s init --preset craftsman   # craft profile

# Or start with root.md left blank (uninitialized, keeping one-time future write ability)
h8s init                      # companion profile, blank root.md
h8s init --type craft         # craft profile, blank root.md
```

## Connect Your Coding CLI

After initialization, preview the hook and MCP changes, then apply them to clients with existing configuration directories or files.

```sh
h8s setup --dry-run
h8s setup                # Same as h8s setup all
```

To configure a single client, choose one of the following commands. An explicit target can create a new client configuration.

```sh
h8s setup claude
h8s setup codex
h8s setup antigravity
```

Use `--bin PATH` to select a stable executable path. Setup saves a one-time `.bak` beside each existing file it changes. Restart active CLI sessions to load the integration.

For multiplexed hosts, configure [session and instance correlation](examples/adapters/README.md). A local stdio connection resolves both tools against its Hook context. An unbound connection without an operator-supplied read limit cannot recall. A successful `h8s_record` returns a local queue receipt. Compilation verifies the actual call before publishing a handoff or applying a decision. If a full opening shows a compact work entry, pass its work key as the query to `h8s_recall` for the complete handoff.

## Optional WebChat Capture (`h8c-webchat`)

WebChat capture (Gemini, ChatGPT, and Claude browser sessions) lives in the dedicated external sidecar repository [`Hebi8/h8c-webchat`](https://github.com/Hebi8/h8c-webchat). It feeds browser transcripts into [`h8c`](https://github.com/Hebi8/hebi8XC) as canonical `webchat:*` sessions, which `h8s compile` then reads uniformly over `h8c` `control.sock` and routes according to `web_accounts` in `h8s`'s `config.json` (editable directly in `Spine.app`).

- Install `h8c-webchat` from **Access & Stack** inside `Spine.app` (or from `Hebi8/h8c-webchat` GitHub Releases).
- Its local daemon listens on `127.0.0.1:17890` (`io.github.hebi8.h8c-webchat`), leaving `127.0.0.1:17880` dedicated to `Spine.app`.

### Split global instructions from conversation context

Local `h8s open` and `h8s hook` always default to the full opening. To use a host's global instructions, review the scope and preview the static text first.

```sh
h8s open --tier static --scope workspace:general
h8s open --tier static --scope workspace:general --mark-synced
h8s open --tier delta --scope workspace:general
```

Paste the **marked command's output** into the settings of every host using this snapshot. The mark applies only to the same scope and set of visible domains. Use `--domain work` or `H8S_DOMAIN=work` to restrict the export to one allowed domain. The marker records the scope, visible domains, `static_synced_rev` and fingerprints of the exported items in `$H8S_CACHE_DIR/snapshot.db.static.json`. Keep that file private. Rerun the marked export when refreshing global instructions. Removing the marker restores full openings for automatic callers. See [tier behavior](docs/design/03-opening-and-interfaces.md#opening-tiers).

## Serve a Read-Only MCP Snapshot

Point a single server process at an exported snapshot and a private OAuth directory. Use an HTTPS reverse proxy for the public origin. Forward `/mcp`, `/oauth/*`, `/.well-known/*` and `/healthz`, preserving authorization and session headers and streaming responses without buffering.

```sh
h8s serve-mcp --listen 127.0.0.1:17881 --db ./snapshot.db \
  --public-url https://spine.example --state-dir ./oauth-state
```

Connect a Streamable HTTP client to `https://spine.example/mcp`. Confirm the client and callback on the consent page, choose the visible domain, and enter the generated `oauth-state/admin.key` there. Keep this key private. The client receives separate, rotating credentials. By default, only `h8s_open` and `h8s_recall` are available. Single-domain grants omit untagged core files and marks.

For optional transcript access, add `--h8c-sock /path/to/control.sock`. **Every `all` grant, including existing grants, can then read raw sessions across all nodes and domains.** Only those grants can discover or call `h8c_sessions`, `h8c_search` and `h8c_show`. Pass an `h8c://` message anchor from `h8s_recall` directly as the `ref` for `h8c_show`. Omitting the flag or passing an empty path keeps the server independent of h8c.

Both the server instructions and the `h8s_open` description request one silent opening on the first turn unless the user message already supplies `<spine_context>`. Cached metadata contains no snapshot text. For hosts with global instructions, publish the matching marker beside the remote database as `<db-path>.static.json`. The default is `delta` only when the marker matches the scope and effective domain set after authorization. Otherwise it is `full`. Pass `tier` to choose a projection or `include_static: true` to force the full authorized opening.

Publish each new snapshot by renaming a complete file into place on the same filesystem. The next request picks it up. The reader never runs sync, reads local CLI credentials or overlays an outbox. [Remote MCP details](docs/design/03-opening-and-interfaces.md#remote-mcp) cover grants, session lifetime and health checks.

## Pause, Resume or Uninstall

```sh
h8s disable codex        # Disconnect one client
h8s enable codex         # Restore its hooks and MCP server
h8s disable              # Pause all detected clients
h8s enable               # Resume all detected clients
```

`enable` and `disable` accept the same targets as `setup`. Omit the target or use `all` for detected clients. An explicit `enable` target can create a configuration. Both commands support `--dry-run`, `--json` and `--bin PATH`. Use the same `--bin` for a custom executable name when disconnecting Claude Code or Codex. Codex feature flags stay enabled for other hooks.

Antigravity keeps its plugin files while disabled. If a manifest exists, `h8s enable antigravity` only switches the plugin back on. Adding `--bin PATH` rewrites the manifest, hooks and MCP configuration to bind the executable again.

Run `h8s setup --uninstall` to remove client integrations, including the Antigravity plugin directory and any custom files inside it, while keeping the tool installed.

```sh
h8s uninstall --dry-run  # Review client edits and paths to remove or keep
h8s uninstall            # Remove integrations, safe cache and executable
h8s uninstall --purge    # Also delete h8s configuration and data permanently
```

By default, uninstall keeps `config.json` and the data directory containing `spine.db` and pending records. Use `--keep-configs` to leave client integrations untouched. To remove a symlink itself, pass its path with `--bin PATH`. Use `--json` for a machine-readable report.

**Review `h8s uninstall --purge --dry-run` before purging.** The command lists the directories on stderr and asks for confirmation. Non-interactive purges require `--yes`. If set, `H8S_HOME` is removed only when empty.

## Design Specification (v2 Final)

All architecture, content anatomy, lifecycle rules, and CLI/MCP contracts live in [`docs/design/`](docs/design/README.md):

- **[Overview, Goals & Profiles](docs/design/README.md)** — Cross-shell subject vs resident agent positioning, five design goals (`G1`–`G5`), goal-to-structure derivation, profile matrix (`companion` / `craft` / `custom`), and `local` / `hub-edge` snapshot topology.
- **[01 · Content Structure & Schema](docs/design/01-content-structure.md)** — Eight invariants, provenance anchor URI syntax (`h8c://<node>/<session_key>[@r<rev>]#id<msg_id>`, `cli://<node>@t<unix_ms>`, `legacy://...#L<line>`), six structural blocks (`Core`, `Rules & Open Works`, `Trunk`, `Event Notes`, `Marks`, `Threads & Proposals`), Go single-writer quota table, XDG layout, and full SQLite `schema_version = 1` DDL (`spine.db`, 14 standard tables: 10 snapshot contract + 4 compiler-internal, zero FTS5, 7 constitutional immutability triggers with `recursive_triggers=1`).
- **[02 · Lifecycle & LLM Layer](docs/design/02-lifecycle-and-llm.md)** — `source.Reader` via `h8c` `control.sock` + seq-based `episodes` watermarks, all-turn envelope stripping, per-note human authority hard lock (including short confirmations & deferred MCP back-binding), dual-channel extraction gate & deduplicated `Friction(E)`, three-stage `h8s compile` (Stage 0 fast ledger + Stage 1 extract & per-domain idempotent fold + Stage 2 collision-driven `iterate_subject`), monotonic `decided_at` guards, in-place redaction with derived cascade, and thin 2-driver `llm.Generator` (`exec` / `openai_compat`).
- **[03 · Opening & Interfaces](docs/design/03-opening-and-interfaces.md)** — Subject-first deterministic `h8s open` protocol, non-negotiable redline budget, extensible `domain` routing & visibility isolation, rendered examples across `companion` / `craft` / `worker`, `h8s` CLI surface (infra-agnostic `http` / `ssh` / `none` sync + `outbox` reconciliation), linearizable `pkg/spine` read order, and 2-tool stdio MCP (`h8s_recall`, `h8s_record`).

## License

Apache-2.0
