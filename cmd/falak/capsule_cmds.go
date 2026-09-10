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

func capsuleCreateCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "create",
		Short: "Create a new capsule (from flags or `-f file.cue|yaml|json`)",
		Long: `Create a new capsule.

Two input modes are supported:

  Flag form (simple capsules):
    falak capsule create --cluster=test/dc1/prod \
        --name=api --image=nginx:alpine --orbit=default

  File form (richer specs — capsule, replicas, runtime.network.ports,
  runtime.env, command, labels):
    falak capsule create -f cap-api.cue --cluster=test/dc1/prod

When -f is used the other --name / --image / --orbit flags are read
from the file instead. --cluster remains operator-supplied because the
file is portable across clusters.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			client, err := internal.Connect(cmd)
			if err != nil {
				return err
			}
			defer client.Close()

			cluster, _ := cmd.Flags().GetString("cluster")
			file, _ := cmd.Flags().GetString("file")

			var req *pb.CreateCapsuleRequest
			if file != "" {
				req, err = loadCapsuleSpec(file, cluster)
				if err != nil {
					return err
				}
			} else {
				name, _ := cmd.Flags().GetString("name")
				image, _ := cmd.Flags().GetString("image")
				orbit, _ := cmd.Flags().GetString("orbit")
				if name == "" || image == "" || orbit == "" {
					return fmt.Errorf("either -f file or all of --name/--image/--orbit must be supplied")
				}
				req = &pb.CreateCapsuleRequest{
					Cluster: cluster,
					Name:    name,
					Image:   image,
					Orbit:   orbit,
				}
			}
			if req.Cluster == "" {
				return fmt.Errorf("--cluster is required")
			}

			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()

			resp, err := client.Capsules.Create(ctx, req)
			if err != nil {
				return fmt.Errorf("create capsule: %v", err)
			}

			format := internal.GetOutputFormat(cmd)
			return printCapsule(resp, format)
		},
	}
	cmd.Flags().StringP("file", "f", "", "Capsule definition file (.cue, .yaml, .yml, .json)")
	cmd.Flags().String("name", "", "Capsule name (ignored when -f is used)")
	cmd.Flags().String("image", "", "Container image (ignored when -f is used)")
	cmd.Flags().String("orbit", "", "Orbit topic (ignored when -f is used)")
	cmd.Flags().String("cluster", "", "Target cluster path (required)")
	cmd.MarkFlagRequired("cluster")
	return cmd
}

func capsuleUpdateCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "update [id]",
		Short: "Update a capsule's image, env, or command (in-place)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			client, err := internal.Connect(cmd)
			if err != nil {
				return err
			}
			defer client.Close()

			image, _ := cmd.Flags().GetString("image")
			cluster, _ := cmd.Flags().GetString("cluster")
			cmdOverride, _ := cmd.Flags().GetStringSlice("command")
			envPairs, _ := cmd.Flags().GetStringSlice("env")

			req := &pb.UpdateCapsuleRequest{
				Id:      args[0],
				Cluster: cluster,
				Image:   image,
				Command: cmdOverride,
			}
			if len(envPairs) > 0 {
				req.Env = map[string]string{}
				for _, kv := range envPairs {
					eq := strings.IndexByte(kv, '=')
					if eq < 1 {
						return fmt.Errorf("invalid --env %q (expected KEY=VALUE)", kv)
					}
					req.Env[kv[:eq]] = kv[eq+1:]
				}
			}

			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()

			resp, err := client.Capsules.Update(ctx, req)
			if err != nil {
				return fmt.Errorf("update capsule: %v", err)
			}
			return printCapsule(resp, internal.GetOutputFormat(cmd))
		},
	}
	cmd.Flags().String("image", "", "New container image (omit to keep current)")
	cmd.Flags().String("cluster", "", "Cluster path (optional)")
	cmd.Flags().StringSlice("command", nil, "Override container command (repeatable; or comma-separated)")
	cmd.Flags().StringSlice("env", nil, "Environment variable KEY=VALUE (repeatable)")
	return cmd
}

func capsuleGetCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "get [id]",
		Short: "Get capsule details",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			client, err := internal.Connect(cmd)
			if err != nil {
				return err
			}
			defer client.Close()

			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()

			resp, err := client.Capsules.Get(ctx, &pb.GetCapsuleRequest{Id: args[0]})
			if err != nil {
				return fmt.Errorf("get capsule: %v", err)
			}

			return printCapsule(resp, internal.GetOutputFormat(cmd))
		},
	}
}

func capsuleListCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "list",
		Short: "List capsules",
		RunE: func(cmd *cobra.Command, args []string) error {
			client, err := internal.Connect(cmd)
			if err != nil {
				return err
			}
			defer client.Close()

			cluster, _ := cmd.Flags().GetString("cluster")

			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()

			resp, err := client.Capsules.List(ctx, &pb.ListCapsulesRequest{
				Cluster: cluster,
			})
			if err != nil {
				return fmt.Errorf("list capsules: %v", err)
			}

			format := internal.GetOutputFormat(cmd)
			switch format {
			case internal.FormatJSON:
				return internal.PrintJSON(os.Stdout, resp.Capsules)
			case internal.FormatYAML:
				return internal.PrintYAML(os.Stdout, resp.Capsules)
			default:
				t := internal.NewTable(os.Stdout, "ID", "NAME", "IMAGE", "ORBIT", "STATUS", "REPLICAS")
				for _, c := range resp.Capsules {
					replicas := fmt.Sprintf("%d", len(c.Status.GetReplicas()))
					t.Row(
						c.Meta.GetId(),
						c.Meta.GetName(),
						c.Spec.GetImage(),
						c.Spec.GetOrbit(),
						c.Status.GetStatus(),
						replicas,
					)
				}
				t.Flush()
				return nil
			}
		},
	}
	cmd.Flags().String("cluster", "", "Filter by cluster")
	return cmd
}

func capsuleDeleteCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "delete [id]",
		Short: "Delete a capsule",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			client, err := internal.Connect(cmd)
			if err != nil {
				return err
			}
			defer client.Close()

			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()

			_, err = client.Capsules.Delete(ctx, &pb.DeleteCapsuleRequest{Id: args[0]})
			if err != nil {
				return fmt.Errorf("delete capsule: %v", err)
			}

			fmt.Printf("Capsule %s deleted\n", args[0])
			return nil
		},
	}
}

func capsuleLogsCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "logs [capsule-id]",
		Short: "Stream capsule logs",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			client, err := internal.Connect(cmd)
			if err != nil {
				return err
			}
			defer client.Close()

			follow, _ := cmd.Flags().GetBool("follow")
			tail, _ := cmd.Flags().GetInt32("tail")

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			stream, err := client.Capsules.Logs(ctx, &pb.LogsRequest{
				CapsuleId: args[0],
				Follow:    follow,
				Tail:      tail,
			})
			if err != nil {
				return fmt.Errorf("logs: %v", err)
			}

			for {
				entry, err := stream.Recv()
				if err != nil {
					return nil // stream ended
				}
				ts := entry.Timestamp.AsTime().Format("2006-01-02T15:04:05")
				fmt.Printf("[%s] [%s] %s\n", ts, entry.Stream, entry.Line)
			}
		},
	}
	cmd.Flags().BoolP("follow", "f", false, "Follow log output")
	cmd.Flags().Int32("tail", 0, "Number of lines to show from the end")
	return cmd
}

func capsuleWatchCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "watch",
		Short: "Watch capsule events in real time",
		RunE: func(cmd *cobra.Command, args []string) error {
			client, err := internal.Connect(cmd)
			if err != nil {
				return err
			}
			defer client.Close()

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			stream, err := client.Capsules.Watch(ctx, &pb.WatchCapsulesRequest{})
			if err != nil {
				return fmt.Errorf("watch: %v", err)
			}

			for {
				ev, err := stream.Recv()
				if err != nil {
					return nil // stream ended
				}
				ts := ev.Timestamp.AsTime().Format("15:04:05")
				fmt.Printf("[%s] %s\n", ts, ev.Type.String())
			}
		},
	}
}

// printCapsule outputs a single capsule in the requested format.
func printCapsule(c *pb.CapsuleResource, format internal.OutputFormat) error {
	switch format {
	case internal.FormatJSON:
		return internal.PrintJSON(os.Stdout, c)
	case internal.FormatYAML:
		return internal.PrintYAML(os.Stdout, c)
	default:
		t := internal.NewTable(os.Stdout, "ID", "NAME", "IMAGE", "ORBIT", "STATUS")
		t.Row(
			c.Meta.GetId(),
			c.Meta.GetName(),
			c.Spec.GetImage(),
			c.Spec.GetOrbit(),
			c.Status.GetStatus(),
		)
		t.Flush()
		return nil
	}
}
