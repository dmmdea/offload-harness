package pipeline

// mediacalls.go — a render waits for the calls and multi-step runs active on the models it is about to unload (ADR 0104).
//
// Two-stage drain matching `gpu reserve --drain`:
//   1. When resident models will be unloaded, the media lease is acquired with Draining=true so NEW
//      agent runs are cordoned (BlocksNewRun=true) while already-running multi-step runs (agent
//      contracts, agent_run, admitted vision calls) still pass the fence (blocksLoadOne=false) to
//      finish their remaining steps and repack cleanly. Stage 1 waits via seatdrain.ActiveRuns
//      (excluding PhaseAdmission so admission waiters never deadlock the drain).
//   2. Once no active multi-step run remains on the victims, the lease flips Draining=false with
//      Clearing=names to raise the full fence against new STT/forecast/chat calls, then waits for
//      any in-flight transcriptions and forecasts (seatdrain.OnEngine) before returning.
//
// If either stage exceeds its deadline, the error is returned BEFORE unloading anything and the
// caller releases the lease cleanly so active work is never interrupted.

import (
	"context"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/dmmdea/offload-harness/internal/gpuactivity"
	"github.com/dmmdea/offload-harness/internal/gpulease"
	"github.com/dmmdea/offload-harness/internal/seatdrain"
)

var (
	// mediaCallsFloor is the least a render waits for active work on resident models it would unload,
	// however little of its own window is left: what the runner's own drain allows the engines that have a gauge.
	mediaCallsFloor = 60 * time.Second
	// mediaCallsPoll overrides seatdrain's poll interval when non-zero (tests shorten it).
	mediaCallsPoll time.Duration
)

// clearingNames resolves the id and alias names of resident models that this
// lease's unload env will evict, so Options.Clearing (and Draining=true) can be
// stamped atomically on the lease record at Acquire time.
func (p *Pipeline) clearingNames(ctx context.Context, unload string) []string {
	if unload == unloadEnvNone || strings.TrimSpace(p.cfg.Endpoint) == "" {
		return nil
	}
	victims, known := p.residentUnloadSet(ctx, unload)
	if !known || len(victims) == 0 {
		return nil
	}
	return seatdrain.Names(ctx, nil, p.cfg.Endpoint, victims)
}

// awaitCallsOn drains active multi-step runs while Draining=true, then lifts Draining to false
// with Clearing=names and waits for any in-flight transcriptions or forecasts (seatdrain.OnEngine).
// When startedDraining is true, Draining is unconditionally cleared back to false before returning
// nil (even if resident models unloaded on their own in the meantime), so a render is never left
// running unfenced. A call or run still active at deadline is not cut: the error is the busy
// answer, and the caller gives the cards back.
func (p *Pipeline) awaitCallsOn(ctx context.Context, lease *gpulease.Lease, unload string, start time.Time, wait time.Duration, startedDraining bool) error {
	draining := startedDraining
	clearDraining := func(names []string) error {
		if err := lease.Restamp(func(m *gpulease.Meta) {
			m.Draining = false
			m.Clearing = names
		}); err != nil {
			if draining {
				return fmt.Errorf("media admission: lease epoch %d: could not lift draining state: %w", lease.Epoch(), err)
			}
			log.Printf("media admission: lease epoch %d: the models it unloads could not be named on it (%v): a call that starts on one now is not held back", lease.Epoch(), err)
		}
		draining = false
		return nil
	}
	if unload == unloadEnvNone || strings.TrimSpace(p.cfg.Endpoint) == "" {
		if draining {
			return clearDraining(nil)
		}
		return nil
	}
	victims, known := p.residentUnloadSet(ctx, unload)
	if !known || len(victims) == 0 {
		if draining {
			return clearDraining(nil)
		}
		return nil
	}
	names := seatdrain.Names(ctx, nil, p.cfg.Endpoint, victims)
	reg, err := gpuactivity.Open(p.cfg.GPULockPath, p.cfg.StateDir)
	if err != nil {
		log.Printf("media admission: lease epoch %d: the run registry is not readable (%v): active runs and transcriptions on models this lease unloads are not waited for", lease.Epoch(), err)
		return clearDraining(names)
	}
	effWait := wait
	if effWait <= 0 {
		effWait = p.gpuWait()
	}
	deadline := start.Add(effWait)
	if floor := time.Now().Add(mediaCallsFloor); floor.After(deadline) {
		deadline = floor
	}
	say := func(line string) { log.Printf("media admission: lease epoch %d: %s", lease.Epoch(), line) }

	// If no resident model existed when Acquire started waiting, one may have loaded and
	// started an active multi-step run before the lease was granted. Briefly stamp Draining=true
	// so its remaining steps are not fenced while Stage 1 drains it.
	if !draining {
		nameSet := make(map[string]bool, len(names)+len(victims))
		for _, n := range names {
			nameSet[strings.ToLower(strings.TrimSpace(n))] = true
		}
		for _, v := range victims {
			nameSet[strings.ToLower(strings.TrimSpace(v))] = true
		}
		for _, r := range reg.List(time.Now()) {
			if seatdrain.ActiveRuns(r) && nameSet[strings.ToLower(strings.TrimSpace(r.Seat))] {
				if rerr := lease.Restamp(func(m *gpulease.Meta) {
					m.Draining = true
					m.Clearing = names
				}); rerr == nil {
					draining = true
				}
				break
			}
		}
	}

	// Stage 1 (Draining=true): wait for active multi-step runs and admitted vision calls to finish.
	if draining {
		if err := seatdrain.Wait(ctx, seatdrain.Spec{
			Endpoint: p.cfg.Endpoint, Models: victims, Registry: reg,
			Counts: seatdrain.ActiveRuns, Deadline: deadline, Every: mediaCallsPoll, Say: say,
		}); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return &errGPUBusy{detail: "the cards are free, but " + err.Error()}
		}
	}

	// Stage 2 (Draining=false, Clearing=names): raise the full fence, then drain on-engine calls.
	if err := clearDraining(names); err != nil {
		return err
	}
	err = seatdrain.Wait(ctx, seatdrain.Spec{
		Endpoint: p.cfg.Endpoint, Models: victims, Registry: reg,
		Counts: seatdrain.OnEngine, Deadline: deadline, Every: mediaCallsPoll, Say: say,
	})
	switch {
	case err == nil:
		return nil
	case ctx.Err() != nil:
		return ctx.Err()
	}
	return &errGPUBusy{detail: "the cards are free, but " + err.Error()}
}
