package pipeline

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/dmmdea/offload-harness/internal/agent"
	"github.com/dmmdea/offload-harness/internal/config"
	"github.com/dmmdea/offload-harness/internal/core"
)

func TestNewLoopFleetDelegateGating(t *testing.T) {
	cfgWithRemote := config.Config{DelegateRemotes: []string{"http://remote.local:18811"}}

	if fn := NewLoopFleetDelegate(cfgWithRemote, 1, 60*time.Second, nil); fn != nil {
		t.Fatal("expected nil FleetDelegateFunc when depth != 0")
	}
	if fn := NewLoopFleetDelegate(config.Config{}, 0, 60*time.Second, nil); fn != nil {
		t.Fatal("expected nil FleetDelegateFunc when DelegateRemotes is empty")
	}
	if fn := NewLoopFleetDelegate(cfgWithRemote, 0, 60*time.Second, nil); fn == nil {
		t.Fatal("expected non-nil FleetDelegateFunc for depth == 0 with configured remote")
	}
}

func TestBuildLoopFleetContractsOriginDepth(t *testing.T) {
	schema := json.RawMessage(`{"type":"object","properties":{"heading":{"type":"string"}},"required":["heading"]}`)
	docs := []core.ContextDoc{{Name: "CHANGELOG.md", Text: "# Changelog\n"}}

	contracts := buildLoopFleetContracts([]agent.FleetSubtask{{
		Goal:         "return the top heading",
		Context:      docs,
		OutputSchema: schema,
	}}, 45*time.Second)

	if len(contracts) != 1 {
		t.Fatalf("got %d contracts, want 1", len(contracts))
	}
	c := contracts[0]
	if c.Depth != 0 {
		t.Fatalf("Depth = %d, want 0 so sender origin-hop gate admits the contract", c.Depth)
	}
	if c.Door != "in_loop_fleet" {
		t.Fatalf("Door = %q, want %q", c.Door, "in_loop_fleet")
	}
	if c.SchemaVersion != core.AgentWireSchemaVersion {
		t.Fatalf("SchemaVersion = %d, want %d", c.SchemaVersion, core.AgentWireSchemaVersion)
	}
	if c.TimeoutSec != 45 {
		t.Fatalf("TimeoutSec = %d, want 45 (capped to wall)", c.TimeoutSec)
	}
	if len(c.Context) != 1 || c.Context[0].Name != "CHANGELOG.md" {
		t.Fatalf("Context not preserved: %+v", c.Context)
	}
	if string(c.OutputSchema) != string(schema) {
		t.Fatalf("OutputSchema not preserved: got %s want %s", c.OutputSchema, schema)
	}

	// Default wall stays untouched when wall exceeds AgentTimeoutSecDefault.
	wide := buildLoopFleetContracts([]agent.FleetSubtask{{Goal: "g", OutputSchema: schema}}, 24*time.Hour)
	if wide[0].TimeoutSec != core.AgentTimeoutSecDefault {
		t.Fatalf("TimeoutSec = %d, want default %d", wide[0].TimeoutSec, core.AgentTimeoutSecDefault)
	}
}
