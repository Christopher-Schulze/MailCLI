//go:build cgo

package mailstore

import (
	"encoding/base64"
	"errors"
	"fmt"
	"testing"

	"mailcli/internal/mail"
)

func TestMirrorCheckCursorEncodesOnlyBoundedValidPositions(t *testing.T) {
	valid := mirrorCheckCursor{
		account: mirrorCheckAccountDigest("11111111-1111-4111-8111-111111111111"), mailboxID: 7, uidValidity: 71,
		revision: mirrorCheckRevision{account: 3, mailbox: 9, indexGeneration: 2}, upper: 40000, nextBelow: 23617,
	}
	encoded := encodeMirrorCheckCursor(valid)
	if len(encoded) != base64.RawURLEncoding.EncodedLen(mirrorCheckCursorBytes) {
		t.Fatalf("cursor length = %d, want the fixed %d", len(encoded), base64.RawURLEncoding.EncodedLen(mirrorCheckCursorBytes))
	}
	if decoded, err := decodeMirrorCheckCursor(encoded); err != nil || decoded != valid {
		t.Fatalf("round trip = %+v, %v", decoded, err)
	}
	payload, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil {
		t.Fatal(err)
	}
	reencode := func(change func([]byte) []byte) string {
		copied := change(append([]byte(nil), payload...))
		return base64.RawURLEncoding.EncodeToString(copied)
	}
	invalid := map[string]string{
		"empty":             "",
		"trailing data":     reencode(func(raw []byte) []byte { return append(raw, 0) }),
		"truncated":         reencode(func(raw []byte) []byte { return raw[:len(raw)-1] }),
		"foreign version":   reencode(func(raw []byte) []byte { raw[0] = 2; return raw }),
		"foreign command":   reencode(func(raw []byte) []byte { raw[1] = 2; return raw }),
		"padded":            encoded + "=",
		"standard alphabet": base64.StdEncoding.EncodeToString(payload),
	}
	for _, position := range []uint32{0, 1, valid.upper + 1} {
		cursor := valid
		cursor.nextBelow = position
		invalid[fmt.Sprintf("position %d", position)] = encodeMirrorCheckCursor(cursor)
	}
	for index, mutate := range []func(*mirrorCheckCursor){
		func(cursor *mirrorCheckCursor) { cursor.mailboxID = 0 },
		func(cursor *mirrorCheckCursor) { cursor.uidValidity = 0 },
	} {
		cursor := valid
		mutate(&cursor)
		invalid[fmt.Sprintf("zero identity %d", index)] = encodeMirrorCheckCursor(cursor)
	}
	for name, value := range invalid {
		if _, err := decodeMirrorCheckCursor(value); !errors.Is(err, mail.ErrSyncCheckCursor) {
			t.Errorf("%s cursor %q decoded: %v", name, value, err)
		}
	}
}
