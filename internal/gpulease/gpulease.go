// Package gpulease owns the machine-wide, crash-safe, FENCED GPU lease that every
// GPU consumer takes regardless of how its work arrived.
//
// WHY THIS SUPERSEDES internal/gpulock's READ-ONLY INVARIANT (ADR: see
// docs/architecture/decisions): gpulock deliberately never acquires — acquisition
// lived only in render/gpu-lock.mjs, so the ONLY parties serialized were the Node
// generation runners. Measured consequence: a media job dispatched to
// POST /fleet/dispatch called freeLlamaSwap() and unloaded every GPU-resident model
// out from under an in-flight text benchmark. The llama-swap server log holds 3,356
// such unloads, 330 of them for the text workhorse. Text work never took the lock, so
// nothing could have prevented it. A lock only one side takes is not mutual exclusion.
//
// FOUR PROPERTIES THE OLD LOCK LACKED, each fixing an observed defect:
//
//  1. MACHINE-WIDE. gpu-lock.mjs defaulted to join(tmpdir(), ...), which on Windows is
//     PER-USER (C:\Users\<u>\AppData\Local\Temp). A process in another security context
//     — e.g. a SYSTEM-registered service — silently took a DIFFERENT lock and mutual
//     exclusion evaporated with no error anywhere. The state root is now machine-wide,
//     and if it is not writable we REFUSE TO START rather than fall back per-user:
//     a silent fallback is precisely the bug.
//
//  2. FENCED. The lid of a laptop closing is not a crash — the process survives and
//     resumes later. Without a fence it would resume and call freeLlamaSwap() on top of
//     whoever holds the card now, which is the original incident replayed by a lid.
//     Every acquisition bumps a monotonic epoch; holders re-validate with Check() before
//     each irreversible action (unloading models, submitting a graph, promoting output).
//
//  3. PID-RECYCLE SAFE. The old rule trusted pid liveness alone. A recycled pid reads as
//     "holder alive" forever. We record the holder's process START TIME alongside its pid
//     and treat a mismatch as a dead holder.
//
//  4. TWO CLASSES. `media` (image/video/audio/run-graph) and `text` (a reservation taken
//     by a benchmark/eval). Both are EXCLUSIVE — one card, one holder (a lease that names no
//     cards holds them all; one that names its cards, devices.go, holds only those). The distinction is
//     not access control, it is intent: only a `media` holder may unload models, and a
//     `text` reservation makes a dispatched render WAIT instead of destroying the run.
//     Ordinary interactive text calls are deliberately NOT lease participants: thousands
//     per day at ~46ms, and leasing them is untenable. That asymmetry is a known limit,
//     not an oversight — see docs.
package gpulease

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/dmmdea/offload-harness/internal/gpuprobe"
)

// Class labels what the holder intends to do with the card. Both classes are
// exclusive; the label drives POLICY (who may unload, what a waiter is told).
type Class string

const (
	// ClassMedia is a generation job. Its holder is the ONLY party permitted to
	// unload llama-swap models (freeLlamaSwap), and it must do so once per LEASE,
	// not once per job — the per-job call is what produced 330 teardowns.
	ClassMedia Class = "media"
	// ClassText is a reservation held by a benchmark, eval, or measured run. Its
	// holder unloads nothing; it exists so media work WAITS rather than tearing the
	// text tier down mid-measurement.
	ClassText Class = "text"
	// ClassSeat (register D-1xx-2, 2026-09-23) is NOT a lease class — Valid()
	// deliberately excludes it, so nothing can Acquire with it and it can
	// never itself hold the card. It exists only to appear in the WAITERS
	// queue: a blocked seat/text-load admission (modelaffinity.awaitLease)
	// registers one via RegisterSeatWaiter while it polls for the lease to
	// free, so a chained media Acquire yields to it exactly as it yields to
	// any other registered waiter — see RegisterSeatWaiter's doc for why a
	// seat request otherwise starved behind back-to-back media leases that
	// left it no gap to ever be noticed in.
	ClassSeat Class = "seat"
)

// Valid reports whether c is a known LEASE class — one that may Acquire the
// card. ClassSeat is deliberately excluded: it labels a waiters-queue entry
// that never itself holds the lease, never mind acquires it.
func (c Class) Valid() bool { return c == ClassMedia || c == ClassText }

// LeasePhrase is the class as a sentence names a holder: "a text-class lease". The bare class
// word ("GPU: held by text  pid 792210") read as a text SEAT holding the card, and on 2026-10-07
// two sessions argued over who held it while one was looking at a bench's reservation. The class
// only labels what the reservation is for, so every surface that names a holder says "lease".
// An empty class (a claim still in progress, a record that never carried one) is just "a lease".
func (c Class) LeasePhrase() string {
	s := strings.TrimSpace(string(c))
	if s == "" {
		return "a lease"
	}
	article := "a"
	if strings.ContainsRune("aeiou", rune(strings.ToLower(s)[0])) {
		article = "an"
	}
	return article + " " + s + "-class lease"
}

const (
	// DefaultHeartbeatTTL is how long a holder may go without renewing before the
	// heartbeat is considered stale. Deliberately generous: under a saturating
	// benchmark the holder process can be descheduled for a long time, and expiring
	// its lease during exactly the load it was taken to protect would reproduce the
	// incident. Staleness alone never reclaims — see Reclaimable.
	DefaultHeartbeatTTL = 120 * time.Second

	// DefaultTTL is the fallback lease duration when a caller does not stamp one.
	// A real video generation runs many minutes.
	DefaultTTL = time.Hour

	// leaseDirName / epochFileName live under <root>/gpu/.
	leaseDirName  = "lease"
	epochFileName = "epoch"
	metaFileName  = "meta.json"
	// epochLockName serializes the read-modify-write of the fencing counter. See
	// withEpochLock for why tmp+rename alone is not enough.
	epochLockName = "epoch.lock"
)

const (
	// epochLockStale bounds how long a lock file may sit before it is treated as debris
	// from a process that died mid-bump rather than as live contention. The window it
	// guards is two file operations wide, so this is orders of magnitude generous.
	epochLockStale = 30 * time.Second
	// epochLockAttempts x epochLockPause bound the spin. A bump is two file operations;
	// anything that cannot complete inside this is a wedged lock, not a queue.
	epochLockAttempts = 400
	epochLockPause    = 5 * time.Millisecond

	// acquirePollInterval is how often Acquire re-probes a held card. Frequent enough
	// that a waiter starts within a second of a release, cheap enough to be free.
	acquirePollInterval = time.Second
)

// QueueHint is the one sentence every "the card is held" surface ends with — `gpu
// status`, `offload_status`, the CLI refusals. It exists because the sessions that
// read "held" concluded "refuse the work" — ten times over — on a machine that has
// had a queue since 0.113.14. A held card is a place in line, and the line is one
// flag. Defined here so the CLI and the MCP status tool cannot drift apart.
const QueueHint = "local-offload gpu reserve --wait 8h --drain --unload-seat --for <window> --reason <why> -- <cmd>  (queues until the holder releases; --wait 0 fails fast; never refuse GPU work because a card is held)"

// ErrStillQueued is what a queued Acquire returns when its whole window passed without it ever
// reaching the front of the line, so no claim was attempted and no holder was seen: it waited
// behind a waiter that has not claimed, or behind a place held for a caller who left. A zero
// window is the same answer at once: the card is free, but someone registered earlier is ahead
// of this request, and no claim was attempted. It is a place in line and not a fault, like
// ErrHeld; callers that answer with a token treat the two alike.
//
// The text says only what is true of both cases ("still queued"); the wrapping error says
// whether the request waited (stillQueuedErr), because "gave up waiting" is false of an attempt
// that was refused on the spot.
var ErrStillQueued = errors.New("gpulease: still queued")

// ErrCancelled ends a queued Acquire whose caller closed Options.Cancel: it was told to stop while it stood in line.
// Nothing was claimed and the waiter's record is gone. It is not a fault of the card and not a place in line.
var ErrCancelled = errors.New("gpulease: the wait for the card was cancelled by its caller")

// stillQueuedErr is the ErrStillQueued answer, worded for what the request did: waited > 0 is a
// request that stood in line for its window, 0 one that made a single gated attempt and was
// refused. behind names who was ahead.
func stillQueuedErr(waited time.Duration, behind string) error {
	if waited > 0 {
		return fmt.Errorf("%w: gave up after waiting %s for the card, behind %s", ErrStillQueued, waited.Round(time.Millisecond), behind)
	}
	return fmt.Errorf("%w: the card is free, but this request is not first in line, behind %s", ErrStillQueued, behind)
}

// ErrHeld is returned by TryAcquire when the card is legitimately held by someone
// else. It carries the current holder so a caller can report an honest ETA rather
// than a bare failure.
type ErrHeld struct {
	Info Info
	// mgr, when set, lets Error() say what is wrong with a lease that is held but not
	// healthy (its owner gone, its progress stalled, its window long past) and the
	// command that frees it. Unexported: an ErrHeld built by hand reads as it always did.
	mgr *Manager
}

// heldErr builds the refusal for a lease this Manager saw held.
//
// ErrHeld.Error() reads: it derives the lease's standing from the session registry and the
// orphan marker a status surface recorded (StandingReadOnly), and it never writes or takes
// the epoch lock, so formatting one is safe anywhere, including inside a withEpochLock
// closure. Only the status surfaces (`gpu status`, offload_status, the fleet health) stamp
// the marker.
func (m *Manager) heldErr(info Info) *ErrHeld {
	return &ErrHeld{Info: info, mgr: m}
}

// HeldError is the refusal for a lease info that a caller of this Manager read as held and
// is reporting itself (a CLI that must compare the holder's pid before it queues). It is
// the same error TryAcquire returns, so it says what is wrong with an unhealthy lease and
// how to free it.
func (m *Manager) HeldError(info Info) *ErrHeld { return m.heldErr(info) }

func (e *ErrHeld) Error() string {
	s := e.baseError()
	if e.mgr != nil {
		if why := e.mgr.ExplainHeld(e.Info, 0); why != "" {
			s += " — " + why
		}
	}
	return s
}

func (e *ErrHeld) baseError() string {
	// The holder is a LEASE of a class, never "held by text": that read as a text seat (LeasePhrase).
	s := fmt.Sprintf("GPU held by %s (pid %d, held %s, reason %q",
		e.Info.Class.LeasePhrase(), e.Info.PID, e.Info.Age.Round(time.Second), e.Info.Reason)
	if e.Info.Exclusive {
		s += ", exclusive"
	}
	if len(e.Info.Devices) > 0 {
		s += ", cards " + strings.Join(e.Info.Devices, ",")
	}
	// The declared window is what a waiter decides on — "held" alone sends it away,
	// "held until 11:40" lets it queue for the right length.
	if !e.Info.ExpiresAt.IsZero() {
		s += ", declared until " + e.Info.ExpiresAt.Local().Format(time.Kitchen)
	}
	return s + ")"
}

// Holder identifies the process holding the lease. StartTimeMs is an opaque,
// platform-specific process-start identity used ONLY for equality comparison; it
// closes the pid-recycling hole that pid-liveness alone cannot see.
type Holder struct {
	PID         int   `json:"pid"`
	StartTimeMs int64 `json:"start_time_ms"`
}

// Meta is the on-disk lease record (<root>/gpu/lease/meta.json).
type Meta struct {
	Epoch        uint64 `json:"epoch"`
	Class        Class  `json:"class"`
	Holder       Holder `json:"holder"`
	JobID        string `json:"job_id,omitempty"`
	Origin       string `json:"origin,omitempty"`
	Reason       string `json:"reason,omitempty"`
	AcquiredAtMs int64  `json:"acquired_at_ms"`
	// ExpiresAtMs is stamped by the ACQUIRER from its own declared duration. It is
	// half of the reclaim conjunction: a heartbeat gap alone must never reclaim a
	// lease whose owner declared a long, still-unexpired window.
	ExpiresAtMs int64 `json:"expires_at_ms"`
	// RenewedAtMs is the heartbeat. A detached holder is a PROXY process, so pid
	// liveness cannot detect a benchmark that died behind it — hence the heartbeat.
	RenewedAtMs int64 `json:"renewed_at_ms"`
	// Exclusive (0.115.2) is stamped by a TEXT holder that cleared the cards for
	// itself (`gpu reserve --drain --unload-seat`, or an explicit --exclusive). It
	// tells the text-load admission gate that a model pulled onto these cards would
	// land ON TOP of a measurement — the residency switch that voided two 5070 Ti
	// runs — so such loads wait or route elsewhere for the lease's length. A plain
	// text lease (the holder unloaded nothing) keeps the old, ungated behaviour.
	Exclusive bool `json:"exclusive,omitempty"`
	// Draining (0.117.0, register D-93) is stamped by a holder that is waiting for
	// the seat's in-flight work to finish before it touches the cards (`gpu reserve
	// --drain`). It CORDONS the seat: no NEW agent run is admitted while it is set
	// (modelaffinity.BlocksNewRun), while the requests of runs already in flight
	// keep flowing. The exclusive stamp — which blocks every admission — is applied
	// only once the drain has completed (Restamp); stamping it at acquire made the
	// drain block the very run it was waiting for (2026-09-14).
	Draining bool `json:"draining,omitempty"`
	// Clearing is every name (id and alias) of the models the holder is about to unload, or has unloaded, for
	// this lease (2026-11-25). A model that is resident normally passes the load fence, because serving it
	// loads nothing; a model in this list does not: a call that began on it after the holder looked for calls
	// in flight would be cut by the unload. So new calls wait at the fence, the calls already running finish,
	// and the unload happens on an idle model. Stamped for the rest of the lease. Additive and omitempty: a
	// reader that predates it keeps letting resident models through.
	Clearing []string `json:"clearing,omitempty"`
	// Command (0.117.0) is what the wrapper form runs under the lease (the wrapped
	// argv, clipped), so a reader of `gpu status` sees WHAT holds the cards, not
	// only who.
	Command string `json:"command,omitempty"`
	// HostRAMGiB is the host RAM the holder declared it will load (hostram.go): what the grant
	// admitted it against, and what a later grant counts as still to load until the holder's processes
	// hold it. Additive and omitempty: a record without it declares nothing, which every reader
	// (including a binary that predates the field, which ignores it) takes to mean "adds no host RAM".
	HostRAMGiB float64 `json:"host_ram_gib,omitempty"`
	// HostRAMCommitGiB is the commit the holder stated it will be charged (hostram.go), beside the working set HostRAMGiB
	// it will touch: the grant admits the first against the available memory and this against the OS commit limit. 0 or absent
	// = nothing stated: the same figure as HostRAMGiB, admitted against physical RAM less the headroom (a record from before the
	// field, and a holder that declared one figure). Present, it is stated even when equal to HostRAMGiB. Additive and
	// omitempty: an older reader ignores it and judges the lease by HostRAMGiB alone.
	HostRAMCommitGiB float64 `json:"host_ram_commit_gib,omitempty"`
	// HostRAMWaitGiB (F82) is host RAM the holder will ask the host for AFTER it has cleared the agent seat
	// (`gpu reserve --unload-seat`): the grant took the cards without comparing it to the host, because the
	// memory it waits for is held by the seat its own unload frees. It is not a claim. HostRAMGiB stays 0, so
	// no other grant counts it as still to load, until Manager.AwaitHostRAM admits it: that check and the move
	// of the figure into HostRAMGiB (and the clearing of this field) are one critical section under the epoch
	// lock, the same admission rule at the same point in every other lease's view. Additive and omitempty:
	// an older reader ignores it and reads a lease that declares nothing yet.
	HostRAMWaitGiB float64 `json:"host_ram_wait_gib,omitempty"`
	// HostRAMWaitCommitGiB is the commit twin of HostRAMWaitGiB: the commit the holder will ask the host for after the seat is
	// cleared. AwaitHostRAM moves it into HostRAMCommitGiB in the same critical section that moves HostRAMWaitGiB into HostRAMGiB.
	// 0 or absent = the same figure as HostRAMWaitGiB. Additive and omitempty.
	HostRAMWaitCommitGiB float64 `json:"host_ram_wait_commit_gib,omitempty"`
	// HostRAMHoldUntilMs (F82 hold bound) is when the hold bound ends the wait of a lease that holds its cards while the
	// host is asked for HostRAMWaitGiB: unix milliseconds, stamped when that wait begins and taken off only by admission (a
	// wait that ends any other way leaves it: a lease that still asks for the host must carry a moment by which somebody
	// releases it). 0 = no bound is known (the wait has not begun, or the bound is off and --wait alone ends it). It is what
	// `gpu status` reads to say when the lease will be released, and what the lease's hidden holder acts on if the reserve that
	// took it never releases it, since the bound can be a flag on one reserve and no other process sees that. Additive and
	// omitempty: an older reader ignores it.
	HostRAMHoldUntilMs int64 `json:"host_ram_hold_until_ms,omitempty"`
	// HostRAMHoldPhase says which moment HostRAMHoldUntilMs is: "outer" (a detached reserve's bound while it still clears the seat; the
	// host has not been asked), "wait" (the end of the wait for the host) or "release" (the reserve is releasing the lease and pushed
	// the stamp out). Empty = a stamp an older writer made, which was always the wait's. Taken off with the stamp by admission.
	// Additive and omitempty: an older reader ignores it.
	HostRAMHoldPhase string `json:"host_ram_hold_phase,omitempty"`
	// HolderGaveUpMs is when the lease's hidden holder gave up releasing it (unix milliseconds; 0 = it has not), and
	// HolderGaveUpWhy the clipped reason. Written best effort by a holder whose own release failed after its retries and which then
	// exits: from then on nothing polls the lease, and `gpu status` says so instead of promising a release at "its next poll".
	// Additive and omitempty: an older reader ignores both.
	HolderGaveUpMs  int64  `json:"holder_gave_up_ms,omitempty"`
	HolderGaveUpWhy string `json:"holder_gave_up_why,omitempty"`

	// --- record v2 (card-scoped leases). Every field is omitempty and unknown to a
	// pre-v2 reader, which ignores it: a record without Devices is whole-node. ---

	// Devices are the GPU UUIDs this lease claims. Empty = the whole node.
	Devices []string `json:"devices,omitempty"`
	// Group labels leases taken together for one job; informational.
	Group string `json:"group,omitempty"`
	// WrapperVersion is the build of the process that holds the lease.
	WrapperVersion string `json:"wrapper_version,omitempty"`
	// State is "granting" while a v2 grant is in flight under the epoch lock and
	// "active" once every card claim exists. Empty on a whole-node record. It is the
	// FENCE's word and nothing else: whether the lease's term was renewed is Expired
	// below, never a third State, because a reader that predates terms (checkV2,
	// render/gpu-lock.mjs) fences out any state but "active".
	State string `json:"state,omitempty"`

	// --- terms (plan P9). Additive and omitempty: a record without them is read as one
	// term of its declared window under the installed limits (term.go). ---

	// TermMs is the renewal term: how far a renewal moves the declared end. It is the
	// request capped at the installed gpu_max_term (24 h with a progress contract), never
	// more than the declared window.
	TermMs int64 `json:"term_ms,omitempty"`
	// RequestedMs is the window the caller asked for when that is above the cap on a term.
	// The declared window (ExpiresAtMs) is still the whole request: a request is
	// recorded, warned about and accepted, never shortened. Zero when the request was at or
	// under the cap.
	RequestedMs int64 `json:"requested_ms,omitempty"`
	// MaxTotalMs is how long after AcquiredAtMs the lease may be renewed at all (gpu_max_total,
	// never less than the declared window). Past it a lease that is still held reads
	// overdue however healthy its owner and progress look; it is still not freed.
	MaxTotalMs int64 `json:"max_total_ms,omitempty"`
	// Expired is stamped by the holder's own tick when the lease's term ended and was NOT
	// renewed (term.go). It is a LABEL: the heartbeat goes on, the claim stays, the lease is
	// still fenced and still current, and a later tick that finds the term renewable again
	// clears it. Nothing is freed or killed by it.
	Expired bool `json:"expired,omitempty"`
	// ExpiredWhy is the sentence behind Expired, recorded with it.
	ExpiredWhy string `json:"expired_why,omitempty"`

	// --- ownership (plan P8). Additive and omitempty: a record without Owner is an
	// UNKNOWN owner, never an orphan. See owner.go. ---

	// Owner is who asked for the lease (a session, a process, or a remote host).
	Owner *Owner `json:"owner,omitempty"`
	// Unattended: nobody is expected at the desk; the lease is judged by its progress
	// contract and its window, never by whether its owner is still around.
	Unattended bool `json:"unattended,omitempty"`
	// Progress is the progress contract: a file the job appends to and the window in
	// which it must move.
	Progress *Progress `json:"progress,omitempty"`
	// YieldGraceMs and OnYield are the job's own terms for being asked to stop (how long
	// it needs, and the command that makes it stop at a clean boundary). The HOLDER reads
	// them: when it is asked to yield (yield.go) it runs its own copy of OnYield, once. No
	// takeover command exists that reads them.
	YieldGraceMs int64  `json:"yield_grace_ms,omitempty"`
	OnYield      string `json:"on_yield,omitempty"`
	// OnYieldDir is the working directory of the process that took the lease, recorded
	// with OnYield: a reader that looks at the record later does not share it, and a
	// relative command ("touch work/STOP") means a different file from another directory.
	// The holder that runs the command is the process that recorded it, so it runs it in its own.
	OnYieldDir string `json:"on_yield_dir,omitempty"`
	// Yields is stamped by a holder that runs the yield request (yield.go): "wrapper" for the
	// `gpu reserve -- <command>` form and "detached" for the hidden holder of --detach. A record
	// without it was written by a build from before the request, or by a holder that never ticks it
	// (the media pipeline acquires in process), so no request can be made of its holder.
	Yields string `json:"yields,omitempty"`
	// Format is the record format of the binary that WROTE the record (RecordFormat). A
	// record without it was written by a binary that predates card-scoped leases: it cannot
	// declare cards, so a reader may INFER what it holds (infer.go). A record that carries it
	// is a statement by a binary that could have declared cards, so a whole-node record
	// carrying it means the whole node and is never narrowed by inference.
	Format int `json:"format,omitempty"`

	// Tree is the process tree the wrapper started, recorded by the wrapper (plan P10): pid and
	// start identity of each member, rewritten when the set changes. See tree.go.
	Tree []TreeMember `json:"tree,omitempty"`

	// treeUnknown is set on the reader's copy of a record (reader.judge, never on disk): a launch marker that may tie a live instance to
	// a lease whose wrapper is gone is being installed and cannot be read. Reclaimable reads it as "an instance may be running".
	treeUnknown bool
}

// RecordFormat is the Meta.Format every binary that understands card-scoped leases stamps.
const RecordFormat = 2

// Info is one point-in-time inspection.
type Info struct {
	Held      bool
	Class     Class
	Epoch     uint64
	PID       int
	Age       time.Duration
	Reason    string
	Origin    string
	JobID     string
	ExpiresAt time.Time
	// Exclusive mirrors Meta.Exclusive: the holder cleared the cards and expects
	// them to stay clear.
	Exclusive bool
	// Draining mirrors Meta.Draining: the holder is waiting for the seat to go
	// idle; new runs wait, in-flight runs complete.
	Draining bool
	// Clearing mirrors Meta.Clearing: the models the holder takes off its cards.
	Clearing []string
	// Command mirrors Meta.Command: what the holder is running, when it said.
	Command string
	// HostRAMGiB mirrors Meta.HostRAMGiB: the host RAM the holder declared (0 = none declared).
	HostRAMGiB float64
	// HostRAMCommitGiB mirrors Meta.HostRAMCommitGiB, read as the commit the holder declared: the field when the record has one,
	// else HostRAMGiB (a holder that declared one figure declared it for both).
	HostRAMCommitGiB float64
	// HostRAMWaitGiB mirrors Meta.HostRAMWaitGiB: host RAM the holder asked for and the host has not admitted yet.
	HostRAMWaitGiB float64
	// HostRAMWaitCommitGiB mirrors Meta.HostRAMWaitCommitGiB, read the same way (the field, else HostRAMWaitGiB).
	HostRAMWaitCommitGiB float64
	// HostRAMWaitCommitStated says the record carries a wait commit (Meta.HostRAMWaitCommitGiB above 0), which is a stated one,
	// as against the touched figure HostRAMWaitCommitGiB reads as when the record has none. AwaitHostRAM puts it to the rule.
	HostRAMWaitCommitStated bool `json:"-"`
	// HostRAMHoldUntil mirrors Meta.HostRAMHoldUntilMs: when the hold bound releases a lease that is waiting for the host
	// with its cards held (the outer bound a detached reserve stamps before its drain, then the wait's own end). Zero = no bound
	// is on the record.
	HostRAMHoldUntil time.Time
	// HostRAMHoldPhase mirrors Meta.HostRAMHoldPhase, normalised: HoldPhaseOuter, HoldPhaseWait or HoldPhaseRelease while a stamp is on
	// the record (a stamp without a phase is the wait's), empty without one.
	HostRAMHoldPhase string
	// HolderGaveUp mirrors Meta.HolderGaveUpMs, with the reason: the moment the lease's hidden holder gave up releasing it.
	HolderGaveUp    time.Time
	HolderGaveUpWhy string
	// HeartbeatAt is the holder's last renewal (the per-epoch heartbeat file,
	// else the acquisition stamp). Zero when unknown.
	HeartbeatAt time.Time
	// Devices are the cards this lease claims (GPU UUIDs); empty = the whole node.
	Devices []string
	// Epochs lists every live lease's epoch, lowest first. Epoch is the lowest of
	// them. A directory holds several leases at once only when card-scoped leases are
	// in use; a whole-node lease is always a single epoch.
	Epochs []uint64
	// Group and WrapperVersion mirror the record's v2 fields.
	Group          string
	WrapperVersion string
	// Legacy is true when the record was written by a binary that predates card-scoped
	// leases (no Meta.Format, no wrapper version) and declares no cards. Only such a record
	// is ever scoped by the evidence rule (infer.go): its writer could not have named cards,
	// so its silence is not a statement. A whole-node record from a binary that could have
	// declared cards (an explicit --whole-node, a reserve with the writer flag off, the
	// pipeline's own media lease) is the whole node by its writer's word.
	Legacy bool
	// Inferred is the card set a LEGACY whole-node record was scoped to by the evidence
	// rule (effective.go). It is never the record's claim: Devices stays what the record
	// declares, so the card table and the allocator read the lease as the whole node it
	// is. Consumers that ask "does this lease sit on my card" read EffectiveDevices.
	// Scope names where the effective set came from (the zero value reads as declared
	// when Devices is set and whole-node otherwise); ScopeWhy is the sentence behind a
	// legacy lease that stayed whole-node or was scoped; ScopeWidened marks an inferred
	// set that grew after it was first established.
	Inferred     []string
	Scope        ScopeSource
	ScopeWhy     string
	ScopeWidened bool
	// AcquiredAt is when the lease was taken (the acquirer's own stamp).
	AcquiredAt time.Time
	// Owner, Unattended, Progress, YieldGraceMs and OnYield mirror the record's
	// ownership fields (owner.go). Owner is nil for a record that names none.
	Owner        *Owner
	Unattended   bool
	Progress     *Progress
	YieldGraceMs int64
	OnYield      string
	OnYieldDir   string
	// Yields mirrors Meta.Yields: which form of holder runs the yield request ("" = a holder that
	// does not: a build from before it, or an in-process holder of this build).
	Yields string
	// Term, Requested and HardEnd mirror the record's terms (term.go): the renewal term, the
	// window the caller asked for when that was above the cap on a term (zero otherwise), and
	// the instant after which the lease is no longer renewed (AcquiredAt plus the maximum
	// total; zero for a record that carries none). Expired and ExpiredWhy mirror the label the
	// holder's tick stamped when the term ended unrenewed: held, fenced and heartbeating all
	// the same.
	Term       time.Duration
	Requested  time.Duration
	HardEnd    time.Time
	Expired    bool
	ExpiredWhy string
	// Leases lists every live lease on its own (lowest epoch first) when MORE THAN ONE
	// is live; it is nil otherwise. Info itself describes only the lowest, so a consumer
	// that decides "does a lease fence me" from Class, Exclusive and Draining must walk
	// Each(), or it judges one lease and is blind to the rest. Each entry carries its own
	// epoch only (Epochs has one element) and no Leases of its own.
	Leases []Info
	// TreeOrphan: the lease's wrapper is gone (dead, or its pid recycled) but a process of the
	// job it started is still alive, so the claim is kept. TreeLive are those processes and
	// TreeWhy the evidence for them (tree.go).
	TreeOrphan bool
	TreeLive   []TreeMember
	TreeWhy    string
}

// Each returns the leases an Info describes, one Info per lease: Leases when several are
// live, else the Info itself. A consumer's per-lease question (does THIS lease fence me,
// am I running UNDER this lease) is asked of each element, never of the lowest-epoch
// summary.
func (i Info) Each() []Info {
	if len(i.Leases) > 0 {
		return i.Leases
	}
	return []Info{i}
}

// Lease returns the record of one live lease of this inspection by epoch. Info itself
// describes only the lowest, so a consumer reporting something about ANOTHER lease (the
// most escalated of several: its owner, its progress contract, the command that takes it
// over) reads that lease's own record here and never mixes it with the lowest epoch's.
func (i Info) Lease(epoch uint64) (Info, bool) {
	if !i.Held || epoch == 0 {
		return Info{}, false
	}
	for _, l := range i.Each() {
		if l.Epoch == epoch {
			return l, true
		}
	}
	return Info{}, false
}

// HoldsEpoch reports whether epoch is one of the live leases this inspection saw.
// It is the comparison every "is this process inside the held lease" site must use:
// `info.Epoch == epoch` is wrong the moment a second lease is live, because Epoch is
// only the lowest of them.
func (i Info) HoldsEpoch(epoch uint64) bool {
	if !i.Held || epoch == 0 {
		return false
	}
	if len(i.Epochs) == 0 {
		return i.Epoch == epoch
	}
	for _, e := range i.Epochs {
		if e == epoch {
			return true
		}
	}
	return false
}

// Inherited reports whether this process runs under the ONE lease l describes: GPU_LEASE_EPOCH
// (threaded to its command by gpu reserve, and to the render runners by the pipeline's ambient
// lease env) equals that lease's epoch. The epoch is compared, never presence-checked, so a
// stale variable from a lease since handed on exempts nothing. Callers with several live leases
// ask it of each (Each, Where): a child of lease A is inside A and no other lease, so "inside
// any live lease" is never an exemption from every other lease.
func Inherited(l Info) bool {
	raw := strings.TrimSpace(os.Getenv("GPU_LEASE_EPOCH"))
	if raw == "" {
		return false
	}
	epoch, err := strconv.ParseUint(raw, 10, 64)
	return err == nil && epoch != 0 && epoch == l.Epoch
}

// Options configure an acquisition.
type Options struct {
	Reason string
	Origin string
	JobID  string
	// TTL is how long the holder declares it will need the card. Stamped into
	// ExpiresAtMs. Zero uses DefaultTTL.
	TTL time.Duration
	// Wait is how long Acquire keeps retrying while the card is legitimately held by
	// someone else. Zero means try exactly once. Only contention is waited out; a
	// configuration fault is returned immediately, because waiting cannot fix it.
	Wait time.Duration
	// Exclusive stamps Meta.Exclusive on a TEXT lease: the holder is clearing the
	// cards and the text-load gate must keep them clear. Ignored for media, whose
	// holder already blocks loads by class.
	Exclusive bool
	// WaitOut keeps Acquire polling for the whole Wait even when a TEXT holder's
	// declared window outlasts it. The short-circuit in Acquire is right for a tool
	// call with a 90 s budget, and wrong for a caller that would otherwise give the
	// job up: a declared window is a ceiling the holder usually releases before —
	// the wrapper form releases the moment its command ends. Measured live
	// 2026-09-09: a `gpu reserve --wait 2m` behind a `--for 3m` holder was refused
	// at once, and the holder released six seconds later.
	WaitOut bool
	// Draining stamps Meta.Draining (see Meta.Draining). Both classes: a media
	// holder that drains (`gpu reserve --class media --drain`) must let the runs
	// in flight finish exactly as a text holder does. Until 2026-09-22 the stamp
	// was dropped on a media lease, so the media class fenced those runs from
	// acquire and the drain waited on work it was itself blocking.
	Draining bool
	// Clearing stamps Meta.Clearing atomically when the lease record is created,
	// closing the post-acquire Restamp race where a resident model could accept
	// new work between grant and drain. Additive and optional.
	Clearing []string
	// Command is recorded as Meta.Command (clipped to commandClip runes).
	Command string
	// HostRAMGiB is the host RAM the holder declares it will touch: its working set (stamped as Meta.HostRAMGiB). The
	// grant is admitted against it (hostram.go): the available RAM less this and what leases already granted have yet
	// to touch must stay at or above the headroom (and see HostRAMCommitGiB for the commit side). 0 declares
	// nothing and is never read against the host. The callers resolve it: an explicit `gpu reserve
	// --ram`, else an estimate from the model files of the render call, else a class default
	// (internal/hostneed).
	HostRAMGiB float64
	// HostRAMCommitGiB is the commit the holder STATES it will be charged (stamped as Meta.HostRAMCommitGiB), admitted against the
	// OS commit limit where the OS enforces one. 0 = nothing stated: the commit is the same figure as HostRAMGiB and is admitted
	// against physical RAM less the headroom, the line a caller that declares one figure has always been held to. Above 0 it is
	// stated, even when it equals HostRAMGiB. The two differ for a job that commits more than it touches (a process tree measured
	// at 27.8 GiB touched and 58.1 GiB charged), and a stated commit is how such a job is judged on what it measured. A job whose
	// commit is smaller than its working set (mapped files count in the working set and not in the commit) cannot say so by leaving
	// this at 0, which reads as the touched figure; a commit stated below the working set is taken as stated.
	HostRAMCommitGiB float64
	// OnHostRAMWait, when set, is called ONCE per Acquire, at the first refusal on host-RAM grounds
	// of a request that will keep waiting (Wait > 0): the CLI prints the "waiting for host RAM" line
	// from it. Once, because a line per poll is a notification per second in the session that wraps
	// the reserve.
	OnHostRAMWait func(*ErrHostRAM)
	// HostRAMWaitGiB (F82) is host RAM the holder will ask for after it has cleared the agent seat itself, for a lease
	// that unloads the seat (`gpu reserve --unload-seat`): the grant neither compares it to the host nor declares it
	// (HostRAMGiB is 0 for it), because the memory it would wait for is held by the seat the lease's own unload frees.
	// It is stamped on the record (Meta.HostRAMWaitGiB) and admitted afterwards by Manager.AwaitHostRAM, by the one
	// rule, while the cards are still held. A caller sets either this or HostRAMGiB, not both: HostRAMGiB wins (the
	// grant admits it as always) and this is then ignored.
	HostRAMWaitGiB float64
	// HostRAMWaitCommitGiB is the commit twin of HostRAMWaitGiB (0 = the same figure, nothing stated; above 0 it is stated).
	HostRAMWaitCommitGiB float64
	// Devices names the cards the lease holds, by GPU UUID (plan invariant I2). Empty
	// is a WHOLE-NODE lease, the only kind that existed before record v2. A non-empty
	// set writes a v2 lease (per-card claims) and is refused unless the host has
	// enabled card-scoped leases (Manager.SetCardScoped).
	Devices []string
	// Group names a set of leases taken for one job (a fan-out batch); informational.
	Group string
	// WrapperVersion is the build that holds the lease. Whether the holder honours a yield
	// request is Yields, not this: every 0.18x build stamps a version and none of the older
	// ones ticks the request.
	WrapperVersion string

	// Owner is who asked for the lease; the zero Owner records none (unknown).
	Owner Owner
	// Unattended declares that nobody is expected at the desk. It requires a declared
	// TTL and a progress contract (ProgressFile and Stall), or the acquisition is refused
	// (ErrUnattendedContract).
	Unattended bool
	// ProgressFile and Stall are the progress contract: the file the job appends to and
	// how long it may go without that file moving. Both or neither.
	ProgressFile string
	Stall        time.Duration
	// YieldGrace and OnYield are the job's terms for being asked to stop; recorded on the
	// lease, and run by the holder when it is asked to yield (yield.go).
	YieldGrace time.Duration
	OnYield    string
	// Yields says this holder runs the yield request (YieldsWrapper or YieldsDetached); it is
	// stamped on the record. Leave it empty for a holder that never ticks the request.
	Yields string

	// QueuedSince, when set, is the arrival time the waiter this call registers carries instead
	// of now: a call that is handed a place in line keeps the position that place had.
	QueuedSince time.Time
	// ResumeToken names a place-keeping token (tokens.go) this call resumes. If the token can
	// still be resumed the waiter carries its original arrival time and the token is consumed;
	// if not, the call is a new arrival. LeaveToken reuses the id, so a caller keeps one name for
	// its place across re-calls.
	ResumeToken string
	// MaxTerm and MaxTotal override the installed term limits (config gpu_max_term_min and
	// gpu_max_total_min, SetDefaultTerms) for this acquisition; zero means the installed
	// value. See PlanTerm for what each one bounds. Neither shortens the window asked for.
	MaxTerm  time.Duration
	MaxTotal time.Duration

	// GrantCheck, when set, is asked of a QUEUED acquire at the moment the cards are granted to it
	// (VetGrant): an error gives the grant back and ends the wait with ErrGrantRefused instead of
	// handing the cards over. It is how a caller whose admission rested on readings that can change
	// while it waits (the display card's cap and the VRAM in use on it) re-asks them at
	// the grant and not only at the enqueue. It runs with the cards already claimed by this request,
	// so a reader of the lease directory sees its own claim.
	GrantCheck func() error

	// Cancel, when closed, ends a queued Acquire at its next poll with ErrCancelled: the waiter record leaves the line
	// through Acquire's own defer and nothing is claimed. It is for a caller that is told to stop while it stands in
	// line (the `gpu reserve` wrapper on a console close or a kill, which may stand there for --wait 8h): without it
	// the only way out of the wait was to end the process and leave its record in the line for a later reader to
	// prune. nil = never. It is checked before the waiter registers and before every attempt, so a request cancelled
	// before it began asks for nothing, even on a free card; a lease already granted when it closes is returned and
	// is the caller's to release.
	Cancel <-chan struct{}
}

// Manager binds a resolved state root. Construct with Open, which performs the
// refuse-to-start validation exactly once.
type Manager struct {
	root string
	// leaseOverride, when set, is the fully resolved lease directory (see LeaseDir).
	// It exists so every consumer can be handed the SAME directory rather than each
	// re-deriving one from a different input.
	leaseOverride string
	heartbeatTTL  time.Duration
	now           func() time.Time
	// sleep pauses between Acquire probes, and pollEvery is how long each pause is.
	// Both are injectable so a waiting test can advance its own clock instead of
	// spending real seconds.
	sleep     func(time.Duration)
	pollEvery time.Duration
	procStart func(pid int) (int64, bool)
	pid       int
	// waiterHeartbeatTTL overrides waiterStaleWindow's computed default (10x the
	// poll interval, floor 15s) — zero means "use the computed default". Tests
	// set this directly to observe heartbeat staleness without a real 15s wait,
	// the same seam pattern as sleep/pollEvery.
	waiterHeartbeatTTL time.Duration
	// tokenGrace overrides TokenGrace (tokens.go); zero means the default. Tests shrink it.
	tokenGrace time.Duration
	// cardScoped is the per-host switch (config gpu_card_scoped_leases). Off, a
	// device-scoped acquisition is refused and nothing but whole-node records is ever
	// written. Reading is never gated: a reader must understand a v2 directory whether
	// or not this process writes one (invariant I7).
	cardScoped bool
	// afterClaimHook, when set, runs right after a whole-node acquisition has made its
	// meta.json claim and before it verifies there is no device lease. Tests use it to
	// land a device lease in exactly that window; production never sets it. The epoch lock is already let go when it runs, so it may
	// take the lock itself (a device grant does).
	afterClaimHook func()
	// beforeClaimHook, when set, runs just before a whole-node acquisition creates its meta.json claim. A test uses it to look at
	// what is held at that instant (the epoch lock). Production never sets it.
	beforeClaimHook func()
	// legacyWriter makes this Manager write records the way a binary that predates card-scoped
	// leases did (no Format stamp). A test seam: production never sets it.
	legacyWriter bool
	// statHook and removeHook are test seams for filesystem failures a unit test
	// cannot otherwise provoke portably (an access error on e/, a removal that is
	// refused). nil means os.Stat and removeClaim; production never sets them.
	statHook   func(path string) (os.FileInfo, error)
	removeHook func(path string) error
	// writeProbe is a test seam for "this process cannot write the lease directory"; nil
	// means a real probe.
	writeProbe func(dir string) error
	// afterHostReadHook, when set, runs after a card-scoped grant has taken its host readings and before it takes the epoch
	// lock, so a test can land another grant in exactly that window. Production never sets it.
	afterHostReadHook func()
	// hostHeadroomGiB is this Manager's own host-RAM headroom (SetHostRAMHeadroom, a test seam); 0 = the
	// process-wide one config.Load installed (SetDefaultHostRAMHeadroom).
	hostHeadroomGiB float64
	// hostMem and workload are test seams for the host-RAM term: the host's memory reading (nil = the
	// real reader, gpuprobe.ReadHostMemory) and what the processes below a holder pid hold: TouchGiB is their
	// working set (resident) and CommitGiB their private bytes (nil = the real process-tree reader,
	// descendantsHeld). Production never sets them.
	hostMem  func() (gpuprobe.HostMemory, bool)
	workload func(holderPID int) (gpuprobe.HostLoad, bool)
	// observedClock stamps the commit samples of hostram_observed.go (nil = the wall clock). A test seam: production never sets it.
	observedClock func() time.Time
	// readOnly marks a view made by ReadOnly: the readers that prune a record they find dead or expired leave it.
	readOnly bool
}

// effectiveCommit is the commit a declaration stands for: the commit when one was declared, else the touched figure (a holder
// that declared one figure declared it for both quantities).
func effectiveCommit(touch, commit float64) float64 {
	if commit > 0 {
		return commit
	}
	return max(touch, 0)
}

// storedCommit is what goes on a record for a commit: the figure when one was stated, else nothing (the reader takes the touched
// figure, and a record of a holder that declared one figure is the record it always was). A stated commit equal to the touched
// figure is kept: it is stated, and a reader would take its absence for the default, which is judged against another line.
func storedCommit(commit float64) float64 { return max(commit, 0) }

// hostLoad is what the options declare of the host's memory: the working set, and the commit (the touched figure when no
// commit was declared). The commit is STATED when the options carry one above 0, even one equal to the working set; only a stated
// commit is judged against the OS commit limit (gpuprobe.HostLoad.CommitStated).
func (o Options) hostLoad() gpuprobe.HostLoad {
	return gpuprobe.HostLoad{TouchGiB: max(o.HostRAMGiB, 0), CommitGiB: effectiveCommit(o.HostRAMGiB, o.HostRAMCommitGiB), CommitStated: o.HostRAMCommitGiB > 0}
}

// DeclaresHostRAM says the lease declared any host memory (either quantity).
func (i Info) DeclaresHostRAM() bool { return i.HostRAMGiB > 0 || i.HostRAMCommitGiB > 0 }

// AsksForHostRAM says the lease waits to have host memory admitted (either quantity): it holds its cards and has not yet
// declared the figure (Meta.HostRAMWaitGiB).
func (i Info) AsksForHostRAM() bool { return i.HostRAMWaitGiB > 0 || i.HostRAMWaitCommitGiB > 0 }

// ErrCardScopedOff is returned by an acquisition that names devices on a host that
// has not enabled card-scoped leases.
var ErrCardScopedOff = errors.New("gpulease: card-scoped leases are not enabled on this host (config gpu_card_scoped_leases); " +
	"a lease that names devices cannot be written, and an older binary on this host would read it as a free card")

// EmulateLegacyWriter makes this Manager write records as a binary that predates card-scoped
// leases did: no Format stamp, so a reader sees a LEGACY whole-node record that the evidence
// rule (infer.go) may scope. It exists for the tests of every consumer of that rule, which
// have to hold a lease the way the one that prompted it was held; production never calls it.
func (m *Manager) EmulateLegacyWriter() { m.legacyWriter = true }

// SetCardScoped turns the device-scoped WRITER on or off for this Manager. It is the
// raw switch and checks nothing: production callers go through ApplyCardScopedConfig.
func (m *Manager) SetCardScoped(on bool) { m.cardScoped = on }

// ReadOnly returns a view of the same lease root whose readers of the line write nothing. Those readers (Waiters,
// Tokens, ResumeToken) prune a record they find dead, stale or expired, as housekeeping for whoever reads next; through
// the view they skip such a record exactly as before and leave it on disk. It is for a question that must not change
// the state it asks about (the media lane probe, internal/pipeline/medialane.go): a helper that reads the line through
// the view, gpualloc's included, prunes nothing. The view shares the root, the clock and the seams of m, and it does not
// stop an acquisition or a release made through it, which are not reads and which the probe never makes.
func (m *Manager) ReadOnly() *Manager {
	v := *m
	v.readOnly = true
	return &v
}

// prune removes a record a reader found dead, stale or expired, unless this is a ReadOnly view. Best effort, like
// every prune: the record is only debris, and the next reader that is allowed to write finds it again.
func (m *Manager) prune(path string) {
	if m.readOnly {
		return
	}
	_ = os.Remove(path)
}

// CardScoped reports whether this Manager may write card-scoped leases (the per-host
// switch, after ApplyCardScopedConfig).
func (m *Manager) CardScoped() bool { return m.cardScoped }

// ErrReaderAuditMissing is returned by ApplyCardScopedConfig when the config asks for
// card-scoped leases and the host has no green reader audit.
var ErrReaderAuditMissing = errors.New("gpulease: gpu_card_scoped_leases is set but this host has no green reader audit")

// ApplyCardScopedConfig is the production entry for the per-host switch (config
// gpu_card_scoped_leases). Asking for the writer is not enough: a binary or Node reader
// that predates the format reads a directory holding only device leases as a FREE card,
// so the writer stays off until the host carries a green reader audit, the marker file
// reader-audit.json beside the epoch counter. `gpu doctor` is the one writer of that
// marker, and it writes "green" only when every binary copy (node-swap backups and
// running images included), media-repo wrapper copy and Node reader it can find
// understands the per-epoch fence. This turns invariant I7 (audit before any writer)
// from a convention into a mechanism: no marker, no device lease.
//
// Off, it only switches the writer off. On without a green marker it leaves the writer
// off and returns an error wrapping ErrReaderAuditMissing that names the marker.
func (m *Manager) ApplyCardScopedConfig(on bool) error {
	if !on {
		m.cardScoped = false
		return nil
	}
	if !m.readerAuditGreen() {
		m.cardScoped = false
		return fmt.Errorf("%w: card-scoped leases stay off; the writer needs the marker %s with {\"result\":\"green\"}, "+
			"which `gpu doctor` writes once no binary or Node reader on this host predates the per-epoch fence",
			ErrReaderAuditMissing, m.readerAuditPath())
	}
	m.cardScoped = true
	return nil
}

// readerAuditPath is the marker `gpu doctor` writes.
func (m *Manager) readerAuditPath() string { return filepath.Join(m.gpuDir(), "reader-audit.json") }

// readerAuditGreen reads the marker. Anything but a readable {"result":"green"} is no audit.
func (m *Manager) readerAuditGreen() bool {
	b, err := os.ReadFile(m.readerAuditPath())
	if err != nil {
		return false
	}
	var a struct {
		Result string `json:"result"`
	}
	return json.Unmarshal(b, &a) == nil && a.Result == "green"
}

// pause waits between Acquire probes, tolerating a Manager built without a sleep seam.
func (m *Manager) pause(d time.Duration) {
	if m.sleep == nil {
		time.Sleep(d)
		return
	}
	m.sleep(d)
}

// pauseOrCancel is pause that a closed cancel channel cuts short, so a waiter told to stop is out of the line within
// a poll and not after one. A Manager with a sleep seam (tests) sleeps through it: the caller checks the channel
// after the pause either way.
func (m *Manager) pauseOrCancel(d time.Duration, cancel <-chan struct{}) {
	if cancel == nil || m.sleep != nil {
		m.pause(d)
		return
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
	case <-cancel:
	}
}

// cancelled reports whether the channel is closed; a nil channel never is.
func cancelled(c <-chan struct{}) bool {
	select {
	case <-c:
		return true
	default:
		return false
	}
}

// pollInterval is how long Acquire waits between probes.
func (m *Manager) pollInterval() time.Duration {
	if m.pollEvery > 0 {
		return m.pollEvery
	}
	return acquirePollInterval
}

// LeaseDir is THE resolver every consumer must use — the CLI, the pipeline, the
// read-only vision gate, and the render runners via GPU_LEASE_DIR.
//
// It exists because a second resolution order is how the lease silently splits in two.
// `gpu_lock_path`/GPU_LOCK were honoured by some consumers and ignored by others, so
// setting that supported field put the reservation verb and the render path on
// DIFFERENT directories, where they never contend — the original incident, restored
// with no warning. One function, one answer.
func LeaseDir(lockOverride, stateDir string) (string, error) {
	if o := strings.TrimSpace(lockOverride); o != "" {
		abs, err := filepath.Abs(o)
		if err != nil {
			return "", fmt.Errorf("gpulease: gpu_lock_path %q is not a valid path: %w", o, err)
		}
		if why := syncRootReason(abs); why != "" {
			return "", fmt.Errorf("gpulease: refusing gpu_lock_path %q: %s", abs, why)
		}
		warnPerUserOverride("gpu_lock_path", abs)
		return abs, nil
	}
	if v := strings.TrimSpace(os.Getenv("GPU_LOCK")); v != "" {
		abs, err := filepath.Abs(v)
		if err != nil {
			return "", fmt.Errorf("gpulease: GPU_LOCK %q is not a valid path: %w", v, err)
		}
		if why := syncRootReason(abs); why != "" {
			return "", fmt.Errorf("gpulease: refusing GPU_LOCK %q: %s", abs, why)
		}
		warnPerUserOverride("GPU_LOCK", abs)
		return abs, nil
	}
	root, err := ResolveStateRoot(stateDir)
	if err != nil {
		return "", err
	}
	return filepath.Join(root, "gpu", leaseDirName), nil
}

// perUserOverrideWarned makes the warning fire once per process, not once per
// acquisition — a waiter probing every second must not spam the log.
var perUserOverrideWarned sync.Once

// warnPerUserOverride says so, loudly, when an explicit override puts the
// machine-wide lease inside somebody's home directory.
//
// FOUND IN THE FIELD: a node carried a legacy `GPU_LOCK` from before this package
// existed, pointing at ~/.local-offload/gpu.lock. It was honoured silently, so the
// "machine-wide" lease was per-USER — the exact split this package was written to
// end, on a box that also runs a scheduled task. Nothing reported it; `gpu status`
// simply printed a state root under C:\Users and looked plausible.
//
// It WARNS rather than refuses, deliberately. An unwritable root and a cloud-synced
// root are always wrong, so those still refuse. A per-user path is merely RISKY and
// can be a deliberate choice on a single-user box — so the operator keeps the
// override and gains the one thing they were missing: knowing what it costs.
func warnPerUserOverride(source, abs string) {
	if !pathInsideHome(abs) {
		return
	}
	perUserOverrideWarned.Do(func() {
		fmt.Fprintf(os.Stderr,
			"warning: %s puts the GPU lease at %q, inside this user's home directory.\n"+
				"  The lease is meant to be MACHINE-WIDE: a process in another security context\n"+
				"  (a service, a scheduled task, a second user) resolves a DIFFERENT path, takes a\n"+
				"  DIFFERENT lease, and mutual exclusion silently evaporates — the failure this\n"+
				"  lease exists to prevent. Unset %s to use the machine-wide default.\n",
			source, abs, source)
	})
}

// pathInsideHome reports whether abs sits within the current user's home directory —
// i.e. whether a "machine-wide" lease placed there is actually per-user.
func pathInsideHome(abs string) bool {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return false
	}
	rel, rerr := filepath.Rel(home, abs)
	if rerr != nil {
		return false // different volume: definitively outside
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// Open resolves and VALIDATES the lease location, then returns a Manager. It returns
// an error rather than degrading: an unwritable or cloud-synced location is a
// refuse-to-start condition, never a silent fallback.
func Open(override string) (*Manager, error) { return OpenAt("", override) }

// OpenAt is Open with an explicit gpu_lock_path override, so the CLI and the pipeline
// resolve exactly the directory the render runners will be told to use.
func OpenAt(lockOverride, stateDir string) (*Manager, error) {
	lease, err := LeaseDir(lockOverride, stateDir)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(lease, 0o777); err != nil {
		// NAME THE REMEDY, not just the failure. Measured in the field: a Linux
		// services box upgraded past 0.23.0 and EVERY media job began deferring,
		// because the machine-wide default (/var/lib/local-offload) does not exist
		// and an unprivileged service user cannot create it. The installer is
		// Windows-only, so nothing creates that root on Linux — the refusal is
		// correct, but an operator reading "permission denied" has no way to know
		// which of two very different fixes applies.
		return nil, fmt.Errorf("gpulease: lease dir %q is not usable: %w.\n"+
			"  The GPU lease is machine-wide ON PURPOSE (a per-user path silently breaks mutual\n"+
			"  exclusion across security contexts), so it will not fall back. Either:\n"+
			"    1. create it once, world-writable, so every security context can contend:\n"+
			"         sudo mkdir -p %q && sudo chmod 0777 %q\n"+
			"       (deliberately NOT sticky: reclaiming a dead holder's lease means removing\n"+
			"        another user's file)\n"+
			"    2. or point state_dir at a local, unsynced path this user already owns.",
			lease, err, filepath.Dir(filepath.Dir(lease)), filepath.Dir(filepath.Dir(lease)))
	}
	if err := probeWritable(lease); err != nil {
		return nil, err
	}
	return &Manager{
		leaseOverride: lease,
		root:          filepath.Dir(filepath.Dir(lease)),
		heartbeatTTL:  DefaultHeartbeatTTL,
		now:           time.Now,
		sleep:         time.Sleep,
		procStart:     processStart,
		pid:           os.Getpid(),
	}, nil
}

// Root is the resolved state root (for diagnostics and for threading to the Node
// side as GPU_LEASE_DIR).
func (m *Manager) Root() string { return m.root }

// Dir is the resolved lease directory this Manager reads and writes.
func (m *Manager) Dir() string { return m.leaseDir() }
func (m *Manager) gpuDir() string {
	if m.leaseOverride != "" {
		return filepath.Dir(m.leaseOverride)
	}
	return filepath.Join(m.root, "gpu")
}
func (m *Manager) leaseDir() string {
	if m.leaseOverride != "" {
		return m.leaseOverride
	}
	return filepath.Join(m.gpuDir(), leaseDirName)
}
func (m *Manager) epochPath() string     { return filepath.Join(m.gpuDir(), epochFileName) }
func (m *Manager) epochLockPath() string { return filepath.Join(m.gpuDir(), epochLockName) }
func (m *Manager) metaPath() string      { return filepath.Join(m.leaseDir(), metaFileName) }

// clearUnloadMarkers removes the per-epoch "somebody already unloaded for this lease"
// markers the render path elects with. They MUST be cleared when the lease ends: a
// marker outliving its lease, combined with any epoch reuse, silently suppresses a
// needed unload and the next render runs against a full card.
func (m *Manager) clearUnloadMarkers() {
	entries, err := os.ReadDir(m.leaseDir())
	if err != nil {
		return
	}
	for _, e := range entries {
		// seen.<epoch> is the inferred-scope sidecar of a legacy lease (infer.go); a legacy
		// release is the only writer of a whole-node record, so sweeping all of them is safe.
		if strings.HasPrefix(e.Name(), "unloaded.") || strings.HasPrefix(e.Name(), "hb.") || strings.HasPrefix(e.Name(), seenPrefix) || strings.HasPrefix(e.Name(), orphanMarkPrefix) || strings.HasPrefix(e.Name(), yieldPrefix) {
			_ = removeClaim(filepath.Join(m.leaseDir(), e.Name()))
		}
	}
}

// ResolveStateRoot picks the machine-wide state root and REFUSES bad ones.
//
// Order: explicit override (config state_dir) > LOCAL_OFFLOAD_STATE_DIR env > platform
// default. The platform default is machine-wide on purpose (%ProgramData% on Windows,
// /var/lib on POSIX) — a per-user default is the defect this package exists to fix.
func ResolveStateRoot(override string) (string, error) {
	root := strings.TrimSpace(override)
	if root == "" {
		root = strings.TrimSpace(os.Getenv("LOCAL_OFFLOAD_STATE_DIR"))
	}
	if root == "" {
		root = defaultStateRoot()
	}
	if root == "" {
		return "", errors.New("gpulease: could not determine a machine-wide state root; set state_dir in config")
	}
	abs, err := filepath.Abs(root)
	if err != nil {
		return "", fmt.Errorf("gpulease: state root %q is not a valid path: %w", root, err)
	}
	if why := syncRootReason(abs); why != "" {
		return "", fmt.Errorf("gpulease: refusing state root %q: %s. A cloud-sync client "+
			"replicating a LOCK FILE between machines would hand the same GPU to two hosts. "+
			"Set state_dir to a local, unsynced path", abs, why)
	}
	return abs, nil
}

// defaultStateRoot is the machine-wide default per platform.
func defaultStateRoot() string {
	if runtime.GOOS == "windows" {
		if pd := os.Getenv("ProgramData"); pd != "" {
			return filepath.Join(pd, "local-offload")
		}
		return `C:\ProgramData\local-offload`
	}
	return "/var/lib/local-offload"
}

// syncRootExact are path segments that are cloud-sync roots only when they match a
// whole segment. Kept separate from the prefix set so short, ambiguous words cannot
// swallow legitimate directory names.
var syncRootExact = []string{
	"my drive", "google drive", "googledrive", "shared drives",
	"box sync", "nextcloud", "owncloud", "syncthing", "pcloud", "mega",
}

// syncRootPrefixes are the vendors whose real-world directory names carry suffixes:
// "OneDrive - Contoso", "Dropbox (Personal)", "iCloudDrive". Exact matching alone
// accepted every one of those.
var syncRootPrefixes = []string{"onedrive", "dropbox", "icloud"}

// syncRootReason returns a non-empty explanation when p sits under a known cloud-sync
// root. Empty means the path is acceptable.
//
// Matching is case-insensitive and SEGMENT-AWARE, never a bare substring: a legitimate
// "/srv/dropbox-exporter" must not be refused. Segment-aware prefixing keeps
// "Dropbox (Personal)" refused while leaving "dropbox-exporter" alone, because the
// latter's segment continues with '-' rather than ending or opening a qualifier.
// SEPARATORS ARE TREATED ALIKE ON EVERY PLATFORM. Splitting with filepath.ToSlash made
// this guard PLATFORM-DEPENDENT: on Linux ToSlash is a no-op, so
// `C:\Users\x\OneDrive\state` was one long segment, no marker matched a whole segment,
// and the refusal silently did nothing. A safety check that only works on the OS it was
// written on is worse than none, because it is trusted everywhere. The cost is that a
// POSIX directory whose NAME contains a backslash can now be split — pathological, and
// the failure mode is a clear refusal rather than silent breakage.
func syncRootReason(p string) string {
	norm := strings.ToLower(p)
	for _, seg := range strings.FieldsFunc(norm, func(r rune) bool { return r == '/' || r == '\\' }) {
		seg = strings.TrimSpace(seg)
		if seg == "" {
			continue
		}
		for _, marker := range syncRootExact {
			if seg == marker {
				return "path segment " + strconv.Quote(seg) + " is a cloud-sync root"
			}
		}
		for _, marker := range syncRootPrefixes {
			if seg == marker {
				return "path segment " + strconv.Quote(seg) + " is a cloud-sync root"
			}
			// "onedrive - contoso", "dropbox (personal)", "iclouddrive"
			if strings.HasPrefix(seg, marker) {
				rest := seg[len(marker):]
				if rest == "" || rest[0] == ' ' || rest[0] == '(' || rest == "drive" {
					return "path segment " + strconv.Quote(seg) + " is a cloud-sync root"
				}
			}
		}
	}
	return ""
}

// probeWritable proves the directory is actually writable NOW, rather than assuming
// it from a successful MkdirAll (which succeeds on an existing read-only dir).
func probeWritable(dir string) error {
	f, err := os.CreateTemp(dir, ".writeprobe-*")
	if err != nil {
		return fmt.Errorf("gpulease: state dir %q is not writable: %w. Refusing to fall back "+
			"to a per-user path — that silently breaks mutual exclusion across security contexts", dir, err)
	}
	name := f.Name()
	_ = f.Close()
	_ = os.Remove(name)
	return nil
}

// ---------------------------------------------------------------------------
// Reclaim rule
// ---------------------------------------------------------------------------

// Reclaimable decides whether an existing lease may be taken over. The rule is a
// deliberate CONJUNCTION, and both halves are load-bearing:
//
//	(holder is provably gone)  OR  (heartbeat is stale AND the declared window has expired)
//
// A bare heartbeat timeout is wrong: under the saturating benchmark a text
// reservation exists to protect, the holder can stall past any short TTL, and
// expiring it hands the card to a render mid-measurement — the exact incident.
// Pid-liveness alone is also wrong: `reserve --detach` spawns a PROXY holder that
// stays alive after the benchmark behind it dies, so a dead run could hold the card
// for its full declared window. Requiring BOTH staleness and expiry for the
// liveness-independent path, while letting provable death reclaim immediately,
// is the only combination that survives both.
//
// "Provably gone" is about the WRAPPER, not the job it started (plan P10, tree.go): a holder whose
// pid is dead or recycled is reclaimable only if no member of the tree it recorded is still the
// process that was recorded. This pure rule reads the record alone: a lease that recorded no tree has no member to hold it,
// so it is freed at once. The reader (reader.judge in tree.go) first folds in the other evidence that ties a live process to
// such a lease (a launch marker, or on Windows a child of the dead wrapper), and a lease with none alive is freed as before. A launch
// marker that is being installed cannot be read and so cannot say that none is alive: the reader sets treeUnknown on its copy of the
// record, and the lease is held for as long as the marker is (at most the freshness of its staged file, tree.go).
//
// A heartbeat that is UNKNOWN is not stale. The reader (reader.judge) passes it as RenewedAtMs 0, "no stamp", and a heartbeat nobody
// could read or examine (a rename is installing it, an I/O error that outlasted its wait) says nothing about the holder. What frees
// such a lease is the first half of the rule (the wrapper is gone: pid and start time) or `gpu release`; a heartbeat that stays unknown
// for good on a holder that is alive but hung keeps its lease until then. A file that can be examined is aged by its modification time,
// so a corrupt heartbeat nobody renews still goes stale (heartbeatAt).
func Reclaimable(m *Meta, now time.Time, heartbeatTTL time.Duration, procStart func(int) (int64, bool)) bool {
	if m == nil {
		return true // no/unreadable meta => stale, same rule the .mjs used
	}
	if m.Holder.PID <= 0 {
		// No identifiable holder: fall back to the declared window alone.
		return now.UnixMilli() > m.ExpiresAtMs
	}
	if wrapperGone(m, procStart) {
		// The wrapper is provably gone (its pid is dead, or alive but recycled for another
		// process). That proves the WRAPPER is gone, not the job it started: while a member of
		// the tree it recorded is still alive the card is in use and the claim is kept (plan
		// P10, tree.go). With no recorded member alive this rule frees the lease at once; the reader that has found a
		// live process by the other evidence passes it in Tree, so it is held.
		return len(liveMembers(m.Tree, procStart)) == 0 && !m.treeUnknown
	}
	nowMs := now.UnixMilli()
	// RenewedAtMs <= 0 is no stamp: the reader (reader.judge) leaves it 0 when the heartbeat is UNKNOWN, and a heartbeat nobody could
	// read is not evidence of a dead holder. Only the wrapper-gone half above frees such a lease (pid and start time), or `gpu release`.
	heartbeatStale := m.RenewedAtMs > 0 && nowMs-m.RenewedAtMs > heartbeatTTL.Milliseconds()
	windowExpired := nowMs > m.ExpiresAtMs
	return heartbeatStale && windowExpired
}

// ---------------------------------------------------------------------------
// Inspection
// ---------------------------------------------------------------------------

// reclaimable applies the shared rule using the PER-EPOCH heartbeat file rather than
// the value frozen into the record at acquisition. Without this, a holder that renews
// correctly still looks stale to every reader, because the record's RenewedAtMs is
// never updated any more.
func (m *Manager) reclaimable(meta *Meta, now time.Time) bool {
	if meta == nil {
		return true
	}
	r := m.reader()
	r.now = now
	effective, _ := r.judge(meta)
	return Reclaimable(&effective, now, m.heartbeatTTL, m.procStart)
}

// InspectDir reports the lease state at an explicit lease directory, for READ-ONLY
// consumers that do not own a Manager (the vision gate in internal/gpulock).
//
// It exists so there is ONE inspection path. A second reader that reconstructs the
// judgement from the record alone gets it wrong the moment any detail moves — when the
// heartbeat became a per-epoch file, a record-only reader saw a frozen RenewedAtMs and
// would call a live, renewing holder stale as soon as its declared window lapsed. Same
// divergence as the path split and the schema split, one more layer down.
//
// With card-scoped leases a directory can hold several leases at once. The Info it
// returns is the lowest live epoch's, so a caller that knows nothing about devices
// reads ANY live lease as a held card (the conservative reading, and today's for a
// whole-node lease); Info.Epochs lists every live epoch and InspectLeases returns one
// Info per lease.
func InspectDir(leaseDir string) Info { return inspectDirAt(leaseDir, time.Now(), DefaultHeartbeatTTL) }

func inspectDirAt(leaseDir string, now time.Time, hbTTL time.Duration) Info {
	info, _, _ := inspectDirDetailAt(leaseDir, now, hbTTL)
	return info
}

// InspectDirDetail is InspectDir plus the record behind the verdict: the raw
// Meta (nil when no record exists or it is unreadable) and whether it was
// judged reclaimable. A reader that wants to say "a lease record is left over
// from a holder that is gone" needs the second half — Inspect's zero Info
// cannot distinguish that from a free card (gpuactivity, 0.117.0).
func InspectDirDetail(leaseDir string) (Info, *Meta, bool) {
	return inspectDirDetailAt(leaseDir, time.Now(), DefaultHeartbeatTTL)
}

func inspectDirDetailAt(leaseDir string, now time.Time, hbTTL time.Duration) (Info, *Meta, bool) {
	return reader{dir: leaseDir, now: now, hbTTL: hbTTL, procStart: processStart}.detail()
}

// heartbeatAt reads the per-epoch heartbeat beside a lease record and says whether it could tell. The second result is false when the
// heartbeat is UNKNOWN, and the reclaim rule reads unknown as "not stale" (see reader.judge): a heartbeat that cannot be read says
// nothing about the holder, and the cost of acting on it is a live lease handed to a second job.
//
// The value, known, is:
//
//   - the content of hb.<epoch> when it reads and is a number not earlier than the stamp from the acquisition;
//   - the file's modification time when the file is there but its content is no use (empty, not a number, or a number earlier than the
//     acquisition, which no renewal can be: a torn write leaves a prefix of the digits, and a prefix of a number is a number) or the read
//     failed for any reason but the file being absent (a permission error that outlasted its wait, an I/O error). The file is aged like any
//     heartbeat: Renew writes a staged file and renames it over the live name, so a heartbeat renewed a moment ago has the time of that
//     write, and one nobody renews goes stale after the TTL, corrupt or not. The time is never earlier than the stamp either;
//   - the stamp from the acquisition when the read found the name absent and the file is SETTLED absent (no fresh staged file beside
//     the name, and the name still not there on a second look: statSettled), which is a holder that never renewed;
//   - unknown otherwise: the name is absent with a fresh staged file beside it (a rename is installing it), the read failed with
//     something other than an absence (or read a body that says nothing) and the file is then gone, or the read and the look at the file
//     both failed. A read that said absent and a look that then finds the file (the rename landed between the two) is the file's
//     modification time, above, and is known.
//
// It reads through a handle that shares delete (readSharedFile). Renew replaces the file by a rename over the live name, WITHOUT the
// epoch lock, so the sweep that reads it under that lock is not protected from it: an acquirer's probe and its locked sweep each meet
// the heartbeat, and a lease past its window is kept by nothing else. A read that met the rename and fell back to the acquisition stamp
// (hours old by then) called a live lease stale and let it be reclaimed.
func heartbeatAt(leaseDir string, meta *Meta) (at int64, known bool) {
	path := filepath.Join(leaseDir, "hb."+strconv.FormatUint(meta.Epoch, 10))
	b, err := readSharedFile(path)
	if err == nil {
		// A genuine renewal is never earlier than the moment the lease was taken. A number below that (a prefix of the digits of a
		// renewal that was torn, zero, a negative number) parses and is still no heartbeat: it says nothing, like an empty file.
		floor := max(meta.RenewedAtMs, meta.AcquiredAtMs, 1)
		if v, perr := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64); perr == nil && v >= floor {
			return v, true
		}
		// read, but it says nothing: age the file itself
	}
	fi, serr := statSettled(path)
	switch {
	case serr == nil:
		return max(fi.ModTime().UnixMilli(), meta.RenewedAtMs), true
	case err != nil && errors.Is(err, fs.ErrNotExist) && errors.Is(serr, fs.ErrNotExist):
		return meta.RenewedAtMs, true // settled absent: the holder never renewed
	}
	return 0, false
}

// infoFrom builds the public view. Age is time HELD, from the acquirer's own stamp.
func infoFrom(meta *Meta, now time.Time) Info {
	age := now.Sub(time.UnixMilli(meta.AcquiredAtMs))
	if age < 0 {
		age = 0
	}
	// A record with no declared end (missing, zero or negative expires_at_ms) has
	// no window: leave ExpiresAt as the zero Time, which every reader already
	// guards with IsZero. time.UnixMilli(0) is 1970, which IsZero rejects, so it
	// read as a window that lapsed decades ago.
	var expires time.Time
	if meta.ExpiresAtMs > 0 {
		expires = time.UnixMilli(meta.ExpiresAtMs)
	}
	return Info{
		Held:             true,
		Class:            meta.Class,
		Epoch:            meta.Epoch,
		PID:              meta.Holder.PID,
		Age:              age,
		Reason:           meta.Reason,
		Origin:           meta.Origin,
		JobID:            meta.JobID,
		ExpiresAt:        expires,
		Exclusive:        meta.Exclusive,
		Draining:         meta.Draining,
		Clearing:         append([]string(nil), meta.Clearing...),
		Command:          meta.Command,
		HostRAMGiB:       meta.HostRAMGiB,
		HostRAMCommitGiB: effectiveCommit(meta.HostRAMGiB, meta.HostRAMCommitGiB),

		HostRAMWaitGiB:       meta.HostRAMWaitGiB,
		HostRAMWaitCommitGiB: effectiveCommit(meta.HostRAMWaitGiB, meta.HostRAMWaitCommitGiB),

		HostRAMWaitCommitStated: meta.HostRAMWaitCommitGiB > 0,

		Devices:        append([]string(nil), meta.Devices...),
		Epochs:         []uint64{meta.Epoch},
		Group:          meta.Group,
		WrapperVersion: meta.WrapperVersion,
		AcquiredAt:     time.UnixMilli(meta.AcquiredAtMs),
		Unattended:     meta.Unattended,
		YieldGraceMs:   meta.YieldGraceMs,
		OnYield:        meta.OnYield,
		OnYieldDir:     meta.OnYieldDir,
		Yields:         meta.Yields,
		Owner:          cloneOwner(meta.Owner),
		Progress:       cloneProgress(meta.Progress),
		Legacy:         len(meta.Devices) == 0 && meta.Format < RecordFormat && strings.TrimSpace(meta.WrapperVersion) == "",
		Term:           time.Duration(meta.TermMs) * time.Millisecond,
		Requested:      time.Duration(meta.RequestedMs) * time.Millisecond,
		HardEnd:        hardEndOf(meta),
		Expired:        meta.Expired,
		ExpiredWhy:     meta.ExpiredWhy,

		HostRAMHoldUntil: holdUntilOf(meta.HostRAMHoldUntilMs),
		HostRAMHoldPhase: holdPhaseOf(meta),

		HolderGaveUp:    holdUntilOf(meta.HolderGaveUpMs),
		HolderGaveUpWhy: meta.HolderGaveUpWhy,
	}
}

func cloneOwner(o *Owner) *Owner {
	if o == nil {
		return nil
	}
	c := *o
	return &c
}

func cloneProgress(p *Progress) *Progress {
	if p == nil {
		return nil
	}
	c := *p
	return &c
}

// Inspect reports the current lease state. A reclaimable lease reports NOT held. With
// card-scoped leases it reports the lowest live epoch (see InspectDir); InspectFor and
// Leases narrow it.
func (m *Manager) Inspect() Info { return m.reader().primary() }

// isIOFailure is true for an error from reading a record that is a failure of the file system's and neither "absent" nor "the bytes
// are not a record": the file may well be there and be perfectly good, and the read failed (an access error while it is being
// replaced, a sharing violation, an I/O error). Callers that read a failure as "nothing there" are wrong about it.
func isIOFailure(err error) bool {
	if err == nil || errors.Is(err, fs.ErrNotExist) {
		return false
	}
	var pe *fs.PathError
	return errors.As(err, &pe)
}

func (m *Manager) readMeta() (*Meta, error) {
	b, err := readRecordFile(m.metaPath())
	if err != nil {
		return nil, err
	}
	var meta Meta
	if err := json.Unmarshal(b, &meta); err != nil {
		return nil, err // corrupt => treated as stale by callers
	}
	return &meta, nil
}

// ---------------------------------------------------------------------------
// Acquisition
// ---------------------------------------------------------------------------

// Lease is a held lease. Every irreversible action must be preceded by Check().
type Lease struct {
	mgr   *Manager
	epoch uint64
	class Class
	// v2 marks a card-scoped lease: its record is e/<epoch>.json and its fence is the
	// per-card claims, not meta.json. devices are the cards it holds.
	v2      bool
	devices []string
	// tree is the last process tree this holder recorded (tree.go).
	tree treeState
	// done is set once by the first Release. Atomic because a holder's
	// release paths can run concurrently (a deferred Release beside a cleanup
	// or signal path) — a plain bool was a data race under -race.
	done atomic.Bool
}

// Epoch is the fencing token. Threaded to child processes as GPU_LEASE_EPOCH so an
// inherited-lease child can prove it still holds what its parent acquired.
func (l *Lease) Epoch() uint64 { return l.epoch }
func (l *Lease) Class() Class  { return l.class }
func (l *Lease) Dir() string   { return l.mgr.leaseDir() }

// Devices are the cards the lease holds (GPU UUIDs); empty = the whole node.
func (l *Lease) Devices() []string { return append([]string(nil), l.devices...) }

// TryAcquire attempts to take the card once. It returns *ErrHeld when someone else
// legitimately holds it, so the caller can report a real ETA instead of a bare error.
//
// IT BYPASSES THE WAITER QUEUE: it neither registers nor consults the line, so on a card that
// is free it wins ahead of every registered waiter, however long they have stood there. That is
// the defect register D-1xx-3 closed for every production claim (Acquire, with or without a
// Wait, is the gated door). TryAcquire is for setup and tests, and for Acquire's own gated
// attempt, which has already checked the line; a production path that wants the card calls
// Acquire.
func (m *Manager) TryAcquire(class Class, opts Options) (*Lease, error) {
	if !class.Valid() {
		return nil, fmt.Errorf("gpulease: unknown class %q (want %q or %q)", class, ClassMedia, ClassText)
	}
	if verr := opts.validateOwnership(); verr != nil {
		return nil, verr
	}
	devs, derr := NormalizeDevices(opts.Devices)
	if derr != nil {
		return nil, derr
	}
	if len(devs) > 0 {
		if !m.cardScoped {
			return nil, ErrCardScopedOff
		}
		opts.Devices = devs
		return m.tryAcquireDevices(class, opts, devs)
	}
	for attempt := 0; attempt < 3; attempt++ {
		// CHEAP PROBE FIRST. A waiter re-tries once a second, and issuing a fencing
		// token is the most expensive step here — it takes a machine-wide lock and does
		// four file operations. Bumping before we know the card is even free made a
		// polling waiter burn all of that every second and churn the counter ~90 times
		// per wait, for a claim that could not possibly succeed. This is ONLY an
		// optimisation: the O_EXCL claim below is still the sole arbiter, so a card that
		// frees between this read and that create just costs one wasted iteration.
		if info := m.Inspect(); info.Held {
			return nil, m.heldErr(info)
		}

		// HOST RAM, after the card is shown free and before an epoch is spent on it (a refusal here
		// burns no fencing token). Nothing else is live (any live lease would have been ErrHeld
		// just above), so no part of another lease is still to load; see hostram.go for why no lock
		// is needed on this path.
		if e := m.hostRAMRefusal(opts, nil); e != nil {
			return nil, e
		}

		// THE DIRECTORY IS A CONTAINER, NEVER A CLAIM. Creating it must be
		// non-exclusive: when Go claimed by creating the directory while Node claimed
		// by exclusively creating meta.json, the two sides held DIFFERENT atomic
		// tokens, and a Node claim landing between Go's mkdir and Go's record was
		// silently overwritten — one GPU, two holders. Regression test:
		// TestGoDoesNotClobberANodeClaimMadeInsideItsAcquireWindow.
		if err := os.MkdirAll(m.leaseDir(), 0o777); err != nil {
			return nil, fmt.Errorf("gpulease: could not create lease dir: %w", err)
		}

		// The epoch is taken BEFORE the claim so the record can be written in the SAME
		// call that creates it. Creating the token empty and filling it in afterwards
		// left a window where the claim was present but unparseable — a reader with no
		// grace period reads that as debris and deletes a live claim. A failed claim
		// therefore burns an epoch number, which is harmless: the counter only has to
		// be monotonic, never gapless.
		//
		// THE EPOCH, THE RECORD AND THE CLAIM ARE ONE CRITICAL SECTION under the epoch
		// lock, as a card grant's are. The claim is an exclusive create of the name a
		// holder's restamp replaces by a rename, and the restamp holds this lock: with
		// the lock let go as the epoch was issued, a create could land inside the
		// restamp (on Windows a rename over a name can leave it absent for tens of
		// milliseconds while it runs) and the rename then replaced the created claim
		// with the holder's record, a claim made and gone with the grant told it held
		// the card. What the record needs from the process and from files (the holder's
		// process start, the session registry) is read before the lock is taken
		// (draftRecord), so the section is the epoch's two file operations, the record's
		// encoding and the create. Nothing that takes the lock again runs inside it
		// (the verification and the reclaim below do, after it).
		draft := m.draftRecord(class, opts)
		var epoch uint64
		var claimErr error // the exclusive create's answer: nil is a claim made
		lerr := m.withEpochLock(func() error {
			m.sweepStagedMetaLocked() // a dead restamp's leftover beside meta.json: one remove (devices.go)
			var berr error
			if epoch, berr = m.bumpEpochLocked(); berr != nil {
				return berr
			}
			rec, rerr := m.finishRecord(draft, epoch)
			if rerr != nil {
				return rerr
			}

			// THE CLAIM: exclusive creation of meta.json, written complete in one call.
			// This single token is what makes cross-language mutual exclusion real rather
			// than merely documented.
			if m.beforeClaimHook != nil {
				m.beforeClaimHook()
			}
			f, cerr := createClaim(m.metaPath())
			if cerr != nil {
				claimErr = cerr
				return nil
			}
			_, werr := f.Write(rec)
			cerr = f.Close()
			if werr != nil || cerr != nil {
				_ = removeClaim(m.metaPath()) // drop a claim we could not complete
				return fmt.Errorf("gpulease: writing lease claim: %w", errors.Join(werr, cerr))
			}
			return nil
		})
		if lerr != nil {
			return nil, lerr
		}
		if claimErr == nil {
			if m.afterClaimHook != nil {
				m.afterClaimHook()
			}
			// A card-scoped lease may have been granted while we were claiming: the
			// two kinds arbitrate under the epoch lock (see verifyNoDeviceLeases). A
			// host that has never written a device lease has no e/ directory and pays
			// nothing here.
			if m.hasV2Dir() {
				if verr := m.verifyNoDeviceLeases(epoch); verr != nil {
					return nil, verr
				}
			}
			// What an older binary's release leaves behind (seen.<epoch>, the inferred-scope
			// sidecar of a lease it knew nothing about) is debris the moment its lease is gone.
			m.sweepSeen(map[uint64]bool{epoch: true})
			return &Lease{mgr: m, epoch: epoch, class: class}, nil
		}
		if !os.IsExist(claimErr) {
			return nil, fmt.Errorf("gpulease: could not claim the lease: %w", claimErr)
		}

		// Someone else holds the claim.
		meta, rerr := m.readMeta()
		if isIOFailure(rerr) && m.keeperAlive(0, m.metaPath()) {
			// Present and not readable, and its holder is alive: held, whatever the age of the record (keeper.go).
			return nil, m.unreadableHeld(0, m.metaPath())
		}
		if rerr != nil && m.claimIsFresh() {
			// Present but not yet parseable: a claim caught mid-write. Treat it as
			// held rather than stealing it — the alternative is a race where two
			// acquirers each decide the other's half-written claim is garbage.
			return nil, &ErrHeld{Info: Info{Held: true, Reason: "claim in progress"}}
		}
		if !m.reclaimable(meta, m.now()) {
			return nil, m.heldErr(m.holderInfo(meta))
		}
		// Remove only the CLAIM, never the container: another acquirer may be working
		// inside this directory right now.
		if err := m.removeStaleClaim(meta); err != nil {
			// A reclaim we cannot perform is not a free lease. Report it as held rather
			// than looping — spinning here once pegged a core forever.
			return nil, fmt.Errorf("gpulease: cannot reclaim the stale lease at %s: %w", m.metaPath(), err)
		}
	}
	return nil, m.heldErr(m.holderInfo(nil))
}

// removeStaleClaim removes the claim ONLY IF it is still stale when looked at
// again. judged is the record the caller judged stale — nil when the caller
// judged an unreadable claim debris.
//
// The decision to reclaim comes from one read and the removal is by path. In
// between, a faster acquirer can reclaim the SAME stale record and create its own
// claim — and a removal that does not look again deletes THAT one: a lease
// granted and gone before its holder did anything with it. (Register C-59: one
// way a draining reserve can lose its epoch to a concurrent acquire. Found by
// reading and reproduced by
// TestASlowReclaimerNeverDeletesTheClaimTheFirstReclaimerMade; whether it caused
// a live loss is unproven.)
//
// So the removal runs under the epoch lock — the lock Restamp holds, and the one
// a rival's own reclaim must take — reads the record again, and removes it only
// if it is STILL stale. A claim that moved on (a rival reclaimed it and took the
// card, a rival is still writing its record, the holder came back to life) is
// left alone and the caller's loop judges it afresh.
//
// What stays is a window of a few microseconds between this read and the
// removal, open only to a holder that releases (or an operator who releases) at
// that very instant: creating the next claim needs the old one gone, so no
// rival can slip a claim in underneath.
func (m *Manager) removeStaleClaim(judged *Meta) error {
	return m.withEpochLock(func() error {
		cur, err := m.readMeta()
		switch {
		case err != nil:
			// Gone, or unreadable, under the lock. A claim the caller PARSED a
			// moment ago is then a record that is gone or failed to read, not
			// debris: leave it for the next look. One the caller already judged
			// unreadable is debris only while it is OLD: a claim this new is a
			// rival's, caught between its create and its write — the same grace
			// the caller applied before it judged.
			if judged != nil || m.claimIsFresh() {
				return nil
			}
			if isIOFailure(err) && m.keeperAlive(0, m.metaPath()) {
				return nil // unreadable, not corrupt, and its holder is alive (keeper.go)
			}
		case !m.reclaimable(cur, m.now()):
			return nil // no longer stale: a new holder's claim, or the old holder came back
		}
		return removeClaim(m.metaPath())
	})
}

// holderInfo describes the current holder for an ErrHeld, falling back to the record we
// already read.
//
// A fresh Inspect() can lose a race with the holder's release and return a ZERO Info,
// which renders as `gpu busy: held by a lease (0s, reason "")`. That string is not
// decoration: it is what an agent reads to decide whether retrying is worth it.
func (m *Manager) holderInfo(meta *Meta) Info {
	if info := m.Inspect(); info.Held {
		return info
	}
	if meta != nil {
		return infoFrom(meta, m.now())
	}
	return Info{Held: true, Reason: "released while we were claiming it"}
}

// Acquire takes the card, retrying for up to opts.Wait while someone else legitimately
// holds it. Zero Wait is ONE attempt, still behind every registered waiter that conflicts
// with this request (the no-wait note below): it is not a bare TryAcquire.
//
// WHY A BOUNDED WAIT AND NOT A SINGLE TRY: the lock this package replaced existed to
// ORGANIZE concurrent GPU jobs into a serial queue, not to cancel them — a render that
// arrives thirty seconds into someone else's render should run thirty seconds later,
// not fail. Trying once turns ordinary contention into a dropped job.
//
// WHY BOUNDED AND NOT THE OLD 30 MINUTES: the caller is usually a single tool call, and
// a tool call that blocks for half an hour is indistinguishable from a hang. Past the
// window the honest answer — "held by <class>, <n>s in" — is more useful to an agent
// that can retry than another twenty minutes of silence.
//
// Only *ErrHeld is retried. An unwritable or cloud-synced lease location is returned
// immediately: it is a configuration fault, and waiting cannot fix it.
func (m *Manager) Acquire(class Class, opts Options) (*Lease, error) {
	// A device request is validated and flag-checked BEFORE it queues: waiting for a
	// lease this host can never write is a hang, not a queue.
	devs, derr := NormalizeDevices(opts.Devices)
	if derr != nil {
		return nil, derr
	}
	if len(devs) > 0 && !m.cardScoped {
		return nil, ErrCardScopedOff
	}
	opts.Devices = devs
	// A NO-WAIT ACQUIRE IS ONE GATED ATTEMPT, NOT A BARE TryAcquire (register D-1xx-3,
	// 2026-10-09). This used to return TryAcquire straight away for Wait <= 0, so a caller
	// that could not wait never consulted the waiter queue at all: a card freed in the
	// window between a release and the front waiter's next poll tick went to whichever
	// fresh no-wait claim landed in it. Measured live on the reference 3-card box: a recipe
	// chaining `gpu reserve` calls back to back (each call's first probe was such a bare
	// claim) took the same card as epochs 1320, 1321 and 1322 while a text waiter
	// registered for 1h26m sat front of queue the whole time. The no-wait path now runs the
	// SAME registered, front-of-queue gated loop below with a deadline of now: one attempt
	// if this caller is front of the line, else the queue's answer (ErrHeld for a held
	// card, ErrStillQueued naming the waiter ahead for a free one). Registering costs one
	// file write and nothing else when nobody is in line.
	wait := opts.Wait
	if wait < 0 {
		wait = 0
	}
	deadline := m.now().Add(wait)

	// NEVER WAIT FOR SOMETHING THAT CANNOT HAPPEN, checked ONCE against
	// whoever holds the card AT THE MOMENT Acquire WAS CALLED — a read-only
	// Inspect, never a claim attempt, so it costs no epoch and cannot race.
	// A `text` reservation carries an operator's DECLARED duration (`gpu
	// reserve --for 45m`), so if it outlasts our whole window there is
	// nothing to wait for: polling first only delays the identical answer
	// and keeps a waiter doing file reads for no reason.
	//
	// DELIBERATE ABOUT *WHEN*: this must run BEFORE registering as a waiter,
	// against an Inspect taken right now — never against whatever a later
	// CLAIM attempt happens to see once we reach the front of the queue.
	// Those are different holders in general: several waiters can cycle
	// through the SAME card during one waiter's queue time (five short-lived
	// text holders in TestQueuedWaitersAreServedInArrivalOrder), each with
	// its own default declared TTL, and a waiter's own first CLAIM attempt
	// only fires once it is front-of-queue — by which point "whoever
	// currently holds it" is routinely a fellow waiter's own brief hold, not
	// the long-lived holder that was here when we started waiting. Gating
	// this check on a later claim attempt (tried and reverted) fired the
	// short-circuit against those brief fellow-waiter holds and gave up
	// early even though every one of them released within milliseconds —
	// reproduced directly: 2 of 5, then 2 of 6 waiters failed with "declared
	// until ..." though nothing outlasted their real budget. Checking the
	// CALL-TIME holder instead restores the original meaning: "is it
	// pointless to even start queueing" — not "is whatever I happen to see
	// once it is my turn."
	//
	// A `media` lease is deliberately NOT treated this way. Its expiry is a
	// timeout CEILING, not a promise — a video job declares a 25-minute
	// budget and routinely finishes in three — so short-circuiting on it
	// would drop jobs that were about to be served.
	//
	// Unless the caller said WaitOut: for it the window is information, not
	// a verdict (see Options.WaitOut).
	if info := m.InspectFor(devs); wait > 0 && info.Held && !opts.WaitOut && info.Class == ClassText &&
		!info.ExpiresAt.IsZero() && info.ExpiresAt.After(deadline) {
		return nil, m.heldErr(info)
	}

	// REGISTER BEFORE THE FIRST CLAIM ATTEMPT, not after it (register D-1xx,
	// 2026-09-23). The old code tried once, unregistered, and only registered
	// as a waiter once THAT try failed — so a brand-new Acquire's very first
	// TryAcquire was never gated by isFrontOfQueue at all, whatever else was
	// already queued. Measured live: waiter pid 7864 registered at 15:30:28
	// behind holder pid 13832's epoch 111; the holder released epoch 111 and
	// immediately re-acquired as epoch 113 (~15:31) and again as epoch 114
	// (~16:01) — each time its OWN fresh Acquire call won the just-freed card
	// via this unregistered fast path, because nothing about the front-of-queue
	// check ever applied to it. Pid 7864 sat "queued ... 41m in line" the whole
	// time and only got the card at 16:12:20, once the other session finally
	// stopped chaining leases. A process that just released has no inherent
	// disadvantage against a poll-based waiter — it can call Acquire again in
	// the same instant, with none of the up-to-one-poll-interval delay a
	// genuinely new arrival would have — so "bounded by one poll interval" was
	// never true for exactly this shape of caller, only for an unrelated one.
	//
	// Registering unconditionally, before ever probing the card, costs nothing
	// in the common uncontested case: with no other waiters, isFrontOfQueue is
	// immediately true and the first attempt below still fires without
	// waiting a single poll interval, exactly like the old fast path did.
	if cancelled(opts.Cancel) {
		return nil, ErrCancelled // told to stop before it began: no record in the line, no attempt
	}
	self, unregister := m.registerWaiter(class, opts)
	defer unregister()
	var err error
	toldHostRAM := false
	for first := true; ; first = false {
		if !first {
			remaining := deadline.Sub(m.now())
			if remaining <= 0 {
				if err != nil {
					return nil, err // the most recent holder, not the first one we saw
				}
				// NEVER a bare (nil, nil): with the front-of-queue gate now
				// covering the very first attempt too, a waiter that never
				// once reached front-of-queue for its whole window (blocked
				// the entire time behind another registered entry that never
				// itself calls TryAcquire — e.g. RegisterSeatWaiter's seat/
				// text-load admission, register D-1xx-2) falls straight
				// through to here with err still at its zero value. Returning
				// that nil error alongside a nil *Lease reads as SUCCESS to
				// every caller that checks err before touching the lease —
				// reproduced directly (TestReturningHolderCannotJumpAn
				// AlreadyRegisteredWaiter): a nil-error return panicked the
				// very next line, l.Release(), on a nil *Lease.
				return nil, queueTimeoutErr(m, self, wait)
			}
			pause := m.pollInterval()
			if remaining < pause {
				pause = remaining
			}
			m.pauseOrCancel(pause, opts.Cancel)
			if cancelled(opts.Cancel) {
				return nil, ErrCancelled // the waiter leaves the line through the defer above
			}

			// Prove we are still actually polling, whether or not we are front
			// of queue this tick: an alive-but-wedged waiter (suspended, stuck
			// in another goroutine, an old binary whose loop exited without
			// unregistering) would otherwise read as a live waiter FOREVER —
			// pid liveness alone cannot see the difference between "queued"
			// and "queued and no longer actually trying". See isFrontOfQueue /
			// waiterStaleWindow for the reader side. The very first iteration
			// needs no refresh: registerWaiter just stamped SinceMs.
			m.refreshWaiter(self)
		}

		// FIFO: only the oldest live, RECENTLY-POLLING waiter attempts the
		// claim this tick — including on the very first iteration, which is
		// the whole fix above. Every other waiter just loops back to sleep —
		// attempting anyway is exactly the unordered race that let a later
		// arrival (or a returning holder's own fresh call) win a just-freed
		// card out from under an earlier one. This costs nothing when
		// uncontested: a waiter alone in the queue is always front-of-queue.
		if !m.isFrontOfQueue(self) {
			continue
		}

		got, aerr := m.TryAcquire(class, opts)
		if aerr == nil {
			if verr := m.VetGrant(got, opts); verr != nil {
				return nil, verr
			}
			return got, nil
		}
		var short *ErrHostRAM
		switch {
		case errors.As(aerr, &short) && !short.Impossible:
			// HOST RAM, NOT THE CARDS (hostram.go). The cards are free and this request is first in
			// line for them, but the host's memory cannot take what it declared on top of what is
			// committed and what the leases already granted have yet to load. It stays in the SAME
			// line, in the same place, marked on its record as waiting for host RAM (so `gpu status`
			// says what it is waiting for), and tries again next tick. A request behind it for the
			// same cards stays behind it, as it would behind any other waiter.
			err = aerr
			if wait > 0 {
				// Ask the host to give back memory it holds for something that can return it (relief.go: the WSL VM's
				// page cache, when the operator turned that on). It returns at once; the next tick reads the host again.
				m.relieveHostRAM(short.HostRAMCheck)
			}
			if self.WaitingFor != WaitHostRAM {
				self.WaitingFor = WaitHostRAM
				m.refreshWaiter(self)
				if wait > 0 && !toldHostRAM && opts.OnHostRAMWait != nil {
					toldHostRAM = true
					opts.OnHostRAMWait(short)
				}
			}
			continue
		case errors.As(aerr, new(*ErrHeld)):
			err = aerr
			if self.WaitingFor != "" {
				self.WaitingFor = ""
				m.refreshWaiter(self)
			}
		case errors.As(aerr, new(*errEpochLockBusy)):
			// Transient contention on the machine-wide epoch lock must not abort
			// a long --wait budget; retry on the next poll tick.
			err = aerr
		default:
			// An impossible need included: waiting cannot cure it, so the request ends here.
			return nil, aerr
		}
	}
}

// queueTimeoutErr builds Acquire's timeout error for the case where this
// waiter's whole window elapsed without it EVER reaching front-of-queue —
// so there is no captured *ErrHeld from a real attempt to fall back on. The
// card itself can be completely FREE at this instant (a non-attempting
// registrant, such as a seat/text-load admission's RegisterSeatWaiter, can
// hold the front of the line indefinitely without ever claiming), so a bare
// m.Inspect() would misreport "not held" and the true reason — queued behind
// an entry that never tries — would be silently lost. Named after the waiter
// that is actually ahead of self when Inspect itself has nothing to say.
//
// "Ahead" is the rule isFrontOfQueue applies, no looser (holdsBack): older than self
// (waiterBefore) AND wanting a card self wants (devicesConflict), unless it waits only
// on host RAM and self declares none (BlocksArrival). Naming the
// first OTHER waiter in the listing instead pointed a request at an entry on a
// disjoint card, or at one that arrived after it, as the thing it was waiting
// for (the pre-ship review of D-1xx-3, 2026-10-09). waited is the window this request stood in line
// (0 for a single gated attempt), so the message does not claim a wait that
// never happened.
func queueTimeoutErr(m *Manager, self Waiter, waited time.Duration) error {
	if info := m.InspectFor(self.Devices); info.Held {
		return m.heldErr(info)
	}
	for _, w := range m.Waiters() {
		if w.path == self.path || !holdsBack(w, self) {
			continue
		}
		what := "which has not claimed the card"
		if w.WaitingFor == WaitHostRAM {
			// The cards are free; what it is short of is memory. Say so, and what it asked for.
			what = fmt.Sprintf("which is waiting for host RAM (needs %.1f GiB) and has not claimed the card", w.HostRAMGiB)
		}
		return stillQueuedErr(waited, fmt.Sprintf("pid %d (%s, reason %q), %s", w.PID, w.Class, w.Reason, what))
	}
	// A place held for a caller who left (tokens.go) keeps the line just as a waiter does.
	for _, t := range m.Tokens() {
		if t.ID != self.Token && m.tokenLive(t) && t.SinceMs < self.SinceMs && devicesConflict(t.Devices, self.Devices) &&
			t.HoldsItsCardsAgainst(self.HostRAMGiB > 0) {
			return stillQueuedErr(waited, fmt.Sprintf("a place held for another caller (%s, %s, reason %q), who may still come back for it", t.ID, t.Class, t.Reason))
		}
	}
	// Whoever was ahead is gone by now (it claimed and released, or left the
	// line) and nothing else is: the card is free for a retry. Reachable, if
	// rare, because the blocker can leave between the gate's check and this
	// reading; the answer stays a place-in-line one (ErrStillQueued) so callers
	// that treat it as busy retry or queue, and its words are true of a request
	// that waited and of one that did not.
	return stillQueuedErr(waited, "an earlier request that has left the line since; the card is free to retry")
}

// claimGrace is how long a present-but-unparseable meta.json is treated as a claim in
// progress rather than debris. The write follows its exclusive create immediately, so
// this only has to cover a scheduling hiccup.
const claimGrace = 10 * time.Second

// claimIsFresh reports whether the claim file was created recently enough to be a
// write in progress.
func (m *Manager) claimIsFresh() bool {
	fi, err := statSettled(m.metaPath())
	if err != nil {
		// The claim is replaced by a rename over the live name (restampWholeLocked). One that cannot be examined because a rename may be
		// installing it is a claim in progress, held and not debris: calling it stale would have it removed.
		return errors.Is(err, errRenameInFlight)
	}
	return m.now().Sub(fi.ModTime()) < claimGrace
}

// recordDraft is a lease record without what only the grant itself can say: the epoch it is issued and the instant it is granted at.
// Everything else in it (the holder's process start, the owner and the session registry behind it, the term plan) is read from the
// process and from files, which takes time, and none of it needs the epoch. A grant that holds the epoch lock builds the draft before
// it takes the lock and only finishes it inside, so those reads are not paid while every other acquirer on the machine waits.
type recordDraft struct {
	meta Meta
	ttl  time.Duration
}

// draftRecord builds the part of a lease record that does not need the epoch or the instant of the grant (see recordDraft).
func (m *Manager) draftRecord(class Class, opts Options) *recordDraft {
	ttl := opts.TTL
	if ttl <= 0 {
		ttl = DefaultTTL
	}
	start, _ := m.procStart(m.pid)
	// A need the grant admits (HostRAMGiB) is not also one to await: the admitted figure wins.
	awaiting, awaitingCommit := 0.0, 0.0
	if !opts.hostLoad().Declares() {
		awaiting, awaitingCommit = max(opts.HostRAMWaitGiB, 0), max(opts.HostRAMWaitCommitGiB, 0)
	}
	meta := Meta{
		Class:      class,
		Holder:     Holder{PID: m.pid, StartTimeMs: start},
		JobID:      opts.JobID,
		Origin:     opts.Origin,
		Reason:     opts.Reason,
		Exclusive:  opts.Exclusive && class == ClassText,
		Draining:   opts.Draining,
		Clearing:   cleanClearingNames(opts.Clearing),
		Command:    clipCommand(opts.Command),
		HostRAMGiB: max(opts.HostRAMGiB, 0),

		HostRAMCommitGiB:     storedCommit(opts.HostRAMCommitGiB),
		HostRAMWaitGiB:       awaiting,
		HostRAMWaitCommitGiB: storedCommit(awaitingCommit),
		Group:                strings.TrimSpace(opts.Group),
		WrapperVersion:       strings.TrimSpace(opts.WrapperVersion),
		Yields:               strings.TrimSpace(opts.Yields),
	}
	m.stampOwnership(&meta, opts)
	m.stampTerm(&meta, opts, ttl)
	if !m.legacyWriter {
		meta.Format = RecordFormat
	}
	return &recordDraft{meta: meta, ttl: ttl}
}

// cleanClearingNames normalizes a list of model names stamped in Meta.Clearing
// (trimmed, non-empty, case-insensitively deduplicated while keeping order).
func cleanClearingNames(names []string) []string {
	if len(names) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(names))
	out := make([]string, 0, len(names))
	for _, raw := range names {
		s := strings.TrimSpace(raw)
		if s == "" {
			continue
		}
		k := strings.ToLower(s)
		if _, dup := seen[k]; dup {
			continue
		}
		seen[k] = struct{}{}
		out = append(out, s)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// finishRecord puts the epoch and the instant of the grant on a draft and encodes it. RenewedAtMs is written here and nowhere else:
// it is the acquisition stamp, and the heartbeat is its own file (heartbeatAt).
func (m *Manager) finishRecord(d *recordDraft, epoch uint64) ([]byte, error) {
	now := m.now()
	meta := d.meta
	meta.Epoch = epoch
	meta.AcquiredAtMs = now.UnixMilli()
	meta.ExpiresAtMs = now.Add(d.ttl).UnixMilli()
	meta.RenewedAtMs = now.UnixMilli()
	b, err := json.Marshal(&meta)
	if err != nil {
		return nil, fmt.Errorf("gpulease: encoding lease record: %w", err)
	}
	return b, nil
}

// record builds the complete lease record, so the claim can be created and filled in
// by a single write. Nothing observes a partially written token.
func (m *Manager) record(epoch uint64, class Class, opts Options) ([]byte, error) {
	return m.finishRecord(m.draftRecord(class, opts), epoch)
}

// bumpEpoch issues the next fencing token. The counter lives OUTSIDE the lease dir so
// it survives reclaim and can never go backwards when a lease is removed.
//
// THE INCREMENT IS SERIALIZED, not merely written atomically. tmp+rename makes each
// WRITE indivisible and does nothing about two acquirers that both READ n and both
// write n+1 — measured: two concurrent acquirers were issued the SAME token. A
// duplicate token is not a cosmetic defect, because the token is threaded to child
// processes as GPU_LEASE_EPOCH: a straggling child of lease A passes Check() against a
// LATER lease B that reused the number, may unload models on top of B, and its release
// deletes B's live claim. Issuance must therefore be a critical section.
func (m *Manager) bumpEpoch() (uint64, error) {
	var next uint64
	err := m.withEpochLock(func() error {
		var berr error
		next, berr = m.bumpEpochLocked()
		return berr
	})
	if err != nil {
		return 0, err
	}
	return next, nil
}

var errEpochOSLockHeld = errors.New("gpulease: epoch OS lock held")

type errEpochLockBusy struct {
	msg string
}

func (e *errEpochLockBusy) Error() string { return e.msg }

const epochLockOSMarker = "oslock"

func isCrashedOSLockSentinel(lock string) bool {
	if !epochLockHasKernelLock {
		return false
	}
	b, err := os.ReadFile(lock)
	return err == nil && strings.TrimSpace(string(b)) == epochLockOSMarker
}

// withEpochLock runs fn while holding a kernel-enforced advisory lock on
// epoch.lock.os alongside the legacy epoch.lock sentinel file.
//
// Taking the OS advisory lock first eliminates the O_EXCL + stale-break TOCTOU
// race (two processes cannot break and overwrite each other's lock file) and
// releases immediately if a holder crashes, while preserving the epoch.lock
// sentinel for interoperability with older binaries and lock-observation tests.
// On platforms with a real kernel advisory lock, epoch.lock carries the
// "oslock" marker so that once we exclusively hold epoch.lock.os, any leftover
// "oslock" sentinel from a SIGKILLed holder is reclaimed immediately instead of
// stalling callers for epochLockStale (30s); empty legacy/test sentinels are
// still respected until cleared or aged past epochLockStale.
func (m *Manager) withEpochLock(fn func() error) error {
	lock := m.epochLockPath()
	osLock := lock + ".os"
	busyErr := func() error {
		return &errEpochLockBusy{
			msg: fmt.Sprintf("gpulease: the epoch lock at %s did not clear in %s; "+
				"remove it if no acquisition is in flight, and check the directory is writable",
				lock, epochLockAttempts*epochLockPause),
		}
	}
	for attempt := 0; ; attempt++ {
		of, oerr := os.OpenFile(osLock, os.O_CREATE|os.O_RDWR, 0o666)
		if oerr != nil {
			if !errors.Is(oerr, os.ErrPermission) {
				return fmt.Errorf("gpulease: could not take the epoch lock at %s: %w", lock, oerr)
			}
			if attempt >= epochLockAttempts {
				return busyErr()
			}
			time.Sleep(epochLockPause)
			continue
		}
		if lerr := tryLockEpochHandle(of); lerr != nil {
			_ = of.Close()
			if errors.Is(lerr, errEpochOSLockHeld) {
				if attempt >= epochLockAttempts {
					return busyErr()
				}
				time.Sleep(epochLockPause)
				continue
			}
			return fmt.Errorf("gpulease: could not take the epoch lock at %s: %w", lock, lerr)
		}

		// We exclusively hold the kernel advisory lock. Now create the epoch.lock
		// sentinel; if an oslock-marked sentinel was left behind by a crashed
		// holder, reclaim it immediately (no other oslock holder can exist while
		// we hold osLock). If a legacy process or test holds an unmarked
		// epoch.lock without epoch.lock.os, respect it until it clears or ages
		// past epochLockStale.
		f, err := os.OpenFile(lock, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o666)
		if err != nil && (os.IsExist(err) || errors.Is(err, os.ErrPermission)) {
			reclaim := isCrashedOSLockSentinel(lock)
			if !reclaim {
				if fi, serr := os.Stat(lock); serr == nil && time.Since(fi.ModTime()) > epochLockStale {
					reclaim = true
				}
			}
			if reclaim {
				// Safe from stale-break TOCTOU because we hold the kernel lock on osLock.
				_ = removeFileRetried(lock)
				f, err = os.OpenFile(lock, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o666)
			}
		}
		if err == nil {
			if epochLockHasKernelLock {
				_, _ = f.WriteString(epochLockOSMarker + "\n")
			}
			_ = f.Close()
			defer func() {
				_ = removeFileRetried(lock)
				unlockEpochHandle(of)
				_ = of.Close()
			}()
			defer beginEpochHold(m.leaseDir())() // the gate takes no more than lockGateCap of this hold (gate.go)
			return fn()
		}

		unlockEpochHandle(of)
		_ = of.Close()
		if !os.IsExist(err) && !errors.Is(err, os.ErrPermission) {
			return fmt.Errorf("gpulease: could not take the epoch lock at %s: %w", lock, err)
		}
		if attempt >= epochLockAttempts {
			return busyErr()
		}
		time.Sleep(epochLockPause)
	}
}

const (
	// removeAttempts x removePause bound the retry on removing the claim. A reader holds
	// its handle for microseconds, so this is generous by orders of magnitude.
	removeAttempts = 20
	removePause    = 5 * time.Millisecond
)

// createClaim exclusively creates the claim file, retrying while a delete of the SAME
// file is still pending.
//
// This is the acquire-side twin of removeClaim, and it is on the hottest path there is.
// On Windows, removing a file whose handle is still open marks it delete-PENDING, and a
// create issued in that window fails with ACCESS_DENIED rather than "already exists" —
// which the caller reasonably read as a hard fault. The window is precisely the moment a
// holder releases, i.e. exactly when every waiter is polling to take the card, so the
// acquirer most likely to hit it is the one that should have won. Measured: 1 of every
// 48 acquire/release cycles under six concurrent workers failed with
// "could not claim the lease: Access is denied".
//
// Returns the open file on success; os.ErrExist (via the raw syscall error) when someone
// else holds the claim; any other error is genuine.
func createClaim(path string) (*os.File, error) {
	for attempt := 0; ; attempt++ {
		f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o666)
		if err == nil || os.IsExist(err) {
			return f, err
		}
		if !errors.Is(err, os.ErrPermission) || attempt >= removeAttempts {
			return nil, err
		}
		time.Sleep(removePause)
	}
}

// removeClaim deletes a file, retrying a sharing violation.
//
// WHY THIS IS NOT PARANOIA: on Windows a plain read (os.ReadFile) opens WITHOUT
// FILE_SHARE_DELETE, so any concurrent reader makes os.Remove fail outright. Every
// waiter polls the claim while it waits, so a release landing during someone else's
// poll would fail — and a release that fails LEAKS the lease until both halves of the
// reclaim rule fire, blocking the card behind nobody. Measured under six concurrent
// acquire/release cycles. The overlap is microseconds wide, so retrying clears it.
func removeClaim(path string) error {
	if removeClaimFault != nil {
		if err := removeClaimFault(path); err != nil {
			return err
		}
	}
	return removeFileRetried(path)
}

// removeFileRetried deletes a file, retrying transient Windows sharing violations
// without invoking the lease-claim removal test fault hook.
func removeFileRetried(path string) error {
	for attempt := 0; ; attempt++ {
		err := os.Remove(path)
		if err == nil || os.IsNotExist(err) {
			return nil
		}
		if attempt >= removeAttempts {
			return err
		}
		time.Sleep(removePause)
	}
}

// readEpoch returns the current fencing counter. Callers must hold the epoch lock.
// Uses readSharedFile so Windows post-rename ENOENT flickers and delete-pending
// refusals settle or fail closed instead of resetting the counter to 0.
func (m *Manager) readEpoch() (uint64, error) {
	b, err := readSharedFile(m.epochPath())
	switch {
	case err == nil:
		v, perr := strconv.ParseUint(strings.TrimSpace(string(b)), 10, 64)
		if perr != nil {
			// FAIL CLOSED. Silently treating an unreadable counter as 0 restarts the
			// fence at 1, and a straggler still holding epoch 1 then matches the new
			// lease, passes Check(), and its release deletes the live holder's claim.
			return 0, fmt.Errorf("gpulease: fencing counter at %s is unreadable (%q); "+
				"refusing to restart the fence from zero", m.epochPath(), strings.TrimSpace(string(b)))
		}
		return v, nil
	case os.IsNotExist(err):
		return 0, nil // first ever acquisition on this box
	default:
		return 0, fmt.Errorf("gpulease: reading fencing counter: %w", err)
	}
}

// maxLiveEpochLocked returns the highest fencing epoch present across any
// existing whole-node record, card-scoped record, or heartbeat file so the
// monotonic counter can never regress onto an epoch still on disk.
func (m *Manager) maxLiveEpochLocked() uint64 {
	var hi uint64
	if meta, err := m.readMeta(); err == nil && meta != nil && meta.Epoch > hi {
		hi = meta.Epoch
	}
	if entries, err := os.ReadDir(m.v2Dir()); err == nil {
		for _, e := range entries {
			name := e.Name()
			if isStagedName(name) || !strings.HasSuffix(name, ".json") {
				continue
			}
			if ep, perr := strconv.ParseUint(strings.TrimSuffix(name, ".json"), 10, 64); perr == nil && ep > hi {
				hi = ep
			}
		}
	}
	if entries, err := os.ReadDir(m.leaseDir()); err == nil {
		for _, e := range entries {
			name := e.Name()
			if isStagedName(name) || !strings.HasPrefix(name, "hb.") {
				continue
			}
			if ep, perr := strconv.ParseUint(strings.TrimPrefix(name, "hb."), 10, 64); perr == nil && ep > hi {
				hi = ep
			}
		}
	}
	return hi
}

// writeEpoch publishes a counter value atomically. Callers must hold the epoch lock.
func (m *Manager) writeEpoch(v uint64) error {
	tmp := stagingPath(m.epochPath())
	if err := os.WriteFile(tmp, []byte(strconv.FormatUint(v, 10)), 0o666); err != nil {
		return fmt.Errorf("gpulease: writing epoch: %w", err)
	}
	if err := renameReplacing(tmp, m.epochPath()); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("gpulease: publishing epoch: %w", err)
	}
	return nil
}

// Check is the FENCE. Call it immediately before every irreversible action:
// unloading models, submitting a graph to ComfyUI, promoting an output file.
// A non-nil error means we no longer hold the card and must abort — not retry.
//
// For a card-scoped lease the fence is per epoch: its own record is there and each of
// its cards still names its epoch. It never compares against another lease's epoch.
func (l *Lease) Check() error {
	if l.done.Load() {
		return errors.New("gpulease: lease already released")
	}
	if checkFaultHook != nil {
		if err := checkFaultHook(l.epoch); err != nil {
			return err
		}
	}
	if l.v2 {
		return l.checkV2()
	}
	meta, err := l.mgr.readMeta()
	if isIOFailure(err) {
		return &RecordUnreadableError{Epoch: l.epoch, Err: err} // a read that failed, not a verdict
	}
	if err != nil || meta == nil {
		return fmt.Errorf("gpulease: lease is gone (epoch %d); another holder has the GPU", l.epoch)
	}
	if meta.Epoch != l.epoch {
		return fmt.Errorf("gpulease: fenced out — our epoch %d, current epoch %d; another holder has the GPU",
			l.epoch, meta.Epoch)
	}
	return nil
}

// Renew refreshes the heartbeat. A long holder should call this periodically; the
// reclaim rule requires BOTH a stale heartbeat and an expired window, so missing a few
// renewals inside the declared window is harmless by design.
//
// THE HEARTBEAT LIVES IN ITS OWN PER-EPOCH FILE, not in the claim record. Renewing by
// read-modify-writing meta.json is a read-then-write race: if a reclaim and a fresh
// acquisition land between the read and the write, the OLD holder stamps its stale
// record over the LIVE one, and the new holder's next Check() then fails while the
// stale holder carries on — the same shape as the token race that let two parties hold
// the card. Keying the heartbeat by epoch makes a stale writer harmless: it updates
// hb.<its own epoch>, which nothing reads any more.
//
// This is only affordable because the heartbeat is now Go-only. Node no longer
// implements staleness, so the mechanism can change without a cross-language contract.
func (l *Lease) Renew() error {
	if err := l.Check(); err != nil {
		return err
	}
	// ATOMIC. A truncate-then-write left a window in which a reader met an
	// EMPTY heartbeat file, fell back to the acquisition stamp and read a live
	// holder as hours stale — seen on CI (Linux) by a sampler during a warm-back
	// (0.129.2). Under a waiter's one-second poll that flicker, combined with
	// an expired window, is a reclaim of a live lease. Write beside, rename
	// over — renameReplacing retries the Windows sharing/access-denied error a
	// concurrent reader's open handle produces (a poller's Inspect(), `gpu
	// status`, any other process reading the same heartbeat file); if even
	// that is exhausted, fall back to the in-place write rather than skipping
	// the heartbeat.
	path := l.mgr.heartbeatPath(l.epoch)
	b := []byte(strconv.FormatInt(l.mgr.now().UnixMilli(), 10))
	tmp := stagingPath(path) // the reader that asks whether this rename is in flight takes the name from the same place
	// The file time is the one this write gives the staged file, and the rename carries it to the live name (nothing here sets a time
	// by hand): a heartbeat renewed a moment ago is never older than the renewal. A heartbeat whose content cannot be read is aged by
	// that time (heartbeatAt).
	if err := os.WriteFile(tmp, b, 0o666); err != nil {
		return err
	}
	if err := renameReplacing(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return os.WriteFile(path, b, 0o666)
	}
	return nil
}

// Restamp rewrites the CURRENT lease record in place: the holder changing its
// own flags mid-hold (draining -> exclusive once the drain completes, 0.117.0).
// It runs under the epoch lock, refuses when the record's epoch is not the
// caller's (fenced out — the record is someone else's now), and replaces the
// file atomically, so a reader never sees a torn record and the claim never
// stops existing (a concurrent TryAcquire still meets an existing file). The
// epoch itself is never moved by this path.
func (m *Manager) Restamp(epoch uint64, fn func(*Meta)) error {
	if restampFaultHook != nil {
		if err := restampFaultHook(epoch); err != nil {
			return err
		}
	}
	if serr := statRecord(epochRecordPath(m.leaseDir(), epoch)); serr == nil || !errors.Is(serr, fs.ErrNotExist) {
		// A look that failed for any reason but the file being absent says nothing about which kind of lease this is; the card path reads
		// the record itself and answers "cannot be read" when it cannot, where the whole-node path would answer "gone".
		return m.restampV2(epoch, fn)
	}
	return m.withEpochLock(func() error { return m.restampWholeLocked(epoch, fn) })
}

// restampFaultHook is a test seam: when set, Restamp calls it first and fails with what it returns. nil in production.
var restampFaultHook func(epoch uint64) error

// restampLocked is Restamp for a caller that already holds the epoch lock: the check-and-stamp of AwaitHostRAM
// reads the leases, decides and writes the record in ONE critical section, so the stamp that turns a waiting
// need into a declared one cannot be separated from the comparison that admitted it.
func (m *Manager) restampLocked(epoch uint64, fn func(*Meta)) error {
	if serr := statRecord(epochRecordPath(m.leaseDir(), epoch)); serr == nil || !errors.Is(serr, fs.ErrNotExist) {
		// A look that failed for any reason but the file being absent says nothing about which kind of lease this is; the card path reads
		// the record itself and answers "cannot be read" when it cannot, where the whole-node path would answer "gone".
		return m.restampV2Locked(epoch, fn)
	}
	return m.restampWholeLocked(epoch, fn)
}

// restampWholeHook is a test seam, called by restampWholeLocked after it read the record and before it writes it back. nil in
// production.
var restampWholeHook func()

// restampWholeLocked is the whole-node half of Restamp; the caller holds the epoch lock.
func (m *Manager) restampWholeLocked(epoch uint64, fn func(*Meta)) error {
	meta, err := m.readMeta()
	if isIOFailure(err) {
		return fmt.Errorf("gpulease: restamp: %w", &RecordUnreadableError{Epoch: epoch, Err: err}) // not gone: it could not be read
	}
	if err != nil {
		return fmt.Errorf("gpulease: restamp: the lease is gone (epoch %d): %w", epoch, err)
	}
	if meta == nil {
		return fmt.Errorf("gpulease: restamp: the lease is gone (epoch %d)", epoch)
	}
	if meta.Epoch != epoch {
		return fmt.Errorf("gpulease: restamp: fenced out — our epoch %d, current epoch %d", epoch, meta.Epoch)
	}
	if h := restampWholeHook; h != nil {
		h() // a test seam: what happens between reading the record and writing it back
	}
	fn(meta)
	meta.Epoch = epoch
	b, merr := json.Marshal(meta)
	if merr != nil {
		return fmt.Errorf("gpulease: encoding lease record: %w", merr)
	}
	tmp := stagingPath(m.metaPath())
	if werr := os.WriteFile(tmp, b, 0o666); werr != nil {
		return fmt.Errorf("gpulease: restamp: %w", werr)
	}
	// renameReplacing retries the Windows sharing/access-denied error a
	// concurrent reader's open handle on meta.json produces — Inspect()
	// polling from this or another process (a drain's own heartbeat
	// loop, `gpu status`, offload_status) has no coordination with this
	// write. Without the retry this rename failed outright under that
	// race (TestReserveRenewsTheLeaseWhileDraining,
	// TestReserveRenewsTheLeaseWhileWarmingBack, ~1/24 full Windows
	// runs) — a PRODUCTION defect too: a failed restamp here means the
	// DRAINING stamp never clears, cordoning the seat for the rest of
	// the lease's window (register C-50/S-31).
	if rerr := renameReplacing(tmp, m.metaPath()); rerr != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("gpulease: restamp: %w", rerr)
	}
	return nil
}

// Restamp is Manager.Restamp for the lease's own holder.
func (l *Lease) Restamp(fn func(*Meta)) error {
	if l.done.Load() {
		return errors.New("gpulease: lease already released")
	}
	if l.v2 {
		return l.mgr.restampV2(l.epoch, fn)
	}
	return l.mgr.Restamp(l.epoch, fn)
}

// heartbeatPath is the per-epoch heartbeat file inside the lease directory.
func (m *Manager) heartbeatPath(epoch uint64) string {
	return filepath.Join(m.leaseDir(), "hb."+strconv.FormatUint(epoch, 10))
}

// lastHeartbeat returns the most recent heartbeat for this epoch, falling back to the
// value stamped into the record at acquisition when nothing has renewed yet or when the
// heartbeat is unknown (heartbeatAt: it reads the heartbeat the one way, so the two cannot drift).
func (m *Manager) lastHeartbeat(meta *Meta) int64 {
	if at, known := heartbeatAt(m.leaseDir(), meta); known {
		return at
	}
	return meta.RenewedAtMs
}

// ReleaseByEpoch drops the CURRENT lease from a process that does not hold it (the
// `gpu release` verb). Passing a non-zero epoch makes it a compare-and-delete: the
// lease is removed only if it is still the one the caller saw. Zero means "release
// whatever is there", which is the operator's explicit override.
//
// A detached holder notices its lease vanish on its next Check() and exits on its
// own, so releasing never has to kill a process by pid — which would be unsafe under
// pid recycling.
func (m *Manager) ReleaseByEpoch(epoch uint64) (bool, error) {
	if released, handled, err := m.releaseByEpochV2(epoch); handled {
		return released, err
	}
	// Under the epoch lock, like the restamp that rewrites this record: an unlocked release between a restamp's read of the
	// record and its rename put the record back, and the lease an operator had just ended was held again.
	var released bool
	lerr := m.withEpochLock(func() error {
		meta, err := m.readMeta()
		if err != nil && isIOFailure(err) {
			return fmt.Errorf("gpulease: releasing lease: the record cannot be read: %w", err) // it may well be there
		}
		if err != nil || meta == nil {
			return nil // nothing held (absent, or corrupt and treated as stale)
		}
		if epoch != 0 && meta.Epoch != epoch {
			return errLeaseMovedOn(epoch, meta.Epoch)
		}
		// Drop the CLAIM only. Removing the container would delete a directory another
		// acquirer may be working inside.
		m.clearUnloadMarkers()
		if err := removeClaim(m.metaPath()); err != nil {
			return fmt.Errorf("gpulease: releasing lease: %w", err)
		}
		released = true
		return nil
	})
	return released, lerr
}

// ReleaseTarget names the lease ReleaseByEpoch(epoch) would end, without ending it, or the
// refusal ReleaseByEpoch would return. It is the question a caller asks BEFORE doing anything
// destructive on a lease's behalf (`gpu release` stops the ComfyUI instances kept under the
// lease, and must not when the release is going to be refused): act on the epoch returned,
// never on a guess of your own at what "whatever is held" means.
//
// The rule is ReleaseByEpoch's, step for step: a named epoch is that lease (a card lease by its
// record, a whole-node lease when it is the current one, else the "moved on" refusal); epoch 0
// is the whole-node lease if one is recorded, else the only live card lease, and with several
// card leases live it is the refusal that asks for --epoch. 0 with a nil error means nothing is
// held (or the named epoch is not): there is nothing to end. It reads and never writes.
func (m *Manager) ReleaseTarget(epoch uint64) (uint64, error) {
	if epoch != 0 {
		if serr := statRecord(epochRecordPath(m.leaseDir(), epoch)); serr == nil || !errors.Is(serr, fs.ErrNotExist) {
			return epoch, nil // there, or there and not examinable: the release reports which
		}
		meta, err := m.readMeta()
		if isIOFailure(err) {
			return epoch, nil // may be this lease: the release reports it
		}
		if err != nil || meta == nil {
			return 0, nil
		}
		if meta.Epoch != epoch {
			return 0, errLeaseMovedOn(epoch, meta.Epoch)
		}
		return epoch, nil
	}
	meta, err := m.readMeta()
	if isIOFailure(err) {
		return 0, fmt.Errorf("gpulease: the whole-node lease record cannot be read: %w; run again", &RecordUnreadableError{Err: err})
	}
	if meta != nil {
		return meta.Epoch, nil
	}
	if bad := m.unreadableCardRecords(); len(bad) > 0 {
		return 0, errUnreadableCardRecord(bad[0])
	}
	switch live := m.liveCardLeaseEpochs(); len(live) {
	case 0:
		return 0, nil
	case 1:
		return live[0], nil
	default:
		return 0, errSeveralCardLeases(live)
	}
}

// errLeaseMovedOn is the refusal for releasing an epoch that is no longer the current lease.
func errLeaseMovedOn(asked, current uint64) error {
	return &ErrLeaseMovedOn{Asked: asked, Current: current}
}

// Release drops the lease — but ONLY if we still hold it. Releasing unconditionally
// would let a fenced-out straggler delete the CURRENT holder's lease, which is a
// worse failure than leaking one: it silently hands the card to a third party.
func (l *Lease) Release() error {
	if !l.done.CompareAndSwap(false, true) {
		return nil // released already, or another caller is releasing it now
	}
	if l.v2 {
		if err := l.mgr.releaseV2(l.epoch); err != nil {
			// The lease is still held. Leave it releasable: the caller was told, and a
			// second Release (or `gpu release`) is the retry.
			l.done.Store(false)
			return fmt.Errorf("gpulease: releasing lease: %w", err)
		}
		return nil
	}
	err := l.mgr.withEpochLock(func() error {
		meta, rerr := l.mgr.readMeta()
		if isIOFailure(rerr) {
			// The record may well be there and be ours: it could not be read. "Already gone" would be a claim about a lease nobody
			// looked at, and a holder that believed it would exit over a held lease. Leave it releasable: the caller was told.
			return &RecordUnreadableError{Epoch: l.epoch, Err: rerr}
		}
		if rerr != nil || meta == nil {
			return nil // already gone
		}
		if meta.Epoch != l.epoch {
			return nil // fenced out; the lease is someone else's now — leave it alone
		}
		l.mgr.clearUnloadMarkers()
		if cerr := removeClaim(l.mgr.metaPath()); cerr != nil {
			return cerr
		}
		return nil
	})
	if err != nil {
		l.done.Store(false)
		return fmt.Errorf("gpulease: releasing lease: %w", err)
	}
	return nil
}

// commandClip bounds Meta.Command: enough to recognise the job, never a transcript.
const commandClip = 240

func clipCommand(s string) string {
	s = strings.TrimSpace(s)
	if r := []rune(s); len(r) > commandClip {
		return string(r[:commandClip-1]) + "…"
	}
	return s
}
