package mailapp

import (
	"context"
	"encoding/json"
	"path/filepath"
	"slices"
	"strconv"
	"testing"
	"time"
)

// TestBridgeChecksCancellationImmediatelyBeforeDispatch runs the real bridge
// sync in osascript against stand-in Mail objects; it needs no Mail
// automation. The cancellation marker appears during account resolution, after
// the bridge's initial check.
func TestBridgeChecksCancellationImmediatelyBeforeDispatch(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "requested")
	testScript := bridgeScript + `
function run(_) {
    const calls = [];
    const account = {id: () => "A", enabled: () => true, name: () => "A", emailAddresses: () => []};
    const requestCancellation = () => $(` + strconv.Quote(marker) + `).writeToFileAtomicallyEncodingError(
        ` + strconv.Quote(marker) + `, true, $.NSUTF8StringEncoding, null);
    const mail = {
        accounts: () => { requestCancellation(); return [account]; },
        synchronize: () => { calls.push("synchronize"); },
        checkForNewMail: () => { calls.push("checkForNewMail"); throw new Error("Apple Event timed out"); }
    };
    const respond = request => {
        bridgeDispatched = false;
        try {
            const response = dispatch(mail, request);
            response.ok = true;
            response.dispatched = bridgeDispatched;
            return response;
        } catch (error) {
            return bridgeFailure(error);
        }
    };
    const results = [];
    bridgeCancellationPath = ` + strconv.Quote(filepath.Join(filepath.Dir(marker), "unused")) + `;
    results.push(respond({operation: "mail.sync"}));
    bridgeCancellationPath = ` + strconv.Quote(marker) + `;
    results.push(respond({operation: "mail.sync", account_id: "A"}));
    return JSON.stringify({calls: calls, results: results});
}`
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	output, _, err := (osaScriptRunner{}).Run(ctx, testScript, `{}`)
	if err != nil {
		t.Fatalf("osaScriptRunner.Run() error = %v", err)
	}
	var result struct {
		Calls   []string         `json:"calls"`
		Results []bridgeResponse `json:"results"`
	}
	if err := json.Unmarshal(output, &result); err != nil {
		t.Fatalf("decode %q: %v", output, err)
	}
	if !slices.Equal(result.Calls, []string{"checkForNewMail"}) {
		t.Fatalf("dispatched Apple Events = %v; want only checkForNewMail (synchronize must not follow a cancellation)", result.Calls)
	}
	failedAfter, stopped := result.Results[0], result.Results[1]
	if failedAfter.OK || !failedAfter.Dispatched || failedAfter.Error == nil || failedAfter.Error.Code != "mail_error" {
		t.Fatalf("failure after dispatch = %+v; want mail_error with dispatched", failedAfter)
	}
	if stopped.OK || stopped.Dispatched || stopped.Error == nil || stopped.Error.Code != bridgeCancelledBeforeDispatch {
		t.Fatalf("cancellation during resolution = %+v; want %s without dispatch", stopped, bridgeCancelledBeforeDispatch)
	}
}
