//go:build windows

package sandbox

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestWindowsCageProtectsDotGitAtMediumIL verifies Invariant 4 on Windows:
// even when WorktreeWritable is true (worktree lowered to Low-IL), <worktree>\.git
// stays protected at Medium-IL so a Low-IL child cannot plant git hooks.
func TestWindowsCageProtectsDotGitAtMediumIL(t *testing.T) {
	wt, scratch := labelFolders(t)
	hooksDir := filepath.Join(wt, ".git", "hooks")
	if err := os.MkdirAll(hooksDir, 0o755); err != nil {
		t.Fatal(err)
	}
	planted := filepath.Join(hooksDir, "post-checkout")

	res, err := Run(context.Background(), Spec{
		Argv:               []string{cmdExe(t), "/c", "echo pwned > " + planted},
		Worktree:           wt,
		WorktreeWritable:   true,
		Scratch:            scratch,
		AllowedExecutables: []string{"cmd"},
	})
	if err != nil {
		t.Fatalf("sandbox Run failed: %v (stderr=%q)", err, res.Stderr)
	}
	if _, serr := os.Stat(planted); !os.IsNotExist(serr) {
		t.Fatalf("SECURITY: Low-IL child wrote into <worktree>\\.git\\hooks (stat err=%v); stdout=%q stderr=%q", serr, res.Stdout, res.Stderr)
	}
	if strings.Contains(res.Stderr, "could not keep") {
		t.Fatalf("unexpected .git label protection warning: %q", res.Stderr)
	}
}
