package agent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestFleetToolsContextAndDefer(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "doc.txt"), []byte("hello fleet"), 0o644); err != nil {
		t.Fatal(err)
	}
	rs := &scope{root: root}

	var got []FleetSubtask
	tools := FleetTools(rs, func(_ context.Context, subs []FleetSubtask) (string, error) {
		got = subs
		return `{"results":[{"summary":"ok"}]}`, nil
	})
	if len(tools) != 1 || tools[0].Name != "delegate_fleet" {
		t.Fatalf("unexpected tools: %+v", tools)
	}

	out, err := tools[0].Exec(context.Background(), `{"subtasks":[{"goal":"summarize doc","context_paths":["doc.txt"]}]}`)
	if err != nil {
		t.Fatalf("delegate_fleet: %v", err)
	}
	if len(got) != 1 || len(got[0].Context) != 1 || got[0].Context[0].Text != "hello fleet" {
		t.Fatalf("unexpected subtasks passed: %+v", got)
	}
	if !strings.Contains(out, "UNTRUSTED") || !strings.Contains(out, `"summary":"ok"`) {
		t.Fatalf("unexpected output: %s", out)
	}

	// Backend errors return deferred JSON rather than failing the parent run.
	deferTools := FleetTools(rs, func(_ context.Context, _ []FleetSubtask) (string, error) {
		return "", errors.New("no idle remote node")
	})
	deferred, err := deferTools[0].Exec(context.Background(), `{"subtasks":[{"goal":"check"}]}`)
	if err != nil {
		t.Fatalf("expected nil error on defer, got: %v", err)
	}
	if !strings.Contains(deferred, `"deferred":true`) || !strings.Contains(deferred, "no idle remote node") {
		t.Fatalf("unexpected deferred output: %s", deferred)
	}

	// Path traversal rejected by readScope.
	if _, err := tools[0].Exec(context.Background(), `{"subtasks":[{"goal":"escape","context_paths":["../secret.txt"]}]}`); err == nil {
		t.Fatal("expected traversal context_path to fail")
	}
}
