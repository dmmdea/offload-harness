package pipeline

import (
	"context"
	"testing"
	"time"

	"github.com/dmmdea/offload-harness/internal/config"
	"github.com/dmmdea/offload-harness/internal/gpulease"
	"github.com/dmmdea/offload-harness/internal/gpuprobe"
	"github.com/dmmdea/offload-harness/internal/modelaffinity"
)

// TestSeatColdLoadHostRAMBlockedAllowsUnheldCompositeFallback verifies that
// /fleet/health's SeatColdLoadHostRAMBlocked does not advertise host_ram_blocked
// on a composite node when a card-scoped media lease holds GPUs 1 & 3 (even when
// declaring host RAM) while GPU 0's active fallback agent layer is unheld.
func TestSeatColdLoadHostRAMBlockedAllowsUnheldCompositeFallback(t *testing.T) {
	cards := testFourCardBox()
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

	cfg := config.Default()
	cfg.StateDir = root
	cfg.AgentModel = "qwen4-35b-a3b-strata-3card"
	cfg.AgentSeatHostRAMGiB = 36
	cfg.AgentSeatHostCommitGiB = 61
	cfg.GPUCardScopedLeases = true
	cfg.Layers = []config.LayerSpec{
		{
			Name: "triple", Tier: "blackwell-3x16",
			Seats: []config.LayerSeat{
				{Role: "agent", Model: "qwen4-35b-a3b-strata-3card", Device: "1,0,3", CtxTokens: 262144},
			},
		},
		{
			Name: "pair", Tier: "blackwell-2x16",
			Seats: []config.LayerSeat{
				{Role: "agent", Model: "qwen4-35b-a3b-strata", Device: "1,3", CtxTokens: 262144},
			},
		},
		{
			Name: "single", Tier: "blackwell-16",
			Seats: []config.LayerSeat{
				{Role: "agent", Model: "qwen4-35b-a3b-strata-1card", Device: "0", CtxTokens: 131072},
			},
		},
	}

	if blocked, why := SeatColdLoadHostRAMBlocked(cfg); blocked {
		t.Fatalf("composite node with unheld GPU 0 fallback seat must not report host_ram_blocked=true, got why=%q", why)
	}

	// Non-composite node with the same lease MUST still report host_ram_blocked=true.
	nonComp := cfg
	nonComp.Layers = nil
	if blocked, why := SeatColdLoadHostRAMBlocked(nonComp); !blocked || why == "" {
		t.Fatalf("non-composite node with live host-RAM-declaring lease must report host_ram_blocked=true, got blocked=%v why=%q", blocked, why)
	}

	// Whole-node lease on the composite box (all cards held) MUST still report host_ram_blocked=true.
	_ = lease.Release()
	whole, err := m.TryAcquire(gpulease.ClassMedia, gpulease.Options{
		Reason:           "whole-node render",
		TTL:              time.Hour,
		HostRAMGiB:       23.1,
		HostRAMCommitGiB: 23.1,
	})
	if err != nil {
		t.Fatalf("acquire whole-node lease: %v", err)
	}
	defer func() { _ = whole.Release() }()
	if blocked, why := SeatColdLoadHostRAMBlocked(cfg); !blocked || why == "" {
		t.Fatalf("whole-node host-RAM-declaring lease must report host_ram_blocked=true, got blocked=%v why=%q", blocked, why)
	}
}
