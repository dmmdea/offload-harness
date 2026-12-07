package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"unicode/utf8"
)

// OffloadFunc is the in-process offload capability injected by cmd/local-agent
// (wired to pipeline.RunTier, which is record=false → no ledger/cache/shadow/
// exemplar writes). Keeping it an injected func keeps this package free of any
// pipeline import and unit-testable with a fake. nil => no offload tools.
type OffloadFunc func(ctx context.Context, task, input string, params map[string]any) (result string, err error)

const maxReadBytes = 256 * 1024 // P0 read cap: keeps a single read from blowing the local context window

// ReadOnlyTools builds the Phase-0 tool set, scoped to root (the worktree):
// list_dir + read_file (both confined to root), plus the offload_* tools when
// an offloader is wired. It registers NO write/shell/network tool — P0 is
// read-only by construction; broader capability is gated to later phases behind
// the cage.
//
// Containment is OS-ENFORCED via os.Root: every file access goes through a root
// handle that refuses to escape — `..`, absolute paths, AND reparse points
// (symlinks / Windows directory junctions) are all rejected by the kernel-level
// openat-style traversal, and it FAILS CLOSED (any resolution error => the tool
// errors, never a silent fall-through). This replaces the earlier hand-rolled
// EvalSymlinks check, which a fresh-context review proved bypassable by a
// non-privileged Windows junction.
func ReadOnlyTools(root string, offload OffloadFunc, npu NPUFunc) ([]Tool, error) {
	return ReadOnlyToolsWithLanes(root, offload, npu, nil)
}

// ReadOnlyToolsWithLanes is ReadOnlyTools with the box's accelerator lanes
// (Coral design D5). When lanes are given they are the accelerator surface —
// every device in config order, the shared-name rule applied — and `npu` is
// ignored; a nil lane list keeps the pre-Coral behaviour (the Hailo lane alone
// via npu) so every existing caller and test is unchanged.
func ReadOnlyToolsWithLanes(root string, offload OffloadFunc, npu NPUFunc, lanes []AccelLane) ([]Tool, error) {
	return readOnlyTools(root, offload, npu, lanes, nil)
}

// readOnlyTools is ReadOnlyToolsWithLanes with the read floor's gate (SF-07), which
// Build supplies; every read tool in the set consults the same gate.
func readOnlyTools(root string, offload OffloadFunc, npu NPUFunc, lanes []AccelLane, gate *readGate) ([]Tool, error) {
	tools, _, err := readOnlyToolsScoped(root, offload, npu, lanes, gate)
	return tools, err
}

func readOnlyToolsScoped(root string, offload OffloadFunc, npu NPUFunc, lanes []AccelLane, gate *readGate) ([]Tool, *scope, error) {
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return nil, nil, err
	}
	s := &scope{root: absRoot, gate: gate}

	tools := []Tool{
		{
			ToolSpec: ToolSpec{
				Name:        "list_dir",
				Description: "List the files and subdirectories at a path within the workspace. path is relative to the workspace root.",
				Schema:      json.RawMessage(`{"type":"object","properties":{"path":{"type":"string","description":"directory path relative to the workspace root (use \".\" for the root)"}},"required":["path"]}`),
			},
			Exec: s.listDir,
		},
		{
			ToolSpec: ToolSpec{
				Name:        "read_file",
				Description: "Read a file within the workspace as numbered lines (cat -n style). path is relative to the workspace root. Optional offset (1-indexed start line, default 1) and limit (number of lines, default 2000) read only a line range; a continuation hint tells you the offset for the next chunk. Pair with search_files to read just the lines around a match. Long lines are truncated; output has a 256 KB backstop.",
				Schema:      json.RawMessage(`{"type":"object","properties":{"path":{"type":"string","description":"file path relative to the workspace root"},"offset":{"type":"integer","description":"1-indexed start line (default 1)"},"limit":{"type":"integer","description":"number of lines to read (default 2000)"}},"required":["path"]}`),
			},
			Exec: s.readFile,
		},
	}

	searchTool, err := gatedSearchTool(absRoot, gate)
	if err != nil {
		return nil, nil, err
	}
	tools = append(tools, searchTool)

	if offload != nil {
		tools = append(tools, offloadTools(s, offload, npu, axeraOCRLane(lanes))...)
		tools = append(tools, summarizeFileTool(s, offload))
	}
	// Accelerator tools (ADR 0024): registered ONLY when the box wires an
	// NPUFunc, so the advertised tool list is byte-identical without the
	// device — the same pin as the MCP surface's HasAccelerator gate.
	if len(lanes) > 0 {
		tools = append(tools, accelLaneToolsScoped(s, lanes, tools)...)
	} else if npu != nil {
		tools = append(tools, npuToolsScoped(s, npu)...)
	}
	return tools, s, nil
}

// axeraOCRLane is the Axera card's lane Call for offload_ocr engine:npu when the box has no Hailo:
// this box's own card when it lists one, else the fleet lane that forwards to the node carrying it
// (the image travels with the call, as on every forwarded accelerator tool), else nil. The MCP
// surface's offload_ocr makes the same choice.
func axeraOCRLane(lanes []AccelLane) NPUFunc {
	var remote NPUFunc
	for _, l := range lanes {
		if l.ID != "axera-ax650" || l.Call == nil {
			continue
		}
		if !l.Remote {
			return l.Call
		}
		remote = l.Call
	}
	return remote
}

// summarizeFileTool digests a workspace file on the free offload cascade WITHOUT
// the file's bytes entering the agent transcript (file-as-external-memory): it
// reads the file under os.Root confinement (bounded by maxReadBytes) and returns
// only the short summary. Registered ONLY when an offloader is wired (see the
// offload != nil guard in ReadOnlyTools) since it has no fallback without one.
//
// Defer-not-crash: if the offload call fails, it returns a marker string (not an
// error) telling the agent to read_file ranged instead, so the run degrades
// gracefully rather than aborting the tool.
func summarizeFileTool(s *scope, offload OffloadFunc) Tool {
	return Tool{
		ToolSpec: ToolSpec{
			Name:        "summarize_file",
			Description: "Summarize a workspace file on a free local model WITHOUT reading its bytes into your context — use this to digest a big file. path is relative to the workspace root; optional max_points caps the summary length. Returns a short summary; on failure returns a marker telling you to read_file with offset/limit instead.",
			Schema:      json.RawMessage(`{"type":"object","properties":{"path":{"type":"string","description":"file path relative to the workspace root"},"max_points":{"type":"integer","description":"optional cap on summary bullet points"}},"required":["path"]}`),
		},
		Exec: func(ctx context.Context, args string) (string, error) {
			var in struct {
				Path      string `json:"path"`
				MaxPoints int    `json:"max_points"`
			}
			if err := decodeToolArgs("summarize_file", args, &in); err != nil {
				return "", err
			}
			if strings.TrimSpace(in.Path) == "" {
				return "", fmt.Errorf("summarize_file requires a path")
			}
			content, err := s.readBounded(in.Path)
			if err != nil {
				return "", err // includes os.Root escape rejection (../, absolute, symlink/junction)
			}
			if strings.TrimSpace(content) == "" {
				return fmt.Sprintf("(empty file %s — nothing to summarize)", in.Path), nil
			}
			params := map[string]any{}
			if in.MaxPoints > 0 {
				params["max_points"] = in.MaxPoints
			}
			summary, err := offload(ctx, "summarize", content, params)
			if err != nil {
				// Defer-not-crash: hand the agent a graceful fallback instead of a hard error.
				return fmt.Sprintf("could not summarize %s (%v); use read_file with offset/limit to read it directly instead", in.Path, err), nil
			}
			return summary, nil
		},
	}
}

// readBounded reads a workspace file through the os.Root handle, applying the same
// maxReadBytes ceiling readFile uses (io.LimitReader + io.ReadAll so a short Read
// can't silently truncate). It returns the escape/IO error unchanged so callers
// surface os.Root's fail-closed rejection.
func (s *scope) readBounded(rel string) (string, error) {
	if err := s.gate.check(s.root, rel); err != nil {
		return "", err
	}
	r, name, err := s.open(rel)
	if err != nil {
		return "", err
	}
	defer r.Close()
	f, err := r.Open(name) // os.Root: fails closed on any escape (.., absolute, symlink/junction)
	if err != nil {
		return "", err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxReadBytes))
	if err != nil {
		return "", err
	}
	return string(data), nil
}

// scope confines file access to root using an OS root handle (os.Root).
type scope struct {
	root string
	// gate is the read floor every read tool consults (register SF-07); nil checks nothing.
	gate *readGate
	// writePol and writeRoot are bound by Build only when AllowWrite is enabled,
	// gating file-writing accelerator tools (depth, enhance_low_light, segment, semantic_segment).
	writePol  *Policy
	writeRoot string
}

// open returns the root handle plus the validated relative name, or an error.
// It rejects absolute and volume-qualified inputs (e.g. "C:\\x", "C:x",
// "\\\\host\\share") up front for a clear message; os.Root then enforces the
// rest (.., reparse points) at the syscall layer. A root that cannot be opened is
// a *RootGoneError, which the loop ends the run on (register C-79). Caller must
// Close the *os.Root.
func (s *scope) open(rel string) (*os.Root, string, error) {
	if rel == "" {
		rel = "."
	}
	if filepath.IsAbs(rel) || filepath.VolumeName(rel) != "" {
		return nil, "", fmt.Errorf("path must be relative to the workspace root (no absolute or volume-qualified paths): %q", rel)
	}
	r, err := openWorkspaceRoot(s.root)
	if err != nil {
		return nil, "", err
	}
	return r, rel, nil
}

func (s *scope) listDir(_ context.Context, args string) (string, error) {
	var in struct {
		Path string `json:"path"`
	}
	if err := decodeToolArgs("list_dir", args, &in); err != nil {
		return "", err
	}
	r, rel, err := s.open(in.Path)
	if err != nil {
		return "", err
	}
	defer r.Close()
	f, err := r.Open(rel) // os.Root: fails closed on any escape (.., absolute, symlink/junction)
	if err != nil {
		return "", err
	}
	defer f.Close()
	entries, err := f.ReadDir(-1)
	if err != nil {
		return "", err
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		n := e.Name()
		if e.IsDir() {
			n += "/"
		}
		names = append(names, n)
	}
	sort.Strings(names)
	if len(names) == 0 {
		return "(empty directory)", nil
	}
	return strings.Join(names, "\n"), nil
}

// ReadFileLineCap is the longest line read_file returns: a longer one is cut there and marked, and its rest cannot be
// reached (offset and limit count lines). Exported so the producers of context documents (research.MaxLineChars) can be
// pinned under it.
const ReadFileLineCap = 2000

const (
	defaultReadLimit = 2000            // default number of lines returned by read_file
	maxLineChars     = ReadFileLineCap // per-line character cap (rune-safe); over-long lines get " (line truncated)"
)

func (s *scope) readFile(_ context.Context, args string) (string, error) {
	var in struct {
		Path   string `json:"path"`
		Offset int    `json:"offset"` // 1-indexed start line; 0/absent => 1
		Limit  int    `json:"limit"`  // number of lines; 0/absent => defaultReadLimit
	}
	if err := decodeToolArgs("read_file", args, &in); err != nil {
		return "", err
	}
	if strings.TrimSpace(in.Path) == "" {
		return "", fmt.Errorf("read_file requires a path")
	}
	if err := s.gate.check(s.root, in.Path); err != nil {
		return "", err
	}
	offset := in.Offset
	if offset < 1 {
		offset = 1
	}
	limit := in.Limit
	if limit < 1 {
		limit = defaultReadLimit
	}
	r, rel, err := s.open(in.Path)
	if err != nil {
		return "", err
	}
	defer r.Close()
	f, err := r.Open(rel)
	if err != nil {
		return "", err
	}
	defer f.Close()
	// io.LimitReader + io.ReadAll: a single Read may under-fill, silently
	// truncating a small file; ReadAll loops until EOF or the cap, and a real
	// read error propagates instead of being swallowed. The 256 KB byte ceiling
	// stays as a backstop so a single huge line can't blow the context window.
	data, err := io.ReadAll(io.LimitReader(f, maxReadBytes+1))
	if err != nil {
		return "", err
	}
	byteTruncated := false
	if len(data) > maxReadBytes {
		data = data[:maxReadBytes]
		byteTruncated = true
	}

	lines := strings.Split(string(data), "\n")
	total := len(lines)

	// offset past the last line => nothing to show.
	if offset > total {
		return fmt.Sprintf("(end of file — %d lines)", total), nil
	}

	start := offset - 1 // 0-indexed
	end := start + limit
	if end > total {
		end = total
	}

	var b strings.Builder
	for i := start; i < end; i++ {
		line := lines[i]
		// Per-line rune-safe cap: count runes and cut on a rune boundary.
		if utf8.RuneCountInString(line) > maxLineChars {
			cut := 0
			n := 0
			for idx := range line { // range over string yields rune-boundary byte indexes
				if n == maxLineChars {
					cut = idx
					break
				}
				n++
			}
			line = line[:cut] + lineTruncatedMarker
		}
		fmt.Fprintf(&b, "%d: %s", i+1, line)
		if i < end-1 {
			b.WriteByte('\n')
		}
	}
	out := b.String()

	// Continuation hint when the line window didn't reach EOF (or the byte
	// backstop cut the tail): tell the caller the next offset to resume from.
	if end < total || byteTruncated {
		out += fmt.Sprintf("\n(showing lines %d–%d of %d; use offset=%d to continue)", offset, end, total, end+1)
	}
	return out, nil
}

// offloadTools wraps the in-process offloader as local tools. Each returns
// the offload Result JSON as the tool result; an offloader error propagates and
// the loop feeds it back as an is_error tool result (defer-not-crash).
// File-taking media tools (offload_vqa, offload_ocr, offload_transcribe) confine
// their path through s (os.Root + read floor) so the agent cannot probe files
// outside the workspace root.
func offloadTools(s *scope, offload OffloadFunc, npu NPUFunc, axeraOCR NPUFunc) []Tool {
	mk := func(name, task, desc, schema string, build func(json.RawMessage) (string, map[string]any, error)) Tool {
		return Tool{
			ToolSpec: ToolSpec{Name: name, Description: desc, Schema: json.RawMessage(schema)},
			Exec: func(ctx context.Context, args string) (string, error) {
				input, params, err := build(json.RawMessage(args))
				if err != nil {
					return "", err
				}
				return offload(ctx, task, input, params)
			},
		}
	}
	return []Tool{
		mk("offload_summarize", "summarize",
			"Summarize text on a free local model (keeps tokens out of the agent's context). Returns {summary, bullets} or a defer.",
			`{"type":"object","properties":{"text":{"type":"string"},"max_points":{"type":"integer"}},"required":["text"]}`,
			func(a json.RawMessage) (string, map[string]any, error) {
				var in struct {
					Text      string `json:"text"`
					MaxPoints int    `json:"max_points"`
				}
				if err := json.Unmarshal(a, &in); err != nil {
					return "", nil, err
				}
				p := map[string]any{}
				if in.MaxPoints > 0 {
					p["max_points"] = in.MaxPoints
				}
				return in.Text, p, nil
			}),
		mk("offload_classify", "classify",
			"Classify text into one of the given labels on a free local model. Returns {label, confidence} or a defer.",
			`{"type":"object","properties":{"text":{"type":"string"},"labels":{"type":"array","items":{"type":"string"}}},"required":["text","labels"]}`,
			func(a json.RawMessage) (string, map[string]any, error) {
				var in struct {
					Text   string   `json:"text"`
					Labels []string `json:"labels"`
				}
				if err := json.Unmarshal(a, &in); err != nil {
					return "", nil, err
				}
				return in.Text, map[string]any{"labels": in.Labels}, nil
			}),
		mk("offload_triage", "triage",
			"Answer a yes/no/unsure question about text on a free local model. Returns {decision, reason} or a defer.",
			`{"type":"object","properties":{"text":{"type":"string"},"question":{"type":"string"}},"required":["text","question"]}`,
			func(a json.RawMessage) (string, map[string]any, error) {
				var in struct {
					Text     string `json:"text"`
					Question string `json:"question"`
				}
				if err := json.Unmarshal(a, &in); err != nil {
					return "", nil, err
				}
				return in.Text, map[string]any{"question": in.Question}, nil
			}),
		mk("offload_extract", "extract",
			"Extract structured fields from text on a free local model, constrained to a JSON schema. Returns the object or a defer.",
			`{"type":"object","properties":{"text":{"type":"string"},"schema":{"type":"object"}},"required":["text","schema"]}`,
			func(a json.RawMessage) (string, map[string]any, error) {
				var in struct {
					Text   string         `json:"text"`
					Schema map[string]any `json:"schema"`
				}
				if err := json.Unmarshal(a, &in); err != nil {
					return "", nil, err
				}
				return in.Text, map[string]any{"schema": in.Schema}, nil
			}),

		// --- READ-ONLY SENSES (Stage B) -------------------------------------
		// The loop could reach 4 of the harness's 18 task types: it could not see,
		// listen or read a page, even though the same binary does all three. These
		// three are the read-only half — they consume a file the workspace already
		// has and cost one model swap at most. GENERATION tools (image/video/audio)
		// are deliberately NOT here: on a single-GPU box a generation job holds a
		// machine-wide lease entitled to unload llama-swap models, INCLUDING the
		// planner running this very loop, and no timeout fixes a tool that evicts
		// its own planner.
		//
		// `image`/`video`/`audio` are lifted onto core.Request by the offload
		// closure, and a missing or unreadable file DEFERS there rather than
		// returning a text answer about a file nobody opened.
		mk("offload_vqa", "vqa",
			"Ask a question about an IMAGE on a free local vision model, without the image entering the agent's context. path must be a real image file inside the workspace. Returns {answer} or a defer (e.g. no vision model configured, unreadable file).",
			`{"type":"object","properties":{"path":{"type":"string","description":"path to the image file to look at (relative to workspace root)"},"question":{"type":"string","description":"what to ask about the image"}},"required":["path","question"]}`,
			func(a json.RawMessage) (string, map[string]any, error) {
				var in struct {
					Path     string `json:"path"`
					Question string `json:"question"`
				}
				if err := json.Unmarshal(a, &in); err != nil {
					return "", nil, err
				}
				confined, err := s.confineMediaRead(in.Path)
				if err != nil {
					return "", nil, err
				}
				return in.Question, map[string]any{"image": confined, "question": in.Question}, nil
			}),
		// offload_ocr is built by hand rather than via mk: the engine param can
		// route to the NPU sidecar, which is a different executor than the
		// offload closure. The `engine` param is UNIVERSAL (advertised on every
		// box) for parity with the MCP surface's 0.82.0 decision — a box
		// without the accelerator answers engine:npu with an honest defer.
		// OCR ownership (2026-08-22): GPU VLM is primary; the NPU path is the
		// caller's EXPLICIT fast-batch choice, never an automatic fallback.
		{
			ToolSpec: ToolSpec{
				Name:        "offload_ocr",
				Description: "Transcribe the text in an IMAGE on a free local vision model, without the image entering the agent's context. path must be a real image file inside the workspace. Optional engine: gpu (default) = the local vision model; npu = the NPU OCR (Hailo-8L, or Axera AX650 PP-OCRv5) when this box has one. Returns {text} or a defer.",
				Schema:      json.RawMessage(`{"type":"object","properties":{"path":{"type":"string","description":"path to the image file to transcribe (relative to workspace root)"},"engine":{"type":"string","enum":["gpu","npu"],"description":"gpu (default): the local vision model; npu: the NPU OCR (Hailo-8L, or Axera AX650 PP-OCRv5) when this box has one"}},"required":["path"]}`),
			},
			Exec: func(ctx context.Context, args string) (string, error) {
				var in struct {
					Path   string `json:"path"`
					Engine string `json:"engine"`
				}
				if err := json.Unmarshal([]byte(args), &in); err != nil {
					return "", err
				}
				confined, err := s.confineMediaRead(in.Path)
				if err != nil {
					return "", err
				}
				switch in.Engine {
				case "", "gpu":
					return offload(ctx, "ocr", "", map[string]any{"image": confined})
				case "npu":
					// Hailo listed: its OCR, unchanged. Else the Axera card's PP-OCRv5 through its
					// lane (this box's card, or the fleet node's). Neither: an honest defer.
					if npu != nil {
						return npu(ctx, "ocr", map[string]any{"image_path": confined})
					}
					if axeraOCR != nil {
						return axeraOCR(ctx, "ocr", map[string]any{"image_path": confined})
					}
					return `{"deferred":true,"reason":"engine:npu requested but this box lists no NPU with OCR (hailo-8l, or axera-ax650 here or in fleet_accelerators); omit engine to use the vision model"}`, nil
				default:
					// An unrecognized engine must not silently become a GPU call —
					// the result would be indistinguishable from an intentional one.
					b, _ := json.Marshal(map[string]any{"deferred": true,
						"reason": fmt.Sprintf("unrecognized engine %q; use \"gpu\" or \"npu\"", in.Engine)})
					return string(b), nil
				}
			},
		},
		mk("offload_transcribe", "transcribe",
			"Transcribe an AUDIO file on a free local speech model, without the audio entering the agent's context. path must be a real audio file inside the workspace. Returns the transcript or a defer.",
			`{"type":"object","properties":{"path":{"type":"string","description":"path to the audio file to transcribe (relative to workspace root)"},"language":{"type":"string","description":"optional ISO language hint, e.g. \"en\""}},"required":["path"]}`,
			func(a json.RawMessage) (string, map[string]any, error) {
				var in struct {
					Path     string `json:"path"`
					Language string `json:"language"`
				}
				if err := json.Unmarshal(a, &in); err != nil {
					return "", nil, err
				}
				confined, err := s.confineMediaRead(in.Path)
				if err != nil {
					return "", nil, err
				}
				p := map[string]any{"audio": confined}
				if in.Language != "" {
					p["language"] = in.Language
				}
				return "", p, nil
			}),
		// The forecast payload (series, horizon, levels) is the request's Input: the server takes one JSON
		// object and nothing here is a file, so no param needs lifting onto a Request field.
		mk("offload_forecast", "forecast",
			"Forecast time series on a free local forecasting model (probabilistic, zero-shot). series holds the numbers inline. Returns {shape, quantile_levels, median, quantiles{level:[...]}} with one forecast per series, or a defer (a box with no forecast model defers).",
			`{"type":"object","properties":{"series":{"type":"array","items":{},"description":"the numbers to forecast: [1,2,3] is one series, [[...],[...]] several; null marks a missing value"},"prediction_length":{"type":"integer","minimum":1,"description":"steps to forecast ahead"},"quantiles":{"type":"array","items":{"type":"number"},"description":"quantile levels to return, each one of 0.01 to 0.99 in the model's 21 levels; default [0.1,0.5,0.9]"}},"required":["series","prediction_length"]}`,
			func(a json.RawMessage) (string, map[string]any, error) {
				var in struct {
					Series           json.RawMessage `json:"series"`
					PredictionLength int             `json:"prediction_length"`
					Quantiles        []float64       `json:"quantiles"`
				}
				if err := json.Unmarshal(a, &in); err != nil {
					return "", nil, err
				}
				if len(in.Series) == 0 || string(in.Series) == "null" {
					return "", nil, fmt.Errorf("series is required")
				}
				if in.PredictionLength < 1 {
					return "", nil, fmt.Errorf("prediction_length is required and must be at least 1")
				}
				payload := map[string]any{"series": in.Series, "prediction_length": in.PredictionLength}
				if len(in.Quantiles) > 0 {
					payload["quantiles"] = in.Quantiles
				}
				b, err := json.Marshal(payload)
				if err != nil {
					return "", nil, err
				}
				return string(b), nil, nil
			}),
	}
}

// lineTruncatedMarker is what read_file appends to a line it cut at maxLineChars.
const lineTruncatedMarker = " (line truncated)"

// cutLineCount counts the lines read_file ITSELF cut in one of its results: an
// "N: " line whose text is exactly maxLineChars runes followed by the marker.
// A document that merely CONTAINS the marker text is not a cut — this file
// does, twice, and a whole-content substring count made the setup footer claim
// two cut lines for it (reviewer finding, PR #303).
func cutLineCount(out string) int {
	n := 0
	for _, line := range strings.Split(out, "\n") {
		i := strings.Index(line, ": ")
		if i <= 0 || !strings.HasSuffix(line, lineTruncatedMarker) {
			continue
		}
		digits := true
		for _, r := range line[:i] {
			if r < '0' || r > '9' {
				digits = false
				break
			}
		}
		if digits && utf8.RuneCountInString(strings.TrimSuffix(line[i+2:], lineTruncatedMarker)) == maxLineChars {
			n++
		}
	}
	return n
}
