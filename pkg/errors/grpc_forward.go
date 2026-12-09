package errors

import (
	"reflect"

	"github.com/jaggerzhuang1994/kratos-foundation/v2/pkg/env"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protopath"
	"google.golang.org/protobuf/reflect/protorange"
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
	publicMessage := false
	details := wire.Details[:0]
	for _, detail := range wire.Details {
		messageType := e.allowed[detail.MessageName()]
		if messageType == nil {
			continue
		}
		if encoded, declaresMessage := approvedDetail(detail, messageType, diagnostics); encoded != nil {
			details = append(details, encoded)
			publicMessage = publicMessage || declaresMessage
		}
	}
	wire.Details = details
	if !diagnostics {
		wire.ProtoReflect().SetUnknown(nil)
		if !publicMessage {
			// 按普通出口规则公开裸状态的消息，保留原生 code。被过滤的 ErrorInfo 也不授权公开消息。
			bare := status.New(e.native.Code(), wire.Message).Err()
			wire.Message = FromError(Normalize(bare)).Message
		}
	}
	return status.FromProto(wire)
}

func approvedDetail(detail *anypb.Any, messageType protoreflect.MessageType, diagnostics bool) (*anypb.Any, bool) {
	// 类型身份由 protobuf 全名决定；同名动态消息也需要同样的元数据清理。
	if detail.MessageName() == "google.rpc.ErrorInfo" {
		return approvedErrorInfo(detail, diagnostics)
	}
	message := messageType.New().Interface()
	if err := anypb.UnmarshalTo(detail, message, proto.UnmarshalOptions{DiscardUnknown: !diagnostics}); err != nil {
		return nil, false
	}
	if diagnostics {
		return detail, false
	}
	if containsDiagnosticDetails(message.ProtoReflect()) {
		return nil, false
	}
	return encodeForwardedDetail(detail.TypeUrl, message), false
}

func approvedErrorInfo(detail *anypb.Any, diagnostics bool) (*anypb.Any, bool) {
	info := &errdetails.ErrorInfo{}
	if err := anypb.UnmarshalTo(detail, info, proto.UnmarshalOptions{DiscardUnknown: !diagnostics}); err != nil {
		return nil, false
	}
	delete(info.Metadata, mdLegacyHTTPHeaderKey)
	delete(info.Metadata, mdHTTPHeadersKey)
	if !diagnostics {
		delete(info.Metadata, mdErrStackKey)
	}
	return encodeForwardedDetail(detail.TypeUrl, info), info.Reason != ""
}

func encodeForwardedDetail(typeURL string, message proto.Message) *anypb.Any {
	body, err := proto.Marshal(message)
	if err != nil {
		return nil
	}
	return &anypb.Any{TypeUrl: typeURL, Value: body}
}

// containsDiagnosticDetails 检查允许列表内的复合详情，避免嵌套消息绕过生产出口规则。
func containsDiagnosticDetails(message protoreflect.Message) bool {
	diagnostic := false
	if err := protorange.Range(message, func(path protopath.Values) error {
		nested, ok := path.Index(-1).Value.Interface().(protoreflect.Message)
		if ok && isDiagnosticDetail(nested) {
			diagnostic = true
			return protorange.Terminate
		}
		return nil
	}); err != nil {
		return true
	}
	return diagnostic
}

func isDiagnosticDetail(message protoreflect.Message) bool {
	switch message.Descriptor().FullName() {
	case "google.rpc.DebugInfo", "google.protobuf.Any":
		return true
	case "google.rpc.ErrorInfo":
		field := message.Descriptor().Fields().ByName("metadata")
		if field == nil || !field.IsMap() || field.MapKey().Kind() != protoreflect.StringKind {
			return true
		}
		values := message.Get(field).Map()
		return values.Has(protoreflect.ValueOfString(mdErrStackKey).MapKey()) ||
			values.Has(protoreflect.ValueOfString(mdHTTPHeadersKey).MapKey()) ||
			values.Has(protoreflect.ValueOfString(mdLegacyHTTPHeaderKey).MapKey())
	default:
		return false
	}
}
