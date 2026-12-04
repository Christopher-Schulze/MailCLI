package mailstore

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

func validatePathWithoutSymlinks(root string, path string) error {
	relative, err := filepath.Rel(root, path)
	if err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
		return operationError("unsafe_message_source", "message source escapes the Mail store")
	}
	current := root
	components := strings.Split(relative, string(filepath.Separator))
	for _, component := range components {
		current = filepath.Join(current, component)
		info, err := os.Lstat(current)
		if err != nil {
			return fmt.Errorf("inspect message source component: %w", err)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return operationError("unsafe_message_source", "message source path contains a symlink")
		}
	}
	return nil
}
