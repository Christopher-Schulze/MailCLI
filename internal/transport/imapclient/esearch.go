package imapclient

import (
	"errors"
	"strconv"
	"strings"
)

// parseESearchCount reads the COUNT of an RFC 4731 ESEARCH response to the UID
// SEARCH tagged tag. matched is false for any other untagged line. The
// response must carry the tag correlator and the UID indicator, and exactly
// one COUNT; other return data items must be single-token pairs.
func parseESearchCount(line string, tag string) (count uint32, matched bool, err error) {
	fields := strings.Fields(line)
	if len(fields) < 2 || fields[0] != "*" || !strings.EqualFold(fields[1], "ESEARCH") {
		return 0, false, nil
	}
	if len(fields) < 4 || !strings.EqualFold(fields[2], "(TAG") || !strings.HasSuffix(fields[3], ")") {
		return 0, true, errors.New("IMAP ESEARCH response has no tag correlator")
	}
	correlator := strings.TrimSuffix(fields[3], ")")
	if unquoted, quoted := strings.CutPrefix(correlator, `"`); quoted {
		correlator, quoted = strings.CutSuffix(unquoted, `"`)
		if !quoted {
			return 0, true, errors.New("IMAP ESEARCH tag correlator is not a closed quoted string")
		}
	}
	if correlator != tag {
		return 0, true, errors.New("IMAP ESEARCH tag correlator names another command")
	}
	items := fields[4:]
	if len(items) == 0 || !strings.EqualFold(items[0], "UID") {
		return 0, true, errors.New("IMAP ESEARCH response to UID SEARCH lacks the UID indicator")
	}
	items = items[1:]
	if len(items)%2 != 0 {
		return 0, true, errors.New("IMAP ESEARCH return data is not name and value pairs")
	}
	found := false
	for index := 0; index < len(items); index += 2 {
		name, value := items[index], items[index+1]
		if strings.HasPrefix(value, "(") {
			return 0, true, errors.New("IMAP ESEARCH return data has an unexpected list value")
		}
		if !strings.EqualFold(name, "COUNT") {
			continue
		}
		if found {
			return 0, true, errors.New("IMAP ESEARCH response repeats COUNT")
		}
		parsed, parseErr := strconv.ParseUint(value, 10, 32)
		if parseErr != nil || value[0] < '0' || value[0] > '9' {
			return 0, true, errors.New("IMAP ESEARCH COUNT is not a 32-bit number")
		}
		count, found = uint32(parsed), true
	}
	if !found {
		return 0, true, errors.New("IMAP ESEARCH response lacks COUNT")
	}
	return count, true, nil
}
