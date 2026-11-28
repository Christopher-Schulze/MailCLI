package mailref

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"strings"
	"unicode/utf8"
)

// Server names one message on the IMAP server by account, mailbox path,
// UIDVALIDITY and UID. Linux also binds the exact receiving scope.
type Server struct {
	Version     int
	AccountID   string
	MailboxPath []string
	UIDValidity uint32
	UID         uint32
	Scope       *ServerScope
}

type ServerScope struct {
	StoreUUID      string
	ReferenceEpoch string
	MailboxName    string
	Endpoint       [sha256.Size]byte
}

const serverPrefix = "srv_"

// IsServerRef reports whether a token is a server ref.
func IsServerRef(value string) bool {
	return strings.HasPrefix(value, serverPrefix)
}

func EncodeServer(ref Server) (string, error) {
	if ref.AccountID == "" || len(ref.MailboxPath) == 0 || ref.UIDValidity == 0 || ref.UID == 0 {
		return "", fmt.Errorf("server ref needs an account, a mailbox path, a UIDVALIDITY and a UID")
	}
	payload, err := encodeBinaryServer(ref)
	if err != nil {
		return "", fmt.Errorf("encode server ref: %w", err)
	}
	return encodeBinaryToken(serverPrefix, payload, "server ref")
}

func DecodeServer(value string) (Server, error) {
	payload, err := DecodeTokenPayload(serverPrefix, value)
	if err != nil {
		return Server{}, err
	}
	if !isBinaryPayload(payload) {
		return Server{}, &invalidReferenceError{err: fmt.Errorf("server ref is not a binary payload")}
	}
	ref, err := decodeBinaryServer(payload)
	if err != nil {
		return Server{}, &invalidReferenceError{err: err}
	}
	return ref, nil
}

func encodeBinaryServer(ref Server) ([]byte, error) {
	accountID, path := sanitizeUTF8(ref.AccountID), sanitizePath(ref.MailboxPath)
	if err := validateBinaryBounds(path, accountID); err != nil {
		return nil, err
	}
	raw, isUUID := parseCanonicalUUID(accountID)
	var flags uint64
	if isUUID {
		flags |= flagAccountUUID
	}
	var store, epoch [uuidRawBytes]byte
	if scope := ref.Scope; scope != nil {
		var storeValid, epochValid bool
		store, storeValid = parseCanonicalUUID(scope.StoreUUID)
		epoch, epochValid = parseCanonicalUUID(scope.ReferenceEpoch)
		if !isUUID || !storeValid || !epochValid || scope.MailboxName == "" ||
			!utf8.ValidString(scope.MailboxName) || strings.ContainsAny(scope.MailboxName, "\x00\r\n") ||
			scope.Endpoint == ([sha256.Size]byte{}) {
			return nil, fmt.Errorf("invalid bound server scope")
		}
		if err := validateBinaryBounds(path, scope.MailboxName); err != nil {
			return nil, err
		}
		flags |= flagStoreIdentity
	}
	writer := newBinaryWriter(flags)
	writer.identifier(accountID, raw, isUUID)
	writer.path(path)
	writer.uvarint(uint64(ref.UIDValidity))
	writer.uvarint(uint64(ref.UID))
	if scope := ref.Scope; scope != nil {
		writer.identifier(scope.StoreUUID, store, true)
		writer.identifier(scope.ReferenceEpoch, epoch, true)
		writer.text(scope.MailboxName)
		writer.buffer = append(writer.buffer, scope.Endpoint[:]...)
	}
	return writer.buffer, nil
}

func decodeBinaryServer(payload []byte) (Server, error) {
	reader, flags := newBinaryReader(payload)
	if flags&^(accountFlagMask|flagStoreIdentity) != 0 {
		return Server{}, fmt.Errorf("binary server ref has unknown flags 0x%x", flags)
	}
	ref := Server{Version: BinaryFormatVersion}
	ref.AccountID = reader.identifier(flags&flagAccountUUID != 0)
	ref.MailboxPath = reader.path()
	ref.UIDValidity = reader.uint32Value()
	ref.UID = reader.uint32Value()
	if flags&flagStoreIdentity != 0 {
		ref.Scope = &ServerScope{
			StoreUUID: reader.identifier(true), ReferenceEpoch: reader.identifier(true), MailboxName: reader.text(),
		}
		copy(ref.Scope.Endpoint[:], reader.take(sha256.Size))
	}
	if err := reader.finish(); err != nil {
		return Server{}, err
	}
	if ref.AccountID == "" || len(ref.MailboxPath) == 0 || ref.UIDValidity == 0 || ref.UID == 0 {
		return Server{}, fmt.Errorf("server ref has an empty account, mailbox path, UIDVALIDITY or UID")
	}
	canonical, err := encodeBinaryServer(ref)
	if err != nil || !bytes.Equal(canonical, payload) {
		return Server{}, errNoncanonicalBinary
	}
	return ref, nil
}
