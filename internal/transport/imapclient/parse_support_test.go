package imapclient

import "mailcli/internal/transport"

func parseListLine(line string, literals ...[]byte) (string, []string, error) {
	parsed, err := parseListMailbox(line, transport.MailboxEncodingModifiedUTF7, literals...)
	if err != nil {
		return "", nil, err
	}
	return parsed.wireName, parsed.flags, nil
}
