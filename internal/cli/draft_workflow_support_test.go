package cli

import (
	"context"
	"io"
	"mailcli/internal/compose"
	"mailcli/internal/mail"
)

type composeHandoffFunc func(context.Context, compose.Request) (compose.Result, error)

func runDraftHandoffWith(
	ctx context.Context,
	service *mail.Service,
	args []string,
	stdout io.Writer,
	stderr io.Writer,
	handoff composeHandoffFunc,
) int {
	return runDraftHandoffWithDispatch(ctx, service, args, stdout, stderr,
		func(ctx context.Context, request compose.Request, observer compose.DispatchObserver) (compose.Result, error) {
			if observer != nil {
				if err := observer(); err != nil {
					return compose.Result{}, err
				}
			}
			return handoff(ctx, request)
		},
	)
}
