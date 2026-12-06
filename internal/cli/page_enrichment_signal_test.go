package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"strconv"
	"testing"

	"mailcli/internal/mail"
)

func TestPageNamesMissingEnrichmentOnce(t *testing.T) {
	for _, command := range []string{"list", "filter", "search"} {
		for _, fields := range []string{"", "sender"} {
			for _, missing := range []int{0, 2} {
				t.Run(command+"/"+fields+"/"+strconv.Itoa(missing), func(t *testing.T) {
					gateway := &deadlinePageGateway{pageProjectionGateway: newPageProjectionGateway()}
					gateway.listPage.Messages = gateway.listPage.Messages[:3]
					gateway.searchPage.Messages = gateway.searchPage.Messages[:3]
					gateway.enrich = func(_ context.Context, refs []string) ([]mail.MessageSummary, error) {
						rows := make([]mail.MessageSummary, len(refs))
						for index, ref := range refs {
							rows[index] = mail.MessageSummary{Ref: ref, ExcerptSource: mail.ExcerptSourceLocal, Excerpt: "text", ExcerptComplete: true}
							if index >= len(refs)-missing {
								rows[index] = mail.MessageSummary{Ref: ref, ExcerptSource: mail.ExcerptSourceUnavailable, EnrichmentError: mail.EnrichmentBudgetExhausted}
							}
						}
						return rows, nil
					}
					args := append(pageProjectionArgs(command, fields), "--with-excerpt")
					var stdout, stderr bytes.Buffer
					code := Run(context.Background(), mail.NewService(gateway), args, &stdout, &stderr)
					output := stdout.String()
					if code != 0 {
						t.Fatalf("code=%d stdout=%s stderr=%s", code, output, stderr.String())
					}
					var page struct {
						EnrichmentMissing int `json:"enrichment_missing"`
					}
					if err := json.Unmarshal(pageFromEnvelope(t, output), &page); err != nil {
						t.Fatal(err)
					}
					var envelope struct {
						Next *nextAction `json:"next"`
					}
					if err := json.Unmarshal([]byte(output), &envelope); err != nil {
						t.Fatal(err)
					}
					named := envelope.Next != nil && envelope.Next.Do == "check_state" && envelope.Next.Why == enrichmentMissingWhy
					if page.EnrichmentMissing != missing || named != (missing > 0) {
						t.Fatalf("missing=%d page=%d next=%+v", missing, page.EnrichmentMissing, envelope.Next)
					}
				})
			}
		}
	}
}
