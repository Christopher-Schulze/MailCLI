//go:build cgo

package mailstore

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"

	"mailcli/internal/mail"
)

const (
	mirrorCheckCursorVersion = 1
	mirrorCheckCursorKind    = 1 // sync.check
	mirrorCheckCursorBytes   = 70
)

// mirrorCheckCursor continues one mailbox's bounded UID comparison. It binds
// the account (by digest), mailbox, UIDVALIDITY and check revision of the
// first call, the fixed inclusive upper UID bound and the exclusive position
// nextBelow: a continuation compares exactly the UIDs 1 <= u < nextBelow.
// It carries no secret, so every field is validated against current state.
type mirrorCheckCursor struct {
	account     [16]byte
	mailboxID   int64
	uidValidity uint32
	revision    mirrorCheckRevision
	upper       uint32
	nextBelow   uint32
}

var errMirrorCheckCursor = &mail.OperationError{Code: "invalid_argument",
	Message: "the sync check cursor does not match the current mailbox comparison; restart without --cursor"}

func mirrorCheckAccountDigest(accountID string) [16]byte {
	sum := sha256.Sum256([]byte(accountID))
	return [16]byte(sum[:16])
}

func encodeMirrorCheckCursor(cursor mirrorCheckCursor) string {
	payload := make([]byte, 0, mirrorCheckCursorBytes)
	payload = append(payload, mirrorCheckCursorVersion, mirrorCheckCursorKind)
	payload = append(payload, cursor.account[:]...)
	payload = binary.BigEndian.AppendUint64(payload, uint64(cursor.mailboxID))
	payload = binary.BigEndian.AppendUint32(payload, cursor.uidValidity)
	for _, value := range []int64{cursor.revision.global, cursor.revision.account, cursor.revision.mailbox, cursor.revision.indexGeneration} {
		payload = binary.BigEndian.AppendUint64(payload, uint64(value))
	}
	payload = binary.BigEndian.AppendUint32(payload, cursor.upper)
	payload = binary.BigEndian.AppendUint32(payload, cursor.nextBelow)
	return base64.RawURLEncoding.EncodeToString(payload)
}

// decodeMirrorCheckCursor accepts only the exact fixed-size current format
// with a position strictly inside (1, upper].
func decodeMirrorCheckCursor(value string) (mirrorCheckCursor, error) {
	var cursor mirrorCheckCursor
	if base64.RawURLEncoding.DecodedLen(len(value)) != mirrorCheckCursorBytes {
		return cursor, errMirrorCheckCursor
	}
	payload, err := base64.RawURLEncoding.Strict().DecodeString(value)
	if err != nil || len(payload) != mirrorCheckCursorBytes || payload[0] != mirrorCheckCursorVersion || payload[1] != mirrorCheckCursorKind {
		return cursor, errMirrorCheckCursor
	}
	copy(cursor.account[:], payload[2:18])
	cursor.mailboxID = int64(binary.BigEndian.Uint64(payload[18:26]))
	cursor.uidValidity = binary.BigEndian.Uint32(payload[26:30])
	revisions := [4]*int64{&cursor.revision.global, &cursor.revision.account, &cursor.revision.mailbox, &cursor.revision.indexGeneration}
	for index, target := range revisions {
		*target = int64(binary.BigEndian.Uint64(payload[30+8*index:]))
	}
	cursor.upper = binary.BigEndian.Uint32(payload[62:66])
	cursor.nextBelow = binary.BigEndian.Uint32(payload[66:70])
	if cursor.mailboxID <= 0 || cursor.uidValidity == 0 || cursor.nextBelow <= 1 || cursor.nextBelow > cursor.upper {
		return cursor, errMirrorCheckCursor
	}
	return cursor, nil
}
