package reservation

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/tareksalem/falak/node/internal/events"
)

// fakeClock is a deterministic, race-safe clock for TTL assertions.
type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func newFakeClock() *fakeClock { return &fakeClock{now: time.Unix(1_700_000_000, 0)} }

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// staticLookup returns fixed resources for every capsule, or unknown when
// known is false.
type staticLookup struct {
	cpu   int32
	mem   int64
	known bool
}

func (l staticLookup) ResourcesFor(string, string) (int32, int64, bool) {
	return l.cpu, l.mem, l.known
}

// perCapsuleLookup returns per-capsule resources, unknown for missing ids.
type perCapsuleLookup map[string]struct {
	cpu int32
	mem int64
}

func (m perCapsuleLookup) ResourcesFor(_ string, capsuleID string) (int32, int64, bool) {
	r, ok := m[capsuleID]
	if !ok {
		return 0, 0, false
	}
	return r.cpu, r.mem, true
}

// newTestTracker builds a started tracker with a barrier that fires after each
// bus event is processed, so tests synchronise without sleeping.
func newTestTracker(t *testing.T, bus events.Bus, clock Clock, lookup CapsuleResourceLookup, opts ...TrackerOption) (*Tracker, <-chan struct{}) {
	t.Helper()
	processed := make(chan struct{}, 256)
	base := []TrackerOption{
		WithClock(clock),
		WithCapsuleResourceLookup(lookup),
		withOnProcessed(func() { processed <- struct{}{} }),
	}
	tr := NewTracker("node-A", bus, append(base, opts...)...)
	tr.Start(context.Background())
	t.Cleanup(tr.Stop)
	return tr, processed
}

// waitProcessed blocks until n bus events have been applied by the loop.
func waitProcessed(t *testing.T, processed <-chan struct{}, n int) {
	t.Helper()
	for i := 0; i < n; i++ {
		select {
		case <-processed:
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for event %d/%d to be processed", i+1, n)
		}
	}
}

func win(capsuleID, replicaID string) events.ElectionWon {
	return events.ElectionWon{BaseEvent: events.NewBaseEvent(), CapsuleID: capsuleID, ReplicaID: replicaID, ClusterPath: "c1"}
}

func TestReserveOnWinDebitsAndReleaseOnRunningRestores(t *testing.T) {
	bus := events.NewBus()
	clock := newFakeClock()
	tr, processed := newTestTracker(t, bus, clock, staticLookup{cpu: 2, mem: 512, known: true})

	if cpu, mem := tr.Reserved(); cpu != 0 || mem != 0 {
		t.Fatalf("expected zero reservation initially, got cpu=%d mem=%d", cpu, mem)
	}

	bus.Publish(win("cap1", "0"))
	waitProcessed(t, processed, 1)

	if cpu, mem := tr.Reserved(); cpu != 2 || mem != 512 {
		t.Fatalf("expected reserved cpu=2 mem=512 after win, got cpu=%d mem=%d", cpu, mem)
	}
	if got := tr.Len(); got != 1 {
		t.Fatalf("expected 1 live reservation, got %d", got)
	}

	// CapsuleRunning carries only the capsule id and means measured load now
	// reflects the container: the reservation must be dropped so headroom is
	// not debited twice.
	bus.Publish(events.CapsuleRunning{BaseEvent: events.NewBaseEvent(), CapsuleID: "cap1"})
	waitProcessed(t, processed, 1)

	if cpu, mem := tr.Reserved(); cpu != 0 || mem != 0 {
		t.Fatalf("expected reservation released on running, got cpu=%d mem=%d", cpu, mem)
	}
}

func TestTTLExpiryReleasesStaleReservation(t *testing.T) {
	bus := events.NewBus()
	clock := newFakeClock()
	tr, processed := newTestTracker(t, bus, clock, staticLookup{cpu: 1, mem: 256, known: true},
		WithTTL(30*time.Second))

	bus.Publish(win("cap1", "0"))
	waitProcessed(t, processed, 1)

	if cpu, _ := tr.Reserved(); cpu != 1 {
		t.Fatalf("expected cpu=1 before expiry, got %d", cpu)
	}

	// Just before the TTL: still held.
	clock.advance(29 * time.Second)
	if cpu, _ := tr.Reserved(); cpu != 1 {
		t.Fatalf("expected reservation still held at 29s, got cpu=%d", cpu)
	}

	// Past the TTL: lazily expired on read (no release event delivered).
	clock.advance(2 * time.Second)
	if cpu, mem := tr.Reserved(); cpu != 0 || mem != 0 {
		t.Fatalf("expected reservation TTL-expired, got cpu=%d mem=%d", cpu, mem)
	}
	if got := tr.Len(); got != 0 {
		t.Fatalf("expected 0 live reservations after expiry, got %d", got)
	}
}

func TestBurstMonotonicallyLowersHeadroom(t *testing.T) {
	bus := events.NewBus()
	clock := newFakeClock()
	// Each distinct capsule requests 1 core / 128 MB.
	lookup := perCapsuleLookup{
		"cap1": {1, 128}, "cap2": {1, 128}, "cap3": {1, 128},
		"cap4": {1, 128}, "cap5": {1, 128},
	}
	tr, processed := newTestTracker(t, bus, clock, lookup)

	prevCPU := int32(0)
	prevMem := int64(0)
	for i, id := range []string{"cap1", "cap2", "cap3", "cap4", "cap5"} {
		bus.Publish(win(id, "0"))
		waitProcessed(t, processed, 1)

		cpu, mem := tr.Reserved()
		// Anti-herding property: the reserved debit strictly grows with each
		// win in the burst, so the Provider's advertised free headroom
		// strictly falls — the node stops looking equally attractive.
		if cpu <= prevCPU {
			t.Fatalf("win %d (%s): reserved cpu did not increase: prev=%d now=%d", i+1, id, prevCPU, cpu)
		}
		if mem <= prevMem {
			t.Fatalf("win %d (%s): reserved mem did not increase: prev=%d now=%d", i+1, id, prevMem, mem)
		}
		prevCPU, prevMem = cpu, mem
	}

	if prevCPU != 5 || prevMem != 640 {
		t.Fatalf("expected total reserved cpu=5 mem=640 after 5 wins, got cpu=%d mem=%d", prevCPU, prevMem)
	}
}

func TestUnassignAndFailureReleaseReservation(t *testing.T) {
	tests := []struct {
		name    string
		release events.Event
	}{
		{"execution_failed", events.CapsuleExecutionFailed{BaseEvent: events.NewBaseEvent(), CapsuleID: "cap1", Reason: "exited"}},
		{"election_lost", events.ElectionLost{BaseEvent: events.NewBaseEvent(), CapsuleID: "cap1", ReplicaID: "0", WinnerNodeID: "node-B"}},
		{"election_yielded", events.ElectionYielded{BaseEvent: events.NewBaseEvent(), CapsuleID: "cap1", ReplicaID: "0", WinnerNodeID: "node-B"}},
		{"withdrawn", events.CapsuleWithdrawn{BaseEvent: events.NewBaseEvent(), CapsuleID: "cap1", Reason: "deleted"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			bus := events.NewBus()
			clock := newFakeClock()
			tr, processed := newTestTracker(t, bus, clock, staticLookup{cpu: 4, mem: 1024, known: true})

			bus.Publish(win("cap1", "0"))
			waitProcessed(t, processed, 1)
			if cpu, _ := tr.Reserved(); cpu != 4 {
				t.Fatalf("expected cpu=4 after win, got %d", cpu)
			}

			bus.Publish(tc.release)
			waitProcessed(t, processed, 1)

			if cpu, mem := tr.Reserved(); cpu != 0 || mem != 0 {
				t.Fatalf("%s: expected reservation released, got cpu=%d mem=%d", tc.name, cpu, mem)
			}
		})
	}
}

func TestUnknownCapsuleReservesNothing(t *testing.T) {
	bus := events.NewBus()
	clock := newFakeClock()
	tr, processed := newTestTracker(t, bus, clock, staticLookup{known: false})

	bus.Publish(win("cap-unknown", "0"))
	waitProcessed(t, processed, 1)

	if cpu, mem := tr.Reserved(); cpu != 0 || mem != 0 {
		t.Fatalf("expected no reservation for unknown capsule, got cpu=%d mem=%d", cpu, mem)
	}
}

func TestReleaseUnknownReplicaIsNoOp(t *testing.T) {
	bus := events.NewBus()
	clock := newFakeClock()
	tr, processed := newTestTracker(t, bus, clock, staticLookup{cpu: 1, mem: 128, known: true})

	// Reserve cap1, then a lost event for a DIFFERENT capsule the node never
	// won must not touch cap1's reservation.
	bus.Publish(win("cap1", "0"))
	waitProcessed(t, processed, 1)

	bus.Publish(events.ElectionLost{BaseEvent: events.NewBaseEvent(), CapsuleID: "cap-other", ReplicaID: "0", WinnerNodeID: "node-B"})
	waitProcessed(t, processed, 1)

	if cpu := func() int32 { c, _ := tr.Reserved(); return c }(); cpu != 1 {
		t.Fatalf("expected cap1 reservation intact, got cpu=%d", cpu)
	}
}
