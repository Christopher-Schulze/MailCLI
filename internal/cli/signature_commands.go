package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"

	"mailcli/internal/mail"
)

type signatureSetJSONInput struct {
	AccountRef string               `json:"account_ref"`
	From       string               `json:"from"`
	Format     mail.DraftBodyFormat `json:"format,omitempty"`
	Body       string               `json:"body"`
}

func runSignatures(ctx context.Context, service *mail.Service, args []string, stdout io.Writer, stderr io.Writer) int {
	return runCommandFamily(ctx, service, "signatures", args, stdout, stderr, nil)
}

func runSignaturesSet(ctx context.Context, service *mail.Service, args []string, stdout io.Writer, stderr io.Writer) int {
	flags := newFlagSet("signatures set", stderr)
	var inputPath, accountRef, from, formatValue, body, bodyFile trackedStringFlag
	flags.Var(&inputPath, "input", "JSON input file or - for standard input")
	flags.Var(&accountRef, "account", "account ref for the signature identity")
	flags.Var(&from, "from", "sender address")
	flags.Var(&formatValue, "format", "signature format: plain, markdown, or html")
	flags.Var(&body, "body", "signature body")
	flags.Var(&bodyFile, "body-file", "signature body file or - for standard input")
	fieldsValue := signatureFieldsFlag(flags)
	jsonOutput := flags.Bool("json", false, "emit JSON")
	if code := parseFlags(flags, args, stdout, stderr); code >= 0 {
		return code
	}
	output, err := signatureOutputOptions(flags, *fieldsValue)
	if err != nil {
		return failCommand("signatures.set", *jsonOutput, err, stdout, stderr)
	}

	native := accountRef.set || from.set || formatValue.set || body.set || bodyFile.set
	var entry signatureSetJSONInput
	if !native {
		path := "-"
		if inputPath.set {
			path = inputPath.value
		}
		var err error
		entry, err = readSignatureSetInput(ctx, path)
		if err != nil {
			return failCommand("signatures.set", *jsonOutput, err, stdout, stderr)
		}
	} else {
		if inputPath.set {
			return failCommand("signatures.set", *jsonOutput, invalidDraftInput("--input cannot be combined with terminal-native signature flags"), stdout, stderr)
		}
		if body.set && bodyFile.set || (!body.set && !bodyFile.set) {
			return failCommand("signatures.set", *jsonOutput, invalidDraftInput("terminal-native signature input requires exactly one of --body or --body-file"), stdout, stderr)
		}
		if strings.TrimSpace(accountRef.value) == "" {
			return failCommand("signatures.set", *jsonOutput, invalidFlagInput("--account", "missing required --account"), stdout, stderr)
		}
		if strings.TrimSpace(from.value) == "" {
			return failCommand("signatures.set", *jsonOutput, invalidFlagInput("--from", "missing required --from"), stdout, stderr)
		}
		bodyText := body.value
		if bodyFile.set {
			var err error
			bodyText, err = readDraftBody(ctx, bodyFile.value)
			if err != nil {
				return failCommand("signatures.set", *jsonOutput, err, stdout, stderr)
			}
		}
		entry = signatureSetJSONInput{
			AccountRef: accountRef.value,
			From:       from.value,
			Format:     mail.DraftBodyFormat(formatValue.value),
			Body:       bodyText,
		}
	}

	format, err := mail.NormalizeSignatureFormat(entry.Format)
	if err != nil {
		return failCommand("signatures.set", *jsonOutput, err, stdout, stderr)
	}
	normalizedFrom, err := mail.NormalizeSignatureFrom(entry.From)
	if err != nil {
		return failCommand("signatures.set", *jsonOutput, err, stdout, stderr)
	}
	accountID, err := service.ValidateSignatureAccountRef(ctx, entry.AccountRef)
	if err != nil {
		return failCommand("signatures.set", *jsonOutput, err, stdout, stderr)
	}
	store := signatureStoreFor(service)
	saved, err := store.Set(ctx, mail.Signature{
		AccountID: accountID,
		From:      normalizedFrom,
		Format:    format,
		Body:      entry.Body,
	})
	if err != nil {
		return failCommand("signatures.set", *jsonOutput, err, stdout, stderr)
	}
	if *jsonOutput {
		return writeSuccess(stdout, "signatures.set", projectedSignatureData(responseData{Signature: &saved}, output))
	}
	writeFormat(stdout, "saved\t%s\t%s\t%s\n", saved.AccountID, saved.From, saved.Format)
	return 0
}

func runSignaturesShow(ctx context.Context, service *mail.Service, args []string, stdout io.Writer, stderr io.Writer) int {
	flags := newFlagSet("signatures show", stderr)
	accountRef := flags.String("account", "", "optional account ref filter")
	from := flags.String("from", "", "optional sender address filter")
	fieldsValue := signatureFieldsFlag(flags)
	jsonOutput := flags.Bool("json", false, "emit JSON")
	if code := parseFlags(flags, args, stdout, stderr); code >= 0 {
		return code
	}
	output, err := signatureOutputOptions(flags, *fieldsValue)
	if err != nil {
		return failCommand("signatures.show", *jsonOutput, err, stdout, stderr)
	}

	accountID := ""
	if strings.TrimSpace(*accountRef) != "" {
		var err error
		accountID, err = mail.DecodeSignatureAccountID(*accountRef)
		if err != nil {
			return failCommand("signatures.show", *jsonOutput, err, stdout, stderr)
		}
	}
	normalizedFrom := ""
	if strings.TrimSpace(*from) != "" {
		var err error
		normalizedFrom, err = mail.NormalizeSignatureFrom(*from)
		if err != nil {
			return failCommand("signatures.show", *jsonOutput, err, stdout, stderr)
		}
	}
	store := signatureStoreFor(service)
	doc, _, err := store.Load(ctx)
	if err != nil {
		return failCommand("signatures.show", *jsonOutput, err, stdout, stderr)
	}
	entries := mail.FilterSignatures(doc, accountID, normalizedFrom)
	if *jsonOutput {
		return writeSuccess(stdout, "signatures.show", projectedSignatureData(responseData{Signatures: &entries}, output))
	}
	if len(entries) == 0 {
		writeLine(stdout, "no signatures configured")
		return 0
	}
	for _, entry := range entries {
		writeFormat(stdout, "%s\t%s\t%s\n", entry.AccountID, entry.From, entry.Format)
	}
	return 0
}

func runSignaturesRemove(ctx context.Context, service *mail.Service, args []string, stdout io.Writer, stderr io.Writer) int {
	flags := newFlagSet("signatures remove", stderr)
	accountRef := flags.String("account", "", "account ref")
	from := flags.String("from", "", "sender address")
	fieldsValue := signatureFieldsFlag(flags)
	jsonOutput := flags.Bool("json", false, "emit JSON")
	if code := parseFlags(flags, args, stdout, stderr); code >= 0 {
		return code
	}
	output, err := signatureOutputOptions(flags, *fieldsValue)
	if err != nil {
		return failCommand("signatures.remove", *jsonOutput, err, stdout, stderr)
	}
	if strings.TrimSpace(*accountRef) == "" {
		return failCommand("signatures.remove", *jsonOutput, invalidFlagInput("--account", "missing required --account"), stdout, stderr)
	}
	if strings.TrimSpace(*from) == "" {
		return failCommand("signatures.remove", *jsonOutput, invalidFlagInput("--from", "missing required --from"), stdout, stderr)
	}
	accountID, err := mail.DecodeSignatureAccountID(*accountRef)
	if err != nil {
		return failCommand("signatures.remove", *jsonOutput, err, stdout, stderr)
	}
	normalizedFrom, err := mail.NormalizeSignatureFrom(*from)
	if err != nil {
		return failCommand("signatures.remove", *jsonOutput, err, stdout, stderr)
	}
	store := signatureStoreFor(service)
	removed, err := store.Remove(ctx, accountID, normalizedFrom)
	if err != nil {
		return failCommand("signatures.remove", *jsonOutput, err, stdout, stderr)
	}
	if *jsonOutput {
		return writeSuccess(stdout, "signatures.remove", projectedSignatureData(responseData{Signature: &removed}, output))
	}
	writeFormat(stdout, "removed\t%s\t%s\n", removed.AccountID, removed.From)
	return 0
}

func signatureFieldsFlag(flags *flag.FlagSet) *string {
	return flags.String("fields", "", "comma-separated signature fields; account_id, from and format are retained, body only when named; all or no --fields returns everything")
}

// signatureOutputOptions selects signature JSON fields; without --fields or
// with all, entries keep their body.
func signatureOutputOptions(flags *flag.FlagSet, value string) (outputOptions, error) {
	output := outputOptions{target: projectionTargetSignatureList}
	flags.Visit(func(option *flag.Flag) {
		output.fieldsProvided = output.fieldsProvided || option.Name == "fields"
	})
	if !output.fieldsProvided {
		return output, nil
	}
	fields, err := parseProjectionFields(projectionTargetSignatureList, value)
	output.fields, output.view = fields, "custom"
	return output, err
}

func signatureStoreFor(service *mail.Service) mail.SignatureStore {
	if service != nil {
		if store := service.SignatureStore(); store != nil {
			return store
		}
	}
	return mail.DefaultSignatureStore()
}

func readSignatureSetInput(ctx context.Context, path string) (signatureSetJSONInput, error) {
	if path == "" {
		return signatureSetJSONInput{}, invalidDraftInput("input path is required")
	}
	payload, err := readInvocationInput(ctx, path, maximumDraftInputBytes)
	if err != nil {
		return signatureSetJSONInput{}, fmt.Errorf("read signature input: %w", err)
	}
	if len(payload) == 0 {
		return signatureSetJSONInput{}, invalidDraftInput("no input received on stdin; pipe JSON or use --input <path>")
	}
	if len(payload) > maximumDraftInputBytes {
		return signatureSetJSONInput{}, invalidDraftInput("signature input exceeds 16 MiB")
	}
	fields, err := checkInputJSON(payload, inputJSONSignatureSet)
	if err != nil {
		return signatureSetJSONInput{}, err
	}
	for _, required := range []string{"account_ref", "from", "body"} {
		if !fields[required] {
			return signatureSetJSONInput{}, invalidDraftInput("signature input requires " + required)
		}
	}
	var input signatureSetJSONInput
	if !decodeInputJSONFast(payload, &input, false) {
		if err := json.Unmarshal(payload, &input); err != nil {
			return signatureSetJSONInput{}, invalidDraftInput("invalid signature JSON: " + err.Error())
		}
	}
	return input, nil
}

func inspectSignatureConfigCheck(ctx context.Context, store mail.SignatureStore) mail.Check {
	if store == nil {
		return mail.Check{}
	}
	doc, found, err := store.Load(ctx)
	if err != nil {
		code := errorCode(err)
		if cause := mail.ContextErrorCode(err); cause != "" && (code == "signature_config_unavailable" || code == cause) {
			return mail.Check{Name: "signatures", Status: "fail", Code: cause, Detail: "Signature inspection was interrupted. Retry doctor to complete it."}
		}
		if code == "" {
			code = "signature_config_invalid"
		}
		detail := "Signature configuration file is malformed; repair or remove signatures.json."
		switch code {
		case "signature_config_unsafe":
			detail = "Signature configuration directory or file is unsafe; require owner-only 0700 directory and 0600 regular file without symlinks."
		case "signature_config_unavailable":
			detail = "Signature configuration could not be read; verify directory permissions."
		}
		var opErr *mail.OperationError
		if errors.As(err, &opErr) && opErr.Code == code && opErr.Message != "" {
			detail = opErr.Message
		}
		return mail.Check{Name: "signatures", Status: "fail", Code: code, Detail: detail}
	}
	if !found {
		return mail.Check{}
	}
	return mail.Check{
		Name:   "signatures",
		Status: "pass",
		Detail: fmt.Sprintf("%d signature(s) configured.", len(doc.Signatures)),
	}
}
