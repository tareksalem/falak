// Package apitoken mints and verifies Falak API bearer tokens (M2). A token is
// signed by the cluster's derived API-token key (clusterkeys.DeriveAPITokenKey),
// so any node re-derives the key from the PSK and verifies any token OFFLINE —
// no central issuer, no token store to replicate. This is the decentralized-
// native analogue of a cluster-signed JWT, minus the JWT `alg` footgun class:
// the algorithm is fixed (Ed25519 over a hardened length-prefixed canonical
// form) and never taken from the token.
//
// Encoding: token = "flk_v1_" + base64url(JSON(claims)) + "." + base64url(sig).
// The claims travel as JSON for easy parsing, but the SIGNATURE is over the
// length-prefixed canonical form (reusing node/internal/signing, the same
// ambiguity-safe encoder the cluster certs use). A tampered JSON claim
// recomputes to a different canonical form and fails verification, so JSON
// malleability cannot forge or alter a token.
package apitoken

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/tareksalem/falak/node/auth/clusterkeys"
	"github.com/tareksalem/falak/node/internal/signing"
)

const (
	// TokenPrefix namespaces Falak tokens and pins the wire version.
	TokenPrefix = "flk_v1_"
	// Version is the current claims/format version.
	Version = uint32(1)
	// DefaultSkew is the default clock-skew allowance applied to expiry.
	DefaultSkew = 60 * time.Second
)

// Claims is the token payload. Scopes are the coarse authz grants
// (read/deploy/admin — enforced by the api authz layer). ExpiresAt == 0 means
// non-expiring (discouraged).
type Claims struct {
	Version      uint32   `json:"v"`
	TokenID      string   `json:"tid"`
	ClusterPath  string   `json:"cp"`
	Subject      string   `json:"sub"`
	Scopes       []string `json:"scp"`
	IssuedAt     int64    `json:"iat"`
	ExpiresAt    int64    `json:"exp"`
	IssuerNodeID string   `json:"iss"`
}

// KeyProvider resolves the API-token key for a cluster, returning false when
// this node does not serve that cluster. The node's Authenticator implements it
// by deriving the key from the PSK — no network, no shared state.
type KeyProvider interface {
	APITokenKey(clusterPath string) (*clusterkeys.APITokenKey, bool)
}

// canonicalBytes is the unambiguous length-prefixed form that is signed and
// verified. Scopes are sorted so the signed form is order-independent; integers
// are fixed 8-byte big-endian fields.
func canonicalBytes(c Claims) []byte {
	scopes := append([]string(nil), c.Scopes...)
	sort.Strings(scopes)
	b := signing.NewBuffer(128)
	b.WriteField(u64(uint64(c.Version)))
	b.WriteString(c.TokenID)
	b.WriteString(c.ClusterPath)
	b.WriteString(c.Subject)
	b.WriteStrings(scopes)
	b.WriteField(u64(uint64(c.IssuedAt)))
	b.WriteField(u64(uint64(c.ExpiresAt)))
	b.WriteString(c.IssuerNodeID)
	return b.Bytes()
}

func u64(v uint64) []byte {
	var x [8]byte
	binary.BigEndian.PutUint64(x[:], v)
	return x[:]
}

// Mint signs claims with the cluster API-token key and returns the bearer token.
func Mint(key *clusterkeys.APITokenKey, c Claims) (string, error) {
	if key == nil {
		return "", fmt.Errorf("api token key is required")
	}
	if c.ClusterPath == "" {
		return "", fmt.Errorf("claims missing cluster path")
	}
	c.Version = Version
	blob, err := json.Marshal(c)
	if err != nil {
		return "", fmt.Errorf("marshal claims: %w", err)
	}
	sig := key.Sign(canonicalBytes(c))
	enc := base64.RawURLEncoding
	return TokenPrefix + enc.EncodeToString(blob) + "." + enc.EncodeToString(sig), nil
}

// Verify parses and validates a bearer token OFFLINE: resolve the signing key
// for the token's cluster from keys, verify the Ed25519 signature over the
// canonical form, and check expiry with a skew allowance. Returns the validated
// claims. Every failure returns a non-nil error and nil claims.
func Verify(token string, keys KeyProvider, now time.Time, skew time.Duration) (*Claims, error) {
	if keys == nil {
		return nil, fmt.Errorf("no key provider")
	}
	if !strings.HasPrefix(token, TokenPrefix) {
		return nil, fmt.Errorf("not a falak token")
	}
	rest := strings.TrimPrefix(token, TokenPrefix)
	dot := strings.IndexByte(rest, '.')
	if dot < 0 {
		return nil, fmt.Errorf("malformed token: missing signature separator")
	}
	enc := base64.RawURLEncoding
	blob, err := enc.DecodeString(rest[:dot])
	if err != nil {
		return nil, fmt.Errorf("decode claims: %w", err)
	}
	sig, err := enc.DecodeString(rest[dot+1:])
	if err != nil {
		return nil, fmt.Errorf("decode signature: %w", err)
	}

	var c Claims
	if err := json.Unmarshal(blob, &c); err != nil {
		return nil, fmt.Errorf("unmarshal claims: %w", err)
	}
	if c.Version != Version {
		return nil, fmt.Errorf("unsupported token version %d", c.Version)
	}
	if c.ClusterPath == "" {
		return nil, fmt.Errorf("token missing cluster path")
	}

	key, ok := keys.APITokenKey(c.ClusterPath)
	if !ok || key == nil {
		return nil, fmt.Errorf("no API token key for cluster %q", c.ClusterPath)
	}
	if len(sig) != ed25519.SignatureSize || !key.Verify(canonicalBytes(c), sig) {
		return nil, fmt.Errorf("invalid token signature")
	}

	if skew < 0 {
		skew = 0
	}
	if c.ExpiresAt != 0 && now.After(time.Unix(c.ExpiresAt, 0).Add(skew)) {
		return nil, fmt.Errorf("token expired")
	}
	return &c, nil
}
