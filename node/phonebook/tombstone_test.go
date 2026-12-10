package phonebook

import (
	"errors"
	"testing"
	"time"
)

func tombstoneTestBook(t *testing.T, opts ...Option) *Phonebook {
	t.Helper()
	pb, err := Open(t.TempDir()+"/tomb.db", opts...)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = pb.Close() })
	return pb
}

func tombEntry(id string) *Entry {
	return &Entry{
		NodeID:      id,
		ClusterPath: "test/dc1/x",
		Addresses:   []string{"/ip4/127.0.0.1/tcp/1"},
		Status:      NodeStatusEnum.Active(),
		FirstSeen:   time.Now(),
		LastSeen:    time.Now(),
		UpdatedAt:   time.Now(),
	}
}

// TestTombstone_SuppressesAdd verifies a tombstoned node cannot be re-added,
// and that ClearTombstone lifts the suppression.
func TestTombstone_SuppressesAdd(t *testing.T) {
	pb := tombstoneTestBook(t)
	e := tombEntry("nodeD")

	pb.Tombstone(e.NodeID, e.ClusterPath)
	if err := pb.Add(e); !errors.Is(err, ErrNodeTombstoned) {
		t.Fatalf("Add under tombstone: want ErrNodeTombstoned, got %v", err)
	}
	if ok, _ := pb.Exists(e.NodeID, e.ClusterPath); ok {
		t.Fatal("tombstoned node must not be present after suppressed Add")
	}

	pb.ClearTombstone(e.NodeID, e.ClusterPath)
	if err := pb.Add(e); err != nil {
		t.Fatalf("Add after ClearTombstone: %v", err)
	}
	if ok, _ := pb.Exists(e.NodeID, e.ClusterPath); !ok {
		t.Fatal("node should be present after cleared Add")
	}
}

// TestTombstone_Expires verifies the tombstone lifts automatically after the
// grace window.
func TestTombstone_Expires(t *testing.T) {
	pb := tombstoneTestBook(t, WithTombstoneGrace(50*time.Millisecond))
	e := tombEntry("nodeD")

	pb.Tombstone(e.NodeID, e.ClusterPath)
	if err := pb.Add(e); !errors.Is(err, ErrNodeTombstoned) {
		t.Fatalf("want suppressed before expiry, got %v", err)
	}

	time.Sleep(80 * time.Millisecond)
	if err := pb.Add(e); err != nil {
		t.Fatalf("Add after expiry: %v", err)
	}
	if ok, _ := pb.Exists(e.NodeID, e.ClusterPath); !ok {
		t.Fatal("node should be present after tombstone expiry")
	}
}

// TestTombstone_DoesNotSuppressUpdate verifies an existing live entry is still
// updatable while a (separate) tombstone exists — suppression is insert-only.
func TestTombstone_DoesNotSuppressUpdate(t *testing.T) {
	pb := tombstoneTestBook(t)
	e := tombEntry("nodeLive")
	if err := pb.Add(e); err != nil {
		t.Fatalf("initial Add: %v", err)
	}
	// Tombstone a DIFFERENT node; the live entry's Update must be unaffected.
	pb.Tombstone("nodeDead", e.ClusterPath)
	e.Region = "updated"
	if err := pb.Update(e); err != nil {
		t.Fatalf("Update of live entry: %v", err)
	}
}

// TestTombstone_PerClusterPeerKeyed verifies the tombstone is scoped to
// (cluster, node): the same node id in a different cluster is not suppressed.
func TestTombstone_PerClusterPeerKeyed(t *testing.T) {
	pb := tombstoneTestBook(t)
	pb.Tombstone("nodeD", "test/dc1/x")

	other := tombEntry("nodeD")
	other.ClusterPath = "test/dc1/y"
	if err := pb.Add(other); err != nil {
		t.Fatalf("same node id in a different cluster must not be suppressed: %v", err)
	}
}
