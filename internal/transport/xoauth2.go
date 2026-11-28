package transport

import (
	"errors"
	"strings"
	"unicode"
	"unicode/utf8"
)

// XOAUTH2Response builds the binary SASL response. Callers own and clear it.
func XOAUTH2Response(username, token string) ([]byte, error) {
	if username == "" || len(username) > 1024 || !utf8.ValidString(username) || strings.ContainsFunc(username, unicode.IsControl) ||
		token == "" || len(token) > 32<<10 || strings.ContainsFunc(token, func(r rune) bool { return r < '!' || r > '~' }) {
		return nil, errors.New("invalid XOAUTH2 username or access token")
	}
	response := make([]byte, 0, len(username)+len(token)+20)
	response = append(response, "user="...)
	response = append(response, username...)
	response = append(response, "\x01auth=Bearer "...)
	response = append(response, token...)
	return append(response, 1, 1), nil
}
