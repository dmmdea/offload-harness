package config

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/dmmdea/offload-harness/internal/modelaffinity"
)

// validateLeaseRoots refuses a relative state_dir or gpu_lock_path by name, after tilde expansion.
// The lease resolver (internal/gpulease) makes a relative root absolute against the caller's own
// working directory, so the MCP server and a shell started elsewhere would each get a different
// lease directory and never contend for the card: a relative lease root splits the machine-wide
// lock per working directory. A path that is absolute on either OS passes (a config is copied
// between nodes of both kinds); only a path that names no root at all is refused. The environment
// forms (LOCAL_OFFLOAD_STATE_DIR, GPU_LOCK) are not looked at here.
func validateLeaseRoots(c Config) error {
	for _, k := range []struct{ key, value string }{
		{"state_dir", c.StateDir},
		{"gpu_lock_path", c.GPULockPath},
	} {
		v := strings.TrimSpace(k.value)
		if v == "" || filepath.IsAbs(v) || strings.HasPrefix(v, "/") || strings.HasPrefix(v, `\`) {
			continue
		}
		if len(v) >= 3 && (v[1] == ':') && (v[2] == '/' || v[2] == '\\') &&
			(v[0] >= 'a' && v[0] <= 'z' || v[0] >= 'A' && v[0] <= 'Z') {
			continue
		}
		return fmt.Errorf("%s: %q must be an absolute path; a relative lease root splits the machine-wide lock per working directory (the MCP server and a shell started elsewhere would each lock a different directory and never contend for a card)", k.key, k.value)
	}
	return nil
}

// validateComfyInstance refuses a bad comfy_instance or comfy_instance_port by name at load,
// the same rules the runner applies to COMFY_INSTANCE and to a keyed instance's port.
func (c Config) validateComfyInstance() error {
	name := c.ComfyInstanceName()
	if name == "" {
		if c.ComfyInstance != "" {
			return fmt.Errorf("comfy_instance: %q is blank; unset it, or give the instance a name of 1 to 48 letters, digits, '-' or '_'", c.ComfyInstance)
		}
		if c.ComfyInstancePort != 0 {
			return fmt.Errorf("comfy_instance_port: %d needs comfy_instance; the runner keys an instance by its name, so a port alone names nothing", c.ComfyInstancePort)
		}
		return nil
	}
	if len(name) > 48 {
		return fmt.Errorf("comfy_instance: %q is %d characters; the most is 48", name, len(name))
	}
	for _, r := range name {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_') {
			return fmt.Errorf("comfy_instance: %q has a character other than letters, digits, '-' and '_' (1 to 48 of them)", name)
		}
	}
	if strings.TrimSpace(c.ComfyCudaDevice) != "" {
		return fmt.Errorf("comfy_instance cannot be combined with comfy_cuda_device (%q): a named instance is never pinned by a device index (an index counts cards in a different order than a uuid or a lease does), and the runner refuses the pair on every render; unset one of them", c.ComfyCudaDevice)
	}
	switch p := c.ComfyInstancePort; {
	case p == 0:
	case p == defaultComfyPort:
		return fmt.Errorf("comfy_instance_port: %d is ComfyUI's default port, which belongs to the unkeyed instance (the owner's own ComfyUI); pick another, or leave it 0 for %d", p, DefaultComfyInstancePort)
	case p < 1024 || p > 65535:
		return fmt.Errorf("comfy_instance_port: %d is outside 1024 to 65535 (0 = %d)", p, DefaultComfyInstancePort)
	}
	return nil
}

// DefaultPlacementWait is the capacity wait of a call that has no whole-call deadline when
// agent_placement_wait_sec is unset. A call WITH a deadline waits until it instead (ADR 0073).
const DefaultPlacementWait = 120 * time.Second

// PlacementWait resolves AgentPlacementWaitSec: 0 → the built-in default
// (DefaultPlacementWait), negative → 0 meaning "do not wait". It is the wait of a call
// with no whole-call deadline; a call that has one is bounded by it (ADR 0073) and reads
// this only for the off switch.
func (c Config) PlacementWait() time.Duration {
	switch {
	case c.AgentPlacementWaitSec < 0:
		return 0
	case c.AgentPlacementWaitSec == 0:
		return DefaultPlacementWait
	default:
		return time.Duration(c.AgentPlacementWaitSec) * time.Second
	}
}

// DefaultCallDeadlineSec is the built-in whole-call deadline of the MCP
// delegation doors: 25 minutes. It sits above the longest single subtask that
// starts at once (timeout_sec cap 900 s, plus the 300 s admission allowance and
// the 60 s poll grace the delegator holds a job open for = 1,260 s), and below
// the MCP client's 1,800 s abort by the margin a response needs to be built and
// delivered (the live check is "call wall <= deadline + 30 s").
//
// It does NOT promise that no healthy subtask is ever cut. Time a job spends
// queued on a node is credited back to its wall (up to the queue budget the
// node's own estimate sets, ADR 0063: 1.5 x its estimate + 30 s, at least 60 s,
// at most the contract's poll budget; the lesser of that budget and 300 s for a
// node that publishes none) and a capacity wait comes before placement, so a
// worst-case auto-sized subtask can run past the default and be cut. That is the
// deadline doing its job; a workload that needs longer sets
// agent_call_deadline_sec, below the client's abort.
const DefaultCallDeadlineSec = 1500

// referenceClientAbortSec is the tool-call abort of the reference MCP client (ADR 0065). The
// whole-call deadline exists to answer BEFORE it; another client's limit may differ, which is
// why the deadline is a key, and why a value at or above this only warns.
const referenceClientAbortSec = 1800

// CallDeadlineFindings returns the non-fatal findings about agent_call_deadline_sec: two shapes
// that load, run, and then quietly void the protection the key exists for. A value at or above
// the client's abort cannot beat it — the client drops the call, with the results it holds, at
// its own limit. Any negative value means "no deadline", so -1500 written for 1500 switches it
// off without a word. The documented settings (unset, an in-range number, -1) are silent.
func CallDeadlineFindings(c Config) []string {
	v := c.AgentCallDeadlineSec
	switch {
	case v < -1:
		return []string{fmt.Sprintf("agent_call_deadline_sec %d switches the whole-call deadline OFF (any negative value does): agent_delegate and offload_research then have no deadline, and a call can outlive the MCP client's abort and lose its finished results. Write -1 if that is what you mean, or %d for a %d-second deadline", v, -v, -v)}
	case v >= referenceClientAbortSec:
		return []string{fmt.Sprintf("agent_call_deadline_sec %d is at or above the MCP client's %d s abort, so the deadline cannot beat it: the client drops a call at its limit together with the results it holds. Keep it below %d (the built-in default is %d)", v, referenceClientAbortSec, referenceClientAbortSec, DefaultCallDeadlineSec)}
	}
	return nil
}

// CallDeadline resolves AgentCallDeadlineSec: 0 → DefaultCallDeadlineSec,
// negative → 0 meaning "no whole-call deadline", positive → that many seconds.
func (c Config) CallDeadline() time.Duration {
	switch {
	case c.AgentCallDeadlineSec < 0:
		return 0
	case c.AgentCallDeadlineSec == 0:
		return DefaultCallDeadlineSec * time.Second
	default:
		return time.Duration(c.AgentCallDeadlineSec) * time.Second
	}
}

// Spread local-slot policies (AgentSpreadLocalSlot).
const (
	SpreadLocalSkipWhenBusy = "skip-when-busy"
	SpreadLocalAlways       = "always"
)

// SpreadLocalSlot resolves AgentSpreadLocalSlot: "" (and any value that is not
// "always") → skip-when-busy, the 0.113.20 default; "always" → the old deal.
// Case-insensitive, whitespace-tolerant, so a hand-edited config cannot fall
// into a third, unnamed behaviour.
func (c Config) SpreadLocalSlot() string {
	if strings.EqualFold(strings.TrimSpace(c.AgentSpreadLocalSlot), SpreadLocalAlways) {
		return SpreadLocalAlways
	}
	return SpreadLocalSkipWhenBusy
}

// FleetQueueLimit resolves FleetMaxQueueDepth: 0 → the built-in default,
// negative → 0 meaning unlimited. Callers compare depth >= limit only when
// limit > 0.
//
// The default (register S-04/C-25) is 2x FleetConcurrencyLimit() rather than
// a flat 32: a node admitting 32 deep behind 4 workers could pile up 28 jobs
// it has no hope of starting inside any wall a caller would wait out — 236
// measured contracts died at the delegator's 5-minute queue deadline having
// never started, 75% of them while another node sat idle. Sizing the backlog
// from the concurrency the node actually has means a custom
// fleet_max_concurrent_jobs still gets a sane default depth (twice its own
// worker count) instead of the same flat ceiling regardless of box size.
func (c Config) FleetQueueLimit() int {
	switch {
	case c.FleetMaxQueueDepth < 0:
		return 0
	case c.FleetMaxQueueDepth == 0:
		return 2 * c.FleetConcurrencyLimit()
	default:
		return c.FleetMaxQueueDepth
	}
}

// FleetPollLeaseSecDefault / FleetPollLeaseSecFloor bound fleet_poll_lease_sec:
// the default is five times the slowest healthy poll gap, the floor is one gap
// with room to spare (see Config.FleetPollLeaseSec).
const (
	FleetPollLeaseSecDefault = 60
	FleetPollLeaseSecFloor   = 15
)

// FleetPollLease resolves FleetPollLeaseSec: 0 → the default (60 s), negative →
// 0 meaning the abandoned-job rules are off, and a positive value below the
// floor is raised to it. The store treats <= 0 as "no lease", the convention
// FleetQueueLimit and FleetConcurrencyLimit already teach.
func (c Config) FleetPollLease() time.Duration {
	switch {
	case c.FleetPollLeaseSec < 0:
		return 0
	case c.FleetPollLeaseSec == 0:
		return FleetPollLeaseSecDefault * time.Second
	case c.FleetPollLeaseSec < FleetPollLeaseSecFloor:
		return FleetPollLeaseSecFloor * time.Second
	default:
		return time.Duration(c.FleetPollLeaseSec) * time.Second
	}
}

// FleetConcurrencyLimit resolves FleetMaxConcurrentJobs: 0 → the built-in
// default (4), negative → 0 meaning unlimited. The worker pool treats <= 0 as
// unlimited, matching FleetQueueLimit's convention exactly so an operator
// learns one rule for both fleet caps.
func (c Config) FleetConcurrencyLimit() int {
	switch {
	case c.FleetMaxConcurrentJobs < 0:
		return 0
	case c.FleetMaxConcurrentJobs == 0:
		return 4
	default:
		return c.FleetMaxConcurrentJobs
	}
}

// SeatMore is the engine question of this box's run-cap line for seat (modelaffinity.AwaitSeatLine): nil when
// fleet_max_concurrent_jobs is set, because a number the operator states is the line, and the engine's own reading when it is
// not, because the built-in 4 is only where the line starts.
func (c Config) SeatMore(seat string) modelaffinity.SeatMore {
	if c.FleetMaxConcurrentJobs != 0 {
		return nil
	}
	return modelaffinity.EngineRoom(c.Endpoint, seat)
}

// ImageRouteConfigured reports whether THIS box serves generate_image at all —
// the ComfyUI path (imagegen_script) OR the sdcpp engine (J2: sdcpp_bin + model;
// imagegen_script stays empty there). The fleet capability gate and fleet-measure
// key on this, matching the pipeline's engine-first routing.
func (c Config) ImageRouteConfigured() bool {
	if c.ImageGenEngine == "sdcpp" {
		return c.SdcppBin != "" && c.SdcppModel != ""
	}
	return c.ImageGenScript != ""
}

// ImageGenAdvertisable reports whether this box serves generate_image AT ALL: its
// default binding (ImageRouteConfigured) OR at least one named family
// (imagegen_families — ADR 0058). A family-only node deliberately has NO default
// binding (an opt-in family, e.g. Qwen-Image-2.1, must never be the default —
// D1), so gating fleet advertisement/admission on ImageRouteConfigured alone made the
// fleet HTTP door invisible to every request naming a family, even though
// `local-offload doctor` showed the family fully CONFIGURED and it rendered correctly
// through the CLI (<node-f> wave session 5d227d30 §2a). The fleet capability gate
// (fleetnode.taskConfiguredFor) and the health advertiser (fleetnode.ImageFamilies)
// both key on this instead of ImageRouteConfigured alone.
func (c Config) ImageGenAdvertisable() bool {
	return c.ImageRouteConfigured() || len(c.ImageGenFamilies) > 0
}

// BrowserAuto is the hyperframes_browser_path value that means "the managed browser of
// the installed HyperFrames release, resolved at render time" rather than a file path.
const BrowserAuto = "auto"

// HyperframesBrowserAuto reports whether hyperframes_browser_path is "auto" (any case,
// surrounding space ignored): not a file binding, so nothing path-like applies to it.
func (c Config) HyperframesBrowserAuto() bool {
	return strings.EqualFold(strings.TrimSpace(c.HyperframesBrowserPath), BrowserAuto)
}

// ComposeRouteConfigured reports whether THIS box serves compose_video: the
// runner, the HyperFrames install and the browser are ALL bound. One predicate
// for the pipeline gate and the fleet advertisement, so health never promises a
// composition lane dispatch would defer.
func (c Config) ComposeRouteConfigured() bool {
	return c.ComposeScript != "" && c.HyperframesDir != "" && c.HyperframesBrowserPath != ""
}

// ComposeProjectsAdmissible reports whether THIS node's project-bundle door is open
// (ADR 0071): the operator opted in, the node holds a fleet token for the door to
// check, and the composition lane is bound. One predicate for the route, the fleet
// advertisement and admission, so no door is ever open without a token.
func (c Config) ComposeProjectsAdmissible() bool {
	return c.FleetComposeProjects && c.FleetAuthToken != "" && c.ComposeRouteConfigured()
}

// EffectiveComposeBundleMaxBytes is the cap on one project bundle as sent.
func (c Config) EffectiveComposeBundleMaxBytes() int64 {
	mb := c.FleetComposeBundleMaxMB
	if mb <= 0 {
		mb = 64
	}
	return int64(mb) << 20
}

// MediaInputsAdmissible reports whether THIS node's media-job door is open (ADR 0077): the
// operator opted in, the node holds a fleet token for the door to check, and at least one media
// task (image, video, animation, voice or music, run-graph) is bound. One predicate for the
// route, the fleet advertisement and admission, so the door is never open without a token.
//
// "Bound" is the notion the fleet advertisement binds a task with (fleetnode.mediaTaskBound): a
// ComfyUI/python script, the speech endpoint, OR the CT-49 engine that replaces it (the *Bound
// helpers), so a node whose only renderers are sd.cpp and audio.cpp, with every script key blank,
// opens the door like any other. Two notions of bound would leave it advertising video-gen,
// animate and audio-gen but unable to take a still, a driver video or a clone sample.
func (c Config) MediaInputsAdmissible() bool {
	if !c.FleetMediaInputs || c.FleetAuthToken == "" {
		return false
	}
	return c.ImageGenAdvertisable() || c.EditAdvertisable() || c.VideoGenBound() || c.AnimateGenBound() ||
		c.VoiceGenBound() || c.MusicGenBound() || c.RunGraphScript != ""
}

// DefaultMediaInputsMaxMB is the media-job bundle cap when fleet_media_inputs_max_mb is unset.
const DefaultMediaInputsMaxMB = 256

// EffectiveMediaInputsMaxBytes is the cap on one media-job bundle as sent.
func (c Config) EffectiveMediaInputsMaxBytes() int64 {
	mb := c.FleetMediaInputsMaxMB
	if mb <= 0 {
		mb = DefaultMediaInputsMaxMB
	}
	return int64(mb) << 20
}

// EffectiveSTTUploadMaxBytes is the cap on one audio upload to POST /fleet/stt, decoded: 48 MiB unless
// fleet_stt_upload_max_mb says otherwise (zero and negative read as the built-in).
func (c Config) EffectiveSTTUploadMaxBytes() int64 {
	mb := c.FleetSTTUploadMaxMB
	if mb <= 0 {
		mb = 48
	}
	return int64(mb) << 20
}

// EffectiveSTTTranscriptTTL is how long an stt upload job's transcript files live on the node:
// fleet_stt_transcript_ttl_min minutes, 30 when it is zero; 0 for a negative value, which means
// "never remove".
func (c Config) EffectiveSTTTranscriptTTL() time.Duration {
	switch m := c.FleetSTTTranscriptTTLMin; {
	case m < 0:
		return 0
	case m == 0:
		return 30 * time.Minute
	default:
		return time.Duration(m) * time.Minute
	}
}

// EffectiveSTTMaxConcurrent is how many fleet stt jobs this node runs at once: fleet_stt_max_concurrent,
// 1 when it is zero or negative.
func (c Config) EffectiveSTTMaxConcurrent() int {
	if c.FleetSTTMaxConcurrent <= 0 {
		return 1
	}
	return c.FleetSTTMaxConcurrent
}

// EffectiveComposeCacheDir is where the compose runner keeps its work dirs, the
// extracted-frame cache and HyperFrames' temp frames: compose_cache_dir, else
// <media_dir>/.compose-cache (a dot-dir, so /fleet/media can never serve it).
func (c Config) EffectiveComposeCacheDir() string {
	if c.ComposeCacheDir != "" {
		return c.ComposeCacheDir
	}
	return filepath.Join(c.MediaDir, ".compose-cache")
}

// EffectiveComposeTimeoutSec bounds one composition end to end: compose_timeout_sec, else 1800.
func (c Config) EffectiveComposeTimeoutSec() int {
	if c.ComposeTimeoutSec > 0 {
		return c.ComposeTimeoutSec
	}
	return 1800
}

// ComposeQualities / ComposeFormats are the closed sets the compose lane accepts
// (HyperFrames' own names; `looks`/`delivery` aliases and `hls` are deliberately
// not exposed). Exported so the pipeline, the MCP schema tests and the config
// warning share one list.
var (
	ComposeQualities = []string{"draft", "standard", "high"}
	ComposeFormats   = []string{"mp4", "webm", "mov", "png-sequence", "gif"}
)

// ValidComposeWorkers reports whether a compose_workers value is one the runner
// accepts: "" / "auto", or an integer 1-24 (HyperFrames caps --workers at 24).
func ValidComposeWorkers(v string) bool {
	v = strings.TrimSpace(v)
	if v == "" || v == "auto" {
		return true
	}
	n, err := strconv.Atoi(v)
	return err == nil && n >= 1 && n <= 24
}

// BrowseMaxActionsCeiling is the most executed actions one browse run may take:
// jev-ultrafast's own loop budget (MAX_STEPS = 60).
const BrowseMaxActionsCeiling = 60

// BrowseBrowsers is the closed set browse_browser accepts ("" = discovery).
var BrowseBrowsers = []string{"chrome", "edge", "brave", "chromium"}

// BrowseDecisionURLAllowed reports whether u is a decision endpoint the harness
// will call: plain http on a loopback host (127.0.0.0/8, ::1, localhost). The
// harness holds no provider key (ADR 0001, Invariant 2), so the one shape it
// calls is a local service that holds its own — a provider URL here would
// otherwise turn the lane into a cloud fallback.
func BrowseDecisionURLAllowed(u string) bool {
	pu, err := url.Parse(strings.TrimSpace(u))
	if err != nil || pu.Scheme != "http" || pu.Host == "" || pu.User != nil {
		return false
	}
	return isLoopbackHost(pu.Hostname())
}

// isLoopbackHost: "localhost" or a literal loopback IP (127.0.0.0/8, ::1). A DNS name
// that merely resolves to loopback is not accepted — it could resolve elsewhere later.
func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// BrowseCDPURLAllowed reports whether u is a browser endpoint the lane may attach to
// (browse_cdp_url): plain http (resolved through /json/version) or ws on a LOOPBACK
// host with an explicit port and no credentials. The lane drives a browser with the
// operator's sessions, so it never attaches to a browser on another machine.
func BrowseCDPURLAllowed(u string) bool {
	pu, err := url.Parse(strings.TrimSpace(u))
	if err != nil || (pu.Scheme != "http" && pu.Scheme != "ws") || pu.Host == "" || pu.User != nil ||
		pu.RawQuery != "" || pu.Fragment != "" {
		return false
	}
	if port, perr := strconv.Atoi(pu.Port()); perr != nil || port < 1 || port > 65535 {
		return false
	}
	switch pu.Scheme {
	case "http": // the endpoint root: browser-harness appends /json/version itself
		if pu.Path != "" && pu.Path != "/" {
			return false
		}
	case "ws": // a DevTools socket path, as /json/version or DevToolsActivePort names it
		if !strings.HasPrefix(pu.Path, "/devtools/") {
			return false
		}
	}
	return isLoopbackHost(pu.Hostname())
}

// BrowseConfigured reports whether THIS box serves the browse lane: the sidecar
// interpreter, the runner and a loopback decision endpoint are ALL bound, and a
// browse_cdp_url, when set, is a loopback endpoint (fail closed: a refused one leaves
// the lane unregistered rather than silently falling back to discovery). One
// predicate for the MCP registration, the pipeline gate and the agent doors.
func (c Config) BrowseConfigured() bool {
	return c.BrowsePython != "" && c.BrowseScript != "" && BrowseDecisionURLAllowed(c.BrowseDecisionURL) &&
		(c.BrowseCDPURL == "" || BrowseCDPURLAllowed(c.BrowseCDPURL))
}

// EffectiveBrowseActivateTab is the value the harness sends the sidecar as activate_tab:
// browse_activate_tab, and only when browse_cdp_url names an endpoint the lane accepts
// (an empty value names none). Activating the lane's tab switches the window's active
// tab, so it is honoured only against a dedicated browser the operator pinned, never
// against the everyday browser the lane finds by discovery (browse_browser or nothing).
// One predicate for the start line and offload_status.
func (c Config) EffectiveBrowseActivateTab() bool {
	return c.BrowseActivateTab && BrowseCDPURLAllowed(c.BrowseCDPURL)
}

// BrowseActivateTabIgnored reports a browse_activate_tab that is set but has no effect
// because there is no dedicated endpoint to honour it against. The lane is not failed
// for it; status and the load warning say so.
func (c Config) BrowseActivateTabIgnored() bool {
	return c.BrowseActivateTab && !c.EffectiveBrowseActivateTab()
}

// BrowseActivateTabIgnoredNote is the one sentence status and the load warning share. It names the reason
// that applies: no browse_cdp_url at all, or one the lane refuses (the lane is then unregistered, and the
// load says so in its own warning).
func (c Config) BrowseActivateTabIgnoredNote() string {
	const because = "because activating the lane's tab switches the window's active tab and must never happen in the operator's everyday browser"
	if c.BrowseCDPURL != "" {
		return "browse_activate_tab is ignored: browse_cdp_url is set but refused (the lane accepts only http:// or ws:// on a loopback host with a port), " + because
	}
	return "browse_activate_tab is ignored: it needs browse_cdp_url (a dedicated agent browser), " + because
}

// EffectiveBrowseMaxActions is browse_max_actions with 0 meaning the default 30
// and anything above BrowseMaxActionsCeiling clamped to it.
func (c Config) EffectiveBrowseMaxActions() int {
	n := c.BrowseMaxActions
	if n <= 0 {
		n = 30
	}
	return min(n, BrowseMaxActionsCeiling)
}

// EffectiveBrowseCaptureDir is where requested network captures land:
// browse_capture_dir, else <state_dir>/browse-captures, else the OS temp dir.
func (c Config) EffectiveBrowseCaptureDir() string {
	if c.BrowseCaptureDir != "" {
		return c.BrowseCaptureDir
	}
	if c.StateDir != "" {
		return filepath.Join(c.StateDir, "browse-captures")
	}
	return filepath.Join(os.TempDir(), "local-offload-browse-captures")
}

func warnBrowseBindings(c Config) { warnBrowseBindingsTo(c, os.Stderr) }

// warnBrowseBindingsTo flags browse keys that load cleanly and then leave the
// lane unregistered: a half-bound lane, a decision endpoint that is not plain
// loopback http, or a browser name the sidecar cannot resolve.
func warnBrowseBindingsTo(c Config, w io.Writer) {
	bound := c.BrowsePython != "" || c.BrowseScript != "" || c.BrowseDecisionURL != ""
	if bound && (c.BrowsePython == "" || c.BrowseScript == "" || c.BrowseDecisionURL == "") {
		fmt.Fprintln(w, "warning: the browse lane is half-bound — browse_python, browse_script and browse_decision_url must all be set; offload_browse stays unregistered (run setup/browse/install.ps1)")
	}
	if c.BrowseDecisionURL != "" && !BrowseDecisionURLAllowed(c.BrowseDecisionURL) {
		fmt.Fprintf(w, "warning: browse_decision_url %q is not plain http on a loopback host — the harness holds no provider key and never calls a remote decision service; offload_browse stays unregistered\n", c.BrowseDecisionURL)
	}
	if c.BrowseBrowser != "" && !slices.Contains(BrowseBrowsers, c.BrowseBrowser) {
		fmt.Fprintf(w, "warning: browse_browser %q is not one of %v — every browse run defers BROWSER_UNAVAILABLE\n", c.BrowseBrowser, BrowseBrowsers)
	}
	if c.BrowseCDPURL != "" && !BrowseCDPURLAllowed(c.BrowseCDPURL) {
		fmt.Fprintf(w, "warning: browse_cdp_url %q is not http:// or ws:// on a loopback host with a port — the lane never attaches to another machine's browser; offload_browse stays unregistered\n", c.BrowseCDPURL)
	}
	if c.BrowseActivateTabIgnored() {
		msg := c.BrowseActivateTabIgnoredNote()
		if c.BrowseConfigured() {
			// Only a registered lane (no refused endpoint, no missing binding) goes on running as before; for the
			// others the warnings above already say offload_browse stays unregistered.
			msg += "; the lane runs as before"
		}
		fmt.Fprintln(w, "warning: "+msg)
	}
}

func warnComposeBindings(c Config) { warnComposeBindingsTo(c, os.Stderr) }

// warnComposeBindingsTo flags compose keys that load cleanly and then defer
// every call: a half-bound route (the runner without its install or pinned
// browser), a worker count or quality the runner refuses.
func warnComposeBindingsTo(c Config, w io.Writer) {
	if c.ComposeScript != "" && (c.HyperframesDir == "" || c.HyperframesBrowserPath == "") {
		fmt.Fprintln(w, "warning: compose_script is set but hyperframes_dir/hyperframes_browser_path is not — compose_video defers on every call; run the installer's hyperframes step (it needs node >= 22)")
	}
	if !ValidComposeWorkers(c.ComposeWorkers) {
		fmt.Fprintf(w, "warning: compose_workers %q is not \"auto\" or an integer 1-24 — every compose_video call without its own workers will defer BAD_INPUT\n", c.ComposeWorkers)
	}
	if c.ComposeQuality != "" && !slices.Contains(ComposeQualities, c.ComposeQuality) {
		fmt.Fprintf(w, "warning: compose_quality %q is not one of %v — every compose_video call without its own quality will defer BAD_INPUT\n", c.ComposeQuality, ComposeQualities)
	}
}

// PipelineNames returns the sorted task_type keys of every VALID pipelines
// entry (an entry that fails PipelineSpec.valid() is silently excluded, so a
// Config assembled directly rather than through Load() never advertises a
// route it cannot run — Load() itself already rejects a bad entry outright via
// validatePipelines).
func (c Config) PipelineNames() []string {
	names := make([]string, 0, len(c.Pipelines))
	for k, spec := range c.Pipelines {
		if !spec.valid() {
			continue
		}
		names = append(names, k)
	}
	sort.Strings(names)
	return names
}

// PipelinesConfigured reports whether this node serves ANY pipeline-job
// routes — mirrors ImageRouteConfigured's single-route gate, scaled to a
// variable-size set (internal/fleetnode's capability gate keys on this).
func (c Config) PipelinesConfigured() bool {
	return len(c.PipelineNames()) > 0
}

// retiredKeys are config keys the harness once honoured and has deliberately dropped.
// They get their own message: every shipped config.json still carries
// videogen_wait_ms/audiogen_wait_ms, and telling a whole fleet of installs that their
// own installer made a "typo?" is both wrong and noise that trains operators to ignore
// the warning that matters.
var retiredKeys = map[string]string{
	"videogen_wait_ms": "replaced by gpu_wait_ms (one 90s queue ceiling for every GPU task)",
	"audiogen_wait_ms": "replaced by gpu_wait_ms (one 90s queue ceiling for every GPU task)",
}

// warnUnknownKeys prints a stderr warning for any JSON key that doesn't map to a
// Config field — so a typo like "escalaton_model" surfaces instead of being
// silently ignored. It never fails: the valid fields still load.
//
// It also RETURNS the retired keys it found, sorted, so the one reader of the
// raw bytes is also the one source of that list: Load parks it on
// Config.RetiredKeys and `doctor` prints a row per entry, instead of the
// startup note being the only place it was ever said (register S-42).
var (
	knownConfigKeysOnce sync.Once
	knownConfigKeysMap  map[string]bool
)

func knownConfigKeys() map[string]bool {
	knownConfigKeysOnce.Do(func() {
		known := make(map[string]bool)
		t := reflect.TypeOf(Config{})
		for i := 0; i < t.NumField(); i++ {
			name := strings.SplitN(t.Field(i).Tag.Get("json"), ",", 2)[0]
			if name != "" && name != "-" {
				known[name] = true
			}
		}
		knownConfigKeysMap = known
	})
	return knownConfigKeysMap
}

func warnUnknownKeys(b []byte) []string {
	var raw map[string]json.RawMessage
	if json.Unmarshal(b, &raw) != nil {
		return nil
	}
	return warnUnknownKeysMap(raw)
}

func warnUnknownKeysMap(raw map[string]json.RawMessage) []string {
	if len(raw) == 0 {
		return nil
	}
	var retired []string
	known := knownConfigKeys()
	for k := range raw {
		if known[k] {
			continue
		}
		if why, isRetired := retiredKeys[k]; isRetired {
			fmt.Fprintf(os.Stderr, "note: config key %q is retired and ignored — %s\n", k, why)
			retired = append(retired, k)
			continue
		}
		fmt.Fprintf(os.Stderr, "warning: unknown config key %q (ignored — typo?)\n", k)
	}
	sort.Strings(retired)
	return retired
}

// EmbedModel is the embedding model shared code (the judge/kNN embedder) requests —
// a config accessor, never a hardcode, so the harness stays model-agnostic. Resolution
// order: the explicit EmbedModelName; else MemoryStack[0] (back-compat for configs that
// only set the stack); else the "embeddinggemma" fallback (lives ONLY here, mirroring
// the router pattern) so an empty config never sends a blank model name to the server.
// It does NOT infer a role from MemoryStack position beyond that back-compat step —
// set embed_model explicitly if the stack is not embedder-first.
func (c Config) EmbedModel() string {
	if c.EmbedModelName != "" {
		return c.EmbedModelName
	}
	if len(c.MemoryStack) > 0 && c.MemoryStack[0] != "" {
		return c.MemoryStack[0]
	}
	return "embeddinggemma"
}

// EmbedMemoOn reports whether the embed memo should run. The field is *bool
// rather than bool so an ABSENT key and an EXPLICIT false are distinguishable:
// the memo defaults ON, and a plain bool would make every config file written
// before this feature existed read as a deliberate opt-out. An empty
// EmbedMemoPath disables it just as firmly, because there is nowhere to store.
func (c Config) EmbedMemoOn() bool {
	if c.EmbedMemoPath == "" {
		return false
	}
	if c.EmbedMemoEnabled == nil {
		return true
	}
	return *c.EmbedMemoEnabled
}

// EmbedMemoSettings returns the memo's (path, epoch, maxEntries) with the path
// blanked when the memo is off — one resolution point, so a second call site
// cannot accidentally enable the memo by forgetting the EmbedMemoOn check.
func (c Config) EmbedMemoSettings() (path, epoch string, maxEntries int) {
	if !c.EmbedMemoOn() {
		return "", "", 0
	}
	return c.EmbedMemoPath, c.EmbedMemoEpoch, c.EmbedMemoMaxEntries
}

// BaseDir returns this node's resolved install root: c.Home when set, else
// DefaultBase() ($LOCAL_OFFLOAD_HOME, else ~/.local-offload) — the same root
// Default()'s derived paths (media, cache, ledger, ...) hang off. Added for
// Task 6 (pipeline-job materialization, internal/fleetnode buildPipelineJob):
// a job's working tree lives at BaseDir()/pipeline-jobs/<job-id>, beside every
// other harness-owned state rather than inventing a second root.
func (c Config) BaseDir() string {
	if c.Home != "" {
		return c.Home
	}
	return DefaultBase()
}

// EnsureDirs creates the parent dirs for the store files.
func (c Config) EnsureDirs() error {
	for _, p := range []string{c.CachePath, c.LedgerPath, c.ThresholdsPath, c.RouterWeightsPath, c.TierOverridesPath, c.ConfHeadPath, c.ConfHeadLabelsPath, c.ConfHeadThresholdsPath, c.KNNIndexPath, c.EmbedMemoPath} {
		if p == "" {
			continue
		}
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			return err
		}
	}
	if c.ExemplarsDir != "" { // a directory, not a file
		if err := os.MkdirAll(c.ExemplarsDir, 0o755); err != nil {
			return err
		}
	}
	if c.MediaDir != "" { // a directory, not a file
		if err := os.MkdirAll(c.MediaDir, 0o755); err != nil {
			return err
		}
	}
	if c.SVGDir != "" { // a directory, not a file
		if err := os.MkdirAll(c.SVGDir, 0o755); err != nil {
			return err
		}
	}
	return nil
}

// AgentKVSlotRetentionOn reports whether the agent loop's KV-slot retention may attach: on unless the key is false.
func (c Config) AgentKVSlotRetentionOn() bool {
	return c.AgentKVSlotRetention == nil || *c.AgentKVSlotRetention
}

// MCPExitWhenStaleOn reports whether an idle MCP server whose image changed on disk may exit by itself: on unless
// mcp_exit_when_stale is explicitly false.
func (c Config) MCPExitWhenStaleOn() bool {
	return c.MCPExitWhenStale == nil || *c.MCPExitWhenStale
}

// CascadeSeatGuardOn reports whether the cascade seat guard runs: on unless
// cascade_seat_guard is explicitly false. It is inert anyway on a box that
// declares no vllm_seats — there is no seat to protect.
func (c Config) CascadeSeatGuardOn() bool {
	return c.CascadeSeatGuard == nil || *c.CascadeSeatGuard
}

// DeclaresUnconstrainedSeat reports whether `unconstrained_seats` names id: the box's own
// answer to "can this seat's runtime constrain decoding?". Matched case-insensitively for the
// same reason as DeclaresVLLMSeat (llama-swap resolves seat names that way). Empty = every
// seat takes a grammar, which is the default and the common case.
func (c Config) DeclaresUnconstrainedSeat(id string) bool {
	id = strings.TrimSpace(id)
	if id == "" {
		return false
	}
	for _, s := range c.UnconstrainedSeats {
		if strings.EqualFold(strings.TrimSpace(s), id) {
			return true
		}
	}
	return false
}

// DeclaresVLLMSeat reports whether `vllm_seats` names id — the box's own
// answer to "is this seat served by vLLM?", matched case-insensitively
// because llama-swap resolves seat names that way and a roster id that
// differs only in case is the same seat.
//
// It is the only honest answer available: /v1/models publishes model ids, not
// engines, so a llama.cpp cascade seat and a vLLM seat are indistinguishable
// there (see Config.VLLMSeats for why the roster is declared rather than
// sniffed). Callers that hold an ALIAS must resolve it to its canonical id
// first — the 3-card reference box's agent seat is bound by the alias
// `agent-pool` of `qwen3.8-27b-vllm` (of `qwen3.8-27b-vllm-3card` until 2026-10-04), and only
// the canonical id is in `vllm_seats`, so
// an exact match alone would leave that box on a constraint field vLLM
// discards (register D-129).
func (c Config) DeclaresVLLMSeat(id string) bool {
	id = strings.TrimSpace(id)
	if id == "" {
		return false
	}
	for _, s := range c.VLLMSeats {
		if strings.EqualFold(strings.TrimSpace(s), id) {
			return true
		}
	}
	return false
}

// DeclaresStrataSeat reports whether `strata_seats` names id — the box's own
// answer to "is this seat served by Strata?", matched case-insensitively like
// DeclaresVLLMSeat. Callers holding an alias resolve it through the llama-swap
// roster first.
func (c Config) DeclaresStrataSeat(id string) bool {
	id = strings.TrimSpace(id)
	if id == "" {
		return false
	}
	for _, s := range c.StrataSeats {
		if strings.EqualFold(strings.TrimSpace(s), id) {
			return true
		}
	}
	return false
}
