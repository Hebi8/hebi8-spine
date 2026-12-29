# Desktop Workbench & Stack Manager Guidance (`desktop/`, `desktop/web/`)

Applies to `desktop/` (independent Go module `desktop/go.mod`, `CGO_ENABLED=0`) and `desktop/web/` (React 19 + Vite + Tailwind v4 + TypeScript).

## Module & Security Boundaries

- **Decoupled from root `h8s`**: `desktop/` keeps GUI, WebSocket, and macOS bundle dependencies isolated in `desktop/go.mod` so root `h8s` stays a lean pure-Go kernel.
- **Loopback-only surface (`127.0.0.1:17880`)**: `Spine.app` (`desktop/cmd/spine-desktop`) and headless `spine` CLI (`desktop/cmd/spine`) bind strictly to IPv4 loopback (`VerifyLoopbackListen`), enforce `Host`/`Origin`/`Sec-Fetch-Site` anti-DNS-rebinding and CSRF guards, exchange single-use 60s `#bootstrap=<nonce>` or pairing tokens for Bearer session tokens, and broadcast snapshot/outbox invalidation over authenticated `/api/v1/ws`.
- **Single-writer respect**: `desktop/` NEVER opens `spine.db` for writes. It reads immutable `snapshot.db` + `outbox.jsonl` via `pkg/spine.Reader` and delegates mutations (`core edit`, `record`, `sync`, `compile`, CLI hooks) to the installed `h8s` binary.

## Five-Bone FlightStage Visual & UX Taste

- **Atmosphere**: nocturnal moonlit specimen-vault perceiving live continuity on the other side—organized vertically along the five anatomical bone zones (`0: Crown`, `1: Cervical`, `2: Thoracic`, `3: Lumbar`, `4: Caudal / Raw Archives`).
- **Restraint & signal clarity**: distill the atmosphere strictly into spatial typography, crisp hairline divisions, domain/scope lens illumination, metabolic pulse states (`still | collecting | compiling | growing`), and calm progressive disclosure modals (Opening Prism, Topology, Access).
- **Hard UI redlines**: forbid literal skeuomorphic props, cluttered nested card-in-card boxes, ornamental chrome without live state meaning, or noisy toast spam.

## External 4-Component Stack & macOS Signing Integrity

- **4-component stack boundaries**: `desktop/internal/stack` manages `Spine.app` (`app`), `h8s`, `h8c`, and optional `h8c-webchat` (browser capture sidecar on `127.0.0.1:17890`) via verified GitHub Releases (SHA-256 + version/downgrade guards). Keep `h8c-webchat` strictly optional and decoupled over its CLI/HTTP seam. On macOS, Safari Web Extension (`.appex`) hosting belongs exclusively to `Hebi8/h8c-webchat`'s standalone notarized `H8CWebChat.app` (`io.github.hebi8.h8c-webchat.app`), which `desktop/internal/stack` installs and updates into `~/Applications/H8CWebChat.app` alongside the `h8c-webchat` CLI whenever published in the release; `Spine.app` never embeds a Safari `.appex`.
- **CLI hook & `h8c` skill serialization**: `Bridge.hooksMu` serializes `h8s setup/enable/disable` mutations against best-effort `h8c` skill syncing (`desktop/internal/spine/cli_hooks.go`) across `claude`, `codex`, and `antigravity`.
- **Signed macOS `.app` bundle integrity**: `desktop/internal/stack/codesign.go` verifies Developer ID / notarized signatures for both `Spine.app` and `H8CWebChat.app` before replacing binaries or app bundles and refuses silent ad-hoc signature regressions. Verified updates extract with `ditto --noqtn`, strip `com.apple.quarantine` only after SHA-256 + signature checks succeed, defer retired `.app.old` unlinking (`Spine.app.old.*` and `H8CWebChat.app.old.*`) while Safari/Spine/extension processes hold open handles (`app_lifecycle.go`), retire legacy `io.github.hebi8.h8s-web` LaunchAgents on `:17880`, and keep `desktop/scripts/package-macos-app.sh` and `release-macos.sh` passing `bash -n`.

## Offline `?preview=1` Verification Rule

- Any UI or view-model change in `desktop/web/` MUST remain verifiable with zero local daemon via `npm --prefix desktop/web run dev` at `/?preview=1`.
- `?preview=1` runs 100% client-side through `desktop/web/src/preview.ts` and `api.ts`: sanitized fictional fixtures across all 5 bone zones, stateful in-memory mutations, **zero `localStorage` writes**, and **zero `fetch` or `WebSocket` calls**.

## Step-In Specification Routing

- Desktop architecture, loopback auth/WS, Five-Bone FlightStage & Prism, hook/skill serialization, 4-component stack & signing, and `?preview=1` contract -> [../docs/design/04-desktop-and-stack.md](../docs/design/04-desktop-and-stack.md)
- Underlying `h8s` snapshot, outbox, domain visibility, and CLI contracts -> [../docs/design/03-opening-and-interfaces.md](../docs/design/03-opening-and-interfaces.md)

## Canonical `desktop/` & `desktop/web/` Primitives Map

| Path | Canonical Primitives | Responsibility |
|---|---|---|
| `desktop/internal/config` | `Paths`, `DefaultListen`, `token.go` | XDG paths, `127.0.0.1:17880` default listen, pairing token persistence. |
| `desktop/internal/daemon` | `NewServer`, `VerifyLoopbackListen`, `checkRequestOrigin`, `nonceBook`, `sessionBook`, `wsHub`, `handlers_*.go` | Loopback HTTP/WS server, auth guards, and thin route handlers. |
| `desktop/internal/spine` | `Bridge`, `view.go`, `prism.go`, `cli_hooks.go`, `settings.go`, `accounts.go`, `exec.go` | Read-only `pkg/spine.Reader` views, Opening Prism budget report, serialized CLI hooks + `h8c` skill sync, and `h8s` subprocess bridge. |
| `desktop/internal/h8c` | `Client` (`client.go`) | Pure Unix `control.sock` proxy for status, sessions, messages, search, and forget. |
| `desktop/internal/stack` | `Manager` (`manager.go`, `install.go`, `releases.go`), `app_lifecycle.go`, `safari_ext.go`, `safari_prefs_*.go`, `codesign.go`, `services.go`, `semver.go` | 4-component release check/install, macOS signature verification, legacy `h8s-web` LaunchAgent retirement, deferred `.app.old` cleanup, post-exit relaunch, and Safari `.appex` PlugInKit/preferences health. |
| `desktop/web/src/` | `api.ts`, `apiExt.ts`, `apiHelpers.ts`, `preview.ts`, `types.ts`, `typesExt.ts` | Typed loopback client, URL bootstrap/token helpers, live WS subscriber, and zero-daemon `?preview=1` fixture engine. |
| `desktop/web/src/components/` | `FlightStage/` (`flightModel.ts`, `FlightWorkspace.tsx`, `SpineFlightCanvas.tsx`, `zones/`), `SubjectView/`, `AccessView/`, `ArchivesView/`, `TopologyView/` | Five-Bone FlightStage UI, Opening Prism & Core editor, Stack/Hook/Strategy modals, H8C archive reader, and mesh topology view. |

## Verification & Web Test Discipline

- Run `make desktop-check` (and `make check` before committing).
- Web tests in `desktop/web/tests/*.test.ts` run under `node --experimental-strip-types --test`: keep relative runtime imports suffixed with `.ts`, keep each test file `<= 850` lines, and test behavior/contracts directly—**never** read `desktop/web/src/` files with `readFileSync` inside tests (enforced by `scripts/check-test-health.sh`).
