package fleetnode

import (
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dmmdea/offload-harness/internal/callscope"
	"github.com/dmmdea/offload-harness/internal/config"
)

// Wave 4 earned security contract test:
//  1. Every work/data POST door (compose-project, media-job, kvslot save/restore,
//     queue submit) enforces fleet_admit_scopes (403 scope_not_admitted) for
//     missing or disallowed scopes while admitting allowed scopes.
//  2. Closed opt-in doors (compose-project, media-job) check bearer auth BEFORE
//     door admissibility when fleet_auth_token is configured (401 before 403),
//     preventing unauthenticated feature enumeration.
func TestAllWorkDoorsEnforceCallerScopeAndAuthBeforeFeatureToggle(t *testing.T) {
	cfg := config.Config{
		FleetAuthToken:       "tok",
		FleetAdmitScopes:     []string{callscope.Personal},
		FleetComposeProjects: true,
		FleetMediaInputs:     true,
		MediaDir:             t.TempDir(),
		ComposeCacheDir:        t.TempDir(),
		ComposeScript:          "render/compose-hyperframes.mjs",
		HyperframesDir:         "/opt/offload/hyperframes",
		HyperframesBrowserPath: "/opt/offload/hyperframes/chs",
		ImageGenScript:         "render/comfy-generate.mjs",
		Endpoint:             "http://127.0.0.1:1/v1/chat/completions",
	}
	s := New(&fakeRunner{}, NewJobs(time.Minute, 16), Options{
		Cfg:              cfg,
		LoopbackListener: true,
		KVSlotDir:        t.TempDir(),
	})
	q, err := s.EnableQueueHost(filepath.Join(t.TempDir(), "queue.db"))
	if err != nil {
		t.Fatalf("EnableQueueHost: %v", err)
	}
	t.Cleanup(func() { _ = q.Close() })

	authWrongScope := map[string]string{
		"Authorization":  "Bearer tok",
		callscope.Header: callscope.Business,
	}
	authNoScope := map[string]string{
		"Authorization": "Bearer tok",
	}

	doors := []struct {
		name string
		path string
		body string
	}{
		{"compose-project", ComposeProjectPath, `{}`},
		{"media-job", MediaJobPath, `{}`},
		{"kvslot save", KVSlotSavePath, `{}`},
		{"kvslot restore", KVSlotRestorePath, `{}`},
		{"queue submit", "/fleet/queue/submit", `{"job_id":"j1","task_type":"agent"}`},
	}

	for _, d := range doors {
		for label, hdr := range map[string]map[string]string{
			"business scope": authWrongScope,
			"missing scope":  authNoScope,
		} {
			rec := do(t, s, http.MethodPost, d.path, d.body, hdr)
			if rec.Code != http.StatusForbidden {
				t.Errorf("%s (%s): status = %d, want 403; body=%s", d.name, label, rec.Code, rec.Body.String())
				continue
			}
			if !strings.Contains(rec.Body.String(), "scope_not_admitted") {
				t.Errorf("%s (%s): body = %q, want scope_not_admitted", d.name, label, rec.Body.String())
			}
		}
	}

	// Admitted scope passes the scope gate (reaching body validation or acceptance).
	admittedHdr := map[string]string{
		"Authorization":  "Bearer tok",
		callscope.Header: callscope.Personal,
	}
	if rec := do(t, s, http.MethodPost, "/fleet/queue/submit", `{"job_id":"j-ok","task_type":"agent","payload":{},"timeout_sec":30}`, admittedHdr); rec.Code != http.StatusAccepted {
		t.Errorf("queue submit (personal scope): status = %d, want 202; body=%s", rec.Code, rec.Body.String())
	}

	// Auth before feature-toggle check: closed compose-project and media-job doors
	// return 401 (not 403) to unauthenticated callers when fleet_auth_token is set.
	closedCfg := cfg
	closedCfg.FleetComposeProjects = false
	closedCfg.FleetMediaInputs = false
	closed := New(&fakeRunner{}, NewJobs(time.Minute, 16), Options{Cfg: closedCfg, LoopbackListener: true})
	for _, path := range []string{ComposeProjectPath, MediaJobPath} {
		if rec := do(t, closed, http.MethodPost, path, `{}`, nil); rec.Code != http.StatusUnauthorized {
			t.Errorf("closed %s without bearer: status = %d, want 401 (auth before feature toggle)", path, rec.Code)
		}
		if rec := do(t, closed, http.MethodPost, path, `{}`, admittedHdr); rec.Code != http.StatusForbidden {
			t.Errorf("closed %s with valid bearer: status = %d, want 403 (door closed)", path, rec.Code)
		}
	}
}
