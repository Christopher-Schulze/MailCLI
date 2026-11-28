package mail

import (
	"context"
	"path/filepath"
	"runtime"

	"mailcli/internal/statepaths"
)

func (s *Service) draftRestoreEpoch(ctx context.Context, root string) (string, error) {
	if runtime.GOOS != "linux" || s.draftRoot != "" {
		return "", nil
	}
	return (statepaths.Paths{Data: filepath.Dir(root)}).RestoreEpoch(ctx)
}
