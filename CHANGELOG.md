# Changelog

All notable changes to `offload-harness` are documented in this file.
Format: [Keep a Changelog](https://keepachangelog.com/en/1.1.0/).
Versioning: [SemVer](https://semver.org/).
Releases before 0.190.0 are archived verbatim under [docs/changelog/](docs/changelog/README.md).

## [Unreleased]

## [0.250.5] - 2026-12-15 - Protect loaded seats on STT/forecast, scope host_ram_blocked, unify GPU arch, and recognize Strata/sd-server

### Fixed - Protect loaded agent seats from STT/forecast eviction, keep host-RAM-blocked nodes open for single-shot lanes, and fix A2 arch + Strata foreign-GPU classification

- **Prevent STT and forecast auto-route from evicting loaded multi-card agent seats.** `internal/sttremote` and `internal/forecastremote` now check `delegate.LocalSeatBusy` (the same `seatguard` and load probe `internal/visionremote` already uses) when `route=auto` and `delegate_remotes` is configured. When loading whisper or forecast locally would evict a loaded vLLM/Strata seat, the call tries an idle fleet remote once before falling back to local, avoiding repeated cold-load evictions during active sessions.
- **Scope `host_ram_blocked` to agent placement instead of node-wide saturation.** `internal/fleetnode` no longer folds `hostRAMBlocked` into `saturation.high`, and `internal/delegate/nodeview.go` no longer forces `SaturationHigh` on cached remote host-RAM blocks, while `delegate.hasRoom` and `whyNoRoom` continue excluding `HostRAMBlocked` nodes from agent placement. Idle nodes whose large cold agent seat exceeds free host RAM remain eligible for single-shot STT, vision, text, forecast, and compose lanes instead of being skipped as queue-full.
- **Scope `visionremote` lease checks to the task's actual seat.** `internal/visionremote` now resolves `ModelPins` against `visionSeatFor(cfg, task)` so OCR pinned to a free card is not treated as leased when only `vision_model`'s cards hold a render lease.
- **Unify `fleet-serve` GPU architecture detection with `hwdetect`.** `gpuArchFromName` now delegates recognized classes (`blackwell`, `ada`, `ampere`, `volta`) to `hwdetect.ArchFromName`, so data-center and workstation Ampere cards (such as NVIDIA A2 and RTX A-series) advertise `gpu_arch: "ampere"` on `/fleet/health` rather than `"nvidia"`.
- **Recognize Strata and `sd-server` in foreign-GPU and backend-chain diagnostics.** Added `strata`, `strata-vision`, `strata-q4-lite`, `sd-server`, `local-offload`, and `local-agent` to `foreignDenylist` in `gpu_foreign.go` (clearing false foreign-GPU warnings during active Strata runs) and added `strata.exe` and `sd.cpp` (`sd-server`, marked non-chat) to `internal/backendchain`.
- **Check.** Verified with `go build ./...`, `go vet ./...`, targeted package tests for the touched packages, and live fleet verification after deployment.

## [0.250.4] - 2026-12-09 - Fix media lease drain, Strata metrics Accept, composite free-card fallback, and queued multicard waiters

### Fix media lease drain, Strata `/metrics` probing, composite free-card fallback, and queued multicard waiter GPU placement

- **Two-stage media lease drain (`internal/pipeline`, `internal/seatdrain`, `internal/mcpserver`)**: Media leases that will unload resident models now acquire with `Draining: true` (cordoning new runs via `BlocksNewRun` while letting already-running multi-step agent contracts and admitted vision calls finish their remaining steps via `seatdrain.ActiveRuns`), then unconditionally clear `Draining: false` with `Clearing` stamped before draining on-engine calls (`seatdrain.OnEngine`). On drain timeout, the media lease releases cleanly without cutting active work. Both agent doors (`agenttask.go` and `mcpserver_agentrun.go`) also re-check the foreign fence before crossing out of `PhaseAdmission`.
- **Strata Prometheus `/metrics` negotiation (`render/gpu-lock.mjs`, `tools/llamaswap`, `internal/pairworkloads`)**: `quiesceLlamaSwap`, `llamaswap.Client.drain`, and `pairworkloads.SeatWatcher` now send `Accept: text/plain; version=0.0.4; charset=utf-8, application/openmetrics-text; version=1.0.0; q=0.5, */*; q=0.1` on `/metrics` so dual-format engines like Strata return Prometheus gauges instead of JSON. `llamaswap.Client.drain` probes `/upstream/<id>/metrics` before falling back to `/api/metrics/activity`, and `pairworkloads.SeatWatcher` now monitors `strata_seats` alongside `vllm_seats`.
- **Composite free-card fallback during card-scoped media renders (`internal/placement`, `internal/delegate`, `internal/pipeline`)**: When a card-scoped media lease holds the home agent seat's cards (e.g. GPUs 1 & 3) and declares host RAM while an active fallback agent layer sits on unheld cards (e.g. `single` on GPU 0), `probeSeatBusy`, `localHostShort`, and `/fleet/health`'s `SeatColdLoadHostRAMBlocked` now evaluate that unheld fallback layer instead of locking the entire composite box out.
- **Queued multicard waiter placement (`internal/pipeline`)**: In `planDynamic`, when free non-display cards alone cannot satisfy a 2+ card request (forcing queueing) and the busy cards alone already cover `needGiB` with `>= 2` cards, the waiter queues behind the busy cards instead of claiming an unrelated free card.

## [0.250.3] - 2026-12-09 - Reuse warm composite sibling seats in local busy probe

### Reuse warm composite sibling seats in local seat busy probe

- **Composite local busy probe (`internal/delegate`)**: When a composite box's home agent or vision seat is unloaded and `seatguard` reports that loading it would evict a declared active sibling layer seat (one `placement.Decide`'s `warmFallback` or `ClassVision` will reuse in place), `probeSeatBusy` now probes that warm sibling directly for its own in-flight/starting state instead of marking the local box occupied.
- **Safety boundaries preserved**: External seats (such as an operator's interactive seat), opt-in or dormant layers, dedicated `ocr_model` seats distinct from `vision_model`, and warm agent siblings that have reached their own `max_inflight` ceiling continue to report as occupied so `route=auto`/`route=spread` spill to idle remotes or wait in line instead of evicting an active seat.

## [0.250.2] - 2026-12-09 - Composite node dynamic placement, idle sibling eviction, and Strata Prometheus metrics

### Run live dynamic placement, idle sibling eviction, and Strata Prometheus metrics on composite nodes

- **Node-side unnamed placement**: Composite nodes now run `placement.Decide` with their own live seat occupancy when executing an unnamed contract (`layer: ""`) with no pre-decided `placed` block, so remote dispatches reuse warm, unsaturated fallback agent seats (`warmFallback`) instead of blindly cold-loading `agent_model`.
- **Composite host-RAM scale-up**: When `SeatColdLoadAdmission` finds host RAM short before cold-loading the home agent seat on a composite box, it unloads any idle (`inflight == 0`) overlapping sibling layer agent seat via llama-swap's per-model unload endpoint so host RAM is freed for scale-up transitions (`single` -> `pair`) without waiting for idle TTL or disturbing active runs.
- **Strata Prometheus `/metrics` negotiation**: `internal/seatload` (`Inflight` and `ReadActivity`) now sends `Accept: text/plain; version=0.0.4` when scraping `/metrics`, so Strata servers (which return JSON by default and vLLM-compatible Prometheus gauges on `Accept: text/plain`) report live in-flight request counts and engine activity fingerprints accurately for drains, `warmFallback`, and liveness monitoring.

## [0.250.1] - 2026-12-09 - Preserve dynamic home-layer placement on remote composite dispatches and recover stale WinGet ffmpeg paths

### Fixed - recover stale WinGet ffmpeg/ffprobe paths across transcribe, video watching, media ops, and doctor

- **What it does.** `internal/mediaops.ResolveBinary` now recovers stale Windows WinGet binary paths (`WinGet/Links`, `WinGet/Packages`, `WinGet/Portable`) by falling back to the binary name on `PATH` and, when a long-running process inherited a pre-upgrade `PATH`, to the newest matching binary under that WinGet root's `Packages`/`Portable` tree. Arbitrary missing non-WinGet paths still fail loudly as `BOUND-BUT-MISSING` / `ErrFFmpegUnavailable`.
- **Unified resolution.** `internal/audioio` (`ConvertToWav16k`, `ConvertToOpus16k`), `internal/videoio` (`Duration`, `SampleFrames`, `SampleFramesWindow`), `internal/pipeline` (`compose_video`), `acceptance`, and `render/audio-qa.mjs` now resolve `ffmpeg_path` through the shared resolver instead of executing the raw config string directly; `videoio.Duration` also falls back to `ffprobe` on `PATH` when no sibling exists beside a resolved `ffmpeg`. `mediacap` (`doctor`) surfaces a hint when a route recovered from a stale WinGet path.
- **Why.** On Windows, upgrading `Gyan.FFmpeg` via WinGet can empty `WinGet/Links` or rotate versioned `WinGet/Packages` folders while moving the active binaries on `PATH`, which broke local `offload_transcribe`, `offload_video_watch`, `offload_video_describe`, `offload_media`, and `compose_video` whenever `config.json` still pointed at the old WinGet path.
- **Check.** Verified locally with `go build ./...`, `go vet ./...`, package tests, `node --test render/audio-qa.test.mjs`, and a live `local-offload doctor`, local transcription, and local video probe/watch against a config pointing at an empty `WinGet/Links` folder.

### Preserve dynamic home-layer placement on remote composite dispatches

- **Remote dynamic multi-seat routing**: When a caller submits an unnamed contract (`layer: ""`) and remote placement selects a composite node's default home agent seat, the delegator no longer stamps `dispatched.Layer` onto the wire as an explicit layer pin, allowing the remote node to evaluate its own live occupancy (`warmFallback`, heavy utility conflicts, and live card leases) while keeping explicit layer requests, non-agent (`long`) routes, and non-home fallbacks pinned.

## [0.250.0] - 2026-12-09 - Multi-seat fleet host-RAM health, dynamic OCR reuse, and measured Ampere Strata profiles

### Multi-seat fleet health, dynamic OCR reuse, and measured Ampere Strata fits

- **Multi-seat fleet health host-RAM check**: `fleet-serve` no longer sets `host_ram_blocked: true` when a composite node's home agent seat is unloaded but a non-dormant, non-opt-in fallback layer agent seat is already loaded or starting (`warmFallback` can serve immediately with zero cold-load RAM cost).
- **Dynamic OCR seat reuse**: When a composite node has multiple vision layers and no dedicated `ocr_model`, `ocr` now follows `placement.ClassVision` so it reuses an already-warm vision/agent seat instead of forcing a cold swap.
- **Measured `ampere-2x16` and `ampere-16` Strata profiles**: Updated `setup/templates/profiles.json` and generated tier docs with live Linux CUDA 13 2x A2 (`GSQ-RCO-IQ3_S`, 262k x batch 2, 41.9-53.6 tok/s decode, 98.4-99.8% hit rate, 15.7 GiB host RAM, 2.21 s CPU vision JSON) and single-A2 (`GSQ-RCO-IQ3_XXS`, 131k x batch 2, 41.1-56.4 tok/s decode, 696 tok/s prefill) measurements.

## [0.249.0] - 2026-12-08 - Strata native vision and dynamic multi-seat routing

### Added - Strata native vision and dynamic multi-tier placement

- **Strata native vision (`internal/strataseat`, `internal/pipeline`, `internal/tierdocs`):**
  - Added `vision_mmproj`, `vision_gpu`, `vision_max_tokens`, and `vision_threads` fields to `strataseat.Spec`, emitting `--vision` and the `vision` (`strata-vision`) runner block in rendered Strata run configs and surfacing vision mode in generated tier docs.
  - Wired `response_format` JSON schema structured output on Strata vision calls (`assess_image`) and `structured_outputs.json` on vLLM vision calls, matching the text path.
- **Dynamic multi-tier placement (`internal/placement`, `internal/pipeline`):**
  - Extended Row 5 (`placement.Decide`) with Row 5d dynamic multi-tier rules: when the home agent seat is cold and the caller did not pin a layer, avoids evicting active heavy utility seats (`footprint_gib >= 4`, e.g. single-card OCR) by routing to a non-colliding free fallback layer, and reuses an already-warm unsaturated fallback agent seat until saturated (scaling up to home once full).
  - Enabled explicit `layer: "single"` routing (Row 4b) whenever `single`'s agent seat declares `max_inflight > 0` while preserving council R2 deferral for documentary single-layer identities (`max_inflight == 0`).
  - Extended `ClassVision` and `pipeline.resolveVisionRoute` so composite boxes with two or more active vision-capable layers dynamically pick any already-loaded vision/agent seat on free cards (zero cold swap, zero eviction), falling back to the highest-priority free layer without lease or heavy-seat conflict.
- **Tier profiles & docs (`setup/templates/profiles.json`, `docs/tiers/`, `docs/systems/`):**
  - Enabled CPU Strata native vision (`mmproj-BF16.gguf`) and `Q8_0` PLE tables (`--ple-io mmap`) across Blackwell and Ampere Strata profiles with measured multi-seat notes, regenerated `docs/tiers/*.md`, and updated `docs/systems/composite-tier.md` and `docs/systems/offload-pipeline.md`.

## [0.248.0] - 2026-12-08 - First-class Strata inference engine support and Qwen4-35B-A3B across Qwen3 27B tiers

### Added - First-class Strata inference engine and Qwen4-35B-A3B agent seats

- **First-class Strata engine support (`internal/strataseat`, `internal/update`, `internal/backendchain`, `internal/servingtmpl`, `internal/tierseed`, `internal/tierdocs`, `internal/seatguard`, `internal/llamaclient`, `internal/pipeline`, `install_strataseat.go`, `install_render.go`, `install_cmd.go`, `audit_config.go`, `doctor_backends.go`, `setup/floors.json`, `setup/install.sh`):**
  - Added `strata` as a first-class updater component (`Niko1221/Strata`) pairing `strata-control` and `strata-q4-lite` release archives with SHA-256 verification (`sha256sums.txt`), bundled Python version probing, and offline `strata-q4-lite --features` self-checks, plus a minimum floor entry in `setup/floors.json`.
  - Added `internal/strataseat` (`Spec`, `Runtime`, `Detect`, `RunConfig`, `Artifacts`, `Entry`, `Bindings`, `FallbackBindings`) and `local-offload install strata-seat` to render Strata JSON run configs (`strata-<id>.json`) and native foreground `llama-swap` entries (zero WSL2 wrapper required on Windows or Linux) with `STRATA_ALLOWED_HOSTS=*`, GPU UUID passthrough, and INV-2 `ttl: 300`.
  - Extended `internal/backendchain` (`strata > vllm > llama.cpp`), `internal/seatguard` (cascade eviction protection for `strata_seats`), `internal/llamaclient` (`WithResponseFormatSchema`), and `internal/pipeline` (alias-resolved `isStrataSeat` sending OpenAI `response_format` JSON schema with thinking disabled while preserving llama.cpp GBNF grammar and vLLM `structured_outputs` paths).
  - Extended `internal/servingtmpl`, `internal/tierseed`, `internal/tierdocs`, `audit-config`, `doctor`, and `setup/install.sh` so `strata_seat` takes priority over `vllm_seat` and llama.cpp fallback when installed, keeps `vllm_seat` intact as a non-colliding alternative `(sagt | vagt)` (ADR 0048), and renders tier docs and provenance cleanly.
- **Qwen4-35B-A3B wired across all Qwen3 27B tiers (`setup/templates/profiles.json`, `docs/tiers/`):**
  - Declared `strata_seat` (`qwen4-35b-a3b-strata`) on all eight tiers that previously served Qwen3.8-27B: `blackwell-2x16`, `blackwell-3x16`, `blackwell-4x16` (`UD-Q4_K_XL`, `--layer-split auto --trim-stage-weights`, 262K int8 KV, `--batch 4`, native `blk.40` MTP drafter; measured on a 2x16 GB Blackwell pair at ~78 tok/s solo decode / ~819 tok/s prefill), `blackwell-16` and `ampere-16` (`GSQ-RCO-IQ3_XXS`, 131K int8 KV), `ampere-2x16` (`GSQ-RCO-IQ3_S`, `--layer-split auto`, 131K int8 KV), and `blackwell-48` and `blackwell-72` (`Ultra` `.strata` pack on `strata-q4-lite`, 262K int8 KV).

## [0.247.0] - 2026-12-07 - Audit hardening, stability, performance, CI coverage, and consolidation

### Changed - CI hardening, installer polish, and repository hygiene (Audit Wave 5)

- **CI coverage (`.github/workflows/ci.yml`):** Add a parallel `go-race` job running `go test -race` across concurrency-critical packages (`cmd/local-agent`, `agent`, `displaywatch`, `fleetnode`, `gpulease`, `llamaclient`, `mcpserver`, `netguard`, `nodeswap`, `pairworkloads`, `placement`, `sandbox`, `seatguard`, `seatinflight`, `seatproxy`, `seatwait`, `update`), a `python-and-shell` job wiring all 5 stdlib Python suites (`setup/browse`, `accelerators/rknpu`, `accelerators/coral`, `render/comfyui-ext`) plus `setup/install.tests.sh` and vLLM seat launcher shell tests, and widen `installer-windows` to run Windows Go packages, all 9 PowerShell installer/selftest suites, and `node --test render/*.test.mjs`.
- **Render deadline test harness (`render/igpu-qa.mjs`, `render/testdata/clock-preload.cjs`, `render/igpu-deadline.test.mjs`):** Pass `timeout` / `killSignal` into `defaultRunAsync` and record async `ffmpeg`/`ffprobe` spawns so `igpu-deadline.test.mjs` passes on hosts with `ffmpeg` installed.
- **Installer and selftest hardening (`setup/selftest.ps1`, `setup/install.sh`, `setup/install.ps1`, `setup/tests/install-cuda-build.test.ps1`):** Fail the selftest verdict when the executed media reference render fails and degrade to `warn` when any executed H3 canary fails; use `CommandLineToArgvW`-safe quoting and recursive descendant process-tree teardown in `selftest.ps1`; write `config.json` atomically under `umask 077` and pass systemd `ExecStart` values via escaped `Environment=` variables in `install.sh`; add a 180s BITS stall timeout, scoped per-job BITS cleanup, `dist.integrity` lockfile verification for `hyperframes`, and atomic `config.json` writes in `install.ps1`; fix two stale prose assertions in `install-cuda-build.test.ps1`.
- **Scripts and `.gitignore` (`scripts/check-deletions.sh`, `scripts/openwebui-stack.sh`, `scripts/offload-dream.ps1`, `scripts/seat-contention-probe.ps1`, `scripts/seat-saturate.ps1`, `.gitignore`):** Handle filenames containing spaces in `check-deletions.sh` (with regression test in `check_deletions_test.go`), isolate `GITHUB_TOKEN` sourcing in `openwebui-stack.sh` and default `BIN` relative to the repo root, make `offload-dream.ps1` config/marker writes atomic UTF-8 without BOM, default probe script outputs to `$env:TEMP`, and ignore `/hyperframes/` and `/hyperframes-versions/`.

### Fixed - GPU lease enforcement, display invariants, and dynamic media placement hotfixes

- **Seat proxy lease enforcement (`internal/seatproxy`, `seatproxy_cmd.go`):** Reject non-canonical request paths (`//`, dot segments, backslashes, encoded path separators) and duplicate or case-variant `"model"` keys (closing the JSON parser differential with upstream llama-swap), switch mutating and unknown routes from a fail-open denylist to an explicit read-only/unload allowlist, register proxied requests in `seatinflight` with a post-registration race recheck, enforce loopback binding (`netguard.Validate`) unless `--listen-trusted-network` is set, and refuse broken or missing explicit config files at startup.
- **GPU lease fencing and epoch lock (`internal/gpulease`, `gpu_reserve_displaygate.go`, `internal/config`):** Read the monotonic fencing counter through `readSharedFile` and floor `bumpEpochLocked` above any live lease or heartbeat epoch on disk so Windows post-rename `ENOENT` flickers cannot reset epochs to 1; back `withEpochLock` with OS advisory file locks (`LockFileEx`/`flock`) and retried cleanup while retrying transient lock contention inside `Acquire`; wrap whole-node `Lease.Release` under `withEpochLock` and reset `done` on release error; fail closed in `acquireNamedCards` when the card table is unreadable; and move `fleet_queue_holder` URL validation into `config.load` so `loadArmed` always arms the GPU load gate and lease defaults.
- **vLLM seat scripts (`setup/templates/vllm-seat/`):** Point `seat_fg.sh`'s `check_gpu_lease` at card-scoped v2 lease records (`lease/e/*.json`) and heartbeats (`lease/hb.<epoch>`), resolve `/usr/lib/wsl/lib/nvidia-smi` consistently in both `seat_fg.sh` and `seat_stop.sh`, anchor `seat_stop.sh`'s engine port match, and make `seat-cmdstop.ps1` wait until the stop task finishes running before exiting `0`.
- **Delegate remote host-RAM breaker (`internal/delegate`):** Trigger the per-node firm cooldown and cross-call block whenever a remote returns a `HostRAMDefer` via `state == "done"` (respecting ADR 0064), and classify host-RAM-blocked rosters as `DeferClassCapacity` in `noEligibleRemoteAmong` instead of emitting a bogus config-disagreement alarm.
- **Dynamic 1..N GPU media placement & `--ltx-keep-resident` (`internal/pipeline`, `render/`):** Enforce Law L6 `GrantCheck`, display busy state, `gpu_display_cap_pct: 0`, and `DisplayFloorGiB` on dynamic plans touching the display card, re-plan on claim collisions, read `params["images"]` and `megapixels` for edit sizing, and match `RAM` vs `RAMPair` to the resolved card count. Fix `checkComfyDevices` on 3+-card storage-first launches, stop `planImageMulticard` from assigning wildcard `*` or `vaeDevice` to the display card, guard `resolveDynamicCards` on single-compute + display sets, populate `loraLoader` and guard `dual: true` in `dynamicRecipe`, forward `canvas` and `--display-gb` through image/edit/batch runners, avoid port/key collisions on 3+-card/6+-card sets, and wire `--ltx-keep-resident` end-to-end without disabling `COMFY_IDLE_EXIT_SEC` or duplicating the resident Gemma text encoder.

### Performance & Resource Optimizations (Audit Wave 4)

- **HTTP transport pooling & proxy stripping (`netguard`, `llamaclient`, `fleetnode`, `nimclient`, sibling probes)**:
  - Made `netguard.SafeTransport(nil)` and `netguard.PublicTransport(nil)` return shared process-wide transport singletons and added `netguard.NoProxyTransport()`, preserving keep-alive reuse and eliminating per-call transport/idle-goroutine leaks across `swapclient`, `fleetnode/ingress`, `research/fetch`, `nimclient`, `pairworkloads/relay`, and `llamaclient`.
  - Wired `netguard.SafeTransport(nil)` or `netguard.NoProxyTransport()` across sibling HTTP clients (`modelaffinity/upstream`, `seatguard`, `gpu_drain`, `pairworkloads`, `displaywatch`, `nodeswap`, `placement`, `sttclient`, `ttsclient`).
  - Added zero-allocation `llamaclient.StreamRefusedAt` lookup so `pipeline.streamRefusedNote` no longer constructs HTTP clients/transports per check, and reused the guarded lane probe client in `probeLane`.
- **Fine-grained locking & atomic lane resolution (`placement`, `llamaclient`, `pairworkloads`, `delegate`)**:
  - Split `placement.Snapshot` locking by subsystem (`gpuMu`/`ramMu`/`presMu`/`seatMu`) with singleflight dedup so slow `nvidia-smi` or seat probes never block unrelated readers.
  - Added atomic `llamaclient.FleetLaneResolver` + `WithLaneResolve` (fixing 30 s TTL-boundary splits between residency and route) and singleflight probe dedup in `LocalSwapBusy`.
  - Moved `pairworkloads` seat-load and identity fallback HTTP probes outside state mutexes.
  - Added singleflight deduplication and monotonic snapshot publishing to `delegate.runner.fetchViewsDetailedSince`, preserving in-flight `noteDispatched` deltas.
- **Faster status & non-mutating `/fleet/health` (`mcpserver`, `fleetnode`, `gpulease`)**:
  - Parallelized independent blocks in `offload_status` (`all` and `brief`) while preserving deterministic output structure.
  - Made `/fleet/health` lease standing read-only (`gpulease.StandingAllReadOnly`) with a background observer ticking orphan markers, added warm fast-paths (`lastKnown.readCached`) and TTL caching for `HostRAMBlock`/`EditRecipes`, and consolidated 8 `Jobs` RLock reads into a single `Jobs.healthSnapshot`.
- **O(N) compaction, streaming, config load & early profile validation (`agent`, `config`, `llamaclient`, `mcpserver`)**:
  - Switched `agent.compact` rungs to incremental token tracking and `decodeSSE` tool-call arg assembly to `strings.Builder`.
  - Cached `config.knownConfigKeys` via `sync.Once` and decoded raw config keys in a single pass; moved `llamaclient.sendWithSeatWait` `done()` cleanup per retry iteration; moved `agent.LookupProfile` validation before GPU cordon/cold-load in `handleAgentRun`.
- **Subprocess bounds, response caps, ComfyUI multicard & iGPU renderers (`gpuprobe`, `gpu_foreign`, `ttsclient`, `sttclient`, `llamaclient`, `render/`)**:
  - Added 10 s timeout to `gpuprobe.NvidiaSmiRunner`, child timeout context to `foreignGPUHolders`, unique `.part` staging / case-insensitive content-type / body size caps in `ttsclient`, `sttclient`, and `llamaclient`.
  - Hardened `offload_multicard` with transactional monkey-patch rollback, direct cross-card VAE replica cloning (avoiding primary-card VRAM doubling), `try...except` router `memo` cleanup, full mmap cleanup, cancellable touch-ahead threads, `**kwargs` wrappers, and MRO `__slots__`/`__dict__` traversal.
  - Added `leaseBeat` heartbeats across `igpu-engine.mjs` and `sdcpp-generate.mjs` and non-blocking async helpers under active GPU leases in `sdcpp-animate.mjs`, `wan-multicard.mjs`, `comfy-video.mjs`, and `comfy-lifecycle.mjs`.

### Changed - Structural consolidation and god-file decomposition (Audit Wave 6)

- **Shared fleet remote client (`internal/fleetclient`, `internal/*remote`):** Extract `internal/fleetclient` (`NewHTTPClient`, `ApplyAuth`, `TruncateBody`, `GetJSON`, `CleanMediaName`, `MediaURL`, `DownloadFile`) and wire `accelremote`, `composeremote`, `forecastremote`, `sttremote`, `textremote`, and `visionremote` through it, closing unbounded `/fleet/media/` downloads and deterministic `.part` collisions in `composeremote` (with transient Windows rename retry) and missing `url.PathEscape` / `..` guards in `sttremote`.
- **Unified `CUDA_VISIBLE_DEVICES` parser and serving-config audit fixes (`internal/servingcfg`, `internal/servingtmpl`):** Export quote-aware, last-wins `servingcfg.ExtractCUDAVisibleDevices` and route `servingcfg.pinOf`, `servingtmpl.pinOf`, and `servingtmpl.cudaDevicesOf` through it (fixing first-wins and quoted multi-GPU pin parsing); extend `servingtmpl.Audit` to catch `-ngl=0`, `LLAMA_ARG_N_GPU_LAYERS=0`, and `routing.router.settings.groups` persistence; sort `servingtmpl.Render` token replacements deterministically and stop rejecting valid user-supplied paths containing `__UPPER__`.
- **Shared `nvidia-smi` resolution (`internal/gpuprobe`, `internal/gpuactivity`):** Export `gpuprobe.NvidiaSmiPath()` and route `gpuactivity`'s default runner through it so Windows service/task principals inherit the `C:\Windows\System32\nvidia-smi.exe` fallback.
- **Cross-platform ESM entrypoint helper (`render/is-main.mjs`, `render/*.mjs`):** Add `isMainModule(metaUrl)` using `realpathSync` and Windows case folding, and wire all 16 `render/*.mjs` CLI entrypoints (keeping `templates-catalog.mjs` and `template-to-graph.mjs` self-contained with `node:`-only builtins).
- **Cohesive god-file decomposition (`internal/config`, `internal/fleetnode`, `internal/pipeline`, `internal/agent`, `internal/mcpserver`):** Split `config.go` (`config_bindings.go`, `config_lanes.go`), `fleetnode/server.go` (`health.go`, `admit.go`), `pipeline/agenttask.go` (`agenttask_repack.go`), `agent/loop.go` (`loop_dispatch.go`), and `mcpserver/mcpserver_agentrun.go` (`mcpserver_browse_nim.go`) into focused same-package files with zero public API changes.

### Security - Agent media confinement, updater, netguard, sandbox, and sidecar hardening

- **In-loop media, NPU, and path confinement:** Unified worktree path guards (`internal/agent/pathguard.go`) enforcing `os.Root`, symlink-target confinement, `.git` protection, Windows 8.3 short-name rejection, and trailing-dot hostname normalization across media/NPU/accelerator tools, `edit_file`/`write_file`, `grep_files`, `github_api`/`github_upload_file`, and audit/trace/checkpoint outside-worktree checks. Confined file-writing NPU tools (`depth`, `enhance_low_light`, `segment`, `semantic_segment`) behind `AllowWrite` and `ActWrite`; bounded image/edit/grep/PNG inflation reads and rejected UNC image paths.
- **Prompt fencing & research safety:** Nonce-fenced workspace memory (`AGENT.md`, recall, `.agent/plan.md`) and `github_api` responses, bounded `update_plan` writes, kept untrusted HTML `<title>` out of trusted research `Goal`, and added untrusted framing to early-return research deferrals; hardened `writedoor` against newline-bearing filenames, oversize snapshots, and binary diffs.
- **Updater (`internal/update`) & network guards (`internal/netguard`, `internal/nimclient`):** Switched archive extraction to `os.OpenRoot` with decompression/entry caps and symlink/hardlink refusal, validated download asset names, replaced shell `mklink` and `systemctl` interpolation with safe argv/PowerShell env invocation, failed closed on checksum and multi-asset attestation verification, switched update locks to OS advisory locking, wired `SIGTERM` into `update`, rejected zoned IPv6 and fixed `PublicDialControl` installation in `netguard`, and disabled redirects and ambient proxies for self-hosted `nimclient` bases.
- **Sandboxes (`internal/sandbox`):** Protected `<worktree>/.git` at Medium integrity on Windows with reference-counted per-directory SACL restoration, limited inherited child handles via `PROC_THREAD_ATTRIBUTE_HANDLE_LIST`, and bounded captured child stdout/stderr on both Windows and Linux.
- **Browse & accelerator sidecars (`setup/browse/runner.py`, `accelerators/*`):** Redacted URL userinfo/fragments and JSON payloads prior to truncation with regex fallback, blocked loopback/private/metadata SSRF when `allow_hosts` is empty, gated `Page.navigate`, dangerous link schemes, ancestor button labels, and Enter-key form submission, and wired `SIGTERM`/`SIGINT` cleanup; hardened accelerator HTTP servers with body caps, read timeouts, CSRF/Origin/Host checks, `AF_INET6`/signal handling, safe `zero_shot` template substitution, atomic PNG writes, pre-replace digest verification in `axera/fetch_models.py`, lock-checked `rkllm_server` shutdown, and Coral idle-clock isolation from `/health`.

### Fixed - Audit Wave 3: Concurrency, Stability & Resource Safety

- **Agent loop, CLI & pipelines:** Isolated per-run prefill timing samples in `internal/agent` (eliminating a shared-slice data race and leak across concurrent runs), made window refresh and context sizing race-free, guarded tool panics with recovery, fixed legacy compaction so assistant/tool turns are never orphaned across the recent-turn boundary, made `TokenCalibrator` concurrency-safe, unblocked `kvToolWaitEnd` on context cancellation, drained non-200 HTTP bodies in window probes, checked `update_plan` against denied-tool rules, bounded `local-agent serve` concurrency/body size/read deadlines with graceful `SIGTERM` shutdown, derived CLI flag handling dynamically, accounted for seat-line wait time in pipeline admission budgets, handled cancellation cleanly in video-watch, bounded `judge` embedding responses and duplicate indices, filtered malformed router weights while preserving empty models, fixed `reviewlane` JSON line scanning, cancelled stuck MCP progress pings on stop, and added a timeout to Linux user-namespace probing.
- **Fleet node, control plane & Windows interop:** Eliminated Go pointers holding foreign virtual addresses in Windows PEB command-line inspection with odd-length UTF-16LE guards, hardened Windows PDH VRAM reads (`PDH_MORE_DATA` retries, null/status checks, multi-engine PID aggregation), reaped killed child handles in Windows Job setup failures, recovered worker panics and stamped `finishedAt` on drain in `fleetnode.Jobs`, prevented `/fleet/media` directory listings and stripped `EditRecipes` from unauthenticated health payloads, serialized pulled-job admission with `cardAdmitMu` and settled on a fresh shutdown-safe context, added upload concurrency caps and early size rejection to `/fleet/compose-project`, fixed data races and reused the llama-swap client in reclaim tracking, added `SIGTERM` and graceful shutdown timeouts across `fleet-serve`/`fleet-ui`, skipped local roster checks in `doctor` for delegation-only clients with a fresh timeout context, checked request-construction errors and canonicalized aliases in `gpu_drain` and `displaywatch`, fixed `seatguard` config cache poisoning and deterministic map iteration, fixed Prometheus timestamp and quoted-label parsing in `seatload.ParseInflight`, added context cancellation, actual executable hashing, generation rollback hashing, and bounded tar extraction in `nodeswap`, migrated Windows state readers to `FILE_SHARE_DELETE`-safe reads, fixed `seatwait` concurrent sleeper tracking, rune-safe `RelayJobID` truncation, `vllmseat` token regex/quoting, and `mediaremote` permanent hardware/release refusal classification.
- **Renderers, ComfyUI idle pack & OpenCode plugin:** Eliminated stdout pipe deadlocks in `render/manifest-satisfy.mjs` with subprocess timeouts, HTTPS downgrade checks, and unique download staging names; fixed signal cleanup races, empty v2 lease device fencing, and URL encoding in `render/gpu-lock.mjs`; guarded `comfy-packs-update.mjs` undo paths against concurrent signal teardown; switched ComfyUI teardown to process-tree kills with stale marker cleanup and isolated env handling; registered `offload_idle` holds before HTTP 200 under `_holds_lock`; bounded CLI submission timeouts in `comfy-submit.mjs`, trailing EOF silence and `maxBuffer` in `audio-qa.mjs`, ring-buffered logs and `SIGBREAK` in `igpu-engine.mjs`, signal tree-kills and stale work-dir sweeps in `compose-hyperframes.mjs`, prototype-safe method lookup in `sdcpp-upscale.mjs`, path-traversal and YAML quote handling in `templates-catalog.mjs`, and defensive option/output guards in `integrations/opencode`.

## [0.246.0] - 2026-12-04 - Fleet Host-RAM Gate, 3-Card Storage-First Launch Fix, and Direct-JSON Agent Fast Path

### Fixed
- Fixed 3..N-card `storage-first` dynamic ComfyUI launches (`render/wan-multicard.mjs`): `multicardLaunch` and `multicardInstanceKey` now emit every card in `pairCards(pair, order)` instead of truncating to 2 cards, preventing `VAELoaderMultiGPU` HTTP 400 validation errors on `cuda:2..N` during 3-card `auto` image and edit runs.
- Accounted for `OffloadFreeAfterEncode` non-overlapping text-encoder VRAM on `image` and `edit` routes in `internal/pipeline/mediadynamic.go` so 2-card recipes fit 2 cards cleanly at standard resolutions while larger canvases and heavier weights still scale dynamically across 3..N cards.
- Added a read-only cold-seat host-RAM/commit health gate (`host_ram_blocked` / `host_ram_block_reason`) to `/fleet/health` (`internal/fleetnode/server.go`, `internal/pipeline/seathostram.go`) folding into saturation `refusing`, plus remote eligibility exclusion and a firm cross-call cooldown on remote `host RAM` deferrals (`internal/delegate/{nodeview.go,gate.go,run_placements.go}`) so delegators never repeatedly hammer a RAM-constrained peer.

### Changed
- Added `Loop.WithSystemSuffix` (`internal/agent/loop.go`) and a concise direct-JSON output schema field/type directive on schema-backed agent contracts (`internal/pipeline/agenttask.go`) so capable seats emit schema-valid JSON directly on their final turn (`directStructuredNoted`), avoiding unnecessary structured repack round-trips.
- Memoized HTTP 404 responses on `/props` per `(base, model)` for 10 minutes (`internal/agent/{props.go,window.go}`) so vLLM seats bypass repeated llama.cpp `/props` probes and query `/v1/models` directly.

## [0.245.0] - 2026-12-02 - release: 0.245.0 — dynamic VRAM-driven 1..N GPU media placement (auto)

### Added
- Dynamic VRAM-driven media placement (`placement: "auto"`) across all media lanes (`image`, `edit`, `video`, `music`, `animate`) in both the Go lease planner (`internal/pipeline/mediadynamic.go`) and JS ComfyUI runners (`render/multicard-image.mjs`, `render/wan-multicard.mjs`, `render/multicard-recipes.mjs`).
- Automatically sizes card count (`1..N`, removing fixed 2-card and 4-card ceilings) from actual on-disk model weights and requested resolution/frames/references, prioritizes free non-display GPUs to avoid evicting active seats, optionally includes an idle display card strictly capped at `<= gpu_display_cap_pct` when away, unlocks `bf16` LTX-2.5 and uncatalogued models on multi-card rigs, dynamically scales image/edit activations instead of refusing on static pixel caps, and falls back smoothly to single-card execution on 1-GPU hosts.

## [0.244.0] - 2026-12-02 - release: v0.244.0

### Changed
- Consolidated llama-swap YAML parsing and macro expansion into a single shared leaf parser (`internal/servingcfg.ParseSwapYAML`, `MacroTable`, `ExpandMacros`) used across `servingcfg`, `seatguard`, `update`, `servingtmpl`, and `install render`.
- Added opt-in `--ltx-keep-resident` for 3+ card LTX-2.5 multicard renders (`render/wan-multicard.mjs`, `render/wf-ltx25-i2v.mjs`, `render/comfy-video.mjs`) to keep the 20.1 GiB DiT and 14.3 GiB text encoder co-resident across consecutive clips when combined card VRAM fits without host RAM spill (bounded by `COMFY_IDLE_FREE_SEC=300`).

### Removed
- Removed the parked `compaction-eval contextbench` benchmark subcommand and its 24 files (`compaction_contextbench*.go`, `internal/compeval/contextbench_*.go`, `scripts/contextbench_parity_regen.py`), retaining the active trace PII redactor and self-test primitives in `internal/compeval`.

## [0.243.0] - 2026-12-01 - Hard GPU lease enforcement, fleet scope hardening, and documentation reset

### Docs - Full documentation reset and ADR status alignment (Wave 4B)

- Replace the legacy README landing page with a concise front door centered on the **agent seat**, multimodal/media generation, and hardware accelerators (including `axera-ax650` and `blackwell-4x16`), moving the full CLI/MCP/config/serving reference into `docs/REFERENCE.md` and adding `SECURITY.md` (superseding PR #747 while preserving all post-Nov-4 updates in `docs/README.md` and `docs/systems/mcp-server.md`).
- Update `AGENTS.md`, `CLAUDE.md`, `CONTRIBUTING.md`, `docs/REFERENCE.md`, and `docs/systems/composite-tier.md` to reflect that the Gemma-4 text cascade is retired as the primary offload lane in favor of the agent seat, document `blackwell-4x16` and `local-offload seat-proxy`, refresh verified tier profile counts (20 profiles; `q8_0` KV on 13 of 20), and align the testing rule with minimal earned testing.
- Promote 11 shipped ADRs (`0059`, `0080`, `0082`, `0083`, `0085`, `0087`, `0088`, `0090`, `0098`, `0100`, `0101`) from `Proposed` to `Accepted` in frontmatter and `docs/architecture/decisions/README.md` (leaving un-adopted `0089` Strata `Proposed`).

### Fixed - end-to-end GPU lease enforcement across admission, external callers, and vLLM seat launch

- **Atomic clearing stamp and in-flight join fence.** Added `gpulease.Options.Clearing` so media leases stamp `Meta.Clearing` atomically at record creation (closing the post-acquire `Restamp` race window). Updated `modelaffinity.gate.tryJoin` to refuse joining an in-flight batch of a resident model currently named in a blocking lease's `Clearing` list so callers queue behind the lease instead of stalling model drain.
- **vLLM seat launcher hardening.** Hardened `setup/templates/vllm-seat/seat_fg.sh` and `seat_stop.sh` with a per-port `flock` launch mutex, a launch-time GPU lease check (before starting `lmcache-mp` and again before `exec vllm serve`, respecting `GPU_LEASE_EPOCH` and card-scoped lease UUIDs), and transient `systemd-run --scope` cgroup containment (`vllm-seat-$PORT.scope`) so `seat_stop.sh` reaps the engine and worker tree atomically.

### Added - lease-enforcing reverse proxy fronting llama-swap (`local-offload seat-proxy`)

- **External caller protection.** Added `internal/seatproxy` and the `local-offload seat-proxy` CLI subcommand to front `llama-swap` (`:11436` to upstream). Read-only endpoints (`/running`, `/health`, `/v1/models`, `/metrics`, `/ui`, `/logs`) and models pinned to unleased cards pass through with zero delay, while model-loading routes queue behind blocking GPU leases (honoring `X-Offload-Lease-Epoch`) and return HTTP 503 with `Retry-After` and an OpenAI-formatted JSON error if the wait expires.
- **Check.** Verified locally across `internal/gpulease`, `internal/modelaffinity`, `internal/seatproxy`, `internal/vllmseat`, `internal/pipeline`, `TestUpstreamURLsAreBuiltOnlyBehindTheFence`, `TestModelDispatchedRoutesAreBuiltOnlyBehindAGate`, and the keyed leak gate.

### Security - enforce caller scope on all fleet work doors and check bearer auth before feature toggles

- **Caller-scope containment.** Wired `Server.admitsScope` (`fleet_admit_scopes`) across all five previously bypassed fleet work/data endpoints: `POST /fleet/compose-project`, `POST /fleet/media-job`, `POST /fleet/kvslot/save`, `POST /fleet/kvslot/restore`, and `POST /fleet/queue/submit` (via optional `fleetqueue.WithSubmitGuard`). Every remote client already sends `X-Offload-Scope` via `pairworkloads.WireHeadersFor`, so admitted callers are unaffected while disallowed or missing scopes on scoped nodes receive 403 `scope_not_admitted`.
- **Auth before feature-toggle ordering.** `handleComposeProject` and `handleMediaJob` now verify the bearer token before checking opt-in door flags when `fleet_auth_token` is configured, answering 401 instead of 403 to unauthenticated callers so closed doors do not leak configuration state.
- **Test isolation.** Added fail-closed `TestMain` state, data-home, and config isolation to `internal/fleetnode` (`stateisolation_test.go`), matching `internal/mcpserver` and `internal/delegate` so fleet node tests never read or write the live host's state directory.
- **Check.** Verified locally across `internal/fleetnode`, `internal/fleetqueue`, `internal/mcpserver`, `route_table_test.go`, and the keyed leak gate.

## [0.242.0] - 2026-12-01 - blackwell-4x16 tier, core delegation and scope fixes, multi-GPU media reliability, and served-window discovery

### Added - The two-card Ampere tier seeds its media bindings, and a video family entry keeps the machine's upscaler

- **What it does.** `ampere-2x16` now seeds the image, edit, inpaint, upscale, animate, video and music bindings its reference box runs,
  every GPU route on the card-only placement (`multicard`, with `gpu_card_scoped_leases` on and ComfyUI started `--gpu-only` with dynamic
  VRAM off): krea2 as the image default beside five Qwen-Image and FLUX.3 klein families, Qwen-Image-Edit 2511 as the edit default beside
  the 2.1-turbo edit family, LTX-2.5 as the video default beside a Wan 2.2 family, and one ESRGAN upscaler for stills and for video. The
  tier page (`docs/tiers/ampere-2x16.md`) lists every key. Separately, a `videogen_families` entry that names no `upscale_model` now keeps
  the box's `videogen_upscale_model`, `videogen_upscale_width` and `videogen_upscale_height`; an entry that names its own model keeps its
  own model and size.
- **Why.** A fresh install of the tier had no image or video key, so its media routes read `NOT CONFIGURED` until an operator copied the
  bindings in by hand. And on a box seated to LTX-2.5 with a `wan22` entry, a Wan render with `upscale: true` was written at its native
  size and reported as a success, because the entry replaced the whole binding, the machine's upscaler included (1920x1080 asked,
  768x432 written).
- **Check.** On the reference box (two 16 GB Ampere cards), one `generate-video --model wan --upscale` request through the video door, with
  the renderer replaced by a stub that records its arguments, a `wan22` entry without upscale keys and the three flat keys set: 0.241.1
  passed no upscale argument, this build passed `--upscale-model 4x-UltraSharp.pth --upscale-width 1920 --upscale-height 1080`. With those
  arguments reaching the renderer the same request wrote 1920x1080 (17 frames, 1,526 s, 13,230 MiB peak on one card and 3,756 MiB on the
  other). `install seed --profile ampere-2x16` prints the seeded config. Not seeded: the full Qwen-Image 2.1 bf16 edit family, which
  placement refuses on this pair (its recipe needs 14.5 GiB on the compute card, and 14.0 GiB is usable after the 1 GiB reserve).
- **Details.** `docs/systems/media-generation.md` ("The post-decode upscaler is the machine's, not the family's"), `docs/tiers/ampere-2x16.md`.

### Fixed - An LTX-2.5 render whose cards hold memory the placement did not plan for says so

- **What it does.** Under `--model ltx25 --wan-placement multicard`, the runner reads each card's `memory.used` again once ComfyUI is up,
  inside the lease and after the slot has cleared the cards. On each card where memory in use beside this job's ComfyUI is more than the
  plan leaves free at the clip's peak, it prints `LTX-ROOM-NOTE` with the card, the role, the amount and what the plan leaves there. The
  video door repeats the line on its stderr (`gpugen: LTX-ROOM-NOTE: ...`) and adds it to a failure's reason. Nothing else changes: the render
  goes on.
- **Why.** The planner sizes cards by their whole memory, from a table read before the lease clears them, so it cannot see memory that a
  process outside the harness holds. A 20 s 1080p door call ran while a video editor, set to use every card, held 2.7 GiB on the compute
  card. The clip leaves that card 0.6 GiB at its peak. PyTorch recovered from 35 allocation failures, and 96 MiB went to shared GPU memory
  for 13 s. The clip came out right, but nothing reported the shortfall: it showed up only because the run was being sampled.
- **Check.** On three 16 GiB cards with the editor holding 2.4 to 2.7 GiB on each, the planner and the check were run on the live card table.
  1280x704x121 gave no note. 1920x1088x481 named the compute card (2.3 GiB in use, 0.6 GiB left) and one storage card (2.1 GiB in use, 1.0 GiB left).
  Then one 10 s 1080p clip (1920x1088x241) was rendered by this build's runner under a media-class lease:
  - The note named the compute card (2.9 GiB in use, 0.8 GiB left) and that storage card (2.2 GiB in use, 2.0 GiB left).
  - ComfyUI's shared GPU memory rose on exactly those two cards, to 190 and 156 MiB from 72 to 84 MiB, and stayed at 94 MiB on the third.
  - The clip came out right in 319.8 s of ComfyUI time (241 frames, AAC audio).
- **Details.** `docs/systems/media-generation.md` ("Memory the plan did not count").

### Fixed - core delegation reliability, caller scope inheritance, and media error visibility

- **What changed (core delegation and scope).** Fixed thundering-herd 503 storms when a seat reloads under concurrent requests by holding a single warm-up wait per seat instead of stampeding retries. Replaced wall-clock `tok_per_s` division with a bucketed decode-rate estimator (with a first-delta fallback for single-delta responses), eliminated false 240 s re-pack stalls, and tightened the final re-ask turn so smaller agent seats do not echo tool-call tags into final answers. Caller scope resolution now reads `CLAUDE_CONFIG_DIR`, tracks process-level scope via `SetProcess`, routes unscoped remotes consistently, and honors MCP `roots/list`.
- **What changed (media pipeline and multi-GPU).** Fixed `--batch` multi-card ComfyUI CLIP residency (`warm: !placement`, `IS_CHANGED`, and `_evict_cached_clip` eviction). Preserved runner headline errors ahead of the 400-byte diagnostic tail in `gpugen`. Added `.venv`/`venv` (including broken-junction) and `torch` verification in `mediacap` `comfyDirRoute`. Added busy-lane fleet overflow for ACE-Step music generation (`kind=music`) matching nodes that advertise `audio-gen` and `generate_audio:music == CONFIGURED`.

### Added - blackwell-4x16 tier, resilient 4-GPU ordering, and opt-in Qwen-Image fast preset

- **Four-card Blackwell tier (`blackwell-4x16`).** Added the `blackwell-4x16` hardware tier across `internal/hwdetect`, `setup/detect.ps1`, `setup/templates/profiles.json`, tier coverage gates, and generated `docs/tiers/blackwell-4x16.md`. Made `gpu_comfy_order` resilient when an optional detached GPU UUID is absent, added a PCIe link-width tie-breaker for equal-VRAM equal-power 2-card pairs (running only when a tie exists), added pigeonhole card-scope detection (`poolMayBeScoped`) with `PreferLast` card allocation, and kept the default Qwen-Image 2512 render at full 50-step quality while extending `OffloadComputeOnCards` to `comfy.ldm.qwen_image`, dropping forced `--disable-pinned-memory` on GPU-only multi-card launches, and adding explicit opt-in `qwen-image-fast` (`lightning4`).
- **Check.** Verified locally and in CI across Go build/vet/test, Windows installer self-tests (`detect.ps1`, `render.tests.ps1`, `install-config-seed.test.ps1`), Node render runner tests (352 passing assertions), OpenCode plugin tests, printed CLI modules, and `govulncheck`.

### Fixed - a seat's context window comes from its engine first, then the serving config, and the hand-written key last

- **What happened.** Two things on 2026-11-25 showed the harness trusting the hand-written `agent_ctx_tokens` key where it could have asked. A node whose serving config said `--ctx-size 49152 --parallel 1` still advertised 131072 (an operator edit left the key behind), so the delegator dealt it contracts its engine would reject, and nothing compared the two. On the reference box a seat's key said 163840 while its engine served 113600 (vLLM sizes itself at load): a run that found the seat cold spent its whole admission budget on the load, its window probe had no time left, and the run budgeted against 163840.
- **What changed.** `servedwindow.Known` decides what is believed about a seat's window without calling the engine: the window the engine last reported on this box (remembered per seat in `seat-rates.json` against a fingerprint of the serving-config entry, and used as it stands until the seat loads again, after which it can only lower the answer), else the window the serving config states for a llama.cpp seat (`--ctx-size` divided by `--parallel`, whole under `--kv-unified`), else the key. `/fleet/health` advertises it as `agent_ctx_tokens` (with additive `agent_ctx_source` and `agent_ctx_configured`), a composite node's layer rows get the same per seat, both run doors fall back on it when the probe cannot answer and remember every successful probe, `offload_status` reports it for a cold local seat, and `doctor` prints a `window:` row (informational) naming a key that disagrees with what the seat serves. A key of 0 is still never turned into an advertisement, and a node that knows nothing but the key advertises it exactly as before.
- **Cold runs.** A seat the warm-up confirmed ready now gets one short (3 s) read for its window probe even when the load spent the admission budget. A run whose probe still failed re-reads the window once, loaded-only, after its first answered call, replaces its budget with it and says so in `ctx_window_note`; a run whose probe answered is unchanged. The fleet node reads the window once, loaded-only and off the health path, when its agent seat goes from not ready to ready.
- **Check.** One run: a serving config entry with `--ctx-size 49152 --parallel 1` and a key of 131072 resolves to 49152 (`serving_config`), then to what the engine reported once one is remembered. Details: [ADR 0106](docs/architecture/decisions/0106-a-seats-window-is-the-one-its-engine-serves.md).

## [0.241.2] - 2026-11-29 - A render re-checks its leased cards while it runs, so a model that llama-swap starts there mid-render leaves

### Fixed - A render re-checks its leased cards while it runs, so a model that llama-swap starts there mid-render leaves

- **What it does.** Under a media-class card lease that was handed an unload list, every render job reads that list against llama-swap's `/running`
  once more just before it submits its graph and then every 15 s while it runs (`withGpuSlot`). A listed model found resident on the lease's
  cards is unloaded after at most one period of grace, and the runner says `GPU-LEASE-RECLEAR: <model> was loaded on this lease's card(s)
  while the render was running and was unloaded`. Each check first proves the lease is still the runner's, never overlaps the one before it,
  and the watch stops on every exit path. `GPU_LEASE_RECLEAR_SEC` sets the period; `0` turns the watch off. A whole-node lease, a lease
  with no list and a text-class lease (where the runner unloads nothing) are unchanged. `freeLlamaSwap` now resolves to the ids it unloaded.
- **Why.** The lease clears its cards once, before ComfyUI starts, and the load fence stops only requests that reach it after the lease came
  up. A request that was already inside llama-swap is past the fence, and llama-swap starts its model the moment the model it waited behind
  is gone, which is the lease's own unload. On 2026-11-29 a 2.3 GiB speech model loaded that way on a compute card 41 s after the clear and
  stayed under the render. That 5 s clip had the room; a 20 s 1080p clip does not (its cards peak at 14.4 and 15.3 of 15.9 GiB), so the
  model would have pushed the render into shared memory or out of memory.
- **Check.** On a workstation with three 16 GiB cards, one 1280x704x121 clip under a media-class lease on the three cards, while a client
  that is not the harness asked llama-swap for the speech model 20 s after the graph was submitted and then sent it a long transcription.
  Both loads were cut while still starting: the health request got http 500 after 6.7 s and the transcription `matrix: model unloaded` after
  14.9 s. The runner printed the `GPU-LEASE-RECLEAR` line twice, the model was never ready, its card peaked at 13.0 GiB, ComfyUI's shared GPU
  memory stayed at 94 MiB and the clip is bit for bit the reference clip. The same run without the watch (under a text-class lease): the
  model was ready 80 s after the request, stayed for the remaining 64 s of the render and was still resident when the probe ended 44 s
  later, and its card peaked at 15.0 of 15.9 GiB. `withgpuslot.test.mjs` carries the case with an injected timer.
- **Details.** `docs/systems/gpu-lease.md`, "During a render".

## [0.241.1] - 2026-11-29 - A stop that arrives while a vLLM seat is still launching ends the launch

### Fixed - A stop that arrives while a vLLM seat is still launching ends the launch, so no engine comes up after the stop

- **What it does.** `seat_fg.sh` writes a launch marker (`seat-launching-<port>` in the seat's work directory: its pid and its start time)
  before it prepares anything. `seat_stop.sh` reads it: when the process it names is still that launcher (same pid, same start time, command
  `seat_fg.sh`, not a zombie), the stop freezes it, kills it with everything it started and waits for it to be gone. The stop the launcher runs on
  itself (`SEAT_STOP_ATTACHED`) leaves the launcher alone, and a marker whose pid now belongs to another process ends nothing. On Windows with a
  WSL seat, `seat-cmdstop.ps1` reports "seat stopped" only when the port is silent, the start task has ended and the stop task has begun. While the
  start task still runs with the port silent it runs the stop task again (up to 3 times); after 55 s it ends the start task and exits 1.
- **Why.** The launcher prepares for 40 to 150 s (share mount, cache server, memory check) before it becomes the engine, and the stop looked only
  for an engine on the port. A stop inside that window killed nothing and reported success, and the launcher then brought up an engine the model
  proxy did not list: no idle unload applied to it, and a GPU lease's unload could not see it. On 2026-11-29 a stop one second after a start
  request was followed 39 s later by an engine on the two cards a video render had just been granted. It put 8.9 GiB on each card, the host's
  available memory fell from 47 GiB to under 2 GiB, and the render held its lease for 25 min 27 s and returned no clip. The same race had run four
  times in the hour before.
- **Check.** On a workstation with a WSL seat, under a GPU lease on the seat's two cards, one run: a start request followed by an unload 1 s
  later, then the same with 20 s. Both stops logged `seat_stop: a launch of this seat is in progress (launcher pid N, not the engine yet)`, and the
  wrapper logged "seat stopped" 6 s and 8 s after the stop request. For 180 s after each stop the start task was `Ready`, the proxy listed no
  running model and both cards held 0 MiB. With the same scripts the lease's own unload stopped a running seat in 7 s, and the warm-back at
  release started it normally (up 4 min 12 s after the request). `seat_fg.stale-mp.tests.sh` carries the incident as case 12a.
- **Upgrading a seat.** `seat_fg.sh` and `seat_stop.sh` are shipped as they are: copy both into the seat's directory (inside the distro on
  Windows), together, with a rename so a running stop keeps the file it opened. `seat-cmdstop.ps1` is written by `install vllm-seat`.
- **Details.** `docs/OPERATOR-GUIDE.md`, "A stop during a launch".

## [0.241.0] - 2026-11-29 - LTX-2.5 on several cards computes each block where it is stored, and a 20 s 1080p clip takes 495 s where it took 1,414 s

### Changed - LTX-2.5 on several cards runs each block where it is stored, with int8 attention, and a 20 s 1080p clip takes 495 s where it took 1,414 s

- **What it does.** The card-only LTX-2.5 placement (`--model ltx25 --wan-placement multicard`) no longer sends a block's weights to one compute
  card at every sampler step. `--ltx-compute stored` (the default when the cards have room, `one` otherwise with an `LTX-COMPUTE-NOTE`) runs every
  transformer block on the card that stores it (`OffloadComputeOnCards`), and the split text encoder's layers run where they are stored too.
  `--ltx-attention pytorch|kitchen|sparse` picks the attention: ComfyUI's int8 kernel by default, and block-sparse attention on long sequences when the
  clip's second stage has 49,152 tokens or more and no flag was given (`LTX-ATTENTION-NOTE`; it is an approximation, and `--ltx-attention kitchen`
  keeps every attention exact). The tiled decode takes its temporal tiles on several cards at once, a mapped weight file is paged in by 8 threads
  ahead of its copy to the cards (`OFFLOAD_RO_TOUCH=0` turns that off), and `comfy-video.mjs --batch jobs.jsonl [--results r.jsonl]` makes several
  clips of one size in one graph, the text encoder and the DiT loaded once.
- **Why.** One card computed and the others only stored, so every stored block crossed a PCIe link at every step, and attention ran in bf16: a 5 s
  1280x704 clip took 121.7 s on three 16 GiB cards and a 20 s 1920x1088 clip 1,414.5 s. A fresh mapping also copied to a card at 1.7 GiB/s, against
  6.1 GiB/s once its pages were touched.
- **Check.** On a workstation with three 16 GiB cards, the int8 DiT and encoder, one run each: 1280x704x121 in 93.6 to 101.3 s over six runs
  (sampler 2.0-2.2 and 6.1 s/it, before 3.14 and 9.82); four such clips in one graph in 243.3 and 244.1 s, about 49 s per further clip;
  1920x1088x481 in 495.1 s with the defaults and 720.2 s with every attention exact. ComfyUI's shared GPU memory stayed at 94 MiB per adapter in
  every three-card run, so nothing spilled into system RAM. Two cards made the 5 s clip in 100.2 s. Four cards with a display card storing 2.0 GiB
  made it in 89.9 s and the 20 s clip in 516.8 s, where the compute card's shared GPU memory rose by 98 MiB for about 7 s. The 5 s clips of the
  routed encoder, of the batch graph, of two cards and of four cards are bit for bit the three-card clip. The first sampler's rate follows the
  host's Python thread: it ran at 1.6-1.7 or at 2.0-2.2 s/it, and at the faster rate a clip took 88.4 s on a kept instance.
- **Tried and not kept.** Sampling two clips at once on the two computing cards (no gain: each clip's step took twice as long) and block-sparse
  attention at 1280x704x121 (109.2 s against 97.5 s).
- **Details.** `docs/systems/media-generation.md`, "LTX-2.5 on two cards" and "LTX-2.5 on three or four cards".

## [0.240.0] - 2026-11-28 - LTX-2.5 runs on up to four cards, the two-card image recipes release the text encoder before the DiT, and a lease no longer cuts calls in progress

### Added - LTX-2.5 runs on up to four cards, so a 20 s 1080p clip fits a box of three 16 GB cards, and a box with more than two non-display cards is no longer refused by card-only placement

- **What was missing.** The card-only placement took exactly two non-display cards. A box with three or four of them was refused outright,
  and two 16 GB cards cannot hold a 1920x1088x481 LTX-2.5 clip at all: the sampler and the latent upscaler take the whole compute card, so the
  20 GiB DiT would have to sit on one storage card with 14.9 GiB usable (22.7 GiB needed with both VAEs and the context).
- **The typed doors.** Card-only placement no longer refuses a box with more than two non-display cards. A two-card recipe (Wan 2.2
  video, WAN-Animate-2, the image, edit and music recipes) takes the two preferred cards and runs as before; LTX-2.5 takes up to four. The new config key
  `gpu_multicard_order` orders the preference. Under a parent lease LTX-2.5 runs on all the cards the lease holds, two to four non-display cards; a two-card recipe still needs exactly two. The host-RAM sizing has an
  LTX-2.5 rule for three or four cards: on Windows it declares 24 GiB touched and 46 GiB of commit, the figures measured on 2026-11-28 (below). The typed door never
  uses a display card.
- **The runner** (`render/comfy-video.mjs --model ltx25 --wan-placement multicard`). More cards add storage for the weights, never compute: one card computes
  (cuda:0, chosen by size, then board power, then the wider PCIe link) and the others hold the DiT's donor blocks, widest link first, with both VAEs on the last. With no
  `--wan-resident-gb` the default 9 GiB share is lowered to what the clip leaves the compute card, down to 0 at 1920x1088x481 (`LTX-RESIDENT-NOTE`), sized from the two measured
  clips. A clip the compute card cannot compute is refused before ComfyUI starts, a clip above the largest measured one is noted as unmeasured (`LTX-GEOMETRY-NOTE`), and a
  long clip is decoded one temporal tile at a time with the finished frames kept on a card (`OffloadVAEDecodeTiledOnCards`), because the stock tiled decode would build 15.0 GiB beside the
  VAE. A display card joins only with the runner's own `--wan-display-gb <GiB>`, as the last storage card and inside 60 percent of it. Detail: `docs/systems/media-generation.md`,
  "LTX-2.5 on three or four cards".
- **Measured** on 2026-11-28 on one Windows workstation with three RTX 5060 Ti 16 GB cards (two on 8 PCIe lanes, one on 4 lanes in an external dock), image to video at 24 fps, the int8 DiT,
  ComfyUI `--gpu-only`, no weights streamed from host RAM. 1280x704x121: 130.0 s of ComfyUI time warm (180.5 s cold), peaks 11.06 GiB on the compute card and 11.09 and 6.50 GiB on the storage
  cards; with a 12 GiB share 123.2 s and 14.34, 8.06 and 6.50 GiB. 1920x1088x481 (20 s) with no share on the compute card: 1,414.5 s, peaks 15.31, 14.28 and 7.97 GiB, the decoded frames 11.23 GiB on the
  compute card. ComfyUI's working set peaked at 22.8 GiB for about 25 s while the text encoder was built, and system commit rose by 45.5 GiB at the long clip; shared GPU memory stayed flat, so nothing
  spilled. Three cards buy capability (the long clip), not speed: one card computes, and about 44 percent of the 130 s is weight placement. A game was running on the display card during timing, so the times are an
  upper bound for this hardware. Not measured: four cards, a display card as storage, any size between or above the two clips, a Linux host.

### Fixed - a GPU lease no longer cuts the calls in progress on the models it unloads, a call whose model was taken away is sent again, and "no speech" is only read from an answer

- **What happened.** `gpu reserve --drain --unload-seat` waited for the agent seat only and then unloaded every other resident
  model at once. On 2026-11-25 a grant ended four transcriptions one second later (`whisper-server 500: matrix: model unloaded`),
  and they were filed as failed although the same request would have loaded the model back. Nothing could have seen them either:
  whisper-server publishes no in-flight count, and the call was recorded nowhere outside its own process.
- **What changed.** A transcription and a forecast are marked in the run registry while they are on their engine
  (`gpu status` shows them). A lease names the models it is clearing, so new calls to them queue at the fence, and it unloads a
  model only when the engine's own count and the registry say nothing is running on it, the agent seat included. The wait is the lease's own
  queue budget; when it ends, nothing is cut and the reservation fails (the detached form keeps the lease and says `gpu release` frees it). A render waits the same way for the marked calls (its own window,
  60 s at least) and answers busy instead of cutting one. The last transcription of a burst no longer unloads a model another
  process is transcribing on.
- **And when a model is taken away anyway** (another client's swap, a config reload, an unload by hand), the transcription, forecast,
  embedding, text and vision calls are sent again: at most twice, inside the call's own timeout, behind the same fence. The evidence is
  llama-swap's own words, or a 5xx with no body, which is what a call gets that the engine was already working on. A call under a contract
  keeps the contract's own rules.
- **Audio that has speech is no longer reported as silent.** A bare 5xx in a transcription that ran alone was read as "empty transcript
  (no speech detected)", because whisper-server died on audio without speech and that looks the same; on a real run a recording full of
  speech came back that way after an unload by another process. The verdict is now only ever an answer: 200 with an empty transcript.
- **Audio without speech no longer fails the call.** whisper-server detects the language a second time just to list its probabilities, which nothing
  here reads, and dies of it when there is no speech to detect one in: a 500 `basic_string: construction from null is not valid`, or
  its process ends. The request now asks for no such list (`no_language_probabilities=true`), so such a clip is answered as what it is.
- **Details.** [ADR 0104](docs/architecture/decisions/0104-a-lease-waits-for-the-calls-it-would-cut-and-a-cut-call-is-sent-again.md),
  `docs/systems/gpu-lease.md`, `docs/systems/offload-pipeline.md`.

### Fixed - the two-card image and edit recipes for krea2, Qwen-Image 2512 and Qwen-Image-Edit 2511 release the text encoder before the DiT is placed, and a GGUF image call no longer reuses an instance without ComfyUI-GGUF

- **What happened.** On 2026-11-28 a krea2 render at 1024x1024 through the card-only placement on two 16 GiB cards ran out of memory at the
  sampler (`Allocation on device 0 would exceed allowed memory`). The storage card still held the 8.27 GiB text encoder when 12.88 GiB of
  the DiT arrived there. A `--gpu-only` launch never moves a loaded model off its card by itself; these three graphs had no release node and
  ran only when ComfyUI dropped the encoder on its own. The Qwen-Image 2.1, Wan and LTX-2.5 graphs already release it through a node.
  In the same session a Qwen-Image 2512 GGUF call that followed a krea2 call inside the instance's idle bound failed in 4 s with
  `KeyError: 'unet_gguf'`: the kept instance had been launched without ComfyUI-GGUF, and the image planner did not mark a GGUF launch,
  so the lifecycle reused it.
- **What changed.** Under the multicard placement the krea2, 2512 and 2511 graphs route their conditioning through
  `OffloadFreeAfterEncode`, so the encoder leaves the storage card before the sampler places the DiT. The single placement's graphs are
  unchanged. The image planner marks the launch of a recipe that needs ComfyUI-GGUF, as the Wan planner does for a GGUF expert, so a kept
  instance without that pack is replaced.
- **Measured.** Through the typed doors on the same two cards (RTX 5060 Ti 16 GB): krea2 1024x1024 in 84.5 s of ComfyUI time (8.27 GiB
  freed on the storage card), the 2511 fp8mixed edit of one 1024x1024 source in 134.1 s (7.72 GiB freed), and the 2512 Q5_1 GGUF at
  1328x1328 in 612 s right after a krea2 render (the kept instance was replaced by one that imports ComfyUI-GGUF, 7.72 GiB freed).

### Fixed - a call a fleet node refuses for capacity keeps its place in the fleet's line instead of leaving it

- **What happened.** On 2026-11-25 nine `transcribe` calls on route `auto` ran while a GPU lease held this box's cards. The one
  fleet node took four and refused four with `503 queue full (4 jobs accepted+running, limit 4): retry later ... (~183 s until
  a worker frees)`. The four left the fleet's line at the first refusal and ran here, where the lease was, and the ninth ended
  in `gpu busy: gpu-lease timeout after 1m29.82s`. Nothing asked the node again. The vision, text and forecast lanes had the same
  shape.
- **What changed.** The four single-shot lanes now share one placement loop (`internal/lanehold`). A dispatch refused with 503 or
  429, or a roster whose only misses are temporary (card leased, queue full, cooling), keeps the call's place: the roster is read
  again every 3 s, a node that refused is left alone for 10 s (stretched once by up to 30 % so a burst of callers does not return
  together) and is then asked as soon as its fresh health shows room, and a node whose health reads full is no longer uploaded to
  only to be refused. On route `auto` with this box's card leased the call runs on whichever frees first, a node or this box's
  card, and keeps a seat waiter so a chained media acquire does not jump it. The bound is the lane's own budget (transcribe:
  `stt_request_timeout_sec` less the run budget), at most half of a caller's remaining deadline; `agent_placement_wait_sec: -1`
  restores the single try. The run half now gets its own full budget once a node accepts. A node publishes
  `progress.phase` `queued` while an stt job waits at its stt gate, and the asker does not charge that time to its run budget.
  Placements say what happened (`remote: local gpu busy, waited 41s in line`, `local: card freed after 41s in line, ...`); the
  ledger still files a roster that ended full or cooling as `queue_full`. No config key, no other wire change.
- **Check.** One run of `Run` on route `auto` with the local card leased and a node that answers the upload 503 with a
  `Retry-After` and then accepts: the call came back transcribed by the node after two uploads, placed `remote: local gpu busy,
  waited 1s in line`, with `transcribe: waiting in line: node-c refused it; this box's card is leased` and `transcribe: placed on
  node-c after 1 s in line` on stderr. Decision: [ADR 0105](docs/architecture/decisions/0105-a-refused-single-shot-call-holds-its-place-in-both-lines.md).

## [0.239.1] - 2026-11-25 - an idle MCP server that leaves after a deploy really leaves

### Fixed - an idle MCP server that leaves after a deploy really leaves, and costs its session no call

- **What was wrong.** Since 0.238.0 an idle MCP server whose installed binary changed exits by itself and the client starts the
  installed build at its next call. With the client it was built for it did not: a client of the per-request protocol (2026-07-28,
  spoken by claude-code 2.1.330) holds one request open for as long as it is connected, `subscriptions/listen`, and the SDK's `Close`
  waits for open requests and cancels none. A server that had decided to leave stayed, half closed, until its session's next call,
  answered it with "server is closing", and ended on it: the session saw `Connection closed`, once per open session and deploy. Seen on
  the reference box after the 0.239.0 deploy: ten idle servers, none of them gone two minutes later, and the next call of one session
  lost. The check that shipped with 0.238.0 drove the older `initialize` handshake, which opens no such request.
- **What it does now.** The server ends its listen requests when it decides to leave, which is the answer the protocol has for a
  server that shuts down, so the session closes and the process ends at once. `serve` gives the SDK a second and then returns
  whatever it still waits for: the server is idle, so there is nothing left to answer.
- **Check.** The real executable over stdio under a Node client, replaced on disk under it. Per-request protocol with the listen
  request open: 0.238.0 logged that it was exiting at 61.1 s, was still running 75 s later, and the tool call sent then came back as a
  closed connection; this build's process ended in the instant it decided to (61.2 s, exit code 0). The older handshake: both end at
  once. `TestAnIdleStaleServerExitsOnlyForAListedClient` now connects the way the real client does, and fails on the code before.
- **What it cannot do.** A server of 0.238.0 or 0.239.0 that is running when this build is deployed still has the old end: its session
  loses one call, or the server is stopped by hand.

## [0.239.0] - 2026-11-25 - the local agent seat takes the work it can take, and a run outlives its engine

### Fixed - a run whose engine dies under it waits for the engine again: the engine is asked, and followed until it is gone

- **What was wrong.** A run survives the death of its engine (ADR 0066): the failed step waits for the seat and is sent again. The
  death is confirmed against llama-swap first, because a 5xx alone is no proof, and that confirmation was ONE reading, taken the
  instant the call failed. vLLM's API server is another process than its engine: when the engine dies it answers every open and new
  request with an error in the same second, is told to stop by a watchdog that looks every 5 s, and is gone only once it has shut
  down. Read in that gap the seat is listed and readable, so the failure stood as an ordinary infrastructure error. On 2026-11-25 the
  agent seat of the reference 3-card box died (a worker hung, the engine's 120 s timeout) and five contracts ended that way in one
  second (`engine error in stream: The server had an error while processing your request`, one of them 127 ms after it had
  started). The next request started the engine again three minutes later.
- **What it does now.** When the seat still reads ready after such a failure, the engine itself is asked (`GET /health` at the seat's
  own address). vLLM answers 503 from the moment its engine is dead, before it errors the open requests; llama-server has the same
  door. 200, or no such door, and the failure is an ordinary error at once, as before. 503, or no answer, and the seat is followed for
  up to 20 s (`seatDeathWindow`): the first reading that shows it loading, absent or refusing connections is the death, and the run
  waits for the engine and sends the step again as ADR 0066 says.
- **What did not change.** What counts as a failure that may be a dead seat, the bound of the wait that follows, and the one re-issue
  a seat that came back earns.
- **Check.** A contract (`delegate --route local`) against an engine stand-in that dies the way vLLM did: an error frame on the open
  stream, listed, readable and answering 503 for 4 s more, then gone, started by the next request. Build 0.238.0 ended at once with the
  night's own sentence (`infrastructure: agent loop: engine error in stream: The server had an error while processing your request.`).
  This build asked four times, read the seat gone 4.0 s after the failure, sent the step again, waited 6.1 s for the engine and
  succeeded (`seat_recoveries` 1). The same stand-in erroring one request and going on working: 0.3 s to the ordinary error on both
  builds (20.4 s on the first version of this change). The existing table of `TestConfirmSeatDownReadsTheSeatAfterAFailedCall` gains
  the incident. Not seen on a live engine's death since: the seat's engine died once in four weeks, and killing it on purpose would end
  other sessions' runs.

### Changed - the local agent seat is busy when it has no free slot, not when it has a request, and its line follows the engine

- **What was wrong.** Two fixed figures decided whether a box's own agent seat took a contract. `route=spread` read the seat as busy at
  ONE request in flight (a rule of 2026-09-06, older than the line that bounds the runs of a box), so a deal made while anything ran
  there gave its slots to the remotes, and a subtask kept off the seat could not have it back until the seat held nothing at all. And
  the line was four long whatever the runs were. Read from the ledger of the reference 3-card Windows box: of 91 contracts in one night
  26 were refused, 17 of them after 16 to 24 minutes in line, and in 23 of 46 two-minute samples a contract that was refused later
  stood in line while the seat ran fewer runs than its cap. Over 14 days the fleet's slowest node, the one that was always online,
  took 587 contracts and refused 310 of them.
- **What busy means now** (`runner.noFreeSlot`, [ADR 0103](docs/architecture/decisions/0103-busy-means-no-free-slot-and-the-local-line-follows-the-engine.md)).
  The seat cannot take one more run: its requests in flight are at the cap and the engine takes no more, a load is in progress, or a
  load cannot start. The spread deal, the capacity wait and the retry's landing read it as route `auto` already did. One free slot is
  one waiting subtask's (`claimLocalSlot`). `agent_spread_local_slot: "always"` is unchanged.
- **What the line does now.** With `fleet_max_concurrent_jobs` unset the cap of 4 is where the line starts: the first run in it asks the
  engine at every poll and is admitted when the engine is a loaded vLLM that queues nothing, preempted nothing between two readings a
  second apart, gives every running request 10 tok/s or more, and stays under 85 % of its KV pool with every run and this one counted
  at their average (10 % of the pool or more each). Runs past the cap enter one at a time. A number the operator sets is the limit, as
  before.
- **What did not change.** A remote's busy reading; the workers a node publishes; the lane doors, which still give way to anything in
  flight on the seat they share a card with; a seat of another engine, or one that cannot be read, keeps the fixed line.
- **Check.** On the reference box through the MCP door, two processes. Two contracts held the seat, then eight were dealt by
  `route: "spread"` from the other one: the deal read `busy=false inflight=2`, six of the eight ran on the box's own seat (89 to 137 s
  each), one on each of two remotes (496 s and 234 s), ten of ten finished, none was refused, four ran at once at most with no
  preemption and at most 56 % of the KV pool. In a run before it, from a cold seat, the line grew: `run admitted past the cap of 4 with
  4 on the seat: the engine takes one more: 4 running at 27 tok/s each, none queued, KV pool 42% used`, five at once at 67 % of the
  pool, no preemption. Four answers of the two runs (three from remotes) failed the probe's own keyword check with the asked-for fields in them.
  A line longer than five was not seen.

### Fixed - the agent seat's measured need: one record per cold load, and no record of a load the host gave memory back during

- **What was wrong.** Two defects in the seat's self-measurement (0.238.0), both found on the reference 3-card Windows box
  by reading the store after real loads.
  - A cold load that several contracts waited on was recorded once per contract. In the first night of 0.238.0 three cold loads left
    seven records; one load is there four times, with the same two figures. The check "was this load already recorded" reads the
    key's last-write time, and the footprint store's merge of another writer's host window (`Footprints.reloadMergeLocked`) took the
    window and the run count but not that time. The check was also made outside the store's critical section, on a store opened
    before the lock that serialises it.
  - A load that began while another process was giving memory back was recorded as clean with figures far under the seat's.
    That is the load that follows a wait for host memory: it starts the moment the memory returns. Two such loads read 15.7
    and 21.9 GiB touched and 28.7 and 20.7 GiB of commit, against 34.2 and 56.9 GiB for the same seat on a quiet host. The
    measurement followed only the trough of the available memory and the peak of the commit charge.
- **What it does now.**
  - The check is the store's own (`Footprints.RecordHostOnce`): inside its critical section, after the merge of what another process
    wrote, which now carries the later last-write time. One load is one run, whichever contract or process records first.
  - The measurement also follows the two readings the other way. A run is not clean when the available memory rose above
    the baseline, or the commit charge fell under it, by more than three times the baseline's spread or 1 GiB
    (`Result.GaveBackGiB`), or when the baseline's six readings differ by more than 1 GiB. A load only takes memory, so that
    movement is something else's, and the peaks under-read by it.
  - What became of a completed load's measurement is one line on the log of the process that started it: `recorded` with the two
    peaks, the baseline's spread and what the host gave back, or `this measurement is not recorded: <why>`.
- **What did not change.** The need in force where the low and the repeated records already sit: the reader takes the 90th
  percentile of the window (34.6 GiB touched and 59.3 GiB of commit on the reference box). They leave the 20-run window as loads are
  recorded. A process that grows during the load, or shrinks where the seat's own growth hides it, is still the percentile's to answer.
- **Check.** On the reference box, through this build's MCP door. Two contracts of one call waited on one cold load of 5 min 24 s:
  both ran on the box's own seat and succeeded, the store gained ONE run (13 to 14: 51.9 GiB of commit, 32.4 touched, baseline spread
  0.25 GiB, 0.7 GiB given back), and one line said so. In an earlier run of the same two contracts another model unloaded on its idle
  limit during the load: both measurements were logged as not recorded, with that reason, and the store did not move. The give-back
  rule has not been seen to fire on a real load yet; the figures it is set against are the two under-read loads above.

## [0.238.0] - 2026-11-24 - The seat's host need is measured, a host short of memory is a place in line, and an idle MCP server picks up a new build by itself

### Changed - a host short of memory for the agent seat's cold load is a place in line, not a refusal

- **What was wrong.** A contract that finds the agent seat unloaded asks the host first (the seat's host-RAM gate). When the
  host was short the gate looked once, or settled for at most a minute and stopped after 10 s without progress, and the
  contract came back deferred. The memory comes back: on the reference 3-card Windows box a contract pinned to the local seat
  spent its 300 s admission budget behind another session's model swap, met the host 2.9 GiB short (`needs 36.0 GiB, only
  41.1 GiB of 127.7 GiB physical is available, 8.0 GiB headroom`), was refused after one look, and four minutes later the
  host had 66.5 GiB available. A live lane that declared host RAM refused the seat outright in the same way. A busy,
  reserved, fenced or occupied seat was already a place in line; a host short of memory was the one shortage that was a
  verdict.
- **What it does now.** Who waits depends on whether the caller has a line (`delegate.hasLine`: not `route=local`, remotes
  configured, the capacity wait not switched off, the run not sheddable).
  - With a line, the delegator asks the host the door's own question before it deals the seat a subtask
    (`delegate.localHostShort`, the same need the door reads, measured loads included). A seat the host cannot load now
    reads like an occupied one: the subtask goes to a remote that can take it, or stays in the capacity wait, which re-reads
    the host every tick and takes the seat the moment it admits. The door then looks once. If the two readings part (the
    host moved between the looks) the door's host-RAM defer is one more tick of the wait, at most four per subtask and not
    more often than the refusal cooldown.
  - Without a line (a pinned local route, a box with no remotes, a sheddable run, a run on a decided seat, the `agent_run`
    door) the door itself is the line: it re-reads the host every tick for as long as the admission budget lasts, with no
    no-progress stop (`gpulease.Manager.HostRAMAwait`), and a live lane that declared host RAM is a reason to keep waiting.
    When the swap pre-flight had already spent the budget the host gets one budget of its own. The admission deadline moves
    out by the time the door waited, so the cold load that follows keeps its whole budget instead of running inside the
    contract's wall.
  - Both doors write the defer with one constant (`core.HostRAMReason`), and the delegator recognises it by that constant.
- **What did not change.** The rule itself: the seat is loaded only when the available memory, less the seat's need, less
  what live leases have yet to touch, leaves the headroom, and never while a lane that declared host RAM is live. A fleet
  node serving a remote delegator settles as before (the option is absent on the wire). A need no state of the host could
  meet is still answered at once.
- **Check.** On the reference box, the released build, earlier the same day: a contract pinned local was deferred after one
  look with the sentence above. With this change, on a host staged short for 75 s (a process holding 23 to 29 GiB so that
  38 GiB stayed available for a 36 GiB need with 8 GiB of headroom), seat unloaded:
  - pinned local (the door is the line): after 75 s short the contract was still waiting; then `succeeded 1, deferred 0`,
    `admission_note: waited 1m16s for host RAM before the seat's cold load; cold load exceeded the admission budget after
    300s (proceeding into the wall)`, output `pong`. The cold load kept its whole 300 s after the wait.
  - route auto with no remote able to take it (the delegator's line, the capacity wait set to the order of the MCP door's
    call deadline): `succeeded 1, deferred 0`, `capacity_wait_sec 62.4`, placement `local seat could not take its cold load
    for want of host RAM, which came back after 1m2s, running local (capacity wait)`, output `pong`.
  - the same contract through the command-line door's default two-minute capacity wait, while the first contract's cold
    load was still running, was deferred at two minutes: a wait shorter than a cold load is the door's own bound and is
    not changed here.
  The two route-auto runs predate the last review fixes of this change (one answer for "has a line", the admission
  deadline moving out); the pinned-local run is on the final code. Before the deadline moved, the same pinned-local run
  left the warm-up 224 s.

### Changed - an idle MCP server whose image changed on disk exits by itself, so the client starts the installed build

- **What was wrong.** A deploy replaces the installed binary by rename, and every running `local-offload mcp` server keeps the
  image it started from. On one box, 2.5 days after two releases, 36 such servers were running: 7 from a build two releases old,
  29 from the previous one, and none ran the installed build, so a fix that had shipped reached no session. The server already
  detected this (`process.stale_image`, the `stale_binary` and `stale_config` notices) and only said so, and the way out it named,
  `/mcp` and Reconnect, is one nobody takes across 36 sessions.
- **What it does now.** A server that finds its image stale returns from `Run` by itself when it is idle, and the client starts the
  installed build at its next tool call (with client version 2.1.330.0, a stopped stdio server was started again at the next call
  and answered by a new process on the installed build, with no error reaching the model). It acts only for a client on a small
  constant list (`claude-code`, from the `initialize` clientInfo, case-insensitive) at version 2.1.330 or later, and only while the new key
  `mcp_exit_when_stale` is not `false` (default on). It exits only on a definite stale verdict, with the installed file at least
  10 s old, no `tools/call` in flight and none finished in the last 5 s, the process up at least 60 s, and nothing that outlives
  a tool call depending on it: no media ticket the process runs, and no live GPU lease owned by the session it serves (the
  process is that session's entry in the session registry, and a lease whose session has no live process reads as orphaned
  after the grace, with the takeover command shown to other sessions). The check runs every 30 s and shortly after each tool
  call. It logs one line to stderr saying why, runs its deferred cleanup (the
  session-registry entry is removed) and exits with code 0. `offload_status`'s `process` block gains `client_name`,
  `client_version` and `exit_when_stale` (`armed`, `armed, held by: <what it still owns>`, or `off: <why>`). The stale-image
  notice says the server exits by itself for an armed server and keeps the manual `/mcp` instruction for any other.
- **What did not change.** Any other client keeps today's behaviour: the notice and nothing else. A call in flight is never cut. A
  server never exits on an unreadable installed file or without a startup identity. A changed CONFIG file still only gives its
  notice: the one check that a config loads installs process-wide gates as it runs, so a running server does not make it.
  `mcp_exit_when_stale: false` restores the notice-only behaviour. No other key, tool or answer changes.
- **Check.** The client's side, with the released build: one stale server was stopped, the next tool call of that session was
  answered by a new process on the installed build (`stale_image` false), and no error reached the model; the client's own
  binary (2.1.330) constructs its MCP client as `name: "claude-code"`. The server's side, this build over real stdio, named
  as that client: `exit_when_stale: armed` when fresh. With its executable replaced by other bytes and a lease held from the
  same session it answered `stale_image: true`, `exit_when_stale: armed, held by: the session this server serves owns a live
  GPU lease (text, epoch N)` and was still running 75 s in, past the uptime gate and two checks. The lease was released at
  83 s and the process exited by itself at 91 s with code 0, logging `exiting by itself (client claude-code 2.1.330): this
  server runs X and the installed build is Y; no call is in flight, so it exits now and the client starts the installed build
  at its next call`.

### Changed - the agent seat's host-memory need is measured by the harness, and the config's figures are the seed

- **What was wrong.** What a cold load of the agent seat costs the host was two numbers an operator typed into the config
  (`agent_seat_host_ram_gib`, `agent_seat_host_commit_gib`). Nothing compared them with a load, so they were right for the
  seat and the day they were typed for and wrong after the next model, launch setting or engine update, in either
  direction: too high refuses loads that fit, too low admits one that does not.
- **What it does now.** Every cold load of the seat that the harness starts is measured (`internal/seatmeasure`): the host's
  available memory and commit charge are read every 500 ms from just before the load until the seat is ready, and the load's
  two peaks are taken over a baseline, on a rolling median so one tick of the desktop is not a peak. A load is recorded only
  when this call started it and did not wait for the card behind the lease fence, it completed, no lease
  that declares host memory was live, every reading succeeded, both peaks stood out of the host's own movement and
  llama-swap lists the same other models, all ready, at the end as at the start. A load that outlasts the warm-up's budget
  is followed until the seat is ready. The peaks go into the footprint store beside the renders' (`agent-seat-load`), with
  its 20-run window and 90th percentile, under the seat's name and the model id that name resolved to, so a name bound to
  another model starts a window of its own. The contract doors, the seat warm-back and `doctor` read the need from there
  (`hostneed.SeatNeedMeasured`): with one or two loads on record each quantity is the larger of the measurement and the
  config's figure (the 21 GiB default for the working set where the config states none); from three loads the measurement
  replaces it in both directions. A seat with no load on record is judged exactly as before.
- **What it does not do.** It reads the host's counters, not the seat's processes, so another process that grows or shrinks
  during a load is in the record: one low run never lowers the percentile, one high run speaks until ten loads exist. A
  seat whose launch settings change under the same model id keeps its window, and a bigger load then takes two or three
  loads to move the percentile once ten are on record.
- **Check.** One real contract on the reference 3-card Windows box, seat absent, 36 agent sessions open: `succeeded 1,
  deferred 0`, output `pong`, wall 341 s, the cold load running past the 300 s admission budget. `doctor` then read:
  `seat ram: OK vLLM seat ...: measured over 1 cold loads of this seat (touched 34.1 GiB, commit 53.8 GiB at the 90th
  percentile), each held at the larger of the measurement and the seed until 3 loads exist; the config's figures 36.0 /
  61.0 GiB are the seed; a cold load is judged by 36.0 GiB touched and 61.0 GiB of commit`. An independent sampler on the
  load before it, every 2 s, had read 33.1 GiB taken from the available memory and 54.9 GiB added to the commit charge.

## [0.237.0] - 2026-11-24 - A commit is held to the ceiling the commit limit can reach, so a desktop's commit charge no longer refuses the agent seat

### Fixed - a commit is held to the ceiling the commit limit can reach, not to where the limit stands

- **What was wrong.** The host-memory rule held a commit to the CURRENT commit limit (a stated commit) or to physical RAM
  (a commit nobody stated), and called the first "the conservative choice". On Windows with a page file that can grow, the
  default, neither is a line the OS enforces. Windows keeps the limit only 14 to 28 GiB ahead of the commit charge and
  raises it when a request does not fit, so a load that commits more than that spare was refused whatever memory the host
  had. On the reference 3-card box (127.7 GiB RAM) a desktop with 36 agent sessions sat at 125 to 141 GiB committed with 67
  to 71 GiB of RAM available, and the agent seat (36 GiB touched, 61 GiB of commit) was refused on every local contract of a
  day: `needs 61.0 GiB of commit, committed 125.2 of 152.7 GiB commit limit, 8.0 GiB headroom`. That node's ledger holds
  3,397 refusals on the commit-limit sentence and 2,903 on the physical-RAM one, 16 to 40 percent of each day's agent
  contracts for a week. The figures the previous release wrote into the node's config moved the toll and did not remove
  it. The same lines locked out every media lease that declares host RAM, and `gpu status` and `offload_status` read
  `HOST RAM OVER (committed 130.4 of 127.7 GiB physical RAM ...)` to every session on a box with 71 GiB available.
- **What it does now.** The reading carries a commit CEILING: the current limit plus the room each page file still has to
  grow, its maximum (read from the kernel, `SystemPageFileInformationEx`) less its size, bounded by the free space of its
  volume less a tenth of the volume. A stated commit is admitted while the charge, the commit and what running leases have
  yet to be charged stay under the ceiling less the headroom. A commit nobody stated, on a host whose limit can grow, is
  taken as 2.1 times the touched figure (the ratio measured on that box) and held to the same line, and so is what a lease
  already granted has yet to load: a lane granted a moment ago is in neither counter. The host verdict on such
  a host rests on available memory and the ceiling. A refusal says `committed X of a commit limit that is A GiB now and can
  reach B GiB`, and the status JSON gains `commit_ceiling_gib`. The lane auto-plan pre-filter now passes the commit a
  graph's estimate states, as the grant already did.
- **What did not change.** The touched-set condition: the available memory less the need, less what running leases have yet
  to touch, must leave the headroom. That is what keeps a load from paging, and it is the only thing that does. Where the
  page file cannot grow (a fixed file, a file at its maximum, no file) and on Linux the ceiling is the current limit and
  every line is the one it was.
- **What it costs.** A grant that leans on the ceiling makes the page file larger on disk, and it stays that size until the
  host restarts. Commit is a promise, not use: the file backs it without being written.
- **Check.** Before the change, on that box: a 19 GiB commit that touched nothing, requested with 13.7 GiB of spare commit,
  was granted in 0.75 s (limit 154.7 to 160.8 GiB, available memory 67.1 GiB before and after); the kernel reported the
  file at 33.1 GiB of a 116.3 GiB maximum on a volume with 338 of 930 GiB free, a ceiling of 244.0 GiB. With the change,
  `gpu status` on the same box reads `host memory: OK - 127.7 GiB physical, 71.2 GiB available, commit 130.7 of 160.8 GiB
  (the page file can take that limit to 244.0 GiB, the line a commit is held to)` where the released binary reads `OVER`.
  One real contract, pinned local, seat absent, started at 131.9 GiB committed: `succeeded 1, deferred 0`, output `pong`,
  wall 329.5 s. Sampled every 2 s through the load: the charge peaked at 186.8 GiB while the limit grew from 160.8 to
  188.0 GiB; available memory bottomed at 37.1 GiB; pages written out stayed at 0 per second and page-file use fell from
  0.70 to 0.38 percent of a larger file; the video editor and the encoder running beside it stayed up. The seat's VM was
  charged 57.2 GiB at the peak and held 35.0 GiB of working set, against the 61 and 36 the node declares.

## [0.236.0] - 2026-11-22 - The agent seat's cold load is admitted on its measured commit, its page cache is bounded during the load, and its cache-server store lands on the cache server

### Fixed - the vLLM seat's cache-server share is mounted where the LMCache MP server looks, not only where the launcher looks

- **What was wrong.** On WSL2 the seat launcher (`seat_fg.sh`) is started through `wsl.exe`, and that session has a mount
  namespace of its own whose `/` is private. The launcher mounted the cache-server share at `SEAT_L2_MOUNT_DIR` in that
  namespace, logged `cache-server share mounted`, and then started the LMCache MP server as a systemd unit
  (`systemd-run`), which lives in systemd's namespace and never saw the mount. The MP server is the process that writes
  the L2 store, so it wrote the store into the bare mount point on the distro's own disk. On the reference box that was
  91 GiB in 27 hours (2026-11-19 08:07 to 11-20 11:31, 1,875 chunk files written as the seat came ready and served), until
  the disk was full. From then on the store's writes failed, and after the next host restart WSL mounted the distro
  read-only with a RAM overlay: every start of the seat died before it answered, and every local contract was deferred
  `seat down`. In those 27 hours nothing reached the cache server at all.
- **What it does now.** When the launcher's mount namespace is not pid 1's, it mounts the share in pid 1's namespace as
  well (`nsenter -t 1 -m`, the same source and options) and logs
  `cache-server share also mounted in systemd's mount namespace, where the MP server runs`. When that mount fails, or
  `nsenter` is missing, the tier is degraded (`CACHE SERVER DEGRADED ...`) instead of writing to the local disk. Files left
  in the bare mount point by an earlier start are named with their size before the share hides them. The mount in pid 1's
  namespace outlives the start, so a later start finds it: it says so, and when an earlier start mounted it from another
  address it warns, reports the address the MP server really uses in the status file, and names the unmount to run in
  that namespace (the "unmount and restart" hint names it too). The write probe behind `SEAT_L2_MIN_MBPS` now runs in pid
  1's namespace, so the floor measures the mount the MP server writes through rather than the launcher's copy.
- **Not changed.** A launcher that already runs in systemd's namespace (native Linux, or one started by a unit) does
  nothing new. The address choice, the write floor, the prune and everything after the mount are unchanged.
- **Check.** On the reference box, after the orphaned store was archived off the distro's disk and the distro restarted,
  two cold loads of the seat through the contract door. First start: the launcher logged `cache-server share also mounted
  in systemd's mount namespace, where the MP server runs (//<store>/kvcache)`; pid 1's view, the session's view and the MP
  server's own `/proc/<pid>/mounts` all showed the CIFS share at the mount point; the store's new chunk files landed on
  the share and the distro's free space stayed at 76 GiB. Second start, the distro held open so pid 1's mount survived:
  `cache-server share already mounted in systemd's mount namespace too` and `write probe ~328 MB/s (floor 100), through
  systemd's mount namespace, where the MP server writes`. The launcher's existing store tests
  (`seat_fg.kv-and-store.tests.sh`) pass unchanged as a non-root user, where the block stays off.
- **Where.** `setup/templates/vllm-seat/seat_fg.sh`.

### Fixed - the vLLM seat launcher bounds the guest page cache during the load, not only after it

- **What was wrong.** On WSL2 the launcher's page-cache watcher did nothing until the engine answered `/health`. vLLM
  reads the checkpoint through the guest page cache and keeps none of it mapped once the weights are on the cards, so for
  the rest of the load the whole checkpoint sat in the cache as a second copy, and guest cache is host commit. Sampled on
  the reference box: the engine read 19 GiB in 20 s, about 70 s before it answered, and that dead copy was the top third
  of the load's host peak (commit 49.5 -> 116.0 GiB at the peak, about 95 once serving). The peak is what a cold load has
  to fit on the host, so the contract door's host-RAM gate was refusing loads for memory nothing used.
- **What it does now.** Until the engine answers, the watcher looks every 0.5 s and drops clean cache once the file cache
  is over `SEAT_LOAD_CACHE_CAP_MIB` (default 1024) and 256 MiB above what the last drop left. It does not `sync` there (a
  checkpoint being read has no dirty pages, and `sync` walks every mount). At the first `/health` answer it syncs, drops
  once and logs `seat_fg: page cache bounded during the load: N drops, largest M MiB seen ...`; the first load-time drop
  logs one line too. Once serving it steps every 30 s against `SEAT_CACHE_CAP_GIB`, as before.
- **Why the loop is that tight.** The VM returns freed pages to the host 15 to 25 s late, so pages the guest touched and
  dropped stay host commit meanwhile. A loop that lets the cache grow by GiBs between drops still grows the VM.
- **Check.** A read test on the reference box, the cache's share only: the checkpoint's 18.1 GiB read to `/dev/null`
  inside the guest with a standalone copy of the loop beside it, growth of the VM's private bytes on the host over the
  read. No loop: +17.4 GiB (guest file cache 18.3 GiB). 4 GiB cap every 2 s: +9.5 (cache peak 5.2). 2 GiB cap every 1 s:
  +4.0 (2.8). 1 GiB cap every 0.5 s: +0.0, +2.0 and +0.9 over three runs (1.5), the read no slower (7.4 s). Then two
  whole cold loads of the seat under the new launcher, through the contract door and inside a GPU lease, host commit
  sampled every 2 s: the peak rose +55.3 and +53.4 GiB over the base (the old watcher: +66 to +72), +44.4 and +41.9 75 s
  after ready (as before). Weight read 13.4 and 13.7 s (12.3 to 13.0 s on the old launcher). The launcher logged
  `page cache bounded during the load: 39 drops, largest 18515 MiB seen` and `36 drops, largest 18497 MiB seen`.
- **What it does not do.** It cannot hold the cap during the weight read itself: vLLM maps the two shards while it copies
  them, mapped pages are not dropped, and the cache reached 18.5 GiB both times. What it removes is the copy left after
  that read, which used to stay through the compile and the profiling run.
- **Not changed.** Native Linux (the cache there is reclaimable kernel memory, not host commit), the serving-phase cap,
  and everything else in the launcher.
- **Where.** `setup/templates/vllm-seat/seat_fg.sh`, `docs/systems/gpu-lease.md`.

### Fixed - the agent seat's cold-load gate judges a stated commit against the commit limit and re-checks for up to a minute

- **What was wrong.** The contract doors' host-RAM gate on a cold load of the agent seat refused most contracts on a busy
  desktop box, for two reasons. The seat stated one figure (`agent_seat_host_ram_gib`), taken for both the touched set and
  the commit, with no commit stated, so the seat's commit was held to physical RAM less the headroom although it is a
  measured figure that belongs against the OS commit limit, as a stated `--ram-commit` is. And the gate was one look, with no
  wait and no relief: right after another model unloads, the host's memory takes up to about a minute to come back, and a
  contract arriving in that window was refused for a load that would fit seconds later.
- **What it does now.** A node can state the seat's commit with the new key `agent_seat_host_commit_gib`, read only together
  with `agent_seat_host_ram_gib`; the commit is then judged against the OS commit limit less the headroom, and the refusal
  says `the seat's N GiB and M GiB of commit`. Both contract doors (`runAgentTask` and the MCP `agent_run` door) now settle
  (`Manager.HostRAMSettle`): a refusal is re-read every 2 seconds for at most 60 seconds, never past the admission budget, and
  asks the WSL page-cache relief on each refusal when `gpu_hostram_wsl_cache_drop` is on. It stops early when the reading
  admits, when the host cannot be read or the need can never fit, or when the shortfall has not shrunk by 0.25 GiB in 10
  seconds. The wait is counted as admission time, not as cold-load time, and a refusal after a wait says how long it waited.
  `doctor`'s `seat ram:` row names the commit key, says it is ignored when set without the ram figure, and says where a
  stated commit is judged: only where the OS enforces a commit limit (always on Windows; on Linux with
  `vm.overcommit_memory=2`), as with `--ram-commit`. On a Linux node in mode 0 or 1, stating it leaves the touched set as
  the only line.
- **Not changed.** With `agent_seat_host_commit_gib` unset, the rule the seat is judged by is as before (the one figure,
  its commit held to physical RAM) and so is the refusal sentence, which gains only the `(after N s waiting ...)` clause
  when the door waited. A lane that declared host RAM still refuses at once, and one granted while the door waited
  refuses the load too. The seat's warm-back at a lease release still takes one look
  and does not wait (the lease it follows is still held); it now also asks the relief once on a refusal. The admission rule
  itself, the relief's rate limit and the lease wait loops are untouched.
- **Check.** Real runs of the built binary on the reference box, the seat absent and about 67 GiB committed. With the
  commit key unset the door waited 10 s, saw no progress and deferred: `host RAM: the host cannot take the seat's 56.0 GiB
  (seat): ... committed 67.5 of 127.7 GiB physical ... (after 10s waiting for the host to give memory back)`,
  `admission_wait_sec` 10.0. With a deliberately high stated commit (45 GiB touched, 80 GiB of commit) it deferred against
  the commit limit instead: `the seat's 45.0 GiB and 80.0 GiB of commit (seat): ... needs 80.0 GiB of commit, committed 67.2
  of 146.7 GiB commit limit, 8.0 GiB headroom (after 10s waiting ...)`. `doctor` printed the two-figure `seat ram:` row for
  that config and the `no commit is stated` row for the live one. Then two loads ADMITTED on a stated commit (45 GiB
  touched, 73 GiB of commit), the seat absent and 54 to 56 GiB committed, each one pinned-local contract through the door
  inside a GPU lease: `deferred` false, the seat cold-loaded and answered (281 and 399 s, the longer one with a cold
  compile cache). Measured over those loads: the host's commit peaked +53.4 and +55.3 GiB over the base and available RAM
  fell by at most 32.2 GiB, which is what a node sets the two keys from.
- **Where.** `internal/config/config.go`, `config.example.json`, `internal/hostneed/hostneed.go` (`SeatNeed`, `Need.HostLoad`,
  `Need.SeatRefusal`), `internal/gpulease/relief.go` (`HostRAMSettle`), `internal/pipeline/seathostram.go`
  (`SeatColdLoadAdmission`), `internal/pipeline/agenttask.go`, `internal/mcpserver/mcpserver_agentrun.go`, `gpu_drain.go`,
  `doctor_seathostram.go`, `docs/systems/gpu-lease.md`, `docs/OPERATOR-GUIDE.md`.

## [0.235.0] - 2026-11-21 - A loaded agent seat is no longer refused by its own host-RAM gate, and a stale card UUID is a named defect

### Fixed - a loaded agent seat is no longer refused by its own cold-load host-RAM gate

- **What was wrong.** Both contract doors (`runAgentTask` and the MCP `agent_run` door) put a run to the cold-load
  host-RAM gate when the admission pre-flight reported the seat "not ready" with no load in flight. The pre-flight
  matched `/running` rows by the seat's bound name and resolved an alias to its canonical id only when another model
  was mid-swap. On a box that binds its seat by an alias, a seat that was loaded and ready with nothing else swapping
  therefore read as not ready. The gate then judged the seat's whole footprint against a commit charge that already
  held the seat, and the contract was deferred in milliseconds as `capacity` with
  `host RAM: ... the seat was not loaded`.
- **What it does now.** The pre-flight resolves the alias whenever the seat's row is not found under its bound name
  and `/running` lists anything, and it reports a third fact, `absent`: the last reading established that no row is
  the seat's under any of its names. The doors gate only an absent seat. A seat that is loaded, loading, or whose
  state could not be told (a roster or `/running` read that failed) is not gated. An empty `/running` still costs no
  roster read.
- **Why it matters.** On the reference box the local seat deferred 786 contracts with this reason in five days
  against 37 local runs. 79 of the 345 deferrals after the serving log's first entry fell inside a window that log
  shows the seat ready. The remaining deferrals are the gate judging a real cold load on a host with more than
  about 64 GiB committed, which this change does not alter.
- **Check.** One real run on the reference box, the same pinned-local contract twice within four seconds while
  `/running` listed the seat ready and 92.1 GiB was committed. The 0.234.0 binary deferred it
  (`host RAM: the host cannot take the seat's 56.0 GiB ... committed 92.1 of 127.7 GiB physical ... the seat was not
  loaded`); this build answered it in one step. One test,
  `TestALoadedSeatBoundByAliasIsNotReadAsAbsent`, drives the exported pre-flight with that shape and its control.
- **Where.** `internal/pipeline/agenttask.go` (`awaitSeatAdmissionLoad`), `internal/pipeline/seathostram.go`,
  `internal/mcpserver/mcpserver_agentrun.go`, `docs/systems/gpu-lease.md`.

### Fixed - a configured GPU UUID that no live card has is now a named defect in doctor, `gpu status` and the offload_status brief

- **What was wrong.** After a card was replaced, its UUID stayed in `gpu_comfy_order` (and in every other setting that names a card by UUID,
  and in the `CUDA_VISIBLE_DEVICES` of the llama-swap seats), and each reader degraded on its own, quietly: the ComfyUI order was dropped
  with one `note:` line, card-scoped media leases fell back to whole-node holds, and a seat whose only pin was the missing UUID saw no CUDA
  device and loaded on the CPU. `doctor` passed, and no field told an agent to act.
- **What changed.** One check holds every UUID-valued setting (`gpu_comfy_order`, `primary_gpu_uuid`, a layer's `display_device`, `devices`
  and seat `device`, and the serving config's seat pins) against the card table (`gpuprobe.CheckRefs`, `Config.CardRefs`). `doctor` prints a
  `card refs:  FAIL` row per stale UUID (the setting, the seats, what the setting does meanwhile, the live cards the stale settings do not name, the fix)
  and exits non-zero; `gpu status` and `gpu cards` print the same as a `DEFECT:` block; `gpu status --json`, `gpu cards --json` and the
  `offload_status` brief's `gpu_cards` carry `card_refs` with `state` `none` | `ok` | `stale` | `unknown`. A card table that cannot be read is
  `unknown` and flags nothing as stale. A box whose config names no card by UUID reads no GPU and prints nothing new.
- **Not changed.** No verb rewrites a card UUID in the config: the fix is a hand edit of the setting the row names (a new `gpu_comfy_order`
  is measured with a `CUDA_VISIBLE_DEVICES=<uuid>` probe first). Seats are read only when `serving_config_path` is set, and a pin a macro
  writes is judged by `audit-yaml` (`pin-unresolved`), not here.
- **Check.** `doctor` and `gpu status` run on a temp config (`--config`) naming a made-up UUID in `gpu_comfy_order` and in three seats of a temp
  serving yaml, against the real card table; docs: `docs/systems/gpu-lease.md`, `docs/OPERATOR-GUIDE.md`, `docs/systems/mcp-server.md`.

## [0.234.0] - 2026-11-12 - Research digests that are right stop failing, and every failure class has a cause

### Fixed - the failure register files 31 more rows under the class that names them, and the four classes it had not investigated now carry their causes

- **What was wrong.** After the last release 30 failure rows still sat in `other` and 3 in `poll_deadline`, and four classes read "not investigated" (`failed_verification` 357 rows, `other`, `poll_deadline` 3, `stall_cold_load` 4). The rows in `other` were lane refusals and transport faults whose sentences or error classes no rule named. The 3 `poll_deadline` rows were not that class: each ends on a last poll error, so the node had stopped answering, not kept working past the allowance. One audio row was filed `failed_verification` though the audio was never judged (ffmpeg or ffprobe was missing).
- **Where each row now goes.** `no node that answered is called ...` (8 rows) is `node_busy`, the class the lane's own defer already files for new rows through its wire class. A dispatch whose connection could not be made (1), `N consecutive poll failures` (1), `rendered the job but fetching it failed` (1) and the 3 poll-deadline rows with a last poll error are `node_unreachable`. Error class `no_node_configured` (2) and the audio QA's missing-ffmpeg dead air (1) are `config`. `media convert: convert: in and out are required` (1) and error class `lint_errors` (1) are `bad_input`. `reasoning tier: low classify confidence ...` (3) is `abstention`. Compose's `check_failed` (5) is `failed_verification`, and the browse door's `blocked` (4) is `abstention`.
- **Two readings that are a choice.** `rendered the job but fetching it failed` is `node_unreachable` (the fetch dropped), with `infrastructure` the other reading because the render itself succeeded. Compose `check_failed` is `failed_verification` (the lane's own checks of the composition failed), with `bad_input` the other reading because the caller wrote the composition. Both are one-line rule changes.
- **The browse `blocked` rows.** `browse: blocked: the model or the loop reported no progress` (4 rows, one caller retrying within 4 minutes) is `abstention`: the loop ended with no usable answer. Why the page could not be driven is a separate question the row cannot answer. It is a prefix rule on the door's own sentence and not an error-class entry, because the word `blocked` means other things elsewhere; the prefix is reached because the error class is not in the table.
- **Left alone on purpose.** The 3 `generate_svg` rows with no reason, no reason code and no door cannot be traced. `other` is 3 rows.
- **How.** Each rule needs the writer's own fixed words. `media convert: convert: in and out are required` and `reasoning tier: low classify confidence ` are matched as whole sentences, not as the bare prefixes `media convert:` and `reasoning tier: `, because `media <op>: ` also wraps what ffmpeg reported and `reasoning tier: ` wraps other verifier wordings. Three new error classes are in `errClassCodes`; the dispatch, poll-failure and fetch sentences are in `legacyReasonCode`; the poll-deadline and audio rules are in `RefileStamped` and each needs both the old stamp and the writer's sentence, so no other row of those classes moves. The pin test `TestEveryCoreErrClassHasALedgerReasonCode` listed every error class but `no_node_configured`; it does now.
- **Causes.** `internal/ledger/rootcause.go` now holds the findings, with their counts and the day measured, and says where the evidence stops. `failed_verification` is a harness defect for the research lane's own checks: of 357 rows, 307 are those checks rejecting answers that were right or honest, of which 202 are established by comparing the digest to the page and 105 rest on the seat's own statement; 10 are seat misses, 4 a caller regex over-escaped, 1 a misfile, 35 undetermined. `poll_deadline` is an upstream node that stopped answering (why is not settled). `stall_cold_load` is one placement and filing defect on 2026-11-04: the placer put a long-context subtask on a seat that shares the pair's cards with the pool seat, and the monitor filed the wait behind the swap as a cold-load stall. `other` is a bundle of misfiled sentences, not one cause. The research acceptance fix ships in the same release: a digest that quotes its page is excused from the page-word tripwire, `research.Build` derives a `nonempty:` check over the caller's required fields in place of `min_items:<first required array>:1`, and an HTML page under 150 characters of text is refused before dispatch as a skipped source. An offline replay of the saved pages and answers (which reproduced every saved verdict, 356 fail and 4,622 pass) gives, of the 356 failed rows with a job id, 167 now pass, 16 are refused as pages with no content and 173 still fail (10 not research); of the 4,622 passes, 4,513 still pass, 109 are refused as pages with no content and none fails. Rows already written keep their class, so none of the register's 30-day counts changes from it. The follow-ups the entry still names (count the call's own siblings in `pairLong`, record the answer and the acceptance kind on the ledger row, stop stamping a poll deadline with a last poll error as `poll_deadline` at the writer) are not made here.
- **Docs.** The catalogue copy and the rule lists on `docs/systems/failure-register.md` match the code; `causes_not_investigated` is empty in the window.
- **Check.** The built binary and the installed one, both read-only on the real ledger, `ledger --failures --since 30`: 2,566 failure rows of 8,785 job rows in both, the sum over classes unchanged. `other` 30 to 3, `poll_deadline` 3 to 0, `node_busy` 704 to 712, `node_unreachable` 3 to 9, `failed_verification` 357 to 361, `abstention` 221 to 228, `config` 32 to 35, `bad_input` 2 to 4; every other class is unchanged. `causes_not_investigated` went from `failed_verification`, `other`, `poll_deadline`, `stall_cold_load` to none. Two further rows of the `no_node_configured` class are measurement runs the register leaves out.

### Fixed - the research lane stops failing digests that are right: a digest that quotes its page, an honest "none", and a page with no content

- **What was wrong.** In the 30 days to 2026-11-12, 346 of the 356 `failed_verification` rows with a job id were research pages, and three checks the lane writes itself were failing answers that were right. (1) The page-word tripwire (`docanchor`) takes twenty-four prose words of the page that the goal does not contain and asks the loop's final prose to restate one; a digest of a narrow goal restates the goal's words and the page's figures, so 282 digests failed it, and the digests of 187 of them hold strings found on the page word for word. (2) A caller's schema that lists an array in `required` got `min_items:<first required array>:1`, which failed the digest the goal asks for when the page has no such content (an empty list and a sentence that says so): 70 digests failed it, and 64 of those failed nothing else. (3) A page with no content (a title, a cookie gate, a login wall) was dispatched as a full run: 16 of the failures and 109 of the passes were pages under 150 characters. Each acceptance-only failure discarded a whole run and was not retried.
- **What changed (1).** `delegate.DigestGrounded` excuses a failed fingerprint, in the same place and for the same reasons as the honest-absence excuse (so the merge gate, the quarantine and the retry rule read one answer), when the decoded digest holds one string of at least 60 characters, or two different strings of at least 15, found in the contract's own context documents with the quote check's lookup (case, spacing, quote marks and dashes set aside). A string the goal also contains counts for nothing, so the goal echoed back, the page's title and URL and sentences pasted into the goal cannot ground a digest. It only excuses: the node that wrote the digest is neither struck nor counted as passing.
- **What changed (2).** `research.Build` derives `nonempty:<f1>|<f2>|...` over the caller's required fields (a value in any one of them) in place of the item count, for a schema that lists an array in `required` and for no other. It fails a digest silent in every required field, and can only fail what the item count failed; a caller who wants items writes `min_items:` themselves.
- **What changed (3).** `research.Build` refuses an HTML page whose text is under `research.MinPageRunes` (150 characters) before any seat is spent on it: a skipped source with `error_kind` `empty_page`. JSON, plain text, feeds and subtitle tracks are never refused by length. A skipped source writes no ledger row, as for every other skipped source; `bad_input` is the class a row would carry.
- **Thresholds, and the data behind each.** The 60 and 15 characters and the two strings come from a grid of rules scored on the 282 fingerprint failures and on pairs of each of the 4,968 digests of those 30 days with three pages of other sites and up to three of the same site: a digest paired with an unrelated page of another site is grounded in 7 of 14,904 pairs (0.05 %), against 0.2 to 1.2 % when short figures also count; 11 % of same-site pairs are grounded (shared footers, price tables, one page under two addresses), which is why the rule is an excuse for a digest written from this page and not a proof against its own site. The 150 characters stop where nearly all that is refused is a shell: of the 109 passing pages that were not JSON, a handful were short real text.
- **Check.** An offline replay of the saved pages and answers through `research.Build` and the merge gate (`delegate.EvalAcceptanceGraded`), read-only on the ledger and the delegation log. The original code reproduces every saved verdict (356 failed rows fail, 4,622 passed rows pass). With the change: of the 356, 167 pass (125 of the 282 fingerprint failures by quoting the page, 42 of the 64 item-count failures), 16 are refused as pages with no content, 173 still fail (10 are not research); of the 4,622 passes, 4,513 still pass, 109 are refused as pages with no content and none fails. Planted negatives from real rows: a digest paired with another site's page and rejected by the fingerprint stays rejected (0 of 200 newly accepted by the grounding rule), digests whose strings were altered so they are not on the page stay rejected (0 of 176), a silent empty digest fails (0 of 200 with a closing word), the goal echoed back fails (0 of 100). The known limit, as before and now for caller schemas too: a seat that says "none" for a page that holds the items is believed (200 of 200 planted pass the fingerprint through the honest-absence excuse; 24 of them, under a caller's schema, were failed by the item count before). One test drives the lane's public path with a page and digest per case.
- **Docs.** `docs/systems/mcp-server.md` (research acceptance, the derived check, skipped sources). The two tests that pinned the item-count check now pin the any-of check.

## [0.233.0] - 2026-11-12 - Ledger rows carry their build, failure classes carry a cause

### Fixed - the failure register files a lease hold, a loop cancellation and a node's folder fault under the class that names them

- **What was wrong.** Three writers filed real failure rows under a class that does not describe them, and two sentences sat in `other`. A delegation to a local seat held by a text lease (`local seat reserved (gpu lease ...)`) was `infrastructure`, though it is a capacity hold and not a fault. The agent loop's `agent loop: canceled (the parent context ended ...)` was `budget`, though the closed set has `canceled`. A node's own folder failure (`agent contract: creating pipeline-jobs dir: ...`, which reaches the delegator as an ack-time 400) was `dispatch_refused`, a class defined as a fact about the request or the credentials, though the fault is the node's configuration. In `other`, a node's `a text lease holds its card; it may take the call later` is a capacity signal, and the browse door's own typed errors name classes.
- **Where each now goes.** The lease hold is `node_busy` (the class defined as the seat or card being held by other work; `capacity_wait` is the delegator finding no node with room, a different cause with a different fix). The loop cancellation is `canceled`. The folder fault is `config` (the node's configured home does not exist on that machine; `infrastructure` is for a part of the stack that failed while configured right). The node's lease sentence, matched whole, is `node_busy`; the browse door's `BROWSER_UNAVAILABLE` and `DECISION_UNAVAILABLE` are `infrastructure`, `HOST_NOT_ALLOWED` is `contract` and `budget` is `budget`. The browse door's `blocked` ties to no one class and stays in `other`.
- **How.** One function, `RefileStamped` in `internal/ledger/reasoncode.go`, holds the three misfilings, each needing both the old stamp and the writer's own sentence. `Record` applies it when it settles a row's code, so new rows are stamped right; the register applies it when it reads, so rows already in the ledger are counted right (they count in `class_derived_rows`; the ledger file is not rewritten). The five other sentences are rules in `DeferCode`. The wire defer class of the lease-hold defer is unchanged, so the exit code and the run summary still count it as infrastructure. No class is renamed and the JSON shape of `ledger --failures` is unchanged.
- **One exception, on purpose.** A lease hold whose remote fallback failed on a fault (every remote failed its health probe, no remote is configured, none passed the capability gate, or one advertises no context ceiling) stays `infrastructure`: a held local seat must not hide a dead or misconfigured fleet. A row that names a fault keeps the fault class even when other remotes were only full. On the real ledger, 30 days: of the 72 lease-hold rows the report counts, 55 name only remotes without room and move to `node_busy`; 17 also say another remote failed its health probe and stay `infrastructure`.
- **Docs.** The root-cause entries in `internal/ledger/rootcause.go` and the table on the failure-register page say what was fixed and that older rows are corrected at read time.
- **Check.** The built binary and the installed one, both read-only on the real ledger, `ledger --failures --since 30`: 2,566 failure rows of 8,784 job rows in both, no row added or lost. `infrastructure` 195 to 140, `budget` 250 to 236, `dispatch_refused` 145 to 115, `other` 55 to 30, and `node_busy` 628 to 704, `canceled` 29 to 46, `config` 2 to 32, `contract` 4 to 5. Every other class is unchanged, and the stack-fault share falls from 0.1142 to 0.1044 because the lease holds were counted as stack faults before.

### Added - ledger rows and trace-corpus rows record which build produced them, and `ledger --failures --by-build` splits failures by build

- **Ledger stamps.** `Record`, the one path every ledger row takes to disk, stamps the build of the writing process from the same self-hash and under the same names as the delegation log: `harness_build_sha256` on a row for work the process ran itself, `delegator_build_sha256` on a delegator's row (a delegation row and its dispatch marker, and any row naming a remote node). A delegation row also carries the executing node's `harness_build_sha256` and `seat_config_sha256` from the node's result, and the node's own agent row carries `seat_config_sha256`, both only when the seat served. All three are omitted when empty; older rows still read and simply have none. No caller of `Record` changed except the delegate runner and the agent task, which hand over the two values only they hold.
- **Trace corpus.** `trace-corpus harvest` copies `delegator_build_sha256`, `harness_build_sha256` and `seat_config_sha256` from the delegation-log row into the corpus row, omitted when the log row has none. Before this the delegator build was on 17,054 of 17,095 log rows and on none of the 12,322 corpus rows.
- **Reader.** `local-offload ledger --failures --by-build` adds a `builds` key (build, job rows, failure rows, per-class counts) and a short table on stderr. A row is bucketed by the build that ran the work, else `delegator:<hash>`, else `unstamped`; the buckets add up to the report's job and failure totals. Without the flag the output is unchanged.
- **Docs.** The failure-register, mcp-server and self-improvement pages now say exactly which rows carry which stamp.
- **Check.** Built binary on the real ledger, read-only: `--by-build` puts all 10,942 failures (of 27,908 job rows) under `unstamped`, totals equal to the unsplit report, every other key identical. A classify call and two local delegations through the same binary into a scratch ledger wrote rows with the stamps, and the split showed them under that hash. `trace-corpus harvest` of the real delegation log into a scratch file: 12,291 of 12,329 corpus rows carry the delegator build, 11,652 the executing build, 10,645 the seat config.

### Added - the recipe proposer's trigger is a printed count of measured runs, and every failure class carries a root cause and an action

- **Proposer trigger (ADR 0036, amendment 2026-11-12).** The trigger for building the recipe proposer read "trace-bearing runs in the hundreds", and the corpus has 10,766 of those. The runs a proposer can learn from carry a measured pager report (`pager.measured_runs`: the loop evicted something, so the re-fetch question has an answer for that run), and the corpus has 31 of 12,332. The trigger is restated on that count, as a dated amendment, and the verb prints it: `trace-corpus trigger --corpus FILE` prints JSON (`needed`, `have`, `met`, the trace-bearing and total counts, the largest single seat's count) and `trace-corpus readout` prints the same as one stderr line. On the real corpus it reads `needed 100 / have 31 / NOT MET`; the largest single named seat has 10. The readout report itself is unchanged, so a frozen baseline still reproduces. The seat's frozen pre-registration, the other half of the trigger, is not in the corpus and is not judged. No proposer is built.
- **ADR 0091** is Accepted: the verb, the harvest, the readout and the pager and pass-count recording shipped in 0.206.0. Its status note records that the pager gate now reads `BELOW_GATE` on 31 runs (8 of 86 evicted payloads re-fetched) where its first readout read `NO_DATA`, and that 31 runs do not settle the `edit_context` question.
- **Root causes.** `internal/ledger/rootcause.go` holds, for each of the 31 failure classes, a cause kind (capacity signal, node configuration, harness defect, caller contract, upstream service, unknown), a root cause, the evidence (the emitting function and the 30-day count) and an action. `ledger --failures` prints them with each class as `classes[].cause` in the JSON and as text on stderr, with `causes_not_investigated` listing the open classes present in the window; the existing fields are unchanged. Where the code and the rows do not settle a cause the entry says `not investigated` and what would settle it: 15 of the 31 classes (4 of the 19 in the last 30 days), never a guessed cause. The table is on the failure-register page.
- **Check.** Built binary on the real corpus and ledger, read-only: `trace-corpus trigger` prints `needed 100 / have 31 / NOT MET` of 10,766 trace-bearing and 12,332 runs, matching the installed 0.232.0 build's counts; `ledger --failures --since 30` prints all 19 classes in the window with cause and action, 4 not investigated (`failed_verification`, `other`, `poll_deadline`, `stall_cold_load`), and every pre-existing field matches the build before the change apart from live rows written in between.

## [0.232.0] - 2026-11-12 - the self-improvement instruments report what happened: trace-corpus guards, failure classes, selftest could-not-judge

### Fixed - the self-improvement instruments report what happened (trace-corpus guards, failure classes, selftest could-not-judge)

- **`trace-corpus`.** `freeze` creates its baseline exclusively and refuses a path that exists (exit 2, the way `gate freeze` refuses one), where it used to replace it silently. `harvest --since` and `--until` must be real `YYYY-MM-DD` dates with since not after until, and are refused with exit 2 otherwise: a typo such as `2026-11-1` used to keep the wrong shards, and `11/01/2026` kept all of them, both with exit 0. `help`, `--help` and `-h` print the usage with the flags of every mode and exit 0 (they exited 1 with no flag list).
- **Failure classes, written.** The remote lanes (vision, text, speech, media, compose), the composite image row and the accelerator forward now stamp the reason code from the defer class the result carries (the error class and the harness's own sentence first, the class when neither names the row). Their capacity and placement defers were filed `other`: 154 of the 157 `other` rows in a 30-day register. A deferred row whose writer gave no reason is filed with the reason `deferred: no reason recorded` instead of an empty string.
- **Failure classes, read.** Rows written before the stamp are classed from sentences the harness itself writes and that map without doubt to one existing class: `wall timeout after`, `step budget exhausted` (budget), `output failed schema` (abstention), `failed verification:`, `seat down:`, `queue deadline after` (queue_deadline, or queue_withdrawn when the node confirmed the withdrawal), `stalled: no progress` (the stall class of the phase), the lane's `no fleet node ...` placement sentences (no_eligible_node) and a dispatch refused with 503 or 429 (queue_full). A deferred row already stamped `other` is read through the same rules (`other` is the stamp for "no member named it", so it is the one stamp read again); every other stamp is read as stamped. Ambiguous sentences stay `other` and are listed in the register page.
- **`gate selftest`.** A scorer whose seat call deferred or failed (a GPU lease held, a seat down) could not judge: the verb exits 2, writes no receipt, leaves an existing `--out` file alone and names the defer reason. It used to report a mis-ranked scorer with exit 1 and a `passed: false` receipt that replaced an older `--out`. The A/B (`compaction-eval ab`) still scores such a call 0.
- **Small fixes.** The top-level `ledger` usage line lists `--failures`, `--table` and `--include-test-traffic`; the `recipe-audit` help ends its exit-code block and its usage line lists `--config`; `.gitattributes` forces LF on `internal/eval/*.json`, so the embedded gate schema, and the build that prints it, no longer depend on the builder's line-ending setting.
- **Docs.** The self-improvement, measurement-gate and failure-register pages are corrected: no part is "proposed" that is merged, the review handler's file and the recipe and reducer code are in the source map, `freeze` sorts (and refuses only an empty list, a repeated id or an empty id), the review evidence file is mode 0600 on POSIX and takes its folder's access list on Windows, the register has no owner column, and the docs lint test the pages cited no longer exists.
- **Check.** Built binary against the real delegation log and ledger: `trace-corpus freeze` onto an existing baseline is refused with the file unchanged, `harvest --since 2026-13-45` is refused with exit 2, `--help` exits 0 with the flags; `ledger --failures` puts the whole-ledger `other` share at 10.6 % (1,160 of 10,900 failures) where the installed build reads 45.4 % (4,949), and the 30-day `other` count at 55 where it reads 157; `gate selftest` against an unreachable seat exits 2 with no receipt and an untouched `--out`, where the installed build exits 1 with `passed: false`.

## [0.231.0] - 2026-11-11 - an accelerator answers while the node's GPUs are leased, and a shared accelerator tool falls back to the next device

### Fixed - an accelerator answers while the node's GPUs are leased, and a shared accelerator tool falls back to the next device

- **Why.** Two rules kept accelerators idle while callers waited, both seen 2026-11-11. A text lease on a node's GPUs made `/fleet/dispatch` refuse every forwarded accelerator call with `node leased` for the whole measurement window, although an `accel` job runs on an NPU or TPU and never on a leased card. And a shared tool (`offload_object_detect`, `offload_classify_image`, `offload_image_embed`, `offload_semantic_segment`) had one owner and no second choice (ADR 0068: "nothing falls back at call time"), so with the owner's node off or refusing the tool deferred while two other devices that serve the same name were reachable.
- **What it does: the lease.** A GPU lease never refuses an `accel` job (`fleetnode.textLeaseAgainst`). Every other task type keeps its reading, and the lease is published in health as before.
- **What it does: the fallback.** The owner of a shared tool is tried first. When it cannot take the call (a defer, or a sidecar refusal about the device such as a missing model or a disabled NPU), the call runs on the next device that serves the name, in the listed order, through that device's own tool row and with only the arguments its schema declares. The answer carries `fallback: {from, reason, served_by}`; when no device answers, the owner's defer carries `fallback_tried`. A refusal of the caller's input is the answer and is not retried elsewhere. Nothing is remembered between calls. Both surfaces (the MCP tools and the agent loop) use one function, `agent.AccelFallback`, and a node running a forwarded job still cannot forward again.
- **Embeddings.** `offload_image_embed` and `offload_text_embed` move to another device only when the caller passes `any_space: true`, because that vector is in another space; without it the defer carries `fallback_withheld`. The argument is added to the schema only on a box where a fallback device exists.
- **Safety.** One security pass ran on the change; both findings are fixed here. A fallback could hand `out_path` to a device whose sidecar checks nothing: the Coral's `semantic_segment` overwrote any path it was given, the caller's own image included. The fallback now applies the lane's rule before any device runs (`out_path` is never the input image, its directory must exist, an existing target is replaced only when it is a regular PNG file; otherwise the defer carries `fallback_withheld`), and the Coral sidecar applies the same rule itself and writes through a temporary file. A fallback device that answers JSON `null` is a defer, not a crash.
- **What a caller sees.** A tool with a fallback device carries a `FALLBACK:` sentence in its description (kept by the compact tools profile), and `offload_status.accelerators.<id>.fallback_for` lists the names a device answers for another owner. A box with one device, or with no shared name, advertises exactly what it did.
- **Check.** Two tests, one per incident: an `accel` dispatch under a text lease is admitted while an image job on the same node is still refused, and through the MCP surface a tool whose owner has no node to reach runs on the next device with the owner named, an embedding stays put without `any_space`, and `any_space` never reaches a sidecar.
- **Docs.** ADR 0102 (supersedes one consequence of ADR 0068), `docs/systems/accelerators.md`, `docs/systems/gpu-lease.md`, the operator guide's lease paragraph.

## [0.230.0] - 2026-11-11 - release: 0.230.0

### Fixed - a Windows swap sees a node started through a junction

- **Why.** On Windows, llama-swap's live directory is a junction into its generation directory (`<home>/llama-swap` -> `<home>/llama-swap-versions/<id>`). The process finder compared the path CIM reports, which is the path the process was started through (the junction), with the generation path the swap names, by spelling. The two never matched. Measured on a Windows node: the swap restarted llama-swap, and both the post-restart check and the rollback's check reported "no process appeared" against a running node.
- **What it does.** The finder fetches processes by file name and then matches a path by the file it names (`os.SameFile`). It still accepts an exact spelling. A junction or symlink on either side, or a short 8.3 name, now matches. A process whose path the OS will not give is still returned as unreadable, as before. The Linux finder already resolved links.
- **Where.** `internal/nodeswap/deps_windows.go` (`findProcessesByExeWindows`, `sameExecutable`).
- **Check.** One Windows test starts a real process through a junction and asks the finder for both the junction path and the generation path. On the old code it fails ("not found in []"); with the fix it passes.

## [0.229.0] - 2026-11-11 - release: 0.229.0

### Fixed - an engine swap run under `gpu reserve` no longer waits for its own lease

- **Why.** A single-file swap (`update --component llama-swap`) waits for every live GPU lease before it stops the daemon. Run under `gpu reserve -- local-offload update ...`, the way a fleet sweep wraps every engine row, that wait included the wrapper's own lease. The wait could only time out: after three minutes the verb answered "inconclusive: the node did not go idle in time, nothing changed", exit 0, with nothing swapped. Measured on a Windows node: the llama-swap row exited 0 on every pass and the binary stayed on the old release. Every llama-swap row that carries a lease had the same problem.
- **What it does.** The lease reader used by the swap's idle wait skips the one lease this process runs under (`GPU_LEASE_EPOCH`, which `gpu reserve` hands to its command). The epoch is compared, so a stale variable exempts nothing, and every other lease still holds the swap. If only its own lease is live, nothing holds it.
- **Where.** `internal/nodeswap/deps.go` (`inspectGPULease`).
- **Check.** One test with a real lease in a scratch state dir: under another lease's epoch the lease still holds; under its own epoch nothing holds and `splitLeases` holds nothing.

## [0.228.0] - 2026-11-11 - a forwarded accelerator call writes its mask or depth map on the caller's box instead of returning the bytes

### Fixed - a forwarded accelerator call writes its mask or depth map on the caller's box instead of returning the bytes

- **Why.** A fleet accelerator tool called from a box without the device (the Axera card's `offload_segment`, `offload_semantic_segment` and `offload_depth`, the Coral's `offload_semantic_segment`) answered with the node's PNG as 40-110 KB of base64 inside the tool's answer (`mask_b64`, `depth_b64`), wrote no file, and dropped the caller's `out_path`, although each tool says it writes a PNG and returns its path. Seen 2026-11-11 driving the Axera card from the delegator.
- **What it does.** Before the answer is returned, every file the node shipped back (`<stem>_b64` + `<stem>_name`) is written on the caller's box and `<stem>_path` names it: at the caller's `out_path` when there is one shipped file, otherwise beside the caller's image as `<image>.<kind>.png`, the local lane's default. The bytes leave the answer.
- **Safety.** The landing name is built on the caller's box: the node only contributes `<kind>`, a plain word, and a result key that is not a plain word is dropped, so a node's answer can never name the caller's image, a sibling file or another directory. `out_path` is never the input image (an agent-loop model could pass both the same) and its directory must exist, as for the sidecars. Only PNG bytes land; an existing file is replaced only when it is a regular PNG file, never a symlink or any other kind of file (the sidecars' own `out_path` rule), and a file that cannot land leaves `<stem>_error`. The MCP surface and the agent loop both forward through this path. One security pass ran on the change; its two findings (a node-chosen key climbing out of the image's directory, a node-chosen name replacing the caller's image) are fixed here.
- **Docs.** `docs/systems/accelerators.md` (Phase B, step 4).

## [0.227.0] - 2026-11-11 - a remote image call that names a family goes to a node that serves it

### Fixed - a remote image call that names a family goes to a node that serves it

- **Why.** `generate-image` (single and `--batch`, `--route remote`, or `auto` on a machine with no image lane) with a named family that only some fleet nodes define was sent to the first node that could take an image job, without asking whether it serves the family. That node answered `unknown image family "F" - this node serves ...`, the row failed, and a later node that does serve it was never tried. Measured on a fleet of five: with `--family` naming a family only the last node advertised, both rows of a batch failed on the first node, and the same batch with `--remote <that node>` rendered both.
- **What it does.** The node pick (`pickNodeFor`) now leaves a node out when it does not serve the named family, by its own advertisement: the route `generate_image:F` CONFIGURED, or `F` as the name of its default binding (`image_families`, or the default row of `image_recipes`) with `generate_image` CONFIGURED. A node that lists its bindings without `F` is a named miss and the next node is tried; a node that publishes no family names stays unknown, not refused. A call with no family is unchanged. With no node left the defer says `no fleet node serves image family "F"; nodes that do: ...` and, when every node is left out for configuration, files `no_node_configured` so a batch stops waiting.
- **Where.** `internal/mediaremote/identity.go` (`imageFamilyMiss`, `need.imageFamily`), `internal/mediaremote/mediaremote.go` (`pickNodeFor`). The ticket, `--spill` placement and generative edit already matched a node on its published recipe and are unchanged.
- **Check.** Two fake nodes through `Run` with route remote: the family only the second advertises was sent to the second and never to the first; a family neither serves was refused by name with nothing sent.
- **Docs.** `docs/systems/media-generation.md` ("Which node").

## [0.226.0] - 2026-11-11 - a render that decodes to pure noise is a failed job, not a rendered one

### Fixed - a render that decodes to pure noise is a failed job, not a `rendered` one (and `--resume` no longer skips it)

- **Why.** `generate-image` (single and `--batch`, local and `--route remote`) called an image rendered when the file existed, was not empty and decoded, without looking at it. A fleet node's sd.cpp render produced pure decoded noise for 17 of 43 frames; every one came back `ok:true`, verdict `rendered`, and `--resume` then skipped them as done.
- **What it does.** Every picture a diffusion render commits is judged by one detector (`internal/imagegen/noise.go`): luma averaged over whole 16 px and 8 px cells, then the lag-1 correlation of neighbouring cells (horizontal and vertical pairs pooled). It is decoded noise when that is under 0.3 at 16 px and under 0.6 at 8 px, and at least 90 % of the 16 px cells are busy inside (luma standard deviation above 24 of 255). Measured on real files: the 17 noise frames scored at most 0.149 and 0.452 with at least 96.7 % busy cells, and 400 real renders (contact sheets and strips included) at least 0.578 and 0.721; sparse pictures (a star field, line art, text, one line on black) have uncorrelated cells but 1 % to 66 % busy, so they stay pictures. A canvas with a side under 256 px, a file that does not decode, and a blank image are not judged.
- **Where.** Every batch row in every mode is `failed` with the correlations as its error, and the file is moved aside as `<out>.noise` so nothing is left at `out`. `--resume` and `--dry-run --resume` do not take a noise file for finished, so a rerun renders it again and repairs noise files an earlier run left behind. A node's file is judged before it lands, so it never replaces a good file at `out`; the call ends as an `abstention` defer (not `infrastructure`: the node is not marked broken, and the job is not sent again). A single generate, generative edit or inpaint call defers the same way and records no success. Upscale, deterministic `edit-image` and run-graph outputs are not judged.
- **Check.** The detector was run over the two real sample files (noise judged noise, clean not) and over every file of the 17-frame noise set (all 17 noise) and of 44 clean frames (none), and over synthetic sparse pictures (none).
- **Docs.** `docs/systems/media-generation.md` ("A picture of noise is not a render").

## [0.225.0] - 2026-11-11 - a lease waiting for host RAM can ask the WSL VM to drop its page cache

### Added - a lease waiting for host RAM can ask the WSL VM to drop its page cache (`gpu_hostram_wsl_cache_drop`, off by default)

- **Why.** On a Windows host the WSL 2 VM's page cache (files a distro has read) is committed memory to the host, and no Windows reclaim touches it. On the reference box WSL's own reclaim left about 25 GiB of it in place for over 40 minutes while a render's lease waited on host RAM with no seat loaded. One manual drop moved the host's commit from 127.0 to 103.2 GiB and the render started.
- **What it does.** With `"gpu_hostram_wsl_cache_drop": true`, a request refused on host RAM that will keep waiting (the grant's queue wait, and the wait after `--unload-seat`) asks once, in the background: it reads `/proc/meminfo` through a distro that is already running (it never starts one), and only when the cache a drop can free (`Cached` less `Shmem`) covers the request's shortfall does it run `sync` and `drop_caches=1` as root. Every process on the box together makes at most one attempt a minute (a stamp file beside the lease directory). Each drop writes one stderr line with the droppable cache before and after; a failure writes one line too. The next tick's reading of the host is what admits the request.
- **Where it does nothing.** Off Windows, with no running distro, under an account that sees none, when the droppable cache does not cover the shortfall, for a request with no `--wait`, and for the agent seat's cold-load gate (a single check, not a wait).
- **Docs.** `docs/systems/gpu-lease.md` ("The WSL VM's page cache"), the key's row in the operator guide, `config.example.json`.

## [0.224.0] - 2026-11-11 - the Axera AX650 NPU card is the fourth accelerator, with ten tools, card telemetry and boot tuning, and a fleet accel job can no longer point a node's tool at the node's own files

### Added - the Axera AX650 NPU card is the fourth accelerator: ten tools, card telemetry, boot tuning, OCR on the card and in the fleet

- **What it does.** `axera-ax650` is an AX650-class NPU on an M.2 card with its own 4 GB (2944 MiB CMM), so its models never use host RAM or VRAM and run while the GPUs serve LLMs. Detected on Linux from `/proc/bus/pci/devices` (`1f4b0650` with the driver `ax_pcie_dev_host`), fleet-visible, served by an on-demand loopback sidecar (`accelerators/axera/`, port 18816, `axera_endpoint`, `axera_sidecar_cmd`, `axera_timeout_sec`, `axera_idle_sec`, `AXERA_HOME`, `install seed --axera-home`). Ten tools on publisher-compiled, licence-clean models: `offload_object_detect` (RF-DETR small), `offload_classify_image`, `offload_image_embed`, `offload_text_embed` and `offload_zero_shot` (SigLIP2, one 768-d space), `offload_semantic_segment` (DeepLabV3+), `offload_segment` (RF-DETR plus MobileSAM), `offload_depth` (Depth Anything 3), `offload_pose` (RF-DETR plus RTMPose-M), and PP-OCRv5 through `offload_ocr` with `engine:"npu"`.
- **Telemetry.** The card's temperature, loads, CMM, clocks, thermal trips, PCIe link and AER counters, per-process CMM and the host's fans are read through the AXCL runtime library in a child process (not the single-instance vendor CLI) and show in the sidecar's `/health`, `axera-http.sh --telemetry` (works while the sidecar is down), `offload_status` (`telemetry`, `telemetry_source`, `telemetry_error`), `/fleet/health` `accelerator_telemetry`, and the fleet UI and `top` line.
- **Tuning.** `axera-http.sh --apply-perf` pins the card CPU to its top step at every sidecar spawn, and `axera-perf.service` does it at boot; the NPU and NN-bus clocks already ship at their maxima. Measured, the pin is worth at most about 4 % and only on small models: latency is bound by the NPU and the PCIe Gen2 x2 link.
- **OCR and the fleet.** `offload_ocr` `engine:"npu"` goes Hailo first, then this box's Axera card, then a fleet node's (`fleet_accelerators`), else a defer; before, it was Hailo-only. The `accel` fleet task now returns every `<stem>_path` file the tool wrote inside the job dir as `<stem>_b64` and `<stem>_name`, so a forwarded depth map (`depth_b64`) comes back like a mask (`mask_b64`).
- **Why.** An accelerator that is not useful does not get used. The roster is chosen for licence (no AGPL), speed on the card and one embedding space; speech, an NPU LLM seat, face, person re-id and low-light are not owned, and `accelerator_tool_owners` hands the card the four names where its model is stronger (ADR 0101).
- **Check.** Measured on the card on 2026-11-10: warm latency 16-20 ms (SigLIP2 image) to 46-52 ms (RF-DETR) to 220-250 ms (instance masks); a 5-line page read exactly in 0.2-0.3 s; 23.5 RF-DETR inferences per second for 120 s at 88-89 % NPU load, 1.2 C above idle, no throttling. Details in `docs/systems/accelerators.md` and `docs/architecture/decisions/0101-axera-ax650-npu-card-as-an-accelerator.md`; recipes in `docs/OPERATOR-GUIDE.md` and `setup/SETUP-AGENT.md`.

### Security - a fleet accel job can no longer point a node's accelerator tool at the node's own files

- **What it does.** The fleet node drops a caller's `image_path` and `out_path` from every `accel` job, shipped image or not. Before, a raw job that sent both without `image_b64` kept them, so a tool's output (a mask or a depth PNG) could overwrite any file the node's service user can write; this held for every fleet-visible device. The Axera sidecar also never replaces an existing file that is not a PNG (`out_path_exists`), answers only loopback JSON clients (a 403 for a browser page or a DNS-rebinding host), and its model fetcher never forwards a token across a redirect.
- **Check.** On the card's host: a depth call over an existing text file returned `out_path_exists` and left it intact; a `text/plain` POST and a foreign `Host` both returned 403; normal calls and replacing an earlier PNG output still work. `TestBuildAccelDropsCallerPathsWithoutAShippedImage` guards the node side.

## [0.223.0] - 2026-11-10 - release: 0.223.0

### Fixed - naming the display card is not a way past its rule

- **What it does.** A `gpu reserve` that names its cards (`--devices`, the cards its command pins itself to, the cards a lost
  lease held when the reserve queues again, and the detached holder of any of these) and includes the display card is held to
  the display card's rule, as `--cards` is: it waits (outside the line, while `--wait` lasts) until the card is idle (the
  operator away and the card under 15 % busy), takes it only with `--vram` declared and within `gpu_display_cap_pct`, and the
  grant asks again when its turn comes. A cap of 0, no `--vram` under a cap below 100, or a footprint over the cap's budget is
  refused at once. Named sets without the display card and whole-node leases are unchanged.
- **Why.** `--devices` was "the operator's word" and skipped the rule, and an agent used it to render on the operator's screen
  while he was at the desk (83 % of the card's VRAM). The operator's rule is 60 % only while the display is idle.
- **Check.** `TestGPUReserveDevicesOnTheDisplayCardIsHeldToItsRule`; on the `blackwell-3x16` reference box with the operator at
  the desk, `gpu reserve --devices 1 --vram 4 --wait 0` is refused with the presence reading and takes nothing. ADR 0039
  amendment 2026-11-10, `docs/systems/gpu-lease.md`.

### Fixed - `doctor` no longer reads a node's caller-scope refusal as "no token"

- **What was wrong.** `doctor`'s fleet-token rows read every 403 answer to the token probe as `NO-TOKEN`: "it listens beyond loopback with no fleet_auth_token ... set the same token on the node". A node that sets `fleet_admit_scopes` checks the bearer first and then refuses an asker whose scope it does not admit, with a typed 403 (`"refusal":"scope_not_admitted"`). The probe declares no scope, so a personal-only node that holds the right token was reported as holding none, and the advice was to set a token it already had.
- **What it does now.** `rosterprobe.ClassifyToken` reads the typed `refusal` field (never the message text): a 403 carrying `scope_not_admitted` is a bearer that passed, and the row reads `OK`. Every other 403 still reads `NO-TOKEN`.
- **Checks.** The token probe against the real node handler with `fleet_admit_scopes: ["personal"]`: its own token answers 403 `scope_not_admitted` and classifies as accepted; another token still answers 401. On the reference box, `doctor` from a build with the fix reads the personal-only node as `OK`, where 0.222.0 printed `NO-TOKEN`; the other rows are unchanged. Doctor's existing fleet-token tests pass.

## [0.222.0] - 2026-11-10 - A contract no longer cold-loads the agent seat into a host that cannot take it

### Fixed - a contract no longer cold-loads the agent seat into a host that cannot take it

- **What was wrong.** A lease release that would warm the agent seat back has asked the host first since the warm-back guard: the seat's footprint (`agent_seat_host_ram_gib`), plus what the live leases have yet to load, must fit, and no lane that declared host RAM may be live. A contract that found the seat cold never asked: its warm-up loaded the seat whatever the host read. Seen on the 3-card reference box: with about 80 GiB already committed by the desktop and its open sessions, one contract's cold load of the vLLM seat took the commit charge to 152.0 of 153.8 GiB. The page file had grown 7 GiB to make room, and the box was 1.8 GiB from refusing allocations.
- **What it does now.** Both contract doors (`runAgentTask` and the MCP `agent_run` door) put the warm-back's rule to a load they would START: the agent seat is not ready and no load is in flight. When the seat does not fit, the run defers as `capacity`, re-placeable, with a reason that starts `host RAM:`, so the delegator places it on another node, and nothing is loaded. A load already in flight (another request started it), a seat that is already loaded, and a model that is not the config's agent seat are not gated. A node that states no `agent_seat_host_ram_gib` keeps the old behaviour: the warm-back's fail-closed default is a chosen figure, not a measurement.
- **Not done.** A request sent straight to llama-swap, outside the harness's doors, still loads the seat ungated.
- **Checks.** On that box with the seat cold, one local-pinned contract through a build with the fix: deferred in 62 ms as `capacity`, `host RAM: the host cannot take the seat's 56.0 GiB ... committed 89.4 of 127.7 GiB physical, 8.0 GiB headroom ...`; the seat stayed unloaded and the commit charge did not move (89.4 to 89.5 GiB). The existing warm-up, admission and coherence tests of both packages pass.

## [0.221.0] - 2026-11-10 - A render on a reused ComfyUI instance no longer reads as still to load for its whole run

### Fixed - a render on a reused ComfyUI instance no longer reads as "still to load" for its whole run

- **What was wrong.** The host-RAM term of the grant subtracts what a lease's job already holds from what it declared, and it read only the processes below the lease's holder. A keyed ComfyUI instance is launched under one lease and kept: the next lease on the same cards reuses it, and its runner restamps the instance's launch marker with that lease's epoch, but the python process stays below the launcher that started it, which is not below the new holder. So a render on a reused instance counted its whole declared need as still to load for as long as it ran, and every other request on the box was judged against that memory twice. Seen on the 3-card reference box during a run of video clips: `gpu status` printed `29.9 GiB commit still to load` four minutes into a clip whose instance held 31.3 GiB private; a request for the third card would have needed the host to fit the clip's 30 GiB a second time.
- **What it does now.** The reading of a live lease adds the memory of every live keyed instance whose launch marker names the epoch of a live lease of the same holder and that is not already below the holder; an instance launched by the lease's own runner is counted once. The marker's recycled-pid rule applies. A marker that names no epoch ties nothing here. What a NEW request declares is unchanged.
- **Checks.** On that box, during a clip: the released binary printed `29.9 GiB commit still to load`, a build with the fix printed `0.9 GiB commit still to load` for the same lease (the instance held 29.1 GiB private at the time). The package's existing host-RAM, tree and marker tests pass.

## [0.220.0] - 2026-11-10 - config and acceptance fail closed and say what they checked; installers survive optional legs and follow the listen port; run-graph installs node packs on Linux

### Fixed - `acceptance` says what it checked: a bad config fails the gate, `--only` is scoped, and a run that exercised nothing is not READY

- **What was wrong.** `acceptance --render --config X` where X failed to load (or did not exist) still started every render child, and each child resolved its own config; the report could end READY. `acceptance --only music` failed on an unrelated missing route or a down model server, and on a node with no music route it printed READY ("every bound capability was exercised") with nothing run. The plain gate printed the same sentence after running only the lease and interpreter checks. A killed gate run left its `gate-config-<pid>.json` copy of the config beside the config for a day. `audit-yaml` printed a clean `OK` line when the device-pin rules never ran because no card table could be read.
- **What it does now.** A config that failed to load, or a named file that is missing, is a FAIL row named `config` and no render child is started. With `--only`, a missing media route is a failure only when a requested group uses it, every other missing route and the alias row are SKIP rows "out of scope", and a run where every requested group was skipped prints NOTHING EXERCISED and exits non-zero. The final line says what ran (rendered group count, or "no route was rendered (pass --render)"). A leftover gate config whose process is dead is removed at the next gate run whatever its age. `audit-yaml` words the verdict line "cards NOT checked: no card table" (exit status unchanged).
- **Checks.** Run on a real node: a config that does not parse, and one that is missing, each gave a FAIL `config` row and no render call; `--only music` kept its own failing route as FAIL and the others as SKIP; `--only stt` on a config with no stt seat printed NOTHING EXERCISED and exited 1; a dead-pid leftover was removed while a live-pid and a non-numeric leftover stayed. The existing `audit-yaml` tests pass. The failed-card-table and failed-GPU-probe paths were not run on a real node without a card table.

### Added - `doctor` warns when a ComfyUI card that also drives a display has no `--reserve-vram`

- **What was wrong.** A generative edit on a 16 GB card that also drives a desktop spilled into shared memory and sampled about 60 times slower, because the runners hold back only 1.0 GiB. The 16 GB tier seeds `"comfy_extra_args": "--reserve-vram 3.0"` into a fresh config only, so an installed box never got it and `doctor` said nothing. The `--reserve-vram` help text still said "~2.0 for Hunyuan/Wan" and the setup recipe did not say that `comfy_extra_args` replaces a `COMFY_EXTRA_ARGS` from the environment. A call whose own reserve lost to the one in the extra args was silent.
- **What it does now.** `doctor` prints a `reserve:` row when a ComfyUI lane is bound, no `--reserve-vram` is in the effective extra args and the card the lane runs on drives a display (Windows only). It names the key to set, 3.0, and the replace-the-env caveat; where the display state cannot be read it says so and does not warn. The help text states the real default (1.0), the recipe in the operator guide carries the caveat, and the launch logs `COMFY-RESERVE-WARN` when a call's own reserve is overridden by the extra args.
- **Checks.** `doctor` run against a real three-card box: warns for the display card, stays silent for a headless pin or a set reserve, says UNKNOWN when the card cannot be named; the lifecycle tests pass.

### Fixed - a bad comfy_instance setup, a broken config file or a relative path no longer lets a ComfyUI run fall back to the default instance or split the lease

- **What was wrong.** A `comfy_instance` that failed its own checks (a leftover `comfy_cuda_device`, port 8188, a bad name), or one set only inside a family overlay, made the harness drop the instance, so the render runner drove the default ComfyUI on port 8188, which on a shared box is the owner's. The ComfyUI CLI verbs also ran on built-in defaults when the config file could not be parsed or the named file did not exist, with only a warning. A relative `pipelines[].workdir` was accepted and resolved against whatever directory the node was started in, and a relative `state_dir` or `gpu_lock_path` gave each working directory its own lease, so a reserved card was rendered on anyway.
- **What it does now.** An invalid named instance keeps its name and gets an endpoint that is never 8188, so the runner refuses the render and the post-run free never touches 8188. A family overlay with a bad instance pair is refused by name at load and when the family is picked. `generate-image` (and `--batch`), `inpaint-image`, `upscale-image`, `run-graph`, `edit-image-generative`, `generate-video`, `animate-character` and `generate-audio` refuse when a config file was named or found but could not be parsed or validated, or when `--config` or `$LOCAL_OFFLOAD_CONFIG` names a missing file; with no config file at all they behave as before. A relative `workdir`, `state_dir` or `gpu_lock_path` is refused by name at load. The environment forms of the lease root are not checked.
- **Checks.** `go build -p 2 ./...`, `go vet -p 2` on the touched packages and `go run ./cmd/changelog check`; the ComfyUI verbs run once against a config with a trailing comma and against a missing `--config` path.

### Fixed - the Linux installer follows --listen in the harness config, takes a start port, checks the port, and makes --prefix absolute

- **What was wrong.** `setup/install.sh --listen 127.0.0.1:11437` rendered llama-swap for 11437 but wrote no `endpoint` into the harness config, so the harness kept talking to the default 11436, which on a shared box can be another product's llama-swap. There was no start port for the models, a re-run without the flag went back to 11436, and nothing checked whether the port was already taken. Separately, `--prefix stack` was stored as given, so the config, the systemd unit and the client-mode MCP registration held a relative path that broke as soon as they started from another directory, while the acceptance gate, run from the same directory, still passed.
- **What it does now.** `--prefix` is made absolute right after the options are read. `--start-port N` (and `OFFLOAD_SWAP_START_PORT`, 1024..64000) is passed to the render, and `--listen` is checked to be `HOST:PORT` with a port in 1024..65535. A new `config.json` gets `endpoint` from the listen port, and an existing one has a loopback endpoint moved when `--listen` is given. With both flags unset, a re-run reads the listen address and start port back from the `# basis:` line of the existing `llama-swap.yaml`. Before anything is written, a live run connects to the listen port and stops when something answers that this install did not render for; `--dry-run` only says it would. The children's port range is not probed.
- **Checks.** `bash -n setup/install.sh`; `setup/install.tests.sh` passes (its live runs now name a free port); with a stub binary, a relative `--prefix` printed the absolute path, `--listen`/`--start-port` reached the render call and the new config, a re-run kept both, a kept config's endpoint moved, bad values were refused, and a held default port stopped a fresh install before any file was written.

### Fixed - a hand-run graph checks its node classes on the ComfyUI it runs on, and the docs stop pointing a named-instance box at port 8188

- **What was wrong.** `render/comfy-run-graph.mjs` ran its node-class and required-input check against `COMFY_API` or port 8188, while every other step of the same run used the endpoint the run resolved. With a named instance chosen only by `COMFY_INSTANCE`, by `--api`, or by `COMFY_CARD_UUID`, the verdict came from the owner's ComfyUI. The operator guide, the render README, the runner usage headers and the media-generation note also named 8188 for such a box, and setup Step 3 hard-coded llama-swap's default port even after `OFFLOAD_SWAP_PORT` had moved it.
- **What it does now.** The check asks the same endpoint the run uses. The operator guide names the instance port (`comfy_instance_port`, default 8189) for the idle curl and the stop recipe and says not to stop the process on 8188. The README, the runner headers (`[--api <url>]`) and the `COMFY-ENDPOINT-DOWN` text name the `comfy_instance` key, and setup Step 3 and its troubleshooting row take the llama-swap port from the config endpoint.
- **Checks.** `node --test render/preflight-graph-file.test.mjs render/comfy-run-graph.test.mjs` (34 pass); a throwaway server on a free port received the `/object_info/<class>` request when the endpoint was passed in, with `COMFY_API` pointing elsewhere; `go run ./cmd/changelog check`.

### Fixed - run-graph installs node packs on a Linux node, and never replaces the venv's torch build

- **What was wrong.** The step that brings a graph's node packs onto a node looked for `uv.exe` beside the ComfyUI venv's python on every platform, so a Linux node with uv installed deferred `SATISFIER_UNAVAILABLE: uv not found in the ComfyUI venv` on every graph that names a pack. Past that, three more things stopped a Linux node. A venv that `uv venv` created has no pip, and the step asked `python -m pip` for the freeze, the check and the install. The packs' lock was resolved against PyPI alone with torch held by its public version; off Windows a CUDA torch wheel depends on the CUDA runtime wheels, and PyPI's build of the same number can pin another CUDA release, so the install replaced torch to match (seen on a node with two 16 GB cards: `2.15.0+cu134` became PyPI's `2.15.0`, a cu132 build, and ten CUDA libraries went down with it; the build was put back by hand). And `uv pip check` reports a wheel whose own tag is wrong (`decord 0.6.0`: "was built for a different platform") as an incompatibility, which rejected the pack that asked for it.
- **What it does now.** uv is taken from beside the venv's python (`uv.exe` on Windows, `uv` elsewhere) or from `PATH`. A venv with pip is asked exactly as before; one that answers "No module named pip" is served through `uv pip <verb> --python <venv python>`. Off Windows, a torch build with a label (`+cu134`, `+cpu`, `+rocm…`) is resolved with its own PyTorch index beside PyPI and held at its full version, so the lock names the installed build and its own runtime; a lock that would still replace torch, torchvision, torchaudio or numpy is refused before anything is installed. The wheel-tag line and uv's status lines are not counted as conflicts. On Windows nothing changes: the lookup, the public pins and the pip calls are the same. The deferral text now reads "uv not found beside the ComfyUI venv's python or on PATH (install uv)".
- **Not done.** A failed install still leaves what it installed in the venv; only the cloned pack folders are removed.
- **Checks.** `node --check`; the pure helpers read once against the lines the node printed; on that Linux node (uv-created venv, torch `2.15.0+cu134`, Ubuntu 26.04) one `run-graph` with a manifest naming two packs and four model files: both packs cloned and installed, torch and the CUDA wheels unchanged afterwards, the graph's cutout written.

### Fixed - the selftest no longer shares child ports with the live stack, and its rows say what they measured

- **What was wrong.** `setup/selftest.ps1` started its transient llama-swap on the installed yaml, so its model children were numbered from the same start port as the live stack's llama-swap and could take or block the same ports. Its port check read the `State` column of `Get-NetTCPConnection`, which on Windows 11 build 26300 missed a live listener in 19 of 20 reads and never sees a server inside WSL. A tier whose second (warm) request failed or timed out still got a pass row with no rate. A tier that ran at a tenth of the speed of the same box's earlier pass still passed, because only a rate below 8 tok/s warned, and the receipt recorded no card memory. `proves[]` was a fixed list, so a pass with warn or fail rows still claimed what those rows did not prove. A q8_0 probe that never ran was written as a negative result, and a failed eviction cycle or a missing temp config could still read as a pass or fail of something that never ran.
- **What it does now.** The selftest runs its swap on a per-run copy of the yaml with `startPort: 18820`, probes every port of that span first and stops naming the busy one. The port check is a loopback connect plus a bind attempt. A failed warm request is a warn row (fail for an allocation or device-lost error) with the reason, and a tier below 60 % of the best rate in the newest five earlier receipts of the same box (same gpu, driver, backend) is a warn row that names that receipt. The receipt gains `card_mem_at_tier_start` (per-card memory in use when the tier rows start, from `nvidia-smi`) and `baseline`. `proves[]` is built from the final row statuses. The ctx and larger-ctx probes first unload the swap's models; a probe that did not run leaves `measured_ctx_ok` null. A failed q8_0 warm decode beside a working f16 is a fail, an eviction cycle that did not complete is a warn, and the whisper and vision rows are skipped when no temp config was written.
- **Checks.** Both PowerShell parsers read the script with no errors. The new port, yaml and receipt helpers were run on real input under Windows PowerShell 5.1 and PowerShell 7: a held port reads busy and a freed one free, the start-port line is inserted above `models:` or replaced, the port-model count matches the installer's on every Windows template, the card-memory snapshot reads the cards, and the baseline picks the best earlier pass. The selftest itself was not run.

### Fixed - the Windows installer no longer dies on a failed HyperFrames refresh or a node that errors on --version

- **What was wrong.** On Windows, a box whose HyperFrames already met the floor but was older than npm's newest release tried to refresh it on every installer run. One transient registry, disk or antivirus error in that refresh threw out of the whole installer: the harness exe had already been rebuilt, but the install manifest was never written, the config step never ran, and the staging folder stayed behind. A node shim that wrote to stderr on `--version` (a version manager with no default Node set, a bad `NODE_OPTIONS`) did the same under Windows PowerShell 5.1. The same stderr trap hit `git ls-remote` in the Vulkan engine build script (the depth engine) and the `go build` in the renderer test script on a cold module cache, and the config reads in the installer decoded a UTF-8 config as the ANSI code page, so a non-ASCII `comfy_dir` was mangled.
- **What it does now.** A failed refresh of an install that meets the floor warns and keeps the installed version, which still goes through `npm audit signatures` (a failure there stays fatal); the staging folder is removed. Any other failure of the HyperFrames step warns, leaves the compose lane unbound and carries the previous manifest record, so the install finishes. A node that errors on `--version` takes the existing "no usable node" skip. The stderr cases are read on the exit code instead, and the installer's config reads use UTF-8. When `go build` of the harness exe fails, the error names any running processes that hold the exe open.
- **Checks.** Parse check of the three scripts with Windows PowerShell 5.1; the installer itself was not run. The Go and shell installers were not changed.

### Added - a running MCP server now says when its config file has changed since it started

- **What was wrong.** An MCP server loads its config once and keeps it for as long as the client keeps it. An edit of the config file (the ComfyUI instance, extra launch arguments, an upscale model) while sessions were open changed nothing in them, and nothing told them: the stale-binary notice compared only the executable.
- **What it does now.** A server given a config file remembers its stamp and sha256 at start. When the file on disk holds other bytes, or is gone, every tool result carries a second text block `stale_config: ...` naming the file and saying to reconnect with `/mcp` or restart the client, and `offload_status` carries a `stale_config` key. A touch or a save of the same bytes says nothing, and a server with no config file says nothing. Nothing is interrupted.
- **Checks.** `go build`, `go vet ./internal/mcpserver/`, the existing stale-notice tests of that package, and one real call of the notice on a server started from a temporary config file that was then edited.

### Fixed - `update` run as root refuses an install root that another user owns

- **What was wrong.** `sudo local-offload update --component sdcpp` on a Linux node whose install root belongs to an ordinary user took the lock and wrote everything as root: the lock file, the version folders, the new generation, the live link and `installed.json`. The user's next plain update could then no longer prune the root-owned generation, and the freshly downloaded build ran its self-check as root.
- **What it does now.** A changing run (not `--dry-run`, not `--resolve-only`) as root against a root owned by another user stops before the lock with exit 2 and nothing written. The message names the owner and the command to use, `sudo -u <owner> local-offload update ...`; for `llama-swap` it adds that a restart that needs root can be set in `update.restart.llama-swap.command` while the verb runs unprivileged. A root-owned install root, a missing root and Windows are unchanged. `docs/systems/update.md` describes the check.
- **Checks.** `go build ./...`, `go vet ./internal/update/`, cross-builds of `./internal/update/` and the root package for Linux and Windows, and `go run ./cmd/changelog check`. The refusal itself was not run as root on a Linux node.

## [0.219.0] - 2026-11-10 - a fleet pipeline job gets the node's harness binary and ComfyUI input folder; two ComfyUI node packs join the run-graph allowlist

### Changed - the `ampere-2x16` tier note and the glossary state the reference box as it is now (32 GB RAM, a ComfyUI install)

- **What was stale.** The tier note listed "host RAM 32 GB" among the things projected and not measured, saying the reference box had 16 GB, and it said the box had no ComfyUI install. The glossary row said 16 GB RAM. The box has 32 GB since 2026-11-10 (30.6 GiB usable, RAM tier `low`) and got a ComfyUI install after the profile was recorded.
- **What it says now.** The note states the new RAM and that every serving figure in the profile was measured at 16 GB (14.8 GiB usable, RAM tier `min`); the serving config was not rendered again for the new RAM tier, so that tier's larger `--cache-ram` is not measured there. It states that the box's image, edit, video and animate lanes are bound in its own config from the measured card-only recipes and that the profile does not seed them yet. The dated capability record of 2026-11-07 is unchanged: it is true for its date. `docs/tiers/ampere-2x16.md` is regenerated from the profile.
- **Checks.** `go generate .` (20 tier pages written, one changed), the profile parses, `go run ./cmd/changelog check`.

### Added - ComfyUI-RMBG and ComfyUI-Image-Filters are admitted to the run-graph node-pack allowlist

- **What was missing.** A scene-swap pipeline cuts a product out with the BiRefNet-HR model of `ComfyUI-RMBG` and transfers detail with the `RestoreDetail` node of `ComfyUI-Image-Filters`. A run-graph manifest could not name either pack: `render/node-packs.json` and its Go copy listed only VideoHelperSuite, MultiGPU (upstream and mirror) and GGUF, so a node refused the manifest with `NODE_PACK_NOT_ALLOWED` before any clone.
- **What it does.** Two rows are appended to `render/node-packs.json` and to `allowedNodePacks` in `internal/mediacap/nodepacks.go`, RMBG first, in the same order in both. The pack sources were read first. RMBG (read at commit `a66a5e6`) only creates folders under `models/` at import: no network call, subprocess or `eval`, and no `install.py`. One hazard is documented, not removed: its `BiRefNetRMBG` node, when the model files are missing from `models/RMBG/BiRefNet/`, downloads them from the pack author's Hugging Face repository at its newest revision and runs the downloaded Python files. A node that will run this pack must therefore have `BiRefNet-HR.safetensors`, `birefnet.py`, `BiRefNet_config.py` and `config.json` in `models/RMBG/BiRefNet/` beforehand; with them present the node never fetches. Image-Filters (read at commit `bbb3fb0`) ships a `ModelTest` node that runs a graph-supplied string through `exec()`. The harness already refuses that class by name (`NODE_CLASS_REFUSED`, `render/refused-node-classes.json`), which is the condition for admitting the pack; the rest of the pack imports cleanly. The review is written up in `docs/flows/run-graph-manifest-satisfaction.md` (step 1a), and `docs/FLEET-NODE.md` lists the two packs.
- **Checks.** `TestNodePackRowsMatchTheRunnersFile` (the two tables agree row by row), `node --test render/node-packs.test.mjs`, `go build ./...`, `go vet ./internal/mediacap/` and `go run ./cmd/changelog check`.

### Fixed - a fleet pipeline job gets the node's harness binary and ComfyUI input folder

- **What was wrong.** A node that serves a pipeline CLI as a fleet task type (`pipelines.<task_type>`, for example `scene-swap`) started the CLI with the node's environment and nothing else. The CLI then fell back to its own defaults for the two things it needs from the node: the harness binary (`local-offload` looked up on `PATH`) and the ComfyUI input folder (a Windows path). On a Linux node the binary sits in the service's own folder and ComfyUI lives elsewhere: read on the two-card Linux reference node, the service's `PATH` does not hold the binary and the Windows input path does not exist, so the node would advertise the task type in its health while a job's first nested call had nothing to start. It worked on a Windows node only because the CLI's defaults happened to match that machine.
- **What it does now.** The pipeline-job runner adds two names to the child's environment: `LOCAL_OFFLOAD_BIN`, the node's own executable, and `COMFY_INPUT`, `<comfy_dir>/input`, the folder every render script of the harness uses. A name the node's environment already sets is inherited unchanged, so an operator's value wins, and an unset `comfy_dir` sets no `COMFY_INPUT`. On a Windows node whose `comfy_dir` is the default, `COMFY_INPUT` equals the CLI's old default, so nothing moves there. `docs/FLEET-NODE.md` (Pipeline-job task families) states what the CLI gets, and that the config path still travels by `LOCAL_OFFLOAD_CONFIG` in the service unit.
- **Checks.** `go build ./...`, `go vet ./internal/pipeline/` and `go run ./cmd/changelog check`; one scene-swap job through the fleet door of a Linux node with two 16 GB cards.

## [0.218.0] - 2026-11-10 - vqa, ocr and assess-image can be pinned to a named node from the CLI

### Added - the CLI vision verbs take `--remote` and `--node` to pin a remote call to one fleet node

- **What was missing.** `vqa`, `ocr` and `assess-image` took only `--route local|auto|remote`. A script that sent `vqa --route remote` had no way to say which fleet node ran the call, so it could land on a small NPU node with a 2B model while a GPU node with a 4B vision seat was the one it wanted. The MCP vision tools could narrow the fleet with `remotes`, and the media verbs could name a node; the vision verbs could do neither.
- **What it does.** The three verbs take `--remote <base>` (repeatable) and `--node <id>`, with the meaning and the wording of the media verbs. `--remote` narrows `delegate_remotes` for the call through the rule the MCP vision tools use; a base outside `delegate_remotes` is refused naming it. `--node` is a node id its `/fleet/health` publishes (any case) or a `delegate_remotes` URL, resolved by the helper the media verbs resolve a named node with; a node nobody publishes is refused with the same text, and a node that does not serve the vision task is refused with the lane's own reason. Either flag with no `--route` runs the call on a node (route `remote`), `--node` with `--route auto` never falls back to this machine, and `--route local` with either flag is a contract refusal. A call that passes neither flag is unchanged.
- **Checks.** The built binary, `vqa <image> --question ... --json`: `--route local` with `--node` and with `--remote` each answer a contract refusal, `--remote` with a base outside `delegate_remotes` answers the narrowing refusal, and `--node` with an id nobody publishes answers the media verbs' roster refusal. A pinned call that reaches a node says which one in `meta.node` and `meta.placement`.

## [0.217.0] - 2026-11-10 - a reserve in the ComfyUI extra args keeps the kept instance; gpu reserve carries the instance; blackwell-16 seeds a 3 GB reserve

### Fixed - a `--reserve-vram` in `comfy_extra_args` no longer restarts the kept ComfyUI on every call

- **What was wrong.** A ComfyUI the harness launched stays up for 300 s after a job so the next call skips the cold start, and a call that needs another launch shape (another `--reserve-vram`, warm against single) restarts it. The comparison read the reserve the instance was launched with against the reserve the call itself asked for. The extra args are the tail of the launch argv, so with `comfy_extra_args: "--reserve-vram 3.0"` the instance runs with 3.0 whatever the call asks, and every later call found "launched with 3.0, this call needs 1.0" and restarted it. The other direction failed too: an instance launched before the reserve was added to the extra args kept the old reserve until it idled out.
- **What it does.** The kept instance is compared against the reserve it would be launched with now: the one in `COMFY_EXTRA_ARGS` when there is one, else the call's own. A box that sets the reserve there keeps its instance from call to call, and changing it there restarts the kept instance once, on the next call.
- **Checks.** On `<node-h>` (16 GB display card, `comfy_instance` set, `comfy_extra_args: "--reserve-vram 3.0"`), two `acceptance --only upscale` calls back to back as separate invocations. Installed 0.215.0 runners: 14 s and 16 s, and the process listening on the instance port changed between the calls. The same two calls through a copy of the runners with this change: 12 s and 3 s, one process, two prompts in its log.

### Fixed - a command run under `gpu reserve` reaches the harness's own ComfyUI instance, not the one on 8188

- **What was wrong.** `comfy_instance` (0.215.0) points every ComfyUI-backed route at the harness's own instance, so a box whose owner runs a ComfyUI on port 8188 is left alone. `local-offload gpu reserve -- <command>` built the command's environment from the caller's plus the lease variables and never added the instance. A runner started by hand that way (`gpu reserve -- node render/comfy-run-graph.mjs ...`, the form the runners themselves print and the guide gives for by-hand runs) resolved the unkeyed instance, found the owner's ComfyUI answering on 8188 and posted its graph there.
- **What it does.** The wrapped command gets `COMFY_INSTANCE` and `COMFY_API` from the config when the config names an instance and the caller's environment sets neither. A caller that already sets one of the two keeps its own. A config with no `comfy_instance` changes nothing.
- **Checks.** `gpu reserve --config <scratch> -- cmd /c "set COMFY_"` against a scratch lease folder: with `comfy_instance: "harness"` the command sees `COMFY_INSTANCE=harness` and `COMFY_API=http://127.0.0.1:8189`; without the key it sees neither; with `COMFY_API=http://127.0.0.1:8190` set by the caller it sees that endpoint and no instance name.

### Fixed - a queued answer's `retry_after_sec` is inside the 30 s its place holds

- **What was wrong.** 0.216.0 added `retry_after_sec` to the `gpu_queued` answer and worked it out as a busy answer does: 30 s under another door call, the holder's remaining declared term under a reserved lease. A place in line holds back later callers for 30 s after its last ask. A caller that slept on the figure came back exactly as its place stopped holding, or, behind a reserved lease, long after the token itself had run out (ten minutes).
- **What it does.** The figure of a queued answer is 10 s at most, a third of the hold. A place is kept by asking again, and the ask itself waits `gpu_wait_ms` in line, so a short figure costs no extra calls. A busy answer's figure is unchanged.
- **Checks.** The existing queued-answer test holds a card for an hour and now also fails when the figure reaches the hold (`TestTheQueuedAnswerStillNamesTheHolderAndWhenToComeBack`).

### Fixed - the selftest's `ctx_sweep` no longer counts a context size that loaded but did not generate

- **What was wrong.** `ctx_sweep` loads the resident model at 8K, 16K and 32K and generates at each; the largest size that works authorises the 32K promotion. Its probe returns `ok` once the server answers `/health`, also when the decode after it failed, and the sweep read only `ok`. A size whose first decode failed (where the large-context compute buffers are allocated) was recorded as working, with `tps n/a`. This is the sibling of the `fa_q8kv` defect fixed in 0.215.0: a probe with no generated tokens read as evidence.
- **What it does.** A size counts only when the load came up and the warm decode produced tokens. A size that loaded and did not generate stops the sweep with `loaded but did not generate` and the probe's own detail, and is recorded `ok: false`.
- **Checks.** On `<node-h>` the selftest with this change, canaries on: `ctx_sweep` 8K / 16K / 32K ok at 51.0 / 50.8 / 50.9 tok/s, verdict pass. The failing branch needs a decode that fails after a load that works and was not produced.

### Changed - `blackwell-16` seeds a 3 GB ComfyUI VRAM reserve; the `<node-h>` report is from 0.215.0 with every media route bound

- **What was wrong.** The tier is sized for a card that also drives the desktop, and its seed left ComfyUI at the runners' `--reserve-vram 1.0`. On `<node-h>` the desktop held 2.5 to 5.4 GB of the 16 GB card, the seeded generative edit loaded partially (12.7 GB on the card, 2.1 GB offloaded), the driver spilled into shared memory and sampling ran at 195 to 240 s/it.
- **What it does.** `blackwell-16` seeds `comfy_extra_args: "--reserve-vram 3.0"`, which holds for every ComfyUI lane of the box. A fresh install gets it; an existing config is never touched, so an installed box sets the key by hand (the operator guide has a section for it). A headless 16 GB card gives up about 2 GB of placement room it does not need to and may clear the key. The 16 GB siblings were not measured and seed nothing.
- **Checks.** Same box, same call, fresh instance at 3.0: 3.5 s/it, 71 s end to end, 14.5 GB dedicated at the peak, shared GPU memory flat. Gated at 3.0 on that box, each output opened or measured: generative edit, run-graph, video, animate, image, inpaint, upscale and music. Two reserve values were tried, not a sweep. `docs/tiers/reports/blackwell-16-node-h.md` now carries the `report` output of the box at 0.215.0 (every media route CONFIGURED, nothing BOUND-BUT-MISSING) and the day's measurements.

## [0.216.0] - 2026-11-10 - the CLI media verbs keep their place in line with --waiter-token

### Fixed - the CLI media verbs can keep their place in line, so a caller that waited is no longer passed by one that asks at once

- **What was wrong.** A media call that cannot get its card within `gpu_wait_ms` (90 s) answers deferred, and the caller sleeps and asks again. The harness keeps a place in line for that (a `waiter_token`, resumed with its original arrival time), but only for a door that can hand the token back: the MCP tools did, the CLI verbs did not, and had no flag to send it. A caller of `generate-video` that had asked for eight minutes was passed three times by another caller whose previous call had just returned and who asked at once; whoever asked first after a release won. The answers it read were `gpu_busy` with `holders[]` and `retry_after_sec`, which leave no place at all. That was true of every shape of call (one card, two cards of a three-card machine, the whole node): the request of a CLI verb was never marked resumable, so no admission path left a place for it.
- **What it does.** `generate-video`, `animate-character`, `generate-audio` and a single `edit-image-generative` mark their request resumable and take `--waiter-token <token>`. A call that waits out its window now answers `gpu_queued` with the token (`result.waiter_token` under `--json`; the plain-text form ends with `To keep your place in line, run the same command again with --waiter-token <token>`), and the same command with the flag resumes the place with the arrival time it left with. The queued answer also carries `holders[]` and `retry_after_sec`, worked out as a busy answer works them, so a caller that paced its re-ask by them keeps doing so. A token that is not asked for again stops holding the line back after 30 s. Not changed: `generate-image` and `run-graph` (they block on the ticket queue on a box with a fleet), `upscale-image`, `inpaint`, `edit-image` and the batches, which still answer `gpu_busy`.
- **Checks.** One test drives a door against a held card and reads the token, the holder and the retry figure in the queued answer (`TestTheQueuedAnswerStillNamesTheHolderAndWhenToComeBack`); the existing queued-answer and resume tests pass unchanged.

## [0.215.0] - 2026-11-10 - the installer takes a swap port, a model port span and ctx/KV promotions, comfy_instance keeps the harness off an owner's ComfyUI, tier amd-rdna3 has its first receipt, and two selftest fixes

### Fixed - a box can keep the harness off its owner's own ComfyUI with `comfy_instance`

- **What was wrong.** On a box whose owner runs their own ComfyUI on port 8188, nothing in the config said "use the harness's own". The render runners talked to whatever answered on 127.0.0.1:8188, reused it and sent it `/free` after a run, so a harness media call landed on the owner's ComfyUI whenever it was running. The only way out was `COMFY_INSTANCE` and `COMFY_API` in the environment of every process that runs the harness, which does not reach an MCP session or a service that is already configured and can leak into the owner's own tools.
- **What it does.** New keys `comfy_instance` (1 to 48 letters, digits, `-`, `_`) and `comfy_instance_port` (0 = 8189; 1024 to 65535; never 8188). With `comfy_instance` set, every ComfyUI-backed runner (image, image batch, inpaint, upscale, generative edit, video, animate, music, run-graph) gets `COMFY_INSTANCE` and `COMFY_API=http://127.0.0.1:<port>` after the inherited environment, so the config wins. The post-run `/free`, the `doctor` node-class check and `update --component comfy-packs` use the same endpoint, and nothing the harness does reaches 8188. A call on a card's instance and the two-card placement keep their own instance. `doctor` names the instance and endpoint on the `comfyui` row. A port without a name, a bad name, port 8188 and `comfy_cuda_device` beside `comfy_instance` are config errors. With the key unset nothing changes.
- **Checks.** `local-offload doctor` on a config with `comfy_instance` prints `comfy_dir=...; instance harness on http://127.0.0.1:8189`; the bad values are refused at load with the key named. `resolveInstance` in `render/comfy-lifecycle.mjs` returns `{key: "harness", port: 8189}` for the pair the harness emits. The real run against a live ComfyUI is on the box that has the owner's instance.

### Fixed - `edit-image` finds its worker when the image script path in the config is relative

- **What was wrong.** `edit-image` took the worker (`edit_image.py`) from the directory of `imagegen_script` as written. On a box that keeps the relative default `render/comfy-generate.mjs` that gave `render\edit_image.py`, which python resolved against the caller's working directory, so every call from any other directory failed with `can't open file '<cwd>\render\edit_image.py'`. The comment claimed the path is absolute on configured boxes.
- **What it does.** `imagegen_script` is resolved with `gpugen.ResolveScript` like every other runner (a relative path is taken against the executable's directory), and the worker is taken beside the resolved path. When it does not resolve, the worker is looked up as `render/edit_image.py` beside the executable, as it already was for a tier with no `imagegen_script`.
- **Checks.** With `imagegen_script` set to `render/comfy-generate.mjs`, `local-offload edit-image` run from an unrelated directory resizes a 64x48 PNG to 32x24.

### Fixed - the installer records the commit a build came from, so a re-run no longer rebuilds

- **What was wrong.** `Get-RepoCommit` in `setup/install.ps1` piped `git rev-parse HEAD` into `Select-Object -First 1` and then required `$LASTEXITCODE -eq 0`. Under Windows PowerShell 5.1 the early stop of the pipeline can end the native process, which leaves `$LASTEXITCODE` at -1 although the sha arrived (a race: the same lines gave 0 on another machine). The helper returned an empty string, no `<exe>.built-from` was written after a successful build, and every re-run rebuilt.
- **What it does.** The helper collects the output, reads the exit code, then takes the first line, the way `Get-HarnessExeVersion` already does. The other places in `setup/*.ps1` that pipe a native command into `Select-Object -First 1` (`build-engine-vulkan.ps1` `git ls-remote`, `detect.ps1` `nvidia-smi`, `install.ps1` `node --version`) never read the exit code afterwards, so they are left as they are.
- **Checks.** Twenty runs of the real `Get-RepoCommit`, `Save-BuiltFrom` and `Test-BuiltFromHead` under `powershell.exe` (5.1) each returned the commit, wrote the record and found it equal to HEAD.

### Fixed - the selftest's `fa_q8kv` canary no longer reads an empty text as a divergence

- **What was wrong.** `fa_q8kv` loads the resident model twice (f16 KV, then q8_0 KV), generates the same prompt at temp 0 and compares the two texts by word overlap. A run that came back with no text scored overlap 0, and the canary reported `q8_0-KV text diverged from f16 (word overlap 0 < 0.80) - stay on the f16 floor`. On `<node-h>` (blackwell-16, which ships q8_0 KV and whose resident is the 26B) the selftest said exactly that while the live q8_0 seat answered the canary's own prompt correctly and every acceptance gate passed. A text can be empty two ways: a thinking model spends the probe's 160 tokens on reasoning and returns an empty `content`, or the warm decode fails and the probe still returns `ok` with an empty text. Neither is a divergence.
- **What it does.** The two `fa_q8kv` probes ask for 512 tokens instead of 160 (the other callers keep 160, so no timing changes), and the probe takes `reasoning_content` when `content` is empty, since that text is decoded under the same KV type. When either text is still empty the canary reports `warn` with both lengths and both probes' own details (`overlap not comparable this run; not a divergence, and not a promotion`) instead of `fail`. A real divergence, two non-empty texts under 0.80 overlap, still fails. The promotion still needs `pass`.
- **Checks.** On `<node-h>` through the live seat: the canary's prompt returns `2, 3, 5, 7, 11, 13, 17, 19, 23, 29, 31, 37` (43 tokens, `finish_reason` stop) at both 160 and 512 tokens with q8_0 KV. Which of the two empty-text paths the selftest's bare probe took there is not isolated; the canary now names the lengths and the probe detail, so the next receipt says it.

### Fixed - the selftest probes load the 26B at the tier's shipped expert placement

- **What it does.** On a tier whose profile says `moe_26b: n_cpu_moe` (blackwell-16, N=14) the ctx probe, the cold-swap timing, the `fa_q8kv` and `ctx_sweep` loads and the `bench` run now start the 26B with `--n-cpu-moe N -ngl 999`, the placement the installer renders for that tier, instead of full offload. Before, a display card either ran out of memory and the probe printed a false "apply ctx 16384" recommendation, or spilled and reported a slow number. Tiers with `moe_26b: gpu` and every other model load exactly as before.

### Fixed - the selftest and installer wording about expert placement is true again

- **What it does.** The serving-template header, `SETUP-AGENT.md`, `OPERATOR-GUIDE.md`, the setup-installer doc and the selftest's own comments, receipt strings and step titles no longer say that a 16 GB tier places experts on the card or that the installer places none in host RAM, and no longer list the retired `moe_full_offload` canary as "not run". The blackwell-16 report states its margin correctly: 1794 MiB under the heaviest desktop seen (16303 - 9109 - 5400 MiB), 2.6 GB at the 4546 MiB desktop.

### Fixed - `local-offload install forecast` builds in the install root by default

- **What it does.** With no `--home` the verb resolves the install root the way `update` does (`$OFFLOAD_HOME`, else the nearest `installed.json`) and only then falls back to `~/.local-offload`, so the venv lands where the forecast seat looks for it. The first progress line names the home it chose and where that came from; the `--home` help and `SETUP-AGENT.md` say so, and the checkpoint size is stated with its unit (837 MB on disk, decimal; the 804 MiB in `profiles.json` is the weights on the card).

### Added - `OFFLOAD_WITH_FORECAST=1` builds the forecast runtime during a Windows install

- **What it does.** After the harness is built, `install.ps1` runs `install forecast --home <root> --models <root>\models` for a profile that declares a `forecast` seat, and prints a one-line SKIP when `uv` or `git` is missing or the profile has no seat. Without the switch, when the seat is bound and `<root>\forecast\venv` is absent, the closing summary prints one line with the exact command. `install.sh` has no such leg.

### Fixed - `install.ps1 -RenderOnly` without `-RenderOut` no longer deletes the live `llama-swap.yaml`

- **What it does.** The render goes to a file beside the live yaml and replaces it only after the render succeeded, keeping the previous file as `llama-swap.yaml.prev-<stamp>`. With `-RenderOut` the behaviour is unchanged.

### Fixed - the standalone `detect.ps1` does not call the profile drive the install target

- **What it does.** With `OFFLOAD_HOME` unset, `detect.ps1` measures free disk on the profile drive and its line now says that this is a fallback and that `install.ps1` picks a data volume; with the variable set it still says "install target". `setup-installer.md` also records how an upgrade picks up `--slot-save-path` (the Step 6 `--state` check re-renders an unedited yaml; a hand-edited or unstamped one is kept until the operator replaces it).

### Fixed - the render gate calls the generative-edit and run-graph doors

- **What was wrong.** `acceptance --render` listed `gen-edit` and `run-graph` as a permanent SKIP even when their routes were bound. It said generative edit has no CLI verb (`edit-image-generative` exists) and that run-graph has no sensible embedded graph, so a node could pass the gate with both doors never called.
- **What it does.** When `edit_image_generative` is bound, `gen-edit` runs `edit-image-generative` on the embedded sign (`make the circle green`, seed 7) with the `gen_edit_timeout_sec` limit. When `run_graph` is bound, `run-graph` writes a two-node ComfyUI core graph (an empty 64x64 image and a SaveImage) into the gate's out dir and runs `run-graph --graph <file> --out-dir <subfolder>`. Both stay a SKIP with the route reason when the route is not bound. `docs/systems/fleet-node.md` lists them.
- **Checks.** `gen-edit` passes when the output PNG decodes; `run-graph` passes when the answer's `image_path` is a PNG that decodes to 64x64. `acceptance --list` prints both commands.

### Fixed - the installer's run-graph step reads the ComfyUI folder from the existing config

- **What was wrong.** Step 8b chose `COMFY_DIR`, else `C:/ComfyUI`. A node whose config already said `"comfy_dir": "D:/ComfyUI"` printed `SKIP run-graph deps (no ComfyUI at C:/ComfyUI ...)` and its run-graph tooling was never ensured.
- **What it does.** The folder is now `COMFY_DIR`, else the `comfy_dir` of the existing harness config, else `C:/ComfyUI`. The config is read once for this and for the `run_graph_script` check. Every other branch of the step is unchanged.
- **Checks.** A replay of the chosen lines against a temp config gave `E:/FromEnv` with the variable set, `D:/ComfyUI` with only the config, and `C:/ComfyUI` with neither.

### Fixed - the installer rebuilds the binaries when the checkout moved, not only when VERSION changed

- **What was wrong.** A re-run of `install.ps1` from a newer commit with the same `VERSION` kept the old `local-offload.exe` and `local-agent.exe`, because the build steps decided "up to date" from the version alone.
- **What it does.** After each build the installer writes the checkout's `git rev-parse HEAD` to `<exe>.built-from` beside the binary. The build is skipped only when the version matches and that file holds the current HEAD. A missing file, a missing `git` or a tree that is not a git checkout means the commit is unknown, so it rebuilds (go's build cache keeps that quick). `install.sh` installs a binary it is given and builds nothing, so it is unchanged.
- **Checks.** A replay of the decision: same commit skips; a different commit, no record and a non-git folder all rebuild.

### Fixed - the Ubuntu release in sd.cpp's Linux asset names is matched, never named, so `update` finds the current build again

- **What was wrong.** stable-diffusion.cpp names its Linux zips with the Ubuntu release they were built on, and moved from `Ubuntu-24.04` to `Ubuntu-26.04` at `master-1044`. The asset table in `internal/update/resolve.go` named `Ubuntu-24.04` literally, so on a Linux Vulkan node `local-offload update --resolve sdcpp` printed one `skipped: incomplete (sd-master-<sha>-bin-Linux-Ubuntu-24.04-x86_64-vulkan.zip)` note per newer release and settled on `master-1043`, the last tag that carried the old name. `update --component sdcpp` installed that build and reported success, 36 tags behind, and a fleet sweep that compares against upstream could never read the row as current.
- **What it does.** The two Linux rows of the sd.cpp table use the `<V>` token the CUDA rows already use (`sd-master-<SHA7>-bin-Linux-Ubuntu-<V>-x86_64-vulkan.zip`, and the same without `-vulkan` for the CPU build), so the Ubuntu release is matched as an anchored regular expression over the asset names and a new one needs no edit. When a release carries builds for two Ubuntu releases the highest wins and the candidate's notes say so. Whether a build made on a newer Ubuntu starts on the node is decided where it was already decided: the offline self-check runs the staged program before the swap and a build that does not start is rejected with the live one untouched.
- **Checks.** `local-offload update --resolve sdcpp` on an Ubuntu 26.04 Vulkan node names the newest `master-` tag that carries the 26.04 Vulkan zip, with no `skipped: incomplete` note for it.

### Fixed - the stack's llama-swap can live on another port, with its models on another span, and the installer notices when the usual ones are taken

- **What was wrong.** A box whose WSL runs in mirrored networking shares the Windows loopback port space with it. A llama-swap inside WSL held `127.0.0.1:11436` and two model ports from 5800, and the Windows listener table (`Get-NetTCPConnection`, `netstat`) showed nothing for them. The installer finished, wrote an `endpoint` that named someone else's swap, could not bind its own, and put the first two models of the stack on taken ports, so those seats could never load. The only way out was to hand-edit `llama-swap.yaml`, which made `audit-yaml --against-render` stop saying MATCH and which the next installer run dropped.
- **What it does.** `install.ps1` takes `OFFLOAD_SWAP_PORT` (default 11436, host always `127.0.0.1`) and `OFFLOAD_SWAP_START_PORT` (default unset, llama-swap's 5800). They reach `install render` as `--listen` and the new `--start-port N`, which adds one top-level `startPort:` line after the template is expanded (no template text changes, so no existing stamp or `template_sha256` moves). Every command the installer prints or runs, and a new config's `endpoint`, use the chosen port; an existing config's `endpoint` changes only when `OFFLOAD_SWAP_PORT` is set. A TCP-connect preflight stops the install before any download when the swap port answers and no process under the install home owns a listener on it. After the render, every port of the models' span (start port, then one per model that takes a `${PORT}`) is probed the same way, and a taken one prints `FAIL` with the WSL cause and the `OFFLOAD_SWAP_START_PORT` remedy and exits 1. The stack's own running llama-swap and children are fine. A re-run with the variables unset reads the choice back from the `# basis:` line of the existing yaml; the value `default` clears it. `install.sh` is unchanged.
- **Checks.** Rendering `amd-rdna3` with `--start-port 5900 --listen 127.0.0.1:11437` writes exactly one `startPort: 5900` line and `audit-yaml --against-render` says MATCH; the render without them is byte-identical to the one `origin/main` writes (bar `rendered_at`) and says MATCH. A replay of the installer's probe and resolution functions under Windows PowerShell 5.1 reads a free port as free, a port held by a program outside the install home as taken by someone else, and rejects `abc`, `80` and `70000`.

### Added - ctx and KV promotions are first class: `OFFLOAD_CTX_SIZE` and `OFFLOAD_KV_TYPE`

- **What was wrong.** The AMD RDNA3 runbook told the installing agent to apply the selftest-authorised promotions (KV `f16 -> q8_0`, ctx `16384 -> 32768`) by hand-editing the rendered `llama-swap.yaml` and `installed.json`. The render is stamped, so a hand edit made `audit-yaml --against-render` stop matching and the installer's stale re-render dropped it.
- **What it does.** `OFFLOAD_CTX_SIZE` (8192, 16384, 32768, 65536, 131072) and `OFFLOAD_KV_TYPE` (`f16`, `q8_0`) override the profile's `ctx_size` and `kv_type` for the render, through the new `install render --ctx-size` and `--kv-type`. K and V stay symmetric. The agent window (`agent_ctx_tokens`) follows the ctx override only when the profile's own equals its `ctx_size`. The stamp records the two overrides under `render.ctx_override` and `render.kv_override`, only when set, so existing stamps are byte-identical; the re-run reads them back with the ports, and `default` clears any of the four. The installer prints one `OVERRIDE ...` line per setting in force. `SETUP-AGENT.md` and `docs/systems/setup-installer.md` replace the hand edits with the variables.
- **Checks.** `amd-rdna3` (ram tier mid) rendered with `--ctx-size 32768 --kv-type q8_0` shows `--ctx-size 32768` and `--cache-type-k/v q8_0` where the default render shows 16384 and `f16`; `audit-yaml --against-render` says MATCH on both files.

### Changed - `amd-rdna3` has its first receipt: the tier notes carry measured numbers from a 780M box

- **What changed.** A Radeon 780M mini-PC with 64 GB (`<node-j>`) was installed by `install.ps1` and ran the selftest with the canaries on, the acceptance gates and every render gate. The `amd-rdna3` notes in `profiles.json` now state what that box measured where they said PROJECTED: the 26B on the iGPU at 23.5 tok/s (cold load 23 s), E4B at 24.1 tok/s, E2B at 44.7 tok/s, the ctx sweep clean at 8K, 16K and 32K, `fa_q8kv` passing with flash attention on, and the image, inpaint, upscale, voice, music, video and animate lanes at the gate's sizes. The report is `docs/tiers/reports/amd-rdna3-node-j.md`, with the hand-run measurements in its operator section, and the tier page links it.
- **What did not change.** The tier default stays the floor (f16 KV, 16K ctx, VAE on the CPU), because one box is not the class; the q8_0 KV, the 32K ctx and the GPU VAE are per-box promotions that box's own canaries passed. The agent seat keeps its projected label: the box ran the gate's known-answer step and one grounded task per seat, all correct, and that is not an agent contract. Production-size video and animate, remote agent work and a 32 GB box of the class are unmeasured, and the notes say so.
- **Check.** `go generate ./...` rebuilds `docs/tiers/amd-rdna3.md` with the report attached and leaves no other tier page changed.

## [0.214.0] - 2026-11-10 - a measured render states its commit, retry_after_sec under a door call is the line's cadence, acceptance --render proves each bound route, and tier amd-rdna3 binds media and the agent lane on 64 GB boxes

### Fixed - a render the node has measured states its commit, so a node with free RAM and a high commit charge no longer refuses it

- **What was wrong.** A media call whose estimate states no commit is judged as its working set against physical RAM. On a node whose commit charge is high while its RAM is free (many idle processes), that line refuses the node's own everyday renders: a node at 53.5 GiB of commit on 63.7 GiB of RAM, with 27.9 GiB available and a 85.7 GiB commit limit, deferred a 10 GiB flux3-klein render twelve times over twenty minutes (`waiting for host RAM: needs 10.0 GiB, committed 53.4 of 63.7 GiB physical ... no commit stated, so it is held to physical RAM`). Its footprint store held 14 runs of that render at 15.5 GiB of private bytes, the commit the admission was missing; the calibration read the store's resident figure and left the private one unused. The same call wrapped in `gpu reserve --ram 12 --ram-commit 18` was admitted at once and rendered in 110 s.
- **What it does.** Once a key has the three runs the calibration already waits for, the declaration states its commit from them: the private bytes of the render's process tree at the store's percentile. A stated commit is judged against the commit limit, as `--ram-commit` and the measured rows are. The working-set condition is unchanged, so a node that is short of available RAM still waits. A private figure below the declared working set states nothing (the sampler did not see this load), a commit the estimate stated itself is left alone, and a key with fewer than three runs keeps the physical line. The success answer's `host_ram_commit_declared_gib` now carries the figure for such a call.
- **Checks.** `go build ./...`, `go vet ./internal/pipeline/` and the existing calibration tests (`footprint_host_test.go`, `footprint_calibration_test.go`) pass unchanged. Not done: a key's first three runs on a node with a high commit charge still need explicit figures around the call.

### Fixed - the sd.cpp video and audio lanes, run-graph and the image batch state the host RAM their call declared

- **What was wrong.** The previous change made the media doors state `host_ram_declared_gib` (and `host_ram_commit_declared_gib`) in their success answer, but left four places out: the sd.cpp video and animate lanes and the audio lane (their grant is taken inside `runIGPU`, the answer is built outside it), the run-graph door (its answer is the runner's envelope) and the image batch (it returns rows). A caller read no host RAM figure from them even though each declared one for its lease. A comment in the audio door still quoted the vision gate's old `generation job holds the lock` wording.
- **What it does.** `runIGPU` returns the grant it ran under, and the three lanes name it through the same `mediaGrant.name` as every other door. Run-graph adds the keys after the runner's envelope keys, which keep their order, worded by the same helper (`mediaGrant.declaredGiB`, which `name` now reads too). An image batch puts them on every row it rendered: it returns rows and has no answer of its own, and a batch run in chunks holds one lease per chunk, each with its own figure. A call that declares nothing adds nothing, a `0` is stated, and `host_ram_commit_declared_gib` appears only when a commit was stated. All additive.
- **Checks.** Real answers of each door were read back from the code. No test was added; the existing run-graph, sd.cpp lane and batch tests were run. The comment in the audio door now quotes the vision gate's current wording.

### Fixed - `retry_after_sec` under another door call's lease is the line's cadence, not that call's ceiling

- **What was wrong.** A busy answer's `retry_after_sec` was the remaining declared term of the lease in the way. For a lease a caller reserved that is the window it plans to hold. For a door call's own lease it is only the ceiling of that one call, and the lease ends when the call returns. A music call waiting behind a batch of video calls read `retry_after_sec: 5309` (88 minutes) while a gap opened after every clip, a few minutes apart; a client that slept the figure would have missed every gap, and the client that reported it had to cap the field itself.
- **What it does.** When the holder is a door call (lease origin `pipeline`), `retry_after_sec` is 30 s, the cadence of the line (the grace a waiter has to ask again in), and never more than the term. The term stays where it was, on the holder: `holders[].remaining_sec` and `expires_at`. The sentence says the same: `it is one door call and ends when that call returns, 5309s at most` in place of `its term ends in 5309s`. A reserved lease is unchanged: its remaining term is still the figure. The vision gate's busy answer follows the same rule.
- **Checks.** One test drives a door against a held door-call lease with an hour of term and reads 30 s with the hour still on the holder (`TestBusyUnderADoorCallRetriesAtTheLinesCadence`); the existing busy-answer test passes unchanged. Not changed: the queued answer's `eta_s`, which is documented as an upper bound and carries its own instruction to ask again.

### Added - `local-offload acceptance --render`: one real output per bound route

- **What it does.** `acceptance --render [--only a,b] [--list] [--out-dir DIR] [--json]` runs each bound route once through this binary's real verb and checks the output against a known answer: summarize, classify, embed, vision, stt, agent, image, video, animate, voice, music, compose, edit, media, inpaint, upscale. An unbound route is a named SKIP, and a deferred run is a FAIL, because a route that did not run proves nothing. The gate runs with the result cache off, because a cached answer proves nothing either. Outputs stay in the output folder.
- **Why.** A node counted as installed once `doctor` was green, and `doctor` only reads configuration. A bound route could still fail on its first real job.

### Added - tier amd-rdna3 binds video, animate, voice and music on 64 GB boxes

- **What it does.** The mid and high RAM bands bind FastWan video, VACE animate with depth, Chatterbox voice and ACE-Step music from `config_seed_ram_mid_high`. The Windows installer fetches every weight the seed names, about 28 GB, and builds what has no usable Windows binary.
- **Builds.** `setup/build-engine-vulkan.ps1` builds whisper-server, da3-cli and a patched audiocpp_cli on the box with a portable MSYS2 under `<home>\toolchain`. It takes no admin rights, runs at below-normal priority on half the cores, and refuses a binary with no Vulkan link. A failed build warns and the install goes on: the route it feeds reads BOUND-BUT-MISSING and the render gate fails it by name.
- **Voice reference.** audio.cpp's Chatterbox has no voice of its own, so a voice call with no reference failed while loading. The runner now says so before the lease, and on this tier the installer makes a default reference from the box's own Windows voice.
- **Limits.** The timeouts, token caps and sizes are amd-gcn's, measured on a Vega 7 under Linux, so they stay projected until a 780M has run them. `local-offload update` has no audio.cpp or depth-anything row yet, on this tier or on amd-gcn.

### Added - upscale and inpaint with no ComfyUI

- **What it does.** `upscale_image` and `inpaint_image` run through stable-diffusion.cpp's `sd-cli` behind the new engine keys `upscale_engine` and `inpaint_engine` (`sdcpp`). Tier amd-rdna3 seeds both from its base `config_seed`, so a 780M box serves them with no ComfyUI.
- **Upscale.** `sd-cli -M upscale` with 4xNomos2_hq_mosr (CC-BY-4.0, commercial use allowed with attribution, 8.6 MB, fetched by the installer to `models/upscale/`). The scale comes from the model, so a `scale`, `width` or `height` that differs is met by an ffmpeg lanczos resample to the exact size. A failed upscaler load saves the un-upscaled image and exits 0 in sd-cli, so the runner checks the output really is larger and fails `MODEL_INCOMPATIBLE` otherwise. A per-request `model` is refused on this engine.
- **Inpaint.** `sd-cli -i --mask --strength` on the image lane's own Z-Image Turbo files, with no weight of its own. The runner grows the mask by `grow_mask` (default 16), renders, and merges the render back over the source through the feathered mask, so the pixels outside the seam are exact. The image lane's `--vae-on-cpu` is not forwarded. Removal is clean. A large repaint that adds a new object can show the mask's rectangle, because Z-Image is not an inpaint model.
- **Guard.** `createLogGuard` has an upscale stage: the upscaler prints a small host buffer before its device buffer, and the default stage would kill that run and demand a diffusion buffer an upscale never has. The default stage is unchanged.
- **Limits.** Measured on a Vulkan GPU of another class (upscale 512 to 2048 in 8 s, inpaint clean), so the tier stays PROJECTED until a 780M has run them. `edit_image_generative` and `run_graph` still need ComfyUI.

### Fixed - a fresh Windows Vulkan install reaches a working stack on a data drive

- **Install home.** `install.ps1` no longer defaults to the OS drive. It picks a fixed NTFS or ReFS volume with at least 20 GiB free, never the OS drive, USB or a cloud drive: a drive already holding an install first, otherwise the one with the most free space. It records `OFFLOAD_HOME` for the user. An existing profile install stays where it is. `OFFLOAD_ALLOW_OS_DATA=1` keeps the profile. A box with no other disk fails loud and names both overrides.
- **Tool caches.** When the home is off the OS drive, the Go, npm, uv and pip caches and the build temp folders move under `<home>\cache`. Values the operator set stay, except TEMP and TMP.
- **Config shadow.** A leftover `LOCAL_OFFLOAD_CONFIG` stops the install with the exact fix, because it silently outranks the file the installer writes. `OFFLOAD_ALLOW_CONFIG_ENV=1` keeps it. `doctor` reports the same shadow as a warning.
- **Re-render.** Step 6 reads `install render --state`: a stale serving config is re-rendered, a hand-edited one is kept with a warning, and `OFFLOAD_RERENDER=1` replaces it. The old file is kept beside it.
- **Seat weights.** The installer now fetches what a tier's `media_seats` bind (whisper, Silero VAD, mmproj) and every file its seed layers name, and `agent_ctx_tokens` reaches the installed config.
- **Serving config path.** Both installers now write `serving_config_path`. Without it `doctor` read capacity as UNKNOWN on every fresh install.
- **Host tools.** The Windows installer gets ffmpeg through winget, and makes an edit venv with Pillow when no Python on the box has it. Without them the compose, edit and media routes could not run. On sd.cpp tiers `edit_image` now finds its script: the route read CONFIGURED while every call deferred.
- **A ComfyUI that is not ours.** A tier that blanks `run_graph_script` no longer installs anything into a ComfyUI it finds on the box. Elsewhere, pip's stderr no longer kills the step.
- **PowerShell 7 launches.** Started through `Start-Process` from PowerShell 7, Windows PowerShell inherited module paths that hide `Get-FileHash`, and every download failed its hash check. `install.ps1` and the engine build now repair the module path first.
- **Smaller fixes.** The selftest's `$(if` expression and the fleet launcher's `harness/` path. A 64 GB APU with an 8 GB carve-out shows 55.8 GiB, which the installer read as 56 and the harness as 55, so they disagreed on the 26B's RAM gate. Both now round to nearest.

### Fixed - the selftest measures what it says on Windows

- **Port wait.** A force-killed server's port stays listed long after its process is gone, measured 15 s and 74 s with a model on the card, against the 8 s the next probe waited. The next canary then read "port busy" as a failed load.
- **Exit codes.** Windows PowerShell reads `ExitCode` as empty unless the process handle was taken while it ran, so a finished render read as a failure.
- **Warm numbers.** The micro-bench warms the tier first. It read 0.3 tok/s from a cold load.
- **Agent smoke.** `local-agent --serve` cold-loads its planner seat before it listens, for up to 10 minutes, and the smoke allowed 30 s. A 26B seat on an iGPU would have failed it every time.
- **Other people's servers.** The selftest counted and killed servers by install path, which would have killed an owner's live seats. It now acts only on children of its own swap.
- **Real lanes.** The whisper and new vision canaries run the real lanes through `acceptance --only vision,stt`. Promotions the canaries earn are recorded in the receipt's `tuned` block, and the receipt is saved under `<home>\receipts`.

### Changed - tier amd-rdna3 binds the agent lane on 64 GB boxes

- **What it does.** The mid and high RAM bands bind `gemma-4-26b-agent` from `config_seed_ram_mid_high` and opt the node into remote agent work with one worker. Below that band the lane stays on the workhorse and the node stays out of remote agent work.
- **Why.** The seat serves `--parallel 1`, and the same RAM gate renders it. The tier has no ComfyUI, so its script keys are blanked and `upscale_model` removed: the shipped defaults read as bound routes in `doctor`.
- **Check.** A full installer rehearsal for this tier on Vulkan in a sandbox profile, then one real call per lane. It ran on a discrete card, so its numbers are not 780M measurements.

### Changed - the unified-memory tiers cap the host prompt cache at 8192 MiB on 64 GB boxes

- **What it does.** A tier may carry its own `cache_ram_mib_by_ram_tier`; a band it names wins over the top-level map. `amd-rdna3` and `amd-gcn` name `mid: 8192`, so their seats render `--cache-ram 8192` on a 56 to 119 GiB box. Every other tier and band renders what it did.
- **Why.** On a unified-memory box the memory of the card is the RAM of the host. The 26B seat takes about 17 GiB of it, and the top-level 16384 MiB cache on top would reach about 33 GiB of a 56 GiB machine its owner also works on. 8192 is the server default, so the floor rule of ADR 0056 holds.
- **Check.** `install render -profile amd-rdna3 -ram-tier mid` writes `--cache-ram 8192` (it wrote 16384), `-ram-tier high` still writes 24576, `amd-gcn` mid writes 8192 and `blackwell-16` mid still writes 16384. The figure is chosen, not measured against a contract stream.

### Fixed - the merged branch satisfies the guards main gained

- **What it does.** The leak gate walks a WAV the way it walks a PNG: it checks the RIFF/WAVE container and each chunk length, scans every chunk that can carry text (LIST/INFO, bext, iXML, id3, cue, labl, note, and any id it does not know) and any bytes after the RIFF, and treats only the fmt and data payloads as opaque; a .wav that is not a valid RIFF/WAVE, or is truncated, fails closed. `acceptance/assets/jfk.wav` is rewritten without its encoder tag (same format, same samples). The six literal refusal and bad-argument reasons of the upscale and inpaint doors get the codes their kind already has (config for a refused binding or a missing sdcpp file, contract for an out-of-range inpaint argument). The compact-description keep entry for the inpaint failure sentence names both engines.
- **Why.** Main gained the leak gate's unknown-binary rule, the defer-reason code walk and the compact-description ledger after this branch was cut; the branch's speech sample, its new reasons and its reworded inpaint description met all three.
- **Check.** The leak gate, ledger and mcpserver packages pass, and the tracked-tree gate passes with the rewritten WAV (the PCM samples hash the same through ffmpeg before and after).

### Security - three hardening fixes from the one review pass on this branch

- **What it does.** The Vulkan engine build never runs an MSYS2 installer it could not verify: when the release API's answer carries no sha256 for the asset, or the hash differs, the downloaded file is deleted and that engine build stops (the installer reports a failed engine build as a WARN and goes on). `acceptance --render` writes its no-cache copy of the config beside the config it copies, as `gate-config-<pid>.json`, instead of into the outputs folder; a copy older than a day beside the config and a `gate-config.json` an older build left in the outputs folder are removed at the start of a run. The leak gate's WAV walk scans the bytes of a `fmt ` chunk past its 40-byte header and every `data` chunk after the first, and fails a file whose sample chunk holds a run of 32 or more printable-ASCII bytes.
- **Why.** The installer was the one downloaded-and-executed file that still ran when no digest came back. The config copy can hold the fleet token, and the outputs folder is the caller's choice (a data drive, a share) and is kept, so a killed run left the token there. The WAV walk skipped two chunks wholesale, so text parked in them rode through unscanned.
- **Check.** Against the publisher's live release the real asset verified (43,742,664 bytes, digest matched) and the same asset with its digest removed was refused and deleted. One `acceptance --only media,edit` run on a config with a placeholder token: the copy appeared beside the config with `cache_path` empty, the outputs folder held no file with the token during or after the run, the stale `gate-config.json` there and a two-day-old copy beside the config were gone, and a fresh one stayed. The leak gate package and the tracked-tree gate pass with the embedded speech sample.

### Changed - the sd.cpp upscale and inpaint engines state the host RAM their call declared

- Main gained a rule while this branch was open: a media door whose lease declares host RAM states `host_ram_declared_gib` in its success answer, and `runIGPU` returns the grant it ran under. This branch's two new callers of `runIGPU` (upscale and inpaint through sd-cli) took two values and no longer compiled against it. Both now take the grant and name it in their answer through the same `mediaGrant.name`. The ComfyUI upscale answer is unchanged.
- **Checks.** `go build ./...`, `go vet`, and the existing sd.cpp, upscale and inpaint tests of the pipeline package. No test added.

## [0.213.0] - 2026-11-10 - Windows card-only renders declare their real host RAM, a busy deferral names its holder, run-graph refuses code-executing node classes, and the CUDA minor of llama.cpp assets is matched

### Changed - a command that reads ./config.json while the home config also exists says so on stderr

- **What was wrong.** Config resolves flag > `$LOCAL_OFFLOAD_CONFIG` > `./config.json` > `~/.local-offload/config.json`. A command run from a directory holding a `config.json` (a checkout of this repo keeps an untracked dev one at its root) read that file instead of the machine's real config and reported the wrong bindings as the machine's (a recipe readback said a family was unmatchable; `delegate` said delegation was disabled), with nothing naming the file it read.
- **What it does.** When the config came from the current directory (no flag, no environment variable), `~/.local-offload/config.json` also exists, and the two are different files (`os.SameFile`, so a symlink or the same path does not trigger it), every config-loading verb and `local-agent` print one line to stderr, once per process, naming both files and the ways out: `NOTE: config read from ./config.json in the current directory (<path>); <home>/.local-offload/config.json also exists and was NOT read. Pass --config <path>, set LOCAL_OFFLOAD_CONFIG, or run from another directory to use it.` `doctor`'s `config:` line carries the same fact, and `config.Source.ShadowedHome` records it. Precedence is unchanged, and the MCP server's stdout is untouched (stderr only).

### Fixed - a busy deferral names who holds the cards and when to come back, and a media door's success answer states the cards it ran on and the host RAM it declared

- **What was wrong.** The vision gate deferred with `gpu busy: generation job holds the lock (696s)` when the lease on the cards its seat is pinned to stayed held for the whole wait. A caller who saw one card held by its own card-scoped lease and another card free read that as a gate blind to card scope; the gate is card-scoped, the seat simply sits on two cards and one was held, and the sentence said neither. The media doors' busy deferral (`held by a media-class lease (Ns, reason "...")`) named no epoch, group, cards or term end, and the result carried no structured holder. A finished video, animate or music answer did not say which cards it ran on, and no media answer said the host RAM its call declared for its lease.
- **What it does.** A busy deferral that has a lease behind it carries `{"holders":[{epoch, class, reason, group, held_sec, remaining_sec, expires_at, devices}], "retry_after_sec": N}` in its data (`core.LaneHolder` grew `group`, `held_sec` and `expires_at`; the lane probe's holders carry them too), and its reason names the lease's epoch, group and cards and when its term ends. `retry_after_sec` is the lease's remaining term and is left out when it declared none or it has passed. The vision gate now says `gpu busy: the vision seat <model> sits on cards <id>, <id>; a media-class lease (epoch 1906, group <g>, cards <id>, reason "...") has held them for 696s and its term ends in 512s` (the seat's cards are left out when they cannot be said), keeping the `gpu busy:` prefix, and `video_watch` carries the holders block once on its all-windows-deferred answer. The video, animate and music answers add `devices` when the call held the card-only pair, and every media answer whose call declared host RAM adds `host_ram_declared_gib` (a `0` included) and `host_ram_commit_declared_gib` when a commit was stated. All additive: a caller that ignores the new fields sees the same answer.
- **Checks.** The vision-gate case in `TestVisionGPULockHeldDefersWithDistinctReason` pins the new sentence and the holders block; two busy-answer checks that asserted no data at all now assert no `waiter_token`. Not done: the sd.cpp video and audio lanes (`runIGPU`), run-graph and the image batch do not state the host RAM yet.

### Fixed - the generative edit door records its render footprint (VRAM and host peaks) like the image door, and a card-only music render is recorded under its own key

- **What was wrong.** A real `edit-image-generative` render finished correctly but `footprints.json` gained no entry for it: the edit door passed no sampling hook (the image, video, animate, audio and run-graph doors do), so the store held nothing to read about what an edit render held on a host, and `calibratedRAM` had no history to raise an edit call's declared host need to.
- **What it does.** The edit door now records under `(edit family, quant, image-edit)`: the family is the one the edit need names (`qwen-image-edit-2511` when `gen_edit_family` is unset, else `qwen-image-2.1`), the quant is the bound qwen-image-2.1 precision and `multicard` (or `<precision>+multicard`) under `gen_edit_placement: multicard`, and the task is the fleet's own `image-edit`. The edit need carries the same key, so three measured runs raise a later edit call's declaration like an image call's. The music door records a card-only render (`musicgen_placement: multicard`) as `(acestep, multicard, audio-gen)` and a single-card one as `(acestep, "", audio-gen)` as before, and the music need carries the same key. The voice path's key is unchanged. Entries recorded before this release stay as they are: music runs from a card-only placement sit under the single-card key until the window turns over.
- **Checks.** One case added to `TestTheCardOnlyPlacementHasItsOwnFootprintKey`.

### Fixed - the `flux3-klein/bf16` card-only row's Windows figures are the render's process-tree peaks (13 GiB touched, 19 GiB of commit), not a slow poll's reading of one process

- **What was wrong.** 0.212.0 gave the row `hostWindowsGiB {touched 12, commit 16}` from a 4 s poll of the ComfyUI process alone (11.24 GiB working set, 15.45 GiB private). The harness's own footprint sampler reads the render's whole process tree every 500 ms (`gpulease.TreeMemory`), and for the same run it recorded 12.3 GiB resident and 18.2 GiB private; a second run on the release build (1024x1024, 16 steps, seed 21, 182.1 s) recorded 12.3 and 18.3 GiB. The slow poll missed the commit peak, which falls at the start of the VAE decode: the decode's buffers land on the storage card while the DiT is still committed, and WDDM backs both with system commit. So the stated commit was about 2.3 GiB under what a render holds.
- **What it does.** `internal/mediacap/multicard.go` and `render/multicard-recipes.json` carry `{touched 13, commit 19}` (the tree's two peaks rounded up to whole GiB), and the row's evidence names both instruments. A FLUX 3 Klein bf16 call under `--placement multicard` on a Windows host with two fitting cards now declares 13 GiB touched and 19 GiB of stated commit. Linux is unchanged (0).
- **Seen on the release.** On `<node-b>` the first call after 0.212.0 declared 18.0 GiB of host RAM and 18.0 GiB of commit, not the row's figures: `calibratedRAM` raises a non-zero declaration to the 90th percentile of the last 20 recorded runs' resident peaks when that is higher, and that node's window still held runs from before 0.210.0's read-only encoder load (16.9-18.1 GiB resident). The row's figure is the floor that the declaration falls to as those runs age out, which is why the commit figure has to be right. `docs/systems/media-generation.md` now says a non-zero row figure is a floor.
- **Checks.** The existing parity pin and `TestAMeasuredCardOnlyRowDeclaresItsWindowsFiguresOnlyOnAWindowsHost` carry the new figures; no new test.

### Fixed - `generate-video --help` no longer says every clip plays at 16 fps

The `--frames` help named WAN's 16 fps for every family; an LTX-2.5 call plays at the machine's `videogen_fps`. The `--json` help now also says what a deferral looks like to a script: exit 0, `"ok": false`, `"deferred": true`, no file.

### Fixed - the CUDA minor in llama.cpp and whisper.cpp asset names is matched, never named, so `update` and the installer find the CUDA 13 build again

- **What was wrong.** llama.cpp names its CUDA assets with the toolkit minor and moves it between releases (`cuda-13.3`, then `13.4`, and the newest releases ship `cuda-13.5`). The asset table in `internal/update/resolve.go` and `$SOURCES` in `setup/install.ps1` both named `cuda-13.4` literally (the 12.4 and 12.8 names and whisper.cpp's `12.4.0` the same way), although the table's own comment said no version number appears in it. On every CUDA 13 node `local-offload update --resolve llama` ended in `no complete release found in the newest listing pages`, so no node on that family could update llama.cpp, and a fresh install on a CUDA 13 card could not find its build in the newest release.
- **What it does.** The pattern language has one more token, `<V>`, one dotted version of digits and dots, written after a literal CUDA major (`llama-<TAG>-bin-win-cuda-13.<V>-x64.zip`). A pattern with it is an anchored regular expression over the release's asset names, in the updater and in the installer's lookup alike; the major stays literal, so the cuda12 and cuda13 families do not blur. When a release carries two minors of one major the highest wins, compared number by number (13.10 above 13.5), and the candidate's notes (the installer's console) say so. The build zip and its cudart bundle must carry the same version: a 13.5 build with only a 13.4 runtime bundle is not a complete set and the release is stepped back from, as a missing asset is. The download URL, digest, checksums lookup and journal use the matched asset's own name. A new upstream minor needs no edit.
- **Checks.** `local-offload update --resolve llama` on a CUDA 13 node names a `cuda-13.5` build of a current b-tag instead of the error. `setup/tests/install-config-seed.test.ps1` pins the new patterns and resolves them, on Windows PowerShell 5.1, against the real asset names of release b12244 (cuda13 pair to 13.5, cuda12 pair to 12.4). The two-minor and mismatched-pair cases were run once on both the Go and the PowerShell side against fake listings.

### Fixed - the media queue listing no longer shows a waiting ticket whose owner process is gone

- **What was wrong.** `offload_status` section `media_queue` listed two tickets from three weeks earlier: state `waiting`, `owner_alive: false`, `holds_place: true`, and a `why` sentence written while the owner was alive ("1 caller(s) hold a place in line ahead of this call ..."). A reader took that for a dead caller keeping a place in line for a card. The queue's own rule is that a dead owner's waiting ticket is debris, but the sweep that removes it ran only inside a scan cycle of a process that has a waiting ticket itself, so on a machine where nobody queued for weeks the debris stayed on file and in the listing.
- **What it does.** `mediaremote.Queue` now sweeps before it lists, and drops the places the sweep returns from the lease line the way the scan cycle does (it takes the status server's runner for that). A dead owner's waiting ticket is gone from the listing and from disk after one `offload_status` call. A dead owner's ticket that was already placed on a node, or is in flight, is unchanged: it is kept for `deadKeep` so the next identical call adopts it, and the listing shows it with `owner_alive: false` until then.
- **Checks.** One case added to `TestSweepRemovesDebrisAndTheRowMemoryForgetsAGoneNode`; no new test.

### Fixed - the run-graph door refuses a graph that holds a node class that executes caller-supplied code

- **What was wrong.** A graph is data, but a third-party ComfyUI node pack can ship a node class that runs one of its string inputs as Python: the `ModelTest` class of the `ComfyUI-Image-Filters` pack runs its `code` input through `exec()`. Once that pack is installed in the ComfyUI the door uses, any submitted graph holding a `ModelTest` node ran arbitrary Python on the node's host, with the ComfyUI process's rights. The runner's preflight refused only classes that are missing, and nothing refused one that is present and dangerous.
- **What it does.** `render/refused-node-classes.json` lists such classes by name (one row today, `ModelTest`; a row is added only for a class whose pack source was read and found to execute a caller-supplied input). `render/comfy-run-graph.mjs` reads the graph against it before it provisions anything or starts or contacts ComfyUI, and a template's converted graph right after conversion: a hit is the typed defer `NODE_CLASS_REFUSED` with the class as `ref` and a sentence naming the class, its pack and why, and saying to remove the node. A fleet node refuses the same graph at ack time with a `400` before a job, a temp file or a lease exists (`mediacap.CheckGraphNodeClasses`, a Go copy held to the file by the existing comparison test), and the image, video and music runners refuse a `--graph` file with the same check before they post it. The match is exact and case-sensitive (`class_type` of an API graph, `type` of a UI-format workflow node). The local door answers the defer with `defer_class: contract`, not a capacity "try later": retrying the same graph never helps. A table file that cannot be read refuses every graph.
- **Checks.** One case in `render/comfy-run-graph.test.mjs` (a `ModelTest` graph is refused before any satisfy, start or post, a template's converted graph too, and the same graph without it runs); the existing node-pack table comparison test now also holds the Go copy to the new file.

### Fixed - a card-only video call that falls back to the streaming estimate says why

- **What was wrong.** A video call that asked for the card-only placement (`videogen_placement: multicard`, `--wan-placement multicard`) and did not get it was declared the ordinary streaming set with no word about the placement. Seen on a node with two 15.0 GiB cards, `videogen_family` `ltx25` and a stray top-level `videogen_wan_resident_gb: 2`: the door printed only `34.3 GiB host RAM (estimate: ltx25: unet 20.0 + text encoder 14.3 = 34.3 GiB does not fit the 15.0 GiB card (14.0 GiB usable), so the weights stream from RAM)` and deferred. Nothing said the card-only placement had been asked for and refused, or that the 2 GiB resident share had pushed 18 GiB of the 20 GiB DiT onto the storage card, which holds 14 GiB usable. Without that key the same call is admitted card-only (the family's own share is 9 GiB).
- **What it does.** Every branch where the Wan 2.2, LTX-2.5 or WAN-Animate-2 card-only sizing falls back to the ordinary set now appends the reason to the declaring line: the placement was asked for, the recipe did not fit the two leased cards, each card's peak against the room it has (the compute card against the whole larger card, the storage card against what the smaller one has after the runner's reserve), and, when the call's resident share is not the family's own, that share and its value (`videogen_wan_resident_gb`, the family's `wan_resident_gb` or `--wan-resident-gb`) and how much of the DiT it leaves on the storage card. A lease that does not hold exactly two cards, or a DiT file that cannot be sized, says that instead. The figure declared is unchanged.
- **Checks.** `TestTheResidentShareIsReadFromTheCall` carries the LTX-2.5 case above and the Wan one; no new test.

### Fixed - a measured card-only recipe with no Windows figures no longer declares 0 host RAM on a Windows host, nor does a card-only video or animate call

- **What was wrong.** A card-only (`--placement multicard`) row that was measured declared 0 host RAM on every host. The 0 is a Linux measurement: there the read-only map's pages are clean file pages `MemAvailable` already counts. On a Windows host the same render holds real memory, the map's pages in the working set and the card allocations in system commit: this box's own footprint records show a krea2 card-only render at 27 GiB resident and 31 GiB of commit, and a qwen-image one at 16.6 and 24.5 GiB, while the door declared 0 for both. Only `flux3-klein/bf16` carried Windows figures. The card-only video and animate calls (`ltx25`, `wan22`, `wan-animate2` under `--wan-placement multicard` / `--placement multicard`) declared 0 the same way, from zeros measured on Linux nodes only: the one Windows run the footprint sampler has of them, an `ltx25` clip, held 23.0 GiB resident and 29.4 GiB of private bytes.
- **What it does.** On a Windows host a measured card-only row that fits the two leased cards but carries no `hostWindowsGiB` keeps the ordinary estimate, and the declaring line says why: its 0 was measured on a Linux host and no run has measured what a Windows host holds for it. Once a run on Windows has measured a row, its figures go in `render/multicard-recipes.json` (`hostWindowsGiB`) and the row declares them, stated, as `flux3-klein/bf16` does. The card-only video and animate calls do the same: on a Windows host a call that fits the two leased cards declares the figures a Windows run of its family measured (`videoWindowsFigures` in `internal/hostneed/hostneed.go`), stated, and a family with no entry keeps the ordinary estimate, the whole set, with the reason. `ltx25` has its entry: 24 GiB touched and 30 GiB of commit, from one 448x832 clip of 49 frames on two 16 GiB cards from a cold instance (23.0 GiB resident and 29.4 GiB of private bytes at the peak, while the door declared 0). The figures stand for a weight set no larger than the measured one, within 5 percent. `wan22` and `wan-animate2` have none yet. Linux is unchanged (0, marked card-only for images).
- **Checks.** `TestAMeasuredCardOnlyRowDeclaresItsWindowsFiguresOnlyOnAWindowsHost` carries the new case, and `TestTheResidentShareIsReadFromTheCall` carries the fitting `ltx25` call on a Windows host (the measured figures, stated). The tests that pin the Linux zero now say Linux (`imgFacts`, `wanFacts` and `ltxFacts` set `GOOS`; the pipeline tests that run the real door expect the zero only off Windows).

## [0.212.0] - 2026-11-09 - the flux3-klein/bf16 card-only recipe is measured on Linux and Windows, and a measured card-only row declares host RAM by operating system

### Changed - the `flux3-klein/bf16` card-only recipe is measured on both operating systems, so a two-card Linux node with little host RAM admits FLUX 3 Klein and a Windows host declares what it was measured to hold

- **What it does.** `render/multicard-recipes.json` and `internal/mediacap/multicard.go` promote the `flux3-klein/bf16` row from `predicted` to `measured` (storage peak 6.5 -> 7.0 GiB; compute stays 13.5). Under `--placement multicard` (or `imagegen_placement: multicard`) a FLUX 3 Klein bf16 call on two leased cards that fit the peaks now declares 0 host RAM on Linux instead of the 18.6 GiB weight set, so a host with 14.8 GiB of RAM admits it; on Windows it declares 12 GiB touched and 16 GiB of commit, the measured peaks rounded up to whole GiB.
- **Measured** 2026-11-09 on node-i (two A2 16 GB, 14.8 GiB host RAM) with the read-only loader and the prompt upsampled by the `flux3-pup` llama-swap seat: 1024x1024, 16 steps, 117 s for the call (85.17 s on ComfyUI's clock, 3.6 s/it), per-card totals 11,148 MiB compute / 6,872 MiB storage (nvidia-smi, CUDA context included), ComfyUI anonymous RSS 1.65 GiB with every weight file-backed, MemAvailable never under 11.30 GiB; the output image inspected. Measured the same day on the Windows node (two 5060 Ti, 170.8 s, per-card totals 11,238 / 6,270 MiB): the ComfyUI working set peaked at 11.24 GiB while the plain loader copied the DiT from the read-only map to the card and its private commit at 15.45 GiB (WDDM backs the card allocations).
- **A measured card-only row now declares by operating system.** New row fields `WindowsHostGiB`/`WindowsCommitGiB` (`internal/mediacap/multicard.go`; the JSON's `hostWindowsGiB` `{touched, commit}`, pinned by the parity test) and `hostneed.Facts.GOOS` (`""` = this process's `runtime.GOOS`). On Linux a measured row declares 0 as before (the read-only map's pages are clean file pages MemAvailable counts). On Windows a row that carries Windows figures declares them, stated: `flux3-klein/bf16` declares 12 GiB touched and 16 GiB of commit (the 11.24 and 15.45 GiB peaks rounded up; the commit is admitted against the commit limit, as a stated `--ram-commit` is), instead of the 18.6 GiB set it declared while predicted. The other eight measured rows carry no Windows figures and declare 0 on every host, exactly as before.
- **An in-graph upsampler keeps the ordinary estimate.** The row was measured with the prompt upsampled outside ComfyUI (`imagegen_upsampler` naming a llama-swap model, the `flux3-pup` seat). A call whose graph loads the upsampler FILE (`imagegen_upsampler` ending in `.safetensors`, the runner's `--upsampler`) is a load no run measured with the read-only loader (the 2026-10-24 in-graph run held about the whole set in private bytes), so it declares the set with that file in it, on either system, and says why. `gpu reserve -- node render/comfy-generate.mjs ... --upsampler <file>` now counts that file: the command path read `--ckpt` and `--clip` but not `--upsampler`, so a hand-run runner command under-declared it by the file's size (9.08 GiB).
- **Needs ComfyUI-MultiGPU from the mirror at `98eb6bd` or later on a ComfyUI past `d07dff45`** (2026-10-22, "Fuse and strip the Flux2 VAE through comfy-kitchen"): the Flux2 VAE decode then runs through comfy_kitchen on the storage card, and upstream's DLPack guard staged its inputs to the compute card — `cudaErrorIllegalAddress`, the prompt worker died, reported by the runner as `IMAGE-PLACEMENT-OOM`. The mirror's second local fix (PR #2) stages relative to torch's current device. The doctor's `MISSING_NODE` hint (`render/comfy-nodes.mjs`, `internal/mediacap/routeneeds.go`) and `docs/systems/media-generation.md` "Archival" name both fixes and the read-only deploy-key path a node without the operator's git credential uses to reach the private mirror.
- **Unchanged.** The `flux3-klein/nvfp4` row stays predicted; every other row's figures and basis; the single-card placement; the recipe digest (none of this enters it).
- **Details.** `docs/systems/media-generation.md` (FLUX 3 Image Klein card-only placement; Archival).

## [0.211.0] - 2026-11-09 - a generative edit runs on fleet nodes, generate-image --batch gets row defaults and a snapped resume, fleet/health answers in milliseconds under a hung engine, gpu reserve admits by the lease's observed RAM, voice sampling knobs travel, the animate lane runs card-only on two cards, and the two-card tiers declare the flux3-klein upsampler seat

### Added - the FLUX 3 Klein prompt-upsampler seat (`flux3-pup`) is declared by the two-card and larger CUDA tiers, so a rendered llama-swap config carries it

- **What it does.** A new media seat kind, `upsampler`, renders a plain llama-server entry for BFL's prompt upsampler (`flux3-klein-pup/flux-3-image-klein-pup-Q6_K.gguf` under the models dir, alias `flux3-klein-pup`, `-ngl 999 -c 8192 --flash-attn on --jinja --reasoning off --cache-ram 0`, ttl 300). `ampere-2x16`, `blackwell-2x16` and `blackwell-3x16` declare it as a swappable seat named `flux3-pup`, pinned to the utility card (the one holding the tier's whisper seat; `__UTILITY_CARD__` on `ampere-2x16`, card 0 on `blackwell-2x16`, card 2 on `blackwell-3x16`), so `local-offload install render` writes it into the stamped config and a node's `audit-yaml --against-render` reports MATCH instead of HAND-EDITED.
- **Why.** The flux3-klein family calls a llama-swap seat before its render lease when it names one in `imagegen_upsampler`, but that seat existed only as a hand-written block in one operator's unstamped config. A two-card node whose config is rendered could not have it: a hand edit moves the file to HAND-EDITED and the next render drops the block. The recipe digest includes the upsampler's model name, so every node has to call it by the same name, `flux3-pup`.
- **Binding.** The seat writes no config key (`BindingKey` answers empty, like a registered extra). `imagegen_upsampler` is a flux3-klein family key; writing it flat would change every other image family, and these tiers seed no flux3-klein family to put it in. A node that binds that family names the seat itself (`"imagegen_upsampler": "flux3-pup"`), so a node with the seat and a node without it behave the same for every other family.
- **Details.** The seat takes `model`, `ctx_size`, `residency`, `ttl`, `aliases` and `gpu_env`; mmproj, bin, sampler, split and `extra` fields are refused rather than silently dropped. It is placed by the existing `__SEATS_SWAPPABLE__` marker (an alternative of the heavy seats, never co-resident with them). Weights stay out of band like every seed; `install render` warns while the file is missing. The tier pages under `docs/tiers/` are regenerated, and `docs/OPERATOR-GUIDE.md`, `docs/systems/media-generation.md`, `docs/systems/setup-installer.md` and `setup/SETUP-AGENT.md` describe the seat.

### Added - a card-only placement for character animation, so a node of two 16 GB cards can run the animate lane

- **What it does.** `animategen_placement: multicard` (with `animategen_resident_gb`) runs WAN-Animate-2 on the two non-display cards of a lease with no host RAM. The int8 DiT (15.5 GiB) is split through ComfyUI-MultiGPU's DisTorch2 loader, a resident share on the compute card (cuda:0, the launch lists it first, as for LTX-2.5) and the rest on the storage card; the umt5 encoder, clip_vision_h and the VAE sit on the storage card, and the encoder is taken off the cards after the prompt is encoded and before the DiT is placed. `render/comfy-animate.mjs` takes `--placement single|multicard` (default `single`, the graph and launch as before, node for node), `--resident-gb` (default 5) and `--cards`; `--print-graph` prints the resolved graph and exits without staging, leasing or contacting ComfyUI. `single` is unchanged.
- **Why.** One 16 GB card holds about 15 GiB and a node that runs ComfyUI with `--gpu-only` cannot stream the DiT through host RAM, so the animate lane could not run on a node of two 16 GB cards at all.
- **Details.** The planner is `planMulticard({ isAnimateGraph: true })` in `render/wan-multicard.mjs` and reuses the video placement's cards, roles, instance key, launch environment and lease confirmation. Its fit check states the arithmetic: two 14.996 GiB cards, 1 GiB reserved and the default 482x854x81 clip fit a resident share of 3.9 to 7.1 GiB, and a share outside what a card holds (or a `.gguf`, bf16 or fp16 DiT) is refused before ComfyUI starts, with the figures. The door (`animateNeed`) leases the pair and `hostneed.ForAnimateCardOnly` declares 0 host GiB when each card fits its stage. The recipe row a node advertises (`wan-animate2`) is name and files and does not carry the placement. `doctor` checks the MultiGPU classes the graph names (`CLIPVisionLoaderMultiGPU` is added to both node-pack tables).
- **Not measured.** No animate run was made on two cards: the file sizes are exact, the activation and overhead figures are chosen from the Wan 2.2 two-card benchmark, and the runner says so once (`ANIMATE-PLACEMENT-NOTE`). The first real run is the measurement.
- **Check.** The single graph was compared with the one built before the change (identical); `--print-graph` with `--placement multicard --cards <a>,<b>` on a three-card box printed the DisTorch2, MultiGPU and release nodes with their devices, and `--resident-gb 12`, `0` and `2`, a display card, no cards and a `.gguf` DiT were each refused with the reason. Docs: `docs/systems/media-generation.md` ("Card-only animate"), `docs/OPERATOR-GUIDE.md`, `render/README.md`.

### Added - a generative edit runs on a fleet node: `image-edit` task, `edit_recipes`, `route` on the MCP tool and the `edit-image-generative` verb

- **What it does.** A node with a generative edit binding and `fleet_media_inputs` on now lists `image-edit` in `supported_task_types` and publishes `edit_recipes[]` in `/fleet/health` (additive, omitted otherwise). A row is the node's capability for the edit lane: the edit graph, the UNet, the text encoder, the VAE and the set of LoRA files it holds, each with its size and content fingerprint, plus `lane: "edit"` and a digest. The preset, steps, cfg, canvas, placement, seed and negative prompt are not in it. `POST /fleet/media-job` carries the job (the target as the file `image`, up to nine references as `images_1` to `images_9`, up to ten files in a bundle for this task); a payload sent to `/fleet/dispatch` is refused.
- **Refusals before any render.** The job must carry the `recipe_digest` its asker matched. The node recomputes it from the files on disk and answers `412` (cause `pending`, `unreadable` or `changed`, as for images) on a mismatch, before anything is queued or leased. It then refuses with `400` what can never render: references on a family that is not `qwen-image-2.1`, more than ten images, `preset` on `qwen-image-2.1`, `megapixels` outside 0.01 to 16, and a multicard canvas above the card-only recipe's 2.0 MP.
- **Per-request canvas and placement.** An edit may carry its own `megapixels` and `placement` (`single` or `multicard`), which replace `gen_edit_megapixels` and `gen_edit_placement` for that call. The local edit door honours them too; with neither present it behaves as before.
- **Why.** Image generation spills to other nodes because a recipe, a task type and a 412 check exist for it. The edit lane had none of the three, so a second node with the same Qwen-Image-Edit files could not take an edit.
- **The asker.** `offload_edit_image_generative` takes `route` (`local`, `auto` default, `remote`), `remotes`, `wait_s`, and per-request `megapixels` (0.01 to 16) and `placement` (`single` or `multicard`). It builds this machine's edit recipe with the function a node uses to publish its own and picks a node only when the digest is equal, the node serves `image-edit` and `media-job`, and it runs the same release; a node whose files differ (one LoRA of another size, say) is refused by name and never sent the job. A busy lane is a ticket, as for images; the source and reference images travel in a hash-checked `media-job` bundle (target plus up to nine references) and the output is fetched back verified.
- **The verb.** `edit-image-generative` (not `edit-image`, the PIL editor): single mode (`--image`, `--ref` repeatable, `--prompt`, `--out`, `--negative`, `--seed`, `--steps`, `--cfg`, `--preset`, `--megapixels`, `--placement`, `--route`, `--remote`) and `--batch rows.jsonl` with `--results`, `--resume` and `--spill`. Flags are the default of each row and a row's own value wins; `--seed S` gives a row without a seed `S` plus its 0-based index, stable across `--resume`. The renderer makes one still per process, so a batch hands each side one row at a time. `--resume` skips a row whose file decodes as a PNG of the size the edit canvas rule gives for its source and megapixels (the rule the renderer applies). `--dry-run` prints each row's request, this machine's edit digest and every roster node's match verdict and renders nothing.
- **Unchanged.** Every `image_recipes` digest: the lane field enters the digest only when set. `render/noise-seed.mjs` and the seed are untouched.
- **Details.** `docs/systems/fleet-node.md` (the generative edit lane on a node), `docs/FLEET-NODE.md`, `docs/OPERATOR-GUIDE.md`, `docs/systems/media-generation.md` (the generative edit across the fleet), `docs/systems/mcp-server.md`, `README.md`.

### Fixed - a busy fleet node answers its health probe in well under a second

- **What happened.** Askers read a node's `/fleet/health` before placing image work. While a node was rendering and
  loading weights, those probes timed out and the asker concluded that no node served image-gen. Two parts of the
  handler could hold a probe for a long time: a request that found the node's llama-swap residency answer too old
  waited up to 1.5 s for the refresh, and every request that arrived while a slow refresh was still running waited the
  full 1.5 s again (measured: five probes in a row at 1.5 s against an unreachable engine). The disk reads behind the
  media routes and the image and media recipe rows were rebuilt inline once a minute, so a busy disk stalled that
  request as well.
- **What changed.** The residency wait is now 400 ms and only the first request of a refresh cycle pays it; the rest
  serve the previous answer at once. The three disk reads run one at a time on their own goroutine and a request waits
  for a rebuild at most 250 ms, otherwise it serves the last known value. Nothing is served silently: the payload gains
  an additive `stale_reads` list of `{name, age_ms}` (omitted when every part is fresh) naming each part served from an
  older reading. No field is dropped or renamed. A part that has never been read is still waited for in full.
- **Measured** on a scratch node with image families and an unreachable engine address: probes against the
  unreachable engine went from 1.5 s per request for the first several seconds (and again each minute) to one 0.42 s
  request at start and about 3 ms after, plus one request of about 0.5 s when the minute-old reads are rebuilt; a node
  with reachable engines answers in about 3 to 8 ms warm.
- **Where it shows.** `docs/systems/fleet-node.md` (the `stale_reads` row and the residency paragraph).

### Fixed - a second media lane no longer waits behind host memory the first lane never took, and a hold bound no longer leaves its card idle

- **What happened.** Two media lanes ran on one two-card node. The first declared 36 GiB of commit and peaked at about 25 GiB while its weights moved onto its card. The second (`gpu reserve --ram 28 --ram-commit 36`) was told `+28.0 GiB still to load by leases already running` for the whole ten minutes of the host RAM hold bound, long after the first had loaded, then failed with `the host never had the room` and exit 1. Its card sat idle until someone launched the command again by hand.
- **What changed (admission).** A running lease is now credited with the highest commit its process tree has been seen to hold once that peak has plateaued: four samples at least 2 seconds apart over at least a minute, with no rise past half a GiB (`internal/gpulease/hostram_observed.go`, using the same process-tree measurement the guard already took). Its still-to-load figure is then its declared commit less that peak, never below zero: 36 declared and 25 observed leaves 11, not 28, and the wait line shows the 11. Before the plateau, or when the tree cannot be read, nothing changes: the lease is credited with what it holds now only, so a job still loading is never counted as finished. Only commit is credited, not the working set, which the OS can trim.
- **What changed (hold bound).** When the host RAM hold bound passes, a `gpu reserve ... -- <command>` with `--wait` time left now prints one line, lets the cards go and queues again for the same cards (anything waiting for them goes first), instead of exiting. It exits non-zero only when `--wait` is spent, with the same message as before. `--wait 0` and `--detach` reserves still release and exit at once. The seat stays cleared between attempts and is warmed back when the reserve ends.
- **Docs.** `docs/systems/gpu-lease.md`, `docs/OPERATOR-GUIDE.md` and the `--ram-hold-max` help text describe both changes.

### Fixed - The deletion guard (H-51) no longer reads a pull request branch that only sits behind main as deleting the files main gained after the branch forked. On a pull request it now compares the base tip with the merge result of base and head (`git merge-tree --write-tree`, falling back to the merge-base when that tree cannot be made); a real undeclared deletion and a merge whose tree drops what its first parent carried are refused as before. Before, every open pull request went red each time another one merged a changelog fragment.

### Fixed - `generate-image --batch` keeps the flags you typed, resumes at the size the family renders, and spills while the lane is busy

- **Flags were dropped.** `--negative`, `--width`, `--height`, `--steps` and `--seed` were read on the batch verb and then ignored, so a batch
  rendered without its negative. They are now the defaults of every row that does not set its own, on the warm session, the tickets, the spill
  workers and the one-at-a-time path. A row's own value wins. With `--seed S`, a row without a seed gets `S + i` (its 0-based position in the
  file), so the seeds stay the same on a `--resume`.
- **`--resume` re-rendered every picture.** A job asked 1600x900, the family rendered 1600x896, and the resume check wanted 900. The size is now
  snapped once, before anything is placed, to the grid the family renders at (16 px for `qwen-image`, 32 px for `qwen-image-2.1`), so the
  asked size, the rendered size and the resume check agree and a finished picture is skipped.
- **`--spill` needed a free lane.** It now also starts while this machine's lane is busy: the matching nodes work the shared queue at once, and
  this machine's warm session joins when the lane frees (it asks the same lane probe the ticket scan uses, every 10 s). With no matching node
  it behaves as before.
- **Inherited lease.** Inside `gpu reserve`, a call that asked for `--spill` or typed `--route auto|remote` now prints one line on stderr saying
  fleet ticketing and spill are off there and to run the call outside the lease to use them. The helper is `mediaremote.InheritedLeaseNotice`.
- **A slow node health read.** A node whose cards are busy can answer its health read slowly; one timeout was taken as "no node serves image
  generation" and the batch slept up to five minutes. That read is now asked once more after 2.5 s before the node is counted as absent.

### Added - `--placement single|multicard` on `generate-image`, `offload_generate_image` and the fleet image payload, and `--dry-run` on the batch

- **Per-call placement.** `generate-image --placement` (also on `--batch`), the `placement` parameter of `offload_generate_image`, and the
  fleet image-gen payload lay a card placement over the family's own `imagegen_placement` for that call. The node builds the request with it
  the way it reads its config. It is not part of the recipe digest, so it never changes which nodes match.
- **`--dry-run`.** With `--batch`, prints the resolved rows (defaults applied, sizes snapped, seeds and outs fixed, and with `--resume` which
  rows would be skipped) and exits. It renders nothing, asks no lane and contacts no node.

### Fixed - voice sampling knobs are carried to the voice worker, and transcribe can return word times with VAD off

- **Voice sampling was silently dropped.** `generate-audio` / `offload_generate_audio` take `cfg_weight`, `exaggeration`, `temperature`, `repetition_penalty`, `min_p` and `top_p` (CLI `--cfg-weight` and so on). The default (generalist) voice path used to send only `--clone` and `--lang`, so a `cfg_weight` of 0.3 changed nothing; now each knob given is sent to `render/tts.mjs` (which already takes all six), for the default and the fine-tuned engine, and a request's value replaces the fine-tuned recipe's. A knob not given keeps the engine default (0 is a real value for `cfg_weight` and `min_p`).
- **Never dropped, always named.** A value out of range or not a number, a knob on `kind` music, and a knob on a voice lane that has no such control (the speech-server endpoint, the audio.cpp engine) come back as a refusal that names the knob and the range, before anything renders.
- **Fleet.** The knobs travel in the fleet `audio-gen` plan and payload, and the node's builder reads them. They are part of the default output file name, so a retake with another `cfg_weight` is a different take. A node publishes `voice_sampling_honoured` in `/fleet/health` and a call that names a knob is placed only on a node that does, because an older node would drop them and render with its own defaults.
- **Word-timed transcripts.** `local-offload transcribe --words` / `offload_transcribe words=true` adds `words[]` (`word`, `start`, `end` in seconds, `offsets{from,to}` in milliseconds as whisper.cpp writes them, `probability`) and `words_path`, a file in the shape of `whisper-cli -oj`. A words call decodes at temperature 0 with no temperature fallback (`temperature_inc=0`; the seat's default steps up by 0.2), so the same audio gives the same words on a rerun. A transcript with no word times is a defer, not an empty list.
- **VAD per call.** `--vad on|off` / `vad` sends the whisper server's per-request `vad` field, so `off` decodes a file without the voice-activity detector even on a seat started with `--vad`; `on` needs `stt_vad`. Both options travel to a fleet node on the stt upload door (an older node refuses the unknown field with a 400), and are refused by name on the hq tier served over the OpenAI protocol and on `engine: npu`, which have no word times or VAD switch.
- **Why.** A narration pipeline that moves its voice take and its word-timing gate onto the harness needs the same sampling it uses today and the same un-VAD'd, deterministic word times; both were silently different.

## [0.210.0] - 2026-11-09 - a node can take only its operator's personal callers, a wedged ComfyUI is reaped, generate-image --batch --spill feeds matching nodes, node rows say what media they render, and the ampere-2x16 tier gets pooled two-card seats

### Fixed - an edit at the seed that rendered its source no longer comes out burnt

- **What it does.** `render/noise-seed.mjs` mixes the caller's seed with the bytes of every source image. That mix is the KSampler seed for both edit families (`render/comfy-edit.mjs`, `planEdit`) and both inpaint families (`render/comfy-inpaint.mjs`). The same seed and the same file give the same render. The result and the runner's `queued` line still carry the caller's seed, and the plan's `describe` names the noise seed.
- **Why.** ComfyUI draws a KSampler's starting noise from its seed in the latent's own shape. A source rendered at seed S, then edited at seed S on the same canvas, starts from the noise that made the source, and Qwen-Image-Edit-2511 burns that edit: posterized colour and clipped channels. A pipeline that keeps one seed does exactly that, and so does a chain of edits at one seed.
- **Check.** On node-i (two A2s), 2026-11-08, a card-only 2511 edit (fp8mixed, Lightning 8-step, 1.0 MP) of a source rendered at seed 7:
  - at seed 7, 21.5 % of the pixels had a channel at 0 and 14.0 % one at 255;
  - at seeds 8 and 1234, with nothing else changed, 1.1 % and 0.3 %, and both edits were clean when looked at.
  - The burn stayed the same with the fp8 or the bf16 encoder, without the vision tower, under either reference method, as a Q3_K_M GGUF on one card, and at 40 steps without the LoRA. Without the reference latent, the graph rendered clean.

### Changed - the qwen-image-2.1 int8 convrot edit is measured card-only, so a 16 GB host can run it through the typed door

- **What it does.** The `qwen-image-2.1-edit/int8_convrot` row of `render/multicard-recipes.json` and `internal/mediacap/multicard.go` is now `measured`, with the peaks of a live run: 12.9 GiB on the compute card and 7.5 GiB on the storage card, at the DiT-sequence cap.
  - Admission therefore declares no host RAM for that edit, as it does for every measured row.
  - A predicted row declares the weight files' sum. That is more than a 16 GB host has, so the edit used to be refused at the door.
  - The docs table also corrects the bf16 edit row's cell, which still read 14.4 / predicted although the row has been measured at 14.5 since 2026-10-20.
- **Check.** On node-i (two A2 16 GB, 14.8 GiB of host RAM), compute-first, under a reservation of both cards with 0 GiB host RAM declared: the turbo int8 DiT, the bf16 Qwen3-VL-8B encoder and one 1024x1024 source.
  - **At `--resolution 1440`** (4.15 MP, just under the cap): the encoder phase peaked at 12.82 GiB (compute) and 7.47 GiB (storage), the sampler at 8.76 GiB, the decode at 3.29 GiB. The prompt took 227.6 s.
  - **At `--resolution 1024`:** the peaks were 12.41 and 6.63 GiB, and the prompt took 88.8 s.
  - **Host memory:** the encoder was filled from the read-only map with 0.0 MiB anonymous memory, ComfyUI's anonymous memory peaked at 1.60 GiB, and host free memory never fell under 11.24 GiB.
  - **Output:** both edits were the asked edit, and none of their pixels were clipped at 255.

### Added - `generate-image --batch --spill` feeds matching fleet nodes while the warm session runs

- **What it does.** `local-offload generate-image --batch jobs.jsonl --route auto --spill` runs two ways at once when this machine's lane is free and at least one roster node renders the same image recipe (same digest and release, matched by the code the ticket path uses, from the roster the ticket path reads). The jobs go into one shared queue. This machine's warm session takes the queue in chunks (each chunk is one warm ComfyUI session; a chunk is the jobs left divided by the workers, at least 4, so the first is large and they shrink). Each matching node gets a worker that takes one job at a time through the single-render call pinned to that node. `--jobs N` bounds the node workers (default one per matching node). A node with no place for a job hands it back to the queue; a held local lane or a stopped warm session leaves the rest to the nodes. With no matching node, no fleet or a busy lane, `--spill` prints why on stderr and in the JSON (`spill_note`, with `cluster` naming each node's miss) and the batch runs as `--route auto` does without it. The JSON `mode` is `spill` when it spilled. Result rows (`i`, `out`, `node`, `family`, `verdict`, `ms`), `--resume` and the exit status are unchanged. `--spill` is refused with `--route local` or `--route remote`.
- **Why.** Two GPU nodes rendered the identical krea2 recipe, but `--route auto` chose one mode at the start: a free local lane ran the whole file in one warm session and never used the matching node, and only a busy lane turned jobs into tickets. An operator wanting both busy had to split the jobs file by hand and run two commands.
- **Warm session across chunks.** The warm call takes a fixed list written to a jobs file the render script reads once, so a session cannot be fed more jobs after it starts. `--spill` therefore runs one warm session per chunk (the checkpoint loads once per chunk, not once per picture) rather than changing the render script.

### Added - `local-offload media-recipes [--json]` prints this machine's family recipes

- **What it does.** A read-only verb that prints the image families as the fleet node publishes them in `/fleet/health` `image_recipes` (name, default, digest, each file with bytes and fingerprint, and any file with no fingerprint yet), and the video, animation and audio rows of `media_recipes`, plus the harness release. It uses the same functions the node's health uses (`fleetnode.ImageRecipesWith` now holds the row building; the node still passes the non-waiting fingerprint read, the CLI the blocking one). It loads no model.
- **Why.** The only way to compare two machines' digests was a `curl` of `/fleet/health` with the bearer on each; `--spill` and the ticket queue match on that digest.
- **Check.** `go build ./...`, then `go run . media-recipes --json` on a dev machine: six image families (krea2 default, flux3-klein, qwen-image, qwen-image-2.1, qwen-image-2.1-fast, qwen-image-2.1-turbo), each with a digest and all files fingerprinted, plus the five media rows. No spill batch was run (the GPUs were rendering production work); the existing `internal/mediaremote`, `internal/fleetnode` and root guard tests pass.
- **Details.** `docs/systems/media-generation.md` (the image batch section), ADR 0083 decision 13, `docs/OPERATOR-GUIDE.md` (comparing recipe digests).

### Added - fleet node rows say what media a node renders; every spill lane can pin a node; the PAIR ingress is checked

Three changes from a media session's feedback.

A caller concluded a GPU node had "no image or video engine" because the `offload_status` fleet row showed only `served_models`, which
lists llama-swap chat seats. The row now carries a `media` block built from the node's own `/fleet/health`: its media task types, the
image, video, animate and audio families, the state of its edit route, the configured and not configured route names, and its loadable
model families (`loadable_model_families` and `image_families` are now decoded). The block is absent for a node that published nothing
media-shaped, so an older node or a failed probe never reads as "no media". The tool description says so.

`offload_transcribe` and the CLI `transcribe` verb (repeatable `--remote`) take `remotes`, as `offload_generate_image` does, and so do the other
single-shot spill lanes that had a `route` and no `remotes`: `offload_vqa`, `offload_ocr`, `offload_assess_image`, `offload_classify`,
`offload_extract`, `offload_forecast` and `offload_compose_video`. The bases narrow the fleet for that call and must each be in
`delegate_remotes`; one outside it is a contract defer naming it. One helper (`rosterprobe.Narrow`) serves every lane, `mediaremote` included; a node that the caller-scope policy (`delegate_remote_scopes`) removed is refused with that policy and the caller's scope rather than as "not in delegate_remotes" (`rosterprobe.NarrowFor`).

### Fixed - the PAIR ingress warning no longer prints on every short-lived command

`local-offload gpu reserve` and the other one-shot commands printed `pairworkloads: PAIR ingress unreachable` every time, because the
warning was once per process and each command is a new process. Those emitters now warn at most once per six hours per state directory
(a marker file under the state root; any marker error means the warning prints). The MCP server, fleet node and delegate runner keep the
once-per-process warning. `doctor` gains a `pair ingress:` row (a 1 s TCP dial, OK or WARN with the fix) and the `offload_status` `pair` block
gains `ingress_reachable`, so the condition stays visible.

Check: built the binary and ran it against a config with PAIR enabled and nothing listening: the first `gpu reserve` printed the warning, the
second did not, `doctor` printed the WARN row and, with a listener up, the OK row; `offload_status` against a stub node showed the `media` block;
`transcribe --remote` with a base outside `delegate_remotes` returned the contract defer. Details: `docs/systems/mcp-server.md` and
`docs/systems/pair-workloads.md`.

### Fixed - a node that must only take its operator's personal work can no longer be given another caller's

- **What happened.** On a box that runs work for a business and the operator's own work side by side, a business
  session's speech-to-text (`offload_transcribe route:"remote"`) and image work was placed on a fleet node that must
  never hold that business's data. Nothing in placement could tell the two callers apart: the only per-node rule
  (`delegate_remote_classes`) is enforced in the agent lane alone, the single-shot lanes (stt, vision, text, forecast,
  compose, media) never consult it, the cascade's `cascade_remote_lanes` and `seat_endpoints` send completions to a
  node outside `delegate_remotes` altogether, and the media ticket path re-reads `delegate_remotes` from the config file,
  so a filter applied at load would have been undone by the next re-read.
- **What changed.** Each process now resolves its caller scope once, when its config loads (`internal/callscope`):
  `LOCAL_OFFLOAD_SCOPE` if set, else the working directory of the Claude Code session it serves (read from the
  session's file under `~/.claude/sessions`, by the parent's pid or the session id), else its own working directory,
  judged against the new `caller_scope_roots` by longest prefix. The new `delegate_remote_scopes` names which scopes a
  machine admits (keyed by host, so one entry covers its fleet port, seat endpoints and cascade lanes), and the load
  removes every machine that does not admit the caller from `delegate_remotes`, `cascade_remote_lanes`,
  `seat_endpoints` and `fleet_queue_holder` at once, on every exit of the load, so no lane and no verb can reach it.
  The media roster re-read applies the same filter (`Config.WithRoster`). A call that names an excluded machine in
  `remotes` or `--remote` is refused with the node's policy and the caller's scope. The rule fails closed: a caller
  whose scope cannot be established (no session file, a directory under no root, a misspelled override) is admitted
  by no machine that lists scopes. A config without the new keys is unchanged.
- **Node side, a backstop.** A node with `fleet_admit_scopes` refuses, with a typed 403 (`scope_not_admitted`)
  before it reads a body, any job whose asker does not declare an admitted scope in the new `X-Offload-Scope`
  header, on every door through `authorizeGated` and on the cascade chat lane, and publishes the list as
  `admit_scopes` in `/fleet/health`. Askers send the header on every fleet request, cascade lanes included, only for a
  known scope.
- **Where it shows.** `doctor` prints `caller scope:` and every excluded node; `offload_status` carries
  `fleet.caller_scope` and `fleet.scope_excluded`; ledger rows carry `caller_scope`.
- **Check.** One test pins the contract (every list filtered for business and unknown callers, the roster re-read
  cannot restore the node, naming it is refused, a missing session file never falls back to the process's directory),
  and a real run on the delegating box: `doctor` from a business session's working directory lists the node as
  excluded, and from the operator's own working directory keeps it. Details: `docs/OPERATOR-GUIDE.md` (the
  `delegate_remote_scopes`, `caller_scope_roots` and `fleet_admit_scopes` rows), `docs/systems/fleet-node.md`
  ("Caller scope").

### Fixed - a hung ComfyUI the harness launched is killed instead of blocking its port for every later job

- **What it does.** A keyed ComfyUI instance the harness itself launched that stops answering but keeps its port is now reaped. `reapOwnWedgedInstance` (`render/comfy-lifecycle.mjs`, proof primitives in `render/comfy-ownership.mjs`) kills the marker-recorded process tree, and nothing else, when: the marker names this key and port; the marker's `ownerPid` is not another live runner; the pid is alive, began no later than 10 s after the marker, and its command line is `main.py --port <port> --output-directory <dir>` (asked of the operating system, no HTTP); every listener of the port is that pid, a process it started, or an unnamed owner (pid 0); it answered none of 3 probes over `COMFY_UNRESPONSIVE_SEC` (default 60 s); and its `offload-comfyui-<key>.log` was not written in that window. It then polls the port free for up to 30 s, clears the marker and says `COMFY-REAPED: killed harness-launched pid <n> on <api> after <s>s unresponsive (<reason>)`, and the launch goes on. A port that stays held ends with `COMFY-PORT-WEDGED` (a `comfy_unusable` failure). It runs before `COMFY-PORT-TAKEN` in a keyed launch, in `stopHarnessInstance` when the failed job's instance does not answer, and at the end of a job that launched its own instance (which now ends the whole process tree and checks the port). The unkeyed default instance is never reaped, and a foreign holder keeps `COMFY-PORT-TAKEN` untouched.
- **Go side.** `internal/comfyinst` stops an unanswering instance on the same operating-system proof (command line, listener, start-time guard), with a process-tree kill on Windows, and reports `COMFY-REAPED`. `internal/gpugen` reads a `COMFY-PORT-WEDGED` line as `comfy_unusable` and carries the last `COMFY-REAPED` line into the failure detail.
- **Why.** A multicard edit hit a CUDA illegal-memory-access; the instance kept its port and answered nothing ("unreachable 241 s"). Both stop paths only killed after `/system_stats` returned a matching argv, which a hung instance cannot do, so every following job failed in under a second with `COMFY-PORT-TAKEN` (4 hangs and 10 instant failures in one day) until the operator killed the pid by hand.
- **Check.** One real run: a child process listening on a free port and never answering HTTP, a launch marker written the way the lifecycle writes it, and the real process and port lookups. `ensureComfy` killed it, the port freed, `report.reaped` named the pid, and a second listener with no marker (and one whose marker named a dead pid) was refused with `COMFY-PORT-TAKEN` and left alive (`node --test --test-name-pattern="mute instance" render/comfy-instance.test.mjs`). The Go lookups were run once against a real listener (the proof held, and a wrong port was refused).
- **Note.** On the Windows 11 build tested, `Get-NetTCPConnection -State Listen` returned nothing for a live listener, so the lookup asks by port and keeps the sockets with no remote end. Details: `docs/systems/media-generation.md`, `render/README.md`, `docs/OPERATOR-GUIDE.md`.
- **Kill-time re-proof.** The kill re-reads the process from the operating system immediately before it and declines unless the start time and the launch marker (pid and start stamp) still match what was judged, so a pid reused during the probe window (a relaunch by another runner, a hand kill) is never killed; the marker is cleared only when it still names the judged process, so a new instance's marker is never deleted; and the Linux listener lookup now parses `ss` pids (its pattern had lost a backslash and read every named listener as unnamed).

### Fixed - a card with no display connector is no longer a display card because the driver says display_attached Yes

- **What it does.** On Linux, a card whose PCI device has a DRM card node (`/sys/bus/pci/devices/<bus id>/drm/cardN`) with zero connector entries under it cannot drive a display, so its `display_attached` Yes is read as No ("attached ignored: no display connectors", logged once per card). `display_active` Enabled stays authoritative; a card WITH connectors keeps `display_attached` as reported, connected or not (the monitor with its screen asleep); a card with no DRM node (nvidia-smi without `nvidia-drm`), an unreadable one, or a bus id that cannot be had keeps the driver's answer; Windows and macOS are untouched. The Go side applies it where the per-device reading is taken (`internal/gpuprobe`, so `DrivesDisplay`, `ScreenCardUUIDs`, the card table and the lease verdict's sampler all inherit it) and the render runner applies the same rule to its own card table (`queryCards` in `render/wan-multicard.mjs`, which `multicard-image.mjs` shares). The PCI bus ids come from a separate `uuid,pci.bus_id` query asked only when a card says Yes and the kernel tree shows an NVIDIA card without connectors, so no other box pays an extra call.
- **Why.** Measured on node-i (headless Linux, driver 615.71 open modules, Intel iGPU): both NVIDIA A2 cards, datacenter boards with no display connector at all, answered `display_active Disabled, display_attached Yes`. Go then saw every card as a display card, so the single-card guard excluded none and admission leased both; the runner refused every multicard image, edit and video render with "card idx 0 (NVIDIA A2) drives a display". `/sys/class/drm` showed `card0` and `card1` (nvidia) with no connector entries and the iGPU's `card2` with DP/HDMI connectors, all disconnected.
- **Check.** The measured two-A2 reading and sysfs layout, fed to `maskPhantomAttached` (Go, run on Linux) and `queryCards` (node), leave neither card a display card. The measured table in `internal/gpuprobe/display.go` has the new row.

### Fixed - a PAIR card refused while PAIR is down is sent again, and a job that finished reads "Ran on", not "Sent to"

- **What it does.**
  - **Resend.** The workload emitter keeps the latest `queued` or `running` frame of each job whose post
    failed. It posts that frame again every 10 s, and at once after any post that lands. It stops when
    the frame is delivered, when the job's next frame supersedes it, or after `OpenMaxAge`. A frame
    PAIR rejects (400/413/422) is not retried.
  - **Delegation start.** A delegation that completed carries a start time even when no poll caught
    its seat working. The start is the completion time minus the node's `wall_ms`, never before the
    card was created, and the creation time when the node reports no wall.
  - **Transcription start.** A successful transcription card carries its creation time as its start,
    because its lane never marks the card working. Held-back calls and failures keep a null start.
- **Why.** On 2026-11-09 PAIR was started while a delegation was already running on a remote node.
  Both in-flight frames had been refused while PAIR was down, and nothing sent them again. The node
  ran at full load for 13 minutes with no card, no line and no activity ring. Separately, PAIR's
  desktop labels a card with a null start "Sent to <node>", so completed transcriptions, and
  delegations short enough to finish between two polls, read as jobs that never ran.
- **Check.** `TestInFlightFrameRefusedWhilePairIsDownIsResent` reproduces the outage. It posts a
  running frame to an ingress that answers 503, then lets the ingress recover. It asserts the frame
  arrives exactly once, unchanged, and that the job still closes normally. The delegate PAIR card
  tests pass with `TestRemoteCardTurnsRunningOnWork` updated: a job that only ever reported loading
  and then answered sends no running frame, but its terminal frame now carries a start. Details:
  `docs/systems/pair-workloads.md`.

### Added - card-only ACE-Step music (`musicgen_placement: multicard`) and a voice worker that takes one card

- **What it does.** A node of two equal cards can now run music with every weight in VRAM. `musicgen_placement: "multicard"` (opt-in, unset by default)
  puts ACE-Step 1.5 XL turbo's DiT whole on the compute card and its two text encoders (`DualCLIPLoaderMultiGPU`, type `ace`) and VAE on the storage
  card, through a new `acestep/xl-turbo-bf16` row of `render/multicard-recipes.json` (route `music`, measured, mirrored in
  `internal/mediacap/multicard.go`). `render/comfy-music.mjs` takes `--placement multicard [--cards a,b]` and makes the same plan, placement check
  and pair launch as the image and edit runners; `render/wf-acestep.mjs` builds the recipe's loaders. The door leases the two non-display cards
  (`musicNeed`), the doctor's `generate_audio:music` line names the placement, and `hostneed` sizes the route through the recipe table. The single
  placement is unchanged.
- **Voice.** With `gpu_card_scoped_leases` on and a green reader audit, the Chatterbox voice worker asks for one card instead of the whole node and is
  pinned to the card it is granted (`CUDA_VISIBLE_DEVICES=<uuid>`, `CUDA_DEVICE_ORDER=PCI_BUS_ID`), so it can run beside a render on the other card.
  With card-scoped leases off it behaves exactly as before.
- **Why.** The XL DiT, encoders and VAE are 18.5 GiB, more than one 16 GB card, so the single placement streamed from host RAM and a 16 GB host refused it.
- **Check.** `local-offload doctor` with `musicgen_placement: multicard` prints the `generate_audio:music` line with `placement=multicard` and the
  `UNETLoaderMultiGPU, DualCLIPLoaderMultiGPU, VAELoaderMultiGPU` classes found in the installed pack; `render/comfy-music.mjs --placement multicard` on
  a host that names no cards is refused before anything starts; the single-placement graph is byte-identical to the old one. A card-only render on two
  16 GB A2 cards measured the row (see the next entries), so it declares 0 GiB of host RAM.
  Documented in `docs/systems/media-generation.md` ("Card-only music").
- Music loudness normalization keeps the render's own sample rate: ffmpeg's loudnorm resamples to 192 kHz internally and kept that rate for the output, so a 48 kHz ACE-Step render came back as a 192 kHz FLAC (four times the size).
- The ACE-Step 1.5 XL card-only row is measured: on two 16 GB A2 cards a 30 s clip took 41 s, peaking at 9,774 MiB on the compute card and 9,364 MiB on the storage card, with 2.23 GiB of ComfyUI anonymous RSS and no weight in host RAM.

### Fixed - a card-only (multicard) ComfyUI instance no longer shares a port with a per-card instance or another card-only key

- **What it does.** A multicard instance with no `--api` / `COMFY_API` used to fall back to `COMFY_PORT_BASE` (8189) plus an index nobody set, which is the port of card 0's per-card instance. Both kinds of instance outlive their job by up to 300 s (ADR 0097), so back-to-back media jobs on a two-card node failed with `COMFY-PROFILE-MISMATCH` whenever the idle instance was another key: an inpaint on card 0, then a card-only krea2 render; or a storage-first krea2 render, then a compute-first qwen-image-2.1 render. The runner now derives the port from the instance's ordered card pair: `COMFY_PORT_BASE + n + block*n*n + first*n + second` (`n` = the node's highest nvidia-smi index plus one; `first` / `second` = the nvidia-smi indexes in the order ComfyUI numbers the cards; `block` = 0 storage-first, 1 compute-first). Each key has one port and no two keys share one, and the range sits above the per-card ports and clear of 8188. A two-card node uses 8192 / 8193 storage-first and 8196 / 8197 compute-first; a three-card node uses 8193 to 8195 and 8197 to 8199 storage-first, 8202 to 8204 and 8206 to 8208 compute-first. `--api` / `COMFY_API` still wins, and the reuse, refusal and restart rules are unchanged. The Go side sets nothing: the roles and the card order that name the key are chosen in the runner. Documented in `docs/systems/media-generation.md`.
- **Check.** One test drives `multicardEnv` for both orders and both role assignments of a two-card table and asserts four distinct ports above the per-card range. The wan, image, edit, render, instance and gpu-lock render tests pass.

### Fixed - a text encoder bigger than one card is no longer staged in host RAM while it loads

- **What it does.** `OffloadCLIPLoaderDisTorch2` (`render/comfyui-ext/nodes/offload_multicard`) builds a plain-float encoder (bf16, fp16 or fp32, no quantization marker) on torch's `meta` device, which allocates nothing, and fills it by assignment from the read-only map (`OFFLOAD_RO_LOAD=1`), so its parameters are the file's pages and no host copy exists. DisTorch2 then places it block by block onto the two cards, as before.
- **Refusals.** It refuses before any card is touched when a tensor got no weight from the file (`OFFLOAD-TE-UNFILLED`), when a weight sits in anonymous host memory (`OFFLOAD-TE-NOMAP`), or when the stock loader took a path the node did not see (`OFFLOAD-TE-UNJUDGED`). After the placement the 64 MiB host-weight check stays.
- **Quantized encoders keep the earlier build.** The LTX-2.5 int8 convrot Gemma goes through ComfyUI's own quantized layers, which this path was not measured with, so it is still built on the CPU and placed at once.
- **Why.** The earlier build allocated the whole encoder on the CPU and copied the file into it. The 16.33 GiB Qwen3-VL-8B encoder of qwen-image-2.1 ran a 16 GB host (node-i, 14.8 GiB of RAM) out of memory there: anon-rss 13.77 GB.
- **Check.** On node-i, a card-only Qwen-Image-Edit-2511 edit loaded the bf16 Qwen2.5-VL-7B encoder (15.45 GiB file, 14.43 GiB loaded) this way:
  - filled with 0.0 MiB anonymous memory and placed in 11.0 s (6.45 GiB on one card, 7.98 GiB on the other, 0.00 in host RAM), then released in 0.8 s;
  - ComfyUI's anonymous memory peaked at 1.23 GiB for the whole job, and host free memory never fell under 11.63 GiB.
- **Check, qwen-image-2.1.** The same node loaded the 16.33 GiB Qwen3-VL-8B (the encoder that ran the host out of memory) for a 2048x2048, 40-step card-only render through the harness lane:
  - filled with 0.0 MiB anonymous memory, placed in 12.1 s (8.36 and 7.97 GiB, 0.00 in host RAM), released in 0.9 s;
  - the call took 1,456 s, ComfyUI's anonymous memory peaked at 1.43 GiB, and host free memory never fell under 11.37 GiB;
  - the turbo family (int8 convrot DiT, same encoder) took 254 s. Both images were checked by eye and by their clipped-pixel share (0.0 % and 1.0 %).

### Added - pooled two-card seats on the `ampere-2x16` tier: the 27B at UD-Q6_K, a pooled 26B-A4B and a pooled 31B

- **What it does.** `llama-swap.linux-cuda-pair.yaml` gains three models that span BOTH cards, for work where quality outranks a free second card: `qwen38-27b-pool` (Qwen3.8-27B UD-Q6_K, MTP draft depth 3, mmproj, ctx 65536), `gemma4-26b-a4b-pool` and `gemma4-31b-pool` (QAT UD-Q4_K_XL plus mmproj, ctx 32768). Each pins both cards explicitly (`CUDA_VISIBLE_DEVICES=<utility>,<heavy>`), splits by layer with `--tensor-split 1,1`, and lives in a matrix set no single-card seat shares: `pooled` (`+residents & (g26 | g31)`) for the two Gemma pools, and `pooled27` for the 27B pool, which carries the memory stack and every resident seat except speech-to-text (a new `__SEATS_RESIDENT_NOSTT__` fragment), because with the embedder, reranker and forecaster resident the 27B pool leaves 1.1 GiB free on the utility card, less than whisper needs. The tier now seeds `agent_model` and `reasoning_model` as `qwen38-27b-pool` and `escalation_model` as `gemma4-31b-pool`, and `agent_ctx_tokens` as 65536 to match the window the bound seat serves; the single-card 27B and the 4B stay rendered as alternatives for when one card is busy.
- **Measured 2026-11-07** on two NVIDIA A2 (llama.cpp b12192, llama-swap v270): the pooled 27B decodes 10.34 tok/s (MTP acceptance 63 %) against 8.4 tok/s for the single-card IQ3_S 27B, prefills 237 tok/s on a 3,672-token prompt, and sits at 12,504 + 13,594 MiB, resident beside the embedder; the pooled 26B-A4B decodes 11.92 tok/s (one card throttled, a lower bound). The pooled 31B was only measured with a throttled card (2.38 tok/s) and awaits a cooled pair. `--split-mode tensor` decoded 10.71 tok/s but prefilled at 138 tok/s, so layer ships. Record: `docs/tiers/reports/ampere-2x16-node-i.md`.
- **Renderer.** `install render` warns by name when any of the six pooled weight or projector files is missing on a `cuda-pair` tier (the Linux install leaves model downloads out-of-band). The 26B drop no longer reads `gemma4-26b-a4b-pool` as a leftover reference to the dropped `gemma4-26b-a4b` (the post-check matched by substring).
- **With the resident stack loaded.** 27B pool 14,230 / 13,620 MiB, 209.7 tok/s prefill, 8.1 tok/s decode; 26B-A4B pool 10,744 + 7,278 MiB, 357 tok/s prefill, 17.0 tok/s decode; 31B pool 12,834 + 9,954 MiB, 2.2 tok/s decode, a thermal artefact of a throttled card, not the seat's speed. Whisper loaded and transcribed beside the 31B pool with no eviction.
- **Not measured.** Image input through the pooled projectors; the 31B on a cooled pair.

## [0.209.1] - 2026-11-08 - the slot-save flag renders only beside one slot, the 35B agent seat carries it, and loupe measures local runs' KV reuse again

### Fixed - `--slot-save-path` renders only after `--parallel 1`, the 35B agent seat gets it, and the audit refuses an entry that states no slot count

- **What it does.** Three changes to the 0.209.0 render:
  - **Templates.** The `__SLOT_SAVE__` token leaves the shared `common` macro of all twelve llama.cpp
    templates. It now sits right after `--parallel 1` in each entry that states one slot. The
    `qwen3.6-35b-a3b-agent` entry on the Windows and Linux CUDA templates (the `ampere-6` RAM-spill
    agent seat) gains it; it had none, because it does not use the macro.
  - **Audit.** The render-time slot audit now also refuses the flag on an entry that states no
    `--parallel` at all, as the agent loop and the `/fleet/kvslot` lane already did at run time.
- **Why.** Through the macro, 0.209.0 rendered the flag on `gemma4-e2b`, which states no slot count and
  so runs the server's default of several. Nothing was saved or restored there: both run-time doors
  refuse such a seat (`not-eligible`). But the render broke its own rule that a slot directory sits
  only beside one slot, and the audit only looked for a stated count above one. Live nodes are
  unaffected: a deploy never rewrites a node's llama-swap.yaml.
- **Check.** This branch's binary rendered every tier for both OSes into a scratch folder, with a
  b11977 build directory:
  - Of the 38 tier and OS combinations, 30 rendered. The other 8 have no template for that OS.
  - 27 of the 30 carry the flag. `maxwell-3` and `rockchip-rk3588` have no one-slot llama.cpp chat or
    agent entry.
  - In every rendered config, after expanding the macros, each entry with the flag states `--parallel 1`.
  - `ampere-6` now flags `qwen3.6-35b-a3b-agent`.
  - The new audit refuses `gemma4-e2b` in the 0.209.0 renders of `ampere-8`/linux and
    `blackwell-2x16`/windows, and passes the new renders.

### Fixed - `loupe` reads the KV reuse of local delegations again

- **What it does.** The `agent_prefill` section of `local-offload loupe` now reads every run row,
  including the inner `agent` row that a delegator-local job writes beside its `agent_delegate` row.
  Dispatch markers and refusal rows stay out. Job counters still read one row per job (register C-62).
- **Why.** The report built its prefill figures from the job rows, and since 0.143.0 those drop the inner
  row whenever its parent is present. The inner row is the only one carrying `prefill_*`, and it now also
  carries `kvslot_*`. So every local delegation read as unmeasured: on the vLLM agent seat, the 0.209.0
  reuse fix was in the ledger and nowhere in the report. The parent row carries no prefill steps, so
  each run is still counted once.
- **Check.** `loupe --since 1 --include-test-traffic --json` on `<node-b>`'s ledger:
  - Released 0.209.0: `measured_rows 0`, `kv_reuse_pct null`, `insufficient_data`.
  - This branch: `measured_rows 25`, `prefill_tokens 6235`, `cache_tokens 1568`, `kv_reuse_pct 20.09`.
  - Over the whole ledger, measured rows go from 2,334 to 3,908, and reuse from 49.5 % to 48.9 %.

## [0.209.0] - 2026-11-08 - a seat's KV context survives the idle unload on llama.cpp, vLLM agent runs report their reuse, and the ampere-2x16 tier

### Fixed - vLLM agent runs report their KV reuse, the CUDA mimo seat takes the tier's host cache, nvfp4 KV is refused beside a cache server

- **What it does.** Three fixes:
  - **Reuse accounting on vLLM.** The agent loop's prefill instrument now reads vLLM's
    `usage.prompt_tokens_details.cached_tokens` when a step carries no llama.cpp `timings`. When the server
    does not report the field, the step stays unmeasured. A new `prefill_source` (`timings`, `usage` or
    `mixed`) travels with the run's wire result and ledger row, and the per-step prefill milliseconds are
    averaged only over steps that carried timings.
  - **CUDA mimo seat.** The literal `mimo-9b-agent` entry on the Windows and Linux CUDA templates now
    carries `--cache-ram __CACHE_RAM__ __SLOT_SAVE__` like every other agent seat and its Vulkan twin.
  - **nvfp4 KV refusal.** A vLLM seat spec that pairs `kv_cache_dtype` nvfp4 with a `cache_server` binding
    fails validation with the reason. A storeless nvfp4 seat stays allowed, and there is no dtype allowlist.
- **Why.** These are the "what we store, how much work we reuse" lessons of ADR 0100.
  - A vLLM seat sends `usage` and no `timings`, so every vLLM step counted as observed with zero cached and
    zero prefilled tokens: a run read `measured` with no reuse, on the seat that carries the pair boxes'
    agent work.
  - The mimo entry ran at llama-server's 8,192 MiB default on every RAM tier, a 1 GiB box included.
  - The LMCache overlay guard keys on an fp8 prefix, so an nvfp4 seat with a store rendered without it. vLLM
    PR #46329 reports 8.8 vs 62 tok/s decode and every-second-request corruption for nvfp4 KV on two
    RTX 5060 Ti.
- **Check.** All on `<node-b>`:
  - A local delegation on the vLLM agent seat wrote a ledger row with `prefill_steps 3, prefill_tokens 6235,
    cache_tokens 1568, prefill_source "usage"` (20 % reuse measured). The previous row from the same seat
    carried `prefill_steps 2` and no token counts.
  - `install render --profile ampere-8 --ram-tier min` renders `--cache-ram 1024` on `mimo-9b-agent` for
    both Windows and Linux.
  - `Spec.Validate` refuses blackwell-2x16 with `kv_cache_dtype` nvfp4, citing the PR, and passes the shipped
    fp8 spec.

### Added - llama.cpp KV slot retention: a seat's context survives the idle unload (ADR 0056 Layer 2 reopened, ADR 0100)

- **What it does.** Five parts:
  - **Render.** On a node whose llama.cpp build is at or above the new floor `"kvslot": 11506` in
    `setup/floors.json`, `install render` gives every one-slot chat and agent seat
    `--slot-save-path <home>/kvslots` and creates that directory. The `--parallel 8` twins no longer carry the
    token, and a new render audit refuses the flag beside a stated slot count above one. An unknown or older
    build renders exactly what it rendered before.
  - **Run start.** The agent loop keys the byte-exact prompt its first call sends: the seat's config pin, the
    seat, the tool specs, and every message, recall and setup replay included. When a slot file for that key
    is on the node, the loop restores it. A key is saved on its second sighting and restored from the third.
  - **Tool waits.** Beside a tool call whose cap is 240 s or more, the loop saves the session under a
    run-scoped key. If the seat unloaded during the tool, it warms the seat and restores. That file is
    deleted when the run ends.
  - **Verdicts.** Every restore is judged on the next completion: `hit` only when the cache served at least
    80 % of what the restore could hold, and a missed start restore deletes its file. The run's
    `kvslot_restore`, `kvslot_admit`, `kvslot_restored_tokens`, `kvslot_restore_ms`, `kvslot_saves`,
    `kvslot_saved_bytes` and `kvslot_toolwait_*` travel on the wire result and the ledger row.
  - **Shared core.** The loop and the bearer-gated `/fleet/kvslot/*` lane share one core, `internal/kvslot`.
    It refuses a seat whose running command does not state one slot, skips a save with under 6 GiB free on
    the slot volume, touches a restored file so the LRU sweep keeps it, and sweeps only `k1-<sha256>.bin`
    files. The node reads the slot directory from the running seat's own command line. `agent_kvslot_retention:
    false` turns the loop's retention off.
- **Why.** Layer 2 was blocked because a restore bought zero prefill on b9934 (upstream #25913). The fix,
  PR #26004, is tag b11506. On b11977 with a hybrid 9B on CUDA, every arm a new process, a restore turned a
  3,279-token prefill into 4 tokens, and a follow-on turn into 26. The idle unload, a media job and a GPU
  lease all drop a seat's context mid-session today; this is the memory wall's "move out and restore
  instead of rebuild by compute" on hardware that has no coherent CPU-GPU link.
- **Check.** On `<node-b>`, a scratch fleet node built from this branch served a Qwen3.5-9B seat with the
  flag. The same contract was delegated three times, with the seat unloaded before the third
  (`/running` empty):
  - Run 1 was `first-sighting` (5,584 tokens prefilled, 1,886 ms).
  - Run 2 was `repeat-saved` (one 241,593,408-byte file).
  - Run 3 was `kvslot_restore: hit` (1,768 tokens restored in 304 ms; 3,845 prefilled, 1,282 ms).
  - The answer was identical in all three.

  The engine re-measure is recorded in the ADR 0056 amendment. The tool-wait save was not driven end to end:
  no tool in the contract ran 240 s. Its save, restore and judge are the same core calls this run exercised.

### Added - the `ampere-2x16` tier: two 16 GB Ampere cards, every model pinned whole to one card, card roles chosen at render time

- **What it does.** `install detect` on Linux now classifies exactly two Ampere cards that are each 14-20 GB (two NVIDIA A2, RTX A4000 class) as `ampere-2x16` instead of `dual-gpu`, which has no Linux template. The tier renders the new `llama-swap.linux-cuda-pair.yaml` (backend `cuda-pair`): the Qwen3.8-27B agent and the vision seat sit on the HEAVY card as alternatives; the memory stack, whisper, the forecaster and the cascade (e4b | e2b | the 4B agent) sit on the UTILITY card; the `both` set runs the cascade beside the 27B. `install render --heavy-card N [--utility-card M]` (a CUDA index or a `GPU-<uuid>`; default heavy 0, utility 1) and the same flags on `install.sh` (also `OFFLOAD_HEAVY_CARD` / `OFFLOAD_UTILITY_CARD`) put the roles on physical cards, so a box whose card 0 runs hot renders heavy 1 without post-processing the yaml. Both values ride the provenance stamp, so `audit-yaml --against-render` replays a flipped layout as `MATCH`; the flags are refused on a tier whose template pins no roles, and on two roles that share a card.
- **Detection.** `NVIDIA A2/A10/A16/A30/A40/A100` and `RTX A<4 digits>` now classify as arch `ampere` (an A2 was `other`), in `arch.go` and mirrored in `detect.ps1`. `Facts` gains `min_vram_gb` (the smallest card), so the pair rule needs EVERY card in the band; the floor is 14 GB because an A2 reports 14.996 GiB. The rule is Linux only (there is no Windows `cuda-pair` template) and no other box's tier changes: a single A2 stays `ampere-16`, a 24 GB or 22.5 GB pair and a mixed 16+8 pair stay `dual-gpu`.
- **Measured 2026-11-07** on two NVIDIA A2 (llama.cpp b12192 sm_86 CUDA 13.4, llama-swap v270): the 27B agent 8.4 tok/s generation, 42.5 tok/s prompt, 13,956 MiB, on the slot-limited 35 W card (a lower bound: the 60 W card was thermally limited by its chassis fan header, a host airflow fault); e4b 4,430 MiB + embeddinggemma 452 MiB concurrently on the other card; whisper 1,624 MB, an 11 s clip exact in 6.7 s cold; timestral 54.5 ms, 934 MiB; every seat unloaded at ttl 300. Capability record: `docs/tiers/reports/ampere-2x16-node-i.md`.
- **Check.** `install render --profile ampere-2x16 --os linux --heavy-card 1` reproduces the nine models, per-model card pins and ttl 300 of the hand-pinned config on that box; the only differences are the order of the two env entries and `whisper-stt` resident in every set rather than a conjunct of two.

## [0.208.0] - 2026-11-07 - the display card takes jobs only while it is idle, and is picked last

### Changed - the display card takes jobs only while it is idle, and is picked last

- **What it does.** The card allocator (`gpu reserve --cards`, the media admission path, the grant-time check) opens the
  display card only while it is idle: its utilization under 15 % and the operator away by the presence probe
  (`operator_presence` unset reads `auto` for the allocator; the llama-swap twin guards keep their old reading). The 60 %
  cap (`gpu_display_cap_pct`) then applies as before. Every non-display card now sorts ahead of the display card, so
  `--cards 2` on the `blackwell-3x16` reference box takes the two 5060 Ti cards. A new verb, `gpu display-check --vram GiB [--json]`, asks the
  same rule for a launcher outside a lease (exit 0 admits, 3 refuses), and the vLLM seat stub `seat-cmd.ps1` asks it for a seat
  whose row declares `DisplayVramGiB` and starts nothing on a refusal. The display card's `display cap:` status line ends with
  the gate's reading (`idle_gate`, `idle_why` in JSON). A whole-node media call whose worker drives no ComfyUI (sd.cpp, the
  Chatterbox voice worker) used to compute on `cuda:0`, the display card under CUDA's fastest-first order; its children now see
  only the non-display cards unless the display card would take an undeclared job now.
- **Why.** The operator's rule of 2026-11-07, with the monitors back on the 5070 Ti: "send 2 card jobs to the 5060s first and 3
  card jobs follow the rule of only using up to 60% of the 5070ti card WHEN IDLE so i can always keep it interactive." It
  supersedes the 2026-10-11 "60 % at all times, no presence term" rule and the order that put an empty display card first.
- **Check.** On `<node-b>` (`blackwell-3x16`) with the operator at the desk: `gpu display-check --vram 8.5` exited 3 ("card 1 is 20 % busy"),
  `gpu cards` printed `idle gate: CLOSED to jobs`, and `gpu reserve --cards 2 --vram 1` held the two 5060 Ti cards. ADR 0039
  and ADR 0075 amendments 2026-11-07, `docs/systems/gpu-lease.md`.

## [0.207.2] - 2026-11-04 - blackwell-16 measured on an RTX 5080 desktop: the 26B partial spill, a BOM-free manifest, the hybrid GPU count

### Fixed - `installed.json` is written without a BOM, and the Go readers tolerate one

- **What it does.** Both manifest writes in `setup/install.ps1` (the per-component record and the final
  version manifest) go through a BOM-less UTF-8 writer, the way the config write beside them already
  did. `ReadInstalledInfo` (the reader behind `local-offload report` and the fleet node's health)
  strips a leading BOM before decoding, so a manifest written by an earlier installer under Windows
  PowerShell 5.1 still reads. The installer's own two reads of the manifest (the component record it
  carries forward, the previous manifest on a re-run) decode UTF-8 explicitly: Windows PowerShell 5.1
  reads a BOM-less file as the ANSI code page, so a `data_home` with a non-ASCII character would have
  round-tripped as mojibake on every re-run.
- **Why.** `Set-Content -Encoding UTF8` writes a BOM under Windows PowerShell 5.1 and none under
  PowerShell 7. The reference boxes install under PowerShell 7; the first box installed under 5.1 (an
  RTX 5080 desktop, 2026-11-04) got a manifest the Go side rejected with
  `invalid character 'U+FEFF' looking for beginning of value`, so `local-offload report` printed
  `hardware tier: UNKNOWN` on a box the installer had just classified `blackwell-16`, and the fleet
  node's health carried no profile.
- **Check.** On that box, the same manifest with the BOM removed: `report` prints
  `hardware tier: blackwell-16`.

### Fixed - the selftest's dual-GPU gate counts offload GPUs by the detect.ps1 rule

- **What it does.** `setup/selftest.ps1` derives the `gpu_count` of its dual-GPU gate the way
  `setup/detect.ps1` does since 0.207.1: NVIDIA and AMD adapters, minus an AMD iGPU beside a discrete
  card; the iGPU counts only when it is the box's only GPU.
- **Why.** The selftest counted every NVIDIA/AMD/Radeon adapter, so a Ryzen desktop's
  `AMD Radeon(TM) Graphics` next to an RTX 5080 reported `gpu_count=2` in the receipt (2026-11-04).
  The verdict `not-applicable-on-this-host` was right only because the profile is not dual-resident;
  the count was wrong.
- **Check.** The rule, run live on the three-card reference workstation (three discrete Blackwell
  cards, Intel iGPU): `count=3`.

### Changed - `blackwell-16` serves the 26B with `--n-cpu-moe 14`; the Blackwell CUDA-13 "cuBLAS fallback" warning is retired

- **What it does.** The tier's 26B placement is `n_cpu_moe` with N=14 (`n_cpu_moe_max` 14), so
  both 26B entries render `--n-cpu-moe 14 -ngl 999`: the top 14 expert layers in host RAM,
  everything else on the card. `detect.ps1` no longer warns that a CUDA-13 build serves Blackwell
  through a slow cuBLAS fallback, and the installer's build report says what was measured instead.
  Because the RAM gate drops an `n_cpu_moe` 26B on a box under 28 GB of RAM, the tier's agent seat
  now binds by RAM band: `config_seed_ram_low_up` names `gemma-4-26b-agent` on 28 GB and up (every
  box that keeps the 26B), and the base seed leaves `agent_model` blank, so a smaller box runs the
  agent lane on the workhorse instead of a seat its roster no longer serves. `tierseed.Resolve` applies
  the same rule to a declared vLLM seat's llama.cpp fallback: a fallback that names the 26B agent seat
  is not bound on a RAM band whose gate drops the 26B, so the seed layers decide the lane there.
- **Why.** Measured 2026-11-05 on an RTX 5080 16 GB that is also the desktop's display card
  (`docs/tiers/reports/blackwell-16-node-h.md`). Full GPU needs about 14.4 GB on the card and
  spills whenever the desktop holds more than about 1.5 GB: 17 tok/s, against 139 tok/s once at a
  near-empty card. N=14 keeps the seat at 9.1 GB on the card, 62.5 tok/s, and fits under the
  heaviest desktop seen there (5.4 GB); N=8 (81 tok/s) and N=4 (121 tok/s) fit only lighter
  desktops. The same run's llama-bench on the win-cuda-13.4 prebuilt b12110: E4B pp512 17694 tok/s,
  tg128 212; E2B 34454 / 345. No fallback, so the 2026-07-15 finding on an earlier build is retired.
- **Check.** On that box, both entries patched by hand to the rendered form and llama-swap
  restarted while idle: one chat completion on `gemma4-26b-a4b` at the owner's desktop ran at
  pp 472 / tg 58.2 tok/s with 10678 of 16303 MiB used, cold load included in 8.5 s.

## [0.207.1] - 2026-11-04 - Windows installer fixes from the first fresh hybrid-desktop install

### Fixed - an AMD iGPU beside a discrete NVIDIA card no longer makes the box `dual-gpu`

- **What it does.** `setup/detect.ps1` counts offload targets, not adapters: an AMD iGPU (APU graphics,
  `Test-AmdIgpuName`) next to a discrete card is left out of `gpu_count` and of the per-adapter arch
  list, and counts as the one GPU only when it is alone (an APU box). Intel iGPUs never counted and
  still do not. The rule is `Get-OffloadGpuNames`, self-tested with the hybrid shapes (RTX 5080 +
  Ryzen iGPU, laptop 3070 + 780M, 780M alone, 2x and 3x Blackwell with an Intel iGPU, NVIDIA + a
  discrete RX 7900).
- **Why.** Every AM5 Ryzen desktop exposes `AMD Radeon(TM) Graphics` beside its NVIDIA card. On an
  RTX 5080 + Ryzen 9 9950X3D box the detector reported `gpu_count: 2` and the profile `dual-gpu`, the
  heterogeneous sm_70 + sm_120 tier the CUDA installer refuses, instead of `blackwell-16`. The Go
  twin (`hwdetect`) takes nvidia-smi's row count and was right; the PowerShell path counted every
  AMD/Radeon adapter.
- **Check.** `powershell -File setup\detect.ps1` on that box, after the fix: `profile: blackwell-16`,
  `gpu_count: 1`, `gpu_archs: ["blackwell"]`; `setup\detect.ps1 -SelfTest` passes the new asserts.

### Fixed - `install.ps1` no longer dies when `go build` prints "go: downloading" on a fresh box

- **What it does.** Both Go builds in the Windows installer (the temporary renderer build in
  `Resolve-HarnessExe` and Step 7's `local-offload.exe` build) run with `$ErrorActionPreference`
  set to `Continue` for the native call and judge the build by its exit code; stderr lines go to the
  transcript.
- **Why.** On a box whose Go module cache is cold, which is every fresh install, `go build` writes
  `go: downloading <module>` to stderr. Under the installer's `$ErrorActionPreference = 'Stop'` a
  stderr line merged by `2>&1` is a terminating `NativeCommandError` in Windows PowerShell 5.1, so the
  install aborted at Step 6 with a healthy build still running. Every box that had installed before
  had a warm cache, which is why the installer's own runs never saw it. Found on the first fresh
  Windows install (an RTX 5080 desktop, 2026-11-04); the renderer call a few lines below already
  carried the same guard.
- **Check.** Re-running `setup\install.ps1` on that box after the fix went through Step 6 and Step 7
  and on to the final `{"installed":true,...}` line.

### Fixed - the run-graph deps step skips a ComfyUI folder that has no venv instead of killing the install

- **What it does.** Step 8b of `setup/install.ps1` (run-graph satisfier tooling, documented as best-effort)
  now runs only when BOTH the ComfyUI directory and its venv python (`COMFY_PY`, default
  `<comfy_dir>/.venv/Scripts/python.exe`) exist. A directory without the python prints a `SKIP` that
  names the missing file and the `COMFY_PY` override.
- **Why.** The step gated on the directory alone. A box with a bare or half-made `C:/ComfyUI` folder
  and no venv reached `Ensure-RunGraphDeps`, which called the missing `python.exe`; under
  `$ErrorActionPreference = 'Stop'` that `CommandNotFoundException` ended the install one step before the
  version manifest and the final verdict were written, so `installed.json` carried components but no
  `profile`. Found on the first fresh Windows install (an RTX 5080 desktop, 2026-11-04).
- **Check.** Re-running the installer on that box printed the `SKIP` line and went on to the manifest
  and the `{"installed":true,...}` verdict.

## [0.207.0] - 2026-10-29 - the two remaining file splits, six option-struct refactors and six fixes from the desloppify pass

### Fixed - the video, music, inpaint and run-graph runners now report a dead ComfyUI to the ledger like the image runner

- **What changed.** `comfy-video.mjs`, `comfy-music.mjs`, `comfy-inpaint.mjs` and `comfy-run-graph.mjs` print `IGPU_CLASS=comfy_unusable` after their `... FAILED:` line when the failure is a server-unusable error (the dead-server watchdog, the CUDA health probe, a `POST /prompt` that never answers). Exit codes and output JSON are unchanged. The rest of issue #72 was already in place: all four poll through the shared `pollOutputs` in `comfy-submit.mjs`, `POST /prompt` and `GET /view` carry `AbortSignal.timeout` (`SUBMIT_TIMEOUT_MS`, `VIEW_TIMEOUT_MS`), and the Go side files the class as `comfy_unusable` (the name `comfy_dead` was not used; a test pins that it is ignored).
- **Why.** Only the image runner printed the class line, so a dead ComfyUI under the other lanes was filed as `other` in the ledger and analytics could not key on it.
- **Check.** `node --test render/*.test.mjs`, `node --check` on the four scripts, and `go test ./internal/gpugen/ ./internal/pipeline/`. Details in `docs/systems/media-generation.md`.

### Fixed - `local-offload --help`, `-h` and `help` print the usage on stdout and exit 0

- **What changed.** A requested help (first argument `--help`, `-h` or `help`) now writes the usage to stdout and exits 0. A missing or unknown subcommand is unchanged: the usage goes to stderr and the exit is 2.
- **Why.** Asking for help is not a usage error; exiting 2 made `local-offload --help` look like a failure to scripts and to anyone piping the text to a pager.
- **Check.** Built the binary: `--help` and `help` exit 0, no arguments and `nosuchcmd` exit 2.

### Fixed - a clone without access to the private ComfyUI-MultiGPU mirror installs the public upstream

- **What changed.** `makeEnsurePack` (`render/manifest-satisfy.mjs`) now clones the repository a manifest's `node_packs` entry names and, when that clone fails, clones the next `render/node-packs.json` row of the same name into the same `custom_nodes/<pack>` directory (for ComfyUI-MultiGPU: the private mirror `dmmdea/ComfyUI-MultiGPU-mirror`, then the archived public upstream `pollockjj/ComfyUI-MultiGPU`). It logs one line naming the repository that failed and the one used, and the pack's `.installed.json` records the repository it was installed from. The node's clone runs with git's credential prompt off (`GIT_TERMINAL_PROMPT=0`, `GCM_INTERACTIVE=never`), so an unreadable private repository fails at once instead of waiting on a prompt. Only allowlisted rows are tried, and a pack already on disk is not touched, so the fleet (mirror first, already installed) behaves as before. The `MISSING_NODE` hint (`render/comfy-nodes.mjs`, `internal/mediacap/routeneeds.go`) and `docs/systems/media-generation.md` ("ComfyUI-MultiGPU archival") say the mirror is private and the upstream is the public fallback.
- **Why.** A public clone of this repository was sent to a repository it cannot read, and the installer had no second try.
- **Check.** `node --test render/*.test.mjs` passes; `makeEnsurePack` run against a first repository that cannot be cloned and the real upstream second installs from the second and logs the fallback line.

### Fixed - two ADR files get short names so a clone checks out on Windows without core.longpaths

- **What changed.** ADR 0076 and ADR 0082 were renamed from 143 and 145 characters to `0076-a-calls-width-is-sized-from-its-deal.md` and `0082-a-media-call-overflows-to-the-fleet.md`; the titles inside are unchanged, every link to them (ADRs, glossary, operator guide, fleet-node page, the decisions index and one archived changelog link) follows, and the README's Windows note now says the longest tracked path is about 130 characters.
- **Why.** The two long names pushed a clone under an ordinary path past the 260-character Windows limit, so the checkout failed with `Filename too long` unless `core.longpaths` was set.
- **Check.** `git ls-files | awk '{ print length($0) }' | sort -rn | head -1` prints 130; a grep for the old names returns nothing; the ADR, docs and deletion checks pass.

### Fixed - a single-model cascade is now visible in doctor and on the ledger

- **What changed.** `doctor` prints an `escalation:` line that reads `UNAVAILABLE` when `escalation_model` is empty or equals `model` (the confidence gate is inert), `BROKEN` when the alias is not in the live roster, and `OK` otherwise. The pipeline's confhead gate, when skipped for that reason, sets `feat.escalation_unavailable = 1` on the call's ledger row. The profile seeds already blank `escalation_model` for every tier that drops the 26B and serves no other escalation model, so `setup/templates/profiles.json` is unchanged.
- **Why.** With no distinct escalation model the cascade could only "escalate" to the same weights, and nothing on the box or in the ledger said so (issue #8).
- **Check.** `doctor` run against a config whose `escalation_model` equals its `model` prints the `UNAVAILABLE` line. Closes #8.

### Fixed - the validator's no-schema path now requires a JSON object (issue #5)

- **What changed.** `validator.Validate` with a nil or empty schema unmarshals into `map[string]any` and rejects `null`
  with a "not a JSON object" error, so `123`, `"str"`, `[1,2,3]` and `null` no longer pass; a plain object still does.
- **Why.** The doc comment said it confirmed a JSON object but it unmarshalled into `any`, so any valid JSON passed (#5).
  Every caller in `internal/pipeline` turns a validation error into a retry or defer verdict, never a crash.
- **Check.** `go test ./internal/validator/ ./internal/pipeline/`; the test that pinned the lax behaviour now asserts
  scalars, arrays and null are rejected and an object passes.

### Removed - the ledger summary's deprecated `est_dollar_saved` alias (issue #7)

- **What changed.** `Summary.EstDollarSaved` and its `est_dollar_saved` JSON key are gone; `est_value_kept_local` carries
  the same number and is unchanged.
- **Why.** The alias was marked "remove in v0.7" and kept the misleading money-saved name alive (#7).
- **Check.** `go test ./internal/ledger/`; the alias assertions in the ledger tests are deleted.

### Fixed - returned errors keep their cause for errors.Is/As, and four malformed answers are no longer read as empty

- **What changed.** (a) 84 `fmt.Errorf("...: %v", err)` sites under `internal/` that return or store the error now use `%w`, so a caller's `errors.Is` / `errors.As` reaches the cause (the message text is unchanged). Sites whose operand can be nil, is not an error, or is only logged keep `%v`. (b) A response that did not parse was read as empty in four places and the caller went on as if it were real: the GitHub `create_repo` and `upload_file` replies (internal/agent/githubtool.go) now say the answer was unreadable instead of printing an empty repo or URL; `extract_image` (internal/pipeline/pipeline.go) defers on an unreadable OCR result and `video_watch` (internal/pipeline/pipeline_videowatch.go) marks the window deferred instead of keeping an empty note. Each is reported the way that function already reports a failure; no new exit path.
- **Why.** `%v` flattens the error to text, so wrapped sentinels (`ErrIO`, `ErrUpstreamVanished`, `ErrDeviceUnresolved`, ...) and OS errors could not be matched by callers; a discarded `json.Unmarshal` error hid a malformed answer behind a zero value.
- **Check.** `go build ./...`, `go vet` and `go test` on every changed package, plus `go test . -run 'Changelog|Fragment|Version|Pins|Deletion'`.

### Changed - internal/imagegen entry points take one request struct instead of 10-12 positional arguments

- **What changed.** `Generate`, `GenerateSdcpp`, `Edit`, `Inpaint`, `GenerateBatch` and `Upscale` now take `(ctx, GenerateRequest | SdcppRequest | EditRequest | InpaintRequest | BatchRequest | UpscaleRequest)`, with fields named after the old parameters (`Node`, `Script`, `ComfyDir`, `Out`, `Prompt`, `Params`, `Model`, `Timeout`, `Sampling`, `ExtraEnv`, `Image`, `Mask`, `JobsPath`, `ResultsPath`). Every caller in `internal/pipeline` and the existing imagegen tests were converted. The subprocess command lines and environments are unchanged.
- **Why.** Ten positional arguments, several of them adjacent strings (`out, image, mask, prompt`), made a swapped argument compile silently. Named fields make each call site say what it passes.
- **Check.** `go build ./...`, then `go vet` and `go test` on `internal/imagegen`, `internal/pipeline` and the root package pass; the existing tests that capture the spawned command line and environment pass with only the call syntax changed.

### Changed - `llamaclient` Generate, GenerateVision and GenerateVisionInterleaved take a request struct instead of eight to ten positional parameters

- **What changed.** `Client.Generate(ctx, GenRequest{Model, System, User, Grammar, MaxTokens, Temperature, TopLogprobs}, opts...)`,
  `Client.GenerateVision(ctx, VisionRequest{... ImageDataURIs ...}, opts...)` and
  `Client.GenerateVisionInterleaved(ctx, InterleavedRequest{... FrameLabels, ImageDataURIs, TrailingUser ...}, opts...)`
  replace the long positional lists, and every caller (`internal/pipeline`, `internal/backendchain`, the root affinity seam
  test and the `internal/llamaclient` tests) is converted. The `GenOption` functional options are unchanged.
- **Why.** Seven adjacent string, int and float arguments in a row (`"", "", "u", "", 64, 0, 0`) are easy to transpose and
  unreadable at the call site; named fields make a swap a compile-visible edit.
- **Check.** A pure refactor: the request bodies are built from the same values by the same code, and the existing
  `internal/llamaclient` tests, which assert the bodies on httptest servers, pass unchanged apart from the call syntax.

### Changed - one run-parameters struct under `delegate.RunWith`, and one `maintainSeat` with an options struct

- **What changed.** `internal/delegate`: `runWith` took seven positional parameters that `RunWith` and `RunBatched` forwarded
  one by one; it now takes one `runParams` value, and the exported `Run`, `RunWith` and `RunBatched` signatures are unchanged.
  `gpu_drain.go`: `maintainSeat`, `maintainSeatCtx`, `maintainSeatScoped` and `maintainSeatReport` were four pass-through
  wrappers that each added one argument; they are now one `maintainSeat(ctx, cfg, maintainOpts)`, and its two production
  callers (`gpu reserve` and the detached holder's maintain step) and the existing tests that called the old names pass the
  options struct. `docs/systems/gpu-lease.md` names the one function.
- **Why.** Two desloppify findings: argument ladders where every rung only forwards, so a new argument had to be threaded
  through each one. No behaviour changes: same drain, restamp and unload order, same ledger rows.
- **Check.** `go build ./...`, `go vet` and `go test` on `./internal/delegate/` and the root package's drain and lease tests.

### Changed - internal/delegate/run.go split into topical files of the same package

- **What changed.** `internal/delegate/run.go` (8302 lines) is now 14 files of package `delegate` by pure declaration moves: `run.go` keeps the tunables, the `Run`/`RunBatched`/`RunWith` entry points, `attempt`/`runLocal` and the delegation log; the rest moved to `run_types.go`, `run_runner.go`, `run_placements.go`, `run_capacity.go`, `run_wait.go`, `run_replace.go`, `run_retry.go`, `run_localseat.go`, `run_deal.go`, `run_remote.go`, `run_dispatch.go`, `run_accept.go` and `run_probe.go`. No declaration was renamed, reordered inside a body or edited.
- **Why.** An 8302-line file hid the delegation runner's parts (placement, capacity wait, retry, dealing, dispatch, acceptance, probing) behind one name. The `bare_http_client_allowlist`, the ledger writer list and the delegator-grades-through-`gradeAcceptance` source scan are keyed on `run.go`, so the declarations they read stayed there.
- **Check.** The census tool (hashes every declaration's source with comments stripped) ran on `internal/delegate` before and after: `diff` of the two outputs is empty and both list 682 declarations. `go build ./...`, `go vet ./internal/delegate`, gofmt, and the delegate, fleetnode, ledger and root changelog/lint tests named for the moved code pass.

### Changed - `internal/mcpserver/mcpserver.go` is split into topical files of the same package

- **What changed.** The 5273-line `mcpserver.go` is now nine files by pure declaration moves: `mcpserver.go` keeps the server, construction, registration and result helpers; `mcpserver_status.go`, `mcpserver_text.go`, `mcpserver_media.go`, `mcpserver_agentrun.go`, `mcpserver_ask.go`, `mcpserver_review.go`, `mcpserver_delegate.go` and `mcpserver_research.go` hold the tool families. No declaration was renamed, edited or reordered inside a body; behaviour is identical.
- **Why.** One file of 5273 lines hid the tool families from each other and made every change a merge hazard; the package now reads as a set of named parts, and `docs/systems/mcp-server.md` names them.
- **Check.** Ran the declaration census (`census.go`, which hashes every declaration with comments stripped) on the package before and after: 319 declarations each and an empty diff. `go build ./...`, `go vet ./internal/mcpserver` and gofmt are clean.

### Changed - internal/pipeline/pipeline.go (5999 lines) is split into topical files of the same package

- **What changed.** The declarations of `internal/pipeline/pipeline.go` moved, unedited, into `pipeline_vision.go`, `pipeline_audio.go`, `pipeline_image.go`, `pipeline_imagebatch.go`, `pipeline_rungraph.go`, `pipeline_video.go`, `pipeline_gpu.go`, `pipeline_media.go`, `pipeline_attempt.go`, `pipeline_chain.go` and `pipeline_confidence.go`. `pipeline.go` keeps the `Pipeline` type, `New`, `Run` and the ledger writers (`entryFrom`, `callRowFrom`, `record*`, `RecordAccel`, `recordExtractImageCall`), 1077 lines.
- **Why.** A 6000-line file hid the cascade's parts from anyone reading the package; each file now reads as one thing (a media door family, the attempt ladder, the model chain, the confidence gate). The ledger writers stay in `pipeline.go` because `internal/ledger`'s writer-file list names that file.
- **Check.** No behaviour change: `census.go` hashes every declaration of the package with comments stripped, and `diff census-before.txt census-after.txt` is empty (873 declarations on both sides). `go build ./...`, `go vet ./internal/pipeline` and `gofmt -l` are clean.

### Changed - the root package's `main.go` is split into topical files of the same package

- **What changed.** `main.go` (5359 lines) keeps the entry point (`main`, `usage`, `hoistGlobalConfig`, the dispatch) plus the functions that source-scanning tests read by file name (`runTask`, `runFleetServe`, `startVRAMSampler`, `runMCP`, `runDelegate`, `runResearch`, `doctorRunChecked`). Its other declarations moved unchanged into `cli_support.go` (config loading, argument splitting, result printing), `task_cmd.go` (text, vision, speech, nim and forecast verbs), `generate_image_cmd.go`, `generate_video_cmd.go`, `generate_audio_cmd.go`, `delegate_cmd.go`, `fleet_serve_cmd.go`, `doctor_cmd.go`, `report_cmd.go` (ledger, models, eval, stats), `learn_cmd.go` (the self-learning offline verbs) and `confhead_cmd.go`. The file paths named in `docs/systems/` follow. No behaviour changes.
- **Why.** A 5359-line file hid the package's structure and made every verb edit a merge-conflict magnet.
- **Check.** A declaration census (every top-level declaration's source hash, comments stripped, sorted) taken before and after is byte-identical (`diff` prints nothing; 1002 declarations); `go build ./...` and `go vet .` are clean.

### Changed - `agent.SystemPrompt` takes one `PromptCaps` struct instead of seven positional bools

- **What changed.** `SystemPrompt(allowWrite, allowOverwrite, allowFetch, allowShell, runGranted, allowSearch, allowGitHub bool)`
is now `SystemPrompt(caps PromptCaps)`, with one named field per former bool. The one production caller (`builder.go`) and the
existing prompt tests name their fields; the prompt text is unchanged.
- **Why.** A call site with seven bare bools could not be read, and two adjacent bools swapped silently.
- **Check.** `go build ./...`, `go vet` and `go test` on `internal/agent` and `cmd/local-agent` pass with no test edited beyond the call syntax.

### Changed - warnMissingGatedModels takes one gatedModelSet instead of nine positional bools

- **What changed.** `warnMissingGatedModels` and `warnMissingGatedModelsTo` in `install_render.go` now take a `gatedModelSet` struct with nine named bool fields in place of nine positional bools; the one production caller and the three test helpers in `install_gatedmodels_test.go` are converted. The warning text and the per-model warning order are unchanged.
- **Why.** Nine adjacent bools of the same type could be swapped at a call site without the compiler noticing, and the gate of one model would silently become the gate of another.
- **Check.** `go build ./...`, `go vet .` and `go test . -run 'Gated|Render|Install|Changelog|Fragment'` pass with no change to any expected warning.

## [0.206.0] - 2026-10-29 - the repository reads as a public project, and three fixes from the desloppify pass

### Changed - the repository reads as a public project: a renderable changelog, a stranger-proof README, no evaluation images in the tree, and the maintainer's private vocabulary glossed or removed

- **What changed.** `CHANGELOG.md` was 2.9 MB, past the size at which GitHub shows "we can't show files that are this
  big" instead of the file (checked live on 2026-10-29); it now holds `[Unreleased]` and the releases from 0.190.0, and
  every older entry moved verbatim (three lines neutralised for the leak scan) into `docs/changelog/CHANGELOG-<newest>-to-<oldest>.md` (eight files, each under
  the render limit, indexed by `docs/changelog/README.md`). `changelog.Combined` appends the archive after the live file and its fragments, so every doc-quote check
  (root, `internal/rig`, `internal/mcpserver`) reads the same history it read before the split, and the no-pins lint treats it as history. `runs/g2-images/` (220 generated evaluation
  PNGs, 363 MB, swept into the tree by an unrelated 2026-08-11 commit and referenced by nothing) is untracked and
  `/runs/` is ignored; the files stay in history until the maintainer decides on a rewrite. The README gained the
  Quickstart prerequisite (a serving llama.cpp), the `local-offload` binary-name note, a Windows long-path note (a clone into a long
  path fails its checkout on two 145-character ADR names), a Linux pointer and an honest
  macOS line, says `go install ...@latest` is not a supported path (a local `replace` and tags that lag the source),
  labels the OpenWebUI script as the legacy WSL convenience it is, adds the `agent_rig`, `agent_delegate` and
  `offload_research` rows, trims the longest tool cells to a summary plus a link, links every ADR it names, and
  drops the maintainer's task labels and calibration provenance. `SECURITY.md` names the three opt-in surfaces that
  can send content off the box instead of claiming nothing does. `CODE_OF_CONDUCT.md` (Contributor Covenant 2.1),
  issue forms and a pull-request template that cannot be read as a deletion declaration were added. The maintainer's
  private vocabulary (nightshift, register ids, a private decision tool, private evidence paths, a personal GitHub
  account in `setup/install.ps1`) is glossed in `docs/glossary.md`, reworded in the comments and tier notes that
  used it, or replaced with the environment-driven lookup the Go updater already uses; `docs/specs/` and
  `docs/superpowers/` carry a README saying they are published working notes. The FFmpeg trac extracts under
  `skill/ffmpeg/reference/` carry an attribution file and a NOTICE entry; `.printing-press.json`'s double-encoded
  dash is fixed; a `.gitleaksignore` names the two synthetic JWT fixtures.
- **Why.** The repository is the canonical public home of the harness and is being shared; a stranger's first read
  and first run were the test, and each item above is something that read or run reached.
- **Check.** `go build ./... && go vet ./...` clean; the root-package lints that read the changelog, the version
  sources, the example config, the tree's identifiers and the pins pass; GitHub's blob view of `CHANGELOG.md`
  renders after the merge (the pre-change view showed the size refusal).

### Fixed - the ledger's `tok_per_s` falls back to the observed rate as 0.131.1 said, a fleet door fails closed on an empty token, and one positional splitter replaces four

- **`tok_per_s` on agent rows.** 0.131.1 said the column prefers the calibrated seat rate and falls back to the run's
  observed decode rate when no calibrated sample exists; the fallback sat inside the `SeatTokS > 0` branch, where it could
  never fire, so rows with no calibrated sample stayed empty. The two cases are now an `if` / `else if`.
- **`bearerOK` with no configured token.** `Authorization: Bearer ` (nothing after the scheme) hashes equal to an empty
  token, so a door that called `bearerOK` directly on a node with no `fleet_auth_token` would have accepted it; every such
  door ran an admissibility check first, so no real request reached it. The primitive now returns false on an empty token
  and no longer depends on caller ordering. The tokenless-loopback doors short-circuit before it and are unchanged.
- **One splitter.** `splitArgs`, `splitTwoArgs`, `splitThreeArgs` and `splitFourArgs` were four copies of one loop that
  differed only in slot count; they are now wrappers over `splitPositionals(args, valueFlags, n)`, which the existing
  splitter tests cover. Two unused Python imports and one unused variable in the render self-test are gone.
- **Check.** `go build ./... && go vet` clean; `go test -run 'split|Split|Positional|Overflow' .`, `go test
  ./internal/fleetnode/` and the pipeline package pass; the three Python files byte-compile. Found by a desloppify scan
  and its blind review (strict score 22 before the review, 75.6 after; the remaining findings are API-shape refactors
  listed in the pull request).

## [0.205.1] - 2026-10-29 - comfy-packs matches a pack origin that ends in .git

### Fixed - comfy-packs matches a pack origin that ends in .git or /

- **What it does.** `update --component comfy-packs` compares an installed pack's git origin with its `render/node-packs.json` row after one trailing `/` and one trailing `.git` are dropped from each side; nothing else is normalised (case, scheme and host must match exactly), an empty origin never matches, and `ls-remote` and `fetch` still use the origin as the checkout reports it.
- **Why.** A node whose packs were cloned with a `.git` suffix had every pack skipped as `ORIGIN_NOT_ALLOWED`, so the verb covered none of them there.
- **Check.** The patched `render/` in `--dry-run --json` on that node matched ComfyUI-GGUF and ComfyUI-VideoHelperSuite (`current`, before `ORIGIN_NOT_ALLOWED`). Details: `docs/systems/update.md`.

## [0.205.0] - 2026-10-29 - No version pins left in the harness: ComfyUI packs update to latest, models verified against the publisher, HyperFrames browser auto, the 6 GB tier fits its seats

### Changed - the last "pinned" wording and version ranges are gone, and a guard keeps them out

- **What changed.** The HyperFrames install, the browse sidecar, sd.cpp and llama.cpp were still described as pinned in
  Go comments, docs and two client-visible strings, though ADR 0099 made every one of them "the newest complete build,
  floored". The `offload_browse` tool description and its tools-profile sentence now say "a sidecar" instead of "a
  pinned sidecar", and the compose binding label in route and doctor output reads `hyperframes_dir (project-local CLI)`
  instead of `hyperframes_dir (pinned CLI)`. `integrations/opencode/package.json` takes `latest` for its two ranges, the
  reproduction recipe in the hardware-scope spec downloads the newest llama.cpp release, and the chatterbox setup text in
  `render/README.md` installs torch without a version. The llama-swap README no longer names the surface version the
  CLI was verified against; it points at the vendored schema snapshot that carries it.
- **The guard.** `no_version_pins_test.go` now also reads every tracked `package.json` (a dependency must be `latest`,
  `*`, empty or a non-registry spec; an exact version, a `~` or `^` range and an x-range fail) and scans tracked live
  text (`*.md`, `*.mjs`, `*.js`, non-test `*.go`, `*.ps1`, `*.sh`, `*.py`) for an install command that names a version:
  `pip install` / `uv pip install` / `uv add` with `==`, `npm install` and `npx` with `@<digit>`, `git clone --branch v<digit>`
  and `gh release download b<digits>`. History paths are skipped. A hit names `file:line` and says "ADR 0099: floors
  never pins".
- **Check.** `go test -run NoVersionPins .` fails on the old `package.json` ranges and the old recipe and passes on the
  tree.

### Added - `update --component comfy-packs` moves installed ComfyUI node packs to the newest head, behind an import gate, with rollback

- **What it does.** The update verb gains a component that moves each installed, allowlisted ComfyUI node pack to the head of
  its repository's default branch (the allowlisted publishers release and tag nothing, so the head is the one channel they
  share). It resolves `git ls-remote` for the pack's origin, fetches that exact commit and checks `FETCH_HEAD`, takes
  `pip freeze --all` as a snapshot, fast-forwards the pack, runs one unified resolve over all installed packs under the
  host-torch constraints, and gates the result on `pip check`, the host constraints staying put, and
  `python main.py --quick-test-for-ci` exiting 0 with no `(IMPORT FAILED)` line for a moved pack. A pass writes the
  schema-2 record (`previous` = the commit held before) and the dependency marker. A failure resets the pack to its previous
  commit, restores the pip snapshot with `--no-deps`, requires the freeze and `pip check` to equal the baseline, appends the
  commit to `rejected[]` and exits 1. `--rollback comfy-packs` moves each pack back to its record's `previous` the same way,
  gate included. The work is `render/comfy-packs-update.mjs`; `update_cmd.go` starts it with the node's `node_path`,
  `comfy_dir` and render directory and relays its `--json` line and exit code.
- **What it leaves alone.** A tree with modified tracked files, or whose HEAD is not an ancestor of the remote head (local
  commits), is reported `kept` and never reset. A ComfyUI answering on its port makes the run `refused`. A remote that cannot
  be read, a fetch error, a gate that timed out or found the card busy, and a resolve that lost the network are inconclusive:
  everything is put back, nothing is marked rejected, exit 0. A render request still never moves an installed pack.
- **How to run it.** Under the GPU lease wrapper, because the gate initializes torch:
  `local-offload gpu reserve --wait <window> --drain --unload-seat --for <window> --reason "node packs" -- local-offload update --component comfy-packs --json`.
  `--dry-run` and `--resolve` list each pack, the head its repository names and what would happen, and change nothing.
- **Docs.** `docs/systems/update.md` ("Node packs"), ADR 0099 section 6 (one amendment line) and the node-pack row of the
  frontier-updates spec.
- **Rollback state on disk.** Before the first move the run writes `custom_nodes/.packs-update-journal.json` (the `pip freeze --all` and `pip check` baselines and each pack's from/to); the next start undoes a killed run from it first, SIGINT, SIGTERM and SIGBREAK run the same undo, and a pass or a finished undo deletes it. Every reset is `git reset --keep` after a fresh `git status`: a pack edited meanwhile stays where it is, is reported `kept` as `DIRTY_AT_UNDO` and the run exits 2. A quick test that exits non-zero without naming a moved pack in an `(IMPORT FAILED)` line is inconclusive (nothing rejected, exit 0, `QUICK_TEST_NO_PACK_NAMED`).

### Fixed - the 6 GB tier's support tier no longer starves its two heavy seats, and two tiers stop seeding an image model the installer never installs

- **The defect.** On the 6 GB reference box (RTX 3050) the support tier held embeddinggemma (300M, 464 MiB),
  bge-reranker-v2-m3 (350 MiB) and embeddinggemma2 (1,216 MiB with its projector). With all three resident, both heavy
  seats failed to load: `gemma4-e4b-vision` and `qwen3.5-4b-agent` died with a cudaMalloc out of memory. Nothing used the
  300M: the memory authority and the wiki embed with embeddinggemma2, and the harness kNN pre-filter is off by default
  (`knn_prefilter_enabled` false); the 300M was only loaded by the memory-stack warm-back.
- **The fix.** A new tier flag `omit_embeddinggemma` (inverted polarity, absent = false, requires
  `include_embeddinggemma2`) makes the render drop the 300M entry, its `emb` matrix var, its evict row and its place in
  the residents set, and hand its `text-embedding` / `local-embed` aliases to embeddinggemma2 (`servingtmpl.Params.OmitEmbed300M`,
  hashed into the render stamp only when set). ampere-6 sets it and seeds `memory_stack` as
  `[embeddinggemma2, bge-reranker-v2-m3]`, so `EmbedModel()` falls to embeddinggemma2, the model a kNN index is built with
  when an operator turns the pre-filter on. Every other tier renders as before: ampere-8 and blackwell-3x16 keep the 300M
  because their recorded co-residency budgets count it and nothing there measured it removed.
- **Measured.** With the 300M gone, 4,283 MiB stayed free beside the support tier and `gemma4-e4b-vision` loads and
  answers (3,986 MiB). `qwen3.5-4b-agent` at ctx 65536 with q8_0 K and V still does not load (compute buffer 380 MiB at
  the default ubatch, 318 MiB at ubatch 256). Beside the support tier on a 29,914-token prompt, ctx 49152 loads with 216
  MiB free, ctx 57344 leaves 40 MiB, and ctx 65536 with a q4_0 V cache leaves 120 MiB but changes the cache the bake-off
  measured. 49152 with q8_0 K and V is the ceiling; the tier's own `ctx_size` (32768) is inside it and is unchanged. The
  template and the tier notes carry the figures.
- **Image seed.** ampere-6 and maxwell-3 seeded `sdcpp_model` as the SDXL-Turbo Q4_0 file, which the installer excludes on
  license grounds (non-commercial) and therefore never installs. Neither tier gets the Z-Image set the installer does fetch
  (only amd-rdna3 tiers, or `OFFLOAD_WITH_MEDIA=1`), and that set does not fit 3 GB and was not measured on the 6 GB card, so
  the seed now names no image model (`sdcpp_model`, `sdcpp_model_kind` and the SDXL-specific family, steps and cfg are
  gone); the sd.cpp binary binding and ampere-6's flux3-klein family stay, and an operator binds a model they are licensed
  to run.
- **Docs.** The tier pages (regenerated), the setup installer page and the field docs in `setup/templates/profiles.json`
  say the same.
- **Check.** `install render --profile ampere-6` on linux and windows renders no `embeddinggemma` entry, the residents
  set reads `rer & eg2` (linux) and `eg2` (windows), and the linux entry for embeddinggemma2 carries the handed-over aliases.

### Fixed - HyperFrames always runs against the browser its installed release wants, not the Chrome version the config named

- **The defect.** `hyperframes_browser_path` held the absolute path of one chrome-headless-shell version
  (`.../win64-152.../chrome-headless-shell.exe`) and the runner exported it as `HYPERFRAMES_BROWSER_PATH`. `local-offload
  update` moved HyperFrames to the newest npm release and carried the old browser cache over, but never ran
  `browser ensure`, so a new release kept rendering against the old Chrome. The installers wrote the resolved versioned
  path, which is the pin.
- **`auto`.** `--browser auto` (config `hyperframes_browser_path: "auto"`, now what `install.ps1` and `install.sh`
  write) makes `render/compose-hyperframes.mjs` ask the installed release for its managed browser at render time:
  `browser path` under the harness-owned HOME, and when that file is not on disk `browser ensure` then `browser path`
  again. The render result carries `browser_path` and `chrome_version`. An explicit path works as before.
  `config.BrowserAuto` and `Config.HyperframesBrowserAuto()` name the value; `doctor`/`offload_status` report
  `browser=auto (<newest downloaded browser, or "none downloaded yet; the first composition fetches it">)`, and
  `install hyperframes` notes only an explicit path that differs from the release's own browser, suggesting `auto`.
- **`update`.** The staged HyperFrames generation now runs the install check (`npm rebuild esbuild`, the runner's
  `browser` and `version` ops) before it can go live, so the browser its release wants is fetched while the live
  generation still serves; a failure rejects the stage and leaves the live generation untouched. Browser versions the
  new release no longer resolves are then removed from the staged generation's own cache (the previous generation keeps
  its copy for rollback). With `compose_script` unset the browser is not refreshed and `update` logs that.
  `hfinstall.Verify` is the shared check; `Install` uses it unchanged.
- **Docs.** The operator guide, the media-generation system page and the setup agent guide say the same.
- **Check.** `render --browser auto` on a real install rendered a title card with the release's browser (chrome
  152.0.7977.30); the `browser` op returned the same path.

### Fixed - a manifest model is checked against what its publisher publishes, and a download never leaves a partial file

- **The gap.** A run-graph manifest's `models[].sha256` was supplied by the caller. It pinned one build and authenticated
  nothing against the publisher, a present file with no hash was trusted as it lay, and a download was streamed straight onto
  its final path with no size check, so an interrupted download left a truncated file that every later run trusted.
- **The publisher's digest.** `render/manifest-satisfy.mjs` reads it at run time (`publisherDigest`): for a Hugging Face
  `resolve` URL the `X-Linked-ETag` and `X-Linked-Size` of an unfollowed HEAD, else the tree API's `lfs.oid` and size; for a
  GitHub release asset the release API's `digest` and size. A Hugging Face file outside LFS carries a size only; any other
  host publishes nothing the node reads. What cannot be checked against a publisher digest is listed in `unverified_models`.
- **Downloads.** A model downloads to `<file>.part`, is checked for size and sha256, and is renamed onto the destination
  only then. A mismatch deletes the `.part`, retries once, and then defers `MODEL_SHA_MISMATCH` naming both digests. A
  download that ends short of the server's stated length fails instead of being kept. A missing model whose digest could not be
  read (publisher unreachable, no caller assertion) defers `MODEL_DOWNLOAD_FAILED` (retryable) rather than fetching a file
  nothing can check.
- **Files already on disk.** `<file>.sha-ok` is now JSON `{oid, size, mtime}`. A file whose size and modification time are the
  recorded ones and whose oid is the publisher's is kept without being read; a changed size or time, or a publisher that moved
  to a newer build, hashes it once and replaces it when it differs. The replacement lands where the file was found (an extra
  model root stays on its own drive), and the previous file is kept as `<file>.prev`, one generation, never deleted. A record in the older format (a bare hash) reads as none,
  so each such file is hashed once more. With the publisher unreachable a file with a fitting record is kept and the result
  carries a warning; one with no record is listed unverified and never deleted.
- **The caller's `sha256`** is an optional assertion: when it differs from a published digest the entry defers naming both,
  and it never overrides the publisher. `manifestHash` now keys a model on `path` and `source_url` only, so the first request
  after the upgrade provisions (and so verifies) every manifest once.
- **Docs.** The comments in `render/node-packs.mjs` and `internal/mediacap/manifestmodels.go`, the README, the operator guide,
  `docs/systems/mcp-server.md` and `docs/flows/run-graph-manifest-satisfaction.md` say the same.

### Fixed - node packs carry no pin text, the run-graph cache notices a moved pack, and the install record says where a pack came from

- **The gap.** The 0.204.0 entry says no document describes a pin as policy any more, but `README.md` and the
  `offload_run_graph` tool description and `manifest_path` schema (shown to every MCP client) still read "custom node
  packs @ pinned commits via cm-cli". Nothing is pinned and cm-cli is not used: a pack is cloned from an allowlisted
  repository at the head of its default branch, and the satisfier drives git and uv directly. Those texts, the allowlist
  identifiers (`PINNED_NODE_PACKS`, `loadPinnedPacks`, `NodePackPin` and the like, now `ALLOWED_NODE_PACKS`,
  `loadAllowedPacks`, `AllowedNodePack`), the "pin-set" and "host-pin drift" wording, and the dead `cmCli` argument now say
  what the code does. The `VENV_INCOHERENT` detail for a moved host package now begins "host constraint drift"; callers
  branch on `code`.
- **The cache ignored a moved pack.** The run-graph cache skipped provisioning whenever the `.offload-owned.json` manifest
  hash matched, and since 0.204.0 that hash holds no commit, so a pack an operator moved, replaced or deleted was never
  resolved again while the marker matched, against `docs/flows/run-graph-manifest-satisfaction.md`. The marker now also
  holds the sorted `name@commit` key of the packs on disk, read with one `git rev-parse HEAD` per named pack; the cache
  applies only when the hash and the key both match. The first request after the upgrade provisions once.
- **The install record.** `custom_nodes/<name>.installed.json` is now schema 2: `{schema, repo, commit, installed_at,
  checked_at, previous, rejected}`, where `repo` is the origin the checkout reports, `previous` is the commit and time
  the pack held before, and `rejected` lists commits an install failed on. It is a record of what is installed, not an
  instruction. When the resolve, `pip check` or the host-constraint check fails in the same satisfy that cloned a pack,
  that directory is removed again (a pack that was already there is never touched) and its commit is added to
  `rejected`; a later request that finds the repository's newest commit there defers `NODE_PACK_REJECTED` instead of
  cloning and failing again, and a newer commit is tried afresh. The pack leg now beats the lease progress file around
  checkout, resolve and `pip check`.
- **Installer.** `install.ps1` no longer clones ComfyUI-Manager or installs GitPython for run-graph, which uses neither; a
  Manager clone failure used to abort the installer. `uv` stays required and `comfy-cli` stays optional.
- **Docs.** The setup, operator, fleet-node, glossary, manifest-flow and media-generation pages say the same; the
  MultiGPU archival note says the mirror's default branch carries the Windows/WDDM P2P fix.
- **Tests.** The pack-checkout tests in `manifest-satisfy.test.mjs` wrote their record into the real ComfyUI directory of
  the machine running them; they now use a temporary directory.
- **Fewer false rejections.** A fresh pack whose install failed on the network, a timeout, a busy card or a subprocess that would not start is removed again but its commit is not added to `rejected` (the defer is retryable); `pip check` is read before the clone and a fresh pack is rejected only when it gains lines, and a `pip check` failure whose lines all predate the satisfy no longer defers the run: it goes on and the result carries `warnings` naming them (a conflict between two packs' own requirements, such as albumentations 2.0.8 against albumentationsx, used to defer every graph on the box); a `rejected` entry carries a short sha256 of the venv's `pip freeze` and is ignored once that has changed.

### Fixed - `go test ./internal/pipeline/` no longer sits out the fake seats' simulated hangs

- **The gap.** The package ran close to Go's default 10-minute package timeout (CI runs `go test ./...` with no
  `-timeout`; a contended Windows run was killed at 10 minutes). Production timers were already compressed per test, but the
  fake servers that model "the seat accepts the request and never answers" slept a fixed 3 to 10 seconds after the
  pipeline under test had already given up, and `httptest.Server.Close` waits for every handler, so each such test paid the
  whole simulated hang.
- **What changed.** Test code only. The scripted llama fake gains `loopCtx` and `upstreamModelsCtx`, which are handed the
  request's context, and the fixed sleeps that only simulate a hang (cold-load, silent-seat, busy-hold, ceiling, cancel,
  admission and breaker tests) now wait with `holdUntilHungUp`, which returns the moment the client disconnects. The fake's
  `repackDelay`, `chatFallbackDelay` and `propsDelay` hold the same way. Sleeps that model a real duration an assertion
  depends on are unchanged, and no production timer or timeout moved.
- **The 429 case.** `TestRunAgentTaskRepackWireFailuresAreInfrastructure` took 90 s in its rate-limiter case, because a 429
  retries on the 90 s default contention budget. The test now sets `SeatContentionWaitSec` to 1; the class it asserts does not
  depend on how long the retries ran. The default is unchanged.
- **Also.** The fake's grammar lane answers 500 when a test never scripted `repack`, instead of panicking inside the
  handler (seen in `TestRescueRepackRefusesAHollowObjectFromTheNode`).
- **Docs.** No `docs/` page describes the pipeline test fakes, so none changed.

### Fixed - `gpu reserve` for a ComfyUI run-graph declares what the graph loads, and a graph with no weight files declares the ComfyUI process floor, not the largest family's size

- **The gap.** `gpu reserve --class media -- node render/comfy-run-graph.mjs --graph g --manifest m` was not recognised as a
  render helper (the helper table left `comfy-run-graph.mjs` out, with a comment that it takes the graph positionally; it
  parses `--graph`, `--manifest` and `--template` as flags). The call fell to the media class default, the largest ComfyUI
  family the box binds, 32.9 GiB for a node that binds Wan 2.2, and a small graph was refused on a box whose commit charge was
  high unless the operator passed `--ram`. The sizing itself also gave up on a graph that names no weight file
  (`ForGraph`, `ForManifestModels`), so the run-graph lane's own admission fell to the same default.
- **What changed.** `comfy-run-graph.mjs` is recognised (route `run-graph`): `--graph FILE` is sized by the weight files its loaders
  name, and `--template NAME --manifest FILE` by the manifest's model files. A graph, or a manifest with an empty `models` list,
  that names no weight file is the measured ComfyUI process floor: 3 GiB touched and 4 GiB of commit (a small VHS GIF graph
  measured 2.63 GiB private and 3.64 GiB of system commit, rounded up), source `measured`. A graph with a loader node that names no
  file, a graph with no node, a weight under another extension and a graph whose weights are not on disk yet keep the class default.
- **Commit is stated.** The floor's 4 GiB is a stated commit (`Need.CommitGiB`, `Need.CommitStated`): the grant admits it against
  the OS commit limit like a `--ram-commit`, not against physical RAM less the headroom as an unstated commit is. `gpu reserve`
  (`resolveReserveHostLoad`), the pipeline's media admission, the whole-node acquire and the run-graph lane probe all carry it; an
  operator's `--ram` or `--ram-commit` still wins. The class-default hint now names `comfy-run-graph.mjs` and no longer says a graph
  that names no weight file takes the class default. Described in `docs/systems/gpu-lease.md` (what a lease declares).

### Fixed - `update` run inside `gpu reserve` no longer waits out the lease queue behind its own parent

- **The gap.** `local-offload gpu reserve --wait 30m --drain --for 20m -- local-offload update --component llama` hung.
  The llama smoke gate takes its own lease (`gpu reserve --drain --unload-seat -- update --gate-child`), and that inner
  reserve queued behind the outer lease its own parent held, for the whole `update.gate.lease_wait`. The update then
  ended inconclusive with nothing changed. The house rule that every GPU job goes through `gpu reserve` sent every agent
  into it.
- **What it does.** The gate checks whether this process already runs under a live lease (`GPU_LEASE_EPOCH` equals the
  epoch of a live lease in `GPU_LEASE_DIR`). When that lease drained the seat and cleared it (`--drain --unload-seat`),
  the gate runs its measurement under it and logs "running under the caller's GPU lease (epoch N)". When it did not, the
  gate answers inconclusive at once, saying to run `update` without the wrapper or to wrap it with
  `--drain --unload-seat`. Outside a lease nothing changes. No other component's gate takes a lease.

## [0.204.3] - 2026-10-28 - sd.cpp video and animate lanes run on every build from master-1000, and a short fast clip decodes with the full VAE

### Changed - the last version-pin wording is gone from the CLI help, the OpenSpec rules, a Proposed ADR and the notices

- **The gap.** After ADR 0099 some text still described pins the harness no longer has. `install forecast` help said
  "the pinned timestral package" (it installs the head of the default branch and checks the weights against the
  publisher's digest). The OpenSpec project rules told a change that third-party software enters with a "pinned version
  and sha256", the opposite of `docs/systems/security.md`. Proposed ADR 0089 (Strata) asked its spike for a pinned
  release tag. Two `servingtmpl` comments, the doctor's model-bindings legend and an `install_render.go` comment said
  "pinned build" or "pinned download" for the installed build and the recorded download size.
- **What it says now.** The newest release, checked against the publisher's digest at install time, never a pinned
  version; the installed build; the size the installer recorded. The vendored HyperFrames kit and the ContextBench port
  name the commit they were taken from as their source commit (provenance, not a pin; the kit test still checks the
  same hashes).
- **Engine build instructions.** `setup/SETUP-AGENT.md` told an agent to build audio.cpp "from the v0.9.1 tag (the
  measured release)" and named sd.cpp master-945 and audio.cpp v0.9.1 as "the measured releases"; it now says to take
  the newest release of each, keeps the measured ones as a record, and asks to check the ACE-Step prefill patch against
  the tag being built (`patch -p1 --dry-run`). `docs/systems/media-generation.md` says the same.
- **Also.** A llama-swap swap on a node that stops its scheduled task first no longer logs "no running process found"
  after ending the task: it says no process was left after ending the task.

### Fixed - the sd.cpp video and animate lanes run on every build from master-1000 on

- **The gap.** From master-1000, stable-diffusion.cpp prints, right after each module's compute buffer on the device, a
  small one on the CPU for the same module (`taehv compute buffer size: 35.50 MB(VRAM) on Vulkan0`, then
  `taehv compute buffer size: 0.76 MB(RAM) on CPU`). The CPU-placement guard failed every video and animate run on such a
  build with `CPU_PLACEMENT`, although no op runs on the CPU: with `GGML_SCHED_DEBUG=2` the measured master-1024 FastWan
  run had 10 graph splits, all on Vulkan0, and the parameters on Vulkan0. A node therefore kept older builds for its video
  lanes beside a newer one for its image lanes.
- **What it does.** A CPU compute buffer is read as that host-side companion only when the same module already printed a
  compute buffer on the device in the run and the CPU one is no larger; a module whose only compute buffer is on the CPU,
  whose CPU line comes first, or whose CPU buffer is the larger still fails `CPU_PLACEMENT`. The real master-1024 log is a
  new healthy fixture (`render/testdata/sdcpp1024-video-healthy.log`). The video and animate runners pass
  `--flash-attn off,diffusion=on` instead of `--diffusion-fa`, which master-1000 deprecated, and the sd.cpp floor in
  `setup/floors.json` rises from 968 to 1000, the first build with that flag.

### Fixed - a short `fast` clip no longer decodes through the tiny autoencoder

- **The gap.** On `<node-f>` (FastWan 832x480, 3 steps, seed 42, 2026-10-28), a 9-frame clip (3 latent frames) decoded
  through `taew2_2` into blocks of false colour over the subject, on master-945 and master-1024 alike. The full VAE
  decoded the same latents clean (141.8 s against 1.6 s), and 49 frames decoded clean through the tiny one (8.1 s).
- **What it does.** The video and animate runners pass `--taesd` only from 17 frames (`TAE_MIN_FRAMES` in
  `render/igpu-engine.mjs`, the shortest clip measured clean, SSIM 0.95 against the full VAE). A shorter `fast` clip
  decodes with the full VAE, and the runner says so on stderr. The runner comments that still said "pin bump" or
  "pinned CLI" now say an engine update and the installed CLI.

## [0.204.2] - 2026-10-28 - update takes over what each node runs, as it is laid out

### Fixed - `update` adopts the nodes as they are: sd.cpp's `sd-cli`, a build family per component, repoint of unnumbered and source-tree directories, the root from any installer layout

- **The gaps.** A read-only pass over every node, with the verb's own dry runs, found five things that stopped the
  verb from taking over what the nodes run:
  - sd.cpp's program was looked up as `sd`. Every release above the floor ships `sd-cli` and `sd-server`, so the
    offline self-check would reject the newest build, and a rejected id is never retried.
  - The build family came from the node's backend for every component. A maxwell-3 node serves llama.cpp on CUDA and
    sd.cpp on Vulkan (the only family measured to render on its card), and its sd.cpp would have been replaced by a
    CUDA build with no code for the card.
  - `--repoint` matched only build-numbered directory names, so a llama.cpp kept as `/opt/llama-vulkan` could not be
    repointed. It also kept the `bin` segment of a source tree (`llamacpp-b<N>/bin/llama-server`), which pointed at
    a path the flat publisher archive does not have.
  - Repoint's `LD_LIBRARY_PATH` pass replaced a whole repointed list, dropping `:${LD_LIBRARY_PATH:-}`.
  - The install root was found beside the binary only when it sat in `<home>/bin`. The Windows installer puts it in
    `<home>/harness`, so a node set up by the installer needed `--home` on every call.
- **What it does.**
  - sd.cpp's program is `sd-cli`.
  - The family is chosen per component: `update.variant.<component>`, else the `ggml-cuda` / `ggml-vulkan` library
    beside the live build, else the node's backend. The verb says which one it used.
  - `--repoint` takes `--from <dir>`, which matches whole path components only, and drops a `bin` segment when the
    live build is flat.
  - A line the directory pass rewrote keeps the rest of its `LD_LIBRARY_PATH` list.
  - The root is `--home`, `$OFFLOAD_HOME`, `update.home` in `config.json`, then the nearest folder holding
    `installed.json` among the binary's folder and the three above it, then `~/offload-stack`. The verb prints which
    of these it used.
- **Check.** This branch's binary, on the nodes themselves:
  - A Windows maxwell-3 node, binary placed in `<home>/harness`, no `--home`, no update config: `install root ...
    (installed.json above this binary)`. `sdcpp: build family vulkan (the live build carries the ggml Vulkan
    backend)` resolved `sd-master-<sha7>-bin-win-vulkan-x64.zip`. `llama: build family cuda12`. whisper (a house
    build outside the verb) read `not-installed`.
  - On two Linux nodes, `--repoint` on copies of their yamls:
    - `--from /opt/llama-vulkan` rewrote all 8 seat lines and kept `:${LD_LIBRARY_PATH:-}` on the macro.
    - A source-tree yaml rewrote 16 lines to `<live>/llama-server` with the `bin` segment dropped.
  - The publisher's newest sd.cpp Windows build prints `stable-diffusion.cpp version unknown, commit <sha7>` from
    `sd-cli.exe --version` and exits 0.

  Docs: `docs/systems/update.md` (Usage, Algorithm step 2, the config table, Repoint).

### Fixed - `update` updates what a node runs: it finds a hand-laid live path from its record and never installs on `all`

- **The gap.** The verb found a component only through `--live`, `update.paths` in `config.json` or `<home>/<component>`.
  A node whose llama-swap lives outside `<home>` (a plain `C:/llama-swap` folder) was updated once with `--live`, and
  the next bare run failed with `llama-swap: <home>/llama-swap/llama-swap.exe is not there`, although `installed.json`
  already held the live file as the current generation. And `--component all` (the default) installed every component
  the node did not have: a dry run on a node with no stable-diffusion.cpp planned `sdcpp ... install`.
- **What it does.** `installed.json` records each component's `live` path whenever the verb finds the live build there,
  and the live path is now `--live`, then `update.paths`, then the recorded `live`, then `<home>/<component>`. A record
  written before `live` existed still finds a single-file component through its current generation's path when that
  is a file. On `all`, a component with no record and nothing at its live path is reported `not-installed` (exit 0,
  nothing written); naming it with `--component` is the one way to install it. `--rollback` resolves the live path the
  same way.
- **Check.** This branch's binary, dry run on a Windows node with `update.paths` removed from a copy of its config:
  llama-swap was found from its record (`v268  none`) where the released binary stopped with `is not there`; `sdcpp`
  read `none  -  -  not-installed` with the hint line; `--component sdcpp --dry-run` still planned `install`. Docs:
  `docs/systems/update.md` (Usage, Layout).

## [0.204.1] - 2026-10-28 - Vision calls are visible: gpu status, offload_status and node health name a single-shot vision call

### Fixed - a vision call outside a lease is visible: `gpu status`, `offload_status` and node health name it

- **The gap.** A single-shot vision call (`vqa`, `ocr`, `assess_image`, a `video_describe` window) holds no lease and is no
  job of a node's store, so nothing recorded it. A script that ran one `local-offload vqa` per image kept a node's vision
  seat busy for hours, one call every few seconds, while `gpu status` read `free`, the node's health read `jobs_running: 0`
  and every delegator's `offload_status` showed the node `in_flight: 0, verdict: cold`. Finding the caller took a walk of
  the process table.
- **What it does.** `runVisionGen`, where every vision door converges (CLI, MCP, `/fleet/vision`), registers the call in
  the activity registry while it is on its seat (`gpuactivity.KindVision`: the seat, the door and the parent pid, the
  question or the file name). It registers in admission while a cold seat loads and is running from the request on, like
  every run (register C-60). A cache hit and a lease defer never reach the seat and are not registered. `gpu status` and
  `offload_status.gpu_lease` then read `working` and list the call. Node health gains `vision_calls_running`: the vision
  calls other processes on the box have on a seat (the node's own `/fleet/vision` jobs are already in `jobs_running`). The
  delegator's `offload_status` adds it to the node row's `in_flight` and publishes it beside it.
- **What it leaves alone.** A vision record carries no `devices`, so the run-cap line of a seat pinned to one card does not
  count it and an agent contract never waits behind it; a card-scoped drain still sees it through the seat's placement
  (`LeaseScope.TouchesRun`). No placement rule reads `vision_calls_running`, and the CLI's default `--route local` is
  unchanged.
- **Check.** One CLI `vqa` with the built binary on a real vision seat, beside a loopback `fleet-serve` of the same build
  reading the same registry, polled every 0.5 s: `vision_calls_running` 0 → 1 → 0 and `gpu status` `free` → `working`
  (seat, pid, `origin: cli:vqa, parent pid N`, the question) → `free`. Docs: `docs/systems/fleet-node.md`,
  `docs/systems/gpu-lease.md`.

## [0.204.0] - 2026-10-28 - Frontier updates: the harness pins no version, and `local-offload update` moves every engine to its publisher's newest build behind a measured gate with rollback

### Changed - the harness never pins a version: installers resolve the newest complete build from the publisher, floors live in one file, and a lint keeps it that way

- **What it does.** No release tag, commit, byte count or digest literal for a dependency lives in the repository any
  more. `setup/install.ps1` and `setup/install.sh` resolve each component (llama.cpp, llama-swap, whisper.cpp,
  stable-diffusion.cpp, the models) from its publisher at run time, take the newest complete build, and verify the
  publisher's own digest: the GitHub release `assets[].digest` (and `gh attestation verify` where a project publishes
  attestations), the Hugging Face `lfs.oid` and size, the npm `dist.integrity`. A mismatch deletes the partial file and
  retries (three attempts); a verified file is swapped in once, outside the retry loop, the old one kept as `.prev`. A fresh install lands on the newest build, a re-run over a newer
  build changes nothing, and a newer hand-placed build is kept, never downgraded.
- **Floors, not pins.** The minimum build a seat needs (llama.cpp b11452 for `gemma-embedding2`, stable-diffusion.cpp
  master-968 for FLUX 3) lives in exactly one file, `setup/floors.json`. A floor only rises; a ceiling or an exact
  version is unrepresentable there; a candidate under a floor is never selected. The placement pin of ADR 0078 (a model
  held to a card) is unrelated and stays.
- **Generations with rollback.** Per component a node keeps the current and the previous generation. The live path
  (`<home>/llama`, `<home>/sdcpp`, ...) becomes a junction or symlink to a write-once `<component>-versions/<id>`
  directory, so no rendered config, task or probe changes; a candidate is staged, verified and switched atomically, and
  a failed gate or first load points the live path back at the previous generation. An engine whose live directory
  a running process holds is staged, reported and recorded as `staged`, never swapped out from under it. `installed.json`
  (schema 2) records per component the version, the publisher's digest, the size, the source and the install time, `dest`
  for a model file and `staged` for a generation waiting for a restart, each written the moment its component is live;
  the update verb (its own change) adds `current`, `previous`, `rejected[]`, the ETag and the check time.
- **The lint.** `no_version_pins_test.go` fails when an installer, a render script, a dependency manifest or an
  accelerator recipe carries a release tag, a build number, a 40- or 64-hex digest or an exact dependency version, naming
  file and line; `setup/floors.json` is the one place a build number may appear. The repository `AGENTS.md` and
  `CLAUDE.md` carry the rule in one sentence each.
- **Docs.** ADR 0099 (`docs/architecture/decisions/0099-frontier-updates-floors-never-pins.md`) records the rule, the
  publisher-integrity source, the generations layout, the update verb and the lint, and reverses the 2026-08-27 "blessed
  tag, never the newest nightly" policy: a measured gate with automatic rollback replaces curation, and the `release`
  channel stays selectable per node. ADR 0081's second-build doctrine is superseded (its status reads Superseded by 0099;
  the body is kept as history). The setup runbook (Hard rule 2 and the integrity-mismatch rows), the system docs, the root
  docs, the glossary (Floor, Version pin, Placement pin, Generation), the maxwell-3 design and plan, the older specs and
  plans, the profile notes and the regenerated `docs/tiers/` pages no longer state pinning as policy; dated measurements
  ("measured on b11490 on 2026-10-28") stay as records. The frozen 2026-08-26 roadmap gains one line marking it a
  historical snapshot.
- **Check.** `go generate ./...` regenerated `docs/tiers/*.md` from `setup/templates/profiles.json`; `go run
  ./cmd/changelog check` and the tier-docs, operator-identity and changelog-tree tests pass; a search of the docs, the
  runbook, the profile notes and the root docs for the old pin wording returns nothing.

### Added - the `maxwell-3` tier: a 3 GB NVIDIA card (GTX 970M-class, sm_52) gets its own band, with the E4B workhorse omitted and the E2B resident

- **What it does.** `hwdetect` and `detect.ps1` classify an NVIDIA card with less than 4 GB of VRAM (and no
  Blackwell or Volta label) as `maxwell-3` instead of letting it fall through to `ampere-6`, whose E4B workhorse
  needs 3,100 MiB at 16K and cannot load on a 3,072 MiB card. The arch label `maxwell` (GTX 900 desktop and
  mobile, 750/750 Ti/745, the 8x0M and 9x0M(X) mobile parts, Quadro M, the original TITAN X) keeps the card out
  of the "unrecognized NVIDIA" warning; the band keys on VRAM, so a 4 GB card stays `ampere-6` and an unknown
  VRAM (0) keeps the old fall-through. The tier renders the cuda template with the E2B resident, 32768 ctx, f16
  KV, flash-attn on, no 26B, no spill seat, no embeddinggemma2, one fleet worker and the research agent profile;
  the 12.4 prebuilt serves the card through its embedded sm_50 PTX (a one-time JIT the install caches).
- **`omit_e4b`.** A new profile field in the other polarity of the `include_*` family: `true` removes the
  `offload-e4b` entry, its matrix var and its set membership (new `__E4B_LEAD__` / `__E4B_AND__` tokens in every
  template, rendering their old literals by default) and drops `model-e4b` from the Windows download set.
  Absent or false renders every existing tier byte for byte as before (the render goldens did not move). The
  renderer and `Resolve-ProfileParams` refuse the flag without `resident_tier` `gemma4-e2b`, and together with
  the CPU seat family, which mirrors the workhorse. `selftest.ps1` benches the first served tier when
  `offload-e4b` is not served. The spec stamp carries the field (`omit_e4b`, omitted when false).
- **Media seats, measured on the box.** The tier declares a vision seat (`gemma4-e2b-vision`: the resident E2B
  weights plus the ggml-org Q8_0 projector at an 8192 window, reasoning off, an image capped at 768 tokens;
  2,578 MiB loaded, 2,819 peak on a receipt and 2,896 on a 4K screenshot under the cap, a screenshot and a
  receipt read correctly; a 512 cap misreads receipt lines, which is why 768 is the bound) and an STT seat (`whisper-stt`: large-v3-turbo q8_0 with the silero
  v5.1.2 VAD and flash attention OFF per the house Spanish-audio rule; 1,263 / 1,323 MiB, a 759 KB Spanish clip
  in 3.2 s warmed, the same transcript as q5_0 and as flash attention on). Both are swappable, because either
  one beside the chat seat overflows a 3 GB card. The image lane binds the sd.cpp Vulkan build the installer resolves with
  sdxl-turbo Q4_0 exactly as ampere-6 does: a correct 512x512 in 45 s on the card, the weights parked in host
  RAM and staged per step (1,964 MiB peak on the card).
- **Agent seat and spill, measured.** The six-arm bake on the box (G1 fit and decode, G2 ten strict tool
  calls, G3 the grounded digest-8 contract through `local-offload delegate`, G4 a Jev judge over the
  survivors) keeps the resident E2B as the agent seat: 8/8 grounded digests, every one format-clean, the
  lowest fabrication signal of the three survivors, 926 MiB free at peak, and one weight file shared with
  chat and vision, so an agent call never evicts the chat seat. LFM3-1.7B Q6_K and Q8_0 also reach 8/8
  (Q6_K leads on coverage) but need a newer llama.cpp build than the one installed at bake time, so Q6_K
  is recorded as the runner-up to bind once the newest build carries it; Qwen3.5-2B and LFM3 QAD-Q4_0 fall at G3, the 4B
  quants and MiniCPM5-2B at G1. The Qwen3.6-35B-A3B RAM spill loads cleanly (ADR 0080 gates 2 and 3)
  but decodes at 9.4-10.9 tok/s on this single-channel host, under the 10 tok/s bar, so it is not carried.
- **Sources.** `model-e2b` and `model-e4b` follow the current upstream LFS objects (unsloth re-uploaded
  both QAT GGUFs, 2,016 bytes larger with new oids); stale recorded sizes failed the check on a fresh install. The
  three media-seat files get source rows (`model-e2b-mmproj`, `model-whisper-turbo-q8`, `model-silero-v5`):
  recorded bytes and sha256, placed by the operator, warned about by `install render` when absent.
- **Check.** `detect.ps1 -SelfTest` and `go test ./internal/hwdetect/` with the new rows (970M 3 GB ->
  `maxwell-3`, 3.9 -> `maxwell-3`, 4 -> `ampere-6`, unknown VRAM -> `ampere-6`, 1050 Ti -> `other`);
  `setup/render.tests.ps1` with a `maxwell-3` block on the min and high RAM bands (no `offload-e4b` entry or var,
  the interactive set opens on `e2b`, f16, no spill); an `ampere-6` render unchanged; the design and the
  measurement plan in `docs/specs/2026-10-28-maxwell-3-tier-design.md`, the tier page in
  `docs/tiers/maxwell-3.md`. Installed end to end on the reference box `<node-g>` on 2026-10-28: `install.ps1`
  classified it `maxwell-3` and exit 0 in 409 s, `selftest.ps1` passed (E2B 37.1 tok/s, the depth-7000 canary), a
  boot task serves llama-swap on 11436, and one real call per lane came back correct through it (summarize, vqa on
  a receipt, transcribe a Spanish clip, generate-image through sd.cpp); the scrubbed report is
  `docs/tiers/reports/maxwell-3-node-g.md`. Nothing in the profile is PROJECTED any more.

### Added - `local-offload update`: every engine moves to its publisher's newest complete build, with generations, a kept previous build and automatic rollback

- **What it does.** A new verb resolves llama.cpp, llama-swap, whisper.cpp, stable-diffusion.cpp and HyperFrames from
  their publishers at run time (GitHub releases, npm), picks the newest build whose every required asset for this node
  is uploaded with a digest (a half-uploaded release steps back one tag), verifies the publisher's own sha256 (and the
  checksums file and `gh attestation verify` when they exist), stages it, runs an offline self-check (the program
  starts; for llama, every `--flag` the rendered llama-swap yaml passes to it must exist in the staged
  `llama-server --help`), and promotes it as a write-once generation. The component's live path keeps its name and
  becomes a junction (Windows) or symlink (Linux) to `<live>-versions/<id>`, so no rendered yaml, task or probe changes.
  Exactly the current and the previous generation are kept; a failure after the flip re-points to the previous one and
  records the id in `rejected` so it is never retried.
- **A free no-op.** The listing is fetched with `If-None-Match` from `installed.json`; a `304`, the same id, a rejected
  id or an older one ends the run with exit 0 and a timestamp, so running it every five minutes downloads, hashes and
  extracts nothing.
- **llama-swap** is swapped through `node-swap` (hash verify, drain of the running seats through llama-swap's own
  unload, stop, swap, restart, verify `/running` and `-version`, rollback); `--rollback <component>` returns to the
  previous generation. The layout is decided once (`internal/update/layout.go`): where `<home>/llama-swap` is the
  installer's junction or symlink into `llama-swap-versions` the build is staged as a write-once generation and the link
  is flipped (rollback flips it back); a hand layout (one file in an ordinary directory) keeps the file swap with the
  previous build as `<file>.bak-<id>`. Both share the drain, stop, restart and verification.
- **Floors, not pins.** `setup/floors.json` (embedded in the binary) holds the minimum build a seat needs; the verb never
  selects a candidate under a floor and never downgrades. No tag, build number or digest literal exists in the code.
- **`installed.json` schema 2** adds `{current, previous, rejected[], etag, checked_at, floor}` per component, written
  atomically; a missing manifest is bootstrapped by probing `--version`. The installer's own flat record
  (`{version, digest, size, source, installed_at, dest?, staged?}`, keyed by build family such as `llama-cuda13`) is read
  as the current generation, `dest` is carried through, and the live path's own `<id>.meta.json` settles a disagreement.
  A generation the installer left `staged` behind a running engine is promoted without a download when its meta file's
  digests equal the publisher's for the newest build (a newer build ignores it); the verb's meta files now carry the
  installer's `tag`, `digests` and `sizes` fields too, so the installer reads and reuses them.
- **Config.** `update` (`channel`, `paths`, `restart`, `llama_swap_yaml`, `gate`) is a declared `config.json` key: no
  more `unknown config key "update"` warning.
- **`--repoint <yaml> --component llama`** backs up a hand-kept llama-swap yaml, replaces every build-named directory
  with the live path and (Linux) points `LD_LIBRARY_PATH` at the live `bin`, without re-rendering.
- **Side-port smoke gate for llama.** Before a staged llama.cpp build is promoted the verb takes the node's GPU lease
  (the `gpu reserve --wait --drain --unload-seat` path, `update.gate.lease_wait`, default 30m), starts the staged
  `llama-server` on a loopback side port with one of the node's own seat command lines, measures load time, prefill and
  decode tok/s and VRAM, then does the same with the previous generation and rejects on no load, an empty or non-200
  answer, a rate more than 20 percent lower, or VRAM more than 10 percent higher. A lease timeout is "inconclusive,
  retry later", never a rejection. The numbers go in the generation's meta file. After the flip llama-swap reloads its
  seats through its own API and the first real seat load is watched (`update.gate.post_flip_timeout`); a failure rolls
  back with "post-flip load failed". `--no-gate` and `update.gate.enabled: false` opt out.
- **Hardening.** The restart mechanism is probed before any drain (a missing task or unit skips the component,
  nothing stopped; on Windows the one task that runs the live llama-swap is found when the default name is absent);
  the verb reads its config only from `--config`, `$LOCAL_OFFLOAD_CONFIG` or the home config, never the current
  directory's; pruning deletes only meta-file-backed generations inside the live path's own `-versions` folder and
  never the live target; the Windows junction flip makes the new link first and restores the old one by rename; the
  attestation result is reported and ratchets (a once-attested publisher that stops attesting is rejected); the npm
  version must be a semver; a `--repoint` backup keeps the yaml's file mode and the gate's job file carries no seat
  environment; a lock older than three hours is taken over; timeouts, out-of-memory answers and busy seats are
  inconclusive (rolled back, retried), never a rejection. The post-flip watch loads the seat through the GPU-lease
  fence (`modelaffinity.AwaitModelRoute`), so a render that took the cards after the gate never gets a model loaded
  onto them; the gate's own side-port requests live in `internal/update/sideport.go`, admitted by the fence lint.
  With no `--home` and no `$OFFLOAD_HOME`, the install root is the folder above the running binary's `bin` when it
  holds the installer's `installed.json`, else `~/offload-stack` when that holds one; no root found is exit 2, never a
  fresh install in a guessed folder.
- **Not in this change.** The installers and the fleet registry rows.
- **Known gap.** After a rejected llama build the gate's `gpu reserve` wrapper still warms the old seat back and the next
  flip unloads it again; a "no warm-back on reject" option belongs to `gpu reserve` (follow-up).
- **Check.** Real run on the ampere-8 reference box: `update --resolve llama` and `--dry-run` against the live publisher,
  and on a scratch installer layout a llama-swap update (junction flipped, previous kept, record rewritten) and a
  rollback (see `docs/systems/update.md`).

### Fixed - the HyperFrames lane no longer refuses to run unless one exact version is installed: the harness installs the newest npm release and the runner requires only a floor

- **What was wrong.** The composition lane was welded to one HyperFrames release. The runner
  (`render/compose-hyperframes.mjs`) threw `CLI_MISSING` on any version but its exact-version constant, the
  Go installer (`internal/hfinstall`) embedded a committed `package-lock.json` and compared the runner's
  pin, the lock and `package.json` for equality, `local-offload install hyperframes` compared the
  chrome-headless-shell build, and capability status read `BOUND-BUT-MISSING` whenever the install
  differed from the pin. A newer upstream release was therefore refused by every layer until someone
  edited five files in step, and a node that fell one release behind answered `CLI_MISSING` to every
  composition. Nothing about a newer release is wrong in itself.
- **The fix.** The installed HyperFrames is a record with a floor. `setup/hyperframes/package.json`
  depends on `latest` and the lockfile is gone; the installers run `npm install --ignore-scripts` in a
  staging copy (npm verifies each tarball against the registry's integrity field), run
  `npm audit signatures`, read the staged `node_modules/hyperframes/package.json`, check its version
  against the `hyperframes` floor in `setup/floors.json`, and swap it in with the previous tree kept as
  `node_modules.prev`. Every swap is a whole directory rename: PowerShell's `Move-Item` is not one (when a
  render holds a file it moves what it can and splits the tree), so `setup/install.ps1` renames through
  `Move-DirAtomic`, which also carries the engine installer's legacy-folder migration and staged-generation
  move. A refused swap changes nothing; one that fails after the old tree moved aside puts it back. A lockfile an
  older installer left is retired to `package-lock.json.prev`, and a rollback restores only the `.prev` files its
  own swap wrote. An install at or above the registry's newest is kept, never downgraded. The
  version and time are recorded in `installed.json` under `components.hyperframes.current`
  (`{id, version, installed_at}`; a flat schema-1 entry is replaced by the record). The runner's
  `assertInstalled` throws `CLI_MISSING` only when the CLI is absent or below the floor, and capability
  status (`BOUND-BUT-MISSING`) agrees. The exact-version constant, its assertion, the drift, pin-match and lock-pin helpers and the
  chrome-headless-shell comparison are removed: HyperFrames fetches its own browser and
  the harness only reports where it put it. The `version` op now answers `{version, floor, at_floor}`.
- **What an operator sees.** `local-offload install hyperframes` moves a node to the newest release (or
  says it already is), prints the browser path, and `installed.json` names the version. A release that
  changes a flag the runner relies on is absorbed in the runner's argument builders, not pinned away.

### Fixed - the Windows installer ships the render runners beside the harness, so the sd.cpp and hyperframes routes resolve on a fresh install

- **What was wrong.** Every relative render binding the config carries (`render/sdcpp-generate.mjs` on
  the tiers that seed the sd.cpp image lane, `render/compose-hyperframes.mjs` wherever the installer
  binds the compose lane) resolves against the harness executable's directory, and `install.sh` copies
  the `render/` tree to `<prefix>/bin/render` for that reason. `install.ps1` never did: a fresh Windows
  install built `harness\local-offload.exe`, installed hyperframes, bound both scripts, and `doctor`
  then reported both routes `BOUND-BUT-MISSING` (`script not found at <home>\harness\render\...`),
  found on the `maxwell-3` reference box on 2026-10-28; `generate_image` deferred on its first call.
- **The fix.** A new Step 7a copies the repo's `render/` tree to `<home>\harness\render` on every
  install (never skipped, like a rebuilt exe), fails loudly when no runner lands, and
  `SETUP-AGENT.md` lists the directory among what the installer lays down. Boxes that bound an absolute
  `compose_script` by hand keep working; a relative binding now resolves on Windows as it does on Linux.
- **Check.** `install.ps1` re-run on the reference box: `doctor` reports `generate_image` and
  `compose_video` `CONFIGURED`, and `local-offload generate-image` renders a 512x512 through sd.cpp.

### Fixed - the dev tooling and runtime refusals carry no version pins: ComfyUI node packs are admitted by repository, the forecast lane resolves at install time, CI reads its floors and tracks the newest releases

- **What changed.** ComfyUI node packs are admitted by repository (`render/node-packs.json` has no commit column);
  a node clones a pack it does not hold at the head of the default branch and records the commit beside the pack. A
  render request never moves an installed pack: updating one is the operator's (`git pull --ff-only` in its folder,
  or the fleet's update tooling), so a holder of the render bearer cannot make a node fetch an upstream's newest push.
  The dependency marker is keyed on the recorded commit, so a pack the operator moved is re-resolved. The forecast
  installer (`install forecast`) resolves the Hugging Face revision of `main` and the weights' digest and size from
  the publisher's API at install time, and installs the timestral package from the head of its default branch;
  python stays a floor (`>=3.13`). The browse sidecar takes `browser-harness>=0.1.13` and `jev-ultrafast` from its git
  default branch, installed with `uv sync --upgrade`, so every install run re-resolves to the newest whatever
  `uv.lock` the install folder already holds. CI takes the newest stable Go (`go-version: stable`, `check-latest`; `go.mod`'s `go` line stays the floor), tracks the
  current Node, installs `govulncheck@latest`, and no longer demands the compiler equal a `toolchain` line, which is
  gone from `go.mod`. The vendored llama-swap config schema is a refreshable snapshot
  (`scripts/refresh-llamaswap-schema.sh`), and `version drift` treats it as a floor: only a server older than the
  snapshot is drift. The vLLM and LMCache patch notes say the patches target the version they were written against and
  carry a re-base duty. `no_version_pins_test.go` now also scans `render/`, `install_*.go`, `scripts/openspec*`,
  `accelerators/`, the browse and HyperFrames manifests and the CI workflow.
- **Accelerators.** `accelerators/coral/models.json` and `accelerators/rknpu/models.json` carry no `sha256` and no
  version. Both `fetch-models.sh` scripts resolve at run time and verify against the publisher: Coral reads the git
  blob id of each file at the tip of `google-coral/test_data`; RKNPU takes the newest non-draft release of
  `airockchip/rknn-toolkit2` (runtime library and the wheel for the venv's python) and `airockchip/rknn_model_zoo`
  (labels, test images, the ONNX download links) that carries every file asked of it, and the timm weights' `lfs.oid`
  from the Hugging Face tree API at `main`. Each file that passes is recorded as `{file, digest, publisher_digest,
  size, source, fetched_at}` in `models.installed.json` beside the weights, and the sidecars refuse a model whose
  bytes differ from that record (`model_sha_mismatch`); a file with no record is served and listed under
  `models_unverified` in `/health`. `fetch-models.sh --dry-run` prints the resolved digests and downloads nothing. The
  conversion recipe's pip lines are floors.
- **OpenSpec.** `scripts/openspec-install.sh` installs `@fission-ai/openspec` at the registry's `latest` with
  `npm install --ignore-scripts`, then checks the installed package's recorded integrity against a second
  `npm view ... dist.integrity` and runs `npm audit signatures`; `OPENSPEC_VERSION`, `OPENSPEC_SHA256` and
  `scripts/openspec/package-lock.json` are gone, and the admitted-software table in `docs/systems/security.md`
  names a source instead of a version and hash.
- **ComfyUI rule files.** The two rule-file hashes `render/templates-catalog.mjs` compared against are no longer
  literals in the runner. `templates-catalog.mjs record-rules --comfy-dir <dir>` records them in
  `.offload-rule-files.json` in the ComfyUI folder when a checkout is registered or refreshed; readiness compares a
  node's current files with that record and says "not recorded" when there is none.
- **Why.** A pin freezes every install at one release and rots against the fleet; floors live in `setup/floors.json`
  and `go.mod`'s `go` line only (ADR 0099).
- **Upgrade notes.** A manifest that still names a `commit` for a node pack is accepted and the commit is not read.
  Re-run `fetch-models.sh` on each accelerator box once: a model with no record in `models.installed.json` is served as
  unverified until then, and a converted RKNPU model is recorded by `fetch-models.sh --convert` on the build host.
  `version drift --json` keeps its `cli_pinned_surface` field name for schema compatibility; `comfy features --json`
  renames `pinned_api_version` to `known_api_version`.
- **Docs.** No document describes a pin, a lockfile, a blessed version or an exact sha as policy any more. The accelerator
  page has a section on how the Coral and RKNPU artifacts are fetched and verified (resolve at fetch time, the publisher's
  digest, the `models.installed.json` record, `models_unverified`, `--dry-run`); the media-generation, operator, setup,
  fleet-node, run-graph and glossary pages say a node pack is admitted by repository and its commit is recorded, that
  HyperFrames is the newest npm release at or above the floor, and that the ComfyUI rule files are compared with the
  record `templates-catalog.mjs record-rules` writes (`.offload-rule-files.json`, "not recorded" when absent). The Coral
  design and the browse-lane plan carry a dated line saying their pins were replaced by resolve-at-fetch (ADR 0099); the
  ADRs that decided a pin (0007, 0023, 0059, 0060, 0062, 0081, 0090, 0098) keep their text and carry a
  `Superseded by ADR 0099 for the pinning mechanism` status line, mirrored in the ADR index.

## [0.203.0] - 2026-10-25 - The forecast lane: Timestral-209M time-series forecasting on any box, locally or through the fleet

### Added - the forecast lane: `offload_forecast` forecasts time series on Timestral-209M, on any box, locally or through the fleet

- **What it does.** A new model type, Mistral AI's Timestral-209M (zero-shot, probabilistic: 21 quantiles from 0.01 to 0.99,
  univariate or multivariate, past and known-future covariates, `null` for a missing value), runs as a llama-swap media seat of
  kind `forecast` that binds the config key `forecast_model`. The seat is resident (beside the agent seat) on `blackwell-16`,
  `blackwell-32`, `blackwell-2x16`, `blackwell-3x16`, `blackwell-48`, `blackwell-72`, `ampere-16` and `dual-gpu`, swappable on
  `ampere-8`, `blackwell-8` and `ampere-6`, and not seated on `volta-16`, the AMD tiers, `cpu` and `rockchip-rk3588`. It is not an
  accelerator: it uses the GPU, so it gets llama-swap's `ttl` 300, card pins, the GPU-lease fence and `/running`. The tool
  `offload_forecast` (also `local-offload forecast`, and a local-only agent-loop tool) takes `series` or a local `.csv` / `.json`
  `series_path` with `prediction_length`, `quantiles`, covariates, `out_path`, `route` and `select`. An answer of more than 2,000
  numbers is written to a file and the inline result keeps `result_path` and the first and last 8 median steps of each series.
- **Auto forwards.** `route` defaults to `auto`: this box's model when it binds one and its card is free, otherwise a fleet node
  that advertises the lane. This is new: the stt, vision and text tools defer on a model-less box in `auto`. A box that cannot run
  torch on a card (an NPU board, an AMD or CPU-only machine) reaches the model through the fleet. The node side is the dedicated
  door `POST /fleet/forecast` (bearer before body, 32 MiB cap, job id `forecast-<16 hex>`, the node's full `core.Result` as job
  data), advertised as `forecast` in `supported_task_types` with the additive health field `forecast_model`, and exempt from
  `fleet_max_concurrent_jobs` (a 0.2 s forecast must not queue behind a four-minute agent contract). Dispatch's 1 MiB cap is below
  one long multi-series request, which is why it has its own door.
- **Install.** `local-offload install forecast` (needs `uv`) builds `<home>/forecast/venv` (python 3.13, torch through
  `--torch-backend=auto`), installs the `timestral` package at a pinned commit, fetches the weights at a pinned Hugging Face
  revision into `<models>/timestral-209m` with a sha256 check, and writes the python server, which is embedded in the binary.
  The seat runs `<bin> forecast-serve`, which holds the python child under a kill-on-close job (Windows) or `Pdeathsig` (Linux).
  Design and alternatives: ADR 0098 (Proposed). Docs: `docs/systems/offload-pipeline.md`, `docs/FLEET-NODE.md`,
  `docs/systems/mcp-server.md`.
- **Measured.** On a 16 GB RTX 5060 Ti (sm_120, torch 2.14.1 with CUDA 13.2), on 2026-10-24: cold load 19 s, 804 MiB of fp32
  weights, a warm batch of 8 to 20 windows in 0.2 to 0.7 s at a 0.87 to 1.08 GiB peak, and 2.46 GiB with six covariate rows on
  20 series of 4,096 steps. Rolling-origin windows at the end of each series, MASE scaled by the context's seasonal-naive error,
  every output finite and every quantile set monotone:

  | Series | Windows x horizon, context | MASE Timestral / seasonal naive / naive | WQL Timestral / seasonal naive | 80 % coverage |
  |---|---|---|---|---|
  | ETTh1 OT, hourly | 20 x 96, 4,096 | 1.087 / 1.559 / 1.529 | 0.136 / 0.299 | 0.81 |
  | ETTh1 OT + 6 past covariates | 20 x 96, 4,096 | 1.087 / 1.559 / 1.529 | 0.134 / 0.299 | 0.82 |
  | ETTh1 OT, long context | 8 x 96, 16,384 | 0.639 / 0.893 / 1.028 | 0.108 / 0.204 | 0.91 |
  | ETTh1 OT, long horizon | 10 x 336, 4,096 | 1.494 / 2.028 / 2.439 | 0.242 / 0.463 | 0.73 |
  | ETTm1 OT, 15 minutes | 20 x 96, 8,192 | 0.520 / 0.910 / 0.692 | 0.077 / 0.183 | 0.86 |
  | The harness's own ledger, calls per hour (private, after the model's release) | 10 x 48, 1,901 | 1.442 / 2.122 / 1.711 | 1.096 / 4.231 | 0.79 |

  The median beats both baselines on every series (26 to 43 percent lower MASE than seasonal naive) and the quantile loss is
  about half of seasonal naive's or better. ETT is a public benchmark that may sit in the pretraining corpus, so those rows say
  "works and is calibrated", not "held out"; the ledger row is the clean one. Covariates did not move ETTh1 OT at horizon 96.
  The model card's GIFT-Eval figures and bf16 or fp16 were not run.
- **Weights licence.** The code is Apache-2.0. The weights are Modified MIT: the attribution "2026 - Mistral AI" is kept in
  copies, and there are no rights for a company whose global consolidated monthly revenue exceeds USD 20M (derivatives
  included). The harness surfaces this and does not gate on it.
- **Check.** The evaluation above, run on the real weights on a leased card, and the embedded server's every route hit once
  (`/health`, univariate, ragged batch, covariates, joint variates, and the 400 refusals). Then the built binary on a leased
  RTX 5060 Ti, with the seat served by llama-swap exactly as the tier renders it (ttl 300, card pin, `checkEndpoint /health`):
  `local-offload forecast` on the last 4,096 ETTh1 OT steps before a held-out 96 answered ok in 41.3 s cold (llama-swap start,
  load and warm-up) and 0.17 s warm, MAE 0.716 against the held-out steps, 0.97 of them inside the 10-90 band; the seat took
  1.25 GiB on the card; a box with no forecast model forwarded the same call through `POST /fleet/forecast` to a node serving
  the seat (job `forecast-<16 hex>`, placement `remote: no local forecast model`) and got the same answer; and llama-swap's
  `/running` was empty 330 s after the last call.

## [0.202.2] - 2026-10-24 - A harness-launched ComfyUI ends itself once idle instead of dying with its job

### Changed - a harness render keeps the ComfyUI it launched, and that ComfyUI ends itself once it is idle (ADR 0097)

- **What it does.** A harness runner leaves the ComfyUI it launched running after a GOOD job, holds it for the whole job with
  `GET /offload/hold` (a streamed response, one byte every 2 s, ended by the runner's exit), and the idle pack exits the process
  with `os._exit(0)` after `COMFY_IDLE_EXIT_SEC` seconds (unset is 300) with no prompt queued or running and no runner holding it.
  The next render inside the bound reuses the instance and skips the launch. A job that FAILED stops the instance it used, launched
  or reused, so a sticky CUDA error is still cured by the next launch. `COMFY_IDLE_EXIT_SEC=0` or `off` restores the zero-warm
  lifecycle of ADR 0009 (kill what the runner launched after every job). An explicit `--keep-comfy` keeps its old meaning. A reused
  self-bounded instance that was launched for another shape (a warm session against `--cache-none`, another `--reserve-vram`) is
  restarted. `GET /offload/idle` also answers `exit_limit_sec`, `exit_idle_sec` and `holds`; the launch marker records
  `idleExitSec`. In Go, `comfyinst.StopForRelease` is `StopForLease` that spares an instance with `idleExitSec`, and the media
  pipeline's routine lease release uses it, so keyed per-card and multicard instances also survive between jobs. `gpu reserve` when
  its command ends, its detached holder and `gpu release` still stop them.
- **Why.** Every render relaunched ComfyUI. On the 8 GB laptop card (ComfyUI 0.42.5, FLUX 3 Image Klein) two renders back to back
  took 135 s and 66.5 s, of which the launch to the first card allocation was 89 s (cold file cache) and 31 s (warm), while
  ComfyUI's own prompt ran 22.78 s and ComfyUI-Manager's prestartup took 5.2 to 11.5 s of each launch. After the end-of-job `/free`
  the bare process held 239 MiB of the card. The operator ruled on 2026-10-24 that this should not happen. The idle pack had no
  self-exit on purpose, because a runner in a long step that is not ComfyUI's looks abandoned; the hold is what tells the two apart.
  The exit is the engine's own idle clock (the llama-swap `ttl` analogue), read as the operator's yes under plan I5: the harness
  runs no timer or watcher.
- **Not changed.** Models still leave the card after every prompt (`--disable-smart-memory` and the end-of-job `/free`), so
  zero-warm for models stands; the model free (`OFFLOAD_IDLE_FREE_SEC`, 300 s) is unchanged and a hold does not block it. A hand-started
  instance that loads the pack for its model free never exits. Expected costs, not defects: a survivor holds about 240 MiB of the card
  and, measured live on 2026-10-14 on the 16 GB reference box (keyed single-card instance, ComfyUI 0.38.0), about 5.0 to 5.2 GiB of
  host private bytes, for at most the bound; under an outer `gpu reserve` the wrapper's job object still ends an instance launched
  inside it.
- **Check.** FLUX 3 Image Klein renders back to back, then 330 s idle, run live on 2026-10-24 with this change. On the 8 GB
  laptop card (default instance) three renders took 68.8 s, 36.4 s (66.5 s before) and 36.3 s on one ComfyUI process, `holds` read 1 during
  each job and 0 between, and the process ended itself at 304 s idle with the card back to 0 MiB. On the 16 GB reference box
  (keyed multicard instance, card-scoped leases) they took 74.4 s and 50.0 s on one process, each lease release logged "left the
  ComfyUI instance ... running", and the process ended itself at 302 s. ADR 0097 records the decision and supersedes in part the
  per-job process teardown of ADR 0009; the live check for the process bound is case E in `docs/systems/media-generation.md`.
- **Known gap.** Host-RAM admission still declares a render's full need while a reused survivor already holds about 5 GiB of it,
  so near the host's limit a render can wait when it would fit. It never over-admits.

## [0.202.1] - 2026-10-24 - A render is no longer held back by the host RAM its own unload frees

### Fixed - a render is no longer held back by the host RAM that its own unload frees

- **What was wrong.** A media lease (image, video and audio renders) was compared to the host's memory inside the lease grant,
  and the llama-swap models the render unloads were unloaded only afterwards, by the node runner. The comparison counted memory
  the render was about to free as held, waited for it, and deferred the render. On a 6 GB node a 4B llama-swap seat held 8 GiB of
  commit; an sd.cpp render that declared 6.5 GiB was told `waiting for host RAM: needs 6.5 GiB, committed 18.4 of 31.2 GiB
  physical, 8.0 GiB headroom` and never ran. `gpu reserve --unload-seat` had the same defect and was fixed first (F82).
- **What it does now.** When the host is short for a render's figure and at least one llama-swap model its own unload takes is
  resident, the lease takes the cards declaring nothing, the pipeline unloads those models (with a drain, under the lease), and
  only then asks the host. The wait is bounded by the call's `gpu_wait_ms` but never under 30 s after the unload, and never past
  `gpu_hostram_hold_max_sec`; past it the lease is released and the call is refused with the same words and place in line as
  before. A render with nothing of its own resident, an impossible figure, an unreadable host or no llama-swap endpoint keeps the
  old order exactly. The lane probe uses the same decision, so a ticket the grant admits is not reported as held by host RAM.
- **Check.** The incident's shape through `acquireMediaLease`: a resident seat, a host short by less than its footprint; the lease
  is granted declaring nothing, the seat is unloaded through llama-swap (the memory stack stays), then the figure is admitted and
  the record shows it as the declared need with the wait fields cleared. Details: `docs/systems/gpu-lease.md`, "A render lease
  follows the same order".

## [0.202.0] - 2026-10-24 - FLUX 3 Image Klein: the flux3-klein family on both engines, BFL's upsampler in two forms, four tier seeds

### Added - FLUX 3 Image Klein as the named image family `flux3-klein`, with BFL's prompt upsampler

- **What it does.** `generate-image --family flux3-klein` (and `offload_generate_image` with `family`) renders BFL's
  5.6B FLUX 3 Image Klein DiT on either engine. ComfyUI: the official template's graph (`render/wf-flux3-klein.mjs`:
  `CLIPLoader` type `flux3`, `EmptyFlux2LatentImage`, 16 steps / cfg 1 / euler / simple; a `base` checkpoint takes 50 /
  3.5), with card-only multicard rows `flux3-klein/bf16` and `flux3-klein/nvfp4` that free the upsampler and the text
  encoder before the DiT loads. sd.cpp: the leejet GGUF with the Qwen3-VL-4B text encoder and the FLUX.2 VAE.
  License FLUX Kommunity License v1.0, bound `commercial_use: true` by operator ruling.
- **The prompt upsampler is part of the model** (BFL: "do not use the model without a prompt upsampler").
  `imagegen_upsampler` takes BFL's upsampler file (ComfyUI runs it in-graph with BFL's t2i system prompt) or a
  llama-swap model id (either engine: the harness writes the caption before the media lease, then unloads the seat so
  the render gets its card and its host RAM). The result carries `upsampled` and `upsampled_prompt`, or
  `upsample_fallback`; `refine: false` renders the prompt verbatim. The model form is the fast one: BFL's PUP as a Q6_K
  GGUF on llama.cpp wrote a caption at 86-87 tok/s on a 5070 Ti, the same model in-graph at 4.3-7.6 tok/s, and a 16 GB
  multicard BF16 render took 63-70 s instead of 132-151 s.
- **Seeds.** `ampere-6` (sd.cpp, Q4_K + Qwen3-VL-4B Q4_K_M, `--params-backend disk`), `amd-gcn` (sd.cpp Vulkan, Q8_0 /
  Q8_0, its own master-1000 build), `blackwell-8` (ComfyUI, int8 DiT and encoder, the w4a8 upsampler in-graph, RAM
  mid/high) and `ampere-8` (ComfyUI, int8 DiT and encoder, the upsampler in the model form on the tier's
  `qwen3.5-9b-agent` seat, dynamic VRAM off, RAM mid/high) seed the family; the default image binding of every tier is
  unchanged. File set with sizes and sha256: `setup/SETUP-AGENT.md`.
- **Fixed on the way.** `generate-image --steps` help and the MCP schema said "default 30" (the default is the
  binding's); sd.cpp failures now name sd-cli's first `[E]` line and the `[W]` before it in the runner's error, where the
  cause used to fall off the 400 bytes the harness keeps.

### Changed - the Windows installer pins stable-diffusion.cpp master-1000; blackwell-8's z-image arm drops `--stream-layers`

- **Why.** FLUX 3 Klein needs sd.cpp master-968 or later and the pin was master-789. master-1000 has no
  `--stream-layers` (sd-cli exits with its usage text) and deprecates `--diffusion-fa`, so blackwell-8's z-image-turbo
  arm (flat keys and named family) is now `--vae-tiling --offload-to-cpu --flash-attn off,diffusion=on --max-vram 6.5`.
  A live node keeps its installed build and its old flags together until it reinstalls.
- **Check.** Every number through the harness route, 1024², fixed seeds (the full record is in the benchmark folder
  `2026-10-24-flux3-klein-fleet`): z-image-turbo on master-1000 on the 8 GB Blackwell reference box 54.0 s warm, sign text
  exact. FLUX 3 Klein: 6 GB Ampere (sd.cpp CUDA, Q4_K) 108.9 s; Vega 7 iGPU (sd.cpp Vulkan, Q8_0) 1102 s; 8 GB Blackwell
  (ComfyUI int8) 67-69 s warm; 8 GB Ampere laptop (ComfyUI int8) 64-78 s with the model-form upsampler against 304-488 s
  in-graph (with dynamic VRAM off the in-graph upsampler's generation buffer took the card and its weights streamed for
  every token); 16 GB Blackwell multicard BF16 132-155 s and NVFP4 110-126 s with the in-graph upsampler.
  NVFP4 is not better than BF16 on 16 GB cards (the DiT is 3 s of the wall; LPIPS 0.07-0.14 against BF16, small text
  degrades), and on 8 GB cards NVFP4's streamed DiT is 17-29 % slower than INT8's for the same image.

## [0.201.1] - 2026-10-24 - gpu_faults omits a zero last_incident

### Fixed - `gpu_faults` and `gpu faults --json` no longer print `0001-01-01T00:00:00Z` for a card with no incident

- **What it does.** A card with no incident used to print `last_incident` (on `/fleet/health`) and `last` (in `gpu faults
  --json`) as `0001-01-01T00:00:00Z`, because `omitempty` never omits a `time.Time`. Both fields now use `omitzero`, so
  they are absent when there is nothing to report, as the docs describe.
- **Why.** The first fleet readings after 0.201.0 showed the zero date on every incident-free card. It reads as data,
  not as "none".
- **Check.** Marshalling a card with no incident now gives
  `{"index":0,"uuid":"GPU-x","bus":"01:00","events":0,"incidents":0,"incidents_24h":0}` on the wire and
  `{"index":0,"uuid":"GPU-x","bus":"01:00","events":0,"incidents":0}` in the report.

## [0.201.0] - 2026-10-24 - a live driver-fault repeat demotes a card's placement

### Changed - a live driver-fault repeat demotes a card's placement (ADR 0096)

- **What it does.** A repeat on a card is live while its last burst is within 24 h. A repeat here is NVSentinel's rule
  as published in 0.200.0's `gpu_faults`: one fault class in 5 or more bursts within 24 h, restart and sleep bursts left
  out. A remote whose every agent seat for the contract sits on a card with a live repeat ranks right after saturation,
  in the auto placement (`betterRemote`) and in the spread deal (`fitPickWith`). Its seats come from the node's layer
  rows, as for a lease. It is demoted, never excluded, and the placement reason names it `faulted (<class> x<bursts> on
  <bus>, last burst <time>)`.
- **Local seat.** The delegator's own seat reads busy for the deal when a live repeat sits under every local seat of a
  subtask. That reading comes from the summary fleet-serve writes (`<state root>/gpu/faults-summary.json`), and the
  seats are resolved by `placement.LocalSeatCards`. It applies only when a remote could take the work and never for
  route=local. The capacity wait reads the seat afresh, so an overflow subtask may still come back to it.
- **Why.** A card that keeps resetting ends the contexts on it, so work placed there is cut off, deferred and placed again.
  The operator accepted the change on 2026-10-24. Driver events still move no lease verdict, gate, exclusion, drain or
  release: this amends register C-83-B for placement only.
- **Check.** I fetched real health views from three fleet nodes. Clean, node B beat node A. With a seeded live repeat on
  B's card, A won and B's reason read `faulted (nvlddmkm 153 x5 ...)`. With the same repeat ending 30 h ago, the order
  was unchanged.
  - On the reference box's own config (agent seat on cards 1 and 2) with its real summary:
    - a seeded live repeat on card 1 read the local seat faulted;
    - one on display card 0 alone did not;
    - the real repeat of 2026-10-11 (stale) did not;
    - route=local never did.
  - Details: [ADR 0096](docs/architecture/decisions/0096-a-live-driver-fault-repeat-demotes-a-cards-placement.md).

## [0.200.0] - 2026-10-24 - the fleet node publishes each card's driver faults

### Added - the fleet node publishes each card's driver faults (`gpu_faults`), retains incidents, and labels restart and sleep bursts

- **What it does.** `/fleet/health` gains `gpu_faults`: per card, the driver records and incidents of the last 30 days, the
  bursts at a restart or sleep transition, the bursts of the last 24 h, and NVSentinel's repeat rule where it is met. It
  is read in the background every 10 minutes (one read took 3.4 s on the reference box), served from memory, absent
  until the first read lands and on a node with no NVIDIA card. fleet-serve also appends each ended incident to
  `<state root>/gpu/faults.jsonl` and writes the summary to `<state root>/gpu/faults-summary.json`; `gpu faults` merges
  the retained incidents the OS log no longer holds, marked `retained`. Facts only: nothing reads them for placement in
  this release.
- **Restart and sleep context.** `gpu faults` labels a burst that overlaps a restart (User32 1074, EventLog 6005/6006/6008,
  Kernel-General 12/13, Kernel-Power 41 on Windows; a boot's first journal entry on Linux) or a sleep transition
  (Kernel-Power 42/107, Power-Troubleshooter 1; the kernel's `PM: suspend entry/exit`), and leaves it out of the repeat
  rule. Kernel-Power 566 is not read: it is a session transition (244 in the reference box's 30 days). Each burst now
  keeps its classes per card, so the repeat rule counts retained bursts too.
- **Why.** The 0.199.0 report was local and forgot what the OS log dropped. The fleet had no way to see which card has
  been faulting, and two of the reference box's 19 incidents were restart teardown counted like faults under work.
- **Check.** On the reference box, `gpu faults --days 30` labels 2026-10-15 22:02 and 2026-10-21 08:43 as restarts
  (User32 1074 then Kernel-General 12) and still fires the repeat on card `65`. The retention path with a fresh state
  root appended 19 incidents, then 0; five hand-written bursts on a day the log does not cover were listed as retained,
  counted on card `b5` and fired the repeat rule there, without counting the 19 live incidents twice. Details:
  [gpu-lease.md](docs/systems/gpu-lease.md#retention-and-the-fleet-nodes-summary),
  [FLEET-NODE.md](docs/FLEET-NODE.md#driver-fault-summary-gpu_faults).

## [0.199.0] - 2026-10-24 - gpu faults: the driver's fault history as incidents, with NVIDIA's known errors

### Added - `gpu faults`: the driver's fault history as incidents, with known-error classes and NVIDIA's action

- **What it does.** `local-offload gpu faults [--days N] [--jobs] [--json]` covers every card and up to 30 days.
  - It reads the NVIDIA driver's fault log (Windows `nvlddmkm`, Linux `Xid`) and, on Windows, the live kernel dumps
    Windows Error Reporting filed.
  - It classifies each event against a known-error table and groups records into 3-minute incidents, placed on cards
    by PCI bus.
  - It flags NVSentinel's repeat rule (one class in 5 or more bursts on one card within 24 h) and applies NVIDIA's Xid 13
    workflow to the GPC/TPC units that graphics exceptions name.
  - `--jobs` adds the ledger rows that ran on this node during each incident.
  - Facts only: nothing moves a lease verdict (C-83-B).
- **Why.** Driver faults were found by hand, weeks late, and read without context. The pattern comes from NVIDIA's AIOps
  "supervised log errors" and NVSentinel's Xid catalog and incident rules. Neither product runs here, so this carries their
  data (the Xid catalog, Apache-2.0, see NOTICE) and their rules. Windows ids are read as the Xid they match, and the output
  says so.
- **Check.** One real 30-day run on a three-card Blackwell GeForce box:
  - 479 records in 19 incidents, placed on buses `17`, `65` and `b5`.
  - The repeat rule fired on one card.
  - Both id-13 bursts read as the application's fault (spread over 35 and 3 units).
  - 11 live dumps, deduplicated by dump file from WER's re-queued records.
  - One incident joined to ten agent-pool jobs that all ended deferred.
  - `--json` parses.

  Details: [GPU lease](docs/systems/gpu-lease.md#gpu-faults-the-fault-history-as-incidents-with-known-errors).

## [0.198.0] - 2026-10-21 - vLLM seats keep Humming's JIT kernels in their own directories; the harness ships with go1.27.3 for GO-2026-6809

### Added - vLLM seats keep Humming's JIT kernels in their own directories, and ADR 0095 records where Humming serves

- **What it does.** `seat_fg.sh` exports `HUMMING_CACHE_DIR` and `HUMMING_TMP_DIR` under the seat's work directory (`humming-cache`, `humming-tmp`) and caps `HUMMING_MAX_PARALLEL_BUILD_WORKERS` at 8; `SEAT_HUMMING_CACHE`, `SEAT_HUMMING_TMP` and `SEAT_HUMMING_BUILD_WORKERS` override them, and each start logs `seat_fg: Humming kernel cache <dir> (at most N parallel builds)`. `linux-systemd/vllm-seat-run.sh` sets the same under the stack's `cache` directory. The WSL seat env template documents the `--linear-backend humming` opt-in, commented out, with the measured warning below.
- **Why.** vLLM 0.32 installs Humming 0.1.17 as a pinned dependency and serves every 2, 3, 5, 6 and 7-bit checkpoint on it. Left at its defaults it kept compiled kernels and the modules the engine imports in root's home, keyed to the venv path so nothing reused or cleaned them, and compiled with one process per CPU on a first forward.
- **Not changed.** 4-bit seats stay on Marlin. In the proving run (two 16 GB SM120 cards, 27B INT4, utilization 0.90) `--linear-backend humming` gave the same output and footprint, and its engine stopped during a 23.7k-token prefill that Marlin served, ended by the 120 s step watchdog. Cause not established; ADR 0095 has the table.
- **Check.** Both arms of that run started through the changed launcher and logged the cache line; the Humming arm compiled 94 kernels (51 MB) into `humming-cache` on its first start (291 s) and reused them on the next (175 s). The security doc admits Humming 0.1.17 (Apache-2.0, no network code).

### Security - the harness ships with go1.27.3, which carries the crypto/x509 fix for GO-2026-6809

- **What it does.** `go.mod`'s toolchain line names go1.27.3 (was go1.27.2), so every build, the release binaries and the govulncheck job run under it; the pin test's floor moves to go1.27.3, so a downgrade fails the test.
- **Why.** GO-2026-6809 (crypto/x509 distrusts compromised intermediate certificates) was published on 2026-10-21 against go1.27.2 and is fixed in go1.27.3. govulncheck found the harness reaches it through `cliutil.ProbeReachable` (an HTTPS probe), in the root module and in `tools/llamaswap`, and failed CI on every branch.
- **Not changed.** No module requirement moves: the two module advisories the scan also lists are not called.

## [0.197.0] - 2026-10-20 - The qwen-image-2.1 edit runs pooled on the two non-display cards, measured; the multicard launch notes move to doctor

### Added - the qwen-image-2.1 edit takes the card-only two-card placement, and the multicard launch notes move from every command to `doctor`

- **What it does.** `--placement multicard` on `render/comfy-edit.mjs` now serves `--family qwen-image-2.1` (`render/multicard-recipes.json`, `render/multicard-recipes.mjs`, `render/wf-qwen-image-21.mjs`, `render/comfy-edit.mjs`, `internal/mediacap/multicard.go`, `internal/config/config.go`). Two rows, `qwen-image-2.1-edit/bf16` and `qwen-image-2.1-edit/int8_convrot`, take the loaders, resident shares and compute-first card order of the measured 2.1 image rows. The graph reads the conditioning through node 14, `OffloadFreeAfterEncode`, after the text encode (the vision tower and the reference VAE encode run inside it), so the 16.33 GiB text encoder leaves both cards before the DiT lands. `--cache-device` defaults to `gpu` under the placement and takes `gpu` or `off` only: `auto` and `cpu` can pin the prefix cache in host RAM, and the runner and the builder refuse them by name (a bound `gen_edit_cache_device` of `auto` or `cpu` on a multicard 2.1 edit binding is also warned of at load). The edit canvas is judged on the DiT sequence (the target counted twice plus every reference, each `--resolution` squared) against the rows' `maxPixels` of 4,194,304, and a refusal names the largest `--resolution` that fits. The bf16 row, the one the live 2.1 edit bindings name, is `measured` from one real render (below; Go `Measured: true`); the int8 convrot row stays `predicted`, its peaks ceilings until a render reads them. The load-time recipe-family check (`editRecipeFamilies`) now includes the family, and `docs/systems/media-generation.md` has the rows and a paragraph on the edit specifics.
- **What it fixes.** After the media placements went multicard, every `local-offload` command (even `gpu status`) printed the same twelve `comfy_cuda_device` / `comfy_dynamic_vram` warning lines, and printed them more than once per process. Root cause: `warnImageGenBindingTraps` runs from `load` (`internal/config/config.go`) on every `config.Load`, and each consumer loads the config again (`gpu status` loads it five times through `loadCfg`), so every binding warning was said once per load; and `warnMulticardLaunchTo` repeated the flat-setting warning for the default binding and again for every named family that only inherits it. Now the binding-trap warnings are written once per process (a line already said is not said again), and the two informational notes are not warnings at all: `Config.MulticardLaunchNotes` names the multicard seats (default image and edit bindings and the families that resolve to multicard) once per setting, and `local-offload doctor` prints them as `multicard:  NOTE` rows (`main.go`). The real misconfiguration warnings (no recipe for the family, card-scoped leases off, pooled-seat traps) are unchanged.
- **Why.** The 2.1 edit was the one family that had a card-only image placement and no edit one, so it could not run on the two non-display cards without host RAM. The flat `comfy_cuda_device` and `comfy_dynamic_vram` still serve the single-card routes (inpaint, upscale, the single-pinned edit families), so a config that keeps them next to multicard seats is deliberate and warning of it on every command taught the operator to stop reading the warnings.
- **Check.** One real card-only render with the bf16 files: one 1024x1024 reference and the prompt to change the blazer's colour, `--resolution 1024`, 40 steps, cache device `gpu`, on a lease of the two non-display cards with 0 GiB host RAM declared: 197.0 s at 1.64 s per step. The encoder peaked at 9.65 GiB on the compute card and 9.69 GiB on the storage card and was freed in 0.8 s before the DiT. The sampler peaked at 11.49 and 6.06 GiB, and host free memory came back to within 2.5 GiB of its start. Viewed at full size, the image is the asked edit, with the woman, the pose, the slide and the office kept. The row's compute figure (14.5 GiB) is the sampler scaled to the cap, as the 2511 rows' are, and its storage figure keeps the predicted 11.0. Other real runs: `planEdit` on two real PNG headers (1024x1024 and 2048x2048) built the bf16, int8 convrot and Turbo edit graphs under the placement (loader classes, node 14 and the sampler's conditioning read through it, cache device `gpu`), refused `--cache-device auto`, refused four images at 1024 (5.24 MP against the 4.19 MP cap) and one 2048x2048 image at `--resolution 0`, and refused a 2.1 DiT file with no row. A built binary run with a copy of a config that binds multicard on the image seat, the edit seat and one family, with `comfy_cuda_device "2"` and `comfy_dynamic_vram "on"`, printed neither note on `gpu status` (every remaining warning once, where it had printed five times) and printed each once under `doctor`. `go build ./...`, `go vet` and `go test` on the media packages, the render suite (`node --test render/*.test.mjs`, 0 failures), `go run ./cmd/changelog check` and the leak gate pass. Tests edited to the new truth, none added: the recipe table, the measured list and the 2.1 edit refusal cases in `render/multicard-recipes.test.mjs` and `render/multicard-builders.test.mjs`, the row count, the measured count, the lookup case and the node-class map in `internal/mediacap/multicard_test.go`, and the placement and launch-warning cases in `internal/config/placement_test.go`.

## [0.196.0] - 2026-10-20 - Large media bindings run pooled on the two non-display cards: qwen-image 2512 Q5_1, krea2, qwen-image-2.1, the 2511 edit, Wan 2.2 Q8_0 and LTX-2.5

### Added - the card-only two-card placement runs LTX-2.5: `--wan-placement multicard --model ltx25`, and the typed `video` door can choose it from config

- **What it does.** `--wan-placement multicard` (`render/wan-multicard.mjs`, `render/wf-ltx25-i2v.mjs`, `render/comfy-video.mjs`) also places the LTX-2.5 family (`--model ltx25`); every other non-Wan model and a `--graph` file are still refused. The 20.03 GiB int8 convrot DiT and the 14.32 GiB Gemma text encoder run pooled across the lease's two non-display cards through DisTorch2, the donor being the other card and never system RAM. The roles' device numbers are the reverse of the Wan placement's, because an int8 DiT that computes on any device other than cuda:0 faults with an illegal memory access (ComfyUI-MultiGPU issue #220, archived upstream, no fix coming): the launch (`multicardLaunch`, `order: "compute-first"`) lists the compute card first in `CUDA_VISIBLE_DEVICES`, so cuda:0 is the compute card and cuda:1 the storage card. That launch has its own instance key, `mcc-<compute uuid head>-<storage uuid head>`, so a kept storage-first ComfyUI (`mc-...`) is never reused for LTX-2.5 or the other way round, and the device check after the start (`checkComfyDevices`) compares cuda:0 with the compute card and cuda:1 with the storage card. The Wan and image launches are unchanged. The graph (`multicard: { residentGb, teAllocation }` on `buildLtx25I2V`; the single-card and `poolVvramGb` paths are untouched) loads the DiT through `UNETLoaderDisTorch2MultiGPU` (`compute_device` `cuda:0`, `expert_mode_allocations` `cuda:0,<R>gb;cuda:1,*`, `virtual_vram_gb` 0, `donor_device` `cpu`, `eject_models` false, `weight_dtype` `default`), the encoder through `OffloadCLIPLoaderDisTorch2` (`type` `ltxv`, `device` `cuda:0`, split `cuda:0,7gb;cuda:1,*`) and both VAEs through `VAELoaderMultiGPU` on `cuda:1`. The DiT and the encoder (34.4 GiB) do not fit the two cards (31.8 GiB) together, so a new node of the harness's pack, `OffloadFreeAfterEncode`, sits between the prompt's conditioning and the two guiders: it drops the encoder from ComfyUI's loaded-model list, empties every weight it holds on a card, returns the cached blocks to the driver, logs each card's memory before and after, and stops the run with `OFFLOAD-TE-STILL-RESIDENT` if any of the encoder's tensors is still on a CUDA device, all before the first sampler places the DiT (the pack runs with `--cache-none`, so the next prompt builds and places the encoder again). Two more pack changes keep the split DiT on its cards. The **split-model eviction guard** (installed with the read-only reader, under `--gpu-only` only) wraps `LoadedModel.model_unload` so that a model DisTorch2 placed, or whose weights sit on a card other than its offload device, is kept where it is and logged instead of being gathered onto its offload card: under `--gpu-only` that device is the card itself, so loading the latent upscaler between the two samplers used to copy the whole split DiT onto cuda:0 and run it out of memory. `OffloadFreeForDecode` takes a new `check` input (default true, so the Wan graph is unchanged); the LTX-2.5 graph puts it between the second sampler and the audio-video split with `check` false, which empties both cards before the two tiled decodes and skips the plain-decode fit test. The pack's weight sizes now count a quantized tensor's real storage (`nbytes`), where they counted an int8 weight at its logical bf16 size and logged the 14.32 GiB encoder as 24.49 GiB. `--wan-resident-gb` is, for LTX-2.5, the GiB of the DiT kept on the compute card (default 9, so the storage card holds the other 11 GiB and both VAEs). The planner refuses before ComfyUI starts a share the compute card plainly cannot hold (more than its size less the 1 GiB latent upscaler and 0.5 GiB of context, 14.4 GiB on a 15.9 GiB card), a share that leaves the storage card more than it holds, a non-`.safetensors` or bf16 (about 39 GiB) `--transformer`, and `--pool-vvram-gb`; it keeps the display-card refusal, the lease cross-check and the pack check (the MultiGPU pack and the harness's own, now including `OffloadFreeForDecode` for LTX-2.5). Typed door: `videogen_placement: multicard` (flat key or `videogen_families["ltx25"].placement`, with `videogen_wan_resident_gb` for the share) leases the box's two non-display cards as a set, passes `--wan-placement multicard` (and `--wan-resident-gb` when configured), drops the single-card pin and dynamic VRAM and the pool flags, and declares the stage-rule host RAM through `hostneed.ForVideoCardOnly` (0 GiB when the DiT's share, the latent upscaler and the context fit the compute card and the rest of the DiT, both VAEs and the context fit the storage card; the encoder is gone before the DiT lands); a `.gguf` or bf16 transformer is refused before any lease. `doctor` lists the card-only graph's node classes for the pack check.
- **Why.** The house rule is that every model bigger than one 16 GB card runs pooled across the two non-display cards with DisTorch2, with the other GPU as donor and never system RAM. LTX-2.5 had only the older ratio-mode pooled path (`poolVvramGb`, a virtual-VRAM donor), which is not that placement, and the Wan one could not be reused as is: its storage-first card order puts the int8 DiT's compute on cuda:1, the case that faults upstream.
- **Check.** One real render on the two non-display cards through the runner, with the pipeline's own arguments (an image-to-video clip of a presenter at 1280x704x121, 24 fps, the int8 DiT and encoder, the default shares). The first attempt ran out of memory at the latent upscaler, with the compute card at 15.3 GiB, when ComfyUI's unload gathered the split DiT onto cuda:0. That failure is why the eviction guard and the decode release exist. The second attempt finished in 124.0 s of ComfyUI time (146 s runner wall), declaring 0 GiB of host RAM.
  - The encoder was placed in 9.8 s, 7.07 GiB on the compute card and 7.26 GiB on the storage card by the allocator, and released in 0.8 s, leaving 14.51 and 13.40 GiB free.
  - The console shows `kept LTXAV on its cards` when the upscaler loaded. The first sampler ran 8 steps at 2.88 s/it and the second 3 steps at 5.66 s/it.
  - The decode release took the cards from 3.34 and 2.21 GiB free to 14.46 and 13.40 GiB in 0.9 s.
  - The per-card peaks (NVML) were 11.54 GiB on the compute card and 12.71 GiB on the storage card. Host free memory dipped from 84.7 to 63.4 GiB while the encoder was staged on its way to the cards, and was 81.3 GiB at the end.
  - The mp4 was probed (1280x704, 121 frames, 24 fps, 5.04 s, AAC 48 kHz stereo with speech-level audio after the first second) and its frames viewed (a coherent presenter scene).
  - The pack's Python tests, the render suite and the Go packages pass. A larger share or clip (1920x1088) is unmeasured, and the `LTX-PLACEMENT-NOTE` says so on every run.

### Fixed - a place in line that waits only on host RAM no longer holds its cards against a request that declares none

- **What it does.** A media ticket's place token now carries `waiting_for` as a waiter does: the ticket's scan marks it `host-ram` when its lane reading found nothing in the way but host RAM (no lease on the cards, nobody ahead) and clears the mark otherwise (`core.PlaceMarker`, `gpulease.Manager.MarkToken`). A marked token does not hold its cards against a request that declares no host RAM, in the waiter line, in the queue-timeout's "who is ahead", in `gpualloc.QueuedClaims` and in the media lane reading (`Token.HoldsItsCardsAgainst`). A waiter on host RAM already passed such a request (the G6 rule); a token did not.
- **Why.** On 2026-10-20 two image tickets short of 46.8 GiB of host RAM held their places for three hours on an idle box, and a two-card render that declared 0 GiB waited 36 minutes behind them for cards nobody was using.
- **Check.** One test leaves a token, marks it as waiting on host RAM, and requires a request that declares none to be at the front of the line (`TestAPlaceWaitingOnHostRAMDoesNotHoldBackARequestDeclaringNone`). Details: `docs/systems/gpu-lease.md`, "Host RAM".

### Added - krea2 bf16 runs card-only across two 16 GB cards, and an unquantized DiT is no longer built whole on one card first

- **What it does.** `render/multicard-recipes.json` gains the `krea2/bf16` row (Go mirror in `internal/mediacap/multicard.go`): the 24.48 GiB bf16 DiT through DisTorch2 with 11 GiB resident on the compute card and the rest on the storage card, beside the Qwen3-VL-4B bf16 text encoder (built whole on the storage card for the encode and freed before the DiT's blocks land), measured, with a 1.5 MP canvas cap. The CLIP loader's `type` comes from the row (`clipType`), and `imagegen_placement: multicard` takes the krea2 binding. The harness's ComfyUI pack (`render/comfyui-ext/nodes/offload_multicard`) builds a diffusion model whose every tensor is a plain float, and that names no operations of its own, with ComfyUI's mixed-precision layers and an empty quantization config, under the same `OFFLOAD_RO_LOAD=1` as its read-only reader: the model is built without weights, takes the read-only map's tensors without a copy, and its blocks reach the cards only through DisTorch2's allocation. GGUF and quantized checkpoints keep ComfyUI's own path.
- **Why.** Stock ComfyUI under `--gpu-only` builds an unquantized DiT with real weight tensors and moves it whole to the offload card before DisTorch2 splits it (`comfy.sd.load_diffusion_model_state_dict`), so the first card-only krea2 run ran out of memory on the storage card 23 s in, with 15.03 GiB allocated. The mixed-precision path is the one every unquantized layer of an fp8mixed checkpoint already took in the measured 2511 edit.
- **Check.** Real two-card renders on 2026-10-20 (RTX 5070 Ti computing, RTX 5060 Ti storing): 1024x1024 with 12 GiB resident in 82.1 s, peaks 14.30 and 12.10 GiB; 1536x1024 with 11 GiB resident in 68.5 s, peaks 13.15 and 13.10 GiB. Host physical memory came back to within 2.5 GiB of its start after the weights streamed in. The 2511 fp8mixed edit (lightning8, 1024x1024) still ran on the same pair in 110.6 s, peaks 11.40 and 10.60 GiB.

### Changed - the qwen-image 2512 Q5_1 card-only row keeps 10 GiB of its DiT on the compute card and is measured, so the family default canvas runs

- **What it does.** The `qwen-image/gguf-q5_1` row's resident share is 10 GiB (was 3), its peaks are the measured 11.9 GiB on the compute card and 8.3 GiB on the storage card, its basis is `measured` (so a card-only call declares no host RAM), and its canvas cap is 1,769,472 pixels (1536x1152), which takes the family default 1328x1328 and 928x1664.
- **Why.** At a 3 GiB share the storage card held most of the DiT beside the text encoder and ran out of memory at 928x1664, and the cap that kept the default canvas off the row left the qwen-image binding with no card-only canvas a caller would ask for.
- **Check.** Real two-card renders on 2026-10-20, full preset (50 steps, cfg 4): 1328x1328 in 415.2 s, peaks 11.84 and 8.26 GiB; 928x1664 in 401.3 s, peaks 11.74 and 8.26 GiB; host physical memory within 3.5 GiB of its start through both.

### Added - qwen-image-2.1 bf16 and int8_convrot run pooled on two cards: compute-first launch, the 16.33 GiB text encoder split over both cards and freed before the sampler, both measured at 2048x2048

- **What it does.** The `qwen-image-2.1/bf16` and `qwen-image-2.1/int8_convrot` rows of `render/multicard-recipes.json` (and their Go mirror in `internal/mediacap/multicard.go`) are no longer held back, and both are now `measured`, so each declares 0 GiB of host RAM on the lease. Its text encoder loads through `OffloadCLIPLoaderDisTorch2`, a new node of the harness's own pack (`render/comfyui-ext/nodes/offload_multicard`), named by the new `distorch2-host` clip loader kind. The node runs ComfyUI-MultiGPU's `CLIPLoaderDisTorch2MultiGPU` with ComfyUI's text-encoder initial device answered with the CPU for that one load, then places the encoder at once through DisTorch2's own load path. It stops with `OFFLOAD-TE-HOSTWEIGHT` if more than 64 MiB of weights are left in host RAM. Both 2.1 rows carry `"cardOrder": "compute-first"`. Their pair instance starts with the compute card listed first (`cuda:0` computes, `cuda:1` stores, instance key `mcc-...`, the LTX-2.5 order), and `rowDevices` in `render/multicard-recipes.mjs` puts every loader on the matching device. The 2.1 multicard graph routes its conditioning through `OffloadFreeAfterEncode`, which frees the encoder from both cards before the DiT loads. `qwen-image-2.1` joins the families with a launchable image recipe (a 2048x2048 canvas cap, the family default), and `imagegen_placement: multicard` no longer warns for it. The int8 convrot row uses the same encoder loader and release, and its int8 DiT loads whole on `cuda:0`, where comfy_kitchen's int8 kernels run; no row is held back now (the hold mechanism stays in the code).
- **Why.** Under `--gpu-only` ComfyUI builds the whole text encoder on one card before the DisTorch2 allocation applies, so the stock loader ran out of memory 1.4 s in (14.10 GiB allocated). With the encoder fixed, a storage-first render then aborted at the first sampler step (`Fatal Python error: Aborted`, 406 s in). The 2.1 model calls comfy_kitchen fused kernels, which run on `cuda:0` only, and ComfyUI-MultiGPU CPU-staged tensors from `cuda:1` to `cuda:0` through host RAM (upstream issue 220). The row's old evidence line also called the encoder's share 13.3 GiB. That is the bf16 DiT file's size; the encoder is 16.33 GiB, and the row says so.
- **Check.** One real render on the 5070 Ti (compute) and a 5060 Ti (storage), with 0 GiB host RAM declared on the lease: 2048x2048, 40 steps, 280.0 s at 5.57 s per step.
  - The encoder placed in 7.3 s (`cuda:0` 8.33 GiB, `cuda:1` 8.00 GiB, 0 on the CPU). The release freed both cards in 0.8 s (14.48 and 14.80 GiB free).
  - The DiT was built empty and landed 8 GiB on `cuda:0` and 5.25 GiB on `cuda:1`. Peaks were 10.90 GiB on the compute card and 8.12 GiB on the storage card.
  - Host free memory dipped only while weights streamed to the cards (64.6 and 75.0 GiB, from 83.9) and held at 81 GiB through sampling.
  - No CPU-staging line appeared in the console.
  - The image was read back at full size: coherent, sharp, on the prompt.

  The int8 convrot row, run the same way (2026-10-20, 0 GiB host RAM declared): 2048x2048, 40 steps at 2.57 s per step, 179.9 s.
  - The encoder was placed `cuda:1,5gb;cuda:0,*` (`cuda:0` 11.36 GiB, `cuda:1` 4.97 GiB) and freed by `OffloadFreeAfterEncode` before the 6.76 GiB int8 DiT loaded whole on `cuda:0`.
  - Peaks were 12.27 GiB on the compute card (encoder phase; 9.04 GiB while sampling) and 5.84 GiB on the storage card (VAE decode). Host RAM only dipped while the encoder was staged.

  `node --test` on the render suite (2,272 tests, 0 failed), the pack's Python node tests, `go build ./...`, `go vet`, and the `mediacap`, `hostneed`, `config` and `pipeline` tests. Details: `docs/systems/media-generation.md`, "Card-only image and edit".

### Added - the card-only Wan 2.2 placement runs the Q8_0 GGUF experts, and the typed `video` door can choose it from config

- **What it does.** `--wan-placement multicard` (`render/wan-multicard.mjs`, `render/wf-wan22-i2v.mjs`) no longer refuses a `.gguf` expert. A Q8_0 expert (14.349 GiB each) loads through `UnetLoaderGGUFDisTorch2MultiGPU` with the same compute card and allocation string as the fp8 safetensors experts (`cuda:1,<resident>gb;cuda:0,*`), `virtual_vram_gb` 0, `eject_models` false and no `weight_dtype`; the donor is the storage card, never system RAM. The planner sizes a `*Q8_0.gguf` expert at 14.4 GiB in its resident-share check (13.4 for fp8), adds ComfyUI-GGUF to the launch's custom-node whitelist, and a kept ComfyUI launched without that folder is replaced (or refused when it is not the harness's own) instead of being reused. `--fast` and an unnamed expert (the builder's defaults are the Q4_K files) are still refused before anything starts. New config keys `videogen_placement` (`""`, `single`, `multicard`; an unknown value is a config error) and `videogen_wan_resident_gb` (0 = the runner's default), also `placement` / `wan_resident_gb` in a `videogen_families` entry: for the Wan 2.2 graph the `video` door then leases the box's two non-display cards as a set (the edit door's lease path), passes `--wan-placement multicard` and `--wan-resident-gb`, drops the single-card pin and dynamic VRAM, and declares the stage-rule host RAM (`hostneed.ForVideoCardOnly`; 0 GiB for a Q8_0 pair on two 15.9 GiB cards). A multicard binding that names no expert is refused before any lease.
- **Why.** The Q8_0 pair is the quality weight binding but fits no single 16 GB card beside the sampler, and the placement that spends a second card instead of host RAM only took the fp8 experts, so a Q8_0 box had to stream through host RAM. The typed `video` door had no multicard door, so a harness call ran single-card plus RAM whatever the runner could do.
- **Check.** The multicard builder test now asserts the GGUF loader node for a Q8_0 pair (class, compute device, allocation, no `weight_dtype`, `eject_models` false) and the planner test that a GGUF expert is accepted with ComfyUI-GGUF in the launch's packs; the single-placement golden is unchanged. The host-RAM figure and the config validation were read back from a real run of `hostneed.ForVideoCardOnly` and `config.Load`. One real render (2026-10-20) of the Q8_0 pair on a 300 W compute card and a 180 W storage card, both 15.9 GiB, under `gpu reserve --devices` with 0 GiB host RAM declared: 1280x720, 81 frames at 16 fps, 2 GiB of each expert resident, plain decode, 3,330.6 s from execution start to success; per-card peaks 10.40 GiB on the compute card and 13.01 GiB on the storage card (`nvidia-smi` at 1 s), the display card untouched. Host free physical RAM dipped for a few seconds while each expert streamed onto the cards and recovered at once; it held steady through sampling. The clip was inspected frame by frame: coherent motion, no jumps (largest scene-change score 0.09), no brightness flicker.

## [0.195.0] - 2026-10-20 - The Linux cage guards every thread and arm64 and reports AppArmor refusals, refusals name their rule, keyed ComfyUI instances get their own database

### Fixed - each keyed ComfyUI instance has its own database, so a second instance no longer waits 5 s on a locked file (register GPU-F8)

- **What it does.** A keyed instance now launches with `--database-url sqlite:///<comfy dir>/instances/<key>/comfyui.db`, beside its `output` and `temp` folders and inside neither. The default instance's argv is byte for byte what it was, and its own `--database-url` in `COMFY_EXTRA_ARGS` still passes through; a keyed instance drops one with a `COMFY-INSTANCE-WARN:` line, as it does a `--port`, `--output-directory` or `--temp-directory`. A running instance keeps the argv it started with and is still reused (the database flag is not an ownership criterion). There is no per-instance `--user-directory`: the flag requires the directory to exist already (ComfyUI exits at argument parsing otherwise), and the user directory also holds the settings, workflows and ComfyUI-Manager configuration that every instance should keep sharing; the database is the only process-exclusive file there.
- **Why.** ComfyUI's `--database-url` (`comfy/cli_args.py`: `type=str`, `default=None`, "Defaults to 'comfyui.db' in the effective user directory") left every instance on a box on one file, and `app/database/db.py` holds a process-exclusive file lock on it: every instance after the first waited 5 s at start, logged "Database is locked. Another ComfyUI process is already using this database." and ran without a database (with `--enable-assets` it would have exited). Only the asset system uses the database, so the lock had disabled no feature the harness uses; this removes the 5 s start-up wait and the error, and makes `--enable-assets` workable per instance.
- **Check.** Checked against ComfyUI's own argument parser and `init_db` in scratch folders (two keyed URLs came up in about 0.5 s each; one shared file made the second instance fail after 5 s), then live on one node: two keyed instances, the second started while the first was up. Under the previous argv the second logged "Database is locked"; under this one neither did, and each had its own `<comfy dir>/instances/<key>/comfyui.db`. The evidence, the user-directory decision and what to check are in `docs/systems/media-generation.md`.

### Fixed - the browse lane names the Allow prompt when a CDP handshake times out (register C-93)

- **What it does.** `setup/browse/runner.py` `_classify` treats a CDP WebSocket handshake that times out or is rejected with HTTP 403, or browser-harness's `permission-blocked`, as the browser's "Allow remote debugging" prompt waiting on the operator. The run ends `BROWSER_UNAVAILABLE` with a reason that names the prompt and the dedicated browser (`browse_cdp_url`) and keeps browser-harness's first clause as the evidence, instead of its hint about network policy and cloud browsers. A run pinned with `browse_cdp_url` gets a hedged reason (the endpoint did not finish the handshake; check that it is running and responsive; a browser that asks per connection is waiting on Allow), since a dedicated browser does not prompt. An unreachable endpoint, a hung `/json/version` probe, a refused handshake and a daemon that never came up keep their own text. Rerun `setup/browse/install.ps1` to get it.
- **Why.** The browser was up and waiting for a click an unattended run never gives, and the lane uses no cloud browser, so the old text sent the operator to the wrong place. `docs/systems/browse-lane.md`, the browse section of `docs/OPERATOR-GUIDE.md` and ADR 0060 (a dated amendment) now lead with the dedicated agent browser, describe the toggle as the attended alternative, and write down the outcomes: a named browser ends `BROWSER_UNAVAILABLE` after about 10 s, a `browse_cdp_url` pin gets the hedged reason, and a lane left to discovery has no handshake deadline, so an unanswered prompt ends `TIMEOUT` at `browse_timeout_sec` (behaviour unchanged, now documented).
- **Check.** One test drives `_classify` with the text browser-harness raises for a hung http:// pin, pinned and unpinned, and requires it to stay out of the Allow-prompt class.

### Fixed - the Linux cage no longer reports itself usable where AppArmor refuses its user namespace (register SF-46)

- **What it does.** `sandbox.Available()` now creates the cage's namespaces once per process, with the same attributes the cage uses, around a system `true`, and reports a refusal by name. Where `kernel.apparmor_restrict_unprivileged_userns=1` (the Ubuntu 24.04 default) refuses a user namespace to an unprofiled binary, the reason says so. The agent then logs `shell requested but OS sandbox unavailable (...) — NOT granted (fail-closed)` and advertises neither `run_shell` nor `run`, where before it logged `shell ON` and every caged call failed with `fork/exec ...: permission denied`.
- **Not changed.** Nothing ran uncaged before either: the cage failed closed. A host that should run caged commands needs an AppArmor profile that allows a user namespace for the harness binary, or the sysctl lowered; this change does neither.
- **Why.** The two sysctls `Available()` read were not the whole gate, so a model spent steps on tools that could not run, and the log said the cage was on.

### Security - the Linux cage guards the compat ABI on every thread, denies `pidfd_getfd`, lets node run, and guards arm64 (register SF-17, SF-44)

- **The architecture guard reaches every thread.** The guard that kills a foreign-arch syscall (i386 `int 0x80` on amd64) was installed on the installing thread only, while the deny list used TSYNC. The Go runtime may run the final exec on another thread, and the caged image then carried the deny list without the guard. Measured in WSL under a 24-way CPU load: 102 of 1500 i386 calls escaped the old cage, 0 of 1500 with the guard installed with TSYNC. A thread that cannot be synchronized now fails the install instead of passing silently.
- **`pidfd_getfd`** copies a file descriptor out of another process; it is now on the deny list. `pidfd_send_signal` stays allowed, because Go's `os` package signals children through it on the first child spawn, so denying it kills `go build` and `go test` in the cage. `memfd_create` stays allowed, because denying it buys no containment: Landlock grants execute wherever it grants read, so a caged command may already write a program into its scratch dir and run it, and an image started from a memfd inherits the same cage.
- **io_uring fails with EPERM instead of killing.** libuv probes `io_uring_setup` at startup, so the kill took node down with it: `node -e`, node file I/O and `npm --version` all died by SIGSYS in the cage. The ring stays unavailable, as Docker's default profile and `kernel.io_uring_disabled=2` keep it.
- **arm64.** The architecture guard allowed only the x86_64 audit arch, so on an arm64 node, where `Available()` reported the cage usable, every syscall of every caged command was killed. The guard now allows the native arch (x86_64 on amd64, aarch64 on arm64) and kills every other, which still closes the compat ABIs. `Available()` checks the arch first, so an architecture the cage cannot guard is refused on any host instead of caged wrongly. Every filtered name is in both the amd64 and arm64 syscall tables, since an unknown name fails the whole filter load.
- **Why.** A caged command could reach the deny list's blind spot through the compat ABI on a thread the guard missed, an arm64 node could not run anything caged, and node could not run caged at all.

### Security - a refused agent action says which rule refused it and what to do instead (register SF-25)

- **What it does.** A deny or an ask from the agent broker used to reach the model as one line, `NOT performed (deny): <reason>`, naming neither the rule that fired nor a way forward, so a model tended to retry the same action. `Policy.Explain` returns the same decision and reason as `Decide`, with the same single audit record, and adds the rule (a table rule as `<kind> <glob> [<severity>]`, or `built-in`) and a concrete next step. Every refusal from a tool's own broker call now returns three lines: the original first line, then `rule:` and `next:`. That covers the write, edit, delete, run, shell, fetch, search and browse tools, and browse's allowlist miss. The read floor keeps its `read refused:` first line and gains the same two lines. A line break inside a rule's reason is flattened, so the body stays three lines.
- **Still one line.** A fetch redirect to a host off the allowlist (it reaches the model as a failed fetch), the GitHub tools' egress refusals, and the URL checks the model can fix itself (scheme, port, embedded credentials).
- **The next step follows the cause first, then the kind.** The audit trail cannot be written: every action is refused alike, so the model is told to stop retrying and report it. An unattended ask: the step names an operator decision outside the run. A deny rule fired (the secret floor or the operator's table): leave the path as it is and do not put the same content under another name. The built-in floor or a capability the run lacks: an alternative for that kind of action. No next step offers an approval verb; the approval verb (S-23) is a separate decision.
- **Why.** A model that only reads "NOT performed" loops on the refused action or routes around a protection rule; naming the rule and the next step stops both.

## [0.194.0] - 2026-10-20 - New installs seed the 28 values five tiers' live nodes run, and ADR 0086 (an overdue lease's holder is asked to yield) is Accepted

### Changed - ADR 0086 is Accepted

- **What it does.** ADR 0086 (an overdue lease's holder is asked to yield, never taken from) moves from Proposed to Accepted, in its frontmatter and in the decisions index, with an acceptance section dated 2026-10-14. No code changes: the `gpu_on_overdue` key shipped in 0.186.0 and its behaviour is unchanged.
- **Why.** The operator accepted `request` on 2026-10-14 (ask the holder, never kill), and the record still read Proposed.

### Fixed - tier seeds now carry the 28 values five tiers' live nodes measurably run

- **What it does.** `setup/templates/profiles.json` gains or corrects 28 `config_seed` keys, so a NEW install of each tier seeds what the live nodes run. blackwell-3x16: the fp8mixed edit unet (was Q5_1), `inpaint_vae` builtin, the `wan22` entry in `videogen_families` (fp8_scaled native pair) and `videogen_upscale_model` 4x-UltraSharp. ampere-6: the animate, music, run-graph, video and voice scripts seeded blank, so a 6 GB card no longer advertises ComfyUI routes it cannot run. amd-gcn (17 keys): the audio.cpp binary moves to v0.9.1, the same five scripts go blank, and the z-image-turbo stable-diffusion.cpp image lane is seeded (engine, family, 8 steps, cfg 1, model, text encoder, VAE, Vulkan flags, `imagegen_timeout_sec` 1800). rockchip-rk3588: `compose_script` blank. ampere-8 `config_seed_ram_mid_high`: `gen_edit_script`. Paths use the seed's own `__OFFLOAD_HOME__` and `__EXE__` tokens. It changes only what a new install seeds and never touches an existing config. The tier pages under `docs/tiers/` are regenerated, and the 16 GB comfy-tier seed test now pins the fp8mixed edit unet for blackwell-3x16.
- **Not seeded.** The ampere-8 node also runs a wan22 video recipe, but the ampere-8 overlay keeps no video or music keys: the 2026-07-23 decision waits for an ampere-8 bake, `install-config-seed.test.ps1` pins it, and no ampere-8 Wan render is on record.
- **Why.** An audit of six live nodes' configs against their tiers' seeds found these keys measurably right on the node and missing or stale in the seed, so a fresh install would have started from a worse config than the node it was meant to reproduce.
- **Check.** `go run ./cmd/gentiers .` regenerated the pages; `go test` on the root package, `internal/tierseed` and `internal/config` passes, including `TestTierDocsAreCurrent` and the seed-rule tests; `setup/tests/install-config-seed.test.ps1` passes.

## [0.193.0] - 2026-10-19 - agent_delegate lint_only previews the acceptance lint and placement without running, and a multicard image call above the canvas cap is refused before the lease

### Changed - docs record LMCache PR #4253 as merged upstream, with the overlay still required

- **What it does.** `docs/systems/cache-server.md` (the overlay kit bullet, plus a new bullet on the upstream state) and `docs/OPERATOR-GUIDE.md` (the `--lmcache-overlay` flag row and the `SEAT_LMCACHE_PYTHONPATH` entry) described LMCache PR #4253, the fp8 / GDN store fix, as an open upstream change. They now state the upstream state read from the GitHub API on 2026-10-19: merged on 2026-09-28 (merge commit `1847435fa4`), contained in the v0.5.6rc5 tags (published 2026-10-12 and 2026-10-13, a release candidate, no final 0.5.6 seen), and issue #4247 closed. The overlay stays required until the seat runs an LMCache build that contains the merge, and the rules of the `--lmcache-overlay` flag are unchanged.
- **Why.** The pages gave no sign that the fix had merged, so a reader could not tell whether the overlay was still needed or when it would retire. The seat move that retires it is tracked elsewhere; this change only brings the description up to the upstream state and dates the reading.
- **Check.** One real run: `go run ./cmd/changelog check` prints `changelog: ok`, and the three changed places read back as written.

### Changed - gpu-lease doc carries its first measured working-set swing row

- **What it does.** The per-node working-set swing table in `docs/systems/gpu-lease.md` ("How the numbers get measured") had no
  row. It now has one, `measured 2026-10-11` on the reference 3-card box with n=30, taken from the 30 existing lane timelines of
  that day. The row is labelled lane-run swing, not interactive-use swing, and the headroom stays `8 (chosen)`.
- **Why.** The doc promised a measured swing per node before the 8 GiB headroom is revisited, and the data was already on disk
  but unentered. Entering it, with its limits stated, keeps the headroom claim honest: the figure bounds what a running lane
  moves, and the interactive figure is still owed.
- **Check.** Per run, over the lane's samples: system commit less the tree's private bytes moved a median of 9.9 GiB (0.5 to
  44.9) and available RAM plus the tree's working set 5.4 GiB (0.3 to 35.7), across 9,227 samples in 30 runs.

### Changed - the blackwell-3x16 and blackwell-2x16 tier pages state the card roles as they stand today

- **What it does.** The tier notes in `setup/templates/profiles.json`, and the pages `docs/tiers/blackwell-3x16.md` and `docs/tiers/blackwell-2x16.md` generated from them, now say that on the three-card composite the two-card tensor-parallel seat is the harness agent seat (agent-pool, 163,840 window) and the default, that the three-card pipeline-parallel seat is the most powerful configuration but is opencode-only and never named by the harness, and that the display card may carry leased work up to `gpu_display_cap_pct` of its VRAM (default 60, 0 closes it). They also say that the reference box enumerates the pair as devices 1 and 2 since the 2026-10-12 display move while the seed keeps its original indices. Prose only: no seeded device index, window, utilization or seat binding changed.
- **Why.** The pages predated the 2026-10-04 order and the display move, so a reader was told the pair was devices 0 and 2 with the display card at 1, and the display-card rule read as absolute.
- **Check.** The pages were regenerated with `go run ./cmd/gentiers .`, and `go test -run TestTierDocsAreCurrent .` passes on the result.

### Added - agent_delegate lint_only: the acceptance lint and the placement a contract would get, without running it

- **What it does.** `agent_delegate` takes an optional `lint_only: true`. The call runs intake and the acceptance lint
  as before, then returns before any dispatch, lease, queue or seat warm-up, and runs no model. Per subtask it answers
  `acceptance_lint` and a `placement` (`route`, `where`, `node`, `reason`) read from the same readings the joint deal
  takes before it deals (the lease file, the local seat's in-flight count, the run line and one health read per fleet
  node, bounded at 4 s), through the new `delegate.PlanPlacement`. Routes `spread` and `queue` answer `not_computed`.
  Documented in `docs/OPERATOR-GUIDE.md` and `docs/systems/mcp-server.md`; the tool description gains one sentence,
  pinned in `toolsprofile_keep.go`.
- **Why.** A caller learned that its acceptance was PARROT-PASSABLE or UNGROUNDED only by paying for the full run
  (register D-109).
- **Check.** The built binary as an MCP stdio server answered an `agent_delegate` call with `lint_only: true` and one
  trivial subtask in 68 ms on 2026-10-19: both lint findings, `placement.where: local` ("local idle"), no job id, no
  seat output.

### Changed - composite-tier citations in internal/delegate and internal/mcpserver point at ADR 0052

- **What it does.** 28 comments and strings that said "ADR 0039" for the composite tier now say "ADR 0052", including
  the `agent_run` and `offload_status` description sentences (and their pins in `toolsprofile_dropped_test.go`).
- **Why.** The composite tier was drafted as 0039 and recorded as 0052; 0039 is the held-card lease queue. The earlier
  sweep left these two packages to the tracks editing them. Mentions that mean the lease queue (ADR 0041, `gpuactivity`,
  `mediaremote`, `pipeline/mediamulticard.go`, the lease docs) are untouched. Comments and strings only.
- **Check.** `grep "ADR 0039" internal/delegate internal/mcpserver` finds nothing; the description-sentence gate tests pass.

### Fixed - doctor's tailnet-literal advice covers a node shared in from another tailnet

- **What it does.** The `lan ip:` row told the operator to use the MagicDNS name for every tailnet CGNAT literal. The row now
  names both ways out for a node shared in from another tailnet: list that tailnet's zone in `tailnet_suffixes` and use the
  node's full name, or keep the 100.x address. It stays informational and never changes doctor's exit code.
- **Why.** A node shared in from another tailnet has no dotless name on this one, and its full name sits under the other
  tailnet's zone, which the tailnet guard refuses unless `tailnet_suffixes` lists it. Following the old advice on a live
  delegator config dropped the node from every fleet lane (doctor printed the guard refusal and exited 1); the config was
  restored from its backup.
- **Check.** One real run: the patched binary's `doctor --config <live delegator config>` prints the new row and exits 0.

### Fixed - a multicard image call above the row's canvas cap is refused before any lease

- **What it does.** The typed generate_image door now holds a card-only (`imagegen_placement: multicard`) call to the image row's canvas cap before it takes the GPU lease. The Go copy of the row carries
  `MaxPixels` (1472700, read from the `maxPixels` field of `render/multicard-recipes.json`, pinned by `TestTheMulticardRowsAreTheRunnersRecipes`). A request whose width times height is above it, a default-size
  call (1328x1328, 1.76 MP) included, is answered with a refusal that names the cap, the asked size and the way out (a smaller width and height, or the single-card placement). The cap stays labelled chosen, not measured.
  `render/README.md` and `docs/systems/media-generation.md` now state the cap and both refusals (this one and the `COMFY-PLACEMENT-MISSING` one for a call with no placement).
- **Why.** The runner already refused such a canvas, but only after the harness had taken the lease on the pair and drained the seats, so a refused call still cost the pair a drain. The size is known at the door.
- **Check.** Build and vet of `internal/mediacap` and `internal/pipeline`, and the existing multicard and lane tests of both; the lane probe's own output showed the refusal text for a 1328x1328 request. No render was run. The batch door does not judge its jobs' sizes; the runner still refuses an over-cap job.

## [0.192.0] - 2026-10-19 - A reasoned local pin is bounded by the seat's line; offload_status publishes agent_slots

### Fixed - a reasoned local pin no longer queues without bound on the local seat

- **What it does.** A subtask pinned with `route=local` and a `pin_reason` joins the local seat's run-cap line only while the line is
  shallower than `fleet_max_queue_depth` (default twice `fleet_max_concurrent_jobs`, the bound every fleet node applies to its own
  backlog). Past that depth it defers at once as `capacity`, the pin still holds (it is never re-placed), and the reason names the
  line's depth, the fleet nodes with a free worker right now, and that a call without the pin (route spread) would use them.
  `offload_research` now refuses `privacy` and `locality` (its pages are public and travel inline), and the `operator` reason's text in
  both schemas says the human operator typed the placement, which a subagent, workflow stage or script never has.
- **`offload_status` publishes `fleet.agent_slots`** `{total, local, fleet}`: the local run cap plus every reachable agent node's
  `max_concurrent_jobs`, the most agent jobs the cluster runs at once, so a fan-out is cut to the cluster instead of to the task.
- **Why.** On 2026-10-19 a workflow's agents each pinned `offload_research` to the local seat under a claimed `operator` reason: 36 runs
  registered on one seat, 184 subtasks deferred `node_busy`, the median latency was the 600 s wall, and four fleet nodes had free
  workers. ADR 0078 made a reasonless pin a hint; a claimed reason still bought an unbounded line.
- **Check.** One real `offload_research` call pinned `route:"local", pin_reason:"operator"` against a full local line, read back:
  see the pull request. Details: ADR 0078, amendment 2026-10-19.

## [0.191.3] - 2026-10-19 - node-swap refuses a node it cannot see instead of rolling back against it, and the rendered WSL2 seat env exports HOUSE_KV_SPLIT=1

### Fixed - node-swap refuses a node it cannot see instead of rolling back against it

- **What.** On Windows, `node-swap` now lists a process on the target's file name even when CIM will not give it the process's path or command line, and marks it unreadable. A swap that stops and restarts the node refuses on such a process with the step `process-access`. It names the pid and says to run the swap at the node's elevation. The refusal comes before anything is hashed or touched, on a dry run as on a real one. A restart that starts the node at another elevation than the swap now fails verification with a message that names the unreadable pid, instead of "no process appeared".
- **Why.** A fleet node restarted over `ssh localhost` runs elevated in session 0. An unelevated swap read its CIM row with an empty path and command line and filtered it out. On 2026-10-19 such a swap found no node to stop. It installed the new exe, and the restart script replaced the node. The swap then saw no new node within 2 minutes and rolled back against the running node; the rollback failed only because that node locked the new exe. The dry run before it had reported OK.
- **Check.** On that node, the branch's `node-swap --dry-run` refused unelevated (`process-access`, naming the running node's pid) and passed through `ssh localhost` (verify-hash, wait-idle, dry-run ok). One test (`TestSwapRefusesANodeItCannotRead`) drives `Run` with an unreadable holder and checks that nothing was touched.
- **Docs.** `docs/systems/node-swap.md` covers the step and the pitfall.

### Changed - the rendered WSL2 seat env exports HOUSE_KV_SPLIT=1

- **What.** `setup/templates/vllm-seat/windows-wsl/seat.env` now carries `export HOUSE_KV_SPLIT=1`, with a comment that says what it does. The vLLM patches README and the operator guide no longer tell the operator to add the line after rendering.
- **Why.** A WSL2 seat on vLLM 0.29 or later dies at start unless the house KV-split patch is applied and this variable is set. The renderer did not write it, so every rendered seat needed a hand edit. An unpatched vLLM never reads the variable, so the line is safe on any version.
- **Check.** The rendered template contains the export, and `seat_fg.sh` sources the env file, so the variable reaches vLLM the same way `VLLM_EXECUTE_MODEL_TIMEOUT_SECONDS` does. The production pair seat has run with the same line since 2026-10-18.

## [0.191.2] - 2026-10-19 - the vLLM seat kit builds a WSL2 seat on vLLM 0.32 and LMCache 0.5.6, and the nightly offload-dream run finishes

### Added - the vLLM seat kit can build a WSL2 seat on vLLM 0.32 and LMCache 0.5.6

- **What.**
  - `setup/templates/vllm-seat/vllm-patches/house-kv-split-0.32.0.patch` (HOUSE-KV-SPLIT) and its README. With `HOUSE_KV_SPLIT=1` in the seat env, a worker's KV cache is allocated as one buffer per region instead of one buffer for the whole pool. The byte layout is the same.
  - `setup/templates/vllm-seat/lmcache-patches/wsl2-0.5.6/07-house-wsl2-no-direct-copy.diff`. It turns off LMCache 0.5.6's copy-engine direct path.
  - `repatch-lmcache-overlay.sh` now checks the marker of each patch file present in the set, and reads the new `no_direct_copy` marker from the source. It used to demand the 01 and 02 markers whatever the set held, so it could not build any set without them.
  - The operator guide and the LMCache patches README document both fixes. `.gitattributes` keeps the new patch directory LF.
- **Why.** A seat on WSL2 fails twice on these versions.
  - **At start.** vLLM 0.29 and later back the KV cache with one allocation, which WSL2 will not export through CUDA IPC (`dxgkio_make_resident: Ioctl failed: -12`).
  - **On LMCache's first store.** The direct path (LMCache PR #5308) hands the pinned pool's host addresses to the copy engine. On WSL2, `cudaDevAttrCanUseHostPointerForRegisteredMem` is 0 on every device, and `batch_memcpy_supported()` checks that attribute only on ROCm. The MP server then logs an illegal memory access, and requests hang.
  - **In the old builder.** The shipped 0.5.5 set does not build on 0.5.6: patch 01 (#4253) is upstream there under other names, and it neither applies nor reverse-applies. So the kit could not reproduce a working 0.5.6 seat.
- **Check.**
  - **A tp2 seat** (two 16 GB Blackwell cards, fp8 KV, a GDN hybrid, a 163,840-token window) ran on vLLM 0.32.0 and LMCache 0.5.6 with both fixes:
    - 16 KV regions of 217.4 MiB per rank, 0 new `make_resident` failures, a 209,597-token pool;
    - a 23,764-token needle served from the L2 store after eviction (23,520 external hit tokens, TTFT 3.0 s against 24.1 s cold) and again after a full restart;
    - tool calls and structured output ok;
    - 0 illegal-access lines, then the same in production behind the harness after one `agent_run`.
  - **The builder, run on the node:**
    - it built the `wsl2-0.5.6` set against LMCache 0.5.6 (1 patch applied, `no_direct_copy=True`, rc 0);
    - it still builds the default set against LMCache 0.5.5 as before (5 patches applied, the same patch hashes, smoke 99 passed and 0 failed, rc 0).
  - **The vLLM patch** applies forward to a pristine 0.32.0 `vllm/v1/worker/utils.py` and gives the patched file's exact hash.
- **Not in this change.**
  - The renderer does not emit `HOUSE_KV_SPLIT=1` yet; the operator adds it after rendering.
  - Patches 02 and 04 (pipeline-parallel layouts) are not ported to 0.5.6, so a pipeline seat stays on a 0.5.5 overlay.

### Fixed - the nightly offload-dream run finishes, and adopts into the files the harness reads

- **What.** `scripts/offload-dream.ps1` changes in two ways.
  - It asks the binary where each file lives (`local-offload data status --json`) instead of assuming `%USERPROFILE%\.local-offload`. Its ledger check and the five files it adopts into (`thresholds_path`, `tier_overrides_path`, `router_weights_path`, `confhead_path`, `confhead_thresholds_path`) are the paths the harness reads. Staging, backups, the proposal and the log go under the configured `home`.
  - Passing `-DataDir` still points the whole run at that folder. A binary without `data status` keeps the old default.
  - Every call to the binary now goes through one helper that keeps stderr apart from stdout.
- **Why.** Two defects.
  - Under Windows PowerShell 5.1 with `$ErrorActionPreference = 'Stop'`, a stderr line from a native command ends the script. `confhead-calibrate` exits 0 but prints a note on stderr about the test traffic it left out, so on a node with such traffic the run stopped there with exit 1, before `optimize` and before any adoption. The fleet node that showed it had stopped at that step on every run in its log.
  - A node that moves its data off C: by setting `home` would have had its nightly thresholds written beside a tree the harness no longer reads.
- **Check.** The script ran under Windows PowerShell 5.1 on a fleet node whose home had just moved to its data drive, with `-DryRun`.
  - It exited 0 and ran every stage through `confhead-eval`, whose JSON parsed.
  - It named the data-drive paths as the adoption targets.
  - It wrote its staging, backup, proposal and log there and nothing under the old home.

## [0.191.1] - 2026-10-18 - a vLLM seat on WSL2 no longer holds its checkpoint twice in host RAM, and ADR 0090's pending rows are settled

### Changed - ADR 0090's pending rows are settled

- **What.** Section 4 of ADR 0090 (capability review 2026-10) gives a terminal state to every row that was waiting on a gate verdict:
  - the Headroom offload rungs are PARKED (merged, default off, not measured);
  - the CLM paper is DECLINED as measured with no need (the ladder fired on 0 of 5 recorded agent runs in the registered window; no run evicted anything);
  - GitSwarm is DECLINED as replicated and measured with no gain;
  - the acceptance-hygiene ADR is DECLINED.

  ADR numbers 0092 and 0093 are not used.
- **Why.** Since 2026-10-18 a model or loop is measured only on the operator's order, with one run, so no further pre-registered A/B will settle these rows.

### Fixed - a vLLM seat on WSL2 no longer holds its checkpoint twice in host RAM

- **What.** `setup/templates/vllm-seat/seat_fg.sh` starts a watcher before it becomes `vllm serve`. On WSL2 only, once the engine answers `/health` the watcher drops the guest's clean page cache, and it drops it again whenever the cache passes `SEAT_CACHE_CAP_GIB` (default 4), until the engine exits. Each drop logs `seat_fg: page cache dropped (A GiB -> B GiB; cap C GiB)` to the seat log. Native Linux is unchanged: there, page cache is reclaimable kernel memory, not host commit.
- **Why.** vLLM reads the checkpoint through the page cache and keeps none of it mapped once the weights are on the cards. On WSL2 that cache is VM memory, which the host cannot take back until the guest frees it. On a 128 GiB WSL2 box, loading the INT4 27B pair seat moved host commit from 76.6 to 150 of 171.7 GiB, and 23 GiB of that was page cache. Over hours of long-context work the same growth reached 168 GiB, which pushes the host into its page file (register B-56). The operator rule is no swapping and no out-of-memory.
- **Operator step on a WSL2 seat box.** In `.wslconfig`, set `swap=0`, and set `autoMemoryReclaim=dropCache` instead of `gradual`. Both take effect at the next `wsl --shutdown`; `swapoff -a` inside the distro turns swap off at once.
- **Check.** The seat was installed on the 3-card reference box and loaded through its normal launcher with one request. The seat log printed `page cache dropped (23 GiB -> 1 GiB; cap 4 GiB)`. Host commit went from 149.7 to 128.0 GiB, the VM from 68.7 to 46.8 GiB, and available physical memory from 31 to 51 GiB, with the seat still answering.

## [0.191.0] - 2026-10-18 - the hosted NVIDIA client dials public addresses only, nodes publish their GPU power-profile state, a node shared in by another account takes public-data work only, the vLLM seat logs its host memory and doctor flags an undeclared one, and the doc-wording tests are gone

### Removed - tests that only checked the wording of docs

- **What.** Ten root-package test files that asserted sentences, links and claims in Markdown docs are deleted: `delegation_contract_docs`, `dispatch_log_contract_docs`, `docs_lint`, `fleet_door_claims_lint`, `fleet_ingress_docs`, `gpu_ram_docs`, `review_policy_docs`, `run_template_docs`, `self_improvement_docs` and `upgrade_note` (`_test.go`). They tested no behaviour, and every doc edit had to keep them green. `AGENTS.md` no longer points at the docs lint.
- **Why.** The testing rule of 2026-10-18 (`AGENTS.md`): CI as it stands is the gate, and tests that pin wording are cut. Tests of behaviour, the identity and leak scans, the changelog fragment check, the tier layer-set and generated-tier-docs checks and `fence_cost_docs` (its helper is shared) stay.
- **Check.** `go vet .` compiles the root package without the deleted files.

### Added - /fleet/health and offload_status say whether a node's boot-time GPU power profile took

- **What it does.** `/fleet/health` carries a `power_profile` block, `{"state": "ok"|"skipped"|"unknown", "reason", "limit_w", "clock_lock", "applied_at"}`, built from the same state record and the same judgement as the `power:` row of `doctor` (`LOCAL_OFFLOAD_POWER_PROFILE_STATE` names the file). `ok` is a whole apply since this boot began (the row's OK); `skipped` is any apply that did not take or took in part (the row's WARN: no apply this boot, a dry run, a refusal, a failure, an empty plan, the tool's crash guard, a step or lever short of the plan, a driver that differs from the profile's stamp); `unknown` is everything the row calls SKIP or UNKNOWN. `reason` is one short token, never free text and never a path (`no_state`, `unreadable`, `bad_state`, `bad_schema`, `not_due`, `boot_unknown`, `stale_boot`, `partial`, `dry_run`, `unrecognised`, or the applier's own outcome word such as `cookie_blocked`). `limit_w` is the driver's power limit of each card as the record read it at the end of the run, and `clock_lock` is true when a clock-lock step returned success; both are published only when the state is `ok`, so a skipped run never advertises a limit it did not set. `applied_at` is the record's own time in UTC.
- **In offload_status.** Each node of the `fleet` block gains `power_profile` (`ok`, `skipped` or `unknown`), and `power_profile_reason` when the reason is news (not for an `ok` node and not for `no_state`). The brief form carries both, because it carries the whole fleet block. A node one release behind publishes no `power_profile`, and the key is then absent: unknown, never "no profile". Placement never reads it.
- **A node with nothing to report is not in trouble.** A node with no state file, or no setting (a Linux node with no boot-apply tool), publishes `{"state": "unknown", "reason": "no_state"}`: an answer, not an error, and `offload_status` shows a bare `unknown` for it. One stricter case than the row: a whole apply on a platform that cannot say when the box booted is `unknown` (`boot_unknown`), because the field claims "applied at boot".
- **One judgement, two surfaces.** The doctor row was split into `readPowerProfile` (the judgement) and the printer, so the row and the health field cannot disagree; the row's wording is unchanged. The record's `boards` and `steps` are read leniently, so an unexpected shape costs `limit_w` or `clock_lock` and never the verdict. The clock lock is matched in the step's description and only that fact leaves the node; the record's host, path, detail and step text are never published. `fleet-serve` reads the file at most once every 30 seconds. Like the row, it reads the record, not the card: a limit changed after the apply still reads `ok`.
- **Why.** A card that ran at stock limits for days looked fine on every row of the fleet view (register A-103). The doctor row only helped on the box you ran it on; this puts the answer on every node's roster entry.
- **Check.** `go build ./...` and `go vet` on the root package and `internal/fleetnode`, `internal/delegate`, `internal/mcpserver`; no tests added. One real run with the built binary: `doctor` against 20 sample state records, old binary and new, printed the same `power:` row for every one; `fleet-serve` on loopback with an isolated config and state published the expected `power_profile` for nine scenarios (a whole apply, with `limit_w` and `clock_lock`; a stale boot; the crash guard; a partial apply; an unknown schema; hostile outcome text; odd `boards`/`steps` shapes; a missing file; no setting); the MCP server's `offload_status`, brief and fleet, showed `skipped` with `cookie_blocked`, `ok` and a bare `unknown` for three such nodes.
- **Docs.** `docs/FLEET-NODE.md` (the field table), `docs/systems/fleet-node.md` and the power paragraph of `docs/OPERATOR-GUIDE.md`.

### Added - `delegate_remote_classes`: a node shared in by another account takes public-data work only (register SF-40)

- **What it does.** A new config key beside `delegate_remotes`, `delegate_remote_classes: {"<base url>": "public"}`, declares a fleet node whose admin is not the operator. A node that is not listed is `private-ok`, so a config without the key places exactly as before. A node declared `public` is placed public-data work only: the page digests `offload_research` builds from the public web (the guarded fetcher refuses tailnet, private and loopback hosts) and the `fleet-smoke` probe. Every other contract is ineligible for it, decided in `eligibilityVerdict` right after the agent-lane check, so the idle-local shortcut, the joint auto/remote deal, the spread deal, the capacity wait, a retry and a replacement all skip the node whatever its capacity. The discriminator is the contract's door, which each surface stamps itself after intake (`agent_delegate` writes its own name, research stamps after prepare, the CLI verbs stamp theirs), so a caller cannot claim `offload_research` from a subtask. It is deliberately stricter than "carries a context document": by placement time `context_paths` are already inlined as documents, and a goal typed into `agent_delegate` can quote a plan as easily as a file does, so a goal-only contract is private too. A contract pinned `route: "remote"` with only public nodes eligible defers (`defer_class: contract`, not a broken stack) with a reason that names `delegate_remote_classes` and the two ways out, and the exclusion is recorded in the placement reason (`<node>: private (...)`, a new word in the per-node verdict line; the spread deal appends `excluded by data class`). `route: "queue"` is checked at `fleet_queue_holder`, the one node it submits to.
- **Why.** One fleet node is shared into the operator's tailnet by a third-party account and its admin is not the operator. `agent_delegate` could place any contract there, and on 2026-09-27 a private handoff plan went out as a context document.
- **Fail-closed.** A value other than `public` or `private-ok`, and a key that is not a `delegate_remotes` entry (case and a trailing slash ignored), fail the config load by name, because a typo would otherwise read as `private-ok`. On a hand-built config a listed node with any value but `private-ok` reads as public. The class is stamped from the config in `probeRemotes`, never from the node's health. Read once per process, like `delegate_remotes`: restart the MCP server after changing it.
- **Not covered.** The single-shot lanes (text, vision, speech, media, accelerator) choose a node through `rosterprobe`, not this gate, and `route: "queue"` cannot see which node later claims a job.
- **Check.** `go build ./...` and `go vet` on `internal/config`, `internal/delegate` and `internal/mcpserver`. One real run of the built binary against a local stand-in node declared `public`: a private `delegate` contract pinned `--route remote --pin-reason operator` deferred (`contract`) with the rule's sentence and `<node>: private (...)` in the placement, and the stand-in saw no request; the unpinned hint fell back to the local seat with the same exclusion in its placement. A misspelled value and a key outside `delegate_remotes` each failed validation naming the key. Docs: `docs/OPERATOR-GUIDE.md` (config table and the `agent_delegate` section), `docs/systems/fleet-node.md`, `docs/systems/mcp-server.md`; `config.example.json` regenerated.

### Added - the vLLM seat's host RAM is logged at every start, and doctor warns while it is undeclared

- **What.** `setup/templates/vllm-seat/seat_fg.sh` logs one line to the seat log just before it becomes `vllm serve`, for example `seat_fg: host rss 9.3 GiB (L1 8 GiB) ...`: the resident set of the LMCache MP server unit and its children (the pinned L1 staging buffer plus about 1.1 GiB of process overhead). `doctor` gets a `seat ram:` row on a box that runs a vLLM seat (`vllm_seats`, or the tier table's vLLM seat as `agent_model`): WARN while `agent_seat_host_ram_gib` is unset, OK once it is declared. It is informational and never changes doctor's exit code. The `agent_seat_host_ram_gib` docs (`docs/systems/gpu-lease.md`, `docs/systems/cache-server.md`, the config field comment) say where the figure comes from.
- **Why.** The seat's host memory (the VM that carries it, the staging buffer, the process overhead) was declared nowhere and bounded by nothing; on 2026-10-18 a host's commit reached 168 of 171.7 GiB. The warm-back of a seat a lease unloaded is admitted against `agent_seat_host_ram_gib`, and unset it is a chosen 21 GiB, not a measurement.
- **Limits.** The launcher `exec`s into `vllm serve`, so nothing of it survives to log later, and the line carries the MP server's share only (the engine is not loaded yet); no loop or sampler was added. The doctor row compares nothing with a live reading: the seat's memory is read inside its own distro and the harness holds no cheap read of it.
- **Check.** The new block ran against a stand-in process in a Linux distro and summed the stand-in's resident set (0.3 GiB for 317,652 KiB); `local-offload doctor` printed the WARN row for a config with `vllm_seats` and no `agent_seat_host_ram_gib`, the OK row with `agent_seat_host_ram_gib: 24`, and no row without a vLLM seat; `go build ./...` and `go vet .` pass.

### Fixed - the hosted NVIDIA client dials public addresses only

- **What.** `nimclient.New` routes a hosted NVIDIA base (`IsHostedNVIDIA`: https, `api.nvidia.com` or a subdomain) through `netguard.PublicTransport`, so the connection that carries the NVIDIA key can only reach a public address. Self-hosted NIM bases on the LAN or the tailnet keep the plain transport and stay keyless.
- **Why.** Register SF-01: the key was bound to the hosted host name in 0.156.1, but a DNS answer for that name that pointed at a private, loopback or tailnet address would still have been dialled with the key attached. The base allowlist (S-30) narrowed this; the dial gate closes it.

## [0.190.0] - 2026-10-18 - offload_run_template runs ComfyUI workflow templates behind a licence gate, an optional evidence-preserving reducer for build and test results, the vLLM seat picks the faster store path and one rendered stub serves every Windows seat, and changes carry no new tests

### Added - two contract pages (the `delegate --contract` file, the dispatch log), stale vLLM debt reasons corrected, a labelled-agent-seat gate (A-20), and an `install render` refusal of a llama.cpp 9B agent seat on ampere-16 (A-40)

- **`docs/systems/delegate-contract-file.md` (register D-70).** The file `local-offload delegate --contract` reads is a bare subtask
  object or an array of at most 8, never the `{"subtasks": [...]}` wrapper the MCP tool takes. A wrapper file does not fail to parse:
  unknown fields are ignored, so it becomes one subtask with a blank goal and intake refuses it with `goal is required`. The page also
  maps the tool's call-level arguments to the flags that carry them, and records the seat id rule behind three failed launches:
  `agent_model` must equal an id the endpoint's `/v1/models` publishes, or every subtask comes back deferred as `infrastructure`
  (counted in `lost_to_stack`) while the contract itself is fine. Held by `TestDelegateContractFilePageNamesWhatTheCLIReads` (the page
  names every field of the `--contract` help's own `(fields: ...)` list) and `TestContractFileWrapperIsNotUnwrapped` (the wrapper trap,
  against the real parser and intake).
- **`docs/systems/dispatch-log.md` (register D-74).** `state/dispatch-log.jsonl` is written by two harnesses (the Claude Code hooks, which
  also rotate it at 1 MiB, and the opencode plugin, append-only, tagged `"harness":"opencode"`) and read by one scoreboard that divides by
  `readonly_spawn` and checks a `session` heartbeat. The page lists every event with its writer, fields and reader, and names the rows a
  rewrite of either writer must keep emitting. `TestDispatchLogContractPageNamesEveryEventTheWritersEmit` reads the `DispatchEvent`
  type in `integrations/opencode/src/instrument.ts` and fails when the page leaves out an event the plugin may write;
  `TestDispatchLogContractIsLinkedFromItsWriters` holds the links from `instrument.ts`, `opencode-integration.md` and `docs/README.md`.
- **vLLM coverage debt reasons (register A-07, coverage).** Four `vllmSeatDebt` reasons were stale: ampere-8 said "9B w4a16 arm never
  run" and blackwell-8 "vLLM arm never measured" although both profiles record that vLLM is not a path for the 9B on 8 GB (the W4A16
  weights alone are 7.51 to 9.35 GiB), and amd-gcn and cpu said nothing of the 2026-09-20 vLLM-CPU run (Qwen3.5-4B bf16 only, 3.1 tok/s
  against 9.27 for llama.cpp CPU, not seated). `TestVLLMDebtReasonsAreCurrent` ties each debt reason to its own profile's recorded
  measurement, so the next one cannot go stale unnoticed.
- **Agent seats are measured or labelled (register A-20).** `TestEveryTierIsMeasuredOrLabelledProjectedForItsAgentSeat` makes every tier
  either MEASURED or carry a PROJECTED label naming the seat it seeds; a projected seed that ends up with a seat a measurement failed
  (the 26B that scored 1/8 on the A2, offload-e4b that failed on amd-gcn) must record the failure. It does not decide whether the A2
  finding generalises to other card sizes; it makes the open question countable. No profile changed.
- **`install render` refuses a llama.cpp 9B agent seat on ampere-16 (register A-40).** The prohibition was measured (the 9B under llama.cpp
  fails on the A2, under vLLM it only ties the 4B) and recorded, never gated. `renderGate` now reads the rendered models and refuses a
  `mimo-9b-agent` or `qwen3.5-9b-agent` entry for that tier, naming the tier and the register row. The 8 GB tiers, which ship those entries, are
  untouched (`TestRenderGateLeavesTheNineBSeatsOfTheEightGBTiersAlone`).
- **Red-first.** Every test above was committed before its page or fix and failed on the unmodified tree: the two page tests on the missing
  pages, `TestVLLMDebtReasonsAreCurrent` on the four stale reasons, `TestAgentSeatLabelCheckRefusesEachDefect` on the empty gate, and
  `TestRenderGateRefusesALlamaCppNineBAgentSeatOnAmpere16` on "the write gate passed it".
- **Not done here.** A-86 (an `audit-yaml` check that residents and singles sit on the intended cards) needs a machine-readable layout
  declaration and the layout it would protect moved when the display card changed, so it waits for that declaration.

### Changed - docs: new changes carry no new tests, CI as it stands is the gate and one real run is the check

- **The rule.** `AGENTS.md` now carries a "Testing rule" (the maintainer's order of 2026-10-18): a change adds no new tests; CI is the gate and no full-suite, multi-host or remote-gate run is made beyond it; the check is one real run of the change, read back; review is at most one pass and only for credentials/security or data loss; a test a change turns red is fixed or deleted, never replaced.
- **What was rewritten to match.** `CONTRIBUTING.md` (build and check, the testing rule, the pull request list), `CLAUDE.md`, `README.md`, `docs/README.md`, `docs/STYLE.md`, the system and flow doc templates, `changes/README.md`, the invariant I5 row of `docs/systems/security.md`, the OpenSpec config, schema and page, and one line of the operator guide. The five older implementation plans carry a one-line pointer saying their test, red-first, mutation and review steps are superseded.
- **What did not change.** No test, script or CI file is edited or deleted here; the maintainer prunes them in a separate change. The leak gate, the identity scrub and the other security guards stay.

### Added - an optional evidence-preserving reducer for the agent's build and test results, default off

- **What it does.** With the config key `agent_evidence_reducer` set, a `run` or `run_shell` result that is a build or test
  invocation and is 4 KiB to 64 KiB is no longer carried into the transcript whole. The cascade seat the agent's own offload
  tools already use (`Build`'s `Offload`: the recordless offload, one named tier, the `extract` task, no new client and no ledger
  row) is asked for at most five claims, each with a `claim` and a one-line `quote`. Every quote is looked up in the output with
  `quotecheck.Locate`, the lookup behind the research digest's quote check (the output's bytes first, then case, spacing, quote
  marks and punctuation set aside, publishing the output's own span), and the transcript keeps a receipt in place of the log: an opening
  line `[evidence-receipt: original N chars, M lines; ...]`, the tool's `exit=` line copied by code and never written by the
  seat, each claim over its verified quote, and a closing line saying the rest is not kept and the command can be run again.
  Unset, the key is off and the loop is byte-identical to before.
- **When the raw output is kept, unchanged.** Output under 4 KiB or over 64 KiB; output with no `exit=` first line; any tool that
  is not `run` or `run_shell`; a command the producer gate (the log-collapse rung's `logsCallIsBuild`) does not read as a build or
  test invocation, which is what bypasses reads and searches (`read_file`, `search_files`, `list_dir`, `grep`, `cat`, `sed -n`,
  `git grep`, a chained command, a fetch, an unknown tool: the agent needs their exact text); a call that did not run or
  errored; a seat error, timeout (60 s), deferral or panic; an answer that is not the requested JSON, has no claims or more than
  eight; a claim with no text or a quote that is not one line of 8 to 200 characters; any quote that is not in the output as one contiguous span, an elided `first ... last` quote
  included (all or nothing); output the corpus vet's table says looks like a credential or an email address, checked before the seat is shown
  anything, and the receipt checked again; a receipt that is not strictly shorter than the output. A claim is collapsed to one line,
  so a seat cannot forge a receipt line (an exit status, a disclosure line) from inside a claim.
- **The credential check reuses an existing detector and moves it.** The only credential-shape detector in the tree was the
  compaction-eval corpus vet's class table (`piiPatterns`, `PIIClasses` in `internal/compeval`), and `internal/compeval` imports
  `internal/agent`, so the agent could not call it. The table and the question "which classes match this text" move, unchanged
  (same six classes, order and expressions), to the new `internal/piishape` (`Classes`, `Matching`). `compeval` derives its
  `piiPatterns` from it, `PIIClasses` delegates to `Matching`, and `VetPII`, the redactor and the residual gate behave as before
  (a test pins that the two tables are one). The reducer calls `piishape.Matching`. It flags an email address, so a log that prints
  one stays raw. The table was widened in the same change (next bullet).
- **The credential table is widened for both users.** `api-key-assignment` now also matches a key word that follows an underscore
  or other non-word character and may be followed by `access`/`key`/`secret`/`token` parts (`GITHUB_TOKEN=`, `OPENAI_API_KEY=`,
  `DB_PASSWORD=`, `AWS_SECRET_ACCESS_KEY=`), with the 12-character value floor kept; two classes are appended after the existing six,
  `provider-key` (bare `sk-` followed by 20 or more letters and digits, or `sk-proj-`, `sk-ant-`, `sk-svcacct-`, `sk-admin-` followed by 20
  or more key characters) and `jwt` (three base64url segments of 8 or more characters, the first starting `eyJ`). The corpus vet and the
  harvest redactor, which derive from the table, refuse and redact the same shapes. Settings and prose stay clean (`MAX_TOKENS=4096`,
  `token_count: 12`, "the password field is required", a git sha, a UUID, a base64 blob, `sk-learn`, `/tmp/secret_dir`), pinned by
  tests. Still not covered (stated, not detected): a camel-case name (`githubToken=`), a key name the table does not hold
  (`dbpassword=`, `sid=`), a command-line flag with a space (`--token value`, `curl -u user:pass`),
  URL userinfo (`scheme://user:pass@host`), an authorization scheme other than Bearer and Basic, a provider prefix the table does not list
  (`sk_live_`, `xoxb-`), an unsigned JWT, a high-entropy string with no key name or known prefix, a value that starts with `/`,
  `.`, `[` or `]`, the part of a value after a backslash inside it, an unquoted value after `:=`, `==` or `=>`, a value passed apart
  from its name (`fmt.Sprintf("password=%s", v)`), and a terminal control sequence other than escape, bracket, parameters and a letter.
- **A credential value is matched and redacted whole.** The first widening stopped a value at the first `.`, `/`, `+`, `=`, `@`, `~`
  or `:`, so the compaction-eval harvest redactor, which derives from the table, wrote `access_token=<jwt>` out as the key name, a
  placeholder and the JWT's payload and signature, `AWS_SECRET_ACCESS_KEY=<key>` with everything after its first slash, and a
  bearer value with a `/` or `+` the same way, and the residual gate saw nothing because a tail matches no class. The value of
  `api-key-assignment` and `bearer-token` now runs to the next whitespace, quote, comma, semicolon, ampersand or backslash (12 or more
  characters, 16 for a bearer token; a bearer value starts with a letter, digit, underscore or hyphen, an assignment value with any
  character except those and `/`, `.`, `[`, `]`, after an optional quote), so a value such as `ab/cdef...` or `!cdef...` after a secret name is recognised too, and
  the redactor replaces the value as a whole (the key name stays, as for every class). A value that starts with `/` or `.` (a path
  after `token_store=`) is not read as a secret; a relative path that starts with a letter is, the safe direction. Across the 3,959
  tracked files (3,736 read as text) the two classes matched 16 times before and 44 now (assignment 9 to 37, bearer 7 to 7); every new match is source
  code or a test that assigns something to a name containing `token` (a local variable or struct field whose name contains `token`) or a redaction
  test's own fixture, none in a corpus or testdata file.
- **The redactor substitutes the email class last.** An address-shaped piece inside an assignment's value used to be
  replaced first, leaving a placeholder where the credential class needs the value to start. The vet table keeps its order.
- **The residual gate is stronger than the vet.** `Redactor.Residual` (the trace harvest's and the trace corpus verb's exit gate)
  reports the vet classes that still match and `value-tail` when 12 or more consecutive bytes of any credential value the redactor
  replaced (assignment, bearer, bare provider keys, JWT; not email or the PEM header, whose pieces are ordinary text elsewhere)
  are still in the text. With whole-value replacement a tail cannot occur, which a 400-value property test pins, so the check is a
  second wall against the next widening that stops short; a mention of a replaced secret elsewhere in the same corpus, or ordinary code
  that reuses a piece of a value taken from `token = f(x)`, leaves that one trace out of the harvest with a note (the others are
  kept), the safe direction. In the trace corpus verb the same gate refuses the harvest.
- **A value stops at a backslash.** Tool-call arguments are JSON text. A value class that ran through a backslash took the closing
  quote or the next escaped command with it, so a redacted `Args` was no longer valid JSON and replay code that parses it lost the
  call (`export TOKEN=<value>\nls` became `export <placeholder> -la`). The value now ends at a backslash and may start with a
  quote or a JSON-escaped quote (with any number of backslashes in front of it, see below), and tests pin that the redacted `Args`
  stay valid JSON with the text after the value intact. A
  secret that itself holds a backslash leaves the part after it, which the limits above name.
- **A value may start with a symbol.** `DB_PASSWORD=!...`, `password: $...`, `secret=#...` and `token=(...` were neither
  redacted nor seen by the vet, because the value had to start with a letter, digit, underscore or hyphen. A value that starts with
  `/`, `.`, `[` or `]` is still not read as a secret (a path after a key name, an earlier placeholder).
- **A key word right after a JSON escape is recognised.** Tool-call arguments and JSON tool output are JSON text, so the newline
  before a line that starts with `PASSWORD=` is a backslash and an `n`, and a word boundary does not see one between them. Every
  class that starts with a word (assignment, bearer, AWS, GitHub, provider key, JWT) therefore missed a secret at the start of a
  line in an escaped write_file body or a heredoc: the redactor returned the Args unchanged, the residual gate and the corpus vet
  reported nothing, and the harvest wrote the password to the corpus. The classes now also accept a JSON escape (backslash and
  `n`, `r`, `t`, `b` or `f`, or backslash-`u` and four hex digits) in front of the first word, and the email class may start with one,
  so `\nbob@example.com` no longer loses the `n`. The match then carries the escape, so the redactor keeps the escape and puts the
  placeholder after it: redacted Args stay valid JSON and the lines around the secret are intact (pinned by a test that decodes
  the redacted Args and compares the lines, and by a harvest test through `HarvestTraces` and `WriteCorpus`). The reducer, which
  sees real newlines in tool output, was not affected on that path, but tool output that is itself JSON (a `go test -json` line)
  was.
- **More credential names.** The assignment class also reads `PGPASSWORD`, `passphrase`, `credential(s)`, `private_key`,
  `access_key`, `auth_key`, a plural `passwords`, a trailing digit (`password1=`) and a trailing `_value` or `_id` part
  (`client_secret_value=`, `secret_id=`), and `_PASS=` and `_PWD=` (`DB_PASS=`, `MYSQL_PWD=`). The short words need the
  underscore and an equals sign: bare `pass` would read the test runner's `PASS: TestName` line and bare `pwd` the shell's
  `PWD=`, and a test pins that those stay quiet along with `private_key_path=/etc/...` and `token_count:`.
- **Basic authorization, registry auth and cookies.** Three classes are appended after the existing eight: `basic-auth` (an
  `Authorization` or `Proxy-Authorization` header, or a quoted JSON key, with the Basic scheme and a value of 12 or more
  characters), `auth-field` (a quoted `auth` key with an encoded quoted value, the shape of a container registry's config) and
  `cookie-header` (a `Cookie` or `Set-Cookie` header holding a value of 12 or more characters, replaced as one whole span: see
  the cookie bullet below). Each match ends before
  the closing quote or backslash, so redacted text keeps its quoting and Args stay valid JSON, and the residual gate remembers the
  credential part of each (the encoded value, or every cookie value in the span, a quoted one whole, but not its attributes, not the header name). The words alone ("Basic
  authentication", `Authorization: Basic` with no value, `{"auth":"none"}`, `Cookie: theme=dark`) stay quiet. The corpus vet and
  the harvest redactor derive from the table, so both refuse and redact the new shapes.
- **A terminal control sequence before a key word is recognised.** The `m` that ends a color code is a word character, so a
  word boundary never saw the key word after it: `ESC[32mpassword=<value>`, `ESC[1;34mpassword: <value>`, a colored
  `Bearer`, `ghp_`, `sk-`, `Authorization: Basic` or `Cookie` line passed the table, the redactor, the residual gate and the
  reducer's seat check, and colored build and test output (`FORCE_COLOR`, `--color=always`, CI) is what the reducer targets. Every
  class that accepted a JSON escape before its first word now also accepts a control sequence (the escape byte, a bracket,
  parameters and a letter, as the raw byte or as its JSON escape `\u001b`); the assignment class also accepts one between the name
  and the colon (`DB_PASSWORD ESC[0m: <value>`) and after the operator, and a flag letter in front of a key word (`-Dpassword=`,
  `-DTOKEN=`). A value ends at the escape byte, so the color reset behind it is not eaten, and the redactor keeps the sequence
  that opens a match, like a JSON escape (`piishape.Lead` names it; the redactor no longer carries its own copy of the escape
  pattern). The cookie class does not stop at the escape byte: a color reset inside a cookie line goes with the rest of the line, as
  that class already takes the whole line. Quiet cases are pinned: `PASS: TestName`, `token_count=1234`, `MAX_TOKENS=4096` and the word `password` in colored prose.
- **A quote may carry any number of backslashes.** The assignment, Basic and registry auth classes took one optional
  backslash before a quote. JSON text inside a double-quoted shell string doubles them again, so `bash -c "export API_KEY=\"<value>\""`
  as Args has three backslashes in front of the value's quote and the value was neither redacted nor seen by the residual gate. The
  prefix is now any number of backslashes; the redacted Args stay valid JSON with the text after the value intact. The cookie class
  has no back-references to count with either, so it writes out the levels it reads (none, one, three, seven and fifteen), as its bullets below say.
- **More assignment shapes, quoted literals only.** The assignment class put nothing but `=` or `:` between the key word and a
  value, so Go's `password := "<value>"`, `const token: string = "<value>"`, `var token string = "<value>"`, `password: str = "<value>"`,
  `if password == "<value>"`, `password = b"<value>"` and `r'<value>'`, `os.environ["API_TOKEN"] = "<value>"`, `{'password' => '<value>'}` and a quoted
  JSON key `"token": "<value>"` matched nothing, and a type annotation such as `token: Record<string, string> = "<value>"` was
  matched in place of the value, which left the value in the text. A second alternative (tried first) takes `:=`, `==`, `!=`, `=>`
  (also as Go's encoder writes it, `=>`), a type annotation, a closing quote or bracket after the name and a `b`, `r`, `u` or `f` string
  prefix, and requires a QUOTED literal of 12 or more characters: an unquoted value after `:=` or `==` is an identifier or a call
  (`token := strings.TrimSpace(line)`), which would flood. A third takes a call that passes the name and the literal as two arguments
  right behind an opening paren (`t.Setenv("API_TOKEN", "<value>")`, `setProperty("password", "<value>")`); the match starts at the paren, and a
  list of strings (`["token", "client_identifier"]`) stays quiet. The harvest now remembers the literal itself and not the type
  annotation or call in front of it, so ordinary code that shares a long type name with a redacted line is not read as a leftover.
  Measured on the tracked tree: the assignment class matched 37 places before and 64 after (counted before this fragment was written); the
  27 added are quoted fake values in test files and one config example, none an identifier. A type annotation counts only when an `=`
  follows it, so prose such as `password required: "..."` stays quiet. Not covered and now named: `fmt.Sprintf("password=%s", v)`, where the value is a
  separate argument, and an unquoted value after the wider operators. The table costs time: about 1.5 s per MiB for all classes
  (three runs, 1.51, 1.54 and 1.54 s over 1 MiB that matches no class; the figure the first version of this note gave, about 1 s,
  understated it).
- **A Basic credential in a printed header or a call is recognised.** The class took a colon or an equals sign straight after the
  header name, so a Go `http.Header` dump (`map[Authorization:[Basic <value>]]`), `req.setHeader('Authorization', 'Basic <value>')`,
  `req.Header.Set("Authorization", "Basic <value>")`, `con.setRequestProperty(...)`, `headers["Authorization"] = "Basic <value>"`, a
  hash rocket, `http.Header{"Authorization": []string{"Basic <value>"}}` and `[Authorization] => Basic <value>` were not matched (the
  Bearer form of the same dump was). Between the name and the scheme the class now takes a run of up to eight punctuation characters
  that holds at least one of `: = , > [` (a JSON escape and Go's `[]string{` opener count as punctuation); a word in between, or the bare
  words with no separator, stay quiet. The value ends before a closing bracket, paren or brace, which base64 never holds, so
  the redactor does not eat the closers of a dump or a call.
- **A quoted credential literal runs to its closing quote.** A quoted value ended at the first space, comma, semicolon or
  ampersand inside it, so a quoted literal holding an ampersand, a comma or a space after the name (an assignment, a JSON field, a single-quoted shell value, an `export`)
  were total misses whenever each side was shorter than 12 characters, in the plain assignment, in the wider-operator forms and in the
  call form. A literal that starts with a quote now has its own body: it runs to the closing quote of the same kind, takes in the other
  kind of quote and Go's JSON escape for `&`, `<` and `>` (so an ampersand in Args does not end it), and never passes a backslash (an
  escaped quote in JSON text), a line break or the escape byte of a control sequence. The closing quote stays out of the match, and the
  first-character rule (no whitespace, none of `/ . [ ]`) holds inside the quote, so a quoted path after a key name stays quiet. An
  unterminated quote runs to the end of the line. The harvest redactor remembers the value the class took (`piishape.AssignmentValue`
  names it from the same pieces) and no longer cuts the match at its last space, comma, semicolon or ampersand, so the value-tail gate
  covers the whole quoted value. The cost is precision, measured on the tracked tree: the assignment class matched 67 places before and
  82 after (a scan of the tracked text files, counted before this fragment was updated). The 15 added are prose in quotes after a key
  name (a status map entry for `credentials`, a test string that starts with `secret = "the goal named`), placeholders with spaces in doc
  examples, and a Go string literal's closing quote read as an opening one (`... token: ", tailJWT(), ...`); none is a credential, and the
  cookie class matched nowhere in the tree. Quiet cases are pinned (a literal under 12 characters, a name that only contains the key word,
  a leading `/`, blank padding, a bare word run with no quote, a literal that continues on the next line).
- **The cookie header takes a whole span, not a cookie at a time.** The release lane's reading found seven defects of one design, three of
  them high: the class walked the line cookie by cookie, with a fine-grained rule for what a cookie value may hold, and every value
  outside that alphabet ended the match with the credentials behind it going to the seat and the corpus verbatim. A quoted value with a
  space, an apostrophe, an ampersand, a comma, a semicolon, a tab, a shell escape (an escaped dollar sign or backtick at the third level)
  or one of Go's HTML escapes for `&`, `<` and `>`; a Set-Cookie list whose first element was short or whose later elements held the
  credential; a header folded after the colon; and a cookie named like a credential (`refresh_token=`, `password=`) that the assignment
  class half-took first were each a way out. The design changes instead of a seventh patch. Once the header name and an opener fire (the
  Basic header's punctuation, a comma followed by a quote as in `req.Header.Set("Cookie", "...")`, a header fold on either side) and the
  span holds a cookie value of 12 or more characters, the match runs from the header name to the first of the end of the line (a line
  break, its JSON escape or the end of the text), the closing quote of the string the header sits in (a quote that opens no quoted
  cookie value: bare, or with 1, 3, 7 or 15 backslashes, the levels of escaping after none to four layers; a single quote ends it too, so
  a curl command's header ends before the shell's closing quote) and the closing bracket of a list or the closing brace of a Go slice
  literal (`"Set-Cookie": [ ... ]`, a printed Go header, the Go-syntax print of one, a Python list: one span however many elements and
  lines it has, a bracket inside a string element not ending it). The closing quote and the bracket stay out of the match, so the
  redacted Args stay valid JSON (a JSON document that held the header as a key does not, since the match starts at the key's name).
  Nothing inside the span is read for an alphabet. Over-redacting a cookie line is accepted by design: it is evidence of a header, not of
  the build. What starts a match stays precise: some value in the span has 12 characters with no white space from its start (an escape
  counts as one), so `http.Cookie{...}` literals, `Header.Get("Cookie")`, a Go string concatenation such as `"Cookie: sid=" + f(x)`,
  Django's short messages and the HTTP reference's example header stay quiet. The fine-grained value grammar now lives only in the harvest
  redactor, which remembers every value in the span for the value-tail gate (a quoted body whole, with its spaces, quotes, escapes, line
  breaks and the characters above, the closing quote found by the number of backslashes in front of it). The apostrophe gap stays and
  applies to an unquoted value only (`note=don't` cannot be told from the quote that closes a header written in single quotes); quotes
  that are no level of escaping, a header folded again after its first cookie and a cookie passed apart from its header (`curl -b`) are
  named gaps. Measured on the first version of this class: a generated check of 17,057 lines (48 cookie shapes, 18 wrappings) broke the
  contract in all 18 wrappings with the old class and in none with the new one. The next bullet is the review of that version.
- **The whole-span cookie class after its review: seven findings fixed, red first.** A review of the whole-span class (verified one by
  one, each reproduced) found one high and six medium defects, every one a way a value of 12 or more characters reached the corpus with
  the residual gate clean, or the span ran into the next field. (1) The high one was the class order: run first, the cookie class took the
  key word of a quoted credential on the same line into its span (an unquoted header, then a credential whose value is quoted) and stopped
  in front of the quote, leaving the value with no key word for any class and no memory in the value-tail gate. A matrix of 8 cookie forms,
  12 credential forms and 12 layouts, as text and as Args, left 1,584 of 2,304 values in the text with the old order and none with the
  table's order; the redactor ran the cookie class in the table's order for a time (the next bullet says where it runs now). (2) A
  last cookie that ends in an equals sign (base64 padding, or no value) in front of the closing quote of the string made that quote the
  opener of a value: the span ran through the next field, key or argument, broke the Args JSON, and when the next key was a second header's
  name its value was left outside every match. A quote now opens a quoted value only when a value can start behind it (not white space, a
  separator, a closer or the escape of a tab, an ampersand or an angle bracket). (3) A header printed with the Go-syntax verb is a slice
  literal; the span stopped at its first element, or matched nothing when that was short: it is now a list that ends at the closing brace.
  (4) The quotes of JSON in a shell string in JSON carry seven backslashes (fifteen with a fourth layer); the class knew none, one and three:
  the levels are now 0, 1, 3, 7 and 15. (5) A line break inside a quote that is still open ended the span; the value now goes on to its
  closing quote when that is within three more line breaks and ends at its line when it is not. (6) A shell escape (an escaped dollar sign,
  backtick, space or semicolon) or a backslash path in an unquoted value ended the span or stopped any match, and a quoted value cut by the end
  of the text behind a long bare one was left; both are inside the span now. (7) A table of single-guard mutants showed guards no test
  reached; tests pin them and the dead alternatives (the hash rocket's greater-than sign in the openers of a list and of a slice literal (the one in the line opener was live and came back, see the next bullet), a lower bound that could not be
  reached, a SameSite entry that could not hold 12 characters) are deleted.
  Red first: 13 failing tests and a generator axis were committed before any fix and run against the previous class, then the guard tests (some red,
  some green by design and red against the mutant that removes the guard, each said so in its commit), then the fix. The generator grew from
  17,057 to 74,119 cases (60 cookie shapes, 46 wrappings: header last in its string, a document, a command followed by data, lists opened by
  an equals sign or a hash rocket, lists cut in their last element, the Go-syntax print of a header in four places, and 16 chains of two to
  four layers of JSON and shell escaping); against the previous class 34 of the 46 wrappings break the contract (29,271 lines with the wrong
  span, 28,024 leaking a value, 67 breaking the Args JSON) and none does with the new one. Measured with the new class: it matches nowhere in
  `internal/` and `docs/` (2,276 files, 27 MB), and in Go's `net/http` source (158 files, 2.8 MB) the same four places as before, each with a
  real cookie value in it; it scans 1 MiB of Go source in about 0.1 s, as before (the next bullet has the cost of text built to be slow for it and the size of the pattern). A mutation pass after the fixes (47 mutants of the class, 29 of the harvest scanner: each level, break limit,
  opening rule, escape bound, closer, list opener, count and stop character) killed all but one, which is equivalent (the index at which the
  scanner resumes after a closing quote, which is only re-read as a quote that is not followed by an equals sign). Named gaps after the review: a raw JSON value (a bare double quote inside an unquoted value) ends the span at the
  quote, and so does an apostrophe; a backslash and a lowercase n or r in an unquoted value is the JSON escape of a line break and ends the span (a raw path such as `dir=C:\new\x` ends it there); a quoted value that starts with white space or a separator is not a pair; quotes with two, four to six or
  eight to fourteen backslashes are no level; a Go slice literal with its type left out is read as a line.
- **The whole-span cookie class after its third review, red first.** A third review (every finding reproduced three times, most of them
  compared with the commit before the second review's fixes) found that those fixes had traded some defects for others, and some older ones. Most let
  a value of 12 or more characters through with the residual gate clean. (1) Order: with the credential classes run before the cookie class,
  a cookie named like a credential with a double-quoted value was taken by the assignment class, which leaves the closing quote behind its
  placeholder, and the span stopped at that stray quote, so every cookie behind it was written out; a JWT, a Bearer value or a key-word
  cookie inside an unquoted printed list (a header printed with the plain verb, a Java map) left a placeholder that holds the bracket that
  closes the list, and the span ended in it; and redacted Args lost their closing quote when an empty quoted cookie came ahead of a key-word
  cookie in such a list. The cookie class runs first again, so the span sees the text as written, and the reason it had moved is answered
  another way: when the cookie class has substituted anything, the credential classes also run over the text as it was written, and every
  credential value of 12 or more characters they find is substituted wherever it still stands (longest first, with its own placeholder,
  remembered for the value-tail gate); the 2,304-case matrix of an unquoted header followed by a quoted credential stays green. (2) A header
  printed with the Go-syntax verb holds its keys in sorted order, so a Cookie with short values stands in front of a Set-Cookie with long
  ones, and a string of a list that could stay open let the pairing of quotes shift by one: the match ran from the first key over the
  closing brace of its list to the long value of the second and on past the quote that closes an Args string. A JSON object of two lists, a
  Python dict and a Python list with a quoted value inside Args (the single-quoted string looked for the quote of the value at one level
  only) did the same. A string of a list is now closed in the middle of it and open only as its last element, and a single-quoted string
  looks for a quoted value at every level. (3) The count that starts a match took a JSON unicode escape as one character and nothing else,
  so a shell escape, an escaped slash or a backslash path inside the first 12 characters of the only long value left it whole; a capital N
  or R after a backslash (a Windows path) ended the span as if it were the escape of a line break. A bare value counts the escapes the span
  takes now, and only a lowercase n or r is the escape of a line break. (4) The greater-than sign right behind the header name (an XML
  element, an arrow) was live, and the second review had deleted it as dead; it is back. (5) Cost: a text that repeats a header over and
  over, each one opening a list that never closes, was scanned to its end once per match and took the square of its length (16 KiB, 0.6 s; 1
  MiB, hours), because a match cannot be reported while a thread of higher priority is alive. A header line now takes no opening bracket (a
  list opens behind the punctuation, a space or the name), the line alternative goes first, and a quoted value starts a match by the rule of
  a pair (a quote followed by a closer or a separator closes what came before). (6) Three guards that a mutant table found unreached are
  pinned: the bound on the backslash run in the value scanner (a text cut in a backslash run made the redactor read past its end and panic),
  the quoted value that starts with a backslash-u escape of U+0100 to U+0FFF (Python's json.dumps writes one for every non-ASCII letter;
  without its alternative the long cookie behind it was written out), and the resume of the value walk after a closing quote.
  Red first: the redactor tests of each defect and the generator axes (the bare escape inside the 12 characters; a two-key header in four
  wrappings, a JSON object of two lists in three, a Python dict in two and a Python list in Args; in the redactor generator the cookies
  behind a key-word cookie, a JWT and a Bearer value in three more wrappings that keep an earlier placeholder inside an unquoted list) were
  committed before any fix and run against the class as it stood, and so were the scan-time tests (4 KiB 41 ms, 16 KiB 594 ms, a factor of
  15 for 4 times the text); the guard tests are green by design and red against the mutant that removes the guard, each run as `go test -overlay` of the one test. The sweep of credential values is pinned by the 2,304-case matrix of an unquoted header followed by a quoted credential, which leaves 1,589 failing lines (values still in the text) when the sweep is removed. The generator grew from 77,417 to 145,862 cases (74 cookie shapes, 56 wrappings). Measured: the pattern is
  132,494 program instructions (54,527 before this review) and compiles in 26 ms; the class alone scans 1 MiB of Go source in 0.1 s, and 1 MiB of each text that reviews found to be slow takes 0.4 to 1.0 s and grows in step with its length; a full redaction (every class) of 1 MiB of those texts takes 1.4 to 2.1 s against 1.2 s for source text. A random search over 4,900 units of up to a dozen pieces (header
  names, quotes at two levels of escaping, backslash runs, brackets, equals signs) and a hill climb on the slowest eight, run on a gate
  runner against the class after the first cost fix, still found four families whose time grew with the square of the length (16 KiB, 0.3 to
  1.2 s); the line-first order and the pair rule for a long value remove them, and two searches with new seeds against the final class
  (9,800 units and 16 hill climbs) found none: the units that looked slow at 32 KiB scale linearly at 0.7 to 1.3 s per MiB from 8 KiB to 512
  KiB. A new named gap: a bare value with a shell escape inside four layers of escaping (more than sixteen backslashes) is left whole.
- **A fourth review of the cookie class: what it takes, and a gate that fails closed.** Each defect below was a value of 12 or more
  characters left in the text with the residual gate clean, or a document the redaction broke; each has a test that was red before its
  fix (the failure lines are in the commits). (1) In an unquoted printed list (`map[Cookie:[a=b c=d]]`) a closing bracket is a character
  of the cookie when a character of a value follows it and the one in front of it is no opening bracket (`sid=ab]cd`, the PHP-style name
  `user[id]=v`); it used to end the span, and the tail of the value, or the whole cookie, stayed. The empty list of a typed slice literal
  (`[]string{...}`) still closes, and the slice literal is tried before the bracketed list. (2) The open single-quoted string a cut list
  ends in stops at a closing bracket, so an apostrophe in a value (`note=don't`) no longer runs through the closers of the Args around it
  and the redacted Args stay valid JSON. (3) The Go-syntax print of decoded JSON (`[]interface {}{...}`, `[]interface{}{...}`, `[]any{...}`)
  opens a list like `[]string{...}`. (4) A bytes or raw prefix in front of a quote (`b'cookie'`, `r"..."`) is part of the gap (ASGI scope
  headers, aiohttp raw headers, dicts of bytes). (5) An underscore in front of the name is no obstacle (`HTTP_COOKIE`, `http_cookie`; the
  test of the opener limits that pinned `my_Cookie` as a non-match changes with it). (6) A value that starts with an ampersand or a closing
  bracket is counted, in a cookie, and an ampersand (or Go's escape for one) in the assignment class; the case-sensitive island that keeps a
  capital N, R or U after a backslash a single character in the count is pinned. (7) The assignment class takes a credential header
  (`X-Api-Key`, `Api-Key`, `X-Auth-Token`, `X-Amz-Security-Token`) printed with a list of values (`map[X-Api-Key:[...]]`, a JSON or Python
  list), and a placeholder behind the name is not read as the list's value. (8) The Basic header's gap takes a line break, indentation, a
  YAML dash and a placeholder left by an earlier class (`json.MarshalIndent`, jq, a YAML list, a header with two values). (9) A cookie match
  whose header name is a key (`{"Cookie": ...}`, `{'Set-Cookie': [...]}`, `Header.Set("Cookie", "...")`) keeps the name, its closing quote
  and the punctuation, replaces the cookies and puts back the closing quote of a list's last string, so redacted JSON is still JSON (the
  other classes still start a match at their key word). (10) The credential sweep reads the text once: the distinct values are collected into
  a set, grouped by their first 12 bytes and tried longest first at each position of one pass over the output, and the credential classes
  read the lines of the cookie matches only. It used to search the whole text for each value (one `Cookie` line among many lines with a
  credential each: 12 s for 1 MiB, 44 s for 2 MiB on one gate runner, 4 times the time for twice the text); one `Cookie` line now costs nothing
  measurable (1.56 s against 1.55 s without it for 1 MiB, 3.1 s for 2 MiB, on the same runner). The longest-first order, the memory of every swept value
  for the value-tail gate and the count of the places replaced are pinned by tests that go red against a mutant of each.
  (11) The residual gate fails closed (`piishape.KeywordRun`, named `credential-keyword-run` by `Redactor.Residual`): a credential header
  keyword (cookie, authorization, api key, auth token, security token; any case, inside any longer word or name) with a run of 12 or more
  characters with no white space, quote, comma, semicolon or backslash starting within 32 characters behind it. The harvest leaves such a
  trace out with a note that does not echo the text, and the evidence reducer keeps the output raw and does not call the seat. A YAML block
  list item, a backtick-quoted value, a HAR name/value pair, an XML attribute and a scheme other than Bearer and Basic are covered by it
  and not by new openers: the text is skipped, not redacted. A placeholder is not read and ends the reach of the keyword in front of it; a
  line break ends the reach once a word has been read, and goes on only behind a colon, an equals sign, an opening bracket or brace, a comma
  or a dash; another keyword is no part of a run; the placeholder of a cookie header followed by a YAML dash and a long run (the items
  behind the first of a block list) fires it too. **The trade:** the check is wide on purpose. A test or an identifier whose name starts
  with a keyword (`TestCookieJarKeepsTheValues`, `authorizationHeaderValue`) is a long run right behind it. Over the Go sources, tests and
  Markdown of this repository it fires on 5.4 % of the files (125 of 2,311: 34 of 595 Go sources, 76 of 1,544 Go tests, 15 of 172
  Markdown files), nearly all with a long identifier or word behind a keyword, so a trace that holds such text is skipped and a build
  output that prints it stays raw; it costs 0.08 s per MiB of redacted text. Still open: a value in doubled apostrophes after a password
  name, and a credential behind a keyword that is not in the list.
- **A Go module version is not an email address.** The email pattern read `toolchain@v0.0.1-go1.27.2.linux-amd64`, which every Go stack
  trace and module-cache path carries, as an address. Measured on 9.4 MB of real Go build and test logs cut into 4, 16 and 64 KiB pieces,
  it matched 67.6 % of the 4 KiB pieces (55.7 % of the 64 KiB ones), so the reducer would have kept most Go logs raw; a domain may no
  longer start with a lowercase `v` and a digit, and the same logs now match 0.3 % (all real addresses). No credential class matched
  any piece, before or after the widening. The coding-agent page now says what the check is for: defense in depth on the seat path, the
  only automatic credential layer on the corpus path, and a best-effort shape list in both.
- **The quote lookup moves as well.** `internal/agent` could not import `internal/research` to call `research.VerifyQuotes`:
  research imports `internal/delegate`, and delegate's own tests import the agent, so the import is a cycle in delegate's
  test build. The lookup (`locateQuote` with the fold code under it) moves, verbatim apart from exported names, to the new
  `internal/quotecheck` (`Locate`, `NewFolds`, `How`). `research.VerifyQuotes` keeps its signature, its report and its
  behaviour and calls it; research's tests, which exercise it through `VerifyQuotes` and `AnnotateWire`, are unchanged and
  green, and `quotecheck` has tests of its own. The reducer calls `quotecheck.Locate` directly, so the agent's dependency
  closure does not grow by research, delegate, config or the ledger.
- **Where it sits.** At the tool-result boundary in the loop, after the per-result cap and the environment rules and before the
  read budget, the effect record and the pager, so each sees the bytes the transcript really carries, and only for a call that ran.
  It is not a rung of the compaction ladder, which rewrites older bodies under budget pressure and is model-free by design: this
  runs once, when a result is first produced, and costs one seat call on the loop's critical path (seconds per qualifying result).
  The ladder, its options and its default bytes are untouched.
- **A repeat is honoured.** A receipt is not the output. With the reducer on, an exact repeat of a reduced call is re-run once
  (the receipt counts as a destroyed result for the repeat breaker, the same recovery path the compaction rungs use) and that
  result is pinned and not reduced; any further repeat is refused as before. With the reducer off the breaker is unchanged, even
  for a body that merely opens like a receipt. `IsEvidenceReceipt` recognises a receipt by its opening line and nothing that only
  mentions it; the trace harvest asks it, so a transcript that holds a receipt is refused like any other already-shortened body.
- **Config and doors.** `agent_evidence_reducer` (bool, `false`), documented in the operator guide and in `config.example.json`
  (regenerated). `BuildConfig.EvidenceReducer` installs `Loop.WithEvidenceReducer(Offload)`; with the key on and no seam, `Build`
  says so in its notes and installs nothing. The local agent CLI (its three `Build` calls), the MCP front door and the fleet-node
  agent task read it from the node's config; a source-level test requires every `BuildConfig` literal that takes the node's agent
  policy to hand over the key. The prompt-replay builder takes no node policy and is left alone, so a prompt A/B is not perturbed.
- **Tests.** Red first, in four red commits each followed by its green one: the shared credential table and the shared quote
  lookup against stubs, the reducer's
  properties against a no-op stub (the tests that need a receipt fail), then the key's wiring (a missing key in the example and
  five doors without it failed first). The properties are tested through the loop with a scripted planner and a scripted seat: the 4 KiB edge (4095
  stays, 4096 is reduced), the 64 KiB ceiling, the receipt's claims, quotes and verbatim exit line (including `exit=137 (killed by
  signal 9)` against a seat that claims success), reads and searches bypassed with the seat never asked, a missing exit line,
  an unverifiable quote, a credential shape (the seat not even called), a receipt that is not smaller, twelve ways the seat can
  fail, forged lines, a refused call, the repeat path with the reducer on and off, and the harvest refusal. A run of 22 mutations
  (each guard, threshold, the producer gate, the pinned bypass, the repeat recovery, the exit check, the credential checks, the
  quote shape, the claim cap, the panic guard) killed all 22; two initial survivors (a quote-shape check made redundant by the
  span check, and the exit-status post-condition) led to removing the redundancy and to a direct test of the check. The four
  fixes that followed the release lane's delta read (quoted values, cookie quoted pairs, cookie openers, cookie escapes) are red first as
  well, a red commit before each fix commit; the value-tail test for every cookie value landed with the harvest code of the first fix, and
  was run red against the older harvest file. The value-tail test for the session value behind a quoted cookie with escapes was already
  green at its red commit (the harvest finds that value once it is inside a match); the red one is the redactor test for the
  session cookie behind a quoted cookie with escapes. The whole-span change of the cookie class is red first as well, one red commit
  with the generator and the probes, run against the old class: all 18 wrappings broke the contract, with 10,130 of the generator's
  17,057 lines matched to the wrong span, 8,642 leaking a value and 326 matching with no long value in them; then the change. The
  redactor probe for a key-word cookie was red on its class-order assertion only; that assertion was given up in the review below, whose
  order finding showed it protected the accounting and not the values.
- **Not verified here.** Nothing in this change ran against a live seat. The acceptance measurement is a seat A/B on the 9B and
  27B agent seats through the gate's non-inferiority mode (tool-call reliability and pass rate), with forwarded prefill tokens as
  the efficiency metric and never seconds; until it passes the key stays off. Also open: how often real seats return a usable
  answer (the `extract` task's fixed 512-token completion budget holds about five claims with short quotes, and an answer cut by
  it falls back to the raw output, which would make the step nearly inert); whether a seat quotes single verbatim lines as asked;
  the receipt's effect on the agent's later steps (the thing the A/B exists to find out); the seat-call latency on the critical
  path; and the planner-seat render of the cascade call (the offload closure renders on the planner seat without thinking when
  the planner is not the workhorse). Fall-back reasons are logged per attempt (`agent evidence reducer: kept the raw output of ...`)
  and not yet counted on the run result.
  The whole-span cookie class was tested on fixtures built from pieces, on this repository's tracked text and on the Go standard
  library's `net/http` source; no real harvested trace went through it, and the review's fixes were not run against a live seat either.
  The opening rule (a quote followed by white space or a separator opens no value) and the three-line-break bound are design choices
  pinned by tests, not measured against real traffic; the timings are one series on a noisy shared machine. The widened value class and the tail gate were tested on fixtures only; no real harvested trace was re-run through the redactor here.
  The same holds for the control-sequence, quoted-literal and header shapes: the fixtures are built from pieces, and no real colored
  build log or real harvested trace was run through them. The scan cost (about 1.5 s per MiB; 1.51, 1.54 and 1.54 s) is one series of three runs on a noisy shared machine, and so are the timings of the third review's slow texts (a desk machine at two threads, and a gate runner for the random searches), and the 67-to-82 count of assignment matches is one scan of this repository's tracked text.
  The fourth review's fixes and the keyword check were tested on fixtures built from pieces, on this repository's text (the 5.4 %
  figure) and on a census of 825 planted cases of the review's leak families (705 left a value in the text with the gate quiet before,
  30 after, and 120 are named by the gate; the 30 are a value in doubled apostrophes after a password name, which no class and no keyword covers); no real harvested
  trace or build log went through the keyword check, so how often it skips a real trace is unmeasured beyond the repository's own files.
  The sweep's cost was measured on two gate runners, one series each.

### Added - offload_run_template: list, inspect and run the ComfyUI workflow templates a node carries, behind a licence gate, with trust on first use for model files

- **What it does.** One MCP tool, `offload_run_template`, with an `action`: `list` (filterable, paged, sorted, the same bytes for the
  same tree), `get` (one template's manifest and licence class), `readiness` (each model present or missing, directory-aware; each
  input file; node packs; ComfyUI's version against the template's minimum; the licence verdict) and `run`. `run` asks
  `render/run-template.mjs resolve` for the gate, and only for a template it passes sends a `run_graph` task through the same call
  `offload_run_graph` makes (route `local`: the same lease, ComfyUI lifecycle, satisfier and envelope), with the template **name**, a
  runtime manifest and optional `overrides` and `seed`. The runner (`comfy-run-graph.mjs --template NAME`) converts the template with the
  converter once ComfyUI is up, with that ComfyUI's own `/object_info` and version, and before preflight; a refusal is the typed defer
  `TEMPLATE_CONVERT_REFUSED`, and a model file the converted graph loads that the manifest does not name is `TEMPLATE_MODEL_UNLISTED`. An
  override sets values and never retargets a file or names an embedding: one that targets a model or input loader node, an input
  that holds a model file name, a value that is a model file name, or a string value with `embedding:` in it is refused as `override_is_file`,
  because the licence gate, the FLUX bar and the trust-on-first-use check read only the models the template names (one limit is stated with the embeddings, below: text that string nodes assemble while the graph runs is not seen). The manifest generator is `render/template-manifest.mjs` (templates to manifest entries: models as
  `models/<class>/<name>` with the source and the hash a template declares, node packs, licence class, API or not, input files read or not).
- **The gate.** This release runs a template only if it is not a paid-API one, not FLUX-family, needs no custom node pack, is readable and
  has a permissive licence class (or no weights). A paid-API template is a Defer (`deferred:true`, class `api_paid`, never cloud). Every
  other case is refused with a typed class: `flux_barred`, `custom_nodes`, `license_unknown` (a repository the map does not list, a weights
  file with no Hugging Face source, or a map entry that was inferred from a sibling and not read: unknown is not permissive),
  `license_conditional`, `license_non_commercial`, `template_unreadable`, `subgraph_unexpanded`, `bad_model_path`, and what the node lacks with the exact list:
  `models_missing`, `embedding_unverified` (a prompt embedding the harness does not verify, below), `inputs_missing`, `comfyui_too_old`. Nothing
  is leased, started or sent for a refused template. A run never downloads a
  model: the runtime manifest names each model by the path it was found at and carries no source.
- **Where it runs.** On this machine's lane only. The fleet door takes an API-format graph and a template is converted on the node that
  runs it, so a call that names a route beyond local, remotes or a node is refused as `fleet_not_offered`. A template that reads input files
  (an active `LoadImage`, `LoadImageMask`, `LoadImageOutput`, `LoadVideo` or `LoadAudio`) is a local-only ticket for its own reason, and the
  answer says so (`local_only`, `fleet_note`): a node can match an input file only by name.
- **Host RAM.** A template run carries `template` and `manifest_path` and no graph file, so the run-graph lane read nothing and declared
  the media class default: the largest family the box binds (33.1 GiB on a box that binds a Wan 2.2 pair) for a template whose files
  are 23.1 GiB, held by the host-RAM brake though the box could run it, and on a box that binds no ComfyUI render family, 0 (source
  `none`), so a big template got no host-RAM check at all. The lane now declares the model files the runtime manifest names
  (`models/<class>/<name>`, sized under the ComfyUI model roots; `hostneed.ForManifestModels` and `ForManifestFile`), by the rule
  a graph's loader files get: the sum, each file once, in full when together they do not fit the card (less the call's
  `reserve_vram`), 0 when they fit, source `graph loaders`. Any doubt keeps the class default exactly as before: no manifest, one that
  cannot be read, one that names nothing, an entry that is not `models/<class>/<name>`, or one file the box cannot find or size (no
  partial sum). The lane probe reads the same figure through the same function, so it agrees with the admission. A name is looked up
  under every class directory, as a graph's is, so a name held under two classes is sized as the larger. An estimate from the files'
  sizes, not a measurement.
- **Subgraph depth.** The catalog expands eight levels of subgraph instances and the converter up to sixty-four, and a template's models, licence
  class, FLUX bar and host-RAM figure are read from the catalog's walk. A template with one loader within eight levels and another at a deeper
  level got a manifest naming only the shallow file while the converted graph loaded both (reproduced at nine nested instances), and the host-RAM
  figure summed the short list. A template with an instance the walk left unexpanded (nested past eight levels, or a subgraph that contains
  itself) is now refused as `subgraph_unexpanded`, ahead of the checks that read the graph, in `list`, `get`, `readiness` and `run`. The two depth
  limits are kept apart on purpose: the converter bounds a branching nest by counting nodes, and the catalog walk has no such count, so its depth is
  what keeps it small; a template nested deeper than eight is refused rather than run, though the converter could convert it. No template of a
  602-template copy of a newer package (`json 0.1.108`, 203 with subgraphs) has an unexpanded instance; that is evidence for the counts below, not a
  re-scan of the package they were measured on. The runtime
  manifest carries no completeness mark and the Go side has no backstop for one; the refusal stops a short list from the case above, and the
  runner's comparison (next bullet) stops it whatever its cause (`hostneed/manifest.go` says so).
- **Model files only the converter reads.** The manifest is the catalog's static reading of a template and the graph is the converter's, two
  readers of one file, and the licence gate, the FLUX bar, trust on first use and the host-RAM figure read only the manifest. Three ways they
  differed: an active subgraph instance's own `widgets_values` (the converter routes them into an inner loader, through `proxyWidgets` or as
  the literal a subgraph input takes), a loader whose `widgets_values` is an object keyed by input name (the converter reads both forms, the
  list was read only in its list form), and a loader that stores fewer values than it has widgets and takes the listing's default. A template
  with the first or the second resolved to `run` with the licence class of its other files (or none), and loaded the file the list lacked.
  Two changes close them. The catalog now reads both forms of `widgets_values` and the values of an active instance, so such a file reaches
  the licence class, the FLUX bar and readiness before a run (an unmapped one refuses the template as `license_unknown`; a value of a muted
  or bypassed instance is not read, and one an annotation covers is not listed twice). And the runner compares the converted graph with the
  manifest before preflight (`unlistedModels`, `template-run.mjs`): a model file the graph loads that the manifest does not name defers
  `TEMPLATE_MODEL_UNLISTED` (the first such file is the `ref`) and nothing is posted. The comparison reads the graph that will run, so it
  covers the third way, which the catalog cannot see, and any other. A file matches an entry as the catalog matches an annotation to a widget
  (by the name under the class directory or by its base name, ignoring case and slash direction, `modelCovered`); a graph run is not compared.
  The proxied value is listed with no class, and its precedence over the inner loader's own annotation is not modelled: when both name
  a file, both are required, which can ask for one file more than the graph loads and never one fewer. Measured on the installed package
  (`json 0.1.96`, 578 templates, read only): the catalog lists the same 897 model entries, with the same licence class, FLUX flag and verdict
  per template, before and after this change.
- **Embeddings named by the prompt text.** ComfyUI's CLIP tokenizer loads `models/embeddings/<name>`, then `<name>.safetensors`, `.pt` and
  `.bin`, from a word of the prompt that starts with `embedding:` (`comfy/sd1_clip.py`, `load_embed`, read in ComfyUI 0.38.0). No loader node
  and no file extension is involved, so a text override such as `embedding:evil_ti, a cat`, `embedding:evil_ti.pt, a cat` or
  `(embedding:evil_ti:1.2) cat` was accepted (only a value ending in `.safetensors` was refused), the runner's comparison saw no file, and the
  licence gate and trust on first use never read it, which contradicted "an override never retargets a file". One reading of the reference
  (`embeddingRefs` and `embeddingCovered` in `templates-catalog.mjs`) serves the catalog and the runner's comparison; the override check keeps
  its own, wider matcher (`mentionsEmbedding`), so that what it lets through is never a text the reader finds a file in.
  - Where ComfyUI looks, and what the harness does about it. Not in the directories of the class one after the other: `expand_directory_list`
    puts every embeddings root and every subfolder below it (links followed) into a Python `set`, and `load_embed` opens the file of the first
    directory of that set that holds the name, so the directory that answers is chosen by hash order and differs from one process to the next.
    Two things follow. A file that sits only in a subfolder (`sd15/foo.safetensors`, a common layout) is the file `embedding:foo` loads. And a
    name that more than one directory holds (the root and a subfolder, two subfolders, two registered roots) is not one file: the trust record,
    the hash and the licence approval would attach to a file ComfyUI may not open. The harness does not replicate
    that choice (see the fail-closed bullet below).
  - Override: any string value that contains `embedding:`, in any letter case, is refused as `override_is_file`. ComfyUI matches a lower-case
    word that starts with the identifier; matching it anywhere and in any case is the fail-closed side.
  - Runner: a string input of the converted graph that names an embedding the way ComfyUI reads it is read as text and no longer as a file
    name. Each name it asks for is reported as `models/embeddings/<name>` (the first is the `ref` of `TEMPLATE_MODEL_UNLISTED`) unless the
    manifest names, under `models/embeddings/`, a file for it: the name as written or with `.safetensors`, `.pt` or `.bin` appended, at the top
    of the directory or in any subfolder (whole path segments, never a base name that only ends alike; case and slash direction ignored), and a
    name that is empty, absolute or has a `..` segment is never covered. A manifest entry under another class does not cover it.
  - Catalog: a prompt widget of an active node (or an active subgraph instance's own values; not a note, not a muted or bypassed node) that
    names an embedding is a requirement under the `embeddings` class with no source, unless an annotation of that class covers it by the
    name or with one of the three extensions, in the root or a subfolder; the annotation then records the name it covers (`embedding_refs`). A
    template whose own prompt names an unannotated embedding is therefore `license_unknown` and refused; an annotated one is read by the
    licence gate like any weights file. Text that only looks like a reference to the override's wider matcher (`Embedding: a primer`,
    `wordembedding:vec`) names nothing here.
  - Fail closed, deliberately narrower than ComfyUI. ComfyUI warns and skips an embedding it cannot find (`comfy/sd1_clip.py` logs
    `embedding:<name> does not exist, ignoring`, drops the word and runs the prompt without it). The harness refuses instead: a missing or
    different embedding silently changes the output of a vetted template, and the licence class, the hash and the trust record attach to the
    file the manifest names. Readiness therefore accepts a name a prompt gives only when exactly one physical file answers it, case-exactly:
    the name as written, then with `.safetensors`, `.pt` and `.bin` appended, on whole path segments, in the roots and every subfolder,
    `.git` directories included: ComfyUI's embedding search walks them, so a file under one is an answer, while the listing a loader widget
    reads skips them (the scan walks the `.git` of an embeddings root that is a git work tree, as ComfyUI's search does). A file
    the class does not list answers the name as written too (no extension, or a whole name that is the reference), because `load_embed` asks
    `isfile` for it first with no extension filter; the inventory records those files (`unlisted_files`) for this class, with the files below a
    `.git` directory, and `unlisted` counts only what an extension keeps out. One such file is
    `present`, and the runtime manifest names it (`models/embeddings/<sub>/<name>.<ext>` for one in a subfolder, which the host-RAM figure can
    size and the satisfier and the trust check can find). A file reached by several paths is one file, by the file system's own word: the
    inventory records where each embeddings file really is (`reals`) and what the file system calls it (`ids`, so two hard links of one file
    are one file), and answers that open the same file are one answer. A root that is a link to another registered root (a model drive reached
    through the default directory), a link inside a root, a root registered inside another and one file linked into two directories (symbolic
    or hard) are each one file; two copies are two files. A file system that gives no file identity falls back to the real path, so there a
    hard link reads as two files; a drive that keeps the case it is given, or derives its file index from the path, can show one folder
    registered under two spellings as two files, and that is refused too. Everything else with a file in it is refused as the new status
    `embedding_unverified`, with a `reason` and the files in `found`:
    - a case variant answers it: the only file that answers differs in letter case. Whether ComfyUI finds it depends on what the volume does
      with a name in another case, and the harness does not ask the volume;
    - more than one file could answer it: the root and a subfolder, two subfolders, two registered roots, two extensions in one directory, a
      file with no extension beside a listed one, an exact file beside a case variant of it, and an annotated file (`embedding_refs`) beside
      another file that answers the same name. ComfyUI would pick one by set order or by extension, and a manifest can name only one file;
    - a probe name is answered by a file of the node (below).
    A node with no file for the name is `missing`, listed by the name the text gives (`models_missing` at the gate). The gate answers
    `models_missing` first when both apply, then `embedding_unverified` (the class, the code `TEMPLATE_EMBEDDING_UNVERIFIED`, the detail
    `embedding lookup not verified by the harness: <name>: <reason> (<files>)`, and the list in `embedding_unverified`); `readiness` blocks on
    both, in that order, and the readiness table, `nodeReadiness` and `summarizeReadiness` do not count such a template as ready.
    They do not count it as files short either: a template held back only by an embedding the harness cannot verify is in no bucket of the files-short histogram (nor of the
    table's nearest-node histogram), and is counted in `embedding_unverified` (`nearest_embedding_unverified`), which the text table prints as
    `embedding not verified (local)`. Deliberately
    not replicated: ComfyUI's choice between the directories that hold a name, its preference of one extension over another within a
    directory, and the case rule of the volume. The full replica is a later row, to be taken when the first real template needs it; no template
    of the installed package names an embedding in an active prompt.
  - A loader widget's embeddings file is not a prompt name. An annotated entry of the embeddings class that records no prompt name is the
    file a `ConditioningLoader` widget carries (three templates of the installed package, the Marigold depth, albedo and surface-normal
    ones). That node lists the directories by relative path (a subfolder file is `sd15/x`) and opens its value with the exact path under the
    first root that holds it, so it is met like a file of any other class: a subfolder-only file is `in_subfolder`, and a root file with a copy in a
    subfolder is `present`. The prompt lookup applies to an unannotated requirement and to an annotation that records the prompt names it
    covers (`embedding_refs`); `readinessFor` forwards `annotated` so the run gate makes the same split.
  - Other names ComfyUI may try (`embedding_probes`). Two readings of a prompt open files the requirement does not name. `_try_get_embedding`
    asks `load_embed` for the name as written first (`embedding:foo, a cat` asks for `foo,`) and strips the commas only when nothing
    answers; and the LLM-based text encoders (Z-Image, Flux.2, ERNIE and others) hand the same directory on with `disable_weights`, so the
    text is not cut at parentheses and no group weight is read (`embedding:foo(bar)` names `foo(bar)`, `a cat ( embedding:1.2 )` names
    `1.2`). A template does not say which encoder runs, and the two readings differ in both directions, so the CLIP reading stays the
    requirement. `embeddingProbes` returns the other names; they are not requirements (listing them would refuse every prompt with a comma
    after the name), the catalog row carries them as `embedding_probes` only when there are some, and readiness adds an entry
    (`embedding_unverified`, `probe: true`, the reason, the files in `found`) after the requirements when a file of the node answers one, in
    any letter case and however many files answer. Every probe of a prompt is asked, the second as well as the first. The template is then
    not ready and the run gate refuses it as `embedding_unverified` (nothing is missing), naming the probe name, because ComfyUI may open a
    file that no manifest names.
  - Grammar: the reader is a port of the tokenizer path of `comfy/sd1_clip.py` (`token_weights`, `tokenize_with_weights`,
    `_try_get_embedding`), compared with the extracted functions of that file on 150,000 generated texts with no difference. The text is cut
    at parentheses and a closed group loses a numeric tail, so `(embedding:name:1.2)` is `name` and a bare `embedding:name:1.2` is the name
    `name:1.2`, which ComfyUI fails to find; the identifier is lower case and starts the text or follows whitespace or a parenthesis, so
    `Embedding:`, `wordembedding:` and `a,embedding:x` are not references, while `an embedding: soft light` is (ComfyUI looks for a file named
    `soft`); whitespace after the identifier is skipped; the name ends at whitespace, `(`, `<` or `[` (an unescaped `)` with no group to
    close stays in it); commas come off both ends; `\(` and `\)` are characters of the name. Deviations from ComfyUI, each named: the name
    returned is the one after the comma retry and the reading is the CLIP tokenizer's, the one embeddings are made for, and the names the
    other tries (the name as written, the reading without weights) are probes, not requirements (above); `embedding:` with no readable
    name, and a text nested more than 500 groups deep (ComfyUI reads about 900), are the empty name, which every caller refuses; the
    class listing skips `.git` directories, as ComfyUI's listing does, and the prompt lookup walks them, as its embedding search does (above).
  - Limit: the override check and the runner's comparison both read the string values of the graph, so an embedding assembled while the graph
    runs by string nodes (a concatenation of two overrides, for example) is neither refused nor compared with the manifest, and the licence
    gate, the hash and the trust record never see the file it loads. "An override never retargets a file or names an embedding" is true of the
    values an override sets, not of text built from them.
  - Measured read only on the installed package (`json 0.1.96`: 594 `.json` files, which are the 578 templates of the index, `fuse_options.json` and 15 index-family files, `index.json`,
    twelve localized or mcp indexes, the schema and the logo): the package holds
    897 model entries, 3 of them annotations of the embeddings class (the loader-widget conditioning files that the prompt lookup does not
    touch), and no row carries `embedding_probes` or an annotation `embedding_refs`, so the prompt lookup has nothing to read in it. The
    per-template verdicts and the readiness per template on a snapshot of the measuring machine (`readiness --snapshot <file> --json --detail`,
    run before the simplification and at its head) are the same: 649 requirements missing, 214 present; the snapshot itself differs only by the
    dropped `case_insensitive_dirs` field. The only `embedding:` text in the package is in the
    markdown notes of four `video_minimax_h3_*` templates, which are not read (they are refused as `license_conditional`). That snapshot
    holds no embedding file, so the lookup was tested on fixture trees and on real files, links and hard links in a scratch directory (see
    the tests below).
- **Why a tool and not a `template=` argument on `offload_run_graph`.** Measured at 0.186.0: an average tool costs 1,019 tokens in the full
  profile and 672 compact, so one more tool is about +3.2% of the 31-tool full list. The registered design accepts that cost, and the
  `template=` argument was only its fallback for a cost that proved unacceptable. The new tool's own entry is 3,092 bytes of `tools/list` in
  the full profile and 2,930 compact, against means of 4,110 and 2,639 over the 32 tools of the default box (bytes, not tokens; the
  `tools/list` dump of `toolsprofile_dump_test.go`). It has a reviewed compact keep-list entry (four sentences: what a run is allowed for and
  refused with, that it never downloads a model, that an embedding the harness cannot verify is refused as `embedding_unverified`, where it
  runs).
- **Trust on first use for model files.** Most template annotations carry no hash (10 of 1,135 do). The first run that meets a model with no
  declared hash records its sha256, size and modification time in `<file>.tofu` beside it; a later run with the same size and time trusts the
  record without hashing, a changed file is hashed again, and a hash that is not the recorded one defers `MODEL_SHA_MISMATCH`, naming both. The
  check (`verifyTofuModels`) runs on every run, a cached one included, before ComfyUI starts. It is a different record from the `.sha-ok`
  sentinel, which means "matched a pinned hash". A record that cannot be read or written defers `MODEL_TOFU_RECORD`. The first sighting of a
  large file pays the hash once (minutes for 20 GB); bytes replaced under an unchanged size and time are not seen.
- **Also changed.** The manifest parser carries an optional `trust` per model. The satisfier now looks for a `diffusion_models` file under
  `models/unet` and a `text_encoders` file under `models/clip` too, as ComfyUI does (a run-graph manifest that names the modern class was
  reported missing for a file in the legacy directory). The catalog row names the input files its active loaders read (`input_files`).
  ADR 0058 is Accepted, dated 2026-10-14, with the third licence state `conditional`; its index row says so.
- **Measured catalog at this head** (installed package `comfyui-workflow-templates 0.11.70`, `json 0.1.96`; the research's 246 was a heuristic):
  578 templates in the index; 337 are paid-API (all three API signals agree); 80 are runnable by this release (5 with no weights; 75 with 247
  model entries, 237 of them trusted on first use and 10 with a declared hash; 55 of the 80 read input files); the others are refused as
  25 `flux_barred`, 63 `license_conditional`, 10 `license_non_commercial` and 63 `license_unknown` by first class (39, 64, 30 and 71 templates carry
  those reasons, counted over every kind, paid-API included; among the 236 local templates that need weights the catalog's tally is 75
  permissive, 63 conditional, 29 non-commercial and 69 unknown). `custom_nodes` is 0 for this package. 85 of 135 repositories of the local templates that need weights are not in the licence
  map (83 of 133 in the research). On one node (<node-a>, ComfyUI 0.38.0), 4 of the 80 were ready to run that day (73 lacked a model file, 52
  lacked an input file they read).
- **Tests.** Written red first: the red commit failed 39 + 12 + 16 tests of the three new Node files, 11 of the satisfier's and 6 of the
  run-graph flow's, 5 of `internal/rungraph`, 2 of the pipeline, 19 of the MCP door (a stub answered a bare deferral) and the ADR test.
  `node --test render/template-manifest.test.mjs render/run-template.test.mjs render/template-run.test.mjs` (a paid-API template is a Defer with
  a typed class; an unlisted licence is refused; a template that reads input files is local-only; `list`, `get` and `readiness` are
  deterministic on a fixture catalog), the satisfier tests (a hash mismatch is refused; the check runs on a cached run; a real-file round trip),
  `internal/mcpserver/runtemplate_test.go` and `toolsprofile_runtemplate_test.go` (the compact keep-list test covers the tool), and a Go test
  that runs the real script on a tree built from the catalog fixtures. Docs: `docs/systems/mcp-server.md` ("Workflow templates"),
  `docs/flows/run-graph-manifest-satisfaction.md` ("Template runs"), `docs/systems/media-generation.md`, `render/README.md`.
- **Subgraph depth tests.** Written red first: 4 of 5 new tests of `render/template-manifest.test.mjs` failed (a template nested nine deep, and one whose
  subgraph contains itself, were run instead of refused; resolve and list agreed); the fifth, a template nested exactly eight deep, passed before the
  change and pins the boundary.
- **Model-file tests.** Written red first: the runner test (a converted graph that loads a file the manifest does not name was posted, not
  deferred) and the three `unlistedModels` tests of `render/comfy-run-graph.test.mjs` and `render/template-run.test.mjs`; then two tests of
  `render/templates-catalog.test.mjs` and two of `render/template-manifest.test.mjs` (the list lacked the instance's file and the object-form
  file, and both templates were `run`). The guards that passed before the change pin what must not move: a graph run is not compared, a file
  is matched by path, base name and case, a muted or bypassed instance is not read, and on the two hand-written templates the converter's graph
  loads only files the catalog names.
- **Embedding tests.** Written red first: 18 tests failed on the code before the change (the three override shapes and the letter-case one,
  six of `unlistedModels`, `embeddingRefs`, the catalog requirement, annotation coverage and the subgraph instance, three readiness ones,
  and the verdict of a template with a baked-in embedding). The guards that already passed pin what must not move: a prompt that only
  talks about embeddings goes through, a muted node and a note add nothing, and an annotated embedding runs. The reading and the
  resolution those tests first pinned were corrected afterwards; their tests and mutation checks are in the next bullet.
- **Embedding lookup and grammar tests.** Written red first, one per behaviour: 13 tests of `render/templates-catalog.test.mjs` (seven of the
  grammar, two of the catalog, three of readiness and one of `embeddingCovered`), 4 of `render/template-manifest.test.mjs` (an embedding held
  only in a subfolder, an annotated one in a subfolder, a name held in the root and in a subfolder, an annotated file another file shadows), 2 of
  `render/template-run.test.mjs`, and the root prose test `run_template_docs_test.go` (the docs say how ComfyUI finds an embedding and name the
  string-node limit; it refuses the first wording of the lookup, a walk through the class directories in order that matched a whole path
  only). The test that pinned "a nested listed name is not matched by its base name alone" became its opposite. Guards written with them pass
  on the new code and bite under mutation: the override check is at least as wide as the reader (a corpus), Python's whitespace set and
  float() rules, a text of 150,000 groups, a text nested 600 deep, a model file name that holds an identifier-like word, and a file under
  another class. The reader was compared with the extracted functions of `comfy/sd1_clip.py` on 150,000 generated texts (27,440 with a
  reference), no difference (it found one: float() does not strip U+001C, which `str.split()` does); that comparison ran in a scratch
  directory and is not committed. Mutations of the reader, one per scratch copy of `render/`, each fail at least one test: a case-insensitive
  identifier (twice), a bare weight stripped, no cut at parentheses, no skip of whitespace, any group tail as a weight, float() without `inf`,
  `nan` or digit underscores or with the wrong whitespace, JavaScript's whitespace, escapes not honoured, no depth bound, a spread of a
  group's pieces, and a gate on the wide matcher in the catalog and in the runner.
- **Earlier review rounds of the embedding lookup (what still stands).** Each fix had a commit of failing tests before it. A loader widget's
  embeddings file (a `ConditioningLoader`) is met by its exact path under the first root that holds it, and the prompt lookup does not apply
  to it (`readinessFor` forwards `annotated` so the run gate makes the same split). A physical file is one file however it is reached: the
  inventory records the file system's id and real path of each embeddings file, so a junction to another registered root, a link inside a
  root, a root registered inside another and a hard link are one file, and two copies stay two. A file the class does not list answers the
  name as written (`unlisted_files`). The probe names are asked against the node, and a template with no model rows that a probe blocks is
  not counted as ready by `summarizeReadiness`. The real file system tests make their folders with `scratchDir` (they had turned
  `test-scratch.test.mjs` red).
- **Embedding lookup simplified (round six).** Four review rounds had made the prompt lookup a replica of ComfyUI's set-order choice on every
  file system, and every finding was on synthetic input: in the installed package (`json 0.1.96`) the catalog holds no embedding
  requirement and no probe. The lookup is now the narrow, fail-closed one above. Gone: the case-folding probe and the inventory's
  `case_insensitive_dirs`, every rule that depended on whether a volume folds case, the choice within one directory between extensions, and the
  statuses `ambiguous` and `shadowed` (and `case_mismatch` for a prompt embedding); the loader-widget rule is unchanged. Written red first (a
  commit of tests only): 8 tests of `render/templates-catalog.test.mjs` and 7 of `render/template-manifest.test.mjs` failed on the code before
  the change: a case variant, an exact file beside a case variant, two files in one or several directories, a file beside an annotated one
  that ComfyUI tries first, a probe hit (refused as `models_missing` before), a file that answers only the SECOND probe of a prompt (the
  earlier tests lacked it: a mutant that asked only the first probe passed all three test files), the inventory's case rule and probe, and
  the order of `models_missing` before the new class. The class list of the Go door passed at once. The two real-NTFS layouts (a
  case-sensitive root holding `Foo.pt` with a junction first in the walk to a folder that folds case; a root holding `EasyNeg.safetensors`
  beside a case-sensitive subfolder holding `Zed.pt`) are tests that skip where the per-directory case flag or the link cannot be made; their
  synthetic twins run everywhere. Removed, because they pinned the dropped behaviour: thirteen tests that asked a volume or a root to fold case
  (the inventory's case rule, the probe against a real volume, a case variant answered on a folding volume, two variants in two directories, a
  root with no letter in its top-level names, the swap of each letter, the folder that holds both spellings, the per-root case rule, the
  earlier candidate winning on a folding volume, a name with capitals), the one that pinned the extension order within a directory, two
  superseded by the new tests (a name held in several directories; an annotation met only when it is the file ComfyUI opens), and in the
  manifest tests the folding io and three superseded tests of the old statuses; the rest that named the old statuses were converted. Twenty
  mutations of the new code, one per scratch copy of `render/`, each fail at least one test: the exact-case compare lowered, no identity
  dedup, a case variant read as present, more than one file read as present, a probe hit ignored, only the first probe asked, probe findings
  not added, the whole-segment match loosened to a suffix, the case flag of a file under two names taken from the first, annotation names
  not checked, the two reasons swapped, `.bin` not tried, unlisted files not candidates, the class missing from `blocking`, the gate not
  refusing the class, the gate checking it before `models_missing`, unverified entries also listed as `models_missing`, probe hits missing
  from the list, the reason missing from the entries, and the class constant misspelled; one of them (the case flag of a file under two
  names) survived the first set of tests and has a test of its own.
- **Proof gaps found by the next read of the simplified lookup.** A one-token change of each of these left every test file green and gave a
  wrong `ready` or a wrong label, and each has tests now, shown red against the change in a scratch copy of `render/`: a probe loop capped at
  the first two or three probes (a prompt with four probes and a file that answers only the last, in the catalog and the manifest test
  files, with each position walked); the annotated file compared with the file that answers a name it covers, by identity (an annotation
  `foo.pt` that covers `foo`, with `foo.pt.safetensors` and `foo.bin` on the node: ComfyUI loads `foo.bin`); a walk that stopped following
  links for the embeddings class (a link inside the root: a different file of the name behind it is a second answer, and a name held only
  behind it is found; on an in-memory io that lists one entry as a link and on real files, the latter skipping where no link can be made);
  and
  the name reported for a file reached under several names (the first in path order, not the last). The readiness summary no longer counts an
  unverified embedding as a file short (see above).
- **Manifest-side normalisation tests.** `unlistedModels` lower-cases the manifest path, turns its backslashes into slashes and drops the
  `models/<class>/` prefix, and every test manifest was lower case with forward slashes, so no test could fail on that step. Both fixtures
  (`LISTED_MODELS` in `template-run.test.mjs`, `LISTED` in `comfy-run-graph.test.mjs`) now hold a mixed-case entry
  (`Qwen-Image-Lightning-8steps-V1.0.safetensors`) and a backslash entry under a mixed-case folder, with a graph that names each exactly,
  as four separate tests. Production was already right, so they pass; each was shown to bite by mutating the step in a scratch copy of
  `render/`: without the lower-casing 5 fail, without the slash normalisation 2 fail (both backslash ones), and no pre-existing test fails
  under either.
- **Not verified here.** The package the counts below were measured on, re-scanned for unexpanded subgraph instances (only the newer copy was).
  The runner's comparison against the converter's output for the real templates under a live ComfyUI: it is tested on injected graphs, on the
  two hand-written templates with their saved listing, and by unit, and the real package was only read by the catalog (a template the
  converter loads a file for that the catalog did not name would show as a `TEMPLATE_MODEL_UNLISTED` defer on a live run).
  An embedding loaded by a live ComfyUI: the directory set and the tokenizer path are read from ComfyUI's source (0.38.0) and compared with
  its extracted functions in Python, not run in a live ComfyUI, and no template of the installed package names one in an active prompt, so the
  catalog path has no real template to be measured on. The lookup on the real model tree of a node: the measuring machine's snapshot holds
  no embedding file. The junction layout of a model drive was reproduced with a real junction in a scratch tree, not on a node. The two
  real-NTFS tests (a root with the per-directory case flag) skip where the flag cannot be set; on the machine they were written on, setting it
  was refused (access denied), so they have not run on a real volume, and their synthetic twins did. A folder registered under two spellings
  on a virtual or cloud drive (one that keeps the case it is given, or derives its file index from the path) was read as two files by the
  earlier code of this branch on a drive of that kind; at this head it is refused for the same reason by reading the code, not by a run
  on such a drive. The probe names (the name as written, the reading without weights) were not run through a live
  encoder: ComfyUI's extracted functions give the names, and which text encoder a template uses is not asked.
  One template running end to end under a GPU lease, the acceptance measurement of this tool, queued after this
  change. The production wiring of the conversion against a live ComfyUI (the `/object_info` and `/system_stats` reads in
  `comfy-run-graph.mjs`; the flow and the converter are tested with injected values, and the converter on saved listings). The time of a
  first sighting hash on a 20 GB file. The Go door's production path on a box's real tree (tested on a fixture tree and a canned script). The template run's host-RAM
  declaration against a real template under a lease on a node (tested on stat tables and sparse files through the real admission).
- **Not built.** Fleet placement of a template; model downloads (a missing model is a refusal that lists it); an acknowledgement path for a
  conditional or non-commercial template; staging a template's sample input files; custom node packs; a CLI verb and a fleet task for the tool. Later, with its trigger: the full replica of ComfyUI's embedding
  lookup (its choice between the directories that hold a name, its extension preference and the case rule of the volume), taken when the first
  real template needs it.

### Fixed - the host-RAM rule holds a commit nobody stated to an enforced commit limit below physical RAM and refuses figures that are not numbers; the staged-file, route and decision-record checks pin what they say

- **A commit nobody stated, and a strict Linux limit.** A lease that declares one figure (the media admission, the seat warm-back, a bare `gpu reserve --ram N`)
  states no commit, so its commit is the touched figure standing in for one and was judged against physical RAM less the headroom on every reading. On a reading
  whose commit limit is enforced and sits below physical RAM (Linux with `vm.overcommit_memory=2` and little swap: the limit is about half the RAM plus the swap)
  that line lies further out than the one the kernel enforces, so such a lease was admitted past it while the verdict of the same reading was OVER. The bound of a
  commit nobody stated is now the nearer of the two, `min(physical RAM, commit limit)` less the headroom, when the limit is enforced. Windows (the limit is physical
  RAM plus the page file, so above it) and a limit the OS does not enforce keep the physical line. A commit above that bound is impossible and says which line.
- **The surfaces follow the line.** The refusal and the impossible sentence name the commit limit when it is the line that refused. `unstated_commit_room_gib`
  in the `host_memory` block is the room under the same line. The loud OVER lead (`gpu status`, the brief line of `offload_status`) said less than the note under it:
  when the verdict rests on the commit charge above physical RAM alone, it now adds that a lease that states its commit is judged on the commit limit instead (or
  not at all where the OS enforces none), which the rule admits; the block carries the same words as `stated_commit_note`. A reading at or near an enforced limit,
  or OVER on the available memory, adds nothing.
- **Figures that are not numbers.** `NaN` compares false against everything and Go's `max(NaN, 0)` is `NaN`, so a declaration of it fell through every test of the
  rule and was admitted (and `-Inf` was read as "declares nothing"). The rule now refuses a declared figure that is not finite as impossible, makes a lease wait
  when a figure it compares against (the reading, the headroom, what running leases have yet to load) is not finite, reads such a reading as `unknown`, and counts a
  `NaN` load as declaring host RAM so that it reaches the rule. The hidden `gpu hold` verb checks `--ram`, `--ram-commit`, `--ram-wait` and `--ram-wait-commit`
  itself, as `gpu reserve` does; a `-Inf` commit used to be held.
- **Wording.** The `--ram-commit` help and the operator guide said a stated commit is judged on Linux only with `vm.overcommit_memory=2`; a mode that cannot be read
  counts as strict, so it is judged there too, and both now say so. The lease guide read "fail at once the page file has reached its maximum" and reads "fail once".
  The scan that refuses retired wordings gained these.
- **The refusal for an unreadable lease record says what it rests on.** When the heartbeat of the holder cannot be told (a rename is installing it, or it can be
  neither read nor examined) no sign of life was seen: the holder is only not shown to be gone. The refusal claimed a heartbeat or a write within the heartbeat TTL
  and said the lease is held until the heartbeat goes stale. It now says the heartbeat cannot be told and that the hold ends when it can, when a staged one ages out,
  when the holder lets go, or at `gpu release`. A sign of life within the TTL keeps its sentence.
- **Pins on the staged-file handling, no behaviour change.**
  - A staged heartbeat with no live name beside an unreadable whole-node record counts as a heartbeat that cannot be told only while the staged file is younger than
    `stagingFresh`: just under the bound the record is held, just over it and at ten minutes it is debris and the node is free. The card-record twin does the same
    for `gpu release` with no epoch and for the listing of records that cannot be read. A staged heartbeat beside a live one that reads is not unknown.
  - Every rename of a lease file goes through `renameReplacing`; a direct `os.Rename` anywhere else in the package is named (the drift test read the
    `renameReplacing` call sites only, so a new writer with a direct rename went unseen).
  - The Node launch-marker writer stages under the name `stagingPath` gives a marker, checked from the Go side against its source and from the Node side against the
    names the readers look for, so a marker mid-rename cannot read as no marker and a dead wrapper's lease be reclaimed with its instance running.
- **The fleet node's route check covers a handler wrapped around the ingress guard.** The tables of the credential tests are complete by construction only if no
  handler answers for a path without registering it. The source test now also holds what `Handler` returns (the one return, the `netguard.IngressGuard` call
  around the mux) and what the node's `http.Server` serves (`s.Handler()` exactly, built by `httpServer`); a second `http.Server`, one with no handler, a handler
  around either, and `http.ListenAndServe` and its siblings are named.
- **A decision record.** The record for the overflow of a media call said the graph door is open to any peer. It carries the dated amendment, pointing at the
  decision for the fleet bearer, that every record calling a lane open carries, and the lint that requires the amendment now matches that wording too.
- **How it was proved.** Red first, with the failure lines in the commit messages: the admission rule at a limit below physical RAM (refusal, boundary,
  pending, impossible, and the Windows and unenforced controls), the room key and the OVER lead (`internal/gpucards`, `internal/mcpserver`), the non-finite figures
  (rule, verdict, hidden holder), the help and guide wording, the refusal sentence, the route check rows on the fixtures and on the node's real sources, and the
  amendment lint. The pins that pass on the code before this change (the staged-file bound, the card record, the staged heartbeat beside a live one, the direct
  rename, the marker writer, the stated-commit flag in the deferred-reserve split and in the card allocator) were each shown to survive a one-line edit that removes
  what they pin and to go red once they exist.
- **Not verified here.**
  - No lease was taken and no seat was loaded: every test runs against a stand-in host reading.
  - The strict Linux path has no live host: both Linux nodes read are in mode 0, so the new bound is exercised through the rule's inputs and the reader seam only.
  - The Windows-only staged-file behaviour (the rename gate on a real clock) ran on the local Windows host through targeted tests, not on a loaded runner.

### Fixed - the amd-gcn seed records the ACE-Step 1.5 licence as the MIT its source states instead of "not verified", and the licence map says what each ACE-Step repack states (register ACE-LICENCE)

The amd-gcn profile's notes said "ACE-STEP LICENCE IS NOT VERIFIED" and left the music lane's licence unset, a plan page assumed Apache-2.0, and the licence map tagged both Comfy-Org ACE-Step repacks `apache-2.0`
without saying how that relates to the model they repackage. Read at the sources on 2026-10-18:

- **The ACE-Step 1.5 project.** The `LICENSE` file of its GitHub repository is the MIT text ("Copyright (c) 2026 ACEStep"), and its README says the project is licensed under MIT.
- **The model repository `ACE-Step/Ace-Step1.5`.** The Hugging Face API returns `cardData.license` `mit` (tag `license:mit`), the card's own line reads "License: [MIT]", and the card says the generated music may be used commercially.
  The model repository holds no `LICENSE` file (the raw URL answers 404), so the card and the GitHub file are the sources.
- **The package the seed binds.** `audio-cpp/audio.cpp-gguf` is tagged `license:other` at the repository level, and its README table lists the original-model licence of `ACE-Step1.5-GGUF` (family `ace_step`) as MIT;
  audio.cpp's model licence reference lists `ace_step` as MIT with commercial use allowed.
- **The repacks the map names.** `Comfy-Org/ace_step_1.5_ComfyUI_files` states `apache-2.0` and names `ACE-Step/Ace-Step1.5` as its base model, so it states a different licence from the model it repackages.
  `Comfy-Org/ACE-Step_ComfyUI_repackaged` states `apache-2.0` and repackages the ACE-Step v1 checkpoint (`ACE-Step/ACE-Step-v1-3.5B`), whose card states `apache-2.0` too.

What changed:

- **`setup/templates/profiles.json` (amd-gcn notes) and the generated `docs/tiers/amd-gcn.md`.** The unverified clause is now the verified record: MIT, with the three sources above. The page is generated from the notes
  (`TestTierDocsAreCurrent`); the same text was written to both.
- **`render/templates-license-map.json`.** Each repack is tagged exactly as it states itself (`apache-2.0`, class `permissive`, unchanged), `fetched_on` moves to the re-fetch (2026-10-18), and a `note` on each says what its
  base model states; the 1.5 repack's note says the tag is the repo's statement and not the base model's. The top-level `evidence` text says the two entries were re-fetched.
- **`setup/install.ps1`.** The comment above the amd-gcn media pins no longer says the licence is unverified.
- **`internal/tierseed/amdgcn_media_seed_test.go`.** The assertion that the notes call the licence unverified now asserts the verified MIT record (and that the old clause is gone); it fails on the unmodified profile.

What did not change, and why: **no `commercial_use` key is seeded for the music lane.** The audio lanes (`audiocpp_*`, `musicgen_engine`, `voicegen_engine`) have no `license` or `commercial_use` key in the config schema, and the
seed test forbids a licence key on them, so the record lives in the notes. Adding a key would be a schema change with its own design (ADR 0058 tags image, edit and video families only); it is not part of this change.
The two repack tags stay `apache-2.0` because that is what each states. Not verified: the Hugging Face API and the raw files were read once, on one day; a later change of any of them is not seen until the entries are fetched again.

### Fixed - a structured re-pack that counts upward is read as a loop, and the retry is told not to repeat

- **What was wrong.** A seat writing a grammar-constrained re-pack can run out of real items and count: `"349", "350",
  "351", ...`. Every item differs from the one before, so neither the byte-level repeat test nor the line-block test in
  `degenerateTail` had a block to find, and the cut was filed as "the budget was too small". On a delegated run of
  2026-10-15 (a 9B seat, a 4,729-character answer) that sent the second request to the 8,192-token cap with the same
  sampling; the seat counted on to 1483 and that request spent 145 s of a 197 s re-pack, after which the attempt told
  not to repeat finished the object in 14 s.
- **What it does now.** `degenerateTail` reads one more shape, last, so every output the earlier tests named keeps its
  words: a run of numbers that rise by exactly one, with the same text between every pair, that spans at least
  128 bytes, has at least 12 numbers, and reaches the end of the output (only the start of the next item follows the
  last number). It is filed as `degenerate (counting up one at a time, N numbers from A to B)`, so the retry is the
  conditioned one (frequency penalty and the do-not-repeat sentence) at the budget the first request had, not an
  escalation to the cap. The 12 and the 128 are chosen, not measured. The limit is stated in the code: it counts by one,
  so a loop that counts by two, counts down, or carries other digits in each item is read as before.
- **Tests, red first.** `TestDegenerateTailReadsAMonotoneCountingLoop` (seven loop shapes: quoted numbers on one line cut
  inside an item, inside the separator and exactly after a number, across a power of ten, a label and a number on each
  line, bare numbers on each line, unquoted numbers; and eight spared shapes: three years closing a list, nine
  consecutive numbers, twenty-five years that close the list, a count followed by prose, a numbered list of distinct
  items, a count that restarts, numbers that jump, ordinary prose with digits) and
  `TestRunAgentTaskRepackAfterACountingLoopIsNotEscalatedToTheCap`
  (end to end against a fake seat, with a fixture that is first shown to be escalated when the loop is not recognised).
  On the unmodified code both failed: the seven loop shapes read `degenerateTail = ""`, and the second attempt was a
  plain request to the cap (`the attempt after a counting loop is not conditioned against repeating`). Six mutations of
  the detector were then run against the table (no end-of-output check, no same-text rule, no span floor, a count floor
  of 5 for 12, the cut item not dropped, a step other than one); two survived the first table (the same-text rule and the
  count floor) and three cases were added that fail under each (eleven numbered lines are spared and twelve are read, and
  a numbered list of distinct items that ends on three identical ones is spared), after which all six are caught.

### Changed - every tier that binds an agent model states its agent completion budget (D-24)

- **What changed.** `TestAReasoningSeatSeedsItsCompletionBudget` walked only the tiers whose vLLM seat declares a
  `reasoning_parser`; four more tiers that bind an agent model (`blackwell-32`, `blackwell-48`, `blackwell-72`,
  `ampere-6`) seeded no `agent_max_tokens` and inherited the loop's 1,024 without saying so. The new
  `TestEveryAgentSeatingTierStatesItsCompletionBudget` walks every tier that binds an agent model, in its seed or in a
  RAM overlay, and requires one of three statements: a seeded `agent_max_tokens`, `agent_thinking: "off"` (the
  exemption), or the new tier-level marker `agent_budget_policy: "loop-default-chosen"`. A tier whose vLLM seat declares
  a `reasoning_parser` may use neither the marker nor the exemption; the marker is refused beside a number, beside the
  exemption, on a tier with no agent model, and with any other value. `TestBudgetGuardRules` pins each rule on a
  synthetic tier.
- **The marker is chosen, not measured** (operator decision D8). The four tiers above carry it, their pages in
  `docs/tiers/` say so in a "Completion budget" paragraph (rendered by `internal/tierdocs`), and the field is
  documented in `profiles.json` `_fields` and in `docs/systems/setup-installer.md`. It is not a `config_seed` key and
  never reaches a node's `config.json`. A seat window that measures a budget replaces it with a seeded
  `agent_max_tokens`.
- **Rollout note.** The marker changes the four tiers' `profiles.json` entries, so a serving config rendered from the old
  entry reads `STALE(profiles_entry_sha256)` in `audit-yaml --against-render` until it is re-rendered.
- **Tests, red first.** On the unmodified code the widened guard named exactly the four tiers
  (`tier "blackwell-32" binds an agent model and states no completion budget`, and `-48`, `-72`, `ampere-6`), and
  `TestAMarkedTierPageSaysItsBudgetIsChosenNotMeasured` failed for each marked tier before the page rendered the note.

### Changed - `ledger` says a total that reaches back before 0.117.7 undercounts (D-96)

- Before 0.117.7 the ledger priced the tokens a local seat generated at zero (the estimated Opus value was the input
  rate only), so a dollar figure summed over older rows is an undercount. The history is not restated, by design, which
  makes the line under the figure the place to say it. `local-offload ledger` now prints, under `tokens kept local
  (est.)`, `note: rows written before 0.117.7 (2026-09-14) priced generated tokens at zero, so a total that reaches back
  before then undercounts; those rows are not restated` whenever the window can reach back before the fix: a lifetime
  read, or a `--since` long enough to cross 2026-09-16 (the cut-off is one UTC day after the release, chosen, because a
  ledger row does not record the build that wrote it). A `--since 1` read prints nothing extra.
- **Test, red first.** `TestLedgerSaysLifetimeTotalsUndercountRowsBeforeOutputWasPriced` failed on the unmodified code
  (`a lifetime ledger read does not carry the pricing caveat`).

### Changed - the docs say which instrument answers which question (D-73)

- `docs/systems/opencode-integration.md` (the instrument row) now says that the dispatch-log scoreboard measures the
  lead's effort and has the lead's own turns as its denominator, and that the share gate and every savings figure read
  the ledger (`origin_session`, `cards_tokens`) with tokens as the denominator, so the two are never compared as one
  number.

### Fixed - the card-only render runners refuse two calls up front and say why: an unkeyed runner under a two-card lease with no `--placement multicard` (PF-4), and a canvas above the 2512 Q5_1 recipe's pixel cap (PF-3)

Two misleading or missing refusals of the render runners, found in the media session of 2026-10-15 (registers PF-3 and PF-4). Both are in `render/`; no Go code changes.

- **PF-4, the defect.** A still run under `gpu reserve --devices <a>,<b>` without `--placement multicard`, aimed at a non-default ComfyUI endpoint (`--api` or `COMFY_API`) that nothing answered on, failed as
  `COMFY-ENDPOINT-DOWN`. That line tells the operator to start ComfyUI on the port or to key the instance (`COMFY_INSTANCE`, `COMFY_CARD_UUID`), and a card key pins ONE card, so it does not say what is missing:
  only `--placement multicard` keys the pair's own instance and launches it on its own port.
- **PF-4, the fix.** `ensureComfy` (`render/comfy-lifecycle.mjs`) answers `COMFY-PLACEMENT-MISSING`, which names the two leased cards (`GPU_LEASE_DEVICES`) and `--placement multicard`, when the lease holds exactly two cards, the
  call carries no multicard launch and the endpoint it was aimed at does not answer. Nothing else moves: an endpoint that answers is reused as before, one or three leased cards and a keyed instance keep their lines, the
  default endpoint launches as before, and nothing is launched in the refused case (it never was). The refusal still comes after the single probe of the endpoint, not before it, so a ComfyUI someone started there is reused.
  A caller that matched the old text on this case matches `COMFY-PLACEMENT-MISSING` now (nothing in the harness matches either).
- **PF-3, the defect.** The `qwen-image/gguf-q5_1` row of `render/multicard-recipes.json` (the 2512 Q5_1 GGUF across two cards, basis `predicted`) ran out of memory in the sampler on its first live run, at 928x1664
  (1.54 MP, on the storage card, 56 s in). The row held any canvas, so a call at that canvas, or at no size at all (the qwen-image default is 1328x1328, 1.76 MP), took both cards and failed late.
- **PF-3, the fix.** The row carries `maxPixels: 1472700` (1.47 MP) and `maxPixelsNote`; a new `canvasRefusal` (`render/multicard-recipes.mjs`) turns a canvas above it into a refusal that names the row, both sizes, the
  cap, that it is chosen, and the flags to change (`--width` and `--height`, or the single placement). It is enforced where the size is known: `buildRenderGraph` (`render/comfy-render.mjs`, which every path to a
  card-only render passes, one job of a `--batch` included, with the family default resolved) and, for a single `comfy-generate` call that names its canvas, `planImageMulticard` (`render/multicard-image.mjs`),
  before the lease's cards are read and before ComfyUI starts. The single placement is not held to the cap, the edit rows keep their `maxMegapixels`, and the row stays `predicted`.
- **The cap is chosen, not measured.** No canvas of this row has been measured on two cards. 1.47 MP is the largest canvas the row's evidence shows a same-size Q5_1 GGUF running on two cards (the 2511 edit, every weight on
  the storage card, 0.3 GiB free: "too thin for production"), and it sits below the canvas that failed. The OOM was on the storage card, which argues that the row's storage figure, not its activations, is what is wrong
  at that canvas. A measured arm at a larger canvas, or a re-split that fits 928x1664, replaces the cap; the existing default-size multicard call is refused until then (`--width`/`--height` below the cap).
- **Not done.** There is no refusal at the typed door (`internal/pipeline`, `internal/hostneed`): a request that names its size reaches the runner, which refuses it after the pair was leased. `render/README.md` and
  `docs/systems/media-generation.md` do not describe either refusal yet.
- **Tests (red first).** `render/comfy-unkeyed-api.test.mjs` (4 tests: the refusal names the placement and both cards; an endpoint that answers is reused; one or three cards, a keyed instance and a multicard launch are
  unchanged) and the new `render/multicard-canvas.test.mjs` (13 tests, 7 of the first 10 red on the unmodified code; the others are guards). Mutants of the fix that the tests catch: the launch exemption dropped, "exactly two" turned
  into "two or more", no pair at all, the cap check dropped from `buildRenderGraph`, from the planner and from `comfy-generate`, `<=` turned into `<`, the no-cap guard dropped, the batch given the shared canvas, and the
  non-number guard dropped. `render/multicard-builders.test.mjs` names a 1024x1024 canvas in the one test that built the multicard graph at the default size.

### Fixed - the vLLM seat launcher mounts the cache-server share at the store address with the lowest ping round-trip time when several of its addresses lie on the pinned network

Residual of register B-55, in `setup/templates/vllm-seat/seat_fg.sh` (shell rendered verbatim into the seat, so one file; no renderer and no installer changes). The previous B-55 fix mounted
the FIRST mDNS answer inside the pinned source address's IPv4 network. When the store host has two answers on the SAME network, a wired address and a Wi-Fi address, "first inside the network" is
arrival order, and the Wi-Fi path is about ten times slower for writes, so the cache tier degraded.

- **The fix.** With more than one distinct answer inside the pinned network, `l2_pick_address` measures each candidate's minimum round-trip time with
  `ping -I <source address> -c 5 -i 0.2 -q -W 1 <address>` (the first number after `=` on the `min/avg/max` line, so it reads iputils and busybox summaries) and mounts the lowest. Each ping runs under
  `timeout -s KILL 3`, one after the other, so the measurement takes at most 3 s per candidate and a start can never hang on it. Equal minimums go to the earlier answer. With exactly one answer inside the
  network nothing changes and no ping runs; an answer outside the network is never pinged, whatever its time would be.
- **Why the minimum.** Measured on the reference workstation with `ping -c 5 -i 0.2 -q`, three runs each: the wired address had a minimum RTT of 0.425-0.477 ms (average 0.57-0.62 ms), the Wi-Fi address a
  minimum of 0.983-2.288 ms (average 1.5-26 ms). The minimum separates them by more than 2x on every run; the average is noisy on the Wi-Fi path.
- **Fallback.** A candidate whose ping fails (no reply, cut off by the timeout) shows `no reply` and is never chosen over one that replied. When ping is missing (`not measured`), every ping fails, or no time
  can be read from its output (`RTT unreadable`), the choice is the first answer inside the network by arrival order, the rule before this change. The `seat_fg:` line says which rule chose and lists
  each candidate, for example `mDNS answers: A B C, inside N/P: A (min RTT 0.43 ms) B (min RTT 1.10 ms); chose A, the lowest round-trip time`; the fallback reads
  `chose A, the first inside the network in arrival order (round-trip times could not be compared: <why>)`, with three reasons (ping is not available on this box; no candidate replied to ping; no round-trip time
  could be read from ping's output), and a single replier reads `chose B, the only candidate that replied to ping`. A one-answer line is byte-identical to before.
- **Limit, stated.** The round-trip time is a heuristic for the better path, not a throughput measurement: a store whose fast path has a higher latency than its slow path would be picked wrong, and a store whose
  fast path drops ICMP loses to a slow path that answers it. `SEAT_L2_MOUNT_SRC` naming a reserved or static address (an IPv4 literal) or a name that is not `.local` still overrides everything: nothing is looked up
  and nothing is pinged. A share that is already mounted is still left alone (the address is chosen only when the share is mounted), so a start after this change does not remount a share an earlier start put on
  the Wi-Fi address; unmount it while no seat uses it and start the seat again.
- **Test seam.** `SEAT_FG_TEST_PING_CMD` names a command that stands in for ping (called as `<cmd> <source address> <address>`; it prints a minimum RTT in ms, or exits non-zero for no reply). It is documented in the
  script with the other two seams, is read nowhere else, and nothing in a rendered seat sets it.
- **Tests (red first).** `seat_fg.kv-and-store.tests.sh` gains 24 cases against two ping stand-ins (the seam, and a `ping` found on `PATH` that prints what iputils or busybox print; the real `ping` is never reached, and the
  case without ping runs on a `PATH` that has none): the second or the first or the last or the middle candidate lowest, times compared as numbers (12.5 above 9), a tie, a no-reply first, second or one of three, every
  ping failing, a ping command that does not exist, no ping on `PATH`, unreadable output, a hanging ping cut off at 3 s (both shapes), the exact ping command line and the minimum taken instead of the average
  (a candidate with minimum 0.45 and average 26.0 beats 1.00 and 1.20), a busybox summary, one answer inside the network (no ping, both shapes), answers outside the network never pinged, and `SEAT_L2_MOUNT_SRC` as an
  address literal or a non-`.local` name (no lookup, no ping). On `origin/main`'s launcher 20 of the 24 fail; the other 4 are guards that pass on both sides (the one-answer and the `SEAT_L2_MOUNT_SRC` cases), and all
  49 earlier cases pass on both. The existing case "the FIRST answer inside the network wins" keeps its assertions and is renamed to say what it now proves: with no round-trip time to compare, the first one wins.
  Mutants of the launcher, each caught: the highest time taken, a tie going to the later answer, no source address on ping, 3 probes instead of 5, the average read instead of the minimum, no timeout on ping, no timeout on
  the seam, every answer pinged and not only those inside the network, a failed ping counted as 0, the fallback taking the last answer, unreadable output and a missing ping both reported as no reply, a single in-network answer pinged too, the single-replier wording
  dropped. The Go wrappers (`launcher_kv_store_run_test.go`, `launcher_kv_store_pins_test.go`) name all 73 cases and pin the ping line as one whole command, its timeout, the strict comparison, the one-answer branch, the
  minimum read and that ping is started in exactly one place.
- **Docs.** `docs/OPERATOR-GUIDE.md` and `docs/systems/cache-server.md` describe the tie-break, the fallback and the limit in place of the old "cannot tell them apart" paragraph.
- **Not verified here.** No live store and no real network: every ping in the tests is a stand-in, and the figures above are the reference workstation's own measurement. The real `ping` output shape was read on a
  loopback address only.

### Fixed - the rendered Windows seat stubs serve every Windows seat of the tier, so a box with two Windows seats no longer needs a hand-made stub (register B-57)

`seat-cmd.ps1` and `seat-cmdstop.ps1` (`setup/templates/vllm-seat/windows-wsl/`) are one pair of files for every Windows seat on a box: each seat's llama-swap entry
runs the same file from the same seat directory and passes its own seat id. The render baked ONE seat's values into them, so the stub could not serve a second seat.

- **The defect.** `seat-cmd.ps1` waited for `__SEAT_ID__` (the model id the seat serves) in `/v1/models` on `__PORT__`, both filled in for the seat the render was run for.
  A second seat's `cmd` passes its own seat id to the same file, so its stub waited for the first seat's id for its whole load budget, then exited 4. A box with two Windows
  seats on one port therefore ran a hand-made copy of the stub, keyed by a map from the seat argument to the served id and exiting 5 on an unknown seat. That copy has none of
  the template's later fixes: the crash cleanup, the stop marker and the stop-result read.
- **The change.** Both stubs carry a table, one row per Windows seat: seat id (the argument the entry passes) to the id served, the port and the load budget (the seat's
  health-check timeout). `Spec.ArtifactsWith(templatesDir, runtime, seats)` renders it from the rendered seat plus the other Windows seats given; `Spec.Artifacts` is unchanged
  and renders a table of one. `install vllm-seat` passes the tier's `extra_vllm_seats` that start through WSL. The rows are sorted by seat id and do not depend on which seat the
  render was run for, so rendering the seats one after another writes byte-identical stubs and the last render drops nobody. The file's other behaviour is untouched: crash
  cleanup, stop marker, bounds, exit codes 2, 3 and 4.
- **A seat the table does not hold is refused.** The stub writes `unknown seat '<arg>': this stub serves <ids> - nothing started` to `seat-cmd.log` (a fixed name, because the
  argument is not trusted into a file name) and exits 5, before it starts the task or asks a port. `seat-cmdstop.ps1` does the same before it writes the stop marker or starts the
  stop task, so a misnamed entry cannot leave a marker that makes a later crash look like an unload. The render refuses, before reading anything from disk, another seat that
  starts through systemd, an id that is not a seat argument, a port out of range, an id given twice with different values, and any other seats for a seat that has no stub.
- **Deploying it.** Re-render and deploy BOTH stubs (they agree on the table and on the marker name). The seat argument must be the seat id the entry passes, as the rendered
  entries do; a hand-made entry that passes a short name now exits 5 instead of waiting for an id it was never given. `install vllm-seat` still writes the env file and the
  registration script of the lane seat only: an extra Windows seat's own are not rendered by it, and the note it prints for such a seat now says so instead of asking for a systemd unit,
  wrapper scripts and polkit rule that a Windows seat does not have (an extra seat that starts through systemd keeps its note).
- **Limit, stated.** The table holds the seats the tier declares. A tier cannot declare a seat on other cards than its lane seat (`extra_vllm_seats` are alternatives of the lane
  seat), so a seat of that kind on a box still needs its row added by hand until the tier can declare it. Not verified: the stubs under llama-swap as SYSTEM on a real Windows box.
  The PowerShell-driven tests run under whichever PowerShell the test host has and skip without one; the Linux gate runners used had none, so those tests skipped there and only
  the Go-only tests ran. The rendered stubs were instead run by hand, under Windows PowerShell 5.1 and PowerShell 7, with the same drivers.
- **Tests (red first).** `internal/vllmseat/seat_stub_seat_table_test.go` renders two seats on two ports with different load budgets and runs the RENDERED stubs under a PowerShell
  driver with a simulated clock: each seat argument probes its own port, waits for its own id (another seat's id on its port is not it) and keeps its own load budget; an unknown
  seat exits 5 with nothing started, nothing asked and no file named after it; the stop stub watches its own seat's port and writes only its own marker. A Go-only test pins the table
  rows in both files, byte-identical output whichever seat the render is for, the sort order, and the refusals. `install_vllmseat_wsl_siblings_test.go` runs the command over a tier with a
  second Windows seat and a systemd seat: the stubs hold the first two and not the third, and a one-seat tier's stubs hold one row. The existing crash-cleanup driver now renders the seat it
  runs the stub for (`pp3`) instead of passing a seat argument the stub was not rendered for. On `origin/main` the new Go-only tests fail (the root-package ones as they stand; the vllmseat ones against a shim that gives the new
  entry point main's behaviour). By hand, the stubs rendered from `origin/main` for one seat: a second seat probed the first seat's port and either came up on the first seat's id or waited
  out its load budget and exited 4, an unknown seat started a task and exited 0, and the stop stub wrote a marker for it; the new stubs do what the tests above assert. The 12 scenarios
  of the existing crash-cleanup driver (crash, unload marker, task ended early, a live launcher, every stop-task bound and failure, the three marker failures) give call logs identical to
  `origin/main`'s stubs, under both PowerShells and with the template's line endings either LF or CRLF.
