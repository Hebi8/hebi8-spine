# 04 Desktop Workbench (`Spine.app`) & 4-Component Stack Specification

Module: `github.com/Hebi8/hebi8-spine/desktop` (`desktop/go.mod`, pure Go `CGO_ENABLED=0`) + embedded React/Vite SPA (`desktop/web/` -> `desktop/webui/`)  
Binaries: `Spine.app` (`desktop/cmd/spine-desktop`, macOS native shell) · `spine` (`desktop/cmd/spine`, headless CLI & daemon)  
Default Loopback Surface: `http://127.0.0.1:17880`

This document specifies the decoupled desktop workbench, loopback HTTP/WebSocket security boundary, Five-Bone FlightStage UI and Opening Prism contracts, serialized CLI hook + `h8c` skill management, 4-component stack installer, and zero-daemon `?preview=1` offline preview mode.

---

## 1. Decoupled Module & Single-Writer Boundary

`desktop/` lives inside `Hebi8/hebi8-spine` as an **independent Go module** (`desktop/go.mod`) so desktop windowing, WebSocket, and static asset embedding never pollute the root `h8s` kernel binary (`CGO_ENABLED=0`, minimal dependencies).

- **Read path**: `desktop/internal/spine.Bridge` opens local immutable `snapshot.db` + `outbox.jsonl` through the root library `pkg/spine.NewSnapshotReader`, preserving linearizable hot-path reads with zero lock contention against `h8s compile`.
- **Write path**: `desktop/` **never** opens `spine.db` directly. Core edits (`self.md`, `counterpart.md`), explicit records (`rule`, `note`, `handoff`, `retract`, `proposal`), `sync`, `compile`, and CLI hook mutations are delegated to the configured `h8s` binary under package mutexes (`editMu`, `compileMu`, `hooksMu`).
- **Raw archive path**: `desktop/internal/h8c.Client` communicates strictly over `h8c`'s Unix `control.sock` (`/v1/status`, `/v1/sessions`, `/v1/sessions/messages`, `/v1/search`, `/v1/sessions/forget`) and never opens `h8c`'s private `sessions.db`.
- **Optional WebChat sidecar path**: `Hebi8/h8c-webchat` runs externally on `127.0.0.1:17890` and ingests browser `webchat:*` transcripts into `h8c` `control.sock`. `Spine.app` queries its health/status and invokes explicit CLI/HTTP actions (`pair`, `pull`, `reveal_ext`) only when installed; browser runtime code stays out of `hebi8-spine`.

---

## 2. Loopback Security, Pairing Auth & Live Invalidation

The embedded HTTP/WebSocket server (`desktop/internal/daemon`) enforces strict local-only access:

1. **Loopback binding**: `VerifyLoopbackListen` requires `127.0.0.1:PORT` (default `127.0.0.1:17880`, overridable via `SPINE_DESKTOP_LISTEN`). Non-loopback bind addresses are rejected at startup.
2. **Anti-DNS-rebinding & CSRF guards**: `checkRequestOrigin` and `checkStaticUIRequest` require a numeric `127.0.0.1` `Host` header, reject `Sec-Fetch-Site: cross-site`, reject mutating `same-site` requests without a matching `Origin`, and require any present `Origin` to match `http://<Host>` exactly.
3. **Bootstrap nonce & pairing token exchange**:
   - Launching the UI from the native app or CLI passes a single-use, 60-second `#bootstrap=<nonce>` fragment (`nonceBook`, capped at 64 entries). The SPA strips the fragment immediately via `history.replaceState` and exchanges it via `POST /api/v1/auth/exchange` for a Bearer session token (`sessionBook`, capped at 64 active sessions).
   - Manual login accepts either a raw pairing token or `{"endpoint","token"}` JSON copied from `GET /api/v1/pairing` / `spine daemon --print-token --json`.
   - `POST /api/v1/auth/logout` revokes the active session token.
4. **Loopback WebSocket invalidation (`/api/v1/ws`)**:
   - Clients authenticate on first frame (`{"type":"auth","token":"...","client":"workbench"}`), receive `{"type":"ready"}`, and send 25-second heartbeats. Unauthorized sockets close with code `1008`.
   - A lightweight file-signature watcher tracks `snapshot.db` and `outbox.jsonl` (`fileSig`) and broadcasts `{"type":"invalidate","topic":"..."}` frames whenever compiled state or queued outbox ops change, prompting an ordered reload without polling loops.

---

## 3. Five-Bone FlightStage Workbench & Opening Prism

`desktop/web/` presents the subject ledger vertically as a five-zone anatomical spine (`BONE_ZONES` in `desktop/web/src/components/FlightStage/flightModel.ts`), rendered in a nocturnal specimen-vault layout where visual density stays subordinate to real ledger state:

| Zone Index | ID | Spine Ledger & Raw Surface |
|---|---|---|
| `0` | `crown` | Pending self-iteration `proposals` (approve/reject), active `open_works` handoffs, and open epistemic `threads`. |
| `1` | `cervical` | Subject core files (`root.md` read-only lock, `self.md` & `counterpart.md` quota-checked conflict-aware editor via `POST /api/v1/spine/core`). |
| `2` | `thoracic` | Active `slot_rules` (redlines, intentional holds, preferences, lexicon) and weighted `marks` (pain/friction intuitions). |
| `3` | `lumbar` | Folded `trunk_nodes` (`L0` / `L1` / `L2`) and sealed `event_notes` (`decided`, `pitfall`, etc.). |
| `4` | `caudal` | Subterranean `h8c` raw session archive reader, cross-node filter/search, manual distillation (`note`/`rule`), and explicit session forget (`POST /api/v1/h8c/forget`). |

- **Metabolic states**: `deriveLiveMetabolism` maps real activity into four restrained indicator states: `still`, `collecting` (active pull / running capture), `compiling` (active compile / unprojected backlog), and `growing` (recent snapshot revision increment or pending outbox).
- **Scope Lens & Opening Prism (`GET /api/v1/spine/prism`)**: Selecting any scope (e.g., `workspace:general`, `repo:*`) illuminates visible domains across all five zones and computes a live `PrismReport` (budget ceilings, section token estimates, per-item inclusion/isolation status `included | pinned_never_clipped | domain_isolated | scope_filtered | budget_folded`, and rendered `<spine_context>` XML).
- **Anchor Resonance**: Selecting provenance anchors (`h8c://...`, `note://...`, `cli://...`, `legacy://...`) highlights linked zones across the spine without duplicating raw transcripts into `spine.db`.

---

## 4. CLI Hook & `h8c` Skill Sync Serialization

`desktop/internal/spine/cli_hooks.go` manages local coding-CLI integration for `claude`, `codex`, and `antigravity`:

- `GET /api/v1/spine/hooks` (`InspectCLIHooks`) combines dry-run outputs of `h8s setup all --dry-run --json` and `h8s disable all --dry-run --json` to derive authoritative `enabled` status per target, and best-effort enriches `h8c_skill` status when `h8c` supports `disable all --dry-run --json`.
- `POST /api/v1/spine/hooks` (`ApplyCLIHooks`) acquires `Bridge.hooksMu` so `h8s <setup|enable|disable> <target> --json` and its best-effort `h8c` skill mirror never race against each other or against `OnH8CInstalled` background skill sync (`SyncH8CSkillsForEnabledHooks`).

---

## 5. 4-Component Stack Manager & macOS Code-Signature Integrity

`desktop/internal/stack` exposes `GET /api/v1/stack/status` and `POST /api/v1/stack/install` to inspect, install, initialize, start services for, and upgrade the 4-component local stack from public GitHub Releases:

| Component Key | Repository | Role |
|---|---|---|
| `app` | `Hebi8/hebi8-spine` | `Spine.app` desktop bundle & embedded `spine` CLI |
| `h8s` | `Hebi8/hebi8-spine` | Core subject & continuity kernel binary |
| `h8c` | `Hebi8/hebi8XC` | Immutable raw-session capture & archive daemon (`control.sock`) |
| `webchat` (optional) | `Hebi8/h8c-webchat` | External browser WebChat capture sidecar (`127.0.0.1:17890`), managed Chromium extension, and standalone macOS `H8CWebChat.app` Safari `.appex` host |

- **Release & binary verification**: downloads verify SHA-256 digests and semver upgrade rules (`semver.go`) before replacing executables.
- **macOS bundle signing preservation, quarantine hygiene & deferred `.app.old` cleanup (`codesign.go`, `app_lifecycle.go`)**: inspects existing signature authority/team ID (`codesign -dv`) and enforces that signed/notarized installations (`Spine.app` and `H8CWebChat.app`) cannot be silently downgraded to ad-hoc or unsigned bundles during install or update. Verified updates extract with `ditto -x -k --noqtn`, clear `com.apple.quarantine` only after SHA-256 and `codesign --verify --deep --strict` succeed, and preserve managed `~/.local/bin/h8s -> Spine.app/Contents/Resources/bin/h8s` symlinks during `target: "all"` upgrades on macOS. Replaced bundles are unregistered from PlugInKit, relocated into `<H8SCacheDir>/retired-apps/{Spine,H8CWebChat}.app.old.*`, and swept only once `lsof` confirms no `Safari`, `Spine`, `H8CWebChat`, or `SpineWebChatExtension` process maps files inside them (preventing Safari XPC `owned unmapped` Swap leaks); post-update `Spine.app` relaunch waits for the outgoing PID to exit before calling `open <appPath>`.
- **Standalone macOS `H8CWebChat.app` Safari host (`install.go`, `safari_ext.go`, `manager.go`)**: `Spine.app` never embeds a Safari `.appex` and `desktop/scripts/package-macos-app.sh` contains no Xcode/Safari packaging glue. Instead, `Hebi8/h8c-webchat` publishes its own lightweight Developer-ID-signed, notarized `H8CWebChat.app` (`io.github.hebi8.h8c-webchat.app` hosting `Contents/PlugIns/H8CWebChatExtension.appex`, `io.github.hebi8.h8c-webchat.app.Extension`) as `H8CWebChat-<tag>-darwin-<goarch>.zip`. Installing or updating `target: "webchat"` (or `"all"` when `webchat` is installed) on macOS automatically deploys or upgrades `~/Applications/H8CWebChat.app` whenever that archive is published in the release—strictly requiring an Apple Developer ID Application signature even on first install, reading `H8CReleaseVersion` (falling back to `CFBundleShortVersionString`) for accurate pre-release comparisons, surfacing `update_available` in `Status()` when the CLI is already current but `H8CWebChat.app` is missing or lagging, failing closed on signature/checksum/extraction errors, and gracefully skipping CLI-only releases. `InspectSafariExtension` prioritizes `~/Applications/H8CWebChat.app` and `/Applications/H8CWebChat.app` before falling back to legacy `Spine.app`.
- **Service lifecycle, legacy `h8s-web` retirement & Safari `.appex` health (`services.go`, `safari_ext.go`, `safari_prefs_*.go`)**: starts/checks background daemons (`h8c`, optional `h8c-webchat`), initializes `h8s` (`action: "init"` / `"start_service"`), and automatically boots out and archives pre-v0.3.0 `io.github.hebi8.h8s-web` LaunchAgents colliding on `:17880` (`RetireLegacyH8SWebLaunchAgent`). `Spine.app` also skips CLI symlink mutation when launched from ephemeral `/Volumes/...` or `AppTranslocation` paths, surfaces native startup alerts on bind failures, and inspects/syncs macOS Safari `.appex` PlugInKit registration and `SFSafariApplication` preferences (with zero CGO via `purego/objc`).

---

## 6. Zero-Daemon `?preview=1` Offline Preview Contract

To allow UI development, visual review, and automated verification without running `spine`, `h8s`, `h8c`, or `h8c-webchat`, `desktop/web/` supports a pure client-side preview mode activated when `window.location.search` contains `preview=1`:

- **Activation & isolation (`desktop/web/src/preview.ts`, `api.ts`)**:
  - `consumeUrlBootstrapIfPresent()` resolves `true` immediately without reading or writing `localStorage` or touching `window.history`.
  - `requestJSON()` routes every `/api/v1/*` request to an in-memory fixture handler with **zero `fetch()` calls**.
  - `connectLiveSocket()` returns a no-op cleanup with **zero `WebSocket` connections**; `logoutSession()` is a no-op.
- **Sanitized fixture coverage**: serves realistic, strictly fictional English/bilingual fixtures (e.g., `alice`, `node-alpha`, `node-archive`, `repo:acme/sync-bus`, `workspace:general`) spanning all five bone zones (`proposals`, `open_works`, `threads`, `core`, `slot_rules`, `marks`, `trunk_nodes`, `event_notes`, and `h8c` raw sessions/messages), Opening Prism reports, CLI hook state, 4-component stack status, and optional WebChat plugin state.
- **Stateful in-memory mutations**: editing `self.md`/`counterpart.md`, recording rules/notes/handoffs/retractions/proposal verdicts, and running preview `compile`/`sync` mutate the in-memory store and increment `snapshot_rev`; updating accounts/settings/hooks and forgetting an `h8c` session update in-memory state so every workbench interaction can be exercised deterministically offline.
