// Package placement is the ONE decision table of the composite tier (ADR
// 0052, 0.116.0): it turns (task class, token need, quality gate,
// context_class, budget, live occupancy, live guards) into a Decision — which
// layer, which seat, on which device pin, and why. It exists as a pure package
// because three callers must agree on the same answer: the local box placing
// its own work, the delegator placing a contract onto a remote node's
// advertised layers (built from health rows through FromRows), and the node
// itself re-running the decision for the layer a contract names, with its OWN
// live readers so the display-card guards are evaluated where the card is
// (council R5: no second "fit" heuristic across layers). Everything the table
// needs about the machine arrives through Live; nothing here execs, dials or
// loads a model — the readers do, and only through the memoised Snapshot.
package placement

import (
	"fmt"
	"strings"

	"github.com/dmmdea/offload-harness/internal/config"
	"github.com/dmmdea/offload-harness/internal/core"
)

// Class is the task class the table keys on. It is a closed vocabulary rather
// than the caller's free-form kind because each class maps to exactly one
// default (layer, role) pair and a misspelt class must not silently take the
// agent row.
type Class string

const (
	// ClassMechanical is single-shot mechanical text (summarize / classify /
	// extract / triage): the cascade's router rung on the single layer, or the
	// display layer's twin when the pair holds the cards and the layer is awake.
	ClassMechanical Class = "mechanical"
	// ClassAgent is a delegation contract: the home agent seat by default (the
	// flagship triple when it carries one, else the pair), the pair's long seat
	// on window overflow, the triple's long seat on an explicit context_class
	// long.
	ClassAgent Class = "agent"
	// ClassOCR is the ocr vision role (single layer, device 2 on <node-b>).
	ClassOCR Class = "ocr"
	// ClassVision is the vision role (the pair's vl-32b); documentary — no
	// media row is placed here.
	ClassVision Class = "vision"
)

// Layer names the table resolves by. They are the closed set config.ValidateLayers
// admits on a composite box, named here so a row that says "the pair's long
// seat" reads the same literal the fixture and the tier table declare.
const (
	LayerSingle  = "single"
	LayerPair    = "pair"
	LayerTriple  = "triple"
	LayerDisplay = "display"
)

// Seat roles the rows key on — the same closed vocabulary config holds
// LayerSeat.Role to.
const (
	RoleRouter = "router"
	RoleAgent  = "agent"
	RoleLong   = "long"
	RoleOCR    = "ocr"
	RoleVision = "vision"
)

// defaultMaxTokens is the completion budget assumed when a request carries
// none: the harness's usual max_tokens for an agent step, so a contract that
// omits it is still measured against a window with room to answer.
const defaultMaxTokens = 1024

// Request is everything the table needs to know about ONE unit of work. It
// carries an estimate, never a tokenizer count, because placement happens
// before any seat is touched (the estimate leans conservative: chars/3).
type Request struct {
	Class Class
	// EstTokens is the prompt-side estimate (EstimateTokens over goal, docs,
	// schema and acceptance).
	EstTokens int
	// MaxTokens is the completion budget (0 → 1024). need = EstTokens + MaxTokens
	// is what a window must hold.
	MaxTokens int
	// QualityGated is true when the contract carries acceptance checks or an
	// output_schema. Recorded for the reason text; the table never trades a
	// gated contract down to a weaker seat (council R2 removed the only row
	// that would have).
	QualityGated bool
	// ContextClass is "" (the estimate decides) or core.ContextClassLong (the
	// caller asks for the triple's long seat explicitly).
	ContextClass string
	// BudgetSec is the contract's timeout_sec (0 → core.AgentTimeoutSecDefault);
	// it bounds the prefill feasibility check on a long seat.
	BudgetSec int
	// RouteKey (mechanical only) is the cascade route being placed
	// (workhorse | triage | escalation) — the key into a router seat's
	// model_map when the display layer substitutes its twin.
	RouteKey string
}

// SeatState is one live occupancy reading. Known=false means "could not
// read" — the table treats that as NEUTRAL for occupancy (no saturation note,
// no wait) because occupancy only shapes the reason and the wait, never a
// guard; a guard that cannot read refuses instead.
type SeatState struct {
	Known    bool
	Loaded   bool
	Inflight int
}

// Presence is the operator-presence reading the presence guard consumes.
// Mode echoes the config (present | away | auto); Known=false means the probe
// could not tell (no console session, an API failure) and the guard refuses.
type Presence struct {
	Mode    string
	Known   bool
	Away    bool
	Locked  bool
	IdleSec int
	Note    string
}

// Live is the reader contract: how the table sees the machine. Every reader
// may be nil (= unknown): a guard whose reader is nil refuses (fail closed)
// unless Verdict supplies a remote row's own answer; an occupancy reader that
// is nil is neutral. The local box builds it from a Snapshot (memoised, read
// once per decision); a delegator builds it from a remote node's health rows
// through FromRows, where only Seat and Verdict are set — the display-card
// numbers were read where the card is and are carried as the row's verdict.
type Live struct {
	// Seat reads a (layer, role) seat's live occupancy.
	Seat func(layer, role string) SeatState
	// DeviceFree reads a device's free VRAM in GiB by CUDA index or GPU-UUID
	// prefix; !ok = not visible = refuse.
	DeviceFree func(device string) (float64, bool)
	// DeviceIndex resolves a GPU-UUID prefix to the CUDA index nvidia-smi
	// reports for it, so a UUID-pinned display device (<node-b> pins it by
	// UUID because the board reorders indices on power loss) can be matched
	// against a seat's index pin. !ok = cannot resolve = the guard refuses.
	DeviceIndex func(device string) (string, bool)
	// ScreenCards names, as CUDA indices, the cards the driver says drive the operator's monitor
	// (gpuprobe.Device.DrivesDisplay). The display_floor guard uses it to CONTRADICT a declared
	// display_device that is not among them: the floor would be guarding a card that is not the
	// desktop's. nil, or a nil/empty answer (no card flagged, or a reading that cannot say which),
	// contradicts nothing, so a guard with no evidence trusts the declaration as it did before this
	// reader existed. display_device "auto" reads it the other way round: the one card named IS the
	// display card, and no reader, no card or several refuse. A remote row carries none: the node's
	// own verdict already includes the check.
	ScreenCards func() []string
	// WatcherAlive says whether the display layer's post-admission watcher (internal/displaywatch) is
	// checking on this box, from the heartbeat it leaves (internal/displaystate.Alive), and why not in
	// words. The display layer's presence guard asks it: a twin admitted onto the operator's card with
	// nothing watching it stays there until llama-swap's idle ttl however soon the operator is back.
	// nil refuses on the display layer's presence guard (fail closed, like every reader), except where
	// the presence reader is nil too and a remote row's own verdict stands for both. ResidentVerdict,
	// which the watcher itself calls, never reads it: a watcher must not unload twins because of its
	// own bookkeeping.
	WatcherAlive func() (bool, string)
	// HostFree reads free host RAM in GiB; !ok = refuse on the host_ram guard.
	HostFree func() (float64, bool)
	// Presence reads the operator-presence state (ProbePresence).
	Presence func() Presence
	// Verdict returns a remote row's own admissibility for a layer and the
	// node's reason (nil = no verdict). It stands in for a guard ONLY where
	// that guard's reader is nil: a live reading always wins over a carried
	// verdict, and the node re-checks at admission anyway. The reason rides
	// along so a delegator's defer can say what the node saw ("free 3.0 GiB −
	// footprint 10.5 < floor 4"), not merely that it refused.
	Verdict func(layer string) (verdict *bool, reason string)
	// CardsHeld reports whether a lease this process does not hold sits on any card the
	// pins name (PCI-order indices or UUID prefixes: a seat's Device split by DeviceList),
	// and says why. It is how the table learns that the flagship layer's cards intersect a
	// render's, so the agent lane takes the next layer whose cards are free (agent row 5).
	// nil = unknown, which changes nothing: a remote row's Live carries none, and the node
	// that owns the cards decides at admission.
	CardsHeld func(pins []string) (held bool, why string)
}

// Decision is what the table hands back: the Placed block every result
// publishes, plus the three flags a caller acts on. On a Defer whose cause is
// a layer that exists (a guard, an infeasible prefill), Placed.Layer names it;
// on a Defer with no candidate layer at all (no layer serves the class, no
// window holds the contract) Layer is the largest-window layer considered or
// "" when there was none — the reason always says which.
type Decision struct {
	core.Placed
	// Wait asks the caller to hold in the capacity wait until the seat named
	// in Evicts drains, then run (the pair-long eviction rule, council R1).
	Wait bool
	// Defer is a refusal; DeferClass is core.DeferClassContract (the contract
	// cannot be served as written) or core.DeferClassCapacity (a guard refused
	// right now; Guard names it).
	Defer      bool
	DeferClass string
}

// EstimateTokens is the prompt-side estimate every placement starts from:
// ceil(chars/3) over goal, each context doc's name and text, the raw output
// schema and every acceptance string — the exact arithmetic
// delegate.EstimateTokens has always used, moved here so the delegate can call
// this and both sides of the wire size a contract identically. chars/3 is a
// deliberate conservative bound, not a tokenizer: it overshoots English prose
// by ~33 % and is used only as a gate, never to claim a fit.
func EstimateTokens(c core.AgentContract) int {
	chars := len(c.Goal) + len(c.OutputSchema)
	for _, d := range c.Context {
		chars += len(d.Name) + len(d.Text)
	}
	for _, a := range c.Acceptance {
		chars += len(a)
	}
	return (chars + 2) / 3
}

// RequestForContract builds the agent-class Request for a contract from the
// estimate and completion budget the caller already computed, so the two
// agent doors, the delegate runner and the node all describe a contract to
// the table the same way (quality gate = acceptance or schema present;
// budget = timeout_sec; class = the contract's context_class).
func RequestForContract(c core.AgentContract, est, maxTokens int) Request {
	return Request{
		Class:        ClassAgent,
		EstTokens:    est,
		MaxTokens:    maxTokens,
		QualityGated: len(c.Acceptance) > 0 || len(c.OutputSchema) > 0,
		ContextClass: c.ContextClass,
		BudgetSec:    budgetSecFor(c),
	}
}

// budgetSecFor is the wall placement sizes a contract's prefill against: its
// timeout_sec, or the wire CAP for a contract the caller left unsized
// (timeout_auto, register D-03) — the executing node sizes that wall from its
// seat's rate anywhere inside the cap, so deferring it here at the 300 s
// default would refuse work the node would have given 900 s.
func budgetSecFor(c core.AgentContract) int {
	if c.TimeoutAuto {
		return core.AgentTimeoutSecCap
	}
	return c.TimeoutSec
}

// need is the tokens a window must hold for req: the prompt estimate plus the
// completion budget (defaulted), never the estimate alone — a contract that
// fits its prompt with no room to answer does not fit.
func (r Request) need() int {
	mt := r.MaxTokens
	if mt <= 0 {
		mt = defaultMaxTokens
	}
	return r.EstTokens + mt
}

// Need is the tokens a window must hold for the request: the prompt estimate plus the
// completion budget. Exported so the delegator sizes a local seat against a contract the
// way the table does.
func (r Request) Need() int { return r.need() }

// budget is the contract's wall budget with the door's default applied.
func (r Request) budget() int {
	if r.BudgetSec <= 0 {
		return core.AgentTimeoutSecDefault
	}
	return r.BudgetSec
}

// Decide runs the table over every declared layer. A box with no layers gets
// the zero Decision — the caller publishes nothing and behaves exactly as the
// pre-layer build (the byte-identical constraint).
func Decide(req Request, layers []config.LayerSpec, live Live) Decision {
	if len(layers) == 0 {
		return Decision{}
	}
	return decide(req, layers, live, "")
}

// DecideOnLayer is Decide restricted to one named layer: the node uses it for
// the layer a contract carries (contract.layer), the delegator for a remote's
// single advertised layer. Every other layer's OCCUPANCY is still read (the
// single layer's time-share note needs the pair's state) — only the CHOICE is
// pinned. A dormant layer named explicitly is a capacity defer: the operator
// decides when it wakes, never a contract.
func DecideOnLayer(req Request, layers []config.LayerSpec, name string, live Live) Decision {
	if len(layers) == 0 {
		return Decision{}
	}
	l, ok := findLayer(layers, name)
	if !ok {
		return deferContract("", fmt.Sprintf("layer %s is not declared on this box", name))
	}
	if l.Dormant {
		return Decision{Placed: core.Placed{Tier: l.Tier, Layer: l.Name, Reason: fmt.Sprintf("layer %s is dormant (operator decision)", l.Name)}, Defer: true, DeferClass: core.DeferClassCapacity}
	}
	return decide(req, layers, live, name)
}

// decide is the table. `only` is "" for the free choice or a layer name that
// pins it; allowed() gates every CHOICE while occupancy reads stay global.
func decide(req Request, layers []config.LayerSpec, live Live, only string) Decision {
	t := table{req: req, layers: layers, live: live, only: only}
	switch req.Class {
	case ClassMechanical:
		return t.mechanical()
	case ClassOCR:
		return t.byRole(LayerSingle, RoleOCR, "ocr → the single layer's ocr seat")
	case ClassVision:
		return t.vision()
	case ClassAgent:
		return t.agent()
	}
	return deferContract("", fmt.Sprintf("task class %q is not one the placement table serves (mechanical, agent, ocr, vision)", req.Class))
}

// table is one evaluation's state; its methods are the rows.
type table struct {
	req    Request
	layers []config.LayerSpec
	live   Live
	only   string
}

func (t table) allowed(name string) bool { return t.only == "" || t.only == name }

// choosable is a layer the free choice may land on: declared, not dormant,
// and not excluded by a restriction.
func (t table) choosable(name string) (config.LayerSpec, bool) {
	l, ok := findLayer(t.layers, name)
	if !ok || l.Dormant || !t.allowed(name) {
		return config.LayerSpec{}, false
	}
	return l, true
}

func (t table) seat(layer, role string) (config.LayerSpec, config.LayerSeat, bool) {
	l, ok := t.choosable(layer)
	if !ok {
		return config.LayerSpec{}, config.LayerSeat{}, false
	}
	s, ok := findSeat(l, role)
	return l, s, ok
}

// occupancy reads a seat's live state regardless of the restriction —
// another layer's load is a fact about the machine, not a choice.
func (t table) occupancy(layer, role string) SeatState {
	if t.live.Seat == nil {
		return SeatState{}
	}
	return t.live.Seat(layer, role)
}

// admissible runs LayerAdmissible with the layer's carried verdict, and on a
// refusal that the node itself had already recorded, appends the node's own
// reason so the delegator's defer names the reading the card actually gave.
func (t table) admissible(l config.LayerSpec, s config.LayerSeat) (ok bool, reason, guard string) {
	var (
		v          *bool
		nodeReason string
	)
	if t.live.Verdict != nil {
		v, nodeReason = t.live.Verdict(l.Name)
	}
	ok, reason, guard = LayerAdmissible(l, s, t.live, v)
	if !ok && v != nil && !*v && nodeReason != "" {
		reason += " — node reports: " + nodeReason
	}
	return ok, reason, guard
}

// agentHome names the layer whose agent seat takes the free choice: the triple
// when it declares an agent seat and is neither opt-in nor dormant, otherwise
// the pair. From 2026-09-21 to 2026-10-04 <node-b>'s home was its three-card
// seat (operator 2026-09-19: "the 3 card tier as the agent seat now and the 2
// card tier to be the opt in one"); since 2026-10-04 the harness runs on the
// pair again and the three-card seat is opencode's alone, so the blackwell-3x16
// seed declares no triple. The rule stays for any box that declares one: a
// triple carrying a non-opt-in agent seat is the default and the pair is entered
// by name; a box whose triple is opt-in (or absent) keeps the pair.
func (t table) agentHome() string { return AgentHome(t.layers) }

// AgentHome names the layer whose agent seat takes the free choice (see table.agentHome).
func AgentHome(layers []config.LayerSpec) string {
	if l, ok := findLayer(layers, LayerTriple); ok && !l.OptIn && !l.Dormant {
		if _, ok := findSeat(l, RoleAgent); ok {
			return LayerTriple
		}
	}
	return LayerPair
}

// ChainSeat is one local agent seat a contract may run on.
type ChainSeat struct {
	Layer config.LayerSpec
	Seat  config.LayerSeat
}

// AgentChain lists the local agent seats a contract may run on, in the order the table
// tries them. named != "" is a contract that names its layer: that layer's agent seat alone
// (it runs there or waits there). Otherwise the home layer's seat first, then every other
// declared layer's agent seat in declared order, skipping opt-in layers (never entered
// unnamed) and dormant ones. need > 0 drops a seat whose served window cannot hold the
// contract (a seat that declares no window is kept: it cannot be sized, so it is not
// excluded on a guess). The delegator reads it to decide whether the local box is busy for
// a contract, and the table reads it to fall back when the home seat's cards are held, so
// the two cannot disagree about which seats exist.
func AgentChain(layers []config.LayerSpec, named string, need int) []ChainSeat {
	if len(layers) == 0 {
		return nil
	}
	fits := func(s config.LayerSeat) bool { return need <= 0 || s.CtxTokens <= 0 || need <= s.CtxTokens }
	if named != "" {
		l, ok := findLayer(layers, named)
		if !ok || l.Dormant {
			return nil
		}
		s, ok := findSeat(l, RoleAgent)
		if !ok {
			return nil
		}
		return []ChainSeat{{Layer: l, Seat: s}}
	}
	home := AgentHome(layers)
	var out []ChainSeat
	if l, ok := findLayer(layers, home); ok && !l.Dormant {
		if s, ok := findSeat(l, RoleAgent); ok && fits(s) {
			out = append(out, ChainSeat{Layer: l, Seat: s})
		}
	}
	for _, l := range layers {
		if l.Name == home || l.OptIn || l.Dormant {
			continue
		}
		if s, ok := findSeat(l, RoleAgent); ok && fits(s) {
			out = append(out, ChainSeat{Layer: l, Seat: s})
		}
	}
	return out
}

// homeAgentModel names the default agent seat (agentHome's) for eviction and
// time-share notes; "" when the box has none.
func (t table) homeAgentModel() string {
	if l, ok := findLayer(t.layers, t.agentHome()); ok {
		if s, ok := findSeat(l, RoleAgent); ok {
			return s.Model
		}
	}
	return ""
}

// mechanical is row 2: the single router, or the display twin when the pair
// holds the cards and the display layer is awake and its guards pass.
func (t table) mechanical() Decision {
	home := t.agentHome()
	pair := t.occupancy(home, RoleAgent)
	pairLoaded := pair.Known && pair.Loaded
	single, router, haveSingle := t.seat(LayerSingle, RoleRouter)

	var refusal string
	if display, twin, ok := t.seat(LayerDisplay, RoleRouter); ok && (pairLoaded || t.only == LayerDisplay) {
		seat := twin.ModelMap[t.req.RouteKey]
		if seat == "" {
			refusal = fmt.Sprintf("display layer has no twin for route %q", t.req.RouteKey)
		} else if ok, reason, guard := t.admissible(display, twin); ok {
			return Decision{Placed: core.Placed{
				Tier: display.Tier, Layer: display.Name, Role: RoleRouter, Seat: seat, Devices: twin.DeviceList(),
				Reason: fmt.Sprintf("mechanical text → display layer (router twin %s on device %s; the %s holds its cards): %s", seat, twin.Device, home, reason),
			}}
		} else {
			refusal = fmt.Sprintf("display layer refused (%s: %s)", guard, reason)
			if !haveSingle {
				return Decision{Placed: core.Placed{Tier: display.Tier, Layer: display.Name, Role: RoleRouter, Reason: refusal, Guard: guard}, Defer: true, DeferClass: core.DeferClassCapacity}
			}
		}
	}
	if !haveSingle {
		return deferContract("", t.restricted("no layer serves mechanical text (role router)"))
	}
	reason := fmt.Sprintf("mechanical text → single layer (router rung on device %s)", router.Device)
	d := Decision{Placed: core.Placed{Tier: single.Tier, Layer: single.Name, Role: RoleRouter, Devices: router.DeviceList()}}
	if pairLoaded {
		reason += fmt.Sprintf("; the single layer time-shares the %s's cards — the rung waits behind or displaces the %s seat", home, home)
		d.Evicts = t.homeAgentModel()
	}
	if refusal != "" {
		reason += "; " + refusal
	}
	d.Reason = reason
	return d
}

// byRole is row 3: a documentary placement onto a fixed (layer, role).
func (t table) byRole(layer, role, why string) Decision {
	l, s, ok := t.seat(layer, role)
	if !ok {
		return deferContract("", t.restricted(fmt.Sprintf("no layer serves role %s on this box", role)))
	}
	return Decision{Placed: core.Placed{Tier: l.Tier, Layer: l.Name, Role: role, Seat: s.Model, Devices: s.DeviceList(), CtxTokens: s.CtxTokens, Reason: fmt.Sprintf("%s (%s on device %s)", why, s.Model, s.Device)}}
}

// agent is rows 4–8.
func (t table) agent() Decision {
	need := t.req.need()
	// Row 4: an explicit long ask takes the biggest long-context layer the box
	// declares — the triple's guarded long seat where one exists, otherwise the
	// pair's. The fallback is the 2026-09-10 operator rule (RAM is overflow
	// only): the three-card Flash-Next arms held 28-32 expert layers in host
	// memory and were removed from the tier table (0.115.4), so the reference
	// box declares NO triple layer and `context_class: long` means the pair's
	// 262k twin. Refusing it instead would make the field dead on every box
	// that ships today, and the pair's long seat is measured (pp 1,197 t/s).
	if t.req.ContextClass == core.ContextClassLong {
		if l, s, ok := t.seat(LayerTriple, RoleLong); ok {
			return t.longSeat(l, s, need, fmt.Sprintf("context_class long → %s layer's long seat", l.Name))
		}
		if d, ok := t.pairLong(need, fmt.Sprintf("context_class long (~%d tokens) → the pair's long seat", need)); ok {
			return d
		}
		return deferContract("", t.restricted("no layer serves context_class long on this box"))
	}
	// Row 4b (register A-100): a contract that NAMES a layer runs on that
	// layer's agent seat. Rows 5–7 key on the pair and the triple, so before
	// this a restriction to any other name only narrowed them to nothing and
	// the request deferred "no layer serves an agent contract" — the reason a
	// box declares a second layer whose agent seat is not the planner default
	// (the ampere-16 <node-c>'s 35B digest seat beside its 27B GSQ on the one
	// card) was unreachable by contract at all. The pair keeps row 5, with its
	// saturation note; every other named layer resolves here, under its own
	// guards where it declares any — except `single` on a box that ALSO
	// declares a pair: there the single layer's agent seat is the tier's
	// one-card identity on the pair's own cards, never an agent placement
	// (council R2: overflow is recorded, not moved), and the request keeps
	// deferring as it always did.
	home := t.agentHome()
	_, hasHome := findLayer(t.layers, home)
	if t.only != "" && t.only != home {
		if l, s, ok := t.seat(t.only, RoleAgent); ok && !(t.only == LayerSingle && hasHome && s.MaxInflight == 0) {
			return t.requestedAgent(l, s, need)
		}
	}
	largest, largestLayer := 0, ""
	note := func(s config.LayerSeat, layer string) {
		if s.CtxTokens > largest {
			largest, largestLayer = s.CtxTokens, layer
		}
	}
	// Row 5: fits the home agent seat (agentHome: the flagship triple, or the
	// pair) — always, saturation recorded only.
	if l, s, ok := t.seat(home, RoleAgent); ok {
		note(s, l.Name)
		if need <= s.CtxTokens {
			d := Decision{Placed: core.Placed{Tier: l.Tier, Layer: l.Name, Role: RoleAgent, Seat: s.Model, Devices: s.DeviceList(), CtxTokens: s.CtxTokens}}
			reason := fmt.Sprintf("agent contract (~%d tokens) fits the %s's agent seat %s (window %d)", need, l.Name, s.Model, s.CtxTokens)
			// Row 5c (plan P4): the home seat's cards are held by a lease this process does
			// not hold. A card-2 render does not need the contract to wait when the single
			// layer's card-0 seat is free: take the next declared layer whose cards are free;
			// with none, keep the home seat and queue at its gate.
			if held, why := t.cardsHeld(s); held {
				if fb, ok := t.heldFallback(l, s, need, why); ok {
					return fb
				}
				d.Reason = reason + fmt.Sprintf("; the %s's cards are held (%s) and no local layer has free cards for this contract: it queues at the seat's gate, and the delegator may route it to another node", l.Name, why)
				return d
			}
			st := t.occupancy(l.Name, RoleAgent)
			// Row 5d: dynamic multi-tier flexibility when the home seat is cold.
			// (1) If a heavy non-agent seat (e.g. a single-card OCR seat) is already loaded on
			//     a card of the home layer, pick the first free fallback layer whose cards do
			//     not collide with it so we don't evict active utility work.
			// (2) If a fallback agent seat is already warm and unsaturated (and holds the
			//     contract's window), reuse it instead of paying a cold swap; once saturated,
			//     fall through to home (e.g. scaling up from 2-card pair to 3-card triple).
			if t.only == "" && !(st.Known && st.Loaded) {
				if conflict, ok := t.heavyLoadedConflict(l.Name, s); ok {
					if fb, ok := t.conflictFallback(l, s, need, conflict); ok {
						return fb
					}
				}
				if st.Known {
					if fb, ok := t.warmFallback(l, s, need); ok {
						return fb
					}
				}
			}
			if st.Known && st.Loaded && s.MaxInflight > 0 && st.Inflight >= s.MaxInflight {
				reason += fmt.Sprintf("; %s at %d/%d in flight — queued in the seat (recorded, not re-placed: no other layer can hold this contract beside a loaded %s)", l.Name, st.Inflight, s.MaxInflight, l.Name)
			}
			d.Reason = reason
			return d
		}
	} else if l, s, ok := t.seat(LayerSingle, RoleAgent); ok && !hasHome {
		// Row 5b: a box that declares no pair (one card — the ampere-16 <node-c>)
		// places the free choice on the single layer's agent seat, the planner
		// default under a layer name. Without this row the node's first layer
		// declaration made it INELIGIBLE for every contract it ran the day
		// before: the delegator's gate is "the table places it", and the table
		// had no row for a single-layer agent seat. The fast layer beside it
		// is reachable by name only (row 4b): the free choice never drifts onto
		// a seat whose blind coverage measured 4.65 against the default's 8.53.
		note(s, l.Name)
		if need <= s.CtxTokens {
			return Decision{Placed: core.Placed{Tier: l.Tier, Layer: l.Name, Role: RoleAgent, Seat: s.Model, Devices: s.DeviceList(), CtxTokens: s.CtxTokens,
				Reason: fmt.Sprintf("agent contract (~%d tokens) fits the single layer's agent seat %s (window %d); this box declares no pair", need, s.Model, s.CtxTokens)}}
		}
	}
	// Row 6: window overflow onto the pair's long seat, waiting out a busy agent seat.
	if l, s, ok := t.seat(LayerPair, RoleLong); ok {
		note(s, l.Name)
		agentWindow := 0
		if as, ok := findSeat(l, RoleAgent); ok {
			agentWindow = as.CtxTokens
		}
		if d, ok := t.pairLong(need, fmt.Sprintf("window overflow (need ~%d > %d); the pair's long seat holds it", need, agentWindow)); ok {
			return d
		}
	}
	// Row 7: the triple's long seat, on boxes whose pair has no long seat (or when restricted to it).
	if l, s, ok := t.seat(LayerTriple, RoleLong); ok {
		note(s, l.Name)
		if need <= s.CtxTokens {
			return t.longSeat(l, s, need, fmt.Sprintf("window overflow (need ~%d) → %s layer's long seat", need, l.Name))
		}
	}
	// Row 8.
	if largest == 0 {
		return deferContract("", t.restricted("no layer serves an agent contract (roles agent / long)"))
	}
	return deferContract(largestLayer, t.restricted(fmt.Sprintf("contract needs ~%d tokens; no layer window holds it (largest %d)", need, largest)))
}

// cardsHeld asks the live reader whether a lease holds the cards a seat is pinned to. No
// reader, or a seat with no pin, is not held: unknown changes nothing.
func (t table) cardsHeld(s config.LayerSeat) (bool, string) {
	if t.live.CardsHeld == nil {
		return false, ""
	}
	pins := s.DeviceList()
	if len(pins) == 0 {
		return false, ""
	}
	return t.live.CardsHeld(pins)
}

// heldFallback is row 5c: the next declared layer, after the home layer whose cards a lease
// holds, whose agent seat fits the contract and whose cards are free. A free choice only: a
// contract that names its layer (t.only) runs there or waits there.
func (t table) heldFallback(home config.LayerSpec, homeSeat config.LayerSeat, need int, why string) (Decision, bool) {
	if t.only != "" {
		return Decision{}, false
	}
	for _, c := range AgentChain(t.layers, "", need) {
		if c.Layer.Name == home.Name {
			continue
		}
		if held, _ := t.cardsHeld(c.Seat); held {
			continue
		}
		return Decision{Placed: core.Placed{Tier: c.Layer.Tier, Layer: c.Layer.Name, Role: RoleAgent, Seat: c.Seat.Model, Devices: c.Seat.DeviceList(), CtxTokens: c.Seat.CtxTokens,
			Reason: fmt.Sprintf("agent contract (~%d tokens): the %s's agent seat %s is on held cards (%s), so the fallback is the %s layer's agent seat %s on device %s, whose cards are free (window %d)",
				need, home.Name, homeSeat.Model, why, c.Layer.Name, c.Seat.Model, c.Seat.Device, c.Seat.CtxTokens)}}, true
	}
	return Decision{}, false
}

// vision places a multimodal (ClassVision) call across declared RoleVision seats.
// When only one layer declares RoleVision (the classic pair-only layout), behavior
// is identical to byRole(LayerPair, RoleVision). When multiple layers declare
// RoleVision (e.g. triple + pair + single vision-capable Strata seats), free choice
// prefers an already-loaded seat on free cards (zero cold swap, zero eviction), then
// the highest-priority free layer without lease or heavy-seat contention.
func (t table) vision() Decision {
	if t.only != "" {
		return t.byRole(t.only, RoleVision, fmt.Sprintf("vision → the %s layer's vision seat", t.only))
	}
	var cands []ChainSeat
	home := t.agentHome()
	if l, s, ok := t.seat(home, RoleVision); ok {
		cands = append(cands, ChainSeat{Layer: l, Seat: s})
	}
	for _, l := range t.layers {
		if l.Name == home || l.OptIn || l.Dormant {
			continue
		}
		if s, ok := findSeat(l, RoleVision); ok {
			cands = append(cands, ChainSeat{Layer: l, Seat: s})
		}
	}
	if len(cands) == 0 {
		return deferContract("", t.restricted("no layer serves role vision on this box"))
	}
	if len(cands) == 1 {
		c := cands[0]
		return Decision{Placed: core.Placed{
			Tier: c.Layer.Tier, Layer: c.Layer.Name, Role: RoleVision, Seat: c.Seat.Model,
			Devices: c.Seat.DeviceList(), CtxTokens: c.Seat.CtxTokens,
			Reason: fmt.Sprintf("vision → the %s's vision seat (%s on device %s)", c.Layer.Name, c.Seat.Model, c.Seat.Device),
		}}
	}
	// 1. Prefer any already-loaded vision seat (or same-model agent seat) on unheld cards.
	for _, c := range cands {
		if held, _ := t.cardsHeld(c.Seat); held {
			continue
		}
		st := t.occupancy(c.Layer.Name, RoleVision)
		if !(st.Known && st.Loaded) {
			if as, ok := findSeat(c.Layer, RoleAgent); ok && strings.EqualFold(as.Model, c.Seat.Model) {
				st = t.occupancy(c.Layer.Name, RoleAgent)
			}
		}
		if st.Known && st.Loaded {
			return Decision{Placed: core.Placed{
				Tier: c.Layer.Tier, Layer: c.Layer.Name, Role: RoleVision, Seat: c.Seat.Model,
				Devices: c.Seat.DeviceList(), CtxTokens: c.Seat.CtxTokens,
				Reason: fmt.Sprintf("vision → warm %s layer's vision seat (%s on device %s, already loaded)", c.Layer.Name, c.Seat.Model, c.Seat.Device),
			}}
		}
	}
	// 2. Otherwise pick the highest-priority vision seat with unheld cards and no heavy loaded conflict.
	for _, c := range cands {
		if held, _ := t.cardsHeld(c.Seat); held {
			continue
		}
		if _, conflict := t.heavyLoadedConflict(c.Layer.Name, c.Seat); conflict {
			continue
		}
		return Decision{Placed: core.Placed{
			Tier: c.Layer.Tier, Layer: c.Layer.Name, Role: RoleVision, Seat: c.Seat.Model,
			Devices: c.Seat.DeviceList(), CtxTokens: c.Seat.CtxTokens,
			Reason: fmt.Sprintf("vision → the %s's vision seat (%s on device %s)", c.Layer.Name, c.Seat.Model, c.Seat.Device),
		}}
	}
	// 3. Fallback: first unheld layer, else the home vision candidate.
	for _, c := range cands {
		if held, _ := t.cardsHeld(c.Seat); !held {
			return Decision{Placed: core.Placed{
				Tier: c.Layer.Tier, Layer: c.Layer.Name, Role: RoleVision, Seat: c.Seat.Model,
				Devices: c.Seat.DeviceList(), CtxTokens: c.Seat.CtxTokens,
				Reason: fmt.Sprintf("vision → the %s's vision seat (%s on device %s)", c.Layer.Name, c.Seat.Model, c.Seat.Device),
			}}
		}
	}
	c := cands[0]
	return Decision{Placed: core.Placed{
		Tier: c.Layer.Tier, Layer: c.Layer.Name, Role: RoleVision, Seat: c.Seat.Model,
		Devices: c.Seat.DeviceList(), CtxTokens: c.Seat.CtxTokens,
		Reason: fmt.Sprintf("vision → the %s's vision seat (%s on device %s)", c.Layer.Name, c.Seat.Model, c.Seat.Device),
	}}
}

// heavyLoadedConflict reports whether a loaded non-agent heavy seat (footprint >= 4 GiB,
// e.g. a dedicated OCR VLM) currently occupies any card of `seat`.
func (t table) heavyLoadedConflict(layerName string, seat config.LayerSeat) (string, bool) {
	pins := seat.DeviceList()
	if len(pins) == 0 || t.live.Seat == nil {
		return "", false
	}
	pinSet := map[string]bool{}
	for _, p := range pins {
		pinSet[p] = true
	}
	for _, l := range t.layers {
		for _, other := range l.Seats {
			if other.Role == RoleAgent || other.Role == RoleRouter || other.Model == "" {
				continue
			}
			if strings.EqualFold(other.Model, seat.Model) {
				continue
			}
			if other.FootprintGiB < 4.0 {
				continue
			}
			overlaps := false
			for _, op := range other.DeviceList() {
				if pinSet[op] {
					overlaps = true
					break
				}
			}
			if !overlaps {
				continue
			}
			st := t.occupancy(l.Name, other.Role)
			if st.Known && st.Loaded {
				return fmt.Sprintf("%s seat %s is loaded on device %s", other.Role, other.Model, other.Device), true
			}
		}
	}
	return "", false
}

// conflictFallback picks the next free layer in AgentChain whose cards neither carry
// a lease nor overlap a loaded heavy utility seat.
func (t table) conflictFallback(home config.LayerSpec, homeSeat config.LayerSeat, need int, why string) (Decision, bool) {
	for _, c := range AgentChain(t.layers, "", need) {
		if c.Layer.Name == home.Name {
			continue
		}
		if held, _ := t.cardsHeld(c.Seat); held {
			continue
		}
		if _, conflict := t.heavyLoadedConflict(c.Layer.Name, c.Seat); conflict {
			continue
		}
		return Decision{Placed: core.Placed{
			Tier: c.Layer.Tier, Layer: c.Layer.Name, Role: RoleAgent, Seat: c.Seat.Model,
			Devices: c.Seat.DeviceList(), CtxTokens: c.Seat.CtxTokens,
			Reason: fmt.Sprintf("agent contract (~%d tokens): %s's agent seat %s conflicts with active utility work (%s), so using %s layer's agent seat %s on device %s (window %d)",
				need, home.Name, homeSeat.Model, why, c.Layer.Name, c.Seat.Model, c.Seat.Device, c.Seat.CtxTokens),
		}}, true
	}
	return Decision{}, false
}

// warmFallback reuses an already-loaded, unsaturated fallback layer seat instead of
// cold-swapping into home. Once the warm seat reaches MaxInflight, returns false so
// traffic can scale up to home.
func (t table) warmFallback(home config.LayerSpec, homeSeat config.LayerSeat, need int) (Decision, bool) {
	for _, c := range AgentChain(t.layers, "", need) {
		if c.Layer.Name == home.Name {
			continue
		}
		if held, _ := t.cardsHeld(c.Seat); held {
			continue
		}
		st := t.occupancy(c.Layer.Name, RoleAgent)
		if !(st.Known && st.Loaded) {
			continue
		}
		if c.Seat.MaxInflight > 0 && st.Inflight >= c.Seat.MaxInflight {
			continue
		}
		return Decision{Placed: core.Placed{
			Tier: c.Layer.Tier, Layer: c.Layer.Name, Role: RoleAgent, Seat: c.Seat.Model,
			Devices: c.Seat.DeviceList(), CtxTokens: c.Seat.CtxTokens,
			Reason: fmt.Sprintf("agent contract (~%d tokens): reusing warm %s layer's agent seat %s on device %s (already loaded, %d/%d in flight; avoids cold swap to %s)",
				need, c.Layer.Name, c.Seat.Model, c.Seat.Device, st.Inflight, c.Seat.MaxInflight, home.Name),
		}}, true
	}
	return Decision{}, false
}

// pairLong is the pair's long-seat row, shared by window overflow (row 6) and
// an explicit long ask on a box with no three-card layer (row 4). ok=false
// when the pair declares no long seat or the contract does not fit its window,
// so the caller falls through to the next row rather than deferring here.
//
// The eviction rule is council R1 and it lives HERE so both entries obey it:
// the long seat and the agent seat share the pair's cards, so loading one
// evicts the other — a mid-flight agent seat is WAITED for (the capacity wait
// credits the idle time) and named in Evicts; a cold or idle one is displaced
// with a note; occupancy that could not be read is treated as cold and waited
// on by nobody, because a wait on an unknown is a wait that never ends.
func (t table) pairLong(need int, head string) (Decision, bool) {
	l, s, ok := t.seat(LayerPair, RoleLong)
	if !ok || need > s.CtxTokens {
		return Decision{}, false
	}
	d := Decision{Placed: core.Placed{Tier: l.Tier, Layer: l.Name, Role: RoleLong, Seat: s.Model, Devices: s.DeviceList(), CtxTokens: s.CtxTokens}}
	head = fmt.Sprintf("%s (%s, window %d)", head, s.Model, s.CtxTokens)
	// The seat it evicts is the box's home agent seat: the pair's own, or the
	// flagship triple's, which spans the pair's cards as well.
	agent := t.homeAgentModel()
	st := t.occupancy(t.agentHome(), RoleAgent)
	switch {
	case agent == "":
		d.Reason = head + " — the pair has no agent seat to evict"
	case !st.Known:
		d.Reason = head + fmt.Sprintf(" — %s occupancy unknown (treated as cold; nothing waited on)", agent)
	case st.Loaded && st.Inflight > 0:
		d.Wait, d.Evicts = true, agent
		d.Reason = head + fmt.Sprintf(" — evicts %s (%d in flight): waits for it to drain", agent, st.Inflight)
	case st.Loaded:
		d.Evicts = agent
		d.Reason = head + fmt.Sprintf(" — evicts %s (idle)", agent)
	default:
		d.Reason = head + fmt.Sprintf(" — %s is not loaded (cold), nothing to evict", agent)
	}
	return d, true
}

// longSeat is the shared body of rows 4 and 7: the prefill feasibility check
// (tokens ÷ measured rate ≤ the contract's budget — flash-next-262k prefills at
// 69 t/s, so a 200k prompt is ~48 min against a 900 s cap and can never finish
// inside any contract) then the layer's guards, admitting with the readings in
// the reason or deferring on the named guard.
func (t table) longSeat(l config.LayerSpec, s config.LayerSeat, need int, head string) Decision {
	if need > s.CtxTokens {
		return deferContract(l.Name, fmt.Sprintf("contract needs ~%d tokens; the %s layer's long seat window is %d", need, l.Name, s.CtxTokens))
	}
	budget := t.req.budget()
	secs := 0.0
	if s.PrefillTPS > 0 {
		secs = float64(need) / s.PrefillTPS
	}
	if s.PrefillTPS <= 0 || secs > float64(budget) {
		rate := "an undeclared prefill rate"
		if s.PrefillTPS > 0 {
			rate = fmt.Sprintf("%.0f t/s", s.PrefillTPS)
		}
		return deferContract(l.Name, fmt.Sprintf("context_class long on %s: ~%d tokens at %s prefill ≈ %.0f s exceeds the contract budget %d s (raise timeout_sec or shrink the context)", s.Model, need, rate, secs, budget))
	}
	ok, reason, guard := t.admissible(l, s)
	if !ok {
		return Decision{Placed: core.Placed{Tier: l.Tier, Layer: l.Name, Role: RoleLong, Seat: s.Model, Devices: s.DeviceList(), CtxTokens: s.CtxTokens,
			Reason: fmt.Sprintf("%s layer refused by %s: %s", l.Name, guard, reason), Guard: guard}, Defer: true, DeferClass: core.DeferClassCapacity}
	}
	return Decision{Placed: core.Placed{Tier: l.Tier, Layer: l.Name, Role: RoleLong, Seat: s.Model, Devices: s.DeviceList(), CtxTokens: s.CtxTokens,
		Reason: fmt.Sprintf("%s (%s, window %d): prefill ~%d tokens at %.0f t/s ≈ %.0f s within budget %d s; guards: %s", head, s.Model, s.CtxTokens, need, s.PrefillTPS, secs, budget, reason)}}
}

// requestedAgent is row 4b's body: the named layer's agent seat, under the
// window check and the layer's own guards (fail closed, exactly as the long
// rows read them). A seat another layer holds loaded on the same devices is
// NAMED as the eviction the swap will cause — recorded, never acted on, the
// pair's saturation posture (council R2): on a one-card box the fast seat and
// the planner default share the card, and llama-swap serialises the swap
// behind the loaded seat's in-flight work. A seat with no declared window
// cannot be sized and refuses as a contract problem naming the gap.
func (t table) requestedAgent(l config.LayerSpec, s config.LayerSeat, need int) Decision {
	placed := core.Placed{Tier: l.Tier, Layer: l.Name, Role: RoleAgent, Seat: s.Model, Devices: s.DeviceList(), CtxTokens: s.CtxTokens}
	if s.CtxTokens <= 0 {
		placed.Reason = fmt.Sprintf("layer %s requested, but its agent seat %s declares no ctx_tokens — the window cannot be sized", l.Name, s.Model)
		return Decision{Placed: placed, Defer: true, DeferClass: core.DeferClassContract}
	}
	if need > s.CtxTokens {
		placed.Reason = fmt.Sprintf("contract needs ~%d tokens; layer %s was requested and its agent seat %s window is %d", need, l.Name, s.Model, s.CtxTokens)
		return Decision{Placed: placed, Defer: true, DeferClass: core.DeferClassContract}
	}
	reason := fmt.Sprintf("layer %s requested → its agent seat %s (window %d)", l.Name, s.Model, s.CtxTokens)
	if len(l.Guards) > 0 {
		ok, readings, guard := t.admissible(l, s)
		if !ok {
			placed.Reason = fmt.Sprintf("%s layer refused by %s: %s", l.Name, guard, readings)
			placed.Guard = guard
			return Decision{Placed: placed, Defer: true, DeferClass: core.DeferClassCapacity}
		}
		reason += "; guards: " + readings
	}
	d := Decision{Placed: placed}
	if evicts := t.loadedSharingDevices(l, s); evicts != "" {
		d.Evicts = evicts
		reason += fmt.Sprintf(" — displaces %s (loaded on the same card; the swap waits behind its in-flight work)", evicts)
	}
	d.Reason = reason
	return d
}

// loadedSharingDevices names the agent seat of another layer that is LOADED
// on a device the requested seat pins, or "" when none is (or occupancy is
// unreadable — an unknown is never named as an eviction).
func (t table) loadedSharingDevices(l config.LayerSpec, s config.LayerSeat) string {
	mine := map[string]bool{}
	for _, d := range s.DeviceList() {
		mine[d] = true
	}
	for _, other := range t.layers {
		if other.Name == l.Name {
			continue
		}
		os, ok := findSeat(other, RoleAgent)
		if !ok || os.Model == "" || os.Model == s.Model {
			continue
		}
		shares := false
		for _, d := range os.DeviceList() {
			if mine[d] {
				shares = true
				break
			}
		}
		if !shares {
			continue
		}
		if st := t.occupancy(other.Name, RoleAgent); st.Known && st.Loaded {
			return os.Model
		}
	}
	return ""
}

// restricted appends the restriction to a "nothing serves this" reason so a
// node told "layer single" learns the layer, not just the class, is the problem.
func (t table) restricted(reason string) string {
	if t.only == "" {
		return reason
	}
	return reason + fmt.Sprintf(" (restricted to layer %s)", t.only)
}

func deferContract(layer, reason string) Decision {
	return Decision{Placed: core.Placed{Layer: layer, Reason: reason}, Defer: true, DeferClass: core.DeferClassContract}
}

func findLayer(layers []config.LayerSpec, name string) (config.LayerSpec, bool) {
	for _, l := range layers {
		if l.Name == name {
			return l, true
		}
	}
	return config.LayerSpec{}, false
}

func findSeat(l config.LayerSpec, role string) (config.LayerSeat, bool) {
	for _, s := range l.Seats {
		if s.Role == role {
			return s, true
		}
	}
	return config.LayerSeat{}, false
}

// joinReadings renders the per-guard readings an admission carries.
func joinReadings(parts []string) string { return strings.Join(parts, "; ") }
