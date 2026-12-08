package outpost

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"net"
	"slices"
	"sync"
	"sync/atomic"

	"golang.zx2c4.com/wireguard/device"
	"tailscale.com/types/key"
)

// Network is the outpost's tunnel (claude/design/architecture/outposts.md):
// a connection held to each relay the server names, and WireGuard over them
// into the forwarder, with a peer for each run a pass admitted. It runs only
// while the server names relays, so only while the outpost is confirmed.
type Network struct {
	outpostID string
	priv      key.NodePrivate
	privRaw   []byte
	reach     Reach
	dial      func(context.Context, string) (net.Conn, error)
	logf      func(format string, args ...any)
	// dialTarget replaces the forwarder's dial in a test, which has no
	// private network to reach.
	dialTarget func(ctx context.Context, network, address string) (net.Conn, error)

	passKey atomic.Pointer[ed25519.PublicKey]

	mu     sync.Mutex
	hosts  []string
	relays *relaySet
	peers  *peers
	fwd    *forwarder
	dev    *device.Device
}

// NewNetwork makes the outpost's network, holding nothing until Set names
// relays.
func NewNetwork(cfg *Config, keys *Keys, logf func(string, ...any)) (*Network, error) {
	dial, err := relayDialer(cfg)
	if err != nil {
		return nil, err
	}
	raw := keys.Network.Bytes()
	priv, err := nodePrivate(raw)
	if err != nil {
		return nil, err
	}
	return &Network{outpostID: cfg.OutpostID, priv: priv, privRaw: raw, reach: cfg.Reach, dial: dial, logf: logf}, nil
}

func nodePrivate(raw []byte) (key.NodePrivate, error) {
	var k key.NodePrivate
	err := k.UnmarshalText([]byte("privkey:" + hex.EncodeToString(raw)))
	return k, err
}

// Set applies a report's answer: hold a connection to each of hosts, and
// admit passes signed by passKey. No hosts closes everything.
func (n *Network) Set(hosts []string, passKey string) error {
	n.setPassKey(passKey)
	n.mu.Lock()
	defer n.mu.Unlock()
	if len(hosts) == 0 {
		n.closeLocked()
		return nil
	}
	if n.dev == nil {
		if err := n.startLocked(); err != nil {
			return err
		}
	}
	if !slices.Equal(hosts, n.hosts) {
		n.hosts = slices.Clone(hosts)
		n.relays.set(hosts)
	}
	return nil
}

func (n *Network) setPassKey(s string) {
	b, err := base64.StdEncoding.DecodeString(s)
	if err != nil || len(b) != ed25519.PublicKeySize {
		if s != "" {
			n.logf("Ronja's pass key %q is not an ed25519 public key; no pass is admitted", s)
		}
		n.passKey.Store(nil)
		return
	}
	k := ed25519.PublicKey(b)
	n.passKey.Store(&k)
}

func (n *Network) currentPassKey() ed25519.PublicKey {
	if k := n.passKey.Load(); k != nil {
		return *k
	}
	return nil
}

func (n *Network) startLocked() error {
	n.relays = newRelaySet(n.priv, n.dial, n.logf)
	var dev *device.Device
	n.peers = newPeers(n.outpostID, n.priv.Public(), n.currentPassKey,
		func(cfg string) error { return dev.IpcSet(cfg) }, n.logf)
	fwd, err := newForwarder(n.reach, n.peers, n.logf)
	if err != nil {
		return err
	}
	if n.dialTarget != nil {
		fwd.dial = n.dialTarget
	}
	n.relays.ctrl, n.relays.gone = n.peers.handle, n.peers.gone
	dev = device.NewDevice(fwd.tun, n.relays, &device.Logger{
		Verbosef: device.DiscardLogf,
		Errorf:   func(format string, args ...any) { n.logf("wireguard: "+format, args...) },
	})
	if err := dev.IpcSet("private_key=" + hex.EncodeToString(n.privRaw) + "\n"); err != nil {
		dev.Close()
		return fmt.Errorf("start the tunnel: %w", err)
	}
	if err := dev.Up(); err != nil {
		dev.Close()
		return fmt.Errorf("start the tunnel: %w", err)
	}
	n.fwd, n.dev = fwd, dev
	return nil
}

func (n *Network) closeLocked() {
	if n.dev == nil {
		return
	}
	n.relays.closeAll()
	n.peers.stop()
	n.dev.Close()
	n.relays, n.peers, n.fwd, n.dev, n.hosts = nil, nil, nil, nil, nil
}

// Close drops every relay connection and every run.
func (n *Network) Close() {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.closeLocked()
}

// Tunnels is how many relay connections the outpost holds now.
func (n *Network) Tunnels() int {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.relays == nil {
		return 0
	}
	return n.relays.held()
}

// Relays is each relay the outpost was told to hold and whether it does.
func (n *Network) Relays() []RelayNote {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.relays == nil {
		return nil
	}
	return n.relays.notes()
}
