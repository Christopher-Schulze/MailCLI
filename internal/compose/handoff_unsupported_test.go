//go:build !darwin || !cgo

package compose

import (
	"context"
	"errors"
	"testing"
)

func TestUnsupportedNativeHandoffHasNoDispatch(t *testing.T) {
	for _, test := range []struct {
		name     string
		canceled bool
	}{
		{name: "unsupported"},
		{name: "canceled", canceled: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if test.canceled {
				cancel()
			}
			observed := false
			result, err := HandoffWithDispatch(ctx, Request{}, func() error {
				observed = true
				return nil
			})
			if observed || result.Opened {
				t.Fatalf("unsupported handoff dispatched: result=%+v observer=%t", result, observed)
			}
			if test.canceled {
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("canceled handoff error=%v", err)
				}
				return
			}
			var failure *Error
			if !errors.As(err, &failure) || failure.Code != "unsupported_platform" ||
				failure.OutcomeUnknown() || failure.DispatchedToNative() || result.State != StateConfirmedFailure {
				t.Fatalf("unsupported handoff result=%+v error=%v", result, err)
			}
		})
	}
}
