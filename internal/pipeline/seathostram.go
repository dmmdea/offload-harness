package pipeline

// The host-RAM gate on a contract's cold load of the agent seat (2026-11-10).
//
// A lease release that would warm the seat back has asked the host first since B-56 (gpu_drain.go hostRAMWarmCheck): the
// seat's footprint (agent_seat_host_ram_gib), plus what the live leases have yet to load, must fit, and no lane that declared
// host RAM may be live. A contract that found the seat cold never asked: its warm-up (D-64) loaded the seat whatever the host
// read, and the warm-back's own refusal said so ("the seat loads on its next request"). On the 3-card reference box, with about
// 80 GiB already committed by the desktop and its sessions, one contract's cold load of the vLLM seat took the commit charge to
// 152.0 of 153.8 GiB; the page file had grown 7 GiB to make room. That was read then as a box "1.8 GiB from refusing
// allocations". It was not: the file was growing as designed and had some 90 GiB still to grow (gpuprobe/commitceiling.go). The
// gate stands for the two things that are real: the seat's touched set against the available memory, and its commit against the
// ceiling the commit limit can reach.
//
// Both contract doors (runAgentTask and the MCP agent_run door) now put the warm-back's rule to a load they would START, before
// they start it, and defer as re-placeable when it does not fit, so the delegator places the contract on another node instead.
// A load already in flight (someone else's request started it) is not this contract's to refuse, and a seat that is already
// loaded costs nothing. A node that states no footprint for its seat keeps the old behaviour: the warm-back's fail-closed
// default (hostneed.DefaultSeatHostGiB) is a chosen figure, and refusing every contract on a node that never measured its seat
// would trade a measured hazard for an invented one.
//
// The gate is not one look. Right after another model unloads, the host's memory takes up to about a minute to come back, and a
// contract that arrived in that window was refused for a load that would fit seconds later. The door now settles
// (gpulease.Manager.HostRAMSettle): it re-reads the host every couple of seconds, asks the installed relief (the WSL page-cache
// drop, when the node enables it) on each refusal, and gives up when the host stops giving memory back or the bound is spent.
// The warm-back at a lease release does not wait (gpu_drain.go): the lease it follows is still held while it asks.
// A node that states the seat's commit (agent_seat_host_commit_gib) has it judged against the commit ceiling (the OS commit limit
// with its page files at their maximum), not physical RAM and not the current limit: held to the current limit, the seat was
// refused on every contract of a day on a desktop with 67 GiB of RAM available (commitceiling.go).
//
// A shortage of host memory is a place in line, never a verdict (2026-11-24), like a busy, reserved, fenced or occupied seat. The
// delegator that has a line answers its capacity wait (delegate.awaitCapacity), which re-reads the host and the seat every 3 s and
// takes the seat the instant the host admits, so its door looks once (wait 0). A caller with no line, route=local or a box with no
// remotes or the agent_run door, waits at the door for as long as its admission budget lasts. See SeatColdLoadAdmission.

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"

	"llamaswap-pp-cli/pkg/llamaswap"

	"github.com/dmmdea/offload-harness/internal/config"
	"github.com/dmmdea/offload-harness/internal/gpulease"
	"github.com/dmmdea/offload-harness/internal/gpuprobe"
	"github.com/dmmdea/offload-harness/internal/hostneed"
	"github.com/dmmdea/offload-harness/internal/netguard"
	"github.com/dmmdea/offload-harness/internal/placement"
	"github.com/dmmdea/offload-harness/internal/seatload"
	"github.com/dmmdea/offload-harness/internal/swapclient"
)

// SeatColdLoadAdmission says whether this node's host can take a cold load of its agent seat, waiting for it when it cannot yet.
// why is "" when it can and the refusal when it cannot; waited is the time spent waiting for the host (count it as admission, not
// as the seat's load time); note says so in a line for the admission note when the wait was worth saying. It answers "" for a
// model that is not the config's agent seat, for a node that states no footprint for its seat (agent_seat_host_ram_gib), and when
// m is nil. Two refusals, the warm-back's own (hostRAMWarmCheck) with no lease left out:
//   - a lane that declared host RAM is live: a seat is not loaded while a lane streams, because the lane's own growth is not
//     in any counter yet. Immediate for a caller that waits no longer than a minute: a lane that streams does not end in one;
//   - the admission rule: the seat's footprint, plus what the live leases have yet to load, must leave the headroom of the
//     available RAM and keep the commit charge under its bound (physical RAM less the headroom when the node states no commit,
//     the commit ceiling less the headroom when it does). This one is re-read for up to min(gpulease.HostRAMSettleBound, budget).
//
// wait says who is the line (delegate.LocalOptions.HostRAMWait; the doors pass it through). nil is the gate as it was: the
// settle above, with its no-progress stop. 0 is one look plus the relief trigger: the delegator has a line (its capacity wait
// re-asks every 3 s and takes the seat the instant the host admits) and the door must answer at once so that line can do the
// waiting. A negative wait (delegate.HostRAMWaitAdmission) is a caller with no line, and the door is the line: it re-reads the host
// every tick for as long as budget lasts with no no-progress stop (gpulease.Manager.HostRAMAwait), and a lane that declared host RAM
// is a reason to keep waiting, not an immediate refusal. When the swap pre-flight has already spent the budget, the host gets a
// budget of its own, the admission budget of the config, once. The pre-flight waited on ANOTHER session's swap, and the shortage
// it then met was that swap's own: on the reference 3-card Windows box a contract pinned local spent 300 s of admission behind a
// vision model and then a speech model loading, met the host 2.9 GiB short (needs 36.0 GiB, 41.1 GiB of 127.7 GiB available, 8.0
// GiB headroom), was refused after one look, and four minutes later the host had 66.5 GiB available. A positive wait is the same
// patient wait bounded by it.
func SeatColdLoadAdmission(ctx context.Context, cfg config.Config, m *gpulease.Manager, model string, budget time.Duration, wait *time.Duration) (why string, waited time.Duration, note string) {
	if m == nil || !strings.EqualFold(strings.TrimSpace(model), strings.TrimSpace(cfg.AgentPlannerModel(""))) {
		return "", 0, ""
	}
	// The measured need when the harness has measured loads of this seat (seatmeasure.go), the config's figures as the seed until
	// it has three, and exactly the config's need for a seat it never measured.
	need, _ := SeatNeedFor(cfg)
	if (need.Source != hostneed.SourceSeat && need.Source != hostneed.SourceMeasured) || need.GiB <= 0 {
		return "", 0, ""
	}
	lane := func() string {
		for _, l := range m.Leases() {
			if l.DeclaresHostRAM() {
				return fmt.Sprintf("a lane that declared %.1f GiB of host RAM is live (%s lease epoch %d), and a seat is not loaded while a lane streams", max(l.HostRAMGiB, l.HostRAMCommitGiB), l.Class, l.Epoch)
			}
		}
		return ""
	}
	patient := wait != nil && *wait != 0
	if !patient {
		if why := lane(); why != "" {
			return why, 0, ""
		}
	}
	load := need.HostLoad()
	// On a composite box where a mutually-exclusive sibling layer's agent seat
	// (e.g. a warm single-card fallback seat) is still holding host RAM in
	// llama-swap, an explicit scale-up or window-overflow cold load of the home
	// seat cannot pass host RAM admission until that idle sibling is unloaded
	// (llama-swap would evict it on the first request anyway, after admission).
	// Only unload when host RAM is actually short, no streaming lane is live,
	// the sibling shares cards with the target seat, and it has zero in-flight
	// requests. Never call bulk /unload.
	if cfg.Composite() && strings.TrimSpace(cfg.Endpoint) != "" && lane() == "" {
		if pre := m.HostRAMCheckLoad(load); !pre.OK {
			evictIdleOverlappingSiblingAgentSeats(ctx, cfg, model)
		}
	}
	var chk gpuprobe.HostRAMCheck
	var laneWhy, ownBudget string
	switch {
	case patient:
		bound := budget
		if *wait > 0 {
			bound = *wait
		} else if budget < admissionPoll {
			// The pre-flight left less than one poll of the admission budget (it ends a poll early: awaitSeatAdmissionLoad).
			bound = admissionBudget(cfg.AgentAdmissionWaitSec)
			ownBudget = fmt.Sprintf("the swap pre-flight had spent the admission budget, so the host got a budget of its own, %s", bound.Round(time.Second))
		}
		// A live lane reads as a refusal with no shortfall: the relief has nothing to free for it, and the wait goes on.
		chk, waited = m.HostRAMAwait(ctx, bound, func() gpuprobe.HostRAMCheck {
			laneWhy = lane()
			if laneWhy != "" {
				return gpuprobe.HostRAMCheck{Why: laneWhy}
			}
			return m.HostRAMCheckLoad(load)
		})
	case wait != nil:
		chk, waited = m.HostRAMSettle(ctx, 0, func() gpuprobe.HostRAMCheck { return m.HostRAMCheckLoad(load) })
	default:
		chk, waited = m.HostRAMSettle(ctx, min(gpulease.HostRAMSettleBound, budget), func() gpuprobe.HostRAMCheck { return m.HostRAMCheckLoad(load) })
	}
	if chk.OK {
		// A lane granted while the gate waited is judged like one that was live when it started.
		if waited > 0 && !patient {
			if why := lane(); why != "" {
				return why, waited, ""
			}
		}
		if waited >= time.Second {
			note = fmt.Sprintf("waited %s for host RAM before the seat's cold load", waited.Round(time.Second))
			if ownBudget != "" {
				note += " (" + ownBudget + ")"
			}
		}
		return "", waited, note
	}
	if laneWhy != "" {
		why = laneWhy
	} else {
		why = need.SeatRefusal(chk.Why)
	}
	if waited >= time.Second {
		why += fmt.Sprintf(" (after %s waiting for the host to give memory back", waited.Round(time.Second))
		if ownBudget != "" {
			why += "; " + ownBudget
		}
		why += ")"
	}
	return why, waited, ""
}

// SeatColdLoadHostRAMBlocked is a pure, non-blocking read-only check for /fleet/health:
// reports whether this node's host RAM / commit ceiling currently CANNOT admit a cold load
// of its configured agent seat. Returns (false, "") when no seat footprint is known or when
// the lease manager cannot be opened (fail-open, matching SeatColdLoadAdmissionFor).
func SeatColdLoadHostRAMBlocked(cfg config.Config) (bool, string) {
	need, _ := SeatNeedFor(cfg)
	if (need.Source != hostneed.SourceSeat && need.Source != hostneed.SourceMeasured) || need.GiB <= 0 {
		return false, ""
	}
	m, err := gpulease.OpenAt(cfg.GPULockPath, cfg.StateDir)
	if err != nil {
		return false, ""
	}
	// On a composite box where a card-scoped lease holds the home agent seat's
	// cards (e.g. a 2-card media render on GPUs 1 & 3) while an active fallback
	// agent layer has unheld cards (e.g. single on GPU 0), contracts fall back to
	// that layer instead of cold-loading the home seat. Judge host RAM against
	// that fallback seat's declared HostRAMGiB (if any) rather than marking the
	// entire node host_ram_blocked for the home seat or the other cards' render.
	if fb, ok := placement.UnheldFallbackAgentSeat(cfg, m.Inspect()); ok {
		if fb.Seat.HostRAMGiB <= 0 {
			return false, ""
		}
		chk := m.HostRAMCheckLoad(gpuprobe.HostLoad{TouchGiB: fb.Seat.HostRAMGiB, CommitGiB: fb.Seat.HostRAMGiB})
		if chk.OK || chk.Unreadable {
			return false, ""
		}
		return true, fmt.Sprintf("host RAM: fallback seat %s needs %.1f GiB (%s)", fb.Seat.Model, fb.Seat.HostRAMGiB, chk.Why)
	}
	for _, l := range m.Leases() {
		if l.DeclaresHostRAM() {
			return true, fmt.Sprintf("a lane that declared %.1f GiB of host RAM is live (%s lease epoch %d)", max(l.HostRAMGiB, l.HostRAMCommitGiB), l.Class, l.Epoch)
		}
	}
	chk := m.HostRAMCheckLoad(need.HostLoad())
	if chk.OK {
		return false, ""
	}
	return true, need.SeatRefusal(chk.Why)
}

// SeatColdLoadAdmissionFor is SeatColdLoadAdmission with the lease manager this config names (the state root and lease path it
// configures). A manager that cannot be opened refuses nothing: the gate is a guard on top of the load that always ran, and
// an unreadable lease directory is not evidence the host is short.
func SeatColdLoadAdmissionFor(ctx context.Context, cfg config.Config, model string, budget time.Duration, wait *time.Duration) (why string, waited time.Duration, note string) {
	m, err := gpulease.OpenAt(cfg.GPULockPath, cfg.StateDir)
	if err != nil {
		return "", 0, ""
	}
	return SeatColdLoadAdmission(ctx, cfg, m, model, budget, wait)
}

// AwaitSeatAdmissionState is AwaitSeatAdmission that also reports what the pre-flight saw of the seat itself: when it first
// saw the seat loading (zero = never), whether the seat read ready at the end, and whether the last reading established that
// the seat has no row in /running under any of its names (absent). A door asks it so that it can tell a load it would START
// (absent, none seen) from one already in flight, a seat already loaded, and a seat whose state could not be told. Only the
// first is put to SeatColdLoadAdmission: the names a seat is bound by (an alias) and listed by (its canonical id) differ on
// every box that binds seats by alias, and "not seen ready" refused loaded seats there.
func AwaitSeatAdmissionState(ctx context.Context, endpoint, seat string, budget time.Duration) (waited time.Duration, note string, loadSeen time.Time, ready, absent bool) {
	return awaitSeatAdmissionLoad(ctx, endpoint, seat, budget)
}

// evictIdleOverlappingSiblingAgentSeats unloads any idle declared RoleAgent
// seat in cfg.Layers that shares at least one GPU device with targetModel so
// its host RAM is released before SeatColdLoadAdmission settles. Only touches
// seats confirmed loaded with 0 in-flight requests via llama-swap's per-model
// unload endpoint (never bulk /unload).
func evictIdleOverlappingSiblingAgentSeats(ctx context.Context, cfg config.Config, targetModel string) {
	target := strings.TrimSpace(targetModel)
	if !cfg.Composite() || strings.TrimSpace(cfg.Endpoint) == "" || target == "" {
		return
	}
	targetPins := map[string]bool{}
	for _, l := range cfg.Layers {
		for _, s := range l.Seats {
			if strings.EqualFold(strings.TrimSpace(s.Model), target) {
				for _, d := range s.DeviceList() {
					targetPins[d] = true
				}
			}
		}
	}
	if len(targetPins) == 0 {
		return
	}
	seen := map[string]bool{}
	var siblings []string
	for _, l := range cfg.Layers {
		for _, s := range l.Seats {
			if s.Role != placement.RoleAgent {
				continue
			}
			m := strings.TrimSpace(s.Model)
			if m == "" || strings.EqualFold(m, target) {
				continue
			}
			key := strings.ToLower(m)
			if seen[key] {
				continue
			}
			overlaps := false
			for _, d := range s.DeviceList() {
				if targetPins[d] {
					overlaps = true
					break
				}
			}
			if !overlaps {
				continue
			}
			seen[key] = true
			siblings = append(siblings, m)
		}
	}
	if len(siblings) == 0 {
		return
	}
	httpClient := &http.Client{Timeout: 4 * time.Second, Transport: netguard.SafeTransport(nil)}
	for _, sib := range siblings {
		probeCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
		rd, err := seatload.Inflight(probeCtx, httpClient, cfg.Endpoint, sib)
		cancel()
		if err != nil || rd.Ambiguous || !rd.Loaded || rd.Inflight > 0 {
			continue
		}
		ls, err := swapclient.NewGuarded(cfg.Endpoint, 15*time.Second)
		if err != nil {
			continue
		}
		unloadCtx, ucancel := context.WithTimeout(ctx, 15*time.Second)
		_, uerr := ls.Unload(unloadCtx, sib, &llamaswap.UnloadOpts{})
		ucancel()
		if uerr != nil {
			log.Printf("agent task: could not unload idle overlapping sibling seat %s before cold-loading %s: %v", sib, target, uerr)
		} else {
			log.Printf("agent task: unloaded idle overlapping sibling layer seat %s before cold-loading %s to free host RAM", sib, target)
		}
	}
}
