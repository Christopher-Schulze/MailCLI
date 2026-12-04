package imapclient

import (
	"encoding/base64"
	"fmt"
	"strings"
	"unicode/utf16"
	"unicode/utf8"
)

func encodeModifiedUTF7(value string) (string, error) {
	if !utf8.ValidString(value) {
		return "", fmt.Errorf("mailbox display name is not valid UTF-8")
	}
	var encoded strings.Builder
	var shift []rune
	flush := func() {
		if len(shift) == 0 {
			return
		}
		units := utf16.Encode(shift)
		bytesValue := make([]byte, len(units)*2)
		for index, unit := range units {
			bytesValue[index*2] = byte(unit >> 8)
			bytesValue[index*2+1] = byte(unit)
		}
		base64Value := strings.TrimRight(base64.StdEncoding.EncodeToString(bytesValue), "=")
		encoded.WriteByte('&')
		encoded.WriteString(strings.ReplaceAll(base64Value, "/", ","))
		encoded.WriteByte('-')
		shift = shift[:0]
	}
	for _, character := range value {
		if character >= 0x20 && character <= 0x7e && character != '&' {
			flush()
			encoded.WriteRune(character)
			continue
		}
		if character == '&' {
			flush()
			encoded.WriteString("&-")
			continue
		}
		shift = append(shift, character)
	}
	flush()
	return encoded.String(), nil
}
