package outpost

import (
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"net/netip"
	"testing"
	"time"

	"go4.org/mem"
	"golang.zx2c4.com/wireguard/device"
	"golang.zx2c4.com/wireguard/tun/netstack"
	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/header"
	"gvisor.dev/gvisor/pkg/tcpip/stack"
	"gvisor.dev/gvisor/pkg/tcpip/transport/tcp"
	"tailscale.com/disco"
	"tailscale.com/types/key"
)

// lanServer echoes on a local port, standing for a system on the LAN, and
// reports each connection's end on ended.
func lanServer(t *testing.T) (port uint16, ended <-chan struct{}) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	ch := make(chan struct{}, 16)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() { _, _ = io.Copy(c, c); c.Close(); ch <- struct{}{} }()
		}
	}()
	return uint16(ln.Addr().(*net.TCPAddr).Port), ch
}

// tunnelFixture is an outpost holding a real relay, and a job on that relay
// with its own WireGuard device on a user-space stack at 198.19.0.10. Every
// connection the forwarder makes lands on the LAN server at target, so only
// the rule check stands between a refused port and an answer. Each prep
// changes the outpost's network before it starts.
type tunnelFixture struct {
	n          *Network
	tp         testPasses
	host       string
	outpostKey key.NodePublic
	jobRaw     []byte
	jobKey     key.NodePublic
	job        *relaySet
	jdev       *device.Device
	tnet       *netstack.Net
	answers    chan string
}

func newTunnelFixture(t *testing.T, ws bool, reach Reach, target uint16, prep ...func(*Network)) *tunnelFixture {
	t.Helper()
	fx := &tunnelFixture{host: "relay-a.test", answers: make(chan string, 4)}
	dial := newRelayFixture(t, ws, fx.host).dial
	n, keys := testNetwork(t, reach, dial)
	n.dialTarget = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, fmt.Sprintf("127.0.0.1:%d", target))
	}
	for _, p := range prep {
		p(n)
	}
	fx.n = n
	fx.outpostKey = key.NodePublicFromRaw32(mem.B(keys.Network.PublicKey().Bytes()))
	fx.tp = newTestPasses(t, fx.outpostKey)
	if err := n.Set([]string{fx.host}, base64.StdEncoding.EncodeToString(fx.tp.pub)); err != nil {
		t.Fatal(err)
	}
	eventually(t, 5*time.Second, func() bool { return n.Tunnels() == 1 }, "the outpost holds the relay")

	jobRaw, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	jobKey, err := nodePrivate(jobRaw.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	fx.jobRaw, fx.jobKey = jobRaw.Bytes(), jobKey.Public()
	fx.job = newRelaySet(jobKey, dial, t.Logf)
	fx.job.ctrl = func(_ string, _ key.NodePublic, d []byte) []byte { fx.answers <- string(d); return nil }
	fx.job.set([]string{fx.host})
	t.Cleanup(fx.job.closeAll)
	eventually(t, 5*time.Second, func() bool { return fx.job.held() == 1 }, "the job holds the relay")

	tdev, tnet, err := netstack.CreateNetTUN([]netip.Addr{netip.MustParseAddr("198.19.0.10")}, nil, tunnelMTU)
	if err != nil {
		t.Fatal(err)
	}
	fx.tnet = tnet
	fx.jdev = device.NewDevice(tdev, fx.job, device.NewLogger(device.LogLevelSilent, ""))
	t.Cleanup(fx.jdev.Close)
	if err := fx.jdev.IpcSet("private_key=" + hex.EncodeToString(fx.jobRaw) + "\n"); err != nil {
		t.Fatal(err)
	}
	fx.peerWithOutpost(t)
	if err := fx.jdev.Up(); err != nil {
		t.Fatal(err)
	}
	return fx
}

// peerWithOutpost makes the outpost the job's peer afresh, with no session,
// so its next packet starts a handshake.
func (fx *tunnelFixture) peerWithOutpost(t *testing.T) {
	t.Helper()
	if err := fx.jdev.IpcSet(fmt.Sprintf("public_key=%s\nremove=true\npublic_key=%s\nallowed_ip=10.20.0.0/24\nallowed_ip=198.19.0.1/32\nendpoint=%s\n",
		wgHex(fx.outpostKey), wgHex(fx.outpostKey), relayEndpoint{host: fx.host, key: fx.outpostKey}.DstToString())); err != nil {
		t.Fatal(err)
	}
}

// present sends the job's pass, for ranges, and wants it admitted.
func (fx *tunnelFixture) present(t *testing.T, ranges []Range) {
	t.Helper()
	pass := signTestPass(t, fx.tp.priv, fx.tp.pass(fx.jobKey, "198.19.0.10", func(p *Pass) { p.Ranges = ranges }))
	if err := fx.job.send(relayEndpoint{host: fx.host, key: fx.outpostKey}, append([]byte("P"), pass...)); err != nil {
		t.Fatal(err)
	}
	select {
	case a := <-fx.answers:
		if a != "A" {
			t.Fatalf("the outpost answered the pass with %q", a)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no answer to the pass")
	}
}

func (fx *tunnelFixture) dialTCP(p uint16) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return fx.tnet.DialContextTCPAddrPort(ctx, netip.AddrPortFrom(netip.MustParseAddr("10.20.0.14"), p))
}

func echoes(t *testing.T, c net.Conn) {
	t.Helper()
	if _, err := c.Write([]byte("ping")); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 4)
	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.ReadFull(c, buf); err != nil || string(buf) != "ping" {
		t.Fatalf("echo through the tunnel: %q, %v", buf, err)
	}
}

// A run joins through a real relay with its pass and reaches what both lists
// allow; everything else is reset.
func TestARunReachesOnlyWhatBothListsAllow(t *testing.T) {
	overBothTransports(t, aRunReachesOnlyWhatBothListsAllow)
}

func aRunReachesOnlyWhatBothListsAllow(t *testing.T, ws bool) {
	port, _ := lanServer(t)
	machinePort, passPort := port+1, port+2
	fx := newTunnelFixture(t, ws, Reach{Ranges: []Range{{CIDR: "10.20.0.0/24", Ports: []int{int(port), int(machinePort)}}}}, port)
	fx.present(t, []Range{{CIDR: "10.20.0.0/24", Ports: []int{int(port), int(passPort)}}})

	c, err := fx.dialTCP(port)
	if err != nil {
		t.Fatalf("a port both lists allow: %v", err)
	}
	echoes(t, c)
	c.Close()
	for _, p := range []uint16{machinePort, passPort} {
		if c, err := fx.dialTCP(p); err == nil {
			c.Close()
			t.Fatalf("port %d, on only one list, was forwarded", p)
		}
	}

	// The job leaves the relay: the outpost drops the peer.
	fx.job.closeAll()
	eventually(t, 5*time.Second, func() bool {
		_, ok := fx.n.peers.pass(netip.MustParseAddr("198.19.0.10"))
		return !ok
	}, "the outpost removes a run the relay reports gone")
}

// A run's connections end with its admission, so a killed run holds no LAN
// session open, and a late removal of an ended admission leaves the next
// one's connections alone.
func TestARunsConnectionsEndWithIt(t *testing.T) {
	port, ended := lanServer(t)
	ranges := []Range{{CIDR: "10.20.0.0/24", Ports: []int{int(port)}}}
	fx := newTunnelFixture(t, false, Reach{Ranges: ranges}, port)
	fx.present(t, ranges)
	c, err := fx.dialTCP(port)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	echoes(t, c)

	fx.n.peers.mu.Lock()
	first := fx.n.peers.byKey[fx.jobKey]
	fx.n.peers.mu.Unlock()
	fx.n.peers.remove(first, "the test removed it")
	select {
	case <-ended:
	case <-time.After(time.Second):
		t.Fatal("the LAN connection is open a second after the run was removed")
	}

	fx.peerWithOutpost(t)
	fx.present(t, ranges)
	c2, err := fx.dialTCP(port)
	if err != nil {
		t.Fatal(err)
	}
	defer c2.Close()
	echoes(t, c2)
	fx.n.peers.remove(first, "a late removal")
	echoes(t, c2)
	select {
	case <-ended:
		t.Fatal("a late removal of the first admission closed the second's connection")
	default:
	}
}

// A relay that does not hold a key answers a message to it with PeerGone
// NotHere; the run may hold another relay, so the outpost keeps it.
func TestANotHereLeavesThePeer(t *testing.T) {
	host, dial := testRelay(t)
	n, keys := testNetwork(t, Reach{All: true}, dial)
	tp := newTestPasses(t, key.NodePublicFromRaw32(mem.B(keys.Network.PublicKey().Bytes())))
	if err := n.Set([]string{host}, base64.StdEncoding.EncodeToString(tp.pub)); err != nil {
		t.Fatal(err)
	}
	eventually(t, 5*time.Second, func() bool { return n.Tunnels() == 1 }, "the outpost holds the relay")
	run := key.NewNode().Public()
	admit(t, n.peers, tp, run)

	// The relay answers only a message shaped like Tailscale's disco.
	if err := n.relays.send(relayEndpoint{host: host, key: run}, append([]byte(disco.Magic), make([]byte, 32+disco.NonceLen)...)); err != nil {
		t.Fatal(err)
	}
	time.Sleep(time.Second)
	if _, ok := n.peers.pass(runAddr); !ok {
		t.Fatal("a NotHere from one relay removed the run")
	}
}

// An ended admission leaves nothing of the run in the outpost's stack, so no
// stale packet reaches the tunnel and crosses the handshake of the run let in
// again at that address. A flow the run closed just before it exited is no
// longer tracked, but still waits for the run's last acknowledgement.
func TestAnEndedRunLeavesNoConnectionInTheTunnel(t *testing.T) {
	for _, untracked := range []bool{false, true} {
		name := "an open flow"
		if untracked {
			name = "a flow the outpost no longer tracks"
		}
		t.Run(name, func(t *testing.T) {
			port, _ := lanServer(t)
			ranges := []Range{{CIDR: "10.20.0.0/24", Ports: []int{int(port)}}}
			fx := newTunnelFixture(t, false, Reach{Ranges: ranges}, port)
			fx.present(t, ranges)
			c, err := fx.dialTCP(port)
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			echoes(t, c)

			fx.n.peers.mu.Lock()
			p := fx.n.peers.byKey[fx.jobKey]
			if untracked {
				clear(p.flows)
			}
			fx.n.peers.mu.Unlock()
			fx.n.peers.remove(p, "the test removed it")
			leavesNothingOfTheRun(t, fx.n.fwd.st)
		})
	}
	t.Run("a connection still in its handshake", func(t *testing.T) {
		port, ended := lanServer(t)
		ranges := []Range{{CIDR: "10.20.0.0/24", Ports: []int{int(port)}}}
		fx := newTunnelFixture(t, false, Reach{Ranges: ranges}, port)
		fx.present(t, ranges)
		// The run's stack would answer the outpost's SYN-ACK with a reset;
		// without the outpost as a peer it never hears it.
		fx.jdev.RemoveAllPeers()
		if _, err := fx.n.fwd.tun.Write([][]byte{synFromRun(port)}, 0); err != nil {
			t.Fatal(err)
		}

		st := fx.n.fwd.st
		eventually(t, 5*time.Second, func() bool {
			for _, e := range st.RegisteredEndpoints() {
				if ep, ok := e.(*tcp.Endpoint); ok && tcp.EndpointState(ep.State()) == tcp.StateSynRecv &&
					addrOf(ep.Info().(*stack.TransportEndpointInfo).ID.RemoteAddress) == runAddr {
					return true
				}
			}
			return false
		}, "the outpost answers the run's SYN")
		fx.n.peers.mu.Lock()
		p := fx.n.peers.byKey[fx.jobKey]
		fx.n.peers.mu.Unlock()
		fx.n.peers.remove(p, "the test removed it")

		select {
		case <-ended:
		case <-time.After(time.Second):
			t.Fatal("the outpost's connection to the LAN outlived the run")
		}
		leavesNothingOfTheRun(t, st)
	})
}

// leavesNothingOfTheRun wants no endpoint with the run left in st within a
// second, and no resend from st over the next.
func leavesNothingOfTheRun(t *testing.T, st *stack.Stack) {
	t.Helper()
	eventually(t, time.Second, func() bool {
		for _, e := range st.RegisteredEndpoints() {
			if ep, ok := e.(*tcp.Endpoint); ok && addrOf(ep.Info().(*stack.TransportEndpointInfo).ID.RemoteAddress) == runAddr {
				return false
			}
		}
		return true
	}, "no connection with the ended run is left in the outpost's stack")
	before := st.Stats().TCP.Retransmits.Value()
	time.Sleep(time.Second)
	if n := st.Stats().TCP.Retransmits.Value() - before; n != 0 {
		t.Fatalf("the outpost resent %d segments into the tunnel after the run ended", n)
	}
}

// synFromRun is a TCP SYN from the run to 10.20.0.14:port, as an IPv4 packet.
func synFromRun(port uint16) []byte {
	b := make([]byte, header.IPv4MinimumSize+header.TCPMinimumSize)
	src, to := tcpip.AddrFromSlice(runAddr.AsSlice()), tcpip.AddrFrom4([4]byte{10, 20, 0, 14})
	ip := header.IPv4(b)
	ip.Encode(&header.IPv4Fields{TotalLength: uint16(len(b)), TTL: 64, Protocol: uint8(header.TCPProtocolNumber), SrcAddr: src, DstAddr: to})
	ip.SetChecksum(^ip.CalculateChecksum())
	seg := header.TCP(b[header.IPv4MinimumSize:])
	seg.Encode(&header.TCPFields{SrcPort: 40000, DstPort: port, SeqNum: 1, DataOffset: header.TCPMinimumSize, Flags: header.TCPFlagSyn, WindowSize: 65535})
	seg.SetChecksum(^seg.CalculateChecksum(header.PseudoHeaderChecksum(header.TCPProtocolNumber, src, to, header.TCPMinimumSize)))
	return b
}
