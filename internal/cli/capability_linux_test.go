package cli

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"mailcli/internal/mail"
	"mailcli/internal/transport/imapclient"
)

func TestLinuxCapabilityPlatformPolicy(t *testing.T) {
	code, raw, response := captureCapabilitiesJSON(t, "--outputs", "--json")
	manifest := response.Data.Capabilities
	if code != 0 || !response.OK || manifest == nil {
		t.Fatalf("capability discovery failed: %s", raw)
	}
	limits := manifest.Limits
	if limits.Platform != "linux" || limits.OwnsMailIndex != linuxMirrorAvailable || limits.BackgroundProcess ||
		manifest.DraftSavePolicy != nil || limits.OutputProjection.MaximumJSONBytes != maximumJSONOutputBytes {
		t.Fatalf("discovery exposed an unsupported Linux policy: %+v", limits)
	}
	if !linuxMirrorAvailable {
		var wire struct {
			Data struct {
				Capabilities struct {
					Limits map[string]json.RawMessage `json:"limits"`
				} `json:"capabilities"`
			} `json:"data"`
		}
		if err := json.Unmarshal(raw, &wire); err != nil {
			t.Fatal(err)
		}
		actual := wire.Data.Capabilities.Limits
		if manifest.SyncCheckPolicy != nil || actual["imap_operation_contract"] != nil ||
			actual["search_pagination_consistency"] != nil || bytes.Contains(raw, []byte(`"local_coverage"`)) {
			t.Fatal("the diagnostic build advertised a mirror-dependent policy")
		}
		return
	}
	policy := manifest.SyncCheckPolicy
	if policy == nil || !policy.IncompleteIsSuccessfulResult || policy.DefaultIncompleteExitCode != 0 ||
		policy.RequireCompleteFlag != "--require-complete" || policy.RequireCompleteIncompleteExitCode != 3 {
		t.Fatalf("Linux sync policy does not match the parser and exit behavior: %+v", policy)
	}
	if limits.MaximumIMAPListMailboxes != imapclient.MaxListOperationMailboxes || len(limits.IMAPOperationContract) == 0 ||
		limits.SearchPaginationConsistency != mail.SearchConsistencyBestEffort || !limits.SearchCursorDetectsIndexDrift ||
		limits.SearchCandidateCountDefault != "observed_lower_bound" || !limits.SearchExactCountBounded ||
		!bytes.Contains(raw, []byte(`"local_coverage"`)) {
		t.Fatal("the full Linux build omitted supported protocol, search or local coverage evidence")
	}
}

func TestLinuxCapabilityRecoveryUsesLocalCommands(t *testing.T) {
	for _, scenario := range []struct {
		command, code, want string
	}{
		{"messages.list", "stale_cursor", "local listing"},
		{"messages.get", "mailbox_uidvalidity_changed", "Synchronize the changed mailbox"},
		{"messages.get", "account_disabled", "accounts setup"},
		{"attachments.save", "attachment_not_downloaded", "verified online hydration"},
	} {
		failure := newErrorData(scenario.command, responseData{}, &mail.OperationError{Code: scenario.code})
		if failure.Guidance == nil || !strings.Contains(failure.Guidance.Recovery.Instruction, scenario.want) ||
			strings.Contains(failure.Guidance.Recovery.Instruction, "Mail.app") || failure.Guidance.ReplayAllowed {
			t.Errorf("%s %s has invalid Linux recovery: %+v", scenario.command, scenario.code, failure.Guidance)
		}
	}
}
