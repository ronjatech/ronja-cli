package outpost

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.zx2c4.com/wireguard/tun"
	"gvisor.dev/gvisor/pkg/buffer"
	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/adapters/gonet"
	"gvisor.dev/gvisor/pkg/tcpip/header"
	"gvisor.dev/gvisor/pkg/tcpip/link/channel"
	"gvisor.dev/gvisor/pkg/tcpip/network/ipv4"
	"gvisor.dev/gvisor/pkg/tcpip/stack"
	"gvisor.dev/gvisor/pkg/tcpip/transport/tcp"
	"gvisor.dev/gvisor/pkg/tcpip/transport/udp"
	"gvisor.dev/gvisor/pkg/waiter"
)

const (
	tunnelMTU  = 1280
	dialBudget = 10 * time.Second
	udpIdle    = time.Minute
	dnsIdle    = 10 * time.Second
)

// rule is one line of a list: a range, its protocol, and its ports (every
// port when empty).
type rule struct {
	pfx   netip.Prefix
	proto string
	ports []int
}

func compileRanges(rs []Range) ([]rule, error) {
	out := make([]rule, 0, len(rs))
	for _, r := range rs {
		p, err := netip.ParsePrefix(r.CIDR)
		if err != nil || !p.Addr().Is4() {
			return nil, fmt.Errorf("%q is not an IPv4 range", r.CIDR)
		}
		proto := r.Protocol
		if proto == "" {
			proto = "tcp"
		}
		if proto != "tcp" && proto != "udp" {
			return nil, fmt.Errorf("%s: protocol %q is not tcp or udp", r.CIDR, r.Protocol)
		}
		out = append(out, rule{pfx: p.Masked(), proto: proto, ports: r.Ports})
	}
	return out, nil
}

// machineRules is the machine's own list; every private address is each
// private range, every port, both protocols.
func machineRules(r Reach) ([]rule, error) {
	if !r.All {
		return compileRanges(r.Ranges)
	}
	var out []rule
	for _, p := range privateRanges {
		out = append(out, rule{pfx: p, proto: "tcp"}, rule{pfx: p, proto: "udp"})
	}
	return out, nil
}

func allows(rules []rule, proto string, ip netip.Addr, port uint16) bool {
	for _, r := range rules {
		if r.proto == proto && r.pfx.Contains(ip) && (len(r.ports) == 0 || slices.Contains(r.ports, int(port))) {
			return true
		}
	}
	return false
}

// underSuffix reports whether name is one of suffixes or a name under one.
func underSuffix(name string, suffixes []string) bool {
	n := strings.ToLower(strings.TrimSuffix(name, "."))
	for _, s := range suffixes {
		s = strings.ToLower(strings.Trim(s, "."))
		if s != "" && (n == s || strings.HasSuffix(n, "."+s)) {
			return true
		}
	}
	return false
}

// forwarder is the outpost's end of the tunnel: a user-space network stack
// that takes every run's packets and opens ordinary connections from this
// machine for those both lists allow, the machine's own and the run's pass.
type forwarder struct {
	machine    []rule
	machineAll bool
	machineDNS []string
	pass       func(netip.Addr) (admitted, bool)
	track      func(admitted, ...io.Closer) (untrack func(), ok bool)
	dial       func(ctx context.Context, network, address string) (net.Conn, error)
	lookup     func(ctx context.Context, host string) ([]netip.Addr, error)
	logf       func(format string, args ...any)
	debugf     func(format string, args ...any)

	st  *stack.Stack
	tun *nsTun

	mu      sync.Mutex
	refused map[string]time.Time
}

func newForwarder(reach Reach, ps *peers, logf func(string, ...any)) (*forwarder, error) {
	machine, err := machineRules(reach)
	if err != nil {
		return nil, fmt.Errorf("this machine's list: %w", err)
	}
	f := &forwarder{
		machine: machine, machineAll: reach.All, machineDNS: reach.DNS, pass: ps.pass, track: ps.track, logf: logf,
		dial: (&net.Dialer{}).DialContext,
		lookup: func(ctx context.Context, host string) ([]netip.Addr, error) {
			return net.DefaultResolver.LookupNetIP(ctx, "ip4", host)
		},
		refused: map[string]time.Time{},
	}
	f.st = stack.New(stack.Options{
		NetworkProtocols:   []stack.NetworkProtocolFactory{ipv4.NewProtocol},
		TransportProtocols: []stack.TransportProtocolFactory{tcp.NewProtocol, udp.NewProtocol},
	})
	sack := tcpip.TCPSACKEnabled(true)
	f.st.SetTransportProtocolOption(tcp.ProtocolNumber, &sack)
	ep := channel.New(1024, tunnelMTU, "")
	f.tun = &nsTun{ep: ep, st: f.st, events: make(chan tun.Event, 1), in: make(chan *buffer.View, 1024)}
	f.tun.notify = ep.AddNotify(f.tun)
	if e := f.st.CreateNIC(1, ep); e != nil {
		return nil, fmt.Errorf("make the network stack: %v", e)
	}
	f.st.AddProtocolAddress(1, tcpip.ProtocolAddress{Protocol: ipv4.ProtocolNumber,
		AddressWithPrefix: tcpip.AddrFromSlice(innerAddr.AsSlice()).WithPrefix()}, stack.AddressProperties{})
	// Promiscuous and spoofing: the stack takes packets for any address and
	// answers as that address, so a run reaches 10.20.0.14 itself.
	f.st.SetPromiscuousMode(1, true)
	f.st.SetSpoofing(1, true)
	f.st.AddRoute(tcpip.Route{Destination: header.IPv4EmptySubnet, NIC: 1})
	f.st.SetTransportProtocolHandler(tcp.ProtocolNumber, tcp.NewForwarder(f.st, 0, 1024, f.forwardTCP).HandlePacket)
	f.st.SetTransportProtocolHandler(udp.ProtocolNumber, udp.NewForwarder(f.st, f.forwardUDP).HandlePacket)
	ps.endRun = f.endRun
	f.tun.events <- tun.EventUp
	return f, nil
}

// refusal is why a run may not reach dst:port over proto, or "" and the
// run's pass.
func (f *forwarder) refusal(src netip.Addr, proto string, dst netip.Addr, port uint16) (string, admitted) {
	p, ok := f.pass(src)
	switch {
	case !ok:
		return "no pass holds " + src.String(), p
	case !allows(f.machine, proto, dst, port):
		return "not on this machine's list", p
	case !allows(p.ranges, proto, dst, port):
		return fmt.Sprintf("not on run %s's pass", p.run), p
	}
	return "", p
}

// noteRefused logs a refused connection once a minute per source and target,
// so a client that retries does not flood the log.
func (f *forwarder) noteRefused(src netip.Addr, proto string, dst netip.Addr, port uint16, why string) {
	k := fmt.Sprintf("%s %s %s", src, proto, netip.AddrPortFrom(dst, port))
	now := time.Now()
	f.mu.Lock()
	last, seen := f.refused[k]
	if len(f.refused) > 4096 {
		clear(f.refused)
	}
	if !seen || now.Sub(last) > time.Minute {
		f.refused[k] = now
	}
	f.mu.Unlock()
	if !seen || now.Sub(last) > time.Minute {
		f.logf("refused %s to %s from %s: %s", proto, netip.AddrPortFrom(dst, port), src, why)
	}
}

func addrOf(a tcpip.Address) netip.Addr {
	ip, _ := netip.AddrFromSlice(a.AsSlice())
	return ip
}

func (f *forwarder) forwardTCP(r *tcp.ForwarderRequest) {
	id := r.ID()
	src, dst := addrOf(id.RemoteAddress), addrOf(id.LocalAddress)
	why, p := f.refusal(src, "tcp", dst, id.LocalPort)
	if why != "" {
		f.noteRefused(src, "tcp", dst, id.LocalPort, why)
		r.Complete(true)
		return
	}
	target := netip.AddrPortFrom(dst, id.LocalPort).String()
	ctx, cancel := context.WithTimeout(context.Background(), dialBudget)
	out, err := f.dial(ctx, "tcp", target)
	cancel()
	if err != nil {
		f.logf("could not reach tcp %s for %s: %v", target, src, err)
		r.Complete(true)
		return
	}
	// Only the machine side is a flow: endRun resets the run side.
	untrack, ok := f.track(p, out)
	if !ok {
		out.Close()
		r.Complete(true)
		return
	}
	var wq waiter.Queue
	ep, terr := r.CreateEndpoint(&wq)
	if terr != nil {
		untrack()
		out.Close()
		r.Complete(true)
		return
	}
	r.Complete(false)
	// A run that vanishes without a word still lets go of the connection.
	ep.SocketOptions().SetKeepAlive(true)
	idle, interval := tcpip.KeepaliveIdleOption(60*time.Second), tcpip.KeepaliveIntervalOption(15*time.Second)
	_ = ep.SetSockOpt(&idle)
	_ = ep.SetSockOpt(&interval)
	_ = ep.SetSockOptInt(tcpip.KeepaliveCountOption, 4)
	in := gonet.NewTCPConn(&wq, ep)
	f.debug("run %s → tcp %s opened", p.run, target)
	go func() {
		defer untrack()
		sent, received := splice(in, out)
		f.debug("run %s → tcp %s closed: %d bytes sent, %d received", p.run, target, sent, received)
	}()
}

// endRun aborts every TCP endpoint with the run at addr, handshaking and
// closing ones included: a gone run acknowledges nothing, so anything polite
// keeps resending into the tunnel and crosses the handshake of the next run
// admitted at addr.
func (f *forwarder) endRun(addr netip.Addr) {
	for _, e := range f.st.RegisteredEndpoints() {
		ep, ok := e.(*tcp.Endpoint)
		if ok && addrOf(ep.Info().(*stack.TransportEndpointInfo).ID.RemoteAddress) == addr {
			ep.Abort()
		}
	}
}

func (f *forwarder) debug(format string, args ...any) {
	if f.debugf != nil {
		f.debugf(format, args...)
	}
}

func (f *forwarder) forwardUDP(r *udp.ForwarderRequest) bool {
	id := r.ID()
	src, dst := addrOf(id.RemoteAddress), addrOf(id.LocalAddress)
	isDNS := dst == innerAddr && id.LocalPort == 53
	var why string
	var p admitted
	if isDNS {
		if _, ok := f.pass(src); !ok {
			why = "no pass holds " + src.String()
		}
	} else {
		why, p = f.refusal(src, "udp", dst, id.LocalPort)
	}
	if why != "" {
		f.noteRefused(src, "udp", dst, id.LocalPort, why)
		return true
	}
	var wq waiter.Queue
	ep, terr := r.CreateEndpoint(&wq)
	if terr != nil {
		return true
	}
	in := gonet.NewUDPConn(&wq, ep)
	if isDNS {
		go f.serveDNS(in, src)
	} else {
		go f.relayUDP(in, p, src, netip.AddrPortFrom(dst, id.LocalPort).String())
	}
	return true
}

// splice copies both ways until both end, and answers the bytes each way.
func splice(a, b net.Conn) (aToB, bToA int64) {
	done := make(chan struct{}, 2)
	cp := func(dst, src net.Conn, n *int64) {
		*n, _ = io.Copy(dst, src)
		if c, ok := dst.(interface{ CloseWrite() error }); ok {
			_ = c.CloseWrite()
		}
		done <- struct{}{}
	}
	go cp(b, a, &aToB)
	go cp(a, b, &bToA)
	<-done
	<-done
	a.Close()
	b.Close()
	return aToB, bToA
}

func (f *forwarder) relayUDP(in *gonet.UDPConn, p admitted, src netip.Addr, target string) {
	ctx, cancel := context.WithTimeout(context.Background(), dialBudget)
	out, err := f.dial(ctx, "udp", target)
	cancel()
	if err != nil {
		f.logf("could not reach udp %s for %s: %v", target, src, err)
		in.Close()
		return
	}
	untrack, ok := f.track(p, in, out)
	if !ok {
		in.Close()
		out.Close()
		return
	}
	defer untrack()
	f.debug("run %s → udp %s opened", p.run, target)
	var sent, received int64
	back := make(chan struct{})
	go func() {
		defer close(back)
		buf := make([]byte, 65535)
		for {
			_ = out.SetReadDeadline(time.Now().Add(udpIdle))
			n, err := out.Read(buf)
			if err != nil {
				in.Close()
				return
			}
			m, _ := in.Write(buf[:n])
			received += int64(m)
		}
	}()
	buf := make([]byte, 65535)
	for {
		_ = in.SetReadDeadline(time.Now().Add(udpIdle))
		n, err := in.Read(buf)
		if err != nil {
			out.Close()
			<-back
			f.debug("run %s → udp %s closed: %d bytes sent, %d received", p.run, target, sent, received)
			return
		}
		m, _ := out.Write(buf[:n])
		sent += int64(m)
	}
}

// nsTun is the tun.Device wireguard-go writes the runs' packets to: the
// forwarder's network stack.
type nsTun struct {
	ep     *channel.Endpoint
	st     *stack.Stack
	notify *channel.NotificationHandle
	events chan tun.Event
	in     chan *buffer.View

	// mu orders WriteNotify's send on in against Close closing it.
	mu     sync.Mutex
	closed bool
}

func (t *nsTun) Name() (string, error)    { return "ronja-outpost", nil }
func (t *nsTun) File() *os.File           { return nil }
func (t *nsTun) Events() <-chan tun.Event { return t.events }
func (t *nsTun) MTU() (int, error)        { return tunnelMTU, nil }
func (t *nsTun) BatchSize() int           { return 1 }

func (t *nsTun) Read(bufs [][]byte, sizes []int, off int) (int, error) {
	v, ok := <-t.in
	if !ok {
		return 0, os.ErrClosed
	}
	n, err := v.Read(bufs[0][off:])
	v.Release()
	if err != nil {
		return 0, err
	}
	sizes[0] = n
	return 1, nil
}

// Write hands IPv4 packets to the stack; anything else is dropped.
func (t *nsTun) Write(bufs [][]byte, off int) (int, error) {
	for _, b := range bufs {
		p := b[off:]
		if len(p) == 0 || p[0]>>4 != 4 {
			continue
		}
		pkb := stack.NewPacketBuffer(stack.PacketBufferOptions{Payload: buffer.MakeWithData(p)})
		t.ep.InjectInbound(header.IPv4ProtocolNumber, pkb)
		pkb.DecRef()
	}
	return len(bufs), nil
}

func (t *nsTun) WriteNotify() {
	pkt := t.ep.Read()
	if pkt == nil {
		return
	}
	v := pkt.ToView()
	pkt.DecRef()
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		v.Release()
		return
	}
	t.in <- v
}

func (t *nsTun) Close() error {
	t.mu.Lock()
	t.closed = true
	close(t.in)
	t.mu.Unlock()
	t.st.RemoveNIC(1)
	t.st.Close()
	t.ep.RemoveNotify(t.notify)
	t.ep.Close()
	close(t.events)
	return nil
}
