// Package hostneed decides how much host RAM a GPU lease DECLARES (gpulease.Options.HostRAMGiB),
// the number the grant admits against the available memory (and, taken as the commit unless the caller states one, against
// physical RAM less the headroom; a commit the caller states is held to the commit limit): gpuprobe.HostRAMAdmitsLoad.
//
// THE PRINCIPLE (AGENTS.md): the cards do the inference; RAM is overflow only. A render whose weights
// all sit on the card needs no host RAM worth declaring. One whose weights do not fit the card
// streams them from RAM: ComfyUI's dynamic VRAM stages the whole file in host memory ("Model Krea2
// prepared for dynamic VRAM loading. 24449MB Staged" in the log of the incident's lane), next to the
// text encoder ("8463MB Staged"), so what the host pays is the FULL size of the files that do not fit,
// not the overflow. The incident lanes were exactly that: a 24.5 GiB bf16 UNet and an 8.3 GiB text
// encoder on a 16 GiB card, 32.7 GiB each, two at once.
//
// WHERE THE NUMBER COMES FROM, in order:
//
//  1. `gpu reserve --ram <GiB>`, the operator's word (0 is allowed: "needs no host RAM").
//  2. A recognised render helper call (render/comfy-generate.mjs, comfy-render, comfy-edit,
//     comfy-inpaint, comfy-video): the sizes of the UNet/checkpoint and text-encoder files the
//     family loads, resolved through the configured ComfyUI model paths (mediacap.ModelRoots), and
//     counted in full when together they do not fit the card (largest card of the lease, less the
//     runner's --reserve-vram); 0 when they do. A file whose size cannot be read takes the
//     documented per-family size in familySizes; a family with neither is unknown, and the call
//     takes the class default.
//     A helper run with `--graph <file>` posts the caller's own workflow and is sized by the weight files that
//     graph's own loaders name (graph.go ForGraphFile): their sizes summed, by the same fit rule, when the graph can be read
//     and every file it names resolves; any other graph takes the class default below. A graph that names NO weight file is the ComfyUI
//     process floor (ProcessFloor: 3 GiB touched, 4 GiB of commit stated, measured), not the class default. render/comfy-run-graph.mjs
//     is read the same way: its `--graph FILE`, or its `--template NAME --manifest FILE` (manifest.go).
//  3. The media class default: the largest of the ComfyUI render families THIS BOX has bound (an sd.cpp binding counts nothing here, the
//     pipeline's sd.cpp lanes add the weights they park themselves, ForSdcpp; its own
//     imagegen_*, gen_edit_*, videogen_* bindings), so a 32 GiB node is not held to the numbers of a
//     128 GiB one; 0 when nothing is bound. It is never clamped to fit the box: a default that
//     cannot be admitted here is refused with the reason and the way out (--ram), because quietly
//     lowering it would defeat the guard.
//  4. Text and seat leases: 0.
//
// The pipeline's media admission (internal/pipeline) asks the same estimate per route from the
// binding it is about to render with.
package hostneed

import (
	"fmt"
	"math"
	"os"
	"path"
	"runtime"
	"sort"
	"strings"

	"github.com/dmmdea/offload-harness/internal/config"
	"github.com/dmmdea/offload-harness/internal/gpulease"
	"github.com/dmmdea/offload-harness/internal/gpuprobe"
	"github.com/dmmdea/offload-harness/internal/mediacap"
)

// Source says where a declared need came from.
type Source string

const (
	// SourceExplicit: the operator's `--ram`.
	SourceExplicit Source = "explicit"
	// SourceEstimate: the sizes of the model files of a recognised render call.
	SourceEstimate Source = "estimate"
	// SourceFamilyDefault: a recognised render call whose file sizes could not be read, so the
	// documented per-family sizes stand in for at least one of them.
	SourceFamilyDefault Source = "family default"
	// SourceGraphLoaders: the weight files a ComfyUI graph's own loaders name, summed and fitted to the card as a family's are (ForGraph): a graph the lease
	// could read, whose every named file it could size. A template run's model files, as its runtime manifest names them, are the same
	// kind of figure (ForManifestModels).
	SourceGraphLoaders Source = "graph loaders"
	// SourceClassDefault: the media class default, the largest family this box binds.
	SourceClassDefault Source = "class default"
	// SourceNone: a text or seat lease, or a box that binds no render family: nothing declared.
	SourceNone Source = "none"
	// SourceMeasured: the estimate raised to what renders of this binding were measured to hold on the host
	// (the footprint store's host peaks, once enough runs exist).
	SourceMeasured Source = "measured"
	// SourceSeat: the agent seat's footprint, as the node's config states it (agent_seat_host_ram_gib).
	SourceSeat Source = "seat"
	// SourceSeatDefault: an agent seat whose footprint nobody stated: the fail-closed default.
	SourceSeatDefault Source = "seat default"
)

// Need is a declared host-RAM need and where it came from.
type Need struct {
	GiB    float64
	Source Source
	// Detail is one sentence for the line the CLI prints and the docs quote.
	Detail string
	// Unsized names, comma-separated by their binding keys, the weight files an sd.cpp estimate (ForSdcpp) could not size. Set
	// together with a figure that is then a LOWER BOUND, or alone when nothing could be sized; the caller says so once.
	// A string, not a slice, so a Need stays comparable.
	Unsized string
	// CardOnly marks the 0 a measured card-only recipe earns (the image and edit placement, estimatePlaced). A 0 is otherwise the silent default of a
	// declaration; this one is said wherever a figure is, with its Detail, because nothing can correct it afterwards (calibratedRAM leaves 0 alone).
	CardOnly bool
	// CommitGiB is the commit the need is charged, beside the working set GiB, and CommitStated says it is a figure the estimate stands behind
	// (the ComfyUI process floor, ProcessFloor): it is then admitted against the OS commit limit like a stated --ram-commit, not against
	// physical RAM as the working set standing in for it is. Not stated, CommitGiB is 0 and the commit is the working set (gpu_hostram.go).
	CommitGiB    float64
	CommitStated bool
}

func (n Need) String() string {
	if n.CommitStated {
		return fmt.Sprintf("%.1f GiB host RAM and %.1f GiB commit (%s: %s)", n.GiB, n.CommitGiB, n.Source, n.Detail)
	}
	return fmt.Sprintf("%.1f GiB host RAM (%s: %s)", n.GiB, n.Source, n.Detail)
}

// HostLoad is the need as the admission rule takes it: the working set it touches and the commit it is charged. A stated commit is
// kept as stated (judged against the OS commit limit); otherwise the one figure stands for both, which is what
// gpulease.Manager.HostRAMCheck builds from it.
func (n Need) HostLoad() gpuprobe.HostLoad {
	if n.CommitStated && n.CommitGiB > 0 {
		return gpuprobe.HostLoad{TouchGiB: n.GiB, CommitGiB: n.CommitGiB, CommitStated: true}
	}
	return gpuprobe.HostLoad{TouchGiB: n.GiB, CommitGiB: n.GiB}
}

// SeatRefusal is the sentence for a host that cannot take this need as the agent seat's cold load or warm-back, with why the
// admission rule gave. The one sentence for every caller (the contract doors and the warm-back).
func (n Need) SeatRefusal(why string) string {
	if n.CommitStated && n.CommitGiB > 0 {
		return fmt.Sprintf("the host cannot take the seat's %.1f GiB and %.1f GiB of commit (%s): %s", n.GiB, n.CommitGiB, n.Source, why)
	}
	return fmt.Sprintf("the host cannot take the seat's %.1f GiB (%s): %s", n.GiB, n.Source, why)
}

// The host memory the ComfyUI process itself holds for a graph that loads no weight file, measured on a Windows node with a small
// VHS GIF graph: 2.63 GiB private (the process) and 3.64 GiB of system commit raised. Rounded up to whole GiB.
const (
	processFloorGiB       = 3.0
	processFloorCommitGiB = 4.0
)

// ProcessFloor is the need of a graph that names no weight file: the ComfyUI process alone (Python, torch and the node packs), measured and not
// derived from any file. The commit is stated, so it is judged against the commit limit and not against the physical RAM a working set is.
// what names the document ("the graph", "the template's manifest") in the detail.
func ProcessFloor(what string) Need {
	return Need{GiB: processFloorGiB, CommitGiB: processFloorCommitGiB, CommitStated: true, Source: SourceMeasured,
		Detail: fmt.Sprintf("%s names no weight file, so this is the ComfyUI process floor (measured 2.63 GiB private and 3.64 GiB of system commit for a small graph, rounded up)", what)}
}

// Route is one of the render routes whose model files are known.
type Route string

const (
	RouteImage   Route = "image"
	RouteEdit    Route = "edit"
	RouteInpaint Route = "inpaint"
	RouteVideo   Route = "video"
	RouteAnimate Route = "animate"
	RouteMusic   Route = "music"
	// RouteRunGraph is render/comfy-run-graph.mjs, which runs a graph or a template and is sized by what that document names (ForGraphFile, ForManifestFile).
	RouteRunGraph Route = "run-graph"
)

// defaultStat is what Facts.Stat falls back to when a caller leaves it nil: nil here too means os.Stat
// (mediacap.ResolveModelFile). UseStat replaces it for the callers whose Facts a test cannot reach
// (the pipeline's media admission builds its own); production never calls it.
var defaultStat func(path string) (size int64, ok bool)

// UseStat makes every estimate that leaves Facts.Stat nil size files through fn until restore is
// called. It exists so a test of the media admission can say a bf16 transformer is 39 GiB without
// writing one.
func UseStat(fn func(path string) (size int64, ok bool)) (restore func()) {
	prev := defaultStat
	defaultStat = fn
	return func() { defaultStat = prev }
}

// Facts are the readings an estimate needs besides the binding.
type Facts struct {
	// Cfg is the machine's config: ComfyDir (the model roots) and the video/animate bindings.
	Cfg config.Config
	// VRAMGiB is the total VRAM of the card the job runs on: the LARGEST single card of the leased
	// set (a job runs on one card, so the smaller cards of a multi-card lease do not constrain it).
	// 0 = unknown, and then nothing is assumed to fit.
	VRAMGiB float64
	// ReserveVRAMGiB is VRAM the runner holds back for the display (its --reserve-vram); 0 = the
	// cfg's imagegen_reserve_vram, else the runners' own 1.0.
	ReserveVRAMGiB float64
	// CardsGiB is the total VRAM of EACH card of the leased set (none = unknown). Only the card-only placements read it.
	CardsGiB []float64
	// Placement is the placement the call asked for: "" is the single placement (today's), PlacementMulticard the card-only recipe of the image and edit
	// routes (--placement multicard, imagegen_placement / gen_edit_placement). Only those two routes read it; ClassDefault never does.
	Placement string
	// ResidentGiB overrides a split recipe's share of the DiT kept on the compute card (--resident-gb); nil = the recipe's own.
	ResidentGiB *float64
	// Megapixels is the edit canvas the call pins (--megapixels, gen_edit_megapixels); 0 = the runner's own (the source's size, capped at 2.0 MP).
	Megapixels float64
	// Stat reports a file's size; nil = os.Stat. A table in tests, because a 24 GiB fixture is not an option.
	Stat func(path string) (size int64, ok bool)
	// Env reads an environment variable (COMFY_CKPT and friends); nil = none set.
	Env func(string) string
	// GOOS is the host's operating system as runtime.GOOS spells it; "" = this process's. Only the card-only placement reads it: a measured
	// recipe's host growth is 0 on Linux (the read-only map's pages are clean file pages MemAvailable counts) and the row's measured Windows
	// figures on Windows (mediacap.MulticardRow.WindowsHostGiB / WindowsCommitGiB).
	GOOS string
}

func (f Facts) goos() string {
	if f.GOOS != "" {
		return f.GOOS
	}
	return runtime.GOOS
}

func (f Facts) env(k string) string {
	if f.Env == nil {
		return ""
	}
	return strings.TrimSpace(f.Env(k))
}

func (f Facts) reserve() float64 {
	switch {
	case f.ReserveVRAMGiB > 0:
		return f.ReserveVRAMGiB
	case f.Cfg.ImageGenReserveVRAM > 0:
		return f.Cfg.ImageGenReserveVRAM
	}
	return 1.0
}

// LargestCardGiB is the total VRAM of the largest card among ids (lease ids; none = every card).
func LargestCardGiB(cards []gpuprobe.Card, ids []string) float64 {
	var best float64
	for _, c := range cards {
		if len(ids) > 0 && !containsFold(ids, c.LeaseID()) {
			continue
		}
		best = math.Max(best, c.VRAMTotalGiB)
	}
	return best
}

// LeasedCardsGiB is the total VRAM of each card among ids (lease ids; none = every card), in the table's order.
func LeasedCardsGiB(cards []gpuprobe.Card, ids []string) []float64 {
	var out []float64
	for _, c := range cards {
		if len(ids) > 0 && !containsFold(ids, c.LeaseID()) {
			continue
		}
		out = append(out, c.VRAMTotalGiB)
	}
	return out
}

func containsFold(list []string, s string) bool {
	for _, x := range list {
		if strings.EqualFold(x, s) {
			return true
		}
	}
	return false
}

// familySizes are the documented sizes (GiB) a family's weights take when the file named cannot be
// found or read, per role. They are the files the reference box binds, read off its model tree on
// 2026-10-09 and rounded up to one decimal, so an estimate that falls back errs high; the two
// Qwen-Image 2512 sizes are the bf16 UNet the incident streamed (~38 GiB) and the fp8-scaled Qwen2.5-VL
// encoder. A role a family does not list is not loaded by it; a family absent from the table is
// unknown (no estimate, so the class default stands in).
var familySizes = map[string]map[mediacap.ModelRole][]float64{
	"sdxl":                 {mediacap.RoleDiffusion: {6.5}},
	"krea2":                {mediacap.RoleDiffusion: {24.5}, mediacap.RoleTextEncoder: {8.3}},
	"qwen-image":           {mediacap.RoleDiffusion: {38.0}, mediacap.RoleTextEncoder: {8.8}},
	"qwen-image-2.1":       {mediacap.RoleDiffusion: {13.3}, mediacap.RoleTextEncoder: {16.4}},
	"flux3-klein":          {mediacap.RoleDiffusion: {10.4}, mediacap.RoleTextEncoder: {8.3}}, // the upsampler counts only as the file a binding names: the model form loads none in the graph
	"qwen-image-edit-2511": {mediacap.RoleDiffusion: {19.2}, mediacap.RoleTextEncoder: {8.8}},
	"qwen-inpaint":         {mediacap.RoleDiffusion: {19.2}, mediacap.RoleTextEncoder: {8.8}},
	"wan22":                {mediacap.RoleDiffusion: {13.4, 13.4}, mediacap.RoleTextEncoder: {6.3}},
	"ltx25":                {mediacap.RoleDiffusion: {20.1}, mediacap.RoleTextEncoder: {14.4}},
	"h3":                   {mediacap.RoleDiffusion: {19.6}, mediacap.RoleTextEncoder: {14.7}},
	"wan-animate2":         {mediacap.RoleDiffusion: {15.6}, mediacap.RoleTextEncoder: {6.3}},
}

const gib = 1 << 30

// slot is one weight file of an estimate.
type slot struct {
	role  mediacap.ModelRole
	label string
	name  string
	gib   float64
	from  string // "file" (size read), "default" (the documented per-family size), "" (unknown)
}

// wanActivationsGiB is what the compute card holds beyond the resident weights at the film's geometry (720x1280, 81 frames: 75,600
// tokens): the film-size run's compute-card peak, 15.18 GiB (nvidia-smi, from about 2485 s, 90 s before the hand-over to the second expert), less its
// 3.0 GiB resident share (2026-10-11, 20 steps, plain decode, --ram 0). The 4-step benchmark before it had read 9.7-11.0 GiB: it ended at about
// 1000 s, before the peak. render/wan-multicard.mjs WAN_FILM_ACTIVATIONS_GIB (a test pins the two together). This sizing reads no geometry: it
// declares against the film's figure for any clip. A smaller clip needs less (the runner's planner scales it down), so the sizing is conservative there;
// a bigger one was not measured, and the runner holds it at this figure too and says so (WAN-GEOMETRY-NOTE), so no sizing here claims to know it.
const wanActivationsGiB = 12.2

// wanActivationsSageGiB is the same figure under sage attention (--use-sage-attention in COMFY_EXTRA_ARGS), which holds more activations on the
// compute card: the film session of 2026-10-12 read 15,482 MiB (15.119 GiB) in use at the film's clip with no resident share, rounded up to 15.2, on the
// same basis as the 12.2 above (the card's peak less its resident share, the context inside). render/wan-multicard.mjs WAN_FILM_ACTIVATIONS_SAGE_GIB (a
// test pins the two together). Like the figure above it is the film's, held for any clip: this sizing reads no geometry.
const wanActivationsSageGiB = 15.2

// wanResidentDefaultGiB is the share of each Wan expert the card-only placement keeps on the compute card when the call names none:
// render/wf-wan22-i2v.mjs WAN_RESIDENT_GB_DEFAULT (a test pins the two together).
const wanResidentDefaultGiB = 3.0

// wanComputeContextGiB is a margin the compute card keeps free beyond the activations, for the CUDA context and the driver: CHOSEN, not measured (the
// 12.2 above is the card's total in use, so it already holds a context; the film-size run left 0.7 GiB free at its peak and this keeps 0.5 of it).
// render/wan-multicard.mjs WAN_COMPUTE_CONTEXT_GIB (a test pins the two together). With it a 15.9 GiB card takes 3.2 GiB of an expert resident at
// film size, the runner's own ceiling (15.9 - 12.2 - 0.5); only a 3.0 GiB share was ever run.
const wanComputeContextGiB = 0.5

// wanStorageOverheadGiB is what the storage card holds besides the donor blocks of the expert in use: the VAE (0.24 GiB), the CUDA
// context and the allocator's slack. Measured on the benchmark pair: the storage card peaked at 11.1 GiB (NVML) with 10.3 GiB of donor
// blocks (the 13.3 GiB expert less its 3 GiB resident share), so 0.8.
const wanStorageOverheadGiB = 0.8

// ltxResidentDefaultGiB is the share of the LTX-2.5 DiT the card-only placement keeps on the compute card when the call names none:
// render/wf-ltx25-i2v.mjs LTX25_RESIDENT_GB_DEFAULT. Measured on one run at 1280x704x121: the compute card peaked at 11.54 GiB, the storage card at 12.71.
// On three cards (2026-11-28, the same clip, a 9 GiB share) the peaks were 11.06 GiB on the compute card and 11.09 and 6.50 GiB on the two storage cards. The runner lowers a share the call does not name to
// what the clip leaves the compute card, down to 0 at 1920x1088x481, so this default is the figure it starts from and no more.
const ltxResidentDefaultGiB = 9.0

// The WAN-Animate-2 card-only placement's figures (render/comfy-animate.mjs --placement multicard; render/wan-multicard.mjs ANIMATE_*, which states the arithmetic and which of them are
// file sizes and which are chosen). NO animate run was ever made on two cards, so every figure but the file sizes is a choice, and the Detail of the Need says so. The activations are the
// default clip's (482x854x81 = 36,828 tokens at 0.20 GiB per thousand, 7.4 GiB): this sizing reads no geometry, like the Wan one above, and the runner refuses a share its own geometry
// cannot hold before ComfyUI starts. The two files the graph puts beside the donor blocks on the storage card are clip_vision_h (1.18 GiB) and the Wan VAE (0.24 GiB), rounded up.
const (
	animateResidentDefaultGiB = 5.0
	animateActivationsGiB     = 7.4
	animateClipVisionGiB      = 1.2
	animateVAEGiB             = 0.3
)

// ltxUpscalerGiB is the x2 latent upscaler (0.93 GiB), which has no device input and loads on the compute card; ltxStorageVAEsGiB is the video and audio VAE
// (1.37 + 0.34 GiB, rounded up), which the graph puts on the storage card. render/wan-multicard.mjs LTX_UPSCALER_GIB and LTX_STORAGE_VAES_GIB.
// The LTX-2.5 stages leave the sampler's activations out (about 1.6 GiB with the context at 1280x704x121, unmeasured above it), so this sizing and the
// runner's check judge the weights alone.
const (
	ltxUpscalerGiB    = 1.0
	ltxStorageVAEsGiB = 1.8
)

// LTXMaxCards is the most cards the card-only LTX-2.5 placement takes: render/wan-multicard.mjs LTX_MAX_CARDS. More than two cards add storage for the DiT's donor blocks, never compute:
// one card (the largest) computes and the others hold the rest of the DiT, with both VAEs on the last of them. Every other card-only recipe runs on exactly two cards.
const LTXMaxCards = 4

// CardOnly is the card-only placement a call asked for (--wan-placement multicard on the Wan 2.2 graph, or on the LTX-2.5 one), and what the call says about it.
type CardOnly struct {
	// LTX is true for the LTX-2.5 graph: one DiT (not two experts) split over the pair with the compute card first, sized by ltx* above.
	LTX bool
	// Animate is true for the WAN-Animate-2 graph (--placement multicard on render/comfy-animate.mjs): one int8 DiT split over the pair with the compute card first, sized by animate* above.
	Animate bool
	// ResidentGiB is --wan-resident-gb: the share of each expert (of the DiT, for LTX) kept on the compute card; 0 is the family's default.
	ResidentGiB float64
	// ResidentNamed says the call named that share (--wan-resident-gb, or videogen_wan_resident_gb / wan_resident_gb with a value) and did not leave it to the family's default. It
	// matters on three or four cards for LTX-2.5 only: the runner lowers an UNNAMED share to what the clip leaves the compute card, so the storage cards are sized on the whole DiT
	// then, and on the named share when there is one (ltxStorageShare).
	ResidentNamed bool
	// SageAttention is true when COMFY_EXTRA_ARGS carries --use-sage-attention (or an argparse prefix of it): the runner then sizes the compute card's
	// activations at wanActivationsSageGiB. Read from the process environment only (Facts.Env): an `env COMFY_EXTRA_ARGS=...` prefix inside the wrapped
	// command is not seen here, while the runner sees it.
	SageAttention bool
}

// estimate is the rule: the files the family loads, sized, and counted in full when together they
// do not fit the card. files are what the binding names (mediacap's tables); family picks the
// documented fallbacks and the roles the family is known to load.
func estimate(family string, files []mediacap.ModelFile, f Facts) (Need, bool) {
	return estimateWith(family, files, f, nil)
}

// estimateWith is estimate for a call that may ask for the card-only Wan placement (co: --wan-placement multicard on the Wan 2.2
// graph). That placement does not stream weights from RAM: the two experts load one after the other (the first is gone before the
// second lands) and the text encoder is gone before the first expert, so what has to fit is the largest STAGE, on each of the TWO
// cards the lease holds: the compute card (the larger one here; see "which card computes" below) holds its resident share of the expert + the
// sampler's activations + the CUDA context and the
// other holds the donor blocks (the rest of the expert + the VAE and the CUDA context). When both fit, the call declares 0 (measured on two
// equal cards at film size: 15.18 and 10.86 GiB at the peak, 2.3 GiB of host growth over ComfyUI's idle). Anything that is not exactly that (one
// card, no table, a card too small for its stage, more than two cards for any graph but LTX-2.5) is the ordinary estimate, which counts the whole set.
// The LTX-2.5 graph also takes three or four cards (ltxManyCards): the largest computes and the others store.
func estimateWith(family string, files []mediacap.ModelFile, f Facts, co *CardOnly) (Need, bool) {
	roots := mediacap.ModelRoots(f.Cfg.ComfyDir)
	defaults := familySizes[family]
	stat := f.Stat
	if stat == nil {
		stat = defaultStat
	}
	var slots []slot
	have := map[mediacap.ModelRole]int{}
	for _, mf := range files {
		if mf.Role == mediacap.RoleOther {
			continue
		}
		s := slot{role: mf.Role, label: mf.Label, name: mf.Name}
		if n, ok := mediacap.ResolveModelFile(roots, mf, stat); ok {
			s.gib, s.from = float64(n)/gib, "file"
		} else if d := defaults[mf.Role]; len(d) > have[mf.Role] {
			s.gib, s.from = d[have[mf.Role]], "default"
		}
		have[mf.Role]++
		slots = append(slots, s)
	}
	// A role the family loads that the binding did not name (an unbound UNet, a text encoder with no
	// builder default): its documented size stands in for it.
	for role, sizes := range defaults {
		for i := have[role]; i < len(sizes); i++ {
			slots = append(slots, slot{role: role, label: string(role), gib: sizes[i], from: "default"})
		}
	}
	if len(slots) == 0 {
		return Need{}, false
	}
	var total float64
	defaulted := false
	var parts []string
	for _, s := range slots {
		if s.from == "" {
			return Need{}, false // a file of unknown size: no estimate, the caller takes the class default
		}
		total += s.gib
		if s.from == "default" {
			defaulted = true
		}
		parts = append(parts, fmt.Sprintf("%s %.1f", roleWord(s.role), s.gib))
	}
	src := SourceEstimate
	if defaulted {
		src = SourceFamilyDefault
	}
	set := strings.Join(parts, " + ")
	sageNote := "" // what a sage call that missed the card-only stages adds to the ordinary detail
	missNote := "" // what a call that asked for the card-only placement and did not get it adds to the ordinary detail: why, with the figures
	if co != nil && co.LTX && len(f.CardsGiB) > 2 && len(f.CardsGiB) <= LTXMaxCards {
		var expert float64
		for _, s := range slots {
			if s.role == mediacap.RoleDiffusion && s.gib > expert {
				expert = s.gib
			}
		}
		return ltxManyCards(src, family, set, total, f, co, expert), true
	}
	if co != nil && len(f.CardsGiB) == 2 {
		var expert float64
		for _, s := range slots {
			if s.role == mediacap.RoleDiffusion && s.gib > expert {
				expert = s.gib
			}
		}
		small, large := f.CardsGiB[0], f.CardsGiB[1]
		if small > large {
			small, large = large, small
		}
		// Which card computes: this sizing judges the compute stage against the LARGER card. The runner (render/wan-multicard.mjs chooseRoles) gives the role to
		// the larger card too, with two exceptions, and judges the stage against the card that computes. (1) Within 1 percent of one size the smaller card computes
		// when its board is faster (power.default_limit at least 1.25 times the other's): the gap is then at most 1 percent of the card (0.16 GiB at 16 GiB), so a
		// share at the film-size ceiling (3.2 GiB on a 15.9 GiB card) can be declared 0 here and refused by the runner's resident check on the smaller card: a
		// refusal before ComfyUI starts, never an out-of-memory run. The default share of 3 is unaffected. (2) WAN_COMPUTE_UUID can name the smaller card of ANY
		// pair (24 + 12 GiB too): the gap is then not bounded, and the runner's resident check refuses what that card cannot hold, again before ComfyUI starts. A card
		// list that says which card is which would close both; the lease's card list carries neither the board power nor the override.
		// The compute card is held to what was measured, its peak plus the context: --reserve-vram is ComfyUI's model-load margin, not an activation
		// ceiling, and with the film-size run's 12.2 GiB it would refuse the call that run measured (3.0 + 12.2 = 15.2 > 14.9). It stays the storage
		// card's margin.
		reserve := f.reserve()
		dflt, part := wanResidentDefaultGiB, "expert"
		if co.Animate {
			dflt, part = animateResidentDefaultGiB, "DiT"
		} else if co.LTX {
			dflt, part = ltxResidentDefaultGiB, "DiT"
		}
		if co.Animate {
			// The WAN-Animate-2 stages: the compute card holds its share of the DiT, the sampler's activations and the context; the storage card the rest of the DiT, clip_vision_h, the
			// VAE and the context. The text encoder is off the cards before the DiT lands (OffloadFreeAfterEncode), so it is no stage of either card.
			compute := co.ResidentGiB + animateActivationsGiB + wanComputeContextGiB
			storage := expert - co.ResidentGiB + animateClipVisionGiB + animateVAEGiB + wanStorageOverheadGiB
			if expert > 0 && small > 0 && storage <= small-reserve && compute <= large {
				return cardOnlyDeclares(Need{GiB: 0, Source: src, Detail: fmt.Sprintf("%s: the card-only placement (--placement multicard) on 2 leased cards (%.1f + %.1f GiB): the compute card holds %.1f GiB of the %.1f GiB DiT + %.1f GiB of the default clip's sampler activations + %.1f GiB of CUDA context = %.1f GiB (of the %.1f GiB card) and the storage card %.1f GiB of donor blocks + %.1f GiB of clip vision + %.1f GiB of VAE + %.1f GiB for the context = %.1f GiB (of %.1f usable), so each card fits its stage, the text encoder is taken off the cards before the DiT lands, and the weights are mapped read-only: no weights stream from RAM (sizes chosen, not measured: no animate run was made on two cards; the set is %s)", family, small, large, co.ResidentGiB, expert, animateActivationsGiB, wanComputeContextGiB, compute, large, expert-co.ResidentGiB, animateClipVisionGiB, animateVAEGiB, wanStorageOverheadGiB, storage, small-reserve, set)}, family, set, total, f, small, large, compute, storage, reserve), true
			}
			return fitToCard(src, family, set, total, f, cardOnlyMiss(family, part, co.ResidentGiB, dflt, expert, small, large, compute, storage, reserve)), true
		}
		if co.LTX {
			// The LTX-2.5 stages: the compute card holds its share of the DiT, the latent upscaler and the context; the storage card the rest of the DiT, both VAEs and the
			// context. The text encoder is off the cards before the DiT lands (OffloadFreeAfterEncode), so it is no stage. The activations are unmeasured and not in it.
			compute := co.ResidentGiB + ltxUpscalerGiB + wanComputeContextGiB
			storage := expert - co.ResidentGiB + ltxStorageVAEsGiB + wanStorageOverheadGiB
			if expert > 0 && small > 0 && storage <= small-reserve && compute <= large {
				return cardOnlyDeclares(Need{GiB: 0, Source: src, Detail: fmt.Sprintf("%s: the card-only placement (--wan-placement multicard) on 2 leased cards (%.1f + %.1f GiB): the compute card holds %.1f GiB of the %.1f GiB DiT + %.1f GiB of latent upscaler + %.1f GiB of CUDA context = %.1f GiB (of the %.1f GiB card; the sampler's activations are unmeasured and not counted) and the storage card %.1f GiB of donor blocks + %.1f GiB of VAEs + %.1f GiB for the context = %.1f GiB (of %.1f usable), so each card fits its stage, the text encoder is taken off the cards before the DiT lands, and the weights are mapped read-only: no weights stream from RAM (the set is %s)", family, small, large, co.ResidentGiB, expert, ltxUpscalerGiB, wanComputeContextGiB, compute, large, expert-co.ResidentGiB, ltxStorageVAEsGiB, wanStorageOverheadGiB, storage, small-reserve, set)}, family, set, total, f, small, large, compute, storage, reserve), true
			}
			return fitToCard(src, family, set, total, f, cardOnlyMiss(family, part, co.ResidentGiB, dflt, expert, small, large, compute, storage, reserve)), true
		}
		activations, activationsWord := wanActivationsGiB, "film-size activations"
		if co.SageAttention {
			activations, activationsWord = wanActivationsSageGiB, "film-size activations (sage attention)"
		}
		compute := co.ResidentGiB + activations + wanComputeContextGiB
		storage := expert - co.ResidentGiB + wanStorageOverheadGiB
		fitsStorage := expert > 0 && small > 0 && storage <= small-reserve
		if fitsStorage && compute <= large {
			return cardOnlyDeclares(Need{GiB: 0, Source: src, Detail: fmt.Sprintf("%s: the card-only placement (--wan-placement multicard) on 2 leased cards (%.1f + %.1f GiB): the compute card holds %.1f GiB of the %.1f GiB expert + %.1f GiB of %s + %.1f GiB of CUDA context = %.1f GiB (of the %.1f GiB card) and the storage card %.1f GiB of donor blocks + %.1f GiB for the VAE and the context = %.1f GiB (of %.1f usable), so each card fits its stage, and the weights are mapped read-only: no weights stream from RAM (the set is %s)", family, small, large, co.ResidentGiB, expert, activations, activationsWord, wanComputeContextGiB, compute, large, expert-co.ResidentGiB, wanStorageOverheadGiB, storage, small-reserve, set)}, family, set, total, f, small, large, compute, storage, reserve), true
		}
		missNote = cardOnlyMiss(family, part, co.ResidentGiB, dflt, expert, small, large, compute, storage, reserve)
		if co.SageAttention && fitsStorage {
			// Only the COMPUTE stage missed at the sage figure (the storage card fits its stage, so compute > large here). This sizing reads no geometry, so it holds the film's
			// 15.2 GiB for any clip: a smaller clip's partial share (the measured 65 frames at 2 GiB) lands here as the ordinary set, where it declared 0 before sage was read.
			// Say so, and how to state the real figure. When the storage card is the one that cannot hold its stage (or no expert file was found) the hint would blame the
			// geometry for a miss it did not cause, so it is withheld.
			sageNote = fmt.Sprintf("; --use-sage-attention in COMFY_EXTRA_ARGS sizes the activations at the film's %.1f GiB for any clip, so a smaller clip's partial share is declared the ordinary set here: --ram 0 states the real figure (it is not seen when COMFY_EXTRA_ARGS is set by an `env` prefix inside the wrapped command)", wanActivationsSageGiB)
		}
	} else if co != nil {
		runsOn := "exactly two"
		if co.LTX {
			runsOn = "two to four" // LTXMaxCards
		}
		missNote = fmt.Sprintf("; the card-only placement was asked for (--wan-placement multicard, videogen_placement), but it runs on %s leased cards and this lease reports %d, so the call declares the set", runsOn, len(f.CardsGiB))
	}
	return fitToCard(src, family, set, total, f, missNote+sageNote), true
}

// cardOnlyMiss is what a video (or animate) call that asked for the card-only placement and did not get it adds to the ordinary detail, so the line that
// declares the whole set also says the placement was asked for and why it was refused: the recipe, the two cards, each card's peak against the room it has,
// and, when the call's resident share (videogen_wan_resident_gb, the family's wan_resident_gb or --wan-resident-gb) is not the family's own, that share, because
// it is the one figure an operator sets that moves both peaks (the compute card holds it, the storage card the rest of the DiT, so a small share can push the
// remainder past what the smaller card holds while the family's default share fits). The compute card is judged against the whole larger card and the storage card
// against what is left of the smaller one after the runner's reserve, as estimateWith judges them. part is what the share is a share of (an expert, a DiT).
func cardOnlyMiss(family, part string, share, dflt, expert, small, large, compute, storage, reserve float64) string {
	head := "; the card-only placement was asked for (--wan-placement multicard, videogen_placement)"
	if expert <= 0 {
		return head + fmt.Sprintf(", but no %s file of %s could be sized for it, so the call declares the set", part, family)
	}
	if small <= 0 {
		return head + ", but a card of the lease reports no size, so the call declares the set"
	}
	why := fmt.Sprintf(" and %s does not fit the two leased cards (%.1f + %.1f GiB): the compute card would peak at %.1f GiB (of %.1f GiB) and the storage card at %.1f GiB (of %.1f GiB usable)", family, small, large, compute, large, storage, small-reserve)
	if math.Abs(share-dflt) > 1e-9 {
		why += fmt.Sprintf("; the call's resident share is %.1f GiB (videogen_wan_resident_gb, wan_resident_gb or --wan-resident-gb; the family's own is %.1f GiB), which leaves %.1f GiB of the %.1f GiB %s on the storage card", share, dflt, expert-share, expert, part)
	}
	return head + why + ", so the call declares the set"
}

// WindowsFigures is what a Windows host holds for one card-only render: HostGiB is the working set the call is admitted against and CommitGiB the system commit.
// SetGiB is the size of the weight set the run was made with (the figure fitToCard counts): the figures stand for a call whose set is no larger than that (within 5 percent),
// because the working set follows the files that are mapped. A larger set (a bf16 transformer in place of the int8 one) is unmeasured and keeps the ordinary estimate.
type WindowsFigures struct{ HostGiB, CommitGiB, SetGiB float64 }

// covers says whether the figures stand for a call whose weight set is total GiB.
func (w WindowsFigures) covers(total float64) bool { return w.SetGiB <= 0 || total <= w.SetGiB*1.05 }

// videoWindowsFigures maps a video or animate family (wan22, ltx25, wan-animate2) to what one card-only render of it measured on a Windows host. A family without an entry is
// unmeasured there: the 0 the card-only video and animate branches of estimateWith declare was measured on Linux nodes only (the read-only map's pages are clean file pages
// MemAvailable counts there). A figure gets in by one render of that family through the door on a Windows host (--wan-placement multicard, or --placement multicard for the animate
// graph), from a cold ComfyUI instance, read back from the footprint store's entry for the run (fleetnode.FootprintEntry): HostPeakGiB (private bytes peak) is the commit,
// HostResidentPeakGiB (resident peak) is the touched figure, both from the process-tree sampler. Until a family has its entry, a Windows host declares the ordinary estimate for it
// (cardOnlyDeclares). The same split image rows carry as WindowsHostGiB / WindowsCommitGiB (render/multicard-recipes.json).
//
// ltx25: 2026-11-10, a Windows host with two 16 GiB cards leased, the int8 22B distilled transformer (20.03 GiB) and the int8 text encoder (14.32 GiB), one 448x832 clip of 49
// frames from a cold instance: the process tree peaked at 23.0 GiB resident and 29.4 GiB of private bytes while the door declared 0. Rounded up to the next GiB. The calibration
// of a declaration against the recorded peaks (the pipeline's calibratedRAM) raises it from there when larger canvases record more.
var videoWindowsFigures = map[string]WindowsFigures{
	"ltx25": {HostGiB: 24, CommitGiB: 30, SetGiB: 34.35},
}

// cardOnlyDeclares is the declaration of a card-only video or animate call whose two cards each fit their stage (zero: the Need estimateWith has built, 0 host RAM). That 0 is a Linux
// figure. On Windows the map's pages sit in the working set while the DiT is copied to the card and WDDM commits the card allocations (a krea2 card-only image render held 27 GiB
// resident and 31 GiB of commit there), so a family with measured Windows figures declares them, stated, and any other keeps the ordinary estimate (fitToCard, the figure the call
// declares when the placement is not asked for) with the reason, until a run on Windows has measured it. A Linux host keeps zero as it was.
func cardOnlyDeclares(zero Need, family, set string, total float64, f Facts, small, large, compute, storage, reserve float64) Need {
	if f.goos() != "windows" {
		return zero
	}
	peaks := fmt.Sprintf("the compute card peaks at %.1f GiB (of %.1f GiB) and the storage card at %.1f GiB (of %.1f GiB usable)", compute, large, storage, small-reserve)
	if w, ok := videoWindowsFigures[family]; ok && w.covers(total) {
		return Need{GiB: w.HostGiB, CommitGiB: w.CommitGiB, CommitStated: true, Source: SourceMeasured,
			Detail: fmt.Sprintf("%s: the card-only placement on 2 leased cards (%.1f + %.1f GiB): %s; on a Windows host the read-only map's pages sit in the working set while the DiT is copied to the card and WDDM commits the card allocations, measured at %.1f GiB touched and %.1f GiB of commit (a Linux host declares 0 for the same call)", family, small, large, peaks, w.HostGiB, w.CommitGiB)}
	}
	return fitToCard(zero.Source, family, set, total, f, fmt.Sprintf("; the card-only placement was asked for (--wan-placement multicard, videogen_placement) and the recipe fits the two leased cards (%.1f + %.1f GiB): %s; but its 0 was measured on a Linux host and no run has measured what a Windows host holds for it (the read-only map's pages in the working set, the card allocations in commit), so the call declares the set until a run has (videoWindowsFigures)", small, large, peaks))
}

// videoWindowsFiguresMany is videoWindowsFigures for a call on three or four leased cards (LTX-2.5 only, LTXMaxCards).
//
// ltx25: 2026-11-28, a Windows workstation with three RTX 5060 Ti 16 GiB cards leased (two on 8 PCIe lanes, one on 4 lanes in an external dock), the int8 DiT (20.03 GiB) and the int8
// text encoder, one 1920x1088x481 clip (20 s at 24 fps) from a fresh instance: ComfyUI's working set peaked at 22.8 GiB for about 25 s while the text encoder was built (it is staged through
// host RAM and then released: 3.5 GiB during sampling and decode) and system commit rose by 45.5 GiB, because WDDM charges the card allocations to commit. Rounded up to the next GiB. A smaller
// clip holds less. No run was made on four cards: the weight bytes charged to commit are the same, so the three-card figures stand for four, and a measurement on four cards replaces them.
var videoWindowsFiguresMany = map[string]WindowsFigures{
	"ltx25": {HostGiB: 24, CommitGiB: 46, SetGiB: 34.35},
}

// ltxManyCards is estimateWith's card-only verdict for the LTX-2.5 graph on three or four leased cards (render/wan-multicard.mjs, LTX_MAX_CARDS). More cards add STORAGE for the DiT, never compute:
// the largest card computes (cuda:0) and the others hold the DiT's donor blocks, with both VAEs on the last of them. Two stages are judged, as the two-card rule judges its two:
//
//   - the compute card holds its share of the DiT, the latent upscaler and the CUDA context, against the whole card (as the two-card rule does); the share is co.ResidentGiB, which is the
//     family's default of 9 GiB when the call names none, so this stage is judged at the figure the runner starts from;
//   - the storage cards TOGETHER hold the rest of the DiT and both VAEs, each card less the runner's reserve and the context and slack (wanStorageOverheadGiB). The rest of the DiT is
//     the DiT less the share the call NAMED (co.ResidentNamed), and the whole DiT when it named none: the runner lowers an unnamed share to what the clip leaves the compute card, down to 0 for
//     the largest clip, so the whole DiT is the worst case the storage cards must be able to take. A share the call names is held as it is, and the runner refuses one the clip cannot use.
//
// When both fit, the call declares 0 on a non-Windows host (the weights are mapped read-only, nothing streams from RAM) and the measured Windows figures on a Windows host
// (videoWindowsFiguresMany). Anything else is the ordinary set, with the figures that missed. The compute card's activations are sized by the runner from the clip and are not counted here.
func ltxManyCards(src Source, family, set string, total float64, f Facts, co *CardOnly, expert float64) Need {
	cards := append([]float64(nil), f.CardsGiB...)
	sort.Sort(sort.Reverse(sort.Float64Slice(cards)))
	large, storageCards, smallest := cards[0], cards[1:], cards[len(cards)-1]
	reserve := f.reserve()
	var listing []string
	for _, c := range cards {
		listing = append(listing, fmt.Sprintf("%.1f", c))
	}
	cardList := fmt.Sprintf("%d leased cards (%s GiB)", len(cards), strings.Join(listing, " + "))
	head := "; the card-only placement was asked for (--wan-placement multicard, videogen_placement)"
	if expert <= 0 {
		return fitToCard(src, family, set, total, f, head+fmt.Sprintf(", but no DiT file of %s could be sized for it, so the call declares the set", family))
	}
	if smallest <= 0 {
		return fitToCard(src, family, set, total, f, head+", but a card of the lease reports no size, so the call declares the set")
	}
	compute := co.ResidentGiB + ltxUpscalerGiB + wanComputeContextGiB
	share, restWord := 0.0, fmt.Sprintf("the whole %.1f GiB DiT (the runner lowers an unnamed share to what the clip leaves the compute card, so this is the worst case)", expert)
	if co.ResidentNamed {
		share, restWord = co.ResidentGiB, fmt.Sprintf("%.1f GiB of the %.1f GiB DiT", expert-co.ResidentGiB, expert)
	}
	storage := expert - share + ltxStorageVAEsGiB
	var room float64
	for _, c := range storageCards {
		room += c - reserve - wanStorageOverheadGiB
	}
	peaks := fmt.Sprintf("the compute card peaks at %.1f GiB (of %.1f GiB) and the %d storage cards at %.1f GiB (of %.1f GiB usable together)", compute, large, len(storageCards), storage, room)
	if storage > room || compute > large {
		return fitToCard(src, family, set, total, f, head+fmt.Sprintf(" and %s does not fit the %s: %s, so the call declares the set", family, cardList, peaks))
	}
	if f.goos() == "windows" {
		if w, ok := videoWindowsFiguresMany[family]; ok && w.covers(total) {
			return Need{GiB: w.HostGiB, CommitGiB: w.CommitGiB, CommitStated: true, Source: SourceMeasured,
				Detail: fmt.Sprintf("%s: the card-only placement on %s: %s; on a Windows host the read-only map's pages sit in the working set while the DiT is copied to the cards and WDDM commits the card allocations, measured 2026-11-28 at 1920x1088x481 on three 16 GiB cards at a working set of 22.8 GiB while the text encoder is built and 45.5 GiB of system commit, declared as %.1f GiB touched and %.1f GiB of commit (a smaller clip holds less; a Linux host declares 0 for the same call)", family, cardList, peaks, w.HostGiB, w.CommitGiB)}
		}
		return fitToCard(src, family, set, total, f, head+fmt.Sprintf(" and the recipe fits the %s: %s; but its 0 was measured on a Linux host and no run has measured what a Windows host holds for this weight set (the read-only map's pages in the working set, the card allocations in commit), so the call declares the set until a run has (videoWindowsFiguresMany)", cardList, peaks))
	}
	return Need{GiB: 0, Source: src, Detail: fmt.Sprintf("%s: the card-only placement (--wan-placement multicard) on %s: the compute card (the largest) holds %.1f GiB of the %.1f GiB DiT + %.1f GiB of latent upscaler + %.1f GiB of CUDA context = %.1f GiB (of the %.1f GiB card; the sampler's activations are sized by the runner from the clip and not counted) and the %d storage cards together hold %s + %.1f GiB of VAEs = %.1f GiB (of %.1f GiB usable, each card less %.1f GiB of reserve and %.1f GiB for the context), so each stage fits, the text encoder is taken off the cards before the DiT lands, and the weights are mapped read-only: no weights stream from RAM (the set is %s)",
		family, cardList, co.ResidentGiB, expert, ltxUpscalerGiB, wanComputeContextGiB, compute, large, len(storageCards), restWord, ltxStorageVAEsGiB, storage, room, reserve, wanStorageOverheadGiB, set)}
}

// fitToCard is the one rule every weight-file estimate ends in (estimateWith, ForGraph): a set of files that together fit the
// card (the largest card of the lease, less the runner's reserve; equal fits) streams nothing from RAM and declares 0, and one that
// does not, or a card that is not known, declares the whole set, because ComfyUI stages the full file. label names what was sized
// (a family, the graph), set lists the files with their sizes, tail is appended to the does-not-fit detail.
func fitToCard(src Source, label, set string, total float64, f Facts, tail string) Need {
	usable := f.VRAMGiB - f.reserve()
	if f.VRAMGiB > 0 && total <= usable {
		return Need{GiB: 0, Source: src, Detail: fmt.Sprintf("%s: %s = %.1f GiB fits the %.1f GiB card (%.1f GiB usable), so no weights stream from RAM", label, set, total, f.VRAMGiB, usable)}
	}
	card := "an unknown card"
	if f.VRAMGiB > 0 {
		card = fmt.Sprintf("the %.1f GiB card (%.1f GiB usable)", f.VRAMGiB, usable)
	}
	return Need{GiB: total, Source: src, Detail: fmt.Sprintf("%s: %s = %.1f GiB does not fit %s, so the weights stream from RAM%s", label, set, total, card, tail)}
}

func roleWord(r mediacap.ModelRole) string {
	if r == mediacap.RoleTextEncoder {
		return "text encoder"
	}
	return "unet"
}

// ForRoute is the estimate for one route of the pipeline, from the EFFECTIVE binding of the call
// (the config after any named-family overlay). ok=false means the binding gave nothing to size.
func ForRoute(route Route, cfg config.Config, f Facts) (Need, bool) {
	f.Cfg = withDir(f.Cfg, cfg)
	switch route {
	case RouteImage:
		fam := strings.TrimSpace(cfg.ImageGenFamily)
		if fam == "" {
			fam = "sdxl"
		}
		return estimatePlaced(RouteImage, fam, mediacap.ImageModelFiles(cfg), f)
	case RouteEdit:
		fam := strings.TrimSpace(cfg.GenEditFamily)
		if fam == "" {
			fam = config.EditFamily2511
		}
		return estimatePlaced(RouteEdit, fam, mediacap.EditModelFiles(cfg), f)
	case RouteInpaint:
		return estimate("sdxl", mediacap.InpaintModelFiles(cfg), f)
	case RouteVideo:
		return ForVideo(cfg, "", f)
	case RouteAnimate:
		return estimate("wan-animate2", mediacap.AnimateModelFiles(cfg), f)
	case RouteMusic:
		// the card-only placement (musicgen_placement: multicard) is the "music" row of the recipe table; without it this is estimate exactly
		return estimatePlaced(RouteMusic, "acestep", mediacap.MusicModelFiles(), f)
	}
	return Need{}, false
}

// ForAnimateCardOnly is ForRoute(RouteAnimate) for a call that asked for the card-only placement (animategen_placement: multicard, which passes --placement multicard to
// render/comfy-animate.mjs): the stage rule estimateWith applies to the animate graph. residentGiB is --resident-gb (0 = the runner's default share, 5). Anything that is not exactly two
// cards each holding its stage is the ordinary estimate, which counts the whole set.
func ForAnimateCardOnly(cfg config.Config, residentGiB float64, f Facts) (Need, bool) {
	f.Cfg = withDir(f.Cfg, cfg)
	if residentGiB <= 0 {
		residentGiB = animateResidentDefaultGiB
	}
	return estimateWith("wan-animate2", mediacap.AnimateModelFiles(cfg), f, &CardOnly{Animate: true, ResidentGiB: residentGiB})
}

// ForVideo is the video route's estimate for the family that will render: renderFamily is the
// config-namespace family the pipeline resolved for the request ("" = this box's default family),
// and the files are the binding that family renders with (config.ResolveVideoFamilyBinding).
func ForVideo(cfg config.Config, renderFamily string, f Facts) (Need, bool) {
	return ForVideoWith(cfg, renderFamily, VideoOverrides{}, f)
}

// VideoOverrides are the weight files ONE video call names over its family's binding. The pipeline
// takes a per-request `transformer` (a caller can pick the bf16 LTX transformer for one hero render
// without a config edit, and the runner loads exactly that file), so the estimate has to size the file
// the render loads and not the one the config binds: a bf16 LTX-2.5 transformer is 39 GiB where the
// int8 default is 20, 19 GiB of under-declaration, more than twice the headroom, which let a second
// lane in while the first was still loading (the incident again; review of 2026-10-10). A field left
// empty keeps the binding's.
type VideoOverrides struct {
	Transformer, UnetHigh, UnetLow, TextEncoder string
}

// apply puts the named files over fb.
func (o VideoOverrides) apply(fb config.VideoFamilyBinding) config.VideoFamilyBinding {
	if v := strings.TrimSpace(o.Transformer); v != "" {
		fb.Transformer = v
	}
	if v := strings.TrimSpace(o.UnetHigh); v != "" {
		fb.UnetHigh = v
	}
	if v := strings.TrimSpace(o.UnetLow); v != "" {
		fb.UnetLow = v
	}
	if v := strings.TrimSpace(o.TextEncoder); v != "" {
		fb.TextEncoder = v
	}
	return fb
}

// ForVideoWith is ForVideo for a call that names weight files of its own: the family's binding with
// those files put over it.
func ForVideoWith(cfg config.Config, renderFamily string, over VideoOverrides, f Facts) (Need, bool) {
	return forVideo(cfg, renderFamily, over, f, nil)
}

// ForVideoCardOnly is ForVideoWith for a Wan 2.2 or LTX-2.5 call that asked for the card-only placement (videogen_placement: multicard, which passes
// --wan-placement multicard): the same stage rule command.go applies to the runner's own flags (estimateWith). residentGiB is --wan-resident-gb
// (0 = the runner's default share for the family: 3 for Wan, 9 for LTX), extraArgs the COMFY_EXTRA_ARGS the runner will see (sage attention, Wan only). Any other family is
// sized as ForVideoWith does.
func ForVideoCardOnly(cfg config.Config, renderFamily string, over VideoOverrides, residentGiB float64, extraArgs string, f Facts) (Need, bool) {
	return forVideo(cfg, renderFamily, over, f, &CardOnly{ResidentGiB: residentGiB, SageAttention: sageAttention(extraArgs)})
}

func forVideo(cfg config.Config, renderFamily string, over VideoOverrides, f Facts, co *CardOnly) (Need, bool) {
	f.Cfg = withDir(f.Cfg, cfg)
	fam := strings.TrimSpace(renderFamily)
	label := fam
	if label == "" {
		label = strings.TrimSpace(cfg.VideoGenFamily)
	}
	runner, fb := mediacap.VideoBinding(cfg, fam)
	family := videoFamily(label)
	if family != "wan22" && family != "ltx25" {
		co = nil // only the Wan 2.2 and LTX-2.5 graphs have the card-only placement
	}
	if co != nil {
		c := *co
		c.LTX = family == "ltx25"
		c.ResidentNamed = c.ResidentGiB > 0 // 0 is the family's default share: the call named none
		if c.ResidentGiB <= 0 {
			c.ResidentGiB = wanResidentDefaultGiB
			if c.LTX {
				c.ResidentGiB = ltxResidentDefaultGiB
			}
		}
		co = &c
	}
	return estimateWith(family, mediacap.VideoModelFilesFor(runner, over.apply(fb)), f, co)
}

// withDir keeps the facts' own ComfyDir when it has one, else the binding's.
func withDir(facts, binding config.Config) config.Config {
	if strings.TrimSpace(facts.ComfyDir) == "" {
		facts.ComfyDir = binding.ComfyDir
	}
	return facts
}

// videoFamily maps a videogen_family / --model word onto the family the runner builds (the runner
// renders anything it does not name as Wan 2.2).
func videoFamily(fam string) string {
	switch strings.TrimSpace(fam) {
	case "ltx25", "h3", "hunyuan", "ace":
		return strings.TrimSpace(fam)
	}
	return "wan22"
}

// ClassDefault is the media class default: the largest estimate over the render families this box
// binds (config), so it describes what THIS box can be asked to run. A route whose script is unset,
// or whose files cannot be sized, is not counted; a box that binds nothing declares 0.
//
// A binding on the "sdcpp" engine is left out ON PURPOSE: its weights are not in a ComfyUI model tree, and "does it
// fit the card" means nothing on a unified-memory iGPU. That is the image, animate and music routes by their engine
// keys and a video family by its binding's engine (the box's default family included); the edit route has no engine
// key and is always ComfyUI. So the class default of an sd.cpp-only node (and of the audio.cpp lanes, which take it
// too) is the largest COMFYUI family the box binds, an upper bound that is not its own size, and on a box that binds no
// ComfyUI family it is 0 (TestAnSdcppOnlyBoxDeclaresNothing pins that the CLASS DEFAULT is nothing there). The sd.cpp
// lanes do not stop at it (F60): they declare the larger of it and the weights they park themselves (ForSdcpp, wired in
// internal/pipeline sdcppDeclared), so on that box the `--offload-to-cpu` spill is inside the guard, as an estimate.
func ClassDefault(f Facts) Need {
	// A placement is a call's word, not the box's: the class default is the largest family this box binds in its ordinary placement.
	f.Placement, f.ResidentGiB, f.Megapixels = "", nil, 0
	cfg := f.Cfg
	if strings.TrimSpace(cfg.ComfyDir) == "" {
		return Need{Source: SourceNone, Detail: "no ComfyUI install is bound on this box, so there is no render family to size"}
	}
	var best Need
	bestLabel := ""
	consider := func(label string, n Need, ok bool) {
		if ok && n.GiB > best.GiB {
			best, bestLabel = n, label
		}
	}
	if cfg.ImageGenScript != "" && cfg.ImageGenEngine != "sdcpp" {
		n, ok := ForRoute(RouteImage, cfg, f)
		consider("image", n, ok)
		for _, fi := range cfg.ImageFamilies() {
			if fi.Default {
				continue
			}
			if fcfg, _, err := cfg.ResolveImageFamily(fi.Name); err == nil && fcfg.ImageGenEngine != "sdcpp" {
				n, ok := ForRoute(RouteImage, fcfg, f)
				consider("image family "+fi.Name, n, ok)
			}
		}
	}
	if cfg.GenEditScript != "" {
		n, ok := ForRoute(RouteEdit, cfg, f)
		consider("edit", n, ok)
		for _, fi := range cfg.EditFamilies() {
			if fi.Default {
				continue
			}
			if fcfg, _, err := cfg.ResolveEditFamily(fi.Name); err == nil {
				n, ok := ForRoute(RouteEdit, fcfg, f)
				consider("edit family "+fi.Name, n, ok)
			}
		}
	}
	if cfg.VideoGenScript != "" {
		// A family on the sdcpp engine renders through sd-cli, not this tree (the box's default family may be one).
		if !cfg.SdcppVideoFamily(cfg.VideoGenFamily) {
			n, ok := ForRoute(RouteVideo, cfg, f)
			consider("video", n, ok)
		}
		// A named family renders with ITS binding (ResolveVideoFamilyBinding), and that is chosen
		// against the box's own default family, so the config is passed as it is and the family by name:
		// making the name the default family would hand every name the flat videogen_* keys.
		for name := range cfg.VideoGenFamilies {
			if cfg.SdcppVideoFamily(name) {
				continue
			}
			n, ok := ForVideo(cfg, name, f)
			consider("video family "+name, n, ok)
		}
	}
	if cfg.AnimateGenScript != "" && cfg.AnimateGenEngine != "sdcpp" {
		n, ok := ForRoute(RouteAnimate, cfg, f)
		consider("animate", n, ok)
	}
	if cfg.MusicGenScript != "" && cfg.MusicGenEngine != "sdcpp" {
		n, ok := ForRoute(RouteMusic, cfg, f)
		consider("music", n, ok)
	}
	if bestLabel == "" {
		return Need{Source: SourceNone, Detail: "this box binds no render family whose weights could be sized"}
	}
	return Need{GiB: best.GiB, Source: SourceClassDefault, Detail: fmt.Sprintf("the largest render family this box binds is %s: %s", bestLabel, best.Detail)}
}

// SdcppFile is one weight file an sd.cpp call loads: where the binding names it (Label, a config key) and the full path.
type SdcppFile struct{ Label, Path string }

// OffloadToCPUFlag is the sd.cpp flag that parks the weights in host RAM and stages them to the device as they are needed
// (sanctioned spill: all compute stays on the device, config.sanctionedSpillFlags).
const OffloadToCPUFlag = "--offload-to-cpu"

// ForSdcpp is the host RAM an sd.cpp call parks (F60): with --offload-to-cpu among its extra args, every distinct weight file
// its binding names, in full (the diffusion model, a high-noise expert, the text encoders, the VAE); without it the weights go
// straight to the device and nothing is parked. A file whose size cannot be read (missing, or empty) does not take the whole
// estimate with it: the files that can be sized are summed, Need.Unsized names the rest and the detail says the figure is a
// lower bound, because the class default is 0 on an sd.cpp-only box and dropping the estimate over one mistyped path put the
// whole spill back outside the brake in silence (0.180 hardening). ok is false when the binding names no file or none of them
// can be sized: there is no number to declare, and the caller keeps the class default it had (Unsized still names the files,
// so the caller can say why).
//
// It is an ESTIMATE, from the files' sizes, and says so: sd.cpp may hold a little more (compute buffers) or stage lazily, and
// nothing here has been measured on a node. The footprint store raises the declaration to what the lane's runs were measured
// to hold once three exist (internal/pipeline calibratedRAM), as it does for a ComfyUI family.
func ForSdcpp(family string, files []SdcppFile, extraArgs []string, f Facts) (Need, bool) {
	stat := f.Stat
	if stat == nil {
		stat = defaultStat
	}
	if stat == nil {
		stat = osStat
	}
	var uniq []SdcppFile
	seen := map[string]bool{}
	for _, sf := range files {
		p := strings.TrimSpace(sf.Path)
		if p == "" || seen[p] {
			continue
		}
		seen[p] = true
		uniq = append(uniq, SdcppFile{Label: sf.Label, Path: p})
	}
	if len(uniq) == 0 {
		return Need{}, false
	}
	offload := false
	for _, a := range extraArgs {
		if strings.TrimSpace(a) == OffloadToCPUFlag {
			offload = true
		}
	}
	if !offload {
		return Need{GiB: 0, Source: SourceEstimate, Detail: fmt.Sprintf("%s: sd.cpp without %s loads its weights straight to the device, so nothing is parked in RAM", family, OffloadToCPUFlag)}, true
	}
	var total float64
	var parts, unsized []string
	for _, sf := range uniq {
		n, ok := stat(sf.Path)
		if !ok || n <= 0 {
			unsized = append(unsized, sf.Label)
			continue
		}
		g := float64(n) / gib
		total += g
		parts = append(parts, fmt.Sprintf("%s %.1f", path.Base(strings.ReplaceAll(sf.Path, `\`, "/")), g))
	}
	missing := strings.Join(unsized, ", ")
	if len(parts) == 0 {
		return Need{Unsized: missing}, false
	}
	if missing != "" {
		return Need{GiB: total, Source: SourceEstimate, Unsized: missing,
			Detail: fmt.Sprintf("%s: sd.cpp parks at least %s = %.1f GiB in RAM with %s (a lower bound: %s could not be sized and is not counted; an estimate from the files' sizes, not a measurement: measured runs raise it after three)", family, strings.Join(parts, " + "), total, OffloadToCPUFlag, missing)}, true
	}
	return Need{GiB: total, Source: SourceEstimate,
		Detail: fmt.Sprintf("%s: sd.cpp parks %s = %.1f GiB in RAM with %s (an estimate from the files' sizes, not a measurement: measured runs raise it after three)", family, strings.Join(parts, " + "), total, OffloadToCPUFlag)}, true
}

// osStat is the real file size, for a Facts with no seam.
func osStat(p string) (int64, bool) {
	fi, err := os.Stat(p)
	if err != nil || fi.IsDir() {
		return 0, false
	}
	return fi.Size(), true
}

// Request is what the CLI knows about a reservation when it resolves the need.
type Request struct {
	// Explicit is `gpu reserve --ram` when it was given (a pointer, because 0 is a value).
	Explicit *float64
	Class    gpulease.Class
	// Args is the wrapped command (nil for a detached reservation).
	Args []string
}

// DefaultSeatHostGiB is the host RAM an agent seat is assumed to hold when the node's config does not say
// (agent_seat_host_ram_gib). An unknown seat is not "fits": 0 would let a warm-back load a seat the host may
// not have room for, which is how a seat's host footprint went uncounted on 2026-09-10. The figure is CHOSEN, not
// measured on any node and NOT the largest on record: it is a vLLM pair seat's ~13 GiB of process plus 8 GiB of
// staged KV cache (from the project notes of 2026-09-10, not re-measured here), against ~12 GiB resident for a
// 35B-class MoE seat with spilled experts. The 2026-09-10 incident itself recorded a LARGER figure, 44 GB of host
// RAM for a seat; the note that carries the 44 GB attributes it to LMCache staging plus page cache, and whether the
// page-cache part is memory the OS can drop is not verified here, so which of the two a warm-back should be held to
// is not settled. What is: with the key unset the warm-back is admitted against 21 GiB, below the incident's figure,
// so a node that runs a seat must state its own measured footprint before it relies on that check. A seat smaller
// than the default costs a warm-back that waits for room it did not need; a larger one that is not configured is the gap.
const DefaultSeatHostGiB = 21.0

// SeatNeed is the host RAM the agent seat needs once loaded: the node's own figure when its config states one
// (agent_seat_host_ram_gib), else DefaultSeatHostGiB. It is never 0: a seat whose footprint is unknown is
// held to the chosen default (fail closed, though below the 44 GB the 2026-09-10 incident recorded), because a
// load the guard cannot size is the one it must not wave through. A node that also states the seat's commit
// (agent_seat_host_commit_gib, read only with the ram figure) gets a need whose commit is stated: it is judged against the OS
// commit limit, and the ram figure is then the touched set alone.
func SeatNeed(cfg config.Config) Need {
	if g, c := cfg.AgentSeatHostRAMGiB, cfg.AgentSeatHostCommitGiB; g > 0 && c > 0 {
		return Need{GiB: g, CommitGiB: c, CommitStated: true, Source: SourceSeat, Detail: "the node's agent_seat_host_ram_gib and agent_seat_host_commit_gib"}
	}
	if g := cfg.AgentSeatHostRAMGiB; g > 0 {
		return Need{GiB: g, Source: SourceSeat, Detail: "the node's agent_seat_host_ram_gib"}
	}
	return Need{GiB: DefaultSeatHostGiB, Source: SourceSeatDefault, Detail: "the agent seat's host footprint is not configured (agent_seat_host_ram_gib), so a chosen 21 GiB is assumed: not a measurement, and below the 44 GB the 2026-09-10 incident recorded, so state the seat's own measured figure in agent_seat_host_ram_gib"}
}

// SeatMinRuns is how many measured cold loads of the seat must exist before the measured figures replace the config's
// in both directions. It is the footprint store's own hostPeakMinRuns (internal/pipeline), the fewest that lets one
// outlier be seen against two others.
const SeatMinRuns = 3

// SeatNeedMeasured is SeatNeed once the harness has measured cold loads of the seat (internal/seatmeasure): the working set
// the load took from the available memory and the commit charge it added, both at the store's 90th percentile of the
// recent loads, over runs loads. The config's agent_seat_host_ram_gib and agent_seat_host_commit_gib are then the SEED, the
// figures a seat that has not been measured is held to.
//
//   - runs == 0 (or no usable measurement): exactly SeatNeed(cfg), so a node that never measured its seat behaves as it did.
//   - fewer than SeatMinRuns loads: each quantity is the larger of the seed and the measurement. Where the config states no
//     seed the working set's floor is DefaultSeatHostGiB, the figure such a seat was held to before it was measured, and the
//     commit is the measurement. One or two loads are one or two readings of a number the desk moves by several GiB a
//     minute, and a measurement that is low must not wave through what the node's own statement, or the default, refused.
//   - SeatMinRuns loads or more: the measurement replaces the seed in both directions. On the reference 3-card Windows box
//     three loads raised the commit by 55.3, 53.4 and 54.0 GiB and lowered the available memory by 32.2, 30.7 and 33.4 GiB
//     against a seed of 36 and 61, so a seed can be wrong either way.
//
// The commit is always stated (it is judged against the OS commit limit where one is enforced, and the working set is then the
// touched figure alone).
func SeatNeedMeasured(cfg config.Config, touchedP90, commitP90 float64, runs int) Need {
	if runs <= 0 || commitP90 <= 0 {
		return SeatNeed(cfg)
	}
	var seedTouch, seedCommit float64
	if cfg.AgentSeatHostRAMGiB > 0 {
		seedTouch = cfg.AgentSeatHostRAMGiB
		seedCommit = max(cfg.AgentSeatHostCommitGiB, 0)
	}
	touch, commit := touchedP90, commitP90
	if touch <= 0 { // a load recorded with no resident reading: the working set is not measured, the seed (or the default) stands
		touch = seedTouch
		if touch <= 0 {
			touch = DefaultSeatHostGiB
		}
	}
	if runs < SeatMinRuns {
		floor := seedTouch
		if floor <= 0 {
			floor = DefaultSeatHostGiB
		}
		touch, commit = max(touch, floor), max(commit, seedCommit)
	}
	seed := fmt.Sprintf("the config states none, so the default %.0f GiB is the working set's floor until then", DefaultSeatHostGiB)
	if runs >= SeatMinRuns {
		seed = "the config states none"
	}
	if seedTouch > 0 {
		seed = fmt.Sprintf("the config's figures %.1f / %.1f GiB are the seed", seedTouch, seedCommit)
		if seedCommit <= 0 {
			seed = fmt.Sprintf("the config's figure %.1f GiB (no commit) is the seed", seedTouch)
		}
	}
	rule := ""
	if runs < SeatMinRuns {
		rule = fmt.Sprintf(", each held at the larger of the measurement and the seed until %d loads exist", SeatMinRuns)
	}
	return Need{GiB: touch, CommitGiB: commit, CommitStated: true, Source: SourceMeasured,
		Detail: fmt.Sprintf("measured over %d cold loads of this seat (touched %.1f GiB, commit %.1f GiB at the 90th percentile)%s; %s", runs, touchedP90, commitP90, rule, seed)}
}

// Resolve is the order in the package comment: explicit, a recognised render call, the media class
// default, nothing.
func Resolve(r Request, f Facts) Need {
	if r.Explicit != nil {
		v := math.Max(*r.Explicit, 0)
		return Need{GiB: v, Source: SourceExplicit, Detail: "stated with --ram"}
	}
	call, recognised := ParseRenderCall(r.Args)
	if recognised {
		if n, ok := call.Estimate(f); ok {
			return n
		}
	}
	// A render helper whose weights cannot be sized (a --graph the lease cannot read or size in full, a
	// family the table does not know) is media work whatever the lease is called: it takes the class
	// default, not the 0 a text lease would.
	if recognised || r.Class == gpulease.ClassMedia {
		return ClassDefault(f)
	}
	return Need{Source: SourceNone, Detail: "a " + string(r.Class) + " lease declares no host RAM"}
}

// scriptBase is the lower-cased file name of a path written with either separator.
func scriptBase(p string) string {
	return strings.ToLower(path.Base(strings.ReplaceAll(p, `\`, "/")))
}
