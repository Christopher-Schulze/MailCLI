package compose

import "context"

func Handoff(ctx context.Context, request Request) (Result, error) {
	return HandoffWithDispatch(ctx, request, nil)
}
