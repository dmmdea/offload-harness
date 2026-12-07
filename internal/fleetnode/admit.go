package fleetnode

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"mime"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/dmmdea/offload-harness/internal/core"
	"github.com/dmmdea/offload-harness/internal/displaystate"
	"github.com/dmmdea/offload-harness/internal/gpuprobe"
	"github.com/dmmdea/offload-harness/internal/mediacap"
	"github.com/dmmdea/offload-harness/internal/placement"
	"github.com/dmmdea/offload-harness/internal/servedwindow"
)

// concurrencyCapped reports whether a job of this task type counts against
// fleet_max_concurrent_jobs.
//
// THE RULE: the cap exists to protect ONE thing — the shared llama-swap text
// endpoint, where the measured defect was N simultaneous inferences against a
// single serving slot. A task type is exempt when its execution cannot cause
// that, and every exemption below is a fact about how the pipeline runs it, not
// a preference:
//
//   - image-gen / video-gen / audio-gen / run-graph and every configured
//     pipeline route go through Pipeline.acquireMediaLease, which takes the
//     in-process media slots (one per card; a job that holds the whole node
//     holds them all) and then the machine-wide gpulease ClassMedia. They are
//     already serialized as hard as the cards they use, far harder than this cap
//     would serialize them.
//   - stt and stt-upload run against whisper-server, a different process with a
//     different endpoint. They never touch llama-swap, and they wait behind their own
//     cap (fleet_stt_max_concurrent, sttGate): capped here too, an upload parked at
//     that gate would hold a text execution slot while doing no work.
//
// Capping those would be both redundant and actively harmful. A media job
// blocked inside the media slots holds a fleet execution slot while doing NO
// work; with every card taken, four queued media dispatches would occupy all
// four slots while three of them sit parked — starving the agent lane, which is
// the lane the cap was written to protect. It would also destroy media's own
// designed back-pressure: a media job that cannot get a card waits gpu_wait_ms
// and then defers `gpu_busy` (a dispatched job is not a door that can resume a
// place in line, so it leaves none: core.Request.Resumable is false here and the
// delegator re-places the job instead), a bounded and well-tested signal a job
// held in `accepted` never reaches.
//
// DEFAULT IS CAPPED, deliberately. An unrecognized (future) task type is
// assumed to contend for the text endpoint, because of the two ways to be
// wrong that one fails loudly — queue latency, then a visible `queue deadline`
// — while the other silently reinstates the exact unbounded-inference defect
// this release exists to remove.
func (s *Server) concurrencyCapped(taskType string) bool {
	switch taskType {
	// animate joined this list 2026-09-07: it runs a ComfyUI render through
	// gpugen under acquireMediaLease exactly as image-gen/video-gen do, never
	// touching the shared text endpoint the cap protects. Capping it made it
	// hold a fleet execution slot while parked in the capacity-1 media slot —
	// verbatim the failure the rule above says the exemption exists to prevent.
	case "image-gen", "video-gen", "animate", "audio-gen", "run-graph", "stt", STTUploadTask:
		return false
	// forecast drives the node's own forecast seat (a 0.2-0.7 s call once loaded), never the shared
	// text endpoint the cap protects; queued behind a four-minute agent contract it would wait out the
	// contract for no reason. Its seat is a separate llama-swap entry with the lease fence on the call.
	case ForecastTask:
		return false
	// accel (0.115.0) drives a loopback accelerator sidecar — Coral or RKNPU;
	// the Hailo-8L is local-only and never served here (register E-08) — and never
	// the llama-swap text endpoint; a 3 ms TPU call parked behind a five-minute
	// digest contract would be the cap protecting nothing.
	case "accel":
		return false
	// compose-video (ADR 0059) never touches the text endpoint either: HyperFrames
	// renders on the CPU (software GL + CPU encode) and the pipeline serializes it
	// in-process on its own compose slot (capacity one), whose bounded wait defers
	// `compose_busy`. Capped, a composition would hold a fleet execution slot for up
	// to compose_timeout_sec (30 min) doing work the cap does not protect — starving
	// the agent lane, the exact failure the exemption rule above exists to prevent.
	// compose-project (ADR 0071) is the same render on the same compose slot; a queued
	// one would also hold its request body and extracted tree while it waited.
	case ComposeTask, ComposeProjectTask:
		return false
	// media-job (ADR 0077) is one of the five media tasks above behind the token-gated input door:
	// the inner task takes its card's media slot and the lease exactly as it does through
	// /fleet/dispatch, so capping it would park a fleet execution slot behind that slot.
	case MediaJobTask:
		return false
	}
	// Config-driven pipeline routes run through runPipelineJob, which takes the
	// same media slots (the whole node). Their names are operator-chosen, so they cannot be listed
	// above and must be recognized from config.
	if _, ok := s.opts.Cfg.Pipelines[taskType]; ok {
		return false
	}
	return true
}

// dispatchEnvelope is the strict dispatch wire shape. DisallowUnknownFields
// applies to THIS struct only — payload passes through raw for the per-task
// translators. model_family/quant and the sizing fields are contract-reserved
// scheduler inputs: accepted and ignored here (footprint keys come from the
// machine's own bindings, and admission math is the dispatcher's job).
type dispatchEnvelope struct {
	JobID       string          `json:"job_id"`
	TaskType    string          `json:"task_type"`
	ModelFamily string          `json:"model_family"`
	Quant       string          `json:"quant"`
	Priority    json.RawMessage `json:"priority"`
	Width       json.RawMessage `json:"width"`
	Height      json.RawMessage `json:"height"`
	NumFrames   json.RawMessage `json:"num_frames"`
	ParamsB     json.RawMessage `json:"params_b"`
	ContextLen  json.RawMessage `json:"context_len"`
	NumLayers   json.RawMessage `json:"num_layers"`
	HiddenDim   json.RawMessage `json:"hidden_dim"`
	BatchSize   json.RawMessage `json:"batch_size"`
	Payload     json.RawMessage `json:"payload"`
}

// dispatchRefusalLabel is what the journal calls a refused /fleet/dispatch request. The task type rides in the
// body, which is not read until the bearer has been checked, so the refusal can name the door and not the lane.
const dispatchRefusalLabel = "dispatch"

// handleDispatch is the ack path. The bearer comes first, before a byte of the body is read, so a caller without it
// is answered 401 (403 on a node with no token beyond loopback) and nothing else: no buffering, no decode, no
// validation answer. Then it validates everything a caller can get wrong
// (the 400s), resolves a KNOWN job_id first (re-ack/409 — see below; this
// runs regardless of drain state, since a job this node already owns is
// never new work), refuses UNKNOWN work during drain (503), then Accept —
// which either starts the run (202 exact echo) or reveals a duplicate (202
// re-ack for anything not failed, 409 for a previously failed job; never a
// second render).
func (s *Server) handleDispatch(w http.ResponseWriter, r *http.Request) {
	if !s.authorizeGated(w, r, dispatchRefusalLabel) {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxDispatchBody)

	// Soft Content-Type check: a set-but-wrong type is a caller mistake; an
	// absent header is tolerated (curl-friendly, and the body decode is the
	// real gate).
	if ct := r.Header.Get("Content-Type"); ct != "" {
		if mt, _, err := mime.ParseMediaType(ct); err != nil || mt != "application/json" {
			writeError(w, http.StatusBadRequest, fmt.Sprintf("content-type must be application/json (got %q)", ct))
			return
		}
	}

	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	var env dispatchEnvelope
	if err := dec.Decode(&env); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeError(w, http.StatusBadRequest, "request body too large (limit 1 MiB)")
			return
		}
		writeError(w, http.StatusBadRequest, "malformed dispatch body: "+err.Error())
		return
	}
	s.admit(w, r, env)
}

// handleVision is the vision lane's ack path (0.116.0): the ONLY thing it
// does differently from handleDispatch is the body — capped from this node's
// vision_max_image_bytes (VisionBodyCap) instead of dispatch's 1 MiB, and
// decoded as a VisionPayload whose job_id rides inside it. The bearer is checked
// before the body is read, so a caller without it costs the node no buffering at
// all, whatever the cap. The decoded body then becomes a "vision" envelope and joins
// admit: the known-id re-ack, drain, lease, band and queue gates, then BuildRequest
// (buildVision) and the job store — nothing about admission is re-implemented.
func (s *Server) handleVision(w http.ResponseWriter, r *http.Request) {
	if !s.authorizeGated(w, r, VisionTask) {
		return
	}
	cap := VisionBodyCap(s.opts.Cfg)
	r.Body = http.MaxBytesReader(w, r.Body, cap)
	if ct := r.Header.Get("Content-Type"); ct != "" {
		if mt, _, err := mime.ParseMediaType(ct); err != nil || mt != "application/json" {
			writeError(w, http.StatusBadRequest, fmt.Sprintf("content-type must be application/json (got %q)", ct))
			return
		}
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeError(w, http.StatusBadRequest, fmt.Sprintf("request body too large (limit %d bytes: vision_max_image_bytes as base64 plus slack)", cap))
			return
		}
		writeError(w, http.StatusBadRequest, "reading vision body: "+err.Error())
		return
	}
	// Strict decode here mirrors dispatch's DisallowUnknownFields envelope
	// decode: a caller mistake is a 400 with the field named, never a job.
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	var p VisionPayload
	if err := dec.Decode(&p); err != nil {
		writeError(w, http.StatusBadRequest, "malformed vision body: "+err.Error())
		return
	}
	s.admit(w, r, dispatchEnvelope{JobID: p.JobID, TaskType: VisionTask, Payload: body})
}

// handleText is the text lane's ack path (0.154.0): handleVision with the text lane's
// small body (TextBodyCap) and a TextPayload whose job_id rides inside it. The bearer is
// checked before the body is read. The decoded body becomes a "text" envelope and joins
// admit, so the known-id re-ack, drain, lease, band and queue gates and the job store
// apply exactly as for every job.
func (s *Server) handleText(w http.ResponseWriter, r *http.Request) {
	if !s.authorizeGated(w, r, TextTask) {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, TextBodyCap)
	if ct := r.Header.Get("Content-Type"); ct != "" {
		if mt, _, err := mime.ParseMediaType(ct); err != nil || mt != "application/json" {
			writeError(w, http.StatusBadRequest, fmt.Sprintf("content-type must be application/json (got %q)", ct))
			return
		}
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeError(w, http.StatusBadRequest, "request body too large (limit 1 MiB)")
			return
		}
		writeError(w, http.StatusBadRequest, "reading text body: "+err.Error())
		return
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	var p TextPayload
	if err := dec.Decode(&p); err != nil {
		writeError(w, http.StatusBadRequest, "malformed text body: "+err.Error())
		return
	}
	s.admit(w, r, dispatchEnvelope{JobID: p.JobID, TaskType: TextTask, Payload: body})
}

// authorizeGated is the lanes' auth, in one place so every door that takes a body (dispatch, vision, text, the stt
// upload door) checks the bearer BEFORE it reads any of it, and runs the SAME rule admit applies to every job:
// fleet_auth_token required (401 without it), and with none configured a loopback listener stays open while
// any other is refused with 403. It writes the 401/403 itself, logs the refusal, and reports whether the
// request may go on. Every task type is gated (tokenGated): a task type the node does not serve is refused for
// the credential before it is refused for being unserved, so a caller without the credential learns nothing about the
// node's lanes. The label is a fixed word for the door (the dispatch door passes dispatchRefusalLabel, since its
// task type is in the body), never text the caller supplies.
func (s *Server) authorizeGated(w http.ResponseWriter, r *http.Request, taskType string) bool {
	// The caller-scope backstop (fleet_admit_scopes, scope.go) runs after the credential and before any body is
	// read, on every door that passes through here.
	if !tokenGated(s.opts.Cfg, taskType) {
		return s.admitsScope(w, r, taskType)
	}
	return s.authorizeLane(w, r, taskType, fleetTokenRequired) && s.admitsScope(w, r, taskType)
}

// refusalLog writes the journal line for a refused request. A caller with no credential must not be able to grow the
// journal, so what throttles it is never a field the caller chooses (the task type is the caller's own text):
//   - one line per (caller address, reason) every refusalLogEvery, the first request's door or task type in it;
//   - at most refusalLogBudget lines per refusalLogWindow across all callers;
//   - what a window kept out of the journal is counted, and the first refusal after the window ends writes one line
//     saying how many (there is no timer: a node nobody probes writes nothing).
//
// The line carries the caller's address and the door or task type as quoted text, never the credential presented and
// never the payload.
type refusalLog struct {
	mu      sync.Mutex
	last    map[string]time.Time // (caller, reason) -> when its line was last written
	winFrom time.Time            // when the current window began
	written int                  // lines written in the window
	skipped int                  // refusals the window kept out of the journal
	now     func() time.Time     // the clock; nil = time.Now (a test sets it)
}

const (
	refusalLogEvery  = 10 * time.Second
	refusalLogKeys   = 256
	refusalLogWindow = time.Minute
	refusalLogBudget = 20
)

func (l *refusalLog) note(r *http.Request, taskType, why string) {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	key := host + "|" + why
	now := time.Now()
	if l.now != nil {
		now = l.now()
	}
	var summary string
	l.mu.Lock()
	if l.winFrom.IsZero() || now.Sub(l.winFrom) >= refusalLogWindow {
		if l.skipped > 0 {
			summary = fmt.Sprintf("fleetnode: %d more refusal(s) were not logged one by one in the last %s (at most %d lines per window)", l.skipped, refusalLogWindow, refusalLogBudget)
		}
		l.winFrom, l.written, l.skipped = now, 0, 0
	}
	if l.last == nil || len(l.last) >= refusalLogKeys {
		l.last = map[string]time.Time{}
	}
	prev, seen := l.last[key]
	quiet := (seen && now.Sub(prev) < refusalLogEvery) || l.written >= refusalLogBudget
	if quiet {
		l.skipped++
	} else {
		l.last[key] = now
		l.written++
	}
	l.mu.Unlock()
	if summary != "" {
		log.Print(summary)
	}
	if !quiet {
		log.Printf("fleetnode: refused a %q request from %q: %s", clipLog(taskType), clipLog(host), why)
	}
}

// clipLog bounds a caller-supplied string before it is written to the journal (the quoting is the caller's %q).
func clipLog(s string) string {
	if r := []rune(s); len(r) > 64 {
		return string(r[:64]) + "..."
	}
	return s
}

// admit is the shared ack path behind /fleet/dispatch, /fleet/vision and /fleet/text: the
// token-gated lanes' auth, the known-job re-ack/409, the drain/lease/band/
// queue refusals, BuildRequest, and the job store's Admit. The two handlers
// differ ONLY in how they read and cap their body; everything a node decides
// about a job happens here, once.
func (s *Server) admit(w http.ResponseWriter, r *http.Request, env dispatchEnvelope) {
	// EVERY LANE'S AUTH (see tokenGated: the agent lane was the first lane gated,
	// and every task type is now, media dispatch included; the rule is pinned in
	// bearer_every_lane_test.go).
	// Ordering: the doors that reach admit have already checked the bearer
	// BEFORE they read their body (handleDispatch, handleVision, handleText and
	// handleSTTUpload through authorizeGated; handleComposeProject and
	// handleMediaJob through their own bearer check), and tokenGated no longer
	// depends on the task type, so nothing here needs the decoded envelope to
	// decide. This second check is a backstop, kept on purpose: it costs one
	// constant-time compare, it makes admit safe for a caller added later that
	// forgets the first check (a bearerless request still cannot create a job,
	// get a re-ack/409 that discloses a job's existence or state, or learn which
	// validation it would fail), and it can never double-log, because a request
	// the first check refused does not get here.
	if !s.authorizeGated(w, r, env.TaskType) {
		return
	}

	if env.JobID == "" {
		writeError(w, http.StatusBadRequest, "job_id required")
		return
	}

	// Idempotent re-ack BEFORE BuildRequest AND before the Draining() check
	// (Fix: SP3 follow-up review — this ordering predates the pipeline-job
	// work, which added this lookup but left it AFTER Draining(), so a
	// drain-in-progress flat-503'd a re-dispatch of a job_id this node
	// ALREADY OWNED, even one it had already finished. The dispatcher's
	// documented contract treats ANY non-202 dispatch response as an outright
	// REFUSAL: the MEDIA dispatcher (a different repository) may then
	// re-dispatch the SAME job_id to another node — so that flat 503 could buy
	// a duplicate render fleet-wide for work this node had already done. (This
	// repo's delegator refuses differently since 0.101.0: it re-places the
	// subtask on another node under a FRESH id, and never for a job already
	// acked. Same hazard class, different id — the ordering below is what
	// protects both.) A known job_id is NOT new work, so it is never subject to
	// the drain refusal below, whatever state it's in:
	//   - JobError (previously failed here)            → 409, drain or not.
	//   - accepted/running/done (this node owns it)     → 202 re-ack, drain or not.
	// Only a job_id this node has NEVER SEEN reaches the Draining() gate.
	//
	// This lookup ALSO must run before BuildRequest for the pipeline-job
	// family specifically: a lost-ack re-dispatch of a job_id this node
	// already knows about must re-ack without redoing ANY build work (ref
	// fetches, materialized temp files) — for every family that's pure
	// waste, and for a pipeline-job it is actively WRONG: BuildRequest's
	// exclusive job-dir create (buildPipelineJob, the job_spec.id collision
	// guard) cannot tell "the same job_id re-dispatched while still running"
	// from "a genuinely different job_id whose job_spec.id collides", and
	// would 400 the former — again an outright REFUSAL per the dispatcher's
	// contract, again inviting a duplicate render elsewhere. Checking the
	// SAME job_id here, before BuildRequest ever runs, makes that distinction
	// correctly: a known job_id short-circuits straight to the same
	// re-ack/409 logic Accept's own duplicate path already uses; only a
	// job_id this node has never seen reaches BuildRequest, so a real
	// job_spec.id collision (a DIFFERENT job_id) still hits the Mkdir guard
	// and 400s as intended.
	if view, ok := s.jobs.Get(env.JobID); ok {
		s.answerKnownJob(w, r, view)
		return
	}

	if s.jobs.Draining() {
		writeError(w, http.StatusServiceUnavailable, "node draining")
		return
	}

	// Queue-depth back-pressure, NEW work only — known jobs re-acked above are
	// never refused by it, and result polls don't come through here at all.
	// Checked before BuildRequest so a refused dispatch materializes nothing.
	// Two concurrent dispatches can both pass and overshoot the cap by a few —
	// this is back-pressure against unbounded queue latency, not an exact
	// invariant, and exactness is not worth coupling admission to the jobs
	// mutex.
	//
	// This is the BACKLOG limit, and since 0.100.0 it is ONLY that. Admitted
	// jobs no longer all execute on arrival: fleet_max_concurrent_jobs bounds
	// execution inside the store, so a node whose workers are all busy still
	// ADMITS — busy is not full — and refuses only once accepted+running
	// reaches this cap. The refusal boundary itself is byte-identical to
	// 0.99.0's: the comparison is the same expression over the same
	// QueueDepth() (accepted+running) against the same config key.
	//
	// This 503 is NO LONGER TERMINAL for the delegator in this repo. Until
	// delegator 0.101.0 internal/delegate surfaced any non-202 as an error and
	// the subtask's work was simply not done; it now classifies the refusal by
	// STATUS and re-places a 503 on another eligible node and then on the local
	// seat, bounded (internal/delegate/run.go — replaceableRefusal,
	// placeAndRun). What it still will NOT re-place is a 4xx other than
	// 404/408/409/429, so the `400` BuildRequest can return below still ends
	// that subtask.
	//
	// Widening the backlog rather than the concurrency is STILL the safer half
	// of the split, and now for a sharper reason than "a refused job is lost":
	// a job that WAITS gets done on the node whose seat is already warm, while
	// a refused one pays a fresh placement out of the CONTRACT'S OWN
	// timeout_sec and can still end up nowhere once the re-placement bound is
	// spent.
	// A held TEXT lease reserves this node's card (0.113.16): refuse NEW work
	// with the same re-placeable 503 the queue cap uses, naming the holder and
	// the expiry, so a delegator (any version — 503 has been re-placeable since
	// 0.101.0) puts the subtask on another node instead of loading a reserved
	// card. Known jobs re-acked above and result polls are never refused.
	//
	// Per card (plan P7): an agent contract is refused only when every seat it could run on
	// sits on a card a text reservation holds (textLeaseAgainst), the same reading the
	// delegator makes of this node's rows, so a reservation on card 2 does not turn away work
	// whose seat is on card 0 and the two sides cannot disagree about where work may land.
	if info, held := s.textLeaseAgainst(env.TaskType, env.Payload); held {
		writeError(w, http.StatusServiceUnavailable,
			fmt.Sprintf("node leased (gpu lease class=%s pid=%d reason=%q until %s): the card is reserved for a measurement; place elsewhere",
				info.Class, info.PID, info.Reason, info.ExpiresAt.UTC().Format(time.RFC3339)))
		return
	}
	// Scheduling keys (0.113.18): the band rides the envelope's `priority`
	// field — contract-reserved since v2, accepted-and-ignored until now, so a
	// pre-0.113.18 node still takes the same bytes — and the tenant rides a
	// header, because the envelope decode rejects unknown FIELDS and a new one
	// would 400 on every older node in a staggered rollout. A caller that sends
	// neither is band 0 in one anonymous tenant: pure arrival order, as before.
	band, tenant := bandOf(env.Priority), tenantOf(r)
	// Shed rule: a sheddable dispatch is admitted only into an IDLE execution
	// slot. Measurement and gate traffic takes capacity nobody is queued for
	// and never queues in front of, or behind, production work; the delegator
	// re-places the 503 on another node (any version — 503 has been
	// re-placeable since 0.101.0) and, with no idle node anywhere, sheds the
	// contract instead of waiting. Checked BEFORE the queue cap on purpose: a
	// node that is merely busy is not full, and "busy" is the state a
	// sheddable job must not add to.
	if band < BandNormal && !s.jobs.IdleSlot() {
		queued, running := s.jobs.Counts()
		writeError(w, http.StatusServiceUnavailable,
			fmt.Sprintf("shed (priority %d): no idle execution slot (%d running, %d queued, limit %d); sheddable work takes idle capacity only",
				band, running, queued, s.jobs.MaxConcurrent()))
		return
	}
	if limit := s.opts.Cfg.FleetQueueLimit(); limit > 0 {
		if d := s.jobs.QueueDepth(); d >= limit {
			// Wording matters here more than anywhere else in this file:
			// this string is what an operator actually reads, and it also
			// travels VERBATIM inside the delegator's `placement refused: ...`
			// message when no node takes the subtask.
			//
			// It deliberately says NOTHING about what the caller should do
			// instead, and that silence is the durable fix rather than a third
			// rewrite. It once said "re-dispatch elsewhere" — true of the media
			// dispatcher, false of this repo's delegator at the time, and
			// promising a recovery that did not happen sent people looking for
			// a rebalancer that was never there. Asserting the opposite went
			// stale the moment delegator 0.101.0 began re-placing. This node
			// cannot know which caller it is answering — media dispatcher,
			// delegator, or a human with curl — so it states ITS OWN state and
			// the one lever the operator holds, and leaves the routing to
			// whoever made the request. Both halves stay true whatever any
			// caller does next.
			//
			// Retry-After (register S-04) is ADDITIVE on top of that byte-
			// identical prefix: the node's own recent_agent_wall_sec sizes a
			// wait the delegator can actually honour, so a "queue full" 503 is
			// something to outwait, not a dead end — never sized from
			// seat_rate.min_turn_sec, a different quantity entirely (see
			// retryAfterFor). Sized from the CAPPED backlog only (review
			// round 1 BLOCKER) — `d` above is every job (the correct backlog
			// total this refusal is ABOUT), but max_concurrent_jobs bounds
			// only the capped set, so dividing the all-jobs depth by it would
			// inflate the wait for a node whose agent slots are genuinely
			// idle behind a pile of unrelated uncapped media/stt/pipeline
			// work.
			cappedQueued, cappedRunning := s.jobs.CountsCapped()
			retryAfter, suffix := retryAfterFor(cappedQueued+cappedRunning, s.jobs.MaxConcurrent(), medianSeconds(s.jobs.FinishedAgentWalls(recentAgentWallSamples)))
			w.Header().Set("Retry-After", strconv.Itoa(retryAfter))
			writeError(w, http.StatusServiceUnavailable,
				fmt.Sprintf("queue full (%d jobs accepted+running, limit %d): retry later, or raise fleet_max_queue_depth (%s)", d, limit, suffix))
			return
		}
	}

	// The RESOLVED listener goes down the admission path — the same value
	// health and s.agentLane are computed from, so what health advertises and
	// what this admits can never key on different notions of "loopback".
	req, cleanup, err := buildRequestIn(r.Context(), s.mediaView(), s.opts.LoopbackListener, env.TaskType, env.Payload)
	if err != nil {
		cleanup()
		// A media task the node binds but cannot run right now (its route is not CONFIGURED) is the node's
		// state, not a malformed request: 503, which every delegator re-places elsewhere.
		var nre *routeNotReadyError
		if errors.As(err, &nre) {
			writeRouteNotReady(w, err, nre)
			return
		}
		// An image job whose recipe_digest is not the one of the family it names here: the node is not what the
		// delegator matched (its files changed since it read health, or it has not finished reading them). 412, and no job
		// exists (image_recipe.go). The body names the cause beside the sentence, so a delegator tells a wait from a change by a
		// member and not by matching words.
		var rme *recipeMismatchError
		if errors.As(err, &rme) {
			writeJSON(w, http.StatusPreconditionFailed, map[string]string{"status": "error", "error": err.Error(), mediacap.RecipeRefusalCauseKey: rme.cause})
			return
		}
		// A failure that is this node's own (a disk that filled while unpacking a project) is not the
		// request's: 500, so the caller reports infrastructure, never "refused".
		var ns nodeSideError
		if errors.As(err, &ns) {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	// The run closure lives as long as the job does, queue wait included, so it captures ONLY what it
	// needs (the job id and the task type), never `env`: env.Payload is the whole request body, and for
	// a media job that is the base64 bundle, up to fleet_media_inputs_max_mb of it. BuildRequest above
	// has already turned it into the request (and, for a bundle, into files on disk), so the body is
	// released when this handler returns rather than pinned for the job's queue and render life.
	jobID, taskType := env.JobID, env.TaskType
	specModel := env.ModelFamily
	if env.TaskType == string(core.TaskAgentRun) {
		specModel = s.agentSeat
		// A contract dispatched AT A LAYER runs on that layer's seat, so the
		// feed names it rather than the planner default (ADR 0052). This is
		// the DECLARED seat: the authoritative decision — guards, window, the
		// long-seat choice — is made at execution with the live readers
		// (pipeline.runAgentTask), and a refusal there is published on the
		// result's placed block. Admission metadata may not wait on a probe,
		// and a row that says "agent-pool" while the 262k twin holds the
		// cards is the untruth this build exists to end.
		if s.opts.Cfg.Composite() {
			if seat, ok := placement.SeatOnLayer(s.opts.Cfg.Layers, dispatchedLayer(env.Payload)); ok {
				specModel = seat
			}
		}
	}

	// Who asked, and whether the asker wants THIS node to card the job (it signals that only when it
	// will not card the job itself). The asker's name is recorded on this node's row either way.
	asker, nodeCards := askerOf(r)
	// The session and run class of the box that asked (ADR 0087), read here and not in the run closure below:
	// the closure outlives this request. They go on this node's row, so it names the session it worked for.
	originSession, runClass := originOf(r, s.trustsWire(r, env.TaskType))
	// An stt upload's transcript files, learned when the job finishes and released with its record.
	var sttOut sttOutputs
	card := s.newNodeCard(string(req.Task), specModel, env.JobID, asker, nodeCards)
	// The payload is spent: the request is built. The run closure below keeps no envelope (only jobID and
	// taskType), so nothing the job holds pins the body; dropping this reference lets the handler's own
	// copy (a queued stt upload's is up to 64 MiB, a media job's up to fleet_media_inputs_max_mb in
	// base64) be collected when the handler returns, not after the job's queue wait and run.
	env.Payload = nil

	run := func(ctx context.Context) (json.RawMessage, error) {
		defer cleanup() // temp files live exactly as long as the job
		// The wall report (register D-116): the executing lane publishes the
		// wall it sized for this contract, and the job record carries it onto
		// every poll of the RUNNING job. Wired for every task type — only the
		// agent lane reports one today, and a lane that reports none leaves
		// the record at 0, which is what a pre-D-116 node published.
		ctx = core.WithWallReport(ctx, func(sec int) { s.jobs.SetWall(jobID, sec) })
		// The liveness report (0.131.0): the executing lane publishes the
		// run's progress (last token, tok/s, phase, allowance, ceiling) onto
		// every poll of the RUNNING job, so the delegator can keep polling a
		// producing job past any clock it sized in advance.
		ctx = core.WithProgressReport(ctx, func(p core.LiveProgress) { s.jobs.SetProgress(jobID, p) })
		// An stt job (either lane) takes its slot under the node's stt cap before it starts: a job over
		// the cap waits here, in arrival order, with its card still queued, instead of failing against
		// a whisper that another transcription just unloaded (D18). Other task types pass through.
		releaseSTT, gerr := s.enterSTT(ctx, taskType)
		if gerr != nil {
			card.fail("the node shut down while this job waited for the stt slot")
			return nil, gerr
		}
		defer releaseSTT()
		// Register A-102: stamp the DOOR this call came through so its ledger
		// row is not one of the door-less cascade rows.
		req.Door = dispatchDoor(req.Door)
		// ADR 0064 (register C-63): name the job id the delegator dispatched this
		// under, so this node's ledger row joins to the delegator's row on one
		// equality instead of on a guess at latency.
		req.FleetJobID = jobID
		// D11: who the job was for, on this node's row; D7: the card, when the asker signalled that
		// it will not card the job itself. A run that panics closes the card failed on its way out.
		req.Requester = asker
		req.OriginSession, req.RunClass = originSession, runClass
		card.running()
		finished := false
		defer func() {
			if !finished {
				card.fail("the node's job run failed unexpectedly")
			}
		}()
		res := s.runner.Run(ctx, req)
		finished = true
		card.finish(res)
		if taskType == STTUploadTask && res.OK {
			names := sttOutputNames(res.Data)
			sttOut.set(names)
			refreshTranscripts(s.opts.Cfg, names, time.Now())
		}
		if taskType == string(core.TaskAgentRun) && res.OK {
			// The one fact this result proves about the advertised seat —
			// a completed call on it — goes into the residency cache now,
			// so the next health read does not charge a cold load for a
			// seat that just answered. A defer with zero steps proves nothing.
			s.noteAgentResult(res.Data)
		}
		if taskType == VisionTask {
			// The vision caller reads the WHOLE core.Result back (defers
			// included) — see visionJobData; a defer is a done job here.
			return visionJobData(res)
		}
		if taskType == TextTask {
			// The same for the text lane — see textJobData.
			return textJobData(res)
		}
		if taskType == ForecastTask {
			// And the forecast lane — see forecastJobData.
			return forecastJobData(res)
		}
		if taskType == STTUploadTask {
			// And for the stt upload door — see sttJobData: defer_class and err_class must survive.
			return sttJobData(res)
		}
		if res.OK {
			// A media result names its files with size and sha256 (ADR 0077) so the machine that
			// fetches them can verify what it received.
			return withArtifacts(s.opts.Cfg, taskType, res.Data), nil
		}
		reason := res.Reason
		if reason == "" {
			reason = "deferred" // Jobs.finish treats "" as success; never let that lie
		}
		// The class the lane filed the deferral under travels with the reason (err_class on the poll): the
		// box that asked closes the call's PAIR card quiet for a call another job held back (gpu_busy,
		// gpu_queued) and failed for one that ran and broke, and it can only tell them apart by the class.
		return nil, &classedError{msg: reason, class: res.Meta.ErrClass}
	}

	// An agent dispatch (already authorized above) is admitted with Agent set,
	// so the record carries the marker handleJob's poll auth keys on.
	//
	// OnDropped is the OTHER half of the `defer cleanup()` above. That defer
	// was airtight while Accept was start — every admitted job's closure ran,
	// so every materialization was released. Since 0.100.0 a job can be
	// admitted and then marked terminal WITHOUT its closure ever executing
	// (drain's never-started arm), and the deferred cleanup then never fires.
	// For run-graph that strands an os.CreateTemp file in the OS temp dir that
	// nothing on this machine ever reclaims; for agent and pipeline jobs it
	// strands a directory under pipeline-jobs/ until the next start sweeps it.
	// The store clears the hook at claim, so exactly one of the two paths ever
	// runs the cleanup.
	spec := AcceptSpec{
		Agent:    env.TaskType == string(core.TaskAgentRun),
		Gated:    gatedJob(s.opts.Cfg, env.TaskType),
		Uncapped: !s.concurrencyCapped(env.TaskType),
		// A job drained before it started never reaches the closure above, so the card it opened
		// (queued, below) closes here.
		OnDropped: func() {
			cleanup()
			card.fail("the job was dropped before it started (withdrawn, or the node drained)")
		},
		// An stt upload's transcript files go with its record (and, failing that, by the TTL sweep).
		OnEvict: func() { removeTranscripts(s.opts.Cfg, sttOut.get()) },
		Task:    env.TaskType,
		Model:   specModel,
		Band:    band,
		Tenant:  tenant,
		// A pushed agent dispatch is polled for by the delegator that sent it, so
		// the poll lease applies to it (ADR 0064). Media and vision jobs are polled
		// by other clients on cadences this node does not control, and a job the
		// pull queue claimed is never polled at all — neither is leased.
		PollLeased: env.TaskType == string(core.TaskAgentRun),
	}
	// The card opens BEFORE Admit, not after: the job can start (and even finish) on its own worker
	// before Admit returns, and a queued frame emitted after a terminal one would re-create the
	// open-card marker the terminal frame removed.
	//
	// The lookup at the top of this handler is not enough on its own: a duplicate dispatch of the same
	// id that raced this one passed it too, and a queued frame emitted before its refused Admit would
	// reopen a card the winner's terminal frame closed, or regress a running one (discard() cannot
	// recall a frame). So the id is looked up again here and the lookup, the queued frame and Admit run
	// under one lock: of two racing duplicates exactly one is admitted and carded, and the other sees
	// the winner's job and emits nothing. Emit only queues the frame, so the lock is not held over a
	// post. The claim loop makes the same lookup (claimOne); it is one goroutine, so it needs no lock.
	if s.beforeCardAdmit != nil {
		s.beforeCardAdmit()
	}
	s.cardAdmitMu.Lock()
	if card != nil {
		if _, known := s.jobs.Get(env.JobID); known {
			card = nil
		}
	}
	queueLimit := s.opts.Cfg.FleetQueueLimit()
	admitted, queueFull, fullDepth, fullCapped := s.jobs.AdmitBounded(env.JobID, spec, queueLimit, func() { card.queued() }, run)
	s.cardAdmitMu.Unlock()
	if queueFull {
		cleanup()
		card.discard()
		retryAfter, suffix := retryAfterFor(fullCapped, s.jobs.MaxConcurrent(), medianSeconds(s.jobs.FinishedAgentWalls(recentAgentWallSamples)))
		w.Header().Set("Retry-After", strconv.Itoa(retryAfter))
		writeError(w, http.StatusServiceUnavailable,
			fmt.Sprintf("queue full (%d jobs accepted+running, limit %d): retry later, or raise fleet_max_queue_depth (%s)", fullDepth, queueLimit, suffix))
		return
	}
	if !admitted {
		cleanup() // duplicate/drain refusal: this request's materialized files never run
		view, ok := s.jobs.Get(env.JobID)
		if !ok {
			// Accept refused but the id is absent: drain began between the
			// Draining() check and Accept.
			card.discard()
			writeError(w, http.StatusServiceUnavailable, "node draining")
			return
		}
		// A duplicate of a job this node already holds: its own card (if it has one) stands.
		card.discard()
		// Contract refusal semantics: the dispatcher treats ANY non-202
		// dispatch response as a REFUSAL, and the media dispatcher may then
		// re-dispatch the same job_id to another node. So a duplicate for a
		// job in accepted/running — or DONE (the lost-ack + fast-render
		// scenario) — must re-ack 202, or a lost ack would buy a duplicate
		// render fleet-wide; after the re-ack the dispatcher's tracker polls
		// /fleet/jobs/{id} and immediately finds the terminal state with data.
		// Only a previously FAILED job answers non-202: 409 is an explicit
		// refusal, so the dispatcher may legitimately try the failed job on
		// another node. That pays off on this repo's delegator too since
		// 0.101.0 — it classes 409 as re-placeable precisely because the
		// message below says "on this node", and no other node holds that
		// record — though it re-places under a FRESH id rather than re-sending
		// this one.
		s.answerKnownJob(w, r, view) // accepted/running/done: idempotent re-ack, still just one render
		return
	}
	writeAck(w, env.JobID)
}

// answerKnownJob answers a dispatch of an id this node already holds, whatever
// its state — the ONE place both admission paths (the up-front lookup, and the
// duplicate an Admit race turns up) end.
//
// The bearer rule is the JOB's, not the request's. The dispatch door checks the
// token for the task_type the request DECLARES, and the known job carries its own
// marker, so a re-send of an id under another task_type must not get another
// verdict (it once did: a media task_type was ungated, and a caller that re-sent an
// agent job's id as one was answered 202, which restarted the job's poll lease for
// anyone able to read ids off the public jobs feed, or 409 carrying the error text
// the feed withholds). Every task type is gated now, so the two agree for a request
// that passed authorizeGated; pollDenied still applies the record's own marker, as
// the poll and the withdraw do, so the caller gets the auth verdict and nothing else.
func (s *Server) answerKnownJob(w http.ResponseWriter, r *http.Request, view *JobView) {
	if s.pollDenied(view, r) {
		s.refuseBearer(w, r, dispatchRefusalLabel)
		return
	}
	if view.State == JobError {
		writeError(w, http.StatusConflict, "job previously failed on this node: "+view.Error)
		return
	}
	// A delegator re-sending its dispatch is a delegator that is still there, and it
	// has just shown the bearer the job requires: the poll lease restarts.
	s.jobs.Touch(view.ID)
	writeAck(w, view.ID) // accepted/running/done: idempotent re-ack, even mid-drain — no rebuild, no render
}

// pollDenied reports whether a request that names an existing job must be refused
// with 401 before any of the job's state crosses the wire: the job is gated (a job of
// any task type is), a token is configured, and the request does not carry it. It is the
// rule handleJob has always applied to a poll, in one place because every route
// that takes a job id applies it — the poll, the withdraw, a re-dispatch of a known
// id. No token configured is the loopback-only posture, where the lane is open by
// design (dispatch enforces that a tokenless listener IS loopback).
func (s *Server) pollDenied(view *JobView, r *http.Request) bool {
	return (view.Agent || view.Gated) && s.opts.Cfg.FleetAuthToken != "" && !bearerOK(r, s.opts.Cfg.FleetAuthToken)
}

// MaxJobWaitSec caps `GET /fleet/jobs/{id}?wait=<seconds>`.
//
// TWELVE, and the ceiling is not a taste: it MUST stay below the delegator's
// pollRequestTimeout (15 s, internal/delegate/run.go), which bounds ONE poll
// exchange client-side. A server-side wait at or above it cancels every long
// poll from the client end — the delegator would abandon a connection this node
// was about to answer, and the feature would read as a transport failure rather
// than as the completion event it is. 12 + jobWaitWriteSlack (2 s) = 14 s, one
// second inside that bound, and the pairing is pinned by a test in the external
// test package (which can read the delegator's own source).
const MaxJobWaitSec = 12

// jobWaitWriteSlack is what the long poll adds to its own wait when it extends
// the handler's write deadline: the wait itself, plus room to serialize and
// write the answer after it ends.
const jobWaitWriteSlack = 2 * time.Second

// jobWaitUnit is the second a `wait=` value is measured in. One real second in
// production; a test compresses it so the CAP can be observed without spending
// MaxJobWaitSec of wall clock per assertion. A var for that reason only —
// production never mutates it (the same discipline as the delegator's
// pollSecond).
var jobWaitUnit = time.Second

// jobWaitOf reads `?wait=<seconds>`, clamped to MaxJobWaitSec.
//
// Read LENIENTLY, exactly like the envelope's `priority`: absent, empty,
// negative or unparseable is 0 = NO WAIT, which is the pre-0.127 route byte for
// byte. A caller asking for more than the cap gets the cap rather than a 400 —
// the parameter is a hint about how long the caller is willing to hold a
// connection, and the node's own bound is not the caller's business to satisfy.
func jobWaitOf(r *http.Request) time.Duration {
	q := strings.TrimSpace(r.URL.Query().Get("wait"))
	if q == "" {
		return 0
	}
	n, err := strconv.Atoi(q)
	if err != nil || n <= 0 {
		return 0
	}
	if n > MaxJobWaitSec {
		n = MaxJobWaitSec
	}
	return time.Duration(n) * jobWaitUnit
}

// handleJob is the poll path: the job's current wire state, or 404 for an id
// we never acked (or already evicted).
//
// With `?wait=<seconds>` it is a LONG poll: an already-terminal job answers at
// once, and anything else blocks on the store's terminal broadcast until the
// job finishes or the wait elapses (register S-19). The wait is applied AFTER
// the auth gate, so an unauthorized caller can never hold a connection open.
func (s *Server) handleJob(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	view, ok := s.jobs.Get(id)
	if !ok {
		writeError(w, http.StatusNotFound, "unknown job")
		return
	}
	// Poll auth: a job of any task type is gated (pollDenied). Checked AFTER the
	// store lookup because the job RECORD carries the marker (see AcceptAgent for
	// an agent run, Gated for every other task type): an unknown/evicted id stays
	// a plain 404 — job ids are caller-generated ULIDs, so a 404 discloses
	// nothing — while a live job answers 401 before any state or data crosses the
	// wire. No token configured = the loopback-only posture, where the lane is
	// open by design (dispatch enforces that a tokenless listener IS loopback).
	if s.pollDenied(view, r) {
		s.refuseBearer(w, r, pollRefusalLabel)
		return
	}
	// An authorized poll is the delegator saying it is still there: it restarts
	// the job's poll lease (ADR 0064). AFTER the gate on purpose — a 401'd caller
	// must not keep a ghost alive — and never from the jobs feed.
	s.jobs.Touch(id)
	if wait := jobWaitOf(r); wait > 0 && !Terminal(view.State) {
		// This handler is now allowed to outlive the blanket WriteTimeout,
		// which Go arms at header-read for every handler alike (register S-09).
		// Without the extension the answer this poll is WAITING for would be
		// cut as it was written.
		s.extendWrite(w, wait+jobWaitWriteSlack, "the job long poll")
		if v, still := s.jobs.WaitTerminal(r.Context(), id, wait); still {
			view = v
		}
	}
	writeJobView(w, http.StatusOK, view)
}

// withdrawWire is DELETE /fleet/jobs/{id}'s answer. `state` is the same key a
// poll answers with, so a delegator reads one shape: "withdrawn" on success, the
// job's own state (running, done, error) when it could not be withdrawn.
type withdrawWire struct {
	JobID     string `json:"job_id"`
	State     string `json:"state"`
	Withdrawn bool   `json:"withdrawn"`
	Error     string `json:"error,omitempty"`
}

// handleWithdraw is the withdraw route (ADR 0064): a delegator that gives up on
// a job it dispatched asks for it back, and gets one of
//
//	200 {"state":"withdrawn","withdrawn":true}   the job had not started; it never will
//	409 {"state":"running"|"done"|"error",...}  it had: the node did not touch it
//	404                                          the node does not hold that id
//	401 / 405                                    not authorized / not an agent job
//
// Only a never-started job is ever withdrawn. A RUNNING job is left alone — the
// operator's Option A (ADR 0028) keeps running work recoverable — and the 409
// tells the delegator to keep polling it. The check-and-flip is Jobs.Withdraw's,
// under the store mutex the scheduler claims under, so a claim and a withdraw
// cannot both succeed.
//
// Auth is handleJob's rule, checked before any state crosses the wire: a caller
// without the token for a job of any task type gets the auth verdict, never the
// job's state. An id the store does not hold is a plain 404 either way. Only an
// agent job can be withdrawn; a media job's dispatcher is another client this node
// does not control, so it answers 405 whatever the caller holds.
func (s *Server) handleWithdraw(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	view, ok := s.jobs.Get(id)
	if !ok {
		writeError(w, http.StatusNotFound, "unknown job")
		return
	}
	if s.pollDenied(view, r) {
		s.refuseBearer(w, r, withdrawRefusalLabel)
		return
	}
	if !view.Agent {
		w.Header().Set("Allow", http.MethodGet)
		writeError(w, http.StatusMethodNotAllowed, "only an agent job can be withdrawn")
		return
	}
	res := s.jobs.Withdraw(id)
	switch {
	case !res.Found:
		// Evicted between the lookup above and the withdraw: the same answer as any
		// other unknown id.
		writeError(w, http.StatusNotFound, "unknown job")
	case res.Withdrawn:
		writeJSON(w, http.StatusOK, withdrawWire{JobID: id, State: WithdrawnState, Withdrawn: true})
	default:
		writeJSON(w, http.StatusConflict, withdrawWire{
			JobID: id, State: string(res.State), Withdrawn: false,
			Error: "the job has already started on this node; only a job that never started can be withdrawn",
		})
	}
}

// jobFeedRow is /fleet/jobs's per-job shape: metadata only, NEVER a payload.
// Unlike jobWire (the per-job route), there is no `data` field at all — not
// even omitempty on a nil — because this row type has nowhere to put one.
type jobFeedRow struct {
	ID         string `json:"id"`
	Task       string `json:"task"`
	Model      string `json:"model,omitempty"`
	State      string `json:"state"`
	Agent      bool   `json:"agent,omitempty"`
	AcceptedAt int64  `json:"accepted_at"`
	StartedAt  int64  `json:"started_at,omitempty"`
	FinishedAt int64  `json:"finished_at,omitempty"`
	WallMs     int64  `json:"wall_ms,omitempty"`
	Error      string `json:"error,omitempty"`
}

// handleJobs is the cluster jobs feed: GET /fleet/jobs?limit=N, newest first,
// capped at 500 rows. The route itself is readable without the bearer — id/task/model/
// state/timestamps carry nothing worth gating (see the route comment in Handler) —
// but a row's `error` string can echo a caller's content (the goal text, a tool-result
// fragment, a path on the node). So this handler applies the SAME bearer check handleJob
// uses on /fleet/jobs/{id}: when a token is configured and the request does
// not carry it, every row's `error` is omitted while the rest of the row is
// unchanged. `error` is truncated to 200 runes so one runaway error string
// cannot blow up the feed response.
func (s *Server) handleJobs(w http.ResponseWriter, r *http.Request) {
	limit := 50
	if q := r.URL.Query().Get("limit"); q != "" {
		if n, err := strconv.Atoi(q); err == nil && n > 0 && n <= 500 {
			limit = n
		}
	}
	// authed: true when no token is configured (loopback-trust posture) or
	// the request carries a valid bearer — the same rule handleJob applies
	// per job. Computed once per request, not per row. A bearer that is presented and is not the node's
	// is journaled (holdsBearer); a request with none is not, because this route is open on purpose.
	authed := s.holdsBearer(r, jobsFeedRefusalLabel)
	rows := make([]jobFeedRow, 0, limit)
	for _, v := range s.jobs.Recent(limit) {
		errStr := v.Error
		if (v.Agent || v.Gated) && !authed {
			errStr = "" // error text may echo caller content or a path on this node
		}
		row := jobFeedRow{
			ID: v.ID, Task: v.Task, Model: v.Model, State: string(v.State), Agent: v.Agent,
			AcceptedAt: v.AcceptedAt.Unix(), Error: truncateRunes(errStr, 200),
		}
		if !v.StartedAt.IsZero() {
			row.StartedAt = v.StartedAt.Unix()
		}
		if !v.FinishedAt.IsZero() {
			row.FinishedAt = v.FinishedAt.Unix()
			if !v.StartedAt.IsZero() {
				row.WallMs = v.FinishedAt.Sub(v.StartedAt).Milliseconds()
			}
		}
		rows = append(rows, row)
	}
	writeJSON(w, http.StatusOK, map[string]any{"jobs": rows})
}

// truncateRunes cuts s to at most n runes, on a rune boundary — the same
// safety property as intentLedger.dispatched's truncation loop in
// internal/delegate/intent.go (not imported here: fleetnode is a dependency
// of delegate, and importing it back would be a cycle), expressed directly in
// terms of a rune count rather than a byte budget cut back to validity.
func truncateRunes(s string, n int) string {
	if n <= 0 {
		return ""
	}
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}

// handleMedia serves ONE rendered artifact by bare filename out of the same
// dir render jobs write into — config.Config.MediaDir, exactly the source
// pipeline.go's runImageGen joins onto for GenerateSdcpp's `out` argument
// (see `filepath.Join(p.cfg.MediaDir, "render-"+hash+".png")`). Read-only and
// deliberately narrow: a single path segment inside the configured media
// dir, so the fleet's surface (behind the bearer) gains a file reader, never a
// browser. A name containing a separator or ".." dies at validation before
// any filesystem call; what's left is resolved through symlinks and its
// resolved path is checked for containment under the resolved media dir, so
// a symlink planted inside MediaDir cannot serve a file from outside it.
func (s *Server) handleMedia(w http.ResponseWriter, r *http.Request) {
	// A rendered artifact is the node's output, whatever task made it: the bearer is required on a node that
	// has a token, and a node that listens beyond loopback with none refuses the read (authorizeGated, the
	// rule every lane runs). Checked first of all, before the name is validated and before the file is looked
	// up, so a caller without the credential is answered for the credential and learns nothing about the
	// name rule or whether the name exists. A loopback node with no token serves as it always did.
	if !s.authorizeGated(w, r, "media-file") {
		return
	}
	name := r.PathValue("filename")
	if name == "" || strings.ContainsAny(name, `/\`) || strings.Contains(name, "..") {
		writeError(w, http.StatusBadRequest, "filename must be a bare name")
		return
	}
	// A dot name is this node's own bookkeeping (the stt upload directory, the compose cache): never
	// a media output, so never served, and never listed through http.ServeFile's directory index.
	if strings.HasPrefix(name, ".") {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	mediaDir := s.opts.Cfg.MediaDir
	path := filepath.Join(mediaDir, name)
	resolved, err := filepath.EvalSymlinks(path)
	dirResolved, dirErr := filepath.EvalSymlinks(mediaDir)
	if err != nil || dirErr != nil || !strings.HasPrefix(resolved, dirResolved+string(filepath.Separator)) {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	fi, statErr := os.Stat(resolved)
	if statErr != nil || !fi.Mode().IsRegular() {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	s.extendWrite(w, 30*time.Minute, "media-file")
	http.ServeFile(w, r, resolved) // sets Content-Type from extension, handles range/HEAD
}

// jobWire is the jobs-endpoint shape: `state` (not `status`), `data` only on
// done, `error` only on error.
type jobWire struct {
	JobID string          `json:"job_id"`
	State JobState        `json:"state"`
	Data  json.RawMessage `json:"data,omitempty"`
	Error string          `json:"error,omitempty"`
	// ErrClass is the err_class the failed run's lane filed its deferral under, beside `error` (see
	// classedError). Additive and omitempty, like Progress and WallSec below: a failure that carries no
	// class, and every job that did not fail, publishes the payload it always did, and an asker too old
	// to read it ignores the field (and closes the call's card failed, as it always did).
	ErrClass string `json:"err_class,omitempty"`
	// Progress (0.131.0, liveness walls): the run's last liveness report while
	// it runs. Additive and omitempty, like WallSec below: a delegator that
	// does not read it polls exactly as before.
	Progress          *core.LiveProgress `json:"progress,omitempty"`
	StallAllowanceSec int                `json:"stall_allowance_sec,omitempty"`
	CeilingSec        int                `json:"ceiling_sec,omitempty"`
	// WallSec (register D-116) is the wall the run reported it is executing
	// under, published WHILE THE JOB RUNS so a delegator polling a
	// timeout_auto contract can bound its clock by this node's sized wall
	// rather than by the wire cap. Additive and omitempty: a delegator too
	// old to read it ignores it, and a job whose lane reports no wall
	// publishes a payload byte-identical to before.
	WallSec int `json:"wall_sec,omitempty"`
}

func writeJobView(w http.ResponseWriter, status int, v *JobView) {
	out := jobWire{JobID: v.ID, State: v.State, Data: v.Data, Error: v.Error, ErrClass: v.ErrClass, WallSec: v.WallSec, Progress: v.Progress}
	if p := v.Progress; p != nil {
		// Top-level twins of the two bounds, for a reader that wants them
		// without descending into progress.
		out.StallAllowanceSec = int(p.AllowanceMs / 1000)
		out.CeilingSec = p.CeilingSec
	}
	writeJSON(w, status, out)
}

// writeAck emits the ONLY acceptance shape the contract allows: 202 + exact
// job_id echo + "accepted".
func writeAck(w http.ResponseWriter, jobID string) {
	writeJSON(w, http.StatusAccepted, map[string]string{"job_id": jobID, "status": "accepted"})
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"status": "error", "error": msg})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// layerRows renders this node's composite layer rows for health: the declared
// layers, which of their seats the cached roster answers for, and each layer's
// own admissibility verdict from the readings the node ALREADY has.
//
// Every input is a cached or syscall-cheap read, because health must answer
// without touching llama-swap or nvidia-smi: the device free-VRAM numbers come
// from the background sampler's snapshot (the same one the payload's
// vram_free_gb comes from), host RAM from the background host sampler, and
// presence from the OS session state. No reader is invented: a missing host
// sample stays nil, and the guard that needed it refuses — which is the whole
// point of evaluating the guards HERE, where the cards are, rather than
// letting a delegator guess.
//
// Occupancy is deliberately NOT published: a cached health read knows the
// roster, not what is loaded, so each seat carries `served` and no `loaded` /
// `inflight` flag. The delegator's table treats unknown occupancy as neutral,
// which is the truth, instead of reading a fabricated "cold" as "nothing to
// evict here".
func (s *Server) layerRows(snap Snapshot) []placement.LayerRow {
	cfg := s.opts.Cfg
	var host *float64
	if s.opts.Host != nil {
		if h, ok := s.opts.Host(); ok && h.Known && h.RAMTotalGiB > 0 {
			free := h.RAMTotalGiB - h.RAMUsedGiB
			host = &free
		}
	}
	pres := placement.ProbePresence(cfg.PresenceMode(), cfg.OperatorIdle())
	live := placement.LiveFromReadings(snap.Devices, host, &pres)
	// This node's own watcher is what its display layer's admission relies on, so the row it publishes
	// carries the same liveness reading the local decision uses (internal/displaystate).
	live.WatcherAlive = func() (bool, string) { return displaystate.Alive(cfg, time.Now()) }
	rows := placement.RowsFromConfig(cfg, live)
	// Each seat's pin as the lease ids of its cards, resolved HERE against this box's own card
	// table (plan P7): a delegator comparing a lease's cards with a seat's cards must not guess
	// which index space a bare pin is in. No card table, no ids: every card.
	cards, _ := gpuprobe.BuildCards(snap.Devices, "")
	rows = placement.WithDeviceIDs(rows, cards)
	// Each seat's window is what its engine serves, not the number an operator once wrote (ADR 0106);
	// a seat nothing is known about keeps its configured window.
	rows = placement.WithServedWindows(rows, func(model string, configured int) int {
		return servedwindow.Known(cfg, model, configured).Tokens
	})
	return placement.MarkServed(rows, s.servedModels())
}

// dispatchedLayer reads just the `layer` field out of an agent contract
// payload, for admission metadata. It is deliberately tolerant — a payload the
// decoder will reject a few lines later must not fail here first, and this
// value only names a job-feed row — so a malformed body yields "" and the feed
// keeps the planner seat. The contract's own decode (BuildRequest) is what
// validates the field.
func dispatchedLayer(payload json.RawMessage) string {
	if len(payload) == 0 {
		return ""
	}
	var peek struct {
		Layer string `json:"layer"`
	}
	if err := json.Unmarshal(payload, &peek); err != nil {
		return ""
	}
	return peek.Layer
}

// dispatchDoor is the door a dispatched job records (register A-102): "fleet"
// for a job this node was handed with no door of its own, and the delegator's
// OWN door when it named one — a forwarded request belongs to the surface that
// admitted it, not to the hop that ran it. Today no payload shape carries a
// door (BuildRequest builds each request from per-task fields), so every row
// reads "fleet"; the branch exists so adding one to the wire later does not
// silently relabel every delegated call as fleet-originated.
func dispatchDoor(existing string) string {
	if existing == "" {
		return "fleet"
	}
	return existing
}
