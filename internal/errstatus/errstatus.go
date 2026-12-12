// Package errstatus 在传输层与观测层之间共享结构化错误和原生 gRPC 状态的选择规则。
package errstatus

import (
	"github.com/jaggerzhuang1994/kratos-foundation/v2/internal/errtree"
	"google.golang.org/grpc/status"
)

// Structured 通过公开访问器兼容旧版生成器。
type Structured interface {
	error
	GetCode() int32
	GetReason() string
	GetMessage() string
	GetMetadata() map[string]string
}

type grpcError interface {
	error
	GRPCStatus() *status.Status
}

// State 的本地状态和原生状态互斥，Source 仅在选中原生状态时记录提供它的错误。
type State struct {
	Local  Structured
	GRPC   *status.Status
	Source error
	// HasTypedNil 表示未找到状态且错误链含空指针，调用方应避免直接格式化聚合错误。
	HasTypedNil bool
}

// Resolve 保留外层显式状态。聚合分支间优先采用本地结构化状态，避免混用不同来源的状态码。
func Resolve(err error) State {
	return resolve(err, false)
}

// FirstGRPC 供原始状态读取接口使用，不对聚合分支做业务优先级排序。
func FirstGRPC(err error) *status.Status {
	return resolve(err, true).GRPC
}

func resolve(err error, raw bool) State {
	for !errtree.IsNil(err) {
		if local, ok := err.(Structured); ok && !raw {
			return State{Local: local}
		}
		native, ok := err.(grpcError)
		if !ok {
			if custom, ok := err.(interface{ As(any) bool }); ok && !custom.As(&native) {
				native = nil
			}
		}
		if !errtree.IsNil(native) {
			if gs := native.GRPCStatus(); gs != nil {
				return State{GRPC: gs, Source: native}
			}
		}
		switch wrapped := err.(type) {
		case interface{ Unwrap() error }:
			err = wrapped.Unwrap()
		case interface{ Unwrap() []error }:
			var first State
			for _, child := range wrapped.Unwrap() {
				state := resolve(child, raw)
				if state.Local != nil || (raw && state.GRPC != nil) {
					return state
				}
				if first.GRPC == nil && (state.GRPC != nil || state.HasTypedNil) {
					first = state
				}
			}
			return first
		default:
			return State{}
		}
	}
	return State{HasTypedNil: err != nil}
}
