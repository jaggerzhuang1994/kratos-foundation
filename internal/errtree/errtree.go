// Package errtree 提供错误链检查和聚合错误分支判断。
//
// 停机、关闭和重连判断需要区分“全部是取消/关闭”与“取消中混有真实故障”；
// 本包统一这类判断的遍历语义，避免各领域各写一份并在 nil、空聚合上出现差异。
package errtree

import (
	"errors"
	"reflect"
)

// LocalStack 只携带框架在本进程采集的代码帧，不包含错误正文或远端元数据。
type LocalStack struct {
	Source string
	Frames string
}

// IsNil 报告 err 是否为空，或是否持有带类型的空指针。
func IsNil(err error) bool {
	if err == nil {
		return true
	}
	value := reflect.ValueOf(err)
	return value.Kind() == reflect.Pointer && value.IsNil()
}

// Any 由外到内遍历错误树中所有非空节点（跳过 nil 与带类型空指针），任一节点满足 match 即返回 true。
func Any(err error, match func(error) bool) bool {
	if IsNil(err) {
		return false
	}
	if match(err) {
		return true
	}
	if wrapped, ok := err.(interface{ Unwrap() error }); ok {
		return Any(wrapped.Unwrap(), match)
	}
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		for _, child := range joined.Unwrap() {
			if Any(child, match) {
				return true
			}
		}
	}
	return false
}

// Is 语义同标准库 errors.Is，但跳过链路中的带类型空指针节点，避免触发第三方 Unwrap/Is 空指针解引用。
func Is(err, target error) bool {
	if IsNil(target) {
		return IsNil(err)
	}
	comparable := reflect.TypeOf(target).Comparable()
	return Any(err, func(node error) bool {
		if comparable && node == target {
			return true
		}
		if custom, ok := node.(interface{ Is(error) bool }); ok {
			return custom.Is(target)
		}
		return false
	})
}

// As 查找第一个非空匹配，保留自定义 As 语义，跳过无法安全调用方法的空指针。
func As[T error](err error, target *T) bool {
	return Any(err, func(node error) bool {
		value, ok := node.(T)
		if !ok {
			custom, ok := node.(interface{ As(any) bool })
			if !ok || !custom.As(&value) || IsNil(value) {
				return false
			}
		}
		*target = value
		return true
	})
}

// Every 报告 err 的每个分支是否都满足 match。
//
// 沿 Unwrap() error 单链向下查找聚合节点（Unwrap() []error）；遇到聚合时要求每个
// 非 nil 子错误递归满足 match。没有聚合的单链以链顶错误调用一次 match，因此 match
// 内的 errors.Is/As 仍按标准语义沿链查找，中间节点自定义的 Is/As 也会生效。
// err 为 nil，或聚合中不含任何非 nil 子错误时返回 false。
func Every(err error, match func(error) bool) bool {
	for cause := err; cause != nil; {
		switch node := cause.(type) {
		case interface{ Unwrap() []error }:
			matched := false
			for _, child := range node.Unwrap() {
				if child == nil {
					continue
				}
				if !Every(child, match) {
					return false
				}
				matched = true
			}
			return matched
		case interface{ Unwrap() error }:
			cause = node.Unwrap()
		default:
			cause = nil
		}
	}
	return err != nil && match(err)
}

// Only 报告 err 的每个分支是否都 errors.Is(target)；语义同 Every。
func Only(err, target error) bool {
	return Every(err, func(err error) bool { return errors.Is(err, target) })
}
