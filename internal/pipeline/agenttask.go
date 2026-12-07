// Node-side execution of a fleet "agent" delegation contract (multi-node
// delegation Task 4, §S2). runAgentTask drives the SAME agent.Build loop the
// MCP front door's agent_run uses — read-only tools over the job's context
// dir, recordless offload, no write/run/fetch/github capability — then
// re-packs the loop's final text into the contract's OutputSchema with ONE
// grammar-constrained completion on the same seat.
//
// Result contract: the pipeline result's Data is a marshaled
// core.AgentWireResult and OK is TRUE for every terminal outcome, defers
// included — a defer is a SUCCESS shape at the JOB level (the node did its
// job: it reported it could not complete the contract), mirroring the
// cascade's defer semantics; the fleet job must land terminal-done, never
// error. OK:false is reserved for internal wiring bugs (params missing), where
// an error-state job is the honest answer.
//
// Quarantine by construction: the wire result is assembled from a typed
// struct whose fields never include the transcript — remote reasoning cannot
// leak into the delegator's context.
package pipeline

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/dmmdea/offload-harness/internal/agent"
	"github.com/dmmdea/offload-harness/internal/buildinfo"
	"github.com/dmmdea/offload-harness/internal/config"
	"github.com/dmmdea/offload-harness/internal/core"
	"github.com/dmmdea/offload-harness/internal/delegate"
	"github.com/dmmdea/offload-harness/internal/gbnf"
	"github.com/dmmdea/offload-harness/internal/gpuactivity"
	"github.com/dmmdea/offload-harness/internal/gpulease"
	"github.com/dmmdea/offload-harness/internal/jobdir"
	"github.com/dmmdea/offload-harness/internal/llamaclient"
	"github.com/dmmdea/offload-harness/internal/modelaffinity"
	"github.com/dmmdea/offload-harness/internal/placement"
	"github.com/dmmdea/offload-harness/internal/seatrate"
	"github.com/dmmdea/offload-harness/internal/seatwait"
	"github.com/dmmdea/offload-harness/internal/servedwindow"
	"github.com/dmmdea/offload-harness/internal/swapclient"
	"github.com/dmmdea/offload-harness/internal/tokclient"
	"github.com/dmmdea/offload-harness/internal/validator"
)

const (
	// agentRepackMaxTokens bounds the structured re-pack completion — the same
	// budget buildExtract gives the extract task's grammar output (the re-pack
	// IS an extract over the loop's final text).
	// Raised 512 → 1024 on 2026-08-30: a four-field digest schema (three short
	// lists + a verdict) overflowed 512 on BOTH the 27B and the 4B seats —
	// "invalid json: unexpected end of JSON input", surfaced as an abstention
	// the caller could not tell from a real one. The 2026-08-28 long-extraction
	// abstentions on the 9B/4B were the same class. 1024 fits a bounded digest
	// with headroom and stays well inside every seat's window.
	agentRepackMaxTokens = 1024
	// agentRepackMaxTokensCap bounds repackBudget: the loop's own final budget
	// is capped at 8,192 (seatrate.FinalBudgetCap), and a re-pack that
	// must hold MORE than the answer it re-packs is not an extraction.
	agentRepackMaxTokensCap = 8192
	// agentRepackChatTimeout bounds the grammar-free chat fallback: one
	// completion over already-finished text, generously padded for a cold seat.
	agentRepackChatTimeout = 120 * time.Second
	// agentRepackAttemptFloor (0.115.23, register D-91) is the least wall a
	// re-pack attempt is started with: a grammar or chat re-pack of a long
	// answer is a full re-generation (a 12 KB answer ≈ 4,500 tokens ≈ 190 s on
	// the 4B), and an attempt that cannot finish only converts a finished
	// loop into "wall timeout after Ns".
	agentRepackAttemptFloor = 45 * time.Second
	// agentRosterProbeTimeout bounds the seat-residency roster fetch — the same
	// 10s mcpserver's plannerUnserved uses.
	agentRosterProbeTimeout = 10 * time.Second
	// repackMaxAttempts is the most seat completions repackStructured ever
	// spends: two grammar attempts (the truncation retry included) plus the
	// one grammar-free chat fallback. Named so repackAttemptDeadline (register
	// D-108, W-19) can divide what is left of the wall by what is still owed a
	// turn, instead of a single attempt assuming it is the only one left.
	repackMaxAttempts = 3
)

// runAgentTask executes one delegation contract. req.Params carries the
// DECODED contract + the materialized context dir (fleetnode.buildAgentRun
// owns decode/validation/materialization; nothing is re-validated here).
// warnSeatPin gates the seat-pin-probe failure warning to once per process —
// the same loud-once posture as the delegate corpus-loss warning: the failure
// matters to an operator, repeating it per run is noise.
var warnSeatPin sync.Once

// seatSourceNote says where a run's seat came from when it is NOT the config's own
// planner seat, "" when it is. Appended to the roster defer so a placed or
// delegator-chosen seat is never mistaken for the agent_model the operator wrote
// (register C-95: a config copy that kept the node's layers).
func (p *Pipeline) seatSourceNote(seat string, placed *core.Placed) string {
	planner := p.cfg.AgentPlannerModel("")
	if seat == "" || seat == planner {
		return ""
	}
	key := "agent_model"
	if strings.TrimSpace(p.cfg.AgentModel) == "" {
		key = "model"
	}
	if placed != nil && placed.Layer != "" {
		return fmt.Sprintf(" - the seat was chosen by placement (layer %q, role %q), not by this config's %s %q; a config that declares layers lets placement pick the seat", placed.Layer, placed.Role, key, planner)
	}
	return fmt.Sprintf(" - the seat was set by the caller or delegator, not by this config's %s %q", key, planner)
}

func (p *Pipeline) runAgentTask(ctx context.Context, req core.Request, meta core.Meta, start time.Time) core.Result {
	// Params shape errors are internal wiring bugs (this task type is only
	// reachable through buildAgentRun), so they are honest job-level ERRORS —
	// not wire defers, which would claim "the node ran the contract and could
	// not complete it" about a contract that never ran.
	contract, ok := req.Params["contract"].(core.AgentContract)
	if !ok {
		meta.LatencyMs = time.Since(start).Milliseconds()
		return core.Result{OK: false, Reason: "agent task: params carry no decoded contract (fleetnode.buildAgentRun owns materialization)", Meta: meta}
	}
	contextDir, _ := req.Params["context_dir"].(string)
	if contextDir == "" {
		meta.LatencyMs = time.Since(start).Milliseconds()
		return core.Result{OK: false, Reason: "agent task: params carry no context_dir (fleetnode.buildAgentRun owns materialization)", Meta: meta}
	}

	// Seat resolution (ADR 0052): the planner default, overridden by a seat a
	// delegator already decided (Params "seat"/"placed", from RunAgentContract's
	// options — the decision was made once, over the same table, and is
	// published verbatim), else — on a composite box — by the layer a dispatched
	// contract names, re-decided HERE with this box's own live readers so the
	// display-card guards are evaluated where the card is (council R5/R6). A
	// plain box has one implicit layer: contract.layer changes nothing and no
	// placed block is published (the byte-identical constraint).
	seat := p.cfg.AgentPlannerModel("")
	var placedPtr *core.Placed
	if pl, _ := req.Params["placed"].(*core.Placed); pl != nil {
		placedPtr = pl
		if pl.Seat != "" {
			seat = pl.Seat
		}
	}
	if override, _ := req.Params["seat"].(string); override != "" {
		seat = override // an explicit seat wins over the block's
	}
	meta.Model = seat
	nodeID := p.cfg.FleetNodeID
	if nodeID == "" {
		// Same rule as /fleet/health: empty fleet_node_id = the OS hostname, so
		// a shared config never bakes one box's name into another's results.
		if hn, herr := os.Hostname(); herr == nil {
			nodeID = hn
		}
	}
	var contention *seatwait.Budget // set once the wall exists; finish reads it
	var busyWatch *agent.Monitor    // set once the liveness monitor exists; finish reads its busy-hold total
	var admitted time.Duration      // the admission pre-flight, if any; finish reports it
	var admitNote string            // why the pre-flight could not settle residency (probe error / budget)
	var coherenceNote string        // what the post-warm coherence probe found, when it ran (D-118)
	wire := core.AgentWireResult{SchemaVersion: core.AgentWireSchemaVersion, NodeID: nodeID, Seat: seat, Placed: placedPtr}

	// finish is the ONE exit for every terminal wire result (success or defer):
	// it stamps WallMs, records the ledger row, and wraps the marshaled result
	// as a job-level success — so no return path can forget the defer-is-done
	// contract or the telemetry.
	finish := func(w core.AgentWireResult) core.Result {
		w.WallMs = time.Since(start).Milliseconds()
		if contention != nil {
			w.ContentionWaitSec = contention.Spent().Seconds()
		}
		if busyWatch != nil {
			w.QueuedMs = busyWatch.QueuedTotal().Milliseconds()
		}
		meta.QueuedMs = w.QueuedMs
		if admitted > 0 {
			w.AdmissionWaitSec = admitted.Seconds()
		}
		w.AdmissionNote = admitNote
		w.CoherenceNote = coherenceNote
		// The ledger's tok_per_s column (empty on agent rows until 0.115.21): the calibrated seat rate, else the
		// observed decode rate (0.131.1). The fallback used to sit inside the SeatTokS > 0 branch, where it could
		// never fire, so rows with no calibrated sample stayed empty.
		if w.SeatTokS > 0 {
			meta.TokPerSec = w.SeatTokS
		} else if w.ObservedTokS > 0 {
			meta.TokPerSec = w.ObservedTokS
		}
		meta.LatencyMs = w.WallMs
		meta.TokensOut = w.TokensOut
		meta.SeatTokensIn = w.SeatTokensIn
		// The job behind the row (D-101): what the wire already knows, so the
		// ledger row can say which job, how many steps and why it stopped.
		meta.Steps = w.Steps
		meta.StopReason = w.StopReason
		meta.RepackMs = w.RepackMs
		meta.RepackAttempts = w.RepackAttempts
		meta.SeatConfigSHA256 = w.SeatConfigSHA256
		if jid, _ := req.Params["job_id"].(string); jid != "" {
			meta.JobID = jid
		}
		if pj, _ := req.Params["parent_job_id"].(string); pj != "" {
			meta.ParentJobID = pj // an inner row of the delegator's job (C-62)
		}
		data, merr := json.Marshal(w)
		if merr != nil {
			return core.Result{OK: false, Reason: "agent task: marshaling wire result: " + merr.Error(), Meta: meta}
		}
		if w.Deferred {
			p.recordDeferClassed(req.Task, meta, len(req.Input), w.Reason, w.DeferClass)
		} else {
			p.record(req.Task, meta, len(req.Input))
		}
		return core.Result{OK: true, Data: data, Meta: meta}
	}
	// Every defer names its CLASS (core.DeferClass*): the reason is prose for a
	// human, the class is what the delegator's exit code and the corpus can
	// branch on. Passing it as a parameter — rather than inferring it from the
	// reason string downstream — is what keeps "llama-swap is down" from
	// arriving as the same quiet green defer as "the model answered wrongly".
	deferWire := func(class, reason string) core.Result {
		w := wire
		w.Deferred = true
		w.DeferClass = class
		w.Reason = reason
		return finish(w)
	}

	if contract.Layer != "" && p.cfg.Composite() && placedPtr == nil {
		dec := placement.DecideOnLayer(
			placement.RequestForContract(contract, placement.EstimateTokens(contract), p.cfg.AgentMaxTokens),
			p.cfg.Layers, contract.Layer, p.live())
		// The decision is published whether it admitted or refused: a guard
		// defer must name the guard (branchable), not just a sentence — on
		// the wire AND on the ledger row. finish reads meta, so the row's
		// layer/seat are stamped here, before the defer return, or the row
		// would carry layer "" and the planner seat for a refusal that named
		// the triple layer's seat (council R8's `layer` column would count
		// zero guard refusals on that layer).
		placedPtr = &dec.Placed
		wire.Placed = placedPtr
		meta.Placed = placedPtr
		if dec.Defer {
			if dec.Placed.Seat != "" {
				// The seat the guard refused is the seat this defer is about;
				// the planner default never saw the contract.
				seat = dec.Placed.Seat
				wire.Seat = seat
			}
			meta.Model = seat
			return deferWire(dec.DeferClass, dec.Reason)
		}
		if dec.Seat != "" {
			seat = dec.Seat
			wire.Seat = seat
		}
	}
	meta.Model = seat
	meta.Placed = placedPtr

	if seat == "" {
		return deferWire(core.DeferClassConfig, "no agent seat resolvable (agent_model and model both empty)")
	}

	// The contract's TimeoutSec is the WALL: the run's EXPECTATION, not its
	// deadline (ADR 0055). What ends a run is a stall or the liveness CEILING
	// (CeilingFor: max(3 x estimate, 2 x wall, 1800 s)). The structured re-pack
	// alone is held to the wall, plus the liveness slack, by a token budget and a
	// deadline check before each attempt (repackOpts.fit), never by cutting a
	// request in flight. DecodeAgentContract guarantees a positive value on the
	// wire path; the default covers in-process callers.
	timeoutSec := contract.TimeoutSec
	if timeoutSec <= 0 {
		timeoutSec = core.AgentTimeoutSecDefault
	}
	// Auto wall (register D-03, 0.126.0): a contract whose caller named no
	// timeout_sec carries the wire default and the timeout_auto marker, and
	// THIS node — the one that knows its seat's measured rate — sizes the wall
	// from the same estimate it publishes as wall_estimate_sec, clamped to the
	// wire bounds, and reports what it ran under as wall_sec. Stamped exactly
	// once, here: the loop, the estimate and the final-budget fit below all
	// read the stamped value. A seat with no rate yet runs the default, as
	// before, and the log says so. Both doors (fleet node and local delegate)
	// run this function, so neither can drift from the other.
	rates := p.seatRates()
	if contract.TimeoutAuto {
		auto, note := AutoWallFor(p.cfg, contract, seat, rates.Get(seat))
		if auto > 0 {
			timeoutSec = auto
			wire.WallSec = auto
		}
		log.Printf("agent task: %s", note)
		contract.TimeoutAuto, contract.TimeoutSec = false, timeoutSec
	}
	wall := time.Duration(timeoutSec) * time.Second
	// Register the run (0.117.0, register D-93) BEFORE admission, so a drain or
	// a status reader sees it while the seat is still loading for it, and hold
	// at the cordon: a draining or exclusive text hold, or a media lease,
	// admits no NEW run. Running work completes; new work waits its admission
	// budget here — never inside the wall — and defers with the holder named.
	// Before this, the warm-up below loaded the seat straight past the fence
	// (10:20:03 on 2026-09-14, onto cards a render held).
	// The run records the pins of its seat (plan P5): a drain waits only for runs on the cards a
	// lease holds, and a single-card seat's run-cap line is its card's.
	seatPins, _ := modelaffinity.PinsFor(seat)
	act := gpuactivity.Start(p.cfg.GPULockPath, p.cfg.StateDir, gpuactivity.Run{Seat: seat, Kind: "contract", Origin: nodeID, Goal: contract.Goal, MaxSteps: contract.MaxSteps, Phase: gpuactivity.PhaseAdmission, Devices: seatPins})
	defer act.End()
	// ONE admission budget for the cordon, the pre-flight and the warm-up: the
	// three share a deadline, and the time spent at the cordon is reported as
	// admission time (reviewer finding, 0.117.0: each had its own full window).
	admissionEnd := time.Now().Add(admissionBudget(p.cfg.AgentAdmissionWaitSec))
	// THE FENCE CHECK (register S-26), BEFORE the cordon below. Under a lease
	// this process does not hold and that refuses new runs — an exclusive text
	// hold, a draining cordon, a media render — the cordon cannot succeed:
	// nothing this run can do inside its own budget releases another process's
	// lease. It polled that file for the WHOLE admission budget anyway (47 rows
	// in three days, 300 s each, 3.92 h) and then deferred `capacity` — which is
	// precisely the class the delegator re-places on another node. The verdict
	// was on disk before the first poll, so say it now and let the re-placement
	// happen five minutes earlier.
	//
	// ForeignFence, not Fenced, and only a FENCING hold: `gpu reserve --drain
	// --unload-seat -- <session>` runs its own work under GPU_LEASE_EPOCH on the
	// cards it cleared, and a plain non-fencing text reservation still WAITS at
	// the cordon (ADR 0032, "a peer-held seat is waited for"). This changes only
	// the hold whose answer cannot change inside the wait.
	//
	// The lease read is the CORDON's own armed directory (config.Load arms it),
	// not an independent resolution from this config: a pre-check that predicts
	// what AwaitRunSlot will do has to read what AwaitRunSlot reads, or the two
	// can disagree — and a process that never loaded a config has that gate
	// deliberately inert, which this check must be too.
	//
	// The read is narrowed to the cards THIS seat is pinned to (plan P4): a media render on
	// card 2 is not a fence on a seat that lives on card 0, and AwaitRunSlot below reads
	// the same narrowed lease, so the pre-check still predicts what the cordon will do.
	if dir := modelaffinity.GPULeaseDir(); dir != "" {
		lease := modelaffinity.ScopeToModel(modelaffinity.InspectLease(dir), seat)
		if fenced, why := delegate.ForeignFence(lease); fenced {
			return deferWire(core.DeferClassCapacity, fmt.Sprintf(
				"gpu busy: %s; no new run is admitted on this box until it is released (%s)", why, delegate.HolderLine(lease)))
		}
	}
	cordonStart := time.Now()
	if lerr := modelaffinity.AwaitRunSlot(ctx, p.cfg.Endpoint, seat, admissionEnd); lerr != nil {
		admitted = cordonWait(cordonStart)
		admitNote = "held at the cordon for the admission budget"
		return deferWire(core.DeferClassCapacity, "gpu busy: "+lerr.Error())
	}
	// The LOCAL run cap (register C-42): the fleet caps the jobs it sends
	// here; this caps the runs this box starts on its own seat — a
	// delegation's local leg and a fleet job alike — own record excluded, in
	// FIFO order. The wait in line is bounded by the run's own wall, not the
	// admission budget (register C-60, 0.143.0), and the admission deadline
	// moves out by the time spent in line, so the pre-flight, the cold load
	// and the probes below keep their whole budget. A slot that never frees
	// is a capacity defer, re-placeable, never a refusal.
	var seatLineWaited time.Duration
	if reg, rerr := gpuactivity.Open(p.cfg.GPULockPath, p.cfg.StateDir); rerr == nil {
		capStart := time.Now()
		capEnd := modelaffinity.SeatCapDeadline(ctx, capStart, wall, admissionEnd)
		seatRuns := func(now time.Time, names ...string) []gpuactivity.Run {
			return reg.OnSeatPinned(now, seatPins, names...)
		}
		if serr := modelaffinity.AwaitSeatLine(ctx, seatRuns, seat, "", act.ID(), p.cfg.FleetConcurrencyLimit(), p.cfg.SeatMore(seat), capEnd, seatLineHeartbeat(ctx, act)); serr != nil {
			admitted = cordonWait(cordonStart)
			admitNote = "held at the seat cap for the run's wall"
			return deferWire(core.DeferClassCapacity, "seat busy: "+serr.Error())
		}
		seatLineWaited = time.Since(capStart)
		admissionEnd = admissionEnd.Add(seatLineWaited)
	}
	admitted = cordonWait(cordonStart)
	// Admission pre-flight (2026-09-02): the wall must not pay for ANOTHER
	// session's model swap. llama-swap queues a request silently while it
	// evicts and loads, so a contract that arrived mid-swap spent its whole
	// wall in that queue and reported "wall timeout" — the 600 s failures
	// several parallel sessions reported on 2026-09-01. Wait, bounded and
	// OUTSIDE the wall, until nothing on the endpoint is mid-swap; then start
	// the clock. Known bound: the drain phase before a swap shows nothing
	// non-ready, so a swap that begins a second later is still charged to the
	// wall — this removes the swap WINDOW from the wall, not the race.
	preflight, preNote, loadSeen, seatReady, seatAbsent := awaitSeatAdmissionLoad(ctx, p.cfg.Endpoint, seat, time.Until(admissionEnd))
	preflightEnd := time.Now()
	admitted += preflight
	admitNote = preNote
	if admitNote != "" {
		log.Printf("agent task: seat admission (%s): %s", seat, admitNote)
	}
	// The host-RAM gate on a load this contract would START (seathostram.go): a seat the pre-flight established has no row in
	// /running, with no load in flight, is loaded by the warm-up below, so the host is asked first, by the warm-back's rule. A
	// load already in flight or a seat already loaded is not refused here, and neither is a seat whose state could not be told:
	// the commit charge the rule reads already holds a loaded seat, so judging its footprint again refuses it against itself.
	var hostWaited time.Duration // the time a patient door spent waiting for host memory: admission, not charged to the warm-up
	if seatAbsent && loadSeen.IsZero() {
		if m, err := p.scopedManager(); err == nil {
			// The gate settles for up to a minute (seathostram.go): that wait is admission time, counted whether the host then
			// gave the memory back or not. preflightEnd stays where the pre-flight ended: it bounds a cold load the pre-flight
			// watched, and the settle is not one.
			// Who waits for the host is the delegator's to say (LocalOptions.HostRAMWait): absent = this gate settles as it always did.
			var hostWait *time.Duration
			if hw, ok := req.Params["host_ram_wait"].(time.Duration); ok {
				hostWait = &hw
			}
			why, settled, settleNote := SeatColdLoadAdmission(ctx, p.cfg, m, seat, time.Until(admissionEnd), hostWait)
			admitted += settled
			if why != "" {
				log.Printf("agent task: seat %s not loaded: %s", seat, why)
				return deferWire(core.DeferClassCapacity, core.HostRAMReason+why+"; the seat was not loaded, and this contract is re-placeable")
			}
			if hostWait != nil && *hostWait != 0 {
				// A door that waited for the host as the line (a caller with none) moves the admission deadline out by that
				// wait, as the seat-cap line above does: the cold load and the probes below keep their whole budget. Without
				// this a wait that used the budget left the warm-up none, and the load of several minutes ran inside the wall.
				hostWaited = settled
				admissionEnd = admissionEnd.Add(settled)
			}
			if settleNote != "" {
				log.Printf("agent task: seat admission (%s): %s", seat, settleNote)
				admitNote = joinAdmissionNotes(admitNote, settleNote)
			}
		}
	}
	// Cold-load warm-up (0.115.11, register D-64): the pre-flight above settles
	// ANOTHER model's swap, but a seat that is simply not loaded used to load on
	// the loop's first call — INSIDE the wall. A vLLM seat's cold load is
	// 125–250 s on the fleet (seven <node-c> cold starts in two hours on
	// 2026-09-10 under ttl 300), so a 300 s contract could spend most of its
	// wall before the first token. Warm it here, on the admission budget's
	// remainder, and start the clock when the seat reads ready.
	var coldLoad time.Duration // this run's observed cold load, if it waited for one (seat-rates.json)
	var coldLoadEnd time.Time  // when the seat became ready for this run: a load ends at one instant for everyone waiting on it
	var coldLoaded bool        // the warm-up ATTEMPTED a load this run (D-118 reads this, never coldLoad > 0: a sub-tick load measures 0)
	act.Phase("cold-load")
	var warmSt warmStatus
	warmed, warmNote, warmAttempted, warmLoaded := warmSeatWith(ctx, p.cfg.Endpoint, seat, admissionBudget(p.cfg.AgentAdmissionWaitSec)-(admitted-hostWaited-seatLineWaited), &warmSt)
	warmEnd := time.Now()
	// Admission time whether or not a load was attempted: a warm-up held behind
	// a GPU lease (2026-09-22) spends the budget waiting and loads nothing. Every
	// other non-attempt returns zero, so this changes nothing else.
	admitted += warmed
	if warmAttempted {
		// coldLoaded is "the warm-up ATTEMPTED a load", and warmSeat is the only
		// thing that knows it: a sub-tick load measures 0 and, since W-08, a note
		// is also returned by exits that warmed nothing. Deriving it from either
		// silently un-fired the D-118 coherence probe on a fast box.
		coldLoaded = true
		if warmLoaded {
			// Only a load the warm-up CONFIRMED is a measurement of one. A start that
			// failed (llama-swap refused it, the request errored, the budget ran out
			// under a load still in progress) is the cost of a failed start: during the
			// 2026-09-29 outage every admission ended that way for 18 minutes, and each
			// was recorded as a 3 s cold load.
			coldLoad = warmed
			coldLoadEnd = warmEnd
			// The cold load is measured from the FIRST moment this run saw its seat
			// loading (register C-66), not from the warm-up's own start: when the
			// pre-flight already waited on the load — the seat was `starting` when the
			// run arrived, and its admission budget ran out — the warm-up joined it for
			// its last seconds only, and that tail was recorded as the whole load (12.4 s
			// against a real 178-271 s).
			if !loadSeen.IsZero() {
				if d := warmEnd.Sub(loadSeen); d > coldLoad {
					coldLoad = d
				}
			}
		}
	} else if !loadSeen.IsZero() && seatReady {
		// Nothing left to warm: the pre-flight waited out a load it saw start —
		// someone else's request began it. The wait, from the first sighting to the
		// seat reading ready, is the load as far as this run saw it.
		coldLoad, coldLoadEnd = preflightEnd.Sub(loadSeen), preflightEnd
	}
	if warmNote != "" {
		log.Printf("agent task: seat warm-up (%s): %s", seat, warmNote)
		if admitNote == "" {
			admitNote = warmNote
		} else {
			admitNote += "; " + warmNote
		}
	}
	// THE SEAT RACE RULE (plan P4). The warm-up passed the lease fence before it loaded the
	// seat, so a lease claimed during the load (and whose --unload-seat ran before the model
	// was resident) now holds cards this seat has landed on. The seat yields: it unloads
	// itself, and the contract is re-placeable (capacity) instead of running beside a render.
	if warmLoaded {
		if yielded, why := modelaffinity.YieldIfFenced(ctx, p.cfg.Endpoint, seat); yielded {
			return deferWire(core.DeferClassCapacity, "gpu busy: "+why+"; the seat yielded the cards and this contract is re-placeable")
		} else if why != "" {
			log.Printf("agent task: seat %s: %s", seat, why)
		}
	}
	if warmSt.Refused >= 500 {
		// The warm-up was refused with a server error and there is positive
		// evidence the seat's process died at start (register C-76, R-05;
		// warmStartFailed): proceeding into the wall spends the whole wall on a seat
		// that cannot answer (one run filed a 358 s EngineCore death after exactly
		// this). With agent_warm_failure_defer it is reported at once, as the seat's
		// health, before any wall exists — nothing was served — and the delegator
		// gives the contract one retry on another node. A 404 (the seat's name is
		// unknown here), a timeout and every busy shape keep proceeding.
		if p.cfg.AgentWarmFailureDefer {
			return deferWire(core.DeferClassInfrastructure, core.SeatWarmFailedReason+warmNote)
		}
		// Audit mode (the default): the run proceeds as it always did and the wire
		// says what enforcement would have done, so the would-be defers can be counted.
		audit := fmt.Sprintf("this run would have deferred at once (HTTP %d, the seat's process did not start; agent_warm_failure_defer is off): proceeding into the wall", warmSt.Refused)
		log.Printf("agent task: seat warm-up (%s): %s", seat, audit)
		admitNote = joinAdmissionNotes(admitNote, audit)
	}
	// Post-warm COHERENCE probe (register D-118). A seat that is HEALTHY by
	// every other gate can still be numerically broken: on 2026-09-16/17 a
	// Qwen3.8-27B GSQ seat (fp8_e5m2 KV, RTX 5060 Ti, vLLM 0.29 / FlashInfer)
	// passed /health, /v1/models, the speed probe and the READY smoke, then
	// answered every contract with `<tool_call>!!!!!!!!!!!!!!!!!!!!…` to the cap
	// — 126–336 s of degenerate output each, filed as `unparsed_tool_call`.
	// One ≤ 96-token question here, on what is left of the ADMISSION budget and
	// BEFORE the wall context exists, turns that into a seconds-long
	// infrastructure defer the delegator can re-place on another node.
	//
	// The probe's own time is added to `admitted`, so the wall bookkeeping
	// stays honest: it is admission, not run time, and the wire says so.
	if CoherenceProbeWanted(p.cfg, coldLoaded) {
		act.Phase("coherence-probe")
		// Less the patient host wait and seat-line wait, like the warm-up: those waits moved the admission deadline out, they did not spend the budget.
		v := ProbeSeatCoherence(ctx, p.cfg, seat, admissionBudget(p.cfg.AgentAdmissionWaitSec)-(admitted-hostWaited-seatLineWaited))
		admitted += v.Spent
		RememberCoherence(p.cfg.Endpoint, seat, v)
		if v.Ran {
			coherenceNote = v.Note
		}
		if v.Note != "" {
			log.Printf("agent task: seat coherence (%s): %s", seat, v.Note)
		}
		if v.Broken {
			// Infrastructure, not abstention: the seat answered, and what it
			// answered says the stack under it is broken. The delegator reads
			// core.IncoherentSeatReason off the reason and gives the contract
			// one retry on a DIFFERENT node (delegate.IncoherentSeatDefer).
			return deferWire(core.DeferClassInfrastructure, v.Note)
		}
	} else if note, ok := RecallIncoherentSeat(p.cfg.Endpoint, seat); ok {
		// A WARM run on the seat this process already caught (reviewer
		// finding, D-118). Under the default "cold" policy only the loading
		// contract is probed, and the defer unloads nothing — the broken seat
		// stays resident and contracts 2..N would each spend a whole wall on
		// the output contract 1 already proved degenerate. The memo is cleared
		// by the seat's next cold load, by any later non-broken probe, and by
		// its own TTL, so a fixed seat is never stuck here.
		coherenceNote = note
		log.Printf("agent task: seat coherence (%s): %s", seat, note)
		return deferWire(core.DeferClassInfrastructure, note)
	}
	// Seat-residency probe — the mirror of mcpserver's plannerUnserved gate: a
	// POSITIVE "roster answered and the seat is absent" defers before any
	// planner call; an unreachable/empty roster proceeds and lets the loop's
	// first chat call surface the real transport error.
	//
	// It runs BEFORE the window probe below, and on the admission context for
	// the same reason: the probe reads /upstream/<seat>/props, and llama-swap
	// answers that route by LOADING the model. Asking it about a seat this
	// endpoint does not serve would cold-start something as the side effect of a
	// run that is about to defer — the side effect the seat-pin probe is placed
	// after the loop to avoid.
	if roster, rerr := swapclient.FetchRoster(ctx, p.cfg.Endpoint, agentRosterProbeTimeout); rerr != nil {
		// Fail-open is right (the loop's first chat call surfaces the real
		// transport error with far more detail), but SILENT fail-open is not:
		// this is the first place a dead or misconfigured endpoint shows, and
		// swallowing it turns the follow-on loop error into a mystery.
		log.Printf("agent task: seat roster probe of %s failed (proceeding; the loop will surface any real transport failure): %v", p.cfg.Endpoint, rerr)
	} else if roster.Len() > 0 && !roster.Serves(seat) {
		// Name the source when it is not the config's own planner key (register
		// C-95): a seat a placement decision or a delegator chose is not the seat
		// the operator wrote under agent_model, and a config copy that kept the
		// node's layers deferred here on a seat it never named.
		return deferWire(core.DeferClassConfig, fmt.Sprintf("agent seat %q is not in the endpoint's served roster%s", seat, p.seatSourceNote(seat, placedPtr)))
	}
	// The SERVED-WINDOW probe is the last admission step, and it runs HERE —
	// before the wall context exists (register S-24). agent.ProbeServedWindow
	// carries a ten-minute cold-start budget on purpose: it is allowed to absorb
	// a seat's load, because the caller is about to use exactly that seat. Run on
	// the WALL context, as it was until now, that licence was spent out of the
	// contract's own clock, and a slow or cold seat consumed the whole wall
	// before the first token — reported as a wall timeout, with nothing to show
	// for it. Every other pre-token step (cordon, pre-flight, warm-up, coherence)
	// is already paid from admission; this one now is too, bounded by the same
	// deadline and reported in the same admission_wait_sec.
	//
	// An admission budget already spent leaves the probe a dead context, so it
	// fails open to this box's agent_ctx_tokens — the same fallback an
	// unanswerable probe has always taken. That is the right trade: a box that
	// spent 300 s loading has a cold-start problem, not a window problem, and
	// the alternative is handing the wall back the licence this fix removes.
	act.Phase(gpuactivity.PhaseWindowProbe)
	probeStart := time.Now()
	// What the harness believed about this seat's window BEFORE this run's own reading lands in the
	// store: the remembered engine report, else the serving config's statement, else the key (ADR 0106).
	known := servedwindow.Known(p.cfg, seat, p.cfg.AgentCtxTokens)
	probeEnd := admissionEnd
	if warmLoaded && time.Until(admissionEnd) < servedwindow.LoadedReadTimeout {
		// The warm-up confirmed the seat ready, so the window is one cheap read away; a load that
		// finished at the edge of the budget must not strip the probe of its turn (ADR 0106).
		probeEnd = time.Now().Add(servedwindow.LoadedReadTimeout)
	}
	pctx, pcancel := context.WithDeadline(ctx, probeEnd)
	probed, probeOK, probeFence := agent.ProbeServedWindowChecked(pctx, p.cfg.Endpoint, seat)
	probeCtxErr := pctx.Err() // read BEFORE the cancel below, which would mask a spent deadline
	pcancel()
	admitted += time.Since(probeStart)
	if probeFence != nil {
		// A render or an exclusive hold took the card AFTER this run passed the
		// cordon, and the seat is not resident (2026-09-22). The probe's route
		// would have loaded the seat onto the held card, so it was never sent,
		// and it waited for the card inside the admission budget. Starting the
		// run now would only move the same wait into the wall — every request it
		// makes waits behind the same fence — so it defers `capacity` with the
		// holder named, before any wall exists, and the delegator re-places it.
		admitNote = joinAdmissionNotes(admitNote, "window probe held behind the GPU lease for the admission budget")
		return deferWire(core.DeferClassCapacity, "gpu busy: "+probeFence.Error())
	}
	// WHICH window the loop is about to budget against, and where it came from.
	// agent.ResolveContextTokens has always returned that line and both doors
	// dropped it (`effCtx, _ :=`), so a run that silently compacted at the 8,192
	// fallback was indistinguishable on the wire from a correct one — the same
	// invisibility that let the MCP door measure 8,192 cold and 114,688 warm for
	// months without anyone being able to say which run was which.
	configuredCtx := known.ForRun()
	if configuredCtx <= 0 {
		configuredCtx = p.cfg.AgentCtxTokens
	}
	effCtx, ctxNote := agent.ResolveContextTokensFrom(0, probed, configuredCtx, known.Source, probeOK)
	if probeOK {
		servedwindow.Remember(p.cfg, seat, probed) // at the probe: a run that later defers still taught the box
	}
	wire.CtxWindowNote = ctxNote
	if ctxNote != "" {
		log.Printf("agent task: %s", ctxNote)
	}
	// A fallback the ADMISSION BUDGET caused is an admission finding, not just a
	// window one: it is the cost of this change's own trade (the probe no longer
	// gets to spend the wall), and it belongs beside the steps that spent the
	// budget.
	if !probeOK && errors.Is(probeCtxErr, context.DeadlineExceeded) {
		admitNote = joinAdmissionNotes(admitNote, "window probe ran out of admission budget; "+ctxNote)
	}
	// Publish the wall this run is ACTUALLY under (register D-116), HERE — at
	// the one line where the wall actually begins, and never before it. The
	// node door writes it onto the job record, so a poll of a RUNNING job
	// carries it and the delegator can bound its own clock by the node's,
	// instead of learning the number only from a final result a dead node
	// never sends. No reporter on the context (the local lane, a test) = a
	// no-op.
	//
	// WHY NOT AT THE SIZING (where it was first written, D-116 review finding
	// 1): everything above this line — the fence check, the cordon wait, the
	// llama-swap pre-flight, the cold-load warm-up, the coherence probe and the
	// served-window probe — is ADMISSION, up to admissionBudget (300 s by
	// default) spent in job state `running` because the node claims a job
	// before it runs it. Publishing the wall at
	// the top made `wall_sec` mean "a wall was SIZED", and a delegator that
	// anchors its clock on it would have started counting a 300 s wall while
	// the seat still had 250 s of loading to do. Published here it means "the
	// wall has STARTED", which is the fact the delegator's clock needs. An
	// admission defer therefore publishes no wall at all — correct: no wall
	// ever ran. (Safe to move: `wall_sec` ships for the first time in this
	// same release, so no deployed node ever published the earlier meaning.)
	core.ReportWall(ctx, timeoutSec)
	// The wall's end: the instant it began plus timeout_sec. The re-pack is held
	// to it (plus the liveness slack) by a token budget and a deadline check before
	// each attempt; nothing else on this path is (register C-80).
	wallEnd := time.Now().Add(wall)
	// Liveness walls (0.131.0, ADR 0055): the wall above is the EXPECTATION.
	// The run is ended by a STALL (no progress inside the seat's dynamic
	// allowance) or by the safety CEILING — never by the expectation expiring
	// while the seat is still producing. The estimate is computed here, not
	// after admission's readbacks below, because the ceiling needs it.
	est := wallEstimateFor(p.cfg, contract, seat, rates.Get(seat), coldLoad.Seconds(), timeoutSec)
	ceilingSec := CeilingFor(timeoutSec, est)
	wire.CeilingSec = ceilingSec
	livePolicy := LivenessPolicyFor(p.cfg, rates.Get(seat), admissionBudget(p.cfg.AgentAdmissionWaitSec))
	ClampColdLoadToRun(&livePolicy, ceilingSec)
	cctx, live := agent.NewMonitor(ctx, livePolicy, time.Duration(ceilingSec)*time.Second)
	defer live.Stop()
	// The cold-load hold (0.140.0): the admission warm-up above loads a seat
	// that is absent when the run STARTS, but the seat can also be evicted
	// between two steps (another model's swap; the 5-minute idle unload during
	// a long tool call). Its next request then waits in llama-swap for the
	// reload, and a prefill clock sized from the prefill rate alone filed that
	// normal load as a stall. While /running reads the seat loading, the
	// monitor suspends the stall clock under a bounded cold-load ceiling, and
	// tells the observer so status readers and the delegator see the phase.
	obs := newProgressObserver(ctx, act, ceilingSec)
	// The hold re-publishes its rolling allowance on every reading that shows
	// the engine working (0.143.0); the log line is for phase CHANGES only.
	var holdMu sync.Mutex
	var lastHold agent.Phase
	onHold := func(ph agent.Phase, allow time.Duration) {
		holdMu.Lock()
		changed := ph != lastHold
		lastHold = ph
		holdMu.Unlock()
		if changed {
			log.Printf("agent task: liveness for %s: %s (allowed %.0fs)", seat, ph, allow.Seconds())
		}
		obs.OnAllowance(string(ph), allow)
	}
	probe := seatLoadProbe(p.cfg.Endpoint, seat)
	// The busy hold (0.143.0, ADR 0061): before a silent request is called
	// stalled, the monitor reads the seat's ENGINE; a request waiting its turn
	// on an engine that keeps working for others is held, never killed.
	if eng := engineActivityProbe(p.cfg.Endpoint, seat, probe); eng != nil {
		live.WithEngineProbe(eng)
		if probe == nil {
			live.WithSeatProbe(nil, onHold) // the hold's status events still reach the observer
		}
	}
	busyWatch = live
	// The load (ADR 0066, register C-66): how many runs this box has on the seat,
	// sampled when a prefill or a re-pack begins and again at its first delta, so
	// the allowance is sized for a shared seat and a run that saw one is not solo.
	if reg, rerr := gpuactivity.Open(p.cfg.GPULockPath, p.cfg.StateDir); rerr == nil {
		if fn := seatLoadOf(reg, seat, act.ID()); fn != nil {
			live.WithLoad(fn)
		}
	} else {
		// Not silent: without the registry the load rests on the engine's own gauges
		// alone, and a run neither could vouch for is never taken for solo.
		log.Printf("agent task: run registry not readable for %s (%v): the load sample rests on the seat engine's gauges", seat, rerr)
	}
	if probe != nil {
		live.WithSeatProbe(probe, onHold)
		if coldLoaded {
			// The warm-up just loaded the seat. Its FIRST completion is still
			// cold cost (measured 2026-09-23: the 3-card seat read `ready`
			// after a 177 s load, then sent nothing for 60 s on a ~12k-token
			// prompt). Until the first byte that wait gets the SHORT post-ready
			// bound, max(120 s, 2 x the prefill allowance), not the cold-load
			// ceiling, so a seat that wedges right after loading is seen fast.
			live.MarkSeatLoaded()
		}
	}
	log.Printf("agent task: liveness for %s: ceiling %d s (wall %d s, estimate %d s), floor %s, prefill %.0f tok/s, decode %.1f tok/s, cold-load ceiling %s (%s)",
		seat, ceilingSec, timeoutSec, est.TotalSec, livePolicy.Floor, livePolicy.PrefillTokS, livePolicy.TokS, livePolicy.ColdLoad, livePolicy.ColdLoadBasis)
	// One busy-seat budget for the WHOLE contract (seatwait): every chat step
	// and the re-pack draw on it, so a 10-step loop cannot spend ten budgets,
	// and the wait it consumed is reported on the wire (contention_wait_sec).
	contention = seatwait.NewBudget(p.cfg.SeatContentionWaitSec)
	// Every client of this budget — the loop's chat calls and the structured
	// re-pack — stops sleeping on a llama-swap 5xx while the seat is not serving
	// (ADR 0066): the failure is the seat's, and the typed outcome is the recovery's.
	contention.WithSeatGate(func(int) bool {
		down, _ := live.SeatCheck(cctx)
		return down
	})
	cctx = seatwait.WithBudget(cctx, contention)

	// Depth (roast delta 2): buildAgentRun already derived
	// contract.Depth = max(1, wireDepth). Nothing here consumes it YET because
	// agent.BuildConfig has no depth field and v1's Build registers no delegate
	// tool for ANY caller — the hop limit holds structurally (the tool does not
	// exist), so depth denies nothing node-side in v1. When the delegate tool
	// lands (plan Task 6, v2 for the in-loop surface), its depth==0-only
	// registration must key off contract.Depth here.
	//
	// The Build mirrors mcpserver.handleAgentRun's read-only front door: NO
	// write/run/fetch/github capability, recordless offload on the PLANNER
	// seat when it is not the workhorse (0.115.18, D-88: the workhorse shares
	// the seat's llama-swap and loading it evicts the planner). Unattended=true
	// is honest — a fleet job has no human to answer a broker ask.
	if m, onSeat := InLoopOffloadModel(seat, p.cfg.Model); onSeat {
		// Ledger evidence for D-88: which model the in-loop tools ride, and why.
		log.Printf("agent task: in-loop offload_* tools run on the planner seat %q without thinking (the workhorse %q shares its llama-swap and loading it would evict the seat)", m, p.cfg.Model)
	}
	// The WRITE door (register D-06). Default OFF: a contract that names no
	// write_root builds exactly the read-only loop it always did, and a node
	// that has not set agent_allow_write refuses one that does. The refusal is
	// a `write`-class defer rather than a job error because the contract is
	// sound and the fleet is healthy — another node may have opted in, and
	// re-placing it there is the delegator's right reflex.
	var door *writeDoor
	if contract.WriteRoot != "" {
		if !p.cfg.AgentAllowWrite {
			return deferWire(core.DeferClassWrite, fmt.Sprintf(
				"this node does not open the write door: agent_allow_write is false in the config it loaded, and the contract asks to write under %q", contract.WriteRoot))
		}
		d, derr := openWriteDoor(contextDir, contract)
		if derr != nil {
			// The read root being gone is the box's fault, not the door's (register C-79):
			// the run waited for its seat (the cordon, the pre-flight, a cold load that can
			// take minutes) between materializing its context dir and opening the door, and
			// a sweep, a cleaner or an operator can take the dir in that window. Filed as a
			// `write` defer it would tell the operator to opt a node in, and the delegator
			// would not re-place it.
			if gone := agent.CheckWorkspaceRoot(contextDir); gone != nil {
				return deferWire(core.DeferClassInfrastructure, rootGoneReason(gone))
			}
			// A write_root that cannot be resolved or created here is a
			// node-side condition, not a claim about the contract's work.
			return deferWire(core.DeferClassWrite, derr.Error())
		}
		door = d
	}
	// The BROWSE door (ADR 0060). Default OFF, like the write door: a node that has
	// not opted in (agent_allow_browse) or has no configured lane refuses a contract
	// that asks for it, as a `config`-class defer — this node's config is the fact
	// that decides, and a delegation door only admits browse on route "local".
	var browseFn agent.BrowseFunc
	browseAudit := ""
	if contract.AllowBrowse {
		if !p.cfg.AgentAllowBrowse || !p.cfg.BrowseConfigured() {
			return deferWire(core.DeferClassConfig,
				"this node does not open the browse door: agent_allow_browse is false or the browse lane is not configured in the config it loaded")
		}
		browseFn = NewLoopBrowse(p.cfg, "agent_delegate")
	}
	// The broker audit trail (register SF-02): with audit_all_doors off (the
	// default) only a browse run attaches one, exactly as before; warn attaches an
	// advisory trail to every delegated and fleet contract, enforce an enforcing one.
	audit := agent.DoorAudit(p.cfg.AuditAllDoorsMode(), contract.AllowBrowse, p.cfg.BaseDir())
	if audit.Refuse != "" {
		return deferWire(core.DeferClassConfig, audit.Refuse)
	}
	if audit.Note != "" {
		log.Printf("agent task: %s", audit.Note)
	}
	browseAudit = audit.Path
	writeLimit := (*agent.WriteLimit)(nil)
	allowWrite, writeWorktree := false, ""
	if door != nil {
		writeLimit, allowWrite, writeWorktree = door.limit, true, door.root
	}
	built, berr := agent.Build(agent.BuildConfig{
		PlannerBase: p.cfg.Endpoint,
		Model:       seat,
		Timeout:     wall,
		MaxSteps:    contract.MaxSteps,
		MaxTokens:   p.cfg.AgentMaxTokens, // the executing node's budget (its seat's reasoning cost is its own fact)
		ReadRoot:    contextDir,
		Offload:     NewRecordlessOffloadForPlanner(p.cfg, seat, wall), // on the seat itself when the seat is not the workhorse (D-88: the workhorse would evict it)
		NPU:         NewLoopNPU(p.cfg),
		Accel:       NewLoopAccel(p.cfg), // every lane the box lists (ADR 0037): a remote contract sees the tools a local run does
		Unattended:  true,
		EnvRules:    p.cfg.AgentEnvRules,
		Thinking:    thinkingFor(p.cfg, contract), // contract > this box's agent_thinking > auto
		// A vLLM seat's tool parser holds a trailing non-string argument (and
		// a call to an unoffered name) until it closes and streams NOTHING
		// meanwhile: 62.8 s of silence for one 1,460-token call on the 3-card
		// seat, filed by the 60 s liveness floor as a prefill/decoding stall
		// (2026-09-23). return_token_ids makes the engine send its generated
		// ids every step, held or not, and the stall watch counts them.
		StreamTokenIDs: p.isVLLMSeat(ctx, seat),
		// The executing node's own decoding policy (D-95b): a sampling setting
		// is a fact about THIS seat, measured here, so it is never carried on
		// the contract.
		Sampling:      p.cfg.AgentSampling,
		SamplingFinal: p.cfg.AgentSamplingFinal,
		// The contract's own replay list, behind this box's seeded context
		// reads when agent_seed_context_reads is on (core.SeedContextReads:
		// the node knows the doc file names it just wrote; the delegator
		// would be guessing). Validated at contract decode; the loop answers
		// "does this tool exist on this seat" as an observation.
		SetupActions: setupActionsFor(p.cfg, contract),
		// The write door grants create+overwrite inside write_root and NOTHING
		// else: no delete (the `edit` profile does not even advertise
		// delete_file), no shell, no `run`, no fetch, no github. Overwrite is
		// ON because a seat that cannot change an existing file cannot do an
		// implementation leg at all, and it is safe because the tree it
		// overwrites is this node's own throwaway copy of the context docs.
		AllowWrite:     allowWrite,
		AllowOverwrite: allowWrite,
		Worktree:       writeWorktree,
		WriteLimit:     writeLimit,
		// Browse (ADR 0060): granted only with the lane, the audit trail and the
		// contract's host list — Build refuses anything less and says why.
		AllowBrowse:     contract.AllowBrowse,
		BrowseHosts:     contract.BrowseHosts,
		Browse:          browseFn,
		BrowseTimeout:   LoopBrowseTimeout(p.cfg),
		AuditPath:       browseAudit,
		AuditAdvisory:   audit.Advisory,
		ReadFloor:       p.cfg.AgentReadFloor,
		AuditChain:      p.cfg.AuditChain,
		EvidenceReducer: p.cfg.AgentEvidenceReducer,

		// SF-02: a denial the enforcing trail causes names audit_all_doors.
		AuditEnforcedByKey: audit.Enforced,
	})
	if berr != nil {
		if errors.Is(berr, core.ErrAgentEnvRules) {
			// The table is this box's config; nothing about the contract or the
			// seat can fix it — say so by class.
			return deferWire(core.DeferClassConfig, "building agent: "+berr.Error())
		}
		return deferWire(core.DeferClassInfrastructure, "building agent: "+berr.Error())
	}
	if contract.AllowBrowse && !built.BrowseGranted {
		// Build refused the grant (no audit path resolvable, no lane, no hosts): the
		// contract asked for a browser, so running it without one would hand back a
		// green result for work that never touched the page.
		return deferWire(core.DeferClassConfig, "browse was asked for but not granted: "+strings.Join(built.Notes, "; "))
	}
	defer built.EndAudit() // close this run's chain on the trail (SF-08, audit_chain)

	// Window budgeting parity with handleAgentRun: the SERVED window (probed and
	// resolved above, on the admission budget; conservative fallback when
	// unanswerable, and ctx_window_note says which) and the measured-ON ladder
	// rungs with the real-tokenizer seam (fail-open to the legacy estimate).
	built.Loop.WithContextTokens(effCtx).WithSkeletonPrune(true).WithGCFCompact(true).
		WithTokenizer(tokclient.New(p.cfg.Endpoint, seat, 0))
	if !probeOK {
		// The probe could not answer (the seat was loading and the load spent the admission budget), so
		// this run began on a remembered, serving-config or configured window. After its first answered
		// call the seat is loaded: read the window it really serves, once (ADR 0106).
		built.Loop.WithWindowRefresh(servedwindow.RefreshHook(p.cfg, seat, effCtx, known.Source, func(line string) {
			wire.CtxWindowNote = joinAdmissionNotes(wire.CtxWindowNote, line)
		}))
	}

	// Task profile: the caller's explicit choice > this box's configured
	// agent_profile > "general" — the same resolver handleAgentRun uses, so the
	// two agent doors can no longer disagree about the same seat.
	//
	// This used to hard-default to "research" (§S2: a delegated contract is a
	// read-over-docs research shape unless it says otherwise), which bypassed
	// the per-tier key that exists precisely to decide this. AgentProfile is
	// documented as "a property of the SEAT's capability, not of the task: a 27B
	// planner handles the full tool set, a 4B does not" — and a spread's subtask
	// 0 ALWAYS lands on the local seat, so on a big-planner box every fan-out
	// was silently forced into the narrowed shape. Measured on the 27B seat
	// (2026-08-19 D3 bake): general 100%, research 94% and 5x slower on one
	// shape. Meanwhile the small tiers (ampere-6/8, blackwell-8) seed
	// "research" in config_seed and keep it, which is where that decision
	// belongs — in per-tier data, not in a constant here.
	//
	// Profiles can only NARROW the read-only tool set; an unknown name defers
	// loudly with the valid names rather than silently falling back to bare
	// `general` — the one configuration measured to fail on small planners.
	profileName := p.cfg.AgentTaskProfile(strings.TrimSpace(contract.Profile))
	if door != nil && strings.TrimSpace(contract.Profile) == "" {
		// A write contract that named no profile must not inherit this box's
		// `agent_profile`: on a small-seat node that is "research", whose tool
		// subset does not list edit_file or write_file — so the door would be
		// open, the tools registered, and the model unable to see them. "edit"
		// is the write door's shape (locate, read, change) and it is the one
		// profile that advertises exactly the six tools the door grants.
		profileName = "edit"
	}
	prof, perr := agent.LookupProfile(profileName)
	if perr != nil {
		// A profile this build does not have can never run here, however healthy
		// the box is — the contract, not the model, is what needs fixing.
		return deferWire(core.DeferClassConfig, perr.Error())
	}
	built.Loop.WithProfile(prof)
	if groundedContract(contract) {
		// The document is attached, so the few-shot tool cycle teaches nothing the
		// run needs and, on small seats, its user turn competes with the goal (the
		// phantom off-document digests of 2026-08-31…09-03, both fleet nodes
		// quarantined). Profile tools and system prompt stay; only the exemplar
		// messages go.
		built.Loop.WithoutExemplars()
		meta.ExemplarsDropped = true
	}
	// Record the RESOLVED profile, not contract.Profile: an empty contract field defaults to
	// "research" just above, and logging the empty string would misattribute every defaulted
	// run. Set here, before Loop.Run, so the defer branches below carry it too -- a run that
	// times out is exactly when knowing its profile matters most.
	meta.AgentProfile = profileName

	// Wall sizing (0.115.21, register D-03): estimate what this contract needs
	// on THIS seat from the seat's remembered rate and cold load, publish it
	// beside the run (wall_estimate_sec / min_turn_sec / wall_note) and log
	// when the contract's wall is under it. Never changes the wall: sizing is
	// data for the caller and the operator, not a silent override.
	// (est was computed where the liveness ceiling was sized, above.)
	wire.WallEstimateSec, wire.MinTurnSec, wire.WallNote = est.TotalSec, est.MinTurnSec, est.Note
	if wire.WallSec > 0 {
		wire.WallNote = "auto wall (timeout_auto): " + wire.WallNote
	}
	if est.Below {
		log.Printf("agent task: wall sizing (%s): %s", seat, est.Note)
	}

	// The final budget FITS the wall (0.122.1, register D-95). Sizing the wall
	// from the seat's rate told the caller the contract would not fit; it did
	// nothing about the run in flight, which still opened its final answer at
	// the configured 4× budget and, on a 15 tok/s seat with an output_schema,
	// owed ≈ 1,420 s of a 900 s wall (METHODOLOGY.md and SELF-CONTROL.md,
	// 2026-09-14). Now the same arithmetic runs backwards: the largest final
	// budget the REMAINING wall can decode, split with the re-pack when a
	// schema is set, capped by the configured rule and floored at 1,024.
	// Published here for the run as a whole; the loop recomputes it at the
	// forced final step, where the tool steps are spent and the live clock is
	// the honest input.
	// The re-pack half of the pair is unused here now: the list-cap gate below
	// sizes from the fitted final alone, with no re-pack term (register
	// S-06/W-07) — only finalBudgetsFor's FINAL half still has a reader in
	// this function.
	finalBudget, _ := finalBudgetsFor(p.cfg, contract)
	hasSchema := len(contract.OutputSchema) > 0
	// The schema the ANSWER is held to (register C-74): the contract's own, with
	// every field its acceptance checks read declared required. A direct JSON
	// answer that leaves such a field out then fails validation and goes to the
	// re-pack instead of being delivered and failing acceptance at the delegator
	// after a whole run, and a vLLM seat's structured_outputs may no longer leave
	// the field out of its own answer. Presence only: a direct object that carries
	// the field empty is delivered as it is.
	outSchema := core.RequireAcceptanceFields(contract.OutputSchema, contract.Acceptance)
	// The fit itself: InstallFinalFit (finalfit.go) installs it on the loop and
	// returns the run-start figure published below. It is the one copy of that
	// arithmetic: the local agent_run door installs the fit through it too
	// (register D-134), so the two doors cannot size one run differently.
	startFit := InstallFinalFit(built.Loop, est, finalBudget, timeoutSec, hasSchema)
	wire.FinalBudgetFit, wire.BudgetNote = startFit.Budget, startFit.Note
	if startFit.Note != "" {
		log.Printf("agent task: final-budget fit (%s): %s", seat, startFit.Note)
	}
	// A cut final on a schema contract is re-issued ONCE with the schema's own
	// list caps (D-95), gated on the wall still holding one turn at this seat's
	// rate. No schema, no instruction, no re-issue — and no rate means a 0
	// floor, which fails open exactly like every other sizing decision here.
	//
	// The gate sizes from the FITTED final (startFit.Budget, D-95 above), not
	// the CONFIGURED one, and carries no re-pack term (register S-06/W-07,
	// 2026-09-17 diagnosis): the re-issue is ONE turn at whatever budget the
	// wall fit already narrowed the final answer to, and nothing about it gets
	// re-packed on top. Gating on MinTurnFor(0, finalBudget, repackBudget,
	// tokS) — the full CONFIGURED final (up to 8,192) plus a full re-pack term
	// — asked for roughly double what the re-issue actually costs; below ~9
	// tok/s that exceeded the 900 s wall cap and the gate could never fire at
	// all. It was the #1 measured defer fleet-wide (48 rows "re-pack skipped:
	// the final answer was cut at the completion budget").
	if hasSchema {
		built.Loop.WithCutFinalReissue(
			listCapInstruction(contract.OutputSchema),
			time.Duration(seatrate.MinTurnFor(0, startFit.Budget, 0, est.TokS))*time.Second,
		)
		if hint := directSchemaInstruction(outSchema); hint != "" {
			built.Loop.WithSystemSuffix(hint)
		}
	}

	built.Loop.WithObserver(obs).WithLiveness(live)
	// KV-slot retention (ADR 0100): only where the RUNNING seat's own command names a slot directory and runs one slot
	// (llama-swap /running), and the config does not switch it off. The seat is warm here (the warm-up above), so the
	// run-start restore needs no extra warm.
	if kvStore := p.newKVSlotStore(cctx, seat); kvStore != nil {
		built.Loop.WithKVSlots(kvStore, agent.DefaultKVSlotPolicy())
	}
	act.Phase("running")
	res, rerr := built.Loop.Run(cctx, contract.Goal)
	// The run's last liveness reading rides the wire on every branch below —
	// a `stalled:` or `ceiling` reason reads against these.
	if _, tokS, last, allow := live.Snapshot(); allow > 0 {
		wire.StallAllowanceSec, wire.LastProgressMs = int(allow.Seconds()), last.UnixMilli()
		wire.ObservedTokS = tokS
	}
	wire.Steps = res.Steps
	wire.StopReason = res.StopReason
	// A seat that went down under the run and came back (ADR 0066): how many
	// calls were re-issued, and the wall spent waiting for the seat. On every
	// branch below — the wait is the number a delegator credits back when it
	// re-places a run whose seat did not recover.
	wire.SeatRecoveries = res.SeatRecoveries
	wire.SeatDownWaitSec = live.SeatDownTotal().Seconds()
	logSeatDown(seat, res.SeatRecoveries, live)
	// Seat usage — set HERE, before every defer branch, for the same reason as
	// the trace below: a budget- or timeout-ended run is exactly the one that
	// generated for minutes and used to be ledgered as 0 (0.115.5).
	wire.TokensOut = res.TokensOut
	wire.SeatTokensIn = res.TokensIn
	// Step trace + rule telemetry (ADR 0036) — set HERE, before the defer
	// branches, for the same reason as the prefill accounting below: the
	// budget/timeout runs are the ones the rigger most needs to see.
	wire.Trace = TraceFromEffects(res.Effects)
	wire.RulesFired = len(res.RuleHits)
	wire.SetupRan = agent.SetupRan(res.Effects)
	// Per-completion records, the starvation note and the truncation flag
	// (0.115.8) — same rule: set before every branch, so a deferred run's
	// arithmetic reaches the corpus.
	wire.Calls = CallsFromLoop(res.Calls)
	// The pager gate and the compaction pass count ride the wire too, set HERE for the same
	// reason: before every defer branch AND before the write door below, which can return a
	// write-class deferral. A run the loop returned from has a pager report whatever ended
	// it (a budget-stopped run is the one that compacted most), so the object is set whether
	// or not anything was evicted: an object of real zeros is a measurement, an absent key
	// is "not recorded". Set later it would be lost on the door's early return.
	wire.Pager = agentPagerWire(res.Pager)
	// The loop's stop evidence and the seat's response shape ride the wire too, set HERE for the
	// same reason as the pager object above: before every defer branch AND before the write door
	// below, whose cap breach returns a write-class deferral. A copy made after the door is lost
	// on that early return.
	wire.StopNote = res.StopNote
	wire.OutputTruncated = res.OutputTruncated
	// The fit the loop actually ran at supersedes the run-start prediction, and
	// the re-issue it made — same rule as the trace above: set before the write
	// door and every defer branch, because a run that ended on the wall is the
	// one whose budget arithmetic most needs reading.
	if res.FinalBudgetFit > 0 {
		wire.FinalBudgetFit, wire.BudgetNote = res.FinalBudgetFit, res.BudgetNote
	}
	wire.FinalReissue = res.FinalReissue
	wire.ResponseShape = agent.ResponseShape(res.Calls)
	// T2-B: capture the run's prefill accounting HERE, immediately after the loop and
	// BEFORE the write door and the defer branches below. The door can return a
	// write-class deferral, and every defer branch still records a ledger row via
	// finish()/deferWire(); a budget-exhausted, timed-out or write-refused run is
	// precisely where prefill is most interesting -- it burned the most steps. Reading
	// it only on the success path would systematically exclude the expensive runs from
	// the measurement, biasing the very number this exists to produce.
	//
	// meta is captured by reference by the finish/deferWire closures defined above, so
	// mutating it now reaches every recording path.
	if pf := res.Prefill; pf.ObservedSteps > 0 {
		meta.PrefillSteps = pf.ObservedSteps
		meta.PrefillTokens = pf.PrefillTokens
		meta.CacheTokens = pf.CacheTokens
		meta.PrefillMS = pf.PrefillMS
		meta.PrefillSource = pf.Source
		// Mirror onto the WIRE result too: the node's ledger row already had
		// these, the delegator's corpus did not — a remote run's prefill
		// economics were computed then discarded from the delegation log's
		// point of view. `wire` is copied by finish/deferWire at call time, so
		// every recording path below (write-class and budget defers included — the
		// expensive runs) carries them.
		wire.PrefillSteps = pf.ObservedSteps
		wire.PrefillTokens = pf.PrefillTokens
		wire.CacheTokens = pf.CacheTokens
		wire.PrefillMS = pf.PrefillMS
		wire.PrefillSource = pf.Source
	}
	// The retention's report rides every branch the same way (ADR 0100): a restore that missed, a save that was skipped
	// and a tool-wait restore are all as interesting on the runs that deferred as on the ones that finished.
	if kv := res.KVSlot; kv != nil {
		meta.KVSlotRestore, meta.KVSlotRestoredTokens, meta.KVSlotRestoreMS = kv.Restore, kv.RestoredTokens, kv.RestoreMS
		meta.KVSlotAdmit, meta.KVSlotSaves, meta.KVSlotSavedBytes = kv.Admit, kv.Saves, kv.SavedBytes
		meta.KVSlotToolWaitSaves, meta.KVSlotToolWaitRestores, meta.KVSlotToolWaitHits = kv.ToolWaitSaves, kv.ToolWaitRestores, kv.ToolWaitHits
		wire.KVSlotRestore, wire.KVSlotRestoredTokens, wire.KVSlotRestoreMS = kv.Restore, kv.RestoredTokens, kv.RestoreMS
		wire.KVSlotAdmit, wire.KVSlotSaves, wire.KVSlotSavedBytes = kv.Admit, kv.Saves, kv.SavedBytes
		wire.KVSlotToolWaitSaves, wire.KVSlotToolWaitRestores, wire.KVSlotToolWaitHits = kv.ToolWaitSaves, kv.ToolWaitRestores, kv.ToolWaitHits
	}
	// The seat's measured numbers from THIS run feed the next estimate: the
	// effective decode rate over the ≥ 1,024-token completions and the cold
	// load the warm-up waited for. Recorded on every branch — a timed-out run
	// measured the seat just as well.
	if tokS, n := seatrate.Rate(rateCalls(res.Calls)); n > 0 {
		wire.SeatTokS = tokS
	}
	pf := res.Prefill
	// The largest time-to-first-delta sample of the run (0.131.1): engine-
	// neutral, and present on a DEFERRED run too — a stalled prefill on an
	// unmeasured seat is measured by the very run it cost.
	var bestSample agent.PrefillSample
	for _, s := range res.PrefillSamples {
		if s.Tokens > bestSample.Tokens {
			bestSample = s
		}
	}
	// A CONTENDED run's timings are not the seat's rates (0.143.0): time its
	// requests spent in the busy hold — queued behind siblings, preempted —
	// sits inside its first-delta and per-call walls, and folding those into
	// the store would lower the rates and inflate every later allowance,
	// ceiling and placement ETA. Only the cold load (measured apart) is kept.
	contended := busyWatch != nil && busyWatch.QueuedTotal() > 0
	// So is a run that waited out a seat going down (ADR 0066): the re-issued call
	// is the request that WAITS OUT llama-swap's load, so its time-to-first-delta
	// and its wall carry minutes of cold load the seat's own rates do not (a 12k
	// prompt behind a 200 s load reads as a ~49 tok/s prefill). The wait is booked
	// as seat_down_wait_sec, not queued_ms, so the busy hold's test above cannot
	// see it.
	var downWait time.Duration
	if busyWatch != nil {
		downWait = busyWatch.SeatDownTotal()
	}
	obsTokS, obsPrefill, obsBest := wire.SeatTokS, pf, bestSample
	if !timedTheSeatsOwnRates(contended, res.SeatRecoveries, downWait) {
		obsTokS, obsPrefill.PrefillTokens, obsBest.Tokens = 0, 0, 0 // the wire still reports what was measured
	}
	// A run that saw the seat SHARED (ADR 0066, register C-66) timed what a
	// shared seat gives one request, not the seat's own prefill rate: the store
	// folds a prefill sample in only for a run that was KNOWN to be solo (peakLoad
	// == 1). A run nothing could answer for (0: no run registry and no engine
	// gauges) is unknown, not solo — the store refuses it like a shared one,
	// because the published rate is only ever the seat's own.
	peakLoad := 0
	if busyWatch != nil {
		// The engine read behind the load sample is asynchronous: let a run that
		// ended right after its first delta hear its own witness before the store
		// does. A witness that never spoke leaves the load unknown, not solo.
		settled := busyWatch.SettleLoad(loadSettleWait)
		if peakLoad = busyWatch.PeakLoad(); !settled {
			peakLoad = 0
		}
	}
	if p.seatRatesPath != "" && (obsTokS > 0 || coldLoad > 0 || obsPrefill.PrefillTokens > 0 || obsBest.Tokens > 0) {
		// Load-observe-save under the store's lock (seatrate.Update): the
		// pre-loop read above was a snapshot for the estimate; another process
		// may have written since. The prefill rate (0.131.0) sizes the next
		// run's stall allowance while the seat prefills.
		if uerr := seatrate.Update(p.seatRatesPath, func(s *seatrate.Store) {
			s.Observe(seat, obsTokS, 0, time.Now())
			// The cold load goes through the observer that merges one load seen by
			// several runs into one entry, keyed on when it ENDED.
			s.ObserveColdLoad(seat, coldLoad.Seconds(), coldLoadEnd)
			s.ObservePrefillLoad(seat, obsPrefill.PrefillTokens, obsPrefill.PrefillMS, peakLoad, time.Now())
			s.ObservePrefillLoad(seat, obsBest.Tokens, obsBest.MS, peakLoad, time.Now())
		}); uerr != nil {
			log.Printf("agent task: seat-rates store not updated: %v", uerr)
		}
	}
	// The write set (D-06) — rendered HERE, before every defer branch, for the
	// same reason as the trace and the prefill accounting above: a run that hit
	// its step budget or its wall may still have made a real, reviewable change,
	// and a door that only published on the success path would throw that away
	// exactly when the caller most needs to see what the seat did.
	//
	// Except for a run whose workspace root is gone (register C-79): the write root lives
	// inside it, so there is no write set to render, and a snapshot of a tree that is not
	// there reads as every file deleted: a diff the caller would be invited to apply. The
	// run publishes no diff, and defers as infrastructure below when nothing else ended it.
	// The loop reports the loss when a tool found it (the first line), and nothing reports a
	// tree that went after the seat's last tool call, so a door that is about to render the
	// tree asks for itself (doorGone). A run with no door is not asked: the root is only
	// read for it, and its finished answer stands.
	rootGone := agent.RootGoneOf(rerr) // nil unless the loop ended on the tool's lost-root report
	var doorGone *agent.RootGoneError  // the tree the write door was about to render, found gone
	if door != nil && rootGone == nil {
		doorGone = agent.CheckWorkspaceRoot(contextDir)
	}
	if doorGone != nil {
		// No diff whatever ended the run. Only a run the loop ended cleanly takes the lost root as its
		// cause: when the loop ended on a cause of its own (a ceiling or a wall, a seat that went down, a
		// card taken by a lease), that cause stands and is filed below, with the note saying the write
		// set was withheld. Filed as root-gone it would hide a budget signal the delegator sizes from, and
		// a seat-down defer's own credit; and a tree found gone here was not what stopped the run.
		wire.WriteNote = "write set withheld: the run's workspace root could not be opened when the write door closed (" +
			doorGone.Root + ": " + doorGone.Cause() + ")"
		if rerr == nil {
			rootGone = doorGone
		}
	}
	if door != nil && rootGone == nil && doorGone == nil {
		diff, files, note, derr := closeWriteDoor(door)
		wire.Diff, wire.DiffFiles, wire.WriteNote = diff, files, note
		if derr != nil {
			// A cap breach is the door refusing, not the work failing: no diff
			// is published and the class says which fix applies (a smaller
			// change), not which box is broken.
			wire.WriteNote = derr.Error()
			return deferWire(core.DeferClassWrite, derr.Error())
		}
	}
	// The run's workspace root is gone (register C-79): its own file tools could not open it
	// and the loop ended the run on the report, instead of letting the seat answer from
	// nothing as it used to (the delegator then scored the answer as the model's failure),
	// or the write door found the tree lost where no tool was there to report it. The fault
	// is the box's: infrastructure. Judged before every other arm because the loop ended ON it,
	// so no verdict about the seat or the clock can outrank it, and before the error check
	// because a tree the door found gone after a clean finish comes with no error. A tree the
	// door found gone beside an error of the loop's own is not here: see doorGone above.
	if rootGone != nil {
		return deferWire(core.DeferClassInfrastructure, rootGoneReason(rootGone))
	}
	if rerr != nil {
		// A GPU-lease refusal FIRST (2026-09-22): a render or an exclusive hold
		// took the card mid-run, the run's next request waited for it and the
		// wait ran out. Whichever clock ended the wait — the request's own
		// budget, the stall watch, the ceiling — the cause is the held card, and
		// the honest class is `capacity`, which the delegator re-places. Filed as
		// a stall it would blame the seat; as a budget defer it would poison the
		// delegator's contract sizing.
		if modelaffinity.IsLeaseRefusal(rerr) {
			return deferWire(core.DeferClassCapacity, "gpu busy: "+rerr.Error())
		}
		// A seat that went down under the run and did not come back (ADR 0066):
		// the engine hung with work outstanding, or died and llama-swap no longer
		// serves the seat, and the run's recovery wait (one bounded wait and one
		// re-issue of the failed call) ran out or was spent. The reason opens
		// core.SeatDownReason — the delegator reads that prefix to give the
		// contract a second placement on ANOTHER node — and the class stays
		// infrastructure, like every stack failure. Judged before the stall arm: a
		// wedge carries the engine-flat stall it replaced.
		var seatDown *agent.SeatDownError
		if !errors.As(rerr, &seatDown) {
			seatDown = seatDownOf(live)
		}
		if seatDown != nil {
			return deferWire(core.DeferClassInfrastructure, seatDown.Error())
		}
		// Wall timeout is its own defer shape — the delegator sizes future
		// contracts off it, so it must be distinguishable from a planner error.
		if se := stallOf(live); se != nil {
			// The seat STOPPED producing for this run (0.131.0): no streamed
			// delta, tool call or phase change inside its allowance. The
			// contract was fine — this is the seat's health, so it is filed as
			// infrastructure, never as the budget signal the delegator sizes
			// from. The stall text carries the arithmetic a reader can check.
			return deferWire(core.DeferClassInfrastructure, se.Error())
		}
		// The CEILING (0.131.0) cancels with a typed cause, not a deadline —
		// it is checked by cause, before the clock. A bare DeadlineExceeded
		// here is the CALLER's deadline (ceilingReason says so).
		if ceilingOf(live) != nil || errors.Is(cctx.Err(), context.DeadlineExceeded) {
			if contention.CausedTimeout(wall) {
				// The wall was eaten by WAITING on peers, not by the model's own
				// work: filing it as a budget defer would poison the delegator's
				// contract sizing (the council's finding, 2026-09-02). An early
				// 429 that resolved does not qualify — CausedTimeout needs a sleep
				// in flight at expiry or waits covering half the wall.
				r, _ := contendedReason(seat, contention)
				return deferWire(core.DeferClassInfrastructure, r+"; the wall expired during the wait")
			}
			return deferWire(ceilingClass(live), ceilingReason(live, timeoutSec))
		}
		if errors.Is(cctx.Err(), context.Canceled) {
			// The PARENT went away mid-loop — the same shape the re-pack branch
			// below already carries its own arm for (register S-22/W-16, 2026-
			// 09-17 diagnosis: "a cancelled parent is filed as broken
			// hardware", 12 "agent loop: context canceled" rows). The failed
			// request looks exactly like a dial refusal — a *url.Error — so it
			// used to fall through to the generic "agent loop: "+rerr.Error()
			// branch below and defer as infrastructure: an operator told to fix
			// a box that never misbehaved. Budget is the honest class: a
			// ceiling outside the model's control stopped the run.
			//
			// The reason names NO cause (PR #366 review, correctness blocker):
			// on the FLEET NODE path the only thing that ever cancels this
			// context is fleetnode.Jobs.DrainAndStop (a node drain, never a
			// caller) — and its own mark ("interrupted") is written BEFORE the
			// cancel that releases this run, so finish() is write-once against
			// an already-terminal job and this defer's words are NEVER what the
			// delegator reads on that path (proven by
			// TestJobsDrainDiscardsALateAgentBudgetDefer,
			// internal/fleetnode/jobs_test.go). Only the LOCAL in-process path
			// (RunAgentContract, no Jobs store in front of it) can ever surface
			// this string to a human, and there a cancel genuinely IS the
			// caller's own context ending — but the wording must not assert a
			// cause the fleet-node path does not share, so it names both.
			return deferWire(core.DeferClassBudget, "agent loop: canceled (the parent context ended — the caller gave up, or this box is draining)")
		}
		// A busy seat that outlived the contention budget is its OWN reason:
		// "seat contended:" is the ledger/audit grep key, and the operator's fix
		// is capacity (llama-swap concurrencyLimit / --parallel), not a box.
		if errors.Is(rerr, agent.ErrUnparsedToolCall) {
			// The seat, not the box or the contract: fix its --tool-call-parser
			// (and --reasoning-parser) to match the model's chat template.
			return deferWire(core.DeferClassConfig, "seat tool-call parser mismatch — "+rerr.Error())
		}
		var se *agent.StatusError
		if errors.As(rerr, &se) && seatwait.Retryable(se.Code, se.Body) {
			// The client's own loop already recorded this status on the budget
			// (NextFor on its last, refused attempt); nothing to add here.
			r, _ := contendedReason(seat, contention)
			return deferWire(core.DeferClassInfrastructure, r+" — "+rerr.Error())
		}
		return deferWire(core.DeferClassInfrastructure, "agent loop: "+rerr.Error())
	}

	// A1 config pinning — stamped HERE, after the loop completed its chat
	// traffic and before any terminal branch, so success, budget-stop and
	// every re-pack abstention below all carry the pins (deferWire copies
	// `wire` at call time). Pre-loop defers (roster, profile, build) stay
	// unpinned on purpose: their seat never served, and probing /props on a
	// non-resident seat would COLD-START a model as a telemetry side effect —
	// which is why the probe also runs on its own short context rather than
	// cctx (a wall that expired mid-run must not also cost the pin, but the
	// probe must never wait out a cold load either; ProbeSeatPin's client
	// gives up in 3s and the pin honestly stays absent).
	wire.HarnessVersion = buildinfo.Version
	wire.HarnessBuildSHA256 = buildinfo.BuildSHA256()
	if pin, ok := agent.ProbeSeatPin(context.Background(), p.cfg.Endpoint, seat); ok {
		wire.SeatConfigSHA256 = pin.SHA256
		wire.SeatConfigBasis = pin.Basis
	} else {
		// LOUD-once (the delegate corpus-loss posture): this run SERVED — real
		// tokens were spent and its row is exactly what a paired experiment
		// scores — so a silent pin failure would only surface at analysis
		// time, as a pile of unpinned served rows, when the operator can no
		// longer restart the run or fix the endpoint. Results unaffected.
		warnSeatPin.Do(func() {
			log.Printf("agent task: seat-pin probe of %s/%s failed after a served run; seat_config_* will be ABSENT on such rows until it recovers (results unaffected, but the rows cannot enter a paired experiment)", p.cfg.Endpoint, seat)
		})
	}

	if res.StopReason == agent.StopToolCallCut {
		// The seat's tool-call ARGUMENT was cut by the completion budget twice
		// (register D-114). The loop's note already names both budgets and the
		// partial argument, and the class is BUDGET — until 0.124.0 llama.cpp's
		// 500 reached the generic "agent loop:" branch below and the run was
		// filed as `infrastructure`, which blames the box for a ~3 KB write
		// asked for in one call at a 1,024-token step budget. Nothing to
		// re-pack: Output is empty on this path.
		reason := res.StopNote
		if reason == "" {
			reason = "tool-call argument cut at the completion budget twice"
		}
		return deferWire(core.DeferClassBudget, reason)
	}
	if res.StopReason == "budget" {
		// The loop burned MaxSteps without a final answer. Output is empty on
		// this path, so there is nothing to re-pack — defer, don't dress an
		// unfinished run as a result.
		reason := fmt.Sprintf("step budget exhausted (%d steps)", res.Steps)
		if res.StopNote != "" {
			// 0.115.19: the forced final step's evidence (the seat answered a
			// tool-less "answer now" turn with a tool call) reaches the reason as
			// well as stop_note; the prefix stays the grep key (rig, ledger).
			reason += ": " + res.StopNote
		}
		return deferWire(core.DeferClassBudget, reason)
	}
	if strings.TrimSpace(res.Output) == "" {
		// An EMPTY final answer is never a result (0.115.8, register D-42).
		// Until now this fell through to the re-pack, which turned "" into a
		// schema-valid all-empty object that then failed acceptance on the
		// delegator, which then retried the contract on a seat with the wall's
		// leftovers — three expensive steps that dressed silence as an answer
		// (2026-09-10: every empty structure in the corpus took this path).
		// The loop names the shape: reasoning_starved is a budget ceiling (the
		// completion budget went to the think block twice, thinking on and
		// off), empty is an abstention (the seat had room and said nothing).
		// Neither re-packs; both carry the loop's arithmetic in stop_note.
		class := core.DeferClassAbstention
		if res.StopReason == agent.StopReasoningStarved {
			class = core.DeferClassBudget
		}
		note := res.StopNote
		if note == "" {
			note = "stop_reason " + res.StopReason
		}
		return deferWire(class, fmt.Sprintf("empty final answer after %d steps and %d completion tokens: %s", res.Steps, res.TokensOut, note))
	}
	wire.Output = res.Output

	// No schema, no re-pack. A schemaless contract is legal on the LOCAL
	// placement path (RunAgentContract's doc; delegate/gate.go makes the schema
	// a REMOTE-eligibility condition only; the MCP tool requires only `goal`) —
	// and that is the default idle-local, quality-first path. Calling
	// repackStructured anyway handed json.Unmarshal a nil schema, which errors,
	// which deferred the run with "output failed schema: ... unexpected end of
	// JSON input" and THREW AWAY a finished answer. Skipping leaves
	// wire.Structured empty and wire.Deferred false, which is the honest shape:
	// nothing structured was asked for, so nothing structured is missing.
	if len(contract.OutputSchema) == 0 {
		return finish(wire)
	}

	// The answer may ALREADY be the requested object (0.115.12, D-84): the goal
	// asks for the shape, thinking-off finals on the vLLM seats answer in it,
	// and re-packing 19 KB of JSON into the same JSON costs another ~6,000
	// tokens — the 0.115.10 acceptance run's 27B row spent its last 200 s of
	// wall there. Validate the loop's own text first; only prose re-packs.
	if direct, coerced, ok := directStructuredNoted(res.Output, outSchema); ok {
		wire.Structured = direct
		wire.RepackNote = coerced // no attempt to carry it: the answer was the object, re-typed
		return finish(wire)
	}
	// D-91 (0.115.23): a final answer cut at the completion budget is a
	// PARTIAL — a JSON prefix or a truncated narrative — and every re-pack of
	// it is a full re-generation that cannot produce the whole object. The
	// 2026-09-10 <node-c> run spent ~690 s (two grammar attempts + the chat
	// lane over a 12,100-char cut answer) to the 900 s wall and deferred
	// "wall timeout" on a loop that had finished in four minutes. Name the
	// shape at once instead; the partial rides in output for the caller.
	// D-95 (0.122.1) narrowed this branch: the loop now re-issues a cut,
	// JSON-shaped final ONCE with the schema's own list caps before it gets
	// here, so reaching this point with a schema contract means either the
	// re-issue was not possible (no wall left, or the partial was prose) or the
	// capped answer was cut as well. The abstention is the same; the note names
	// which of the two it was.
	if res.OutputTruncated {
		wire.RepackNote = truncatedRepackNote(res.FinalReissue, res.Calls)
		return deferWire(core.DeferClassAbstention, "output failed schema: "+wire.RepackNote)
	}
	repackStart := time.Now()
	act.Phase("repack")
	// Liveness (0.131.0): the re-pack is its own phase. Its allowance is the flat
	// re-pack bound raised to what the expected answer needs at this seat's rate
	// (agent.StallPolicy.Allowance): a flat 120 s stalled 119 of 119 killed
	// re-packs whatever the answer size, on seats that were producing. The
	// re-pack STREAMS, so every delta is progress and the allowance bounds
	// silence; its requests run without a transport bound of their own, so the
	// busy hold governs them.
	live.Phase(agent.PhaseRepack, expectedRepackTokens(res.Output))
	// The job record carries the phase and the allowance the re-pack runs under,
	// like every loop phase does (Loop.tellAllowance). A remote delegator keeps
	// polling a job only while its last report is inside the published allowance
	// plus grace; without this the record still read the loop's last decode
	// allowance, and a re-pack sized to minutes was abandoned by the delegator
	// about two minutes in while the node went on running it.
	_, _, _, repackAllow := live.Snapshot()
	obs.OnAllowance(string(agent.PhaseRepack), repackAllow)
	// Every streamed delta of the re-pack feeds the watch AND the job record, the
	// way the loop's own steps do (Loop.progressFunc): the delegator polling the
	// node sees the re-pack producing, not a record frozen at the loop's last step.
	// Across multiple re-pack attempts (grammar 1/2 + chat fallback), each attempt
	// streams from n=1, so onRepackAttempt resets live.Phase(PhaseRepack) (folding
	// the prior attempt's callTok and re-arming the seat probe) and advances the
	// observer's base token offset.
	repackBaseTok := res.TokensOut
	repackLastTok := 0
	repackAttemptCount := 0
	onRepackAttempt := func() {
		repackAttemptCount++
		if repackAttemptCount == 1 {
			return
		}
		repackBaseTok += repackLastTok
		repackLastTok = 0
		live.Phase(agent.PhaseRepack, expectedRepackTokens(res.Output))
		_, _, _, allow := live.Snapshot()
		obs.OnAllowance(string(agent.PhaseRepack), allow)
	}
	repackProgress := func(n int) {
		if n > repackLastTok {
			repackLastTok = n
		}
		live.Progress(n)
		obs.OnProgress(repackBaseTok + n)
	}
	var trace repackTrace
	// The decode rate the re-pack is sized against: the store's, else this run's
	// own (the loop has just measured it), else the box's agent_seat_tok_s.
	repackTokS, repackBasis := repackRate(rates.Get(seat), wire.ObservedTokS, wire.SeatTokS, p.cfg.AgentSeatTokS)
	// The re-pack is owed the time its own answer needs at that rate, whatever the
	// loop left of the wall (register F44/C13): the wall is an expectation, the loop
	// ran on its stall and ceiling rules, and the final-budget fit above reserved a
	// share of the wall for this phase that a loop running past it forfeited.
	// Anchored here, once, so the later attempts of the call share one bound.
	var owedEnd time.Time
	owedCap := ""
	// Owed what the re-pack has to WRITE (repackLeast), not what the answer weighs: the same
	// figure the skip test compares the time with, so the two cannot disagree.
	var outSchemaMap map[string]any
	_ = json.Unmarshal(outSchema, &outSchemaMap) // it parsed at intake; nil falls back to the answer's size
	owedTokens, _ := repackLeast(outSchemaMap, res.Output)
	if owed := repackOwedTokens(owedTokens, repackTokS); owed > 0 {
		owedEnd = repackStart.Add(owed)
		// Not owed past the call's deadline: the delegator's whole call ends at
		// agent_call_deadline_sec (ADR 0065; this node's own setting stands in for the
		// delegator's, the default being the same 1,500 s), counted here from the
		// wall's start, which is later than the call's. A re-pack that could only end
		// after it is a finished answer nobody collects, and skipping it leaves the
		// delegator's rescue the time it needs, which for a big answer on a slow seat
		// was the better outcome before the owed time. CHOSEN approximation, not measured.
		if horizon := p.cfg.CallDeadline(); horizon > 0 {
			if end := wallEnd.Add(-wall).Add(horizon); end.Before(owedEnd) {
				owedEnd, owedCap = end, "the call's deadline"
			}
		}
		if owedEnd.After(wallEnd.Add(livePolicy.Slack)) {
			log.Printf("agent task: re-pack for %s is owed %.0f s at %.1f tok/s (%s) and the wall + grace has %.0f s left: it runs on its own time, up to %s",
				seat, owed.Seconds(), repackTokS, repackBasis, max(time.Until(wallEnd.Add(livePolicy.Slack)), 0).Seconds(), max(time.Until(owedEnd), 0).Round(time.Second))
		}
	}
	structured, tokensOut, transport, attempts, serr := p.repackStructuredWith(agent.ContextWithProgress(cctx, repackProgress), seat, outSchema, res.Output, repackAttemptFloor(wall), 0,
		repackOpts{WallEnd: wallEnd, OwedEnd: owedEnd, OwedCap: owedCap, Grace: livePolicy.Slack, TokS: repackTokS, RateBasis: repackBasis, Trace: &trace, OnAttempt: onRepackAttempt})
	wire.RepackMs = time.Since(repackStart).Milliseconds()
	wire.RepackAttempts = attempts
	// Every attempt on the wire, and every attempt's generation in tokens_out: a
	// failed attempt was seat time spent too (register C-80). Set before the
	// branches below so every defer carries them.
	wire.RepackAttemptsDetail = trace.Attempts
	wire.TokensOut += tokensOut
	// A seat that refuses the stream re-packs as one silent answer, which is the
	// shape the streaming fix exists for: say the fix did not apply to it.
	streamNote := p.streamRefusedNote(seat)
	if serr != nil {
		// With no rate known the wall bound did no arithmetic, and a failed re-pack
		// is the one it would have bounded: say so beside the failure. A clean
		// success carries no such note.
		boundNote := ""
		if repackTokS <= 0 {
			boundNote = repackBoundOff(seat)
		}
		wire.RepackNote = joinAdmissionNotes(serr.Error(), streamNote, boundNote)
		// The loop FINISHED: its answer is intact in Output and complete (a cut
		// answer deferred above, before any re-pack), and only its structuring
		// failed, on whichever arm below. Flagged so the delegator can re-pack the
		// answer itself instead of counting a finished loop as lost work (register
		// C-66, PR-4: 80 of 80 killed re-packs carried one). The defer itself is
		// unchanged, so a delegator that predates the flag reads what it always did.
		wire.SchemaMiss = true
		// wire.Output stays populated on every branch below so the CALLER still
		// receives the loop's answer even when the structured shape never
		// arrived. It is preserved for the caller, NOT for delegator-side
		// acceptance: every branch below returns deferWire, which sets
		// Deferred, and delegate.runLocal/runRemote both run acceptance only
		// when !wire.Deferred — so no check can ever read it on this path.
		cutoff, isCutoff := asRepackCutoff(serr)
		skip, isSkip := asRepackSkip(serr)
		isClamped := asRepackClamped(serr)
		repackDown := repackSeatDown(cctx, live, serr, transport)
		switch {
		case repackDown != "":
			// The seat went down DURING the re-pack (ADR 0066): a wedge the monitor
			// filed (it carries the engine-flat stall it replaced, which the stall arm
			// below would file WITHOUT the prefix the delegator re-places on), or a
			// transport failure llama-swap confirms as a dead seat. The finished
			// answer stays in output for the caller.
			return deferWire(core.DeferClassInfrastructure, repackDown)
		case ceilingOf(live) != nil || errors.Is(cctx.Err(), context.DeadlineExceeded):
			// The wall expired DURING the re-pack. That is the timeout shape,
			// not a schema shape — reporting it as "output failed schema" sends
			// the operator to rewrite a schema that was never the problem.
			if contention.CausedTimeout(wall) {
				// Same stable prefix as the transport arm below (§S2 keys on it);
				// the contention detail rides after it.
				r, _ := contendedReason(seat, contention)
				return deferWire(core.DeferClassInfrastructure, "structured re-pack unreachable: "+r+"; the wall expired during the wait")
			}
			return deferWire(ceilingClass(live), ceilingReason(live, timeoutSec))
		case stallOf(live) != nil:
			// The seat stopped producing DURING the re-pack (0.131.0): the
			// seat's health, not the schema's — same class as the loop arm.
			return deferWire(core.DeferClassInfrastructure, "structured re-pack unreachable: "+stallOf(live).Error())
		case errors.Is(cctx.Err(), context.Canceled):
			// The PARENT went away mid-re-pack (the delegator abandoned the
			// poll, the node is shutting down). The failed request looks exactly
			// like a dial refusal — a *url.Error — so it used to be reported as
			// infrastructure: an operator told to fix a box that never
			// misbehaved. Budget is the honest class: a ceiling outside the
			// model's control stopped the run.
			return deferWire(core.DeferClassBudget, core.RepackCanceledReason+" (the caller's context ended)")
		case isSkip:
			// The wall's remaining time could not buy the answer, so the re-pack was
			// never sent (repackOpts.fit, register C-80): the seat did nothing wrong
			// and was not asked. Budget, like the other arms where the clock decided,
			// and the finished answer rides in output, flagged above, for the
			// delegator to re-pack. The prefix is the one an older delegator
			// recognizes a re-pack failure by.
			return deferWire(core.DeferClassBudget, "structured "+skip.Error())
		case isClamped:
			// The last attempt was cut at a budget the time left had set, and its tail
			// was no runaway (repackClampedErr): the clock decided, so this is a budget
			// defer and not an abstention, which the delegator would retry on another
			// node for a failure the seat did not commit. Same prefix as the skip's,
			// the finished answer rides in output flagged above for the delegator to
			// re-pack, and the note says what the clock did and what the cut showed.
			return deferWire(core.DeferClassBudget, core.RepackFailedReason+serr.Error())
		case isCutoff:
			// The DECISIVE (last-run) re-pack attempt was ended by its OWN
			// per-attempt bound (repackAttemptDeadline, register D-108) — not
			// by the seat, not by the wall (that is the DeadlineExceeded arm
			// above, which the real cctx would already have caught) and not by
			// a caller (that is the Canceled arm above). Filing a self-imposed
			// cutoff as infrastructure recreates, one arm over, the exact
			// defect this PR already fixes for a canceled parent (PR #366
			// correctness review): the box did nothing wrong.
			return deferWire(core.DeferClassBudget, "structured re-pack "+cutoff.Error())
		case transport:
			var lse *llamaclient.StatusError
			if errors.As(serr, &lse) && seatwait.Retryable(lse.StatusCode, lse.Body) {
				// THIS failure is a busy answer that outlived the budget — name
				// the contention. Any other transport error keeps its own text.
				r, _ := contendedReason(seat, contention)
				return deferWire(core.DeferClassInfrastructure, "structured re-pack unreachable: "+serr.Error()+" ("+r+")")
			}
			// The seat could not be REACHED (llama-swap down/500/dial refused).
			// Its own prefix and class: a transport failure filed under
			// "output failed schema" is what makes a dead endpoint read as a
			// model that cannot follow a schema.
			return deferWire(core.DeferClassInfrastructure, "structured re-pack unreachable: "+serr.Error())
		default:
			// Stable prefix (§S2 verbatim) so the delegator can key on it; the
			// detail after the colon is for the operator — "failed" without a
			// why is unactionable telemetry. The model answered and got the
			// shape wrong: an abstention.
			return deferWire(core.DeferClassAbstention, "output failed schema: "+serr.Error())
		}
	}
	wire.Structured = structured
	wire.RepackNote = joinAdmissionNotes(wire.RepackNote, trace.Coerced, trace.Trimmed, streamNote)
	return finish(wire)
}

// AgentContractOptions is what a caller that already DECIDED where a contract
// runs hands RunAgentContract (ADR 0052): the seat and the placed block. It is
// delegate.LocalOptions by alias — the same type, not a copy — so the method
// value p.RunAgentContract satisfies delegate.LocalRunner directly and the
// delegate runner, the MCP doors and the fleet smoke all hand over one shape.
// The zero value runs the planner seat and publishes nothing.
type AgentContractOptions = delegate.LocalOptions

// writeJobOwner marks a local run's job dir with this process as its owner
// (jobdir.WriteOwner). A var only so a test can make the write fail or watch
// when it happens; nothing else replaces it.
var writeJobOwner = jobdir.WriteOwner

// removeJobDir removes a finished run's job dir. A var only so a test can make
// the removal fail; nothing else replaces it.
var removeJobDir = os.RemoveAll

// RunAgentContract executes one delegation contract IN-PROCESS on this
// pipeline — the delegator-side LOCAL placement entry (Task 6; it satisfies
// delegate.LocalRunner). It mirrors fleetnode.buildAgentRun's materialization
// discipline — a job-scoped dir under BaseDir()/pipeline-jobs/, context docs
// under <dir>/context/, removed when the run ends — with one difference in
// who owns the dir. buildAgentRun's dirs are fleet-serve's own, and its
// startup sweep removes every unmarked one, because nothing of its own can be
// in flight before it has accepted a dispatch. This process is a delegator (an
// MCP server, the delegate or research command, the fleet smoke), it is not
// fleet-serve, and it outlives fleet-serve restarts, so its dir is named
// agent-local-* and carries an owner marker (jobdir.WriteOwner, this process's
// id, beside context/ and never inside it). The sweep keeps the dir while that
// process is alive and the dir is younger than jobdir.MaxRunLifetime, and
// reclaims what a crash left behind once the process is gone or that long has
// passed (register C-78; before the marker every fleet-serve restart deleted
// the context of each local run in flight on its box). The contract then goes
// through Pipeline.Run (NOT runAgentTask directly) so a local placement takes
// byte-for-byte the same route a fleet node's Runner.Run takes. Differences
// from the wire path, both deliberate: Depth stays caller-set (a
// delegator-side local run IS the origin; buildAgentRun derives ≥1 only for
// wire arrivals), and OutputSchema is NOT required (roast delta 3 gates
// REMOTE placement on it; a local run's text-verb acceptance can stand
// alone). The context cap is the BOX's
// (config.AgentContextCapBytes: 256 KiB on a plain box, scaled to the largest
// layer window on a composite one), the same cap the agent doors validate
// against — otherwise a contract sized for the long seats would pass the door
// and be refused here. opts carries a decided seat/placement (see
// AgentContractOptions); the zero value is every pre-0.116 call.
func (p *Pipeline) RunAgentContract(ctx context.Context, contract core.AgentContract, opts AgentContractOptions) (core.AgentWireResult, error) {
	if err := contract.ValidateWithCap(p.cfg.AgentContextCapBytes()); err != nil {
		return core.AgentWireResult{}, err
	}
	jobsRoot := filepath.Join(p.cfg.BaseDir(), "pipeline-jobs")
	if err := os.MkdirAll(jobsRoot, 0o755); err != nil {
		return core.AgentWireResult{}, fmt.Errorf("agent contract: creating pipeline-jobs dir: %w", err)
	}
	// MkdirTemp is the exclusive create (buildAgentRun's rule): the id is
	// minted here, so uniqueness comes by construction, not caller discipline.
	jobDir, err := os.MkdirTemp(jobsRoot, jobdir.LocalRunPrefix+"*")
	if err != nil {
		return core.AgentWireResult{}, fmt.Errorf("agent contract: creating job dir: %w", err)
	}
	defer func() {
		// Docs live exactly as long as the run. A dir that will not go (a virus
		// scanner or an indexer holding one of its files, or a fleet-serve sweep
		// reading the marker at that instant, which on Windows blocks a delete)
		// stays, and it stays marked: the startup sweep keeps it while this
		// process lives and it is under jobdir.MaxRunLifetime old. Before the
		// marker every fleet-serve start removed such a leftover unseen, so the
		// failure is said here instead.
		if rerr := removeJobDir(jobDir); rerr != nil {
			log.Printf("agent contract: could not remove the job dir %s: %v (a fleet-serve start reclaims it once this process has exited or the dir is %s old)", jobDir, rerr, jobdir.MaxRunLifetime)
		}
	}()
	// The owner marker goes down FIRST, before context/ exists and before any
	// doc is written, so a fleet-serve sweep that lists the root at any later
	// instant can see whose this dir is. The one window in which it cannot is
	// between the MkdirTemp above and this write; a sweep that lists the dir
	// then finds an unmarked agent-local-* dir, which it keeps while young
	// (SweepOrphanedPipelineJobs). A failed write is a materialization failure
	// like the ones below, and the deferred RemoveAll takes the dir with it.
	if err := writeJobOwner(jobDir); err != nil {
		return core.AgentWireResult{}, fmt.Errorf("agent contract: writing the job dir's owner marker: %w", err)
	}
	contextDir := filepath.Join(jobDir, "context")
	if err := os.MkdirAll(contextDir, 0o755); err != nil {
		return core.AgentWireResult{}, fmt.Errorf("agent contract: creating context dir: %w", err)
	}
	for _, d := range contract.Context {
		// Validate held every Name to flat-filename shape, so this Join
		// cannot escape contextDir (same invariant as buildAgentRun).
		if werr := os.WriteFile(filepath.Join(contextDir, d.Name), []byte(d.Text), 0o644); werr != nil {
			return core.AgentWireResult{}, fmt.Errorf("agent contract: writing context doc %q: %w", d.Name, werr)
		}
	}
	params := map[string]any{
		"contract":    contract,
		"context_dir": contextDir,
		"job_id":      filepath.Base(jobDir),
	}
	// Only set when decided: runAgentTask reads absent keys as "the planner
	// seat, no placed block", so an unset option leaves the wire untouched.
	if opts.Seat != "" {
		params["seat"] = opts.Seat
	}
	if opts.Placed != nil {
		params["placed"] = opts.Placed
	}
	if opts.ParentJobID != "" {
		// The delegator's own row is this job's record; ours is an inner row
		// of it (C-62), never a second job.
		params["parent_job_id"] = opts.ParentJobID
	}
	if opts.HostRAMWait != nil {
		// Who is the line for the seat's host-RAM gate (LocalOptions.HostRAMWait); absent keeps the gate as it was.
		params["host_ram_wait"] = *opts.HostRAMWait
	}
	res := p.Run(ctx, core.Request{
		Task:   core.TaskAgentRun,
		Input:  contract.Goal,
		Params: params,
		Door:   contract.Door,
	})
	if !res.OK {
		// OK:false is runAgentTask's internal-wiring-bug shape (a defer is a
		// SUCCESS with wire.Deferred) — surface it as a real error.
		return core.AgentWireResult{}, errors.New(res.Reason)
	}
	var wire core.AgentWireResult
	if err := json.Unmarshal(res.Data, &wire); err != nil {
		return core.AgentWireResult{}, fmt.Errorf("agent result decode: %w", err)
	}
	return wire, nil
}

// repackStructured runs the v1 structured-output mechanism (§S2): ONE
// grammar-constrained completion on the SAME seat, re-packing the loop's
// final text into the contract's OutputSchema, with ONE retry on any failure
// (transport, non-JSON, schema validation) before the caller defers. The
// grammar comes from the same schema→gbnf seam the extract task uses
// (gbnf.FromJSONSchema), and the schema itself re-checks the emitted JSON via
// the validator — the grammar constrains shape, the validator enforces the
// parts a grammar cannot (required fields, value constraints).
//
// The returned transport flag reports whether the seat could not be REACHED.
// Everything used to merge into one lastErr under the caller's "output failed
// schema:" prefix, so a llama-swap 500 read as a model that cannot follow a
// schema and the operator rewrote a schema that was never the problem. Two
// later corrections, both from the same root question — "is this the BOX or the
// REQUEST?":
//
//   - The flag is set by genErrIsTransport, not by "the call returned an
//     error". decodeGenResult errors on every non-200 AND on a 200 with zero
//     choices, so a 400 "context length exceeded" and an empty completion were
//     both filed as a dead endpoint: defer_class infrastructure, a non-zero
//     exit, and an operator sent to check a box that was answering fine when
//     the real fix was a smaller context or a flatter schema.
//   - The flag is STICKY across the retry, not last-wins. A 500 followed by a
//     wrong-shape retry used to end as an abstention ("the model got the shape
//     wrong") even though the seat had just failed a request; when a transport
//     failure happened AT ALL, that is the operator's signal, and the returned
//     error is the transport one so the message names it.
//
// repackAttemptFloor is the least wall a re-pack attempt is started with for a
// contract of the given wall: a tenth of the wall, capped at
// agentRepackAttemptFloor — so a 900 s contract keeps 45 s back, a 300 s one
// 30 s, and a 30 s test contract 3 s.
func repackAttemptFloor(wall time.Duration) time.Duration {
	f := wall / 10
	if f > agentRepackAttemptFloor {
		f = agentRepackAttemptFloor
	}
	return f
}

// floor is the least remaining wall an attempt may start with (0 = no bound).
func (p *Pipeline) repackStructured(ctx context.Context, seat string, rawSchema json.RawMessage, output string, floor time.Duration) (structured json.RawMessage, tokensOut int, transport bool, attempts int, err error) {
	return p.repackStructuredWith(ctx, seat, rawSchema, output, floor, 0, repackOpts{})
}

// repackStructuredWith is repackStructured with a cap on the completions it may
// spend: maxAttempts of 1 or 2 stops after that many (the delegator's rescue is
// ONE completion and never the chat lane), 0 keeps the full repackMaxAttempts.
// opts is what else this call is handed beside its context (repackOpts): with a
// wall and a decode rate, each attempt is sized against the time left before the
// later of the wall's end and the re-pack's owed end (F44), plus the grace,
// clamped to what that buys or skipped when it cannot buy the answer; with a
// trace, each attempt is recorded for the wire.
//
// tokensOut is the generation of EVERY attempt, the failed ones included: it was
// seat time spent whether or not the answer was usable (register C-80).
func (p *Pipeline) repackStructuredWith(ctx context.Context, seat string, rawSchema json.RawMessage, output string, floor time.Duration, maxAttempts int, opts repackOpts) (structured json.RawMessage, tokensOut int, transport bool, attempts int, err error) {
	limit := repackMaxAttempts
	if maxAttempts > 0 && maxAttempts < limit {
		limit = maxAttempts
	}
	var schema map[string]any
	if uerr := json.Unmarshal(rawSchema, &schema); uerr != nil {
		return nil, 0, false, 0, fmt.Errorf("output_schema is not a JSON object: %w", uerr)
	}
	fields := gbnf.FromJSONSchema(schema)
	if len(fields) == 0 {
		// Unreachable off the wire (contract Validate gates on this), kept for
		// in-process callers: an empty grammar would constrain nothing.
		return nil, 0, false, 0, errors.New("output_schema has no gbnf-compilable properties")
	}
	// wallLeft reports whether an attempt may still START: every attempt is
	// a full re-generation, and one that cannot finish inside the wall only
	// converts a finished loop into a budget defer (D-91). No deadline = no
	// bound, as before.
	wallLeft := func(what string) bool {
		dl, ok := ctx.Deadline()
		if !ok || floor <= 0 {
			return true
		}
		if left := time.Until(dl); left < floor {
			err = fmt.Errorf("re-pack stopped before the %s: %.0fs of the ceiling left, under the %.0fs an attempt needs", what, left.Seconds(), floor.Seconds())
			return false
		}
		return true
	}
	// note records one attempt on the call's trace: what was asked, what came
	// back and, once known, why it failed. A call with no trace records nothing.
	note := func(attemptNum int, lane string, maxTokens, clampedFrom int, g llamaclient.GenResult, took time.Duration, why string) {
		opts.Trace.add(attemptNum, lane, maxTokens, clampedFrom, g, took, why)
	}
	names := make([]string, 0, len(fields))
	for _, f := range fields {
		names = append(names, f.Name)
	}
	grammar := gbnf.Object(fields)
	// D-129: on a seat this box declares as vLLM, the grammar above is dead
	// weight — vLLM's request model allows unknown extras, so it accepts
	// `grammar` and discards it, and this re-pack was answering
	// unconstrained. That is why the trim and the coercion below exist at
	// all, and why the vLLM seats carried 1,018 re-packs over nine days
	// against 506 on every other seat with 3-attempt exhaustion at 19.7 %
	// against 12.6 %. Send vLLM the field it reads instead; llama.cpp seats
	// keep the raw GBNF byte-identically. WithoutThinking already rides every
	// attempt, which is also what a whole-output constraint requires.
	var structuredOpts []llamaclient.GenOption
	lane := "grammar" // how the first lane is constrained, as the attempt record names it
	if p.isVLLMSeat(ctx, seat) {
		grammar = ""
		lane = "json_schema"
		// The CONTRACT's schema, not the GBNF projection. Until register F43
		// internal/gbnf had no object or array-of-object type, so
		// gbnf.JSONSchema(fields) turned a nested schema into strings and vLLM
		// then CONSTRAINED the answer into the wrong shape (A-100 proof,
		// 2026-09-18: three attempts "got string, want object"). The projection
		// carries nested shapes now, but it still keeps only the shape: every
		// other keyword the contract's schema holds is dropped, and a list of
		// scalars reads as a list of strings. vLLM accepts full JSON Schema and
		// the validator below checks against the same schema, so the two agree.
		structuredOpts = append(structuredOpts, llamaclient.WithJSONSchema(schema))
	}
	// The re-pack IS an extract over the loop's final text — the system/user
	// shape of tasks.buildExtract, so the seat sees a prompt pattern it already
	// handles, with each field's TYPE spelled out (register C-80: a prompt that
	// lists names alone lets a seat read "numbers" and answer numbers for a list
	// of strings).
	//
	// On the grammar lane the types are the GRAMMAR's reading of the schema, not the
	// schema's own: gbnf compiles a list of scalars to a list of strings and a type it
	// has none for (a type list, anyOf) to a string, and a prompt that says "array of
	// numbers" beside a grammar that forces a quote after the `[` hands the seat a
	// contradiction it can only settle by writing the numbers inside a string that
	// never closes. The coercion below turns what the grammar admits into what the
	// schema wants (a quoted number into a number, an item at a time), so the prompt
	// says what the grammar allows. An object and a list of objects are no longer in
	// that set (register F43): the grammar compiles them to their own shape, the
	// projection carries it, and the prompt names their fields. The vLLM lane
	// constrains by the contract's own schema, and the chat lane has no grammar, so
	// both read the schema's types.
	props, _ := schema["properties"].(map[string]any)
	if lane == "grammar" {
		props, _ = gbnf.JSONSchema(fields)["properties"].(map[string]any)
	}
	//
	// A TEXT that is itself a JSON object is told so (agentrepackfidelity.go): "use empty
	// values when a field is absent" beside a text whose keys are not the requested names
	// found every field absent and wrote an empty list for eleven stale sentences.
	source := newRepackSource(output)
	system := "You extract structured data from text. Output ONLY a JSON object with exactly the requested fields. " + source.absentRule() + " " + repackTypeRule
	fieldList := repackFieldList(names, props)
	// correction is set once an attempt's object was refused for emptying the lists the
	// TEXT holds: the attempts after it are told so (a greedy seat asked the same question
	// twice answers it the same way).
	correction := ""
	// The notes ride AHEAD of the text, and the conditioned prompt's no-repeat sentence
	// with them: a seat doing an extraction reads what follows TEXT: as more text, and may
	// write the sentence back as a list item.
	userFor := func(guarded bool) string {
		notes := []string{limitsNote(schema), source.keysNote(), correction}
		if guarded {
			notes = append(notes, repackNoRepeatNote)
		}
		return repackUserPrompt("Extract these fields from the text", fieldList, notes, output)
	}

	// ONE set of lane-probe closures for the WHOLE call (register D-85/D-108,
	// W-19): before this, repackClient built a fresh FleetLaneGates cache and
	// a fresh LocalSwapBusy closure on every attempt (each attempt called
	// repackClient — or, for the chat fallback, repackViaChat's own copy —
	// independently), so up to three attempts each re-paid a live
	// /v1/models + /running + per-model gauge read of the LOCAL seat before
	// spending a token. Measured fleet-wide: 1,301 rows, median 18 s, p90
	// 109 s, max 581 s, 15.13 h total, 244 rows at all three attempts — and
	// 180 of those deferred anyway. gates threads the SAME closures into
	// every client this call still builds (one per attempt, same as before —
	// a *llamaclient.Client is a cheap struct, never what was expensive here)
	// so their own internal TTL cache does the sharing.
	gates := p.newRepackGates()

	// lastRaw/lastBound/lastAttemptNum describe the MOST RECENTLY failed
	// attempt; earlierNotes carries every one before it. Only the FINAL
	// attempt this call ends on decides transport/budget/abstention (register
	// D-108, PR #366 correctness review): everything earlier is diagnostic
	// context for the operator, never the published class — a seat that
	// self-cut on attempt 1 and definitively refused on attempt 3 is a
	// broken-box report, not a budget one, and the reverse must not read as
	// broken hardware either. recordFailure shifts the PREVIOUS "last" into
	// earlierNotes (formatted, plain text — no wrap chain needed on a note
	// nothing unwraps) the moment a NEWER failure arrives, so the one entry
	// that never lands in earlierNotes is whichever failure turns out to be
	// the final one.
	var earlierNotes []string
	var lastRaw error
	var lastBound time.Duration
	var lastAttemptNum int
	recordFailure := func(raw error, bound time.Duration, attemptNum int) {
		if lastRaw != nil {
			earlierNotes = append(earlierNotes, fmt.Sprintf("attempt %d/%d (%s): %v", lastAttemptNum, limit, boundText(lastBound), lastRaw))
		}
		lastRaw, lastBound, lastAttemptNum = raw, bound, attemptNum
	}
	budget := repackBudget(output)
	// least is the smallest an attempt may be sized to: what the re-pack has to write,
	// which is the answer's own size in tokens unless the schema bounds the object lower
	// (repackLeast: a bounded set of short fields, whatever the length of the answer they
	// are read from). skipped is set when the time left could
	// not buy even that, and no further attempt is sent (repackOpts.fit). floorTokens is
	// the smallest the NEXT grammar attempt may be sized to: least, raised to what the
	// answer needs once a cut attempt has shown it needs more (the resend below).
	least, bySchema := repackLeast(schema, output)
	if bySchema {
		opts.NeedWhat = "the object's"
	}
	floorTokens := least
	// guard is set once an attempt of this call has looped (a cut that more tokens
	// cannot cure, or a complete object that repeats a list item): every attempt
	// after it, the chat lane included, is a different request, told not to repeat
	// and carrying repackLoopPenalty (register C14). The first attempt never is.
	guard := false
	var skipped *repackSkipErr
	// Under the liveness monitor (a ProgressFunc on ctx, which is every run of
	// runAgentTask) the CONTEXT owns the deadline: the stall watch cancels a
	// silent request, the busy hold (ADR 0061) keeps one whose seat is busy for
	// others, and the ceiling bounds a producing one. A transport bound of the
	// attempt's own under that hold cut a held request about a third of the way
	// through what was left of the wall and re-sent it from the back of the
	// engine's queue, up to three times. The bound stays for callers with no
	// monitor (the delegator's rescue, tests), which have nothing else.
	progress := agent.ProgressFromContext(ctx)
	underLiveness := progress != nil
	if underLiveness {
		// The re-pack streams (ADR 0055 item 1: every seat completion streams) so
		// the monitor hears every delta and its allowance bounds SILENCE, not the
		// whole answer; a seat or proxy that answers JSON anyway is decoded as
		// before, and one that refuses the stream is asked again as JSON
		// (llamaclient.WithProgress). The deadline stays the context's.
		structuredOpts = append(structuredOpts, llamaclient.WithoutClientTimeout(), llamaclient.WithProgress(progress))
	}
	// stopped ends the re-pack once its context has ended: a request cancelled by
	// the monitor's stall or ceiling, or by the caller, leaves nothing for a next
	// attempt to reach. Without it attempts 2 and 3 started on the already-dead
	// context, failed at once, and were still counted (119 of 119 stalled
	// re-packs read repack_attempts 3 with repack_ms 120,001: ONE real request).
	// attempts counts the requests actually sent.
	stopped := func() error {
		if ctx.Err() == nil {
			return nil
		}
		return fmt.Errorf("re-pack stopped after %d request(s): %w", attempts, context.Cause(ctx))
	}
	// boundFor is the transport bound a failure note names: none under liveness.
	boundFor := func(d time.Duration) time.Duration {
		if underLiveness {
			return 0
		}
		return d
	}
	for attempt := 0; attempt < 2 && attempts < limit; attempt++ {
		if !wallLeft("grammar re-pack") {
			return nil, tokensOut, false, attempts, err
		}
		if serr := stopped(); serr != nil {
			return nil, tokensOut, false, attempts, serr
		}
		// The time left decides what this attempt may ask for, at the seat's rate: a
		// token budget and a deadline check, never a transport timeout (ADR 0061;
		// the busy hold and the stall watch are untouched). An attempt that cannot
		// buy the answer is not sent, and neither is any later one: time only runs
		// out (register C-80).
		attemptLane, attemptUser, attemptOpts := lane, userFor(false), structuredOpts
		if guard {
			attemptLane, attemptUser = lane+"+no-repeat", userFor(true)
			attemptOpts = append(append([]llamaclient.GenOption(nil), structuredOpts...), llamaclient.WithFrequencyPenalty(repackLoopPenalty))
		}
		fit := opts.fit(time.Now(), deadlineOf(ctx), budget, floorTokens)
		if fit.Skip {
			skipped = &repackSkipErr{msg: fit.Note}
			opts.Trace.skip(attempts+1, attemptLane, fit.Note)
			break
		}
		sent, clampedFrom := fit.Tokens, 0
		if fit.Clamped {
			clampedFrom = budget
		}
		attempts++
		if opts.OnAttempt != nil {
			opts.OnAttempt()
		}
		// WithoutThinking: the re-pack is a mechanical shape transformation over
		// text the loop has ALREADY finished reasoning about, so it should never
		// think — and on a thinking seat, thinking is not merely wasted, it
		// destroys the answer. A thinking chat template emits the
		// grammar-constrained output into `reasoning_content` and leaves
		// `content` EMPTY, so both attempts fail and a finished, correct run
		// defers as an abstention. Measured live, same request, temp 0,
		// max_tokens 512:
		//
		//	seat          grammar  len(content)  len(reasoning)
		//	qwen3.8-27b   none      73 (valid)    326
		//	qwen3.8-27b   GBNF       0            67     <- the defect
		//	gemma-4-e4b   none      85             0
		//	gemma-4-e4b   GBNF      67 (valid)     0
		//
		// It is NOT a token budget: 512/1024/2048/4096 all return the identical
		// completion (140 tokens, finish "stop"). The grammar is the trigger.
		// The flag is harmless on a non-thinking template — gemma-4-e4b's output
		// with it is identical to its output without it — so it rides every
		// re-pack rather than being gated on a seat guess we cannot make.
		//
		// attemptTimeout (register D-108, W-19) bounds this ONE http round
		// trip — the client's own transport-level Timeout, exactly the role
		// repackTimeout has always played — narrowed to what an even split of
		// the remaining wall across the attempts still owed a turn actually
		// buys. ctx itself is passed UNCHANGED: wrapping it in a shorter
		// context here would also cut off llamaclient's own seatwait retry
		// loop (a 429/503 answer retries on the CONTRACT's contention budget,
		// not a per-attempt one) and would desynchronize this call's
		// deadline from the wall the caller classifies a failure against.
		attemptTimeout := repackAttemptDeadline(ctx, p.cfg, sent, limit-attempts+1)
		attemptStart := time.Now()
		gres, gerr := p.repackClient(p.cfg.CompletionPath, attemptTimeout, gates).Generate(ctx, llamaclient.GenRequest{Model: seat, System: system, User: attemptUser, Grammar: grammar, MaxTokens: sent, Temperature: p.cfg.Temperature}, append([]llamaclient.GenOption{llamaclient.WithoutThinking()}, attemptOpts...)...)
		// What the attempt generated counts whether or not it answered: a stream that
		// died mid-body (a stall or the ceiling cutting a producing seat, a dropped
		// connection) cost the seat its tokens and wrote something worth a clip.
		gres = partialOf(gres, gerr)
		tokensOut += gres.TokensOut
		if gerr != nil {
			note(attempts, attemptLane, sent, clampedFrom, gres, time.Since(attemptStart), repackWhy(gerr))
			recordFailure(gerr, boundFor(attemptTimeout), attempts)
			if seatBusyExhausted(gerr) {
				// The contract's busy-seat budget is spent: the seat answered
				// 429 past every counted wait. Another attempt cannot reach it
				// and would only turn the verdict into "the chat lane refused"
				// — this IS the last attempt, and it is a transport one.
				break
			}
			continue
		}
		if gres.Truncated {
			// The grammar completion hit max_tokens: what came back is a JSON
			// prefix, and validating it would report "unexpected end of JSON
			// input" or a cut multibyte character — the operator then rewrites
			// a schema that was never the problem (2026-09-10: a 22,865-char
			// answer re-packed at 1,024 tokens on the 27B, an 8,380-char one
			// on the 4B, both filed as invalid JSON). Name the truncation, and what
			// it showed (judgeCut): the retry goes to the completion cap only when
			// the budget was the problem. It used to go on every truncation, and a
			// greedy seat answers the same request byte for byte: the same
			// runaway at 1,439 tokens and again at 8,192 (register C-80). When
			// more tokens cannot help, the chat lane is a different request and
			// is the next attempt.
			cut := judgeCut(output, gres)
			// A resend at the cap is worth a request only when the time still left buys
			// what the answer needs (cut.Needed), which is more than the request that
			// was just judged too small carried. Time only runs out: after a clamped
			// attempt it never does, and after an unclamped one it may not. A resend
			// that carries fewer tokens than the cut request cannot finish; it spends
			// the time the chat lane needed (register C-80). The floor rides into the
			// next fit, so the request that goes out is the one judged feasible here.
			resend := !fit.Clamped && cut.escalates(sent)
			resendFloor := max(least, cut.Needed)
			resendSkip := ""
			if resend {
				if next := opts.fit(time.Now(), deadlineOf(ctx), agentRepackMaxTokensCap, resendFloor); next.Skip {
					resend, resendSkip = false, next.Note
				}
			}
			// What the cut showed and, when the time left set the budget, what the clock
			// did: both ride in the note. A cut the clock caused (and no runaway) is the
			// clock's verdict, not the seat's (repackClampedErr).
			clampNote := ""
			if fit.Clamped {
				clampNote = fit.Note
			}
			// A cut that more tokens cannot cure (a loop, or a seat that ran on past a
			// budget the answer fits in) is answered by a request that differs from the
			// one just cut, not by the same one again (register C14: the chat lane
			// carried the same sampling and the same prompt and looped on the same
			// text). A cut the clock set is the clock's, and is not a loop.
			looped := !resend && cut.loops(sent) && (cut.Degenerate != "" || !fit.Clamped)
			extra := resendSkip
			if looped {
				extra = strings.TrimPrefix(extra+"; the next attempt is told not to repeat and carries frequency_penalty "+strconv.FormatFloat(repackLoopPenalty, 'f', -1, 64), "; ")
			}
			terr := truncatedRepackErr("re-pack", sent, len(output), cut, clampNote, extra)
			note(attempts, attemptLane, sent, clampedFrom, gres, time.Since(attemptStart), terr.Error())
			recordFailure(terr, boundFor(attemptTimeout), attempts)
			if looped {
				guard = true
				log.Printf("agent task: re-pack for %s looped (%s): the next attempt is told not to repeat", seat, cut.observed(sent))
			}
			if !resend && !looped {
				break
			}
			if resend {
				budget, floorTokens = agentRepackMaxTokensCap, resendFloor
			}
			continue
		}
		// Trim to the outermost {...} before validating. This is the BELT, not
		// the constraint: since D-129 a declared vLLM seat is constrained by
		// `structured_outputs` and is not sent a `grammar` at all, so the
		// fenced answers this trim was added for (0.115.14: "invalid
		// character '`' looking for beginning of value" on the 4B, because
		// vLLM behind llama-swap ignored llama.cpp's `grammar` field) should
		// no longer arrive. It stays because an UNDECLARED vLLM seat, or one
		// whose alias could not be resolved against a dead roster, still
		// falls back to the grammar path — and because a trim costs nothing.
		content := []byte(outerObject(gres.Content))
		delivered, coercedWhy := content, ""
		if verr := validator.Validate(content, schema); verr != nil {
			fixed, changed, ok := coerceToSchemaNoted(content, schema)
			if !ok {
				note(attempts, attemptLane, sent, clampedFrom, gres, time.Since(attemptStart), repackWhy(verr))
				recordFailure(verr, boundFor(attemptTimeout), attempts)
				continue
			}
			// Delivered, but not as the seat wrote it: the record says what was re-typed.
			delivered, coercedWhy = fixed, coercedNote(changed)
		}
		// A complete object whose list repeats one item is a loop that closed itself,
		// not content (register C14): it is not published, and the next attempt is told.
		if loopWhy := degenerateList(delivered, output); loopWhy != "" {
			lerr := errors.New("re-pack " + loopWhy)
			note(attempts, attemptLane, sent, clampedFrom, gres, time.Since(attemptStart), repackWhy(lerr))
			recordFailure(lerr, boundFor(attemptTimeout), attempts)
			guard = true
			continue
		}
		// A complete, valid object that holds none of the list items its TEXT holds is
		// not a structuring of it (core.ListsEmptied): it is not published, and the next
		// attempt is told what this one left out.
		if why := core.ListsEmptied(delivered, schema, output); why != "" {
			ferr := errors.New("re-pack " + why)
			note(attempts, attemptLane, sent, clampedFrom, gres, time.Since(attemptStart), repackWhy(ferr))
			recordFailure(ferr, boundFor(attemptTimeout), attempts)
			correction = source.correction(core.ListsLost(delivered, schema, output), core.SchemaListSites(schema))
			continue
		}
		note(attempts, attemptLane, sent, clampedFrom, gres, time.Since(attemptStart), coercedWhy)
		if coercedWhy != "" {
			opts.Trace.setCoerced(coercedWhy)
		}
		opts.Trace.setTrimmed(core.ListsTrimmed(delivered, schema, output))
		return json.RawMessage(delivered), tokensOut, false, attempts, nil
	}
	// FINAL fallback: one grammar-FREE attempt over /v1/chat/completions.
	// Found live wiring the <node-c> FreeToken agent seat (2026-08-27): the two
	// attempts above ride cfg.CompletionPath — llama-server's NATIVE completion
	// route, which an OpenAI-only engine does not serve. llama-swap proxies the
	// call anyway, the engine 404s with an HTML body, and the re-pack read
	// "invalid json: invalid character '<'" — so a seat that had just produced
	// a CORRECT final answer abstained on every schema'd contract, making the
	// seat unusable for remote placement (which requires a schema). The chat
	// route is the one surface every seat serves; the schema validator still
	// gates the result, so this trades the grammar's shape-constraint for
	// reach while conceding nothing on correctness.
	if skipped == nil && attempts < limit && !wallLeft("chat re-pack") {
		return nil, tokensOut, false, attempts, err
	}
	if skipped == nil && attempts < limit {
		if serr := stopped(); serr != nil {
			return nil, tokensOut, false, attempts, serr
		}
	}
	chatBudget := repackBudget(output)
	var cfit repackFit
	if skipped == nil && attempts < limit && !seatBusyExhausted(lastRaw) {
		if cfit = opts.fit(time.Now(), deadlineOf(ctx), chatBudget, least); cfit.Skip {
			skipped = &repackSkipErr{msg: cfit.Note}
			opts.Trace.skip(attempts+1, "chat", cfit.Note)
		}
	}
	if skipped == nil && attempts < limit && !seatBusyExhausted(lastRaw) {
		attempts++
		if opts.OnAttempt != nil {
			opts.OnAttempt()
		}
		chatSent, chatClamped, chatClampNote := cfit.Tokens, 0, ""
		if cfit.Clamped {
			chatClamped, chatClampNote = chatBudget, cfit.Note
		}
		chatTimeout := repackAttemptDeadline(ctx, p.cfg, chatSent, limit-attempts+1)
		chatClient := p.repackClient(repackChatPath, chatTimeout, gates)
		var chatOpts []llamaclient.GenOption
		if underLiveness {
			chatOpts = append(chatOpts, llamaclient.WithoutClientTimeout(), llamaclient.WithProgress(progress))
		}
		chatLane := "chat"
		if guard {
			chatLane = "chat+no-repeat"
			chatOpts = append(chatOpts, llamaclient.WithFrequencyPenalty(repackLoopPenalty))
		}
		chatStart := time.Now()
		structured, cres, chatCoerced, cerr := p.repackViaChat(ctx, chatClient, seat, schema, output, chatSent, chatClampNote, guard, correction, chatOpts...)
		tokensOut += cres.TokensOut
		if cerr == nil {
			note(attempts, chatLane, chatSent, chatClamped, cres, time.Since(chatStart), chatCoerced)
			opts.Trace.setCoerced(chatCoerced)
			opts.Trace.setTrimmed(core.ListsTrimmed(structured, schema, output))
			return structured, tokensOut, false, attempts, nil
		}
		note(attempts, chatLane, chatSent, chatClamped, cres, time.Since(chatStart), repackWhy(cerr))
		recordFailure(cerr, boundFor(chatTimeout), attempts)
	}

	// Every attempt has now run and failed. lastRaw/lastBound/lastAttemptNum
	// describe the FINAL one — its own nature alone decides the verdict
	// (register D-108, PR #366 correctness review): a self-imposed cutoff is
	// never evidence of a broken box (repackCutoffErr, budget); a genuine
	// dial failure / 5xx / 429 on the LAST attempt is (transport=true,
	// infrastructure); anything else — a validation failure, a truncation, a
	// non-429 4xx refusal — means the seat answered and could not be used
	// (abstention). earlierNotes rides along in every case as diagnostic
	// context, never as what decides the class.
	//
	// A re-pack skipped because the time left could not buy the answer is not an
	// attempt: with none before it, it IS the verdict (a budget defer); after a
	// failed attempt it is a note, and that attempt's own verdict stands.
	if skipped != nil && lastRaw == nil {
		return nil, tokensOut, false, attempts, skipped
	}
	if selfCutoff(lastRaw) {
		msg := fmt.Sprintf("attempt %d/%d cut by its %s share of the wall", lastAttemptNum, limit, lastBound)
		if len(earlierNotes) > 0 {
			msg = strings.Join(earlierNotes, "; ") + "; " + msg
		}
		if skipped != nil {
			msg += "; " + skipped.msg
		}
		return nil, tokensOut, false, attempts, &repackCutoffErr{msg: msg, raw: lastRaw}
	}
	finalErr := fmt.Errorf("attempt %d/%d (%s): %w", lastAttemptNum, limit, boundText(lastBound), lastRaw)
	if len(earlierNotes) > 0 {
		finalErr = fmt.Errorf("%s; %w", strings.Join(earlierNotes, "; "), finalErr)
	}
	if skipped != nil {
		finalErr = fmt.Errorf("%w; %s", finalErr, skipped.msg)
	}
	return nil, tokensOut, genErrIsTransport(lastRaw), attempts, finalErr
}

// outerObject trims text to its outermost {...} span (fences and prose around
// it dropped); text with no such span is returned trimmed as is.
func outerObject(text string) string {
	t := strings.TrimSpace(text)
	if i, j := strings.Index(t, "{"), strings.LastIndex(t, "}"); i >= 0 && j > i {
		return t[i : j+1]
	}
	return t
}

// directWrapperMax is the most prose (fences, "Here is the result:", a
// closing line) that may surround an object for directStructured to take it
// as the answer when the object is under half of the text.
const directWrapperMax = core.AnswerWrapperMax

// directStructured reports whether the loop's final text, trimmed to its
// outermost {...} span (fences and prose around it are fine), already
// validates against the contract's schema — after the same lossless scalar
// coercion the re-pack lanes apply. ok=false means "re-pack it"; nothing
// about the text is judged beyond shape.
func directStructured(output string, rawSchema json.RawMessage) (json.RawMessage, bool) {
	direct, _, ok := directStructuredNoted(output, rawSchema)
	return direct, ok
}

// directSchemaInstruction builds a concise system-prompt suffix naming the exact JSON
// keys and types required by rawSchema so capable agent seats emit valid JSON directly
// on their final turn (accepted by directStructuredNoted in 0 ms, skipping the extra
// structured re-pack LLM round-trip). Returns "" for schemas without named properties.
func directSchemaInstruction(rawSchema json.RawMessage) string {
	var schema map[string]any
	if json.Unmarshal(rawSchema, &schema) != nil {
		return ""
	}
	props, ok := schema["properties"].(map[string]any)
	if !ok || len(props) == 0 {
		return ""
	}
	fields := gbnf.FromJSONSchema(schema)
	if len(fields) == 0 {
		return ""
	}
	names := make([]string, 0, len(fields))
	for _, f := range fields {
		names = append(names, f.Name)
	}
	return fmt.Sprintf("FINAL ANSWER FORMAT: Once you have finished your tool calls, reply with ONLY a single raw JSON object (no surrounding prose or markdown fences) containing these exact fields: %s. %s",
		repackFieldList(names, props), repackTypeRule)
}

// directStructuredNoted is directStructured that also says which fields the
// coercion re-typed ("" when the object validated as written), so the delivered
// object is never silently different from what the seat wrote.
func directStructuredNoted(output string, rawSchema json.RawMessage) (json.RawMessage, string, bool) {
	var schema map[string]any
	if json.Unmarshal(rawSchema, &schema) != nil {
		return nil, "", false
	}
	// Only a schema that names fields can be matched by shape: against a
	// property-less schema the validator checks "is this JSON" and nothing
	// more, and a stray {} in prose would pass (review finding, 0.115.12).
	if props, ok := schema["properties"].(map[string]any); !ok || len(props) == 0 {
		return nil, "", false
	}
	trimmed := strings.TrimSpace(output)
	i, j := strings.Index(trimmed, "{"), strings.LastIndex(trimmed, "}")
	if i < 0 || j <= i {
		return nil, "", false
	}
	// The object must BE the answer, not an aside inside it: either most of
	// the text, or wrapped in no more than a short preamble/fence/tail — so a
	// code sample or an "{example}" inside a long prose answer still goes
	// through the re-pack.
	if span, outside := j+1-i, len(trimmed)-(j+1-i); span*2 < len(trimmed) && outside > directWrapperMax {
		return nil, "", false
	}
	content := []byte(strings.TrimSpace(trimmed[i : j+1]))
	if validator.Validate(content, schema) == nil {
		return json.RawMessage(content), "", true
	}
	if fixed, changed, ok := coerceToSchemaNoted(content, schema); ok {
		return json.RawMessage(fixed), coercedNote(changed), true
	}
	return nil, "", false
}

// repackTimeout bounds ONE re-pack HTTP call by the budget it may generate:
// the seat's per-call `request_timeout_sec` (120 s by default) was sized for
// a one-line answer, and a 3,283-token re-pack on the 4B at ~20 tok/s (the
// 0.115.10 acceptance run) died at that timeout as "structured re-pack
// unreachable" — a transport verdict on a seat that was answering. Six
// tokens per second is the slowest a fleet seat generates (the 4B under a
// second job); the contract wall (cctx) still bounds the call above this.
func repackTimeout(cfg config.Config, budget int) time.Duration {
	t := time.Duration(cfg.RequestTimeoutSec) * time.Second
	if t < agentRepackChatTimeout {
		t = agentRepackChatTimeout
	}
	if byBudget := time.Duration(budget/6) * time.Second; byBudget > t {
		t = byBudget
	}
	return t
}

// repackGates are the cascade-lane probe closures ONE repackStructured call
// shares across every client it builds (register D-85/D-108, W-19).
// llamaclient.LocalSwapBusy and llamaclient.FleetLaneGates each return a
// closure that caches its own probe for a TTL (laneBusyTTL / laneResidencyTTL,
// both a few seconds) — but that cache is only as long-lived as the closure
// itself, and repackClient used to build a fresh one on every call. Building
// them ONCE here and threading the SAME closures into every client this call
// constructs (both grammar attempts AND the chat fallback) is what lets that
// cache do its job: one live probe per window, not one per attempt.
type repackGates struct {
	busy     func() bool
	busyFor  func(model string) (bool, string)
	resident func(base, model string) bool
	route    func(base string) (path, token string)
}

// newRepackGates builds repackGates for one repackStructured call. The lease
// check (busy) is free (a lock-file read) and always built; the network-probe
// pair (busyFor/resident/route) is built only when a cascade lane is actually
// configured — mirroring repackClient's old guard exactly, so a box with no
// cascade_remote_lanes pays nothing extra.
func (p *Pipeline) newRepackGates() repackGates {
	gpuLockPath, stateDir := p.cfg.GPULockPath, p.cfg.StateDir
	g := repackGates{busy: func() bool { return delegate.LocalBusy(gpuLockPath, stateDir) }}
	if len(p.cfg.CascadeRemoteLanes) > 0 {
		g.busyFor = llamaclient.LocalSwapBusy(p.cfg.Endpoint)
		// FleetLaneGates, not RosterResident alone: a lane base may be a
		// plain llama-swap OR a fleet node whose own llama-swap binds
		// loopback (C-41b). The pair shares one probe, so residency and the
		// route can never disagree about which shape a base is.
		g.resident, g.route = llamaclient.FleetLaneGates(p.cfg.FleetAuthToken)
	}
	return g
}

// repackChatPath is the chat route the re-pack's grammar-free lane rides. It is spelled here, in a file
// the model-dispatched-route lint lists (repackClient hands the path to llamaclient, which takes the
// affinity gate before every send), and referenced from the rescue, which must not spell it again.
const repackChatPath = "/v1/chat/completions"

// repackClient is a seat client for one re-pack lane, on the given path, with
// the given transport-level timeout (repackAttemptDeadline sizes it per
// attempt; repackTimeout is still the plain per-budget rule callers that want
// it unbounded by the wall can pass directly) and the same seat-endpoint
// routing the recorded pipeline uses, wired to gates — this call's SHARED
// lane-probe closures (newRepackGates), never rebuilt per client even though
// the *llamaclient.Client struct itself still is (a cheap allocation; the
// probe caches gates carries are the part that was expensive to rebuild).
// Construction otherwise mirrors openPipeline / NewRecordlessPipeline exactly
// — seat endpoints AND the cascade remote lanes — so the re-pack keeps the
// busy-hour failover the pipeline's own client has (review finding,
// 0.115.12).
func (p *Pipeline) repackClient(path string, timeout time.Duration, gates repackGates) *llamaclient.Client {
	c := llamaclient.New(p.cfg.Endpoint, path, p.cfg.Model, timeout).
		WithSeatEndpoints(p.cfg.SeatEndpoints)
	if len(p.cfg.CascadeRemoteLanes) > 0 {
		c = c.WithRemoteLanes(p.cfg.CascadeRemoteLanes, gates.busy, gates.busyFor, gates.resident).WithLaneRoute(gates.route)
	}
	return c
}

// streamRefusedNote says so when the seat refuses streamed requests (remembered
// for half an hour, llamaclient.StreamRefusedFor): its re-pack then ran as one
// non-streamed answer, bounded by its allowance alone. Nothing else on the wire
// says the streaming fix (PR-12) did not apply to that seat.
func (p *Pipeline) streamRefusedNote(seat string) string {
	c := llamaclient.New(p.cfg.Endpoint, "", p.cfg.Model, 0).WithSeatEndpoints(p.cfg.SeatEndpoints)
	if !c.StreamRefusedFor(seat) {
		return ""
	}
	return "streaming refused by this seat: the re-pack ran as one non-streamed answer, bounded by its allowance alone"
}

// repackAttemptDeadline bounds ONE re-pack attempt (register D-85/D-108,
// W-19): the seat's own per-call allowance (repackTimeout, sized to this
// attempt's budget) narrowed to what the remaining wall actually buys when
// split evenly across the attempts still owed a turn (attemptsLeft, this one
// included). It sizes the CLIENT's transport-level timeout (repackClient),
// never a context wrapped around the call — ctx itself always carries the
// real wall unchanged, so llamaclient's own seatwait retry loop (a 429/503
// answer retries on the CONTRACT's shared contention budget, not a
// per-attempt one) and the caller's wall-timeout classification
// (errors.Is(ctx.Err(), context.DeadlineExceeded), read after this call
// returns) both keep reading the SAME clock they always have. Before this, a
// client's static per-call timeout was the ONLY bound below the contract
// wall, so a slow first attempt could sit on its full allowance with two more
// attempts still due — a wall that had, say, 30 s left let attempt one alone
// burn all 30 rather than leaving room for the retry and the chat fallback.
// No deadline on ctx, or nothing left to divide by, returns the seat
// allowance unnarrowed — the pre-D-108 behaviour.
func repackAttemptDeadline(ctx context.Context, cfg config.Config, budget, attemptsLeft int) time.Duration {
	d := repackTimeout(cfg, budget)
	if attemptsLeft <= 0 {
		return d
	}
	dl, ok := ctx.Deadline()
	if !ok {
		return d
	}
	if remaining := time.Until(dl); remaining > 0 {
		if share := remaining / time.Duration(attemptsLeft); share < d {
			d = share
		}
	}
	return d
}

// boundText spells a re-pack attempt's transport bound for a failure note; 0 is
// the attempt that ran without one (the context owned its deadline).
func boundText(d time.Duration) string {
	if d <= 0 {
		return "no transport bound; the liveness monitor governs"
	}
	return "bound " + d.String()
}

// expectedRepackTokens is the size the structured re-pack of output is expected
// to come back at: the re-pack re-writes the answer as JSON, so about a token
// per three characters of it plus the object's own overhead, never more than the
// budget the completion may emit. It sizes the liveness allowance (PR-5: the
// answer at the seat's rate, not a flat 120 s), so it is the EXPECTED size, not
// the cap: the flat bound of a wedged engine stretches to the phase's allowance
// (ADR 0061), and an allowance sized to the cap would hold a dead seat for it.
func expectedRepackTokens(output string) int {
	n := len(output)/3 + 64
	if b := repackBudget(output); n > b {
		n = b
	}
	return n
}

// repackBudget sizes the structured re-pack's completion budget from the text
// it re-packs (0.115.10). The re-pack is an EXTRACTION over the loop's final
// answer, so its output is bounded by that answer: about a token per three
// characters of source plus JSON overhead, never below the historical 1,024
// and never above agentRepackMaxTokensCap. A fixed 1,024 was right for a
// one-line answer and wrong the moment 0.115.8 let a thinking seat finish a
// long one: a 22,865-char, seven-array extraction came back as a JSON prefix
// and was filed as "invalid json" (2026-09-10, both fleet seats).
func repackBudget(output string) int {
	b := len(output)/3 + 512
	if b < agentRepackMaxTokens {
		return agentRepackMaxTokens
	}
	if b > agentRepackMaxTokensCap {
		return agentRepackMaxTokensCap
	}
	return b
}

// repackViaChat is the grammar-free re-pack lane: a plain chat completion on
// the seat asking for ONLY a JSON object, field types spelled out in the
// prompt (a grammar would have enforced them; without one, "7" vs 7 is exactly
// the miss a type-annotated prompt prevents — measured on gpt-oss-20b). The
// answer is trimmed to its outermost {...} span before validation, because
// chat-route answers legitimately arrive fenced or prefixed where the native
// grammar route could not. client is repackStructured's hoisted chat-path
// client (register D-85/D-108) — seat-endpoint routing mirrored from the main
// client's construction (recordless.go): the pipeline's own client is pinned
// to the native completion path and cannot make this call.
//
// Returns the FAILURE itself (PR #366 correctness review, blocker: this used
// to report a bare ok=false on any failure — a transport failure, where the
// seat never answered, looked IDENTICAL to a validation failure, where it
// answered wrong — so when both grammar attempts had already failed on
// validation, repackStructured fell through to that STALE validation error
// instead of the chat fallback's own, real one). The caller classifies the
// returned error; repackViaChat makes no infrastructure/budget/abstention
// judgment of its own. The GenResult is whatever completion came back, usable or
// not (zero when none did), so the caller can count and record a failed attempt.
func (p *Pipeline) repackViaChat(ctx context.Context, client *llamaclient.Client, seat string, schema map[string]any, output string, budget int, clampNote string, noRepeat bool, correction string, extra ...llamaclient.GenOption) (json.RawMessage, llamaclient.GenResult, string, error) {
	props, _ := schema["properties"].(map[string]any)
	names := make([]string, 0, len(props))
	for name := range props {
		names = append(names, name)
	}
	sort.Strings(names)
	// Each field's type, and a list's item type, ride in the prompt. The old
	// instruction here ended "numbers unquoted, strings quoted", which a seat read
	// together with a field called `numbers` and answered bare JSON numbers for a
	// list of strings (register C-80).
	//
	// The chat prompt never carried "use empty values when a field is absent", but a TEXT that
	// is itself a JSON object is told so here too (agentrepackfidelity.go), and the bound the
	// schema puts on a list rides with the fields.
	source := newRepackSource(output)
	system := "You extract structured data from text. Output ONLY a JSON object — no prose, no code fences. "
	if rule := source.absentRule(); rule != emptyValuesRule {
		system += rule + " "
	}
	system += repackTypeRule
	notes := []string{limitsNote(schema), source.keysNote(), correction}
	if noRepeat {
		// An earlier attempt of this call looped: this one is told not to, before the
		// text (the caller also sends the frequency penalty in extra).
		notes = append(notes, repackNoRepeatNote)
	}
	user := repackUserPrompt("Extract these fields from the text as a JSON object", repackFieldList(names, props), notes, output)
	gres, gerr := client.Generate(ctx, llamaclient.GenRequest{Model: seat, System: system, User: user, MaxTokens: budget, Temperature: p.cfg.Temperature}, append([]llamaclient.GenOption{llamaclient.WithoutThinking()}, extra...)...)
	if gerr != nil {
		return nil, partialOf(gres, gerr), "", gerr
	}
	if gres.Truncated {
		return nil, gres, "", truncatedRepackErr("chat re-pack", budget, len(output), judgeCut(output, gres), clampNote, "")
	}
	content := outerObject(gres.Content)
	if verr := validator.Validate([]byte(content), schema); verr != nil {
		fixed, changed, ok := coerceToSchemaNoted([]byte(content), schema)
		if !ok {
			return nil, gres, "", verr
		}
		if loopWhy := degenerateList(fixed, output); loopWhy != "" {
			return nil, gres, "", errors.New("chat re-pack " + loopWhy)
		}
		if why := core.ListsEmptied(fixed, schema, output); why != "" {
			return nil, gres, "", errors.New("chat re-pack " + why)
		}
		return json.RawMessage(fixed), gres, coercedNote(changed), nil
	}
	if loopWhy := degenerateList([]byte(content), output); loopWhy != "" {
		return nil, gres, "", errors.New("chat re-pack " + loopWhy)
	}
	if why := core.ListsEmptied([]byte(content), schema, output); why != "" {
		return nil, gres, "", errors.New("chat re-pack " + why)
	}
	return json.RawMessage(content), gres, "", nil
}

// coerceToSchema repairs the failure shapes a grammar would have prevented and no
// prompt reliably does: scalar TYPE mismatches from a grammar-less seat — "7"
// where the schema wants a number, "true" where it wants a bool, and, the other
// way, a bare 7 where it wants the string "7" (register C-80: a research digest's
// `numbers` list holds strings, and the chat lane answered JSON numbers for it).
// It reads every property and every item of an array property, at EVERY depth along
// the schema's `properties` and `items` (F43: the grammar of a llama.cpp seat quotes
// a list of numbers or booleans wherever it sits, and this is what turns it back).
// Found live on the FreeToken gpt-oss seat (2026-08-27/28): the model answers
// correctly and quotes every scalar, so each typed contract abstained after a
// CORRECT answer.
// Coercion is deterministic and lossless — a value is converted only when the
// schema demands the type AND its text says the same thing in that type — and the
// result must re-validate in full before it counts. Anything beyond scalar
// re-typing (missing fields, wrong structure, null, an object where a scalar goes)
// still fails honestly.
//
// Numbers are decoded with UseNumber, so they stay the text the seat wrote: 12.50
// becomes the string "12.50", never "12.5", and a number nothing touched comes
// back with every digit (a float64 round trip rewrote 12345678901234567890).
func coerceToSchema(content []byte, schema map[string]any) ([]byte, bool) {
	fixed, _, ok := coerceToSchemaNoted(content, schema)
	return fixed, ok
}

// coerceToSchemaNoted is coerceToSchema that also names what it re-typed, one entry
// per field in name order ("id", or "numbers (3 items)" for a list), so the object a
// run delivers is never silently different from the one the seat wrote. A field below
// the top is named by its path: "meta.owner.id", and "rows[].scores (3 items)" for the
// scalar items of the lists inside every object of a list (the count is over all of
// them).
func coerceToSchemaNoted(content []byte, schema map[string]any) ([]byte, []string, bool) {
	dec := json.NewDecoder(bytes.NewReader(content))
	dec.UseNumber()
	var obj map[string]any
	if dec.Decode(&obj) != nil {
		return nil, nil, false
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, nil, false // trailing data: json.Unmarshal refused it, and so does this
	}
	props, ok := schema["properties"].(map[string]any)
	if !ok {
		return nil, nil, false
	}
	lg := &coerceLog{items: map[string]int{}}
	coerceProps(obj, props, "", lg)
	changed := lg.notes()
	if len(changed) == 0 {
		return nil, nil, false
	}
	fixed, merr := json.Marshal(obj)
	if merr != nil {
		return nil, nil, false
	}
	if validator.Validate(fixed, schema) != nil {
		return nil, nil, false
	}
	return fixed, changed, true
}

// coerceLog is what one coercion re-typed: the scalar fields by path, and the count of
// re-typed items per list path.
type coerceLog struct {
	scalars []string
	items   map[string]int
}

// notes is the log as the note entries, sorted: "id", "numbers (3 items)", "s (1 item)".
func (lg *coerceLog) notes() []string {
	out := append([]string(nil), lg.scalars...)
	for path, n := range lg.items {
		unit := "items"
		if n == 1 {
			unit = "item"
		}
		out = append(out, fmt.Sprintf("%s (%d %s)", path, n, unit))
	}
	sort.Strings(out)
	return out
}

// coerceProps re-types the properties of one decoded object along its schema's `properties`,
// in place. path is the object's own path ("" at the top).
func coerceProps(obj map[string]any, props map[string]any, path string, lg *coerceLog) {
	for name, raw := range props {
		spec, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		got, present := obj[name]
		if !present {
			continue
		}
		obj[name] = coerceValue(got, spec, joinCoercePath(path, name), lg)
	}
}

// coerceValue re-types one decoded value along its schema and returns it: a list is read item by
// item (a scalar item is re-typed to the items' type, and counted against the list's path; an
// object or list item is read along the items' schema, its own paths below "<path>[]"), an
// object is read along its `properties`, and a scalar is re-typed to the schema's type. A value
// the schema does not describe by its shape is returned as it came.
func coerceValue(v any, spec map[string]any, path string, lg *coerceLog) any {
	switch t := v.(type) {
	case []any:
		items, _ := spec["items"].(map[string]any)
		itemWant, _ := items["type"].(string)
		for i, el := range t {
			switch el.(type) {
			case []any, map[string]any:
				t[i] = coerceValue(el, items, path+"[]", lg)
			default:
				if nv, ok := coerceScalar(el, itemWant); ok {
					t[i] = nv
					lg.items[path]++
				}
			}
		}
		return t
	case map[string]any:
		if props, ok := spec["properties"].(map[string]any); ok {
			coerceProps(t, props, path, lg)
		}
		return t
	}
	want, _ := spec["type"].(string)
	if nv, ok := coerceScalar(v, want); ok {
		lg.scalars = append(lg.scalars, path)
		return nv
	}
	return v
}

func joinCoercePath(path, name string) string {
	if path == "" {
		return name
	}
	return path + "." + name
}

// coercedNote is what an attempt's record and the run's repack_note say when the
// object was re-typed to fit the schema.
func coercedNote(changed []string) string {
	return "coerced to the schema's types: " + strings.Join(changed, ", ")
}

// coerceScalar re-types ONE decoded value to the scalar type the schema names. ok
// is false when the value is not one of the shapes that converts without losing
// anything: a string holding a JSON number (for number/integer) or a bool (for
// boolean), or a number (a json.Number, the text as written) for a string.
func coerceScalar(v any, want string) (any, bool) {
	switch want {
	case "number", "integer":
		s, isStr := v.(string)
		if !isStr {
			return nil, false
		}
		var n json.Number
		if err := json.Unmarshal([]byte(strings.TrimSpace(s)), &n); err != nil {
			return nil, false
		}
		if _, ferr := n.Float64(); ferr != nil {
			return nil, false // 1e999: a number no float holds is not a number the validator can judge
		}
		return n, true
	case "boolean":
		s, isStr := v.(string)
		if !isStr {
			return nil, false
		}
		switch strings.ToLower(strings.TrimSpace(s)) {
		case "true":
			return true, true
		case "false":
			return false, true
		}
	case "string":
		if n, isNum := v.(json.Number); isNum {
			return n.String(), true
		}
	}
	return nil, false
}

const admissionPoll = 3 * time.Second

// seatLineAllowance / seatLineBeat: a run waiting in line at the seat cap
// publishes phase "admission" with this allowance at most every beat, and at
// once whenever the line moves (register C-60, 0.143.0). The wait may now last
// the run's wall, and a remote delegator keeps polling a job only while its
// last report is inside the published allowance: without the heartbeat it
// gave up a job the node still held in line, which then ran for nobody. A
// node that stops reporting is given up one allowance + grace later. Vars so
// a test can compress the beat.
var (
	seatLineAllowance = 30 * time.Second
	seatLineBeat      = 5 * time.Second
)

// seatLineHeartbeat is the tick AwaitSeatSlotReporting calls while this run
// waits in line: it reports to the run's registry record and to the fleet
// job's progress (core.ReportProgress), never as progress of the run itself.
func seatLineHeartbeat(ctx context.Context, act *gpuactivity.Handle) func(ahead int) {
	var last time.Time
	lastAhead := -1
	return func(ahead int) {
		now := time.Now()
		if ahead == lastAhead && now.Sub(last) < seatLineBeat {
			return
		}
		last, lastAhead = now, ahead
		act.OnAllowance("admission", seatLineAllowance)
		core.ReportProgress(ctx, core.LiveProgress{Phase: "admission", LastProgressMs: now.UnixMilli(), AllowanceMs: seatLineAllowance.Milliseconds()})
	}
}

func admissionBudget(sec int) time.Duration {
	switch {
	case sec < 0:
		return 0
	case sec == 0:
		// 300 s since 0.115.11 (was 120): the budget now also covers the seat's
		// own cold load (warmSeat), and a vLLM seat takes 125–250 s to load
		// plus a Triton JIT on its first completion. The number lives in core
		// because the DELEGATOR must allow for this window too (register
		// D-116) and cannot import this package.
		return time.Duration(core.AgentAdmissionSecDefault) * time.Second
	}
	return time.Duration(sec) * time.Second
}

// cordonWait is the time a run spent at the cordon, counted only when it
// actually waited: an ungated pass takes nanoseconds, and stamping those as
// admission time reported a wait that never happened and shaved the warm-up's
// budget below its one-poll floor (CI, 2026-09-14 — the Windows clock had hidden it).
func cordonWait(since time.Time) time.Duration {
	if w := time.Since(since); w >= time.Millisecond {
		return w
	}
	return 0
}

// AdmissionBudget is admissionBudget for the other run launchers (the MCP
// agent_run door), so every door holds at the cordon for the same window.
func AdmissionBudget(sec int) time.Duration { return admissionBudget(sec) }

// WarmSeat is warmSeat for the other run launchers (the MCP agent_run door), so
// no door loads a cold seat inside its wall or probes its window before it is up.
func WarmSeat(ctx context.Context, endpoint, seat string, budget time.Duration) (time.Duration, string, bool) {
	return warmSeat(ctx, endpoint, seat, budget)
}

// WarmSeatOutcome is warmSeatOutcome for the other run launchers: WarmSeat's answer plus whether the
// warm-up CONFIRMED the seat loaded, which is what lets the window probe take one short read after the
// admission budget is spent (ADR 0106).
func WarmSeatOutcome(ctx context.Context, endpoint, seat string, budget time.Duration) (time.Duration, string, bool, bool) {
	return warmSeatOutcome(ctx, endpoint, seat, budget)
}

// AwaitSeatAdmission is awaitSeatAdmission for the other run launchers (the MCP
// agent_run door). Both doors drive the same loop on the same seat behind the
// same llama-swap, so both must wait out another session's swap the same way —
// and this one had no pre-flight at all (register S-25): an agent_run that
// arrived mid-swap spent its wall inside llama-swap's silent queue, which is the
// exact failure ADR 0032 removed from the delegation door in 2026-09-02.
func AwaitSeatAdmission(ctx context.Context, endpoint, seat string, budget time.Duration) (time.Duration, string) {
	return awaitSeatAdmission(ctx, endpoint, seat, budget)
}

// seatMatcher answers "is this GET /running row MY seat?" for a seat that may be
// bound by an ALIAS.
//
// llama-swap's /running names models by their CANONICAL id only, while the
// harness binds agent seats by alias on the reference deployment (`agent-pool` ->
// `qwen3.8-27b-vllm`, `offload-e4b` -> `gemma-4-e4b`). A reader that matches
// /running by the bound name therefore never finds its own seat: the admission
// pre-flight's "my seat is already ready" fast path was dead on every alias-bound
// box, and a READY seat slept the entire admission budget whenever any OTHER
// model happened to be mid-swap. 406 delegation-log rows carry the symptom in so
// many words — "/running lists the seat under another id". internal/seatload
// fixed exactly this for the drain (register C-11); this is the same resolution,
// through the same swapclient.Roster.Canonical, applied to the second reader.
//
// The roster read is LAZY and happens at most once: a caller asks for it only
// when the bare name matched nothing and the answer would otherwise be "wait", so
// a seat bound by its own id pays no extra round trip. A roster that cannot be
// read leaves the bare name in place — the pre-fix behaviour, never a refusal.
type seatMatcher struct {
	endpoint string
	names    []string
	// resolved latches on a SUCCESSFUL roster read only. Latching it on the
	// attempt disabled the alias match for the rest of the wait after ONE
	// transient error — and the moment the alias match matters is a box
	// contended enough for another model to be mid-swap, which is exactly the
	// moment that read times out or 500s. The seat then burned the whole
	// admission budget for a swap it had no stake in: S-08's own symptom,
	// intermittent and silent (blocker, review round 1).
	resolved bool
	// note is the FIRST resolution failure, carried to admission_note. A probe
	// that failed silently is the defect class this change exists to remove, so
	// this one does not get to be the exception.
	note string
}

func newSeatMatcher(endpoint, seat string) *seatMatcher {
	return &seatMatcher{endpoint: endpoint, names: []string{seat}}
}

// matches reports whether a /running row's model id is this seat under any name
// resolved so far.
func (m *seatMatcher) matches(id string) bool {
	for _, n := range m.names {
		if strings.EqualFold(id, n) {
			return true
		}
	}
	return false
}

// resolve reads the roster once and adds the canonical id this seat's name is an
// alias of. It reports whether it learned a NEW name — i.e. whether re-scanning
// rows already in hand can change the answer.
func (m *seatMatcher) resolve(ctx context.Context) bool {
	if m.resolved {
		return false
	}
	roster, err := swapclient.FetchRoster(ctx, m.endpoint, admissionPoll)
	if err != nil {
		// NOT latched: the caller polls again inside the same admission budget,
		// and the next read may well answer. Reported once — repeating it every
		// poll would bury the rest of admission_note.
		if m.note == "" {
			m.note = "seat alias resolution failed (proceeding with the bound name): " + err.Error()
			log.Printf("agent task: seat alias resolution (%s) failed (proceeding with the bound name): %v", m.names[0], err)
		}
		return false
	}
	m.resolved = true
	id, ok := roster.Canonical(m.names[0])
	if !ok || strings.EqualFold(id, m.names[0]) {
		return false
	}
	m.names = append(m.names, id)
	return true
}

// canonical is the model id the seat's name resolved to: the id the roster gave when the name is an alias, the name itself
// when the roster lists it as an id, and "" while no roster read has succeeded.
func (m *seatMatcher) canonical() string {
	if !m.resolved {
		return ""
	}
	return m.names[len(m.names)-1]
}

// joinAdmissionNotes concatenates admission findings with "; ", dropping empties
// — the same shape the caller uses to fold the pre-flight's note into the
// warm-up's, so one admission_note can carry every step that had something to
// say without any of them overwriting another.
func joinAdmissionNotes(notes ...string) string {
	kept := notes[:0:0]
	for _, n := range notes {
		if strings.TrimSpace(n) != "" {
			kept = append(kept, n)
		}
	}
	return strings.Join(kept, "; ")
}

// warmSeat loads an ABSENT seat outside the wall (D-64). One GET through
// llama-swap's per-model passthrough (`/upstream/<seat>/v1/models`, the same
// route ProbeServedWindow uses) makes llama-swap swap the seat in and answers
// only once its health check passes; the call is bounded by `budget` (the
// /running probes around it carry their own admissionPoll timeout each, so
// the wall-clock spent can exceed the budget by up to two poll intervals).
// Then /running is polled (two extra polls at most) until the seat reads ready.
// Returns the time spent, a note when residency could not be settled — a probe
// failure, a spent budget — so the wire says "the gate could not tell" rather
// than "nothing was loading", and whether a load was ATTEMPTED at all.
//
// That third answer cannot be derived from the first two. A sub-tick load
// measures 0 (Windows CI, and any warm passthrough), so `spent > 0` misses real
// loads; and since W-08 a note is also returned by exits that warmed NOTHING, so
// `note != ""` over-reports them. The coherence probe (D-118) keys on exactly
// "was this seat loaded for this run", and it now gets that fact directly.
// A seat that is already ready costs one /running probe and returns (0, "", false).
func warmSeat(ctx context.Context, endpoint, seat string, budget time.Duration) (time.Duration, string, bool) {
	spent, note, attempted, _ := warmSeatWith(ctx, endpoint, seat, budget, nil)
	return spent, note, attempted
}

// warmSeatOutcome is warmSeat with a fourth answer: the seat is CONFIRMED loaded,
// because the passthrough answered 200 or /running listed the seat ready
// afterwards. A load that was attempted and failed (the request errored, the
// budget ran out under a load still in progress) is attempted but not loaded, and
// what it spent is the cost of a failed start, not a measurement of a cold load:
// recording it taught the store a 3 s "cold load" for every failed start of an
// 18-minute outage (register C-66). A warm request llama-swap answered with a
// non-200 while the seat never read ready loaded nothing at all and is not even
// attempted (register C-76).
func warmSeatOutcome(ctx context.Context, endpoint, seat string, budget time.Duration) (time.Duration, string, bool, bool) {
	return warmSeatWith(ctx, endpoint, seat, budget, nil)
}

// warmStatus is what a warm-up learned beyond warmSeat's three answers. Refused
// is the HTTP status of a passthrough refusal that is POSITIVE evidence the seat's
// process did not start (warmStartFailed); 0 = there was none, whatever else the
// warm-up answered.
type warmStatus struct{ Refused int }

// residency is what one read of llama-swap's /running says about a seat.
type residency struct {
	ready bool   // the seat's own row reads ready
	state string // the state of the seat's own row when it is not ready ("" = no row)
	busy  string // "<id>:<state>" of a row for ANOTHER model that is mid-swap ("" = none)
	// others is the other models listed ready, sorted, on one line: what the seat's cold-load measurement compares between
	// the start and the end of a load (seatmeasure.go).
	others string
}

// warmBodyMax bounds the part of a refused warm request's body that is read.
const warmBodyMax = 4 << 10

// warmStartFailed decides whether a warm request refused with a server error is
// POSITIVE evidence that the seat's process did not start, so a run may defer at
// once instead of spending its wall on it. It is not when llama-swap says the seat
// is busy or on its way (seatwait.Retryable: 429, 503 "process is not ready", a
// 500 of its own, a health check that timed out, an empty 502 — the answers of a
// seat PEERS hold), when the seat's own row reads starting or stopping, when
// another model is mid-swap (this request may have been aborted by a newer one),
// or when /running could not be read. A busy card is a place in line, never a
// reason to refuse. whyNot names what stopped it.
func warmStartFailed(status int, body string, res residency, readErr error) (failed bool, whyNot string) {
	switch {
	case status < 500:
		return false, "the refusal is not a server error"
	case readErr != nil:
		return false, "/running could not be read, so the seat's state is unknown: " + readErr.Error()
	case res.ready:
		return false, "the seat reads ready"
	case res.state == "starting" || res.state == "stopping":
		return false, fmt.Sprintf("the seat's own row reads %s: a load is in flight", res.state)
	case res.busy != "":
		return false, res.busy + " is mid-swap: the seat may be queued behind it"
	case strings.Contains(strings.ToLower(body), seatwait.DeathMarker):
		return true, ""
	case seatwait.Retryable(status, body):
		return false, "llama-swap answered a busy shape: peers hold the seat"
	}
	return true, ""
}

// warmSeatWith is warmSeatOutcome that also reports the refusal it met (st may be
// nil). A caller that passes st is told when a 5xx refusal is positive evidence the
// seat failed to START (warmStartFailed) and decides what to do about it
// (runAgentTask defers when the box asks for it); a refusal that is not such
// evidence, and a caller that passes nil, keep proceeding into the wall with the
// note, as before.
func warmSeatWith(ctx context.Context, endpoint, seat string, budget time.Duration, st *warmStatus) (time.Duration, string, bool, bool) {
	// A cold load this call starts is measured for what it costs the host (seatmeasure.go): the one place both contract
	// doors and the kv-slot rewarm load the seat through. The measurement never changes what the warm-up answers.
	var meas seatLoadMeter
	spent, note, attempted, loaded := warmSeatMeasured(ctx, endpoint, seat, budget, st, &meas)
	if attempted && !loaded {
		// The warm request went out and the budget ended before the seat was ready: the load goes on inside the wall, and
		// on the reference box it usually does (loads of 281 to 399 s against a 300 s admission budget). The measurement
		// follows it to ready instead of dropping every such load.
		meas.endWhenReady(endpoint, seat)
	} else {
		meas.end(attempted && loaded)
	}
	return spent, note, attempted, loaded
}

// warmSeatMeasured is the body of warmSeatWith. meas.begin is called just before the warm request, and only when the seat had no
// row in /running and no other model was mid-swap: a load this call would start, not one already in flight and not a seat already
// loaded. The measurement is handed the looks at /running this function makes anyway and makes no request of its own here.
func warmSeatMeasured(ctx context.Context, endpoint, seat string, budget time.Duration, st *warmStatus, meas *seatLoadMeter) (time.Duration, string, bool, bool) {
	if strings.TrimSpace(endpoint) == "" {
		return 0, "", false, false // no endpoint to warm against: the gate is off by construction
	}
	if budget < admissionPoll {
		if budget <= 0 {
			return 0, "", false, false // the admission gate is off (agent_admission_wait_sec −1)
		}
		// Admission spent the budget before the warm-up got a turn. Proceeding
		// into the wall is right; doing it SILENTLY is what left admission_note
		// empty on a seat that may still be cold, so the wire read "nothing was
		// loading" where the truth was "nobody looked" (register S-24).
		return 0, fmt.Sprintf("no admission budget left for the warm-up (%.0fs, under one poll interval): a cold seat will load inside the wall", budget.Seconds()), false, false
	}
	sc, err := swapclient.New(endpoint, admissionPoll)
	if err != nil {
		return 0, "warm-up has no swap client (proceeding): " + err.Error(), false, false
	}
	// The seat may be listed under its CANONICAL id while the contract names an
	// alias; seatMatcher resolves that, and only when the bare name missed.
	m := newSeatMatcher(endpoint, seat)
	// look reads /running once: is the seat ready, what state is its own row in and
	// is another model mid-swap. The alias is resolved only when the bare name
	// missed.
	look := func() (residency, error) {
		rows, rerr := sc.Running(ctx)
		if rerr != nil {
			return residency{}, rerr
		}
		read := func() residency {
			var res residency
			var others []string
			for _, r := range rows {
				switch {
				case m.matches(r.ID):
					if r.State == "ready" {
						res.ready = true
					} else if res.state == "" {
						res.state = r.State
					}
				case r.State != "ready" && res.busy == "":
					res.busy = r.ID + ":" + r.State
				case r.State == "ready":
					others = append(others, r.ID)
				}
			}
			sort.Strings(others)
			res.others = strings.Join(others, " ")
			return res
		}
		res := read()
		if !res.ready && m.resolve(ctx) {
			res = read()
		}
		return res, nil
	}
	res0, rerr := look()
	if rerr != nil || res0.ready {
		if rerr != nil {
			// "Could not read" is not "is ready", and it was reported as
			// neither. A seat whose residency is unknown proceeds into the wall
			// possibly cold, and the wire has to say so (register S-24).
			return 0, "warm-up could not read /running (proceeding; the seat may still be cold): " + rerr.Error(), false, false
		}
		return 0, m.note, false, false // already resident: nothing to warm; only an alias-probe failure, if any, to report
	}
	// A load this call would start: no row for the seat and no other model mid-swap. The measurement itself begins further
	// down, after the wait for the card, so nothing that happens during that wait is in its baseline.
	coldStart := res0.state == "" && res0.busy == ""
	start := time.Now()
	b := swapclient.BaseURL(endpoint)
	if b == "" {
		return 0, joinAdmissionNotes(m.note, "warm-up could not resolve a llama-swap root from the endpoint (proceeding; the seat may still be cold)"), false, false
	}
	wctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	// The warm-up is a deliberate LOAD, so it passes the GPU-lease fence first
	// (2026-09-22): a render or an exclusive hold taken after this run's cordon
	// must not get the seat loaded onto its cards. It waits for the card inside
	// the warm-up budget; still fenced at the end, it warms nothing, says so,
	// and the served-window probe — the next gated step — defers the run.
	wu, ferr := modelaffinity.AwaitUpstream(wctx, endpoint, seat, "/v1/models", start.Add(budget))
	if ferr != nil {
		if modelaffinity.IsLeaseRefusal(ferr) {
			return time.Since(start), joinAdmissionNotes(m.note, "warm-up held behind the GPU lease (nothing loaded onto the held card): "+ferr.Error()), false, false
		}
		return 0, joinAdmissionNotes(m.note, "warm-up could not build its request (proceeding; the seat may still be cold): "+ferr.Error()), false, false
	}
	req, rerr := http.NewRequestWithContext(wctx, http.MethodGet, wu, nil)
	if rerr != nil {
		return 0, joinAdmissionNotes(m.note, "warm-up request could not be built (proceeding; the seat may still be cold): "+rerr.Error()), false, false
	}
	// Measured only when the request goes out within one poll of the look it rests on: a call the lease fence held longer saw a
	// host and a /running list that are no longer the ones the load starts from.
	if coldStart && time.Since(start) < admissionPoll {
		meas.begin(seat, m.canonical(), res0.others)
	}
	resp, derr := warmClient.Do(req)
	if derr != nil {
		spent := time.Since(start)
		if wctx.Err() != nil && ctx.Err() == nil {
			return spent, joinAdmissionNotes(m.note, fmt.Sprintf("cold load exceeded the admission budget after %.0fs (proceeding into the wall)", spent.Seconds())), true, false
		}
		return spent, joinAdmissionNotes(m.note, "warm request failed (proceeding): "+derr.Error()), true, false
	}
	// The answer's own words tell a busy seat from a dead one (warmStartFailed):
	// keep the start of the body, and drain the rest for connection reuse.
	body, _ := io.ReadAll(io.LimitReader(resp.Body, warmBodyMax))
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
	resp.Body.Close()
	// The swap answered. A 200 IS the confirmation: llama-swap proxies only
	// after the upstream's health check passed. /running is read once more
	// for the note, but a seat listed under another id — the seat name is an
	// ALIAS on the reference boxes (`agent-pool` → `qwen3.8-27b-vllm`), and
	// /running carries the real id — is loaded all the same (0.115.17; the
	// 0.115.15 acceptance run reported "never listed" on a 187 s cold load
	// that had plainly succeeded).
	if resp.StatusCode == http.StatusOK {
		res, rerr := look()
		if rerr == nil {
			meas.saw(res)
		}
		if rerr == nil && res.ready {
			return time.Since(start), joinAdmissionNotes(m.note, fmt.Sprintf("cold load %.0fs outside the wall", time.Since(start).Seconds())), true, true
		}
		return time.Since(start), joinAdmissionNotes(m.note, fmt.Sprintf("cold load %.0fs outside the wall (passthrough answered 200; /running lists the seat under another id)", time.Since(start).Seconds())), true, true
	}
	// A non-200 passthrough answer (404: llama-swap does not know the name)
	// confirms nothing; two polls one interval apart, then say so and go. The last
	// read is kept: it is what a 5xx is judged against.
	var last residency
	var lastErr error
	for i := 0; i < 2; i++ {
		res, rerr := look()
		if rerr == nil {
			meas.saw(res)
		}
		if rerr == nil && res.ready {
			return time.Since(start), joinAdmissionNotes(m.note, fmt.Sprintf("cold load %.0fs outside the wall", time.Since(start).Seconds())), true, true
		}
		last, lastErr = res, rerr
		// The second poll waits one interval, but only inside what is left of
		// the budget — the confirmation must not outspend the gate it serves.
		if i == 0 && time.Since(start)+admissionPoll <= budget {
			if serr := seatwait.Sleep(ctx, admissionPoll); serr != nil {
				return time.Since(start), joinAdmissionNotes(m.note, serr.Error()), true, false
			}
		} else if i == 0 {
			break
		}
	}
	// Nothing was loaded: an answer that is not 200 and a seat that never reads
	// ready is not a warm-up that happened, and reporting it as one (attempted)
	// told the coherence probe and the cold-load bookkeeping that a load had run
	// for this contract — recording a cold load of a few seconds against the seat.
	note := fmt.Sprintf("warm request answered HTTP %d after %.0fs but /running never listed %s ready", resp.StatusCode, time.Since(start).Seconds(), seat)
	if st != nil && resp.StatusCode >= 500 {
		// A server error and a seat that never came up is a seat whose process did
		// not start (a vLLM engine that exits at start is llama-swap's 500 "upstream
		// command exited prematurely") — but only when nothing says otherwise: a busy
		// answer, a row that reads starting, another model mid-swap and an unreadable
		// /running are all a place in line (warmStartFailed). The caller decides
		// what to do with the evidence.
		if failed, why := warmStartFailed(resp.StatusCode, string(body), last, lastErr); failed {
			st.Refused = resp.StatusCode
			note += ": the seat's process did not start"
		} else {
			note += " (proceeding: " + why + ")"
		}
	} else {
		note += " (proceeding)"
	}
	return time.Since(start), joinAdmissionNotes(m.note, note), false, false
}

// logSeatDown says, once per run, what the run's seat did to it: a recovery leaves
// no other trace than two wire numbers, and a seat that could not be read from here
// silently got no seat-down handling at all.
func logSeatDown(seat string, recoveries int, live *agent.Monitor) {
	if live == nil {
		return
	}
	if recoveries > 0 || live.SeatDownTotal() > 0 {
		log.Printf("agent task: seat %s went down under the run: %d recovery(ies), %.0fs waited for the seat", seat, recoveries, live.SeatDownTotal().Seconds())
	}
	if n, err := live.SeatReadFailures(); n > 0 {
		log.Printf("agent task: seat %s could not be read %d time(s) while the run judged a failure (last: %v): a dead seat would have read as an ordinary error", seat, n, err)
	}
}

// timedTheSeatsOwnRates reports whether what a run measured — its decode rate and
// its prefill samples — is the seat's own. It is not when the run's requests spent
// time queued behind siblings in the busy hold (ADR 0061), or when the run waited
// out a seat going down (ADR 0066): the re-issued call is the request that waits
// out llama-swap's load, and a call made just before an outage may already have
// been running on a degrading engine. The cold load is measured apart and kept.
func timedTheSeatsOwnRates(contended bool, seatRecoveries int, waitedOnDownSeat time.Duration) bool {
	return !contended && seatRecoveries == 0 && waitedOnDownSeat <= 0
}

// warmClient carries no timeout of its own: warmSeat bounds the request by
// context, and a cold vLLM load is minutes, not the seconds a transport
// timeout is sized for.
var warmClient = &http.Client{}

// awaitSeatAdmission polls llama-swap's GET /running until `seat` is ready,
// or nothing on the endpoint is mid-swap (an absent seat then loads on
// demand — the normal cold path, charged to the wall as today), or the
// budget is spent. Any non-"ready" state counts as busy: llama-swap's
// vocabulary is stopped|starting|ready|stopping|shutdown and a row in any of
// the transitional ones means the GPU is being re-arranged. A probe failure
// proceeds (fail-open, logged): the loop's first chat call surfaces the real
// transport error with far more detail.
func awaitSeatAdmission(ctx context.Context, endpoint, seat string, budget time.Duration) (time.Duration, string) {
	waited, note, _, _, _ := awaitSeatAdmissionLoad(ctx, endpoint, seat, budget)
	return waited, note
}

// awaitSeatAdmissionLoad is awaitSeatAdmission that also says what the poll saw
// of THIS seat's own load (ADR 0066, register C-66): loadSeen is when a poll first
// found the seat's own row `starting` (zero = never), and ready is whether it
// returned because the seat's own row read ready. A run that waited out a load
// here — someone else's request started it — measured part of that load, and the
// caller records it from loadSeen; before, the wait was admission time and
// nothing else, so a seat that other requests always loaded first never fed the
// store's cold-load figure at all.
//
// absent is whether the last reading ESTABLISHED that the seat has no row in
// /running under any of its names: /running listed nothing, or it listed other
// models and the seat's name resolved against the roster and still matched none.
// It is false whenever that could not be told (no reading taken, a probe that
// failed, an alias the roster would not resolve), and false for a seat whose row
// is there in any state. A door that refuses a load it would START asks absent,
// never !ready: "not seen ready" is also what a loaded seat listed under its
// canonical id read as, and the host-RAM gate then judged a loaded seat's whole
// footprint a second time, against a commit charge that already held it.
func awaitSeatAdmissionLoad(ctx context.Context, endpoint, seat string, budget time.Duration) (waited time.Duration, note string, loadSeen time.Time, ready, absent bool) {
	if budget <= 0 || strings.TrimSpace(endpoint) == "" {
		return 0, "", time.Time{}, false, false
	}
	sc, err := swapclient.New(endpoint, admissionPoll)
	if err != nil {
		return 0, "no swap client (proceeding): " + err.Error(), time.Time{}, false, false
	}
	// The seat's own /running row may be listed under the CANONICAL id while the
	// contract names an alias; seatMatcher resolves that, lazily.
	m := newSeatMatcher(endpoint, seat)
	// waited counts the SLEEPS and the FAILED alias-resolution round-trips, never
	// the /running probe itself nor a resolution that answered: an immediate
	// admission reports zero, which is what "nothing was swapping" must read as on
	// the wire. A failed resolution is charged because a roster that TIMES OUT
	// (3 s, admissionPoll) on every poll would otherwise let this loop run twice
	// its budget in wall-clock time while reporting the budget exactly (reviewer
	// finding on the S-08 retry).
	for {
		rows, rerr := sc.Running(ctx)
		if rerr != nil {
			return waited, "running probe failed (proceeding): " + rerr.Error(), loadSeen, false, false
		}
		mine, listed, busy := false, false, ""
		seeStarting := func() {
			for _, r := range rows {
				if m.matches(r.ID) && r.State == "starting" && loadSeen.IsZero() {
					loadSeen = time.Now() // this seat's own load, first sighting
				}
			}
		}
		scan := func() {
			for _, r := range rows {
				if m.matches(r.ID) {
					listed = true
					if r.State == "ready" {
						mine = true
					}
				}
			}
		}
		for _, r := range rows {
			if r.State != "ready" {
				busy = r.ID + ":" + r.State
			}
		}
		scan()
		seeStarting()
		// Resolve the alias whenever the seat's own row was not found under its
		// bound name and /running lists anything at all: any row there may be this
		// seat under its canonical id. Two verdicts turn on it. With another model
		// mid-swap, a READY alias-bound seat used to wait the whole budget for a swap
		// it had no stake in (register S-08). With nothing mid-swap it was admitted
		// at once but reported not ready, and the cold-load host-RAM gate refused a
		// seat that was already loaded (79 of the 345 such refusals of 2026-11-19..21
		// on the reference box fell inside a window its serving log shows it ready).
		// An empty /running needs no roster: no name could match a row.
		if !listed && len(rows) > 0 {
			resolveStart := time.Now()
			resolved := m.resolve(ctx)
			if !resolved && m.note != "" {
				// A FAILED resolution is charged (a roster that times out costs
				// admissionPoll per poll); a successful one is part of an
				// immediate admission and stays at the zero the wire promises.
				waited += time.Since(resolveStart)
			}
			if resolved {
				scan()
				seeStarting() // the seat listed under its canonical id, now that the alias resolves
			}
		}
		// No row under any name, and that is known: nothing was listed, or the
		// roster answered (whether or not it taught a second name).
		gone := !listed && (len(rows) == 0 || m.resolved)
		// The seat this contract needs is up: another model's swap is not this
		// contract's business, and waiting it out is wall spent on somebody
		// else's load. Every exit below carries the matcher's note, so an alias
		// probe that failed is reported whatever verdict this poll reaches.
		if mine || busy == "" {
			return waited, m.note, loadSeen, mine, gone
		}
		if waited+admissionPoll > budget {
			return waited, joinAdmissionNotes(m.note, "budget spent while "+busy+" (proceeding into the wall)"), loadSeen, false, gone
		}
		if serr := seatwait.Sleep(ctx, admissionPoll); serr != nil {
			return waited, joinAdmissionNotes(m.note, serr.Error()), loadSeen, false, gone
		}
		waited += admissionPoll
	}
}

// contendedReason renders the "seat contended:" defer reason when the
// contract's seatwait budget saw at least one busy answer. The prefix is the
// ledger/audit grep key; the fix it points at is CAPACITY (llama-swap
// concurrencyLimit / --parallel), never a box.
//
// The wording follows the STATUS (ADR 0066). Only a 429 is contention — llama-
// swap's concurrency limit: peers hold the seat's slots. A 5xx is llama-swap
// failing to serve the seat (a start that failed, a health check that timed out,
// an engine that died); telling the operator to "raise concurrencyLimit" for it
// sent the 2026-09-29 outage's readers to the wrong knob for 23 minutes. It
// keeps its own prefix, "seat not serving:", so the ledger grep for contention
// no longer counts a dead seat.
func contendedReason(seat string, b *seatwait.Budget) (string, bool) {
	if b == nil || b.LastStatus() == 0 {
		return "", false
	}
	if b.LastStatus() != http.StatusTooManyRequests {
		return fmt.Sprintf(core.SeatNotServingReason+"llama-swap answered HTTP %d for %s on %d attempt(s), waited %.0fs in total (its engine was starting, had crashed or failed its health check — this is not contention: raising concurrencyLimit will not help)",
			b.LastStatus(), seat, b.Attempts(), b.Spent().Seconds()), true
	}
	return fmt.Sprintf("seat contended: %s answered HTTP %d on %d attempt(s), waited %.0fs in total (peers hold its slots — raise concurrencyLimit or retry)",
		seat, b.LastStatus(), b.Attempts(), b.Spent().Seconds()), true
}

// genErrIsTransport reports whether a Generate error means the SEAT COULD NOT
// BE REACHED (or was never what answered), as opposed to reached-and-unusable.
// What qualifies:
//
//   - the transport's own *url.Error / net.Error — dial refused, TLS, a reset
//     before the response headers;
//   - a 5xx — a server saying it is in trouble;
//   - a 429 / 503 "process is not ready" / 500 src=llama-swap — llama-swap
//     saying PEERS HOLD THE SEAT (verified against its scheduler source
//     2026-09-02: 429 = reserved requests ≥ concurrencyLimit; swaps queue
//     silently; a health-check timeout is a 500 from llama-swap itself). By
//     the time one reaches here, seatwait has already waited its budget on the
//     same seat, so the honest reading is "not reachable IN TIME" — transport;
//   - a *llamaclient.BodyError — a 200 whose body could not be read or parsed.
//     A non-JSON body from something claiming to be llama-server means SOMETHING
//     ELSE ANSWERED (a proxy, a captive portal), and a body that stops mid-read
//     is a connection that died AFTER Do() succeeded, so no *url.Error and no
//     net.Error is in the chain to catch it. Both were previously filed as "an
//     unparseable body is a protocol mismatch" and came back as abstentions at
//     exit 0 — the fleet-side silent failure this classifier exists to prevent.
//
// Everything else is deliberately NOT transport, because the SEAT answered: a
// non-429 4xx is it refusing THIS request (context length exceeded, an
// uncompilable grammar — fix the contract, not the box), and a 200 with zero
// choices is a model that produced nothing.
//
// A CANCELLATION is not transport either. It arrives wrapped in a *url.Error
// like any dial failure, but nothing on this box failed — the caller went away
// — and the caller (runAgentTask) has its own arm for it.
// seatBusyExhausted reports a 429 that came back AFTER the contract's
// busy-seat budget (seatwait) was spent: the seat is alive but not reachable
// for this contract any more, and no further re-pack attempt can change that.
// Until 0.130.x the wall cut this wait and the contention arm filed it; under
// liveness (0.131.0) the budget decides, and the 429 is the LAST attempt by
// construction so the verdict stays the transport one.
func seatBusyExhausted(err error) bool {
	var se *llamaclient.StatusError
	return errors.As(err, &se) && se.StatusCode == http.StatusTooManyRequests
}

func genErrIsTransport(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) {
		return false
	}
	var se *llamaclient.StatusError
	if errors.As(err, &se) {
		return se.StatusCode >= 500 || se.StatusCode == http.StatusTooManyRequests
	}
	var be *llamaclient.BodyError
	if errors.As(err, &be) {
		return true
	}
	// Defense for any path that surfaces a decode/read failure unwrapped: the
	// two shapes a broken body produces, recognized on their own.
	var syn *json.SyntaxError
	if errors.As(err, &syn) || errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	var uerr *url.Error
	if errors.As(err, &uerr) {
		return true
	}
	var nerr net.Error
	return errors.As(err, &nerr)
}

// selfCutoff reports whether err is a re-pack attempt's OWN per-attempt bound
// (repackAttemptDeadline, register D-108) cutting the request short — never
// evidence the seat is unreachable, the same distinction genErrIsTransport
// already draws for a canceled parent (PR #366 correctness review, S-22/W-16
// carried one arm further): a client.Timeout firing on a request THIS BOX
// deliberately narrowed looks identical, on the wire, to a real ctx deadline
// firing — both surface as a *url.Error whose Timeout() is true, or wrap
// context.DeadlineExceeded — while a dial-refused or connection-reset error
// has NEITHER shape. A TIMEOUT is always "we gave up waiting" (our own
// patience, a budget decision), never direct proof the box is broken; only a
// definitive refusal (a 5xx, a reset, a dial failure) is that.
func selfCutoff(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var uerr *url.Error
	if errors.As(err, &uerr) {
		return uerr.Timeout()
	}
	return false
}

// repackCutoffErr marks a re-pack error whose decisive (LAST-run) attempt was
// ended by the re-pack's own per-attempt bound rather than by the seat or a
// canceled caller (register D-108, PR #366 correctness review). Filing this
// as infrastructure — "the seat could not be reached" — recreates, one arm
// over, the exact defect this PR already fixes for a canceled parent context
// (S-22/W-16): the box did nothing wrong, this box's own narrowed clock ran
// out. The caller reads it with errors.As and defers budget.
type repackCutoffErr struct {
	msg string
	raw error
}

func (c *repackCutoffErr) Error() string { return c.msg }
func (c *repackCutoffErr) Unwrap() error { return c.raw }

// asRepackCutoff reports whether err (or anything it wraps) is a
// *repackCutoffErr, and returns it.
func asRepackCutoff(err error) (*repackCutoffErr, bool) {
	var c *repackCutoffErr
	ok := errors.As(err, &c)
	return c, ok
}

// groundedContract reports whether the contract carries context documents — the
// shape whose answer lives in the attached file rather than in tool calls.
func groundedContract(c core.AgentContract) bool {
	for _, d := range c.Context {
		if len(d.Text) > 0 {
			return true
		}
	}
	return false
}

// setupActionsFor is the replay list a run on THIS box gets: the node's seeded
// context reads first (agent_seed_context_reads — one read_file per context
// doc, the names the node itself materializes), then the contract's own
// setup_actions, the whole list clamped to core.AgentSetupActionsMax — the
// "up to eight" every door documents is a property of the RUN, not of each
// source (review finding 2026-09-07: seed 8 + contract 8 was a silent 16).
// Seeded reads come first so a contract's own actions see the documents
// already in the transcript; past the cap the contract's tail is dropped (the
// trace shows exactly what replayed). nil when neither applies, which the loop treats as
// "no replay" — byte-identical to the pre-key loop.
func setupActionsFor(cfg config.Config, contract core.AgentContract) []core.AgentSetupAction {
	var out []core.AgentSetupAction
	if cfg.AgentSeedContextReads {
		out = append(out, core.SeedContextReads(contract.Context)...)
	}
	out = append(out, contract.SetupActions...)
	if len(out) > core.AgentSetupActionsMax {
		out = out[:core.AgentSetupActionsMax]
	}
	return out
}

// thinkingFor resolves the planner think-block policy for one run: the
// contract's own `thinking` wins, then this box's `agent_thinking`, then auto.
// Both values were validated at their doors (contract decode, config load),
// so the string is passed through; agent.Build re-parses and refuses by name.
func thinkingFor(cfg config.Config, contract core.AgentContract) string {
	if t := strings.TrimSpace(contract.Thinking); t != "" {
		return t
	}
	return strings.TrimSpace(cfg.AgentThinking)
}

// CallsFromLoop projects the loop's per-completion records onto the wire
// (core.AgentCallRecord). nil in, nil out.
func CallsFromLoop(calls []agent.CallRecord) []core.AgentCallRecord {
	if len(calls) == 0 {
		return nil
	}
	out := make([]core.AgentCallRecord, 0, len(calls))
	for _, c := range calls {
		out = append(out, core.AgentCallRecord{
			Step: c.Step, MaxTokens: c.MaxTokens, FinishReason: c.FinishReason,
			CompletionTokens: c.CompletionTokens, ReasoningTokens: c.ReasoningTokens,
			ContentChars: c.ContentChars, ReasoningChars: c.ReasoningChars,
			ToolCalls: c.ToolCalls, ThinkingOff: c.ThinkingOff, ReasoningKey: c.ReasoningKey,
			ForcedFinal: c.ForcedFinal, Ms: c.Ms, Sampling: c.Sampling,
		})
	}
	return out
}

// rateCalls projects the loop's call records onto what seatrate.Rate reads.
func rateCalls(calls []agent.CallRecord) []seatrate.Call {
	out := make([]seatrate.Call, 0, len(calls))
	for _, c := range calls {
		out = append(out, seatrate.Call{CompletionTokens: c.CompletionTokens, Ms: c.Ms})
	}
	return out
}

// seatRates opens the per-seat rate store under the machine-wide state root
// (the GPU-lease root: machine-local by design — a seat's rate is a fact about
// this box's cards). Unresolvable root or a corrupt file = an empty store that
// cannot save, logged once here, never a failed run.
func (p *Pipeline) seatRates() *seatrate.Store {
	root, err := gpulease.ResolveStateRoot(p.cfg.StateDir)
	if err != nil {
		log.Printf("agent task: seat-rates store unavailable: %v", err)
		p.seatRatesPath = ""
		return &seatrate.Store{}
	}
	p.seatRatesPath = seatrate.Path(root)
	s, lerr := seatrate.Load(p.seatRatesPath)
	if lerr != nil {
		log.Printf("agent task: %v", lerr)
	}
	return s
}

// finalBudgetsFor is the contract's final-answer budget on this box and the
// re-pack term that rides with it. ONE rule, read by the wall estimate, the
// final-budget fit (D-95) and the list-cap re-issue's min_turn floor, so those
// three can never size the same run from three different numbers.
//
// The loop opens the final-budget turn only on the LAST of ≥ 2 steps (loop.go:
// maxSteps >= 2 && step == maxSteps-1); a one-step contract's single completion
// runs at the plain step budget. A contract with an output_schema may pay one
// more completion for the structured re-pack when the final answer is prose
// (register D-46 follow-up: a 285 s re-pack on the 27B sat outside every floor
// and estimate) — charged at the final budget as an upper bound, which a seat
// answering in the object shape never pays.
func finalBudgetsFor(cfg config.Config, contract core.AgentContract) (final, repack int) {
	// ONE copy of the rule (seatrate.FinalBudgets, register D-116): the
	// DELEGATOR now sizes its poll clock from the same function, against what
	// this node advertises on health, so the two can never disagree about what
	// the final answer and its re-pack cost.
	return seatrate.FinalBudgets(cfg.AgentMaxTokens, contract.MaxSteps, len(contract.OutputSchema) > 0)
}

// autoWallFor sizes the wall of a timeout_auto contract on this seat (register
// D-03): the seat-rate estimate — cold load, think block, tool steps, final
// answer and re-pack at the seat's remembered rate — clamped to the wire bounds
// [AgentTimeoutSecDefault, AgentTimeoutSecCap]. The cold load stays inside the
// number although the warm-up runs it outside the wall (D-64): a wall is a
// ceiling, not a spend, and the over-provision is at most the admission
// budget's worth. Returns 0 when the seat has no rate yet — the caller keeps
// the wire default — and always a note naming the arithmetic or its absence.
func AutoWallFor(cfg config.Config, contract core.AgentContract, seat string, known seatrate.Seat) (int, string) {
	wall, est := seatrate.AutoWallFor(SeatPolicyFor(cfg, seat, known), contract)
	if wall <= 0 {
		return 0, fmt.Sprintf("auto wall for %s: no rate yet, running at the wire default %d s (%s)", seat, core.AgentTimeoutSecDefault, est.Note)
	}
	return wall, fmt.Sprintf("auto wall for %s: %d s (estimate %d s, bounds %d..%d)", seat, wall, est.TotalSec, core.AgentTimeoutSecDefault, core.AgentTimeoutSecCap)
}

// SeatPolicyFor is THIS box's seat policy for the agent seat: the loop's step
// budget and thinking policy from config, the measured rate from the
// machine-local seat-rates store (else the configured agent_seat_tok_s).
// Exported beside AutoWallFor so the delegator's anti-drift test can size the
// same contract on the node's arithmetic and on its own (register D-116).
//
// Known gap (register C-56): the configured agent_seat_tok_s is the AGENT seat's
// rate, but the case below applies it to any seat the store has no entry for,
// including a placed or overridden one this node runs. The agent_run door's own
// sizing (Pipeline.SizeRun) withholds it from every other seat; the node's callers
// do not. Fix that here before the node refuses a wall on its estimate.
func SeatPolicyFor(cfg config.Config, seat string, known seatrate.Seat) seatrate.SeatPolicy {
	p := seatrate.SeatPolicy{Seat: seat, StepTokens: cfg.AgentMaxTokens, Thinking: cfg.AgentThinking, ColdLoadSec: known.ColdLoadSec}
	switch {
	case known.TokS > 0:
		p.TokS, p.RateSamples, p.RateSource = known.TokS, known.Samples, "store"
	case cfg.AgentSeatTokS > 0:
		p.TokS, p.RateSource = cfg.AgentSeatTokS, "config agent_seat_tok_s"
	}
	return p
}

// wallEstimateFor sizes one contract on one seat (register D-03): the seat's
// remembered rate (else the box's agent_seat_tok_s), the slower of the
// remembered and the just-observed cold load, the loop's step and final
// budgets, and whether the run thinks (one starved think block is what `auto`
// cost on both fleet seats, 2026-09-10).
func wallEstimateFor(cfg config.Config, contract core.AgentContract, seat string, known seatrate.Seat, coldLoadSec float64, timeoutSec int) seatrate.Estimate {
	in := seatrate.InputFor(SeatPolicyFor(cfg, seat, known), contract)
	in.TimeoutSec = timeoutSec
	if coldLoadSec > in.ColdLoadSec {
		in.ColdLoadSec = coldLoadSec
	}
	return seatrate.Compute(in)
}

// TraceFromEffects projects the loop's effect ledger onto the wire trace
// (core.AgentTraceStep): the per-call facts the corpus keeps, without the
// result bytes. nil in, nil out — a run with no tool calls carries no trace.
func TraceFromEffects(effects []agent.EffectRecord) []core.AgentTraceStep {
	if len(effects) == 0 {
		return nil
	}
	out := make([]core.AgentTraceStep, 0, len(effects))
	for _, e := range effects {
		s := core.AgentTraceStep{Step: e.Step, Tool: e.Tool, Status: string(e.Status), ObsChars: e.ObsChars, Rule: e.Rule, Setup: e.Setup}
		if e.Status != agent.EffectCommitted && e.Note != "" {
			// the loop's Note is the (bounded) text the model saw for a
			// non-committed call — clipped again here so the corpus row
			// carries a line, never a page
			n := strings.TrimSpace(strings.ReplaceAll(e.Note, "\n", " "))
			if len(n) > core.AgentTraceNoteMax {
				n = n[:core.AgentTraceNoteMax]
			}
			s.Note = n
		}
		out = append(out, s)
	}
	return out
}
