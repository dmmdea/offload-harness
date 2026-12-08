package main

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/dmmdea/offload-harness/internal/buildinfo"
	"github.com/dmmdea/offload-harness/internal/config"
	"github.com/dmmdea/offload-harness/internal/floors"
	"github.com/dmmdea/offload-harness/internal/gpuprobe"
	"github.com/dmmdea/offload-harness/internal/hwdetect"
	"github.com/dmmdea/offload-harness/internal/mediaseat"
	"github.com/dmmdea/offload-harness/internal/servingcfg"
	"github.com/dmmdea/offload-harness/internal/servingtmpl"
	"github.com/dmmdea/offload-harness/internal/strataseat"
	"github.com/dmmdea/offload-harness/internal/tierseed"
	"github.com/dmmdea/offload-harness/internal/update"
	"github.com/dmmdea/offload-harness/internal/vllmseat"
)

// The serving templates are EMBEDDED so a fetched binary can render a config on a
// machine that has no checkout. That is the whole shape of a real install: fetch one
// binary, ask it what this machine is, let it write the serving config.
//
//go:embed setup/templates/llama-swap.*.yaml
var servingTemplates embed.FS

// The tier table is embedded for the same reason as the templates: an install
// begins by fetching ONE binary onto a machine with no checkout. Reading it from
// a --root path is the development case, not the install case — and when the
// lookup silently failed, install.sh produced a config with no media bindings at
// all and said nothing, which is the failure this whole workstream exists to end.
//
//go:embed setup/templates/profiles.json
var embeddedProfiles []byte

// profilesJSON returns the tier table: the checkout's copy when --root names one
// that has it, else the embedded copy. A --root that was given explicitly and does
// NOT have it is an error, never a silent fallback.
func profilesJSON(root string) ([]byte, error) {
	if root == "" {
		return embeddedProfiles, nil
	}
	b, err := os.ReadFile(filepath.Join(root, "setup", "templates", "profiles.json"))
	if err != nil {
		if os.IsNotExist(err) && root == "." {
			return embeddedProfiles, nil // default root, no checkout: use the built-in table
		}
		return nil, fmt.Errorf("reading the tier table from --root %q: %w", root, err)
	}
	return b, nil
}

// servingProfile is the slice of a profiles.json entry that decides how a tier
// SERVES. (The media half lives in internal/tierseed.)
type servingProfile struct {
	CtxSize   int    `json:"ctx_size"`
	KVType    string `json:"kv_type"`
	FlashAttn string `json:"flash_attn"`
	Backend   string `json:"backend"`
	// CacheRAMMiBByRAMTier is a tier's own --cache-ram figures by RAM band; a band it
	// names wins over the document's top-level map (cacheRAMForProfile).
	CacheRAMMiBByRAMTier map[string]int `json:"cache_ram_mib_by_ram_tier,omitempty"`
	// AltBackends lists the extra serving backends a tier may render BESIDE its
	// primary one on the same box (today: ["cpu"] — the CPU seat family, rendered
	// when --llama-bin-cpu names a CPU build). Declared per tier so a box never
	// grows a second route the tier table does not know about.
	AltBackends []string `json:"alt_backends,omitempty"`
	Include26B  bool     `json:"include_26b"`
	// OmitE4B drops the offload-e4b workhorse entry (and, in install.ps1, its GGUF
	// download) for a card that cannot load it at all: the 3 GB band. INVERTED
	// polarity on purpose — absent = false = every existing tier renders as before.
	// The tier's resident_tier must then be gemma4-e2b (omitE4BDefect refuses otherwise).
	OmitE4B bool `json:"omit_e4b"`
	// OmitEmbeddingGemma drops the embeddinggemma (300M) entry from the render, hands its generic
	// aliases to embeddinggemma2 and leaves it out of the residents set. INVERTED polarity like
	// omit_e4b: absent = false = every existing tier renders as before. It needs
	// include_embeddinggemma2 (the embedder that takes over). The tier's config_seed.memory_stack
	// drops the name too, so the keep-set and the warm-back name only entries the box serves.
	OmitEmbeddingGemma bool `json:"omit_embeddinggemma"`
	// ResidentTier is read here only for that check; the seed half (internal/tierseed)
	// is what acts on it.
	ResidentTier string `json:"resident_tier"`
	// IncludeQwen38 gates the Qwen3.8-27B coder/agent entry (and, in install.ps1,
	// its GGUF+mmproj downloads) the same way Include26B gates the 26B. Absent =
	// false: only the tiers that measured (or project) the seat set it.
	IncludeQwen38 bool `json:"include_qwen38"`
	// IncludeQwen354B gates the Qwen3.5-4B agent entry (and, in install.ps1, its
	// GGUF download) the same way IncludeQwen38 gates the 27B. Absent = false.
	IncludeQwen354B bool `json:"include_qwen35_4b"`
	// IncludeQwen359B gates the Qwen3.5-9B agent entry (and, in install.ps1, its
	// GGUF download) the same way IncludeQwen354B gates the 4B. Absent = false.
	// Mutually exclusive with IncludeQwen354B (shared `agent-seat` alias) —
	// servingtmpl.Render refuses a tier that sets both.
	IncludeQwen359B bool `json:"include_qwen35_9b"`
	// IncludeMimo9B gates the mimo-9b-agent entry (XiaomiMiMo/MiMo-V2.6-Distill-Qwen-9B,
	// bartowski GGUF) — a second 8GB-class agent seat, measured 2026-09-24 a coin-flip
	// tie against IncludeQwen359B on quality (18/18 shape B x6 both reference boxes;
	// shape C 5/5 vs 4/5, splitting by box). It claims the SAME `agent-seat` alias, so
	// it is mutually exclusive with IncludeQwen354B exactly like IncludeQwen359B is —
	// but NOT with IncludeQwen359B itself: the two may render TOGETHER, with
	// qwen3.5-9b-agent kept as the rollback seat and stripped of the `agent-seat` alias
	// (servingtmpl.Render moves the alias to whichever of the two is present, and
	// refuses only the 4B+Mimo combination). REQUIRES the llama.cpp floor of the mimo-9b-agent seat (setup/floors.json): below it
	// the chat-template auto-detector misroutes MiMo's compact tool-call XML to the
	// Qwen3-Coder parser and every tool call runs to the token cap (upstream #29319).
	IncludeMimo9B bool `json:"include_mimo_9b"`
	// IncludeQwen3827B gates the Qwen3.8-27B agent entry (UD-IQ3_S + the MTP head
	// embedded in the same GGUF) — the 16GB-class agent seat measured in ADR 0047.
	// Unlike the 4B/9B pair it does NOT claim the `agent-seat` alias, so it is not
	// mutually exclusive with them: the smaller entry stays rendered as the fallback
	// and the lane binds here through config_seed.agent_model.
	IncludeQwen3827B bool `json:"include_qwen38_27b"`
	// IncludeQwen3635B says the tier MAY carry the Qwen3.6-35B-A3B RAM-spill agent entry
	// (UD-IQ3_XXS, routed experts in host RAM through a literal `--n-cpu-moe 40`). It is
	// not the render decision: the entry renders only on a box whose RAM tier can hold the
	// spilled experts (spillSeatIncluded), and the tier's config_seed_ram_low_up overlay
	// binds agent_model to it on exactly those boxes, so the seat and the binding agree by
	// construction. It claims the `agent-seat` alias, so the 4B / 9B entry stays rendered as
	// an opt-in un-aliased rollback (servingtmpl.Render hands the alias off) and mimo-9b-agent
	// cannot share a tier with it. REQUIRES the llama.cpp floor that has `--load-mode` (setup/floors.json), and the tier
	// must declare n_cpu_moe_max >= 40 or the write gate refuses the render.
	IncludeQwen3635B bool `json:"include_qwen36_35b"`
	// IncludeEmbeddingGemma2 adds the embeddinggemma2 entry (EmbeddingGemma-2 Q8_0) to the tier's
	// MEMORY STACK: it renders into the stack's residency set beside embeddinggemma and
	// bge-reranker-v2-m3 and its GGUF (and its projector, see EmbeddingGemma2Projector) joins the
	// Windows download set. Default false; true on ampere-6 (the memory authority's card, where it
	// was measured, WITH the projector) and on ampere-8 and blackwell-3x16 as text-only replicas.
	// No RAM gate. REQUIRES the llama.cpp floor of the gemma-embedding2 architecture (setup/floors.json). The
	// embeddinggemma (300M) entry renders regardless unless the tier sets omit_embeddinggemma.
	IncludeEmbeddingGemma2 bool `json:"include_embeddinggemma2"`
	// EmbeddingGemma2Projector says whether the embeddinggemma2 entry carries the multimodal
	// projector (--mmproj) and whether the installer downloads the projector GGUF. A pointer so
	// that ABSENT means true (the entry as the authority runs it, as measured): only an explicit
	// false renders the text-only entry, which is the same entry with that one argument removed.
	// A replica embeds text only (media adds go to the authority) and text vectors are identical
	// with and without the projector (cosine 1.0), so a tier whose card cannot hold the projector
	// beside its seats (eg2CardBudget in embeddinggemma2_stack_test.go) is text-only, and an
	// on-box measurement can turn the projector on. Meaningful only with include_embeddinggemma2.
	EmbeddingGemma2Projector *bool  `json:"embeddinggemma2_projector"`
	MoE26B                   string `json:"moe_26b"`
	// NCPUMoE is the N for the partial `n_cpu_moe` placement (top N expert layers in
	// RAM, the rest on the GPU).
	NCPUMoE int `json:"n_cpu_moe"`
	// NCPUMoEMax is the tier's MEASURED spill: the most expert layers a measurement showed
	// may be placed in host RAM (INV-1: the cards do the inference, RAM is overflow only, and
	// only up to a measured spill). It is deliberately a SEPARATE number from NCPUMoE: the
	// placement a tier ships is one decision and the ceiling its measurement supports is
	// another, and one field cannot check itself: raising NCPUMoE alone would move both.
	// `install render` refuses a config whose `--n-cpu-moe` exceeds it (servingtmpl.AuditSpill),
	// and 0 (absent) means the tier recorded no measured spill, so none is sanctioned.
	NCPUMoEMax int `json:"n_cpu_moe_max"`
	// MediaSeats are rendered into the models map and the group their residency
	// role maps to. The same declaration produces the harness config binding via
	// internal/tierseed, so the seat and the alias routing to it cannot disagree.
	MediaSeats []mediaseat.Seat `json:"media_seats"`
	// GPUEnv is added to every model in the rendered config.
	GPUEnv []string `json:"gpu_env"`
	// Composes / Layers are the composite declaration (ADR 0052): the tiers
	// this one is a complete instance of, and the device layers it places work
	// on. Absent on every ordinary tier, where the render is unchanged.
	Composes []string           `json:"composes"`
	Layers   []config.LayerSpec `json:"layers"`
	// DisableCUDAGraphs keeps GGML_CUDA_DISABLE_GRAPHS=1 on the 26B seats for tiers
	// that have never been measured with graphs on. Absent = false = graphs ON, which
	// is the measured win (+40-51% generation on sm_120, output identical).
	DisableCUDAGraphs bool `json:"disable_cuda_graphs"`
	// StrataSeat is the tier's primary Strata agent seat (Niko1221/Strata). Renders
	// when Strata and its weights are detected on the box; otherwise falls back to
	// VLLMSeat or the llama.cpp fallback.
	StrataSeat *strataseat.Spec `json:"strata_seat,omitempty"`
	// VLLMSeat is the tier's persistent vLLM agent seat (ADR 0035). It renders only
	// when the box actually has the hand-built venv and the weights — see
	// vllmRuntimeFor — and otherwise the tier falls back to the llama.cpp seat the
	// spec names, with the reason printed.
	VLLMSeat *vllmseat.Spec `json:"vllm_seat,omitempty"`
	// ExtraVLLMSeats are the tier's further vLLM seats (profiles.json `extra_vllm_seats`):
	// on-demand seats beside VLLMSeat on the same card, rendered as its alternatives and
	// never the agent lane. Each renders only when the box has the venv, ITS weights and the
	// wrapper scripts its entry runs (see extraVLLMSeatsFor), and the layer it backs is left
	// out of the seeded layers otherwise. What the installer does NOT render for one is its
	// systemd unit, wrapper scripts and polkit rule: the seat's launch line carries flags the
	// shared unit template cannot express, so they stay the operator's step
	// (docs/systems/composite-tier.md), which is why they are also its prerequisite.
	ExtraVLLMSeats []vllmseat.Spec `json:"extra_vllm_seats,omitempty"`
	// moeLiteral is set ONLY by fallbackProfile and bypasses moeFlag: the off-matrix
	// defaults are literal flag strings (vulkan's `-ngl 999`, with 999 — not the 99 a
	// declared "gpu" placement renders — and the cpu backend's inert `--cpu-moe`, which
	// its templates carry in no command). The CUDA family carries none since 0186 w4: a
	// box off the tier matrix has no measured fit, so it renders no 26B at all.
	moeLiteral string
}

// eg2TextOnly reports whether the tier's embeddinggemma2 entry renders without the multimodal
// projector: only an explicit embeddinggemma2_projector false says so, and only on a tier that
// carries the entry at all (a tier that does not carry it has no entry to be text-only).
func (p servingProfile) eg2TextOnly() bool {
	return p.IncludeEmbeddingGemma2 && p.EmbeddingGemma2Projector != nil && !*p.EmbeddingGemma2Projector
}

// fallbackProfile is what an UNKNOWN or absent tier renders. install.ps1 carried this
// table ("an unknown/absent profile renders the backend's ORIGINAL baked defaults, so
// the config is always valid even off-matrix") and it has to live here now that the
// installer delegates — otherwise delegating would turn a working off-matrix install
// into a hard failure.
func fallbackProfile(backend string) (servingProfile, error) {
	switch backend {
	case "cuda", "cuda-resident", "dual-cuda":
		// No 26B (0186 w4, INV-1): a box off the tier matrix has no tier, no measurement and no declared
		// fit, so it is not claimed to hold the 26B on its card, and the old `--cpu-moe -ngl 999` literal
		// (every expert in host RAM) is gone. Same outcome as every tier that cannot fit it (ampere-6,
		// ampere-8, blackwell-8: moe_26b "drop"). The window, KV and flash-attn are unchanged.
		return servingProfile{CtxSize: 16384, KVType: "q8_0", FlashAttn: "on", Backend: backend, MoE26B: "drop"}, nil
	case "vulkan":
		return servingProfile{CtxSize: 8192, KVType: "f16", FlashAttn: "on", Backend: backend,
			Include26B: true, moeLiteral: "-ngl 999"}, nil
	case "rk3588":
		// Its template serves one small GPU chat entry and no 26B (nothing bigger fits the
		// board's shared-RAM budget), so there is no MoE placement to name and no literal
		// to bypass moePlacement with. The window, KV and flash-attn are the tier's own
		// unmeasured floor, not a claim about the GPU.
		return servingProfile{CtxSize: 8192, KVType: "f16", FlashAttn: "off", Backend: backend}, nil
	case "cpu":
		// The cpu template carries no MoE token, so this is inert in the output; it is
		// non-empty only because a tier that serves the 26B must name a placement.
		return servingProfile{CtxSize: 8192, KVType: "f16", FlashAttn: "off", Backend: backend,
			Include26B: true, moeLiteral: "--cpu-moe"}, nil
	}
	return servingProfile{}, fmt.Errorf("no fallback defaults for backend %q (have: cuda, cuda-resident, dual-cuda, vulkan, rk3588, cpu)", backend)
}

// moePlacement resolves BOTH the 26B flag form and whether the tier serves it at all.
// The include and defect rules mirror install.ps1's Resolve-ProfileParams (include_26b
// after the RAM gate, and the refusals moeDefect names); install.ps1 reads include_26b
// for the 14 GB download. The placement STRING is Go's alone: the cpu backend's inert
// "--cpu-moe -ngl 999" below has no PowerShell twin (Resolve-ProfileParams returns an
// empty string for cpu_moe, since the cpu templates carry the token in no command),
// and nothing compares the two strings.
//
// INV-1 (0186 w4): the cards do the inference and host RAM is overflow only, so the ONLY
// expert placement in RAM this function returns is a partial `n_cpu_moe` with a named N
// (the measured spill, bounded by the tier's n_cpu_moe_max at the write gate). The
// every-expert form is returned for the cpu backend alone, which has no card to overflow
// from; a card backend that names it, or the partial form with no N, gets no flag and no
// 26B (deriveRender refuses both earlier, moeDefect, so this is the last line, not the
// message the operator reads).
//
// ramTier gates the RAM-hungry placements. "cpu_moe" puts EVERY expert in RAM, so it
// needs a real RAM path and is dropped on low/min; "n_cpu_moe" pushes only the top N
// expert layers out and survives `low`, but not `min`. An EMPTY ramTier means the
// caller does not know, and the gate is skipped — which is what the Linux installer
// does today, and is recorded as a gap rather than silently changed here.
func moePlacement(p servingProfile, ramTier string) (flag string, include bool) {
	include = p.Include26B
	mode := p.MoE26B
	gated := ramTier != ""
	switch {
	case mode == "drop":
		include = false
	case gated && mode == "cpu_moe" && ramTier != "mid" && ramTier != "high":
		include = false
	case gated && mode == "n_cpu_moe" && ramTier == "min":
		include = false
	}
	if !include {
		return "", false
	}
	switch mode {
	case "gpu":
		return "-ngl 99", true
	case "cpu_moe":
		if p.Backend == "cpu" {
			return "--cpu-moe -ngl 999", true
		}
		return "", false
	case "n_cpu_moe":
		// A tier naming the partial form without an N is a defect (moeDefect refuses it at derive).
		// The old fall-back to the every-expert form is gone: it put every expert in host RAM.
		if p.NCPUMoE > 0 {
			return fmt.Sprintf("--n-cpu-moe %d -ngl 999", p.NCPUMoE), true
		}
		return "", false
	}
	return "", false
}

// moeDefect refuses a tier whose 26B placement would put every expert in host RAM on a backend with a
// card, BEFORE any flag is computed (INV-1: the cards do the inference, RAM is overflow only), and says
// what to fix. Two shapes: the every-expert placement `cpu_moe` on a backend that is not cpu, and the
// partial placement `n_cpu_moe` that names no N (which used to fall back to the every-expert form). It
// does not depend on the RAM tier: a `min` box used to have the 26B dropped without a word instead of
// the defect being named. A tier that does not include the 26B places nothing, so it is not refused. The
// seed rule (seed_rules_test.go) already forbids the table entry; this stops the installer from
// producing it from a table that regressed, and from a profile that lost its N.
// omitE4BDefect refuses a tier that omits the workhorse without naming the E2B as its
// resident: the seed derives the agent seat and the chat fallback chain from
// resident_tier, and a resident the render does not serve routes every request
// nowhere. install.ps1's Resolve-ProfileParams mirrors this check.
func omitE4BDefect(id string, p servingProfile) error {
	if p.OmitE4B && p.ResidentTier != "gemma4-e2b" {
		return fmt.Errorf("tier %s: omit_e4b drops the workhorse, so resident_tier must be gemma4-e2b (got %q)", id, p.ResidentTier)
	}
	return nil
}

func moeDefect(id string, p servingProfile) error {
	if !p.Include26B {
		return nil
	}
	switch {
	case p.MoE26B == "n_cpu_moe" && p.NCPUMoE <= 0:
		return fmt.Errorf("tier %s: moe_26b is n_cpu_moe but n_cpu_moe names no N; INV-1 sanctions only a measured partial "+
			"spill (an N up to n_cpu_moe_max), never the every-expert placement a missing N would fall back to", id)
	case p.MoE26B == "cpu_moe" && p.Backend != "cpu":
		return fmt.Errorf("tier %s: moe_26b cpu_moe parks every expert in host RAM on the %s backend (INV-1: the cards do the "+
			"inference and RAM is overflow only); use gpu or drop, or a measured n_cpu_moe with n_cpu_moe_max", id, p.Backend)
	}
	return nil
}

// spillSeatIncluded decides whether the RAM-spill agent seat (Qwen3.6-35B-A3B) renders: the
// tier must carry it (include_qwen36_35b) AND the box's RAM tier must be able to hold the
// spilled experts. The floor is the n_cpu_moe rule above (survives `low`, not `min`): the
// seat was measured at ~11.6 GB of host RSS on a 32 GB box (MemAvailable never under
// 5.4 GB beside a game server), and `low` is the 28 GB-and-up class that 32 GB boxes
// report. Unlike the 26B placement, an EMPTY ramTier does NOT skip the gate: a caller that
// does not know its RAM is not a box known to hold 12 GB of spill, and the seed overlay
// (config_seed_ram_low_up, which binds agent_model to this seat) treats unknown the same
// way, so `install render` without --ram-tier serves the 4B and `install seed` without it
// binds the 4B. Any value that is not low, mid or high drops the seat. The predicate is
// tierseed.RAMLowUp, the one that overlay applies on, so the entry and the binding cannot
// disagree about which boxes get the seat.
//
// install.ps1's Step 5 applies the same rule to the download set (`-in low,mid,high`), and
// its Test-RamLowUp treats an empty tier as below the floor too.
func spillSeatIncluded(p servingProfile, ramTier string) bool {
	return p.IncludeQwen3635B && tierseed.RAMLowUp(ramTier)
}

// templateFor picks the serving template for an OS + backend pair, and says exactly
// what exists when there is no match — a wrong template is worse than none.
func templateFor(goos, backend string) (string, error) {
	name := fmt.Sprintf("setup/templates/llama-swap.%s-%s.yaml", osTag(goos), backend)
	b, err := servingTemplates.ReadFile(name)
	if err == nil {
		return string(b), nil
	}
	entries, _ := servingTemplates.ReadDir("setup/templates")
	var have []string
	for _, e := range entries {
		have = append(have, strings.TrimSuffix(strings.TrimPrefix(e.Name(), "llama-swap."), ".yaml"))
	}
	sort.Strings(have)
	return "", fmt.Errorf("no serving template for %s/%s (have: %s)", osTag(goos), backend, strings.Join(have, ", "))
}

// warnMissingSeatModels names every declared seat weight that is not on disk.
//
// This exists because llama-swap's /v1/models roster is built from the CONFIG, not
// from the filesystem: a seat whose .gguf was never downloaded still appears in the
// roster, so `doctor`'s alias diff and `acceptance`'s alias check both pass and the
// route fails only when someone actually calls it. Install time is the one moment
// where the fix — download the file — is still cheap, so that is where it is said.
//
// A warning rather than an error: rendering the serving config before fetching
// weights is a legitimate order of operations, and refusing would break it. It is
// skipped when rendering for another machine, where a local miss means nothing.
//
// An rkllm seat's vision encoder is a second weight file of the same kind as an mmproj
// (a VLM without it loads and answers image questions blind), so it is named here too.
func warnMissingSeatModels(seats []mediaseat.Seat, modelsDir, target string) {
	warnMissingSeatModelsTo(seats, modelsDir, target, os.Stderr)
}

// warnMissingSeatModelsTo carries the body with an injectable sink, like the gated-model
// warning below, so which files it looks for is testable.
func warnMissingSeatModelsTo(seats []mediaseat.Seat, modelsDir, target string, w io.Writer) {
	if len(seats) == 0 || modelsDir == "" || target != runtime.GOOS {
		return
	}
	var missing []string
	for _, s := range seats {
		for label, rel := range map[string]string{"model": s.Model, "mmproj": s.MMProj, "vad_model": s.VADModel, "chat_template": s.ChatTemplate, "vision_encoder": s.VisionEncoder} {
			if rel == "" {
				continue
			}
			full := filepath.Join(modelsDir, rel)
			if _, err := os.Stat(full); err != nil {
				missing = append(missing, fmt.Sprintf("  %s (%s %s): %s", s.Name, s.Kind, label, full))
			}
		}
	}
	if len(missing) == 0 {
		return
	}
	sort.Strings(missing)
	fmt.Fprintf(w, "WARNING: %d declared seat weight(s) are not on this machine. llama-swap lists a seat "+
		"from the CONFIG, so the alias checks in `doctor` and `acceptance` will PASS and the route will fail only "+
		"when called. Fetch these before relying on them:\n%s\n", len(missing), strings.Join(missing, "\n"))
}

// gatedModelSet names the flag-gated chat entries a render includes, one bool per
// entry. It replaces nine positional bools whose order the compiler could not check.
// IncludeQ3635B is the POST-RAM-GATE value and IncludeEG2Projector is false for a
// text-only embedder entry (see warnMissingGatedModelsTo).
type gatedModelSet struct {
	Include26B          bool
	IncludeQ38          bool
	IncludeQ354B        bool
	IncludeQ359B        bool
	IncludeQ3827B       bool
	IncludeMimo9B       bool
	IncludeQ3635B       bool
	IncludeEG2          bool
	IncludeEG2Projector bool
	// IncludePooled is the two-card template's unconditional pooled seats (backend cuda-pair):
	// three models whose weights and projectors the Linux install leaves out-of-band.
	IncludePooled bool
}

// warnMissingGatedModels is warnMissingSeatModels' sibling for the flag-gated
// chat entries: a tier setting include_26b / include_qwen38 renders the entry
// into the roster whether or not its weights are on disk, and llama-swap lists
// models from the CONFIG — so the alias checks pass and the route fails only
// when called, exactly like a seat. The filenames are the templates' own cmd
// contract (the same names install.ps1's $SOURCES table downloads to).
// Same shape as the seat warning: a warning, never an error, and skipped when
// rendering for another machine, where a local miss means nothing.
func warnMissingGatedModels(set gatedModelSet, modelsDir, target string) {
	warnMissingGatedModelsTo(set, modelsDir, target, os.Stderr)
}

// warnMissingGatedModelsTo carries the body with an injectable sink so the warning
// is testable (it had no coverage at all — 0.72.0 review finding I-2). The wrapper
// above keeps every production call site unchanged.
func warnMissingGatedModelsTo(set gatedModelSet, modelsDir, target string, w io.Writer) {
	if modelsDir == "" || target != runtime.GOOS {
		return
	}
	var missing []string
	check := func(entry, label, rel string) {
		full := filepath.Join(modelsDir, rel)
		if _, err := os.Stat(full); err != nil {
			missing = append(missing, fmt.Sprintf("  %s (%s): %s", entry, label, full))
		}
	}
	if set.Include26B {
		check("gemma4-26b-a4b", "model", "gemma-4-26B-A4B-it-qat-UD-Q4_K_XL.gguf")
	}
	if set.IncludeQ38 {
		check("qwen3.8-27b", "model", "Qwen3.8-27B-UD-Q4_K_XL.gguf")
		check("qwen3.8-27b", "mmproj", "mmproj-Qwen3.8-27B-F16.gguf")
	}
	if set.IncludeQ354B {
		check("qwen3.5-4b-agent", "model", "Qwen3.5-4B-UD-Q4_K_XL.gguf")
	}
	if set.IncludeQ359B {
		check("qwen3.5-9b-agent", "model", "Qwen3.5-9B-UD-Q4_K_XL.gguf")
	}
	if set.IncludeQ3827B {
		check("qwen38-27b-agent", "model", "Qwen3.8-27B-UD-IQ3_S.gguf")
	}
	if set.IncludeMimo9B {
		check("mimo-9b-agent", "model", "MiMo-V2.6-Distill-Qwen-9B-Q4_K_M.gguf")
	}
	// includeQ3635B is the POST-RAM-GATE value (res.Params.IncludeQ3635B): a `min` box does
	// not render the entry, so it must not be told to fetch 12.3 GiB for it.
	if set.IncludeQ3635B {
		check("qwen3.6-35b-a3b-agent", "model", "Qwen3.6-35B-A3B/Qwen3.6-35B-A3B-UD-IQ3_XXS.gguf")
	}
	// The second memory-stack embedder needs BOTH files when the entry carries its projector: a
	// model with no projector loads and then fails on the first image embed, the same shape as the
	// 27B's mmproj above. A text-only entry (includeEG2Projector false, res.Params.EG2TextOnly) is
	// started without --mmproj and the installer does not download the projector, so only the model
	// is checked: warning about a file that tier never fetches would warn forever.
	if set.IncludeEG2 {
		check("embeddinggemma2", "model", "embeddinggemma-2-Q8_0.gguf")
		if set.IncludeEG2Projector {
			check("embeddinggemma2", "mmproj", "mmproj-embeddinggemma-2-Q8_0.gguf")
		}
	}
	if set.IncludePooled {
		check("qwen38-27b-pool", "model", "Qwen3.8-27B-UD-Q6_K.gguf")
		check("qwen38-27b-pool", "mmproj", "mmproj-F16.gguf")
		check("gemma4-26b-a4b-pool", "model", "gemma-4-26B-A4B-it-qat-UD-Q4_K_XL.gguf")
		check("gemma4-26b-a4b-pool", "mmproj", "mmproj-gemma-4-26B-A4B-it-F16.gguf")
		check("gemma4-31b-pool", "model", "gemma-4-31B-it-qat-UD-Q4_K_XL.gguf")
		check("gemma4-31b-pool", "mmproj", "mmproj-gemma-4-31B-it-F16.gguf")
	}
	if len(missing) == 0 {
		return
	}
	sort.Strings(missing)
	fmt.Fprintf(w, "WARNING: %d gated model weight(s) are not on this machine. llama-swap lists a model "+
		"from the CONFIG, so the alias checks in `doctor` and `acceptance` will PASS and the route will fail only "+
		"when called. Fetch these before relying on them:\n%s\n", len(missing), strings.Join(missing, "\n"))
}

// seatsPlaceable reports whether the serving template for this target can host
// tier-declared media seats, so `install seed` can refuse exactly the pairs
// `install render` refuses instead of writing a binding the node cannot honour.
func seatsPlaceable(goos, backend string) error {
	target := goos
	if target == "" {
		target = runtime.GOOS
	}
	tmpl, err := templateFor(target, backend)
	if err != nil {
		return err
	}
	if !servingtmpl.SupportsSeats(tmpl) {
		return fmt.Errorf("this tier declares media seats, but the %s/%s serving template carries no "+
			"`# offload-seats:` directive, so they cannot be placed. Seeding their bindings here would write a "+
			"config naming aliases this node will never serve — refusing both halves instead", osTag(target), backend)
	}
	return nil
}

func osTag(goos string) string {
	if goos == "windows" {
		return "win"
	}
	return goos
}

// renderRequest is every input `install render` was given that is NOT itself a
// seed: the per-box install layout, the target, and the two flags that gate
// which seeds apply. The provenance stamp records it (K-02) so
// `audit-yaml --against-render` can REPLAY the render on another machine -- a
// binary cannot know another box's install paths or thread count, and
// re-deriving them from its OWN would report every node in the fleet stale.
type renderRequest struct {
	TierID    string // --profile; empty (with no Fallback) classifies this machine
	Fallback  string // --fallback-backend: non-empty means off-matrix
	RAMTier   string // --ram-tier, normalised
	GOOS      string // --os, resolved to a concrete target
	LlamaBin  string
	ModelsDir string
	Listen    string
	// StartPort (--start-port) is the first port llama-swap hands to a model; 0 leaves llama-swap's own default.
	StartPort int
	// CtxOverride (--ctx-size) and KVOverride (--kv-type) replace the tier's ctx_size and kv_type for this one box
	// (a promotion the selftest authorised). Zero and empty leave the tier's own. The stamp records them, so a replay
	// reproduces the render and a seed change to the tier's own values still reads STALE.
	CtxOverride int
	KVOverride  string
	Home        string
	// RknpuHome (--rknpu-home) is where __RKNPU_HOME__ expands in seat paths: the rkllm
	// seat's default launcher lives there, like the sidecar's own command.
	RknpuHome string
	Threads   int
	VLLM      vllmRuntimeFlags
	Strata    strataRuntimeFlags
	// AltLlamaBinCPU (--llama-bin-cpu) is the CPU build's dir; non-empty renders the
	// CPU seat family, which the tier must declare via alt_backends.
	AltLlamaBinCPU string
	// EG2LlamaBin (--llama-bin-eg2) is the directory of the llama.cpp build that serves ONLY the
	// embeddinggemma2 entry; empty (or the main build spelled again) leaves the entry on LlamaBin.
	// deriveRender normalises it, so the value the stamp records and the replay re-derives from is
	// the cleaned one.
	EG2LlamaBin string
	// HeavyCard / UtilityCard (--heavy-card, --utility-card) place the two roles of a two-card
	// pinned template on physical cards (a CUDA index or a GPU-<uuid>); empty is the template
	// default (heavy 0, utility 1). Only a tier whose template pins card roles accepts them.
	HeavyCard, UtilityCard string
	// PinnedVLLM, when set, REPLACES the vLLM seat resolution instead of running
	// it. Only the replay sets it: vllmSeatFor inspects the LOCAL box (does this
	// machine have the hand-built venv and the snapshot?), so re-running the
	// detection while auditing another node's config would render the llama.cpp
	// fallback and report a false drift on every node that has the seat.
	PinnedVLLM   *pinnedVLLM
	PinnedStrata *pinnedStrata
	// SlotSave is the write-time verdict that the llama.cpp build is at or above the kvslot floor
	// (slotSaveBuildOK). Like PinnedVLLM it is an input, never a probe: a replay on another machine
	// takes it from the stamp instead of judging that machine's files.
	SlotSave bool
}

type pinnedVLLM struct {
	Seat    *vllmseat.Spec
	Runtime vllmseat.Runtime
	// Extras are the extra vLLM seats the pinned render was given, so a replay pins them
	// too instead of re-detecting on the auditing machine.
	Extras []*vllmseat.Spec
}

type pinnedStrata struct {
	Seat    *strataseat.Spec
	Runtime strataseat.Runtime
}

// renderResult is one resolved render: the config text plus the provenance basis
// that describes exactly what produced it.
type renderResult struct {
	TierID     string
	Profile    servingProfile
	Params     servingtmpl.Params
	Config     string // rendered, UNSTAMPED -- the bytes body_sha256 covers
	Basis      servingtmpl.SpecBasis
	Include26B bool
	// Layers / Composed are the composite declaration (ADR 0052) as the render
	// resolved it: the SEEDED layers the config was rendered from, and the
	// capabilities of the tiers the composite claims to be a complete instance
	// of. They are carried out of the derivation because the composition check
	// is a WRITE-time gate (`install render` refuses) and not part of deriving,
	// while the profile TABLE it needs is only in scope in here. Empty on every
	// ordinary tier.
	Layers   []config.LayerSpec
	Composed []servingtmpl.ComposedTier
}

// notRenderableError marks the one kind of deriveRender failure that says THIS BINARY no longer has what the
// tier needs (the tier left its table, an off-matrix backend left its defaults, its template is gone), as
// against a refusal of the inputs it was handed. The message is the wrapped error's own; the audit tells the
// two apart (provenanceOf), because only the first is "no longer in the tier table".
type notRenderableError struct{ err error }

func notRenderable(err error) error { return notRenderableError{err} }

func (e notRenderableError) Error() string { return e.err.Error() }
func (e notRenderableError) Unwrap() error { return e.err }

// deriveRender resolves a tier into a rendered serving config and its
// provenance basis. It is the ONE derivation: `install render` calls it to
// write a config, and `audit-yaml --against-render` calls it to re-derive one,
// so the two can never disagree about what a tier renders to. (A second copy of
// this logic for the audit is exactly how a gate comes to certify the thing it
// was written to catch.)
func deriveRender(profilesRaw []byte, req renderRequest) (renderResult, error) {
	target := req.GOOS
	if target == "" {
		target = runtime.GOOS
	}
	id := req.TierID
	// Classifying THIS machine is the convenience default, but it must not happen
	// when the caller asked for off-matrix defaults: an empty --profile with
	// --fallback-backend means "this box is not on the matrix", and classifying
	// anyway silently rendered the RENDERING machine's tier instead (caught by
	// comparing the delegated output against the PowerShell renderer's).
	if id == "" && req.Fallback == "" {
		id = hwdetect.Classify(hwdetect.Detect()).Profile
	}

	var doc struct {
		Profiles map[string]servingProfile `json:"profiles"`
		// CacheRAMMiBByRAMTier: top-level map ram_tier -> --cache-ram MiB (ADR 0056).
		CacheRAMMiBByRAMTier map[string]int `json:"cache_ram_mib_by_ram_tier"`
	}
	if err := json.Unmarshal(profilesRaw, &doc); err != nil {
		return renderResult{}, fmt.Errorf("profiles.json: %w", err)
	}
	// The SAME bytes a second time, unparsed: the provenance stamp hashes the
	// tier's own entry, and hashing the re-marshalled struct would hash only the
	// fields this Go type happens to know -- a seed field added to the table and
	// not yet to servingProfile would then change the render's meaning without
	// changing its stamp.
	var rawDoc struct {
		Profiles map[string]json.RawMessage `json:"profiles"`
	}
	if err := json.Unmarshal(profilesRaw, &rawDoc); err != nil {
		return renderResult{}, fmt.Errorf("profiles.json: %w", err)
	}

	p, ok := doc.Profiles[id]
	entry := rawDoc.Profiles[id]
	if !ok {
		// Off-matrix is a supported outcome, not an error, WHEN the caller says
		// which backend to fall back to. install.ps1 has always rendered a valid
		// config for an unrecognized box; delegating must not take that away.
		if req.Fallback == "" {
			return renderResult{}, notRenderable(fmt.Errorf("unknown tier %q (pass --fallback-backend to render off-matrix defaults instead)", id))
		}
		var err error
		if p, err = fallbackProfile(req.Fallback); err != nil {
			return renderResult{}, notRenderable(err)
		}
		id = "(off-matrix: " + req.Fallback + " defaults)"
		entry = nil // an off-matrix render has no tier entry; its hash stays empty
	}

	tmpl, err := templateFor(target, p.Backend)
	if err != nil {
		return renderResult{}, notRenderable(err)
	}
	if req.CtxOverride != 0 {
		if !validCtxOverride(req.CtxOverride) {
			return renderResult{}, fmt.Errorf("tier %s: --ctx-size %d is not one of 8192, 16384, 32768, 65536, 131072", id, req.CtxOverride)
		}
		p.CtxSize = req.CtxOverride
	}
	if req.KVOverride != "" {
		if req.KVOverride != "f16" && req.KVOverride != "q8_0" {
			return renderResult{}, fmt.Errorf("tier %s: --kv-type %q is not f16 or q8_0 (K and V stay symmetric)", id, req.KVOverride)
		}
		p.KVType = req.KVOverride
	}
	// A second route is a per-tier declaration, not a per-box flag: the flag renders
	// it, the table permits it. Either half alone is an error the operator sees.
	if req.AltLlamaBinCPU != "" && !hasAltBackend(p, "cpu") {
		return renderResult{}, fmt.Errorf("tier %s: --llama-bin-cpu given but the tier declares no alt_backends [cpu] — add it to profiles.json (measured) or drop the flag", id)
	}
	if req.AltLlamaBinCPU == "" && hasAltBackend(p, "cpu") {
		// stdout on purpose: install.ps1's render self-test runs under
		// $ErrorActionPreference = Stop, where any native stderr line is a
		// NativeCommandError (installer-windows went red on #419, 2026-09-20).
		fmt.Printf("note: tier %s declares alt_backends [cpu]; pass --llama-bin-cpu <dir of a CPU llama-server build> to render its CPU seat family\n", id)
	}
	// A second build for the embeddinggemma2 entry is likewise a per-box path the table permits per
	// tier: the flag places it, include_embeddinggemma2 says the tier renders an entry to place it on.
	eg2Bin, err := cleanEG2Bin(id, req.EG2LlamaBin, req.LlamaBin, p.IncludeEmbeddingGemma2)
	if err != nil {
		return renderResult{}, err
	}

	n := req.Threads
	if n <= 0 {
		n = runtime.NumCPU() / 2
		if n < 1 {
			n = 1
		}
	}
	ramTier := strings.ToLower(strings.TrimSpace(req.RAMTier))
	// A placement that would put every expert in host RAM is refused here, whatever the RAM tier, so the
	// operator reads the defect instead of the gate (or a silently dropped 26B) after the fact.
	if err := omitE4BDefect(id, p); err != nil {
		return renderResult{}, err
	}
	if err := moeDefect(id, p); err != nil {
		return renderResult{}, err
	}
	moe, include26B := moePlacement(p, ramTier)
	if p.moeLiteral != "" {
		moe, include26B = p.moeLiteral, true // off-matrix defaults are literal flags
	}
	var strataSeat *strataseat.Spec
	var strataRT strataseat.Runtime
	if req.PinnedStrata != nil {
		strataSeat, strataRT = req.PinnedStrata.Seat, req.PinnedStrata.Runtime
	} else {
		strataSeat, strataRT = strataSeatFor(p, req.Home, req.ModelsDir, target, req.Strata)
	}
	var seat *vllmseat.Spec
	var seatRT vllmseat.Runtime
	var extras []*vllmseat.Spec
	if req.PinnedVLLM != nil {
		seat, seatRT, extras = req.PinnedVLLM.Seat, req.PinnedVLLM.Runtime, req.PinnedVLLM.Extras
	} else {
		seat, seatRT = vllmSeatFor(p, req.Home, req.VLLM)
		var extraRT vllmseat.Runtime
		extras, extraRT = extraVLLMSeatsFor(p, req.Home, req.VLLM)
		if seat == nil {
			// The lane seat is skipped (its weights are absent, or two snapshots sit under them
			// mid-upgrade) but an extra seat may still render, and its entry needs the box's
			// runtime just the same. Zero when nothing renders, so a plain box keeps its stamp.
			seatRT = extraRT
		}
	}
	// The layers as a box SEEDS them (tierseed fills the bare agent seat from the Strata
	// or vLLM seat and drops a layer whose vLLM seat this box does not run), so the render
	// and the check reason about one shape.
	layers := tierseed.ResolveLayers(p.Layers, tierseed.VLLMSeatSet{
		Strata: p.StrataSeat, StrataActive: strataSeat != nil,
		Primary: p.VLLMSeat, PrimaryActive: seat != nil, Extras: p.ExtraVLLMSeats, ExtraActive: seatIDs(extras),
	})
	params := servingtmpl.Params{
		LlamaBin: req.LlamaBin, ModelsDir: req.ModelsDir, Listen: req.Listen, StartPort: req.StartPort,
		Ctx: p.CtxSize, KVType: p.KVType, FlashAttn: p.FlashAttn,
		MoE26B: moe, Threads: n, Include26B: include26B, IncludeQ38: p.IncludeQwen38,
		CacheRAMMiB:  cacheRAMForProfile(p.CacheRAMMiBByRAMTier, doc.CacheRAMMiBByRAMTier, ramTier),
		IncludeQ354B: p.IncludeQwen354B, IncludeQ359B: p.IncludeQwen359B,
		IncludeQ3827B: p.IncludeQwen3827B, IncludeMimo9B: p.IncludeMimo9B,
		IncludeQ3635B: spillSeatIncluded(p, ramTier),
		IncludeEG2:    p.IncludeEmbeddingGemma2,
		EG2TextOnly:   p.eg2TextOnly(),
		EG2LlamaBin:   eg2Bin,
		SlotSave:      req.SlotSave,
		Seats:         p.MediaSeats, Home: req.Home, RknpuHome: req.RknpuHome, GOOS: target, GPUEnv: p.GPUEnv, Backend: p.Backend,
		AltCPULlamaBin:    req.AltLlamaBinCPU,
		DisableCUDAGraphs: p.DisableCUDAGraphs,
		VLLMSeat:          seat, ExtraVLLMSeats: extras, VLLMRuntime: seatRT,
		StrataSeat:        strataSeat, StrataRuntime: strataRT,
		DisplayLayer:  displayLayerOf(layers),
		OmitE4B:       p.OmitE4B,
		OmitEmbed300M: p.OmitEmbeddingGemma,
		HeavyCard:     req.HeavyCard, UtilityCard: req.UtilityCard,
	}
	rendered, err := servingtmpl.Render(tmpl, params)
	if err != nil {
		return renderResult{}, fmt.Errorf("tier %s: %w", id, err)
	}
	entrySHA, err := servingtmpl.CanonicalEntrySHA(entry)
	if err != nil {
		return renderResult{}, fmt.Errorf("tier %s: hashing its profiles.json entry: %w", id, err)
	}
	return renderResult{
		TierID: id, Profile: p, Params: params, Config: rendered, Include26B: include26B,
		Layers: layers, Composed: composedCapabilities(doc.Profiles, p.Composes),
		Basis: servingtmpl.SpecBasis{
			HarnessVersion:      buildinfo.Version,
			TierID:              id,
			TemplateSHA256:      servingtmpl.SHA256Hex([]byte(tmpl)),
			ProfilesEntrySHA256: entrySHA,
			Render:              servingtmpl.RenderBasis{RAMTier: ramTier, FallbackBackend: req.Fallback, CtxOverride: req.CtxOverride, KVOverride: req.KVOverride},
			Params:              servingtmpl.BasisOf(params),
		},
	}, nil
}

// validCtxOverride is the window sizes an operator may promote a box to.
func validCtxOverride(n int) bool {
	switch n {
	case 8192, 16384, 32768, 65536, 131072:
		return true
	}
	return false
}

func runInstallRender(args []string) error {
	fs := flag.NewFlagSet("install render", flag.ExitOnError)
	profileID := fs.String("profile", "", "tier id (default: classify this machine)")
	llamaBin := fs.String("llama-bin", "", "directory holding llama-server and its shared objects")
	altLlamaBinCPU := fs.String("llama-bin-cpu", "", "directory of a CPU llama-server build: renders the tier's CPU seat family beside its GPU seats (tier must declare alt_backends [cpu])")
	eg2LlamaBin := fs.String("llama-bin-eg2", "", "directory of the llama.cpp build that serves ONLY the embeddinggemma2 entry (default: --llama-bin)")
	heavyCard := fs.String("heavy-card", "", "two-card tiers: the card (CUDA index or GPU-<uuid>) that carries the 27B agent and vision seats (default 0; the utility card defaults to the other index)")
	utilityCard := fs.String("utility-card", "", "two-card tiers: the card that carries the memory stack, the cascade, STT and the forecaster beside the heavy seat (default 1)")
	modelsDir := fs.String("models", "", "directory holding the GGUF model files")
	listen := fs.String("listen", "127.0.0.1:11436", "llama-swap listen address")
	startPort := fs.Int("start-port", 0, "first port llama-swap hands to a model (0 = say nothing, llama-swap's own default 5800; else 1024..64000, rendered as a top-level startPort line)")
	ctxSize := fs.Int("ctx-size", 0, "replace the tier's ctx_size on this box (0 = the tier's own; 8192|16384|32768|65536|131072); recorded in the stamp")
	kvType := fs.String("kv-type", "", "replace the tier's kv_type on this box (f16|q8_0, K and V together; empty = the tier's own); recorded in the stamp")
	threads := fs.Int("threads", 0, "--threads per server (default: half the logical CPUs)")
	goos := fs.String("os", "", "target OS: windows|linux (default: this machine)")
	out := fs.String("out", "", "write the rendered config here instead of stdout")
	stateOnly := fs.Bool("state", false, "print this render's verdict on the file at --out and write nothing: MATCH, STALE, UNSTAMPED, HAND-EDITED or MISSING, first word of one line (the installer's re-run check)")
	root := fs.String("root", ".", "repo root holding setup/templates/profiles.json")
	home := fs.String("home", "", "install root, for media seat paths (__OFFLOAD_HOME__)")
	rknpuHome := fs.String("rknpu-home", "", "RKNPU home, for the rkllm seat's launcher (__RKNPU_HOME__; default: $RKNPU_HOME, else <home>/rknpu)")
	fallback := fs.String("fallback-backend", "", "render off-matrix defaults for this backend when --profile is unknown or empty (cuda|cuda-resident|dual-cuda|vulkan|rk3588|cpu)")
	ramTier := fs.String("ram-tier", "", "min|low|mid|high — gates the RAM-hungry 26B placements (empty = do not gate, the caller does not know) and the RAM-spill agent seat (low and up only; empty = not rendered)")
	// The vLLM seat's DEPLOYMENT half. A tier is a hardware class, so it cannot know
	// the account llama-swap runs as, the address the engine binds, or where this box
	// keeps its venv and HF cache. Absent user/proxy = render the fallback seat.
	vllmUser := fs.String("vllm-user", "", "account llama-swap runs as; the vLLM seat's polkit rule is scoped to it")
	vllmProxy := fs.String("vllm-proxy-host", "", "LITERAL address the vLLM engine binds (an IP: the reference box's MagicDNS name resolved to IPv6 only)")
	vllmVenv := fs.String("vllm-venv", "", "hand-built vLLM virtualenv (default: <home>/vllm-env)")
	vllmSeatDir := fs.String("vllm-seat-dir", "", "where the rendered unit and wrappers live (default: <home>/seat)")
	hfHome := fs.String("hf-home", "", "HF cache root; KEEP IT SHORT (LMCache page names embed the model path against NAME_MAX 255). Default: $HF_HOME, else <home>/hf")
	strataDir := fs.String("strata-dir", "", "Strata generation directory (default: $STRATA_DIR, else <home>/strata)")
	strataSeatDir := fs.String("strata-seat-dir", "", "where Strata run configs live (default: <home>/seat)")
	strataDevice := fs.String("strata-device", "", "override CUDA_VISIBLE_DEVICES pin for the Strata seat")
	_ = fs.Parse(args)

	raw, err := profilesJSON(*root)
	if err != nil {
		return err
	}
	res, err := deriveRender(raw, renderRequest{
		TierID: *profileID, Fallback: *fallback, RAMTier: *ramTier, GOOS: *goos,
		LlamaBin: *llamaBin, ModelsDir: *modelsDir, Listen: *listen, StartPort: *startPort, CtxOverride: *ctxSize, KVOverride: *kvType, Home: *home, Threads: *threads,
		RknpuHome:      homeOr(*rknpuHome, "RKNPU_HOME", *home, "rknpu"),
		AltLlamaBinCPU: *altLlamaBinCPU,
		EG2LlamaBin:    *eg2LlamaBin,
		HeavyCard:      *heavyCard,
		UtilityCard:    *utilityCard,
		VLLM:           vllmRuntimeFlags{user: *vllmUser, proxyHost: *vllmProxy, venv: *vllmVenv, seatDir: *vllmSeatDir, hfHome: *hfHome},
		Strata:         strataRuntimeFlags{strataDir: *strataDir, modelsDir: *modelsDir, seatDir: *strataSeatDir, device: *strataDevice},
		SlotSave:       slotSaveBuildOK(*llamaBin, *home),
	})
	if err != nil {
		return err
	}
	// The write-time gates (H-01 rule audit, the spill ceiling, the composition check):
	// a config that fails one is REFUSED here, before it can be written.
	if err := renderGate(res); err != nil {
		return err
	}
	if *stateOnly {
		return printRenderState(os.Stdout, *out, res)
	}
	// The llama.cpp floor of the embeddinggemma2 entry. WRITE time only: a replay (audit-yaml) runs on
	// another machine with another machine's paths, so deriveRender never asks.
	floorNote, err := eg2FloorCheck(res)
	if err != nil {
		return err
	}
	printEG2FloorNote(floorNote, *out)

	target := res.Params.GOOS
	warnMissingSeatModels(res.Profile.MediaSeats, *modelsDir, target)
	warnMissingGatedModels(gatedModelSet{
		Include26B:          res.Include26B,
		IncludeQ38:          res.Profile.IncludeQwen38,
		IncludeQ354B:        res.Profile.IncludeQwen354B,
		IncludeQ359B:        res.Profile.IncludeQwen359B,
		IncludeQ3827B:       res.Profile.IncludeQwen3827B,
		IncludeMimo9B:       res.Profile.IncludeMimo9B,
		IncludeQ3635B:       res.Params.IncludeQ3635B,
		IncludeEG2:          res.Params.IncludeEG2,
		IncludeEG2Projector: !res.Params.EG2TextOnly,
		IncludePooled:       res.Params.Backend == "cuda-pair",
	}, *modelsDir, target)

	// The provenance stamp (K-02) rides on every rendered config from here on.
	// It is prepended AFTER the rule audit so the audit sees exactly what a
	// pre-stamp build saw, and the body it hashes is byte-identical to what
	// Render produced.
	stamped, err := servingtmpl.Stamp(res.Config, res.Basis, time.Now().UTC())
	if err != nil {
		return err
	}

	if *out == "" {
		fmt.Print(stamped)
		return nil
	}
	if err := ensureSlotSaveDir(res.Params); err != nil {
		return err
	}
	if err := os.WriteFile(*out, []byte(stamped), 0o644); err != nil {
		return err
	}
	// stdout, not stderr: this is a SUCCESS line, and a PowerShell caller with
	// $ErrorActionPreference='Stop' turns any stderr output from a native command into
	// a terminating error — which is exactly how the delegated installer first broke.
	// stdout is free here because the config only goes there when --out is empty.
	spec, _, _ := servingtmpl.SpecHash(res.Basis)
	fmt.Printf("wrote %s (tier %s, %s/%s, spec_sha256 %s)\n", *out, res.TierID, osTag(target), res.Profile.Backend, spec)
	return nil
}

// printRenderState answers the installer's re-run question: is the config at path what these exact inputs render?
// It uses the render's own per-box inputs, which is what audit-yaml's replay cannot know, so MATCH here means the
// file is what this install would write. The verdict order is AgainstRender's: a hand edit is reported as a hand
// edit even when the file is also stale, because re-rendering it would destroy the edit.
func printRenderState(w io.Writer, path string, res renderResult) error {
	if path == "" {
		return errors.New("install render --state needs --out: the verdict is about that file")
	}
	text, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		fmt.Fprintf(w, "MISSING %s\n", path)
		return nil
	}
	if err != nil {
		return err
	}
	rep := servingtmpl.AgainstRender(string(text), res.Basis, res.Config)
	fmt.Fprintf(w, "%s %s\n", rep.State, rep.Line(path))
	return nil
}

// renderGate is the write-time gate of `install render`: every check that REFUSES a render
// before it can be written, in one place so a test drives the same function the command
// runs. It returns the first failure.
//
//   - The serving-config gate (H-01, INV-1 / INV-2): a rendered config that runs a model on
//     the CPU, keeps one loaded past five idle minutes, or preloads is refused. The templates
//     were fixed by hand twice (0.115.4, 0.115.7) and nothing stopped the next regression.
//   - The spill ceiling (H-01, INV-1): `--n-cpu-moe` above the tier's measured spill
//     (`n_cpu_moe_max`) is refused. (A partial placement that names no N is refused earlier,
//     at derive: moeDefect.)
//   - The every-expert placement (W4, INV-1): a bare `--cpu-moe` in a render is refused unless the
//     profile is the cpu backend, which has no card to overflow from (cpuMoeExempt).
//   - D5 (ADR 0052): a tier that declares layers must render the CHECKED UNION of what it
//     declares: every layer seat defined, every seat on the cards its layer declares, every
//     composed capability present. The tier shipped a media block copied from the 2-card tier
//     once (0.113.33) and nothing read the result; this reads it. It runs for a tier that
//     declares LAYERS, not only one that declares `composes`: a layers-only tier (ampere-16's
//     fast layer) has the same phantom-binding risk, a layer routing to a seat the rendered
//     config does not define.
func renderGate(res renderResult) error {
	if vs := servingtmpl.Audit(res.Config); len(vs) != 0 {
		return fmt.Errorf("tier %s: the rendered config breaks %d operator rule(s) (INV-1/INV-2) — not written:\n%s", res.TierID, len(vs), servingtmpl.Violations(vs))
	}
	if vs := servingtmpl.AuditSlotSave(res.Config); len(vs) != 0 {
		return fmt.Errorf("tier %s: the rendered config puts --slot-save-path beside more than one slot (ADR 0056) — not written:\n%s", res.TierID, servingtmpl.Violations(vs))
	}
	if vs := spillViolations(res); len(vs) != 0 {
		return fmt.Errorf("tier %s: the rendered config spills experts to the CPU beyond the tier's measured spill (INV-1) — not written:\n%s", res.TierID, servingtmpl.Violations(vs))
	}
	// The every-expert form is refused unless the profile is the cpu backend. (A partial placement that
	// names no N never gets here: deriveRender refuses it first, with its own "no N" message.)
	if !cpuMoeExempt(res.Profile) {
		if vs := servingtmpl.AuditCPUMoE(res.Config); len(vs) != 0 {
			return fmt.Errorf("tier %s: the rendered config parks every expert in host RAM (INV-1: the cards do the inference, RAM is overflow only) — not written:\n%s", res.TierID, servingtmpl.Violations(vs))
		}
	}
	if err := refuseLlamaCppNineBAgentSeat(res); err != nil {
		return err
	}
	if len(res.Profile.Composes) > 0 || len(res.Layers) > 0 {
		if err := servingtmpl.CheckComposite(res.Config, servingtmpl.CompositeDecl{
			Tier: res.TierID, Composes: res.Profile.Composes, Layers: res.Layers, MediaKinds: seatKinds(res.Profile.MediaSeats),
			ResolvePin: localPinResolver(),
		}, res.Composed); err != nil {
			return fmt.Errorf("tier %s: %w — not written", res.TierID, err)
		}
	}
	return nil
}

// nineBAgentSeatEntries are the llama.cpp 9B agent seats the shipped templates can render.
var nineBAgentSeatEntries = []string{"mimo-9b-agent", "qwen3.5-9b-agent"}

// noNineBAgentSeatTiers are the tiers that must not offer a llama.cpp 9B agent seat, with the measurement behind
// each. ampere-16 is the A2 (a 16 GB card): the 9B under vLLM ties the 4B at a 4096 window and the 9B under
// llama.cpp fails (register A-07); the tier's agent answer is the 27B GSQ seat, with the 4B as its fallback.
var noNineBAgentSeatTiers = map[string]string{
	"ampere-16": "measured on the A2: the 9B under llama.cpp fails, and the 9B under vLLM only ties the 4B (register A-07)",
	// The same silicon twice (two A2s, one 16 GB card per role): the 27B and 4B seats are measured there, the 9B never was.
	"ampere-2x16": "two A2 cards, same sm_86 silicon as ampere-16: the 9B under llama.cpp fails there, and the 9B under vLLM only ties the 4B (register A-07)",
}

// refuseLlamaCppNineBAgentSeat is the render-time form of register A-40, which recorded the A2 prohibition and
// never gated it: a rendered config for a tier in noNineBAgentSeatTiers that carries a 9B agent entry is not
// written. It reads the rendered models, not the profile keys, so a template change that adds the entry to a
// tier is refused as surely as a profile edit that turns it on.
func refuseLlamaCppNineBAgentSeat(res renderResult) error {
	why, ok := noNineBAgentSeatTiers[res.TierID]
	if !ok {
		return nil
	}
	doc, err := servingcfg.ParseSwapYAML([]byte(res.Config))
	if err != nil {
		return nil // an unparsable config is servingtmpl.Audit's finding, already reported by the caller
	}
	var found []string
	for _, seat := range nineBAgentSeatEntries {
		if _, has := doc.Models[seat]; has {
			found = append(found, seat)
		}
	}
	if len(found) == 0 {
		return nil
	}
	return fmt.Errorf("tier %s: the rendered config offers a llama.cpp 9B agent seat (%s) — %s (register A-40) — not written",
		res.TierID, strings.Join(found, ", "), why)
}

const eg2MinLlamaBuild = 11452

// kvSlotFloorSeat is the key of the slot save/restore floor in setup/floors.json (upstream llama.cpp #26004, which
// keeps a hybrid model's context checkpoints across a slot restore). A floor, never a pin: any newer build clears it.
const kvSlotFloorSeat = "kvslot"

// slotSaveBuildOK is the write-time verdict that --slot-save-path may be rendered: an install home is known and the
// llama.cpp build is at or above the kvslot floor. The build is the one the directory name states (llamaBuildOf), else
// the one installed.json records for the live llama path the render points at (the installer's directory is called
// `llama`, so its name states nothing). A build neither source states is unknown and renders nothing; the renderer
// never runs llama-server to ask.
func slotSaveBuildOK(llamaBin, home string) bool {
	if strings.TrimSpace(home) == "" || strings.TrimSpace(llamaBin) == "" {
		return false
	}
	build, ok := llamaBuildOf(llamaBin)
	if !ok {
		build, ok = installedLlamaBuild(llamaBin, home)
	}
	if !ok {
		return false
	}
	set, err := floors.Parse(floorsJSON)
	if err != nil {
		return false
	}
	floor, err := strconv.Atoi(set["llama.cpp"].Seats[kvSlotFloorSeat])
	return err == nil && floor > 0 && build >= floor
}

// installedLlamaBuild reads the live llama build from <home>/installed.json (schema 2, written by the installer
// and the update verb), but only when llamaBin IS that component's live path: a render pointed at some other
// directory says nothing about the build installed.json describes.
func installedLlamaBuild(llamaBin, home string) (int, bool) {
	man, err := update.LoadManifest(filepath.Join(home, "installed.json"))
	if err != nil || !man.Has(update.Llama) {
		return 0, false
	}
	st := man.State(update.Llama)
	if st.Current == nil {
		return 0, false
	}
	live := st.Live
	if live == "" {
		live = filepath.Join(home, update.Llama)
	}
	norm := func(p string) string { return strings.ToLower(strings.TrimRight(filepath.ToSlash(filepath.Clean(p)), "/")) }
	if norm(live) != norm(llamaBin) {
		return 0, false
	}
	key := floors.Key(st.Current.ID)
	if len(key) != 1 || key[0] <= 0 {
		return 0, false
	}
	return key[0], true
}

// ensureSlotSaveDir creates the directory a rendered --slot-save-path names. llama-server refuses to start on a
// missing one, and that would take down every seat on the node, so a config that names it is never written until
// it exists. Only for a render aimed at the machine doing the rendering: another machine's tree is its own
// installer's to create.
func ensureSlotSaveDir(p servingtmpl.Params) error {
	dir := p.SlotSaveDir()
	if dir == "" || p.GOOS != runtime.GOOS {
		return nil
	}
	if err := os.MkdirAll(filepath.FromSlash(dir), 0o755); err != nil {
		return fmt.Errorf("creating the slot directory %s that the rendered config names (llama-server will not start without it) — not written: %w", dir, err)
	}
	return nil
}

// eg2FloorUncheckedTail ends the note a build whose name states no build gets. setup/install.ps1 keys on it
// to leave out the note about the build it installed itself (a test holds the two in step).
const eg2FloorUncheckedTail = "so the floor was not checked"

// cleanEG2Bin turns --llama-bin-eg2 into the value the render, the stamp and the replay all share: ""
// when the flag is absent or spells the main build again (then the entry is simply on the main build and
// nothing is recorded), else the directory with forward slashes and no trailing slash (llama-swap on
// Windows mis-parses backslashes inside a cmd, and the recorded spelling must be the one a replay
// re-derives from). A flag given for a tier that renders no embeddinggemma2 entry is refused by name,
// because the stamp would record a build that serves nothing; so is a value the macro it lands in could not
// carry (servingtmpl.Params.EG2LlamaBin refuses the same characters for any other caller).
func cleanEG2Bin(tier, eg2, main string, tierRendersEntry bool) (string, error) {
	if eg2 == "" {
		return "", nil
	}
	if !tierRendersEntry {
		return "", fmt.Errorf("tier %s: --llama-bin-eg2 given but the tier does not carry include_embeddinggemma2 (no embeddinggemma2 entry renders) — drop the flag", tier)
	}
	if strings.ContainsAny(eg2, "\"\n\r$") {
		return "", fmt.Errorf("tier %s: --llama-bin-eg2 %q holds a double quote, a line break or a `$`; it lands inside a quoted YAML macro that llama-swap expands", tier, eg2)
	}
	dir := slashDir(eg2)
	if dir == "" {
		return "", fmt.Errorf("tier %s: --llama-bin-eg2 %q names no directory", tier, eg2)
	}
	if dir == slashDir(main) {
		return "", nil
	}
	return dir, nil
}

// slashDir is a directory spelled with forward slashes and no trailing slash.
func slashDir(dir string) string {
	return strings.TrimRight(strings.ReplaceAll(dir, `\`, "/"), "/")
}

// buildDirName is the path element a llama.cpp build is named by: the directory's own last element, or, when
// that is the generic `bin` or `build` of a CMake tree or a release archive (llamacpp-<tag>/bin,
// llama-<tag>/build/bin), the nearest element above it that is not. "" when every element is generic.
func buildDirName(dir string) string {
	elems := strings.Split(slashDir(dir), "/")
	for i := len(elems) - 1; i >= 0; i-- {
		if e := strings.ToLower(elems[i]); e != "bin" && e != "build" {
			return elems[i]
		}
	}
	return ""
}

// llamaBuildOf reads the llama.cpp build number a directory's name states: a standalone `b<digits>` token
// of 4 to 6 digits in buildDirName (llamacpp-<tag>, llama.cpp-<tag>, <tag>). The name is the only source:
// the renderer never runs a llama-server, because `--version` initialises every CUDA card on the box and
// `install render` runs on live nodes. A name that states no build, or two different ones, is unknown, never
// guessed, so the floor check built on this is ADVISORY: it protects a directory named for its build, and
// says so (a note) for one that is not.
func llamaBuildOf(dir string) (int, bool) {
	name := buildDirName(dir)
	alnum := func(c byte) bool { return c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' }
	found := -1
	for i := 0; i < len(name); i++ {
		if name[i] != 'b' || (i > 0 && alnum(name[i-1])) {
			continue
		}
		j := i + 1
		for j < len(name) && name[j] >= '0' && name[j] <= '9' {
			j++
		}
		if n := j - (i + 1); n < 4 || n > 6 || (j < len(name) && alnum(name[j])) {
			continue
		}
		v, _ := strconv.Atoi(name[i+1 : j])
		if found >= 0 && found != v {
			return 0, false
		}
		found = v
	}
	if found < 0 {
		return 0, false
	}
	return found, true
}

// eg2FloorCheck is the write-time check that the llama.cpp build the embeddinggemma2 entry will run on can
// load it: the entry's own build when --llama-bin-eg2 is set, else the main one. It reads the build from the
// directory's name (llamaBuildOf) and, for a render that includes the entry:
//   - a build the name states below eg2MinLlamaBuild is an error: the entry cannot start, and nothing is
//     written (a node whose main build is that old passes --llama-bin-eg2 with a newer one);
//   - a build at or above it is silent;
//   - a name that states none is a note, and the render proceeds: the check cannot tell, and refusing
//     what it cannot read would stop every install into a directory called `llama`. The floor is therefore
//     ADVISORY: it protects a build whose directory (or the one above a `bin`/`build` folder) carries a
//     b<number>, and only says so for any other.
//
// It is never called from deriveRender or the replay: an audit runs on another machine with another
// machine's recorded paths and must not judge them.
func eg2FloorCheck(res renderResult) (note string, err error) {
	if !res.Params.IncludeEG2 {
		return "", nil
	}
	dir := res.Params.EG2LlamaBin
	if dir == "" {
		dir = res.Params.LlamaBin
	}
	build, ok := llamaBuildOf(dir)
	switch {
	case !ok:
		return fmt.Sprintf("note: tier %s renders embeddinggemma2, which needs llama.cpp b%d or newer (gemma-embedding2); the build of %s could not be read from its directory name (a b<number> token such as llama-b%d, in it or in the directory above a bin or build folder), %s\n",
			res.TierID, eg2MinLlamaBuild, dir, eg2MinLlamaBuild, eg2FloorUncheckedTail), nil
	case build < eg2MinLlamaBuild:
		return "", fmt.Errorf("tier %s renders embeddinggemma2, which needs llama.cpp b%d or newer (gemma-embedding2), but %s is b%d: pass --llama-bin-eg2 <dir of a b%d+ build> - not written",
			res.TierID, eg2MinLlamaBuild, dir, build, eg2MinLlamaBuild)
	}
	return "", nil
}

// printEG2FloorNote says the floor note where it cannot corrupt the output: stdout when the config goes to
// --out (install.ps1 captures the renderer's stdout and relays its `note:` lines, and its self-test runs under
// ErrorActionPreference Stop, where a native stderr line is a terminating error), stderr when the config
// itself is stdout, where a note ahead of it would break the stamp.
func printEG2FloorNote(note, outPath string) {
	switch {
	case note == "":
	case outPath != "":
		fmt.Print(note)
	default:
		fmt.Fprint(os.Stderr, note)
	}
}

// renderCardTable reads this machine's card table for the one comparison a render cannot make from its
// own text: a UUID-rendered pin against an index-declared one. A seam so a test supplies a box; the
// production read is nvidia-smi through gpuprobe, bounded, and an error is "no card table".
var renderCardTable = func() ([]gpuprobe.Device, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	return gpuprobe.Read(ctx)
}

// localPinResolver resolves a rendered GPU UUID (or prefix) to its CUDA index through this machine's
// card table, reading the table once and only if a comparison needs it, so a render that pins nothing
// by UUID never runs nvidia-smi. A table that cannot be read resolves nothing, and the comparison is
// then refused (servingtmpl.CheckComposite) instead of passed.
func localPinResolver() func(string) (string, bool) {
	var once sync.Once
	var devs []gpuprobe.Device
	return func(pin string) (string, bool) {
		once.Do(func() {
			if d, err := renderCardTable(); err == nil {
				devs = d
			}
		})
		return gpuprobe.IndexOf(devs, pin)
	}
}

// cpuMoeExempt says whether a RESOLVED render may carry the every-expert `--cpu-moe`: the cpu backend
// has no card to overflow from, and nothing else does. The evidence is the profile and not a stamp,
// because renderGate runs BEFORE the stamp exists. It used to also exempt the off-matrix defaults
// (fallbackProfile's moeLiteral), a concession to the installer writing `--cpu-moe -ngl 999` for a box
// off the tier matrix; the installer stopped (0186 w4), so the concession went with it.
func cpuMoeExempt(p servingProfile) bool { return p.Backend == "cpu" }

// verbatimStamp returns the basis a file's stamp records when the file is a VERBATIM render: it carries
// a stamp, the stamp's spec hash is the hash of the basis it carries, and the body below it still hashes
// to what was rendered (the first three checks of servingtmpl.AgainstRender, which this is the
// yes/no form of). Anything else (no stamp, an edited stamp, an edited body) is a file whose stamp
// cannot vouch for what it contains, and a rule that exempts on a stamp must not read one.
func verbatimStamp(text string) (servingtmpl.SpecBasis, bool) {
	st, ok := servingtmpl.ParseStamp(text)
	if !ok {
		return servingtmpl.SpecBasis{}, false
	}
	b, err := st.Basis()
	if err != nil {
		return servingtmpl.SpecBasis{}, false
	}
	if got, _, err := servingtmpl.SpecHash(b); err != nil || got != st.SpecSHA256 {
		return servingtmpl.SpecBasis{}, false
	}
	if servingtmpl.SHA256Hex([]byte(st.Body)) != st.BodySHA256 {
		return servingtmpl.SpecBasis{}, false
	}
	return b, true
}

// auditCPUMoEFile is the W4 rule over a LIVE file, with the exemption read from the file's stamp: a
// verbatim render whose backend is cpu has no card to overflow from (clean); anything else, including
// a file with no stamp or one edited since, is judged as a box with a card, and the finding says so.
// A verbatim off-matrix render (render.fallback_backend set) that carries the flag was a NOTE until
// 0186 w4, because the installer wrote the every-expert form for a box off the tier matrix; it no
// longer does, so such a file was written by a binary <= 0.185.1 and is a violation that says to
// re-render. The second result stays for the audit's note plumbing and is always empty: no stamp
// excuses the flag any more.
func auditCPUMoEFile(text string) (violations, notes []servingtmpl.Violation) {
	vs := servingtmpl.AuditCPUMoE(text)
	if len(vs) == 0 {
		return nil, nil
	}
	basis, verbatim := verbatimStamp(text)
	var why string
	switch {
	case verbatim && basis.Params.Backend == "cpu":
		return nil, nil
	case verbatim && basis.Render.FallbackBackend != "":
		why = "rendered by an older binary that wrote the every-expert form for a box off the tier matrix; re-render it (re-run the installer, or `local-offload install render --fallback-backend <backend> ... --out`)"
	default:
		why = "unstamped file: judged as a box with a card; only a stamp recording the cpu backend exempts it"
		if _, stamped := servingtmpl.ParseStamp(text); stamped {
			why = "the stamp no longer matches the file (edited after the render), so the backend it records is not trusted: judged as a box with a card"
		}
	}
	for i := range vs {
		vs[i].Text += " [" + why + "]"
	}
	return vs, nil
}

// auditPinsFile is the A-87 rule over a LIVE file, against this box's own card table (read through
// the renderCardTable seam, and only for a file that pins a device at all: a CPU-only or Vulkan box has
// no nvidia-smi to run). The severity follows who maintains the file. A UUID that names no card is
// always a violation. An index pin on identical cards is a violation in a file that is not a verbatim
// render (unstamped, or edited since: the pin is its maintainer's choice), and a note in a verbatim
// render, because the seeds pin by index (a seed cannot carry a UUID) and a fresh render would
// otherwise be red with no way to satisfy the rule short of a hand edit, which turns the file
// HAND-EDITED and red under --against-render. A box with no readable card table gets a line saying the
// rules did not run, never a silent pass; the exit status is unchanged.
//
// The table is THIS box's, and nothing in a file or its stamp says which box it belongs to, so a file
// that was rendered or kept on another machine (audit-yaml may be run on one: the stamp records that
// machine's paths so the replay does not call it stale) is compared with the wrong cards and fails on
// its UUIDs. The caller who knows says so (otherBox, the --other-box flag): the rules are skipped with
// a line that says why, and every other rule still runs. Every violation says what table it was judged
// against and how to audit a foreign file.
//
// The same card-table read also serves the display-cap-unseen note (servingtmpl.AuditDisplayCapUnseen), once per
// file: gpu_display_cap_pct bounds the display card, a model llama-swap loads there is not placed by the allocator,
// and a yaml states no VRAM footprint, so nothing can be judged here; the note names the entries that may sit on the
// card the driver flags as the display card (proxy: seats, entries with no pin, entries pinned onto it) and points
// to `gpu status`, which reads the card itself. It is a note, never a violation and never an exit code, and it needs
// the table for a file that has a proxy: entry even when nothing pins a device. A file with neither reads nothing.
func auditPinsFile(text string, otherBox bool) (violations, notes []servingtmpl.Violation, skipped string) {
	pins := servingtmpl.PinsCUDADevices(text)
	if !pins && !servingtmpl.HasProxyEntry(text) {
		return nil, nil, ""
	}
	const (
		withNote = "; the display-cap-unseen note is not applied either"
		noteOnly = "display-cap-unseen note not applied"
	)
	if otherBox {
		if pins {
			return nil, nil, "pin rules not applied (--other-box: the file belongs to another machine, and the rules compare its device pins with THIS box's cards)" + withNote
		}
		return nil, nil, noteOnly + " (--other-box: the file belongs to another machine, and the note names which of its entries sit on THIS box's display card)"
	}
	devs, err := renderCardTable()
	if err != nil || len(devs) == 0 {
		why := "no card was listed"
		if err != nil {
			why = err.Error()
		}
		if pins {
			return nil, nil, "no card table: pin rules not applied (" + why + ")" + withNote
		}
		return nil, nil, "no card table: " + noteOnly + " (" + why + ")"
	}
	cards, _ := gpuprobe.BuildCards(devs, "")
	if pins {
		_, verbatim := verbatimStamp(text)
		for _, v := range servingtmpl.AuditPins(text, cards) {
			if v.Rule == "pin-by-index" && verbatim {
				v.Text += " [verbatim render: the seeds pin by index because a seed cannot carry a UUID; reported, not failed]"
				notes = append(notes, v)
				continue
			}
			v.Text += " [judged against THIS box's cards; for a file that belongs to another machine pass --other-box]"
			violations = append(violations, v)
		}
	}
	notes = append(notes, servingtmpl.AuditDisplayCapUnseen(text, cards)...)
	return violations, notes, ""
}

// spillViolations is the INV-1 spill rule for one resolved render: the text-level ceiling (any
// `--n-cpu-moe N` in the rendered config above the tier's `n_cpu_moe_max`). The thing text cannot
// show, a tier that names the partial placement with no N, used to be checked here after
// moePlacement had rendered it as the every-expert form; moeDefect refuses it at derive now (0186
// w4), so no render reaches this gate with it.
func spillViolations(res renderResult) []servingtmpl.Violation {
	return servingtmpl.AuditSpill(res.Config, res.Profile.NCPUMoEMax)
}

// seatIDs is the set of seat ids in a list, for the layer resolution's "which seats does
// this box run" question.
func seatIDs(seats []*vllmseat.Spec) map[string]bool {
	out := map[string]bool{}
	for _, s := range seats {
		if s != nil {
			out[s.ID] = true
		}
	}
	return out
}

// runAuditYAML is the session-start half of the serving-config gate (H-01 /
// H-02): the same checker `install render` refuses on, over LIVE files. One
// line per violation, exit 1 when any file breaks a rule, so a start audit
// that pipes it cannot read a broken box as compliant.
//
// --against-render adds the K-02 half: every file is ALSO checked against what
// THIS binary's seeds would render today, and reported as exactly one of
// MATCH / STALE(<keys>) / UNSTAMPED / HAND-EDITED. The rule audit alone cannot
// see staleness — a config a tier revision behind breaks no rule, which is how
// ampere-16 served a 32768 window for weeks after register A-39 raised it to
// 131072 while `audit-yaml` reported OK (register K-02).
//
// Exit codes, deliberately asymmetric: a rule violation, a STALE config and a
// HAND-EDITED one exit 1; UNSTAMPED does not. Every config on the fleet today
// predates stamping, so failing on UNSTAMPED would make the session-start audit
// red on every box from the moment this ships — a gate that is always red is a
// gate that gets ignored, and the point of this one is that STALE is rare and
// means something. UNSTAMPED still prints, as a finding.
//
// The every-expert `--cpu-moe` (W4) is refused on a file judged to have a card; the one exemption (the
// cpu backend) is read from the file's own stamp (auditCPUMoEFile). Since 0186 w4 no stamp excuses it,
// not even an off-matrix one, which fails with its own re-render text. A finding a stamp does explain
// prints as a `note:` line and does not fail the audit. A device pin is read against this box's card table
// (A-87, auditPinsFile): an index pin on identical cards and a pin that names no card. --other-box
// says the files belong to another machine and skips those rules, which only make sense for this box.
// The same table read gives the display-cap-unseen note for a file that pins a device or has a proxy: seat
// (servingtmpl.AuditDisplayCapUnseen), naming in it the proxy: seats, the entries pinned onto the display card and
// the unpinned entries: a note, never a violation, and no config is read for it (the cap it states is the default,
// and says so). A file with neither a pin nor a proxy: seat is not read at all, so its unpinned entries are not named.
//
// FLAGS COME BEFORE FILES (`audit-yaml --against-render FILE...`): Go's flag
// package stops parsing at the first non-flag argument.
func runAuditYAML(args []string) error {
	fs := flag.NewFlagSet("audit-yaml", flag.ExitOnError)
	against := fs.Bool("against-render", false, "also re-derive each file from THIS binary's tier seeds and report MATCH / STALE(keys) / UNSTAMPED / HAND-EDITED")
	otherBox := fs.Bool("other-box", false, "the files belong to ANOTHER machine: skip the pin rules and the display-cap-unseen note, which compare a file with THIS box's cards (every other rule still runs)")
	_ = fs.Parse(args)
	files := fs.Args()
	if len(files) == 0 {
		return fmt.Errorf("audit-yaml: at least one file is required")
	}
	bad := 0
	for _, path := range files {
		b, err := os.ReadFile(path)
		if err != nil {
			return fmt.Errorf("audit-yaml: %w", err)
		}
		vs := servingtmpl.Audit(string(b))
		moe, notes := auditCPUMoEFile(string(b))
		vs = append(vs, moe...)
		pins, pinNotes, pinsSkipped := auditPinsFile(string(b), *otherBox)
		vs = append(vs, pins...)
		notes = append(notes, pinNotes...)
		sort.SliceStable(vs, func(i, j int) bool {
			if vs[i].Rule != vs[j].Rule {
				return vs[i].Rule < vs[j].Rule
			}
			return vs[i].Where < vs[j].Where
		})
		doc, _ := servingcfg.ParseSwapYAML(b)
		if len(vs) == 0 {
			if strings.HasPrefix(pinsSkipped, "no card table: pin rules not applied") {
				// The device pins were never compared with a card: say so on the verdict line (the exit status stays 0).
				fmt.Printf("%s: OK (%d models, every entry ttl %d; cards NOT checked: no card table, see the note below)\n", path, len(doc.Models), servingtmpl.TTLRequired)
			} else {
				fmt.Printf("%s: OK (%d models, every entry ttl %d, cards only)\n", path, len(doc.Models), servingtmpl.TTLRequired)
			}
		} else {
			bad++
			fmt.Printf("%s: %d violation(s)\n%s\n", path, len(vs), servingtmpl.Violations(vs))
		}
		// A note is a finding the file's own stamp explains: printed (stdout, like every other note
		// here), never counted.
		for _, n := range notes {
			fmt.Printf("note: %s: %s\n", path, n)
		}
		if pinsSkipped != "" {
			fmt.Printf("note: %s: %s\n", path, pinsSkipped)
		}
		if !*against {
			continue
		}
		rep := provenanceOf(string(b))
		fmt.Println(rep.Line(path))
		if rep.State == servingtmpl.StateStale || rep.State == servingtmpl.StateHandEdited {
			bad++
		}
	}
	if bad > 0 {
		return fmt.Errorf("audit-yaml: %d finding(s) — see the lines above", bad)
	}
	return nil
}

// displayLayerOf finds a tier's display layer: the one that names a display
// device and substitutes rungs onto it. nil — every tier but the composite one
// — renders the template's display fences away entirely.
func displayLayerOf(layers []config.LayerSpec) *config.LayerSpec {
	for i := range layers {
		if layers[i].DisplayDevice == "" {
			continue
		}
		for _, s := range layers[i].Seats {
			if len(s.ModelMap) > 0 {
				return &layers[i]
			}
		}
	}
	return nil
}

// seatKinds lists the media-seat kinds a tier binds, for the composition check.
func seatKinds(seats []mediaseat.Seat) []string {
	out := make([]string, 0, len(seats))
	for _, s := range seats {
		out = append(out, s.Kind)
	}
	return out
}

// composedCapabilities reduces the tiers a composite claims to be a complete instance
// of to the capabilities that claim has to survive. A composes entry naming a
// tier the table does not define is itself a finding — reported as a composed
// tier with no capabilities would hide it, so it is surfaced as its own row
// with an id the check reports as missing.
func composedCapabilities(profiles map[string]servingProfile, composes []string) []servingtmpl.ComposedTier {
	out := make([]servingtmpl.ComposedTier, 0, len(composes))
	for _, id := range composes {
		p, ok := profiles[id]
		if !ok {
			out = append(out, servingtmpl.ComposedTier{ID: id, VLLMSeatID: "(tier " + id + " is not in the tier table)"})
			continue
		}
		c := servingtmpl.ComposedTier{ID: id, SeatKinds: seatKinds(p.MediaSeats)}
		if p.StrataSeat != nil {
			c.StrataSeatID = p.StrataSeat.ID
			if c.FallbackID == "" {
				c.FallbackID = p.StrataSeat.Fallback
			}
		}
		if p.VLLMSeat != nil {
			c.VLLMSeatID, c.FallbackID = p.VLLMSeat.ID, p.VLLMSeat.Fallback
		}
		out = append(out, c)
	}
	return out
}

// provenanceOf re-derives a stamped config from THIS binary's embedded seeds and
// reports its state. The embedded table is the right source and not --root: the
// question this answers is "would the binary running right now render this file",
// and a checkout on the auditing box is not what installs a node.
func provenanceOf(text string) servingtmpl.Report {
	return provenanceAgainst(embeddedProfiles, text)
}

// provenanceAgainst is provenanceOf against a given tier table: the seam a test uses to age the table (a
// tier that has since withdrawn an input the stamp recorded), which the embedded one cannot do.
func provenanceAgainst(profilesRaw []byte, text string) servingtmpl.Report {
	st, ok := servingtmpl.ParseStamp(text)
	if !ok {
		return servingtmpl.AgainstRender(text, servingtmpl.SpecBasis{}, "")
	}
	stamped, err := st.Basis()
	if err != nil {
		return servingtmpl.AgainstRender(text, servingtmpl.SpecBasis{}, "")
	}
	req, ok := replayRequest(stamped)
	if !ok {
		// Nothing to replay against: report the stamp's own integrity and let
		// AgainstRender call it stale rather than inventing a tier.
		return servingtmpl.AgainstRender(text, servingtmpl.SpecBasis{HarnessVersion: buildinfo.Version}, "")
	}
	res, err := deriveRender(profilesRaw, req)
	if err != nil {
		// The tier is gone from this binary's table, or its template is. Both are
		// real drift; AgainstRender says so from the empty body.
		rep := servingtmpl.AgainstRender(text, servingtmpl.SpecBasis{HarnessVersion: buildinfo.Version, TierID: stamped.TierID}, "")
		var gone notRenderableError
		if rep.State == servingtmpl.StateStale && !errors.As(err, &gone) {
			// The tier and its template are here: this binary REFUSES an input the stamp recorded
			// (a second build its tier no longer permits). Say that, with the refusal, and no key list:
			// nothing was re-derived, so no key was compared and "every key moved" would be false.
			rep.Keys = nil
			rep.Detail = fmt.Sprintf("this binary cannot re-derive tier %s from the recorded inputs: %v", stamped.TierID, err)
		}
		return rep
	}
	return servingtmpl.AgainstRender(text, res.Basis, res.Config)
}

// replayRequest rebuilds the render inputs from a stamp. ok=false when the stamp
// names no tier and no fallback backend: deriveRender would then classify the
// AUDITING machine and compare a config against some other box's tier, which is
// a wrong answer rather than a missing one.
func replayRequest(b servingtmpl.SpecBasis) (renderRequest, bool) {
	req := renderRequest{
		TierID: b.TierID, Fallback: b.Render.FallbackBackend, RAMTier: b.Render.RAMTier,
		GOOS: b.Params.GOOS, LlamaBin: b.Params.LlamaBin, ModelsDir: b.Params.ModelsDir,
		Listen: b.Params.Listen, StartPort: b.Params.StartPort, CtxOverride: b.Render.CtxOverride, KVOverride: b.Render.KVOverride, Home: b.Params.Home, RknpuHome: b.Params.RknpuHome, Threads: b.Params.Threads,
		// The second builds are per-BOX paths too (the CPU family's and the embeddinggemma2 entry's): a
		// replay that dropped one re-rendered the entry or the family on the main build and read STALE for
		// a path the node chose itself, which no re-render by this binary could ever fix.
		AltLlamaBinCPU: b.Params.AltCPULlamaBin, EG2LlamaBin: b.Params.EG2LlamaBin,
		// The card roles are a per-BOX choice (which card runs hot), so a replay re-derives them from the stamp.
		HeavyCard: b.Params.HeavyCard, UtilityCard: b.Params.UtilityCard,
		// The vLLM deployment half is a per-BOX fact (the account, the bound
		// address, where the venv lives), never a seed. Pinned from the stamp so
		// the replay measures seed drift and not "the auditing box is not the
		// node". A change to the tier's own vllm_seat block is still caught —
		// it moves profiles_entry_sha256, which the basis diff names.
		PinnedVLLM:   &pinnedVLLM{Seat: b.Params.VLLMSeat, Runtime: b.Params.VLLMRuntime, Extras: b.Params.ExtraVLLMSeats},
		PinnedStrata: &pinnedStrata{Seat: b.Params.StrataSeat, Runtime: b.Params.StrataRuntime},
		SlotSave:     b.Params.SlotSave,
	}
	if b.Render.FallbackBackend != "" {
		// Off-matrix: the stamped tier id is the human label
		// "(off-matrix: <backend> defaults)", not a key in the table.
		req.TierID = ""
	} else if req.TierID == "" {
		return renderRequest{}, false
	}
	if req.GOOS == "" {
		return renderRequest{}, false
	}
	return req, true
}

// servingConfigReporter builds the /fleet/health provenance reporter for a
// node's rendered serving config (K-02). An empty path returns nil: the health
// fields are then omitted entirely, which is the honest answer for a node that
// was never told which file it serves.
//
// The result is CACHED on the file's (mtime, size). Health is polled every few
// seconds by every delegator on the fleet, and the verdict costs a re-render;
// re-deriving per poll would burn the node's CPU to answer a question whose
// answer only changes when the file does. A file that is replaced with the same
// size in the same mtime tick keeps a stale verdict for that tick, which is a
// price worth paying for a config a human re-renders by hand.
//
// A read error yields an empty state, which omits both fields: a node that
// cannot read its own config must not publish a verdict about it.
func servingConfigReporter(path string) func() (string, string) {
	path = strings.TrimSpace(path)
	if path == "" {
		return nil
	}
	var (
		mu       sync.Mutex
		haveKey  bool
		key      [2]int64 // unix nanos of mtime, size
		cachedID string
		cachedSt string
	)
	return func() (string, string) {
		fi, err := os.Stat(path)
		if err != nil {
			return "", ""
		}
		k := [2]int64{fi.ModTime().UnixNano(), fi.Size()}
		mu.Lock()
		defer mu.Unlock()
		if haveKey && key == k {
			return cachedID, cachedSt
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return "", ""
		}
		rep := provenanceOf(string(b))
		haveKey, key = true, k
		cachedID, cachedSt = rep.SpecSHA256, string(rep.State)
		return cachedID, cachedSt
	}
}

// hasAltBackend reports whether the tier declares b among its alt_backends.
func hasAltBackend(p servingProfile, b string) bool {
	for _, x := range p.AltBackends {
		if x == b {
			return true
		}
	}
	return false
}

// cacheRAMForProfile lets a tier replace the top-level figure for the RAM bands it
// names. A unified-memory tier needs it: there the card's memory is the host's RAM, so
// a seat's weights and the prompt cache draw on one pool, and the top-level figure
// (sized for a box whose weights sit on a card) would let the two together reach the
// owner's working memory. A band the tier does not name keeps the top-level figure.
func cacheRAMForProfile(tier, top map[string]int, ramTier string) int {
	if v := cacheRAMFor(tier, ramTier); v > 0 {
		return v
	}
	return cacheRAMFor(top, ramTier)
}

// cacheRAMFor picks the --cache-ram MiB for a RAM tier from the profiles document.
// An unknown or empty tier, or a missing map, yields 0 so the renderer falls back to
// the llama-server default (8192) instead of switching the prompt cache off.
func cacheRAMFor(byTier map[string]int, ramTier string) int {
	if byTier == nil {
		return 0
	}
	if v, ok := byTier[strings.ToLower(strings.TrimSpace(ramTier))]; ok && v > 0 {
		return v
	}
	return 0
}
