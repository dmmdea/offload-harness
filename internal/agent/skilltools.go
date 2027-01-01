package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
)

const (
	skillReadMaxBytes     = 64 * 1024
	skillPreloadMaxBytes  = 32 * 1024
	skillDescMaxChars     = 200
)

type skillMeta struct {
	Name        string `json:"name"`
	Description string `json:"description"`
}

// isSafeSkillName enforces a single flat directory segment so a skill name
// cannot traverse out of the configured skills root.
func isSafeSkillName(name string) bool {
	if name == "" || name == "." || name == ".." {
		return false
	}
	if strings.ContainsAny(name, "/\\:\x00") {
		return false
	}
	return true
}

// parseSkillFrontmatter pulls name and description from a SKILL.md YAML header.
func parseSkillFrontmatter(fallbackName, content string) skillMeta {
	meta := skillMeta{Name: fallbackName}
	s := strings.ReplaceAll(content, "\r\n", "\n")
	if !strings.HasPrefix(s, "---\n") {
		return meta
	}
	rest := s[4:]
	end := strings.Index(rest, "\n---")
	if end < 0 {
		return meta
	}
	header := rest[:end]
	for _, line := range strings.Split(header, "\n") {
		key, val, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		k := strings.ToLower(strings.TrimSpace(key))
		v := strings.TrimSpace(val)
		v = strings.Trim(v, `"'`)
		switch k {
		case "name":
			if v != "" {
				meta.Name = v
			}
		case "description":
			if v != "" && meta.Description == "" {
				meta.Description = v
			}
		}
	}
	if len(meta.Description) > skillDescMaxChars {
		meta.Description = clip(meta.Description, skillDescMaxChars)
	}
	return meta
}

func readSkillFile(root *os.Root, name string) (string, error) {
	if !isSafeSkillName(name) {
		return "", fmt.Errorf("invalid skill name %q: must be a single directory segment", name)
	}
	rel := name + "/SKILL.md"
	f, err := root.Open(rel)
	if err != nil {
		return "", fmt.Errorf("skill %q not found: %w", name, err)
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, skillReadMaxBytes+1))
	if err != nil {
		return "", err
	}
	if len(data) > skillReadMaxBytes {
		return string(data[:skillReadMaxBytes]) + "\n…[skill truncated at 64 KiB]", nil
	}
	return string(data), nil
}

// SkillTools exposes curated on-demand skills from skillsDir under os.Root
// confinement: list_skills and read_skill. Zero prompt bloat until loaded.
func SkillTools(skillsDir string) ([]Tool, error) {
	root, err := os.OpenRoot(skillsDir)
	if err != nil {
		return nil, fmt.Errorf("opening agent_skills_dir %q: %w", skillsDir, err)
	}
	_ = root.Close()

	return []Tool{
		{
			ToolSpec: ToolSpec{
				Name:        "list_skills",
				Description: "List curated skills available on demand (name and short description). Call read_skill to load one.",
				Schema:      json.RawMessage(`{"type":"object","properties":{}}`),
			},
			Exec: func(_ context.Context, _ string) (string, error) {
				r, err := os.OpenRoot(skillsDir)
				if err != nil {
					return "", err
				}
				defer r.Close()
				d, err := r.Open(".")
				if err != nil {
					return "", err
				}
				defer d.Close()
				entries, err := d.ReadDir(-1)
				if err != nil {
					return "", err
				}
				var out []skillMeta
				for _, e := range entries {
					if !e.IsDir() || strings.HasPrefix(e.Name(), ".") || !isSafeSkillName(e.Name()) {
						continue
					}
					body, err := readSkillFile(r, e.Name())
					if err != nil {
						continue
					}
					out = append(out, parseSkillFrontmatter(e.Name(), body))
				}
				sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
				if len(out) == 0 {
					return "(no skills available)", nil
				}
				b, err := json.MarshalIndent(out, "", "  ")
				if err != nil {
					return "", err
				}
				return string(b), nil
			},
		},
		{
			ToolSpec: ToolSpec{
				Name:        "read_skill",
				Description: "Read a curated skill's SKILL.md by name (from list_skills).",
				Schema:      json.RawMessage(`{"type":"object","properties":{"name":{"type":"string","description":"skill directory name from list_skills"}},"required":["name"]}`),
			},
			Exec: func(_ context.Context, args string) (string, error) {
				var in struct {
					Name string `json:"name"`
				}
				if err := decodeToolArgs("read_skill", args, &in); err != nil {
					return "", err
				}
				name := strings.TrimSpace(in.Name)
				r, err := os.OpenRoot(skillsDir)
				if err != nil {
					return "", err
				}
				defer r.Close()
				body, err := readSkillFile(r, name)
				if err != nil {
					return "", err
				}
				return fenceNonceTag(
					"SKILL",
					fmt.Sprintf("Skill %q — reference procedure from operator-curated skills directory.", name),
					body,
					false,
				), nil
			},
		},
	}, nil
}

// LoadPreloadedSkills reads explicitly requested skill names from skillsDir
// under os.Root confinement, capped at skillPreloadMaxBytes total. Missing
// skills are skipped with a short note so a stale name never kills the run.
func LoadPreloadedSkills(skillsDir string, names []string) (Msg, bool) {
	if strings.TrimSpace(skillsDir) == "" || len(names) == 0 {
		return Msg{}, false
	}
	r, err := os.OpenRoot(skillsDir)
	if err != nil {
		return Msg{}, false
	}
	defer r.Close()

	var b strings.Builder
	remaining := skillPreloadMaxBytes
	loaded := 0
	for _, raw := range names {
		name := strings.TrimSpace(raw)
		if name == "" || remaining <= 0 {
			continue
		}
		body, err := readSkillFile(r, name)
		if err != nil {
			continue
		}
		section := fmt.Sprintf("## Skill: %s\n%s\n\n", name, body)
		if len(section) > remaining {
			section = clip(section, remaining)
		}
		b.WriteString(section)
		remaining -= len(section)
		loaded++
	}
	if loaded == 0 {
		return Msg{}, false
	}
	fenced := fenceNonceTag(
		"SKILLS",
		"Preloaded skills requested for this task — reference procedures from operator-curated skills directory.",
		strings.TrimSpace(b.String()),
		false,
	)
	return Msg{Role: "user", Content: fenced}, true
}
