package gpulease

import (
	"testing"

	"github.com/dmmdea/offload-harness/internal/gpuprobe"
)

func TestAllocatePreferLastPicksUtilityCardBeforeComputePair(t *testing.T) {
	cards := []gpuprobe.Card{
		{UUID: "GPU-aaaa0000", NvidiaIndex: 0, VRAMTotalGiB: 16, VRAMFreeGiB: 15},
		{UUID: "GPU-bbbb0000", NvidiaIndex: 1, VRAMTotalGiB: 16, VRAMFreeGiB: 15},
		{UUID: "GPU-cccc0000", NvidiaIndex: 2, VRAMTotalGiB: 16, VRAMFreeGiB: 15},
		{UUID: "GPU-dddd0000", NvidiaIndex: 3, VRAMTotalGiB: 16, VRAMFreeGiB: 15, Display: true},
	}
	// Cards 0 and 1 are the compute pair; card 2 is the utility card.
	alloc, err := Allocate(AllocInput{
		Cards: cards,
		PreferLast: map[string]bool{
			cards[0].LeaseID(): true,
			cards[1].LeaseID(): true,
		},
		Min: 1, Max: 1,
	})
	if err != nil {
		t.Fatalf("Allocate: %v", err)
	}
	if len(alloc.Devices) != 1 || alloc.Devices[0] != cards[2].LeaseID() {
		t.Fatalf("devices = %v, want utility card %q", alloc.Devices, cards[2].LeaseID())
	}
}
