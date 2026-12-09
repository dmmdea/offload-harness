// occupied_seat_test.go: an agent seat that is NOT loaded is idle only while
// loading it would push nothing off the cards. On the reference box the
// three-card vLLM seat is opencode's model and shares the agent seat's cards
// and llama-swap set, so a contract dealt to the "idle" agent seat there made
// llama-swap unload the operator's session (2026-10-06). probeLocalBusy now
// asks the seat guard (internal/seatguard, the reading the cascade already
// uses) and reads that box as busy, naming the seat a load would evict; the
// deal then prefers a remote with room exactly as it does for a busy seat.

package delegate

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dmmdea/offload-harness/internal/config"
	"github.com/dmmdea/offload-harness/internal/core"
)

// occupiedMatrix is the reference box's routing in miniature: the agent seat
// (local-seat, bound as agent-pool) and opencode's seat in ONE mutually
// exclusive set, so loading either unloads the other.
const occupiedMatrix = `
models:
  local-seat:
    aliases: [agent-pool]
  opencode-seat: {}
matrix:
  vars:
    a: local-seat
    o: opencode-seat
  sets:
    interactive: "(a | o)"
`

// occupiedSwap is a llama-swap stand-in whose /running lists `running` (none
// when empty) and whose roster resolves agent-pool to local-seat, so the
// probe reads the agent seat as NOT loaded without any ambiguity.
func occupiedSwap(t *testing.T, running string) string {
	t.Helper()
	return occupiedSwapRoster(t, running, true)
}

// occupiedSwapRoster is occupiedSwap with the roster (/v1/models) answering 503
// when rosterOK is false: the probe then cannot resolve agent-pool, the case the
// seat guard must still answer from the serving config.
func occupiedSwapRoster(t *testing.T, running string, rosterOK bool) string {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/running", func(w http.ResponseWriter, r *http.Request) {
		if running == "" {
			_, _ = w.Write([]byte(`{"running":[]}`))
			return
		}
		_, _ = w.Write([]byte(`{"running":[{"model":"` + running + `","state":"ready","proxy":"http://` + r.Host + `/direct/` + running + `"}]}`))
	})
	mux.HandleFunc("/v1/models", func(w http.ResponseWriter, r *http.Request) {
		if !rosterOK {
			http.Error(w, "roster unavailable", http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte(`{"object":"list","data":[` +
			`{"id":"local-seat","object":"model","meta":{"llamaswap":{"aliases":["agent-pool"]}}},` +
			`{"id":"opencode-seat","object":"model"}]}`))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv.URL
}

// occupiedCfg is testCfg on a box whose agent seat is agent-pool, which declares
// both seats as vLLM seats and serves occupiedMatrix.
func occupiedCfg(t *testing.T, endpoint string) config.Config {
	t.Helper()
	cfg := testCfg(t)
	cfg.Endpoint = endpoint
	cfg.AgentModel = "agent-pool"
	cfg.VLLMSeats = []string{"local-seat", "opencode-seat"}
	path := filepath.Join(t.TempDir(), "llama-swap.yaml")
	if err := os.WriteFile(path, []byte(occupiedMatrix), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg.ServingConfigPath = path
	return cfg
}

func TestProbeLocalBusyReadsAnotherLoadedVLLMSeatAsOccupied(t *testing.T) {
	ctx := context.Background()

	rd := (&runner{cfg: occupiedCfg(t, occupiedSwap(t, "opencode-seat"))}).probeLocalBusy(ctx)
	if !rd.busy || rd.occupiedBy != "opencode-seat" || rd.inflight != 0 || rd.unknown {
		t.Fatalf("opencode's seat holds the cards and loading agent-pool would unload it: want busy, occupiedBy opencode-seat; got %+v", rd)
	}
	if why := rd.why(); !strings.Contains(why, "would evict the loaded vLLM seat opencode-seat") {
		t.Fatalf("why() = %q, must name the seat a load would evict", why)
	}

	// Control arms: each must read exactly as before this change (idle, nothing named).
	for name, cfg := range map[string]config.Config{
		"nothing loaded": occupiedCfg(t, occupiedSwap(t, "")),
		"guard off": func() config.Config {
			c := occupiedCfg(t, occupiedSwap(t, "opencode-seat"))
			off := false
			c.CascadeSeatGuard = &off
			return c
		}(),
		"occupant is not a declared vLLM seat": func() config.Config {
			c := occupiedCfg(t, occupiedSwap(t, "opencode-seat"))
			c.VLLMSeats = []string{"local-seat"}
			return c
		}(),
	} {
		got := (&runner{cfg: cfg}).probeLocalBusy(ctx)
		if got.busy || got.occupiedBy != "" {
			t.Errorf("%s: want the idle reading, got %+v", name, got)
		}
		if got.why() != "local seat busy: 0 in flight" {
			t.Errorf("%s: why() = %q, the busy wording must not change for an unoccupied seat", name, got.why())
		}
	}
}

// TestRunAutoDealsAwayFromAnOccupiedLocalSeat is the operator's case through Run:
// route=auto (agent_delegate's default) with opencode's seat loaded and one
// eligible remote runs NOTHING local, and the reason names the seat it spared.
func TestRunAutoDealsAwayFromAnOccupiedLocalSeat(t *testing.T) {
	compressPolls(t, 10*time.Millisecond, 2*time.Second)
	node, url := eligibleNode(t, "node-a", "zorblax from A")
	cfg := occupiedCfg(t, occupiedSwap(t, "opencode-seat"))
	var localCalls atomic.Int64
	results, sum, err := Run(context.Background(), cfg, passingLocal(&localCalls), contracts(1), "auto", []string{url})
	if err != nil {
		t.Fatal(err)
	}
	if sum.Succeeded != 1 || localCalls.Load() != 0 || node.dispatches.Load() != 1 {
		t.Fatalf("summary=%+v local=%d remote=%d: the contract must run on the remote, never load the agent seat over opencode's", sum, localCalls.Load(), node.dispatches.Load())
	}
	if r := results[0].PlacementReason; !strings.Contains(r, "would evict the loaded vLLM seat opencode-seat") {
		t.Fatalf("placement reason %q must say the local seat was occupied and by what", r)
	}

	// Control: the same box with nothing loaded keeps the idle-local deal.
	node2, url2 := eligibleNode(t, "node-b", "must not be used")
	var localCalls2 atomic.Int64
	_, sum2, err := Run(context.Background(), occupiedCfg(t, occupiedSwap(t, "")), passingLocal(&localCalls2), contracts(1), "auto", []string{url2})
	if err != nil {
		t.Fatal(err)
	}
	if sum2.Succeeded != 1 || localCalls2.Load() != 1 || node2.dispatches.Load() != 0 {
		t.Fatalf("idle box: summary=%+v local=%d remote=%d, want the local seat", sum2, localCalls2.Load(), node2.dispatches.Load())
	}
}

// TestRunSpreadDealsAwayFromAnOccupiedLocalSeat: route=spread skips the local
// rotation slot for the same reason, so two contracts land one per remote.
func TestRunSpreadDealsAwayFromAnOccupiedLocalSeat(t *testing.T) {
	compressPolls(t, 10*time.Millisecond, 2*time.Second)
	nodeA, urlA := eligibleNode(t, "node-a", "zorblax from A")
	nodeB, urlB := eligibleNode(t, "node-b", "zorblax from B")
	cfg := occupiedCfg(t, occupiedSwap(t, "opencode-seat"))
	var localCalls atomic.Int64
	results, sum, err := Run(context.Background(), cfg, passingLocal(&localCalls), contracts(2), "spread", []string{urlA, urlB})
	if err != nil {
		t.Fatal(err)
	}
	if sum.Succeeded != 2 || localCalls.Load() != 0 || nodeA.dispatches.Load() != 1 || nodeB.dispatches.Load() != 1 {
		t.Fatalf("summary=%+v local=%d A=%d B=%d, want 0/1/1", sum, localCalls.Load(), nodeA.dispatches.Load(), nodeB.dispatches.Load())
	}
	for i, pr := range results {
		if !strings.Contains(pr.PlacementReason, "would evict the loaded vLLM seat opencode-seat") {
			t.Errorf("subtask %d: placement reason %q must name the occupant", i, pr.PlacementReason)
		}
	}
}

// TestRunOccupiedWithNoFleetWaitsInLine: with no remote that could take the
// contract, an occupied seat is a place in line (operator 2026-10-06: "wait in
// line"), never the fallback: nothing loads over the occupant. With the wait off
// the place in line ends at once, naming the occupant.
func TestRunOccupiedWithNoFleetWaitsInLine(t *testing.T) {
	compressPolls(t, 10*time.Millisecond, 2*time.Second)
	for _, route := range []string{"auto", "spread"} {
		t.Run(route, func(t *testing.T) {
			cfg := occupiedCfg(t, occupiedSwap(t, "opencode-seat"))
			var localCalls atomic.Int64
			results, sum, err := Run(context.Background(), cfg, passingLocal(&localCalls), contracts(1), route, nil)
			if err != nil {
				t.Fatal(err)
			}
			if localCalls.Load() != 0 || sum.Succeeded != 0 {
				t.Fatalf("summary=%+v local=%d: the occupied seat must not be loaded over the occupant", sum, localCalls.Load())
			}
			pr := results[0]
			if all := pr.Err + pr.PlacementReason + pr.Result.Reason; !strings.Contains(all, "would evict the loaded vLLM seat opencode-seat") {
				t.Fatalf("err=%q placement=%q reason=%q: the outcome must name the occupant", pr.Err, pr.PlacementReason, pr.Result.Reason)
			}
		})
	}
}

// TestRunOneOccupiedWithNoFleetTakesTheSeatOnceTheOccupantLeaves: the per-subtask
// placement with no remote waits in line, and the wait runs the subtask on the
// local seat the moment the occupant leaves.
func TestRunOneOccupiedWithNoFleetTakesTheSeatOnceTheOccupantLeaves(t *testing.T) {
	compressPolls(t, 5*time.Millisecond, time.Second)
	compressWait(t, 10*time.Millisecond, 20*time.Millisecond)
	cfg := testCfg(t)
	cfg.AgentPlacementWaitSec = 10
	var occupied atomic.Bool
	occupied.Store(true)
	var localCalls atomic.Int64
	local := func(ctx context.Context, c core.AgentContract, o LocalOptions) (core.AgentWireResult, error) {
		if occupied.Load() {
			t.Error("the local seat ran while it was occupied")
		}
		return passingLocal(&localCalls)(ctx, c, o)
	}
	pr := occupiedRunnerLeavingAfter(t, cfg, local, nil, &occupied, 3).runOne(context.Background(), 0, remoteContract())
	if localCalls.Load() != 1 || pr.Result.Deferred {
		t.Fatalf("local=%d err=%q result=%+v: once the occupant left, the waiting subtask must run local", localCalls.Load(), pr.Err, pr.Result)
	}
}

// TestRunOneAutoTreatsAnOccupiedSeatAsBusy covers the per-subtask placement
// (attempt's route=auto read, cached on the runner) beside the joint deal: an
// occupied reading with nothing in flight is busy there too.
func TestRunOneAutoTreatsAnOccupiedSeatAsBusy(t *testing.T) {
	remote, url := eligibleNode(t, "node-a", "remote answered")
	cfg := testCfg(t)
	var localCalls atomic.Int64
	r := &runner{
		cfg: cfg, local: passingLocal(&localCalls), route: "auto", remotes: []string{url},
		intent: openIntentLedger(cfg),
		localBusyProbe: func(context.Context) busyReading {
			return busyReading{busy: true, occupiedBy: "opencode-seat", note: "local seat not loaded; would evict"}
		},
	}
	pr := r.runOne(context.Background(), 0, remoteContract())
	if localCalls.Load() != 0 || remote.dispatches.Load() != 1 || pr.Node != "node-a" {
		t.Fatalf("local=%d remote=%d node=%q: an occupied seat must send the subtask to the remote", localCalls.Load(), remote.dispatches.Load(), pr.Node)
	}
	if !strings.Contains(pr.PlacementReason, "would evict the loaded vLLM seat opencode-seat") {
		t.Fatalf("placement reason %q must name the occupant", pr.PlacementReason)
	}
}

// TestProbeLocalBusyAsksTheGuardWhenTheRosterIsUnreadable: a failed roster read
// used to return "ambiguous" before the guard was asked, so an occupied box
// dealt local. The guard resolves names from the serving config, so it answers.
// And when the agent seat is itself the one running (listed under its id while
// the box binds its alias), the guard names nothing and the reading stays the
// old ambiguous-idle one.
func TestProbeLocalBusyAsksTheGuardWhenTheRosterIsUnreadable(t *testing.T) {
	ctx := context.Background()
	rd := (&runner{cfg: occupiedCfg(t, occupiedSwapRoster(t, "opencode-seat", false))}).probeLocalBusy(ctx)
	if !rd.busy || rd.occupiedBy != "opencode-seat" {
		t.Fatalf("roster unreadable, opencode's seat loaded: want occupied by opencode-seat, got %+v", rd)
	}
	own := (&runner{cfg: occupiedCfg(t, occupiedSwapRoster(t, "local-seat", false))}).probeLocalBusy(ctx)
	if own.busy || own.occupiedBy != "" || !own.unknown {
		t.Fatalf("roster unreadable, the agent seat itself running: want the ambiguous idle reading, got %+v", own)
	}
}

// occupiedRunner is a route=auto runner whose local seat reads occupied while
// *occupied is true, against the given remotes.
func occupiedRunner(t *testing.T, cfg config.Config, local LocalRunner, remotes []string, occupied *atomic.Bool) *runner {
	t.Helper()
	return occupiedRunnerLeavingAfter(t, cfg, local, remotes, occupied, 0)
}

// occupiedRunnerLeavingAfter is occupiedRunner whose occupant leaves once the runner has READ the seat as
// occupied n times (0: it never leaves by itself). The occupant leaves on the runner's own progress, not on a
// timer: a timer set against a placement that a loaded box delayed past it left the seat free before the
// runner ever saw it occupied, and the run took the seat without waiting for anyone (register F66).
func occupiedRunnerLeavingAfter(t *testing.T, cfg config.Config, local LocalRunner, remotes []string, occupied *atomic.Bool, n int64) *runner {
	t.Helper()
	var busyReads atomic.Int64
	return &runner{
		cfg: cfg, local: local, route: "auto", remotes: remotes,
		intent: openIntentLedger(cfg),
		localBusyProbe: func(context.Context) busyReading {
			if occupied.Load() {
				if reads := busyReads.Add(1); n > 0 && reads >= n {
					occupied.Store(false) // the occupant leaves after this reading: the next one finds the seat free
				}
				return busyReading{busy: true, occupiedBy: "opencode-seat", note: "local seat not loaded; would evict"}
			}
			return busyReading{note: "local seat not loaded"}
		},
	}
}

// TestReplacementAfterARefusalLeavesAnOccupiedSeatAlone is the review's repro:
// the deal sends the contract to the remote, the remote refuses (503, a full
// fleet), and the re-placement used to fall back to the local seat, unloading
// the occupant. Now the occupied seat is a place in line, like a fence.
func TestReplacementAfterARefusalLeavesAnOccupiedSeatAlone(t *testing.T) {
	compressPolls(t, 5*time.Millisecond, time.Second)
	_, url := refusingNode(t, "node-full", http.StatusServiceUnavailable, nil)
	var occupied atomic.Bool
	occupied.Store(true)
	cfg := testCfg(t) // capacity wait off: the place in line ends at once as a refused placement
	pr := occupiedRunner(t, cfg, neverLocal(t), []string{url}, &occupied).runOne(context.Background(), 0, remoteContract())
	// neverLocal fails the test if the seat ran. With no wait the subtask ends as a refused
	// placement, and the refusal names the occupant as the reason the local seat was no last resort.
	if !strings.Contains(pr.Err, "placement refused") || !strings.Contains(pr.Err, "would evict the loaded vLLM seat opencode-seat") {
		t.Fatalf("err=%q placement=%q result=%+v: want a refused placement naming the occupant", pr.Err, pr.PlacementReason, pr.Result)
	}
}

// TestCapacityWaitTakesTheLocalSeatOnlyOnceTheOccupantLeaves: with the wait on,
// a refused subtask stands in line; the occupied local seat is no candidate, and
// it becomes one the moment the occupant leaves (its reason says so).
func TestCapacityWaitTakesTheLocalSeatOnlyOnceTheOccupantLeaves(t *testing.T) {
	compressPolls(t, 5*time.Millisecond, time.Second)
	compressWait(t, 10*time.Millisecond, 20*time.Millisecond)
	_, url := refusingNode(t, "node-full", http.StatusServiceUnavailable, nil)
	cfg := testCfg(t)
	cfg.AgentPlacementWaitSec = 10
	var occupied atomic.Bool
	occupied.Store(true)
	var localCalls atomic.Int64
	local := func(ctx context.Context, c core.AgentContract, o LocalOptions) (core.AgentWireResult, error) {
		if occupied.Load() {
			t.Error("the local seat ran while it was occupied")
		}
		return passingLocal(&localCalls)(ctx, c, o)
	}
	pr := occupiedRunnerLeavingAfter(t, cfg, local, []string{url}, &occupied, 3).runOne(context.Background(), 0, remoteContract())
	if localCalls.Load() != 1 || pr.Result.Deferred {
		t.Fatalf("local=%d result=%+v: once the occupant left, the waiting subtask must run local", localCalls.Load(), pr.Result)
	}
	if !strings.Contains(pr.PlacementReason, "occupied by the vLLM seat opencode-seat, which left after") {
		t.Fatalf("placement reason %q must say the seat was occupied and the occupant left", pr.PlacementReason)
	}
}

// TestRetryNoteNamesTheOccupant: the verification retry's seat check reports an
// occupied local seat by name, not as an anonymous busy seat.
func TestRetryNoteNamesTheOccupant(t *testing.T) {
	var occupied atomic.Bool
	occupied.Store(true)
	r := occupiedRunner(t, testCfg(t), neverLocal(t), nil, &occupied)
	busy, note := r.retrySeatBusy(context.Background(), placement{})
	if !busy || !strings.Contains(note, "would evict the loaded vLLM seat opencode-seat") {
		t.Fatalf("retrySeatBusy = %v, %q: want busy, naming the occupant", busy, note)
	}
}

const compositeOccupiedMatrix = `
models:
  triple-seat: {}
  pair-seat: {}
  single-seat: {}
  optin-seat: {}
  opencode-seat: {}
  ocr-seat: {}
matrix:
  vars:
    t: triple-seat
    p: pair-seat
    s: single-seat
    i: optin-seat
    o: opencode-seat
    c: ocr-seat
  sets:
    interactive: "(t | p | s | i | o | c)"
`

func compositeSwap(t *testing.T, running string, starting bool, inflight int) string {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/running", func(w http.ResponseWriter, r *http.Request) {
		if running == "" {
			_, _ = w.Write([]byte(`{"running":[]}`))
			return
		}
		state := "ready"
		if starting {
			state = "starting"
		}
		_, _ = w.Write([]byte(`{"running":[{"model":"` + running + `","state":"` + state + `","proxy":"http://` + r.Host + `/direct/` + running + `"}]}`))
	})
	mux.HandleFunc("/v1/models", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"object":"list","data":[` +
			`{"id":"triple-seat","object":"model"},` +
			`{"id":"pair-seat","object":"model"},` +
			`{"id":"single-seat","object":"model"},` +
			`{"id":"optin-seat","object":"model"},` +
			`{"id":"opencode-seat","object":"model"},` +
			`{"id":"ocr-seat","object":"model"}]}`))
	})
	mux.HandleFunc("/direct/", func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/metrics") {
			http.NotFound(w, r)
			return
		}
		fmt.Fprintf(w, "vllm:num_requests_running{engine=\"0\"} %d\nvllm:num_requests_waiting{engine=\"0\"} 0.0\n", inflight)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv.URL
}

func compositeOccupiedCfg(t *testing.T, endpoint string) config.Config {
	t.Helper()
	cfg := testCfg(t)
	cfg.Endpoint = endpoint
	cfg.AgentModel = "triple-seat"
	cfg.VisionModel = "triple-seat"
	cfg.FleetMaxConcurrentJobs = 4
	cfg.StrataSeats = []string{"triple-seat", "pair-seat", "single-seat", "optin-seat"}
	cfg.VLLMSeats = []string{"opencode-seat"}
	cfg.Layers = []config.LayerSpec{
		{
			Name: "triple", Tier: "composite-3x",
			Seats: []config.LayerSeat{
				{Role: "agent", Model: "triple-seat", Device: "0,1,2", CtxTokens: 131072, MaxInflight: 3},
				{Role: "vision", Model: "triple-seat", Device: "0,1,2", CtxTokens: 131072},
			},
		},
		{
			Name: "pair", Tier: "composite-2x",
			Seats: []config.LayerSeat{
				{Role: "agent", Model: "pair-seat", Device: "0,1", CtxTokens: 131072, MaxInflight: 2},
				{Role: "vision", Model: "pair-seat", Device: "0,1", CtxTokens: 131072},
			},
		},
		{
			Name: "single", Tier: "composite-1x",
			Seats: []config.LayerSeat{
				{Role: "agent", Model: "single-seat", Device: "0", CtxTokens: 65536, MaxInflight: 1},
				{Role: "vision", Model: "single-seat", Device: "0", CtxTokens: 65536},
			},
		},
		{
			Name: "alt", Tier: "composite-optin", OptIn: true,
			Seats: []config.LayerSeat{
				{Role: "agent", Model: "optin-seat", Device: "0", CtxTokens: 65536, MaxInflight: 1},
				{Role: "vision", Model: "optin-seat", Device: "0", CtxTokens: 65536},
			},
		},
	}
	path := filepath.Join(t.TempDir(), "llama-swap.yaml")
	if err := os.WriteFile(path, []byte(compositeOccupiedMatrix), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg.ServingConfigPath = path
	return cfg
}

// TestCompositeProbeLocalBusyReusesWarmSiblingAndProtectsOthers pins the
// composite-node local busy probe: a warm active sibling layer (pair or single)
// is probed directly for its own load instead of triggering an occupied lockout,
// while a saturated sibling, external seat (opencode), or opt-in layer seat
// remains protected.
func TestCompositeProbeLocalBusyReusesWarmSiblingAndProtectsOthers(t *testing.T) {
	ctx := context.Background()

	// Warm idle pair sibling: probe reads idle (no occupiedBy lockout).
	idleR := &runner{cfg: compositeOccupiedCfg(t, compositeSwap(t, "pair-seat", false, 0))}
	idleRd := idleR.probeLocalBusy(ctx)
	if idleRd.busy || idleRd.occupiedBy != "" || idleRd.inflight != 0 || idleRd.unknown {
		t.Fatalf("warm idle pair sibling: want idle reading, got %+v", idleRd)
	}
	if idleR.noFreeSlot(idleRd) {
		t.Fatalf("warm idle pair sibling: noFreeSlot must be false, got true (%+v)", idleRd)
	}

	// Warm active unsaturated pair sibling (1/2 in flight): reports 1 in flight,
	// not occupied, and still has a free slot.
	unsatR := &runner{cfg: compositeOccupiedCfg(t, compositeSwap(t, "pair-seat", false, 1))}
	unsatRd := unsatR.probeLocalBusy(ctx)
	if !unsatRd.busy || unsatRd.inflight != 1 || unsatRd.occupiedBy != "" || unsatRd.loading {
		t.Fatalf("warm unsaturated pair sibling (1/2): want busy=true inflight=1 occupiedBy='', got %+v", unsatRd)
	}
	if unsatR.noFreeSlot(unsatRd) {
		t.Fatalf("warm unsaturated pair sibling (1/2, cap 4): noFreeSlot must be false, got true (%+v)", unsatRd)
	}

	// Warm saturated pair sibling (2/2 in flight, MaxInflight=2): warmFallback
	// would skip it and try to load triple, so probe keeps occupiedBy protection.
	satR := &runner{cfg: compositeOccupiedCfg(t, compositeSwap(t, "pair-seat", false, 2))}
	satRd := satR.probeLocalBusy(ctx)
	if !satRd.busy || satRd.inflight != 2 || satRd.occupiedBy != "pair-seat" {
		t.Fatalf("warm saturated pair sibling (2/2): want busy=true inflight=2 occupiedBy=pair-seat, got %+v", satRd)
	}
	if !satR.noFreeSlot(satRd) {
		t.Fatalf("warm saturated pair sibling: noFreeSlot must be true (%+v)", satRd)
	}

	// Warm starting sibling: reads loading=true (no occupiedBy, still busy).
	loadR := &runner{cfg: compositeOccupiedCfg(t, compositeSwap(t, "pair-seat", true, 0))}
	loadRd := loadR.probeLocalBusy(ctx)
	if !loadRd.busy || !loadRd.loading || loadRd.occupiedBy != "" {
		t.Fatalf("starting pair sibling: want busy=true loading=true occupiedBy='', got %+v", loadRd)
	}
	if !loadR.noFreeSlot(loadRd) {
		t.Fatalf("starting pair sibling: noFreeSlot must be true (%+v)", loadRd)
	}

	// External opencode seat and opt-in layer seat stay protected as occupiedBy.
	for _, seat := range []string{"opencode-seat", "optin-seat"} {
		r := &runner{cfg: compositeOccupiedCfg(t, compositeSwap(t, seat, false, 0))}
		rd := r.probeLocalBusy(ctx)
		if !rd.busy || rd.occupiedBy != seat {
			t.Fatalf("non-reusable seat %s: want busy=true occupiedBy=%s, got %+v", seat, seat, rd)
		}
	}
}

// TestCompositeRunAutoReusesWarmSiblingLocally verifies the end-to-end auto
// route deal on a composite box: an idle warm pair sibling runs locally instead
// of spilling to a remote with "local seat occupied", while a saturated single
// sibling or an external opencode seat still spills cleanly to the idle remote.
func TestCompositeRunAutoReusesWarmSiblingLocally(t *testing.T) {
	compressPolls(t, 10*time.Millisecond, 2*time.Second)

	// 1. Warm idle pair sibling -> runs locally (0 remote dispatches).
	remote1, url1 := eligibleNode(t, "node-a", "must not spill")
	cfg1 := compositeOccupiedCfg(t, compositeSwap(t, "pair-seat", false, 0))
	var local1 atomic.Int64
	_, sum1, err := Run(context.Background(), cfg1, passingLocal(&local1), contracts(1), "auto", []string{url1})
	if err != nil {
		t.Fatal(err)
	}
	if sum1.Succeeded != 1 || local1.Load() != 1 || remote1.dispatches.Load() != 0 {
		t.Fatalf("warm idle pair sibling: summary=%+v local=%d remote=%d, want local=1 remote=0", sum1, local1.Load(), remote1.dispatches.Load())
	}

	// 2. Warm saturated single sibling (1/1 in flight, even with cap 4) -> spills to idle remote.
	remote2, url2 := eligibleNode(t, "node-b", "zorblax from B")
	cfg2 := compositeOccupiedCfg(t, compositeSwap(t, "single-seat", false, 1))
	var local2 atomic.Int64
	_, sum2, err := Run(context.Background(), cfg2, passingLocal(&local2), contracts(1), "auto", []string{url2})
	if err != nil {
		t.Fatal(err)
	}
	if sum2.Succeeded != 1 || local2.Load() != 0 || remote2.dispatches.Load() != 1 {
		t.Fatalf("warm saturated single sibling: summary=%+v local=%d remote=%d, want local=0 remote=1", sum2, local2.Load(), remote2.dispatches.Load())
	}

	// 3. External opencode seat -> still protected and spills to idle remote.
	remote3, url3 := eligibleNode(t, "node-c", "zorblax from C")
	cfg3 := compositeOccupiedCfg(t, compositeSwap(t, "opencode-seat", false, 0))
	var local3 atomic.Int64
	res3, sum3, err := Run(context.Background(), cfg3, passingLocal(&local3), contracts(1), "auto", []string{url3})
	if err != nil {
		t.Fatal(err)
	}
	if sum3.Succeeded != 1 || local3.Load() != 0 || remote3.dispatches.Load() != 1 {
		t.Fatalf("external opencode seat: summary=%+v local=%d remote=%d, want local=0 remote=1", sum3, local3.Load(), remote3.dispatches.Load())
	}
	if !strings.Contains(res3[0].PlacementReason, "would evict the loaded vLLM seat opencode-seat") {
		t.Fatalf("external opencode seat: placement reason %q must name opencode-seat", res3[0].PlacementReason)
	}
}

// TestCompositeLocalSeatBusyVisionReusesWarmSibling pins the vision lane's
// LocalSeatBusy reading on a composite box: warm sibling RoleVision seats are
// probed directly (idle -> Busy=false, 1 in flight -> "1 in flight", starting
// -> loading), while external seats, opt-in layers, and a dedicated ocr_model
// stay protected against eviction.
func TestCompositeLocalSeatBusyVisionReusesWarmSibling(t *testing.T) {
	ctx := context.Background()

	if got := LocalSeatBusy(ctx, compositeOccupiedCfg(t, compositeSwap(t, "pair-seat", false, 0)), "triple-seat", "vision seat"); got.Busy || got.Why != "" {
		t.Fatalf("warm idle vision sibling: got %+v, want idle", got)
	}
	if got := LocalSeatBusy(ctx, compositeOccupiedCfg(t, compositeSwap(t, "pair-seat", false, 1)), "triple-seat", "vision seat"); !got.Busy || got.Why != "1 in flight" {
		t.Fatalf("warm busy vision sibling: got %+v, want busy 1 in flight", got)
	}
	if got := LocalSeatBusy(ctx, compositeOccupiedCfg(t, compositeSwap(t, "pair-seat", true, 0)), "triple-seat", "vision seat"); !got.Busy || got.Why != "a load or unload is in progress" {
		t.Fatalf("starting vision sibling: got %+v, want busy loading", got)
	}
	for _, seat := range []string{"opencode-seat", "optin-seat"} {
		got := LocalSeatBusy(ctx, compositeOccupiedCfg(t, compositeSwap(t, seat, false, 0)), "triple-seat", "vision seat")
		if !got.Busy || !strings.Contains(got.Why, "loading it would evict the loaded vLLM seat "+seat) {
			t.Fatalf("non-reusable seat %s: got %+v, want eviction warning", seat, got)
		}
	}

	// Dedicated ocr_model distinct from vision_model cannot reuse a RoleVision
	// sibling (pipeline pins OCR to ocr_model), so loading it would evict pair-seat.
	ocrCfg := compositeOccupiedCfg(t, compositeSwap(t, "pair-seat", false, 0))
	ocrCfg.OCRModel = "ocr-seat"
	if got := LocalSeatBusy(ctx, ocrCfg, "ocr-seat", "vision seat"); !got.Busy || !strings.Contains(got.Why, "loading it would evict the loaded vLLM seat pair-seat") {
		t.Fatalf("dedicated ocr_model with warm pair-seat: got %+v, want eviction warning", got)
	}
}
