package errors

import (
	"net/http"

	"github.com/go-kratos/kratos/v2/transport"
	httpstatus "github.com/go-kratos/kratos/v2/transport/http/status"
	"github.com/jaggerzhuang1994/kratos-foundation/v2/internal/errstatus"
	rpccode "google.golang.org/genproto/googleapis/rpc/code"
	"google.golang.org/grpc/codes"
)

// Status 保存用于访问日志、指标和重试的协议状态与分类原因。
type Status struct {
	HTTPCode int
	GRPCCode codes.Code
	Reason   string
	// ReceivedHTTPCode 保存收到的 HTTP 状态，即使随后读取或解码失败。
	ReceivedHTTPCode int
	// CancellationSource 仅在网关显式归因时使用，空值表示无需填写。
	CancellationSource string
}

// ClientStatus 优先使用已交付的响应，接收正文时的取消与超时仍按本地错误分类。
// receivedHTTPCode 为收到的 HTTP 状态码，0 表示没有可用的响应状态。
// gRPC 状态也可能由本地协议栈产生，不能单凭状态码判断取消来源。
func ClientStatus(err error, kind transport.Kind, receivedHTTPCode int) Status {
	if kind != transport.KindHTTP {
		receivedHTTPCode = 0
	}
	if err == nil {
		if receivedHTTPCode > 0 {
			return Status{HTTPCode: receivedHTTPCode, ReceivedHTTPCode: receivedHTTPCode}
		}
		return Status{HTTPCode: http.StatusOK}
	}
	resolved := errstatus.Resolve(err)
	switch kind {
	case transport.KindHTTP:
		if validHTTPError(receivedHTTPCode) {
			se := localStatus(resolved.Local)
			if se == nil || !se.receivedHTTPStatus {
				if canceled := normalizeContextError(err); canceled != nil {
					state := responseStatus(canceled)
					state.ReceivedHTTPCode = receivedHTTPCode
					return state
				}
			}
			if se != nil && validHTTPError(int(se.Code)) {
				return Status{
					HTTPCode:           receivedHTTPCode,
					Reason:             se.Reason,
					ReceivedHTTPCode:   receivedHTTPCode,
					CancellationSource: se.cancellationSource,
				}
			}
		}
	case transport.KindGRPC:
		if native := resolved.GRPC; native != nil && native.Code() != codes.OK {
			state, _ := fromGRPCStatus(native)
			if validHTTPError(int(state.Code)) {
				reason := state.Reason
				if reason == "" {
					reason = grpcReason(native.Code())
				}
				return Status{
					HTTPCode:           int(state.Code),
					GRPCCode:           native.Code(),
					Reason:             reason,
					CancellationSource: state.cancellationSource,
				}
			}
		}
	}
	state := responseStatus(FromError(normalize(err, resolved)))
	if kind == transport.KindGRPC && resolved.Local != nil && state.Reason == "" {
		state.Reason = grpcReason(state.GRPCCode)
	}
	if validHTTPError(receivedHTTPCode) {
		state.HTTPCode = receivedHTTPCode
	}
	state.ReceivedHTTPCode = receivedHTTPCode
	return state
}

// ServerStatus 按服务端出口规则读访问状态，gRPC 指标保留已有协议状态。
func ServerStatus(err error, kind transport.Kind) Status {
	state, _ := ResolveServerStatus(err, kind)
	return state
}

// ResolveServerStatus 同时返回服务端状态及与其对应的归一化结构化错误。
// 原错误未提供本地结构化状态，或归一化改变了状态码或原因时，第二个返回值为 nil。
// 返回的错误可能与输入共享数据，仅供只读，不能直接对外公开。
func ResolveServerStatus(err error, kind transport.Kind) (Status, *Error) {
	if err == nil {
		return Status{HTTPCode: http.StatusOK}, nil
	}
	resolved := errstatus.Resolve(err)
	var normalized error
	if kind == transport.KindGRPC {
		normalized = normalizeGRPC(err, resolved)
	} else {
		normalized = normalize(err, resolved)
	}
	se := FromError(normalized)
	state := responseStatus(se)
	if kind == transport.KindGRPC && resolved.GRPC != nil {
		state.GRPCCode = resolved.GRPC.Code()
	}
	// 超时归一化可能在保留状态码和原因的同时丢弃原元数据，始终返回归一化后的错误。
	if source := resolved.Local; source == nil || int(source.GetCode()) != state.HTTPCode || source.GetReason() != state.Reason {
		return state, nil
	}
	return state, se
}

func responseStatus(state *Error) Status {
	if state == nil {
		return Status{HTTPCode: http.StatusOK}
	}
	code := int(state.Code)
	return Status{
		HTTPCode:           code,
		GRPCCode:           httpstatus.ToGRPCCode(code),
		Reason:             state.Reason,
		CancellationSource: state.cancellationSource,
	}
}

func validHTTPError(code int) bool {
	return code >= http.StatusBadRequest && code <= 599
}

func grpcReason(code codes.Code) string {
	switch {
	case code == codes.Canceled:
		return "CLIENT_CANCELED"
	case code <= codes.Unauthenticated:
		return rpccode.Code(code).String()
	default:
		return "UNKNOWN"
	}
}
