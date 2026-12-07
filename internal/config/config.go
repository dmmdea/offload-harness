// Package config loads harness configuration.
package config

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/dmmdea/offload-harness/internal/callscope"
	"github.com/dmmdea/offload-harness/internal/core"
	"github.com/dmmdea/offload-harness/internal/gpugen"
	"github.com/dmmdea/offload-harness/internal/gpulease"
	"github.com/dmmdea/offload-harness/internal/modelaffinity"
	"github.com/dmmdea/offload-harness/internal/netguard"
	"github.com/dmmdea/offload-harness/internal/seatinflight"
	"github.com/dmmdea/offload-harness/internal/wslcache"
)

// PipelineSpec describes one externally-provided pipeline CLI this node can run
// as a fleet task (Task 4: config surface for pipeline jobs — the CMP scene-swap
// pipeline is the first consumer, but this type is deliberately generic). The
// map key under Config.Pipelines is the task_type dispatched to reach it (e.g.
// "scene-swap"); nothing about this struct is CMP-specific. A well-formed entry
// example (see the pipelines doc comment on Config for the full JSON):
//
//	"scene-swap": {
//	  "script": "D:/pipelines/creative-marketing-pipelines/scripts/run-scene-swap.mjs",
//	  "workdir": "D:/pipelines/creative-marketing-pipelines",
//	  "timeout_sec": 2400,
//	  "artifacts": ["final.png", "qa-report.json"],
//	  "max_ref_mb": 24
//	}
type PipelineSpec struct {
	// Script is the absolute path to the CLI entry (a node script). Required —
	// Load() rejects an entry whose script is empty.
	Script string `json:"script"`
	// Workdir is the cwd for the child process (the pipeline repo root).
	// Required and absolute — Load() rejects an entry whose workdir is empty or relative
	// (a leading "~/" is expanded first).
	Workdir string `json:"workdir"`
	// TimeoutSec bounds one run of this pipeline. Required, > 0 — this is a
	// PER-PIPELINE timeout (NOT imagegen's shared 720s default): a scene-swap
	// job needs its own ceiling (ComfyUI cold-start + a full generative
	// composite can run long).
	TimeoutSec int `json:"timeout_sec"`
	// Artifacts lists the bare filenames this pipeline writes inside the job's
	// out dir; the first entry is the primary result (becomes final_path /
	// artifacts[0] downstream). Required, non-empty.
	Artifacts []string `json:"artifacts"`
	// IngressAllow lists extra "host:port" pairs allowed for this pipeline's
	// image-ref downloads, beyond the tailnet CGNAT default (100.64.0.0/10).
	// Empty = the default allowlist only.
	IngressAllow []string `json:"ingress_allow,omitempty"`
	// MaxRefMB caps a single downloaded image ref in MB. 0/negative = 24 (read
	// via RefCapMB(), never this field directly).
	MaxRefMB int `json:"max_ref_mb,omitempty"`
}

// valid reports whether p has the fields required to run as a fleet task
// PRESENT — script, workdir, a positive timeout_sec, and at least one
// artifact. It is a NECESSARY SUBSET of what validatePipelines enforces at
// Load() time, not the same rule set: validatePipelines additionally
// requires script to be an absolute path, every artifact to be a bare
// filename (no "/" or "\"), and max_ref_mb to be >= 0 — checks this method
// deliberately omits, since those exist to fail a hand-authored config file
// loudly at load time, not to gate a Config a caller assembled directly in
// memory. Exported methods (PipelineNames, PipelinesConfigured) re-check this
// so such a Config never advertises a route missing a required field — it is
// NOT a guarantee the route would also pass validatePipelines.
func (p PipelineSpec) valid() bool {
	return strings.TrimSpace(p.Script) != "" &&
		strings.TrimSpace(p.Workdir) != "" &&
		p.TimeoutSec > 0 &&
		len(p.Artifacts) > 0
}

// RefCapMB returns the effective per-ref download cap for this pipeline, in MB:
// MaxRefMB when positive, else 24 (a scene-swap job pulls a handful of PNGs,
// not a video — 24MB comfortably covers that with margin).
func (p PipelineSpec) RefCapMB() int {
	if p.MaxRefMB <= 0 {
		return 24
	}
	return p.MaxRefMB
}

// Config controls endpoint, model, thresholds, and storage paths.
type Config struct {
	// Endpoint is the llama-server base URL (e.g. http://127.0.0.1:11436).
	Endpoint string `json:"endpoint"`
	// CompletionPath is the native completion route used to pass a GBNF grammar.
	CompletionPath string `json:"completion_path"`
	// SeatEndpoints maps a model seat (the exact llama-swap model id or alias a
	// call names) to a REMOTE OpenAI-compatible base URL serving that model —
	// Phase A of multi-node delegation: {"node-c-e4b": "http://node-c:11436"}
	// makes every completion for that seat resolve to <node-c>'s llama-swap
	// instead of Endpoint, with zero job machinery. Empty/absent = every seat
	// stays on Endpoint, byte-identical to a pre-seat build (pinned by test).
	// Values are vetted TWICE to hold the never-cloud rule (ADR 0001): at load
	// by netguard.TailnetURL (loopback, 100.64.0.0/10 literals, dotless MagicDNS
	// names, or hosts under the house tailnet suffix — anything else fails the
	// load loudly, naming the key), and at every dial by netguard.SafeTransport
	// (the RESOLVED address must be loopback/tailnet — the DNS-rebinding guard
	// a load-time string check cannot provide).
	// TailnetSuffix is the operator's OWN tailnet DNS zone (e.g. "tailnnnnnn.ts.net"),
	// the one netguard.TailnetURL admits dotted hostnames under. It lives in config
	// rather than compiled into the binary because this is a public repo: one
	// operator's zone is private to them and wrong for everyone else. Empty is
	// FAIL-CLOSED and is the default — loopback, 100.64.0.0/10 literals and dotless
	// MagicDNS names still pass, a dotted tailnet FQDN does not. A generic ".ts.net"
	// rule is deliberately NOT the fallback: it would admit ANY tailnet's
	// Funnel-published hostname, i.e. a public-internet endpoint wearing a
	// tailnet-looking name.
	TailnetSuffix string `json:"tailnet_suffix,omitempty"`
	// TailnetSuffixes are MORE tailnet DNS zones netguard.TailnetURL admits dotted
	// hostnames under, beside tailnet_suffix (ADR 0074). Tailscale names a node shared in
	// from another tailnet under the SHARER's zone and nowhere else, so a delegator that
	// takes such a node by name needs that zone listed; before this list the only form
	// that passed was the node's raw tailnet CGNAT-range address. Every entry is a zone the
	// operator names on purpose, normalized like tailnet_suffix and refused at load when
	// it is not a DNS zone; empty (the default) adds none. It does NOT loosen the dial
	// gate, which still refuses any name that resolves outside loopback and
	// the tailnet CGNAT range, and it is not a generic ".ts.net" rule.
	TailnetSuffixes []string          `json:"tailnet_suffixes,omitempty"`
	SeatEndpoints   map[string]string `json:"seat_endpoints,omitempty"`
	// CascadeRemoteLanes maps a model seat (same key rule as SeatEndpoints) to a
	// remote OpenAI-compatible base URL that ALSO serves that model — the
	// busy-aware failover lane for the daily cascade (roast delta 7), distinct
	// from SeatEndpoints' static always-remote pin: a lane is consulted per call
	// and taken only while this box would make the call WAIT — the machine-wide
	// GPU lease is held, or another model holds the local llama-swap and a swap
	// to this one would queue behind its in-flight requests (register C-41: the
	// mutually-exclusive interactive set means every cascade tier needs a swap
	// while an agent seat is loaded, and the tier used to sit there until its own
	// HTTP deadline) — AND a cached roster probe confirms the lane serves the
	// model; every other call stays on Endpoint. Quality-identical models only — the SAME model id served
	// remotely, never a downgrade: routing never changes WHICH model answers,
	// only WHERE. Empty/absent = the cascade never leaves this box. Values are
	// vetted by the same double guard as SeatEndpoints: netguard.TailnetURL at
	// load (naming the key) and the SafeTransport dial gate on every request.
	CascadeRemoteLanes map[string]string `json:"cascade_remote_lanes,omitempty"`
	// CascadeSeatGuard keeps a Tier-1 cascade call (summarize / classify /
	// extract / triage) from EVICTING a loaded vLLM seat (internal/seatguard):
	// while a seat `vllm_seats` declares is loaded on this box, a rung whose
	// load llama-swap's own routing (serving_config_path: matrix sets or
	// groups) says would unload that seat is served off this box through its
	// cascade_remote_lanes lane when one is resident, and otherwise by the
	// loaded seat itself (a vLLM seat is an eligible cascade rung since D-129).
	// Measured cost of the eviction it prevents on the reference box: a 3–5
	// minute cold load and the loss of the seat's whole prefix cache in the
	// middle of a long session. With no vLLM seat loaded, or none declared,
	// the cascade is exactly what it was. *bool because the guard defaults ON
	// and an absent key must not read as an opt-out; false switches it off.
	CascadeSeatGuard *bool `json:"cascade_seat_guard,omitempty"`
	// Model is the default workhorse (E4B) — used for summarize/extract and as
	// the fallback for any task without a specific route. Empty = dedicated server.
	Model string `json:"model"`
	// TriageModel serves the fast tier (triage/classify). Empty = use Model.
	// NOTE on 8GB: the tiers are swap-exclusive, so routing a few triages to a
	// cold E2B costs a model swap; for latency-critical mixed workloads set this
	// to "" (let E4B handle triage) or batch same-tier calls.
	TriageModel string `json:"triage_model"`
	// EscalationModel is tried once when the primary defers (validation fail / low
	// confidence) BEFORE deferring to Opus. Empty = no escalation (defer directly).
	EscalationModel string `json:"escalation_model"`
	// ReasoningModel is the terminal LOCAL tier (grammar tasks only): after the whole
	// cascade defers, a thinking model gets one shot under a think-wrapped grammar
	// (gbnf.WrapThinking) to reclaim the deferral before falling through to Opus. Run
	// it thinking-OFF — the grammar, not the chat template, supplies the <think> span.
	// Empty = no reasoning tier (defer straight to Opus, the prior behavior).
	ReasoningModel string `json:"reasoning_model,omitempty"`
	// AgentModel is the coding agent's PLANNER seat (single-loop agent_run / local-agent).
	// Empty = the planner falls back to Model, the pre-seat behavior — and the chain
	// stays LIVE: nothing may materialize the fallback into this field at rest.
	// Distinct from Model on purpose: the cascade's economics want the small fast
	// workhorse; the agent's judgment wants the strongest model the tier serves. Seeded
	// per tier (derived from the tier row's resident_tier when the two differ). The
	// two-tier seats are NOT this key (architect=EscalationModel, editor=Model), and
	// the agent's in-loop offload cascade stays on Model.
	AgentModel string `json:"agent_model,omitempty"`
	// AgentProfile is this box's DEFAULT agent tool profile — the one the loop uses
	// when the caller names none. Empty = "general", the pre-key behavior, and the
	// chain stays LIVE exactly like AgentModel: nothing may materialize the fallback
	// into this field at rest.
	//
	// It exists because "general" is a MEASURED trap on a small planner. general
	// advertises every enabled tool with no tuned prompt and no exemplars; on the
	// ampere-6 reference box (RTX 3050 6GB) the SAME model on the SAME contract
	// scored 0% under general — twelve steps burned calling tools, zero output bytes
	// — and 72% under a narrowed profile. That is the single largest factor measured
	// on that tier, larger than the choice of model. The house recorded it
	// qualitatively in July 2026 as ampere-6 "decision 8, never enforced in config";
	// this key is the enforcement.
	//
	// Per-tier because it is a property of the SEAT's capability, not of the task: a
	// 27B planner handles the full tool set, a 4B does not. The caller's explicit
	// profile always wins, so a box seeded "research" can still run an edit task with
	// --profile edit. An unknown name here NEVER silently falls back to the one
	// configuration measured to fail — it fails by name. Where that surfaces differs
	// by door, so be precise: `local-agent` exits 2 before any network work, `doctor`
	// reports it, and `tierseed` refuses it at tier-authoring time; the MCP `agent_run`
	// door returns a per-call defer naming the valid profiles, because a long-lived
	// server must not die on a config it can report instead.
	AgentProfile string `json:"agent_profile,omitempty"`
	// AgentEnvRules is this seat's environment-rule table (ADR 0036): the closed
	// vocabulary of interceptors the agent loop runs every tool call through —
	// deny/allow tools, per-tool call caps, numeric argument caps, an
	// observation size cap, strip patterns, error rewrites. nil = no hooks, the
	// pre-key loop byte-for-byte. Per box because it is a property of the SEAT
	// (what a 4B needs is not what a 27B needs); the rigger proposes edits to
	// it, an operator applies them. Validated at every door that builds a loop.
	AgentEnvRules *core.AgentEnvRules `json:"agent_env_rules,omitempty"`
	// AgentSeedContextReads (0.113.24, ADR 0036 P2): when true, a grounded
	// contract run on THIS box gets one read_file setup action per context doc
	// prepended to the contract's own setup_actions (core.SeedContextReads),
	// so the model's first turn already holds the documents the node wrote
	// into the read root instead of spending its first two steps finding
	// them (the corpus's dominant 4B failure shape). Node-side because the
	// node, not the delegator, knows the file names. Off by default until the
	// A/B on the seat says otherwise; a property of the seat like the rules.
	AgentSeedContextReads bool `json:"agent_seed_context_reads,omitempty"`
	// Update configures `local-offload update` (docs/systems/update.md): the release channel, each component's
	// live path, how the llama-swap daemon restarts, and the smoke gate. Every key is optional; nil/absent = the
	// verb's own defaults. The verb reads the same object itself (internal/update.FileConfig); it is declared here so
	// the key is a known one and the typed config carries it.
	Update *UpdateConfig `json:"update,omitempty"`
	// KVCacheServers is the OPTIONAL "cache server" tier: a second machine's RAM
	// behind LMCache MP, bound ONE BINDING PER vLLM SEAT (see kvcacheserver.go and
	// kvcacheservers.go). Empty = no tier, the pre-key behavior; nothing in the
	// install depends on it. The pre-0.121 single object still decodes, as a
	// one-element list.
	KVCacheServers KVCacheServers `json:"kv_cache_server,omitempty"`
	// VLLMSeats names the llama-swap seats on THIS box served by a vLLM engine —
	// the box's vLLM roster, and the only thing that can say which seats the
	// cache-server gate applies to. It is declared rather than sniffed because
	// /v1/models reports model ids, not engines: a llama.cpp cascade seat and a vLLM
	// seat are indistinguishable there, and the cascade deliberately STAYS on
	// llama.cpp (Gemma-4 hybrids crash LMCache's V2 path, upstream #4263), so a
	// sniffed roster would fail doctor on every seat that must never have a store.
	// Empty = this box runs no vLLM seat and the gate is inert, which is the default
	// and the common case.
	VLLMSeats []string `json:"vllm_seats,omitempty"`
	// UnconstrainedSeats names the seats on THIS box whose runtime cannot constrain decoding
	// at all: it refuses (HTTP 400 constrained_decoding_unsupported) any `grammar`,
	// `json_schema` or `response_format`, and ignores logprobs. The RKLLM runtime on an
	// RK3588 NPU is the one today. The cascade's structured lanes (classify, extract)
	// always send a constraint, so on such a seat they would defer every call; for a
	// seat listed here the pipeline sends NO constraint and NO logprobs, puts the exact JSON
	// shape in the prompt instead, and accepts a reply only after strict validation against
	// the task's schema (required keys, types, the classify label in the allowed set, no
	// extra keys). The decision-margin gate needs logprobs and is inert on these seats.
	// Matched case-insensitively against the model id (DeclaresUnconstrainedSeat). Written
	// by the tier's rkllm media seat (mediaseat.Bindings), like vision_model, never by
	// config_seed.
	UnconstrainedSeats []string `json:"unconstrained_seats,omitempty"`
	// TextTasks is the subset of the text tasks (classify, extract) this node's unconstrained
	// seat is declared to serve on the FLEET text lane (POST /fleet/text). Empty = the node
	// advertises no text lane at all: the lane ships dark and a seat opts in only after its
	// measured data passes. summarize and triage are never in it. The node refuses a task
	// outside the list at ack time (400 naming the set) and publishes the list in health as
	// text_tasks. It gates the fleet lane only: a local call never goes through a node's ack.
	// Written by the tier's media seat (mediaseat.Bindings), never by config_seed.
	TextTasks []string `json:"text_tasks,omitempty"`
	// AgentTimeoutSec is the default wall-clock budget for an agent run when the call
	// passes no timeout. 0 = the built-in default (180s). Tiers binding a big planner
	// seat seed this higher: a cold big-model load plus low tok/s inside 180s is a
	// timeout machine, not an agent.
	AgentTimeoutSec int `json:"agent_timeout_sec,omitempty"`
	// SeatContentionWaitSec bounds how long ONE agent contract waits on the SAME
	// seat after llama-swap answers 429 (concurrencyLimit reached by parallel
	// sessions), 503 "process is not ready" or a 500 from llama-swap itself,
	// before the failure stands (seatwait). Shared by every chat and re-pack
	// call of the contract. 0 = 90 s, negative = never wait (the pre-2026-09-02
	// behaviour: the first busy answer defers the contract).
	SeatContentionWaitSec int `json:"seat_contention_wait_sec,omitempty"`
	// AgentAdmissionWaitSec bounds the pre-flight an agent contract spends
	// waiting for llama-swap to finish swapping (any model on the endpoint in
	// a non-"ready" state) BEFORE the contract's wall clock starts. Swaps queue
	// silently in llama-swap; without this the "600 s timeouts" reported on
	// 2026-09-01 were contracts paying for another session's model load.
	// Since 0.115.11 the same budget also WARMS an absent seat before the wall
	// starts (a vLLM cold load is 125–250 s; it used to be charged to the
	// contract). 0 = 300 s (was 120), negative = disabled.
	AgentAdmissionWaitSec int `json:"agent_admission_wait_sec,omitempty"`
	// AgentWarmFailureDefer (register C-76, R-05a) makes the admission warm-up
	// ENFORCE a start failure: when the warm request is refused with a 5xx and
	// there is positive evidence the seat's process did not start (llama-swap did
	// not answer a busy shape, /running lists no row for the seat in any state,
	// nothing else is mid-swap, /running was readable), the run defers at once as
	// infrastructure ("seat warm-up failed: …") instead of spending its wall on it,
	// and the delegator gives that defer one retry on another node. false (the
	// default) is today's behaviour and the audit mode of the house security
	// standard: admission proceeds into the wall and admission_note says the run
	// WOULD have deferred, so would-be defers can be counted before enforcing.
	AgentWarmFailureDefer bool `json:"agent_warm_failure_defer,omitempty"`
	// AgentCoherenceProbe (register D-118) is this box's policy for the
	// post-warm SEAT COHERENCE probe: one ≤ 96-token completion, on the
	// admission budget and BEFORE the contract's wall starts, that asks the seat
	// to call read_file and answer DONE.
	//
	// It exists because a numerically broken seat is INVISIBLE to every other
	// gate. On 2026-09-16/17 a Qwen3.8-27B GSQ seat on an RTX 5060 Ti (vLLM 0.29,
	// fp8_e5m2 KV through FlashInfer) passed /health, /v1/models, the speed probe
	// and the READY smoke, and then answered every contract with
	// `<tool_call>!!!!!!!!!!!!!!!!!!!!…` to the cap — 126–336 s of degenerate
	// output per contract, filed as `unparsed_tool_call`, and two GPU leases spent
	// on parser hypotheses before one raw completion was read.
	//
	// Values: "" or "cold" (the default — probe only when THIS run observed a
	// cold load, which is when a freshly loaded seat can be freshly broken),
	// "off" (never), "always" (every run, warm or cold). Anything else is refused
	// at the config door by name.
	AgentCoherenceProbe string `json:"agent_coherence_probe,omitempty"`
	// AgentCtxTokens is the agent seat's context window in tokens as WRITTEN — the tier
	// profile's agent_ctx_tokens value (setup/templates/profiles.json; the installer
	// records it in installed.json). It is the LAST resort of what the harness believes
	// the seat serves (ADR 0106): servedwindow.Known prefers the window the seat's engine
	// last reported on this box, then the window the serving config's own flags state, and
	// only then this key; /fleet/health advertises that answer (agent_ctx_tokens, §S3 of
	// the multi-node delegation spec) without probing, because the live-window probe
	// (/upstream/{model}/props) can cold-start a multi-GB model, which is unacceptable on
	// a health cadence. `doctor` names a key that disagrees with what the seat serves.
	// 0 (the default) = not advertised — the delegator's placement gate then never
	// selects this node for remote agent work (its ctx arithmetic cannot pass), which
	// is the safe reading of "ceiling unknown", and no window is ever turned into an
	// advertisement for it. Set it to the tier's agent_ctx_tokens when opting a node in
	// with fleet_agent_enabled.
	AgentCtxTokens int `json:"agent_ctx_tokens,omitempty"`
	// AgentMaxTokens is the planner's completion budget per call for agent_run and
	// for delegated agent jobs served by this node (the loop's max_tokens). 0 = the
	// loop default (1,024). A THINKING seat spends its reasoning inside this budget:
	// on <node-b>'s Qwen3.8-27B seat (`--reasoning-parser qwen3`) a digest used 839
	// reasoning tokens of 1,024 and returned nothing (2026-09-04). The loop already
	// raises a starved budget once, to 4x (cap 8,192), but that costs a failed attempt
	// per contract; set 4096 here for a thinking seat so the first attempt fits. The
	// local-agent CLI has its own -max-tokens flag (default 4096) and ignores this key.
	AgentMaxTokens int `json:"agent_max_tokens,omitempty"`
	// AgentThinking (0.115.8) is this seat's planner think-block policy for
	// agent_run and the delegated jobs this node serves: "" / "auto" (every
	// step thinks; an empty final is re-issued ONCE with thinking off at the
	// final budget, then the run stops as `reasoning_starved` / `empty`),
	// "off" (every planner call renders in non-thinking mode — for grounded
	// extraction on a seat measured to spend its whole budget in the think
	// block), "on" (never send the non-thinking kwarg; for a template that
	// rejects it). A contract's own `thinking` overrides it. The knob is
	// `chat_template_kwargs: {"enable_thinking": false}`, the one the
	// structured re-pack has sent since 0.81.0 — Qwen3/Gemma-class templates;
	// a Flash-Next-class seat takes `reasoning_effort` instead (register D-80).
	AgentThinking string `json:"agent_thinking,omitempty"`
	// AgentSampling / AgentSamplingFinal (0.123.3, register D-95b) are this
	// seat's planner decoding policy and, optionally, a separate one for the
	// FINAL answer turn (the thinking-off prose turn, which is where a
	// Qwen3-class family's non-thinking recommendation applies and a tool step
	// is not). Every knob is optional; an unset one is absent from the request,
	// so an empty/absent object is the request this harness has always sent —
	// `temperature: 0` and no other sampling key.
	//
	// There is no recommended value here on purpose. Greedy decoding is what
	// makes a small seat fall into a degenerate repetition loop (the <node-c> 4B
	// METHODOLOGY.md digest, 2026-09-14, repeated one four-line block ~20 times
	// until the budget ran out), and the model card's cure — temperature 0.7,
	// top_p 0.8, top_k 20, presence_penalty 1.5 for Qwen3.5 non-thinking — is a
	// number to MEASURE on the seat, not a default to inherit fleet-wide.
	AgentSampling      *core.AgentSampling `json:"agent_sampling,omitempty"`
	AgentSamplingFinal *core.AgentSampling `json:"agent_sampling_final,omitempty"`
	// AgentAllowWrite (0.122.0, register D-06) is this node's opt-in to the
	// delegation WRITE door: false (the default, and every config that predates
	// the key) means a contract carrying `write_root` is REFUSED here — at ack
	// on the fleet path, so the delegator re-places it on a node that has opted
	// in, and as a `write`-class defer on the in-process local path, which has
	// no ack hop to refuse at.
	//
	// Opting in grants a delegated seat create+overwrite inside ONE directory
	// of the node's own throwaway copy of the contract's context docs, capped
	// at core.AgentWriteMaxFiles / AgentWriteMaxBytes, with no delete, no
	// shell, no `run`, no fetch and no github. The write set never touches the
	// delegator: it comes back as a unified diff for a human to apply. It is
	// still an opt-in rather than a default because a node that opens it is
	// spending its own disk on whatever a 4B decides to write.
	AgentAllowWrite bool `json:"agent_allow_write,omitempty"`
	// AgentAllowBrowse (0.141.0, ADR 0060) is this node's opt-in to the agent
	// `browse` tool on the AGENT doors (agent_run, agent_delegate, fleet
	// contracts). false (the default) refuses a contract carrying allow_browse —
	// at ack on the fleet path, as a `config`-class defer on the local path. Even
	// opted in, an agent-door run needs a non-empty host allowlist and the browse
	// lane configured (BrowseConfigured); the deny-list cannot be lifted there.
	AgentAllowBrowse bool `json:"agent_allow_browse,omitempty"`
	// AuditAllDoors (register SF-02) attaches the broker decision audit trail
	// (<home>/.local-offload/agent-audit.jsonl) to EVERY agent door: agent_run,
	// agent_delegate and fleet contracts, not only to a run that asks for browse.
	// "" / "off" (the default) keeps today's behaviour: no trail unless browse asks
	// for one, zero new rows, result payloads unchanged. "warn" writes every
	// decision and reports a failed write once without changing any decision.
	// "enforce" makes a failed write deny the action, as a browse run's trail
	// always has; it is the operator's call (a new way for a door to fail).
	AuditAllDoors string `json:"audit_all_doors,omitempty"`
	// FleetIngressGuard (register SF-16) guards the harness's own HTTP listeners (the fleet
	// node, fleet-ui and local-agent --serve) against cross-site and DNS-rebinding requests: a
	// Host outside loopback, the tailnet and every zone in tailnet_suffix / tailnet_suffixes, any Origin header
	// (fleet-ui: other than its own page's), and (fleet node, local-agent) a POST that is not
	// application/json. "" / "warn" (the default) logs what enforce would refuse, once per kind
	// of violation, peer and offending value, with a bounded log, and serves the request;
	// "enforce" refuses (421 / 403 / 415, naming this key); "off" skips the checks.
	FleetIngressGuard string `json:"fleet_ingress_guard,omitempty"`
	// AgentReadFloor (register SF-07) is the read floor every agent read tool
	// (read_file, summarize_file, search_files) consults: reads of secret material
	// (.env* except .env.example/.env.sample, *.pem, *.key, id_rsa*, id_ed25519*,
	// .npmrc, .git-credentials, .claude.json, anything under .ssh/) and of a rule
	// table's read rules. "" / "warn" (the default) lets the read through and leaves a
	// warn row on the audit trail and a log line; "enforce" refuses it; "off" checks
	// nothing. The CLI's --rules off also switches it off.
	AgentReadFloor string `json:"agent_read_floor,omitempty"`
	// AuditChain (register SF-08) hash-chains each agent run's rows on the broker
	// audit trail: every row carries run_id, seq and prev_sha256, and the run ends
	// with a run_end row (count, head). `local-offload agent-audit verify` then names
	// the run and seq of any edited, removed or reordered row. false (the default)
	// writes today's rows unchanged. Applies wherever a trail is attached (see
	// audit_all_doors); the local-agent CLI honours it for its own trail too.
	AuditChain bool `json:"audit_chain,omitempty"`
	// AgentEvidenceReducer turns on the evidence-preserving reducer for the agent's
	// build and test results (internal/agent/rung_reducer.go). false (the default)
	// leaves every tool result exactly as the tool printed it. true: a `run` or
	// `run_shell` build or test result of 4 KiB or more is replaced by a receipt, a
	// few claims each over a quote the delegator found in the output, written by the
	// cascade seat the agent's offload tools already use; any quote it cannot find, a
	// credential-shaped output, a seat failure or a receipt that is not smaller keeps
	// the raw output. The key stays off until a seat A/B passes.
	AgentEvidenceReducer bool `json:"agent_evidence_reducer,omitempty"`
	// PairWorkloadsEnabled (0.126.0) reports every job this box runs or
	// delegates to NVIDIA Personal AI Router's Jobs list, through the loopback
	// workload ingress of PAIR's workload manager (fork
	// dmmdea/Personal-AI-Router, worker 0.14.0; docs/systems/pair-workloads.md).
	// Off by default. Enable on EVERY box with PAIR (0.140.6): work a fleet node
	// serves for another box (agent rows, the "fleet" door) is skipped, so a job
	// never shows twice. Before 0.140.6 this said delegator boxes only: a fleet
	// node that reported the delegation it serves would show the same job twice, once
	// per origin. Inert when PAIR is not installed (no node-id.json).
	PairWorkloadsEnabled bool `json:"pair_workloads_enabled,omitempty"`
	// PairWorkloadsEndpoint is the ingress URL; the default is the port every
	// node's workload-ingress.json binds.
	PairWorkloadsEndpoint string `json:"pair_workloads_endpoint,omitempty"`
	// PairNodeInfoURL is PAIR's loopback node-info (default http://127.0.0.1:14318/v1/node-info),
	// asked for this node's UUID (`hostUuid`) when PAIR's node-id.json is missing or unreadable: a box
	// where the harness runs as a different OS user than PAIR (a small ARM node). The fallback identity counts
	// only while the pair_workloads_endpoint ingress answers HTTP, so a box with node-info and no
	// ingress stays off. Loopback only: any other host is refused at load. Empty = the default,
	// except where OFFLOAD_PAIR_APPDIR is set (docs/systems/pair-workloads.md).
	PairNodeInfoURL string `json:"pair_node_info_url,omitempty"`
	// PairWorkloadsRelay is where this box's PAIR frames go when it has NO PAIR identity of its own
	// (no readable node-id.json and no node-info fallback: a view-only box, a thin client where PAIR
	// is not installed): the base URLs of fleet-serve members that serve POST /fleet/pair-relay
	// (docs/systems/pair-workloads.md, *The card relay*). Absent or empty = "auto": every
	// delegate_remotes base whose /fleet/health advertises pair_relay. The entry "auto" says so
	// outright, "off" turns the relay off, and any other entry is an explicit member base (a box with
	// no delegate_remotes sets it by hand). Used only while pair_workloads_enabled is on and the box
	// has no identity; the fleet_auth_token is the bearer.
	PairWorkloadsRelay []string `json:"pair_workloads_relay,omitempty"`
	// PairSeatActivityEnabled (0.133.0) makes fleet-serve report traffic that
	// reaches this box's vLLM seats WITHOUT the harness (a curl soak, an editor
	// pointed at llama-swap) as PAIR cards, one per busy stretch of a seat. The
	// harness's own requests are subtracted (internal/seatinflight), so a
	// harness job never shows twice. Unlike pair_workloads_enabled it belongs on
	// every box that SERVES a vLLM seat. Off by default; same ingress URL.
	PairSeatActivityEnabled bool `json:"pair_seat_activity_enabled,omitempty"`
	// TierProfile (0.116.0, ADR 0052) is the tier this box is INSTALLED as
	// (installed.json's profile, e.g. "blackwell-3x16"), seeded by tierseed so
	// status, health and every placement record carry the identity from CONFIG
	// rather than re-reading the install. "" = not recorded (a pre-0.116.0 box,
	// or one seeded from a plain tier); nothing keys on it alone.
	TierProfile string `json:"tier_profile,omitempty"`
	// Tiers is every tier this box is a COMPLETE instance of: the installed one
	// plus the tiers it composes (<node-b> is a full blackwell-16 and a full
	// blackwell-2x16 as well as blackwell-3x16). Advertised in health and status
	// so the fleet and the matrix reason about three capacity rows, not one.
	// Must include tier_profile. nil = one tier, byte-identical to before.
	Tiers []string `json:"tiers,omitempty"`
	// Layers are the device layers a composite box places work on (see
	// layers.go). Seeded from the tier table's `layers`; a box that seeds none
	// has ONE implicit layer and every result, health, status and ledger surface
	// is byte-identical to the pre-layer build — Composite() is the gate.
	Layers []LayerSpec `json:"layers,omitempty"`
	// OperatorPresence is how the presence guard decides whether the display
	// card may take a load: "present" (never), "away" (always, the operator
	// says so), "auto" (console session locked ⇒ away; else last input idle
	// ≥ operator_idle_sec and the shell not busy/fullscreen ⇒ away). Defaults
	// to present — the display card fails closed until the operator has read
	// the probe's readings in offload_status and set auto or away. That default is the
	// display layer's. The card allocator (gpu reserve --cards, an auto-placed media call,
	// gpu display-check) reads the key too since 2026-11-07 (AllocatorPresenceMode): unset
	// means auto there, so the display card takes jobs, within gpu_display_cap_pct, only
	// while the operator is away and the card is not busy (operator rule 2026-11-07, "only
	// up to 60% of the 5070ti card WHEN IDLE"). From 0.183.0 to then it read no presence.
	OperatorPresence string `json:"operator_presence,omitempty"`
	// OperatorIdleSec is the last-input idle threshold behind presence mode
	// "auto". 0 = 900 (15 min): long enough that a coffee break does not admit
	// a 10 GB load onto the desktop's card.
	OperatorIdleSec int `json:"operator_idle_sec,omitempty"`
	// DisplayWatchSec (ADR 0075) is how often fleet-serve re-checks the display layer's desktop
	// guards (presence and the display_floor) WHILE one of the layer's seats is loaded, and unloads
	// the seat when either refuses. The admission guards decide once, at the placement; a twin
	// then sits on the desktop's card until llama-swap's 300 s idle ttl, however soon the operator
	// is back or a game takes the card's memory. 0 = 10 s; negative = off (the layer then has its
	// admission guards and the idle ttl only); above 300 is refused, since a check slower than the
	// idle ttl guards nothing the ttl does not.
	DisplayWatchSec int `json:"display_watch_sec,omitempty"`
	// AgentLeaseWaitSec bounds how long a LOCAL agent placement (agent_delegate /
	// delegate, route auto or spread) waits for a foreign TEXT-class GPU lease to
	// clear before deferring. `gpu reserve --class text` (a benchmark, eval or
	// measured run) exists so nobody else loads the reserved cards; until 0.113.14
	// delegate placement read the lease only to PREFER a remote and still ran the
	// contract locally when no remote qualified — three foreign contracts landed on
	// a reserved two-card seat mid-measurement (2026-09-05 08:04–08:09). A held text
	// lease now makes the local seat a non-target: an eligible remote takes the
	// work; with none, the placement waits up to this many seconds (re-reading the
	// lease once a second) and then defers, class infrastructure, naming the holder
	// and its expiry. The wait is the larger of this and agent_placement_wait_sec
	// (default 120 s), so 0 (the default) leaves it to the placement wait. Both are
	// the wait of a call with no whole-call deadline, and of a subtask that holds a
	// run slot while others of its call have not started (ADR 0073). A wait that the
	// call's own deadline bounds (the MCP doors, for the last subtask to start) ends
	// at that deadline less a reserve even when this key is longer: a wait past the
	// deadline cannot help, the call is over before it ends. route=local is the caller's
	// explicit choice and is not gated; a media lease is arbitrated by the
	// model-affinity gate as before (ADR 0026) and is not a placement gate either.
	AgentLeaseWaitSec int `json:"agent_lease_wait_sec,omitempty"`
	// AgentRetryMinSec (0.115.9, register D-46) is the least `timeout_sec`
	// budget a delegation subtask's cross-seat verification retry is worth
	// starting with, on THIS delegator. The retry runs inside what the first
	// attempt left of the subtask's budget; below this floor it is skipped with
	// a `retry_note`. 0 (the default) keeps the historical 10 s floor. Set it
	// from the retry seats' own numbers: a cold vLLM load (125–250 s) plus one
	// turn at max_tokens / tok_s (the 27B at ~30 tok/s needs ~140 s for 4,096
	// tokens) — 300 on the reference box. Measured motivation (2026-09-10): a
	// 603 s first attempt of a 900 s contract left the 27B a 296 s retry that
	// generated 4,178 tokens and timed out mid-think; retries passed 13 % over
	// 318 rows, 0/9 that day. The re-placement floor after a REFUSED dispatch
	// (no seat time spent) stays at 10 s and is not this knob.
	AgentRetryMinSec int `json:"agent_retry_min_sec,omitempty"`
	// AgentSeatTokS (0.115.21, register D-03) is the planner seat's decode rate
	// in tokens per second, used for the wall estimate (`wall_estimate_sec` /
	// `min_turn_sec` / `wall_note` on every agent result) ONLY until the seat
	// has recorded a measured rate of its own in <state root>/seat-rates.json
	// (the first run whose completion generates ≥ 1,024 tokens records one; the
	// store then wins). 0 = no estimate until measured. Reference numbers:
	// the <node-b> 27B TP2 seat ≈ 30, the <node-c> 4B ≈ 30–35.
	AgentSeatTokS float64 `json:"agent_seat_tok_s,omitempty"`
	// AgentPlacementWaitSec (0.113.18) is how long a delegation subtask WAITS
	// FOR CAPACITY when every node that could run it is full right now — each
	// eligible remote refused at dispatch (queue full, leased, draining) and the
	// local seat is reserved or already used — instead of failing "placement
	// refused" on the spot. During the wait the delegator re-reads the fleet's
	// health every few seconds and places the subtask on the FIRST node that
	// frees (a remote whose saturation clears, or the local lease being
	// released), so a contract is no longer lost because one node was busy for
	// the minute it was dispatched ("<node-b> timed out", 2026-09-06). The wait is
	// NOT charged to the contract's timeout_sec (like time provably spent queued
	// on a node). What bounds it depends on the call (ADR 0073): a call that has a
	// whole-call deadline (the MCP doors agent_delegate and offload_research,
	// agent_call_deadline_sec) waits until that deadline less a short reserve for
	// a placed job to run in, whatever this key says, so production work never
	// defers for capacity while the call still has time to place it (once every
	// subtask of the call has started: see below); this key is
	// the wait of a call with NO deadline (the CLI verbs, agent_run, offload_ask),
	// where 0 = the built-in default (120 s), and the wait of a subtask that holds
	// one of the call's run slots while others have not started (only the last
	// subtask to start waits for the deadline). Negative = do not wait (the
	// pre-0.113.18 behaviour), for every call. A sheddable contract (priority -1)
	// never waits: with no idle node it is shed at once.
	AgentPlacementWaitSec int `json:"agent_placement_wait_sec,omitempty"`
	// AgentCallDeadlineSec (ADR 0065, register C-67) is the WHOLE-CALL deadline of
	// the MCP doors agent_delegate and offload_research: how long one call may run
	// before it returns what has finished and defers the rest ("call deadline
	// reached; N unfinished", class budget), cancelling the outstanding work. It
	// exists because the MCP client aborts a tool call at its own limit (1,800 s in
	// the reference setup) and DROPS the response with it — a call that ran 2,103 s
	// lost a finished 423 s answer to that abort. It bounds the call as the CLIENT
	// sees it (the offload_research page fetch included), not any one subtask's
	// timeout_sec, so keep it BELOW the client's limit with room for the answer to
	// travel; the built-in default is 1,500 s. 0 = the built-in default; negative =
	// no whole-call deadline (a client that never aborts). The CLI verbs have no
	// client to abort and take no deadline.
	AgentCallDeadlineSec int `json:"agent_call_deadline_sec,omitempty"`
	// AgentSpreadLocalSlot (0.113.20) decides what route=spread does with the
	// LOCAL rotation slot when the local agent seat is already busy at deal time:
	//   ""/"skip-when-busy" (default) — the local slot is dealt to the best
	//     eligible remote WITH ROOM instead, so K delegating sessions do not all
	//     stack their subtasks on one full local seat.
	//     Busy = the seat has no free slot (ADR 0103): the requests in flight (vLLM
	//     running+waiting, or a llama-server slot processing, read ONCE through
	//     llama-swap when the deal is computed) are at fleet_max_concurrent_jobs and
	//     the engine takes no more, a load is in progress, or a load cannot start. A
	//     seat with slots free keeps its share of the deal. Until 0.239.0 one request
	//     in flight was busy, which dealt a seat that serves many at once away
	//     whenever it held anything. With no remote that
	//     has room the slot stays local and the reason says why.
	//   "always" — the pre-0.113.20 deal: subtask 0 (and every i mod len == 0
	//     slot) lands local whatever the seat is doing.
	// A text lease still removes the local seat from the rotation in both modes.
	AgentSpreadLocalSlot string `json:"agent_spread_local_slot,omitempty"`
	// VisionModel is the VLM alias used for the vqa task (multimodal). Empty = no
	// vision route (vqa defers).
	VisionModel string `json:"vision_model,omitempty"`
	// VisionTasks is the subset of the three single-image vision tasks (vqa, ocr,
	// assess_image) this node's vision seat serves on the FLEET vision lane. Empty =
	// all three, which is every node's behaviour until a tier declares otherwise. A seat
	// narrows it when its runtime cannot do one of them: the RKLLM runtime cannot
	// constrain sampling, and assess_image always sends a grammar, so the RK3588 tier's
	// seat lists vqa and ocr only. The node then refuses a task outside the list at ack
	// time (400 naming the allowed set), publishes the list in health as vision_tasks, and
	// a delegator skips the node for a task it does not list. It gates the fleet lane only:
	// a local call never goes through a fleet node's ack. Written by the tier's media seat
	// (mediaseat.Bindings), like vision_model, never by config_seed.
	VisionTasks []string `json:"vision_tasks,omitempty"`
	// OCRModel is an OPTIONAL dedicated alias for the ocr task. Purpose-built OCR
	// models (GLM-OCR and friends) beat a general VLM on dense text, but they are
	// text-recognition ONLY — they cannot answer a vqa question or judge an image,
	// which is exactly why this is a separate binding and not a replacement for
	// VisionModel. Empty = ocr rides VisionModel, as it always did.
	OCRModel string `json:"ocr_model,omitempty"`
	// VisionMaxImageBytes caps a single decoded image before it is rejected
	// (guards context/VRAM blowups). 0 = use the loader default.
	VisionMaxImageBytes int `json:"vision_max_image_bytes,omitempty"`
	// OCRMaxTokens caps the OCR (image transcription) output. A dense document page
	// exceeds the built-in 1024 default, hits finish_reason=length, and defers the
	// whole OCR to cloud — so a machine with a strong VLM (e.g. qwen3-vl-8b) can raise
	// this to transcribe long pages locally. 0 = the in-package default (1024).
	OCRMaxTokens int `json:"ocr_max_tokens,omitempty"`
	// VideoFPS is the frame-sampling rate for video_describe (frames/second).
	VideoFPS float64 `json:"video_fps,omitempty"`
	// VideoMaxFrames caps how many sampled frames are sent to the VLM (bounds the
	// 8GB activation budget — frames, not weights, are the VRAM pressure).
	VideoMaxFrames int `json:"video_max_frames,omitempty"`
	// VideoFrameWidth scales each sampled frame to this width (px), aspect kept.
	VideoFrameWidth int `json:"video_frame_width,omitempty"`
	// FFmpegPath is the ffmpeg executable used to sample frames. Default "ffmpeg".
	FFmpegPath string `json:"ffmpeg_path,omitempty"`
	// FFmpegVideoEncoder is the video encoder offload_media uses for the two ops that
	// RE-ENCODE video: `trim` with reencode=true (exact cuts) and `convert` with video kept.
	// "" (default) = ffmpeg's container default, libx264 on the CPU. "h264_nvenc" (or
	// hevc_nvenc / av1_nvenc) moves those draft/QA re-encodes to the GPU's NVENC block,
	// which frees CPU threads and never touches CUDA cores — measured 2026-09-05 on the
	// workstation (CUDA-X plan task 4.2). Stream-copy ops (trim default, concat, mux_audio) and
	// frame extraction are unaffected. Requires an ffmpeg built with the encoder (the
	// gyan full builds are); an absent encoder fails the op loudly, it does not fall back.
	FFmpegVideoEncoder string `json:"ffmpeg_video_encoder,omitempty"`
	// --- STT / transcribe (Phase A.2) ---
	// STTModel is the llama-swap alias for the default whisper-server upstream
	// (large-v3-turbo). Empty = no STT route (transcribe defers).
	STTModel string `json:"stt_model,omitempty"`
	// STTModelHQ is the quality-escalation STT upstream, used when a transcribe
	// request passes hq=true. Empty = hq falls back to STTModel.
	STTModelHQ string `json:"stt_model_hq,omitempty"`
	// STTHQAPI names the protocol the HQ upstream speaks. "" or "whisper" = the
	// whisper-server /inference multipart protocol (large-v3-class upstreams).
	// "openai" = the OpenAI /v1/audio/transcriptions shape served by llama-server for
	// mtmd STT models (e.g. Qwen3-ASR) — binding such a model WITHOUT this field made
	// the HQ path 404 against the whisper endpoint (live finding 2026-07-21, rolled
	// back; this field is what makes the binding possible). Timestamps are not
	// available on this path: the result carries one full-span segment.
	STTHQAPI string `json:"stt_hq_api,omitempty"`
	// STTLanguage forces the transcription language ("en"/"es"); "" = auto-detect.
	// Per-call params["language"] overrides this. Forcing is more reliable on
	// noisy/code-switching field audio than auto-detect.
	STTLanguage string `json:"stt_language,omitempty"`
	// STTVAD enables Silero VAD (server launched with -vm + --vad) — the biggest
	// hallucination reducer on noisy field audio. Default true.
	STTVAD bool `json:"stt_vad,omitempty"`
	// STTMaxInlineSegments caps how many timestamped segments are inlined in the
	// result (the rest live in the on-disk .segments.json pointer). Default 120.
	STTMaxInlineSegments int `json:"stt_max_inline_segments,omitempty"`
	// STTUnloadAfter force-unloads the whisper upstream once the last transcription of
	// a burst is done (zero-always-warm): concurrent calls share one load and the last
	// one out frees it, every model the burst warmed (stt_model and stt_model_hq can
	// share a burst), because an unload after EACH would land on the next call's
	// inference (register C-91). A failed unload is logged and never fails the
	// transcription. Default true; set false for a known batch loop.
	STTUnloadAfter bool `json:"stt_unload_after,omitempty"`
	// STTRequestTimeoutSec bounds one transcription HTTP call (long audio at
	// 5-8x realtime). Default 1800 (30 min). Separate from RequestTimeoutSec.
	// It does NOT set how long a transcription waits for a card a render holds: that
	// is gpu_wait_ms (90 s by default) and this timeout only caps it (register C-89).
	// It used to BE that wait, which is the limit at which the MCP client aborts an
	// idle call.
	STTRequestTimeoutSec int `json:"stt_request_timeout_sec,omitempty"`
	// --- Forecast (Timestral) ---
	// ForecastModel is the llama-swap alias of the forecast seat. It is bound by a tier's
	// `forecast` media seat, never hand-seeded. Empty = no forecast route (a forecast defers
	// locally, or forwards to a fleet node that serves one).
	ForecastModel string `json:"forecast_model,omitempty"`
	// ForecastRequestTimeoutSec bounds one forecast HTTP call, cold model load included
	// (cold 19 s, warm batch under a second on the reference card). Default 300. Like
	// stt_request_timeout_sec it only caps the GPU-lease fence wait, which is gpu_wait_ms.
	ForecastRequestTimeoutSec int `json:"forecast_request_timeout_sec,omitempty"`
	// MediaDir is where transcribe writes .srt/.txt/.segments.json. Default
	// <base>/media.
	MediaDir string `json:"media_dir,omitempty"`
	// SVGDir is where generate_svg writes rendered .svg files. Default <base>/svg.
	SVGDir string `json:"svg_dir,omitempty"`
	// --- image generation (generate_image) ---
	// ImageGenScript is the absolute path to render/comfy-generate.mjs (the Node
	// lifecycle wrapper around comfy-render.mjs). Empty = no image route (the task
	// defers), exactly like an empty STTModel/VisionModel.
	ImageGenScript string `json:"imagegen_script,omitempty"`
	// NodePath is the node executable used to run the image script. Default "node".
	NodePath string `json:"node_path,omitempty"`
	// ComfyDir is the local ComfyUI install dir (passed to the script as COMFY_DIR).
	// Default: "C:/ComfyUI" on Windows, "" (unbound) elsewhere — see DefaultComfyDir.
	ComfyDir string `json:"comfy_dir,omitempty"`
	// ComfyInstance names the ComfyUI instance the harness owns, for a box whose owner runs
	// their own ComfyUI on the default port 8188. Set, every ComfyUI-backed runner gets
	// COMFY_INSTANCE=<name> and COMFY_API=http://127.0.0.1:<comfy_instance_port>, so the harness
	// launches, reuses and frees its own instance there and never touches 8188. The config wins
	// over a COMFY_INSTANCE / COMFY_API in the process environment. A call that holds a card
	// grant keeps its per-card instance instead. "" = the default instance, as before.
	// 1 to 48 letters, digits, '-' or '_' (the runner's own rule).
	ComfyInstance string `json:"comfy_instance,omitempty"`
	// ComfyInstancePort is the port of that instance. 0 = 8189 (the runner's COMFY_PORT_BASE
	// default). 1024 to 65535, never 8188. Needs comfy_instance: the runner keys an instance
	// by its name, so a port alone names nothing.
	ComfyInstancePort int `json:"comfy_instance_port,omitempty"`
	// --- ComfyUI launch profile (the harness launches ComfyUI on demand) ---
	// ComfyCudaDevice pins the SINGLE-CARD ComfyUI routes to one card: the render
	// runner launches ComfyUI with `--cuda-device <n>`, which hides every other card.
	// The index is in ComfyUI's own order (fastest first unless CUDA_DEVICE_ORDER says
	// otherwise) — the SAME order the *_pool_* "cuda:N" keys use, which is NOT
	// nvidia-smi's PCI order on a mixed box. A comma list ("1,2") is accepted. Applied
	// to image generation when the binding is not pooled, generative edit, upscale,
	// inpaint, animate and music; never to a pooled image/video seat (the pool keys
	// place those) and never to run-graph (the caller's graph owns its placement).
	// "" = no pin: ComfyUI's default device, i.e. its fastest card.
	ComfyCudaDevice string `json:"comfy_cuda_device,omitempty"`
	// ComfyDynamicVRAM is ComfyUI's dynamic VRAM (weight streaming) for launches this
	// binding makes: "on" strips --disable-dynamic-vram from the extra args (a bf16 DiT
	// larger than one card streams instead of falling back to partial offload), "off"
	// adds it (DisTorch2 pooled seats need it off, ComfyUI-MultiGPU #191), "" leaves
	// the extra args alone.
	ComfyDynamicVRAM string `json:"comfy_dynamic_vram,omitempty"`
	// ComfyExtraArgs are extra ComfyUI launch flags, whitespace-split, handed to the
	// runner as COMFY_EXTRA_ARGS. "" = inherit the process's COMFY_EXTRA_ARGS env, the
	// only seam before this key existed. Device flags here lose to comfy_cuda_device.
	ComfyExtraArgs string `json:"comfy_extra_args,omitempty"`
	// ImageGenTimeoutSec bounds one render: ComfyUI cold-start (~4min) + first SDXL
	// render (~6min) + margin. Default 720 (12min).
	ImageGenTimeoutSec int `json:"imagegen_timeout_sec,omitempty"`
	// ImageGenReserveVRAM is ComfyUI's --reserve-vram (GiB held back for the
	// display/WDDM) for the generate_image comfy path. 0 = the script default (1.0).
	// Lowering it on a box whose display needs less keeps MORE model weights resident
	// during diffusion (less per-step offload streaming) for a small speed-up; too low
	// risks OOM at the VAE-decode peak. Per-machine (measure before lowering).
	ImageGenReserveVRAM float64 `json:"imagegen_reserve_vram,omitempty"`
	// --- image model binding (PER-MACHINE; the harness stays model-agnostic) ---
	// Each box serves the image model its hardware can actually run — an 8GB laptop
	// runs SDXL; a 16GB workstation may run a DiT (HiDream) instead. NONE of those
	// names may be baked into shared code, so the model + its sampler tuning are
	// config, not constants. Every field below is OPTIONAL: leave it empty/zero and
	// comfy-render.mjs keeps its own defaults, so a machine that never sets them
	// (e.g. the laptop's SDXL path) is byte-for-byte unchanged.
	//
	// ImageGenCkpt is the ComfyUI checkpoint filename (CheckpointLoaderSimple), e.g.
	// "RealVisXL_V5.0_fp16.safetensors" (SDXL) or "hidream_o1_image_dev_mxfp8.safetensors"
	// (HiDream, a DiT). Empty = the script's default.
	ImageGenCkpt string `json:"imagegen_ckpt,omitempty"`
	// ImageGenFamily selects the model-correct render graph for this machine's
	// checkpoint: "" = generic SDXL-shaped graph; "hidream-o1" / "hidream-o1-dev" =
	// the official HiDream-O1 pixel-space graph (ModelNoiseScale, patch-seam
	// smoothing, SamplerCustom stack, native 2048); "qwen-image" = the official
	// Qwen-Image 2512 graph (SD3-class latent, AuraFlow shift; ImageGenCkpt carries
	// the UNET filename and ImageGenVAE must NOT be "builtin" — the UNET file has
	// no VAE weights). Quality-first: a DiT on the generic graph produces
	// measurable 32px patch blocking.
	ImageGenFamily string `json:"imagegen_family,omitempty"`
	// ImageGenVAE is the standalone VAE filename, or "builtin" to decode with the VAE
	// the CHECKPOINT LOADER supplies. "builtin" is REQUIRED for HiDream: that
	// checkpoint carries no VAE weights (it is pixel-space), so a standalone
	// 4-channel sdxl_vae cannot decode its output. Empty = the script's default
	// (a standalone SDXL VAE).
	ImageGenVAE string `json:"imagegen_vae,omitempty"`
	// ImageGenSteps / ImageGenCFG / ImageGenSampler / ImageGenScheduler are the
	// sampler defaults for THIS machine's image model (SDXL wants cfg~7 + karras;
	// HiDream wants cfg~5 + simple). A per-request "steps" param still overrides.
	// Zero/empty = the script's default.
	ImageGenSteps     int     `json:"imagegen_steps,omitempty"`
	ImageGenCFG       float64 `json:"imagegen_cfg,omitempty"`
	ImageGenSampler   string  `json:"imagegen_sampler,omitempty"`
	ImageGenScheduler string  `json:"imagegen_scheduler,omitempty"`
	// ImageGenPreset / ImageGenCLIP / ImageGenLoRA / ImageGenLoRAStrength /
	// ImageGenShift thread the qwen-image family's remaining knobs
	// (comfy-render --preset/--clip/--lora/--lora-strength/--shift) so a
	// harness-driven qwen-image seat can bind e.g. the lightning4 recipe.
	// Preset selects a steps+cfg+LoRA PAIRING ("full" | "lightning4"); the
	// others override its fields one by one. Families that don't read a flag
	// ignore it. NOTE: an empty ImageGenLoRA means UNSET (omitempty), not
	// "strip the preset's LoRA" — bind preset "full" for a LoRA-free run.
	// Like ImageGenCkpt these are ComfyUI FILENAMES, not paths. Zero/empty =
	// the script's default.
	ImageGenPreset       string  `json:"imagegen_preset,omitempty"`
	ImageGenCLIP         string  `json:"imagegen_clip,omitempty"`
	ImageGenLoRA         string  `json:"imagegen_lora,omitempty"`
	ImageGenLoRAStrength float64 `json:"imagegen_lora_strength,omitempty"`
	ImageGenShift        float64 `json:"imagegen_shift,omitempty"`
	// ImageGenPoolVvramGB / PoolCompute / PoolDonor thread the 32GB-pool
	// doctrine knobs (krea2 family, comfy-render --pool-vvram/--pool-compute/
	// --pool-donor): GiB of DiT weights donated to the donor card through the
	// DisTorch2 ratio-mode loader. 0/empty = single-GPU loader, no flags —
	// which boxes pool is per-machine config, never shared code. NOTE pooled
	// safetensor serving also requires launching ComfyUI with
	// --disable-dynamic-vram until ComfyUI-MultiGPU #191 lands (the harness
	// COMFY_EXTRA_ARGS env seam carries it).
	ImageGenPoolVvramGB float64 `json:"imagegen_pool_vvram_gb,omitempty"`
	ImageGenPoolCompute string  `json:"imagegen_pool_compute,omitempty"`
	ImageGenPoolDonor   string  `json:"imagegen_pool_donor,omitempty"`
	// ImageGenPlacement asks the typed image door for the CARD-ONLY placement ("multicard"; ""/"single" = today's one-card lease): two leased
	// non-display cards, the text encoder and VAE on one and the DiT on the other or split between them, no host RAM (render/multicard-recipes.json
	// names the families that have a recipe: qwen-image-2.1 and the qwen-image Q5_1 GGUF). It is a binding key of the named-family overlays. UNSET by
	// default on every box: a box binds it only once its rows have been measured live (docs/systems/media-generation.md, "Card-only image and edit").
	ImageGenPlacement string `json:"imagegen_placement,omitempty"`
	// ImageGenSchedule picks the qwen-image-2.1 sigma schedule: "official" (the
	// model repo's diffusers scheduler — dynamic mu, exponential shift,
	// shift_terminal 0.02 — computed by the builder), "comfy" (ComfyUI's fixed model
	// shift, KSampler), "turbo" (the Qwen-Image-2.1-Turbo checkpoint's saved 8-step
	// sigmas; steps must be 8) or "" (the builder default, official). Other families ignore it.
	ImageGenSchedule string `json:"imagegen_schedule,omitempty"`
	// ImageGenUpsampler is the binding's PROMPT UPSAMPLER, the step FLUX 3 Image Klein requires before every render (BFL: the model takes full scene
	// captions; a short prompt sent as typed gives generic output). Two forms (Config.UpsamplerFile / Config.UpsamplerModel): a value ending in
	// .safetensors is BFL's upsampler file in text_encoders (e.g. qwen3.5_9b_flux3_prompt_upsampler_int8_convrot.safetensors), which the ComfyUI
	// flux3-klein graph runs in-graph (TextGenerate, BFL's t2i system prompt); any other value names a llama-swap model this node serves, which the
	// harness calls with the same system prompt before the media lease, on either engine (the sd.cpp engine takes only this form). The model form is
	// the fast one: BFL's upsampler as a GGUF on llama.cpp captions at 86 tok/s on a 5070 Ti where the in-graph file runs 5 to 8 (2026-10-24), and
	// it keeps the 9 GiB upsampler out of the render's cards and host commit. A request with refine:false renders its prompt verbatim. Only the
	// flux3-klein graph reads it. A binding key of the named-family overlays; "" = none.
	ImageGenUpsampler string `json:"imagegen_upsampler,omitempty"`
	// ImageGenLicense / ImageGenCommercialUse declare the license of THIS box's default
	// image binding (ADR 0058). When set, every generate_image result from the default
	// binding carries them. Both or
	// neither: a license with no commercial_use verdict is refused at load. Named
	// families declare their own inside imagegen_families.
	ImageGenLicense       string `json:"imagegen_license,omitempty"`
	ImageGenCommercialUse *bool  `json:"imagegen_commercial_use,omitempty"`
	// ImageGenFamilies are NAMED, opt-in image bindings beside the default one
	// (ADR 0058): name -> an overlay of imagegen_*/sdcpp_*/comfy_* keys plus the
	// REQUIRED "license" (string) and "commercial_use" (bool). A request selects one
	// with the `family` param; the default binding answers when it is absent. An
	// overlay starts from this config with every model-binding key cleared (see
	// imageBindingKeys) — so a family is a complete binding and never inherits the
	// default's checkpoint, LoRA or pool — keeps the route keys (script, engine,
	// timeout, reserve) and the launch keys (comfy_*), then applies its own keys.
	// Unknown/forbidden keys or a missing license refuse the load.
	ImageGenFamilies map[string]FamilyOverlay `json:"imagegen_families,omitempty"`
	// --- opt-in prompt refiner (generate_image; all engines + batch) ---
	// ImageGenRefinerModel is the llama-swap model id (e.g. "gemma-4-12b") that
	// expands an image prompt with concrete photographic detail before the render.
	// Empty = the feature is OFF and the render path is byte-identical to a
	// harness without it (compatibility pinned by test). The refiner is fail-safe:
	// any refiner problem (transport error, timeout, empty/short output, a dropped
	// "double-quoted" text span) falls back to the raw prompt and the render
	// proceeds — refinement never makes a render fail.
	ImageGenRefinerModel string `json:"imagegen_refiner_model,omitempty"`
	// ImageGenRefinerTimeoutSec bounds one refiner call (the text tier may need a
	// llama-swap cold swap first). Default 30; <=0 = the default.
	ImageGenRefinerTimeoutSec int `json:"imagegen_refiner_timeout_sec,omitempty"`
	// --- sd.cpp image engine (J2: the AMD/Vulkan tier's backend; per-task media_engine seam) ---
	// ImageGenEngine selects the generate_image backend: ""/"comfy" = the ComfyUI path
	// above (unchanged default); "sdcpp" = stable-diffusion.cpp via SdcppScript — a
	// single native binary (Vulkan-first, GGUF models, no Python/ComfyUI). On the sdcpp
	// path the runner env carries NO COMFY_DIR and gpugen skips the post-run ComfyUI
	// /free (there is nothing to free) — same shape the TTS path proved.
	ImageGenEngine string `json:"imagegen_engine,omitempty"`
	// SdcppBin is the absolute path to the sd.cpp CLI (sd-cli.exe from the newest
	// win-vulkan release the installer resolved). Required when ImageGenEngine is "sdcpp"; empty = defer.
	SdcppBin string `json:"sdcpp_bin,omitempty"`
	// SdcppScript is the Node runner (default "render/sdcpp-generate.mjs", resolved
	// against the executable dir like every render script).
	SdcppScript string `json:"sdcpp_script,omitempty"`
	// SdcppModel is the FULL path to the main model file (GGUF or safetensors).
	// sd.cpp has no ComfyUI-style model dir convention, so sdcpp bindings are full
	// paths, not filenames.
	SdcppModel string `json:"sdcpp_model,omitempty"`
	// SdcppModelKind tells the runner which sd.cpp flag loads SdcppModel:
	// ""/"checkpoint" = an all-in-one checkpoint (-m); "diffusion" = a bare
	// diffusion/DiT model (--diffusion-model) that needs the companion files below.
	SdcppModelKind string `json:"sdcpp_model_kind,omitempty"`
	// Companion weights (FULL paths; empty = not passed). A DiT-class model
	// (model_kind "diffusion") typically needs its VAE + text encoder(s); an
	// all-in-one checkpoint needs none of them.
	SdcppVAE   string `json:"sdcpp_vae,omitempty"`
	SdcppClipL string `json:"sdcpp_clip_l,omitempty"`
	SdcppClipG string `json:"sdcpp_clip_g,omitempty"`
	SdcppT5    string `json:"sdcpp_t5xxl,omitempty"`
	// SdcppLLM is the LLM-class text encoder some DiT families use instead of
	// CLIP/T5 (Z-Image: a Qwen3 GGUF, sd.cpp's --llm). Full path; "" = not passed.
	SdcppLLM string `json:"sdcpp_llm,omitempty"`
	// SdcppExtraArgs are appended verbatim to the sd.cpp invocation — the stability
	// toggles the AMD/Phoenix canaries decide (e.g. "--vae-on-cpu", "--clip-on-cpu",
	// a flash-attention toggle). Config-driven so a canary-gated promotion is a
	// config edit, never a code change.
	SdcppExtraArgs []string `json:"sdcpp_extra_args,omitempty"`
	// --- generative inpainting (inpaint_image) ---
	// InpaintScript is the absolute path to render/comfy-inpaint.mjs. Empty = no
	// inpaint route (the task defers cleanly), like an empty ImageGenScript.
	InpaintScript string `json:"inpaint_script,omitempty"`
	// InpaintCkpt is the SDXL-class checkpoint this machine inpaints with. Inpainting
	// is a latent-space technique (VAEEncodeForInpaint); a pixel-space DiT binding
	// (HiDream) is NOT valid here even when it is the machine's imagegen_ckpt.
	InpaintCkpt      string  `json:"inpaint_ckpt,omitempty"`
	InpaintVAE       string  `json:"inpaint_vae,omitempty"`
	InpaintSteps     int     `json:"inpaint_steps,omitempty"`
	InpaintCFG       float64 `json:"inpaint_cfg,omitempty"`
	InpaintSampler   string  `json:"inpaint_sampler,omitempty"`
	InpaintScheduler string  `json:"inpaint_scheduler,omitempty"`
	// InpaintTimeoutSec bounds one inpaint render (default 900).
	InpaintTimeoutSec int `json:"inpaint_timeout_sec,omitempty"`
	// InpaintEngine: "" = the ComfyUI route above; "sdcpp" = render/sdcpp-inpaint.mjs, which
	// runs sd-cli -i/--mask on the image lane's own binding (sdcpp_bin, sdcpp_model,
	// sdcpp_model_kind, sdcpp_vae, sdcpp_llm and the other model keys, with imagegen_steps,
	// imagegen_cfg and imagegen_sampler), so it needs no ComfyUI and no weight of its own.
	InpaintEngine string `json:"inpaint_engine,omitempty"`
	// InpaintSdcppScript is the runner (default render/sdcpp-inpaint.mjs).
	InpaintSdcppScript string `json:"inpaint_sdcpp_script,omitempty"`
	// InpaintSdcppBackend is sd-cli's --backend for this route (required, never cpu).
	// InpaintSdcppExtraArgs go to sd-cli verbatim after the screen (the image lane's
	// sdcpp_extra_args are NOT forwarded: on the AMD tier they hold --vae-on-cpu).
	InpaintSdcppBackend   string   `json:"inpaint_sdcpp_backend,omitempty"`
	InpaintSdcppExtraArgs []string `json:"inpaint_sdcpp_extra_args,omitempty"`
	// --- generative, mask-free image edit (edit_image_generative) ---
	// A THIRD edit-shaped route, deliberately distinct from its two siblings:
	// edit_image is deterministic PIL ops, inpaint_image re-denoises inside a
	// user-supplied mask, and this rewrites the whole frame from a text
	// instruction with no mask (Qwen-Image-Edit class).
	// NAMED GenEdit*, not Edit*: Edit* is already taken by the DETERMINISTIC PIL
	// route (EditPython, EditTimeoutSec). Two different routes sharing an `edit_`
	// prefix would collide in Go and, worse, in the JSON config.
	// GenEditScript is the absolute path to render/comfy-edit.mjs. Empty = no
	// generative-edit route (the task defers cleanly), like an empty ImageGenScript.
	GenEditScript string `json:"gen_edit_script,omitempty"`
	// GenEditUnet is the diffusion-transformer unet this machine edits with — a .gguf
	// (loaded via UnetLoaderGGUF) or a .safetensors (UNETLoader). NOT a checkpoint:
	// the text encoder and VAE are bound separately below.
	GenEditUnet string `json:"gen_edit_unet,omitempty"`
	// GenEditPreset pairs steps+cfg+LoRA as a matched triple: full | lightning8 |
	// lightning4. Overriding half the pairing renders successfully and looks wrong,
	// so prefer switching preset over hand-setting GenEditSteps/GenEditCFG.
	GenEditPreset string `json:"gen_edit_preset,omitempty"`
	// GenEditLoRA overrides the preset's distillation LoRA. Normally leave empty.
	GenEditLoRA         string  `json:"gen_edit_lora,omitempty"`
	GenEditLoRAStrength float64 `json:"gen_edit_lora_strength,omitempty"`
	// GenEditCLIP / GenEditVAE are the companion text encoder and VAE. Empty = the
	// runner's own defaults (qwen_2.5_vl_7b_fp8_scaled / qwen_image_vae).
	GenEditCLIP      string  `json:"gen_edit_clip,omitempty"`
	GenEditVAE       string  `json:"gen_edit_vae,omitempty"`
	GenEditSteps     int     `json:"gen_edit_steps,omitempty"`
	GenEditCFG       float64 `json:"gen_edit_cfg,omitempty"`
	GenEditSampler   string  `json:"gen_edit_sampler,omitempty"`
	GenEditScheduler string  `json:"gen_edit_scheduler,omitempty"`
	// GenEditSchedule picks the qwen-image-2.1 edit graph's sigma schedule: "comfy"
	// (KSampler on ComfyUI's fixed model shift, the default) or "turbo" (the
	// Qwen-Image-2.1-Turbo checkpoint's saved 8-step sigmas; steps must be 8). The
	// 2511 graph ignores it.
	GenEditSchedule string `json:"gen_edit_schedule,omitempty"`
	// GenEditMegapixels fixes the edit's working canvas — and therefore its OUTPUT
	// resolution, since the scaled image is what the sampler denoises. 0 (the default)
	// means "follow the source": the runner measures the source file and targets its
	// actual megapixels, held inside 0.9-2.0 so an in-band source renders at exactly its
	// own size. Set this only to pin every edit on the machine to one fixed size.
	//
	// Sized in the same megapixels*1024*1024 units as ComfyUI's ImageScaleToTotalPixels
	// (so 2.0 is exactly 2048x1024), range 0.01-16.0. Raising it costs VRAM and time
	// roughly linearly in total pixels, on a seat bound to a ~15 GB unet.
	GenEditMegapixels float64 `json:"gen_edit_megapixels,omitempty"`
	// GenEditTimeoutSec bounds one generative edit (default 1800). Measured on a
	// 2-card 16 GB box: ~4.5 min of fixed overhead (ComfyUI cold start + a 15.4 GB
	// GGUF load) before sampling starts, then ~7 s/step.
	GenEditTimeoutSec int `json:"gen_edit_timeout_sec,omitempty"`
	// GenEditFamily selects the edit graph: "" / "qwen-image-edit-2511" = the 2511
	// graph (one image, presets), "qwen-image-2.1" = the 2.1 multi-reference graph
	// (up to 10 images, the first the target; no presets). The 2.1 weights are
	// non-commercial, so bind it as a named gen_edit_families overlay (ADR 0058).
	GenEditFamily string `json:"gen_edit_family,omitempty"`
	// GenEditPlacement is ImageGenPlacement for the generative edit door ("multicard"; ""/"single" = one card): the 2511 fp8mixed or Q5_1 GGUF
	// DiT split over two leased non-display cards. Unset by default; a binding key of the gen_edit_families overlays.
	GenEditPlacement string `json:"gen_edit_placement,omitempty"`
	// GenEditResolution is the 2.1 encoder's reference size (px, a multiple of 32 up
	// to 4096; references are resized to about resolution^2). 0 = the builder default,
	// 1024 (the official default). qwen-image-2.1 only.
	GenEditResolution int `json:"gen_edit_resolution,omitempty"`
	// GenEditCacheDevice places the 2.1 prefix KV cache (QwenImage21Cache): auto |
	// gpu | cpu | off; "" = auto. "gpu" and "off" stay out of the host-RAM prefetch
	// path that ComfyUI #16443 aborts in on dynamic-VRAM edits. qwen-image-2.1 only.
	GenEditCacheDevice string `json:"gen_edit_cache_device,omitempty"`
	// GenEditLicense / GenEditCommercialUse: the default edit binding's license tag,
	// same contract as imagegen_license / imagegen_commercial_use.
	GenEditLicense       string `json:"gen_edit_license,omitempty"`
	GenEditCommercialUse *bool  `json:"gen_edit_commercial_use,omitempty"`
	// GenEditFamilies are NAMED, opt-in edit bindings (gen_edit_*/comfy_* overlays +
	// license + commercial_use), selected by the edit request's `family` param. Same
	// rules as ImageGenFamilies; the cleared set is editBindingKeys.
	GenEditFamilies map[string]FamilyOverlay `json:"gen_edit_families,omitempty"`
	// --- ESRGAN-family image upscale (upscale_image) ---
	// UpscaleScript is the path to render/comfy-upscale.mjs; shipped as a default like
	// RunGraphScript because the runner is generic — only the MODEL is per-machine.
	UpscaleScript string `json:"upscale_script,omitempty"`
	// UpscaleModel is the ComfyUI upscale_models filename this machine enlarges with
	// (e.g. 4x-UltraSharp.pth, RealESRGAN_x4plus.pth). Empty falls back to
	// VideoGenUpscaleModel — the same ESRGAN file the video route already binds — so a
	// box that upscales video upscales stills with no extra key (EffectiveUpscaleModel).
	// Both empty = no upscale route (the task defers cleanly).
	UpscaleModel string `json:"upscale_model,omitempty"`
	// UpscaleTimeoutSec bounds one upscale (default 600): the render itself is seconds,
	// the budget is the cold ComfyUI start.
	UpscaleTimeoutSec int `json:"upscale_timeout_sec,omitempty"`
	// UpscaleEngine: "" = the ComfyUI route above; "sdcpp" = render/sdcpp-upscale.mjs, which
	// runs `sd-cli -M upscale --upscale-model <upscale_sdcpp_model>` with no ComfyUI. The
	// scale comes from the model; a --scale/--width/--height that differs from it is met by
	// an ffmpeg lanczos resample of the model's output.
	UpscaleEngine string `json:"upscale_engine,omitempty"`
	// UpscaleSdcppScript is the runner (default render/sdcpp-upscale.mjs).
	UpscaleSdcppScript string `json:"upscale_sdcpp_script,omitempty"`
	// UpscaleSdcppBin is the absolute sd-cli; UpscaleSdcppModel the full path of the
	// ESRGAN-family weight (.safetensors or .pth); UpscaleSdcppBackend sd-cli's --backend
	// (required, never cpu); UpscaleSdcppExtraArgs go to sd-cli verbatim after the screen.
	UpscaleSdcppBin       string   `json:"upscale_sdcpp_bin,omitempty"`
	UpscaleSdcppModel     string   `json:"upscale_sdcpp_model,omitempty"`
	UpscaleSdcppBackend   string   `json:"upscale_sdcpp_backend,omitempty"`
	UpscaleSdcppExtraArgs []string `json:"upscale_sdcpp_extra_args,omitempty"`
	// --- video / audio generation (generate_video / generate_audio) ---
	// VideoGenScript is the path to render/comfy-video.mjs (the I2V lifecycle wrapper).
	// Empty = no video route (the task defers cleanly), like an empty ImageGenScript.
	VideoGenScript string `json:"videogen_script,omitempty"`
	// RunGraphScript is the generic run-graph runner (offload_run_graph / run-graph):
	// render/comfy-run-graph.mjs. It executes an arbitrary ComfyUI API-format graph and
	// satisfies its per-workflow node manifest. Empty = no run-graph route (defers).
	RunGraphScript string `json:"run_graph_script,omitempty"`
	// VoiceGenScript is the path to render/tts.mjs (Chatterbox TTS; comfyManaged:false).
	// It serves generate_audio kind=voice. Empty = voice defers.
	VoiceGenScript string `json:"voicegen_script,omitempty"`
	// TTSEndpoint (0.113.25) is an OpenAI-compatible speech server — base URL,
	// no /v1 (e.g. VoiceStudio on http://127.0.0.1:3900). It serves
	// generate_audio kind=voice when the request says voice=endpoint, or by
	// default when no voicegen_script is bound on this box. The server owns
	// its GPU: this lane takes no media lease. Empty = the lane is absent.
	TTSEndpoint string `json:"tts_endpoint,omitempty"`
	// TTSModel / TTSVoice are what the endpoint is asked for; empty = the
	// OpenAI alias `tts-1` (every compatible server maps it to its default
	// engine — VoiceStudio rejects `default` as a model) and the server's
	// default voice. TTSAPIKey is sent as a bearer token when set.
	TTSModel  string `json:"tts_model,omitempty"`
	TTSVoice  string `json:"tts_voice,omitempty"`
	TTSAPIKey string `json:"tts_api_key,omitempty"`
	// VoiceGenRef is the default reference clip for the GENERALIST voice path (es-MX
	// zero-shot clone). Empty = Chatterbox's built-in voice. Used only when the request
	// has no "clone" param. Per-machine path — never a hardcoded voice.
	VoiceGenRef string `json:"voicegen_ref,omitempty"`
	// VoiceGenFTModel / VoiceGenFTBaseDir / VoiceGenFTRef locate a per-machine FINE-TUNED
	// voice: the merged Chatterbox T3 safetensors, the base engine dir it loads from
	// (ve/s3gen/t3_cfg + grapheme tokenizer.json), and a reference clip. All empty = this
	// box has no fine-tuned voice, so voice=finetuned defers. Shared code ships NO path.
	VoiceGenFTModel   string `json:"voicegen_ft_model,omitempty"`
	VoiceGenFTBaseDir string `json:"voicegen_ft_base_dir,omitempty"`
	VoiceGenFTRef     string `json:"voicegen_ft_ref,omitempty"`
	// VoiceGenFTLang is metadata/record for the fine-tuned voice (e.g. "es"). The FT
	// English-engine path does NOT thread language_id; kept for record + future use.
	VoiceGenFTLang string `json:"voicegen_ft_lang,omitempty"`
	// VoiceGenFT{Temperature,CFGWeight,Exaggeration,RepetitionPenalty} are the per-machine
	// generate() recipe for the fine-tuned voice. 0 = no flag passed (the worker's own
	// default). The tuned values live only in this machine's config, never in shared code.
	VoiceGenFTTemperature       float64 `json:"voicegen_ft_temperature,omitempty"`
	VoiceGenFTCFGWeight         float64 `json:"voicegen_ft_cfg_weight,omitempty"`
	VoiceGenFTExaggeration      float64 `json:"voicegen_ft_exaggeration,omitempty"`
	VoiceGenFTRepetitionPenalty float64 `json:"voicegen_ft_repetition_penalty,omitempty"`
	// MusicGenScript is the path to the ACE-Step music worker (render/comfy-music.mjs,
	// ComfyUI). It serves generate_audio kind=music. Default render/comfy-music.mjs (the
	// B3 worker); set "" to disable (music defers) if the ACE-Step checkpoint isn't present.
	MusicGenScript string `json:"musicgen_script,omitempty"`
	// VideoGenTimeoutSec bounds one video render: ComfyUI cold-start + a long I2V
	// render (Wan native two-stage is slow). Default 1500 (25min).
	VideoGenTimeoutSec int `json:"videogen_timeout_sec,omitempty"`
	// VideoGenWidth / VideoGenHeight / VideoGenFrames are this machine's DEFAULT I2V
	// output size — a per-machine knob so a 16GB box renders 720p while an 8GB box
	// stays at the builder's 480p default. A per-request width/height/frames always
	// wins; 0 = use the builder default (no flag passed). Keeps the harness
	// hardware-agnostic (resolution is config, not a constant).
	VideoGenWidth  int `json:"videogen_width,omitempty"`
	VideoGenHeight int `json:"videogen_height,omitempty"`
	VideoGenFrames int `json:"videogen_frames,omitempty"`
	// VideoGenUpscaleModel is this machine's post-decode upscale model (e.g. an ESRGAN
	// "4x-UltraSharp.pth"); when a request asks to upscale, the video runner uses it +
	// the target size below. Empty = the machine has no upscale model, so upscale is a
	// no-op there. Per-machine + config-driven — never a hardcoded model name.
	VideoGenUpscaleModel  string `json:"videogen_upscale_model,omitempty"`
	VideoGenUpscaleWidth  int    `json:"videogen_upscale_width,omitempty"`
	VideoGenUpscaleHeight int    `json:"videogen_upscale_height,omitempty"`
	// EditPython is the PIL engine for edit_image (a python with Pillow). Empty =
	// derive <comfy_dir>/.venv python (mediaops.ResolveEditPython); unresolvable =
	// edit ops defer. GimpConsolePath is the gimp-console binary for flatten_design
	// (.xcf/.psd -> flat raster + layer list); empty = that op defers. Both are pure
	// CPU (no GPU lock). EditTimeoutSec bounds one edit/media op (default 300).
	EditPython      string `json:"edit_python,omitempty"`
	GimpConsolePath string `json:"gimp_console_path,omitempty"`
	EditTimeoutSec  int    `json:"edit_timeout_sec,omitempty"`
	// YtDlpPath is the absolute path to a yt-dlp executable, the subtitle adapter of offload_research. Empty (the
	// default) = the adapter is OFF and a YouTube URL is read as an ordinary page: the harness never searches PATH for
	// the binary and never installs it. The binary is invoked subtitles-only (--skip-download, no cookies, no config
	// file, no retry) after the URL has passed the public-web guard; see docs/systems/delegation-client.md. On Windows
	// it must name an .exe or a wrapper .cmd: the zipapp is a shebang script, launchable directly only on POSIX.
	YtDlpPath string `json:"ytdlp_path,omitempty"`
	// YtDlpSHA256 is the optional sha256 (64 hexadecimal digits) of the file at YtDlpPath. Empty (the default) = the
	// path is trusted as written and nothing is hashed. When set, the file is hashed before every run and a mismatch
	// refuses to run it. On Windows with a wrapper .cmd the hash covers the wrapper, not the interpreter or the
	// script it calls.
	YtDlpSHA256 string `json:"ytdlp_sha256,omitempty"`
	// --- composition (offload_compose_video / compose-video; ADR 0059) ---
	// A CPU-class lane: HyperFrames renders an HTML/CSS composition to video with
	// headless Chrome in SOFTWARE GL + ffmpeg, so it takes NO GPU lease and no
	// withGpuSlot (ADR 0026: a media lease would stall text-seat loads) — only its
	// own in-process slot. Every key defaults EMPTY: the route is NOT CONFIGURED
	// until the installer's hyperframes step (or an operator) binds all three of
	// compose_script, hyperframes_dir and hyperframes_browser_path.
	//
	// ComposeScript is the runner, render/compose-hyperframes.mjs — the ONLY door
	// to the HyperFrames CLI (env allowlist, --json on every call, subcommand
	// allowlist, typed COMPOSE-FAIL classes).
	ComposeScript string `json:"compose_script,omitempty"`
	// HyperframesDir holds the project-local install
	// (<dir>/node_modules/hyperframes, the newest npm release at install, no lockfile). Never a
	// global npm install: a global HyperFrames self-upgrades in a detached process.
	// HyperFrames' own state (~/.hyperframes, the managed Chrome cache) lives in
	// <dir>/home — the runner gives the CLI that directory as HOME.
	HyperframesDir string `json:"hyperframes_dir,omitempty"`
	// HyperframesBrowserPath is the chrome-headless-shell the runner hands HyperFrames
	// (HYPERFRAMES_BROWSER_PATH). "auto" (BrowserAuto, what the installers write) is the
	// managed chrome-headless-shell that HyperFrames' installed release resolves at render
	// time under <hyperframes_dir>/home (fetched on first use when the release wants a
	// newer one), kept current by `install hyperframes` and `update`. An explicit path
	// binds that one file and never follows a release; it stays valid for operators who
	// want a specific browser. Explicit because the CLI's own resolution prefers a NEWER
	// build in ~/.cache/puppeteer over the managed one.
	HyperframesBrowserPath string `json:"hyperframes_browser_path,omitempty"`
	// ComposeTimeoutSec bounds one composition end to end (lint + check + render +
	// verify + snapshots). Default 1800.
	ComposeTimeoutSec int `json:"compose_timeout_sec,omitempty"`
	// ComposeWorkers is the render worker count: "" or "auto" = HyperFrames' own
	// sizing, else an integer 1-24 (each worker is one Chrome, ~256 MB). A request's
	// workers wins. On the 36-thread reference box neither setting wins consistently for
	// a 150-frame 1080p card (two sessions: 1 worker 21.2 s vs auto 24-25 s, then 16.4 s
	// vs 14.6-15.3 s), so the default stays HyperFrames' own sizing.
	ComposeWorkers string `json:"compose_workers,omitempty"`
	// ComposeCacheDir holds the runner's work dirs, HyperFrames' extracted-frame
	// cache and its temp frames (#4060: the disk-capture headroom gate refuses a
	// render on a small system drive). "" = <media_dir>/.compose-cache.
	ComposeCacheDir string `json:"compose_cache_dir,omitempty"`
	// ComposeQuality is the default encoder preset: draft | standard | high.
	// Default "high" (libx264 slow, CRF 15) — quality first; a request may ask for less.
	ComposeQuality string `json:"compose_quality,omitempty"`
	// --- browse lane (offload_browse / agent `browse`; ADR 0060) ---
	// An OPT-IN lane that drives the operator's own, already-running Chromium
	// browser toward a natural-language goal. A Python sidecar
	// (setup/browse/runner.py: browser-use's jev-ultrafast loop over
	// browser-harness/CDP) owns the browser; the harness owns every model call.
	// Every key defaults EMPTY: the lane is NOT CONFIGURED until browse_python,
	// browse_script and a LOOPBACK browse_decision_url are all bound.
	//
	// BrowsePython is the sidecar venv's interpreter (setup/browse/install.ps1
	// prints it); BrowseScript is the installed runner.py.
	BrowsePython string `json:"browse_python,omitempty"`
	BrowseScript string `json:"browse_script,omitempty"`
	// BrowseDecisionURL is a TypeSafe-shaped decision endpoint (POST
	// /v1/systemone) that the harness proxies the sidecar's typed choices to. It
	// MUST be plain http on a loopback host: the harness holds no provider key,
	// so the only shape it will call is a local service that holds its own
	// (BrowseDecisionURLAllowed). The bearer, if the endpoint wants one, comes
	// from the LOCAL_OFFLOAD_BROWSE_BEARER env var at call time — never a config
	// field, and never passed to the sidecar.
	BrowseDecisionURL string `json:"browse_decision_url,omitempty"`
	// BrowseBrowser pins which running browser the sidecar attaches to:
	// "chrome" | "edge" | "brave" | "chromium", or "" for browser-harness's own
	// discovery order (Chrome, then Edge, then Brave — the first one with remote
	// debugging allowed wins). The browser must already run with "Allow remote
	// debugging for this browser instance" ticked at <browser>://inspect.
	BrowseBrowser string `json:"browse_browser,omitempty"`
	// BrowseCDPURL pins the lane to ONE browser endpoint instead of discovery: a
	// dedicated agent profile started with its own --remote-debugging-port and
	// --user-data-dir (e.g. "http://127.0.0.1:9333"). It wins over browse_browser.
	// Recent Chromium builds ask the operator to approve EVERY new debugging
	// connection to the main profile ("Allow remote debugging for this browser
	// instance"); a dedicated instance started with the flag does not, and keeps the
	// agent out of the operator's everyday profile. http:// (resolved through
	// /json/version) or ws://, loopback host, explicit port — anything else leaves
	// the lane unregistered (BrowseCDPURLAllowed).
	BrowseCDPURL string `json:"browse_cdp_url,omitempty"`
	// BrowseActivateTab makes the sidecar bring the lane's own tab to the front of its
	// window once per run (CDP Target.activateTarget), so the page renders frames like a
	// foreground tab. The lane opens that tab in the background, and Chromium produces
	// almost no frames for a background tab: a dialog's open transition starts late or
	// not at all and the model reads an empty page. OPT-IN, default false, and honoured
	// only together with browse_cdp_url (EffectiveBrowseActivateTab): activating the tab
	// switches the window's active tab, which must never be the tab the operator is looking
	// at, so it is for a dedicated agent browser that nobody watches. Against the
	// operator's everyday browser (discovery or browse_browser) it is ignored, and the
	// load says so.
	BrowseActivateTab bool `json:"browse_activate_tab,omitempty"`
	// BrowseTimeoutSec bounds one browse run end to end. Default 300.
	BrowseTimeoutSec int `json:"browse_timeout_sec,omitempty"`
	// BrowseMaxActions is the default executed-action budget for one run (a
	// request may ask for fewer or more, never above BrowseMaxActionsCeiling,
	// which is jev-ultrafast's own loop cap). Default 30.
	BrowseMaxActions int `json:"browse_max_actions,omitempty"`
	// BrowseCaptureDir holds network captures a caller asked for (redacted
	// JSONL). "" = <state_dir>/browse-captures, or the OS temp dir if no state dir.
	BrowseCaptureDir string `json:"browse_capture_dir,omitempty"`
	// VideoGenUnetHigh / VideoGenUnetLow / VideoGenTextEncoder bind THIS machine's Wan 2.2
	// expert weights + text encoder by filename (quality-first weight binding — e.g. a box
	// with the VRAM/RAM headroom names fp8_scaled/fp16 files instead of the render script's
	// Q4 GGUF defaults). Empty = the render script's defaults, exactly as before. The loader
	// is chosen by extension in the script (.gguf vs .safetensors); no model name is baked
	// into shared code.
	VideoGenUnetHigh    string `json:"videogen_unet_high,omitempty"`
	VideoGenUnetLow     string `json:"videogen_unet_low,omitempty"`
	VideoGenTextEncoder string `json:"videogen_text_encoder,omitempty"`
	// VideoGenWanVirtualVramGB is the Wan 2.2 graph's DisTorch2 `virtual_vram_gb`: GiB of
	// EACH expert the loader parks in system RAM (donor "cpu"), so the card holds the
	// rest. It was a constant 7 in render/wf-wan22-i2v.mjs, which is a per-card number:
	// on an 8 GB card under the driver's "Prefer No Sysmem Fallback" policy, 7 on a
	// 15.4 GB Q8_0 expert asks for ~8.4 GB and OOMs (<node-e> reg3b, 2026-09-22), while
	// 11 got through the load and hung the card. Each node sets its MEASURED value.
	// Default 7 = the builder's value, so a config without the key renders exactly as
	// before; 0 or unset passes nothing and the builder keeps its own default; negative
	// is a config finding. Not the LTX-2.5 pool (videogen_pool_vvram_gb): that one is
	// VRAM borrowed from a donor CARD, this one is RAM.
	VideoGenWanVirtualVramGB float64 `json:"videogen_wan_virtual_vram_gb,omitempty"`
	// VideoGenWanLoader picks the Wan 2.2 expert loader (render/wf-wan22-i2v.mjs):
	// "" or "auto" = decide per expert file by extension, exactly as before this
	// key existed (.gguf -> the DisTorch2/MultiGPU wrapper, .safetensors -> the
	// plain native UNETLoader — no virtual_vram, ComfyUI's own dynamic-VRAM
	// streaming does the offload instead); "native" forces the plain loader
	// (refused if either expert is a .gguf — DynamicVRAM cannot stream GGUF, see
	// videogen_family's doc); "gguf-distorch" forces the DisTorch2/MultiGPU
	// wrapper on BOTH experts regardless of extension (the historical behavior,
	// still needed on a card too small for the native/streaming path or while
	// ComfyUI-MultiGPU still serves a mixed-precision box). A config that never
	// sets this key renders byte-identical to before the key existed.
	VideoGenWanLoader string `json:"videogen_wan_loader,omitempty"`
	// VideoGenWanDecode picks how the Wan 2.2 graph turns its latent into frames
	// (render/wf-wan22-i2v.mjs, passed as --wan-decode): "tiled" (the default; "" reads the
	// same) keeps the tiled VAEDecodeTiled node the graph always used, so a config that never
	// sets the key renders exactly as before; "plain" forces the plain VAEDecode; "auto" runs
	// it on a render card of at least 12 GiB and the tiled node below that, reading the card's
	// size from the ComfyUI the runner submits to (GET /system_stats), and falls back to tiled
	// when it cannot. "plain" and "auto" are an explicit opt-in. The graph used to hard-code
	// the tiled node. Why tiled and not auto: auto would run the plain decode by default on
	// every 16 GB card, but no render at the 16 GB tiers' own shape (1280x720x81) was ever run
	// with plain. ComfyUI's own estimate there is 12.0 GiB of a 15.9 GiB card, its VAE.decode
	// retries an out-of-memory plain decode tiled only once, and a second out-of-memory fails a
	// ~70-minute render after sampling (the harness runs ComfyUI with --cache-none, so a failed
	// decode is a failed render). The one measurement, on an RTX 5060 Ti 16 GB (A/B
	// 2026-10-03): plain 38 s at a 10.3 GB peak against tiled 412 s at 3.2 GB (that A/B's
	// tiled arm was one chunk), 45 dB PSNR between them, was taken with ComfyUI dynamic VRAM
	// on and a clip of unrecorded shape. The default flips to "auto" only after a live
	// acceptance render at the tier shape shows a ~40 s decode with no "Ran out of memory when
	// regular VAE decoding" line in the ComfyUI log (docs/systems/media-generation.md, "The Wan
	// decode is per card"). Only the Wan graph reads it: LTX 2.5 and Hunyuan 1.5 decode through
	// other VAEs nobody measured and keep VAEDecodeTiled. Default "tiled" = the runner's own
	// default (WAN_DECODE_DEFAULT; TestWanDecodeMirrorsTheBuilder keeps them equal).
	VideoGenWanDecode string `json:"videogen_wan_decode,omitempty"`
	// VideoGenPlacement is the placement of the Wan 2.2 video seat ("" or "single" = one render card, today's; "multicard" = the card-only
	// placement on the box's two non-display cards, render/wan-multicard.mjs: no host RAM, the experts are the fp8 safetensors files or the
	// Q8_0 GGUF files, named by videogen_unet_high / videogen_unet_low, which the placement requires). The door leases the pair, passes
	// --wan-placement multicard and drops the single-card pin and dynamic VRAM, the way gen_edit_placement does for the edit door. The Wan 2.2 graph
	// has it, and so has LTX-2.5 (videogen_family ltx25: one int8 DiT split over the pair with the compute card as cuda:0, the text encoder released
	// after the prompt is encoded; it has no experts and needs a .safetensors transformer, not the bf16 one); any other family renders as before. An
	// unknown value is a config error.
	VideoGenPlacement string `json:"videogen_placement,omitempty"`
	// VideoGenWanResidentGB is videogen_placement multicard's --wan-resident-gb: the GiB of each expert kept on the compute card (0 = the
	// runner's own default, 3; the lower bound of 0 GiB resident is therefore set on the runner, not here). 0..64. For LTX-2.5 it is the GiB of the
	// DiT kept on the compute card (0 = the runner's default, 9).
	VideoGenWanResidentGB float64 `json:"videogen_wan_resident_gb,omitempty"`
	// VideoGenFamily selects the I2V graph family the video route renders with:
	// "" or "wan22" = the Wan 2.2 two-expert graph (legacy default, unchanged);
	// "ltx25" = the LTX-2.5 22B distilled joint-audio two-pass graph (the measured
	// 2026-08-12 video-seat verdict, bound by Seat Frontier Leg 3). Mirrors the
	// imagegen_family switch introduced for the krea2 image seat.
	VideoGenFamily string `json:"videogen_family,omitempty"`
	// VideoGenFamilies binds PER-FAMILY weight/behavior overrides, keyed by the
	// same family spelling as videogen_family (ltx25 | wan22 | hunyuan | h3) —
	// see VideoFamilyBinding. It exists because every videogen_* weight key below
	// (transformer, text encoder, VAEs, unet high/low, frames/fps/width/height)
	// used to be a SINGLE machine-wide value applied to whichever family actually
	// rendered — so a request's explicit `model` override (offload_generate_video's
	// documented per-request family switch) silently handed a DIFFERENT family's
	// text encoder/transformer to the graph it built (bigger-models-2026-09-24.md,
	// "Interim Phase 2 round 2": a bare Wan override on an ltx25-bound <node-b> would
	// have received the LTX Gemma text encoder). videogen_families[name] is
	// consulted ONLY when the resolved render family differs from this box's own
	// videogen_family; the box's default family keeps reading the flat keys above
	// exactly as before. A family with no entry here — including the box's own
	// default, and any OTHER family nobody has scoped yet — falls back to those
	// same flat keys unchanged: deliberate back-compat, since a box's flat keys
	// may intentionally carry a DIFFERENT family's weights as a fallback (e.g.
	// Wan GGUF files bound here on an ltx25-seated box so a bare `model:"wan"`
	// override still renders with them). A config that has never set
	// videogen_families is therefore byte-for-byte unaffected; an operator closes
	// one family's cross-family leak by adding only that family's entry here —
	// see (Config).ResolveVideoFamilyBinding.
	VideoGenFamilies map[string]VideoFamilyBinding `json:"videogen_families,omitempty"`
	// VideoGenSdcppScript is the runner for a videogen_families entry whose engine is
	// "sdcpp" (CT-49; default render/sdcpp-video.mjs, resolved against the executable dir).
	VideoGenSdcppScript string `json:"videogen_sdcpp_script,omitempty"`
	// LTX-2.5 per-machine weight bindings (filenames under the ComfyUI model dirs;
	// empty = the render script's family defaults). Transformer = the int8 convrot
	// DiT; the conv VIDEO VAE pairs with it; the AUDIO VAE and ×2 latent spatial
	// upscaler complete the two-pass joint-AV recipe. VideoGenFPS is the family's
	// native frame rate (LTX 24; the Wan graph keeps its own 16 default).
	VideoGenTransformer    string `json:"videogen_transformer,omitempty"`
	VideoGenVideoVAE       string `json:"videogen_video_vae,omitempty"`
	VideoGenAudioVAE       string `json:"videogen_audio_vae,omitempty"`
	VideoGenLatentUpscaler string `json:"videogen_latent_upscaler,omitempty"`
	VideoGenFPS            int    `json:"videogen_fps,omitempty"`
	// Pooled loading for the video DiT (house 32GB-pool doctrine, same shape as the
	// imagegen_pool_* keys): >0 routes the transformer through DisTorch2 ratio mode
	// with this much VRAM borrowed from the donor card. 0 = plain single-card loader.
	VideoGenPoolVvramGB float64 `json:"videogen_pool_vvram_gb,omitempty"`
	VideoGenPoolCompute string  `json:"videogen_pool_compute,omitempty"`
	VideoGenPoolDonor   string  `json:"videogen_pool_donor,omitempty"`
	// AnimateGenScript is the path to render/comfy-animate.mjs (WAN-Animate-2
	// character animation: driver video + reference image → retargeted clip).
	// Empty = the route defers ("no animate route configured").
	AnimateGenScript string `json:"animategen_script,omitempty"`
	// AnimateGenTimeoutSec bounds one animate render: ComfyUI cold-start + an
	// 81-frame Motion Transfer chunk (measured 298.5s warm at 480x854 on the
	// reference box) + decode. Default 1800 (30min).
	AnimateGenTimeoutSec int `json:"animategen_timeout_sec,omitempty"`
	// AnimateGenUnet / AnimateGenTextEncoder / AnimateGenClipVision / AnimateGenVAE
	// bind THIS machine's WAN-Animate-2 files by ComfyUI filename (quality-first
	// weight binding, same pattern as the videogen_* keys). Unset = the render
	// script's defaults (the reference box's on-disk names).
	AnimateGenUnet        string `json:"animategen_unet,omitempty"`
	AnimateGenTextEncoder string `json:"animategen_text_encoder,omitempty"`
	AnimateGenClipVision  string `json:"animategen_clip_vision,omitempty"`
	AnimateGenVAE         string `json:"animategen_vae,omitempty"`
	// AnimateGenWidth / AnimateGenHeight are this machine's default working
	// resolution for the driver resize (0 = the builder's 482x854 template default).
	AnimateGenWidth  int `json:"animategen_width,omitempty"`
	AnimateGenHeight int `json:"animategen_height,omitempty"`
	// AnimateGenPlacement is the placement of the WAN-Animate-2 animate seat ("" or "single" = one render card, today's; "multicard" = the card-only
	// placement on the box's two non-display cards, render/wan-multicard.mjs: no host RAM). The distilled int8 DiT is 15.5 GiB, which one 16 GB card
	// cannot hold with the sampler's activations and a --gpu-only node cannot stream, so the door leases the pair, passes --placement multicard to
	// render/comfy-animate.mjs and drops the single-card pin and dynamic VRAM, the way videogen_placement does for the video door. The DiT is split over
	// the pair with the compute card as cuda:0, the umt5 encoder and clip_vision_h and the VAE sit on the storage card, and the encoder is released after
	// the prompt is encoded. It needs a .safetensors int8 DiT (animategen_unet unset is the builder's own int8 file); the sd.cpp engine (animategen_engine
	// "sdcpp") never reads it. The recipe row the fleet advertises (wan-animate2: name and files) does not carry it. An unknown value is a config error.
	AnimateGenPlacement string `json:"animategen_placement,omitempty"`
	// AnimateGenResidentGB is animategen_placement multicard's --resident-gb: the GiB of the DiT kept on the compute card (0 = the runner's own default,
	// 5; the arithmetic for two 14.996 GiB cards is render/wan-multicard.mjs checkAnimateResident). 0..64.
	AnimateGenResidentGB float64 `json:"animategen_resident_gb,omitempty"`
	// --- iGPU media engines (CT-49): animate / voice / music on a Vulkan iGPU ---
	// Every key below is optional and a box that sets none of them behaves exactly as
	// before. The engines are spawn-per-job native CLIs under the media lease, and NO
	// model runs on CPU on any of them: a cpu (or unset) backend is refused at config
	// load (doctor fails), in mediacap and in the pipeline (a typed defer), and the
	// render scripts fail with CPU_PLACEMENT when their engine's log shows a module on
	// the CPU.
	//
	// AnimateGenEngine: "" = ComfyUI WAN-Animate-2 (animategen_script, above);
	// "sdcpp" = render/sdcpp-animate.mjs: ffmpeg frames -> depth-anything.cpp depth
	// PNGs -> sd.cpp Wan2.1 VACE 1.3B with the depth directory as --control-video.
	AnimateGenEngine string `json:"animategen_engine,omitempty"`
	// AnimateGenSdcppScript is the runner (default render/sdcpp-animate.mjs, resolved
	// against the executable dir like every render script).
	AnimateGenSdcppScript string `json:"animategen_sdcpp_script,omitempty"`
	// AnimateGenSdcppBin / Model / VAE / T5xxl are full paths: sd-cli, the VACE GGUF,
	// the Wan2.1 VAE and the T5 text encoder. AnimateGenSdcppBackend is sd-cli's
	// --backend (required, never cpu); the depth step runs on the same device.
	AnimateGenSdcppBin     string `json:"animategen_sdcpp_bin,omitempty"`
	AnimateGenSdcppModel   string `json:"animategen_sdcpp_model,omitempty"`
	AnimateGenSdcppVAE     string `json:"animategen_sdcpp_vae,omitempty"`
	AnimateGenSdcppT5xxl   string `json:"animategen_sdcpp_t5xxl,omitempty"`
	AnimateGenSdcppBackend string `json:"animategen_sdcpp_backend,omitempty"`
	// AnimateGenSdcppModel is the VACE model: a .safetensors file (the Comfy-Org
	// wan2.1_vace_1.3B_fp16 loads) because the public VACE GGUFs lack
	// vace_patch_embedding.weight and sd-cli refuses them.
	// AnimateGenSdcppTAE is the OPT-IN tiny-autoencoder decode (sd-cli --taesd): a request
	// with fast=true uses it. Unset, fast is a no-op on this lane and the result says so.
	AnimateGenSdcppTAE string `json:"animategen_sdcpp_tae,omitempty"`
	// AnimateGenSdcppExtraArgs are appended to the sd-cli invocation (an element that
	// changes the backend or placement is refused).
	AnimateGenSdcppExtraArgs []string `json:"animategen_sdcpp_extra_args,omitempty"`
	// AnimateGenSdcppMaxTokens / AnimateGenSdcppVAEStride: the latent-token cap for the VACE
	// animate route (the reference image adds one latent frame); see
	// VideoFamilyBinding.SdcppMaxTokens. 0 = no cap; the stride (8 or 16) is required with a cap.
	AnimateGenSdcppMaxTokens int `json:"animategen_sdcpp_max_tokens,omitempty"`
	AnimateGenSdcppVAEStride int `json:"animategen_sdcpp_vae_stride,omitempty"`
	// AnimateGenDepthBin / AnimateGenDepthModel are the depth-anything.cpp binary and its
	// GGUF (full paths). AnimateGenDepthExtraArgs are appended to its invocation (its CLI
	// flags are bound in render/sdcpp-animate.mjs; this is the escape hatch).
	AnimateGenDepthBin       string   `json:"animategen_depth_bin,omitempty"`
	AnimateGenDepthModel     string   `json:"animategen_depth_model,omitempty"`
	AnimateGenDepthExtraArgs []string `json:"animategen_depth_extra_args,omitempty"`
	// AnimateGenSteps / CFG / FlowShift are the sdcpp animate recipe (0 = sd-cli's own
	// default); a per-request steps wins.
	AnimateGenSteps     int     `json:"animategen_steps,omitempty"`
	AnimateGenCFG       float64 `json:"animategen_cfg,omitempty"`
	AnimateGenFlowShift float64 `json:"animategen_flow_shift,omitempty"`
	// AnimateGenFrames is the frame count the sdcpp animate lane renders when a request names
	// none (a per-request frames always wins). 0 = the runner's own default (49). It is sized
	// together with animategen_width/height and animategen_sdcpp_max_tokens: the latent-token cap
	// is checked on the frame count the lane will actually render, so a box whose cap fits only
	// a short clip (the amd-gcn seed: 33 frames at 288x512) must name that clip here, or every
	// call that omits `frames` renders the default 49 and is refused as token_cap_exceeded.
	// sdcpp lane only (animategen_engine "sdcpp"): the ComfyUI route has its own 81-frame chunk
	// and ignores this key.
	AnimateGenFrames int `json:"animategen_frames,omitempty"`
	// VoiceGenEngine: "" = today's Chatterbox python worker (voicegen_script, tts.mjs);
	// "audiocpp" = render/audiocpp-generate.mjs --kind voice (audio.cpp's chatterbox
	// family, `--task tts`, or `clon` when a clone reference is given).
	VoiceGenEngine string `json:"voicegen_engine,omitempty"`
	// MusicGenEngine: "" = ComfyUI ACE-Step (musicgen_script, comfy-music.mjs);
	// "audiocpp" = render/audiocpp-generate.mjs --kind music (audio.cpp's ace_step
	// family, `--task gen`).
	MusicGenEngine string `json:"musicgen_engine,omitempty"`
	// MusicGenPlacement asks the typed music door for the CARD-ONLY placement ("multicard"; ""/"single" = today's one-card lease): ACE-Step 1.5 XL's DiT
	// (9.29 GiB) and its two text encoders and VAE (9.2 GiB) do not fit one 16 GB card together, so on a node of two equal cards it runs on two leased
	// non-display cards, the DiT whole on one and the encoders and VAE on the other, every weight in VRAM and none in host RAM
	// (render/multicard-recipes.json, row acestep/xl-turbo-bf16). Only the ComfyUI engine reads it. UNSET by default on every box
	// (docs/systems/media-generation.md, "Card-only music").
	MusicGenPlacement string `json:"musicgen_placement,omitempty"`
	// AudiocppScript is the runner for both audio kinds (default
	// render/audiocpp-generate.mjs). AudiocppBin is audiocpp_cli (full path).
	// AudiocppBackend (required, never cpu) and AudiocppDevice (a device index; "" = 0)
	// are its --backend and --device. AudiocppVoiceFamily / AudiocppMusicFamily are the
	// --family values ("" = chatterbox / ace_step); the *Model keys are the --model
	// paths (a GGUF file or a model package directory). AudiocppExtraArgs are appended.
	AudiocppScript      string   `json:"audiocpp_script,omitempty"`
	AudiocppBin         string   `json:"audiocpp_bin,omitempty"`
	AudiocppBackend     string   `json:"audiocpp_backend,omitempty"`
	AudiocppDevice      string   `json:"audiocpp_device,omitempty"`
	AudiocppVoiceFamily string   `json:"audiocpp_voice_family,omitempty"`
	AudiocppVoiceModel  string   `json:"audiocpp_voice_model,omitempty"`
	AudiocppMusicFamily string   `json:"audiocpp_music_family,omitempty"`
	AudiocppMusicModel  string   `json:"audiocpp_music_model,omitempty"`
	AudiocppExtraArgs   []string `json:"audiocpp_extra_args,omitempty"`
	// AudioGenTimeoutSec bounds one audio synthesis (TTS or ACE-Step). Default 720 (12min).
	AudioGenTimeoutSec int `json:"audiogen_timeout_sec,omitempty"`
	// GPUWaitMs is how long ANY GPU job queues behind the current lease holder before it
	// defers with the holder's detail. One knob for every GPU task.
	//
	// A busy card must QUEUE the job rather than drop it — that is what the single GPU
	// slot has always been for. It is BOUNDED because the caller is usually one tool
	// call, and a tool call that blocks for tens of minutes is indistinguishable from a
	// hang; past the window an honest "held by <class>, <n>s in" is more useful to a
	// caller that can retry. Default 90000 (90s), matching VisionGPUWaitSec so the two
	// GPU waiters behave alike.
	//
	// It REPLACES videogen_wait_ms (20min) and audiogen_wait_ms (2min), which are now
	// ignored. Those existed only so a cheap TTS was not starved behind a long video;
	// at a 90s ceiling that distinction buys nothing, and keeping them would have been
	// a trap — every install shipped with videogen_wait_ms=1200000 in its config, so
	// per-task overrides would have silently restored the 20-minute wait on upgrade.
	GPUWaitMs int `json:"gpu_wait_ms,omitempty"`
	// GPULockPath overrides the single-slot GPU lock DIRECTORY shared with the render
	// runners (render/gpu-lock.mjs). Empty = the runners' own default (the GPU_LOCK env,
	// else <os-tmpdir>/local-offload-gpu.lock). When set it is also threaded to every gen
	// runner as the GPU_LOCK env, so the Go-side vision gate (LO-1) and the Node runners
	// always contend on the SAME lock.
	GPULockPath string `json:"gpu_lock_path,omitempty"`
	// GPUCardScopedLeases (plan P2, default false) lets this host WRITE card-scoped GPU
	// leases: a lease that names its cards (record v2, per-card claims) instead of
	// fencing the whole node. Reading them is never gated. Setting this key is not
	// enough: the writer also needs the green reader audit marker (gpu/reader-audit.json)
	// that `gpu doctor` writes once no binary or Node reader on the host predates the
	// format, because such a reader sees a directory holding only device leases as a
	// free card. Without the marker the key is ignored with a warning.
	GPUCardScopedLeases bool `json:"gpu_card_scoped_leases,omitempty"`
	// GPULegacyScopeInference (plan P4, default false) lets the seat gates scope a LEGACY
	// whole-node lease, one an older binary wrote, by what its process tree actually runs
	// (a `--cuda-device N` on a command line, a launch marker tied to the lease, two sampled
	// readings of the cards its processes hold) instead of fencing every card. Only such a
	// record is ever scoped: a whole-node lease this binary wrote, an explicit --whole-node
	// included, is the whole node by its writer's word. Off, a legacy lease fences every seat,
	// exactly as it always did. It stays off until the read-only capture of what a real legacy
	// tree shows (plan P4 step 1, milestone P6) has been made on the host.
	GPULegacyScopeInference bool `json:"gpu_legacy_scope_inference,omitempty"`
	// GPUComfyOrder declares ComfyUI's device order for this box (plan P3): a comma
	// list naming EVERY card once, fastest first, each as an nvidia-smi index or a UUID
	// prefix ("1,0,2"). nvidia-smi cannot report CUDA's FASTEST_FIRST order and two
	// same-model cards cannot be ordered by anything it does report, so a command that
	// says `--cuda-device N` or COMFY_CUDA_DEVICE=N is turned into a card only when this
	// is set (or the box has one card). Unset, such a lease stays whole-node and says
	// why; nothing is ever guessed. Measure it with a CUDA_VISIBLE_DEVICES=<uuid> probe.
	GPUComfyOrder string `json:"gpu_comfy_order,omitempty"`
	// GPUMulticardOrder is which of this box's non-display cards the card-only placement at the typed doors (imagegen_placement, gen_edit_placement, musicgen_placement,
	// videogen_placement, animategen_placement: multicard) prefers: a comma list of nvidia-smi indices or UUID prefixes, the same element format as gpu_comfy_order ("2,0,1").
	// It matters on a box with more non-display cards than a recipe takes: the two-card recipes take the first two cards of the order and the LTX-2.5 video recipe the first
	// two to four (it takes every card it can use up to four), so listing the cards first is how a card on a narrower PCIe link, such as one in an external dock, is kept out of
	// the two-card recipes while LTX-2.5 may still use it for storage. Cards the list does not name follow the listed ones in lease-id order; unset is lease-id order. An element
	// that matches no card, a display card or a card whose display state the driver did not report is skipped, not an error. The display card is never in the placement
	// whatever this says.
	GPUMulticardOrder string `json:"gpu_multicard_order,omitempty"`
	// GPUHostRAMHeadroomGiB is the host memory every GPU lease grant keeps free beyond what
	// the lease declares (`gpu reserve --ram` and --ram-commit, the estimate from its model files, the class
	// default; internal/hostneed): a grant is admitted only while the available RAM, less the working set it
	// touches and what the leases already granted have yet to touch, stays at or above this, and the commit charge now, plus the
	// commit it declares, stays at or under physical RAM less this (a commit nobody stated, which is the --ram figure), or, for a
	// commit stated with --ram-commit where the OS enforces a commit limit, under the commit limit less this with what the leases
	// already granted have yet to be charged. It is also the margin of the NEAR verdict
	// `gpu status` reports. The card allocator applies the same rule before it picks cards. A load that pushes the host
	// into paging stalls every seat on the box, so a DECLARED load is held back while it would pass either line. That
	// bounds declarations, not what a lane then commits (gpu-lease.md, "Known limits").
	// 0 = DefaultGPUHostRAMHeadroomGiB (8).
	GPUHostRAMHeadroomGiB float64 `json:"gpu_host_ram_headroom_gib,omitempty"`
	// GPUHostRAMHoldMaxSec (F82, 2026-10-14 incident) bounds how long a `gpu reserve --unload-seat` lease may hold its
	// cards while it waits for the host to have the room for its declared RAM AFTER the unload: past it the lease is
	// released (the seat warmed back as for any release), the command never runs and the reserve exits non-zero. Seconds;
	// a pointer because unset (600, a chosen figure) and 0 (no bound: the wait runs the whole --wait, as before the bound)
	// must differ. `gpu reserve --ram-hold-max` overrides it for one reserve.
	GPUHostRAMHoldMaxSec *int `json:"gpu_hostram_hold_max_sec,omitempty"`
	// GPUHostRAMWSLCacheDrop (Windows hosts with WSL 2; off by default) lets a GPU lease that is WAITING for host RAM ask the
	// WSL VM to drop its page cache: through a distro that is already running, only when the cache a drop can free (Cached less
	// Shmem) covers the lease's shortfall, at most once a minute for the whole box, one stderr line per drop
	// (internal/wslcache, internal/gpulease/relief.go). The VM's page cache is committed memory to the host, and WSL's own
	// reclaim once left 25 GiB of it in place for 40 minutes while a render waited (gpu-lease.md, "The WSL VM's page cache").
	GPUHostRAMWSLCacheDrop bool `json:"gpu_hostram_wsl_cache_drop,omitempty"`
	// GPUDisplayCapPct (A-RAM-15, default 60) is how much of the display card's total VRAM jobs may use, the
	// desktop's own memory included: the card allocator (`gpu reserve --cards`, the media admission path) takes the
	// screen's card only while the VRAM in use now plus the job's declared footprint stays at or under this share of
	// the card. The share is the operator's rule of 2026-10-11; since 2026-11-07 it applies only WHILE THE CARD IS IDLE
	// ("only up to 60% of the 5070ti card WHEN IDLE so i can always keep it interactive"): the allocator's idle gate
	// (gpualloc.DisplayBusy: the operator away by the presence probe, and the card under 15 % busy) closes the card
	// otherwise, which supersedes the 10-11 "at all times, no presence reading" wording. 0 is the "I need it" switch
	// and keeps the card closed to the allocator whatever the gate reads. A pointer because unset (60) and 0 (closed) must differ; 1..100 are shares, and
	// a value outside 0..100 refuses the load by name (and reads as closed where a caller goes on with it anyway). The
	// switch is read from this file as it is when the allocator builds its input or a status surface prints the card
	// table (LiveGPUDisplayCap), not as it was at start, so a 0 written while a request is in line or a server is running takes effect. It bounds ADMISSION only: nothing limits a job after it is placed, and a job that declares no footprint (`--vram`)
	// is not given the card, except at 100 with no display_floor_gib declared: that is the whole card, nothing is held
	// back to hold a footprint to, and a job that declares none (every media call) is given it with no VRAM check on
	// that card, as on any other. The llama-swap twin guards
	// (display_floor, presence on the display layer) are separate and unchanged. The display card's row of the card table
	// (`gpu status`, `gpu cards`, the offload_status brief) reports the VRAM in use against this share live, whoever's memory it is, and
	// audit-yaml's display-cap-unseen note names the llama-swap entries it cannot judge against it.
	GPUDisplayCapPct *int `json:"gpu_display_cap_pct,omitempty"`
	// sourcePath is the file this Config was read from ("" = none: the defaults, or a Config built by hand). It is
	// not a setting. A running process never reloads its config, so the one key the operator's "I need the card"
	// switch lives in (gpu_display_cap_pct) is re-read from this file when the allocator or a status surface asks (LiveGPUDisplayCap).
	sourcePath string
	// AgentSeatHostRAMGiB is the SEED for the host RAM the agent seat holds once it is loaded (resident set plus any staged
	// KV cache, GiB): what the warm-back of a seat a lease unloaded, and a contract's cold load of the seat, must find room
	// for before the seat loads (gpu_drain.go; internal/hostneed.SeatNeed). The harness measures every cold load of the seat
	// it starts and, from three loads, uses the measured figures instead (hostneed.SeatNeedMeasured); this key is what a seat
	// that has not been measured is held to, and the floor under one or two measurements. It is a figure to MEASURE on the node that runs the seat
	// and to record beside the value as `measured <date> <node>`; 0 = unset, and an unset seat is not assumed to
	// be small: hostneed.DefaultSeatHostGiB stands in, a chosen fail-closed figure and never 0. The vLLM seat launcher
	// (setup/templates/vllm-seat/seat_fg.sh) logs `host rss N GiB (L1 N GiB)` for its LMCache MP server at every start,
	// and `doctor` warns while this key is unset on a box that runs a vLLM seat (register B-56 / H-08).
	AgentSeatHostRAMGiB float64 `json:"agent_seat_host_ram_gib,omitempty"`
	// AgentSeatHostCommitGiB is the SEED for the commit charge a cold load of the agent seat adds to the host at its peak
	// (GiB), used until the harness has measured three cold loads of the seat (hostneed.SeatNeedMeasured), a figure
	// to MEASURE on the node that runs the seat and to record beside the value as `measured <date> <node>`. Stated, the
	// seat's commit is judged against the OS commit limit less the headroom, as a stated `--ram-commit` is, and
	// agent_seat_host_ram_gib is then the touched set alone. 0 = unset: the one figure (agent_seat_host_ram_gib) stands in
	// for both and the commit is held to physical RAM less the headroom, as before. It is read only together with
	// agent_seat_host_ram_gib: a commit with no ram figure is ignored, and `doctor` says so. As with `--ram-commit`, a stated
	// commit is judged only where the OS enforces a commit limit (always on Windows; on Linux with vm.overcommit_memory=2):
	// on a Linux node in mode 0 or 1, stating it leaves the touched set as the only line, so leave it unset there unless
	// that is what the node wants.
	AgentSeatHostCommitGiB float64 `json:"agent_seat_host_commit_gib,omitempty"`
	// GPUOrphanGraceMin (plan P8, default 15) is how many minutes an attended lease's
	// owner may be gone before `gpu status`, offload_status and the fleet health read the
	// lease as orphaned. It only changes what is REPORTED: nothing reclaims, releases or
	// kills a lease on it. 0 or negative = 15. Load installs it where every reader sees it.
	GPUOrphanGraceMin int `json:"gpu_orphan_grace_min,omitempty"`
	// GPUMaxTermMin (plan P9, default 360) is the cap on a lease's renewal term, in minutes:
	// a renewal POINT, never a release point. A request above it is recorded, warned about
	// and accepted whole; it renews in terms of this length. 0 or negative = 360.
	GPUMaxTermMin int `json:"gpu_max_term_min,omitempty"`
	// GPUMaxTotalMin (plan P9, default 2880) is how long after acquisition a lease is
	// renewed at all, in minutes. Past it a lease that is still held reads overdue however
	// healthy its owner looks; it is still never freed by that. 0 or negative = 2880.
	GPUMaxTotalMin int `json:"gpu_max_total_min,omitempty"`
	// GPUOnOverdue (plan P11, ADR 0086) is what the harness does about a lease that outlived its
	// declared window while someone waits for its cards: "" (unset) behaves as before the key existed
	// and asks nobody; "request" asks the lease's HOLDER to yield, which runs the job's own recorded
	// --on-yield, and nothing is ever killed, released or taken; "hold" says in words that nobody is
	// asked. Matching trims and lower-cases. Anything else (yield, kill, takeover, a typo) is refused by
	// name at load, and a one-shot verb that proceeds anyway is held, never asking. Load installs it.
	GPUOnOverdue string `json:"gpu_on_overdue,omitempty"`
	// ForeignGPUMinMiB overrides the per-process VRAM floor `gpu status`/`gpu
	// reserve`'s foreign-GPU-memory warning (gpu_foreign.go) uses to decide a
	// resident desktop process is worth a line — see foreignDefaultMinMiB for
	// the built-in default and the incident (D-1xx-4 follow-up, 2026-09-24)
	// that set it. 0/negative = the built-in default.
	ForeignGPUMinMiB int `json:"foreign_gpu_min_mib,omitempty"`
	// Home is the install root every DERIVED path hangs off: the cache, ledger,
	// media/svg output, exemplars, thresholds and the router/confhead stores. Empty =
	// $LOCAL_OFFLOAD_HOME, else ~/.local-offload.
	//
	// It exists so an install can live on the volume that has room WITHOUT hand-writing
	// a dozen absolute paths into this file — the hand-patching that put a model tree on
	// an OS drive and then drifted. Precedence per path: an explicit value in this file
	// always wins; anything still at its built-in default follows Home. The MACHINE-WIDE
	// state root (state_dir / gpu_lock_path) is deliberately NOT rebased: it must stay
	// machine-wide or the GPU lease silently becomes per-user again.
	Home string `json:"home,omitempty"`
	// StateDir overrides the MACHINE-WIDE state root that holds the GPU lease
	// (<state_dir>/gpu/lease), the media ticket queue (<state_dir>/media-queue) and
	// future durable harness state. Empty = LOCAL_OFFLOAD_STATE_DIR, else the platform
	// default: %ProgramData%\local-offload on Windows, /var/lib/local-offload elsewhere.
	// Nothing needs it set: every consumer resolves the root through
	// gpulease.ResolveStateRoot.
	//
	// It is machine-wide ON PURPOSE. The previous GPU lock defaulted under the OS temp
	// dir, which is PER-USER on Windows, so a process in another security context took a
	// DIFFERENT lock and mutual exclusion silently evaporated. An unwritable or
	// cloud-synced root is REFUSED at startup rather than silently falling back — a
	// sync client replicating a lock file between machines would hand one GPU to two
	// hosts. See internal/gpulease.
	StateDir string `json:"state_dir,omitempty"`
	// VisionGPUWaitSec is how long a vision call (vqa/ocr/assess_image/video_describe)
	// waits for the GPU lock held by a generation job before deferring (polled every 2s).
	// While a gen job owns the GPU, llama-swap cannot (re)load the VLM — calling anyway
	// just burns a doomed HTTP call and returns an http_5xx defer (LO-1: 295 of the 337
	// all-time defers landed in ONE such hour). A defer is not a cloud API call: the
	// harness never calls a cloud model, it hands the work back to the calling session,
	// which is the expensive path this wait exists to avoid. Default 90.
	VisionGPUWaitSec int `json:"vision_gpu_wait_sec,omitempty"`
	// VisionColdLoadWaitSec is how long a vision call (vqa/ocr/assess_image/video_describe/
	// video_watch) waits for its seat to LOAD before the request is sent, when llama-swap does
	// not list the seat as ready (the seat unloads after its idle ttl, so the first call after
	// an idle gap meets a cold seat). llama-swap holds a request open for the whole load, and
	// the request's own timeout (request_timeout_sec, 120 s) then has to cover the load AND the
	// inference: a 32B vision seat's cold load plus a many-frame video prefill outlasted it, and
	// the call failed with "Client.Timeout exceeded while awaiting headers" while the load was
	// still running. The wait is a separate passthrough request that triggers the load and holds
	// for it (the warm-up the agent door already runs), so the vision request that follows rides
	// its full request_timeout_sec for inference alone. A seat already listed ready costs one
	// /running read; a seat the call is routed away from this box (seat_endpoints) is not warmed
	// here. It is a BOUND, not a promise: when the load outlasts it the call proceeds anyway and
	// the load carries on behind the request. 0 or negative turns the wait off (the request
	// then carries the load, as before). Default 180: CHOSEN, not measured as a single figure.
	// Observed on the reference box: the first chat completion logged after each of the last 25
	// cold starts (load plus its own inference) took 14-84 s in the 21 that completed, and one
	// load outlasted a 120 s client timeout; 180 s is about twice the slowest completed one and
	// sits far inside llama-swap's own 600 s health-check ceiling. Worst case a cold call now
	// costs this wait plus request_timeout_sec (and vision_gpu_wait_sec before both, when a
	// render holds the card first).
	VisionColdLoadWaitSec int `json:"vision_coldload_wait_sec,omitempty"`
	// MemoryStack lists the llama-swap models of the load-bearing mem0 stack, which
	// nothing that clears cards for a GPU job may unload: not the render runner's
	// helper and not `gpu reserve --unload-seat` (register C-87). They are small and,
	// on the reference box, pinned to the utility card, not the render card (they ran
	// on the CPU only from 2026-09-07 to 09-10). Sourced here (not a buried const) so a
	// renamed/added 3rd member is honored. Threaded to the runner via the
	// MEMORY_STACK env. Default {embeddinggemma, bge-reranker-v2-m3, embeddinggemma-ams,
	// embeddinggemma2}: the third is the id the memory authority node serves its embedder
	// under (register A-122b, 2026-10-01), which the first two did not cover, so a lease's
	// --unload-seat and the render runner's helper would have unloaded it; the fourth is the
	// EmbeddingGemma-2 entry (with its multimodal projector on the authority, text-only on the
	// replicas) the memory stack is moving to
	// (2026-10-09, serving templates' embeddinggemma2, tier flag include_embeddinggemma2),
	// appended for the same reason. A name a box does not serve is inert: the set only
	// filters what llama-swap reports. A config that NAMES a memory_stack replaces this
	// default, so a node that carries its own list must add embeddinggemma2 itself (the tiers that
	// render the entry, ampere-6, ampere-8 and blackwell-3x16, seed a list that names it, projector
	// or not). Keep embeddinggemma FIRST:
	// EmbedModel() falls back to MemoryStack[0]. render/gpu-lock.mjs's DEFAULT_MEMORY_STACK
	// is the same list, and a test keeps the two in step. This is an
	// UNORDERED keep-alive set — do NOT infer roles from position (use EmbedModel).
	MemoryStack []string `json:"memory_stack,omitempty"`
	// EmbedModelName is the embedding model the judge/kNN embedder requests. Kept
	// separate from MemoryStack (an unordered keep-alive set) so it is unambiguous and
	// reorder-proof. Empty falls back to MemoryStack[0] then "embeddinggemma".
	// Read via the EmbedModel() accessor.
	EmbedModelName string `json:"embed_model,omitempty"`
	// Temperature for deterministic structured output (default 0).
	Temperature float64 `json:"temperature"`
	// MaxRetries is how many correction re-prompts before deferring.
	MaxRetries int `json:"max_retries"`
	// ClassifyMinConfidence: classify results below this (self-reported) defer.
	// Default 0.88, calibrated 2026-08-14 from the confcal probe (120 items,
	// difficulty-graded): the lowest self-report observed ANYWHERE was 0.85 —
	// carried by two accepted-WRONG escalated rows — while every non-escalated
	// emission sat at ≥0.90. The prior 0.45 sat below the entire observed
	// distribution and never fired once (probe + 1487 production rows).
	ClassifyMinConfidence float64 `json:"classify_min_confidence"`
	// ConfidenceMarginThreshold: for triage/classify, if the logprob-derived
	// top-2 legal-class margin at the decision token is below this, escalate to a
	// larger tier (catches genuinely torn calls, e.g. eager-YES). 0 disables the
	// logprob gate. Per-task conformal thresholds (thresholds.json, `calibrate`)
	// override this constant. Default 0.65, calibrated 2026-08-14: the margin is
	// the stronger signal (AUC 0.930 vs the self-report's 0.874 on the same 120
	// decisions) and 0.65 sits above all three observed wrong-row margins
	// (max 0.618) while firing on 0/43 easy production classify rows (min margin
	// 0.985 there). The prior 0.35 sat below the entire observed support
	// (min 0.372) and never fired.
	ConfidenceMarginThreshold float64 `json:"confidence_margin_threshold"`
	// ConfidenceMarginFullDenominator switches the decision margin to the FULL
	// denominator (register D-130). Default false = today's MATCHED denominator,
	// which normalises over matched class tokens only and so excludes mass on
	// unmatched tokens and on legal labels outside the top_logprobs window.
	// Research measured the declared (matched) mass at ~0.097 on llama.cpp, so
	// the matched margin runs about an order of magnitude high and the gate
	// under-escalates exactly on hard, many-label contracts.
	//
	// It ships behind a flag because THREE consumers (health baselines, the
	// exemplar harvest gate, conformal calibration) compare a margin against
	// stored history, and the two scales are not comparable. Every ledger row
	// carries margin_scale so the re-derivation data accumulates before a flip.
	ConfidenceMarginFullDenominator bool `json:"confidence_margin_full_denominator,omitempty"`
	// ConfidenceMarginThresholdFull is the escalation threshold ON THE FULL
	// SCALE. It has NO calibrated default: 0 (the default) means the margin gate
	// never fires while the full denominator is on. The matched-scale 0.65 must
	// never be reused here - on a ~0.097-mass scale it turns never-fires into
	// fires-on-everything. Derive it from rows carrying margin_scale: full.
	ConfidenceMarginThresholdFull float64 `json:"confidence_margin_threshold_full,omitempty"`
	// MaxInputChars caps input length before context-budget trimming.
	MaxInputChars int `json:"max_input_chars"`

	// GCFCompact enables LOSSLESS columnar re-encoding (internal/gcf) of
	// eligible JSON arrays inside over-budget inputs BEFORE the lossy
	// context-budget head/tail trim — content that would have been cut can
	// then fit the local window instead (a defer/truncation converted into a
	// full-fidelity completion). Default ON (flip decision 2026-07-24:
	// lossless + fail-closed by construction, measured live defer→completion
	// win); an explicit false in the config file still disables it. No
	// omitempty: with a TRUE default, omitting a false value on any future
	// re-marshal would silently flip an operator's explicit choice.
	GCFCompact bool `json:"gcf_compact"`
	// CachePath / LedgerPath are bbolt files.
	CachePath  string `json:"cache_path"`
	LedgerPath string `json:"ledger_path"`
	// --- self-learning artifacts (written by the offline `calibrate`/`health`/
	// `train-router`/`optimize` jobs; read at pipeline startup). Empty = feature off. ---
	ThresholdsPath         string             `json:"thresholds_path,omitempty"`          // Phase 2: per-task conformal margin thresholds
	TierOverridesPath      string             `json:"tier_overrides_path,omitempty"`      // Phase 4: health-driven entry-tier bumps + P95 timeouts
	RouterWeightsPath      string             `json:"router_weights_path,omitempty"`      // Phase 5: logistic entry-tier router
	ConfHeadPath           string             `json:"confhead_path,omitempty"`            // Phase 2: logistic correctness head
	RouterLabelsPath       string             `json:"router_labels_path,omitempty"`       // Phase B: synthesized E2B-counterfactual router label sidecar
	ConfHeadLabelsPath     string             `json:"confhead_labels_path,omitempty"`     // Phase 2: cascade-agreement correctness-label sidecar (classify/triage)
	ConfHeadThresholdsPath string             `json:"confhead_thresholds_path,omitempty"` // Phase 2: per-task conformal p(correct) escalation thresholds (Task 3)
	ConfHeadEnabled        bool               `json:"confhead_enabled,omitempty"`         // Phase 2 Task 4: opt-in — gate ADOPT tasks on the head's p(correct). Default false.
	ExemplarsDir           string             `json:"exemplars_dir,omitempty"`            // Phase 6: few-shot exemplar sidecar + selected pool
	ExemplarShots          int                `json:"exemplar_shots,omitempty"`           // Phase 6: 0 = disabled
	AutoHeal               bool               `json:"auto_heal,omitempty"`                // Phase 7: opt-in autonomous tier reload
	TargetErrorRate        map[string]float64 `json:"target_error_rate,omitempty"`        // Phase 2: per-task α for calibration
	// OpusInputPricePerMTok estimates dollar savings ($ per 1M input tokens).
	OpusInputPricePerMTok float64 `json:"opus_input_price_per_mtok"`
	// OpusOutputPricePerMTok prices the OTHER half of what a local seat produced
	// ($ per 1M output tokens). Output bills at 5x input on Opus, and the savings
	// ledger multiplied it by zero until 0.117.7 - so the harness under-reported
	// itself by exactly the expensive half. An absent or non-positive value falls
	// back to ledger.DefaultPrices.OutputPerMTok rather than re-creating the zero.
	OpusOutputPricePerMTok float64 `json:"opus_output_price_per_mtok"`
	// RequestTimeoutSec for a single model call.
	RequestTimeoutSec int `json:"request_timeout_sec"`
	// --- shadow-labeling flywheel (Phase A.3) ---
	// ShadowEnabled gates sampled capture of non-escalated classify/triage/extract
	// entry-tier rows to the shadow queue for nightly counterfactual labeling.
	// Default false (off by default; never affects request latency or behavior).
	ShadowEnabled bool `json:"shadow_enabled,omitempty"`
	// ShadowRate is the fraction of eligible rows to capture (0.0–1.0).
	// Default 0.10 (10 %). A value of 0 disables capture even when ShadowEnabled.
	ShadowRate float64 `json:"shadow_rate,omitempty"`
	// ShadowQueuePath is the append-only JSONL file for captured shadow items.
	// Default <DataDir>/shadow-queue.jsonl.
	ShadowQueuePath string `json:"shadow_queue_path,omitempty"`
	// SummarizeSimThreshold is the minimum cosine similarity (0..1) between the
	// entry-tier and escalation-tier summary embeddings to count as "agreed".
	// Used by the B2 summarize judge in shadow-label. Default 0.80.
	SummarizeSimThreshold float64 `json:"summarize_sim_threshold,omitempty"`
	// --- P6: agentic-trajectory flywheel (off by default; mirrors ShadowEnabled) ---
	// AgentTrajectoryCaptureEnabled gates sampled capture of standalone agent
	// trajectories to the trajectory queue for offline counterfactual labeling.
	// Default false (off; never affects request latency or agent behavior).
	AgentTrajectoryCaptureEnabled bool `json:"agent_trajectory_capture_enabled,omitempty"`
	// AgentTrajectoryRate is the fraction of completed goals to capture (0.0–1.0).
	// Default 0.10. A value of 0 disables capture even when enabled.
	AgentTrajectoryRate float64 `json:"agent_trajectory_rate,omitempty"`
	// AgentTrajectoryQueuePath is the append-only JSONL capture queue.
	// Default <DataDir>/agent-trajectory-queue.jsonl.
	AgentTrajectoryQueuePath string `json:"agent_trajectory_queue_path,omitempty"`
	// AgentTrajectoryLabelsPath is the correctness-label SIDECAR the P6 flywheel
	// writes (via ledger.AppendLabel — NEVER the savings ledger).
	// Default <DataDir>/agent-trajectory-labels.jsonl.
	AgentTrajectoryLabelsPath string `json:"agent_trajectory_labels_path,omitempty"`
	// --- zero-training kNN entry-tier pre-filter (meta-router v2) ---
	// KNNPreFilterEnabled gates the kNN pre-filter — a bridge before the LR
	// router (router_weights) is trained. When on, classify/triage inputs are
	// embedded and matched against KNNIndexPath to decide whether to skip the
	// E2B tier; it yields to the LR router once that task is trained. Default
	// false; with it off the request path is byte-identical to the prior build.
	KNNPreFilterEnabled bool `json:"knn_prefilter_enabled,omitempty"`
	// KNNIndexPath is the JSONL substrate (task, vec, accept) appended by the
	// nightly shadow-label drain. Default <base>/knn-index.jsonl.
	KNNIndexPath string `json:"knn_index_path,omitempty"`
	// KNNPreFilterK is how many nearest neighbors to poll. Default 7.
	KNNPreFilterK int `json:"knn_prefilter_k,omitempty"`
	// KNNMinNeighbors is the minimum usable rows-per-task before the kNN acts
	// (guards against a too-thin substrate). Default 20.
	KNNMinNeighbors int `json:"knn_min_neighbors,omitempty"`
	// KNNPreFilterThreshold: skip E2B when the fraction of the k nearest
	// neighbors that accepted at E2B is below this. Default 0.5.
	KNNPreFilterThreshold float64 `json:"knn_prefilter_threshold,omitempty"`
	// KNNEmbedTimeoutMs bounds the request-path embedding call (fail-open on
	// timeout). Default 2000.
	KNNEmbedTimeoutMs int `json:"knn_embed_timeout_ms,omitempty"`
	// --- media artifact addressing (T2-A2) ---
	// MediaHashMaxFullBytes selects how audio/video cache keys identify a file.
	//
	// 0 (the default) = always hash the WHOLE file. That is the only mode with an
	// exact identity guarantee, and it is cheap RELATIVE TO WHAT IT GUARDS: both
	// call sites already read the same file through ffmpeg (whisper conversion,
	// frame sampling) before hashing it, and the model pass that follows takes
	// seconds to minutes. Note the cost is a cold file read — I/O-bound, not
	// SHA-bound — so on V: or a Drive-backed mount it tracks that device, not
	// memory bandwidth.
	//
	// A positive value switches files LARGER than it to a sampled digest (size +
	// three 8 MiB windows). That is opt-in on purpose: its failure mode is a
	// FALSE HIT between two same-size files that agree on the sampled windows —
	// i.e. serving one file's transcript for another, the exact defect
	// content-addressing was introduced to remove. The mode is encoded in the
	// digest, so sampled and full digests can never be confused.
	MediaHashMaxFullBytes int64 `json:"media_hash_max_full_bytes,omitempty"`
	// --- embed memo (T2-C): memoize embedding vectors by exact input bytes ---
	// Embedding is a pure function of (model, text) and the harness re-embeds the
	// same strings by construction (kNN pre-filter inputs, the shadow drain
	// re-reading stored inputs, a fixed exemplar pool). The larger payoff is not
	// the saved compute but the saved SWAP: the embedder carries ttl=300 like
	// every other seat, so the first embed after an idle gap pays a ~1-2 s cold
	// load — a memo hit skips the HTTP call and therefore skips the load.
	//
	// EmbedMemoEnabled gates it. On by default: a hit returns the identical
	// vector the embedder would have returned (see internal/embedmemo for why the
	// key is exact bytes and never normalized), and every failure path degrades
	// to a plain live call.
	EmbedMemoEnabled *bool `json:"embed_memo_enabled,omitempty"`
	// EmbedMemoPath is the bbolt store. Default <base>/embed-memo.db. Empty
	// disables the memo as surely as the flag does.
	EmbedMemoPath string `json:"embed_memo_path,omitempty"`
	// EmbedMemoMaxEntries bounds the store; the oldest entries by insertion order
	// are pruned back to 90% of the cap when it is exceeded.
	//
	// SIZING, measured rather than derived: a 768-dim float64 vector is ~6 KB of
	// payload, but bbolt costs ~12.8 KB per entry once fill factor and overflow
	// pages are counted — so the 50000 default is roughly **640 MB**, not the
	// ~300 MB the payload arithmetic suggests. bbolt also never shrinks the file
	// after a prune, so that is a high-water mark. 0 = unbounded.
	EmbedMemoMaxEntries int `json:"embed_memo_max_entries,omitempty"`
	// EmbedMemoEpoch is the manual invalidation lever. The memo key already binds
	// the embedder ID, so switching embedders can never serve stale vectors — but
	// a re-quantized or re-trained model republished under the SAME id is
	// invisible at this layer. Bump this string in that case and every prior
	// entry becomes unreachable. Normally "".
	EmbedMemoEpoch string `json:"embed_memo_epoch,omitempty"`
	// --- explicit remote NIM tool (`nim` subcommand / offload_nim) ---
	// An opt-in path to an OpenAI-compatible NVIDIA NIM endpoint, separate from the
	// local cascade: the GBNF grammar path and the savings ledger are untouched.
	// NIMEndpoint is the base (with the /v1 segment): NVIDIA's hosted API by
	// default, or a self-hosted NIM container (e.g. http://127.0.0.1:8000/v1).
	NIMEndpoint string `json:"nim_endpoint,omitempty"`
	// NIMModel is the default model id (override per call with --model). The hosted
	// catalog has dozens of free endpoints — browse with `nim --list-models`.
	NIMModel string `json:"nim_model,omitempty"`
	// NIMMaxTokens caps a nim completion when the caller sets none. Reasoning models
	// need headroom (they spend tokens thinking before answering). Default 1024.
	NIMMaxTokens int `json:"nim_max_tokens,omitempty"`
	// NIMTimeoutSec bounds one nim call (large hosted models can be slow). Default 120.
	NIMTimeoutSec int `json:"nim_timeout_sec,omitempty"`
	// NIMBases lists the extra bases an offload_nim call may name besides NVIDIA's
	// hosted hosts and nim_endpoint: self-hosted NIMs on loopback, the LAN or the
	// tailnet (security standard L5, ADR 0067). Compared by scheme, host and port,
	// with each entry's path as a prefix.
	NIMBases []string `json:"nim_bases,omitempty"`
	// NIMBasePolicy is what happens when offload_nim is called with a base outside
	// that allowlist: "audit" (the default — the call runs, the result says it
	// would be refused, and a would-refuse row is appended to
	// <state_dir>/nim-base-audit.jsonl) or "enforce" (the call is deferred before
	// any request leaves). Promotion from audit to enforce follows ADR 0067:
	// counted would-refuses first.
	NIMBasePolicy string `json:"nim_base_policy,omitempty"`
	// NOTE: the NIM API key is deliberately NOT a config field — it is read from the
	// NVIDIA_API_KEY (or NGC_API_KEY) env var so a secret never lands in a tracked
	// config file or the public repo. A self-hosted NIM needs no key.
	// --- accelerators (ADR 0024): devices that ride BESIDE the GPU tier ---
	// Accelerators lists the additive accelerator ids present on this box
	// ("hailo-8l", "coral-edgetpu", "rknpu", "axera-ax650"). `profile` stays the one GPU tier; an empty list is
	// byte-identical to a box with no accelerator — tools/list does not change.
	Accelerators []string `json:"accelerators,omitempty"`
	// FleetAccelerators lists accelerator ids this box does NOT carry but may
	// reach over the fleet (Coral design Phase B, 0.115.0): each id's tools
	// register locally and forward to the first delegate_remotes node whose
	// /fleet/health lists the id, the image travelling inside the job (cap
	// 8 MiB). Explicit opt-in keeps tools/list byte-identical for a box that
	// declares nothing; a local device wins over a remote one for the same
	// capability name unless AcceleratorToolOwners names the remote one. A local-only
	// device (hailo-8l, register E-08) is never served over the fleet: listing it here
	// is a doctor finding and a startup warning, and its forwarded calls could only defer.
	FleetAccelerators []string `json:"fleet_accelerators,omitempty"`
	// AcceleratorToolOwners names the device that serves a shared accelerator
	// tool, by tool name: {"offload_object_detect": "rknpu"} (ADR 0068). It
	// overrides the first-listed rule (ADR 0037) for that name only; every
	// other name still goes to the first listed owner. An entry applies only
	// when the device is listed in accelerators or fleet_accelerators and its
	// table has that tool — otherwise it is ignored (the MCP server logs it at
	// startup) and the first-listed rule decides, so a typo never removes a
	// tool. Keys and values are compared with spaces trimmed.
	AcceleratorToolOwners map[string]string `json:"accelerator_tool_owners,omitempty"`
	// HailoEndpoint is the loopback HTTP sidecar base (server/http_server.py in
	// the Hailo repo). Loopback only — the sidecar is not an authenticated service.
	HailoEndpoint string `json:"hailo_endpoint,omitempty"`
	// HailoSidecarCmd launches the sidecar on demand (hailo-http.cmd). Empty =
	// never spawn: the harness expects something else to have started it and
	// defers when /health is unreachable.
	HailoSidecarCmd string `json:"hailo_sidecar_cmd,omitempty"`
	// HailoTimeoutSec bounds one NPU call (cold HEF load is ~1-8 s). Default 60.
	HailoTimeoutSec int `json:"hailo_timeout_sec,omitempty"`
	// HailoIdleSec is passed to the sidecar as its self-exit idle window. Default 300.
	HailoIdleSec int `json:"hailo_idle_sec,omitempty"`
	// CoralEndpoint is the Coral Edge TPU sidecar base (accelerators/coral/server.py),
	// loopback only, port 18814 so a box carrying both devices never collides with
	// the Hailo's 18813. Inert while Accelerators lacks "coral-edgetpu" (Coral D3).
	CoralEndpoint string `json:"coral_endpoint,omitempty"`
	// CoralSidecarCmd launches the Coral sidecar on demand (coral-http.sh). Empty =
	// never spawn; the harness defers when /health is unreachable.
	CoralSidecarCmd string `json:"coral_sidecar_cmd,omitempty"`
	// CoralTimeoutSec bounds one Edge TPU call. A cold model load on the TPU is
	// ~0.5-2 s (the 60 s Hailo figure is HEF-load driven), so 30 is ample. Default 30.
	CoralTimeoutSec int `json:"coral_timeout_sec,omitempty"`
	// CoralIdleSec is passed to the sidecar as its self-exit idle window. Default 300.
	CoralIdleSec int `json:"coral_idle_sec,omitempty"`
	// RknpuEndpoint is the Rockchip RK3588 NPU sidecar base (accelerators/rknpu/server.py),
	// loopback only, port 18815 so a box carrying several devices never collides with the
	// Hailo's 18813 or the Coral's 18814. Inert while Accelerators lacks "rknpu".
	RknpuEndpoint string `json:"rknpu_endpoint,omitempty"`
	// RknpuSidecarCmd launches the RKNPU sidecar on demand (rknpu-http.sh). Empty =
	// never spawn; the harness defers when /health is unreachable.
	RknpuSidecarCmd string `json:"rknpu_sidecar_cmd,omitempty"`
	// RknpuTimeoutSec bounds one RKNPU call. The NPU itself answers in milliseconds, but a
	// cold call also pays the RKNN runtime init and the model load, so 60 is ample. It must
	// stay under accelremote.Budget less the 45 s cold-spawn window: a forwarded call is
	// cut off at the Budget whatever this says. Default 60.
	RknpuTimeoutSec int `json:"rknpu_timeout_sec,omitempty"`
	// RknpuIdleSec is passed to the sidecar as its self-exit idle window, which is also how
	// long its resident models keep their RAM (the NPU shares system memory). Default 300.
	RknpuIdleSec int `json:"rknpu_idle_sec,omitempty"`
	// AxeraEndpoint is the Axera AX650-class NPU sidecar base (accelerators/axera/server.py),
	// loopback only, port 18816 so a box carrying several devices never collides with the
	// Hailo's 18813, the Coral's 18814 or the RKNPU's 18815. Inert while Accelerators lacks
	// "axera-ax650".
	AxeraEndpoint string `json:"axera_endpoint,omitempty"`
	// AxeraSidecarCmd launches the Axera sidecar on demand (axera-http.sh). Empty = never
	// spawn; the harness defers when /health is unreachable. The same launcher answers
	// `--telemetry` with one JSON document (status and /fleet/health use it while the
	// sidecar is down).
	AxeraSidecarCmd string `json:"axera_sidecar_cmd,omitempty"`
	// AxeraTimeoutSec bounds one Axera call. The NPU answers in milliseconds to seconds, but
	// a cold call also pays the AXCL runtime init and the model load into the card's own
	// memory (0.1-6.5 s per model), so 60 is ample. It must stay under accelremote.Budget
	// less the 45 s cold-spawn window. Default 60.
	AxeraTimeoutSec int `json:"axera_timeout_sec,omitempty"`
	// AxeraIdleSec is passed to the sidecar as its self-exit idle window, which is also how
	// long its models stay loaded in the card's memory (never host RAM). Default 300.
	AxeraIdleSec int `json:"axera_idle_sec,omitempty"`
	// --- fleet-node server (`fleet-serve` / `fleet-measure`; docs/FLEET-NODE.md) ---
	// FleetListen is the fleet-serve bind address. Loopback by default; the
	// production binding is the machine's TAILSCALE address behind
	// --listen-trusted-network (never 0.0.0.0). Port 18811 — the dispatcher
	// owns 18810.
	FleetListen string `json:"fleet_listen,omitempty"`
	// FleetNodeID names this node in /fleet/health. Empty = the OS hostname,
	// resolved at serve time (so a shared config never bakes one box's name).
	// fleet-serve's --node-id flag overrides it, and the id fleet-serve resolves
	// is applied to the config its pipeline reads, so the result envelope, health
	// and the queue claim carry one id.
	FleetNodeID string `json:"fleet_node_id,omitempty"`
	// FleetMaxQueueDepth caps how many jobs this node will hold in
	// accepted/running at once — i.e. it is the ceiling on health's
	// `queue_depth` field, which counts exactly those two states. A NEW
	// dispatch beyond it is refused 503. 0 = the built-in default (2x
	// FleetConcurrencyLimit — see FleetQueueLimit); negative = unlimited (the
	// pre-cap behavior).
	//
	// 0.100.0 SPLIT NOTE — this key's meaning is UNCHANGED, but what it is
	// no longer doing matters. Before 0.100.0 a job started executing the
	// instant it was accepted, so "accepted+running" and "executing right
	// now" were the same number and this one key silently did two jobs: it
	// bounded the backlog AND the concurrency. Admitted jobs now WAIT in
	// `accepted` for a bounded worker pool, so concurrency has its own key
	// (FleetMaxConcurrentJobs) and this one keeps only the meaning its name,
	// its old doc comment and the health field it caps all already stated.
	// The refusal boundary is byte-identical to 0.99.0's; actual concurrency
	// under any setting of this key is now less than or equal to what it was.
	//
	// The default is deliberately GENEROUS: normal use rarely touches it (a full
	// agent_delegate call is 8 subtasks, and since ADR 0076 a call runs as many at
	// once as its deal committed to each node, so a node is sent its whole share at
	// once), so it bites on a pile-up across concurrent delegators — the
	// measured failure mode here was unbounded queue LATENCY behind the single
	// llama-swap slot, not a crash. An over-tight cap is the worse defect: this
	// fleet's history includes written limits quietly suppressing real use.
	// Enforced at ack time before any request materialization; re-acks of jobs
	// this node already owns and result polls are never refused by it.
	FleetMaxQueueDepth int `json:"fleet_max_queue_depth,omitempty"`
	// FleetMaxConcurrentJobs caps how many ADMITTED jobs execute at the same
	// time (0.100.0). This is the limit that protects the shared llama-swap
	// endpoint and the single GPU behind it: jobs beyond it are admitted and
	// WAIT in `accepted` until a worker frees, they are never refused — that
	// is FleetMaxQueueDepth's job. 0 = the built-in default (4); negative =
	// unlimited (goroutine-per-job, the pre-0.100.0 execution behaviour).
	//
	// The default is 4 because that is what this fleet actually runs: the
	// delegator used to dispatch a fan-out four subtasks at a time, and since
	// ADR 0076 it deals a node at most the headroom this ceiling publishes, so 4
	// preserves the observed steady state while bounding the pathological one
	// the split exists to kill (a node at "depth 31" was 31 simultaneous
	// inferences against ONE llama-swap slot). A job that waits is strictly
	// better than a job that thrashes: nothing is refused that 0.99.0 admitted.
	FleetMaxConcurrentJobs int `json:"fleet_max_concurrent_jobs,omitempty"`
	// FleetBusyLeaseSec (0.113.27) is how much REMAINING time on this node's
	// GPU lease makes the node a non-target for fleet work, whatever the
	// lease's class. Before it, only a TEXT lease refused, so the harness's
	// LONGEST job class — a media render, and anything else that takes the
	// media lease, up to a multi-hour training run — left the node publishing
	// idle slots while its card was gone, and placement routed work TOWARD it
	// (2026-09-07 audit).
	//
	// It is a DURATION rule, not a class rule, because that is the real
	// distinction: a 20-second render must not refuse, a six-hour reservation
	// must. 0 or unset uses FleetBusyLeaseSecDefault (120); negative disables
	// the rule and restores the text-only behaviour.
	FleetBusyLeaseSec int `json:"fleet_busy_lease_sec,omitempty"`
	// FleetPollLeaseSec (ADR 0064) is how long a job a delegator PUSHED to this
	// node may sit `accepted` with nobody polling it before the node treats its
	// delegator as gone: the job is never started, it is reaped (terminal, with a
	// reason a late poller can read), and a run that finishes after its poller
	// left stops feeding recent_agent_wall_sec and the Retry-After built from it.
	// Only `accepted` jobs are ever reaped — a running job is never touched, so a
	// delegator's recovery pass can still collect it — and only agent jobs pushed
	// by a dispatch (a pulled queue job's result travels by ack; media and vision
	// pollers are other clients).
	//
	// 0 or unset uses FleetPollLeaseSecDefault (60); negative turns the rule off
	// (nothing is reaped or discounted: the behaviour before ADR 0064). A positive value
	// under FleetPollLeaseSecFloor is raised to it: the delegator's own gap between
	// polls (a 12 s long poll plus a few seconds of sleep) must fit inside the
	// lease, or a job that IS being polled could be reaped. See FleetPollLease.
	FleetPollLeaseSec int `json:"fleet_poll_lease_sec,omitempty"`
	// FleetStoreRoot is a persistent KV page store this node OWNS ON DISK and
	// keeps under a budget between its turns (0.113.16, store steward): the
	// LMCache fs_native pages the production seat writes over SMB into a
	// dataset here. LMCache evicts only what the running MP server wrote and
	// the seat wrapper prunes at seat start only, so under real fan-out the
	// store filled 28 → 99 GB against a 100 GB quota in 75 minutes (2026-09-06)
	// — and a ZFS dataset at its quota can refuse the deletes that would free
	// it. Empty = no steward. The node scans the root after every
	// FleetStorePruneEveryJobs completed jobs and on any health poll that finds
	// it above 95 % of its cap, and prunes oldest-first (mtime) to 85 %.
	// cap = min(FleetStoreCapGB, 0.8 × (used + free on the volume)).
	FleetStoreRoot string `json:"fleet_store_root,omitempty"`
	// FleetStoreCapGB is the operator's ceiling on the store, decimal GB;
	// 0 = the volume rule alone (80 % of used + free).
	FleetStoreCapGB float64 `json:"fleet_store_cap_gb,omitempty"`
	// FleetStorePruneEveryJobs is how many completed jobs pass between store
	// scans; 0 = 8 (one spread).
	FleetStorePruneEveryJobs int `json:"fleet_store_prune_every_jobs,omitempty"`
	// FleetStorePruneEverySec is a TIME tick beside the job tick (0.130.1, register
	// B-48/B-16): under a GPU lease no fleet job completes on this node while a
	// bench arm or the pair seat writes pages at ~1 GB/min, so the job tick never
	// fires — measured 2026-09-18: the steward ticked at 20:26 and the dataset
	// went 53 → 71 GB (its quota, ENOSPC) by 20:54 with no tick between. The scan
	// is a directory walk plus one statfs and prunes only above the high mark, so
	// a minute is cheap. 0 = 60; negative disables the time tick.
	FleetStorePruneEverySec int `json:"fleet_store_prune_every_sec,omitempty"`
	// ServingConfigPath is the rendered llama-swap config this node actually
	// serves (K-02). It is a PATH and not a derived default because no default
	// is right: every node in this fleet keeps it somewhere else (a top-level
	// llama-swap directory on one Windows box, the install-root stack directory
	// on another, a service etc/ directory on the Linux node), and a guess that
	// landed on the wrong file would publish some other config's provenance as
	// this node's.
	//
	// Set, /fleet/health publishes serving_config_spec_sha256 and
	// serving_config_state so a fleet-wide staleness check is one poll instead of
	// three ssh sessions. Empty, both fields are OMITTED -- a reader can then tell
	// "this node does not report" from "this node reports nothing wrong", which a
	// published empty string could not.
	//
	// The node only READS it. Nothing in the harness rewrites a live serving
	// config; re-rendering is `install render`, run by a human.
	//
	// It is also where a model that `layers` do not declare is placed: the env
	// CUDA_VISIBLE_DEVICES of its entry names its card, which the GPU lease's
	// unload list (register F15) and the load gate (register C-86a, ModelPins) read
	// through internal/servingcfg, so that a lease on one card leaves the seats on
	// the others alone. Unset, unreadable or not listing the model, the model is on
	// every card and a lease fences it, as it always did.
	ServingConfigPath string `json:"serving_config_path,omitempty"`
	// FleetQueueHost — Option B, ADR 0030, DARK by default: when true THIS
	// node's fleet server also hosts the consolidated pull queue (durable
	// bbolt store at <state-root>/fleet-queue.db + the /fleet/queue/* routes).
	// One node per fleet hosts; the always-on box is the intended holder.
	FleetQueueHost bool `json:"fleet_queue_host,omitempty"`
	// FleetQueueHolder is the holder's base URL (e.g. http://node-b:18793).
	// Non-empty enables queue participation: delegators may submit with
	// route:"queue", and a node that also sets FleetQueueClaim pulls eligible
	// work from it. Tailnet-vetted at load like every fleet URL; empty = the
	// whole Option B surface is inert (the shipped default).
	FleetQueueHolder string `json:"fleet_queue_holder,omitempty"`
	// FleetQueueClaim starts this node's claim loop against FleetQueueHolder.
	FleetQueueClaim bool `json:"fleet_queue_claim,omitempty"`
	// FleetAuthToken, when non-empty, bearer-gates EVERY lane of the node: a
	// dispatch of any task type (agent, vision, text, stt, the media tasks and
	// run-graph, the project, media-job and relay doors), the poll and withdraw
	// of any job, and the read of any rendered artifact require
	// `Authorization: Bearer <token>` (constant-time compared); 401 without it.
	// /fleet/health and the jobs feed answer without it, with their private
	// fields withheld. Empty (the default) = open on a LOOPBACK listener only
	// (the local trust boundary); on any other listener every request is
	// refused with 403, and fleet-serve will not start so. The SAME value goes
	// on every node and in every delegator's config: roll delegators out first
	// (they already send it whenever it is set), nodes after.
	FleetAuthToken string `json:"fleet_auth_token,omitempty"`
	// FleetComposeProjects (ADR 0071) opens this node's project-bundle door, POST
	// /fleet/compose-project: a holder of the fleet token sends a whole HyperFrames
	// project — trusted code HyperFrames' Chrome runs without a sandbox — which the
	// node extracts into a fresh directory, confines to itself and renders. Off unless
	// set, and never open on a node without fleet_auth_token or a bound compose route
	// (ComposeProjectsAdmissible).
	FleetComposeProjects bool `json:"fleet_compose_projects,omitempty"`
	// FleetComposeBundleMaxMB caps one project bundle as sent (gzip-compressed), MiB; 0 = 64.
	FleetComposeBundleMaxMB int `json:"fleet_compose_bundle_max_mb,omitempty"`
	// FleetMediaInputs (ADR 0077) opens this node's media-job door, POST /fleet/media-job: a
	// holder of the fleet token sends ONE image, video, animation, audio or ComfyUI-graph job
	// together with the input files it reads (a still, a reference image, a driver video, a voice
	// clone sample), which the node extracts into a fresh directory, sniffs by magic bytes and
	// renders from. Off unless set, and never open on a node without fleet_auth_token or a bound
	// media task (MediaInputsAdmissible).
	FleetMediaInputs bool `json:"fleet_media_inputs,omitempty"`
	// FleetMediaInputsMaxMB caps one media-job bundle as sent (gzip-compressed), MiB; 0 = 256. The node
	// holds the request body (base64, a third larger) and the decoded bundle at the same moment while it
	// admits a job, so the default is sized to keep that peak under about 0.6 GiB; the door takes one body
	// at a time (mediaJobInFlightMax), so that is the door's whole peak, and raising the cap raises it by
	// that much and a third again. Raise it for a node with the RAM and a driver video that needs it.
	FleetMediaInputsMaxMB int `json:"fleet_media_inputs_max_mb,omitempty"`
	// FleetSTTUploadMaxMB caps one audio upload to POST /fleet/stt (the stt upload door, ADR 0072),
	// MiB of decoded audio; 0 = 48. The request body is that cap in base64 (64 MiB at the default) plus
	// slack, and 48 MiB is about 4.6 h of the 32 kbps Opus an asker sends. Published in health
	// (stt_upload_max_mb) so an asker never sends a file the node would refuse.
	FleetSTTUploadMaxMB int `json:"fleet_stt_upload_max_mb,omitempty"`
	// FleetSTTTranscriptTTLMin is how long a node keeps the transcript files (.srt, .txt,
	// .segments.json) of an stt upload job under media_dir, minutes; 0 = 30, negative = keep them for
	// good. They are removed when the job record is evicted or once this old, swept at fleet-serve
	// start and on the job store's janitor tick; /fleet/media serves them only to a bearer holder
	// while they last (ADR 0072). The asker fetches the segment list within seconds of the job
	// finishing, so the default is generous.
	FleetSTTTranscriptTTLMin int `json:"fleet_stt_transcript_ttl_min,omitempty"`
	// FleetSTTMaxConcurrent caps how many fleet stt jobs run at once on this node, the legacy
	// path-taking lane and the upload door counted together; 0 = 1. Whisper is one single-slot
	// upstream: a job over the cap waits its turn in arrival order and is never refused. Inference
	// itself stays serialized by the whisper client's process-wide mutex whatever this says, so a
	// value above 1 only overlaps the jobs' ffmpeg conversions and queue time.
	FleetSTTMaxConcurrent int `json:"fleet_stt_max_concurrent,omitempty"`
	// KVSlotCapGiB bounds the node's kvslots/ directory (ADR 0056 Layer 2); 0 = 8 GiB.
	KVSlotCapGiB int `json:"kvslot_cap_gib,omitempty"`
	// AgentKVSlotRetention switches the agent loop's own use of those slot files (ADR 0100): a run restores the KV of
	// a prompt this node already paid for, saves a prompt on its second sighting, and saves around a tool call long
	// enough for the seat to unload. *bool because it defaults ON wherever the running seat supports it (a
	// --slot-save-path in its command, one slot) and an absent key must not read as an opt-out; false turns it off.
	AgentKVSlotRetention *bool `json:"agent_kvslot_retention,omitempty"`
	// FleetAgentEnabled opts this NODE into executing fleet "agent" tasks
	// (docs/specs/2026-08-16-multi-node-agent-delegation.md). Default false:
	// the agent lane runs a coding-agent loop on caller-supplied contracts, so
	// a node advertises and accepts that work only when the operator turns it
	// on — capability is derived from bindings everywhere else in the fleet,
	// but THIS one is an explicit switch because the binding (an agent seat)
	// exists on every tier while the ROLE (sub-agent worker) is a per-box
	// decision.
	FleetAgentEnabled bool `json:"fleet_agent_enabled,omitempty"`
	// AgentDelegationEnabled opts the DELEGATOR side in: it gates the
	// agent_delegate MCP tool's registration (tools/list stays byte-identical
	// when off) and the delegate CLI verb's willingness to place work.
	// Default false. Distinct from FleetAgentEnabled deliberately — a box can
	// be a worker without being a delegator and vice versa.
	AgentDelegationEnabled bool `json:"agent_delegation_enabled,omitempty"`
	// ToolsSchemaProfile picks how much of each MCP tool's prose tools/list carries: "full" (the
	// default, and what an unset key means) advertises every description and parameter description as written;
	// "compact" keeps every tool, every parameter name, type, enum and required entry (so every call that is
	// valid under "full" is valid under "compact") but cuts each description to its first sentence plus the
	// sentences a reviewed per-tool keep-list names (prohibitions, trust and privacy boundaries, cost rules, the
	// deferred-and-do-it-yourself protocol of every lane, acceptance-authoring rules; internal/mcpserver/toolsprofile_keep.go),
	// and drops examples. It exists for clients that send every tool schema up front on every call and have no deferred
	// tool search (opencode): a smaller schema is prompt tokens back on a small context window. The registered
	// schema, the handlers and the call-time validation are unchanged; only the advertised list is rewritten.
	// An unknown value fails the load; a hand-built Config with one reads as "full", never as a silent shrink.
	// The profile is read once, when the MCP server is built (the rewrite is a middleware installed at that moment), so
	// changing it takes an MCP server restart or a client reconnect, which starts a new server process.
	ToolsSchemaProfile string `json:"tools_schema_profile,omitempty"`
	// MCPExitWhenStale lets a long-lived MCP server that finds its image (or its config file) changed on disk EXIT BY ITSELF
	// when it is idle, so the client starts the installed build at its next tool call. A deploy replaces the installed binary
	// by rename and every running server keeps the image it started from; measured on one box 2.5 days after two releases, 36
	// servers ran and none ran the installed build (7 two releases old, 29 the previous one), and the notice "reconnect with
	// /mcp" reached nobody. Armed only for a client on a small allowlist whose restart of a stopped stdio server was checked
	// (internal/mcpserver/exit_when_stale.go); any other client keeps the notice alone. *bool because it defaults ON and an
	// absent key must not read as an opt-out; false switches it off. Read once, when the MCP server starts.
	MCPExitWhenStale *bool `json:"mcp_exit_when_stale,omitempty"`
	// DelegateRemotes are the fleet node base URLs (tailnet-only, e.g.
	// "http://node-b:18811") the delegator considers when a call passes no
	// remotes of its own. Durable fleet membership belongs in config, not in every
	// agent_delegate call: measured 2026-08-21, a delegator whose remotes lived
	// only in the per-call argument ran every fan-out on one box. A call's own
	// remotes argument REPLACES this list (it does not merge) so a caller can
	// still target one node deliberately.
	DelegateRemotes []string `json:"delegate_remotes,omitempty"`
	// DelegateRemoteClasses declares the DATA CLASS of a fleet node (register SF-40), keyed by the node's base URL
	// exactly as delegate_remotes lists it (compared without case or a trailing slash). A node that is not
	// listed is "private-ok": it may be placed any contract, which is how every node behaved before this key. A node
	// listed as "public" is one whose operator is not this box's operator (a node shared into the tailnet by another
	// account): it is placed public-data work only, the page digests of offload_research and the fleet-smoke probe,
	// and never a contract that carries a context document, a diff or a goal an agent_delegate caller typed, because
	// whatever a contract holds is readable by the node's admin. A private contract is ineligible for such a node on
	// every placement route (auto, spread, remote, a retry, a replacement); a contract pinned route "remote" with
	// only public nodes eligible defers, naming the rule, and the exclusion is recorded in the placement reason.
	// Values: "public" or "private-ok"; any other value, and any key that is not a delegate_remotes entry, fails the
	// load by name, because a typo here would otherwise read as "private-ok" and send private work out. Like
	// delegate_remotes it is read once per process: restart the MCP server after changing it.
	DelegateRemoteClasses map[string]string `json:"delegate_remote_classes,omitempty"`
	// DelegateRemoteScopes declares which CALLERS a machine may be given work by (2026-11-09), keyed by a node
	// base URL; the key names the MACHINE (host only, a DNS name cut to its first label), so one entry covers the
	// node's fleet port, its seat endpoints and its cascade lanes. Values: "business" and/or "personal". A machine
	// that is not listed takes every caller's work, as before the key. A listed machine takes only the listed
	// scopes and never a caller whose scope is unknown: the caller's scope is resolved once per process from
	// caller_scope_roots (internal/callscope), and the load removes every excluded machine from delegate_remotes,
	// cascade_remote_lanes, seat_endpoints and fleet_queue_holder, so no lane can reach it. A key that names no
	// node of those lists, and any scope word other than the two, fails the load by name. List a node under every
	// spelling (name and IP) the node lists use. Read once per process, like delegate_remotes.
	DelegateRemoteScopes map[string][]string `json:"delegate_remote_scopes,omitempty"`
	// CallerScopeRoots maps a caller scope ("business", "personal") to directory prefixes: a process serving a
	// Claude Code session is judged by that session's working directory, any other process by its own, and the
	// scope is the one whose root is the longest prefix. A directory under no root, or under roots of both scopes
	// at the same depth, is "unknown". A root starting "*:" matches any drive letter. LOCAL_OFFLOAD_SCOPE
	// (business|personal) overrides the judgement for a process that knows whose work it does.
	CallerScopeRoots map[string][]string `json:"caller_scope_roots,omitempty"`
	// FleetAdmitScopes is the NODE side of the same policy (fleet-serve only): when set, this node refuses a job
	// whose asker does not declare one of these scopes (the X-Offload-Scope header) with a typed 403, and
	// publishes the list in /fleet/health. Empty admits every asker, as before. It is a backstop behind the
	// delegator's own filter: a delegator that resolves no scope sends no header and is refused.
	FleetAdmitScopes []string `json:"fleet_admit_scopes,omitempty"`
	// CallerScope is the caller scope this process resolved at load, and ScopeExcluded every node base the
	// policy removed from this config's node lists (ForScope). Never serialized: they describe the process.
	CallerScope   callscope.Scope  `json:"-"`
	ScopeExcluded []ScopeExclusion `json:"-"`
	// unscoped captures the pre-filter remote lists on the first ForScope call
	// so upgrading an initial Unknown scope to a Known scope (e.g. once a late
	// Claude session file or MCP roots/list arrives) restores filtered remotes.
	unscoped *unscopedRemotes `json:"-"`
	// RetiredKeys are the retired config keys the FILE this value was loaded
	// from still carries, sorted. Never serialized: it describes the file, not
	// the settings. Load fills it from the raw bytes so `doctor` can print one
	// row per key — until now the only signal was a single stderr note at
	// startup, which nobody is reading when they run doctor to find out why a
	// media call blocked for twenty minutes (register S-42).
	RetiredKeys []string `json:"-"`
	// FleetSampler selects the per-render VRAM footprint source: "auto" (PDH
	// per-process tree on Windows, nvidia-smi global-delta elsewhere),
	// "pdh-shared" (J3: the tree summing Dedicated+Shared — REQUIRED on UMA
	// iGPUs like the amd-rdna3 tier, where allocations land in Shared and the
	// Dedicated counter reads ~0; the amd-rdna3 config_seed sets it), "pdh"
	// (force the Dedicated tree sampler), "global" (force global-delta — set this when
	// the FLEET-NODE.md Afterburner validation shows PDH disagreeing >15%).
	FleetSampler string `json:"fleet_sampler,omitempty"`
	// PrimaryGPUUUID pins /fleet/health's headline vram_total_gb/vram_free_gb to
	// ONE specific card by its stable nvidia-smi UUID, overriding the default
	// largest-total-VRAM rule (fleetnode.HeadlineDevice). Canonical guidance
	// (CMP tier notes): pin by GPU UUID, NEVER index — nvidia-smi's own
	// enumeration index, CUDA's device order (CUDA_DEVICE_ORDER=FASTEST_FIRST),
	// and raw total VRAM can all disagree about which card is "the" compute
	// card, and cards can change PCI slots across a reboot/reseat (verified
	// live on <node-b>: nvidia-smi index 0 is the RTX 5060 Ti while ComfyUI's CUDA
	// ordering binds cuda:0 to the RTX 5070 Ti at index 1; the two cards also
	// can't be told apart by total VRAM — 16311 vs 16303 MiB, a same-SKU-size
	// near-tie). The UUID is the only identifier stable across all of that.
	// Read the UUIDs straight off a running node's /fleet/health gpu_devices[]
	// to fill this in — gpu_devices[] is ALWAYS present for a nvidia-smi node
	// (single-GPU boxes included; there is no single-GPU special case, see
	// main.go's chooseSamplerKind). "" (default) = the largest-total rule,
	// unchanged. Set but not found among the parsed devices = the same
	// fallback PLUS one stderr warning (never a silent revert to guessing —
	// that would hide a typo'd UUID or an actually-removed card forever).
	// Trimmed of surrounding whitespace at Load (a copy-paste from a terminal
	// can carry a trailing newline) and matched case-insensitively
	// (fleetnode.SelectHeadlineDevice) — an operator's copy of the UUID should
	// never fail to match over incidental formatting. No FUNCTIONAL effect on
	// a single-GPU nvidia-smi node beyond confirming what's already true (its
	// one device is already the headline); no effect at all on a
	// windows-generic node, which has no gpu_devices[] to match against.
	PrimaryGPUUUID string `json:"primary_gpu_uuid,omitempty"`
	// UMAReserveGiB is the RAM a unified-memory SoC node (the rockchip-rk3588 tier)
	// holds back from inference for the box's own workload. Such a box has no VRAM —
	// its GPU and NPU allocate from the same RAM as everything else — so
	// /fleet/health advertises MemTotal minus this reserve as capacity and
	// MemAvailable minus it as free (fleetnode.MeminfoUMAProbe). The tier seeds 3,
	// for a board that also runs a home-automation stack. 0 (the default) reserves
	// nothing and advertises all of RAM. Inert on every other tier, which reads a real
	// VRAM counter. A reserve that leaves no capacity fails the probe, so fleet-serve
	// refuses to start rather than advertise a node with nothing to give; a negative
	// one is refused by name.
	UMAReserveGiB float64 `json:"uma_reserve_gib,omitempty"`
	// --- config-driven pipeline jobs (Task 4: fleet-node "pipeline job" task family) ---
	// Pipelines maps a task_type name (e.g. "scene-swap") to the externally-
	// provided CLI that serves it — see PipelineSpec. Empty/nil = this box
	// serves NO pipeline routes (opt-in per box, exactly like ImageGenScript):
	// a shared config file must never bind every node to a pipeline CLI that
	// only exists on one machine. Every entry is validated at Load() time (a
	// bad entry fails at startup, never silently at dispatch) — see
	// validatePipelines. Example entry:
	//
	//	"pipelines": {
	//	  "scene-swap": {
	//	    "script": "D:/pipelines/creative-marketing-pipelines/scripts/run-scene-swap.mjs",
	//	    "workdir": "D:/pipelines/creative-marketing-pipelines",
	//	    "timeout_sec": 2400,
	//	    "artifacts": ["final.png", "qa-report.json"],
	//	    "max_ref_mb": 24
	//	  }
	//	}
	Pipelines map[string]PipelineSpec `json:"pipelines,omitempty"`
}

// Default returns a config suitable for the verified E4B-QAT+MTP setup.
// DefaultBase is the install root used when nothing overrides it:
// $LOCAL_OFFLOAD_HOME when set, else ~/.local-offload. A relative or "~/"-prefixed
// env value is resolved against the user's home so the variable is usable from a
// shell profile without absolute-path ceremony.
func DefaultBase() string {
	home, _ := os.UserHomeDir()
	if v := strings.TrimSpace(os.Getenv("LOCAL_OFFLOAD_HOME")); v != "" {
		return ExpandTilde(v, home)
	}
	return filepath.Join(home, ".local-offload")
}

// GPUOrphanGrace is gpu_orphan_grace_min as a duration; unset or negative is the
// 15 minute default (gpulease.DefaultOrphanGrace).
func (c Config) GPUOrphanGrace() time.Duration {
	if c.GPUOrphanGraceMin <= 0 {
		return gpulease.DefaultOrphanGrace
	}
	return time.Duration(c.GPUOrphanGraceMin) * time.Minute
}

// GPUMaxTerm is gpu_max_term_min as a duration; unset or negative is the 6 hour default
// (gpulease.DefaultMaxTerm).
func (c Config) GPUMaxTerm() time.Duration {
	if c.GPUMaxTermMin <= 0 {
		return gpulease.DefaultMaxTerm
	}
	return time.Duration(c.GPUMaxTermMin) * time.Minute
}

// GPUMaxTotal is gpu_max_total_min as a duration; unset or negative is the 48 hour default
// (gpulease.DefaultMaxTotal).
func (c Config) GPUMaxTotal() time.Duration {
	if c.GPUMaxTotalMin <= 0 {
		return gpulease.DefaultMaxTotal
	}
	return time.Duration(c.GPUMaxTotalMin) * time.Minute
}

// OnOverduePolicy is gpu_on_overdue as the policy the lease holders read: unset is the behaviour
// from before the key existed (nobody is asked), "request" asks the holder to yield, "hold" says so
// in words. A value Load refused reads as hold: the permissive direction is never the fallback.
func (c Config) OnOverduePolicy() gpulease.OnOverdue {
	mode, _ := gpulease.ParseOnOverdue(c.GPUOnOverdue)
	return mode
}

// validateOnOverdue refuses a gpu_on_overdue value by name. Matching trims and lower-cases, as the
// other policy validators do, so a copy-pasted " Request " is accepted.
func validateOnOverdue(v string) error {
	_, err := gpulease.ParseOnOverdue(v)
	return err
}

// AgentPlannerModel resolves the coding agent's planner seat. Precedence:
// an explicit per-call/per-flag override > the configured AgentModel seat >
// the workhorse Model. The chain is resolved at call time, never persisted —
// an unset seat keeps following Model wherever Model goes.
func (c Config) AgentPlannerModel(explicit string) string {
	if explicit != "" {
		return explicit
	}
	if c.AgentModel != "" {
		return c.AgentModel
	}
	return c.Model
}

// AgentTaskProfile resolves the agent loop's TOOL PROFILE for a call that named
// none. Precedence mirrors AgentPlannerModel: an explicit per-call/per-flag value
// > the configured AgentProfile > "general". Resolved at call time, never
// persisted.
//
// Returning the literal "general" rather than "" keeps the caller honest: every
// front door then hands a real profile name to agent.LookupProfile, so an
// unknown configured value fails by NAME instead of silently degrading to the
// un-narrowed set that was measured to score 0% on a small seat.
func (c Config) AgentTaskProfile(explicit string) string {
	if explicit != "" {
		return explicit
	}
	// Trim the CONFIGURED value too, not just the explicit one: a hand-edited
	// `"agent_profile": "research "` would otherwise fail every lookup by name and
	// brick the agent lane on a box whose only mistake was a trailing space.
	if p := strings.TrimSpace(c.AgentProfile); p != "" {
		return p
	}
	return "general"
}

// ModelRoute is ONE config key that binds a llama-swap model, in the single
// table every surface that reports the roster reads from.
//
// It exists because two hardcoded lists of the same thing had drifted: `doctor`
// (and with it `acceptance` and `report`) checked 8 keys while the MCP server's
// `offload_status` published 10, so the ocr and embed bindings were advertised to
// an autonomous planner by one surface and unknown to the other. One table, two
// readers, no drift.
//
// The two value fields are not redundant — the surfaces ask different questions:
//
//   - Configured is what the OPERATOR wrote. Empty means the binding is unset,
//     which doctor reports as "(unset)" rather than a failure: an unset non-cascade
//     route is an honest "this task defers on this box".
//   - Effective is what will ACTUALLY run once the fallback chains are applied
//     (agent → workhorse, ocr → vision, embed → the memory stack's embedder). This
//     is what a planner needs, and what offload_status publishes.
type ModelRoute struct {
	// Key is the config-file key, and the label doctor/report/acceptance print.
	Key string
	// StatusKey is the name offload_status publishes this route under.
	StatusKey string
	// Configured is the raw configured value; "" means unset.
	Configured string
	// Effective is the value after fallbacks; what the task will actually call.
	Effective string
	// Diffed marks the routes the alias-vs-live-roster gate checks.
	//
	// ocr and embed are deliberately NOT diffed. Both are reported, neither is a
	// gate: `embed` always resolves to a non-empty default ("embeddinggemma"),
	// so gating on it would fail every correctly-configured node whose serving
	// tier declares no embedder seat, and `ocr` rides the vision seat when unset.
	// Widening the gate is a policy change, not a consolidation.
	Diffed bool
}

// ModelRoutes returns EVERY llama-swap model binding this config routes to, in
// report order. NIMModel is deliberately absent — it is a REMOTE endpoint's model
// id, never served by the local llama-swap.
func (c Config) ModelRoutes() []ModelRoute {
	ocr := c.OCRModel
	if ocr == "" {
		// ocr falls back to vision when unbound, so the roster reports what will
		// ACTUALLY run rather than an empty slot that reads as "no OCR here".
		ocr = c.VisionModel
	}
	return []ModelRoute{
		{Key: "model", StatusKey: "workhorse", Configured: c.Model, Effective: c.Model, Diffed: true},
		{Key: "agent_model", StatusKey: "agent", Configured: c.AgentModel, Effective: c.AgentPlannerModel(""), Diffed: true},
		{Key: "triage_model", StatusKey: "triage", Configured: c.TriageModel, Effective: c.TriageModel, Diffed: true},
		{Key: "escalation_model", StatusKey: "escalation", Configured: c.EscalationModel, Effective: c.EscalationModel, Diffed: true},
		{Key: "reasoning_model", StatusKey: "reasoning", Configured: c.ReasoningModel, Effective: c.ReasoningModel, Diffed: true},
		{Key: "vision_model", StatusKey: "vision", Configured: c.VisionModel, Effective: c.VisionModel, Diffed: true},
		// Diffed since 0.88.0: ocr_model is no longer only a hand-set override — the
		// `ocr` media-seat kind makes it tier-seeded, so doctor and the alias-closure
		// gate must verify a declared OCR seat is actually served, exactly like
		// vision_model/stt_model. Unset stays skipped (empty Configured).
		{Key: "ocr_model", StatusKey: "ocr", Configured: c.OCRModel, Effective: ocr, Diffed: true},
		{Key: "stt_model", StatusKey: "stt", Configured: c.STTModel, Effective: c.STTModel, Diffed: true},
		{Key: "stt_model_hq", StatusKey: "stt_hq", Configured: c.STTModelHQ, Effective: c.STTModelHQ, Diffed: true},
		{Key: "forecast_model", StatusKey: "forecast", Configured: c.ForecastModel, Effective: c.ForecastModel, Diffed: true},
		{Key: "embed_model", StatusKey: "embed", Configured: c.EmbedModelName, Effective: c.EmbedModel()},
	}
}

// HasAccelerator reports whether id is listed in Accelerators. It is THE gate
// for accelerator-backed tools and status blocks: registration, not routing
// heuristics, so tools/list stays byte-identical on a box without the device.
func (c Config) HasAccelerator(id string) bool {
	for _, a := range c.Accelerators {
		if a == id {
			return true
		}
	}
	return false
}

// ToolOwnerClaims returns the tool names accelerator_tool_owners assigns to
// device id, sorted. It says nothing about whether the claim can apply — the
// device's own tool table decides that on each surface (ADR 0068).
func (c Config) ToolOwnerClaims(id string) []string {
	var out []string
	for name, owner := range c.AcceleratorToolOwners {
		if strings.TrimSpace(owner) == id {
			out = append(out, strings.TrimSpace(name))
		}
	}
	sort.Strings(out)
	return out
}

func Default() Config {
	base := DefaultBase()
	return Config{
		Endpoint:            "http://127.0.0.1:11436",
		CompletionPath:      "/v1/chat/completions", // chat route: server applies the Gemma template; we pass a raw "grammar" field
		Model:               "offload-e4b",
		TriageModel:         "gemma4-e2b",     // fast tier for triage/classify
		EscalationModel:     "gemma4-26b-a4b", // MoE escalation tier, fully on the card (moe_26b "gpu"); a tier that cannot fit it drops it and seeds its own rungs — never --cpu-moe (RAM is overflow only).
		ReasoningModel:      "gemma4-26b-a4b", // terminal local reasoning tier (think-wrapped grammar) before defer-to-cloud. "" disables.
		VisionModel:         "",               // opt-in: set the machine's VLM alias (empty = vision defers, no phantom)
		VisionMaxImageBytes: 6000000,          // ~6MB cap per image
		OCRMaxTokens:        1024,             // default OCR output cap; raise per-machine for dense docs
		VideoFPS:            2.0,
		VideoMaxFrames:      12,
		VideoFrameWidth:     512,
		FFmpegPath:          "ffmpeg",
		// opt-in, for the same reason VisionModel is: no serving template defines a
		// whisper seat, so a default of "whisper-stt" bound EVERY node to an alias its
		// own rendered config could not serve — the node advertised `stt` to the fleet
		// (internal/fleetnode/tasks.go gates on STTModel != "") while failing its own
		// acceptance gate. A tier that serves STT now EARNS this binding by declaring
		// an stt media seat (internal/mediaseat); a node with a hand-provisioned
		// upstream sets it explicitly.
		STTModel:                    "",
		STTModelHQ:                  "", // opt-in: an accuracy STT tier alias (empty = hq falls back to STTModel)
		STTLanguage:                 "", // auto-detect unless overridden per call
		STTVAD:                      true,
		STTMaxInlineSegments:        120,
		STTUnloadAfter:              true,
		STTRequestTimeoutSec:        1800,
		ForecastRequestTimeoutSec:   300,
		MediaDir:                    filepath.Join(base, "media"),
		SVGDir:                      filepath.Join(base, "svg"),
		ImageGenScript:              "",
		NodePath:                    "node",
		ComfyDir:                    DefaultComfyDir(),
		ImageGenTimeoutSec:          720,
		ImageGenRefinerModel:        "", // opt-in prompt refiner: empty = OFF (render path byte-identical)
		ImageGenRefinerTimeoutSec:   30,
		InpaintScript:               "", // inpaint route: per-machine SDXL-class binding; empty = defer
		InpaintCkpt:                 "",
		InpaintTimeoutSec:           900,
		GenEditScript:               "", // generative-edit route: per-machine unet binding; empty = defer
		GenEditUnet:                 "",
		GenEditPreset:               "lightning8", // matched steps+cfg+LoRA; ~4x faster than full at close quality
		GenEditTimeoutSec:           1800,
		UpscaleScript:               "render/comfy-upscale.mjs",
		UpscaleModel:                "", // per-machine ESRGAN filename; falls back to videogen_upscale_model; both empty = defer
		UpscaleTimeoutSec:           600,
		UpscaleSdcppScript:          "render/sdcpp-upscale.mjs",
		InpaintSdcppScript:          "render/sdcpp-inpaint.mjs",
		VideoGenScript:              "render/comfy-video.mjs",
		VideoGenSdcppScript:         "render/sdcpp-video.mjs",
		AnimateGenSdcppScript:       "render/sdcpp-animate.mjs",
		AudiocppScript:              "render/audiocpp-generate.mjs",
		RunGraphScript:              "render/comfy-run-graph.mjs",
		VoiceGenScript:              "render/tts.mjs",
		SdcppScript:                 "render/sdcpp-generate.mjs",
		VoiceGenRef:                 "", // generalist default ref clip: per-machine, never shipped
		VoiceGenFTModel:             "", // fine-tuned voice: all empty => voice=finetuned defers
		VoiceGenFTBaseDir:           "",
		VoiceGenFTRef:               "",
		VoiceGenFTLang:              "",
		VoiceGenFTTemperature:       0, // 0 = worker default; tuned recipe lives per-machine
		VoiceGenFTCFGWeight:         0,
		VoiceGenFTExaggeration:      0,
		VoiceGenFTRepetitionPenalty: 0,
		MusicGenScript:              "render/comfy-music.mjs", // B3 ACE-Step music worker; "" => music defers
		VideoGenTimeoutSec:          1500,
		VideoGenWanVirtualVramGB:    7, // render/wf-wan22-i2v.mjs's own default; per-card, measured per node
		VideoGenWanDecode:           "tiled",
		AnimateGenScript:            "render/comfy-animate.mjs",
		AnimateGenTimeoutSec:        1800, // cold ComfyUI + one 81f Motion Transfer chunk (298.5s warm measured) + margin
		AudioGenTimeoutSec:          720,
		EditTimeoutSec:              300,   // edit_image / media ops (CPU; no GPU lock)
		GPUWaitMs:                   90000, // 90s — queue behind a holder, then defer with an ETA
		GPULockPath:                 "",    // runners' default (GPU_LOCK env, else <state_dir>/gpu/lease)
		ForeignGPUMinMiB:            0,     // 0 = built-in default (512 MiB, gpu_foreign.go)
		StateDir:                    "",    // platform default: %ProgramData%\local-offload | /var/lib/local-offload
		VisionGPUWaitSec:            90,    // LO-1: bounded wait for the gen lock before a vision call defers
		VisionColdLoadWaitSec:       180,   // F49: bounded wait for a cold vision seat to load BEFORE the request is sent (chosen; see the field)
		ComposeTimeoutSec:           1800,
		ComposeQuality:              "high",
		BrowseTimeoutSec:            300,
		BrowseMaxActions:            30,
		MemoryStack:                 []string{"embeddinggemma", "bge-reranker-v2-m3", "embeddinggemma-ams", "embeddinggemma2"},
		EmbedModelName:              "embeddinggemma", // explicit; reorder-proof (not MemoryStack position)
		Temperature:                 0,
		MaxRetries:                  1,
		// Both calibrated 2026-08-14 (were 0.45/0.35 — below the observed support, never fired).
		ClassifyMinConfidence:     0.88,
		ConfidenceMarginThreshold: 0.65,
		MaxInputChars:             24000, // ~6k tokens, well under ctx 8192
		GCFCompact:                true,  // flip decision 2026-07-24 (lossless, fail-closed; explicit false in a config file still wins)
		CachePath:                 filepath.Join(base, "cache.db"),
		EmbedMemoPath:             filepath.Join(base, "embed-memo.db"),
		EmbedMemoMaxEntries:       50000, // ~640 MB on disk (bbolt ~12.8 KB/entry); see the field doc

		LedgerPath:             filepath.Join(base, "ledger.jsonl"), // append-only JSONL (concurrent read/append)
		PairWorkloadsEndpoint:  "http://127.0.0.1:14324/v1/workloads/events",
		ThresholdsPath:         filepath.Join(base, "thresholds.json"),
		TierOverridesPath:      filepath.Join(base, "tier_overrides.json"),
		RouterWeightsPath:      filepath.Join(base, "router-weights.json"),
		RouterLabelsPath:       filepath.Join(base, "router-labels.jsonl"),
		ConfHeadPath:           filepath.Join(base, "confhead-weights.json"),
		ConfHeadLabelsPath:     filepath.Join(base, "confhead-labels.jsonl"),
		ConfHeadThresholdsPath: filepath.Join(base, "confhead-thresholds.json"),
		ExemplarsDir:           filepath.Join(base, "exemplars"),
		ExemplarShots:          0, // off until the pool is built + measured
		AutoHeal:               false,
		OpusInputPricePerMTok:  15.0,
		OpusOutputPricePerMTok: 75.0,
		RequestTimeoutSec:      120,
		ShadowEnabled:          false,
		ShadowRate:             0.10,
		ShadowQueuePath:        filepath.Join(base, "shadow-queue.jsonl"),
		SummarizeSimThreshold:  0.80,

		AgentTrajectoryCaptureEnabled: false,
		AgentTrajectoryRate:           0.10,
		AgentTrajectoryQueuePath:      filepath.Join(base, "agent-trajectory-queue.jsonl"),
		AgentTrajectoryLabelsPath:     filepath.Join(base, "agent-trajectory-labels.jsonl"),
		KNNPreFilterEnabled:           false,
		KNNIndexPath:                  filepath.Join(base, "knn-index.jsonl"),
		KNNPreFilterK:                 7,
		KNNMinNeighbors:               20,
		KNNPreFilterThreshold:         0.5,
		KNNEmbedTimeoutMs:             2000,
		NIMEndpoint:                   "https://integrate.api.nvidia.com/v1", // NVIDIA hosted; or a self-hosted NIM /v1 base
		NIMModel:                      "nvidia/nemotron-3-ultra-550b-a55b",
		NIMMaxTokens:                  1024,
		NIMTimeoutSec:                 120,
		NIMBasePolicy:                 "audit",
		HailoEndpoint:                 "http://127.0.0.1:18813", // loopback sidecar base; inert while Accelerators is empty
		HailoTimeoutSec:               60,
		HailoIdleSec:                  300,
		CoralEndpoint:                 "http://127.0.0.1:18814", // loopback sidecar base; inert while Accelerators lacks coral-edgetpu
		CoralTimeoutSec:               30,
		CoralIdleSec:                  300,
		RknpuEndpoint:                 "http://127.0.0.1:18815", // loopback sidecar base; inert while Accelerators lacks rknpu
		RknpuTimeoutSec:               60,
		RknpuIdleSec:                  300,
		AxeraEndpoint:                 "http://127.0.0.1:18816", // loopback sidecar base; inert while Accelerators lacks axera-ax650
		AxeraTimeoutSec:               60,
		AxeraIdleSec:                  300,
		FleetListen:                   "127.0.0.1:18811", // fleet-serve bind (18810 = the dispatcher's)
		FleetNodeID:                   "",                // "" = hostname at serve time
		FleetMaxQueueDepth:            0,                 // 0 = built-in default (2x fleet_max_concurrent_jobs accepted+running); negative = unlimited
		FleetMaxConcurrentJobs:        0,                 // 0 = built-in default (4 executing at once); negative = unlimited
		FleetAuthToken:                "",                // "" = open on loopback only; a listener beyond loopback needs a token (fleet-serve refuses to start without one)
		FleetAgentEnabled:             false,             // node-side agent-lane worker role: explicit operator opt-in
		AgentDelegationEnabled:        false,             // delegator-side surfaces (agent_delegate MCP + CLI placement): opt-in
		ToolsSchemaProfile:            ToolsProfileFull,  // full|compact: how much prose tools/list carries (compact keeps every tool and parameter, cuts descriptions)
		DelegateRemotes:               nil,               // fleet node base URLs the delegator considers by default (tailnet-only); per-call remotes replace it
		DelegateRemoteClasses:         nil,               // empty = every node is private-ok; {"<base>": "public"} keeps private contracts off a node shared in by another account (SF-40)
		FleetSampler:                  "auto",            // auto|pdh|pdh-shared|global (FLEET-NODE.md)
		PrimaryGPUUUID:                "",                // "" = largest-total headline rule; set to pin by UUID (FLEET-NODE.md)
		UMAReserveGiB:                 0,                 // 0 = a unified-memory SoC advertises all of RAM; the rockchip-rk3588 tier seeds 3
		Pipelines:                     nil,               // empty = no pipeline-job routes on this box (opt-in per pipeline)
		SeatEndpoints:                 nil,               // empty = every seat on Endpoint (opt-in per box, like Pipelines)
		CascadeRemoteLanes:            nil,               // empty = the cascade never fails over off-box (opt-in per box)
	}
}

// Load merges a JSON config file over the defaults. Missing file => defaults.
// A leading "~/" in any path-typed field is expanded to the user home dir
// (LO-4: config.example.json ships "~/.local-offload/..." paths that were
// previously taken literally, silently creating a "~" directory in the cwd).
//
// A config returned WITH an error never carries the composite keys (ADR 0052):
// LoadWithSource hands the value to every subcommand whatever the error, so the
// layers are stripped here, in the wrapper, for the same reason the GPU gate is
// armed in one — no exit path (decode, any validator, the fleet_queue_holder
// check) can hand a placeable layer to a caller that proceeds on the value.
func Load(path string) (Config, error) {
	c, err := loadArmed(path)
	if err != nil {
		stripComposite(&c)
	}
	return c, err
}

// loadArmed is Load's body: load, then arm the process-wide GPU load gate on
// every exit. Split out so Load can strip the composite keys from an errored
// value without a call before each return.
func loadArmed(path string) (Config, error) {
	c, err := load(path)
	// The caller-scope policy filters every node list before any exit below returns the value (scope.go): a
	// one-shot verb proceeds on a config that failed to load, and it must not proceed on an unfiltered one.
	c = applyCallerScope(c)
	// The harness's own ComfyUI endpoint is installed for gpugen's post-run /free, on every exit: a
	// config with comfy_instance never has its runs free the owner's ComfyUI on 8188, and that holds
	// when the instance keys are invalid too (the endpoint fails closed, never 8188). Unset installs
	// "", which keeps the order gpugen always had.
	gpugen.SetOwnInstanceAPI(c.ComfyInstanceEndpoint())
	// The policy for an overdue lease is installed before anything below can return early, on every exit
	// and the error ones included: a one-shot verb proceeds on a config that failed to load, and a value
	// that never got installed would leave it on the default for a key the operator did set. An
	// unrecognised value installs as hold, so it never asks.
	gpulease.SetDefaultOnOverdue(c.GPUOnOverdue)
	// Arm the model-affinity LOAD gate here and nowhere else, for the same reason
	// netguard.SetTailnetSuffix below is installed from inside a load: the GPU lease
	// location is a property of the MACHINE decided by two config fields
	// (gpu_lock_path/state_dir), and every entry point that can make a text call
	// funnels through this function. Threading it down instead would mean 60-odd
	// client construction sites, where the ONE that forgot would be an ungated text
	// lane with nothing to report it. Wrapping load() rather than calling this before
	// each return means no exit path can skip it, error paths included — a caller that
	// proceeds on a partially-loaded config still gets an armed gate.
	//
	// A refusal (gpulease.LeaseDir rejects a cloud-synced root) DISARMS and says so
	// rather than failing the load: the same refusal reaches gpulease.OpenAt on the
	// media path, so no media lease can exist on such a box and there is nothing for
	// the gate to protect. Turning that into a fatal config error would break every
	// subcommand over a condition that is already fatal only to media.
	// The orphan grace is read by every lease reader (gpu status, offload_status, the fleet
	// health, a waiter's refusal), so it is installed once here, like the lease directory.
	gpulease.SetDefaultOrphanGrace(c.GPUOrphanGrace())
	// The term limits are read by every acquirer (a record is stamped with them) and by every
	// holder's tick, so they are installed here too.
	gpulease.SetDefaultTerms(c.GPUMaxTerm(), c.GPUMaxTotal())
	// The host-RAM headroom every lease grant keeps uncommitted is read by every grant path (the CLI,
	// the pipeline's media admission, the detached holder), so it is installed here too: wired per
	// constructor it was wired nowhere, and the grant ignored the key `gpu status` reported.
	gpulease.SetDefaultHostRAMHeadroom(c.GPUHostRAMHeadroom())
	// The WSL page-cache relief is read by the same waiters (relief.go), so it is installed here as well; off, it is
	// uninstalled, so a process that loads a second config gets that config's answer.
	if c.GPUHostRAMWSLCacheDrop {
		gpulease.SetHostRAMRelief(wslcache.Relieve, os.Stderr)
	} else {
		gpulease.SetHostRAMRelief(nil, nil)
	}
	if lerr := modelaffinity.SetGPULease(c.GPULockPath, c.StateDir); lerr != nil {
		fmt.Fprintf(os.Stderr, "warning: GPU load gate disabled: %v\n"+
			"  Text calls will not wait for a media render to finish with the card.\n", lerr)
	}
	// The gate also learns which cards each seat sits on, so a lease on one card fences
	// only the seats on that card (plan P4). Armed here for the same reason the lease
	// directory is: the pins are a property of the box (its layers, else the serving
	// config its seats are launched from, register C-86a), and a launcher that read them
	// separately could disagree with the gate. A model neither places is on every card,
	// and a lease then fences it, as it always did.
	modelaffinity.SetSeatPins(c.ModelPins)
	modelaffinity.SetCardOrder(c.GPUComfyOrder)
	modelaffinity.SetComfyDir(c.ComfyDir)
	// The seat race rule never takes the memory stack (the same default `gpu reserve
	// --unload-seat` keeps resident). The seat unloads through the endpoint its own
	// admission named, so no endpoint is armed here: a config aimed at another box's engine
	// can never make a lease on THIS box reach that engine.
	memoryStack := c.MemoryStack
	if len(memoryStack) == 0 {
		memoryStack = Default().MemoryStack
	}
	modelaffinity.SetYieldProtect(memoryStack)
	// Whether a legacy whole-node lease (one an older binary wrote) is scoped by what its
	// process tree runs. Off by default: the live capture of a real tree is still owed.
	modelaffinity.SetLegacyInference(c.GPULegacyScopeInference)
	// A config whose endpoint is ANOTHER box's engine (a bench config aimed at
	// <node-c>'s arm) makes no local load: this box's machine-wide lease has
	// nothing to protect, and gating on it cordoned runs that never touched a
	// local card (register C-58). Disarm, and say so once per process.
	// The register of the harness's own seat requests (PAIR seat watcher) lives
	// under the same machine-wide root. Unresolvable = unarmed, silently: it only
	// ever feeds a PAIR card, and the lease warning above already names the root.
	_ = seatinflight.Arm(c.StateDir, c.PairSeatActivityEnabled)
	if host := modelaffinity.EndpointHost(c.Endpoint, c.FleetNodeID); host != "" {
		modelaffinity.DisarmGPULease()
		seatinflight.Disarm()
		remoteEndpointNoteOnce.Do(func() {
			fmt.Fprintf(os.Stderr, "note: endpoint %s is another box (%s): this box's GPU lease does not gate these runs, and they are attributed to %s\n", c.Endpoint, host, host)
		})
	}
	return c, err
}

// remoteEndpointNoteOnce bounds the remote-endpoint note to one line per
// process (Load runs per subcommand and per reload).
var remoteEndpointNoteOnce sync.Once

// load is Load's body: merge, expand, validate. Split out so Load can arm the
// process-wide gate on every exit without a call before each return.
func load(path string) (Config, error) {
	c := Default()
	if path == "" {
		return c, nil
	}
	b, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return c, nil
		}
		return c, err
	}
	// A PowerShell 5.1-written file starts with a UTF-8 BOM; strip it, then decode.
	// A file that still does not decode is a ParseError and the value is the plain
	// defaults: json.Unmarshal fills fields as it goes on a TYPE error, and a half-read
	// file that skipped expansion and validation is neither the file nor the defaults.
	b = StripBOM(b)
	if err := json.Unmarshal(b, &c); err != nil {
		return Default(), &ParseError{Err: err}
	}
	// The file is remembered so the operator's display-card switch can follow it while the process runs.
	c = c.WithSource(path)
	// primary_gpu_uuid is meant to be copy-pasted straight out of a running
	// node's /fleet/health gpu_devices[] — trim whitespace an editor/terminal
	// can introduce (a trailing newline from a copy, stray leading space) so a
	// pin that LOOKS correct doesn't silently drop to the fallback rule and
	// its warning. The match itself is also case-insensitive (vram.go's
	// SelectHeadlineDevice) — together these cover the two ways a manually
	// copied UUID commonly fails to compare equal to the source.
	c.PrimaryGPUUUID = strings.TrimSpace(c.PrimaryGPUUUID)
	var rawMap map[string]json.RawMessage
	_ = json.Unmarshal(b, &rawMap)
	c.RetiredKeys = warnUnknownKeysMap(rawMap)
	warnBadEnumValues(c)
	warnDeadThresholds(c)
	warnImageGenBindingTraps(c)
	warnComposeBindings(c)
	warnBrowseBindings(c)
	if home, herr := os.UserHomeDir(); herr == nil {
		c.Home = ExpandTilde(c.Home, home)
		expandUserPaths(&c, home)
	}
	rebaseHome(&c)
	// validatePipelines runs LAST, after tilde-expansion/rebase — it checks
	// filepath.IsAbs(script), and a legitimate "~/..."-prefixed script (which
	// expandPipelinePaths above resolves to absolute) must not be rejected as
	// relative just because validation ran before expansion did.
	if err := validatePipelines(c.Pipelines); err != nil {
		return c, err
	}
	// Named media families (ADR 0058) and the launch-profile enums: a typo'd overlay
	// key or a family with no license would otherwise surface only as a render that
	// silently used the wrong binding, or a result with no license tag.
	if err := validateFamilies(c); err != nil {
		return c, err
	}
	if err := c.validateComfyInstance(); err != nil {
		return c, err
	}
	// The GPU lease root (state_dir, gpu_lock_path) is machine-wide: a relative one is refused by name.
	if err := validateLeaseRoots(c); err != nil {
		return c, err
	}
	// The iGPU media engines (CT-49): a cpu or unset backend is refused here, so
	// `doctor` (which loads the config first) fails on it by name.
	if err := validateIGPUMedia(c); err != nil {
		return c, err
	}
	// The display card's share of the allocator (A-RAM-15): a value that is not a share is refused here, by name.
	if err := validateGPUDisplayCap(c); err != nil {
		return c, err
	}
	// The hold bound on a lease that waits for the host's RAM with its cards held (F82): a negative value is refused by name.
	if err := validateGPUHostRAMHold(c); err != nil {
		return c, err
	}
	// Install the operator's tailnet zones BEFORE any endpoint is vetted — the
	// endpoint checks below consult them, so setting them afterwards would judge this
	// load's endpoints against the PREVIOUS value (empty on a first load, i.e.
	// every dotted tailnet FQDN wrongly rejected). A malformed zone is refused
	// here rather than stored, so it can be attributed to its key.
	zones, zerr := c.TailnetZones()
	if zerr != nil {
		return c, zerr
	}
	if err := netguard.SetTailnetSuffixes(zones); err != nil {
		return c, err
	}
	if strings.TrimSpace(c.FleetQueueHolder) != "" {
		if err := netguard.TailnetURL(c.FleetQueueHolder); err != nil {
			return c, fmt.Errorf("fleet_queue_holder: %w", err)
		}
	}
	if err := validateTailnetEndpoints("seat_endpoints", c.SeatEndpoints); err != nil {
		return c, err
	}
	if err := validateTailnetEndpoints("cascade_remote_lanes", c.CascadeRemoteLanes); err != nil {
		return c, err
	}
	// Every OTHER configured HTTP base takes the same rules the two maps just
	// took: it must be a URL something can dial, on a port something can answer.
	// A base at :0 or :9 — or one that is not a URL at all, which is what an
	// unsubstituted template looks like — is not a slow endpoint, it is an UNSET
	// one, and the only thing that ever reported it was a dial timeout on the
	// first real call: a class the delegation ledger carried 8 rows of (S-38).
	if err := validateConfiguredBases(c); err != nil {
		return c, err
	}
	if err := ValidateKVCacheServers(c.KVCacheServers); err != nil {
		return c, err
	}
	// Layers are validated here, in the one door every entry point funnels
	// through, so a seeded or hand-edited layer that would misplace work fails
	// at load by name — never at the first contract placed onto it. Load strips
	// the five composite keys from the value it returns with this error:
	// LoadWithSource callers proceed on the value, not the error.
	//
	// The KEYS are checked first, against the raw bytes: warnUnknownKeys above
	// sees only the top level, and json.Unmarshal drops a misspelt seat key
	// (host_ram_gb) to a 0 that ValidateLayers cannot tell from "never
	// measured" — on a guarded seat that 0 is a fail-open guard. Unlike a
	// top-level typo this REFUSES rather than warns, for the same reason
	// ValidateLayers does: a layer is placement, not a preference.
	if err := ValidateLayerKeys(rawMap["layers"]); err != nil {
		return c, err
	}
	if err := c.ValidateLayers(); err != nil {
		return c, err
	}
	// A sampling value no backend accepts must fail at the config door, not as
	// a 400 in the middle of a delegated run on a remote node.
	if err := c.AgentSampling.Validate("agent_sampling"); err != nil {
		return c, err
	}
	if err := c.AgentSamplingFinal.Validate("agent_sampling_final"); err != nil {
		return c, err
	}
	// A coherence-probe policy nobody implements must fail at the config door,
	// not by silently falling back to a policy the operator did not choose —
	// "off" and "always" differ by one GPU lease when a seat goes NaN.
	if err := validateCoherenceProbe(c.AgentCoherenceProbe); err != nil {
		return c, err
	}
	if err := validateAuditAllDoors(c.AuditAllDoors); err != nil {
		return c, err
	}
	if err := validateFleetIngressGuard(c.FleetIngressGuard); err != nil {
		return c, err
	}
	if err := validateAgentReadFloor(c.AgentReadFloor); err != nil {
		return c, err
	}
	if err := validateToolsSchemaProfile(c.ToolsSchemaProfile); err != nil {
		return c, err
	}
	if err := validateRemoteClasses(c); err != nil {
		return c, err
	}
	if err := validateCallerScope(c); err != nil {
		return c, err
	}
	// A policy for an overdue lease nobody implements is refused by name: there is no automatic mode,
	// and a typo must not read as one. (A one-shot verb goes on after this error; loadArmed has already
	// installed the value, and an unrecognised one installs as hold.)
	if err := validateOnOverdue(c.GPUOnOverdue); err != nil {
		return c, err
	}
	// The WARN half of S-38, printed LAST so it can never be mistaken for the
	// reason a load failed. These shapes load, dial, and then fail somewhere that
	// names neither the key nor the value, so the operator gets a line here and a
	// FAIL row from `doctor`; they become refusals only once the fleet is clean.
	for _, w := range EndpointWarnings(c) {
		fmt.Fprintf(os.Stderr, "warning: %s\n", w)
	}
	for _, w := range CallDeadlineFindings(c) {
		fmt.Fprintf(os.Stderr, "warning: %s\n", w)
	}
	for _, w := range LocalOnlyAcceleratorFindings(c) {
		fmt.Fprintf(os.Stderr, "warning: %s\n", w)
	}
	return c, nil
}

// validateCoherenceProbe refuses an agent_coherence_probe value by name. The
// comparison is on the trimmed, lower-cased value so a copy-pasted " Always"
// is accepted rather than silently demoted — CoherenceProbe() resolves the same
// way.
func validateCoherenceProbe(v string) error {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "", "cold", "off", "always":
		return nil
	}
	return fmt.Errorf("agent_coherence_probe: unknown policy %q (valid: \"\" or \"cold\" (default: probe after a cold load), \"off\", \"always\")", v)
}

// CoherenceProbe resolves this box's post-warm coherence-probe policy to one of
// "cold", "off" or "always". An unset key is "cold"; an unknown value cannot
// reach here through Load (validateCoherenceProbe refuses it), and an
// in-process Config built by hand falls back to the default rather than
// skipping the probe.
func (c Config) CoherenceProbe() string {
	switch v := strings.ToLower(strings.TrimSpace(c.AgentCoherenceProbe)); v {
	case "off", "always", "cold":
		return v
	}
	return "cold"
}

// validateAuditAllDoors refuses an audit_all_doors value by name (SF-02): an unknown
// mode must fail the load, never fall back to off (no trail) or enforce (a new
// failure mode on every agent door). Trimmed and lower-cased, as AuditAllDoorsMode.
func validateAuditAllDoors(v string) error {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "", "off", "warn", "enforce":
		return nil
	}
	return fmt.Errorf("audit_all_doors: unknown mode %q (valid: \"\" or \"off\" (default: no trail unless browse asks for one), \"warn\", \"enforce\")", v)
}

// The two data classes a fleet node can be declared (delegate_remote_classes, register SF-40).
const (
	// RemoteClassPublic marks a node whose operator is not this box's operator: it takes public-data work only.
	RemoteClassPublic = "public"
	// RemoteClassPrivateOK is the class of every node that is not listed: it may be placed any contract.
	RemoteClassPrivateOK = "private-ok"
)

// remoteClassKey reduces a node base URL to what identifies it for delegate_remote_classes: trimmed, lower case,
// without a trailing slash. It is the same plain normalisation the roster check applies to a call's remotes
// (delegate.rosterKey), so a node spelled one way in delegate_remotes is found under that spelling here.
func remoteClassKey(base string) string {
	return strings.ToLower(strings.TrimRight(strings.TrimSpace(base), "/"))
}

// RemoteIsPublic reports whether the operator declared the node at base "public" in delegate_remote_classes. It
// fails closed: a node that is not listed is private-ok (the key is opt-in, so an unset config changes nothing),
// but a LISTED node whose value is anything other than "private-ok" reads as public. Load refuses an unknown
// value, so that second clause is only reachable on a Config built by hand, and there the stricter reading wins.
func (c Config) RemoteIsPublic(base string) bool {
	want := remoteClassKey(base)
	if want == "" {
		return false
	}
	for k, v := range c.DelegateRemoteClasses {
		if remoteClassKey(k) != want {
			continue
		}
		return strings.ToLower(strings.TrimSpace(v)) != RemoteClassPrivateOK
	}
	return false
}

// validateRemoteClasses refuses a delegate_remote_classes entry by name. A privacy control that fails open on a
// typo is worse than none: a misspelled value would read as private-ok, and a key that matches no delegate_remotes
// entry would class nothing, so the node the operator meant to fence would still be sent every private contract.
// Both fail the load, in sorted key order so the message does not depend on map iteration.
func validateRemoteClasses(c Config) error {
	if len(c.DelegateRemoteClasses) == 0 {
		return nil
	}
	roster := make(map[string]bool, len(c.DelegateRemotes))
	for _, base := range c.DelegateRemotes {
		roster[remoteClassKey(base)] = true
	}
	keys := make([]string, 0, len(c.DelegateRemoteClasses))
	for k := range c.DelegateRemoteClasses {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		switch strings.ToLower(strings.TrimSpace(c.DelegateRemoteClasses[k])) {
		case RemoteClassPublic, RemoteClassPrivateOK:
		default:
			return fmt.Errorf("delegate_remote_classes[%q]: unknown class %q (valid: %q, a node shared in by another account that takes public-data work only, or %q, the class of a node that is not listed)", RedactBase(k), c.DelegateRemoteClasses[k], RemoteClassPublic, RemoteClassPrivateOK)
		}
		if remoteClassKey(k) == "" || !roster[remoteClassKey(k)] {
			return fmt.Errorf("delegate_remote_classes[%q] is not a delegate_remotes entry, so it would class no node and the node it was meant for would still be placed private contracts; spell it as delegate_remotes does (case and a trailing slash are ignored)", RedactBase(k))
		}
	}
	return nil
}

// The two tools_schema_profile values.
const (
	ToolsProfileFull    = "full"
	ToolsProfileCompact = "compact"
)

// validateToolsSchemaProfile refuses a tools_schema_profile value by name: a profile nobody implements must
// fail the load, never read as "full" (the tool list the operator meant to shrink stays large) or as
// "compact" (descriptions the operator meant to keep are cut). Trimmed and lower-cased, as ToolsSchemaProfileMode.
func validateToolsSchemaProfile(v string) error {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "", ToolsProfileFull, ToolsProfileCompact:
		return nil
	}
	return fmt.Errorf("tools_schema_profile: unknown profile %q (valid: \"full\" (default: every description as written) or \"compact\" (each description's opening sentence plus the sentences a reviewed keep list names; every tool, parameter, enum value and bound kept))", v)
}

// ToolsSchemaProfileMode resolves tools_schema_profile to "full" or "compact". An unset key is "full"; an unknown
// value cannot reach here through Load (validateToolsSchemaProfile refuses it), and a Config built by hand
// resolves to "full" rather than to a cut description.
func (c Config) ToolsSchemaProfileMode() string {
	if strings.ToLower(strings.TrimSpace(c.ToolsSchemaProfile)) == ToolsProfileCompact {
		return ToolsProfileCompact
	}
	return ToolsProfileFull
}

// validateAgentReadFloor refuses an agent_read_floor value by name (SF-07).
func validateAgentReadFloor(v string) error {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "", "off", "warn", "enforce":
		return nil
	}
	return fmt.Errorf("agent_read_floor: unknown mode %q (valid: \"\" or \"warn\" (default: record reads of secret material), \"enforce\", \"off\")", v)
}

// validateFleetIngressGuard refuses a fleet_ingress_guard value by name (SF-16): an unknown
// mode must fail the load, never fall back to off (no guard) or to enforce (refusals the
// operator did not ask for). Trimmed and lower-cased, as FleetIngressGuardMode.
func validateFleetIngressGuard(v string) error {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "", "off", "warn", "enforce":
		return nil
	}
	return fmt.Errorf("fleet_ingress_guard: unknown mode %q (valid: \"\" or \"warn\" (default: log what enforce would refuse), \"enforce\", \"off\")", v)
}

// FleetIngressGuardMode is the effective SF-16 ingress mode: off, warn (the default) or enforce.
// A value the load would refuse comes back as enforce: a one-shot verb keeps going after a
// config load error, and an unknown mode must never fail open.
func (c Config) FleetIngressGuardMode() string {
	switch v := strings.ToLower(strings.TrimSpace(c.FleetIngressGuard)); v {
	case "", "warn":
		return "warn"
	case "off":
		return "off"
	default:
		return "enforce"
	}
}

// AuditAllDoorsMode resolves audit_all_doors to "off", "warn" or "enforce"; an unset
// key is off. An unknown value comes back as written (trimmed, lower-cased), never as
// off: a one-shot verb keeps going after a config load error, and a mistyped
// "enforce" must make the door refuse (agent.DoorAudit), not run with no trail.
func (c Config) AuditAllDoorsMode() string {
	switch v := strings.ToLower(strings.TrimSpace(c.AuditAllDoors)); v {
	case "", "off":
		return "off"
	default:
		return v
	}
}

// validateRawLayerKeys lifts the `layers` block out of the config file's bytes
// and holds it to ValidateLayerKeys. A file without the key is a plain box and
// is untouched; a file that is not an object was already refused by the decode.
func validateRawLayerKeys(b []byte) error {
	var raw map[string]json.RawMessage
	if json.Unmarshal(b, &raw) != nil {
		return nil
	}
	return ValidateLayerKeys(raw["layers"])
}

// validateTailnetEndpoints checks every value of a model→base-URL map (the
// seat_endpoints static pins and the cascade_remote_lanes busy-aware lanes —
// one validator so the two keys cannot drift) against the tailnet guard, so a
// public/LAN base URL fails LOUDLY at config load — never silently at the
// first routed completion (the same load-time doctrine as validatePipelines).
// Each error names the JSON key AND the map KEY: a config with several seats
// bound must not leave the operator guessing which one is broken. Keys are
// visited in SORTED order so that with more than one bad value the FIRST
// error returned is deterministic across runs (Go randomizes map iteration),
// which matters to anyone diffing a failing load or testing the error text.
func validateTailnetEndpoints(jsonKey string, endpoints map[string]string) error {
	keys := make([]string, 0, len(endpoints))
	for key := range endpoints {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		if err := validateEndpointValue(fmt.Sprintf("%s[%q]", jsonKey, key), endpoints[key], true); err != nil {
			return err
		}
	}
	return nil
}

// rebaseHome moves every DERIVED path onto c.Home. A field the operator wrote in the
// file is left exactly as typed — only values still identical to the built-in default
// follow, which is what makes "home" a single knob instead of a dozen edits.
//
// Paths whose default does not live under the base (node, ffmpeg, comfy_dir) and the
// machine-wide state root (empty by default, resolved in internal/gpulease) are skipped
// by construction: rebasing the lease under a home directory is the per-user trap that
// silently un-serializes the GPU.
func rebaseHome(c *Config) {
	if c.Home == "" {
		return
	}
	def := Default()
	base := DefaultBase()
	cur, dfl := pathFields(c), pathFields(&def)
	for i := range cur {
		if i >= len(dfl) {
			break
		}
		v, d := *cur[i], *dfl[i]
		if v == "" || v != d {
			continue // unset, or explicitly set by the operator
		}
		rel, err := filepath.Rel(base, d)
		if err != nil || rel == "." || strings.HasPrefix(rel, "..") {
			continue // not a path that hangs off the install root
		}
		*cur[i] = filepath.Join(c.Home, rel)
	}
}

// warnBadEnumValues makes typo'd enum-like fields LOUD instead of silently falling back
// to a default behavior. First case: stt_hq_api — anything but ""/"whisper"/"openai"
// silently meant the whisper protocol, reproducing the exact HQ-binding 404 the field
// exists to fix (v0.22.14's whole theme was that silent config states are the trap).
func warnBadEnumValues(c Config) {
	switch strings.ToLower(c.STTHQAPI) {
	case "", "whisper", "openai":
	default:
		fmt.Fprintf(os.Stderr, "warning: unrecognized stt_hq_api %q (valid: \"\", \"whisper\", \"openai\") — treating as \"whisper\"; an llama-server HQ model will 404\n", c.STTHQAPI)
	}
	switch strings.ToLower(strings.TrimSpace(c.NIMBasePolicy)) {
	case "", "audit", "enforce":
	default:
		fmt.Fprintf(os.Stderr, "warning: unrecognized nim_base_policy %q (valid: \"audit\", \"enforce\") — treating as \"audit\"\n", c.NIMBasePolicy)
	}
}

// NIMBaseEnforced reports whether nim_base_policy is "enforce"; anything else
// (the default "audit", empty, or an unrecognized value, which Load warns about)
// is audit mode.
func (c Config) NIMBaseEnforced() bool {
	return strings.EqualFold(strings.TrimSpace(c.NIMBasePolicy), "enforce")
}

// warnDeadThresholds flags confidence-gate thresholds sitting at or below the
// floor of their signal's observed distribution — a gate that structurally
// cannot fire (measured 2026-08-11: the pre-0.55.0 defaults 0.45/0.35 sat
// below every value either signal ever produced, on a 120-item probe AND 1487
// production rows, so both gates were dead for their entire deployed life).
// Load overlays the config file onto Default(), so a file written before the
// 0.55.0 calibration pins the dead constants forever without this warning
// (same silent-config-state trap as warnBadEnumValues). Zero disables a gate
// on purpose and is not warned.
// warnImageGenBindingTraps flags image-seat bindings that render successfully
// while silently violating what the operator configured (review round
// 2026-08-14 — every one of these produces pixel-plausible output with zero
// client-side symptom, which is exactly why they warn at LOAD, the one moment
// somebody is looking):
//   - krea2 with steps XOR cfg bound: bindingArgs emits the half-pair and the
//     render route's pair guard defers EVERY render (or, with neither bound,
//     any per-request steps defers — bind both, e.g. 8/1.0, on seats whose
//     callers pass steps).
//   - pool devices set without imagegen_pool_vvram_gb > 0 (or a negative
//     vvram): no pool flag is emitted and the seat renders single-GPU with
//     pool keys sitting in the config.
//   - pool vvram > 0 under a family that has no pooled loader: the flags are
//     parsed and never consulted.
//   - EITHER pooled seat (imagegen_pool_vvram_gb / videogen_pool_vvram_gb) > 0
//     without --disable-dynamic-vram in COMFY_EXTRA_ARGS: ComfyUI DynamicVRAM
//     shadows the DisTorch2 hook (MultiGPU #191), so the pooled graph loads
//     single-card WHILE the allocation banner still prints — a misconfigured box
//     is indistinguishable from a pooled one at every observable surface.
//     Warn-only: the stock launcher may carry the flag on manually-started
//     servers, so absence of the env is a smell, not proof. The two seats warn
//     independently so the message names the config key actually at fault.
func warnImageGenBindingTraps(c Config) {
	warnMediaGenBindingTrapsTo(c, bindingTrapSink{os.Stderr})
}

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

// validateLeaseRoots refuses a relative state_dir or gpu_lock_path by name, after tilde expansion.
// The lease resolver (internal/gpulease) makes a relative root absolute against the caller's own
// working directory, so the MCP server and a shell started elsewhere would each get a different
// lease directory and never contend for the card: a relative lease root splits the machine-wide
// lock per working directory. A path that is absolute on either OS passes (a config is copied
// between nodes of both kinds); only a path that names no root at all is refused. The environment
// forms (LOCAL_OFFLOAD_STATE_DIR, GPU_LOCK) are not looked at here.
func validateLeaseRoots(c Config) error {
	for _, k := range []struct{ key, value string }{
		{"state_dir", c.StateDir},
		{"gpu_lock_path", c.GPULockPath},
	} {
		v := strings.TrimSpace(k.value)
		if v == "" || filepath.IsAbs(v) || strings.HasPrefix(v, "/") || strings.HasPrefix(v, `\`) {
			continue
		}
		if len(v) >= 3 && (v[1] == ':') && (v[2] == '/' || v[2] == '\\') &&
			(v[0] >= 'a' && v[0] <= 'z' || v[0] >= 'A' && v[0] <= 'Z') {
			continue
		}
		return fmt.Errorf("%s: %q must be an absolute path; a relative lease root splits the machine-wide lock per working directory (the MCP server and a shell started elsewhere would each lock a different directory and never contend for a card)", k.key, k.value)
	}
	return nil
}

// validateComfyInstance refuses a bad comfy_instance or comfy_instance_port by name at load,
// the same rules the runner applies to COMFY_INSTANCE and to a keyed instance's port.
func (c Config) validateComfyInstance() error {
	name := c.ComfyInstanceName()
	if name == "" {
		if c.ComfyInstance != "" {
			return fmt.Errorf("comfy_instance: %q is blank; unset it, or give the instance a name of 1 to 48 letters, digits, '-' or '_'", c.ComfyInstance)
		}
		if c.ComfyInstancePort != 0 {
			return fmt.Errorf("comfy_instance_port: %d needs comfy_instance; the runner keys an instance by its name, so a port alone names nothing", c.ComfyInstancePort)
		}
		return nil
	}
	if len(name) > 48 {
		return fmt.Errorf("comfy_instance: %q is %d characters; the most is 48", name, len(name))
	}
	for _, r := range name {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_') {
			return fmt.Errorf("comfy_instance: %q has a character other than letters, digits, '-' and '_' (1 to 48 of them)", name)
		}
	}
	if strings.TrimSpace(c.ComfyCudaDevice) != "" {
		return fmt.Errorf("comfy_instance cannot be combined with comfy_cuda_device (%q): a named instance is never pinned by a device index (an index counts cards in a different order than a uuid or a lease does), and the runner refuses the pair on every render; unset one of them", c.ComfyCudaDevice)
	}
	switch p := c.ComfyInstancePort; {
	case p == 0:
	case p == defaultComfyPort:
		return fmt.Errorf("comfy_instance_port: %d is ComfyUI's default port, which belongs to the unkeyed instance (the owner's own ComfyUI); pick another, or leave it 0 for %d", p, DefaultComfyInstancePort)
	case p < 1024 || p > 65535:
		return fmt.Errorf("comfy_instance_port: %d is outside 1024 to 65535 (0 = %d)", p, DefaultComfyInstancePort)
	}
	return nil
}

// DefaultPlacementWait is the capacity wait of a call that has no whole-call deadline when
// agent_placement_wait_sec is unset. A call WITH a deadline waits until it instead (ADR 0073).
const DefaultPlacementWait = 120 * time.Second

// PlacementWait resolves AgentPlacementWaitSec: 0 → the built-in default
// (DefaultPlacementWait), negative → 0 meaning "do not wait". It is the wait of a call
// with no whole-call deadline; a call that has one is bounded by it (ADR 0073) and reads
// this only for the off switch.
func (c Config) PlacementWait() time.Duration {
	switch {
	case c.AgentPlacementWaitSec < 0:
		return 0
	case c.AgentPlacementWaitSec == 0:
		return DefaultPlacementWait
	default:
		return time.Duration(c.AgentPlacementWaitSec) * time.Second
	}
}

// DefaultCallDeadlineSec is the built-in whole-call deadline of the MCP
// delegation doors: 25 minutes. It sits above the longest single subtask that
// starts at once (timeout_sec cap 900 s, plus the 300 s admission allowance and
// the 60 s poll grace the delegator holds a job open for = 1,260 s), and below
// the MCP client's 1,800 s abort by the margin a response needs to be built and
// delivered (the live check is "call wall <= deadline + 30 s").
//
// It does NOT promise that no healthy subtask is ever cut. Time a job spends
// queued on a node is credited back to its wall (up to the queue budget the
// node's own estimate sets, ADR 0063: 1.5 x its estimate + 30 s, at least 60 s,
// at most the contract's poll budget; the lesser of that budget and 300 s for a
// node that publishes none) and a capacity wait comes before placement, so a
// worst-case auto-sized subtask can run past the default and be cut. That is the
// deadline doing its job; a workload that needs longer sets
// agent_call_deadline_sec, below the client's abort.
const DefaultCallDeadlineSec = 1500

// referenceClientAbortSec is the tool-call abort of the reference MCP client (ADR 0065). The
// whole-call deadline exists to answer BEFORE it; another client's limit may differ, which is
// why the deadline is a key, and why a value at or above this only warns.
const referenceClientAbortSec = 1800

// CallDeadlineFindings returns the non-fatal findings about agent_call_deadline_sec: two shapes
// that load, run, and then quietly void the protection the key exists for. A value at or above
// the client's abort cannot beat it — the client drops the call, with the results it holds, at
// its own limit. Any negative value means "no deadline", so -1500 written for 1500 switches it
// off without a word. The documented settings (unset, an in-range number, -1) are silent.
func CallDeadlineFindings(c Config) []string {
	v := c.AgentCallDeadlineSec
	switch {
	case v < -1:
		return []string{fmt.Sprintf("agent_call_deadline_sec %d switches the whole-call deadline OFF (any negative value does): agent_delegate and offload_research then have no deadline, and a call can outlive the MCP client's abort and lose its finished results. Write -1 if that is what you mean, or %d for a %d-second deadline", v, -v, -v)}
	case v >= referenceClientAbortSec:
		return []string{fmt.Sprintf("agent_call_deadline_sec %d is at or above the MCP client's %d s abort, so the deadline cannot beat it: the client drops a call at its limit together with the results it holds. Keep it below %d (the built-in default is %d)", v, referenceClientAbortSec, referenceClientAbortSec, DefaultCallDeadlineSec)}
	}
	return nil
}

// CallDeadline resolves AgentCallDeadlineSec: 0 → DefaultCallDeadlineSec,
// negative → 0 meaning "no whole-call deadline", positive → that many seconds.
func (c Config) CallDeadline() time.Duration {
	switch {
	case c.AgentCallDeadlineSec < 0:
		return 0
	case c.AgentCallDeadlineSec == 0:
		return DefaultCallDeadlineSec * time.Second
	default:
		return time.Duration(c.AgentCallDeadlineSec) * time.Second
	}
}

// Spread local-slot policies (AgentSpreadLocalSlot).
const (
	SpreadLocalSkipWhenBusy = "skip-when-busy"
	SpreadLocalAlways       = "always"
)

// SpreadLocalSlot resolves AgentSpreadLocalSlot: "" (and any value that is not
// "always") → skip-when-busy, the 0.113.20 default; "always" → the old deal.
// Case-insensitive, whitespace-tolerant, so a hand-edited config cannot fall
// into a third, unnamed behaviour.
func (c Config) SpreadLocalSlot() string {
	if strings.EqualFold(strings.TrimSpace(c.AgentSpreadLocalSlot), SpreadLocalAlways) {
		return SpreadLocalAlways
	}
	return SpreadLocalSkipWhenBusy
}

// FleetQueueLimit resolves FleetMaxQueueDepth: 0 → the built-in default,
// negative → 0 meaning unlimited. Callers compare depth >= limit only when
// limit > 0.
//
// The default (register S-04/C-25) is 2x FleetConcurrencyLimit() rather than
// a flat 32: a node admitting 32 deep behind 4 workers could pile up 28 jobs
// it has no hope of starting inside any wall a caller would wait out — 236
// measured contracts died at the delegator's 5-minute queue deadline having
// never started, 75% of them while another node sat idle. Sizing the backlog
// from the concurrency the node actually has means a custom
// fleet_max_concurrent_jobs still gets a sane default depth (twice its own
// worker count) instead of the same flat ceiling regardless of box size.
func (c Config) FleetQueueLimit() int {
	switch {
	case c.FleetMaxQueueDepth < 0:
		return 0
	case c.FleetMaxQueueDepth == 0:
		return 2 * c.FleetConcurrencyLimit()
	default:
		return c.FleetMaxQueueDepth
	}
}

// FleetPollLeaseSecDefault / FleetPollLeaseSecFloor bound fleet_poll_lease_sec:
// the default is five times the slowest healthy poll gap, the floor is one gap
// with room to spare (see Config.FleetPollLeaseSec).
const (
	FleetPollLeaseSecDefault = 60
	FleetPollLeaseSecFloor   = 15
)

// FleetPollLease resolves FleetPollLeaseSec: 0 → the default (60 s), negative →
// 0 meaning the abandoned-job rules are off, and a positive value below the
// floor is raised to it. The store treats <= 0 as "no lease", the convention
// FleetQueueLimit and FleetConcurrencyLimit already teach.
func (c Config) FleetPollLease() time.Duration {
	switch {
	case c.FleetPollLeaseSec < 0:
		return 0
	case c.FleetPollLeaseSec == 0:
		return FleetPollLeaseSecDefault * time.Second
	case c.FleetPollLeaseSec < FleetPollLeaseSecFloor:
		return FleetPollLeaseSecFloor * time.Second
	default:
		return time.Duration(c.FleetPollLeaseSec) * time.Second
	}
}

// FleetConcurrencyLimit resolves FleetMaxConcurrentJobs: 0 → the built-in
// default (4), negative → 0 meaning unlimited. The worker pool treats <= 0 as
// unlimited, matching FleetQueueLimit's convention exactly so an operator
// learns one rule for both fleet caps.
func (c Config) FleetConcurrencyLimit() int {
	switch {
	case c.FleetMaxConcurrentJobs < 0:
		return 0
	case c.FleetMaxConcurrentJobs == 0:
		return 4
	default:
		return c.FleetMaxConcurrentJobs
	}
}

// SeatMore is the engine question of this box's run-cap line for seat (modelaffinity.AwaitSeatLine): nil when
// fleet_max_concurrent_jobs is set, because a number the operator states is the line, and the engine's own reading when it is
// not, because the built-in 4 is only where the line starts.
func (c Config) SeatMore(seat string) modelaffinity.SeatMore {
	if c.FleetMaxConcurrentJobs != 0 {
		return nil
	}
	return modelaffinity.EngineRoom(c.Endpoint, seat)
}

// ImageRouteConfigured reports whether THIS box serves generate_image at all —
// the ComfyUI path (imagegen_script) OR the sdcpp engine (J2: sdcpp_bin + model;
// imagegen_script stays empty there). The fleet capability gate and fleet-measure
// key on this, matching the pipeline's engine-first routing.
func (c Config) ImageRouteConfigured() bool {
	if c.ImageGenEngine == "sdcpp" {
		return c.SdcppBin != "" && c.SdcppModel != ""
	}
	return c.ImageGenScript != ""
}

// ImageGenAdvertisable reports whether this box serves generate_image AT ALL: its
// default binding (ImageRouteConfigured) OR at least one named family
// (imagegen_families — ADR 0058). A family-only node deliberately has NO default
// binding (an opt-in family, e.g. Qwen-Image-2.1, must never be the default —
// D1), so gating fleet advertisement/admission on ImageRouteConfigured alone made the
// fleet HTTP door invisible to every request naming a family, even though
// `local-offload doctor` showed the family fully CONFIGURED and it rendered correctly
// through the CLI (<node-f> wave session 5d227d30 §2a). The fleet capability gate
// (fleetnode.taskConfiguredFor) and the health advertiser (fleetnode.ImageFamilies)
// both key on this instead of ImageRouteConfigured alone.
func (c Config) ImageGenAdvertisable() bool {
	return c.ImageRouteConfigured() || len(c.ImageGenFamilies) > 0
}

// BrowserAuto is the hyperframes_browser_path value that means "the managed browser of
// the installed HyperFrames release, resolved at render time" rather than a file path.
const BrowserAuto = "auto"

// HyperframesBrowserAuto reports whether hyperframes_browser_path is "auto" (any case,
// surrounding space ignored): not a file binding, so nothing path-like applies to it.
func (c Config) HyperframesBrowserAuto() bool {
	return strings.EqualFold(strings.TrimSpace(c.HyperframesBrowserPath), BrowserAuto)
}

// ComposeRouteConfigured reports whether THIS box serves compose_video: the
// runner, the HyperFrames install and the browser are ALL bound. One predicate
// for the pipeline gate and the fleet advertisement, so health never promises a
// composition lane dispatch would defer.
func (c Config) ComposeRouteConfigured() bool {
	return c.ComposeScript != "" && c.HyperframesDir != "" && c.HyperframesBrowserPath != ""
}

// ComposeProjectsAdmissible reports whether THIS node's project-bundle door is open
// (ADR 0071): the operator opted in, the node holds a fleet token for the door to
// check, and the composition lane is bound. One predicate for the route, the fleet
// advertisement and admission, so no door is ever open without a token.
func (c Config) ComposeProjectsAdmissible() bool {
	return c.FleetComposeProjects && c.FleetAuthToken != "" && c.ComposeRouteConfigured()
}

// EffectiveComposeBundleMaxBytes is the cap on one project bundle as sent.
func (c Config) EffectiveComposeBundleMaxBytes() int64 {
	mb := c.FleetComposeBundleMaxMB
	if mb <= 0 {
		mb = 64
	}
	return int64(mb) << 20
}

// MediaInputsAdmissible reports whether THIS node's media-job door is open (ADR 0077): the
// operator opted in, the node holds a fleet token for the door to check, and at least one media
// task (image, video, animation, voice or music, run-graph) is bound. One predicate for the
// route, the fleet advertisement and admission, so the door is never open without a token.
//
// "Bound" is the notion the fleet advertisement binds a task with (fleetnode.mediaTaskBound): a
// ComfyUI/python script, the speech endpoint, OR the CT-49 engine that replaces it (the *Bound
// helpers), so a node whose only renderers are sd.cpp and audio.cpp, with every script key blank,
// opens the door like any other. Two notions of bound would leave it advertising video-gen,
// animate and audio-gen but unable to take a still, a driver video or a clone sample.
func (c Config) MediaInputsAdmissible() bool {
	if !c.FleetMediaInputs || c.FleetAuthToken == "" {
		return false
	}
	return c.ImageGenAdvertisable() || c.EditAdvertisable() || c.VideoGenBound() || c.AnimateGenBound() ||
		c.VoiceGenBound() || c.MusicGenBound() || c.RunGraphScript != ""
}

// DefaultMediaInputsMaxMB is the media-job bundle cap when fleet_media_inputs_max_mb is unset.
const DefaultMediaInputsMaxMB = 256

// EffectiveMediaInputsMaxBytes is the cap on one media-job bundle as sent.
func (c Config) EffectiveMediaInputsMaxBytes() int64 {
	mb := c.FleetMediaInputsMaxMB
	if mb <= 0 {
		mb = DefaultMediaInputsMaxMB
	}
	return int64(mb) << 20
}

// EffectiveSTTUploadMaxBytes is the cap on one audio upload to POST /fleet/stt, decoded: 48 MiB unless
// fleet_stt_upload_max_mb says otherwise (zero and negative read as the built-in).
func (c Config) EffectiveSTTUploadMaxBytes() int64 {
	mb := c.FleetSTTUploadMaxMB
	if mb <= 0 {
		mb = 48
	}
	return int64(mb) << 20
}

// EffectiveSTTTranscriptTTL is how long an stt upload job's transcript files live on the node:
// fleet_stt_transcript_ttl_min minutes, 30 when it is zero; 0 for a negative value, which means
// "never remove".
func (c Config) EffectiveSTTTranscriptTTL() time.Duration {
	switch m := c.FleetSTTTranscriptTTLMin; {
	case m < 0:
		return 0
	case m == 0:
		return 30 * time.Minute
	default:
		return time.Duration(m) * time.Minute
	}
}

// EffectiveSTTMaxConcurrent is how many fleet stt jobs this node runs at once: fleet_stt_max_concurrent,
// 1 when it is zero or negative.
func (c Config) EffectiveSTTMaxConcurrent() int {
	if c.FleetSTTMaxConcurrent <= 0 {
		return 1
	}
	return c.FleetSTTMaxConcurrent
}

// EffectiveComposeCacheDir is where the compose runner keeps its work dirs, the
// extracted-frame cache and HyperFrames' temp frames: compose_cache_dir, else
// <media_dir>/.compose-cache (a dot-dir, so /fleet/media can never serve it).
func (c Config) EffectiveComposeCacheDir() string {
	if c.ComposeCacheDir != "" {
		return c.ComposeCacheDir
	}
	return filepath.Join(c.MediaDir, ".compose-cache")
}

// EffectiveComposeTimeoutSec bounds one composition end to end: compose_timeout_sec, else 1800.
func (c Config) EffectiveComposeTimeoutSec() int {
	if c.ComposeTimeoutSec > 0 {
		return c.ComposeTimeoutSec
	}
	return 1800
}

// ComposeQualities / ComposeFormats are the closed sets the compose lane accepts
// (HyperFrames' own names; `looks`/`delivery` aliases and `hls` are deliberately
// not exposed). Exported so the pipeline, the MCP schema tests and the config
// warning share one list.
var (
	ComposeQualities = []string{"draft", "standard", "high"}
	ComposeFormats   = []string{"mp4", "webm", "mov", "png-sequence", "gif"}
)

// ValidComposeWorkers reports whether a compose_workers value is one the runner
// accepts: "" / "auto", or an integer 1-24 (HyperFrames caps --workers at 24).
func ValidComposeWorkers(v string) bool {
	v = strings.TrimSpace(v)
	if v == "" || v == "auto" {
		return true
	}
	n, err := strconv.Atoi(v)
	return err == nil && n >= 1 && n <= 24
}

// BrowseMaxActionsCeiling is the most executed actions one browse run may take:
// jev-ultrafast's own loop budget (MAX_STEPS = 60).
const BrowseMaxActionsCeiling = 60

// BrowseBrowsers is the closed set browse_browser accepts ("" = discovery).
var BrowseBrowsers = []string{"chrome", "edge", "brave", "chromium"}

// BrowseDecisionURLAllowed reports whether u is a decision endpoint the harness
// will call: plain http on a loopback host (127.0.0.0/8, ::1, localhost). The
// harness holds no provider key (ADR 0001, Invariant 2), so the one shape it
// calls is a local service that holds its own — a provider URL here would
// otherwise turn the lane into a cloud fallback.
func BrowseDecisionURLAllowed(u string) bool {
	pu, err := url.Parse(strings.TrimSpace(u))
	if err != nil || pu.Scheme != "http" || pu.Host == "" || pu.User != nil {
		return false
	}
	return isLoopbackHost(pu.Hostname())
}

// isLoopbackHost: "localhost" or a literal loopback IP (127.0.0.0/8, ::1). A DNS name
// that merely resolves to loopback is not accepted — it could resolve elsewhere later.
func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// BrowseCDPURLAllowed reports whether u is a browser endpoint the lane may attach to
// (browse_cdp_url): plain http (resolved through /json/version) or ws on a LOOPBACK
// host with an explicit port and no credentials. The lane drives a browser with the
// operator's sessions, so it never attaches to a browser on another machine.
func BrowseCDPURLAllowed(u string) bool {
	pu, err := url.Parse(strings.TrimSpace(u))
	if err != nil || (pu.Scheme != "http" && pu.Scheme != "ws") || pu.Host == "" || pu.User != nil ||
		pu.RawQuery != "" || pu.Fragment != "" {
		return false
	}
	if port, perr := strconv.Atoi(pu.Port()); perr != nil || port < 1 || port > 65535 {
		return false
	}
	switch pu.Scheme {
	case "http": // the endpoint root: browser-harness appends /json/version itself
		if pu.Path != "" && pu.Path != "/" {
			return false
		}
	case "ws": // a DevTools socket path, as /json/version or DevToolsActivePort names it
		if !strings.HasPrefix(pu.Path, "/devtools/") {
			return false
		}
	}
	return isLoopbackHost(pu.Hostname())
}

// BrowseConfigured reports whether THIS box serves the browse lane: the sidecar
// interpreter, the runner and a loopback decision endpoint are ALL bound, and a
// browse_cdp_url, when set, is a loopback endpoint (fail closed: a refused one leaves
// the lane unregistered rather than silently falling back to discovery). One
// predicate for the MCP registration, the pipeline gate and the agent doors.
func (c Config) BrowseConfigured() bool {
	return c.BrowsePython != "" && c.BrowseScript != "" && BrowseDecisionURLAllowed(c.BrowseDecisionURL) &&
		(c.BrowseCDPURL == "" || BrowseCDPURLAllowed(c.BrowseCDPURL))
}

// EffectiveBrowseActivateTab is the value the harness sends the sidecar as activate_tab:
// browse_activate_tab, and only when browse_cdp_url names an endpoint the lane accepts
// (an empty value names none). Activating the lane's tab switches the window's active
// tab, so it is honoured only against a dedicated browser the operator pinned, never
// against the everyday browser the lane finds by discovery (browse_browser or nothing).
// One predicate for the start line and offload_status.
func (c Config) EffectiveBrowseActivateTab() bool {
	return c.BrowseActivateTab && BrowseCDPURLAllowed(c.BrowseCDPURL)
}

// BrowseActivateTabIgnored reports a browse_activate_tab that is set but has no effect
// because there is no dedicated endpoint to honour it against. The lane is not failed
// for it; status and the load warning say so.
func (c Config) BrowseActivateTabIgnored() bool {
	return c.BrowseActivateTab && !c.EffectiveBrowseActivateTab()
}

// BrowseActivateTabIgnoredNote is the one sentence status and the load warning share. It names the reason
// that applies: no browse_cdp_url at all, or one the lane refuses (the lane is then unregistered, and the
// load says so in its own warning).
func (c Config) BrowseActivateTabIgnoredNote() string {
	const because = "because activating the lane's tab switches the window's active tab and must never happen in the operator's everyday browser"
	if c.BrowseCDPURL != "" {
		return "browse_activate_tab is ignored: browse_cdp_url is set but refused (the lane accepts only http:// or ws:// on a loopback host with a port), " + because
	}
	return "browse_activate_tab is ignored: it needs browse_cdp_url (a dedicated agent browser), " + because
}

// EffectiveBrowseMaxActions is browse_max_actions with 0 meaning the default 30
// and anything above BrowseMaxActionsCeiling clamped to it.
func (c Config) EffectiveBrowseMaxActions() int {
	n := c.BrowseMaxActions
	if n <= 0 {
		n = 30
	}
	return min(n, BrowseMaxActionsCeiling)
}

// EffectiveBrowseCaptureDir is where requested network captures land:
// browse_capture_dir, else <state_dir>/browse-captures, else the OS temp dir.
func (c Config) EffectiveBrowseCaptureDir() string {
	if c.BrowseCaptureDir != "" {
		return c.BrowseCaptureDir
	}
	if c.StateDir != "" {
		return filepath.Join(c.StateDir, "browse-captures")
	}
	return filepath.Join(os.TempDir(), "local-offload-browse-captures")
}

func warnBrowseBindings(c Config) { warnBrowseBindingsTo(c, os.Stderr) }

// warnBrowseBindingsTo flags browse keys that load cleanly and then leave the
// lane unregistered: a half-bound lane, a decision endpoint that is not plain
// loopback http, or a browser name the sidecar cannot resolve.
func warnBrowseBindingsTo(c Config, w io.Writer) {
	bound := c.BrowsePython != "" || c.BrowseScript != "" || c.BrowseDecisionURL != ""
	if bound && (c.BrowsePython == "" || c.BrowseScript == "" || c.BrowseDecisionURL == "") {
		fmt.Fprintln(w, "warning: the browse lane is half-bound — browse_python, browse_script and browse_decision_url must all be set; offload_browse stays unregistered (run setup/browse/install.ps1)")
	}
	if c.BrowseDecisionURL != "" && !BrowseDecisionURLAllowed(c.BrowseDecisionURL) {
		fmt.Fprintf(w, "warning: browse_decision_url %q is not plain http on a loopback host — the harness holds no provider key and never calls a remote decision service; offload_browse stays unregistered\n", c.BrowseDecisionURL)
	}
	if c.BrowseBrowser != "" && !slices.Contains(BrowseBrowsers, c.BrowseBrowser) {
		fmt.Fprintf(w, "warning: browse_browser %q is not one of %v — every browse run defers BROWSER_UNAVAILABLE\n", c.BrowseBrowser, BrowseBrowsers)
	}
	if c.BrowseCDPURL != "" && !BrowseCDPURLAllowed(c.BrowseCDPURL) {
		fmt.Fprintf(w, "warning: browse_cdp_url %q is not http:// or ws:// on a loopback host with a port — the lane never attaches to another machine's browser; offload_browse stays unregistered\n", c.BrowseCDPURL)
	}
	if c.BrowseActivateTabIgnored() {
		msg := c.BrowseActivateTabIgnoredNote()
		if c.BrowseConfigured() {
			// Only a registered lane (no refused endpoint, no missing binding) goes on running as before; for the
			// others the warnings above already say offload_browse stays unregistered.
			msg += "; the lane runs as before"
		}
		fmt.Fprintln(w, "warning: "+msg)
	}
}

func warnComposeBindings(c Config) { warnComposeBindingsTo(c, os.Stderr) }

// warnComposeBindingsTo flags compose keys that load cleanly and then defer
// every call: a half-bound route (the runner without its install or pinned
// browser), a worker count or quality the runner refuses.
func warnComposeBindingsTo(c Config, w io.Writer) {
	if c.ComposeScript != "" && (c.HyperframesDir == "" || c.HyperframesBrowserPath == "") {
		fmt.Fprintln(w, "warning: compose_script is set but hyperframes_dir/hyperframes_browser_path is not — compose_video defers on every call; run the installer's hyperframes step (it needs node >= 22)")
	}
	if !ValidComposeWorkers(c.ComposeWorkers) {
		fmt.Fprintf(w, "warning: compose_workers %q is not \"auto\" or an integer 1-24 — every compose_video call without its own workers will defer BAD_INPUT\n", c.ComposeWorkers)
	}
	if c.ComposeQuality != "" && !slices.Contains(ComposeQualities, c.ComposeQuality) {
		fmt.Fprintf(w, "warning: compose_quality %q is not one of %v — every compose_video call without its own quality will defer BAD_INPUT\n", c.ComposeQuality, ComposeQualities)
	}
}

// PipelineNames returns the sorted task_type keys of every VALID pipelines
// entry (an entry that fails PipelineSpec.valid() is silently excluded, so a
// Config assembled directly rather than through Load() never advertises a
// route it cannot run — Load() itself already rejects a bad entry outright via
// validatePipelines).
func (c Config) PipelineNames() []string {
	names := make([]string, 0, len(c.Pipelines))
	for k, spec := range c.Pipelines {
		if !spec.valid() {
			continue
		}
		names = append(names, k)
	}
	sort.Strings(names)
	return names
}

// PipelinesConfigured reports whether this node serves ANY pipeline-job
// routes — mirrors ImageRouteConfigured's single-route gate, scaled to a
// variable-size set (internal/fleetnode's capability gate keys on this).
func (c Config) PipelinesConfigured() bool {
	return len(c.PipelineNames()) > 0
}

// retiredKeys are config keys the harness once honoured and has deliberately dropped.
// They get their own message: every shipped config.json still carries
// videogen_wait_ms/audiogen_wait_ms, and telling a whole fleet of installs that their
// own installer made a "typo?" is both wrong and noise that trains operators to ignore
// the warning that matters.
var retiredKeys = map[string]string{
	"videogen_wait_ms": "replaced by gpu_wait_ms (one 90s queue ceiling for every GPU task)",
	"audiogen_wait_ms": "replaced by gpu_wait_ms (one 90s queue ceiling for every GPU task)",
}

// warnUnknownKeys prints a stderr warning for any JSON key that doesn't map to a
// Config field — so a typo like "escalaton_model" surfaces instead of being
// silently ignored. It never fails: the valid fields still load.
//
// It also RETURNS the retired keys it found, sorted, so the one reader of the
// raw bytes is also the one source of that list: Load parks it on
// Config.RetiredKeys and `doctor` prints a row per entry, instead of the
// startup note being the only place it was ever said (register S-42).
var (
	knownConfigKeysOnce sync.Once
	knownConfigKeysMap  map[string]bool
)

func knownConfigKeys() map[string]bool {
	knownConfigKeysOnce.Do(func() {
		known := make(map[string]bool)
		t := reflect.TypeOf(Config{})
		for i := 0; i < t.NumField(); i++ {
			name := strings.SplitN(t.Field(i).Tag.Get("json"), ",", 2)[0]
			if name != "" && name != "-" {
				known[name] = true
			}
		}
		knownConfigKeysMap = known
	})
	return knownConfigKeysMap
}

func warnUnknownKeys(b []byte) []string {
	var raw map[string]json.RawMessage
	if json.Unmarshal(b, &raw) != nil {
		return nil
	}
	return warnUnknownKeysMap(raw)
}

func warnUnknownKeysMap(raw map[string]json.RawMessage) []string {
	if len(raw) == 0 {
		return nil
	}
	var retired []string
	known := knownConfigKeys()
	for k := range raw {
		if known[k] {
			continue
		}
		if why, isRetired := retiredKeys[k]; isRetired {
			fmt.Fprintf(os.Stderr, "note: config key %q is retired and ignored — %s\n", k, why)
			retired = append(retired, k)
			continue
		}
		fmt.Fprintf(os.Stderr, "warning: unknown config key %q (ignored — typo?)\n", k)
	}
	sort.Strings(retired)
	return retired
}

// EmbedModel is the embedding model shared code (the judge/kNN embedder) requests —
// a config accessor, never a hardcode, so the harness stays model-agnostic. Resolution
// order: the explicit EmbedModelName; else MemoryStack[0] (back-compat for configs that
// only set the stack); else the "embeddinggemma" fallback (lives ONLY here, mirroring
// the router pattern) so an empty config never sends a blank model name to the server.
// It does NOT infer a role from MemoryStack position beyond that back-compat step —
// set embed_model explicitly if the stack is not embedder-first.
func (c Config) EmbedModel() string {
	if c.EmbedModelName != "" {
		return c.EmbedModelName
	}
	if len(c.MemoryStack) > 0 && c.MemoryStack[0] != "" {
		return c.MemoryStack[0]
	}
	return "embeddinggemma"
}

// EmbedMemoOn reports whether the embed memo should run. The field is *bool
// rather than bool so an ABSENT key and an EXPLICIT false are distinguishable:
// the memo defaults ON, and a plain bool would make every config file written
// before this feature existed read as a deliberate opt-out. An empty
// EmbedMemoPath disables it just as firmly, because there is nowhere to store.
func (c Config) EmbedMemoOn() bool {
	if c.EmbedMemoPath == "" {
		return false
	}
	if c.EmbedMemoEnabled == nil {
		return true
	}
	return *c.EmbedMemoEnabled
}

// EmbedMemoSettings returns the memo's (path, epoch, maxEntries) with the path
// blanked when the memo is off — one resolution point, so a second call site
// cannot accidentally enable the memo by forgetting the EmbedMemoOn check.
func (c Config) EmbedMemoSettings() (path, epoch string, maxEntries int) {
	if !c.EmbedMemoOn() {
		return "", "", 0
	}
	return c.EmbedMemoPath, c.EmbedMemoEpoch, c.EmbedMemoMaxEntries
}

// BaseDir returns this node's resolved install root: c.Home when set, else
// DefaultBase() ($LOCAL_OFFLOAD_HOME, else ~/.local-offload) — the same root
// Default()'s derived paths (media, cache, ledger, ...) hang off. Added for
// Task 6 (pipeline-job materialization, internal/fleetnode buildPipelineJob):
// a job's working tree lives at BaseDir()/pipeline-jobs/<job-id>, beside every
// other harness-owned state rather than inventing a second root.
func (c Config) BaseDir() string {
	if c.Home != "" {
		return c.Home
	}
	return DefaultBase()
}

// EnsureDirs creates the parent dirs for the store files.
func (c Config) EnsureDirs() error {
	for _, p := range []string{c.CachePath, c.LedgerPath, c.ThresholdsPath, c.RouterWeightsPath, c.TierOverridesPath, c.ConfHeadPath, c.ConfHeadLabelsPath, c.ConfHeadThresholdsPath, c.KNNIndexPath, c.EmbedMemoPath} {
		if p == "" {
			continue
		}
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			return err
		}
	}
	if c.ExemplarsDir != "" { // a directory, not a file
		if err := os.MkdirAll(c.ExemplarsDir, 0o755); err != nil {
			return err
		}
	}
	if c.MediaDir != "" { // a directory, not a file
		if err := os.MkdirAll(c.MediaDir, 0o755); err != nil {
			return err
		}
	}
	if c.SVGDir != "" { // a directory, not a file
		if err := os.MkdirAll(c.SVGDir, 0o755); err != nil {
			return err
		}
	}
	return nil
}

// AgentKVSlotRetentionOn reports whether the agent loop's KV-slot retention may attach: on unless the key is false.
func (c Config) AgentKVSlotRetentionOn() bool {
	return c.AgentKVSlotRetention == nil || *c.AgentKVSlotRetention
}

// MCPExitWhenStaleOn reports whether an idle MCP server whose image changed on disk may exit by itself: on unless
// mcp_exit_when_stale is explicitly false.
func (c Config) MCPExitWhenStaleOn() bool {
	return c.MCPExitWhenStale == nil || *c.MCPExitWhenStale
}

// CascadeSeatGuardOn reports whether the cascade seat guard runs: on unless
// cascade_seat_guard is explicitly false. It is inert anyway on a box that
// declares no vllm_seats — there is no seat to protect.
func (c Config) CascadeSeatGuardOn() bool {
	return c.CascadeSeatGuard == nil || *c.CascadeSeatGuard
}

// DeclaresUnconstrainedSeat reports whether `unconstrained_seats` names id: the box's own
// answer to "can this seat's runtime constrain decoding?". Matched case-insensitively for the
// same reason as DeclaresVLLMSeat (llama-swap resolves seat names that way). Empty = every
// seat takes a grammar, which is the default and the common case.
func (c Config) DeclaresUnconstrainedSeat(id string) bool {
	id = strings.TrimSpace(id)
	if id == "" {
		return false
	}
	for _, s := range c.UnconstrainedSeats {
		if strings.EqualFold(strings.TrimSpace(s), id) {
			return true
		}
	}
	return false
}

// DeclaresVLLMSeat reports whether `vllm_seats` names id — the box's own
// answer to "is this seat served by vLLM?", matched case-insensitively
// because llama-swap resolves seat names that way and a roster id that
// differs only in case is the same seat.
//
// It is the only honest answer available: /v1/models publishes model ids, not
// engines, so a llama.cpp cascade seat and a vLLM seat are indistinguishable
// there (see Config.VLLMSeats for why the roster is declared rather than
// sniffed). Callers that hold an ALIAS must resolve it to its canonical id
// first — the 3-card reference box's agent seat is bound by the alias
// `agent-pool` of `qwen3.8-27b-vllm` (of `qwen3.8-27b-vllm-3card` until 2026-10-04), and only
// the canonical id is in `vllm_seats`, so
// an exact match alone would leave that box on a constraint field vLLM
// discards (register D-129).
func (c Config) DeclaresVLLMSeat(id string) bool {
	id = strings.TrimSpace(id)
	if id == "" {
		return false
	}
	for _, s := range c.VLLMSeats {
		if strings.EqualFold(strings.TrimSpace(s), id) {
			return true
		}
	}
	return false
}
