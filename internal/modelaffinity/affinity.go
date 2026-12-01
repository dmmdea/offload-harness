// Package modelaffinity is the process-local admission gate that stops two text
// lanes from thrashing one llama-swap by asking it for different models at once.
//
// THE INCIDENT. The agent seat (qwen3.8-27b) degraded ~4x — 72s to 307s per
// call — because llama-swap was loading a DIFFERENT model into the same serving
// slot while it worked. Every text seat in the default config points at one
// endpoint (agent_model, model, reasoning_model, escalation_model, triage_model,
// vision_model, all on http://127.0.0.1:11436), and llama-swap serializes model
// residency: two lanes naming different models force an evict-and-reload. The
// harness had nothing that serialized by model — the media slot set is media-only,
// gpulease's ClassMedia never covers interactive text, sttclient's inferMu
// guards a different process, pipeline's swapMu guards a timestamp map, and
// internal/mcpserver has no limiter at all.
//
// WHAT THIS DOES. It converts thrash into ordered batching:
//
//   - Requests naming the SAME model on the SAME base proceed concurrently.
//     llama-swap already queues those harmlessly (see pipeline.breakerFailure's
//     design note: "llama-swap QUEUES incoming requests while it loads a
//     model"), so serialising them would be a pure regression. The expensive
//     event is the SWITCH, not the overlap.
//   - A request naming a DIFFERENT model on a base that has in-flight requests
//     parks until they drain, then proceeds. N interleaved switches become one
//     switch per batch.
//
// KEYED ON THE RESOLVED BASE, NEVER ON THE MODEL ALONE. llamaclient's
// resolveEndpoint (internal/llamaclient/lanes.go) can return a different base
// per model — a seat_endpoints pin, a busy-aware cascade_remote_lane, or the
// default. Two models served by two llama-swap instances do not contend at all.
// Keying on the model would serialise lanes that never conflicted; keying on the
// base is what makes the gate match the physical resource. Callers pass the base
// resolveEndpoint already decided — this package never re-decides it.
//
// WHAT IT IS NOT. This is not a GPU lease. internal/gpulease deliberately
// excludes ordinary interactive text ("thousands per day at ~46ms, and leasing
// them is untenable... a known limit, not an oversight"), and that judgement
// stands: a filesystem lease per text request is off the table. This gate is
// two uncontended mutex acquisitions and no allocation on the fast path.
//
// IT DOES, HOWEVER, READ THAT LEASE — never acquire it. Arbitrating text against
// text still let a text lane load a multi-GB model into VRAM a media render had
// just been handed, because the lease's text carve-out left nothing on this side
// to observe it. gpuwait.go closes that: the admissions that can CHANGE llama-swap
// residency (an idle base, a promoted switch) wait for a ClassMedia holder to
// finish, while a request joining the resident model's in-flight batch — which
// cannot move VRAM — never looks at the lease at all. Reading costs one ReadFile,
// not an epoch bump, so the carve-out's reasoning is untouched. Details, and the
// ClassText and pid decisions, live in gpuwait.go.
//
// CROSS-PROCESS LIMIT — STATED PLAINLY, AND ACCEPTED (ADR 0025, Amendment
// 2026-10-14). This gate's registry lives in this process, so the swap itself
// stays per process: two harness processes on one box (an MCP server and a CLI
// invocation, two MCP servers under two editors) that name different models on
// one base cannot see each other's in-flight set, and can still make llama-swap
// switch between them. Making that machine-wide would put the fenced,
// pid-recycle-safe, machine-wide state root gpulease uses on EVERY text call's
// admission path, the cost gpulease refused for text. It is not built, and it
// reopens on a measurement, not a process count: processes with in-flight
// requests naming different models on one base at once, set against the
// switches llama-swap logged for it (the amendment names the sources and the
// shape).
//
// Two halves of this package do answer to the machine, and the limit stops at
// them: the run cap and its line (seatslot.go, over the gpuactivity run
// registry) counts the agent runs of every process on a seat, and the card
// fence (gpuwait.go) reads the lease directory, so a text load waits instead of
// landing on a card a render in another process holds. internal/seatinflight
// counts in-flight requests across processes too, but only for PAIR's display;
// nothing admits or parks on it. What the gate fixes by itself is the common
// case: one harness process with several concurrent lanes inside it (delegate's
// fan-out, the MCP server's concurrent tool calls, the agent loop running beside
// a cascade call).
//
// THE /upstream ROUTES. llama-swap's per-model passthrough (/upstream/{model}/…)
// starts the model it names, and the probes that use it — internal/agent's
// window and pin probes, internal/tokclient's /tokenize, the warm-up, the STT
// client, the KV-slot lane — are not generation requests and do not take this
// gate's per-base admission (a tokenize is a separate request from the
// generation after it, so it could not batch with it anyway). They DO pass the
// machine-wide half since 2026-09-22: upstream.go's AwaitUpstream is the one
// builder of that URL, and under a media or exclusive lease it refuses a
// request for a model that is not resident (ADR 0026, extended 2026-09-22).
package modelaffinity

import (
	"context"
	"fmt"
	"log"
	"sync"
	"time"

	"github.com/dmmdea/offload-harness/internal/seatinflight"
)

// defaultBudget is the per-batch drain allowance used when a caller passes a
// non-positive budget (an http.Client with no Timeout). It matches the config
// default request_timeout_sec = 120 (internal/config.Defaults), so the fallback
// is the same order as the real thing rather than an invented number.
const defaultBudget = 120 * time.Second

// Ticket is the admission a caller holds while its request is in flight. The
// zero Ticket is a no-op, so `defer tk.Release()` is safe on the error path.
//
// end closes the request's seatinflight marker (on-box admissions only): the
// machine-wide count of the harness's own seat requests that fleet-serve's PAIR
// seat watcher subtracts, so a harness job never shows twice in PAIR.
type Ticket struct {
	g   *gate
	end func()
}

// Release ends the caller's in-flight window and, when it was the last of its
// batch, hands the base to whoever is parked. It is safe on a zero Ticket and
// must be called exactly once per successful Admit.
func (t Ticket) Release() {
	if t.end != nil {
		t.end()
	}
	if t.g == nil {
		return
	}
	if base, model, due := t.g.release(); due {
		// The model is resident now (the request that could have loaded it has completed)
		// and nothing else of its batch is in flight: the one moment a seat that raced a
		// lease claim can still get out of the way (seatyield.go). Bounded, and silent
		// unless it acted.
		ctx, cancel := context.WithTimeout(context.Background(), 2*yieldTimeout)
		defer cancel()
		if _, why := YieldIfFenced(ctx, base, model); why != "" {
			log.Printf("model-affinity: %s", why)
		}
	}
}

// waiter is one parked caller. admitted is CLOSED by whoever promotes the
// waiter's batch, and the promoter increments inflight on the waiter's behalf
// before closing — so a waiter that wakes already holds its admission and can
// never be handed a slot that then evaporates.
type waiter struct {
	model    string
	admitted chan struct{}
}

// gate is one llama-swap's serving slot as this process sees it.
//
// INVARIANT (holds whenever mu is not held): inflight == 0 implies len(queue)
// == 0. It is maintained inductively — release() promotes whenever inflight
// reaches zero, and Admit only appends to queue when inflight > 0 (its first
// branch takes the idle case, and by the invariant a non-empty queue already
// implies inflight > 0). This is what makes "park behind the queue" safe: there
// is always someone in flight whose release will come back and promote.
type gate struct {
	mu       sync.Mutex
	current  string // the model this base's in-flight batch names
	inflight int
	// pending counts admissions that have been GRANTED but are still waiting for the
	// machine-wide GPU lease before their request goes out (admitPromoted). While it
	// is above zero the batch's model is not loaded, so inflight > 0 does not imply
	// residency and tryJoin must refuse.
	pending int
	queue   []*waiter
	// mayLoad is set when an on-box admission that could have changed what llama-swap holds
	// resident (an idle base, a promoted switch) was granted, and cleared when the batch
	// drains and the seat-yield check has been taken (release). loadBase is the base it was
	// admitted against. A request joining the resident batch never sets it.
	mayLoad  bool
	loadBase string
}

var (
	registryMu sync.RWMutex
	registry   = map[string]*gate{}
)

// gateFor returns the gate for base, creating it once. The map is keyed by the
// RESOLVED base URL and is bounded by the number of endpoints the process ever
// talks to (one per llama-swap), so it does not grow with traffic.
func gateFor(base string) *gate {
	registryMu.RLock()
	g, ok := registry[base]
	registryMu.RUnlock()
	if ok {
		return g
	}
	registryMu.Lock()
	defer registryMu.Unlock()
	if g, ok = registry[base]; ok {
		return g
	}
	g = &gate{}
	registry[base] = g
	return g
}

// Admit takes an admission for one generation request against base naming
// model, and blocks only when admitting it now would force llama-swap to swap
// models out from under work already in flight.
//
// budget is how long ONE request against this base is allowed to take
// end-to-end — in production the resolved http.Client's Timeout. It is not how
// long the caller waits; it is the unit the wait bound is built from (see
// waitBound). ctx bounds the wait too, and in production it is usually the
// tighter of the two.
//
// On success the caller MUST call Release on the returned Ticket exactly once.
// On failure the error is always a *WaitError.
// Admit is the admission for THIS box's llama-swap: the in-process per-base
// queue below, and before it the machine-wide GPU lease (gpuwait.go), because
// a load here can move VRAM a render or a measurement is using.
func Admit(ctx context.Context, base, model string, budget time.Duration) (Ticket, error) {
	tk, err := admit(ctx, base, model, budget, true)
	if err == nil {
		tk.end = seatinflight.Begin(model)
	}
	return tk, err
}

// AdmitOffBox is Admit for an endpoint that is NOT this machine's llama-swap — a
// cascade remote lane riding a fleet node's door, or a seat pinned to another box
// (register C-41c). The request loads nothing into this box's VRAM, so the
// machine-wide GPU lease has no say over it: it keeps the in-process per-base
// queue (two callers of one remote base still take turns) and skips the card
// wait. Measured 2026-09-15 on 0.125.0: the lane fired and the send then sat
// the full two-minute lease bound at home, and the node never saw a request.
func AdmitOffBox(ctx context.Context, base, model string, budget time.Duration) (Ticket, error) {
	return admit(ctx, base, model, budget, false)
}

func admit(ctx context.Context, base, model string, budget time.Duration, waitCard bool) (Ticket, error) {
	if budget <= 0 {
		budget = defaultBudget
	}
	g := gateFor(base)

	// TWO GATES, IN THIS ORDER. A request that JOINS an in-flight batch of the
	// model llama-swap is serving RIGHT NOW cannot change what is resident, so it
	// is not a load and skips the machine-wide gate entirely — that is what keeps
	// a burst of the resident model from paying a lease read each. Every other
	// outcome (an idle base, or a park that becomes a switch) can move VRAM, so it
	// waits for the card first (gpuwait.go). The wait is taken BEFORE g.mu and
	// never under it: it is seconds-to-minutes and holding mu across it would wedge
	// the base for everyone, including the batch whose drain would end the wait.
	if tk, ok := g.tryJoin(model, waitCard); ok {
		return tk, nil
	}
	// ONE deadline for every lease wait this admission makes. The pre-park wait below
	// and admitPromoted's wait after promotion share it, so an admission that waits,
	// gets in, parks, is promoted and finds the card taken again cannot spend the
	// caller's budget TWICE over. (The park bound is deliberately separate and larger —
	// see waitBound: budget is its unit, not its total.)
	leaseDeadline := time.Now().Add(budget)
	if waitCard {
		if err := awaitCard(ctx, base, model, leaseDeadline); err != nil {
			return Ticket{}, err
		}
	}

	g.mu.Lock()
	// Idle base: take it, name it, go. This is the overwhelmingly common path.
	if g.inflight == 0 {
		g.current = model
		g.inflight = 1
		g.mayLoad, g.loadBase = waitCard, base
		g.mu.Unlock()
		return Ticket{g: g}, nil
	}
	// Running batch of the same model with nobody parked: join it. llama-swap
	// queues these harmlessly and no switch is involved. tryJoin above already
	// took this case for everyone who could; it is re-tested because awaitCard
	// released the lock in between and the base may have become joinable while we
	// waited — dropping it would park a request that no longer needs to.
	if g.current == model && len(g.queue) == 0 {
		g.inflight++
		g.mu.Unlock()
		return Ticket{g: g}, nil
	}
	// Park. Snapshot what we are waiting behind for the error message, and fix
	// the bound now — it is wall-clock from this instant and is never extended
	// by later progress.
	ahead := g.batchesAheadLocked()
	bound := waitBound(ahead, budget)
	held, live := g.current, g.inflight
	w := &waiter{model: model, admitted: make(chan struct{})}
	g.queue = append(g.queue, w)
	g.mu.Unlock()

	start := time.Now()
	timer := time.NewTimer(bound)
	defer timer.Stop()
	var cause error
	select {
	case <-w.admitted:
		return admitPromoted(ctx, g, base, model, leaseDeadline, waitCard)
	case <-timer.C:
		cause = context.DeadlineExceeded
	case <-ctx.Done():
		cause = ctx.Err()
	}

	// Withdraw. The re-check under the lock is not decoration: a promotion can
	// close admitted between our wake-up and our acquiring mu, and that
	// promotion already incremented inflight for us. Dropping it there would
	// leak a slot that nobody ever releases and wedge the base permanently.
	g.mu.Lock()
	select {
	case <-w.admitted:
		g.mu.Unlock()
		return admitPromoted(ctx, g, base, model, leaseDeadline, waitCard)
	default:
	}
	for i, x := range g.queue {
		if x == w {
			g.queue = append(g.queue[:i], g.queue[i+1:]...)
			g.queue = g.queue[:len(g.queue):len(g.queue)]
			break
		}
	}
	g.mu.Unlock()
	return Ticket{}, &WaitError{
		Base:         base,
		Want:         model,
		Held:         held,
		InFlight:     live,
		BatchesAhead: ahead,
		Waited:       time.Since(start),
		Bound:        bound,
		cause:        cause,
	}
}

// tryJoin takes an admission ONLY in the case that provably cannot change what
// llama-swap holds resident: a batch of this very model already in flight with
// nobody parked behind it. It is Admit's join branch, hoisted so the question "is
// this admission a LOAD?" can be answered before the machine-wide wait.
//
// The `len(g.queue) == 0` half is the anti-starvation barrier and is load-bearing:
// without it a steady stream of the resident model would keep inflight above zero
// forever and the parked switch would never run. It also CLOSES the batch at the
// instant someone parks, which is what makes waitBound provable.
//
// The `pending == 0` half is what keeps "provably resident" TRUE. A promoted batch
// increments inflight before its members have sent anything, and while any of them
// is still waiting for the card (admitPromoted) the model it names is NOT loaded —
// so a joiner reading inflight > 0 would be joining a batch whose load has not
// happened, slip past the machine-wide gate, and force exactly the load the promoted
// waiter is waiting to avoid. Every other window here is an unavoidable
// check-then-act race against a lease taken a microsecond later; this one is not,
// because the gate KNOWS the card is held while pending > 0.
func (g *gate) tryJoin(model string, waitCard bool) (Ticket, bool) {
	g.mu.Lock()
	joinable := g.inflight > 0 && g.pending == 0 && g.current == model && len(g.queue) == 0
	if !joinable {
		g.mu.Unlock()
		return Ticket{}, false
	}
	if !waitCard {
		g.inflight++
		g.mu.Unlock()
		return Ticket{g: g}, true
	}
	g.mu.Unlock()

	// Check Meta.Clearing outside g.mu so filesystem/card-table reads never block
	// releases on this base. If an active media/exclusive lease is actively
	// clearing this model off its cards, refuse the join so the caller queues at
	// awaitCard instead of keeping the in-flight batch alive indefinitely.
	if isClearing(model) {
		return Ticket{}, false
	}

	g.mu.Lock()
	defer g.mu.Unlock()
	if g.inflight > 0 && g.pending == 0 && g.current == model && len(g.queue) == 0 {
		g.inflight++
		return Ticket{g: g}, true
	}
	return Ticket{}, false
}

// admitPromoted completes a promoted waiter's admission.
//
// A promotion is a model SWITCH — the one event that pulls new weights into VRAM —
// and the card can have been taken by a render at any point during the park, so the
// machine-wide gate is RE-READ here rather than trusted from park time. Trusting it
// would leave a hole exactly one batch-drain wide, and the direction of that hole is
// "text loads a model on top of a running render", which is the defect being fixed.
//
// The admission is held while we wait, which is correct: nobody else should be
// loading either, and the wait shares ONE deadline with this caller's earlier
// pre-park wait, so the base is wedged for no longer than one ordinary request would
// have wedged it. An exhausted wait gives the admission back, which promotes the next
// batch — so a held card drains the queue with one honest error each rather than
// silently stalling it.
//
// pending is raised for the whole wait so tryJoin cannot hand this batch's model to
// a newcomer while its load has not happened yet — see tryJoin.
func admitPromoted(ctx context.Context, g *gate, base, model string, deadline time.Time, waitCard bool) (Ticket, error) {
	tk := Ticket{g: g}
	g.mu.Lock()
	g.pending++
	g.mu.Unlock()
	var err error
	if waitCard {
		err = awaitCard(ctx, base, model, deadline)
	}
	g.mu.Lock()
	g.pending--
	g.mu.Unlock()
	if err != nil {
		tk.Release()
		return Ticket{}, err
	}
	// A promotion is a model SWITCH: the load this admission is about to cause is the one a
	// lease claim can race.
	g.mu.Lock()
	g.mayLoad, g.loadBase = waitCard, base
	g.mu.Unlock()
	return tk, nil
}

// batchesAheadLocked counts the model switches that must happen before this
// caller can run: the batch in flight, plus one per DISTINCT model already
// parked. Because the barrier in Admit stops anyone joining or jumping the
// queue once a waiter exists, this count can only shrink after it is taken —
// which is what lets waitBound be a fixed wall-clock figure rather than one
// that resets on progress.
func (g *gate) batchesAheadLocked() int {
	n := 0
	if g.inflight > 0 {
		n++
	}
	seen := make(map[string]struct{}, len(g.queue))
	for _, w := range g.queue {
		if _, dup := seen[w.model]; dup {
			continue
		}
		seen[w.model] = struct{}{}
		n++
	}
	return n
}

// waitBound is the wall-clock ceiling on one park, fixed at park time.
//
// WHY THIS IS SUFFICIENT, not a guess. Each batch ahead drains within one
// budget of the moment it starts: every member of a batch is a single HTTP
// request bounded by that same budget (http.Client.Timeout covers the body read
// too), and the barrier means a batch takes no new members after a waiter
// parks. So batchesAhead x budget covers every drain this caller must wait
// through, and the extra budget is slack for the hand-off itself. If the wait
// still exhausts, no amount of further waiting helps: a release was lost, which
// is a defect to report, not congestion to sit through.
func waitBound(batchesAhead int, budget time.Duration) time.Duration {
	if batchesAhead < 0 {
		batchesAhead = 0
	}
	return time.Duration(batchesAhead+1) * budget
}

// release ends one admission and, when the batch is empty, promotes the next. due reports
// that the batch which may have loaded its model has now fully drained with nobody promoted
// into its place: the seat yield check (seatyield.go) is owed for (base, model), once.
func (g *gate) release() (base, model string, due bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.inflight > 0 {
		g.inflight--
	}
	if g.inflight == 0 {
		g.promoteLocked()
	}
	if g.inflight == 0 && g.mayLoad {
		g.mayLoad = false
		return g.loadBase, g.current, true
	}
	return "", "", false
}

// promoteLocked hands an idle base to the oldest parked caller and to every
// other parked caller naming the SAME model — one switch, then as much
// concurrency as that model has waiting.
//
// Fairness comes from taking the model from the HEAD of the queue: the oldest
// waiter is always in the promoted batch, so every waiter reaches the head in
// bounded time and no lane can be starved by a busier one. Sweeping the whole
// queue for that model (rather than only a contiguous run) maximises batching
// without touching that guarantee, because it never changes WHICH model goes
// next.
func (g *gate) promoteLocked() {
	if len(g.queue) == 0 {
		return
	}
	next := g.queue[0].model
	g.current = next
	kept := g.queue[:0]
	for _, w := range g.queue {
		if w.model == next {
			g.inflight++
			close(w.admitted)
			continue
		}
		kept = append(kept, w)
	}
	for i := len(kept); i < len(g.queue); i++ {
		g.queue[i] = nil // drop references so promoted waiters can be collected
	}
	g.queue = kept
}

// WaitError is the outcome of an exhausted admission wait. It is a distinct
// type, with the base, the model wanted, and the model that held the slot,
// because "timed out" alone sends the reader looking at the model instead of at
// the contention that actually happened.
type WaitError struct {
	Base         string // the resolved llama-swap base the wait was on
	Want         string // the model this request named
	Held         string // the model whose batch held the base when we parked
	InFlight     int    // how many requests that batch had, when we parked
	BatchesAhead int    // model switches that had to happen before ours
	Waited       time.Duration
	Bound        time.Duration
	cause        error // context.DeadlineExceeded (our bound) or the caller's ctx.Err()
}

// Error names the contention. It deliberately contains the word "timeout":
// internal/pipeline.classifyErr buckets infra errors by substring and files
// anything unrecognised as "other", and an exhausted affinity wait is
// congestion, which that classifier spells "timeout". The wording is pinned by
// test so a reword cannot silently reclassify it in the ledger.
func (e *WaitError) Error() string {
	return fmt.Sprintf(
		"model-affinity timeout after %s (bound %s) on %s: wanted model %q, but %q held the serving slot with %d request(s) in flight and %d model switch(es) queued ahead",
		e.Waited.Round(time.Millisecond), e.Bound, e.Base, e.Want, e.Held, e.InFlight, e.BatchesAhead)
}

// Unwrap exposes the cause so errors.Is(err, context.DeadlineExceeded) and
// errors.Is(err, context.Canceled) keep working for callers that branch on them.
func (e *WaitError) Unwrap() error { return e.cause }

// queueDepth and inFlight are test observation points: they let a test prove a
// waiter has REACHED the gate before advancing, instead of sleeping and hoping.
// Not part of the production surface.
func queueDepth(base string) int {
	g := gateFor(base)
	g.mu.Lock()
	defer g.mu.Unlock()
	return len(g.queue)
}

func inFlight(base string) int {
	g := gateFor(base)
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.inflight
}

func pendingLoads(base string) int {
	g := gateFor(base)
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.pending
}
