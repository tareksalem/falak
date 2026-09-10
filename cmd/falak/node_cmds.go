package main

import (
	"context"
	"fmt"
	"io"
	"time"

	"github.com/spf13/cobra"

	pb "github.com/tareksalem/falak/api/proto/v1alpha1pb"
	"github.com/tareksalem/falak/falak/internal"
)

// `falak node list|get|health` reuses the ClusterService.Members RPC —
// the project never grew a dedicated NodeService. When --cluster is
// omitted the command fans out over every joined cluster reported by
// SystemService.Info.

func nodeListCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "list",
		Short: "List nodes (optionally scoped to a cluster)",
		RunE: func(cmd *cobra.Command, args []string) error {
			client, err := internal.Connect(cmd)
			if err != nil {
				return err
			}
			defer client.Close()

			cluster, _ := cmd.Flags().GetString("cluster")
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()

			clusters, err := resolveClusters(ctx, client, cluster)
			if err != nil {
				return err
			}

			format := internal.GetOutputFormat(cmd)
			var all []*pb.NodeInfo
			for _, path := range clusters {
				resp, err := client.Nodes.List(ctx, &pb.ListNodesRequest{Cluster: path})
				if err != nil {
					return fmt.Errorf("list nodes in %s: %v", path, err)
				}
				all = append(all, resp.Nodes...)
			}
			return printNodeInfos(all, format)
		},
	}
	cmd.Flags().String("cluster", "", "Cluster path (omit to list across all joined clusters)")
	return cmd
}

func nodeGetCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "get [id-or-name]",
		Short: "Get node details (accepts peer ID or operator-assigned --name)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			client, err := internal.Connect(cmd)
			if err != nil {
				return err
			}
			defer client.Close()

			cluster, _ := cmd.Flags().GetString("cluster")
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()

			// NodeService.Get fans out over joined clusters when
			// Cluster is empty, so the CLI doesn't have to.
			n, err := client.Nodes.Get(ctx, &pb.GetNodeRequest{Cluster: cluster, Id: args[0]})
			if err != nil {
				return fmt.Errorf("get node %q: %v", args[0], err)
			}
			return printNodeInfos([]*pb.NodeInfo{n}, internal.GetOutputFormat(cmd))
		},
	}
	cmd.Flags().String("cluster", "", "Cluster path (omit to search all joined clusters)")
	return cmd
}

func nodeHealthCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "health [id-or-name]",
		Short: "Get node health status (accepts peer ID or operator-assigned --name)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			client, err := internal.Connect(cmd)
			if err != nil {
				return err
			}
			defer client.Close()

			cluster, _ := cmd.Flags().GetString("cluster")
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()

			n, err := client.Nodes.Health(ctx, &pb.GetNodeRequest{Cluster: cluster, Id: args[0]})
			if err != nil {
				return fmt.Errorf("node health %q: %v", args[0], err)
			}
			// The displayed cluster value is taken from --cluster when
			// supplied; otherwise from the cluster the lookup
			// resolved into. We don't get that back today, so leave
			// blank when the operator didn't pass --cluster.
			printNodeHealth(cmd.OutOrStdout(), n, cluster)
			return nil
		},
	}
	cmd.Flags().String("cluster", "", "Cluster path (omit to search all joined clusters)")
	return cmd
}

func printNodeHealth(w io.Writer, n *pb.NodeInfo, cluster string) {
	fmt.Fprintf(w, "node:        %s\n", n.Id)
	fmt.Fprintf(w, "name:        %s\n", n.Name)
	fmt.Fprintf(w, "cluster:     %s\n", cluster)
	fmt.Fprintf(w, "status:      %s\n", n.Status)
	fmt.Fprintf(w, "dc:          %s\n", n.Datacenter)
	fmt.Fprintf(w, "region:      %s\n", n.Region)
	fmt.Fprintf(w, "cpu cores:   %d\n", n.CpuCores)
	fmt.Fprintf(w, "memory:      %d MB\n", n.MemoryMb)

	// SWIM-derived live health (populated by the health monitor's
	// probeResultPersistLoop after Bug #22). If the timestamp is zero
	// it means we've never probed this peer (e.g. local self entry).
	if n.LastProbeTime != nil && n.LastProbeTime.AsTime().Unix() > 0 {
		ago := time.Since(n.LastProbeTime.AsTime()).Round(time.Second)
		result := "ok"
		if !n.LastProbeSuccess {
			result = "FAIL"
		}
		fmt.Fprintf(w, "last probe:  %s ago (%s)\n", ago, result)
	} else {
		fmt.Fprintf(w, "last probe:  (none yet)\n")
	}
	fmt.Fprintf(w, "score:       %.2f\n", n.ReliabilityScore)
}

// resolveClusters returns either [cluster] (if explicit) or every joined
// cluster known to the daemon (via ClusterService.List).
func resolveClusters(ctx context.Context, client *internal.GRPCClient, explicit string) ([]string, error) {
	if explicit != "" {
		return []string{explicit}, nil
	}
	resp, err := client.Clusters.List(ctx, &pb.ListClustersRequest{})
	if err != nil {
		return nil, fmt.Errorf("list clusters: %v", err)
	}
	if len(resp.Clusters) == 0 {
		return nil, fmt.Errorf("no clusters joined yet — pass --cluster or join one first")
	}
	out := make([]string, 0, len(resp.Clusters))
	for _, c := range resp.Clusters {
		out = append(out, c.Path)
	}
	return out, nil
}
