//go:build cgo

package mailstore

import (
	"errors"
	"fmt"

	"github.com/mattn/go-sqlite3"
)

// damagedStoreError names a damaged Envelope Index, which neither an update
// nor a permission can repair. It returns nil for every other failure.
func damagedStoreError(err error) error {
	failure, ok := errors.AsType[sqlite3.Error](err)
	if !ok || (failure.Code != sqlite3.ErrCorrupt && failure.Code != sqlite3.ErrNotADB) {
		return nil
	}
	return operationError("unsupported_mail_store_schema", fmt.Sprintf("Envelope Index is damaged: %v", err))
}
