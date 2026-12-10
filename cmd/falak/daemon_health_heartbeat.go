package main

import (
	"context"
	"sort"
	"time"

	"go.uber.org/zap"

	"github.com/tareksalem/falak/node"
	"github.com/tareksalem/falak/node/phonebook"
)

// startHealthHeartbeat runs a goroutine that emits one INFO log per
// interval summarizing cluster health per joined cluster. Disabled when
// interval <= 0. Returns immediately; the goroutine exits when ctx is
// cancelled (daemon shutdown).
//
// Output shape:
//   INFO  health.heartbeat  cluster=us-east/dc1/prod total=5 active=4 pending=0 suspected=1 quarantined=0 failed=0 departed=0
//
// Intentionally additive — no behavior change, just observability
// (Bug #19).
func startHealthHeartbeat(ctx context.Context, n *node.Node, interval time.Duration, logger *zap.Logger) {
	if interval <= 0 {
		return
	}
	go runHealthHeartbeat(ctx, n, interval, logger.Named("health.heartbeat"))
}

func runHealthHeartbeat(ctx context.Context, n *node.Node, interval time.Duration, logger *zap.Logger) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	logger.Info("health heartbeat started", zap.Duration("interval", interval))

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			emitHealthHeartbeat(n, logger)
		}
	}
}

// emitHealthHeartbeat snapshots the phonebook once and logs a per-cluster
// summary. Uses ZeroAlloc-friendly counters; we accept the O(clusters *
// entries) cost since this only runs on the heartbeat tick.
func emitHealthHeartbeat(n *node.Node, logger *zap.Logger) {
	pb := n.Phonebook()
	if pb == nil {
		return
	}
	clusters := n.JoinedClusters()
	if len(clusters) == 0 {
		logger.Info("cluster health snapshot", zap.Int("clusters", 0))
		return
	}
	sort.Strings(clusters)
	for _, cluster := range clusters {
		entries, err := pb.GetByCluster(cluster)
		if err != nil {
			logger.Warn("failed to read phonebook for heartbeat",
				zap.String("cluster", cluster),
				zap.Error(err))
			continue
		}
		var active, pending, suspected, quarantined, failed, departed int
		for _, e := range entries {
			switch e.Status {
			case phonebook.NodeStatusEnum.Active():
				active++
			case phonebook.NodeStatusEnum.PendingAuth():
				pending++
			case phonebook.NodeStatusEnum.Suspected():
				suspected++
			case phonebook.NodeStatusEnum.Quarantined():
				quarantined++
			case phonebook.NodeStatusEnum.Failed():
				failed++
			case phonebook.NodeStatusEnum.Departed():
				departed++
			}
		}
		logger.Info("cluster health snapshot",
			zap.String("cluster", cluster),
			zap.Int("total", len(entries)),
			zap.Int("active", active),
			zap.Int("pending", pending),
			zap.Int("suspected", suspected),
			zap.Int("quarantined", quarantined),
			zap.Int("failed", failed),
			zap.Int("departed", departed),
		)
	}
}
