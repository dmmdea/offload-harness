package seatload

import (
	"strings"
	"testing"
)

func TestParseInflightHandlesTimestampsAndQuotedLabelSpaces(t *testing.T) {
	body := strings.Join([]string{
		`# HELP vllm:num_requests_running Number of requests currently running on GPU.`,
		`# TYPE vllm:num_requests_running gauge`,
		// Trailing Prometheus sample timestamp must not be parsed as the gauge value.
		`vllm:num_requests_running{model_name="qwen 3.8 \"coder\""} 2.0 1733590000123`,
		`vllm:num_requests_waiting{model_name="qwen 3.8"} 1 1733590000456`,
		// Tab separator and no labels.
		"llamacpp:requests_processing\t3\t1733590000789",
		// Counter sharing prefix must be ignored.
		`vllm:num_requests_running_total{model_name="qwen"} 999 1733590000999`,
	}, "\n")
	if got := ParseInflight(strings.NewReader(body)); got != 6 {
		t.Fatalf("ParseInflight = %d, want 6", got)
	}
}
