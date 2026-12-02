// Package imagegen generates an image from a text prompt by shelling out to the repo's
// render/comfy-generate.mjs (Node), which wraps the proven comfy-render.mjs with the
// GPU-lock + ComfyUI start/stop lifecycle. The render runs on the LOCAL ComfyUI (SDXL/
// RealVisXL) — free, no cloud. It is now a THIN caller of internal/gpugen, which owns
// the shared exec lifecycle (process-tree-kill on timeout, WaitDelay, defer
// freeComfyVRAM) so image/video/audio all get the SAME guards. Behavior is preserved
// byte-for-byte; only the lifecycle was lifted into gpugen.
package imagegen

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/dmmdea/offload-harness/internal/gpugen"
)

// Model is THIS machine's image-model binding, read from config. The harness is
// hardware- and model-agnostic: an 8GB laptop runs SDXL, a 16GB workstation may run
// a DiT (HiDream). No model name belongs in shared code, so every field here is
// optional — a zero Model passes no flags at all and comfy-render.mjs keeps its own
// defaults, leaving an existing SDXL machine byte-for-byte unchanged.
type Model struct {
	Ckpt string // CheckpointLoaderSimple filename ("" = script default)
	// VAE is a standalone VAE filename, or "builtin" to decode with the VAE the
	// checkpoint loader supplies (required for HiDream: it ships no VAE weights, so a
	// standalone 4-channel sdxl_vae cannot decode its output). "" = script default.
	VAE       string
	Steps     int     // 0 = script default
	CFG       float64 // 0 = script default
	Sampler   string  // "" = script default
	Scheduler string  // "" = script default
	// ReserveVRAM is ComfyUI's --reserve-vram (GiB held back for the display) for
	// this render. 0 = the script default (1.0). Lower = more weights resident during
	// diffusion (small speed-up), at OOM risk near the VAE-decode peak. Per-machine.
	ReserveVRAM float64
	// Family selects the MODEL-CORRECT graph in comfy-render.mjs ("" = the generic
	// SDXL-shaped graph). "hidream-o1" / "hidream-o1-dev" render the official
	// pixel-space DiT graph (ModelNoiseScale, patch-seam smoothing, SamplerCustom,
	// native 2048) — driving a DiT through the generic graph produces measurable
	// 32px patch blocking. "qwen-image" renders the official Qwen-Image 2512 graph
	// (SD3-class latent, AuraFlow shift, split text-encoder/VAE files; Ckpt carries
	// the UNET filename). Which family a checkpoint belongs to is per-machine
	// config, never shared code.
	Family string
	// Preset / CLIP / LoRA / LoRAStrength / Shift are the qwen-image family's
	// remaining knobs (--preset picks a steps+cfg+LoRA pairing; the rest
	// override its fields). Zero values emit no flag; other families ignore
	// the flags if a config binds them anyway.
	Preset       string
	CLIP         string
	LoRA         string
	LoRAStrength float64
	Shift        float64
	// PoolVvramGB / PoolCompute / PoolDonor are the 32GB-pool doctrine knobs
	// (krea2 family): GiB of DiT weights donated from the compute card to the
	// donor card through the DisTorch2 ratio-mode loader. 0 = single-GPU loader
	// (the small-fleet shape, no flags emitted). Which boxes pool is per-machine
	// config, never shared code — same rule as Family.
	PoolVvramGB float64
	PoolCompute string
	PoolDonor   string
	// Schedule is the qwen-image-2.1 sigma schedule ("official" | "comfy"; "" = the
	// builder default). Other families never read it.
	Schedule string
	// Upsampler is imagegen_upsampler on the ComfyUI engine: BFL's prompt-upsampler file, which the flux3-klein graph runs in-graph before
	// the render (--upsampler). "" emits nothing: the prompt renders verbatim. Other families never read it.
	Upsampler string
	// Placement is imagegen_placement: "multicard" asks the runner for the strict card-only recipe, "auto" asks for
	// dynamic VRAM-driven 1..N card placement (--placement auto); "" and "single" emit nothing.
	Placement string
	// DisplayStorageGiB, when > 0, passes --display-gb N so an idle display card may contribute bounded storage.
	DisplayStorageGiB float64
	// Launch is this binding's ComfyUI launch profile (env for the runner). The
	// pipeline decides it — it knows whether the binding pools, and a pooled seat's
	// placement belongs to its pool keys, never to a device pin.
	Launch ComfyLaunch
}

// ComfyLaunch is a binding's ComfyUI launch profile, handed to the render runner as
// env (render/comfy-lifecycle.mjs reads it when it launches ComfyUI).
type ComfyLaunch struct {
	// CudaDevice becomes `--cuda-device <n>` (ComfyUI device order). "" = no pin.
	CudaDevice string
	// DynamicVRAM is "on" | "off" | "" (leave the extra args alone).
	DynamicVRAM string
	// ExtraArgs are verbatim ComfyUI flags; "" = inherit the process's COMFY_EXTRA_ARGS.
	ExtraArgs string
	// API is the endpoint of the per-card ComfyUI instance this launch drives
	// (COMFY_API); "" = the default instance, exactly as before. It also names where the
	// post-run /free goes (Spec.ComfyAPI), so the instance that ran is the one freed.
	API string
	// CardUUID is the GPU uuid the instance is pinned to (COMFY_CARD_UUID; the runner
	// sets CUDA_VISIBLE_DEVICES to it). "" = not card-bound. A uuid pin replaces CudaDevice:
	// an index counts in a different order, and the runner refuses a launch carrying both.
	CardUUID string
	// Instance is the name of the harness's own ComfyUI instance (COMFY_INSTANCE; config
	// comfy_instance), with API its endpoint. "" = no named instance, exactly as before. A call
	// on a card's instance clears it: that instance is keyed by the card.
	Instance string
}

// Env renders the profile. COMFY_CUDA_DEVICE and COMFY_DYNAMIC_VRAM are ALWAYS set,
// empty when unbound, so a value inherited from the operator's shell can never pin
// or reshape a route whose binding did not ask for it (the child env takes the last
// entry per key). COMFY_EXTRA_ARGS is set only when bound, because inheriting it IS
// the documented behaviour of an unbound box. COMFY_API and COMFY_CARD_UUID are set only
// for a per-card instance (the default instance keeps the two-entry env it always had);
// a card pin by uuid blanks the legacy index. COMFY_INSTANCE is set only when Instance is, and
// comes last with COMFY_API, so it wins over a value inherited from the operator's shell.
func (l ComfyLaunch) Env() []string {
	cuda := l.CudaDevice
	if l.CardUUID != "" {
		cuda = ""
	}
	env := []string{"COMFY_CUDA_DEVICE=" + cuda, "COMFY_DYNAMIC_VRAM=" + l.DynamicVRAM}
	if l.ExtraArgs != "" {
		env = append(env, "COMFY_EXTRA_ARGS="+l.ExtraArgs)
	}
	if l.API != "" {
		env = append(env, "COMFY_API="+l.API)
	}
	if l.CardUUID != "" {
		env = append(env, "COMFY_CARD_UUID="+l.CardUUID)
	}
	if l.Instance != "" {
		env = append(env, "COMFY_INSTANCE="+l.Instance)
	}
	return env
}

// GenerateRequest is everything Generate takes besides the context. Node is the node
// executable ("" => "node"); Script is the absolute path to comfy-generate.mjs; ComfyDir
// is exported as COMFY_DIR for the script. Params may carry negative (string) and
// width/height/steps/seed (int-ish); Model carries the machine's image-model binding. A
// per-request steps param overrides Model.Steps. ExtraEnv appends additional "K=V" entries
// (LO-1: the pipeline threads a configured GPU_LOCK override so the runner contends on the
// same lock the Go vision gate watches). Sampling, when non-nil, turns on gpugen's passive
// per-render VRAM peak sampling (fleet footprints; nil = legacy path).
type GenerateRequest struct {
	Node     string
	Script   string
	ComfyDir string
	Out      string
	Prompt   string
	Params   map[string]any
	Model    Model
	Timeout  time.Duration
	Sampling *gpugen.Sampling
	ExtraEnv []string
}

// Generate runs `node <script> <out> <prompt> [--negative ..] [--width ..] ...` and
// returns req.Out on success. A non-zero exit, a timeout, or a missing/empty output file
// returns an error (the caller defers).
func Generate(ctx context.Context, req GenerateRequest) (string, error) {
	node, script, comfyDir, out := req.Node, req.Script, req.ComfyDir, req.Out
	m, timeout := req.Model, req.Timeout
	args := buildArgs(out, req.Prompt, req.Params, m)
	// COMFY_WAIT_SEC aligns the render script's poll budget with the harness timeout
	// (quality-first: a 2048 bf16 O1 render legitimately runs tens of minutes; the
	// script must not give up before the Go timeout — which stays the hard stop).
	env := []string{"COMFY_DIR=" + comfyDir}
	if timeout > 0 {
		env = append(env, "COMFY_WAIT_SEC="+strconv.Itoa(int(timeout/time.Second)))
	}
	env = append(env, m.Launch.Env()...)
	spec := gpugen.Spec{
		Exe:      node,
		Script:   script,
		Args:     args,
		Env:      append(env, req.ExtraEnv...),
		Out:      out,
		Timeout:  timeout,
		ComfyAPI: m.Launch.API,
		CardUUID: m.Launch.CardUUID,
	}
	req.Sampling.ApplyTo(&spec)
	return gpugen.Generate(ctx, spec)
}

// buildArgs assembles the comfy-generate.mjs argv. Split out from Generate so the
// model binding is unit-testable without spawning ComfyUI.
func buildArgs(out, prompt string, params map[string]any, m Model) []string {
	args := []string{out, prompt}
	if n, ok := params["negative"].(string); ok && n != "" {
		args = append(args, "--negative", n)
	}
	for _, k := range []string{"width", "height", "steps", "seed"} {
		if v := gpugen.AsInt(params[k]); v > 0 {
			args = append(args, "--"+k, strconv.Itoa(v))
		}
	}
	// Per-request alpha (qwen-image-2.1): every runner flag carries a value, so the
	// boolean rides as "1". Absent/false emits nothing — the builder default is opaque.
	if paramTrue(params["transparent"]) {
		args = append(args, "--transparent", "1")
	}
	// This machine's model binding. Steps is applied only when the request did not
	// set it (the request wins), so a caller can still tune a single render.
	b := bindingArgs(m)
	if m.Steps > 0 && gpugen.AsInt(params["steps"]) > 0 {
		// request set steps: strip the binding's "--steps N" pair from the shared args
		for i := 0; i < len(b)-1; i++ {
			if b[i] == "--steps" {
				b = append(b[:i], b[i+2:]...)
				break
			}
		}
	}
	args = append(args, b...)
	return args
}

// bindingArgs emits this machine's model-binding flags (shared by single and batch
// argv builders). NOTE the difference from buildArgs: batch has no per-request steps
// param at this layer (per-job steps live in the jobs JSONL and win inside
// batch-jobs.mjs), so the binding's Steps is always emitted when set.
func bindingArgs(m Model) []string {
	var args []string
	if m.Ckpt != "" {
		args = append(args, "--ckpt", m.Ckpt)
	}
	if m.VAE != "" {
		args = append(args, "--vae", m.VAE)
	}
	if m.Steps > 0 {
		args = append(args, "--steps", strconv.Itoa(m.Steps))
	}
	if m.CFG > 0 {
		args = append(args, "--cfg", strconv.FormatFloat(m.CFG, 'g', -1, 64))
	}
	if m.Sampler != "" {
		args = append(args, "--sampler", m.Sampler)
	}
	if m.Scheduler != "" {
		args = append(args, "--scheduler", m.Scheduler)
	}
	if m.Family != "" {
		args = append(args, "--family", m.Family)
	}
	if m.ReserveVRAM > 0 {
		args = append(args, "--reserve-vram", strconv.FormatFloat(m.ReserveVRAM, 'g', -1, 64))
	}
	if m.Preset != "" {
		args = append(args, "--preset", m.Preset)
	}
	if m.CLIP != "" {
		args = append(args, "--clip", m.CLIP)
	}
	if m.LoRA != "" {
		args = append(args, "--lora", m.LoRA)
	}
	// != 0, not > 0: a NEGATIVE strength is a legitimate inverse-LoRA weight in
	// ComfyUI and the script layer honors it — silently dropping it would apply
	// the builder's default 1.0, the OPPOSITE of what the operator bound.
	if m.LoRAStrength != 0 {
		args = append(args, "--lora-strength", strconv.FormatFloat(m.LoRAStrength, 'g', -1, 64))
	}
	if m.Shift > 0 {
		args = append(args, "--shift", strconv.FormatFloat(m.Shift, 'g', -1, 64))
	}
	if m.PoolVvramGB > 0 {
		args = append(args, "--pool-vvram", strconv.FormatFloat(m.PoolVvramGB, 'g', -1, 64))
	}
	if m.PoolCompute != "" {
		args = append(args, "--pool-compute", m.PoolCompute)
	}
	if m.PoolDonor != "" {
		args = append(args, "--pool-donor", m.PoolDonor)
	}
	if m.Schedule != "" {
		args = append(args, "--schedule", m.Schedule)
	}
	if m.Upsampler != "" {
		args = append(args, "--upsampler", m.Upsampler)
	}
	if p := placedMode(m.Placement); p != "" {
		args = append(args, "--placement", p)
	}
	if m.DisplayStorageGiB > 0 {
		args = append(args, "--display-gb", strconv.FormatFloat(m.DisplayStorageGiB, 'f', 1, 64))
	}
	return args
}

// placedMode returns the placement flag value ("multicard" or "auto") to pass to the runner, or "" for single/unset.
func placedMode(placement string) string {
	switch strings.TrimSpace(placement) {
	case "multicard":
		return "multicard"
	case "auto":
		return "auto"
	default:
		return ""
	}
}

// paramTrue reads a boolean request param the way every door delivers it: a JSON
// bool, or the strings a CLI/fleet payload may carry.
func paramTrue(v any) bool {
	switch t := v.(type) {
	case bool:
		return t
	case string:
		switch t {
		case "1", "true", "TRUE", "True", "yes", "on":
			return true
		}
	}
	return false
}

// paramStrings reads a []string request param from either its Go shape or the
// []any a JSON decode produces. Empty entries are dropped.
func paramStrings(v any) []string {
	var out []string
	switch t := v.(type) {
	case []string:
		for _, s := range t {
			if s != "" {
				out = append(out, s)
			}
		}
	case []any:
		for _, e := range t {
			if s, ok := e.(string); ok && s != "" {
				out = append(out, s)
			}
		}
	}
	return out
}

// SdcppModel is this machine's stable-diffusion.cpp binding (J2: the AMD/Vulkan
// tier's engine). All paths are FULL paths — sd.cpp has no ComfyUI-style model-dir
// convention. Steps/CFG/Sampler reuse the machine's imagegen_* sampler defaults.
type SdcppModel struct {
	Bin       string // sd.exe path (exported to the runner as SDCPP_BIN). Required.
	Model     string // main model file (GGUF or safetensors). Required.
	ModelKind string // ""/"checkpoint" => -m; "diffusion" => --diffusion-model
	VAE       string // companion weights ("" = not passed)
	ClipL     string
	ClipG     string
	T5        string
	LLM       string // LLM-class text encoder (Z-Image: Qwen3 GGUF; sd.cpp --llm)
	Steps     int
	CFG       float64
	Sampler   string
	ExtraArgs []string // verbatim sd.cpp args (--vae-on-cpu etc.; canary-decided)
}

// sdcppArgs assembles the render/sdcpp-generate.mjs argv. Pure; unit-tested. The
// runner owns the mapping from these flags to sd.cpp's own CLI surface, so the Go
// side never hardcodes sd.cpp flag names. Request steps wins over m.Steps (same
// rule as buildArgs).
func sdcppArgs(out, prompt string, params map[string]any, m SdcppModel) []string {
	args := []string{out, prompt}
	// Per-request alpha (D5, ADR 0058): same contract as buildArgs' ComfyUI arm —
	// the runner reads the flag to (a) wrap the prompt in the official RGBA template
	// and (b) keep the alpha channel it would otherwise flatten to opaque RGB. The
	// pipeline gate (SupportsTransparentImage) already refuses this for any family
	// but qwen-image-2.1, so sdcppArgs never has to re-check the family itself.
	if paramTrue(params["transparent"]) {
		args = append(args, "--transparent", "1")
	}
	if n, ok := params["negative"].(string); ok && n != "" {
		args = append(args, "--negative", n)
	}
	for _, k := range []string{"width", "height", "seed"} {
		if v := gpugen.AsInt(params[k]); v > 0 {
			args = append(args, "--"+k, strconv.Itoa(v))
		}
	}
	if v := gpugen.AsInt(params["steps"]); v > 0 {
		args = append(args, "--steps", strconv.Itoa(v))
	} else if m.Steps > 0 {
		args = append(args, "--steps", strconv.Itoa(m.Steps))
	}
	if m.Model != "" {
		args = append(args, "--model", m.Model)
	}
	if m.ModelKind != "" {
		args = append(args, "--model-kind", m.ModelKind)
	}
	if m.VAE != "" {
		args = append(args, "--vae", m.VAE)
	}
	if m.ClipL != "" {
		args = append(args, "--clip-l", m.ClipL)
	}
	if m.ClipG != "" {
		args = append(args, "--clip-g", m.ClipG)
	}
	if m.T5 != "" {
		args = append(args, "--t5xxl", m.T5)
	}
	if m.LLM != "" {
		args = append(args, "--llm", m.LLM)
	}
	if m.CFG > 0 {
		args = append(args, "--cfg", strconv.FormatFloat(m.CFG, 'g', -1, 64))
	}
	if m.Sampler != "" {
		args = append(args, "--sampler", m.Sampler)
	}
	for _, e := range m.ExtraArgs {
		if e != "" {
			args = append(args, "--extra", e)
		}
	}
	return args
}

// SdcppRequest is everything GenerateSdcpp takes besides the context (no ComfyDir: the
// sd.cpp path has no ComfyUI coupling). Fields mean what they do on GenerateRequest.
type SdcppRequest struct {
	Node     string
	Script   string
	Out      string
	Prompt   string
	Params   map[string]any
	Model    SdcppModel
	Timeout  time.Duration
	Sampling *gpugen.Sampling
	ExtraEnv []string
}

// GenerateSdcpp renders via stable-diffusion.cpp (render/sdcpp-generate.mjs): a
// spawn-per-job single binary under the same GPU lock — zero-warm by construction.
// Same gpugen lifecycle guards as Generate (tree-kill on timeout, output-stat gate),
// but NO ComfyUI coupling: the env carries no COMFY_DIR and SkipFreeComfy suppresses
// the post-run /free (the seam the TTS path proved; audit seam 3).
func GenerateSdcpp(ctx context.Context, req SdcppRequest) (string, error) {
	spec := gpugen.Spec{
		Exe:           req.Node,
		Script:        req.Script,
		Args:          sdcppArgs(req.Out, req.Prompt, req.Params, req.Model),
		Env:           append([]string{"SDCPP_BIN=" + req.Model.Bin}, req.ExtraEnv...),
		Out:           req.Out,
		Timeout:       req.Timeout,
		SkipFreeComfy: true,
	}
	req.Sampling.ApplyTo(&spec)
	return gpugen.Generate(ctx, spec)
}

// InpaintModel is the machine's inpaint binding (SDXL-class; see config). Inpainting
// is masked latent re-denoise (VAEEncodeForInpaint) — a pixel-space DiT (HiDream)
// cannot drive it, so this binding is separate from Model even on a HiDream box.
type InpaintModel struct {
	Ckpt, VAE, Sampler, Scheduler string
	Steps                         int
	CFG                           float64
}

// inpaintArgs assembles the comfy-inpaint.mjs argv. Pure; unit-tested. Request
// steps wins over m.Steps (same rule as buildArgs).
func inpaintArgs(out, image, mask, prompt string, params map[string]any, m InpaintModel) []string {
	args := []string{out, image, mask, prompt}
	if n, ok := params["negative"].(string); ok && n != "" {
		args = append(args, "--negative", n)
	}
	if v := gpugen.AsInt(params["seed"]); v > 0 {
		args = append(args, "--seed", strconv.Itoa(v))
	}
	// Presence-gated, not >0: an explicit grow_mask of 0 (tight mask, no latent
	// dilation) is a valid request and must reach the runner as --grow-mask 0
	// rather than silently falling back to the node default of 16.
	if _, present := params["grow_mask"]; present {
		if v := gpugen.AsInt(params["grow_mask"]); v >= 0 {
			args = append(args, "--grow-mask", strconv.Itoa(v))
		}
	}
	if f, ok := params["denoise"].(float64); ok && f > 0 && f <= 1 {
		args = append(args, "--denoise", strconv.FormatFloat(f, 'g', -1, 64))
	}
	if m.Ckpt != "" {
		args = append(args, "--ckpt", m.Ckpt)
	}
	if m.VAE != "" {
		args = append(args, "--vae", m.VAE)
	}
	reqSteps := gpugen.AsInt(params["steps"])
	if reqSteps > 0 {
		args = append(args, "--steps", strconv.Itoa(reqSteps))
	} else if m.Steps > 0 {
		args = append(args, "--steps", strconv.Itoa(m.Steps))
	}
	if m.CFG > 0 {
		args = append(args, "--cfg", strconv.FormatFloat(m.CFG, 'g', -1, 64))
	}
	if m.Sampler != "" {
		args = append(args, "--sampler", m.Sampler)
	}
	if m.Scheduler != "" {
		args = append(args, "--scheduler", m.Scheduler)
	}
	return args
}

// EditModel binds the GENERATIVE, mask-free edit route (Qwen-Image-Edit class).
// Distinct from InpaintModel: no mask, no SDXL checkpoint — a diffusion-transformer
// unet plus its own text encoder and VAE, driven by a text instruction.
type EditModel struct {
	Unet, Preset, LoRA, CLIP, VAE, Sampler, Scheduler string
	LoRAStrength                                      float64
	Steps                                             int
	CFG                                               float64
	// Megapixels pins the working canvas (= the output resolution). 0 means "let the
	// runner keep the source's own resolution, capped" — see config.GenEditMegapixels.
	Megapixels float64
	// Family selects the edit graph in comfy-edit.mjs ("" = the 2511 default;
	// "qwen-image-2.1" = the multi-reference graph). Resolution and CacheDevice are
	// that graph's knobs; the 2511-only binding knobs (preset, LoRA, megapixels) are
	// NOT emitted for it, because the runner refuses a flag its graph never reads.
	Family      string
	Resolution  int
	CacheDevice string
	// Schedule is the 2.1 edit graph's sigma schedule ("comfy" | "turbo"; "" = the
	// builder default, comfy). The 2511 graph never reads it.
	Schedule string
	// Placement is gen_edit_placement: "multicard" or "auto"; "" and "single" emit nothing.
	Placement string
	// DisplayStorageGiB, when > 0, passes --display-gb N for idle display card storage.
	DisplayStorageGiB float64
	Launch    ComfyLaunch
}

// EditFamilyQwenImage21 is the multi-reference 2.1 edit graph's family name.
const EditFamilyQwenImage21 = "qwen-image-2.1"

// editArgs assembles the comfy-edit.mjs argv. Pure; unit-tested. Request steps
// wins over m.Steps (same rule as buildArgs/inpaintArgs).
//
// Steps and CFG are emitted ONLY when explicitly set. The runner resolves a
// preset (full | lightning8 | lightning4) into a MATCHED steps+cfg+lora triple,
// and half-overriding that pairing is the classic way to get a technically
// successful render that looks wrong: a Lightning LoRA at 40 steps/cfg 3 produces
// mush, the base model at 4 steps/cfg 1 produces noise. Sending nothing lets the
// preset stay internally consistent.
func editArgs(out, image, prompt string, params map[string]any, m EditModel) []string {
	args := []string{out, image, prompt}
	if n, ok := params["negative"].(string); ok && n != "" {
		args = append(args, "--negative", n)
	}
	if v := gpugen.AsInt(params["seed"]); v > 0 {
		args = append(args, "--seed", strconv.Itoa(v))
	}
	if m.Unet != "" {
		args = append(args, "--unet", m.Unet)
	}
	if m.Family != "" {
		args = append(args, "--family", m.Family)
	}
	is21 := m.Family == EditFamilyQwenImage21
	// A per-request preset is the supported way to trade speed for fidelity. The
	// BINDING's preset is a 2511 pairing and never rides a 2.1 edit (Default() binds
	// lightning8 on every box); a request that names one still reaches the runner,
	// which refuses it by name — never silently ignored.
	preset := m.Preset
	if is21 {
		preset = ""
	}
	if s, ok := params["preset"].(string); ok && s != "" {
		preset = s
	}
	if preset != "" {
		args = append(args, "--preset", preset)
	}
	if m.CLIP != "" {
		args = append(args, "--clip", m.CLIP)
	}
	if m.VAE != "" {
		args = append(args, "--vae", m.VAE)
	}
	// Presence-gated: an explicit empty lora means "base model, no distillation"
	// and must override a configured LoRA rather than fall through to it.
	if lora, present := params["lora"]; present {
		if s, ok := lora.(string); ok {
			args = append(args, "--lora", s)
		}
	} else if m.LoRA != "" && !is21 {
		args = append(args, "--lora", m.LoRA)
	}
	// != 0 for the same inverse-LoRA reason as bindingArgs above.
	if m.LoRAStrength != 0 && !is21 {
		args = append(args, "--lora-strength", strconv.FormatFloat(m.LoRAStrength, 'g', -1, 64))
	}
	if reqSteps := gpugen.AsInt(params["steps"]); reqSteps > 0 {
		args = append(args, "--steps", strconv.Itoa(reqSteps))
	} else if m.Steps > 0 {
		args = append(args, "--steps", strconv.Itoa(m.Steps))
	}
	if f, ok := params["cfg"].(float64); ok && f > 0 {
		args = append(args, "--cfg", strconv.FormatFloat(f, 'g', -1, 64))
	} else if m.CFG > 0 {
		args = append(args, "--cfg", strconv.FormatFloat(m.CFG, 'g', -1, 64))
	}
	if m.Sampler != "" {
		args = append(args, "--sampler", m.Sampler)
	}
	if m.Scheduler != "" {
		args = append(args, "--scheduler", m.Scheduler)
	}
	// Omitted when unset so the runner keeps its source-measuring default. Sending a
	// zero would be a schema violation downstream (the node's floor is 0.01), and
	// sending the cap instead would upscale every small source.
	if m.Megapixels > 0 && !is21 {
		args = append(args, "--megapixels", strconv.FormatFloat(m.Megapixels, 'g', -1, 64))
	}
	// The multi-reference graph's inputs. References follow the target in order
	// (images.image_2..N); the runner stages and removes each one.
	for _, ref := range paramStrings(params["images"]) {
		args = append(args, "--ref", ref)
	}
	if m.Resolution > 0 {
		args = append(args, "--resolution", strconv.Itoa(m.Resolution))
	}
	if m.CacheDevice != "" {
		args = append(args, "--cache-device", m.CacheDevice)
	}
	if m.Schedule != "" {
		args = append(args, "--schedule", m.Schedule)
	}
	if paramTrue(params["transparent"]) {
		args = append(args, "--transparent", "1")
	}
	if p := placedMode(m.Placement); p != "" {
		args = append(args, "--placement", p)
	}
	if m.DisplayStorageGiB > 0 {
		args = append(args, "--display-gb", strconv.FormatFloat(m.DisplayStorageGiB, 'f', 1, 64))
	}
	return args
}

// EditRequest is everything Edit takes besides the context. Image is the source picture;
// the other fields mean what they do on GenerateRequest.
type EditRequest struct {
	Node     string
	Script   string
	ComfyDir string
	Out      string
	Image    string
	Prompt   string
	Params   map[string]any
	Model    EditModel
	Timeout  time.Duration
	Sampling *gpugen.Sampling
	ExtraEnv []string
}

// Edit rewrites a whole image from a text instruction on the LOCAL ComfyUI (free),
// with no mask. Same lifecycle guards as Generate.
func Edit(ctx context.Context, req EditRequest) (string, error) {
	env := []string{"COMFY_DIR=" + req.ComfyDir}
	if req.Timeout > 0 {
		env = append(env, "COMFY_WAIT_SEC="+strconv.Itoa(int(req.Timeout/time.Second)))
	}
	env = append(env, req.Model.Launch.Env()...)
	spec := gpugen.Spec{
		Exe:      req.Node,
		Script:   req.Script,
		Args:     editArgs(req.Out, req.Image, req.Prompt, req.Params, req.Model),
		Env:      append(env, req.ExtraEnv...),
		Out:      req.Out,
		Timeout:  req.Timeout,
		ComfyAPI: req.Model.Launch.API,
		CardUUID: req.Model.Launch.CardUUID,
	}
	req.Sampling.ApplyTo(&spec)
	return gpugen.Generate(ctx, spec)
}

// InpaintRequest is everything Inpaint takes besides the context. Image is the source
// picture and Mask marks the region to re-render; the other fields mean what they do on
// GenerateRequest.
type InpaintRequest struct {
	Node     string
	Script   string
	ComfyDir string
	Out      string
	Image    string
	Mask     string
	Prompt   string
	Params   map[string]any
	Model    InpaintModel
	Timeout  time.Duration
	ExtraEnv []string
}

// Inpaint re-renders ONLY the masked region of image on the LOCAL ComfyUI (free).
// Same lifecycle guards as Generate: gpugen tree-kill on timeout + deferred /free.
func Inpaint(ctx context.Context, req InpaintRequest) (string, error) {
	env := []string{"COMFY_DIR=" + req.ComfyDir}
	if req.Timeout > 0 {
		env = append(env, "COMFY_WAIT_SEC="+strconv.Itoa(int(req.Timeout/time.Second)))
	}
	return gpugen.Generate(ctx, gpugen.Spec{
		Exe:     req.Node,
		Script:  req.Script,
		Args:    inpaintArgs(req.Out, req.Image, req.Mask, req.Prompt, req.Params, req.Model),
		Env:     append(env, req.ExtraEnv...),
		Out:     req.Out,
		Timeout: req.Timeout,
	})
}

// batchArgs assembles the comfy-generate.mjs --batch argv. Pure; unit-tested.
func batchArgs(jobsPath, resultsPath string, m Model) []string {
	return append([]string{"--batch", jobsPath, "--results", resultsPath}, bindingArgs(m)...)
}

// BatchExitJobsFailed is the exit code render/comfy-generate.mjs --batch ends with when it
// ran every job and at least one of them failed (BATCH_EXIT_JOBS_FAILED in
// render/batch-jobs.mjs; TestBatchExitJobsFailedMatchesTheRunner pins the two together).
// Before 0.178.0 that batch exited 0, so a shell caller had to grep the log for the failures.
// The results file holds a row for every job then, exactly as after an exit 0.
const BatchExitJobsFailed = 4

// BatchRequest is everything GenerateBatch takes besides the context. JobsPath is the JSONL
// job list and ResultsPath the per-job result file; the other fields mean what they do on
// GenerateRequest.
type BatchRequest struct {
	Node        string
	Script      string
	ComfyDir    string
	JobsPath    string
	ResultsPath string
	Model       Model
	Timeout     time.Duration
	ExtraEnv    []string
}

// GenerateBatch renders every job in req.JobsPath (JSONL: {"prompt","out",...} per line)
// through ONE warm ComfyUI session and writes one result line per job to resultsPath.
// The results file is the gpugen success gate: the script exits 0, or BatchExitJobsFailed
// when individual renders failed, with a complete results file (the caller reads per-job
// status; neither is an error here), while a crash/timeout/GPU-busy exits non-zero and
// errors here. So does a ComfyUI that became unusable mid-batch (register C-83) and a
// full disk (0.178.0): the results file still holds a row per job, the later ones
// "not run: ...", and the caller reads them on error too.
// Timeout bounds the WHOLE batch.
func GenerateBatch(ctx context.Context, req BatchRequest) error {
	env := []string{"COMFY_DIR=" + req.ComfyDir}
	if req.Timeout > 0 {
		env = append(env, "COMFY_WAIT_SEC="+strconv.Itoa(int(req.Timeout/time.Second)))
	}
	env = append(env, req.Model.Launch.Env()...)
	_, err := gpugen.Generate(ctx, gpugen.Spec{
		Exe:      req.Node,
		Script:   req.Script,
		Args:     batchArgs(req.JobsPath, req.ResultsPath, req.Model),
		Env:      append(env, req.ExtraEnv...),
		Out:      req.ResultsPath,
		Timeout:  req.Timeout,
		ComfyAPI: req.Model.Launch.API,
		CardUUID: req.Model.Launch.CardUUID,
	})
	if err != nil && batchRanToTheEnd(err, req.ResultsPath) {
		return nil
	}
	return err
}

// batchRanToTheEnd reports whether err is only the runner saying "I ran every job and some
// failed": exit BatchExitJobsFailed with a non-empty results file (the gate Generate applies
// only after a clean exit, so it is applied here). gpugen wraps the child's exit error with
// %w. A timeout or a cancel is a typed RunError whatever exit code the kill produced, so it
// never counts; neither does any other exit code, or a missing or empty results file.
func batchRanToTheEnd(err error, resultsPath string) bool {
	var typed *gpugen.RunError
	if errors.As(err, &typed) {
		return false
	}
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != BatchExitJobsFailed {
		return false
	}
	fi, serr := os.Stat(resultsPath)
	return serr == nil && fi.Size() > 0
}
