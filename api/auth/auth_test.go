package auth

import (
	"context"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	v1 "github.com/tareksalem/falak/api/proto/v1alpha1pb"
)

func TestScopes_NestedAllow(t *testing.T) {
	read := []string{"read"}
	deploy := []string{"deploy"}
	admin := []string{"admin"}

	capGet := "/falak.api.v1alpha1.CapsuleService/Get"        // read
	capCreate := "/falak.api.v1alpha1.CapsuleService/Create"  // deploy
	clusterJoin := "/falak.api.v1alpha1.ClusterService/Join"  // admin
	unknown := "/falak.api.v1alpha1.CapsuleService/SomethingNew"

	// read satisfies read only.
	if err := Allow(read, capGet); err != nil {
		t.Errorf("read must allow Get: %v", err)
	}
	if Allow(read, capCreate) == nil {
		t.Error("read must NOT allow Create (deploy)")
	}
	if Allow(read, clusterJoin) == nil {
		t.Error("read must NOT allow Join (admin)")
	}
	// deploy satisfies deploy + read (nested), not admin.
	if err := Allow(deploy, capCreate); err != nil {
		t.Errorf("deploy must allow Create: %v", err)
	}
	if err := Allow(deploy, capGet); err != nil {
		t.Errorf("deploy must allow Get (nested read): %v", err)
	}
	if Allow(deploy, clusterJoin) == nil {
		t.Error("deploy must NOT allow Join (admin)")
	}
	// admin satisfies everything, including an unknown (default-deny) method.
	for _, m := range []string{capGet, capCreate, clusterJoin, unknown} {
		if err := Allow(admin, m); err != nil {
			t.Errorf("admin must allow %s: %v", m, err)
		}
	}
	// Unknown method is admin-only (fail closed).
	if Allow(deploy, unknown) == nil {
		t.Error("unclassified method must require admin (default-deny)")
	}
	// An unrecognized scope grants nothing.
	if Allow([]string{"superuser"}, capGet) == nil {
		t.Error("unknown scope must not satisfy even read")
	}
}

// TestEveryRegisteredMethodClassified fails if any registered gRPC method is
// absent from the scope table, so a new RPC cannot silently ship unprotected.
func TestEveryRegisteredMethodClassified(t *testing.T) {
	descs := []grpc.ServiceDesc{
		v1.CapsuleService_ServiceDesc,
		v1.ClusterService_ServiceDesc,
		v1.NodeService_ServiceDesc,
		v1.ServiceService_ServiceDesc,
		v1.SystemService_ServiceDesc,
	}
	for _, d := range descs {
		for _, m := range d.Methods {
			full := "/" + d.ServiceName + "/" + m.MethodName
			if !IsMethodClassified(full) {
				t.Errorf("UNCLASSIFIED method %s — add it to methodScopes (fail-closed to admin otherwise)", full)
			}
		}
		for _, s := range d.Streams {
			full := "/" + d.ServiceName + "/" + s.StreamName
			if !IsMethodClassified(full) {
				t.Errorf("UNCLASSIFIED stream %s — add it to methodScopes", full)
			}
		}
	}
}

type fakeVerifier struct {
	id  *Identity
	err error
}

func (f fakeVerifier) VerifyToken(context.Context, string) (*Identity, error) { return f.id, f.err }

func TestAuthnInterceptor_TokenFlow(t *testing.T) {
	handlerRan := false
	var seen *Identity
	handler := func(ctx context.Context, _ any) (any, error) {
		handlerRan = true
		seen, _ = IdentityFromContext(ctx)
		return "ok", nil
	}
	info := &grpc.UnaryServerInfo{FullMethod: "/falak.api.v1alpha1.CapsuleService/Get"}

	// No token → Unauthenticated, handler never runs.
	authn := UnaryAuthnInterceptor(fakeVerifier{id: &Identity{Subject: "x", Scopes: []string{"read"}}})
	_, err := authn(context.Background(), nil, info, handler)
	if status.Code(err) != codes.Unauthenticated {
		t.Fatalf("no token must be Unauthenticated, got %v", err)
	}
	if handlerRan {
		t.Fatal("handler must not run without a valid token")
	}

	// Valid token → identity stashed, handler runs.
	ctx := metadata.NewIncomingContext(context.Background(), metadata.Pairs("authorization", "Bearer flk_v1_abc.def"))
	_, err = authn(ctx, nil, info, handler)
	if err != nil {
		t.Fatalf("valid token must pass: %v", err)
	}
	if !handlerRan || seen == nil || seen.Subject != "x" {
		t.Fatalf("identity not propagated: ran=%v seen=%+v", handlerRan, seen)
	}

	// Verifier rejects → Unauthenticated.
	bad := UnaryAuthnInterceptor(fakeVerifier{err: status.Error(codes.Unauthenticated, "nope")})
	if _, err := bad(ctx, nil, info, handler); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("rejected token must be Unauthenticated, got %v", err)
	}
}

func TestAuthzInterceptor_EnforcesScope(t *testing.T) {
	handler := func(ctx context.Context, _ any) (any, error) { return "ok", nil }
	authz := UnaryAuthzInterceptor()

	// read identity on a deploy method → PermissionDenied.
	ctx := ContextWithIdentity(context.Background(), &Identity{Subject: "ci", Scopes: []string{"read"}})
	info := &grpc.UnaryServerInfo{FullMethod: "/falak.api.v1alpha1.CapsuleService/Create"}
	if _, err := authz(ctx, nil, info, handler); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("read on Create must be PermissionDenied, got %v", err)
	}

	// no identity → Unauthenticated.
	if _, err := authz(context.Background(), nil, info, handler); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("missing identity must be Unauthenticated, got %v", err)
	}

	// deploy identity on Create → allowed.
	ok := ContextWithIdentity(context.Background(), &Identity{Subject: "ci", Scopes: []string{"deploy"}})
	if _, err := authz(ok, nil, info, handler); err != nil {
		t.Fatalf("deploy on Create must pass: %v", err)
	}
}
