package mailstore

import "mailcli/internal/mail"

// rawFetchBound applies the same source-size bound to raw-source and content
// hydration, including replayable spools, so no literal bypasses the local limit.
func rawFetchBound() int64 {
	return mail.MaximumRawSourceBytes
}
