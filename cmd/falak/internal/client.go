package internal

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"os"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"

	pb "github.com/tareksalem/falak/api/proto/v1alpha1pb"
)

// GRPCClient holds the gRPC connection and typed service stubs.
type GRPCClient struct {
	conn     *grpc.ClientConn
	Capsules pb.CapsuleServiceClient
	// Services is the typed stub for the ServiceService — the
	// traffic-management surface added in Phase 11B.20.
	Services pb.ServiceServiceClient
	// Clusters is the typed stub for the ClusterService.
	Clusters pb.ClusterServiceClient
	// System is the typed stub for the SystemService.
	System pb.SystemServiceClient
	// Nodes is the typed stub for the NodeService — preferred over
	// ClusterService.Members for node-only operations.
	Nodes pb.NodeServiceClient
}

// Conn returns the underlying gRPC connection. Useful for instantiating
// ad-hoc service stubs when the typed accessors above are insufficient.
func (c *GRPCClient) Conn() *grpc.ClientConn { return c.conn }

// NewGRPCClient creates a gRPC client from a CLI context. If the context
// has insecure=true or the --insecure flag is set, TLS is disabled.
func NewGRPCClient(ctx *CLIContext, insecureFlag bool) (*GRPCClient, error) {
	endpoint := ctx.Endpoint
	if endpoint == "" {
		return nil, fmt.Errorf("no endpoint configured in context")
	}

	var opts []grpc.DialOption

	if ctx.Insecure || insecureFlag {
		opts = append(opts, grpc.WithTransportCredentials(insecure.NewCredentials()))
	} else {
		tlsCfg := &tls.Config{MinVersion: tls.VersionTLS13}

		if ctx.CACert != "" {
			caCert, err := os.ReadFile(ctx.CACert)
			if err != nil {
				return nil, fmt.Errorf("load CA cert: %w", err)
			}
			pool := x509.NewCertPool()
			if !pool.AppendCertsFromPEM(caCert) {
				return nil, fmt.Errorf("failed to parse CA cert")
			}
			tlsCfg.RootCAs = pool
		}

		opts = append(opts, grpc.WithTransportCredentials(credentials.NewTLS(tlsCfg)))
	}

	if ctx.Token != "" {
		opts = append(opts, grpc.WithPerRPCCredentials(&tokenAuth{token: ctx.Token}))
	}

	conn, err := grpc.NewClient(endpoint, opts...)
	if err != nil {
		return nil, fmt.Errorf("connect to %s: %w", endpoint, err)
	}

	return &GRPCClient{
		conn:     conn,
		Capsules: pb.NewCapsuleServiceClient(conn),
		Services: pb.NewServiceServiceClient(conn),
		Clusters: pb.NewClusterServiceClient(conn),
		System:   pb.NewSystemServiceClient(conn),
		Nodes:    pb.NewNodeServiceClient(conn),
	}, nil
}

// Close closes the gRPC connection.
func (c *GRPCClient) Close() error {
	return c.conn.Close()
}

// tokenAuth implements grpc.PerRPCCredentials for bearer token auth.
type tokenAuth struct {
	token string
}

func (t *tokenAuth) GetRequestMetadata(_ context.Context, _ ...string) (map[string]string, error) {
	return map[string]string{"authorization": "Bearer " + t.token}, nil
}

func (t *tokenAuth) RequireTransportSecurity() bool {
	return false // allow insecure for dev
}
