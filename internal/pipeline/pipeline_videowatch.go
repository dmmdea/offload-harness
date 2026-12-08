package pipeline

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"math"
	"strings"
	"time"

	"github.com/dmmdea/offload-harness/internal/core"
	"github.com/dmmdea/offload-harness/internal/llamaclient"
	"github.com/dmmdea/offload-harness/internal/tasks"
	"github.com/dmmdea/offload-harness/internal/videoio"
)

// video_watch — watch a video END TO END on the local vision seat.
//
// video_describe samples max_frames at fps from the head of a file, so on the
// default 12 frames @ 2 fps it "sees" the first six seconds of a thirty-second
// short and answers "I cannot tell" about the rest (measured 2026-08-24 on the
// <node-e> rig). video_watch removes that ceiling without changing what the
// vision seat is good at: it plans fixed-length time windows over the whole
// duration, samples each window at its own fps/frame budget, sends every window
// through the SAME per-call machinery as video_describe (cache, GPU-lock gate,
// breaker, retry, ledger — runVisionGen), labels frames with ABSOLUTE timestamps
// so the notes cite real seconds, then synthesizes the per-window notes into one
// answer on the TEXT seat. A window that defers is reported, not fatal; the
// whole call defers only when every window did (or nothing could be planned).
//
// One call is ONE call (plan D12-D15). The call mints a job id; its own ledger
// row (the summary, or the all-deferred defer) carries it, and every window row
// names it as ParentJobID: an INNER row (register C-62), which no job counter
// counts and PAIR never cards. A held GPU ends the sweep at the first window
// that reports it (D13): re-waiting the whole gate for each remaining window
// cost 12 x 90 s = 18 min for one call on 2026-10-03.

// Defaults. window_sec × fps ≈ frames per window; 8 s @ 1 fps = 8 frames keeps a
// window well inside an 8k-ctx VLM at 512px, and 1 fps is one frame per second
// of the ENTIRE video — dense enough to catch a 2-second insert.
const (
	videoWatchDefaultWindowSec = 8.0
	videoWatchDefaultFPS       = 1.0
	videoWatchMaxWindows       = 240 // 32 min @ 8 s; a longer file needs a bigger window_sec (reported, never silent)
	videoWatchSynthMaxTokens   = 1400
)

// videoWatchWindow is one planned time window (absolute seconds).
type videoWatchWindow struct {
	Start float64 `json:"start"`
	End   float64 `json:"end"`
}

// planVideoWatchWindows splits [start, end) of a duration-long video into
// windowSec-long windows (the last one may be shorter, never < 0.5 s). Pure so
// it is unit-testable without ffmpeg. end <= 0 means "to the end".
func planVideoWatchWindows(duration, start, end, windowSec float64, maxWindows int) ([]videoWatchWindow, error) {
	if duration <= 0 {
		return nil, fmt.Errorf("video_watch: no duration")
	}
	if windowSec <= 0 {
		windowSec = videoWatchDefaultWindowSec
	}
	if start < 0 {
		start = 0
	}
	if end <= 0 || end > duration {
		end = duration
	}
	if start >= end {
		return nil, fmt.Errorf("video_watch: start %.2f is not before end %.2f", start, end)
	}
	if maxWindows <= 0 {
		maxWindows = videoWatchMaxWindows
	}
	var out []videoWatchWindow
	for t := start; t < end; t += windowSec {
		e := math.Min(t+windowSec, end)
		if e-t < 0.5 && len(out) > 0 {
			out[len(out)-1].End = e // fold a sliver into the previous window
			break
		}
		out = append(out, videoWatchWindow{Start: round3(t), End: round3(e)})
		if len(out) > maxWindows {
			return nil, fmt.Errorf("video_watch: %d windows of %.1fs exceed the %d-window cap — raise window_sec or narrow start/end", len(out), windowSec, maxWindows)
		}
	}
	return out, nil
}

func round3(f float64) float64 { return math.Round(f*1000) / 1000 }

// videoWatchNote is the per-window output surfaced to the caller.
type videoWatchNote struct {
	Start     float64 `json:"start"`
	End       float64 `json:"end"`
	Frames    int     `json:"frames"`
	Notes     string  `json:"notes,omitempty"`
	Truncated bool    `json:"truncated,omitempty"` // notes are partial (hit max_tokens); still evidence
	Deferred  bool    `json:"deferred,omitempty"`
	Reason    string  `json:"reason,omitempty"`
}

// runVideoWatch implements TaskVideoWatch. Params: question (required),
// window_sec, fps, max_frames, frame_width, start, end, synthesize (default
// true), max_windows.
func (p *Pipeline) runVideoWatch(ctx context.Context, req core.Request, built tasks.Built, meta core.Meta, start time.Time) core.Result {
	model, placed := p.resolveVisionRoute(req.Task)
	if model == "" {
		meta.LatencyMs = time.Since(start).Milliseconds()
		p.recordDefer(req.Task, meta, len(req.Input), "no vision model configured")
		return core.Deferf("no vision model configured", "", meta)
	}
	meta.Model = model
	meta.Placed = placed

	windowSec := paramFloat(req.Params, "window_sec")
	if windowSec <= 0 {
		windowSec = videoWatchDefaultWindowSec
	}
	fps := paramFloat(req.Params, "fps")
	if fps <= 0 {
		fps = videoWatchDefaultFPS
	}
	maxFrames := paramIntOr(req.Params, "max_frames", p.cfg.VideoMaxFrames)
	if maxFrames <= 0 {
		maxFrames = 12
	}
	width := paramIntOr(req.Params, "frame_width", p.cfg.VideoFrameWidth)
	if width <= 0 {
		width = 512
	}
	synthesize := paramBoolOr(req.Params, "synthesize", true)

	duration, err := videoio.Duration(req.Video, p.cfg.FFmpegPath)
	if err != nil {
		meta.LatencyMs = time.Since(start).Milliseconds()
		p.recordDefer(req.Task, meta, len(req.Input), "probe: "+err.Error())
		return core.Deferf("probe: "+err.Error(), "", meta)
	}
	windows, err := planVideoWatchWindows(duration, paramFloat(req.Params, "start"), paramFloat(req.Params, "end"), windowSec, paramIntOr(req.Params, "max_windows", 0))
	if err != nil {
		meta.LatencyMs = time.Since(start).Milliseconds()
		p.recordDefer(req.Task, meta, len(req.Input), err.Error())
		return core.Deferf(err.Error(), "", meta)
	}

	// Identity once, up front (same reasoning as video_describe: loop-invariant,
	// and a mid-sweep rotation must not store a hybrid under one digest).
	vidID, vdErr := p.digestMedia(req.Video)

	// The call's own id: the call row carries it as JobID, each window row as
	// ParentJobID. Caller-facing too, so a result can be joined to its rows.
	jobID := mintJobID("vw")
	meta.JobID = jobID

	notes := make([]videoWatchNote, 0, len(windows))
	// classes[i] is the err_class window i deferred with ("" = none); lastReason
	// is the reason of the most recent window that actually ran and deferred;
	// busyReason, once set, is the gpu_busy reason that stopped the sweep.
	var classes []string
	var lastReason, busyReason string
	// busyData is the holders block of the window that found the cards held (runVisionGen), carried once on the all-deferred answer.
	var busyData json.RawMessage
	// ranIn / cachedIn split the windows' prompt tokens: work the cards did vs a
	// cache hit's stored figure. tokIn (their sum) is what the caller is shown.
	var tokIn, tokOut, framesTotal, deferred, ranIn, cachedIn, skipped int
	for _, w := range windows {
		if ctx.Err() != nil {
			break
		}
		if busyReason != "" {
			// D13: the card is held and the gate already waited its full bound for
			// an earlier window. Asking the vision seat again can only wait again.
			// Report the window deferred, write no row, call nothing.
			notes = append(notes, videoWatchNote{Start: w.Start, End: w.End, Deferred: true, Reason: "skipped: " + busyReason})
			classes = append(classes, errClassGPUBusy)
			deferred++
			skipped++
			continue
		}
		wdur := w.End - w.Start
		wframes := int(math.Ceil(wdur * fps))
		if wframes > maxFrames {
			wframes = maxFrames
		}
		if wframes < 1 {
			wframes = 1
		}
		note := videoWatchNote{Start: w.Start, End: w.End}
		wclass := ""
		wwidth := width
		for {
			frames, serr := videoio.SampleFramesWindow(req.Video, p.cfg.FFmpegPath, w.Start, wdur, fps, wframes, wwidth, p.cfg.VisionMaxImageBytes)
			if serr != nil {
				note.Deferred, note.Reason = true, "frame sampling: "+serr.Error()
				break
			}
			labels := make([]string, len(frames))
			for i := range frames {
				labels[i] = fmt.Sprintf("<%.1f seconds>", w.Start+float64(i)/fps)
			}
			cacheable := vdErr == nil && p.mediaStillMatches(vidID, req.Video)
			extra := ""
			if cacheable {
				extra = fmt.Sprintf("vidw:%s|s=%.3f|d=%.3f|fps=%g|n=%d|w=%d|frames=%d", vidID.Digest, w.Start, wdur, fps, wframes, wwidth, len(frames))
			}
			// A-102: per-window rows are recorded by runVisionGen from THIS meta,
			// not the caller-facing one, so the door must be carried here too.
			// ParentJobID makes the row an inner row of this call's own row.
			wmeta := core.Meta{Model: model, Placed: placed, Door: req.Door, ParentJobID: jobID}
			genOpts := p.visionGenOpts(ctx, model, built)
			res := p.runVisionGen(ctx, req, built, wmeta, time.Now(), extra, cacheable, func(gctx context.Context) (llamaclient.GenResult, error) {
				return p.client.GenerateVisionInterleaved(gctx, llamaclient.InterleavedRequest{Model: model, System: built.System, FrameLabels: labels, ImageDataURIs: frames, TrailingUser: built.User, Grammar: built.Grammar, MaxTokens: built.MaxTokens, Temperature: p.cfg.Temperature}, genOpts...)
			})
			tokIn += res.Meta.TokensIn
			tokOut += res.Meta.TokensOut
			if res.Meta.CacheHit {
				cachedIn += res.Meta.TokensIn
			} else {
				ranIn += res.Meta.TokensIn
			}
			if res.OK {
				var got map[string]string
				if jerr := json.Unmarshal(res.Data, &got); jerr != nil {
					note.Deferred, note.Reason = true, "vision answer unreadable: "+jerr.Error()
					break
				}
				note.Notes = strings.TrimSpace(got["answer"])
				note.Frames = len(frames)
				framesTotal += len(frames)
				break
			}
			if wwidth > 256 && isContextOverflow(res.Reason) {
				wwidth /= 2 // same halve-and-retry as video_describe: keep coverage, shrink pixels
				continue
			}
			// A window whose notes hit max_tokens is still EVIDENCE for the seconds it
			// did cover — video_describe rightly defers a truncated single answer, but
			// dropping a whole window here would leave a hole in the sweep (measured on
			// the first live run: 2 of 4 windows lost to "vision output truncated").
			// Keep the partial notes, mark them, and let the synthesis treat the tail
			// of the window as unverified.
			if strings.HasPrefix(res.Reason, "vision output truncated") && strings.TrimSpace(res.Partial) != "" {
				note.Notes = strings.TrimSpace(res.Partial) + "\n(notes truncated at the model's output limit — the rest of this window is unverified)"
				note.Frames = len(frames)
				note.Truncated = true
				framesTotal += len(frames)
				break
			}
			note.Deferred, note.Reason = true, res.Reason
			wclass = res.Meta.ErrClass
			if wclass == errClassGPUBusy {
				busyReason, busyData = res.Reason, res.Data
			}
			break
		}
		if note.Deferred {
			deferred++
			lastReason = note.Reason
			log.Printf("video_watch: window %.1f-%.1fs deferred: %s", w.Start, w.End, note.Reason)
		}
		classes = append(classes, wclass)
		notes = append(notes, note)
	}
	if skipped > 0 {
		log.Printf("video_watch: gpu busy: %d window(s) skipped after the first reported it", skipped)
	}
	meta.TokensIn, meta.TokensOut = tokIn, tokOut
	if err := ctx.Err(); err != nil && len(notes) < len(windows) {
		meta.LatencyMs = time.Since(start).Milliseconds()
		reason := fmt.Sprintf("video_watch cancelled after %d/%d windows: %v", len(notes), len(windows), err)
		meta.ErrClass = classifyErr(err)
		p.recordVideoWatchCall(req.Task, meta, len(req.Input), true, reason, ranIn, cachedIn, 0)
		return core.Deferf(reason, "", meta)
	}
	if deferred == len(notes) {
		meta.LatencyMs = time.Since(start).Milliseconds()
		// The most recent window's reason, not the first's: a gpu-busy reason
		// carries the holder's age, which only grows over the sweep.
		reason := "every window deferred"
		if lastReason != "" {
			reason += ": " + lastReason
		}
		// D14: the call's class is the windows' common class, so health analytics
		// grouped on err_class see the call as what it was.
		meta.ErrClass = commonErrClass(classes)
		p.recordVideoWatchCall(req.Task, meta, len(req.Input), true, reason, ranIn, cachedIn, 0)
		res := core.Deferf(reason, "", meta)
		if meta.ErrClass == errClassGPUBusy {
			res.Data = busyData // who holds the cards and when to come back, once, not per window
		}
		return res
	}

	out := map[string]any{
		"duration_sec":     round3(duration),
		"window_sec":       windowSec,
		"fps":              fps,
		"frame_width":      width,
		"windows_total":    len(notes),
		"windows_deferred": deferred,
		"frames_total":     framesTotal,
		"windows":          notes,
	}
	// Synthesis on the TEXT seat: the per-window notes are the evidence; the
	// answer must cite seconds from them and never invent a window it lacks.
	synthIn := 0
	if synthesize {
		var sb strings.Builder
		for _, n := range notes {
			if n.Deferred {
				fmt.Fprintf(&sb, "[%.1f-%.1fs] (no notes — %s)\n", n.Start, n.End, n.Reason)
				continue
			}
			fmt.Fprintf(&sb, "[%.1f-%.1fs] %s\n", n.Start, n.End, n.Notes)
		}
		system := "You are answering a question about a whole video from timestamped notes written by a vision model that watched it window by window. Answer using ONLY the notes. GROUP consecutive seconds that show the same thing into one span (e.g. '13-16s: engine bay close-up, title 212 HP') — never list every second. Cite spans for every claim, flag any window that has no notes (or truncated notes) as unverified, and keep it concise and concrete. If the notes do not settle the question, say what is missing."
		user := "Question: " + paramStr(req.Params, "question") + "\n\nNotes (" + fmt.Sprintf("%d windows, %.1fs total", len(notes), duration) + "):\n" + sb.String() + "\nAnswer:"
		gres, gerr := p.client.Generate(ctx, llamaclient.GenRequest{Model: p.cfg.Model, System: system, User: user, MaxTokens: videoWatchSynthMaxTokens, Temperature: p.cfg.Temperature}, llamaclient.WithoutThinking())
		if gerr != nil || strings.TrimSpace(gres.Content) == "" {
			why := "empty"
			if gerr != nil {
				why = gerr.Error()
			}
			out["synthesis_error"] = why // the notes are still the deliverable
			log.Printf("video_watch: synthesis on %s failed (%s); returning notes only", p.cfg.Model, why)
		} else {
			out["answer"] = strings.TrimSpace(gres.Content)
			if gres.Truncated {
				// Say so, loudly and in-band: a silently clipped shot list reads as
				// "the video ends here" (it did, on the first 0.93.1 run at ~22 s of 30).
				out["answer_truncated"] = true
				out["answer"] = out["answer"].(string) + "\n[answer truncated at the text seat's output limit — read windows[] for the rest]"
			}
			meta.TokensIn += gres.TokensIn
			meta.TokensOut += gres.TokensOut
			synthIn = gres.TokensIn
		}
	}
	data, _ := json.Marshal(out)
	meta.LatencyMs = time.Since(start).Milliseconds()
	p.recordVideoWatchCall(req.Task, meta, len(req.Input), false, "", ranIn, cachedIn, synthIn)
	return core.Result{OK: true, Data: data, Meta: meta}
}

// recordVideoWatchCall writes the call's own ledger row (the one carrying the
// job id its window rows name as parent). meta holds the WHOLE call's tokens, as
// the caller sees them; the row splits them so every token is counted once by
// every reader:
//
//   - TokensIn (the savings column) is only what no inner row carries: the
//     synthesis prompt, plus the windows a cache hit answered (an inner cache-hit
//     row saves nothing). The window prompts stay on their own inner rows, whose
//     TokensIn the savings summary adds (C-62).
//   - TokensOut is the call's whole output; an inner row's is never counted.
//   - CardsTokens is the work the cards actually did, set explicitly because
//     Record writes 0 on an inner row and would otherwise derive this row's figure
//     from the reduced TokensIn: the windows that ran, the synthesis, all output.
func (p *Pipeline) recordVideoWatchCall(task core.TaskType, meta core.Meta, inputChars int, deferred bool, reason string, ranIn, cachedIn, synthIn int) {
	if p.led == nil {
		return
	}
	row := meta
	row.TokensIn = synthIn + cachedIn
	e := entryFrom(task, row, deferred, inputChars)
	if deferred {
		e.Reason = reason
	}
	e.CardsTokens = ranIn + synthIn + meta.TokensOut
	_ = p.led.Record(e)
}

// commonErrClass is the err_class every window agrees on, or "" when they
// differ, when any window had none, or when there are none. A call that mixes
// classes (a busy card, then a timeout) has no single one to claim.
func commonErrClass(classes []string) string {
	if len(classes) == 0 || classes[0] == "" {
		return ""
	}
	for _, c := range classes[1:] {
		if c != classes[0] {
			return ""
		}
	}
	return classes[0]
}
