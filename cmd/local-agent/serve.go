package main

// serve.go exposes the agent loop as a minimal OpenAI-compatible HTTP server
// (/v1/models + /v1/chat/completions) so any chat GUI — OpenWebUI, etc. — can
// drive it. Each chat request runs the FULL agent loop (write/edit/run tools,
// broker-gated, worktree-confined) over the latest user message and returns the
// final answer as an OpenAI chat completion. The heavy lifting (tools, policy,
// llama-swap client) is the same shared Loop the CLI uses — this file is only
// the HTTP shell + OpenAI wire format.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/dmmdea/offload-harness/internal/agent"
	"github.com/dmmdea/offload-harness/internal/config"
	"github.com/dmmdea/offload-harness/internal/netguard"
)

const (
	maxServeBodyBytes  = 4 << 20 // 4 MiB JSON request body cap
	maxServeConcurrent = 4       // bounded concurrent agent loops behind --serve
)

// validateListenAddr refuses any --listen host that is not loopback. The server
// is UNAUTHENTICATED by design and each chat request drives an agent loop with
// file-write/GitHub tools, so binding beyond loopback exposes an RCE-class
// surface to the local network — a footgun for anyone publishing this repo.
//
// The implementation was extracted verbatim to internal/netguard (2026-07-17)
// so fleet-serve shares the exact same tested guard; this thin wrapper keeps
// local-agent's call sites and tests unchanged. Semantics (empty-host refusal,
// bracketed-IPv6 tolerance, allowNonLocal override) live in netguard.Validate.
func validateListenAddr(addr string, allowNonLocal bool) error {
	return netguard.Validate(addr, allowNonLocal)
}

type openAIMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type openAIChatRequest struct {
	Model    string          `json:"model"`
	Messages []openAIMessage `json:"messages"`
	Stream   bool            `json:"stream"`
}

type openAIChoice struct {
	Index        int           `json:"index"`
	Message      openAIMessage `json:"message"`
	FinishReason string        `json:"finish_reason"`
}

type openAIChatResponse struct {
	ID      string         `json:"id"`
	Object  string         `json:"object"`
	Created int64          `json:"created"`
	Model   string         `json:"model"`
	Choices []openAIChoice `json:"choices"`
}

// lastUserMessage returns the content of the final user-role message — the goal
// the agent should act on this turn. Empty if there is no user message.
func lastUserMessage(msgs []openAIMessage) string {
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role == "user" {
			return msgs[i].Content
		}
	}
	return ""
}

// newChatCompletion builds a non-streaming OpenAI chat completion carrying the
// agent's final output as the assistant message.
func newChatCompletion(id, model, content string, created int64) openAIChatResponse {
	return openAIChatResponse{
		ID:      id,
		Object:  "chat.completion",
		Created: created,
		Model:   model,
		Choices: []openAIChoice{{
			Index:        0,
			Message:      openAIMessage{Role: "assistant", Content: content},
			FinishReason: "stop",
		}},
	}
}

// openAIMux builds the OpenAI-compatible routes. loop is the shared agent loop; modelID is
// the name advertised to the client (what the user picks in the GUI).
func openAIMux(loop *agent.Loop, modelID string) *http.ServeMux {
	mux := http.NewServeMux()
	sem := make(chan struct{}, maxServeConcurrent)

	mux.HandleFunc("/v1/models", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{
			"object": "list",
			"data": []map[string]any{
				{"id": modelID, "object": "model", "owned_by": "local-offload"},
			},
		})
	})

	mux.HandleFunc("/v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		rc := http.NewResponseController(w)
		_ = rc.SetReadDeadline(time.Now().Add(30 * time.Second))
		r.Body = http.MaxBytesReader(w, r.Body, maxServeBodyBytes)
		var req openAIChatRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			var maxErr *http.MaxBytesError
			if errors.As(err, &maxErr) {
				http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
				return
			}
			http.Error(w, "bad request json: "+err.Error(), http.StatusBadRequest)
			return
		}
		_ = rc.SetReadDeadline(time.Time{})
		goal := lastUserMessage(req.Messages)
		if strings.TrimSpace(goal) == "" {
			http.Error(w, "no user message in request", http.StatusBadRequest)
			return
		}
		select {
		case sem <- struct{}{}:
			defer func() { <-sem }()
		default:
			http.Error(w, "server busy: too many concurrent agent runs", http.StatusServiceUnavailable)
			return
		}

		res, err := loop.Run(r.Context(), goal)
		// The sticky downgrade outlives any single request here (--serve keeps
		// ONE Loop for the process), and this mode previously surfaced it
		// nowhere (review finding 2026-08-14): every request after a mid-run
		// degrade silently ran the legacy estimate rung. The OpenAI response
		// shape is a wire contract we do not extend, so the note goes to the
		// server's own stderr — once, at the transition.
		noteTokenizerDegradeOnce(res.TokenizerPath)
		content := res.Output
		if err != nil {
			content = "agent error: " + err.Error()
		} else if strings.TrimSpace(content) == "" {
			content = fmt.Sprintf("(agent stopped: %s, %d steps, no text output)", res.StopReason, res.Steps)
		}

		id := "chatcmpl-" + fmt.Sprint(time.Now().UnixNano())
		created := time.Now().Unix()
		if req.Stream {
			writeSSE(w, id, modelID, content, created)
			return
		}
		writeJSON(w, newChatCompletion(id, modelID, content, created))
	})

	// A health/root ping so the GUI's "test connection" succeeds.
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("local-agent OpenAI-compatible server\n"))
	})

	return mux
}

// guardedOpenAIHandler puts the SF-16 ingress guard in front of the OpenAI routes. The agent
// behind them drives write and GitHub tools, so a cross-site text/plain POST (which needs no
// CORS preflight) must never reach it: a POST must be application/json, any Origin header and
// a Host outside loopback, the tailnet and every zone in tailnet_suffix / tailnet_suffixes are
// refused under enforce.
func guardedOpenAIHandler(mux http.Handler, mode string, logf func(string, ...any)) http.Handler {
	return netguard.IngressGuard(netguard.IngressOptions{Mode: mode, RequireJSONPost: true, Key: "fleet_ingress_guard", Logf: logf}, mux)
}

// newOpenAIServer is the server serveOpenAI runs: the OpenAI routes behind the ingress guard.
func newOpenAIServer(listen string, loop *agent.Loop, modelID, guardMode string) *http.Server {
	return &http.Server{
		Addr:              listen,
		Handler:           guardedOpenAIHandler(openAIMux(loop, modelID), guardMode, log.Printf),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
}

// serveConfigError refuses --serve on a config that failed to load: the guard's mode comes
// from that config, and a broken file would otherwise fall back to the default without a word.
func serveConfigError(src config.Source) error {
	if src.LoadErr != nil {
		return fmt.Errorf("--serve refuses to start: the config %s failed to load (%v), so its fleet_ingress_guard would silently fall back to the default", src.Path, src.LoadErr)
	}
	return nil
}

// runServe is --serve's start: a config that failed to load is refused before anything
// listens, then start runs.
func runServe(src config.Source, start func() error) error {
	if err := serveConfigError(src); err != nil {
		return err
	}
	return start()
}

// listenAndServe runs a server; tests replace it to inspect the server serveOpenAI built.
var listenAndServe = func(srv *http.Server) error { return srv.ListenAndServe() }

// serveOpenAI starts the HTTP server: the OpenAI routes behind the ingress guard (guardMode is
// fleet_ingress_guard: warn by default, enforce, off). Shuts down gracefully on SIGINT/SIGTERM
// so callers can close the hash-chained audit trail cleanly.
func serveOpenAI(listen string, loop *agent.Loop, modelID, guardMode string) error {
	srv := newOpenAIServer(listen, loop, modelID, guardMode)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	done := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			shutCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			_ = srv.Shutdown(shutCtx)
		case <-done:
		}
	}()
	fmt.Printf("[local-agent] OpenAI server on http://%s  (model=%q, fleet_ingress_guard=%s)\n", listen, modelID, guardMode)
	err := listenAndServe(srv)
	close(done)
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

// writeSSE emits the full content as a single OpenAI streaming chunk followed by
// a finish chunk and [DONE]. The agent runs the whole loop before producing
// output, so token-by-token streaming isn't available — one content chunk is the
// honest representation and satisfies GUIs that require stream:true.
func writeSSE(w http.ResponseWriter, id, model, content string, created int64) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	flusher, _ := w.(http.Flusher)

	chunk := func(delta openAIMessage, finish *string) {
		payload := map[string]any{
			"id":      id,
			"object":  "chat.completion.chunk",
			"created": created,
			"model":   model,
			"choices": []map[string]any{{
				"index":         0,
				"delta":         delta,
				"finish_reason": finish,
			}},
		}
		b, _ := json.Marshal(payload)
		_, _ = fmt.Fprintf(w, "data: %s\n\n", b)
		if flusher != nil {
			flusher.Flush()
		}
	}

	chunk(openAIMessage{Role: "assistant", Content: content}, nil)
	stop := "stop"
	chunk(openAIMessage{}, &stop)
	_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	if flusher != nil {
		flusher.Flush()
	}
}
