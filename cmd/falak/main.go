// Package main is the entry point for the falak CLI — the single binary
// for both daemon control and API client operations.
//
// Usage:
//
//	falak daemon start       # start the daemon
//	falak capsule create     # deploy a capsule
//	falak node list          # list nodes in cluster
//	falak config use-context # switch API context
package main

import (
	"fmt"
	"os"

	"github.com/spf13/cobra"
)

// version is set at build time via ldflags.
var version = "0.1.0-alpha"

func main() {
	root := &cobra.Command{
		Use:   "falak",
		Short: "Falak — decentralized container execution platform",
		Long: `Falak is an orchestration-less, decentralized container execution platform.
Capsules travel through a mesh of compute nodes that self-elect to execute
workloads based on proximity, resources, and affinity (gravity).`,
		Version:       version,
		SilenceUsage:  true,
		SilenceErrors: true,
	}

	// Global flags.
	root.PersistentFlags().String("context", "", "API context to use (from ~/.falak/config)")
	root.PersistentFlags().String("output", "table", "Output format: table, json, yaml")
	root.PersistentFlags().String("endpoint", "", "Override API endpoint (host:port)")
	root.PersistentFlags().String("node", "", "Target a local daemon by node name (resolves its API endpoint from the local registry; overridden by --endpoint)")
	root.PersistentFlags().Bool("insecure", false, "Skip TLS verification (dev only)")

	// Register subcommand groups.
	root.AddCommand(
		newDaemonCmd(),
		newCapsuleCmd(),
		newClusterCmd(),
		newNodeCmd(),
		newSystemCmd(),
		newConfigCmd(),
		newServiceCmd(),
		newTokenCmd(),
	)

	if err := root.Execute(); err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}
}

// Placeholder subcommand constructors — each is implemented in its own file.

func newDaemonCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "daemon",
		Short: "Manage the local Falak daemon",
		Long: `Run and control the local Falak node daemon.

The daemon used to ship as a separate "falakd" binary; it now runs
as "falak daemon start" so a single binary covers every operator
workflow.`,
	}
	cmd.AddCommand(
		daemonStartCmd(),
		daemonStopCmd(),
		daemonStatusCmd(),
		daemonListCmd(),
	)
	return cmd
}

func newCapsuleCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "capsule",
		Short: "Manage capsules (deployable applications)",
	}
	cmd.AddCommand(
		capsuleCreateCmd(),
		capsuleGetCmd(),
		capsuleListCmd(),
		capsuleDeleteCmd(),
		capsuleLogsCmd(),
		capsuleUpdateCmd(),
		capsuleWatchCmd(),
	)
	return cmd
}

func newClusterCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "cluster",
		Short: "Manage clusters",
	}
	cmd.AddCommand(
		clusterJoinCmd(),
		clusterLeaveCmd(),
		clusterListCmd(),
		clusterMembersCmd(),
	)
	return cmd
}

func newNodeCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "node",
		Short: "View nodes in the cluster",
	}
	cmd.AddCommand(
		nodeListCmd(),
		nodeGetCmd(),
		nodeHealthCmd(),
	)
	return cmd
}

func newSystemCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "system",
		Short: "System information",
	}
	cmd.AddCommand(
		systemInfoCmd(),
		&cobra.Command{
			Use:   "version",
			Short: "Show version",
			RunE: func(cmd *cobra.Command, args []string) error {
				fmt.Printf("falak version %s\n", version)
				return nil
			},
		},
	)
	return cmd
}

func newConfigCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "config",
		Short: "Manage CLI configuration and contexts",
	}
	cmd.AddCommand(
		configUseContextCmd(),
		configListContextsCmd(),
		configSetContextCmd(),
	)
	return cmd
}
