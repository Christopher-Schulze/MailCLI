package statepaths

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"mailcli/internal/mailref"
	"mailcli/internal/privatefile"
)

const (
	storeIdentityFile = "store-id"
	maxStoreIDBytes   = 128
)

var ErrStoreIdentityMissing = errors.New("mail store identity is missing")

// ReadStoreID returns the persisted identity without creating data directories.
func (p Paths) ReadStoreID(ctx context.Context) (string, error) {
	data, err := privatefile.Read(ctx, p.Data, storeIdentityFile, maxStoreIDBytes)
	if errors.Is(err, os.ErrNotExist) && !errors.Is(err, privatefile.ErrChanged) {
		return "", ErrStoreIdentityMissing
	}
	if err != nil {
		return "", fmt.Errorf("read mail store identity: %w", err)
	}
	return parseStoreID(data)
}

// EnsureStoreID creates one identity per data root, even if two processes
// initialize the same installation at the same time.
func (p Paths) EnsureStoreID(ctx context.Context) (id string, err error) {
	if err := privatefile.Update(ctx, p.Data, storeIdentityFile, maxStoreIDBytes, func(old []byte) ([]byte, error) {
		if old == nil {
			generated, err := mailref.NewUUID()
			if err != nil {
				return nil, err
			}
			id = generated
			return []byte(id + "\n"), nil
		}
		var parseErr error
		id, parseErr = parseStoreID(old)
		return old, parseErr
	}); err != nil {
		return "", fmt.Errorf("initialize mail store identity: %w", err)
	}
	return id, nil
}

func parseStoreID(content []byte) (string, error) {
	id, terminated := strings.CutSuffix(string(content), "\n")
	if !terminated || !mailref.ValidUUID(id) {
		return "", errors.New("mail store identity is malformed")
	}
	return id, nil
}
