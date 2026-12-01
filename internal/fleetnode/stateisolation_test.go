package fleetnode

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const fleetStateIsolationPrefix = "lo-fleetnode-state-"

// TestMain isolates fleetnode tests from the live host's machine-wide state root,
// home directory, and config file (matching mcpserver/delegate/mediaremote).
// Relaunched helper copies (sweep helper, fake ffmpeg, or any child inheriting
// this suite's state root) skip creating a second temp dir so
// TestARelaunchedTestBinaryLeavesNothingInTheTempDir stays clean.
func TestMain(m *testing.M) {
	if isRelaunchedFleetHelper() {
		os.Exit(m.Run())
	}
	os.Exit(runFleetIsolated(m))
}

func isRelaunchedFleetHelper() bool {
	if os.Getenv("FLEETNODE_SWEEP_HELPER") != "" {
		return true
	}
	if dir := os.Getenv("LOCAL_OFFLOAD_STATE_DIR"); strings.HasPrefix(filepath.Base(dir), fleetStateIsolationPrefix) {
		return true
	}
	return false
}

func runFleetIsolated(m *testing.M) (code int) {
	dir, err := os.MkdirTemp("", fleetStateIsolationPrefix)
	if err != nil {
		os.Stderr.WriteString("fleetnode tests: could not isolate state root: " + err.Error() + "\n")
		return 1
	}
	defer func() {
		if rerr := os.RemoveAll(dir); rerr != nil {
			time.Sleep(250 * time.Millisecond)
			if rerr = os.RemoveAll(dir); rerr != nil {
				fmt.Fprintf(os.Stderr, "fleetnode tests: could not remove throwaway state root %s: %v\n", filepath.Clean(dir), rerr)
				if code == 0 {
					code = 1
				}
			}
		}
	}()
	clean := filepath.Clean(dir)
	for _, kv := range [][2]string{
		{"LOCAL_OFFLOAD_STATE_DIR", clean},
		{"LOCAL_OFFLOAD_HOME", filepath.Join(clean, "home")},
		{"LOCAL_OFFLOAD_CONFIG", filepath.Join(clean, "home", "config.json")},
		{"LOCAL_OFFLOAD_ORIGIN", "go-test"},
	} {
		if err := os.Setenv(kv[0], kv[1]); err != nil {
			os.Stderr.WriteString("fleetnode tests: could not set " + kv[0] + ": " + err.Error() + "\n")
			return 1
		}
	}
	return m.Run()
}
