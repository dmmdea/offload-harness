package backendchain

import (
	"strings"
	"sync"

	"github.com/dmmdea/offload-harness/internal/config"
)

// TierSeat is the preferred agent seat(s) an installed tier declares: Strata
// and/or vLLM, with the llama.cpp seat the tier serves when their prerequisites
// are missing. Strata takes preference over vLLM when a tier declares both.
type TierSeat struct {
	// Engine is the primary engine kind ("strata" or "vllm"; empty defaults to
	// EngineVLLM so existing callers and tests keep working unchanged).
	Engine   string
	ID       string
	Aliases  []string
	// Secondary is an optional second preferred seat (e.g. a tier's vLLM seat
	// behind its primary Strata seat) tried before Fallback.
	SecondaryEngine  string
	SecondaryID      string
	SecondaryAliases []string
	Fallback         string
}

// TierLookup answers whether the box's tier declares a vLLM agent seat that agentSeat is (or is the
// fallback of). The tier table is embedded in the command package, so the command installs the reader
// (SetTierLookup) and every consumer of PlanLanes sees the same chain.
type TierLookup func(cfg config.Config, agentSeat string) (TierSeat, bool)

var (
	tierMu     sync.RWMutex
	tierLookup TierLookup
)

// SetTierLookup installs the tier-table reader and returns a function that puts the previous one back.
func SetTierLookup(fn TierLookup) (restore func()) {
	tierMu.Lock()
	prev := tierLookup
	tierLookup = fn
	tierMu.Unlock()
	return func() {
		tierMu.Lock()
		tierLookup = prev
		tierMu.Unlock()
	}
}

func lookupTier(cfg config.Config, agentSeat string) (TierSeat, bool) {
	tierMu.RLock()
	fn := tierLookup
	tierMu.RUnlock()
	if fn == nil {
		return TierSeat{}, false
	}
	return fn(cfg, agentSeat)
}

func seatMatches(id string, aliases []string, name string) bool {
	name = strings.TrimSpace(name)
	if name == "" {
		return false
	}
	if strings.EqualFold(strings.TrimSpace(id), name) {
		return true
	}
	for _, a := range aliases {
		if strings.EqualFold(strings.TrimSpace(a), name) {
			return true
		}
	}
	return false
}

func (t TierSeat) answers(name string) bool {
	return seatMatches(t.ID, t.Aliases, name)
}

func (t TierSeat) answersSecondary(name string) bool {
	return seatMatches(t.SecondaryID, t.SecondaryAliases, name)
}

// PlanLanes derives the lanes to report from a config: one per model route that is bound and that
// doctor checks against the roster (the config's own table, config.ModelRoutes, so doctor,
// offload_status and this report read one list; a route doctor does not diff, embed_model, has no seat
// whose absence means a route cannot run, so it is not a lane here either). Every lane is
// its one bound seat, except the agent lane of a box whose tier declares a vLLM agent seat: the tier
// prefers that seat and serves a llama.cpp seat when the vLLM prerequisites are missing, so the lane's
// chain is [the vLLM seat, the llama.cpp fallback], with the bound one marked.
func PlanLanes(cfg config.Config) []Lane {
	var out []Lane
	for _, r := range cfg.ModelRoutes() {
		seat := strings.TrimSpace(r.Effective)
		if seat == "" || !r.Diffed {
			continue
		}
		chain := []Candidate{{Seat: seat, Bound: true}}
		if r.StatusKey == "agent" {
			if t, ok := lookupTier(cfg, seat); ok && strings.TrimSpace(t.ID) != "" {
				eng := strings.TrimSpace(t.Engine)
				if eng == "" {
					eng = EngineVLLM
				}
				primaryBound := t.answers(seat)
				chain = []Candidate{{Seat: t.ID, Engine: eng, Bound: primaryBound}}
				if sid := strings.TrimSpace(t.SecondaryID); sid != "" && !strings.EqualFold(sid, t.ID) {
					seng := strings.TrimSpace(t.SecondaryEngine)
					if seng == "" {
						seng = EngineVLLM
					}
					// If an alias (such as agent-pool) matches both primary and
					// secondary, only the primary seat is marked Bound unless
					// the box explicitly declares the secondary engine.
					secBound := t.answersSecondary(seat) && !primaryBound
					if t.answersSecondary(seat) && primaryBound && seng == EngineVLLM && cfg.DeclaresVLLMSeat(sid) && !cfg.DeclaresStrataSeat(t.ID) {
						chain[0].Bound = false
						secBound = true
					}
					chain = append(chain, Candidate{Seat: sid, Engine: seng, Bound: secBound})
				}
				if fb := strings.TrimSpace(t.Fallback); fb != "" && !strings.EqualFold(fb, t.ID) && !strings.EqualFold(fb, t.SecondaryID) {
					// The tier table defines the fallback as a llama.cpp seat.
					chain = append(chain, Candidate{Seat: fb, Engine: EngineLlamaCpp, Bound: strings.EqualFold(fb, seat)})
				}
			}
		}
		out = append(out, Lane{Name: r.StatusKey, Chain: chain})
	}
	return out
}
