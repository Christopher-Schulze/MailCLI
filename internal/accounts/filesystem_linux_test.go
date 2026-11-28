package accounts

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

func TestLinuxAccountAndDataRootsOnSeparateFilesystems(t *testing.T) {
	paths := testPaths(t)
	memoryRoot, err := os.MkdirTemp("/dev/shm", "mailcli-roots-")
	if err != nil {
		t.Fatalf("Linux cross-filesystem fixture requires writable /dev/shm: %v", err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(memoryRoot); err != nil {
			t.Error(err)
		}
	})
	var configVolume, dataVolume unix.Stat_t
	if err := unix.Stat(filepath.Dir(filepath.Dir(paths.Config)), &configVolume); err != nil {
		t.Fatal(err)
	}
	if err := unix.Stat(memoryRoot, &dataVolume); err != nil {
		t.Fatal(err)
	}
	if configVolume.Dev == dataVolume.Dev {
		t.Fatal("config and tmpfs fixture unexpectedly share a device")
	}
	paths.Data = filepath.Join(memoryRoot, "data")
	paths.State = filepath.Join(memoryRoot, "state")
	ctx := context.Background()
	account, err := NewStore(paths).Upsert(ctx, testProfile(t), 0)
	if err != nil {
		t.Fatal(err)
	}
	catalog, err := NewStore(paths).Load(ctx)
	if err != nil || len(catalog.Accounts) != 1 || catalog.Accounts[0].ID != account.ID {
		t.Fatalf("reopen across filesystems: %+v, error=%v", catalog, err)
	}
}
