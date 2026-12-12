package errors

import (
	"context"
	stderrors "errors"
	"net/http"

	"google.golang.org/grpc/codes"
)

// UpstreamResult 携带网关出站调用结束时已经确认的事实。
type UpstreamResult struct {
	// ResponseReceived 表示实际交付了上游的错误响应。框架 HTTP 解码器可直接提供该事实，
	// 裸 gRPC 状态本身不能证明来源。
	ResponseReceived bool
	// ContextErr 为出站调用完成时观察到的 context.Err()，没有已知结果时为 nil。
	ContextErr error
}

// NormalizeGateway 在网关路由显式启用时，根据入口 ctx 和出站事实翻译错误。
// 已交付的业务错误保留公开字段。来源未知时沿用 Normalize 的兼容行为。
func NormalizeGateway(ctx context.Context, err error, upstream UpstreamResult) error {
	if err == nil {
		return nil
	}
	explicit := localStatus(err)
	received := upstream.ResponseReceived || (explicit != nil && explicit.receivedHTTPStatus)
	ingressErr := ctx.Err()
	outboundExpired := !received && stderrors.Is(upstream.ContextErr, context.DeadlineExceeded)
	outboundCanceled := !received && stderrors.Is(upstream.ContextErr, context.Canceled)
	nativeCode := codes.OK
	if explicit == nil {
		if native := GRPCStatus(err); native != nil {
			nativeCode = native.Code()
			if state, ok := fromGRPCStatus(native); ok {
				explicit = state
			}
		}
	}
	if explicit != nil && validHTTPError(int(explicit.Code)) && !inferredCancellation(explicit) &&
		(received || (ingressErr == nil && !outboundExpired && !outboundCanceled)) {
		return gatewayStatus(explicit, err)
	}

	// 已确认交付的原生状态即使没有 ErrorInfo，也优先于稍后发生的入口取消。
	// 两端都取消时仍由入口决定归因。
	if !received || nativeCode == codes.OK || nativeCode == codes.Canceled {
		switch ingressErr {
		case context.Canceled:
			state := New(499, "CLIENT_CANCELED", "Client Closed Request")
			return gatewayCancellation(state, err, "caller")
		case context.DeadlineExceeded:
			return gatewayTimeout(err)
		}
	}

	if received {
		if inferredCancellation(explicit) || nativeCode == codes.Canceled {
			state := New(http.StatusBadGateway, "UPSTREAM_CANCELED", "Bad Gateway")
			return gatewayCancellation(state, err, "upstream")
		}
		if nativeCode == codes.DeadlineExceeded {
			return gatewayTimeout(err)
		}
		if nativeCode == codes.Unavailable {
			return gatewayStatus(New(http.StatusServiceUnavailable, "UNAVAILABLE", "Service Unavailable"), err)
		}
	} else if outboundExpired {
		return gatewayTimeout(err)
	} else if outboundCanceled {
		state := New(http.StatusBadGateway, "OUTBOUND_CANCELED", "Bad Gateway")
		return gatewayCancellation(state, err, "outbound")
	}
	normalized := Normalize(err)
	if state, ok := normalized.(*Error); ok {
		if inferredCancellation(state) {
			return gatewayCancellation(state, normalized, "unknown")
		}
		return gatewayStatus(state, normalized)
	}
	return normalized
}

func inferredCancellation(state *Error) bool {
	return state != nil && state.Code == 499 && (state.Reason == "" || state.Reason == "CLIENT_CANCELED")
}

func gatewayTimeout(cause error) *Error {
	return gatewayStatus(New(http.StatusGatewayTimeout, "DEADLINE_EXCEEDED", "Gateway Timeout"), cause)
}

func gatewayStatus(state *Error, cause error) *Error {
	if state == cause {
		state = clone(state)
	} else {
		state = state.WithCause(cause)
	}
	state.gatewayStatus = true
	return state
}

func gatewayCancellation(state *Error, cause error, source string) *Error {
	state = gatewayStatus(state, cause)
	state.cancellationSource = source
	return state
}
