package main

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/hex"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"time"

	"go.uber.org/zap"
	"google.golang.org/grpc"

	apiauth "github.com/tareksalem/falak/api/auth"
	apigrpc "github.com/tareksalem/falak/api/grpc"
	"github.com/tareksalem/falak/node"
	"github.com/tareksalem/falak/node/auth/apitoken"
	"github.com/tareksalem/falak/node/auth/certs"
	"github.com/tareksalem/falak/node/auth/clusterkeys"
)

// apiSecurityConfig turns on the M2 API security posture (TLS + token authz +
// audit). A nil *apiSecurityConfig keeps the API plaintext + unauthenticated —
// the local/dev default — so existing callers are unaffected until an operator
// opts in. This is the composition root: the ONLY place api and node are
// bridged, keeping the api module decoupled from node.
type apiSecurityConfig struct {
	ClusterPath  string        // cluster whose derived keys anchor TLS + tokens
	ClusterDir   string        // where the bootstrap-admin token file is written
	ExtraSANs    []string      // operator-declared server-cert SANs (--api-tls-san)
	BootstrapTTL time.Duration // 0 = non-expiring bootstrap token
	AuditLogger  *zap.Logger   // sink for the audit interceptor
}

// nodeTokenKeyProvider adapts *node.Node to apitoken.KeyProvider so token
// verification resolves the per-cluster signing key by PSK derivation (offline).
type nodeTokenKeyProvider struct{ n *node.Node }

func (p nodeTokenKeyProvider) APITokenKey(clusterPath string) (*clusterkeys.APITokenKey, bool) {
	return p.n.APITokenKey(clusterPath)
}

// tokenVerifier adapts node/auth/apitoken.Verify to the api/auth.TokenVerifier
// port, mapping verified claims down to the transport-neutral Identity.
type tokenVerifier struct{ keys apitoken.KeyProvider }

func (v tokenVerifier) VerifyToken(_ context.Context, raw string) (*apiauth.Identity, error) {
	claims, err := apitoken.Verify(raw, v.keys, time.Now(), apitoken.DefaultSkew)
	if err != nil {
		return nil, err
	}
	return &apiauth.Identity{Subject: claims.Subject, Scopes: claims.Scopes, TokenID: claims.TokenID}, nil
}

// loggerAuditSink is the beta-minimum audit sink: it writes each mutation as a
// structured log line via a dedicated audit logger. A rotated file + event-bus
// fan-out is a documented fast-follow.
type loggerAuditSink struct{ log *zap.Logger }

func (s loggerAuditSink) Record(e apiauth.AuditEntry) {
	if s.log == nil {
		return
	}
	s.log.Info("api audit",
		zap.Time("ts", e.Timestamp),
		zap.String("subject", e.Subject),
		zap.Strings("scopes", e.Scopes),
		zap.String("token_id", e.TokenID),
		zap.String("method", e.Method),
		zap.String("source", e.SourceAddr),
		zap.String("result", e.ResultCode),
		zap.String("error", e.Err),
	)
}

// buildAPITLSConfig derives the deterministic x509 cluster CA from the node's
// root key and mints an ephemeral server leaf (SANs = localhost set + operator
// --api-tls-san). Returns a server tls.Config advertising h2/http1.1 via ALPN.
func buildAPITLSConfig(n *node.Node, clusterPath string, extraSANs []string) (*tls.Config, error) {
	rootKey, ok := n.ClusterRootKey(clusterPath)
	if !ok {
		return nil, fmt.Errorf("no cluster root key for %q (node not joined to that cluster)", clusterPath)
	}
	caCertPEM, caKeyPEM, err := certs.ClusterTLSCA(clusterPath, rootKey)
	if err != nil {
		return nil, fmt.Errorf("build cluster TLS CA: %w", err)
	}
	dnsSANs := append([]string{"localhost"}, extraSANs...)
	ipSANs := []net.IP{net.ParseIP("127.0.0.1"), net.ParseIP("::1")}
	leafPEM, leafKeyPEM, err := certs.IssueServerLeaf(caCertPEM, caKeyPEM, dnsSANs, ipSANs, certs.DefaultServerLeafValidity)
	if err != nil {
		return nil, fmt.Errorf("issue api server leaf: %w", err)
	}
	pair, err := tls.X509KeyPair(leafPEM, leafKeyPEM)
	if err != nil {
		return nil, fmt.Errorf("load api server leaf: %w", err)
	}
	return &tls.Config{
		Certificates: []tls.Certificate{pair},
		NextProtos:   []string{"h2", "http/1.1"},
		MinVersion:   tls.VersionTLS12,
	}, nil
}

// secureAPIServerOptions assembles the M2 server options: TLS + the interceptor
// chain (authn → authz → audit) for both unary and stream RPCs. The api layer
// never imports node — the token verifier and key provider are injected here.
func secureAPIServerOptions(n *node.Node, sec *apiSecurityConfig) ([]apigrpc.ServerOption, error) {
	tlsCfg, err := buildAPITLSConfig(n, sec.ClusterPath, sec.ExtraSANs)
	if err != nil {
		return nil, err
	}
	verifier := tokenVerifier{keys: nodeTokenKeyProvider{n: n}}
	sink := loggerAuditSink{log: sec.AuditLogger}

	unary := grpc.ChainUnaryInterceptor(
		apiauth.UnaryAuthnInterceptor(verifier),
		apiauth.UnaryAuthzInterceptor(),
		apiauth.UnaryAuditInterceptor(sink),
	)
	stream := grpc.ChainStreamInterceptor(
		apiauth.StreamAuthnInterceptor(verifier),
		apiauth.StreamAuthzInterceptor(),
		apiauth.StreamAuditInterceptor(sink),
	)
	return []apigrpc.ServerOption{
		apigrpc.WithGRPCOptions(unary, stream),
		apigrpc.WithTLSConfig(tlsCfg),
	}, nil
}

// mintBootstrapAdminToken mints an admin-scoped token for the cluster and writes
// it to <ClusterDir>/bootstrap-admin.token (0600). Local trust = file
// ownership: whoever owns the box already holds the PSK, so this breaks the
// chicken-and-egg of "need a token to mint a token". Returns the file path.
func mintBootstrapAdminToken(n *node.Node, sec *apiSecurityConfig) (string, error) {
	key, ok := n.APITokenKey(sec.ClusterPath)
	if !ok {
		return "", fmt.Errorf("no API token key for %q", sec.ClusterPath)
	}
	now := time.Now()
	var exp int64
	if sec.BootstrapTTL > 0 {
		exp = now.Add(sec.BootstrapTTL).Unix()
	}
	tok, err := apitoken.Mint(key, apitoken.Claims{
		TokenID:      newTokenID(),
		ClusterPath:  sec.ClusterPath,
		Subject:      "bootstrap-admin",
		Scopes:       []string{string(apiauth.ScopeEnum.Admin())},
		IssuedAt:     now.Unix(),
		ExpiresAt:    exp,
		IssuerNodeID: n.ID().String(),
	})
	if err != nil {
		return "", fmt.Errorf("mint bootstrap token: %w", err)
	}
	if err := os.MkdirAll(sec.ClusterDir, 0o700); err != nil {
		return "", fmt.Errorf("bootstrap token dir: %w", err)
	}
	path := filepath.Join(sec.ClusterDir, "bootstrap-admin.token")
	if err := os.WriteFile(path, []byte(tok+"\n"), 0o600); err != nil {
		return "", fmt.Errorf("write bootstrap token: %w", err)
	}
	return path, nil
}

// writeAPICACert writes the cluster's deterministic TLS CA certificate (public;
// not the key) to <ClusterDir>/api-ca.pem so a TLS client (the falak CLI) can
// trust the API server's leaf. The client cannot skip verification — its
// "insecure" path is plaintext, which a TLS server rejects — so this file is
// the required trust anchor. Returns the file path.
func writeAPICACert(n *node.Node, sec *apiSecurityConfig) (string, error) {
	rootKey, ok := n.ClusterRootKey(sec.ClusterPath)
	if !ok {
		return "", fmt.Errorf("no cluster root key for %q", sec.ClusterPath)
	}
	caCertPEM, _, err := certs.ClusterTLSCA(sec.ClusterPath, rootKey)
	if err != nil {
		return "", fmt.Errorf("build cluster TLS CA: %w", err)
	}
	if err := os.MkdirAll(sec.ClusterDir, 0o700); err != nil {
		return "", fmt.Errorf("ca cert dir: %w", err)
	}
	path := filepath.Join(sec.ClusterDir, "api-ca.pem")
	if err := os.WriteFile(path, caCertPEM, 0o644); err != nil {
		return "", fmt.Errorf("write ca cert: %w", err)
	}
	return path, nil
}

// newTokenID returns a random 128-bit hex identifier for a token (audit handle;
// future revocation key).
func newTokenID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("t-%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b[:])
}
