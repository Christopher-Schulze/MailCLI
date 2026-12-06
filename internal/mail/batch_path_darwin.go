package mail

import (
	"path/filepath"
	"strings"
)

// batchPathKey folds case because default macOS volumes are case-insensitive.
// It is an early duplicate check only; publication never overwrites a file.
func batchPathKey(path string) string {
	return strings.ToLower(filepath.Clean(path))
}
