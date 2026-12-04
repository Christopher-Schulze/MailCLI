package mail

func EncodeSearchCursor(fingerprint string, storeUUID string, receivedAt int64, receivedAtNull bool, rowID int64) (string, error) {
	return EncodeSearchCursorWithRevision(fingerprint, storeUUID, "legacy", receivedAt, receivedAtNull, rowID)
}

func EncodeSearchCursorInclusive(
	fingerprint string,
	storeUUID string,
	receivedAt int64,
	receivedAtNull bool,
	rowID int64,
) (string, error) {
	return EncodeSearchCursorInclusiveWithRevision(
		fingerprint, storeUUID, "legacy", receivedAt, receivedAtNull, rowID,
	)
}
