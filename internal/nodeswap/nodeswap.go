// Package nodeswap is the one reusable engine behind every Windows fleet-node
// binary swap. It replaces the family of per-deploy, per-node .ps1 scripts
// (node-swap-<sha>.ps1, deploy-node-exe.ps1, fleet-node-restart.ps1 stitched
// together by hand each release) with a single, unit-tested sequence that
// every future deploy calls the same way.
//
// It exists because of a real outage: the 2026-09-24 <node-a> 0.140.8 deploy ran
// its restart-and-verify phase over an interactive SSH session. Windows
// OpenSSH kills the whole remote process tree on disconnect (see
// docs/systems/node-swap.md and the windows-ssh-remote-ops-patterns house
// memory), so when the session dropped at the 120s mark the script had
// already swapped the binary but never reached its restart/verify/rollback
// lines — the node sat down for over two hours with nobody watching. This
// package's Run is meant to be launched DETACHED (see setup/windows-node-
// swap-launch.ps1), so an SSH drop mid-run cannot orphan a half-finished swap:
// the process keeps running, keeps writing its log and result file, and still
// reaches its own rollback path if something goes wrong.
//
// Run is a pure sequence over the Deps seam: every OS operation (hashing,
// health reads, process enumeration, renames, tarball extraction, shelling
// out to Start/Stop-ScheduledTask or a restart script) is a function value,
// so the whole state machine — including every rollback branch — is
// unit-testable with fakes, with no real Windows box required.
package nodeswap

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/dmmdea/offload-harness/internal/netguard"
)

// Plan is every input to one node-swap run. It is plain data (no live
// handles), so it can be captured verbatim into the result file and used to
// reconstruct exactly what a run was asked to do.
type Plan struct {
	// Staged is the path to the already-staged new binary. Target is the
	// live binary it replaces.
	Staged string
	Target string

	// ExpectedSHA256 is the hex sha256 the staged binary must hash to before
	// anything is touched. SkipHashCheck exists for tests and dry runs of the
	// plumbing only — production callers always set ExpectedSHA256.
	ExpectedSHA256 string
	SkipHashCheck  bool

	// BackupSuffix names the backup file: "<Target>.bak-<BackupSuffix>".
	// Defaults to a timestamp when empty.
	BackupSuffix string

	// HealthURL is this node's own /fleet/health. Empty means a standalone
	// node with no fleet-serve endpoint (the <node-e> pattern): the
	// fleet-serve idle-wait and the health half of post-restart verification
	// are both skipped — instead the GPU LEASE is waited on (GPULockPath/
	// GPUStateDir below), since a standalone node has no queue depth to read
	// but can still be mid-render under a caller's own `gpu reserve`. PID +
	// image-hash verification still runs whenever a restart mechanism is
	// configured, regardless of which wait path applied.
	HealthURL        string
	WaitIdleTimeout  time.Duration // default 10m
	IdlePollInterval time.Duration // default 5s

	// GPULockPath / GPUStateDir override the GPU lease directory a STANDALONE
	// node (HealthURL == "") waits to clear before swapping — the check the
	// deploy record for d5207011 notes the operator had to do by hand ("gpu
	// status" before and right before the swap). Empty = the harness's own
	// built-in defaults (internal/gpulease.LeaseDir), the same resolution
	// `local-offload gpu status` uses. Ignored when HealthURL is set (a
	// fleet-serve node's own wait-idle already covers this).
	GPULockPath string
	GPUStateDir string

	// Cards are the cards this deploy touches, as GPU UUIDs (the lease ids a lease records,
	// compared case-insensitively; the node-swap command resolves an index or a UUID prefix
	// against the card table before a plan gets here, and refuses an entry that places on no
	// card). Empty = the whole node, and every GPU lease holds the standalone wait, exactly as
	// before. The OPERATOR says which cards, never the tool: a binary swap touches the exe and
	// the processes it may stop, not a card. With cards named, a lease holds the deploy when it
	// sits on one of them, names no cards (the whole node), or is held by a process the deploy
	// would stop (the fleet node, an MCP helper: both take a lease in-process while they render,
	// the lease records its holder's pid, and stopping that process ends the lease on whatever
	// card it sits). The rest are left alone and recorded (Outcome.LeasesLeftAlone). If the
	// processes running the image cannot be listed, nothing is narrowed. Cards with a health URL
	// is refused (validatePlan): that wait is the job count, which is node-wide, because a
	// restart of fleet-serve cuts every job the node is running, whichever card it runs on.
	Cards []string

	// Exactly one of RestartTaskName / RestartCommand should be set for a
	// fleet node; both empty means a standalone binary-only swap (no restart
	// at all — the <node-e> case named in the task).
	//
	// RestartTaskName: a Windows scheduled task Stop/Start wraps the swap
	// (the <node-a> "\offload-fleet-node" pattern).
	//
	// RestartCommand: an arbitrary command that performs its own stop+launch
	// (<node-b>'s fleet-node-restart.ps1, which launches via WMI/CIM because
	// this box has no scheduled task for fleet-serve). Run does not trust its
	// exit code alone — verifyRunning re-derives PID/hash/health
	// independently after it returns.
	RestartTaskName string
	RestartCommand  string
	RestartTimeout  time.Duration // default 60s, applied to RunCommand for the restart step

	VerifyTimeout      time.Duration // default 90s
	VerifyPollInterval time.Duration // default 2s

	// RenderTarball/RenderDir make the render-tree swap (tarball + backup +
	// extract + hash-verify) an OPTION alongside the binary swap, same as
	// every deploy record's render-tree step.
	RenderTarball      string
	RenderDir          string
	RenderBackupSuffix string

	// ProcessMatch is the substring a fleet-serve command line must contain
	// (default "fleet-serve"). MCPMatch identifies an idle MCP-server helper
	// sharing the same exe (default " mcp") — the Windows-only class of
	// holder documented in the 2026-09-24 <node-e> deploy: an idle `... mcp`
	// process can hold an OS-level handle on the exe and block the rename
	// even with no active job. Only a process matching MCPMatch and NOT also
	// matching ProcessMatch is ever stopped to clear a rename; any other
	// holder is reported, never touched.
	ProcessMatch string
	MCPMatch     string

	// DryRun validates the hash and (if HealthURL is set) reads health once,
	// then stops — no file or process is touched.
	DryRun bool

	// NoRollback is for tests exercising the failure path itself; production
	// callers never set it.
	NoRollback bool

	// FleetKey is what the caller read of the config the node's fleet-serve reads; nil = not checked.
	FleetKey *FleetKeyCheck

	// Generation, when set, replaces the file swap (steps 4 and 5: backup-rename and install) for a build that is
	// reached through a junction or symlink: the new build already sits in its own write-once directory, so the
	// swap is re-pointing the link, and a rollback re-points it back. Staged is the new executable, Target the
	// live path through the link; everything else (hash check, idle wait, stop, restart, verification) is the
	// same code. The update verb uses it for llama-swap laid out like every engine (docs/systems/update.md).
	Generation *Generation
}

// Generation is the link flip of a Plan. OldExe and NewExe are the executables behind the link before and after,
// as paths a running process reports for itself (the link resolved): the stop and the verification find the
// process by them, since the OS names the generation directory, not the link.
type Generation struct {
	OldExe, NewExe string
	// Flip points the live link at the new build (toNew true) or back at the previous one (false).
	Flip func(toNew bool) error
}

// at is the plan as seen from one side of the flip: Target becomes that side's real executable, so a process is
// found by the path it reports. A plan without a Generation is returned unchanged.
func (p Plan) at(newBuild bool) Plan {
	if p.Generation == nil {
		return p
	}
	if newBuild {
		p.Target = p.Generation.NewExe
	} else {
		p.Target = p.Generation.OldExe
	}
	return p
}

// FleetKeyCheck is whether the node's config holds a fleet_auth_token, and which config that was. The value itself is
// never read out into the plan.
type FleetKeyCheck struct {
	// Config is the path of the config the caller read.
	Config string
	// Present is true when that config holds a non-empty fleet_auth_token.
	Present bool
}

// Outcome is the full, JSON-serializable record of one run — written to the
// --result file so a caller who launched this detached can poll for it over
// a fresh connection after an SSH drop.
type Outcome struct {
	OK               bool         `json:"ok"`
	DryRun           bool         `json:"dry_run"`
	StartedAt        time.Time    `json:"started_at"`
	FinishedAt       time.Time    `json:"finished_at"`
	DurationSec      float64      `json:"duration_sec"`
	Steps            []StepResult `json:"steps"`
	Error            string       `json:"error,omitempty"`
	RolledBack       bool         `json:"rolled_back"`
	RollbackOK       bool         `json:"rollback_ok,omitempty"`
	OldSHA256        string       `json:"old_sha256,omitempty"`
	NewSHA256        string       `json:"new_sha256,omitempty"`
	BackupPath       string       `json:"backup_path,omitempty"`
	RenderSwapped    bool         `json:"render_swapped,omitempty"`
	RenderBackupPath string       `json:"render_backup_path,omitempty"`
	FinalPID         int          `json:"final_pid,omitempty"`
	FinalImageSHA256 string       `json:"final_image_sha256,omitempty"`
	HealthVersion    string       `json:"health_version,omitempty"`
	// Cards are the cards the deploy declared it touches (Plan.Cards); absent for a whole-node
	// deploy. LeasesLeftAlone names each live GPU lease the standalone wait did NOT wait for
	// because it sits on other cards, so the record says what the swap ran beside.
	Cards           []string `json:"cards,omitempty"`
	LeasesLeftAlone []string `json:"leases_left_alone,omitempty"`
}

// StepResult is one line of the run's audit trail.
type StepResult struct {
	Name   string    `json:"name"`
	OK     bool      `json:"ok"`
	Detail string    `json:"detail,omitempty"`
	At     time.Time `json:"at"`
}

// ProcessInfo is one CIM/Win32_Process row: enough to identify a holder and
// decide whether it is safe to stop.
type ProcessInfo struct {
	PID            int
	CommandLine    string
	ExecutablePath string
	// Unreadable: a process with the target's file name whose path and command line the OS
	// would not give this process (Windows: it runs elevated or as another account, and CIM
	// returns both empty). Nothing can tell whether it is the node, so a swap that stops and
	// restarts the node refuses on it (refuseUnreadableHolders).
	Unreadable bool
}

// HealthInfo is the subset of GET /fleet/health this package reasons about.
type HealthInfo struct {
	OK          bool
	NodeID      string
	Version     string
	RunningJobs int
	QueuedJobs  int
}

// GPULeaseInfo is the minimal GPU-lease signal a standalone node's swap needs
// before touching the binary — a package-local mirror of gpulease.Info
// (Held/Reason only) so this package and its tests never need the full
// gpulease.Info shape or a real lease directory.
type GPULeaseInfo struct {
	Held   bool
	Reason string
	// Leases is every live lease with the cards it sits on (empty Devices = the whole node).
	// A caller that fills only Held and Reason (every Deps written before leases carried
	// cards) is read as one whole-node lease.
	Leases []GPULeaseOnCards
}

// GPULeaseOnCards is one live GPU lease as the standalone wait reads it.
type GPULeaseOnCards struct {
	Epoch  uint64
	Class  string
	Reason string
	// PID is the process that holds the lease (the `gpu reserve` wrapper, or the MCP server or
	// fleet node when it took the lease in-process), 0 when unknown. It is how a deploy tells a
	// lease held by a process it is about to stop from one on another card it can leave alone.
	PID int
	// Devices are the cards the lease sits on, as lease ids (lower-cased GPU UUIDs). Empty is
	// the whole node.
	Devices []string
}

// Deps is the OS/network seam. Every field is a plain function so Run is
// fully unit-testable with fakes; DefaultDeps (deps.go, plus the
// platform-suffixed deps_windows.go / deps_other.go files) wires the real
// implementations.
type Deps struct {
	Hash               func(path string) (string, error)
	ReadHealth         func(ctx context.Context, url string) (HealthInfo, error)
	InspectGPULease    func(lockPath, stateDir string) (GPULeaseInfo, error)
	FindProcessesByExe func(exePath string) ([]ProcessInfo, error)
	// FindRunningByExe is the post-restart VERIFICATION finder: the processes
	// running exePath right now. It is separate from FindProcessesByExe
	// because the two answer different questions off Windows — a Linux swap
	// needs no holders stopped (FindProcessesByExe stays empty there), but its
	// verification must still find the restarted node (a /proc scan). nil =
	// use FindProcessesByExe (every Windows run and every fake-Deps test).
	FindRunningByExe func(exePath string) ([]ProcessInfo, error)
	StopProcess      func(pid int) error
	RenameFile       func(oldPath, newPath string) error
	RemoveAll        func(path string) error
	Exists           func(path string) bool
	MkdirAll         func(path string) error
	RunCommand       func(ctx context.Context, timeout time.Duration, command string) (string, error)
	ExtractTarGz     func(tarGzPath, destDir string) (filesWritten int, err error)
	Sleep            func(d time.Duration)
	Now              func() time.Time

	// CopyFile and IsCrossDeviceRenameErr back installNewBinary's fallback
	// for a same-directory-only rename: RenameFile(Staged, Target) fails
	// outright when the two paths are not on the same volume/filesystem
	// (Windows: a different drive letter — "The system cannot move the file
	// to a different disk drive"; Linux/macOS: EXDEV, "invalid cross-device
	// link"). The 2026-09-24 <node-a> rollout hit this staging the new exe at
	// C:\tmp\ against a D:\ target: the swap rolled back cleanly, but never
	// happened. IsCrossDeviceRenameErr classifies a RenameFile error as this
	// specific, recoverable shape (never any other failure); CopyFile
	// performs the byte-for-byte copy installNewBinary re-hashes before
	// trusting it. Either left nil (an older caller's Deps, or a test that
	// only exercises the same-device path) makes installNewBinary behave
	// exactly as before this fallback existed: the original rename error
	// surfaces unchanged, never a silent no-op.
	CopyFile               func(src, dst string) error
	IsCrossDeviceRenameErr func(err error) bool
}

// Logger is the minimal --log sink: every step and every rollback action is
// appended here as it happens, so a caller polling mid-run (or after a
// simulated SSH drop) sees real progress, not just the final result file.
type Logger struct {
	w func(line string)
}

// NewLogger wraps a write func (nodeswap_cmd.go supplies one that appends to
// a file and optionally echoes to stderr).
func NewLogger(w func(line string)) *Logger {
	if w == nil {
		w = func(string) {}
	}
	return &Logger{w: w}
}

func (l *Logger) Printf(format string, args ...any) {
	l.w(fmt.Sprintf(format, args...))
}

// backupPathFor builds "<target>.bak-<suffix>". A caller-supplied suffix that
// ITSELF already starts with "bak-" (case-insensitive) is trimmed of that
// prefix first — the exact doubled "bak-bak-" mistake the d5207011 <node-b>
// deploy record flagged (an operator passed --backup-suffix
// "bak-2026-09-24-pre-d5207011", not knowing this function prepends its own
// "bak-" too). Cosmetic-only either way (the file is still found and
// restored correctly by its exact name), but a suffix that already reads
// "bak-..." should never become "bak-bak-...".
func backupPathFor(target, suffix string) string {
	trimmed := suffix
	if len(trimmed) >= 4 && strings.EqualFold(trimmed[:4], "bak-") {
		trimmed = trimmed[4:]
	}
	return target + ".bak-" + trimmed
}

// Run executes the full swap sequence. It never panics on a bad Plan; every
// failure is returned inside Outcome (OK=false, Error set) so a caller can
// always write the result file, even when Run's own precondition checks
// reject the Plan before touching anything.
func Run(ctx context.Context, plan Plan, deps Deps, log *Logger) Outcome {
	if log == nil {
		log = NewLogger(nil)
	}
	start := deps.Now()
	out := Outcome{DryRun: plan.DryRun, StartedAt: start}

	step := func(name string, ok bool, detail string) {
		out.Steps = append(out.Steps, StepResult{Name: name, OK: ok, Detail: detail, At: deps.Now()})
		log.Printf("[%s] ok=%v %s", name, ok, detail)
	}
	finish := func() Outcome {
		out.FinishedAt = deps.Now()
		out.DurationSec = out.FinishedAt.Sub(start).Seconds()
		return out
	}
	fail := func(name, detail string) Outcome {
		step(name, false, detail)
		out.OK = false
		out.Error = detail
		return finish()
	}
	// mergeAndFail folds a rollback's own StepResults into the SAME out that
	// step()/fail() above close over (never a copy — Outcome is a value
	// type, and returning a locally-merged copy from a helper would discard
	// every step already recorded on out, including the ones rollback
	// itself just appended through this same closure family).
	mergeAndFail := func(r Outcome) Outcome {
		out.Steps = append(out.Steps, r.Steps...)
		out.RolledBack = r.RolledBack
		out.RollbackOK = r.RollbackOK
		if out.Error == "" {
			out.Error = r.Error
		}
		out.OK = false
		return finish()
	}

	if err := validatePlan(plan); err != nil {
		return fail("validate", err.Error())
	}

	// 0. A node that listens beyond loopback needs fleet_auth_token in the config its fleet-serve reads: every lane of
	// the binary this swap installs requires the fleet bearer, and fleet-serve will not start without the key. A swap
	// that replaced the binary and restarted the node would take it down, so this refuses first, before anything is
	// hashed, waited on, stopped or renamed, on a dry run as on a real one. Only whether the key is there was recorded.
	if c := plan.FleetKey; c != nil && !c.Present && healthBeyondLoopback(plan.HealthURL) {
		return fail("fleet-key", fmt.Sprintf("this node's health URL (%s) is beyond loopback and its config (%s) holds no fleet_auth_token: every lane of the new binary requires the fleet bearer, and fleet-serve will not start on a non-loopback address without the key. Put fleet_auth_token in that config (the value is never read here) and run the swap again, or pass --skip-fleet-key-check when this box's config is not the node's", plan.HealthURL, c.Config))
	}

	// 0b. A swap that stops and restarts the node must be able to see the node. A process on the
	// target's file name that this process cannot read (elevated, or another account's) is one it
	// can neither stop nor tell apart from the new node, and the swap would roll back against a
	// running node (2026-10-19). Refused here, before anything is touched, on a dry run too.
	if plan.RestartTaskName != "" || plan.RestartCommand != "" {
		if err := refuseUnreadableHolders(plan, deps); err != nil {
			return fail("process-access", err.Error())
		}
	}

	// 1. Verify the staged binary's hash before anything else is touched.
	if !plan.SkipHashCheck {
		got, err := deps.Hash(plan.Staged)
		if err != nil {
			return fail("verify-hash", "reading staged binary: "+err.Error())
		}
		if !strings.EqualFold(got, plan.ExpectedSHA256) {
			return fail("verify-hash", fmt.Sprintf("staged sha256 %s does not match expected %s — refusing to swap", got, plan.ExpectedSHA256))
		}
		step("verify-hash", true, got)
	} else {
		step("verify-hash", true, "skipped (SkipHashCheck)")
	}

	if oldHash, err := deps.Hash(plan.Target); err == nil {
		out.OldSHA256 = oldHash
	}

	// 2. Wait for the node to be idle (queue 0, nothing running) before
	// stopping it. A standalone node (no HealthURL) has no queue to read, so
	// it waits on the GPU LEASE instead — it can still be mid-render under a
	// caller's own `gpu reserve` even with no fleet-serve to ask.
	if plan.HealthURL != "" {
		if err := waitIdle(ctx, plan, deps, log); err != nil {
			return fail("wait-idle", err.Error())
		}
		step("wait-idle", true, "queue depth 0")
	} else if deps.InspectGPULease != nil {
		out.Cards = append([]string(nil), plan.Cards...)
		leftAlone, err := waitGPUFree(ctx, plan, deps, log)
		out.LeasesLeftAlone = leftAlone
		if err != nil {
			return fail("wait-idle", err.Error())
		}
		touches := "the whole node"
		if len(plan.Cards) > 0 {
			touches = fmt.Sprintf("%d card(s)", len(plan.Cards))
		}
		detail := fmt.Sprintf("standalone node (no --health-url); waited for the GPU lease to clear (this deploy touches %s)", touches)
		if len(leftAlone) > 0 {
			detail += "; left alone: " + strings.Join(leftAlone, "; ")
		}
		step("wait-idle", true, detail)
	} else {
		step("wait-idle", true, "standalone node (no --health-url); skipped")
	}

	if plan.DryRun {
		step("dry-run", true, "plan validated (hash + idle check only); no file or process was touched")
		out.OK = true
		return finish()
	}

	backupSuffix := plan.BackupSuffix
	if backupSuffix == "" {
		backupSuffix = "swap-" + deps.Now().Format("20060102-150405")
	}
	backupPath := backupPathFor(plan.Target, backupSuffix)

	// 3. Stop whatever is currently serving Target so its file lock clears —
	// necessary on Windows, where a live-image rename fails outright.
	if err := stopForSwap(ctx, plan.at(false), deps, log); err != nil {
		return fail("stop-node", err.Error())
	}
	step("stop-node", true, "")

	if plan.Generation != nil {
		// 4-5 for a linked build: nothing is renamed or copied, the link is re-pointed. A failure here is after
		// stop-node, so it routes through the same rollback (which flips back, restarts and verifies).
		if err := plan.Generation.Flip(true); err != nil {
			r := rollback(ctx, plan, deps, log, "", "", "re-pointing the live link failed: "+err.Error())
			return mergeAndFail(r)
		}
		step("flip-link", true, plan.Generation.NewExe)
	}

	if plan.Generation == nil {
		// 4. Rename the old exe to a backup. On failure, diagnose the holder and
		// — ONLY for an idle MCP helper sharing the exe, never anything else —
		// stop it and retry once.
		//
		// A failure here happens AFTER stop-node (step 3) has already stopped the
		// node, so simply returning would leave a stopped node with nobody ever
		// restarting it — the exact outage class this tool exists to prevent.
		// renameWithRetry either fully succeeds or leaves Target untouched (a
		// Windows same-volume rename is atomic), so recovery is: restart the
		// binary that is still sitting at Target. Passing "" as the backup path
		// tells rollback there is nothing to restore FROM — Target was never
		// moved — so it goes straight to restart+verify.
		if err := renameWithRetry(plan, deps, log, plan.Target, backupPath); err != nil {
			r := rollback(ctx, plan, deps, log, "", "", "backing up the old binary failed: "+err.Error())
			return mergeAndFail(r)
		}
		out.BackupPath = backupPath
		step("backup-old", true, backupPath)

		// 5. Move the new binary into place. A failure here ALSO happens after
		// stop-node, so it routes through the same rollback (which restores
		// backupPath -> Target, then restarts and verifies) instead of the
		// restore-only-no-restart handling this used to have. installNewBinary
		// transparently falls back to a verified copy when Staged and Target are
		// on different volumes (see CopyFile/IsCrossDeviceRenameErr above).
		if err := installNewBinary(plan, deps, log, backupSuffix); err != nil {
			r := rollback(ctx, plan, deps, log, backupPath, "", fmt.Sprintf("moving staged binary into place: %v", err))
			return mergeAndFail(r)
		}
		step("install-new", true, plan.Target)
	}

	// 6. Optional render-tree swap: tarball + backup + extract + hash-verify
	// (the file-count check is the caller's job via the extraction result;
	// this package proves extraction succeeded and rolls back cleanly if not).
	var renderBackupPath string
	if plan.RenderTarball != "" {
		bp, err := swapRenderTree(plan, deps, log)
		renderBackupPath = bp
		if err != nil {
			r := rollback(ctx, plan, deps, log, backupPath, renderBackupPath, "render tree swap failed: "+err.Error())
			return mergeAndFail(r)
		}
		out.RenderSwapped = true
		out.RenderBackupPath = renderBackupPath
		step("swap-render", true, plan.RenderDir)
	}

	newHash, err := deps.Hash(plan.Target)
	if err != nil {
		r := rollback(ctx, plan, deps, log, backupPath, renderBackupPath, "hashing the installed binary failed: "+err.Error())
		return mergeAndFail(r)
	}
	out.NewSHA256 = newHash

	// 7. Restart (or, for a standalone node, do nothing — that is a
	// legitimate configuration, not a failure).
	if err := restartNode(ctx, plan, deps, log); err != nil {
		r := rollback(ctx, plan, deps, log, backupPath, renderBackupPath, "restart failed: "+err.Error())
		return mergeAndFail(r)
	}
	step("restart-node", true, "")

	// 8. Prove the swap: a NEW process, its running image's sha256 equal to
	// what was just installed, and (when configured) a healthy /fleet/health.
	pid, imageSHA, healthVersion, err := verifyRunning(ctx, plan.at(true), deps, newHash)
	if err != nil {
		r := rollback(ctx, plan, deps, log, backupPath, renderBackupPath, "post-restart verification failed: "+err.Error())
		return mergeAndFail(r)
	}
	out.FinalPID = pid
	out.FinalImageSHA256 = imageSHA
	out.HealthVersion = healthVersion
	step("verify-running", true, fmt.Sprintf("pid=%d sha256=%s version=%q", pid, imageSHA, healthVersion))

	out.OK = true
	return finish()
}

// healthBeyondLoopback reports whether a node's health URL names an address beyond loopback, which is a node whose
// fleet-serve listens there. An empty URL is a standalone node with no fleet-serve; an address that cannot be read
// is treated as exposed.
func healthBeyondLoopback(healthURL string) bool {
	if healthURL == "" {
		return false
	}
	u, err := url.Parse(healthURL)
	if err != nil || u.Hostname() == "" {
		return true
	}
	return !netguard.LoopbackAddr(net.JoinHostPort(u.Hostname(), "1"))
}

func validatePlan(p Plan) error {
	if p.Staged == "" || p.Target == "" {
		return errors.New("--staged and --target are required")
	}
	if !p.SkipHashCheck && p.ExpectedSHA256 == "" {
		return errors.New("--sha256 is required (or pass --skip-hash-check, testing only)")
	}
	if p.RestartTaskName != "" && p.RestartCommand != "" {
		return errors.New("--restart-task and --restart-command are mutually exclusive")
	}
	if p.RenderTarball != "" && p.RenderDir == "" {
		return errors.New("--render-dir is required with --render-tarball")
	}
	if len(p.Cards) > 0 && p.HealthURL != "" {
		return errors.New("--cards narrows the standalone GPU-lease wait and does not apply to a node with a health URL (given with --health-url or read from this node's config fleet_listen): its wait is the node's job count, whichever card the jobs run on. Drop --cards, or drop the health URL if this node runs no fleet-serve")
	}
	return nil
}

func waitIdle(ctx context.Context, plan Plan, deps Deps, log *Logger) error {
	timeout := plan.WaitIdleTimeout
	if timeout <= 0 {
		timeout = 10 * time.Minute
	}
	interval := plan.IdlePollInterval
	if interval <= 0 {
		interval = 5 * time.Second
	}
	deadline := deps.Now().Add(timeout)
	var lastErr error
	var lastRunning, lastQueued int
	for {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("wait-idle cancelled: %w", err)
		}
		h, err := deps.ReadHealth(ctx, plan.HealthURL)
		if err == nil && h.OK && h.RunningJobs == 0 && h.QueuedJobs == 0 {
			return nil
		}
		if err != nil {
			lastErr = err
		} else {
			lastRunning, lastQueued = h.RunningJobs, h.QueuedJobs
		}
		if deps.Now().After(deadline) {
			if lastErr != nil {
				return fmt.Errorf("node never went idle within %s: last health read failed: %w", timeout, lastErr)
			}
			return fmt.Errorf("node never went idle within %s: running=%d queued=%d", timeout, lastRunning, lastQueued)
		}
		log.Printf("wait-idle: not yet (running=%d queued=%d err=%v); retrying", lastRunning, lastQueued, lastErr)
		if err := sleepCtx(ctx, deps.Sleep, interval); err != nil {
			return fmt.Errorf("wait-idle cancelled: %w", err)
		}
	}
}

// waitGPUFree is waitIdle's counterpart for a STANDALONE node (no fleet-serve
// queue depth to read): it polls the GPU lease instead, refusing to proceed
// while it is held — the check a standalone-node deploy previously left to
// the operator's own judgment ("gpu status" by hand, before and right before
// the swap). Same timeout/interval/logging shape as waitIdle on purpose, so
// the two paths read alike in --log.
//
// It waits for the leases that sit on the cards the deploy touches (Plan.Cards; none declared
// is the whole node, so every lease), and returns a line for each live lease it did NOT wait
// for, so the outcome records what the swap ran beside (GPU routing P7).
func waitGPUFree(ctx context.Context, plan Plan, deps Deps, log *Logger) (leftAlone []string, err error) {
	if deps.InspectGPULease == nil {
		// No dep wired (an older caller, or a test that only exercises the
		// fleet-serve path): behave exactly as before this field existed —
		// nothing to wait on, standalone swap proceeds unchecked.
		return nil, nil
	}
	timeout := plan.WaitIdleTimeout
	if timeout <= 0 {
		timeout = 10 * time.Minute
	}
	interval := plan.IdlePollInterval
	if interval <= 0 {
		interval = 5 * time.Second
	}
	deadline := deps.Now().Add(timeout)
	var lastErr error
	var lastReason string
	for {
		if err := ctx.Err(); err != nil {
			return leftAlone, fmt.Errorf("wait-gpu-free cancelled: %w", err)
		}
		info, ierr := deps.InspectGPULease(plan.GPULockPath, plan.GPUStateDir)
		var holding []string
		if ierr == nil {
			holding, leftAlone = splitLeases(info, plan.Cards, nil)
			if len(leftAlone) > 0 {
				// A lease on another card is left alone only when stopping what this deploy stops
				// cannot end it: a process the deploy would stop (the fleet node, an MCP helper)
				// takes a lease IN-PROCESS while it renders, and the lease records its holder.
				if stoppable, serr := stoppableHolders(plan, deps); serr != nil {
					// The processes running the image cannot be listed, so no lease can be shown
					// not to be one of them: the whole-node wait, as before --cards existed.
					log.Printf("wait-gpu-free: cannot list the processes running %s (%v); not narrowing the wait to the deploy's cards", plan.Target, serr)
					holding, leftAlone = splitLeases(info, nil, nil)
				} else {
					holding, leftAlone = splitLeases(info, plan.Cards, stoppable)
				}
			}
			if len(holding) == 0 {
				return leftAlone, nil
			}
		}
		if ierr != nil {
			lastErr = ierr
		} else {
			lastReason = strings.Join(holding, "; ")
		}
		if deps.Now().After(deadline) {
			if lastErr != nil {
				return leftAlone, fmt.Errorf("GPU lease never cleared within %s: last read failed: %w", timeout, lastErr)
			}
			return leftAlone, fmt.Errorf("GPU lease never cleared within %s: held (%s)", timeout, lastReason)
		}
		log.Printf("wait-gpu-free: still held (%s) err=%v; retrying", lastReason, lastErr)
		if err := sleepCtx(ctx, deps.Sleep, interval); err != nil {
			return leftAlone, fmt.Errorf("wait-gpu-free cancelled: %w", err)
		}
	}
}

// sleepCtx honors context cancellation around deps.Sleep while preserving
// injected fake clocks in unit tests.
func sleepCtx(ctx context.Context, sleep func(time.Duration), d time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if sleep != nil {
		sleep(d)
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// splitLeases sorts the live leases into the ones that hold a deploy touching cards (a lease
// on one of them, or one that names no cards: the whole node) and the ones it leaves alone.
// cards empty is the whole node, so every lease holds. A caller that reports Held with no
// per-lease detail is read as one whole-node lease carrying info.Reason. Each line names the
// lease: its epoch, class, how many cards it sits on and why.
//
// stoppable is the set of pids of the processes running the image being replaced that this
// deploy would stop. A lease one of them holds is ended by the stop whatever cards it sits on,
// so it holds the deploy even on cards the operator did not name. nil means none are known.
func splitLeases(info GPULeaseInfo, cards []string, stoppable map[int]bool) (holding, leftAlone []string) {
	if !info.Held && len(info.Leases) == 0 {
		return nil, nil
	}
	leases := info.Leases
	if len(leases) == 0 {
		return []string{info.Reason}, nil
	}
	for _, l := range leases {
		line := fmt.Sprintf("epoch %d %s lease on %s (%s)", l.Epoch, l.Class, leaseCardsPhrase(l.Devices), l.Reason)
		switch {
		case len(cards) == 0 || len(l.Devices) == 0 || sharesCard(l.Devices, cards):
			holding = append(holding, line)
		case l.PID > 0 && stoppable[l.PID]:
			holding = append(holding, fmt.Sprintf("%s; held by pid %d, a process this deploy would stop", line, l.PID))
		default:
			leftAlone = append(leftAlone, line)
		}
	}
	return holding, leftAlone
}

// refuseUnreadableHolders returns an error naming every process on plan.Target's file name whose
// path and command line the OS would not give this process. An enumeration error is left to the
// steps that list processes later, which report it in their own words.
func refuseUnreadableHolders(plan Plan, deps Deps) error {
	if deps.FindProcessesByExe == nil {
		return nil
	}
	procs, err := deps.FindProcessesByExe(plan.Target)
	if err != nil {
		return nil
	}
	var pids []string
	for _, p := range procs {
		if p.Unreadable {
			pids = append(pids, strconv.Itoa(p.PID))
		}
	}
	if len(pids) == 0 {
		return nil
	}
	return fmt.Errorf("pid %s runs a program named %s whose path and command line this process cannot read: it runs elevated or as another account (a node restarted over `ssh localhost` runs elevated). node-swap could neither stop it nor see the new node start, and would roll back against a running node. Nothing was touched. Run node-swap at the node's elevation (an elevated shell, or through `ssh localhost`)",
		strings.Join(pids, ", "), filepath.Base(plan.Target))
}

// Preflight is what Run checks before it touches anything, without waiting or moving a file: the plan is valid and,
// when a restart is configured, no process on the target's name is one this process cannot read. A caller that
// stages a download first (the update verb) calls it before the download, so a swap that Run would refuse costs
// nothing.
func Preflight(plan Plan, deps Deps) error {
	if err := validatePlan(plan); err != nil {
		return err
	}
	if plan.RestartTaskName != "" || plan.RestartCommand != "" {
		return refuseUnreadableHolders(plan, deps)
	}
	return nil
}

// mayStop reports whether this deploy may stop p: stopForSwap stops the node process (the
// ProcessMatch class) and renameWithRetry stops an MCP helper (the MCPMatch class). A process
// that matches neither, a `gpu reserve` wrapper for one, is never stopped: it keeps running its
// old image, so a lease it holds is not ended by the deploy.
func mayStop(plan Plan, p ProcessInfo) bool {
	return strings.Contains(p.CommandLine, procMatch(plan)) || strings.Contains(p.CommandLine, mcpMatch(plan))
}

// stoppableHolders lists the pids of the processes running plan.Target that this deploy may stop.
// It reads them the way the post-restart verification does (FindRunningByExe when wired, else
// FindProcessesByExe), and an error means the processes cannot be listed.
func stoppableHolders(plan Plan, deps Deps) (map[int]bool, error) {
	find := deps.FindRunningByExe
	if find == nil {
		find = deps.FindProcessesByExe
	}
	if find == nil {
		return nil, errors.New("no process finder is wired")
	}
	procs, err := find(plan.Target)
	if err != nil {
		return nil, err
	}
	out := map[int]bool{}
	for _, p := range procs {
		if p.PID > 0 && mayStop(plan, p) {
			out[p.PID] = true
		}
	}
	return out, nil
}

// leaseHolders maps each live lease's holder pid to its epoch, for the rename retry's guard: a
// process that holds a lease is not idle, whatever cards the lease sits on. known is false when a
// lease is held whose holder is not named (a caller that reports only Held), because then no
// helper can be shown to hold nothing. A nil InspectGPULease (an older caller) reads as no leases.
func leaseHolders(plan Plan, deps Deps) (byPID map[int]uint64, known bool, err error) {
	if deps.InspectGPULease == nil {
		return nil, true, nil
	}
	info, err := deps.InspectGPULease(plan.GPULockPath, plan.GPUStateDir)
	if err != nil {
		return nil, false, err
	}
	byPID = map[int]uint64{}
	for _, l := range info.Leases {
		if l.PID > 0 {
			byPID[l.PID] = l.Epoch
		}
	}
	if info.Held && len(info.Leases) == 0 {
		return byPID, false, nil
	}
	return byPID, true, nil
}

func leaseCardsPhrase(devices []string) string {
	switch len(devices) {
	case 0:
		return "the whole node"
	case 1:
		return "1 card"
	default:
		return fmt.Sprintf("%d cards", len(devices))
	}
}

func sharesCard(a, b []string) bool {
	for _, x := range a {
		for _, y := range b {
			if strings.EqualFold(strings.TrimSpace(x), strings.TrimSpace(y)) {
				return true
			}
		}
	}
	return false
}

func procMatch(plan Plan) string {
	if plan.ProcessMatch != "" {
		return plan.ProcessMatch
	}
	return "fleet-serve"
}

func mcpMatch(plan Plan) string {
	if plan.MCPMatch != "" {
		return plan.MCPMatch
	}
	return " mcp"
}

func stopForSwap(ctx context.Context, plan Plan, deps Deps, log *Logger) error {
	if plan.RestartTaskName != "" {
		_, _ = deps.RunCommand(ctx, 15*time.Second, fmt.Sprintf("Stop-ScheduledTask -TaskName %s -ErrorAction SilentlyContinue", psQuote(plan.RestartTaskName)))
	}
	match := procMatch(plan)
	procs, err := deps.FindProcessesByExe(plan.Target)
	if err != nil {
		return fmt.Errorf("enumerating processes on %s: %w", plan.Target, err)
	}
	var stopped []int
	for _, p := range procs {
		if !strings.Contains(p.CommandLine, match) {
			continue
		}
		if err := deps.StopProcess(p.PID); err != nil {
			log.Printf("stop-node: pid %d did not stop cleanly: %v", p.PID, err)
		}
		stopped = append(stopped, p.PID)
	}
	if len(stopped) == 0 {
		if plan.RestartTaskName != "" {
			log.Printf("stop-node: no %q process left on %s after ending task %s", match, plan.Target, plan.RestartTaskName)
		} else {
			log.Printf("stop-node: no running %q process found on %s", match, plan.Target)
		}
		return nil
	}
	deadline := deps.Now().Add(20 * time.Second)
	for {
		still, _ := deps.FindProcessesByExe(plan.Target)
		alive := 0
		for _, p := range still {
			if strings.Contains(p.CommandLine, match) {
				alive++
			}
		}
		if alive == 0 {
			return nil
		}
		if deps.Now().After(deadline) {
			return fmt.Errorf("stopped pid(s) %v but %d matching process(es) still alive after 20s", stopped, alive)
		}
		deps.Sleep(500 * time.Millisecond)
	}
}

// renameWithRetry implements requirement 2's holder-diagnosis rule exactly:
// on a rename failure, identify who holds the file; stop ONLY a process that
// is an idle MCP helper on the same exe (matches MCPMatch, does NOT also
// match ProcessMatch — a live fleet-serve holder is never touched here, it
// was already handled by stopForSwap); anything else is reported and left
// running.
//
// "Idle" is checked, not assumed: an MCP helper takes a GPU lease in-process while it
// renders, so a helper that holds a live lease (the lease records its holder's pid), on any
// card, is left running, and the rename then fails and rolls back. Stopping it would end the
// render. If the leases cannot be read, or a lease is held whose holder is not named, no
// helper can be shown to hold none and none is stopped.
func renameWithRetry(plan Plan, deps Deps, log *Logger, from, to string) error {
	err := deps.RenameFile(from, to)
	if err == nil {
		return nil
	}
	log.Printf("backup-old: rename failed (%v); diagnosing holders of %s", err, from)
	holders, herr := deps.FindProcessesByExe(from)
	if herr != nil {
		return fmt.Errorf("rename failed (%w) and holder diagnosis also failed: %w", err, herr)
	}
	if len(holders) == 0 {
		return fmt.Errorf("rename failed (%w) and no CIM-visible process holds %s — likely an external handle (antivirus, Explorer preview); not stopping anything blind", err, from)
	}
	mm, pm := mcpMatch(plan), procMatch(plan)
	heldBy, heldKnown, lerr := leaseHolders(plan, deps)
	var stopped []int
	var left []string
	for _, h := range holders {
		if strings.Contains(h.CommandLine, mm) && !strings.Contains(h.CommandLine, pm) {
			if lerr != nil {
				left = append(left, fmt.Sprintf("pid %d (mcp, not stopped: the GPU leases could not be read, so it cannot be shown to hold none: %v)", h.PID, lerr))
				continue
			}
			if epoch, holds := heldBy[h.PID]; holds {
				left = append(left, fmt.Sprintf("pid %d (mcp, holds the epoch %d GPU lease in-process; not stopped: that would end the render)", h.PID, epoch))
				continue
			}
			if !heldKnown {
				left = append(left, fmt.Sprintf("pid %d (mcp, not stopped: a GPU lease is held and its holder is not named, so it cannot be shown to hold none)", h.PID))
				continue
			}
			if serr := deps.StopProcess(h.PID); serr == nil {
				stopped = append(stopped, h.PID)
			} else {
				left = append(left, fmt.Sprintf("pid %d (idle mcp, stop failed: %v)", h.PID, serr))
			}
		} else {
			left = append(left, fmt.Sprintf("pid %d cmdline=%q", h.PID, h.CommandLine))
		}
	}
	if len(stopped) == 0 {
		return fmt.Errorf("rename failed (%w); holder(s) found but none is a stoppable idle mcp process: %s", err, strings.Join(left, "; "))
	}
	log.Printf("backup-old: stopped idle mcp holder(s) %v (left running: %s); retrying rename", stopped, strings.Join(left, "; "))
	deps.Sleep(time.Second)
	if rerr := deps.RenameFile(from, to); rerr != nil {
		return fmt.Errorf("rename still failed after stopping idle holder(s) %v: %w (also holding: %s)", stopped, rerr, strings.Join(left, "; "))
	}
	return nil
}

// installNewBinary moves the staged binary into place (Run's step 5). The
// common case is a same-device rename: fast and atomic, deps.RenameFile
// succeeds on the first try and this returns immediately.
//
// When Staged and Target are staged on different volumes — Windows: a
// different drive letter (os.Rename fails with "The system cannot move the
// file to a different disk drive", raw Win32 ERROR_NOT_SAME_DEVICE; Linux/
// macOS: EXDEV, "invalid cross-device link") — it falls back to copying the
// staged binary into a temp file next to Target, IN TARGET'S OWN DIRECTORY
// (same-device by construction, so the final move can use the fast rename
// path), re-hashing the copy before ever trusting it, and cleaning up the
// temp file on any failure along the way: a copy that fails outright, or one
// that silently corrupts in transit, is treated exactly like a rename
// failure — never installed. suffix names the temp file (".new-<suffix>",
// the same run-suffix Run's backup file uses) so concurrent runs against the
// same Target never collide.
//
// A Deps with IsCrossDeviceRenameErr or CopyFile left nil (an older caller,
// or a test exercising only the same-device path) gets the ORIGINAL rename
// error back unchanged — this is a fallback, never a silent no-op.
func installNewBinary(plan Plan, deps Deps, log *Logger, suffix string) error {
	renameErr := deps.RenameFile(plan.Staged, plan.Target)
	if renameErr == nil {
		return nil
	}
	if deps.IsCrossDeviceRenameErr == nil || !deps.IsCrossDeviceRenameErr(renameErr) {
		return renameErr
	}
	if deps.CopyFile == nil {
		return fmt.Errorf("staged binary is on a different volume than the target (%w) and no cross-device copy fallback is wired", renameErr)
	}
	log.Printf("install-new: rename failed (%v) — %s and %s are on different volumes; copying instead", renameErr, plan.Staged, plan.Target)
	srcHash, err := deps.Hash(plan.Staged)
	if err != nil {
		return fmt.Errorf("rename failed (%w) and re-hashing the staged binary for a cross-device copy also failed: %w", renameErr, err)
	}
	tmp := plan.Target + ".new-" + suffix
	if err := deps.CopyFile(plan.Staged, tmp); err != nil {
		_ = deps.RemoveAll(tmp)
		return fmt.Errorf("cross-device copy of staged binary failed: %w (original rename error: %w)", err, renameErr)
	}
	gotHash, err := deps.Hash(tmp)
	if err != nil {
		_ = deps.RemoveAll(tmp)
		return fmt.Errorf("hashing the cross-device copy failed: %w", err)
	}
	if !strings.EqualFold(gotHash, srcHash) {
		_ = deps.RemoveAll(tmp)
		return fmt.Errorf("cross-device copy corrupted in transit: copy sha256 %s does not match staged binary's %s", gotHash, srcHash)
	}
	if err := deps.RenameFile(tmp, plan.Target); err != nil {
		_ = deps.RemoveAll(tmp)
		return fmt.Errorf("installing the verified cross-device copy failed: %w", err)
	}
	log.Printf("install-new: cross-device copy verified (sha256 %s) and installed at %s", gotHash, plan.Target)
	return nil
}

func swapRenderTree(plan Plan, deps Deps, log *Logger) (backupPath string, err error) {
	suffix := plan.RenderBackupSuffix
	if suffix == "" {
		suffix = "render-" + deps.Now().Format("20060102-150405")
	}
	backupPath = backupPathFor(plan.RenderDir, suffix)
	hadExisting := deps.Exists(plan.RenderDir)
	if hadExisting {
		if err := deps.RenameFile(plan.RenderDir, backupPath); err != nil {
			return "", fmt.Errorf("backing up render dir: %w", err)
		}
	}
	if err := deps.MkdirAll(plan.RenderDir); err != nil {
		if hadExisting {
			_ = deps.RenameFile(backupPath, plan.RenderDir)
		}
		return "", fmt.Errorf("creating render dir: %w", err)
	}
	n, exErr := deps.ExtractTarGz(plan.RenderTarball, plan.RenderDir)
	if exErr != nil || n == 0 {
		_ = deps.RemoveAll(plan.RenderDir)
		if hadExisting {
			if rerr := deps.RenameFile(backupPath, plan.RenderDir); rerr != nil {
				return backupPath, fmt.Errorf("extracting render tarball failed (%v) and restoring the backup also failed: %v", exErr, rerr)
			}
		}
		if exErr != nil {
			return "", fmt.Errorf("extracting render tarball: %w", exErr)
		}
		return "", errors.New("render tarball extracted 0 files")
	}
	log.Printf("swap-render: extracted %d files into %s (backup at %s)", n, plan.RenderDir, backupPath)
	if !hadExisting {
		// Nothing was actually backed up (there was no prior render dir), so
		// there is nothing for a later rollback to restore from — returning
		// the computed-but-never-written path here would make rollback
		// attempt (and fail) a restore from a backup that was never made.
		// RenderDir being freshly created is what rollback's plain RemoveAll
		// undoes correctly on its own.
		return "", nil
	}
	return backupPath, nil
}

func restartNode(ctx context.Context, plan Plan, deps Deps, log *Logger) error {
	timeout := plan.RestartTimeout
	if timeout <= 0 {
		timeout = 60 * time.Second
	}
	switch {
	case plan.RestartCommand != "":
		out, err := deps.RunCommand(ctx, timeout, plan.RestartCommand)
		log.Printf("restart-node: command output: %s", truncate(out, 4000))
		if err != nil {
			return fmt.Errorf("restart command failed: %w", err)
		}
		return nil
	case plan.RestartTaskName != "":
		out, err := deps.RunCommand(ctx, timeout, fmt.Sprintf("Start-ScheduledTask -TaskName %s", psQuote(plan.RestartTaskName)))
		log.Printf("restart-node: Start-ScheduledTask output: %s", truncate(out, 1000))
		if err != nil {
			return fmt.Errorf("Start-ScheduledTask %s failed: %w", plan.RestartTaskName, err)
		}
		return nil
	default:
		log.Printf("restart-node: no --restart-task/--restart-command given; standalone swap, nothing to restart")
		return nil
	}
}

// verifyRunning proves the swap: a process matching ProcessMatch on Target
// whose own running image hashes to expectedHash, and — whenever a restart
// mechanism or health URL is configured — a healthy /fleet/health. A
// standalone swap with no restart mechanism at all is proven by hash alone
// (there is nothing to restart or poll).
func verifyRunning(ctx context.Context, plan Plan, deps Deps, expectedHash string) (pid int, imageSHA, healthVersion string, err error) {
	if plan.RestartTaskName == "" && plan.RestartCommand == "" {
		h, herr := deps.Hash(plan.Target)
		if herr != nil {
			return 0, "", "", fmt.Errorf("reading installed binary for verification: %w", herr)
		}
		if !strings.EqualFold(h, expectedHash) {
			return 0, "", "", fmt.Errorf("installed binary sha256 %s does not match what was just written (%s)", h, expectedHash)
		}
		return 0, h, "", nil
	}

	timeout := plan.VerifyTimeout
	if timeout <= 0 {
		timeout = 90 * time.Second
	}
	interval := plan.VerifyPollInterval
	if interval <= 0 {
		interval = 2 * time.Second
	}
	deadline := deps.Now().Add(timeout)
	match := procMatch(plan)
	find := deps.FindRunningByExe
	if find == nil {
		find = deps.FindProcessesByExe
	}
	var lastErr error
	var unreadable []string // the last poll's processes on the target's name that this process cannot read
	for {
		if err := ctx.Err(); err != nil {
			return 0, "", "", fmt.Errorf("verify-running cancelled: %w", err)
		}
		procs, perr := find(plan.Target)
		if perr != nil {
			lastErr = perr
		}
		unreadable = unreadable[:0]
		for _, p := range procs {
			if p.Unreadable {
				unreadable = append(unreadable, strconv.Itoa(p.PID))
			}
			if !strings.Contains(p.CommandLine, match) {
				continue
			}
			hashPath := p.ExecutablePath
			if hashPath == "" {
				hashPath = plan.Target
			}
			imgHash, herr := deps.Hash(hashPath)
			if herr != nil {
				lastErr = herr
				continue
			}
			if !strings.EqualFold(imgHash, expectedHash) {
				lastErr = fmt.Errorf("pid %d image sha256 %s does not match installed %s", p.PID, imgHash, expectedHash)
				continue
			}
			if plan.HealthURL == "" {
				return p.PID, imgHash, "", nil
			}
			h, herr2 := deps.ReadHealth(ctx, plan.HealthURL)
			if herr2 != nil || !h.OK {
				lastErr = fmt.Errorf("health check failed: %v", herr2)
				continue
			}
			return p.PID, imgHash, h.Version, nil
		}
		if deps.Now().After(deadline) {
			if lastErr != nil {
				return 0, "", "", fmt.Errorf("no verified new %q process within %s: %w", match, timeout, lastErr)
			}
			if len(unreadable) > 0 {
				return 0, "", "", fmt.Errorf("no %q process this process can read appeared within %s, but pid %s runs %s unreadably: the restart started the node at another elevation (or account) than node-swap runs at, so it cannot be verified from here; run node-swap at the node's elevation",
					match, timeout, strings.Join(unreadable, ", "), filepath.Base(plan.Target))
			}
			return 0, "", "", fmt.Errorf("no %q process appeared within %s", match, timeout)
		}
		if err := sleepCtx(ctx, deps.Sleep, interval); err != nil {
			return 0, "", "", fmt.Errorf("verify-running cancelled: %w", err)
		}
	}
}

// rollback restores the previous binary (and render tree, if it was
// swapped), restarts, and re-verifies — the automatic recovery every failure
// branch above routes through. It never leaves the box worse than it found
// it: even when a step here fails, whatever succeeded (e.g. the binary
// restore) stays applied rather than being undone again.
func rollback(ctx context.Context, plan Plan, deps Deps, log *Logger, backupPath, renderBackupPath, reason string) Outcome {
	out := Outcome{Error: reason}
	step := func(name string, ok bool, detail string) {
		out.Steps = append(out.Steps, StepResult{Name: name, OK: ok, Detail: detail, At: deps.Now()})
		log.Printf("[rollback:%s] ok=%v %s", name, ok, detail)
	}
	log.Printf("ROLLING BACK: %s", reason)
	if plan.NoRollback {
		step("rollback", false, "disabled by --no-rollback (testing only); box left as-is: "+reason)
		out.RolledBack = false
		return out
	}

	// Stop whatever is currently running (the bad new binary, if it managed
	// to start at all) before touching files again. A linked build can be running from either side of the flip.
	_ = stopForSwap(ctx, plan.at(true), deps, log)
	if plan.Generation != nil {
		_ = stopForSwap(ctx, plan.at(false), deps, log)
	}

	if renderBackupPath != "" {
		_ = deps.RemoveAll(plan.RenderDir)
		if err := deps.RenameFile(renderBackupPath, plan.RenderDir); err != nil {
			step("restore-render", false, err.Error())
		} else {
			step("restore-render", true, plan.RenderDir)
		}
	}

	// backupPath is "" (or does not exist on disk) when the failure that
	// triggered this rollback happened BEFORE anything was ever moved (the
	// backup-old step itself failing — see Run's step 4) — Target still
	// holds the original binary untouched, so there is nothing to restore
	// FROM, and restoring would only fail on a missing source file. Only a
	// genuinely broken state (no backup AND Target missing) is reported as
	// a real restore failure.
	switch {
	case plan.Generation != nil:
		if err := plan.Generation.Flip(false); err != nil {
			step("restore-link", false, err.Error())
			out.RolledBack = false
			out.RollbackOK = false
			return out
		}
		step("restore-link", true, plan.Generation.OldExe)
	case backupPath != "" && deps.Exists(backupPath):
		if err := deps.RemoveAll(plan.Target); err != nil {
			log.Printf("rollback: clearing %s before restore: %v (continuing — RenameFile below will surface a real failure if this matters)", plan.Target, err)
		}
		if err := deps.RenameFile(backupPath, plan.Target); err != nil {
			step("restore-backup", false, err.Error())
			out.RolledBack = false
			out.RollbackOK = false
			return out
		}
		step("restore-backup", true, plan.Target)
	case deps.Exists(plan.Target):
		step("restore-backup", true, "no backup to restore — "+plan.Target+" was never moved")
	default:
		step("restore-backup", false, fmt.Sprintf("no backup at %q and %q is missing — cannot recover the binary", backupPath, plan.Target))
		out.RolledBack = false
		out.RollbackOK = false
		return out
	}
	out.RolledBack = true

	if err := restartNode(ctx, plan, deps, log); err != nil {
		step("restart-after-rollback", false, err.Error())
		out.RollbackOK = false
		return out
	}
	step("restart-after-rollback", true, "")

	oldPlan := plan.at(false)
	oldHash, _ := deps.Hash(oldPlan.Target)
	if _, _, _, err := verifyRunning(ctx, oldPlan, deps, oldHash); err != nil {
		step("verify-after-rollback", false, err.Error())
		out.RollbackOK = false
		return out
	}
	step("verify-after-rollback", true, "old binary confirmed running again")
	out.RollbackOK = true
	return out
}

func truncate(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) <= n {
		return s
	}
	return s[:n] + "...(truncated)"
}

// psQuote wraps a value in single quotes for a PowerShell command string,
// escaping embedded single quotes by doubling them (PowerShell's own
// escape). Task/host names here always come from Plan fields the caller
// controls, never untrusted input, but this keeps the generated command
// well-formed regardless.
func psQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}
