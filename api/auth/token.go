package auth

import (
	"context"
	"strings"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

// Identity is the authenticated caller extracted from a verified bearer token.
// It is intentionally minimal and transport-neutral — the api layer never sees
// the node-side token internals; the concrete TokenVerifier (wired in cmd/)
// maps its result down to this.
type Identity struct {
	Subject string
	Scopes  []string
	TokenID string
}

// TokenVerifier is the port the authn interceptor calls to validate a raw
// bearer token and produce an Identity. The api layer defines the port;
// cmd/falak injects an implementation backed by node/auth/apitoken (keeping the
// api → node layering decoupled). A verification failure returns an error.
type TokenVerifier interface {
	VerifyToken(ctx context.Context, rawToken string) (*Identity, error)
}

type identityCtxKey struct{}

// ContextWithIdentity stashes the authenticated identity for downstream
// interceptors (authz, audit) and handlers.
func ContextWithIdentity(ctx context.Context, id *Identity) context.Context {
	return context.WithValue(ctx, identityCtxKey{}, id)
}

// IdentityFromContext returns the authenticated identity, if any.
func IdentityFromContext(ctx context.Context) (*Identity, bool) {
	id, ok := ctx.Value(identityCtxKey{}).(*Identity)
	return id, ok && id != nil
}

// BearerFromMetadata extracts the raw token from a gRPC "authorization: Bearer
// <token>" metadata header. Returns "" when absent.
func BearerFromMetadata(md metadata.MD) string {
	for _, v := range md.Get("authorization") {
		if len(v) >= 7 && strings.EqualFold(v[:7], "bearer ") {
			return strings.TrimSpace(v[7:])
		}
	}
	return ""
}

// BearerFromHeader extracts the raw token from an HTTP Authorization header
// value (the grpc-gateway path). Returns "" when absent.
func BearerFromHeader(authHeader string) string {
	if len(authHeader) >= 7 && strings.EqualFold(authHeader[:7], "bearer ") {
		return strings.TrimSpace(authHeader[7:])
	}
	return ""
}

// UnaryAuthnInterceptor validates the bearer token and stashes the Identity.
// Missing or invalid tokens yield Unauthenticated. It runs BEFORE authz.
func UnaryAuthnInterceptor(v TokenVerifier) grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		id, err := authenticate(ctx, v)
		if err != nil {
			return nil, err
		}
		return handler(ContextWithIdentity(ctx, id), req)
	}
}

// StreamAuthnInterceptor is the streaming twin of UnaryAuthnInterceptor.
func StreamAuthnInterceptor(v TokenVerifier) grpc.StreamServerInterceptor {
	return func(srv any, ss grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
		id, err := authenticate(ss.Context(), v)
		if err != nil {
			return err
		}
		return handler(srv, &identityServerStream{ServerStream: ss, ctx: ContextWithIdentity(ss.Context(), id)})
	}
}

func authenticate(ctx context.Context, v TokenVerifier) (*Identity, error) {
	if v == nil {
		return nil, status.Error(codes.Internal, "no token verifier configured")
	}
	md, _ := metadata.FromIncomingContext(ctx)
	raw := BearerFromMetadata(md)
	if raw == "" {
		return nil, status.Error(codes.Unauthenticated, "missing bearer token")
	}
	id, err := v.VerifyToken(ctx, raw)
	if err != nil || id == nil {
		return nil, status.Error(codes.Unauthenticated, "invalid bearer token")
	}
	return id, nil
}

// identityServerStream overrides Context() so downstream stream interceptors and
// the handler observe the authenticated identity.
type identityServerStream struct {
	grpc.ServerStream
	ctx context.Context
}

func (s *identityServerStream) Context() context.Context { return s.ctx }
