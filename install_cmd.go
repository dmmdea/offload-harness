package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"sort"
	"strings"
	"text/tabwriter"

	"github.com/dmmdea/offload-harness/internal/tierseed"
	"github.com/dmmdea/offload-harness/internal/volumes"
)

// `local-offload install …` is the verb group the installer's DECISIONS move into,
// so PowerShell and shell wrappers fetch and place files while one implementation
// — this one, cross-compiled and unit-tested — decides anything that can be wrong.
// `volumes` is the first: where should this machine's harness, models and media
// live? The answer was previously "$HOME", i.e. the OS drive, on every machine.
func runInstall(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("install needs a subcommand: detect, plan, render, volumes, seed, vllm-seat, strata-seat, tier-info, hyperframes, forecast, client")
	}
	switch args[0] {
	case "detect":
		return runInstallDetect(args[1:])
	case "plan":
		return runInstallPlan(args[1:])
	case "render":
		return runInstallRender(args[1:])
	case "volumes":
		return runInstallVolumes(args[1:])
	case "seed":
		return runInstallSeed(args[1:])
	case "vllm-seat":
		return runInstallVLLMSeat(args[1:])
	case "strata-seat":
		return runInstallStrataSeat(args[1:])
	case "tier-info":
		return runInstallTierInfo(args[1:])
	case "hyperframes":
		return runInstallHyperframes(args[1:])
	case "forecast":
		return runInstallForecast(args[1:])
	case "client":
		return runInstallClient(args[1:])
	default:
		return fmt.Errorf("unknown install subcommand %q (have: detect, plan, render, volumes, seed, vllm-seat, strata-seat, tier-info, hyperframes, forecast, client)", args[0])
	}
}

// installVolumesList enumerates the mounted volumes; a test seam, so `install volumes` can be
// run against a machine the test describes.
var installVolumesList = volumes.List

func runInstallVolumes(args []string) error {
	fs := flag.NewFlagSet("install volumes", flag.ExitOnError)
	asJSON := fs.Bool("json", false, "emit the enumeration + choice as JSON (for the installer wrappers)")
	minFreeGB := fs.Int("min-free-gb", 0, "minimum free space a volume must have to qualify (0 = the built-in floor)")
	all := fs.Bool("all", false, "list every filesystem instead of the roomiest ones")
	allowOS := fs.Bool("allow-os-volume", false, "permit the OS volume when nothing else qualifies — an explicit decision, never a fallback")
	data := fs.Bool("data", false, "pick the volume that will hold harness DATA (a database, a ledger, media): also skip cloud-synced virtual drives and FAT-family filesystems. The JSON then carries \"data_target\": true")
	_ = fs.Parse(args)

	vols, err := installVolumesList()
	if err != nil {
		return fmt.Errorf("enumerating volumes: %w", err)
	}
	opt := volumes.PickOptions{AllowOSVolume: *allowOS}
	if *minFreeGB > 0 {
		opt.MinFreeBytes = uint64(*minFreeGB) * volumes.GiB
	}
	pick := volumes.Pick
	if *data {
		pick = volumes.PickData
	}
	choice, pickErr := pick(vols, opt)

	if *asJSON {
		payload := map[string]any{"volumes": vols}
		if *data {
			// The installer reads this to know the choice came from the data-volume rule and
			// not from the plain install rule, which would name a cloud drive.
			payload["data_target"] = true
		}
		if pickErr != nil {
			payload["error"] = pickErr.Error()
		} else {
			payload["choice"] = choice
		}
		b, _ := json.MarshalIndent(payload, "", "  ")
		fmt.Println(string(b))
		return pickErr
	}

	// Roomiest first, so the candidates are the first thing read. A services box
	// with a ZFS pool enumerates 39 filesystems (measured); an unbounded table
	// buries the answer, so the human view shows the top rows plus the chosen one
	// and says how many it withheld. --json and --all always carry everything.
	shown := append([]volumes.Volume(nil), vols...)
	sort.SliceStable(shown, func(i, j int) bool { return shown[i].FreeBytes > shown[j].FreeBytes })
	withheld := 0
	if !*all && len(shown) > humanTableRows {
		kept := shown[:humanTableRows]
		if pickErr == nil && !containsRoot(kept, choice.Volume.Root) {
			kept = append(kept, choice.Volume)
		}
		withheld = len(shown) - len(kept)
		shown = kept
	}

	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "ROOT\tFS\tTOTAL\tFREE\tNOTE")
	for _, v := range shown {
		note := ""
		switch {
		case v.IsOS:
			note = "OS volume"
		case v.Removable:
			note = "removable — never an install target"
		case v.Network:
			note = "network share — never an install target"
		}
		if why := volumes.DataVolumeReason(v); *data && why != "" {
			note = strings.TrimSpace(note + "  not a data target: " + why)
		}
		if pickErr == nil && v.Root == choice.Volume.Root {
			note = strings.TrimSpace(note + "  <== install target")
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n", v.Root, dash(v.FS),
			volumes.Human(v.TotalBytes), volumes.Human(v.FreeBytes), note)
	}
	_ = w.Flush()
	if withheld > 0 {
		fmt.Printf("… and %d more filesystems with less free space (--all to list them, --json for the full data)\n", withheld)
	}

	if pickErr != nil {
		fmt.Fprintf(os.Stdout, "\ninstall target: NONE — %v\n", pickErr)
		return pickErr
	}
	fmt.Fprintf(os.Stdout, "\ninstall target: %s\n  because: %s\n", choice.Volume.Root, choice.Because)
	return nil
}

// humanTableRows bounds the console table; --all and --json are unbounded.
const humanTableRows = 8

func containsRoot(vs []volumes.Volume, root string) bool {
	for _, v := range vs {
		if v.Root == root {
			return true
		}
	}
	return false
}

func dash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

// runInstallSeed resolves ONE hardware tier's media/config seed for a target machine.
// The seeds lived only inside install.ps1, so a tier's bindings were Windows-shaped
// (`sd-cli.exe` in the table) and unreachable from a Linux install. A tier is a
// HARDWARE class: --os lets a Windows box render a Linux node's fragment, and the
// resolver validates the seed rather than shipping a typo to every machine of that
// class.
func runInstallSeed(args []string) error {
	fs := flag.NewFlagSet("install seed", flag.ExitOnError)
	profile := fs.String("profile", "", "tier id (see docs/tiers/README.md)")
	home := fs.String("home", "", "install root substituted for __OFFLOAD_HOME__")
	goos := fs.String("os", "", "target OS for binary names: windows|linux (default: this machine)")
	ramTier := fs.String("ram-tier", "", "apply the RAM-gated seed overlays: low|mid|high (config_seed_ram_low_up on all three, config_seed_ram_mid_high on mid|high)")
	root := fs.String("root", ".", "repo root holding setup/templates/profiles.json")
	// The vLLM agent seat's deployment half, so the BINDING is decided by the same
	// detection that decides whether `install render` emits the seat. Pass the same
	// values to both commands, or the config will name a model llama-swap never serves.
	vllmVenv := fs.String("vllm-venv", "", "hand-built vLLM virtualenv (default: <home>/vllm-env)")
	hfHome := fs.String("hf-home", "", "HF cache root (default: $HF_HOME, else <home>/hf)")
	vllmSeatDir := fs.String("vllm-seat-dir", "", "where the vLLM seats' unit and wrapper scripts live (default: <home>/seat); a tier's extra seat is seeded only once its wrapper scripts are there")
	strataDir := fs.String("strata-dir", "", "Strata generation directory (default: $STRATA_DIR, else <home>/strata)")
	strataModels := fs.String("models", "", "models root directory for Strata seat detection (default: <home>/models)")
	strataSeatDir := fs.String("strata-seat-dir", "", "where Strata run configs live (default: <home>/seat)")
	// Accelerators ride BESIDE the tier (ADR 0024): their seed keys merge over the
	// tier's. install.ps1 always did this; install.sh never did (Coral D4 closed
	// that gap for the Hailo path too) — both now pass detect's verdict here.
	accelerators := fs.String("accelerators", "", "comma-separated accelerator ids from `install detect` (e.g. hailo-8l,coral-edgetpu); their seeds merge over the tier's")
	hailoHome := fs.String("hailo-home", "", "Hailo repo checkout __HAILO_HOME__ expands to (default: $HAILO_HOME, else <home>/hailo)")
	coralHome := fs.String("coral-home", "", "Coral sidecar home __CORAL_HOME__ expands to (default: $CORAL_HOME, else <home>/coral)")
	rknpuHome := fs.String("rknpu-home", "", "RKNPU sidecar home __RKNPU_HOME__ expands to (default: $RKNPU_HOME, else <home>/rknpu)")
	axeraHome := fs.String("axera-home", "", "Axera sidecar home __AXERA_HOME__ expands to (default: $AXERA_HOME, else <home>/axera)")
	_ = fs.Parse(args)
	if *profile == "" {
		return fmt.Errorf("install seed needs --profile <tier id>")
	}
	raw, err := profilesJSON(*root)
	if err != nil {
		return err
	}
	profiles, err := tierseed.Parse(raw)
	if err != nil {
		return err
	}
	p, ok := profiles[*profile]
	if !ok {
		names := make([]string, 0, len(profiles))
		for n := range profiles {
			names = append(names, n)
		}
		sort.Strings(names)
		return fmt.Errorf("unknown tier %q (have: %s)", *profile, strings.Join(names, ", "))
	}
	// A seat's binding and the seat itself must be written by the same decision. If
	// the target's serving template cannot place the seats, `install render` refuses
	// — so seeding a binding for that target would leave a config naming an alias
	// nothing will ever serve, which is the state this whole schema exists to make
	// unrepresentable. Both halves refuse together.
	if len(p.MediaSeats) > 0 {
		if err := seatsPlaceable(*goos, p.Backend); err != nil {
			return fmt.Errorf("tier %s: %w", *profile, err)
		}
	}
	// Detect once, here, exactly as install render does. A box without the hand-built
	// venv binds the seat's declared fallback and says why, rather than advertising an
	// agent model nothing serves.
	strataActive := detectStrataSeat(p, strataRuntimeFlags{strataDir: *strataDir, modelsDir: *strataModels, seatDir: *strataSeatDir}.resolve(*home, *strataModels, *goos), os.Stderr)
	vllmActive, extraActive := detectVLLMSeats(p, vllmRuntimeFlags{venv: *vllmVenv, hfHome: *hfHome, seatDir: *vllmSeatDir}.resolve(*home), os.Stderr)
	seed, err := tierseed.Resolve(p, *profile, tierseed.Options{
		Home: *home, GOOS: *goos, RAMTier: *ramTier, StrataSeatActive: strataActive, VLLMSeatActive: vllmActive, ExtraVLLMSeatsActive: extraActive,
	})
	if err != nil {
		return err
	}
	if ids := splitIDs(*accelerators); len(ids) > 0 {
		doc, err := tierseed.ParseDoc(raw)
		if err != nil {
			return err
		}
		accSeed, err := tierseed.ResolveAccelerators(doc.Accelerators, ids,
			accelOptions(tierseed.Options{Home: *home, GOOS: *goos, AxeraHome: *axeraHome}, *hailoHome, *coralHome, *rknpuHome))
		if err != nil {
			return err
		}
		if seed == nil {
			seed = map[string]any{}
		}
		for k, v := range accSeed {
			seed[k] = v
		}
	}
	if seed == nil {
		fmt.Println("tier", *profile, "ships no media configuration — it serves text only until an operator binds media by hand")
		return nil
	}
	b, err := json.MarshalIndent(seed, "", "  ")
	if err != nil {
		return err
	}
	fmt.Println(string(b))
	return nil
}

// splitIDs turns a comma-separated flag into trimmed, non-empty ids.
func splitIDs(v string) []string {
	var out []string
	for _, p := range strings.Split(v, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// accelOptions fills every accelerator home of a tierseed.Options: each is its
// --<device>-home flag ("" when the verb has none), else its environment variable,
// else <home>/<device> (homeOr). `install seed`, `install plan` and `audit-config`
// all resolve accelerator seeds, and the resolver refuses a token whose home is
// empty, so each must supply EVERY device's home — a verb that passed only the
// Hailo's failed on any box that also lists another device. A new device is one
// line here. The Axera home rides in on opt.AxeraHome (the --axera-home flag, "" when the
// verb has none) so the positional signature every caller uses stays as it is.
func accelOptions(opt tierseed.Options, hailoFlag, coralFlag, rknpuFlag string) tierseed.Options {
	opt.HailoHome = homeOr(hailoFlag, "HAILO_HOME", opt.Home, "hailo")
	opt.CoralHome = homeOr(coralFlag, "CORAL_HOME", opt.Home, "coral")
	opt.RknpuHome = homeOr(rknpuFlag, "RKNPU_HOME", opt.Home, "rknpu")
	opt.AxeraHome = homeOr(opt.AxeraHome, "AXERA_HOME", opt.Home, "axera")
	return opt
}

// homeOr resolves an accelerator home: the flag, else the environment variable,
// else <home>/<sub>. Never empty when home is set — an empty token would render
// a launcher path at the filesystem root (tierseed refuses that anyway).
func homeOr(flag, env, home, sub string) string {
	if flag != "" {
		return flag
	}
	if v := os.Getenv(env); v != "" {
		return v
	}
	if home == "" {
		return ""
	}
	return strings.TrimRight(strings.ReplaceAll(home, `\`, "/"), "/") + "/" + sub
}

// runInstallTierInfo prints one tier's serving identity from the embedded table —
// backend and alt_backends — so a shell installer can write an honest manifest
// without parsing profiles.json itself. --json is the only shape (the wrappers pipe
// it to jq); a human reads the tier docs instead.
func runInstallTierInfo(args []string) error {
	fs := flag.NewFlagSet("install tier-info", flag.ExitOnError)
	profileID := fs.String("profile", "", "tier id (required)")
	asJSON := fs.Bool("json", false, "emit JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *profileID == "" {
		return fmt.Errorf("install tier-info: --profile is required")
	}
	var doc struct {
		Profiles map[string]servingProfile `json:"profiles"`
	}
	if err := json.Unmarshal(embeddedProfiles, &doc); err != nil {
		return err
	}
	p, ok := doc.Profiles[*profileID]
	if !ok {
		return fmt.Errorf("install tier-info: unknown tier %q", *profileID)
	}
	alts := p.AltBackends
	if alts == nil {
		alts = []string{}
	}
	out := map[string]any{"profile": *profileID, "backend": p.Backend, "alt_backends": alts}
	if !*asJSON {
		fmt.Printf("profile: %s\nbackend: %s\nalt_backends: %v\n", *profileID, p.Backend, alts)
		return nil
	}
	enc := json.NewEncoder(os.Stdout)
	return enc.Encode(out)
}
