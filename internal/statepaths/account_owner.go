package statepaths

import (
	"context"
	"errors"
	"path/filepath"
	"time"

	"mailcli/internal/privatefile"
)

const accountOwnerWait = 5 * time.Second

// AccountOwnerWaitError proves the requested account operation never started.
type AccountOwnerWaitError struct {
	cause error
	code  string
}

func (err *AccountOwnerWaitError) Error() string {
	if err.code == "imap_account_busy" {
		return "the Linux account is busy synchronizing, changing a mailbox, or completing a Sent copy"
	}
	return "waiting for the Linux account owner was interrupted before the operation started"
}

func (err *AccountOwnerWaitError) Unwrap() error     { return err.cause }
func (err *AccountOwnerWaitError) ErrorCode() string { return err.code }

// WithAccountOwner serializes work that depends on the same account snapshot.
func (p Paths) WithAccountOwner(ctx context.Context, accountID string, operation func() error) error {
	entered := false
	err := privatefile.WithLockWait(ctx, filepath.Join(p.State, "sync"), accountID, accountOwnerWait, func() error {
		entered = true
		return operation()
	})
	if entered || err == nil {
		return err
	}
	switch {
	case errors.Is(err, context.Canceled):
		return &AccountOwnerWaitError{cause: err, code: "operation_canceled"}
	case errors.Is(err, context.DeadlineExceeded):
		if ctx.Err() != nil {
			return &AccountOwnerWaitError{cause: err, code: "operation_timeout"}
		}
		return &AccountOwnerWaitError{cause: err, code: "imap_account_busy"}
	default:
		return err
	}
}
