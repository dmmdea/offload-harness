package fleetnode

import (
	"encoding/json"
	"math"
	"net/http"
	"strings"
	"time"

	"github.com/dmmdea/offload-harness/internal/backendchain"
	"github.com/dmmdea/offload-harness/internal/core"
	"github.com/dmmdea/offload-harness/internal/gpuactivity"
	"github.com/dmmdea/offload-harness/internal/gpulease"
	"github.com/dmmdea/offload-harness/internal/mediacap"
	"github.com/dmmdea/offload-harness/internal/placement"
	"github.com/dmmdea/offload-harness/internal/seatrate"
	"github.com/dmmdea/offload-harness/internal/servedwindow"
	"github.com/dmmdea/offload-harness/internal/storesteward"
)

// healthPayload is CONTRACT.md v2's health shape, field for field.
type healthPayload struct {
	NodeID        string `json:"node_id"`
	SchemaVersion int    `json:"schema_version"`
	GpuVendor     string `json:"gpu_vendor"`
	GpuArch       string `json:"gpu_arch"`
	// Backends lists the serving backends this node serves, primary first
	// (["vulkan","cpu"] on a dual-route node); a caller picks a route by seat id
	// (`gemma4-e2b` vs `gemma4-e2b-cpu`). Additive + omitempty (ADR 0054).
	Backends []string `json:"backends,omitempty"`
	// LaneBackends and SeatBackends are the per-lane and per-seat active_backend report
	// (internal/backendchain): which serving ENGINE (llama.cpp, vllm, rkllm, ...) is answering, the
	// ordered chain it was picked from, how deep the probe went and why. They are NOT `backends` (the
	// hardware tags above, unchanged). Additive + omitempty, and absent until the first background read
	// lands: a reader takes an absent key as unknown, never as "none".
	LaneBackends []backendchain.Entry `json:"lane_backends,omitempty"`
	SeatBackends []backendchain.Entry `json:"seat_backends,omitempty"`
	// KVSlot is true when this node renders a slot directory and answers the
	// /fleet/kvslot/save|restore lane (ADR 0056 Layer 2).
	KVSlot bool `json:"kvslot,omitempty"`
	// Accelerators is the installer-manifest additive-device list (ADR 0024),
	// without the local-only devices (register E-08). Additive + omitempty: a
	// node with none emits a byte-identical payload.
	Accelerators []string `json:"accelerators,omitempty"`
	// AcceleratorTelemetry is the compact card telemetry of each advertised device that has any
	// (today the Axera card): temperature, loads, clocks, PCIe link, card memory, process count and
	// whether its sidecar is up, sourced from the sidecar's /health or a one-shot launcher probe and
	// cached 15 s off the request path. Absent for a node with none; a device with no reading yet is
	// absent, never zeroed.
	AcceleratorTelemetry map[string]map[string]any `json:"accelerator_telemetry,omitempty"`
	VramTotalGb          float64                   `json:"vram_total_gb"`
	VramFreeGb           float64                   `json:"vram_free_gb"`
	// GpuDevices is the full per-device breakdown behind VramTotalGb/
	// VramFreeGb's headline pick (nvidia-smi multi-device source only — see
	// HeadlineDevice for the largest-total-wins rule those two fields apply).
	// Additive: VramTotalGb/VramFreeGb keep their existing meaning for every
	// node unchanged. Omitted entirely (not an empty array) when the snapshot
	// source can't enumerate devices, so "no gpu_devices key" unambiguously
	// means "single-device source" — the exact shape every pre-fix node and
	// consumer already expects.
	GpuDevices []GPUDevice `json:"gpu_devices,omitempty"`
	// GpuUtilPct is the BUSIEST device's utilization (PAIR's multi-GPU rule,
	// adopted deliberately: the shared card is the one that matters). ALWAYS
	// present (never omitempty); when GpuUtilKnown is false, the value is 0
	// and meaningless. GpuUtilKnown is the validity flag: true means nvidia-smi
	// reported this, false means it was not queried or the query failed.
	GpuUtilPct   int  `json:"gpu_util_pct"`
	GpuUtilKnown bool `json:"gpu_util_known"`
	// WorkUtilPct answers a DIFFERENT question from GpuUtilPct and exists because
	// placement was asking the wrong one. GpuUtilPct is the busiest card on the
	// box, deliberately (the dashboard and the PAIR rule want exactly that), so it
	// counts the operator's desktop or game on the display card. WorkUtilPct is the
	// busiest card the harness can actually run a seat on — the display card is
	// skipped when gpuprobe.DisplayCardUUIDs can prove which one it is. That is the
	// figure a placement tie-break needs: on 2026-09-20 a node whose operator was
	// gaming read 33% while every card the harness could use sat at 0%.
	// WorkUtilKnown is its validity flag; a node that predates the field omits
	// both, and a consumer then falls back to GpuUtilPct.
	WorkUtilPct           int      `json:"work_util_pct"`
	WorkUtilKnown         bool     `json:"work_util_known"`
	SupportedTaskTypes    []string `json:"supported_task_types"`
	LoadableModelFamilies []string `json:"loadable_model_families"`
	// MediaRoutes (ADR 0077) is each file-backed media route this node derives from its own disk and
	// its verdict (CONFIGURED / NOT CONFIGURED / BOUND-BUT-MISSING), cached at most 60 s: the reason a
	// media task is absent from supported_task_types. Additive; a node that predates it omits the key,
	// which a reader takes as unknown, never as "none".
	MediaRoutes     []MediaRouteHealth `json:"media_routes,omitempty"`
	ModelFootprints []FootprintEntry   `json:"model_footprints"`
	// ImageFamilies are the bindings an image-gen payload's `family` can select
	// (ADR 0058), each with its license: a dispatcher routing brand work must skip
	// a family whose commercial_use is false, and read a null license as UNKNOWN.
	// Omitted on a node with no named families — the pre-0.134 shape.
	ImageFamilies []ImageFamily `json:"image_families,omitempty"`
	// ImageRecipes is what each ComfyUI image binding IS: the weight files with their sizes and content fingerprints, the resolved sampling,
	// the license a result is tagged with, and the digest a delegator matches and sends back as recipe_digest
	// (image_recipe.go, ADR 0082). Additive; omitted on a node with no ComfyUI binding that names a checkpoint, and
	// on a node that predates it, which a reader takes as "cannot be matched", never as "matches anything".
	ImageRecipes []ImageRecipeHealth `json:"image_recipes,omitempty"`
	// EditRecipes is the same for the generative-edit lane (edit_task.go): per edit family the node's CAPABILITY (graph, UNet, text
	// encoder, VAE and the set of LoRA files it holds, each with its content fingerprint), lane "edit", and the digest an asker
	// matches and sends back as recipe_digest on an image-edit media job. Per-request knobs are not in it. Additive; published
	// only by a node that lists image-edit in supported_task_types (an edit binding AND fleet_media_inputs), omitted otherwise
	// and on a node that predates it, which a reader takes as "cannot be matched".
	EditRecipes []ImageRecipeHealth `json:"edit_recipes,omitempty"`
	// MediaRecipes is what each video, animation and audio binding of this node names: the family, the weight files and how big each
	// is here (-1: not there), with no digest and no fingerprint in this release (media_recipes.go, ADR 0082 Amendment 3). Additive;
	// omitted on a node with no ComfyUI install (comfy_dir is no directory on it) and no sd.cpp video family, and on a node that
	// predates it, which a reader takes as unknown, never as "no weights".
	MediaRecipes []MediaRecipeHealth `json:"media_recipes,omitempty"`
	// RefineHonoured says this node's image-gen task carries `refine`: an explicit false reaches the pipeline and
	// skips the node's prompt refiner. A delegator that sends refine=false requires it, so a node that predates it
	// is a named miss instead of one that silently refines. Additive; published by a node that serves image-gen.
	RefineHonoured bool `json:"refine_honoured,omitempty"`
	// VoiceSamplingHonoured says this node's audio-gen task carries the voice sampling knobs (cfg_weight, exaggeration, temperature,
	// repetition_penalty, min_p, top_p) to the voice worker. A delegator that sends one requires it, so a node that predates it is a
	// named miss instead of one that renders the take with its own defaults. Additive; published by a node that serves audio-gen.
	VoiceSamplingHonoured bool `json:"voice_sampling_honoured,omitempty"`
	// QueueDepth keeps its ORIGINAL meaning and shape across the 0.100.0
	// backlog/concurrency split: accepted + running, i.e. every job this node
	// owns that has not reached a terminal state. Every existing reader (the
	// delegator's placement tie-break at internal/delegate/gate.go, the media
	// dispatcher in its own repo) keeps working unchanged.
	QueueDepth int `json:"queue_depth"`
	// The four fields below are the 0.100.0 ADDITIVE capacity advertisement.
	// They are always present (never omitempty) on purpose: 0 is a real,
	// meaningful value for each — zero jobs, or "unlimited" for a limit — so a
	// reader must be able to tell a published 0 from a pre-0.100.0 node that
	// publishes nothing at all. omitempty would collapse those two into the
	// same absent key, and "unlimited" and "unknown" route very differently.
	//
	// jobs_queued + jobs_running == queue_depth, always (QueueDepth is their
	// sum by construction).
	JobsQueued  int `json:"jobs_queued"`  // admitted, waiting for a worker
	JobsRunning int `json:"jobs_running"` // executing right now
	// JobsRunningCapped is the part of jobs_running that counts against max_concurrent_jobs (Jobs.CountsCapped):
	// the jobs an agent job that is still `accepted` is waiting behind. jobs_running counts every job on the
	// node, so a node with four renders running and four agent workers free reads "all busy" by that count,
	// and a delegator deciding whether a queued job is waiting for a worker (internal/delegate stayInLine)
	// needs this one. Additive and a pointer, so a published 0 is not an absent key; published with the agent
	// lane only, and absent on a node that predates it, which a delegator reads as unknown (register C16).
	JobsRunningCapped *int `json:"jobs_running_capped,omitempty"`
	// JobsAdmitting is the SUBSET of jobs_running whose worker has not started
	// generating yet: it is still in the run's admission phase — cordon, swap
	// pre-flight, warm, coherence probe — which the node budgets up to 300 s
	// for (register S-17). Those jobs hold a capped execution slot while the
	// card is idle, and `saturation.score` excludes them for exactly that
	// reason: a cordon-waiter holds no card, and a delegator ranking on a score
	// of 1.0 routes work AWAY from an idle box.
	//
	// Counted from the gpuactivity registry (ADR 0041) — the records this
	// process wrote for its own runs, phase "admission" — and NOT from the job
	// store, which knows a worker took the job but not what that worker is
	// waiting for. Absent = none (or a node that cannot resolve its registry),
	// which decodes to 0: the pre-0.127 reading.
	JobsAdmitting int `json:"jobs_admitting,omitempty"`
	// VisionCallsRunning is how many single-shot vision calls OTHER processes on this box have on a
	// seat right now (visionCallsRunning): work outside this node's job store, which the node shares
	// its cards with. Not part of jobs_running and read by no placement rule; the delegator's status
	// adds it to the node's in_flight. Absent = none, a node that predates the field, or a registry it
	// cannot read.
	VisionCallsRunning int `json:"vision_calls_running,omitempty"`
	// JobsWithdrawn / JobsReaped (ADR 0064) count the jobs this node took out of its
	// backlog without running them since the process started: a delegator withdrew
	// one, or the poll-lease reaper took one nobody was polling. Additive and
	// omitempty — a node that has taken nothing back publishes a byte-identical
	// payload — because the reaper is the one unattended state change the ADR makes,
	// and a default-on, time-based reaper is exactly the thing whose false positives
	// an operator has to be able to count. A drain's never-started marks are neither.
	JobsWithdrawn int `json:"jobs_withdrawn,omitempty"`
	JobsReaped    int `json:"jobs_reaped,omitempty"`
	// MaxConcurrentJobs is this node's execution limit (fleet_max_concurrent_jobs);
	// 0 = unlimited. MaxQueueDepth is its admission ceiling on queue_depth
	// (fleet_max_queue_depth); 0 = unlimited. A delegator could previously see
	// only how loaded a node was and never how much it could take — publishing
	// both limits is the point of the pair.
	//
	// Each is read from whatever actually ENFORCES it: the concurrency number
	// comes from the Jobs store (Jobs.MaxConcurrent), the admission number from
	// the config this handler's own gate consults. A store constructed with a
	// limit other than the config's would then be reported as it truly is,
	// rather than as the config wishes it were — health must never advertise a
	// capacity the node does not have.
	MaxConcurrentJobs int `json:"max_concurrent_jobs"`
	MaxQueueDepth     int `json:"max_queue_depth"`
	// HarnessVersion closes the node/repo drift gap: fleet drift used to be found
	// by hand, and a node several releases behind is debugged against known-fixed
	// bugs.
	HarnessVersion string `json:"harness_version,omitempty"`
	// ServingConfigSpecSHA256 / ServingConfigState are the rendered serving
	// config's provenance (K-02) -- NEW KEYS on this existing endpoint, not a new
	// bind and not a new route.
	//
	// The spec hash is the config's identity: the sha256 of the closed input set
	// it was rendered from (tier, render params, template, tier entry, harness
	// version). The state is this binary's verdict on it -- MATCH, STALE,
	// UNSTAMPED or HAND-EDITED -- computed by re-rendering from the node's own
	// embedded seeds. Fleet drift in the SERVING layer used to be found by
	// hand, one ssh at a time, and was not found at all when the config broke no
	// operator rule (ampere-16 served a 32768 window for weeks after the tier
	// table said 131072).
	//
	// Both are omitted together when serving_config_path is not configured, or
	// when the file cannot be read: an absent field means "this node does not
	// report", which must stay distinguishable from "this node reports MATCH".
	ServingConfigSpecSHA256 string `json:"serving_config_spec_sha256,omitempty"`
	ServingConfigState      string `json:"serving_config_state,omitempty"`
	// PowerProfile says whether the GPU power profile this node applies at boot took (register A-103): the answer
	// the doctor's power row gives, published so the delegator and offload_status can show it for every node. It
	// carries no path, host or card id, so a caller without the bearer reads it too. Additive and omitempty: a
	// node one release behind omits the key, which a reader takes as unknown, never as "no profile".
	PowerProfile *PowerProfileHealth `json:"power_profile,omitempty"`
	// GpuFaults is the driver's fault summary per card (gpu faults, read every 10 minutes in the background): facts,
	// which ADR 0096 lets placement weigh. It carries card uuids and buses (already on this payload) and counts, no
	// path, host or text, so a caller without the bearer reads it too. Additive and omitempty: absent means unknown
	// (a node one release behind, no reading yet, no NVIDIA card), never "no faults".
	GpuFaults *gpuactivity.FaultSummary `json:"gpu_faults,omitempty"`
	// Lease is this node's machine-wide GPU lease as gpulease reads it
	// (0.113.16). Published only when a lease is HELD; absent = the card is
	// unreserved (or the node predates the field — a delegator treats both as
	// eligible, exactly as before). A held TEXT lease makes the delegator skip
	// this node and makes this node's own /fleet/dispatch refuse new work with
	// a re-placeable 503 — the node stays up, keeps answering health, finishes
	// what it holds, and is never "dropped" from the fleet for a measurement.
	Lease *LeaseHealth `json:"lease,omitempty"`
	// Leases is every live lease, one entry each (plan P7; see leases.go). With card-scoped
	// leases several are live at once, each on its own cards, and the singular block above
	// describes only the worst of them. A delegator that reads this fences the node only for
	// the contracts whose seats sit on those cards; absent when no lease is held, and on a
	// node one release behind, which a reader takes as "read the singular block".
	Leases []LeaseEntry `json:"leases,omitempty"`
	// LeaseExclusive / LeaseDraining are the two lease facts a placement
	// actually needs and `busy` never carried: whether the reservation FENCES
	// the cards (no model may be loaded onto them for its duration) and whether
	// it is still draining the seat. `busy` is a verdict about DECLARED time —
	// it said "spoken for until 14:05" about a box whose cards were quiet, and
	// 47 measured contracts burned 300 s each on it. These two say what the
	// reservation is doing.
	//
	// Read from the same gpulease.Info the lease block is built from, published
	// only while a lease is held and only when true (omitempty): a node with no
	// lease, and every node one release behind, emits a byte-identical payload.
	// Top-level rather than inside `lease` so a reader that wants the fence
	// answer does not have to decode a nested block it otherwise ignores.
	LeaseExclusive bool `json:"lease_exclusive,omitempty"`
	LeaseDraining  bool `json:"lease_draining,omitempty"`
	// Saturation (0.113.18): always published; see SaturationHealth.
	Saturation *SaturationHealth `json:"saturation,omitempty"`
	// Store is the store steward's last status (0.113.16), published only when
	// fleet_store_root is configured.
	Store *storesteward.Status `json:"store,omitempty"`
	// VramReclaimableGb is how much VRAM this node can FREE by unloading its own
	// models — the number a scheduler actually needs. vram_free_gb under-counts a
	// warm node; vram_total_gb over-counts every node whose card is shared (the
	// measured workstation's desktop holds ~6.5 GiB that cannot be reclaimed at any
	// price). Both fields are OMITTED when unmeasured, so a consumer can tell
	// "nothing to reclaim" from "not known yet" and fall back to free VRAM.
	VramReclaimableGb *float64 `json:"vram_reclaimable_gb,omitempty"`
	// VramSchedulableGb is free + reclaimable: the headroom a job can actually get.
	VramSchedulableGb *float64 `json:"vram_schedulable_gb,omitempty"`
	// VramReclaimSource states HOW the number was reached, so a measured zero is
	// never mistaken for an unknown.
	VramReclaimSource string `json:"vram_reclaim_source,omitempty"`
	// ---- Agent lane advertisement (§S3, multi-node delegation) ----
	// All four fields are ADDITIVE and omitempty, so schema_version stays 1:
	// a node with the lane off — which includes every pre-0.65 node — emits a
	// byte-identical payload (pinned in TestHealthAgentFieldsAbsentWhenDisabled),
	// and the dispatcher decodes health loosely per FLEET-NODE.md, so old and
	// new nodes interoperate in both directions. Populated ONLY when
	// AgentLaneAdmissible says the lane is usable: the operator opted the node
	// in (fleet_agent_enabled — every tier binds an agent seat, so keying off
	// the seat's mere presence would advertise the lane fleet-wide overnight),
	// a seat resolves, AND the listener posture is one dispatch will accept.
	// These four fields are the ONLY ones a delegator reads, so an
	// advertisement dispatch would refuse is a mis-route, not a near miss.
	AgentSeat string `json:"agent_seat,omitempty"` // resolved planner seat (config.AgentPlannerModel)
	// AgentCtxTokens is the seat's serving ceiling — the delegator's placement gate does its ctx
	// arithmetic against this. It is what the harness believes the seat's ENGINE serves, never more than
	// is known (ADR 0106): the window the engine last reported, else the one the serving config states,
	// else the agent_ctx_tokens key (the tier's value). A key of 0 is never turned into an advertisement.
	// 0 = omitted = "ceiling unknown", which the gate reads as never-fits.
	AgentCtxTokens int `json:"agent_ctx_tokens,omitempty"`
	// AgentCtxSource names where AgentCtxTokens came from when it is not the key: "served",
	// "served-unconfirmed" or "serving_config". AgentCtxConfigured is the key's own value, published only
	// when it differs from what is advertised. Both are additive and omitted when the key is what is
	// advertised, so a node that knows nothing better answers as it always did.
	AgentCtxSource     string `json:"agent_ctx_source,omitempty"`
	AgentCtxConfigured int    `json:"agent_ctx_configured,omitempty"`
	// AgentResident is the CACHED roster verification (agentResidency): true
	// only when a probe inside the TTL window saw the seat in the llama-swap
	// roster. False/omitted until the first probe lands, and on probe failure.
	AgentResident bool `json:"agent_seat_resident,omitempty"`
	AgentEnabled  bool `json:"agent_enabled,omitempty"`
	// SeatBudget (0.117.2, register D-46 / H-04) is the completion budget
	// THIS node runs a contract at: a delegator's config does not travel with
	// the contract, so a caller that wants matched budgets across seats — the
	// standard quality instrument — has to read the executing node's. Additive,
	// omitted with the lane.
	SeatBudget *SeatBudgetHealth `json:"seat_budget,omitempty"`
	// SeatRate is the seat's remembered decode rate and cold load from this
	// node's seat-rates store (seatrate, 0.115.21), with the retry floor they
	// imply — what a delegator sizes a RETRY on this seat by, instead of the
	// first attempt's seat (D-46). nil until the seat has a sample.
	SeatRate *SeatRateHealth `json:"seat_rate,omitempty"`
	// SeatLoaded / SeatStarting are what llama-swap's /running says about the
	// agent seat as of the last background refresh: loaded at all, and loaded
	// but still LOADING (llama-swap holds `/upstream/<seat>/…` for the whole
	// load — 4m08s on the 27B TP2 seat — so "starting" is not "ready", register
	// D-92). A delegator can otherwise not tell a warm seat from one that will
	// make its first request pay a cold load.
	//
	// POINTERS, not bare bools: a read that FAILED must stay distinguishable
	// from a seat that is genuinely not loaded (absent ≠ idle, the rule the VRAM
	// snapshot and the reclaim verdict already follow), and `omitempty` on a
	// bool cannot express that. Both are set together from one /running read and
	// both are nil when it could not be read.
	//
	// The read is /running ONLY and never `/upstream/<seat>/…`, which would
	// LOAD an unloaded seat — register C-05, and the measured reason 54 status
	// probes each blocked ~186 s.
	SeatLoaded   *bool `json:"seat_loaded,omitempty"`
	SeatStarting *bool `json:"seat_starting,omitempty"`
	// RecentAgentWallSec is the MEDIAN wall of the last (up to) 8 agent jobs to
	// finish on this node, in seconds — the completion signal a node with no
	// seat_rate sample has no other way to publish (register S-36: without it a
	// fresh box is indistinguishable from a fast one, and placement has nothing
	// to rank on). The median, not the mean, so one 900-second outlier does not
	// redefine the node.
	//
	// Computed from the same job map /fleet/jobs walks — no probe, no clock, no
	// new state. Absent when this node has finished no agent job (a cold node
	// makes no claim about its speed).
	RecentAgentWallSec float64 `json:"recent_agent_wall_sec,omitempty"`
	// QueueWaitEstimateSec (register S-04) is queueWaitEstimateSec over the
	// CURRENT CAPPED backlog (Jobs.CountsCapped, NEVER the all-task-types
	// queue_depth published above — an uncapped media/stt/pipeline job never
	// waits behind max_concurrent_jobs, so mixing it in would inflate the
	// estimate for a node whose agent slots are genuinely idle) and
	// max_concurrent_jobs, using the same recent_agent_wall_sec sample
	// published above. The "queue full" 503's Retry-After header uses the
	// SAME formula, but this field is the RAW, UNBOUNDED value — Retry-After
	// additionally clamps to [5, 300] because it is an HTTP retry contract;
	// this field is a delegator's own placement signal, and a genuine 600s
	// estimate is more useful reported honestly than floored to 300. Reading
	// the two health fields together: absent QueueWaitEstimateSec with a
	// PRESENT RecentAgentWallSec means genuinely 0 (a worker is free right
	// now); both absent means unknown (no wall sample exists yet). 0 (a
	// worker is free, or no recent wall sample) is the honest answer and
	// omitempty hides it, exactly like RecentAgentWallSec's own "a cold node
	// makes no claim" rule. NOT gated to the agent lane: the capped backlog
	// spans every capped task type, and a media-only node with no agent
	// history simply never has a wall sample to estimate from.
	//
	// Consumed by internal/delegate (ADR 0063): it sizes the queue budget of a job
	// sent here (queueBudgetFor) and holds this node out of the deal, the
	// re-placement candidates and the capacity wait while a new job could not start
	// inside the caller's patience (startsWithinPatience).
	QueueWaitEstimateSec float64 `json:"queue_wait_estimate_sec,omitempty"`
	// NewJobWaitSec is how long a job submitted NOW waits for a worker: newJobWaitSec over the same
	// capped backlog and wall sample as QueueWaitEstimateSec, one slot deeper (that field is the wait of
	// the deepest job ALREADY queued, which a delegator pricing the job it is about to send under-
	// counts by one wall / workers). Additive: absent when the node cannot say (max_concurrent_jobs is
	// unlimited, or no agent job has finished yet, so there is no wall sample), and PRESENT - including
	// as 0 - whenever it can. A published 0 is not noise: it says "a worker is free", and a delegator
	// that finds the field absent derives the wait itself from jobs_running and jobs_queued, which count
	// every job on the node (an uncapped render included) and so read an idle agent lane as busy. A
	// delegator that predates the field ignores it and keeps reading queue_wait_estimate_sec as before,
	// and one that has it prefers it as-is, so no combination double-counts or loses a slot
	// (internal/delegate publishedStartWait).
	NewJobWaitSec *float64 `json:"new_job_wait_sec,omitempty"`
	// ServedModels is the CACHED roster name list — canonical ids AND every
	// alias (agentResidency.served, from swapclient.Roster.Names) —
	// refreshed on the same TTL/single-flight as AgentResident. Absent/empty
	// = UNKNOWN (cold cache, or the fetch failed) — never a stale list. A
	// later placement gate uses this to check a specific model is actually
	// hosted here, not just that the agent seat is resident; because this
	// list carries aliases too, an agent seat configured by its alias (the
	// normal shape) is found here, not just a seat configured by canonical
	// id.
	ServedModels []string `json:"served_models,omitempty"`
	// VisionModel is the vision lane's seat (0.116.0), published only when the
	// lane is admissible — the same moment "vision" appears in
	// supported_task_types. Additive + omitempty: a node without the lane
	// emits a byte-identical payload.
	VisionModel string `json:"vision_model,omitempty"`
	// VisionTasks is the subset of vqa / ocr / assess_image the vision seat serves
	// (config vision_tasks), published beside vision_model under the same lane-gated
	// rule. Additive and omitempty: absent = all three, which is what a node that
	// predates the field serves, so an older delegator and an older node both keep
	// today's behaviour. A delegator skips a node for a task it does not list.
	VisionTasks []string `json:"vision_tasks,omitempty"`
	// TextTasks is the subset of classify / extract this node's text lane serves
	// (config text_tasks), published only when the lane is admissible (the same moment
	// "text" appears in supported_task_types). Additive and omitempty: a node without the
	// lane, and every node that predates it, emits a byte-identical payload, and a
	// delegator never places a text task on a node that does not list it.
	TextTasks []string `json:"text_tasks,omitempty"`
	// ForecastModel is the alias of this node's bound forecast seat (config forecast_model),
	// published only when the lane is admissible (the same moment "forecast" appears in
	// supported_task_types). Additive and omitempty: a node without the lane, and every node that
	// predates it, emits a byte-identical payload.
	ForecastModel string `json:"forecast_model,omitempty"`
	// STTHQ says whether this node has an hq whisper model (stt_model_hq), and STTUploadMaxMB is
	// the largest audio upload POST /fleet/stt takes, MiB decoded (fleet_stt_upload_max_mb). Both
	// are published only when the upload door is admissible (the same moment "stt-upload" appears
	// in supported_task_types): an asker keys on them, so a node that predates the door publishes
	// neither and is never sent an upload. STTHQ is a pointer so false is published (a node that
	// has the door but no hq model) and an older node's absence stays distinguishable.
	STTHQ          *bool `json:"stt_hq,omitempty"`
	STTUploadMaxMB int   `json:"stt_upload_max_mb,omitempty"`
	// PairRelay (D26) says this node serves POST /fleet/pair-relay: a box with no PAIR identity of
	// its own can have its cards posted from here. Published exactly when the door would admit
	// (PairRelayAdmissible); omitted otherwise, so a node without it is byte-identical to before.
	PairRelay bool `json:"pair_relay,omitempty"`
	// AdmitScopes is fleet_admit_scopes: the caller scopes this node takes work from (X-Offload-Scope). Omitted
	// when the node admits every caller, so a node without the key is byte-identical to before.
	AdmitScopes []string `json:"admit_scopes,omitempty"`
	// StaleReads names the readings this payload served from their last known value because a fresh one was not ready
	// within the health handler's bound, each with the age of the value in ms (health_bounded.go). Omitted when every
	// reading is fresh, so a node that never lags is byte-identical to before. A reader treats a named part as
	// "as of age_ms ago", not as a failure.
	StaleReads []StaleRead `json:"stale_reads,omitempty"`
	// ChatLane says POST /fleet/chat will admit here (C-41b), published under
	// the same one-predicate rule as vision_model. It is what a delegator's
	// cascade lane reads to tell a FLEET NODE base from a plain llama-swap
	// base, and therefore whether to route a cascade call through this node's
	// bearer-gated door instead of a port it cannot reach. Additive,
	// lane-gated and omitempty: a node without the lane emits a
	// byte-identical payload.
	ChatLane bool `json:"chat_lane,omitempty"`
	// Tiers is every hardware tier this node is a COMPLETE instance of
	// (config `tiers`, ADR 0052): the composite box is a full blackwell-16
	// and a full blackwell-2x16 as well as the tier it installed as, and a
	// fleet that reads one row per box cannot see that. Additive, lane-gated
	// and omitempty: a plain node emits a byte-identical payload.
	Tiers []string `json:"tiers,omitempty"`
	// Layers is this node's device layers as the delegator must see them:
	// the declared spec of every layer and seat, which seats the roster
	// answers for, and the node's OWN admissibility verdict per layer. The
	// verdict travels because the display-card guards can only be read where
	// the card is; the delegator feeds it to the SAME placement table
	// (placement.FromRows + Decide) and the node re-checks at admission.
	// Built from cached reads only — the roster the residency refresh already
	// fetched, the VRAM snapshot the sampler already holds, the host sample —
	// so publishing it costs no probe and no exec inside the handler.
	Layers []placement.LayerRow `json:"layers,omitempty"`
	// ---- Host CPU/RAM (hostsample) ----
	// Emitted only when opts.Host is set AND its sample is Known. All three
	// carry omitempty, unlike GpuUtilPct/GpuUtilKnown (always-present):
	// there is no companion *Known flag here, so a genuine 0% HostCPUPct
	// with omitempty is acceptable ONLY because HostRAMTotalGb is never 0
	// when known and therefore serves as the presence signal for the group —
	// a reader must check host_ram_total_gb (or the key's mere presence)
	// before trusting host_cpu_pct as a real zero rather than an absent field.
	HostCPUPct         int     `json:"host_cpu_pct,omitempty"`
	HostRAMUsedGb      float64 `json:"host_ram_used_gb,omitempty"`
	HostRAMTotalGb     float64 `json:"host_ram_total_gb,omitempty"`
	HostRAMBlocked     bool    `json:"host_ram_blocked,omitempty"`
	HostRAMBlockReason string  `json:"host_ram_block_reason,omitempty"`
}

// withoutPrivateFields is the view of the health payload served to a caller that does not hold the bearer, on a
// node that has a token. Health stays open to them (a roster read has to work before it holds a credential, and a
// cascade lane reads it to learn whether a base is a fleet node), so what stays is what describes the node: its
// identity, versions, capacity, counts, lanes and model names. What goes is what is the operator's or a job's:
// the lease's free-text reason, the store steward's status (its root is a path on this node's disk), and the
// weight-file rows of the image, video, animation and audio bindings. The receiver is a copy; the full payload is
// not changed.
func (p healthPayload) withoutPrivateFields() healthPayload {
	p.ImageRecipes = nil
	p.EditRecipes = nil
	p.MediaRecipes = nil
	p.Store = nil
	if p.Lease != nil {
		l := *p.Lease
		l.Reason = ""
		p.Lease = &l
	}
	return p
}

// handleHealth assembles the contract health JSON from cached/cheap reads
// only. A missing snapshot (sampler never succeeded) is a FAILED probe → 503:
// emitting zeros would advertise a broken node as an empty GPU.
func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	if s.opts.Snapshot == nil {
		writeError(w, http.StatusServiceUnavailable, "vram snapshot unavailable")
		return
	}
	snap, ok := s.opts.Snapshot()
	if !ok {
		writeError(w, http.StatusServiceUnavailable, "vram snapshot unavailable")
		return
	}
	if time.Since(snap.At) > maxSnapshotAge {
		writeError(w, http.StatusServiceUnavailable, "vram snapshot stale")
		return
	}
	fps := []FootprintEntry{}
	if s.opts.Footprints != nil {
		if e := s.opts.Footprints(); e != nil {
			fps = e
		}
	}
	// The media tasks are advertised only while mediacap derives their route CONFIGURED (ADR 0077), and
	// that is a disk read that can change under a running node (a weight removed or restored), so the
	// lists are derived per request from the same cached readings the admission path consults.
	// ONE view of the media verdicts for the whole request: the task list, the family list and
	// media_routes below all read the same single reading of the cache.
	// The verdicts are a disk read memoised for a minute; the request that finds the memo expired waits for the rebuild
	// at most healthReadBound and otherwise serves the last verdicts, labelled in stale_reads (health_bounded.go).
	var stale staleReads
	mv := s.mediaView()
	routes, routesAge, routesStale := s.healthRoutes.readCached(healthReadBound, s.mediaRoutesFresh, func() []mediacap.Route {
		r := s.mediaView().get()
		s.healthRoutesMu.Lock()
		s.healthRoutesAt = mediaClock()
		s.healthRoutesGen = mediaCacheResetGen.Load()
		s.healthRoutesMu.Unlock()
		return r
	})
	mv.routes, mv.read = routes, true
	if routesStale {
		stale.note(staleMediaRoutes, routesAge)
	}
	tasks := supportedTasksIn(mv, s.opts.LoopbackListener)
	families := familiesOf(s.opts.Cfg, tasks)
	if tasks == nil {
		tasks = []string{}
	}
	if families == nil {
		families = []string{}
	}
	// ONE consistent snapshot of the job store under a single RLock feeds all
	// queue, backlog, saturation, and recent-wall metrics.
	js := s.jobs.healthSnapshot(recentAgentWallSamples)
	queued, running := js.queued, js.running
	withdrawn, reaped := js.withdrawn, js.reaped
	// Admission holds are read ONCE per health request, before the payload is
	// assembled: the published `jobs_admitting` and the saturation numerator
	// that excludes it must be the same number, exactly as queue_depth and its
	// split are one walk of the store. The count is agent-lane-only — a node
	// without the lane has no contract runs to be in admission — and skipping
	// it there also keeps a media-only node off the registry directory.
	admitting := 0
	if s.agentLane && s.admitting != nil {
		admitting = s.admitting()
	}
	visionCalls := 0
	if s.visionCalls != nil && (s.opts.Cfg.VisionModel != "" || s.opts.Cfg.OCRModel != "") {
		visionCalls = s.visionCalls()
	}
	recentWall := medianSeconds(js.finishedAgentWalls)
	maxConcurrentJobs := js.maxConcurrent
	cappedQueued, cappedRunning := js.cappedQueued, js.cappedRunning
	payload := healthPayload{
		NodeID:                s.opts.NodeID,
		SchemaVersion:         1,
		GpuVendor:             s.opts.GpuVendor,
		GpuArch:               s.opts.GpuArch,
		Backends:              s.opts.Backends,
		KVSlot:                s.kvSlotEnabled(),
		Accelerators:          s.accelerators,
		VramTotalGb:           snap.TotalGiB,
		VramFreeGb:            snap.FreeGiB,
		GpuDevices:            snap.Devices,
		SupportedTaskTypes:    tasks,
		LoadableModelFamilies: families,
		MediaRoutes:           mediaRoutesHealthIn(mv),
		ImageFamilies:         s.imageFamilies,
		ModelFootprints:       fps,
		QueueDepth:            queued + running,
		JobsQueued:            queued,
		JobsRunning:           running,
		JobsWithdrawn:         withdrawn,
		JobsReaped:            reaped,
		VisionCallsRunning:    visionCalls,
		MaxConcurrentJobs:     maxConcurrentJobs,
		MaxQueueDepth:         s.opts.Cfg.FleetQueueLimit(),
		HarnessVersion:        s.opts.Version,
		QueueWaitEstimateSec:  math.Round(queueWaitEstimateSec(cappedQueued+cappedRunning, maxConcurrentJobs, recentWall)*100) / 100,
		NewJobWaitSec:         publishedNewJobWait(cappedQueued+cappedRunning, maxConcurrentJobs, recentWall),
	}
	if s.opts.ServingConfig != nil {
		if sha, state := s.opts.ServingConfig(); state != "" {
			payload.ServingConfigSpecSHA256, payload.ServingConfigState = sha, state
		}
	}
	if s.opts.PowerProfile != nil {
		payload.PowerProfile = s.opts.PowerProfile()
	}
	if s.opts.GpuFaults != nil {
		payload.GpuFaults = s.opts.GpuFaults()
	}
	// Which engine answers for each lane and seat: a cached read, one background refresh per TTL.
	payload.LaneBackends, payload.SeatBackends = s.activeBackends()
	payload.AcceleratorTelemetry = s.acceleratorTelemetry()
	// The image recipe (ADR 0082) is published by a node that serves image-gen, from a memo; the node carries
	// `refine` on that task exactly when it serves it.
	for _, t := range tasks {
		if t == "image-gen" {
			payload.RefineHonoured = true
			rows, age, isStale := s.healthImageRecipes.readCached(healthReadBound, s.imageRecipesFresh, s.imageRecipeRows)
			payload.ImageRecipes = rows
			if isStale {
				stale.note(staleImageRecipes, age)
			}
			break
		}
	}
	for _, t := range tasks {
		if t == "audio-gen" {
			payload.VoiceSamplingHonoured = true
			break
		}
	}
	for _, t := range tasks {
		if t == ImageEditTask {
			rows, age, isStale := s.healthEditRecipes.readCached(healthReadBound, s.editRecipesFresh, s.editRecipeRows)
			payload.EditRecipes = rows
			if isStale {
				stale.note(staleEditRecipes, age)
			}
			break
		}
	}
	// The video, animation and audio family rows (ADR 0082 Amendment 3) come from a memo too. They are not gated on the tasks the node
	// serves (a node whose weights are gone still lists them, with -1, so a refusal can name the files); a node with no ComfyUI
	// install and no sd.cpp video family has none and the key is omitted (mediacap.LaneRows).
	rows, age, isStale := s.healthMediaRecipes.readCached(healthReadBound, s.mediaRecipesFresh, s.mediaRecipeRows)
	payload.MediaRecipes = rows
	if isStale {
		stale.note(staleMediaRecipes, age)
	}
	// GPU utilization: advertise the busiest device's utilization when known.
	// Omitted when no device has published a known utilization — absent ≠ idle.
	for _, d := range snap.Devices {
		if !d.UtilKnown {
			continue
		}
		payload.GpuUtilKnown = true
		if d.UtilPct > payload.GpuUtilPct {
			payload.GpuUtilPct = d.UtilPct
		}
		// The placement figure skips a card reporting display_active, nothing else.
		if snap.DisplayUUIDs[d.UUID] {
			continue
		}
		payload.WorkUtilKnown = true
		if d.UtilPct > payload.WorkUtilPct {
			payload.WorkUtilPct = d.UtilPct
		}
	}
	// Reclaim is advertised ONLY when measured. An unknown verdict omits both
	// numbers so a consumer falls back to free VRAM instead of acting on a guess;
	// the source string is published either way, since "why is it absent?" is the
	// first question anyone reading this payload will have.
	if s.opts.Reclaim != nil {
		v := s.opts.Reclaim(snap.FreeGiB, snap.TotalGiB)
		payload.VramReclaimSource = v.Source
		if v.Known {
			reclaimable := v.ReclaimableGiB
			schedulable := snap.FreeGiB + reclaimable
			payload.VramReclaimableGb = &reclaimable
			payload.VramSchedulableGb = &schedulable
		}
	}
	// Agent lane (§S3): advertised only when the lane is actually ADMISSIBLE —
	// the same AgentLaneAdmissible predicate the ack-time guard uses, over the
	// same resolved listener, so health can never promise a lane dispatch will
	// 403. agentResident() is a cached read + at most one background refresh
	// per TTL; it blocks this handler on llama-swap only when the cached
	// answer is older than agentResidencyMaxStale or never taken, and then
	// for at most residencyWaitBound.
	if s.agentLane {
		payload.AgentEnabled = true
		payload.AgentSeat = s.agentSeat
		payload.AgentCtxTokens = s.opts.Cfg.AgentCtxTokens
		if s.opts.Cfg.AgentCtxTokens > 0 {
			w := s.agentWindow()
			payload.AgentCtxTokens = w.Tokens
			if w.Source != servedwindow.SourceConfig {
				payload.AgentCtxSource = w.Source
			}
			if w.Tokens != w.Configured {
				payload.AgentCtxConfigured = w.Configured
			}
		}
		payload.AgentResident = s.agentResident()
		if age, old := s.agentRes.ageBeyondTTL(); old {
			stale.note(staleAgentResident, age)
		}
		payload.ServedModels = s.servedModels()
		payload.SeatBudget = s.seatBudget()
		payload.SeatRate = s.seatRate()
		// Seat load state and the admission count are agent-lane facts: they
		// describe the seat this node runs contracts on, and a node with the
		// lane off has neither. Both are cached reads — the seat state rides
		// the residency refresh's TTL (and its bounded too-stale wait, above),
		// the admission count its own — so this handler never blocks on a
		// directory and blocks on llama-swap only as agentResident() does.
		if loaded, starting, known := s.seatState(); known {
			payload.SeatLoaded, payload.SeatStarting = &loaded, &starting
		}
		payload.JobsAdmitting = admitting
		payload.JobsRunningCapped = &cappedRunning
		if recentWall > 0 {
			payload.RecentAgentWallSec = recentWall
		}
		if s.opts.Cfg.Composite() {
			payload.Tiers = s.opts.Cfg.Tiers
			payload.Layers = s.layerRows(snap)
		}
	}
	if s.visionLane {
		payload.VisionModel = s.opts.Cfg.VisionModel
		if len(s.opts.Cfg.VisionTasks) > 0 {
			payload.VisionTasks = append([]string(nil), s.opts.Cfg.VisionTasks...)
		}
	}
	if s.textLane {
		payload.TextTasks = append([]string(nil), s.opts.Cfg.TextTasks...)
	}
	if s.forecastLane {
		payload.ForecastModel = s.opts.Cfg.ForecastModel
	}
	if s.pairRelayOpen() {
		payload.PairRelay = true
	}
	if s.sttUploadLane {
		hq := s.opts.Cfg.STTModelHQ != ""
		payload.STTHQ = &hq
		payload.STTUploadMaxMB = int(s.opts.Cfg.EffectiveSTTUploadMaxBytes() >> 20)
	}
	// The callers this node admits (fleet_admit_scopes, scope.go); omitted when it admits every caller.
	payload.AdmitScopes = s.opts.Cfg.FleetAdmitScopes
	// Chat lane (C-41b): the delegator's cascade lane reads `chat_lane` to
	// learn this base is a fleet node it may route through, and served_models
	// to learn WHICH models it may route — so served_models must be published
	// whenever the chat lane is admissible, not only when the agent lane is.
	// agentResident() is the cached read + at most one background refresh per
	// TTL that fills it; calling it here for a chat-only node is the same
	// non-blocking call the agent branch above makes, and the roster fetch it
	// schedules is what populates servedModels().
	if s.chatLane {
		payload.ChatLane = true
		if !s.agentLane {
			s.agentResident()
			payload.ServedModels = s.servedModels()
		}
	}
	// Host CPU/RAM: a cached read of the background hostsample.Sampler, same
	// rule as the VRAM snapshot above — this handler never samples itself.
	if s.opts.Host != nil {
		if h, ok := s.opts.Host(); ok && h.Known {
			payload.HostCPUPct = h.CPUPct
			payload.HostRAMUsedGb = h.RAMUsedGiB
			payload.HostRAMTotalGb = h.RAMTotalGiB
		}
	}
	// GPU lease: a stat + a small file, the same read every acquirer does.
	//
	// leaseClosed is "the leases that refuse new work leave this node nothing to run on". A
	// lease refuses by being a text reservation, or by being long enough to be called busy
	// (any class, judged by REMAINING time, 0.113.27: a long media reservation takes its
	// cards just as completely as a text one). An OVERDUE lease publishes busy so a delegator
	// ranks the node last, but it is not a refusal: dispatch does not turn work away for a
	// media lease, so the node keeps advertising the room it has. Folding the overdue busy in
	// here made saturation.high true and idle_slot false, and hasRoom() then kept the capacity
	// wait from ever asking the one remote that would have taken the work.
	//
	// Per card (plan P7): a lease on one card of three leaves the other two to take work, so
	// the node is closed only when the refusing leases together hold every card it has. A
	// whole-node lease, and a card-scoped one on a node that cannot enumerate its cards, close
	// it exactly as the one block always did.
	leaseClosed := false
	if s.opts.Lease != nil {
		if info := s.opts.Lease(); info.Held {
			rd := readLeases(info, time.Now(), s.opts.Cfg.FleetBusyLeaseSec, s.opts.LeaseStanding)
			payload.Lease, payload.Leases = rd.block, rd.entries
			// What the reservation is DOING, beside what it declared.
			payload.LeaseExclusive, payload.LeaseDraining = rd.exclusive, rd.draining
			leaseClosed = rd.closesNode(snap.Devices)
		}
	}
	// Saturation (0.113.18): derived from the counters above and the two
	// refusal states dispatch applies to NEW work, so it can never disagree
	// with what a dispatch would actually get.
	// refusing is the node's own verdict that a NEW dispatch would be turned
	// away right now. idle_slot must agree with it: it means "a job handed to
	// me would start immediately", which is false while we refuse. Before
	// 0.113.27 the two were computed independently, so a draining or leased
	// node still advertised an idle slot and sheddable work was dealt to it.
	if s.agentLane && s.opts.HostRAMBlock != nil && payload.SeatLoaded != nil && !*payload.SeatLoaded && (payload.SeatStarting == nil || !*payload.SeatStarting) && !s.fallbackAgentLoaded() {
		if blocked, why := s.readHostRAMBlock(); blocked {
			payload.HostRAMBlocked = true
			payload.HostRAMBlockReason = why
		}
	}
	// Host-RAM cold-load blocks apply only to loading the agent seat (already published in
	// host_ram_blocked and enforced by agent placement). Do not mark the whole node saturated:
	// single-shot lanes (stt, vision, text, forecast, compose) read saturation.high and can still
	// run cleanly on an otherwise idle node.
	refusing := js.draining || leaseClosed
	sat := saturationOf(queued, running, cappedRunning, admitting, payload.MaxConcurrentJobs, payload.MaxQueueDepth,
		refusing, js.idleSlot && !refusing)
	payload.Saturation = &sat
	// Store steward: a cached status; Status() itself starts a background
	// tick when the last scan read above the high mark, so a health poll is a
	// turn too, without this handler ever walking a directory.
	if s.opts.Store != nil {
		st := s.opts.Store()
		payload.Store = &st
	}
	// A caller without the bearer, on a node that has a token, gets the node's description and not its operator's
	// words or its disk (withoutPrivateFields). A node with no token is a loopback node (fleet-serve refuses to
	// start otherwise), where the caller is this box. A bearer that is presented and is not the node's writes the
	// journal's usual throttled line (a request with none writes nothing: this route is open on purpose).
	if !s.holdsBearer(r, healthRefusalLabel) {
		payload = payload.withoutPrivateFields()
	}
	payload.StaleReads = stale
	writeJSON(w, http.StatusOK, payload)
}

// TenantHeader carries the delegator's tenant id on a dispatch (0.113.18). A
// header rather than an envelope field because dispatchEnvelope is decoded
// with DisallowUnknownFields: a new field would 400 on every node one release
// behind, and a mixed-version fleet is the normal state of a staggered deploy.
const TenantHeader = core.TenantHeader

// maxTenantLen bounds what the store keys its round-robin map on.
const maxTenantLen = 96

// bandOf reads the envelope's `priority` as a scheduling band. The field is
// contract-reserved and was accepted-and-ignored before 0.113.18, so it is read
// LENIENTLY on purpose: absent, null, or anything that is not a JSON integer
// (a string, a float, an object from a media dispatcher with its own meaning)
// is band 0 — the pre-0.113.18 behaviour, never a 400 on a request an older
// node would have taken. An integer is clamped to the three bands.
func bandOf(raw json.RawMessage) int {
	var n int
	if len(raw) == 0 || json.Unmarshal(raw, &n) != nil {
		return BandNormal
	}
	return ClampBand(n)
}

// tenantOf reads TenantHeader: trimmed, bounded, printable-ASCII-only (the
// value keys a map and is echoed in log lines — it must not carry a newline
// or a control byte). Anything else reads as the anonymous tenant.
func tenantOf(r *http.Request) string {
	v := strings.TrimSpace(r.Header.Get(TenantHeader))
	if len(v) > maxTenantLen {
		v = v[:maxTenantLen]
	}
	for i := 0; i < len(v); i++ {
		if v[i] < 0x21 || v[i] > 0x7e {
			return ""
		}
	}
	return v
}

// SaturationHealth is /fleet/health's `saturation` block (0.113.18): ONE
// number and two booleans derived from the counters published beside it, so
// every reader — the delegator's placement, offload_status, a human with curl
// — agrees on what "this node is saturated" means without each re-deriving it.
//
//	score      max(jobs_running / max_concurrent_jobs, queue_depth / max_queue_depth)
//	           over the limits the node publishes (an unpublished limit
//	           contributes nothing); 0 on an idle node, 1.0 at a ceiling.
//	high       a NEW band-0 dispatch would be refused right now: the backlog is at
//	           max_queue_depth, the node is draining, or its card is under a
//	           text lease. The delegator's ranking demotes a high node exactly
//	           as it demotes one whose queue_depth has reached its ceiling.
//	idle_slot  Jobs.IdleSlot: a sheddable (priority -1) dispatch would be admitted.
//
// Seat-level counters (vLLM running/waiting, KV usage) are deliberately NOT an
// input yet: the node's health handler never probes the seat (a probe of an
// unloaded seat through llama-swap LOADS it), and on this fleet the job counters
// already describe the load the harness itself puts on a seat. The block is the
// seam a cached seat sampler would feed later, without a wire change.
type SaturationHealth struct {
	Score    float64 `json:"score"`
	High     bool    `json:"high"`
	IdleSlot bool    `json:"idle_slot"`
}

// saturationOf computes the block from the same numbers health publishes.
// saturationOf derives the published saturation from the counters and the two
// refusal states dispatch applies to NEW work.
//
// runningCapped, NOT running, is what the concurrency term measures (fixed
// 2026-09-07): maxConcurrent caps only the capped set, which is exactly what
// IdleSlot compares against, so feeding this the all-jobs count let a node
// publish score 1.0 and idle_slot true in the same payload whenever an
// uncapped job was executing. The DEPTH term keeps using the all-jobs count,
// because max_queue_depth bounds every admitted job regardless of capping.
// admitting (register S-17) is subtracted from the concurrency NUMERATOR only:
// a job whose worker is still cordon-waiting, warming or probing holds a slot
// but no card, and 10 of 47 measured lease-timeout rows happened on a box with
// zero cards busy. `high` and `idle_slot` are deliberately UNCHANGED — the slot
// really is taken, a new dispatch really would queue behind it, and those two
// describe admission, not utilization.
func saturationOf(queued, running, runningCapped, admitting, maxConcurrent, maxDepth int, refusing, idleSlot bool) SaturationHealth {
	var score float64
	if maxConcurrent > 0 {
		generating := runningCapped - admitting
		if generating < 0 {
			generating = 0 // an admission hold from another lane; never negative
		}
		score = float64(generating) / float64(maxConcurrent)
	}
	if maxDepth > 0 {
		if s := float64(queued+running) / float64(maxDepth); s > score {
			score = s
		}
	}
	if score > 1 {
		score = 1
	}
	high := refusing || (maxDepth > 0 && queued+running >= maxDepth)
	return SaturationHealth{Score: score, High: high, IdleSlot: idleSlot}
}

// LeaseHealth is the wire shape of a HELD lease in /fleet/health.
type LeaseHealth struct {
	Held   bool   `json:"held"`
	Class  string `json:"class"`
	PID    int    `json:"pid"`
	Reason string `json:"reason,omitempty"`
	Until  string `json:"until"` // RFC3339
	// LeaseStanding is embedded so its keys sit flat in the lease block (orphaned, stalled).
	LeaseStanding
	// RemainingSec and Busy are additive (0.113.27). RemainingSec is how much
	// longer the card is spoken for; Busy is THIS NODE'S OWN verdict that the
	// reservation is long enough to make it a non-target (fleet_busy_lease_sec).
	//
	// The verdict travels rather than the threshold so a delegator never has to
	// know a remote box's config, and a node one release behind simply omits
	// both — decoding to false, i.e. exactly the pre-0.113.27 behaviour.
	RemainingSec int  `json:"remaining_sec,omitempty"`
	Busy         bool `json:"busy,omitempty"`
	// Overdue is additive (GPU routing P1): the lease is HELD and its declared
	// window has already ended, so the holder is still using the cards past what
	// it asked for. It travels beside Busy rather than being folded into it,
	// because the two answer different delegator questions: Busy says "do not
	// count on this card" (and hard-excludes a non-text lease from placement),
	// Overdue says "the declared end is no evidence about when it frees", which a
	// delegator uses to rank the node last without excluding it. A node one
	// release behind omits it, which decodes to false.
	Overdue bool `json:"overdue,omitempty"`
	// Expired is additive (plan P9): the holder's own tick labelled the lease because its
	// term ended and was not renewed (its owner gone, or nothing running under it). It is
	// still HELD, and Busy and Overdue still say so; the key is the fact that nobody vouches
	// for it. A node one release behind omits it, which decodes to false.
	Expired bool `json:"expired,omitempty"`
}

// LeaseStanding is what a held lease is DOING, published beside the fact that it is held
// (plan P8). Each key is absent unless true, so a healthy lease puts nothing new on the
// wire and a node one release behind simply omits them: a delegator decodes them as false.
// They describe the lease, they never refuse work on their own: ranking a node whose lease
// is orphaned or stalled behind one whose lease is healthy is the delegator's call.
//
// There is deliberately NO Overdue here. "The declared window ended while the holder still
// renews" is the lease block's own expiry-based `overdue` key (the routing change, P1), read
// from the same record: a second field under the same JSON key would be shadowed by the
// shallower one when the two merge, leaving this one dead, and two sources for one wire key
// is a defect whichever wins. The overdue standing is still computed and shown by `gpu
// status` and offload_status; only the wire key has a single owner.
type LeaseStanding struct {
	// Orphaned: an attended lease whose owner has been gone past the grace.
	Orphaned bool `json:"orphaned,omitempty"`
	// Stalled: the lease's progress file did not move inside its stall window.
	Stalled bool `json:"stalled,omitempty"`
	// TreeOrphan: the lease's wrapper is gone but the job it started is still running, so the
	// claim is kept (plan P10). The card is in use, and the lease layer never frees it by a clock. On this wire it is
	// busy and refuses work for its cards exactly as any held lease does: within its declared window it closes them, and
	// past the window it is ranked last (overdue) and is not a refusal, because dispatch queues behind it instead of
	// turning work away (the 0.113.27 rule for every overdue lease, kept: a tree-orphan is no exception to it).
	TreeOrphan bool `json:"tree_orphan,omitempty"`
}

// FleetBusyLeaseSecDefault is the remaining-time threshold above which a held
// lease of ANY class makes the node a non-target. Two minutes: longer than any
// ordinary render arbitrated on the node, far shorter than a measurement window
// or a training run.
const FleetBusyLeaseSecDefault = 120

// busyLeaseThreshold resolves fleet_busy_lease_sec: 0/unset = the default,
// negative = the rule is off (text-only refusal, the pre-0.113.27 behaviour).
func busyLeaseThreshold(cfgSec int) (time.Duration, bool) {
	switch {
	case cfgSec < 0:
		return 0, false
	case cfgSec == 0:
		return FleetBusyLeaseSecDefault * time.Second, true
	default:
		return time.Duration(cfgSec) * time.Second, true
	}
}

func leaseHealthOf(info gpulease.Info, now time.Time, cfgSec int) *LeaseHealth {
	h := &LeaseHealth{Held: true, Class: string(info.Class), PID: info.PID, Reason: info.Reason, Until: info.ExpiresAt.UTC().Format(time.RFC3339)}
	// Expired is read off EVERY live lease, not only the lowest epoch's: an expired sibling must
	// not hide behind a healthy lower epoch (card-scoped leases hold several at once).
	for _, l := range info.Each() {
		if l.Expired {
			h.Expired = true
		}
	}
	// No declared end: nothing to be overdue against. The Unix-epoch test covers a
	// caller that builds an Info from a raw record (time.UnixMilli(0) is 1970, and
	// IsZero() is false for it); gpulease's own reader leaves the zero Time.
	if info.ExpiresAt.IsZero() || info.ExpiresAt.UnixMilli() <= 0 {
		return h
	}
	remaining := info.ExpiresAt.Sub(now)
	// Overdue is read BEFORE the clamp. Clamping first is what made a lease that
	// outlived its declared window read as free: remaining 0 is below every
	// threshold, so Busy came out false for the one lease that is demonstrably
	// still holding the cards (a held lease means its holder is alive and
	// heartbeating; a `--for` window is not a ceiling for a wrapper holder).
	overdue := remaining < 0
	if overdue {
		remaining = 0
	}
	h.RemainingSec = int(remaining / time.Second)
	h.Overdue = overdue
	// Both ways of being busy live inside the one switch, so a negative
	// fleet_busy_lease_sec still turns the whole duration rule off (text-only
	// refusal, the pre-0.113.27 behaviour) and an operator who disabled it does
	// not get overdue-busy back. The 120 s short-lease rule is the first
	// clause and is unchanged.
	if thr, on := busyLeaseThreshold(cfgSec); on {
		h.Busy = remaining > thr || overdue
	}
	return h
}

// SeatBudgetHealth is the per-step / final completion budget and thinking
// policy the node's agent loop runs at (config agent_max_tokens, the final
// answer at agent.FinalBudgetFor, config agent_thinking or "auto").
type SeatBudgetHealth struct {
	StepTokens  int    `json:"step_tokens"`
	FinalTokens int    `json:"final_tokens"`
	Thinking    string `json:"thinking"`
}

// SeatRateHealth is the seat-rates store entry for the agent seat, plus the
// retry floor it implies at this node's final budget (cold load + one final
// turn; seatrate.MinTurnFor without a re-pack term — the delegator adds that
// from the contract).
type SeatRateHealth struct {
	TokS        float64 `json:"tok_s"`
	ColdLoadSec float64 `json:"cold_load_sec"`
	Samples     int     `json:"samples"`
	MinTurnSec  int     `json:"min_turn_sec"`
	// PrefillTokS is the seat's remembered prefill rate (an average over runs) and PrefillSlowTokS the
	// slowest of its recent solo samples: the rate the stall allowance of a prefill is sized from
	// (register F10). Both are omitted until a solo prefill has been measured, never published as 0.
	PrefillTokS     float64 `json:"prefill_tok_s,omitempty"`
	PrefillSlowTokS float64 `json:"prefill_slow_tok_s,omitempty"`
}

// seatRateTTL bounds how often health re-reads the seat-rates file: the
// fleet overview polls every few seconds and the store changes once per run.
const seatRateTTL = 30 * time.Second

// seatBudget is what the agent loop on this node runs a contract at.
func (s *Server) seatBudget() *SeatBudgetHealth {
	step := s.opts.Cfg.AgentMaxTokens
	if step <= 0 {
		step = 1024
	}
	thinking := strings.TrimSpace(s.opts.Cfg.AgentThinking)
	if thinking == "" {
		thinking = "auto"
	}
	return &SeatBudgetHealth{StepTokens: step, FinalTokens: seatrate.FinalBudgetFor(step), Thinking: thinking}
}

// seatRate reads the agent seat's remembered rate from the machine-wide
// seat-rates store, cached for seatRateTTL. nil when the store has no sample
// for the seat (or cannot be resolved): the delegator then keeps its own floor.
func (s *Server) seatRate() *SeatRateHealth {
	s.seatRateMu.Lock()
	defer s.seatRateMu.Unlock()
	now := time.Now()
	if now.Sub(s.seatRateAt) < seatRateTTL {
		return s.seatRateCache
	}
	s.seatRateAt = now
	s.seatRateCache = nil
	root, err := gpulease.ResolveStateRoot(s.opts.Cfg.StateDir)
	if err != nil {
		return nil
	}
	store, _ := seatrate.Load(seatrate.Path(root))
	known := store.Get(s.agentSeat)
	if known.TokS <= 0 {
		return nil
	}
	b := s.seatBudget()
	s.seatRateCache = &SeatRateHealth{TokS: known.TokS, ColdLoadSec: known.ColdLoadSec, Samples: known.Samples,
		MinTurnSec:  seatrate.MinTurnFor(known.ColdLoadSec, b.FinalTokens, 0, known.TokS),
		PrefillTokS: known.PrefillTokS, PrefillSlowTokS: known.PrefillSlowTokS}
	return s.seatRateCache
}
