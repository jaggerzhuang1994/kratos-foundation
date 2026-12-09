package errors

import (
	"reflect"

	"github.com/jaggerzhuang1994/kratos-foundation/v2/pkg/env"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/known/anypb"
)

// ForwardGRPCStatus 显式标记可信 gRPC→gRPC 路由要转发的原生状态。
// 调用方负责选择已公开的原始消息与详情类型。仅允许列表内的有效详情离开源状态，
// 诊断信息仍受当前发送端环境约束。业务结构化错误及没有原生状态的错误原样返回。
func ForwardGRPCStatus(err error, allowedDetails ...proto.Message) error {
	if err == nil || localStatus(err) != nil {
		return err
	}
	native := GRPCStatus(err)
	if native == nil || native.Code() == codes.OK || native.Code() > codes.Unauthenticated {
		return err
	}
	allowed := make(map[protoreflect.FullName]protoreflect.MessageType, len(allowedDetails))
	for _, detail := range allowedDetails {
		value := reflect.ValueOf(detail)
		if !value.IsValid() || (value.Kind() == reflect.Pointer && value.IsNil()) {
			continue
		}
		message := detail.ProtoReflect()
		allowed[message.Descriptor().FullName()] = message.Type()
	}
	return &forwardedGRPCError{native: native, cause: err, allowed: allowed}
}

// NormalizeGRPC 在 gRPC 出口使用显式转发策略，其他错误沿用 Normalize。
func NormalizeGRPC(err error) error {
	if forwarded, ok := grpcStatusFrom(err).(*forwardedGRPCError); ok && localStatus(err) == nil {
		return forwarded
	}
	return Normalize(err)
}

func grpcStatusForNormalization(err error) *status.Status {
	switch native := grpcStatusFrom(err).(type) {
	case *forwardedGRPCError:
		return native.native
	case nil:
		return nil
	default:
		return native.GRPCStatus()
	}
}

type forwardedGRPCError struct {
	native  *status.Status
	cause   error
	allowed map[protoreflect.FullName]protoreflect.MessageType
}

func (e *forwardedGRPCError) Error() string { return e.native.Err().Error() }
func (e *forwardedGRPCError) Unwrap() error { return e.cause }

func (e *forwardedGRPCError) GRPCStatus() *status.Status {
	wire := e.native.Proto()
	diagnostics := env.ExposeDiagnostics()
	details := wire.Details[:0]
	for _, detail := range wire.Details {
		messageType := e.allowed[detail.MessageName()]
		if messageType == nil {
			continue
		}
		if encoded := approvedDetail(detail, messageType, diagnostics); encoded != nil {
			details = append(details, encoded)
		}
	}
	wire.Details = details
	return status.FromProto(wire)
}

func approvedDetail(detail *anypb.Any, messageType protoreflect.MessageType, diagnostics bool) *anypb.Any {
	message := messageType.New().Interface()
	if err := detail.UnmarshalTo(message); err != nil {
		return nil
	}
	switch d := message.(type) {
	case *errdetails.DebugInfo:
		if !diagnostics {
			return nil
		}
	case *errdetails.ErrorInfo:
		delete(d.Metadata, mdLegacyHTTPHeaderKey)
		delete(d.Metadata, mdHTTPHeadersKey)
		if !diagnostics {
			delete(d.Metadata, mdErrStackKey)
		}
		clean, err := anypb.New(d)
		if err != nil {
			return nil
		}
		return clean
	}
	return detail
}
