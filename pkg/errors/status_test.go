package errors

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"testing"

	"github.com/go-kratos/kratos/v2/transport"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type emptyStatusWrapper struct{ error }

func (w emptyStatusWrapper) Unwrap() error            { return w.error }
func (emptyStatusWrapper) GRPCStatus() *status.Status { return nil }

func TestGRPCStatusSelection(t *testing.T) {
	local := New(400, "BAD", "bad")
	native := status.Error(codes.Unavailable, "busy")
	var missing *Error
	if got := GRPCStatus(errors.Join(missing, emptyStatusWrapper{native}, local)); got == nil || got.Code() != codes.Unavailable || got.Message() != "busy" {
		t.Fatalf("raw protocol status lost: %v", got)
	}
	for _, tc := range []struct {
		name string
		err  error
		http int
		grpc codes.Code
	}{
		{"native first", errors.Join(native, local), 400, codes.InvalidArgument},
		{"local first", errors.Join(local, native), 400, codes.InvalidArgument},
		{"local timeout", New(503, "DB", "db").WithCause(context.DeadlineExceeded), 504, codes.DeadlineExceeded},
		{"empty wrapper", emptyStatusWrapper{status.Error(codes.NotFound, "missing")}, 404, codes.NotFound},
		{"typed nil sibling", errors.Join(missing, status.Error(codes.NotFound, "missing")), 404, codes.NotFound},
		{"wrapped local", emptyStatusWrapper{local}, 400, codes.InvalidArgument},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for name, got := range map[string]Status{"client": ClientStatus(tc.err, transport.KindGRPC, 0), "server": ServerStatus(tc.err, transport.KindGRPC)} {
				if got.HTTPCode != tc.http || got.GRPCCode != tc.grpc {
					t.Errorf("%s = %+v, want %d/%s", name, got, tc.http, tc.grpc)
				}
			}
		})
	}
}

func TestClientStatusUsesProtocolEvidence(t *testing.T) {
	for _, tc := range []struct {
		name     string
		kind     transport.Kind
		err      error
		received int
		want     Status
	}{
		{name: "successful HTTP response", kind: transport.KindHTTP, received: 201, want: Status{HTTPCode: 201, ReceivedHTTPCode: 201}},
		{
			name: "partial HTTP error response", kind: transport.KindHTTP,
			err: New(499, "", "closed").WithCause(context.DeadlineExceeded), received: 499,
			want: Status{HTTPCode: 504, GRPCCode: codes.DeadlineExceeded, Reason: "DEADLINE_EXCEEDED", ReceivedHTTPCode: 499},
		},
		{
			name: "delivered HTTP error with timeout cause", kind: transport.KindHTTP,
			err: NewHTTPResponseError(503, "BUSY", "busy").WithCause(context.DeadlineExceeded), received: 503,
			want: Status{HTTPCode: 503, Reason: "BUSY", ReceivedHTTPCode: 503},
		},
		{
			name: "local service unavailable wraps timeout", kind: transport.KindHTTP,
			err:  New(503, "DEPENDENCY", "unavailable").WithCause(context.DeadlineExceeded),
			want: Status{HTTPCode: 504, GRPCCode: codes.DeadlineExceeded, Reason: "DEADLINE_EXCEEDED"},
		},
		{
			name: "local service unavailable wraps cancellation", kind: transport.KindHTTP,
			err:  New(503, "DEPENDENCY", "unavailable").WithCause(context.Canceled),
			want: Status{HTTPCode: 499, GRPCCode: codes.Canceled, Reason: "CLIENT_CANCELED"},
		},
		{name: "incomplete HTTP success", kind: transport.KindHTTP, err: io.ErrUnexpectedEOF, received: 200, want: Status{HTTPCode: 500, GRPCCode: codes.Internal, Reason: "UNKNOWN", ReceivedHTTPCode: 200}},
		{name: "no HTTP response", kind: transport.KindHTTP, err: context.Canceled, want: Status{HTTPCode: 499, GRPCCode: codes.Canceled, Reason: "CLIENT_CANCELED"}},
		{name: "DNS failed before response", kind: transport.KindHTTP, err: &net.DNSError{Err: "no such host", Name: "upstream.invalid"}, want: Status{HTTPCode: 500, GRPCCode: codes.Internal, Reason: "UNKNOWN"}},
		{name: "TLS failed before response", kind: transport.KindHTTP, err: tls.RecordHeaderError{Msg: "unexpected TLS record"}, want: Status{HTTPCode: 500, GRPCCode: codes.Internal, Reason: "UNKNOWN"}},
		{name: "ignore inherited HTTP response on gRPC", kind: transport.KindGRPC, received: 502, want: Status{HTTPCode: 200}},
		{name: "native gRPC unavailable", kind: transport.KindGRPC, err: status.Error(codes.Unavailable, "down"), want: Status{HTTPCode: 503, GRPCCode: codes.Unavailable, Reason: "UNAVAILABLE"}},
		{name: "explicit gRPC unknown reason", kind: transport.KindGRPC, err: New(422, "UNKNOWN", "rejected").GRPCStatus().Err(), want: Status{HTTPCode: 422, GRPCCode: codes.Unknown, Reason: "UNKNOWN"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := ClientStatus(tc.err, tc.kind, tc.received); got != tc.want {
				t.Fatalf("status = %+v, want %+v", got, tc.want)
			}
		})
	}
}
