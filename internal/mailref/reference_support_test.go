package mailref

import (
	"encoding/base64"
)

func encodeToken(prefix string, payload []byte) string {
	return prefix + base64.RawURLEncoding.EncodeToString(payload)
}
