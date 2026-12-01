package relay

import (
	"crypto/rand"
	"encoding/hex"
)

func randHex(n int) (string, error) {
	b := make([]byte, n)
	_, e := rand.Read(b)
	return hex.EncodeToString(b), e
}
