package delegate

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/dmmdea/offload-harness/internal/config"
	"github.com/dmmdea/offload-harness/internal/gpulease"
	"github.com/dmmdea/offload-harness/internal/gpuprobe"
	"github.com/dmmdea/offload-harness/internal/modelaffinity"
)

func compositeThreeCardTable() []gpuprobe.Card {
	return []gpuprobe.Card{
		{NvidiaIndex: 0, UUID: "GPU-aaaa0000-0000-0000-0000-000000000000", Name: "Card 0", VRAMTotalGiB: 15.9, VRAMFreeGiB: 15.5},
		{NvidiaIndex: 1, UUID: "GPU-bbbb0000-0000-0000-0000-000000000000", Name: "Card 1", VRAMTotalGiB: 15.9, VRAMFreeGiB: 15.5},
		{NvidiaIndex: 2, UUID: "GPU-cccc0000-0000-0000-0000-000000000000", Name: "Display", VRAMTotalGiB: 15.9, VRAMFreeGiB: 13.5, Display: true},
		{NvidiaIndex: 3, UUID: "GPU-dddd0000-0000-0000-0000-000000000000", Name: "Card 3", VRAMTotalGiB: 15.9, VRAMFreeGiB: 15.5},
	}
}

func compositeMediaLeaseCfg(t *testing.T, stateDir, endpoint string) config.Config {
	t.Helper()
	cfg := config.Default()
	cfg.StateDir = stateDir
	cfg.Endpoint = endpoint
	cfg.AgentModel = "qwen4-35b-a3b-strata-3card"
	cfg.AgentSeatHostRAMGiB = 36
	cfg.AgentSeatHostCommitGiB = 61
	cfg.GPUCardScopedLeases = true
	cfg.FleetMaxConcurrentJobs = 4
	cfg.StrataSeats = []string{"qwen4-35b-a3b-strata-3card", "qwen4-35b-a3b-strata", "qwen4-35b-a3b-strata-1card"}
	cfg.Layers = []config.LayerSpec{
		{
			Name: "triple", Tier: "blackwell-3x16",
			Seats: []config.LayerSeat{
				{Role: "agent", Model: "qwen4-35b-a3b-strata-3card", Device: "1,0,3", CtxTokens: 262144, MaxInflight: 4, FootprintGiB: 14.2},
			},
		},
		{
			Name: "pair", Tier: "blackwell-2x16",
			Seats: []config.LayerSeat{
				{Role: "agent", Model: "qwen4-35b-a3b-strata", Device: "1,3", CtxTokens: 262144, MaxInflight: 4, FootprintGiB: 14.5},
			},
		},
		{
			Name: "single", Tier: "blackwell-16",
			Seats: []config.LayerSeat{
				{Role: "agent", Model: "qwen4-35b-a3b-strata-1card", Device: "0", CtxTokens: 131072, MaxInflight: 2, FootprintGiB: 13.4},
			},
		},
	}
	return cfg
}

// TestCompositeLocalBusyUsesFreeCardFallbackDuringHostRAMDeclaringMediaLease
// verifies that on a 3-layer composite box where a 2-card media lease holds
// GPUs 1 & 3 and declares host RAM (e.g. 23.1 GiB WDDM commit), GPU 0's unheld
// single-card fallback seat remains usable instead of locking out the node via
// localHostShort. When the lease holds ALL cards (whole-node), localHostShort
// still refuses as before.
func TestCompositeLocalBusyUsesFreeCardFallbackDuringHostRAMDeclaringMediaLease(t *testing.T) {
	cards := compositeThreeCardTable()
	restoreCards := modelaffinity.SetCardTableReader(func(context.Context, string) ([]gpuprobe.Card, string, error) {
		return cards, "", nil
	})
	t.Cleanup(restoreCards)
	restoreMem := gpuprobe.UseHostMemoryReader(func() (gpuprobe.HostMemory, bool) {
		return gpuprobe.HostMemory{PhysicalGiB: 128, AvailableGiB: 84, CommitLimitGiB: 244, CommitUsedGiB: 80}, true
	})
	t.Cleanup(restoreMem)

	root := t.TempDir()
	m, err := gpulease.OpenAt("", root)
	if err != nil {
		t.Fatal(err)
	}
	m.SetCardScoped(true)

	// Acquire card-scoped media lease on GPUs 1 & 3 declaring 23.1 GiB host RAM.
	lease, err := m.TryAcquire(gpulease.ClassMedia, gpulease.Options{
		Reason:           "image-gen batch",
		TTL:              time.Hour,
		Devices:          []string{cards[1].LeaseID(), cards[3].LeaseID()},
		HostRAMGiB:       23.1,
		HostRAMCommitGiB: 23.1,
	})
	if err != nil {
		t.Fatalf("acquire media lease on 1&3: %v", err)
	}
	defer func() { _ = lease.Release() }()

	// Empty llama-swap: home triple seat evicted, single fallback on GPU 0 cold and ready.
	var loadedModel string
	var inflight int
	var srvURL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/v1/models":
			_, _ = w.Write([]byte(`{"data":[{"id":"qwen4-35b-a3b-strata-3card"},{"id":"qwen4-35b-a3b-strata"},{"id":"qwen4-35b-a3b-strata-1card"}]}`))
		case r.URL.Path == "/running":
			if loadedModel == "" {
				_, _ = w.Write([]byte(`{"running":[]}`))
				return
			}
			fmt.Fprintf(w, `{"running":[{"model":%q,"state":"ready","proxy":"%s/direct/%s"}]}`, loadedModel, srvURL, loadedModel)
		case strings.HasPrefix(r.URL.Path, "/direct/") && strings.HasSuffix(r.URL.Path, "/metrics"):
			fmt.Fprintf(w, "vllm:num_requests_running %d.0\nvllm:num_requests_waiting 0.0\n", inflight)
		default:
			http.NotFound(w, r)
		}
	}))
	srvURL = srv.URL
	defer srv.Close()

	cfg := compositeMediaLeaseCfg(t, root, srv.URL)
	r := &runner{cfg: cfg, remotes: []string{"http://remote-node:18811"}}

	// 1. Cold fallback on free GPU 0 -> NOT hostShort, NOT busy, ready to accept work!
	rd := r.probeLocalBusy(context.Background())
	if rd.hostShort != "" || rd.busy || rd.cannotLoad() {
		t.Fatalf("composite cold fallback on free GPU 0 during GPUs 1&3 media lease: want ready/idle, got %+v", rd)
	}

	// 2. Warm fallback on GPU 0 with 1/2 in flight -> reports 1 in flight, not hostShort, not occupied.
	loadedModel, inflight = "qwen4-35b-a3b-strata-1card", 1
	rdWarm := r.probeLocalBusy(context.Background())
	if !rdWarm.busy || rdWarm.inflight != 1 || rdWarm.hostShort != "" || rdWarm.occupiedBy != "" {
		t.Fatalf("composite warm fallback (1/2) on GPU 0: got %+v", rdWarm)
	}

	// 3. Whole-node lease declaring host RAM (no unheld fallback card) -> STILL blocks via localHostShort!
	_ = lease.Release()
	loadedModel = ""
	wholeLease, err := m.TryAcquire(gpulease.ClassMedia, gpulease.Options{
		Reason:           "whole-node render",
		TTL:              time.Hour,
		HostRAMGiB:       23.1,
		HostRAMCommitGiB: 23.1,
	})
	if err != nil {
		t.Fatalf("acquire whole-node media lease: %v", err)
	}
	defer func() { _ = wholeLease.Release() }()
	rdWhole := r.probeLocalBusy(context.Background())
	if rdWhole.hostShort == "" || !rdWhole.cannotLoad() {
		t.Fatalf("whole-node host-RAM-declaring lease must still block via localHostShort, got %+v", rdWhole)
	}
}
