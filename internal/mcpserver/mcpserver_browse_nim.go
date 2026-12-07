package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/dmmdea/offload-harness/internal/agent"
	"github.com/dmmdea/offload-harness/internal/config"
	"github.com/dmmdea/offload-harness/internal/core"
	"github.com/dmmdea/offload-harness/internal/gpulease"
	"github.com/dmmdea/offload-harness/internal/nimclient"
)

// browseDoorRefusal is the ONE admission rule both agent doors apply to a browse
// grant (ADR 0060): route "local" (agent_run's "" is local; agent_delegate's "" is
// auto, so there the caller must say local — emptyIsLocal), this node's
// agent_allow_browse opt-in, a configured lane, and a non-empty host list. "" means
// admitted; anything else is the reason to defer with.
func browseDoorRefusal(cfg config.Config, route string, emptyIsLocal bool, hosts []string) string {
	r := strings.TrimSpace(route)
	if r == "" && !emptyIsLocal {
		// agent_delegate reads an omitted route as "auto" (delegate.RunWith), which
		// may place the contract on another node's browser: name local explicitly.
		return `allow_browse requires route "local" (an omitted route means auto here, which may place the run on another node's browser)`
	}
	switch {
	case r != "" && r != "local":
		return fmt.Sprintf("allow_browse requires route \"local\" (got %q): the browse tool drives this machine's own browser", r)
	case !cfg.AgentAllowBrowse:
		return "this node does not open the browse door (agent_allow_browse is false)"
	case !cfg.BrowseConfigured():
		return "the browse lane is not configured on this machine (browse_python, browse_script and a loopback browse_decision_url; ADR 0060)"
	case len(hosts) == 0:
		return "allow_browse needs a non-empty browse_hosts list on an agent door"
	}
	return ""
}

// doorAuditFor is the broker audit trail this agent door hands Build (register
// SF-02): with audit_all_doors off (the default) a run without browse builds
// exactly as before; warn attaches an advisory trail, enforce an enforcing one, and
// a browse run keeps the enforcing trail its grant requires in every mode.
func doorAuditFor(cfg config.Config, allowBrowse bool) agent.DoorAuditPlan {
	return agent.DoorAudit(cfg.AuditAllDoorsMode(), allowBrowse, cfg.BaseDir())
}

// handleBrowse — offload_browse (ADR 0060). The pipeline validates everything before
// the sidecar starts; this door only refuses a route the lane cannot honour (there is
// one operator browser, on this machine) and never forwards `unattended`: the attended
// MCP door is the one place allow_labels may lift the deny-list.
func (s *Server) handleBrowse(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	var in struct {
		URL         string   `json:"url"`
		Goal        string   `json:"goal"`
		MaxActions  int      `json:"max_actions"`
		AllowHosts  []string `json:"allow_hosts"`
		AllowLabels []string `json:"allow_labels"`
		Capture     []string `json:"capture"`
		Route       string   `json:"route"`
	}
	if bad := parseArgs(req.Params.Arguments, &in); bad != nil {
		return bad, nil
	}
	if in.Route != "" && in.Route != "local" {
		return jsonResult(map[string]any{"deferred": true,
			"reason": fmt.Sprintf("browse: BAD_INPUT: route %q — the lane drives this machine's own browser, so route must be local", in.Route)})
	}
	params := map[string]any{"url": in.URL, "goal": in.Goal}
	if in.MaxActions != 0 {
		params["max_actions"] = in.MaxActions
	}
	if len(in.AllowHosts) > 0 {
		params["allow_hosts"] = in.AllowHosts
	}
	if len(in.AllowLabels) > 0 {
		params["allow_labels"] = in.AllowLabels
	}
	if len(in.Capture) > 0 {
		params["capture"] = in.Capture
	}
	return result(s.p.Run(ctx, core.Request{Task: core.TaskBrowse, Door: "offload_browse", Params: params}))
}

func (s *Server) handleNIM(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	var in struct {
		Prompt      string  `json:"prompt"`
		Model       string  `json:"model"`
		System      string  `json:"system"`
		Base        string  `json:"base"`
		MaxTokens   int     `json:"max_tokens"`
		Temperature float64 `json:"temperature"`
		ListModels  bool    `json:"list_models"`
	}
	if bad := parseArgs(req.Params.Arguments, &in); bad != nil {
		return bad, nil
	}
	// defer-not-crash: defend against an empty prompt even though the schema marks it required.
	if !in.ListModels && in.Prompt == "" {
		return jsonResult(map[string]any{"deferred": true, "reason": "empty prompt"})
	}
	cfg := s.p.Cfg()
	base := in.Base
	if base == "" {
		base = cfg.NIMEndpoint
	}
	// The base allowlist (security standard L5, register S-30): a caller-named
	// base outside NVIDIA's hosted API, nim_endpoint and nim_bases is refused
	// under nim_base_policy "enforce"; under "audit" (the default) the call runs,
	// the result says it would have been refused, and a would-refuse row is
	// appended for the promotion decision (ADR 0067).
	basePolicy := ""
	if in.Base != "" {
		if ok, why := nimclient.BaseAllowed(in.Base, cfg.NIMEndpoint, cfg.NIMBases); !ok {
			mode := "audit"
			if cfg.NIMBaseEnforced() {
				mode = "enforce"
			}
			// The row goes to the machine-wide state root the GPU lease uses:
			// state_dir, else LOCAL_OFFLOAD_STATE_DIR, else the platform default.
			// Reading cfg.StateDir alone dropped every row on hosts that leave
			// state_dir unset (SF-05).
			var auditErr error
			if root, rerr := gpulease.ResolveStateRoot(cfg.StateDir); rerr != nil {
				auditErr = rerr
			} else {
				auditErr = appendNIMBaseAudit(root, in.Base, why, mode)
			}
			if mode == "enforce" {
				return jsonResult(map[string]any{"deferred": true, "defer_class": string(core.DeferClassConfig),
					"reason": "offload_nim base refused (nim_base_policy enforce): " + why + "; add it to nim_bases if it is a NIM you run"})
			}
			basePolicy = "audit: this base would be refused under nim_base_policy enforce (" + why + ")"
			if auditErr != nil {
				basePolicy += "; the would-refuse row was not written: " + auditErr.Error()
			}
		}
	}
	key := nimclient.KeyForBase(base) // env key only for NVIDIA hosts; never transmitted to a non-NVIDIA base
	// defer-not-crash: a missing key on the hosted endpoint is a clean defer, not an error.
	if key == "" && nimclient.IsHostedNVIDIA(base) {
		return jsonResult(map[string]any{"deferred": true, "reason": "NVIDIA_API_KEY (or NGC_API_KEY) not set in the MCP server env — required for the hosted NIM endpoint; a self-hosted NIM via base is keyless"})
	}
	timeout := time.Duration(cfg.NIMTimeoutSec) * time.Second
	if timeout <= 0 {
		timeout = 120 * time.Second
	}
	client := nimclient.New(base, key, timeout)
	if in.ListModels {
		ids, err := client.ListModels(ctx)
		if err != nil {
			return jsonResult(withBasePolicy(map[string]any{"deferred": true, "reason": err.Error()}, basePolicy))
		}
		return jsonResult(withBasePolicy(map[string]any{"models": ids, "count": len(ids), "endpoint": base}, basePolicy))
	}
	model := in.Model
	if model == "" {
		model = cfg.NIMModel
	}
	maxTok := in.MaxTokens
	if maxTok == 0 {
		maxTok = cfg.NIMMaxTokens
	}
	res, err := client.Chat(ctx, model, in.System, in.Prompt, maxTok, in.Temperature)
	if err != nil {
		return jsonResult(withBasePolicy(map[string]any{"deferred": true, "reason": err.Error()}, basePolicy))
	}
	return jsonResult(withBasePolicy(map[string]any{
		"model":             res.Model,
		"content":           res.Content,
		"reasoning_content": res.ReasoningContent,
		"tokens_in":         res.TokensIn,
		"tokens_out":        res.TokensOut,
		"truncated":         res.Truncated,
	}, basePolicy))
}

// withBasePolicy adds the audit-mode note (S-30) to an offload_nim result when
// the base was outside the allowlist.
func withBasePolicy(out map[string]any, note string) map[string]any {
	if note != "" {
		out["base_policy"] = note
	}
	return out
}

// appendNIMBaseAudit appends one would-refuse (or refuse) row to
// <stateDir>/nim-base-audit.jsonl: the counted data a promotion from audit to
// enforce needs (ADR 0067). Only the base's scheme, host and port are kept —
// never the prompt, never a path or query that could carry data.
func appendNIMBaseAudit(stateDir, base, why, mode string) error {
	if strings.TrimSpace(stateDir) == "" {
		return fmt.Errorf("no state_dir")
	}
	host := base
	if u, err := url.Parse(strings.TrimSpace(base)); err == nil && u.Host != "" {
		host = u.Scheme + "://" + u.Host
	}
	row, err := json.Marshal(map[string]any{"ts": time.Now().UTC().Format(time.RFC3339), "mode": mode, "base": host, "why": why})
	if err != nil {
		return err
	}
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(filepath.Join(stateDir, "nim-base-audit.jsonl"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	_, werr := f.Write(append(row, '\n'))
	cerr := f.Close()
	if werr != nil {
		return werr
	}
	return cerr
}
