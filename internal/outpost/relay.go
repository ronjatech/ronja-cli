package outpost

import (
	"bufio"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	"go4.org/mem"
	"golang.zx2c4.com/wireguard/conn"
	"tailscale.com/derp"
	"tailscale.com/types/key"
	"tailscale.com/types/logger"
)

const (
	relayKeepalive  = 25 * time.Second
	relayRedialMin  = time.Second
	relayRedialMax  = time.Minute
	relayDialBudget = 15 * time.Second
)

// RelayNote is one relay the outpost was told to hold, as status prints it.
type RelayNote struct {
	Host  string `json:"host"`
	Held  bool   `json:"held"`
	Error string `json:"error,omitempty"`
}

// relaySet holds a DERP connection to each relay the server names, and is
// wireguard-go's conn.Bind over them: an endpoint is a relay and a key.
// Messages that are not WireGuard's go to ctrl, which may answer.
//
// Each dial asks for DERP's own upgrade first and falls back to DERP over a
// WebSocket, which tailscale.com v1.96 offers only behind a debug build tag
// and not on Windows, for a proxy that refuses the upgrade.
type relaySet struct {
	priv key.NodePrivate
	dial func(ctx context.Context, host string) (net.Conn, error)
	logf func(format string, args ...any)
	ctrl func(host string, src key.NodePublic, data []byte) []byte
	gone func(peer key.NodePublic)

	in chan received

	mu     sync.Mutex
	conns  map[string]*relayConn
	closed chan struct{}
}

type received struct {
	ep   relayEndpoint
	data []byte
}

type relayConn struct {
	host string
	// c is set while the relay holds this outpost's key: from its server
	// info, which it sends only after admitting the key, until the
	// connection breaks.
	c    atomic.Pointer[derp.Client]
	stop context.CancelFunc
	err  atomic.Pointer[string]
}

func (rc *relayConn) held() bool { return rc.c.Load() != nil }

func newRelaySet(priv key.NodePrivate, dial func(context.Context, string) (net.Conn, error), logf func(string, ...any)) *relaySet {
	closed := make(chan struct{})
	close(closed)
	return &relaySet{priv: priv, dial: dial, logf: logf, in: make(chan received, 1024), conns: map[string]*relayConn{}, closed: closed}
}

// set holds a connection to each of hosts and drops the others.
func (s *relaySet) set(hosts []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for h, rc := range s.conns {
		if !slices.Contains(hosts, h) {
			rc.stop()
			delete(s.conns, h)
			if hosts != nil {
				s.logf("relay %s: no longer named by Ronja; closed", h)
			}
		}
	}
	for _, h := range hosts {
		if _, ok := s.conns[h]; ok {
			continue
		}
		ctx, stop := context.WithCancel(context.Background())
		rc := &relayConn{host: h, stop: stop}
		s.conns[h] = rc
		go s.hold(ctx, rc)
		go s.keepalive(ctx, rc)
	}
}

func (s *relaySet) closeAll() { s.set(nil) }

func (s *relaySet) held() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, rc := range s.conns {
		if rc.held() {
			n++
		}
	}
	return n
}

func (s *relaySet) notes() []RelayNote {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []RelayNote
	for h, rc := range s.conns {
		n := RelayNote{Host: h, Held: rc.held()}
		if e := rc.err.Load(); e != nil && !n.Held {
			n.Error = *e
		}
		out = append(out, n)
	}
	slices.SortFunc(out, func(a, b RelayNote) int { return strings.Compare(a.Host, b.Host) })
	return out
}

// hold keeps rc connected until ctx ends, dialing again with jittered
// backoff. The backoff resets only once the relay admitted the key, so a
// relay that refuses it is asked at most once a minute.
func (s *relaySet) hold(ctx context.Context, rc *relayConn) {
	backoff := relayRedialMin
	for {
		dctx, cancel := context.WithTimeout(ctx, relayDialBudget)
		c, closeConn, err := s.connect(dctx, ctx, rc.host)
		cancel()
		if err == nil {
			err = s.recv(rc, c)
			closeConn()
		}
		if rc.c.Swap(nil) != nil {
			backoff = relayRedialMin
		}
		if ctx.Err() != nil {
			return
		}
		msg := err.Error()
		rc.err.Store(&msg)
		wait := backoff/2 + rand.N(backoff/2+1)
		s.logf("relay %s: %v; dialing again in %s", rc.host, err, wait.Round(time.Second))
		if !sleepCtx(ctx, wait) {
			return
		}
		backoff = min(backoff*2, relayRedialMax)
	}
}

// recv reads c, rc's new connection, until it breaks.
func (s *relaySet) recv(rc *relayConn, c *derp.Client) error {
	for {
		m, err := c.Recv()
		if err != nil {
			return err
		}
		switch m := m.(type) {
		case derp.ServerInfoMessage:
			if rc.c.Swap(c) == nil {
				rc.err.Store(nil)
				s.logf("relay %s: held", rc.host)
			}
		case derp.ReceivedPacket:
			ep := relayEndpoint{host: rc.host, key: m.Source}
			if isWireGuard(m.Data) {
				select {
				case s.in <- received{ep: ep, data: append([]byte(nil), m.Data...)}:
				default:
				}
				continue
			}
			if s.ctrl == nil {
				continue
			}
			if reply := s.ctrl(rc.host, m.Source, m.Data); reply != nil {
				if err := s.send(ep, reply); err != nil {
					s.logf("relay %s: answer %s: %v", rc.host, m.Source.ShortString(), err)
				}
			}
		case derp.PeerGoneMessage:
			// NotHere only says this relay does not hold the key, as after
			// it restarted; the run may be on another.
			if s.gone != nil && m.Reason == derp.PeerGoneReasonDisconnected {
				s.gone(m.Peer)
			}
		}
	}
}

func (s *relaySet) keepalive(ctx context.Context, rc *relayConn) {
	t := time.NewTicker(relayKeepalive)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if c := rc.c.Load(); c != nil {
				_ = c.SendPing([8]byte{'r', 'o', 'n', 'j', 'a'})
			}
		}
	}
}

// send writes b to ep's key on ep's relay, or on another held relay when
// that fails: the relays are meshed, so any of them reaches the key.
func (s *relaySet) send(ep relayEndpoint, b []byte) error {
	s.mu.Lock()
	var first *derp.Client
	if rc := s.conns[ep.host]; rc != nil {
		first = rc.c.Load()
	}
	var others []*derp.Client
	for h, rc := range s.conns {
		if c := rc.c.Load(); h != ep.host && c != nil {
			others = append(others, c)
		}
	}
	s.mu.Unlock()
	err := fmt.Errorf("relay %s is not held", ep.host)
	if first != nil {
		if err = first.Send(ep.key, b); err == nil {
			return nil
		}
	}
	for _, c := range others {
		if c.Send(ep.key, b) == nil {
			return nil
		}
	}
	return err
}

// errUpgradeRefused is a relay connection on which DERP's own upgrade got no
// 101: a proxy that refuses it, or resets the connection before the answer.
var errUpgradeRefused = errors.New("DERP's upgrade was refused")

// connect dials host and speaks DERP to it, until life ends or closeConn is
// called. Only a refused upgrade falls back to a WebSocket, on this same
// dial: a relay that closes the connection after its 101 refused the key,
// and would refuse it the same way over a WebSocket.
func (s *relaySet) connect(ctx, life context.Context, host string) (c *derp.Client, closeConn func(), err error) {
	c, closeConn, err = s.connectDERP(ctx, life, host)
	if !errors.Is(err, errUpgradeRefused) {
		return c, closeConn, err
	}
	c, closeConn, werr := s.connectWebSocket(ctx, life, host)
	if werr != nil {
		return nil, nil, fmt.Errorf("%w; over a WebSocket: %w", err, werr)
	}
	return c, closeConn, nil
}

// connectDERP asks for DERP's own upgrade, as derphttp does over a
// connection that is already TLS (relayDialer).
func (s *relaySet) connectDERP(ctx, life context.Context, host string) (*derp.Client, func(), error) {
	nc, err := s.dial(ctx, host)
	if err != nil {
		return nil, nil, err
	}
	brw := bufio.NewReadWriter(bufio.NewReader(nc), bufio.NewWriter(nc))
	return s.handshake(ctx, life, nc, brw, func() error {
		req, err := http.NewRequest(http.MethodGet, "http://"+host+"/derp", nil)
		if err != nil {
			return err
		}
		req.Header.Set("Upgrade", "DERP")
		req.Header.Set("Connection", "Upgrade")
		if err := req.Write(brw); err != nil {
			return fmt.Errorf("%w: %w", errUpgradeRefused, err)
		}
		if err := brw.Flush(); err != nil {
			return fmt.Errorf("%w: %w", errUpgradeRefused, err)
		}
		resp, err := http.ReadResponse(brw.Reader, req)
		if err != nil {
			return fmt.Errorf("%w: %w", errUpgradeRefused, err)
		}
		if resp.StatusCode != http.StatusSwitchingProtocols {
			b, _ := io.ReadAll(io.LimitReader(resp.Body, 256))
			_ = resp.Body.Close()
			return fmt.Errorf("%w: %s %s", errUpgradeRefused, resp.Status, strings.TrimSpace(string(b)))
		}
		return nil
	})
}

// connectWebSocket is cmd/derper's WebSocket transport: DERP's frames in
// binary messages, subprotocol derp.
func (s *relaySet) connectWebSocket(ctx, life context.Context, host string) (*derp.Client, func(), error) {
	// No proxy here: s.dial reaches the relay through it, already TLS.
	hc := &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) { return s.dial(ctx, host) },
	}}
	ws, _, err := websocket.Dial(ctx, "http://"+host+"/derp", &websocket.DialOptions{
		HTTPClient:      hc,
		Subprotocols:    []string{"derp"},
		CompressionMode: websocket.CompressionDisabled,
	})
	if err != nil {
		return nil, nil, err
	}
	if ws.Subprotocol() != "derp" {
		_ = ws.Close(websocket.StatusPolicyViolation, "the derp subprotocol is needed")
		return nil, nil, fmt.Errorf("the relay did not agree the derp subprotocol")
	}
	nc := websocket.NetConn(life, ws, websocket.MessageBinary)
	brw := bufio.NewReadWriter(bufio.NewReader(nc), bufio.NewWriter(nc))
	return s.handshake(ctx, life, nc, brw, func() error { return nil })
}

// handshake runs upgrade on nc, then DERP's key exchange, within ctx's
// deadline, and returns the client with the function that closes nc, which
// life ending also does.
func (s *relaySet) handshake(ctx, life context.Context, nc net.Conn, brw *bufio.ReadWriter, upgrade func() error) (*derp.Client, func(), error) {
	stop := context.AfterFunc(life, func() { _ = nc.Close() })
	closeConn := func() { stop(); _ = nc.Close() }
	if dl, ok := ctx.Deadline(); ok {
		_ = nc.SetDeadline(dl)
	}
	if err := upgrade(); err != nil {
		closeConn()
		return nil, nil, err
	}
	c, err := derp.NewClient(s.priv, nc, brw, logger.Discard)
	if err != nil {
		closeConn()
		return nil, nil, err
	}
	_ = nc.SetDeadline(time.Time{})
	return c, closeConn, nil
}

// isWireGuard tells a WireGuard message (types 1 to 4, then three zero
// bytes) from a control message.
func isWireGuard(b []byte) bool {
	return len(b) >= 4 && b[0] >= 1 && b[0] <= 4 && b[1] == 0 && b[2] == 0 && b[3] == 0
}

// relayEndpoint is a peer as wireguard-go sees it: its key, through a relay.
type relayEndpoint struct {
	host string
	key  key.NodePublic
}

func (e relayEndpoint) ClearSrc()           {}
func (e relayEndpoint) SrcToString() string { return "" }
func (e relayEndpoint) DstToString() string { return wgHex(e.key) + "@" + e.host }
func (e relayEndpoint) DstToBytes() []byte  { return e.key.AppendTo(nil) }
func (e relayEndpoint) DstIP() netip.Addr   { return netip.Addr{} }
func (e relayEndpoint) SrcIP() netip.Addr   { return netip.Addr{} }

func (s *relaySet) Open(uint16) ([]conn.ReceiveFunc, uint16, error) {
	s.mu.Lock()
	s.closed = make(chan struct{})
	closed := s.closed
	s.mu.Unlock()
	fn := func(packets [][]byte, sizes []int, eps []conn.Endpoint) (int, error) {
		select {
		case <-closed:
			return 0, net.ErrClosed
		case r := <-s.in:
			sizes[0] = copy(packets[0], r.data)
			eps[0] = r.ep
			return 1, nil
		}
	}
	return []conn.ReceiveFunc{fn}, 1, nil
}

// Close stops the receive functions; the relay connections stay, since
// wireguard-go closes and opens its bind again on its own.
func (s *relaySet) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	select {
	case <-s.closed:
	default:
		close(s.closed)
	}
	return nil
}

func (s *relaySet) SetMark(uint32) error { return nil }
func (s *relaySet) BatchSize() int       { return 1 }

func (s *relaySet) Send(bufs [][]byte, ep conn.Endpoint) error {
	e, ok := ep.(relayEndpoint)
	if !ok {
		return conn.ErrWrongEndpointType
	}
	for _, b := range bufs {
		if err := s.send(e, b); err != nil {
			return err
		}
	}
	return nil
}

func (s *relaySet) ParseEndpoint(v string) (conn.Endpoint, error) {
	hexKey, host, ok := strings.Cut(v, "@")
	if !ok {
		return nil, fmt.Errorf("endpoint %q is not <key>@<relay>", v)
	}
	raw, err := hex.DecodeString(hexKey)
	if err != nil || len(raw) != 32 {
		return nil, fmt.Errorf("endpoint %q is not <key>@<relay>", v)
	}
	return relayEndpoint{host: host, key: key.NodePublicFromRaw32(mem.B(raw))}, nil
}

// wgHex is a key as wireguard-go's configuration names it.
func wgHex(k key.NodePublic) string { return hex.EncodeToString(k.AppendTo(nil)) }
