package main

import (
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"

	apiauth "github.com/tareksalem/falak/api/auth"
	"github.com/tareksalem/falak/node/auth/apitoken"
	"github.com/tareksalem/falak/node/auth/clusterkeys"
)

// newTokenCmd is the `falak token` command group. Tokens are minted OFFLINE
// from the cluster PSK — the same secret the daemon derives its signing key
// from — so no running daemon or central token store is involved. Holding the
// PSK already grants full cluster control, so minting from it is not a
// privilege escalation; it is the natural admin capability.
func newTokenCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "token",
		Short: "Mint API bearer tokens (offline, from the cluster PSK)",
		Long: `Mint API bearer tokens for the Falak HTTP/gRPC API.

Tokens are signed offline with a key derived from the cluster PSK and are
verified offline by any node in the cluster — there is no central token
store. Scopes are nested: admin includes deploy includes read.`,
	}
	cmd.AddCommand(tokenCreateCmd())
	return cmd
}

func tokenCreateCmd() *cobra.Command {
	var (
		psk       string
		pskFile   string
		cluster   string
		subject   string
		scopesCSV string
		ttl       time.Duration
	)
	cmd := &cobra.Command{
		Use:   "create",
		Short: "Mint a new bearer token",
		Long: `Mint a bearer token for a subject with the given scopes.

The PSK is read from --psk, --psk-file, or the FALAK_PSK environment variable
(in that order). The token is printed to stdout.

Examples:
  falak token create --cluster us-east/dc1/prod --psk $PSK --subject ci --scope deploy --ttl 24h
  falak token create --cluster us-east/dc1/prod --psk-file ./psk --subject ops --scope admin`,
		RunE: func(cmd *cobra.Command, args []string) error {
			pskBytes, err := resolvePSK(psk, pskFile)
			if err != nil {
				return err
			}
			if cluster == "" {
				return fmt.Errorf("--cluster is required (must match the daemon's --cluster path)")
			}
			if subject == "" {
				return fmt.Errorf("--subject is required (names the token holder, for audit)")
			}
			scopes, err := parseScopes(scopesCSV)
			if err != nil {
				return err
			}

			key, err := clusterkeys.DeriveAPITokenKey(pskBytes, cluster)
			if err != nil {
				return fmt.Errorf("derive token key: %w", err)
			}
			now := time.Now()
			var exp int64
			if ttl > 0 {
				exp = now.Add(ttl).Unix()
			}
			tok, err := apitoken.Mint(key, apitoken.Claims{
				TokenID:      newTokenID(),
				ClusterPath:  cluster,
				Subject:      subject,
				Scopes:       scopes,
				IssuedAt:     now.Unix(),
				ExpiresAt:    exp,
				IssuerNodeID: "offline-cli",
			})
			if err != nil {
				return fmt.Errorf("mint token: %w", err)
			}
			fmt.Println(tok)
			return nil
		},
	}
	cmd.Flags().StringVar(&psk, "psk", "", "Cluster pre-shared key (or use --psk-file / FALAK_PSK)")
	cmd.Flags().StringVar(&pskFile, "psk-file", "", "Path to a file containing the cluster PSK")
	cmd.Flags().StringVar(&cluster, "cluster", "", "Cluster path (must match the daemon's --cluster)")
	cmd.Flags().StringVar(&subject, "subject", "", "Subject the token is issued to (for audit)")
	cmd.Flags().StringVar(&scopesCSV, "scope", "read", "Comma-separated scopes: read, deploy, admin (nested)")
	cmd.Flags().DurationVar(&ttl, "ttl", 0, "Token lifetime. 0 = non-expiring.")
	return cmd
}

// resolvePSK loads the PSK from the flag, a file, or FALAK_PSK, in that order.
func resolvePSK(psk, pskFile string) ([]byte, error) {
	if psk != "" {
		return []byte(psk), nil
	}
	if pskFile != "" {
		b, err := os.ReadFile(pskFile)
		if err != nil {
			return nil, fmt.Errorf("read --psk-file: %w", err)
		}
		return []byte(strings.TrimSpace(string(b))), nil
	}
	if env := os.Getenv("FALAK_PSK"); env != "" {
		return []byte(env), nil
	}
	return nil, fmt.Errorf("no PSK provided (use --psk, --psk-file, or FALAK_PSK)")
}

// parseScopes validates a comma-separated scope list against the known scopes.
func parseScopes(csv string) ([]string, error) {
	valid := map[string]bool{
		string(apiauth.ScopeEnum.Read()):   true,
		string(apiauth.ScopeEnum.Deploy()): true,
		string(apiauth.ScopeEnum.Admin()):  true,
	}
	var out []string
	for _, s := range strings.Split(csv, ",") {
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}
		if !valid[s] {
			return nil, fmt.Errorf("unknown scope %q (valid: read, deploy, admin)", s)
		}
		out = append(out, s)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("at least one --scope is required")
	}
	return out, nil
}
