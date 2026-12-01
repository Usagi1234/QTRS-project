package intel

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
)

// ContentSHA256 hashes normalized item content excluding backend-generated timestamps.
func ContentSHA256(item Item) (string, []byte, error) {
	clone := item
	clone.ReceivedAt = nil
	clone.RevisionAvailableAt = nil
	clone.FeatureAvailableAt = nil
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(clone); err != nil {
		return "", nil, err
	}
	payload := bytes.TrimRight(buf.Bytes(), "\n")
	sum := sha256.Sum256(payload)
	return hex.EncodeToString(sum[:]), payload, nil
}

// PayloadSHA256 hashes exact raw request bytes.
func PayloadSHA256(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}
