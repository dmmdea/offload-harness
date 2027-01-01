package agent

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSkillToolsListReadAndTraversalBlocked(t *testing.T) {
	dir := t.TempDir()
	skillDir := filepath.Join(dir, "sample-skill")
	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		t.Fatal(err)
	}
	content := "---\nname: sample-skill\ndescription: A concise test skill.\n---\n\n# Body\nFollow these steps.\n"
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	// Hidden dir and dir without SKILL.md should be skipped.
	_ = os.MkdirAll(filepath.Join(dir, ".hidden"), 0o755)
	_ = os.WriteFile(filepath.Join(dir, ".hidden", "SKILL.md"), []byte("---\nname: hidden\n---"), 0o644)
	_ = os.MkdirAll(filepath.Join(dir, "empty-dir"), 0o755)

	tools, err := SkillTools(dir)
	if err != nil {
		t.Fatalf("SkillTools: %v", err)
	}
	if len(tools) != 2 {
		t.Fatalf("got %d tools, want 2", len(tools))
	}
	byName := map[string]Tool{}
	for _, tool := range tools {
		byName[tool.Name] = tool
	}

	listed, err := byName["list_skills"].Exec(context.Background(), `{}`)
	if err != nil {
		t.Fatalf("list_skills: %v", err)
	}
	var metas []skillMeta
	if err := json.Unmarshal([]byte(listed), &metas); err != nil {
		t.Fatalf("unmarshal list_skills: %v (%s)", err, listed)
	}
	if len(metas) != 1 || metas[0].Name != "sample-skill" || metas[0].Description != "A concise test skill." {
		t.Fatalf("unexpected metas: %+v", metas)
	}

	readOut, err := byName["read_skill"].Exec(context.Background(), `{"name":"sample-skill"}`)
	if err != nil {
		t.Fatalf("read_skill: %v", err)
	}
	if !strings.Contains(readOut, "Follow these steps.") {
		t.Fatalf("read_skill missing body: %s", readOut)
	}

	if _, err := byName["read_skill"].Exec(context.Background(), `{"name":"../outside"}`); err == nil {
		t.Fatal("expected traversal skill name to fail")
	}

	pre, ok := LoadPreloadedSkills(dir, []string{"sample-skill", "missing-skill"})
	if !ok {
		t.Fatal("LoadPreloadedSkills returned ok=false")
	}
	if pre.Role != "user" || !strings.Contains(pre.Content, "Follow these steps.") {
		t.Fatalf("unexpected preloaded msg: %+v", pre)
	}
	if _, ok := LoadPreloadedSkills(dir, []string{"missing-only"}); ok {
		t.Fatal("expected ok=false when no requested skills exist")
	}
}
