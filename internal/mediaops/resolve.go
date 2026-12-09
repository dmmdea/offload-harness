package mediaops

import (
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"
)

// ResolveBinary answers "is this executable binding usable?" the way a spawned
// child process actually resolves it, not the way a bare os.Stat does. Three shapes:
//
//   - An explicit path (contains a separator, or otherwise names a real file in
//     the current directory) is stat'd directly.
//   - A bare command name — the shipped config default ("ffmpeg", "node", ...) —
//     is looked up on PATH via exec.LookPath, which on Windows also tries each
//     PATHEXT extension (.exe, .cmd, ...) the way CreateProcess/cmd.exe would.
//   - A stale WinGet-managed path (under WinGet/Links, WinGet/Packages, or
//     WinGet/Portable) whose file vanished after a winget upgrade falls back to
//     the same binary name on PATH, and if the current process inherited a stale
//     PATH, to the newest matching binary under that WinGet root's Packages or
//     Portable directory. Arbitrary missing explicit paths outside WinGet still
//     return not-found so broken bindings fail loudly.
//
// Before this helper existed, every FFmpeg call site had its own copy of one
// half of this (mediacap.binaryPresent used LookPath; internal/mediaops.RunMedia
// and the JS render scripts used only os.Stat/existsSync) — so a box whose config
// left ffmpeg_path at its bare "ffmpeg" default failed EVERY caller that used the
// os.Stat-only half, even with ffmpeg correctly installed and on PATH (F-38,
// 2026-09-24: reproduced identically on <node-c> and <node-a> — see
// render/audio-qa.mjs's resolveFfmpeg for the JS side of the same bug class).
//
// Returns ("", false) for an empty binding. On success, returns the path that
// will actually run — the input unchanged for a working explicit path, or the
// PATH/WinGet-resolved absolute path.
func ResolveBinary(bin string) (string, bool) {
	if bin == "" {
		return "", false
	}
	if fi, err := os.Stat(bin); err == nil && !fi.IsDir() {
		return bin, true
	}
	if p, err := exec.LookPath(bin); err == nil {
		return p, true
	}
	if wingetRoot, base, ok := parseWinGetPath(bin); ok {
		if p, ok := resolveWinGetFallback(wingetRoot, base); ok {
			return p, true
		}
	}
	return "", false
}

// IsWinGetPath reports whether bin points inside a Windows WinGet managed
// directory (WinGet/Links, WinGet/Packages, or WinGet/Portable).
func IsWinGetPath(bin string) bool {
	_, _, ok := parseWinGetPath(bin)
	return ok
}

func parseWinGetPath(bin string) (wingetRoot, base string, ok bool) {
	norm := strings.ReplaceAll(bin, "\\", "/")
	lower := strings.ToLower(norm)
	idx := -1
	for _, marker := range []string{"/winget/links/", "/winget/packages/", "/winget/portable/"} {
		if i := strings.Index(lower, marker); i >= 0 {
			idx = i + len("/winget")
			break
		}
	}
	if idx < 0 {
		return "", "", false
	}
	base = path.Base(norm)
	if base == "" || base == "." || base == "/" {
		return "", "", false
	}
	return filepath.FromSlash(norm[:idx]), base, true
}

func resolveWinGetFallback(wingetRoot, base string) (string, bool) {
	if p, err := exec.LookPath(base); err == nil {
		return p, true
	}
	if runtime.GOOS != "windows" && strings.HasSuffix(strings.ToLower(base), ".exe") {
		if stem := base[:len(base)-4]; stem != "" {
			if p, err := exec.LookPath(stem); err == nil {
				return p, true
			}
		}
	}
	return findInWinGetPackages(wingetRoot, base)
}

func findInWinGetPackages(wingetRoot, base string) (string, bool) {
	type candidate struct {
		path string
		mod  time.Time
	}
	var matches []candidate
	wantExe := ""
	if runtime.GOOS == "windows" && filepath.Ext(base) == "" {
		wantExe = base + ".exe"
	}
	for _, subName := range []string{"Packages", "Portable"} {
		sub := filepath.Join(wingetRoot, subName)
		if fi, err := os.Stat(sub); err != nil || !fi.IsDir() {
			continue
		}
		_ = filepath.WalkDir(sub, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			rel, rerr := filepath.Rel(sub, p)
			if rerr != nil {
				return nil
			}
			depth := 0
			if rel != "." {
				depth = strings.Count(filepath.ToSlash(rel), "/") + 1
			}
			if d.IsDir() {
				if depth >= 5 {
					return filepath.SkipDir
				}
				return nil
			}
			name := d.Name()
			if !strings.EqualFold(name, base) && (wantExe == "" || !strings.EqualFold(name, wantExe)) {
				return nil
			}
			if fi, serr := os.Stat(p); serr == nil && !fi.IsDir() {
				matches = append(matches, candidate{path: p, mod: fi.ModTime()})
			}
			return nil
		})
	}
	if len(matches) == 0 {
		return "", false
	}
	sort.Slice(matches, func(i, j int) bool {
		if !matches[i].mod.Equal(matches[j].mod) {
			return matches[i].mod.After(matches[j].mod)
		}
		return matches[i].path > matches[j].path
	})
	return matches[0].path, true
}
