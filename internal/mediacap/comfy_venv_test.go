package mediacap

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestComfyDirRouteDetectsMissingPythonInVenv(t *testing.T) {
	dir := t.TempDir()
	// An empty .venv directory (or a broken junction) must fail as BOUND-BUT-MISSING.
	if err := os.Mkdir(filepath.Join(dir, ".venv"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("COMFY_PY", "")
	r := comfyDirRoute(dir, "", "")
	if r.State != BoundButMissing {
		t.Fatalf("state = %q (%s), want %q", r.State, r.Detail, BoundButMissing)
	}
	if !strings.Contains(r.Detail, "python") {
		t.Fatalf("detail = %q, want mention of missing python", r.Detail)
	}
}
