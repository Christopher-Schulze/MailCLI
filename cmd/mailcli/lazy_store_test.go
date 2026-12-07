package main

import (
	"encoding/json"
	"path/filepath"
	"testing"

	"mailcli/internal/mailstore"
)

func TestStoreCommandReportsArgumentErrorsWithoutOpeningTheStore(t *testing.T) {
	missingRoot := filepath.Join(t.TempDir(), "no-such-mail-root")
	for _, test := range []struct {
		name     string
		args     []string
		wantCode int
		wantErr  string
	}{
		{"unknown flag", []string{"messages", "list", "--no-such-flag", "--json"}, 2, "invalid_argument"},
		{"store read", []string{"messages", "list", "--mailbox", "INBOX", "--json"}, 1, "mail_store_not_initialized"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv("MAILCLI_OUTPUT", "")
			stdout, stderr, code := runWithArgsAndStderrUsing(t, append([]string{"mailcli"}, test.args...), func() int {
				return runWithConfigFactory(nil, func() *invocationTransport {
					return &invocationTransport{}
				}, func() (mailstore.Config, error) {
					return mailstore.Config{
						MailRoot:          missingRoot,
						PreferencesPath:   filepath.Join(missingRoot, "com.apple.mail.plist"),
						ActiveAccountURLs: []string{"imap://account@example.com/"},
					}, nil
				})
			})
			var response struct {
				OK    bool `json:"ok"`
				Error *struct {
					Code string `json:"code"`
				} `json:"error"`
			}
			if err := json.Unmarshal([]byte(stdout), &response); err != nil {
				t.Fatalf("decode %q: %v (stderr %q)", stdout, err, stderr)
			}
			if code != test.wantCode || response.OK || response.Error == nil || response.Error.Code != test.wantErr {
				t.Fatalf("code = %d, response = %s; want exit %d and %s", code, stdout, test.wantCode, test.wantErr)
			}
		})
	}
}
