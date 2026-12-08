package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/dmmdea/offload-harness/internal/backendchain"
	"github.com/dmmdea/offload-harness/internal/config"
)

// strictSwap is the llama-swap of a default-mode `doctor` run: it answers what doctor and the backends
// section may read (/health, /v1/models, /running, a loaded seat's own /health) and FAILS THE TEST on
// anything else, a completion and /upstream in particular, because either would load a model.
type strictSwap struct {
	t   *testing.T
	srv *httptest.Server

	mu              sync.Mutex
	ids             []string
	running         map[string]string
	allowCompletion bool
	requests        []string
	completions     []map[string]any
}

func newStrictSwap(t *testing.T, ids []string) *strictSwap {
	t.Helper()
	f := &strictSwap{t: t, ids: ids, running: map[string]string{}}
	f.srv = httptest.NewServer(http.HandlerFunc(f.handle))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *strictSwap) handle(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests = append(f.requests, r.Method+" "+r.URL.Path)
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/health":
		w.WriteHeader(http.StatusOK)
	case r.Method == http.MethodGet && r.URL.Path == "/v1/models":
		var rows []string
		for _, id := range f.ids {
			rows = append(rows, fmt.Sprintf(`{"id":%q,"object":"model"}`, id))
		}
		fmt.Fprintf(w, `{"object":"list","data":[%s]}`, strings.Join(rows, ","))
	case r.Method == http.MethodGet && r.URL.Path == "/running":
		var rows []string
		for id, st := range f.running {
			rows = append(rows, fmt.Sprintf(`{"model":%q,"state":%q,"proxy":%q}`, id, st, f.srv.URL+"/seat/"+id))
		}
		fmt.Fprintf(w, `{"running":[%s]}`, strings.Join(rows, ","))
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/seat/") && strings.HasSuffix(r.URL.Path, "/health"):
		w.WriteHeader(http.StatusOK)
	case f.allowCompletion && r.Method == http.MethodPost && r.URL.Path == "/v1/chat/completions":
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.completions = append(f.completions, body)
		fmt.Fprint(w, `{"choices":[{"message":{"content":"ok"},"finish_reason":"length"}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`)
	default:
		f.t.Errorf("forbidden request to llama-swap: %s %s - a default-mode doctor must load nothing and never send a completion", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusInternalServerError)
	}
}

func (f *strictSwap) completionCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.completions)
}

// doctorBackendsConfig writes a config bound to the fake and isolates everything a doctor run would
// otherwise read from the machine it runs on (the installer's manifest, the OS drive audit).
func doctorBackendsConfig(t *testing.T, endpoint string) string {
	t.Helper()
	t.Setenv("OFFLOAD_HOME", t.TempDir())
	oldDrive := doctorOSDrive
	doctorOSDrive = func() string { return "" }
	t.Cleanup(func() { doctorOSDrive = oldDrive })
	p := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(p, []byte(`{"endpoint": "`+endpoint+`"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

// TestDoctorHelpListsEveryFlag: `doctor -h` names --probe-completion (the only door to a completion,
// which can load a seat) next to --config, in every spelling of help, and does not run doctor.
func TestDoctorHelpListsEveryFlag(t *testing.T) {
	for _, h := range []string{"-h", "-help", "--help"} {
		var b strings.Builder
		if !doctorHelp([]string{h}, &b) {
			t.Fatalf("%s must be answered as help", h)
		}
		// each flag is declared by exactly its name, on a flag line of its own: the usage line names
		// "--config FILE" and "--probe-completion" whether or not the flag set declares them
		for _, name := range []string{"config", "probe-completion"} {
			if !declaresFlag(b.String(), name) {
				t.Errorf("%s output declares no -%s flag line:\n%s", h, name, b.String())
			}
		}
		for _, want := range []string{"usage: local-offload doctor", "CAN LOAD one idle seat", "never loads a seat over a running one"} {
			if !strings.Contains(b.String(), want) {
				t.Errorf("%s output lacks %q:\n%s", h, want, b.String())
			}
		}
	}
	var b strings.Builder
	for _, args := range [][]string{nil, {"--config", "c.json"}, {"--probe-completion"}, {"--config", "-h"}, {"--no-such-flag"}} {
		if doctorHelp(args, &b) {
			t.Errorf("%v is not a request for help", args)
		}
	}
	if b.Len() != 0 {
		t.Errorf("nothing is printed when help was not asked: %q", b.String())
	}
	out := captureStdout(t, func() {
		if err := runDoctorBackends([]string{"-h"}); err != nil {
			t.Errorf("help is not a failure: %v", err)
		}
	})
	if out != "" {
		t.Errorf("help must not run the checks or the backends section, stdout was:\n%s", out)
	}
}

// declaresFlag reports whether usage text declares a flag by name the way flag.PrintDefaults prints one: a
// line of its own ("  -name" for a bool, "  -name string" for the rest). The usage line, which names
// "--config FILE", is not a declaration and does not match.
func declaresFlag(usage, name string) bool {
	return regexp.MustCompile(`(?m)^\s+-` + regexp.QuoteMeta(name) + `(\s+\w+)?\s*$`).MatchString(usage)
}

// TestDoctorMistypedFlagShowsEveryFlag: a flag the verb does not know, a bool flag with a value that is not
// a bool, and a flag missing its value are all refused with the verb's own usage, which lists
// --probe-completion next to --config, and with exit status 2 like the flag package's own refusal. The
// checks never run: nothing reaches the endpoint or prints a doctor row.
func TestDoctorMistypedFlagShowsEveryFlag(t *testing.T) {
	for _, args := range [][]string{{"--bogus"}, {"--probe-completion=maybe"}, {"--config"}} {
		var err error
		out := captureStdout(t, func() { err = runDoctorBackends(args) })
		if err == nil {
			t.Errorf("%v must be refused", args)
			continue
		}
		code, text := exitStatus(err)
		if code != 2 {
			t.Errorf("%v exits %d, want 2 like any refused flag", args, code)
		}
		if !strings.Contains(text, "usage: local-offload doctor") {
			t.Errorf("%v: the refusal carries no usage:\n%s", args, text)
		}
		for _, name := range []string{"config", "probe-completion"} {
			if !declaresFlag(text, name) {
				t.Errorf("%v: the refusal's usage declares no -%s flag line:\n%s", args, name, text)
			}
		}
		if out != "" {
			t.Errorf("%v: a refused flag must not run the checks, stdout was:\n%s", args, out)
		}
	}
}

func TestSplitProbeCompletion(t *testing.T) {
	cases := []struct {
		name      string
		args      []string
		wantRest  []string
		wantProbe bool
	}{
		{"none", []string{"--config", "c.json"}, []string{"--config", "c.json"}, false},
		{"the flag, in the middle", []string{"--config", "c.json", "--probe-completion"}, []string{"--config", "c.json"}, true},
		{"single dash", []string{"-probe-completion"}, nil, true},
		{"explicit true", []string{"--probe-completion=true"}, nil, true},
		{"explicit false switches it off", []string{"--probe-completion=false"}, nil, false},
		{"a value that is not a bool is left for the flag set to refuse by name", []string{"--probe-completion=maybe"}, []string{"--probe-completion=maybe"}, false},
		{"after the terminator it is an argument, not a flag", []string{"--", "--probe-completion"}, []string{"--", "--probe-completion"}, false},
		{"a longer flag that merely starts with the name is not it", []string{"--probe-completions"}, []string{"--probe-completions"}, false},
	}
	for _, tc := range cases {
		rest, probe := splitProbeCompletion(tc.args)
		if !reflect.DeepEqual(rest, tc.wantRest) || probe != tc.wantProbe {
			t.Errorf("%s: splitProbeCompletion(%v) = %v, %v; want %v, %v", tc.name, tc.args, rest, probe, tc.wantRest, tc.wantProbe)
		}
	}
}

// TestDoctorVerbAppendsTheBackendsSectionAndLoadsNothing is the acceptance test of the active-backend report at the verb: a
// default-mode `doctor` prints the section and the llama-swap it ran against saw no completion, no
// /upstream path and no POST (strictSwap fails the test on any).
func TestDoctorVerbAppendsTheBackendsSectionAndLoadsNothing(t *testing.T) {
	srv := newStrictSwap(t, defaultAliasIDs())
	srv.running[config.Default().Model] = "ready" // one loaded seat: its own health endpoint is asked, at its own address
	path := doctorBackendsConfig(t, srv.srv.URL)
	out := captureStdout(t, func() { _ = runDoctorBackends([]string{"--config", path}) })
	if !strings.Contains(out, "health:     OK") {
		t.Fatalf("the unchanged doctor output must still be there:\n%s", out)
	}
	for _, want := range []string{"backends:   active_backend per lane and seat", "the default probe loads nothing", "  lane workhorse", "chain unknown", "probe endpoint", "probe process", "  seat " + config.Default().Model} {
		if !strings.Contains(out, want) {
			t.Errorf("the section lacks %q:\n%s", want, out)
		}
	}
	if n := srv.completionCount(); n != 0 {
		t.Errorf("%d completions without --probe-completion", n)
	}
	for _, r := range srv.requests {
		if strings.HasPrefix(r, "POST") || strings.Contains(r, "completion") || strings.Contains(r, "upstream") {
			t.Errorf("default-mode doctor made request %q", r)
		}
	}
}

// TestDoctorVerbProbeCompletionFlag: the flag is read by the verb, never reaches runDoctor's own flag
// set (which would exit on it), and runs one 1-token completion on a box where nothing is running: the one
// idle seat it may load. The strict swap does not load a seat on a completion, so every later seat is still
// idle, and each says it was not probed.
func TestDoctorVerbProbeCompletionFlag(t *testing.T) {
	srv := newStrictSwap(t, defaultAliasIDs())
	srv.allowCompletion = true
	path := doctorBackendsConfig(t, srv.srv.URL)
	out := captureStdout(t, func() { _ = runDoctorBackends([]string{"--config", path, "--probe-completion"}) })
	if n := srv.completionCount(); n != 1 {
		t.Fatalf("--probe-completion sent %d completions on an idle box, want exactly the one it may load:\n%s", n, out)
	}
	if !strings.Contains(out, "not probed: this run already sent one completion that could load a seat") {
		t.Errorf("a seat that was not probed must say so:\n%s", out)
	}
	srv.mu.Lock()
	for _, c := range srv.completions {
		if mt, _ := c["max_tokens"].(float64); mt != 1 {
			t.Errorf("max_tokens = %v, want 1", c["max_tokens"])
		}
	}
	srv.mu.Unlock()
	for _, want := range []string{"running a 1-token completion on the seats that are running", "completion probe ON", "probe completion"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
}

// TestDoctorBackendsSectionSurvivesADownEndpoint: the health probe failing must not hide the section,
// which is where an operator reads why nothing is serving.
func TestDoctorBackendsSectionSurvivesADownEndpoint(t *testing.T) {
	path := doctorBackendsConfig(t, "http://127.0.0.1:1")
	var err error
	out := captureStdout(t, func() { err = runDoctorBackends([]string{"--config", path}) })
	if err == nil || !strings.Contains(out, "health:     DOWN") {
		t.Fatalf("an unreachable endpoint must still fail doctor: %v\n%s", err, out)
	}
	if !strings.Contains(out, "  lane workhorse") || !strings.Contains(out, "none") || !strings.Contains(out, "llama-swap is unreachable") {
		t.Errorf("the section must say nothing is serving and why:\n%s", out)
	}
	if strings.Contains(out[strings.Index(out, "backends:"):], "127.0.0.1") {
		t.Errorf("a backend reason must carry no address:\n%s", out[strings.Index(out, "backends:"):])
	}
}

func TestDoctorBackendsSectionSilentOnADelegationClient(t *testing.T) {
	var b strings.Builder
	writeBackendsSection(&b, config.Config{Endpoint: "http://127.0.0.1:1"}, false)
	if b.Len() != 0 {
		t.Errorf("a box with no local model has no lane or seat to report: %q", b.String())
	}
}

func TestWriteBackendRows(t *testing.T) {
	var b strings.Builder
	writeBackendRows(&b, backendchain.Report{}, false)
	if b.Len() != 0 {
		t.Fatalf("an empty report prints nothing: %q", b.String())
	}
	rep := backendchain.Report{
		Lanes: []backendchain.Entry{{Lane: "agent", Seat: "y", ActiveBackend: "llama.cpp", BackendChain: []string{"vllm", "llama.cpp"}, BackendProbe: "process", BackendReason: "vllm seat x unavailable: not in the llama-swap roster; fell to llama.cpp seat y: idle"}},
		Seats: []backendchain.Entry{{Seat: "gemma4-e2b", ActiveBackend: "none", BackendChain: []string{"llama.cpp"}, BackendProbe: "process", BackendReason: "llama.cpp seat gemma4-e2b unavailable: not in the llama-swap roster"}},
	}
	writeBackendRows(&b, rep, false)
	for _, want := range []string{
		"backends:   active_backend per lane and seat",
		"  lane agent",
		"llama.cpp  chain vllm > llama.cpp",
		"probe process",
		"fell to llama.cpp seat y",
		"  seat gemma4-e2b",
		"none",
	} {
		if !strings.Contains(b.String(), want) {
			t.Errorf("rows lack %q:\n%s", want, b.String())
		}
	}
}

// TestTierLookupIsInstalledAndReadsTheSameTierAsTheCapacityRow: the agent lane of a box installed as a
// Strata+vLLM tier is [the tier's Strata seat, its vLLM seat, its llama.cpp fallback], through the hook
// init installs.
func TestTierLookupIsInstalledAndReadsTheSameTierAsTheCapacityRow(t *testing.T) {
	spec := tierSeat(t, "blackwell-2x16")
	cfg := capacityCfg(t, llamaEntryYAML(spec.Fallback, "1"), spec.Fallback, 0)
	installedAs(t, "blackwell-2x16")
	got, ok := tierVLLMSeat(cfg, spec.Fallback)
	if !ok || got.Engine != backendchain.EngineStrata || got.ID != "qwen4-35b-a3b-strata" ||
		got.SecondaryEngine != backendchain.EngineVLLM || got.SecondaryID != spec.ID || got.Fallback != spec.Fallback {
		t.Fatalf("tierVLLMSeat = %+v, %v; want strata qwen4-35b-a3b-strata > vllm %s > fallback %s", got, ok, spec.ID, spec.Fallback)
	}
	if _, ok := tierVLLMSeat(cfg, "some-other-seat"); ok {
		t.Error("an agent seat that is neither the tier's Strata/vLLM seat nor its fallback is not the tier's chain")
	}
	for _, l := range backendchain.PlanLanes(cfg) {
		if l.Name != "agent" {
			continue
		}
		if len(l.Chain) != 3 ||
			l.Chain[0].Seat != "qwen4-35b-a3b-strata" || l.Chain[0].Bound ||
			l.Chain[1].Seat != spec.ID || l.Chain[1].Bound ||
			l.Chain[2].Seat != spec.Fallback || !l.Chain[2].Bound {
			t.Errorf("agent chain = %+v, want [qwen4-35b-a3b-strata, %s, bound %s]", l.Chain, spec.ID, spec.Fallback)
		}
		return
	}
	t.Fatal("no agent lane planned")
}
