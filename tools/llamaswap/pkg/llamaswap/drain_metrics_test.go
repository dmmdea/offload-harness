package llamaswap

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// TestUnloadDrainUsesPrometheusMetricsOnDualFormatStrataSeat pins the fix for
// dual-format engines (Strata) that return 404 on /slots, JSON on /metrics by
// default, and Prometheus text gauges only when Accept asks for text/plain or
// openmetrics. Client.Unload(Drain: true) must send the Prometheus Accept header,
// wait while vllm:num_requests_running > 0, and unload only once it reaches 0.
func TestUnloadDrainUsesPrometheusMetricsOnDualFormatStrataSeat(t *testing.T) {
	var polls atomic.Int32
	var unloaded atomic.Int32
	var sawAccept atomic.Value

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			_, _ = w.Write([]byte(`{"data":[{"id":"qwen4-35b-a3b-strata-3card"}]}`))
		case "/running":
			_, _ = w.Write([]byte(`{"running":[{"model":"qwen4-35b-a3b-strata-3card","state":"ready"}]}`))
		case "/upstream/qwen4-35b-a3b-strata-3card/slots":
			http.NotFound(w, r)
		case "/upstream/qwen4-35b-a3b-strata-3card/metrics":
			n := polls.Add(1)
			accept := r.Header.Get("Accept")
			sawAccept.Store(accept)
			if !strings.Contains(accept, "text/plain") && !strings.Contains(accept, "openmetrics") {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"num_requests_running":1}`))
				return
			}
			running := 1
			if n >= 3 {
				running = 0
			}
			w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
			fmt.Fprintf(w, "# TYPE vllm:num_requests_running gauge\nvllm:num_requests_running{model_name=\"m\"} %d.0\nvllm:num_requests_waiting{model_name=\"m\"} 0.0\n", running)
		case "/api/models/unload/qwen4-35b-a3b-strata-3card":
			unloaded.Add(1)
			w.WriteHeader(http.StatusOK)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c, err := New(srv.URL, &Options{Timeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	res, err := c.Unload(context.Background(), "qwen4-35b-a3b-strata-3card", &UnloadOpts{
		Drain:        true,
		DrainTimeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatalf("Unload with drain failed: %v", err)
	}
	if got, _ := sawAccept.Load().(string); !strings.Contains(got, "text/plain") {
		t.Fatalf("Accept header on /metrics = %q, want text/plain", got)
	}
	if res.DrainMethod != "metrics" {
		t.Fatalf("DrainMethod = %q, want metrics", res.DrainMethod)
	}
	if polls.Load() < 3 {
		t.Fatalf("expected >= 3 metrics polls while busy, got %d", polls.Load())
	}
	if unloaded.Load() != 1 {
		t.Fatalf("unload calls = %d, want 1", unloaded.Load())
	}
}

func TestUnloadDrainTimesOutAndRefusesUnloadWhenStrataMetricsStayBusy(t *testing.T) {
	var unloaded atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			_, _ = w.Write([]byte(`{"data":[{"id":"strata-seat"}]}`))
		case "/running":
			_, _ = w.Write([]byte(`{"running":[{"model":"strata-seat","state":"ready"}]}`))
		case "/upstream/strata-seat/slots":
			http.NotFound(w, r)
		case "/upstream/strata-seat/metrics":
			w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
			_, _ = w.Write([]byte("vllm:num_requests_running 1.0\nvllm:num_requests_waiting 0.0\n"))
		case "/api/models/unload/strata-seat":
			unloaded.Add(1)
			w.WriteHeader(http.StatusOK)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c, err := New(srv.URL, &Options{Timeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	res, err := c.Unload(context.Background(), "strata-seat", &UnloadOpts{
		Drain:        true,
		DrainTimeout: 400 * time.Millisecond,
	})
	if !errors.Is(err, ErrDrainTimeout) {
		t.Fatalf("err = %v, want ErrDrainTimeout", err)
	}
	if res.DrainMethod != "metrics" {
		t.Fatalf("DrainMethod = %q, want metrics", res.DrainMethod)
	}
	if unloaded.Load() != 0 {
		t.Fatalf("busy seat must not be unloaded on drain timeout, got %d unload(s)", unloaded.Load())
	}
}
