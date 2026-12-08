package outpost

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"testing"
	"time"

	"go4.org/mem"
	"tailscale.com/types/key"
)

// The server signs passes with backend/resource/routpost/pass.go; its
// TestPassSignatureGolden holds the same payload and signature, so a change
// to the signed bytes on either side fails both.
func TestPassSignatureGolden(t *testing.T) {
	const (
		payload = `{"v":1,"outpost":"outpost-d4k2golden","outpostKey":"b3V0cG9zdC1uZXR3b3JrLWtleS0wMDAwMDAwMDAwMDA=","run":"run-golden","runKey":"cnVuLW5ldHdvcmsta2V5LTAwMDAwMDAwMDAwMDAwMDA=","address":"198.19.0.10","ranges":[{"cidr":"10.20.0.0/24","ports":[1433],"protocol":"tcp"}],"dns":["factory.local"],"exp":1764586800}`
		sig     = "mRy19LJe/8Z7/k+q5py0c7MynYV9xHlFgUbSBXDkqxevlCrmxqME27EBWJ9iW4Blk9nHz9qXoDAiTstl21SaBA=="
	)
	seed := make([]byte, ed25519.SeedSize)
	for i := range seed {
		seed[i] = byte(i + 1)
	}
	passKey := ed25519.NewKeyFromSeed(seed).Public().(ed25519.PublicKey)
	raw, err := json.Marshal(SignedPass{Payload: base64.StdEncoding.EncodeToString([]byte(payload)), Sig: sig})
	if err != nil {
		t.Fatal(err)
	}
	outpostKey := key.NodePublicFromRaw32(mem.B([]byte("outpost-network-key-000000000000")))
	runKey := key.NodePublicFromRaw32(mem.B([]byte("run-network-key-0000000000000000")))
	a, err := verifyPass(raw, passKey, "outpost-d4k2golden", outpostKey, runKey, time.Unix(1764583200, 0))
	if err != nil {
		t.Fatalf("the server's golden pass is refused: %v", err)
	}
	if a.run != "run-golden" || a.address.String() != "198.19.0.10" {
		t.Fatalf("read %+v", a)
	}
}
