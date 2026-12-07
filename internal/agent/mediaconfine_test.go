package agent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestMediaAndNPUToolsConfinedToWorkspaceAndWritePolicy(t *testing.T) {
	ws := t.TempDir()
	outside := t.TempDir()
	outFile := filepath.Join(outside, "secret.png")
	if err := os.WriteFile(outFile, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	inImg := filepath.Join(ws, "photo.png")
	if err := os.WriteFile(inImg, []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	envFile := filepath.Join(ws, ".env")
	if err := os.WriteFile(envFile, []byte("TOKEN=secret"), 0o600); err != nil {
		t.Fatal(err)
	}

	called := false
	off := func(context.Context, string, string, map[string]any) (string, error) {
		called = true
		return `{"ok":true}`, nil
	}
	npu := func(context.Context, string, map[string]any) (string, error) {
		called = true
		return `{"ok":true}`, nil
	}

	// Read-only Build with agent_read_floor=enforce:
	res, err := Build(BuildConfig{
		PlannerBase: "http://127.0.0.1:1",
		Model:       "m",
		ReadRoot:    ws,
		ReadFloor:   "enforce",
		Unattended:  true,
		Offload:     off,
		NPU:         npu,
	})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Outside-root paths refused on offload_vqa, offload_ocr, offload_transcribe, and offload_face_detect.
	for _, tc := range []struct {
		tool string
		args string
	}{
		{"offload_vqa", `{"path":` + quoteJSON(outFile) + `,"question":"what?"}`},
		{"offload_vqa", `{"path":"../outside.png","question":"what?"}`},
		{"offload_ocr", `{"path":` + quoteJSON(outFile) + `}`},
		{"offload_transcribe", `{"path":` + quoteJSON(outFile) + `}`},
		{"offload_face_detect", `{"image_path":` + quoteJSON(outFile) + `}`},
		{"offload_face_detect", `{"image_path":"../outside.png"}`},
		{"offload_vqa", `{"path":".env","question":"read?"}`},
		{"offload_face_detect", `{"image_path":".env"}`},
	} {
		called = false
		tl := toolByName(t, res.Tools, tc.tool)
		if tl == nil {
			t.Fatalf("missing tool %s", tc.tool)
		}
		_, err := tl.Exec(context.Background(), tc.args)
		if err == nil {
			t.Errorf("%s(%s): expected refusal, got nil error", tc.tool, tc.args)
		}
		if called {
			t.Errorf("%s(%s): backend was invoked despite refusal", tc.tool, tc.args)
		}
	}

	// 2. File-writing NPU tools (depth, enhance_low_light, segment) refused on read-only loop.
	for _, toolName := range []string{"offload_depth", "offload_enhance_low_light", "offload_segment"} {
		called = false
		tl := toolByName(t, res.Tools, toolName)
		if tl == nil {
			t.Fatalf("missing tool %s", toolName)
		}
		_, err := tl.Exec(context.Background(), `{"image_path":"photo.png"}`)
		if err == nil || !strings.Contains(err.Error(), "write capability") {
			t.Errorf("%s on read-only loop: got err=%v, want write capability refusal", toolName, err)
		}
		if called {
			t.Errorf("%s on read-only loop: backend was invoked", toolName)
		}
	}

	// 3. With AllowWrite enabled: out_path outside worktree or under .git is refused, while new in-worktree PNG is allowed.
	resW, err := Build(BuildConfig{
		PlannerBase: "http://127.0.0.1:1",
		Model:       "m",
		ReadRoot:    ws,
		Worktree:    ws,
		AllowWrite:  true,
		Unattended:  true,
		NPU:         npu,
	})
	if err != nil {
		t.Fatal(err)
	}
	depth := toolByName(t, resW.Tools, "offload_depth")
	for _, badOut := range []string{filepath.Join(outside, "pwn.png"), "../pwn.png", ".git/hooks/post-checkout"} {
		called = false
		_, err := depth.Exec(context.Background(), `{"image_path":"photo.png","out_path":`+quoteJSON(badOut)+`}`)
		if err == nil {
			t.Errorf("offload_depth out_path=%q: expected refusal, got nil", badOut)
		}
		if called {
			t.Errorf("offload_depth out_path=%q: backend invoked despite refusal", badOut)
		}
	}
	called = false
	if _, err := depth.Exec(context.Background(), `{"image_path":"photo.png","out_path":"out/depth.png"}`); err != nil {
		t.Errorf("offload_depth valid in-worktree out_path failed: %v", err)
	}
	if !called {
		t.Error("offload_depth valid in-worktree out_path did not invoke backend")
	}
}

func TestTrailingDotHostNormalizedInRulesAndFetch(t *testing.T) {
	al, err := NewAllowlist([]string{"api.example.com"})
	if err != nil {
		t.Fatal(err)
	}
	pol := NewPolicyWithEgress(true, nil, al)
	if _, err := pol.WithRules([]Rule{{Kind: ActFetch, Glob: "api.example.com", Decision: Deny, Severity: SevHigh, Reason: "blocked"}}); err != nil {
		t.Fatal(err)
	}
	d, _ := pol.Explain(Action{Kind: ActFetch, Path: "api.example.com."})
	if d != Deny {
		t.Fatalf("trailing-dot host bypassed ActFetch deny rule: got %s, want deny", d)
	}
}

func quoteJSON(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `"`, `\"`)
	return `"` + s + `"`
}
