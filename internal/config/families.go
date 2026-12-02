package config

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
)

// Named, license-tagged media families (ADR 0058).
//
// A node has ONE default image binding (imagegen_*) and ONE default edit binding
// (gen_edit_*). imagegen_families / gen_edit_families add NAMED bindings beside them:
// a request selects one with its `family` param, and a request without one keeps
// rendering exactly what it rendered before. That is how an opt-in model such as
// Qwen-Image-2.1 ships: never a default, never a seed default, always an explicit
// per-request opt-in whose every result carries its license.
//
// An overlay is a JSON object of this Config's own keys plus two meta keys:
//
//	"license":        string, required, non-empty — the model's license name
//	"commercial_use": bool,   required — published on every result and status row
//
// Resolution builds the family's EFFECTIVE config: this node's config, with every
// MODEL-BINDING key of that route cleared (so a family never inherits the default's
// checkpoint, LoRA, preset or pool), and then the overlay's keys applied. The route
// keys (script, engine, timeout, reserve) and the machine's launch keys (comfy_*)
// stay inherited unless the overlay sets them.

// FamilyOverlay is one named binding's keys, verbatim from the config file. Keys are
// validated at load (validateFamilies); values are decoded into the matching Config
// field's own type, so a wrong type fails the load by name.
type FamilyOverlay map[string]json.RawMessage

// FamilyQwenImage21 is the Qwen-Image-2.1 graph family (render/wf-qwen-image-21.mjs):
// the only family with an RGBA VAE, so the only one transparent output applies to.
const FamilyQwenImage21 = "qwen-image-2.1"

// FamilyFlux3Klein is the FLUX 3 Image Klein graph family (render/wf-flux3-klein.mjs on ComfyUI; sd.cpp's flux3 support on
// the sd.cpp engine): the only family that reads imagegen_upsampler.
const FamilyFlux3Klein = "flux3-klein"

// UpsamplerFile is the upsampler file the ComfyUI flux3-klein graph runs in-graph (imagegen_upsampler ending in .safetensors), "" for any
// other binding, for the model form and on the sd.cpp engine (which has no graph to run a file in).
func (c Config) UpsamplerFile() string {
	u := strings.TrimSpace(c.ImageGenUpsampler)
	if c.ImageGenFamily != FamilyFlux3Klein || c.ImageGenEngine == "sdcpp" || !upsamplerIsFile(u) {
		return ""
	}
	return u
}

// UpsamplerModel is the llama-swap model the harness calls for a flux3-klein binding's caption before the media lease: imagegen_upsampler in
// its model form on either engine, "" for any other binding, for the file form on ComfyUI and for a file named on the sd.cpp engine (a
// misbinding the config warns about).
func (c Config) UpsamplerModel() string {
	u := strings.TrimSpace(c.ImageGenUpsampler)
	if c.ImageGenFamily != FamilyFlux3Klein || u == "" || upsamplerIsFile(u) {
		return ""
	}
	return u
}

func upsamplerIsFile(u string) bool { return strings.HasSuffix(strings.ToLower(u), ".safetensors") }

// EditFamily2511 names the default edit graph (Qwen-Image-Edit 2511), which an empty
// gen_edit_family selects.
const EditFamily2511 = "qwen-image-edit-2511"

// FamilyInfo is what a request resolved to: which binding answered and under which
// license. CommercialUse nil = the binding declares no license (the default binding
// on a box that never set imagegen_license).
type FamilyInfo struct {
	// Name is the request-facing name: an overlay's key, or the default binding's
	// family ("" when the default binding names none — the generic SDXL graph).
	Name string
	// Family is the graph family the binding renders with (imagegen_family /
	// gen_edit_family after the overlay).
	Family        string
	Engine        string
	License       string
	CommercialUse *bool
	Default       bool
}

// NonCommercial reports a binding that declared commercial_use false.
func (f FamilyInfo) NonCommercial() bool { return f.CommercialUse != nil && !*f.CommercialUse }

// VideoFamilyBinding is one video family's per-machine weight/behavior override,
// an entry of Config.VideoGenFamilies. Every field mirrors a top-level videogen_*
// key, scoped to ONE family (ADR: bigger-models-2026-09-24.md "Interim Phase 2
// round 2"). All fields are optional; an empty field means "the render script's
// own builder default for this family", never another family's bound value —
// see (Config).ResolveVideoFamilyBinding for how this is resolved against a
// request's family choice.
// Placement and WanResidentGB mirror videogen_placement / videogen_wan_resident_gb
// (the card-only Wan placement).
type VideoFamilyBinding struct {
	UnetHigh         string  `json:"unet_high,omitempty"`
	UnetLow          string  `json:"unet_low,omitempty"`
	TextEncoder      string  `json:"text_encoder,omitempty"`
	Transformer      string  `json:"transformer,omitempty"`
	VideoVAE         string  `json:"video_vae,omitempty"`
	AudioVAE         string  `json:"audio_vae,omitempty"`
	LatentUpscaler   string  `json:"latent_upscaler,omitempty"`
	WanVirtualVramGB float64 `json:"wan_virtual_vram_gb,omitempty"`
	WanLoader        string  `json:"wan_loader,omitempty"`
	WanDecode        string  `json:"wan_decode,omitempty"`
	Placement        string  `json:"placement,omitempty"`
	WanResidentGB    float64 `json:"wan_resident_gb,omitempty"`
	FPS              int     `json:"fps,omitempty"`
	Width            int     `json:"width,omitempty"`
	Height           int     `json:"height,omitempty"`
	Frames           int     `json:"frames,omitempty"`
	PoolVvramGB      float64 `json:"pool_vvram_gb,omitempty"`
	PoolCompute      string  `json:"pool_compute,omitempty"`
	PoolDonor        string  `json:"pool_donor,omitempty"`
	UpscaleModel     string  `json:"upscale_model,omitempty"`
	UpscaleWidth     int     `json:"upscale_width,omitempty"`
	UpscaleHeight    int     `json:"upscale_height,omitempty"`
	// License and CommercialUse declare the family's license, with the same
	// contract as imagegen_license / imagegen_commercial_use: both or neither (a
	// license with no commercial verdict cannot tag a result), published on every
	// result, ledger row and status row, and nothing else — no warning text, no gate
	// (CT-47, operator order 2026-10-01). Unlike the weight fields they belong to the
	// MODEL FAMILY, so they apply to this box's own default family too (see
	// ResolveVideoFamilyBinding). Empty / nil = undeclared, which a reader treats as
	// UNKNOWN, never commercial-safe.
	License       string `json:"license,omitempty"`
	CommercialUse *bool  `json:"commercial_use,omitempty"`

	// Engine selects the renderer for this family: "" or "comfy" = ComfyUI through
	// render/comfy-video.mjs (every field above); "sdcpp" = stable-diffusion.cpp's
	// `sd-cli -M vid_gen` through render/sdcpp-video.mjs, a spawn-per-job native
	// binary on a Vulkan GPU (no ComfyUI, no Python). An sdcpp family may carry any
	// name (see Config.SdcppVideoFamily), and its entry wins wholesale: none of the
	// flat videogen_* weight keys reach it. FPS, Width, Height and Frames above are
	// shared with the comfy fields.
	Engine string `json:"engine,omitempty"`
	// SdcppBin is the sd-cli binary; SdcppModel the diffusion model (--diffusion-model);
	// SdcppHighNoiseModel the optional Wan2.2 high-noise expert (--high-noise-diffusion-model);
	// SdcppVAE and SdcppT5xxl the companion files. All full paths.
	SdcppBin            string `json:"sdcpp_bin,omitempty"`
	SdcppModel          string `json:"sdcpp_model,omitempty"`
	SdcppHighNoiseModel string `json:"sdcpp_high_noise_model,omitempty"`
	SdcppVAE            string `json:"sdcpp_vae,omitempty"`
	SdcppT5xxl          string `json:"sdcpp_t5xxl,omitempty"`
	// SdcppBackend is sd-cli's --backend value (e.g. "vulkan0"). REQUIRED when the
	// engine is sdcpp and never a CPU assignment: no model runs on CPU on this engine
	// (see CPUBackendRefusal).
	SdcppBackend string `json:"sdcpp_backend,omitempty"`
	// SdcppExtraArgs are appended to the sd-cli invocation after the script's own flags.
	// An element that changes the backend or placement is refused (ExtraArgsRefusal).
	SdcppExtraArgs []string `json:"sdcpp_extra_args,omitempty"`
	// SdcppMaxTokens is the latent-token cap for this family on an iGPU whose driver resets
	// the GPU when one dispatch outlives its 2 s lockup timeout (amdgpu's default): a request
	// whose LatentTokens exceeds it is a typed non-retryable defer before anything spawns.
	// 0 = no cap (no check). SdcppVAEStride (8 or 16: the VAE's spatial downsampling, 16 for
	// the Wan2.2 VAE, 8 for Wan2.1) is REQUIRED when a cap is set.
	SdcppMaxTokens int `json:"sdcpp_max_tokens,omitempty"`
	SdcppVAEStride int `json:"sdcpp_vae_stride,omitempty"`
	// SdcppTAE is the OPT-IN tiny autoencoder (sd-cli --taesd; lightx2v taew2_2 is the
	// verified one, lighttaew2_2 is broken in this sd.cpp: never bind it). A request with
	// fast=true decodes with it (299 s -> 2.8 s for 17 frames at SSIM 0.95); the full VAE
	// stays the default, and without this key fast is a no-op on the sdcpp lane that says so.
	SdcppTAE string `json:"sdcpp_tae,omitempty"`
	// HighNoiseCFG, HighNoiseSteps and HighNoiseSampler are the A14B high-noise expert's own
	// sampling recipe (sd-cli --high-noise-cfg-scale / --high-noise-steps /
	// --high-noise-sampling-method; sd-cli's default there is cfg 7.0, which doubles the
	// iGPU time of a distilled recipe). They need sdcpp_high_noise_model.
	HighNoiseCFG     float64 `json:"high_noise_cfg,omitempty"`
	HighNoiseSteps   int     `json:"high_noise_steps,omitempty"`
	HighNoiseSampler string  `json:"high_noise_sampler,omitempty"`
	// Steps, CFG, FlowShift and Sampler are the family's sampling recipe (0 / ""
	// = sd-cli's own default). A per-request `steps` wins over Steps.
	Steps     int     `json:"steps,omitempty"`
	CFG       float64 `json:"cfg,omitempty"`
	FlowShift float64 `json:"flow_shift,omitempty"`
	Sampler   string  `json:"sampler,omitempty"`
}

// WanMulticard reports a binding that asks for the card-only Wan placement (videogen_placement / placement: multicard).
func (b VideoFamilyBinding) WanMulticard() bool {
	return strings.TrimSpace(b.Placement) == PlacementMulticard
}

// WanAuto reports a binding that asks for dynamic VRAM-driven card placement (videogen_placement / placement: auto).
func (b VideoFamilyBinding) WanAuto() bool {
	return strings.TrimSpace(b.Placement) == PlacementAuto
}

// UsesSdcpp reports a video binding whose engine is stable-diffusion.cpp.
func (b VideoFamilyBinding) UsesSdcpp() bool { return b.Engine == EngineSdcpp }

// videoFamilyWanSentinel mirrors internal/pipeline's own unexported constant of
// the same value (render/comfy-video.mjs's runner default family). Both packages
// pin it independently — config must not import pipeline (it would cycle back:
// pipeline already imports config) — and TestVideoFamilyWanSentinelMirrorsPipeline
// keeps the two from drifting apart.
const videoFamilyWanSentinel = "wan22"

// knownVideoFamilies is the runner's CLOSED dispatch set (render/comfy-video.mjs:
// `flags.model === "ace"|"h3"|"ltx25"|"hunyuan"`, else Wan), mirrored so a
// videogen_families key typo is refused at load time instead of silently never
// matching. "ace" renders on the video route too (an I2V "style tags" mode driven
// by ACE-Step) but VideoFamilyBinding has no ACE-specific fields (its graph binds
// no per-machine weights today), so it is a valid key that simply never resolves
// a non-empty binding.
var knownVideoFamilies = map[string]bool{
	videoFamilyWanSentinel: true, "ltx25": true, "h3": true, "hunyuan": true, "ace": true,
}

// defaultVideoFamily is this box's OWN configured family, canonicalized to the
// spelling videogen_families is keyed by ("" -> "wan22", matching videogen_family's
// own documented default).
func (c Config) defaultVideoFamily() string {
	if fam := strings.TrimSpace(c.VideoGenFamily); fam != "" {
		return fam
	}
	return videoFamilyWanSentinel
}

// VideoDefaultFamilyBinding is this box's default video family's binding, built
// from the flat videogen_* keys — i.e. exactly what every render used before
// videogen_families existed. A request that renders this box's OWN configured
// family (no override, or an override naming the same family) always uses this,
// never a videogen_families entry — back-compat for every config that predates
// per-family binding.
func (c Config) VideoDefaultFamilyBinding() VideoFamilyBinding {
	return VideoFamilyBinding{
		UnetHigh: c.VideoGenUnetHigh, UnetLow: c.VideoGenUnetLow, TextEncoder: c.VideoGenTextEncoder,
		Transformer: c.VideoGenTransformer, VideoVAE: c.VideoGenVideoVAE, AudioVAE: c.VideoGenAudioVAE,
		LatentUpscaler: c.VideoGenLatentUpscaler, WanVirtualVramGB: c.VideoGenWanVirtualVramGB,
		WanLoader: c.VideoGenWanLoader, WanDecode: c.VideoGenWanDecode, Placement: c.VideoGenPlacement, WanResidentGB: c.VideoGenWanResidentGB, FPS: c.VideoGenFPS, Width: c.VideoGenWidth, Height: c.VideoGenHeight,
		Frames: c.VideoGenFrames, PoolVvramGB: c.VideoGenPoolVvramGB, PoolCompute: c.VideoGenPoolCompute,
		PoolDonor: c.VideoGenPoolDonor, UpscaleModel: c.VideoGenUpscaleModel,
		UpscaleWidth: c.VideoGenUpscaleWidth, UpscaleHeight: c.VideoGenUpscaleHeight,
	}
}

// ResolveVideoFamilyBinding returns the effective per-family binding for a
// RESOLVED render family (renderFamily — already canonicalized against the
// runner's dispatch set by the caller, e.g. internal/pipeline.canonicalVideoFamily;
// "" is treated as this box's own default family, matching resolveVideoFamily's
// "nothing bound anywhere" case).
//
// An EXPLICIT videogen_families[renderFamily] entry, when present, always wins
// for a family other than this box's own default — that is the opt-in fix for a
// SPECIFIC cross-family leak (e.g. an ltx25-seated box's text encoder reaching an
// overridden Wan render; bigger-models-2026-09-24.md). Absent an explicit entry —
// this box's own default family, or any other family nobody has scoped yet —
// resolution falls back to the flat videogen_* keys UNCHANGED. That fallback is
// deliberate back-compat, not a gap: it preserves the pre-existing, documented
// pattern of a box's flat keys carrying a DIFFERENT family's weights as an
// intentional fallback (e.g. Wan GGUF files left bound on videogen_unet_high/low
// on an ltx25-seated box specifically so a bare `model:"wan"` override still
// renders with them — TestRunGenerateVideo_OverrideProvenanceEndToEnd). A config
// that has never set videogen_families therefore behaves byte-for-byte as before
// this key existed; an operator closes a specific leak by adding ONLY the keys
// that need their own family-distinct value, nothing else has to change.
//
// The post-decode upscaler (upscale_model with its width and height) is the one part
// of an explicit entry that falls back to the flat keys: it belongs to the machine,
// so an entry that names none keeps videogen_upscale_*; an entry that names its own
// model keeps its own model and size.
//
// The license pair is the one exception to "the default family never reads its
// videogen_families entry": a license describes the model, not the weight files, so
// the pair is read from the family's own entry whichever way the weights resolved
// (the default family included), and a family with no entry carries none.
func (c Config) ResolveVideoFamilyBinding(renderFamily string) VideoFamilyBinding {
	renderFamily = strings.TrimSpace(renderFamily)
	fb := c.VideoDefaultFamilyBinding()
	if renderFamily != "" && renderFamily != c.defaultVideoFamily() {
		if ov, ok := c.VideoGenFamilies[renderFamily]; ok {
			fb = ov
			// The post-decode upscaler is this MACHINE's (one ESRGAN file that enlarges any
			// family's frames), not a family weight: an entry that names none keeps the box's
			// videogen_upscale_* keys. Replaced with the rest of the binding, a Wan entry on an
			// ltx25-seated box rendered `upscale: true` at the native size and reported success
			// (2026-11-29: 1920x1080 asked, 768x432 written).
			if fb.UpscaleModel == "" {
				fb.UpscaleModel, fb.UpscaleWidth, fb.UpscaleHeight = c.VideoGenUpscaleModel, c.VideoGenUpscaleWidth, c.VideoGenUpscaleHeight
			}
		}
	}
	name := renderFamily
	if name == "" {
		name = c.defaultVideoFamily()
	}
	// An sdcpp entry (CT-49) is a whole binding for ITS family, the box's default
	// included: the flat videogen_* keys name ComfyUI filenames and mean nothing to
	// sd-cli, so falling back to them would hand it comfy weights. No pre-existing
	// config sets engine, so this branch never fires for one.
	if ov, ok := c.VideoGenFamilies[name]; ok && ov.UsesSdcpp() {
		return ov
	}
	if ov, ok := c.VideoGenFamilies[name]; ok {
		fb.License, fb.CommercialUse = ov.License, ov.CommercialUse
	}
	return fb
}

// overlayKind is the per-route contract for one families map.
type overlayKind struct {
	key       string   // the config key ("imagegen_families")
	prefixes  []string // key prefixes an overlay may set
	clear     []string // model-binding keys cleared before the overlay applies
	inherited []string // route keys kept from the node (documentation + coverage test)
	forbidden map[string]string
}

// imageBindingKeys are the image route's MODEL-BINDING keys: what a family replaces
// wholesale. Every imagegen_*/sdcpp_* key is in exactly one of clear / inherited /
// forbidden (TestEveryMediaKeyIsClassifiedForOverlays).
var imageOverlay = overlayKind{
	key:      "imagegen_families",
	prefixes: []string{"imagegen_", "sdcpp_", "comfy_"},
	clear: []string{
		"imagegen_ckpt", "imagegen_family", "imagegen_vae", "imagegen_steps", "imagegen_cfg",
		"imagegen_sampler", "imagegen_scheduler", "imagegen_preset", "imagegen_clip", "imagegen_lora",
		"imagegen_lora_strength", "imagegen_shift", "imagegen_pool_vvram_gb", "imagegen_pool_compute",
		"imagegen_pool_donor", "imagegen_placement", "imagegen_schedule", "imagegen_license", "imagegen_commercial_use",
		"imagegen_upsampler",
		"sdcpp_model", "sdcpp_model_kind", "sdcpp_vae", "sdcpp_clip_l", "sdcpp_clip_g", "sdcpp_t5xxl",
		"sdcpp_llm", "sdcpp_extra_args",
	},
	inherited: []string{
		"imagegen_script", "imagegen_engine", "imagegen_timeout_sec", "imagegen_reserve_vram",
		"sdcpp_bin", "sdcpp_script",
	},
	forbidden: map[string]string{
		"imagegen_families":            "families do not nest",
		"imagegen_license":             "use the overlay's own \"license\" key",
		"imagegen_commercial_use":      "use the overlay's own \"commercial_use\" key",
		"imagegen_refiner_model":       "the prompt refiner is this node's text-tier preprocessing, shared by every image family",
		"imagegen_refiner_timeout_sec": "the prompt refiner is this node's text-tier preprocessing, shared by every image family",
	},
}

// ImageOverlayClearKeys lists the image route's model-binding keys a family replaces wholesale (the overlay's clear
// list). internal/mediacap reads it to prove that its recipe classifies every one of them, so a key cannot join the
// list without someone deciding whether it is part of what an image family IS.
func ImageOverlayClearKeys() []string { return append([]string(nil), imageOverlay.clear...) }

var editOverlay = overlayKind{
	key:      "gen_edit_families",
	prefixes: []string{"gen_edit_", "comfy_"},
	clear: []string{
		"gen_edit_unet", "gen_edit_family", "gen_edit_preset", "gen_edit_lora", "gen_edit_lora_strength",
		"gen_edit_clip", "gen_edit_vae", "gen_edit_steps", "gen_edit_cfg", "gen_edit_sampler",
		"gen_edit_scheduler", "gen_edit_schedule", "gen_edit_megapixels", "gen_edit_resolution", "gen_edit_cache_device",
		"gen_edit_placement", "gen_edit_license", "gen_edit_commercial_use",
	},
	inherited: []string{"gen_edit_script", "gen_edit_timeout_sec"},
	forbidden: map[string]string{
		"gen_edit_families":       "families do not nest",
		"gen_edit_license":        "use the overlay's own \"license\" key",
		"gen_edit_commercial_use": "use the overlay's own \"commercial_use\" key",
	},
}

// familyNameRe keeps names safe in a request param, a CLI flag, a ledger row and a
// fleet advertisement.
var familyNameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)

var (
	fieldIdxOnce sync.Once
	fieldIdx     map[string]int  // json tag -> Config field index
	pathTags     map[string]bool // json tags of path-typed fields (tilde-expanded)
)

func configFieldIndex() (map[string]int, map[string]bool) {
	fieldIdxOnce.Do(func() {
		fieldIdx = map[string]int{}
		t := reflect.TypeOf(Config{})
		for i := 0; i < t.NumField(); i++ {
			name := strings.SplitN(t.Field(i).Tag.Get("json"), ",", 2)[0]
			if name != "" && name != "-" {
				fieldIdx[name] = i
			}
		}
		// Path-typed fields, by address against a zero Config: the same enumeration
		// the load path expands, so an overlay's sdcpp_* paths get "~/" like the rest.
		var z Config
		zv := reflect.ValueOf(&z).Elem()
		byAddr := map[*string]bool{}
		for _, p := range pathFields(&z) {
			byAddr[p] = true
		}
		pathTags = map[string]bool{}
		for tag, i := range fieldIdx {
			f := zv.Field(i)
			if f.Kind() == reflect.String && byAddr[f.Addr().Interface().(*string)] {
				pathTags[tag] = true
			}
		}
	})
	return fieldIdx, pathTags
}

// applyOverlay builds the effective config for one overlay. The copy is shallow for
// the fields it does not touch (maps/slices shared with base and read-only there);
// every field it sets is freshly decoded, never decoded INTO base's backing storage.
func applyOverlay(base Config, name string, ov FamilyOverlay, kind overlayKind) (Config, string, bool, error) {
	where := fmt.Sprintf("%s[%q]", kind.key, name)
	var license string
	if raw, ok := ov["license"]; !ok {
		return base, "", false, fmt.Errorf("%s: \"license\" is required (the model's license name, e.g. \"Qwen Research License\")", where)
	} else if err := json.Unmarshal(raw, &license); err != nil || strings.TrimSpace(license) == "" {
		return base, "", false, fmt.Errorf("%s: \"license\" must be a non-empty string", where)
	}
	var commercial bool
	if raw, ok := ov["commercial_use"]; !ok {
		return base, "", false, fmt.Errorf("%s: \"commercial_use\" is required (true or false)", where)
	} else if err := json.Unmarshal(raw, &commercial); err != nil {
		return base, "", false, fmt.Errorf("%s: \"commercial_use\" must be true or false", where)
	}
	idx, paths := configFieldIndex()
	keys := make([]string, 0, len(ov))
	for k := range ov {
		if k != "license" && k != "commercial_use" {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	for _, k := range keys {
		if why, bad := kind.forbidden[k]; bad {
			return base, "", false, fmt.Errorf("%s: key %q is not allowed in a family overlay (%s)", where, k, why)
		}
		allowed := false
		for _, p := range kind.prefixes {
			if strings.HasPrefix(k, p) {
				allowed = true
				break
			}
		}
		if !allowed {
			return base, "", false, fmt.Errorf("%s: key %q is outside this overlay's keys (allowed: %s* plus \"license\", \"commercial_use\")",
				where, k, strings.Join(kind.prefixes, "*, "))
		}
		if _, known := idx[k]; !known {
			return base, "", false, fmt.Errorf("%s: unknown key %q (not a config key — typo?)", where, k)
		}
	}
	cp := base
	v := reflect.ValueOf(&cp).Elem()
	for _, k := range kind.clear {
		if i, ok := idx[k]; ok {
			v.Field(i).Set(reflect.Zero(v.Field(i).Type()))
		}
	}
	home, _ := os.UserHomeDir()
	for _, k := range keys {
		f := v.Field(idx[k])
		nv := reflect.New(f.Type())
		if err := json.Unmarshal(ov[k], nv.Interface()); err != nil {
			return base, "", false, fmt.Errorf("%s.%s: %w", where, k, err)
		}
		f.Set(nv.Elem())
		if paths[k] && home != "" {
			f.SetString(ExpandTilde(f.String(), home))
		}
	}
	// The overlay's instance keys are checked as a pair with the base's: an overlay that pins a card
	// under a named instance (or sets a bad name or port) is refused here, by name, at load and at call
	// time. A base that is already invalid is reported by its own check, not blamed on the overlay.
	if base.validateComfyInstance() == nil {
		if err := cp.validateComfyInstance(); err != nil {
			return base, "", false, fmt.Errorf("%s: %w", where, err)
		}
	}
	return cp, license, commercial, nil
}

// cudaDeviceRe is ComfyUI --cuda-device's accepted shape for a pin: an index or a
// comma list of indices ("all" is ComfyUI's "no pin", which is what "" means here).
var cudaDeviceRe = regexp.MustCompile(`^\d+(,\d+)*$`)

// validateMediaEnums refuses the new media keys' out-of-range values by name, at the
// config door — never as a runner exit 2 on every render. where prefixes the key
// ("" at the top level, `imagegen_families["x"].` inside an overlay).
func validateMediaEnums(c Config, where string) error {
	for _, kv := range [][2]string{{"imagegen_placement", c.ImageGenPlacement}, {"gen_edit_placement", c.GenEditPlacement}, {"musicgen_placement", c.MusicGenPlacement}, {"videogen_placement", c.VideoGenPlacement}, {"animategen_placement", c.AnimateGenPlacement}} {
		switch strings.TrimSpace(kv[1]) {
		case "", PlacementSingle, PlacementMulticard, PlacementAuto:
		default:
			return fmt.Errorf("%s%s: unknown placement %q (valid: \"\", %q, %q, %q)", where, kv[0], kv[1], PlacementSingle, PlacementMulticard, PlacementAuto)
		}
	}
	switch strings.TrimSpace(c.ImageGenSchedule) {
	case "", "official", "comfy", "turbo":
	default:
		return fmt.Errorf("%simagegen_schedule: unknown schedule %q (valid: \"\", \"official\", \"comfy\", \"turbo\")", where, c.ImageGenSchedule)
	}
	switch strings.TrimSpace(c.GenEditSchedule) {
	case "", "comfy", "turbo":
	default:
		return fmt.Errorf("%sgen_edit_schedule: unknown schedule %q (valid: \"\", \"comfy\", \"turbo\")", where, c.GenEditSchedule)
	}
	switch c.ComfyDynamicVRAM {
	case "", "on", "off":
	default:
		return fmt.Errorf("%scomfy_dynamic_vram: %q is not on, off or \"\"", where, c.ComfyDynamicVRAM)
	}
	if d := strings.ReplaceAll(c.ComfyCudaDevice, " ", ""); d != "" && !cudaDeviceRe.MatchString(d) {
		return fmt.Errorf("%scomfy_cuda_device: %q is not a ComfyUI device index or comma list (e.g. \"1\" or \"1,2\"; ComfyUI order, not nvidia-smi's)", where, c.ComfyCudaDevice)
	}
	switch c.GenEditFamily {
	case "", EditFamily2511, FamilyQwenImage21:
	default:
		return fmt.Errorf("%sgen_edit_family: unknown edit family %q (valid: \"\", %q, %q)", where, c.GenEditFamily, EditFamily2511, FamilyQwenImage21)
	}
	switch c.GenEditCacheDevice {
	case "", "auto", "gpu", "cpu", "off":
	default:
		return fmt.Errorf("%sgen_edit_cache_device: %q is not auto, gpu, cpu or off", where, c.GenEditCacheDevice)
	}
	if r := c.GenEditResolution; r < 0 || r > 4096 || r%32 != 0 {
		return fmt.Errorf("%sgen_edit_resolution: %d must be 0 (the builder default, 1024) or a multiple of 32 up to 4096", where, r)
	}
	switch c.VideoGenWanLoader {
	case "", "auto", "native", "gguf-distorch":
	default:
		return fmt.Errorf("%svideogen_wan_loader: %q is not \"\", \"auto\", \"native\" or \"gguf-distorch\"", where, c.VideoGenWanLoader)
	}
	if !validWanDecode(c.VideoGenWanDecode) {
		return fmt.Errorf("%svideogen_wan_decode: %q is not \"\", %s", where, c.VideoGenWanDecode, quotedList(WanDecodeModes))
	}
	if g := c.VideoGenWanResidentGB; math.IsNaN(g) || g < 0 || g > 64 {
		return fmt.Errorf("%svideogen_wan_resident_gb: %g must be 0 (the runner's default) or a number of GiB up to 64", where, g)
	}
	if g := c.AnimateGenResidentGB; math.IsNaN(g) || g < 0 || g > 64 {
		return fmt.Errorf("%sanimategen_resident_gb: %g must be 0 (the runner's default) or a number of GiB up to 64", where, g)
	}
	return nil
}

// WanDecodeModes is the vocabulary of videogen_wan_decode and of a videogen_families entry's
// wan_decode, with "" reading as the runner's default, tiled: render/wf-wan22-i2v.mjs
// WAN_DECODE_MODES is the same list (TestWanDecodeMirrorsTheBuilder reads it), so a mode the
// runner would refuse is refused here, at load, instead of as a runner exit on every render.
var WanDecodeModes = []string{"auto", "plain", "tiled"}

func validWanDecode(s string) bool { return s == "" || slices.Contains(WanDecodeModes, s) }

// quotedList renders ["a","b","c"] as `"a", "b" or "c"` for an enum error.
func quotedList(vs []string) string {
	q := make([]string, len(vs))
	for i, v := range vs {
		q[i] = fmt.Sprintf("%q", v)
	}
	if len(q) < 2 {
		return strings.Join(q, "")
	}
	return strings.Join(q[:len(q)-1], ", ") + " or " + q[len(q)-1]
}

// validateVideoFamilies refuses an unknown videogen_families key by name — the
// same "typo caught at the config door, not as a silently-ignored override"
// reasoning as validateFamilies below. A video family binding may declare a license
// pair (CT-47; both or neither, like the image defaults), but video family selection
// is still not a licensing gate — every family is reachable per-request via `model`
// with no commercial-use gate and no required declaration — so this checks the map's
// own keys, each entry's wan_loader enum and the pair. The native-vs-gguf mismatch
// (wan_loader:"native" with a .gguf expert file) cannot be caught here — it depends on which unet actually
// applies once an empty override falls back to the family's builder default —
// so the builder (render/wf-wan22-i2v.mjs) refuses that combination itself, at
// render time, with a named error.
func validateVideoFamilies(c Config) error {
	for _, name := range sortedVideoFamilyNames(c.VideoGenFamilies) {
		b := c.VideoGenFamilies[name]
		if err := validateVideoFamilyEngine(name, b); err != nil {
			return err
		}
		// A named sdcpp family may carry any name (it has no runner-dispatch
		// literal to mirror); every other entry must be one of the runner's families.
		if !knownVideoFamilies[name] && !b.UsesSdcpp() {
			names := make([]string, 0, len(knownVideoFamilies))
			for n := range knownVideoFamilies {
				names = append(names, n)
			}
			sort.Strings(names)
			return fmt.Errorf("videogen_families[%q]: unknown video family (valid: %s; or any name that sets \"engine\": \"sdcpp\")", name, strings.Join(names, ", "))
		}
		switch b.WanLoader {
		case "", "auto", "native", "gguf-distorch":
		default:
			return fmt.Errorf("videogen_families[%q].wan_loader: %q is not \"\", \"auto\", \"native\" or \"gguf-distorch\"", name, b.WanLoader)
		}
		if !validWanDecode(b.WanDecode) {
			return fmt.Errorf("videogen_families[%q].wan_decode: %q is not \"\", %s", name, b.WanDecode, quotedList(WanDecodeModes))
		}
		switch strings.TrimSpace(b.Placement) {
		case "", PlacementSingle, PlacementMulticard, PlacementAuto:
		default:
			return fmt.Errorf("videogen_families[%q].placement: unknown placement %q (valid: \"\", %q, %q, %q)", name, b.Placement, PlacementSingle, PlacementMulticard, PlacementAuto)
		}
		if g := b.WanResidentGB; math.IsNaN(g) || g < 0 || g > 64 {
			return fmt.Errorf("videogen_families[%q].wan_resident_gb: %g must be 0 (the runner's default) or a number of GiB up to 64", name, g)
		}
		switch {
		case strings.TrimSpace(b.License) != "" && b.CommercialUse == nil:
			return fmt.Errorf("videogen_families[%q]: license is set but commercial_use is not — declare both (a license with no commercial verdict cannot tag a result)", name)
		case strings.TrimSpace(b.License) == "" && b.CommercialUse != nil:
			return fmt.Errorf("videogen_families[%q]: commercial_use is set but license is not — declare both", name)
		}
	}
	return nil
}

func sortedVideoFamilyNames(m map[string]VideoFamilyBinding) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// validateFamilies is the load-time door for everything ADR 0058 adds: the new enum
// keys, the default bindings' license pairs, and every overlay (names, keys, license,
// and the overlay's own effective values).
func validateFamilies(c Config) error {
	if err := validateMediaEnums(c, ""); err != nil {
		return err
	}
	if err := licensePair("imagegen", c.ImageGenLicense, c.ImageGenCommercialUse); err != nil {
		return err
	}
	if err := licensePair("gen_edit", c.GenEditLicense, c.GenEditCommercialUse); err != nil {
		return err
	}
	if err := validateVideoFamilies(c); err != nil {
		return err
	}
	for _, kind := range []struct {
		k        overlayKind
		fams     map[string]FamilyOverlay
		defaultN string
	}{
		{imageOverlay, c.ImageGenFamilies, c.ImageGenFamily},
		{editOverlay, c.GenEditFamilies, c.defaultEditName()},
	} {
		for _, name := range sortedFamilyNames(kind.fams) {
			where := fmt.Sprintf("%s[%q]", kind.k.key, name)
			if !familyNameRe.MatchString(name) {
				return fmt.Errorf("%s: a family name is lower-case letters, digits, '.', '_' or '-' (at most 64)", where)
			}
			if name == kind.defaultN {
				return fmt.Errorf("%s: collides with this node's default binding (%q) — a request naming it would reach the default, never this overlay; rename it", where, kind.defaultN)
			}
			cp, _, _, err := applyOverlay(c, name, kind.fams[name], kind.k)
			if err != nil {
				return err
			}
			if err := validateMediaEnums(cp, where+"."); err != nil {
				return err
			}
		}
	}
	return nil
}

func licensePair(prefix, license string, commercial *bool) error {
	switch {
	case strings.TrimSpace(license) != "" && commercial == nil:
		return fmt.Errorf("%s_license is set but %s_commercial_use is not — declare both (a license with no commercial verdict cannot tag a result)", prefix, prefix)
	case strings.TrimSpace(license) == "" && commercial != nil:
		return fmt.Errorf("%s_commercial_use is set but %s_license is not — declare both", prefix, prefix)
	}
	return nil
}

func sortedFamilyNames(m map[string]FamilyOverlay) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// defaultEditName is the default edit binding's request-facing name: its family, or
// the 2511 graph when gen_edit_family is unset.
func (c Config) defaultEditName() string {
	if c.GenEditFamily != "" {
		return c.GenEditFamily
	}
	return EditFamily2511
}

// ImageFamilies lists this node's image bindings: the default first, then every
// named family in name order. A family whose overlay no longer resolves (only
// possible for an in-process Config that never went through Load) is skipped.
func (c Config) ImageFamilies() []FamilyInfo {
	out := []FamilyInfo{c.defaultImageInfo()}
	for _, name := range sortedFamilyNames(c.ImageGenFamilies) {
		if _, fi, err := c.ResolveImageFamily(name); err == nil {
			out = append(out, fi)
		}
	}
	return out
}

// EditFamilies is ImageFamilies for the generative edit route.
func (c Config) EditFamilies() []FamilyInfo {
	out := []FamilyInfo{c.defaultEditInfo()}
	for _, name := range sortedFamilyNames(c.GenEditFamilies) {
		if _, fi, err := c.ResolveEditFamily(name); err == nil {
			out = append(out, fi)
		}
	}
	return out
}

func (c Config) defaultImageInfo() FamilyInfo {
	engine := "comfyui"
	if c.ImageGenEngine == "sdcpp" {
		engine = "sdcpp"
	}
	return FamilyInfo{Name: c.ImageGenFamily, Family: c.ImageGenFamily, Engine: engine,
		License: c.ImageGenLicense, CommercialUse: c.ImageGenCommercialUse, Default: true}
}

func (c Config) defaultEditInfo() FamilyInfo {
	return FamilyInfo{Name: c.defaultEditName(), Family: c.defaultEditName(), Engine: "comfyui",
		License: c.GenEditLicense, CommercialUse: c.GenEditCommercialUse, Default: true}
}

// ResolveImageFamily returns the effective config for a generate_image request's
// `family` param. "" or the default binding's own family name = the default binding
// (the config itself, unchanged). A named family = its overlay applied. Anything
// else is an error that lists what this node serves.
func (c Config) ResolveImageFamily(name string) (Config, FamilyInfo, error) {
	name = strings.TrimSpace(name)
	if name == "" || name == c.ImageGenFamily {
		return c, c.defaultImageInfo(), nil
	}
	ov, ok := c.ImageGenFamilies[name]
	if !ok {
		return c, FamilyInfo{}, fmt.Errorf("unknown image family %q — this node serves %s", name, familyList(c.ImageFamilies()))
	}
	cp, lic, commercial, err := applyOverlay(c, name, ov, imageOverlay)
	if err != nil {
		return c, FamilyInfo{}, err
	}
	fi := cp.defaultImageInfo()
	fi.Name, fi.License, fi.CommercialUse, fi.Default = name, lic, &commercial, false
	return cp, fi, nil
}

// ResolveEditFamily is ResolveImageFamily for edit_image_generative.
func (c Config) ResolveEditFamily(name string) (Config, FamilyInfo, error) {
	name = strings.TrimSpace(name)
	if name == "" || name == c.defaultEditName() {
		return c, c.defaultEditInfo(), nil
	}
	ov, ok := c.GenEditFamilies[name]
	if !ok {
		return c, FamilyInfo{}, fmt.Errorf("unknown edit family %q — this node serves %s", name, familyList(c.EditFamilies()))
	}
	cp, lic, commercial, err := applyOverlay(c, name, ov, editOverlay)
	if err != nil {
		return c, FamilyInfo{}, err
	}
	fi := cp.defaultEditInfo()
	fi.Name, fi.License, fi.CommercialUse, fi.Default = name, lic, &commercial, false
	return cp, fi, nil
}

// familyList renders a node's families for an error or a defer reason.
func familyList(fs []FamilyInfo) string {
	parts := make([]string, 0, len(fs))
	for _, f := range fs {
		label := f.Name
		if label == "" {
			label = "(unnamed)"
		}
		if f.Default {
			label += " (default)"
		}
		parts = append(parts, label)
	}
	return strings.Join(parts, ", ")
}

// SupportsTransparentImage reports whether this (effective) image binding can keep
// an alpha channel: only the qwen-image-2.1 model has an RGBA VAE — true on EITHER
// engine (the ComfyUI graph's SplitImageWithAlpha and the sdcpp runner's own
// alpha-flatten step both key off this same predicate to decide whether to keep or
// drop the channel). Engine-independent on purpose: sd.cpp's build of the model
// carries the identical RGBA VAE, so refusing transparency for the sdcpp engine was
// never a model limit, only a gap in the runner (D5, <node-f> wave session
// 5d227d30 §3b/§3c).
func (c Config) SupportsTransparentImage() bool {
	return c.ImageGenFamily == FamilyQwenImage21
}

// SupportsTransparentEdit is SupportsTransparentImage for the edit route.
func (c Config) SupportsTransparentEdit() bool { return c.GenEditFamily == FamilyQwenImage21 }

// ImagePooled reports an image binding that loads through the DisTorch2 pool — the
// pool keys, not comfy_cuda_device, place it.
func (c Config) ImagePooled() bool { return c.ImageGenPoolVvramGB > 0 }

// VideoPooled reports a video binding that loads through the DisTorch2 pool — same
// rule as ImagePooled. An un-pooled video seat (videogen_pool_vvram_gb <= 0, the
// native/streaming shape) is a single-card route like image generation, so
// comfy_cuda_device DOES apply to it; a pooled one still must not be pinned (the
// blackwell-3x16 pool computes on ComfyUI's default device, MultiGPU #220).
func (c Config) VideoPooled() bool { return c.VideoGenPoolVvramGB > 0 }
