package callscope

import (
	"path/filepath"
	"testing"
)

func TestResolveUsesClaudeConfigDirBeforeHome(t *testing.T) {
	cfgDir := filepath.FromSlash("C:/Profiles/biz-claude")
	expectedPath := filepath.Join(cfgDir, "sessions", "4242.json")
	sc := Resolve(Inputs{
		Getenv: func(k string) string {
			switch k {
			case "CLAUDE_CODE_SESSION_ID":
				return "sess-biz-1"
			case "CLAUDE_CONFIG_DIR":
				return cfgDir
			}
			return ""
		},
		PPID: 4242,
		Home: filepath.FromSlash("C:/Users/tester"),
		Roots: map[string][]string{
			Business: {"D:/Work"},
			Personal: {"D:/Personal"},
		},
		ReadFile: func(p string) ([]byte, error) {
			if filepath.Clean(p) == filepath.Clean(expectedPath) {
				return []byte(`{"sessionId":"sess-biz-1","cwd":"D:/Work/client-a"}`), nil
			}
			return nil, ErrNotFoundForTest
		},
		Glob: func(string) ([]string, error) { return nil, nil },
	})
	if sc.Name != Business {
		t.Fatalf("scope = %q (why=%s), want %q via CLAUDE_CONFIG_DIR", sc.Name, sc.Why, Business)
	}
}

var ErrNotFoundForTest = errTestNotFound{}

type errTestNotFound struct{}

func (errTestNotFound) Error() string { return "not found" }

func TestSetProcessUpgradesUnknownToKnownNeverOverwritesKnown(t *testing.T) {
	ResetForTest()
	t.Cleanup(ResetForTest)

	SetProcess(Scope{Name: Unknown, Source: "startup"})
	got, ok := Process()
	if !ok || got.Name != Unknown {
		t.Fatalf("initial = (%+v, %v), want Unknown", got, ok)
	}
	SetProcess(Scope{Name: Personal, Source: "mcp roots"})
	got, _ = Process()
	if got.Name != Personal {
		t.Fatalf("after upgrade = %q, want %q", got.Name, Personal)
	}
	SetProcess(Scope{Name: Business, Source: "attempted overwrite"})
	got, _ = Process()
	if got.Name != Personal {
		t.Fatalf("known scope was overwritten to %q, want %q", got.Name, Personal)
	}
}

func TestResolveFromRootsFailClosed(t *testing.T) {
	roots := map[string][]string{
		Personal: {"*:/My Drive/AI Ecosystem", "D:/Personal"},
		Business: {"D:/Business"},
	}
	sc := ResolveFromRoots([]string{"file:///G:/My%20Drive/AI%20Ecosystem"}, roots)
	if sc.Name != Personal {
		t.Fatalf("personal root = %q (why=%s), want %q", sc.Name, sc.Why, Personal)
	}
	mixed := ResolveFromRoots([]string{"file:///D:/Personal/a", "file:///D:/Business/b"}, roots)
	if mixed.Name != Unknown {
		t.Fatalf("mixed roots = %q, want %q (fail closed)", mixed.Name, Unknown)
	}
}
