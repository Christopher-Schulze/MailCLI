//go:build darwin && mailcli_compose_test

package compose

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// These tests drive the real Go side of the native bridge through the test
// switch, which forces each native outcome without AppKit UI.
func TestBridgeProtocolForcedOutcomes(t *testing.T) {
	for _, test := range []struct {
		name           string
		outcome        string
		cancelBefore   bool
		cancelDuring   bool
		wantErr        string
		wantCode       string
		wantMessage    string
		wantDispatched bool
	}{
		{name: "no native result", outcome: "no_result", wantErr: "compose handoff returned no result"},
		{name: "confirmed native failure", outcome: "failed", wantCode: "handoff_failed", wantMessage: "forced native failure", wantDispatched: true},
		{name: "canceled before dispatch", outcome: "failed", cancelBefore: true, wantCode: "handoff_canceled_before_dispatch",
			wantMessage: "no external compose was initiated"},
		{name: "canceled during the native wait", outcome: "await_cancellation", cancelDuring: true, wantCode: "handoff_outcome_unknown",
			wantMessage: "cancellation interrupted the native wait", wantDispatched: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv("MAILCLI_COMPOSE_TEST_OUTCOME", test.outcome)
			cancel := make(chan struct{})
			if test.cancelBefore {
				close(cancel)
			}
			if test.cancelDuring {
				timer := time.AfterFunc(50*time.Millisecond, func() { close(cancel) })
				defer timer.Stop()
			}
			raw, err := nativeComposeEmail(`{"recipients":[]}`, cancel)
			if test.wantErr != "" {
				if err == nil || err.Error() != test.wantErr || raw != "" {
					t.Fatalf("nativeComposeEmail = %q, %v; want error %q", raw, err, test.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			var response nativeResponse
			if err := json.Unmarshal([]byte(raw), &response); err != nil {
				t.Fatalf("native result %q: %v", raw, err)
			}
			if response.OK || response.Code != test.wantCode || response.Dispatched != test.wantDispatched ||
				!strings.Contains(response.Message, test.wantMessage) {
				t.Fatalf("native result = %+v; want code %s, dispatched %v, message containing %q",
					response, test.wantCode, test.wantDispatched, test.wantMessage)
			}
		})
	}
}

// The tagged build carries the switch; TestProductionBridgeHasNoTestSwitch
// proves the untagged build does not.
func TestBridgeProtocolBuildCarriesTestSwitch(t *testing.T) {
	if !bridgeTestSwitchLinked(t) {
		t.Fatal("tagged test binary lacks the native compose test switch")
	}
}
