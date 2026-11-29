package pipeline

// THE CARD-ONLY PLACEMENT AT THE TYPED DOORS (imagegen_placement / gen_edit_placement: multicard; render/multicard-recipes.json, ADR 0039 amendment).
//
// A binding that asks for it runs on TWO non-display cards at once: the text encoder and the VAE on one, the DiT on the other (or split between them),
// through the MultiGPU loaders, with every weight file mapped read-only. The LTX-2.5 video recipe takes two to four: one card computes and the others
// only store the DiT's donor blocks (ltxMaxCards). The runner (render/multicard-image.mjs, render/wan-multicard.mjs) owns the placement and the ComfyUI
// instance of the set; the door's job is to lease the cards and say which. So the need takes the box's non-display cards, as a SET:
//
//   - the plan is NAMED, never allocated: the set is the first two (LTX-2.5: up to four) of the box's non-display cards, in the order gpu_multicard_order
//     prefers (lease-id order when it is unset), or the call is refused with the reason. A box with more such cards than the recipe takes serves it on the preferred
//     ones. The display card is never in it, whatever the display cap (the allocator's gpu_display_cap_pct is for a one-card call), and a card whose display
//     state the driver did not report is not counted (unknown is never "not the screen");
//   - it is queued like any lease: a held card of the set is a place in line (the token names the set), never a one-card run;
//   - it is NEVER degraded to the whole node or to the default instance: a host that does not lease cards, an unreadable card table and a box with fewer than
//     two non-display cards each get an answer that says so and runs nothing, because the runner refuses a call that names no cards, every time, after the
//     whole node was held for it. The answer is gpu_lease_unavailable, which a router may place elsewhere;
//   - a binding with no recipe (render/multicard-recipes.json; the runner refuses it by name) is refused before any lease is spent;
//   - the host RAM it declares is sized on the leased cards (internal/hostneed estimatePlaced): 0 only for a measured recipe whose per-card peaks fit them,
//     else the ordinary streaming figure;
//   - the runner takes no per-card instance and none of the single-card launch settings (the pin, dynamic VRAM): the set has an instance of its own, keyed
//     by its cards, and runs --gpu-only.
//
// Under a parent lease (`local-offload gpu reserve --devices <a>,<b> -- <command>`) the call runs inside it on all the cards the lease holds, and only if the
// lease holds distinct non-display cards, at least two and at most what the recipe takes; the in-process slots arbitrate the set, as they do for a single card.

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/dmmdea/offload-harness/internal/config"
	"github.com/dmmdea/offload-harness/internal/core"
	"github.com/dmmdea/offload-harness/internal/gpuprobe"
	"github.com/dmmdea/offload-harness/internal/hostneed"
	"github.com/dmmdea/offload-harness/internal/imagegen"
	"github.com/dmmdea/offload-harness/internal/mediacap"
)

// errMulticard is the refusal of a call that asked for the card-only placement and cannot have it. Nothing ran and no other job is in the way, so it is
// classed as a lease that could not be taken (gpu_lease_unavailable, deferForLease).
type errMulticard struct{ why string }

func (e *errMulticard) Error() string { return e.why }

// ltxMaxCards is the most cards the card-only LTX-2.5 placement takes: it mirrors render/wan-multicard.mjs LTX_MAX_CARDS (hostneed.LTXMaxCards, which sizes the placement
// on them). More cards add storage for the DiT, never compute. Every other card-only recipe takes exactly two.
const ltxMaxCards = hostneed.LTXMaxCards

// maxCards is how many cards the call takes at most: the need's MaxCards, and two when it names none.
func (n mediaNeed) maxCards() int {
	if n.MaxCards > 2 {
		return n.MaxCards
	}
	return 2
}

// cardsTaken is how many non-display cards the call runs on, in words: "two" for the recipes that take a pair and "two to four" for LTX-2.5.
func (n mediaNeed) cardsTaken() string {
	if n.maxCards() > 2 {
		return "two to four" // ltxMaxCards
	}
	return "two"
}

// gpuReserveHint is the way out the refusals share: lease the cards by hand and run the call inside the lease.
func gpuReserveHint(need mediaNeed) string {
	if need.maxCards() > 2 {
		return "lease the two to four you mean with `local-offload gpu reserve --devices <card>,<card>[,<card>[,<card>]] -- <command>`"
	}
	return "lease the two you mean with `local-offload gpu reserve --devices <card>,<card> -- <command>`"
}

// multicardNeed is the need of a binding that asks for the card-only placement on route (image, edit or music).
func multicardNeed(route hostneed.Route, cfg config.Config, token string) mediaNeed {
	n := mediaNeed{Kind: needMulticard, Token: token, RAMPair: multicardRAM(route, cfg), Order: cfg.GPUMulticardOrder}
	var family string
	var files []mediacap.ModelFile
	switch route {
	case hostneed.RouteMusic:
		// ACE-Step's files are the builder's defaults (no key binds them); the recipe row is the one XL turbo bf16 DiT
		n.PlacementKey = "musicgen_placement"
		family = "acestep"
		files = mediacap.MusicModelFiles()
	case hostneed.RouteEdit:
		n.PlacementKey = "gen_edit_placement"
		if family = strings.TrimSpace(cfg.GenEditFamily); family == "" {
			family = config.EditFamily2511
		}
		files = mediacap.EditModelFiles(cfg)
	default:
		n.PlacementKey = "imagegen_placement"
		if family = strings.TrimSpace(cfg.ImageGenFamily); family == "" {
			family = "sdxl"
		}
		files = mediacap.ImageModelFiles(cfg)
	}
	row := mediacap.FindMulticardRow(string(route), family, files)
	n.Row = row
	switch {
	case row == nil:
		n.Refusal = noRecipeRefusal(n.PlacementKey, string(route), family, files)
	case route == hostneed.RouteEdit && row.MaxMegapixels > 0 && cfg.GenEditMegapixels > row.MaxMegapixels:
		// The recipe's peaks are scaled to a canvas of at most MaxMegapixels and gen_edit_megapixels is honoured verbatim by the runner, which refuses a larger
		// one by name (render/comfy-edit.mjs planEdit) only after the pair was held: so the door refuses it first, before any lease.
		n.Refusal = fmt.Sprintf("%s is multicard, but gen_edit_megapixels pins a %.1f MP edit canvas and the card-only recipe %s is scaled to at most %.1f MP: the runner would refuse it by name after the pair was held, so nothing was leased; lower gen_edit_megapixels to %.1f or less, or unset %s",
			n.PlacementKey, cfg.GenEditMegapixels, row.ID, row.MaxMegapixels, row.MaxMegapixels, n.PlacementKey)
	}
	return n
}

// wanMulticardVideo reports a video call that runs the Wan 2.2 graph on the card-only placement: the binding that renders asks for it
// (videogen_placement / videogen_families[...].placement) and the family is Wan 2.2 (renderFamily "" is the runner's own default, Wan). Any
// other family renders as it always did.
func wanMulticardVideo(fb config.VideoFamilyBinding, renderFamily string) bool {
	return fb.WanMulticard() && (renderFamily == "" || renderFamily == videoFamilyWanSentinel)
}

// ltxMulticardVideo reports a video call that runs the LTX-2.5 graph on the card-only placement (render/wan-multicard.mjs, --model ltx25): the binding that renders
// asks for it and the family is ltx25 (an LTX call always names it: argModel "ltx25"). The runner puts the compute card first for it (cuda:0, ComfyUI-MultiGPU #220),
// and it is the one graph that takes more than two cards (ltxMaxCards).
func ltxMulticardVideo(fb config.VideoFamilyBinding, renderFamily string) bool {
	return fb.WanMulticard() && renderFamily == "ltx25"
}

// cardOnlyVideo reports a video call on the card-only placement, whichever graph (Wan 2.2 or LTX-2.5) it runs.
func cardOnlyVideo(fb config.VideoFamilyBinding, renderFamily string) bool {
	return wanMulticardVideo(fb, renderFamily) || ltxMulticardVideo(fb, renderFamily)
}

// ltxTransformerRefusal is the sentence for a DiT the card-only LTX-2.5 placement cannot run, "" for one it can: the runner loads a .safetensors file through the
// DisTorch2 loader (a GGUF file is not one), and the bf16 DiT (about 39 GiB) does not fit the two cards. An unnamed file is the builder's default, the int8 one.
// The runner refuses the same two (render/wan-multicard.mjs refuseUnmeasuredLtx) only after the pair was held.
func ltxTransformerRefusal(name string) string {
	name = strings.TrimSpace(name)
	switch {
	case name == "":
		return ""
	case !strings.HasSuffix(strings.ToLower(name), ".safetensors"):
		return fmt.Sprintf("videogen_placement is multicard, but the transformer %q is not a .safetensors file, which the card-only LTX-2.5 placement loads through the DisTorch2 loader: the runner would refuse it by name after the pair was held, so nothing was leased; bind a .safetensors transformer, or unset videogen_placement", name)
	case strings.Contains(strings.ToLower(name), "bf16"):
		return fmt.Sprintf("videogen_placement is multicard, but the transformer %q is the bf16 LTX-2.5 DiT (about 39 GiB), which does not fit two 16 GiB cards: the runner would refuse it by name after the pair was held, so nothing was leased; bind the int8 transformer, or unset videogen_placement", name)
	}
	return ""
}

// videoMulticardNeed is multicardNeed for the video door (videogen_placement: multicard), Wan 2.2 or LTX-2.5. The video door has no recipe row: the runner
// (render/wan-multicard.mjs) sizes the placement itself, so the door leases the pair, declares the host RAM that placement earns
// (hostneed.ForVideoCardOnly: 0 when both cards hold their stage) and refuses, before any lease, the one thing the runner would refuse after it:
// for Wan an expert nobody named (the builder's defaults are the Q4_K files, which fit one card and were not measured split); for LTX-2.5, which has no
// experts, a transformer the placement cannot run (ltxTransformerRefusal).
func videoMulticardNeed(cfg config.Config, token, renderFamily string, over hostneed.VideoOverrides, fb config.VideoFamilyBinding) mediaNeed {
	n := mediaNeed{Kind: needMulticard, Token: token, PlacementKey: "videogen_placement", Order: cfg.GPUMulticardOrder}
	n.RAMPair = func(vramGiB float64, cardsGiB []float64) hostneed.Need {
		f := hostneed.Facts{Cfg: cfg, VRAMGiB: vramGiB, CardsGiB: cardsGiB, Placement: hostneed.PlacementMulticard}
		if need, ok := hostneed.ForVideoCardOnly(cfg, renderFamily, over, fb.WanResidentGB, cfg.ComfyExtraArgs, f); ok {
			return need
		}
		return hostneed.ClassDefault(f)
	}
	if ltxMulticardVideo(fb, renderFamily) {
		n.MaxCards = ltxMaxCards
		transformer := fb.Transformer
		if t := strings.TrimSpace(over.Transformer); t != "" {
			transformer = t // the request's own file wins over the binding's, as the runner is handed it
		}
		n.Refusal = ltxTransformerRefusal(transformer)
		return n
	}
	for _, e := range []struct{ key, name string }{{"videogen_unet_high", fb.UnetHigh}, {"videogen_unet_low", fb.UnetLow}} {
		if strings.TrimSpace(e.name) == "" {
			n.Refusal = fmt.Sprintf("videogen_placement is multicard, but %s names no expert: the card-only placement runs the fp8 safetensors or the Q8_0 GGUF experts and refuses the builder's default Q4_K files, so the runner would refuse it by name after the pair was held; nothing was leased. Bind %s (and the other expert), or unset videogen_placement", e.key, e.key)
			break
		}
	}
	return n
}

// animateUnetRefusal is the sentence for a DiT the card-only WAN-Animate-2 placement cannot run, "" for one it can: the runner loads a .safetensors file through the DisTorch2
// loader (a GGUF file is not one), and the bf16 or fp16 DiT (about 33 GiB) does not fit the two cards. An unnamed file is the builder's default, the int8 one. The runner refuses the
// same two (render/wan-multicard.mjs refuseUnmeasuredAnimate) only after the pair was held.
func animateUnetRefusal(name string) string {
	name = strings.TrimSpace(name)
	lower := strings.ToLower(name)
	switch {
	case name == "":
		return ""
	case !strings.HasSuffix(lower, ".safetensors"):
		return fmt.Sprintf("animategen_placement is multicard, but animategen_unet %q is not a .safetensors file, which the card-only WAN-Animate-2 placement loads through the DisTorch2 loader: the runner would refuse it by name after the pair was held, so nothing was leased; bind the int8 .safetensors DiT, or unset animategen_placement", name)
	case strings.Contains(lower, "bf16"), strings.Contains(lower, "fp16"):
		return fmt.Sprintf("animategen_placement is multicard, but animategen_unet %q is a bf16 or fp16 WAN-Animate-2 DiT (about 33 GiB), which does not fit two 16 GiB cards: the runner would refuse it by name after the pair was held, so nothing was leased; bind the int8 DiT, or unset animategen_placement", name)
	}
	return ""
}

// animateMulticardNeed is multicardNeed for the animate door (animategen_placement: multicard). The animate door has no recipe row in render/multicard-recipes.json: the runner
// (render/wan-multicard.mjs) sizes the placement itself, so the door leases the pair, declares the host RAM that placement earns (hostneed.ForAnimateCardOnly: 0 when both cards
// hold their stage) and refuses, before any lease, the one thing the runner would refuse after it: a DiT the placement cannot run (animateUnetRefusal).
func animateMulticardNeed(cfg config.Config, token string) mediaNeed {
	n := mediaNeed{Kind: needMulticard, Token: token, PlacementKey: "animategen_placement", Order: cfg.GPUMulticardOrder}
	n.RAMPair = func(vramGiB float64, cardsGiB []float64) hostneed.Need {
		f := hostneed.Facts{Cfg: cfg, VRAMGiB: vramGiB, CardsGiB: cardsGiB, Placement: hostneed.PlacementMulticard}
		if need, ok := hostneed.ForAnimateCardOnly(cfg, cfg.AnimateGenResidentGB, f); ok {
			return need
		}
		return hostneed.ClassDefault(f)
	}
	n.Refusal = animateUnetRefusal(cfg.AnimateGenUnet)
	return n
}

// qwenImageDefaultSide is the side of the canvas a qwen-image call renders when the request names none (render/comfy-render.mjs, the qwen-image builder's
// 1328): 1328 x 1328 is 1.76 MP, above the image row's cap, so a card-only call that names no size is refused too.
const qwenImageDefaultSide = 1328

// imageDefaultSide is the side of the canvas each family with a capped card-only row renders when the request names none (the builder's own default:
// render/comfy-render.mjs). A family missing here is left to the runner.
var imageDefaultSide = map[string]int{"qwen-image": qwenImageDefaultSide, "krea2": 1024, "qwen-image-2.1": 2048}

// forCanvas holds a card-only image call to its row's canvas cap (mediacap.MulticardRow.MaxPixels) from the request's own width and height, before any
// lease: the runner refuses the same canvas (render/multicard-recipes.mjs canvasRefusal) only after the pair was held and its seats drained. A side the
// request leaves out is the family's default when this file knows it; a canvas that cannot be judged here is left to the runner. Any other need, a row
// without a cap and a call already refused come back unchanged.
func (n mediaNeed) forCanvas(params map[string]any) mediaNeed {
	if n.Kind != needMulticard || n.Refusal != "" || n.Row == nil || n.Row.MaxPixels <= 0 {
		return n
	}
	w, h := paramIntOr(params, "width", 0), paramIntOr(params, "height", 0)
	if w <= 0 || h <= 0 {
		side, ok := imageDefaultSide[n.Row.Family]
		if !ok {
			return n
		}
		if w <= 0 {
			w = side
		}
		if h <= 0 {
			h = side
		}
	}
	asked := int64(w) * int64(h)
	if asked <= n.Row.MaxPixels {
		return n
	}
	n.Refusal = fmt.Sprintf("%s is multicard, but the card-only recipe %s is held to a canvas of at most %.2f MP (%d pixels; a number chosen, not measured) and this call asks for %dx%d (%.2f MP): the runner would refuse it by name after the pair was held, so nothing was leased; ask for a smaller width and height, or unset %s to render on a single card",
		n.PlacementKey, n.Row.ID, float64(n.Row.MaxPixels)/1e6, n.Row.MaxPixels, w, h, float64(asked)/1e6, n.PlacementKey)
	return n
}

// noRecipeRefusal is the sentence for a binding the recipe table has no row for.
func noRecipeRefusal(key, route, family string, files []mediacap.ModelFile) string {
	var have []string
	for _, f := range files {
		have = append(have, fmt.Sprintf("%s %q", f.Label, f.Name))
	}
	binding := fmt.Sprintf("family %q", family)
	if len(have) > 0 {
		binding += ", " + strings.Join(have, ", ")
	}
	var rows []string
	for _, r := range mediacap.MulticardRows() {
		if r.Route == route && r.Blocked == "" { // a held-back row is named below, with its reason, not offered
			rows = append(rows, r.ID)
		}
	}
	held := ""
	if r := mediacap.BlockedMulticardRow(route, family, files); r != nil {
		held = fmt.Sprintf(" The row this binding matches, %s, is held back: %s.", r.ID, r.Blocked)
	}
	return fmt.Sprintf("%s is multicard, but this binding (%s) has no card-only recipe (render/multicard-recipes.json has %s): the runner would refuse it by name after the pair was held, so nothing was leased; unset %s or bind a family and files that have a recipe.%s",
		key, binding, strings.Join(rows, ", "), key, held)
}

// multicardRAM resolves a card-only call's host RAM once the cards of its lease are known: the recipe's verdict on those two cards, else the ordinary
// estimate (hostneed.estimatePlaced). The facts the recipe reads that the pipeline holds are the edit canvas the binding pins and the placement itself.
func multicardRAM(route hostneed.Route, cfg config.Config) func(vramGiB float64, cardsGiB []float64) hostneed.Need {
	return func(vram float64, cardsGiB []float64) hostneed.Need {
		f := hostneed.Facts{Cfg: cfg, VRAMGiB: vram, CardsGiB: cardsGiB, Placement: hostneed.PlacementMulticard}
		if route == hostneed.RouteEdit {
			f.Megapixels = cfg.GenEditMegapixels
		}
		if n, ok := hostneed.ForRoute(route, cfg, f); ok {
			return n
		}
		return hostneed.ClassDefault(f)
	}
}

// multicardLaunch is the launch profile of a card-only call: the single-card pin (comfy_cuda_device) and dynamic VRAM contradict two cards under
// --gpu-only, so neither reaches the runner (which would drop them for the launch anyway); the operator's extra args are theirs and stay.
func multicardLaunch(cfg config.Config) imagegen.ComfyLaunch {
	l := comfyLaunch(cfg, false)
	l.DynamicVRAM = ""
	// The set has an instance of its own, keyed and ported by the runner from its cards: the
	// configured instance (comfy_instance) does not apply, and the post-run /free still goes to it.
	l.Instance, l.API = "", ""
	return l
}

// nonDisplayCards are the cards the card-only placement may use, by lease id: not the operator's screen and not a card whose display state is unknown.
// uncounted is how many cards were left out because the driver did not report whether they drive a display.
func nonDisplayCards(cards []gpuprobe.Card) (ids []string, uncounted int) {
	for _, c := range cards {
		switch {
		case c.DisplayUnknown:
			uncounted++
		case !c.Display:
			ids = append(ids, c.LeaseID())
		}
	}
	sort.Strings(ids)
	return ids, uncounted
}

// preferredCards puts the eligible cards (lease ids, sorted) in the order gpu_multicard_order prefers: the cards it names first, in the order named, then the rest by
// lease id. An element is turned into a card by the card table's own matcher (gpuprobe.ResolveCards, the one gpu_comfy_order is read with); one that matches no card, matches
// several, names a card already placed or names a card that is not eligible (the display card, a card whose display state is unknown) is skipped, and the rest of the list still applies.
func preferredCards(cards []gpuprobe.Card, eligible []string, order string) []string {
	out := make([]string, 0, len(eligible))
	for _, key := range strings.Split(order, ",") {
		key = strings.Trim(strings.TrimSpace(key), `"'`)
		if key == "" {
			continue
		}
		got, err := gpuprobe.ResolveCards(cards, []string{key})
		if err != nil {
			continue
		}
		if id := got[0].LeaseID(); containsString(eligible, id) && !containsString(out, id) {
			out = append(out, id)
		}
	}
	for _, id := range eligible {
		if !containsString(out, id) {
			out = append(out, id)
		}
	}
	return out
}

// planMulticard is planMedia for a card-only need: the box's non-display cards, named, or the reason there is no plan. The call takes the first two of them in the
// order gpu_multicard_order prefers (the first up to four for LTX-2.5, mediaNeed.MaxCards), so a box with more cards than the recipe takes runs it on the preferred ones.
func planMulticard(need mediaNeed, cards []gpuprobe.Card, tableErr error) (mediaPlan, error) {
	key := need.PlacementKey
	if tableErr != nil || len(cards) == 0 {
		cause := "it listed no card"
		if tableErr != nil {
			cause = tableErr.Error()
		}
		return mediaPlan{}, &errMulticard{fmt.Sprintf("%s is multicard, which needs the card table to name its %s non-display cards, and the card table could not be read (%s): the call does not run on the whole node, where the runner would refuse it", key, need.cardsTaken(), cause)}
	}
	ids, uncounted := nonDisplayCards(cards)
	if len(ids) < 2 {
		have := "none"
		if len(ids) > 0 {
			have = strings.Join(ids, ", ")
		}
		note := ""
		if uncounted > 0 {
			note = fmt.Sprintf("; %d card(s) whose display state the driver did not report are not counted", uncounted)
		}
		wants := "needs at least two non-display cards (it runs on two)"
		if need.maxCards() > 2 {
			wants = "runs on two to four non-display cards" // ltxMaxCards
		}
		return mediaPlan{}, &errMulticard{fmt.Sprintf("%s is multicard, which %s, and this box has %d (%s)%s: %s, or unset %s", key, wants, len(ids), have, note, gpuReserveHint(need), key)}
	}
	ids = preferredCards(cards, ids, need.Order)
	if max := need.maxCards(); len(ids) > max {
		ids = ids[:max]
	}
	sort.Strings(ids)
	return mediaPlan{ids: ids, pair: true}, nil
}

// noCardLeases is the answer of a card-only call on a host that cannot lease cards: no lease can name the cards, and the whole-node lease the call
// would otherwise take names none.
func noCardLeases(need mediaNeed, openErr error) error {
	key := need.PlacementKey
	if openErr != nil {
		return &errMulticard{fmt.Sprintf("%s is multicard, which needs card-scoped leases to name its %s cards, and the lease directory cannot be opened: %v", key, need.cardsTaken(), openErr)}
	}
	return &errMulticard{fmt.Sprintf("%s is multicard but this host does not lease cards (gpu_card_scoped_leases is off, or its reader audit is not green), so no lease can name the %s cards the placement runs on and the runner would refuse a whole-node call: turn card-scoped leases on after a green reader audit, %s, or unset %s", key, need.cardsTaken(), gpuReserveHint(need), key)}
}

// acquireInheritedPair serves a card-only call that runs under a lease its parent holds (`gpu reserve --devices <a>,<b> -- <command>`; held is
// GPU_LEASE_DEVICES). The lease is not ours to renew or release. It must hold distinct non-display cards of this box, at least two and at most what the
// recipe takes (two; LTX-2.5 up to four, ltxMaxCards); anything else is refused with the reason, never run on one card or on the whole node. The in-process
// slots take all of its cards, so two calls of this process do not share them.
func (p *Pipeline) acquireInheritedPair(ctx context.Context, inherited, held []string, wait time.Duration, need mediaNeed) (mediaGrant, bool, string, error) {
	key := need.PlacementKey
	cards, _, terr := p.alloc.CardTable(ctx, p.cfg)
	if terr != nil || len(cards) == 0 {
		_, err := planMulticard(need, cards, terr)
		return mediaGrant{}, true, "", err
	}
	eligible, _ := nonDisplayCards(cards)
	ids := append([]string(nil), held...)
	sort.Strings(ids)
	ok := len(ids) >= 2 && len(ids) <= need.maxCards()
	for i, id := range ids {
		if !containsString(eligible, id) || (i > 0 && ids[i-1] == id) {
			ok = false
		}
	}
	if !ok {
		holds := "the whole node"
		if len(held) > 0 {
			holds = strings.Join(held, ", ")
		}
		return mediaGrant{}, true, "", &errMulticard{fmt.Sprintf("%s is multicard, which runs on %s non-display cards, and this process runs under a lease on %s: %s, or unset %s", key, need.cardsTaken(), holds, gpuReserveHint(need), key)}
	}
	if !mediaSlots.take(ids, wait) {
		return mediaGrant{}, true, "", &errGPUBusy{detail: fmt.Sprintf("the cards of the lease this process runs under (%s) are not all free of other jobs here after %s", strings.Join(ids, ", "), wait)}
	}
	core.MarkWorking(ctx)
	var once sync.Once
	return mediaGrant{
		Env:     append(append([]string(nil), inherited...), append([]string{"GPU_LEASE_DEVICES=" + strings.Join(held, ",")}, p.lockEnv()...)...),
		Devices: append([]string(nil), ids...),
		Release: func() { once.Do(func() { mediaSlots.release(ids) }) },
	}, true, "", nil
}
