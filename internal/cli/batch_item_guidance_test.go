package cli

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"path/filepath"
	"reflect"
	"slices"
	"testing"

	"mailcli/internal/mail"
	"mailcli/internal/mailref"
	"mailcli/internal/transport"
)

// checkBatchItemGuidance compares every guidance field of a failed item with
// its single command. A step only the user can take moves from the single
// command's next action into the instruction of the item.
func checkBatchItemGuidance(t *testing.T, item *mail.BatchItemError, single mail.OperationGuidance, next nextAction) {
	t.Helper()
	if item == nil || item.Guidance == nil {
		t.Fatalf("item error = %+v, want guidance", item)
	}
	want := single
	if want.Recovery.Instruction == "" && next.Do == "ask_user" {
		want.Recovery.Instruction = next.Why
	}
	if !reflect.DeepEqual(*item.Guidance, want) {
		t.Errorf("item guidance = %+v, single command = %+v", *item.Guidance, want)
	}
	if item.Retryable != item.Guidance.ReplayAllowed {
		t.Errorf("retryable = %t, replay_allowed = %t", item.Retryable, item.Guidance.ReplayAllowed)
	}
}

func TestBatchItemGuidanceMatchesItsSingleCommandForEveryCatalogCode(t *testing.T) {
	for _, platform := range []platformContract{
		{operatingSystem: "darwin", architecture: "arm64"},
		{operatingSystem: "linux", architecture: "arm64", mirror: true},
	} {
		for operation, command := range batchCommands {
			checked := 0
			for _, entry := range platform.buildErrorCatalog() {
				if !slices.Contains(entry.Commands, command) {
					continue
				}
				checked++
				t.Run(platform.operatingSystem+"/"+operation+"/"+entry.Code, func(t *testing.T) {
					cause := &mail.OperationError{Code: entry.Code, Message: "failure"}
					item := platform.batchItemError(operation, mail.BatchItemResult{
						State: mail.BatchItemFailed, Error: &mail.BatchItemError{Code: entry.Code, Message: "failure", Cause: cause},
					})
					single := platform.newErrorData(command, responseData{}, cause)
					checkBatchItemGuidance(t, item, *single.Guidance, *platform.failureNextAction(single, nil))
				})
			}
			if checked == 0 {
				t.Errorf("%s has no catalog codes for %s", platform.operatingSystem, command)
			}
		}
	}
}

func TestBatchItemGuidanceKeepsUncertainAndUnstartedItems(t *testing.T) {
	guidance := mail.OperationGuidance{EffectCertainty: mail.EffectUnknown, Retryability: mail.RetryObserveRequired}
	for name, item := range map[string]mail.BatchItemResult{
		"uncertain": {State: mail.BatchItemUncertain, Error: &mail.BatchItemError{Code: "operation_canceled", Guidance: &guidance, Cause: context.Canceled}},
		"unstarted": {State: mail.BatchItemSkipped, Error: &mail.BatchItemError{Code: "batch_canceled", Guidance: &guidance, Retryable: true}},
		"completed": {State: mail.BatchItemCompleted},
	} {
		if got := nativePlatformContract().batchItemError(mail.BatchOperationMove, item); got != item.Error {
			t.Errorf("%s item error changed to %+v", name, got)
		}
	}
}

// failingOperationGateway fails every operation a batch can run.
type failingOperationGateway struct {
	testGateway
	failure error
}

func (g failingOperationGateway) GetMessage(context.Context, string) (mail.Message, error) {
	return mail.Message{}, g.failure
}

func (g failingOperationGateway) SaveAttachmentTo(context.Context, string, string, string) error {
	return g.failure
}

func (g failingOperationGateway) MarkMessage(context.Context, mail.MarkMessageRequest) (mail.MessageSummary, error) {
	return mail.MessageSummary{}, g.failure
}

func (g failingOperationGateway) TransferMessage(context.Context, mail.TransferMessageRequest) (mail.MessageSummary, error) {
	return mail.MessageSummary{}, g.failure
}

func (g failingOperationGateway) DeleteMessage(context.Context, mail.DeleteMessageRequest) (mail.DeleteResult, error) {
	return mail.DeleteResult{}, g.failure
}

// TestBatchItemMatchesSingleCommandOutput runs each operation once alone and
// once as a batch item against the same real failure.
func TestBatchItemMatchesSingleCommandOutput(t *testing.T) {
	ref := batchCommandMessageRef(t)
	archive, err := mailref.EncodeMailbox("account", []string{"Archive"})
	if err != nil {
		t.Fatal(err)
	}
	notStarted := func(command string, cause error) error {
		return &transport.MutationOutcomeError{
			Code: transport.CodeIMAPMutationFailed, Message: "mutation interrupted", Err: cause,
			Evidence: transport.MutationEvidence{Command: command, Outcome: transport.MutationOutcomeNotStarted},
		}
	}
	for _, operation := range []struct {
		name, wire string
		args       []string
		item       mail.BatchItem
	}{
		{mail.BatchOperationRead, "", []string{"messages", "get", ref}, mail.BatchItem{}},
		{mail.BatchOperationAttachmentSave, "", []string{"attachments", "save", ref, "--attachment", "1", "--output"}, mail.BatchItem{AttachmentID: "1"}},
		{mail.BatchOperationMark, "STORE", []string{"messages", "mark", ref, "--read", "true"}, mail.BatchItem{Read: new(true)}},
		{mail.BatchOperationMove, "MOVE", []string{"messages", "move", ref, "--mailbox", archive}, mail.BatchItem{Mailbox: archive}},
		{mail.BatchOperationCopy, "COPY", []string{"messages", "copy", ref, "--mailbox", archive}, mail.BatchItem{Mailbox: archive}},
		{mail.BatchOperationDelete, "MOVE", []string{"messages", "delete", ref, "--confirm"}, mail.BatchItem{}},
	} {
		causes := map[string]error{
			"missing permission":  &mail.OperationError{Code: "mail_store_unavailable", Message: "access denied", Err: fs.ErrPermission},
			"MailCLI too old":     &mail.OperationError{Code: "mail_store_version_unsupported", Message: "newer store"},
			"several stores":      &mail.OperationError{Code: "ambiguous_mail_store_generation", Message: "two generations"},
			"damaged store":       &mail.OperationError{Code: "unsupported_mail_store_schema", Message: "Envelope Index is damaged"},
			"refused write":       &mail.OperationError{Code: "safe_write_unavailable", Message: "no verified store"},
			"stale reference":     &mail.OperationError{Code: "stale_reference", Message: "ref no longer matches"},
			"invalid certificate": &transport.TransportError{Code: transport.CodeIMAPConnectFailed, Message: "connect", Err: &tls.CertificateVerificationError{Err: errors.New("unknown authority")}},
			"rejected password":   &transport.TransportError{Code: transport.CodeIMAPAuthFailed, Message: "login refused"},
			"busy account":        &transport.TransportError{Code: transport.CodeIMAPAccountBusy, Message: "account lock is held"},
			"lost connection":     &transport.TransportError{Code: transport.CodeIMAPConnectFailed, Message: "connect", Err: io.ErrUnexpectedEOF},
			"unclassified":        errors.New("unclassified failure"),
			"canceled":            context.Canceled,
			"time limit":          context.DeadlineExceeded,
		}
		if operation.wire != "" {
			causes["canceled before start"] = notStarted(operation.wire, context.Canceled)
			causes["time limit before start"] = notStarted(operation.wire, context.DeadlineExceeded)
		}
		for name, cause := range causes {
			t.Run(operation.name+"/"+name, func(t *testing.T) {
				service := mail.NewService(failingOperationGateway{failure: cause})
				run := func(args ...string) envelope {
					t.Helper()
					var stdout, stderr bytes.Buffer
					if code := Run(context.Background(), service, append(args, "--json"), &stdout, &stderr); code == 0 || stderr.Len() != 0 {
						t.Fatalf("exit = %d, stdout = %s, stderr = %s", code, &stdout, &stderr)
					}
					var response envelope
					if err := json.Unmarshal(stdout.Bytes(), &response); err != nil {
						t.Fatal(err)
					}
					return response
				}
				args, item := slices.Clone(operation.args), operation.item
				item.ID, item.Ref = "item", ref
				if operation.name == mail.BatchOperationAttachmentSave {
					args = append(args, filepath.Join(t.TempDir(), "single"))
					item.OutputPath = filepath.Join(t.TempDir(), "item")
				}
				single := run(args...)
				if single.Error == nil || single.Error.Guidance == nil || single.Next == nil {
					t.Fatalf("single command = %+v", single)
				}
				batchArgs := []string{"batch", "--input", writeBatchInput(t, mail.BatchRequest{Operation: operation.name, Items: []mail.BatchItem{item}})}
				if operation.name == mail.BatchOperationDelete {
					batchArgs = append(batchArgs, "--confirm")
				}
				response := run(batchArgs...)
				if response.Data.BatchResult == nil || len(response.Data.BatchResult.Items) != 1 {
					t.Fatalf("batch = %+v", response)
				}
				result := response.Data.BatchResult.Items[0]
				if result.Error == nil || result.Error.Code != single.Error.Code {
					t.Fatalf("item error = %+v, single code = %s", result.Error, single.Error.Code)
				}
				switch result.State {
				case mail.BatchItemFailed:
					checkBatchItemGuidance(t, result.Error, *single.Error.Guidance, *single.Next)
				case mail.BatchItemUncertain:
					if single.Error.Guidance.EffectCertainty != mail.EffectUnknown ||
						result.Error.Retryable || result.Error.Guidance.ReplayAllowed || result.Error.Guidance.EffectCertainty != mail.EffectUnknown {
						t.Fatalf("uncertain item guidance = %+v, single command = %+v", result.Error.Guidance, single.Error.Guidance)
					}
				default:
					t.Fatalf("item state = %s", result.State)
				}
			})
		}
	}
}
