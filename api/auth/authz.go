package auth

import (
	"context"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Scope is a coarse API authorization grant. The three scopes are NESTED:
// admin ⊇ deploy ⊇ read. Holding a higher scope satisfies any lower
// requirement. Fine-grained per-resource RBAC is post-beta (M2 plan Decision 3).
type Scope string

const (
	scopeRead   Scope = "read"
	scopeDeploy Scope = "deploy"
	scopeAdmin  Scope = "admin"
)

type scopeEnum struct{}

// ScopeEnum is the public accessor for Scope values (project enum pattern).
var ScopeEnum scopeEnum

func (scopeEnum) Read() Scope   { return scopeRead }
func (scopeEnum) Deploy() Scope { return scopeDeploy }
func (scopeEnum) Admin() Scope  { return scopeAdmin }

// scopeRank ranks the nested scopes so a caller's highest grant can be compared
// against a method's requirement. Unknown scope strings rank 0 (no privilege) —
// an unrecognized grant never satisfies anything.
func scopeRank(s Scope) int {
	switch s {
	case scopeRead:
		return 1
	case scopeDeploy:
		return 2
	case scopeAdmin:
		return 3
	default:
		return 0
	}
}

// methodScopes is the static gRPC-method → required-scope table. It IS the
// authorization boundary: a method absent from it is treated as admin-only
// (default-deny, see RequiredScope), and a test asserts every registered method
// is classified so a new RPC can never silently ship unprotected.
var methodScopes = map[string]Scope{
	// read — Get / List / Watch / Logs / Members / Health / Info / Version
	"/falak.api.v1alpha1.CapsuleService/Get":     scopeRead,
	"/falak.api.v1alpha1.CapsuleService/List":    scopeRead,
	"/falak.api.v1alpha1.CapsuleService/Watch":   scopeRead,
	"/falak.api.v1alpha1.CapsuleService/Logs":    scopeRead,
	"/falak.api.v1alpha1.ClusterService/List":    scopeRead,
	"/falak.api.v1alpha1.ClusterService/Members": scopeRead,
	"/falak.api.v1alpha1.NodeService/List":       scopeRead,
	"/falak.api.v1alpha1.NodeService/Get":        scopeRead,
	"/falak.api.v1alpha1.NodeService/Health":     scopeRead,
	"/falak.api.v1alpha1.ServiceService/Get":     scopeRead,
	"/falak.api.v1alpha1.ServiceService/List":    scopeRead,
	"/falak.api.v1alpha1.ServiceService/Watch":   scopeRead,
	"/falak.api.v1alpha1.SystemService/Info":     scopeRead,
	"/falak.api.v1alpha1.SystemService/Version":  scopeRead,

	// deploy — workload mutations
	"/falak.api.v1alpha1.CapsuleService/Create":         scopeDeploy,
	"/falak.api.v1alpha1.CapsuleService/Update":         scopeDeploy,
	"/falak.api.v1alpha1.CapsuleService/Delete":         scopeDeploy,
	"/falak.api.v1alpha1.ServiceService/Create":         scopeDeploy,
	"/falak.api.v1alpha1.ServiceService/Update":         scopeDeploy,
	"/falak.api.v1alpha1.ServiceService/Delete":         scopeDeploy,
	"/falak.api.v1alpha1.ServiceService/Apply":          scopeDeploy,
	"/falak.api.v1alpha1.ServiceService/RebindBackend":  scopeDeploy,

	// admin — membership / security state
	"/falak.api.v1alpha1.ClusterService/Join":  scopeAdmin,
	"/falak.api.v1alpha1.ClusterService/Leave": scopeAdmin,
}

// RequiredScope returns the scope a full gRPC method needs. A method absent from
// the table requires admin — fail closed, so an unclassified RPC is locked down
// rather than silently open.
func RequiredScope(fullMethod string) Scope {
	if s, ok := methodScopes[fullMethod]; ok {
		return s
	}
	return scopeAdmin
}

// IsMethodClassified reports whether a full method is explicitly in the table
// (used by the coverage test).
func IsMethodClassified(fullMethod string) bool {
	_, ok := methodScopes[fullMethod]
	return ok
}

// Allow reports whether an identity holding the given scopes may invoke
// fullMethod. Nested: the caller's highest-ranked scope must meet or exceed the
// method's required scope. Returns a PermissionDenied status error otherwise.
func Allow(scopes []string, fullMethod string) error {
	required := scopeRank(RequiredScope(fullMethod))
	best := 0
	for _, s := range scopes {
		if r := scopeRank(Scope(s)); r > best {
			best = r
		}
	}
	if best >= required {
		return nil
	}
	return status.Errorf(codes.PermissionDenied,
		"caller lacks required scope %q for %s", RequiredScope(fullMethod), fullMethod)
}

// UnaryAuthzInterceptor enforces the scope table on unary RPCs. It runs AFTER
// the authn interceptor, which must have stashed the caller Identity in ctx.
func UnaryAuthzInterceptor() grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		id, ok := IdentityFromContext(ctx)
		if !ok {
			return nil, status.Error(codes.Unauthenticated, "no authenticated identity")
		}
		if err := Allow(id.Scopes, info.FullMethod); err != nil {
			return nil, err
		}
		return handler(ctx, req)
	}
}

// StreamAuthzInterceptor is the streaming twin of UnaryAuthzInterceptor.
func StreamAuthzInterceptor() grpc.StreamServerInterceptor {
	return func(srv any, ss grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
		id, ok := IdentityFromContext(ss.Context())
		if !ok {
			return status.Error(codes.Unauthenticated, "no authenticated identity")
		}
		if err := Allow(id.Scopes, info.FullMethod); err != nil {
			return err
		}
		return handler(srv, ss)
	}
}
