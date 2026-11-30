package agent

import (
	"context"
	"fmt"
	"sync"
	"time"
)

// Phase is where a run is, for the liveness rule. It is finer than the
// registry's Phase (admission / running / repack): the stall allowance differs
// between a prefill, a decode and a tool call.
type Phase string

const (
	PhaseAdmission Phase = "admission"
	PhasePrefill   Phase = "prefill"
	PhaseDecoding  Phase = "decoding"
	PhaseTool      Phase = "tool"
	PhaseRepack    Phase = "repack"
	// PhaseColdLoad is a request waiting for its seat to LOAD: the engine is
	// not serving the seat (llama-swap reads it `starting`, or holds the
	// request while it swaps another model out), so no byte can arrive and
	// silence is not a stall. The prefill clock is suspended and a cold-load
	// ceiling bounds the wait instead (0.140.0).
	PhaseColdLoad Phase = "cold-load"
	// PhaseQueued is a request that is silent while its seat's ENGINE keeps
	// working for other requests (ADR 0061, 0.143.0): it waits its turn in the
	// engine's own queue, shares a busy or throttled card, or was preempted and
	// will be recomputed. Silence here is not a stall; the busy hold re-reads
	// the engine every EnginePoll, and only an engine that does no work at all
	// for the flat bound is.
	PhaseQueued Phase = "queued"
)

// defaultColdLoadPoll is how often a request waiting for its first byte asks
// the seat probe whether the seat is loading. /running is a local, cheap read.
const defaultColdLoadPoll = 5 * time.Second

// SeatProbe reads whether the engine is serving the run's seat right now.
// loading = the seat is not being served (llama-swap `starting`/`stopping`,
// or absent while the request is held for a swap); state is what the probe
// saw, for the reason. A non-nil err means "cannot tell": the monitor then
// keeps the prefill clock running, exactly as it did before probes existed.
type SeatProbe func(ctx context.Context) (loading bool, state string, err error)

const (
	// assumedPrefillTokS is a SLOW seat's prefill rate when none is measured
	// yet. 400 was the first guess and it filed a false stall on the very seat
	// this exists for (2026-09-20, <node-c> 27B GSQ on an A2: ~12k uncached tokens
	// took >94 s = ~130 tok/s). 100 errs generous; a measured rate (time to
	// first delta, any engine) replaces it after one run.
	assumedPrefillTokS = 100.0
	// assumedTokS is the decode rate assumed when none is measured: 1 tok/s
	// makes the decoding allowance the floor, which is the generous reading.
	assumedTokS = 1.0
	// prefillMargin pads the prefill estimate: engines batch and schedule, and
	// a chunked prefill is not linear. StallPolicy.Slack (30 s in production)
	// is the flat padding on top of it and on top of a tool's own timeout.
	prefillMargin = 1.5
	// repackMargin pads the re-pack's generation estimate the same way: the
	// expected answer at the seat's rate is a mean, and a seat under load or a
	// long structured answer runs past it.
	repackMargin = 1.5
	// RepackMargin is repackMargin for the node-side re-pack's time bound
	// (pipeline.repackOwed): the time a re-pack is owed is the generation time its
	// own stall allowance already assumes, not a second number.
	RepackMargin = repackMargin
	// uncappedToolAllowance is the stall bound for a tool the loop runs with
	// capping explicitly disabled (Tool.Timeout < 0): long by design.
	uncappedToolAllowance = time.Hour
	// decodeDeltas is how many deltas of silence the decoding allowance
	// covers at the seat's rate before the floor takes over.
	decodeDeltas = 20.0
	// ewmaAlpha smooths the instantaneous tok/s the monitor publishes.
	ewmaAlpha = 0.2
)

// StallPolicy is how long a run may go without a progress event in each
// phase before it is declared stalled. Liveness is progress: a streamed token,
// a tool call starting or finishing, a phase change. The allowance is DYNAMIC
// — prefill of a 214k-token prompt at 2,000 tok/s is 160 s of legitimate
// silence, not a hang — and it is what status readers show as "allowed".
type StallPolicy struct {
	Admission   time.Duration // allowance while admitting / cold-loading / probing
	PrefillTokS float64       // measured prefill rate; 0 = unknown
	TokS        float64       // measured decode rate; 0 = unknown
	ToolTimeout time.Duration // the loop's per-tool cap (ToolPhase overrides per call)
	Repack      time.Duration // the flat re-pack bound: the least a re-pack may be silent (120 s in production); a known answer size and seat rate raise it (Allowance)
	Floor       time.Duration // no allowance is ever shorter (60 s in production)
	Slack       time.Duration // flat padding on the prefill estimate and a tool's cap (30 s in production)
	// ColdLoad is the ceiling on ONE observed seat load while a request waits
	// for its first byte (0.140.0). 0 = no cold-load hold: a silent prefill is
	// a stall whatever the seat is doing, the pre-0.140.0 rule. It is never
	// unbounded: past it the run files a cold-load stall.
	ColdLoad time.Duration
	// ColdLoadBasis spells how ColdLoad was sized, for the reason text.
	ColdLoadBasis string
	// ColdLoadPoll is the probe cadence while a request waits for its first
	// byte; 0 = defaultColdLoadPoll.
	ColdLoadPoll time.Duration
	// PostReady is the floor of the POST-READY bound: how long a request may
	// stay silent after its seat, freshly loaded, reads ready (0.140.0). The
	// bound is max(PostReady, 2 x the waiting phase's allowance), far shorter
	// than ColdLoad, so a seat that wedges right after loading is seen fast.
	PostReady time.Duration
	// EngineFlat is the busy hold's bound (ADR 0061, 0.143.0): how long the
	// seat's ENGINE may do no work at all — for any request — while this run's
	// request is silent, before the run is declared stalled. The bound applied
	// is max(EngineFlat, the waiting phase's own allowance). 0, or no engine
	// probe installed, = no busy hold: a silent request is judged alone, the
	// pre-0.143.0 rule.
	EngineFlat time.Duration
	// EnginePoll is how often the busy hold re-reads the engine; 0 =
	// defaultEnginePoll.
	EnginePoll time.Duration
	// EngineProbeTimeout bounds one engine read; 0 = defaultEngineProbeTimeout.
	EngineProbeTimeout time.Duration
	// EngineTokenFlat is how long the engine may keep stepping without
	// producing a token for anyone (a preempt-and-recompute thrash) before the
	// run stalls; never below the flat bound. 0 = three flat bounds.
	EngineTokenFlat time.Duration
	// SeatRecoveries (ADR 0066) is how many times ONE run may wait for a downed
	// seat and re-issue the model call that failed, instead of ending: the seat's
	// engine hung with work outstanding, or died and llama-swap no longer serves
	// the seat. The loop holds the transcript, so a recovery loses nothing. 0 =
	// none: a seat-down verdict ends the run, typed. The wait itself is bounded
	// by ColdLoad (and the run's ceiling), so a recovery needs a cold-load
	// ceiling and an engine probe.
	SeatRecoveries int
}

// Allowance is the stall bound for a phase on a seat this run has to itself.
// pendingPromptTokens is the size of the prompt the seat is prefilling (0
// outside prefill); for PhaseRepack it is the expected size of the re-packed
// answer in tokens.
func (p StallPolicy) Allowance(ph Phase, pendingPromptTokens int) time.Duration {
	return p.AllowanceLoad(ph, pendingPromptTokens, 1)
}

// AllowanceLoad is Allowance for a seat that `load` requests share, this one
// included (ADR 0066, register C-66). The measured prefill rate is a
// single-request rate, and an engine that batches load requests gives each of
// them about 1/load of it: prefill = pending / (rate / load) x margin + slack,
// and the re-pack's flat bound stretches by load the same way (the generation
// estimate that can raise it above the flat bound, sized from the expected answer
// at the seat's decode rate, is left as it is, like decoding). load <= 1 is
// Allowance, exactly; the floor stays the definition of a silent SEAT. Decoding
// is left as it is: its allowance is a count of deltas at the seat's own decode
// rate, and a seat that decodes at 1/load of it is caught by the same floor.
func (p StallPolicy) AllowanceLoad(ph Phase, pendingPromptTokens, load int) time.Duration {
	if load < 1 {
		load = 1
	}
	switch ph {
	case PhaseAdmission:
		return maxDur(p.Admission, p.Floor)
	case PhasePrefill:
		rate := p.PrefillTokS
		if rate <= 0 {
			rate = assumedPrefillTokS
		}
		rate /= float64(load)
		d := time.Duration(float64(pendingPromptTokens)/rate*prefillMargin*float64(time.Second)) + p.Slack
		return maxDur(d, p.Floor)
	case PhaseDecoding:
		rate := p.TokS
		if rate <= 0 {
			rate = assumedTokS
		}
		return maxDur(time.Duration(decodeDeltas/rate*float64(time.Second)), p.Floor)
	case PhaseTool:
		return p.toolAllowance(p.ToolTimeout)
	case PhaseRepack:
		// One completion the seat writes out in full. A seat that answers in one
		// piece (a proxy that ignores `stream`) sends nothing until it is done, so
		// the allowance has to cover the whole generation: the expected answer at
		// the seat's rate, padded like the prefill estimate, never under the flat
		// bound or the floor. The size or the rate unknown leaves the flat bound
		// (0.131.0: a flat 120 s for every answer size discarded 15 job-hours of
		// finished loops in 12 days). A seat that streams resets this on every
		// delta, so there it bounds silence, not the whole answer.
		//
		// The flat bound stretches by the load (ADR 0066), like the prefill's rate:
		// a seat shared by `load` requests is not silent for a flat 120 s. The
		// generation estimate does not: like the decoding allowance it is counted at
		// the seat's own decode rate. The busy hold, not the allowance, carries
		// correctness on a shared seat (an engine working for others holds the run),
		// and scaling the estimate would hold a dead seat for `load` times what one
		// request needs to write the expected answer.
		d := maxDur(p.Repack*time.Duration(load), p.Floor)
		if p.TokS > 0 && pendingPromptTokens > 0 {
			d = maxDur(d, time.Duration(float64(pendingPromptTokens)/p.TokS*repackMargin*float64(time.Second))+p.Slack)
		}
		return d
	case PhaseColdLoad:
		return p.ColdLoad
	case PhaseQueued:
		return p.enginePoll()
	}
	return p.Floor
}

func (p StallPolicy) coldLoadPoll() time.Duration {
	if p.ColdLoadPoll > 0 {
		return p.ColdLoadPoll
	}
	return defaultColdLoadPoll
}

// toolAllowance is the stall bound while a tool with the given cap runs:
// the cap plus slack (the loop selects on the cap, liveness only has to
// outlast it); a negative cap means capping was disabled, so an hour.
func (p StallPolicy) toolAllowance(cap time.Duration) time.Duration {
	if cap < 0 {
		return maxDur(uncappedToolAllowance, p.Floor)
	}
	return maxDur(cap+p.Slack, p.Floor)
}

func maxDur(a, b time.Duration) time.Duration {
	if a > b {
		return a
	}
	return b
}

// StallError: the seat stopped producing for this run. Filed as an
// INFRASTRUCTURE defer — the contract was fine, the seat went silent.
type StallError struct {
	Phase           Phase
	Silent, Allowed time.Duration
	Tokens          int
	Note            string
	// PostReady: a cold-load stall filed in the hold's post-ready part (the
	// seat had loaded and then sent nothing); ReadySeen: /running read it
	// ready (false = it could not be read).
	PostReady, ReadySeen bool
	// EngineFlat (ADR 0061): the seat's ENGINE did no work for any request
	// for EngineSilent while this request waited in Waited — the seat itself
	// is wedged, not busy. Engine is what the last reading showed.
	EngineFlat   bool
	EngineSilent time.Duration
	Waited       Phase
	Engine       string
	// EngineThrash: the engine kept stepping but produced no token for
	// anyone for EngineSilent (preempt-and-recompute). Unreadable: the stall
	// was filed because the engine could not be read (the reason's note says
	// so) — never reported as "did no work".
	EngineThrash bool
	Unreadable   bool
}

func (e *StallError) Error() string {
	if e.EngineThrash {
		return fmt.Sprintf("stalled: the seat's engine kept stepping but produced no token for %.0fs while this request waited in %s — a preempt-and-recompute thrash (allowed %.0fs; engine: %s; %d tok so far)",
			e.EngineSilent.Seconds(), e.Waited, e.Allowed.Seconds(), e.Engine, e.Tokens)
	}
	if e.EngineFlat {
		return fmt.Sprintf("stalled: the seat's engine did no work for %.0fs while this request waited in %s (allowed %.0fs; engine: %s; %d tok so far)",
			e.EngineSilent.Seconds(), e.Waited, e.Allowed.Seconds(), e.Engine, e.Tokens)
	}
	if e.Phase == PhaseColdLoad && e.PostReady {
		after := "after the seat read ready"
		if !e.ReadySeen {
			after = "after the load, with /running unreadable"
		}
		return fmt.Sprintf("stalled: no byte for %.0fs %s, in cold-load (allowed %.0fs%s; %d tok so far)",
			e.Silent.Seconds(), after, e.Allowed.Seconds(), e.Note, e.Tokens)
	}
	if e.Phase == PhaseColdLoad {
		return fmt.Sprintf("stalled: seat still loading after %.0fs in cold-load (allowed %.0fs%s; %d tok so far)",
			e.Silent.Seconds(), e.Allowed.Seconds(), e.Note, e.Tokens)
	}
	return fmt.Sprintf("stalled: no progress for %.0fs in %s (allowed %.0fs%s; %d tok so far)",
		e.Silent.Seconds(), e.Phase, e.Allowed.Seconds(), e.Note, e.Tokens)
}

// CeilingError: the run was still producing when the safety ceiling passed.
// Filed as a BUDGET defer — the sizing signal the delegator learns from —
// unless the run spent its time held behind other requests' work (ADR 0061):
// then it was not served, a larger budget would not help, and it is capacity
// (Held reports it; the pipeline files the class).
type CeilingError struct {
	Elapsed time.Duration
	Tokens  int
	TokS    float64
	// Queued is the time the run spent in the busy hold; InHold is whether it
	// was still held when the ceiling passed.
	Queued time.Duration
	InHold bool
}

// Held reports that the ceiling found a run that was waiting for the seat,
// not working: held when the ceiling passed, or held for at least half of its
// time (the same half-the-wall rule contention.CausedTimeout applies to peer
// waits).
func (e *CeilingError) Held() bool {
	return e.InHold || (e.Elapsed > 0 && e.Queued*2 >= e.Elapsed)
}

func (e *CeilingError) Error() string {
	if e.Held() {
		return fmt.Sprintf("ceiling %.0fs reached while held behind the seat's other work (%.0fs in the busy hold; %d tok produced)",
			e.Elapsed.Seconds(), e.Queued.Seconds(), e.Tokens)
	}
	return fmt.Sprintf("ceiling %.0fs reached while producing (%d tok at %.1f tok/s)", e.Elapsed.Seconds(), e.Tokens, e.TokS)
}

// Monitor owns a run's liveness: a stall timer reset by progress and a
// ceiling deadline over the parent context. It cancels the context it hands
// out with a typed cause (context.Cause) so the caller can file the right
// defer class without guessing from the clock.
type Monitor struct {
	pol     StallPolicy
	start   time.Time
	cancel  context.CancelCauseFunc
	ceiling *time.Timer
	mu      sync.Mutex
	phase   Phase
	pending int
	allow   time.Duration
	tokens       int // run total of the calls already folded in
	callTok      int // the current call's count so far
	last         time.Time
	ewma           float64
	rateWinStart   time.Time // window start for bucketed tok/s (eliminates sub-ms SSE burst spikes)
	rateWinTok     int       // tokens accumulated since rateWinStart
	firstDeltaRate float64   // fallback rate from a slow single-delta turn (>=500ms), used only while ewma == 0
	timer        *time.Timer
	cause   error
	stopped bool
	// The cold-load hold (0.140.0). probe reads the seat while a request
	// waits for its first byte; probeT is its cadence. While the seat reads
	// loading the run sits in PhaseColdLoad: holdStart is when the silence
	// began, holdState the last state the probe saw.
	// epoch counts phase changes so a probe answer about an older phase is
	// never applied to a newer one. onHold tells the run's observer about a
	// phase change the monitor made itself (status readers, the delegator).
	probe     SeatProbe
	onHold    func(Phase, time.Duration)
	probeT    *time.Timer
	probing   bool // a probe is in flight (at most one at a time)
	holdStart time.Time
	holdState string
	epoch     uint64
	// warming: the seat loaded for this run (admission warm-up, or a load the
	// probe saw) and has not sent a byte since. Cleared by the first delta or
	// by a completed call (the loop moving to a tool or decoding).
	warming bool
	// The hold has two parts. While the probe reads the seat LOADING, the
	// cold-load ceiling applies from holdStart. Once the load is over
	// (postReady), the short post-ready bound applies from readyAt; readySeen
	// says whether /running read the seat ready or could not be read.
	// resume/resumePending are the phase the request was waiting in (they
	// size the post-ready bound). dl is the run ceiling's deadline, which no
	// part of the hold outlives; holdClamped records that it applied.
	postReady     bool
	readySeen     bool
	readyAt       time.Time
	resume        Phase
	resumePending int
	dl            time.Time
	holdClamped   bool
	// The busy hold (ADR 0061, 0.143.0). engine reads the seat's engine when a
	// request's own allowance runs out; engFP is the engine's work fingerprint
	// at the last look ("" = no look since this request's last progress) and
	// engChangedAt when it last moved (or was first read). busyResume /
	// busyPending are the phase the request was waiting in when the hold
	// began; busySince when it began; engSum the last reading, for reasons.
	engine       EngineProbe
	engFP        string
	engChangedAt time.Time
	engSum       string
	busyResume   Phase
	busyPending  int
	busySince    time.Time
	queuedTotal  time.Duration
	// engTokFP / engTokChangedAt: the token fingerprint and when it last moved
	// (the thrash bound). engUnreadableSince: the first unreadable read of the
	// current run of them inside a hold. busyClosed: the hold's contention was
	// booked up to a stall's last movement (a flat tail is not contention).
	// holdAnchor: when set, the next cold-load hold's clock starts there (a
	// load observed from the busy hold), not at the request's last progress.
	engTokFP           string
	engTokChangedAt    time.Time
	engUnreadableSince time.Time
	busyClosed         bool
	holdAnchor         time.Time
	// engGone counts consecutive reads that found the seat missing from
	// llama-swap's /running inside an established hold (ADR 0066): one sighting
	// may be a transition, two are a dead engine.
	engGone int
	// Seat down (ADR 0066). step is the model call the loop has in flight (the
	// scope a recoverable verdict cancels); down is the verdict the monitor filed
	// for that call and downSince when (moot if the loop moves on); ep the outage
	// the run is waiting out, which outlives the calls that meet it; downTotal the
	// wall already booked waiting on downed seats; recoveries how many episodes
	// landed (the re-issued call's first byte arrived). parked: the timers are
	// stopped and the loop owns the wait; a timer callback that fires anyway
	// returns.
	step       *stepScope
	down       *SeatDownError
	downSince  time.Time
	ep         *seatEpisode
	downTotal  time.Duration
	recoveries int
	parked     bool
	// seatReadErrs counts the reads of the seat (a failed call's confirmation, the
	// chat client's check, the wait's polls) that could not be answered, and
	// seatReadErr keeps the last: without them a seat that cannot be read from here
	// silently gets no recovery and a give-up cannot say why.
	seatReadErrs int
	seatReadErr  error
	// Load (ADR 0066, register C-66). loadFn samples how many requests share the
	// seat (this run's included) when a prefill or re-pack begins; load is what
	// the current phase's allowance was sized with; engLoad the engine's own
	// running + waiting when it last did work (the load the flat bound of a
	// prefill-blind engine is sized with; engBlind says whether that engine is
	// one); loadPeak the highest load either source ever showed this run.
	// loadPeak > 1 means the run was NOT solo, and what it timed is not the
	// seat's single-request rate; 0 means nothing ever answered, which is not
	// the same as solo.
	loadFn   func() int
	load     int
	engLoad  int
	engBlind bool
	loadPeak int
	// loadDone: non-nil while an engine read for the load is in flight (SampleLoad
	// keeps at most one); closed when it lands.
	loadDone chan struct{}
}

// NewMonitor wraps parent with a ceiling deadline and a stall watch. The
// returned context's Deadline() is the ceiling, so every existing reader of
// ctx.Deadline() (the re-pack floor, the seat-wait budget) keeps working; a
// stall cancels it early with a *StallError cause. The watch starts in
// PhaseAdmission. Stop it when the run ends (a deferred Stop, like a deferred
// cancel).
func NewMonitor(parent context.Context, pol StallPolicy, ceiling time.Duration) (context.Context, *Monitor) {
	start := time.Now()
	// The ceiling is the monitor's OWN timer, not a context.WithDeadline
	// parent: a deadline parent cancels the child with DeadlineExceeded before
	// the monitor can file its cause, and context.Cause would never carry the
	// CeilingError. The wrapper below still answers Deadline() with the
	// ceiling, so every existing reader (the re-pack floor, the seat-wait
	// budget, a child WithTimeout) keeps working.
	cctx, cancel := context.WithCancelCause(parent)
	m := &Monitor{pol: pol, start: start, cancel: cancel, last: start, dl: start.Add(ceiling)}
	m.phase, m.allow = PhaseAdmission, pol.Allowance(PhaseAdmission, 0)
	m.timer = time.AfterFunc(m.allow, m.onStall)
	m.ceiling = time.AfterFunc(ceiling, m.onCeiling)
	return ceilingCtx{Context: cctx, dl: start.Add(ceiling)}, m
}

// ceilingCtx reports the ceiling as the context's deadline while cancellation
// and Cause come from the embedded cancel-cause context.
type ceilingCtx struct {
	context.Context
	dl time.Time
}

func (c ceilingCtx) Deadline() (time.Time, bool) {
	if pd, ok := c.Context.Deadline(); ok && pd.Before(c.dl) {
		return pd, true
	}
	return c.dl, true
}

func (m *Monitor) onCeiling() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.stopped || m.cause != nil {
		return
	}
	now := time.Now()
	queued := m.queuedTotal
	inHold := m.phase == PhaseQueued && !m.busyClosed
	if inHold {
		queued += now.Sub(m.busySince)
	}
	m.cause = &CeilingError{Elapsed: now.Sub(m.start), Tokens: m.tokens + m.callTok, TokS: m.ewma, Queued: queued, InHold: inHold}
	m.cancel(m.cause)
}

func (m *Monitor) onStall() {
	m.mu.Lock()
	if m.stopped || m.cause != nil || m.parked || m.stallCallbackStaleLocked() {
		m.mu.Unlock()
		return
	}
	if m.phase == PhaseColdLoad {
		// In the hold the timer is armed for what is left of its current part, so a
		// callback that finds time left was already on its way, waiting for this
		// lock, when a tick re-armed the timer (it took the request back to the
		// loading part, whose ceiling is longer): not due. Acting on it would stall
		// a request the tick has just held. Arm for what is left and let the
		// part's own end decide.
		if left := m.holdLeftLocked(time.Now()); left > 0 {
			m.timer.Reset(left)
			m.mu.Unlock()
			return
		}
	}
	// A request still waiting for its first byte may be waiting for its seat
	// to LOAD (a cold start after the idle unload, another model's swap
	// evicting the seat between steps), or for the first completion after a
	// load. Ask once more before calling it a stall.
	if m.awaitingByteLocked() && m.pol.ColdLoad > 0 {
		if m.probing {
			// A tick is reading the seat right now; let it decide.
			m.timer.Reset(m.pol.coldLoadPoll())
			m.mu.Unlock()
			return
		}
		loading, state := false, ""
		var perr error
		if m.probe != nil {
			epoch, last, probe := m.epoch, m.last, m.probe
			m.probing = true
			m.mu.Unlock()
			loading, state, perr = runSeatProbe(probe, m.pol.coldLoadPoll())
			m.mu.Lock()
			m.probing = false
			if m.stopped || m.cause != nil || m.epoch != epoch || !m.last.Equal(last) {
				// Progress or a phase change arrived during the probe: its own
				// timer reset governs now.
				m.mu.Unlock()
				return
			}
			loading = loading && perr == nil
		}
		var hook func(Phase, time.Duration)
		var ph Phase
		var allow time.Duration
		verdict := m.silenceVerdictLocked(loading)
		switch {
		case verdict == verdictLoading:
			hook, ph, allow = m.enterLoadingLocked(state)
		case m.warming && perr != nil:
			// Loaded for this run, and the seat cannot be read now: the short
			// post-ready bound, with the unreadable /running named, never a
			// claim that the seat read ready.
			hook, ph, allow = m.enterPostReadyLocked(unreadableState(perr), false, m.last)
		case m.warming:
			hook, ph, allow = m.enterPostReadyLocked(warmupState, true, m.last)
		case verdict == verdictEngine:
			// Loaded and not loading: before calling the silence a stall, ask
			// whether the ENGINE is working for anyone (the busy hold).
			m.checkEngineLocked() // releases the lock
			return
		default:
			m.fileStallLocked()
			m.mu.Unlock()
			return
		}
		m.mu.Unlock()
		notify(hook, ph, allow)
		return
	}
	// A hold part that ran out, or a phase whose allowance did. The timer makes no
	// seat read of its own here: the engine read it goes on to make reports a seat
	// that is loading (checkEngineLocked enters the loading hold on it), which is
	// the verdict the probe tick reaches from its own read of the same seat state.
	if m.silenceVerdictLocked(false) == verdictEngine {
		m.checkEngineLocked() // releases the lock
		return
	}
	m.fileStallLocked()
	m.mu.Unlock()
}

// silenceVerdict is what a request that has gone quiet past what it was allowed
// becomes. The stall timer and the cold-load probe's tick both reach it, and for
// the same state of the seat they must reach the same one: a request is not
// stalled by whichever of the two happens to get there first.
type silenceVerdict int

const (
	verdictStall   silenceVerdict = iota // file the stall
	verdictLoading                       // the seat is loading: the cold-load ceiling bounds the wait
	verdictEngine                        // the seat is loaded: ask the engine before calling it a stall
)

// silenceVerdictLocked decides it. loading is positive evidence, from a read of
// the seat made now, that the seat is loading; an unreadable seat is not
// evidence, so the caller passes false. The timer makes no seat read of its own
// at a spent bound and passes false: the engine read it goes on to make carries
// the seat's state (checkEngineLocked enters the loading hold on a Loading
// reading), so it reaches the same verdict one read later. A cold-load ceiling
// that has run out is the end of the load being waited for, and stalls whatever
// the seat reads now; every other part (admission, prefill, re-pack, the
// post-ready part) hands a load to the cold-load hold and a loaded seat to the
// engine, when there is one to ask.
func (m *Monitor) silenceVerdictLocked(loading bool) silenceVerdict {
	switch {
	case m.phase == PhaseColdLoad && !m.postReady:
		return verdictStall
	case loading && m.pol.ColdLoad > 0:
		return verdictLoading
	case m.engineArmedLocked() && m.engineCheckablePhaseLocked():
		return verdictEngine
	}
	return verdictStall
}

// warmupState is the hold's state when the seat reads ready but has not
// answered its first request since it loaded (the admission warm-up, or a
// load the probe saw end).
const warmupState = "ready, first completion since the load"

func unreadableState(err error) string {
	return "unreadable /running (" + err.Error() + ")"
}

// ceilingMargin keeps the hold's timer ahead of the run ceiling, so a load
// that outlasts the run is filed as a cold-load stall (infrastructure), not
// as the run ceiling (budget).
const ceilingMargin = 50 * time.Millisecond

// postReadyBoundLocked is the post-ready bound: max(PostReady, 2 x the
// waiting phase's own allowance). Admission's allowance is the whole
// admission budget, so the floor stands in for it there.
func (m *Monitor) postReadyBoundLocked() time.Duration {
	base := m.pol.Floor
	if m.resume != PhaseAdmission {
		base = m.pol.Allowance(m.resume, m.resumePending)
	}
	return maxDur(2*base, m.pol.PostReady)
}

// holdBoundLocked is the bound of the hold's current part and when it
// started: the cold-load ceiling from the silence while the seat reads
// loading, the post-ready bound from the moment it read ready.
func (m *Monitor) holdBoundLocked() (time.Duration, time.Time) {
	if m.postReady {
		return m.postReadyBoundLocked(), m.readyAt
	}
	return m.pol.ColdLoad, m.holdStart
}

// holdLeftLocked is what is left of the hold's current part, never past the
// run ceiling (less ceilingMargin).
func (m *Monitor) holdLeftLocked(now time.Time) time.Duration {
	bound, from := m.holdBoundLocked()
	left := bound - now.Sub(from)
	if c := m.dl.Sub(now) - ceilingMargin; c < left {
		left = c
	}
	if left < 0 {
		left = 0
	}
	return left
}

// fileStallLocked cancels the run with a StallError for the current phase.
// In PhaseColdLoad, Silent counts from the start of the hold's current part
// and Allowed is that part's bound as it actually applied (clamped to the
// run ceiling).
// fileStallLocked builds the StallError, applies each amend to it, and only
// then publishes it (m.cause + cancel): the run's loop reads the error the
// moment the context is cancelled, so nothing may write to it afterwards —
// the 0.143.0 unreadable and thrash verdicts did, a data race under -race.
func (m *Monitor) fileStallLocked(amend ...func(*StallError)) {
	se := &StallError{Phase: m.phase, Silent: time.Since(m.last), Allowed: m.allow, Tokens: m.tokens + m.callTok}
	switch {
	case m.phase == PhaseQueued:
		// The busy hold ended on an engine that stopped working (ADR 0061):
		// name the engine's silence, the phase the request waited in and the
		// bound that applied — never the poll interval the hold ran on.
		se.EngineFlat, se.EngineSilent, se.Waited, se.Engine = true, time.Since(m.engChangedAt), m.busyResume, m.engSum
		se.Allowed = m.engineFlatBoundLocked()
	default:
		if m.phase == PhaseColdLoad {
			bound, from := m.holdBoundLocked()
			if c := m.dl.Sub(from) - ceilingMargin; c < bound {
				bound, m.holdClamped = c, true
			}
			se.Silent, se.Allowed, se.PostReady, se.ReadySeen = time.Since(from), bound, m.postReady, m.readySeen
		}
		se.Note = m.note()
	}
	for _, f := range amend {
		f(se)
	}
	if sd := m.seatDownFromStallLocked(se); sd != nil {
		// The engine did no work for the flat bound: a seat down, not a per-run
		// stall (ADR 0066). It carries the stall it replaced.
		m.fileSeatDownLocked(sd)
		return
	}
	m.cause = se
	m.cancel(m.cause)
}

// awaitingByteLocked: a request may be out with no byte of its answer back
// yet, the phases where a seat load can be the reason for the silence.
// Admission is one of them: the loop's own pre-step probes (the tokenizer,
// the window) go through llama-swap and wait out a cold seat too.
func (m *Monitor) awaitingByteLocked() bool {
	return m.phase == PhasePrefill || m.phase == PhaseRepack || m.phase == PhaseAdmission
}

func (m *Monitor) probeArmedLocked() bool {
	return m.probe != nil && m.pol.ColdLoad > 0
}

// enterHoldPhaseLocked moves the run into PhaseColdLoad if it is not there
// yet, remembering the phase it was waiting in. Reports whether it entered.
func (m *Monitor) enterHoldPhaseLocked() bool {
	if m.phase == PhaseColdLoad {
		return false
	}
	m.resume, m.resumePending = m.phase, m.pending
	m.holdStart = m.last
	if !m.holdAnchor.IsZero() {
		// The load was observed from the busy hold: the hold was the engine
		// working for others, and the cold-load ceiling starts now.
		m.holdStart, m.holdAnchor = m.holdAnchor, time.Time{}
	}
	m.phase = PhaseColdLoad
	m.epoch++
	return true
}

// resetHoldTimerLocked re-arms the stall timer to what is left of the hold.
// The observer hook is returned only on entering the hold, so a 4-minute
// load is one status event, not one per poll.
func (m *Monitor) resetHoldTimerLocked(entered bool) (func(Phase, time.Duration), Phase, time.Duration) {
	m.allow = m.holdLeftLocked(time.Now())
	m.timer.Reset(m.allow)
	m.armProbeLocked()
	if !entered {
		return nil, m.phase, m.allow
	}
	return m.onHold, m.phase, m.allow
}

// enterLoadingLocked: the probe saw the seat LOADING (positive evidence).
// The cold-load ceiling applies, counted from the moment the request went
// silent, so the time before the probe noticed is not free. A seat that was
// post-ready and loads again (evicted again) goes back to this part; the
// ceiling still counts from the first silence.
func (m *Monitor) enterLoadingLocked(state string) (func(Phase, time.Duration), Phase, time.Duration) {
	entered := m.enterHoldPhaseLocked()
	m.holdState, m.warming, m.postReady = state, true, false
	return m.resetHoldTimerLocked(entered)
}

// enterPostReadyLocked: the seat was loaded for this request and is no
// longer loading (it read ready, or cannot be read any more). The short
// post-ready bound applies from `since`; the cold-load ceiling is over.
func (m *Monitor) enterPostReadyLocked(state string, readySeen bool, since time.Time) (func(Phase, time.Duration), Phase, time.Duration) {
	entered := m.enterHoldPhaseLocked()
	m.holdState = state
	if !m.postReady {
		m.postReady, m.readyAt, m.readySeen = true, since, readySeen
	} else if readySeen {
		m.readySeen = true
	}
	return m.resetHoldTimerLocked(entered)
}

func (m *Monitor) armProbeLocked() {
	if !m.probeArmedLocked() {
		return
	}
	if m.probeT == nil {
		m.probeT = time.AfterFunc(m.pol.coldLoadPoll(), m.onProbeTick)
		return
	}
	m.probeT.Reset(m.pol.coldLoadPoll())
}

func (m *Monitor) stopProbeLocked() {
	if m.probeT != nil {
		m.probeT.Stop()
	}
}

// onProbeTick reads the seat while a request waits for its first byte. It
// notices a load early (inside the prefill allowance), moves a load that has
// ended into the post-ready part, and keeps the hold's state honest. A hold
// ends on the first byte (Progress), on a phase change, or at its bound.
func (m *Monitor) onProbeTick() {
	m.mu.Lock()
	if m.stopped || m.cause != nil || m.parked || m.probing || !m.probeArmedLocked() ||
		(!m.awaitingByteLocked() && m.phase != PhaseColdLoad) {
		m.mu.Unlock()
		return
	}
	epoch, probe := m.epoch, m.probe
	m.probing = true
	m.mu.Unlock()
	loading, state, err := runSeatProbe(probe, m.pol.coldLoadPoll())
	m.mu.Lock()
	m.probing = false
	if m.stopped || m.cause != nil {
		m.mu.Unlock()
		return
	}
	if m.epoch != epoch {
		// The phase moved during the probe; the answer is about a request
		// that is no longer the one waiting. Keep reading while one waits.
		if m.awaitingByteLocked() || m.phase == PhaseColdLoad {
			m.armProbeLocked()
		}
		m.mu.Unlock()
		return
	}
	loading = loading && err == nil
	var hook func(Phase, time.Duration)
	var ph Phase
	var allow time.Duration
	switch {
	case m.phase == PhaseColdLoad && m.holdLeftLocked(time.Now()) <= 0:
		// The hold's current part ran out while this tick's read of the seat was
		// in flight (the stall timer, finding the probe busy, left the decision to
		// the tick). It decides what the timer would for the same seat state: a
		// seat that is loading goes back to the loading hold, with the cold-load
		// ceiling still counted from the first silence; a seat that is loaded, or
		// cannot be read, is the engine's to judge before the silence is called a
		// stall; a cold-load ceiling that has run out stalls.
		if loading {
			m.holdState = state
		} else if err != nil {
			m.holdState = unreadableState(err)
		}
		switch m.silenceVerdictLocked(loading) {
		case verdictLoading:
			hook, ph, allow = m.enterLoadingLocked(state)
		case verdictEngine:
			m.checkEngineLocked() // releases the lock
			return
		default:
			m.fileStallLocked()
			m.mu.Unlock()
			return
		}
	case loading:
		hook, ph, allow = m.enterLoadingLocked(state)
	case m.phase == PhaseColdLoad && err != nil:
		// Cannot tell. Never claim the seat read ready: name the unreadable
		// /running, and let the short post-ready bound decide.
		hook, ph, allow = m.enterPostReadyLocked(unreadableState(err), false, time.Now())
	case m.phase == PhaseColdLoad:
		// Only claim warmupState ("ready") when /running actually reported the
		// seat ready (or returned an empty state in a bare test double). A probe
		// reporting "not resident, nothing loading" means the seat is absent —
		// never lie that it read ready.
		if state != "" && state != "ready" {
			hook, ph, allow = m.enterPostReadyLocked(state, false, time.Now())
		} else {
			hook, ph, allow = m.enterPostReadyLocked(warmupState, true, time.Now())
		}
	default:
		m.armProbeLocked()
	}
	m.mu.Unlock()
	notify(hook, ph, allow)
}

func notify(hook func(Phase, time.Duration), ph Phase, allow time.Duration) {
	if hook != nil {
		hook(ph, allow)
	}
}

// runSeatProbe bounds one probe by the poll cadence (never under a second),
// so a hung /running read cannot hold the monitor's decision.
func runSeatProbe(p SeatProbe, poll time.Duration) (bool, string, error) {
	if poll < time.Second {
		poll = time.Second
	}
	ctx, cancel := context.WithTimeout(context.Background(), poll)
	defer cancel()
	return p(ctx)
}

// WithSeatProbe installs the cold-load hold's seat probe (0.140.0) and the
// hook that hears the phase change the monitor makes on its own (into
// PhaseColdLoad; the first byte ends the hold through the loop's own
// progress events). With StallPolicy.ColdLoad 0 there is no hold at all, and
// without a probe only a MarkSeatLoaded warm-up is held: otherwise a silent
// prefill is a stall, as before.
func (m *Monitor) WithSeatProbe(p SeatProbe, onHold func(Phase, time.Duration)) *Monitor {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.probe, m.onHold = p, onHold
	if m.awaitingByteLocked() {
		m.armProbeLocked()
	}
	return m
}

// MarkSeatLoaded tells the monitor the seat was just loaded for this run
// (the admission warm-up loaded it and read it ready). Until the seat's first
// byte, silence while a request waits is held under the short post-ready
// bound instead of the prefill clock, never under the cold-load ceiling. A
// no-op without a cold-load ceiling.
func (m *Monitor) MarkSeatLoaded() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.warming = true
}

// note spells the prefill arithmetic so a reader can check the allowance.
func (m *Monitor) note() string {
	if m.phase == PhaseQueued {
		return fmt.Sprintf(": busy hold, waiting in %s; the engine: %s", m.busyResume, m.engSum)
	}
	if m.phase == PhaseColdLoad {
		clamp := ""
		if m.holdClamped {
			clamp = ", clamped to the run ceiling"
		}
		if m.postReady {
			base, what := m.pol.Floor, "floor"
			if m.resume != PhaseAdmission {
				base, what = m.pol.Allowance(m.resume, m.resumePending), string(m.resume)+" allowance"
			}
			return fmt.Sprintf(": post-ready bound = max(%.0fs, 2 x %.0fs %s)%s; the seat: %s",
				m.pol.PostReady.Seconds(), base.Seconds(), what, clamp, m.holdState)
		}
		basis := m.pol.ColdLoadBasis
		if basis != "" {
			basis = " = " + basis
		}
		return fmt.Sprintf(": cold-load ceiling%s%s; the seat read %q, so no byte could arrive", basis, clamp, m.holdState)
	}
	if m.phase == PhaseRepack {
		// The arithmetic sizes the allowance only when both the seat's rate and the
		// expected size are known; otherwise the flat bound did, and the reason
		// says so instead of leaving a 120 s stall unexplained. The flat bound
		// stretches with the load (AllowanceLoad), so a run that shared the seat
		// prints that too.
		if m.pol.TokS <= 0 || m.pending <= 0 {
			if m.load > 1 {
				return fmt.Sprintf(": re-pack bound %.0fs x load %d", m.pol.Repack.Seconds(), m.load)
			}
			if m.pol.TokS <= 0 {
				return ": flat re-pack bound, no measured decode rate for this seat"
			}
			return ": flat re-pack bound, expected size unknown"
		}
		note := fmt.Sprintf(": %d expected tok / %.1f tok/s x %.1f + %.0fs", m.pending, m.pol.TokS, repackMargin, m.pol.Slack.Seconds())
		if m.load > 1 {
			// The estimate is held against the flat bound, which the load stretched.
			note += fmt.Sprintf("; flat re-pack bound %.0fs x load %d", m.pol.Repack.Seconds(), m.load)
		}
		return note
	}
	if m.phase != PhasePrefill {
		return ""
	}
	rate, src := m.pol.PrefillTokS, ""
	if rate <= 0 {
		rate, src = assumedPrefillTokS, " assumed"
	}
	if m.load > 1 {
		// The seat was shared by `load` requests when this prefill began: the rate
		// is one request's, so each gets about 1/load of it (AllowanceLoad).
		return fmt.Sprintf(": %d tok / (%.0f tok/s%s / load %d) x %.1f + %.0fs", m.pending, rate, src, m.load, prefillMargin, m.pol.Slack.Seconds())
	}
	return fmt.Sprintf(": %d tok / %.0f tok/s%s x %.1f + %.0fs", m.pending, rate, src, prefillMargin, m.pol.Slack.Seconds())
}

// ToolPhase moves the run into a tool call whose own cap is `cap` (0 = the
// policy's ToolTimeout, negative = uncapped). A tool call is progress.
func (m *Monitor) ToolPhase(cap time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.stopped || m.cause != nil {
		return
	}
	m.endBusyLocked(time.Now())
	m.tokens += m.callTok
	m.callTok = 0
	m.rateWinStart = time.Time{}
	m.rateWinTok = 0
	m.parked, m.down = false, nil // the loop moved on: a seat-down verdict for the call before is moot
	m.phase, m.pending = PhaseTool, 0
	m.epoch++
	m.warming, m.postReady = false, false
	m.stopProbeLocked()
	if cap == 0 {
		cap = m.pol.ToolTimeout
	}
	m.allow = m.pol.toolAllowance(cap)
	m.last = time.Now()
	m.timer.Reset(m.allow)
}

// Phase moves the run to ph; a phase change is itself progress. The finished
// call's tokens are folded into the run total.
func (m *Monitor) Phase(ph Phase, pendingPromptTokens int) {
	load, sampled := m.sampleLoad(ph) // a file read at most: never under the lock
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.stopped || m.cause != nil {
		return
	}
	m.endBusyLocked(time.Now())
	m.tokens += m.callTok
	m.callTok = 0
	m.rateWinStart = time.Time{}
	m.rateWinTok = 0
	m.parked, m.down = false, nil // the loop moved on: a seat-down verdict for the call before is moot
	m.phase, m.pending = ph, pendingPromptTokens
	m.load = load
	if sampled && load > m.loadPeak {
		m.loadPeak = load
	}
	m.allow = m.pol.AllowanceLoad(ph, pendingPromptTokens, load)
	m.last = time.Now()
	m.epoch++
	m.timer.Reset(m.allow)
	if m.awaitingByteLocked() {
		m.armProbeLocked()
	} else {
		m.warming, m.postReady = false, false // a call completed: the seat has answered since its load
		m.stopProbeLocked()
	}
}

// Progress records the current call's token count so far. The first delta of
// a prefill ends the prefill: the allowance drops to the decoding bound.
func (m *Monitor) Progress(tokensSoFar int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.stopped || m.cause != nil {
		return
	}
	now := time.Now()
	if d := tokensSoFar - m.callTok; d > 0 {
		// Bucket decode throughput across a real window (>=500 ms, or >=8 tokens
		// over >=100 ms) anchored at the first streamed token of the phase so
		// TCP/SSE buffer bursts arriving <1 ms apart never produce 3,000+ tok/s
		// artifacts and prefill silence is never charged to decode speed.
		if m.rateWinStart.IsZero() {
			if dt := now.Sub(m.last); dt >= 500*time.Millisecond {
				m.firstDeltaRate = float64(d) / dt.Seconds()
			}
			m.rateWinStart = now
			m.rateWinTok = 0
		} else {
			m.rateWinTok += d
			dt := now.Sub(m.rateWinStart)
			if dt >= 500*time.Millisecond || (m.rateWinTok >= 8 && dt >= 100*time.Millisecond) {
				inst := float64(m.rateWinTok) / dt.Seconds()
				if m.ewma == 0 {
					m.ewma = inst
				} else {
					m.ewma = ewmaAlpha*inst + (1-ewmaAlpha)*m.ewma
				}
				m.rateWinStart = now
				m.rateWinTok = 0
			}
		}
		m.callTok = tokensSoFar
		m.warming, m.postReady = false, false
		m.engFP, m.engTokFP = "", "" // the request moved: the next busy hold takes a fresh look
		m.landEpisodeLocked(now)     // a byte arrived: the seat that was down serves
		if m.phase == PhaseQueued {
			// Its turn came: back to the phase it waited in (a prefill's first
			// delta then ends the prefill just below).
			m.leaveQueuedLocked(now)
		}
		if m.phase == PhasePrefill || m.phase == PhaseColdLoad {
			// A byte arrived, so the seat is serving: any cold-load hold is over.
			m.phase, m.allow = PhaseDecoding, m.pol.Allowance(PhaseDecoding, 0)
			m.epoch++
			m.stopProbeLocked()
		}
	}
	// tokensSoFar <= the count already seen is a TOUCH — the seat answered
	// (a 429 "busy", a retry) without producing: liveness, not a token.
	m.last = now
	if m.phase == PhaseColdLoad {
		// A touch during the hold (a counted 429 wait) is liveness, but it
		// buys no extra time: the hold's bound still counts from its start.
		m.allow = m.holdLeftLocked(now)
		m.timer.Reset(m.allow)
		return
	}
	m.timer.Reset(m.allow)
}

// Stop ends the watch and releases the ceiling deadline (the run finished).
// Idempotent. Like a deferred cancel, it also ends the context it handed out.
func (m *Monitor) Stop() {
	m.mu.Lock()
	m.stopped = true
	m.closeEpisodeLocked(time.Now())
	m.timer.Stop()
	m.ceiling.Stop()
	m.stopProbeLocked()
	m.mu.Unlock()
	m.cancel(nil) // context.Canceled, no cause of ours: the run finished
}

// Cause is why the monitor cancelled: nil (it did not — the parent did, or the
// run finished), *StallError or *CeilingError.
func (m *Monitor) Cause() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.cause
}

// Snapshot is the live telemetry status readers and the job view publish.
func (m *Monitor) Snapshot() (tokens int, tokS float64, lastProgress time.Time, allowance time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	rate := m.ewma
	if rate == 0 && m.rateWinTok > 0 && !m.rateWinStart.IsZero() {
		if dt := m.last.Sub(m.rateWinStart); dt >= 50*time.Millisecond {
			rate = float64(m.rateWinTok) / dt.Seconds()
		}
	}
	if rate == 0 {
		rate = m.firstDeltaRate
	}
	return m.tokens + m.callTok, rate, m.last, m.allow
}

// CurrentPhase is the liveness phase the run is in.
func (m *Monitor) CurrentPhase() Phase {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.phase
}
