package sync

import (
	"context"
	"testing"
	"time"

	"github.com/tareksalem/falak/node/internal/events"
)

// TestTombstone_SuppressesAntiEntropyResurrection is the ghost-node regression
// test. A dead node D is tombstoned on the observer (as the SWIM death path
// does). A lagging peer A still holds D and serves it on sync. The observer
// must NOT resurrect D from that anti-entropy sync. Then a MemberAdmitted for
// D (a legitimate rejoin, voucher path) clears the tombstone and D is admitted.
func TestTombstone_SuppressesAntiEntropyResurrection(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	observer := newSyncNode(t, ctx, "observer")
	peerA := newSyncNode(t, ctx, "peerA")
	dead := newSyncNode(t, ctx, "dead") // only its identity/addrs are used

	connect(t, ctx, observer, peerA)

	// Observer: itself + A (so it can sync A).
	observer.addSelf()
	observer.addMember(peerA)

	// A is lagging: it still lists the dead node D (and the observer, for the
	// server-side auth gate).
	peerA.addSelf()
	peerA.addMember(observer)
	peerA.addMember(dead)

	deadID := dead.host.ID().String()

	// Observer SWIM-removes D and arms the tombstone (what health/monitor does).
	_ = observer.phonebook.Remove(deadID, testCluster)
	observer.phonebook.Tombstone(deadID, testCluster)

	// Anti-entropy: a full sync from A, which still serves D.
	if err := observer.syncer.SyncFrom(ctx, testCluster, peerA.host.ID()); err != nil {
		t.Fatalf("SyncFrom(A): %v", err)
	}
	if observer.exists(deadID) {
		t.Fatal("ghost resurrected: tombstoned dead node was re-added from anti-entropy sync")
	}

	// Legitimate rejoin: MemberAdmitted for D on the observer's (voucher) bus
	// clears the tombstone; a subsequent sync then admits D.
	observer.bus.Publish(events.MemberAdmitted{
		BaseEvent:   events.NewBaseEvent(),
		ClusterPath: testCluster,
		NewMember:   events.MemberInfo{NodeID: deadID, Addresses: nil},
	})

	// The clear is handled by the memberAdmittedLoop goroutine; poll a re-sync
	// until D is admitted (or fail).
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		_ = observer.syncer.SyncFrom(ctx, testCluster, peerA.host.ID())
		if observer.exists(deadID) {
			return // rejoin admitted after tombstone clear
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("rejoin not admitted: tombstone was not cleared by MemberAdmitted")
}
