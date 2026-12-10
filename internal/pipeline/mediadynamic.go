package pipeline

// Dynamic VRAM-driven media placement (`*_placement: "auto"`).
//
// Instead of hardcoding a fixed card count (2 cards, or 2..4 for LTX-2.5), static canvas pixel caps,
// or hardcoded bf16 refusals, dynamic placement inspects the actual job's model weights + requested
// geometry/frames alongside the box's live GPUs, active leases, resident seats, and display idle gate:
//   - If the job fits comfortably on 1 card, it picks a FREE non-display card first (so running seats
//     like vLLM on other cards stay undisturbed) and runs single-card with zero multicard overhead.
//   - If the job needs more than 1 card, it leases the minimum sufficient set of 2..N cards (no
//     hardcoded 2- or 4-card ceiling), prioritizing free non-display cards first, then busy
//     non-display cards (queueing cleanly per INV-4), and optionally adding the idle display card
//     last strictly capped at <= gpu_display_cap_pct when the operator is away (Law L6).
//   - On a single-GPU machine (or when only 1 non-display card is present and display is busy), it
//     smoothly falls back to single-card execution instead of refusing.

import (
	"context"
	"math"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/dmmdea/offload-harness/internal/config"
	"github.com/dmmdea/offload-harness/internal/core"
	"github.com/dmmdea/offload-harness/internal/gpualloc"
	"github.com/dmmdea/offload-harness/internal/gpulease"
	"github.com/dmmdea/offload-harness/internal/gpuprobe"
	"github.com/dmmdea/offload-harness/internal/hostneed"
)

const (
	dynamicCardReserveGiB    = 1.5 // reserve + CUDA context per card when sizing 1..N card fit
	dynamicDisplayHeadroom   = 0.8 // CUDA context reserve on idle display storage card
	dynamicMinDisplayShareGB = 1.0 // ignore tiny <1 GiB slivers on the display card
)

// dynamicMediaNeed builds a dynamic (1..N card) mediaNeed for image, edit, music, or animate routes.
func dynamicMediaNeed(route hostneed.Route, cfg config.Config, token string, params map[string]any) mediaNeed {
	n := mediaNeed{
		Kind:            needDynamic,
		Token:           token,
		Order:           cfg.GPUMulticardOrder,
		DynamicModelGiB: estimateDynamicRouteGiB(route, cfg, params),
		RAM:             routeRAM(route, cfg),
		RAMPair:         multicardRAM(route, cfg),
	}
	switch route {
	case hostneed.RouteEdit:
		n.PlacementKey = "gen_edit_placement"
	case hostneed.RouteMusic:
		n.PlacementKey = "musicgen_placement"
	case hostneed.RouteAnimate:
		n.PlacementKey = "animategen_placement"
		n.RAMPair = func(vramGiB float64, cardsGiB []float64) hostneed.Need {
			f := hostneed.Facts{Cfg: cfg, VRAMGiB: vramGiB, CardsGiB: cardsGiB, Placement: hostneed.PlacementMulticard}
			if need, ok := hostneed.ForAnimateCardOnly(cfg, cfg.AnimateGenResidentGB, f); ok {
				return need
			}
			return hostneed.ClassDefault(f)
		}
	default:
		n.PlacementKey = "imagegen_placement"
	}
	return n
}

// dynamicVideoNeed builds a dynamic (1..N card) mediaNeed for video routes (LTX-2.5, Wan 2.2, Hunyuan, etc.).
func dynamicVideoNeed(cfg config.Config, token, renderFamily string, over hostneed.VideoOverrides, fb config.VideoFamilyBinding, params map[string]any) mediaNeed {
	est := estimateDynamicVideoGiB(cfg, renderFamily, over, fb, params)
	return mediaNeed{
		Kind:            needDynamic,
		Token:           token,
		PlacementKey:    "videogen_placement",
		Order:           cfg.GPUMulticardOrder,
		DynamicModelGiB: est,
		RAM:             videoRAM(cfg, renderFamily, over),
		RAMPair: func(vramGiB float64, cardsGiB []float64) hostneed.Need {
			f := hostneed.Facts{Cfg: cfg, VRAMGiB: vramGiB, CardsGiB: cardsGiB, Placement: hostneed.PlacementMulticard}
			if need, ok := hostneed.ForVideoCardOnly(cfg, renderFamily, over, fb.WanResidentGB, cfg.ComfyExtraArgs, f); ok {
				return need
			}
			return hostneed.ClassDefault(f)
		},
	}
}

// estimateDynamicRouteGiB estimates total working VRAM (model weights + dynamic activations)
// for an image, edit, music, or animate job without enforcing any hardcoded size caps.
func estimateDynamicRouteGiB(route hostneed.Route, cfg config.Config, params map[string]any) float64 {
	// Ask hostneed with VRAMGiB=0 so it reports the raw model weight sum on disk (or documented defaults).
	need, ok := hostneed.ForRoute(route, cfg, hostneed.Facts{Cfg: cfg, VRAMGiB: 0})
	weights := 0.0
	if ok && need.GiB > 0 {
		weights = need.GiB
	}
	if weights <= 0 {
		switch route {
		case hostneed.RouteMusic:
			weights = 10.0
		case hostneed.RouteAnimate:
			weights = 24.0
		default:
			weights = 12.0
		}
	}
	// For image/edit families that release the text encoder before DiT sampling via OffloadFreeAfterEncode
	// (e.g. krea2 bf16 ~24.5 GiB DiT + ~8.3 GiB TE; qwen-image-edit-2511 fp8 ~20.4 GiB DiT + ~9.4 GiB TE),
	// subtract the non-overlapping text-encoder share so 2-card recipes fit 2x16 GiB instead of grabbing a 3rd card
	// while heavier bf16 families or large canvases still scale dynamically to 3..N cards.
	if (route == hostneed.RouteImage || route == hostneed.RouteEdit) {
		fam := strings.ToLower(strings.TrimSpace(cfg.ImageGenFamily))
		if route == hostneed.RouteEdit {
			fam = strings.ToLower(strings.TrimSpace(cfg.GenEditFamily))
		}
		teOverlap := 0.0
		switch {
		case fam == "krea2" && weights > 26.0:
			teOverlap = 8.3
		case (route == hostneed.RouteEdit || strings.HasPrefix(fam, "qwen-image")) && weights > 25.0:
			teOverlap = 8.5
		}
		if teOverlap > 0 {
			weights = math.Max(14.0, weights-teOverlap)
		}
	}
	// Scale activation estimate dynamically with requested canvas / edit refs / frames.
	act := 2.5
	switch route {
	case hostneed.RouteImage:
		w := paramIntOr(params, "width", 0)
		h := paramIntOr(params, "height", 0)
		if w > 0 && h > 0 {
			mp := float64(w*h) / 1e6
			if mp > 1.0 {
				act = math.Max(act, 1.8*mp)
			}
		}
	case hostneed.RouteEdit:
		res := paramIntOr(params, "resolution", cfg.GenEditResolution)
		if res <= 0 {
			res = 1024
		}
		perImgMP := float64(res*res) / 1e6
		mpParam := paramFloat(params, "megapixels")
		if mpParam <= 0 {
			mpParam = cfg.GenEditMegapixels
		}
		if mpParam > 0 {
			perImgMP = math.Max(perImgMP, mpParam)
		}
		refs := 1 + len(imagegenStrings(params["images"]))
		mp := float64(refs+1) * perImgMP
		act = math.Max(act, 1.5*mp)
	case hostneed.RouteAnimate:
		w := paramIntOr(params, "width", 482)
		h := paramIntOr(params, "height", 854)
		f := paramIntOr(params, "frames", 81)
		tokens := float64(((w+15)/16)*((h+15)/16)*(((f-1)/4)+2)) / 1000.0
		act = math.Max(3.0, 0.20*tokens)
	}
	return weights + act
}

// estimateDynamicVideoGiB estimates total working VRAM for any video clip size & quant (including bf16 LTX-2.5).
func estimateDynamicVideoGiB(cfg config.Config, renderFamily string, over hostneed.VideoOverrides, fb config.VideoFamilyBinding, params map[string]any) float64 {
	need, ok := hostneed.ForVideo(cfg, renderFamily, hostneed.Facts{Cfg: cfg, VRAMGiB: 0})
	weights := 0.0
	if ok && need.GiB > 0 {
		weights = need.GiB
	}
	if weights <= 0 {
		if renderFamily == "ltx25" {
			t := strings.ToLower(strings.TrimSpace(over.Transformer))
			if t == "" {
				t = strings.ToLower(strings.TrimSpace(fb.Transformer))
			}
			if strings.Contains(t, "bf16") {
				weights = 53.5 // 39.1 GiB bf16 DiT + 14.3 GiB Gemma TE
			} else {
				weights = 34.4 // 20.1 GiB int8 DiT + 14.3 GiB Gemma TE
			}
		} else {
			weights = 24.0
		}
	}
	// Note: for LTX-2.5, text encoder is normally released before DiT unless keep-resident; active peak is DiT + VAEs + activations.
	// Use max(TE, DiT + VAEs) as the non-overlapping peak so 2-card 720p int8 still fits 2 cards while 39 GiB bf16 or long 1080p scales to 3-4 cards!
	w := paramIntOr(params, "width", fb.Width)
	h := paramIntOr(params, "height", fb.Height)
	f := paramIntOr(params, "frames", fb.Frames)
	if renderFamily == "ltx25" {
		if w <= 0 {
			w = 1920
		}
		if h <= 0 {
			h = 1088
		}
		if f <= 0 {
			f = 121
		}
		tokens := float64((w/32)*(h/32)*(((f-1)/8)+1)) / 1000.0
		act := math.Max(2.5, 2.34+math.Max(0, tokens-14.08)*0.1175)
		// Subtract TE overlap (14.3 GiB) since TE is unloaded before DiT sampling:
		ditPlusVAE := math.Max(20.1, weights-14.3) + 1.8
		return math.Max(16.0, ditPlusVAE+act)
	}
	if w <= 0 {
		w = 832
	}
	if h <= 0 {
		h = 480
	}
	if f <= 0 {
		f = 49
	}
	tokens := float64(((w+15)/16)*((h+15)/16)*(((f-1)/4)+1)) / 1000.0
	act := math.Max(2.5, math.Min(15.2, 0.31*tokens))
	// Wan experts load one at a time (~14.4 GiB) + VAE + activations.
	expertPeak := math.Min(weights, 15.0)
	if weights > 30.0 {
		expertPeak = weights / 2.0
	}
	return expertPeak + act + 1.2
}

// planDynamic selects the optimal 1..N card set for a dynamic media job right now:
// free non-display cards first, scaling up to N cards as needed, and optionally including the idle
// display card as bounded storage (<= displayCapPct and preserving displayFloorGiB) only when the
// operator is idle/away and the display card is not already busy.
func planDynamic(need mediaNeed, cards []gpuprobe.Card, busy map[string]bool, displayIdleOK bool, displayCapPct int, displayFloorGiB ...float64) mediaPlan {
	if len(cards) == 0 {
		return mediaPlan{whole: true}
	}
	floorGiB := 0.0
	if len(displayFloorGiB) > 0 && displayFloorGiB[0] > 0 {
		floorGiB = displayFloorGiB[0]
	}
	nonDispIDs, _ := nonDisplayCards(cards)
	if len(nonDispIDs) == 0 {
		// Single-GPU display-only machine (e.g. laptop or 1-card desktop): let single-card allocator handle it.
		return mediaPlan{auto: true, dynamicPlacement: config.PlacementSingle}
	}
	ordered := preferredCards(cards, nonDispIDs, need.Order)
	// Partition into FREE right now vs BUSY right now (preserving gpu_multicard_order within each).
	var freeIDs, busyIDs []string
	for _, id := range ordered {
		if busy[strings.ToLower(id)] {
			busyIDs = append(busyIDs, id)
		} else {
			freeIDs = append(freeIDs, id)
		}
	}
	ranked := append(append([]string(nil), freeIDs...), busyIDs...)
	usableOf := func(id string) float64 {
		c, ok := lookupCard(cards, id)
		if !ok {
			return 0
		}
		return math.Max(0, c.VRAMTotalGiB-dynamicCardReserveGiB)
	}

	needGiB := need.DynamicModelGiB
	// 1. Does the job fit comfortably on ONE card? Prefer a FREE non-display card (avoiding vLLM eviction!).
	for _, id := range ranked {
		if needGiB > 0 && usableOf(id) >= needGiB {
			return mediaPlan{
				ids:              []string{id},
				instance:         true,
				dynamicPlacement: config.PlacementSingle,
			}
		}
	}

	// 2. Check whether the idle display card can contribute bounded storage if needed (Law L6).
	var dispCard *gpuprobe.Card
	dispRoom := 0.0
	if displayIdleOK && displayCapPct > 0 {
		for i := range cards {
			c := cards[i]
			if c.Display && !c.DisplayUnknown {
				if busy[strings.ToLower(c.LeaseID())] {
					break
				}
				total := c.VRAMTotalGiB
				used := math.Max(0, c.VRAMTotalGiB-c.VRAMFreeGiB)
				room := total*float64(displayCapPct)/100.0 - used - dynamicDisplayHeadroom
				if floorGiB > 0 {
					floorRoom := c.VRAMFreeGiB - floorGiB - dynamicDisplayHeadroom
					if floorRoom < room {
						room = floorRoom
					}
				}
				if room >= dynamicMinDisplayShareGB {
					cp := c
					dispCard = &cp
					dispRoom = math.Floor(room*10) / 10
				}
				break
			}
		}
	}

	// 3. Only 1 non-display card exists and idle display cannot make it a pair -> run single-card cleanly (never refuse!).
	if len(ranked) == 1 && dispCard == nil {
		return mediaPlan{
			ids:              []string{ranked[0]},
			instance:         true,
			dynamicPlacement: config.PlacementSingle,
		}
	}

	// 4. Scale across 2..N cards (NO hardcoded 2-card or 4-card ceiling!): pick the minimum set covering needGiB.
	// When the free non-display cards alone cannot cover needGiB (so this call must queue behind
	// busy cards anyway) and the busy cards alone already cover needGiB with >= 2 cards, select
	// from busyIDs (in gpu_multicard_order) so the queued waiter waits behind the active multicard
	// holder instead of claiming a free card and locking out single-card work (such as an agent
	// fallback seat on GPU 0).
	selectPool := ranked
	if len(freeIDs) > 0 && len(busyIDs) >= 2 {
		freeCap := 0.0
		for _, id := range freeIDs {
			freeCap += usableOf(id)
		}
		freeCovers := len(freeIDs) >= 2 && (needGiB <= 0 || freeCap >= needGiB)
		if !freeCovers {
			busyCap := 0.0
			for _, id := range busyIDs {
				busyCap += usableOf(id)
			}
			if needGiB <= 0 || busyCap >= needGiB {
				selectPool = busyIDs
			}
		}
	}
	var chosen []string
	accum := 0.0
	for _, id := range selectPool {
		chosen = append(chosen, id)
		accum += usableOf(id)
		if len(chosen) >= 2 && (needGiB <= 0 || accum >= needGiB) {
			break
		}
	}
	dispShare := 0.0
	if dispCard != nil && (len(chosen) < 2 || (needGiB > 0 && accum < needGiB)) {
		deficit := needGiB - accum
		if deficit <= 0 {
			deficit = dispRoom
		}
		dispShare = math.Min(dispRoom, math.Ceil(deficit*10)/10)
		if dispShare >= dynamicMinDisplayShareGB {
			chosen = append(chosen, dispCard.LeaseID())
		} else {
			dispShare = 0
		}
	}
	if len(chosen) < 2 {
		return mediaPlan{
			ids:              chosen,
			instance:         true,
			dynamicPlacement: config.PlacementSingle,
		}
	}
	sort.Strings(chosen)
	return mediaPlan{
		ids:               chosen,
		pair:              true,
		dynamicPlacement:  config.PlacementAuto,
		displayStorageGiB: dispShare,
	}
}

// busyCardSet returns the set of lower-cased card lease IDs currently held by an active lease
// or occupied by a loaded llama-swap seat, so dynamic placement picks free cards first.
func (p *Pipeline) busyCardSet(ctx context.Context, m *gpulease.Manager, cards []gpuprobe.Card) map[string]bool {
	busy := map[string]bool{}
	if m != nil {
		for _, r := range m.Leases() {
			if len(r.Devices) == 0 {
				for _, c := range cards {
					busy[strings.ToLower(c.LeaseID())] = true
				}
				return busy
			}
			for _, id := range r.Devices {
				busy[strings.ToLower(id)] = true
			}
		}
	}
	for id, info := range gpualloc.ResidentSeats(ctx, p.cfg, cards, nil) {
		if len(info.Seats) > 0 {
			busy[strings.ToLower(id)] = true
		}
	}
	return busy
}

// dynamicDisplayAllowed reports whether the operator's idle display gate currently permits bounded storage use (Law L6).
func (p *Pipeline) dynamicDisplayAllowed(cards []gpuprobe.Card) (bool, int, float64) {
	capPct := p.cfg.LiveGPUDisplayCap()
	floorGiB := p.cfg.DisplayFloorGiB()
	if capPct <= 0 {
		return false, 0, floorGiB
	}
	if gpualloc.DisplayBusy(p.cfg, cards) != "" {
		return false, capPct, floorGiB
	}
	return true, capPct, floorGiB
}

// planUsesDisplay reports whether ids include any display or display-unknown card.
func planUsesDisplay(cards []gpuprobe.Card, ids []string) bool {
	if len(ids) == 0 {
		return false
	}
	want := make(map[string]bool, len(ids))
	for _, id := range ids {
		want[strings.ToLower(id)] = true
	}
	for _, c := range cards {
		if (c.Display || c.DisplayUnknown) && want[strings.ToLower(c.LeaseID())] {
			return true
		}
	}
	return false
}

// acquireInheritedDynamic serves a dynamic (auto) media call running inside a parent GPU lease.
// It adapts to whatever 1..N cards the parent lease holds (1 card -> single, 2..N cards -> auto).
func (p *Pipeline) acquireInheritedDynamic(ctx context.Context, inherited, held []string, wait time.Duration, need mediaNeed) (mediaGrant, bool, string, error) {
	cards, _, _ := p.alloc.CardTable(ctx, p.cfg)
	if len(held) == 0 {
		// Whole-node parent lease: let the runner use single-card or auto on all visible non-display cards.
		core.MarkWorking(ctx)
		return mediaGrant{Env: inherited, Release: func() {}, Placement: config.PlacementSingle}, true, "", nil
	}
	ids := append([]string(nil), held...)
	sort.Strings(ids)
	if !mediaSlots.take(ids, wait) {
		return mediaGrant{}, true, "", &errGPUBusy{detail: "the cards of the inherited lease are busy here"}
	}
	core.MarkWorking(ctx)
	var once sync.Once
	release := func() { once.Do(func() { mediaSlots.release(ids) }) }
	g := mediaGrant{Env: inherited, Release: release}
	if len(ids) == 1 {
		g.Placement = config.PlacementSingle
		if c, ok := lookupCard(cards, ids[0]); ok {
			g.Card, g.API = &c, p.instanceEndpoint(c)
		}
	} else {
		g.Placement = config.PlacementAuto
		g.Devices = ids
	}
	return g, true, "", nil
}
