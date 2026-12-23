package observability

import (
	"errors"
	"fmt"
	"regexp"

	"github.com/jaggerzhuang1994/kratos-foundation/v2/internal/errtree"
	fe "github.com/jaggerzhuang1994/kratos-foundation/v2/pkg/errors"
)

// reason 可能来自协议解码，拒绝自由文本和换行。
var taskReason = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9_.-]{0,63}$`)

// TaskErrorFields 只供后台任务本地日志使用。只沿单条因果链查找，不混用聚合错误的不同分支。
func TaskErrorFields(err error) []any {
	var fields []any
	var local *fe.Error
	var stack errtree.LocalStack
	var cause error
	for ; !errtree.IsNil(err); err = errors.Unwrap(err) {
		cause = err
		switch e := err.(type) {
		case *fe.Error:
			if local == nil {
				local = e
				fields = append(fields, "code", e.Code)
				if taskReason.MatchString(e.Reason) {
					fields = append(fields, "error_reason", e.Reason)
				}
				fields = append(fields, e.LogFields()...)
			}
		case interface{ LocalStack() errtree.LocalStack }:
			stack = e.LocalStack()
		}
	}
	if cause != nil {
		fields = append(fields, "cause_type", fmt.Sprintf("%T", cause))
	}
	// 旧版 WithErrStack 与远端诊断共用 Metadata，只读取校验过的来源行。
	if stack.Source == "" && local != nil {
		stack.Source = local.SourceLocation()
	}
	if stack.Source != "" {
		fields = append(fields, "error.source", stack.Source)
	}
	if stack.Frames != "" {
		fields = append(fields, "stack", stack.Frames)
	}
	return fields
}
