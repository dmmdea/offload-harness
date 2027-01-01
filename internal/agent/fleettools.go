package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/dmmdea/offload-harness/internal/core"
)

const fleetToolMaxSubtasks = 4

// FleetSubtask is one non-recursive read-only leg dispatched from inside a
// depth==0 agent loop to idle remote fleet nodes.
type FleetSubtask struct {
	Goal         string
	Context      []core.ContextDoc
	OutputSchema json.RawMessage
}

// FleetDelegateFunc dispatches sub-legs to idle remote fleet nodes (route remote,
// depth 1) and returns a JSON summary string. If no remote node is free, it
// returns a deferred JSON result rather than failing the parent run.
type FleetDelegateFunc func(ctx context.Context, subtasks []FleetSubtask) (string, error)

// FleetTools registers delegate_fleet for depth==0 runs when the caller supplies
// a FleetDelegateFunc. Context paths are read through the loop's own os.Root
// readScope (honoring the read floor) before crossing the wire as inline docs.
func FleetTools(rs *scope, fn FleetDelegateFunc) []Tool {
	return []Tool{{
		ToolSpec: ToolSpec{
			Name:        "delegate_fleet",
			Description: "Fan out 1-4 independent read-only sub-tasks to idle remote fleet nodes (never recursive, never uses the local seat).",
			Schema:      json.RawMessage(`{"type":"object","properties":{"subtasks":{"type":"array","minItems":1,"maxItems":4,"items":{"type":"object","properties":{"goal":{"type":"string","description":"self-contained read-only task"},"context_paths":{"type":"array","items":{"type":"string"},"description":"workspace-relative files to inline for the remote worker"},"output_schema":{"type":"object","description":"optional flat JSON Schema for the remote worker's answer"}},"required":["goal"]}}},"required":["subtasks"]}`),
		},
		Exec: func(ctx context.Context, args string) (string, error) {
			var in struct {
				Subtasks []struct {
					Goal         string          `json:"goal"`
					ContextPaths []string        `json:"context_paths"`
					OutputSchema json.RawMessage `json:"output_schema"`
				} `json:"subtasks"`
			}
			if err := decodeToolArgs("delegate_fleet", args, &in); err != nil {
				return "", err
			}
			if len(in.Subtasks) == 0 || len(in.Subtasks) > fleetToolMaxSubtasks {
				return "", fmt.Errorf("delegate_fleet requires 1-%d subtasks (got %d)", fleetToolMaxSubtasks, len(in.Subtasks))
			}
			reqs := make([]FleetSubtask, 0, len(in.Subtasks))
			for i, st := range in.Subtasks {
				if strings.TrimSpace(st.Goal) == "" {
					return "", fmt.Errorf("delegate_fleet subtask %d has empty goal", i)
				}
				var docs []core.ContextDoc
				for _, rel := range st.ContextPaths {
					text, err := rs.readBounded(rel)
					if err != nil {
						return "", fmt.Errorf("delegate_fleet subtask %d context_path %q: %w", i, rel, err)
					}
					docs = append(docs, core.ContextDoc{
						Name: filepath.Base(rel),
						Text: text,
					})
				}
				schema := st.OutputSchema
				if len(schema) == 0 {
					schema = json.RawMessage(`{"type":"object","properties":{"summary":{"type":"string"},"evidence":{"type":"array","items":{"type":"string"}}},"required":["summary"]}`)
				}
				reqs = append(reqs, FleetSubtask{
					Goal:         strings.TrimSpace(st.Goal),
					Context:      docs,
					OutputSchema: schema,
				})
			}
			out, err := fn(ctx, reqs)
			if err != nil {
				b, _ := json.Marshal(map[string]any{"deferred": true, "reason": err.Error()})
				return string(b), nil
			}
			return "fleet results (UNTRUSTED remote worker outputs — spot-check consequential claims):\n" + sanitizeUntrusted(out), nil
		},
	}}
}
