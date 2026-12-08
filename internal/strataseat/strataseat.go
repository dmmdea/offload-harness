// Package strataseat is the tier schema's declaration of a Strata inference seat
// (https://github.com/Niko1221/Strata) — parallel to internal/vllmseat for vLLM.
//
// Unlike vLLM (which on Windows runs inside WSL2 behind a proxy unit), Strata
// ships native prebuilt Windows and Linux CUDA binaries and a self-contained
// Python Control server (`strata.py serve --config ...`). llama-swap spawns the
// server directly as a foreground child process on 127.0.0.1:${PORT}, checks
// `/health`, and reaps the engine cleanly on idle TTL unload (INV-2: ttl 300).
//
// Two engine binaries live in one Strata generation directory:
//
//   - `strata`: the `qwen4exp` GGUF engine (Unsloth UD-* and ISTA-DASLab GSQ-RCO-*
//     GGUFs after trunk40 split + iq_pack). Supports multi-GPU `--layer-split auto`,
//     parallel batching (`--batch`), int8 KV cache, and MTP speculative drafting.
//   - `strata-q4-lite`: the standalone `.strata` pack host (`Compact`, `Balanced`,
//     `Ultra` packs). Single-GPU only (does not take `--layer-split`).
package strataseat

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"

	"github.com/dmmdea/offload-harness/internal/core"
)

// Engine binaries bundled in a Strata release generation.
const (
	EngineGGUF = "strata"
	EnginePack = "strata-q4-lite"

	ArchQwen4 = "qwen4exp_q4_lite"

	DefaultKVType             = "int8"
	DefaultEffort             = "high"
	DefaultPrefill            = 4096
	DefaultTTL                = 300
	DefaultHealthCheckTimeout = 300
)

// Spec is the `strata_seat` object in setup/templates/profiles.json.
type Spec struct {
	// ID is the canonical llama-swap model id (e.g. "qwen4-35b-a3b-strata").
	ID string `json:"id"`
	// Aliases are additional model names llama-swap accepts for this seat. The
	// first alias (typically "agent-pool") is what config_seed.agent_model binds.
	Aliases []string `json:"aliases,omitempty"`
	// Engine is EngineGGUF ("strata") or EnginePack ("strata-q4-lite").
	Engine string `json:"engine"`
	// Arch is Strata's run-config architecture tag (default ArchQwen4).
	Arch string `json:"arch,omitempty"`
	// ModelDir is the folder under ModelsDir holding the model weights and
	// prepared artifacts (e.g. "qwen4-35b-a3b").
	ModelDir string `json:"model_dir"`
	// ModelFile is the relative file inside ModelDir passed to `--native` /
	// `--native-dense-gguf` (EngineGGUF, e.g. "trunk40.gguf") or `--model`
	// (EnginePack, e.g. "Qwen4-35B-A3B-Ultra.strata").
	ModelFile string `json:"model_file"`
	// PackDir is the iq_pack directory inside ModelDir (`--pack`), required for
	// EngineGGUF (e.g. "pack-UD-Q4_K_XL") and empty for EnginePack.
	PackDir string `json:"pack_dir,omitempty"`
	// PLEFile is the Per-Layer Embedding (n-gram) GGUF shard inside ModelDir
	// (`--ple-gguf`), shared by both engines.
	PLEFile string `json:"ple_file"`
	// ExpertProfile is the uniform/calibrated STRP profile inside ModelDir
	// (`--expert-profile`), used by EngineGGUF (e.g. "expert-profile-40x256.bin").
	ExpertProfile string `json:"expert_profile,omitempty"`
	// TokenizerDir is the subdirectory inside ModelDir carrying tokenizer.json,
	// tokenizer_config.json, chat_template.jinja and generation_config.json
	// (default "tokenizer").
	TokenizerDir string `json:"tokenizer_dir,omitempty"`
	// MTPPath is the optional speculative draft layer path inside ModelDir:
	// a directory (e.g. "mtp-rt-blk40") for EngineGGUF or a `.strata` file
	// (e.g. "Qwen4-35B-A3B-MTP.strata") for EnginePack. Active only when present
	// on disk so a box without the optional drafter still starts cleanly.
	MTPPath string `json:"mtp_path,omitempty"`
	// SpecK is the draft length K (`qwen4_mtp_spec` / `--spec`). Default 3 when
	// MTP is present, 2 for plain EngineGGUF decode.
	SpecK int `json:"spec_k,omitempty"`
	// VisionMMProj is the optional multimodal projector GGUF inside ModelDir
	// (e.g. "mmproj-BF16.gguf") for EngineGGUF seats. Active only when both the
	// projector file and `strata-vision[.exe]` exist on disk.
	VisionMMProj string `json:"vision_mmproj,omitempty"`
	// VisionGPU runs the multimodal projector on GPU (~700 MiB VRAM reserve)
	// when true, or on CPU (0 VRAM, default) when false.
	VisionGPU bool `json:"vision_gpu,omitempty"`
	// VisionMaxTokens caps image tokens emitted by strata-vision (default 1024).
	VisionMaxTokens int `json:"vision_max_tokens,omitempty"`
	// VisionThreads sets CPU threads for strata-vision when VisionGPU is false (default 8).
	VisionThreads int `json:"vision_threads,omitempty"`
	// MaxContext is the served context window in tokens (`--max-context` on
	// EngineGGUF, `--max-ctx` on EnginePack).
	MaxContext int `json:"max_context"`
	// KVType is `--kv`: "int8" (default), "fp16", "k8v4", "fp8", or "q4_0".
	KVType string `json:"kv_type,omitempty"`
	// Parallel is the concurrent slot count (`--batch` / `--parallel` and
	// llama-swap `concurrencyLimit`). 0/1 = single slot.
	Parallel int `json:"parallel,omitempty"`
	// Prefill is `--prefill` chunk size for EngineGGUF (default 4096).
	Prefill int `json:"prefill,omitempty"`
	// VRAMReserveMiB is `--vram-reserve-mib` (EngineGGUF) or `--vram-reserve`
	// (EnginePack). 0 lets the engine apply its own default.
	VRAMReserveMiB int `json:"vram_reserve_mib,omitempty"`
	// LayerSplit is `--layer-split` (e.g. "auto") for multi-GPU EngineGGUF seats.
	// Refused on EnginePack, which is single-GPU only.
	LayerSplit string `json:"layer_split,omitempty"`
	// Device is the CUDA_VISIBLE_DEVICES pin (CUDA indices or GPU-<uuid>s).
	Device string `json:"device,omitempty"`
	// Effort is the Qwen4 default thinking effort: "off", "low", "high" (default),
	// or "xhigh".
	Effort string `json:"effort,omitempty"`
	// ExtraArgs are additional engine CLI flags appended verbatim (e.g.
	// ["--trim-stage-weights"]).
	ExtraArgs []string `json:"extra_args,omitempty"`
	// ExtraEnv are extra environment variables written into the Strata run config
	// (e.g. {"STRATA_PIPED_CONCURRENT": "1", "STRATA_MTP_STAGE0": "1"}).
	ExtraEnv map[string]string `json:"extra_env,omitempty"`
	// HealthCheckTimeout is the llama-swap startup ceiling in seconds (default 300).
	HealthCheckTimeout int `json:"health_check_timeout,omitempty"`
	// TTL is the llama-swap idle unload timeout in seconds (default 300, INV-2).
	TTL int `json:"ttl,omitempty"`

	// Fallback is the llama.cpp seat name served when Strata or weights are absent
	// (and no vllm_seat is active).
	Fallback       string `json:"fallback"`
	FallbackCtx    int    `json:"fallback_ctx,omitempty"`
	FallbackDevice string `json:"fallback_device,omitempty"`

	// Bound-lane agent settings seeded into config.json when this seat is active.
	AgentTimeoutSec    int                 `json:"agent_timeout_sec,omitempty"`
	AgentMaxTokens     int                 `json:"agent_max_tokens,omitempty"`
	AgentThinking      string              `json:"agent_thinking,omitempty"`
	AgentSampling      *core.AgentSampling `json:"agent_sampling,omitempty"`
	AgentSamplingFinal *core.AgentSampling `json:"agent_sampling_final,omitempty"`
	HostRAMGiB         float64             `json:"host_ram_gib,omitempty"`
	Notes              string              `json:"notes,omitempty"`
}

// Runtime is the per-machine deployment layout supplied at render/artifact time.
type Runtime struct {
	// StrataDir is the live Strata generation directory (holding strata.py,
	// python/, strata[.exe], strata-q4-lite[.exe]).
	StrataDir string `json:"strata_dir,omitempty"`
	// ModelsDir is the root models directory under which Spec.ModelDir lives.
	ModelsDir string `json:"models_dir,omitempty"`
	// SeatDir is where `strata-<id>.json` is written (default <home>/seat).
	SeatDir string `json:"seat_dir,omitempty"`
	// GOOS is the target OS ("windows" or "linux"). Empty defaults to runtime.GOOS.
	GOOS string `json:"goos,omitempty"`
	// DeviceOverride replaces Spec.Device when a box pins cards by GPU-<uuid>.
	DeviceOverride string `json:"device_override,omitempty"`
}

// Detection is the on-box readiness check for a Strata seat.
type Detection struct {
	Ready     bool
	Reason    string
	StrataDir string
	EngineBin string
	ModelPath string
	PLEPath   string
	PackPath  string
	MTPPath   string
}

var (
	seatIDRe  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
	deviceRe  = regexp.MustCompile(`^([0-9]+|(GPU|MIG)-[A-Za-z0-9-]+)(,([0-9]+|(GPU|MIG)-[A-Za-z0-9-]+))*$`)
	validKV   = map[string]bool{"": true, "int8": true, "fp16": true, "k8v4": true, "fp8": true, "q4_0": true}
	validEff  = map[string]bool{"": true, "off": true, "low": true, "high": true, "xhigh": true}
	validThnk = map[string]bool{"": true, "auto": true, "off": true, "on": true}
)

// Validate checks a tier's strata_seat declaration at authoring/parse time.
func (s Spec) Validate(tier string) error {
	var problems []string
	if !seatIDRe.MatchString(s.ID) {
		problems = append(problems, fmt.Sprintf("id %q must be 1..64 chars of [A-Za-z0-9._-]", s.ID))
	}
	seen := map[string]bool{strings.ToLower(s.ID): true}
	for _, a := range s.Aliases {
		if !seatIDRe.MatchString(a) {
			problems = append(problems, fmt.Sprintf("alias %q must be 1..64 chars of [A-Za-z0-9._-]", a))
			continue
		}
		if seen[strings.ToLower(a)] {
			problems = append(problems, fmt.Sprintf("duplicate seat name/alias %q", a))
		}
		seen[strings.ToLower(a)] = true
	}
	switch s.Engine {
	case EngineGGUF:
		if strings.TrimSpace(s.PackDir) == "" {
			problems = append(problems, "engine \"strata\" requires pack_dir (the iq_pack output folder)")
		}
	case EnginePack:
		if strings.TrimSpace(s.LayerSplit) != "" {
			problems = append(problems, "engine \"strata-q4-lite\" is single-GPU only and cannot set layer_split")
		}
	default:
		problems = append(problems, fmt.Sprintf("engine %q must be %q or %q", s.Engine, EngineGGUF, EnginePack))
	}
	if strings.TrimSpace(s.ModelDir) == "" {
		problems = append(problems, "model_dir is required")
	}
	if strings.TrimSpace(s.ModelFile) == "" {
		problems = append(problems, "model_file is required")
	}
	if strings.TrimSpace(s.PLEFile) == "" {
		problems = append(problems, "ple_file is required")
	}
	if s.MaxContext < 4096 {
		problems = append(problems, fmt.Sprintf("max_context %d must be >= 4096", s.MaxContext))
	}
	if !validKV[s.KVType] {
		problems = append(problems, fmt.Sprintf("kv_type %q must be int8, fp16, k8v4, fp8, or q4_0", s.KVType))
	}
	if !validEff[s.Effort] {
		problems = append(problems, fmt.Sprintf("effort %q must be off, low, high, or xhigh", s.Effort))
	}
	if !validThnk[s.AgentThinking] {
		problems = append(problems, fmt.Sprintf("agent_thinking %q must be auto, off, or on", s.AgentThinking))
	}
	if s.Device != "" && !deviceRe.MatchString(s.Device) {
		problems = append(problems, fmt.Sprintf("device %q must be a comma-separated list of CUDA indices or GPU-<uuid>s", s.Device))
	}
	if s.Parallel < 0 || s.Parallel > 64 {
		problems = append(problems, fmt.Sprintf("parallel %d must be 0..64", s.Parallel))
	}
	if s.TTL < 0 || s.TTL > 300 {
		problems = append(problems, fmt.Sprintf("ttl %d violates INV-2 (must be 0 for default 300, or 1..300)", s.TTL))
	}
	if strings.TrimSpace(s.Fallback) == "" {
		problems = append(problems, "fallback is required (the seat served when Strata or weights are absent)")
	}
	if len(problems) > 0 {
		return fmt.Errorf("tier %s strata_seat: %s", tier, strings.Join(problems, "; "))
	}
	return nil
}

// Validate checks that a Runtime has every path required to render a Strata seat.
func (rt Runtime) Validate() error {
	var missing []string
	for _, f := range []struct{ name, val string }{
		{"strata_dir", rt.StrataDir},
		{"models_dir", rt.ModelsDir},
		{"seat_dir", rt.SeatDir},
	} {
		v := strings.TrimSpace(f.val)
		if v == "" {
			missing = append(missing, f.name)
			continue
		}
		if strings.ContainsAny(v, "\"\n\r$") {
			return fmt.Errorf("strata runtime %s %q contains invalid characters", f.name, v)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("strata runtime missing: %s", strings.Join(missing, ", "))
	}
	return nil
}

func (rt Runtime) targetOS() string {
	if rt.GOOS != "" {
		return rt.GOOS
	}
	return runtime.GOOS
}

func (s Spec) EffectiveArch() string {
	if s.Arch != "" {
		return s.Arch
	}
	return ArchQwen4
}

func (s Spec) EffectiveKVType() string {
	if s.KVType != "" {
		return s.KVType
	}
	return DefaultKVType
}

func (s Spec) EffectiveEffort() string {
	if s.Effort != "" {
		return s.Effort
	}
	return DefaultEffort
}

func (s Spec) EffectivePrefill() int {
	if s.Prefill > 0 {
		return s.Prefill
	}
	return DefaultPrefill
}

func (s Spec) EffectiveTTL() int {
	if s.TTL > 0 {
		return s.TTL
	}
	return DefaultTTL
}

func (s Spec) EffectiveHealthCheckTimeout() int {
	if s.HealthCheckTimeout > 0 {
		return s.HealthCheckTimeout
	}
	return DefaultHealthCheckTimeout
}

func (s Spec) EffectiveTokenizerDir() string {
	if s.TokenizerDir != "" {
		return s.TokenizerDir
	}
	if s.Engine == EngineGGUF && s.PackDir != "" {
		return slashJoin(s.PackDir, "tokenizer")
	}
	return "tokenizer"
}

func (s Spec) EffectiveDevice(rt Runtime) string {
	if d := strings.TrimSpace(rt.DeviceOverride); d != "" {
		return d
	}
	return strings.TrimSpace(s.Device)
}

func (s Spec) PrimaryName() string {
	if len(s.Aliases) > 0 {
		return s.Aliases[0]
	}
	return s.ID
}

func (s Spec) ConfigFilename() string {
	return "strata-" + s.ID + ".json"
}

func (s Spec) ConfigPath(rt Runtime) string {
	return slashJoin(rt.SeatDir, s.ConfigFilename())
}

// Detect inspects the local machine for Strata binaries and the seat's model files.
func (s Spec) Detect(rt Runtime) Detection {
	d := Detection{StrataDir: rt.StrataDir}
	if strings.TrimSpace(rt.StrataDir) == "" {
		d.Reason = "strata_dir is not set"
		return d
	}
	script := filepath.Join(rt.StrataDir, "strata.py")
	if !fileExists(script) {
		d.Reason = fmt.Sprintf("Strata Control bundle not installed (%s not found)", script)
		return d
	}
	if rt.targetOS() == "windows" {
		if !fileExists(filepath.Join(rt.StrataDir, "python", "python.exe")) {
			d.Reason = fmt.Sprintf("Strata bundled Python not found under %s", rt.StrataDir)
			return d
		}
	} else {
		if !fileExists(filepath.Join(rt.StrataDir, "bin", "strata")) &&
			!fileExists(filepath.Join(rt.StrataDir, "python", "bin", "python3")) {
			d.Reason = fmt.Sprintf("Strata CLI launcher not found under %s", rt.StrataDir)
			return d
		}
	}
	ext := ""
	if rt.targetOS() == "windows" {
		ext = ".exe"
	}
	engBin := filepath.Join(rt.StrataDir, s.Engine+ext)
	d.EngineBin = engBin
	if !fileExists(engBin) {
		d.Reason = fmt.Sprintf("Strata engine binary %s not found", engBin)
		return d
	}
	if strings.TrimSpace(rt.ModelsDir) == "" {
		d.Reason = "models_dir is not set"
		return d
	}
	modelRoot := filepath.Join(rt.ModelsDir, filepath.FromSlash(s.ModelDir))
	d.ModelPath = filepath.Join(modelRoot, filepath.FromSlash(s.ModelFile))
	if !fileExists(d.ModelPath) {
		d.Reason = fmt.Sprintf("model file %s not found", d.ModelPath)
		return d
	}
	d.PLEPath = filepath.Join(modelRoot, filepath.FromSlash(s.PLEFile))
	if !fileExists(d.PLEPath) {
		d.Reason = fmt.Sprintf("PLE table %s not found", d.PLEPath)
		return d
	}
	if s.Engine == EngineGGUF {
		d.PackPath = filepath.Join(modelRoot, filepath.FromSlash(s.PackDir))
		if !dirExists(d.PackPath) {
			d.Reason = fmt.Sprintf("prepared pack folder %s not found (run strata qwen4_split_gguf + iq_pack)", d.PackPath)
			return d
		}
	}
	tokDir := filepath.Join(modelRoot, filepath.FromSlash(s.EffectiveTokenizerDir()))
	if !fileExists(filepath.Join(tokDir, "vocab.json")) {
		d.Reason = fmt.Sprintf("Strata tokenizer vocab.json not found in %s", tokDir)
		return d
	}
	if s.MTPPath != "" {
		mtp := filepath.Join(modelRoot, filepath.FromSlash(s.MTPPath))
		if pathExists(mtp) {
			d.MTPPath = mtp
		}
	}
	d.Ready = true
	return d
}

// RunConfig builds the Strata JSON run config consumed by `strata serve --config`.
func (s Spec) RunConfig(rt Runtime) (map[string]any, error) {
	if err := rt.Validate(); err != nil {
		return nil, err
	}
	ext := ""
	if rt.targetOS() == "windows" {
		ext = ".exe"
	}
	strataDir := slashClean(rt.StrataDir)
	modelRoot := slashJoin(rt.ModelsDir, s.ModelDir)
	exePath := slashJoin(strataDir, s.Engine+ext)
	modelPath := slashJoin(modelRoot, s.ModelFile)
	plePath := slashJoin(modelRoot, s.PLEFile)
	tokPath := slashJoin(modelRoot, s.EffectiveTokenizerDir())

	var args []string
	switch s.Engine {
	case EngineGGUF:
		packPath := slashJoin(modelRoot, s.PackDir)
		args = append(args,
			"--pack", packPath,
			"--native", modelPath,
			"--native-dense-gguf", modelPath,
			"--ple-gguf", plePath,
		)
		if s.ExpertProfile != "" {
			args = append(args, "--expert-profile", slashJoin(modelRoot, s.ExpertProfile))
		}
		args = append(args, "--expert-cache", "auto", "--prefill", strconv.Itoa(s.EffectivePrefill()))
		if s.VRAMReserveMiB > 0 {
			args = append(args, "--vram-reserve-mib", strconv.Itoa(s.VRAMReserveMiB))
		}
		args = append(args, "--kv", s.EffectiveKVType(), "--max-context", strconv.Itoa(s.MaxContext))
		if s.LayerSplit != "" {
			args = append(args, "--layer-split", s.LayerSplit)
		}
		if s.Parallel > 1 {
			args = append(args, "--batch", strconv.Itoa(s.Parallel))
		}
		// Plain `--spec 2` is required for native packs even without MTP; when
		// `qwen4_mtp` is set below, Strata's serve layer replaces `--spec 2`
		// with `--mtp <rt> --spec <K> --spec-min-p 0.5`.
		args = append(args, "--spec", "2")
	case EnginePack:
		args = append(args,
			"--model", modelPath,
			"--ple-gguf", plePath,
			"--max-ctx", strconv.Itoa(s.MaxContext),
			"--kv", s.EffectiveKVType(),
		)
		if s.VRAMReserveMiB > 0 {
			args = append(args, "--vram-reserve", strconv.Itoa(s.VRAMReserveMiB))
		}
		if s.Parallel > 1 {
			args = append(args, "--parallel", strconv.Itoa(s.Parallel))
		}
	default:
		return nil, fmt.Errorf("unknown strata engine %q", s.Engine)
	}
	args = append(args, s.ExtraArgs...)

	var visionBlock map[string]any
	if s.VisionMMProj != "" && s.Engine == EngineGGUF {
		mmprojFull := slashJoin(modelRoot, s.VisionMMProj)
		vexeFull := slashJoin(strataDir, "strata-vision"+ext)
		localOS := rt.targetOS() == runtime.GOOS
		if !localOS || (fileExists(filepath.FromSlash(mmprojFull)) && fileExists(filepath.FromSlash(vexeFull))) {
			hasVisionFlag := false
			for _, a := range args {
				if a == "--vision" {
					hasVisionFlag = true
					break
				}
			}
			if !hasVisionFlag {
				args = append(args, "--vision")
			}
			maxTok := s.VisionMaxTokens
			if maxTok <= 0 {
				maxTok = 1024
			}
			threads := s.VisionThreads
			if threads <= 0 {
				threads = 8
			}
			visionBlock = map[string]any{
				"exe":        vexeFull,
				"mmproj":     mmprojFull,
				"model":      modelPath,
				"gpu":        s.VisionGPU,
				"max_tokens": maxTok,
				"threads":    threads,
			}
		}
	}

	effort := s.EffectiveEffort()
	thinkSwitch := "on"
	if effort == "off" {
		thinkSwitch = "off"
	}

	cfg := map[string]any{
		"exe":                 exePath,
		"args":                args,
		"cwd":                 strataDir,
		"tokenizer":           tokPath,
		"model_name":          s.ID,
		"arch":                s.EffectiveArch(),
		"lib_dirs":            []string{strataDir},
		"drafting":            "off",
		"effort":              effort,
		"thinking":            thinkSwitch,
		"ui_thinking_written": thinkSwitch,
		// llama-swap proxies requests from loopback and tailnet clients with
		// their original Host header; binding 127.0.0.1 keeps Strata local.
		"allowed_hosts": []string{"*"},
	}
	if len(s.Aliases) > 0 {
		cfg["aliases"] = append([]string(nil), s.Aliases...)
	}
	if s.Parallel > 1 {
		cfg["parallel"] = s.Parallel
	}
	if visionBlock != nil {
		cfg["vision"] = visionBlock
	}
	if s.MTPPath != "" {
		mtpFull := slashJoin(modelRoot, s.MTPPath)
		// Emit MTP keys when writing for another machine OR when the optional
		// drafter is actually present on disk (so a missing optional drafter
		// does not break startup).
		localOS := rt.targetOS() == runtime.GOOS
		if !localOS || pathExists(filepath.FromSlash(mtpFull)) {
			cfg["qwen4_mtp"] = mtpFull
			cfg["qwen4_mtp_mode"] = "auto"
			specK := s.SpecK
			if specK <= 0 {
				specK = 3
			}
			cfg["qwen4_mtp_spec"] = specK
		}
	}
	envMap := map[string]string{
		"CUDA_DEVICE_ORDER": "PCI_BUS_ID",
	}
	for k, v := range s.ExtraEnv {
		envMap[k] = v
	}
	if len(envMap) > 0 {
		cfg["env"] = envMap
	}
	return cfg, nil
}

// Artifacts returns the files to write into rt.SeatDir (filename -> contents).
func (s Spec) Artifacts(rt Runtime) (map[string]string, error) {
	cfg, err := s.RunConfig(rt)
	if err != nil {
		return nil, err
	}
	b, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return nil, err
	}
	return map[string]string{
		s.ConfigFilename(): string(b) + "\n",
	}, nil
}

// Entry renders the llama-swap YAML model block for this Strata seat.
func (s Spec) Entry(rt Runtime) string {
	var b strings.Builder
	fmt.Fprintf(&b, "  %s:\n", s.ID)
	if len(s.Aliases) > 0 {
		fmt.Fprintf(&b, "    aliases: [%s]\n", strings.Join(s.Aliases, ", "))
	}

	var envItems []string
	envItems = append(envItems, `"STRATA_ALLOWED_HOSTS=*"`)
	envItems = append(envItems, `"PYTHONUTF8=1"`, `"PYTHONNOUSERSITE=1"`)
	if dev := s.EffectiveDevice(rt); dev != "" {
		envItems = append(envItems, `"CUDA_DEVICE_ORDER=PCI_BUS_ID"`, fmt.Sprintf("%q", "CUDA_VISIBLE_DEVICES="+dev))
	}
	if len(s.ExtraEnv) > 0 {
		keys := make([]string, 0, len(s.ExtraEnv))
		for k := range s.ExtraEnv {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if k == "CUDA_DEVICE_ORDER" || k == "CUDA_VISIBLE_DEVICES" || k == "STRATA_ALLOWED_HOSTS" {
				continue
			}
			envItems = append(envItems, fmt.Sprintf("%q", k+"="+s.ExtraEnv[k]))
		}
	}
	fmt.Fprintf(&b, "    env: [%s]\n", strings.Join(envItems, ", "))

	strataDir := slashClean(rt.StrataDir)
	cfgPath := s.ConfigPath(rt)
	var launch string
	if rt.targetOS() == "windows" {
		// Launch bundled Python directly (no cmd.exe wrapper) so llama-swap
		// terminates Strata cleanly on idle TTL unload and frees GPU VRAM.
		launch = fmt.Sprintf("%s/python/python.exe %s/strata.py", strataDir, strataDir)
	} else {
		launch = fmt.Sprintf("%s/bin/strata", strataDir)
	}
	fmt.Fprintf(&b, "    cmd: >-\n      %s serve --config %s --host 127.0.0.1 --port ${PORT} --offline\n", launch, cfgPath)
	b.WriteString("    checkEndpoint: /health\n")
	if s.Parallel > 0 {
		fmt.Fprintf(&b, "    concurrencyLimit: %d\n", s.Parallel)
	}
	fmt.Fprintf(&b, "    ttl: %d", s.EffectiveTTL())
	return b.String()
}

// Bindings returns the config.json seed keys written when this Strata seat is active.
func (s Spec) Bindings() map[string]any {
	out := map[string]any{
		"agent_model":      s.PrimaryName(),
		"agent_ctx_tokens": s.MaxContext,
		"strata_seats":     []string{s.ID},
	}
	if s.AgentTimeoutSec > 0 {
		out["agent_timeout_sec"] = s.AgentTimeoutSec
	}
	if s.AgentMaxTokens > 0 {
		out["agent_max_tokens"] = s.AgentMaxTokens
	}
	if s.AgentThinking != "" {
		out["agent_thinking"] = s.AgentThinking
	}
	if s.AgentSampling != nil {
		out["agent_sampling"] = s.AgentSampling
	}
	if s.AgentSamplingFinal != nil {
		out["agent_sampling_final"] = s.AgentSamplingFinal
	}
	if s.HostRAMGiB > 0 {
		out["agent_seat_host_ram_gib"] = s.HostRAMGiB
	}
	return out
}

// FallbackBindings returns the config.json seed keys when Strata is absent and no
// vllm_seat takes over.
func (s Spec) FallbackBindings() map[string]any {
	out := map[string]any{}
	if s.Fallback != "" {
		out["agent_model"] = s.Fallback
	}
	if s.FallbackCtx > 0 {
		out["agent_ctx_tokens"] = s.FallbackCtx
	}
	return out
}

func slashClean(p string) string {
	return strings.TrimRight(strings.ReplaceAll(strings.TrimSpace(p), `\`, "/"), "/")
}

func slashJoin(a, b string) string {
	a, b = slashClean(a), strings.TrimLeft(strings.ReplaceAll(strings.TrimSpace(b), `\`, "/"), "/")
	if a == "" {
		return b
	}
	if b == "" {
		return a
	}
	return a + "/" + b
}

func fileExists(p string) bool {
	st, err := os.Stat(p)
	return err == nil && !st.IsDir()
}

func dirExists(p string) bool {
	st, err := os.Stat(p)
	return err == nil && st.IsDir()
}

func pathExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}
