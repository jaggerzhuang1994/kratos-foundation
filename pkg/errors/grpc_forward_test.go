package errors

import (
	stderrors "errors"
	"fmt"
	"testing"

	"google.golang.org/genproto/googleapis/rpc/errdetails"
	statuspb "google.golang.org/genproto/googleapis/rpc/status"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/dynamicpb"
	"google.golang.org/protobuf/types/known/anypb"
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

func TestForwardGRPCStatusRecognizesDynamicAndNestedDiagnostics(t *testing.T) {
	t.Setenv("APP_ENV", "prod")
	t.Setenv("APP_DEBUG", "true")
	debug := &errdetails.DebugInfo{Detail: "internal diagnostic"}
	info := &errdetails.ErrorInfo{
		Reason:   "REJECTED",
		Metadata: map[string]string{mdErrStackKey: "internal stack", mdHTTPHeadersKey: "internal header", "public": "visible"},
	}
	nested, err := anypb.New(debug)
	if err != nil {
		t.Fatal(err)
	}
	origin, err := status.New(codes.FailedPrecondition, "public message").WithDetails(
		info, debug, nested, &statuspb.Status{Details: []*anypb.Any{nested}},
	)
	if err != nil {
		t.Fatal(err)
	}
	forwarded := ForwardGRPCStatus(
		origin.Err(),
		dynamicpb.NewMessage(info.ProtoReflect().Descriptor()),
		dynamicpb.NewMessage(debug.ProtoReflect().Descriptor()),
		&anypb.Any{},
		&statuspb.Status{},
	)
	details := GRPCStatus(NormalizeGRPC(forwarded)).Details()
	if len(details) != 1 {
		t.Fatalf("production result transmitted %d details, want only sanitized ErrorInfo", len(details))
	}
	restored, ok := details[0].(*errdetails.ErrorInfo)
	if !ok || restored.Metadata[mdErrStackKey] != "" || restored.Metadata[mdHTTPHeadersKey] != "" ||
		restored.Metadata["public"] != "visible" {
		t.Fatalf("unexpected production ErrorInfo: %v", details[0])
	}
}

func TestForwardGRPCStatusProtectsBareProductionMessageAndUnknownFields(t *testing.T) {
	t.Setenv("APP_ENV", "prod")
	t.Setenv("APP_DEBUG", "true")
	violation := &errdetails.BadRequest_FieldViolation{Field: "order_id", Description: "required"}
	// Field 10 is unknown in this detail and the status envelope.
	unknown := []byte{0x50, 1}
	violation.ProtoReflect().SetUnknown(unknown)
	detail := &errdetails.BadRequest{FieldViolations: []*errdetails.BadRequest_FieldViolation{violation}}
	for _, explicit := range []bool{false, true} {
		info := &errdetails.ErrorInfo{}
		message := "synthetic private transport message"
		expected := "Internal Server Error"
		if explicit {
			info.Reason = "BUSY"
			message = "public retry message"
			expected = message
		}
		origin, err := status.New(codes.Unavailable, message).WithDetails(detail, info)
		if err != nil {
			t.Fatal(err)
		}
		wire := origin.Proto()
		wire.ProtoReflect().SetUnknown(unknown)
		forwarded := ForwardGRPCStatus(status.FromProto(wire).Err(), detail, info)
		got := GRPCStatus(NormalizeGRPC(forwarded))
		if got.Code() != codes.Unavailable || got.Message() != expected || len(got.Proto().ProtoReflect().GetUnknown()) != 0 {
			t.Fatalf("unexpected production status: %v", got)
		}
		details := got.Details()
		if len(details) != 2 {
			t.Fatalf("expected approved details to remain: %v", details)
		}
		known, ok := details[0].(*errdetails.BadRequest)
		if !ok || len(known.FieldViolations) != 1 ||
			known.FieldViolations[0].Field != "order_id" ||
			len(known.FieldViolations[0].ProtoReflect().GetUnknown()) != 0 {
			t.Fatalf("unexpected production detail: %v", details[0])
		}
	}
}
