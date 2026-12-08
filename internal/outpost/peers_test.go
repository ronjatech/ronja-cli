package outpost

import (
	"crypto/ed25519"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"

	"tailscale.com/types/key"
)

var runAddr = netip.MustParseAddr("198.19.0.10")

// admit presents run's pass to ps and wants it admitted; it returns the
// message, to present again.
func admit(t *testing.T, ps *peers, tp testPasses, run key.NodePublic) []byte {
	t.Helper()
	msg := append([]byte("P"), signTestPass(t, tp.priv, tp.pass(run, runAddr.String(), nil))...)
	if got := ps.handle("relay-a", run, msg); string(got) != "A" {
		t.Fatalf("a valid pass got %q", got)
	}
	return msg
}

func testPeers(t *testing.T, ipcSet func(string) error) (*peers, testPasses) {
	outpost := key.NewNode().Public()
	tp := newTestPasses(t, outpost)
	return newPeers("outpost-1", outpost, func() ed25519.PublicKey { return tp.pub }, ipcSet, t.Logf), tp
}

// Removing a peer waits for its receiver, which may be forwarding a UDP
// packet that needs the peer table.
func TestARemovalDoesNotWaitOnThePacketPath(t *testing.T) {
	var ps *peers
	ps, tp := testPeers(t, func(cfg string) error {
		if strings.Contains(cfg, "remove=true") {
			// wireguard-go's Peer.Stop waits for the receiver.
			received := make(chan struct{})
			go func() { ps.pass(runAddr); close(received) }()
			<-received
		}
		return nil
	})
	run := key.NewNode().Public()
	admit(t, ps, tp, run)
	done := make(chan struct{})
	go func() { ps.gone(run); close(done) }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("the removal waits on the packet path, which waits on the removal")
	}
}

func TestARunRemovedAndAdmittedAgainStaysAPeer(t *testing.T) {
	stillAPeer := func(t *testing.T, ps *peers, dev *fakeDevice, run key.NodePublic) {
		t.Helper()
		if _, ok := ps.pass(runAddr); !ok {
			t.Error("the run is not admitted")
		}
		if !dev.has(run) {
			t.Error("the run is not a WireGuard peer")
		}
	}

	t.Run("admitted again while the removal is in WireGuard", func(t *testing.T) {
		dev := &fakeDevice{}
		entered, release := make(chan struct{}), make(chan struct{})
		var once sync.Once
		ps, tp := testPeers(t, func(cfg string) error {
			if strings.Contains(cfg, "remove=true") {
				once.Do(func() { close(entered); <-release })
			}
			return dev.ipcSet(cfg)
		})
		run := key.NewNode().Public()
		msg := admit(t, ps, tp, run)
		removed := make(chan struct{})
		go func() { ps.gone(run); close(removed) }()
		<-entered
		again := make(chan string, 1)
		go func() { again <- string(ps.handle("relay-a", run, msg)) }()
		time.Sleep(50 * time.Millisecond)
		close(release)
		<-removed
		if got := <-again; got != "A" {
			t.Fatalf("the pass presented again got %q", got)
		}
		stillAPeer(t, ps, dev, run)
	})

	t.Run("a late removal of the first admission", func(t *testing.T) {
		dev := &fakeDevice{}
		ps, tp := testPeers(t, dev.ipcSet)
		run := key.NewNode().Public()
		admit(t, ps, tp, run)
		ps.mu.Lock()
		first := ps.byKey[run]
		ps.mu.Unlock()
		admit(t, ps, tp, run)
		ps.remove(first, "a late removal")
		stillAPeer(t, ps, dev, run)
	})
}
