package officeext

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
)

// Sign is the Office-Signature of a body. The key is the secret's text, its
// hexadecimal digits not decoded.
func Sign(secret string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

func signed(secret string, body []byte, signature string) bool {
	return hmac.Equal([]byte(Sign(secret, body)), []byte(signature))
}
