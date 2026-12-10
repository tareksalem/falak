package node

import (
	"context"
	"testing"
	"time"

	"github.com/tareksalem/falak/capsule"
)

// mkCap builds a minimal capsule with the given id and replica holders for
// the O18 reconcile-backstop selection tests. Each entry in holders is a
// replica's NodeID.
func mkCap(id string, holders ...string) *capsule.Capsule {
	c := &capsule.Capsule{ID: capsule.CapsuleID(id), ClusterID: "test/dc1/recon"}
	for i, h := range holders {
		c.Replicas = append(c.Replicas, capsule.ReplicaState{
			ReplicaID: capsule.ReplicaID(id + "-r" + string(rune('0'+i))),
			NodeID:    h,
		})
	}
	return c
}

func ids(caps []*capsule.Capsule) []string {
	out := make([]string, len(caps))
	for i, c := range caps {
		out[i] = c.ID.String()
	}
	return out
}

func eqIDs(a []string, b ...string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// TestReconcileSelect_OnlyHeldCapsules verifies the backstop re-announces
// only capsules this node holds a binding for (holder==self), skipping
// capsules bound entirely to other nodes.
func TestReconcileSelect_OnlyHeldCapsules(t *testing.T) {
	h := &CapsuleHandler{nodeID: "self", reconcileBatchSize: 32}
	caps := []*capsule.Capsule{
		mkCap("a", "other"),         // not held -> skipped
		mkCap("b", "other", "self"), // held (second replica) -> selected
		mkCap("c", "self"),          // held -> selected
		mkCap("d"),                  // no replicas -> skipped
	}

	got := ids(h.selectReconcileBatch(caps))
	if !eqIDs(got, "b", "c") {
		t.Fatalf("expected held=[b c], got %v", got)
	}
}

// TestReconcileSelect_RoundRobinBatching verifies the cursor advances across
// ticks so a held set larger than the batch size is swept in order and wraps.
func TestReconcileSelect_RoundRobinBatching(t *testing.T) {
	h := &CapsuleHandler{nodeID: "self", reconcileBatchSize: 2}
	caps := []*capsule.Capsule{
		mkCap("a", "self"),
		mkCap("b", "self"),
		mkCap("c", "self"),
	}

	// Deterministic order is a,b,c (sorted by ID).
	if got := ids(h.selectReconcileBatch(caps)); !eqIDs(got, "a", "b") {
		t.Fatalf("tick1: expected [a b], got %v", got)
	}
	// Cursor now at 2; next batch wraps: c, then a.
	if got := ids(h.selectReconcileBatch(caps)); !eqIDs(got, "c", "a") {
		t.Fatalf("tick2: expected [c a], got %v", got)
	}
	// Cursor now at 1: b, c.
	if got := ids(h.selectReconcileBatch(caps)); !eqIDs(got, "b", "c") {
		t.Fatalf("tick3: expected [b c], got %v", got)
	}
}

// TestReconcileSelect_Empty verifies no selection when nothing is held.
func TestReconcileSelect_Empty(t *testing.T) {
	h := &CapsuleHandler{nodeID: "self", reconcileBatchSize: 4}
	if got := h.selectReconcileBatch([]*capsule.Capsule{mkCap("a", "other")}); got != nil {
		t.Fatalf("expected nil, got %v", ids(got))
	}
	if got := h.selectReconcileBatch(nil); got != nil {
		t.Fatalf("expected nil for empty input, got %v", ids(got))
	}
}

// TestReconcileSelect_BatchSizeClampedToHeld verifies a batch larger than the
// held set returns the whole set and the cursor resets to 0 (no wrap artifact).
func TestReconcileSelect_BatchSizeClampedToHeld(t *testing.T) {
	h := &CapsuleHandler{nodeID: "self", reconcileBatchSize: 10}
	caps := []*capsule.Capsule{mkCap("a", "self"), mkCap("b", "self")}
	if got := ids(h.selectReconcileBatch(caps)); !eqIDs(got, "a", "b") {
		t.Fatalf("expected [a b], got %v", got)
	}
	if h.reconcileCursor != 0 {
		t.Fatalf("cursor should wrap to 0 after sweeping all, got %d", h.reconcileCursor)
	}
}

// TestSleepJitter_ZeroReturnsImmediately verifies jitter=0 does not block and
// a live context yields true.
func TestSleepJitter_ZeroReturnsImmediately(t *testing.T) {
	h := &CapsuleHandler{reconcileJitter: 0}
	done := make(chan bool, 1)
	go func() { done <- h.sleepJitter(context.Background()) }()
	select {
	case ok := <-done:
		if !ok {
			t.Fatal("expected true for live context with zero jitter")
		}
	case <-time.After(time.Second):
		t.Fatal("sleepJitter blocked with zero jitter")
	}
}
