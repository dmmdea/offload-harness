package agent

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// dispatchOrThrottle is the circuit breaker: it refuses to EXECUTE a tool call
// that is either an exact repeat (same name + identical args, seen before) or
// that would exceed the same-tool-name cap (weaker models re-issuing a
// slightly reworded call, e.g. a rephrased search query, instead of
// progressing). A refusal is fed back as a normal (is_error) tool result. On
// breaching the name cap the tool is also added to disabledTools, which Run
// strips from the spec list on every later Chat call — the structural
// enforcement a weak model cannot talk its way around by ignoring the
// message. maxSameTool<=0 disables the name-cap (exact-repeat refusal still
// applies, but never disables the tool outright).
//
// reads is the read_file ledger (D-103, readbudget.go): a NEW page of a file the
// run has already read is not counted against the name cap before it runs, and is
// counted after it when it gave nothing new (pageGaveNothing); once the run's
// read_file results have filled the character budget the next call is refused and
// the tool withdrawn, by the same disabledTools mechanism. nil = no budget:
// read_file counts like any tool.
//
// firstCallID/pinned are the H8-ramp state: the first execution of each exact
// (name,args) pair records its call id; a later exact-repeat refusal proves
// the model WANTED that result back, so the original id is pinned and the
// lossy compaction rungs stop touching it — content the model re-reads stops
// being compacted. When the original result NO LONGER EXISTS as raw content
// (already compacted to a marker, or its unit dropped), a refusal would point
// the model at destroyed bytes with no recovery path — so the call is
// re-executed ONCE per pair (reExecuted bounds it) and the FRESH result is
// pinned instead; msgs is the live transcript that check reads.
func (l *Loop) dispatchOrThrottle(ctx context.Context, bs *budgetState, lastPrompt int, call ToolCall, msgs []Msg, exactCalls, sameNameCalls map[string]int, disabledTools map[string]bool, firstCallID map[string]string, pinned map[string]bool, reExecuted map[string]bool, reads *readLedger) (string, bool, EffectStatus, *RootGoneError) {
	if disabledTools[call.Name] {
		return fmt.Sprintf("NOT executed: %s has been disabled for the rest of this task (too many repeated calls). It is no longer offered — use a different tool or your existing results to continue.", call.Name), true, EffectNone, nil
	}
	// Unattended park (WithParkHighRisk): the model's own security_risk on an
	// effectful tool defers the call to review — an explicit high, or a
	// present-but-unrecognized value (fail closed; see riskParks). Checked
	// BEFORE the counters on purpose (review findings #4/#5, 2026-08-10):
	// parked calls must not consume the same-name budget — three parked
	// high-risk attempts would otherwise DISABLE the tool for legitimate
	// low-risk use, and the disable message ("use what you already have")
	// would lie, since nothing executed. Repeats simply re-park with the same
	// honest message; maxSteps bounds a fixated model. isErr=false per the
	// refusal convention: the park is policy, not a tool failure.
	if l.parkHighRisk {
		if risk := securityRisk(call.Args); riskParks(risk) {
			if t, ok := l.tools[call.Name]; ok && t.ParkOnHighRisk {
				if l.parkRecord != nil {
					l.parkRecord(call.Name, call.Args, risk)
				}
				return fmt.Sprintf("PARKED for operator review: you flagged this %s call security_risk=%s, and this is an unattended run. It was NOT executed. If the task can proceed without it, continue; otherwise finish and report what remains.", call.Name, risk), false, EffectNone, nil
			}
		}
	}
	key := call.Name + "\x00" + call.Args
	exactCalls[key]++
	reads.sawCall(call.Name)
	// A NEW page of a file this run has already read is paging, which the read
	// budget meters in characters (D-103); it is not charged to the name cap
	// before it runs. Every other call is: the first read of a path, an exact
	// repeat, a read that failed, a call whose path cannot be read. A page that
	// then gives the model nothing new is charged once it has run (below).
	page := reads.isNewPage(call, exactCalls[key])
	if !page {
		sameNameCalls[call.Name]++
	}

	// The name-cap MUST be checked before the exact-repeat check: a model stuck
	// retrying the IDENTICAL call (the observed real-world failure) increments
	// exactCalls[key] every time, so if exact-repeat were checked first it would
	// keep matching forever and this branch — the one that actually disables the
	// tool — would never be reached.
	if l.maxSameTool > 0 && sameNameCalls[call.Name] > l.maxSameTool {
		disabledTools[call.Name] = true
		n := sameNameCalls[call.Name]
		if calls := reads.callCount(call.Name); calls > 0 {
			n = calls // paged read_file calls are not in the capped count; say how many calls there really were
		}
		return fmt.Sprintf("NOT executed: %s has now been called %d times in this task — that is enough, and it is now DISABLED for the rest of this task. Proceed with the remaining steps using what you already have; %s is no longer available.", call.Name, n, call.Name), true, EffectNone, nil
	}
	// The read budget is checked where the name cap is, before the exact-repeat
	// check, for the same reason: a model repeating a call after the budget ran
	// out must reach the withdrawal, not be refused as a repeat for ever.
	if why := reads.spent(call.Name); why != "" {
		disabledTools[call.Name] = true
		return why, true, EffectNone, nil
	}
	if exactCalls[key] > 1 {
		id := firstCallID[key]
		if id != "" {
			pinned[id] = true // the model asked for this result again — stop compacting it
		}
		// Recovery path: if the original result is gone (compacted to a marker
		// or its unit dropped), "use the result you already have" would be a
		// lie with no way out. Re-execute ONCE per pair and pin the fresh
		// result; every later repeat is refused as usual.
		if id != "" && !reExecuted[key] && (resultDestroyed(msgs, id) || (l.reducer != nil && resultIsReceipt(msgs, id))) {
			reExecuted[key] = true
			pinned[call.ID] = true
			tw := l.kvToolWaitBegin(ctx, bs, call, lastPrompt)
			out, isErr, eff, gone := l.dispatch(ctx, call)
			l.kvToolWaitEnd(ctx, bs, tw)
			return out, isErr, eff, gone
		}
		return fmt.Sprintf("NOT executed: you already called %s with these exact same arguments earlier in this task and you already have that result. Do NOT repeat this call — use the result you already have and move on to the NEXT step of the task.", call.Name), true, EffectNone, nil
	}
	if _, seen := firstCallID[key]; !seen {
		firstCallID[key] = call.ID
	}
	tw := l.kvToolWaitBegin(ctx, bs, call, lastPrompt)
	out, isErr, eff, gone := l.dispatch(ctx, call)
	l.kvToolWaitEnd(ctx, bs, tw)
	if page && pageGaveNothing(out, isErr, eff) {
		// A page that failed, was refused as not performed, or began past the end
		// of the file is not progress, and it costs the read budget next to
		// nothing, so the cap counts it: a seat paging past the end of a file
		// spends the cap as it always did. Charged after the run, so the call that
		// crosses the line completes, as it does under the budget.
		sameNameCalls[call.Name]++
	}
	return out, isErr, eff, gone
}

// resultDestroyed reports whether the tool result for callID no longer exists
// as raw content in the transcript: its message was dropped by the drop rung,
// or its body is now a compaction artifact (marker/skeleton/dedupe reference).
func resultDestroyed(msgs []Msg, callID string) bool {
	for _, m := range msgs {
		if m.Role == "tool" && m.ToolCallID == callID {
			return IsCompactionArtifact(m.Content)
		}
	}
	return true // no trace of it left at all
}

// dispatch runs one tool call, returning (resultText, isError, effect, gone). An
// unknown tool or an Exec error becomes an is_error result the model can react
// to — the loop never panics on tool failure, and a failing tool does not end
// the run. The one exception is a tool that could not open the workspace root:
// its result is the same observation, and gone carries the *RootGoneError so the
// caller can end the run on it (register C-79) instead of letting the seat answer
// from nothing. gone is nil for every other outcome. The EffectStatus is the
// honest execution accounting (effects.go): committed/failed ran to completion,
// unknown was started-then-abandoned, none never executed.
func (l *Loop) dispatch(ctx context.Context, call ToolCall) (string, bool, EffectStatus, *RootGoneError) {
	t, ok := l.tools[call.Name]
	if !ok {
		return fmt.Sprintf("error: unknown tool %q", call.Name), true, EffectNone, nil
	}
	budget := t.Timeout
	if budget <= 0 {
		budget = l.toolTimeout
	}
	// Liveness (0.131.0): a tool call is progress, and while it runs the stall
	// allowance is the tool's own cap (the select below) plus slack — an
	// uncapped tool (budget <= 0, capping explicitly disabled) gets an hour.
	toolCap := budget
	if toolCap <= 0 {
		toolCap = -1
	}
	l.toolPhase(toolCap)
	defer l.phase(PhaseDecoding, 0)
	if budget <= 0 {
		out, err := func() (out string, err error) {
			defer func() {
				if r := recover(); r != nil {
					err = fmt.Errorf("tool %s panicked: %v", call.Name, r)
				}
			}()
			return t.Exec(ctx, call.Args) // capping explicitly disabled
		}()
		if err != nil {
			if IsNotPerformed(err) { // refusal: model sees plain content, ledger sees none
				return err.Error(), false, EffectNone, nil
			}
			return fmt.Sprintf("error: %v", err), true, EffectFailed, RootGoneOf(err)
		}
		return out, false, EffectCommitted, nil
	}

	tctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()

	// THE CAP IS HARD, not merely cooperative. Cancelling a context does not
	// preempt anything: a tool that ignores ctx would block dispatch forever and
	// the deadline would be decoration. Selecting on the result lets the LOOP
	// proceed regardless of whether the tool honours cancellation.
	//
	// The trade-off is explicit: an uncooperative tool's goroutine outlives the
	// call and its result is discarded. Every tool in-tree threads ctx properly
	// (exec.CommandContext, http requests), so today that is theoretical — but
	// the media routes this unblocks are minutes-long subprocesses, and "the
	// agent hung" is a far worse failure than one leaked goroutine.
	type toolResult struct {
		out string
		err error
	}
	done := make(chan toolResult, 1) // buffered: a late finisher must never block
	go func() {
		var res toolResult
		defer func() {
			if r := recover(); r != nil {
				res = toolResult{err: fmt.Errorf("tool %s panicked: %v", call.Name, r)}
			}
			done <- res
		}()
		res.out, res.err = t.Exec(tctx, call.Args)
	}()

	select {
	case r := <-done:
		if r.err != nil {
			if IsNotPerformed(r.err) { // refusal: model sees plain content, ledger sees none
				return r.err.Error(), false, EffectNone, nil
			}
			return fmt.Sprintf("error: %v", r.err), true, EffectFailed, RootGoneOf(r.err)
		}
		return r.out, false, EffectCommitted, nil
	case <-tctx.Done():
		// Both abandonment paths are EffectUnknown: the goroutine was started
		// and may still be mutating the world when we stop waiting — the exact
		// case the effect ledger exists to keep distinguishable from "nothing
		// happened".
		//
		// Distinguish OUR cap from the run's own deadline. If the parent is also
		// done the whole run ended, and blaming the tool would be a lie.
		if ctx.Err() != nil {
			return fmt.Sprintf("error: run cancelled during %s: %v", call.Name, ctx.Err()), true, EffectUnknown, nil
		}
		return fmt.Sprintf("error: tool %s exceeded its %s budget and was cancelled; "+
			"try a narrower request, or a different tool", call.Name, budget), true, EffectUnknown, nil
	}
}

// WithToolTimeout overrides the per-tool-call cap (see defaultToolTimeout).
// A non-positive value DISABLES capping — only for tests that need to observe an
// unbounded tool.
func (l *Loop) WithToolTimeout(d time.Duration) *Loop { l.toolTimeout = d; return l }

// WithFinalBudgetFit installs the wall fit for the final answer's completion
// budget (register D-95). fn is called with the CONFIGURED budget
// (finalMaxTokens — its ceiling) and the wall that is left, and returns the
// budget to run at plus the one-line arithmetic to publish; returning the
// configured budget, or 0, leaves the run exactly as it was. Installed by the
// node, which is the only caller that knows the seat's measured rate.
func (l *Loop) WithFinalBudgetFit(fn func(configured int, remaining time.Duration) (int, string)) *Loop {
	l.finalFit = fn
	return l
}

// WithCutFinalReissue arms the list-cap re-issue of a final answer cut at the
// completion budget (register D-95): instruction is derived from the contract's
// output_schema and minTurn is what one more final turn costs on this seat. An
// empty instruction disarms it — a schemaless contract has no list to cap.
func (l *Loop) WithCutFinalReissue(instruction string, minTurn time.Duration) *Loop {
	l.listCap, l.listCapMinTurn = instruction, minTurn
	return l
}

// finalBudgetFor resolves the final answer's completion budget for THIS call:
// the ONE rule (finalMaxTokens), narrowed to what the remaining wall can decode
// when a fit is installed. The note is returned rather than stored, so a *Loop
// shared across --serve handlers stays free of per-run state.
func (l *Loop) finalBudgetFor(ctx context.Context) (int, string) {
	configured := finalMaxTokens(l.maxTokens)
	if l.finalFit == nil {
		return configured, ""
	}
	var remaining time.Duration
	if dl, ok := ctx.Deadline(); ok {
		remaining = time.Until(dl)
	}
	fit, note := l.finalFit(configured, remaining)
	if fit <= 0 || fit > configured {
		return configured, "" // the fit is a ceiling; a raise is never honoured
	}
	return fit, note
}

// wallHoldsOneMoreTurn reports whether the wall that is left can hold one more
// final turn on this seat. Unknown rate (no minTurn) or no deadline = true:
// fail open, the way every other sizing decision here does.
func (l *Loop) wallHoldsOneMoreTurn(ctx context.Context) bool {
	if l.listCapMinTurn <= 0 {
		return true
	}
	dl, ok := ctx.Deadline()
	if !ok {
		return true
	}
	return time.Until(dl) >= l.listCapMinTurn
}

// wallHoldsAnotherFinal reports whether the wall that is left can hold one more forced-final turn: the re-ask of a
// final step the seat answered with a tool call. It is wallHoldsOneMoreTurn with a second measure that does not depend
// on a rate being known. That gate fails open for a contract without an output_schema (the list-cap floor is installed
// only for one) and for a seat with no known rate, and a re-ask spent on a wall that cannot hold it ends in a deadline
// INSIDE the call: the run is an error with the offence lost, and the delegator, which re-places only the forced-final
// budget defer, never gives the contract another seat. The turn just made (last) is the measure of the next one, the same
// request with a quoted turn added, so the wall must hold the larger of the seat's floor and that wall plus a quarter for
// the added prefill. No deadline is no limit.
func (l *Loop) wallHoldsAnotherFinal(ctx context.Context, last time.Duration) bool {
	dl, hasWall := ctx.Deadline()
	if !hasWall {
		return true
	}
	need := l.listCapMinTurn
	if measured := last + last/4; measured > need {
		need = measured
	}
	return time.Until(dl) >= need
}

// persist best-effort records the run outcome to memory. Defer-not-crash: any
// error is swallowed — memory persistence must never fail an otherwise-complete
// run, and an empty output isn't worth storing.
func (l *Loop) persist(ctx context.Context, objective, output string) {
	if l.mem == nil || strings.TrimSpace(output) == "" {
		return
	}
	// Detached + bounded: the run is DONE, so persisting the outcome must not be
	// cancelled by the run ctx (e.g. Ctrl-C right at the finish) — otherwise the
	// write is dropped and Run-2 can't read Run-1.
	pctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()
	text := "Agent run — objective: " + clip(objective, 500) + "\nOutcome: " + clip(output, 1500)
	_, _ = l.mem.Persist(pctx, text, map[string]string{"kind": "run-outcome"})
}

// isContextOverflowErr reports whether a Chat error looks like the server
// rejecting the request for exceeding the context window. The concrete client
// surfaces a non-200 as `fmt.Errorf("chat %d: %s", status, body)` (client.go),
// so we key on: HTTP 400/413 status prefixes it emits, OR the word "context" /
// common overflow phrasings anywhere in the (lowercased) message. Deliberately
// broad but anchored — a false positive only costs one extra (harder-compacted)
// retry, never a wrong answer; a miss reverts to today's abort-on-error.
func isContextOverflowErr(err error) bool {
	if err == nil {
		return false
	}
	s := strings.ToLower(err.Error())
	if strings.Contains(s, "chat 400") || strings.Contains(s, "chat 413") {
		return true
	}
	return strings.Contains(s, "context") ||
		strings.Contains(s, "too long") ||
		strings.Contains(s, "too large") ||
		strings.Contains(s, "exceed")
}

// clip truncates to at most n bytes at a valid UTF-8 boundary (never splits a
// multibyte rune — objectives/outputs may contain em-dashes or accented text).
func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	cut := s[:n]
	for len(cut) > 0 && !utf8.ValidString(cut) {
		cut = cut[:len(cut)-1]
	}
	return cut + "…"
}

// StopToolCallCut (register D-114): the seat's tool-call ARGUMENT was cut by
// the completion budget twice — once at the step budget, once at the
// wall-fitted final budget the re-issue opened at. Terminal, with an empty
// Output and the arithmetic in StopNote; the node files it as a BUDGET defer,
// never infrastructure. Measured 2026-09-15 on the <node-a> 9B llama.cpp seat
// (step_tokens 1024, a ~3 KB single-call write): llama.cpp answered HTTP 500
// "Failed to parse tool call arguments as JSON … invalid string: missing
// closing quote" at column 2847 and the run was filed against the stack.
const StopToolCallCut = "tool_call_cut"

// isCutToolCallErr reports whether a Chat error is the ENGINE refusing a tool
// call whose JSON arguments the completion budget cut in half. Anchored on the
// tool-call parse failure, never on the status: a 500 on its own is an
// infrastructure defect and must keep reading as one (the CONTROL case in
// cut_toolcall_test.go). llama.cpp's text is nlohmann's, so the phrasings are
// pinned to what it and the OpenAI-compatible engines emit.
func isCutToolCallErr(err error) bool {
	if err == nil {
		return false
	}
	s := strings.ToLower(err.Error())
	if !strings.Contains(s, "tool call") && !strings.Contains(s, "tool_call") {
		return false
	}
	return strings.Contains(s, "failed to parse tool call arguments as json") ||
		strings.Contains(s, "missing closing quote") ||
		strings.Contains(s, "invalid string")
}

// cutArgSizeFromErr reads how far into the argument the engine got from its
// own parse error ("parse error at line 1, column 2847"). 0 when the text
// names no position — the note then says the size is unreported rather than
// printing a number nothing measured.
func cutArgSizeFromErr(err error) int {
	if err == nil {
		return 0
	}
	s := strings.ToLower(err.Error())
	for _, key := range []string{"column ", "position ", "offset "} {
		i := strings.Index(s, key)
		if i < 0 {
			continue
		}
		j := i + len(key)
		k := j
		for k < len(s) && s[k] >= '0' && s[k] <= '9' {
			k++
		}
		if k > j {
			if n, cerr := strconv.Atoi(s[j:k]); cerr == nil {
				return n
			}
		}
	}
	return 0
}

// cutToolCallInCompletion reports a completion that WAS returned but carries
// the same defect: a tool call cut at the completion budget, its arguments a
// JSON fragment. Returns the partial argument's size. An EMPTY argument is not
// a cut — that is how a no-argument tool call arrives on some engines, and
// treating it as one would re-issue every such step.
//
// The finish reason alone cannot say so. llama.cpp reports the cut as
// "length"; vLLM rewrites the reason to "tool_calls" whenever a tool call was
// streamed, cap or no cap (measured 2026-09-23: an offload_triage argument cut
// at 8,192 tokens arrived as "tool_calls", and the next request died on HTTP
// 400 "Unterminated string"). So an argument that does not parse is a cut when
// ANY of these holds:
//   - the completion was cut by the budget (cutByBudget: finish_reason
//     "length", or the server's completion count reached maxTokens);
//   - the JSON ends mid-value (unterminated), which only a cut produces.
//
// A complete-but-malformed argument below the cap is the seat's own mistake,
// not the budget: it is dispatched, the tool refuses it (decodeToolArgs), and
// the client's wire guard (wireToolArgs) keeps it from reaching the engine.
// Each argument is parsed at most once; one the client already proved valid
// on arrival (ToolCall.wireOK) is not parsed again.
func cutToolCallInCompletion(c Completion, maxTokens int) (int, bool) {
	atCap := cutByBudget(c, maxTokens)
	for _, tc := range c.Msg.ToolCalls {
		if tc.Args == tc.wireOK {
			continue
		}
		switch classifyToolArgs(tc.Args) {
		case argsUnterminated:
			return len(tc.Args), true
		case argsMalformed:
			if atCap {
				return len(tc.Args), true
			}
		}
	}
	return 0, false
}

// cutCallRecord is the corpus record of an attempt the ENGINE refused: no
// Completion came back, so only the budget it generated at, the wall it spent
// and the one tool call it was writing are known. FinishReason carries
// StopToolCallCut — the loop's classification of a 500, named as such rather
// than dressed as a finish reason the server reported.
func cutCallRecord(step, maxTokens int, took time.Duration) CallRecord {
	return CallRecord{Step: step, MaxTokens: maxTokens, FinishReason: StopToolCallCut, ToolCalls: 1, Ms: took.Milliseconds()}
}

// cutToolCallNote is the one-line evidence a StopToolCallCut run publishes:
// both budgets and how much of the argument the seat got out, so the reader
// can tell "ask for a smaller write" from "raise the step budget".
func cutToolCallNote(stepTokens, finalTokens, argChars int) string {
	size := "partial argument size unreported by the engine"
	if argChars > 0 {
		size = fmt.Sprintf("partial argument %d chars", argChars)
	}
	return fmt.Sprintf("tool-call argument cut at the completion budget twice (step %d tok, re-issued at %d tok; %s): "+
		"the seat cannot emit a tool call of this size in one call — ask for a smaller write, or raise the seat's step budget",
		stepTokens, finalTokens, size)
}

// ErrUnparsedToolCall: the server returned an assistant message with no parsed
// tool calls whose text still carries a tool-call block. The model DID call a
// tool; the server's tool-call parser did not recognise the format. Treating
// that text as a final answer is how a misconfigured seat "answers" every
// contract with garbage (<node-b> 27B, 2026-09-04: hermes parser on a Qwen3 XML
// template, 8/8 digests failed verification with findings about list_dir).
var ErrUnparsedToolCall = errors.New("unparsed tool call in assistant content")

// UnparsedToolCallMarker returns the tool-call syntax found in an assistant
// message's plain text, or "" when there is none. The forms are the ones the
// engines we run emit: the Qwen3/Hermes XML wrapper, the Qwen3-coder function
// tag, and the Llama-3 pythonic tag.
//
// Exported since register D-118: the admission-time coherence probe
// (pipeline.ProbeSeatCoherence) reads the SAME markers the loop does, so a seat
// whose parser is mismatched is caught before the wall starts rather than after
// it — one definition, never two that can drift.
func UnparsedToolCallMarker(content string) string {
	for _, m := range []string{"<tool_call>", "<function=", "<|python_tag|>"} {
		if strings.Contains(content, m) {
			return m
		}
	}
	return ""
}
