package snapshot

import (
	"context"
	"os"
	"testing"
	"time"
)

// putWithDir inserts a record and creates its on-disk archive dir so GC
// reclamation can be observed via the directory disappearing.
func putWithDir(t *testing.T, s *Store, rec Record) {
	t.Helper()
	rec.Path = s.SnapshotPath(rec.CapsuleID, rec.Tag)
	if err := s.EnsureDir(rec.CapsuleID, rec.Tag); err != nil {
		t.Fatalf("EnsureDir: %v", err)
	}
	if err := s.Put(rec); err != nil {
		t.Fatalf("Put: %v", err)
	}
}

func dirExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// TestGC_EvictsExpiredAndRemovesArchive verifies the TTL pass reclaims an
// expired record's metadata AND its on-disk archive, while a fresh record is
// left intact.
func TestGC_EvictsExpiredAndRemovesArchive(t *testing.T) {
	s, _ := tempStore(t)
	now := time.Now()

	// Expired: last accessed 2h ago, TTL 1h.
	putWithDir(t, s, Record{CapsuleID: "cap1", Tag: "old", CreatedAt: now.Add(-3 * time.Hour), LastAccessed: now.Add(-2 * time.Hour), TTL: time.Hour})
	// Fresh: TTL 72h.
	putWithDir(t, s, Record{CapsuleID: "cap1", Tag: "new", CreatedAt: now, LastAccessed: now, TTL: 72 * time.Hour})

	oldPath := s.SnapshotPath("cap1", "old")
	newPath := s.SnapshotPath("cap1", "new")

	c := NewCollector(s, WithGCMaxPerCapsule(0)) // TTL pass only
	if n := c.RunOnce(); n != 1 {
		t.Fatalf("expected 1 reclaimed, got %d", n)
	}
	if got, _ := s.Get("cap1", "old"); got != nil {
		t.Error("expired record should be gone from store")
	}
	if dirExists(oldPath) {
		t.Error("expired archive dir should be removed")
	}
	if got, _ := s.Get("cap1", "new"); got == nil {
		t.Error("fresh record should remain")
	}
	if !dirExists(newPath) {
		t.Error("fresh archive dir should remain")
	}
}

// TestGC_OverCapTrimsAndProtects verifies the over-cap pass trims a capsule
// to maxPerCapsule, evicting the oldest, while protecting in-use and pinned
// standby records (which do not count against the cap).
func TestGC_OverCapTrimsAndProtects(t *testing.T) {
	s, _ := tempStore(t)
	now := time.Now()

	// 4 unprotected records (long TTL so the TTL pass does not touch them).
	for i, tag := range []string{"v1", "v2", "v3", "v4"} {
		putWithDir(t, s, Record{
			CapsuleID: "cap1", Tag: tag,
			CreatedAt:    now.Add(time.Duration(i) * time.Hour), // v4 newest
			LastAccessed: now, TTL: 72 * time.Hour,
		})
	}
	// A pinned standby and an in-use record: both protected, neither counts.
	putWithDir(t, s, Record{CapsuleID: "cap1", Tag: "standby", CreatedAt: now.Add(-time.Hour), LastAccessed: now, TTL: 72 * time.Hour, Pinned: true})
	putWithDir(t, s, Record{CapsuleID: "cap1", Tag: "running", CreatedAt: now.Add(-2 * time.Hour), LastAccessed: now, TTL: 72 * time.Hour, InUse: true})

	c := NewCollector(s, WithGCMaxPerCapsule(2))
	c.RunOnce()

	// Cap 2 over 4 unprotected newest-first {v4,v3,v2,v1} keeps v4,v3; evicts v2,v1.
	for _, keep := range []string{"v4", "v3", "standby", "running"} {
		if got, _ := s.Get("cap1", keep); got == nil {
			t.Errorf("%s should be kept", keep)
		}
	}
	for _, gone := range []string{"v2", "v1"} {
		if got, _ := s.Get("cap1", gone); got != nil {
			t.Errorf("%s should be evicted over cap", gone)
		}
		if dirExists(s.SnapshotPath("cap1", gone)) {
			t.Errorf("%s archive dir should be removed", gone)
		}
	}
}

// TestGC_OverCapDisabled verifies maxPerCapsule<=0 skips the over-cap pass so
// an operator can rely on TTL alone.
func TestGC_OverCapDisabled(t *testing.T) {
	s, _ := tempStore(t)
	now := time.Now()
	for _, tag := range []string{"v1", "v2", "v3", "v4", "v5"} {
		putWithDir(t, s, Record{CapsuleID: "cap1", Tag: tag, CreatedAt: now, LastAccessed: now, TTL: 72 * time.Hour})
	}
	c := NewCollector(s, WithGCMaxPerCapsule(0))
	if n := c.RunOnce(); n != 0 {
		t.Fatalf("expected 0 reclaimed with over-cap disabled, got %d", n)
	}
	if list, _ := s.ListByCapsule("cap1"); len(list) != 5 {
		t.Fatalf("expected all 5 kept, got %d", len(list))
	}
}

// TestGC_ListCapsuleIDs verifies the distinct-capsule enumeration the
// over-cap pass relies on.
func TestGC_ListCapsuleIDs(t *testing.T) {
	s, _ := tempStore(t)
	now := time.Now()
	s.Put(Record{CapsuleID: "a", Tag: "v1", Path: "/a", CreatedAt: now, LastAccessed: now, TTL: time.Hour})
	s.Put(Record{CapsuleID: "a", Tag: "v2", Path: "/a2", CreatedAt: now, LastAccessed: now, TTL: time.Hour})
	s.Put(Record{CapsuleID: "b", Tag: "v1", Path: "/b", CreatedAt: now, LastAccessed: now, TTL: time.Hour})

	ids, err := s.ListCapsuleIDs()
	if err != nil {
		t.Fatalf("ListCapsuleIDs: %v", err)
	}
	if len(ids) != 2 {
		t.Fatalf("expected 2 distinct capsule ids, got %d: %v", len(ids), ids)
	}
}

// TestGC_StartStop verifies the collector runs at least one sweep on a short
// interval and shuts down cleanly.
func TestGC_StartStop(t *testing.T) {
	s, _ := tempStore(t)
	now := time.Now()
	putWithDir(t, s, Record{CapsuleID: "cap1", Tag: "old", CreatedAt: now.Add(-3 * time.Hour), LastAccessed: now.Add(-2 * time.Hour), TTL: time.Hour})

	c := NewCollector(s, WithGCInterval(20*time.Millisecond), WithGCJitter(0), WithGCMaxPerCapsule(0))
	c.Start(context.Background())
	defer c.Stop()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if got, _ := s.Get("cap1", "old"); got == nil {
			return // swept
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("collector did not reclaim the expired record within 2s")
}

// TestGC_SleepJitterZero verifies zero jitter does not block.
func TestGC_SleepJitterZero(t *testing.T) {
	c := NewCollector(nil, WithGCJitter(0))
	done := make(chan bool, 1)
	go func() { done <- c.sleepJitter(context.Background()) }()
	select {
	case ok := <-done:
		if !ok {
			t.Fatal("expected true for live context")
		}
	case <-time.After(time.Second):
		t.Fatal("sleepJitter blocked with zero jitter")
	}
}
