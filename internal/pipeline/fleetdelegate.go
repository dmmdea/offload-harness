package pipeline

import (
	"context"
	"encoding/json"
	"time"

	"github.com/dmmdea/offload-harness/internal/agent"
	"github.com/dmmdea/offload-harness/internal/config"
	"github.com/dmmdea/offload-harness/internal/core"
	"github.com/dmmdea/offload-harness/internal/delegate"
)

// NewLoopFleetDelegate returns a FleetDelegateFunc for depth==0 runs when the
// box has at least one configured remote fleet node. Sub-tasks are always sent
// with route "remote", Priority -1 (sheddable: take idle fleet capacity only),
// and never touch this box's local seat. Outgoing contracts carry Depth 0 so the
// sender-side origin-hop gate in internal/delegate/gate.go accepts them; the
// receiving node unconditionally derives max(1, wireDepth) in
// internal/fleetnode/tasks.go so remote workers always run non-recursively
// without delegate_fleet registered.
func NewLoopFleetDelegate(cfg config.Config, depth int, wall time.Duration, rescue delegate.RescueFunc) agent.FleetDelegateFunc {
	if depth != 0 || len(cfg.DelegateRemotes) == 0 {
		return nil
	}
	return func(ctx context.Context, subtasks []agent.FleetSubtask) (string, error) {
		contracts := buildLoopFleetContracts(subtasks, wall)
		results, sum, err := delegate.RunWith(ctx, cfg, nil, contracts, "remote", nil, &delegate.RunOptions{
			Priority:       -1, // sheddable: use idle remote capacity only
			PinNeedsReason: false,
			Rescue:         rescue,
			RosterOnly:     true,
		})
		if err != nil {
			return "", err
		}
		out, mErr := json.Marshal(map[string]any{
			"summary": sum,
			"results": results,
		})
		if mErr != nil {
			return "", mErr
		}
		return string(out), nil
	}
}

func buildLoopFleetContracts(subtasks []agent.FleetSubtask, wall time.Duration) []core.AgentContract {
	contracts := make([]core.AgentContract, 0, len(subtasks))
	timeoutSec := core.AgentTimeoutSecDefault
	if wall > 0 {
		if s := int(wall / time.Second); s > 0 && s < timeoutSec {
			timeoutSec = s
		}
	}
	for _, st := range subtasks {
		contracts = append(contracts, core.AgentContract{
			SchemaVersion: core.AgentWireSchemaVersion,
			Goal:          st.Goal,
			Context:       st.Context,
			OutputSchema:  st.OutputSchema,
			MaxSteps:      core.AgentMaxStepsDefault,
			TimeoutSec:    timeoutSec,
			// Origin contract: sender gate (internal/delegate/gate.go) only allows
			// Depth==0 to travel; the receiver (internal/fleetnode/tasks.go) always
			// clamps effective depth to max(1, wireDepth) so no recursion occurs.
			Depth: 0,
			Door:  "in_loop_fleet",
		})
	}
	return contracts
}
