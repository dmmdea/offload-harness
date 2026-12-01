# offload-harness documentation

The documentation index. [AGENTS.md](../AGENTS.md) routes you here; this page tells you which door to
open.

Source code stays the implementation source of truth. These docs explain the system at the level you
need before changing it: what each part does, how the important flows work, what must stay true, and
where the code lives.

- **How to write docs here:** [STYLE.md](STYLE.md) · **Shapes to fill in:** [templates/](templates/)
- **Structure:** no test checks it any more (the docs lint test was deleted) — links must resolve, ADR
  frontmatter must be schema-valid, system and flow docs must keep their navigational sections; read them
  back. The leak gate still fails the build on a private name.

## Systems — how each part works

- [systems/offload-pipeline.md](systems/offload-pipeline.md) — the Cascade: tiers, escalation gates,
  grounding, confidence thresholds, defers, the ledger
- [systems/coding-agent.md](systems/coding-agent.md) — `local-agent`: the loop, tools, policy broker,
  budgets, profiles, two-tier mode, sandboxing
- [systems/mcp-server.md](systems/mcp-server.md) — the MCP tool surface, the manifest and its drift
  test
- [systems/media-generation.md](systems/media-generation.md) — image, video, audio, SVG, and editing;
  the GPU lifecycle and model bindings
- [systems/security.md](systems/security.md) — the house security standard: invariants, layers,
  gates and promotion by counted data (ADR 0067).
- [systems/fleet-node.md](systems/fleet-node.md) — `fleet-serve` / `fleet-measure`: the node contract,
  job semantics, VRAM sampling
- [systems/fleet-overview.md](systems/fleet-overview.md) — `fleet-ui` / `top` / `fleet-smoke`: the
  read-only operator page, its poller, and the jobs/errors feeds
- [systems/delegation-client.md](systems/delegation-client.md) — `install client` / `install.sh --client`:
  a machine with no model or lane that places agent contracts, research and compositions on the fleet,
  and what stays out of its reach
- [systems/delegate-contract-file.md](systems/delegate-contract-file.md) — the file `delegate --contract`
  reads (a bare subtask object or an array of up to 8, never the MCP wrapper), the flags that carry the
  call-level arguments, and the `agent_model` seat id rule behind an `infrastructure` defer
- [systems/node-swap.md](systems/node-swap.md) — `node-swap`: the reusable Windows fleet-node
  binary swap (verify hash, wait idle, backup+rename, restart, verify, auto-rollback), and its
  detached launcher for an SSH-session-proof run
- [systems/update.md](systems/update.md) — `update`: resolve each engine's newest complete build from its publisher,
  verify the publisher's digest, stage, promote as a generation behind the live path, keep the previous one,
  roll back on failure; a no-op when nothing changed; `--repoint` for hand-kept yamls
- [systems/accelerators.md](systems/accelerators.md) — devices beside the GPU tier (hailo-8l, coral-edgetpu, rknpu and axera-ax650):
  detection, seeding, the on-demand sidecar, tool ownership, the Axera card's telemetry and tuning
- [systems/cache-server.md](systems/cache-server.md) — the optional second-device KV tier for a vLLM seat:
  the `kv_cache_server` block, what it measured, the layout constraint, and the seat templates.
- [systems/composite-tier.md](systems/composite-tier.md) — a box that is several hardware tiers at
  once: the device layers, the per-task placement table, the display-card guards, and what every
  result records about where it ran
- [systems/setup-installer.md](systems/setup-installer.md) — hardware detection, profiles, serving
  templates, the install runbook
- [systems/printed-clis.md](systems/printed-clis.md) — the `tools/` printed CLIs: separate Go
  modules, the regenerate/re-vendor cycle, the layout contract
- [systems/opencode-integration.md](systems/opencode-integration.md) — full harness support inside
  opencode: MCP registration, rules parity, the `opencode-local-offload` plugin (plan-time
  protocol, read-only task reroute, nudges, instrument)
- [systems/dispatch-log.md](systems/dispatch-log.md) — `state/dispatch-log.jsonl`, the cross-harness
  instrument: the event vocabulary, the two writers (Claude Code hooks, the opencode plugin), the rows
  the adherence read divides by, and the one rotation owner
- [systems/browse-lane.md](systems/browse-lane.md) — the opt-in browse lane: the sidecar and its stdio
  protocol, the deny-list, attended vs agent doors, the loopback decision endpoint, and what leaves the machine
- [systems/pair-workloads.md](systems/pair-workloads.md) — harness jobs in NVIDIA Personal AI
  Router's Jobs list: the workload frame contract, the two emit sources (delegate runner, ledger
  observer), the `pair_workloads_*` keys, and the patched PAIR worker the ingress needs
- [systems/leak-gate.md](systems/leak-gate.md) — the privacy gate: a keyed list of denied names, the
  tests that fail the build on a hit, the key and CI wiring, and what it does not cover
- [systems/measurement-gate.md](systems/measurement-gate.md) — the one measurement gate: `local-offload gate`
  (freeze, check, verdict, selftest, schema), the ADOPT/BLOCK/INCONCLUSIVE rules over a paired interval (Tango's score interval for pass/fail pairs, an
  augmented score form for the rest), the baseline and
  input formats, the exit codes, the power note, the era marker, and the legacy callers it does not migrate
- [systems/failure-register.md](systems/failure-register.md) — `ledger --failures`: the ledger's failed jobs grouped into
  failure classes with counts, joined by name to a human-maintained table of meaning, root cause and structural fix
- [systems/self-improvement.md](systems/self-improvement.md) — how the harness improves itself on evidence: the discipline
  (measure, gate, adopt or keep the incumbent) and the parts that carry it, the failure register, the trace-corpus
  readout, the measurement gate and SHA-bound review evidence, with the two proposed parts marked not on main yet
- [systems/openspec.md](systems/openspec.md) — the `openspec/` spec-and-plan tree: the forked `harness-change`
  schema with an optional ADR artifact, the install script that verifies against the registry's integrity, the strict validate gate

## Hardware tiers — what YOUR machine gets

- [tiers/README.md](tiers/README.md) — the tier index: served window, KV type, backend template,
  resident model, 26B placement and media seat for each of the supported hardware classes, plus how
  to produce a **capability report** for a specific machine (`local-offload report`).
- [tiers/reports/](tiers/reports/) — real capability reports from real machines, checked in as
  reference. Generated pages: edit `setup/templates/profiles.json`, then `go generate ./...`.

## Flows — behavior that crosses systems

- [flows/cascade-escalation-and-defer.md](flows/cascade-escalation-and-defer.md) — how a task walks
  the tiers and when it hands back
- [flows/run-graph-manifest-satisfaction.md](flows/run-graph-manifest-satisfaction.md) — provisioning
  node packs and models, then executing a caller's graph
- [flows/fleet-job-lifecycle.md](flows/fleet-job-lifecycle.md) — dispatch, ack, run, poll, and the
  duplicate-dispatch semantics
- [flows/zero-warm-generation.md](flows/zero-warm-generation.md) — the GPU lock, teardown, and warm
  batch
- [flows/nim-research-analyst.md](flows/nim-research-analyst.md) — the overnight research-sweep
  usage pattern for the explicit remote NIM surface

## Architecture and decisions

- [architecture/README.md](architecture/README.md) — cross-system structure and durable constraints
- [architecture/decisions/](architecture/decisions/README.md) — Architecture Decision Records; only
  `Accepted` status is current guidance

## Glossary

- [glossary.md](glossary.md) — domain terms that carry a specific meaning here (Defer, Tier,
  Zero-Warm, Node Manifest, …)

## Operations

Task-oriented operator documentation. These are canonical paths with inbound links from outside the
repo — they keep their locations.

- [REFERENCE.md](REFERENCE.md) — the long form of the README: every CLI verb, the MCP tool table, `local-agent` flags, core
  config keys, serving flags, troubleshooting, the full security posture
- [OPERATOR-GUIDE.md](OPERATOR-GUIDE.md) — start and stop the stack, chat, run an offload task, drive
  the coding agent, add a model, diagnose failures, update
- [FLEET-NODE.md](FLEET-NODE.md) — running a fleet node (`fleet-serve` / `fleet-measure`), including
  the VRAM-footprint validation procedure
- [ROADMAP.md](ROADMAP.md) — pointer to the plan of record (plan v3, outside the repo) and to the frozen 2026-08-26 roadmap body

Installing the stack is its own runbook: [../setup/SETUP-AGENT.md](../setup/SETUP-AGENT.md).

## Engineering process

Some dated design specs and plans are published here, under `specs/` and `superpowers/`, when they explain a
shipped change. The full dated working record, including run and benchmark evidence, stays in the **private
development repository**. Public releases carry the changelog and these docs; the rest of the reasoning behind
them stays in the development record.

The published ones are immutable dated records (see [specs/README.md](specs/README.md) and
[superpowers/README.md](superpowers/README.md)):

**Design specs**

- [2026-07-17-hardware-scope-linux-and-low-end-design.md](specs/2026-07-17-hardware-scope-linux-and-low-end-design.md)
- [2026-07-26-ampere-6-tier-design.md](specs/2026-07-26-ampere-6-tier-design.md)
- [2026-08-16-multi-node-agent-delegation.md](specs/2026-08-16-multi-node-agent-delegation.md)
- [2026-10-28-frontier-updates-design.md](specs/2026-10-28-frontier-updates-design.md)
- [2026-10-28-maxwell-3-tier-design.md](specs/2026-10-28-maxwell-3-tier-design.md)

**Plans**

- [2026-08-22-hailo-8l-accelerator-tier.md](superpowers/plans/2026-08-22-hailo-8l-accelerator-tier.md)
- [2026-09-03-fleet-overview.md](superpowers/plans/2026-09-03-fleet-overview.md)
- [2026-09-09-composite-tier.md](superpowers/plans/2026-09-09-composite-tier.md)
- [2026-09-14-write-door.md](superpowers/plans/2026-09-14-write-door.md)
- [2026-09-28-browse-lane.md](superpowers/plans/2026-09-28-browse-lane.md)
- [2026-10-28-frontier-updates.md](superpowers/plans/2026-10-28-frontier-updates.md)
- [2026-10-28-maxwell-3-tier.md](superpowers/plans/2026-10-28-maxwell-3-tier.md)

**Earlier specs (superpowers/specs)**

- [2026-09-03-fleet-overview-spec.md](superpowers/specs/2026-09-03-fleet-overview-spec.md)
- [2026-09-04-coral-edgetpu-accelerator-design.md](superpowers/specs/2026-09-04-coral-edgetpu-accelerator-design.md)
- [2026-09-09-three-card-composite-tier-design.md](superpowers/specs/2026-09-09-three-card-composite-tier-design.md)

## Historical reports

Kept for the record, not maintained. Read them as dated findings.

- [2026-06-26-dependency-model-audit.md](2026-06-26-dependency-model-audit.md)
- [PHASE-S-ik_llama-benchmark-2026-06-16.md](PHASE-S-ik_llama-benchmark-2026-06-16.md)
- [PRINTING-PRESS-EVAL-2026-06-16.md](PRINTING-PRESS-EVAL-2026-06-16.md)
- [MORNING-SUMMARY-2026-06-16.md](MORNING-SUMMARY-2026-06-16.md)

## Viewing

These are plain Markdown files — read them in an editor, on the repo host, or with any Markdown
viewer. `npx mdts` from the repo root serves a clickable browser view of the tree, which makes source
maps and cross-links easier to follow during onboarding or review. It downloads and executes a
package from npm, so review and trust it first; it also cannot yet render non-Markdown link targets,
so source-file links will not open inside it.
