//go:build !darwin

package mailstore

import (
	"context"
	"fmt"
)

// readAccountOrdering has no Mail preferences to read outside macOS.
func readAccountOrdering(_ context.Context, path string) ([]string, error) {
	return nil, operationError(
		"mail_store_preferences_unavailable",
		fmt.Sprintf("cannot read Mail account ordering from %s: Mail preferences exist only on macOS", path),
	)
}
