package mailstore

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

const accountOrderingPreferencesPlist = `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict><key>AccountOrdering</key><array>
<string>imap://account-one/</string><string>local://account-two/</string>
</array></dict></plist>`

const unrelatedPreferencesPlist = `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict><key>UnrelatedPreference</key><string>unchanged</string></dict></plist>`

func requirePlutil(t *testing.T) {
	t.Helper()
	info, err := os.Stat("/usr/bin/plutil")
	if errors.Is(err, os.ErrNotExist) {
		t.Skip("/usr/bin/plutil is unavailable")
	}
	if err != nil {
		t.Fatalf("stat /usr/bin/plutil: %v", err)
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0o111 == 0 {
		t.Skip("/usr/bin/plutil is not an executable regular file")
	}
}

func writePreferencesFixture(t *testing.T, source string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "com.apple.mail.plist")
	if err := os.WriteFile(path, []byte(source), 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	return path
}

func TestDiscoverVersionRootSelectsHighestReadableStore(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	for _, version := range []string{"V9", "V10", "Vbad"} {
		if err := os.MkdirAll(filepath.Join(root, version, "MailData"), 0o700); err != nil {
			t.Fatalf("MkdirAll() error = %v", err)
		}
	}
	for _, version := range []string{"V9", "V10"} {
		path := filepath.Join(root, version, "MailData", envelopeIndexName)
		if err := os.WriteFile(path, []byte("database"), 0o600); err != nil {
			t.Fatalf("WriteFile() error = %v", err)
		}
	}
	got, err := discoverVersionRoot(root)
	if err != nil {
		t.Fatalf("discoverVersionRoot() error = %v", err)
	}
	if got != filepath.Join(root, "V10") {
		t.Fatalf("discoverVersionRoot() = %q", got)
	}
}

func TestParseVersionDirectoryNameRequiresNumericSuffix(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		version int
		valid   bool
	}{
		{name: "V10", version: 10, valid: true},
		{name: "V010", version: 10, valid: true},
		{name: "V0", valid: false},
		{name: "V+10", valid: false},
		{name: "V10x", valid: false},
		{name: "10", valid: false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			version, valid := parseVersionDirectoryName(test.name)
			if version != test.version || valid != test.valid {
				t.Fatalf("parseVersionDirectoryName(%q) = (%d, %t), want (%d, %t)", test.name, version, valid, test.version, test.valid)
			}
		})
	}
}

func TestDiscoverVersionRootDistinguishesFirstUseFromBrokenStore(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name, want string
		prepare    func(*testing.T, string) string
	}{
		{name: "absent root", want: "mail_store_not_initialized", prepare: func(t *testing.T, root string) string {
			return filepath.Join(root, "Mail")
		}},
		{name: "empty root", want: "mail_store_not_initialized", prepare: func(t *testing.T, root string) string {
			return root
		}},
		{name: "incomplete generation", want: "mail_store_unavailable", prepare: func(t *testing.T, root string) string {
			writeStoreGeneration(t, root, "V10", false)
			return root
		}},
		{name: "not a directory", want: "mail_store_unavailable", prepare: func(t *testing.T, root string) string {
			path := filepath.Join(root, "Mail")
			if err := os.WriteFile(path, []byte("not a store"), 0o600); err != nil {
				t.Fatal(err)
			}
			return path
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, err := discoverVersionRoot(test.prepare(t, t.TempDir()))
			if errorCodeForTest(err) != test.want {
				t.Fatalf("discoverVersionRoot error = %v, want %s", err, test.want)
			}
			if test.want == "mail_store_not_initialized" && !strings.Contains(err.Error(), "Mail.app") {
				t.Fatalf("missing first-use remediation: %v", err)
			}
		})
	}
}

func TestDiscoverVersionRootRejectsNewerLayout(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	path := filepath.Join(root, "V11", "MailData", envelopeIndexName)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatalf("MkdirAll() error = %v", err)
	}
	if err := os.WriteFile(path, []byte("database"), 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	if _, err := discoverVersionRoot(root); errorCodeForTest(err) != "mail_store_version_unsupported" {
		t.Fatalf("discoverVersionRoot() error = %v, want mail_store_version_unsupported", err)
	}
}

func TestDiscoverVersionRootRejectsSymlinkedIndex(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	mailData := filepath.Join(root, "V10", "MailData")
	if err := os.MkdirAll(mailData, 0o700); err != nil {
		t.Fatalf("MkdirAll() error = %v", err)
	}
	target := filepath.Join(root, "outside")
	if err := os.WriteFile(target, []byte("database"), 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	if err := os.Symlink(target, filepath.Join(mailData, envelopeIndexName)); err != nil {
		t.Fatalf("Symlink() error = %v", err)
	}
	if _, err := discoverVersionRoot(root); err == nil {
		t.Fatal("discoverVersionRoot() error = nil")
	}
}

func TestNormalizeAccountOrdering(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name string
		raw  []string
		want []string
		err  string
	}{
		{"trimmed and deduplicated", []string{" imap://one/ ", "local://two/", "imap://one/"}, []string{"imap://one/", "local://two/"}, ""},
		{"empty list", nil, nil, "property is empty"},
		{"empty entry", []string{"imap://one/", "  "}, nil, "empty URL"},
	} {
		got, err := normalizeAccountOrdering(test.raw)
		if !slices.Equal(got, test.want) || (err == nil) != (test.err == "") || err != nil && !strings.Contains(err.Error(), test.err) {
			t.Fatalf("%s: normalizeAccountOrdering() = %#v, %v; want %#v, %q", test.name, got, err, test.want, test.err)
		}
	}
}

// requireMailPreferencesReader skips where Mail preferences are not read.
func requireMailPreferencesReader(t *testing.T) {
	t.Helper()
	if runtime.GOOS != "darwin" {
		t.Skip("Mail preferences are read only on macOS")
	}
}

func TestLoadActiveAccountURLsReadsBinaryAndTypedPreferences(t *testing.T) {
	requireMailPreferencesReader(t)
	requirePlutil(t)
	binary := writePreferencesFixture(t, accountOrderingPreferencesPlist)
	// plutil only builds the binary fixture; the code under test reads it in process.
	if output, err := exec.Command("/usr/bin/plutil", "-convert", "binary1", binary).CombinedOutput(); err != nil {
		t.Fatalf("convert fixture to binary plist: %v: %s", err, output)
	}
	got, err := loadActiveAccountURLs(context.Background(), Config{PreferencesPath: binary})
	if want := []string{"imap://account-one/", "local://account-two/"}; err != nil || !slices.Equal(got, want) {
		t.Fatalf("binary preferences: loadActiveAccountURLs() = %#v, %v; want %#v", got, err, want)
	}
	mixed := writePreferencesFixture(t, `<?xml version="1.0" encoding="UTF-8"?>
<plist version="1.0"><dict><key>AccountOrdering</key><array>
<integer>7</integer><string>imap://account-one/</string><dict/></array></dict></plist>`)
	got, err = loadActiveAccountURLs(context.Background(), Config{PreferencesPath: mixed})
	if err != nil || !slices.Equal(got, []string{"imap://account-one/"}) {
		t.Fatalf("mixed array: loadActiveAccountURLs() = %#v, %v; want the string entry only", got, err)
	}
	for _, test := range []struct{ name, source, code string }{
		{"string value", `<plist version="1.0"><dict><key>AccountOrdering</key><string>imap://one/</string></dict></plist>`, "mail_store_preferences_invalid"},
		{"empty array", `<plist version="1.0"><dict><key>AccountOrdering</key><array/></dict></plist>`, "mail_store_preferences_invalid"},
		{"array root", `<plist version="1.0"><array><string>imap://one/</string></array></plist>`, "mail_store_preferences_unavailable"},
		{"not a property list", "not a plist", "mail_store_preferences_unavailable"},
	} {
		path := writePreferencesFixture(t, test.source)
		if got, err := loadActiveAccountURLs(context.Background(), Config{PreferencesPath: path}); got != nil || errorCodeForTest(err) != test.code {
			t.Fatalf("%s: loadActiveAccountURLs() = %#v, %v; want %s", test.name, got, err, test.code)
		}
	}
}

func BenchmarkLoadActiveAccountURLsBinary(b *testing.B) {
	if runtime.GOOS != "darwin" {
		b.Skip("Mail preferences are read only on macOS")
	}
	path := filepath.Join(b.TempDir(), "com.apple.mail.plist")
	if err := os.WriteFile(path, []byte(accountOrderingPreferencesPlist), 0o600); err != nil {
		b.Fatal(err)
	}
	if output, err := exec.Command("/usr/bin/plutil", "-convert", "binary1", path).CombinedOutput(); err != nil {
		b.Fatalf("convert fixture to binary plist: %v: %s", err, output)
	}
	b.ReportAllocs()
	for b.Loop() {
		if urls, err := loadActiveAccountURLs(context.Background(), Config{PreferencesPath: path}); err != nil || len(urls) != 2 {
			b.Fatalf("loadActiveAccountURLs() = %#v, %v", urls, err)
		}
	}
}

func TestLoadActiveAccountURLsReadsPreferencesReadOnly(t *testing.T) {
	requireMailPreferencesReader(t)
	path := writePreferencesFixture(t, accountOrderingPreferencesPlist)
	got, err := loadActiveAccountURLs(context.Background(), Config{PreferencesPath: path})
	if err != nil {
		t.Fatalf("loadActiveAccountURLs() error = %v", err)
	}
	want := []string{"imap://account-one/", "local://account-two/"}
	if !slices.Equal(got, want) {
		t.Fatalf("loadActiveAccountURLs() = %#v, want %#v", got, want)
	}
	unchanged, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile() error = %v", err)
	}
	if string(unchanged) != accountOrderingPreferencesPlist {
		t.Fatal("reading the account ordering changed the temporary preferences fixture")
	}
}

func TestLoadActiveAccountURLsClassifiesMissingPlistKey(t *testing.T) {
	requireMailPreferencesReader(t)
	path := writePreferencesFixture(t, unrelatedPreferencesPlist)
	got, err := loadActiveAccountURLs(context.Background(), Config{PreferencesPath: path})
	if got != nil || errorCodeForTest(err) != "mail_store_preferences_unavailable" {
		t.Fatalf("loadActiveAccountURLs() = (%#v, %v), want typed preferences-unavailable error", got, err)
	}
	if !strings.Contains(err.Error(), path) {
		t.Fatalf("loadActiveAccountURLs() error = %v, want fixture path %q", err, path)
	}
}

func TestLoadActiveAccountURLsClassifiesContextCancellation(t *testing.T) {
	requireMailPreferencesReader(t)
	path := writePreferencesFixture(t, accountOrderingPreferencesPlist)
	operationContext, cancelOperation := context.WithCancel(context.Background())
	cancelOperation()
	got, err := loadActiveAccountURLs(operationContext, Config{PreferencesPath: path})
	if operationContext.Err() != context.Canceled || got != nil || errorCodeForTest(err) != "mail_store_preferences_unavailable" {
		t.Fatalf("loadActiveAccountURLs() = (%#v, %v), context error = %v", got, err, operationContext.Err())
	}
	if !strings.Contains(err.Error(), path) {
		t.Fatalf("loadActiveAccountURLs() error = %v, want fixture path %q", err, path)
	}
}

func TestDiscoverVersionRootRefusesAmbiguousNewerStore(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	writeStoreGeneration(t, root, "V10", true)
	writeStoreGeneration(t, root, "V11", true)

	_, err := discoverVersionRoot(root)
	if errorCodeForTest(err) != "ambiguous_mail_store_generation" {
		t.Fatalf("discoverVersionRoot() error = %v, want ambiguous_mail_store_generation", err)
	}
	for _, value := range []string{"V10", "V11", "PersistenceInfo.plist", "open Mail.app", "`mailcli doctor --json`"} {
		if !strings.Contains(err.Error(), value) {
			t.Fatalf("discoverVersionRoot() error = %v, want %q", err, value)
		}
	}
}

func TestDiscoverVersionRootUsesPersistenceInfoActiveGeneration(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	supported := writeStoreGeneration(t, root, "V10", true)
	writeStoreGeneration(t, root, "V11", true)
	writePersistenceInfo(t, root, "V10")

	got, err := discoverVersionRoot(root)
	if err != nil {
		t.Fatalf("discoverVersionRoot() error = %v", err)
	}
	if got != supported {
		t.Fatalf("discoverVersionRoot() = %q, want %q", got, supported)
	}
}

func TestDiscoverVersionRootRefusesSameGenerationPeer(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	writeStoreGeneration(t, root, "V10", true)
	writeStoreGeneration(t, root, "V010", true)

	_, err := discoverVersionRoot(root)
	if errorCodeForTest(err) != "ambiguous_mail_store_generation" {
		t.Fatalf("discoverVersionRoot() error = %v, want ambiguous_mail_store_generation", err)
	}
}

func TestDiscoverVersionRootRejectsActiveNewerStore(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	writeStoreGeneration(t, root, "V10", true)
	writeStoreGeneration(t, root, "V11", true)
	writePersistenceInfo(t, root, "V11")

	_, err := discoverVersionRoot(root)
	if errorCodeForTest(err) != "mail_store_version_unsupported" {
		t.Fatalf("discoverVersionRoot() error = %v, want mail_store_version_unsupported", err)
	}
	if !strings.Contains(err.Error(), "V11") || !strings.Contains(err.Error(), "`mailcli update`") {
		t.Fatalf("discoverVersionRoot() error = %v, want active V11 detail and the update step", err)
	}
}

func TestDiscoverVersionRootDoesNotTrustMalformedPersistenceInfo(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	writeStoreGeneration(t, root, "V10", true)
	writeStoreGeneration(t, root, "V11", true)
	writePersistenceInfo(t, root, "current")

	_, err := discoverVersionRoot(root)
	if errorCodeForTest(err) != "ambiguous_mail_store_generation" {
		t.Fatalf("discoverVersionRoot() error = %v, want ambiguous_mail_store_generation", err)
	}
	if !strings.Contains(err.Error(), "not a numeric generation") {
		t.Fatalf("discoverVersionRoot() error = %v, want malformed marker detail", err)
	}
}

func TestSelectVersionRootExplicitPathOverridesAutomaticAmbiguity(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	supported := writeStoreGeneration(t, root, "V10", true)
	writeStoreGeneration(t, root, "V11", true)

	got, err := selectVersionRoot(Config{MailRoot: root, MailStorePath: supported})
	if err != nil {
		t.Fatalf("selectVersionRoot() error = %v", err)
	}
	if got != supported {
		t.Fatalf("selectVersionRoot() = %q, want %q", got, supported)
	}

	_, err = selectVersionRoot(Config{MailRoot: root, MailStorePath: filepath.Join(root, "V11")})
	if errorCodeForTest(err) != "unsupported_mail_store_schema" {
		t.Fatalf("selectVersionRoot() error = %v, want unsupported_mail_store_schema", err)
	}
}

func TestDiscoverVersionRootClassifiesIncompleteAndUnsafeCandidates(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	incomplete := writeStoreGeneration(t, root, "V10", false)
	_, err := discoverVersionRoot(root)
	if errorCodeForTest(err) != "mail_store_unavailable" || !strings.Contains(err.Error(), incomplete) {
		t.Fatalf("discoverVersionRoot() error = %v, want unavailable candidate %q", err, incomplete)
	}

	root = t.TempDir()
	target := writeStoreGeneration(t, root, "outside", true)
	if err := os.Symlink(target, filepath.Join(root, "V10")); err != nil {
		t.Fatalf("Symlink() error = %v", err)
	}
	_, err = discoverVersionRoot(root)
	if errorCodeForTest(err) != "unsafe_message_source" || !strings.Contains(err.Error(), "V10") {
		t.Fatalf("discoverVersionRoot() error = %v, want unsafe V10 candidate: %v", err, err)
	}

	root = t.TempDir()
	incomplete = writeStoreGeneration(t, root, "V11", false)
	_, err = discoverVersionRoot(root)
	if errorCodeForTest(err) != "mail_store_unavailable" || !strings.Contains(err.Error(), incomplete) {
		t.Fatalf("discoverVersionRoot() error = %v, want unavailable newer candidate %q", err, incomplete)
	}

	root = t.TempDir()
	target = writeStoreGeneration(t, root, "outside", true)
	if err := os.Symlink(target, filepath.Join(root, "V11")); err != nil {
		t.Fatalf("Symlink() error = %v", err)
	}
	_, err = discoverVersionRoot(root)
	if errorCodeForTest(err) != "unsafe_message_source" || !strings.Contains(err.Error(), "V11") {
		t.Fatalf("discoverVersionRoot() error = %v, want unsafe V11 candidate: %v", err, err)
	}
}

func TestParsePersistenceInfoXML(t *testing.T) {
	t.Parallel()
	source := []byte(`<?xml version="1.0"?>
<!-- Mail may include unrelated plist keys. -->
<plist version="1.0"><dict>
<key>UnreadCounts</key><array><integer>1</integer></array>
<key>LastUsedVersionDirectoryName</key><string> V10 </string>
</dict>
</plist>`)
	got, err := parsePersistenceInfoXML(source)
	if err != nil {
		t.Fatalf("parsePersistenceInfoXML() error = %v", err)
	}
	if got != "V10" {
		t.Fatalf("parsePersistenceInfoXML() = %q, want V10", got)
	}
}

func TestParsePersistenceInfoXMLRejectsInvalidDocuments(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		source string
	}{
		{name: "missing key", source: `<plist><dict><key>Other</key><string>V10</string></dict></plist>`},
		{name: "wrong value type", source: `<plist><dict><key>LastUsedVersionDirectoryName</key><integer>10</integer></dict></plist>`},
		{name: "duplicate key", source: `<plist><dict><key>LastUsedVersionDirectoryName</key><string>V10</string><key>LastUsedVersionDirectoryName</key><string>V11</string></dict></plist>`},
		{name: "trailing root", source: `<plist><dict><key>LastUsedVersionDirectoryName</key><string>V10</string></dict></plist><plist/>`},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if _, err := parsePersistenceInfoXML([]byte(test.source)); err == nil {
				t.Fatalf("parsePersistenceInfoXML() error = nil")
			}
		})
	}
}

func TestReadPersistenceInfoFileEnforcesSizeLimit(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), persistenceInfoName)
	if err := os.WriteFile(path, []byte(strings.Repeat("x", maximumPersistenceInfoBytes+1)), 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatalf("Lstat() error = %v", err)
	}
	if _, err := readPersistenceInfoFile(path, info); err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("readPersistenceInfoFile() error = %v, want size-limit error", err)
	}
}

func writeStoreGeneration(t *testing.T, root string, name string, withIndex bool) string {
	t.Helper()
	path := filepath.Join(root, name)
	mailData := filepath.Join(path, "MailData")
	if err := os.MkdirAll(mailData, 0o700); err != nil {
		t.Fatalf("MkdirAll() error = %v", err)
	}
	if withIndex {
		if err := os.WriteFile(filepath.Join(mailData, envelopeIndexName), []byte("database"), 0o600); err != nil {
			t.Fatalf("WriteFile() error = %v", err)
		}
	}
	return path
}

func writePersistenceInfo(t *testing.T, root string, active string) {
	t.Helper()
	source := `<plist version="1.0"><dict><key>LastUsedVersionDirectoryName</key><string>` + active + `</string></dict></plist>`
	if err := os.WriteFile(filepath.Join(root, persistenceInfoName), []byte(source), 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
}
