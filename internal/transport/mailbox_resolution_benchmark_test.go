package transport

import (
	"fmt"
	"testing"
)

// BenchmarkResolveMailboxPath resolves one path against a 1,000-folder
// catalog, and every local path of a 512-folder account as sync --check does.
func BenchmarkResolveMailboxPath(b *testing.B) {
	catalog := func(folders int) ([]MailboxInfo, [][]string) {
		mailboxes := make([]MailboxInfo, folders)
		paths := make([][]string, folders)
		for index := range folders {
			path := []string{"Projects", fmt.Sprintf("Folder %04d", index)}
			name := path[0] + "/" + path[1]
			mailboxes[index] = MailboxInfo{Name: name, WireName: name, DisplayName: path[1], DisplayPath: path,
				Delimiter: "/", Encoding: MailboxEncodingUTF8}
			paths[index] = path
		}
		return mailboxes, paths
	}
	b.Run("one-of-1000", func(b *testing.B) {
		mailboxes, paths := catalog(1000)
		want := mailboxes[999].WireName
		b.ReportAllocs()
		for b.Loop() {
			if name, err := ResolveMailboxPath(mailboxes, paths[999]); err != nil || name != want {
				b.Fatalf("resolved %q: %v", name, err)
			}
		}
	})
	b.Run("all-of-512", func(b *testing.B) {
		mailboxes, paths := catalog(512)
		b.ReportAllocs()
		for b.Loop() {
			for index, path := range paths {
				if name, err := ResolveMailboxPath(mailboxes, path); err != nil || name != mailboxes[index].WireName {
					b.Fatalf("resolved %q: %v", name, err)
				}
			}
		}
	})
}
