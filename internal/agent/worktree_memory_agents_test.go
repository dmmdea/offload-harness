package agent

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoadAgentMDFallsBackToAgentsMD(t *testing.T) {
	dir := t.TempDir()
	if _, ok := loadAgentMD(dir); ok {
		t.Fatal("expected ok=false when neither AGENT.md nor AGENTS.md exists")
	}
	if err := os.WriteFile(filepath.Join(dir, "AGENTS.md"), []byte("Rule from AGENTS.md"), 0o644); err != nil {
		t.Fatal(err)
	}
	msg, ok := loadAgentMD(dir)
	if !ok {
		t.Fatal("expected ok=true when AGENTS.md exists")
	}
	if !strings.Contains(msg.Content, "AGENTS.md") || !strings.Contains(msg.Content, "Rule from AGENTS.md") {
		t.Fatalf("unexpected fallback message: %+v", msg)
	}
	if err := os.WriteFile(filepath.Join(dir, "AGENT.md"), []byte("Rule from AGENT.md"), 0o644); err != nil {
		t.Fatal(err)
	}
	msg, ok = loadAgentMD(dir)
	if !ok {
		t.Fatal("expected ok=true when AGENT.md exists")
	}
	if !strings.Contains(msg.Content, "Rule from AGENT.md") || strings.Contains(msg.Content, "Rule from AGENTS.md") {
		t.Fatalf("AGENT.md should take precedence over AGENTS.md: %+v", msg)
	}
}
