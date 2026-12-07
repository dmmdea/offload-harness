package mcpserver

// status_section.go: offload_status's one optional argument, section.
//
// The full answer is 5.5-6k tokens and it is the usual FIRST call of a
// delegating session, while sizing a contract needs only the fleet block (the
// seats, their live context ceilings, their queues: ~1.7k tokens). Half of the
// rest is gpu_lease, whose per-card process list alone runs to dozens of rows on
// a desktop. So a caller can ask for one block, or for "brief". The default stays
// the whole payload, byte-identical to the answer before the argument existed
// (pinned by TestStatusDefaultIsByteIdenticalToTheGolden).
//
// A section computes only what it returns: the fleet section does not run
// nvidia-smi, the gpu_lease section does not probe the fleet. That is the latency
// half of the saving, and the reason the blocks are built from one table instead
// of cut out of the full payload after the fact.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/dmmdea/offload-harness/internal/config"
	"github.com/dmmdea/offload-harness/internal/gpuactivity"
	"github.com/dmmdea/offload-harness/internal/gpualloc"
	"github.com/dmmdea/offload-harness/internal/gpucards"
	"github.com/dmmdea/offload-harness/internal/gpulease"
	"github.com/dmmdea/offload-harness/internal/gpuprobe"
	"github.com/dmmdea/offload-harness/internal/mediaremote"
	"github.com/dmmdea/offload-harness/internal/modelaffinity"
	"github.com/dmmdea/offload-harness/internal/pairworkloads"
)

const (
	statusSectionAll   = "all"
	statusSectionBrief = "brief"
)

// statusBlock is one top-level block of the offload_status answer. build
// returning nil means "absent from the full answer" (only accelerators, on a box
// that lists none).
type statusBlock struct {
	key   string
	build func(s *Server, ctx context.Context, cfg config.Config) any
}

// statusBlockTable is every block, in the order the full answer has always
// computed them (the order matters only for side-effect timing; the JSON is a
// map and marshals sorted). The section enum and the dispatch both read it, so
// a new block cannot be reachable in one and missing from the other.
var statusBlockTable = []statusBlock{
	// withDisplayStatus (layers_view.go) adds the composite box's presence reading and the display
	// guard's last action to the block; it returns a plain box's block untouched.
	{"local", func(s *Server, ctx context.Context, cfg config.Config) any {
		return withDisplayStatus(ctx, cfg, s.statusLocal(ctx, cfg))
	}},
	{"media", func(_ *Server, _ context.Context, cfg config.Config) any { return statusMedia(cfg) }},
	{"remote", func(_ *Server, _ context.Context, cfg config.Config) any { return statusRemote(cfg) }},
	// Accelerators (ADR 0024): reported only when listed, one entry per device
	// in config order; a quick health probe that NEVER spawns the sidecar —
	// status must stay side-effect free (acceltools.go accelStatus). A nil map
	// must come back as an untyped nil, or it would read as a present block.
	{"accelerators", func(_ *Server, ctx context.Context, cfg config.Config) any {
		if a := accelStatus(ctx, cfg); a != nil {
			return a
		}
		return nil
	}},
	{"reuse", func(s *Server, _ context.Context, cfg config.Config) any { return s.statusReuse(cfg) }},
	{"fleet", func(s *Server, ctx context.Context, cfg config.Config) any { return s.fleetView(ctx, cfg) }},
	{"kv_cache_server", func(_ *Server, ctx context.Context, cfg config.Config) any { return kvCacheServerView(ctx, cfg) }},
	{"gpu_lease", func(_ *Server, ctx context.Context, cfg config.Config) any { return localLeaseView(ctx, cfg) }},
	// How this box's PAIR cards are reported (docs/systems/pair-workloads.md): reported only when
	// pair_workloads_enabled is on, so a box that never opted in answers byte-identically to before.
	{"pair", func(_ *Server, _ context.Context, cfg config.Config) any { return statusPair(cfg) }},
	// The media tickets of this machine (ADR 0083): reported only while there are any, so a box that never queued a call
	// answers byte-identically to before. A nil slice must come back as an untyped nil, or it would read as a present block.
	{"media_queue", func(s *Server, _ context.Context, cfg config.Config) any {
		if q := mediaremote.Queue(cfg, runTaskAs{s}); len(q) > 0 {
			return q
		}
		return nil
	}},
	// The image this process started from and whether the installed build has moved on since (D-36): reported
	// whenever the Server holds a startup identity (Run takes one), absent for a server that holds none.
	{"process", func(s *Server, _ context.Context, _ config.Config) any { return s.statusProcess() }},
}

// statusSectionValues is the section enum: the two composites, then every block.
func statusSectionValues() []string {
	out := []string{statusSectionAll, statusSectionBrief}
	for _, b := range statusBlockTable {
		out = append(out, b.key)
	}
	return out
}

// statusSectionDoc is the section argument's schema description. Kept short on
// purpose: clients that inline tool schemas pay for these bytes on every call.
const statusSectionDoc = "all (default): everything. brief: fleet + one-line gpu_lease and local verdicts + the per-card table (gpu_cards) + process (is this server stale). Any other value: that block only."

// statusInputSchema is offload_status's input schema, its enum built from the
// same table the handler dispatches on.
func statusInputSchema() json.RawMessage {
	enum, _ := json.Marshal(statusSectionValues())
	doc, _ := json.Marshal(statusSectionDoc)
	return json.RawMessage(`{"type":"object","properties":{"section":{"type":"string","enum":` + string(enum) + `,"description":` + string(doc) + `}}}`)
}

// parseStatusSection decodes offload_status's arguments and resolves the section.
// Absent, null, {} and "" are the default. Anything it cannot name — an unknown
// argument, a wrong type, an unknown section — is a defer that lists the valid
// values: silently answering with the full dump would spend the very tokens the
// argument exists to save, and the caller would never notice. Case and
// surrounding space are normalized, which resolves a spelling rather than
// falling back.
func parseStatusSection(raw json.RawMessage) (string, *mcp.CallToolResult) {
	usage := "offload_status takes one optional argument, section: one of " + strings.Join(statusSectionValues(), ", ")
	var in struct {
		Section string `json:"section"`
	}
	if len(raw) > 0 {
		dec := json.NewDecoder(strings.NewReader(string(raw)))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&in); err != nil {
			res, _ := jsonResult(map[string]any{"deferred": true, "reason": "bad arguments: " + err.Error() + " — " + usage})
			return "", res
		}
	}
	section := strings.ToLower(strings.TrimSpace(in.Section))
	if section == "" {
		return statusSectionAll, nil
	}
	for _, v := range statusSectionValues() {
		if section == v {
			return section, nil
		}
	}
	res, _ := jsonResult(map[string]any{"deferred": true, "reason": fmt.Sprintf("unrecognized section %q — %s", in.Section, usage)})
	return "", res
}

// statusPayload builds the answer for one resolved section.
func (s *Server) statusPayload(ctx context.Context, cfg config.Config, section string) map[string]any {
	switch section {
	case statusSectionAll:
		vals := make([]any, len(statusBlockTable))
		var wg sync.WaitGroup
		wg.Add(len(statusBlockTable))
		for i, b := range statusBlockTable {
			go func(idx int, blk statusBlock) {
				defer wg.Done()
				vals[idx] = blk.build(s, ctx, cfg)
			}(i, b)
		}
		wg.Wait()
		payload := make(map[string]any, len(statusBlockTable))
		for i, b := range statusBlockTable {
			if vals[i] != nil {
				payload[b.key] = vals[i]
			}
		}
		return payload
	case statusSectionBrief:
		return s.statusBrief(ctx, cfg)
	}
	for _, b := range statusBlockTable {
		if b.key == section {
			v := b.build(s, ctx, cfg)
			if v == nil {
				// Asked for by name, an absent block is an empty one — zero
				// accelerator devices — never null, which would read as unknown.
				v = map[string]any{}
			}
			return map[string]any{b.key: v}
		}
	}
	// Unreachable: parseStatusSection admits only statusSectionValues.
	return map[string]any{}
}

// statusBrief is the sizing answer: the whole fleet block (who the delegation
// seats are, their live ctx ceilings, their queues) plus ONE line each for this
// box's GPU lease and its local serving state, and the per-card table (gpu_cards:
// each card, its holder, the per-lease device sets, the queue). The two lines get
// their own keys rather than reusing gpu_lease/local, so a consumer that decodes
// those blocks as objects never meets a string under the same name.
//
// process is the one exception to "a line": it is the full answer's own process block, same key and same shape (D-36),
// because the brief is the call the tool's description tells a caller to make first and the stale-image signal has to
// ride it; it is absent for a server that holds no startup identity, as in the full answer. The brief reads no driver
// event (it returns none), so it asks the lease view for none.
func (s *Server) statusBrief(ctx context.Context, cfg config.Config) map[string]any {
	var (
		fleet     map[string]any
		leaseView map[string]any
		act       gpuactivity.View
	)
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		fleet = s.fleetView(ctx, cfg)
	}()
	go func() {
		defer wg.Done()
		leaseView, act = localLeaseViewWithActivity(ctx, cfg, false)
	}()
	wg.Wait()
	seat, _ := fleet["local_agent_seat"].(map[string]any)
	var (
		cards        map[string]any
		localVerdict string
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		cards = gpuCardsSection(cfg, act)
	}()
	go func() {
		defer wg.Done()
		localVerdict = localVerdictLine(ctx, cfg, seat)
	}()
	wg.Wait()
	brief := map[string]any{
		"fleet":             fleet,
		"gpu_lease_verdict": gpuLeaseVerdictLine(leaseView),
		// The per-card table (plan P3): which card each lease holds, free VRAM, the
		// display card, the per-lease device sets and the queue with its device sets.
		// A NEW key beside the verdict line; the line itself is unchanged.
		"gpu_cards":     cards,
		"local_verdict": localVerdict,
	}
	if p := s.statusProcess(); p != nil {
		brief["process"] = p
	}
	return brief
}

// displayBusyFn reads the display card's idle gate for the brief (gpualloc.DisplayBusy, "" = idle); a variable
// so a test can stand in for the desk.
var displayBusyFn = gpualloc.DisplayBusy

// gpuCardsSection is the brief's per-card block. The card table comes from the same
// nvidia-smi sample the lease verdict already took (act.GPUs), so the brief costs no
// second call; without one the block says there is no table and still lists the leases.
// The rows are gpucards.Section's, the same ones `gpu status` prints.
func gpuCardsSection(cfg config.Config, act gpuactivity.View) map[string]any {
	devs := make([]gpuprobe.Device, 0, len(act.GPUs))
	for _, g := range act.GPUs {
		devs = append(devs, gpuprobe.Device{
			Index: g.Index, UUID: g.UUID, Name: g.Name,
			TotalGiB: float64(g.MemTotalMiB) / 1024, FreeGiB: float64(g.MemTotalMiB-g.MemUsedMiB) / 1024,
			UtilPct: g.UtilPct, UtilKnown: g.UtilKnown, DisplayActive: g.DisplayActive, DisplayAttached: g.DisplayAttached,
			AttachedUnknown: g.AttachedUnknown,
		})
	}
	cards, note := gpuprobe.BuildCards(devs, cfg.GPUComfyOrder)
	var cardsErr error
	if len(devs) == 0 {
		reason := act.GPUErr
		if reason == "" {
			reason = "the GPU sample was not taken"
		}
		note, cardsErr = "no card table ("+reason+")", errors.New(reason)
	}
	var leases []gpulease.Info
	var waiters []gpulease.Waiter
	scoped := false
	if m, err := gpulease.OpenAt(cfg.GPULockPath, cfg.StateDir); err == nil {
		_ = m.ApplyCardScopedConfig(cfg.GPUCardScopedLeases)
		leases, waiters, scoped = modelaffinity.ScopeLeases(m.Dir(), m.Leases()), m.Waiters(), m.CardScoped()
	}
	capPct := cfg.LiveGPUDisplayCap()
	sec := gpucards.Section(cards, note, leases, waiters, capPct, cfg.DisplayFloorGiB())
	sec["card_scoped_leases"] = scoped
	// Which configured card UUIDs name no live card (a replaced card leaves them behind). An agent branches on card_refs.state:
	// none (nothing names a card by UUID) | ok | stale (stale[], unnamed_cards[] and the fix are in the block) | unknown (no card table).
	// The note above is the older, prose-only half of the same fact for gpu_comfy_order.
	refs, unchecked := cfg.CardRefs()
	sec["card_refs"] = gpuprobe.CheckRefs(cards, cardsErr, refs, unchecked)
	// The idle gate (operator rule 2026-11-07), as the allocator reads it now, so the brief does not call the
	// display card open to jobs while the allocator keeps them off it.
	if rows, ok := sec["cards"].([]gpucards.Row); ok && capPct > 0 {
		for _, c := range cards {
			if c.Display {
				gpucards.MarkIdleGate(rows, displayBusyFn(cfg, cards))
				break
			}
		}
	}
	return sec
}

// standingLead maps the standing verdicts to the capitalised word the brief line leads with.
var standingLead = map[string]string{
	gpuactivity.VerdictHeldOrphaned: "ORPHANED",
	gpuactivity.VerdictTreeOrphan:   "ORPHANED",
	gpuactivity.VerdictHeldOverdue:  "OVERDUE",
	gpuactivity.VerdictHeldStalled:  "STALLED",
}

// gpuLeaseVerdictLine renders the gpu_lease block as one line: the verdict word
// first (the thing to branch on), what the cards are doing, who holds them and
// why, how long the line is, and the queue command — a held card is a place in
// line, so the line always ends in how to join it.
func gpuLeaseVerdictLine(view map[string]any) string {
	var b strings.Builder
	// A host that is OVER (no memory available, the commit charge above physical RAM, or the commit charge reaching an enforced
	// commit limit) leads the line,
	// whatever the cards are doing: "free" at the head of it would read as "the box has room".
	hostLead, hostLoud, hostTail := hostMemoryClauses(view)
	if hostLoud {
		b.WriteString(hostLead + "; ")
	}
	verdict, _ := view["verdict"].(string)
	// A lease that is orphaned, overdue or stalled leads with that word in capitals
	// (plan P8): "held" read as "busy, queue behind it" for the twenty hours an abandoned
	// render sat on the cards, and the word it needed was one a skimming reader skips.
	// The lead is driven by the lease the verdict is about, not only by the verdict word:
	// `working` (work in flight on the seat) outranks the standing verdicts but must not hide
	// them, so a stalled, orphaned or overdue holder leads with its word whatever the verdict.
	act, _ := view["activity"].(map[string]any)
	holder, _ := act["holder"].(*gpuactivity.Holder)
	word := verdict
	if _, own := standingLead[word]; !own {
		word = holder.StandingWord()
	}
	lead, escalated := standingLead[word]
	if escalated {
		b.WriteString(lead + " (" + verdict + ")")
	} else {
		b.WriteString(verdict)
	}
	if note, _ := act["note"].(string); note != "" {
		// The holder tail Assess appends is rebuilt below without the
		// holder's full command line, which is most of its length.
		note, _, _ = strings.Cut(note, " [holder pid")
		// The takeover command is re-stated once, below, where it cannot be clipped.
		note, _, _ = strings.Cut(note, "; to take it over")
		// An escalated line keeps more of the note: what is wrong with the lease must not be
		// the part a fixed width cuts off.
		clip := 240
		if escalated {
			clip = 480
			if holder != nil && holder.YieldNote != "" {
				// What became of the request to the holder is part of the standing, not a tail to clip.
				clip += len([]rune(holder.YieldNote)) + 2
			}
		}
		b.WriteString(" — " + oneLine(note, clip))
	}
	if held, _ := view["held"].(bool); held {
		// The same phrase `gpu status` leads with (gpulease.Class.LeasePhrase): the bare class read as a seat.
		class, _ := view["class"].(string)
		fmt.Fprintf(&b, "; held by %s (pid %v", gpulease.Class(class).LeasePhrase(), view["pid"])
		if ex, _ := view["exclusive"].(bool); ex {
			b.WriteString(", exclusive")
		}
		if dr, _ := view["draining"].(bool); dr {
			b.WriteString(", draining")
		}
		fmt.Fprintf(&b, ", %vs)", view["age_s"])
		if r, _ := view["reason"].(string); r != "" {
			b.WriteString(": " + oneLine(r, 100))
		}
	} else {
		b.WriteString("; no lease held")
	}
	if q, _ := view["queued"].(int); q > 0 {
		fmt.Fprintf(&b, "; %d queued", q)
	}
	if escalated {
		// The epoch of the lease the verdict is about (the Holder), never the lowest live one.
		epoch, _ := view["epoch"].(uint64)
		if holder != nil && holder.Epoch != 0 {
			epoch = holder.Epoch
		}
		switch {
		case epoch == 0:
		case word == gpuactivity.VerdictTreeOrphan:
			b.WriteString("; " + gpulease.TreeOrphanFreeing(epoch))
		default:
			fmt.Fprintf(&b, "; a human-authorised session frees it with: %s (not in this build yet: until it ships, ask whoever owns it or the operator)", gpulease.TakeoverCommand(epoch))
		}
	}
	if hostTail != "" {
		b.WriteString("; " + hostTail)
	}
	cmd, _, _ := strings.Cut(gpulease.QueueHint, "  (")
	b.WriteString("; queue with: " + cmd)
	return b.String()
}

// hostMemoryView builds the host_memory block of the gpu_lease view (m is nil when the lease
// directory could not be opened: then nothing is declared and nothing is pending).
func hostMemoryView(cfg config.Config, m *gpulease.Manager) map[string]any {
	var declared, pending gpuprobe.HostLoad
	if m != nil {
		declared, pending = gpulease.DeclaredHostRAMLoad(m.Leases()), m.HostRAMPendingLoad()
	}
	mem, ok := gpuprobe.ReadHostMemory()
	return gpucards.NewHostView(mem, ok, cfg.GPUHostRAMHeadroom(), declared, pending).Map()
}

// hostMemoryClauses reads the verdict back out of the view's host_memory block and words it for the
// one-line brief: OVER is the loud lead, NEAR a tail, OK and unknown say nothing there (the block
// carries them). It reads the block and not the host again, so the line and the block cannot disagree.
func hostMemoryClauses(view map[string]any) (lead string, loud bool, tail string) {
	hm, _ := view["host_memory"].(map[string]any)
	if hm == nil {
		return "", false, ""
	}
	why, _ := hm["verdict_why"].(string)
	switch hm["verdict"] {
	case string(gpuprobe.HostOver):
		lead = fmt.Sprintf("HOST RAM OVER (%s)", why)
		if clause, _ := hm["stated_commit_note"].(string); clause != "" {
			lead += " — " + clause
		}
		return lead, true, ""
	case string(gpuprobe.HostNear):
		return "", false, fmt.Sprintf("host RAM NEAR the limit (%s)", why)
	}
	return "", false, ""
}

// localVerdictLine renders this box's serving state as one line: is the local
// endpoint up and how much does it serve, what the local agent seat is doing
// (the same reading the fleet block's local_agent_seat carries), and which
// roster entries are empty — those capabilities defer on this box.
func localVerdictLine(ctx context.Context, cfg config.Config, seat map[string]any) string {
	var b strings.Builder
	if ids, err := probeServedModels(ctx, cfg.Endpoint); err != nil {
		fmt.Fprintf(&b, "local endpoint %s unreachable (%s)", cfg.Endpoint, oneLine(err.Error(), 120))
	} else {
		fmt.Fprintf(&b, "local endpoint %s up, %d models served", cfg.Endpoint, len(ids))
	}
	if model, _ := seat["model"].(string); model == "" {
		b.WriteString("; no local agent seat")
	} else {
		verdict, _ := seat["verdict"].(string)
		if verdict == "" {
			verdict = "unknown"
		}
		fmt.Fprintf(&b, "; agent seat %s: %s", model, verdict)
		if n, ok := seat["in_flight"]; ok {
			fmt.Fprintf(&b, ", %v in flight", n)
		}
		if n, ok := seat["ctx_tokens"]; ok {
			fmt.Fprintf(&b, ", ctx %v", n)
		}
		for _, k := range []string{"inflight_probe_error", "ctx_probe_error"} {
			if e, _ := seat[k].(string); e != "" {
				b.WriteString(" (" + k + ": " + oneLine(e, 100) + ")")
			}
		}
	}
	var gaps []string
	for _, r := range cfg.ModelRoutes() {
		if r.Effective == "" {
			// A box with no forecast model but fleet nodes to forward to is not left without it:
			// offload_forecast in auto sends the work to a node, so it does not defer here.
			if r.StatusKey == "forecast" && len(cfg.DelegateRemotes) > 0 {
				continue
			}
			gaps = append(gaps, r.StatusKey)
		}
	}
	if len(gaps) > 0 {
		b.WriteString("; no model, so these defer here: " + strings.Join(gaps, ", "))
	}
	return b.String()
}

// oneLine collapses every whitespace run (newlines included) to one space and
// caps the result at max runes, so a probe error or a lease reason can never
// break a verdict line.
func oneLine(s string, max int) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > max {
		return string(r[:max]) + "…"
	}
	return s
}

// statusPair is the "pair" block: which way this box's PAIR emitter reports (local ingress, node-info
// fallback, relay <member route URL>, or off with the reason) and, for the two ingress modes, whether the ingress accepts a
// connection (ingress_reachable). nil (absent from the full answer) when
// pair_workloads_enabled is off. It reads the per-config emitter the wire headers use (identity, and in
// auto relay mode the delegate_remotes' health, cached), so a status call probes nothing a call just did.
func statusPair(cfg config.Config) any {
	if !cfg.PairWorkloadsEnabled {
		return nil
	}
	m := pairworkloads.ModeFor(cfg)
	out := map[string]any{"mode": m.Mode}
	if m.Relay != "" {
		out["relay"] = m.Relay
	}
	if m.Reason != "" {
		out["reason"] = m.Reason
	}
	// ingress_reachable: one 1 s TCP dial to the ingress the cards are posted to. Mode comes from identity and says nothing
	// about a listener, so a box with PAIR installed and its ingress off read "local ingress" while every card failed. Absent
	// when nothing is dialled (mode off, or a relay).
	if p, checked := pairworkloads.ProbeIngress(cfg, pairworkloads.IngressDialTimeout); checked {
		out["ingress_reachable"] = p.Reachable
		if !p.Reachable {
			out["ingress_fix"] = pairworkloads.IngressFix
		}
	}
	return out
}
