package fleetnode

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dmmdea/offload-harness/internal/config"
)

func TestJobsExecuteRecoversPanicAndFreesSlot(t *testing.T) {
	jobs := NewJobs(time.Minute, 1)
	defer jobs.DrainAndStop(time.Second)

	jobs.Accept("panic-1", func(context.Context) (json.RawMessage, error) {
		panic("boom-worker")
	})
	v, ok := jobs.WaitTerminal(context.Background(), "panic-1", 5*time.Second)
	if !ok || v.State != JobError || !strings.Contains(v.Error, "job panicked: boom-worker") {
		t.Fatalf("panic job view = (%+v, %v), want JobError with panic detail", v, ok)
	}

	// Verify the concurrency slot was freed and a subsequent job runs cleanly.
	jobs.Accept("ok-2", func(context.Context) (json.RawMessage, error) {
		return json.RawMessage(`{"ok":true}`), nil
	})
	v2, ok := jobs.WaitTerminal(context.Background(), "ok-2", 5*time.Second)
	if !ok || v2.State != JobDone {
		t.Fatalf("follow-up job after panic = (%+v, %v), want JobDone", v2, ok)
	}
}

func TestHandleMediaRejectsSubdirectoryAndWithoutPrivateFieldsStripsEditRecipes(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "subdir"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "ok.png"), []byte("png"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	cfg.MediaDir = dir
	s, _ := newTestServer(t, cfg, &inputRunner{}, nil)

	req := httptest.NewRequest(http.MethodGet, "/fleet/media/subdir", nil)
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("GET /fleet/media/subdir = %d, want 404 (must not list directories)", rec.Code)
	}

	req2 := httptest.NewRequest(http.MethodGet, "/fleet/media/ok.png", nil)
	rec2 := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("GET /fleet/media/ok.png = %d, want 200", rec2.Code)
	}

	p := healthPayload{
		EditRecipes: []ImageRecipeHealth{{Name: "edit-test"}},
	}
	stripped := p.withoutPrivateFields()
	if stripped.EditRecipes != nil {
		t.Fatalf("withoutPrivateFields kept EditRecipes: %+v", stripped.EditRecipes)
	}
}
