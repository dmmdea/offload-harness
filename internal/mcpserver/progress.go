// progress.go reports a delegation call's progress to the MCP client (ADR 0065).
//
// A delegation is silent for minutes. The MCP spec lets a server send
// `notifications/progress` for a request whose caller supplied a progress token
// (`_meta.progressToken`), and a client that resets its own timeout on progress
// keeps waiting instead of aborting the call. Whether the reference client honours
// that is UNVERIFIED — it is why the whole-call deadline is a hard limit that does
// not depend on it — so this is strictly opt-in and strictly additive: no token, no
// session, or no callback means nothing is sent and nothing changes.
//
// What is sent: an opening notification, one per subtask state change (started,
// finished and how), and a heartbeat every progressHeartbeat while nothing changes.
// `progress` is a running counter (the spec asks for a strictly increasing value,
// and a heartbeat has no new work to count); everything a reader needs is in the
// message.
//
// A call with no subtasks reuses the same reporter as a bare liveness signal
// (startHeartbeat, register C-89): offload_transcribe is one request to one upstream
// and is silent for as long as its audio takes. It gets the opening notification and
// the heartbeat, with a label in place of the subtask counts.

package mcpserver

import (
	"context"
	"fmt"
	"log"
	"sync"
	"sync/atomic"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/dmmdea/offload-harness/internal/delegate"
)

// progressHeartbeat is how often a delegation call that carries a progress token
// repeats itself while nothing changes (a var so tests compress it).
var progressHeartbeat = 30 * time.Second

const (
	// progressSendTimeout bounds one notification write: a client that stops
	// reading must not wedge the reporter, and through it the handler.
	progressSendTimeout = 5 * time.Second
	// progressStopWait bounds how long the handler waits for the reporter to wind
	// down before it returns its result.
	progressStopWait = 2 * time.Second
	// progressQueue is the event buffer between the engine's goroutines and the
	// reporter; an event that does not fit is dropped (the next heartbeat carries
	// the state).
	progressQueue = 64
)

// progressReporter sends one call's progress notifications.
type progressReporter struct {
	session  *mcp.ServerSession
	token    any
	total    int
	deadline time.Time
	begun    time.Time
	// label, when set, makes this a liveness reporter for a call with no subtasks
	// (startHeartbeat): the opening names the call and a heartbeat says how long it has
	// been running, where a delegation's counts subtasks done.
	label string

	events chan delegate.ProgressEvent
	quit   chan struct{}
	done   chan struct{}
	cancel context.CancelFunc
	closed atomic.Bool
	warn   sync.Once

	// refused is how many of total subtasks intake refused before anything ran (register
	// D-111): they are done from the start, and the opening says so.
	refused int

	// seq and lastDone belong to the run loop alone.
	seq      float64
	lastDone int
}

// startProgress begins reporting a delegation call's progress. It returns the
// callback the caller hands the engine as RunOptions.OnProgress, and the function
// that ends the reporter (always safe to call, and to defer). The callback is
// returned rather than stored into a shared options value so the call that uses it
// keeps one RunOptions literal, where the rescue-wiring lint can read the rest of
// it. total is how many subtasks the call owes; deadline is the call's deadline
// (zero = none).
//
// It does nothing — the callback is nil and stop is a no-op — unless the request
// carried a progress token and has a live session: the spec forbids progress for a
// request that did not ask for it, and a unit test's bare request has no session
// at all.
func (s *Server) startProgress(ctx context.Context, req *mcp.CallToolRequest, total int, deadline time.Time) (onProgress func(delegate.ProgressEvent), stop func()) {
	return s.startBatchProgress(ctx, req, delegate.PreparedBatch{Total: total}, deadline)
}

// startBatchProgress is startProgress for a call whose subtasks went through per-subtask
// intake (register D-111). The engine is handed only the subtasks that passed, so its events
// number them among those: the reporter speaks in the caller's numbers instead (the total is
// the subtasks SENT, an event's index is the subtask's input position, which is where its
// result sits in the answer), and the subtasks intake refused count as done from the start,
// so "N of M done" can reach the M results the call returns. A call with nothing refused is
// startProgress exactly.
func (s *Server) startBatchProgress(ctx context.Context, req *mcp.CallToolRequest, batch delegate.PreparedBatch, deadline time.Time) (onProgress func(delegate.ProgressEvent), stop func()) {
	p := newProgressReporter(req, batch.Total, deadline, "")
	if p == nil {
		return nil, func() {}
	}
	p.noteRefused(len(batch.Rejections))
	pctx, cancel := context.WithCancel(ctx)
	p.cancel = cancel
	go p.run(pctx)
	return batch.MapProgress(p.observe), p.stop
}

// startHeartbeat is startProgress for a call with no subtasks (register C-89): the
// opening notification names the call by label, and one more goes out every
// progressHeartbeat while it runs, saying how long it has been running. It exists for
// offload_transcribe, one request to one upstream that is silent for as long as the
// audio takes: with a progress token the client hears the call is alive, without one
// nothing is sent. The guards are startProgress's, and it returns the stop function
// alone because there are no subtask events to feed it. Whether the reference client
// restarts its timeout on progress is unverified (see the file header), so this keeps a
// working call audible; it is not a bound on how long the call may wait.
func (s *Server) startHeartbeat(ctx context.Context, req *mcp.CallToolRequest, label string) (stop func()) {
	p := newProgressReporter(req, 0, time.Time{}, label)
	if p == nil {
		return func() {}
	}
	pctx, cancel := context.WithCancel(ctx)
	p.cancel = cancel
	go p.run(pctx)
	return p.stop
}

// newProgressReporter builds the reporter for req, or returns nil unless the request
// carried a progress token and has a live session: the spec forbids progress for a request
// that did not ask for it, and a unit test's bare request has no session at all.
func newProgressReporter(req *mcp.CallToolRequest, total int, deadline time.Time, label string) *progressReporter {
	if req == nil || req.Params == nil || req.Session == nil {
		return nil
	}
	token := req.Params.GetProgressToken()
	if token == nil {
		return nil
	}
	return &progressReporter{
		session: req.Session, token: token, total: total, deadline: deadline, begun: time.Now(), label: label,
		events: make(chan delegate.ProgressEvent, progressQueue), quit: make(chan struct{}), done: make(chan struct{}),
	}
}

// observe is the engine's callback. It runs on the engine's goroutines and never
// blocks them: an event that finds the queue full is dropped.
func (p *progressReporter) observe(ev delegate.ProgressEvent) {
	if p.closed.Load() {
		return
	}
	select {
	case p.events <- ev:
	default:
	}
}

// stop ends the reporter. It waits (bounded) for an in-flight notification to be
// written, so no notification is sent once the handler has returned its result.
func (p *progressReporter) stop() {
	if p.closed.Swap(true) {
		return
	}
	close(p.quit)
	select {
	case <-p.done:
	case <-time.After(progressStopWait):
		if p.cancel != nil {
			p.cancel()
		}
	}
	if p.cancel != nil {
		p.cancel()
	}
}

func (p *progressReporter) run(ctx context.Context) {
	defer close(p.done)
	if p.cancel != nil {
		defer p.cancel()
	}
	tick := time.NewTicker(progressHeartbeat)
	defer tick.Stop()
	// The opening always goes out, even when the call ends before this goroutine
	// first runs: the client's first sign of life does not depend on the race.
	p.write(ctx, p.opening())
	for {
		select {
		case ev := <-p.events:
			// Always written, closed or not: an event the engine produced is
			// delivered (the drain below does the same). Only a heartbeat, which has
			// nothing new to say once the call has ended, is suppressed by stop().
			p.lastDone = ev.Done
			p.write(ctx, p.describe(ev))
		case <-tick.C:
			p.send(ctx, p.heartbeat())
		case <-p.quit:
			p.drain(ctx)
			return
		}
	}
}

// drain sends what the engine queued just before the call ended — the last
// finishes, and the ones the call deadline itself produces — so the client's final
// word is the true one. It is bounded by progressStopWait, the same allowance
// stop() waits for, so no notification is written once the handler has returned.
func (p *progressReporter) drain(ctx context.Context) {
	dctx, cancel := context.WithTimeout(ctx, progressStopWait)
	defer cancel()
	for {
		select {
		case ev := <-p.events:
			p.lastDone = ev.Done
			p.write(dctx, p.describe(ev))
		default:
			return
		}
	}
}

// noteRefused records the subtasks intake refused before anything ran (register D-111): they are
// done from the start, so a heartbeat sent before the engine's first event does not deny the
// answer the call already holds for them, and the opening says why the count starts above zero.
func (p *progressReporter) noteRefused(n int) {
	p.refused, p.lastDone = n, n
}

// send writes one notification, bounded, and never fails the call: progress is
// courtesy, and a client that dropped its end is the client's business.
func (p *progressReporter) send(ctx context.Context, msg string) {
	if p.closed.Load() {
		return
	}
	p.write(ctx, msg)
}

// write is send without the closed guard: the opening and the final drain run
// whether or not stop() has already marked the reporter closed.
func (p *progressReporter) write(ctx context.Context, msg string) {
	p.seq++
	sctx, cancel := context.WithTimeout(ctx, progressSendTimeout)
	defer cancel()
	err := p.session.NotifyProgress(sctx, &mcp.ProgressNotificationParams{ProgressToken: p.token, Progress: p.seq, Message: msg})
	if err != nil {
		p.warn.Do(func() {
			log.Printf("mcpserver: a progress notification could not be sent (further failures are not logged): %v", err)
		})
	}
}

func (p *progressReporter) opening() string {
	if p.label != "" {
		return p.label + " started"
	}
	if p.refused > 0 {
		return fmt.Sprintf("delegating %d subtask(s), %d refused at intake%s", p.total, p.refused, p.deadlineNote())
	}
	return fmt.Sprintf("delegating %d subtask(s)%s", p.total, p.deadlineNote())
}

func (p *progressReporter) describe(ev delegate.ProgressEvent) string {
	if ev.Kind == "started" {
		return fmt.Sprintf("subtask %d of %d started", ev.Index+1, ev.Total)
	}
	where := ""
	if ev.Node != "" {
		where = " on " + ev.Node
	}
	return fmt.Sprintf("subtask %d of %d finished (%s)%s; %d of %d done", ev.Index+1, ev.Total, ev.Outcome, where, ev.Done, ev.Total)
}

func (p *progressReporter) heartbeat() string {
	if p.label != "" {
		return fmt.Sprintf("still working: %s running for %s", p.label, time.Since(p.begun).Round(time.Second))
	}
	return fmt.Sprintf("still working: %d of %d subtasks done after %s%s",
		p.lastDone, p.total, time.Since(p.begun).Round(time.Second), p.deadlineNote())
}

// deadlineNote says how long the call has left, or that it has no deadline.
func (p *progressReporter) deadlineNote() string {
	if p.deadline.IsZero() {
		return "; no call deadline"
	}
	left := time.Until(p.deadline).Round(time.Second)
	if left < 0 {
		left = 0
	}
	return fmt.Sprintf("; call deadline in %s", left)
}
