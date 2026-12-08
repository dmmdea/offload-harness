// strataseat.go answers ONE question for the structured-output send sites:
// is the seat this call is bound for served by Strata?
//
// Strata's native engine has no raw GBNF grammar decoder and ignores llama.cpp's
// top-level `grammar` field. Its HTTP boundary (`serve/structured.py`) enforces
// JSON Schema via OpenAI's `response_format: {"type":"json_schema", ...}` instead.
// This mirrors vllmseat.go: direct declaration check first, alias resolution via
// llama-swap's roster memoized for 60s, fail-open on unreachable roster.
package pipeline

import (
	"context"
	"log"
	"strings"
	"time"

	"github.com/dmmdea/offload-harness/internal/swapclient"
)

type strataSeatAnswer struct {
	isStrata bool
	at       time.Time
}

func (p *Pipeline) isStrataSeat(ctx context.Context, model string) bool {
	model = strings.TrimSpace(model)
	if model == "" {
		return false
	}
	if p.cfg.DeclaresStrataSeat(model) {
		return true
	}
	if len(p.cfg.StrataSeats) == 0 {
		return false
	}
	now := time.Now()
	if p.nowFn != nil {
		now = p.nowFn()
	}
	p.strataSeatMu.Lock()
	if a, ok := p.strataSeatCache[model]; ok && now.Sub(a.at) < vllmSeatTTL {
		p.strataSeatMu.Unlock()
		return a.isStrata
	}
	p.strataSeatMu.Unlock()

	answer := false
	roster, rerr := swapclient.FetchRoster(ctx, p.cfg.Endpoint, vllmSeatRosterTimeout)
	if rerr != nil {
		p.strataSeatWarn(model, rerr)
	} else if canonical, ok := roster.Canonical(model); ok {
		answer = p.cfg.DeclaresStrataSeat(canonical)
	}

	p.strataSeatMu.Lock()
	if p.strataSeatCache == nil {
		p.strataSeatCache = map[string]strataSeatAnswer{}
	}
	p.strataSeatCache[model] = strataSeatAnswer{isStrata: answer, at: now}
	p.strataSeatMu.Unlock()
	return answer
}

func (p *Pipeline) strataSeatWarn(model string, err error) {
	p.strataSeatMu.Lock()
	if p.strataSeatWarned == nil {
		p.strataSeatWarned = map[string]bool{}
	}
	first := !p.strataSeatWarned[model]
	p.strataSeatWarned[model] = true
	p.strataSeatMu.Unlock()
	if first {
		log.Printf("pipeline: could not read %s's roster to resolve seat %q against strata_seats; this seat keeps the raw GBNF grammar: %v", p.cfg.Endpoint, model, err)
	}
}
