package mailstore

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"mailcli/internal/mail"
	"mailcli/internal/transport"
)

type byteHydrationSource struct{ *bytes.Reader }

func (byteHydrationSource) Close() error { return nil }

func localReadOrResolveContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, mail.LocalReadTimeout)
}

func hydrationFetchContext(ctx context.Context, maximum int64) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, transport.TransferCommandBudget+transport.TransferBudgetForSize(maximum))
}

// fetchedServerFlags records whether the source FETCH also asked for the
// message's flags and what it observed.
type fetchedServerFlags struct {
	requested bool
	observed  bool
	flags     []string
}

func (c *Client) hydrateMessageSource(ctx context.Context, messageRef string) (io.ReadSeekCloser, int64, mail.MessageSummary, error) {
	source, size, summary, _, err := c.hydrateSource(ctx, messageRef, false)
	return source, size, summary, err
}

// hydrateSource fetches the bounded source of a message; withFlags asks for
// its flags in the same FETCH when the operator supports that.
func (c *Client) hydrateSource(ctx context.Context, messageRef string, withFlags bool) (io.ReadSeekCloser, int64, mail.MessageSummary, fetchedServerFlags, error) {
	var fetched fetchedServerFlags
	resolveCtx, cancelResolve := localReadOrResolveContext(ctx)
	target, err := c.resolveReadTarget(resolveCtx, messageRef)
	cancelResolve()
	if err != nil {
		return nil, 0, mail.MessageSummary{}, fetched, typedHydrationFailure(err)
	}
	operator := c.send.ImapClient()
	if operator == nil {
		return nil, 0, target.summary, fetched, &transport.TransportError{Code: transport.CodeIMAPFetchFailed, Message: "IMAP operator is not configured"}
	}
	bound := rawFetchBound()
	fetchCtx, cancelFetch := hydrationFetchContext(ctx, bound)
	defer cancelFetch()
	var source io.ReadSeekCloser
	var size int64
	flagged, flaggedSupported := operator.(transport.FlaggedStreamingFetcher)
	streaming, streamingSupported := operator.(transport.StreamingFetcher)
	switch {
	case withFlags && flaggedSupported:
		var result transport.FlaggedSource
		result, err = flagged.FetchMessageReaderWithFlags(fetchCtx, target.cfg, target.imapMailbox, target.uid, target.uidvalidity, bound)
		source, size = result.Source, result.Size
		fetched = fetchedServerFlags{requested: true, observed: result.FlagsObserved, flags: result.Flags}
	case streamingSupported:
		source, size, err = streaming.FetchMessageReader(fetchCtx, target.cfg, target.imapMailbox, target.uid, target.uidvalidity, bound)
	default:
		var raw []byte
		raw, err = operator.FetchMessage(fetchCtx, target.cfg, target.imapMailbox, target.uid, target.uidvalidity, bound)
		source, size = byteHydrationSource{bytes.NewReader(raw)}, int64(len(raw))
	}
	if err == nil && (source == nil || size < 0 || size > bound) {
		err = &transport.TransportError{Code: transport.CodeIMAPFetchFailed, Message: "IMAP returned an invalid bounded source"}
	}
	if err != nil {
		err = typedHydrationFailure(err)
		if source != nil {
			err = errors.Join(err, source.Close())
		}
		return nil, 0, target.summary, fetchedServerFlags{}, err
	}
	return source, size, target.summary, fetched, nil
}

func copyHydratedSource(ctx context.Context, writer io.Writer, source io.Reader, size int64) error {
	count, err := io.Copy(writer, mimeContextReader{ctx: ctx, reader: io.LimitReader(source, size+1)})
	if err != nil {
		return err
	}
	if count != size {
		return fmt.Errorf("IMAP source size changed: read %d, expected %d", count, size)
	}
	return ctx.Err()
}

func readHydratedRawSource(ctx context.Context, source io.ReadSeekCloser, size int64) (result string, resultErr error) {
	defer joinCloseError(&resultErr, source, "IMAP source")
	var output strings.Builder
	output.Grow(int(size))
	if err := copyHydratedSource(ctx, &output, source, size); err != nil {
		return "", err
	}
	return output.String(), nil
}
