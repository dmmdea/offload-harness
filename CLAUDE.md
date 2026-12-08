# CLAUDE.md — agent orientation map for offload-harness

Local-first Go harness that delegates bounded agent contracts, code review, web research,
multimodal/media generation, and NPU/accelerator work across local GPUs and tailnet fleet nodes.
Its primary lane is the **agent seat** (vLLM or llama.cpp sized per hardware tier to utilize the
GPUs and accelerators each tier provides); legacy single-shot Gemma-4 text cascade verbs
(`summarize`/`classify`/`extract`/`triage`) remain supported for backward compatibility, though the
text cascade is retired as the primary offload lane. Ships as a CLI, an **MCP server**
(`local-offload`), and a standalone **coding agent** (`local-agent`). Local lanes never call cloud;
when a seat cannot satisfy a contract it returns a structured **defer** and the caller handles it.
(`offload_nim` is the one remote model surface — an explicit, caller-invoked side channel that
nothing escalates or falls back into.)

## Components & ports

| Binary / service | Role | Port | Config | Health check |
|---|---|---|---|---|
| `llama-swap` (fronts llama.cpp / vLLM seats) | Serves local model seats | `127.0.0.1:11436` (or behind `seat-proxy`) | `$OFFLOAD_HOME\llama-swap.yaml` | `local-offload doctor` → `health: OK` |
| `local-offload seat-proxy` | Lease-enforcing reverse proxy fronting `llama-swap` (blocks direct loopback callers from loading models onto leased cards) | `127.0.0.1:11436` → upstream `:11437` | reads machine-wide GPU lease state | `GET /health` |
| `local-offload` | Offload CLI + MCP (stdio) | — (talks to :11436) | `~/.local-offload/config.json` | `local-offload doctor` |
| `local-offload fleet-serve` | Tailnet fleet worker (agent, media, vision, STT, forecast, accel) | `<tailnet>:18811` | `~/.local-offload/config.json` | `GET /fleet/health` |
| `local-agent` | Coding-agent loop; one-shot, `--queue`, or `--serve` | `127.0.0.1:18800` (serve, OPTIONAL, OFF by default) | shares harness config; flags | `curl 127.0.0.1:18800/v1/models` |
| OpenWebUI | Chat GUI over the agent (OPTIONAL) | `127.0.0.1:8081` | env in `scripts/openwebui-stack.sh` | `curl 127.0.0.1:8081/health` |

The `--serve` endpoint is **unauthenticated** and drives write/GitHub tools → **loopback-only**;
`--listen-trusted-network` is required to bind beyond loopback (loud warning).

## Model seats (served by llama-swap on :11436)

Each hardware tier in `setup/templates/profiles.json` declares the seats that use its GPUs and
accelerators (see `docs/tiers/README.md`).

| Seat / Alias | Config key | Role |
|---|---|---|
| Tier agent seat (e.g. `qwen3.8-27b-vllm` / `agent-pool`, `qwen38-27b-gsq-vllm`, `qwen3.5-4b`, `mimo-9b`) | `agent_model` / `layers` | **Primary lane** — agent contracts, review, research, and coding loops (`agent_delegate`, `offload_ask`, `agent_run`, `offload_review_diff`, `offload_research`). |
| `embeddinggemma` | (memory stack) | Embeddings. |
| `embeddinggemma2` | (memory stack) | EmbeddingGemma-2; opt-in per tier (`include_embeddinggemma2`), with its multimodal projector on the memory authority's tier and text-only (`embeddinggemma2_projector: false`, no `--mmproj`) on replicas; no aliases, beside `embeddinggemma`. |
| `qwen3-vl-32b` / `qwen3-vl-8b` / `qwen3vl-4b`, `whisper-stt`, `whisper-stt-hq` | `vision_model` / `ocr_model` / `stt_model[_hq]` | Vision, OCR, and speech. All opt-in and DERIVED: a tier declares a `media_seats` entry, which renders the llama-swap seat and writes the binding together. No seat, no binding, route defers. |
| `timestral-209m` (aliases `forecast`, `timestral`) | `forecast_model` | Time-series forecasting (`offload_forecast`; Timestral-209M, torch, fp32). A llama-swap media seat of kind `forecast`, DERIVED like the vision and speech seats: resident on tiers with cards of 16 GB or more, swappable on `ampere-8`/`blackwell-8`/`ampere-6`, unseated elsewhere (those boxes forward to a fleet node). Runtime placed by `local-offload install forecast`. |
| Legacy cascade (`gemma4-e2b`, `offload-e4b`, `gemma4-26b-a4b`) | `triage_model` / `model` / `escalation_model` | Retired as primary offload lane; kept for backward compatibility with single-shot text verbs (`summarize`/`classify`/`extract`/`triage`). |

On a COMPOSITE box (ADR 0052 — such as `blackwell-3x16`, `blackwell-4x16`, and `ampere-16`)
these aliases are not the whole story: the box declares device LAYERS, and placement picks the
layer and seat per task, recording it on every result as `placed`. "Tier" in that sentence is the
HARDWARE tier, not a legacy cascade rung — `docs/systems/composite-tier.md` keeps the two apart.

## Golden commands (all verified on this machine)

```bash
go build ./...                         # build everything — must stay green
go vet ./...                           # vet gate
# The test suite (`go test ./...`) is run by CI, which is the gate: do not run it by hand (AGENTS.md, Testing rule).
```

```powershell
# Point at the setup config so the tier table reads the served offload-family aliases.
local-offload --config setup\templates\config.json models     # -> tier routing table
local-offload --config setup\templates\config.json doctor      # -> "health: OK" + each alias OK
local-offload --config setup\templates\config.json ledger --since 1   # token-savings JSON
echo "some text" | local-offload --config setup\templates\config.json summarize - --max-points 3 --json
```

```powershell
# Install / verify the stack (Windows):
pwsh -NoProfile -File setup\detect.ps1      # backend verdict JSON
pwsh -NoProfile -File setup\install.ps1     # newest published binaries + models + Go build (versions are never pinned: the installers resolve the newest complete build from the publisher and verify its digest; floors live in setup/floors.json, ADR 0099)
pwsh -NoProfile -File setup\selftest.ps1    # receipt JSON: verdict pass|warn|fail
# Start it:
& "$env:OFFLOAD_HOME\llama-swap\llama-swap.exe" --config "$env:OFFLOAD_HOME\llama-swap.yaml" --listen 127.0.0.1:11436
```

```bash
# Coding agent (from repo root, after `go build -o local-agent ./cmd/local-agent`):
local-agent --root . --base http://127.0.0.1:11436 --max-steps 4 "list the files and summarize README.md"   # read-only one-shot
local-agent --profile edit --allow-write --allow-overwrite "rename oldName to newName in util.go"            # narrowed toolset + few-shot
local-agent --two-tier --allow-write "add a pricing section to index.html"                                   # architect(26B)->editor(E4B), one swap
local-agent --serve --listen 127.0.0.1:18800 --base http://127.0.0.1:11436                                   # OpenAI server
# Legacy WSL/NVIDIA GUI stack:
bash scripts/openwebui-stack.sh
```

## Agent tools & flags (component map)

Tools live in `internal/agent/`. Read-only by default: `list_dir`, ranged `read_file`
(`offset`/`limit`, `tools.go`), `search_files` (regex/glob, 100-match cap, `greptool.go`),
`summarize_file` (offload digest, `tools.go`), the in-process `offload_*` cascade. Opt-in (each
behind an `--allow-*`): `write_file`/`edit_file`/`delete_file`, `web_fetch`, `web_search`, `run`
(`runtool.go`), `run_shell` (`shelltools.go`, **Linux only**), the `github_*` tools. Working memory:
`update_plan` + AGENT.md loading (`worktree_memory.go`, re-inject cadence). Profiles + exemplars in
`profiles.go`; two-tier architect/editor in `twotier.go`; transcript compaction in `compaction.go`.

Key flags (all `--allow-*` OFF by default): `-ctx-tokens` (default 0 = AUTO: probe the endpoint's
live `n_ctx`, 8192 fallback; an explicit value overrides the probe with the served `--ctx-size`),
`-profile general|edit|build|research|github` (narrows tools + adds a tuned
prompt/exemplars; can only narrow — UNSET resolves to config `agent_profile`, then
`general`, so a small-seat tier seeded with a narrowed profile gets it without the flag), `-allow-run` (the allowlisted direct-exec `run` tool),
`-allow-shell` (Linux-only `run_shell`), `-two-tier` + `-architect-model` (default `gemma4-26b-a4b`)
/ `-editor-model` (default `offload-e4b`). `--profile` and `--two-tier` conflict only for a
**non-default** profile — `general` or empty coexists with two-tier, which sets its own toolsets.

## Invariants — DO NOT BREAK

1. **Grammar-reliable serving flags.** Universal on every task-serving llama.cpp entry, every backend:
   `--jinja --reasoning off`, **no MTP/draft**. Never `--json-schema` / `response_format` on llama.cpp — they
   crash the model; the harness passes a raw GBNF `grammar` field (vLLM seats use `structured_outputs`, and
   Strata seats declared in `strata_seats` use OpenAI `response_format: {type: "json_schema", ...}` with
   thinking disabled). `--reasoning off` is mandatory on llama.cpp task seats or output comes back empty. **Profile-driven, NOT universal:** `--cache-type-k/v` is `q8_0` on 13 of
   20 profiles (`f16` only on blackwell-48/72, maxwell-3, amd-rdna3, amd-gcn, cpu and rockchip-rk3588; K and V always symmetric, and
   `q8_0` V requires flash-attn on), and `--flash-attn` is on for every GPU profile (`amd-gcn` joined 2026-09-20, measured;
   `rockchip-rk3588` serves no llama.cpp entry: llama.cpp Vulkan faults its Mali GPU, measured), and omitted entirely by the cpu template. The `embeddinggemma` and `embeddinggemma2` entries bypass the shared flag
   macro altogether. **Residency is declared with `matrix:`, never legacy `groups:`** (ADR 0020):
   sets are the valid CONCURRENT COMBINATIONS and the memory stack appears in every set, so no
   request can be satisfied by evicting it — `groups:`+`persistent:true` was measured failing to
   guarantee that. A var key must be alphanumeric and 1-8 chars, and a set may name only var ids.
   **Media seats** (vision / STT / OCR / forecast, and the `rkllm` NPU seat of the rockchip-rk3588 tier) are NOT baked into the templates: a tier declares them in
   `media_seats` and `internal/servingtmpl` renders each into the models map, a matrix var, and
   the set its residency ROLE marks (`__SEATS_SWAPPABLE__` joins with `|`, `__SEATS_RESIDENT__`
   with `&`). The same declaration writes `vision_model`/`stt_model`/`ocr_model`/`forecast_model` (an `rkllm` seat writes
   `vision_model` only when it has a vision encoder), so a binding can never name
   a seat that was not rendered. A seat flagged `extra: true` renders and answers to its aliases but
   writes no key and is not counted by the one-writer check (`BindingKey()` is empty; install.ps1
   `Get-MediaSeatBindings` mirrors the skip). Detail: `docs/systems/setup-installer.md`.
1b. **The display card is never a `single` or `pair` layer device, and the display layer is
   dormant until the operator enables it** (ADR 0052). On multi-card workstations (`blackwell-3x16`
   and `blackwell-4x16`), compute cards (`5060 Ti` cards) run the utility/single and pair layers,
   while the RTX 5070 Ti driving the desktop stays off default compute seats: the only entries that
   may name it are the display layer's twins (capped at ≤60% VRAM), and every placement onto it
   passes a ≥4 GiB free-minus-footprint floor, a host-RAM guard and an operator-presence guard —
   all failing CLOSED, with `operator_presence` defaulting to `present`.
2. **Defer, never crash.** A `{"deferred":true,...}` result is a *valid* success signal (low
   confidence / over-long / all tiers failed), not an error. Do not "fix" defers by adding a cloud
   fallback — the harness holds no cloud credentials by design.
3. **Two chokepoints, not one** (frequently misdescribed): the **policy broker** (`policy.go`) gates
   *effectful actions* — write/overwrite/delete/fetch/shell — carries a tighten-only structural
   risk-rule table (`rules.go`, loaded via `--rules`; rules deny or ask, never allow, with a
   built-in secret-material floor), and downgrades an Allow to Deny if the
   audit write fails; the **loop** (`loop.go`) owns the *budgets* — the step limit and the tool caps
   (`--max-same-tool`, the exact-repeat breaker, the `read_file` character budget), enforced in
   `dispatchOrThrottle`, which is the only path to `dispatch` and therefore runs before any `Exec`. Capability flags
   (`--allow-write/-overwrite/-delete/-fetch/-search/-run/-shell/-github`) are all **OFF by default**.
   The `run` tool (`--allow-run`) execs an **allowlisted program directly, no shell** (`go`, `gofmt`,
   `python`, `python3`, `pytest`, `npm`, `node`, `cargo`, `git`; bare name only, resolved on the
   trusted PATH). **Confinement differs by OS:** Linux uses the Landlock+seccomp+userns cage (no
   network, FS-confined); native Windows uses a Job Object + low-integrity token — **writes** outside
   the worktree are blocked but **reads and network are NOT contained** (weaker than Linux; the tool
   description says so). `run_shell` (`--allow-shell`) is **Linux only**.
4. **Worktree confinement:** writes are confined to `--worktree` (default `--root`); the agent must
   never write outside it or into `.git`.
5. **Audit trail lives OUTSIDE any worktree** (`agent-audit.jsonl` under the harness install root: config
   `home`, else `~/.local-offload`) so a run cannot tamper with its own log.
6. **Loopback-only serve:** `local-agent --serve` refuses a non-loopback `--listen` unless
   `--listen-trusted-network` is passed. Keep it that way.

## Where things live

| Path | What |
|---|---|
| `main.go` | The `local-offload` CLI + MCP entry (subcommand dispatch, doctor/ledger/models). |
| `internal/pipeline/` | The offload cascade (tiers, escalation, grounding, recordless path for the agent). |
| `internal/agent/` | Agent loop, tools, and the policy broker (`Build()` is the shared constructor). |
| `internal/sandbox/` | OS cage for the runner: Landlock+seccomp+userns on Linux (`run` + `run_shell`); Job Object + low-integrity token on Windows (`run` only — writes confined, reads/network NOT). |
| `cmd/local-agent/` | The coding-agent CLI (`main.go`) + OpenAI server (`serve.go`, loopback guard). |
| `changes/unreleased/` | One changelog fragment per change (`<branch-slug>.md`): a change never edits `CHANGELOG.md`, whose `## [Unreleased]` block stays empty. Format, rules, release order and recovery: `changes/README.md`. |
| `cmd/changelog/`, `internal/changelog/` | `go run ./cmd/changelog assemble -title "…"` moves the fragments under the new version heading at the release step (bump first, assemble last) and prints the `Deletes:` line; `check` runs the rule set the tests use. Stdlib only. |
| `internal/mcpserver/` | MCP tool surface (incl. `agent_run`). |
| `setup/` | Cross-vendor installer: `detect.ps1`, `install.ps1`, `selftest.ps1`, `templates/`, `SETUP-AGENT.md`. |
| `skill/local-offload-setup/` | Thin setup-skill wrapper pointing at `setup/SETUP-AGENT.md`. |
| `skill/gimp/` | GIMP 3.2 autonomous-driving reference (canonical source; installed copy lives in `~/.claude/skills/gimp`). Lean `SKILL.md` router + `reference/` (ten rules, hosts, connection modes, CLI/batch, Python API, editing playbook, export formats, scripting, failure modes, live PDB/GEGL dump measured on <node-b> 2026-09-01). Backs the `flatten_design` / `instantiate_design` GIMP ops. |
| `config.example.json` | Full config with defaults (kept in lockstep via `go generate ./...`). |

## When lost

- **Understanding a system before changing it?** → `docs/README.md` — the repo-local documentation
  system (systems / flows / ADRs / glossary). Read the relevant doc first; update it in the same PR.
- **Installing?** → `setup/SETUP-AGENT.md` (agent runbook, decision tables keyed to script JSON).
- **Operating / diagnosing?** → `docs/OPERATOR-GUIDE.md` (task walkthroughs).
- **What a subcommand does?** → `local-offload` with no args prints usage; `docs/REFERENCE.md` has
  the full CLI + MCP tool tables.
