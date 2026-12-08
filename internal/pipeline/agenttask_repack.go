package pipeline

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/dmmdea/offload-harness/internal/agent"
	"github.com/dmmdea/offload-harness/internal/config"
	"github.com/dmmdea/offload-harness/internal/core"
	"github.com/dmmdea/offload-harness/internal/delegate"
	"github.com/dmmdea/offload-harness/internal/gbnf"
	"github.com/dmmdea/offload-harness/internal/gpuactivity"
	"github.com/dmmdea/offload-harness/internal/gpulease"
	"github.com/dmmdea/offload-harness/internal/llamaclient"
	"github.com/dmmdea/offload-harness/internal/modelaffinity"
	"github.com/dmmdea/offload-harness/internal/seatrate"
	"github.com/dmmdea/offload-harness/internal/seatwait"
	"github.com/dmmdea/offload-harness/internal/swapclient"
	"github.com/dmmdea/offload-harness/internal/validator"
)

// repackStructured runs the v1 structured-output mechanism (§S2): ONE
// grammar-constrained completion on the SAME seat, re-packing the loop's
// final text into the contract's OutputSchema, with ONE retry on any failure
// (transport, non-JSON, schema validation) before the caller defers. The
// grammar comes from the same schema→gbnf seam the extract task uses
// (gbnf.FromJSONSchema), and the schema itself re-checks the emitted JSON via
// the validator — the grammar constrains shape, the validator enforces the
// parts a grammar cannot (required fields, value constraints).
//
// The returned transport flag reports whether the seat could not be REACHED.
// Everything used to merge into one lastErr under the caller's "output failed
// schema:" prefix, so a llama-swap 500 read as a model that cannot follow a
// schema and the operator rewrote a schema that was never the problem. Two
// later corrections, both from the same root question — "is this the BOX or the
// REQUEST?":
//
//   - The flag is set by genErrIsTransport, not by "the call returned an
//     error". decodeGenResult errors on every non-200 AND on a 200 with zero
//     choices, so a 400 "context length exceeded" and an empty completion were
//     both filed as a dead endpoint: defer_class infrastructure, a non-zero
//     exit, and an operator sent to check a box that was answering fine when
//     the real fix was a smaller context or a flatter schema.
//   - The flag is STICKY across the retry, not last-wins. A 500 followed by a
//     wrong-shape retry used to end as an abstention ("the model got the shape
//     wrong") even though the seat had just failed a request; when a transport
//     failure happened AT ALL, that is the operator's signal, and the returned
//     error is the transport one so the message names it.
//
// repackAttemptFloor is the least wall a re-pack attempt is started with for a
// contract of the given wall: a tenth of the wall, capped at
// agentRepackAttemptFloor — so a 900 s contract keeps 45 s back, a 300 s one
// 30 s, and a 30 s test contract 3 s.
func repackAttemptFloor(wall time.Duration) time.Duration {
	f := wall / 10
	if f > agentRepackAttemptFloor {
		f = agentRepackAttemptFloor
	}
	return f
}

// floor is the least remaining wall an attempt may start with (0 = no bound).
func (p *Pipeline) repackStructured(ctx context.Context, seat string, rawSchema json.RawMessage, output string, floor time.Duration) (structured json.RawMessage, tokensOut int, transport bool, attempts int, err error) {
	return p.repackStructuredWith(ctx, seat, rawSchema, output, floor, 0, repackOpts{})
}

// repackStructuredWith is repackStructured with a cap on the completions it may
// spend: maxAttempts of 1 or 2 stops after that many (the delegator's rescue is
// ONE completion and never the chat lane), 0 keeps the full repackMaxAttempts.
// opts is what else this call is handed beside its context (repackOpts): with a
// wall and a decode rate, each attempt is sized against the time left before the
// later of the wall's end and the re-pack's owed end (F44), plus the grace,
// clamped to what that buys or skipped when it cannot buy the answer; with a
// trace, each attempt is recorded for the wire.
//
// tokensOut is the generation of EVERY attempt, the failed ones included: it was
// seat time spent whether or not the answer was usable (register C-80).
func (p *Pipeline) repackStructuredWith(ctx context.Context, seat string, rawSchema json.RawMessage, output string, floor time.Duration, maxAttempts int, opts repackOpts) (structured json.RawMessage, tokensOut int, transport bool, attempts int, err error) {
	limit := repackMaxAttempts
	if maxAttempts > 0 && maxAttempts < limit {
		limit = maxAttempts
	}
	var schema map[string]any
	if uerr := json.Unmarshal(rawSchema, &schema); uerr != nil {
		return nil, 0, false, 0, fmt.Errorf("output_schema is not a JSON object: %w", uerr)
	}
	fields := gbnf.FromJSONSchema(schema)
	if len(fields) == 0 {
		// Unreachable off the wire (contract Validate gates on this), kept for
		// in-process callers: an empty grammar would constrain nothing.
		return nil, 0, false, 0, errors.New("output_schema has no gbnf-compilable properties")
	}
	// wallLeft reports whether an attempt may still START: every attempt is
	// a full re-generation, and one that cannot finish inside the wall only
	// converts a finished loop into a budget defer (D-91). No deadline = no
	// bound, as before.
	wallLeft := func(what string) bool {
		dl, ok := ctx.Deadline()
		if !ok || floor <= 0 {
			return true
		}
		if left := time.Until(dl); left < floor {
			err = fmt.Errorf("re-pack stopped before the %s: %.0fs of the ceiling left, under the %.0fs an attempt needs", what, left.Seconds(), floor.Seconds())
			return false
		}
		return true
	}
	// note records one attempt on the call's trace: what was asked, what came
	// back and, once known, why it failed. A call with no trace records nothing.
	note := func(attemptNum int, lane string, maxTokens, clampedFrom int, g llamaclient.GenResult, took time.Duration, why string) {
		opts.Trace.add(attemptNum, lane, maxTokens, clampedFrom, g, took, why)
	}
	names := make([]string, 0, len(fields))
	for _, f := range fields {
		names = append(names, f.Name)
	}
	grammar := gbnf.Object(fields)
	// D-129: on a seat this box declares as vLLM, the grammar above is dead
	// weight — vLLM's request model allows unknown extras, so it accepts
	// `grammar` and discards it, and this re-pack was answering
	// unconstrained. That is why the trim and the coercion below exist at
	// all, and why the vLLM seats carried 1,018 re-packs over nine days
	// against 506 on every other seat with 3-attempt exhaustion at 19.7 %
	// against 12.6 %. Send vLLM the field it reads instead; llama.cpp seats
	// keep the raw GBNF byte-identically. WithoutThinking already rides every
	// attempt, which is also what a whole-output constraint requires.
	var structuredOpts []llamaclient.GenOption
	lane := "grammar" // how the first lane is constrained, as the attempt record names it
	switch {
	case p.isStrataSeat(ctx, seat):
		grammar = ""
		lane = "json_schema"
		structuredOpts = append(structuredOpts, llamaclient.WithResponseFormatSchema(schema))
	case p.isVLLMSeat(ctx, seat):
		grammar = ""
		lane = "json_schema"
		// The CONTRACT's schema, not the GBNF projection. Until register F43
		// internal/gbnf had no object or array-of-object type, so
		// gbnf.JSONSchema(fields) turned a nested schema into strings and vLLM
		// then CONSTRAINED the answer into the wrong shape (A-100 proof,
		// 2026-09-18: three attempts "got string, want object"). The projection
		// carries nested shapes now, but it still keeps only the shape: every
		// other keyword the contract's schema holds is dropped, and a list of
		// scalars reads as a list of strings. vLLM accepts full JSON Schema and
		// the validator below checks against the same schema, so the two agree.
		structuredOpts = append(structuredOpts, llamaclient.WithJSONSchema(schema))
	}
	// The re-pack IS an extract over the loop's final text — the system/user
	// shape of tasks.buildExtract, so the seat sees a prompt pattern it already
	// handles, with each field's TYPE spelled out (register C-80: a prompt that
	// lists names alone lets a seat read "numbers" and answer numbers for a list
	// of strings).
	//
	// On the grammar lane the types are the GRAMMAR's reading of the schema, not the
	// schema's own: gbnf compiles a list of scalars to a list of strings and a type it
	// has none for (a type list, anyOf) to a string, and a prompt that says "array of
	// numbers" beside a grammar that forces a quote after the `[` hands the seat a
	// contradiction it can only settle by writing the numbers inside a string that
	// never closes. The coercion below turns what the grammar admits into what the
	// schema wants (a quoted number into a number, an item at a time), so the prompt
	// says what the grammar allows. An object and a list of objects are no longer in
	// that set (register F43): the grammar compiles them to their own shape, the
	// projection carries it, and the prompt names their fields. The vLLM lane
	// constrains by the contract's own schema, and the chat lane has no grammar, so
	// both read the schema's types.
	props, _ := schema["properties"].(map[string]any)
	if lane == "grammar" {
		props, _ = gbnf.JSONSchema(fields)["properties"].(map[string]any)
	}
	//
	// A TEXT that is itself a JSON object is told so (agentrepackfidelity.go): "use empty
	// values when a field is absent" beside a text whose keys are not the requested names
	// found every field absent and wrote an empty list for eleven stale sentences.
	source := newRepackSource(output)
	system := "You extract structured data from text. Output ONLY a JSON object with exactly the requested fields. " + source.absentRule() + " " + repackTypeRule
	fieldList := repackFieldList(names, props)
	// correction is set once an attempt's object was refused for emptying the lists the
	// TEXT holds: the attempts after it are told so (a greedy seat asked the same question
	// twice answers it the same way).
	correction := ""
	// The notes ride AHEAD of the text, and the conditioned prompt's no-repeat sentence
	// with them: a seat doing an extraction reads what follows TEXT: as more text, and may
	// write the sentence back as a list item.
	userFor := func(guarded bool) string {
		notes := []string{limitsNote(schema), source.keysNote(), correction}
		if guarded {
			notes = append(notes, repackNoRepeatNote)
		}
		return repackUserPrompt("Extract these fields from the text", fieldList, notes, output)
	}

	// ONE set of lane-probe closures for the WHOLE call (register D-85/D-108,
	// W-19): before this, repackClient built a fresh FleetLaneGates cache and
	// a fresh LocalSwapBusy closure on every attempt (each attempt called
	// repackClient — or, for the chat fallback, repackViaChat's own copy —
	// independently), so up to three attempts each re-paid a live
	// /v1/models + /running + per-model gauge read of the LOCAL seat before
	// spending a token. Measured fleet-wide: 1,301 rows, median 18 s, p90
	// 109 s, max 581 s, 15.13 h total, 244 rows at all three attempts — and
	// 180 of those deferred anyway. gates threads the SAME closures into
	// every client this call still builds (one per attempt, same as before —
	// a *llamaclient.Client is a cheap struct, never what was expensive here)
	// so their own internal TTL cache does the sharing.
	gates := p.newRepackGates()

	// lastRaw/lastBound/lastAttemptNum describe the MOST RECENTLY failed
	// attempt; earlierNotes carries every one before it. Only the FINAL
	// attempt this call ends on decides transport/budget/abstention (register
	// D-108, PR #366 correctness review): everything earlier is diagnostic
	// context for the operator, never the published class — a seat that
	// self-cut on attempt 1 and definitively refused on attempt 3 is a
	// broken-box report, not a budget one, and the reverse must not read as
	// broken hardware either. recordFailure shifts the PREVIOUS "last" into
	// earlierNotes (formatted, plain text — no wrap chain needed on a note
	// nothing unwraps) the moment a NEWER failure arrives, so the one entry
	// that never lands in earlierNotes is whichever failure turns out to be
	// the final one.
	var earlierNotes []string
	var lastRaw error
	var lastBound time.Duration
	var lastAttemptNum int
	recordFailure := func(raw error, bound time.Duration, attemptNum int) {
		if lastRaw != nil {
			earlierNotes = append(earlierNotes, fmt.Sprintf("attempt %d/%d (%s): %v", lastAttemptNum, limit, boundText(lastBound), lastRaw))
		}
		lastRaw, lastBound, lastAttemptNum = raw, bound, attemptNum
	}
	budget := repackBudget(output)
	// least is the smallest an attempt may be sized to: what the re-pack has to write,
	// which is the answer's own size in tokens unless the schema bounds the object lower
	// (repackLeast: a bounded set of short fields, whatever the length of the answer they
	// are read from). skipped is set when the time left could
	// not buy even that, and no further attempt is sent (repackOpts.fit). floorTokens is
	// the smallest the NEXT grammar attempt may be sized to: least, raised to what the
	// answer needs once a cut attempt has shown it needs more (the resend below).
	least, bySchema := repackLeast(schema, output)
	if bySchema {
		opts.NeedWhat = "the object's"
	}
	floorTokens := least
	// guard is set once an attempt of this call has looped (a cut that more tokens
	// cannot cure, or a complete object that repeats a list item): every attempt
	// after it, the chat lane included, is a different request, told not to repeat
	// and carrying repackLoopPenalty (register C14). The first attempt never is.
	guard := false
	var skipped *repackSkipErr
	// Under the liveness monitor (a ProgressFunc on ctx, which is every run of
	// runAgentTask) the CONTEXT owns the deadline: the stall watch cancels a
	// silent request, the busy hold (ADR 0061) keeps one whose seat is busy for
	// others, and the ceiling bounds a producing one. A transport bound of the
	// attempt's own under that hold cut a held request about a third of the way
	// through what was left of the wall and re-sent it from the back of the
	// engine's queue, up to three times. The bound stays for callers with no
	// monitor (the delegator's rescue, tests), which have nothing else.
	progress := agent.ProgressFromContext(ctx)
	underLiveness := progress != nil
	if underLiveness {
		// The re-pack streams (ADR 0055 item 1: every seat completion streams) so
		// the monitor hears every delta and its allowance bounds SILENCE, not the
		// whole answer; a seat or proxy that answers JSON anyway is decoded as
		// before, and one that refuses the stream is asked again as JSON
		// (llamaclient.WithProgress). The deadline stays the context's.
		structuredOpts = append(structuredOpts, llamaclient.WithoutClientTimeout(), llamaclient.WithProgress(progress))
	}
	// stopped ends the re-pack once its context has ended: a request cancelled by
	// the monitor's stall or ceiling, or by the caller, leaves nothing for a next
	// attempt to reach. Without it attempts 2 and 3 started on the already-dead
	// context, failed at once, and were still counted (119 of 119 stalled
	// re-packs read repack_attempts 3 with repack_ms 120,001: ONE real request).
	// attempts counts the requests actually sent.
	stopped := func() error {
		if ctx.Err() == nil {
			return nil
		}
		return fmt.Errorf("re-pack stopped after %d request(s): %w", attempts, context.Cause(ctx))
	}
	// boundFor is the transport bound a failure note names: none under liveness.
	boundFor := func(d time.Duration) time.Duration {
		if underLiveness {
			return 0
		}
		return d
	}
	for attempt := 0; attempt < 2 && attempts < limit; attempt++ {
		if !wallLeft("grammar re-pack") {
			return nil, tokensOut, false, attempts, err
		}
		if serr := stopped(); serr != nil {
			return nil, tokensOut, false, attempts, serr
		}
		// The time left decides what this attempt may ask for, at the seat's rate: a
		// token budget and a deadline check, never a transport timeout (ADR 0061;
		// the busy hold and the stall watch are untouched). An attempt that cannot
		// buy the answer is not sent, and neither is any later one: time only runs
		// out (register C-80).
		attemptLane, attemptUser, attemptOpts := lane, userFor(false), structuredOpts
		if guard {
			attemptLane, attemptUser = lane+"+no-repeat", userFor(true)
			attemptOpts = append(append([]llamaclient.GenOption(nil), structuredOpts...), llamaclient.WithFrequencyPenalty(repackLoopPenalty))
		}
		fit := opts.fit(time.Now(), deadlineOf(ctx), budget, floorTokens)
		if fit.Skip {
			skipped = &repackSkipErr{msg: fit.Note}
			opts.Trace.skip(attempts+1, attemptLane, fit.Note)
			break
		}
		sent, clampedFrom := fit.Tokens, 0
		if fit.Clamped {
			clampedFrom = budget
		}
		attempts++
		if opts.OnAttempt != nil {
			opts.OnAttempt()
		}
		// WithoutThinking: the re-pack is a mechanical shape transformation over
		// text the loop has ALREADY finished reasoning about, so it should never
		// think — and on a thinking seat, thinking is not merely wasted, it
		// destroys the answer. A thinking chat template emits the
		// grammar-constrained output into `reasoning_content` and leaves
		// `content` EMPTY, so both attempts fail and a finished, correct run
		// defers as an abstention. Measured live, same request, temp 0,
		// max_tokens 512:
		//
		//	seat          grammar  len(content)  len(reasoning)
		//	qwen3.8-27b   none      73 (valid)    326
		//	qwen3.8-27b   GBNF       0            67     <- the defect
		//	gemma-4-e4b   none      85             0
		//	gemma-4-e4b   GBNF      67 (valid)     0
		//
		// It is NOT a token budget: 512/1024/2048/4096 all return the identical
		// completion (140 tokens, finish "stop"). The grammar is the trigger.
		// The flag is harmless on a non-thinking template — gemma-4-e4b's output
		// with it is identical to its output without it — so it rides every
		// re-pack rather than being gated on a seat guess we cannot make.
		//
		// attemptTimeout (register D-108, W-19) bounds this ONE http round
		// trip — the client's own transport-level Timeout, exactly the role
		// repackTimeout has always played — narrowed to what an even split of
		// the remaining wall across the attempts still owed a turn actually
		// buys. ctx itself is passed UNCHANGED: wrapping it in a shorter
		// context here would also cut off llamaclient's own seatwait retry
		// loop (a 429/503 answer retries on the CONTRACT's contention budget,
		// not a per-attempt one) and would desynchronize this call's
		// deadline from the wall the caller classifies a failure against.
		attemptTimeout := repackAttemptDeadline(ctx, p.cfg, sent, limit-attempts+1)
		attemptStart := time.Now()
		gres, gerr := p.repackClient(p.cfg.CompletionPath, attemptTimeout, gates).Generate(ctx, llamaclient.GenRequest{Model: seat, System: system, User: attemptUser, Grammar: grammar, MaxTokens: sent, Temperature: p.cfg.Temperature}, append([]llamaclient.GenOption{llamaclient.WithoutThinking()}, attemptOpts...)...)
		// What the attempt generated counts whether or not it answered: a stream that
		// died mid-body (a stall or the ceiling cutting a producing seat, a dropped
		// connection) cost the seat its tokens and wrote something worth a clip.
		gres = partialOf(gres, gerr)
		tokensOut += gres.TokensOut
		if gerr != nil {
			note(attempts, attemptLane, sent, clampedFrom, gres, time.Since(attemptStart), repackWhy(gerr))
			recordFailure(gerr, boundFor(attemptTimeout), attempts)
			if seatBusyExhausted(gerr) {
				// The contract's busy-seat budget is spent: the seat answered
				// 429 past every counted wait. Another attempt cannot reach it
				// and would only turn the verdict into "the chat lane refused"
				// — this IS the last attempt, and it is a transport one.
				break
			}
			continue
		}
		if gres.Truncated {
			// The grammar completion hit max_tokens: what came back is a JSON
			// prefix, and validating it would report "unexpected end of JSON
			// input" or a cut multibyte character — the operator then rewrites
			// a schema that was never the problem (2026-09-10: a 22,865-char
			// answer re-packed at 1,024 tokens on the 27B, an 8,380-char one
			// on the 4B, both filed as invalid JSON). Name the truncation, and what
			// it showed (judgeCut): the retry goes to the completion cap only when
			// the budget was the problem. It used to go on every truncation, and a
			// greedy seat answers the same request byte for byte: the same
			// runaway at 1,439 tokens and again at 8,192 (register C-80). When
			// more tokens cannot help, the chat lane is a different request and
			// is the next attempt.
			cut := judgeCut(output, gres)
			// A resend at the cap is worth a request only when the time still left buys
			// what the answer needs (cut.Needed), which is more than the request that
			// was just judged too small carried. Time only runs out: after a clamped
			// attempt it never does, and after an unclamped one it may not. A resend
			// that carries fewer tokens than the cut request cannot finish; it spends
			// the time the chat lane needed (register C-80). The floor rides into the
			// next fit, so the request that goes out is the one judged feasible here.
			resend := !fit.Clamped && cut.escalates(sent)
			resendFloor := max(least, cut.Needed)
			resendSkip := ""
			if resend {
				if next := opts.fit(time.Now(), deadlineOf(ctx), agentRepackMaxTokensCap, resendFloor); next.Skip {
					resend, resendSkip = false, next.Note
				}
			}
			// What the cut showed and, when the time left set the budget, what the clock
			// did: both ride in the note. A cut the clock caused (and no runaway) is the
			// clock's verdict, not the seat's (repackClampedErr).
			clampNote := ""
			if fit.Clamped {
				clampNote = fit.Note
			}
			// A cut that more tokens cannot cure (a loop, or a seat that ran on past a
			// budget the answer fits in) is answered by a request that differs from the
			// one just cut, not by the same one again (register C14: the chat lane
			// carried the same sampling and the same prompt and looped on the same
			// text). A cut the clock set is the clock's, and is not a loop.
			looped := !resend && cut.loops(sent) && (cut.Degenerate != "" || !fit.Clamped)
			extra := resendSkip
			if looped {
				extra = strings.TrimPrefix(extra+"; the next attempt is told not to repeat and carries frequency_penalty "+strconv.FormatFloat(repackLoopPenalty, 'f', -1, 64), "; ")
			}
			terr := truncatedRepackErr("re-pack", sent, len(output), cut, clampNote, extra)
			note(attempts, attemptLane, sent, clampedFrom, gres, time.Since(attemptStart), terr.Error())
			recordFailure(terr, boundFor(attemptTimeout), attempts)
			if looped {
				guard = true
				log.Printf("agent task: re-pack for %s looped (%s): the next attempt is told not to repeat", seat, cut.observed(sent))
			}
			if !resend && !looped {
				break
			}
			if resend {
				budget, floorTokens = agentRepackMaxTokensCap, resendFloor
			}
			continue
		}
		// Trim to the outermost {...} before validating. This is the BELT, not
		// the constraint: since D-129 a declared vLLM seat is constrained by
		// `structured_outputs` and is not sent a `grammar` at all, so the
		// fenced answers this trim was added for (0.115.14: "invalid
		// character '`' looking for beginning of value" on the 4B, because
		// vLLM behind llama-swap ignored llama.cpp's `grammar` field) should
		// no longer arrive. It stays because an UNDECLARED vLLM seat, or one
		// whose alias could not be resolved against a dead roster, still
		// falls back to the grammar path — and because a trim costs nothing.
		content := []byte(outerObject(gres.Content))
		delivered, coercedWhy := content, ""
		if verr := validator.Validate(content, schema); verr != nil {
			fixed, changed, ok := coerceToSchemaNoted(content, schema)
			if !ok {
				note(attempts, attemptLane, sent, clampedFrom, gres, time.Since(attemptStart), repackWhy(verr))
				recordFailure(verr, boundFor(attemptTimeout), attempts)
				continue
			}
			// Delivered, but not as the seat wrote it: the record says what was re-typed.
			delivered, coercedWhy = fixed, coercedNote(changed)
		}
		// A complete object whose list repeats one item is a loop that closed itself,
		// not content (register C14): it is not published, and the next attempt is told.
		if loopWhy := degenerateList(delivered, output); loopWhy != "" {
			lerr := errors.New("re-pack " + loopWhy)
			note(attempts, attemptLane, sent, clampedFrom, gres, time.Since(attemptStart), repackWhy(lerr))
			recordFailure(lerr, boundFor(attemptTimeout), attempts)
			guard = true
			continue
		}
		// A complete, valid object that holds none of the list items its TEXT holds is
		// not a structuring of it (core.ListsEmptied): it is not published, and the next
		// attempt is told what this one left out.
		if why := core.ListsEmptied(delivered, schema, output); why != "" {
			ferr := errors.New("re-pack " + why)
			note(attempts, attemptLane, sent, clampedFrom, gres, time.Since(attemptStart), repackWhy(ferr))
			recordFailure(ferr, boundFor(attemptTimeout), attempts)
			correction = source.correction(core.ListsLost(delivered, schema, output), core.SchemaListSites(schema))
			continue
		}
		note(attempts, attemptLane, sent, clampedFrom, gres, time.Since(attemptStart), coercedWhy)
		if coercedWhy != "" {
			opts.Trace.setCoerced(coercedWhy)
		}
		opts.Trace.setTrimmed(core.ListsTrimmed(delivered, schema, output))
		return json.RawMessage(delivered), tokensOut, false, attempts, nil
	}
	// FINAL fallback: one grammar-FREE attempt over /v1/chat/completions.
	// Found live wiring the <node-c> FreeToken agent seat (2026-08-27): the two
	// attempts above ride cfg.CompletionPath — llama-server's NATIVE completion
	// route, which an OpenAI-only engine does not serve. llama-swap proxies the
	// call anyway, the engine 404s with an HTML body, and the re-pack read
	// "invalid json: invalid character '<'" — so a seat that had just produced
	// a CORRECT final answer abstained on every schema'd contract, making the
	// seat unusable for remote placement (which requires a schema). The chat
	// route is the one surface every seat serves; the schema validator still
	// gates the result, so this trades the grammar's shape-constraint for
	// reach while conceding nothing on correctness.
	if skipped == nil && attempts < limit && !wallLeft("chat re-pack") {
		return nil, tokensOut, false, attempts, err
	}
	if skipped == nil && attempts < limit {
		if serr := stopped(); serr != nil {
			return nil, tokensOut, false, attempts, serr
		}
	}
	chatBudget := repackBudget(output)
	var cfit repackFit
	if skipped == nil && attempts < limit && !seatBusyExhausted(lastRaw) {
		if cfit = opts.fit(time.Now(), deadlineOf(ctx), chatBudget, least); cfit.Skip {
			skipped = &repackSkipErr{msg: cfit.Note}
			opts.Trace.skip(attempts+1, "chat", cfit.Note)
		}
	}
	if skipped == nil && attempts < limit && !seatBusyExhausted(lastRaw) {
		attempts++
		if opts.OnAttempt != nil {
			opts.OnAttempt()
		}
		chatSent, chatClamped, chatClampNote := cfit.Tokens, 0, ""
		if cfit.Clamped {
			chatClamped, chatClampNote = chatBudget, cfit.Note
		}
		chatTimeout := repackAttemptDeadline(ctx, p.cfg, chatSent, limit-attempts+1)
		chatClient := p.repackClient(repackChatPath, chatTimeout, gates)
		var chatOpts []llamaclient.GenOption
		if underLiveness {
			chatOpts = append(chatOpts, llamaclient.WithoutClientTimeout(), llamaclient.WithProgress(progress))
		}
		chatLane := "chat"
		if guard {
			chatLane = "chat+no-repeat"
			chatOpts = append(chatOpts, llamaclient.WithFrequencyPenalty(repackLoopPenalty))
		}
		chatStart := time.Now()
		structured, cres, chatCoerced, cerr := p.repackViaChat(ctx, chatClient, seat, schema, output, chatSent, chatClampNote, guard, correction, chatOpts...)
		tokensOut += cres.TokensOut
		if cerr == nil {
			note(attempts, chatLane, chatSent, chatClamped, cres, time.Since(chatStart), chatCoerced)
			opts.Trace.setCoerced(chatCoerced)
			opts.Trace.setTrimmed(core.ListsTrimmed(structured, schema, output))
			return structured, tokensOut, false, attempts, nil
		}
		note(attempts, chatLane, chatSent, chatClamped, cres, time.Since(chatStart), repackWhy(cerr))
		recordFailure(cerr, boundFor(chatTimeout), attempts)
	}

	// Every attempt has now run and failed. lastRaw/lastBound/lastAttemptNum
	// describe the FINAL one — its own nature alone decides the verdict
	// (register D-108, PR #366 correctness review): a self-imposed cutoff is
	// never evidence of a broken box (repackCutoffErr, budget); a genuine
	// dial failure / 5xx / 429 on the LAST attempt is (transport=true,
	// infrastructure); anything else — a validation failure, a truncation, a
	// non-429 4xx refusal — means the seat answered and could not be used
	// (abstention). earlierNotes rides along in every case as diagnostic
	// context, never as what decides the class.
	//
	// A re-pack skipped because the time left could not buy the answer is not an
	// attempt: with none before it, it IS the verdict (a budget defer); after a
	// failed attempt it is a note, and that attempt's own verdict stands.
	if skipped != nil && lastRaw == nil {
		return nil, tokensOut, false, attempts, skipped
	}
	if selfCutoff(lastRaw) {
		msg := fmt.Sprintf("attempt %d/%d cut by its %s share of the wall", lastAttemptNum, limit, lastBound)
		if len(earlierNotes) > 0 {
			msg = strings.Join(earlierNotes, "; ") + "; " + msg
		}
		if skipped != nil {
			msg += "; " + skipped.msg
		}
		return nil, tokensOut, false, attempts, &repackCutoffErr{msg: msg, raw: lastRaw}
	}
	finalErr := fmt.Errorf("attempt %d/%d (%s): %w", lastAttemptNum, limit, boundText(lastBound), lastRaw)
	if len(earlierNotes) > 0 {
		finalErr = fmt.Errorf("%s; %w", strings.Join(earlierNotes, "; "), finalErr)
	}
	if skipped != nil {
		finalErr = fmt.Errorf("%w; %s", finalErr, skipped.msg)
	}
	return nil, tokensOut, genErrIsTransport(lastRaw), attempts, finalErr
}

// outerObject trims text to its outermost {...} span (fences and prose around
// it dropped); text with no such span is returned trimmed as is.
func outerObject(text string) string {
	t := strings.TrimSpace(text)
	if i, j := strings.Index(t, "{"), strings.LastIndex(t, "}"); i >= 0 && j > i {
		return t[i : j+1]
	}
	return t
}

// directWrapperMax is the most prose (fences, "Here is the result:", a
// closing line) that may surround an object for directStructured to take it
// as the answer when the object is under half of the text.
const directWrapperMax = core.AnswerWrapperMax

// directStructured reports whether the loop's final text, trimmed to its
// outermost {...} span (fences and prose around it are fine), already
// validates against the contract's schema — after the same lossless scalar
// coercion the re-pack lanes apply. ok=false means "re-pack it"; nothing
// about the text is judged beyond shape.
func directStructured(output string, rawSchema json.RawMessage) (json.RawMessage, bool) {
	direct, _, ok := directStructuredNoted(output, rawSchema)
	return direct, ok
}

// directSchemaInstruction builds a concise system-prompt suffix naming the exact JSON
// keys and types required by rawSchema so capable agent seats emit valid JSON directly
// on their final turn (accepted by directStructuredNoted in 0 ms, skipping the extra
// structured re-pack LLM round-trip). Returns "" for schemas without named properties.
func directSchemaInstruction(rawSchema json.RawMessage) string {
	var schema map[string]any
	if json.Unmarshal(rawSchema, &schema) != nil {
		return ""
	}
	props, ok := schema["properties"].(map[string]any)
	if !ok || len(props) == 0 {
		return ""
	}
	fields := gbnf.FromJSONSchema(schema)
	if len(fields) == 0 {
		return ""
	}
	names := make([]string, 0, len(fields))
	for _, f := range fields {
		names = append(names, f.Name)
	}
	return fmt.Sprintf("FINAL ANSWER FORMAT: Once you have finished your tool calls, reply with ONLY a single raw JSON object (no surrounding prose or markdown fences) containing these exact fields: %s. %s",
		repackFieldList(names, props), repackTypeRule)
}

// directStructuredNoted is directStructured that also says which fields the
// coercion re-typed ("" when the object validated as written), so the delivered
// object is never silently different from what the seat wrote.
func directStructuredNoted(output string, rawSchema json.RawMessage) (json.RawMessage, string, bool) {
	var schema map[string]any
	if json.Unmarshal(rawSchema, &schema) != nil {
		return nil, "", false
	}
	// Only a schema that names fields can be matched by shape: against a
	// property-less schema the validator checks "is this JSON" and nothing
	// more, and a stray {} in prose would pass (review finding, 0.115.12).
	if props, ok := schema["properties"].(map[string]any); !ok || len(props) == 0 {
		return nil, "", false
	}
	trimmed := strings.TrimSpace(output)
	i, j := strings.Index(trimmed, "{"), strings.LastIndex(trimmed, "}")
	if i < 0 || j <= i {
		return nil, "", false
	}
	// The object must BE the answer, not an aside inside it: either most of
	// the text, or wrapped in no more than a short preamble/fence/tail — so a
	// code sample or an "{example}" inside a long prose answer still goes
	// through the re-pack.
	if span, outside := j+1-i, len(trimmed)-(j+1-i); span*2 < len(trimmed) && outside > directWrapperMax {
		return nil, "", false
	}
	content := []byte(strings.TrimSpace(trimmed[i : j+1]))
	if validator.Validate(content, schema) == nil {
		return json.RawMessage(content), "", true
	}
	if fixed, changed, ok := coerceToSchemaNoted(content, schema); ok {
		return json.RawMessage(fixed), coercedNote(changed), true
	}
	return nil, "", false
}

// repackTimeout bounds ONE re-pack HTTP call by the budget it may generate:
// the seat's per-call `request_timeout_sec` (120 s by default) was sized for
// a one-line answer, and a 3,283-token re-pack on the 4B at ~20 tok/s (the
// 0.115.10 acceptance run) died at that timeout as "structured re-pack
// unreachable" — a transport verdict on a seat that was answering. Six
// tokens per second is the slowest a fleet seat generates (the 4B under a
// second job); the contract wall (cctx) still bounds the call above this.
func repackTimeout(cfg config.Config, budget int) time.Duration {
	t := time.Duration(cfg.RequestTimeoutSec) * time.Second
	if t < agentRepackChatTimeout {
		t = agentRepackChatTimeout
	}
	if byBudget := time.Duration(budget/6) * time.Second; byBudget > t {
		t = byBudget
	}
	return t
}

// repackGates are the cascade-lane probe closures ONE repackStructured call
// shares across every client it builds (register D-85/D-108, W-19).
// llamaclient.LocalSwapBusy and llamaclient.FleetLaneGates each return a
// closure that caches its own probe for a TTL (laneBusyTTL / laneResidencyTTL,
// both a few seconds) — but that cache is only as long-lived as the closure
// itself, and repackClient used to build a fresh one on every call. Building
// them ONCE here and threading the SAME closures into every client this call
// constructs (both grammar attempts AND the chat fallback) is what lets that
// cache do its job: one live probe per window, not one per attempt.
type repackGates struct {
	busy     func() bool
	busyFor  func(model string) (bool, string)
	resident func(base, model string) bool
	resolve  func(base, model string) (ok bool, path, token string)
}

// newRepackGates builds repackGates for one repackStructured call. The lease
// check (busy) is free (a lock-file read) and always built; the network-probe
// pair (busyFor/resident/resolve) is built only when a cascade lane is actually
// configured — mirroring repackClient's old guard exactly, so a box with no
// cascade_remote_lanes pays nothing extra.
func (p *Pipeline) newRepackGates() repackGates {
	gpuLockPath, stateDir := p.cfg.GPULockPath, p.cfg.StateDir
	g := repackGates{busy: func() bool { return delegate.LocalBusy(gpuLockPath, stateDir) }}
	if len(p.cfg.CascadeRemoteLanes) > 0 {
		g.busyFor = llamaclient.LocalSwapBusy(p.cfg.Endpoint)
		// FleetLaneResolver returns residency + route from ONE probe snapshot so
		// a TTL boundary cannot split them across a node lane (C-41b).
		g.resident, g.resolve = llamaclient.FleetLaneResolver(p.cfg.FleetAuthToken)
	}
	return g
}

// repackChatPath is the chat route the re-pack's grammar-free lane rides. It is spelled here, in a file
// the model-dispatched-route lint lists (repackClient hands the path to llamaclient, which takes the
// affinity gate before every send), and referenced from the rescue, which must not spell it again.
const repackChatPath = "/v1/chat/completions"

// repackClient is a seat client for one re-pack lane, on the given path, with
// the given transport-level timeout (repackAttemptDeadline sizes it per
// attempt; repackTimeout is still the plain per-budget rule callers that want
// it unbounded by the wall can pass directly) and the same seat-endpoint
// routing the recorded pipeline uses, wired to gates — this call's SHARED
// lane-probe closures (newRepackGates), never rebuilt per client even though
// the *llamaclient.Client struct itself still is (a cheap allocation; the
// probe caches gates carries are the part that was expensive to rebuild).
// Construction otherwise mirrors openPipeline / NewRecordlessPipeline exactly
// — seat endpoints AND the cascade remote lanes — so the re-pack keeps the
// busy-hour failover the pipeline's own client has (review finding,
// 0.115.12).
func (p *Pipeline) repackClient(path string, timeout time.Duration, gates repackGates) *llamaclient.Client {
	c := llamaclient.New(p.cfg.Endpoint, path, p.cfg.Model, timeout).
		WithSeatEndpoints(p.cfg.SeatEndpoints)
	if len(p.cfg.CascadeRemoteLanes) > 0 {
		c = c.WithRemoteLanes(p.cfg.CascadeRemoteLanes, gates.busy, gates.busyFor, gates.resident).WithLaneResolve(gates.resolve)
	}
	return c
}

// streamRefusedNote says so when the seat refuses streamed requests (remembered
// for half an hour, llamaclient.StreamRefusedAt): its re-pack then ran as one
// non-streamed answer, bounded by its allowance alone. Pure sync.Map lookup —
// never constructs a Client or clones an HTTP transport.
func (p *Pipeline) streamRefusedNote(seat string) string {
	if !llamaclient.StreamRefusedAt(p.cfg.Endpoint, p.cfg.Model, p.cfg.SeatEndpoints, seat) {
		return ""
	}
	return "streaming refused by this seat: the re-pack ran as one non-streamed answer, bounded by its allowance alone"
}

// repackAttemptDeadline bounds ONE re-pack attempt (register D-85/D-108,
// W-19): the seat's own per-call allowance (repackTimeout, sized to this
// attempt's budget) narrowed to what the remaining wall actually buys when
// split evenly across the attempts still owed a turn (attemptsLeft, this one
// included). It sizes the CLIENT's transport-level timeout (repackClient),
// never a context wrapped around the call — ctx itself always carries the
// real wall unchanged, so llamaclient's own seatwait retry loop (a 429/503
// answer retries on the CONTRACT's shared contention budget, not a
// per-attempt one) and the caller's wall-timeout classification
// (errors.Is(ctx.Err(), context.DeadlineExceeded), read after this call
// returns) both keep reading the SAME clock they always have. Before this, a
// client's static per-call timeout was the ONLY bound below the contract
// wall, so a slow first attempt could sit on its full allowance with two more
// attempts still due — a wall that had, say, 30 s left let attempt one alone
// burn all 30 rather than leaving room for the retry and the chat fallback.
// No deadline on ctx, or nothing left to divide by, returns the seat
// allowance unnarrowed — the pre-D-108 behaviour.
func repackAttemptDeadline(ctx context.Context, cfg config.Config, budget, attemptsLeft int) time.Duration {
	d := repackTimeout(cfg, budget)
	if attemptsLeft <= 0 {
		return d
	}
	dl, ok := ctx.Deadline()
	if !ok {
		return d
	}
	if remaining := time.Until(dl); remaining > 0 {
		if share := remaining / time.Duration(attemptsLeft); share < d {
			d = share
		}
	}
	return d
}

// boundText spells a re-pack attempt's transport bound for a failure note; 0 is
// the attempt that ran without one (the context owned its deadline).
func boundText(d time.Duration) string {
	if d <= 0 {
		return "no transport bound; the liveness monitor governs"
	}
	return "bound " + d.String()
}

// expectedRepackTokens is the size the structured re-pack of output is expected
// to come back at: the re-pack re-writes the answer as JSON, so about a token
// per three characters of it plus the object's own overhead, never more than the
// budget the completion may emit. It sizes the liveness allowance (PR-5: the
// answer at the seat's rate, not a flat 120 s), so it is the EXPECTED size, not
// the cap: the flat bound of a wedged engine stretches to the phase's allowance
// (ADR 0061), and an allowance sized to the cap would hold a dead seat for it.
func expectedRepackTokens(output string) int {
	n := len(output)/3 + 64
	if b := repackBudget(output); n > b {
		n = b
	}
	return n
}

// repackBudget sizes the structured re-pack's completion budget from the text
// it re-packs (0.115.10). The re-pack is an EXTRACTION over the loop's final
// answer, so its output is bounded by that answer: about a token per three
// characters of source plus JSON overhead, never below the historical 1,024
// and never above agentRepackMaxTokensCap. A fixed 1,024 was right for a
// one-line answer and wrong the moment 0.115.8 let a thinking seat finish a
// long one: a 22,865-char, seven-array extraction came back as a JSON prefix
// and was filed as "invalid json" (2026-09-10, both fleet seats).
func repackBudget(output string) int {
	b := len(output)/3 + 512
	if b < agentRepackMaxTokens {
		return agentRepackMaxTokens
	}
	if b > agentRepackMaxTokensCap {
		return agentRepackMaxTokensCap
	}
	return b
}

// repackViaChat is the grammar-free re-pack lane: a plain chat completion on
// the seat asking for ONLY a JSON object, field types spelled out in the
// prompt (a grammar would have enforced them; without one, "7" vs 7 is exactly
// the miss a type-annotated prompt prevents — measured on gpt-oss-20b). The
// answer is trimmed to its outermost {...} span before validation, because
// chat-route answers legitimately arrive fenced or prefixed where the native
// grammar route could not. client is repackStructured's hoisted chat-path
// client (register D-85/D-108) — seat-endpoint routing mirrored from the main
// client's construction (recordless.go): the pipeline's own client is pinned
// to the native completion path and cannot make this call.
//
// Returns the FAILURE itself (PR #366 correctness review, blocker: this used
// to report a bare ok=false on any failure — a transport failure, where the
// seat never answered, looked IDENTICAL to a validation failure, where it
// answered wrong — so when both grammar attempts had already failed on
// validation, repackStructured fell through to that STALE validation error
// instead of the chat fallback's own, real one). The caller classifies the
// returned error; repackViaChat makes no infrastructure/budget/abstention
// judgment of its own. The GenResult is whatever completion came back, usable or
// not (zero when none did), so the caller can count and record a failed attempt.
func (p *Pipeline) repackViaChat(ctx context.Context, client *llamaclient.Client, seat string, schema map[string]any, output string, budget int, clampNote string, noRepeat bool, correction string, extra ...llamaclient.GenOption) (json.RawMessage, llamaclient.GenResult, string, error) {
	props, _ := schema["properties"].(map[string]any)
	names := make([]string, 0, len(props))
	for name := range props {
		names = append(names, name)
	}
	sort.Strings(names)
	// Each field's type, and a list's item type, ride in the prompt. The old
	// instruction here ended "numbers unquoted, strings quoted", which a seat read
	// together with a field called `numbers` and answered bare JSON numbers for a
	// list of strings (register C-80).
	//
	// The chat prompt never carried "use empty values when a field is absent", but a TEXT that
	// is itself a JSON object is told so here too (agentrepackfidelity.go), and the bound the
	// schema puts on a list rides with the fields.
	source := newRepackSource(output)
	system := "You extract structured data from text. Output ONLY a JSON object — no prose, no code fences. "
	if rule := source.absentRule(); rule != emptyValuesRule {
		system += rule + " "
	}
	system += repackTypeRule
	notes := []string{limitsNote(schema), source.keysNote(), correction}
	if noRepeat {
		// An earlier attempt of this call looped: this one is told not to, before the
		// text (the caller also sends the frequency penalty in extra).
		notes = append(notes, repackNoRepeatNote)
	}
	user := repackUserPrompt("Extract these fields from the text as a JSON object", repackFieldList(names, props), notes, output)
	gres, gerr := client.Generate(ctx, llamaclient.GenRequest{Model: seat, System: system, User: user, MaxTokens: budget, Temperature: p.cfg.Temperature}, append([]llamaclient.GenOption{llamaclient.WithoutThinking()}, extra...)...)
	if gerr != nil {
		return nil, partialOf(gres, gerr), "", gerr
	}
	if gres.Truncated {
		return nil, gres, "", truncatedRepackErr("chat re-pack", budget, len(output), judgeCut(output, gres), clampNote, "")
	}
	content := outerObject(gres.Content)
	if verr := validator.Validate([]byte(content), schema); verr != nil {
		fixed, changed, ok := coerceToSchemaNoted([]byte(content), schema)
		if !ok {
			return nil, gres, "", verr
		}
		if loopWhy := degenerateList(fixed, output); loopWhy != "" {
			return nil, gres, "", errors.New("chat re-pack " + loopWhy)
		}
		if why := core.ListsEmptied(fixed, schema, output); why != "" {
			return nil, gres, "", errors.New("chat re-pack " + why)
		}
		return json.RawMessage(fixed), gres, coercedNote(changed), nil
	}
	if loopWhy := degenerateList([]byte(content), output); loopWhy != "" {
		return nil, gres, "", errors.New("chat re-pack " + loopWhy)
	}
	if why := core.ListsEmptied([]byte(content), schema, output); why != "" {
		return nil, gres, "", errors.New("chat re-pack " + why)
	}
	return json.RawMessage(content), gres, "", nil
}

// coerceToSchema repairs the failure shapes a grammar would have prevented and no
// prompt reliably does: scalar TYPE mismatches from a grammar-less seat — "7"
// where the schema wants a number, "true" where it wants a bool, and, the other
// way, a bare 7 where it wants the string "7" (register C-80: a research digest's
// `numbers` list holds strings, and the chat lane answered JSON numbers for it).
// It reads every property and every item of an array property, at EVERY depth along
// the schema's `properties` and `items` (F43: the grammar of a llama.cpp seat quotes
// a list of numbers or booleans wherever it sits, and this is what turns it back).
// Found live on the FreeToken gpt-oss seat (2026-08-27/28): the model answers
// correctly and quotes every scalar, so each typed contract abstained after a
// CORRECT answer.
// Coercion is deterministic and lossless — a value is converted only when the
// schema demands the type AND its text says the same thing in that type — and the
// result must re-validate in full before it counts. Anything beyond scalar
// re-typing (missing fields, wrong structure, null, an object where a scalar goes)
// still fails honestly.
//
// Numbers are decoded with UseNumber, so they stay the text the seat wrote: 12.50
// becomes the string "12.50", never "12.5", and a number nothing touched comes
// back with every digit (a float64 round trip rewrote 12345678901234567890).
func coerceToSchema(content []byte, schema map[string]any) ([]byte, bool) {
	fixed, _, ok := coerceToSchemaNoted(content, schema)
	return fixed, ok
}

// coerceToSchemaNoted is coerceToSchema that also names what it re-typed, one entry
// per field in name order ("id", or "numbers (3 items)" for a list), so the object a
// run delivers is never silently different from the one the seat wrote. A field below
// the top is named by its path: "meta.owner.id", and "rows[].scores (3 items)" for the
// scalar items of the lists inside every object of a list (the count is over all of
// them).
func coerceToSchemaNoted(content []byte, schema map[string]any) ([]byte, []string, bool) {
	dec := json.NewDecoder(bytes.NewReader(content))
	dec.UseNumber()
	var obj map[string]any
	if dec.Decode(&obj) != nil {
		return nil, nil, false
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, nil, false // trailing data: json.Unmarshal refused it, and so does this
	}
	props, ok := schema["properties"].(map[string]any)
	if !ok {
		return nil, nil, false
	}
	lg := &coerceLog{items: map[string]int{}}
	coerceProps(obj, props, "", lg)
	changed := lg.notes()
	if len(changed) == 0 {
		return nil, nil, false
	}
	fixed, merr := json.Marshal(obj)
	if merr != nil {
		return nil, nil, false
	}
	if validator.Validate(fixed, schema) != nil {
		return nil, nil, false
	}
	return fixed, changed, true
}

// coerceLog is what one coercion re-typed: the scalar fields by path, and the count of
// re-typed items per list path.
type coerceLog struct {
	scalars []string
	items   map[string]int
}

// notes is the log as the note entries, sorted: "id", "numbers (3 items)", "s (1 item)".
func (lg *coerceLog) notes() []string {
	out := append([]string(nil), lg.scalars...)
	for path, n := range lg.items {
		unit := "items"
		if n == 1 {
			unit = "item"
		}
		out = append(out, fmt.Sprintf("%s (%d %s)", path, n, unit))
	}
	sort.Strings(out)
	return out
}

// coerceProps re-types the properties of one decoded object along its schema's `properties`,
// in place. path is the object's own path ("" at the top).
func coerceProps(obj map[string]any, props map[string]any, path string, lg *coerceLog) {
	for name, raw := range props {
		spec, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		got, present := obj[name]
		if !present {
			continue
		}
		obj[name] = coerceValue(got, spec, joinCoercePath(path, name), lg)
	}
}

// coerceValue re-types one decoded value along its schema and returns it: a list is read item by
// item (a scalar item is re-typed to the items' type, and counted against the list's path; an
// object or list item is read along the items' schema, its own paths below "<path>[]"), an
// object is read along its `properties`, and a scalar is re-typed to the schema's type. A value
// the schema does not describe by its shape is returned as it came.
func coerceValue(v any, spec map[string]any, path string, lg *coerceLog) any {
	switch t := v.(type) {
	case []any:
		items, _ := spec["items"].(map[string]any)
		itemWant, _ := items["type"].(string)
		for i, el := range t {
			switch el.(type) {
			case []any, map[string]any:
				t[i] = coerceValue(el, items, path+"[]", lg)
			default:
				if nv, ok := coerceScalar(el, itemWant); ok {
					t[i] = nv
					lg.items[path]++
				}
			}
		}
		return t
	case map[string]any:
		if props, ok := spec["properties"].(map[string]any); ok {
			coerceProps(t, props, path, lg)
		}
		return t
	}
	want, _ := spec["type"].(string)
	if nv, ok := coerceScalar(v, want); ok {
		lg.scalars = append(lg.scalars, path)
		return nv
	}
	return v
}

func joinCoercePath(path, name string) string {
	if path == "" {
		return name
	}
	return path + "." + name
}

// coercedNote is what an attempt's record and the run's repack_note say when the
// object was re-typed to fit the schema.
func coercedNote(changed []string) string {
	return "coerced to the schema's types: " + strings.Join(changed, ", ")
}

// coerceScalar re-types ONE decoded value to the scalar type the schema names. ok
// is false when the value is not one of the shapes that converts without losing
// anything: a string holding a JSON number (for number/integer) or a bool (for
// boolean), or a number (a json.Number, the text as written) for a string.
func coerceScalar(v any, want string) (any, bool) {
	switch want {
	case "number", "integer":
		s, isStr := v.(string)
		if !isStr {
			return nil, false
		}
		var n json.Number
		if err := json.Unmarshal([]byte(strings.TrimSpace(s)), &n); err != nil {
			return nil, false
		}
		if _, ferr := n.Float64(); ferr != nil {
			return nil, false // 1e999: a number no float holds is not a number the validator can judge
		}
		return n, true
	case "boolean":
		s, isStr := v.(string)
		if !isStr {
			return nil, false
		}
		switch strings.ToLower(strings.TrimSpace(s)) {
		case "true":
			return true, true
		case "false":
			return false, true
		}
	case "string":
		if n, isNum := v.(json.Number); isNum {
			return n.String(), true
		}
	}
	return nil, false
}

const admissionPoll = 3 * time.Second

// seatLineAllowance / seatLineBeat: a run waiting in line at the seat cap
// publishes phase "admission" with this allowance at most every beat, and at
// once whenever the line moves (register C-60, 0.143.0). The wait may now last
// the run's wall, and a remote delegator keeps polling a job only while its
// last report is inside the published allowance: without the heartbeat it
// gave up a job the node still held in line, which then ran for nobody. A
// node that stops reporting is given up one allowance + grace later. Vars so
// a test can compress the beat.
var (
	seatLineAllowance = 30 * time.Second
	seatLineBeat      = 5 * time.Second
)

// seatLineHeartbeat is the tick AwaitSeatSlotReporting calls while this run
// waits in line: it reports to the run's registry record and to the fleet
// job's progress (core.ReportProgress), never as progress of the run itself.
func seatLineHeartbeat(ctx context.Context, act *gpuactivity.Handle) func(ahead int) {
	var last time.Time
	lastAhead := -1
	return func(ahead int) {
		now := time.Now()
		if ahead == lastAhead && now.Sub(last) < seatLineBeat {
			return
		}
		last, lastAhead = now, ahead
		act.OnAllowance("admission", seatLineAllowance)
		core.ReportProgress(ctx, core.LiveProgress{Phase: "admission", LastProgressMs: now.UnixMilli(), AllowanceMs: seatLineAllowance.Milliseconds()})
	}
}

func admissionBudget(sec int) time.Duration {
	switch {
	case sec < 0:
		return 0
	case sec == 0:
		// 300 s since 0.115.11 (was 120): the budget now also covers the seat's
		// own cold load (warmSeat), and a vLLM seat takes 125–250 s to load
		// plus a Triton JIT on its first completion. The number lives in core
		// because the DELEGATOR must allow for this window too (register
		// D-116) and cannot import this package.
		return time.Duration(core.AgentAdmissionSecDefault) * time.Second
	}
	return time.Duration(sec) * time.Second
}

// cordonWait is the time a run spent at the cordon, counted only when it
// actually waited: an ungated pass takes nanoseconds, and stamping those as
// admission time reported a wait that never happened and shaved the warm-up's
// budget below its one-poll floor (CI, 2026-09-14 — the Windows clock had hidden it).
func cordonWait(since time.Time) time.Duration {
	if w := time.Since(since); w >= time.Millisecond {
		return w
	}
	return 0
}

// AdmissionBudget is admissionBudget for the other run launchers (the MCP
// agent_run door), so every door holds at the cordon for the same window.
func AdmissionBudget(sec int) time.Duration { return admissionBudget(sec) }

// WarmSeat is warmSeat for the other run launchers (the MCP agent_run door), so
// no door loads a cold seat inside its wall or probes its window before it is up.
func WarmSeat(ctx context.Context, endpoint, seat string, budget time.Duration) (time.Duration, string, bool) {
	return warmSeat(ctx, endpoint, seat, budget)
}

// WarmSeatOutcome is warmSeatOutcome for the other run launchers: WarmSeat's answer plus whether the
// warm-up CONFIRMED the seat loaded, which is what lets the window probe take one short read after the
// admission budget is spent (ADR 0106).
func WarmSeatOutcome(ctx context.Context, endpoint, seat string, budget time.Duration) (time.Duration, string, bool, bool) {
	return warmSeatOutcome(ctx, endpoint, seat, budget)
}

// AwaitSeatAdmission is awaitSeatAdmission for the other run launchers (the MCP
// agent_run door). Both doors drive the same loop on the same seat behind the
// same llama-swap, so both must wait out another session's swap the same way —
// and this one had no pre-flight at all (register S-25): an agent_run that
// arrived mid-swap spent its wall inside llama-swap's silent queue, which is the
// exact failure ADR 0032 removed from the delegation door in 2026-09-02.
func AwaitSeatAdmission(ctx context.Context, endpoint, seat string, budget time.Duration) (time.Duration, string) {
	return awaitSeatAdmission(ctx, endpoint, seat, budget)
}

// seatMatcher answers "is this GET /running row MY seat?" for a seat that may be
// bound by an ALIAS.
//
// llama-swap's /running names models by their CANONICAL id only, while the
// harness binds agent seats by alias on the reference deployment (`agent-pool` ->
// `qwen3.8-27b-vllm`, `offload-e4b` -> `gemma-4-e4b`). A reader that matches
// /running by the bound name therefore never finds its own seat: the admission
// pre-flight's "my seat is already ready" fast path was dead on every alias-bound
// box, and a READY seat slept the entire admission budget whenever any OTHER
// model happened to be mid-swap. 406 delegation-log rows carry the symptom in so
// many words — "/running lists the seat under another id". internal/seatload
// fixed exactly this for the drain (register C-11); this is the same resolution,
// through the same swapclient.Roster.Canonical, applied to the second reader.
//
// The roster read is LAZY and happens at most once: a caller asks for it only
// when the bare name matched nothing and the answer would otherwise be "wait", so
// a seat bound by its own id pays no extra round trip. A roster that cannot be
// read leaves the bare name in place — the pre-fix behaviour, never a refusal.
type seatMatcher struct {
	endpoint string
	names    []string
	// resolved latches on a SUCCESSFUL roster read only. Latching it on the
	// attempt disabled the alias match for the rest of the wait after ONE
	// transient error — and the moment the alias match matters is a box
	// contended enough for another model to be mid-swap, which is exactly the
	// moment that read times out or 500s. The seat then burned the whole
	// admission budget for a swap it had no stake in: S-08's own symptom,
	// intermittent and silent (blocker, review round 1).
	resolved bool
	// note is the FIRST resolution failure, carried to admission_note. A probe
	// that failed silently is the defect class this change exists to remove, so
	// this one does not get to be the exception.
	note string
}

func newSeatMatcher(endpoint, seat string) *seatMatcher {
	return &seatMatcher{endpoint: endpoint, names: []string{seat}}
}

// matches reports whether a /running row's model id is this seat under any name
// resolved so far.
func (m *seatMatcher) matches(id string) bool {
	for _, n := range m.names {
		if strings.EqualFold(id, n) {
			return true
		}
	}
	return false
}

// resolve reads the roster once and adds the canonical id this seat's name is an
// alias of. It reports whether it learned a NEW name — i.e. whether re-scanning
// rows already in hand can change the answer.
func (m *seatMatcher) resolve(ctx context.Context) bool {
	if m.resolved {
		return false
	}
	roster, err := swapclient.FetchRoster(ctx, m.endpoint, admissionPoll)
	if err != nil {
		// NOT latched: the caller polls again inside the same admission budget,
		// and the next read may well answer. Reported once — repeating it every
		// poll would bury the rest of admission_note.
		if m.note == "" {
			m.note = "seat alias resolution failed (proceeding with the bound name): " + err.Error()
			log.Printf("agent task: seat alias resolution (%s) failed (proceeding with the bound name): %v", m.names[0], err)
		}
		return false
	}
	m.resolved = true
	id, ok := roster.Canonical(m.names[0])
	if !ok || strings.EqualFold(id, m.names[0]) {
		return false
	}
	m.names = append(m.names, id)
	return true
}

// canonical is the model id the seat's name resolved to: the id the roster gave when the name is an alias, the name itself
// when the roster lists it as an id, and "" while no roster read has succeeded.
func (m *seatMatcher) canonical() string {
	if !m.resolved {
		return ""
	}
	return m.names[len(m.names)-1]
}

// joinAdmissionNotes concatenates admission findings with "; ", dropping empties
// — the same shape the caller uses to fold the pre-flight's note into the
// warm-up's, so one admission_note can carry every step that had something to
// say without any of them overwriting another.
func joinAdmissionNotes(notes ...string) string {
	kept := notes[:0:0]
	for _, n := range notes {
		if strings.TrimSpace(n) != "" {
			kept = append(kept, n)
		}
	}
	return strings.Join(kept, "; ")
}

// warmSeat loads an ABSENT seat outside the wall (D-64). One GET through
// llama-swap's per-model passthrough (`/upstream/<seat>/v1/models`, the same
// route ProbeServedWindow uses) makes llama-swap swap the seat in and answers
// only once its health check passes; the call is bounded by `budget` (the
// /running probes around it carry their own admissionPoll timeout each, so
// the wall-clock spent can exceed the budget by up to two poll intervals).
// Then /running is polled (two extra polls at most) until the seat reads ready.
// Returns the time spent, a note when residency could not be settled — a probe
// failure, a spent budget — so the wire says "the gate could not tell" rather
// than "nothing was loading", and whether a load was ATTEMPTED at all.
//
// That third answer cannot be derived from the first two. A sub-tick load
// measures 0 (Windows CI, and any warm passthrough), so `spent > 0` misses real
// loads; and since W-08 a note is also returned by exits that warmed NOTHING, so
// `note != ""` over-reports them. The coherence probe (D-118) keys on exactly
// "was this seat loaded for this run", and it now gets that fact directly.
// A seat that is already ready costs one /running probe and returns (0, "", false).
func warmSeat(ctx context.Context, endpoint, seat string, budget time.Duration) (time.Duration, string, bool) {
	spent, note, attempted, _ := warmSeatWith(ctx, endpoint, seat, budget, nil)
	return spent, note, attempted
}

// warmSeatOutcome is warmSeat with a fourth answer: the seat is CONFIRMED loaded,
// because the passthrough answered 200 or /running listed the seat ready
// afterwards. A load that was attempted and failed (the request errored, the
// budget ran out under a load still in progress) is attempted but not loaded, and
// what it spent is the cost of a failed start, not a measurement of a cold load:
// recording it taught the store a 3 s "cold load" for every failed start of an
// 18-minute outage (register C-66). A warm request llama-swap answered with a
// non-200 while the seat never read ready loaded nothing at all and is not even
// attempted (register C-76).
func warmSeatOutcome(ctx context.Context, endpoint, seat string, budget time.Duration) (time.Duration, string, bool, bool) {
	return warmSeatWith(ctx, endpoint, seat, budget, nil)
}

// warmStatus is what a warm-up learned beyond warmSeat's three answers. Refused
// is the HTTP status of a passthrough refusal that is POSITIVE evidence the seat's
// process did not start (warmStartFailed); 0 = there was none, whatever else the
// warm-up answered.
type warmStatus struct{ Refused int }

// residency is what one read of llama-swap's /running says about a seat.
type residency struct {
	ready bool   // the seat's own row reads ready
	state string // the state of the seat's own row when it is not ready ("" = no row)
	busy  string // "<id>:<state>" of a row for ANOTHER model that is mid-swap ("" = none)
	// others is the other models listed ready, sorted, on one line: what the seat's cold-load measurement compares between
	// the start and the end of a load (seatmeasure.go).
	others string
}

// warmBodyMax bounds the part of a refused warm request's body that is read.
const warmBodyMax = 4 << 10

// warmStartFailed decides whether a warm request refused with a server error is
// POSITIVE evidence that the seat's process did not start, so a run may defer at
// once instead of spending its wall on it. It is not when llama-swap says the seat
// is busy or on its way (seatwait.Retryable: 429, 503 "process is not ready", a
// 500 of its own, a health check that timed out, an empty 502 — the answers of a
// seat PEERS hold), when the seat's own row reads starting or stopping, when
// another model is mid-swap (this request may have been aborted by a newer one),
// or when /running could not be read. A busy card is a place in line, never a
// reason to refuse. whyNot names what stopped it.
func warmStartFailed(status int, body string, res residency, readErr error) (failed bool, whyNot string) {
	switch {
	case status < 500:
		return false, "the refusal is not a server error"
	case readErr != nil:
		return false, "/running could not be read, so the seat's state is unknown: " + readErr.Error()
	case res.ready:
		return false, "the seat reads ready"
	case res.state == "starting" || res.state == "stopping":
		return false, fmt.Sprintf("the seat's own row reads %s: a load is in flight", res.state)
	case res.busy != "":
		return false, res.busy + " is mid-swap: the seat may be queued behind it"
	case strings.Contains(strings.ToLower(body), seatwait.DeathMarker):
		return true, ""
	case seatwait.Retryable(status, body):
		return false, "llama-swap answered a busy shape: peers hold the seat"
	}
	return true, ""
}

// warmSeatWith is warmSeatOutcome that also reports the refusal it met (st may be
// nil). A caller that passes st is told when a 5xx refusal is positive evidence the
// seat failed to START (warmStartFailed) and decides what to do about it
// (runAgentTask defers when the box asks for it); a refusal that is not such
// evidence, and a caller that passes nil, keep proceeding into the wall with the
// note, as before.
func warmSeatWith(ctx context.Context, endpoint, seat string, budget time.Duration, st *warmStatus) (time.Duration, string, bool, bool) {
	// A cold load this call starts is measured for what it costs the host (seatmeasure.go): the one place both contract
	// doors and the kv-slot rewarm load the seat through. The measurement never changes what the warm-up answers.
	var meas seatLoadMeter
	spent, note, attempted, loaded := warmSeatMeasured(ctx, endpoint, seat, budget, st, &meas)
	if attempted && !loaded {
		// The warm request went out and the budget ended before the seat was ready: the load goes on inside the wall, and
		// on the reference box it usually does (loads of 281 to 399 s against a 300 s admission budget). The measurement
		// follows it to ready instead of dropping every such load.
		meas.endWhenReady(endpoint, seat)
	} else {
		meas.end(attempted && loaded)
	}
	return spent, note, attempted, loaded
}

// warmSeatMeasured is the body of warmSeatWith. meas.begin is called just before the warm request, and only when the seat had no
// row in /running and no other model was mid-swap: a load this call would start, not one already in flight and not a seat already
// loaded. The measurement is handed the looks at /running this function makes anyway and makes no request of its own here.
func warmSeatMeasured(ctx context.Context, endpoint, seat string, budget time.Duration, st *warmStatus, meas *seatLoadMeter) (time.Duration, string, bool, bool) {
	if strings.TrimSpace(endpoint) == "" {
		return 0, "", false, false // no endpoint to warm against: the gate is off by construction
	}
	if budget < admissionPoll {
		if budget <= 0 {
			return 0, "", false, false // the admission gate is off (agent_admission_wait_sec −1)
		}
		// Admission spent the budget before the warm-up got a turn. Proceeding
		// into the wall is right; doing it SILENTLY is what left admission_note
		// empty on a seat that may still be cold, so the wire read "nothing was
		// loading" where the truth was "nobody looked" (register S-24).
		return 0, fmt.Sprintf("no admission budget left for the warm-up (%.0fs, under one poll interval): a cold seat will load inside the wall", budget.Seconds()), false, false
	}
	sc, err := swapclient.New(endpoint, admissionPoll)
	if err != nil {
		return 0, "warm-up has no swap client (proceeding): " + err.Error(), false, false
	}
	// The seat may be listed under its CANONICAL id while the contract names an
	// alias; seatMatcher resolves that, and only when the bare name missed.
	m := newSeatMatcher(endpoint, seat)
	// look reads /running once: is the seat ready, what state is its own row in and
	// is another model mid-swap. The alias is resolved only when the bare name
	// missed.
	look := func() (residency, error) {
		rows, rerr := sc.Running(ctx)
		if rerr != nil {
			return residency{}, rerr
		}
		read := func() residency {
			var res residency
			var others []string
			for _, r := range rows {
				switch {
				case m.matches(r.ID):
					if r.State == "ready" {
						res.ready = true
					} else if res.state == "" {
						res.state = r.State
					}
				case r.State != "ready" && res.busy == "":
					res.busy = r.ID + ":" + r.State
				case r.State == "ready":
					others = append(others, r.ID)
				}
			}
			sort.Strings(others)
			res.others = strings.Join(others, " ")
			return res
		}
		res := read()
		if !res.ready && m.resolve(ctx) {
			res = read()
		}
		return res, nil
	}
	res0, rerr := look()
	if rerr != nil || res0.ready {
		if rerr != nil {
			// "Could not read" is not "is ready", and it was reported as
			// neither. A seat whose residency is unknown proceeds into the wall
			// possibly cold, and the wire has to say so (register S-24).
			return 0, "warm-up could not read /running (proceeding; the seat may still be cold): " + rerr.Error(), false, false
		}
		return 0, m.note, false, false // already resident: nothing to warm; only an alias-probe failure, if any, to report
	}
	// A load this call would start: no row for the seat and no other model mid-swap. The measurement itself begins further
	// down, after the wait for the card, so nothing that happens during that wait is in its baseline.
	coldStart := res0.state == "" && res0.busy == ""
	start := time.Now()
	b := swapclient.BaseURL(endpoint)
	if b == "" {
		return 0, joinAdmissionNotes(m.note, "warm-up could not resolve a llama-swap root from the endpoint (proceeding; the seat may still be cold)"), false, false
	}
	wctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	// The warm-up is a deliberate LOAD, so it passes the GPU-lease fence first
	// (2026-09-22): a render or an exclusive hold taken after this run's cordon
	// must not get the seat loaded onto its cards. It waits for the card inside
	// the warm-up budget; still fenced at the end, it warms nothing, says so,
	// and the served-window probe — the next gated step — defers the run.
	wu, ferr := modelaffinity.AwaitUpstream(wctx, endpoint, seat, "/v1/models", start.Add(budget))
	if ferr != nil {
		if modelaffinity.IsLeaseRefusal(ferr) {
			return time.Since(start), joinAdmissionNotes(m.note, "warm-up held behind the GPU lease (nothing loaded onto the held card): "+ferr.Error()), false, false
		}
		return 0, joinAdmissionNotes(m.note, "warm-up could not build its request (proceeding; the seat may still be cold): "+ferr.Error()), false, false
	}
	req, rerr := http.NewRequestWithContext(wctx, http.MethodGet, wu, nil)
	if rerr != nil {
		return 0, joinAdmissionNotes(m.note, "warm-up request could not be built (proceeding; the seat may still be cold): "+rerr.Error()), false, false
	}
	// Measured only when the request goes out within one poll of the look it rests on: a call the lease fence held longer saw a
	// host and a /running list that are no longer the ones the load starts from.
	if coldStart && time.Since(start) < admissionPoll {
		meas.begin(seat, m.canonical(), res0.others)
	}
	resp, derr := warmClient.Do(req)
	if derr != nil {
		spent := time.Since(start)
		if wctx.Err() != nil && ctx.Err() == nil {
			return spent, joinAdmissionNotes(m.note, fmt.Sprintf("cold load exceeded the admission budget after %.0fs (proceeding into the wall)", spent.Seconds())), true, false
		}
		return spent, joinAdmissionNotes(m.note, "warm request failed (proceeding): "+derr.Error()), true, false
	}
	// The answer's own words tell a busy seat from a dead one (warmStartFailed):
	// keep the start of the body, and drain the rest for connection reuse.
	body, _ := io.ReadAll(io.LimitReader(resp.Body, warmBodyMax))
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
	resp.Body.Close()
	// The swap answered. A 200 IS the confirmation: llama-swap proxies only
	// after the upstream's health check passed. /running is read once more
	// for the note, but a seat listed under another id — the seat name is an
	// ALIAS on the reference boxes (`agent-pool` → `qwen3.8-27b-vllm`), and
	// /running carries the real id — is loaded all the same (0.115.17; the
	// 0.115.15 acceptance run reported "never listed" on a 187 s cold load
	// that had plainly succeeded).
	if resp.StatusCode == http.StatusOK {
		res, rerr := look()
		if rerr == nil {
			meas.saw(res)
		}
		if rerr == nil && res.ready {
			return time.Since(start), joinAdmissionNotes(m.note, fmt.Sprintf("cold load %.0fs outside the wall", time.Since(start).Seconds())), true, true
		}
		return time.Since(start), joinAdmissionNotes(m.note, fmt.Sprintf("cold load %.0fs outside the wall (passthrough answered 200; /running lists the seat under another id)", time.Since(start).Seconds())), true, true
	}
	// A non-200 passthrough answer (404: llama-swap does not know the name)
	// confirms nothing; two polls one interval apart, then say so and go. The last
	// read is kept: it is what a 5xx is judged against.
	var last residency
	var lastErr error
	for i := 0; i < 2; i++ {
		res, rerr := look()
		if rerr == nil {
			meas.saw(res)
		}
		if rerr == nil && res.ready {
			return time.Since(start), joinAdmissionNotes(m.note, fmt.Sprintf("cold load %.0fs outside the wall", time.Since(start).Seconds())), true, true
		}
		last, lastErr = res, rerr
		// The second poll waits one interval, but only inside what is left of
		// the budget — the confirmation must not outspend the gate it serves.
		if i == 0 && time.Since(start)+admissionPoll <= budget {
			if serr := seatwait.Sleep(ctx, admissionPoll); serr != nil {
				return time.Since(start), joinAdmissionNotes(m.note, serr.Error()), true, false
			}
		} else if i == 0 {
			break
		}
	}
	// Nothing was loaded: an answer that is not 200 and a seat that never reads
	// ready is not a warm-up that happened, and reporting it as one (attempted)
	// told the coherence probe and the cold-load bookkeeping that a load had run
	// for this contract — recording a cold load of a few seconds against the seat.
	note := fmt.Sprintf("warm request answered HTTP %d after %.0fs but /running never listed %s ready", resp.StatusCode, time.Since(start).Seconds(), seat)
	if st != nil && resp.StatusCode >= 500 {
		// A server error and a seat that never came up is a seat whose process did
		// not start (a vLLM engine that exits at start is llama-swap's 500 "upstream
		// command exited prematurely") — but only when nothing says otherwise: a busy
		// answer, a row that reads starting, another model mid-swap and an unreadable
		// /running are all a place in line (warmStartFailed). The caller decides
		// what to do with the evidence.
		if failed, why := warmStartFailed(resp.StatusCode, string(body), last, lastErr); failed {
			st.Refused = resp.StatusCode
			note += ": the seat's process did not start"
		} else {
			note += " (proceeding: " + why + ")"
		}
	} else {
		note += " (proceeding)"
	}
	return time.Since(start), joinAdmissionNotes(m.note, note), false, false
}

// logSeatDown says, once per run, what the run's seat did to it: a recovery leaves
// no other trace than two wire numbers, and a seat that could not be read from here
// silently got no seat-down handling at all.
func logSeatDown(seat string, recoveries int, live *agent.Monitor) {
	if live == nil {
		return
	}
	if recoveries > 0 || live.SeatDownTotal() > 0 {
		log.Printf("agent task: seat %s went down under the run: %d recovery(ies), %.0fs waited for the seat", seat, recoveries, live.SeatDownTotal().Seconds())
	}
	if n, err := live.SeatReadFailures(); n > 0 {
		log.Printf("agent task: seat %s could not be read %d time(s) while the run judged a failure (last: %v): a dead seat would have read as an ordinary error", seat, n, err)
	}
}

// timedTheSeatsOwnRates reports whether what a run measured — its decode rate and
// its prefill samples — is the seat's own. It is not when the run's requests spent
// time queued behind siblings in the busy hold (ADR 0061), or when the run waited
// out a seat going down (ADR 0066): the re-issued call is the request that waits
// out llama-swap's load, and a call made just before an outage may already have
// been running on a degrading engine. The cold load is measured apart and kept.
func timedTheSeatsOwnRates(contended bool, seatRecoveries int, waitedOnDownSeat time.Duration) bool {
	return !contended && seatRecoveries == 0 && waitedOnDownSeat <= 0
}

// warmClient carries no timeout of its own: warmSeat bounds the request by
// context, and a cold vLLM load is minutes, not the seconds a transport
// timeout is sized for.
var warmClient = &http.Client{}

// awaitSeatAdmission polls llama-swap's GET /running until `seat` is ready,
// or nothing on the endpoint is mid-swap (an absent seat then loads on
// demand — the normal cold path, charged to the wall as today), or the
// budget is spent. Any non-"ready" state counts as busy: llama-swap's
// vocabulary is stopped|starting|ready|stopping|shutdown and a row in any of
// the transitional ones means the GPU is being re-arranged. A probe failure
// proceeds (fail-open, logged): the loop's first chat call surfaces the real
// transport error with far more detail.
func awaitSeatAdmission(ctx context.Context, endpoint, seat string, budget time.Duration) (time.Duration, string) {
	waited, note, _, _, _ := awaitSeatAdmissionLoad(ctx, endpoint, seat, budget)
	return waited, note
}

// awaitSeatAdmissionLoad is awaitSeatAdmission that also says what the poll saw
// of THIS seat's own load (ADR 0066, register C-66): loadSeen is when a poll first
// found the seat's own row `starting` (zero = never), and ready is whether it
// returned because the seat's own row read ready. A run that waited out a load
// here — someone else's request started it — measured part of that load, and the
// caller records it from loadSeen; before, the wait was admission time and
// nothing else, so a seat that other requests always loaded first never fed the
// store's cold-load figure at all.
//
// absent is whether the last reading ESTABLISHED that the seat has no row in
// /running under any of its names: /running listed nothing, or it listed other
// models and the seat's name resolved against the roster and still matched none.
// It is false whenever that could not be told (no reading taken, a probe that
// failed, an alias the roster would not resolve), and false for a seat whose row
// is there in any state. A door that refuses a load it would START asks absent,
// never !ready: "not seen ready" is also what a loaded seat listed under its
// canonical id read as, and the host-RAM gate then judged a loaded seat's whole
// footprint a second time, against a commit charge that already held it.
func awaitSeatAdmissionLoad(ctx context.Context, endpoint, seat string, budget time.Duration) (waited time.Duration, note string, loadSeen time.Time, ready, absent bool) {
	if budget <= 0 || strings.TrimSpace(endpoint) == "" {
		return 0, "", time.Time{}, false, false
	}
	sc, err := swapclient.New(endpoint, admissionPoll)
	if err != nil {
		return 0, "no swap client (proceeding): " + err.Error(), time.Time{}, false, false
	}
	// The seat's own /running row may be listed under the CANONICAL id while the
	// contract names an alias; seatMatcher resolves that, lazily.
	m := newSeatMatcher(endpoint, seat)
	// waited counts the SLEEPS and the FAILED alias-resolution round-trips, never
	// the /running probe itself nor a resolution that answered: an immediate
	// admission reports zero, which is what "nothing was swapping" must read as on
	// the wire. A failed resolution is charged because a roster that TIMES OUT
	// (3 s, admissionPoll) on every poll would otherwise let this loop run twice
	// its budget in wall-clock time while reporting the budget exactly (reviewer
	// finding on the S-08 retry).
	for {
		rows, rerr := sc.Running(ctx)
		if rerr != nil {
			return waited, "running probe failed (proceeding): " + rerr.Error(), loadSeen, false, false
		}
		mine, listed, busy := false, false, ""
		seeStarting := func() {
			for _, r := range rows {
				if m.matches(r.ID) && r.State == "starting" && loadSeen.IsZero() {
					loadSeen = time.Now() // this seat's own load, first sighting
				}
			}
		}
		scan := func() {
			for _, r := range rows {
				if m.matches(r.ID) {
					listed = true
					if r.State == "ready" {
						mine = true
					}
				}
			}
		}
		for _, r := range rows {
			if r.State != "ready" {
				busy = r.ID + ":" + r.State
			}
		}
		scan()
		seeStarting()
		// Resolve the alias whenever the seat's own row was not found under its
		// bound name and /running lists anything at all: any row there may be this
		// seat under its canonical id. Two verdicts turn on it. With another model
		// mid-swap, a READY alias-bound seat used to wait the whole budget for a swap
		// it had no stake in (register S-08). With nothing mid-swap it was admitted
		// at once but reported not ready, and the cold-load host-RAM gate refused a
		// seat that was already loaded (79 of the 345 such refusals of 2026-11-19..21
		// on the reference box fell inside a window its serving log shows it ready).
		// An empty /running needs no roster: no name could match a row.
		if !listed && len(rows) > 0 {
			resolveStart := time.Now()
			resolved := m.resolve(ctx)
			if !resolved && m.note != "" {
				// A FAILED resolution is charged (a roster that times out costs
				// admissionPoll per poll); a successful one is part of an
				// immediate admission and stays at the zero the wire promises.
				waited += time.Since(resolveStart)
			}
			if resolved {
				scan()
				seeStarting() // the seat listed under its canonical id, now that the alias resolves
			}
		}
		// No row under any name, and that is known: nothing was listed, or the
		// roster answered (whether or not it taught a second name).
		gone := !listed && (len(rows) == 0 || m.resolved)
		// The seat this contract needs is up: another model's swap is not this
		// contract's business, and waiting it out is wall spent on somebody
		// else's load. Every exit below carries the matcher's note, so an alias
		// probe that failed is reported whatever verdict this poll reaches.
		if mine || busy == "" {
			return waited, m.note, loadSeen, mine, gone
		}
		if waited+admissionPoll > budget {
			return waited, joinAdmissionNotes(m.note, "budget spent while "+busy+" (proceeding into the wall)"), loadSeen, false, gone
		}
		if serr := seatwait.Sleep(ctx, admissionPoll); serr != nil {
			return waited, joinAdmissionNotes(m.note, serr.Error()), loadSeen, false, gone
		}
		waited += admissionPoll
	}
}

// contendedReason renders the "seat contended:" defer reason when the
// contract's seatwait budget saw at least one busy answer. The prefix is the
// ledger/audit grep key; the fix it points at is CAPACITY (llama-swap
// concurrencyLimit / --parallel), never a box.
//
// The wording follows the STATUS (ADR 0066). Only a 429 is contention — llama-
// swap's concurrency limit: peers hold the seat's slots. A 5xx is llama-swap
// failing to serve the seat (a start that failed, a health check that timed out,
// an engine that died); telling the operator to "raise concurrencyLimit" for it
// sent the 2026-09-29 outage's readers to the wrong knob for 23 minutes. It
// keeps its own prefix, "seat not serving:", so the ledger grep for contention
// no longer counts a dead seat.
func contendedReason(seat string, b *seatwait.Budget) (string, bool) {
	if b == nil || b.LastStatus() == 0 {
		return "", false
	}
	if b.LastStatus() != http.StatusTooManyRequests {
		return fmt.Sprintf(core.SeatNotServingReason+"llama-swap answered HTTP %d for %s on %d attempt(s), waited %.0fs in total (its engine was starting, had crashed or failed its health check — this is not contention: raising concurrencyLimit will not help)",
			b.LastStatus(), seat, b.Attempts(), b.Spent().Seconds()), true
	}
	return fmt.Sprintf("seat contended: %s answered HTTP %d on %d attempt(s), waited %.0fs in total (peers hold its slots — raise concurrencyLimit or retry)",
		seat, b.LastStatus(), b.Attempts(), b.Spent().Seconds()), true
}

// genErrIsTransport reports whether a Generate error means the SEAT COULD NOT
// BE REACHED (or was never what answered), as opposed to reached-and-unusable.
// What qualifies:
//
//   - the transport's own *url.Error / net.Error — dial refused, TLS, a reset
//     before the response headers;
//   - a 5xx — a server saying it is in trouble;
//   - a 429 / 503 "process is not ready" / 500 src=llama-swap — llama-swap
//     saying PEERS HOLD THE SEAT (verified against its scheduler source
//     2026-09-02: 429 = reserved requests ≥ concurrencyLimit; swaps queue
//     silently; a health-check timeout is a 500 from llama-swap itself). By
//     the time one reaches here, seatwait has already waited its budget on the
//     same seat, so the honest reading is "not reachable IN TIME" — transport;
//   - a *llamaclient.BodyError — a 200 whose body could not be read or parsed.
//     A non-JSON body from something claiming to be llama-server means SOMETHING
//     ELSE ANSWERED (a proxy, a captive portal), and a body that stops mid-read
//     is a connection that died AFTER Do() succeeded, so no *url.Error and no
//     net.Error is in the chain to catch it. Both were previously filed as "an
//     unparseable body is a protocol mismatch" and came back as abstentions at
//     exit 0 — the fleet-side silent failure this classifier exists to prevent.
//
// Everything else is deliberately NOT transport, because the SEAT answered: a
// non-429 4xx is it refusing THIS request (context length exceeded, an
// uncompilable grammar — fix the contract, not the box), and a 200 with zero
// choices is a model that produced nothing.
//
// A CANCELLATION is not transport either. It arrives wrapped in a *url.Error
// like any dial failure, but nothing on this box failed — the caller went away
// — and the caller (runAgentTask) has its own arm for it.
// seatBusyExhausted reports a 429 that came back AFTER the contract's
// busy-seat budget (seatwait) was spent: the seat is alive but not reachable
// for this contract any more, and no further re-pack attempt can change that.
// Until 0.130.x the wall cut this wait and the contention arm filed it; under
// liveness (0.131.0) the budget decides, and the 429 is the LAST attempt by
// construction so the verdict stays the transport one.
func seatBusyExhausted(err error) bool {
	var se *llamaclient.StatusError
	return errors.As(err, &se) && se.StatusCode == http.StatusTooManyRequests
}

func genErrIsTransport(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) {
		return false
	}
	var se *llamaclient.StatusError
	if errors.As(err, &se) {
		return se.StatusCode >= 500 || se.StatusCode == http.StatusTooManyRequests
	}
	var be *llamaclient.BodyError
	if errors.As(err, &be) {
		return true
	}
	// Defense for any path that surfaces a decode/read failure unwrapped: the
	// two shapes a broken body produces, recognized on their own.
	var syn *json.SyntaxError
	if errors.As(err, &syn) || errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	var uerr *url.Error
	if errors.As(err, &uerr) {
		return true
	}
	var nerr net.Error
	return errors.As(err, &nerr)
}

// selfCutoff reports whether err is a re-pack attempt's OWN per-attempt bound
// (repackAttemptDeadline, register D-108) cutting the request short — never
// evidence the seat is unreachable, the same distinction genErrIsTransport
// already draws for a canceled parent (PR #366 correctness review, S-22/W-16
// carried one arm further): a client.Timeout firing on a request THIS BOX
// deliberately narrowed looks identical, on the wire, to a real ctx deadline
// firing — both surface as a *url.Error whose Timeout() is true, or wrap
// context.DeadlineExceeded — while a dial-refused or connection-reset error
// has NEITHER shape. A TIMEOUT is always "we gave up waiting" (our own
// patience, a budget decision), never direct proof the box is broken; only a
// definitive refusal (a 5xx, a reset, a dial failure) is that.
func selfCutoff(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var uerr *url.Error
	if errors.As(err, &uerr) {
		return uerr.Timeout()
	}
	return false
}

// repackCutoffErr marks a re-pack error whose decisive (LAST-run) attempt was
// ended by the re-pack's own per-attempt bound rather than by the seat or a
// canceled caller (register D-108, PR #366 correctness review). Filing this
// as infrastructure — "the seat could not be reached" — recreates, one arm
// over, the exact defect this PR already fixes for a canceled parent context
// (S-22/W-16): the box did nothing wrong, this box's own narrowed clock ran
// out. The caller reads it with errors.As and defers budget.
type repackCutoffErr struct {
	msg string
	raw error
}

func (c *repackCutoffErr) Error() string { return c.msg }
func (c *repackCutoffErr) Unwrap() error { return c.raw }

// asRepackCutoff reports whether err (or anything it wraps) is a
// *repackCutoffErr, and returns it.
func asRepackCutoff(err error) (*repackCutoffErr, bool) {
	var c *repackCutoffErr
	ok := errors.As(err, &c)
	return c, ok
}

// groundedContract reports whether the contract carries context documents — the
// shape whose answer lives in the attached file rather than in tool calls.
func groundedContract(c core.AgentContract) bool {
	for _, d := range c.Context {
		if len(d.Text) > 0 {
			return true
		}
	}
	return false
}

// setupActionsFor is the replay list a run on THIS box gets: the node's seeded
// context reads first (agent_seed_context_reads — one read_file per context
// doc, the names the node itself materializes), then the contract's own
// setup_actions, the whole list clamped to core.AgentSetupActionsMax — the
// "up to eight" every door documents is a property of the RUN, not of each
// source (review finding 2026-09-07: seed 8 + contract 8 was a silent 16).
// Seeded reads come first so a contract's own actions see the documents
// already in the transcript; past the cap the contract's tail is dropped (the
// trace shows exactly what replayed). nil when neither applies, which the loop treats as
// "no replay" — byte-identical to the pre-key loop.
func setupActionsFor(cfg config.Config, contract core.AgentContract) []core.AgentSetupAction {
	var out []core.AgentSetupAction
	if cfg.AgentSeedContextReads {
		out = append(out, core.SeedContextReads(contract.Context)...)
	}
	out = append(out, contract.SetupActions...)
	if len(out) > core.AgentSetupActionsMax {
		out = out[:core.AgentSetupActionsMax]
	}
	return out
}

// thinkingFor resolves the planner think-block policy for one run: the
// contract's own `thinking` wins, then this box's `agent_thinking`, then auto.
// Both values were validated at their doors (contract decode, config load),
// so the string is passed through; agent.Build re-parses and refuses by name.
func thinkingFor(cfg config.Config, contract core.AgentContract) string {
	if t := strings.TrimSpace(contract.Thinking); t != "" {
		return t
	}
	return strings.TrimSpace(cfg.AgentThinking)
}

// CallsFromLoop projects the loop's per-completion records onto the wire
// (core.AgentCallRecord). nil in, nil out.
func CallsFromLoop(calls []agent.CallRecord) []core.AgentCallRecord {
	if len(calls) == 0 {
		return nil
	}
	out := make([]core.AgentCallRecord, 0, len(calls))
	for _, c := range calls {
		out = append(out, core.AgentCallRecord{
			Step: c.Step, MaxTokens: c.MaxTokens, FinishReason: c.FinishReason,
			CompletionTokens: c.CompletionTokens, ReasoningTokens: c.ReasoningTokens,
			ContentChars: c.ContentChars, ReasoningChars: c.ReasoningChars,
			ToolCalls: c.ToolCalls, ThinkingOff: c.ThinkingOff, ReasoningKey: c.ReasoningKey,
			ForcedFinal: c.ForcedFinal, Ms: c.Ms, Sampling: c.Sampling,
		})
	}
	return out
}

// rateCalls projects the loop's call records onto what seatrate.Rate reads.
func rateCalls(calls []agent.CallRecord) []seatrate.Call {
	out := make([]seatrate.Call, 0, len(calls))
	for _, c := range calls {
		out = append(out, seatrate.Call{CompletionTokens: c.CompletionTokens, Ms: c.Ms})
	}
	return out
}

// seatRates opens the per-seat rate store under the machine-wide state root
// (the GPU-lease root: machine-local by design — a seat's rate is a fact about
// this box's cards). Unresolvable root or a corrupt file = an empty store that
// cannot save, logged once here, never a failed run.
func (p *Pipeline) seatRates() *seatrate.Store {
	root, err := gpulease.ResolveStateRoot(p.cfg.StateDir)
	if err != nil {
		log.Printf("agent task: seat-rates store unavailable: %v", err)
		p.seatRatesPath = ""
		return &seatrate.Store{}
	}
	p.seatRatesPath = seatrate.Path(root)
	s, lerr := seatrate.Load(p.seatRatesPath)
	if lerr != nil {
		log.Printf("agent task: %v", lerr)
	}
	return s
}

// finalBudgetsFor is the contract's final-answer budget on this box and the
// re-pack term that rides with it. ONE rule, read by the wall estimate, the
// final-budget fit (D-95) and the list-cap re-issue's min_turn floor, so those
// three can never size the same run from three different numbers.
//
// The loop opens the final-budget turn only on the LAST of ≥ 2 steps (loop.go:
// maxSteps >= 2 && step == maxSteps-1); a one-step contract's single completion
// runs at the plain step budget. A contract with an output_schema may pay one
// more completion for the structured re-pack when the final answer is prose
// (register D-46 follow-up: a 285 s re-pack on the 27B sat outside every floor
// and estimate) — charged at the final budget as an upper bound, which a seat
// answering in the object shape never pays.
func finalBudgetsFor(cfg config.Config, contract core.AgentContract) (final, repack int) {
	// ONE copy of the rule (seatrate.FinalBudgets, register D-116): the
	// DELEGATOR now sizes its poll clock from the same function, against what
	// this node advertises on health, so the two can never disagree about what
	// the final answer and its re-pack cost.
	return seatrate.FinalBudgets(cfg.AgentMaxTokens, contract.MaxSteps, len(contract.OutputSchema) > 0)
}

// autoWallFor sizes the wall of a timeout_auto contract on this seat (register
// D-03): the seat-rate estimate — cold load, think block, tool steps, final
// answer and re-pack at the seat's remembered rate — clamped to the wire bounds
// [AgentTimeoutSecDefault, AgentTimeoutSecCap]. The cold load stays inside the
// number although the warm-up runs it outside the wall (D-64): a wall is a
// ceiling, not a spend, and the over-provision is at most the admission
// budget's worth. Returns 0 when the seat has no rate yet — the caller keeps
// the wire default — and always a note naming the arithmetic or its absence.
func AutoWallFor(cfg config.Config, contract core.AgentContract, seat string, known seatrate.Seat) (int, string) {
	wall, est := seatrate.AutoWallFor(SeatPolicyFor(cfg, seat, known), contract)
	if wall <= 0 {
		return 0, fmt.Sprintf("auto wall for %s: no rate yet, running at the wire default %d s (%s)", seat, core.AgentTimeoutSecDefault, est.Note)
	}
	return wall, fmt.Sprintf("auto wall for %s: %d s (estimate %d s, bounds %d..%d)", seat, wall, est.TotalSec, core.AgentTimeoutSecDefault, core.AgentTimeoutSecCap)
}

// SeatPolicyFor is THIS box's seat policy for the agent seat: the loop's step
// budget and thinking policy from config, the measured rate from the
// machine-local seat-rates store (else the configured agent_seat_tok_s).
// Exported beside AutoWallFor so the delegator's anti-drift test can size the
// same contract on the node's arithmetic and on its own (register D-116).
//
// Known gap (register C-56): the configured agent_seat_tok_s is the AGENT seat's
// rate, but the case below applies it to any seat the store has no entry for,
// including a placed or overridden one this node runs. The agent_run door's own
// sizing (Pipeline.SizeRun) withholds it from every other seat; the node's callers
// do not. Fix that here before the node refuses a wall on its estimate.
func SeatPolicyFor(cfg config.Config, seat string, known seatrate.Seat) seatrate.SeatPolicy {
	p := seatrate.SeatPolicy{Seat: seat, StepTokens: cfg.AgentMaxTokens, Thinking: cfg.AgentThinking, ColdLoadSec: known.ColdLoadSec}
	switch {
	case known.TokS > 0:
		p.TokS, p.RateSamples, p.RateSource = known.TokS, known.Samples, "store"
	case cfg.AgentSeatTokS > 0:
		p.TokS, p.RateSource = cfg.AgentSeatTokS, "config agent_seat_tok_s"
	}
	return p
}

// wallEstimateFor sizes one contract on one seat (register D-03): the seat's
// remembered rate (else the box's agent_seat_tok_s), the slower of the
// remembered and the just-observed cold load, the loop's step and final
// budgets, and whether the run thinks (one starved think block is what `auto`
// cost on both fleet seats, 2026-09-10).
func wallEstimateFor(cfg config.Config, contract core.AgentContract, seat string, known seatrate.Seat, coldLoadSec float64, timeoutSec int) seatrate.Estimate {
	in := seatrate.InputFor(SeatPolicyFor(cfg, seat, known), contract)
	in.TimeoutSec = timeoutSec
	if coldLoadSec > in.ColdLoadSec {
		in.ColdLoadSec = coldLoadSec
	}
	return seatrate.Compute(in)
}

// TraceFromEffects projects the loop's effect ledger onto the wire trace
// (core.AgentTraceStep): the per-call facts the corpus keeps, without the
// result bytes. nil in, nil out — a run with no tool calls carries no trace.
func TraceFromEffects(effects []agent.EffectRecord) []core.AgentTraceStep {
	if len(effects) == 0 {
		return nil
	}
	out := make([]core.AgentTraceStep, 0, len(effects))
	for _, e := range effects {
		s := core.AgentTraceStep{Step: e.Step, Tool: e.Tool, Status: string(e.Status), ObsChars: e.ObsChars, Rule: e.Rule, Setup: e.Setup}
		if e.Status != agent.EffectCommitted && e.Note != "" {
			// the loop's Note is the (bounded) text the model saw for a
			// non-committed call — clipped again here so the corpus row
			// carries a line, never a page
			n := strings.TrimSpace(strings.ReplaceAll(e.Note, "\n", " "))
			if len(n) > core.AgentTraceNoteMax {
				n = n[:core.AgentTraceNoteMax]
			}
			s.Note = n
		}
		out = append(out, s)
	}
	return out
}
