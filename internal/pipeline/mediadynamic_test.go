package pipeline

import (
	"testing"

	"github.com/dmmdea/offload-harness/internal/config"
	"github.com/dmmdea/offload-harness/internal/gpuprobe"
	"github.com/dmmdea/offload-harness/internal/hostneed"
)

func testFourCardBox() []gpuprobe.Card {
	return []gpuprobe.Card{
		{NvidiaIndex: 0, UUID: "GPU-aaaa0000-0000-0000-0000-000000000000", Name: "Test Card 0", VRAMTotalGiB: 15.9, VRAMFreeGiB: 15.8, Display: false},
		{NvidiaIndex: 1, UUID: "GPU-bbbb0000-0000-0000-0000-000000000000", Name: "Test Card 1", VRAMTotalGiB: 15.9, VRAMFreeGiB: 15.8, Display: false},
		{NvidiaIndex: 2, UUID: "GPU-cccc0000-0000-0000-0000-000000000000", Name: "Test Display", VRAMTotalGiB: 15.9, VRAMFreeGiB: 13.9, Display: true},
		{NvidiaIndex: 3, UUID: "GPU-dddd0000-0000-0000-0000-000000000000", Name: "Test Card 3", VRAMTotalGiB: 15.9, VRAMFreeGiB: 15.8, Display: false},
	}
}

func TestPlanDynamicAdaptsToJobSizeAndLiveGPUState(t *testing.T) {
	cards := testFourCardBox()
	c0 := cards[0].LeaseID()
	c1 := cards[1].LeaseID()
	c2 := cards[2].LeaseID()
	c3 := cards[3].LeaseID()

	// 1. Small job (11 GiB) while GPU 1+3 are busy with vLLM -> picks FREE GPU 0 single-card (zero vLLM eviction).
	busy := map[string]bool{c1: true, c3: true}
	pSmall := planDynamic(mediaNeed{Kind: needDynamic, DynamicModelGiB: 11.0, Order: "GPU-bbbb0000,GPU-dddd0000,GPU-aaaa0000"}, cards, busy, false, 60)
	if pSmall.dynamicPlacement != config.PlacementSingle || len(pSmall.ids) != 1 || pSmall.ids[0] != c0 {
		t.Fatalf("small job while 1+3 busy: got placement=%q ids=%v, want single on free %s", pSmall.dynamicPlacement, pSmall.ids, c0)
	}

	// 2. Medium job (24 GiB) -> picks 2 preferred non-display cards (GPU 1+3 when all free).
	pMed := planDynamic(mediaNeed{Kind: needDynamic, DynamicModelGiB: 24.0, Order: "GPU-bbbb0000,GPU-dddd0000,GPU-aaaa0000"}, cards, nil, false, 60)
	if pMed.dynamicPlacement != config.PlacementAuto || len(pMed.ids) != 2 {
		t.Fatalf("medium job: got placement=%q ids=%v, want auto on 2 cards", pMed.dynamicPlacement, pMed.ids)
	}

	// 3. Heavy job (40 GiB, e.g. bf16 LTX-2.5 or 4K image) -> scales up to all 3 non-display cards (no hardcoded 2-card cap).
	pHeavy := planDynamic(mediaNeed{Kind: needDynamic, DynamicModelGiB: 40.0}, cards, nil, false, 60)
	if pHeavy.dynamicPlacement != config.PlacementAuto || len(pHeavy.ids) != 3 || pHeavy.displayStorageGiB != 0 {
		t.Fatalf("heavy 40 GiB job (operator at desk): got placement=%q ids=%v disp=%.1f, want auto on 3 non-display cards", pHeavy.dynamicPlacement, pHeavy.ids, pHeavy.displayStorageGiB)
	}

	// 4. Ultra-heavy job (48 GiB) while operator is IDLE/AWAY -> adds idle display card capped <= 60% VRAM.
	pUltra := planDynamic(mediaNeed{Kind: needDynamic, DynamicModelGiB: 48.0}, cards, nil, true, 60)
	if pUltra.dynamicPlacement != config.PlacementAuto || len(pUltra.ids) != 4 || pUltra.displayStorageGiB <= 0 || pUltra.displayStorageGiB > 7.0 {
		t.Fatalf("ultra 48 GiB job while away: got placement=%q ids=%v disp=%.1f, want auto on 4 cards with bounded display share", pUltra.dynamicPlacement, pUltra.ids, pUltra.displayStorageGiB)
	}
	foundDisp := false
	for _, id := range pUltra.ids {
		if id == c2 {
			foundDisp = true
		}
	}
	if !foundDisp {
		t.Fatalf("expected idle display card %s in %v", c2, pUltra.ids)
	}

	// 5. Single-GPU box -> smoothly runs single-card instead of refusing.
	oneCard := []gpuprobe.Card{cards[0]}
	pOne := planDynamic(mediaNeed{Kind: needDynamic, DynamicModelGiB: 28.0}, oneCard, nil, false, 60)
	if pOne.dynamicPlacement != config.PlacementSingle || len(pOne.ids) != 1 {
		t.Fatalf("1-GPU box: got placement=%q ids=%v, want single fallback", pOne.dynamicPlacement, pOne.ids)
	}

	// 6. Busy display card is never selected even when operator is away.
	pBusyDisp := planDynamic(mediaNeed{Kind: needDynamic, DynamicModelGiB: 48.0}, cards, map[string]bool{c2: true}, true, 60)
	if pBusyDisp.displayStorageGiB != 0 || len(pBusyDisp.ids) != 3 {
		t.Fatalf("busy display card must not be chosen: ids=%v disp=%.1f", pBusyDisp.ids, pBusyDisp.displayStorageGiB)
	}

	// 7. DisplayFloorGiB caps display storage room (13.9 free - 12.5 floor - 0.8 headroom = 0.6 < 1.0 min -> excluded).
	pFloor := planDynamic(mediaNeed{Kind: needDynamic, DynamicModelGiB: 48.0}, cards, nil, true, 60, 12.5)
	if pFloor.displayStorageGiB != 0 || len(pFloor.ids) != 3 {
		t.Fatalf("DisplayFloorGiB must block display card when free headroom is below floor: ids=%v disp=%.1f", pFloor.ids, pFloor.displayStorageGiB)
	}

	// 8. Second 2-card job arriving while GPUs 1 & 3 are busy and GPU 0 is free must
	// queue behind the busy pair [1, 3] instead of claiming free GPU 0 into its waiter.
	pQueuedPair := planDynamic(mediaNeed{Kind: needDynamic, DynamicModelGiB: 24.0, Order: "GPU-dddd0000,GPU-bbbb0000,GPU-aaaa0000"}, cards, map[string]bool{c1: true, c3: true}, false, 60)
	if pQueuedPair.dynamicPlacement != config.PlacementAuto || len(pQueuedPair.ids) != 2 {
		t.Fatalf("queued 2-card job while 1+3 busy: got placement=%q ids=%v, want auto on 2 cards", pQueuedPair.dynamicPlacement, pQueuedPair.ids)
	}
	for _, id := range pQueuedPair.ids {
		if id == c0 {
			t.Fatalf("queued 2-card job must not claim free GPU 0 (%s) while busy pair [%s %s] already covers 24 GiB; got ids=%v", c0, c1, c3, pQueuedPair.ids)
		}
	}

	// 9. Heavy 3-card job (40 GiB) while GPUs 1 & 3 are busy still claims all 3 non-display cards
	// because busy pair alone (~29.8 GiB) cannot cover 40 GiB.
	pQueuedTriple := planDynamic(mediaNeed{Kind: needDynamic, DynamicModelGiB: 40.0, Order: "GPU-dddd0000,GPU-bbbb0000,GPU-aaaa0000"}, cards, map[string]bool{c1: true, c3: true}, false, 60)
	if pQueuedTriple.dynamicPlacement != config.PlacementAuto || len(pQueuedTriple.ids) != 3 {
		t.Fatalf("heavy 40 GiB job while 1+3 busy must claim all 3 non-display cards, got placement=%q ids=%v", pQueuedTriple.dynamicPlacement, pQueuedTriple.ids)
	}
}

func TestEstimateDynamicRouteEditReadsImagesParam(t *testing.T) {
	cfg := config.Default()
	base := estimateDynamicRouteGiB(hostneed.RouteEdit, cfg, map[string]any{"resolution": 1024})
	multi := estimateDynamicRouteGiB(hostneed.RouteEdit, cfg, map[string]any{
		"resolution": 1024,
		"images":     []string{"ref1.png", "ref2.png", "ref3.png"},
	})
	if multi <= base {
		t.Fatalf("multi-image edit estimate (%.2f) should exceed single-image estimate (%.2f)", multi, base)
	}
}
