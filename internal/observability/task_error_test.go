package observability

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	fe "github.com/jaggerzhuang1994/kratos-foundation/v2/pkg/errors"
)

func TestTaskErrorFields(t *testing.T) {
	inner := fe.New(500, "INNER", "private-marker").WithLogFields("stage", "inner").
		WithCause(fe.WithStack(errors.New("private-marker")))
	outer := fe.New(500, "WRITE_FAILED", "private-marker").WithLogFields("stage", "outer", "token", "private-marker").
		WithErrStack().WithCause(inner)
	got := fmt.Sprint(TaskErrorFields(fmt.Errorf("private-marker: %w", outer)))
	for _, want := range []string{"WRITE_FAILED", "error.stage outer", "error.source task_error_test.go:", "TestTaskErrorFields", "cause_type"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %s in %s", want, got)
		}
	}
	for _, raw := range []string{"private-marker", "inner", "INNER"} {
		if strings.Contains(got, raw) {
			t.Fatal(got)
		}
	}
	for _, err := range []error{nil, (*fe.Error)(nil), errors.Join(outer, inner),
		fe.NewHTTPResponseError(500, "REMOTE\nprivate-marker", "private-marker").WithMetadata(map[string]string{"err_stack": "\nremote\n\tbad.go:42\nprivate-marker"}),
	} {
		fields := fmt.Sprint(TaskErrorFields(err))
		if strings.Contains(fields, "private-marker") || strings.Contains(fields, "error.source") || strings.Contains(fields, "error.stage") {
			t.Fatal(fields)
		}
	}
}
