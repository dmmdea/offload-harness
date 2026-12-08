// Package tierdocs renders docs/tiers/ from setup/templates/profiles.json.
//
// A hardware tier is the single most load-bearing fact about an install — it sets
// the served window, the KV type, the backend template, which model stays resident
// and what media the box can generate — and until now it existed only as a JSON
// blob inside the installer. Anyone who downloaded the repo had no page to read for
// their own machine, which is a large part of why collaborators' installs drifted.
//
// The pages are GENERATED so they cannot drift from the profile table they
// describe: TestTierDocsAreCurrent regenerates in memory and fails if the checked-in
// tree differs. Edit profiles.json (or this generator), then `go generate ./...`.
package tierdocs

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/dmmdea/offload-harness/internal/config"
	"github.com/dmmdea/offload-harness/internal/mediaseat"
	"github.com/dmmdea/offload-harness/internal/strataseat"
	"github.com/dmmdea/offload-harness/internal/vllmseat"
)

// Profile mirrors the fields setup/templates/profiles.json defines. Unknown keys
// A field added to the tier table surfaces here only once it is added to this
// struct and rendered below — `Extra json.RawMessage` used to claim otherwise
// and was never populated or read (removed 0.120.0).
type Profile struct {
	CtxSize        int    `json:"ctx_size"`
	LongCtxSize    int    `json:"long_ctx_size"`
	KVType         string `json:"kv_type"`
	AgentCtxTokens int    `json:"agent_ctx_tokens"`
	ResidentTier   string `json:"resident_tier"`
	Include26B     bool   `json:"include_26b"`
	MoE26B         string `json:"moe_26b"`
	FlashAttn      string `json:"flash_attn"`
	Backend        string `json:"backend"`
	DualResident   bool   `json:"dual_resident"`
	Notes          string `json:"notes"`
	// AgentBudgetPolicy is the tier-level marker "loop-default-chosen" (register D-24): the tier keeps
	// the loop default completion budget on purpose, a figure chosen and not measured. It is not a
	// config_seed key and never reaches a node's config.json.
	AgentBudgetPolicy string         `json:"agent_budget_policy"`
	ConfigSeed        map[string]any `json:"config_seed"`
	// ConfigSeedMidHigh is the RAM-gated overlay. It was absent here, so a tier whose
	// ONLY media binding is RAM-gated (ampere-8, blackwell-8 — one of them the 8 GB
	// reference laptop) had its page claim it "ships no media configuration" while the
	// installer bound an image seat on any mid/high-RAM box.
	ConfigSeedMidHigh map[string]any `json:"config_seed_ram_mid_high"`
	// ConfigSeedLowUp is the RAM-gated overlay for the 32 GB class and up (low, mid, high).
	// Only its NON-media keys are rendered (the Media section's prose is written around the
	// mid/high overlay), which TestLowUpOverlayHoldsNoMediaKeys enforces: a media key added
	// here must extend the Media section first.
	ConfigSeedLowUp map[string]any `json:"config_seed_ram_low_up"`
	// MediaSeats are the ALIAS-backed media capabilities (vision / STT) the tier
	// serves. They are a separate axis from ConfigSeed — seats become llama-swap
	// models, seed keys become spawn-per-job bindings — and a page that showed only
	// the seed would understate what the tier delivers.
	MediaSeats []mediaseat.Seat `json:"media_seats"`
	StrataSeat *strataseat.Spec `json:"strata_seat"`
	VLLMSeat   *vllmseat.Spec   `json:"vllm_seat"`
	// ExtraVLLMSeats are the further vLLM seats served beside VLLMSeat on the same card
	// (ADR 0048 Amendment 2): a tier page that showed only the lane seat would hide a seat
	// and the layer it backs.
	ExtraVLLMSeats []vllmseat.Spec `json:"extra_vllm_seats"`
	// Composes and Layers are the composite declaration (ADR 0052): the tiers
	// this one is a COMPLETE instance of, and the device layers it routes work
	// to. Absent on every ordinary tier, whose page is unchanged.
	Composes []string           `json:"composes"`
	Layers   []config.LayerSpec `json:"layers"`
}

type doc struct {
	Fields   map[string]string  `json:"_fields"`
	Profiles map[string]Profile `json:"profiles"`
}

// Render builds every tier page in memory. Exported so the staleness test can
// compare against the checked-in tree without running the binary.
func Render(root string) (map[string]string, error) {
	raw, err := os.ReadFile(filepath.Join(root, "setup", "templates", "profiles.json"))
	if err != nil {
		return nil, err
	}
	var d doc
	if err := json.Unmarshal(raw, &d); err != nil {
		return nil, fmt.Errorf("profiles.json: %w", err)
	}
	if len(d.Profiles) == 0 {
		return nil, fmt.Errorf("profiles.json has no profiles — the schema moved")
	}

	names := make([]string, 0, len(d.Profiles))
	for n := range d.Profiles {
		names = append(names, n)
	}
	sort.Strings(names)

	reports := findReports(root, names)
	out := map[string]string{
		filepath.Join("docs", "tiers", "README.md"): renderIndex(names, d.Profiles, reports),
	}
	for _, n := range names {
		out[filepath.Join("docs", "tiers", n+".md")] = renderTier(n, d.Profiles[n], reports[n])
	}
	return out, nil
}

// findReports maps a tier id to the capability reports checked in for it
// (docs/tiers/reports/<tier>-<host>.md). A tier with no report says so rather
// than pretending the page is complete.
func findReports(root string, names []string) map[string][]string {
	out := map[string][]string{}
	entries, err := os.ReadDir(filepath.Join(root, "docs", "tiers", "reports"))
	if err != nil {
		return out
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".md") {
			continue
		}
		// Longest tier id wins so "ampere-6" never claims "ampere-6x"'s report.
		best := ""
		for _, n := range names {
			if strings.HasPrefix(e.Name(), n+"-") && len(n) > len(best) {
				best = n
			}
		}
		if best != "" {
			out[best] = append(out[best], e.Name())
		}
	}
	for k := range out {
		sort.Strings(out[k])
	}
	return out
}

func renderIndex(names []string, profiles map[string]Profile, reports map[string][]string) string {
	var b strings.Builder
	b.WriteString(`<!-- GENERATED by cmd/gentiers from setup/templates/profiles.json — do not edit by hand; run: go generate ./... -->

# Hardware tiers

A **tier** is the hardware class an install is classified into. It decides the served
context window, the KV cache type, which llama-swap template renders, which model stays
resident, whether the 26B MoE is served at all, and what media this box can generate.
It is chosen once at install time and everything downstream follows from it.

Same tier, same capabilities — on any operating system. A tier is a HARDWARE class, not
a Windows class.

| tier | backend | ctx | KV | resident tier | 26B | media seat | report |
|---|---|---|---|---|---|---|---|
`)
	for _, n := range names {
		p := profiles[n]
		media := "—"
		if ms := mediaSeed(p.ConfigSeed); len(ms) > 0 {
			media = mediaSummary(ms)
		} else if ms := mediaSeed(p.ConfigSeedMidHigh); len(ms) > 0 {
			media = mediaSummary(ms) + " (RAM-gated)"
		}
		if n := len(p.MediaSeats); n > 0 {
			kinds := make([]string, 0, n)
			extras := 0
			for _, s := range p.MediaSeats {
				// A registered extra binds no route, so it is not a capability the tier
				// advertises: counted apart, never listed as a second "vision".
				if s.Extra {
					extras++
					continue
				}
				kinds = append(kinds, s.Kind)
			}
			sort.Strings(kinds)
			seats := "+ " + strings.Join(kinds, "/") + " seat"
			if extras > 0 {
				seats += fmt.Sprintf(" (+%d extra)", extras)
			}
			if media == "—" {
				media = seats[2:]
			} else {
				media += " " + seats
			}
		}
		rep := "—"
		if len(reports[n]) > 0 {
			rep = fmt.Sprintf("[%d](%s)", len(reports[n]), "reports/"+reports[n][0])
		}
		fmt.Fprintf(&b, "| [%s](%s.md) | %s | %d | %s | %s | %s | %s | %s |\n",
			n, n, dash(p.Backend), p.CtxSize, dash(p.KVType), dash(p.ResidentTier), moe(p), media, rep)
	}

	b.WriteString(`
## Which tier am I?

The installer classifies the machine and writes the answer to
` + "`$OFFLOAD_HOME/installed.json`" + `. To read it back — along with everything the tier
actually delivers on THIS box:

` + "```" + `
local-offload report --out capability-report.md
` + "```" + `

That is the document to attach when asking for help, and the one to send when someone
asks what a machine can do. It is **read-only**: no model is loaded, no GPU work is
queued, nothing changes. It reports the harness version, the config file actually
loaded, the tier, every configured model alias measured against the live
` + "`/v1/models`" + `, and every media route with its derived verdict:

| verdict | meaning | a fault? |
|---|---|---|
| ` + "`CONFIGURED`" + ` | bound, and every file it names exists | no |
| ` + "`NOT CONFIGURED`" + ` | no binding on this box; the task defers by design | no |
| ` + "`BOUND-BUT-MISSING`" + ` | the config names a file that is not there | **yes** |

Only the last is listed under **Needs attention**. A route a box never bound is a
legitimate machine, not a defect.

Checked-in reports live in [reports/](reports/) and are examples to compare against, not
a claim about your hardware.

## Reading a tier page

Each page states the serving parameters the tier renders, whether the tier ships a media
configuration (` + "`config_seed`" + `), and the operator notes recorded for it — many of
which are measurements taken on real hardware, including the reasons a tempting change was
deliberately NOT made.

A tier with **no media seat** serves text only: image/video/audio routes fall back to the
shipped defaults, which means they report ` + "`NOT CONFIGURED`" + ` (or
` + "`BOUND-BUT-MISSING`" + ` if a default script path does not exist on that machine)
until the operator binds them. That gap is tracked in the install-architecture plan.

## Source

- [setup/templates/profiles.json](../../setup/templates/profiles.json) — the table these pages render from
- [setup/SETUP-AGENT.md](../../setup/SETUP-AGENT.md) — the install runbook
- [../systems/setup-installer.md](../systems/setup-installer.md) — how classification and rendering work
`)
	return b.String()
}

func renderTier(name string, p Profile, reports []string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "<!-- GENERATED by cmd/gentiers from setup/templates/profiles.json — do not edit by hand; run: go generate ./... -->\n\n# Tier `%s`\n\n", name)

	b.WriteString("## Serving\n\n| setting | value | what it controls |\n|---|---|---|\n")
	fmt.Fprintf(&b, "| backend | `%s` | which `llama-swap.*.yaml` template renders |\n", dash(p.Backend))
	fmt.Fprintf(&b, "| ctx_size | %d | the served window (`--ctx-size`) |\n", p.CtxSize)
	if p.LongCtxSize > 0 {
		fmt.Fprintf(&b, "| long_ctx_size | %d | the LONG window served by the opt-in `-262k` twin seat (literal `--ctx-size`); window overflow routes here |\n", p.LongCtxSize)
	}
	fmt.Fprintf(&b, "| kv_type | `%s` | `--cache-type-k/v`, kept symmetric |\n", dash(p.KVType))
	fmt.Fprintf(&b, "| flash_attn | `%s` | `--flash-attn` (required for a q8_0 V cache) |\n", dash(p.FlashAttn))
	fmt.Fprintf(&b, "| resident_tier | `%s` | the model that stays hot; seeds the agent planner seat (agent_model) when it differs from the workhorse |\n", dash(p.ResidentTier))
	fmt.Fprintf(&b, "| agent_ctx_tokens | %d | the agent's `-ctx-tokens` compaction budget |\n", p.AgentCtxTokens)
	fmt.Fprintf(&b, "| 26B-A4B | %s | whether the 26B MoE is served, and where its experts live |\n", moe(p))
	if p.DualResident {
		b.WriteString("| dual_resident | `true` | two models stay resident; no shared exclusive swap group |\n")
	}

	b.WriteString(composesSection(p))

	// The seed is PARTITIONED before anything renders from it: only the media
	// subset may appear under the Media heading or count toward "this tier ships
	// media". Branching on raw seed EMPTINESS is how dual-gpu's text-only seed
	// ({agent_model}) deleted the honest NOT CONFIGURED prose and rendered a
	// "media bindings" table whose sole row was the agent seat — a false claim
	// the README's media column then repeated.
	mediaBase := mediaSeed(p.ConfigSeed)
	mediaMidHigh := mediaSeed(p.ConfigSeedMidHigh)

	b.WriteString(agentSeatSection(p))

	b.WriteString("\n## Media\n\n")
	if len(p.MediaSeats) > 0 {
		b.WriteString("This tier serves these media **seats** — models in its own llama-swap config, rendered\n" +
			"at install time. Each seat also produces the harness config binding that routes to it, so a\n" +
			"binding can never name a seat that was not rendered:\n\n" +
			"| seat | kind | binds | model | residency |\n|---|---|---|---|---|\n")
		for _, s := range p.MediaSeats {
			// The seat itself says which config key it writes; an rkllm seat with no
			// vision encoder is a chat model and writes none.
			bind := "—"
			if k := s.BindingKey(); k != "" {
				bind = "`" + k + "`"
			} else if s.Extra {
				bind = "— (extra)"
			} else if s.Kind == mediaseat.KindUpsampler {
				bind = "— (named by the family)"
			}
			fmt.Fprintf(&b, "| `%s` | %s | %s | `%s` | %s |\n", s.Name, s.Kind, bind, s.Model, s.Residency)
		}
		b.WriteString(extraSeatNote(p.MediaSeats))
		b.WriteString(rkllmSeatNote(p.MediaSeats))
		b.WriteString(upsamplerSeatNote(p.MediaSeats))
		b.WriteString("\nA seat still needs its weights on the box — model downloads stay out-of-band, as with\nevery seed.\n\n")
	}
	if len(mediaMidHigh) > 0 {
		b.WriteString("This tier's media bindings are **RAM-gated** (`config_seed_ram_mid_high`): the installer applies\n" +
			"them only when the detected `ram_tier` is `mid` or `high`, so the same tier on a low-RAM box\n" +
			"honestly serves text only.\n\n| key | value |\n|---|---|\n")
		keys := make([]string, 0, len(mediaMidHigh))
		for k := range mediaMidHigh {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			fmt.Fprintf(&b, "| `%s` | `%s` |\n", k, valueString(mediaMidHigh[k]))
		}
		b.WriteString("\n")
	}
	switch {
	case len(mediaBase) == 0 && len(mediaMidHigh) == 0 && len(p.MediaSeats) > 0:
		// Seats but no media seed: a real combination, and the seed branch below
		// would print an empty table under a heading claiming bindings exist.
		b.WriteString("It ships no file-backed media seed, so `generate_image` / `generate_video` /\n" +
			"`generate_audio` / `run_graph` report `NOT CONFIGURED` until an operator binds them.\n")
	case len(mediaBase) == 0 && len(mediaMidHigh) == 0:
		b.WriteString("**This tier ships no media configuration.** It serves text only until an operator binds\n" +
			"the media routes by hand, so `generate_image`, `generate_video`, `generate_audio` and\n" +
			"`run_graph` will report `NOT CONFIGURED` — or `BOUND-BUT-MISSING` where a shipped default\n" +
			"script path does not exist on the machine. Run `local-offload doctor` to see which.\n")
	case len(mediaBase) == 0:
		// RAM-gated only: the overlay table above IS the whole media story. Falling
		// through would print an empty `config_seed` table under a heading saying it
		// has bindings.
		b.WriteString("It ships no unconditional `config_seed` — the RAM-gated overlay above is the whole\nmedia binding for this tier.\n")
	default:
		b.WriteString("The installer seeds this tier's media bindings (`config_seed`):\n\n| key | value |\n|---|---|\n")
		keys := make([]string, 0, len(mediaBase))
		for k := range mediaBase {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			fmt.Fprintf(&b, "| `%s` | `%s` |\n", k, valueString(mediaBase[k]))
		}
		b.WriteString("\n`__OFFLOAD_HOME__` is replaced with the install root at render time.\n")
	}

	// Non-media seed keys render in their own clearly-labeled section — never
	// under the media heading. Overlay-sourced keys keep their RAM gate visible.
	// One row per (key, layer): a key an overlay REPLACES keeps its unconditional row beside the
	// gated one, because the unconditional value is what a box under the overlay's RAM tier keeps
	// (ampere-6's agent_model is the 4B on `min` and the spill seat on `low` and up). Rows follow
	// the order Resolve applies the layers in: base, then low/mid/high, then mid/high on top.
	type nonMediaRow struct {
		key, value string
		layer      int    // 0 = config_seed, 1 = config_seed_ram_low_up, 2 = config_seed_ram_mid_high
		gated      string // "" = unconditional; else the RAM tiers the row applies on
	}
	var nonMedia []nonMediaRow
	for k, v := range p.ConfigSeed {
		if !mediaSeedKey(k) {
			nonMedia = append(nonMedia, nonMediaRow{key: k, value: valueString(v)})
		}
	}
	for k, v := range p.ConfigSeedLowUp {
		if !mediaSeedKey(k) {
			nonMedia = append(nonMedia, nonMediaRow{key: k, value: valueString(v), layer: 1, gated: "`low`/`mid`/`high`"})
		}
	}
	for k, v := range p.ConfigSeedMidHigh {
		if !mediaSeedKey(k) {
			nonMedia = append(nonMedia, nonMediaRow{key: k, value: valueString(v), layer: 2, gated: "`mid`/`high`"})
		}
	}
	if len(nonMedia) > 0 {
		sort.Slice(nonMedia, func(i, j int) bool {
			if nonMedia[i].key != nonMedia[j].key {
				return nonMedia[i].key < nonMedia[j].key
			}
			return nonMedia[i].layer < nonMedia[j].layer
		})
		b.WriteString("\n## Installer-seeded config (non-media)\n\n" +
			"These `config_seed` keys are applied to a FRESH harness config exactly like the media\n" +
			"seed, but they bind no media route — the agent/cascade seats and per-node knobs live\n" +
			"here so they are never mistaken for a media capability:\n\n| key | value |\n|---|---|\n")
		for _, r := range nonMedia {
			mark := ""
			if r.gated != "" {
				mark = " (RAM-gated: applied on " + r.gated + " only)"
			}
			fmt.Fprintf(&b, "| `%s`%s | `%s` |\n", r.key, mark, r.value)
		}
	}

	if strings.TrimSpace(p.Notes) != "" {
		b.WriteString("\n## Operator notes\n\nRecorded with the profile — several are measurements from real hardware,\nincluding reasons a tempting change was deliberately not made.\n\n> " +
			strings.ReplaceAll(strings.TrimSpace(p.Notes), "\n", "\n> ") + "\n")
	}

	b.WriteString("\n## Capability report\n\nWhat this tier delivers on a SPECIFIC machine is a question only that machine can answer:\n\n```\nlocal-offload report --out capability-report.md\n```\n\n")
	if len(reports) == 0 {
		b.WriteString("No report is checked in for this tier yet. If you run this tier, yours is welcome —\nit is read-only output and it is how the tier gets documented for the next person.\n")
	} else {
		b.WriteString("Checked-in examples (real machines, read-only output):\n\n")
		for _, r := range reports {
			fmt.Fprintf(&b, "- [%s](reports/%s)\n", strings.TrimSuffix(r, ".md"), r)
		}
	}
	fmt.Fprintf(&b, "\n---\n\n[All tiers](README.md) · [profiles.json](../../setup/templates/profiles.json) · [installer](../systems/setup-installer.md)\n")
	return b.String()
}

// extraSeatNote explains the `extra` rows of a tier's seat table: rendered into llama-swap and
// reachable by name and alias, bound to no config key. "" when the tier declares none, so every
// other tier's page is unchanged.
func extraSeatNote(seats []mediaseat.Seat) string {
	var lines []string
	for _, s := range seats {
		if !s.Extra {
			continue
		}
		line := "- `" + s.Name + "`"
		if len(s.Aliases) > 0 {
			line += ", also answering to `" + strings.Join(s.Aliases, "`, `") + "`"
		}
		lines = append(lines, line)
	}
	if len(lines) == 0 {
		return ""
	}
	return "\nA seat marked `extra` is rendered into the llama-swap config and served by its name and aliases,\n" +
		"but writes no config key and is not counted by the one-writer rule: nothing routes to it by default,\n" +
		"and the seat above that binds the route keeps it. A caller reaches an extra by naming it. A rendered extra runs the harness\n" +
		"template's flag shape (--reasoning off, -ngl 99, the tier's KV type), which can differ from a hand-wired entry\n" +
		"for the same model, so measure the rendered form before treating it as that entry's replacement:\n\n" +
		strings.Join(lines, "\n") + "\n"
}

// upsamplerSeatNote explains the `upsampler` row of a tier's seat table: a text llama-server seat
// the flux3-klein image family calls before its render lease, bound to no config key because the
// key that names it is a per-family one. "" when the tier declares none, so every other tier's
// page is unchanged.
func upsamplerSeatNote(seats []mediaseat.Seat) string {
	var names []string
	for _, s := range seats {
		if s.Kind == mediaseat.KindUpsampler {
			names = append(names, "`"+s.Name+"`")
		}
	}
	if len(names) == 0 {
		return ""
	}
	return "\nAn `upsampler` seat (" + strings.Join(names, ", ") + ") is the FLUX 3 Klein prompt upsampler: a text-only llama-server seat the\n" +
		"flux3-klein image family calls before its render lease. It writes no config key: the key that names it is the\n" +
		"family's own `imagegen_upsampler`, and a flat key would change every other image family. Name it on the family (for\n" +
		"example `imagegen_families.flux3-klein.imagegen_upsampler`) once that family is bound on this node.\n"
}

// rkllmSeatNote describes the seats a table row cannot: an rkllm seat is not a llama.cpp
// model, so the columns above say nothing about how it runs. One line per seat carries
// the two settings the runtime is started with, its vision encoder when it has one, and
// the repeat-penalty default and the declared task set when the tier names them.
// "" when the tier declares none, so every other tier's page is unchanged.
func rkllmSeatNote(seats []mediaseat.Seat) string {
	var lines []string
	for _, s := range seats {
		if s.Kind != mediaseat.KindRKLLM {
			continue
		}
		line := fmt.Sprintf("- `%s`: window %d, `cpu_mask` `%s`", s.Name, s.CtxSize, s.EffectiveCPUMask())
		if s.VisionEncoder != "" {
			line += fmt.Sprintf(", vision encoder `%s`", s.VisionEncoder)
		}
		if s.RepeatPenalty != nil {
			line += fmt.Sprintf(", repeat penalty `%s` for a request that sends none", strconv.FormatFloat(*s.RepeatPenalty, 'g', -1, 64))
		}
		if len(s.Tasks) > 0 {
			line += ", serves `" + strings.Join(s.Tasks, "`, `") + "` only"
		}
		lines = append(lines, line)
	}
	if len(lines) == 0 {
		return ""
	}
	return "\nAn `rkllm` seat runs on the NPU through the Rockchip RKLLM runtime, not in llama.cpp. It is\n" +
		"started with its own window and a `cpu_mask` — the CPUs the runtime's host threads may use\n" +
		"(at least 3, the runtime refuses fewer than the SoC has NPU cores). A seat that declares\n" +
		"`tasks` serves only those: the runtime cannot constrain sampling, so a task that always\n" +
		"sends a grammar (`assess_image`) is left off. The node refuses the others at ack time and\n" +
		"publishes the set it serves, so a delegator places them elsewhere. The same runtime cannot\n" +
		"constrain decoding for the node's own pipeline either, so every `rkllm` seat is written into\n" +
		"`unconstrained_seats`: classify and extract run there from a prompt that states the JSON shape,\n" +
		"checked strictly, instead of a grammar. A seat that lists them in `tasks` opens the fleet text\n" +
		"lane (`text_tasks`); no tier does until measured data passes:\n\n" +
		strings.Join(lines, "\n") + "\n"
}

// mediaSeedKey reports whether a config_seed key binds a MEDIA route. The set
// mirrors the pipeline's own media-config vocabulary (internal/config,
// internal/mediacap): imagegen_*/videogen_*/musicgen_*/voicegen_* are the
// spawn-per-job media bindings; sdcpp_* + vae_mode are the sd.cpp image
// engine's binding family; inpaint_*/gen_edit_*/run_graph_* + comfy_dir +
// edit_python are the route keys mediacap itself derives CONFIGURED /
// NOT CONFIGURED from — a tier seeding any of those IS shipping media config,
// and filing them non-media would recreate the false-claim wart from the other
// side. Everything else the installer seeds (agent_model, agent_timeout_sec,
// escalation_model, reasoning_model, fleet_sampler, …) is harness CONFIG, not
// a media capability. TestMediaSeedKeyCoversMediacapRouteKeys pins this set
// against mediacap's route-deciding keys.
func mediaSeedKey(k string) bool {
	for _, p := range []string{
		"imagegen_", "videogen_", "musicgen_", "voicegen_", "sdcpp_",
		// the CT-49 iGPU engines: sd.cpp animate and audio.cpp voice/music
		"animategen_", "audiocpp_",
		"inpaint_", "gen_edit_", "run_graph_", "upscale_",
		// comfy_*: the ComfyUI install and its launch profile (comfy_dir,
		// comfy_cuda_device, comfy_dynamic_vram, comfy_extra_args) place every
		// ComfyUI route, so they belong on the Media heading.
		"comfy_",
		// the composition lane (ADR 0059): compose_script + the hyperframes_* install keys
		"compose_", "hyperframes_",
	} {
		if strings.HasPrefix(k, p) {
			return true
		}
	}
	return k == "vae_mode" || k == "edit_python"
}

// mediaSeed returns the subset of seed that binds media routes — the only
// subset the Media heading and the README media column may be built from.
func mediaSeed(seed map[string]any) map[string]any {
	out := map[string]any{}
	for k, v := range seed {
		if mediaSeedKey(k) {
			out[k] = v
		}
	}
	return out
}

func mediaSummary(seed map[string]any) string {
	if e, ok := seed["imagegen_engine"].(string); ok && e != "" {
		if f, ok := seed["imagegen_family"].(string); ok && f != "" {
			return fmt.Sprintf("`%s` (%s)", e, f)
		}
		return "`" + e + "`"
	}
	if f, ok := seed["imagegen_family"].(string); ok && f != "" {
		return "comfyui (" + f + ")"
	}
	// A tier whose lanes run on the CT-49 iGPU engines (no image engine, no ComfyUI): name them.
	if engines := igpuEngineSummary(seed); engines != "" {
		return engines
	}
	// A tier whose only media binding is the composition lane (ADR 0059) ships no image
	// engine — name the lane rather than a bare "yes" that reads as an image route.
	onlyCompose := len(seed) > 0
	for k := range seed {
		if !strings.HasPrefix(k, "compose_") && !strings.HasPrefix(k, "hyperframes_") {
			onlyCompose = false
		}
	}
	if onlyCompose {
		return "compose only"
	}
	return "yes"
}

// igpuEngineSummary names the CT-49 engines a seed binds ("" when it binds none): sdcpp video
// (a videogen_families entry with engine sdcpp) and animate, audiocpp voice and music.
func igpuEngineSummary(seed map[string]any) string {
	var parts []string
	var sdcpp []string
	if fams, ok := seed["videogen_families"].(map[string]any); ok {
		for _, f := range fams {
			if fb, ok := f.(map[string]any); ok && fb["engine"] == "sdcpp" {
				sdcpp = append(sdcpp, "video")
				break
			}
		}
	}
	if e, _ := seed["animategen_engine"].(string); e == "sdcpp" {
		sdcpp = append(sdcpp, "animate")
	}
	if len(sdcpp) > 0 {
		parts = append(parts, "`sdcpp` "+strings.Join(sdcpp, "+"))
	}
	var audio []string
	if e, _ := seed["voicegen_engine"].(string); e == "audiocpp" {
		audio = append(audio, "voice")
	}
	if e, _ := seed["musicgen_engine"].(string); e == "audiocpp" {
		audio = append(audio, "music")
	}
	if len(audio) > 0 {
		parts = append(parts, "`audiocpp` "+strings.Join(audio, "+"))
	}
	return strings.Join(parts, ", ")
}

func moe(p Profile) string {
	if !p.Include26B || p.MoE26B == "drop" || p.MoE26B == "" {
		return "dropped"
	}
	return "`" + p.MoE26B + "`"
}

func valueString(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case []any:
		parts := make([]string, 0, len(t))
		for _, e := range t {
			parts = append(parts, fmt.Sprint(e))
		}
		return strings.Join(parts, " ")
	case float64:
		if t == float64(int64(t)) {
			return fmt.Sprintf("%d", int64(t))
		}
		return fmt.Sprintf("%g", t)
	case map[string]any:
		// a nested seed object (videogen_families): compact JSON, keys sorted by encoding/json
		if b, err := json.Marshal(t); err == nil {
			return string(b)
		}
		return fmt.Sprint(v)
	default:
		return fmt.Sprint(v)
	}
}

func dash(s string) string {
	if s == "" {
		return "—"
	}
	return s
}

// agentSeatSection documents the tier's persistent vLLM agent seat. Until this existed the
// seat appeared only inside the tier's free-text notes, so the one thing a reader most needs
// about the agent lane — which model it is, how many cards it takes, and whether it has a
// cache server — was buried in prose and absent from every table.
func agentSeatSection(p Profile) string {
	var b strings.Builder
	b.WriteString("\n## Agent seat\n\n")
	if st := p.StrataSeat; st != nil {
		b.WriteString("This tier declares a primary **Strata** agent seat (`strata_seat`) — native Windows and Linux\n" +
			"CUDA binaries spawned directly by llama-swap (`local-offload install strata-seat --profile <tier>`\n" +
			"writes its run config). When Strata and its model weights are installed, it takes precedence over\n" +
			"vLLM and llama.cpp for `agent_model`.\n\n" +
			"| setting | value | what it controls |\n|---|---|---|\n")
		fmt.Fprintf(&b, "| id | `%s` | the llama-swap model id and `strata_seats` entry |\n", st.ID)
		if len(st.Aliases) > 0 {
			fmt.Fprintf(&b, "| aliases | `%s` | aliases llama-swap serves; `agent_model` binds the first |\n", strings.Join(st.Aliases, "`, `"))
		}
		fmt.Fprintf(&b, "| engine | `%s` | Strata binary (`strata` for GGUF / multi-GPU, `strata-q4-lite` for `.strata` packs) |\n", st.Engine)
		fmt.Fprintf(&b, "| model | `%s/%s` | primary weights under `models_dir` |\n", st.ModelDir, st.ModelFile)
		fmt.Fprintf(&b, "| ple_file | `%s` | Per-Layer Embedding n-gram table (`--ple-gguf`, kept in RAM/SSD) |\n", st.PLEFile)
		if st.Device != "" {
			fmt.Fprintf(&b, "| cards | `%s` | `CUDA_VISIBLE_DEVICES`, in PCI order |\n", st.Device)
		}
		if st.LayerSplit != "" {
			fmt.Fprintf(&b, "| layer_split | `%s` | `--layer-split` across the pinned cards |\n", st.LayerSplit)
		}
		fmt.Fprintf(&b, "| max_context | %d | served context window (`--max-context` / `--max-ctx`) |\n", st.MaxContext)
		fmt.Fprintf(&b, "| kv_type | `%s` | `--kv` precision |\n", st.EffectiveKVType())
		if st.Parallel > 0 {
			fmt.Fprintf(&b, "| parallel | %d | concurrent slots and llama-swap `concurrencyLimit` |\n", st.Parallel)
		}
		if st.MTPPath != "" {
			fmt.Fprintf(&b, "| mtp | `%s` | optional speculative draft layer (`qwen4_mtp`) |\n", st.MTPPath)
		}
		if st.VisionMMProj != "" {
			mode := "CPU (0 VRAM)"
			if st.VisionGPU {
				mode = "GPU"
			}
			fmt.Fprintf(&b, "| vision | `%s` (%s) | multimodal projector (`strata-vision` + `--vision`) |\n", st.VisionMMProj, mode)
		}
		fmt.Fprintf(&b, "| ttl | %d | idle window before llama-swap stops the engine and frees VRAM (INV-2) |\n", st.EffectiveTTL())
		fmt.Fprintf(&b, "| fallback | `%s` | seat served when Strata or weights are absent |\n", dash(st.Fallback))
		if p.VLLMSeat == nil {
			b.WriteString(budgetPolicyNote(p))
			return b.String()
		}
		b.WriteString("\n### Secondary vLLM seat\n\n")
	}
	s := p.VLLMSeat
	if s == nil {
		b.WriteString("This tier declares no persistent vLLM agent seat: the agent lane runs on the\n" +
			"llama.cpp seat named by `agent_model` above, in the tier's own llama-swap config.\n")
		b.WriteString(budgetPolicyNote(p))
		return b.String()
	}
	b.WriteString("This tier declares a persistent **vLLM** agent seat, and the installer RENDERS it — the\n" +
		"llama-swap entry, the start/stop wrappers and the harness `agent_model` binding all derive from\n" +
		"one declaration, so the seat and the lane routing to it cannot disagree.\n\n" +
		"| setting | value | what it controls |\n|---|---|---|\n")
	fmt.Fprintf(&b, "| id | `%s` | the llama-swap model id, `--served-model-name`, and what `agent_model` binds to |\n", s.ID)
	fmt.Fprintf(&b, "| cards | `%s` | `CUDA_VISIBLE_DEVICES`, in PCI order |\n", dash(s.Device))
	fmt.Fprintf(&b, "| tensor_parallel | %d | `--tensor-parallel-size`; tensor x pipeline must equal how many cards are listed |\n", s.TensorParallel)
	if s.PipelineParallel > 1 {
		fmt.Fprintf(&b, "| pipeline_parallel | %d | `--pipeline-parallel-size`: the model is split across the cards in listed order |\n", s.PipelineParallel)
		fmt.Fprintf(&b, "| layer_partition | `%s` | layers per pipeline stage (`VLLM_PP_LAYER_PARTITION`), in card order |\n", dash(s.LayerPartition))
	}
	b.WriteString(kvPoolRow(s.KVCacheMemoryBytes))
	fmt.Fprintf(&b, "| max_model_len | %d | the served window |\n", s.MaxModelLen)
	fmt.Fprintf(&b, "| gpu_memory_utilization | %s | the engine's share of the card — chosen WITH the seat's co-residents in mind, not alone |\n", utilization(s.GPUMemoryUtilization))
	fmt.Fprintf(&b, "| max_num_seqs | %d | the engine's concurrency, and the entry's `concurrencyLimit` |\n", s.MaxNumSeqs)
	b.WriteString(batchedTokensRow(s.MaxBatchedTokens, "the engine's per-step token budget (`--max-num-batched-tokens`); with the sequence count it sizes the workspace the profiled share must cover, so it is a co-residency lever beside utilization"))
	fmt.Fprintf(&b, "| kv_cache_dtype | `%s` | KV precision — backend-dependent, not free everywhere |\n", dash(s.KVCacheDtype))
	fmt.Fprintf(&b, "| ttl_seconds | %d | idle window before the seat unloads and frees its cards |\n", s.TTLSeconds)
	fmt.Fprintf(&b, "| launch | `%s` | which artifact set starts it |\n", dash(s.Launch))
	fmt.Fprintf(&b, "| fallback | `%s` | the llama.cpp seat a box WITHOUT the vLLM venv serves instead |\n", dash(s.Fallback))
	if s.Launch == vllmseat.LaunchWindowsWSL {
		// The Windows installer binds the fallback seat (setup/install.ps1), so this launch's seat is
		// produced by the one command that renders it, from inputs only the box knows.
		b.WriteString("\nThis seat starts through **WSL** (`windows-wsl`). The Windows installer binds the fallback seat; " +
			"`local-offload install vllm-seat --profile <this tier>` renders this seat's env file and the Windows scripts that start it, " +
			"from the box's own `--distro`, `--venv` and `--hf-home` (paths inside the distro), `--lmcache-overlay` (required with fp8 KV " +
			"and a cache server) and `--host-prefix`. See [the operator guide](../OPERATOR-GUIDE.md); parity with a running box is a diff " +
			"of its seat env against that render.\n")
	}
	if c := s.CacheServer; c != nil {
		b.WriteString("\n### Cache server\n\nThis seat is backed by a KV **cache server**: a context that leaves VRAM comes back from\n" +
			"the store instead of being recomputed, and it survives a seat swap.\n\n| setting | value |\n|---|---|\n")
		fmt.Fprintf(&b, "| store | `%s` |\n", c.StoreName())
		fmt.Fprintf(&b, "| address | `%s` |\n", c.Address)
		fmt.Fprintf(&b, "| chunk_size | %d — must equal the engine's unified block size at this KV dtype |\n", c.ChunkSize)
		fmt.Fprintf(&b, "| l1_staging_gb | %d |\n", c.EffectiveL1StagingGB())
		fmt.Fprintf(&b, "| key_prefix | `%s` |\n", c.KeyPrefix)
		if c.MinMBPS > 0 {
			fmt.Fprintf(&b, "| min_mbps | %d — below this the seat DEGRADES to the same-box L1 tier, loudly (0.115.1); it never refuses to start |\n", c.MinMBPS)
		}
		b.WriteString("\nThe store is a second device and stays **optional**: a box without one runs the seat on\n" +
			"VRAM plus the L1 staging buffer.\n")
	} else if r := strings.TrimSpace(s.StorelessReason); r != "" {
		b.WriteString("\n### Cache server\n\n" + storelessNote(r))
	}
	if s.AgentMaxTokens > 0 || s.AgentThinking != "" || s.AgentSampling != nil || s.AgentTimeoutSec > 0 || s.AgentSeatTokS > 0 {
		b.WriteString("\n### Bound lane\n\nWhen this seat is the box's agent lane, the loop runs it at the settings it was\n" +
			"measured at (ADR 0049 Amendment 3) — the installer binds these beside `agent_model`; the\n" +
			"tier's `config_seed` values stay for the fallback seat.\n\n| setting | value |\n|---|---|\n")
		if s.AgentMaxTokens > 0 {
			fmt.Fprintf(&b, "| agent_max_tokens | %d |\n", s.AgentMaxTokens)
		}
		if s.AgentThinking != "" {
			fmt.Fprintf(&b, "| agent_thinking | `%s` |\n", s.AgentThinking)
		}
		if s.AgentSampling != nil {
			fmt.Fprintf(&b, "| agent_sampling | %s |\n", s.AgentSampling.Summary())
		}
		if s.AgentTimeoutSec > 0 {
			fmt.Fprintf(&b, "| agent_timeout_sec | %d |\n", s.AgentTimeoutSec)
		}
		if s.AgentSeatTokS > 0 {
			fmt.Fprintf(&b, "| agent_seat_tok_s | %.2f — seeds the D-03 auto wall until the seat-rates store has a sample |\n", s.AgentSeatTokS)
		}
	}
	if s.Measured != "" {
		fmt.Fprintf(&b, "\n> %s\n", s.Measured)
	}
	b.WriteString(extraSeatsSection(p))
	return b.String()
}

// budgetPolicyNote is the paragraph a tier carrying `agent_budget_policy: "loop-default-chosen"`
// (register D-24, decision D8) adds to its agent-seat section, and "" for every other tier, whose
// page is unchanged. It says the budget is the loop default BY CHOICE and that the figure is
// chosen and not measured: a page with no budget on it reads as "unlimited" or "measured
// elsewhere". A tier that declares a vLLM seat cannot carry the marker (the guard in
// agent_budget_policy_test.go refuses it: a thinking seat must seed a number), so only the
// no-vLLM-seat branch of agentSeatSection calls this.
func budgetPolicyNote(p Profile) string {
	if p.AgentBudgetPolicy == "" {
		return ""
	}
	return "\n**Completion budget: the loop default, chosen and not measured.** This tier binds an agent model,\n" +
		"seeds no `agent_max_tokens` and sets `agent_budget_policy: " + p.AgentBudgetPolicy + "`, so its agent runs at the loop's\n" +
		"default of 1,024 completion tokens on purpose. No seat window has measured a budget for this tier's\n" +
		"agent seat, and a model that thinks spends its reasoning inside the budget, so the right number is a\n" +
		"property of the seat. When one is measured, seed `agent_max_tokens` and delete the marker (the guard\n" +
		"in `agent_budget_policy_test.go` refuses both together).\n"
}

// storelessNote states that a seat is deliberately without a cache server, and why. The
// reason is the tier's own recorded measurement, carried verbatim into the seat's
// `kv_cache_server` binding, so the page and the config cannot say different things.
func storelessNote(reason string) string {
	return "This seat is deliberately **storeless**: it runs on VRAM plus the L1 staging buffer, with no L2 store\n" +
		"behind it. The tier seeds the binding with the reason below, so `local-offload doctor` prints a\n" +
		"storeless-OK line for the seat instead of failing it for a missing binding (ADR 0045).\n\n" +
		"> " + strings.ReplaceAll(reason, "\n", "\n> ") + "\n"
}

// extraSeatsSection documents the tier's further vLLM seats: on-demand seats beside the
// lane seat on the same card, each backing a layer of its own. "" for every tier that
// declares none, so their pages are unchanged.
func extraSeatsSection(p Profile) string {
	if len(p.ExtraVLLMSeats) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("\n### Extra vLLM seats\n\n" +
		"These seats are served on demand beside the agent-lane seat above, on the same card (ADR 0048\n" +
		"Amendment 2). None of them is the agent lane: `agent_model` stays the lane seat, and each is reached by\n" +
		"name, through the layer that names it. When the box has the venv, a seat's weights and the seat's two\n" +
		"wrapper scripts, the installer renders its llama-swap entry and seeds its `vllm_seats` roster entry, its\n" +
		"`kv_cache_server` binding and its layer; without any of them the seat, its binding and its layer are all\n" +
		"absent, never half-declared. Every vLLM seat of a tier is rendered as an ALTERNATIVE of the others (each\n" +
		"is sized to most of the card, so two cannot be loaded together). The seat's systemd unit, its wrapper\n" +
		"scripts (named after the unit: `<unit>-run.sh`, `<unit>-cmd.sh`, `<unit>-cmdstop.sh`) and its polkit rule\n" +
		"are the operator's step: its launch line carries flags the shared unit template cannot express. That is\n" +
		"why the scripts are also the seat's prerequisite: llama-swap does not check that an entry's command\n" +
		"exists, so a seat advertised without them would fail only when a contract asked for it.\n")
	for _, e := range p.ExtraVLLMSeats {
		fmt.Fprintf(&b, "\n#### `%s`\n\n| setting | value | what it controls |\n|---|---|---|\n", e.ID)
		fmt.Fprintf(&b, "| id | `%s` | the llama-swap model id, `--served-model-name`, and what a layer seat names |\n", e.ID)
		if len(e.Aliases) > 0 {
			fmt.Fprintf(&b, "| aliases | `%s` | the other names that reach the seat (rewritten to the id) |\n", strings.Join(e.Aliases, "` / `"))
		}
		fmt.Fprintf(&b, "| unit | `%s` | the systemd unit the operator installs; llama-swap starts and stops it on demand |\n", e.Unit)
		fmt.Fprintf(&b, "| cards | `%s` | `CUDA_VISIBLE_DEVICES`; must be the lane seat's cards |\n", dash(e.Device))
		fmt.Fprintf(&b, "| max_model_len | %d | the served window |\n", e.MaxModelLen)
		b.WriteString(kvPoolRow(e.KVCacheMemoryBytes))
		fmt.Fprintf(&b, "| gpu_memory_utilization | %s | the engine's share of the card |\n", utilization(e.GPUMemoryUtilization))
		fmt.Fprintf(&b, "| max_num_seqs | %d | the engine's concurrency, and the entry's `concurrencyLimit` |\n", e.MaxNumSeqs)
		b.WriteString(batchedTokensRow(e.MaxBatchedTokens, "the engine's per-step token budget (`--max-num-batched-tokens`)"))
		fmt.Fprintf(&b, "| kv_cache_dtype | `%s` | KV precision |\n", dash(e.KVCacheDtype))
		fmt.Fprintf(&b, "| tool_call_parser / reasoning_parser | `%s` / `%s` | per model family, and not optional for an agent-shaped seat |\n", dash(e.ToolCallParser), dash(e.ReasoningParser))
		fmt.Fprintf(&b, "| ttl_seconds | %d | idle window before the seat unloads and frees the card |\n", e.TTLSeconds)
		if c := e.CacheServer; c != nil {
			fmt.Fprintf(&b, "| cache server | `%s` at `%s` | the store behind this seat |\n", c.StoreName(), c.Address)
		} else if r := strings.TrimSpace(e.StorelessReason); r != "" {
			b.WriteString("\n**Cache server:** none.\n\n" + storelessNote(r))
		}
		if e.Measured != "" {
			// Labelled, because a quote directly after the storeless reason's quote would read as
			// one block: two different records, the cache-server decision and the seat's operating point.
			fmt.Fprintf(&b, "\n**Measured.**\n\n> %s\n", e.Measured)
		}
	}
	return b.String()
}

// composesSection renders the composite declaration: which tiers this box is a
// complete instance of, and the device layers work is routed to. It exists
// because a reader of the page otherwise sees ONE tier and a note claiming the
// box is three — the table is where that claim has to be checkable.
func composesSection(p Profile) string {
	if len(p.Composes) == 0 && len(p.Layers) == 0 {
		return ""
	}
	var b strings.Builder
	if len(p.Composes) == 0 {
		// A layers-only tier (one device, several seats served in turn) composes no other tier,
		// so the heading that says "Composes" would claim a composition it does not have.
		b.WriteString("\n## Layers\n\n" +
			"This tier declares device LAYERS (ADR 0052) on the card(s) it already has: the layer decides which seat\n" +
			"serves a task, and a layer's seat is seeded only while the box actually runs it.\n\n")
	} else {
		b.WriteString("\n## Composes\n\n")
	}
	if len(p.Composes) > 0 {
		b.WriteString("This box is a COMPLETE instance of each of these tiers at once (ADR 0052) — it does not\n" +
			"merely resemble them, and the fleet reads one capacity row per layer rather than one per box:\n\n")
		for _, id := range p.Composes {
			fmt.Fprintf(&b, "- [`%s`](%s.md)\n", id, id)
		}
		b.WriteString("\n")
	}
	if len(p.Layers) == 0 {
		return b.String()
	}
	b.WriteString("Placement decides per task which LAYER and seat serve it, and records that decision on\n" +
		"every result (`placed`). A layer marked dormant is declared but never routed to until the\n" +
		"operator enables it; an opt-in layer is entered only on an explicit ask, under its guards.\n\n" +
		"| layer | tier | devices | seats | guards | state |\n|---|---|---|---|---|---|\n")
	for _, l := range p.Layers {
		var seats []string
		for _, s := range l.Seats {
			switch {
			case s.Model != "":
				seats = append(seats, fmt.Sprintf("%s → `%s` (device %s%s%s)", s.Role, s.Model, dash(s.Device), window(s.CtxTokens), inflight(s.MaxInflight)))
			case len(s.ModelMap) > 0:
				var routes []string
				for _, route := range sortedKeys(s.ModelMap) {
					routes = append(routes, fmt.Sprintf("%s → `%s`", route, s.ModelMap[route]))
				}
				seats = append(seats, fmt.Sprintf("%s (device %s): %s", s.Role, dash(s.Device), strings.Join(routes, ", ")))
			case s.Role == "agent":
				// A bare agent seat is the tier's vLLM seat, filled at seed time
				// so the seat's numbers live in exactly one place.
				where := ""
				if s.Device != "" {
					where = fmt.Sprintf(" (device %s)", s.Device)
				}
				seats = append(seats, fmt.Sprintf("%s → the tier's vLLM seat%s", s.Role, where))
			default:
				// The cascade's router rung names no model of its own: it routes to
				// whichever rung the call's route key resolves to on this layer.
				seats = append(seats, fmt.Sprintf("%s (device %s) — the cascade's own rungs", s.Role, dash(s.Device)))
			}
		}
		state := "active"
		switch {
		case l.Dormant:
			state = "**dormant** (operator enables)"
		case l.OptIn:
			state = "opt-in"
		}
		guards := dash(strings.Join(l.Guards, ", "))
		if l.DisplayFloorGiB > 0 {
			guards += fmt.Sprintf(" (display device %s, floor %.0f GiB)", dash(l.DisplayDevice), l.DisplayFloorGiB)
		}
		fmt.Fprintf(&b, "| `%s` | `%s` | %s | %s | %s | %s |\n",
			l.Name, dash(l.Tier), "`"+strings.Join(l.Devices, "` / `")+"`", strings.Join(seats, "<br>"), guards, state)
	}
	return b.String()
}

// utilization renders a seat's gpu_memory_utilization as declared. Two decimals where two suffice (every page
// that printed 0.90 or 0.85 keeps doing so, byte for byte); a value that needs a third digit prints it, because
// %.2f turns the 35B seat's measured 0.855 into 0.85, the point it was moved off (ADR 0049 Amendment 6).
func utilization(u float64) string {
	if math.Abs(u*100-math.Round(u*100)) < 1e-9 {
		return fmt.Sprintf("%.2f", u)
	}
	return strconv.FormatFloat(u, 'f', -1, 64)
}

// kvPoolRow renders a seat's fixed KV pool (`--kv-cache-memory-bytes`) as a table row, and nothing for a seat
// that sizes its pool by utilization: a "0" there would read as a measured zero. The row says what the pin does
// to the utilization beside it, because that is the knob a reader reaches for first (ADR 0049 Amendment 6,
// register A-129).
func kvPoolRow(n int64) string {
	if n <= 0 {
		return ""
	}
	return fmt.Sprintf("| kv_cache_memory_bytes | %d | a FIXED KV pool per card (`--kv-cache-memory-bytes`) instead of a profiled share, so vLLM ignores `gpu_memory_utilization` while it is set: a utilization-sized pool is measured during startup profiling, and a cold compile cache or another model loading in that window can shrink it below one request and fail the start (register A-129); on a display card it is also how the desktop keeps its room |\n", n)
}

// batchedTokensRow renders a seat's declared batch budget (vLLM max_num_batched_tokens) as a table row, and nothing
// for a seat that declares none: a "0" there would read as a measured zero. ADR 0049 Amendment 5 (register A-122b)
// made it one of the three levers the ampere-16 co-residency guard pins, so the page that states the operating
// point states all three.
func batchedTokensRow(n int, what string) string {
	if n <= 0 {
		return ""
	}
	return fmt.Sprintf("| max_num_batched_tokens | %d | %s |\n", n, what)
}

// inflight renders a seat's declared concurrency (vLLM max_num_seqs) for the layer table,
// and nothing for a seat that declares none (a llama.cpp seat is never saturated by count).
func inflight(n int) string {
	if n <= 0 {
		return ""
	}
	return fmt.Sprintf(", %d in flight", n)
}

// window renders a seat's declared context window for the layer table, and
// nothing at all for a seat that declares none (a router rung, a media seat) —
// a "0" there would read as a measured zero.
func window(ctx int) string {
	if ctx <= 0 {
		return ""
	}
	return fmt.Sprintf(", window %d", ctx)
}

// sortedKeys keeps a model_map's routes in a stable order so the generated page
// is byte-identical run to run (Go map iteration is not).
func sortedKeys(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
