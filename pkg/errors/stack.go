package errors

import (
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"runtime"
	"strconv"

	"github.com/jaggerzhuang1994/kratos-foundation/v2/internal/errstatus"
	"github.com/jaggerzhuang1994/kratos-foundation/v2/internal/errtree"
	"google.golang.org/grpc/status"
)

type stackError struct {
	error
	frames *stack
}

func (e *stackError) Unwrap() error { return e.error }

func (e *stackError) Format(s fmt.State, verb rune) {
	if verb == 'q' {
		_, _ = fmt.Fprintf(s, "%q", e.Error())
		return
	}
	_, _ = io.WriteString(s, e.Error())
	if verb == 'v' && s.Flag('+') {
		_, _ = fmt.Fprintf(s, "%+v", e.frames)
	}
}

// WithStack 在首次发现故障的位置记录本地栈，保留原始错误链和状态。
// nil 返回 nil，已有本地栈时复用原错误。只在需要诊断时展开调用帧。
func WithStack(err error) error {
	if errtree.IsNil(err) {
		return nil
	}
	if failureSource(err) != "" {
		return err
	}
	return &stackError{error: err, frames: callers(3)}
}

// FromError 通常直接返回内层状态。WithStack 在状态外采集的栈需要随包装链一起保留。
func keepOuterStack(se *Error, err error, hasTypedNil bool) *Error {
	for outer := err; !errtree.IsNil(outer); outer = errors.Unwrap(outer) {
		switch e := outer.(type) {
		case *stackError:
			if hasTypedNil {
				// 只展开帧，避免格式化可能包含空指针的聚合错误。
				return se.WithMetadata(map[string]string{mdErrStackKey: fmt.Sprintf("%+v", e.frames)})
			}
			return se.WithCause(err)
		case errstatus.Structured, interface{ GRPCStatus() *status.Status }:
			return se
		}
	}
	return se
}

// 只沿单条因果链查找。遇到远端协议边界或聚合分支就停止，不借用其他错误的位置。
func failureSource(err error) string {
	var source string
	for ; !errtree.IsNil(err); err = errors.Unwrap(err) {
		switch e := err.(type) {
		case *stackError:
			frame, _ := runtime.CallersFrames(*e.frames).Next()
			return filepath.Base(frame.File) + ":" + strconv.Itoa(frame.Line)
		case errstatus.Structured:
			if se, ok := e.(*Error); ok && (se.receivedHTTPStatus || se.receivedGRPCStack || se.gatewayStatus) {
				return source
			}
			if loc := sourceLine(e.GetMetadata()[mdErrStackKey]); loc != "" {
				source = loc
			}
		case interface{ GRPCStatus() *status.Status }:
			return source
		}
	}
	return source
}
