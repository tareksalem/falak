package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"

	apigrpc "github.com/tareksalem/falak/api/grpc"
	"github.com/tareksalem/falak/config"
	"github.com/tareksalem/falak/election/gravity"
	"github.com/tareksalem/falak/falak/internal"
	"github.com/tareksalem/falak/node"
	"github.com/tareksalem/falak/node/auth/certs"
	podmanrt "github.com/tareksalem/falak/runtime/podman"
)

// daemonStartFlags collects every flag the `falak daemon start` subcommand
// understands. It mirrors the historical `falakd` CLI surface so existing
// scripts can be migrated by replacing `falakd` with `falak daemon start`.
type daemonStartFlags struct {
	configFile      string
	schemaDir       string
	name            string
	region          string
	datacenter      string
	port            int
	listenAddr      string
	dataDir         string
	logLevel        string
	clusterPath     string
	psk             string
	bootstrapPeers  string
	caCertPath      string
	caKeyPath       string
	nodeCertPath    string
	nodeKeyPath     string
	forceRejectAuth bool
	pidFile         string

	// API server (gRPC + HTTP multiplex on one port).
	apiListen       string
	apiDisable      bool
	drainTimeout    time.Duration
	healthHeartbeat time.Duration

	// API security (M2): TLS + bearer-token authz + mutation audit.
	// Off by default (plaintext, unauthenticated) for the local/dev flow.
	// Requires --cluster (keys are derived from the cluster PSK).
	apiSecure         bool
	apiSecureExplicit bool // true when --api-secure was set on the CLI (vs. defaulted)
	apiTLSSANs        []string
	apiBootstrapTTL   time.Duration

	// Container runtime. The daemon constructs a Podman backend by
	// default so capsules actually start. Disable for headless /
	// control-plane-only deployments (mesh + API without execution).
	runtimeDisable bool
	runtimeSocket  string
}

// daemonStartCmd builds the `falak daemon start` cobra command. The flag
// surface matches the historical `falakd` binary (which is being removed)
// so the migration is a 1:1 command-line rewrite.
func daemonStartCmd() *cobra.Command {
	var f daemonStartFlags
	cmd := &cobra.Command{
		Use:   "start",
		Short: "Start the Falak daemon (replaces the historical falakd binary)",
		Long: `Start the Falak node daemon.

Examples:
  falak daemon start --name=node1 --port=4001 --cluster=us-east/dc1/prod --psk=$PSK
  falak daemon start --config=falak.cue
`,
		RunE: func(cmd *cobra.Command, args []string) error {
			f.apiSecureExplicit = cmd.Flags().Changed("api-secure")
			return runDaemon(cmd.Context(), &f)
		},
	}

	cmd.Flags().StringVar(&f.configFile, "config", "", "Path to CUE configuration file (overrides per-flag cluster config)")
	cmd.Flags().StringVar(&f.schemaDir, "schema-dir", "", "Path to directory containing falak.cue schema (optional, for validation)")
	cmd.Flags().StringVar(&f.name, "name", "", "Node name (used for deterministic peer ID and data directory)")
	cmd.Flags().StringVar(&f.region, "region", "default", "Node region")
	cmd.Flags().StringVar(&f.datacenter, "datacenter", "default", "Node datacenter")
	cmd.Flags().IntVar(&f.port, "port", 0, "TCP port to listen on (0 = random)")
	cmd.Flags().StringVar(&f.listenAddr, "listen", "", "Listen address (multiaddr format; overrides --port)")
	cmd.Flags().StringVar(&f.dataDir, "data-dir", "", "Data directory (default: ~/.local/share/falak/<name> on Linux)")
	cmd.Flags().StringVar(&f.logLevel, "log-level", "info", "Log level (debug, info, warn, error)")
	cmd.Flags().StringVar(&f.clusterPath, "cluster", "", "Cluster path to join (e.g., us-east/dc1/prod)")
	cmd.Flags().StringVar(&f.psk, "psk", "", "Pre-shared key for cluster authentication")
	cmd.Flags().StringVar(&f.bootstrapPeers, "bootstrap", "", "Comma-separated list of bootstrap peer multiaddrs")
	cmd.Flags().StringVar(&f.caCertPath, "ca-cert", "", "Path to CA certificate for external PKI mode (PEM)")
	cmd.Flags().StringVar(&f.caKeyPath, "ca-key", "", "Path to CA private key for external PKI mode (PEM, enables voucher signing)")
	cmd.Flags().StringVar(&f.nodeCertPath, "node-cert", "", "Path to pre-signed node certificate (PEM)")
	cmd.Flags().StringVar(&f.nodeKeyPath, "node-key", "", "Path to node private key (PEM)")
	cmd.Flags().BoolVar(&f.forceRejectAuth, "force-reject-auth", false, "Force rejection of all incoming auth announcements (testing)")
	cmd.Flags().StringVar(&f.pidFile, "pidfile", "", "Path to write the daemon's PID (default: <data-dir>/falak.pid)")
	cmd.Flags().StringVar(&f.apiListen, "api-listen", "127.0.0.1:9090", "API server listen address (gRPC+HTTP multiplexed). Defaults to loopback-only; use 0.0.0.0:9090 to expose it (pair with --api-secure). Empty or --api-disable to disable.")
	cmd.Flags().BoolVar(&f.apiDisable, "api-disable", false, "Disable the API server entirely (control-plane only)")
	cmd.Flags().BoolVar(&f.apiSecure, "api-secure", true, "API security (TLS + bearer-token authz + mutation audit), ON by default when --cluster is joined. Mints a bootstrap-admin token to <data-dir>/bootstrap-admin.token and publishes the CA cert so the local CLI auto-connects. Use --api-secure=false for plaintext.")
	cmd.Flags().StringSliceVar(&f.apiTLSSANs, "api-tls-san", nil, "Extra DNS SANs to add to the API server TLS certificate (localhost + loopback IPs are always included). Repeatable.")
	cmd.Flags().DurationVar(&f.apiBootstrapTTL, "api-bootstrap-ttl", 0, "Lifetime of the minted bootstrap-admin token. 0 = non-expiring (rotate manually).")
	cmd.Flags().DurationVar(&f.drainTimeout, "drain-timeout", 3*time.Second, "On SIGTERM/SIGINT, wait this long for the departure broadcast to reach peers before exiting.")
	cmd.Flags().DurationVar(&f.healthHeartbeat, "health-heartbeat", 0, "If >0, emit one INFO log per interval summarizing cluster health (active/pending/suspected/quarantined counts per cluster). Disabled by default.")
	cmd.Flags().BoolVar(&f.runtimeDisable, "runtime-disable", false, "Skip container runtime wiring (capsules will get elected but never start). Use for control-plane-only deployments.")
	cmd.Flags().StringVar(&f.runtimeSocket, "runtime-socket", "", "Path to the Podman unix socket. Empty = autodetect (rootless XDG_RUNTIME_DIR then rootful /run/podman/podman.sock).")
	return cmd
}

// daemonStopCmd sends SIGTERM to the PID recorded in the daemon's pidfile
// and waits up to 10s for the process to exit. If no pidfile exists the
// command exits with a clear error so operators can correct the path.
func daemonStopCmd() *cobra.Command {
	var pidFile string
	cmd := &cobra.Command{
		Use:   "stop",
		Short: "Stop the local Falak daemon",
		RunE: func(cmd *cobra.Command, args []string) error {
			return stopDaemon(pidFile)
		},
	}
	cmd.Flags().StringVar(&pidFile, "pidfile", "", "Pidfile path (default: looks for ~/.local/share/falak/*/falak.pid)")
	return cmd
}

// daemonStatusCmd inspects the pidfile (if present) and reports whether
// the daemon is running. Exit code is 0 when running, 3 when not running,
// 4 when the pidfile is missing.
func daemonStatusCmd() *cobra.Command {
	var pidFile string
	cmd := &cobra.Command{
		Use:   "status",
		Short: "Show daemon status",
		RunE: func(cmd *cobra.Command, args []string) error {
			return statusDaemon(pidFile)
		},
	}
	cmd.Flags().StringVar(&pidFile, "pidfile", "", "Pidfile path (default: looks for ~/.local/share/falak/*/falak.pid)")
	return cmd
}

// runDaemon starts the node daemon. Equivalent to the historical falakd
// main(): builds the logger, constructs the node, optionally joins a
// cluster, writes the pidfile, and blocks until SIGINT/SIGTERM.
func runDaemon(ctx context.Context, f *daemonStartFlags) error {
	// Config-file path: load CUE, run multi-cluster.
	if f.configFile != "" {
		return runDaemonFromConfig(ctx, f.configFile, f.schemaDir, f.forceRejectAuth, f.pidFile, f.apiListen, f.apiDisable, f.drainTimeout, f.healthHeartbeat, f.runtimeDisable, f.runtimeSocket)
	}

	logger, err := setupLogger(f.logLevel)
	if err != nil {
		return fmt.Errorf("failed to setup logger: %w", err)
	}
	defer logger.Sync()

	opts := []node.Option{
		node.WithLogger(logger),
		node.WithRegion(f.region),
		node.WithDatacenter(f.datacenter),
	}
	if f.name != "" {
		opts = append(opts, node.WithName(f.name))
	}

	listen := f.listenAddr
	if listen == "" {
		listen = fmt.Sprintf("/ip4/0.0.0.0/tcp/%d", f.port)
	}
	opts = append(opts, node.WithListenAddrs(listen))

	if f.dataDir != "" {
		opts = append(opts, node.WithDataDir(f.dataDir))
	}
	if f.forceRejectAuth {
		opts = append(opts, node.WithRejectAllAuth(true))
		logger.Warn("TESTING MODE: force-reject-auth enabled — all incoming auth will be rejected")
	}

	// Wire the container runtime so capsule placement actually starts
	// containers. Without it, node.initializeRuntimeHandler is skipped
	// and elections succeed but capsules stay at "assigned" forever.
	// --runtime-disable opts out for control-plane-only deployments.
	if !f.runtimeDisable {
		podmanOpts := []podmanrt.Option{
			podmanrt.WithLogger(logger.Named("runtime.podman")),
		}
		if f.runtimeSocket != "" {
			podmanOpts = append(podmanOpts, podmanrt.WithSocketPath(f.runtimeSocket))
		}
		rt := podmanrt.New(podmanOpts...)
		opts = append(opts, node.WithRuntime(rt))
		logger.Info("podman runtime wired", zap.String("socket", f.runtimeSocket))
	} else {
		logger.Warn("runtime disabled — capsules will be elected but never start")
	}

	n := node.New(opts...)

	logger.Info("starting falak daemon")
	if err := n.Start(); err != nil {
		return fmt.Errorf("failed to start node: %w", err)
	}

	// Ensure the libp2p host, SQLite stores, and subsystem goroutines
	// are unwound on every error path between here and the signal wait
	// (e.g. API server bind failure, pidfile race). The defer is a
	// no-op once shutdownNode has already run on the SIGTERM path
	// because Node.Stop is idempotent.
	defer func() {
		if n.State() != node.NodeStateEnum.Stopped() {
			_ = n.Stop()
		}
	}()

	logger.Info("node started",
		zap.String("id", n.ID().String()),
		zap.String("name", n.Name()),
		zap.String("dataDir", n.DataDir()),
		zap.Strings("addrs", n.Addrs()))

	// Resolve the API security posture. Secure (TLS + token authz + audit) is
	// the DEFAULT, but it needs cluster keys (derived from the PSK at join), so
	// it only engages when a --cluster is joined. Without a cluster we cannot
	// derive keys: an explicit --api-secure is an error; the default silently
	// downgrades to plaintext on loopback (the safe-default bind still applies).
	secure := f.apiSecure && f.clusterPath != ""
	if f.apiSecure && f.clusterPath == "" {
		if f.apiSecureExplicit {
			return errors.New("--api-secure requires --cluster (TLS + token keys are derived from the cluster PSK)")
		}
		logger.Info("API security off: no --cluster joined, serving plaintext on loopback " +
			"(secure-by-default needs a cluster PSK to derive TLS + token keys)")
	}

	// API server (gRPC + HTTP on one port). Disabled when --api-disable
	// is set or --api-listen is empty. In plaintext mode it comes up now,
	// before the cluster join, so the control surface is available early.
	// In secure mode it is deferred until after the join (below) because
	// the TLS CA and token-signing keys are derived from the cluster PSK.
	var apiSrv *apigrpc.Server
	defer func() {
		if apiSrv != nil {
			apiSrv.Stop()
			unregisterLocalDaemon(n.Name(), logger)
		}
	}()
	bringUpAPI := func(sec *apiSecurityConfig) error {
		srv, err := startAPIServer(ctx, n, f.apiListen, f.apiDisable, logger, sec)
		if err != nil {
			return err
		}
		if srv != nil {
			apiSrv = srv
			registerLocalDaemon(n, srv.Addr(), sec, logger)
		}
		return nil
	}
	// Plaintext comes up now (before join); secure is deferred until after the
	// join below, when the cluster keys exist.
	if !secure {
		if err := bringUpAPI(nil); err != nil {
			return err
		}
	}

	// Optional periodic cluster-health heartbeat for operators (Bug #19).
	// No-op when --health-heartbeat is unset or 0.
	startHealthHeartbeat(ctx, n, f.healthHeartbeat, logger)

	// Pidfile (default to <dataDir>/falak.pid). Best-effort: a failure to
	// write the pidfile is logged but doesn't abort startup so operators
	// running on read-only filesystems still get a working daemon.
	pidPath := f.pidFile
	if pidPath == "" {
		pidPath = filepath.Join(n.DataDir(), "falak.pid")
	}
	if err := writePidFile(pidPath); err != nil {
		logger.Warn("could not write pidfile", zap.String("path", pidPath), zap.Error(err))
	} else {
		defer removePidFile(pidPath)
	}

	// Cluster join, if requested. joined tracks success so the secure API
	// (which needs the PSK-derived keys) only engages on a real join.
	joined := false
	if f.clusterPath == "" {
		// Most operators hit this when their shell variable expansion
		// silently produced an empty `--cluster=` flag (e.g. `$CLUSTER`
		// not exported). Without this WARN they see a happily-running
		// daemon and a silent network. Surface the skip explicitly.
		logger.Warn("--cluster is empty, skipping cluster join (node will run standalone, API only)",
			zap.Bool("psk-set", f.psk != ""),
			zap.Bool("bootstrap-set", f.bootstrapPeers != ""))
	} else {
		if f.psk == "" {
			return errors.New("--psk is required when joining a cluster")
		}
		if f.caKeyPath != "" && f.caCertPath == "" {
			return errors.New("--ca-key requires --ca-cert")
		}
		if f.nodeCertPath != "" && f.caCertPath == "" {
			return errors.New("--node-cert requires --ca-cert")
		}
		if f.nodeKeyPath != "" && f.caCertPath == "" && f.nodeCertPath == "" {
			return errors.New("--node-key requires --ca-cert or --node-cert")
		}

		logger.Info("joining cluster",
			zap.String("cluster", f.clusterPath),
			zap.String("bootstrap", f.bootstrapPeers))

		cfg := node.ClusterConfig{
			Path: f.clusterPath,
			PSK:  []byte(f.psk),
		}
		if f.bootstrapPeers != "" {
			cfg.BootstrapPeers = strings.Split(f.bootstrapPeers, ",")
		}
		if f.caCertPath != "" {
			cfg.Certificates = &certs.ClusterCertConfig{
				CACertPath:   f.caCertPath,
				CAKeyPath:    f.caKeyPath,
				NodeCertPath: f.nodeCertPath,
				NodeKeyPath:  f.nodeKeyPath,
			}
			logger.Info("external CA mode enabled",
				zap.String("ca-cert", f.caCertPath),
				zap.Bool("has-ca-key", f.caKeyPath != ""),
				zap.Bool("has-node-cert", f.nodeCertPath != ""),
				zap.Bool("has-node-key", f.nodeKeyPath != ""))
		}

		joinCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		if err := n.Join(joinCtx, cfg); err != nil {
			cancel()
			logger.Error("failed to join cluster", zap.Error(err))
			logger.Info("node will continue running — retry joining manually or restart with correct credentials")
		} else {
			cancel()
			joined = true
			logger.Info("joined cluster", zap.String("cluster", f.clusterPath))
		}
	}

	// Bring up the secure API now that cluster keys exist (plaintext already
	// came up earlier). The join can fail even when a cluster was requested, so
	// the keys may still be absent here.
	if secure {
		switch {
		case joined:
			if err := bringUpAPI(&apiSecurityConfig{
				ClusterPath:  f.clusterPath,
				ClusterDir:   n.DataDir(),
				ExtraSANs:    f.apiTLSSANs,
				BootstrapTTL: f.apiBootstrapTTL,
				AuditLogger:  logger.Named("audit"),
			}); err != nil {
				return err
			}
		case f.apiSecureExplicit:
			// Operator explicitly asked for security; never fall back silently.
			return fmt.Errorf("--api-secure was requested but the cluster join failed; refusing to start the API without TLS + authz")
		default:
			// Secure-by-default but the join failed, so no keys: serve plaintext
			// on loopback rather than leaving the node with no API at all.
			logger.Warn("cluster join failed — serving plaintext API on loopback (no keys for TLS + token authz)")
			if err := bringUpAPI(nil); err != nil {
				return err
			}
		}
	}

	// Block until SIGINT / SIGTERM, then graceful shutdown.
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	sig := <-sigCh
	logger.Info("received shutdown signal", zap.String("signal", sig.String()))

	shutdownNode(n, f.drainTimeout, logger)
	logger.Info("falak daemon stopped")
	return nil
}

// shutdownNode runs the drain + grace + stop sequence. Drain publishes a
// NodeDeparting event which the health monitor turns into a PubSub
// broadcast so peers can evict us in ~1 gossip round instead of waiting
// for SWIM (16-30s). grace is the wait window between the broadcast and
// the final Stop so the message has time to reach peers; pass zero to
// skip the wait (useful in tests).
func shutdownNode(n *node.Node, grace time.Duration, logger *zap.Logger) {
	logger.Info("draining node before shutdown", zap.Duration("grace", grace))
	if err := n.Drain(); err != nil {
		logger.Warn("drain failed, falling back to immediate stop", zap.Error(err))
		if stopErr := n.Stop(); stopErr != nil {
			logger.Error("error during shutdown", zap.Error(stopErr))
		}
		return
	}
	if grace > 0 {
		time.Sleep(grace)
	}
	if err := n.Stop(); err != nil {
		logger.Error("error during shutdown", zap.Error(err))
	}
}

// runDaemonFromConfig is the CUE-driven multi-cluster startup path. It
// loads the config, builds the node, joins every cluster declared in the
// config, and blocks until SIGINT/SIGTERM.
func runDaemonFromConfig(ctx context.Context, configPath, schemaDir string, forceRejectAuth bool, pidFile string, apiListen string, apiDisable bool, drainTimeout, healthHeartbeat time.Duration, runtimeDisable bool, runtimeSocket string) error {
	cfg, err := config.Load(configPath, schemaDir)
	if err != nil {
		return fmt.Errorf("failed to load config: %w", err)
	}

	logger, err := setupLogger(cfg.LogLevel)
	if err != nil {
		return fmt.Errorf("failed to setup logger: %w", err)
	}
	defer logger.Sync()

	logger.Info("loaded config from CUE",
		zap.String("file", configPath),
		zap.String("name", cfg.Name),
		zap.Int("clusters", len(cfg.Clusters)))

	opts := []node.Option{
		node.WithName(cfg.Name),
		node.WithLogger(logger),
		node.WithRegion(cfg.Region),
		node.WithDatacenter(cfg.Datacenter),
	}
	if cfg.Listen != "" {
		opts = append(opts, node.WithListenAddrs(cfg.Listen))
	} else {
		opts = append(opts, node.WithListenAddrs(fmt.Sprintf("/ip4/0.0.0.0/tcp/%d", cfg.Port)))
	}
	if cfg.DataDir != "" {
		opts = append(opts, node.WithDataDir(cfg.DataDir))
	}
	if forceRejectAuth {
		opts = append(opts, node.WithRejectAllAuth(true))
		logger.Warn("TESTING MODE: force-reject-auth enabled")
	}

	// Same Podman wiring as the flag-based path so capsules actually
	// start under --config too.
	if !runtimeDisable {
		podmanOpts := []podmanrt.Option{
			podmanrt.WithLogger(logger.Named("runtime.podman")),
		}
		if runtimeSocket != "" {
			podmanOpts = append(podmanOpts, podmanrt.WithSocketPath(runtimeSocket))
		}
		rt := podmanrt.New(podmanOpts...)
		opts = append(opts, node.WithRuntime(rt))
		logger.Info("podman runtime wired", zap.String("socket", runtimeSocket))
	} else {
		logger.Warn("runtime disabled — capsules will be elected but never start")
	}

	n := node.New(opts...)

	logger.Info("starting falak daemon")
	if err := n.Start(); err != nil {
		return fmt.Errorf("failed to start node: %w", err)
	}

	// Mirror runDaemon: ensure node is stopped on any early-return
	// error path. Stop is idempotent so the SIGTERM path's
	// shutdownNode still works.
	defer func() {
		if n.State() != node.NodeStateEnum.Stopped() {
			_ = n.Stop()
		}
	}()

	logger.Info("node started",
		zap.String("id", n.ID().String()),
		zap.String("name", n.Name()),
		zap.Strings("addrs", n.Addrs()))

	// Config-file path stays plaintext for now; --api-secure is only wired
	// through the flag-based `falak daemon start` path (multi-cluster key
	// selection for the config path is a documented follow-up).
	apiSrv, apiErr := startAPIServer(ctx, n, apiListen, apiDisable, logger, nil)
	if apiErr != nil {
		return apiErr
	}
	if apiSrv != nil {
		defer apiSrv.Stop()
		registerLocalDaemon(n, apiSrv.Addr(), nil, logger)
		defer unregisterLocalDaemon(n.Name(), logger)
	}

	// Optional periodic cluster-health heartbeat (Bug #19).
	startHealthHeartbeat(ctx, n, healthHeartbeat, logger)

	pidPath := pidFile
	if pidPath == "" {
		pidPath = filepath.Join(n.DataDir(), "falak.pid")
	}
	if err := writePidFile(pidPath); err != nil {
		logger.Warn("could not write pidfile", zap.String("path", pidPath), zap.Error(err))
	} else {
		defer removePidFile(pidPath)
	}

	for clusterPath, clusterCfg := range cfg.Clusters {
		joinCfg := node.ClusterConfig{
			Path:           clusterPath,
			PSK:            []byte(clusterCfg.PSK),
			BootstrapPeers: clusterCfg.Bootstrap,
		}
		if clusterCfg.Certificates != nil {
			joinCfg.Certificates = &certs.ClusterCertConfig{
				CACertPath:   clusterCfg.Certificates.CACert,
				CAKeyPath:    clusterCfg.Certificates.CAKey,
				NodeCertPath: clusterCfg.Certificates.NodeCert,
				NodeKeyPath:  clusterCfg.Certificates.NodeKey,
			}
		}
		if clusterCfg.Election != nil {
			ec, err := buildElectionConfig(clusterCfg.Election)
			if err != nil {
				logger.Error("failed to parse election config",
					zap.String("cluster", clusterPath),
					zap.Error(err))
				continue
			}
			joinCfg.Election = ec
		}

		joinCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		if err := n.Join(joinCtx, joinCfg); err != nil {
			cancel()
			logger.Error("failed to join cluster",
				zap.String("cluster", clusterPath),
				zap.Error(err))
			continue
		}
		cancel()
		logger.Info("joined cluster", zap.String("cluster", clusterPath))
	}

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	sig := <-sigCh
	logger.Info("received shutdown signal", zap.String("signal", sig.String()))

	shutdownNode(n, drainTimeout, logger)
	logger.Info("falak daemon stopped")
	return nil
}

// buildElectionConfig converts the CUE-derived ElectionConfig into the
// native node.ClusterElectionConfig expected by Node.Join. Parses the
// timeout duration and merges weight overrides onto gravity defaults.
func buildElectionConfig(src *config.ElectionConfig) (*node.ClusterElectionConfig, error) {
	if src == nil {
		return nil, nil
	}
	out := &node.ClusterElectionConfig{Algorithm: src.Algorithm}
	if src.Timeout != "" {
		d, err := time.ParseDuration(src.Timeout)
		if err != nil {
			return nil, fmt.Errorf("election.timeout: %w", err)
		}
		out.Timeout = d
	}
	if src.Weights != nil {
		w := gravity.Weights{
			CPUHeadroom:        src.Weights.CPUHeadroom,
			MemoryHeadroom:     src.Weights.MemoryHeadroom,
			DiskHeadroom:       src.Weights.DiskHeadroom,
			SoftPlacementMatch: src.Weights.SoftPlacementMatch,
			AffinityProximity:  src.Weights.AffinityProximity,
			HardwareLabelMatch: src.Weights.HardwareLabelMatch,
			LoadPenalty:        src.Weights.LoadPenalty,
			Reliability:        src.Weights.Reliability,
			Diversity:          src.Weights.Diversity,
		}
		out.Weights = &w
	}
	return out, nil
}

// setupLogger configures the development zap logger used by the daemon.
func setupLogger(level string) (*zap.Logger, error) {
	var lvl zapcore.Level
	switch strings.ToLower(level) {
	case "debug":
		lvl = zapcore.DebugLevel
	case "info":
		lvl = zapcore.InfoLevel
	case "warn", "warning":
		lvl = zapcore.WarnLevel
	case "error":
		lvl = zapcore.ErrorLevel
	default:
		lvl = zapcore.InfoLevel
	}
	cfg := zap.Config{
		Level:            zap.NewAtomicLevelAt(lvl),
		Development:      false, // false so stack traces don't auto-emit at WarnLevel
		Encoding:         "console",
		EncoderConfig:    zap.NewDevelopmentEncoderConfig(),
		OutputPaths:      []string{"stdout"},
		ErrorOutputPaths: []string{"stderr"},
		// DisableStacktrace silences automatic stacks at every level; we
		// still get them on panic/fatal (those bypass this config).
		// Use zap.AddStacktrace(zapcore.ErrorLevel) at the call site for
		// the rare WARN/ERROR that actually benefits from one.
		DisableStacktrace: true,
	}
	return cfg.Build()
}

// --- Local daemon registry -------------------------------------------------

// registerLocalDaemon publishes this daemon's name → API endpoint mapping
// to the local registry so the CLI can target it with `--node <name>`.
// Best-effort: a write failure is logged and the daemon keeps running
// (operators can still reach it via --endpoint).
func registerLocalDaemon(n *node.Node, apiAddr string, sec *apiSecurityConfig, logger *zap.Logger) {
	entry := internal.DaemonEntry{
		Name:     n.Name(),
		Endpoint: internal.DialableEndpoint(apiAddr),
		PID:      os.Getpid(),
		DataDir:  n.DataDir(),
	}
	if sec != nil {
		// Paths are deterministic (writeAPICACert / mintBootstrapAdminToken).
		entry.Secure = true
		entry.CACertPath = filepath.Join(sec.ClusterDir, "api-ca.pem")
		entry.TokenPath = filepath.Join(sec.ClusterDir, "bootstrap-admin.token")
	}
	if err := internal.RegisterDaemon(entry); err != nil {
		logger.Warn("could not register daemon for --node targeting",
			zap.String("node", entry.Name), zap.Error(err))
		return
	}
	logger.Info("registered local daemon for --node targeting",
		zap.String("node", entry.Name), zap.String("endpoint", entry.Endpoint))
}

// unregisterLocalDaemon removes this daemon's registry entry on shutdown.
func unregisterLocalDaemon(name string, logger *zap.Logger) {
	if err := internal.UnregisterDaemon(name); err != nil {
		logger.Warn("could not unregister daemon", zap.String("node", name), zap.Error(err))
	}
}

// daemonListCmd lists the local daemons that have registered an endpoint —
// the set of names usable with `--node <name>`. Handy when several daemons
// run on one host and the auto port-shift makes ports hard to track.
func daemonListCmd() *cobra.Command {
	return &cobra.Command{
		Use:     "list",
		Aliases: []string{"ls"},
		Short:   "List local daemons targetable via --node",
		RunE: func(cmd *cobra.Command, args []string) error {
			entries, err := internal.ListDaemons()
			if err != nil {
				return err
			}
			if len(entries) == 0 {
				fmt.Println("no local daemons registered")
				return nil
			}
			fmt.Printf("%-20s %-22s %-8s %s\n", "NAME", "ENDPOINT", "PID", "DATA-DIR")
			for _, e := range entries {
				alive := ""
				if !processAlive(e.PID) {
					alive = "  (stale: process not running)"
				}
				fmt.Printf("%-20s %-22s %-8d %s%s\n", e.Name, e.Endpoint, e.PID, e.DataDir, alive)
			}
			return nil
		},
	}
}

// processAlive reports whether a PID refers to a live process. On Unix,
// signal 0 probes existence without delivering a signal.
func processAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	proc, err := os.FindProcess(pid)
	if err != nil {
		return false
	}
	return proc.Signal(syscall.Signal(0)) == nil
}

// --- Pidfile management ----------------------------------------------------

// writePidFile records the current process's PID at path with 0644 perms.
// The parent directory is created on demand so a fresh data-dir works out
// of the box.
func writePidFile(path string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("create pidfile dir: %w", err)
	}
	pid := []byte(strconv.Itoa(os.Getpid()))
	return os.WriteFile(path, pid, 0o644)
}

// removePidFile removes the pidfile on graceful shutdown. Errors are
// swallowed because the daemon has already done its job.
func removePidFile(path string) {
	_ = os.Remove(path)
}

// readPidFile reads and parses the recorded PID from path. Returns
// errors that callers can distinguish: os.ErrNotExist for "no pidfile",
// a generic parse error for "pidfile present but malformed."
func readPidFile(path string) (int, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, err
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		return 0, fmt.Errorf("pidfile %s: malformed: %w", path, err)
	}
	if pid <= 0 {
		return 0, fmt.Errorf("pidfile %s: invalid pid %d", path, pid)
	}
	return pid, nil
}

// defaultPidFilePath returns the conventional pidfile path for a node
// when no explicit --pidfile was given. Looks in the per-node data dir
// (which by default lives under the user's data-home).
func defaultPidFilePath() (string, error) {
	// Use the same directory layout the daemon uses by default.
	// shared/paths.UserDataDir is the canonical source of truth, but
	// going through it here would pull node/auth/clusterkeys deps in
	// for what is essentially a thin lookup; instead we mirror the
	// known default and let operators override via --pidfile.
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	root := filepath.Join(home, ".local", "share", "falak")
	entries, err := os.ReadDir(root)
	if err != nil {
		return "", fmt.Errorf("no falak data dir at %s: %w", root, err)
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		candidate := filepath.Join(root, e.Name(), "falak.pid")
		if _, err := os.Stat(candidate); err == nil {
			return candidate, nil
		}
	}
	return "", fmt.Errorf("no falak.pid found under %s — pass --pidfile", root)
}

// stopDaemon sends SIGTERM to the daemon and waits for the process to
// exit (up to 10s). Returns an exit-code-bearing error when the daemon
// is not running.
func stopDaemon(pidFile string) error {
	path := pidFile
	if path == "" {
		p, err := defaultPidFilePath()
		if err != nil {
			return err
		}
		path = p
	}

	pid, err := readPidFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("pidfile %s not found — daemon is not running (or use --pidfile)", path)
		}
		return err
	}

	proc, err := os.FindProcess(pid)
	if err != nil {
		return fmt.Errorf("find process %d: %w", pid, err)
	}
	if err := proc.Signal(syscall.SIGTERM); err != nil {
		if errors.Is(err, os.ErrProcessDone) {
			fmt.Printf("daemon was not running (stale pidfile at %s)\n", path)
			_ = os.Remove(path)
			return nil
		}
		return fmt.Errorf("send SIGTERM to pid %d: %w", pid, err)
	}

	// Poll for exit with a 10s deadline.
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if err := proc.Signal(syscall.Signal(0)); err != nil {
			// Process gone.
			fmt.Printf("daemon stopped (pid %d)\n", pid)
			return nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	return fmt.Errorf("daemon (pid %d) did not exit within 10s; you may need to send SIGKILL", pid)
}

// statusDaemon reports the daemon's running state. Exit code 0 = running,
// 3 = pidfile present but process is gone, 4 = no pidfile at all.
func statusDaemon(pidFile string) error {
	path := pidFile
	if path == "" {
		p, err := defaultPidFilePath()
		if err != nil {
			fmt.Println("daemon: NOT RUNNING (no pidfile)")
			os.Exit(4)
		}
		path = p
	}

	pid, err := readPidFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			fmt.Printf("daemon: NOT RUNNING (no pidfile at %s)\n", path)
			os.Exit(4)
		}
		return err
	}

	proc, err := os.FindProcess(pid)
	if err != nil {
		fmt.Printf("daemon: NOT RUNNING (cannot find process %d)\n", pid)
		os.Exit(3)
	}
	if err := proc.Signal(syscall.Signal(0)); err != nil {
		fmt.Printf("daemon: NOT RUNNING (stale pidfile, pid %d gone)\n", pid)
		os.Exit(3)
	}
	fmt.Printf("daemon: RUNNING (pid %d, pidfile %s)\n", pid, path)
	return nil
}
