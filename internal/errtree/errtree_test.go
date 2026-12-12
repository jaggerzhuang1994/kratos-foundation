package errtree

import (
	"context"
	"errors"
	"fmt"
	"testing"
)

// multiError 模拟保留 nil 子错误的自定义聚合，标准 errors.Join 会提前剔除 nil。
type multiError []error

func (m multiError) Error() string   { return "multi" }
func (m multiError) Unwrap() []error { return m }

// canceledAlias 在中间节点声明取消语义，验证单链按 errors.Is 标准语义判断。
type canceledAlias struct{ cause error }

func (e canceledAlias) Error() string        { return "alias" }
func (e canceledAlias) Unwrap() error        { return e.cause }
func (e canceledAlias) Is(target error) bool { return target == context.Canceled }

type nilPointerError struct{}

func (*nilPointerError) Error() string { return "pointer error" }

func TestIsNil(t *testing.T) {
	var typedNil *nilPointerError
	if !IsNil(nil) || !IsNil(typedNil) || IsNil(&nilPointerError{}) || IsNil(errors.New("value")) {
		t.Fatal("incorrect nil error classification")
	}
}

type panickingNilError struct{}

func (e *panickingNilError) Error() string { return "panicking" }
func (e *panickingNilError) Unwrap() error {
	if e == nil {
		panic("nil unwrap")
	}
	return nil
}

func TestAnySkipsNilNodesAndStopsAtMatch(t *testing.T) {
	var typedNil *panickingNilError
	tree := multiError{nil, typedNil, fmt.Errorf("wrapped: %w", context.Canceled), context.DeadlineExceeded}
	ok := Any(tree, func(node error) bool {
		if IsNil(node) || node == context.DeadlineExceeded {
			t.Fatalf("unexpected node %T", node)
		}
		return node == context.Canceled
	})
	if !ok {
		t.Fatal("missed nested error")
	}
}

func TestIsSkipsTypedNilNodes(t *testing.T) {
	var typedNil *panickingNilError
	if !Is(nil, nil) || !Is(typedNil, nil) || Is(errors.New("x"), nil) {
		t.Fatal("nil target handling changed")
	}
	wrapped := fmt.Errorf("wrap: %w", typedNil)
	joined := errors.Join(typedNil, canceledAlias{cause: errors.New("other")})
	if Is(wrapped, context.Canceled) {
		t.Fatal("typed-nil matched Canceled")
	}
	if !Is(joined, context.Canceled) {
		t.Fatal("joined error lost custom Is match after typed-nil")
	}
	if !Is(errors.Join(typedNil, fmt.Errorf("call: %w", context.DeadlineExceeded)), context.DeadlineExceeded) {
		t.Fatal("joined error lost leaf match after typed-nil")
	}
}

type customAlias struct{ error }

func (a customAlias) As(target any) bool {
	out, ok := target.(**nilPointerError)
	if ok {
		*out = &nilPointerError{}
	}
	return ok
}

func TestAsSkipsTypedNilNodes(t *testing.T) {
	var missing *panickingNilError
	var got *nilPointerError
	want := &nilPointerError{}
	if !As(errors.Join(missing, want), &got) || got != want {
		t.Fatal("missed valid sibling")
	}
	if !As(customAlias{errors.New("alias")}, &got) || got == nil {
		t.Fatal("lost custom As")
	}
	if As(fmt.Errorf("wrap: %w", missing), &got) {
		t.Fatal("matched missing error")
	}
}

func TestOnly(t *testing.T) {
	failure := errors.New("failure")
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{name: "nil", err: nil, want: false},
		{name: "leaf", err: context.Canceled, want: true},
		{name: "other leaf", err: failure, want: false},
		{name: "wrapped leaf", err: fmt.Errorf("stop: %w", context.Canceled), want: true},
		{name: "join all match", err: errors.Join(context.Canceled, fmt.Errorf("x: %w", context.Canceled)), want: true},
		{name: "join with failure", err: errors.Join(context.Canceled, failure), want: false},
		{name: "wrapped join with failure", err: fmt.Errorf("x: %w", errors.Join(context.Canceled, failure)), want: false},
		{name: "nested join", err: errors.Join(errors.Join(context.Canceled), fmt.Errorf("y: %w", errors.Join(context.Canceled))), want: true},
		{name: "nil children skipped", err: multiError{nil, context.Canceled, nil}, want: true},
		{name: "only nil children", err: multiError{nil, nil}, want: false},
		{name: "empty aggregate", err: multiError{}, want: false},
		{name: "intermediate Is", err: canceledAlias{cause: failure}, want: true},
		{name: "multi-wrap %w", err: fmt.Errorf("%w; %w", context.Canceled, failure), want: false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := Only(test.err, context.Canceled); got != test.want {
				t.Fatalf("Only(%v) = %v, want %v", test.err, got, test.want)
			}
		})
	}
}

func TestEveryCallsMatchOncePerBranch(t *testing.T) {
	first, second := errors.New("first"), errors.New("second")
	var seen []error
	ok := Every(fmt.Errorf("top: %w", errors.Join(first, second)), func(err error) bool {
		seen = append(seen, err)
		return true
	})
	if !ok || len(seen) != 2 || seen[0] != first || seen[1] != second {
		t.Fatalf("Every() = %v, seen %v", ok, seen)
	}
	// 单链只在链顶判断一次，让 match 自己沿链查找。
	seen = nil
	top := fmt.Errorf("top: %w", first)
	if !Every(top, func(err error) bool { seen = append(seen, err); return true }) || len(seen) != 1 || seen[0] != top {
		t.Fatalf("single chain seen %v", seen)
	}
}
