package errors

import (
	"context"
	stderrors "errors"
	"fmt"
	"testing"
	"time"

	kratoserrors "github.com/go-kratos/kratos/v2/errors"
	"github.com/go-kratos/kratos/v2/transport"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestNormalizeGatewayUsesRequestAndResponseFacts(t *testing.T) {
	ctx := t.Context()
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	expired, cancelExpired := context.WithDeadline(ctx, time.Now().Add(-time.Second))
	defer cancelExpired()

	canceledReply := status.Error(codes.Canceled, "upstream cancellation detail")
	localRejection := kratoserrors.ServiceUnavailable("CIRCUITBREAKER", "open")
	observed := UpstreamResult{ResponseReceived: true}
	for _, tc := range []struct {
		name     string
		ctx      context.Context
		err      error
		upstream UpstreamResult
		code     int32
		reason   string
		source   string
	}{
		{name: "caller canceled", ctx: canceled, err: canceledReply, code: 499, reason: "CLIENT_CANCELED", source: "caller"},
		{name: "caller canceled before local rejection", ctx: canceled, err: localRejection, code: 499, reason: "CLIENT_CANCELED", source: "caller"},
		{name: "caller canceled after remote error", ctx: canceled, err: NewHTTPResponseError(503, "UNAVAILABLE", "busy"), code: 503, reason: "UNAVAILABLE"},
		{name: "caller deadline", ctx: expired, err: canceledReply, code: 504, reason: "DEADLINE_EXCEEDED"},
		{name: "outbound deadline", ctx: ctx, err: stderrors.New("connection ended"), upstream: UpstreamResult{ContextErr: context.DeadlineExceeded}, code: 504, reason: "DEADLINE_EXCEEDED"},
		{name: "outbound deadline before local rejection", ctx: ctx, err: localRejection, upstream: UpstreamResult{ContextErr: context.DeadlineExceeded}, code: 504, reason: "DEADLINE_EXCEEDED"},
		{name: "gateway canceled the outbound call", ctx: ctx, err: canceledReply, upstream: UpstreamResult{ContextErr: context.Canceled}, code: 502, reason: "OUTBOUND_CANCELED", source: "outbound"},
		{name: "native upstream cancellation", ctx: ctx, err: canceledReply, upstream: observed, code: 502, reason: "UPSTREAM_CANCELED", source: "upstream"},
		{name: "normalized upstream cancellation", ctx: ctx, err: Normalize(context.Canceled), upstream: observed, code: 502, reason: "UPSTREAM_CANCELED", source: "upstream"},
		{name: "HTTP cancellation with recorded response", ctx: ctx, err: NewHTTPResponseError(499, "CLIENT_CANCELED", "canceled"), code: 502, reason: "UPSTREAM_CANCELED", source: "upstream"},
		{name: "unknown origin", ctx: ctx, err: canceledReply, code: 499, reason: "CLIENT_CANCELED", source: "unknown"},
		{name: "remote deadline", ctx: ctx, err: status.Error(codes.DeadlineExceeded, "server detail"), upstream: observed, code: 504, reason: "DEADLINE_EXCEEDED"},
		{name: "remote unavailable", ctx: ctx, err: status.Error(codes.Unavailable, "server detail"), upstream: observed, code: 503, reason: "UNAVAILABLE"},
		{name: "bare remote rejection", ctx: ctx, err: status.Error(codes.PermissionDenied, "denied"), upstream: observed, code: 403},
		{name: "delivered permission denied before caller cancellation", ctx: canceled, err: status.Error(codes.PermissionDenied, "denied"), upstream: observed, code: 403},
		{name: "delivered not found before caller timeout", ctx: expired, err: fmt.Errorf("relay: %w", status.Error(codes.NotFound, "missing")), upstream: observed, code: 404},
		{name: "delivered unavailable before caller cancellation", ctx: canceled, err: status.Error(codes.Unavailable, "private"), upstream: observed, code: 503, reason: "UNAVAILABLE"},
		{name: "delivered internal before caller timeout", ctx: expired, err: status.Error(codes.Internal, "private"), upstream: observed, code: 500, reason: "UNKNOWN"},
		{name: "unconfirmed rejection after caller cancellation", ctx: canceled, err: status.Error(codes.PermissionDenied, "denied"), code: 499, reason: "CLIENT_CANCELED", source: "caller"},
		{name: "both endpoints canceled", ctx: canceled, err: canceledReply, upstream: observed, code: 499, reason: "CLIENT_CANCELED", source: "caller"},
		{name: "explicit five hundred", ctx: ctx, err: New(500, "REJECTED", "declared").WithCause(context.Canceled), code: 500, reason: "REJECTED"},
		{name: "explicit cancellation", ctx: ctx, err: New(499, "JOB_CANCELED", "job was canceled"), upstream: observed, code: 499, reason: "JOB_CANCELED"},
		{name: "joined explicit rejection", ctx: ctx, err: stderrors.Join(context.Canceled, New(403, "FORBIDDEN", "denied")), upstream: observed, code: 403, reason: "FORBIDDEN"},
		{name: "joined delivered denial", ctx: canceled, err: stderrors.Join(status.Error(codes.PermissionDenied, "denied"), context.Canceled), upstream: observed, code: 403},
		{name: "joined delivered not found", ctx: expired, err: fmt.Errorf("relay: %w", stderrors.Join(context.DeadlineExceeded, status.Error(codes.NotFound, "missing"))), upstream: observed, code: 404},
		{name: "joined delivered internal", ctx: ctx, err: stderrors.Join(status.Error(codes.Internal, "private"), context.Canceled), upstream: observed, code: 500, reason: "UNKNOWN"},
		{name: "joined unconfirmed denial", ctx: canceled, err: stderrors.Join(status.Error(codes.PermissionDenied, "denied"), context.Canceled), code: 499, reason: "CLIENT_CANCELED", source: "caller"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			translated := NormalizeGateway(tc.ctx, tc.err, tc.upstream)
			for _, output := range []error{translated, Normalize(fmt.Errorf("relay: %w", translated))} {
				got := FromError(output)
				if got == nil || got.Code != tc.code || got.Reason != tc.reason {
					t.Fatalf("status = %v, want %d/%s", got, tc.code, tc.reason)
				}
				if !stderrors.Is(output, tc.err) {
					t.Fatalf("lost error chain: %v", output)
				}
				if got.Message == "private" {
					t.Fatalf("exposed transport message: %v", got)
				}
				if source := ServerStatus(output, transport.KindHTTP).CancellationSource; source != tc.source {
					t.Fatalf("cancellation source = %q, want %q", source, tc.source)
				}
			}
		})
	}
	if NormalizeGateway(ctx, nil, observed) != nil {
		t.Fatal("successful result changed into an error")
	}
	got := FromError(NormalizeGateway(
		canceled,
		New(409, "ORDER_EXISTS", "order already exists").WithReasonCode(40901).GRPCStatus().Err(),
		UpstreamResult{ResponseReceived: true, ContextErr: context.DeadlineExceeded},
	))
	if got.Code != 409 || got.ReasonCode() != 40901 || got.Message != "order already exists" {
		t.Fatalf("later cancellation replaced delivered error: %v", got)
	}
}
