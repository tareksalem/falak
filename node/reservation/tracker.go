// Package reservation implements a local, per-node reservation tracker that
// makes gravity scoring reservation-aware.
//
// # The problem it solves
//
// Gravity is SELF-scored: each node scores only itself, and the node whose
// gravity yields the lowest election wait wins. The metrics Provider builds
// that self-view from MEASURED load (gopsutil + the runtime's observed
// CPU/mem). Measured load is reservation-blind: a replica this node has just
// WON but not yet STARTED contributes ZERO to advertised load until the
// container is up and the runtime's measured CPU/mem catches up seconds
// later. During a rapid multi-deploy that lag is a real bug — several distinct
// single-replica capsules herd onto ONE node because its advertised headroom
// never drops as it accumulates winnings inside the burst window, so it keeps
// winning.
//
// The Tracker closes that gap locally: it records the resource REQUESTS of
// every replica this node wins, and the metrics Provider subtracts the
// aggregate from advertised free headroom at the gravity read seam. No
// cross-node coordination is needed — making a node's own advertised headroom
// reflect its pending winnings is sufficient and architecturally consistent
// with self-scored gravity.
//
// # Double-counting is the central correctness risk
//
// A reservation debits headroom on top of measured load. The moment the
// container is Running, measured load begins to reflect it — so the
// reservation MUST be dropped then, or the same load is debited twice. The
// lifecycle is therefore:
//
//   - RESERVE on ElectionWon (this node won a replica; container not yet
//     started, measured load does not reflect it).
//   - RELEASE on CapsuleRunning (measured load now reflects it — stop
//     debiting), and on every terminal outcome that means the replica will
//     never run here: CapsuleExecutionFailed, ElectionLost, ElectionYielded
//     (O14c un-win), CapsuleWithdrawn (delete/withdrawal).
//   - TTL BACKSTOP: each reservation self-expires after a configurable window
//     (default DefaultTTL) so a lost release event can never leak a phantom
//     reservation forever. Expiry is evaluated lazily on every read AND by a
//     periodic sweep, both against the injectable clock.
//
// # Scope
//
// Reservations are node-global (physical CPU/mem are shared across clusters,
// exactly like the measured metrics the Provider reads). Keying is
// (capsuleID, replicaID); because self-anti-affinity keeps at most one replica
// of a capsule on a node, a capsule-grained release (CapsuleRunning carries
// only the capsule id) unambiguously drops that node's single reservation for
// the capsule.
//
// The Tracker is event-driven (it only ever subscribes to the node event bus;
// it never calls across module boundaries) and safe for concurrent use.
package reservation

import (
	"context"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/tareksalem/falak/node/internal/events"
)

const (
	// DefaultTTL is how long a reservation survives without an explicit
	// release before the backstop drops it. It must comfortably exceed the
	// worst-case win→Running latency (election tiebreak + reconcile window +
	// image pull + container start), so a genuinely pending replica is never
	// evicted early, while a lost release event cannot leak forever. 45s is a
	// few times the election/start window.
	DefaultTTL = 45 * time.Second

	// DefaultSweepInterval is how often the background sweep drops expired
	// reservations to bound memory when nothing reads the tracker. Reads
	// (Reserved) already lazy-expire, so this is purely a memory backstop.
	DefaultSweepInterval = 30 * time.Second
)

// Clock supplies the current time. Production uses the wall clock; tests
// inject a controllable fake so TTL expiry is deterministic (no time.Sleep).
type Clock interface {
	Now() time.Time
}

type realClock struct{}

func (realClock) Now() time.Time { return time.Now() }

// CapsuleResourceLookup resolves a capsule's resource REQUESTS (the guaranteed
// reservation fields the gravity calculator scores against) from its id. The
// win events carry only ids, so the Tracker resolves the numbers through this
// narrow read interface — keeping the reservation package free of the capsule
// package and of any import cycle.
type CapsuleResourceLookup interface {
	// ResourcesFor returns the requested CPU cores and memory (MB) for the
	// capsule, and ok=false when the capsule is unknown locally (in which
	// case no reservation is recorded — we never reserve resources we can't
	// quantify).
	ResourcesFor(clusterPath, capsuleID string) (cpuCores int32, memoryMB int64, ok bool)
}

// noResources is the zero CapsuleResourceLookup used when none is wired. It
// reports every capsule as unknown, so the Tracker records nothing — safe for
// bootstrap and tests that only exercise release/TTL paths.
type noResources struct{}

func (noResources) ResourcesFor(string, string) (int32, int64, bool) { return 0, 0, false }

// reservation is one pending win: resources committed to a replica this node
// won but has not yet observed Running.
type reservation struct {
	capsuleID   string
	replicaID   string
	clusterPath string
	cpuCores    int32
	memoryMB    int64
	expiresAt   time.Time
}

// Tracker records this node's pending winnings and exposes the aggregate to
// the metrics Provider's gravity read path. See the package doc for the
// reserve/release/TTL contract.
type Tracker struct {
	mu    sync.Mutex
	items map[string]reservation // key = capsuleID + "\x00" + replicaID

	ttl        time.Duration
	sweepEvery time.Duration
	clock      Clock

	lookup CapsuleResourceLookup
	bus    events.Bus
	logger *zap.Logger
	nodeID string

	ctx     context.Context
	cancel  context.CancelFunc
	wg      sync.WaitGroup
	started bool

	// onProcessed, when set, is invoked after each bus event is applied.
	// Test-only hook (unexported) so bus-delivery tests synchronise without
	// sleeping. nil in production.
	onProcessed func()
}

// TrackerOption configures a Tracker.
type TrackerOption func(*Tracker)

// WithTTL overrides the reservation TTL backstop. Non-positive values are
// ignored (the default is kept).
func WithTTL(d time.Duration) TrackerOption {
	return func(t *Tracker) {
		if d > 0 {
			t.ttl = d
		}
	}
}

// WithSweepInterval overrides how often the background sweep runs. Non-positive
// values are ignored.
func WithSweepInterval(d time.Duration) TrackerOption {
	return func(t *Tracker) {
		if d > 0 {
			t.sweepEvery = d
		}
	}
}

// WithClock injects a clock (defaults to the wall clock).
func WithClock(c Clock) TrackerOption {
	return func(t *Tracker) {
		if c != nil {
			t.clock = c
		}
	}
}

// WithLogger sets the logger.
func WithLogger(l *zap.Logger) TrackerOption {
	return func(t *Tracker) {
		if l != nil {
			t.logger = l
		}
	}
}

// WithCapsuleResourceLookup wires the resolver used to quantify a won
// capsule's requested resources. Without it the Tracker reserves nothing.
func WithCapsuleResourceLookup(l CapsuleResourceLookup) TrackerOption {
	return func(t *Tracker) {
		if l != nil {
			t.lookup = l
		}
	}
}

// withOnProcessed is a test-only hook invoked after each bus event is applied.
func withOnProcessed(fn func()) TrackerOption {
	return func(t *Tracker) {
		t.onProcessed = fn
	}
}

// NewTracker constructs a reservation Tracker for nodeID that subscribes on
// the given event bus. Resource resolution defaults to the no-op lookup until
// WithCapsuleResourceLookup is supplied.
func NewTracker(nodeID string, bus events.Bus, opts ...TrackerOption) *Tracker {
	t := &Tracker{
		items:      make(map[string]reservation),
		ttl:        DefaultTTL,
		sweepEvery: DefaultSweepInterval,
		clock:      realClock{},
		lookup:     noResources{},
		bus:        bus,
		logger:     zap.NewNop(),
		nodeID:     nodeID,
	}
	for _, opt := range opts {
		opt(t)
	}
	return t
}

// resKey builds the (capsuleID, replicaID) map key. The NUL separator cannot
// appear in either id, so distinct pairs never collide.
func resKey(capsuleID, replicaID string) string {
	return capsuleID + "\x00" + replicaID
}

// Start subscribes to the lifecycle events and launches the consume loop.
// Idempotent.
func (t *Tracker) Start(parent context.Context) {
	t.mu.Lock()
	if t.started {
		t.mu.Unlock()
		return
	}
	t.started = true
	t.ctx, t.cancel = context.WithCancel(parent)
	t.mu.Unlock()

	// Subscribe synchronously BEFORE launching the consume goroutine so the
	// subscriptions are live by the time Start returns — otherwise the
	// caller's first Publish can race the subscribe and drop an early win.
	wonCh := t.bus.Subscribe(events.TypeElectionWon)
	runningCh := t.bus.Subscribe(events.TypeCapsuleRunning)
	failedCh := t.bus.Subscribe(events.TypeCapsuleFailed)
	lostCh := t.bus.Subscribe(events.TypeElectionLost)
	yieldedCh := t.bus.Subscribe(events.TypeElectionYielded)
	withdrawnCh := t.bus.Subscribe(events.TypeCapsuleWithdrawn)

	t.wg.Add(1)
	go t.loop(wonCh, runningCh, failedCh, lostCh, yieldedCh, withdrawnCh)
	t.logger.Info("reservation tracker started",
		zap.String("node", t.nodeID),
		zap.Duration("ttl", t.ttl))
}

// Stop cancels the consume loop and waits for it to exit. Safe to call
// multiple times.
func (t *Tracker) Stop() {
	t.mu.Lock()
	if !t.started {
		t.mu.Unlock()
		return
	}
	t.started = false
	cancel := t.cancel
	t.cancel = nil
	t.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	t.wg.Wait()
	t.logger.Info("reservation tracker stopped", zap.String("node", t.nodeID))
}

// loop consumes lifecycle events and sweeps expired reservations until the
// context is cancelled. Subscriptions are created in Start (before the
// goroutine launches) so no early win is missed.
func (t *Tracker) loop(wonCh, runningCh, failedCh, lostCh, yieldedCh, withdrawnCh <-chan events.Event) {
	defer t.wg.Done()

	defer t.bus.Unsubscribe(events.TypeElectionWon, wonCh)
	defer t.bus.Unsubscribe(events.TypeCapsuleRunning, runningCh)
	defer t.bus.Unsubscribe(events.TypeCapsuleFailed, failedCh)
	defer t.bus.Unsubscribe(events.TypeElectionLost, lostCh)
	defer t.bus.Unsubscribe(events.TypeElectionYielded, yieldedCh)
	defer t.bus.Unsubscribe(events.TypeCapsuleWithdrawn, withdrawnCh)

	ticker := time.NewTicker(t.sweepEvery)
	defer ticker.Stop()

	for {
		select {
		case <-t.ctx.Done():
			return

		case <-ticker.C:
			t.sweep()

		case ev, ok := <-wonCh:
			if !ok {
				return
			}
			if won, ok := ev.(events.ElectionWon); ok {
				t.reserve(won.CapsuleID, won.ReplicaID, won.ClusterPath)
			}
			t.signalProcessed()

		case ev, ok := <-runningCh:
			if !ok {
				return
			}
			if run, ok := ev.(events.CapsuleRunning); ok {
				// CapsuleRunning carries only the capsule id. Measured load
				// now reflects the container, so drop this node's reservation
				// for the capsule to avoid double-counting.
				t.releaseCapsule(run.CapsuleID, "running")
			}
			t.signalProcessed()

		case ev, ok := <-failedCh:
			if !ok {
				return
			}
			if f, ok := ev.(events.CapsuleExecutionFailed); ok {
				t.releaseCapsule(f.CapsuleID, "execution_failed")
			}
			t.signalProcessed()

		case ev, ok := <-lostCh:
			if !ok {
				return
			}
			if lost, ok := ev.(events.ElectionLost); ok {
				t.releaseReplica(lost.CapsuleID, lost.ReplicaID, "election_lost")
			}
			t.signalProcessed()

		case ev, ok := <-yieldedCh:
			if !ok {
				return
			}
			if y, ok := ev.(events.ElectionYielded); ok {
				t.releaseReplica(y.CapsuleID, y.ReplicaID, "election_yielded")
			}
			t.signalProcessed()

		case ev, ok := <-withdrawnCh:
			if !ok {
				return
			}
			if w, ok := ev.(events.CapsuleWithdrawn); ok {
				t.releaseCapsule(w.CapsuleID, "withdrawn")
			}
			t.signalProcessed()
		}
	}
}

func (t *Tracker) signalProcessed() {
	if t.onProcessed != nil {
		t.onProcessed()
	}
}

// reserve records a pending win. Resources are resolved via the lookup; an
// unknown capsule records nothing (we never reserve resources we can't
// quantify). Re-winning the same (capsule, replica) simply refreshes the entry
// and its TTL, which is the intended behaviour for a re-fired election.
func (t *Tracker) reserve(capsuleID, replicaID, clusterPath string) {
	cpu, mem, ok := t.lookup.ResourcesFor(clusterPath, capsuleID)
	if !ok {
		t.logger.Debug("reservation skipped: capsule resources unknown",
			zap.String("node", t.nodeID),
			zap.String("capsule", capsuleID),
			zap.String("replica", replicaID))
		return
	}
	if cpu <= 0 && mem <= 0 {
		t.logger.Debug("reservation skipped: capsule requests no resources",
			zap.String("node", t.nodeID),
			zap.String("capsule", capsuleID),
			zap.String("replica", replicaID))
		return
	}

	now := t.clock.Now()
	t.mu.Lock()
	t.items[resKey(capsuleID, replicaID)] = reservation{
		capsuleID:   capsuleID,
		replicaID:   replicaID,
		clusterPath: clusterPath,
		cpuCores:    cpu,
		memoryMB:    mem,
		expiresAt:   now.Add(t.ttl),
	}
	t.mu.Unlock()

	t.logger.Debug("reservation added",
		zap.String("node", t.nodeID),
		zap.String("capsule", capsuleID),
		zap.String("replica", replicaID),
		zap.Int32("cpu_cores", cpu),
		zap.Int64("memory_mb", mem))
}

// releaseReplica drops the reservation for an exact (capsule, replica) pair.
// A no-op when none is held (e.g. an ElectionLost for a capsule this node
// never won).
func (t *Tracker) releaseReplica(capsuleID, replicaID, reason string) {
	key := resKey(capsuleID, replicaID)
	t.mu.Lock()
	_, existed := t.items[key]
	delete(t.items, key)
	t.mu.Unlock()
	if existed {
		t.logger.Debug("reservation released",
			zap.String("node", t.nodeID),
			zap.String("capsule", capsuleID),
			zap.String("replica", replicaID),
			zap.String("reason", reason))
	}
}

// releaseCapsule drops every reservation for a capsule id (used by the
// capsule-grained release signals that carry no replica id). Self-anti-affinity
// keeps at most one such reservation per node, so this is unambiguous.
func (t *Tracker) releaseCapsule(capsuleID, reason string) {
	t.mu.Lock()
	n := 0
	for k, r := range t.items {
		if r.capsuleID == capsuleID {
			delete(t.items, k)
			n++
		}
	}
	t.mu.Unlock()
	if n > 0 {
		t.logger.Debug("reservation(s) released",
			zap.String("node", t.nodeID),
			zap.String("capsule", capsuleID),
			zap.Int("count", n),
			zap.String("reason", reason))
	}
}

// sweep drops expired reservations. Purely a memory backstop — reads already
// lazy-expire — so it logs at Debug only when it reclaims something.
func (t *Tracker) sweep() {
	now := t.clock.Now()
	t.mu.Lock()
	n := 0
	for k, r := range t.items {
		if !r.expiresAt.After(now) {
			delete(t.items, k)
			n++
		}
	}
	remaining := len(t.items)
	t.mu.Unlock()
	if n > 0 {
		t.logger.Debug("reservation TTL sweep reclaimed stale entries",
			zap.String("node", t.nodeID),
			zap.Int("expired", n),
			zap.Int("remaining", remaining))
	}
}

// Reserved returns the aggregate CPU cores and memory (MB) this node has
// committed to replicas it has won but not yet observed Running. It is the
// read seam the metrics Provider subtracts from advertised free headroom.
//
// Expired reservations are dropped lazily here (against the injected clock)
// so a read is always correct even if the background sweep has not run.
// Node-global by design: physical resources are shared across clusters, so the
// debit is not cluster-scoped — matching the node-global measured metrics the
// Provider reads.
func (t *Tracker) Reserved() (cpuCores int32, memoryMB int64) {
	now := t.clock.Now()
	t.mu.Lock()
	defer t.mu.Unlock()
	for k, r := range t.items {
		if !r.expiresAt.After(now) {
			delete(t.items, k)
			continue
		}
		cpuCores += r.cpuCores
		memoryMB += r.memoryMB
	}
	return cpuCores, memoryMB
}

// Len returns the number of live (non-expired) reservations. Primarily for
// tests and observability; it lazy-expires like Reserved.
func (t *Tracker) Len() int {
	now := t.clock.Now()
	t.mu.Lock()
	defer t.mu.Unlock()
	n := 0
	for k, r := range t.items {
		if !r.expiresAt.After(now) {
			delete(t.items, k)
			continue
		}
		n++
	}
	return n
}
