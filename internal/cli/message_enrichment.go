package cli

import (
	"context"
	"flag"
	"fmt"

	"mailcli/internal/mail"
)

func addMessageEnrichmentFlags(flags *flag.FlagSet, page bool) *mail.MessageEnrichmentRequest {
	request := &mail.MessageEnrichmentRequest{ExcerptLength: mail.DefaultExcerptLength}
	if page {
		flags.BoolVar(&request.Threading, "with-threading", false, "read bounded RFC headers for reply IDs and structured sender; disclose threading_complete")
		flags.BoolVar(&request.Excerpt, "with-excerpt", false, "read at most 256 KiB of local RFC source or a 64 KiB IMAP text prefix per message for an excerpt; disclose source and completeness")
	}
	flags.IntVar(&request.ExcerptLength, "excerpt-length", mail.DefaultExcerptLength, excerptLengthContract)
	return request
}

// excerptLengthContract is the one description of --excerpt-length in every
// help text and schema: the flag alone is valid and has no effect.
const excerptLengthContract = "maximum excerpt runes (1-1000); takes effect only when an excerpt is requested (--with-excerpt for pages, --fields excerpt for single messages)"

func validateMessageEnrichment(request mail.MessageEnrichmentRequest) error {
	if request.ExcerptLength < 1 || request.ExcerptLength > mail.MaximumExcerptLength {
		return &commandError{code: "invalid_argument", message: "--excerpt-length must be between 1 and 1000", flag: "--excerpt-length"}
	}
	return nil
}

// validatePageEnrichmentFields rejects page fields that only their enrichment
// flag reads, so a named key never appears as an unread placeholder; "all"
// keeps unrequested keys absent and stays valid.
func validatePageEnrichmentFields(fields map[string]struct{}, request mail.MessageEnrichmentRequest) error {
	if _, all := fields["all"]; all {
		return nil
	}
	groups := []struct {
		names     []string
		flag      string
		requested bool
	}{
		{[]string{"from", "in_reply_to", "references", "threading_complete"}, "--with-threading", request.Threading},
		{[]string{"excerpt", "excerpt_complete", "excerpt_source"}, "--with-excerpt", request.Excerpt},
	}
	for _, group := range groups {
		for _, name := range group.names {
			if _, selected := fields[name]; !selected || group.requested {
				continue
			}
			return &commandError{code: "invalid_argument", message: fmt.Sprintf("--fields %s requires %s", name, group.flag)}
		}
	}
	return nil
}

func newMessageMetadataField(field string) bool {
	return field == "header_fields" || field == "excerpt" || field == "excerpt_complete" || field == "excerpt_source"
}

// countEnrichmentMissing counts the page rows whose requested enrichment is
// missing, so the page states the gap once instead of only per row.
func countEnrichmentMissing(summaries []*mail.MessageSummary) int {
	missing := 0
	for _, summary := range summaries {
		if summary.EnrichmentError != "" {
			missing++
		}
	}
	return missing
}

// enrichmentPageSourceBytes caps the excerpt source bytes one page may read.
const enrichmentPageSourceBytes = int64(8 << 20)

// enrichSummaries fills requested reply metadata in place, in row order, as
// one page request. The store charges the excerpt budget with the bytes it
// reads; rows past it keep their reply metadata and name the budget in
// enrichment_error.
func enrichSummaries(parentCtx, ctx context.Context, service *mail.Service, summaries []*mail.MessageSummary, request mail.MessageEnrichmentRequest) error {
	if err := parentCtx.Err(); err != nil {
		return err
	}
	if !request.Threading && !request.Excerpt {
		return nil
	}
	if request.Excerpt {
		request.ExcerptSourceBudget = enrichmentPageSourceBytes
	}
	err := service.EnrichMessages(ctx, summaries, request)
	if parentErr := parentCtx.Err(); parentErr != nil {
		return parentErr
	}
	if err == context.DeadlineExceeded && ctx.Err() == context.DeadlineExceeded {
		return nil
	}
	return err
}
