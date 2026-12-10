package sync

import (
	"context"
	"testing"
	"time"
)

// TestDeltaSync_PerPeerWatermark is the O1 convergence regression test.
//
// The bug: lastSync was keyed per-cluster and advanced to the responding
// peer's "now" on every sync. The periodic/burst loop round-robins peers, so
// a delta with peer A advanced the `since` later sent to peer C; any member C
// held whose UpdatedAt predated that watermark was silently filtered out of
// the delta and never delivered — the intermittent "expected N got N-1".
//
// Here observer O learns member mA only from A and member mC only from C.
// mC is inserted into C during setup (its UpdatedAt is "now" at insert time),
// then O delta-syncs A first (advancing the old per-cluster watermark past
// mC's timestamp), then delta-syncs C. Under the per-cluster watermark C's
// delta would drop mC; under the per-peer fix C's watermark is independent
// and mC is delivered.
func TestDeltaSync_PerPeerWatermark(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	observer := newSyncNode(t, ctx, "observer")
	peerA := newSyncNode(t, ctx, "peerA")
	peerC := newSyncNode(t, ctx, "peerC")

	// Members each remote peer exclusively knows about. Real hosts so their
	// entries carry decodable peer IDs + dialable addresses.
	memberA := newSyncNode(t, ctx, "memberA")
	memberC := newSyncNode(t, ctx, "memberC")

	// Observer must be able to dial A and C.
	connect(t, ctx, observer, peerA)
	connect(t, ctx, observer, peerC)

	// Observer's own view: itself plus the two peers it will sync from.
	observer.addSelf()
	observer.addMember(peerA)
	observer.addMember(peerC)

	// A's view: itself, the observer (so the server authorises the sync), and
	// memberA — exclusive to A.
	peerA.addSelf()
	peerA.addMember(observer)
	peerA.addMember(memberA)

	// C's view: itself, the observer, and memberC — exclusive to C and
	// inserted BEFORE the first sync, so its UpdatedAt precedes the watermark
	// that a sync with A would otherwise establish.
	peerC.addSelf()
	peerC.addMember(observer)
	peerC.addMember(memberC)

	// Ensure the A-sync's server "now" is strictly after memberC's insert
	// timestamp (UnixMilli granularity), so the old per-cluster watermark
	// would filter memberC out.
	time.Sleep(5 * time.Millisecond)

	// 1) Delta-sync A: advances the (old) per-cluster watermark to A's "now".
	if err := observer.syncer.SyncDeltaFrom(ctx, testCluster, peerA.host.ID()); err != nil {
		t.Fatalf("SyncDeltaFrom(A): %v", err)
	}
	if !observer.exists(memberA.host.ID().String()) {
		t.Fatal("observer should have learned memberA from A")
	}

	// The watermark must be keyed per-peer: A's key set, C's key unset, and
	// NO bare per-cluster key (a revert to per-cluster keying fails here).
	observer.syncer.lastSyncMu.RLock()
	_, hasA := observer.syncer.lastSync[lastSyncKey(testCluster, peerA.host.ID().String())]
	_, hasC := observer.syncer.lastSync[lastSyncKey(testCluster, peerC.host.ID().String())]
	_, hasBareCluster := observer.syncer.lastSync[testCluster]
	observer.syncer.lastSyncMu.RUnlock()
	if !hasA {
		t.Error("expected a per-peer watermark for A after syncing A")
	}
	if hasC {
		t.Error("C's watermark must not be set by a sync with A")
	}
	if hasBareCluster {
		t.Error("per-cluster watermark key must not exist (regression: per-cluster keying)")
	}

	// 2) Delta-sync C: with the fix C's watermark is independent, so memberC
	// is delivered despite its UpdatedAt predating the A-sync watermark.
	if err := observer.syncer.SyncDeltaFrom(ctx, testCluster, peerC.host.ID()); err != nil {
		t.Fatalf("SyncDeltaFrom(C): %v", err)
	}
	if !observer.exists(memberC.host.ID().String()) {
		t.Fatal("observer should have learned memberC from C (per-cluster watermark would have dropped it)")
	}
}
