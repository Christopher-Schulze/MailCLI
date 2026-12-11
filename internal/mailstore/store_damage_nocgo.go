//go:build !cgo

package mailstore

// damagedStoreError has nothing to recognize: without cgo no SQLite driver
// opens the Envelope Index.
func damagedStoreError(error) error { return nil }
