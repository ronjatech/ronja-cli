package outpost

import (
	"bytes"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"time"

	"tailscale.com/types/key"
)

// passSigningVersion starts the signed bytes of every network pass
// (backend/resource/routpost/pass.go signs them).
const passSigningVersion = "ronja-network-pass-v1\n"

// SignedPass is a network pass as a run sends it: the payload's bytes and
// the server's signature over them.
type SignedPass struct {
	Payload string `json:"p"`
	Sig     string `json:"s"`
}

// Pass is a network pass (claude/design/data-model/access/tokens/network-pass.md):
// it lets one run join this outpost's network until Exp.
type Pass struct {
	V          int      `json:"v"`
	Outpost    string   `json:"outpost"`
	OutpostKey string   `json:"outpostKey"`
	Run        string   `json:"run"`
	RunKey     string   `json:"runKey"`
	Address    string   `json:"address"`
	Ranges     []Range  `json:"ranges"`
	DNS        []string `json:"dns"`
	Exp        int64    `json:"exp"`
}

// admitted is a pass that checked, read into what the forwarder needs.
type admitted struct {
	run     string
	key     key.NodePublic
	address netip.Addr
	ranges  []rule
	dns     []string
	exp     time.Time
	// gen tells this admission of key from a later one.
	gen uint64
}

// verifyPass checks raw (a SignedPass's JSON) against the server's pass key,
// this outpost's id and network key, and the key that sent it. Its error is
// one line, sent back to the run.
func verifyPass(raw []byte, passKey ed25519.PublicKey, outpostID string, outpostKey, sender key.NodePublic, now time.Time) (admitted, error) {
	var sp SignedPass
	if err := json.Unmarshal(raw, &sp); err != nil {
		return admitted{}, errors.New("the pass is not a signed pass")
	}
	payload, err1 := base64.StdEncoding.DecodeString(sp.Payload)
	sig, err2 := base64.StdEncoding.DecodeString(sp.Sig)
	if err1 != nil || err2 != nil {
		return admitted{}, errors.New("the pass is not a signed pass")
	}
	if len(passKey) != ed25519.PublicKeySize {
		return admitted{}, errors.New("this outpost has no pass key from Ronja yet")
	}
	if !ed25519.Verify(passKey, append([]byte(passSigningVersion), payload...), sig) {
		return admitted{}, errors.New("the pass's signature is not Ronja's")
	}
	var p Pass
	if err := json.Unmarshal(payload, &p); err != nil || p.V != 1 {
		return admitted{}, errors.New("the pass is unreadable")
	}
	if p.Outpost != outpostID {
		return admitted{}, fmt.Errorf("the pass is for outpost %s, not %s", p.Outpost, outpostID)
	}
	if !sameKey(p.OutpostKey, outpostKey) {
		return admitted{}, errors.New("the pass names another network key for this outpost; it was made before the outpost linked again")
	}
	if !sameKey(p.RunKey, sender) {
		return admitted{}, errors.New("the pass names another run's key than the one that sent it")
	}
	exp := time.Unix(p.Exp, 0)
	if !now.Before(exp) {
		return admitted{}, fmt.Errorf("the pass expired at %s", exp.UTC().Format(time.RFC3339))
	}
	addr, err := netip.ParseAddr(p.Address)
	if err != nil || !addr.Is4() || !innerNet.Contains(addr) || addr == innerAddr {
		return admitted{}, fmt.Errorf("the pass's address %q is not a run's address in %s", p.Address, innerNet)
	}
	rules, err := compileRanges(p.Ranges)
	if err != nil {
		return admitted{}, fmt.Errorf("the pass's ranges: %v", err)
	}
	return admitted{run: p.Run, key: sender, address: addr, ranges: rules, dns: p.DNS, exp: exp}, nil
}

func sameKey(b64 string, k key.NodePublic) bool {
	raw, err := base64.StdEncoding.DecodeString(b64)
	return err == nil && bytes.Equal(raw, k.AppendTo(nil))
}
