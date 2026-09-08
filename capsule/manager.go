package capsule

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"time"

	enums "github.com/tareksalem/falak/capsule/enums"
	"go.uber.org/zap"
)

// ErrNotFound is returned when a capsule lookup finds no match.
var ErrNotFound = errors.New("capsule not found")

// ErrCapsuleNameConflict is returned by Create when a capsule with the
// same name already exists in the same cluster. Falak enforces
// cluster-wide name uniqueness (locked decision #16 in
// service-networking.md): names must be unique within a cluster so
// Service backends, DNS lookups, and self-anti-affinity all agree on
// what "the capsule named X" means. Use errors.Is to detect it across
// wrapping layers — the API layer maps it to gRPC AlreadyExists.
var ErrCapsuleNameConflict = errors.New("capsule name already exists in cluster")

// ManagerEvent is emitted by the capsule manager on lifecycle actions.
//
// Meta carries optional contextual fields that some event types need but
// that don't fit on the Capsule snapshot itself. For example,
// EventCapsuleGroupReleased uses Meta["previous_group_id"] to expose the
// group ID a detached member used to belong to (the Capsule.Spec.GroupID
// has already been cleared at emit time). Meta is nil by default; only
// emitters that have side-band context populate it.
type ManagerEvent struct {
	Type      string
	CapsuleID CapsuleID
	Capsule   *Capsule
	Timestamp time.Time
	Meta      map[string]string
}

// Manager event types.
const (
	EventCapsuleCreated        = "capsule.created"
	EventCapsuleUpdated        = "capsule.updated"
	EventCapsuleDeleted        = "capsule.deleted"
	EventCapsuleReceived       = "capsule.received"
	EventCapsuleAnnounced      = "capsule.announced"
	EventCapsuleRunning        = "capsule.running"
	EventCapsuleStopping       = "capsule.stopping"
	EventCapsuleStopped        = "capsule.stopped"
	EventCapsuleStatusChanged  = "capsule.status_changed"
	EventCapsuleGroupReleased  = "capsule.group_released"

	// EventReplicaBindingSuperseded fires (O18) when the epoch-aware ingest
	// merge or the periodic reconcile backstop determines that a replica's
	// durable binding has been superseded by a strictly-better binding
	// naming a DIFFERENT node — the partition double-win case. The node
	// bridge translates it to events.ReplicaBindingSuperseded; the loser (the
	// node still running the container locally) stops it through the O2
	// ignore-set and re-points, while the winner no-ops. Meta carries the
	// winner's frozen tuple (see the MetaSuperseded* keys).
	EventReplicaBindingSuperseded = "capsule.replica_binding_superseded"
)

// ManagerEvent.Meta keys for EventReplicaBindingSuperseded. The winner's
// frozen binding key travels on the side-band Meta map because it is not a
// field of the Capsule snapshot; the node bridge reads these to build the
// events.ReplicaBindingSuperseded payload every node resolves independently.
const (
	MetaSupersededReplicaID    = "replica_id"
	MetaSupersededWinnerNodeID = "winner_node_id"
	MetaSupersededWinnerEpoch  = "winner_epoch"
	MetaSupersededWinnerScore  = "winner_score"
	MetaSupersededWinnerOffset = "winner_offset_micros"
)

// MetaPreviousGroupID is the ManagerEvent.Meta key carrying the previous
// group ID for EventCapsuleGroupReleased. It is set on the side-band path
// because by the time the event fires the capsule's own Spec.GroupID has
// been cleared as part of the non-cascade group delete contract.
const MetaPreviousGroupID = "previous_group_id"

// EventHandler is called when a manager event occurs.
type EventHandler func(event ManagerEvent)

// Manager handles capsule lifecycle: create, get, list, delete, and mesh coordination.
//
// Capsules belong to a cluster (identified by clusterID, e.g. "region/dc/cluster").
// A single Manager can hold capsules from multiple clusters — the cluster is
// supplied at Create time, not at construction time.
type Manager struct {
	mu        sync.RWMutex
	store     *Store
	handlerMu sync.RWMutex
	handler   EventHandler
	logger    *zap.Logger
	metrics   Metrics

	// lifecycles holds one state machine per capsule. The machine validates
	// every transition and drives status updates — no code should set
	// capsule.Status directly.
	lifecyclesMu sync.RWMutex
	lifecycles   map[CapsuleID]*Lifecycle
}

// ManagerOption configures a Manager.
type ManagerOption func(*Manager)

// WithManagerLogger sets the logger.
func WithManagerLogger(logger *zap.Logger) ManagerOption {
	return func(m *Manager) {
		m.logger = logger
	}
}

// WithManagerEventHandler sets the event handler.
func WithManagerEventHandler(h EventHandler) ManagerOption {
	return func(m *Manager) {
		m.handler = h
	}
}

// WithManagerStore sets the capsule store.
func WithManagerStore(s *Store) ManagerOption {
	return func(m *Manager) {
		m.store = s
	}
}

// WithManagerMetrics sets the metrics sink for observability. Defaults to NoopMetrics.
func WithManagerMetrics(m Metrics) ManagerOption {
	return func(mgr *Manager) {
		mgr.metrics = m
	}
}

// NewManager creates a new capsule manager.
func NewManager(opts ...ManagerOption) *Manager {
	mgr := &Manager{
		store:      NewStore(),
		handler:    func(ManagerEvent) {},
		logger:     zap.NewNop(),
		metrics:    NoopMetrics{},
		lifecycles: make(map[CapsuleID]*Lifecycle),
	}
	for _, opt := range opts {
		opt(mgr)
	}

	// Restore lifecycles for any capsules already in the store (e.g. after
	// reloading from SQLite on restart). The machine starts at the capsule's
	// persisted status.
	for _, c := range mgr.store.List() {
		mgr.lifecycles[c.ID] = mgr.newLifecycle(c.ID, c.Status)
	}

	return mgr
}

// newLifecycle constructs a Lifecycle wired to emit via the manager's event bus.
func (m *Manager) newLifecycle(id CapsuleID, initial enums.CapsuleStatus) *Lifecycle {
	return NewLifecycle(id,
		WithLifecycleLogger(m.logger.Named("lifecycle")),
		WithLifecycleInitialState(initial),
		WithLifecycleHandler(func(event LifecycleEvent) {
			m.onLifecycleTransition(event)
		}),
	)
}

// onLifecycleTransition reacts to state machine transitions: it persists the
// new status and emits a ManagerEvent so external subscribers stay in sync.
func (m *Manager) onLifecycleTransition(event LifecycleEvent) {
	c := m.store.Get(event.CapsuleID)
	if c == nil {
		return
	}

	m.mu.Lock()
	c.Status = event.To
	c.UpdatedAt = time.Now()
	// Hold the manager mutex across the store Update so the inner
	// UpdatedAt write does not race with concurrent Manager.Get
	// snapshot reads. The store has its own mutex; both together
	// serialise the field write against Get's read-side copy.
	updateErr := m.store.Update(c)
	m.mu.Unlock()

	if err := updateErr; err != nil {
		m.logger.Error("failed to persist lifecycle transition",
			zap.String("capsule_id", string(event.CapsuleID)),
			zap.String("cluster", c.ClusterID),
			zap.String("from", string(event.From)),
			zap.String("to", string(event.To)),
			zap.String("trigger", event.Trigger),
			zap.Error(err))
		return
	}

	m.logger.Debug("capsule lifecycle transitioned",
		zap.String("capsule_id", string(event.CapsuleID)),
		zap.String("cluster", c.ClusterID),
		zap.String("from", string(event.From)),
		zap.String("to", string(event.To)),
		zap.String("trigger", event.Trigger))

	m.metrics.IncStatusTransition(event.From, event.To, event.Trigger)
	m.emit(statusEventType(event.To), c)
}

// statusEventType maps a CapsuleStatus to the corresponding ManagerEvent type.
func statusEventType(status enums.CapsuleStatus) string {
	switch status {
	case enums.CapsuleStatusEnum.Announced():
		return EventCapsuleAnnounced
	case enums.CapsuleStatusEnum.Running():
		return EventCapsuleRunning
	case enums.CapsuleStatusEnum.Stopping():
		return EventCapsuleStopping
	case enums.CapsuleStatusEnum.Stopped():
		return EventCapsuleStopped
	default:
		return EventCapsuleStatusChanged
	}
}

// Create validates a spec, creates a capsule for the given cluster, stores it,
// and emits CapsuleCreated. The clusterID identifies which cluster this capsule
// belongs to (e.g. "us-east/dc1/prod"); a single Manager can hold capsules from
// many clusters.
func (m *Manager) Create(_ context.Context, clusterID string, spec CapsuleSpec) (*Capsule, error) {
	if clusterID == "" {
		return nil, fmt.Errorf("clusterID is required")
	}

	// Group capsules must be admitted via CreateGroup (task 10.6) so the
	// member materialization, GroupID linking, and per-kind status
	// transitions are all handled in one place. Standalone Create rejects
	// group kind explicitly rather than silently mishandling it.
	if spec.Kind == CapsuleKindEnum.Group() {
		return nil, errors.New("group capsules must be created via CreateGroup (task 10.6)")
	}

	// Apply defaults
	DefaultSpec(&spec)

	// Validate
	if err := ValidateSpec(&spec); err != nil {
		return nil, fmt.Errorf("invalid capsule spec: %w", err)
	}

	// Enforce cluster-wide name uniqueness BEFORE allocating an ID or
	// touching the store. Without this guard, two capsules with the
	// same name + cluster can coexist; both end up reachable by the
	// election self-anti-affinity check (which matches by name, not
	// ID), causing the second create to silently deadlock at the
	// delay-strategy ineligibility branch.
	if existing := m.store.GetByNameInCluster(clusterID, spec.Name); existing != nil {
		return nil, fmt.Errorf("%w: %q in cluster %q (existing id=%s)",
			ErrCapsuleNameConflict, spec.Name, clusterID, existing.ID.String())
	}

	now := time.Now()
	c := &Capsule{
		ID:        NewCapsuleID(),
		ClusterID: clusterID,
		Spec:      spec,
		Status:    enums.CapsuleStatusEnum.Created(),
		Replicas:  nil,
		Momentum: MomentumState{
			Current:      spec.MomentumConfig.Base,
			Base:         spec.MomentumConfig.Base,
			LastAdjusted: now,
		},
		Version:   "1",
		CreatedAt: now,
		UpdatedAt: now,
	}

	if err := m.store.Create(c); err != nil {
		return nil, fmt.Errorf("failed to store capsule: %w", err)
	}

	// Install a fresh lifecycle starting at Created.
	m.lifecyclesMu.Lock()
	m.lifecycles[c.ID] = m.newLifecycle(c.ID, enums.CapsuleStatusEnum.Created())
	m.lifecyclesMu.Unlock()

	m.logger.Info("capsule created",
		zap.String("id", c.ID.String()),
		zap.String("name", spec.Name),
		zap.String("cluster", clusterID),
		zap.String("orbit", spec.Orbit),
		zap.String("tier", string(spec.Tier)))

	m.metrics.IncCreated(clusterID)

	// Advance the lifecycle to Announced BEFORE emitting EventCapsuleCreated.
	// Subscribers of EventCapsuleCreated (the node-level CapsuleHandler)
	// synchronously announce the capsule onto the orbit AND publish initial
	// election requests. Both must observe the capsule already at status
	// Announced:
	//
	//   - The orbit announcement carries c.Status to peers; if it leaves at
	//     Created, every receiver installs its lifecycle at Created and the
	//     downstream StartElection (Announced → Electing) is rejected.
	//   - The originator's election handler invokes StartElection on the
	//     local lifecycle as soon as it dispatches the request; that
	//     transition is only valid from Announced.
	//
	// Running Announce first guarantees both invariants on every node.
	if err := m.Announce(c.ID); err != nil {
		m.logger.Warn("auto-announce after create failed",
			zap.String("id", c.ID.String()),
			zap.Error(err))
	}

	m.emit(EventCapsuleCreated, c)
	return c, nil
}

// Get retrieves a capsule by ID.
//
// The returned *Capsule is a snapshot: the struct itself is freshly
// allocated and the Replicas slice is copied. Callers may iterate and
// read fields without coordinating with the manager's mutex. Internal
// callers that need to MUTATE the live capsule (e.g. AssignReplica,
// SyncStatus) go through m.store.Get directly under m.mu, never through
// this method.
//
// The snapshot is taken under m.mu.RLock so concurrent writers
// (AssignReplica, SyncStatus, Update) that hold m.mu.Lock cannot
// interleave with the slice copy — closing a data race that would
// otherwise be observable when callers iterate c.Replicas while a
// replica is being assigned.
func (m *Manager) Get(id CapsuleID) *Capsule {
	c := m.store.Get(id)
	if c == nil {
		return nil
	}
	return m.snapshotUnderLock(c)
}

// snapshotUnderLock returns a race-safe deep copy of c — the struct plus the
// Replicas slice (the only field mutated after creation, by AssignReplica /
// UnassignReplica / SyncStatus under m.mu) — taken under m.mu.RLock. It lets
// callers (Get, and the event emitters) hand out a capsule whose fields,
// notably Replicas, can be read without coordinating with the manager mutex.
// Callers MUST NOT already hold m.mu; c must be non-nil.
func (m *Manager) snapshotUnderLock(c *Capsule) *Capsule {
	m.mu.RLock()
	defer m.mu.RUnlock()
	snapshot := *c
	if len(c.Replicas) > 0 {
		snapshot.Replicas = make([]ReplicaState, len(c.Replicas))
		copy(snapshot.Replicas, c.Replicas)
	}
	return &snapshot
}

// GetByName retrieves a capsule by name.
func (m *Manager) GetByName(name string) *Capsule {
	return m.store.GetByName(name)
}

// ListLive returns all capsules with the LIVE pointer semantics: each
// returned *Capsule references the corresponding store entry directly.
//
// CAUTION: callers MUST NOT mutate the returned entries or read mutable
// fields (most importantly Replicas, which is rewritten by AssignReplica /
// SyncStatus) outside the manager mutex. The Spec is immutable post-create
// so reading c.Spec.* is always safe.
//
// In practice most callers want ListSnapshot, which copies the Replicas
// backing array under the manager's RLock and is safe for concurrent
// iteration. ListLive exists for hot paths (e.g. the per-node-failure scan
// in the capsule handler) that only consult immutable Spec fields.
func (m *Manager) ListLive() []*Capsule {
	return m.store.List()
}

// List is a deprecated alias for ListLive retained for one release so
// downstream call sites can migrate. New code MUST call ListLive or
// ListSnapshot explicitly so the live-pointer semantics are visible at
// the call site (audit minor #7).
//
// Deprecated: use ListLive when the caller only reads immutable Spec
// fields, or ListSnapshot when the caller iterates Replicas.
func (m *Manager) List() []*Capsule {
	return m.ListLive()
}

// ListSnapshot returns deep-copied capsule snapshots safe for concurrent
// readers. Each entry's Replicas slice is freshly allocated under
// m.mu.RLock so concurrent writers (AssignReplica, SyncStatus) that hold
// m.mu.Lock cannot interleave with the copy. Callers that iterate
// c.Replicas across all capsules (e.g. gravity self-anti-affinity lookups)
// MUST use this method instead of List() to stay race-free under -race.
func (m *Manager) ListSnapshot() []*Capsule {
	live := m.store.List()
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]*Capsule, 0, len(live))
	for _, c := range live {
		if c == nil {
			continue
		}
		snap := *c
		if len(c.Replicas) > 0 {
			snap.Replicas = make([]ReplicaState, len(c.Replicas))
			copy(snap.Replicas, c.Replicas)
		}
		out = append(out, &snap)
	}
	return out
}

// ListByOrbit returns capsules in a specific orbit.
func (m *Manager) ListByOrbit(orbit string) []*Capsule {
	return m.store.ListByOrbit(orbit)
}

// ListByLabels returns capsules matching the given labels.
func (m *Manager) ListByLabels(labels Labels) []*Capsule {
	return m.store.ListByLabels(labels)
}

// Update modifies a capsule spec and re-announces it.
// The capsule's clusterID is preserved.
func (m *Manager) Update(_ context.Context, id CapsuleID, spec CapsuleSpec) (*Capsule, error) {
	DefaultSpec(&spec)

	if err := ValidateSpec(&spec); err != nil {
		return nil, fmt.Errorf("invalid capsule spec: %w", err)
	}

	c := m.store.Get(id)
	if c == nil {
		return nil, fmt.Errorf("capsule %s not found", id)
	}

	m.mu.Lock()
	c.Spec = spec
	c.UpdatedAt = time.Now()
	m.mu.Unlock()

	if err := m.store.Update(c); err != nil {
		return nil, fmt.Errorf("failed to update capsule: %w", err)
	}

	m.logger.Info("capsule updated",
		zap.String("id", c.ID.String()),
		zap.String("name", spec.Name),
		zap.String("cluster", c.ClusterID))

	m.emit(EventCapsuleUpdated, c)
	return c, nil
}

// Delete removes a capsule and emits CapsuleDeleted.
//
// Delete is idempotent in the sense reapers depend on: when no capsule with
// the given id exists, ErrNotFound is returned (not a wrapped fmt error) so
// callers in cascade/teardown paths can match it via errors.Is and treat it
// as success.
//
// When the capsule's Kind is Group, Delete dispatches to deleteGroup which
// either cascades to every member (CascadeDelete=true) or detaches members
// from the group (CascadeDelete=false). Standalone capsules follow the
// existing path: store delete, lifecycle drop, EventCapsuleDeleted.
func (m *Manager) Delete(ctx context.Context, id CapsuleID) error {
	c := m.store.Get(id)
	if c == nil {
		return ErrNotFound
	}

	if c.Spec.Kind == CapsuleKindEnum.Group() {
		return m.deleteGroup(ctx, c)
	}

	if err := m.store.Delete(id); err != nil {
		return fmt.Errorf("failed to delete capsule: %w", err)
	}

	// Drop the lifecycle machine for this capsule.
	m.lifecyclesMu.Lock()
	delete(m.lifecycles, id)
	m.lifecyclesMu.Unlock()

	m.logger.Info("capsule deleted",
		zap.String("id", c.ID.String()),
		zap.String("name", c.Spec.Name),
		zap.String("cluster", c.ClusterID))

	m.emit(EventCapsuleDeleted, c)
	return nil
}

// Receive stores a capsule received from the mesh (via PubSub).
// This is called when another node announces a capsule.
// A lifecycle machine is installed for new capsules, starting at the
// received status so subsequent transitions can proceed validly.
func (m *Manager) Receive(c *Capsule) error {
	existing := m.store.Get(c.ID)
	if existing != nil {
		// Epoch-aware update (O18). The old path blindly wrote the whole
		// incoming capsule, clobbering the local Replicas slice last-writer-
		// wins — a stale re-announce could silently overwrite a live binding.
		// Instead: update the non-replica metadata while PRESERVING the local
		// bindings, then reconcile each incoming replica through MergeReplica
		// so the epoch/key comparator decides every slot and a supersession
		// fires its event. An announcement with an empty Replicas slice (e.g.
		// a freshly-received capsule with no placements yet) leaves local
		// bindings untouched.
		incomingReplicas := c.Replicas
		metaOnly := *c
		metaOnly.Replicas = append([]ReplicaState(nil), existing.Replicas...)
		if err := m.store.Update(&metaOnly); err != nil {
			return fmt.Errorf("failed to update received capsule: %w", err)
		}
		for _, ir := range incomingReplicas {
			if _, err := m.MergeReplica(c.ID, ir); err != nil {
				m.logger.Debug("merge received replica failed",
					zap.String("id", c.ID.String()),
					zap.String("replica_id", string(ir.ReplicaID)),
					zap.Error(err))
			}
		}
		m.logger.Debug("capsule updated from mesh",
			zap.String("id", c.ID.String()),
			zap.String("name", c.Spec.Name),
			zap.String("cluster", c.ClusterID))
	} else {
		if err := m.store.Create(c); err != nil {
			return fmt.Errorf("failed to store received capsule: %w", err)
		}
		// Install a fresh lifecycle at the received capsule's current status.
		initial := c.Status
		if !initial.Valid() {
			initial = enums.CapsuleStatusEnum.Announced()
		}
		m.lifecyclesMu.Lock()
		m.lifecycles[c.ID] = m.newLifecycle(c.ID, initial)
		m.lifecyclesMu.Unlock()

		m.logger.Info("capsule received from mesh",
			zap.String("id", c.ID.String()),
			zap.String("name", c.Spec.Name),
			zap.String("cluster", c.ClusterID),
			zap.String("orbit", c.Spec.Orbit))
	}

	m.metrics.IncReceived(c.ClusterID)
	m.emit(EventCapsuleReceived, c)
	return nil
}

// Fire drives a lifecycle transition for a capsule. This is the only way
// to change a capsule's status — the state machine validates the transition
// and rejects illegal moves. On success the store is updated and a
// ManagerEvent is emitted corresponding to the new status.
//
// Fire enforces per-kind gating on triggers. The underlying FSM is uniform
// across kinds (so it stays small and easy to reason about), and this method
// is the seam that rejects triggers that are valid for one kind but not the
// other:
//
//   - Group capsules reject all election/execution/scaling triggers.
//     Group lifecycle is admission-driven, not election-driven.
//   - Non-group capsules reject TriggerMembersAdmitted. That trigger is
//     only meaningful for groups.
func (m *Manager) Fire(id CapsuleID, trigger string) error {
	lc := m.getLifecycle(id)
	if lc == nil {
		return fmt.Errorf("capsule %s not found", id)
	}
	c := m.store.Get(id)
	if c == nil {
		return fmt.Errorf("capsule %s not found", id)
	}
	if c.Spec.Kind == CapsuleKindEnum.Group() {
		switch trigger {
		case TriggerElectionStarted, TriggerElectionWon, TriggerElectionTimeout,
			TriggerExecutionStart, TriggerContainerReady, TriggerNodeFailed,
			TriggerScaleUpNeeded, TriggerScaleDownNeeded:
			return fmt.Errorf("trigger %q not valid for group capsules", trigger)
		}
	} else {
		if trigger == TriggerMembersAdmitted {
			return fmt.Errorf("trigger %q only valid for group capsules", trigger)
		}
	}
	if err := lc.Fire(trigger); err != nil {
		return fmt.Errorf("capsule %s: %w", id, err)
	}
	return nil
}

// Status returns the current lifecycle state for a capsule.
func (m *Manager) Status(id CapsuleID) (enums.CapsuleStatus, error) {
	lc := m.getLifecycle(id)
	if lc == nil {
		return "", fmt.Errorf("capsule %s not found", id)
	}
	return lc.State(), nil
}

// Announce transitions Created → Announced (or Stopped → Announced).
func (m *Manager) Announce(id CapsuleID) error {
	return m.Fire(id, TriggerAnnounce)
}

// StartElection transitions Announced → Electing.
//
// Routed through the multi-replica rollup seam (advanceCapsule): a sibling
// replica whose round already moved the capsule past Announced makes this a
// redundant no-op (nil), while a fire from a terminal/created state surfaces as
// an error. See rollup.go and .claude/plans/multireplica-fsm-rollup.md (O17).
func (m *Manager) StartElection(id CapsuleID) error {
	return m.advanceCapsule(id, TriggerElectionStarted)
}

// WinElection transitions Electing → Assigned.
//
// Routed through the multi-replica rollup seam (advanceCapsule): after the
// first replica wins (Electing → Assigned) a sibling replica's win is a
// redundant no-op (nil), whereas won-without-election (from Announced) or
// won-after-stop (from Stopped) surface as errors. See rollup.go (O17).
func (m *Manager) WinElection(id CapsuleID) error {
	return m.advanceCapsule(id, TriggerElectionWon)
}

// ElectionTimeout transitions Electing → Announced for a retry.
func (m *Manager) ElectionTimeout(id CapsuleID) error {
	return m.Fire(id, TriggerElectionTimeout)
}

// StartExecution transitions Assigned → Executing.
//
// Routed through the multi-replica rollup seam (advanceCapsule): already
// executing/running is a sibling redundancy (nil); out-of-order fires surface
// as errors. See rollup.go (O17).
func (m *Manager) StartExecution(id CapsuleID) error {
	return m.advanceCapsule(id, TriggerExecutionStart)
}

// MarkRunning transitions Executing → Running after the container is ready.
//
// Routed through the multi-replica rollup seam (advanceCapsule): a sibling
// replica that already drove the capsule to Running makes this a redundant
// no-op (nil), while ready-without-executing (from Assigned) surfaces as an
// error. See rollup.go (O17).
func (m *Manager) MarkRunning(id CapsuleID) error {
	return m.advanceCapsule(id, TriggerContainerReady)
}

// MarkNodeFailed transitions a running capsule back to Announced after the
// node hosting it lost the container (crash/removal), so a fresh election can
// re-place it. Fires TriggerNodeFailed (Running → Announced).
//
// Routed through the multi-replica rollup seam (advanceCapsule): if a sibling
// replica's crash event already downgraded the capsule (Announced/Electing/
// Assigned/Executing) this is a redundant no-op (nil), not an error — the crash
// path no longer needs to swallow a rejection at Debug. From created/stopping/
// stopped there is nothing running to fail and the call surfaces an error.
func (m *Manager) MarkNodeFailed(id CapsuleID) error {
	return m.advanceCapsule(id, TriggerNodeFailed)
}

// MarkGroupRunning transitions a group capsule from Announced to Running by
// firing TriggerMembersAdmitted. This is the group-only analogue of
// MarkRunning — group lifecycle is admission-driven, not election-driven, so
// a group goes Created → Announced → Running once every member has been
// materialized and persisted. Calling this on a non-group capsule returns an
// error from Fire.
func (m *Manager) MarkGroupRunning(id CapsuleID) error {
	return m.Fire(id, TriggerMembersAdmitted)
}

// ExecutionFailed transitions Assigned/Executing → Announced for re-election.
func (m *Manager) ExecutionFailed(id CapsuleID) error {
	return m.Fire(id, TriggerExecutionFailed)
}

// StopCapsule transitions Running → Stopping.
func (m *Manager) StopCapsule(id CapsuleID) error {
	return m.Fire(id, TriggerStopRequested)
}

// MarkStopped transitions Stopping → Stopped after the container exits.
func (m *Manager) MarkStopped(id CapsuleID) error {
	return m.Fire(id, TriggerContainerStopped)
}

// NodeFailed transitions Running → Announced for fast re-election on the mesh.
//
// Routed through the multi-replica rollup seam (advanceCapsule) — same
// classification as MarkNodeFailed (they fire the same trigger).
func (m *Manager) NodeFailed(id CapsuleID) error {
	return m.advanceCapsule(id, TriggerNodeFailed)
}

// ScaleUp transitions Running → Announced to trigger a new election for an
// additional replica. TriggerScaleUpNeeded is not a multi-replica rollup
// trigger, so advanceCapsule falls back to a permit-check: it advances when the
// FSM permits it and surfaces an error otherwise (preserving the prior
// error-on-illegal behavior).
func (m *Manager) ScaleUp(id CapsuleID) error {
	return m.advanceCapsule(id, TriggerScaleUpNeeded)
}

// ScaleDown transitions Running → Stopping to remove a replica. Routed through
// advanceCapsule with the same permit-check fallback as ScaleUp.
func (m *Manager) ScaleDown(id CapsuleID) error {
	return m.advanceCapsule(id, TriggerScaleDownNeeded)
}

// getLifecycle returns the lifecycle machine for a capsule, or nil if absent.
func (m *Manager) getLifecycle(id CapsuleID) *Lifecycle {
	m.lifecyclesMu.RLock()
	defer m.lifecyclesMu.RUnlock()
	return m.lifecycles[id]
}

// AssignReplica records that a capsule replica is now hosted on a node.
// Called by the election manager when the local node wins an election,
// and by the capsule receive path when a status update from the mesh
// reveals a peer took over.
//
// AssignReplica is idempotent: calling it twice with the same
// (replicaID, nodeID) updates the existing slot instead of appending.
// If the replica already exists with a different node ID, the entry
// is overwritten — the latest writer wins.
//
// AssignReplica leaves the O18 binding key (Epoch/ClaimScore/
// ClaimOffsetMicros) UNTOUCHED: callers that have the frozen tuple from an
// election win use AssignReplicaWithKey so the durable binding carries the
// term that makes it comparable across a partition heal. Legacy callers that
// only re-point the node (mirror-on-lost, yield) go through here and preserve
// whatever key the slot already held.
func (m *Manager) AssignReplica(id CapsuleID, replicaID ReplicaID, nodeID string) error {
	return m.assignReplica(id, replicaID, nodeID, nil)
}

// AssignReplicaWithKey records a replica→node binding AND freezes the O18
// binding key (epoch + the winning claim's O14 score/offset) onto the slot.
// The election win path and every loser-side mirror (ElectionLost, yield,
// binding-superseded) call this with the IDENTICAL tuple that rode inside the
// gossiped ReplicaState, so the durable binding is byte-for-byte the same on
// every node and the comparator resolves the slot deterministically without a
// round-trip. epoch < 0 is rejected; the tuple is written verbatim otherwise.
func (m *Manager) AssignReplicaWithKey(id CapsuleID, replicaID ReplicaID, nodeID string, epoch int64, claimScore float64, claimOffsetMicros int64) error {
	if epoch < 0 {
		return fmt.Errorf("capsule %s replica %s: negative binding epoch %d", id, replicaID, epoch)
	}
	return m.assignReplica(id, replicaID, nodeID, &bindingKey{
		epoch:  epoch,
		score:  claimScore,
		offset: claimOffsetMicros,
	})
}

// bindingKey is the frozen O18 tuple passed through the internal assign path.
// A nil *bindingKey means "leave the slot's existing key untouched".
type bindingKey struct {
	epoch  int64
	score  float64
	offset int64
}

// assignReplica is the shared implementation behind AssignReplica and
// AssignReplicaWithKey. When key is non-nil the frozen O18 tuple is written
// onto the slot (created or updated); when nil the slot's existing key is
// preserved.
func (m *Manager) assignReplica(id CapsuleID, replicaID ReplicaID, nodeID string, key *bindingKey) error {
	c := m.store.Get(id)
	if c == nil {
		return fmt.Errorf("capsule %s not found", id)
	}

	m.mu.Lock()
	found := false
	for i, r := range c.Replicas {
		if r.ReplicaID == replicaID {
			c.Replicas[i].NodeID = nodeID
			c.Replicas[i].Status = enums.CapsuleStatusEnum.Assigned()
			c.Replicas[i].StartedAt = time.Now()
			if key != nil {
				c.Replicas[i].Epoch = key.epoch
				c.Replicas[i].ClaimScore = key.score
				c.Replicas[i].ClaimOffsetMicros = key.offset
			}
			found = true
			break
		}
	}
	if !found {
		rs := ReplicaState{
			ReplicaID: replicaID,
			NodeID:    nodeID,
			Status:    enums.CapsuleStatusEnum.Assigned(),
			StartedAt: time.Now(),
		}
		if key != nil {
			rs.Epoch = key.epoch
			rs.ClaimScore = key.score
			rs.ClaimOffsetMicros = key.offset
		}
		c.Replicas = append(c.Replicas, rs)
	}
	c.UpdatedAt = time.Now()
	// Hold the manager mutex across the store Update so the store's
	// internal write of capsule.UpdatedAt (line 270 of store.go) does
	// not race with concurrent readers calling Manager.Get (which
	// snapshot-copies *c under m.mu.RLock). The store also serialises
	// the write on its own mutex; both locks together close the prior
	// race surfaced once same-node group placement was wired.
	err := m.store.Update(c)
	m.mu.Unlock()
	if err != nil {
		return fmt.Errorf("failed to persist replica assignment: %w", err)
	}

	fields := []zap.Field{
		zap.String("id", id.String()),
		zap.String("replica_id", string(replicaID)),
		zap.String("node_id", nodeID),
	}
	if key != nil {
		fields = append(fields, zap.Int64("epoch", key.epoch))
	}
	m.logger.Info("capsule replica assigned", fields...)
	return nil
}

// MergeReplica reconciles a single replica binding received from the mesh
// against the local durable binding, honouring the O18 epoch/key total order.
// It is the epoch-aware replacement for the old blind whole-slice clobber
// (Receive → store.Update) and for the status path that dropped replicas
// entirely — the detection SEAM for the partition double-win. Per replicaID:
//
//   - No local slot → adopt the incoming binding (first observation).
//   - Incoming names an empty node (an unbind announce) → never supersede a
//     live local binding; adopt only when the local slot is also unbound
//     (an idempotent metadata refresh).
//   - Same node → idempotent refresh: take the incoming IP/Ports/Status and
//     the incoming key when its epoch is at least the local epoch (the holder
//     re-announcing its own latest term). Never emits a supersession — same
//     holder is not a conflict.
//   - Incoming strictly Supersedes local → adopt incoming (this also rejects a
//     STALE re-announce: a lower-epoch binding never wins). The previous local
//     holder is the loser; emit EventReplicaBindingSuperseded naming the
//     incoming winner + its frozen tuple.
//   - Local strictly Supersedes incoming (incoming is the stale loser naming a
//     different live node) → keep local; emit EventReplicaBindingSuperseded
//     naming the LOCAL winner so the node that sent the stale binding stops.
//
// Both non-equal-node branches emit the SAME winner verdict on every node
// (the comparator is a strict total order over distinct nodes), so the two
// partitioned holders independently converge: exactly one is the winner, and
// only the loser stops its container. The supersession event is emitted after
// the store write and outside the manager lock. superseded reports whether a
// supersession verdict fired (winner named a different node than some prior
// live holder); err is non-nil only on a missing capsule or a store failure.
func (m *Manager) MergeReplica(id CapsuleID, incoming ReplicaState) (superseded bool, err error) {
	c := m.store.Get(id)
	if c == nil {
		return false, fmt.Errorf("capsule %s not found", id)
	}

	var (
		changed   bool
		fireEvent bool
		winner    ReplicaState
		loserNode string
	)

	m.mu.Lock()
	idx := -1
	for i, r := range c.Replicas {
		if r.ReplicaID == incoming.ReplicaID {
			idx = i
			break
		}
	}

	switch {
	case idx == -1:
		// First observation of this replica slot — adopt as-is.
		c.Replicas = append(c.Replicas, incoming)
		changed = true
	case incoming.NodeID == "":
		// Unbind announce: never let it clobber a live binding. Refresh only
		// when the local slot is itself unbound (and only when it changes).
		if c.Replicas[idx].NodeID == "" && !replicaStateEqual(c.Replicas[idx], incoming) {
			c.Replicas[idx] = incoming
			changed = true
		}
	case c.Replicas[idx].NodeID == incoming.NodeID:
		// Same holder — idempotent, MONOTONIC-FORWARD refresh. Out-of-order
		// gossip must not roll the slot backwards: keep the higher-epoch key,
		// never blank a resolved IP/ports, and never regress a more-advanced
		// lifecycle status (e.g. a delayed Assigned announce arriving after a
		// Running one).
		merged := mergeSameNodeReplica(c.Replicas[idx], incoming)
		if !replicaStateEqual(c.Replicas[idx], merged) {
			c.Replicas[idx] = merged
			changed = true
		}
	case incoming.Supersedes(c.Replicas[idx]):
		// Incoming wins — adopt it. A supersession event fires ONLY when a
		// DIFFERENT LIVE previous holder is displaced (the partition
		// double-win). If the local slot was unbound (NodeID==""), this is
		// ordinary (re-)placement — e.g. a crash-recovery re-election binding
		// a fresh winner — NOT a double-win, so adopt silently. Firing here
		// would fan out spurious binding-superseded stops cluster-wide on
		// every normal recovery.
		if c.Replicas[idx].NodeID != "" {
			loserNode = c.Replicas[idx].NodeID
			winner = incoming
			fireEvent = true
		}
		c.Replicas[idx] = incoming
		changed = true
	case c.Replicas[idx].Supersedes(incoming):
		// Local wins: incoming is a stale loser naming a different live node.
		// Keep local (no store write); the winner verdict tells the incoming
		// node to stop.
		loserNode = incoming.NodeID
		winner = c.Replicas[idx]
		fireEvent = true
	default:
		// Comparator returned neither-better for distinct nodes — impossible
		// under the strict total order, but treat defensively as "keep local".
	}

	// Persist (and bump UpdatedAt) ONLY when the slice actually changed — the
	// ingest loop calls MergeReplica once per incoming replica on every
	// announcement/status message, so no-op branches must not churn the store
	// or make the capsule look freshly-updated to downstream consumers.
	if changed {
		c.UpdatedAt = time.Now()
		if updErr := m.store.Update(c); updErr != nil {
			m.mu.Unlock()
			return false, fmt.Errorf("failed to persist merged replica: %w", updErr)
		}
	}
	m.mu.Unlock()

	if fireEvent {
		m.logger.Info("replica binding superseded (O18)",
			zap.String("id", id.String()),
			zap.String("replica_id", string(incoming.ReplicaID)),
			zap.String("winner_node", winner.NodeID),
			zap.String("loser_node", loserNode),
			zap.Int64("winner_epoch", winner.Epoch),
			zap.Float64("winner_score", winner.ClaimScore))
		m.emitReplicaBindingSuperseded(id, winner)
		return true, nil
	}
	return false, nil
}

// mergeSameNodeReplica reconciles a same-holder re-announce into the local slot
// monotonically: the epoch/key never rolls backward, a resolved IP/ports is
// never blanked by an emptier announce, and a more-advanced lifecycle status is
// never regressed. This makes the same-node ingest branch order-insensitive
// against out-of-order gossip.
func mergeSameNodeReplica(local, incoming ReplicaState) ReplicaState {
	merged := incoming
	if local.Epoch > incoming.Epoch {
		merged.Epoch = local.Epoch
		merged.ClaimScore = local.ClaimScore
		merged.ClaimOffsetMicros = local.ClaimOffsetMicros
	}
	if merged.IP == "" {
		merged.IP = local.IP
	}
	if len(merged.Ports) == 0 {
		merged.Ports = local.Ports
	}
	if replicaStatusRank(local.Status) > replicaStatusRank(merged.Status) {
		merged.Status = local.Status
		merged.StartedAt = local.StartedAt
	}
	return merged
}

// replicaStatusRank orders the per-replica lifecycle for monotonic merges.
// Non-progress states (unbound / created / announced / electing) rank 0.
func replicaStatusRank(s enums.CapsuleStatus) int {
	switch s {
	case enums.CapsuleStatusEnum.Assigned():
		return 1
	case enums.CapsuleStatusEnum.Executing():
		return 2
	case enums.CapsuleStatusEnum.Running():
		return 3
	case enums.CapsuleStatusEnum.Stopping():
		return 4
	case enums.CapsuleStatusEnum.Stopped():
		return 5
	default:
		return 0
	}
}

// replicaStateEqual reports whether two replica states are field-for-field
// identical (including the resolved port slice), so MergeReplica can skip a
// store write when a merge produced no change.
func replicaStateEqual(a, b ReplicaState) bool {
	if a.ReplicaID != b.ReplicaID || a.NodeID != b.NodeID || a.Status != b.Status ||
		!a.StartedAt.Equal(b.StartedAt) || a.IP != b.IP || a.Epoch != b.Epoch ||
		a.ClaimScore != b.ClaimScore || a.ClaimOffsetMicros != b.ClaimOffsetMicros {
		return false
	}
	if len(a.Ports) != len(b.Ports) {
		return false
	}
	for i := range a.Ports {
		if a.Ports[i] != b.Ports[i] {
			return false
		}
	}
	return true
}

// emitReplicaBindingSuperseded fires EventReplicaBindingSuperseded carrying the
// winning binding's frozen tuple on the side-band Meta map. Called after the
// store write and outside m.mu.
func (m *Manager) emitReplicaBindingSuperseded(id CapsuleID, winner ReplicaState) {
	c := m.store.Get(id)
	if c == nil {
		return
	}
	m.emitWithMeta(EventReplicaBindingSuperseded, c, map[string]string{
		MetaSupersededReplicaID:    string(winner.ReplicaID),
		MetaSupersededWinnerNodeID: winner.NodeID,
		MetaSupersededWinnerEpoch:  strconv.FormatInt(winner.Epoch, 10),
		MetaSupersededWinnerScore:  strconv.FormatFloat(winner.ClaimScore, 'g', -1, 64),
		MetaSupersededWinnerOffset: strconv.FormatInt(winner.ClaimOffsetMicros, 10),
	})
}

// UnassignReplica clears the node binding for a replica whose container is
// known to be gone (crash or out-of-band removal). It sets the replica's
// NodeID back to empty and its Status back to Announced — the capsule-level
// "looking for a home" state that AssignReplica overwrites when it claims the
// slot. Clearing the binding (rather than deleting the slot) keeps the
// ReplicaID stable across the subsequent re-election and re-assign.
//
// Clearing matters for correctness: NodesRunningCapsule
// (node/election_handler.go) skips replicas with an empty NodeID, so once the
// binding is cleared the originating node is no longer counted by the
// self-anti-affinity rule in gravity.IsEligible and becomes eligible to
// re-place the replica it just lost. Without this, a single-node cluster
// dead-locks on re-election ("no claim heard").
//
// UnassignReplica is idempotent: it returns nil with no side effects if the
// capsule is unknown, the replica is unknown, or the replica's NodeID is
// already empty.
func (m *Manager) UnassignReplica(id CapsuleID, replicaID ReplicaID) error {
	c := m.store.Get(id)
	if c == nil {
		// Unknown capsule — nothing to clear.
		return nil
	}

	m.mu.Lock()
	idx := -1
	for i, r := range c.Replicas {
		if r.ReplicaID == replicaID {
			idx = i
			break
		}
	}
	if idx == -1 || c.Replicas[idx].NodeID == "" {
		// Unknown replica or already unbound — idempotent no-op.
		m.mu.Unlock()
		return nil
	}

	c.Replicas[idx].NodeID = ""
	c.Replicas[idx].Status = enums.CapsuleStatusEnum.Announced()
	c.UpdatedAt = time.Now()
	// Hold the manager mutex across the store Update so the store's internal
	// write of capsule.UpdatedAt does not race with concurrent readers
	// calling Manager.Get (which snapshot-copies *c under m.mu.RLock). This
	// mirrors AssignReplica's exact locking discipline; both locks together
	// close the same race the AssignReplica comment describes.
	err := m.store.Update(c)
	m.mu.Unlock()
	if err != nil {
		return fmt.Errorf("failed to persist replica unassignment: %w", err)
	}

	m.logger.Info("capsule replica unassigned",
		zap.String("id", id.String()),
		zap.String("replica_id", string(replicaID)))
	return nil
}

// RecordReplicaNetwork stores the resolved container IP and host-port
// bindings for a replica after its container reaches Running. The runtime
// handler discovers these via a post-start readback (auto host ports are
// runtime allocations not present until start; a restored replica re-publishes
// a fresh host port) and pushes them here through the node-side lifecycle
// adapter so the gossiped replica state and `capsule get` view reflect the
// ACTUAL bindings rather than the spec's (which is 0 for auto ports).
//
// It is a no-op (returns nil) when the capsule or replica is unknown, so a
// late readback for a replica the mesh has already reaped does not error.
// A nil ports slice clears any previously-recorded bindings. Callers invoke
// this BEFORE announcing Running so the bindings are in place by the time the
// status update gossips.
func (m *Manager) RecordReplicaNetwork(id CapsuleID, replicaID ReplicaID, ip string, ports []PortBinding) error {
	c := m.store.Get(id)
	if c == nil {
		return nil
	}

	m.mu.Lock()
	idx := -1
	for i, r := range c.Replicas {
		if r.ReplicaID == replicaID {
			idx = i
			break
		}
	}
	if idx == -1 {
		m.mu.Unlock()
		return nil
	}

	c.Replicas[idx].IP = ip
	if len(ports) == 0 {
		c.Replicas[idx].Ports = nil
	} else {
		c.Replicas[idx].Ports = append([]PortBinding(nil), ports...)
	}
	c.UpdatedAt = time.Now()
	// Hold the manager mutex across the store Update so the store's internal
	// UpdatedAt write does not race with concurrent Manager.Get snapshot reads
	// (mirrors AssignReplica's locking discipline).
	err := m.store.Update(c)
	m.mu.Unlock()
	if err != nil {
		return fmt.Errorf("failed to persist replica network: %w", err)
	}

	m.logger.Debug("capsule replica network recorded",
		zap.String("id", id.String()),
		zap.String("replica_id", string(replicaID)),
		zap.String("ip", ip),
		zap.Int("count", len(ports)))
	return nil
}

// SyncStatus updates a capsule's status to mirror remote state received from
// the mesh. Unlike Fire, this does NOT validate the transition — it is used
// only when mirroring state from another node's PubSub announcement.
// The local lifecycle machine is rebuilt at the new state so future local
// transitions proceed correctly from there.
func (m *Manager) SyncStatus(id CapsuleID, status enums.CapsuleStatus) error {
	if !status.Valid() {
		return fmt.Errorf("invalid status %q", status)
	}

	c := m.store.Get(id)
	if c == nil {
		return fmt.Errorf("capsule %s not found", id)
	}

	m.mu.Lock()
	previous := c.Status
	c.Status = status
	c.UpdatedAt = time.Now()
	// Hold the manager mutex across the store Update so the store's
	// internal UpdatedAt write does not race with concurrent
	// Manager.Get snapshot reads.
	err := m.store.Update(c)
	m.mu.Unlock()
	if err != nil {
		return fmt.Errorf("failed to persist synced status: %w", err)
	}

	// Rebuild the lifecycle machine at the new state so local transitions
	// continue validly from here.
	m.lifecyclesMu.Lock()
	m.lifecycles[id] = m.newLifecycle(id, status)
	m.lifecyclesMu.Unlock()

	m.logger.Debug("capsule status synced from mesh",
		zap.String("id", id.String()),
		zap.String("from", string(previous)),
		zap.String("to", string(status)))

	m.emit(statusEventType(status), c)
	return nil
}

// Count returns the number of capsules.
func (m *Manager) Count() int {
	return m.store.Count()
}

// SetEventHandler updates the event handler after construction.
// Safe to call concurrently with event emission.
func (m *Manager) SetEventHandler(h EventHandler) {
	m.handlerMu.Lock()
	defer m.handlerMu.Unlock()
	if h == nil {
		m.handler = func(ManagerEvent) {}
		return
	}
	m.handler = h
}

func (m *Manager) emit(eventType string, c *Capsule) {
	m.handlerMu.RLock()
	h := m.handler
	m.handlerMu.RUnlock()
	// Carry a race-safe snapshot, not the live store pointer: subscribers
	// read fields (notably Replicas) off the event without holding m.mu,
	// while AssignReplica / SyncStatus mutate the live capsule under it.
	h(ManagerEvent{
		Type:      eventType,
		CapsuleID: c.ID,
		Capsule:   m.snapshotUnderLock(c),
		Timestamp: time.Now(),
	})
}

// emitWithMeta emits a manager event with side-band metadata. Used by
// flows that need to expose context that isn't on the capsule snapshot
// itself — e.g. the previous group ID for EventCapsuleGroupReleased.
func (m *Manager) emitWithMeta(eventType string, c *Capsule, meta map[string]string) {
	m.handlerMu.RLock()
	h := m.handler
	m.handlerMu.RUnlock()
	// Snapshot, not the live pointer — see emit.
	h(ManagerEvent{
		Type:      eventType,
		CapsuleID: c.ID,
		Capsule:   m.snapshotUnderLock(c),
		Timestamp: time.Now(),
		Meta:      meta,
	})
}
