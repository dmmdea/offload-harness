// Package pairworkloads reports the harness's work to NVIDIA Personal AI
// Router (PAIR) so it appears in PAIR's Jobs list on every cluster member and
// counts in PAIR's scheduler as pending work on the node that runs it.
//
// PAIR's Jobs list is a stream of workload lifecycle frames that only PAIR's
// own proxies produce; the harness routes around those proxies (llama-swap
// :11436, the fleet nodes over the tailnet), so until 2026-09-17 nothing it ran
// was visible there. PAIR's workload manager accepts the same frames on a
// loopback ingress (our patch: fork dmmdea/Personal-AI-Router, branch
// feat/workload-local-ingress, worker 0.14.0; upstream PR "workload-manager:
// opt-in loopback ingress"); this package posts them.
//
// It is fire-and-forget by construction: a 2 s timeout, one warning per
// process on the first failure, and never a harness result changed. PAIR being
// absent or down is normal, not an incident.
//
// Identity comes from PAIR's own app-data files, never from configuration:
// node-id.json (this box's PAIR UUID = originatedFrom) and cluster/members.json
// (member name -> UUID = scheduledOn). Harness node names equal PAIR member
// names (the hostname each box advertises), compared case-insensitively.
package pairworkloads

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/dmmdea/offload-harness/internal/config"
	"github.com/dmmdea/offload-harness/internal/gpulease"
	"github.com/dmmdea/offload-harness/internal/ledger"
	"github.com/dmmdea/offload-harness/internal/netguard"
	"github.com/dmmdea/offload-harness/internal/swapclient"
)

const (
	idSourceFile     = "file"
	idSourceNodeInfo = "node-info"
)

const (
	// DefaultEndpoint is the ingress every node's workload-ingress.json binds.
	DefaultEndpoint = "http://127.0.0.1:14324/v1/workloads/events"
	// identityTTL bounds how often the two identity files are re-read; a
	// member joining the cluster shows up within a minute.
	identityTTL = 60 * time.Second
	// sendTimeout is the whole budget of one frame. PAIR answers in
	// milliseconds; anything slower is PAIR being down, and the harness's own
	// result must never wait on it.
	sendTimeout = 2 * time.Second
	// engineTTL bounds how long a local seat's resolved engine is trusted; a
	// failed roster read is retried sooner (engineRetryTTL) so a llama-swap
	// restart does not pin the wrong label for the full window.
	engineTTL      = 10 * time.Minute
	engineRetryTTL = 30 * time.Second
	rosterTimeout  = 2 * time.Second
)

// Config is the emitter's configuration, normally built by FromConfig.
type Config struct {
	Enabled  bool
	Endpoint string
	// AppDir overrides PAIR's per-user app-data dir (tests). "" = the
	// platform default, mirroring PAIR's shared/appdir.
	AppDir string
	// VLLMSeats is the box's declared `vllm_seats` and SwapEndpoint the
	// llama-swap its seats sit behind. Together they label a LOCAL seat bound
	// by alias: <node-b>'s agent seat is `agent-pool`, an alias of
	// `qwen3.8-27b-vllm-3card`, so the name alone reads as llama.cpp and PAIR
	// showed a vLLM job as "llamacpp".
	VLLMSeats    []string
	SwapEndpoint string
	// StateDir is the operator's state_dir: the open-card register (orphans.go)
	// lives under the machine-wide state root it resolves to, beside
	// seat-inflight. OpenDir, when set, names the register directory outright
	// (tests).
	StateDir string
	OpenDir  string
	// NodeInfoURL is PAIR's loopback node-info, read for this node's UUID when node-id.json is
	// missing or unreadable (the harness runs as a different OS user than PAIR; nodeinfo.go).
	// "" = no fallback. FromConfig sets it; a bare Config does not, so a test that builds an emitter
	// without it can never reach a live PAIR.
	NodeInfoURL string
	// Relay is the card relay (relay.go): where frames go when this box has no PAIR identity of
	// its own (neither node-id.json nor the node-info fallback). The zero value is no relay.
	Relay RelayConfig
	// Suppressed says the emitter is off because this process declares a non-production run class
	// (ledger.EnvRunClass, or a class-prefixed origin; register F48 / C23): a bake or measurement opens no
	// card. It is not the same as Enabled=false for a box that does not use PAIR: a suppressed run also asks
	// no fleet node to card its jobs (SetWireHeaders), where an ordinary disabled asker does.
	Suppressed bool
	// WarnQuiet, when positive, throttles the "PAIR ingress unreachable" warning ACROSS processes: a process warns only
	// when no process has under the resolved state root within this window (a timestamp marker, settle/warnDue). Zero,
	// the default, is the plain once-per-process warning a long-running server wants. Only the one-shot CLI emitters
	// (OneShotConfig) set it, because each short-lived command is a new process and printed the warning every time.
	WarnQuiet time.Duration
}

// UnderLeaseEnv is set by `gpu reserve -- <cmd>` on the command it wraps. The
// lease owns that job's card (queued in the lease queue, running once the
// command starts, closed with its exit), so a harness command running under it
// reports nothing of its own: one job, one card (0.140.6).
const UnderLeaseEnv = "OFFLOAD_PAIR_UNDER_LEASE"

// TestCardsEnv, set to anything, keeps the cards of a process that declares a non-production run class
// (ledger.EnvRunClass): for the operator who is testing PAIR itself with a labelled run. Unset, a bake, a
// measurement and a test run open no card on the production dashboard (register F48 / C23).
const TestCardsEnv = "LOCAL_OFFLOAD_PAIR_TEST_CARDS"

// suppressedByRunClass reports whether this process declares a non-production class and has not asked to keep
// its cards. Read from the environment each time (ledger.RunClassFromEnv, the rule Record stamps rows with, with
// no process-table walk: FromConfig runs on every request), so a test's t.Setenv is what it reads.
func suppressedByRunClass() bool {
	return ledger.RunClassFromEnv(os.Getenv) != "" && strings.TrimSpace(os.Getenv(TestCardsEnv)) == ""
}

// FromConfig reads the two harness config keys.
func FromConfig(cfg config.Config) Config {
	ep := strings.TrimSpace(cfg.PairWorkloadsEndpoint)
	if ep == "" {
		ep = DefaultEndpoint
	}
	suppressed := suppressedByRunClass()
	enabled := cfg.PairWorkloadsEnabled && strings.TrimSpace(os.Getenv(UnderLeaseEnv)) == "" && !suppressed
	return Config{Enabled: enabled, Endpoint: ep, Suppressed: suppressed,
		VLLMSeats: cfg.VLLMSeats, SwapEndpoint: cfg.Endpoint, StateDir: cfg.StateDir,
		NodeInfoURL: nodeInfoURLFor(cfg), Relay: RelayFromConfig(cfg)}
}

// OneShotWarnQuiet is the window a one-shot CLI emitter keeps the ingress warning quiet for after any process warned.
const OneShotWarnQuiet = 6 * time.Hour

// warnMarkerName is the file under the state root whose mtime is the last time a one-shot emitter printed the warning.
const warnMarkerName = "pair-ingress-warned"

// OneShotConfig is FromConfig for the emitter of a short-lived CLI command (gpu reserve, the task verbs): the same
// emitter, with the ingress warning limited to once per OneShotWarnQuiet across commands instead of once per process.
// The long-running servers (MCP, fleet node, delegate runner, seat watcher, orphan sweeper) keep FromConfig and warn once
// per process.
func OneShotConfig(cfg config.Config) Config {
	c := FromConfig(cfg)
	c.WarnQuiet = OneShotWarnQuiet
	return c
}

// nodeInfoURLFor is the node-info URL the identity fallback uses: the configured
// pair_node_info_url, else PAIR's default loopback port. The default is NOT applied when
// OFFLOAD_PAIR_APPDIR names the PAIR data dir (a portable install, a test fixture): that is a box
// whose PAIR files are located on purpose, and where they are missing the answer is "PAIR is not
// installed", not "ask the default port" (a test that points the app dir at a scratch directory must
// never reach a live PAIR). Name pair_node_info_url explicitly to use the fallback there.
func nodeInfoURLFor(cfg config.Config) string {
	if u := strings.TrimSpace(cfg.PairNodeInfoURL); u != "" {
		return u
	}
	if strings.TrimSpace(os.Getenv("OFFLOAD_PAIR_APPDIR")) != "" {
		return ""
	}
	return DefaultNodeInfoURL
}

// Event is one workload lifecycle frame's content. JobID doubles as PAIR's
// runId so the store key (origin, engine, runId, id) is unique per harness
// job. Timestamps are epoch milliseconds; StartedAt / CompletedAt 0 = null.
type Event struct {
	JobID  string
	Model  string
	Engine string
	Node   string // harness node name; "" = this box
	// NodeAliases are other names the same node is known by (the fleet node
	// id from its health, the host of its dispatch URL, the name it reported
	// on the wire). The frame resolves Node first, then each alias, against
	// PAIR's member names and addresses; a remote run none of them resolves
	// is stamped with NO node rather than with this box (0.131.2).
	NodeAliases []string
	State       string // queued | running | completed | failed
	Error       string
	Requester   string
	CreatedAt   int64
	StartedAt   int64
	CompletedAt int64
	// Remote marks a frame a card relay delivered on behalf of ANOTHER box's process (the member's
	// side of relay.go). Its producer is not a process of this box, so its open-card marker carries
	// no pid and is closed by its terminal frame or the age cap, never by a local pid probe.
	Remote bool
}

// Emitter posts frames to PAIR's loopback ingress.
type Emitter struct {
	cfg    Config
	client *http.Client
	appDir string

	idMu     sync.Mutex
	idFlight chan struct{}
	idAt     time.Time
	selfUUID string
	// The identity fallback's cached answers (nodeinfo.go), guarded by idMu.
	// idSource says where selfUUID came from: idSourceFile or idSourceNodeInfo.
	idSource     string
	fbUUID       string
	fbUUIDAt     time.Time
	fbIngress    bool
	fbIngressAt  time.Time
	nodeInfoWarn sync.Once
	nodeInfoLog  sync.Once
	members      map[string]string // lower(name) -> uuid
	byAddr       map[string]string // lower(ipAddress) -> uuid
	// selfName is this box's own member name (members.json entry carrying selfUUID), lowercased.
	selfName string
	// viewName / viewAddr are PAIR's VIEW-ONLY nodes (configs/view-only-nodes.json), which are not
	// cluster members: lower(name) / lower(address) -> uuid. Consulted after the members.
	viewName map[string]string
	viewAddr map[string]string
	// relay is the card relay's state (relay.go), under its own lock.
	relay relayState
	// resolved remembers, per job, the node UUID an in-flight frame resolved
	// to, so a terminal frame whose names resolve to nothing (a node that
	// reports its fleet id, not its hostname) keeps the card where the job
	// ran instead of re-pointing it. Entries die with the terminal frame.
	resolved   map[string]string
	unresolved map[string]struct{} // name sets already warned about
	warnOnce   sync.Once
	inflight   sync.WaitGroup
	seq        atomic.Int64

	engineMu    sync.Mutex
	engineCache map[string]engineAnswer // lower(seat) -> resolved local engine
	// fetchRoster reads the llama-swap roster; swapclient.FetchRoster unless a
	// test swaps it.
	fetchRoster func(ctx context.Context, endpoint string, timeout time.Duration) (swapclient.Roster, error)

	// The open-card register (orphans.go): one marker per job this process
	// has an in-flight frame out for, so a process that dies before the
	// terminal frame leaves a card another process can close.
	openDirOnce sync.Once
	openDir     string // "" = no register
	openMu      sync.Mutex
	open        map[string]string // job id -> marker path
	posting     map[string]int    // marker file name -> terminal posts in flight (orphans.go, ITS OWN POST); under openMu
	selfOnce    sync.Once
	selfStart   int64
	sweepOnce   sync.Once
	// Refused in-flight frames kept for resending (resend.go), under unsentMu: frameSeq is the
	// newest planned frame of each job in flight, unsent its latest frame PAIR did not take.
	unsentMu   sync.Mutex
	frameN     int64
	frameSeq   map[string]int64
	unsent     map[string]unsentFrame
	resending  bool
	resendWake chan struct{}
	// retryEvery is the resend interval; inflightRetryInterval unless a test sets it.
	retryEvery time.Duration
	// Open running cards for long tool calls (calls.go), by task.
	callMu sync.Mutex
	calls  map[string][]*openCall
	// Seams (tests): process liveness, process start identity, the clock.
	alive     func(pid int) bool
	procStart func(pid int) (int64, bool)
	now       func() time.Time
	// sweepFrameFn builds a sweep's closing frame for a marker; sweepFrame unless a
	// test swaps it (a build failure cannot otherwise be provoked from data).
	sweepFrameFn func(m openMarker, now time.Time) ([]byte, error)
	// originFn names the session and run class SetWireHeaders sends (ADR 0087); nil reads this process's
	// environment. A seam so a test names them without depending on the environment it runs in.
	originFn func() (session, class string)
}

type engineAnswer struct {
	vllm bool
	exp  time.Time
}

// New builds an emitter. It reads nothing until the first use.
func New(c Config) *Emitter {
	if c.Endpoint == "" {
		c.Endpoint = DefaultEndpoint
	}
	e := &Emitter{cfg: c, client: &http.Client{Timeout: sendTimeout, Transport: netguard.SafeTransport(nil)}, appDir: c.AppDir,
		fetchRoster: swapclient.FetchRoster,
		alive:       gpulease.PIDAlive, procStart: gpulease.ProcessStart, now: time.Now}
	e.relay.client = newRelayClient()
	e.relay.probe = e.probeRelayHealth
	if e.appDir == "" {
		// OFFLOAD_PAIR_APPDIR points at a PAIR data dir that is not at the
		// platform default (a portable install, a test fixture).
		e.appDir = strings.TrimSpace(os.Getenv("OFFLOAD_PAIR_APPDIR"))
	}
	if e.appDir == "" {
		e.appDir = defaultAppDir()
	}
	return e
}

// defaultAppDir mirrors PAIR's shared/appdir: %LOCALAPPDATA% on Windows,
// $XDG_CONFIG_HOME or ~/.config on Linux, ~/Library/Application Support on
// macOS, then "Nvidia Corporation/Personal AI Router".
func defaultAppDir() string {
	var base string
	if runtime.GOOS == "windows" {
		base = os.Getenv("LOCALAPPDATA")
	}
	if base == "" {
		if d, err := os.UserConfigDir(); err == nil {
			base = d
		}
	}
	if base == "" {
		return ""
	}
	return filepath.Join(base, "Nvidia Corporation", "Personal AI Router")
}

// keepTestCards is the operator's opt-in to cards for labelled rows (TestCardsEnv).
func (e *Emitter) keepTestCards() bool {
	return strings.TrimSpace(os.Getenv(TestCardsEnv)) != ""
}

// suppressed reports an emitter that is off because its process is a non-production run (Config.Suppressed).
// Nil is not suppressed.
func (e *Emitter) suppressed() bool { return e != nil && e.cfg.Suppressed }

// Enabled is true when the config opts in AND frames have somewhere to go: PAIR is installed on
// this box (its node-id.json exists and names a UUID, or PAIR's node-info answers on loopback
// beside a live ingress), or, with no identity of its own, a card relay member is reachable
// (relay.go).
func (e *Emitter) Enabled() bool {
	if e == nil || !e.cfg.Enabled {
		return false
	}
	if self, _ := e.identity(); self != "" {
		return true
	}
	return e.relayUsable()
}

func (e *Emitter) identity() (self string, members map[string]string) {
	self, members, _ = e.identityFull()
	return self, members
}

// identityFull is identity plus the member address map (lower(ipAddress) ->
// uuid), for a node whose dispatch base is an address literal.
func (e *Emitter) identityFull() (self string, members, byAddr map[string]string) {
	e.ensureIdentity()
	e.idMu.Lock()
	defer e.idMu.Unlock()
	return e.selfUUID, e.members, e.byAddr
}

// ensureIdentity (re)reads PAIR's identity files and optional node-info HTTP
// fallback when the cache is older than identityTTL. All filesystem and HTTP
// I/O runs outside idMu with singleflight deduplication so a slow loopback
// probe never blocks concurrent card-resolution readers behind idMu.
func (e *Emitter) ensureIdentity() {
	for {
		e.idMu.Lock()
		if !e.idAt.IsZero() && time.Since(e.idAt) < identityTTL {
			e.idMu.Unlock()
			return
		}
		if ch := e.idFlight; ch != nil {
			e.idMu.Unlock()
			<-ch
			continue
		}
		ch := make(chan struct{})
		e.idFlight = ch
		appDir := e.appDir
		fbUUID, fbUUIDAt := e.fbUUID, e.fbUUIDAt
		fbIngress, fbIngressAt := e.fbIngress, e.fbIngressAt
		e.idMu.Unlock()

		var (
			selfUUID, idSource, selfName string
			members, byAddr              map[string]string
			viewName, viewAddr           map[string]string
		)
		func() {
			defer func() {
				e.idMu.Lock()
				e.idAt = time.Now()
				e.selfUUID = selfUUID
				e.idSource = idSource
				e.members = members
				e.byAddr = byAddr
				e.selfName = selfName
				e.viewName = viewName
				e.viewAddr = viewAddr
				e.fbUUID, e.fbUUIDAt = fbUUID, fbUUIDAt
				e.fbIngress, e.fbIngressAt = fbIngress, fbIngressAt
				e.idFlight = nil
				e.idMu.Unlock()
				close(ch)
			}()

			raw, err := os.ReadFile(filepath.Join(appDir, "node-id.json"))
			if err != nil {
				// Missing or unreadable (PAIR is another OS user's, or not installed). The members files
				// below stay best-effort: unreadable, only this node resolves.
				id, newUUID, newUUIDAt, newIng, newIngAt := e.fallbackIdentity(err, fbUUID, fbUUIDAt, fbIngress, fbIngressAt)
				fbUUID, fbUUIDAt, fbIngress, fbIngressAt = newUUID, newUUIDAt, newIng, newIngAt
				if id == "" {
					return
				}
				selfUUID = id
				idSource = idSourceNodeInfo
			} else {
				var nid struct {
					NodeUUID string `json:"node_uuid"`
				}
				if json.Unmarshal(raw, &nid) != nil || nid.NodeUUID == "" {
					return
				}
				selfUUID = nid.NodeUUID
				idSource = idSourceFile
			}
			members = map[string]string{}
			byAddr = map[string]string{}
			if raw, err := os.ReadFile(filepath.Join(appDir, "cluster", "members.json")); err == nil {
				var list []struct {
					Name      string `json:"name"`
					NodeUUID  string `json:"nodeUuid"`
					IPAddress string `json:"ipAddress"`
				}
				if json.Unmarshal(raw, &list) == nil {
					for _, m := range list {
						if m.NodeUUID == "" {
							continue
						}
						if m.Name != "" {
							members[strings.ToLower(m.Name)] = m.NodeUUID
							if m.NodeUUID == selfUUID {
								selfName = strings.ToLower(strings.TrimSpace(m.Name))
							}
						}
						if a := strings.ToLower(strings.TrimSpace(m.IPAddress)); a != "" && a != "127.0.0.1" && a != "::1" {
							byAddr[a] = m.NodeUUID
						}
					}
				}
			}
			viewName, viewAddr = readViewOnlyNodes(appDir)
		}()
		return
	}
}

// viewOnlyNodesFile is PAIR's list of nodes the desktop can see but that are not cluster members
// (fork desktop/src/electron/service-bridge/view-only-nodes.ts), relative to the app dir.
var viewOnlyNodesFile = filepath.Join("configs", "view-only-nodes.json")

// readViewOnlyNodes reads the view-only list: a JSON array of {name, address, port, nodeUuid}. A
// missing, empty or malformed file means no view-only nodes, never an error: the members still
// resolve. An entry without a nodeUuid, or naming neither a name nor an address, is skipped.
func readViewOnlyNodes(appDir string) (viewName, viewAddr map[string]string) {
	raw, err := os.ReadFile(filepath.Join(appDir, viewOnlyNodesFile))
	if err != nil {
		return nil, nil
	}
	var list []struct {
		Name     string `json:"name"`
		Address  string `json:"address"`
		NodeUUID string `json:"nodeUuid"`
	}
	if json.Unmarshal(raw, &list) != nil {
		return nil, nil
	}
	viewName, viewAddr = map[string]string{}, map[string]string{}
	for _, n := range list {
		if strings.TrimSpace(n.NodeUUID) == "" {
			continue
		}
		if k := strings.ToLower(strings.TrimSpace(n.Name)); k != "" {
			viewName[k] = n.NodeUUID
		}
		if k := strings.ToLower(strings.TrimSpace(n.Address)); k != "" {
			viewAddr[k] = n.NodeUUID
		}
	}
	return viewName, viewAddr
}

// resolveNode turns the names a job's node is known by into the PAIR UUID
// the frame stamps as scheduledOn. "" as Node means this box. Otherwise the
// first of Node + NodeAliases that matches a member name or address wins;
// failing that, the UUID an earlier frame of the same job resolved to; and
// failing THAT the job is stamped with no node at all (ok=false) — PAIR then
// draws no line and names no node, which is true, where naming this box was
// not (2026-09-20: every terminal frame of a node that reports its fleet id
// re-pointed the card at the delegator; a node dispatched by address never
// got a line). Each unresolved name set is logged once.
func (e *Emitter) resolveNode(ev Event) (uuid string, ok bool) {
	self, members, byAddr := e.identityFull()
	node := strings.ToLower(strings.TrimSpace(ev.Node))
	if node == "" {
		return self, true
	}
	names := make([]string, 0, 1+len(ev.NodeAliases))
	names = append(names, node)
	for _, a := range ev.NodeAliases {
		if a = strings.ToLower(strings.TrimSpace(a)); a != "" {
			names = append(names, a)
		}
	}
	terminal := ev.State == "completed" || ev.State == "failed"
	e.idMu.Lock()
	defer e.idMu.Unlock()
	for _, n := range names {
		if u, hit := members[n]; hit {
			e.remember(ev.JobID, u, terminal)
			return u, true
		}
		if u, hit := byAddr[n]; hit {
			e.remember(ev.JobID, u, terminal)
			return u, true
		}
	}
	// A view-only node is not a cluster member, so the members above always win; a job that ran on
	// one still names it (D10: 256 cards of a view-only node read scheduledOn null).
	for _, n := range names {
		if u, hit := e.viewName[n]; hit {
			e.remember(ev.JobID, u, terminal)
			return u, true
		}
		if u, hit := e.viewAddr[n]; hit {
			e.remember(ev.JobID, u, terminal)
			return u, true
		}
	}
	if u, hit := e.resolved[ev.JobID]; hit {
		if terminal {
			delete(e.resolved, ev.JobID)
		}
		return u, true
	}
	key := strings.Join(names, "|")
	if e.unresolved == nil {
		e.unresolved = map[string]struct{}{}
	}
	if _, seen := e.unresolved[key]; !seen {
		e.unresolved[key] = struct{}{}
		log.Printf("pairworkloads: no PAIR member is named %q; its jobs get no node in PAIR's Jobs list (members: %d)", key, len(members))
	}
	return "", false
}

// remember records (or, on a terminal frame, forgets) a job's resolved node.
// Caller holds idMu.
func (e *Emitter) remember(jobID, uuid string, terminal bool) {
	if jobID == "" {
		return
	}
	if terminal {
		delete(e.resolved, jobID)
		return
	}
	if e.resolved == nil {
		e.resolved = map[string]string{}
	}
	e.resolved[jobID] = uuid
}

// MethodFor maps a workload state to the lifecycle method PAIR expects.
func MethodFor(state string) string {
	switch state {
	case "queued":
		return "workload:submitted"
	case "running":
		return "workload:started"
	case "completed":
		return "workload:completed"
	default:
		return "workload:errored"
	}
}

// EngineFor names the real engine behind a harness task and seat with the
// identifiers PAIR's upstream engine PRs use (llamacpp, vllm) plus the two
// non-text engines the harness drives (whispercpp, comfyui) and the
// accelerators (coral-edgetpu, hailo-8l, rknpu, axera-ax650): an NPU call is not a llama.cpp
// job, and the card's engine badge is how PAIR tells them apart. An rkllm seat
// (chat and vision on the RK3588 NPU, named "<model>-npu") is the same device.
func EngineFor(task, seat string) string {
	// A fleet task type spells its words with dashes (compose-video, run-graph); the harness task
	// names use underscores.
	task = strings.ReplaceAll(task, "-", "_")
	s := strings.ToLower(seat)
	name, _, _ := strings.Cut(s, "@") // a failed forward is recorded "<seat>@fleet"
	switch {
	case strings.Contains(s, "coral"), strings.Contains(s, "edgetpu"):
		return "coral-edgetpu"
	case strings.Contains(s, "hailo"):
		return "hailo-8l"
	case strings.Contains(s, "axera"):
		// Before the "-npu" suffix rule below: an Axera seat named "<model>-npu" is this device.
		return "axera-ax650"
	case strings.Contains(s, "rknpu"), strings.HasSuffix(name, "-npu"):
		return "rknpu"
	case strings.Contains(s, "vllm"):
		return "vllm"
	case strings.Contains(s, "whisper"), task == "transcribe", task == "stt":
		return "whispercpp"
	}
	switch task {
	case "generate_image", "inpaint_image", "edit_image_generative", "upscale_image",
		"generate_video", "animate_character", "generate_audio", "run_graph":
		return "comfyui"
	case "compose_video", "compose_project":
		// HyperFrames on the CPU (ADR 0059): no model and no llama.cpp job.
		return "hyperframes"
	}
	return "llamacpp"
}

// LocalEngine is EngineFor for a seat served by THIS box's llama-swap: a seat
// the name reads as llama.cpp is labelled vllm when the box declares it in
// vllm_seats, directly or through the alias the roster resolves it to. Only a
// local seat can be resolved — a remote node's aliases live in ITS roster —
// so remote placements keep EngineFor. A roster that cannot be read leaves
// the name-based answer, which is what every card carried before.
func (e *Emitter) LocalEngine(task, seat string) string {
	engine := EngineFor(task, seat)
	if engine != "llamacpp" || e == nil || len(e.cfg.VLLMSeats) == 0 {
		return engine
	}
	if e.localVLLM(seat) {
		return "vllm"
	}
	return engine
}

func (e *Emitter) localVLLM(seat string) bool {
	seat = strings.TrimSpace(seat)
	if seat == "" {
		return false
	}
	if declaresVLLM(e.cfg.VLLMSeats, seat) {
		return true
	}
	key := strings.ToLower(seat)
	now := time.Now()
	e.engineMu.Lock()
	if a, ok := e.engineCache[key]; ok && now.Before(a.exp) {
		e.engineMu.Unlock()
		return a.vllm
	}
	e.engineMu.Unlock()

	ans := engineAnswer{exp: now.Add(engineRetryTTL)}
	if e.fetchRoster != nil && e.cfg.SwapEndpoint != "" {
		roster, err := e.fetchRoster(context.Background(), e.cfg.SwapEndpoint, rosterTimeout)
		if err == nil {
			canonical, _ := roster.Canonical(seat)
			ans = engineAnswer{vllm: declaresVLLM(e.cfg.VLLMSeats, canonical), exp: now.Add(engineTTL)}
		}
	}
	e.engineMu.Lock()
	if e.engineCache == nil {
		e.engineCache = map[string]engineAnswer{}
	}
	e.engineCache[key] = ans
	e.engineMu.Unlock()
	return ans.vllm
}

// declaresVLLM mirrors config.DeclaresVLLMSeat over the copied list.
func declaresVLLM(seats []string, id string) bool {
	id = strings.TrimSpace(id)
	if id == "" {
		return false
	}
	for _, s := range seats {
		if strings.EqualFold(strings.TrimSpace(s), id) {
			return true
		}
	}
	return false
}

// isAcceleratorEngine reports whether an EngineFor result names an NPU rather
// than a text / media engine.
func isAcceleratorEngine(engine string) bool {
	switch engine {
	case "coral-edgetpu", "hailo-8l", "rknpu", "axera-ax650":
		return true
	}
	return false
}

func (e *Emitter) frame(ev Event) ([]byte, error) {
	body, _, err := e.build(ev)
	return body, err
}

// build is frame plus the workloadInfo it carries, which the open-card
// register keeps so an orphan's terminal frame names exactly the card PAIR
// holds (same origin, node, engine, ids and timestamps).
func (e *Emitter) build(ev Event) ([]byte, map[string]json.RawMessage, error) {
	self, _ := e.identity()
	if self == "" {
		return nil, nil, fmt.Errorf("pairworkloads: PAIR identity unavailable under %s", e.appDir)
	}
	null := json.RawMessage("null")
	scheduledOn := null
	if u, ok := e.resolveNode(ev); ok {
		scheduledOn = mustJSON(u)
	}
	ms := func(v int64) json.RawMessage {
		if v == 0 {
			return null
		}
		return json.RawMessage(fmt.Sprint(v))
	}
	errRaw, reqRaw := null, null
	if ev.Error != "" {
		errRaw = mustJSON(CardError(ev.Error))
	}
	if ev.Requester != "" {
		reqRaw = mustJSON(ev.Requester)
	}
	created := ev.CreatedAt
	if created == 0 {
		created = time.Now().UnixMilli()
	}
	info := map[string]json.RawMessage{
		"id":             mustJSON(ev.JobID),
		"model":          mustJSON(ev.Model),
		"engine":         mustJSON(ev.Engine),
		"runId":          mustJSON(ev.JobID),
		"state":          mustJSON(ev.State),
		"originatedFrom": mustJSON(self),
		"scheduledOn":    scheduledOn,
		"createdAt":      json.RawMessage(fmt.Sprint(created)),
		"startedAt":      ms(ev.StartedAt),
		"completedAt":    ms(ev.CompletedAt),
		"error":          errRaw,
		"requesterId":    reqRaw,
	}
	body, err := frameBody(MethodFor(ev.State), info)
	return body, info, err
}

// frameBody wraps a workloadInfo in the JSON-RPC notification PAIR expects.
func frameBody(method string, info map[string]json.RawMessage) ([]byte, error) {
	return json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"method":  method,
		"params":  map[string]any{"workloadInfo": info},
	})
}

// CardErrorMax bounds the failure text a PAIR card shows. A jsonschema
// re-pack dump or a full acceptance report runs to hundreds of characters
// and turned the Jobs list into a wall of red (2026-09-17, first live day);
// the card wants the verdict, the ledger keeps the whole reason.
const CardErrorMax = 140

// CardError collapses a failure reason to one short line: whitespace folded,
// cut at CardErrorMax with an ellipsis.
func CardError(reason string) string {
	s := strings.Join(strings.Fields(reason), " ")
	r := []rune(s)
	if len(r) <= CardErrorMax {
		return s
	}
	return strings.TrimSpace(string(r[:CardErrorMax-1])) + "…"
}

func mustJSON(v any) json.RawMessage {
	b, _ := json.Marshal(v)
	return b
}

// Send posts one frame synchronously. A disabled emitter is a silent no-op.
// An in-flight frame is recorded in the open-card register before it is
// posted; a terminal frame's marker is removed once the post was attempted.
func (e *Emitter) Send(ctx context.Context, ev Event) error {
	if !e.Enabled() {
		return nil
	}
	pl, err := e.plan(ev)
	if err != nil {
		return err
	}
	done := e.track(ev, pl)
	err = e.deliver(ctx, pl)
	e.untrack(done, pl, err)
	return err
}

// sendPlan is one frame ready to go: the body, the workloadInfo the open-card register keeps, where
// it is posted (PAIR's loopback ingress, or a relay member's route URL) and, for a relayed frame, the
// node hint its marker keeps so a sweep can rebuild the relay body.
type sendPlan struct {
	body  []byte
	info  map[string]json.RawMessage
	url   string
	relay *relayMeta
	// jobID is the job a relayed frame belongs to (its relay pin is settled by the post's outcome).
	jobID string
	// remote: the producer is another box's process (a frame a relay delivered to this member).
	remote bool
}

// plan builds ev's frame for the way this emitter reports. With a PAIR identity the frame goes to
// the local ingress (a job whose in-flight frames went through a relay keeps its terminal frame on
// that relay, so one card is closed where it was opened); with none it is a relay body for the first
// healthy relay member.
func (e *Emitter) plan(ev Event) (sendPlan, error) {
	self, _ := e.identity()
	if !ev.Remote {
		if u, ok := e.pinnedRelay(ev.JobID); ok {
			return e.relayPlan(ev, u)
		}
	}
	if self != "" || ev.Remote {
		body, info, err := e.build(ev)
		return sendPlan{body: body, info: info, url: e.cfg.Endpoint, remote: ev.Remote}, err
	}
	u := e.relayRoute(ev)
	if u == "" {
		return sendPlan{}, errNoRelay
	}
	return e.relayPlan(ev, u)
}

func (e *Emitter) relayPlan(ev Event, u string) (sendPlan, error) {
	body, info, meta := e.buildRelay(ev)
	if isTerminal(ev.State) {
		e.relay.mu.Lock()
		delete(e.relay.pinned, ev.JobID)
		e.relay.mu.Unlock()
	}
	return sendPlan{body: body, info: info, url: u, relay: meta, jobID: ev.JobID}, nil
}

// deliver posts a planned frame to where its plan says.
func (e *Emitter) deliver(ctx context.Context, pl sendPlan) error {
	if pl.relay != nil {
		err := e.postRelay(ctx, pl.url, pl.body)
		e.settlePin(pl.jobID, pl.url, err)
		return err
	}
	return e.post(ctx, pl.body)
}

// post delivers one built frame within sendTimeout.
func (e *Emitter) post(ctx context.Context, body []byte) error {
	ctx, cancel := context.WithTimeout(ctx, sendTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, e.cfg.Endpoint, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := e.client.Do(req)
	if err != nil {
		return err
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		if rejection(resp.StatusCode) {
			return &rejectedError{endpoint: e.cfg.Endpoint, status: resp.StatusCode}
		}
		return fmt.Errorf("pairworkloads: %s answered %d", e.cfg.Endpoint, resp.StatusCode)
	}
	return nil
}

// Emit posts in the background and never blocks the caller on PAIR. The first
// failure per process logs one line; later ones are silent — PAIR being down
// is normal.
//
// The frame is built and the open-card register updated HERE, on the caller's
// goroutine, so a job's markers follow its frames in order (queued, running,
// terminal) whatever order the background posts finish in. The first Emit of
// an emitter also sweeps the register once for cards a dead process left open.
func (e *Emitter) Emit(ev Event) {
	if !e.Enabled() {
		return
	}
	e.SweepOrphansAsync()
	pl, err := e.plan(ev)
	done := ""
	var n int64
	if err == nil {
		done = e.track(ev, pl)
		n = e.noteFrame(ev)
	}
	e.inflight.Add(1)
	go func() {
		defer e.inflight.Done()
		e.settle(ev.JobID, n, pl, done, err)
	}()
}

// EmitSync is Emit that returns once the post was attempted (bounded by sendTimeout), for the frame a
// caller's ANSWER must not outrun: the terminal frame of a call whose door replies the moment it
// returns. A caller that runs the other way (answers, then its process is killed: an MCP client that
// closes stdin and kills the door after each reply) loses a background Emit that has not posted yet, and
// the card it opened is then closed by the orphan sweep as "harness process exited before the job
// finished", whatever the call's outcome was (2026-10-09). The marker work is the same as Emit's:
// the terminal verdict is parked on disk before the post (track), and removed after it (untrack).
func (e *Emitter) EmitSync(ev Event) {
	if !e.Enabled() {
		return
	}
	e.SweepOrphansAsync()
	pl, err := e.plan(ev)
	done := ""
	var n int64
	if err == nil {
		done = e.track(ev, pl)
		n = e.noteFrame(ev)
	}
	e.settle(ev.JobID, n, pl, done, err)
}

// settle posts a planned frame (unless planning already failed with err), settles its marker, books an
// in-flight frame PAIR refused for resending (resend.go; n is its noteFrame number), and warns once per
// process when PAIR could not be reached. Emit runs it on a background goroutine, EmitSync inline.
func (e *Emitter) settle(jobID string, n int64, pl sendPlan, done string, err error) {
	planned := err == nil
	if planned {
		err = e.deliver(context.Background(), pl)
	}
	// The terminal marker goes only after the post was attempted: a
	// process killed in between still leaves a marker to close the card,
	// and a post that failed leaves the terminal frame for the sweep.
	e.untrack(done, pl, err)
	if planned {
		e.settleInflight(jobID, n, pl, err)
	}
	if err != nil {
		e.warnOnce.Do(func() {
			if e.warnDue() {
				log.Printf("pairworkloads: PAIR ingress unreachable; harness jobs will not appear in PAIR's Jobs list (%v)", err)
			}
		})
	}
}

// warnDue reports whether the unreachable-ingress warning should print now. With WarnQuiet unset it always does (the
// once-per-process guard in settle is the only limit). With it set, the warning prints only when the marker file under
// the resolved state root is missing or older than WarnQuiet, and printing it refreshes the marker. Any filesystem
// error, an unresolvable root, an unwritable marker or a marker dated in the future, answers true: the warning is the
// operator's only signal, so a throttle that cannot be trusted must not hide it.
func (e *Emitter) warnDue() bool {
	if e.cfg.WarnQuiet <= 0 {
		return true
	}
	root, err := gpulease.ResolveStateRoot(e.cfg.StateDir)
	if err != nil {
		return true
	}
	marker := filepath.Join(root, warnMarkerName)
	now := e.now()
	if fi, err := os.Stat(marker); err == nil {
		if age := now.Sub(fi.ModTime()); age >= 0 && age < e.cfg.WarnQuiet {
			return false
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return true
	}
	if err := os.MkdirAll(root, 0o755); err != nil {
		return true
	}
	if err := os.WriteFile(marker, []byte(now.UTC().Format(time.RFC3339)), 0o644); err != nil {
		return true
	}
	_ = os.Chtimes(marker, now, now)
	return true
}

// Wait blocks until every background Emit has finished (tests, shutdown).
func (e *Emitter) Wait() {
	if e != nil {
		e.inflight.Wait()
	}
}

// AttachLedger turns every non-delegation ledger row into one terminal frame.
//
// Skipped on purpose: inner rows (ParentJobID set: one window of a video_watch,
// an escalating attempt, a nested sub-call; the call's own row is its card);
// agent_delegate rows (the delegate runner emits those,
// together with the in-flight states, under one identity so PAIR shows one
// card); agent rows (this box serving SOMEONE ELSE's delegation, already
// reported by the box that asked); cache hits (no GPU work happened).
func (e *Emitter) AttachLedger(l *ledger.Ledger) {
	if e == nil || l == nil || !e.cfg.Enabled {
		return
	}
	l.Observe(func(row ledger.Entry) {
		switch row.Task {
		case "agent_delegate", "agent", "":
			return
		}
		// Work this box served FOR another (a fleet dispatch) is the asking
		// box's card, not a second one here.
		if row.Door == FleetDoor {
			return
		}
		// A remote call's writer carded it (or deliberately did not: no node was chosen).
		if row.CardByCaller {
			return
		}
		// Test, bake and measurement traffic is no card on the production dashboard (register F48 / C23):
		// a process of that class has no emitter at all (FromConfig), and a row a production process
		// wrote for a call pinned for measurement, or through the measure door, says so itself.
		if ledger.ClassOf(row) != "" && !e.keepTestCards() {
			return
		}
		if row.CacheHit {
			return
		}
		// An inner row is a step of a call whose own row carries the card
		// (register C-62 inner-row rule, extended to every multi-row call).
		if row.ParentJobID != "" {
			return
		}
		// FromLedger may read the llama-swap roster (LocalEngine); keep that
		// off the ledger writer's path.
		// A call that opened a running card (Begin) is closed by its own
		// row, on the same card; claim it here, in row order.
		open, started := e.claim(row.Task, row.CallID)
		e.inflight.Add(1)
		go func() {
			defer e.inflight.Done()
			ev := e.fromLedger(row, started != 0)
			if open != nil {
				// The call's door answers the moment Run returns, and Run's close waits for
				// this frame (Begin's end): posted here, on the card's own sent signal, not
				// in a background Emit nobody waits for.
				defer close(open.sent)
				ev = closeWith(ev, open, started)
				e.EmitSync(ev)
				return
			}
			e.Emit(ev)
		}()
	})
}

// FromLedger builds the terminal event for a finished tool call: the row's
// timestamp is the completion, and the latency walks it back to the start.
func (e *Emitter) FromLedger(row ledger.Entry) Event { return e.fromLedger(row, false) }

// fromLedger is FromLedger for a call whose card is known to have run (started): a row has no record
// of its lane's start, and a held-back class (cardOutcome) closes quiet only when the lane never
// held the card. The ledger observer passes what the call's card recorded.
func (e *Emitter) fromLedger(row ledger.Entry, started bool) Event {
	ts := row.TS
	if ts == 0 {
		ts = time.Now().Unix()
	}
	completed := ts * 1000
	created := completed - row.LatencyMs
	if created <= 0 || created > completed {
		created = completed
	}
	model := row.ModelTier
	if model == "" {
		model = row.Task
	}
	engine := e.LocalEngine(row.Task, model)
	// A forwarded accelerator call is recorded as "<node>:<device>" (E-04):
	// the card runs on that node and shows the device, not the pair.
	node := ""
	if isAcceleratorEngine(engine) {
		if i := strings.Index(model, ":"); i > 0 {
			node, model = model[:i], model[i+1:]
		}
	}
	// The short form of the reason: PAIR's error field has always held at most the 120 bytes
	// the ledger used to cut a reason to, and the ledger now stores it whole.
	state, errText := cardOutcome(row.Deferred, row.ErrClass, ledger.ShortReason(row.Reason), started)
	startedAt := created
	if row.Deferred && state == "completed" {
		startedAt = 0 // held back by another job's hold on the card: it never started
	}
	return Event{
		JobID:       fmt.Sprintf("led-%d-%d", ts, e.seq.Add(1)),
		Model:       model,
		Engine:      engine,
		Node:        node,
		State:       state,
		Error:       errText,
		Requester:   Requester(row.OriginSession),
		CreatedAt:   created,
		StartedAt:   startedAt,
		CompletedAt: completed,
	}
}

// Requester is the requesterId the harness stamps: its own name plus the
// session that asked, when one is known.
func Requester(session string) string {
	if session == "" {
		return "offload-harness"
	}
	return "offload-harness/" + session
}
