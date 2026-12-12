package errors

import (
	stderrors "errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	kratoserrors "github.com/go-kratos/kratos/v2/errors"
)

func TestErrorMatchingCauseFormattingAndHelpers(t *testing.T) {
	cause := stderrors.New("storage unavailable")
	err := New(503, "UNAVAILABLE", "try later").
		WithCause(cause).
		WithReasonCode(7001).
		WithErrStack(1)

	if !stderrors.Is(err, cause) {
		t.Fatal("errors.Is did not reach cause")
	}
	if !stderrors.Is(err, New(503, "UNAVAILABLE", "different")) {
		t.Fatal("Error.Is did not match package status identity")
	}
	if !stderrors.Is(err, kratoserrors.New(503, "UNAVAILABLE", "different")) {
		t.Fatal("Error.Is did not match Kratos status identity")
	}
	if stderrors.Is(err, New(500, "UNAVAILABLE", "different")) {
		t.Fatal("Error.Is ignored status code")
	}
	if got := fmt.Sprintf("%s", err); !strings.Contains(got, "reason_code=7001") || strings.Contains(got, "storage unavailable") {
		t.Fatalf("compact format = %q", got)
	}
	if got := fmt.Sprintf("%q", err); !strings.HasPrefix(got, `"error:`) {
		t.Fatalf("quoted format = %q", got)
	}
	if got := fmt.Sprintf("%+v", err); !strings.Contains(got, "storage unavailable") || !strings.Contains(got, "errors_test.go") {
		t.Fatalf("verbose format does not contain cause and stack: %q", got)
	}

	if Code(err) != 503 || Reason(err) != "UNAVAILABLE" || Message(err) != "try later" || ReasonCode(err) != 7001 {
		t.Fatalf("helper projection = (%d, %q, %q, %d)", Code(err), Reason(err), Message(err), ReasonCode(err))
	}
	if ErrStack(err) == "" || HTTPData(err) != nil || len(HTTPHeaders(err)) != 0 {
		t.Fatal("helper projection lost stack or invented HTTP payload")
	}
	if Code(nil) != http.StatusOK || ReasonCode(nil) != http.StatusOK || Message(nil) != "" || ErrStack(nil) != "" || HTTPData(nil) != nil || len(HTTPHeaders(nil)) != 0 {
		t.Fatal("nil helper defaults changed")
	}
}

func TestHTTPResponseReceivedSurvivesWrappingAndCloning(t *testing.T) {
	received := NewHTTPResponseError(http.StatusBadGateway, "", "upstream failure")
	wrapped := fmt.Errorf("relay upstream response: %w", received.WithReasonCode(50201))
	if !HTTPResponseReceived(wrapped) {
		t.Fatal("complete response marker was lost")
	}
	for _, err := range []error{nil, New(http.StatusBadGateway, "", "local failure"), received.GRPCStatus().Err()} {
		if HTTPResponseReceived(err) {
			t.Fatalf("unexpected complete HTTP response: %v", err)
		}
	}
}

//go:noinline
func createStackError() *Error {
	return New(500, "INTERNAL", "internal").WithErrStack()
}

// WithErrStack 的首帧是业务调用点，栈中不含错误包或日志包的内部帧。
func TestWithErrStackStartsAtCallSiteWithoutInternalFrames(t *testing.T) {
	stack := createStackError().ErrStack()
	lines := strings.Split(strings.TrimSpace(stack), "\n")
	if len(lines) < 2 || !strings.HasSuffix(lines[0], "pkg/errors.createStackError") {
		t.Fatalf("first frame = %q, want createStackError\n%s", lines[0], stack)
	}
	for _, frame := range lines {
		if strings.Contains(frame, "pkg/errors.callers") || strings.Contains(frame, "(*Error).WithErrStack") || strings.Contains(frame, "pkg/log.") {
			t.Fatalf("stack contains internal frame %q\n%s", frame, stack)
		}
	}
}

//go:noinline
func wrapWithOuterStack(cause error) *Error {
	return New(500, "OUTER", "outer").WithErrStack().WithCause(cause)
}

func TestTypedNilErrors(t *testing.T) {
	var legacy *kratoserrors.Error
	var local *Error
	if got := FromError(stderrors.Join(legacy, stderrors.New("other"))); got == nil || got.Message != "Internal Server Error" {
		t.Fatalf("unsafe joined error: %v", got)
	}
	for _, target := range []error{legacy, local} {
		t.Run(fmt.Sprintf("helpers-%T", target), func(t *testing.T) {
			if FromError(target) != nil || Code(target) != 200 || Reason(target) != kratoserrors.UnknownReason ||
				Message(target) != "" || ErrStack(target) != "" || ReasonCode(target) != 200 ||
				HTTPData(target) != nil || len(HTTPHeaders(target)) != 0 {
				t.Fatalf("typed nil helper mismatch for %T", target)
			}
		})
		t.Run(fmt.Sprintf("match-%T", target), func(t *testing.T) {
			if stderrors.Is(New(500, "X", "x"), target) || New(500, "X", "x").WithCause(target).Unwrap() != nil {
				t.Fatalf("typed nil matched or kept as cause: %T", target)
			}
		})
	}
	for name, err := range map[string]error{
		"top": legacy, "local": local, "wrapped": fmt.Errorf("wrap: %w", legacy),
		"joined": stderrors.Join(stderrors.New("plain"), legacy),
		"legacy": kratoserrors.New(500, "X", "x").WithCause(legacy),
		"cause":  New(500, "X", "x").WithCause(legacy),
	} {
		t.Run(name, func(t *testing.T) {
			if got := Code(Normalize(err)); got != 500 {
				t.Fatalf("status = %d, want 500", got)
			}
		})
	}
}

func TestDiagnosticsSkipTypedNilCauses(t *testing.T) {
	var cause *kratoserrors.Error
	err := createStackError().WithCause(cause)
	for _, diagnostic := range []string{err.ErrStack(), err.CapturedStack()} {
		if !strings.Contains(diagnostic, "pkg/errors.createStackError") || strings.Contains(diagnostic, "Cause by:") {
			t.Fatalf("unexpected diagnostic: %s", diagnostic)
		}
	}
}

func TestCapturedStackPreservesWrappedRemoteAndLocalFrames(t *testing.T) {
	t.Setenv("APP_ENV", "dev")
	remote := createStackError().GRPCStatus().Err()
	localCause := stderrors.New("local rejection details")
	wrapped := stderrors.Join(fmt.Errorf("remote call: %w", remote), localCause)
	outer := wrapWithOuterStack(wrapped)
	captured := outer.CapturedStack()
	for _, name := range []string{"pkg/errors.createStackError", "pkg/errors.wrapWithOuterStack"} {
		if strings.Count(captured, name) != 1 {
			t.Fatalf("missing or repeated frame %s in %q", name, captured)
		}
	}
	if strings.Contains(captured, localCause.Error()) || !strings.Contains(outer.ErrStack(), localCause.Error()) {
		t.Fatalf("unexpected cause handling in %q", captured)
	}
}

// 多层包装只保留各层显式采集的栈，每段栈恰好出现一次；格式化不会追加新的调用栈。
func TestNestedErrStackContainsEachCaptureOnce(t *testing.T) {
	t.Setenv("APP_ENV", "local")
	inner := createStackError()
	middle := New(503, "DEPENDENCY", "dependency").WithCause(fmt.Errorf("call inner: %w", inner))
	outer := wrapWithOuterStack(middle)
	for _, text := range []string{
		outer.ErrStack(),
		// 重复格式化与再次包装不重新采集栈。
		fmt.Sprintf("%+v", New(500, "WRAP", "wrap").WithCause(outer)),
		FromError(outer.GRPCStatus().Err()).ErrStack(),
	} {
		for _, capture := range []string{"pkg/errors.createStackError", "pkg/errors.wrapWithOuterStack"} {
			if got := strings.Count(text, capture); got != 1 {
				t.Fatalf("%s appears %d times\n%s", capture, got, text)
			}
		}
	}
}
