//go:build !darwin

package mail

import "path/filepath"

// batchPathKey keeps case: names that differ only in case are different
// files on case-sensitive file systems. It is an early duplicate check only;
// publication never overwrites a file.
func batchPathKey(path string) string {
	return filepath.Clean(path)
}
