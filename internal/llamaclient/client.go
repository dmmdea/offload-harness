// Package llamaclient calls a llama.cpp server to generate grammar-constrained
// output. It uses /v1/chat/completions (so the Gemma chat template is applied
// by the server via --jinja) plus a raw "grammar" field — which avoids the
// json_schema crash path (#22396) while still constraining structure.
package llamaclient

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
	"strings"
	"sync"
	"time"

	"github.com/dmmdea/offload-harness/internal/callscope"
	"github.com/dmmdea/offload-harness/internal/modelaffinity"
	"github.com/dmmdea/offload-harness/internal/netguard"
	"github.com/dmmdea/offload-harness/internal/seatwait"
)

// connectTimeout bounds only the TCP dial (LO-9): a dead/unreachable endpoint
// fails in ~2s instead of consuming the whole request budget, while the total
// budget stays at the caller's timeout — a llama-swap COLD SWAP holds the
// request open for the entire model load, so the end-to-end budget must
// survive it.
const connectTimeout = 2 * time.Second

type Client struct {
	base  string
	path  string
	model string
	http  *http.Client
	// seatEndpoints maps a model id/alias to a remote base URL and safeHTTP is
	// the tailnet-guarded client every overridden request rides (endpoints.go,
	// Phase A delegation). Both stay nil unless WithSeatEndpoints installs
	// overrides — the nil path is byte-identical to a pre-seat client.
	seatEndpoints map[string]string
	safeHTTP      *http.Client
	// remoteLanes maps a model id/alias to a busy-aware failover base
	// (lanes.go, roast delta 7); laneBusy, laneBusyFor and laneResident are
	// its per-call gates — laneBusy reads the machine-wide GPU lease,
	// laneBusyFor answers "would a swap for THIS model have to wait?"
	// (register C-41). All four stay nil unless WithRemoteLanes installs
	// them — the nil path is byte-identical to a pre-lanes client.
	remoteLanes  map[string]string
	laneBusy     func() bool
	laneBusyFor  func(model string) (bool, string)
	laneResident func(base, model string) bool
	// laneRoute answers "how is a call to THIS lane base spoken?" — an empty
	// path means the lane is a plain llama-swap and the client's own
	// generation path applies; "/fleet/chat" plus a bearer token means the
	// lane is a FLEET NODE whose own llama-swap binds loopback only
	// (register C-41b). Installed by WithLaneRoute; nil keeps every lane on
	// c.path with no Authorization header, exactly as before node lanes
	// existed.
	laneRoute func(base string) (path, token string)
	// laneResolve combines residency and route resolution from ONE cached probe
	// reading so a 30 s TTL expiry between laneResident and laneRoute can never
	// leave a node lane routed to /v1/chat/completions without a bearer token.
	laneResolve func(base, model string) (resident bool, path, token string)
}

// New builds a client. path is the generation route (default
// /v1/chat/completions); model is the llama-swap alias ("" = dedicated server).
// The HTTP budget is SPLIT: connect gets connectTimeout, the whole request
// keeps `timeout`. Clients share one process-wide split-budget transport pool
// (preserving keep-alive reuse and avoiding per-client idle-goroutine leaks).
func New(base, path, model string, timeout time.Duration) *Client {
	if path == "" {
		path = "/v1/chat/completions"
	}
	return &Client{
		base:  strings.TrimRight(base, "/"),
		path:  path,
		model: model,
		http:  &http.Client{Timeout: timeout, Transport: sharedTransport()},
	}
}

var (
	baseTransportOnce sync.Once
	baseTransport     *http.Transport

	safeTransportOnce sync.Once
	safeTransport     http.RoundTripper
)

// sharedTransport returns the process-wide split-budget transport: connect
// gets connectTimeout, everything else rides the client Timeout.
func sharedTransport() *http.Transport {
	baseTransportOnce.Do(func() {
		tr := http.DefaultTransport.(*http.Transport).Clone()
		tr.DialContext = (&net.Dialer{Timeout: connectTimeout, KeepAlive: 30 * time.Second}).DialContext
		baseTransport = tr
	})
	return baseTransport
}

// sharedSafeTransport returns the process-wide tailnet-guarded split-budget
// transport shared by seat_endpoints overrides and cascade_remote_lanes.
func sharedSafeTransport() http.RoundTripper {
	safeTransportOnce.Do(func() {
		safeTransport = netguard.SafeTransport(sharedTransport())
	})
	return safeTransport
}

// AltToken is one candidate at a generated position (raw, pre-grammar-mask).
type AltToken struct {
	Token   string
	Logprob float64
}

// TokenLogprob is the chosen token at one output position plus the top
// alternatives. NOTE: with a grammar active, these are the model's RAW
// distribution (pre-mask) — grammar-illegal tokens can appear, and the chosen
// token's logprob may be low if the grammar forced a non-preferred spelling.
// Confidence metrics must aggregate by legal class, not trust raw logprobs.
type TokenLogprob struct {
	Token string
	Top   []AltToken
}

// GenResult holds the model output and per-call telemetry.
type GenResult struct {
	Content   string
	TokensIn  int
	TokensOut int
	TokPerSec float64
	Truncated bool           // hit max_tokens before finishing (finish_reason == "length")
	Logprobs  []TokenLogprob // per-output-token, only when top_logprobs was requested
	// FinishReason is the engine's own finish_reason ("stop", "length",
	// "tool_calls", ...), "" when it reported none. Truncated is its one-bit
	// reading; the structured re-pack keeps the reason itself per attempt.
	FinishReason string
}

type chatMsg struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type chatReq struct {
	Model       string    `json:"model,omitempty"`
	Messages    []chatMsg `json:"messages"`
	Temperature float64   `json:"temperature"`
	MaxTokens   int       `json:"max_tokens,omitempty"`
	Grammar     string    `json:"grammar,omitempty"`
	// StructuredOutputs is vLLM's OWN constraint field, and the ONLY one it
	// reads: llama.cpp's `grammar` above is accepted and discarded by vLLM's
	// request model (unknown extras are allowed), so a vLLM seat behind
	// llama-swap answered unconstrained — the defect register D-129 names.
	// nil, and therefore absent from the body, on every call that does not
	// pass WithJSONSchema; the two fields are mutually exclusive by
	// construction (genOpts.grammarFor).
	StructuredOutputs *structuredOutputs `json:"structured_outputs,omitempty"`
	// ResponseFormat is Strata's OpenAI structured-output field (`json_schema`),
	// absent (nil) on every llama.cpp and vLLM call. Mutually exclusive with
	// `grammar` via genOpts.grammarFor.
	ResponseFormat *responseFormat `json:"response_format,omitempty"`
	// ChatTemplateKwargs is nil for every call that does not ask for it, and
	// `omitempty` on a POINTER means the key is then absent from the body
	// entirely — a plain bool field would have serialized `false` into every
	// request and changed the payload of call sites that never opted in
	// (thinking.go owns the option and the rationale).
	ChatTemplateKwargs *chatTemplateKwargs `json:"chat_template_kwargs,omitempty"`
	// FrequencyPenalty is nil, and so absent from the body, on every call that did
	// not pass WithFrequencyPenalty: the same pointer-with-omitempty contract as
	// ChatTemplateKwargs, so an option-free body stays byte-identical.
	FrequencyPenalty *float64 `json:"frequency_penalty,omitempty"`
	Logprobs         bool     `json:"logprobs,omitempty"`
	TopLogprobs      int      `json:"top_logprobs,omitempty"`
	CachePrompt      bool     `json:"cache_prompt"`
	Stream           bool     `json:"stream"`
	// StreamOptions is nil, and so absent from the body, on every call that does
	// not stream (WithProgress).
	StreamOptions *streamOptions `json:"stream_options,omitempty"`
}

// --- multimodal (vision) request types ---
// The vision path sends OpenAI-style array content (text + image_url parts) so a
// VLM (e.g. qwen3vl-4b) can attach images. Text Generate keeps its plain-string
// content; these types are vision-only and never touch the text path.
type imageURL struct {
	URL string `json:"url"`
}
type contentPart struct {
	Type     string    `json:"type"` // "text" | "image_url" (mmChatReq below carries ChatTemplateKwargs, see thinking.go)
	Text     string    `json:"text,omitempty"`
	ImageURL *imageURL `json:"image_url,omitempty"`
}
type mmMsg struct {
	Role    string        `json:"role"`
	Content []contentPart `json:"content"`
}
type mmChatReq struct {
	Model       string  `json:"model,omitempty"`
	Messages    []mmMsg `json:"messages"`
	Temperature float64 `json:"temperature"`
	MaxTokens   int     `json:"max_tokens,omitempty"`
	Grammar     string  `json:"grammar,omitempty"`
	// StructuredOutputs: same contract as chatReq — absent unless the caller
	// passed WithJSONSchema, and then `grammar` is absent instead. A VISION
	// seat can be a vLLM seat too (ADR 0048: every tier, every seat), so the
	// multimodal request carries the field rather than leaving the vision
	// path on a constraint vLLM ignores.
	StructuredOutputs *structuredOutputs `json:"structured_outputs,omitempty"`
	// ResponseFormat is Strata's OpenAI structured-output field (`json_schema`),
	// absent (nil) on every llama.cpp and vLLM call. Mutually exclusive with
	// `grammar` via genOpts.grammarFor.
	ResponseFormat *responseFormat `json:"response_format,omitempty"`
	// ChatTemplateKwargs: same contract as chatReq — nil (key absent) unless a
	// caller passed WithoutThinking(). A THINKING vision template (Qwen3.5-VL and
	// friends) otherwise spends the whole max_tokens budget in reasoning_content
	// and returns EMPTY content, which the pipeline can only report as "empty
	// vision output" (offload-harness#168).
	ChatTemplateKwargs *chatTemplateKwargs `json:"chat_template_kwargs,omitempty"`
	Logprobs           bool                `json:"logprobs,omitempty"`
	TopLogprobs        int                 `json:"top_logprobs,omitempty"`
	CachePrompt        bool                `json:"cache_prompt"`
	Stream             bool                `json:"stream"`
}

type respAlt struct {
	Token   string  `json:"token"`
	Logprob float64 `json:"logprob"`
}

type chatResp struct {
	Choices []struct {
		Message struct {
			Content string `json:"content"`
		} `json:"message"`
		FinishReason string `json:"finish_reason"`
		Logprobs     *struct {
			Content []struct {
				Token       string    `json:"token"`
				Logprob     float64   `json:"logprob"`
				TopLogprobs []respAlt `json:"top_logprobs"`
			} `json:"content"`
		} `json:"logprobs"`
	} `json:"choices"`
	Usage struct {
		PromptTokens     int `json:"prompt_tokens"`
		CompletionTokens int `json:"completion_tokens"`
	} `json:"usage"`
	Timings *struct {
		PredictedPerSecond float64 `json:"predicted_per_second"`
	} `json:"timings"`
}

// GenRequest is the per-call input of Generate: which model and prompt to send
// and the sampling knobs. Model "" = the client default; Grammar "" = none;
// TopLogprobs > 0 asks the server for per-token raw logprobs.
type GenRequest struct {
	Model       string
	System      string
	User        string
	Grammar     string
	MaxTokens   int
	Temperature float64
	TopLogprobs int
}

// VisionRequest is the per-call input of GenerateVision: GenRequest's fields
// plus ImageDataURIs (each a full data:image/...;base64,... URI).
type VisionRequest struct {
	Model         string
	System        string
	User          string
	ImageDataURIs []string
	Grammar       string
	MaxTokens     int
	Temperature   float64
	TopLogprobs   int
}

// InterleavedRequest is the per-call input of GenerateVisionInterleaved:
// FrameLabels[i] is the text placed before ImageDataURIs[i], and TrailingUser
// is the final text part.
type InterleavedRequest struct {
	Model         string
	System        string
	FrameLabels   []string
	ImageDataURIs []string
	TrailingUser  string
	Grammar       string
	MaxTokens     int
	Temperature   float64
	TopLogprobs   int
}

// Generate sends system+user as a chat request constrained by grammar (may be
// empty) and returns the content plus telemetry. model overrides the client's
// default (empty = use the default); this is how the family cascade routes to
// different tiers (e2b / e4b / 26b-a4b) per call. The resolved model also
// picks the BASE: a seat-endpoint override (endpoints.go) routes the request
// to that seat's remote tailnet base through the dial-guarded client, and a
// busy-aware cascade remote lane (lanes.go) does the same only while the
// local GPU lease is held — the vision paths below thread the same pair.
// When topLogprobs > 0 the
// server returns per-token raw (pre-grammar-mask) logprobs in GenResult.Logprobs
// — used by the confidence gate to detect a genuinely uncertain decision.
// opts are per-call knobs (thinking.go); passing none is the historical
// behavior, byte-for-byte on the wire.
func (c *Client) Generate(ctx context.Context, req GenRequest, opts ...GenOption) (GenResult, error) {
	model, system, user, grammar := req.Model, req.System, req.User, req.Grammar
	maxTokens, temperature, topLogprobs := req.MaxTokens, req.Temperature, req.TopLogprobs
	if model == "" {
		model = c.model
	}
	o := applyGenOptions(opts)
	body := chatReq{
		Model:       model,
		Temperature: temperature,
		MaxTokens:   maxTokens,
		// grammarFor drops the grammar when a JSON schema was asked for: the
		// two constraint fields are alternatives, never companions (D-129).
		Grammar:     o.grammarFor(grammar),
		CachePrompt: true,
		Messages:    []chatMsg{},
		// Both nil unless a caller passed WithoutThinking() / WithJSONSchema(),
		// and nil serializes to nothing — so an option-free call's body is
		// byte-identical to the pre-option one (pinned by
		// TestGenerateWithoutOptionOmitsChatTemplateKwargs).
		ChatTemplateKwargs: o.templateKwargs(),
		StructuredOutputs:  o.structured(),
		ResponseFormat:     o.responseFormat(),
		FrequencyPenalty:   o.frequencyPenaltyPtr(),
	}
	if topLogprobs > 0 {
		body.Logprobs = true
		body.TopLogprobs = topLogprobs
	}
	if system != "" {
		body.Messages = append(body.Messages, chatMsg{Role: "system", Content: system})
	}
	body.Messages = append(body.Messages, chatMsg{Role: "user", Content: user})

	start := time.Now()
	ep := c.resolveEndpointWith(model, o.localBusy) // ONE decision: base, path, credential and client must never split (lanes.go)
	if ep.err != nil {
		return GenResult{}, ep.err
	}
	// Streaming (WithProgress) is asked for once the target is known, because a
	// seat that refused a stream and answered JSON is remembered per base and
	// model. Logprobs are never streamed: the decoder does not read them.
	stream := o.progress != nil && topLogprobs == 0 && !streamWasRefused(ep.base, model)
	if stream {
		body.Stream, body.StreamOptions = true, &streamOptions{IncludeUsage: true}
	}
	buf, err := json.Marshal(body)
	if err != nil {
		return GenResult{}, err
	}
	so := o
	if !stream {
		so.progress = nil
	}
	res, err := c.sendWithSeatWait(ctx, ep, model, buf, start, so)
	if stream && refusedStream(err) {
		// The server refused the STREAM — or the request, however it is sent. Ask
		// once more as one JSON answer, on the same target: the safe default when
		// a seat does not take stream together with the rest of the body (vLLM
		// structured_outputs is documented to, but not verified live on every
		// engine build). A retry that answers is remembered so the next call to
		// this seat does not pay the refused request first; one that fails the
		// same way is the request's fault, its error is returned, and nothing is
		// remembered.
		refusal := err
		body.Stream, body.StreamOptions = false, nil
		if rbuf, merr := json.Marshal(body); merr == nil {
			ro := o
			ro.progress, ro.noClientTimeout = nil, true // a stream is not asked for again; the context still owns the deadline
			rres, rerr := c.sendWithSeatWait(ctx, ep, model, rbuf, start, ro)
			if rerr != nil {
				// The retry's own error is what the caller gets, and it hides the refusal
				// that led to it: keep both halves in the log unless the request was
				// refused the same way twice (then it is the request's fault, not the
				// stream's).
				var refusedWith, failedWith *StatusError
				if !(errors.As(refusal, &refusedWith) && errors.As(rerr, &failedWith) && refusedWith.StatusCode == failedWith.StatusCode) {
					log.Printf("llamaclient: %s (model %q) refused a streamed request (%v); the JSON retry then failed: %v", ep.base, model, refusal, rerr)
				}
				return GenResult{}, rerr
			}
			noteStreamRefused(ep.base, model, refusal)
			if rres.TokensOut > 0 {
				o.progress(rres.TokensOut)
			}
			return rres, nil
		}
	}
	return res, err
}

// StreamRefusedFor reports whether this client's target for model refused a
// streamed request lately and answered it as one JSON answer (remembered for
// streamRefusalTTL): the fact behind a re-pack that ran silent and non-streamed,
// which nothing else on the wire says.
func (c *Client) StreamRefusedFor(model string) bool {
	if model == "" {
		model = c.model
	}
	return streamWasRefused(c.BaseFor(model), model)
}

// sendWithSeatWait is the ONE request loop every generate path shares: build
// the request, take the affinity ticket, send, and on a llama-swap "peers hold
// the seat" answer (429 / 503 not-ready / 500 src=llama-swap) release the
// ticket, sleep on the contract's seatwait budget, and re-send. Any other
// non-200 is returned as a *StatusError; the ticket is held through the body
// decode on success (llama-swap only stops needing the model resident once the
// response is fully served). Vision paths use it too (review, 2026-09-02).
func (c *Client) sendWithSeatWait(ctx context.Context, ep endpointChoice, model string, buf []byte, start time.Time, o genOpts) (GenResult, error) {
	budget := seatwait.FromContext(ctx)
	// The client that sends. Under WithoutClientTimeout the CONTEXT owns the
	// deadline (the liveness monitor's stall watch and ceiling), so the request
	// rides a copy whose Timeout is zero; the original Timeout stays what
	// modelaffinity.Admit sizes its park bound from, as the agent loop's client
	// does (agent/client.go).
	hc := ep.client
	if o.ownsDeadline() && hc.Timeout != 0 {
		cp := *hc
		cp.Timeout = 0
		hc = &cp
	}
	// A request whose model went away under it is sent again, inside the call's own time. A contract's calls keep the
	// contract's own rules: what a lost answer means there is decided against the seat (ADR 0066), and a caller that
	// counts the loads it causes sends once (SendOnce).
	again, alone := seatwait.NewResend(hc.Timeout), !seatwait.Attached(ctx) && !o.once
	caller := ctx
	for {
		res, retry, err := func() (GenResult, bool, error) {
			ctx, done := again.Bound(caller)
			defer done()
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, ep.base+ep.path, bytes.NewReader(buf))
			if err != nil {
				return GenResult{}, false, err
			}
			req.Header.Set("Content-Type", "application/json")
			// A fleet-node lane is bearer-gated exactly like the agent and vision
			// lanes (C-41b); every other target carries no credential at all, so
			// a local or seat-pinned call stays byte-identical to before.
			if ep.token != "" {
				req.Header.Set("Authorization", "Bearer "+ep.token)
				// A node lane is fleet work: it carries this process's caller scope like every other fleet request,
				// so a node that admits only some callers (fleet_admit_scopes) can tell who is asking.
				if s, ok := callscope.Process(); ok && s.Known() {
					req.Header.Set(callscope.Header, s.Name)
				}
			}
			// The machine-wide GPU lease governs what loads into THIS box's VRAM. A
			// request bound for another box (a cascade lane, a pinned remote seat)
			// loads nothing here, so it keeps the in-process per-base queue and
			// skips the card wait (register C-41c) — otherwise the lane fires and the
			// send still sits out the whole lease bound at home.
			admit := modelaffinity.Admit
			if ep.offBox {
				admit = modelaffinity.AdmitOffBox
			}
			tk, err := admit(ctx, ep.base, model, ep.client.Timeout)
			if err != nil {
				return GenResult{}, false, again.Err(err)
			}
			sentAt := time.Now()
			resp, err := hc.Do(req)
			if err != nil {
				tk.Release()
				return GenResult{}, false, again.Err(err)
			}
			if resp.StatusCode != http.StatusOK {
				b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
				retryAfter := resp.Header.Get("Retry-After")
				resp.Body.Close()
				tk.Release()
				if seatwait.Retryable(resp.StatusCode, string(b)) {
					if d, ok := budget.NextFor(resp.StatusCode, retryAfter); ok {
						if serr := budget.Sleep(ctx, d); serr != nil {
							return GenResult{}, false, serr
						}
						return GenResult{}, true, nil
					}
				}
				if alone && seatwait.TakenAway(resp.StatusCode, string(b)) && again.Again(caller, sentAt) {
					log.Printf("llamaclient: %s (model %q) went away under a request (HTTP %d %s); sending it again", ep.base, model, resp.StatusCode, truncate(string(b), 120))
					return GenResult{}, true, nil
				}
				return GenResult{}, false, again.Err(&StatusError{StatusCode: resp.StatusCode, Body: truncate(string(b), 300)})
			}
			var res GenResult
			var derr error
			if o.progress != nil && strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
				res, derr = decodeStreamResult(resp, start, o.progress)
			} else {
				// A JSON answer: the request did not stream, or the server answered JSON
				// to one that did (a proxy that ignores `stream`). The whole answer
				// arrived at once, which is one progress event.
				res, derr = decodeGenResult(resp, start)
				if derr == nil && o.progress != nil && res.TokensOut > 0 {
					o.progress(res.TokensOut)
				}
			}
			tk.Release()
			return res, false, derr
		}()
		if !retry {
			return res, err
		}
	}
}

// GenerateVision sends a multimodal chat request: the user message carries the
// prompt text plus one image_url part per data URI in imageDataURIs (each a full
// data:image/...;base64,... URI). model overrides the client default ("" = use
// it); grammar may be empty. It shares decodeGenResult with Generate, so
// telemetry/logprob handling is identical. CachePrompt is forced OFF on the
// vision path (llama.cpp #17200: consecutive-image KV reuse can corrupt output).
func (c *Client) GenerateVision(ctx context.Context, req VisionRequest, opts ...GenOption) (GenResult, error) {
	model, system, user, grammar := req.Model, req.System, req.User, req.Grammar
	imageDataURIs := req.ImageDataURIs
	maxTokens, temperature, topLogprobs := req.MaxTokens, req.Temperature, req.TopLogprobs
	if model == "" {
		model = c.model
	}
	userParts := make([]contentPart, 0, 1+len(imageDataURIs))
	userParts = append(userParts, contentPart{Type: "text", Text: user})
	for _, uri := range imageDataURIs {
		userParts = append(userParts, contentPart{Type: "image_url", ImageURL: &imageURL{URL: uri}})
	}
	o := applyGenOptions(opts)
	body := mmChatReq{
		Model:              model,
		Temperature:        temperature,
		MaxTokens:          maxTokens,
		Grammar:            o.grammarFor(grammar), // dropped when a JSON schema rides instead (D-129)
		CachePrompt:        false,                 // vision: KV reuse across images can corrupt (llama.cpp #17200)
		Messages:           []mmMsg{},
		ChatTemplateKwargs: o.templateKwargs(),
		StructuredOutputs:  o.structured(),
		ResponseFormat:     o.responseFormat(),
	}
	if topLogprobs > 0 {
		body.Logprobs = true
		body.TopLogprobs = topLogprobs
	}
	if system != "" {
		body.Messages = append(body.Messages, mmMsg{Role: "system", Content: []contentPart{{Type: "text", Text: system}}})
	}
	body.Messages = append(body.Messages, mmMsg{Role: "user", Content: userParts})

	buf, err := json.Marshal(body)
	if err != nil {
		return GenResult{}, err
	}
	start := time.Now()
	ep := c.resolveEndpointWith(model, o.localBusy) // ONE decision: base, path, credential and client must never split (lanes.go)
	if ep.err != nil {
		return GenResult{}, ep.err
	}
	return c.sendWithSeatWait(ctx, ep, model, buf, start, o)
}

// GenerateVisionInterleaved sends a multimodal chat request whose user content
// INTERLEAVES a text label before each image (frameLabels[i] then image[i]),
// then appends trailingUser as the final text part. This matches Qwen3-VL's
// trained "<timestamp> frame" interleaved format (its MRoPE uses the timestamp
// tokens for temporal localization). frameLabels and imageDataURIs pair by index;
// a missing/empty label is skipped for that image. Shares decodeGenResult; like
// GenerateVision, CachePrompt is forced OFF (llama.cpp #17200).
func (c *Client) GenerateVisionInterleaved(ctx context.Context, req InterleavedRequest, opts ...GenOption) (GenResult, error) {
	model, system, grammar := req.Model, req.System, req.Grammar
	frameLabels, imageDataURIs, trailingUser := req.FrameLabels, req.ImageDataURIs, req.TrailingUser
	maxTokens, temperature, topLogprobs := req.MaxTokens, req.Temperature, req.TopLogprobs
	if model == "" {
		model = c.model
	}
	userParts := make([]contentPart, 0, 2*len(imageDataURIs)+1)
	for i, uri := range imageDataURIs {
		if i < len(frameLabels) && frameLabels[i] != "" {
			userParts = append(userParts, contentPart{Type: "text", Text: frameLabels[i]})
		}
		userParts = append(userParts, contentPart{Type: "image_url", ImageURL: &imageURL{URL: uri}})
	}
	if trailingUser != "" {
		userParts = append(userParts, contentPart{Type: "text", Text: trailingUser})
	}
	o := applyGenOptions(opts)
	body := mmChatReq{
		Model:              model,
		Temperature:        temperature,
		MaxTokens:          maxTokens,
		Grammar:            o.grammarFor(grammar), // dropped when a JSON schema rides instead (D-129)
		CachePrompt:        false,
		Messages:           []mmMsg{},
		ChatTemplateKwargs: o.templateKwargs(),
		StructuredOutputs:  o.structured(),
		ResponseFormat:     o.responseFormat(),
	}
	if topLogprobs > 0 {
		body.Logprobs = true
		body.TopLogprobs = topLogprobs
	}
	if system != "" {
		body.Messages = append(body.Messages, mmMsg{Role: "system", Content: []contentPart{{Type: "text", Text: system}}})
	}
	body.Messages = append(body.Messages, mmMsg{Role: "user", Content: userParts})

	buf, err := json.Marshal(body)
	if err != nil {
		return GenResult{}, err
	}
	start := time.Now()
	ep := c.resolveEndpointWith(model, o.localBusy) // ONE decision: base, path, credential and client must never split (lanes.go)
	if ep.err != nil {
		return GenResult{}, ep.err
	}
	return c.sendWithSeatWait(ctx, ep, model, buf, start, o)
}

// StatusError is a non-200 ANSWER from the server — as opposed to a failure to
// reach it at all, which surfaces as the transport's own *url.Error. The status
// is carried as a field, not just formatted into the text, because callers have
// to branch on the CLASS of refusal: a 5xx says the box is in trouble, a 4xx
// says the box is fine and rejected THIS request (context length exceeded, a
// grammar it cannot compile). Filing both as "unreachable" is how a contract
// mistake came to be reported as broken infrastructure.
//
// Error() keeps the exact historical text — `llama-server <code>: <body>` — a
// string other packages already match on (internal/gpugen's "llama-server 5"
// OOM classifier).
type StatusError struct {
	StatusCode int
	Body       string
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("llama-server %d: %s", e.StatusCode, e.Body)
}

// BodyError is a 200 whose BODY could not be read or parsed as a llama-server
// chat completion. It is its own type because the CAUSE is not the model and not
// the request: either something that is NOT llama-server answered (a proxy's
// HTML error page, a captive portal) or the connection died mid-body (a
// Content-Length that lied). Both happen AFTER Do() returned, so no *url.Error
// and no net.Error is anywhere in the chain — which is exactly why an unwrapped
// decoder error read as "the model got the shape wrong" to every classifier
// downstream. Consumers branch on this type to call it what it is: the wire.
type BodyError struct {
	Err error
	// Partial is what a STREAM that died mid-body had delivered before it did: the
	// content so far and the tokens generated (the usage frame's count when one had
	// arrived, else the deltas heard, a lower bound). Zero for a JSON body, which
	// arrives whole or not at all. The call's GenResult stays empty on an error; this
	// is for a caller that wants to account for the attempt anyway (the structured
	// re-pack counts a failed attempt's tokens and keeps a clip of what it wrote,
	// register C-80), carried on the error so no caller that ignores a result beside
	// an error can mistake it for an answer.
	Partial GenResult
}

func (e *BodyError) Error() string { return "llama-server response body unusable: " + e.Err.Error() }

// Unwrap keeps errors.Is reaching the cause — notably context.Canceled, so a
// caller-side cancellation during the body read is still recognizable as one.
func (e *BodyError) Unwrap() error { return e.Err }

// maxGenResponseBytes caps a single JSON completion body so a misbehaving
// upstream cannot OOM the caller. 64 MiB is far above any legitimate completion
// (even with full top_logprobs).
const maxGenResponseBytes = 64 << 20

// decodeGenResult turns a llama-server chat response into a GenResult. It owns
// status handling, body decode, and per-call telemetry (incl. raw logprobs), so
// both Generate (text) and GenerateVision (multimodal) share one decode path.
// It closes resp.Body.
func decodeGenResult(resp *http.Response, start time.Time) (GenResult, error) {
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return GenResult{}, &StatusError{StatusCode: resp.StatusCode, Body: truncate(string(b), 300)}
	}
	var cr chatResp
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxGenResponseBytes)).Decode(&cr); err != nil {
		// Wrapped, not returned bare: a bare *json.SyntaxError or io.ErrUnexpectedEOF
		// carries no evidence of WHERE it came from, and callers were classing it
		// as a model failure.
		return GenResult{}, &BodyError{Err: err}
	}
	if len(cr.Choices) == 0 {
		return GenResult{}, fmt.Errorf("llama-server returned no choices")
	}
	elapsed := time.Since(start)
	out := GenResult{
		Content:      cr.Choices[0].Message.Content,
		TokensIn:     cr.Usage.PromptTokens,
		TokensOut:    cr.Usage.CompletionTokens,
		Truncated:    cr.Choices[0].FinishReason == "length",
		FinishReason: cr.Choices[0].FinishReason,
	}
	if cr.Timings != nil && cr.Timings.PredictedPerSecond > 0 {
		out.TokPerSec = cr.Timings.PredictedPerSecond
	} else if out.TokensOut > 0 && elapsed > 0 {
		out.TokPerSec = float64(out.TokensOut) / elapsed.Seconds()
	}
	if lp := cr.Choices[0].Logprobs; lp != nil {
		out.Logprobs = make([]TokenLogprob, 0, len(lp.Content))
		for _, t := range lp.Content {
			tl := TokenLogprob{Token: t.Token, Top: make([]AltToken, 0, len(t.TopLogprobs))}
			for _, a := range t.TopLogprobs {
				tl.Top = append(tl.Top, AltToken{Token: a.Token, Logprob: a.Logprob})
			}
			out.Logprobs = append(out.Logprobs, tl)
		}
	}
	return out, nil
}

// Health reports whether the server answers /health with 200. It probes the
// DEFAULT base on purpose — health is a property of this client's own
// endpoint, not of any per-model seat override (a remote seat is health-checked
// by its dispatcher via its own roster fetch, never through this client).
func (c *Client) Health(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+"/health", nil)
	if err != nil {
		return err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("health %d", resp.StatusCode)
	}
	return nil
}

func truncate(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}
