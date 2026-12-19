package outpost

import (
	"crypto/ed25519"
	"fmt"
	"io"
	"net/netip"
	"sync"
	"time"

	"tailscale.com/types/key"
)

// peers admits runs: a run sends its pass ('P') through a relay, and once it
// checks the run's key becomes a WireGuard peer for its inner address until
// the pass expires or the relays report the run gone.
type peers struct {
	outpostID string
	self      key.NodePublic
	passKey   func() ed25519.PublicKey
	ipcSet    func(string) error
	logf      func(format string, args ...any)
	now       func() time.Time
	// endRun resets every connection the forwarder still holds with the
	// run at an address whose admission ends, before its flows close.
	endRun func(netip.Addr)

	// ipcMu orders every map change with its ipcSet, which is never called
	// under mu: removing a peer waits for its receiver, which may be in the
	// forwarder waiting for mu. The packet path never takes ipcMu.
	ipcMu sync.Mutex

	mu     sync.Mutex
	gen    uint64
	byKey  map[key.NodePublic]*peer
	byAddr map[netip.Addr]*peer
}

type peer struct {
	admitted
	timer *time.Timer
	// flows are the machine side of each TCP connection for this admission
	// and both sides of each UDP one, closed when it ends (endRun resets the
	// run's TCP side).
	flows map[io.Closer]struct{}
}

func newPeers(outpostID string, self key.NodePublic, passKey func() ed25519.PublicKey, ipcSet func(string) error, logf func(string, ...any)) *peers {
	return &peers{outpostID: outpostID, self: self, passKey: passKey, ipcSet: ipcSet, logf: logf, now: time.Now,
		endRun: func(netip.Addr) {}, byKey: map[key.NodePublic]*peer{}, byAddr: map[netip.Addr]*peer{}}
}

// handle answers a control message from src on host: 'A' once the run is a
// peer, so it starts its handshake at once, or 'N' and the reason.
func (ps *peers) handle(host string, src key.NodePublic, data []byte) []byte {
	if len(data) == 0 || data[0] != 'P' {
		return nil
	}
	now := ps.now()
	a, err := verifyPass(data[1:], ps.passKey(), ps.outpostID, ps.self, src, now)
	if err != nil {
		ps.logf("refused a pass from %s: %v", src.ShortString(), err)
		return []byte("N" + err.Error())
	}
	ps.ipcMu.Lock()
	defer ps.ipcMu.Unlock()
	ps.mu.Lock()
	// WireGuard would move the address to the newer key without a word.
	if h := ps.byAddr[a.address]; h != nil && h.key != src && now.Before(h.exp) {
		ps.mu.Unlock()
		ps.logf("refused run %s's pass: run %s holds %s", a.run, h.run, a.address)
		return []byte(fmt.Sprintf("Nthe address %s is held by another run", a.address))
	}
	flows := map[io.Closer]struct{}{}
	if old := ps.byKey[src]; old != nil {
		// A run presents its pass again when its tunnel went quiet; its
		// connections stay.
		flows, old.flows = old.flows, nil
		ps.forgetLocked(old)
	}
	var ended []io.Closer
	expired := ps.byAddr[a.address]
	if expired != nil {
		ended = ps.forgetLocked(expired)
	}
	ps.gen++
	a.gen = ps.gen
	p := &peer{admitted: a, flows: flows}
	p.timer = time.AfterFunc(a.exp.Sub(now), func() { ps.remove(p, "its pass expired") })
	ps.byKey[src], ps.byAddr[a.address] = p, p
	ps.mu.Unlock()

	if expired != nil {
		ps.endRun(expired.address)
		closeAll(ended)
		ps.unpeer(expired, "its pass expired")
	}
	ep := relayEndpoint{host: host, key: src}
	err = ps.ipcSet(fmt.Sprintf("public_key=%s\nreplace_allowed_ips=true\nallowed_ip=%s/32\nendpoint=%s\n",
		wgHex(src), a.address, ep.DstToString()))
	if err != nil {
		ps.mu.Lock()
		ended = ps.forgetLocked(p)
		ps.mu.Unlock()
		ps.endRun(a.address)
		closeAll(ended)
		ps.logf("could not add run %s as a peer: %v", a.run, err)
		return []byte("Nthe outpost could not add the run: " + err.Error())
	}
	ps.logf("admitted run %s at %s until %s", a.run, a.address, a.exp.UTC().Format(time.RFC3339))
	return []byte("A")
}

// gone removes the peer a relay reports gone: its job ended.
func (ps *peers) gone(k key.NodePublic) {
	ps.mu.Lock()
	p := ps.byKey[k]
	ps.mu.Unlock()
	if p != nil {
		ps.remove(p, "it left the relays")
	}
}

// remove ends p's admission, unless a newer one replaced it.
func (ps *peers) remove(p *peer, why string) {
	ps.ipcMu.Lock()
	defer ps.ipcMu.Unlock()
	ps.mu.Lock()
	if ps.byKey[p.key] != p {
		ps.mu.Unlock()
		return
	}
	flows := ps.forgetLocked(p)
	ps.mu.Unlock()
	ps.endRun(p.address)
	closeAll(flows)
	ps.unpeer(p, why)
}

// forgetLocked drops p from the maps and hands back its flows to close.
func (ps *peers) forgetLocked(p *peer) []io.Closer {
	p.timer.Stop()
	if ps.byKey[p.key] == p {
		delete(ps.byKey, p.key)
	}
	if ps.byAddr[p.address] == p {
		delete(ps.byAddr, p.address)
	}
	flows := make([]io.Closer, 0, len(p.flows))
	for c := range p.flows {
		flows = append(flows, c)
	}
	p.flows = nil
	return flows
}

// unpeer takes p's key out of WireGuard; the caller holds ipcMu.
func (ps *peers) unpeer(p *peer, why string) {
	if err := ps.ipcSet(fmt.Sprintf("public_key=%s\nremove=true\n", wgHex(p.key))); err != nil {
		ps.logf("could not remove run %s: %v", p.run, err)
		return
	}
	ps.logf("removed run %s (%s): %s", p.run, p.address, why)
}

// pass answers the pass of the run at addr, the source of a packet:
// WireGuard lets a peer send only from its own address.
func (ps *peers) pass(addr netip.Addr) (admitted, bool) {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	p := ps.byAddr[addr]
	if p == nil || !ps.now().Before(p.exp) {
		return admitted{}, false
	}
	return p.admitted, true
}

// track holds conns as a flow of the admission a, closed when it ends. It
// is false when a already ended, and the caller closes them.
func (ps *peers) track(a admitted, conns ...io.Closer) (untrack func(), ok bool) {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	p := ps.byKey[a.key]
	if p == nil || p.gen != a.gen {
		return nil, false
	}
	for _, c := range conns {
		p.flows[c] = struct{}{}
	}
	return func() {
		ps.mu.Lock()
		defer ps.mu.Unlock()
		for _, c := range conns {
			delete(p.flows, c)
		}
	}, true
}

func (ps *peers) stop() {
	ps.mu.Lock()
	var flows []io.Closer
	for _, p := range ps.byKey {
		flows = append(flows, ps.forgetLocked(p)...)
	}
	clear(ps.byAddr)
	ps.mu.Unlock()
	closeAll(flows)
}

func closeAll(cs []io.Closer) {
	for _, c := range cs {
		_ = c.Close()
	}
}
