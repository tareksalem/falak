package main

import (
	"fmt"
	"os"

	"github.com/spf13/cobra"

	"github.com/tareksalem/falak/falak/internal"
)

func configUseContextCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "use-context [name]",
		Short: "Switch the active context",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := internal.LoadConfig()
			if err != nil {
				return fmt.Errorf("load config: %w", err)
			}
			if _, ok := cfg.Contexts[args[0]]; !ok {
				return fmt.Errorf("context %q not found — run `falak config set-context %s --endpoint <host:port>`", args[0], args[0])
			}
			cfg.CurrentContext = args[0]
			if err := internal.SaveConfig(cfg); err != nil {
				return fmt.Errorf("save config: %w", err)
			}
			fmt.Fprintf(cmd.OutOrStdout(), "switched to context %q\n", args[0])
			return nil
		},
	}
}

func configListContextsCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "list-contexts",
		Short: "List configured contexts",
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := internal.LoadConfig()
			if err != nil {
				return fmt.Errorf("load config: %w", err)
			}
			if len(cfg.Contexts) == 0 {
				fmt.Fprintln(cmd.OutOrStdout(), "no contexts configured")
				return nil
			}
			t := internal.NewTable(os.Stdout, "CURRENT", "NAME", "ENDPOINT", "CLUSTER", "INSECURE")
			for name, ctx := range cfg.Contexts {
				marker := ""
				if name == cfg.CurrentContext {
					marker = "*"
				}
				insecure := "no"
				if ctx.Insecure {
					insecure = "yes"
				}
				t.Row(marker, name, ctx.Endpoint, ctx.Cluster, insecure)
			}
			t.Flush()
			return nil
		},
	}
}

func configSetContextCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "set-context [name]",
		Short: "Create or update a context",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := internal.LoadConfig()
			if err != nil {
				return fmt.Errorf("load config: %w", err)
			}

			endpoint, _ := cmd.Flags().GetString("endpoint")
			cluster, _ := cmd.Flags().GetString("cluster")
			caCert, _ := cmd.Flags().GetString("ca-cert")
			token, _ := cmd.Flags().GetString("token")
			insecure, _ := cmd.Flags().GetBool("insecure")
			setCurrent, _ := cmd.Flags().GetBool("set-current")

			existing := cfg.Contexts[args[0]]
			if endpoint != "" {
				existing.Endpoint = endpoint
			}
			if cluster != "" {
				existing.Cluster = cluster
			}
			if caCert != "" {
				existing.CACert = caCert
			}
			if token != "" {
				existing.Token = token
			}
			if cmd.Flags().Changed("insecure") {
				existing.Insecure = insecure
			}

			cfg.Contexts[args[0]] = existing
			if setCurrent || cfg.CurrentContext == "" {
				cfg.CurrentContext = args[0]
			}
			if err := internal.SaveConfig(cfg); err != nil {
				return fmt.Errorf("save config: %w", err)
			}
			fmt.Fprintf(cmd.OutOrStdout(), "context %q saved\n", args[0])
			return nil
		},
	}
	cmd.Flags().String("endpoint", "", "API endpoint (host:port)")
	cmd.Flags().String("cluster", "", "Default cluster path for this context")
	cmd.Flags().String("ca-cert", "", "Path to CA cert (for mTLS)")
	cmd.Flags().String("token", "", "Bearer token")
	cmd.Flags().Bool("insecure", false, "Skip TLS verification")
	cmd.Flags().Bool("set-current", false, "Also set as the active context")
	return cmd
}
