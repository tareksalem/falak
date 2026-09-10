package internal

import (
	"fmt"

	"github.com/spf13/cobra"
)

// Connect reads the CLI context from flags and creates a gRPC client.
// Callers must defer client.Close().
//
// Endpoint resolution precedence (highest first):
//  1. --endpoint host:port (explicit override, wins over everything)
//  2. --node <name>        (look up a local daemon's registered endpoint)
//  3. --context / current-context from ~/.falak/config
func Connect(cmd *cobra.Command) (*GRPCClient, error) {
	contextName, _ := cmd.Flags().GetString("context")
	insecureFlag, _ := cmd.Flags().GetBool("insecure")
	endpointOverride, _ := cmd.Flags().GetString("endpoint")
	nodeName, _ := cmd.Flags().GetString("node")

	// --node targets a local daemon by name via the registry. It builds an
	// ad-hoc context for that daemon's loopback endpoint and short-circuits
	// the config lookup. --endpoint still wins if both are given.
	if nodeName != "" && endpointOverride == "" {
		entry, err := LookupDaemon(nodeName)
		if err != nil {
			return nil, err
		}
		// Local daemons speak plain h2c on an auto-shifted port — there is
		// no TLS to verify, so default the ad-hoc context to insecure.
		ctx := &CLIContext{Endpoint: entry.Endpoint, Insecure: true}
		return NewGRPCClient(ctx, insecureFlag)
	}

	ctx, err := ResolveContext(contextName)
	if err != nil {
		// If no config but --endpoint is provided, create an ad-hoc context.
		if endpointOverride != "" {
			ctx = &CLIContext{
				Endpoint: endpointOverride,
				Insecure: insecureFlag,
			}
		} else {
			return nil, fmt.Errorf("cannot connect: %w", err)
		}
	}

	if endpointOverride != "" {
		ctx.Endpoint = endpointOverride
	}

	return NewGRPCClient(ctx, insecureFlag)
}

// GetOutputFormat reads the --output flag from the command.
func GetOutputFormat(cmd *cobra.Command) OutputFormat {
	s, _ := cmd.Flags().GetString("output")
	return ParseOutputFormat(s)
}
