package cli

import (
	"context"
	"flag"
	"fmt"
	"io"
	"strings"
	"time"

	"mailcli/internal/mail"
	"mailcli/internal/mailref"
	"mailcli/internal/transport/imapclient"
)

const syncCheckIncompleteExitCode = 3

// maximumSyncSeconds caps the Linux sync --max-seconds budget.
const maximumSyncSeconds = 600

type mirrorCommandOptions struct {
	unlockFD     int
	interactive  bool
	indexOnly    bool
	rebuildIndex bool
	connections  int
	// maxSeconds lets a Linux sync start further bounded rounds until its
	// scope is complete or the budget is spent; 0 runs one round.
	maxSeconds int
	// checkMailbox and checkCursor narrow a Linux sync --check to one
	// mailbox and continue its bounded UID comparison.
	checkMailbox string
	checkCursor  string
}

func mirrorUnlockFlag(flags *flag.FlagSet) *int {
	if linuxMirrorAvailable {
		return flags.Int("unlock-fd", -1, "dedicated service vault identity descriptor for the selected account")
	}
	unlock := -1
	return &unlock
}

func runMessageMark(
	ctx context.Context,
	service *mail.Service,
	args []string,
	stdout io.Writer,
	stderr io.Writer,
) int {
	flags := newFlagSet("messages mark", stderr)
	ref := flags.String("ref", "", "message ref")
	request := mail.MarkMessageRequest{}
	addOptionalBoolFlag(flags, "read", "read status", &request.Read)
	addOptionalBoolFlag(flags, "flagged", "flagged status", &request.Flagged)
	addOptionalBoolFlag(flags, "junk", "junk status", &request.Junk)
	allowDraft := flags.Bool("allow-draft", false, "allow mutation when the source message is a draft")
	jsonOutput := flags.Bool("json", false, "emit JSON")
	ctx, code := parseReadFlags(ctx, flags, args, jsonOutput, stdout, stderr)
	if code >= 0 {
		return code
	}
	request.Ref = *ref
	request.AllowDraftMutation = *allowDraft
	operationCtx, cancel := context.WithTimeout(ctx, readTimeout)
	defer cancel()
	message, err := service.MarkMessage(operationCtx, request)
	if err != nil {
		data := responseData{}
		if message.ServerTruth != nil {
			data.MessageState = &message
		}
		return failCommandWithData("messages.mark", *jsonOutput, data, err, stdout, stderr)
	}
	if *jsonOutput {
		return writeSuccess(stdout, "messages.mark", responseData{MessageState: &message})
	}
	writeFormat(stdout, "%s\tread=%t\tflagged=%t\tjunk=%t%s\n", message.Ref, message.Read, message.Flagged, message.Junk, mutationEvidenceSuffix(message.ServerTruth))
	return 0
}

func runMessageState(
	ctx context.Context,
	service *mail.Service,
	args []string,
	stdout io.Writer,
	stderr io.Writer,
) int {
	flags := newFlagSet("messages state", stderr)
	ref := flags.String("ref", "", "message ref")
	jsonOutput := flags.Bool("json", false, "emit JSON")
	ctx, code := parseReadFlags(ctx, flags, args, jsonOutput, stdout, stderr)
	if code >= 0 {
		return code
	}
	operationCtx, cancel := context.WithTimeout(ctx, readTimeout)
	defer cancel()
	state, err := service.MessageState(operationCtx, *ref)
	if err != nil {
		return failCommand("messages.state", *jsonOutput, err, stdout, stderr)
	}
	if *jsonOutput {
		return writeSuccess(stdout, "messages.state", responseData{State: &state})
	}
	writeFormat(stdout, "%s\tserver=%s\tflags=%s\tagree=%t\n",
		state.Ref, state.ServerState, strings.Join(state.ServerFlags, ","), state.FlagsAgree)
	writeFormat(stdout, "local\tread=%t\tflagged=%t\tjunk=%t\tdeleted=%t\n",
		state.LocalIndexFlags.Read, state.LocalIndexFlags.Flagged,
		state.LocalIndexFlags.Junk, state.LocalIndexFlags.Deleted)
	writeFormat(stdout, "%s\n", state.StalenessNote)
	return 0
}

func runMailboxEffect(ctx context.Context, service *mail.Service, args []string, stdout, stderr io.Writer) int {
	const command = "messages.effect"
	flags := newFlagSet("messages effect", stderr)
	account := flags.String("account", "", "account ref")
	operation := flags.String("operation-id", "", "mailbox effect journal operation ID")
	observe := flags.Bool("observe", false, "observe the exact effect and settle its verified local projection")
	jsonOutput := flags.Bool("json", false, "emit JSON")
	ctx, code := parseReadFlags(ctx, flags, args, jsonOutput, stdout, stderr)
	if code >= 0 {
		return code
	}
	operationCtx, cancel := context.WithTimeout(ctx, readTimeout)
	defer cancel()
	effect, err := service.MailboxEffect(operationCtx, mail.MailboxEffectRequest{
		AccountRef: *account, OperationID: *operation, Observe: *observe,
	})
	data := responseData{}
	if effect.OperationID != "" {
		data.MailboxEffect = &effect
	}
	if err != nil {
		return failCommandWithData(command, *jsonOutput, data, err, stdout, stderr)
	}
	if *jsonOutput {
		return writeSuccess(stdout, command, data)
	}
	writeFormat(stdout, "%s\t%s\t%s\t%s\n", effect.OperationID, effect.Phase, effect.Certainty, effect.Observation)
	if effect.SourceRef != "" {
		writeFormat(stdout, "source_ref\t%s\n", effect.SourceRef)
	}
	if effect.TargetRef != "" {
		writeFormat(stdout, "target_ref\t%s\n", effect.TargetRef)
	}
	return 0
}

func runMessageTransfer(
	ctx context.Context,
	service *mail.Service,
	copyMessage bool,
	args []string,
	stdout io.Writer,
	stderr io.Writer,
) int {
	command := "messages.move"
	if copyMessage {
		command = "messages.copy"
	}
	flags := newFlagSet(strings.ReplaceAll(command, ".", " "), stderr)
	ref := flags.String("ref", "", "message ref")
	mailboxRef := flags.String("mailbox", "", "destination mailbox ref")
	// Copy never alters the source draft, so the draft-mutation guard (and its flag)
	// applies to move only.
	var allowDraft *bool
	if !copyMessage {
		allowDraft = flags.Bool("allow-draft", false, "allow moving a source message that is a draft")
	}
	jsonOutput := flags.Bool("json", false, "emit JSON")
	ctx, code := parseReadFlags(ctx, flags, args, jsonOutput, stdout, stderr)
	if code >= 0 {
		return code
	}
	request := mail.TransferMessageRequest{
		Ref: *ref, DestinationMailbox: *mailboxRef, Copy: copyMessage,
	}
	if allowDraft != nil {
		request.AllowDraftMutation = *allowDraft
	}
	operationCtx, cancel := context.WithTimeout(ctx, readTimeout)
	defer cancel()
	message, err := service.TransferMessage(operationCtx, request)
	if err != nil {
		data := responseData{}
		if message.ServerTruth != nil {
			data.MessageState = &message
		}
		return failCommandWithData(command, *jsonOutput, data, err, stdout, stderr)
	}
	if *jsonOutput {
		return writeSuccess(stdout, command, responseData{MessageState: &message})
	}
	writeFormat(stdout, "%s\t%s%s\n", message.Ref, message.MailboxRef, mutationEvidenceSuffix(message.ServerTruth))
	return 0
}

func runMessageDelete(
	ctx context.Context,
	service *mail.Service,
	args []string,
	stdout io.Writer,
	stderr io.Writer,
) int {
	flags := newFlagSet("messages delete", stderr)
	ref := flags.String("ref", "", "message ref")
	confirm := flags.Bool("confirm", false, "confirm the deletion")
	allowDraft := flags.Bool("allow-draft", false, "allow deleting a source message that is a draft")
	jsonOutput := flags.Bool("json", false, "emit JSON")
	ctx, code := parseReadFlags(ctx, flags, args, jsonOutput, stdout, stderr)
	if code >= 0 {
		return code
	}
	if !*confirm {
		return failCommand("messages.delete", *jsonOutput, confirmationRequired("message delete"), stdout, stderr)
	}
	operationCtx, cancel := context.WithTimeout(ctx, readTimeout)
	defer cancel()
	result, err := service.DeleteMessage(operationCtx, mail.DeleteMessageRequest{
		Ref: *ref, AllowDraftMutation: *allowDraft,
	})
	if err != nil {
		data := responseData{}
		if result.ServerTruth != nil {
			data.DeleteResult = &result
		}
		return failCommandWithData("messages.delete", *jsonOutput, data, err, stdout, stderr)
	}
	if *jsonOutput {
		return writeSuccess(stdout, "messages.delete", responseData{DeleteResult: &result})
	}
	writeFormat(stdout, "deleted\t%s%s\n", result.MessageRef, mutationEvidenceSuffix(result.ServerTruth))
	return 0
}

func mutationEvidenceSuffix(evidence *mail.ServerMutationEvidence) string {
	if evidence == nil || evidence.DuplicateMatches <= 1 {
		return ""
	}
	return fmt.Sprintf("\tduplicate_matches=%d", evidence.DuplicateMatches)
}

func writeLinuxSyncAccount(out io.Writer, account mail.LinuxSyncAccountReport) {
	if account.IndexedDocuments != nil {
		writeFormat(out, "%s\tindexed_documents=%d", account.AccountRef, *account.IndexedDocuments)
	} else {
		writeFormat(out, "%s\t%d/%d mailboxes observed", account.AccountRef, account.ObservedMailboxes, account.SelectedMailboxes)
	}
	if account.Gap != "" {
		writeFormat(out, "\t%s", account.Gap)
	}
	if account.FailureCode != "" {
		writeFormat(out, "\t%s", account.FailureCode)
	}
	writeLine(out)
	if account.Collection != nil {
		writeFormat(out, "%s\tsource collection %s: %s\n", account.AccountRef, account.Collection.State, account.Collection.Reason)
	}
}

func runSync(ctx context.Context, service *mail.Service, args []string, stdout io.Writer, stderr io.Writer) int {
	flags := newFlagSet("sync", stderr)
	accountRef := flags.String("account", "", "account ref; omit to check all mail")
	checkOnly := flags.Bool("check", false, platformSyncCheckHelp)
	requireComplete := flags.Bool("require-complete", false, "return exit 3 when an IMAP check has incomplete coverage")
	jsonOutput := flags.Bool("json", false, "emit JSON")
	unlock := mirrorUnlockFlag(flags)
	var indexOnly, rebuildIndex, watch bool
	var connections, maxSeconds int
	var checkMailbox, checkCursor string
	if linuxMirrorAvailable {
		flags.IntVar(&maxSeconds, "max-seconds", 0, "continue bounded sync rounds for up to N seconds (1-600)")
		flags.StringVar(&checkMailbox, "mailbox", "", "mailbox ref, role, or exact path to check alone; requires --check")
		flags.StringVar(&checkCursor, "cursor", "", "resume_cursor of an earlier --check of the same --mailbox")
		flags.BoolVar(&indexOnly, "index-only", false, "refresh the search index using only retained local sources")
		flags.BoolVar(&rebuildIndex, "rebuild-index", false, "reset the derived search index and start a local rebuild; requires --index-only")
		flags.BoolVar(&watch, "watch", false, "run foreground synchronization until stopped")
		flags.IntVar(&connections, "imap-connections", imapclient.DefaultMaxConnectionsPerAccount, "IMAP connection limit per account for this invocation (1-8)")
	}
	if code := parseFlags(flags, args, stdout, stderr); code >= 0 {
		return code
	}
	if *requireComplete && !*checkOnly {
		return failCommand(
			"sync", *jsonOutput,
			&commandError{code: "invalid_argument", message: "--require-complete requires --check"},
			stdout, stderr,
		)
	}
	if (indexOnly && (*checkOnly || *unlock != -1)) || (rebuildIndex && (!indexOnly || *accountRef != "")) {
		return failCommand("sync", *jsonOutput, &commandError{code: "invalid_argument",
			message: "--index-only excludes --check and --unlock-fd; --rebuild-index requires --index-only and all accounts"}, stdout, stderr)
	}
	if linuxMirrorAvailable && (connections < 1 || connections > imapclient.MaximumConnectionsPerAccount) {
		return failCommand("sync", *jsonOutput, &mail.ValidationError{Message: "--imap-connections must be between 1 and 8", Flag: "--imap-connections"}, stdout, stderr)
	}
	if watch && (*checkOnly || indexOnly) {
		return failCommand("sync", *jsonOutput, &mail.ValidationError{Message: "--watch excludes --check and --index-only"}, stdout, stderr)
	}
	if (checkMailbox != "" && !*checkOnly) || (checkCursor != "" && checkMailbox == "") {
		return failCommand("sync", *jsonOutput, &commandError{code: "invalid_argument",
			message: "--mailbox requires --check; --cursor requires --mailbox"}, stdout, stderr)
	}
	maxSecondsSet := false
	flags.Visit(func(option *flag.Flag) { maxSecondsSet = maxSecondsSet || option.Name == "max-seconds" })
	if maxSecondsSet && (maxSeconds < 1 || maxSeconds > maximumSyncSeconds || *checkOnly || indexOnly || watch) {
		return failCommand("sync", *jsonOutput, &commandError{code: "invalid_argument",
			message: "--max-seconds must be between 1 and 600 and excludes --check, --index-only and --watch"}, stdout, stderr)
	}
	options := mirrorCommandOptions{unlockFD: *unlock, interactive: !*jsonOutput, indexOnly: indexOnly, rebuildIndex: rebuildIndex,
		connections: connections, maxSeconds: maxSeconds, checkMailbox: checkMailbox, checkCursor: checkCursor}
	if watch {
		if buffered, ok := stderr.(*commandDiagnosticBuffer); ok {
			stderr = buffered.processOutput
		}
		result, err := platformSyncWatch(ctx, *accountRef, options, stderr)
		if err != nil {
			return failCommandWithData("sync", *jsonOutput, responseData{SyncResult: &result}, err, stdout, stderr)
		}
		if *jsonOutput {
			return writeSuccess(stdout, "sync", responseData{SyncResult: &result})
		}
		for _, account := range result.Watch {
			ref, err := mailref.EncodeAccount(account.AccountID)
			if err != nil {
				return failCommand("sync", false, err, stdout, stderr)
			}
			writeFormat(stdout, "%s\t%s\tpasses=%d\n", ref, account.State, account.CompletedPasses)
		}
		return 0
	}
	timeout := 30 * time.Second
	if linuxMirrorAvailable && !*checkOnly {
		// A round starts only within the budget and ends within the
		// two-minute bound of a single sync.
		timeout = 2*time.Minute + time.Duration(maxSeconds)*time.Second
	}
	operationCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if *checkOnly {
		checkResult, err := platformSyncCheck(operationCtx, service, *accountRef, options)
		if err != nil {
			if linuxMirrorAvailable && (len(checkResult.Failures) != 0 || len(checkResult.Mailboxes) != 0) {
				if !*jsonOutput {
					for _, failure := range checkResult.Failures {
						writeFormat(stderr, "%s\t%s\t%s\n", failure.Account, failure.Mailbox, failure.Code)
					}
				}
				return failCommandWithData("sync", *jsonOutput, responseData{SyncCheck: &checkResult}, err, stdout, stderr)
			}
			return failCommand("sync", *jsonOutput, err, stdout, stderr)
		}
		exitCode := 0
		if *requireComplete && !checkResult.Complete {
			exitCode = syncCheckIncompleteExitCode
		}
		if *jsonOutput {
			if code := writeSuccess(stdout, "sync", responseData{SyncCheck: &checkResult}); code != 0 {
				return code
			}
			return exitCode
		}
		writeFormat(stdout, "complete\t%t\n", checkResult.Complete)
		writeFormat(stdout, "counts_match\t%t\tmismatched_mailboxes\t%d\n", checkResult.CountsMatch, checkResult.MismatchedMailboxes)
		writeLine(stdout, "account\tmailbox\tstate\tlocal\tserver\tdelta\tunseen\tserver_name")
		for _, mbx := range checkResult.Mailboxes {
			writeFormat(stdout, "%s\t%s\t%s\t%d\t%d\t%+d\t%d\t%s\n",
				mbx.AccountRef, mbx.Name, mbx.State, mbx.LocalMessages, mbx.ServerMessages,
				mbx.Delta, mbx.Unseen, mbx.ServerName)
			if mbx.IdentityMatches != nil {
				writeFormat(stdout, "uid_identity\t%s\t%t\n", mbx.Name, *mbx.IdentityMatches)
			}
			if mbx.Linux != nil && mbx.Linux.ResumeCursor != "" {
				writeFormat(stdout, "resume_cursor\t%s\t%s\t%s\n", mbx.Name, mbx.MailboxRef, mbx.Linux.ResumeCursor)
			}
		}
		if len(checkResult.Skipped) > 0 {
			writeLine(stdout, "skipped")
			writeLine(stdout, "account\tmailbox\treason")
			for _, skip := range checkResult.Skipped {
				writeFormat(stdout, "%s\t%s\t%s\n", skip.Account, skip.Mailbox, skip.Reason)
			}
		}
		if len(checkResult.Failures) > 0 {
			writeLine(stdout, "failures")
			writeLine(stdout, "account\tmailbox\tcode\tmessage")
			for _, failure := range checkResult.Failures {
				writeFormat(stdout, "%s\t%s\t%s\t%s\n",
					failure.Account, failure.Mailbox, failure.Code, failure.Message)
			}
		}
		return exitCode
	}

	result, err := platformSync(operationCtx, service, *accountRef, options)
	if err != nil {
		if len(result.Linux) != 0 {
			if !*jsonOutput {
				for _, account := range result.Linux {
					writeLinuxSyncAccount(stderr, account)
				}
			}
			return failCommandWithData("sync", *jsonOutput, responseData{SyncResult: &result}, err, stdout, stderr)
		}
		return failCommand("sync", *jsonOutput, err, stdout, stderr)
	}
	if *jsonOutput {
		return writeSuccess(stdout, "sync", responseData{SyncResult: &result})
	}
	if linuxMirrorAvailable {
		for _, account := range result.Linux {
			writeLinuxSyncAccount(stdout, account)
			for _, mailbox := range account.Mailboxes {
				writeFormat(stdout, "%s\theaders=%d\traw=%d\tindexed=%d\t%s\n",
					mailbox.ServerName, mailbox.HeaderCount, mailbox.RawComplete, mailbox.Indexed, mailbox.Gap)
			}
		}
		if result.Complete != nil {
			writeFormat(stdout, "complete\t%t\n", *result.Complete)
		}
		return 0
	}
	writeLine(stdout, "mail synchronization triggered")
	return 0
}
