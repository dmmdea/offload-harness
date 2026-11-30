package gpuprobe

import (
	"strings"
	"testing"
)

func TestBuildCardsPreservesRelativeOrderWhenDetachedUUIDAbsent(t *testing.T) {
	// 3 present cards, 4-card gpu_comfy_order with 1 detached eGPU UUID at position 2.
	spec := "GPU-bbbb0000,GPU-cccc0000,GPU-dddd9999,GPU-aaaa0000"
	cards, warn := BuildCards(syntheticDevices(), spec)
	if !strings.Contains(warn, "GPU-dddd9999") {
		t.Fatalf("warn = %q, want detached UUID named", warn)
	}
	want := map[int]int{1: 0, 2: 1, 0: 2}
	for _, c := range cards {
		if c.ComfyOrder != want[c.NvidiaIndex] {
			t.Errorf("card %d: ComfyOrder = %d, want %d", c.NvidiaIndex, c.ComfyOrder, want[c.NvidiaIndex])
		}
	}
}
