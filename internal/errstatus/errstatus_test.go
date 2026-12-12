package errstatus

import (
	"errors"
	"testing"

	kratoserrors "github.com/go-kratos/kratos/v2/errors"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type wrapper struct {
	error
	state *status.Status
}

func (w wrapper) GRPCStatus() *status.Status { return w.state }
func (w wrapper) Unwrap() error              { return w.error }

func TestResolve(t *testing.T) {
	local := kratoserrors.BadRequest("BAD", "bad")
	native := status.New(codes.Unavailable, "busy")
	var missing *kratoserrors.Error
	for _, err := range []error{errors.Join(missing, native.Err(), local), wrapper{error: local}} {
		if got := Resolve(err); got.Local != local || got.GRPC != nil || got.Source != nil {
			t.Fatalf("mixed state = %+v", got)
		}
	}
	if got := FirstGRPC(errors.Join(missing, native.Err(), local)); got == nil || got.Code() != codes.Unavailable {
		t.Fatalf("raw status = %v", got)
	}
	outer := wrapper{error: local, state: native}
	if got := Resolve(errors.Join(missing, outer, status.Error(codes.NotFound, "missing"))); got.Local != nil || got.GRPC != native || got.Source != outer {
		t.Fatalf("outer state = %+v", got)
	}
}
