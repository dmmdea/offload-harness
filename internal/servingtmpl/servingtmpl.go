// Package servingtmpl renders a llama-swap serving config from a tier's parameters.
//
// Rendering lived in install.ps1, so a Linux node had no way to produce a serving
// config at all — every Linux deployment hand-wrote one. On the measured 6 GB node
// the first two hand-written topologies each broke the box (an exclusive media group
// returned 502s for a full TTL after any render; the embedder inside the swapping
// tier evicted the chat model on every RAG query), which is what a rendered,
// reviewed template exists to prevent.
//
// Substitution is deliberately dumb — tokens in, values out — with one guard that
// matters: Render REFUSES to emit a config that still contains a token. install.ps1
// carries a comment about exactly that failure ("the fully-tokenized templates would
// otherwise leave __CTX__ etc. in a config"), and a llama-swap that starts with
// `--ctx-size __CTX__` fails in a way that reads like a model problem.
package servingtmpl

import (
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/dmmdea/offload-harness/internal/config"
	"github.com/dmmdea/offload-harness/internal/mediaseat"
	"github.com/dmmdea/offload-harness/internal/strataseat"
	"github.com/dmmdea/offload-harness/internal/vllmseat"
)

// Params are the per-machine values a tier's template needs. Everything here comes
// from the classified tier (ctx/kv/flash/moe), the install layout (bin/models), or
// the box itself (threads) — never from the machine doing the rendering.
type Params struct {
	LlamaBin  string // dir holding llama-server AND its shared objects (LD_LIBRARY_PATH)
	ModelsDir string
	Listen    string // "127.0.0.1:11436"
	// StartPort is the first port llama-swap hands to a model's ${PORT}. 0 says nothing,
	// so llama-swap keeps its own default (5800) and the rendered text is the template's
	// own. Non-zero adds one top-level `startPort:` line after the template is expanded.
	// For a box where 5800 and up are already taken (WSL in mirrored networking shares the
	// Windows loopback ports and hides them from the Windows listener table).
	StartPort int
	Ctx       int
	KVType    string // applied to both K and V; kept symmetric on purpose
	FlashAttn string // "on"/"off"
	MoE26B    string // the flag form the tier chose: -ngl 99 | --n-cpu-moe N (INV-1; the cpu backend's `--cpu-moe` is inert)
	Threads   int
	// CacheRAMMiB is llama-server's host-RAM prompt cache (--cache-ram). 0 renders the
	// server default (8192) so an older caller never turns the cache OFF by omission.
	CacheRAMMiB int
	// Include26B false removes the 26B seat entirely — model block, matrix var, and
	// set membership. A set naming a var that does not exist, or a var naming a model
	// that does not exist, is a config llama-swap rejects at startup, so dropping one
	// without the others bricks the service. The 26B *-agent entry (same weights,
	// reasoning on) rides this same gate: it exists whenever the 26B exists.
	Include26B bool
	// IncludeQ38 gates the Qwen3.8-27B coder/agent entry the same way Include26B
	// gates the 26B: false removes the model block, its matrix var, and its set
	// membership (the __Q38_ALT__/__Q38_AND__ tokens render empty). It comes from
	// the tier's include_qwen38 field and defaults to false — mirrors include_26b.
	IncludeQ38 bool
	// IncludeQ354B gates the Qwen3.5-4B AGENT entry exactly as IncludeQ38 gates the
	// 27B: false removes the model block, its matrix var, and its set membership
	// (the __Q354B_ALT__ token renders empty). It comes from the tier's
	// include_qwen35_4b field and defaults to false. This is the SMALL-tier agent
	// seat: 3.5GB of VRAM on a 6GB card, for tiers whose workhorse plans poorly but
	// which have no room for a 27B. A tier may also set IncludeMimo9B alongside this
	// (2026-09-24, the amd-gcn onboarding): the 4B entry then stays rendered as the
	// un-aliased ROLLBACK seat (its own aliases line carries the __Q354B_AGENT_ALIAS__
	// token, which drops its claim on `agent-seat` precisely when IncludeMimo9B is set).
	IncludeQ354B bool
	// IncludeQ359B gates the Qwen3.5-9B AGENT entry exactly as IncludeQ354B gates
	// the 4B: false removes the model block, its matrix var, and its set membership
	// (the __Q359B_ALT__ token renders empty). It comes from the tier's
	// include_qwen35_9b field and defaults to false. This is the 8GB-class agent
	// seat: 6.3 GiB of VRAM at 16K (6.5 GiB at 32K — Gated-DeltaNet hybrid KV), for
	// tiers with room the 6GB class does not have. Mutually exclusive with
	// IncludeQ354B: both entries claim the `agent-seat` alias, so a tier enabling
	// both would render a config llama-swap rejects — validate() refuses it by name.
	IncludeQ359B bool
	// IncludeMimo9B gates the mimo-9b-agent entry exactly as IncludeQ359B gates the
	// Qwen3.5-9B one: false removes the model block, its matrix var and its set
	// membership (the __MIMO9B_ALT__ token renders empty). It comes from the tier's
	// include_mimo_9b field and defaults to false. It claims the SAME `agent-seat`
	// alias as IncludeQ354B/IncludeQ359B do, so it can never render alongside either
	// of THEM holding that same alias — but neither pairing is a render REFUSAL any
	// more (2026-09-24, the amd-gcn onboarding): both the 4B and the 9B entry stay
	// rendered as un-aliased ROLLBACK seats when mimo-9b-agent is also included, each
	// losing its own claim on `agent-seat` via its own alias token
	// (__Q354B_AGENT_ALIAS__ / __Q359B_AGENT_ALIAS__) precisely when IncludeMimo9B is
	// set, so mimo-9b-agent ends up the sole holder of the shared alias either way.
	IncludeMimo9B bool
	// IncludeQ3827B gates the Qwen3.8-27B AGENT entry (UD-IQ3_S weights + the MTP
	// head embedded in the same GGUF, drafted with --spec-type draft-mtp). False
	// removes the model block, its matrix var and its set membership (the
	// __Q3827B_ALT__ token renders empty). It comes from the tier's
	// include_qwen38_27b field and defaults to false. This is the 16GB-class agent
	// seat: 14,410 MiB at a 49,152 window on the ampere-16 reference card, measured
	// 2026-09-16 (ADR 0047) to beat every smaller candidate 24/24 blind. It does NOT
	// claim the `agent-seat` alias, so it coexists with a rendered 4B/9B fallback
	// entry and the lane is bound explicitly through config_seed.agent_model.
	IncludeQ3827B bool
	// IncludeQ3635B gates the Qwen3.6-35B-A3B RAM-SPILL agent entry (UD-IQ3_XXS weights,
	// the routed experts in host RAM through a literal `--n-cpu-moe 40`, attention, dense
	// layers and the KV cache on the card). False removes the model block, its matrix var
	// and its set membership (the __Q3635B_ALT__ token renders empty). It is the
	// POST-RAM-GATE value: the tier's include_qwen36_35b says the tier may carry the seat,
	// and the caller (install_render.go deriveRender, through spillSeatIncluded) sets this
	// only when the box's RAM tier can hold the spilled experts (`low`, `mid` or `high`; an
	// unspecified tier does not qualify; the ~11.6 GB host RSS was measured on a 32 GB box).
	// A box that cannot hold them therefore renders the tier without the seat. The entry claims the
	// `agent-seat` alias, so the Qwen3.5-4B / 9B entries lose their own claim on it while
	// it renders (the __Q354B_AGENT_ALIAS__ / __Q359B_AGENT_ALIAS__ tokens) and stay as
	// un-aliased rollback seats; pairing it with IncludeMimo9B, which claims the same
	// alias, is refused by validate().
	IncludeQ3635B bool
	// IncludeEG2 gates the embeddinggemma2 entry (EmbeddingGemma-2 Q8_0, with its multimodal
	// projector unless EG2TextOnly, llama.cpp >= b11452) as a MEMORY-STACK member: false removes
	// the model block, its matrix var and its evict_costs row, and the __EG2_AND__ token renders
	// empty. True joins it to the stack's residency set (`emb & rer & eg2`), beside embeddinggemma
	// and bge-reranker-v2-m3: resident among the swappable seats, never swapped by them. It comes
	// from the tier's include_embeddinggemma2 field and defaults to false; no RAM gate (it is
	// VRAM-resident: 1,196 MiB loaded, 1,466 MiB after image embeds on the reference 6 GB node
	// with the projector, 460 MiB loaded and 482 MiB at peak without it).
	// The embeddinggemma (300M) entry renders on every template unless the tier sets
	// OmitEmbed300M: the harness's own embed lane and unknown callers of its aliases keep using it.
	IncludeEG2 bool
	// EG2TextOnly renders the embeddinggemma2 entry WITHOUT its multimodal projector: the one
	// `--mmproj <path>` argument is removed and every other flag stays as measured (the strip is
	// dropEG2Projector, a mirror of the other gated strips). Zero means WITH the projector, the
	// entry as the memory authority runs it, so a caller that never heard of the field renders
	// what it always did. It comes from the tier's embeddinggemma2_projector field being false
	// (a text-only replica: text vectors are identical with and without the projector, cosine
	// 1.0 measured, and a replica never embeds media) and is meaningful only with IncludeEG2.
	EG2TextOnly bool
	// EG2LlamaBin, when set and different from LlamaBin, is the directory of the llama.cpp build
	// that serves ONLY the embeddinggemma2 entry (retargetEG2Bin): its cmd path moves to that build,
	// and on a template with a loader macro (`ld:`) its env swaps `${ld}` for a macro of its own.
	// Every other entry keeps LlamaBin. It exists for a node whose main build cannot load the
	// entry's architecture (llama.cpp below b11452) but must keep that build for its other seats.
	// Empty is the common case and renders byte-identically to a build with no support for it
	// (TestEG2BinUnsetRendersTheBytes0175Rendered). Meaningful only with IncludeEG2: set without it,
	// Render refuses.
	EG2LlamaBin string

	// Seats are the tier's alias-backed media seats (vision / STT). Empty is the
	// common case and MUST render byte-identically to a build that had no seat
	// support at all — TestNoSeatsChangesNothing holds that line.
	Seats []mediaseat.Seat
	// Home is the install root substituted for __OFFLOAD_HOME__ in seat paths, and
	// GOOS is the TARGET platform (never the rendering one) selecting the executable
	// suffix. Both matter only when Seats is non-empty.
	Home string
	GOOS string
	// SlotSave is the caller's verdict that the llama.cpp build this render points at is at or above the
	// kvslot floor in setup/floors.json (a build that keeps a hybrid model's context checkpoints across a
	// slot save/restore, upstream #26004). The renderer cannot read a build, so the caller decides and the
	// decision is hashed with the rest; false (every older caller, an unreadable build) renders no flag.
	SlotSave bool
	// RknpuHome is the rknpu accelerator's home, substituted for __RKNPU_HOME__ in seat
	// paths (an rkllm seat's default launcher lives there). Empty falls back to
	// <Home>/rknpu, the layout `install seed` uses when no RKNPU_HOME says otherwise.
	RknpuHome string

	// DisplayLayer is the tier's display layer (ADR 0052) when it declares one:
	// the dormant rungs pinned to the display card. nil — the common case, and
	// every tier but the composite one — renders the template's display fences
	// away entirely, so the output is byte-identical to a build with no display
	// support (TestDisplayTwinsRenderOnlyForATierThatDeclaresADisplayLayer).
	DisplayLayer *config.LayerSpec
	// GPUEnv is added to EVERY model's env list, appended after whatever the template
	// already declares. It comes from the tier's `gpu_env`, not from a name match: the
	// Blackwell tiers need CUDA_VISIBLE_DEVICES pinned (a hybrid-graphics trap where
	// the default can resolve to -1) and CUDA_MODULE_LOADING=LAZY (llama.cpp #22696).
	// This lived in install.ps1 as an `if ($profileId -match '^blackwell-')` branch,
	// so a Linux install of the same tier silently did not get it.
	GPUEnv []string
	// Backend is the tier's serving backend (cuda|vulkan|rk3588|cpu|…). A vision seat
	// renders GPU flags (-ngl, --flash-attn) UNLESS this is "cpu", where the template's
	// own chat models carry neither and a GPU-less build would only ignore them. rk3588
	// serves from the NPU (RKLLM seats): its template has no llama.cpp entry, and the GPU
	// gets none until llama.cpp runs clean on its Mali.
	Backend string
	// AltCPULlamaBin, when set, is the directory of a CPU llama-server build and asks
	// for the CPU seat family (altcpu.go): the tier's chat weights as `<id>-cpu`
	// entries beside the GPU seats, joined to the interactive set. Empty = the plain
	// tier, byte-identical to a render without this field. Refused on a cpu tier.
	AltCPULlamaBin string

	// DisableCUDAGraphs emits GGML_CUDA_DISABLE_GRAPHS=1 on the 26B seats.
	//
	// FALSE IS THE DEFAULT AND IT IS THE MEASURED ONE. On the reference sm_120 box
	// (2026-09-05, b10720, 3 fresh-serve reps, temp 0, exact-string gate) turning CUDA
	// graphs back ON took the 26B seats from 41.4 -> 58.0 t/s and 39.0 -> 58.8 t/s with
	// prefill unchanged and OUTPUT IDENTICAL. The flag was baked into the win-cuda and
	// win-cuda-resident templates, so five Blackwell tiers shipped a ~40% generation
	// loss for no recorded reason.
	//
	// It cannot just be deleted: win-cuda also renders the ampere-* and volta-16 tiers,
	// where graphs-on has never been measured. So the tiers that have not been measured
	// set this true and keep today's behaviour; every Blackwell tier gets the win.
	DisableCUDAGraphs bool

	// VLLMSeat is the tier's persistent vLLM agent seat (ADR 0035), rendered as a
	// RESIDENT matrix member whose cmd/cmdStop drive a systemd unit. nil is the common
	// case and MUST render byte-identically to a build with no vLLM support at all —
	// TestNoVLLMSeatChangesNothing holds that line.
	//
	// The caller decides whether to set it: internal/vllmseat.Detect reports whether
	// the box actually has the hand-built venv and the model snapshot, and a box
	// without them renders the tier's llama.cpp fallback seat instead. Rendering a
	// unit that points at a venv nobody built is worse than the fallback.
	VLLMSeat *vllmseat.Spec
	// ExtraVLLMSeats are the tier's further vLLM seats (profiles.json `extra_vllm_seats`)
	// this box can run: on-demand seats beside VLLMSeat on the SAME card, never the agent
	// lane. Empty is the common case and MUST render byte-identically to a build with no
	// support for them (TestNoExtraVLLMSeatsChangesNothing).
	//
	// Every vLLM seat of a tier is rendered as an ALTERNATIVE of the others inside the
	// residents set (`emb & rer & (vagt | vagt2)`): each is sized with util 0.90 of the
	// card, so two of them can never be loaded together, and a matrix that called the
	// pair a valid combination would have llama-swap load the second beside the first.
	// Each extra seat's entry names wrappers after its own unit (vllmseat.Spec.ExtraEntry).
	// The caller decides which seats to set with the same prerequisite detection it uses
	// for VLLMSeat: an extra seat whose weights are absent is not rendered.
	ExtraVLLMSeats []*vllmseat.Spec
	// VLLMRuntime carries the two per-BOX values the tier cannot know: the account
	// llama-swap runs as, and the literal address the engine binds. It is required whenever
	// any vLLM seat is set (the lane seat or an extra one): Render refuses an incomplete one,
	// because an entry rendered from it names no seat directory and no address.
	VLLMRuntime vllmseat.Runtime

	// StrataSeat is the tier's Strata inference seat (Niko1221/Strata), rendered
	// as a RESIDENT matrix member alongside (or as an alternative to) VLLMSeat.
	// nil renders byte-identically to a build with no Strata support.
	StrataSeat    *strataseat.Spec
	StrataRuntime strataseat.Runtime

	// OmitE4B removes the offload-e4b workhorse entry: its model block, its matrix var
	// and its set membership (the __E4B_LEAD__ / __E4B_AND__ tokens render empty). It is
	// the INVERTED-polarity gate of the include_* family: false (absent) renders every
	// template exactly as before, so no existing tier moves. It comes from the tier's
	// omit_e4b field and exists for a card the E4B cannot load at all (the 3 GB band:
	// 3,100 MiB at 16K on the reference 6 GB node, measured 2026-07-26), where the
	// tier's resident_tier is gemma4-e2b. Refused with AltCPULlamaBin (the CPU seat
	// family mirrors the workhorse) and on a template that carries neither token.
	OmitE4B bool
	// OmitEmbed300M removes the embeddinggemma (300M) entry from the render: its model block, its
	// matrix var, its evict_costs row and its membership in the residents set; its generic
	// aliases (text-embedding, local-embed) move to the embeddinggemma2 entry, so a caller of
	// them still gets an embedder. INVERTED polarity like OmitE4B: false (absent) renders every
	// template as before. It comes from the tier's omit_embeddinggemma field and exists for a
	// card the whole support tier does not fit beside its heavy seats: on the 6 GB reference box
	// the 300M (464 MiB), the reranker and embeddinggemma2 (1,216 MiB with its projector) held
	// together left neither heavy seat able to load (cudaMalloc out of memory), and removing the
	// 300M freed 4,283 MiB beside the rest. Nothing there used it: the memory stack embeds with
	// embeddinggemma2 and the kNN pre-filter is off by default. Requires IncludeEG2 (the
	// embedder the aliases move to) and a template whose residents set names `emb`.
	OmitEmbed300M bool

	// HeavyCard and UtilityCard name the physical card each ROLE of a two-card pinned template
	// (llama-swap.linux-cuda-pair.yaml) runs on: a CUDA index ("0") or a "GPU-<uuid>" the pin
	// rule can read by identity. The HEAVY card carries the 27B agent and vision seats; the
	// UTILITY card carries the memory stack, the cascade, STT and the forecaster, beside it.
	// Empty means the template default (heavy 0, utility 1); when only one is given and it is
	// a numeric index, the other is the opposite index (PairCards). They exist so a box whose
	// card 0 runs hot renders heavy 1 / utility 0 without post-processing the yaml. Meaningful
	// only on a template that carries the __HEAVY_CARD__ / __UTILITY_CARD__ tokens: set against
	// one that does not, Render refuses. Omitted from the stamp when empty, so every other
	// tier keeps the spec hash it had.
	HeavyCard   string
	UtilityCard string
}

// seatAnchors is the TEMPLATE's own declaration of which residency roles it can
// place, plus the env macro its llama-backed seats carry. It lives in the template
// because the matrix set layout and the loader-path macro are per-template facts —
// the Linux template's `ld` macro has no Windows equivalent, which is why that file
// could not be a translation of the others. The __SEATS_<ROLE>__ markers in the set
// expressions say WHERE; this directive says WHICH roles are accepted at all.
//
// A template with no directive renders no seats and says so by name. That is the
// point: a tier declaring seats against a template that cannot place them is the
// silent-capability-loss failure this whole workstream exists to end, so it is a
// refusal, never a quiet omission.
type seatAnchors struct {
	roles map[string]bool // residency roles this template can place
	env   string          // env macro for llama-backed seats, e.g. "${ld}"
	// (0.115.16) The former `ttl=none` directive — "a resident template gives its
	// seats no ttl" — is gone: the operator rule of 2026-09-08/10 is ttl 300 on
	// every entry of every engine on every tier, resident is a ROLE not
	// permanence (0.115.7), and the H-01 gate found blackwell-72's rendered
	// vision and STT seats with no ttl the first time it ran. A `ttl=` token in
	// the directive is now ignored.
}

var anchorRe = regexp.MustCompile(`(?m)^#\s*offload-seats:\s*(.+)$`)

func parseAnchors(tmpl string) (seatAnchors, error) {
	all := anchorRe.FindAllStringSubmatch(tmpl, -1)
	if len(all) == 0 {
		return seatAnchors{}, errNoAnchors
	}
	// Two directives means two answers to "where does a seat go", and first-match
	// would silently pick one. A template author editing this must see the conflict.
	if len(all) > 1 {
		return seatAnchors{}, fmt.Errorf("this template carries %d `# offload-seats:` directives; "+
			"exactly one may declare where seats go", len(all))
	}
	a := seatAnchors{roles: map[string]bool{}}
	for _, f := range strings.Fields(all[0][1]) {
		if k, v, ok := strings.Cut(f, "="); ok {
			switch k {
			case "env":
				a.env = v
			case "ttl":
				// ignored since 0.115.16 — every seat gets ttl 300 (INV-2)
			}
			continue
		}
		a.roles[f] = true // a bare word is a residency role this template can place
	}
	return a, nil
}

// errNoAnchors means the template declares no seat placement at all — a distinct
// case from a malformed directive, and the one that gets the actionable message.
var errNoAnchors = fmt.Errorf("no `# offload-seats:` directive")

// SupportsSeats reports whether a serving template can place tier-declared media
// seats. `install seed` asks BEFORE writing a config, so a target that cannot
// serve a seat never gets the binding for it written either — the two halves of
// an install refuse together or not at all.
func SupportsSeats(tmpl string) bool {
	_, err := parseAnchors(tmpl)
	return err == nil
}

var tokenRe = regexp.MustCompile(`__[A-Z0-9_]+__`)

// Render substitutes p into tmpl and returns the serving config.
func Render(tmpl string, p Params) (string, error) {
	if err := p.validate(); err != nil {
		return "", err
	}
	out := tmpl
	if !p.Include26B {
		var err error
		if out, err = drop26B(out); err != nil {
			return "", err
		}
	}
	if !p.IncludeQ38 {
		var err error
		if out, err = dropQ38(out); err != nil {
			return "", err
		}
	}
	if !p.IncludeQ354B {
		var err error
		if out, err = dropQ354B(out); err != nil {
			return "", err
		}
	}
	if !p.IncludeQ359B {
		var err error
		if out, err = dropQ359B(out); err != nil {
			return "", err
		}
	}
	if !p.IncludeMimo9B {
		var err error
		if out, err = dropMimo9B(out); err != nil {
			return "", err
		}
	}
	if !p.IncludeQ3827B {
		var err error
		if out, err = dropQ3827B(out); err != nil {
			return "", err
		}
	}
	if !p.IncludeQ3635B {
		var err error
		if out, err = dropQ3635B(out); err != nil {
			return "", err
		}
	}
	if p.OmitE4B {
		var err error
		if out, err = dropE4B(out); err != nil {
			return "", err
		}
	}
	if !p.IncludeEG2 {
		var err error
		if out, err = dropEG2(out); err != nil {
			return "", err
		}
	} else if p.EG2TextOnly {
		var err error
		if out, err = dropEG2Projector(out); err != nil {
			return "", err
		}
	}
	// The entry's own llama.cpp build, when it differs from the node's main one. After the projector strip
	// (both rewrite the same entry, and the strip's exact-count check reads the template's own text) and
	// before the seats and the substitution pass, which would otherwise resolve its token to the main build.
	if p.IncludeEG2 {
		if own := p.eg2OwnBin(); own != "" {
			var err error
			if out, err = retargetEG2Bin(out, own); err != nil {
				return "", err
			}
		}
	}
	// The 300M embedder leaves AFTER the embeddinggemma2 edits (the alias hand-over rewrites that
	// entry's head, and the projector strip and the build retarget read its body as the template
	// wrote it) and BEFORE substitution (the set it leaves is written with tokens).
	if p.OmitEmbed300M {
		var err error
		if out, err = dropEmbed300M(out); err != nil {
			return "", err
		}
	}
	// Seats go in AFTER the 26B removal and BEFORE substitution: after, so a seat
	// whose text happens to mention the 26B can never trip drop26B's post-check;
	// before, so seat blocks are written in the same token vocabulary as the rest
	// of the template and are resolved by the one substitution pass below.
	out, seatFrag, err := insertSeats(out, p)
	if err != nil {
		return "", err
	}
	// The CPU seat family (a dual-route node) goes in after the media seats, in the
	// same token vocabulary, and joins the swappable fragment so the one substitution
	// pass below places it in the interactive set beside them.
	if p.AltCPULlamaBin != "" {
		var frag string
		if out, frag, err = insertAltCPUSeats(out, p); err != nil {
			return "", err
		}
		seatFrag[roleSwappable] += frag
	}
	// The display layer's fences resolve AFTER the seats, because the display
	// set names the agent seat(s) by the matrix var(s) just allocated, and
	// BEFORE the substitution pass below.
	var agentSeatIDs []string
	if p.StrataSeat != nil {
		agentSeatIDs = append(agentSeatIDs, p.StrataSeat.ID)
	}
	if p.VLLMSeat != nil {
		agentSeatIDs = append(agentSeatIDs, p.VLLMSeat.ID)
	}
	if out, err = renderDisplayLayer(out, p.DisplayLayer, agentSeatIDs); err != nil {
		return "", err
	}
	// The 26B seats' graphs flag. Substituted before injectGPUEnv so a tier gpu_env
	// still merges into the same env line when the flag IS set; when it is not, the
	// line renders as `env: []` and is removed so the output matches a template that
	// never carried it.
	if p.DisableCUDAGraphs {
		out = strings.ReplaceAll(out, graphsToken, "GGML_CUDA_DISABLE_GRAPHS=1")
	} else {
		// The token may share its list with other entries (linux-cuda: `[__M26_GRAPHS__,
		// "${ld}"]`, the loader-path macro every Linux seat needs). Drop the token WITH
		// its separator so the list stays valid YAML; a list that held only the token
		// renders `env: []` and is removed below. Until 0.115.3 the Linux template
		// hard-coded the flag on both 26B seats, so a tier that measured graphs as a
		// win (`disable_cuda_graphs: false`) still rendered them off on Linux.
		out = strings.ReplaceAll(out, graphsToken+", ", "")
		out = strings.ReplaceAll(out, ", "+graphsToken, "")
		out = strings.ReplaceAll(out, graphsToken, "")
		out = emptyEnvLine.ReplaceAllString(out, "")
	}

	// GPU env lands AFTER seats so a tier's own media seats are pinned to the same
	// device as everything else — the PowerShell version applied it to every model
	// block in the map, and a seat is a model block.
	if len(p.GPUEnv) > 0 {
		out = injectGPUEnv(out, p.GPUEnv)
	}
	// The 26B's set membership is a token rather than surgery on an expression: the
	// operator differs per template (an alternative in a swapping set, a conjunction
	// in an all-resident one) and only the template knows which it means.
	m26alt, m26and := "", ""
	if p.Include26B {
		m26alt, m26and = " | m26", " & m26"
		// A template that declares the 26B *-agent entry (same weights, reasoning on)
		// joins it as an ALTERNATIVE to the cascade seat: one of the two at a time in
		// a swapping set, and an alternation inside the conjunction on a resident one
		// — double-loading the same weights is never a valid combination. Detected
		// from the template (post-drop) so the agent rides the 26B's own gate rather
		// than growing a second one.
		if definesModel(out, agentModel26B) {
			m26alt, m26and = " | m26 | a26", " & (m26 | a26)"
		}
	}
	// The Qwen3.8 membership mirrors the 26B's token pair, gated by IncludeQ38.
	q38alt, q38and := "", ""
	if p.IncludeQ38 {
		// A template without the entry would still "render": the __Q38_*__ tokens
		// expand to nothing on a template that never carried them, so the seat the
		// tier asked for — and whose weights the installer just downloaded — simply
		// does not exist in the output. That is the silent-capability-loss failure
		// the seats refusal exists to end, so this is a refusal by name too, never
		// a quiet omission.
		if !definesModel(out, modelQ38) {
			return "", fmt.Errorf("this tier sets include_qwen38 but the target serving template defines no "+
				"`%s` model entry, so there is nothing to include. Rendering anyway would emit a config without "+
				"the coder/agent seat while the installer still downloads its weights — add the %s entry (and "+
				"its matrix var + __Q38_*__ set membership) to the template, or drop include_qwen38 from the tier",
				modelQ38, modelQ38)
		}
		q38alt, q38and = " | q38", " & q38"
	}
	// The Qwen3.5-4B agent membership mirrors the Q38 token pair, gated by
	// IncludeQ354B. Same refusal-by-name rule: a tier that asked for the seat (and
	// whose installer just downloaded its weights) must never render a config
	// silently missing it.
	// Only the _ALT_ half exists here. Its _AND_ sibling was substituted but
	// consumed by NO template, unlike __M26_AND__ (2) and __Q38_AND__ (1) which
	// are live — the small-tier agent seat is never a member of an interactive
	// "&" group, so there was nothing for it to render into. Dead substitution
	// removed 2026-08-19 (0.72.0 review finding I-3). Two guards live in
	// q354b_deadtoken_test.go — TestRenderCarriesNoQ354BAndSubstitution keeps the
	// dead token from creeping back by symmetry with its siblings, and
	// TestGateTokenSubstitutionsActuallySubstitute pins that the LIVE siblings
	// still expand, so the removal is never over-applied to them.
	q354balt := ""
	if p.IncludeQ354B {
		if !definesModel(out, modelQ354B) {
			return "", fmt.Errorf("this tier sets include_qwen35_4b but the target serving template defines no "+
				"`%s` model entry, so there is nothing to include. Rendering anyway would emit a config without "+
				"the agent seat while the installer still downloads its weights — add the %s entry (and "+
				"its matrix var + __Q354B_*__ set membership) to the template, or drop include_qwen35_4b from the tier",
				modelQ354B, modelQ354B)
		}
		q354balt = " | q354"
	}
	// The Qwen3.5-9B membership mirrors Q354B exactly (only the _ALT_ half exists,
	// for the same never-in-an-"&"-group reason). Same refusal-by-name rule.
	q359balt := ""
	if p.IncludeQ359B {
		if !definesModel(out, modelQ359B) {
			return "", fmt.Errorf("this tier sets include_qwen35_9b but the target serving template defines no "+
				"`%s` model entry, so there is nothing to include. Rendering anyway would emit a config without "+
				"the agent seat while the installer still downloads its weights — add the %s entry (and "+
				"its matrix var + __Q359B_*__ set membership) to the template, or drop include_qwen35_9b from the tier",
				modelQ359B, modelQ359B)
		}
		q359balt = " | q359"
	}
	// mimo-9b-agent's membership mirrors Q359B exactly (only the _ALT_ half exists).
	// Same refusal-by-name rule.
	mimo9balt := ""
	if p.IncludeMimo9B {
		if !definesModel(out, modelMimo9B) {
			return "", fmt.Errorf("this tier sets include_mimo_9b but the target serving template defines no "+
				"`%s` model entry, so there is nothing to include. Rendering anyway would emit a config without "+
				"the agent seat while the installer still downloads its weights — add the %s entry (and "+
				"its matrix var + __MIMO9B_ALT__ set membership) to the template, or drop include_mimo_9b from the tier",
				modelMimo9B, modelMimo9B)
		}
		mimo9balt = " | mimo9"
	}
	// qwen3.5-9b-agent's OWN `agent-seat` alias is dropped when mimo-9b-agent ALSO
	// renders: the two would otherwise both claim it, the exact duplicate-alias shape
	// validate() refuses for the 4B+9B pair. Unlike that pair, mimo+9B render TOGETHER
	// by design — mimo holds the alias, qwen3.5-9b-agent stays the un-aliased rollback.
	// Computed unconditionally: a template whose qwen3.5-9b-agent block was already
	// dropped above (IncludeQ359B false) carries no __Q359B_AGENT_ALIAS__ occurrence
	// left to substitute, so this is a harmless no-op there.
	q359bAgentAlias := ", agent-seat"
	if p.IncludeMimo9B || p.IncludeQ3635B {
		q359bAgentAlias = ""
	}
	// qwen3.5-4b-agent's OWN `agent-seat` alias mirrors q359bAgentAlias exactly
	// (2026-09-24, the amd-gcn onboarding): mimo-9b-agent and qwen3.5-4b-agent render
	// TOGETHER — the 4B entry is the tier's declared ROLLBACK seat, kept in the config
	// so an operator can switch config_seed.agent_model back to it without a re-render
	// — and it loses its claim on the shared alias to mimo-9b-agent the same way
	// qwen3.5-9b-agent does. Computed unconditionally, same harmless-no-op rule.
	// The Qwen3.6-35B-A3B spill seat hands the alias off the same way: it is the seat the
	// lane binds when the box can hold it, and the 4B/9B entry stays rendered as the
	// opt-in un-aliased rollback (the post-RAM-gate IncludeQ3635B is false on a `min` box,
	// where the small entry keeps `agent-seat` as the tier's only agent seat).
	q354bAgentAlias := ", agent-seat"
	if p.IncludeMimo9B || p.IncludeQ3635B {
		q354bAgentAlias = ""
	}
	// The Qwen3.8-27B agent membership mirrors Q359B exactly. Same refusal-by-name rule.
	q3827balt := ""
	if p.IncludeQ3827B {
		if !definesModel(out, modelQ3827B) {
			return "", fmt.Errorf("this tier sets include_qwen38_27b but the target serving template defines no "+
				"`%s` model entry, so there is nothing to include. Rendering anyway would emit a config without "+
				"the agent seat while the installer still downloads its weights — add the %s entry (and "+
				"its matrix var + __Q3827B_ALT__ set membership) to the template, or drop include_qwen38_27b from the tier",
				modelQ3827B, modelQ3827B)
		}
		q3827balt = " | q3827"
	}
	// The Qwen3.6-35B-A3B spill seat's membership mirrors Q3827B exactly (only the _ALT_
	// half exists: it is one more heavy alternative in the swapping set, never a member of
	// an "&" group, so the heavy seats still never share the card). Same refusal-by-name.
	q3635balt := ""
	if p.IncludeQ3635B {
		if !definesModel(out, modelQ3635B) {
			return "", fmt.Errorf("this tier sets include_qwen36_35b but the target serving template defines no "+
				"`%s` model entry, so there is nothing to include. Rendering anyway would emit a config without "+
				"the agent seat while the installer still downloads its weights — add the %s entry (and "+
				"its matrix var + __Q3635B_ALT__ set membership) to the template, or drop include_qwen36_35b from the tier",
				modelQ3635B, modelQ3635B)
		}
		q3635balt = " | q36"
	}
	// The memory stack's second embedder joins the residents set as a CONJUNCTION member (` & eg2`),
	// the operator every template's stack set already uses for emb and rer. Same refusal-by-name rule
	// as every gated entry: a tier that asked for it against a template with no entry must not render
	// a config silently without it while the installer downloads its weights.
	eg2and := ""
	if p.IncludeEG2 {
		if !definesModel(out, modelEG2) {
			return "", fmt.Errorf("this tier sets include_embeddinggemma2 but the target serving template defines no "+
				"`%s` model entry, so there is nothing to include. Rendering anyway would emit a config without "+
				"the second memory-stack embedder while the installer still downloads its weights — add the %s entry (and "+
				"its matrix var + __EG2_AND__ residency membership) to the template, or drop include_embeddinggemma2 from the tier",
				modelEG2, modelEG2)
		}
		eg2and = " & eg2"
	}
	// The workhorse's set membership: `e4b | ` opening a swappable alternation and
	// ` & e4b` inside a residents conjunction. Both render their literal unless the tier
	// omits the E4B, in which case a template that carries neither token would keep a
	// bare `e4b` var the drop above removed, a config llama-swap rejects at startup:
	// refuse by name instead.
	e4bLead, e4bAnd := "e4b | ", " & e4b"
	if p.OmitE4B {
		if !strings.Contains(out, "__E4B_LEAD__") && !strings.Contains(out, "__E4B_AND__") {
			return "", fmt.Errorf("this tier sets omit_e4b but the target serving template carries no " +
				"__E4B_LEAD__ / __E4B_AND__ set token, so the `e4b` var it removes would stay referenced in a set " +
				"(a config llama-swap rejects at startup) — tokenize the template's e4b set membership, or drop omit_e4b from the tier")
		}
		e4bLead, e4bAnd = "", ""
	}
	// The two-card roles. Resolved on every render so a set value against a template with no
	// token is refused by name (a flag that silently did nothing would leave a hot card in
	// service), and an invalid pair is refused before any token expands.
	heavyCard, utilityCard, err := PairCards(p.HeavyCard, p.UtilityCard)
	if err != nil {
		return "", err
	}
	if (p.HeavyCard != "" || p.UtilityCard != "") && !strings.Contains(out, tokenHeavyCard) && !strings.Contains(out, tokenUtilityCard) {
		return "", fmt.Errorf("heavy/utility card set (%q/%q) but the target serving template pins no card roles "+
			"(it carries neither %s nor %s): only a two-card pinned template takes them", p.HeavyCard, p.UtilityCard, tokenHeavyCard, tokenUtilityCard)
	}
	// Apply token replacements in deterministic sorted key order.
	repls := map[string]string{
		"__E4B_LEAD__":             e4bLead,
		"__E4B_AND__":              e4bAnd,
		"__EG2_AND__":              eg2and,
		"__M26_ALT__":              m26alt,
		"__M26_AND__":              m26and,
		"__Q38_ALT__":              q38alt,
		"__Q38_AND__":              q38and,
		"__Q354B_ALT__":            q354balt,
		"__Q354B_AGENT_ALIAS__":    q354bAgentAlias,
		"__Q359B_ALT__":            q359balt,
		"__Q359B_AGENT_ALIAS__":    q359bAgentAlias,
		"__MIMO9B_ALT__":           mimo9balt,
		"__Q3827B_ALT__":           q3827balt,
		"__Q3635B_ALT__":           q3635balt,
		"__SEATS_SWAPPABLE__":      seatFrag[roleSwappable],
		"__SEATS_RESIDENT__":       seatFrag[roleResident],
		"__SEATS_RESIDENT_NOSTT__": seatFrag[fragResidentNoSTT],
		"__LLAMA_BIN__":            strings.TrimRight(p.LlamaBin, "/"),
		"__MODELS__":               strings.TrimRight(p.ModelsDir, "/"),
		"__LISTEN__":               p.Listen,
		"__CTX__":                  fmt.Sprint(p.Ctx),
		"__KV_K__":                 p.KVType,
		"__KV_V__":                 p.KVType,
		"__FLASH_ATTN__":           p.FlashAttn,
		"__MOE_26B__":              p.MoE26B,
		"__NTHREADS__":             fmt.Sprint(p.Threads),
		"__CACHE_RAM__":            fmt.Sprint(p.cacheRAMMiB()),
		"__SLOT_SAVE__":            p.slotSaveFlag(),
		tokenHeavyCard:             heavyCard,
		tokenUtilityCard:           utilityCard,
	}
	// Remember tokens that existed in the template before substituting user paths so a
	// legitimate user path containing "__UPPER__" is not misread as an unresolved token.
	userPathTokens := map[string]bool{}
	for _, userVal := range []string{p.LlamaBin, p.AltCPULlamaBin, p.EG2LlamaBin, p.ModelsDir, p.Home, p.RknpuHome} {
		for _, tok := range tokenRe.FindAllString(userVal, -1) {
			if !strings.Contains(tmpl, tok) {
				userPathTokens[tok] = true
			}
		}
	}
	replKeys := make([]string, 0, len(repls))
	for k := range repls {
		replKeys = append(replKeys, k)
	}
	sort.Strings(replKeys)
	for _, from := range replKeys {
		out = strings.ReplaceAll(out, from, repls[from])
	}
	// A set made only of seats (a template with no model of its own, like rk3588's)
	// renders as `" | seat"`: the seat fragment carries its own leading operator because
	// it normally follows a template var. llama-swap rejects an expression that opens on
	// an operator, so drop it.
	out = leadingSetOperator.ReplaceAllString(out, `$1`)
	if out, err = withStartPort(out, p.StartPort); err != nil {
		return "", err
	}
	// A leftover token would start a server with a literal "__CTX__" argument, which
	// fails looking like a model problem. Refuse instead, naming what is unresolved.
	var unresolved []string
	for _, tok := range uniqueTokens(out) {
		if !userPathTokens[tok] {
			unresolved = append(unresolved, tok)
		}
	}
	if len(unresolved) > 0 {
		return "", fmt.Errorf("unresolved template token(s) after rendering: %s", strings.Join(unresolved, ", "))
	}
	// A template may leave every model to the tier's seats (rk3588's does); a render that
	// still serves nothing would start a node that answers no model, so refuse it.
	if !renderedModelKeyRe.MatchString(modelsSection(out)) {
		return "", fmt.Errorf("the rendered config serves no model: this template has none of its own and the tier declared no seat")
	}
	return out, nil
}

// The start port range an operator may ask for: above the privileged ports, below the
// ephemeral range a client picks from.
const (
	minStartPort = 1024
	maxStartPort = 64000
)

var modelsKeyLine = regexp.MustCompile(`(?m)^models:`)

// withStartPort adds the top-level `startPort:` line just above `models:`. It runs on the
// expanded text, so no template file changes and a render that asks for none is untouched.
func withStartPort(out string, port int) (string, error) {
	if port == 0 {
		return out, nil
	}
	loc := modelsKeyLine.FindStringIndex(out)
	if loc == nil {
		return "", fmt.Errorf("start port %d asked for, but the rendered config has no top-level `models:` line to put it above", port)
	}
	return out[:loc[0]] + fmt.Sprintf("startPort: %d\n", port) + out[loc[0]:], nil
}

// servesWithoutLlama is true for a render that starts no llama-server: the rk3588 backend,
// whose template has no llama.cpp entry, with every seat on the NPU. Such a board has no
// llama.cpp build to point at, so the render must not demand one.
func (p Params) servesWithoutLlama() bool {
	if p.Backend != "rk3588" {
		return false
	}
	for _, s := range p.Seats {
		if s.Kind != mediaseat.KindRKLLM {
			return false
		}
	}
	return true
}

// The two-card template's role tokens, and the defaults they take when a render names no card.
const (
	tokenHeavyCard   = "__HEAVY_CARD__"
	tokenUtilityCard = "__UTILITY_CARD__"
	defaultHeavyCard = "0"
	defaultUtilCard  = "1"
)

var (
	cardIndexRe = regexp.MustCompile(`^[0-9]+$`)
	cardUUIDRe  = regexp.MustCompile(`^(GPU|MIG)-[A-Za-z0-9-]+$`)
)

// PairCards resolves the heavy and utility card of a two-card render. Both empty is the template
// default (heavy 0, utility 1). Exactly one given: if it is the index 0 or 1 the other is the
// opposite index; any other single value is refused, because the machine's other card cannot be
// guessed from a UUID. Each value must be a CUDA index or a GPU-/MIG- UUID (it lands inside a
// CUDA_VISIBLE_DEVICES pin), and the two must differ: both roles on one card is the layout this
// tier exists to avoid.
func PairCards(heavy, utility string) (string, string, error) {
	heavy, utility = strings.TrimSpace(heavy), strings.TrimSpace(utility)
	for _, c := range []struct{ flag, v string }{{"heavy card", heavy}, {"utility card", utility}} {
		if c.v != "" && !cardIndexRe.MatchString(c.v) && !cardUUIDRe.MatchString(c.v) {
			return "", "", fmt.Errorf("%s %q is neither a CUDA index nor a GPU-<uuid>", c.flag, c.v)
		}
	}
	other := func(v string) string {
		switch v {
		case "0":
			return "1"
		case "1":
			return "0"
		}
		return ""
	}
	switch {
	case heavy == "" && utility == "":
		heavy, utility = defaultHeavyCard, defaultUtilCard
	case utility == "":
		if utility = other(heavy); utility == "" {
			return "", "", fmt.Errorf("heavy card %q given without a utility card, and only the indices 0 and 1 imply the other card: name both", heavy)
		}
	case heavy == "":
		if heavy = other(utility); heavy == "" {
			return "", "", fmt.Errorf("utility card %q given without a heavy card, and only the indices 0 and 1 imply the other card: name both", utility)
		}
	}
	if heavy == utility {
		return "", "", fmt.Errorf("heavy and utility card are both %q: the two roles must sit on different cards (pin, don't split)", heavy)
	}
	return heavy, utility, nil
}

// validateEG2Bin refuses an own build the render cannot honour: one set for an entry the render does not
// carry (it would be recorded in the stamp and mean nothing), and one whose characters would break the macro
// it lands in, a double-quoted YAML scalar that llama-swap then expands (a quote or a line break ends the
// scalar, a `$` starts a substitution).
func (p Params) validateEG2Bin() error {
	if p.EG2LlamaBin == "" {
		return nil
	}
	if !p.IncludeEG2 {
		return fmt.Errorf("EG2LlamaBin %q is set but this render carries no %s entry (IncludeEG2 is false): "+
			"a build for an entry that does not render would be recorded and mean nothing", p.EG2LlamaBin, modelEG2)
	}
	if strings.ContainsAny(p.EG2LlamaBin, "\"\n\r$") {
		return fmt.Errorf("EG2LlamaBin %q holds a double quote, a line break or a `$`: it lands inside a quoted YAML macro that llama-swap expands", p.EG2LlamaBin)
	}
	return nil
}

func (p Params) validate() error {
	if err := p.validateEG2Bin(); err != nil {
		return err
	}
	var missing []string
	if p.LlamaBin == "" && !p.servesWithoutLlama() {
		missing = append(missing, "llama bin dir")
	}
	if p.ModelsDir == "" {
		missing = append(missing, "models dir")
	}
	if p.Listen == "" {
		missing = append(missing, "listen address")
	}
	if p.StartPort != 0 && (p.StartPort < minStartPort || p.StartPort > maxStartPort) {
		return fmt.Errorf("start port %d is out of range: use 0 (llama-swap's own default, 5800) or %d..%d", p.StartPort, minStartPort, maxStartPort)
	}
	if p.Ctx <= 0 {
		missing = append(missing, "ctx size")
	}
	if p.KVType == "" {
		missing = append(missing, "kv type")
	}
	if p.FlashAttn == "" {
		missing = append(missing, "flash-attn")
	}
	if p.Threads <= 0 {
		missing = append(missing, "threads")
	}
	if p.Include26B && strings.TrimSpace(p.MoE26B) == "" {
		missing = append(missing, "26B MoE placement (the tier includes the 26B but named no placement flag)")
	}
	// One small-tier agent seat per tier: the 4B and 9B entries both claim the
	// `agent-seat` alias, so rendering both produces a duplicate-alias config
	// llama-swap rejects at startup. Refuse at render time, by name.
	if p.IncludeQ354B && p.IncludeQ359B {
		missing = append(missing, "a single agent seat (include_qwen35_4b and include_qwen35_9b are both set, "+
			"but the 4B and 9B entries share the `agent-seat` alias — pick one)")
	}
	// mimo-9b-agent claims the SAME `agent-seat` alias as the 4B, but — UNLIKE the
	// 4B/9B pair above — that is no longer a render refusal (2026-09-24, the amd-gcn
	// onboarding): IncludeMimo9B WITH IncludeQ354B renders BOTH entries, with the 4B
	// kept as the tier's un-aliased ROLLBACK seat. The __Q354B_AGENT_ALIAS__ token
	// (mirroring __Q359B_AGENT_ALIAS__) drops qwen3.5-4b-agent's own claim on the
	// alias so only mimo-9b-agent carries it, avoiding the duplicate.
	// The Qwen3.6-35B-A3B spill seat claims `agent-seat` too and hands it OFF the 4B and
	// 9B entries (the alias tokens), but nothing hands it off mimo-9b-agent, which keeps
	// its own claim: both rendering would be a duplicate alias llama-swap rejects at
	// startup. No tier sets both (mimo is the 8GB class, the spill seat is measured on the
	// 6GB one); refuse the pair by name rather than leave it to the startup failure.
	if p.IncludeQ3635B && p.IncludeMimo9B {
		missing = append(missing, "a single agent seat (include_qwen36_35b and include_mimo_9b are both set, "+
			"but both entries claim the `agent-seat` alias — pick one)")
	}
	if len(p.Seats) > 0 && p.Home == "" && seatsNeedHome(p.Seats, p.RknpuHome) {
		missing = append(missing, "install home (a media seat names a path under "+tokenHome+" or "+tokenRknpuHome+")")
	}
	// The CPU seat family mirrors the workhorse (altCPUSeats) and refuses a template
	// without it; a tier that omits the E4B therefore has no CPU twin to render.
	if p.OmitE4B && p.AltCPULlamaBin != "" {
		missing = append(missing, "a workhorse for the CPU seat family (omit_e4b and --llama-bin-cpu are both set, "+
			"but the CPU family mirrors offload-e4b — drop one)")
	}
	if p.OmitEmbed300M && !p.IncludeEG2 {
		missing = append(missing, "the embeddinggemma2 entry (omit_embeddinggemma removes the 300M embedder and hands its "+
			"aliases to embeddinggemma2, so the tier must also set include_embeddinggemma2 or it would serve no embedder)")
	}
	if len(missing) > 0 {
		return fmt.Errorf("serving template needs: %s", strings.Join(missing, ", "))
	}
	return nil
}

// Tokens a seat path may carry, shared with internal/tierseed so ONE tier-table
// row renders on every machine and OS.
const (
	tokenHome      = "__OFFLOAD_HOME__"
	tokenRknpuHome = "__RKNPU_HOME__"
	tokenExe       = "__EXE__"
	// tokenHarnessBin is the harness binary where each installer lays it down: the
	// Windows installer under <home>/harness, the Linux one under <prefix>/bin (and
	// <prefix> is the install home there). One token, so a forecast row renders on both.
	tokenHarnessBin = "__HARNESS_BIN__"
)

// seatsNeedHome scans exactly the fields seatExpand resolves. Scanning more would
// promise a substitution that never happens. The launcher is the seat's EFFECTIVE bin:
// an rkllm seat that names none runs a default under the install home, and reading the
// raw field would let it reach the token guard and die there as an unresolved token
// instead of as the refusal that names the missing home.
func seatsNeedHome(seats []mediaseat.Seat, rknpuHome string) bool {
	for _, s := range seats {
		if s.Kind == mediaseat.KindForecast {
			return true // its --forecast-dir is always under the install home
		}
		paths := s.EffectiveBin() + s.LibDir
		if strings.Contains(paths, tokenHome) || (rknpuHome == "" && strings.Contains(paths, tokenRknpuHome)) {
			return true
		}
	}
	return false
}

// seatExpand resolves the seat-only tokens against the TARGET machine.
func (p Params) seatExpand(s string) string {
	exe := ""
	if p.GOOS == "windows" {
		exe = ".exe"
	}
	s = strings.ReplaceAll(s, tokenExe, exe)
	home := strings.TrimRight(strings.ReplaceAll(p.Home, `\`, "/"), "/")
	if p.Home != "" {
		bin := home + "/bin/local-offload"
		if p.GOOS == "windows" {
			bin = home + "/harness/local-offload.exe"
		}
		s = strings.ReplaceAll(s, tokenHarnessBin, bin)
		s = strings.ReplaceAll(s, tokenHome, home)
	}
	rknpu := strings.TrimRight(strings.ReplaceAll(p.RknpuHome, `\`, "/"), "/")
	if p.RknpuHome == "" && p.Home != "" {
		rknpu = home + "/rknpu"
	}
	if rknpu != "" {
		s = strings.ReplaceAll(s, tokenRknpuHome, rknpu)
	}
	return s
}

// insertSeats places every declared seat into the models map AND into the matrix —
// a `vars` entry plus the var id joined into the set its residency role marks. All
// of it, always: llama-swap refuses a set naming an unknown var, and a model that
// reaches the models map but no set is one the solver has no combination for.
//
// It returns the per-role var-id fragments the caller substitutes into the set
// expressions, because the operator differs by role: a swappable seat is one more
// ALTERNATIVE in a mutually-exclusive set (`| vis`), while a resident seat is one
// more CO-RESIDENT member (`& vis`). Getting that backwards would either pin a big
// seat in memory forever or make the memory stack evictable.
func insertSeats(tmpl string, p Params) (string, map[string]string, error) {
	frag := map[string]string{roleSwappable: "", roleResident: ""}
	if len(p.Seats) == 0 && p.StrataSeat == nil && p.VLLMSeat == nil && len(p.vllmExtras()) == 0 {
		return tmpl, frag, nil
	}
	anchors, err := parseAnchors(tmpl)
	if err != nil && err != errNoAnchors {
		return "", nil, err
	}
	if err == errNoAnchors {
		var names []string
		for _, s := range p.Seats {
			names = append(names, s.Kind+":"+s.Name)
		}
		return "", nil, fmt.Errorf("this tier declares media seats (%s) but the target serving template carries no "+
			"`# offload-seats:` directive, so there is nowhere to place them. Rendering them into a residency "+
			"topology the template never declared is how a node loses a capability by accident of OS — add the "+
			"directive and the __SEATS_<ROLE>__ markers to the template, or render this tier for a target whose "+
			"template has them", strings.Join(names, ", "))
	}
	out := tmpl
	taken := existingVars(out)
	for _, s := range p.Seats {
		if !anchors.roles[s.Residency] {
			var roles []string
			for r := range anchors.roles {
				roles = append(roles, r)
			}
			sort.Strings(roles)
			return "", nil, fmt.Errorf("seat %q wants residency %q, which this template does not place (it places: %s)",
				s.Name, s.Residency, strings.Join(roles, ", "))
		}
		if definesModel(out, s.Name) {
			return "", nil, fmt.Errorf("seat %q is already defined by the template — a tier may not redeclare a seat "+
				"the template owns", s.Name)
		}
		id, err := seatVarID(s, taken)
		if err != nil {
			return "", nil, err
		}
		taken[id] = true
		block, err := seatBlock(s, p, anchors)
		if err != nil {
			return "", nil, err
		}
		if out, err = appendModel(out, block); err != nil {
			return "", nil, err
		}
		if out, err = addMatrixVar(out, id, s.Name); err != nil {
			return "", nil, err
		}
		frag[s.Residency] += matrixJoin(s.Residency) + id
		// The same resident members without a speech-to-text seat, for a set that must leave STT
		// out (__SEATS_RESIDENT_NOSTT__): a pooled model that fills the utility card cannot stay
		// beside whisper.
		if s.Residency == roleResident && s.Kind != mediaseat.KindSTT {
			frag[fragResidentNoSTT] += matrixJoin(s.Residency) + id
		}
	}
	if p.StrataSeat != nil || p.VLLMSeat != nil || len(p.vllmExtras()) > 0 {
		var err error
		if out, frag, err = insertHeavyAgentSeats(out, p, anchors, taken, frag); err != nil {
			return "", nil, err
		}
	}
	return out, frag, nil
}

// vllmExtras is Params.ExtraVLLMSeats without its nil entries: a caller building the
// list from a detection loop may leave one, and a nil seat renders nothing.
func (p Params) vllmExtras() []*vllmseat.Spec {
	var out []*vllmseat.Spec
	for _, e := range p.ExtraVLLMSeats {
		if e != nil {
			out = append(out, e)
		}
	}
	return out
}

// insertVLLMSeat places the tier's persistent vLLM agent seat as a RESIDENT matrix
// member. Resident, not swappable, and not a legacy `groups: {persistent: true}`
// block: the seat IS the agent lane, so nothing may evict it, and residents appear in
// every set by construction — which is the same guarantee `persistent` was reaching
// for, in the residency system every template in this repo actually uses. (The
// reference deployment's llama-swap uses `groups`; `persistent: true` was separately
// measured FAILING on <node-b>, where it silently degraded the memory stack to
// dense-only, which is why the templates moved to `matrix:`.)
//
// A tier that also declares EXTRA vLLM seats (Params.ExtraVLLMSeats) renders them beside
// the lane seat, and the seats become ALTERNATIVES of one another inside the residents
// set — `emb & rer & (vagt | vagt2)`. Two heavy seats cannot share a card (each is sized
// with util 0.90 of it: the reference 16 GB card holds 13.9 GiB or 11.7 GiB, never both),
// so joining them as co-resident members would make the matrix call the pair a valid
// combination and llama-swap would load the second beside the first. As alternatives they
// stay resident-class — an ordinary chat request never evicts the agent lane — while the
// solver swaps one heavy seat for the other when the other is asked for by name.
func insertHeavyAgentSeats(out string, p Params, anchors seatAnchors, taken map[string]bool, frag map[string]string) (string, map[string]string, error) {
	type seatRef struct {
		spec  vllmseat.Spec
		extra bool
	}
	var vllmSeats []seatRef
	if p.VLLMSeat != nil {
		vllmSeats = append(vllmSeats, seatRef{spec: *p.VLLMSeat})
	}
	for _, e := range p.vllmExtras() {
		vllmSeats = append(vllmSeats, seatRef{spec: *e, extra: true})
	}
	if p.StrataSeat == nil && len(vllmSeats) == 0 {
		return out, frag, nil
	}
	if !anchors.roles[roleResident] {
		var roles []string
		for r := range anchors.roles {
			roles = append(roles, r)
		}
		sort.Strings(roles)
		firstID := ""
		kindLabel := "vllm_seat"
		if p.StrataSeat != nil {
			firstID = p.StrataSeat.ID
			kindLabel = "strata_seat"
		} else {
			firstID = vllmSeats[0].spec.ID
		}
		return "", nil, fmt.Errorf("this tier declares a %s (%s), which must be RESIDENT — nothing may evict "+
			"the agent lane — but the target serving template places only: %s. Rendering it as an alternative would "+
			"let an ordinary chat request unload the agent seat and pay its cold reload",
			kindLabel, firstID, strings.Join(roles, ", "))
	}
	var ids []string
	claimed := map[string]bool{}
	if p.StrataSeat != nil {
		s := *p.StrataSeat
		if err := p.StrataRuntime.Validate(); err != nil {
			return "", nil, fmt.Errorf("strata seat %q cannot be rendered: %w", s.ID, err)
		}
		if definesModel(out, s.ID) {
			return "", nil, fmt.Errorf("strata seat %q is already defined by the template — a tier may not redeclare a seat "+
				"the template owns", s.ID)
		}
		id := "sagt"
		for i := 2; taken[id] && i < 10; i++ {
			id = fmt.Sprintf("sagt%d", i)
		}
		if taken[id] {
			return "", nil, fmt.Errorf("strata seat %q: no free matrix var id", s.ID)
		}
		taken[id] = true
		var err error
		if out, err = appendModel(out, s.Entry(p.StrataRuntime)); err != nil {
			return "", nil, err
		}
		if out, err = addMatrixVar(out, id, s.ID); err != nil {
			return "", nil, err
		}
		out = raiseHealthCheckTimeoutTo(out, s.EffectiveHealthCheckTimeout())
		ids = append(ids, id)
		claimed[strings.ToLower(s.ID)] = true
		for _, a := range s.Aliases {
			claimed[strings.ToLower(strings.TrimSpace(a))] = true
		}
	}
	if len(vllmSeats) > 0 {
		if err := p.VLLMRuntime.Validate(); err != nil {
			return "", nil, fmt.Errorf("vllm seat %q cannot be rendered: %w", vllmSeats[0].spec.ID, err)
		}
		for _, ref := range vllmSeats {
			s := ref.spec
			// When a Strata seat renders alongside a vLLM seat on the same tier,
			// Strata holds any shared alias (e.g. `agent-pool`) and vLLM stays
			// addressable under its canonical id and non-colliding aliases.
			if len(claimed) > 0 && len(s.Aliases) > 0 {
				var kept []string
				for _, a := range s.Aliases {
					if !claimed[strings.ToLower(strings.TrimSpace(a))] {
						kept = append(kept, a)
					}
				}
				s.Aliases = kept
			}
			if definesModel(out, s.ID) {
				return "", nil, fmt.Errorf("vllm seat %q is already defined by the template — a tier may not redeclare a seat "+
					"the template owns", s.ID)
			}
			// llama-swap requires a matrix var key to be alphanumeric and 1-8 characters.
			id := "vagt"
			for i := 2; taken[id] && i < 10; i++ {
				id = fmt.Sprintf("vagt%d", i)
			}
			if taken[id] {
				return "", nil, fmt.Errorf("vllm seat %q: no free matrix var id", s.ID)
			}
			taken[id] = true
			entry := s.Entry(p.VLLMRuntime)
			if ref.extra {
				entry = s.ExtraEntry(p.VLLMRuntime)
			}
			var err error
			if out, err = appendModel(out, entry); err != nil {
				return "", nil, err
			}
			if out, err = addMatrixVar(out, id, s.ID); err != nil {
				return "", nil, err
			}
			out = raiseHealthCheckTimeout(out, s)
			ids = append(ids, id)
		}
	}
	if len(ids) == 1 {
		frag[roleResident] += matrixJoin(roleResident) + ids[0]
		frag[fragResidentNoSTT] += matrixJoin(roleResident) + ids[0]
	} else {
		frag[roleResident] += matrixJoin(roleResident) + "(" + strings.Join(ids, " | ") + ")"
		frag[fragResidentNoSTT] += matrixJoin(roleResident) + "(" + strings.Join(ids, " | ") + ")"
	}
	return out, frag, nil
}

// graphsToken sits INSIDE a list literal so the RAW template stays parseable YAML
// (a bare token line is not, and TestEveryTemplateIsParseableYAML refuses it).
// When graphs are on it renders empty and emptyEnvLine drops the leftover line.
const graphsToken = "__M26_GRAPHS__"

var emptyEnvLine = regexp.MustCompile(`(?m)^[ \t]*env: \[\][ \t]*\n`)

var healthCheckLine = regexp.MustCompile(`(?m)^healthCheckTimeout:[ \t]*(\d+)[ \t]*$`)

// raiseHealthCheckTimeout only ever RAISES: a template that already asks for longer
// than the seat needs knows something this seat does not.
func raiseHealthCheckTimeout(out string, s vllmseat.Spec) string {
	want := s.HealthCheckTimeout
	if want <= 0 {
		want = 480
	}
	return raiseHealthCheckTimeoutTo(out, want)
}

func raiseHealthCheckTimeoutTo(out string, want int) string {
	if want <= 0 {
		return out
	}
	m := healthCheckLine.FindStringSubmatchIndex(out)
	if m == nil {
		return "healthCheckTimeout: " + strconv.Itoa(want) + "\n" + out
	}
	cur, err := strconv.Atoi(out[m[2]:m[3]])
	if err != nil || cur >= want {
		return out
	}
	return out[:m[0]] + "healthCheckTimeout: " + strconv.Itoa(want) + out[m[1]:]
}

// Residency roles, mirrored from internal/mediaseat so the template vocabulary and
// the schema vocabulary cannot drift apart silently.
const (
	roleSwappable = mediaseat.Swappable
	roleResident  = mediaseat.Resident
)

// fragResidentNoSTT keys the resident-seat fragment that omits speech-to-text seats; it is not a
// residency role, only a second view of the resident members.
const fragResidentNoSTT = "resident-nostt"

// matrixJoin is the set operator a role's members are combined with. Swappable
// members are alternatives (one at a time); residents are conjunctions (all at once).
func matrixJoin(role string) string {
	if role == roleResident {
		return " & "
	}
	return " | "
}

// seatVarID derives the matrix var key for a seat. llama-swap REQUIRES a var key to
// be alphanumeric and 1-8 characters (verified against the binary: a key of
// "embeddinggemma" is rejected outright), so the seat's own name — which carries
// hyphens and is usually longer — can never be the key. The kind picks the base id
// (vis, stt, ocr, rkllm, fc, pup), which keeps it stable. It is not unique on its own: a tier
// may declare more than one seat of a kind, because a registered extra (Seat.Extra)
// and a text-only rkllm seat write no binding key. The first seat of a kind takes the
// base id; the second and later ones, in declaration order, take the numbered ids
// below (vis2, vis3, ...). Uniqueness comes from the taken set, not from the kind.
func seatVarID(s mediaseat.Seat, taken map[string]bool) (string, error) {
	base := map[string]string{
		mediaseat.KindVision: "vis", mediaseat.KindSTT: "stt", mediaseat.KindOCR: "ocr", mediaseat.KindRKLLM: "rkllm",
		mediaseat.KindForecast: "fc", mediaseat.KindUpsampler: "pup",
	}[s.Kind]
	if base == "" {
		return "", fmt.Errorf("seat %q: no matrix var id for kind %q", s.Name, s.Kind)
	}
	if !taken[base] {
		return base, nil
	}
	for i := 2; i < 10; i++ {
		if id := fmt.Sprintf("%s%d", base, i); !taken[id] {
			return id, nil
		}
	}
	return "", fmt.Errorf("seat %q: cannot derive a free matrix var id from %q", s.Name, base)
}

var varLineRe = regexp.MustCompile(`(?m)^ {4}([A-Za-z0-9]{1,8}):\s*(\S+)\s*$`)

// varsBounds locates the matrix vars block: the index of the `  vars:` line, and the
// index of the LAST var line under it. Anchoring on the last var line rather than on
// "where the block ends" is deliberate — the templates carry prose comments between
// the vars and the next key, and a comment that happens to contain a colon once made
// the insertion land in the middle of a sentence.
func varsBounds(lines []string) (start, lastVar int) {
	start, lastVar = -1, -1
	for i, l := range lines {
		if start < 0 {
			if strings.TrimRight(l, " ") == "  vars:" {
				start = i
			}
			continue
		}
		if varLineRe.MatchString(l) {
			lastVar = i
			continue
		}
		// Anything at 2-space indent or shallower (and not blank) ends the block.
		if strings.TrimSpace(l) != "" && !strings.HasPrefix(l, "    ") {
			break
		}
	}
	return start, lastVar
}

// existingVars reads the template's matrix var keys so a generated id cannot collide
// with one the template already owns.
func existingVars(tmpl string) map[string]bool {
	lines := strings.Split(tmpl, "\n")
	start, last := varsBounds(lines)
	out := map[string]bool{}
	if start < 0 || last < 0 {
		return out
	}
	for _, l := range lines[start : last+1] {
		if m := varLineRe.FindStringSubmatch(l); m != nil {
			out[m[1]] = true
		}
	}
	return out
}

// addMatrixVar appends one `    <id>: <model>` line after the last existing var.
func addMatrixVar(tmpl, id, model string) (string, error) {
	lines := strings.Split(tmpl, "\n")
	start, last := varsBounds(lines)
	if start < 0 {
		return "", fmt.Errorf("this template declares no `matrix.vars:` block, so seat %q has no var to be named by "+
			"(llama-swap requires every set member to be a declared var)", model)
	}
	at := last
	if at < 0 {
		at = start // an empty vars block: the new var becomes its first entry
	}
	out := make([]string, 0, len(lines)+1)
	out = append(out, lines[:at+1]...)
	out = append(out, "    "+id+": "+model)
	out = append(out, lines[at+1:]...)
	return strings.Join(out, "\n"), nil
}

// seatBlock writes one seat. The command SHAPES here are the measured, running
// ones from the 6 GB reference node — a vision seat carries its own smaller
// window rather than inheriting the chat tier's, and whisper-server takes its own
// loader path because it is a separate self-built binary.
func seatBlock(s mediaseat.Seat, p Params, a seatAnchors) (string, error) {
	env := a.env
	ttl := s.TTL
	if ttl <= 0 {
		ttl = 300
	}
	var b strings.Builder
	fmt.Fprintf(&b, "  %s:\n", s.Name)
	if len(s.Aliases) > 0 {
		fmt.Fprintf(&b, "    aliases: [%s]\n", strings.Join(s.Aliases, ", "))
	}
	switch s.Kind {
	case mediaseat.KindVision, mediaseat.KindOCR:
		var envEntries []string
		if env != "" {
			envEntries = append(envEntries, fmt.Sprintf("%q", env))
		}
		envEntries = append(envEntries, flowItems(s.GPUEnv)...) // per-seat device pin
		if len(envEntries) > 0 {
			fmt.Fprintf(&b, "    env: [%s]\n", strings.Join(envEntries, ", "))
		}
		exe := ""
		if p.GOOS == "windows" {
			exe = ".exe"
		}
		// A VRAM bound, and the reason it is per-seat: the same VLM on a 6 GB and an
		// 8 GB card wants different image budgets.
		bound := ""
		if s.ImageMaxTokens > 0 {
			bound += fmt.Sprintf(" --image-max-tokens %d", s.ImageMaxTokens)
		}
		if s.NoContextShift {
			bound += " --no-context-shift"
		}
		// Keep the CLIP encoder on CPU where the LLM backend degrades it (Vulkan,
		// llama.cpp #20081). The LLM still decodes on the GPU (-ngl 99).
		if s.NoMmprojOffload {
			bound += " --no-mmproj-offload"
		}
		// OCR-class seats (PaddleOCR-VL) ship their own chat template and a vendor-
		// required temperature pin; both render only when declared, so every existing
		// vision seat renders byte-identically.
		if s.ChatTemplate != "" {
			bound += " --chat-template-file __MODELS__/" + s.ChatTemplate
		}
		if s.Temp != nil {
			bound += fmt.Sprintf(" --temp %g", *s.Temp)
		}
		// The rest of a vendor sampler recipe. Qwen3-VL ships 0.7 / 0.8 / 20 and a VLM
		// run off its own sampler is an unmeasured quality change, so a tier that pins
		// one pins all three.
		if s.TopP != nil {
			bound += fmt.Sprintf(" --top-p %g", *s.TopP)
		}
		if s.TopK != nil {
			bound += fmt.Sprintf(" --top-k %d", *s.TopK)
		}
		// The FLOOR an image expands to, where ImageMaxTokens is the ceiling. A large
		// VLM given too few visual tokens answers confidently off a thumbnail.
		if s.ImageMinTokens > 0 {
			bound += fmt.Sprintf(" --image-min-tokens %d", s.ImageMinTokens)
		}
		// On the cpu backend the template's own chat models carry neither -ngl nor
		// --flash-attn; a GPU-less build would only ignore them, so the vision seat
		// omits them too and renders the same shape.
		gpuFlags := " --n-gpu-layers 99"
		fa := " --flash-attn __FLASH_ATTN__"
		if p.Backend == "cpu" {
			gpuFlags, fa = "", ""
		}
		// A seat too large for one card declares how it splits. Order matters only in
		// that --tensor-split is positional over the seat's OWN visible devices, which
		// mediaseat.Validate checks against its gpu_env.
		if p.Backend != "cpu" && s.SplitMode != "" {
			gpuFlags += " -sm " + s.SplitMode
			if s.TensorSplit != "" {
				gpuFlags += " --tensor-split " + s.TensorSplit
			}
		}
		fmt.Fprintf(&b, "    cmd: >-\n"+
			"      __LLAMA_BIN__/llama-server%s --model __MODELS__/%s --mmproj __MODELS__/%s\n"+
			"     %s --parallel 1 --ctx-size %d%s%s\n"+
			"      --cache-type-k __KV_K__ --cache-type-v __KV_V__ --threads __NTHREADS__ --jinja\n"+
			"      --reasoning off --port ${PORT} --host 127.0.0.1\n", exe, s.Model, s.MMProj, gpuFlags, s.CtxSize, bound, fa)
	case mediaseat.KindSTT:
		var envEntries []string
		// POSIX only: a self-built whisper-server links its own shared objects and
		// dies at exec without them. The Windows builds are self-contained.
		if lib := p.seatExpand(s.LibDir); lib != "" && p.GOOS != "windows" {
			envEntries = append(envEntries, fmt.Sprintf("%q", "LD_LIBRARY_PATH="+lib+":${LD_LIBRARY_PATH:-}"))
		}
		envEntries = append(envEntries, flowItems(s.GPUEnv)...) // per-seat device pin
		if len(envEntries) > 0 {
			fmt.Fprintf(&b, "    env: [%s]\n", strings.Join(envEntries, ", "))
		}
		vad := ""
		if s.VADModel != "" {
			vad = fmt.Sprintf(" --vad --vad-model __MODELS__/%s", s.VADModel)
		}
		// -nfa turns flash attention OFF. It is default-ON in whisper.cpp since v1.8.0
		// and measurably degrades non-English and noisy audio, so a tier serving Spanish
		// or field recordings asks for it.
		if s.NoFlashAttn {
			vad += " -nfa"
		}
		fmt.Fprintf(&b, "    cmd: >-\n"+
			"      %s --model __MODELS__/%s%s\n"+
			"      --threads __NTHREADS__ --port ${PORT} --host 127.0.0.1\n",
			p.seatExpand(s.Bin), s.Model, vad)
	case mediaseat.KindForecast:
		// The harness binary runs the embedded Python server (`forecast-serve`), which
		// holds the venv python as a child that dies with it, so llama-swap's stop never
		// orphans a process on the card. Only the per-seat device pin rides env: the venv,
		// the server file and the weights are all found from the two paths on the line.
		if envEntries := flowItems(s.GPUEnv); len(envEntries) > 0 {
			fmt.Fprintf(&b, "    env: [%s]\n", strings.Join(envEntries, ", "))
		}
		fmt.Fprintf(&b, "    cmd: >-\n"+
			"      %s forecast-serve --forecast-dir %s --model __MODELS__/%s --port ${PORT}\n",
			p.seatExpand(s.Bin), p.seatExpand(tokenHome+"/forecast"), s.Model)
	case mediaseat.KindUpsampler:
		// The flux3-klein prompt upsampler: a plain text llama-server seat (no projector, no KV-type
		// pin, no parallel cap) in the shape the reference hand-wired seat runs. --cache-ram 0 is
		// deliberate: the harness unloads the seat before the render, and a prompt cache would hold
		// host RAM the render's lease admission then counts as resident.
		var envEntries []string
		if env != "" {
			envEntries = append(envEntries, fmt.Sprintf("%q", env))
		}
		envEntries = append(envEntries, flowItems(s.GPUEnv)...) // per-seat device pin
		if len(envEntries) > 0 {
			fmt.Fprintf(&b, "    env: [%s]\n", strings.Join(envEntries, ", "))
		}
		exe := ""
		if p.GOOS == "windows" {
			exe = ".exe"
		}
		gpuFlags, fa := " -ngl 999", " --flash-attn on"
		if p.Backend == "cpu" {
			gpuFlags, fa = "", ""
		}
		fmt.Fprintf(&b, "    cmd: >-\n"+
			"      __LLAMA_BIN__/llama-server%s --model __MODELS__/%s\n"+
			"     %s -c %d%s --jinja --reasoning off --cache-ram 0\n"+
			"      --port ${PORT} --host 127.0.0.1\n", exe, s.Model, gpuFlags, s.CtxSize, fa)
	case mediaseat.KindRKLLM:
		// No env line and no GPU flags, on purpose: `env` is the llama.cpp loader path and
		// -ngl/--flash-attn are llama-server flags, while the NPU is neither — the launcher
		// finds the RKLLM runtime itself. The window and the CPU mask are the two knobs
		// the runtime is STARTED with, so they ride the command line; the served name is
		// the seat's own, so /v1/models answers to the id the harness binds. The repeat
		// penalty is the seat's default for a request that sends none, rendered only when
		// the tier declares one, so a seat that names none renders exactly as it always has.
		enc, penalty := "", ""
		if s.VisionEncoder != "" {
			enc = " --vision-encoder __MODELS__/" + s.VisionEncoder
		}
		if s.RepeatPenalty != nil {
			penalty = " --repeat-penalty " + strconv.FormatFloat(*s.RepeatPenalty, 'g', -1, 64)
		}
		fmt.Fprintf(&b, "    cmd: >-\n"+
			"      %s --model __MODELS__/%s%s\n"+
			"      --ctx-size %d --cpu-mask %s%s --served-name %s --port ${PORT} --host 127.0.0.1\n",
			p.seatExpand(s.EffectiveBin()), s.Model, enc, s.CtxSize, s.EffectiveCPUMask(), penalty, s.Name)
	default:
		return "", fmt.Errorf("seat %q: unknown kind %q", s.Name, s.Kind)
	}
	// whisper-server's /health is 200 when ready and 503 while loading, and
	// llama-server's is the same shape — correct for both, and correct ONLY
	// because neither seat repoints its request path.
	b.WriteString("    checkEndpoint: /health")
	// Every seat carries a ttl (INV-2), on the resident template too: resident
	// is a role in the matrix, not permanence, and an idle seat unloads at five
	// minutes like every other model (0.115.7 for the template's own entries,
	// 0.115.16 for the seats the renderer adds).
	fmt.Fprintf(&b, "\n    ttl: %d", ttl)
	return b.String(), nil
}

// renderedModelKeyRe matches one model entry (a two-space-indented key) inside the models section.
var renderedModelKeyRe = regexp.MustCompile(`(?m)^  [A-Za-z0-9._"-]+:\s*$`)

// modelsSection returns the text between the top-level `models:` line and the next top-level key.
func modelsSection(out string) string {
	loc := modelsLineRe.FindStringIndex(out)
	if loc == nil {
		return ""
	}
	rest := out[loc[1]:]
	if j := topLevelKeyRe.FindStringIndex(rest); j != nil {
		rest = rest[:j[0]]
	}
	return rest
}

var (
	modelsLineRe  = regexp.MustCompile(`(?m)^models:[ \t]*$`)
	topLevelKeyRe = regexp.MustCompile(`(?m)^[A-Za-z_][A-Za-z0-9_]*:`)
)

var leadingSetOperator = regexp.MustCompile(`(?m)^(\s+[A-Za-z0-9_-]+:\s*")\s*[|&]\s*`)

var modelKeyRe = regexp.MustCompile(`^ {2}"?([A-Za-z0-9._-]+)"?:\s*$`)
var envLineRe = regexp.MustCompile(`^ {4}env:\s*\[(.*)\]\s*$`)

// injectGPUEnv appends vars to every model's env list, creating the line when a model
// has none. Ported from install.ps1's Add-GpuEnvToYaml and kept byte-identical to it
// on purpose: the delegation is only safe if the output does not move, and a golden
// comparison against the PowerShell renderer is what proved that.
//
// Order matters — existing entries stay FIRST. The 26B declares
// GGML_CUDA_DISABLE_GRAPHS=1 and must keep it in front, both because that is what
// shipped and because appending is the only edit that cannot reorder a template's
// own intent. A key the block already sets is not added again (the existing value
// wins), so a seat's own device pin survives and a second pass is a no-op, as the
// PowerShell original's was.
func injectGPUEnv(tmpl string, vars []string) string {
	add := strings.Join(flowItems(vars), ", ")
	lines := strings.Split(tmpl, "\n")
	out := make([]string, 0, len(lines)+8)
	inModels := false
	for i := 0; i < len(lines); i++ {
		l := lines[i]
		switch {
		case strings.HasPrefix(l, "models:"):
			inModels = true
			out = append(out, l)
			continue
		case l != "" && !strings.HasPrefix(l, " ") && !strings.HasPrefix(l, "#"):
			inModels = false
		}
		out = append(out, l)
		if !inModels || !modelKeyRe.MatchString(l) {
			continue
		}
		// Find this block's extent and any env line already in it.
		envAt := -1
		end := i + 1
		for ; end < len(lines); end++ {
			if t := lines[end]; t != "" && !strings.HasPrefix(t, "   ") {
				break // next key at 2-space indent or shallower ends the block
			}
			if envLineRe.MatchString(lines[end]) {
				envAt = end
			}
		}
		if envAt < 0 {
			out = append(out, "    env: ["+add+"]")
			continue
		}
		// Copy the block, rewriting its env line in place.
		for j := i + 1; j < end; j++ {
			if j == envAt {
				m := envLineRe.FindStringSubmatch(lines[j])
				existing := strings.TrimSpace(m[1])
				if existing == "" {
					out = append(out, "    env: ["+add+"]")
					continue
				}
				// A key the block already sets keeps its value (a per-seat device pin must
				// win over the tier-wide one), which also makes a second pass a no-op.
				missing := make([]string, 0, len(vars))
				for _, v := range vars {
					key, _, _ := strings.Cut(v, "=")
					if !regexp.MustCompile(`(^|[\s,"])` + regexp.QuoteMeta(key) + `=`).MatchString(existing) {
						missing = append(missing, v)
					}
				}
				if len(missing) == 0 {
					out = append(out, lines[j])
				} else {
					out = append(out, "    env: ["+existing+", "+strings.Join(flowItems(missing), ", ")+"]")
				}
				continue
			}
			out = append(out, lines[j])
		}
		i = end - 1
	}
	return strings.Join(out, "\n")
}

func definesModel(tmpl, name string) bool {
	return regexp.MustCompile(`(?m)^ {2}"?` + regexp.QuoteMeta(name) + `"?:\s*$`).MatchString(tmpl)
}

// appendModel puts a block at the end of the models map, before any trailing
// blank lines so the file keeps its shape.
func appendModel(tmpl, block string) (string, error) {
	lines := strings.Split(tmpl, "\n")
	start := -1
	for i, l := range lines {
		if strings.HasPrefix(l, "models:") {
			start = i
			break
		}
	}
	if start < 0 {
		return "", fmt.Errorf("serving template has no models: block to add a seat to")
	}
	end := len(lines)
	for i := start + 1; i < len(lines); i++ {
		if l := lines[i]; l != "" && !strings.HasPrefix(l, " ") {
			end = i
			break
		}
	}
	for end > start+1 && strings.TrimSpace(lines[end-1]) == "" {
		end--
	}
	out := make([]string, 0, len(lines)+1)
	out = append(out, lines[:end]...)
	out = append(out, block)
	out = append(out, lines[end:]...)
	return strings.Join(out, "\n"), nil
}

// addMember appends one entry to a group's inline members list — the mirror of
// removeMember, and the half whose absence would make llama-swap reject the file.
func addMember(tmpl, group, member string) (string, error) {
	lines := strings.Split(tmpl, "\n")
	in := false
	for i, l := range lines {
		if strings.HasPrefix(l, "  "+group+":") {
			in = true
			continue
		}
		if !in {
			continue
		}
		// A comment is not a key. The shipped templates carry indented comments that
		// contain colons ("# heavy: one big seat at a time", "# 1. exclusive:true"),
		// so treating them as the next group would abandon the search and report that
		// the group has no members list at all.
		if trimmed := strings.TrimSpace(l); strings.HasPrefix(trimmed, "#") {
			continue
		}
		if strings.HasPrefix(l, "  ") && !strings.HasPrefix(l, "   ") && strings.Contains(l, ":") {
			break // reached the next group without finding a members list
		}
		if strings.Contains(l, "members:") {
			open, closeIdx := strings.Index(l, "["), strings.LastIndex(l, "]")
			if open < 0 || closeIdx < open {
				return "", fmt.Errorf("group %q has a members: line that is not an inline list", group)
			}
			inner := strings.TrimSpace(l[open+1 : closeIdx])
			if inner == "" {
				inner = member
			} else {
				inner += ", " + member
			}
			lines[i] = l[:open+1] + inner + l[closeIdx:]
			return strings.Join(lines, "\n"), nil
		}
	}
	return "", fmt.Errorf("this template declares no group %q with a members: list, so seat %q has nowhere to go "+
		"(a model in no group joins llama-swap's implicit default group, which swaps and evicts)", group, member)
}

// agentModel26B is the 26B thinking-agent entry: the same weights as the cascade
// seat with reasoning ON. It has no gate of its own — it exists whenever the 26B
// exists, so drop26B strips it and the __M26_*__ expansion joins it.
const agentModel26B = "gemma-4-26b-agent"

// drop26B removes the 26B model block AND its matrix var — and the 26B *-agent
// entry with them, because the agent seat shares the 26B's weights and gate (a
// no-op on templates that do not declare it). Both halves of each removal, or
// llama-swap refuses the config at startup: a var pointing at a model that does
// not exist is exactly the dangling reference the old group-members removal
// existed to prevent. SET membership is handled by the __M26_*__ tokens, not here
// — an expression edit would have to know whether the operator was `|` or `&`,
// which only the template knows.
func drop26B(tmpl string) (string, error) {
	out, err := dropModel(tmpl, "gemma4-26b-a4b")
	if err != nil {
		return "", err
	}
	return dropModel(out, agentModel26B)
}

// modelQ38 is the Qwen3.8-27B coder/agent entry, gated by the tier's
// include_qwen38 exactly as agentModel26B rides the 26B's gate.
const modelQ38 = "qwen3.8-27b"

// dropQ38 removes the Qwen3.8-27B coder/agent entry — the exact mirror of the 26B
// strip, keyed on the tier's include_qwen38. Its set membership is handled by the
// __Q38_*__ tokens.
func dropQ38(tmpl string) (string, error) {
	// The long-context twin (2026-09-10) follows its parent: drop it FIRST, so the
	// parent's leftover scan (a substring match) does not read "qwen3.8-27b-262k" as a
	// dangling reference, and strip its literal text-set member, which dropModel's
	// members: pass does not see.
	if definesModel(tmpl, modelQ38Long) {
		out, err := dropModel(tmpl, modelQ38Long)
		if err != nil {
			return "", err
		}
		tmpl = strings.ReplaceAll(out, " | q38l", "")
	}
	// The FAN-OUT twin (A-70, 2026-09-14) follows its parent for the same two reasons.
	if definesModel(tmpl, modelQ38Par8) {
		out, err := dropModel(tmpl, modelQ38Par8)
		if err != nil {
			return "", err
		}
		tmpl = strings.ReplaceAll(out, " | q38p", "")
	}
	return dropModel(tmpl, modelQ38)
}

// modelQ38Long is the 27B's long-context twin (literal --ctx-size 262144, no MTP),
// rendered by the triple-Blackwell template and gated with its parent.
const modelQ38Long = "qwen3.8-27b-262k"

// modelQ38Par8 is the 27B's FAN-OUT twin: the same weights, pin and sampling at
// `--parallel 8` - the operating point measured on the 5060 Ti pair 2026-09-01 (W1
// 43.4 tok/s unchanged; aggregate 78.7/110.8/100.7/106.8 at c4/8/16/32 against the
// --parallel 1 seat's flat 34.6-37.4, which also 429s from c16). It is a SEPARATE
// entry rather than a flag on the seat because llama.cpp divides `-c` among its
// slots - eight slots at --ctx-size 131072 serve 16,384 tokens each - and the parent
// seat is the tier's declared fallback agent lane at 131,072. Rendered by both
// pair-spanning Blackwell templates and gated with its parent.
const modelQ38Par8 = "qwen3.8-27b-par8"

// modelQ354B is the Qwen3.5-4B agent entry, gated by the tier's
// include_qwen35_4b exactly as modelQ38 rides include_qwen38.
const modelQ354B = "qwen3.5-4b-agent"

// dropQ354B removes the Qwen3.5-4B agent entry — the exact mirror of the Q38
// strip. Its set membership is handled by the __Q354B_*__ tokens.
func dropQ354B(tmpl string) (string, error) {
	return dropModel(tmpl, modelQ354B)
}

// modelQ359B is the Qwen3.5-9B agent entry, gated by the tier's
// include_qwen35_9b exactly as modelQ354B rides include_qwen35_4b.
const modelQ359B = "qwen3.5-9b-agent"

// dropQ359B removes the Qwen3.5-9B agent entry — the exact mirror of the Q354B
// strip. Its set membership is handled by the __Q359B_*__ tokens.
func dropQ359B(tmpl string) (string, error) {
	return dropModel(tmpl, modelQ359B)
}

// modelMimo9B is the mimo-9b-agent entry, gated by the tier's include_mimo_9b
// exactly as modelQ359B rides include_qwen35_9b. It claims the SAME `agent-seat`
// alias as modelQ359B when the two render together; qwen3.5-9b-agent's own claim
// is stripped via the __Q359B_AGENT_ALIAS__ token rather than a second drop.
const modelMimo9B = "mimo-9b-agent"

// dropMimo9B removes the mimo-9b-agent entry — the exact mirror of the Q359B
// strip. Its set membership is handled by the __MIMO9B_ALT__ token.
func dropMimo9B(tmpl string) (string, error) {
	return dropModel(tmpl, modelMimo9B)
}

// modelQ3827B is the Qwen3.8-27B agent entry, gated by the tier's
// include_qwen38_27b exactly as modelQ359B rides include_qwen35_9b.
const modelQ3827B = "qwen38-27b-agent"

// dropQ3827B removes the Qwen3.8-27B agent entry — the exact mirror of the Q359B
// strip. Its set membership is handled by the __Q3827B_ALT__ token.
func dropQ3827B(tmpl string) (string, error) {
	return dropModel(tmpl, modelQ3827B)
}

// modelQ3635B is the Qwen3.6-35B-A3B RAM-spill agent entry, gated by the tier's
// include_qwen36_35b AND the box's RAM tier (install_render.go spillSeatIncluded)
// exactly as modelQ3827B rides include_qwen38_27b once the post-gate value is in.
const modelQ3635B = "qwen3.6-35b-a3b-agent"

// dropQ3635B removes the Qwen3.6-35B-A3B spill agent entry — the exact mirror of the
// Q3827B strip. Its set membership is handled by the __Q3635B_ALT__ token.
func dropQ3635B(tmpl string) (string, error) {
	return dropModel(tmpl, modelQ3635B)
}

// modelE4B is the offload-e4b workhorse entry every template defines. Unlike the gated
// entries above it is PRESENT by default and removed only by the tier's omit_e4b.
const modelE4B = "offload-e4b"

// dropE4B removes the workhorse entry — the same strip as the gated agent seats, in
// the other polarity. Its set membership is handled by the __E4B_LEAD__ / __E4B_AND__
// tokens. The entry's `gemma4-e4b` alias goes with the block, so a config bound to
// the alias routes nowhere: the tier's config_seed names the resident E2B instead.
func dropE4B(tmpl string) (string, error) {
	if !definesModel(tmpl, modelE4B) {
		return "", fmt.Errorf("this tier sets omit_e4b but the target serving template defines no `%s` entry to omit", modelE4B)
	}
	return dropModel(tmpl, modelE4B)
}

// modelEG2 is the second memory-stack embedder: EmbeddingGemma-2 Q8_0, with its multimodal
// projector (--mmproj) unless the tier is text-only (embeddinggemma2_projector false), gated by
// the tier's include_embeddinggemma2.
const modelEG2 = "embeddinggemma2"

// eg2ProjectorFlag is the projector argument of the embeddinggemma2 entry exactly as every
// template writes it, WITH its trailing space. The flag sits at the start of its line, followed
// by `--embeddings` on the same line, so removing the pair and the space leaves the continuation
// line at its own indent: a more-indented line inside a `cmd: >-` folded scalar is literal text
// and would keep its newline, so the space is part of the strip. The filename stays in the
// templates (the gated-weight contract test pins it there against install.ps1's pin) and is
// removed here, which makes a text-only entry the authority's entry minus this one argument by
// construction.
const eg2ProjectorFlag = "--mmproj __MODELS__/mmproj-embeddinggemma-2-Q8_0.gguf "

// eg2BlockLines marks, for each line, whether it belongs to the embeddinggemma2 entry's body. The
// block starts at a line with the two-space key `embeddinggemma2:` (the key line itself is NOT marked:
// the entry's functional lines are the ones under it) and ends at the next two-space key or at any
// column-0 line, which opens a new top-level section. One scanner serves every rewrite that is scoped
// to this entry (dropEG2Projector, retargetEG2Bin), so they can never disagree about where it ends.
func eg2BlockLines(lines []string) []bool {
	mark := make([]bool, len(lines))
	inBlock := false
	for i, l := range lines {
		switch {
		case strings.HasPrefix(l, "  "+modelEG2+":"):
			inBlock = true
			continue
		case inBlock && l != "" && !strings.HasPrefix(l, " "):
			inBlock = false
		case inBlock && strings.HasPrefix(l, "  ") && !strings.HasPrefix(l, "   ") && strings.Contains(l, ":"):
			inBlock = false
		}
		mark[i] = inBlock
	}
	return mark
}

// dropEG2Projector removes the projector argument from the embeddinggemma2 entry and from
// nothing else, for a text-only tier. It is exact in both directions: the entry must carry the
// flag exactly once, and no `--mmproj` may survive in the entry's functional lines, so a
// template edit that renames the projector or wraps the line differently fails the render by name
// instead of shipping an entry that still loads the projector (or a bare flag with no path). A
// template with no entry is returned untouched; Render's refusal-by-name reports that case.
func dropEG2Projector(tmpl string) (string, error) {
	if !definesModel(tmpl, modelEG2) {
		return tmpl, nil
	}
	lines := strings.Split(tmpl, "\n")
	inBlock, hits := eg2BlockLines(lines), 0
	for i, l := range lines {
		if !inBlock[i] {
			continue
		}
		if n := strings.Count(l, eg2ProjectorFlag); n > 0 {
			hits += n
			lines[i] = strings.ReplaceAll(l, eg2ProjectorFlag, "")
		}
		if t := strings.TrimSpace(lines[i]); t != "" && !strings.HasPrefix(t, "#") && strings.Contains(t, "--mmproj") {
			return "", fmt.Errorf("the %s entry still names a projector after the text-only strip (%q): the template's projector argument "+
				"is not the one this renderer removes (%q) — update both together", modelEG2, t, strings.TrimSpace(eg2ProjectorFlag))
		}
	}
	if hits != 1 {
		return "", fmt.Errorf("the %s entry carries the projector argument %q %d times, want exactly 1 — the template's shape changed, "+
			"so a text-only render cannot be proven to differ from the authority's entry by that argument alone", modelEG2, strings.TrimSpace(eg2ProjectorFlag), hits)
	}
	return strings.Join(lines, "\n"), nil
}

// The llama.cpp build token every template writes into a cmd, and the pieces of the Linux loader-path
// wiring retargetEG2Bin swaps: the shared macro the entries reference, the macro the retarget adds, and the
// two spellings of the env list item that names them.
const (
	tokenLlamaBin   = "__LLAMA_BIN__"
	ldMacroAnchor   = "\n  ld: "
	eg2LoaderMacro  = "ldembed"
	eg2LoaderItem   = `"${ld}"`
	eg2LoaderItemEG = `"${` + eg2LoaderMacro + `}"`
)

// eg2OwnBin is the directory the embeddinggemma2 entry runs from when that is NOT the main build, or ""
// when the entry follows the main build (EG2LlamaBin unset, or spelling the main build again).
func (p Params) eg2OwnBin() string {
	own := strings.TrimRight(p.EG2LlamaBin, "/")
	if own == strings.TrimRight(p.LlamaBin, "/") {
		return ""
	}
	return own
}

// retargetEG2Bin points the embeddinggemma2 entry, and that entry only, at the llama.cpp build in dir
// instead of the node's main build. The entry's one `__LLAMA_BIN__` becomes dir, and on a template that
// carries a Linux loader-path macro (`ld:`) the entry's env swaps its `${ld}` list item for a macro of its
// own (`ldembed`, inserted right after `ld:`), because the shared macro names the main build's directory and
// a build links its own shared objects. The swap is of the ITEM, not the line: the Vulkan template keeps the
// `${vk}` device pin beside it. A Windows template has no loader macro, so only the cmd path moves; the
// directory must hold a complete build there, since Windows resolves its DLLs beside the executable.
//
// Like the projector strip it runs on the template BEFORE substitution (so the stamp's body hash covers
// exactly what was rendered) and is exact in both directions: the entry must name the build exactly once, and
// a template with a loader macro must give the entry exactly one `${ld}` item, or the render fails by naming
// the entry instead of shipping one that loads from the wrong build. A template with no entry is returned
// untouched; Render's refusal-by-name reports that case. dir carries no trailing slash.
func retargetEG2Bin(tmpl, dir string) (string, error) {
	if !definesModel(tmpl, modelEG2) {
		return tmpl, nil
	}
	lines := strings.Split(tmpl, "\n")
	inBlock := eg2BlockLines(lines)
	hits, items := 0, 0
	for i, l := range lines {
		if inBlock[i] {
			hits += strings.Count(l, tokenLlamaBin)
			items += strings.Count(l, eg2LoaderItem)
		}
	}
	if hits != 1 {
		return "", fmt.Errorf("the %s entry names the llama.cpp build (%s) %d times, want exactly 1 — the template's shape changed, "+
			"so the entry cannot be pointed at its own build", modelEG2, tokenLlamaBin, hits)
	}
	hasLoader := strings.Contains(tmpl, ldMacroAnchor)
	switch {
	case hasLoader && items != 1:
		return "", fmt.Errorf("the %s entry carries the loader item %s %d times, want exactly 1 — the template's shape changed, "+
			"so the entry's loader path cannot be pointed at its own build", modelEG2, eg2LoaderItem, items)
	case !hasLoader && items != 0:
		return "", fmt.Errorf("the %s entry names the loader macro %s but the template defines no `ld:` macro to place `%s` beside",
			modelEG2, eg2LoaderItem, eg2LoaderMacro)
	case hasLoader && strings.Contains(tmpl, "\n  "+eg2LoaderMacro+": "):
		return "", fmt.Errorf("the template already defines the `%s` macro the %s entry's own build needs — it is rendered, never hand-written into a template",
			eg2LoaderMacro, modelEG2)
	}
	for i, l := range lines {
		if !inBlock[i] {
			continue
		}
		l = strings.ReplaceAll(l, tokenLlamaBin, dir)
		if hasLoader {
			l = strings.ReplaceAll(l, eg2LoaderItem, eg2LoaderItemEG)
		}
		lines[i] = l
	}
	out := strings.Join(lines, "\n")
	if !hasLoader {
		return out, nil
	}
	i := strings.Index(out, ldMacroAnchor)
	eol := strings.Index(out[i+1:], "\n")
	if eol < 0 {
		return "", fmt.Errorf("the %s entry's own loader macro has no place to go: malformed macros block, `ld:` is the last line", modelEG2)
	}
	insertAt := i + 1 + eol + 1
	macro := fmt.Sprintf("  %s: \"LD_LIBRARY_PATH=%s:${LD_LIBRARY_PATH:-}\"\n", eg2LoaderMacro, dir)
	return out[:insertAt] + macro + out[insertAt:], nil
}

// evictRowEG2 is the stack's evict_costs row for the var `eg2`. dropModel removes a matrix var
// by matching the model name in the var's VALUE, which an evict_costs row (`eg2: 1000`) does not
// carry, so the row would dangle when the entry is dropped. Whether llama-swap tolerates a cost
// for a var it does not declare is unverified, and a config that only works if it does is not
// shipped: the row goes with the entry.
var evictRowEG2 = regexp.MustCompile(`(?m)^ {4}eg2:[ \t]*[0-9]+[ \t]*\n`)

// dropEG2 removes the embeddinggemma2 entry, its matrix var and its evict_costs row — the mirror
// of the other gated strips. Its residency membership is handled by the __EG2_AND__ token.
func dropEG2(tmpl string) (string, error) {
	out, err := dropModel(tmpl, modelEG2)
	if err != nil {
		return "", err
	}
	return evictRowEG2.ReplaceAllString(out, ""), nil
}

// modelEmbed300M is the first memory-stack embedder: EmbeddingGemma 300M, rendered on every template
// unless the tier sets omit_embeddinggemma.
const modelEmbed300M = "embeddinggemma"

// embed300MNamed reads a functional line as naming the 300M embedder: its id not continued by another
// identifier character, so embeddinggemma2 and the embeddinggemma-2 GGUF paths are not it.
var embed300MNamed = regexp.MustCompile(`embeddinggemma([^A-Za-z0-9-]|$)`)

var (
	embed300MAliases = regexp.MustCompile(`(?m)^ {2}` + modelEmbed300M + `:[ \t]*\n {4}aliases:[ \t]*(\[[^\]\n]*\])[ \t]*\n`)
	evictRowEmb      = regexp.MustCompile(`(?m)^ {4}emb:[ \t]*[0-9]+[ \t]*\n`)
	residentsEmb     = regexp.MustCompile(`(?m)^(\s+residents:\s*")emb(?:[ \t]*&[ \t]*)?`)
	embVarRef        = regexp.MustCompile(`\bemb\b`)
)

// dropEmbed300M removes the embeddinggemma (300M) entry, its `emb` matrix var, its evict_costs row and
// its place in the residents set, and gives its aliases to the embeddinggemma2 entry. The set is
// edited as the template writes it: `"emb & rer__EG2_AND__..."` loses its first member, and the
// Windows shape `"emb__EG2_AND__..."` is left opening on an operator that the token pass renders and
// leadingSetOperator strips. Refuses a template that does not carry both entries, one whose residents
// set does not open on `emb`, and any `emb` still referenced afterwards (a config llama-swap rejects
// at startup).
func dropEmbed300M(tmpl string) (string, error) {
	if !definesModel(tmpl, modelEmbed300M) || !definesModel(tmpl, modelEG2) {
		return "", fmt.Errorf("this tier sets omit_embeddinggemma but the target serving template does not define both the `%s` "+
			"entry it removes and the `%s` entry that takes its aliases — drop omit_embeddinggemma from the tier or add the entries", modelEmbed300M, modelEG2)
	}
	if !residentsEmb.MatchString(tmpl) {
		return "", fmt.Errorf("this tier sets omit_embeddinggemma but the target serving template's residents set does not open on the `emb` var, " +
			"so the 300M embedder's membership cannot be removed")
	}
	aliases := ""
	if m := embed300MAliases.FindStringSubmatch(tmpl); m != nil {
		aliases = m[1]
	}
	out := residentsEmb.ReplaceAllString(tmpl, "$1")
	out, err := dropModelWith(out, modelEmbed300M, func(l string) bool { return embed300MNamed.MatchString(l) })
	if err != nil {
		return "", err
	}
	out = evictRowEmb.ReplaceAllString(out, "")
	for _, l := range strings.Split(out, "\n") {
		if t := strings.TrimSpace(l); t != "" && !strings.HasPrefix(t, "#") && embVarRef.MatchString(l) {
			return "", fmt.Errorf("the `emb` var is still referenced after removing %s (%q) — a config llama-swap would reject", modelEmbed300M, t)
		}
	}
	if aliases != "" {
		head := "  " + modelEG2 + ":\n"
		if strings.Count(out, head) != 1 {
			return "", fmt.Errorf("cannot hand the 300M embedder's aliases to %s: its entry head is not unique in the template", modelEG2)
		}
		out = strings.Replace(out, head, head+"    aliases: "+aliases+"\n", 1)
	}
	return out, nil
}

// dropModel removes one model block AND the matrix var naming it, with a
// post-check that nothing functional still references it.
func dropModel(tmpl, model string) (string, error) {
	return dropModelWith(tmpl, model, func(l string) bool { return namesWholeID(l, model) })
}

// namesWholeID reports whether line names the model id as a WHOLE id: an occurrence followed by
// an id character is another entry that merely starts with it (gemma4-26b-a4b-pool is not a
// reference to gemma4-26b-a4b), so it is not a dangling reference after the shorter id is dropped.
func namesWholeID(line, model string) bool {
	for rest, off := line, 0; ; {
		i := strings.Index(rest, model)
		if i < 0 {
			return false
		}
		end := off + i + len(model)
		if end >= len(line) || !strings.ContainsRune("abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789._-", rune(line[end])) {
			return true
		}
		off += i + 1
		rest = line[off:]
	}
}

// dropModelWith is dropModel with the caller's own test for a line that still names the model, for
// a model whose id is the prefix of another entry's (embeddinggemma and embeddinggemma2: a plain
// substring test reads the survivor as a dangling reference).
func dropModelWith(tmpl, model string, names func(line string) bool) (string, error) {
	lines := strings.Split(tmpl, "\n")
	var out []string
	skipping := false
	for _, l := range lines {
		if strings.HasPrefix(l, "  "+model+":") {
			skipping = true
			continue
		}
		// The matrix var naming it goes too: `    m26: gemma4-26b-a4b`.
		if m := varLineRe.FindStringSubmatch(l); m != nil && m[2] == model {
			continue
		}
		if skipping {
			// The block ends at the next key at the same indent (two spaces, no more)
			// OR at any column-0 line, which starts a new top-level section. Without
			// the second case, a 26B declared LAST would swallow `groups:` and the
			// `# offload-seats:` directive, turning the first group into a model.
			switch {
			case l != "" && !strings.HasPrefix(l, " "):
				skipping = false
			case strings.HasPrefix(l, "  ") && !strings.HasPrefix(l, "   ") && strings.Contains(l, ":"):
				skipping = false
			default:
				continue
			}
		}
		if strings.Contains(l, "members:") && strings.Contains(l, model) {
			l = removeMember(l, model)
		}
		out = append(out, l)
	}
	if skipping {
		return "", fmt.Errorf("template ended inside the %s block — its shape changed", model)
	}
	res := strings.Join(out, "\n")
	// Check FUNCTIONAL lines only. A comment may legitimately name the model — the cpu
	// template documents it as "OPTIONAL on CPU, needs >=48GB RAM" — and treating that
	// prose as a dangling reference refused a perfectly good config. This only surfaced
	// once the RAM gate started dropping the 26B on that template.
	for _, l := range strings.Split(res, "\n") {
		if t := strings.TrimSpace(l); t != "" && !strings.HasPrefix(t, "#") && names(l) {
			return "", fmt.Errorf("%s still referenced after removal (%q) — a config llama-swap would reject",
				model, strings.TrimSpace(l))
		}
	}
	return res, nil
}

// removeMember drops one entry from an inline YAML flow sequence.
func removeMember(line, member string) string {
	open, close := strings.Index(line, "["), strings.LastIndex(line, "]")
	if open < 0 || close < open {
		return line
	}
	var kept []string
	for _, m := range strings.Split(line[open+1:close], ",") {
		if strings.TrimSpace(m) != member {
			kept = append(kept, strings.TrimSpace(m))
		}
	}
	return line[:open+1] + strings.Join(kept, ", ") + line[close:]
}

// flowItems quotes the env entries that a YAML flow sequence would otherwise split or
// mis-type. A multi-device pin is one string, "CUDA_VISIBLE_DEVICES=0,2", and written
// bare inside `env: [...]` YAML reads it as TWO items -- "CUDA_VISIBLE_DEVICES=0" and
// "2" -- so a seat that must span two cards is handed one card and a nonsense variable.
// Barewords are kept for everything else so the rendered text stays the shape the
// templates and their assertions already use.
func flowItems(entries []string) []string {
	out := make([]string, 0, len(entries))
	for _, e := range entries {
		if strings.ContainsAny(e, ",[]{}") {
			out = append(out, fmt.Sprintf("%q", e))
			continue
		}
		out = append(out, e)
	}
	return out
}

func uniqueTokens(s string) []string {
	seen := map[string]bool{}
	for _, m := range tokenRe.FindAllString(s, -1) {
		seen[m] = true
	}
	out := make([]string, 0, len(seen))
	for t := range seen {
		out = append(out, t)
	}
	sort.Strings(out)
	return out
}

// cacheRAMMiB resolves the --cache-ram value: the tier-resolved figure, else the
// llama-server default (8192 MiB) — never 0, which would disable the prompt cache.
func (p Params) cacheRAMMiB() int {
	if p.CacheRAMMiB > 0 {
		return p.CacheRAMMiB
	}
	return 8192
}

// SlotSaveDir is the directory the slot files live in on this render: <install home>/kvslots, spelled the way the
// templates spell every other home-relative path (forward slashes, unquoted). "" when the render does not turn the
// feature on: SlotSave unset, no install home, or a home with whitespace in it (the templates leave paths unquoted,
// so the flag's value would split into two arguments).
func (p Params) SlotSaveDir() string {
	if !p.SlotSave || strings.TrimSpace(p.Home) == "" || strings.ContainsAny(p.Home, " \t") {
		return ""
	}
	return strings.TrimRight(strings.ReplaceAll(p.Home, `\`, "/"), "/") + "/kvslots"
}

// slotSaveFlag is `--slot-save-path <home>/kvslots` on a render that may carry it, "" otherwise (ADR 0056
// Layer 2; ADR 0100). It lets llama-server write one slot's KV to a file and read it back, which is how a
// session's context survives the five-minute idle unload. It is gated on three things, each a way to hurt a node:
//
//  1. The install home is known (SlotSaveDir) and the llama.cpp build clears the kvslot floor (Params.SlotSave,
//     decided by the caller from setup/floors.json). Below the floor a restore buys no prefill on a hybrid model.
//  2. The directory exists. llama-server REFUSES TO START on a missing one, which would take down every seat on the
//     node, so `install render` creates it before it writes the config.
//  3. The entry runs one slot. The templates drop the token from every --parallel > 1 entry, and AuditSlotSave
//     refuses a render that carries both: at --parallel 8 slot 0 belongs to whichever request last held it.
func (p Params) slotSaveFlag() string {
	dir := p.SlotSaveDir()
	if dir == "" {
		return ""
	}
	return "--slot-save-path " + dir
}
