package capsule

import (
	"context"
	"sync"
	"testing"

	"github.com/tareksalem/falak/capsule/enums"
)

// TestBindingKeyBetter_TotalOrder verifies the O18 comparator is the intended
// strict total order: Epoch (higher wins) → ClaimScore (higher) → OffsetMicros
// (smaller) → NodeID (smaller). Epoch dominates every other field.
func TestBindingKeyBetter_TotalOrder(t *testing.T) {
	t.Parallel()

	// Epoch dominates score: a lower-scored but higher-epoch binding wins.
	if !BindingKeyBetter(2, 1.0, 0, "node-a", 1, 99.0, 0, "node-b") {
		t.Error("higher epoch must win even with a far lower score")
	}
	if BindingKeyBetter(1, 99.0, 0, "node-a", 2, 1.0, 0, "node-b") {
		t.Error("lower epoch must lose even with a far higher score")
	}
	// Equal epoch → higher score wins.
	if !BindingKeyBetter(3, 80.0, 0, "node-a", 3, 79.9, 0, "node-b") {
		t.Error("on equal epoch, higher score must win")
	}
	// Equal epoch+score → smaller offset wins.
	if !BindingKeyBetter(3, 80.0, 100, "node-a", 3, 80.0, 200, "node-b") {
		t.Error("on equal epoch+score, smaller offset must win")
	}
	// Equal epoch+score+offset → smaller nodeID wins.
	if !BindingKeyBetter(3, 80.0, 100, "node-a", 3, 80.0, 100, "node-z") {
		t.Error("on full tie, smaller nodeID must win")
	}

	// Antisymmetry across a spread of distinct keys: for A != B exactly one
	// direction is true; and no key is better than itself.
	keys := []struct {
		e int64
		s float64
		o int64
		n string
	}{
		{1, 50, 100, "node-a"}, {1, 50, 100, "node-b"}, {1, 50, 200, "node-a"},
		{1, 60, 100, "node-a"}, {2, 10, 999, "node-z"}, {5, 1, 0, "node-a"},
	}
	for i := range keys {
		a := keys[i]
		if BindingKeyBetter(a.e, a.s, a.o, a.n, a.e, a.s, a.o, a.n) {
			t.Errorf("key %+v must not be better than itself", a)
		}
		for j := range keys {
			if i == j {
				continue
			}
			b := keys[j]
			ab := BindingKeyBetter(a.e, a.s, a.o, a.n, b.e, b.s, b.o, b.n)
			ba := BindingKeyBetter(b.e, b.s, b.o, b.n, a.e, a.s, a.o, a.n)
			if ab == ba {
				t.Errorf("not antisymmetric for %+v vs %+v: ab=%v ba=%v", a, b, ab, ba)
			}
		}
	}
}

// TestSupersedes_RestartStale is the load-bearing case: a DEAD node's persisted
// binding (higher score, older epoch) must NOT evict its LIVE replacement
// (lower score, newer epoch). Pure "highest O14 key wins" would corrupt here;
// the epoch prevents it. Also asserts same-node is never a conflict.
func TestSupersedes_RestartStale(t *testing.T) {
	t.Parallel()

	dead := ReplicaState{ReplicaID: "0", NodeID: "node-a", Epoch: 5, ClaimScore: 90}
	live := ReplicaState{ReplicaID: "0", NodeID: "node-b", Epoch: 6, ClaimScore: 85}

	if !live.Supersedes(dead) {
		t.Fatal("live replacement (epoch 6, score 85) MUST supersede dead binding (epoch 5, score 90)")
	}
	if dead.Supersedes(live) {
		t.Fatal("dead binding MUST NOT evict its live replacement — this is the corruption case")
	}

	// Same node is never a conflict, regardless of key.
	sameA := ReplicaState{ReplicaID: "0", NodeID: "node-a", Epoch: 7, ClaimScore: 99}
	if dead.Supersedes(sameA) || sameA.Supersedes(dead) {
		t.Error("same-node bindings must never supersede each other")
	}
}

// TestMergeReplica covers the epoch-aware ingest merge: first-observation adopt,
// incoming-wins adopt, local-wins keep, idempotent same-node refresh, and the
// stale-lower-epoch re-announce that must NOT roll the term backwards. The
// EventReplicaBindingSuperseded event must fire exactly on the two cross-node
// conflict cases and never on the benign ones.
func TestMergeReplica(t *testing.T) {
	t.Parallel()

	const cluster = "test/dc1/prod"

	// events captures EventReplicaBindingSuperseded fires via the manager hook.
	newMgr := func(t *testing.T) (*Manager, CapsuleID, *int, *sync.Mutex) {
		t.Helper()
		var mu sync.Mutex
		supersededFires := 0
		mgr := NewManager(WithManagerEventHandler(func(ev ManagerEvent) {
			if ev.Type == EventReplicaBindingSuperseded {
				mu.Lock()
				supersededFires++
				mu.Unlock()
			}
		}))
		c, err := mgr.Create(context.Background(), cluster, CapsuleSpec{Name: "web", Image: "img:v1", Orbit: "api"})
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		return mgr, c.ID, &supersededFires, &mu
	}

	bindingNode := func(t *testing.T, mgr *Manager, id CapsuleID) (string, int64) {
		t.Helper()
		c := mgr.Get(id)
		for _, r := range c.Replicas {
			if r.ReplicaID == "0" {
				return r.NodeID, r.Epoch
			}
		}
		t.Fatal("replica 0 not found")
		return "", 0
	}

	t.Run("first observation adopts, no event", func(t *testing.T) {
		t.Parallel()
		mgr, id, fires, mu := newMgr(t)
		superseded, err := mgr.MergeReplica(id, ReplicaState{ReplicaID: "0", NodeID: "node-a", Epoch: 1, ClaimScore: 80})
		if err != nil {
			t.Fatalf("MergeReplica: %v", err)
		}
		if superseded {
			t.Error("first observation must not be a supersession")
		}
		if n, e := bindingNode(t, mgr, id); n != "node-a" || e != 1 {
			t.Errorf("binding = %s/e%d, want node-a/e1", n, e)
		}
		mu.Lock()
		defer mu.Unlock()
		if *fires != 0 {
			t.Errorf("no event expected on first observation, got %d", *fires)
		}
	})

	t.Run("incoming higher epoch wins (adopt) + event", func(t *testing.T) {
		t.Parallel()
		mgr, id, fires, mu := newMgr(t)
		if err := mgr.AssignReplicaWithKey(id, "0", "node-a", 5, 90, 0); err != nil {
			t.Fatalf("AssignReplicaWithKey: %v", err)
		}
		// Live replacement: newer epoch, LOWER score — must still win.
		superseded, err := mgr.MergeReplica(id, ReplicaState{ReplicaID: "0", NodeID: "node-b", Epoch: 6, ClaimScore: 85})
		if err != nil {
			t.Fatalf("MergeReplica: %v", err)
		}
		if !superseded {
			t.Error("cross-node higher-epoch incoming must be a supersession")
		}
		if n, e := bindingNode(t, mgr, id); n != "node-b" || e != 6 {
			t.Errorf("binding = %s/e%d, want node-b/e6 (live replacement adopted)", n, e)
		}
		mu.Lock()
		defer mu.Unlock()
		if *fires != 1 {
			t.Errorf("expected 1 supersede event, got %d", *fires)
		}
	})

	t.Run("stale dead re-announce keeps live (local wins) + event", func(t *testing.T) {
		t.Parallel()
		mgr, id, fires, mu := newMgr(t)
		// Live binding already in place (epoch 6). A DEAD node's stale, higher-
		// score, LOWER-epoch binding arrives — must be rejected, live kept.
		if err := mgr.AssignReplicaWithKey(id, "0", "node-b", 6, 85, 0); err != nil {
			t.Fatalf("AssignReplicaWithKey: %v", err)
		}
		superseded, err := mgr.MergeReplica(id, ReplicaState{ReplicaID: "0", NodeID: "node-a", Epoch: 5, ClaimScore: 90})
		if err != nil {
			t.Fatalf("MergeReplica: %v", err)
		}
		if !superseded {
			t.Error("a cross-node conflict (even one the local side wins) is a supersession event")
		}
		if n, e := bindingNode(t, mgr, id); n != "node-b" || e != 6 {
			t.Errorf("binding = %s/e%d, want node-b/e6 (dead re-announce MUST be rejected)", n, e)
		}
		mu.Lock()
		defer mu.Unlock()
		if *fires != 1 {
			t.Errorf("expected 1 supersede event (winner=local), got %d", *fires)
		}
	})

	t.Run("same-node idempotent refresh, no event, no epoch rollback", func(t *testing.T) {
		t.Parallel()
		mgr, id, fires, mu := newMgr(t)
		if err := mgr.AssignReplicaWithKey(id, "0", "node-a", 6, 85, 0); err != nil {
			t.Fatalf("AssignReplicaWithKey: %v", err)
		}
		// Same node, a LATE lower-epoch re-announce: must not roll the term back.
		superseded, err := mgr.MergeReplica(id, ReplicaState{ReplicaID: "0", NodeID: "node-a", Epoch: 4, ClaimScore: 10, IP: "10.0.0.9"})
		if err != nil {
			t.Fatalf("MergeReplica: %v", err)
		}
		if superseded {
			t.Error("same-node refresh must never be a supersession")
		}
		if n, e := bindingNode(t, mgr, id); n != "node-a" || e != 6 {
			t.Errorf("binding = %s/e%d, want node-a/e6 (epoch must not roll back)", n, e)
		}
		mu.Lock()
		defer mu.Unlock()
		if *fires != 0 {
			t.Errorf("no event expected on same-node refresh, got %d", *fires)
		}
	})
}

// TestMergeReplica_CodeReviewFixes covers the three MergeReplica hardening fixes:
// (#3) adopting a winner into an UNBOUND slot (ordinary crash-recovery
// re-election) is NOT a supersession and fires no event; (#2) an out-of-order
// same-node re-announce never regresses resolved IP/ports or a more-advanced
// status; (#5) a genuine no-op merge does not bump UpdatedAt.
func TestMergeReplica_CodeReviewFixes(t *testing.T) {
	t.Parallel()
	const cluster = "test/dc1/prod"

	newMgr := func(t *testing.T) (*Manager, CapsuleID, func() int) {
		t.Helper()
		var mu sync.Mutex
		fires := 0
		mgr := NewManager(WithManagerEventHandler(func(ev ManagerEvent) {
			if ev.Type == EventReplicaBindingSuperseded {
				mu.Lock()
				fires++
				mu.Unlock()
			}
		}))
		c, err := mgr.Create(context.Background(), cluster, CapsuleSpec{Name: "web", Image: "img:v1", Orbit: "api"})
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		return mgr, c.ID, func() int { mu.Lock(); defer mu.Unlock(); return fires }
	}
	replica := func(mgr *Manager, id CapsuleID) ReplicaState {
		for _, r := range mgr.Get(id).Replicas {
			if r.ReplicaID == "0" {
				return r
			}
		}
		return ReplicaState{}
	}

	t.Run("#3 unbound slot adopts winner without a supersede event", func(t *testing.T) {
		t.Parallel()
		mgr, id, fires := newMgr(t)
		// Bind then unbind (crash): NodeID cleared, epoch retained.
		if err := mgr.AssignReplicaWithKey(id, "0", "node-a", 1, 90, 0); err != nil {
			t.Fatalf("assign: %v", err)
		}
		if err := mgr.UnassignReplica(id, "0"); err != nil {
			t.Fatalf("unassign: %v", err)
		}
		// Re-election winner at epoch 2 arrives. Ordinary recovery, not a double-win.
		superseded, err := mgr.MergeReplica(id, ReplicaState{ReplicaID: "0", NodeID: "node-b", Epoch: 2, ClaimScore: 85})
		if err != nil {
			t.Fatalf("merge: %v", err)
		}
		if superseded {
			t.Error("adopting a winner into an UNBOUND slot must not be a supersession")
		}
		if r := replica(mgr, id); r.NodeID != "node-b" || r.Epoch != 2 {
			t.Errorf("binding = %s/e%d, want node-b/e2", r.NodeID, r.Epoch)
		}
		if fires() != 0 {
			t.Errorf("no supersede event expected on crash-recovery adopt, got %d", fires())
		}
	})

	t.Run("#2 out-of-order same-node re-announce never regresses", func(t *testing.T) {
		t.Parallel()
		mgr, id, fires := newMgr(t)
		// Establish the live slot: Running with resolved IP + ports.
		_, err := mgr.MergeReplica(id, ReplicaState{
			ReplicaID: "0", NodeID: "node-a", Epoch: 1, Status: enums.CapsuleStatusEnum.Running(),
			IP: "10.0.0.5", Ports: []PortBinding{{Name: "http", ContainerPort: 80, HostPort: 32768}},
		})
		if err != nil {
			t.Fatalf("merge live: %v", err)
		}
		// A delayed EARLIER announce (same node, same epoch): Assigned, empty IP/ports.
		superseded, err := mgr.MergeReplica(id, ReplicaState{
			ReplicaID: "0", NodeID: "node-a", Epoch: 1, Status: enums.CapsuleStatusEnum.Assigned(),
		})
		if err != nil {
			t.Fatalf("merge stale: %v", err)
		}
		if superseded {
			t.Error("same-node stale re-announce must not be a supersession")
		}
		r := replica(mgr, id)
		if r.Status != enums.CapsuleStatusEnum.Running() {
			t.Errorf("status regressed to %s, want running", r.Status)
		}
		if r.IP != "10.0.0.5" {
			t.Errorf("IP blanked to %q, want 10.0.0.5", r.IP)
		}
		if len(r.Ports) != 1 || r.Ports[0].HostPort != 32768 {
			t.Errorf("ports lost: %+v", r.Ports)
		}
		if fires() != 0 {
			t.Errorf("no event expected, got %d", fires())
		}
	})

	t.Run("#5 no-op merge does not bump UpdatedAt", func(t *testing.T) {
		t.Parallel()
		mgr, id, _ := newMgr(t)
		rs := ReplicaState{ReplicaID: "0", NodeID: "node-a", Epoch: 1, Status: enums.CapsuleStatusEnum.Assigned()}
		if _, err := mgr.MergeReplica(id, rs); err != nil {
			t.Fatalf("merge: %v", err)
		}
		before := mgr.Get(id).UpdatedAt
		// Identical re-announce → no change → no UpdatedAt bump.
		if _, err := mgr.MergeReplica(id, rs); err != nil {
			t.Fatalf("merge again: %v", err)
		}
		if after := mgr.Get(id).UpdatedAt; !after.Equal(before) {
			t.Errorf("no-op merge bumped UpdatedAt: before=%v after=%v", before, after)
		}
	})
}
