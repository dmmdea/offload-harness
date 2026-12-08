# Composite tier

## Purpose

Some boxes are more than one hardware tier at once. This document describes how such a box
declares that, and how the harness decides — per task — which of its device LAYERS runs the
work and on which seat.

"Tier" here means a **hardware tier** (`blackwell-2x16`, `ampere-8`: the install profile in
`setup/templates/profiles.json`), never the cascade's model tiers (workhorse / triage /
escalation). The glossary keeps both.

A box with no `layers` in its config is not composite, decides nothing, and every surface
below behaves exactly as it did before this existed.

## The layers on the reference box

The reference workstation installs as `blackwell-3x16` (3×16 GB) or `blackwell-4x16` (4×16 GB,
three compute RTX 5060 Ti cards plus one desktop RTX 5070 Ti).

On `blackwell-4x16`, one compute card acts as the dedicated utility/single lane (Whisper STT,
OCR/small vision, Timestral forecast, and single-card ComfyUI renders), a second compute pair
hosts the vLLM `agent-pool` (163,840 ctx, 32 concurrent), long-context 27B, and `qwen3-vl-32b`
vision, while the desktop RTX 5070 Ti stays in the dormant `display` layer (≤60% VRAM, idle/away
only). On `blackwell-3x16`, devices 0 and 2 form the 5060 Ti pair and device 1 is the desktop RTX
5070 Ti. It declares itself a complete instance of three tiers, and three layers:

| layer | tier | devices | seats | chosen when | state |
|---|---|---|---|---|---|
| `single` | `blackwell-16` | 0, 2 | router (the cascade's rungs), agent `gemma-4-26b-agent` (131,072), ocr `qwen3-vl-8b`, stt `whisper-stt` | mechanical text; the ocr and stt roles | active |
| `pair` | `blackwell-2x16` | 0,2 | agent = the tier's vLLM seat (163,840, 32 in flight), long `qwen3.8-27b-262k` (262,144, prefill 1,197 t/s), vision `qwen3-vl-32b` | every agent contract that fits; window overflow and `context_class: long` take the long seat | active |
| `display` | `blackwell-16` | 1 | router twins `gemma-4-e4b-display` / `gemma-4-e2b-display` | a mechanical call while the pair holds its cards — once the operator enables it | **dormant** |

There is no three-card layer. The three-card vLLM pipeline seat (`qwen3.8-27b-vllm-3card`, pipeline 3
on devices 2,1,0, 262,144 tokens) does fit inside VRAM and was this tier's agent seat from 2026-09-21
to 2026-10-04 (0.132.6 declared it as a `triple` layer); on 2026-10-04 the operator moved the harness
back to two cards and kept the three-card seat as opencode's own model, so the tier declares no triple
and the harness never places on it. Its measured layout is in the tier's notes
([`docs/tiers/blackwell-3x16.md`](../tiers/blackwell-3x16.md)). Before it, the only three-card seats
parked 28–32 expert layers in host RAM and the 2026-09-10 rule (the cards do the inference, RAM is
overflow only) removed them (0.115.4). The placement table still serves a three-card layer — a box
that declares one with a non-opt-in agent seat homes its agent lane there, under its guards.

## The layers on the `ampere-16` node

A composite box does not need more than one card. The `ampere-16` reference node (one NVIDIA A2,
16 GB) declares two layers on that single device (register A-100, 0.129.0), and since register A-113 the
tier table declares them too: a fresh install of the tier seeds the layers the reference node's
hand-edited config carries (see "How the tier table carries it" below).

| layer | tier | devices | seats | chosen when | state |
|---|---|---|---|---|---|
| `single` | `ampere-16` | 0 | agent `qwen38-27b-gsq-vllm` (32,768) | every agent contract the node takes, by row 5b — it is the planner default under a layer name | active |
| `fast` | `ampere-16` | 0 | agent `qwen36-35b-a3b-gsq-vllm` (32,768, `max_inflight` 8) | only when a contract NAMES it (`layer: "fast"`) or names the model | active |

`fast` is the tier's fast DIGEST layer, not a second general-purpose seat. Judged blind its coverage
is **4.65 against the `single` seat's 8.53** — faithful, no fabrications, but shallow — so it is never
the node's agent seat, free choice never lands on it (row 4b: a non-default layer is reached by name
only), and it is for digest-shaped contracts. It is not a swap for `single`, and a judgment or
coverage contract does not belong on it.

Every vLLM seat the tier declares — the 27B lane seat and the 35B — is **storeless by measured
declaration** (register B-01, re-measured 2026-09-18), so `doctor` prints a storeless-OK line per seat
instead of failing it for a missing cache-server binding (ADR
[0045](../architecture/decisions/0045-a-cache-server-binding-per-vllm-seat.md)): the MP server's own
~690 MiB CUDA context beside the resident embedder OOMs the engine at `util 0.90` on a 16 GB card.
(The 27B GSQ seat's cache path was also blocked, until 2026-09-18, by LMCache 0.5.4 × vLLM 0.29, register
D-117, which is the state [ADR 0049](../architecture/decisions/0049-ampere-16-vllm-seat-is-the-3bit-gsq-27b.md)
records. LMCache 0.5.5 carries the kv-layout fix, so that blocker is cleared and the VRAM cost above is the
reason that stands.) The reason each seat carries is its own `storeless_reason` in the tier table, seeded
verbatim into its binding. (The reference node also lists a third seat, the 4B `qwen3.5-4b-vllm` rollback unit, which
is hand-installed and not part of the tier: its binding is that node's own, and `audit-config` reports the
two roster keys as DIFFERENT against it until the operator declares or retires it.)

### How the tier table carries it

`setup/templates/profiles.json` declares, for `ampere-16`, the two layers above, the 27B as `vllm_seat`
(the agent lane) and the 35B as `extra_vllm_seats` (a seat served on demand beside the lane seat on the
same card, never the agent lane: [ADR 0048 Amendment 2](../architecture/decisions/0048-vllm-is-a-first-class-engine-on-every-tier.md)).
Each layer names its seat explicitly, so the values are the reference node's own (the ones
`internal/placement` and `internal/delegate` pin) and `audit-config` reports MATCH for `layers`, `tiers` and
`tier_profile` against a fixture that carries them (a live extract of that node redacts each layer seat's
`ctx_tokens`, so the 32,768 is the pinned value, not a live reading); a layer seat that names a vLLM seat must equal
that seat's `max_model_len` (and its `max_num_seqs` as `max_inflight`, when set), or the table is refused
at parse. What a box seeds and renders depends on which seats it can run, decided per seat by the same
prerequisite check (`vllmseat.Spec.Detect`: the hand-built venv plus that seat's own weights; for the 35B,
`DetectExtra` also wants the two wrapper scripts the operator installs, step 4 below):

| the box runs | `layers` | `vllm_seats` and `kv_cache_server` | llama-swap entries |
|---|---|---|---|
| the 27B and the 35B | `single`, `fast` | both seats, one storeless binding each | both, as alternatives |
| the 27B only | `single` | the 27B | the 27B |
| the 35B only | none | the 35B | the 35B |
| neither (a plain llama.cpp box) | none | none | neither |

A box that lacks the 35B's weights, or the wrapper scripts its entry runs, therefore never advertises the
`fast` layer or its seat, and a box that lacks the 27B's seeds no layers at all: `single` is the planner-default layer (row 5b below), and a
layer set that lost it would make the node ineligible for every contract it ran the day before, so the
box stays a plain box instead. `install render` refuses a layer that names a seat the rendered config
does not define, for any tier that declares layers.

The two seats cannot both be loaded (11.85 + 11.2 GB of weights against 15.4 GB usable; a warm swap
between them costs about 50-70 s), so the renderer emits every vLLM seat of a tier as an ALTERNATIVE of the
others inside the residents set — `emb & rer & (vagt | vagt2)` — never as co-resident members. A
matrix that called the pair a valid combination would have llama-swap load the second beside the first,
an out-of-memory at the engine's first allocation. The seats stay resident-class: an ordinary chat request
never evicts the agent lane, and asking for the 35B by name swaps it in.

Beside whichever seat is loaded the card keeps the memory stack's support models, the embedder (about 460 MiB) and the
reranker (306-378 MiB, by its batch size). The memory embedder has absolute priority (operator order, 2026-09-30) and the
reranker stays resident too, with about 1 GiB of the card free (operator order, 2026-10-01): the seats make room for
them. So each seat's `gpu_memory_utilization`, `max_num_seqs` and `max_num_batched_tokens` are capped at the point measured
to leave both room on the 15,356 MiB card — the 27B at util 0.84 with 4 sequences, a 2,048-token batch and a fixed 1.42 GiB KV
pool (`kv_cache_memory_bytes` 1,524,713,390), the 35B at util 0.855 with 8 sequences and a 4,096-token batch ([ADR 0049](../architecture/decisions/0049-ampere-16-vllm-seat-is-the-3bit-gsq-27b.md)
Amendments 4, 5 and 6) — and `ampere16_coresidency_test.go` fails when either rises above it. The first declaration (util 0.90,
32 sequences) ran the engine at 14,788 MiB and kept the embedder from loading for 35 minutes; the second (util 0.87, 8
sequences, 4,096 batched tokens) left 639 MiB, and the reranker failed to start beside the loaded seat 7 times (register A-122b).

The 27B's KV pool is pinned, not sized by utilization (Amendment 6, register A-129): vLLM measures a utilization-sized pool
during startup profiling, device-wide, so a cold compile cache or a memory-stack model loading in that window shrinks it below
one 32,768-token request and the start fails (`To serve at least one request...`). The linux-systemd run script renders the pin
as `--kv-cache-memory-bytes`, and vLLM then ignores `gpu_memory_utilization`, which stays declared as the point the engine's
workspace was measured at. Both seats run vLLM 0.30.0 on the reference box since 2026-10-02 (register A-119). The A2 throttles
under sustained decode (register A-130), so a tok/s declared for either seat is a cool-card figure, not a sustained one.

### What an operator still installs by hand on a fresh `ampere-16` box

The installer detects prerequisites and never builds them, and it does not render the 35B seat's unit:

1. **The vLLM venv** (vLLM 0.30.0; the 27B checkpoint also needs its shipped embedding patch) and the
   `--vllm-venv` / `--hf-home` flags naming it, passed to `install seed`, `install render` and
   `audit-config` alike (with `--vllm-user` and `--vllm-proxy-host` for the render, and `--vllm-seat-dir`
   to all three when the seat directory is not `<home>/seat`).
2. **The weights**: exactly one snapshot each under the HF home, `hub/models--ISTA-DASLab--Qwen3.8-27B-3Bit-GSQ`
   and `hub/models--ISTA-DASLab--Qwen3.6-35B-A3B-2Bit-GSQ`. A seat with no snapshot is skipped, with the
   reason printed, and so is its layer.
3. **The 27B seat**: `local-offload install vllm-seat --profile ampere-16 …` renders its unit, wrappers and
   polkit rule and prints the two root steps.
4. **The 35B seat's unit, wrapper scripts and polkit rule.** Its production launch line carries
   `--language-model-only`, which the shared `linux-systemd` run script cannot express, so `install vllm-seat`
   does not render it. Until its two wrapper scripts are in the seat directory, `install seed` and
   `install render` leave the 35B and the `fast` layer out and name the missing file: llama-swap does not
   check that an entry's `cmd` exists when it loads its config, so a seat advertised without them would be
   listed, bound and layered and would fail only when a contract asked for it. Copy the 27B's rendered
   files under the 35B's unit name and change exactly what differs: the unit is `vllm-35b-seat` (no
   `[Install]` section: llama-swap owns its lifetime); the wrappers are `vllm-35b-seat-run.sh`,
   `vllm-35b-seat-cmd.sh` and `vllm-35b-seat-cmdstop.sh` in the same seat directory (`cmd` and `cmdStop`
   start and stop `vllm-35b-seat.service`); the polkit rule is the 27B's with the unit name changed. In
   the run script, point `--model` at the 35B snapshot, set `--served-model-name
   qwen36-35b-a3b-gsq-vllm a2-pool-35b qwen36-35b-gsq`, `--max-num-seqs 8`, `--max-num-batched-tokens 4096` (the 27B renders 2,048 since ADR 0049 Amendment 5; the 35B
   was measured at 4,096), `--gpu-memory-utilization 0.855` and `--tool-call-parser qwen3_coder`, and add `--language-model-only`;
   **delete** the 27B's `--kv-cache-memory-bytes 1524713390`: that is the 27B's pool, vLLM would ignore the utilization beside it,
   and the 35B's pool would be the other model's measurement instead of its own (96,416 tokens at util 0.855). Keep the window the
   table records (32,768) and the utilization above (0.855 on vLLM 0.30.0, the point measured to leave the embedder and the
   reranker room; 0.85 lost 3 KV blocks there).
5. **Then** re-run `install seed` and `install render` with the same flags: `install render` writes both
   llama-swap entries and `install seed` writes the layers, the roster and both bindings. `local-offload doctor` prints a storeless-OK line per seat, `offload_status` lists both
   layers, and a contract with `layer: "fast"` lands on the 35B.

## The decision table

`internal/placement` is the only place a placement is decided. Its rows, in order:

1. **No layers** → the zero decision. The caller publishes nothing and behaves as before.
2. **Mechanical text** (summarize / classify / extract / triage) → the `single` layer's router
   rung. When the pair's agent seat is LOADED, the reason says the single layer time-shares
   the pair's cards and names what it displaces; if the display layer is awake and its guards
   pass, the rung is substituted onto the display twin instead and nothing is displaced. The
   note is documentary. What keeps a rung from actually evicting a loaded vLLM seat is the
   cascade seat guard, which runs on every box, composite or not
   ([offload-pipeline.md](offload-pipeline.md)). A display twin that the matrix runs beside the
   seat passes it untouched.
3. **ocr / vision** → `ocr` stays on the single layer's dedicated `ocr` seat. When only one
   layer declares `vision`, placement is documentary and keeps `vision_model` unchanged; when
   multiple non-dormant, non-opt-in layers declare `vision` (e.g. multi-tier vision-capable
   Strata seats across `triple`, `pair`, and `single`), `ClassVision` dynamically picks an
   already-loaded vision/agent seat on unheld cards first (zero cold swap, zero eviction),
   then the highest-priority free layer without a lease or heavy utility-seat conflict.
4. **An explicit `context_class: long`** → the biggest long-context layer the box declares:
   a three-card layer's long seat where one exists, otherwise the pair's, under the same
   eviction rule as row 6.
4b. **A contract that names a layer** (`layer` on the delegation door, register A-100) → that
   layer's agent seat, under the window check and the layer's own guards. The home layer keeps
   row 5, and `single` on a box that also declares a home layer keeps deferring when its agent
   seat is a documentary identity (`max_inflight == 0`, council R2); a `single` layer with an
   active served agent seat (`max_inflight > 0`) resolves here so explicit `layer: "single"`
   contracts and remote dispatches reach it cleanly. Every other named layer resolves here — this is how a box's SECOND layer, whose agent
   seat is not the planner default (<node-c>, ampere-16: its `fast` layer = the 35B digest
   seat beside its 27B GSQ on the one card), is reachable at all. A seat another layer holds
   loaded on the same card is named as the displacement (recorded, never acted on; llama-swap
   serialises the swap behind the loaded seat's in-flight work). The delegator decides FOR the
   named layer too — on its own box (`runner.decide`) and over every remote's rows — so a node
   that does not declare it is ineligible for that contract, an idle local box that does not
   declare it does not keep it, the free choice never overwrites the caller's layer on the
   dispatched copy, and with no node declaring it the contract defers naming the layer.
   The delegator keeps that rule at every place it picks its own seat (register A-108):
   `route=spread` never deals such a contract the local slot of a box that does not declare
   the layer (it deals among the remotes that do, and the overflow waits in line for them),
   `route=auto` never takes the idle-local shortcut for it (the roster is read for it although
   nothing is busy), and neither the capacity wait, a re-placement's local last resort nor a
   verification retry hands it to that seat.
5. **An agent contract that fits the home agent window** (`triple` when it declares a
   non-opt-in agent seat, otherwise `pair`) → the home agent seat. When the home seat's cards
   are held by a foreign lease, row 5c walks `AgentChain` for the first free fallback layer
   whose window fits. When the home seat is cold and the contract did not pin a layer, row 5d
   avoids unnecessary evictions and cold swaps: (a) if a heavy non-agent utility seat
   (`footprint_gib >= 4`, e.g. OCR) is already loaded on a card of the home layer, it routes
   to the first non-colliding free fallback layer; (b) if a fallback agent seat is already
   warm and unsaturated (`inflight < max_inflight`) and fits the contract, it reuses that warm
   seat until saturated (when traffic scales up to home). A saturated home seat (in flight ≥
   `max_inflight`) is RECORDED in the reason and nothing is re-placed.
5b. **A box that declares no pair** (one card) → the `single` layer's agent seat: the planner
   default under a layer name. Without this row a one-card node's first layer declaration made
   it ineligible for every contract it ran the day before (the delegator's gate is "the table
   places it"). The free choice never lands on a second layer — that one is by name only.
6. **Window overflow** → the pair's long seat. If the pair's agent seat is mid-flight, the
   decision asks the caller to WAIT and names the seat it would evict; if it is idle or cold,
   it is displaced with a note.
7. **Nothing fits** → a contract defer naming the largest window considered.

A long-seat placement also passes a **prefill feasibility check**: `tokens ÷ prefill_tps` must
fit the contract's budget. This is what keeps a seat that cannot finish inside any contract
budget from being chosen at all.

## Guards

A guard is evaluated where the card is, and every one of them fails CLOSED — a reader that is
missing, a card the probe cannot see, a presence the OS cannot report all REFUSE.

- **`display_floor`** — `free(display device) − seat.display_footprint_gib ≥ display_floor_gib`.
  The subtraction is the point: the free-VRAM check it replaced would have admitted a 10.5 GB
  load onto a card with 9 GB free. A seat pinned to the display device that declares no
  footprint is refused before any arithmetic (config validation refuses it at load, too).
  A display device pinned by GPU-UUID (the reference box pins it that way, because the board
  reorders CUDA indices on power loss) is resolved to an index through the probe; unresolvable
  or ambiguous refuses.
  **The declared card is checked against the driver's own reading.** The floor protects the card the
  config names, so a config that names the wrong card would guard the wrong one: when the driver
  singles out other cards as the ones driving the monitor (`display_active` Enabled or
  `display_attached` Yes, the same rule the card table uses) and the declared card is not among them,
  the guard refuses before any arithmetic and names both (`display_device 1 is CUDA index 1, but the
  driver reports the monitor on index 0`). It contradicts only on positive evidence: a reading that
  cannot say (no card drives a display, or a transient failure left `display_attached` unknown) trusts
  the declaration, and a second monitor on another card does not contradict a declared card that also
  drives one. The node publishes the same verdict in its `layers` rows, so a delegator is told.
  **`"display_device": "auto"` follows the driver instead of naming a card.** The guard then protects the
  card the driver reports as the monitor's (the same `display_active` / `display_attached` reading the card
  table and the allocator's display cap use), derived on every decision, so a monitor that moves needs no
  edit to `display_device` (the twins' pin is another matter, below). There is no declaration to trust, so it
  is stricter than a declared card: it refuses
  when no reader is available, when the driver flags no card (no NVIDIA card has a monitor attached: a
  headless box, or a screen on an iGPU; a screen asleep on a driver that does not report `display_attached`;
  a transient failure that left `display_attached` unknown), and when it reports the monitor
  on more than one card. It does not choose between cards, so a box with a monitor on two cards names the
  one the floor must guard in `display_device`. The reasons print `display device auto (index N)`, the card
  it derived. The seat's `device` stays a literal pin (an index or a UUID); `auto` is valid only in
  `display_device`. A seat that declares `display_footprint_gib` is meant to sit on the display card, so under
  `auto` it is refused when its pin does not include that card: a floor judged on the monitor's card while the
  twin loads on another would guard nothing, so the twin's pin (here and in the llama-swap yaml) moves with the
  monitor. A seat that declares no footprint is judged as a seat off the card always was, free − 0. A literal
  index or UUID keeps its rules, and their wording, unchanged.
  The derivation reads the driver's screen reading, which does not carry the card table's own exclusions: on a
  box whose only card drives the monitor, or whose screen card reports no UUID, the card table flags no
  display card while `auto` still follows the reading. A delegator holds no reader for another node's card;
  the node's own verdict in its `layers` rows stands for it, as for every guard.
- **`host_ram`** — free host RAM ≥ the seat's declared `host_ram_gib`.
- **`presence`** — `operator_presence` is `present` (never), `away` (always), or `auto`:
  console session LOCKED ⇒ away; else last input idle ≥ `operator_idle_sec` (default 900)
  AND the shell not in a busy/fullscreen/presentation state ⇒ away. An unreadable reading is not away.

**`operator_presence` defaults to `present`.** The display layer is closed until the operator
has read the probe's own readings in `offload_status` (`local.operator_presence`) and set `auto`.
This key decides the display layer's twins only. The card allocator behind `gpu reserve --cards` and the
media admission path reads no presence since 0.183.0: it may put a job that declares its footprint on the
display card up to `gpu_display_cap_pct` of its VRAM (default 60), and never while that key is 0
([ADR 0039](../architecture/decisions/0039-a-held-card-is-a-place-in-line.md), amendment 2026-10-12).

**`away` is an unconditional override, and `auto` is the supported mode.** `away` never reads the
session: it admits at the keyboard exactly as it does in an empty room, with no lock, idle or fullscreen
test, so a load can start on the desktop's card while the operator is working. It exists for the operator
who has decided that, and `offload_status` prints that caution beside it. `auto` is the mode that takes
work only while the console is locked or idle and nothing is fullscreen, which is the guard the layer was
built around ([ADR 0075](../architecture/decisions/0075-the-display-layer-opens-under-the-presence-guard-and-leaves-when-the-operator-returns.md)).

### The guards keep holding after the load

The guards above decide once, at the placement. A twin that passed them then sits on the desktop's card
until llama-swap's 300 s idle ttl, however soon the operator is back or a game takes the card's memory, so
`fleet-serve` asks again (`internal/displaywatch`, [ADR 0075](../architecture/decisions/0075-the-display-layer-opens-under-the-presence-guard-and-leaves-when-the-operator-returns.md)):

- **When.** Every `display_watch_sec` (0 = 10 s; negative turns it off; above 300 is refused, since a check
  slower than the idle ttl guards nothing the ttl does not). It reads llama-swap's `/running` first and
  does nothing else while no model of the display layer is loaded, so an idle layer costs one local GET.
- **What it asks.** Only while a model of the layer is loaded: the layer's `presence` and `display_floor`
  guards again (`placement.ResidentVerdict`), through the same readers and the same fail-closed reading.
  Presence reading present or unknown refuses; so does free VRAM on the display card below the floor.
  The floor is `free ≥ display_floor_gib`, not the admission arithmetic `free − footprint`, because a
  resident twin's footprint is already out of the free number. `host_ram` bounds a load and is not asked.
  With `display_device` `auto` the question includes which card to ask about: a reading that does not name
  exactly one card (no card flagged, a sample that cannot tell, monitors on more than one; see the refusals
  under `display_floor`) is a violation here as it is at admission, so the loaded twin is unloaded on that check,
  with no drain, however much VRAM is free and whether the layer is dormant or not. A layer declared with a
  card trusts its declaration through a reading that cannot say and is not unloaded for it.
- **What it does.** Unloads the layer's loaded models (its seats' models and the router `model_map`
  twins, nothing else) through llama-swap's per-model unload route. There is no drain: the desktop needs
  the memory now, so a request in flight on the twin ends with llama-swap's 502, which a mechanical call
  answers as a defer. It never uses the total unload route, never unloads another layer's seat, the pair
  seat or the memory stack, and unloads nothing when `/running` cannot be read.
- **Fail loud.** Each unload is logged with its reason; one that fails stays on the card, is recorded and
  is retried at the next check. Nothing else is unloaded to make room.
- **What you see.** `offload_status` `local.display_guard` (omitted on a box with no display layer, and on a
  dormant layer that never acted): `watching` (a heartbeat `fleet-serve` wrote recently; `false` with a
  reason when it is not running, or was started before the layers were seeded), the period, and
  `last_action` (models, reasons, what came down, any error). A watcher that is running but cannot read
  llama-swap's `/running` cannot see a twin to unload, so it is **not** watching however fresh its heartbeat:
  the state file records `read_err` and `blind_since` from the first failed read, and the field then reads
  `watching: false` with `read_err`, `blind_since` and a note, until the first good read clears them. When
  the state file's path cannot be resolved (the state root is refused, for instance a cloud-synced folder),
  the watcher logs it at start and the note says so, because with no file there is no heartbeat to show.
- **Admission needs the watcher.** The display layer's `presence` guard also asks whether a watcher is alive
  (`internal/displaystate.Alive`, the same heartbeat `watching` reads) and refuses, naming the reason, when
  there is no heartbeat, the last one is older than three beats plus the check budget, the watcher is blind
  (above), or `display_watch_sec` is negative: a twin admitted with nothing watching it stays on the
  operator's card until llama-swap's idle ttl, so switching the check off closes the layer rather than
  leaving it guarded by admission alone. `local.layers` shows the display row inadmissible with that reason,
  and a node publishes the same verdict in its health rows. The post-admission check itself never asks:
  it must not unload twins because of its own bookkeeping.
- **It covers only the layer named `display`.** The watcher (and the liveness gate above) match the layer by
  that name. A layer with another name that declares the same guards and twins has its admission guards and
  nothing re-checking it afterwards.
- **Where it runs.** In `fleet-serve`, the one always-on process of a node, which must run in the
  operator's console session: `auto` reads the console's lock state and last input, which a process in
  another session cannot see (it logs a warning at start when presence cannot be read from there, and every
  check would then unload a loaded twin). It is built from the config `fleet-serve` started with and does
  not re-read it: **closing the card, setting `operator_presence` back to `present` or changing
  `display_watch_sec`, needs a `fleet-serve` restart** before the watcher judges by the new mode. Until
  then it keeps applying the old one to a twin that is already loaded; the processes that place work read
  their own config.

## What every result carries

Every agent result, the cascade result and the ledger row carry `placed` on a composite box
and nothing at all on a plain one:

```json
"placed": {
  "tier": "blackwell-2x16", "layer": "pair", "role": "long",
  "seat": "qwen3.8-27b-262k", "devices": ["0", "2"], "ctx_tokens": 262144,
  "reason": "window overflow (need ~180000 > 163840); the pair's long seat holds it …",
  "evicts": "agent-pool"
}
```

`guard` is set instead when a guard refused. `devices` is always the SEAT's own pin, never the
layer's list of alternatives. The older `results[].placement` string is untouched.

## What the fleet sees

A composite node advertises `tiers` and `layers` in `/fleet/health` (lane-gated, built from
cached reads — the roster the residency refresh already fetched, the VRAM snapshot the sampler
already holds — so it costs no probe and never blocks). Each row carries the layer spec, each
seat's `served` flag, and the node's OWN admissibility verdict.

The delegator rebuilds those rows (`placement.FromRows`) and runs the SAME table over them.
The dispatched contract carries `layer`, and the node re-decides for that layer with its own
live readers before it runs: a verdict that travelled can only stand in where the delegator
has no reader of its own, and a live reading always wins.

`offload_status.local` carries `tier_profile`, `tiers` and `layers` for the box you are on;
`fleet.nodes[].layers` carries what each node publishes.

## The rendered config is checked

`install render` refuses a composite render whose seat is pinned to different cards than its layer
declares (`servingtmpl.CheckComposite`, ADR 0052 D5: it reads the rendered text, which is what llama-swap
loads). A render may pin by GPU UUID (`CUDA_VISIBLE_DEVICES=GPU-…`, which is what a box whose cards
reorder uses, and what the twin template's header tells an operator to substitute): a UUID pin is a pin,
never "pins nothing". Two UUID lists are the same cards when each id matches one of the other's (a
declared prefix stands for the id that extends it), and a UUID list must name as many cards as the
declaration does. A UUID against an index declaration cannot be settled from rendered text, so the
gate settles it through this machine's own card table (`nvidia-smi`, read once and only when such a
comparison is needed): each UUID becomes its CUDA index and the two are compared as sets. When no table
can be read, or it does not list the card, the render is **refused**, naming the seat and the way out:
declare the seat's `device` (and `display_device`) as the GPU UUID in `layers`, or render on the box.
It used to pass such a pin unexamined, which let a twin render onto any card. The `display_floor`
guard resolves a seat's UUID `device` through the probe too; one it cannot resolve counts as on the
display card, so the footprint is required rather than the arithmetic reading `free - 0`.

## What did not change

- A box with no `layers` publishes not one new key on `/fleet/health`, `offload_status`, any
  agent result, the cascade result or the ledger row.
- `results[].placement` is still a string.
- The only `tools/list` change is `context_class` on the two agent doors, on every box.

## Physics the design respects

- The pair seat pins its KV pool from all free memory minus 0.5 GiB, and the live matrix makes
  every single-card seat mutually exclusive with it. Nothing else fits beside it — measured:
  at 11.22 GiB non-KV per worker the 163,840 window needs ≈2.8 GiB of a ≈3.4 GiB pool.
- The display card starves at scale: 2026-09-04, a three-card engine at util 0.87–0.90 left it
  under 1 GB, Windows fell to a 720p-class mode and the box needed a reboot (clean event log —
  starvation, not a crash). Hence the floor, the presence guard and the dormant default.
- The pair's long seat prefills at 1,197 t/s, which is what makes window overflow finishable
  inside a contract budget.
- A contract's size is estimated at chars/3 — a deliberate over-estimate, never a tokenizer.
  A 256 KiB contract estimates ~87k tokens, which is why a composite box raises its own
  contract cap to `min(2 MiB, largest layer window × 3)`.

## Opening the display layer

`blackwell-3x16` ships the layer declared but **dormant**, and `operator_presence` defaults to `present`: two
gates, both shut. Opening them is a sequence, in this order, and it is the operator's to run. The G1b recipe in
[the composite-tier plan](../superpowers/plans/2026-09-09-composite-tier.md) measures the result.

1. **Back up, dated:** the live config and the llama-swap yaml. `local-offload doctor` names the config file
   the harness loaded first; edit that one, since a second copy elsewhere is not read.
2. **Seed `tier_profile`, `tiers` and `layers` into the live config.** `local-offload install seed --profile
   blackwell-3x16 --home <install root>` prints the fragment; merge those three keys. A box with no `layers` has
   no display layer to open. The layer arrives `dormant: true` with `display_device` set to `auto`, so the
   guard follows the card the driver reports for the monitor; name a card there instead (an index, or a UUID on
   a board whose cards re-enumerate after a power loss) when the box has no single monitor card to follow.
   The seeded twins are pinned to index 1 (their seat `device`, and `CUDA_VISIBLE_DEVICES=1` in the template),
   so on a box whose monitor is on another card the layer refuses, naming the pin and the monitor's card, until
   the twins are re-pinned in `layers` and in the llama-swap yaml. A render stamped before this seed
   reports `STALE` under `audit-yaml --against-render` until it is re-rendered, because the display layer's
   declaration is part of the stamp (nothing served is wrong; the stamp is behind). A live config whose
   `layers` were merged from the earlier table (`display_device` `1`) likewise reports `layers` as `DIFFERENT`
   under `local-offload audit-config`, which exits non-zero while any seed-owned key differs, until its display
   layer matches the seed's (a box whose twins are re-pinned off index 1 differs from the seed by those pins as
   well). `local-offload doctor` must stay clean, and `offload_status` `local.layers` must list `display` as not admissible (dormant).
3. **Put the display twins in the llama-swap yaml, pinned by UUID.** `install render` emits `gemma-4-e4b-display`
   and `gemma-4-e2b-display`, their vars and the `display` set for a tier that declares the layer (the template
   renders them with `CUDA_VISIBLE_DEVICES=1`). Replace that pin on each twin with `CUDA_VISIBLE_DEVICES=GPU-<uuid of
   the display card>` (`nvidia-smi -L`): an index follows the board's enumeration, so after a re-enumeration a
   twin pinned by index loads onto a card the floor does not guard. The render check accepts a UUID pin (see
   "The rendered config is checked").
4. **Restart llama-swap, with the vLLM seat stopped cleanly first.** The twins exist only in the file, so
   llama-swap has to re-read it, and a forced llama-swap restart orphans the vLLM seat's engine process
   with its cards still held. Stop the seat through its own unit, wait until its cards read free, restart
   llama-swap the way the node normally does, verify the new process is the one answering, and confirm
   `/v1/models` lists both twins and the pair seat serves again.
5. **Set `operator_presence` to `auto`.** Not `away` (see Guards): `away` admits at the desk.
6. **Set `layers[display].dormant` to `false`**, last, because it is the step that lets the harness place on
   the card. Then (re)start `fleet-serve` in the operator's console session, so the post-admission check is
   built from the config that has the layer in it. The layer stays closed (inadmissible, naming the watcher)
   until that restart has written its first heartbeat.
7. **Read it back.** `offload_status`: `local.operator_presence` (mode `auto`, the reading and whether it
   admits), `local.layers` (`display` admissible exactly when the readings say so) and
   `local.display_guard.watching` `true`.

**A rendered twin is loadable by any llama-swap client.** Once step 3 is done the twin is an ordinary
llama-swap model: a request from any client that names `gemma-4-e4b-display` loads it onto the display
card, whatever `dormant` and `operator_presence` say, because those two gate the harness's placement and
nothing in front of llama-swap. The post-admission check is what reaches that case: it asks about every
loaded model of the layer, whoever loaded it, so a twin a non-harness client loaded at the desk is
unloaded within `display_watch_sec` like one the harness placed. It cannot stop the load, only end it.

## Operator decisions surfaced

- **The dormant display layer.** Opening it is the sequence above, and it is the operator's, after reading
  the G1b measurement (does the desktop hold its floor, and does the small call get faster than
  time-sharing the pair's cards?).
- **`operator_presence`.** Until it is set to `auto` (or the override `away`), no layer placement touches the
  display card. `auto` is the supported mode. (The card allocator's share of that card is
  `gpu_display_cap_pct`, open only while the card is idle; the allocator reads the unset key as `auto`
  since 2026-11-07, ADR 0039 amendment 2026-11-07. A three-card seat whose stage sits on the display card
  asks `gpu display-check` before it starts, through its seat-cmd row's `DisplayVramGiB`.)
- **No installer path downloads three-card weights.** Any three-card seat is opt-in and
  operator-installed.

## Source map

| path | what lives there |
|---|---|
| `internal/placement/` | the decision table, the guards, the presence probe, the live snapshot, the health rows |
| `internal/config/layers.go` | `LayerSpec` / `LayerSeat`, the five config keys, `ValidateLayers`, `AgentContextCapBytes` |
| `internal/displaywatch/`, `fleet_displaywatch.go` | the post-admission check: `/running`, `placement.ResidentVerdict`, the per-model unload, the state file `offload_status` reads |
| `internal/gpuprobe/` | the nvidia-smi parser and runner, host free RAM, index/UUID resolution |
| `internal/core/placed.go` | `core.Placed`, the block every result publishes |
| `internal/servingtmpl/composite.go` | the checked union (`CheckComposite`) and the display-twin fences |
| `internal/tierseed/` | seeding `tier_profile`, `tiers`, `layers` (filling a bare agent seat, dropping a layer whose vLLM seat the box does not run: `ResolveLayers`) and the extra seats' roster and bindings |
| `layer_coverage_test.go` | the regression floor: a tier that stops declaring a layer, a layer role or an extra vLLM seat fails by name |
| `internal/fleetnode/server.go` | the health rows and the layer-aware job feed |
| `internal/delegate/` | the local decision, the pair-long wait, per-layer remote placement |
| `setup/templates/profiles.json` | `composes` and `layers` for `blackwell-3x16`; `layers`, `vllm_seat` and `extra_vllm_seats` for `ampere-16` |
| `setup/install.ps1` | the Windows parity copy of the composite seed |
| [ADR 0052](../architecture/decisions/0052-a-box-is-the-union-of-its-tiers-and-placement-is-a-per-task-decision.md) | the decision record |
| [ADR 0075](../architecture/decisions/0075-the-display-layer-opens-under-the-presence-guard-and-leaves-when-the-operator-returns.md) | the display layer opens under the presence guard and leaves when the operator returns |
