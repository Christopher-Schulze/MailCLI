//go:build darwin

package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"mailcli/internal/mail"
)

func TestFreshHomeExplainsSetupWithoutCreatingState(t *testing.T) {
	for _, test := range []struct {
		name      string
		emptyRoot bool
		args      []string
	}{
		{name: "Mail never opened", args: []string{"doctor"}},
		{name: "Mail root without a generation", emptyRoot: true, args: []string{"doctor"}},
		{name: "account discovery", args: []string{"accounts", "list"}},
		{name: "mailbox discovery", args: []string{"mailboxes", "list"}},
		{name: "inbox listing", args: []string{"messages", "list"}},
		{name: "metadata filtering", args: []string{"messages", "filter", "--read", "false"}},
		{name: "body search", args: []string{"messages", "search", "--query", "invoice"}},
		{name: "server discovery", args: []string{"messages", "new"}},
		{name: "sync observation", args: []string{"sync", "--check"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			if test.emptyRoot {
				if err := os.MkdirAll(filepath.Join(home, "Library", "Mail"), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			var before []string
			if err := filepath.WalkDir(home, func(path string, _ os.DirEntry, err error) error {
				before = append(before, path)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			args := append([]string{"mailcli"}, test.args...)
			stdout, stderr, code := runWithArgsAndStderrUsing(t, append(args, "--json"), run)
			var result struct {
				OK    bool `json:"ok"`
				Error struct {
					Code     string                 `json:"code"`
					Guidance mail.OperationGuidance `json:"guidance"`
				} `json:"error"`
				Next struct {
					Do, Why string
				} `json:"next"`
			}
			if err := json.Unmarshal([]byte(stdout), &result); err != nil {
				t.Fatalf("invalid envelope: %v, stdout=%s", err, stdout)
			}
			if code != 1 || stderr != "" || result.OK || result.Error.Code != "mail_store_not_initialized" || result.Next.Do != "ask_user" {
				t.Fatalf("first-use result exit=%d stdout=%s stderr=%s", code, stdout, stderr)
			}
			if result.Error.Guidance.EffectCertainty != mail.EffectNone || result.Error.Guidance.ReplayAllowed || !strings.Contains(result.Next.Why, "Mail.app") || !strings.Contains(result.Next.Why, "doctor --json") {
				t.Fatalf("unsafe or unhelpful first-use guidance: %s", stdout)
			}
			var after []string
			if err := filepath.WalkDir(home, func(path string, _ os.DirEntry, err error) error {
				after = append(after, path)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			if strings.Join(before, "\n") != strings.Join(after, "\n") {
				t.Fatalf("command created first-use state: before=%v after=%v", before, after)
			}
		})
	}
}

func TestRunStoreCommandReportsMissingStore(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	if err := os.MkdirAll(filepath.Join(home, "Library", "Mail"), 0o700); err != nil {
		t.Fatalf("create isolated Mail root: %v", err)
	}
	_, stderr, code := runWithArgsAndStderrUsing(
		t,
		[]string{"mailcli", "accounts", "list", "--human"},
		func() int { return runWithFallbackFactory(nil) },
	)
	if code == 0 {
		t.Fatal("run() = 0, want missing-store failure")
	}
	if !strings.Contains(stderr, "Mail Envelope Index") {
		t.Fatalf("stderr = %q, want local Mail store diagnostic", stderr)
	}
}

func TestRunWithFactoriesPreservesServiceJSONEvidenceOnCleanupFailure(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	// An incomplete generation is unavailable, not a first-use home.
	if err := os.MkdirAll(filepath.Join(home, "Library", "Mail", "V10", "MailData"), 0o700); err != nil {
		t.Fatalf("create isolated Mail root: %v", err)
	}
	closeErr := errors.New("transport close failed")
	transport := &invocationTransport{closeResource: func() error { return closeErr }}
	stdout, stderr, code := runWithArgsAndStderrUsing(t, []string{"mailcli", "doctor", "--json"}, func() int {
		return runWithFactories(nil, func() *invocationTransport { return transport })
	})
	if code != 1 || stderr != "" {
		t.Fatalf("run() = %d, stderr = %q, want exit 1 and no non-JSON diagnostics", code, stderr)
	}
	var response struct {
		OK   bool `json:"ok"`
		Data struct {
			Checks       []struct{} `json:"checks"`
			Finalization *struct {
				State string `json:"state"`
			} `json:"finalization"`
		} `json:"data"`
		Error *struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal([]byte(stdout), &response); err != nil {
		t.Fatalf("decode JSON response: %v; stdout = %q", err, stdout)
	}
	if response.OK || len(response.Data.Checks) == 0 || response.Data.Finalization == nil ||
		response.Data.Finalization.State != "failed" || response.Error == nil ||
		response.Error.Code != "mail_store_unavailable" {
		t.Fatalf("service finalization response = %+v; stdout = %q", response, stdout)
	}
}

func TestRunWithFactoriesClosesTransportAfterStoreInitializationFailure(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	if err := os.MkdirAll(filepath.Join(home, "Library", "Mail"), 0o700); err != nil {
		t.Fatalf("create isolated Mail root: %v", err)
	}

	closeErr := errors.New("transport close failed")
	var factoryCalls atomic.Int32
	var closeCalls atomic.Int32
	transport := &invocationTransport{
		closeResource: func() error {
			closeCalls.Add(1)
			return closeErr
		},
	}
	_, stderr, code := runWithArgsAndStderrUsing(t, []string{"mailcli", "accounts", "list", "--human"}, func() int {
		return runWithFactories(nil, func() *invocationTransport {
			factoryCalls.Add(1)
			return transport
		})
	})
	if code == 0 {
		t.Fatalf("run() = 0, want store initialization failure; stderr = %q", stderr)
	}
	if got := factoryCalls.Load(); got != 1 {
		t.Fatalf("transport factory calls = %d, want 1", got)
	}
	if got := closeCalls.Load(); got != 1 {
		t.Fatalf("transport close calls = %d, want 1", got)
	}
	if !strings.Contains(stderr, "Mail Envelope Index") {
		t.Fatalf("stderr = %q, want local Mail store diagnostic", stderr)
	}
	if !strings.Contains(stderr, "close Mail resources: transport close failed") {
		t.Fatalf("stderr = %q, want cleanup diagnostic", stderr)
	}
}
