// Package mediacap DERIVES this machine's media capability from its config,
// using the same bindings the pipeline routes on — so no surface has to DECLARE
// what the box can do.
//
// A declared capability map is not merely stale, it is worse than none: it was
// wrong the moment a box changed engines. `offload_status` hardcoded
// "image_engine": "ComfyUI (local)" and handed that to an autonomous planner on a
// node whose `imagegen_engine` is "sdcpp" and which has no ComfyUI at all; doctor
// checked model aliases only, so it reported green while `generate_image` deferred
// on a render script that was not on disk. Both surfaces now read from here.
//
// Three verdicts, and the middle one is the whole point:
//
//   - CONFIGURED — bound, and every file it names exists. For the render-script
//     routes that includes what the script loads: the model files of its graph,
//     the custom-node classes it names, and the TTS python + weights for voice
//     (routeneeds.go) — a script on disk over missing weights is not a capability.
//   - NOT CONFIGURED — no binding on this box. The task defers by design; that is
//     a legitimate state, not a fault.
//   - BOUND-BUT-MISSING — the config names a file that is not there. The task
//     defers at call time with a runner error, and until now nothing reported it.
//
// Existence is checked the way the runners resolve it: a relative script path
// against the EXECUTABLE's directory (gpugen.ResolveScript's rule — an MCP host
// spawns the server with no meaningful cwd), an executable binding by stat when it
// is a path and by PATH lookup when it is a bare name ("node", "ffmpeg").
package mediacap

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/dmmdea/offload-harness/internal/config"
	"github.com/dmmdea/offload-harness/internal/gpugen"
	"github.com/dmmdea/offload-harness/internal/hfinstall"
	"github.com/dmmdea/offload-harness/internal/mediaops"
)

// State is a route's derived verdict.
type State string

const (
	Configured      State = "CONFIGURED"
	NotConfigured   State = "NOT CONFIGURED"
	BoundButMissing State = "BOUND-BUT-MISSING"
)

// Route is one file-backed media capability on THIS machine. Model-alias routes
// (vision/stt) are deliberately absent: their reachability is a live /v1/models
// question, answered by doctor's alias diff and offload_status's roster probe.
type Route struct {
	// Name is the offload task this route serves ("generate_image",
	// "generate_audio:music", ...) — the vocabulary a caller already has.
	Name string
	// Engine is what actually runs it on this box ("sdcpp", "comfyui",
	// "chatterbox-tts", "acestep", "pil", "gimp", "ffmpeg", "runtime").
	Engine string
	State  State
	// Detail names the bindings behind the verdict: what resolved, or exactly
	// which path is absent / which config key is empty.
	Detail string
	// Prereq marks a shared dependency (the node runtime, the ComfyUI install)
	// rather than a task route. A missing prereq breaks the CONFIGURED routes
	// above it, which is precisely why it is reported next to them.
	Prereq bool
}

// OK reports whether this route can run right now.
func (r Route) OK() bool { return r.State == Configured }

// Routes derives every file-backed media route for cfg against the real
// filesystem, resolving relative script paths against the running executable's
// directory exactly like the pipeline does. Custom-node classes are decided from
// <comfy_dir>/custom_nodes on disk (DiskNodeCheck): offload_status and acceptance call
// this, and neither may make a network call per route.
func Routes(cfg config.Config) []Route {
	return RoutesChecked(cfg, DiskNodeCheck)
}

// RoutesChecked is Routes with the custom-node decision injected: `doctor` passes
// LiveNodeChecker, which asks a ComfyUI that is already running and falls back to disk.
func RoutesChecked(cfg config.Config, nodes NodeChecker) []Route {
	exeDir := ""
	if exe, err := os.Executable(); err == nil {
		exeDir = filepath.Dir(exe)
	}
	return routesWith(cfg, exeDir, nodes)
}

// routesIn is Routes with an injectable executable dir (unit-testable).
func routesIn(cfg config.Config, exeDir string) []Route {
	return routesWith(cfg, exeDir, DiskNodeCheck)
}

// routesWith derives the routes with both seams injected.
func routesWith(cfg config.Config, exeDir string, nodes NodeChecker) []Route {
	var out []Route
	comfyUsed := false // any bound route that drives a ComfyUI install
	nodeUsed := false  // any bound route that shells out to a render script

	// --- generate_image: the engine seam decides which bindings even apply ---
	if cfg.ImageGenEngine == "sdcpp" {
		switch {
		case cfg.SdcppBin == "" || cfg.SdcppModel == "":
			out = append(out, Route{Name: "generate_image", Engine: "sdcpp", State: NotConfigured,
				Detail: "imagegen_engine is sdcpp but sdcpp_bin/sdcpp_model is unset"})
		default:
			nodeUsed = true
			script := cfg.SdcppScript
			if script == "" {
				script = "render/sdcpp-generate.mjs" // the pipeline's own fallback
			}
			out = append(out, fileRoute("generate_image", "sdcpp", exeDir,
				binding{key: "sdcpp_bin", value: cfg.SdcppBin, kind: binaryBinding},
				binding{key: "sdcpp_model", value: cfg.SdcppModel, kind: fileBinding},
				binding{key: "sdcpp_script", value: script, kind: scriptBinding},
			))
		}
	} else if cfg.ImageGenScript == "" {
		out = append(out, Route{Name: "generate_image", Engine: "comfyui", State: NotConfigured,
			Detail: "imagegen_script is unset"})
	} else {
		comfyUsed, nodeUsed = true, true
		r := fileRoute("generate_image", "comfyui", exeDir,
			binding{key: "imagegen_script", value: cfg.ImageGenScript, kind: scriptBinding},
		)
		out = append(out, withNeeds(r, cfg.ComfyDir, nil, imageNodeClasses(cfg), nil, nodes))
	}

	// The iGPU engines (CT-49) replace the ComfyUI/python route of the same name; an
	// engine route never marks comfyUsed, only nodeUsed (its runner is a node script).
	// Derived here, ahead of the inpaint and upscale slots, so those two can be replaced too.
	igpu, igpuExtra := igpuRoutes(cfg, exeDir)

	// --- inpaint_image: script AND checkpoint, matching the pipeline's gate.
	// inpaint_ckpt is a ComfyUI model FILENAME, not a path, so it is reported but
	// never stat'd — claiming a verdict on it would be a guess.
	if r, ok := igpu["inpaint_image"]; ok {
		out = append(out, r)
		nodeUsed = true
	} else if cfg.InpaintScript == "" || cfg.InpaintCkpt == "" {
		out = append(out, Route{Name: "inpaint_image", Engine: "comfyui", State: NotConfigured,
			Detail: "inpaint_script/inpaint_ckpt is unset"})
	} else {
		comfyUsed, nodeUsed = true, true
		r := fileRoute("inpaint_image", "comfyui", exeDir,
			binding{key: "inpaint_script", value: cfg.InpaintScript, kind: scriptBinding},
		)
		r.Detail += fmt.Sprintf("; inpaint_ckpt=%s (ComfyUI model name, not checked here)", cfg.InpaintCkpt)
		out = append(out, r)
	}

	// --- edit_image_generative: script AND unet, matching the pipeline's gate.
	// edit_unet is a ComfyUI model FILENAME, not a path, so it is reported but never
	// stat'd — same rule as inpaint_ckpt.
	if cfg.GenEditScript == "" || cfg.GenEditUnet == "" {
		detail := "gen_edit_script/gen_edit_unet is unset"
		if cfg.GenEditScript != "" && len(cfg.GenEditFamilies) > 0 {
			// A node may edit through named families alone (ADR 0058): say so, or this
			// row reads like a defect beside a CONFIGURED family row.
			detail = "gen_edit_unet is unset: no default edit binding; this node edits through its named gen_edit_families (rows below)"
		}
		out = append(out, Route{Name: "edit_image_generative", Engine: "comfyui", State: NotConfigured, Detail: detail})
	} else {
		comfyUsed, nodeUsed = true, true
		r := fileRoute("edit_image_generative", "comfyui", exeDir,
			binding{key: "gen_edit_script", value: cfg.GenEditScript, kind: scriptBinding},
		)
		r.Detail += fmt.Sprintf("; gen_edit_unet=%s preset=%s (ComfyUI model name, not checked here)",
			cfg.GenEditUnet, cfg.GenEditPreset)
		out = append(out, withNeeds(r, cfg.ComfyDir, nil, editNodeClasses(cfg), nil, nodes))
	}

	// --- named families (ADR 0058): one verdict per family, model files included ---
	fr, famComfy, famNode := familyRoutes(cfg, exeDir, nodes)
	out = append(out, fr...)
	comfyUsed, nodeUsed = comfyUsed || famComfy, nodeUsed || famNode

	// --- upscale_image: script AND an ESRGAN filename, matching the pipeline's gate
	// (config.EffectiveUpscaleModel: upscale_model, else videogen_upscale_model). The
	// filename is a ComfyUI model NAME, reported but never stat'd — same rule as inpaint_ckpt.
	if r, ok := igpu["upscale_image"]; ok {
		out = append(out, r)
		nodeUsed = true
	} else if model := cfg.EffectiveUpscaleModel(); cfg.UpscaleScript == "" || model == "" {
		out = append(out, Route{Name: "upscale_image", Engine: "comfyui", State: NotConfigured,
			Detail: "upscale_script/upscale_model is unset (videogen_upscale_model is the fallback)"})
	} else {
		comfyUsed, nodeUsed = true, true
		r := fileRoute("upscale_image", "comfyui", exeDir,
			binding{key: "upscale_script", value: cfg.UpscaleScript, kind: scriptBinding},
		)
		src := "upscale_model"
		if cfg.UpscaleModel == "" {
			src = "videogen_upscale_model fallback"
		}
		r.Detail += fmt.Sprintf("; upscale_model=%s (%s; ComfyUI model name, not checked here)", model, src)
		out = append(out, r)
	}

	// --- the render-script routes: the script, then what its graph or worker loads
	// (routeneeds.go). run_graph runs the CALLER's graph, so its script is the whole
	// binding; its manifest satisfaction is the runner's own preflight.
	family, vFiles, vClasses, vOptional := videoNeeds(cfg)
	for _, s := range []struct {
		name, engine, key, value string
		comfy                    bool
		derive                   func(Route) Route
	}{
		{"generate_video", "comfyui", "videogen_script", cfg.VideoGenScript, true, func(r Route) Route {
			if r.State == Configured {
				r.Detail += "; family=" + family
			}
			return withNeeds(r, cfg.ComfyDir, vFiles, vClasses, vOptional, nodes)
		}},
		{"animate_character", "comfyui", "animategen_script", cfg.AnimateGenScript, true, func(r Route) Route {
			if cfg.AnimateMulticard() && r.State == Configured {
				r.Detail += "; placement=multicard (card-only: the int8 DiT split over two leased cards, the text encoder, clip vision and the VAE on the storage card)"
			}
			return withNeeds(r, cfg.ComfyDir, animateNeeds(cfg), animateNodeClasses(cfg), nil, nodes)
		}},
		{"generate_audio:voice", "chatterbox-tts", "voicegen_script", cfg.VoiceGenScript, false, func(Route) Route {
			return voiceRoute(cfg, exeDir)
		}},
		{"generate_audio:music", "acestep", "musicgen_script", cfg.MusicGenScript, true, func(r Route) Route {
			if cfg.MusicMulticard() && r.State == Configured {
				r.Detail += "; placement=multicard (card-only recipe acestep/xl-turbo-bf16: the DiT on one leased card, the text encoders and the VAE on the other)"
			}
			return withNeeds(r, cfg.ComfyDir, musicNeeds(), musicNodeClasses(cfg), nil, nodes)
		}},
		{"run_graph", "comfyui", "run_graph_script", cfg.RunGraphScript, true, nil},
	} {
		if r, ok := igpu[s.name]; ok {
			out = append(out, r)
			nodeUsed = true
			continue
		}
		if s.value == "" {
			out = append(out, Route{Name: s.name, Engine: s.engine, State: NotConfigured,
				Detail: s.key + " is unset"})
			continue
		}
		nodeUsed = true
		comfyUsed = comfyUsed || s.comfy
		r := fileRoute(s.name, s.engine, exeDir,
			binding{key: s.key, value: s.value, kind: scriptBinding},
		)
		if s.derive != nil {
			r = s.derive(r)
		}
		out = append(out, r)
	}

	// Non-default sdcpp video families: one verdict each, beside generate_video.
	if len(igpuExtra) > 0 {
		out = append(out, igpuExtra...)
		nodeUsed = true
	}

	// --- edit_image (PIL): an explicit python is a binding; an unset one derives
	// <comfy_dir>/.venv, which is a discovery, so its absence is "not configured".
	// tts_endpoint (0.113.25): an OpenAI-compatible speech SERVER, not a script —
	// a URL binding, so "configured" means the key is set (liveness is the
	// server's /health, probed by the caller, not here). It is the voice
	// default only when no voicegen_script is bound; otherwise voice=endpoint
	// selects it.
	if cfg.TTSEndpoint != "" {
		detail := "tts_endpoint=" + cfg.TTSEndpoint
		if cfg.TTSModel != "" {
			detail += " model=" + cfg.TTSModel
		}
		if cfg.TTSVoice != "" {
			detail += " voice=" + cfg.TTSVoice
		}
		if cfg.VoiceGenScript == "" && cfg.VoiceGenEngine != config.EngineAudiocpp {
			detail += " (the voice default on this box: no voicegen_script)"
		} else {
			detail += " (selected by voice=endpoint; voicegen_script stays the default)"
		}
		out = append(out, Route{Name: "generate_audio:voice:endpoint", Engine: "openai-compatible-tts", State: Configured, Detail: detail})
	} else {
		out = append(out, Route{Name: "generate_audio:voice:endpoint", Engine: "openai-compatible-tts", State: NotConfigured,
			Detail: "tts_endpoint is unset"})
	}

	if py := mediaops.ResolveEditPython(cfg.EditPython, cfg.ComfyDir); py != "" {
		out = append(out, Route{Name: "edit_image", Engine: "pil", State: Configured,
			Detail: "edit_python=" + py})
	} else if cfg.EditPython != "" {
		out = append(out, Route{Name: "edit_image", Engine: "pil", State: BoundButMissing,
			Detail: "edit_python=" + cfg.EditPython + " does not exist"})
	} else {
		out = append(out, Route{Name: "edit_image", Engine: "pil", State: NotConfigured,
			Detail: "edit_python unset and no <comfy_dir>/.venv python found"})
	}

	// --- the CPU tools: flatten_design (GIMP) and offload_media (ffmpeg) ---
	// ffprobe is its own route (F-38 audit): offload_media's probe/extract_frames
	// ops and the music QA gate (render/audio-qa.mjs) both need it, and a box can
	// have a working ffmpeg with no ffprobe beside it or on PATH — that used to
	// stay invisible until the first such call deferred at runtime.
	out = append(out,
		binRoute("flatten_design", "gimp", "gimp_console_path", cfg.GimpConsolePath),
		binRoute("media", "ffmpeg", "ffmpeg_path", cfg.FFmpegPath),
		ffprobeRoute(cfg.FFmpegPath),
	)

	// --- compose_video (ADR 0059): a CPU-class route with FOUR things to be true —
	// the runner, the project-local HyperFrames install, the pinned Chrome and
	// ffmpeg+ffprobe. The pipeline gate is config.ComposeRouteConfigured (all three
	// keys set), so a runner bound without its install is the middle verdict, not
	// "not configured": that box defers every composition and nothing else says why.
	compose, composeBound := composeRoute(cfg, exeDir)
	out = append(out, compose)
	nodeUsed = nodeUsed || composeBound

	// --- prereqs: reported only when something on this box actually needs them,
	// so an sdcpp-only node is never told it is missing ComfyUI.
	if nodeUsed {
		r := binRoute("node", "runtime", "node_path", cfg.NodePath)
		r.Prereq = true
		r.Detail += " — every render script runs under it"
		out = append(out, r)
	}
	if comfyUsed {
		out = append(out, comfyDirRoute(cfg.ComfyDir, cfg.ComfyInstanceName(), cfg.ComfyInstanceEndpoint()))
	}
	return out
}

// composeRoute derives the compose_video verdict. used reports whether the route is
// bound at all (so the node prereq is reported for it).
func composeRoute(cfg config.Config, exeDir string) (Route, bool) {
	const name, engine = "compose_video", "hyperframes"
	if cfg.ComposeScript == "" {
		return Route{Name: name, Engine: engine, State: NotConfigured,
			Detail: "compose_script is unset (the installer's hyperframes step binds it when node >= 22)"}, false
	}
	for _, k := range []struct{ key, value string }{
		{"hyperframes_dir", cfg.HyperframesDir},
		{"hyperframes_browser_path", cfg.HyperframesBrowserPath},
	} {
		if k.value == "" {
			return Route{Name: name, Engine: engine, State: BoundButMissing,
				Detail: "compose_script is bound but " + k.key + " is unset — every composition defers; run the installer's hyperframes step (npm install + browser ensure)"}, true
		}
	}
	entry := filepath.Join(cfg.HyperframesDir, "node_modules", "hyperframes", "bin", "hyperframes.mjs")
	bindings := []binding{
		{key: "compose_script", value: cfg.ComposeScript, kind: scriptBinding},
		{key: "hyperframes_dir (project-local CLI)", value: entry, kind: fileBinding},
	}
	// "auto" is not a file: the runner resolves the managed browser of the installed
	// release at render time, so only an explicit path is checked for existence here.
	if !cfg.HyperframesBrowserAuto() {
		bindings = append(bindings, binding{key: "hyperframes_browser_path", value: cfg.HyperframesBrowserPath, kind: fileBinding})
	}
	bindings = append(bindings, binding{key: "ffmpeg_path", value: cfg.FFmpegPath, kind: binaryBinding})
	r := fileRoute(name, engine, exeDir, bindings...)
	if r.State != Configured {
		return r, true
	}
	if cfg.HyperframesBrowserAuto() {
		found := "none downloaded yet; the first composition fetches it"
		if p := newestManagedBrowser(cfg.HyperframesDir); p != "" {
			found = p
		}
		r.Detail += "; browser=auto (" + found + ")"
	}
	probe, ok := resolveFfprobeBinding(cfg.FFmpegPath)
	if !ok {
		return Route{Name: name, Engine: engine, State: BoundButMissing,
			Detail: "ffprobe not found next to ffmpeg_path or on PATH — the compose gate measures every output with it"}, true
	}
	r.Detail += "; ffprobe=" + probe
	if script, err := gpugen.ResolveScriptIn(cfg.ComposeScript, exeDir); err == nil {
		// The runner refuses every op (CLI_MISSING) when the CLI is absent or older than the
		// floor in setup/floors.json, so that is the middle verdict here too: status and the
		// first composition must give the same answer. A newer release is never drift.
		if derr := hfinstall.Check(script, cfg.HyperframesDir); derr != nil {
			return Route{Name: name, Engine: engine, State: BoundButMissing, Detail: derr.Error()}, true
		}
		if have, verr := hfinstall.InstalledVersion(cfg.HyperframesDir); verr == nil {
			r.Detail += "; hyperframes=" + have
		}
		if names := composeTemplates(filepath.Join(filepath.Dir(script), "compose-templates")); len(names) > 0 {
			r.Detail += "; templates=" + strings.Join(names, ",")
		}
	}
	return r, true
}

var chromeVersionRe = regexp.MustCompile(`\d+(?:\.\d+)*`)

// newestManagedBrowser returns the newest chrome-headless-shell in the managed cache the
// runner gives HyperFrames (the cache/hyperframes/chrome tree under the install's home dir: <kind>/<version>/
// [<platform dir>/]chrome-headless-shell[.exe]), "" when none is downloaded yet. Newest is
// by the numeric version in the version directory's name.
func newestManagedBrowser(hfDir string) string {
	root := filepath.Join(hfDir, "home", ".cache", "hyperframes", "chrome")
	var found []string
	for _, exe := range []string{"chrome-headless-shell", "chrome-headless-shell.exe"} {
		for _, pat := range []string{filepath.Join("*", "*", exe), filepath.Join("*", "*", "*", exe)} {
			m, _ := filepath.Glob(filepath.Join(root, pat))
			found = append(found, m...)
		}
	}
	versionOf := func(p string) []int {
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return nil
		}
		parts := strings.Split(filepath.ToSlash(rel), "/")
		if len(parts) < 2 {
			return nil
		}
		var v []int
		for _, n := range strings.Split(chromeVersionRe.FindString(parts[1]), ".") {
			i, _ := strconv.Atoi(n)
			v = append(v, i)
		}
		return v
	}
	sort.Slice(found, func(i, j int) bool {
		a, b := versionOf(found[i]), versionOf(found[j])
		for k := 0; k < len(a) && k < len(b); k++ {
			if a[k] != b[k] {
				return a[k] > b[k]
			}
		}
		return found[i] < found[j]
	})
	if len(found) == 0 {
		return ""
	}
	return found[0]
}

// composeTemplates lists the vetted templates shipped beside the runner: directories
// with an index.html whose name the runner accepts (so _shared never lists).
func composeTemplates(dir string) []string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range entries {
		n := e.Name()
		if !e.IsDir() || n == "" || n[0] == '_' || n[0] == '.' {
			continue
		}
		if fileExists(filepath.Join(dir, n, "index.html")) {
			out = append(out, n)
		}
	}
	return out
}

func fileExists(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && !fi.IsDir()
}

// bindingKind selects how a configured value's presence is decided.
type bindingKind int

const (
	scriptBinding bindingKind = iota // relative => resolved against the exe dir
	fileBinding                      // a plain path to a model/asset file
	binaryBinding                    // a path, or a bare name found on PATH
)

type binding struct {
	key, value string
	kind       bindingKind
}

// fileRoute stats every binding and returns CONFIGURED only when they all
// resolve; the first absent one explains itself in the verdict.
func fileRoute(name, engine, exeDir string, bindings ...binding) Route {
	var resolved []string
	for _, b := range bindings {
		got, why, ok := b.resolve(exeDir)
		if !ok {
			return Route{Name: name, Engine: engine, State: BoundButMissing, Detail: why}
		}
		resolved = append(resolved, b.key+"="+got)
	}
	return Route{Name: name, Engine: engine, State: Configured, Detail: joinDetail(resolved)}
}

// resolve answers "is this binding satisfied?" and, when it is not, says exactly
// where it looked — a relative script binding is meaningless to an operator
// until the ABSOLUTE path it resolved to is on screen.
func (b binding) resolve(exeDir string) (got, why string, ok bool) {
	switch b.kind {
	case scriptBinding:
		p, err := gpugen.ResolveScriptIn(b.value, exeDir)
		if err != nil {
			return "", fmt.Sprintf("%s=%s: %v", b.key, b.value, err), false
		}
		return p, "", true
	case binaryBinding:
		if p, found := binaryPresent(b.value); found {
			return p, "", true
		}
		return "", fmt.Sprintf("%s=%s not found (no such file, and not on PATH)", b.key, b.value), false
	case ffprobeBinding:
		if p, found := resolveFfprobeBinding(b.value); found {
			return p, "", true
		}
		return "", fmt.Sprintf("ffprobe not found next to ffmpeg_path=%s or on PATH (the runner's gates need it)", b.value), false
	case anyPathBinding:
		if _, err := os.Stat(b.value); err == nil {
			return b.value, "", true
		}
		return "", fmt.Sprintf("%s=%s does not exist", b.key, b.value), false
	default:
		if fi, err := os.Stat(b.value); err == nil && !fi.IsDir() {
			return b.value, "", true
		}
		return "", fmt.Sprintf("%s=%s does not exist", b.key, b.value), false
	}
}

// binRoute is a single-binary route (GIMP, ffmpeg, node): unset is a legitimate
// "not configured", set-but-absent is the trap worth naming.
func binRoute(name, engine, key, value string) Route {
	if value == "" {
		return Route{Name: name, Engine: engine, State: NotConfigured, Detail: key + " is unset"}
	}
	if got, ok := binaryPresent(value); ok {
		detail := key + "=" + got
		if mediaops.IsWinGetPath(value) && got != value {
			bare := strings.TrimSuffix(filepath.Base(got), filepath.Ext(got))
			detail += fmt.Sprintf(" (recovered from stale WinGet path %s; set %s=%q in config.json)", value, key, bare)
		}
		return Route{Name: name, Engine: engine, State: Configured, Detail: detail}
	}
	return Route{Name: name, Engine: engine, State: BoundButMissing,
		Detail: key + "=" + value + " not found (no such file, and not on PATH)"}
}

// resolveFfprobeBinding finds ffprobe the way render/audio-qa.mjs's
// resolveFfprobe() does: beside a resolved ffmpeg binary first (same install,
// same extension), else on PATH. ffmpegPath="" never resolves — ffprobe is not
// useful without a paired ffmpeg.
func resolveFfprobeBinding(ffmpegPath string) (string, bool) {
	if p, ok := binaryPresent(ffmpegPath); ok {
		if sib := filepath.Join(filepath.Dir(p), "ffprobe"+filepath.Ext(p)); fileExists(sib) {
			return sib, true
		}
	}
	return binaryPresent("ffprobe")
}

// ffprobeRoute reports whether ffprobe resolves alongside the media route's
// ffmpeg binding. Before this route existed (F-38 audit), doctor checked only
// ffmpeg for the generic offload_media/music lanes — a box with ffmpeg but no
// ffprobe anywhere stayed green while offload_media's probe/extract_frames ops
// and the music QA gate (render/audio-qa.mjs) deferred or skipped at call time.
func ffprobeRoute(ffmpegPath string) Route {
	const name, engine = "media:ffprobe", "ffprobe"
	if ffmpegPath == "" {
		return Route{Name: name, Engine: engine, State: NotConfigured, Detail: "ffmpeg_path is unset"}
	}
	if p, ok := resolveFfprobeBinding(ffmpegPath); ok {
		return Route{Name: name, Engine: engine, State: Configured, Detail: "ffprobe=" + p}
	}
	return Route{Name: name, Engine: engine, State: BoundButMissing,
		Detail: "ffprobe not found next to ffmpeg_path=" + ffmpegPath + " or on PATH — offload_media probes and the music QA gate need it"}
}

// comfyDirRoute checks the ComfyUI install every comfy-backed route drives,
// including its Python venv (COMFY_PY or <comfy_dir>/.venv|venv) and torch
// package when a venv or ComfyUI entrypoint exists, so a broken junction or
// deleted venv is surfaced as BOUND-BUT-MISSING rather than silently green.
func comfyDirRoute(dir, instance, api string) Route {
	r := Route{Name: "comfyui", Engine: "runtime", Prereq: true}
	switch fi, err := os.Stat(dir); {
	case dir == "":
		r.State, r.Detail = NotConfigured, "comfy_dir is unset — every ComfyUI-backed route above will fail"
	case err == nil && fi.IsDir():
		r.State, r.Detail = Configured, "comfy_dir="+dir
		if pyWarn, pyOK := checkComfyPython(dir); pyWarn != "" {
			if !pyOK {
				r.State = BoundButMissing
			}
			r.Detail += "; " + pyWarn
		}
	default:
		r.State, r.Detail = BoundButMissing, "comfy_dir="+dir+" is not a directory on this machine"
	}
	if instance != "" && api != "" && dir != "" {
		r.Detail += "; instance " + instance + " on " + api
	}
	return r
}

// checkComfyPython verifies the ComfyUI Python runtime (COMFY_PY, or .venv/venv
// inside dir, or python_embeded beside a real main.py) and its torch package.
// A bare temp directory without main.py, .venv/venv, or COMFY_PY returns ("", true)
// so synthetic unit-test fixtures without a Python tree stay green.
func checkComfyPython(dir string) (note string, ok bool) {
	verifyTorch := func(py, src string) (string, bool) {
		sites := sitePackages(py)
		if len(sites) == 0 {
			return "python=" + py + " (" + src + ")", true
		}
		if !anyHas(sites, filepath.Join("torch", "__init__.py")) {
			return fmt.Sprintf("ComfyUI python %s (%s) has no torch package in %s", py, src, strings.Join(sites, ", ")), false
		}
		return "python=" + py + " (" + src + ", torch ok)", true
	}
	if v := strings.TrimSpace(os.Getenv("COMFY_PY")); v != "" {
		py, found := binaryPresent(v)
		if !found {
			return "COMFY_PY=" + v + " not found", false
		}
		return verifyTorch(py, "COMFY_PY")
	}
	for _, name := range []string{".venv", "venv"} {
		venvDir := filepath.Join(dir, name)
		if _, lerr := os.Lstat(venvDir); lerr != nil {
			continue
		}
		fi, serr := os.Stat(venvDir)
		if serr != nil || !fi.IsDir() {
			return fmt.Sprintf("%s is a broken link/junction (%v)", venvDir, serr), false
		}
		for _, cand := range []string{
			filepath.Join(venvDir, "Scripts", "python.exe"),
			filepath.Join(venvDir, "bin", "python"),
			filepath.Join(venvDir, "bin", "python3"),
		} {
			if fileExists(cand) {
				return verifyTorch(cand, name)
			}
		}
		return fmt.Sprintf("%s has no python executable (Scripts/python.exe or bin/python)", venvDir), false
	}
	if fileExists(filepath.Join(dir, "main.py")) {
		for _, cand := range []string{
			filepath.Join(filepath.Dir(dir), "python_embeded", "python.exe"),
			filepath.Join(dir, "python_embeded", "python.exe"),
		} {
			if fileExists(cand) {
				return verifyTorch(cand, "python_embeded")
			}
		}
		if py, found := binaryPresent("python"); found {
			return verifyTorch(py, "PATH")
		}
		if py, found := binaryPresent("python3"); found {
			return verifyTorch(py, "PATH")
		}
		return "no .venv/venv in " + dir + " and no python on PATH", false
	}
	return "", true
}

// binaryPresent resolves an executable binding the way the runners spawn it: an
// explicit path is stat'd, a bare name (the shipped "node"/"ffmpeg" defaults) is
// looked up on PATH. internal/mediaops.ResolveBinary is the single source of
// this logic (F-38) — every render-script and Go call site that resolves a
// binary binding shares it now, instead of each keeping its own stat-only or
// PATH-only half.
func binaryPresent(bin string) (string, bool) {
	return mediaops.ResolveBinary(bin)
}

func joinDetail(parts []string) string {
	out := ""
	for i, p := range parts {
		if i > 0 {
			out += "; "
		}
		out += p
	}
	return out
}

// Map renders routes as the JSON media block offload_status returns: one entry
// per route name, each carrying its verdict, engine and bindings.
func Map(routes []Route) map[string]any {
	m := make(map[string]any, len(routes))
	for _, r := range routes {
		e := map[string]any{"state": string(r.State), "engine": r.Engine, "detail": r.Detail}
		if r.Prereq {
			e["prereq"] = true
		}
		m[r.Name] = e
	}
	return m
}

// Missing returns the routes whose configured files are absent — the actionable
// subset (a caller's exit code, an operator's fix list). NOT CONFIGURED is never
// in it: deferring a task this box was never bound for is correct behavior.
func Missing(routes []Route) []Route {
	var out []Route
	for _, r := range routes {
		if r.State == BoundButMissing {
			out = append(out, r)
		}
	}
	return out
}
