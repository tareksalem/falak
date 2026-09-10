package auth

import (
	"context"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
)

// AuditEntry is one control-plane audit record. Resource-level fields
// (resource_id / key_params) are a future enrichment; the interceptor captures
// what is generically available at the choke point: who, what method, from
// where, and the result.
type AuditEntry struct {
	Timestamp  time.Time
	TokenID    string
	Subject    string
	Scopes     []string
	Method     string
	SourceAddr string
	ResultCode string // gRPC code string ("OK" on success)
	Err        string // error message when the call failed
}

// AuditSink receives audit records. The api layer defines the port; cmd/ wires
// a concrete sink (rotated file + an AuditEvent on the node event bus) so audit
// stays node-local and decoupled from the api module.
type AuditSink interface {
	Record(AuditEntry)
}

// IsMutation reports whether a method changes control-plane state — anything
// requiring more than read scope (deploy or admin). Audit records mutations
// only for beta; reads are noisy and deferred behind a flag.
func IsMutation(fullMethod string) bool {
	return RequiredScope(fullMethod) != scopeRead
}

// UnaryAuditInterceptor emits an audit record for every mutating unary RPC,
// after the handler runs, from this one choke point (no audit calls scattered
// in handlers). It must be chained AFTER authn so the Identity is present.
func UnaryAuditInterceptor(sink AuditSink) grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		resp, err := handler(ctx, req)
		if sink != nil && IsMutation(info.FullMethod) {
			sink.Record(auditEntry(ctx, info.FullMethod, err))
		}
		return resp, err
	}
}

// StreamAuditInterceptor is the streaming twin. Streams are read-scoped today
// (Watch), so this rarely fires, but it keeps the choke point complete.
func StreamAuditInterceptor(sink AuditSink) grpc.StreamServerInterceptor {
	return func(srv any, ss grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
		err := handler(srv, ss)
		if sink != nil && IsMutation(info.FullMethod) {
			sink.Record(auditEntry(ss.Context(), info.FullMethod, err))
		}
		return err
	}
}

func auditEntry(ctx context.Context, method string, err error) AuditEntry {
	e := AuditEntry{
		Timestamp:  time.Now().UTC(),
		Method:     method,
		ResultCode: status.Code(err).String(),
	}
	if id, ok := IdentityFromContext(ctx); ok {
		e.Subject, e.Scopes, e.TokenID = id.Subject, id.Scopes, id.TokenID
	}
	if p, ok := peer.FromContext(ctx); ok && p.Addr != nil {
		e.SourceAddr = p.Addr.String()
	}
	if err != nil {
		e.Err = err.Error()
	}
	return e
}
