package mail

import (
	"path/filepath"
	"runtime"
	"testing"
)

// Output paths that differ only in case are one file on default macOS
// volumes and two files on Linux; identical paths are rejected everywhere.
func TestBatchOutputPathDuplicatesFollowPlatformCase(t *testing.T) {
	directory := t.TempDir()
	request := func(first, second string) BatchRequest {
		return BatchRequest{Operation: BatchOperationAttachmentSave, Items: []BatchItem{
			{ID: "one", Ref: batchTestMessageRef(t, "one"), AttachmentID: "1", OutputPath: filepath.Join(directory, first)},
			{ID: "two", Ref: batchTestMessageRef(t, "two"), AttachmentID: "2", OutputPath: filepath.Join(directory, second)},
		}}
	}
	if _, err := validateBatchRequest(request("a.eml", "./a.eml")); err == nil {
		t.Fatal("identical cleaned output paths were accepted")
	}
	_, err := validateBatchRequest(request("A.eml", "a.eml"))
	if runtime.GOOS == "darwin" && err == nil {
		t.Fatal("macOS accepted output paths that differ only in case")
	}
	if runtime.GOOS != "darwin" && err != nil {
		t.Fatalf("case-distinct output paths were rejected: %v", err)
	}
}
