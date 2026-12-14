package backoff

import (
	"context"
	"errors"
	"math"
	"testing"
	"testing/synctest"
	"time"
)

func TestNext(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		current, limit, want time.Duration
	}{
		{"disabled", 0, 10, 0}, {"negative", -1, 10, 0}, {"no maximum", 1, 0, 0}, {"double", 2, 6, 4}, {"half", 3, 6, 6}, {"cap", 4, 7, 7}, {"already above", 8, 5, 5}, {"overflow", math.MaxInt64 - 1, math.MaxInt64, math.MaxInt64},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := Next(tc.current, tc.limit); got != tc.want {
				t.Fatalf("Next(%v, %v) = %v, want %v", tc.current, tc.limit, got, tc.want)
			}
		})
	}
}

func TestWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		if err := Wait(t.Context(), time.Second); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if err := Wait(ctx, time.Hour); !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled wait: %v", err)
		}
		if err := Wait(ctx, 0); err != nil {
			t.Fatalf("zero delay: %v", err)
		}
		if elapsed := time.Since(start); elapsed != time.Second {
			t.Fatalf("elapsed %v", elapsed)
		}
	})
}
