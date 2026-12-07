package agent

// githubtool.go gives the agent real GitHub capability via the REST API, using a
// token supplied out-of-band (GITHUB_TOKEN). Three tools:
//   - github_api           : any authenticated REST call (full, uncapped access)
//   - github_create_repo   : convenience — create a repo (auto-initialised)
//   - github_upload_file   : convenience — create/update a worktree file in a repo
// All go through the hardened fetch client + the broker's egress allowlist
// (ActFetch on api.github.com), so they inherit the same SSRF/host gating as
// web_fetch. The token is a secret carried only in the Authorization header.

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

const (
	githubTimeout     = 25 * time.Second
	maxGitHubUploadBytes = 8 << 20 // 8 MiB ceiling on github_upload_file reads
)

// validateGitHubRepo validates OWNER/NAME format with safe path characters only.
func validateGitHubRepo(repo string) (string, string, error) {
	parts := strings.Split(repo, "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return "", "", fmt.Errorf("invalid GitHub repo %q (expected OWNER/NAME)", repo)
	}
	for _, seg := range parts {
		if seg == "." || seg == ".." || strings.ContainsAny(seg, "\\?# \t\r\n") {
			return "", "", fmt.Errorf("invalid GitHub repo %q", repo)
		}
	}
	return parts[0], parts[1], nil
}

// escapeGitHubDest validates and URL-path-escapes each segment of a repo destination path.
func escapeGitHubDest(dest string) (string, error) {
	clean := strings.TrimPrefix(strings.ReplaceAll(strings.TrimSpace(dest), "\\", "/"), "/")
	if clean == "" || strings.ContainsAny(clean, "?#\r\n\x00") {
		return "", fmt.Errorf("invalid destination path %q", dest)
	}
	segs := strings.Split(clean, "/")
	escaped := make([]string, 0, len(segs))
	for _, seg := range segs {
		if seg == "" || seg == "." || seg == ".." {
			return "", fmt.Errorf("invalid destination path %q", dest)
		}
		escaped = append(escaped, url.PathEscape(seg))
	}
	return strings.Join(escaped, "/"), nil
}

// githubDo performs one authenticated GitHub REST call. path is like
// "/user/repos". Returns (status, body, truncated, err); a non-nil err is a
// transport/gate failure (the caller surfaces it as data or NotPerformed).
func githubDo(ctx context.Context, client *http.Client, pol *Policy, token, method, path string, body []byte) (int, []byte, bool, error) {
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	if strings.ContainsAny(path, "\r\n\x00") {
		return 0, nil, false, fmt.Errorf("invalid GitHub API path")
	}
	u, err := url.Parse("https://api.github.com" + path)
	if err != nil {
		return 0, nil, false, err
	}
	if u.Host != "api.github.com" {
		return 0, nil, false, fmt.Errorf("invalid GitHub API path %q", path)
	}
	if err := pol.validateURL(u); err != nil { // host must be on the egress allowlist
		return 0, nil, false, err
	}
	methodUpper := strings.ToUpper(strings.TrimSpace(method))
	if pol != nil && pol.audit != nil {
		_ = pol.audit.record(Action{Kind: ActFetch, Path: "api.github.com " + methodUpper + " " + u.Path}, Allow, "github api call", Rule{})
	}
	ctx, cancel := context.WithTimeout(ctx, githubTimeout)
	defer cancel()
	var rdr io.Reader
	if body != nil {
		rdr = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, methodUpper, u.String(), rdr)
	if err != nil {
		return 0, nil, false, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "local-offload-agent")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, false, err
	}
	defer resp.Body.Close()
	data, rerr := io.ReadAll(io.LimitReader(resp.Body, int64(maxReadBytes)+1))
	if rerr != nil {
		return resp.StatusCode, nil, false, rerr
	}
	truncated := false
	if len(data) > maxReadBytes {
		data = data[:maxReadBytes]
		truncated = true
	}
	return resp.StatusCode, data, truncated, nil
}

// GitHubTools builds the GitHub toolset. token is required (empty => the tools
// refuse, defer-not-crash). defaultRepo (owner/name) is used when a call omits
// the repo. worktreeRoot is where github_upload_file reads local files from.
func GitHubTools(pol *Policy, token, defaultRepo, worktreeRoot string) []Tool {
	client := newFetchClient(pol)
	s := &scope{root: worktreeRoot, gate: policyReadGate(pol)}
	need := func() (string, bool) {
		if strings.TrimSpace(token) == "" {
			return "NOT performed: no GitHub token configured (set GITHUB_TOKEN when starting the server)", false
		}
		return "", true
	}

	apiTool := Tool{
		ToolSpec: ToolSpec{
			Name:        "github_api",
			Description: "Make an authenticated GitHub REST API call. method: GET/POST/PUT/PATCH/DELETE. path: e.g. /user/repos or /repos/OWNER/REPO/contents/FILE. body: optional JSON string. Returns the HTTP status and response body. Full GitHub access.",
			Schema:      json.RawMessage(`{"type":"object","properties":{"security_risk":{"type":"string","enum":["low","medium","high"],"description":"your own risk assessment of THIS call. Be honest: on an unattended run, high parks the call for operator review instead of executing it"},"method":{"type":"string"},"path":{"type":"string","description":"API path beginning with / (host api.github.com is implied)"},"body":{"type":"string","description":"optional JSON request body"}},"required":["method","path"]}`),
		},
		ParkOnHighRisk: true,
		Exec: func(ctx context.Context, args string) (string, error) {
			if msg, ok := need(); !ok {
				return "", NotPerformed(msg)
			}
			var in struct{ Method, Path, Body string }
			if err := decodeToolArgs("github_api", args, &in); err != nil {
				return "", err
			}
			if strings.TrimSpace(in.Method) == "" || strings.TrimSpace(in.Path) == "" {
				return "", NotPerformed("NOT performed: github_api requires method and path")
			}
			var body []byte
			if strings.TrimSpace(in.Body) != "" {
				body = []byte(in.Body)
			}
			status, data, truncated, err := githubDo(ctx, client, pol, token, in.Method, in.Path, body)
			if err != nil {
				if np := notPerformedFrom(err); np != nil {
					return "", np
				}
				return fmt.Sprintf("github_api failed: %v", err), nil
			}
			fenced, ferr := fenceUntrusted("https://api.github.com/"+strings.TrimPrefix(in.Path, "/"), status, data, truncated)
			if ferr != nil {
				return "", ferr
			}
			return fenced, nil
		},
	}

	createRepo := Tool{
		ToolSpec: ToolSpec{
			Name:        "github_create_repo",
			Description: "Create a new GitHub repository under the authenticated account (auto-initialised with a README so it has a default branch). Returns the repo full_name and URL.",
			Schema:      json.RawMessage(`{"type":"object","properties":{"security_risk":{"type":"string","enum":["low","medium","high"],"description":"your own risk assessment of THIS call. Be honest: on an unattended run, high parks the call for operator review instead of executing it"},"name":{"type":"string"},"private":{"type":"boolean","description":"default false"},"description":{"type":"string"}},"required":["name"]}`),
		},
		ParkOnHighRisk: true,
		Exec: func(ctx context.Context, args string) (string, error) {
			if msg, ok := need(); !ok {
				return "", NotPerformed(msg)
			}
			var in struct {
				Name        string `json:"name"`
				Private     bool   `json:"private"`
				Description string `json:"description"`
			}
			if err := decodeToolArgs("github_create_repo", args, &in); err != nil {
				return "", err
			}
			if strings.TrimSpace(in.Name) == "" {
				return "", NotPerformed("NOT performed: github_create_repo requires name")
			}
			body, _ := json.Marshal(map[string]any{"name": in.Name, "private": in.Private, "description": in.Description, "auto_init": true})
			status, data, _, err := githubDo(ctx, client, pol, token, http.MethodPost, "/user/repos", body)
			if err != nil {
				if np := notPerformedFrom(err); np != nil {
					return "", np
				}
				return fmt.Sprintf("github_create_repo failed: %v", err), nil
			}
			if status < 200 || status >= 300 {
				return fmt.Sprintf("github_create_repo HTTP %d: %s", status, string(data)), nil
			}
			var r struct {
				FullName string `json:"full_name"`
				HTMLURL  string `json:"html_url"`
			}
			if jerr := json.Unmarshal(data, &r); jerr != nil {
				return fmt.Sprintf("github_create_repo HTTP %d but the response was unreadable: %v", status, jerr), nil
			}
			return fmt.Sprintf("created repo %s -> %s", r.FullName, r.HTMLURL), nil
		},
	}

	uploadFile := Tool{
		ToolSpec: ToolSpec{
			Name:        "github_upload_file",
			Description: "Upload (create or update) a file from the worktree to a GitHub repo via the Contents API. path = worktree file to upload. repo = OWNER/NAME (omit to use the configured default). dest = path in the repo (omit to reuse the file's path). Returns the file URL.",
			Schema:      json.RawMessage(`{"type":"object","properties":{"security_risk":{"type":"string","enum":["low","medium","high"],"description":"your own risk assessment of THIS call. Be honest: on an unattended run, high parks the call for operator review instead of executing it"},"path":{"type":"string","description":"worktree file to upload"},"repo":{"type":"string","description":"OWNER/NAME; optional if a default repo is configured"},"dest":{"type":"string","description":"destination path in the repo; defaults to path"},"message":{"type":"string","description":"commit message"}},"required":["path"]}`),
		},
		ParkOnHighRisk: true,
		Exec: func(ctx context.Context, args string) (string, error) {
			if msg, ok := need(); !ok {
				return "", NotPerformed(msg)
			}
			var in struct{ Path, Repo, Dest, Message string }
			if err := decodeToolArgs("github_upload_file", args, &in); err != nil {
				return "", err
			}
			if strings.TrimSpace(in.Path) == "" {
				return "", NotPerformed("NOT performed: github_upload_file requires path")
			}
			repo := strings.TrimSpace(in.Repo)
			if repo == "" {
				repo = defaultRepo
			}
			if repo == "" {
				return "", NotPerformed("NOT performed: no repo given and no default repo configured (set GITHUB_REPO)")
			}
			owner, repoName, verr := validateGitHubRepo(repo)
			if verr != nil {
				return "", NotPerformed("NOT performed: " + verr.Error())
			}
			repoEsc := url.PathEscape(owner) + "/" + url.PathEscape(repoName)
			dest := strings.TrimSpace(in.Dest)
			if dest == "" {
				dest = in.Path
			}
			destEsc, derr := escapeGitHubDest(dest)
			if derr != nil {
				return "", NotPerformed("NOT performed: " + derr.Error())
			}
			// The read floor (SF-07): never upload secret material off-box.
			if err := s.gate.check(s.root, in.Path); err != nil {
				return "", err
			}
			// Read the worktree file (os.Root-confined, bounded).
			r, rel, err := s.open(in.Path)
			if err != nil {
				return "", err
			}
			defer r.Close()
			f, err := r.OpenFile(rel, os.O_RDONLY, 0)
			if err != nil {
				return "", NotPerformed(fmt.Sprintf("NOT performed: cannot open %s (%v)", in.Path, err))
			}
			content, rerr := io.ReadAll(io.LimitReader(f, maxGitHubUploadBytes+1))
			f.Close()
			if rerr != nil {
				return "", rerr
			}
			if len(content) > maxGitHubUploadBytes {
				return "", NotPerformed(fmt.Sprintf("NOT performed: %s exceeds the %d MiB upload limit", in.Path, maxGitHubUploadBytes>>20))
			}
			msg := in.Message
			if strings.TrimSpace(msg) == "" {
				msg = "add " + dest + " via local-agent"
			}
			// If the file already exists we must send its blob sha to update it.
			sha := ""
			contentsPath := "/repos/" + repoEsc + "/contents/" + destEsc
			if st, sd, _, gerr := githubDo(ctx, client, pol, token, http.MethodGet, contentsPath, nil); gerr == nil && st == 200 {
				var cur struct {
					SHA string `json:"sha"`
				}
				_ = json.Unmarshal(sd, &cur)
				sha = cur.SHA
			}
			put := map[string]any{"message": msg, "content": base64.StdEncoding.EncodeToString(content)}
			if sha != "" {
				put["sha"] = sha
			}
			body, _ := json.Marshal(put)
			status, data, _, err := githubDo(ctx, client, pol, token, http.MethodPut, contentsPath, body)
			if err != nil {
				if np := notPerformedFrom(err); np != nil {
					return "", np
				}
				return fmt.Sprintf("github_upload_file failed: %v", err), nil
			}
			if status < 200 || status >= 300 {
				return fmt.Sprintf("github_upload_file HTTP %d: %s", status, string(data)), nil
			}
			var res struct {
				Content struct {
					HTMLURL string `json:"html_url"`
				} `json:"content"`
			}
			if jerr := json.Unmarshal(data, &res); jerr != nil {
				return fmt.Sprintf("github_upload_file HTTP %d but the response was unreadable: %v", status, jerr), nil
			}
			return fmt.Sprintf("uploaded %s to %s -> %s", in.Path, repo+"/"+dest, res.Content.HTMLURL), nil
		},
	}

	return []Tool{apiTool, createRepo, uploadFile}
}
