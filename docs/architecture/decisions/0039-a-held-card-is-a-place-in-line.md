---
status: Accepted
date: "2026-09-09"
---

# 0039 — A held card is a place in line, and a cleared seat stays cleared

Release: 0.115.2

## Context

ADR 0018 made the GPU lease machine-wide and fenced so a text measurement and a media
render stop destroying each other; ADR 0026 made text-load admissions wait out a *media*
holder. Both are about the harness's own call sites. The one ingress an operator's session
uses to put its own work on the card — `local-offload gpu reserve` — was left calling
`TryAcquire`: a held card came back as an **error**.

The consequence was behavioural, not mechanical. On 2026-09-09, for the tenth time, a
session declined GPU work outright: *"the harness is live — it pins models to these cards
by UUID and can spawn on any of them mid-segment, which is exactly what voided two 5070 Ti
runs last time."* Each clause was true, and each had a fix that already existed: the fleet
routes delegations around a held card (0.113.14), `--drain --unload-seat` empties the seat
(0.113.16), and the pipeline has queued renders behind each other since ADR 0018. Two gaps
made the refusal look reasonable:

1. **The reservation verb did not queue.** A session that ran `gpu reserve` into a holder
   got `GPU held by text (pid …)` and stopped. Nothing in the message said the machine had a
   queue.
2. **A text lease did not stop loads.** ADR 0026 gated media only, reasoning that a text
   holder "unloads nothing, so a switch underneath it costs a measurement, not the machine".
   That stopped being true the day `--unload-seat` shipped: the holder *did* clear the cards,
   and the next interactive text call made llama-swap pull a multi-GB model straight back
   onto them, mid-run. That is the "spawn on any of them mid-segment" the session feared,
   and it voided the two runs it cited.

And no instruction surface — `gpu status`, `offload_status`, the operator's global rules —
told a session what to do with a held card other than not use it.

## Decision

1. **`gpu reserve` queues.** `--wait` (default **8 h**; `0` restores fail-fast) is how long
   the wrapper and the detached holder stand in line behind a current holder. The detached
   form's hidden child (`gpu hold`) is the process that queues, so the pid `reserved:` names
   is the one that took the card; the parent reports success only once that is true, or the
   child's exit when the line did not move in time. The wait prints exactly two stderr lines
   (`queued behind …`, `acquired after …`) — never one per poll, because the session wrapping
   the command turns each printed line into a notification. `gpulease.Acquire`'s
   declared-window short-circuit is **disabled** for a reservation (`Options.WaitOut`): it is
   right for a tool call with a 90 s budget and wrong for a caller that would otherwise give
   the job up, because holders release before their declared window as a rule (the wrapper
   form releases when its command ends). The first live proof of this change found exactly
   that: a `--wait 2m` waiter behind a `--for 3m` holder was refused at once, and the holder
   released six seconds later. Every refusal names the flag that would have kept queueing.

2. **`--unload-seat` implies `--exclusive`, and an exclusive text lease gates loads.** The
   lease record gains `exclusive`; `blocksLoad` in the admission gate treats
   `text && exclusive` exactly as media. A load under it rides its `cascade_remote_lanes`
   lane when one serves the model, otherwise waits the caller's own budget and returns a
   `LeaseError` naming the holder. Plain text leases keep ADR 0026's behaviour. `Inspect`
   and `infoFrom` become one builder so the stamp cannot reach `ErrHeld` and miss the gate.

3. **Every "held" surface ends with the queue command.** `gpulease.QueueHint` is one string
   shared by `gpu status`, the CLI refusals and `offload_status`, which now publishes the
   LOCAL lease under `gpu_lease` (held/class/reason/expiry/exclusive + `queue_with`).

4. **The operating rule, stated where sessions read it:** never refuse or defer GPU work
   because a card looks busy — reserve it, and the machine queues it. Delegations already
   route to the other nodes meanwhile.

## Consequences

- A session with a bench, a render or a training run to place has one command and one
  outcome: it runs, after whoever is ahead of it. "Busy" stops being a reason to write
  work off, which is what "the harness must carry over half of our total work" requires.
- Under an exclusive text hold, an interactive text call on the same box without a remote
  lane waits its own budget and fails naming the holder. That is the honest outcome — the
  cards are genuinely spoken for — and it is loud, so an operator configures a lane rather
  than discovering a voided measurement hours later. Boxes that never take exclusive holds
  see no change.
- An 8-hour default wait is a long time for a process to sit; it is also exactly how long a
  session would otherwise have spent not doing the work. `--wait 0` is there for the caller
  that genuinely wants an answer now.

## Extended 2026-10-02: a card is a place in line, so the agent lane takes a free one (register C-86, plan P4)

A held card is a place in line, and with card-scoped leases a lease holds some cards, not the box. The delegator therefore
asks whether the contract has a free local card before it asks whether the box is busy: `delegate.LeaseForContract` narrows the
local lease to the seats the contract could run on (`placement.AgentChain`, the list the placement table walks), and the local
box is busy for a contract only when **every** local agent seat it could use sits on a held card. The placement table gains
row 5c: when the home layer's agent seat fits the contract and its cards are held, the next declared layer that is not opt-in
and not dormant, whose agent seat fits the window and whose cards are free, takes it (on the three-card tier a card-2 render
moves the flagship lane to the single layer's card-0 seat). With none free the contract keeps the home seat and **queues at its
gate**, never a refusal, and the reason says the delegator may route it to another node. A contract that names its layer runs
there or waits there. See [GPU lease](../../systems/gpu-lease.md), "Consumers read a seat's cards, not the node". Pinned by
`TestAgentHomeFallsBackToNonIntersectingLayer`, `TestNoFallbackQueuesAndRoutesRemote`, `TestPlacementKeepsLocalSeatOnFreeCard`
and `TestLocalBusyFalseWhenAFreeCardServesTheSeat`.

## Alternatives considered

- **Keep fail-fast, document the queue.** Rejected: the same documentation has existed
  since 0.113.14 in `docs/systems/gpu-lease.md` and did not reach the session at the moment
  it read `GPU held by`. The behaviour has to be the default, and the hint has to be in the
  error.
- **Gate loads under every text lease.** Rejected for ADR 0026's reason — a plain text
  holder that left the tier resident loses nothing to a switch, while every interactive call
  on the box would lose the length of an eval. The stamp targets the case that actually
  voided runs.
- **Have the parent (not the hidden child) queue in `--detach`.** Rejected: the parent
  exits; a lease taken by a pid that is gone reads as reclaimable, and the whole point of
  `--detach` is a holder pid that is observable for the window's length.

## Related code

- `gpu_cmd.go` — `--wait`, `--exclusive`, `acquireQueued`, `heldHint`, the detach parent's
  queue loop, `gpu hold --wait --exclusive`
- `internal/gpulease/gpulease.go` — `Meta.Exclusive`, `Info.Exclusive`, `Options.Exclusive`,
  `QueueHint`, the single `infoFrom` builder, `ErrHeld` with the declared window
- `internal/modelaffinity/gpuwait.go` — `blocksLoad`
- `internal/mcpserver/mcpserver.go` — `localLeaseView`

## Related docs

- [docs/systems/gpu-lease.md](../../systems/gpu-lease.md) — "A held card is a place in line",
  "Exclusive text holds"
- [ADR 0018](0018-machine-wide-fenced-gpu-lease.md), [ADR 0026](0026-text-load-admissions-wait-for-the-media-lease.md)
- `docs/OPERATOR-GUIDE.md` — the delegate section's lease paragraphs

## Amendment 2026-10-03 (GPU routing P13b, the place in line reaches the media tools)

The Decision made the *reservation verb* queue. It left the other ingress, a media tool call, with a
bounded wait and then a refusal: `gpu_wait_ms` (90 s), then `gpu_busy`, which sent the caller back
to the end of a line it could not see, or away. That is the same defect one door over, and it sat on
top of a second one: a media call took the whole-node lease even when it used one card.

On a host that leases cards a media call now (1) asks the allocator for **one card**, or for the card
an explicit `comfy_cuda_device` names (a hard constraint, never re-picked), and holds a lease on it,
running in the ComfyUI instance bound to that card, so two calls run on two cards at once; and (2) when it
has waited its window with no card it answers with a **place-keeping token** (`gpu_queued`, a capacity
defer carrying `waiter_token`, `queue_position` and `eta_s`) instead of `gpu_busy`; the caller re-sends the
request with the token and resumes the place it left. A token has no process behind it, so its life is its
last poll: it holds its place for 30 s, is then skipped by every waiter (a whole-node barrier included) so
an absent client never blocks the line, and can be resumed for 10 minutes. A host that does not lease cards
keeps `gpu_busy` exactly as before. A call that holds the whole node leaves a token too on a host that
leases cards. Only a call that came through a door able to send the token back (the MCP server) leaves
one: the CLI verbs, the fleet dispatch and the image batch keep `gpu_busy`, because a token nobody can
claim would only hold a card back from the next caller for the grace.

What is deliberately not scoped: the **default** ComfyUI instance (port 8188) is one process for the box,
so a job that uses it holds the whole node, or (a pooled route) cards that every other such job on a box
of at most three cards must also hold, so two of them cannot run at once; on a larger box they hold the whole
node. A `run-graph` with several declared devices holds the whole node too: its graph is the caller's and the
default instance sees every card, so a lease on some of them would not confine it. A pin that cannot be turned into a card (the box declares
no `gpu_comfy_order`) keeps the whole node and today's `--cuda-device`; nothing is guessed from an index.
The tokens live in their own directory because an older binary prunes any waiter whose process has stopped
polling; on a host that mixes versions an older binary can take a card ahead of a token holder, which costs
the holder its place and never exclusivity.

Related code: `internal/pipeline/mediaadmit.go`, `mediaslots.go`, `internal/gpulease/tokens.go`,
`internal/gpualloc`, `internal/comfyinst`. Related docs: [media-generation.md](../../systems/media-generation.md)
("Per-card media admission"), [gpu-lease.md](../../systems/gpu-lease.md) ("A place in line for a caller that
cannot stay").

## Amendment 2026-10-11 (the card-only placement: a pair is the place in line, and a pair is never one card)

The per-card media admission above leases ONE card per call. The Wan placement (0.181.0) showed that a clip too big for one card can run on two
leased non-display cards with no host RAM, and the Qwen-Image routes have the same shape: the text encoder and the VAE on one card, the DiT on the
other (or split), through the MultiGPU loaders and a read-only weight reader. Their typed doors had to lease the PAIR, and the questions were what a
pair is, what happens when the box cannot give one, and what the call declares.

Decision, for a binding with `imagegen_placement` or `gen_edit_placement` set to `multicard` (opt-in, unset by default; a binding without it is the
lease, the argv and the declaration it always was):

1. **The plan is a named pair, not an allocation.** The box's two non-display cards, as a set. The display card is never in it, with the operator at the
   desk or away, and a card whose display state the driver did not report is not counted (the display-card rule of ADR 0057, without the away-operator opening of
   ADR 0075, which is for a one-card call). Which two of three non-display cards is a measurement nobody made, so a box with more than two is refused until the operator names
   the pair with `gpu reserve --devices`.
2. **A held card of the pair is a place in line, as any other.** The token names both cards, two multicard calls serialize, and a multicard call and a
   single-card call never share a card; the in-process slots are set-based, so the same rule holds under an inherited lease, where the call runs on both
   cards of a parent lease that holds exactly two non-display cards and is refused with the reason otherwise.
3. **It is never degraded.** A box without two such cards, a host that does not lease cards and an unreadable card table answer `gpu_lease_unavailable`
   (which a router may place elsewhere) with the reason and the way out, and run nothing: the whole-node fallback of every other route would hold the
   node for a call the runner then refuses, because it names no cards. A binding with no recipe is refused before any lease.
4. **The declaration is the pair's.** 0 host RAM only for a recipe whose host growth was measured with the read-only loader and whose per-card peaks fit
   the two leased cards; a predicted recipe declares the ordinary estimate and says it is predicted. An early merge of a guess costs a wait, never a
   false 0. The 0 is said (the pipeline's log, `gpu reserve`), because nothing corrects it afterwards. The per-card peaks follow the call: the DiT's total is
   the invariant, so a resident share below the recipe's puts the same bytes on the storage card, and a canvas above the recipe's cap is no recipe's figure.
5. **A row that was never run is held back, not launched.** A recipe row may carry a reason it may not launch (`blocked`); it stays in the table for the arm
   that would lift it, but the runner refuses it by name and the door, the estimate and the doctor treat the binding as one without a recipe. The 2.1 int8
   convrot row is held: its int8 DiT on the non-default device is a recorded fault of the loader, and no arm ran it there.

Alternatives rejected. *The allocator with a pair-sized plan* (`PickAuto` with two cards): it would let the display card into the pair when the operator is
away, and it chooses among cards by free VRAM, which says nothing about which two a recipe was measured on. *Falling back to one card* when one of the
pair is held: the placement exists because the model fits no single card, so a one-card run is an out-of-memory run that holds a card. *Falling back to the
whole node*: the same call, with the node held. *Declaring 0 for every recipe*: four of the five rows have no read-only-loader measurement.

Related code: `internal/pipeline/mediamulticard.go`, `mediaadmit.go` (`needMulticard`, `planMedia`, `acquireInherited`), `medialane.go`,
`internal/hostneed/multicard.go`, `internal/mediacap/multicard.go`, `internal/config` (`imagegen_placement`, `gen_edit_placement`),
`render/multicard-image.mjs`, `render/multicard-recipes.json`. Related docs: [media-generation.md](../../systems/media-generation.md) ("Card-only
image and edit"); [ADR 0057](0057-placement-scores-the-cards-the-harness-can-use.md); [ADR 0075](0075-the-display-layer-opens-under-the-presence-guard-and-leaves-when-the-operator-returns.md); [ADR 0058](0058-non-commercial-model-families-ship-only-as-named-license-tagged-opt-ins.md)
(a family overlay may carry the key).

## Amendment 2026-10-12 (A-RAM-15, the display card is open to the allocator up to a cap, at any presence)

The allocator behind a card-scoped lease (`gpu reserve --cards N`, the media admission path) kept the card the
monitor is attached to out of every automatic choice while the operator was at the desk, and opened it only when
`operator_presence` read away, above the display layer's desktop floor (ADR 0075). The place in line this ADR
describes is the same line, so the rule for who may be put on that card belongs here too. On 2026-10-11 the
operator replaced it: the display card may be used up to 60 percent at all times, unless he says he needs it.

What the allocator does now:

- **One key, `gpu_display_cap_pct`** (default 60, a whole number of percent). The display card is allocatable
  while the VRAM in use now, the desktop's own included, plus the request's declared footprint, is at most that
  share of its total VRAM. It is the display layer's `display_floor` arithmetic (`free - footprint >= floor`) with
  the floor set to the rest of the card; where the layers also declare an absolute `display_floor_gib`, the larger
  of the two floors holds. `0` is the operator's "I need the card" switch: the card is skipped as `display` and the
  skip names the key. `100` is the whole card. A value outside `0..100` refuses the load by name, and reads as
  closed (never as the whole card) where a caller goes on with the refused value anyway, as `gpu reserve` does.
  Unset and `0` are different values (the field is a pointer). The switch is live: the allocator reads the key from
  the config file each time it builds its input (`Config.LiveGPUDisplayCap`), so a `0` written while a request is in
  line or a server is running reaches the pick and the grant-time check; a file that cannot be read at that moment
  keeps the last value read from it.
- **No presence term.** `operator_presence` still decides the display layer's llama-swap twin guards and nothing
  else: the allocator reads no presence, so a locked screen, an idle desk and a game on the card are one question,
  answered by the VRAM in use at the moment of the pick.
- **A footprint is needed to be held to a share.** A request that declares none (no `--vram`) is not given the
  display card under a cap below 100, as the display layer's guard refuses a seat with no display footprint. At 100
  with no `display_floor_gib` declared there is no share to hold a footprint to, and the card is judged as any other
  is. A media call declares no VRAM footprint today, so the media tools do not take the display card below 100 until
  a measured footprint is fed to the allocator; `gpu reserve --cards N --vram X` does.
- **An unknown display stays closed.** A reading that could not say which card the monitor is on marks every card
  `display-unknown` and none of them is handed out, whatever the cap. Before, an operator-away setting overrode
  that; with no presence reading the safe answer is the one the desk already got.
- **The grant asks again.** The place in line was always decided against the rule as it stood at the enqueue, so
  the grant-time check (`gpulease.DesktopRefusals`, run through `Options.GrantCheck`) puts the cap again from fresh
  readings: a card that has grown past it while the request waited, or that the operator closed in the meantime, is
  given back and the request chooses again, with its arrival time kept.
- **The media door forces nothing on a live table.** On a table it could not refresh (register F24) it still keeps
  the screen's card closed (`AllocInput.DisplayStale`, the cap itself unchanged and the skip naming the table, not
  the key), because the cap is judged on the VRAM in use now and a stale table misstates exactly that.

The card-only pair of the 2026-10-11 amendment is unaffected: it is named, not allocated, and still never holds the
display card. The away-operator opening it contrasts with is replaced by this cap, which is for a one-card call.

Consequences to know. A display card with no resident seat sorts first (nothing to evict), so with the pair seat
loaded, `gpu reserve --cards 1 --vram 6` now prefers the screen's card to an eviction; that is the rule working, and
`gpu_display_cap_pct: 0` restores the old order. The cap bounds admission only: nothing limits a job after it is
placed, so the footprint has to be a measured peak, and one number per request cannot describe a donor slice beside
a compute share. `--devices` still names any card on the operator's word (superseded for the display card by the
amendment of 2026-11-10). The llama-swap twin guards
(`internal/placement/guards.go`, `display_floor` and `presence`) are unchanged.

Related code: `internal/gpulease/allocator.go`, `internal/gpualloc/input.go`, `internal/config/gpucards.go`,
`internal/pipeline/mediaadmit.go`. Related docs: [media-generation.md](../../systems/media-generation.md) ("The
allocator and the display card"), [ADR 0075](0075-the-display-layer-opens-under-the-presence-guard-and-leaves-when-the-operator-returns.md).

## Amendment 2026-10-14 (the card rule is stated once)

The place in line (clause 8), the per-card media door and the card-only placement (clause 7) and the display cap (clause 7, the allocator) above are collected with the rest of the card rule in [ADR 0094](0094-a-lease-names-its-cards-a-card-has-one-holder.md), which also lists what is not built: a media plan that always names its cards, and a local worker pool across cards.

## Amendment 2026-11-07 (the display card is open only while it is idle, and it is picked last)

The operator moved the monitors back to the 5070 Ti for months and gave the rule on 2026-11-07: "send 2 card jobs to
the 5060s first and 3 card jobs follow the rule of only using up to 60% of the 5070ti card WHEN IDLE so i can always keep
it interactive." Two parts of the 2026-10-12 amendment are superseded; the cap, its arithmetic and its `0` switch stand.

- **An idle gate in front of the cap** (supersedes "No presence term"). The allocator opens the display card only
  while it is idle, and idle is both readings at once (`gpualloc.DisplayBusy`, `AllocInput.DisplayBusy`): the card's
  utilization is known and under 15 percent (`gpualloc.DisplayIdleUtilPct`, a chosen figure: the desktop alone read
  0-4 percent on the `blackwell-3x16` reference box, a game 37-41 percent), and the operator is away by the presence probe
  (`placement.ProbePresence`) read with `Config.AllocatorPresenceMode` (`operator_presence` unset reads `auto` here:
  the console locked, or no input for `operator_idle_sec` with nothing fullscreen; `away` is his override, `present`
  his word that he is at the desk). Every failure to read is busy: an unknown utilization, and a presence the probe
  could not establish (off Windows, and from session 0 unless the console is locked). A busy card is skipped as
  `display` with the reason; only an unclaimed display card is read (a held card's utilization is its holder's job),
  and the grant-time check rebuilds the input, so a request queued while the card was idle is re-asked at the grant.
  The display layer's llama-swap twin guards still read `operator_presence` as before (unset = present there).
- **Non-display cards first** (supersedes "a display card with no resident seat sorts first"). The allocator's order
  puts every non-display card ahead of the display card before any other key, so `--cards 2` on the `blackwell-3x16`
  reference box takes the two 5060 Ti cards and a one-card pick takes the screen's card only when no other card qualifies.
- **A door for a launcher outside a lease: `gpu display-check --vram GiB`.** It is the allocator's display-card rule
  alone (`gpulease.DisplayAdmits` over the input every lease build reads), exit 0 admits and exit 3 refuses with the
  reason. The opencode-only three-card vLLM seat puts a pipeline stage on the display card through llama-swap, not a
  lease; the seat stub (`setup/templates/vllm-seat/windows-wsl/seat-cmd.ps1`) asks it when the seat's row declares
  `DisplayVramGiB` and starts nothing on a refusal (exit 6). From llama-swap's session 0 the desk cannot be read, so
  there "idle" means the console is locked (or `operator_presence: away`).

- **A whole-node worker is kept off the screen's card.** A whole-node media call whose worker starts no ComfyUI and
  computes on one CUDA device (sd.cpp, the Chatterbox voice worker) ran on `cuda:0`, which CUDA's fastest-first order
  makes the display card on the `blackwell-3x16` reference box, at any presence and with no cap. Its children now see
  only the non-display cards (`CUDA_VISIBLE_DEVICES` by UUID) unless `DisplayAdmits` would give the display card a job
  that declares no footprint (`offDisplayEnv` in `internal/pipeline/mediaadmit.go`). A route that drives ComfyUI keeps
  every card visible, because the default instance's `--cuda-device` indexes all of them; an existing
  `CUDA_VISIBLE_DEVICES` in the process is left alone.

What it does not do: it judges admission only, as the cap always did. A job or seat started while the card was idle is
not evicted when the operator comes back; it runs until it ends or llama-swap unloads it (ttl 300). The status
surfaces (`gpu status`, `gpu cards`, the `offload_status` brief) append the gate's reading to the display card's
`display cap` line (`idle_gate`, `idle_why` in JSON), so none calls the card open while the allocator keeps jobs off it.

Related code: `internal/gpulease/allocator.go` (`displayOpen`, `less`, `DisplayAdmits`), `internal/gpualloc/input.go`
(`DisplayBusy`, `BuildInput`), `internal/config/layers.go` (`AllocatorPresenceMode`), `internal/gpucards/gpucards.go`
(`MarkIdleGate`), `gpu_cards.go` (`runGPUDisplayCheck`).

## Amendment 2026-11-10 (naming the display card is not a way past its rule)

A request that names its cards (`gpu reserve --devices`, the cards its command pins itself to, the cards a lost lease
held when the reserve queues again, and the detached holder of any of these) used to enter the line as "the operator's
word", display card included. Agents name cards as well as operators do, and an agent's `--devices` lease on the display
card ran a render on the operator's screen while he was at the desk, taking the card to 83 % of its VRAM. The operator's
rule is that the display card is usable up to 60 % only while the display is idle, and no way of naming it is an
exception.

A named set that includes the display card (or a card of a reading that cannot say which card the monitor is on) is now
put to the allocator's own rule (`gpulease.DesktopRefusals`, `gpualloc.GrantCheck`, in `gpu_reserve_displaygate.go`). It
waits outside the line while the card is not open, joins the line with the grant-time check once it is, and waits again
if its turn comes after the operator is back. What no wait can change (a cap of 0, no `--vram` under a cap below 100, a
footprint over the cap's budget) is refused at once. The operator keeps his override where it always was, in the config
(`gpu_display_cap_pct`, `operator_presence`), not in a flag a session can type.

What it does not do: a whole-node lease is unchanged (maintenance leases need it), and its unpinned command is not
confined; a job admitted while the operator was away is not evicted when he returns; a Vulkan pin
(`GGML_VK_VISIBLE_DEVICES`) is neither read as a card pin nor confined.

## Amendment 2026-11-28 (the card-only placement is a set of two to four cards for LTX-2.5 and a pair for every other recipe, and a box with more cards serves it on the preferred ones)

The 2026-10-11 amendment made the card-only placement a named PAIR and refused a box with more than two non-display cards until the operator named the pair by hand. Two things
showed that was too narrow. A 20 s LTX-2.5 clip at 1920x1088 does not fit any pair of 16 GB cards: the sampler, the latent upscaler and the CUDA context take the whole compute card, so no part of the 20.1 GiB DiT
can stay on it, and the one storage card would need 22.7 GiB against 14.9 GiB usable. And the box the placement was built for has three non-display cards, so under the old rule it ran no
card-only call at all without a hand-made lease. Measured on 2026-11-28 on one workstation with three RTX 5060 Ti 16 GB cards (two on 8 PCIe lanes, one on 4 lanes in an external dock), the same 1920x1088x481 clip ran in
1,414.5 s of ComfyUI time on three cards, and a 1280x704x121 clip took 130.0 s warm on three against 124.0 s on two (two separate runs, not one controlled comparison).

Decision, for a binding with `videogen_placement` (or `imagegen_placement`, `gen_edit_placement`, `musicgen_placement`, `animategen_placement`) set to `multicard`. It supersedes clause 1 of the
2026-10-11 amendment where that says the plan is two cards and a box with more is refused, and the sentence of clause 2 that a parent lease must hold exactly two non-display cards; the rest of that amendment stands.

1. **The plan is a named SET.** It is two to four non-display cards for LTX-2.5 (`videogen_family: ltx25`) and exactly two for every other recipe (Wan 2.2 video, WAN-Animate-2, the image, edit and music recipes of
   `render/multicard-recipes.json`). It is still named, never allocated. The display card is never in it and a card whose display state the driver did not report is not counted. The runner has a flag of its own
   (`--wan-display-gb`) that lets a display card hold a named share of the DiT as its last storage card; the typed door never passes it, so no typed call includes the display card.
2. **More cards are storage, never compute.** The int8 DiT must compute on cuda:0 (ComfyUI-MultiGPU issue #220), and one card runs the sampler, so a third or fourth card holds donor blocks of the DiT and the
   VAEs and adds no compute. It buys a clip the pair cannot hold, not speed, and the recipes that fit a pair gain nothing from a third card, which is why they stay at two.
3. **A box with more non-display cards than the recipe takes serves it on the preferred ones, and does not refuse it.** The preference is `gpu_multicard_order`, a comma list of indices or UUID prefixes in the
   format of `gpu_comfy_order`: the cards it names come first in the order named, the others follow by lease id, and the call takes the first two (LTX-2.5 the first four). It is a preference and not a
   requirement, so an element that names no eligible card (an unknown card, the display card, a card of unknown display state, a card already named) is skipped and the rest still applies, and `doctor` reports a UUID in it that no live card has with the
   other card references. The order is the operator's to declare, as the ComfyUI order is, and the door does not guess it from a card's index or link width; unset it is lease-id order, which is deterministic.
4. **Fewer than two is refused, and a parent lease is the set.** A box with fewer than two non-display cards, a host that does not lease cards and an unreadable card table still answer `gpu_lease_unavailable` with the reason and the way
   out (`gpu reserve --devices <card>,<card>[,<card>[,<card>]]`). Under a parent lease the call runs on every card the lease holds, and only if they are distinct non-display cards, exactly two for a two-card recipe and two to four for LTX-2.5; a lease of three
   cards for a two-card recipe is refused with the reason, never run on two of them, and `gpu_multicard_order` does not apply, because the lease's own cards are the set.
5. **The declaration is the set's.** Clause 4 of the 2026-10-11 amendment holds: the door declares 0 host RAM only when the measured stages fit. For LTX-2.5 on three or four cards the stages are the compute card's (its share of the DiT, the latent upscaler and the context) and the storage cards'
   together (the rest of the DiT and both VAEs); a non-Windows host then declares 0, and a Windows host declares 24 GiB touched and 46 GiB of commit, stated, from the 2026-11-28 run (WDDM charges card allocations to commit). Four cards have no run of their own and use the same figures until one replaces them.

Alternatives rejected. *Every recipe on every non-display card*: the pair recipes gain nothing from a third card, and a card on a narrow link would carry weights for no gain. *Keeping the refusal of a box with more than two cards*: it left the one box the placement
was built for with no card-only call. *Choosing the cards by a rule* (link width, free VRAM, power): which cards suit a recipe was measured on one box only, so the operator declares it, as the ComfyUI order is, and the door does not guess.

Related code: `internal/pipeline/mediamulticard.go` (`planMulticard`, `preferredCards`, `acquireInheritedPair`, `ltxMaxCards`), `internal/hostneed/hostneed.go` (`ltxManyCards`, `videoWindowsFiguresMany`, `LTXMaxCards`), `internal/config`
(`gpu_multicard_order`, `CardRefs`), `render/wan-multicard.mjs` (`LTX_MAX_CARDS`, `resolveLtxCards`). Related docs: [media-generation.md](../../systems/media-generation.md) ("Model bindings", "What the typed door does", "LTX-2.5 on three or four cards").
