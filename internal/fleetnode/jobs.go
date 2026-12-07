// Package fleetnode implements the node side of fleet-dispatcher CONTRACT.md v2:
// health / ack-then-poll dispatch / job status, with measured VRAM footprints.
// This file is the job store — the ack-then-poll heart of the dispatch contract:
// a POST acks in milliseconds (202 accepted) and the render runs in a tracked
// goroutine; pollers read state until it turns terminal (done|error). Once acked,
// a job is OURS FOREVER (never re-dispatched), so shutdown marks survivors
// terminal rather than losing them — pollers always reach a terminal state.
//
// ADMIT-THEN-SCHEDULE (0.100.0). Accept used to BE start: it wrote the record
// and immediately launched the run, so `accepted` lasted microseconds, nothing
// ever waited, and the node's one cap (fleet_max_queue_depth) bounded
// SIMULTANEOUS EXECUTION while being named, documented and read as a backlog.
// A node at "depth 31" was 31 inferences at once against a single llama-swap
// endpoint. Accept now ADMITS — a record plus a place in a FIFO — and a single
// scheduler goroutine claims jobs only while a slot is free, so `accepted` is a
// real state a job can sit in and the two limits are independent:
//
//	backlog     — Jobs never enforces it. Admission is the SERVER's gate
//	              (fleet_max_queue_depth over QueueDepth), unchanged from
//	              0.99.0, so the refusal boundary did not move.
//	concurrency — maxConcurrent here, and only here. <= 0 = unlimited, which
//	              reproduces the pre-0.100.0 goroutine-per-job behaviour
//	              through this same code path (no second branch that only the
//	              unlimited config would ever execute).
//
// Poll semantics are UNTOUCHED: same ids, same idempotent re-ack, same
// write-once terminal states, same TTL janitor. The only difference a poller
// can observe is that `accepted` may now legitimately last a while.
package fleetnode

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/dmmdea/offload-harness/internal/core"
)

// JobState is the contract's job lifecycle: accepted → running → done|error.
type JobState string

const (
	JobAccepted JobState = "accepted"
	JobRunning  JobState = "running"
	JobDone     JobState = "done"
	JobError    JobState = "error"
)

// JobView is a read-only copy of a job's externally visible state (the wire's
// `state` / `data` / `error` fields are shaped by the server layer).
type JobView struct {
	ID    string
	State JobState
	Data  json.RawMessage
	Error string
	// ErrClass is the err_class the failed run's lane filed its deferral under (core.Meta.ErrClass: gpu_busy,
	// gpu_queued, timeout, ...), "" for a job that did not fail or whose failure carried none. It rides the
	// poll beside Error as `err_class`, so the box that asked can tell a call another job held back from one
	// that ran and broke without reading the reason's words (see classedError).
	ErrClass string
	// Agent marks a job created by an AGENT dispatch (AcceptAgent). The server
	// keys /fleet/jobs/{id} bearer auth on it, together with Gated (a job of
	// any other task type is gated too); Agent alone says which rows of the
	// jobs feed are agent runs. Never serialized to the wire: jobWire's shape
	// is unchanged.
	Agent bool
	// WallSec (register D-116) is the wall the RUNNING job is executing under,
	// as the executing lane reported it (core.ReportWall). 0 = not reported
	// yet, or a lane that reports none. It rides the per-job poll payload so a
	// delegator polling a timeout_auto contract can bound its own clock by the
	// node's sized wall instead of by the wire cap — the node's wall is
	// authoritative, and a delegator must never abandon a job the node is
	// still running inside it.
	WallSec int
	// Progress (0.131.0, liveness walls) is the run's last liveness report
	// (core.ReportProgress), published WHILE THE JOB RUNS so the delegator
	// polls on progress rather than on a clock. nil until the lane reports one.
	Progress *core.LiveProgress
	// Gated marks a job whose poll rides the SAME bearer rule as an agent
	// job without being one (0.116.0: the vision lane — its result is the
	// caller's image judged in prose; every task type since, see tokenGated). Kept apart from Agent so the jobs feed
	// still says truthfully which rows are agent runs. Never serialized.
	Gated bool
	// Task/Model/AcceptedAt/StartedAt/FinishedAt are the /fleet/jobs feed's
	// metadata — populated for Recent's callers only. /fleet/jobs/{id} (Get)
	// does not fill them: that route's shape (jobWire) is unchanged, so they
	// stay zero there rather than grow a wire field nothing reads.
	Task                              string
	Model                             string
	AcceptedAt, StartedAt, FinishedAt time.Time
}

// job is the mutable store entry; guarded by Jobs.mu.
type job struct {
	state      JobState
	data       json.RawMessage
	err        string
	errClass   string             // the err_class beside err (classedError); "" = none
	agent      bool               // created via AcceptAgent → poll auth applies (server.go handleJob)
	gated      bool               // AcceptSpec.Gated → poll auth applies without the agent marker (vision lane)
	terminalAt time.Time          // set when state turns done|error; drives ttl eviction
	wallSec    int                // the wall the run reported (register D-116); 0 = none reported
	progress   *core.LiveProgress // the run's last liveness report (0.131.0); nil = none yet
	// task/model/acceptedAt/startedAt/finishedAt are the /fleet/jobs feed's
	// metadata (see AcceptSpec). Written under mu exactly like every other
	// field here: acceptedAt in Admit, startedAt in claimLocked's
	// accepted→running flip, finishedAt in finish.
	task, model                       string
	acceptedAt, startedAt, finishedAt time.Time
	// run is the work itself, parked on the RECORD (not alongside the id in
	// the pending FIFO) because the FIFO holds ids: an id whose record was
	// drain-marked or evicted between admission and claim must be skippable by
	// looking the record up, and a closure held in a parallel structure would
	// outlive it. Cleared at claim so a long-lived terminal entry stops
	// pinning the request's materialized payload for the whole TTL window.
	run func(context.Context) (json.RawMessage, error)
	// onDropped releases resources that were materialized for a job which then
	// NEVER RAN. Its existence is a direct consequence of the split: the
	// server parks its temp-file cleanup in a `defer` inside run, which was
	// airtight while Accept was start (every admitted job's closure executed)
	// and leaks the moment a job can be marked terminal without its closure
	// ever being called. Cleared at claim — from then on the run's own defer
	// owns the cleanup and calling both would double-free.
	onDropped func()
	// onEvict is AcceptSpec.OnEvict.
	onEvict func()
	// capped records whether this job's EXECUTION counts against
	// maxConcurrent. See AcceptSpec.Uncapped.
	capped bool
	// band / tenant are the scheduling keys (0.113.18): see AcceptSpec.Band and
	// AcceptSpec.Tenant. Read by claimLocked only.
	band   int
	tenant string
	// leased marks a job whose dispatcher POLLS for it (AcceptSpec.PollLeased):
	// only such a job can be abandoned by a poller that went away, so only such
	// a job is ever reaped or has its wall discounted (ADR 0064).
	leased bool
	// polledAt is when a poller last looked at the job while it was not yet
	// terminal (Touch, or a long poll parked on it); Admit seeds it with
	// acceptedAt. It is never written once the job is terminal, so a late look
	// (a recovery pass an hour on) cannot make a finished ghost look polled.
	polledAt time.Time
	// waiters counts the long polls parked on the job right now: a poller that
	// is blocked in WaitTerminal is polling by definition, whatever the lease.
	waiters int
}

// Scheduling bands (0.113.18). A band is an integer priority the CALLER
// stamps on the dispatch (`priority` in the envelope); the store orders its
// backlog by band first. The bands are deliberately few:
//
//	BandSheddable (-1)  measurement / gate traffic. Admitted only into an IDLE
//	                    execution slot (the server's shed rule, IdleSlot) and,
//	                    once admitted, claimed after every band-0 job — unless
//	                    it has waited bandAgingAfter, at which point it is
//	                    treated as band 0 so a busy node cannot starve it forever.
//	BandNormal (0)      production digests, reviews, research: the default, and
//	                    what every pre-0.113.18 delegator sends (no field).
//	BandUrgent (+1)     reserved for an interactive caller; claimed first.
//
// Anything outside [BandSheddable, BandUrgent] is clamped (ClampBand): a
// caller cannot buy an arbitrarily high band, and a typo cannot shed itself.
//
// The vocabulary is core's (core.Band*, core.ClampBand) — the delegator stamps
// it and this store reads it; the aliases keep this package's own text honest.
const (
	BandSheddable = core.BandSheddable
	BandNormal    = core.BandNormal
	BandUrgent    = core.BandUrgent
	// bandAgingAfter is how long a sheddable job waits in the backlog before it
	// is claimed as if it were band 0 (aging, DriftSched-style): 60 s.
	bandAgingAfter = 60 * time.Second
)

// ClampBand is core.ClampBand.
func ClampBand(b int) int { return core.ClampBand(b) }

// Jobs is the concurrency-safe ack-then-poll job store AND its scheduler.
// Terminal results are retained for ttl (contract: ≥ a few minutes; we run 1h)
// and swept by a janitor goroutine. DrainAndStop is the shutdown path.
//
// Every mutable field is guarded by mu — there is exactly one mutex here, and
// cond locks that same one, so no lock ordering exists to get wrong. Three
// goroutine kinds touch this struct: the janitor (sweep), the scheduler
// (schedule), and one execute per running job. The only lock-free read is
// maxConcurrent, which is written once in the constructor before any of them
// is started and never again.
type Jobs struct {
	mu sync.RWMutex
	// cond carries every event the scheduler waits on: work admitted, a slot
	// freed, drain begun. It locks the SAME mu that guards the map, so "is
	// there a claimable job?" is answered against the very state the claim
	// then mutates — there is no window between deciding and claiming.
	cond     *sync.Cond
	m        map[string]*job
	pending  []string // FIFO of admitted-but-unclaimed ids (order = arrival)
	draining bool

	ttl time.Duration
	now func() time.Time // injectable clock (janitor tests)

	// maxConcurrent bounds how many jobs EXECUTE at once; <= 0 = unlimited.
	maxConcurrent int

	wg     sync.WaitGroup  // tracks in-flight run goroutines
	ctx    context.Context // handed to every run; cancelled at drain timeout
	cancel context.CancelFunc

	stopJanitor chan struct{}
	stopOnce    sync.Once

	// onFinish, when set, is called (outside the lock) each time a job reaches a
	// terminal state — the store steward counts turns with it (0.113.16).
	onFinish func()
	// onSweep, when set, runs after every janitor sweep (outside the lock): the server hangs the
	// stt transcript retention sweep on the janitor's tick.
	onSweep func()

	// served is the tenant round-robin state (0.113.18): tenant → the claim
	// sequence number at which that tenant was LAST handed a slot. claimLocked
	// prefers, within a band, the claimable tenant with the SMALLEST value —
	// never served (absent, 0) first — so one session's 8-spread cannot hold
	// every slot while another session's first contract waits behind it.
	// claimSeq is the monotonic counter it is stamped from. Pruned by sweep.
	served   map[string]uint64
	claimSeq uint64
	// agingAfter is bandAgingAfter, on the struct so tests can shorten it.
	agingAfter time.Duration

	// pollLease is how long an `accepted` PollLeased job may go unpolled before
	// it counts as abandoned (SetPollLease); <= 0 = no lease, nothing is ever
	// reaped or discounted. Guarded by mu like every other mutable field.
	pollLease time.Duration

	// withdrawnTotal / reapedTotal count the jobs this process took out of the
	// backlog without running them: a delegator withdrew one (Withdraw, the call that
	// flipped it, not a repeat) or the reaper took one. Drain is neither and is not
	// counted. Guarded by mu; read through TakenBack.
	withdrawnTotal, reapedTotal int
}

// DefaultPollLease is the poll lease a store built by NewJobs starts with:
// five times the slowest healthy poll gap (a long poll parks up to
// MaxJobWaitSec and the delegator sleeps a few seconds between polls), so a
// job that is being polled can never be mistaken for a ghost.
const DefaultPollLease = 60 * time.Second

// OnFinish registers fn to run after every job reaches a terminal state. It is
// called outside the store's lock and must return quickly; anything slow (the
// steward's directory scan) is the callee's job to move off the goroutine.
func (j *Jobs) OnFinish(fn func()) {
	j.mu.Lock()
	j.onFinish = fn
	j.mu.Unlock()
}

// OnSweep registers fn to run after every janitor sweep (the 5-minute tick, and any direct sweep).
// It is called outside the store's lock and must return quickly.
func (j *Jobs) OnSweep(fn func()) {
	j.mu.Lock()
	j.onSweep = fn
	j.mu.Unlock()
}

// NewJobs builds a store whose terminal entries live for ttl, with the janitor
// sweeping every 5 minutes (the spec's cadence). maxConcurrent bounds how many
// admitted jobs execute at once (<= 0 = unlimited); the rest wait in accepted.
func NewJobs(ttl time.Duration, maxConcurrent int) *Jobs {
	j := newJobs(ttl, time.Now, 5*time.Minute, maxConcurrent)
	// The production store starts with the default lease; the serve verb narrows
	// or turns it off from config (fleet_poll_lease_sec) through SetPollLease.
	j.SetPollLease(DefaultPollLease)
	return j
}

// newJobs is NewJobs with an injectable clock + janitor tick (unit-testable).
func newJobs(ttl time.Duration, now func() time.Time, janitorTick time.Duration, maxConcurrent int) *Jobs {
	ctx, cancel := context.WithCancel(context.Background())
	j := &Jobs{
		m:             map[string]*job{},
		ttl:           ttl,
		now:           now,
		maxConcurrent: maxConcurrent,
		ctx:           ctx,
		cancel:        cancel,
		stopJanitor:   make(chan struct{}),
		served:        map[string]uint64{},
		agingAfter:    bandAgingAfter,
	}
	j.cond = sync.NewCond(&j.mu)
	go j.janitor(janitorTick)
	// The reaper's tick is read HERE, in the caller's goroutine, and handed to the
	// loop as a value: reapEvery is a package var a test compresses, and a read
	// from the spawned goroutine has no happens-before edge to that write (a data
	// race under -race for any test that builds a store after one that compressed
	// it). janitorTick above is a parameter for the same reason.
	go j.reapLoop(reapEvery)
	go j.schedule()
	return j
}

// MaxConcurrent reports the store's execution limit; 0 = unlimited. Published
// in health so a delegator can see a node's CAPACITY, not just its depth.
// Lock-free by construction: maxConcurrent is immutable once NewJobs returns.
func (j *Jobs) MaxConcurrent() int {
	if j.maxConcurrent < 0 {
		return 0
	}
	return j.maxConcurrent
}

// Counts splits the in-flight population health used to report as one number:
// queued = admitted but not yet executing (state accepted), running = executing
// (state running). Terminal entries are results awaiting pollers, not load, and
// count as neither. QueueDepth is defined as their sum, so the published
// queue_depth can never drift from the split published beside it.
// RunningCapped is the count of executing jobs that COUNT AGAINST
// fleet_max_concurrent_jobs — the same set IdleSlot measures against the cap
// (runningCappedLocked). Saturation's score must be computed from this, not
// from Counts' all-jobs running: the two disagree whenever an uncapped job
// (a render, an stt, a pipeline route) is executing, and a node could then
// publish score 1.0 and idle_slot true in one payload (2026-09-07 audit).
// jobsHealthSnapshot is a single consistent point-in-time read of all job store
// counters / state that /fleet/health publishes, taken under one RLock instead
// of eight separate lock acquisitions.
type jobsHealthSnapshot struct {
	queued             int
	running            int
	cappedQueued       int
	cappedRunning      int
	withdrawn          int
	reaped             int
	maxConcurrent      int
	draining           bool
	idleSlot           bool
	finishedAgentWalls []time.Duration
}

func (j *Jobs) healthSnapshot(recentAgentN int) jobsHealthSnapshot {
	j.mu.RLock()
	defer j.mu.RUnlock()
	type wallRow struct {
		at   time.Time
		wall time.Duration
	}
	s := jobsHealthSnapshot{
		withdrawn:     j.withdrawnTotal,
		reaped:        j.reapedTotal,
		maxConcurrent: j.maxConcurrent,
		draining:      j.draining,
	}
	var rows []wallRow
	for _, jb := range j.m {
		switch jb.state {
		case JobAccepted:
			s.queued++
			if jb.capped {
				s.cappedQueued++
			}
		case JobRunning:
			s.running++
			if jb.capped {
				s.cappedRunning++
			}
		}
		if !jb.agent || jb.finishedAt.IsZero() || jb.startedAt.IsZero() {
			continue
		}
		if j.pollLease > 0 && jb.leased && jb.finishedAt.Sub(jb.polledAt) > j.pollLease {
			continue
		}
		if w := jb.finishedAt.Sub(jb.startedAt); w > 0 {
			rows = append(rows, wallRow{at: jb.finishedAt, wall: w})
		}
	}
	s.idleSlot = s.cappedQueued == 0 && (j.maxConcurrent <= 0 || s.cappedRunning < j.maxConcurrent)
	if len(rows) > 0 {
		sort.SliceStable(rows, func(a, b int) bool { return rows[a].at.After(rows[b].at) })
		if recentAgentN > 0 && len(rows) > recentAgentN {
			rows = rows[:recentAgentN]
		}
		s.finishedAgentWalls = make([]time.Duration, 0, len(rows))
		for _, r := range rows {
			s.finishedAgentWalls = append(s.finishedAgentWalls, r.wall)
		}
	}
	return s
}

func (j *Jobs) RunningCapped() int {
	j.mu.RLock()
	defer j.mu.RUnlock()
	return j.runningCappedLocked()
}

func (j *Jobs) Counts() (queued, running int) {
	j.mu.RLock()
	defer j.mu.RUnlock()
	for _, jb := range j.m {
		switch jb.state {
		case JobAccepted:
			queued++
		case JobRunning:
			running++
		}
	}
	return queued, running
}

// CountsCapped is Counts restricted to jobs that COUNT AGAINST
// fleet_max_concurrent_jobs — the same set RunningCapped/runningCappedLocked
// and IdleSlot measure against the cap. A queue-wait ESTIMATE (register S-04)
// must be computed from this, not from Counts' all-jobs split: an uncapped
// job (a render, an stt, a pipeline route) never waits behind maxConcurrent,
// so mixing it into the numerator the same way saturationOf's fix and
// IdleSlot's fix both already avoid would inflate the estimate for backlog
// that was never contending for a capped worker slot. 4 idle agent slots
// behind 10 running uncapped renders must read as an idle agent lane, not a
// 90s wait.
func (j *Jobs) CountsCapped() (queued, running int) {
	j.mu.RLock()
	defer j.mu.RUnlock()
	for _, jb := range j.m {
		if !jb.capped {
			continue
		}
		switch jb.state {
		case JobAccepted:
			queued++
		case JobRunning:
			running++
		}
	}
	return queued, running
}

// AcceptSpec carries the per-admission facts the store needs but cannot infer
// from the run closure. It exists so the three flags stay ORTHOGONAL: there is
// no Accept-method-per-combination to keep in sync, and adding a fourth fact
// later does not multiply the API surface.
type AcceptSpec struct {
	// Agent marks a job created by an AGENT dispatch, which the server's
	// poll-auth gate keys on. The marker lives ON the job record — not in a
	// server-side id set — so it is written atomically with creation (no window
	// where a poller can observe the job before it is marked) and is evicted
	// WITH the record (an id set would outlive the janitor and leak forever).
	Agent bool
	// Gated applies the agent lane's poll-auth rule to a job that is NOT an
	// agent run (JobView.Gated) — the vision lane sets it.
	Gated bool
	// Uncapped exempts this job's EXECUTION from maxConcurrent. The exemption
	// is for lanes that already serialize themselves and whose work never
	// touches the shared llama-swap text endpoint the cap exists to protect —
	// see the server's concurrencyCapped for the rule and the reasoning. An
	// uncapped job still occupies backlog (queue_depth) exactly like any other,
	// so the node's admission ceiling still bounds it.
	Uncapped bool
	// OnDropped is invoked EXACTLY ONCE if this job is admitted and then never
	// runs — today, only when drain marks it ErrNeverStarted. It is the seam
	// that keeps the server's "temp files live exactly as long as the job"
	// promise true now that admission and execution are separate. Never called
	// for a job that was claimed: the run's own defer owns cleanup from then on.
	OnDropped func()
	// OnEvict is invoked once, outside the store's lock, when the janitor evicts this job's record
	// after its terminal state outlived the ttl. It is where a job releases what it left on disk for
	// its poller (an stt upload's transcript files), so the record and its outputs do not outlive
	// one another by more than a janitor tick.
	OnEvict func()
	// Task/Model are the /fleet/jobs feed's metadata (see JobView). Task is
	// the dispatch's task_type verbatim; Model is the agent seat for
	// core.TaskAgentRun (the seat is the meaningful "model" for an agent run,
	// not the caller's model_family) and env.ModelFamily otherwise. Both are
	// display-only — nothing in this package branches on them.
	Task, Model string
	// Band is the scheduling band (BandSheddable / BandNormal / BandUrgent;
	// callers pass it through ClampBand). The backlog is claimed highest band
	// first; a sheddable job ages into band 0 after bandAgingAfter.
	Band int
	// Tenant identifies the DELEGATOR (one MCP server = one Claude session, or
	// one CLI process) so the claim order can round-robin across tenants within
	// a band. Empty = one anonymous tenant, which is exactly the pre-0.113.18
	// behaviour (pure arrival order) for a fleet of older delegators.
	Tenant string
	// PollLeased marks a job whose dispatcher polls for its result: a pushed
	// agent dispatch. The store then treats a job that sits `accepted` with
	// nobody polling it for the poll lease as abandoned, and skips, reaps and
	// stops counting it (ADR 0064). It is NOT set for a job the pull queue
	// claimed (its result travels by ack, nobody polls this node for it), nor
	// for media and vision jobs, whose pollers are other clients with cadences
	// this node does not control.
	PollLeased bool
}

// IdleSlot reports whether a job admitted RIGHT NOW would start at once: the
// CAPPED backlog is empty and a capped execution slot is free (or execution
// is unlimited). It is the server's shed predicate for BandSheddable
// dispatches — measurement traffic takes only capacity nobody is queued for —
// and health publishes it as saturation.idle_slot so a delegator can read the
// same answer before it dispatches.
//
// Only a CAPPED queued job counts (register S-20), mirroring claimLocked's
// own "jb.capped && full" skip: an uncapped job (AcceptSpec.Uncapped — a
// render, an stt, a pipeline route whose work never touches the shared
// llama-swap endpoint the cap protects) never waits behind maxConcurrent, so
// one sitting in the backlog does not mean a NEW sheddable job would queue
// behind it either.
func (j *Jobs) IdleSlot() bool {
	j.mu.RLock()
	defer j.mu.RUnlock()
	for _, jb := range j.m {
		if jb.state == JobAccepted && jb.capped {
			return false
		}
	}
	return j.maxConcurrent <= 0 || j.runningCappedLocked() < j.maxConcurrent
}

// Accept ADMITS id — it records the job as `accepted` and queues it for the
// scheduler — returning immediately (the ack). It does NOT start the run: that
// happens when an execution slot frees, which may be at once or may be a while
// (see schedule). Before 0.100.0 this function was the start, which is exactly
// why the node had no queue.
//
// Idempotent: an id already present — in ANY state — returns false and never
// starts a second run (the contract's duplicate-POST rule). During drain it
// refuses all new work (false; the server maps that to 503 via Draining()).
// Accept never enforces a backlog limit; admission is the server's gate.
func (j *Jobs) Accept(id string, run func(context.Context) (json.RawMessage, error)) (created bool) {
	return j.Admit(id, AcceptSpec{}, run)
}

// AcceptAgent is Accept for a job created by an AGENT dispatch.
func (j *Jobs) AcceptAgent(id string, run func(context.Context) (json.RawMessage, error)) (created bool) {
	return j.Admit(id, AcceptSpec{Agent: true}, run)
}

// Admit is Accept with the full per-job spec; Accept/AcceptAgent are its two
// common shapes.
// OnDropped is deliberately NOT invoked when Admit returns false. A refusal
// (drain, duplicate id) never took ownership of anything, and the caller is
// still holding its own cleanup at that point — handleDispatch calls it right
// there on the refusal path, and has since before this store had a queue.
// Firing the hook here as well would free the same temp files twice and split
// ownership across two layers for one resource; "admitted and then never ran"
// stays the hook's ONLY meaning.
func (j *Jobs) Admit(id string, spec AcceptSpec, run func(context.Context) (json.RawMessage, error)) (created bool) {
	created, _, _, _ = j.AdmitBounded(id, spec, 0, nil, run)
	return created
}

// AdmitBounded is Admit with an optional atomic queue-depth cap checked under
// the store mutex: concurrent dispatches cannot race past queueLimit.
// When queueLimit > 0 and accepted+running >= queueLimit (after draining and
// duplicate checks so known jobs still re-ack idempotently), AdmitBounded
// refuses with queueFull=true and returns the exact depth and cappedDepth seen
// under the lock. onAdmitted, if non-nil, runs under the lock after insertion
// and before waking workers so a queued card frame can never trail a terminal
// one and is never emitted on a refusal.
func (j *Jobs) AdmitBounded(id string, spec AcceptSpec, queueLimit int, onAdmitted func(), run func(context.Context) (json.RawMessage, error)) (created bool, queueFull bool, depth int, cappedDepth int) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.draining {
		return false, false, 0, 0
	}
	if _, exists := j.m[id]; exists {
		return false, false, 0, 0
	}
	if queueLimit > 0 {
		for _, jb := range j.m {
			if jb.state == JobAccepted || jb.state == JobRunning {
				depth++
				if jb.capped {
					cappedDepth++
				}
			}
		}
		if depth >= queueLimit {
			return false, true, depth, cappedDepth
		}
	}
	j.m[id] = &job{
		state:      JobAccepted,
		agent:      spec.Agent,
		gated:      spec.Gated,
		capped:     !spec.Uncapped,
		run:        run,
		onDropped:  spec.OnDropped,
		onEvict:    spec.OnEvict,
		task:       spec.Task,
		model:      spec.Model,
		acceptedAt: j.now(),
		band:       ClampBand(spec.Band),
		tenant:     spec.Tenant,
		leased:     spec.PollLeased,
	}
	// The lease clock starts at admission: a job nobody ever polls is a ghost
	// from the moment it is admitted, and must not need a first poll to age.
	j.m[id].polledAt = j.m[id].acceptedAt
	j.pending = append(j.pending, id)
	if onAdmitted != nil {
		onAdmitted()
	}
	j.cond.Broadcast() // wake the scheduler: there is work
	return true, false, depth + 1, cappedDepth
}

// The wire's two terminal errors for a job that was taken out of the backlog
// without ever running. Like ErrNeverStarted they are DIFFERENT FACTS from
// "interrupted": nothing ran, so a delegator that reads one may re-place the
// work with no risk of a double run. Stable prefixes: a delegator or an
// operator may key on them.
const (
	// ErrWithdrawn: the job's own delegator asked for it back (Withdraw).
	ErrWithdrawn = "withdrawn: its delegator gave the job up before it started"
	// ErrReaped: nobody polled the job for the poll lease (reap).
	ErrReaped = "reaped: nothing polled this accepted job within the poll lease, so it never started"
)

// WithdrawnState is the `state` a successful DELETE /fleet/jobs/{id} answers
// with. It is a wire answer only: the job's stored state is the terminal error
// ErrWithdrawn, which is what a later poll of the id reads.
const WithdrawnState = "withdrawn"

// neverRanErr reports whether a job's terminal error says it was taken out of the
// backlog without ever running: withdrawn by its delegator, reaped, or marked
// never-started at shutdown. They are three routes to one fact, and Withdraw treats
// the fact, not the route.
func neverRanErr(err string) bool {
	return err == ErrWithdrawn || err == ErrReaped || err == ErrNeverStarted
}

// WithdrawResult is Withdraw's answer.
type WithdrawResult struct {
	// Found is false for an id the store does not hold (never admitted, or
	// already evicted).
	Found bool
	// Withdrawn: the job is out of the backlog and never ran — taken back by this
	// call, by an earlier one (Withdraw is idempotent, so a retry after a lost answer
	// is unambiguous), or by the node itself (reaped, or never-started at shutdown:
	// see neverRanErr).
	Withdrawn bool
	// State is the job's state when it could NOT be withdrawn: running (a slot
	// took it), or already done/error. Zero when Withdrawn or not Found.
	State JobState
}

// Withdraw takes an `accepted` job back out of the backlog at its delegator's
// request. It is the one route by which a delegator that gives a job up can make
// sure the node does not run it later for nobody (ADR 0064).
//
// It succeeds ONLY for a job that has never started, and it decides that under
// the same mutex claimLocked flips accepted→running under, so exactly one of
// the two wins a race and no job can both run and be reported withdrawn. A
// RUNNING job is never touched (the operator's Option A, ADR 0028: running work
// stays recoverable), and neither is a finished one.
//
// The job is marked terminal (ErrWithdrawn), not deleted: terminal states are
// write-once and every poller always reaches one, a duplicate dispatch of the id
// meets the known-job path (409, never a second run), and the feed keeps the row
// for the ttl so an operator can see what became of it. Its parked resources are
// released through OnDropped, outside the lock, exactly as drain does.
func (j *Jobs) Withdraw(id string) WithdrawResult {
	j.mu.Lock()
	jb, ok := j.m[id]
	switch {
	case !ok:
		j.mu.Unlock()
		return WithdrawResult{}
	case jb.state == JobError && neverRanErr(jb.err):
		// Idempotent: the answer a lost reply needs. And not only for a job THIS route
		// withdrew: a job the reaper took, or a drain marked never-started, is the same
		// fact (nothing ran, nothing will), and answering "it has already started" for
		// it would send the delegator back to polling a job that never ran.
		j.mu.Unlock()
		return WithdrawResult{Found: true, Withdrawn: true}
	case jb.state != JobAccepted:
		state := jb.state
		j.mu.Unlock()
		return WithdrawResult{Found: true, State: state}
	}
	dropped := j.dropLocked(jb, ErrWithdrawn)
	j.withdrawnTotal++
	// A long poll parked on the job (none, once a delegator withdraws it — but a
	// second observer can be) learns the verdict now.
	j.cond.Broadcast()
	j.mu.Unlock()
	if dropped != nil {
		dropped()
	}
	log.Printf("fleet: withdrew job %s at its delegator's request; it never started", id)
	return WithdrawResult{Found: true, Withdrawn: true}
}

// dropLocked takes an `accepted` job out of the running for good: terminal with
// why as its error, its request payload released, and its OnDropped hook returned
// for the CALLER to invoke after it unlocks (the hook deletes temp files, and
// holding the store mutex across the filesystem would stall every poll and every
// health read — drain's rule). Caller holds mu and has checked the state.
func (j *Jobs) dropLocked(jb *job, why string) (onDropped func()) {
	now := j.now()
	jb.state = JobError
	jb.err = why
	jb.terminalAt = now
	jb.finishedAt = now
	jb.run = nil
	onDropped, jb.onDropped = jb.onDropped, nil // exactly once, whoever drops it
	return onDropped
}

// SetPollLease sets the poll lease (see DefaultPollLease); <= 0 turns the
// abandoned-job rules off.
func (j *Jobs) SetPollLease(d time.Duration) {
	j.mu.Lock()
	j.pollLease = d
	j.mu.Unlock()
}

// PollLease reports the poll lease in force; 0 = the abandoned-job rules are off.
// It exists so the serve verb's wiring of fleet_poll_lease_sec can be read back.
func (j *Jobs) PollLease() time.Duration {
	j.mu.RLock()
	defer j.mu.RUnlock()
	return j.pollLease
}

// TakenBack reports how many jobs this process has taken out of the backlog without
// running them: withdrawn at a delegator's request, and reaped for want of a poller.
// Counts since the process started, published on /fleet/health so the reaper — the one
// unattended state change ADR 0064 makes — can be counted by anyone polling the node.
func (j *Jobs) TakenBack() (withdrawn, reaped int) {
	j.mu.RLock()
	defer j.mu.RUnlock()
	return j.withdrawnTotal, j.reapedTotal
}

// Touch records that a poller looked at the job just now (the poll route calls it
// after the bearer gate; the feed listing never does, so an observer cannot keep
// a ghost alive). A terminal job is left alone: see job.polledAt.
func (j *Jobs) Touch(id string) {
	j.mu.Lock()
	if jb, ok := j.m[id]; ok && !Terminal(jb.state) {
		now := j.now()
		wasStale := j.staleLocked(jb, now)
		jb.polledAt = now
		if wasStale {
			// The claim scan skipped this job while its poller was quiet, and the
			// scheduler parked; the poller is back, so the job is claimable again —
			// but a scan only runs on a wake, so without this the job would sit in
			// the queue until some unrelated admission or finish happened along.
			j.cond.Broadcast()
		}
	}
	j.mu.Unlock()
}

// staleLocked reports whether jb is a ghost: an accepted, PollLeased job that
// nobody has looked at for the poll lease and that no long poll is parked on.
// One predicate for the claim scan (never start it), the reaper (clean it up) and
// the tests. Caller holds mu.
func (j *Jobs) staleLocked(jb *job, now time.Time) bool {
	return j.pollLease > 0 && jb.leased && jb.state == JobAccepted && jb.waiters == 0 &&
		now.Sub(jb.polledAt) > j.pollLease
}

// reapEvery is how often the reaper looks for abandoned accepted jobs. A var so
// a test can compress it; production never mutates it, and a test must set it
// BEFORE building the store (newJobs reads it once, on the constructing
// goroutine, and hands it to reapLoop).
var reapEvery = 5 * time.Second

// reapLoop runs reap on every tick of `every` until DrainAndStop closes
// stopJanitor.
func (j *Jobs) reapLoop(every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-j.stopJanitor:
			return
		case <-t.C:
			j.reap()
		}
	}
}

// reap marks every abandoned accepted job terminal (ErrReaped) and releases
// what they hold; it returns how many it took. Called by reapLoop on its tick
// and directly by tests with an injected clock.
func (j *Jobs) reap() int {
	j.mu.Lock()
	now := j.now()
	lease := j.pollLease
	var ids []string
	var hooks []func()
	for id, jb := range j.m {
		if !j.staleLocked(jb, now) {
			continue
		}
		if hook := j.dropLocked(jb, ErrReaped); hook != nil {
			hooks = append(hooks, hook)
		}
		ids = append(ids, id)
	}
	if len(ids) > 0 {
		j.reapedTotal += len(ids)
		j.cond.Broadcast() // the queue got shorter; the scheduler re-scans
	}
	j.mu.Unlock()
	for _, hook := range hooks {
		hook()
	}
	if n := len(ids); n > 0 {
		// ONE line per pass, however many ghosts it collected: a fan-out that
		// left forty of them must not write forty lines.
		sort.Strings(ids)
		more := ""
		if n > 3 {
			ids, more = ids[:3], fmt.Sprintf(" and %d more", n-3)
		}
		log.Printf("fleet: reaped %d accepted agent job(s) nobody polled for %s (fleet_poll_lease_sec); they never started: %s%s",
			n, lease, strings.Join(ids, ", "), more)
	}
	return len(ids)
}

// schedule is the ONE goroutine that turns admitted jobs into running ones. It
// blocks on cond until something is claimable (work present AND a slot free),
// claims exactly one job under the lock — dequeue and accepted→running are a
// single atomic step, which is what lets "still accepted at drain time" mean
// "nothing ever began this job" — then hands it to its own goroutine and loops.
//
// Deliberately a scheduler plus a goroutine per RUNNING job, not N parked
// workers: the unlimited setting (<= 0) then costs nothing (no pool sized to
// represent "no limit") and travels this same path as a bounded one, so the
// unlimited config is never an untested second branch.
func (j *Jobs) schedule() {
	for {
		j.mu.Lock()
		var id string
		var run func(context.Context) (json.RawMessage, error)
		for {
			if j.draining {
				j.mu.Unlock()
				return
			}
			var ok bool
			if id, run, ok = j.claimLocked(); ok {
				break
			}
			// Nothing claimable. claimLocked is the ONE predicate — there is no
			// separate "is anything claimable?" check that could disagree with
			// what the claim then does.
			j.cond.Wait()
		}
		// wg.Add happens HERE, under the same mu that guards j.draining, and
		// DrainAndStop sets draining under that mu BEFORE it starts waiting on
		// wg. So an Add can never race a Wait that has already reached zero —
		// the classic WaitGroup reuse hazard is closed by the drain flag, not
		// by timing.
		j.wg.Add(1)
		j.mu.Unlock()
		go j.execute(id, run)
	}
}

// runningCappedLocked counts executing jobs that COUNT AGAINST maxConcurrent.
// Derived from the map rather than kept as a side counter on purpose: the
// number the scheduler admits against and the number health publishes come
// from the same walk and cannot drift. Caller holds mu.
func (j *Jobs) runningCappedLocked() int {
	n := 0
	for _, jb := range j.m {
		if jb.state == JobRunning && jb.capped {
			n++
		}
	}
	return n
}

// claimLocked pops the best CLAIMABLE job, marks it running in the same
// critical section, and returns its work. Stale ids (evicted, or marked
// terminal by drain) are discarded as it goes. Caller holds mu.
//
// "Best" is three ordered keys over the claimable entries (0.113.18, the
// llm-d/Kueue shape sized for three boxes):
//
//  1. highest EFFECTIVE band — the stamped band, except that a sheddable job
//     that has waited agingAfter counts as band 0 (aging: a node that is busy
//     all afternoon must not starve gate traffic forever). Aging is evaluated
//     HERE, at claim time, i.e. on the next scheduler wake (an admission or a
//     finish) rather than on a timer. Under any traffic that is continuous;
//     and a sheddable job only ever WAITS here when two of them passed the
//     shed rule's idle check in the same instant (the server admits a
//     sheddable dispatch into an idle slot only), so a node idle except for a
//     pending sheddable job does not arise.
//  2. within a band, the tenant served LEAST RECENTLY (j.served; never served
//     wins) — round-robin turns across delegators, so session A's 8-spread and
//     session B's single contract alternate instead of A holding every slot;
//  3. arrival order (the pending index) — the pre-0.113.18 rule, still deciding
//     everything the two keys above leave tied. A fleet of older delegators
//     stamps neither band nor tenant, and for them this IS pure FIFO.
//
// It scans past a blocked entry rather than stopping at the head, and that is
// load-bearing rather than an optimization: an uncapped job must not queue
// behind capped ones, or its exemption would be undone by FIFO position — four
// running agent jobs would stall every media dispatch behind them, which is
// precisely the coupling the exemption exists to remove.
func (j *Jobs) claimLocked() (string, func(context.Context) (json.RawMessage, error), bool) {
	capped := j.runningCappedLocked()
	full := j.maxConcurrent > 0 && capped >= j.maxConcurrent
	now := j.now()
	best := -1
	var bestBand int
	var bestServed uint64
	for i := 0; i < len(j.pending); i++ {
		jb, ok := j.m[j.pending[i]]
		if !ok || jb.state != JobAccepted || jb.run == nil {
			j.dropPendingLocked(i) // stale: evicted, or already terminal/claimed
			i--
			continue
		}
		if j.staleLocked(jb, now) {
			// A ghost: its delegator stopped polling for it. It is never claimed —
			// the reaper takes it on its next tick, but the slot this scan is
			// filling must not go to a job nobody is waiting for in the meantime,
			// or the reaper's tick length becomes the ghost's window to run.
			continue
		}
		if jb.capped && full {
			continue // this lane is at its limit; a later uncapped entry may still go
		}
		band := jb.band
		if band < BandNormal && now.Sub(jb.acceptedAt) >= j.agingAfter {
			band = BandNormal
		}
		served := j.served[jb.tenant]
		if best < 0 || band > bestBand || (band == bestBand && served < bestServed) {
			best, bestBand, bestServed = i, band, served
		}
	}
	if best < 0 {
		return "", nil, false
	}
	id := j.pending[best]
	jb := j.m[id]
	j.dropPendingLocked(best)
	j.claimSeq++
	j.served[jb.tenant] = j.claimSeq
	run := jb.run
	jb.run = nil
	jb.onDropped = nil // the run's own defer owns cleanup from here on
	jb.state = JobRunning
	jb.startedAt = now
	return id, run, true
}

// dropPendingLocked removes index i from the FIFO, preserving order. Caller
// holds mu.
func (j *Jobs) dropPendingLocked(i int) {
	j.pending = append(j.pending[:i], j.pending[i+1:]...)
	if len(j.pending) == 0 {
		j.pending = nil // drop the backing array rather than hold it forever
	}
}

// execute runs one claimed job to completion and then frees its slot. The
// Broadcast happens AFTER finish has written the terminal state, so the
// scheduler's next runningLocked() already sees the slot as free.
func (j *Jobs) execute(id string, run func(context.Context) (json.RawMessage, error)) {
	defer func() {
		j.wg.Done()
		j.mu.Lock()
		j.cond.Broadcast() // a slot freed
		j.mu.Unlock()
	}()
	defer func() {
		if r := recover(); r != nil {
			j.finish(id, nil, fmt.Sprintf("job panicked: %v", r), "")
		}
	}()
	data, err := run(j.ctx)
	if err != nil {
		var ce *classedError
		class := ""
		if errors.As(err, &ce) {
			class = ce.class
		}
		j.finish(id, nil, err.Error(), class)
		return
	}
	j.finish(id, data, "", "")
}

// classedError is a run's failure together with the err_class the lane filed it under. A job that fails
// publishes `error` (the reason, a sentence for a person) on its poll, and a lane that decided WHY it
// did not run files a class beside the reason: gpu_busy and gpu_queued say another job held the card
// the call needed, anything else (timeout, oom, ...) says it ran and broke. The class rides the poll as
// `err_class`, so the box that asked can close the call's PAIR card quiet for the first and failed for
// the second by the class and never by the reason's words (pairworkloads.CardOutcome). Only a run that
// returned a deferral builds one; every other failure stays a plain error and publishes no class.
type classedError struct {
	msg   string
	class string
}

func (e *classedError) Error() string { return e.msg }

// Get returns a copy of the job's visible state; false = unknown/evicted (404).
func (j *Jobs) Get(id string) (*JobView, bool) {
	j.mu.RLock()
	defer j.mu.RUnlock()
	return j.viewLocked(id)
}

// viewLocked builds the poll copy. Caller holds mu (read or write) — WaitTerminal
// holds the WRITE lock (cond.Wait requires it) and must not call Get, which
// would take the read lock on top of it.
func (j *Jobs) viewLocked(id string) (*JobView, bool) {
	jb, ok := j.m[id]
	if !ok {
		return nil, false
	}
	return &JobView{ID: id, State: jb.state, Data: jb.data, Error: jb.err, ErrClass: jb.errClass, Agent: jb.agent, Gated: jb.gated, WallSec: jb.wallSec, Progress: jb.progress}, true
}

// Terminal reports whether a state is one a job never leaves (write-once).
func Terminal(s JobState) bool { return s == JobDone || s == JobError }

// WaitTerminal is Get with a completion EVENT: it returns at once when the job
// is already terminal (or unknown), and otherwise blocks until the job reaches
// a terminal state, `d` elapses, or ctx is done — whichever comes first. The
// returned view is always the job's state at that moment, terminal or not, so a
// caller that timed out still answers its own caller with the truth.
//
// It is the server's long-poll primitive (register S-19). The store already had
// everything needed: `finish` writes the terminal state and broadcasts, and the
// drain's mark does the same — nothing new observes the job, and no goroutine is
// spawned per job. Before this, the only way to learn a job had finished was to
// ask again in three seconds, and 236 measured contract rows spent exactly 300 s
// doing nothing but that.
//
// A cond wait cannot be cancelled, so ONE goroutine per waiter broadcasts when
// the wait's own context ends; every waiter then re-checks its own predicate and
// this one returns. That is the standard shape, and it is bounded by d.
func (j *Jobs) WaitTerminal(ctx context.Context, id string, d time.Duration) (*JobView, bool) {
	if d <= 0 {
		return j.Get(id)
	}
	wctx, cancel := context.WithTimeout(ctx, d)
	defer cancel()
	stop := make(chan struct{})
	go func() {
		select {
		case <-wctx.Done():
			j.mu.Lock()
			j.cond.Broadcast()
			j.mu.Unlock()
		case <-stop:
		}
	}()
	defer close(stop)

	j.mu.Lock()
	defer j.mu.Unlock()
	// A poller blocked here IS polling: the job counts as watched for the whole
	// wait (the reaper never takes a job with a waiter parked on it, whatever the
	// lease), and the lease starts over from the moment the wait ends — the next
	// poll follows after the delegator's own sleep, not at this instant. Deferred
	// so it runs, under the lock, on every return path below.
	if jb, ok := j.m[id]; ok && !Terminal(jb.state) {
		now := j.now()
		wasStale := j.staleLocked(jb, now)
		jb.waiters++
		jb.polledAt = now
		if wasStale {
			j.cond.Broadcast() // claimable again: see Touch
		}
		defer func() {
			jb.waiters--
			if !Terminal(jb.state) {
				jb.polledAt = j.now()
			}
		}()
	}
	for {
		view, ok := j.viewLocked(id)
		if !ok || Terminal(view.State) || wctx.Err() != nil {
			return view, ok
		}
		j.cond.Wait()
	}
}

// FinishedAgentWalls is the wall (finish − start) of the last n AGENT jobs to
// finish, newest first — the completion signal `recent_agent_wall_sec` is the
// median of (register S-36). It walks the same map /fleet/jobs walks, under the
// same read lock, and reads only fields that map already carries: no clock, no
// probe, and nothing a node without samples has to invent.
func (j *Jobs) FinishedAgentWalls(n int) []time.Duration {
	j.mu.RLock()
	defer j.mu.RUnlock()
	type row struct {
		at   time.Time
		wall time.Duration
	}
	rows := make([]row, 0, len(j.m))
	for _, jb := range j.m {
		if !jb.agent || jb.finishedAt.IsZero() || jb.startedAt.IsZero() {
			continue
		}
		if j.pollLease > 0 && jb.leased && jb.finishedAt.Sub(jb.polledAt) > j.pollLease {
			// Abandoned: the job's poller looked last more than a lease before it
			// finished, so nobody was waiting for this run and its wall is a ghost's
			// (4 to 64 minutes of stall on a seat no caller was using). Fed into the
			// median it inflated the node's own Retry-After, which sent callers away
			// for longer and produced more ghosts (ADR 0064). Evaluated lazily, on
			// polledAt as it stood at the end: a look after the job finished never
			// moves it (Touch skips terminal jobs).
			continue
		}
		if w := jb.finishedAt.Sub(jb.startedAt); w > 0 {
			rows = append(rows, row{at: jb.finishedAt, wall: w})
		}
	}
	sort.SliceStable(rows, func(a, b int) bool { return rows[a].at.After(rows[b].at) })
	if n > 0 && len(rows) > n {
		rows = rows[:n]
	}
	out := make([]time.Duration, 0, len(rows))
	for _, r := range rows {
		out = append(out, r.wall)
	}
	return out
}

// SetWall records the wall (seconds) the job's run reported it is executing
// under (register D-116). Unknown ids and non-positive walls are ignored, and
// a TERMINAL job is never rewritten: the result carries its own wall from
// there on, and a late report must not edit a finished record. The last
// report before a job turns terminal wins — a wall is stamped once today.
// SetProgress records the run's latest liveness report on a RUNNING job
// (0.131.0). A terminal job ignores it, as SetWall does: a late report must
// not resurrect a record the delegator has already read as done.
func (j *Jobs) SetProgress(id string, p core.LiveProgress) {
	j.mu.Lock()
	defer j.mu.Unlock()
	jb, ok := j.m[id]
	if !ok || jb.state == JobDone || jb.state == JobError {
		return
	}
	cp := p
	jb.progress = &cp
}

func (j *Jobs) SetWall(id string, sec int) {
	if sec <= 0 {
		return
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	jb, ok := j.m[id]
	if !ok || jb.state == JobDone || jb.state == JobError {
		return
	}
	jb.wallSec = sec
}

// Recent returns up to n jobs (n <= 0 = all), newest by acceptedAt first,
// WITHOUT payloads: this is the cluster jobs feed, and a listing must never
// leak an agent job's result past the per-job bearer gate on
// /fleet/jobs/{id} — so Data is never populated here, only Get's copy does
// that. The input comes from ranging j.m, so tie order among equal
// AcceptedAt values (two Admits landing in the same clock tick) is not
// deterministic — SliceStable only stops the sort from RESHUFFLING that
// already-arbitrary order; it does not make ties arrival-ordered.
func (j *Jobs) Recent(n int) []JobView {
	j.mu.RLock()
	defer j.mu.RUnlock()
	out := make([]JobView, 0, len(j.m))
	for id, jb := range j.m {
		out = append(out, JobView{
			ID: id, State: jb.state, Error: jb.err, Agent: jb.agent, Gated: jb.gated,
			Task: jb.task, Model: jb.model,
			AcceptedAt: jb.acceptedAt, StartedAt: jb.startedAt, FinishedAt: jb.finishedAt,
		})
	}
	sort.SliceStable(out, func(a, b int) bool { return out[a].AcceptedAt.After(out[b].AcceptedAt) })
	if n > 0 && len(out) > n {
		out = out[:n]
	}
	return out
}

// QueueDepth counts accepted+running jobs (the health field). Terminal entries
// are results awaiting pollers, not load. Its meaning is UNCHANGED across the
// 0.100.0 queue split — it is now expressed as queued+running so the wire's
// queue_depth and the jobs_queued/jobs_running pair beside it are arithmetic,
// not two independent walks that could disagree.
func (j *Jobs) QueueDepth() int {
	queued, running := j.Counts()
	return queued + running
}

// Draining reports whether DrainAndStop has begun (the server's 503 gate).
func (j *Jobs) Draining() bool {
	j.mu.RLock()
	defer j.mu.RUnlock()
	return j.draining
}

// killDeliveryGrace bounds DrainAndStop's SECOND wait: after the drain timeout
// cancels the run contexts, gpugen's killTree (spawned by CommandContext's
// Cancel) needs real time to land on the child tree. On Windows children
// survive parent death — if the process exits before the kill is delivered, an
// orphaned ComfyUI keeps pinning VRAM. 5s is ample for TerminateProcess over a
// process tree while keeping the total drain bound at timeout + 5s.
const killDeliveryGrace = 5 * time.Second

// ErrInterrupted / ErrNeverStarted are the two shutdown verdicts. They are
// DIFFERENT FACTS about the node and must never be collapsed: "interrupted"
// means this node began the work and was cut off — the result may be partially
// materialized, and a caller re-dispatching elsewhere is redoing work that was
// underway. "not started" means the job sat in the backlog and no inference
// ever ran for it, which is the cheapest possible thing to re-dispatch and the
// clearest thing to tell an operator. Before 0.100.0 the second case could not
// exist (Accept was start), so every survivor honestly said "interrupted";
// now that jobs really do wait, reporting a never-run job as interrupted would
// be the store inventing history.
const (
	ErrInterrupted  = "interrupted"
	ErrNeverStarted = "not started: node shut down while this job was queued"
)

// DrainAndStop stops accepting, waits up to timeout for in-flight runs, marks
// every non-terminal survivor terminal — the contract's shutdown obligation
// (once acked, a job is never re-dispatched, so pollers must still reach a
// terminal state) — then cancels their context and waits (bounded by
// killDeliveryGrace) for the released run goroutines to actually return, so
// the cancel-triggered kill of child process trees lands before the process
// exits. The mark happens BEFORE the cancel so a run released by the cancel
// can never race its late completion past the mark (finish never overwrites a
// terminal state). Total bound: timeout + killDeliveryGrace. Also stops the
// janitor and the scheduler. Safe to call once per store.
//
// Survivors are marked by STATE, which is exactly the distinction the
// scheduler's atomic claim makes available: still `accepted` = the scheduler
// never took it (ErrNeverStarted); `running` = a real execution was cut off
// (ErrInterrupted). The pending FIFO is emptied up front so nothing new can
// start during the wait — drain lets running work finish, it does not work
// through the backlog.
func (j *Jobs) DrainAndStop(timeout time.Duration) {
	j.mu.Lock()
	j.draining = true
	j.pending = nil    // nothing queued will ever start now
	j.cond.Broadcast() // release the scheduler so it can exit
	j.mu.Unlock()

	done := make(chan struct{})
	go func() { j.wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(timeout):
	}

	j.mu.Lock()
	// Collected under the lock, INVOKED after it. Each hook deletes temp files;
	// holding the store mutex across that would stall every in-flight poll and
	// every health read behind the filesystem, on the one code path where the
	// process is already trying to exit.
	var dropped []func()
	for _, jb := range j.m {
		switch jb.state {
		case JobRunning:
			jb.state = JobError
			jb.err = ErrInterrupted
			now := j.now()
			jb.terminalAt = now
			jb.finishedAt = now
		case JobAccepted:
			jb.state = JobError
			jb.err = ErrNeverStarted
			now := j.now()
			jb.terminalAt = now
			jb.finishedAt = now
			// This job's run closure will never execute, so the cleanup parked
			// inside it never fires. Release here or the materialized request
			// leaks for good — for run-graph that is a file in the OS temp dir
			// that nothing on this machine ever reclaims.
			if jb.onDropped != nil {
				dropped = append(dropped, jb.onDropped)
				jb.onDropped = nil // exactly once, even if DrainAndStop is called twice
			}
		}
	}
	// Shutdown is a terminal transition like any other: a long poll parked on
	// one of these jobs must learn the verdict now, not sit out its wait against
	// a process that is already exiting.
	j.cond.Broadcast()
	j.mu.Unlock()
	for _, f := range dropped {
		f()
	}

	j.cancel() // release runs blocked on ctx so their goroutines can exit
	// Second bounded wait: give the released runs time to return — i.e. for
	// gpugen's killTree to finish killing the render's child tree — before we
	// let the process exit (done is already closed if everything drained in
	// the first wait, making this a no-op).
	select {
	case <-done:
	case <-time.After(killDeliveryGrace):
	}

	j.stopOnce.Do(func() { close(j.stopJanitor) })
}

// finish records the run's outcome (errClass is the class beside a failure's reason, "" = none).
// Terminal states are write-once: a late completion after a drain-mark (or an eviction) is dropped.
func (j *Jobs) finish(id string, data json.RawMessage, errStr, errClass string) {
	j.mu.Lock()
	jb, ok := j.m[id]
	if !ok || jb.state == JobDone || jb.state == JobError {
		j.mu.Unlock()
		return
	}
	if errStr != "" {
		jb.state = JobError
		jb.err = errStr
		jb.errClass = errClass
	} else {
		jb.state = JobDone
		jb.data = data
	}
	jb.terminalAt = j.now()
	jb.finishedAt = jb.terminalAt
	fn := j.onFinish
	// The terminal transition IS the event a long poll waits on (WaitTerminal).
	// execute() broadcasts too, but only for the slot it frees and only on the
	// path that ran a closure — this one fires wherever a job turns terminal,
	// so the wake can never depend on which caller wrote the state.
	j.cond.Broadcast()
	j.mu.Unlock()
	// OUTSIDE the lock, explicitly: a `defer fn()` registered after `defer
	// j.mu.Unlock()` runs BEFORE the unlock (LIFO), and a callee that reads the
	// store (Counts, QueueDepth) then deadlocks — the first draft did exactly
	// that and TestJobsOnFinishFiresOutsideTheLock hung for 600 s.
	if fn != nil {
		fn()
	}
}

// janitor sweeps expired terminal entries until DrainAndStop closes stopJanitor.
func (j *Jobs) janitor(tick time.Duration) {
	t := time.NewTicker(tick)
	defer t.Stop()
	for {
		select {
		case <-j.stopJanitor:
			return
		case <-t.C:
			j.sweep()
		}
	}
}

// sweep evicts terminal entries older than ttl. In-flight jobs are never
// evicted, whatever their age (they are still ours to finish).
func (j *Jobs) sweep() {
	cutoff := j.now().Add(-j.ttl)
	var evicted []func()
	j.mu.Lock()
	// The hooks run after the lock is released, whichever way this returns.
	defer func() {
		after := j.onSweep
		j.mu.Unlock()
		for _, fn := range evicted {
			fn()
		}
		if after != nil {
			after()
		}
	}()
	for id, jb := range j.m {
		if (jb.state == JobDone || jb.state == JobError) && jb.terminalAt.Before(cutoff) {
			if jb.onEvict != nil {
				evicted = append(evicted, jb.onEvict)
			}
			delete(j.m, id)
		}
	}
	// Tenant turn state lives exactly as long as the tenant has a job here:
	// tenants are session ids, and a map that only ever grew would hold one
	// entry per Claude session the node has ever served.
	live := map[string]bool{}
	for _, jb := range j.m {
		live[jb.tenant] = true
	}
	for tenant := range j.served {
		if !live[tenant] {
			delete(j.served, tenant)
		}
	}
}
