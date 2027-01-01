package agent

import (
	"context"
	"strings"
	"testing"
)

func TestNotesToolsRoundTripAndCap(t *testing.T) {
	dir := t.TempDir()
	key := ProjectKey(filepathCleanExample())
	if !isSafeProjectKey(key) {
		t.Fatalf("unsafe key: %q", key)
	}
	// Deterministic across slashes/case.
	if key != ProjectKey("/tmp/My-Repo") {
		t.Fatalf("ProjectKey not deterministic: %q vs %q", key, ProjectKey("/tmp/My-Repo"))
	}

	tools, err := NotesTools(dir, key)
	if err != nil {
		t.Fatalf("NotesTools: %v", err)
	}
	byName := map[string]Tool{}
	for _, tool := range tools {
		byName[tool.Name] = tool
	}

	empty, err := byName["read_project_notes"].Exec(context.Background(), `{}`)
	if err != nil {
		t.Fatalf("read empty: %v", err)
	}
	if !strings.Contains(empty, "no saved notes") {
		t.Fatalf("unexpected empty message: %s", empty)
	}

	if _, err := byName["save_project_note"].Exec(context.Background(), `{"note":"first fact"}`); err != nil {
		t.Fatalf("save first: %v", err)
	}
	if _, err := byName["save_project_note"].Exec(context.Background(), `{"note":"second fact"}`); err != nil {
		t.Fatalf("save second: %v", err)
	}
	got, err := byName["read_project_notes"].Exec(context.Background(), `{}`)
	if err != nil {
		t.Fatalf("read after append: %v", err)
	}
	if !strings.Contains(got, "- first fact") || !strings.Contains(got, "- second fact") {
		t.Fatalf("missing appended notes: %s", got)
	}

	if _, err := byName["save_project_note"].Exec(context.Background(), `{"note":"consolidated","replace":true}`); err != nil {
		t.Fatalf("save replace: %v", err)
	}
	got, err = byName["read_project_notes"].Exec(context.Background(), `{}`)
	if err != nil {
		t.Fatalf("read after replace: %v", err)
	}
	if strings.Contains(got, "first fact") || !strings.Contains(got, "consolidated") {
		t.Fatalf("replace did not overwrite: %s", got)
	}

	huge := strings.Repeat("x", projectNotesMaxBytes+10)
	res, err := byName["save_project_note"].Exec(context.Background(), `{"note":"`+huge+`","replace":true}`)
	if err != nil {
		t.Fatalf("save huge returned err: %v", err)
	}
	if !strings.HasPrefix(res, "NOT saved:") {
		t.Fatalf("expected cap refusal, got: %s", res)
	}

	if _, err := NotesTools(dir, "../escape"); err == nil {
		t.Fatal("expected unsafe projectKey error")
	}
}

func filepathCleanExample() string { return "/tmp/my-repo" }
