package outpost

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// The headers the server reads a signed request from
// (backend/resource/routpost/signature.go).
const (
	headerOutpost   = "X-Ronja-Outpost"
	headerTimestamp = "X-Ronja-Timestamp"
	headerSignature = "X-Ronja-Signature"
)

// SigningString is the exact bytes the server verifies, byte for byte the
// same as routpost.SigningString; signing_test.go holds the two to one golden.
func SigningString(method, path, outpostID, timestamp string, body []byte) []byte {
	sum := sha256.Sum256(body)
	return []byte(strings.Join([]string{"ronja-outpost-v1", strings.ToUpper(method), path, outpostID, timestamp, hex.EncodeToString(sum[:])}, "\n"))
}

// signRequest sets the signature headers on req for body. The link carries no
// outpost id: the code names the outpost.
func signRequest(req *http.Request, key ed25519.PrivateKey, outpostID string, body []byte, now time.Time) {
	ts := strconv.FormatInt(now.Unix(), 10)
	sig := ed25519.Sign(key, SigningString(req.Method, req.URL.Path, outpostID, ts, body))
	req.Header.Set(headerTimestamp, ts)
	req.Header.Set(headerSignature, base64.StdEncoding.EncodeToString(sig))
	if outpostID != "" {
		req.Header.Set(headerOutpost, outpostID)
	}
}
