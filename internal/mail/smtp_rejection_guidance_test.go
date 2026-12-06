package mail

import (
	"net/textproto"
	"testing"

	"mailcli/internal/transport"
)

// The reply class of a final SMTP rejection decides its retryability; the
// message text, which a server or a later rewording controls, never does.
func TestSMTPFinalRejectionRetryabilityFollowsTheReplyClass(t *testing.T) {
	for _, test := range []struct {
		name    string
		reply   int
		message string
		safe    bool
	}{
		{name: "4xx with permanent wording", reply: 451, message: "permanent final rejection", safe: true},
		{name: "4xx with arbitrary text", reply: 452, message: "mailbox full", safe: true},
		{name: "5xx with transient wording", reply: 550, message: "transient final rejection", safe: false},
		{name: "5xx with arbitrary text", reply: 554, message: "policy", safe: false},
	} {
		t.Run(test.name, func(t *testing.T) {
			err := &transport.TransportError{
				Code: transport.CodeSMTPRejected, Message: test.message,
				Err: &transport.SMTPReplyError{ReplyCode: test.reply, Final: true, Err: &textproto.Error{Code: test.reply, Msg: test.message}},
			}
			guidance := GuidanceForError("drafts.send", err)
			if guidance.EffectCertainty != EffectNone || guidance.Phase != OperationPhaseSubmission {
				t.Fatalf("guidance = %+v, want submission phase without effect", guidance)
			}
			if test.safe && (guidance.Retryability != RetrySafe || !guidance.ReplayAllowed || guidance.Recovery.Action != RecoveryRetry) {
				t.Fatalf("guidance = %+v, want a safe retry", guidance)
			}
			if !test.safe && (guidance.Retryability != RetryUserInputRequired || guidance.ReplayAllowed || guidance.Recovery.Action != RecoveryCorrect) {
				t.Fatalf("guidance = %+v, want a correction", guidance)
			}
		})
	}
}
