package imapclient

func parseFetchUID(line string) (uint32, bool) {
	parsed, err := parseFetchResponse(line, nil)
	if err != nil || !parsed.uidPresent {
		return 0, false
	}
	return parsed.uid, true
}
