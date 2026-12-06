package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"mailcli/internal/mailoauth"
)

// Linux account failures name a canceled caller and an expired deadline with
// the shared context codes; effectful commands keep their uncertain effect.
func TestLinuxAccountFailureNamesCancellationAndDeadline(t *testing.T) {
	for _, test := range []struct {
		command string
		cause   error
		code    string
		do      string
	}{
		{command: "messages.list", cause: context.Canceled, code: "operation_canceled", do: "stop"},
		{command: "messages.list", cause: context.DeadlineExceeded, code: "operation_timeout", do: "retry"},
		{command: "accounts.setup", cause: fmt.Errorf("probe account: %w", context.Canceled), code: "operation_canceled", do: "check_state"},
		{command: "accounts.setup", cause: fmt.Errorf("probe account: %w", context.DeadlineExceeded), code: "operation_timeout", do: "check_state"},
		{command: "drafts.send", cause: context.Canceled, code: "operation_canceled", do: "check_state"},
		{command: "drafts.send", cause: context.DeadlineExceeded, code: "operation_timeout", do: "check_state"},
		{command: "messages.list", cause: fmt.Errorf("%w: %w", &mailoauth.Error{Code: "oauth_refresh_uncertain", Message: "refresh outcome unknown"},
			context.DeadlineExceeded), code: "oauth_refresh_uncertain"},
	} {
		t.Run(test.command+" "+test.code+" "+test.cause.Error(), func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			exit := failCommand(test.command, true, linuxAccountFailure(test.cause), &stdout, &stderr)
			var response envelope
			if err := json.Unmarshal(stdout.Bytes(), &response); err != nil || exit == 0 || response.Error == nil {
				t.Fatalf("exit %d, decode %v, stdout %s", exit, err, stdout.String())
			}
			if response.Error.Code != test.code {
				t.Fatalf("code = %q, want %q", response.Error.Code, test.code)
			}
			if test.do != "" && (response.Next == nil || response.Next.Do != test.do) {
				t.Fatalf("next = %+v, want do %q", response.Next, test.do)
			}
		})
	}
}
