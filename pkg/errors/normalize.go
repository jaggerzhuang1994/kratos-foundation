package errors

import (
	"context"
	"encoding/json"
	stderrors "errors"
	"net/http"

	"github.com/jaggerzhuang1994/kratos-foundation/v2/internal/errtree"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const mdLegacyHTTPHeaderKey = "http_header"

// statusError 通过公开状态访问器兼容旧生成器，无需依赖其运行库。
type statusError interface {
	error
	GetCode() int32
	GetReason() string
	GetMessage() string
	GetMetadata() map[string]string
}

func localStatus(err error) *Error {
	switch se := declaredStatus(err).(type) {
	case nil:
		return nil
	case *Error:
		return se
	default:
		converted := New(int(se.GetCode()), se.GetReason(), se.GetMessage()).WithMetadata(se.GetMetadata()).WithCause(se)
		// 从原始 JSON 读取数据，避免旧 HttpData 方法将大整数转换为 float64。
		if raw := converted.Metadata[mdHTTPDataKey]; json.Valid([]byte(raw)) {
			converted = converted.WithHTTPData(json.RawMessage(raw))
		}
		if raw := converted.Metadata[mdLegacyHTTPHeaderKey]; raw != "" {
			var legacy map[string]string
			if json.Unmarshal([]byte(raw), &legacy) == nil {
				headers := make(http.Header, len(legacy))
				for key, value := range legacy {
					headers.Set(key, value)
				}
				converted = converted.WithHTTPHeaders(headers)
			}
		}
		delete(converted.Metadata, mdLegacyHTTPHeaderKey)
		return converted
	}
}

// declaredStatus 由外到内选择错误状态，避免 cause 覆盖调用方明确指定的状态。
func declaredStatus(err error) statusError {
	if errtree.IsNil(err) {
		return nil
	}
	if se, ok := err.(statusError); ok {
		return se
	}
	// 外层已明确声明 gRPC 状态时，不采用其内部 cause 的业务状态。
	if _, ok := err.(interface{ GRPCStatus() *status.Status }); ok {
		return nil
	}
	if wrapped, ok := err.(interface{ Unwrap() error }); ok {
		return declaredStatus(wrapped.Unwrap())
	}
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		for _, child := range joined.Unwrap() {
			if se := declaredStatus(child); se != nil {
				return se
			}
		}
	}
	return nil
}

// Normalize 在服务端传输边界归一化错误，保留明确协议语义并隐藏未知故障的内部文本。
func Normalize(err error) error {
	if err == nil {
		return nil
	}
	if se := localStatus(err); se != nil {
		if se.Code >= 500 && !se.gatewayStatus && !se.receivedHTTPStatus {
			if canceled := normalizeContextError(err); canceled != nil {
				return canceled
			}
		}
		if se.Code >= 400 && se.Code <= 599 {
			if se == err {
				return se
			}
			return se.WithCause(err)
		}
		return unknownError(err)
	}
	if canceled := normalizeContextError(err); canceled != nil {
		return canceled
	}
	// 业务读取请求体（如 multipart 上传）超过 server.http.request_body 上限。
	var tooLarge *http.MaxBytesError
	if stderrors.As(err, &tooLarge) {
		return New(http.StatusRequestEntityTooLarge, "REQUEST_BODY_TOO_LARGE", "request body too large").WithCause(err)
	}
	if gs := GRPCStatus(err); gs != nil {
		se, explicit := fromGRPCStatus(gs)
		if explicit {
			return se.WithCause(err)
		}
		return normalizeBareGRPC(se, gs.Code(), err)
	}
	return unknownError(err)
}

// 无结构化详情的 gRPC 服务端故障可能包含驱动原文，网关与普通出口共用脱敏规则。
func normalizeBareGRPC(se *Error, code codes.Code, err error) *Error {
	switch code {
	case codes.Canceled:
		return New(499, "CLIENT_CANCELED", "Client Closed Request").WithCause(err)
	case codes.DeadlineExceeded:
		return New(http.StatusGatewayTimeout, "DEADLINE_EXCEEDED", "Gateway Timeout").WithCause(err)
	}
	if se.Code >= 400 && se.Code < 500 {
		return se.WithCause(err)
	}
	return unknownError(err)
}

func normalizeContextError(err error) *Error {
	switch {
	case stderrors.Is(err, context.Canceled):
		return New(499, "CLIENT_CANCELED", "Client Closed Request").WithCause(err)
	case stderrors.Is(err, context.DeadlineExceeded):
		return New(http.StatusGatewayTimeout, "DEADLINE_EXCEEDED", "Gateway Timeout").WithCause(err)
	default:
		return nil
	}
}

// LocalRejectionCause 返回本地结构化错误显式附带的原因。网关翻译和已经交付的远端响应没有本地拒绝原因。
func LocalRejectionCause(err error, code int32) error {
	source := declaredStatus(err)
	if source == nil || source.GetCode() != code {
		return nil
	}
	if se, ok := source.(*Error); ok && (se.gatewayStatus || se.receivedHTTPStatus) {
		return nil
	}
	if wrapped, ok := source.(interface{ Unwrap() error }); ok {
		if cause := wrapped.Unwrap(); !errtree.IsNil(cause) {
			return cause
		}
	}
	return nil
}

// unknownError 仅向调用方返回稳定消息，原始诊断保留在本地因果链。
func unknownError(err error) *Error {
	return New(http.StatusInternalServerError, "UNKNOWN", http.StatusText(http.StatusInternalServerError)).WithCause(err).WithErrStack()
}
