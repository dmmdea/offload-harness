// Package hwdetect classifies a machine into a hardware tier.
//
// The classifier lived in setup/detect.ps1, which begins by refusing to run:
//
//	if ($os -ne 'windows') { Write-Error 'This detector targets Windows.' ; exit 1 }
//
// So a Linux box could not be told what it IS, and everything downstream — the
// serving template, the resident tier, the media seed — had to be hand-derived. The
// two hand-derivations on the measured Linux node were both wrong in ways that broke
// chat, which is what a classifier exists to prevent.
//
// Classify is a straight port of Get-Profile, boundaries included, and is verified
// against the SAME table detect.tests.ps1 asserts (classify_test.go). Porting the
// rules rather than reinventing them keeps one answer per machine while both
// implementations exist; detect.ps1 stays the Windows install path until the wrapper
// work lands.
package hwdetect

import "strings"

// Facts are what a machine reports about itself. Everything the classifier needs and
// nothing it does not — so it stays pure and testable against synthetic tuples.
type Facts struct {
	// Vendor is nvidia|amd|rockchip|none. Arch is
	// blackwell|ampere|ada|volta|maxwell|rdna3|gcn|rk3588|other|none.
	Vendor string `json:"vendor"`
	Arch   string `json:"arch"`
	// VRAMGb is the DEDICATED VRAM of the primary GPU. On an AMD iGPU this is the
	// BIOS carve-out (0.5-4 GB), not the usable UMA pool — which is exactly why the
	// AMD branch bands on it rather than trusting it as capacity.
	VRAMGb float64 `json:"vram_gb"`
	// MinVRAMGb is the DEDICATED VRAM of the SMALLEST detected NVIDIA card; 0 when the probe did
	// not capture every card's size. Only a rule that needs EVERY card in a band reads it
	// (ampere-2x16): VRAMGb is the largest card's, so it cannot tell a 16+16 pair from a 16+8 one.
	MinVRAMGb float64 `json:"min_vram_gb,omitempty"`
	GPUCount  int     `json:"gpu_count"`
	RAMGb     int     `json:"ram_gb"`
	// UMA marks a GPU with no memory of its own: an SoC whose GPU and NPU allocate
	// from the same RAM as the CPU. VRAMGb is 0 there and the usable capacity is a
	// share of RAMGb — which is what separates it from an AMD iGPU, whose BIOS
	// carve-out is small but real. Carried for the report; it never decides a tier.
	UMA bool `json:"uma,omitempty"`
	// GPUName and DriverVersion are carried for the report; they never decide a tier.
	GPUName       string `json:"gpu_name,omitempty"`
	DriverVersion string `json:"driver_version,omitempty"`
	OS            string `json:"os,omitempty"`
	// Archs lists EVERY detected GPU's architecture, in nvidia-smi row order. Arch
	// above is the primary (largest) card's; a homogeneity decision — "one sm_120
	// build serves both cards" — needs all of them, not the biggest.
	Archs []string `json:"archs,omitempty"`
}

// allArchs reports whether every detected GPU's architecture is exactly want.
// It is deliberately strict: it demands one entry PER counted GPU, so a probe
// that captured the count but not every card's identity cannot satisfy it.
func allArchs(f Facts, want string) bool {
	if len(f.Archs) != f.GPUCount || f.GPUCount == 0 {
		return false
	}
	for _, a := range f.Archs {
		if strings.ToLower(a) != want {
			return false
		}
	}
	return true
}

// Verdict is the classification plus why, so an operator can see the band that
// caught their machine instead of taking the answer on faith.
type Verdict struct {
	Profile string `json:"profile"`
	// BigRAM marks the >=120 GB RAM variant of the multi-GPU tiers (dual-gpu's
	// config #4 and blackwell-2x16): detection cannot see the Optane drive that
	// really distinguishes config #4, so RAM approximates it.
	BigRAM bool   `json:"big_ram"`
	Reason string `json:"reason"`
	// RAMTier gates the RAM-hungry 26B placements, the RAM-spill agent seat and the
	// RAM-gated config_seed overlays (config_seed_ram_low_up from low up,
	// config_seed_ram_mid_high from mid up). detect.ps1 has always emitted it; this side
	// reported raw ram_gb only, so the Linux installer had nothing to pass and the gates
	// were inert there — a tier served the 26B on a box with no RAM path for it, and the
	// mid/high image seed never applied.
	RAMTier string `json:"ram_tier"`
	// Accelerators lists additive devices found BESIDE the GPU (ADR 0024), e.g.
	// "hailo-8l". Classify never fills it — detection is a separate probe
	// (DetectAccelerators) the installers run and merge, so a box with no NPU
	// serialises exactly as before (omitempty).
	Accelerators []string `json:"accelerators,omitempty"`
}

// RAM tier boundaries, in GB. A straight port of detect.ps1's Get-RamTier, asserted
// against the same table its own self-test uses (128 high, 64 mid, 56 mid, 32 low,
// 16 min) so the two cannot drift.
const (
	ramHighGb = 120 // the 128 GB config
	ramMidGb  = 56  // 64 GB configs — the RAM gate for the cpu backend's 26B
	ramLowGb  = 28  // 32 GB
)

// RAMTier maps RAM size to the tier name the installers gate on.
func RAMTier(ramGb int) string {
	switch {
	case ramGb >= ramHighGb:
		return "high"
	case ramGb >= ramMidGb:
		return "mid"
	case ramGb >= ramLowGb:
		return "low"
	default:
		return "min"
	}
}

// Classify maps facts to a tier and its RAM tier. The RAM tier is stamped HERE, in
// one place, rather than at each return: the profile logic has early returns and a
// verdict that silently carried an empty ram_tier would leave both RAM gates inert
// without anything failing.
func Classify(f Facts) Verdict {
	v := classifyProfile(f)
	v.RAMTier = RAMTier(f.RAMGb)
	return v
}

// classifyProfile is the profile decision only — a straight port of detect.ps1's
// Get-Profile, same order, same boundaries.
func classifyProfile(f Facts) Verdict {
	vendor := strings.ToLower(f.Vendor)
	arch := strings.ToLower(f.Arch)

	// A homogeneous PAIR of 16GB-class Blackwell cards is its own hardware class,
	// decided BEFORE the generic multi-GPU rule: one sm_120 CUDA build serves both
	// cards (no multi-arch build), and the serving topology is per-card pinning on
	// an asymmetric-bandwidth pair — neither of which the heterogeneous dual-gpu
	// row (5060 Ti + V100, architect/editor) describes. STRICT on all three axes:
	// ALL archs captured and blackwell (a pair whose second card is unknown falls
	// through to dual-gpu), AND the primary card in the 16GB band — the "16" in the
	// tier name is the template's load-bearing assumption (it pins the 26B and a
	// ~10GB vision seat per card), so a 2x 8GB or 2x 32GB pair must not claim it.
	// VRAMGb is the LARGEST card's, so a mixed 16+8 pair passes this band check;
	// catching that fully needs per-GPU VRAM capture — recorded as a known limit.
	if f.GPUCount == 2 && vendor == "nvidia" && allArchs(f, "blackwell") &&
		f.VRAMGb >= 12 && f.VRAMGb < 24 {
		return Verdict{Profile: "blackwell-2x16", BigRAM: f.RAMGb >= 120,
			Reason: "2 GPUs, both Blackwell, 16GB band -> the homogeneous dual-sm_120 tier"}
	}

	// A homogeneous PAIR of 16GB-class Ampere cards (2x NVIDIA A2, RTX A4000) on LINUX is the
	// two-card pinned tier: no NVLink, every model pinned whole to one card (the
	// llama-swap.linux-cuda-pair template). STRICT like the Blackwell rule: every card's arch
	// captured and ampere, AND every card (MinVRAMGb, not just the largest) in the band. The
	// floor is 14, not 15: an A2 reports 15,356 MiB = 14.996 GiB, and the 27B seat needs ~12.4
	// GiB plus KV; the ceiling keeps 24 GB pairs (3090, A5000) and the 22.5 GB A10 on dual-gpu.
	// Linux only: there is no Windows cuda-pair template, so a Windows pair keeps the dual-cuda
	// render it has always had.
	if f.GPUCount == 2 && vendor == "nvidia" && strings.EqualFold(f.OS, "linux") && allArchs(f, "ampere") &&
		f.MinVRAMGb >= 14 && f.VRAMGb < 20 {
		return Verdict{Profile: "ampere-2x16",
			Reason: "2 GPUs, both Ampere, every card in the 14-20GB band (A2 / RTX A4000 class), Linux -> the two-card pinned tier"}
	}

	// FOUR or more homogeneous Blackwell 16GB cards -> blackwell-4x16 (3x 5060 Ti + 5070 Ti
	// utility + compute-pair + interactive display workstation). Placed before the 3-card and
	// generic multi-GPU rules so a 4-card homogeneous Blackwell rig never falls through to dual-gpu.
	if f.GPUCount >= 4 && vendor == "nvidia" && allArchs(f, "blackwell") &&
		f.VRAMGb >= 12 && f.VRAMGb < 24 {
		return Verdict{Profile: "blackwell-4x16", BigRAM: f.RAMGb >= 120,
			Reason: "four or more homogeneous Blackwell cards in the 16GB band"}
	}

	// Multi-GPU with at least one NVIDIA outranks any single-card band: the
	// dual-resident rig serves two models at once rather than swapping.
	// THREE homogeneous Blackwell 16GB cards -> blackwell-3x16, the reference
	// workstation's own shape since 2026-08-31. Before this rule the fleet's
	// most-measured machine classified as dual-gpu, a tier no hardware has ever
	// run. Same strictness as the 2-card rule above.
	if f.GPUCount == 3 && vendor == "nvidia" && allArchs(f, "blackwell") &&
		f.VRAMGb >= 12 && f.VRAMGb < 24 {
		return Verdict{Profile: "blackwell-3x16", BigRAM: f.RAMGb >= 120,
			Reason: "three homogeneous Blackwell cards in the 16GB band"}
	}

	if f.GPUCount >= 2 && vendor == "nvidia" {
		big := f.RAMGb >= 120
		reason := "2+ GPUs with NVIDIA present -> the dual-resident rig"
		if big {
			reason += "; RAM >= 120 GB approximates the 128 GB variant (detection cannot see the Optane drive)"
		}
		return Verdict{Profile: "dual-gpu", BigRAM: big, Reason: reason}
	}

	if vendor == "nvidia" {
		switch arch {
		case "blackwell":
			switch {
			case f.VRAMGb >= 64:
				return band("blackwell-72", "blackwell, VRAM >= 64 GB (covers 72 GB and 96 GB until measured separately)")
			case f.VRAMGb >= 40:
				return band("blackwell-48", "blackwell, VRAM >= 40 GB")
			case f.VRAMGb >= 24:
				return band("blackwell-32", "blackwell, VRAM >= 24 GB")
			case f.VRAMGb >= 12:
				return band("blackwell-16", "blackwell, VRAM >= 12 GB")
			}
			return band("blackwell-8", "blackwell, VRAM < 12 GB")
		case "volta":
			return band("volta-16", "volta (V100-class) has its own serving profile")
		default:
			// ampere / ada / maxwell / anything else NVIDIA share the VRAM-banded tiers.
			switch {
			case f.VRAMGb >= 12:
				return band("ampere-16", "nvidia "+orUnknown(arch)+", VRAM >= 12 GB (3090-class)")
			case f.VRAMGb >= 7:
				return band("ampere-8", "nvidia "+orUnknown(arch)+", VRAM >= 7 GB (8 GB band)")
			case f.VRAMGb > 0 && f.VRAMGb < 4:
				// A 3 GB card cannot load the 6 GB band's E4B workhorse (3,100 MiB at
				// 16K on <node-c>), so it gets its own tier rather than an OOM. The band
				// keys on VRAM, not on the maxwell arch label: a 4 GB GTX 1650 is NOT in
				// it (it falls to ampere-6 as before), and an unknown-VRAM card (0) keeps
				// the ampere-6 fall-through. Design: docs/specs/2026-10-28-maxwell-3-tier-design.md.
				return band("maxwell-3", "nvidia "+orUnknown(arch)+", VRAM < 4 GB (3 GB band: no E4B, E2B resident)")
			}
			return band("ampere-6", "nvidia "+orUnknown(arch)+", VRAM < 7 GB (6 GB band)")
		}
	}

	if vendor == "amd" {
		if arch == "rdna3" {
			// An iGPU reports a small dedicated carve-out (0.5-4 GB) while its real
			// capacity is shared UMA; a discrete RDNA3 card reports true VRAM. Before
			// this band a 24 GB RX 7900 XTX silently took the iGPU floor profile.
			if f.VRAMGb >= 12 {
				return band("amd-rdna3-dgpu", "rdna3 with >= 12 GB dedicated VRAM -> discrete card, not an iGPU carve-out")
			}
			return band("amd-rdna3", "rdna3 with a small dedicated carve-out -> iGPU (real capacity is shared UMA)")
		}
		return band("amd-gcn", "amd "+orUnknown(arch)+" -> the weakest Vulkan path")
	}

	// A Rockchip RK3588 has no NVIDIA/AMD adapter, so before this band it fell through
	// to "cpu" — and a cpu tier renders llama.cpp CPU inference, which no model on this
	// fleet may run. The NPU serves (RKLLM, through the tier's rkllm seats); the Mali GPU
	// has no entry until llama.cpp runs clean on it. Ordered after the discrete-GPU bands on
	// purpose: a card in the M.2 slot is what those bands are written for.
	if vendor == "rockchip" && arch == "rk3588" {
		return band("rockchip-rk3588", "rockchip rk3588 SoC (Mali-G610 GPU + 3-core NPU on unified memory) -> NPU serving (RKLLM), never CPU inference")
	}

	return band("cpu", "no usable GPU detected")
}

func band(profile, reason string) Verdict {
	return Verdict{Profile: profile, Reason: reason}
}

func orUnknown(s string) string {
	if s == "" {
		return "unknown arch"
	}
	return s
}

// AcceleratorsFromHailortcli classifies the Hailo device from hailortcli's own
// output: `scan` must list at least one "Device:" line and `identify` must
// report the 8L architecture. A full Hailo-8 is deliberately NOT matched — its
// model-zoo HEFs are a different build (hailo8/ vs hailo8l/) and would be
// rejected at load with an architecture mismatch.
func AcceleratorsFromHailortcli(scanOut, identifyOut string) []string {
	if !strings.Contains(scanOut, "Device:") {
		return nil
	}
	for _, line := range strings.Split(identifyOut, "\n") {
		k, v, ok := strings.Cut(line, ":")
		if ok && strings.TrimSpace(k) == "Device Architecture" && strings.TrimSpace(v) == "HAILO8L" {
			return []string{"hailo-8l"}
		}
	}
	return nil
}

// DetectAccelerators probes for accelerators with an injected runner so the
// decision stays pure and testable. run executes `hailortcli <args...>`; any
// error (tool absent, driver down) means "no accelerator" — never a failure,
// because a missing NPU is the normal case on most boxes.
func DetectAccelerators(run func(args ...string) (string, error)) []string {
	scan, err := run("scan")
	if err != nil {
		return nil
	}
	ident, err := run("fw-control", "identify")
	if err != nil {
		return nil
	}
	return AcceleratorsFromHailortcli(scan, ident)
}

// coralStatusPath is the gasket/apex driver's device status node. Present only
// on Linux with the apex module bound; Windows has no apex driver and the read
// fails there, which is "no accelerator", never an error.
const coralStatusPath = "/sys/class/apex/apex_0/status"

// DetectCoral reports ["coral-edgetpu"] iff the apex device's sysfs status reads
// ALIVE (Coral design D4). One id for the whole Edge TPU family — USB, M.2 and
// Dual all run the same _edgetpu.tflite artifacts. read is injected so the rule
// is testable without a device; any read error is "no accelerator".
func DetectCoral(read func(path string) (string, error)) []string {
	s, err := read(coralStatusPath)
	if err != nil {
		return nil
	}
	if strings.TrimSpace(s) == "ALIVE" {
		return []string{"coral-edgetpu"}
	}
	return nil
}

// rknpuUeventPaths are the sysfs files where the Rockchip NPU driver names itself. Which one
// carries the name depends on the kernel:
//
//   - The vendor 6.1 BSP kernel builds the driver in, and its DRM node's device IS the NPU
//     platform device, so a DRM card's device/uevent holds the line. Which cardN it takes depends
//     on probe order (the display subsystem is card0 and the NPU card1 on the reference <node-d>
//     board, RK3588S), so all four candidates are read.
//   - A mainline kernel with the out-of-tree rknpu (DKMS) makes the DRM card's device a virtual
//     /sys/devices/rknpu whose uevent is EMPTY, so the DRM cards say nothing. The line is on the
//     NPU's three core platform devices instead (RK3588: fdab0000, fdac0000, fdad0000), and any
//     one of them bound is enough.
//
// Linux only; Windows has no sysfs and the read fails.
var rknpuUeventPaths = []string{
	"/sys/class/drm/card0/device/uevent",
	"/sys/class/drm/card1/device/uevent",
	"/sys/class/drm/card2/device/uevent",
	"/sys/class/drm/card3/device/uevent",
	"/sys/bus/platform/devices/fdab0000.npu/uevent",
	"/sys/bus/platform/devices/fdac0000.npu/uevent",
	"/sys/bus/platform/devices/fdad0000.npu/uevent",
}

// rknpuDriverLine is the uevent line that proves the RKNPU driver is bound: the platform
// driver's name, case-sensitive and whole-line. The mainline in-tree driver binds the same
// platform devices as DRIVER=rocket and the RKNN runtime does not run on it, so it is
// deliberately not a match — listing it would register tools whose first call can never succeed.
const rknpuDriverLine = "DRIVER=RKNPU"

// DetectRknpu reports ["rknpu"] iff one of the candidate uevent files (both kernel layouts, see
// rknpuUeventPaths) carries the DRIVER=RKNPU line. A successful read alone proves nothing (any
// DRM card reads, and so does the Mali GPU's), so the driver token is the whole rule; an
// unreadable candidate is skipped, and no match is "no accelerator", never a failure. read is
// injected so the rule is testable without a device.
func DetectRknpu(read func(path string) (string, error)) []string {
	for _, p := range rknpuUeventPaths {
		s, err := read(p)
		if err != nil {
			continue
		}
		for _, line := range strings.Split(s, "\n") {
			if line == rknpuDriverLine {
				return []string{"rknpu"}
			}
		}
	}
	return nil
}

// axeraPciDevicesPath is the kernel's PCI device table. Each line is: bus/devfn (hex), vendor and
// device id as one 8-digit hex field (field 1), IRQ, BARs, then the bound driver name as the LAST
// field. Linux only; Windows has no such file and the read fails, which is "no device".
const axeraPciDevicesPath = "/proc/bus/pci/devices"

// axeraPciID is the AX650-class card's vendor+device id as /proc/bus/pci/devices prints it
// (vendor 1f4b, device 0650) and axeraPciDriver the host driver bound to it.
const (
	axeraPciID     = "1f4b0650"
	axeraPciDriver = "ax_pcie_dev_host"
)

// DetectAxera reports ["axera-ax650"] iff some line of /proc/bus/pci/devices carries the card's
// vendor+device id as its second field AND the AXCL host driver as its last field. Both are
// required: the id alone is a card with no driver bound (no runtime can reach it), the driver
// name alone proves nothing about which card. A stub reader that returns one word for any path
// (the other probes' tests) cannot match, and an unreadable table is "no accelerator". read is
// injected so the rule is testable without a device.
func DetectAxera(read func(path string) (string, error)) []string {
	s, err := read(axeraPciDevicesPath)
	if err != nil {
		return nil
	}
	for _, line := range strings.Split(s, "\n") {
		f := strings.Fields(line)
		if len(f) < 3 {
			continue
		}
		if strings.EqualFold(f[1], axeraPciID) && f[len(f)-1] == axeraPciDriver {
			return []string{"axera-ax650"}
		}
	}
	return nil
}

// DetectAllAccelerators is the union of every device probe, in the order the
// ids will be listed in config.Accelerators — Hailo first, then Coral, then the
// RKNPU, then the Axera. Order is load-bearing: the tool surface's shared-name rule (Coral D5)
// gives a name to the FIRST listed accelerator that owns it.
func DetectAllAccelerators(run func(args ...string) (string, error), read func(path string) (string, error)) []string {
	out := DetectAccelerators(run)
	out = append(out, DetectCoral(read)...)
	out = append(out, DetectRknpu(read)...)
	return append(out, DetectAxera(read)...)
}
