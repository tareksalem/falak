package main

import (
	"context"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"

	pb "github.com/tareksalem/falak/api/proto/v1alpha1pb"
	"github.com/tareksalem/falak/falak/internal"
)

func clusterJoinCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "join",
		Short: "Join a cluster",
		RunE: func(cmd *cobra.Command, args []string) error {
			client, err := internal.Connect(cmd)
			if err != nil {
				return err
			}
			defer client.Close()

			path, _ := cmd.Flags().GetString("cluster")
			psk, _ := cmd.Flags().GetString("psk")
			bootstrap, _ := cmd.Flags().GetString("bootstrap")

			req := &pb.JoinClusterRequest{Path: path, Psk: psk}
			if bootstrap != "" {
				req.BootstrapPeers = strings.Split(bootstrap, ",")
			}

			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()

			cl := client.Clusters
			if _, err := cl.Join(ctx, req); err != nil {
				return fmt.Errorf("join cluster: %v", err)
			}
			fmt.Fprintf(cmd.OutOrStdout(), "joined cluster %s\n", path)
			return nil
		},
	}
	cmd.Flags().String("cluster", "", "Cluster path (required, e.g. us-east/dc1/prod)")
	cmd.Flags().String("psk", "", "Pre-shared key (required)")
	cmd.Flags().String("bootstrap", "", "Comma-separated bootstrap multiaddrs")
	cmd.MarkFlagRequired("cluster")
	cmd.MarkFlagRequired("psk")
	return cmd
}

func clusterLeaveCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "leave [path]",
		Short: "Leave a cluster",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			client, err := internal.Connect(cmd)
			if err != nil {
				return err
			}
			defer client.Close()

			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()

			cl := client.Clusters
			if _, err := cl.Leave(ctx, &pb.LeaveClusterRequest{Path: args[0]}); err != nil {
				return fmt.Errorf("leave cluster: %v", err)
			}
			fmt.Fprintf(cmd.OutOrStdout(), "left cluster %s\n", args[0])
			return nil
		},
	}
}

func clusterListCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "list",
		Short: "List joined clusters",
		RunE: func(cmd *cobra.Command, args []string) error {
			client, err := internal.Connect(cmd)
			if err != nil {
				return err
			}
			defer client.Close()

			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()

			cl := client.Clusters
			resp, err := cl.List(ctx, &pb.ListClustersRequest{})
			if err != nil {
				return fmt.Errorf("list clusters: %v", err)
			}

			format := internal.GetOutputFormat(cmd)
			switch format {
			case internal.FormatJSON:
				return internal.PrintJSON(os.Stdout, resp.Clusters)
			case internal.FormatYAML:
				return internal.PrintYAML(os.Stdout, resp.Clusters)
			default:
				t := internal.NewTable(os.Stdout, "PATH", "MEMBERS", "JOINED")
				for _, c := range resp.Clusters {
					joined := ""
					if c.JoinedAt != nil {
						joined = c.JoinedAt.AsTime().Format(time.RFC3339)
					}
					t.Row(c.Path, fmt.Sprintf("%d", c.Members), joined)
				}
				t.Flush()
			}
			return nil
		},
	}
}

func clusterMembersCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "members [path]",
		Short: "List cluster members",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			client, err := internal.Connect(cmd)
			if err != nil {
				return err
			}
			defer client.Close()

			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()

			cl := client.Clusters
			resp, err := cl.Members(ctx, &pb.ClusterMembersRequest{Path: args[0]})
			if err != nil {
				return fmt.Errorf("members: %v", err)
			}

			return printNodeInfos(resp.Nodes, internal.GetOutputFormat(cmd))
		},
	}
}

func printNodeInfos(nodes []*pb.NodeInfo, format internal.OutputFormat) error {
	switch format {
	case internal.FormatJSON:
		return internal.PrintJSON(os.Stdout, nodes)
	case internal.FormatYAML:
		return internal.PrintYAML(os.Stdout, nodes)
	default:
		t := internal.NewTable(os.Stdout, "ID", "NAME", "STATUS", "DC", "REGION", "CPU", "MEM(MB)", "ADDRS")
		for _, n := range nodes {
			t.Row(
				shortID(n.Id),
				n.Name,
				n.Status,
				n.Datacenter,
				n.Region,
				fmt.Sprintf("%d", n.CpuCores),
				fmt.Sprintf("%d", n.MemoryMb),
				strings.Join(n.Addresses, ","),
			)
		}
		t.Flush()
	}
	return nil
}

// shortID truncates long peer IDs for table display.
func shortID(id string) string {
	if len(id) <= 14 {
		return id
	}
	return id[:8] + "…" + id[len(id)-5:]
}
