package config

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
)

// bindingTrapSeen holds the binding-trap warnings this process already said. Load runs once per consumer, not once per process (`gpu status` loads the
// config five times), and each load re-checked the bindings and said every warning again; a warning is said once per process, like remoteEndpointNoteOnce.
var bindingTrapSeen sync.Map

// bindingTrapSink writes each distinct warning line once per process: warnings are written a line per Write, so the line is the key.
type bindingTrapSink struct{ w io.Writer }

func (s bindingTrapSink) Write(p []byte) (int, error) {
	if _, seen := bindingTrapSeen.LoadOrStore(string(p), true); seen {
		return len(p), nil
	}
	return s.w.Write(p)
}

// warnMediaGenBindingTrapsTo carries the body with an injectable sink so the
// warnings are testable. The wrapper above keeps the production call site
// unchanged. It covers BOTH pooled media seats: the video seat carries the
// identical MultiGPU #191 requirement as the image one, and warning on only one
// of them meant a pooled video seat could silently un-pool with no signal.
func warnMediaGenBindingTrapsTo(c Config, w io.Writer) {
	warnImageBindingTo(c, w, "")
	warnEditBindingTo(c, w, "")
	warnMusicBindingTo(c, w)
	warnAnimateBindingTo(c, w)
	// The pooled VIDEO seat carries the IDENTICAL MultiGPU #191 requirement
	// (docs/tiers/blackwell-2x16.md; render/wf-ltx25-i2v.mjs). Un-pooled, an
	// int8 DiT that upcasts to ~39 GB at compute no longer fits the virtual pool
	// it was measured against, so the render OOMs or silently loads single-card.
	// Warn-only, same reasoning as the image case: a manually-started server may
	// carry the flag, so an absent env var is a smell rather than proof.
	if c.VideoGenPoolVvramGB > 0 {
		switch {
		case c.ComfyDynamicVRAM == "on":
			fmt.Fprintln(w, "warning: comfy_dynamic_vram is on while the video seat pools (videogen_pool_vvram_gb) — ComfyUI DynamicVRAM silently un-pools every safetensor DisTorch2 load (MultiGPU #191); set it off (or \"\") on a pooled box")
		case !c.DynamicVRAMDisabled():
			fmt.Fprintln(w, "warning: pooled video seat configured but COMFY_EXTRA_ARGS does not carry --disable-dynamic-vram — ComfyUI DynamicVRAM silently un-pools every safetensor DisTorch2 load (MultiGPU #191) unless the launch carries the flag some other way (comfy_dynamic_vram \"off\" or comfy_extra_args)")
		}
		if c.ComfyCudaDevice != "" {
			fmt.Fprintf(w, "warning: comfy_cuda_device %q is not applied to the pooled video seat — its pool keys (videogen_pool_compute/donor) place it; the pin applies to the single-card routes only\n", c.ComfyCudaDevice)
		}
	}
	// Every named family is checked as the binding it resolves to, with its name in
	// front, so a family's own traps are as loud as the default binding's. An overlay
	// that does not resolve is skipped here: the load refuses it by name right after.
	for _, name := range sortedFamilyNames(c.ImageGenFamilies) {
		if cp, _, _, err := applyOverlay(c, name, c.ImageGenFamilies[name], imageOverlay); err == nil {
			warnImageBindingTo(cp, w, fmt.Sprintf("imagegen_families[%q]: ", name))
		}
	}
	for _, name := range sortedFamilyNames(c.GenEditFamilies) {
		if cp, _, _, err := applyOverlay(c, name, c.GenEditFamilies[name], editOverlay); err == nil {
			warnEditBindingTo(cp, w, fmt.Sprintf("gen_edit_families[%q]: ", name))
		}
	}
}

// DynamicVRAMDisabled reports whether a ComfyUI launched for this binding runs with
// dynamic VRAM off: comfy_dynamic_vram decides when set, else the extra args do
// (comfy_extra_args, else the inherited COMFY_EXTRA_ARGS env — the seam the runner
// itself falls back to).
func (c Config) DynamicVRAMDisabled() bool {
	switch c.ComfyDynamicVRAM {
	case "off":
		return true
	case "on":
		return false
	}
	extra := c.ComfyExtraArgs
	if extra == "" {
		extra = os.Getenv("COMFY_EXTRA_ARGS")
	}
	return strings.Contains(extra, "--disable-dynamic-vram")
}

// ComfyReserveVRAM is the --reserve-vram a ComfyUI launched for this binding runs with when the extra args carry one
// (comfy_extra_args, else the inherited COMFY_EXTRA_ARGS env, the same source DynamicVRAMDisabled reads): the LAST
// `--reserve-vram v` or `--reserve-vram=v` token, because the extras are the tail of the launch argv and the runner's
// own token before them loses. ok is false when the extras carry none; a token with no readable number reports ok with 0.
func (c Config) ComfyReserveVRAM() (v float64, ok bool) {
	extra := c.ComfyExtraArgs
	if extra == "" {
		extra = os.Getenv("COMFY_EXTRA_ARGS")
	}
	toks := strings.Fields(extra)
	for i, t := range toks {
		var val string
		switch {
		case t == "--reserve-vram":
			if i+1 < len(toks) {
				val = toks[i+1]
			}
		case strings.HasPrefix(t, "--reserve-vram="):
			val = strings.TrimPrefix(t, "--reserve-vram=")
		default:
			continue
		}
		ok = true
		v, _ = strconv.ParseFloat(val, 64)
	}
	return v, ok
}

// warnImageBindingTo carries the image seat's traps for one (effective) binding.
// where is "" for the default binding (the message text is unchanged from before the
// families existed) or `imagegen_families["x"]: ` for a named family.
func warnImageBindingTo(c Config, w io.Writer, where string) {
	if c.ImageGenFamily == "krea2" && (c.ImageGenSteps > 0) != (c.ImageGenCFG > 0) {
		fmt.Fprintf(w, "warning: %simagegen_steps/imagegen_cfg are half-bound (%d / %g) on the krea2 seat — the render route rejects the half-pair and EVERY render will defer; bind both (turbo recipe: 8 / 1.0) or neither\n",
			where, c.ImageGenSteps, c.ImageGenCFG)
	}
	if c.ImageGenFamily == FamilyQwenImage21 && (c.ImageGenSteps > 0) != (c.ImageGenCFG > 0) {
		fmt.Fprintf(w, "warning: %simagegen_steps/imagegen_cfg are half-bound (%d / %g) on the qwen-image-2.1 binding — the render route rejects the half-pair and EVERY render will defer; bind both (official recipe: 40 / 1.0) or neither\n",
			where, c.ImageGenSteps, c.ImageGenCFG)
	}
	if c.ImageGenSchedule != "" && c.ImageGenFamily != FamilyQwenImage21 {
		fmt.Fprintf(w, "warning: %simagegen_schedule %q is set but imagegen_family is %q — only the qwen-image-2.1 graph reads a schedule; the flag is parsed and never consulted\n",
			where, c.ImageGenSchedule, c.ImageGenFamily)
	}
	if c.ImageGenUpsampler != "" && c.ImageGenFamily != FamilyFlux3Klein {
		fmt.Fprintf(w, "warning: %simagegen_upsampler %q is set but imagegen_family is %q — only the flux3-klein binding runs a prompt upsampler; the key is parsed and never consulted\n",
			where, c.ImageGenUpsampler, c.ImageGenFamily)
	}
	if c.ImageGenFamily == FamilyFlux3Klein && c.ImageGenEngine == "sdcpp" && upsamplerIsFile(strings.TrimSpace(c.ImageGenUpsampler)) {
		fmt.Fprintf(w, "warning: %simagegen_upsampler %q names a file on the sd.cpp engine, which has no graph to run it in — name a llama-swap model this node serves; every render goes out without an upsampler until then\n",
			where, c.ImageGenUpsampler)
	}
	if c.ImageGenFamily == FamilyFlux3Klein && c.ImageGenEngine != "sdcpp" && (c.ImageGenSteps > 0) != (c.ImageGenCFG > 0) {
		fmt.Fprintf(w, "warning: %simagegen_steps/imagegen_cfg are half-bound (%d / %g) on the flux3-klein binding — the render route rejects the half-pair and EVERY render will defer; bind both (distilled: 16 / 1.0, Base: 50 / 3.5) or neither\n",
			where, c.ImageGenSteps, c.ImageGenCFG)
	}
	if c.GenEditSchedule != "" && c.GenEditFamily != FamilyQwenImage21 {
		fmt.Fprintf(w, "warning: %sgen_edit_schedule %q is set but gen_edit_family is %q — only the qwen-image-2.1 edit graph reads a schedule; the flag is parsed and never consulted\n",
			where, c.GenEditSchedule, c.GenEditFamily)
	}
	if where == "" && c.ImageGenFamily == FamilyQwenImage21 {
		fmt.Fprintln(w, "warning: imagegen_family is qwen-image-2.1 on the DEFAULT image binding — ADR 0058 ships it only as a named imagegen_families opt-in; every un-named request on this box now renders it")
	}
	poolAux := c.ImageGenPoolCompute != "" || c.ImageGenPoolDonor != ""
	if c.ImageGenPoolVvramGB < 0 {
		fmt.Fprintf(w, "warning: %simagegen_pool_vvram_gb %g is negative — no pool flag is emitted and the seat renders SINGLE-GPU despite the pool config\n", where, c.ImageGenPoolVvramGB)
	} else if poolAux && c.ImageGenPoolVvramGB == 0 {
		fmt.Fprintf(w, "warning: %simagegen_pool_compute/donor are set but imagegen_pool_vvram_gb is 0 — pooling never engages and the seat renders SINGLE-GPU; set the vvram GiB to pool\n", where)
	}
	if c.ImageGenPoolVvramGB > 0 && c.ImageGenFamily != "krea2" {
		fmt.Fprintf(w, "warning: %simagegen_pool_vvram_gb is set but imagegen_family is %q — pooled loading is wired for the krea2 family only; the flags are parsed and never consulted\n", where, c.ImageGenFamily)
	}
	if c.ImageGenPoolVvramGB > 0 {
		switch {
		case c.ComfyDynamicVRAM == "on":
			fmt.Fprintf(w, "warning: %scomfy_dynamic_vram is on while the image seat pools (imagegen_pool_vvram_gb) — ComfyUI DynamicVRAM silently un-pools every safetensor DisTorch2 load (MultiGPU #191); set it off (or \"\") on a pooled binding\n", where)
		case !c.DynamicVRAMDisabled():
			fmt.Fprintf(w, "warning: %spooled image seat configured but COMFY_EXTRA_ARGS does not carry --disable-dynamic-vram — ComfyUI DynamicVRAM silently un-pools every safetensor DisTorch2 load (MultiGPU #191) unless the launch carries the flag some other way (comfy_dynamic_vram \"off\" or comfy_extra_args)\n", where)
		}
		if c.ComfyCudaDevice != "" {
			fmt.Fprintf(w, "warning: %scomfy_cuda_device %q is not applied to the pooled image seat — its pool keys (imagegen_pool_compute/donor) place it; the pin applies to the single-card routes only\n", where, c.ComfyCudaDevice)
		}
	}
	if c.ImageMulticard() {
		fam := c.ImageGenFamily
		if fam == "" {
			fam = "sdxl"
		}
		if !imageRecipeFamilies[fam] {
			fmt.Fprintf(w, "warning: %simagegen_placement is multicard but imagegen_family is %q — it has no card-only recipe (render/multicard-recipes.json: %s on the image route), so EVERY render will be refused before a lease is spent; unset the placement or bind a family that has a recipe\n", where, fam, sortedKeys(imageRecipeFamilies))
		}
		if c.ImageGenEngine == "sdcpp" {
			fmt.Fprintf(w, "warning: %simagegen_placement is multicard but imagegen_engine is \"sdcpp\" — the card-only placement is a ComfyUI placement; the sd.cpp runner never reads it\n", where)
		}
		if c.ImageGenPoolVvramGB > 0 || c.ImageGenPoolCompute != "" || c.ImageGenPoolDonor != "" {
			fmt.Fprintf(w, "warning: %simagegen_pool_vvram_gb/compute/donor are ignored under imagegen_placement multicard — a pooled seat is another placement; the card-only recipe places the DiT itself\n", where)
		}
		warnMulticardLaunchTo(c, w, where, "imagegen_placement", "image")
	}
}

// warnMulticardLaunchTo carries the launch trap both multicard seats share: the host that cannot lease the two cards at all. key and seat name the binding in
// the message. The two settings the card-only launch ignores are not traps (the flat values still serve the single-card routes): MulticardLaunchNotes says them, in doctor.
func warnMulticardLaunchTo(c Config, w io.Writer, where, key, seat string) {
	if !c.GPUCardScopedLeases {
		noun := "render"
		switch seat {
		case "edit":
			noun = "edit"
		case "music":
			noun = "music render"
		}
		fmt.Fprintf(w, "warning: %s%s is multicard but gpu_card_scoped_leases is off — the call holds the whole node and names no cards, so the runner refuses it and EVERY %s will be refused; turn card-scoped leases on (after a green reader audit) or unset the placement\n", where, key, noun)
	}
}

// MulticardLaunchNotes says, once each, the two flat settings a multicard seat ignores: comfy_cuda_device (the lease's two cards place the seat) and
// comfy_dynamic_vram "on" (the card-only launch runs --gpu-only). Both still serve the single-card routes, so they describe a deliberate config, not a mistake:
// doctor prints them and config load does not. The seats are the default image and edit bindings and every named family that resolves to multicard; a family
// overlay carries imagegen_* / gen_edit_* keys only, so a family always inherits the flat values and is named in the same note, not given one of its own.
func (c Config) MulticardLaunchNotes() []string {
	var seats []string
	if c.ImageMulticard() {
		seats = append(seats, "imagegen_placement")
	}
	if c.EditMulticard() {
		seats = append(seats, "gen_edit_placement")
	}
	if c.MusicMulticard() {
		seats = append(seats, "musicgen_placement")
	}
	if c.AnimateMulticard() {
		seats = append(seats, "animategen_placement")
	}
	for _, name := range sortedFamilyNames(c.ImageGenFamilies) {
		if cp, _, _, err := applyOverlay(c, name, c.ImageGenFamilies[name], imageOverlay); err == nil && cp.ImageMulticard() {
			seats = append(seats, fmt.Sprintf("imagegen_families[%q]", name))
		}
	}
	for _, name := range sortedFamilyNames(c.GenEditFamilies) {
		if cp, _, _, err := applyOverlay(c, name, c.GenEditFamilies[name], editOverlay); err == nil && cp.EditMulticard() {
			seats = append(seats, fmt.Sprintf("gen_edit_families[%q]", name))
		}
	}
	var notes []string
	if len(seats) == 0 {
		return notes
	}
	if c.ComfyCudaDevice != "" {
		notes = append(notes, fmt.Sprintf("comfy_cuda_device %q is not applied to the multicard seats (%s) — the lease's two cards place them; the pin applies to the single-card routes only", c.ComfyCudaDevice, strings.Join(seats, ", ")))
	}
	if c.ComfyDynamicVRAM == "on" {
		notes = append(notes, fmt.Sprintf("comfy_dynamic_vram is on while these seats are multicard (%s) — the card-only launch runs --gpu-only (dynamic VRAM off) and ignores the setting", strings.Join(seats, ", ")))
	}
	return notes
}

// imageRecipeFamilies / editRecipeFamilies are the graph families that have a LAUNCHABLE card-only recipe: a row of render/multicard-recipes.json that is not
// held back (a test in this package pins them to it). A family outside them, bound to a multicard placement, is refused by the runner by name on every call;
// qwen-image-2.1 is inside them through its bf16 and int8_convrot rows on both routes (no row is held back today).
var (
	imageRecipeFamilies = map[string]bool{"qwen-image": true, "krea2": true, "qwen-image-2.1": true, FamilyFlux3Klein: true}
	editRecipeFamilies  = map[string]bool{EditFamily2511: true, FamilyQwenImage21: true}
)

func sortedKeys(m map[string]bool) string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return strings.Join(out, " and ")
}

// ImageMulticard reports an image binding that asks for the card-only placement (imagegen_placement: multicard).
func (c Config) ImageMulticard() bool {
	return strings.TrimSpace(c.ImageGenPlacement) == PlacementMulticard
}

// ImageAuto reports an image binding that asks for dynamic VRAM-driven card placement (imagegen_placement: auto).
func (c Config) ImageAuto() bool {
	return strings.TrimSpace(c.ImageGenPlacement) == PlacementAuto
}

// EditMulticard reports an edit binding that asks for the card-only placement (gen_edit_placement: multicard).
func (c Config) EditMulticard() bool {
	return strings.TrimSpace(c.GenEditPlacement) == PlacementMulticard
}

// EditAuto reports an edit binding that asks for dynamic VRAM-driven card placement (gen_edit_placement: auto).
func (c Config) EditAuto() bool {
	return strings.TrimSpace(c.GenEditPlacement) == PlacementAuto
}

// MusicMulticard reports a music binding that asks for the card-only placement (musicgen_placement: multicard).
func (c Config) MusicMulticard() bool {
	return strings.TrimSpace(c.MusicGenPlacement) == PlacementMulticard
}

// MusicAuto reports a music binding that asks for dynamic VRAM-driven card placement (musicgen_placement: auto).
func (c Config) MusicAuto() bool {
	return strings.TrimSpace(c.MusicGenPlacement) == PlacementAuto
}

// AnimateMulticard reports an animate binding that asks for the card-only placement (animategen_placement: multicard). The sd.cpp engine is another
// route and never reads it (runAnimateCharacter hands that engine the call before the placement is looked at).
func (c Config) AnimateMulticard() bool {
	return strings.TrimSpace(c.AnimateGenPlacement) == PlacementMulticard && c.AnimateGenEngine != EngineSdcpp
}

// AnimateAuto reports an animate binding that asks for dynamic VRAM-driven card placement (animategen_placement: auto).
func (c Config) AnimateAuto() bool {
	return strings.TrimSpace(c.AnimateGenPlacement) == PlacementAuto && c.AnimateGenEngine != EngineSdcpp
}

// The values of imagegen_placement, gen_edit_placement, musicgen_placement, videogen_placement and animategen_placement:
// "" and "single" are one-card; "multicard" is strict card-only placement; "auto" dynamically sizes 1..N cards (preferring free cards and adapting to any job size).
const (
	PlacementSingle    = "single"
	PlacementMulticard = "multicard"
	PlacementAuto      = "auto"
)

// warnAnimateBindingTo carries the animate seat's traps: the card-only placement is a ComfyUI placement of the int8 WAN-Animate-2 DiT, and it needs the lease to
// name its two cards.
func warnAnimateBindingTo(c Config, w io.Writer) {
	if strings.TrimSpace(c.AnimateGenPlacement) != PlacementMulticard {
		return
	}
	if c.AnimateGenEngine == EngineSdcpp {
		fmt.Fprintf(w, "warning: animategen_placement is multicard but animategen_engine is %q — the card-only placement is a ComfyUI placement; the sd.cpp runner never reads it\n", c.AnimateGenEngine)
		return
	}
	if u := strings.ToLower(strings.TrimSpace(c.AnimateGenUnet)); u != "" && (!strings.HasSuffix(u, ".safetensors") || strings.Contains(u, "bf16") || strings.Contains(u, "fp16")) {
		fmt.Fprintf(w, "warning: animategen_placement is multicard but animategen_unet is %q — the card-only placement runs the int8 .safetensors DiT (a GGUF, bf16 or fp16 file is refused by the runner by name), so EVERY animate call will be refused after the pair was held; bind the int8 file or unset the placement\n", c.AnimateGenUnet)
	}
	warnMulticardLaunchTo(c, w, "", "animategen_placement", "animate")
}

// warnMusicBindingTo carries the music seat's traps: the card-only placement is a ComfyUI placement of one recipe (ACE-Step 1.5 XL turbo bf16), and it needs the
// lease to name its two cards.
func warnMusicBindingTo(c Config, w io.Writer) {
	if !c.MusicMulticard() {
		return
	}
	if c.MusicGenEngine != "" {
		fmt.Fprintf(w, "warning: musicgen_placement is multicard but musicgen_engine is %q — the card-only placement is a ComfyUI placement; the audio.cpp runner never reads it\n", c.MusicGenEngine)
	}
	warnMulticardLaunchTo(c, w, "", "musicgen_placement", "music")
}

// warnEditBindingTo carries the edit seat's traps for one (effective) binding.
func warnEditBindingTo(c Config, w io.Writer, where string) {
	if c.GenEditFamily != FamilyQwenImage21 {
		if c.GenEditCacheDevice != "" {
			fmt.Fprintf(w, "warning: %sgen_edit_cache_device is set but gen_edit_family is %q — only the qwen-image-2.1 edit graph has a prefix cache; the runner refuses the flag and EVERY edit will defer\n", where, c.defaultEditName())
		}
		if c.GenEditResolution != 0 {
			fmt.Fprintf(w, "warning: %sgen_edit_resolution is set but gen_edit_family is %q — only the qwen-image-2.1 edit graph reads it; the runner refuses the flag and EVERY edit will defer (the 2511 canvas is gen_edit_megapixels)\n", where, c.defaultEditName())
		}
	} else {
		if (c.GenEditSteps > 0) != (c.GenEditCFG > 0) {
			fmt.Fprintf(w, "warning: %sgen_edit_steps/gen_edit_cfg are half-bound (%d / %g) on the qwen-image-2.1 edit binding — the runner rejects the half-pair and EVERY edit will defer; bind both (official recipe: 40 / 1.0) or neither\n",
				where, c.GenEditSteps, c.GenEditCFG)
		}
		if c.GenEditMegapixels != 0 {
			fmt.Fprintf(w, "warning: %sgen_edit_megapixels is set on the qwen-image-2.1 edit binding — that graph sizes by gen_edit_resolution; the runner refuses the flag and EVERY edit will defer\n", where)
		}
		if c.EditMulticard() && (c.GenEditCacheDevice == "auto" || c.GenEditCacheDevice == "cpu") {
			fmt.Fprintf(w, "warning: %sgen_edit_cache_device is %q on a multicard qwen-image-2.1 edit binding — that can pin the prefix cache in host RAM, so the runner refuses it and EVERY edit will defer; leave it unset (the runner's default there is gpu) or bind gpu or off\n", where, c.GenEditCacheDevice)
		}
		if where == "" {
			fmt.Fprintln(w, "warning: gen_edit_family is qwen-image-2.1 on the DEFAULT edit binding — ADR 0058 ships it only as a named gen_edit_families opt-in")
		}
	}
	if c.EditMulticard() {
		if fam := c.defaultEditName(); !editRecipeFamilies[fam] {
			fmt.Fprintf(w, "warning: %sgen_edit_placement is multicard but gen_edit_family is %q — it has no card-only recipe (render/multicard-recipes.json: %s on the edit route), so EVERY edit will be refused before a lease is spent; unset the placement or bind a family that has a recipe\n", where, fam, sortedKeys(editRecipeFamilies))
		}
		warnMulticardLaunchTo(c, w, where, "gen_edit_placement", "edit")
	}
}

func warnDeadThresholds(c Config) { warnDeadThresholdsTo(c, os.Stderr) }

// warnDeadThresholdsTo is warnDeadThresholds with the sink injected so the
// warnings are testable (same seam as warnMediaGenBindingTrapsTo).
func warnDeadThresholdsTo(c Config, w io.Writer) {
	const (
		minObservedConfidence = 0.85  // lowest self-reported classify confidence ever observed
		minObservedMargin     = 0.372 // lowest logprob decision margin ever observed
	)
	if c.ClassifyMinConfidence > 0 && c.ClassifyMinConfidence <= minObservedConfidence {
		fmt.Fprintf(w, "warning: classify_min_confidence %.2f is at/below the lowest observed self-confidence (%.2f) — the gate cannot fire; calibrated default is 0.88 (remove the key to inherit it)\n",
			c.ClassifyMinConfidence, minObservedConfidence)
	}
	if !c.ConfidenceMarginFullDenominator && c.ConfidenceMarginThreshold > 0 && c.ConfidenceMarginThreshold <= minObservedMargin {
		fmt.Fprintf(w, "warning: confidence_margin_threshold %.2f is at/below the lowest observed decision margin (%.3f) — as the fallback gate it cannot fire (per-task conformal thresholds from thresholds.json, when loaded, override it); calibrated default is 0.65 (remove the key to inherit it)\n",
			c.ConfidenceMarginThreshold, minObservedMargin)
	}
	// The full scale (D-130) is a DIFFERENT distribution: minObservedMargin and
	// the 0.65 constant above describe the matched scale only and say nothing
	// about this one, so neither is reused here.
	switch {
	case c.ConfidenceMarginFullDenominator && c.ConfidenceMarginThresholdFull <= 0:
		fmt.Fprintln(w, "warning: confidence_margin_full_denominator is on but confidence_margin_threshold_full is 0 - the decision-margin gate is DISABLED on the full scale; it stays disabled until a threshold re-derived from rows carrying margin_scale: full is set (the matched-scale 0.65 must NOT be reused: on a ~0.1-mass scale it fires on everything)")
	case c.ConfidenceMarginFullDenominator && c.ConfidenceMarginThresholdFull >= minObservedMargin:
		fmt.Fprintf(w, "warning: confidence_margin_threshold_full %.2f is a matched-scale value on the full scale (the lowest matched margin ever observed is %.3f, and full margins run ~10x smaller) - it would fire on nearly every call; re-derive it from rows carrying margin_scale: full\n",
			c.ConfidenceMarginThresholdFull, minObservedMargin)
	case !c.ConfidenceMarginFullDenominator && c.ConfidenceMarginThresholdFull > 0:
		fmt.Fprintf(w, "warning: confidence_margin_threshold_full %.3f is set but confidence_margin_full_denominator is off - the value is dead config; the matched-scale confidence_margin_threshold is what gates\n",
			c.ConfidenceMarginThresholdFull)
	}
}

// validatePipelines checks every Config.Pipelines entry has the fields required
// to run it as a fleet task, so a bad entry fails LOUDLY at config load time —
// never silently at dispatch time (Task 4). Each error names BOTH the field and
// the pipeline key so an operator with a dozen pipelines can tell which one is
// broken. Called (from Load) AFTER tilde-expansion/rebase, so script is
// already resolved to its final form when the absolute-path check runs.
//
// Keys are visited in SORTED order (not map iteration order, which Go
// deliberately randomizes) so that when more than one entry is invalid, the
// FIRST error returned is deterministic — reproducible across runs instead of
// depending on map hash seeding, which matters for anyone diffing a failing
// config load or writing a test against the error text.
func validatePipelines(pipelines map[string]PipelineSpec) error {
	keys := make([]string, 0, len(pipelines))
	for key := range pipelines {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		spec := pipelines[key]
		switch {
		case strings.TrimSpace(spec.Script) == "":
			return fmt.Errorf("pipelines[%q]: script is required", key)
		case !filepath.IsAbs(spec.Script):
			// A relative script is resolved against whatever the CHILD PROCESS's
			// cwd happens to be (gpugen.Generate sets cmd.Dir = spec.Workdir, but
			// Script itself is passed as-is to exec) — silently wrong the moment
			// fleet-serve's own cwd differs from the pipeline's Workdir. Fail
			// loudly at load instead of a confusing ENOENT at first dispatch.
			return fmt.Errorf("pipelines[%q]: script must be an absolute path (got %q)", key, spec.Script)
		case strings.TrimSpace(spec.Workdir) == "":
			return fmt.Errorf("pipelines[%q]: workdir is required", key)
		case !filepath.IsAbs(spec.Workdir):
			// Workdir feeds cmd.Dir unchanged, so a relative one is resolved against the
			// serving process's own cwd: a chdir error where that cwd lacks the directory,
			// the script run in the wrong tree where it happens to hold a same-named one.
			return fmt.Errorf("pipelines[%q]: workdir must be an absolute path (got %q)", key, spec.Workdir)
		case spec.TimeoutSec <= 0:
			return fmt.Errorf("pipelines[%q]: timeout_sec must be > 0", key)
		case len(spec.Artifacts) == 0:
			return fmt.Errorf("pipelines[%q]: artifacts must be non-empty", key)
		case spec.MaxRefMB < 0:
			// 0 is legitimate (RefCapMB() reads it as "use the 24 MB default");
			// only a NEGATIVE value is a caller mistake — silently treating it
			// the same as 0 would hide a typo'd config value instead of failing
			// loudly at load time, same reasoning as every other field here.
			return fmt.Errorf("pipelines[%q]: max_ref_mb must be >= 0 (got %d)", key, spec.MaxRefMB)
		}
		for _, a := range spec.Artifacts {
			if strings.ContainsAny(a, `/\`) {
				return fmt.Errorf("pipelines[%q]: artifact %q must be a bare filename (no / or \\) — "+
					"it becomes an out/<id>/ entry and a MediaDir publish name, both of which reject separators", key, a)
			}
		}
	}
	return nil
}

// EffectiveResearchScratchDir is the root under which offload_research makes its per-call scratch directories (the
// subtitle adapter's yt-dlp output): <state_dir>/research-scratch, else a subdirectory of the OS temp dir. Each call's
// directory is created beneath it and removed when the call ends; nothing else lives here.
func (c Config) EffectiveResearchScratchDir() string {
	if c.StateDir != "" {
		return filepath.Join(c.StateDir, "research-scratch")
	}
	return filepath.Join(os.TempDir(), "local-offload-research")
}

// EffectiveUpscaleModel is the ESRGAN filename the upscale_image route binds:
// UpscaleModel, else VideoGenUpscaleModel (the video route's post-decode upscaler is
// the same kind of file), else "" = no route. Pipeline gate and capability report
// both read THIS so they cannot disagree about whether the box upscales.
func (c *Config) EffectiveUpscaleModel() string {
	if c.UpscaleModel != "" {
		return c.UpscaleModel
	}
	return c.VideoGenUpscaleModel
}

// pathFields enumerates every path-typed Config field (file, dir, script, or
// executable path) for tilde expansion. Keep in sync with the struct — a new
// *Path/*Dir/*Script field belongs here.
func pathFields(c *Config) []*string {
	return []*string{
		&c.FFmpegPath, &c.MediaDir, &c.SVGDir,
		&c.ImageGenScript, &c.NodePath, &c.ComfyDir,
		&c.SdcppScript, &c.SdcppBin, &c.SdcppModel, &c.SdcppVAE, &c.SdcppClipL, &c.SdcppClipG, &c.SdcppT5, &c.SdcppLLM,
		&c.InpaintScript, &c.GenEditScript, &c.UpscaleScript,
		&c.UpscaleSdcppScript, &c.UpscaleSdcppBin, &c.UpscaleSdcppModel, &c.InpaintSdcppScript,
		&c.AnimateGenSdcppBin, &c.AnimateGenSdcppModel, &c.AnimateGenSdcppVAE, &c.AnimateGenSdcppT5xxl, &c.AnimateGenSdcppTAE,
		&c.AnimateGenDepthBin, &c.AnimateGenDepthModel, &c.AnimateGenSdcppScript, &c.VideoGenSdcppScript,
		&c.AudiocppScript, &c.AudiocppBin, &c.AudiocppVoiceModel, &c.AudiocppMusicModel,
		&c.VideoGenScript, &c.AnimateGenScript, &c.RunGraphScript, &c.VoiceGenScript, &c.MusicGenScript, &c.GPULockPath, &c.StateDir,
		&c.VoiceGenRef, &c.VoiceGenFTModel, &c.VoiceGenFTBaseDir, &c.VoiceGenFTRef,
		&c.EditPython, &c.GimpConsolePath, &c.YtDlpPath,
		&c.ComposeScript, &c.HyperframesDir, &c.HyperframesBrowserPath, &c.ComposeCacheDir,
		&c.BrowsePython, &c.BrowseScript, &c.BrowseCaptureDir,
		&c.CachePath, &c.LedgerPath,
		&c.ThresholdsPath, &c.TierOverridesPath, &c.RouterWeightsPath,
		&c.ConfHeadPath, &c.RouterLabelsPath, &c.ConfHeadLabelsPath,
		&c.ConfHeadThresholdsPath, &c.ExemplarsDir,
		&c.ShadowQueuePath, &c.AgentTrajectoryQueuePath, &c.AgentTrajectoryLabelsPath,
		&c.AgentSkillsDir, &c.AgentNotesDir,
		&c.KNNIndexPath, &c.EmbedMemoPath,
		&c.ServingConfigPath,
	}
}

// expandUserPaths expands a leading "~/" (or a bare "~") in every path-typed
// field to the given home dir. Only the home shorthand is expanded — "~user"
// forms are left untouched (rare, and ambiguous on Windows).
func expandUserPaths(c *Config, home string) {
	for _, p := range pathFields(c) {
		*p = ExpandTilde(*p, home)
	}
	expandPipelinePaths(c, home)
	expandVideoFamilyPaths(c, home)
}

// expandPipelinePaths tilde-expands each pipelines entry's script/workdir.
// These live inside a variable-size map (Config.Pipelines), so — unlike every
// other path-typed field — they cannot join the flat pathFields list a plain
// []*string walks; they get their own pass here. Only "~/" expansion applies:
// rebaseHome's "still equal to the built-in default" rule can never fire for a
// pipeline entry, because validatePipelines requires script/workdir non-empty
// and there is no default (non-empty) pipeline entry to have drifted from —
// every entry here is always explicitly operator-set.
func expandPipelinePaths(c *Config, home string) {
	for k, spec := range c.Pipelines {
		spec.Script = ExpandTilde(spec.Script, home)
		spec.Workdir = ExpandTilde(spec.Workdir, home)
		c.Pipelines[k] = spec
	}
}

// ExpandTilde expands a leading "~/" (or "~\" or a bare "~") in p to home.
// Anything else — including "~user/..." — is returned unchanged.
func ExpandTilde(p, home string) string {
	if home == "" || p == "" {
		return p
	}
	if p == "~" {
		return home
	}
	if strings.HasPrefix(p, "~/") || strings.HasPrefix(p, `~\`) {
		return filepath.Join(home, p[2:])
	}
	return p
}

// DefaultComfyDir is the ComfyUI install a machine drives when nothing is bound.
// It is the ONE platform-dependent default in this file, deliberately: the old
// "C:/ComfyUI" applied on every OS, so a Linux node reported a ComfyUI install it
// cannot have — and, because the ComfyUI-backed scripts were bound, its fleet health
// advertised video-gen / audio-gen / run-graph that fail on arrival. Off Windows an
// unset comfy_dir is UNBOUND: mediacap then reports NOT CONFIGURED (a legitimate
// machine) instead of BOUND-BUT-MISSING (a promise it cannot keep), and the installer
// writes the real path per machine. render/comfy-lifecycle.mjs resolveComfyDir mirrors
// this rule on the runner side.
func DefaultComfyDir() string {
	if runtime.GOOS == "windows" {
		return "C:/ComfyUI"
	}
	return ""
}

// DefaultComfyInstancePort is the port of the harness's own ComfyUI instance when comfy_instance
// is set and comfy_instance_port is not: the runner's COMFY_PORT_BASE default.
const DefaultComfyInstancePort = 8189

// defaultComfyPort is ComfyUI's own port. It belongs to the unkeyed instance, which on a shared
// box is the owner's, so a named instance can never sit on it (the runner refuses that too).
const defaultComfyPort = 8188

// ComfyInstanceName is comfy_instance, trimmed. "" = the harness uses the default instance.
func (c Config) ComfyInstanceName() string { return strings.TrimSpace(c.ComfyInstance) }

// ComfyInstanceEndpoint is the endpoint of the harness's own ComfyUI instance, or "" when
// comfy_instance is unset. It fails closed: a named instance whose keys do not pass
// validateComfyInstance keeps its name and gets an endpoint that is never port 8188 (the
// configured port when it is a usable one, else the default), so the caller still carries
// COMFY_INSTANCE and the runner refuses the bad pair or name instead of driving the owner's
// default instance. The load error itself is still reported by validateComfyInstance.
func (c Config) ComfyInstanceEndpoint() string {
	if c.ComfyInstanceName() == "" {
		return ""
	}
	port := c.ComfyInstancePort
	if port == 0 || port == defaultComfyPort || port < 1024 || port > 65535 {
		port = DefaultComfyInstancePort
	}
	return "http://127.0.0.1:" + strconv.Itoa(port)
}

// ComfyInstanceEnv is the env that points a ComfyUI-backed child at the harness's own instance:
// COMFY_INSTANCE and COMFY_API, appended last so they win over the inherited ones. nil when
// comfy_instance is unset, so the child env stays what it always was. For the children that do not
// take a launch profile (comfyLaunch); the runners that do get the same two entries through it.
func (c Config) ComfyInstanceEnv() []string {
	api := c.ComfyInstanceEndpoint()
	if api == "" {
		return nil
	}
	return []string{"COMFY_INSTANCE=" + c.ComfyInstanceName(), "COMFY_API=" + api}
}
