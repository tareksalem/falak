package node

import (
	"context"
	"testing"

	"go.uber.org/zap"

	"github.com/tareksalem/falak/capsule"
	"github.com/tareksalem/falak/capsule/enums"
)

// TestWinElectionWithBinding_RecordsBindingIndependentOfMirror verifies the O17
// ordering in electionLifecycleAdapter.WinElectionWithBinding: the durable
// per-replica binding (AssignReplica) is recorded FIRST and does not depend on
// the redundant handleElectionWon mirror subscriber (which is not running in
// this test). The capsule-FSM advance is best-effort — the first replica
// advances Electing→Assigned, a second replica's advance is a redundant no-op
// (returns nil) yet its binding is still recorded.
func TestWinElectionWithBinding_RecordsBindingIndependentOfMirror(t *testing.T) {
	mgr := capsule.NewManager()
	adapter := &electionLifecycleAdapter{manager: mgr, logger: zap.NewNop()}

	c, err := mgr.Create(context.Background(), "test/dc1/cluster", capsule.CapsuleSpec{
		Name: "bind-app", Image: "img", Orbit: "api",
	})
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}
	// Create auto-announces; move to Electing so the first win is a legal
	// advance.
	if err := mgr.StartElection(c.ID); err != nil {
		t.Fatalf("StartElection failed: %v", err)
	}

	// First replica: legal advance Electing -> Assigned + binding.
	if err := adapter.WinElectionWithBinding(c.ID, capsule.ReplicaID("0"), "node-a", 1, 80.0, 0); err != nil {
		t.Fatalf("first WinElectionWithBinding failed: %v", err)
	}
	if got, _ := mgr.Status(c.ID); got != enums.CapsuleStatusEnum.Assigned() {
		t.Fatalf("expected Assigned after first win, got %s", got)
	}

	// Second replica: FSM advance is a redundant no-op (already Assigned), yet
	// the binding must still be recorded. No mirror subscriber is running, so
	// this proves the binding is durable independent of handleElectionWon.
	if err := adapter.WinElectionWithBinding(c.ID, capsule.ReplicaID("1"), "node-b", 1, 80.0, 0); err != nil {
		t.Fatalf("second WinElectionWithBinding should be nil (redundant advance), got %v", err)
	}
	if got, _ := mgr.Status(c.ID); got != enums.CapsuleStatusEnum.Assigned() {
		t.Errorf("capsule should remain Assigned, got %s", got)
	}

	stored := mgr.Get(c.ID)
	if len(stored.Replicas) != 2 {
		t.Fatalf("expected 2 bindings recorded, got %d", len(stored.Replicas))
	}
	want := map[capsule.ReplicaID]string{"0": "node-a", "1": "node-b"}
	for _, r := range stored.Replicas {
		if want[r.ReplicaID] != r.NodeID {
			t.Errorf("binding %s = %q, want %q", r.ReplicaID, r.NodeID, want[r.ReplicaID])
		}
	}
}

// TestWinElectionWithBinding_AssignReplicaErrorPropagates verifies that when the
// durable binding cannot be recorded (AssignReplica error), that error
// propagates and the capsule-FSM advance is never attempted — the binding is
// the source of truth, so its failure is fatal to the call.
func TestWinElectionWithBinding_AssignReplicaErrorPropagates(t *testing.T) {
	mgr := capsule.NewManager()
	adapter := &electionLifecycleAdapter{manager: mgr, logger: zap.NewNop()}

	// The capsule does not exist -> AssignReplica returns "capsule not found".
	unknown := capsule.NewCapsuleID()
	if err := adapter.WinElectionWithBinding(unknown, capsule.ReplicaID("0"), "node-a", 1, 80.0, 0); err == nil {
		t.Error("expected AssignReplica error to propagate for unknown capsule, got nil")
	}
}
