package agent

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// IsPathInsideDir reports whether target lies at or beneath dir after resolving
// symlinks along the deepest existing ancestor and normalizing Windows volume
// case. Used to enforce Invariant 5 (audit trail, ask-queue, traces, and
// checkpoints must stay outside any writable worktree).
func IsPathInsideDir(dir, target string) bool {
	if strings.TrimSpace(dir) == "" || strings.TrimSpace(target) == "" {
		return false
	}
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return true // fail closed when paths cannot be resolved
	}
	absTarget, err := filepath.Abs(target)
	if err != nil {
		return true
	}
	realDir := resolveDeepestSymlinks(absDir)
	realTarget := resolveDeepestSymlinks(absTarget)
	if runtime.GOOS == "windows" {
		if !strings.EqualFold(filepath.VolumeName(realDir), filepath.VolumeName(realTarget)) {
			return false
		}
		realDir = strings.ToLower(realDir)
		realTarget = strings.ToLower(realTarget)
	}
	rel, err := filepath.Rel(realDir, realTarget)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

// resolveDeepestSymlinks resolves symlinks for p or, if p does not yet exist,
// resolves its deepest existing ancestor and rejoins the remaining tail.
func resolveDeepestSymlinks(p string) string {
	clean := filepath.Clean(p)
	if real, err := filepath.EvalSymlinks(clean); err == nil {
		return filepath.Clean(real)
	}
	var tail []string
	cur := clean
	for {
		parent := filepath.Dir(cur)
		if parent == cur {
			return clean
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
		if real, err := filepath.EvalSymlinks(cur); err == nil {
			parts := make([]string, 0, 1+len(tail))
			parts = append(parts, filepath.Clean(real))
			for i := len(tail) - 1; i >= 0; i-- {
				parts = append(parts, tail[i])
			}
			return filepath.Join(parts...)
		}
	}
}

// isDotGitPath reports whether any path segment names `.git` after folding
// case and trailing Windows dots/spaces (`.GIT`, `.git.`, `.git `).
func isDotGitPath(p string) bool {
	clean := filepath.ToSlash(filepath.Clean(p))
	for _, seg := range strings.Split(clean, "/") {
		folded := strings.ToLower(strings.TrimRight(seg, " ."))
		if folded == ".git" {
			return true
		}
	}
	return false
}

// hasShortNameSegment reports whether any segment in p looks like a Windows
// 8.3 short alias (`~1`, `GIT~1`, `ENV~1`).
func hasShortNameSegment(p string) bool {
	return shortNameSeg.MatchString(p)
}

// normalizeHost canonicalizes a DNS hostname for policy/allowlist checks:
// trims spaces, lowercases, and strips trailing DNS root dots so `host.`
// cannot bypass glob or suffix rules.
func normalizeHost(host string) string {
	return strings.TrimRight(strings.ToLower(strings.TrimSpace(host)), ".")
}

// resolveWithinRoot converts rawPath into a clean root-relative path, rejecting
// NUL bytes, UNC paths, URL schemes, `..` traversal, Windows 8.3 short names,
// and absolute paths outside root. An absolute path that lies inside root is
// converted to its clean relative form.
func resolveWithinRoot(root, rawPath string) (string, error) {
	p := strings.TrimSpace(rawPath)
	if p == "" {
		return "", fmt.Errorf("path is empty")
	}
	if strings.ContainsRune(p, 0) {
		return "", fmt.Errorf("path contains NUL byte")
	}
	low := strings.ToLower(p)
	if strings.HasPrefix(low, "http://") || strings.HasPrefix(low, "https://") || strings.HasPrefix(low, "file://") {
		return "", fmt.Errorf("URL paths are not allowed: %q", rawPath)
	}
	if strings.HasPrefix(p, `\\`) || strings.HasPrefix(p, "//") {
		return "", fmt.Errorf("UNC/network paths are not allowed: %q", rawPath)
	}
	if hasShortNameSegment(p) {
		return "", fmt.Errorf("Windows 8.3 short-name paths are not allowed: %q", rawPath)
	}
	var rel string
	if filepath.IsAbs(p) || filepath.VolumeName(p) != "" {
		if !IsPathInsideDir(root, p) {
			return "", fmt.Errorf("path %q escapes workspace root", rawPath)
		}
		absRoot, err := filepath.Abs(root)
		if err != nil {
			return "", err
		}
		absP, err := filepath.Abs(p)
		if err != nil {
			return "", err
		}
		realRoot := resolveDeepestSymlinks(absRoot)
		realP := resolveDeepestSymlinks(absP)
		if runtime.GOOS == "windows" {
			// Match volume letter casing before filepath.Rel.
			if len(realRoot) > 0 && len(realP) > 0 && strings.EqualFold(realRoot[:1], realP[:1]) {
				realP = realRoot[:1] + realP[1:]
			}
		}
		r, err := filepath.Rel(realRoot, realP)
		if err != nil || r == ".." || strings.HasPrefix(r, ".."+string(filepath.Separator)) {
			return "", fmt.Errorf("path %q escapes workspace root", rawPath)
		}
		rel = filepath.Clean(r)
	} else {
		rel = filepath.Clean(p)
		if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return "", fmt.Errorf("path %q escapes workspace root", rawPath)
		}
	}
	if hasShortNameSegment(rel) {
		return "", fmt.Errorf("Windows 8.3 short-name paths are not allowed: %q", rawPath)
	}
	return rel, nil
}

// resolvedRelTarget resolves rel inside root through symlinks (up to deepest
// existing ancestor) and returns the root-relative target path. ok is false if
// the resolved target escapes root.
func resolvedRelTarget(root, rel string) (string, bool) {
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return "", false
	}
	realRoot := resolveDeepestSymlinks(absRoot)
	realTarget := resolveDeepestSymlinks(filepath.Join(absRoot, rel))
	if runtime.GOOS == "windows" {
		if !strings.EqualFold(filepath.VolumeName(realRoot), filepath.VolumeName(realTarget)) {
			return "", false
		}
		if len(realRoot) > 0 && len(realTarget) > 0 {
			realTarget = realRoot[:1] + realTarget[1:]
		}
	}
	r, err := filepath.Rel(realRoot, realTarget)
	if err != nil || r == ".." || strings.HasPrefix(r, ".."+string(filepath.Separator)) {
		return "", false
	}
	return filepath.ToSlash(filepath.Clean(r)), true
}

// verifyRootConfinement verifies via os.Root that rel (and any existing parent
// chain if rel does not yet exist) does not traverse a symlink/reparse point
// escaping root. If rejectSymlinkLeaf is true, a symlink at rel itself is also
// rejected.
func verifyRootConfinement(root, rel string, rejectSymlinkLeaf bool) error {
	r, err := openWorkspaceRoot(root)
	if err != nil {
		return err
	}
	defer r.Close()

	if info, lerr := r.Lstat(rel); lerr == nil {
		if rejectSymlinkLeaf && info.Mode()&fs.ModeSymlink != 0 {
			return fmt.Errorf("refusing symlink target %q", rel)
		}
		// Stat follows in-root symlinks and fails closed on any symlink/junction escaping root.
		if _, serr := r.Stat(rel); serr != nil {
			return serr
		}
		return nil
	} else if !errors.Is(lerr, fs.ErrNotExist) {
		return lerr
	}

	// File does not exist yet: walk up to the deepest existing ancestor and ensure
	// os.Root accepts it (blocking symlinked parent directories pointing outside root).
	cur := filepath.Dir(rel)
	for cur != "." && cur != "" && cur != string(filepath.Separator) {
		if _, serr := r.Stat(cur); serr == nil {
			return nil
		} else if !errors.Is(serr, fs.ErrNotExist) {
			return serr
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}
	return nil
}

// confineMediaRead validates a media/accelerator input path against s.root,
// the read floor (s.gate), and kernel-enforced os.Root containment, returning
// the confined absolute path inside s.root.
func (s *scope) confineMediaRead(rawPath string) (string, error) {
	if s == nil || s.root == "" {
		return rawPath, nil
	}
	rel, err := resolveWithinRoot(s.root, rawPath)
	if err != nil {
		return "", NotPerformed("NOT performed (path confinement): " + err.Error())
	}
	if isDotGitPath(rel) {
		return "", NotPerformed("NOT performed (path confinement): reads under .git are not allowed")
	}
	resolved, ok := resolvedRelTarget(s.root, rel)
	if !ok {
		return "", NotPerformed(fmt.Sprintf("NOT performed (path confinement): %q resolves outside workspace root", rawPath))
	}
	if isDotGitPath(resolved) {
		return "", NotPerformed("NOT performed (path confinement): target resolves under .git")
	}
	if err := verifyRootConfinement(s.root, rel, false); err != nil {
		return "", NotPerformed("NOT performed (path confinement): " + err.Error())
	}
	if err := s.gate.check(s.root, rel); err != nil {
		return "", err
	}
	return filepath.Join(s.root, rel), nil
}

// confineMediaWrite validates and brokers a file-writing accelerator tool's
// output path (explicit out_path or default sibling <stem><suffix>) inside the
// writable worktree. Refuses when write capability is not enabled.
func (s *scope) confineMediaWrite(toolName, confinedInputAbs, defaultSuffix, rawOutPath string) (string, error) {
	if s == nil || s.root == "" {
		return rawOutPath, nil
	}
	if s.writePol == nil || s.writeRoot == "" {
		return "", NotPerformed(fmt.Sprintf("NOT performed: %s writes an output file, which requires write capability (--allow-write)", toolName))
	}
	target := strings.TrimSpace(rawOutPath)
	if target == "" {
		ext := filepath.Ext(confinedInputAbs)
		stem := strings.TrimSuffix(confinedInputAbs, ext)
		target = stem + defaultSuffix
	}
	rel, err := resolveWithinRoot(s.writeRoot, target)
	if err != nil {
		return "", NotPerformed("NOT performed (path confinement): " + err.Error())
	}
	resolved, ok := resolvedRelTarget(s.writeRoot, rel)
	if !ok {
		return "", NotPerformed(fmt.Sprintf("NOT performed (path confinement): output %q resolves outside worktree", target))
	}
	if err := verifyRootConfinement(s.writeRoot, rel, true); err != nil {
		return "", NotPerformed("NOT performed (path confinement): " + err.Error())
	}
	exists := false
	if _, serr := os.Lstat(filepath.Join(s.writeRoot, rel)); serr == nil {
		exists = true
	}
	if d, ref, berr := explainWritePath(s.writeRoot, s.writePol, ActWrite, rel, exists); berr != nil {
		return "", NotPerformed("NOT performed (path confinement): " + berr.Error())
	} else if d != Allow {
		return "", NotPerformed(ref.Text())
	}
	if resolved != filepath.ToSlash(filepath.Clean(rel)) {
		if d, ref := s.writePol.Explain(Action{Kind: ActWrite, Path: resolved, Exists: exists}); d != Allow {
			return "", NotPerformed(ref.Text())
		}
	}
	return filepath.Join(s.writeRoot, rel), nil
}

// explainWritePath validates a worktree-relative write/delete path against
// Windows 8.3 short-name aliases, in-worktree symlink targets (e.g. a symlink
// pointing into `.git` or a floored secret file), and the policy broker.
func explainWritePath(root string, pol *Policy, kind ActionKind, rel string, exists bool) (Decision, Refusal, error) {
	if hasShortNameSegment(rel) {
		return Deny, Refusal{}, fmt.Errorf("Windows 8.3 short-name paths are not allowed: %q", rel)
	}
	resolved, ok := resolvedRelTarget(root, rel)
	if !ok {
		return Deny, Refusal{}, fmt.Errorf("path %q resolves outside worktree", rel)
	}
	if isDotGitPath(resolved) {
		d, ref := pol.Explain(Action{Kind: kind, Path: resolved, Exists: exists})
		return d, ref, nil
	}
	d, ref := pol.Explain(Action{Kind: kind, Path: rel, Exists: exists})
	if d != Allow {
		return d, ref, nil
	}
	cleanLex := filepath.ToSlash(filepath.Clean(rel))
	if resolved != cleanLex {
		if d2, ref2 := pol.Explain(Action{Kind: kind, Path: resolved, Exists: exists}); d2 != Allow {
			return d2, ref2, nil
		}
	}
	return Allow, Refusal{}, nil
}

// fenceNonceTag wraps untrusted text in a per-message random-nonce delimiter
// block after sanitizing control/hidden runes. If flatten is true, embedded
// newlines are replaced with spaces.
func fenceNonceTag(tag, intro, body string, flatten bool) string {
	var n [8]byte
	if _, err := rand.Read(n[:]); err != nil {
		// Fail safe with a fixed fallback only if CSPRNG fails (should never happen).
		n = [8]byte{0xde, 0xad, 0xbe, 0xef, 0xca, 0xfe, 0xba, 0xbe}
	}
	nonce := hex.EncodeToString(n[:])
	clean := sanitizeUntrusted(body)
	if flatten {
		clean = strings.ReplaceAll(strings.ReplaceAll(clean, "\r\n", " "), "\n", " ")
		clean = strings.ReplaceAll(clean, "\r", " ")
	}
	return fmt.Sprintf("%s\n<<%s id=%s>>\n%s\n<</%s id=%s>>", intro, tag, nonce, clean, tag, nonce)
}
