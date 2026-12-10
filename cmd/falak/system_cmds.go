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

func systemInfoCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "info",
		Short: "Show daemon system info",
		RunE: func(cmd *cobra.Command, args []string) error {
			client, err := internal.Connect(cmd)
			if err != nil {
				return err
			}
			defer client.Close()

			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()

			info, err := client.System.Info(ctx, &pb.SystemInfoRequest{})
			if err != nil {
				return fmt.Errorf("system info: %v", err)
			}

			format := internal.GetOutputFormat(cmd)
			switch format {
			case internal.FormatJSON:
				return internal.PrintJSON(os.Stdout, info)
			case internal.FormatYAML:
				return internal.PrintYAML(os.Stdout, info)
			default:
				fmt.Fprintf(cmd.OutOrStdout(),
					"node:     %s (%s)\nversion:  %s\ngo:       %s\nplatform: %s\nuptime:   %ds\nclusters: %s\n",
					info.NodeName, info.NodeId, info.Version, info.GoVersion,
					info.Platform, info.UptimeSeconds, strings.Join(info.Clusters, ","))
			}
			return nil
		},
	}
}
