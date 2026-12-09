package errors

import (
	stderrors "errors"
	"fmt"
	"testing"

	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

func TestForwardGRPCStatusAppliesAllowlistAndDiagnosticsPolicy(t *testing.T) {
	violations := &errdetails.BadRequest{
		FieldViolations: []*errdetails.BadRequest_FieldViolation{{Field: "order_id", Description: "inactive order"}},
	}
	info := &errdetails.ErrorInfo{
		Reason: "ORDER_INACTIVE",
		Domain: "orders",
		Metadata: map[string]string{
			mdErrStackKey: "origin stack", mdReasonCodeKey: "40042", mdLegacyHTTPHeaderKey: "private header",
		},
	}
	origin, err := status.New(codes.FailedPrecondition, "order must be active").WithDetails(
		info, violations, &errdetails.DebugInfo{Detail: "internal detail"}, &errdetails.RetryInfo{},
	)
	if err != nil {
		t.Fatal(err)
	}
	raw := fmt.Errorf("gateway received: %w", origin.Err())
	forwarded := ForwardGRPCStatus(raw, info, violations, &errdetails.DebugInfo{}, (*errdetails.RetryInfo)(nil))
	if !stderrors.Is(forwarded, raw) {
		t.Fatal("forwarding lost the original error chain")
	}

	for _, environment := range []string{"prod", "dev"} {
		t.Run(environment, func(t *testing.T) {
			t.Setenv("APP_ENV", environment)
			t.Setenv("APP_DEBUG", "true")
			wrapped := fmt.Errorf("relay boundary: %w", forwarded)
			got := GRPCStatus(NormalizeGRPC(wrapped))
			if got.Code() != origin.Code() || got.Message() != origin.Message() {
				t.Fatalf("native status changed: %v", got)
			}
			details := got.Details()
			wantCount := 2
			if environment == "dev" {
				wantCount = 3
			}
			if len(details) != wantCount {
				t.Fatalf("forwarded details = %v, want %d details", details, wantCount)
			}
			recovered, ok := details[0].(*errdetails.ErrorInfo)
			if !ok || recovered.Domain != "orders" || recovered.Metadata[mdReasonCodeKey] != "40042" ||
				recovered.Metadata[mdLegacyHTTPHeaderKey] != "" ||
				(recovered.Metadata[mdErrStackKey] != "") != (environment == "dev") {
				t.Fatalf("forwarded ErrorInfo = %v", details[0])
			}
			gotViolations, ok := details[1].(*errdetails.BadRequest)
			if !ok || !proto.Equal(gotViolations, violations) {
				t.Fatalf("validation details changed: %v", details[1])
			}
			if got := GRPCStatus(Normalize(wrapped)).Code(); got != codes.InvalidArgument {
				t.Fatalf("default translation changed to %v", got)
			}
		})
	}
	if info := origin.Details()[0].(*errdetails.ErrorInfo); info.Metadata[mdErrStackKey] != "origin stack" {
		t.Fatal("forwarding mutated the upstream status")
	}
	business := New(422, "VALIDATOR", "invalid quota")
	if ForwardGRPCStatus(business, info) != business || ForwardGRPCStatus(nil, info) != nil {
		t.Fatal("forwarding changed a Foundation error or success")
	}
}
