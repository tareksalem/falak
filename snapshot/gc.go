package snapshot

import (
	"context"
	"math/rand"
	"sync"
	"time"

	"go.uber.org/zap"
)

// Default GC tuning. The collector is the piece that makes the store's
// EvictExpired / EvictOverCap primitives actually run: without it snapshots
// accumulate on disk unbounded. See .claude/plans (M1 snapshot GC item).
const (
	// DefaultGCInterval is how often the collector sweeps for expired and
	// over-cap snapshots. Snapshots are large (CRIU archives) but slow to
	// turn over, so a few-minute cadence bounds disk without churn.
	DefaultGCInterval = 5 * time.Minute

	// DefaultGCMaxPerCapsule is the node-level cap on retained snapshot tags
	// per capsule, matching the documented per-capsule default. In-use and
	// pinned-standby records are always protected and never counted.
	DefaultGCMaxPerCapsule = 3

	// DefaultGCJitter is the maximum random delay applied before each sweep,
	// desynchronising nodes so a cluster does not GC in lockstep.
	DefaultGCJitter = 30 * time.Second
)

// Collector periodically reclaims snapshot disk space: it evicts TTL-expired
// records (store.EvictExpired) and trims each capsule back to the per-capsule
// cap (store.EvictOverCap), deleting the on-disk archive for every reclaimed
// record. In-use and pinned-standby snapshots are protected by the store's
// eviction queries, so the collector never drops a snapshot a container is
// running from or a standby copy the cluster needs for its replication factor.
//
// Safe for a single owner; Start launches one goroutine, Stop cancels and
// waits for it.
type Collector struct {
	store         *Store
	interval      time.Duration
	maxPerCapsule int
	jitter        time.Duration
	logger        *zap.Logger

	cancel context.CancelFunc
	wg     sync.WaitGroup
}

// CollectorOption configures a Collector.
type CollectorOption func(*Collector)

// WithGCInterval sets the sweep cadence. Non-positive values are ignored and
// the default (DefaultGCInterval) is kept.
func WithGCInterval(d time.Duration) CollectorOption {
	return func(c *Collector) {
		if d > 0 {
			c.interval = d
		}
	}
}

// WithGCMaxPerCapsule sets the per-capsule retention cap. A non-positive
// value DISABLES the over-cap pass (TTL eviction still runs), letting an
// operator rely on TTL alone.
func WithGCMaxPerCapsule(n int) CollectorOption {
	return func(c *Collector) {
		c.maxPerCapsule = n
	}
}

// WithGCJitter sets the maximum random pre-sweep delay. Zero is allowed (no
// jitter — deterministic, useful in tests); negative values are ignored and
// the default (DefaultGCJitter) is kept.
func WithGCJitter(d time.Duration) CollectorOption {
	return func(c *Collector) {
		if d >= 0 {
			c.jitter = d
		}
	}
}

// WithGCLogger sets the collector's logger.
func WithGCLogger(l *zap.Logger) CollectorOption {
	return func(c *Collector) {
		if l != nil {
			c.logger = l
		}
	}
}

// NewCollector builds a snapshot GC collector over the given store.
func NewCollector(store *Store, opts ...CollectorOption) *Collector {
	c := &Collector{
		store:         store,
		interval:      DefaultGCInterval,
		maxPerCapsule: DefaultGCMaxPerCapsule,
		jitter:        DefaultGCJitter,
		logger:        zap.NewNop(),
	}
	for _, opt := range opts {
		opt(c)
	}
	return c
}

// Start launches the periodic sweep goroutine. It returns immediately; the
// goroutine runs until the context is cancelled or Stop is called.
func (c *Collector) Start(parent context.Context) {
	ctx, cancel := context.WithCancel(parent)
	c.cancel = cancel

	ticker := time.NewTicker(c.interval)
	c.wg.Add(1)
	go func() {
		defer c.wg.Done()
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if !c.sleepJitter(ctx) {
					return
				}
				c.RunOnce()
			}
		}
	}()
}

// Stop cancels the sweep goroutine and waits for it to exit.
func (c *Collector) Stop() {
	if c.cancel != nil {
		c.cancel()
	}
	c.wg.Wait()
}

// sleepJitter waits a uniform random delay in [0, jitter) unless the context
// is cancelled. Returns false if cancelled (caller should exit).
func (c *Collector) sleepJitter(ctx context.Context) bool {
	if c.jitter <= 0 {
		return ctx.Err() == nil
	}
	t := time.NewTimer(time.Duration(rand.Int63n(int64(c.jitter))))
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// RunOnce performs a single GC sweep: TTL eviction across all capsules, then
// over-cap trimming per capsule. Exported so the daemon or a test can force a
// sweep. Each reclaimed record's on-disk archive is removed. Returns the
// total number of records reclaimed.
func (c *Collector) RunOnce() int {
	reclaimed := 0

	expired, err := c.store.EvictExpired()
	if err != nil {
		c.logger.Warn("snapshot GC: evict expired failed", zap.Error(err))
	}
	for _, rec := range expired {
		c.removeArchive(rec)
		reclaimed++
	}

	if c.maxPerCapsule > 0 {
		ids, err := c.store.ListCapsuleIDs()
		if err != nil {
			c.logger.Warn("snapshot GC: list capsules failed", zap.Error(err))
		}
		for _, id := range ids {
			over, err := c.store.EvictOverCap(id, c.maxPerCapsule)
			if err != nil {
				c.logger.Warn("snapshot GC: evict over-cap failed",
					zap.String("capsule_id", id), zap.Error(err))
				continue
			}
			for _, rec := range over {
				c.removeArchive(rec)
				reclaimed++
			}
		}
	}

	if reclaimed > 0 {
		c.logger.Info("snapshot GC: reclaimed snapshots", zap.Int("count", reclaimed))
	}
	return reclaimed
}

// removeArchive deletes the on-disk archive directory for an evicted record.
// The store only removes metadata rows; disk reclamation is the caller's job.
func (c *Collector) removeArchive(rec Record) {
	if err := c.store.RemoveDir(rec.CapsuleID, rec.Tag); err != nil {
		c.logger.Warn("snapshot GC: remove archive failed",
			zap.String("capsule_id", rec.CapsuleID),
			zap.String("tag", rec.Tag),
			zap.Error(err))
	}
}
