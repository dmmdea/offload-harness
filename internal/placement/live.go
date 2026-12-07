package placement

import (
	"context"
	"encoding/json"
	"net/http"
	"sync"
	"time"

	"github.com/dmmdea/offload-harness/internal/config"
	"github.com/dmmdea/offload-harness/internal/displaystate"
	"github.com/dmmdea/offload-harness/internal/gpuprobe"
	"github.com/dmmdea/offload-harness/internal/modelaffinity"
	"github.com/dmmdea/offload-harness/internal/netguard"
	"github.com/dmmdea/offload-harness/internal/seatload"
)

// gpuProbeTimeout bounds the one nvidia-smi exec a snapshot makes: a wedged
// driver can hang nvidia-smi for tens of seconds and an admission decision
// must not wait behind it.
const gpuProbeTimeout = 5 * time.Second

// seatProbeTimeout bounds the seatload read of one seat (two loopback GETs,
// three with the roster) — the same budget the delegate's busy probe uses.
const seatProbeTimeout = 4 * time.Second

// DefaultSnapshotTTL is how long one reading serves: 2 s, so a 32-subtask
// spread deciding per subtask per tick execs nvidia-smi once, not 32 times.
const DefaultSnapshotTTL = 2 * time.Second

// Snapshot is the memoised Live of the local box. Every reader is read at most
// once per ttl — one gpuprobe.Read serves every DeviceFree/DeviceIndex, one
// HostFreeRAMGiB every HostFree, one ProbePresence every Presence, one
// seatload.Inflight per (layer, role) — because the table asks several
// questions per decision and a spread makes many decisions per tick. A
// snapshot never loads a model: seatload.Inflight stops at /running for a
// cold seat, and windows come from config.
type Snapshot struct {
	cfg config.Config
	ttl time.Duration

	// injectable for tests; production wiring in NewSnapshot
	now          func() time.Time
	readGPU      func(ctx context.Context) ([]gpuprobe.Device, error)
	readRAM      func() (float64, bool)
	readPresence func(mode string, idle time.Duration) Presence
	readSeat     func(ctx context.Context, endpoint, seat string) (seatload.Reading, error)

	// Fine-grained per-subsystem locks + singleflight latches so a slow 5s
	// nvidia-smi exec or 4s HTTP seat probe never blocks unrelated RAM,
	// presence, or sibling-seat readers.
	gpuMu     sync.Mutex
	gpuFlight chan struct{}
	gpuAt     time.Time
	gpu       []gpuprobe.Device
	gpuOK     bool

	ramMu  sync.Mutex
	ramAt  time.Time
	ram    float64
	ramOK  bool

	presMu sync.Mutex
	presAt time.Time
	pres   Presence

	seatMu     sync.Mutex
	seats      map[string]seatMemo
	seatFlight map[string]chan struct{}
}

type seatMemo struct {
	at    time.Time
	state SeatState
}

var seatClient = &http.Client{Timeout: seatProbeTimeout, Transport: netguard.SafeTransport(nil)}

// NewSnapshot builds the local box's memoised readers over its config: the
// layers say which seats exist, Endpoint says where llama-swap answers for
// them (a layer seat is pinned to a local device, so it is never behind a
// seat_endpoints override), operator_presence/operator_idle_sec drive the
// presence probe. ttl ≤ 0 reads as DefaultSnapshotTTL.
func NewSnapshot(cfg config.Config, ttl time.Duration) *Snapshot {
	if ttl <= 0 {
		ttl = DefaultSnapshotTTL
	}
	return &Snapshot{
		cfg:          cfg,
		ttl:          ttl,
		now:          time.Now,
		readGPU:      gpuprobe.Read,
		readRAM:      gpuprobe.HostFreeRAMGiB,
		readPresence: ProbePresence,
		readSeat: func(ctx context.Context, endpoint, seat string) (seatload.Reading, error) {
			return seatload.Inflight(ctx, seatClient, endpoint, seat)
		},
		seats:      map[string]seatMemo{},
		seatFlight: map[string]chan struct{}{},
	}
}

// sharedSnapshots is the process-wide registry SharedSnapshot serves from:
// one Snapshot per placement identity, however many pipelines the process
// builds over the same box.
var (
	sharedMu        sync.Mutex
	sharedSnapshots = map[string]*Snapshot{}
)

// SharedSnapshot returns the process-wide Snapshot for cfg's placement
// identity — its endpoint, presence settings and layer seats — building it
// on first use with DefaultSnapshotTTL.
//
// WHY process-wide and not per pipeline: the in-loop offload builds a fresh
// Pipeline per contract (NewInLoopPipeline per agent_run on the MCP door,
// NewRecordlessOffload per node-side contract), so a memo owned by the
// pipeline gives every in-flight contract its own readers — 32 contracts on
// the pair seat would exec nvidia-smi and GET /running 32 times per window,
// the exact multiplicity DefaultSnapshotTTL exists to prevent. Keying on the
// placement identity rather than the endpoint alone keeps two configs that
// disagree on layers or presence (a test process, a hot-reloaded config)
// from reading through each other's memo.
func SharedSnapshot(cfg config.Config) *Snapshot {
	key := snapshotKey(cfg)
	sharedMu.Lock()
	defer sharedMu.Unlock()
	if s, ok := sharedSnapshots[key]; ok {
		return s
	}
	s := NewSnapshot(cfg, DefaultSnapshotTTL)
	sharedSnapshots[key] = s
	return s
}

// snapshotKey is the placement identity SharedSnapshot memoises on: every
// config field a Snapshot reads (Endpoint for the seat probe, presence mode
// and idle threshold for the presence probe, the layers for LayerSeat).
func snapshotKey(cfg config.Config) string {
	b, err := json.Marshal(struct {
		Endpoint string
		Presence string
		Idle     time.Duration
		Layers   []config.LayerSpec
	}{cfg.Endpoint, cfg.PresenceMode(), cfg.OperatorIdle(), cfg.Layers})
	if err != nil {
		// Layers are plain strings, ints and floats; this cannot fail. Fall
		// back to the endpoint so a shared memo still exists rather than none.
		return cfg.Endpoint
	}
	return string(b)
}

// LiveFromReadings builds a Live from readings a caller ALREADY holds, for
// the surface that must not read anything itself: a fleet node's health
// handler answers from its background VRAM snapshot and host sample, never
// from an exec or a seat probe inside the request. A nil reading stays a nil
// reader, so the guard that needed it refuses (fail closed) instead of being
// admitted on a number nobody read.
//
// Seat is deliberately absent: a cached health read knows which seats the
// roster ANSWERS for (published per seat as SeatRow.Served), not which are
// loaded, and claiming an unread seat is cold is how a delegator would tell
// itself there was nothing to evict.
func LiveFromReadings(devs []gpuprobe.Device, hostFreeGiB *float64, pres *Presence) Live {
	l := Live{}
	if len(devs) > 0 {
		l.DeviceFree = func(device string) (float64, bool) { return gpuprobe.FreeGiB(devs, device) }
		l.DeviceIndex = func(device string) (string, bool) { return gpuprobe.IndexOf(devs, device) }
		l.ScreenCards = func() []string { return gpuprobe.ScreenCardIndexes(devs) }
	}
	if hostFreeGiB != nil {
		free := *hostFreeGiB
		l.HostFree = func() (float64, bool) { return free, true }
	}
	if pres != nil {
		p := *pres
		l.Presence = func() Presence { return p }
	}
	return l
}

// LiveFromConfig is the one-liner every local caller uses: a fresh 2 s
// snapshot's readers. Callers that make many decisions per tick (the spread)
// keep one Snapshot and call Live() once instead.
func LiveFromConfig(cfg config.Config) Live {
	return NewSnapshot(cfg, DefaultSnapshotTTL).Live()
}

// Live exposes the snapshot as the table's reader contract. Verdict stays nil:
// a local box has no remote verdict to carry. CardsHeld is the local box's own reading of
// the machine-wide lease (the directory the load gate is armed at, the cards its seats are
// pinned to): the agent row's fallback when a lease holds the flagship's cards (plan P4).
func (s *Snapshot) Live() Live {
	return Live{
		Seat:         s.Seat,
		DeviceFree:   s.DeviceFree,
		DeviceIndex:  s.DeviceIndex,
		ScreenCards:  s.ScreenCards,
		WatcherAlive: func() (bool, string) { return displaystate.Alive(s.cfg, s.now()) },
		HostFree:     s.HostFree,
		Presence:     s.Presence,
		CardsHeld:    modelaffinity.CardsHeld,
	}
}

func (s *Snapshot) fresh(at time.Time) bool {
	return !at.IsZero() && s.now().Sub(at) <= s.ttl
}

// devices returns the memoised nvidia-smi reading; !ok on a failed probe.
// Runs nvidia-smi outside gpuMu with singleflight so concurrent callers share
// one exec and unrelated subsystems never stall.
func (s *Snapshot) devices() ([]gpuprobe.Device, bool) {
	for {
		s.gpuMu.Lock()
		if s.fresh(s.gpuAt) {
			devs, ok := s.gpu, s.gpuOK
			s.gpuMu.Unlock()
			return devs, ok
		}
		if ch := s.gpuFlight; ch != nil {
			s.gpuMu.Unlock()
			<-ch
			continue
		}
		ch := make(chan struct{})
		s.gpuFlight = ch
		s.gpuMu.Unlock()

		var devs []gpuprobe.Device
		var ok bool
		func() {
			defer func() {
				s.gpuMu.Lock()
				s.gpuAt = s.now()
				s.gpu, s.gpuOK = devs, ok
				s.gpuFlight = nil
				s.gpuMu.Unlock()
				close(ch)
			}()
			ctx, cancel := context.WithTimeout(context.Background(), gpuProbeTimeout)
			defer cancel()
			d, err := s.readGPU(ctx)
			devs, ok = d, err == nil && len(d) > 0
		}()
		return devs, ok
	}
}

// DeviceFree reads one card's free VRAM by index or UUID prefix from the
// memoised probe.
func (s *Snapshot) DeviceFree(device string) (float64, bool) {
	devs, ok := s.devices()
	if !ok {
		return 0, false
	}
	return gpuprobe.FreeGiB(devs, device)
}

// DeviceIndex resolves a UUID prefix (or echoes an index the probe knows) to
// the CUDA index nvidia-smi reports, from the same memoised probe. Ambiguous
// or absent = !ok, so the display-floor guard refuses rather than guessing
// which card the operator's UUID meant.
func (s *Snapshot) DeviceIndex(device string) (string, bool) {
	devs, ok := s.devices()
	if !ok {
		return "", false
	}
	return gpuprobe.IndexOf(devs, device)
}

// ScreenCards names the cards the memoised probe says drive the monitor
// (gpuprobe.ScreenCardIndexes); nil when the probe failed or cannot say.
func (s *Snapshot) ScreenCards() []string {
	devs, ok := s.devices()
	if !ok {
		return nil
	}
	return gpuprobe.ScreenCardIndexes(devs)
}

// HostFree reads free host RAM from the memoised reader.
func (s *Snapshot) HostFree() (float64, bool) {
	s.ramMu.Lock()
	defer s.ramMu.Unlock()
	if s.fresh(s.ramAt) {
		return s.ram, s.ramOK
	}
	s.ram, s.ramOK = s.readRAM()
	s.ramAt = s.now()
	return s.ram, s.ramOK
}

// Presence reads the operator-presence state for the config's mode and idle
// threshold, memoised.
func (s *Snapshot) Presence() Presence {
	s.presMu.Lock()
	defer s.presMu.Unlock()
	if s.fresh(s.presAt) {
		return s.pres
	}
	s.pres = s.readPresence(s.cfg.PresenceMode(), s.cfg.OperatorIdle())
	s.presAt = s.now()
	return s.pres
}

// Seat reads a (layer, role) seat's occupancy through llama-swap, memoised
// per seat with per-seat singleflight so probes run outside seatMu and one
// slow seat never stalls another. Known=false for an undeclared seat, the
// router role (its rungs are the cascade's, not one seat), a read error, or an
// ambiguous reading (the roster unreadable and /running holding entries this
// name cannot be matched against) — "could not tell" is never "idle".
func (s *Snapshot) Seat(layer, role string) SeatState {
	seat, ok := s.cfg.LayerSeat(layer, role)
	if !ok || seat.Model == "" {
		return SeatState{}
	}
	key := layer + "/" + role
	for {
		s.seatMu.Lock()
		if m, hit := s.seats[key]; hit && s.fresh(m.at) {
			s.seatMu.Unlock()
			return m.state
		}
		if ch := s.seatFlight[key]; ch != nil {
			s.seatMu.Unlock()
			<-ch
			continue
		}
		ch := make(chan struct{})
		if s.seatFlight == nil {
			s.seatFlight = map[string]chan struct{}{}
		}
		s.seatFlight[key] = ch
		s.seatMu.Unlock()

		var st SeatState
		func() {
			defer func() {
				s.seatMu.Lock()
				if s.seats == nil {
					s.seats = map[string]seatMemo{}
				}
				s.seats[key] = seatMemo{at: s.now(), state: st}
				delete(s.seatFlight, key)
				s.seatMu.Unlock()
				close(ch)
			}()
			ctx, cancel := context.WithTimeout(context.Background(), seatProbeTimeout)
			defer cancel()
			rd, err := s.readSeat(ctx, s.cfg.Endpoint, seat.Model)
			if err == nil && !rd.Ambiguous {
				st = SeatState{Known: true, Loaded: rd.Loaded, Inflight: rd.Inflight}
				if !rd.Loaded {
					st.Inflight = 0
				}
			}
		}()
		return st
	}
}

func lower(s string) string {
	b := []byte(s)
	for i, c := range b {
		if c >= 'A' && c <= 'Z' {
			b[i] = c + 'a' - 'A'
		}
	}
	return string(b)
}

func hasPrefixFold(s, lowerPrefix string) bool {
	return len(s) >= len(lowerPrefix) && lower(s[:len(lowerPrefix)]) == lowerPrefix
}
