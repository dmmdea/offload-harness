// Agent delegation wire contract v1 (multi-node sub-agent delegation, §S2).
// AgentContract is the ONLY thing a delegator sends a fleet node for an
// "agent" task, and AgentWireResult is the ONLY thing that crosses back — no
// transcript ever crosses the wire, so remote reasoning is quarantined from
// the caller's context by construction, not by policy.
//
// Reader posture (roast delta 4): TOLERANT on unknown fields — nodes deploy
// staggered, and a strict decoder would make every additive field a
// flag-day upgrade across the fleet. Version skew is caught instead by the
// explicit schema_version check, which fails loudly. Size/count caps stay
// strict: tolerance is for VOCABULARY, never for resource ceilings.

package core

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"unicode"

	"github.com/dmmdea/offload-harness/internal/gbnf"
)

const (
	// AgentWireSchemaVersion is the one contract shape this binary speaks.
	// Any other version is refused at decode — a mismatched peer must defer
	// loudly rather than half-understand a contract.
	AgentWireSchemaVersion = 1

	// AgentContextMaxBytes caps the TOTAL inline context (name+text bytes
	// across all docs) at 256 KiB. This is a TRANSPORT bound only (roast
	// delta 5) — whether the docs actually fit the remote seat's context
	// window is the placement gate's token arithmetic, not this cap.
	AgentContextMaxBytes = 256 << 10

	// AgentContextMaxDocs caps the doc count. Each doc becomes a file in a
	// job-scoped dir on the receiving node; a bounded count keeps that
	// materialization (and the sub-agent's read fan-out) bounded too.
	AgentContextMaxDocs = 16

	// AgentMaxStepsDefault/Cap: default 12, cap 12 for remote contracts
	// (roast delta 5 tightened the pre-roast cap of 24 — ctx honesty: at an
	// 8k seat there is no budget for 24 transcript-growing steps anyway).
	AgentMaxStepsDefault = 12
	AgentMaxStepsCap     = 12

	// AgentTimeoutSecDefault/Cap: the wall a remote contract is EXPECTED to fit
	// in, 300s default, 900s hard cap. It is not a deadline: since 0.131.0 the node
	// ends a run on a stall or on the liveness ceiling (AgentCeilingSecCap, below),
	// and holds only the structured re-pack to the wall, by a token budget and a
	// deadline check before each attempt, never by cutting a request in flight.
	AgentTimeoutSecDefault = 300
	AgentTimeoutSecCap     = 900

	// AgentCeilingSecCap (0.131.0, liveness walls) bounds the SAFETY ceiling a
	// node runs a contract under. Since 0.131.0 the wall above is the
	// EXPECTATION the node reports as wall_sec; what ends a run is a STALL (no
	// progress inside the seat's dynamic allowance) or this ceiling —
	// max(3 x estimate, 2 x wall, 1800 s), never above 4 h. A token-bounded
	// loop (max_steps x max_tokens + final + re-pack) at 1 tok/s ends before it.
	AgentCeilingSecCap   = 14400
	AgentCeilingSecFloor = 1800

	// AgentAdmissionSecDefault is the node's default ADMISSION budget — the
	// window a contract may spend at the cordon, in the llama-swap pre-flight,
	// in the seat's cold-load warm-up and in the coherence probe BEFORE its
	// wall starts (pipeline.admissionBudget; 300 s since 0.115.11, because a
	// vLLM seat takes 125–250 s to load plus a Triton JIT on its first
	// completion).
	//
	// It lives in core, and not only in the pipeline, because the DELEGATOR
	// has to allow for it too (register D-116): a node stamps `running` the
	// moment it claims a job — admission included — so an auto contract's poll
	// clock, which starts at dispatch, must cover admission + wall or it
	// abandons a job on a cold seat while the node is still inside its own
	// wall. internal/delegate cannot import internal/pipeline (the pipeline
	// imports the delegator), so the number is defined once, here, and read by
	// both sides.
	AgentAdmissionSecDefault = 300

	// --- The write door (register D-06). Fixed ceilings, NOT contract fields.
	// A caller cannot raise them (that is the point of a door) and does not
	// need to lower them: `diff_max_files:<n>` already expresses "this leg may
	// touch one file", and two knobs for one job is how they drift apart.
	//
	// AgentWriteMaxFiles caps the distinct paths one contract may touch. Eight
	// is a small implementation leg — a file, its test, and room to be wrong —
	// and anything bigger is a leg that should have been split before it was
	// handed to a 4B.
	AgentWriteMaxFiles = 8
	// AgentWriteMaxBytes caps the TOTAL bytes a contract may write. Generous
	// for an edit and nowhere near enough to matter to the node's disk.
	AgentWriteMaxBytes = 64 << 10
	// AgentWriteDiffMaxBytes caps the rendered unified diff that crosses back.
	// Larger than the write cap because a diff carries context lines and both
	// sides of every change; a diff past this is REFUSED, never truncated — a
	// truncated patch applies as silent damage.
	AgentWriteDiffMaxBytes = 192 << 10
)

// Defer classes: WHY a defer happened, in the four kinds that call for
// different operator action. The reason string is prose for a human; the class
// is what a delegator, a dashboard, or an exit code can branch on — without it
// "the model produced the wrong shape" and "llama-swap is down" arrive as the
// same quiet green defer, and a broken node reads as a working one.
const (
	// DeferClassAbstention: the model was asked, ran, and could not produce a
	// usable answer. The stack is healthy; the work is what failed.
	DeferClassAbstention = "abstention"
	// DeferClassBudget: a ceiling stopped it — step budget or wall clock. The
	// answer may exist behind a larger budget.
	DeferClassBudget = "budget"
	// DeferClassInfrastructure: something in the stack failed — endpoint
	// unreachable, agent build failed, transport died mid-run. Nothing about
	// the task was learned, and NO amount of retrying the same contract helps
	// until an operator fixes the box.
	DeferClassInfrastructure = "infrastructure"
	// DeferClassConfig: the node/contract combination can never work as
	// configured — no seat resolvable, the seat is not served, an unknown
	// profile. Also an operator fix, but of config rather than of a service.
	DeferClassConfig = "config"
	// DeferClassContract: the CALLER'S CONTRACT is what cannot be placed or
	// run, on any node, however healthy the fleet is — no output_schema for a
	// remote placement, a contract already past the origin hop, a token
	// estimate no advertised ceiling can hold. Split out of `config` because
	// `config` counts as a broken stack (delegate.BrokenStackDefer): a caller
	// mistake was exiting non-zero and telling the delegating model that a node
	// was down. The fix belongs to whoever wrote the contract, and it is one
	// they can make without touching a box.
	DeferClassContract = "contract"
	// DeferClassCapacity (0.113.18): every node that could run the contract was
	// full for as long as the delegator was willing to wait (agent_placement_
	// wait_sec), or the contract was SHEDDABLE (priority -1) and no node had an
	// idle slot to give it. The fleet is healthy and the contract is sound —
	// it was simply not this contract's turn. Re-running it later is the fix;
	// no box and no contract needs touching, so it is not a broken stack
	// (delegate.BrokenStackDefer) and not a budget the seat ran out of.
	DeferClassCapacity = "capacity"
	// DeferClassWrite (0.122.0, register D-06): the contract asked for the
	// WRITE door and this node will not open it — `agent_allow_write` is false
	// here, or the finished write set broke a door cap. Neither a broken stack
	// (nothing is wrong with the box) nor an unplaceable contract (another node
	// may well have opted in), so it is its own class: the fix is an opt-in on
	// a node or a smaller change, and re-placing the contract is the right
	// delegator reflex.
	DeferClassWrite = "write"
)

// IncoherentSeatReason prefixes the defer a broken seat earns at admission
// (register D-118). It is a CONSTANT and not a sentence typed twice: the
// executing node writes the reason with it (pipeline.runAgentTask,
// mcpserver.handleAgentRun) and the delegator matches on it to decide the
// contract is worth one retry on another node (delegate.IncoherentSeatDefer),
// so producer and consumer cannot drift.
//
// It stays a reason prefix rather than a new defer class on purpose: the class
// is `infrastructure` because that is exactly what it is — the stack under this
// seat is broken and no amount of re-asking it helps — and a new class would
// read as an unknown one on every pre-D-118 node in a mixed-version fleet.
const IncoherentSeatReason = "seat incoherent at warm: "

// SeatDownReason prefixes the defer a run earns when its seat's engine went
// down under it and did not come back inside the run's recovery wait (ADR 0066,
// register C-72): the engine hung with work outstanding, or died and llama-swap
// no longer serves the seat (gone from /running, restarting, refusing reads).
// Like IncoherentSeatReason it is a CONSTANT and a reason prefix, not a new
// defer class — the class stays `infrastructure`, because a class a node
// without ADR 0066 does not know would read as unknown in a mixed-version fleet — and the
// executing node writes the reason with it while the delegator matches on it
// (delegate.SeatDownDefer) to give the contract a second placement on ANOTHER
// node. A node-filed defer is an observed terminal, so re-placing it cannot
// produce a duplicate run.
const SeatDownReason = "seat down: "

// HostRAMReason prefixes the defer a contract door files when the host cannot take the cold load of the agent seat the contract
// would start (pipeline.runAgentTask and the MCP agent_run door). Both doors write the reason with it and the delegator
// recognises it (delegate.HostRAMDefer) to keep the subtask in line for the seat instead of publishing the refusal: a shortage
// of host memory is a place in line like a busy, reserved or fenced seat, never a verdict, because the memory comes back (on the
// reference 3-card Windows box the host had 66.5 GiB available four minutes after a refusal that found 41.1 GiB). The class
// stays `capacity`, so a node without this constant is read as before. A constant and not a sentence typed in three places, so
// the delegator never matches prose.
const HostRAMReason = "host RAM: "

// SeatNotServingReason prefixes the defer a run files when llama-swap answered a 5xx
// for its seat and the answer outlived the contention budget while the seat was not
// known to be down (ADR 0066): a start that failed, a health check that timed out.
// It is NOT contention — `seat contended: ` is a 429 only — so operators grep and
// tools count it separately (scripts/parallel-sessions-gate.ps1 does).
const SeatNotServingReason = "seat not serving: "

// SeatWarmFailedReason prefixes the defer a seat earns when its admission
// warm-up is refused with a server error and there is positive evidence the seat
// never came up (register C-76, agent_warm_failure_defer): llama-swap could not
// start the seat's process (an engine that exits at start answers 500 "upstream
// command exited prematurely"). The class is `infrastructure`, and a constant
// rather than a sentence typed twice so the delegator keys on it
// (delegate.SeatWarmFailedDefer: one retry on another node, the case another node
// serves) without matching prose.
const SeatWarmFailedReason = "seat warm-up failed: "

// ForcedFinalToolCallReason opens the stop note, and so sits inside the defer reason ("step budget exhausted (N
// steps): forced final step: ..."), of a run whose forced final step (the last step: no tools offered, the answer
// asked for) was answered with a tool call, written as text or parsed, even after the seat was re-asked once with
// that quoted. It is a constant and not a sentence typed in three places because the loop writes it, the rigger
// reads it to put the shape on its own axis instead of "a task too large for one contract", and the delegator
// reads it to give the contract another seat (delegate.FinalToolCallDefer).
const ForcedFinalToolCallReason = "forced final step: no tools were offered and the answer was asked for"

// RootGoneReason prefixes the defer a run files when its own file tools, or its write
// door, could not open its workspace root (register C-79): the directory the seat reads
// (the contract's context documents, or the write door's tree) was no longer there,
// because a sweep, a cleaner or an operator took it, or the disk under it failed,
// and every file tool answered "workspace root unavailable". The fault is the
// box's, never the contract's or the model's, so the class is `infrastructure`.
// Before it the seat was left to write a final answer from nothing ("I could not
// read the file") and the run was scored as a failed verification.
//
// Like SeatDownReason it is a CONSTANT and a reason prefix, not a new defer
// class, so a node without it still reads as a plain infrastructure defer in a
// mixed-version fleet. The loop's own tool error opens with the same words
// (agent.RootGoneError), the executing node writes the defer with it
// (pipeline.runAgentTask) and the delegator matches on it
// (delegate.RootGoneDefer) to give the contract a second placement, which
// materializes a root of its own.
const RootGoneReason = "workspace root unavailable: "

// The reason prefixes of a FINISHED loop whose structured re-pack failed
// (register C-66, PR-4). The executing node writes them (pipeline.runAgentTask:
// "structured re-pack unreachable: ...", "structured re-pack attempt 3/3 cut by
// ...", "output failed schema: ...") and a delegator that meets a node which does
// not yet publish AgentWireResult.SchemaMiss recognizes the shape from them
// (delegate.SchemaMissRescuable), so constants and not sentences typed twice.
const (
	RepackFailedReason = "structured re-pack "
	SchemaFailedReason = "output failed schema"
	// RepackCanceledReason prefixes the defer of a re-pack the CALLER's context
	// ended (the delegator abandoned the poll, the node is shutting down). The
	// answer is intact but nobody is waiting for the object, so the delegator
	// never rescues it, whether or not the node flagged it as a schema miss.
	RepackCanceledReason = "canceled during the structured re-pack"
)

// Scheduling bands (0.113.18) — the delegator stamps one on every dispatch
// (`priority` in the fleet envelope) and the node's job store orders its
// backlog by it. Shared here because both sides must agree on the vocabulary
// and neither package may import the other.
//
//	BandSheddable (-1)  measurement / gate traffic: admitted only into an idle
//	                    execution slot, claimed after band 0, shed when no node
//	                    is idle; ages into band 0 after 60 s in a backlog.
//	BandNormal (0)      production digests, reviews, research — the default and
//	                    what a pre-0.113.18 delegator sends.
//	BandUrgent (+1)     reserved for an interactive caller; claimed first.
const (
	BandSheddable = -1
	BandNormal    = 0
	BandUrgent    = 1
)

// ClampBand folds any integer into the three bands.
func ClampBand(b int) int {
	if b < BandSheddable {
		return BandSheddable
	}
	if b > BandUrgent {
		return BandUrgent
	}
	return b
}

// TenantHeader carries the delegator's tenant id on a dispatch (0.113.18).
const TenantHeader = "X-Offload-Tenant"

// Attribution headers (PAIR routing fixes, D7/D11). Both ride the request that creates work on a fleet
// node and are ignored by a node that predates them, so a mixed-version fleet behaves as before.
//
//	AskerHeader     who asked: the asker's PAIR member name when its emitter is enabled and resolves, else
//	                its short lowercase hostname. The node records it on its ledger row (Requester).
//	PairCardHeader  PairCardNode, sent ONLY when the asker will not card the job itself (its PAIR emitter
//	                is not enabled): the serving node then emits the card. An asker that sends nothing
//	                (every older build) keeps today's behaviour, so a job is never carded twice.
const (
	AskerHeader    = "X-Offload-Asker"
	PairCardHeader = "X-Offload-Pair-Card"
	PairCardNode   = "node"
	// AskerMaxLen bounds the asker name a node accepts: the value is untrusted, is stored on a ledger row
	// and rides a PAIR card's requester text.
	AskerMaxLen = 64
)

// Origin headers (register D-101, ADR 0087). Like the attribution headers above they ride the request that
// creates work on a fleet node, are sent only when non-empty, and are ignored by a node that predates them.
//
//	OriginHeader    the asker's session label (ledger.CleanOrigin: printable ASCII, at most 96 bytes, else none).
//	                The node stamps it on its own ledger row as origin_session.
//	RunClassHeader  the asker's run class (ledger.CleanClass: a short [a-z0-9_-] token; "production" is never sent).
//	                The node stamps it as run_class, and only for a request it can authenticate.
const (
	OriginHeader   = "X-Offload-Origin"
	RunClassHeader = "X-Offload-Run-Class"
	// ScopeHeader carries the asker's caller scope ("business" or "personal", internal/callscope) on every
	// request that creates work on a fleet node. It is sent only when the asker resolved a known scope, so an
	// absent header means unknown; a node with fleet_admit_scopes refuses an asker whose scope it does not admit.
	ScopeHeader = "X-Offload-Scope"
)

// SanitizeAsker reduces an untrusted asker name to printable text of at most AskerMaxLen characters:
// control and non-printing characters are dropped, runs of whitespace fold to one space. "" = none.
func SanitizeAsker(s string) string {
	var b strings.Builder
	n, space := 0, false
	for _, r := range s {
		if unicode.IsSpace(r) {
			space = b.Len() > 0
			continue
		}
		if !unicode.IsPrint(r) {
			continue
		}
		if space {
			if n+2 > AskerMaxLen {
				break
			}
			b.WriteByte(' ')
			n++
			space = false
		}
		if n+1 > AskerMaxLen {
			break
		}
		b.WriteRune(r)
		n++
	}
	return b.String()
}

// AgentContract is the versioned, self-contained delegation request (§S2).
// Self-contained means: everything the remote loop may read is INLINE in
// Context — the remote node never reaches back into the delegator's
// filesystem or session.
type AgentContract struct {
	SchemaVersion int             `json:"schema_version"`          // AgentWireSchemaVersion
	Goal          string          `json:"goal"`                    // required, self-contained
	Context       []ContextDoc    `json:"context,omitempty"`       // inline docs, total ≤ the cap (AgentContextMaxBytes by default; ValidateWithCap for a composite box)
	OutputSchema  json.RawMessage `json:"output_schema,omitempty"` // JSON Schema for structured output (gbnf subset)
	Acceptance    []string        `json:"acceptance,omitempty"`    // AcceptanceCheck DSL strings, delegator-evaluated
	Profile       string          `json:"profile,omitempty"`       // agent profile name; default "research"-class read-only
	// Thinking (0.115.8) is the planner think-block policy for this contract:
	// "" / "auto" (think; an empty final is re-issued once with thinking off),
	// "off" (every planner call in non-thinking mode — grounded extraction on
	// a seat whose think block starves the answer), "on" (never send the
	// non-thinking kwarg). Overrides the executing node's `agent_thinking`.
	Thinking   string `json:"thinking,omitempty"`
	MaxSteps   int    `json:"max_steps,omitempty"`   // default AgentMaxStepsDefault, clamped to AgentMaxStepsCap
	TimeoutSec int    `json:"timeout_sec,omitempty"` // default AgentTimeoutSecDefault, clamped to AgentTimeoutSecCap
	Depth      int    `json:"depth"`                 // 0 = origin; ≥1 ⇒ delegate tool NEVER registered
	// TimeoutAuto (register D-03, 0.126.0) marks a TimeoutSec the CALLER never
	// set: intake stamped the wire default and the executing node may size the
	// wall from its seat's measured rate instead, anywhere inside
	// [AgentTimeoutSecDefault, AgentTimeoutSecCap], reporting what it ran under
	// as AgentWireResult.WallSec. Two defaults used to turn "unset" into a
	// legitimate-looking 300 before anything downstream could tell it from a
	// caller who asked for 300 (intake.go and DecodeAgentContract), which is why
	// this is a wire field and not a sentinel value. Never set alongside a
	// caller's own timeout_sec; never set on a retry (its wall is what is left).
	// An older node ignores it and runs the default, exactly as before.
	TimeoutAuto bool `json:"timeout_auto,omitempty"`
	// SetupActions (agentsetup.go, 0.113.24): tool calls the loop replays before
	// the model's first turn; ≤ AgentSetupActionsMax, charged to the wall and
	// never to max_steps. Optional; a node one release behind ignores it (the
	// decoder keeps unknown fields) and reports no setup_ran.
	SetupActions []AgentSetupAction `json:"setup_actions,omitempty"`
	// WriteRoot (0.122.0, register D-06) opens the WRITE door: the directory,
	// RELATIVE to the run read root, that the seat may create and change files
	// under. "" (the default and every pre-0.119 contract) is read-only, with
	// no write tool registered at all. "." is the whole read root.
	//
	// Relative, not absolute, on purpose. The contract is self-contained: the
	// node materializes its OWN copy of the inline context docs and has never
	// seen the delegator filesystem, so an absolute delegator-box path would
	// name nothing on the executing node. A relative root resolves to an
	// absolute directory inside the read root on whichever box runs it — the
	// containment the door needs — and it is enforced by os.Root at the
	// syscall layer rather than by comparing two path strings.
	//
	// The write set is NEVER applied by the harness. It comes back as a
	// unified diff (AgentWireResult.Diff) for the caller to review and apply.
	WriteRoot string `json:"write_root,omitempty"`
	// AllowBrowse (0.141.0, ADR 0060) asks for the agent `browse` tool: drive the
	// executing node's OWN operator browser through its browse lane. BrowseHosts
	// is the run's host allowlist and is REQUIRED with it (an agent door is judged
	// unattended for browse). A node refuses the contract at ack unless it opted
	// in (agent_allow_browse) and configured the lane; the delegation door admits
	// it only on route "local".
	AllowBrowse bool     `json:"allow_browse,omitempty"`
	BrowseHosts []string `json:"browse_hosts,omitempty"`
	// Skills optionally preloads curated SKILL.md entries from the executing box's
	// agent_skills_dir into the run preamble.
	Skills []string `json:"skills,omitempty"`
	// AllowRun / AllowWeb / EgressHosts are opt-in capability asks gated on the
	// executing box's agent_allow_run / agent_allow_web config flags.
	AllowRun    bool     `json:"allow_run,omitempty"`
	AllowWeb    bool     `json:"allow_web,omitempty"`
	EgressHosts []string `json:"egress_hosts,omitempty"`
	// ContextClass (ADR 0052, 0.116.0) is the caller's explicit ask for a
	// long-window seat: "" (the placement table decides from the token
	// estimate) or ContextClassLong. It is an INPUT to placement, never a seat
	// name — on a composite box "long" enters the triple layer's 262k seat
	// under the feasibility check and the display-card guards; on a plain box
	// it is accepted and ignored, so one contract can go to any node. Closed
	// vocabulary: an unknown class would silently fall back to the default
	// layer and the caller would never learn its ask was misspelt.
	ContextClass string `json:"context_class,omitempty"`
	// Layer is the layer this contract runs on: the one the DELEGATOR placed it
	// on when it chose a composite remote node, or the one the CALLER named on
	// the door (register A-100: a box's second layer whose agent seat is not
	// the planner default, reachable by name only). R5: ONE placement rule —
	// a caller-named layer is decided FOR that layer on the delegator (a node
	// that does not declare it is ineligible) and the node re-runs the same
	// decision with its OWN live readers, so the display-card guards are
	// evaluated where the card is. Empty on an unnamed local run and on a
	// dispatch to a single-layer node; a box that does not declare the named
	// layer defers by name rather than running on its planner seat.
	// Held to the layer-id shape that config.ValidateLayers enforces because
	// the node uses it as a seat lookup key, and a name that validates there
	// must always be dispatchable here.
	Layer string `json:"layer,omitempty"`
	// Door is the surface that admitted this contract (register A-102 (e)):
	// an MCP tool name (agent_delegate, offload_ask, offload_review_diff,
	// offload_research, agent_rig), a CLI command (cli:delegate,
	// cli:research) or fleet for a contract a node received with none.
	// Documentary: it travels on the wire so the executing node's ledger row
	// names the delegator's door, and it never routes anything.
	Door string `json:"door,omitempty"`
}

// ContextClassLong is the one non-default context_class a contract may carry:
// "this needs a long window", said explicitly by the caller. Named so the MCP
// doors' InputSchema, the placement table and ValidateWithCap agree on the
// literal instead of each spelling it.
const ContextClassLong = "long"

// layerIDRe is the wire shape of AgentContract.Layer — the same shape
// config.ValidateLayers holds a layer name to, kept in lock-step by the
// comment on each side (core cannot import config). Lower-case, ≤ 32 chars, no
// separators: the receiving node uses it as a lookup key, never as a path, and
// "../etc" must die at validation on both ends of the wire.
var layerIDRe = regexp.MustCompile(`^[a-z0-9_-]{1,32}$`)

// ContextDoc is one inline context document. Name is a future FILENAME on the
// receiving node (materialized under the job's context dir), which is why
// Validate holds it to flat-filename shape — no separators, no traversal.
type ContextDoc struct {
	Name string `json:"name"`
	Text string `json:"text"`
}

// AgentWireResult is the versioned result envelope — the only thing that
// crosses back from a remote agent run (§S2). Deferred is a SUCCESS shape at
// the job level (the node did its job: it reported it could not complete the
// contract), mirroring the cascade's defer semantics.
type AgentWireResult struct {
	SchemaVersion int             `json:"schema_version"` // AgentWireSchemaVersion
	NodeID        string          `json:"node_id"`
	Seat          string          `json:"seat"`                 // resolved planner model
	Output        string          `json:"output"`               // final assistant text
	Structured    json.RawMessage `json:"structured,omitempty"` // present iff OutputSchema given AND validated
	Steps         int             `json:"steps"`
	StopReason    string          `json:"stop_reason"`
	// StopNote (0.115.8): the one-line evidence behind a `reasoning_starved` /
	// `empty` stop — the starvation arithmetic of the last empty completion
	// (finish reason, reasoning vs completion tokens, which wire key). Empty
	// on every other stop.
	StopNote string `json:"stop_note,omitempty"`
	// OutputTruncated (0.115.8): the final answer ended on finish_reason
	// "length" — a correct PARTIAL the caller must not read as the whole.
	OutputTruncated bool   `json:"output_truncated,omitempty"`
	Deferred        bool   `json:"deferred"`
	Reason          string `json:"reason,omitempty"`
	// SchemaMiss (register C-66, PR-4) marks a defer whose agent loop FINISHED: the
	// answer is intact in Output, complete (not cut at the completion budget) and
	// only its structuring failed — the structured re-pack was stalled, unreachable,
	// cut or answered a shape the schema refused. It is what lets the delegator
	// re-pack the answer itself instead of counting a finished loop as lost work
	// (80 of 80 killed re-packs on 2026-09-29 carried a finished answer). Set with
	// Deferred and never without Output; a node that predates the field omits it and
	// the delegator recognizes the same shape from stop_reason and the reason prefix.
	SchemaMiss bool `json:"schema_miss,omitempty"`
	// DeferClass is the machine-branchable WHY behind Deferred (one of the
	// DeferClass* constants). Additive and omitempty: a pre-0.65 node's result
	// decodes with an empty class, which readers must treat as "unknown", never
	// as abstention.
	DeferClass string `json:"defer_class,omitempty"`
	WallMs     int64  `json:"wall_ms"`
	TokensOut  int    `json:"tokens_out,omitempty"`
	// SeatTokensIn is the prompt-token count the seat processed over the whole
	// run (every turn, cache hits included) — work the cards did, never a saving:
	// the ledger keeps it apart from tokens_in, which the summary counts as tokens
	// saved. Additive, omitempty (0.115.5); carried on DEFERRED results too.
	SeatTokensIn int `json:"seat_tokens_in,omitempty"`
	// Wall sizing (0.115.21, register D-03). SeatTokS is this run's effective
	// decode rate (completion tokens per second of call wall over completions
	// of ≥ 1,024 tokens; 0 = no qualifying completion). WallEstimateSec is the
	// wall the contract was estimated to need on this seat BEFORE the loop ran
	// (cold load + think block + tool steps + final answer at the seat's
	// remembered rate); MinTurnSec is a cold load plus one turn at the final
	// budget — the least wall a retry is worth (D-46); WallNote names the
	// arithmetic, or why there is none. Published, never imposed: the run
	// proceeds under the contract's timeout_sec exactly as before.
	// Re-pack accounting (0.115.23, register D-91): how long the structured
	// re-pack ran, how many seat completions it spent, and why it stopped or
	// was skipped. A re-pack of a 12 KB length-cut answer on the 4B ran three
	// full re-generations (~690 s) into the 900 s wall on 2026-09-10 and
	// turned a finished loop into a budget defer with nothing on the wire to
	// say where the time went.
	RepackMs       int64  `json:"repack_ms,omitempty"`
	RepackAttempts int    `json:"repack_attempts,omitempty"`
	RepackNote     string `json:"repack_note,omitempty"`
	// RepackAttemptsDetail (register C-80) is what each re-pack attempt did, in
	// order: its lane, the max_tokens it asked for, the tokens the seat spent, why
	// it ended, a short head and tail of what it wrote, and the attempts that were
	// SKIPPED with the arithmetic that skipped them. repack_attempts counts only the
	// requests actually sent, and a failed attempt left no other trace: one re-pack
	// ran 1,670 s over three attempts and nothing on the wire could say what any of
	// them produced. Additive and omitempty: a node that predates the field omits
	// it, and a delegator that predates it ignores it.
	RepackAttemptsDetail []AgentRepackAttempt `json:"repack_attempts_detail,omitempty"`
	SeatTokS             float64              `json:"seat_tok_s,omitempty"`
	// ObservedTokS (0.131.1) is the liveness monitor's smoothed decode rate over
	// the run's streamed deltas — descriptive, present on short runs the
	// calibrated SeatTokS (>= 1,024-token completions only) skips. The ledger's
	// tok_per_s prefers SeatTokS, then this; the seat-rates store reads only
	// SeatTokS, so a short sample never taints calibration.
	ObservedTokS    float64 `json:"observed_tok_s,omitempty"`
	WallEstimateSec int     `json:"wall_estimate_sec,omitempty"`
	MinTurnSec      int     `json:"min_turn_sec,omitempty"`
	WallNote        string  `json:"wall_note,omitempty"`
	// WallSec (register D-03, 0.126.0) is the wall the NODE sized this run to —
	// a timeout_auto contract, the seat-rate estimate clamped to the wire
	// bounds — stamped before admission, so a defer at the cordon carries it
	// too (what WOULD have run). Omitted when the contract named its own
	// timeout_sec, or when the seat had no rate yet and the wire default ran.
	WallSec int `json:"wall_sec,omitempty"`
	// Liveness (0.131.0): the ceiling the run executed under, the stall
	// allowance it was under when it ended (or was ended), and its last
	// progress event. A `stalled:` or `ceiling` reason reads against these.
	CeilingSec        int   `json:"ceiling_sec,omitempty"`
	StallAllowanceSec int   `json:"stall_allowance_sec,omitempty"`
	LastProgressMs    int64 `json:"last_progress_ms,omitempty"`
	// Final-budget fit (0.122.1, register D-95). FinalBudgetFit is the
	// final-answer completion budget the run actually opened at once the
	// REMAINING wall was taken into account — never above the configured rule
	// (4× the step budget, cap 8,192), floored at 1,024; BudgetNote is the
	// arithmetic ("final 8192 → 3592 to fit 900 s at 15.0 tok/s (split with the
	// output_schema re-pack)"). Both absent when the seat has no measured rate
	// or the configured budget fitted as it was: an un-narrowed run must not
	// publish a narrowing note. Measured 2026-09-14 on the <node-c> 4B seat: a
	// schema contract's 8,192-token final plus its re-pack owed ≈ 1,420 s
	// against a 900 s wall, and hit the wall instead of answering.
	FinalBudgetFit int    `json:"final_budget_fit,omitempty"`
	BudgetNote     string `json:"budget_note,omitempty"`
	// FinalReissue names the re-issue a cut final earned — "list_cap" is the
	// only shape (D-95): the final turn asked once more, thinking off, at the
	// same budget, with the schema's own list caps spelled out. Present whether
	// or not it then succeeded, so a first cut and a second are distinguishable
	// without opening calls[].
	FinalReissue string `json:"final_reissue,omitempty"`
	// ContentionWaitSec is the wall this contract spent waiting on a peer-held
	// seat (seatwait: llama-swap 429 / 503 not-ready / 500 src=llama-swap).
	// Counted, never silent: the number that says whether the fix traded
	// defers for latency. Omitted when zero; a pre-0.111 node's result reads as
	// "not measured".
	ContentionWaitSec float64 `json:"contention_wait_sec,omitempty"`
	// QueuedMs (0.143.0, ADR 0061) is the wall this contract's requests spent
	// in the liveness monitor's busy hold: silent while the seat's ENGINE kept
	// working for other requests (its queue, a shared or throttled card, a
	// preemption). That is contention the run waited out instead of a stall
	// kill. Omitted when zero; a pre-0.143 node's result reads as "not
	// measured".
	QueuedMs int64 `json:"queued_ms,omitempty"`
	// AdmissionWaitSec is the pre-flight spent BEFORE the wall started
	// (RunAgentTask's admission gate): waiting for llama-swap to finish another
	// model's swap and, since 0.115.11, loading the seat itself when it was not
	// resident (the cold-load warm-up). Zero = omitted = nothing was swapping,
	// the seat was already loaded, or the gate is disabled.
	AdmissionWaitSec float64 `json:"admission_wait_sec,omitempty"`
	// AdmissionNote names what the admission gate could NOT settle or what it
	// did — a probe failure (fail-open), a spent budget, the seat's cold load
	// ("cold load Ns outside the wall"), or a warm-up llama-swap never
	// confirmed — so a wire reader can tell "nothing was swapping" from "the
	// gate could not tell" from "the seat was loaded here".
	AdmissionNote string `json:"admission_note,omitempty"`
	// CtxWindowNote is the served-window resolver's own line for this run:
	// which window the loop budgeted against and WHERE it came from — the live
	// probe, this box's configured agent_ctx_tokens, or the conservative
	// fallback. Both doors used to discard it, so an 8,192-token run on a
	// 131,072-token seat looked identical on the wire to a correct one, and the
	// only symptom was a task that compacted for no reason. Empty = a run old
	// enough not to report it.
	CtxWindowNote string `json:"ctx_window_note,omitempty"`
	// CoherenceNote reports the post-warm SEAT COHERENCE probe (register
	// D-118): one ≤ 96-token completion, charged to admission, that asks the
	// seat to call read_file and answer DONE. Empty = the probe did not run
	// (policy "off", a warm seat under the default "cold" policy, no admission
	// budget left, or a pre-D-118 node). Non-empty on every run where it DID
	// run — coherent, inconclusive, or broken — so a wire reader can tell "the
	// seat answered sanely" from "nobody asked".
	//
	// A broken verdict is also a defer: class `infrastructure`, reason prefixed
	// IncoherentSeatReason, before the wall ever starts.
	CoherenceNote string `json:"coherence_note,omitempty"`
	// SeatRecoveries (ADR 0066) is how many times this run's seat went
	// down under it and the run waited for the seat and re-issued the failed
	// step instead of ending — the transcript is the loop's, so nothing done so
	// far was lost. SeatDownWaitSec is the wall the run spent waiting for a
	// downed seat (from the moment the seat was called down to its recovery or
	// to the wait running out); a delegator credits it back to the contract's
	// budget when it re-places a `seat down:` defer, because time spent on a
	// dead seat is not time the contract worked. Both omitted when zero; a
	// result from a node without ADR 0066 reads as "not measured".
	SeatRecoveries  int     `json:"seat_recoveries,omitempty"`
	SeatDownWaitSec float64 `json:"seat_down_wait_sec,omitempty"`

	// --- A1 config pinning (0.81.0, Tier 2 of the Phase 2 re-aim). Stamped by
	// runAgentTask only when the seat DEMONSTRABLY SERVED this run (the loop
	// completed its chat traffic) — a config/infrastructure defer that fired
	// before any model call carries no pins, because probing /props on a
	// non-resident seat would cold-start a model as a telemetry side effect.
	// All omitempty: a pre-0.81 node's result decodes with every pin empty,
	// which readers MUST treat as "unknown config — refuse to pair", never as
	// a pinned value (same additive rule as DeferClass above).
	//
	// Two halves, deliberately: SeatConfig* pins the SERVER (weights, quant,
	// build, window, template, server sampler defaults) via agent.ProbeSeatPin;
	// HarnessVersion + HarnessBuildSHA256 pin the REQUEST-side code (per-call
	// temperature, the re-pack's enable_thinking:false, profile toolsets) —
	// the side the 2026-08-17 corpus-invalidating defect actually lived on.
	HarnessVersion     string `json:"harness_version,omitempty"`
	HarnessBuildSHA256 string `json:"harness_build_sha256,omitempty"`
	SeatConfigSHA256   string `json:"seat_config_sha256,omitempty"`
	SeatConfigBasis    string `json:"seat_config_basis,omitempty"`
	// ResponseShape (0.115.13, register D-45) is the seat's OBSERVED answer
	// shape on this run — which wire key carried hidden reasoning (`reasoning`
	// on vLLM, `reasoning_content` on llama.cpp, none), whether reasoning
	// tokens were reported, how many tool calls parsed, how many completions
	// ran. The pin above says what the seat IS; this says how it answered —
	// the two seat facts (parser mismatch 2026-09-04, reasoning-key blind spot
	// 2026-09-10) the corpus could not show. Omitempty: absent when no
	// completion ran or on a pre-0.115.13 node.
	ResponseShape string `json:"response_shape,omitempty"`

	// --- Node-side prefill accounting (T2-B), previously ledger-only. The
	// node's ledger row already carried these; the DELEGATOR could not see
	// them, so the standing delegation-log corpus recorded a remote run's
	// prefill economics nowhere ("computed then discarded", the Tier 1 defect
	// class). Zero values are omitted — a pre-0.81 node's result reads as
	// "not measured", never as "zero prefill".
	PrefillSteps  int     `json:"prefill_steps,omitempty"`
	PrefillTokens int64   `json:"prefill_tokens,omitempty"`
	CacheTokens   int64   `json:"cache_tokens,omitempty"`
	PrefillMS     float64 `json:"prefill_ms,omitempty"`
	// PrefillSource: "timings" | "usage" | "mixed" -- which server accounting the
	// four counts came from (a vLLM seat has usage only, so no prefill_ms).
	PrefillSource string `json:"prefill_source,omitempty"`

	// KV-slot retention (ADR 0100): what the node-side save/restore did for this run. Flat kvslot_* fields, omitted when
	// the node attached no store. KVSlotRestore is the run-start restore judged on the next completion ("hit", "miss",
	// "skip:<reason>"; empty = none attempted); KVSlotAdmit the presence-admission verdict when none was.
	KVSlotRestore          string `json:"kvslot_restore,omitempty"`
	KVSlotRestoredTokens   int    `json:"kvslot_restored_tokens,omitempty"`
	KVSlotRestoreMS        int64  `json:"kvslot_restore_ms,omitempty"`
	KVSlotAdmit            string `json:"kvslot_admit,omitempty"`
	KVSlotSaves            int    `json:"kvslot_saves,omitempty"`
	KVSlotSavedBytes       int64  `json:"kvslot_saved_bytes,omitempty"`
	KVSlotToolWaitSaves    int    `json:"kvslot_toolwait_saves,omitempty"`
	KVSlotToolWaitRestores int    `json:"kvslot_toolwait_restores,omitempty"`
	KVSlotToolWaitHits     int    `json:"kvslot_toolwait_hits,omitempty"`

	// --- Context-pager gate and compaction passes. The loop measures both and
	// the wire dropped them, so the delegation log could not say how often the compaction
	// ladder ran or whether the seat fetched back what it evicted. A POINTER with omitempty:
	// the key is absent on a node that predates the field and on a run that never reached
	// the loop, and PRESENT (zeros included) on every run the loop returned from, a
	// write-class deferral included, so a reader separates "not recorded" from "recorded,
	// nothing happened".
	Pager *AgentPager `json:"pager,omitempty"`

	// --- Step trace (ADR 0036, 0.113.22). One entry per tool call the loop
	// handled: tool, fate, how much the model read, which environment rule
	// decided. Bounded by max_steps × calls-per-step, no transcript bytes.
	// This is what the corpus lacked for a per-step diagnosis (2026-09-07: 51
	// of 58 failed 4B rows stop at exactly 2 steps with empty schema fields,
	// and the corpus could not say what those two steps did). Omitempty: a
	// pre-0.113.22 node's result reads as "no trace", never as "no calls".
	Trace []AgentTraceStep `json:"trace,omitempty"`
	// --- The write door (0.122.0, register D-06). Present only on a contract
	// that opened it. Diff is the unified diff of everything that changed under
	// write_root during the run, a/ and b/ prefixed so it applies with
	// `git apply -p1`; DiffFiles lists the touched paths in the same order the
	// diff renders them. The harness applies NEITHER — reviewing and applying
	// the change is the caller's job, and that is the whole safety story of
	// letting a 4B write anything at all.
	//
	// WriteNote says what the door did when there is no diff to read: the node
	// has not opted in, the write set broke a cap, nothing was written. Absent
	// on a read-only contract, which is how a reader tells "no write door" from
	// "write door, nothing written".
	Diff      string   `json:"diff,omitempty"`
	DiffFiles []string `json:"diff_files,omitempty"`
	WriteNote string   `json:"write_note,omitempty"`
	// RulesFired counts environment-rule hits on this run (0 = none / no table).
	RulesFired int `json:"rules_fired,omitempty"`
	// SetupRan counts the contract's setup actions (agentsetup.go) that were
	// EXECUTED before the model's first turn (committed or failed — a refused,
	// unknown-tool or over-budget action is not counted; the trace's setup
	// entries carry the per-action status). 0 on a node that predates the
	// field, so a mixed-version fleet shows where the replay did not happen.
	SetupRan int `json:"setup_ran,omitempty"`
	// Calls (0.115.8, D-47): one entry per planner completion — finish reason,
	// completion and reasoning tokens, visible and hidden chars, tool-call
	// count, whether thinking was off. Set before the defer branches, on every
	// result shape, so a starved run's arithmetic is in the corpus rather than
	// reconstructed from token totals. Omitempty: a pre-0.115.8 node emits none.
	Calls []AgentCallRecord `json:"calls,omitempty"`
	// Placed (ADR 0052, 0.116.0) is the placement decision the node made for
	// this run — layer, seat, device pin and the reason, or the guard that
	// refused on a defer. nil and omitted on a non-composite node, so a
	// pre-0.116 node's result and a plain box's result are byte-identical;
	// a reader treats nil as "one implicit layer", never as "unplaced".
	Placed *Placed `json:"placed,omitempty"`
}

// AgentCallRecord is one planner completion as the corpus keeps it (the wire
// projection of agent.CallRecord). No transcript bytes — counts only.
type AgentCallRecord struct {
	Step             int    `json:"step"`
	MaxTokens        int    `json:"max_tokens"`
	FinishReason     string `json:"finish_reason,omitempty"`
	CompletionTokens int    `json:"completion_tokens,omitempty"`
	ReasoningTokens  int    `json:"reasoning_tokens,omitempty"`
	ContentChars     int    `json:"content_chars,omitempty"`
	ReasoningChars   int    `json:"reasoning_chars,omitempty"`
	ToolCalls        int    `json:"tool_calls,omitempty"`
	ThinkingOff      bool   `json:"thinking_off,omitempty"`
	ReasoningKey     string `json:"reasoning_key,omitempty"`
	ForcedFinal      bool   `json:"forced_final,omitempty"`
	// Ms (0.115.21): the client-measured wall of the completion.
	Ms int64 `json:"ms,omitempty"`
	// Sampling (0.123.3, D-95b) is the EFFECTIVE decoding policy of this
	// completion ("temperature=0" for the default). A measurement that cannot
	// prove which sampling ran is not a measurement. Omitempty: a node that
	// predates the field reports none, never "the default".
	Sampling string `json:"sampling,omitempty"`
}

// AgentRepackAttempt is one attempt of the node's structured re-pack as the
// corpus keeps it (register C-80): counts and a short clip of what the seat
// wrote, never the transcript.
type AgentRepackAttempt struct {
	// Attempt is the attempt's number, 1-based, in the order tried. A skipped
	// attempt carries the number it would have had.
	Attempt int `json:"attempt"`
	// Lane is how the request was constrained: "grammar" (a GBNF grammar on the
	// completion route), "json_schema" (a vLLM seat's structured_outputs) or
	// "chat" (the grammar-free chat route).
	Lane string `json:"lane"`
	// MaxTokens is the completion budget the request carried (0 when the attempt
	// was skipped). ClampedFrom is the budget it would have carried had the time
	// left in the wall not narrowed it (0 when it was not narrowed).
	MaxTokens   int `json:"max_tokens,omitempty"`
	ClampedFrom int `json:"clamped_from,omitempty"`
	// TokensOut is the completion tokens the seat generated for the attempt,
	// whether or not its answer was usable.
	TokensOut int `json:"tokens_out,omitempty"`
	// FinishReason is the engine's own ("stop", "length"); empty when no
	// completion came back.
	FinishReason string `json:"finish_reason,omitempty"`
	// Ms is the attempt's wall.
	Ms int64 `json:"ms,omitempty"`
	// Head and Tail are the first and last bytes of what the seat wrote, whitespace
	// kept: a run to the cap shows its shape here, a whitespace tail or a loop
	// included. Short answers carry the head only.
	Head string `json:"head,omitempty"`
	Tail string `json:"tail,omitempty"`
	// Skipped is true for an attempt that was never sent, and Why says why. On an
	// attempt that WAS sent, Why says how it failed (empty on the one that produced
	// the object).
	Skipped bool   `json:"skipped,omitempty"`
	Why     string `json:"why,omitempty"`
}

// ValidateContextClass accepts the closed vocabulary of the placement hint
// ("" or long). Shared by the contract validator and the MCP front doors so a
// caller that misspells it is told the same thing on every surface — a hint
// silently dropped would place a 200k-token contract on the default seat and
// fail it at the window, far from the typo.
func ValidateContextClass(s string) error {
	if s == "" || s == ContextClassLong {
		return nil
	}
	return fmt.Errorf("context_class %q is not one of \"\" or %q", s, ContextClassLong)
}

// ValidateThinking accepts the closed vocabulary of the planner think-block
// policy ("" / auto / on / off, case-insensitive). Shared by the contract
// validator and the config loader so both doors refuse the same strings.
func ValidateThinking(s string) error {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "", "auto", "on", "off":
		return nil
	}
	return fmt.Errorf("thinking %q: want auto, on or off", s)
}

// DecodeAgentContract reads one contract from r, tolerating unknown fields
// (roast delta 4), refusing any schema_version but AgentWireSchemaVersion,
// clamping MaxSteps/TimeoutSec into their remote ceilings (roast delta 5),
// then running the full Validate at the default transport cap
// (AgentContextMaxBytes). Errors here are caller mistakes — the fleet server
// maps them to 400s at ACK time, so a malformed contract dies with a clear
// reason before any model loads. A node that admits more inline context than
// the default (a composite box, config.AgentContextCapBytes()) decodes through
// DecodeAgentContractWithCap — otherwise a contract the delegator admitted at
// its own cap is refused at the remote's ACK and the remote's long seat is
// unreachable over the wire.
func DecodeAgentContract(r io.Reader) (AgentContract, error) {
	return DecodeAgentContractWithCap(r, AgentContextMaxBytes)
}

// DecodeAgentContractWithCap is DecodeAgentContract validating through
// ValidateWithCap(maxBytes) instead of the fixed default: same schema gate,
// same MaxSteps/TimeoutSec clamps, only the inline-context ceiling is the
// box's. A non-positive maxBytes falls back to the default cap exactly as
// ValidateWithCap does — an unset config never admits an unbounded context.
func DecodeAgentContractWithCap(r io.Reader, maxBytes int) (AgentContract, error) {
	var c AgentContract
	if err := json.NewDecoder(r).Decode(&c); err != nil {
		return AgentContract{}, fmt.Errorf("agent contract: %w", err)
	}
	if c.SchemaVersion != AgentWireSchemaVersion {
		return AgentContract{}, fmt.Errorf("agent contract: unsupported schema_version %d (this node speaks %d)", c.SchemaVersion, AgentWireSchemaVersion)
	}
	// Ceilings CLAMP rather than reject: an over-ask is an intent mismatch,
	// not a malformed contract — the delegator asked for more loop than a
	// remote seat is allowed to spend, and the answer is "you get the cap".
	if c.MaxSteps <= 0 {
		c.MaxSteps = AgentMaxStepsDefault
	} else if c.MaxSteps > AgentMaxStepsCap {
		c.MaxSteps = AgentMaxStepsCap
	}
	if c.TimeoutSec <= 0 {
		c.TimeoutSec = AgentTimeoutSecDefault
	} else if c.TimeoutSec > AgentTimeoutSecCap {
		c.TimeoutSec = AgentTimeoutSecCap
	}
	if err := c.ValidateWithCap(maxBytes); err != nil {
		return AgentContract{}, err
	}
	return c, nil
}

// Validate checks everything about a contract that does not depend on where
// it runs: required goal, depth sign, the closed context_class / layer
// vocabularies, context caps and doc-name hygiene, OutputSchema
// gbnf-compilability, and Acceptance DSL well-formedness. Both sides run it —
// the delegator before dispatch (fail before the network) and the node inside
// DecodeAgentContract (never trust the wire). It validates at the default
// transport cap (AgentContextMaxBytes); a box that admits more passes its own
// cap through ValidateWithCap.
func (c AgentContract) Validate() error { return c.ValidateWithCap(AgentContextMaxBytes) }

// ValidateWithCap is Validate with the inline-context cap chosen by the box
// (0.116.0). The cap is a parameter because it scales with the hardware: a
// composite box's config.AgentContextCapBytes() is min(2 MiB, largest layer
// seat window × 3), and at chars/3 a 256 KiB contract estimates ~87k tokens —
// a 163,840 window could never overflow, so behind the fixed constant both
// long seats would be dead code. Every other rule is box-independent and runs
// identically under both entry points. A non-positive maxBytes falls back to
// the default cap: tolerance is for vocabulary, never for resource ceilings,
// so a zero from an unset config must never admit an unbounded context.
func (c AgentContract) ValidateWithCap(maxBytes int) error {
	if maxBytes <= 0 {
		maxBytes = AgentContextMaxBytes
	}
	if strings.TrimSpace(c.Goal) == "" {
		return errors.New("agent contract: goal is required")
	}
	if c.Depth < 0 {
		return fmt.Errorf("agent contract: depth %d is negative", c.Depth)
	}
	if err := ValidateThinking(c.Thinking); err != nil {
		return fmt.Errorf("agent contract: %w", err)
	}
	if err := ValidateContextClass(c.ContextClass); err != nil {
		return fmt.Errorf("agent contract: %w", err)
	}
	if c.Layer != "" && !layerIDRe.MatchString(c.Layer) {
		return fmt.Errorf("agent contract: layer %q must match %s", c.Layer, layerIDRe)
	}
	if err := ValidateAgentSetupActions(c.SetupActions); err != nil {
		return err
	}
	if err := ValidateWriteRoot(c.WriteRoot); err != nil {
		return fmt.Errorf("agent contract: %w", err)
	}
	if err := ValidateBrowseHosts(c.AllowBrowse, c.BrowseHosts); err != nil {
		return fmt.Errorf("agent contract: %w", err)
	}
	if len(c.Context) > AgentContextMaxDocs {
		return fmt.Errorf("agent contract: %d context docs exceeds the max of %d", len(c.Context), AgentContextMaxDocs)
	}
	total := 0
	// Keyed on the NORMALIZED name, not the raw one: two names that differ only
	// by case or by trailing space/dot are distinct Go strings that name the
	// SAME file on Windows (and, for case, on macOS). Comparing raw strings let
	// {"notes.md"} and {"notes.md "} both through, and the second write then
	// shadowed the first — exactly the silent overwrite the check below exists
	// to prevent. Those shapes are ALSO rejected outright by validDocName; the
	// normalized key is the second layer, so no future relaxation there can
	// re-open shadowing here.
	seen := make(map[string]bool, len(c.Context))
	for i, d := range c.Context {
		if err := validDocName(d.Name); err != nil {
			return fmt.Errorf("agent contract: context doc %d: %w", i, err)
		}
		key := normalizeDocName(d.Name)
		if seen[key] {
			// Duplicates would silently overwrite each other at
			// materialization — the sub-agent would read ONE of them and
			// nobody would know which.
			return fmt.Errorf("agent contract: context doc name %q collides with an earlier doc (names that differ only by case or by trailing spaces/dots are the same file)", d.Name)
		}
		seen[key] = true
		total += len(d.Name) + len(d.Text)
	}
	if total > maxBytes {
		return fmt.Errorf("agent contract: context total %d bytes exceeds the %d-byte cap", total, maxBytes)
	}
	if len(c.OutputSchema) > 0 {
		if err := validateOutputSchema(c.OutputSchema); err != nil {
			return fmt.Errorf("agent contract: output_schema: %w", err)
		}
	}
	for i, a := range c.Acceptance {
		if _, err := ParseAcceptanceCheck(a); err != nil {
			return fmt.Errorf("agent contract: acceptance[%d]: %w", i, err)
		}
	}
	return nil
}

// validateOutputSchema confirms the schema compiles under the gbnf package's
// supported subset — the SAME path the extract task takes (internal/tasks
// buildExtract: properties map → gbnf.FromJSONSchema → require ≥1 field).
// This closes the wrong-valid-schema hole (roast delta 3): a schema that is
// valid JSON Schema but yields zero grammar fields would pass a naive check
// here and then defer on EVERY remote run, after the network round-trip and
// the loop budget were already spent.
func validateOutputSchema(raw json.RawMessage) error {
	var schema map[string]any
	if err := json.Unmarshal(raw, &schema); err != nil {
		return fmt.Errorf("not a JSON object: %w", err)
	}
	if len(gbnf.FromJSONSchema(schema)) == 0 {
		return errors.New("no gbnf-compilable properties (needs a \"properties\" map of string/number/integer/boolean/string-array/enum fields, and objects or arrays of objects, nested to any depth)")
	}
	return nil
}

// windowsDeviceNames is the set of legacy DOS device names Windows still
// resolves in EVERY directory. Opening one of these — by any case, with or
// without extensions — opens the DEVICE, not a file: a write to "NUL"
// succeeds and reads back empty, so a context doc named that way vanishes
// with no error anywhere. COM0/LPT0 are deliberately absent (not reserved),
// as are COM10+/LPT10+, so "com10.txt" stays an ordinary file.
var windowsDeviceNames = map[string]bool{
	"con": true, "prn": true, "aux": true, "nul": true,
	"com1": true, "com2": true, "com3": true, "com4": true, "com5": true,
	"com6": true, "com7": true, "com8": true, "com9": true,
	"lpt1": true, "lpt2": true, "lpt3": true, "lpt4": true, "lpt5": true,
	"lpt6": true, "lpt7": true, "lpt8": true, "lpt9": true,
}

// validDocName holds a ContextDoc name to flat-filename shape. Ban list, not
// allow list, kept minimal: separators and ".." are traversal, ":" is a
// Windows drive/ADS hazard ("C:evil" is drive-relative and escapes Join),
// and NUL truncates paths in C-heritage syscalls.
//
// The Windows-specific rules below are enforced on EVERY platform on purpose.
// A contract is a WIRE object: it is validated on the delegator and again on
// the receiving node, and those two can be different operating systems. A
// Linux-only check would accept a name the Windows node then swallows, which
// is the silent-data-loss shape this whole function exists to prevent — so the
// strictest platform's rules are the contract's rules.
func validDocName(name string) error {
	if name == "" {
		return errors.New("name is required")
	}
	if strings.ContainsAny(name, "/\\:\x00") {
		return fmt.Errorf("name %q must be a flat filename (no path separators, colons, or NUL)", name)
	}
	if name == "." || name == ".." {
		return fmt.Errorf("name %q is a directory reference", name)
	}
	// Trailing spaces and dots are STRIPPED by the Windows filesystem layer, so
	// "notes.md " and "notes.md" name one file while staying two distinct Go
	// strings — the proven bypass of the duplicate guard above.
	if trimmed := strings.TrimRight(name, " ."); trimmed != name {
		if trimmed == "" {
			return fmt.Errorf("name %q is only spaces and dots", name)
		}
		return fmt.Errorf("name %q has a trailing space or dot (Windows strips those, so it would silently become %q)", name, trimmed)
	}
	// The device rule matches the stem — everything before the FIRST dot —
	// because "nul.md.txt" opens the null device just as "nul" does.
	stem := name
	if i := strings.Index(stem, "."); i >= 0 {
		stem = stem[:i]
	}
	if windowsDeviceNames[strings.ToLower(stem)] {
		return fmt.Errorf("name %q is a reserved Windows device name (writes to it succeed and read back EMPTY — the doc would vanish silently)", name)
	}
	return nil
}

// ValidateBrowseHosts holds a contract's browse grant to its envelope: with
// allow_browse, 1-32 bare host names (no scheme, port, path or wildcard); without
// it, no hosts at all (a host list that grants nothing is a caller mistake).
func ValidateBrowseHosts(allow bool, hosts []string) error {
	if !allow {
		if len(hosts) > 0 {
			return fmt.Errorf("browse_hosts is set but allow_browse is not")
		}
		return nil
	}
	if len(hosts) == 0 || len(hosts) > 32 {
		return fmt.Errorf("allow_browse needs 1-32 browse_hosts (an agent door is judged unattended for browse), got %d", len(hosts))
	}
	for _, h := range hosts {
		h = strings.TrimSpace(h)
		if h == "" || strings.ContainsAny(h, "/:*?@ \\") {
			return fmt.Errorf("browse_hosts entry %q must be a bare host name (no scheme, port, path or wildcard)", h)
		}
	}
	return nil
}

// ValidateWriteRoot holds a contract's write_root to a safe RELATIVE directory
// path. "" is the read-only default and always valid.
//
// The rules are the strictest platform's, applied on every platform, for the
// same reason validDocName's are: a contract is a WIRE object validated on the
// delegator and again on a node that may be a different operating system, so a
// Linux-only check would accept a path the Windows node then resolves somewhere
// else. os.Root is the real containment; this is the layer that refuses the
// shapes whose DAMAGE is done before os.Root ever sees them (a caller believing
// it scoped a write to one directory when it did not).
func ValidateWriteRoot(root string) error {
	if root == "" {
		return nil
	}
	if strings.ContainsAny(root, "\x00") {
		return fmt.Errorf("write_root %q contains NUL", root)
	}
	// Absolute / volume-qualified, decided WITHOUT filepath. filepath.IsAbs and
	// filepath.VolumeName answer for the platform the binary was built for, so
	// on a Linux node they read "C:/Windows" as an ordinary relative directory
	// and this guard passed it — found by CI on 2026-09-14, which is the whole
	// reason the rules are meant to be the strictest platform's ON EVERY
	// platform. A contract is validated on the delegator and again on a node
	// that may be a different OS; a check that changes its mind between them
	// is not a check.
	//
	// A colon is refused ANYWHERE, exactly as validDocName refuses it: it is a
	// Windows drive prefix ("C:x" is drive-relative and escapes a Join) and an
	// alternate-data-stream separator, and neither has a legitimate use in a
	// directory a contract asks to write under.
	if strings.HasPrefix(root, "/") || strings.HasPrefix(root, "\\") ||
		strings.Contains(root, ":") || filepath.IsAbs(root) || filepath.VolumeName(root) != "" {
		return fmt.Errorf("write_root %q must be RELATIVE to the run's read root with no drive letter (the executing node never sees the delegator's filesystem, so an absolute or volume-qualified path names nothing there)", root)
	}
	clean := path.Clean(strings.ReplaceAll(root, "\\", "/"))
	if clean == "." {
		return nil // the whole read root
	}
	if clean == ".." || strings.HasPrefix(clean, "../") {
		return fmt.Errorf("write_root %q escapes the read root", root)
	}
	// path.Clean above already collapsed empty and "." segments and folded
	// every interior "..", and a leading ".." was refused just now — so the
	// loop below only has to police the shapes Clean does NOT normalize away.
	for _, seg := range strings.Split(clean, "/") {
		if trimmed := strings.TrimRight(seg, " ."); trimmed != seg {
			return fmt.Errorf("write_root %q has a segment with a trailing space or dot (Windows strips those, so the door would open somewhere else than it reads)", root)
		}
		if strings.ToLower(seg) == ".git" {
			return fmt.Errorf("write_root %q points into a .git directory", root)
		}
		stem := seg
		if i := strings.Index(stem, "."); i >= 0 {
			stem = stem[:i]
		}
		if windowsDeviceNames[strings.ToLower(stem)] {
			return fmt.Errorf("write_root %q has the reserved Windows device name %q as a segment", root, seg)
		}
	}
	return nil
}

// normalizeDocName is the duplicate-detection key: two names that normalize
// alike would be ONE file on at least one platform the fleet runs on, so the
// contract must refuse the pair rather than let one shadow the other.
// Trailing spaces/dots go because Windows strips them; case folds because
// Windows and macOS filesystems are case-insensitive.
func normalizeDocName(name string) string {
	return strings.ToLower(strings.TrimRight(name, " ."))
}

// ---- Acceptance check DSL (roast delta 3) ----
//
// Acceptance is machine-checkable, delegator-side: free prose no longer
// counts toward the verifiability gate because nothing can EVALUATE prose
// before merging weak-node output. v1 vocabulary:
//
//	contains:<s>          output contains substring s
//	not_contains:<s>      output does not contain substring s
//	regex:<re>            output matches Go regexp re
//	min_items:<field>:<n> structured.<field> is an array with ≥ n items
//	nonempty:<field>      structured.<field> is present and non-empty
//	nonempty:<f1>|<f2>|…  at least ONE of the named fields is present and non-empty
//	diff_touches:<prefix> the write set holds a path starting with <prefix>
//	diff_max_files:<n>    the write set is NON-EMPTY and touches <= n files
//
// The any-of form of nonempty is the guard for "did the answer say anything at
// all": it passes when at least one named field has a value, by the SAME
// emptiness rules as the single form (null, "", [] and {} are empty; a present
// 0 or false is a value), and an absent field is empty for its alternative.
// Names are exact (no trimming). An empty alternative (a||b, |a, a|) and a
// repeated name (a|a) are parse errors: the first is a typo, not a field, and
// the second cannot change the outcome. A single name is the one-field check as
// it always was, failure reasons included, and only nonempty alternates:
// min_items:<field>:<n> takes its field name literally. Evaluation is the
// delegator's alone; a node only PARSES a contract's acceptance when it ACKs
// it, and the parser accepted any non-empty argument after nonempty: before
// this form existed, so a node one release behind admits a contract that
// carries it unchanged.
//
// The two diff verbs read the run's write set (write_root, D-06). Both fail
// CLOSED on a read-only or empty write set, diff_max_files included: a cap
// assertion that passes because nothing was written would make a contract that
// verified nothing read as verified, which is the exact shape this DSL exists
// to refuse.
//
// The text verbs read the final assistant Output; when Output is empty and a
// Structured result exists they fall back to its raw bytes, so a schema-only
// result is still text-checkable. The field verbs REQUIRE Structured and
// fail closed without it — quality-first: an unmet precondition is a failed
// check, never a skipped one.
//
// contains:, regex: and not_contains: also take an optional AUTHORITY qualifier at
// the head of the argument (contains:@grounded:<s>, regex:@field=<name>:<re>,
// not_contains:@answer:<s>; acceptance_authority.go has the grammar and the
// levels). It is not a verb: the verb set above stays closed, a node one release
// behind still parses the line, and an unqualified check below behaves exactly as
// it always did.

// AcceptanceKind is the closed verb set of the v1 acceptance DSL.
type AcceptanceKind string

const (
	AccContains    AcceptanceKind = "contains"
	AccNotContains AcceptanceKind = "not_contains"
	AccRegex       AcceptanceKind = "regex"
	AccMinItems    AcceptanceKind = "min_items"
	AccNonempty    AcceptanceKind = "nonempty"
	// The write-door verbs (0.122.0, register D-06) read the RESULT'S WRITE
	// SET — the paths the seat actually changed — not its prose. They are the
	// only acceptance a write contract can carry that a talkative seat cannot
	// satisfy by talking.
	AccDiffTouches  AcceptanceKind = "diff_touches"
	AccDiffMaxFiles AcceptanceKind = "diff_max_files"
)

// AcceptanceCheck is one parsed acceptance assertion. Construct via
// ParseAcceptanceCheck — a zero AcceptanceCheck fails every Eval.
type AcceptanceCheck struct {
	Kind AcceptanceKind
	Arg  string // substring, or field name for the field verbs (the authority qualifier is not part of it)
	N    int    // min_items threshold
	// Authority is the level of an authority-qualified contains:, regex: or
	// not_contains: check (acceptance_authority.go); AuthNone for every other check.
	Authority Authority
	field     string // the structured field an AuthField check reads
	raw       string // the original DSL string, echoed in failure reasons
	re        *regexp.Regexp
}

// ParseAcceptanceCheck parses one DSL string. Unfalsifiable shapes are parse
// ERRORS, not no-ops: "contains:" matches everything and "min_items:f:0" can
// never fail, so accepting them would silently weaken the verifiability gate
// that Acceptance exists to enforce (a contract with only such checks would
// count as "verifiable" while verifying nothing).
func ParseAcceptanceCheck(s string) (AcceptanceCheck, error) {
	kind, rest, found := strings.Cut(s, ":")
	if !found {
		return AcceptanceCheck{}, fmt.Errorf("acceptance check %q: want <verb>:<args> with verb one of contains, not_contains, regex, min_items, nonempty", s)
	}
	rest, auth, field, qerr := splitAuthority(AcceptanceKind(kind), rest)
	if qerr != nil {
		return AcceptanceCheck{}, fmt.Errorf("acceptance check %q: %w", s, qerr)
	}
	c := AcceptanceCheck{Kind: AcceptanceKind(kind), Arg: rest, Authority: auth, field: field, raw: s}
	switch c.Kind {
	case AccContains:
		if rest == "" {
			return AcceptanceCheck{}, fmt.Errorf("acceptance check %q: empty substring matches everything", s)
		}
	case AccNotContains:
		if rest == "" {
			return AcceptanceCheck{}, fmt.Errorf("acceptance check %q: empty substring can never pass", s)
		}
	case AccRegex:
		if rest == "" {
			return AcceptanceCheck{}, fmt.Errorf("acceptance check %q: empty pattern matches everything", s)
		}
		re, err := regexp.Compile(rest)
		if err != nil {
			return AcceptanceCheck{}, fmt.Errorf("acceptance check %q: %w", s, err)
		}
		c.re = re
	case AccMinItems:
		// Split on the LAST colon so the count parses even if a field name
		// ever carries a colon (it should not — but the count is the
		// unambiguous tail either way).
		i := strings.LastIndex(rest, ":")
		if i < 0 {
			return AcceptanceCheck{}, fmt.Errorf("acceptance check %q: want min_items:<field>:<n>", s)
		}
		field, nstr := rest[:i], rest[i+1:]
		if field == "" {
			return AcceptanceCheck{}, fmt.Errorf("acceptance check %q: field name is required", s)
		}
		n, err := strconv.Atoi(nstr)
		if err != nil {
			return AcceptanceCheck{}, fmt.Errorf("acceptance check %q: %q is not an integer", s, nstr)
		}
		if n < 1 {
			return AcceptanceCheck{}, fmt.Errorf("acceptance check %q: a minimum of %d can never fail", s, n)
		}
		c.Arg, c.N = field, n
	case AccNonempty:
		if rest == "" {
			return AcceptanceCheck{}, fmt.Errorf("acceptance check %q: field name is required", s)
		}
		if strings.Contains(rest, "|") {
			named := map[string]bool{}
			for _, name := range strings.Split(rest, "|") {
				if name == "" {
					return AcceptanceCheck{}, fmt.Errorf("acceptance check %q: empty alternative (want nonempty:<f1>|<f2> with every name filled in)", s)
				}
				if named[name] {
					return AcceptanceCheck{}, fmt.Errorf("acceptance check %q: field %q is named twice", s, name)
				}
				named[name] = true
			}
		}
	case AccDiffTouches:
		if rest == "" {
			return AcceptanceCheck{}, fmt.Errorf("acceptance check %q: empty path prefix matches every write", s)
		}
		// Normalized once, here, so a Windows-authored contract
		// ("internal\foo") matches a diff whose paths are always slashed.
		c.Arg = strings.ReplaceAll(rest, "\\", "/")
	case AccDiffMaxFiles:
		n, err := strconv.Atoi(rest)
		if err != nil {
			return AcceptanceCheck{}, fmt.Errorf("acceptance check %q: %q is not an integer", s, rest)
		}
		if n < 0 {
			return AcceptanceCheck{}, fmt.Errorf("acceptance check %q: a negative file count is not a bound", s)
		}
		c.Arg, c.N = "", n
	default:
		return AcceptanceCheck{}, fmt.Errorf("acceptance check %q: unknown verb %q (want contains, not_contains, regex, min_items, nonempty, diff_touches, diff_max_files)", s, kind)
	}
	return c, nil
}

// Pattern returns the compiled regex for an AccRegex check (nil for every
// other kind, and for a zero AcceptanceCheck). Exposed so consumers that
// analyze checks — the intake lint — reuse the parse-time compilation instead
// of recompiling, which would re-introduce a can-never-fail error branch
// whose correctness silently depends on staying dead.
func (c AcceptanceCheck) Pattern() *regexp.Regexp { return c.re }

// Fields returns the structured fields the check reads, in the order named:
// one for min_items and for a single-name nonempty, one per alternative for the
// any-of nonempty, one for a contains, regex or not_contains qualified
// @field=<name>:, and none for every verb that reads no field (an unqualified
// contains, regex or not_contains, the @answer: and @grounded: qualifiers,
// diff_*). Exposed so the schema helpers (AcceptedFields) read the check the way
// Eval does instead of splitting the argument a second time.
func (c AcceptanceCheck) Fields() []string {
	if c.field != "" {
		return []string{c.field} // an AuthField check reads exactly the field it names
	}
	switch c.Kind {
	case AccMinItems:
		if c.Arg != "" {
			return []string{c.Arg}
		}
	case AccNonempty:
		if c.Arg != "" {
			return strings.Split(c.Arg, "|")
		}
	}
	return nil
}

// Eval runs the check against a result. reason is empty exactly when pass is
// true; on failure it names the check and what was observed, because these
// reasons surface verbatim in the delegator's merge decision and the
// delegation ledger — "failed" without a why is unactionable telemetry.
func (c AcceptanceCheck) Eval(res AgentWireResult) (pass bool, reason string) {
	if c.Authority != AuthNone {
		// A qualified check is graded by Grade; Eval has no context documents, so a
		// grounded check can never close here, and an unknown is not a pass.
		o := c.gradeQualified(res, nil)
		return o.Verdict == VerdictPass, o.Reason
	}
	structured, output := res.Structured, res.Output
	switch c.Kind {
	case AccContains:
		if strings.Contains(evalText(structured, output), c.Arg) {
			return true, ""
		}
		return false, fmt.Sprintf("%s: %q not found in output", c.raw, c.Arg)
	case AccNotContains:
		if !strings.Contains(evalText(structured, output), c.Arg) {
			return true, ""
		}
		return false, fmt.Sprintf("%s: forbidden %q found in output", c.raw, c.Arg)
	case AccRegex:
		if c.re != nil && c.re.MatchString(evalText(structured, output)) {
			return true, ""
		}
		return false, fmt.Sprintf("%s: pattern did not match output", c.raw)
	case AccMinItems:
		field, reason := structuredField(structured, c.Arg, c.raw)
		if reason != "" {
			return false, reason
		}
		var items []json.RawMessage
		if err := json.Unmarshal(field, &items); err != nil {
			return false, fmt.Sprintf("%s: field %q is not an array", c.raw, c.Arg)
		}
		if len(items) < c.N {
			return false, fmt.Sprintf("%s: field %q has %d items, want ≥ %d", c.raw, c.Arg, len(items), c.N)
		}
		return true, ""
	case AccNonempty:
		if strings.Contains(c.Arg, "|") {
			return anyNonempty(structured, c.Fields(), c.raw)
		}
		field, reason := structuredField(structured, c.Arg, c.raw)
		if reason != "" {
			return false, reason
		}
		return nonemptyValue(field, c.Arg, c.raw)
	case AccDiffTouches:
		if len(res.DiffFiles) == 0 {
			return false, fmt.Sprintf("%s: the run produced NO write set (no write_root, or nothing was written)", c.raw)
		}
		for _, f := range res.DiffFiles {
			if strings.HasPrefix(f, c.Arg) {
				return true, ""
			}
		}
		return false, fmt.Sprintf("%s: no changed path starts with %q (changed: %s)", c.raw, c.Arg, strings.Join(res.DiffFiles, ", "))
	case AccDiffMaxFiles:
		if len(res.DiffFiles) == 0 {
			return false, fmt.Sprintf("%s: the run produced NO write set (no write_root, or nothing was written)", c.raw)
		}
		if len(res.DiffFiles) > c.N {
			return false, fmt.Sprintf("%s: the run changed %d files, want <= %d (changed: %s)", c.raw, len(res.DiffFiles), c.N, strings.Join(res.DiffFiles, ", "))
		}
		return true, ""
	}
	return false, fmt.Sprintf("%s: unknown check (not built by ParseAcceptanceCheck?)", c.raw)
}

// evalText picks what the text verbs read: the final assistant Output, or the
// raw structured bytes when Output is empty (a schema-only result must still
// be checkable — an empty target would make contains: unpassable and
// not_contains: vacuously green, both wrong).
func evalText(structured json.RawMessage, output string) string {
	if output == "" && len(structured) > 0 {
		return string(structured)
	}
	return output
}

// structuredField pulls one top-level field out of the structured result,
// with a precise failure reason at each layer (absent result / non-object /
// absent field). v1 addresses top-level fields only — the gbnf subset only
// produces flat objects anyway, so nesting cannot occur in a validated result.
func structuredField(structured json.RawMessage, name, raw string) (json.RawMessage, string) {
	obj, reason := structuredObject(structured, raw)
	if reason != "" {
		return nil, reason
	}
	field, ok := obj[name]
	if !ok {
		return nil, fmt.Sprintf("%s: field %q absent from structured output", raw, name)
	}
	return field, ""
}

// structuredObject decodes the structured result into its top-level fields,
// with the failure reason of each layer that is shared by every field verb
// (absent result / not an object). The any-of nonempty reads the object once
// through it, so its two precondition failures are the single-name check's
// reasons word for word.
func structuredObject(structured json.RawMessage, raw string) (map[string]json.RawMessage, string) {
	if len(structured) == 0 {
		return nil, fmt.Sprintf("%s: no structured output to check", raw)
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(structured, &obj); err != nil {
		return nil, fmt.Sprintf("%s: structured output is not a JSON object", raw)
	}
	return obj, ""
}

// anyNonempty is the any-of form of nonempty: it passes when at least one of
// the named fields is present and non-empty. A missing or unparseable object
// fails with the single-name check's reason (structuredObject). Otherwise the
// failure is ONE string that names the check and says, field by field, why
// each is empty or absent: these reasons surface verbatim in the delegator's
// merge decision and the ledger, and "none of them" without the why is
// unactionable.
func anyNonempty(structured json.RawMessage, names []string, raw string) (bool, string) {
	obj, reason := structuredObject(structured, raw)
	if reason != "" {
		return false, reason
	}
	why := make([]string, 0, len(names))
	for _, name := range names {
		field, ok := obj[name]
		if !ok {
			why = append(why, fmt.Sprintf("field %q is absent", name))
			continue
		}
		empty := emptiness(field)
		if empty == "" {
			return true, ""
		}
		why = append(why, fmt.Sprintf("field %q is %s", name, empty))
	}
	return false, fmt.Sprintf("%s: none of the fields is present and non-empty (%s)", raw, strings.Join(why, "; "))
}

// nonemptyValue decides emptiness by JSON kind: null and "" and [] and {}
// are empty; a present scalar — INCLUDING 0 and false — is a value.
// nonempty guards against omission, not against zero: a count of 0 is an
// answer, an absent count is a non-answer.
func nonemptyValue(field json.RawMessage, name, raw string) (bool, string) {
	if empty := emptiness(field); empty != "" {
		return false, fmt.Sprintf("%s: field %q is %s", raw, name, empty)
	}
	return true, ""
}

// emptiness is the one place the emptiness rules live, shared by the one-field
// and the any-of nonempty: it names what makes a present field empty ("null",
// "an empty string", "an empty array", "an empty object") and returns "" when
// the field is a value.
func emptiness(field json.RawMessage) string {
	trimmed := strings.TrimSpace(string(field))
	switch {
	case trimmed == "" || trimmed == "null":
		return "null"
	case strings.HasPrefix(trimmed, `"`):
		var s string
		if err := json.Unmarshal(field, &s); err != nil || s == "" {
			return "an empty string"
		}
	case strings.HasPrefix(trimmed, "["):
		var items []json.RawMessage
		if err := json.Unmarshal(field, &items); err != nil || len(items) == 0 {
			return "an empty array"
		}
	case strings.HasPrefix(trimmed, "{"):
		var obj map[string]json.RawMessage
		if err := json.Unmarshal(field, &obj); err != nil || len(obj) == 0 {
			return "an empty object"
		}
	}
	return ""
}
