// claimloop.go — the node side of the Option B pull queue (ADR 0030, dark by
// default): a background loop that PULLS eligible work from the config-elected
// holder, runs it through the SAME BuildRequest + jobs.Accept surface a pushed
// dispatch uses, and acks the holder with the result. Started by the serve
// verb only when BOTH fleet_queue_holder and fleet_queue_claim are set.
package fleetnode

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"time"

	"github.com/dmmdea/offload-harness/internal/config"
	"github.com/dmmdea/offload-harness/internal/core"
	"github.com/dmmdea/offload-harness/internal/fleetqueue"
	"github.com/dmmdea/offload-harness/internal/ledger"
	"github.com/dmmdea/offload-harness/internal/netguard"
)

const (
	// claimIdlePoll paces the loop while the holder has nothing for us. Local
	// polls are cheap; 5s keeps queue latency humane without hammering.
	claimIdlePoll = 5 * time.Second
	// claimBusyPoll paces the loop while THIS node is at capacity — no point
	// asking for work we would refuse.
	claimBusyPoll = 15 * time.Second
	claimTimeout  = 10 * time.Second
)

// claimBackpressureActive reports whether the claim loop should back off
// because this node's backlog is at its cap — the SAME RESOLVED limit the
// push path's own admission gate compares QueueDepth() against
// (cfg.FleetQueueLimit(), review round 1 addendum item 7). Reading the raw
// cfg.FleetMaxQueueDepth here instead meant a node left at its default (0 =
// unset, resolving to 2x fleet_max_concurrent_jobs) never paced itself at
// all: `limit > 0` was false for the raw 0, so the claim loop kept pulling
// work past its own resolved backlog cap while the push path was already
// refusing new dispatches at that same depth.
func claimBackpressureActive(cfg config.Config, depth int) bool {
	limit := cfg.FleetQueueLimit()
	return limit > 0 && depth >= limit
}

// StartClaimLoop runs until ctx cancels. It never claims while this node's
// backlog is at its cap (the push path's own back-pressure rule), and it
// nacks jobs it cannot build rather than letting the lease expire — a loud
// bounded requeue beats a silent slow one.
func (s *Server) StartClaimLoop(ctx context.Context, cfg config.Config) {
	holder := cfg.FleetQueueHolder
	client := &http.Client{Timeout: claimTimeout, Transport: netguard.SafeTransport(nil)}
	nodeID := s.opts.NodeID
	log.Printf("fleetnode: claim loop up against %s (tasks now %v; re-derived on every claim)", holder, SupportedTasksFor(cfg, s.opts.LoopbackListener))
	for {
		select {
		case <-ctx.Done():
			return
		default:
		}
		wait := claimIdlePoll
		if claimBackpressureActive(cfg, s.jobs.QueueDepth()) {
			wait = claimBusyPoll
		} else if job, ok := s.claimOne(ctx, client, holder, nodeID, cfg); ok {
			_ = job // claimed and admitted; loop immediately for more
			wait = 0
		}
		if wait > 0 {
			select {
			case <-ctx.Done():
				return
			case <-time.After(wait):
			}
		}
	}
}

// claimOne asks the holder for one job and admits it locally. Returns ok=true
// when a job was claimed (whether or not admission succeeded — a nacked claim
// still consumed a poll).
func (s *Server) claimOne(ctx context.Context, client *http.Client, holder, nodeID string, cfg config.Config) (string, bool) {
	// The tasks advertised on a claim are derived NOW, by the predicate health and admission use: the
	// media tasks follow a cached disk read (ADR 0077), so a node whose weight went missing must stop
	// claiming that task and one whose weight returned must start, with no restart.
	body, _ := json.Marshal(map[string]any{"node_id": nodeID, "task_types": SupportedTasksFor(cfg, s.opts.LoopbackListener)})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, holder+"/fleet/queue/claim", bytes.NewReader(body))
	if err != nil {
		return "", false
	}
	req.Header.Set("Content-Type", "application/json")
	if cfg.FleetAuthToken != "" {
		req.Header.Set("Authorization", "Bearer "+cfg.FleetAuthToken)
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", false // holder unreachable: the idle wait retries
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNoContent {
		return "", false
	}
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, maxDispatchBody))
	if resp.StatusCode != http.StatusOK {
		log.Printf("fleetnode: claim against %s: status %d", holder, resp.StatusCode)
		return "", false
	}
	var job fleetqueue.Job
	if json.Unmarshal(raw, &job) != nil || job.ID == "" {
		return "", false
	}

	breq, cleanup, berr := BuildRequest(ctx, cfg, s.opts.LoopbackListener, job.TaskType, job.Payload)
	if berr != nil {
		cleanup()
		s.settle(ctx, client, holder, cfg, "nack", job.ID, nodeID, nil, "build: "+berr.Error())
		return job.ID, true
	}
	// A pulled job is attributed exactly like a pushed one (D9): the door is "fleet", so the asker's
	// card is the only one (before, the node carded it too), the asker's name goes on this node's
	// row, and a job whose asker signalled that it will not card it gets its card from this node.
	// The submitter's headers reached us on the queued job.
	asker := core.SanitizeAsker(job.Asker)
	// The submitter's session and run class (ADR 0087) came over the network on the queued job: cleaned again by
	// the ledger's rule, as the asker's name is. The holder is reached with this node's bearer, so the class it
	// hands over is one this node can authenticate (the submit route sits behind the holder's own guard).
	originSession, runClass := ledger.CleanOrigin(job.Origin), ledger.CleanClass(job.RunClass)
	spec := s.claimSpec(job.TaskType, cleanup)
	// A job this node already holds (a lease-expiry re-claim of our own job) has its own card, or its
	// own finished one: opening another would emit a queued frame that reopens a card its terminal
	// frame closed (and leaves an open-card marker nothing closes while this process lives) or
	// regresses a running one. The push path makes the same up-front lookup (handleDispatch). The
	// claim loop is one goroutine, so nothing admits this id between the lookup and Admit below.
	var card *nodeCard
	if _, known := s.jobs.Get(job.ID); !known {
		card = s.newNodeCard(string(breq.Task), spec.Model, job.ID, asker, job.PairCard == core.PairCardNode)
	}
	spec.OnDropped = func() {
		cleanup()
		card.fail("the job was dropped before it started (withdrawn, or the node drained)")
	}
	run := func(rctx context.Context) (json.RawMessage, error) {
		defer cleanup()
		// The same fleet job id the push door stamps (ADR 0064, register C-63): a
		// pulled job is known to the holder, and to its ledger row, by this id.
		breq.FleetJobID = job.ID
		breq.Door = dispatchDoor(breq.Door)
		breq.Requester = asker
		breq.OriginSession, breq.RunClass = originSession, runClass
		settle := func(kind string, data json.RawMessage, errStr string) {
			// Use a fresh bounded context so a shutdown-cancelled outer claim-loop
			// ctx does not abort settling a job that already finished or failed.
			sctx, scancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer scancel()
			s.settle(sctx, client, holder, cfg, kind, job.ID, nodeID, data, errStr)
		}
		// The same stt cap the push door applies (enterSTT): a pulled stt job waits its turn too.
		releaseSTT, gerr := s.enterSTT(rctx, job.TaskType)
		if gerr != nil {
			card.fail("the node shut down while this job waited for the stt slot")
			settle("nack", nil, gerr.Error())
			return nil, gerr
		}
		defer releaseSTT()
		card.running()
		finished := false
		defer func() {
			if !finished {
				card.fail("the node's job run failed unexpectedly")
			}
		}()
		res := s.runner.Run(rctx, breq)
		finished = true
		card.finish(res)
		if job.TaskType == string(core.TaskAgentRun) && res.OK {
			// The same seat-proof write the push door makes (server.go's
			// dispatch run closure): a pulled contract that completed a call
			// on the advertised seat feeds the residency cache too. The two
			// doors hand-write this sequence independently — a write landed
			// on one alone is the drift class the register's "agent doors"
			// entry records.
			s.noteAgentResult(res.Data)
		}
		if !res.OK {
			settle("ack", nil, res.Reason)
			// The class the lane filed rides the job record exactly as the push door files it (classedError,
			// server.go): the two doors hand-write this sequence and must not drift.
			return nil, &classedError{msg: res.Reason, class: res.Meta.ErrClass}
		}
		// The same artifacts the push door adds (server.go's dispatch run closure), computed before
		// the holder is told so it stores the verified result too.
		data := withArtifacts(cfg, job.TaskType, res.Data)
		settle("ack", data, "")
		return data, nil
	}
	// The SAME AcceptSpec the push path builds (server.go's handleDispatch),
	// because this is the same surface: before 0.113.27 this called bare
	// Accept, i.e. AcceptSpec{}, and every field it dropped had a consequence.
	//
	//   Agent     — handleJob gates an agent job's state AND RESULT behind the
	//               bearer token by reading this marker. Unset, a PULLED agent
	//               contract's result was readable without the token while the
	//               identical contract arriving by dispatch was gated, and
	//               handleJobs' agent-row error redaction was skipped too.
	//   Uncapped  — a pulled render consumed a concurrency slot the cap does
	//               not exist to protect.
	//   OnDropped — drain's never-started arm could not clean up, stranding
	//               the materialized job dir.
	//   Task/Model— the /fleet/jobs feed showed a pulled job with no task and
	//               no model.
	//
	// Band and Tenant are NOT set: fleetqueue.Job does not carry them, so
	// there is nothing honest to fill them with. A pulled job therefore rides
	// the default band, which is what it did before this change.
	s.cardAdmitMu.Lock()
	if card != nil {
		if _, known := s.jobs.Get(job.ID); known {
			card = nil
		}
	}
	card.queued()
	created := s.jobs.Admit(job.ID, spec, run)
	s.cardAdmitMu.Unlock()
	if !created {
		// card is nil for a job already known (above). A card that is open here means the refusal
		// was a drain: the job is not ours to run (the lease requeues it), so the card closes failed
		// instead of staying queued with no terminal frame, as the push path does.
		card.fail("node draining")
		// Already known locally (a lease-expiry re-claim of our own job):
		// the original run's settle will ack; nothing to RUN.
		//
		// But this build's materialization is ours and nothing else will free
		// it: OnDropped is deliberately not invoked when Admit REFUSES (see
		// its doc), and the original job's own cleanup closes over the
		// original dir, not this one. Left alone it strands a directory under
		// pipeline-jobs/ until the next fleet-serve start sweeps it
		// (0.113.27; the run closure that would have deferred cleanup never
		// executes on this path).
		cleanup()
		return job.ID, true
	}
	return job.ID, true
}

// claimSpec is the AcceptSpec a PULLED job is admitted with. It exists as its
// own function so the pull path's spec is testable without a live holder — the
// fields it sets are decided at admission and are not observable afterwards on
// a job that was admitted wrong.
//
// Band and Tenant are deliberately absent: fleetqueue.Job does not carry them,
// so there is nothing honest to fill them with, and a pulled job rides the
// default band exactly as it did before 0.113.27.
func (s *Server) claimSpec(taskType string, cleanup func()) AcceptSpec {
	spec := AcceptSpec{
		// Agent gates the bearer check on this job's state AND RESULT
		// (handleJob), and handleJobs' agent-row error redaction. Unset, a
		// pulled agent contract's result was readable without the token while
		// the identical contract arriving by dispatch was gated.
		Agent: taskType == string(core.TaskAgentRun),
		// Gated masks a pulled token-gated job exactly as a dispatched one.
		Gated: gatedJob(s.opts.Cfg, taskType),
		// Uncapped keeps a pulled render off the concurrency cap that exists
		// to protect the shared text endpoint it never touches.
		Uncapped: !s.concurrencyCapped(taskType),
		// OnDropped is the only cleanup a job that is admitted and then
		// drained without ever starting will get.
		OnDropped: cleanup,
		Task:      taskType,
	}
	if spec.Agent {
		spec.Model = s.agentSeat
	}
	return spec
}

// settle acks or nacks the holder, best-effort with one retry: a lost settle
// self-heals via the lease (expiry requeues; the duplicate re-ack is ignored).
func (s *Server) settle(ctx context.Context, client *http.Client, holder string, cfg config.Config, verb, jobID, nodeID string, result json.RawMessage, jobErr string) {
	payload := map[string]any{"job_id": jobID, "node_id": nodeID}
	if verb == "ack" {
		payload["result"], payload["error"] = result, jobErr
	} else {
		payload["reason"] = jobErr
	}
	body, _ := json.Marshal(payload)
	for attempt := 0; attempt < 2; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, holder+"/fleet/queue/"+verb, bytes.NewReader(body))
		if err != nil {
			return
		}
		req.Header.Set("Content-Type", "application/json")
		if cfg.FleetAuthToken != "" {
			req.Header.Set("Authorization", "Bearer "+cfg.FleetAuthToken)
		}
		resp, derr := client.Do(req)
		if derr == nil {
			resp.Body.Close()
			if resp.StatusCode < 300 {
				return
			}
		}
	}
	log.Printf("fleetnode: %s of %s against %s failed twice — the lease will requeue it", verb, jobID, holder)
}
