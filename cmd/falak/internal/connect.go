package internal

import (
	"fmt"
	"os"
	"strings"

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
	// ad-hoc context from that daemon's registry entry and short-circuits the
	// config lookup. --endpoint still wins if both are given.
	if nodeName != "" && endpointOverride == "" {
		entry, err := LookupDaemon(nodeName)
		if err != nil {
			return nil, err
		}
		return connectLocalDaemon(entry, insecureFlag)
	}

	// Zero-config fallback: no --context, --endpoint, or --node, and no config
	// context resolvable, but exactly one local daemon is registered — target
	// it. This keeps `falak <cmd>` working out of the box, including against a
	// secure-by-default daemon (whose registry entry carries the CA + token).
	if contextName == "" && endpointOverride == "" {
		if _, err := ResolveContext(""); err != nil {
			if entries, lerr := ListDaemons(); lerr == nil && len(entries) == 1 {
				return connectLocalDaemon(&entries[0], insecureFlag)
			}
		}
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

// connectLocalDaemon builds a client for a co-located daemon from its registry
// entry. A secure daemon's entry carries the CA cert path and a token file the
// CLI reads (same user/home as the daemon); a plaintext daemon connects over
// h2c. An explicit --insecure forces plaintext.
func connectLocalDaemon(entry *DaemonEntry, insecureFlag bool) (*GRPCClient, error) {
	if entry.Secure && !insecureFlag {
		token, err := os.ReadFile(entry.TokenPath)
		if err != nil {
			return nil, fmt.Errorf("read local daemon token %s: %w (run as the daemon's user)", entry.TokenPath, err)
		}
		ctx := &CLIContext{
			Endpoint: entry.Endpoint,
			CACert:   entry.CACertPath,
			Token:    strings.TrimSpace(string(token)),
		}
		return NewGRPCClient(ctx, false)
	}
	// Plaintext local daemon (or --insecure): h2c, no token.
	ctx := &CLIContext{Endpoint: entry.Endpoint, Insecure: true}
	return NewGRPCClient(ctx, insecureFlag)
}

// GetOutputFormat reads the --output flag from the command.
func GetOutputFormat(cmd *cobra.Command) OutputFormat {
	s, _ := cmd.Flags().GetString("output")
	return ParseOutputFormat(s)
}
