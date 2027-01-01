package update

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/dmmdea/offload-harness/internal/winexec"
)

// strataCLI returns the executable and leading arguments that invoke Strata's
// bundled Control CLI under dir without touching any host Python or cmd.exe
// wrapper. Returns ("", nil) when dir does not hold a Strata Control bundle.
func strataCLI(dir string) (string, []string) {
	script := filepath.Join(dir, "strata.py")
	if _, err := os.Stat(script); err != nil {
		return "", nil
	}
	if runtime.GOOS == "windows" {
		py := filepath.Join(dir, "python", "python.exe")
		if st, err := os.Stat(py); err == nil && !st.IsDir() {
			return py, []string{script}
		}
		return "", nil
	}
	for _, cand := range []string{
		filepath.Join(dir, "python", "bin", "python3"),
		filepath.Join(dir, "python", "bin", "python"),
	} {
		if st, err := os.Stat(cand); err == nil && !st.IsDir() {
			return cand, []string{script}
		}
	}
	launcher := filepath.Join(dir, "bin", "strata")
	if st, err := os.Stat(launcher); err == nil && !st.IsDir() {
		return launcher, nil
	}
	return "", nil
}

// probeStrata runs `<strata> --version` inside dir and parses the product release
// tag (v<major>.<minor>.<patch>) that matches Niko1221/Strata GitHub Releases.
func probeStrata(ctx context.Context, def *compDef, dir string) (id string, ok bool, detail string) {
	bin, baseArgs := strataCLI(dir)
	if bin == "" {
		return "", false, "bundled strata CLI (strata.py + python) not found under " + dir
	}
	cctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	args := append(append([]string(nil), baseArgs...), "--version")
	cmd := winexec.CommandContext(cctx, bin, args...)
	cmd.Dir = dir
	cmd.Env = strataProbeEnv(dir)
	outBytes, err := cmd.CombinedOutput()
	out := string(outBytes)
	if err != nil {
		if ee, isEE := err.(*exec.ExitError); isEE {
			return "", false, fmt.Sprintf("strata --version exited %d: %s", ee.ExitCode(), truncate(strings.TrimSpace(out), 120))
		}
		return "", false, err.Error()
	}
	if def.IDProbe != nil {
		if m := def.IDProbe.FindStringSubmatch(out); m != nil {
			sub := m[len(m)-1]
			if strings.Contains(def.IDFormat, "%s") {
				return fmt.Sprintf(def.IDFormat, sub), true, truncate(strings.TrimSpace(firstLine(out)), 80)
			}
		}
	}
	return "", true, truncate(strings.TrimSpace(firstLine(out)), 80)
}

// checkStrataEngines verifies that the staged Strata generation carries the main
// engine (`strata`) and starts cleanly offline. Older split generations also ship
// `strata-q4-lite`, which is probed with `--features`; unified generations probe
// `strata --version`.
func checkStrataEngines(ctx context.Context, dir string) (string, error) {
	ext := ""
	if runtime.GOOS == "windows" {
		ext = ".exe"
	}
	ggufBin := filepath.Join(dir, "strata"+ext)
	if st, err := os.Stat(ggufBin); err != nil || st.IsDir() {
		return "", fmt.Errorf("self-check: staged strata generation is missing %s", filepath.Base(ggufBin))
	}
	liteBin := filepath.Join(dir, "strata-q4-lite"+ext)
	if st, err := os.Stat(liteBin); err == nil && !st.IsDir() {
		out, code, err := runIn(ctx, liteBin, "--features")
		if err != nil {
			return "", fmt.Errorf("self-check: staged %s --features failed: %w", filepath.Base(liteBin), err)
		}
		if code != 0 {
			return "", fmt.Errorf("self-check: staged %s --features exited %d: %s", filepath.Base(liteBin), code, truncate(strings.TrimSpace(out), 120))
		}
		return "engine: " + truncate(strings.TrimSpace(firstLine(out)), 80), nil
	}
	out, code, err := runIn(ctx, ggufBin, "--version")
	if err != nil {
		return "", fmt.Errorf("self-check: staged %s --version failed: %w", filepath.Base(ggufBin), err)
	}
	if code != 0 {
		return "", fmt.Errorf("self-check: staged %s --version exited %d: %s", filepath.Base(ggufBin), code, truncate(strings.TrimSpace(out), 120))
	}
	return "engine (unified): " + truncate(strings.TrimSpace(firstLine(out)), 80), nil
}

// strataProbeEnv isolates Strata's bundled Python from host PYTHONPATH/PYTHONHOME
// and user site-packages, matching Strata's own launcher script.
func strataProbeEnv(dir string) []string {
	var env []string
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		switch strings.ToUpper(k) {
		case "PYTHONHOME", "PYTHONPATH":
			continue
		}
		env = append(env, kv)
	}
	env = append(env, "PYTHONNOUSERSITE=1", "PYTHONUTF8=1")
	if runtime.GOOS != "windows" {
		env = append(env, "LD_LIBRARY_PATH="+dir+string(os.PathListSeparator)+os.Getenv("LD_LIBRARY_PATH"))
	}
	return env
}
