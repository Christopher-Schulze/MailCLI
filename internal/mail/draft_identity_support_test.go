package mail

import "io"

func verifySentMessageIdentity(source io.Reader, draft Draft, messageID string, expectedMIMEFingerprint ...string) error {
	fingerprint := ""
	if len(expectedMIMEFingerprint) > 0 {
		fingerprint = expectedMIMEFingerprint[0]
	}
	return verifySentMessageIdentityForAttempt(source, draft, SendAttempt{
		MessageID:       messageID,
		MIMEFingerprint: fingerprint,
	})
}
