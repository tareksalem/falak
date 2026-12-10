package main

import (
	"context"
	"fmt"
	"time"

	"github.com/spf13/cobra"

	pb "github.com/tareksalem/falak/api/proto/v1alpha1pb"
	"github.com/tareksalem/falak/falak/internal"
)

// newServiceCmd is the parent for every `falak service ...` operation.
// Output-format defaults are split between list (table) and detail
// (yaml) — see plans/service-mesh.md 11B.20 review note.
func newServiceCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "service",
		Short: "Manage Falak Services (traffic-management entities)",
		Long: `Manage Falak Services — logical names that route traffic to one or more
backend capsules with weights, canary, or blue-green strategies. Services
are independent of capsules: editing a Service never restarts a workload,
and deleting one only stops routing.`,
	}
	cmd.AddCommand(
		serviceCreateCmd(),
		serviceGetCmd(),
		serviceListCmd(),
		serviceDeleteCmd(),
		serviceApplyCmd(),
		serviceRebindCmd(),
		serviceWatchCmd(),
	)
	return cmd
}

// serviceCreateCmd implements `falak service create -f svc.cue|yaml|json`.
func serviceCreateCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "create",
		Short: "Create a new Service from a CUE / YAML / JSON file",
		RunE: func(cmd *cobra.Command, args []string) error {
			cluster, _ := cmd.Flags().GetString("cluster")
			file, _ := cmd.Flags().GetString("file")
			name, spec, err := loadServiceSpec(file)
			if err != nil {
				return err
			}
			client, err := internal.Connect(cmd)
			if err != nil {
				return err
			}
			defer client.Close()

			ctx, cancel := runContext(30 * time.Second)
			defer cancel()

			resp, err := client.Services.Create(ctx, &pb.CreateServiceRequest{
				Cluster: cluster,
				Name:    name,
				Spec:    spec,
			})
			if err != nil {
				return fmt.Errorf("create service: %v", err)
			}
			return printServiceDetail(resp, defaultDetailFormat(cmd))
		},
	}
	cmd.Flags().StringP("file", "f", "", "Service definition file (.cue, .yaml, .json) — required")
	cmd.Flags().String("cluster", "", "Target cluster path (required)")
	cmd.MarkFlagRequired("file")
	cmd.MarkFlagRequired("cluster")
	return cmd
}

// serviceGetCmd implements `falak service get <name>`. Default output
// is YAML to preserve nested strategy fields (per 11B.20 review note).
func serviceGetCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "get [name]",
		Short: "Show details for a Service",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cluster, _ := cmd.Flags().GetString("cluster")
			client, err := internal.Connect(cmd)
			if err != nil {
				return err
			}
			defer client.Close()
			ctx, cancel := runContext(10 * time.Second)
			defer cancel()
			resp, err := client.Services.Get(ctx, &pb.GetServiceRequest{
				Name:    args[0],
				Cluster: cluster,
			})
			if err != nil {
				return fmt.Errorf("get service: %v", err)
			}
			return printServiceDetail(resp, defaultDetailFormat(cmd))
		},
	}
	cmd.Flags().String("cluster", "", "Filter by cluster")
	return cmd
}

// serviceListCmd implements `falak service list`. Default output is the
// table view; -o json / -o yaml switch formats.
func serviceListCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "list",
		Short: "List Services",
		RunE: func(cmd *cobra.Command, args []string) error {
			cluster, _ := cmd.Flags().GetString("cluster")
			client, err := internal.Connect(cmd)
			if err != nil {
				return err
			}
			defer client.Close()
			ctx, cancel := runContext(10 * time.Second)
			defer cancel()
			resp, err := client.Services.List(ctx, &pb.ListServicesRequest{Cluster: cluster})
			if err != nil {
				return fmt.Errorf("list services: %v", err)
			}
			return printServiceList(resp, defaultListFormat(cmd))
		},
	}
	cmd.Flags().String("cluster", "", "Filter by cluster")
	return cmd
}

// serviceDeleteCmd implements `falak service delete <name>`. Capsules
// referenced by the Service are never touched — only routing stops.
func serviceDeleteCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "delete [name]",
		Short: "Delete a Service (capsules are NOT touched)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cluster, _ := cmd.Flags().GetString("cluster")
			client, err := internal.Connect(cmd)
			if err != nil {
				return err
			}
			defer client.Close()
			ctx, cancel := runContext(10 * time.Second)
			defer cancel()
			if _, err := client.Services.Delete(ctx, &pb.DeleteServiceRequest{
				Name:    args[0],
				Cluster: cluster,
			}); err != nil {
				return fmt.Errorf("delete service: %v", err)
			}
			fmt.Printf("Service %s deleted\n", args[0])
			return nil
		},
	}
	cmd.Flags().String("cluster", "", "Target cluster")
	return cmd
}

// serviceApplyCmd implements `falak service apply -f svc.cue` (upsert).
func serviceApplyCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "apply",
		Short: "Declaratively apply a Service definition (create or update)",
		RunE: func(cmd *cobra.Command, args []string) error {
			cluster, _ := cmd.Flags().GetString("cluster")
			file, _ := cmd.Flags().GetString("file")
			name, spec, err := loadServiceSpec(file)
			if err != nil {
				return err
			}
			client, err := internal.Connect(cmd)
			if err != nil {
				return err
			}
			defer client.Close()
			ctx, cancel := runContext(30 * time.Second)
			defer cancel()
			resp, err := client.Services.Apply(ctx, &pb.ApplyServiceRequest{
				Cluster: cluster,
				Name:    name,
				Spec:    spec,
			})
			if err != nil {
				return fmt.Errorf("apply service: %v", err)
			}
			return printServiceDetail(resp, defaultDetailFormat(cmd))
		},
	}
	cmd.Flags().StringP("file", "f", "", "Service definition file (.cue, .yaml, .json)")
	cmd.Flags().String("cluster", "", "Target cluster path")
	cmd.MarkFlagRequired("file")
	cmd.MarkFlagRequired("cluster")
	return cmd
}

// serviceRebindCmd implements `falak service rebind <name> <backend>`.
// Clears the captured capsule ID so the next resolve pass binds the
// current capsule with that name (used after delete+recreate).
func serviceRebindCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "rebind [name] [backend]",
		Short: "Re-resolve a backend by name after a capsule delete+recreate",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			cluster, _ := cmd.Flags().GetString("cluster")
			client, err := internal.Connect(cmd)
			if err != nil {
				return err
			}
			defer client.Close()
			ctx, cancel := runContext(10 * time.Second)
			defer cancel()
			resp, err := client.Services.RebindBackend(ctx, &pb.RebindServiceBackendRequest{
				Name:    args[0],
				Backend: args[1],
				Cluster: cluster,
			})
			if err != nil {
				return fmt.Errorf("rebind backend: %v", err)
			}
			return printServiceDetail(resp, defaultDetailFormat(cmd))
		},
	}
	cmd.Flags().String("cluster", "", "Target cluster")
	return cmd
}

// serviceWatchCmd implements `falak service watch` — server-streaming
// gRPC. Each event is printed with its timestamp.
func serviceWatchCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "watch",
		Short: "Stream Service lifecycle events",
		RunE: func(cmd *cobra.Command, args []string) error {
			cluster, _ := cmd.Flags().GetString("cluster")
			client, err := internal.Connect(cmd)
			if err != nil {
				return err
			}
			defer client.Close()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			stream, err := client.Services.Watch(ctx, &pb.WatchServicesRequest{Cluster: cluster})
			if err != nil {
				return fmt.Errorf("watch: %v", err)
			}
			for {
				ev, err := stream.Recv()
				if err != nil {
					return nil
				}
				ts := ev.Timestamp.AsTime().Format("15:04:05")
				fmt.Printf("[%s] %s\n", ts, ev.Type.String())
			}
		},
	}
	cmd.Flags().String("cluster", "", "Filter by cluster")
	return cmd
}
