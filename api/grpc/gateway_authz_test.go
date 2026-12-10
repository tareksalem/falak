package grpc

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"

	apiauth "github.com/tareksalem/falak/api/auth"
	"github.com/tareksalem/falak/api/core"
)

// TestGatewayDialBack_EnforcesAuthOnREST is the regression guard for the
// REST-bypass hole: the grpc-gateway used to dispatch in-process, skipping the
// interceptor chain entirely, so HTTP callers evaded authn/authz. The gateway
// now dials back through the loopback gRPC server, so REST MUST traverse the
// same authn + authz chain as native gRPC. This test drives the real HTTP
// surface end to end (HTTP client -> gateway -> loopback gRPC -> interceptors).
func TestGatewayDialBack_EnforcesAuthOnREST(t *testing.T) {
	addr := reserveLoopbackAddr(t)

	c := core.New(stubFacade{})
	unary := grpc.ChainUnaryInterceptor(
		apiauth.UnaryAuthnInterceptor(fakeVerifier{}),
		apiauth.UnaryAuthzInterceptor(),
	)
	srv := NewServer(c,
		WithAddr(addr),
		WithGRPCOptions(unary),
		WithMaxPortRetries(0),
	)
	if err := srv.Start(context.Background()); err != nil {
		t.Fatalf("start: %v", err)
	}
	defer srv.Stop()

	base := "http://" + addr
	waitREST(t, base)

	tests := []struct {
		name       string
		method     string
		path       string
		token      string
		wantStatus int // exact match, or 0 to use wantNotIn
		wantNotIn  []int
	}{
		{name: "read route, no token -> 401", method: http.MethodGet, path: "/v1alpha1/system/info", token: "", wantStatus: http.StatusUnauthorized},
		{name: "read route, read token -> 200", method: http.MethodGet, path: "/v1alpha1/system/info", token: "read", wantStatus: http.StatusOK},
		{name: "mutation, read token -> 403", method: http.MethodPost, path: "/v1alpha1/capsules", token: "read", wantStatus: http.StatusForbidden},
		{name: "mutation, admin token passes authz", method: http.MethodPost, path: "/v1alpha1/capsules", token: "admin", wantNotIn: []int{http.StatusUnauthorized, http.StatusForbidden}},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var body io.Reader
			if tc.method == http.MethodPost {
				body = strings.NewReader(`{}`)
			}
			req, err := http.NewRequest(tc.method, base+tc.path, body)
			if err != nil {
				t.Fatal(err)
			}
			if tc.token != "" {
				req.Header.Set("Authorization", "Bearer "+tc.token)
			}
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatalf("request: %v", err)
			}
			defer resp.Body.Close()
			if tc.wantStatus != 0 && resp.StatusCode != tc.wantStatus {
				t.Fatalf("status = %d, want %d", resp.StatusCode, tc.wantStatus)
			}
			for _, bad := range tc.wantNotIn {
				if resp.StatusCode == bad {
					t.Fatalf("authz should have passed but got status %d", resp.StatusCode)
				}
			}
		})
	}
}

// TestGatewayDialBack_OpenByDefault guards the default dev path: with no
// interceptors wired, the dial-back gateway must still serve REST openly (no
// token required), so the plaintext local daemon flow is unchanged.
func TestGatewayDialBack_OpenByDefault(t *testing.T) {
	addr := reserveLoopbackAddr(t)
	srv := NewServer(core.New(stubFacade{}), WithAddr(addr), WithMaxPortRetries(0))
	if err := srv.Start(context.Background()); err != nil {
		t.Fatalf("start: %v", err)
	}
	defer srv.Stop()

	base := "http://" + addr
	waitREST(t, base)

	resp, err := http.Get(base + "/v1alpha1/system/info")
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("open REST status = %d, want 200", resp.StatusCode)
	}
}

// reserveLoopbackAddr binds a concrete free loopback port and releases it, so
// the server binds a known address (Start does not resolve the OS-assigned
// port back out of a ":0" bind).
func reserveLoopbackAddr(t *testing.T) string {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve port: %v", err)
	}
	addr := lis.Addr().String()
	lis.Close()
	return addr
}

// waitREST blocks until the REST health endpoint answers, so the test does not
// race the server's serve goroutine.
func waitREST(t *testing.T, base string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		resp, err := http.Get(base + "/healthz")
		if err == nil {
			resp.Body.Close()
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("api server did not become ready at %s", base)
}

// fakeVerifier accepts the literal tokens "read" and "admin" (mapping to the
// matching scope) and rejects everything else.
type fakeVerifier struct{}

func (fakeVerifier) VerifyToken(_ context.Context, raw string) (*apiauth.Identity, error) {
	switch raw {
	case "read":
		return &apiauth.Identity{Subject: "reader", Scopes: []string{string(apiauth.ScopeEnum.Read())}, TokenID: "t-read"}, nil
	case "admin":
		return &apiauth.Identity{Subject: "admin", Scopes: []string{string(apiauth.ScopeEnum.Admin())}, TokenID: "t-admin"}, nil
	default:
		return nil, fmt.Errorf("unknown token")
	}
}

// stubFacade is a no-op core.NodeFacade sufficient for the read/mutation routes
// exercised above.
type stubFacade struct{}

func (stubFacade) NodeID() string        { return "node-test" }
func (stubFacade) NodeName() string      { return "test" }
func (stubFacade) ListenAddrs() []string { return nil }
func (stubFacade) IsReady() bool         { return true }
func (stubFacade) StartedAt() time.Time  { return time.Now() }

func (stubFacade) CapsuleCreate(context.Context, string, core.CreateCapsuleRequest) (*core.CapsuleResource, error) {
	return &core.CapsuleResource{}, nil
}
func (stubFacade) CapsuleGet(context.Context, string) (*core.CapsuleResource, error) {
	return &core.CapsuleResource{}, nil
}
func (stubFacade) CapsuleList(context.Context, core.ListCapsulesRequest) (*core.ListCapsulesResponse, error) {
	return &core.ListCapsulesResponse{}, nil
}
func (stubFacade) CapsuleDelete(context.Context, string) error { return nil }
func (stubFacade) CapsuleUpdate(context.Context, core.UpdateCapsuleRequest) (*core.CapsuleResource, error) {
	return &core.CapsuleResource{}, nil
}
func (stubFacade) ClusterJoin(context.Context, core.JoinClusterRequest) error { return nil }
func (stubFacade) ClusterLeave(context.Context, string) error                 { return nil }
func (stubFacade) ClusterList(context.Context) (*core.ListClustersResponse, error) {
	return &core.ListClustersResponse{}, nil
}
func (stubFacade) NodeList(context.Context, core.ListNodesRequest) (*core.ListNodesResponse, error) {
	return &core.ListNodesResponse{}, nil
}
func (stubFacade) NodeGet(context.Context, string, string) (*core.NodeResource, error) {
	return &core.NodeResource{}, nil
}
func (stubFacade) WatchEvents(context.Context, string) (<-chan core.WatchEvent, error) {
	ch := make(chan core.WatchEvent)
	close(ch)
	return ch, nil
}
