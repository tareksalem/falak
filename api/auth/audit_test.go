package auth

import (
	"context"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type recordingSink struct{ entries []AuditEntry }

func (s *recordingSink) Record(e AuditEntry) { s.entries = append(s.entries, e) }

func TestAuditInterceptor_MutationsOnly(t *testing.T) {
	sink := &recordingSink{}
	interceptor := UnaryAuditInterceptor(sink)

	okHandler := func(context.Context, any) (any, error) { return "ok", nil }
	failHandler := func(context.Context, any) (any, error) {
		return nil, status.Error(codes.NotFound, "gone")
	}

	ctx := ContextWithIdentity(context.Background(), &Identity{Subject: "ci", Scopes: []string{"deploy"}, TokenID: "tok1"})

	// A read RPC is NOT audited.
	if _, err := interceptor(ctx, nil, &grpc.UnaryServerInfo{FullMethod: "/falak.api.v1alpha1.CapsuleService/Get"}, okHandler); err != nil {
		t.Fatal(err)
	}
	if len(sink.entries) != 0 {
		t.Fatalf("read must not be audited, got %d entries", len(sink.entries))
	}

	// A mutating RPC IS audited, capturing subject + OK result.
	if _, err := interceptor(ctx, nil, &grpc.UnaryServerInfo{FullMethod: "/falak.api.v1alpha1.CapsuleService/Create"}, okHandler); err != nil {
		t.Fatal(err)
	}
	if len(sink.entries) != 1 {
		t.Fatalf("mutation must be audited, got %d", len(sink.entries))
	}
	e := sink.entries[0]
	if e.Subject != "ci" || e.TokenID != "tok1" || e.Method != "/falak.api.v1alpha1.CapsuleService/Create" || e.ResultCode != "OK" {
		t.Fatalf("audit entry = %+v", e)
	}

	// A failing mutation records the error code.
	if _, err := interceptor(ctx, nil, &grpc.UnaryServerInfo{FullMethod: "/falak.api.v1alpha1.CapsuleService/Delete"}, failHandler); err == nil {
		t.Fatal("expected handler error to propagate")
	}
	if len(sink.entries) != 2 || sink.entries[1].ResultCode != "NotFound" {
		t.Fatalf("failing mutation entry = %+v", sink.entries)
	}
}
