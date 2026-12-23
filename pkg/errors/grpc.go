package errors

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"

	"github.com/go-kratos/kratos/v2/errors"
	httpstatus "github.com/go-kratos/kratos/v2/transport/http/status"
	"github.com/jaggerzhuang1994/kratos-foundation/v2/internal/errstatus"
	"github.com/jaggerzhuang1994/kratos-foundation/v2/internal/errtree"
	"github.com/jaggerzhuang1994/kratos-foundation/v2/pkg/env"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// grpcMetadata 为服务间调用保留业务状态；诊断堆栈受运行环境约束。
func (e *Error) grpcMetadata() map[string]string {
	md := e.PublicMetadata()
	if md == nil {
		md = make(map[string]string, 3)
	}
	for _, key := range []string{mdReasonCodeKey, mdValidationErrorKey} {
		if value := e.Metadata[key]; value != "" {
			md[key] = value
		}
	}
	// 必须以状态字段为准，避免调用方通过同名 metadata 伪造传输状态码。
	md[mdHTTPCodeKey] = strconv.FormatInt(int64(e.Code), 10)
	// 堆栈包含本地路径和 cause 原文，仅在 env.ExposeDiagnostics 允许时传给对端，prod 一律不传；
	// 接收端可继续包装并转发。HTTP 响应头不随之传输。
	if env.ExposeDiagnostics() {
		if stack := e.ErrStack(); stack != "" {
			md[mdErrStackKey] = stack
		}
	}
	// HTTP 网关需要跨 gRPC 恢复业务 data，仅发送可编码的快照。
	if e.httpData != nil {
		encoded, err := json.Marshal(e.httpData)
		if err == nil {
			md[mdHTTPDataKey] = string(encoded)
		}
	}
	return md
}

// GRPCStatus 把错误转换为 gRPC 状态，并只携带允许跨边界的元数据。
func (e *Error) GRPCStatus() *status.Status {
	s, _ := status.New(httpstatus.ToGRPCCode(int(e.Code)), e.Message).
		WithDetails(&errdetails.ErrorInfo{
			Reason:   e.Reason,
			Metadata: e.grpcMetadata(),
		})
	return s
}

// GRPCStatus 读取错误链中第一个非空的原始 gRPC 状态，保留原始消息。
func GRPCStatus(err error) *status.Status {
	return errstatus.FirstGRPC(err)
}

// FromError 从普通错误、包装链或 gRPC 状态恢复本包错误。
func FromError(err error) *Error {
	if se, ok := err.(*Error); ok {
		return se
	}
	if errtree.IsNil(err) {
		return nil
	}
	state := errstatus.Resolve(err)
	se := localStatus(state.Local)
	if se == nil {
		switch {
		case state.GRPC != nil:
			se, _ = fromGRPCStatus(state.GRPC)
		case state.HasTypedNil:
			// 聚合错误的 Error 方法可能直接调用空指针子节点。
			se = New(errors.UnknownCode, errors.UnknownReason, http.StatusText(http.StatusInternalServerError))
		default:
			se = New(errors.UnknownCode, errors.UnknownReason, err.Error())
		}
	}
	// 只在状态外采集了栈时保留包装链，普通 %w 不改写原有 cause。
	frames, _ := findStack(err, true)
	if frames == nil {
		return se
	}
	if state.HasTypedNil {
		// 只展开帧，避免格式化可能包含空指针的聚合错误。
		return se.WithMetadata(map[string]string{mdErrStackKey: fmt.Sprintf("%+v", frames)})
	}
	return se.WithCause(err)
}

// fromGRPCStatus 同时报告状态是否携带明确的业务错误信息。
func fromGRPCStatus(gs *status.Status) (*Error, bool) {
	ret := New(
		httpstatus.FromGRPCCode(gs.Code()),
		errors.UnknownReason,
		gs.Message(),
	)
	for _, detail := range gs.Details() {
		switch d := detail.(type) {
		case *errdetails.ErrorInfo:
			ret.Reason = d.Reason
			ret.Code = restoreUnknownHTTPCode(gs.Code(), d.Metadata, ret.Code)
			ret = ret.WithMetadata(d.Metadata)
			ret.receivedGRPCStack = d.Metadata[mdErrStackKey] != ""
			// 保留远端堆栈供内部日志和后续转发，仅清除响应头。
			delete(ret.Metadata, mdHTTPHeadersKey)
			delete(ret.Metadata, mdLegacyHTTPHeaderKey)
			// WithHTTPData 保留数字精度；无效远端 data 不影响原有错误码和 reason。
			raw := json.RawMessage(d.Metadata[mdHTTPDataKey])
			if json.Valid(raw) {
				ret = ret.WithHTTPData(raw)
			}
			return ret, true
		}
	}
	return ret, false
}

// restoreUnknownHTTPCode 在标准映射丢失状态码时，从可信范围内的传输元数据恢复原始值。
func restoreUnknownHTTPCode(grpcCode codes.Code, metadata map[string]string, fallback int32) int32 {
	if grpcCode != codes.Unknown {
		return fallback
	}
	parsed, err := strconv.ParseInt(metadata[mdHTTPCodeKey], 10, 32)
	if err != nil {
		return fallback
	}
	code := int(parsed)
	if code < http.StatusBadRequest || code > 599 {
		return fallback
	}
	// 拒绝与外层 gRPC status 不一致的 metadata，例如 Unknown 搭配 http_code=404。
	if httpstatus.ToGRPCCode(code) != codes.Unknown {
		return fallback
	}
	return int32(code)
}
