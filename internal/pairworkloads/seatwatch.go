package pairworkloads

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/dmmdea/offload-harness/internal/config"
	"github.com/dmmdea/offload-harness/internal/netguard"
	"github.com/dmmdea/offload-harness/internal/seatinflight"
	"github.com/dmmdea/offload-harness/internal/seatload"
	"github.com/dmmdea/offload-harness/internal/swapclient"
)

// Seat activity (0.133.0): traffic that reaches this box's vLLM seats WITHOUT
// the harness — a curl soak, opencode's own chat model, codex pointed at
// llama-swap — shows in PAIR's Jobs list as one card per busy stretch of a seat.
//
// The harness's own requests already have cards (delegations, tool calls), so
// the watcher counts only what the seat serves BEYOND them: the seat's live
// request count (vLLM's num_requests_running + num_requests_waiting) minus the
// harness requests in flight on it (internal/seatinflight, written by every
// on-box admission and by the fleet chat lane). A harness job is never shown
// twice.
//
// vLLM seats only: their /metrics count is exact, and the llama.cpp seats on
// these boxes are the cascade rungs and the mem0 embedder, whose direct callers
// would turn the Jobs list into noise.
//
// The seat's /metrics is read at the seat's OWN address — the `proxy` that
// llama-swap's /running reports for the model it lists as ready — and never
// through llama-swap's /upstream/<model>/… passthrough. llama-swap counts every
// /upstream request as activity, so a 2-second poll through it reset the
// seat's idle timer forever and the seat never reached its ttl unload. The
// address is taken from /running, not from a port in config: two vLLM seats
// can share one port, and only the one /running lists owns it right now.

const (
	// seatPollInterval is how often the seats are read. Two polls in a row
	// open or close a card (seatDebounce), so a stretch shows within ~4 s.
	seatPollInterval = 2 * time.Second
	// seatDebounce is the number of consecutive polls that must agree before
	// a card opens or closes. The seat count and the marker register are two
	// reads; a harness request that ends between them reads as direct for one
	// poll, and a one-poll blip must never become a card.
	seatDebounce = 2
	// seatUnreadableLimit closes an open card as failed when the seat's
	// metrics stay unreadable this many polls in a row (~1 min): the seat died
	// under its callers without llama-swap noticing yet.
	seatUnreadableLimit = 30
	seatHTTPTimeout     = 2 * time.Second
	seatRosterTTL       = 10 * time.Minute
	// SeatRequester is the requesterId a seat-activity card carries.
	SeatRequester = "llama-swap/direct"
)

// SeatWatchConfig is the emitter configuration for the seat watcher: the same
// ingress, enabled by its own key (pair_seat_activity_enabled). It is separate
// from pair_workloads_enabled on purpose — that key belongs on delegator boxes,
// while seat activity belongs on every box that SERVES a vLLM seat.
func SeatWatchConfig(cfg config.Config) Config {
	c := FromConfig(cfg)
	c.Enabled = cfg.PairSeatActivityEnabled
	return c
}

// seatEpisode is one open card: a stretch during which the seat served
// direct traffic.
type seatEpisode struct {
	id         string
	startedAt  int64 // ms
	lastBusyAt int64 // ms
	idle       int   // consecutive polls with no direct traffic
	unreadable int   // consecutive polls with the metrics unreadable
	blind      int   // consecutive polls with the harness's own load on the seat unresolvable
}

// seatState is what the watcher remembers per seat between polls.
type seatState struct {
	busyStreak int
	firstBusy  int64 // ms, the first poll of the current busy streak
	open       *seatEpisode
}

// SeatWatcher polls this box's vLLM seats and reports direct traffic to PAIR.
type SeatWatcher struct {
	em        *Emitter
	swapBase  string
	vllmSeats []string
	interval  time.Duration
	client    *http.Client

	// Seams (tests): the harness's own in-flight requests per lower-cased
	// request model name, the llama-swap roster, and the clock.
	harness     func() map[string]int
	fetchRoster func(ctx context.Context, endpoint string, timeout time.Duration) (swapclient.Roster, error)
	now         func() time.Time

	mu       sync.Mutex
	swapDown int                   // consecutive polls llama-swap's own /running was unreadable
	seats    map[string]*seatState // canonical seat id -> state
	roster   swapclient.Roster
	rosterOK bool
	rosterAt time.Time
}

// NewSeatWatcher builds a watcher over the llama-swap cfg.Endpoint names.
// Both vLLM and Strata seats expose vllm:num_requests_running / waiting on
// their /metrics endpoint (Strata when Accept asks for text/plain or OpenMetrics).
func NewSeatWatcher(em *Emitter, cfg config.Config) *SeatWatcher {
	return &SeatWatcher{
		em:          em,
		swapBase:    swapclient.BaseURL(cfg.Endpoint),
		vllmSeats:   watchedSeats(cfg),
		interval:    seatPollInterval,
		client:      &http.Client{Timeout: seatHTTPTimeout, Transport: netguard.SafeTransport(nil)},
		harness:     seatinflight.CountLive,
		fetchRoster: swapclient.FetchRoster,
		now:         time.Now,
		seats:       map[string]*seatState{},
	}
}

// watchedSeats returns the deduplicated union of cfg.VLLMSeats and cfg.StrataSeats.
func watchedSeats(cfg config.Config) []string {
	out := make([]string, 0, len(cfg.VLLMSeats)+len(cfg.StrataSeats))
	seen := make(map[string]bool, len(cfg.VLLMSeats)+len(cfg.StrataSeats))
	for _, list := range [][]string{cfg.VLLMSeats, cfg.StrataSeats} {
		for _, s := range list {
			s = strings.TrimSpace(s)
			k := strings.ToLower(s)
			if k == "" || seen[k] {
				continue
			}
			seen[k] = true
			out = append(out, s)
		}
	}
	return out
}

// Run polls until ctx ends, then closes every open card and waits for the
// frames to leave. It returns at once when the emitter is disabled.
func (w *SeatWatcher) Run(ctx context.Context) {
	if !w.em.Enabled() || len(w.vllmSeats) == 0 {
		return
	}
	t := time.NewTicker(w.interval)
	defer t.Stop()
	for {
		w.Poll(ctx)
		select {
		case <-ctx.Done():
			w.closeAll()
			w.em.Wait()
			return
		case <-t.C:
		}
	}
}

// Poll reads the seats once and emits whatever changed.
func (w *SeatWatcher) Poll(ctx context.Context) {
	running, err := w.readRunning(ctx)
	if err != nil {
		// llama-swap itself unreadable: nothing is known about any seat, so nothing changes, for a while. Not
		// for ever (C04, 2026-10-09): llama-swap owns the seat processes, so a llama-swap that never answers
		// again (it crashed, or was replaced, and took the seat with it) left a card "running" until a fleet
		// restart swept it. After the limit the open cards close like those of a seat whose metrics are
		// unreadable, and exactly once: the cards are gone, so later silent polls have nothing to close.
		w.mu.Lock()
		defer w.mu.Unlock()
		w.swapDown++
		if w.swapDown >= seatUnreadableLimit {
			now := w.now().UnixMilli()
			for seat, st := range w.seats {
				if st.open != nil {
					w.finish(seat, st, "failed", "llama-swap stopped answering while this seat served direct traffic", now)
				}
			}
		}
		return
	}
	harness, harnessKnown := w.harnessBySeat(ctx)
	// Read per-seat metrics OUTSIDE w.mu so a slow seat HTTP probe never blocks
	// concurrent callers (closeAll, status) behind the state lock.
	type loadSample struct {
		total int
		ok    bool
	}
	loads := make([]loadSample, len(running))
	if harnessKnown {
		for i, rs := range running {
			total, ok := w.readLoad(ctx, rs.proxy)
			loads[i] = loadSample{total: total, ok: ok}
		}
	}
	now := w.now().UnixMilli()

	w.mu.Lock()
	defer w.mu.Unlock()
	w.swapDown = 0
	seen := map[string]bool{}
	for i, rs := range running {
		seat := rs.model
		seen[seat] = true
		st := w.seats[seat]
		if st == nil {
			st = &seatState{}
			w.seats[seat] = st
		}
		if !harnessKnown {
			// The harness's own load on this seat cannot be resolved (the
			// roster is unreadable and a marker names an alias). Subtracting
			// what we have would report a harness request as direct traffic —
			// the one thing this watcher must never do — so the seat is left
			// exactly as it was: no card opens, and an open one neither closes
			// nor fails while the answer is unknown, for a while. A stretch that stays unresolvable past the
			// limit can no longer be followed, so it ends where it was last seen, completed as a shutdown
			// completes it (C04): a card left open for as long as the harness's marker names something the
			// roster does not know would otherwise stay "running" until a fleet restart swept it.
			if st.open != nil {
				st.open.blind++
				if st.open.blind >= seatUnreadableLimit {
					w.finish(seat, st, "completed", "", st.open.lastBusyAt)
				}
			}
			continue
		}
		if st.open != nil {
			st.open.blind = 0
		}
		total, ok := loads[i].total, loads[i].ok
		if !ok {
			st.busyStreak = 0
			if st.open != nil {
				st.open.unreadable++
				if st.open.unreadable >= seatUnreadableLimit {
					w.finish(seat, st, "failed", "seat metrics unreachable for a minute", now)
				}
			}
			continue
		}
		direct := total - harness[strings.ToLower(seat)]
		if direct > 0 {
			if st.busyStreak == 0 {
				st.firstBusy = now
			}
			st.busyStreak++
			if st.open == nil && st.busyStreak >= seatDebounce {
				st.open = &seatEpisode{id: fmt.Sprintf("seat-%s-%d", seat, st.firstBusy), startedAt: st.firstBusy, lastBusyAt: now}
				w.emit(seat, st.open, "running", "", 0)
			} else if st.open != nil {
				st.open.lastBusyAt, st.open.idle, st.open.unreadable = now, 0, 0
			}
			continue
		}
		st.busyStreak = 0
		if st.open != nil {
			st.open.unreadable = 0
			st.open.idle++
			if st.open.idle >= seatDebounce {
				w.finish(seat, st, "completed", "", st.open.lastBusyAt)
			}
		}
	}
	// A seat that left the running list with a card open stopped serving its
	// callers: llama-swap only unloads an idle seat (ttl), so this is an exit.
	for seat, st := range w.seats {
		if seen[seat] {
			continue
		}
		if st.open != nil {
			w.finish(seat, st, "failed", "seat exited while serving direct traffic", now)
		}
		delete(w.seats, seat)
	}
}

// finish emits the terminal frame of the seat's open card and forgets it.
// Caller holds mu.
func (w *SeatWatcher) finish(seat string, st *seatState, state, reason string, at int64) {
	w.emit(seat, st.open, state, reason, at)
	st.open = nil
	st.busyStreak = 0
}

// closeAll completes every open card at its last busy poll (shutdown).
func (w *SeatWatcher) closeAll() {
	w.mu.Lock()
	defer w.mu.Unlock()
	for seat, st := range w.seats {
		if st.open != nil {
			w.finish(seat, st, "completed", "", st.open.lastBusyAt)
		}
	}
}

func (w *SeatWatcher) emit(seat string, ep *seatEpisode, state, reason string, completedAt int64) {
	w.em.Emit(Event{
		JobID:       ep.id,
		Model:       seat,
		Engine:      "vllm",
		State:       state,
		Error:       reason,
		Requester:   SeatRequester,
		CreatedAt:   ep.startedAt,
		StartedAt:   ep.startedAt,
		CompletedAt: completedAt,
	})
}

// runningSeat is one declared vLLM seat llama-swap reports ready: its canonical
// id and the address llama-swap forwards it to (its config `proxy:`).
type runningSeat struct {
	model string
	proxy string
}

// readRunning lists the declared vLLM seats llama-swap reports ready, each with
// the proxy address /running reports for it.
func (w *SeatWatcher) readRunning(ctx context.Context) ([]runningSeat, error) {
	body, err := w.get(ctx, w.swapBase+"/running")
	if err != nil {
		return nil, err
	}
	var doc struct {
		Running []struct {
			Model string `json:"model"`
			State string `json:"state"`
			Proxy string `json:"proxy"`
		} `json:"running"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil, fmt.Errorf("pairworkloads: /running: %w", err)
	}
	var out []runningSeat
	for _, m := range doc.Running {
		if m.State == "ready" && declaresVLLM(w.vllmSeats, m.Model) {
			out = append(out, runningSeat{model: m.Model, proxy: m.Proxy})
		}
	}
	return out, nil
}

// prometheusAccept requests Prometheus text exposition on GET /metrics so
// dual-format engines like Strata emit vLLM-compatible gauges instead of JSON.
const prometheusAccept = "text/plain; version=0.0.4; charset=utf-8, application/openmetrics-text; version=1.0.0; q=0.5, */*; q=0.1"

// readLoad is the seat's live request count: running plus waiting, read at
// the seat's own address (proxy, from /running) — never via /upstream, which
// would reset the seat's idle unload timer on every poll. ok is false when the
// address is unknown, or the metrics cannot be read or carry neither gauge.
func (w *SeatWatcher) readLoad(ctx context.Context, proxy string) (int, bool) {
	seatBase, err := seatload.SeatURL(w.swapBase, proxy)
	if err != nil {
		return 0, false
	}
	body, err := w.get(ctx, seatBase+"/metrics", prometheusAccept)
	if err != nil {
		return 0, false
	}
	return parseVLLMLoad(body)
}

// parseVLLMLoad sums vllm:num_requests_running and vllm:num_requests_waiting
// across every engine label set. The _by_reason breakdown of waiting is a
// different metric and is not added again.
func parseVLLMLoad(body []byte) (int, bool) {
	total, found := 0.0, false
	sc := bufio.NewScanner(strings.NewReader(string(body)))
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	for sc.Scan() {
		line := sc.Text()
		if strings.HasPrefix(line, "#") {
			continue
		}
		name := line
		if i := strings.IndexAny(line, "{ "); i >= 0 {
			name = line[:i]
		}
		if name != "vllm:num_requests_running" && name != "vllm:num_requests_waiting" {
			continue
		}
		fields := strings.Fields(line[strings.LastIndex(line, "}")+1:])
		if len(fields) == 0 {
			continue
		}
		v, err := strconv.ParseFloat(fields[0], 64)
		if err != nil {
			continue
		}
		total += v
		found = true
	}
	return int(total + 0.5), found
}

// harnessBySeat folds the harness's in-flight markers onto canonical seat ids
// (lower-cased): a marker carries the name the request used, which is usually
// an ALIAS (`agent-pool` for `qwen3.8-27b-vllm-3card`), while /running names
// the canonical id.
//
// known is false when a marker cannot be resolved to a seat — no roster, or a
// roster that does not know the name. The caller then reports nothing for that
// poll rather than subtracting a count it knows is short: an unresolved alias
// subtracts zero, which is exactly how a harness request becomes a "direct"
// card. The roster fetch is most likely to time out when the seat is hammered,
// which is the very situation this watcher was built for.
func (w *SeatWatcher) harnessBySeat(ctx context.Context) (counts map[string]int, known bool) {
	raw := w.harness()
	if len(raw) == 0 {
		return raw, true
	}
	roster, ok := w.rosterFor(ctx)
	if !ok {
		return nil, false
	}
	out := make(map[string]int, len(raw))
	for name, n := range raw {
		key := name
		if c, hit := roster.Canonical(name); hit && c != "" {
			key = strings.ToLower(c)
		} else if !declaresVLLM(w.vllmSeats, name) {
			// Neither an alias the roster knows nor a declared seat id: the
			// marker cannot be attributed, so nothing may be reported.
			return nil, false
		}
		out[key] += n
	}
	return out, true
}

func (w *SeatWatcher) rosterFor(ctx context.Context) (swapclient.Roster, bool) {
	w.mu.Lock()
	if w.rosterOK && w.now().Sub(w.rosterAt) < seatRosterTTL {
		r := w.roster
		w.mu.Unlock()
		return r, true
	}
	w.mu.Unlock()
	if w.fetchRoster == nil {
		return w.lastRoster()
	}
	r, err := w.fetchRoster(ctx, w.swapBase, seatHTTPTimeout)
	if err != nil {
		// A failed REFRESH is not a reason to forget what the roster said: a
		// seat's aliases do not change while llama-swap is merely busy, and
		// dropping them would blind the subtraction above exactly when the
		// seat is loaded. Only a box that has never answered has no roster.
		return w.lastRoster()
	}
	w.mu.Lock()
	w.roster, w.rosterOK, w.rosterAt = r, true, w.now()
	w.mu.Unlock()
	return r, true
}

// lastRoster is the newest roster this watcher ever read, however old.
func (w *SeatWatcher) lastRoster() (swapclient.Roster, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.roster, w.rosterOK
}

func (w *SeatWatcher) get(ctx context.Context, u string, accept ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, seatHTTPTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	if len(accept) > 0 && accept[0] != "" {
		req.Header.Set("Accept", accept[0])
	}
	resp, err := w.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("pairworkloads: %s answered %d", u, resp.StatusCode)
	}
	return io.ReadAll(io.LimitReader(resp.Body, 4<<20))
}

// LogSeatWatch prints the one startup line fleet-serve shows when it is on.
func LogSeatWatch(cfg config.Config) {
	log.Printf("fleet-serve: PAIR seat activity on (seats %v behind %s; direct traffic only — the harness's own requests are subtracted)", watchedSeats(cfg), swapclient.BaseURL(cfg.Endpoint))
}
