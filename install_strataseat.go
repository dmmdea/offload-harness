package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"

	"github.com/dmmdea/offload-harness/internal/hwdetect"
	"github.com/dmmdea/offload-harness/internal/strataseat"
	"github.com/dmmdea/offload-harness/internal/tierseed"
)

// strataRuntimeFlags carries the per-box Strata paths passed to `install render`,
// `install seed`, `install strata-seat`, and `audit-config`.
type strataRuntimeFlags struct {
	strataDir string
	modelsDir string
	seatDir   string
	device    string
}

func (f strataRuntimeFlags) resolve(home, modelsDir, goos string) strataseat.Runtime {
	target := goos
	if target == "" {
		target = runtime.GOOS
	}
	sd := strings.TrimSpace(f.strataDir)
	if sd == "" {
		sd = strings.TrimSpace(os.Getenv("STRATA_DIR"))
	}
	if sd == "" && home != "" {
		cand := filepath.Join(home, "strata")
		if _, err := os.Stat(cand); err == nil {
			sd = cand
		} else if target == "windows" {
			if _, err := os.Stat(`C:\strata`); err == nil {
				sd = `C:\strata`
			} else {
				sd = cand
			}
		} else {
			sd = cand
		}
	}
	md := strings.TrimSpace(f.modelsDir)
	if md == "" {
		md = strings.TrimSpace(modelsDir)
	}
	if md == "" && home != "" {
		md = filepath.Join(home, "models")
	}
	seatDir := strings.TrimSpace(f.seatDir)
	if seatDir == "" && home != "" {
		seatDir = filepath.Join(home, "seat")
	}
	return strataseat.Runtime{
		StrataDir:      sd,
		ModelsDir:      md,
		SeatDir:        seatDir,
		GOOS:           target,
		DeviceOverride: strings.TrimSpace(f.device),
	}
}

// strataSeatFor detects whether this box can run p.StrataSeat and returns the
// resolved spec + runtime (or nil + zero runtime when any prerequisite is missing).
func strataSeatFor(p servingProfile, home, modelsDir, goos string, f strataRuntimeFlags) (*strataseat.Spec, strataseat.Runtime) {
	if p.StrataSeat == nil {
		return nil, strataseat.Runtime{}
	}
	rt := f.resolve(home, modelsDir, goos)
	if rt.StrataDir == "" || rt.ModelsDir == "" || rt.SeatDir == "" {
		return nil, strataseat.Runtime{}
	}
	det := p.StrataSeat.Detect(rt)
	if !det.Ready {
		fmt.Printf("note: strata_seat %s skipped (%s); falling back to %s\n", p.StrataSeat.ID, det.Reason, p.StrataSeat.Fallback)
		return nil, strataseat.Runtime{}
	}
	return p.StrataSeat, rt
}

// detectStrataSeat is the seed/audit half of strataSeatFor: returns true when
// this box has both Strata and the seat's model files on disk.
func detectStrataSeat(p tierseed.Profile, rt strataseat.Runtime, w io.Writer) bool {
	if p.StrataSeat == nil {
		return false
	}
	if rt.StrataDir == "" || rt.ModelsDir == "" {
		return false
	}
	det := p.StrataSeat.Detect(rt)
	if !det.Ready {
		if w != nil {
			fmt.Fprintf(w, "note: strata_seat %s inactive (%s); binding fallback %s\n", p.StrataSeat.ID, det.Reason, p.StrataSeat.Fallback)
		}
		return false
	}
	return true
}

// runInstallStrataSeat implements `local-offload install strata-seat`: renders
// the tier's Strata run config (`strata-<id>.json`) and checks on-box readiness.
func runInstallStrataSeat(args []string) error {
	fs := flag.NewFlagSet("install strata-seat", flag.ExitOnError)
	profileID := fs.String("profile", "", "tier id (default: classify this machine)")
	root := fs.String("root", ".", "repo root holding setup/templates/profiles.json")
	home := fs.String("home", "", "install root (defaults: strata_dir=<home>/strata, seat_dir=<home>/seat, models=<home>/models)")
	strataDir := fs.String("strata-dir", "", "Strata generation directory holding strata.py, python/, and engine binaries (default: $STRATA_DIR, else <home>/strata)")
	modelsDir := fs.String("models", "", "models root directory holding the seat's model_dir")
	seatDir := fs.String("seat-dir", "", "directory where strata-<id>.json is written (default: <home>/seat)")
	device := fs.String("device", "", "override CUDA_VISIBLE_DEVICES pin (CUDA indices or GPU-<uuid>s)")
	goos := fs.String("os", "", "target OS: windows|linux (default: this machine)")
	outDir := fs.String("out", "", "write strata-<id>.json into this directory (default: print to stdout)")
	ifReady := fs.Bool("if-ready", false, "refuse (exit nonzero, write nothing) unless Strata binaries and prepared weights are present on disk")
	asJSON := fs.Bool("json", false, "print detection status and rendered artifact paths as JSON")
	_ = fs.Parse(args)

	raw, err := profilesJSON(*root)
	if err != nil {
		return err
	}
	var doc struct {
		Profiles map[string]servingProfile `json:"profiles"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return fmt.Errorf("profiles.json: %w", err)
	}
	id := *profileID
	if id == "" {
		id = hwdetect.Classify(hwdetect.Detect()).Profile
	}
	p, ok := doc.Profiles[id]
	if !ok {
		return fmt.Errorf("unknown tier %q", id)
	}
	if p.StrataSeat == nil {
		return fmt.Errorf("tier %s declares no strata_seat — nothing to render", id)
	}
	s := *p.StrataSeat
	if err := s.Validate(id); err != nil {
		return err
	}
	rt := strataRuntimeFlags{
		strataDir: *strataDir,
		modelsDir: *modelsDir,
		seatDir:   *seatDir,
		device:    *device,
	}.resolve(*home, *modelsDir, *goos)
	if *outDir != "" && rt.SeatDir == "" {
		rt.SeatDir = *outDir
	}
	if err := rt.Validate(); err != nil {
		return fmt.Errorf("install strata-seat: %w (pass --strata-dir, --models, and --seat-dir or --home)", err)
	}
	files, err := s.Artifacts(rt)
	if err != nil {
		return err
	}
	det := s.Detect(rt)
	if *ifReady && !det.Ready {
		return fmt.Errorf("strata_seat %s not ready: %s", s.ID, det.Reason)
	}
	names := make([]string, 0, len(files))
	for n := range files {
		names = append(names, n)
	}
	sort.Strings(names)

	if *outDir != "" {
		if err := os.MkdirAll(*outDir, 0o755); err != nil {
			return fmt.Errorf("creating %s: %w", *outDir, err)
		}
		for _, n := range names {
			dst := filepath.Join(*outDir, n)
			if err := os.WriteFile(dst, []byte(files[n]), 0o644); err != nil {
				return fmt.Errorf("writing %s: %w", dst, err)
			}
		}
	}

	if *asJSON {
		out := map[string]any{
			"tier":      id,
			"seat_id":   s.ID,
			"ready":     det.Ready,
			"reason":    det.Reason,
			"runtime":   rt,
			"artifacts": names,
			"entry":     s.Entry(rt),
		}
		b, _ := json.MarshalIndent(out, "", "  ")
		fmt.Println(string(b))
		return nil
	}

	if *outDir == "" {
		for _, n := range names {
			fmt.Printf("# %s\n%s", n, files[n])
		}
	} else {
		for _, n := range names {
			fmt.Printf("wrote %s\n", filepath.Join(*outDir, n))
		}
	}
	if det.Ready {
		fmt.Printf("strata_seat %s (%s): READY\n", s.ID, s.Engine)
	} else {
		fmt.Printf("strata_seat %s (%s): NOT READY — %s\n", s.ID, s.Engine, det.Reason)
	}
	return nil
}
