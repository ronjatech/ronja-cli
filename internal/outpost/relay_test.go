package outpost

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"tailscale.com/derp"
	"tailscale.com/derp/derpserver"
	"tailscale.com/tailcfg"
	"tailscale.com/types/key"
	"tailscale.com/types/logger"
)

// fakeRelay is a DERP server as the outpost relay serves it: DERP's own
// upgrade or a WebSocket on /derp, admitting a key unless refused.
type fakeRelay struct {
	srv  *derpserver.Server
	hs   *httptest.Server
	addr string

	mu      sync.Mutex
	refused map[key.NodePublic]bool

	derpDials, wsDials atomic.Int32
}

func newFakeRelay(t *testing.T) *fakeRelay {
	t.Helper()
	r := &fakeRelay{srv: derpserver.New(key.NewNode(), logger.Discard), refused: map[key.NodePublic]bool{}}
	admit := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		var in tailcfg.DERPAdmitClientRequest
		_ = json.NewDecoder(req.Body).Decode(&in)
		r.mu.Lock()
		allow := !r.refused[in.NodePublic]
		r.mu.Unlock()
		_ = json.NewEncoder(w).Encode(tailcfg.DERPAdmitClientResponse{Allow: allow})
	}))
	t.Cleanup(admit.Close)
	r.srv.SetVerifyClientURL(admit.URL)
	r.srv.SetVerifyClientURLFailOpen(false)
	mesh := make([]byte, 32)
	_, _ = rand.Read(mesh)
	if err := r.srv.SetMeshKey(hex.EncodeToString(mesh)); err != nil {
		t.Fatal(err)
	}
	derpH := derpserver.Handler(r.srv)
	r.hs = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if !strings.EqualFold(req.Header.Get("Upgrade"), "websocket") {
			r.derpDials.Add(1)
			derpH.ServeHTTP(w, req)
			return
		}
		r.wsDials.Add(1)
		c, err := websocket.Accept(w, req, &websocket.AcceptOptions{Subprotocols: []string{"derp"}, CompressionMode: websocket.CompressionDisabled})
		if err != nil {
			return
		}
		defer func() { _ = c.CloseNow() }()
		nc := websocket.NetConn(req.Context(), c, websocket.MessageBinary)
		r.srv.Accept(req.Context(), nc, bufio.NewReadWriter(bufio.NewReader(nc), bufio.NewWriter(nc)), req.RemoteAddr)
	}))
	r.addr = r.hs.Listener.Addr().String()
	t.Cleanup(r.stop)
	return r
}

func (r *fakeRelay) refuse(k key.NodePublic, v bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.refused[k] = v
}

func (r *fakeRelay) stop() { r.hs.Close(); _ = r.srv.Close() }

// closePeer closes k's connections as the outpost relay's sweeper does: as a
// mesh peer, the one client derpserver lets close another.
func (r *fakeRelay) closePeer(t *testing.T, k key.NodePublic) {
	t.Helper()
	nc, err := net.Dial("tcp", r.addr)
	if err != nil {
		t.Fatal(err)
	}
	// Open until the test ends, as the relay's own sweeper stays connected: a
	// close with the relay's frames unread resets the connection, and Windows
	// then drops the ClosePeer frame the relay had not read yet.
	t.Cleanup(func() { _ = nc.Close() })
	brw := bufio.NewReadWriter(bufio.NewReader(nc), bufio.NewWriter(nc))
	req, _ := http.NewRequest(http.MethodGet, "http://relay/derp", nil)
	req.Header.Set("Upgrade", "DERP")
	req.Header.Set("Connection", "Upgrade")
	if err := req.Write(brw); err != nil || brw.Flush() != nil {
		t.Fatal(err)
	}
	if resp, err := http.ReadResponse(brw.Reader, req); err != nil || resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("the sweeper's upgrade: %v %v", resp, err)
	}
	c, err := derp.NewClient(key.NewNode(), nc, brw, logger.Discard, derp.MeshKey(r.srv.MeshKey()))
	if err != nil {
		t.Fatal(err)
	}
	if err := c.ClosePeer(k); err != nil {
		t.Fatal(err)
	}
}

// testCA signs a certificate for any host, as a proxy that inspects TLS does
// with the CA a company installs.
type testCA struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
	file string

	mu    sync.Mutex
	leafs map[string]*tls.Certificate
}

func newTestCA(t *testing.T) *testCA {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test proxy CA"}, IsCA: true, BasicConstraintsValid: true,
		KeyUsage: x509.KeyUsageCertSign, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &k.PublicKey, k)
	if err != nil {
		t.Fatal(err)
	}
	cert, _ := x509.ParseCertificate(der)
	file := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(file, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	return &testCA{cert: cert, key: k, file: file, leafs: map[string]*tls.Certificate{}}
}

func (ca *testCA) leaf(host string) (*tls.Certificate, error) {
	ca.mu.Lock()
	defer ca.mu.Unlock()
	if c, ok := ca.leafs[host]; ok {
		return c, nil
	}
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	tpl := &x509.Certificate{SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: host}, DNSNames: []string{host},
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, tpl, ca.cert, &k.PublicKey, ca.key)
	if err != nil {
		return nil, err
	}
	c := &tls.Certificate{Certificate: [][]byte{der}, PrivateKey: k}
	ca.leafs[host] = c
	return c, nil
}

// refusingProxy is a CONNECT proxy that inspects TLS: it answers DERP's own
// upgrade 403, as some company proxies do, and passes a WebSocket on to the
// relay the host names. The outpost speaks TLS inside CONNECT, so only a
// proxy that terminates it sees the upgrade.
type refusingProxy struct {
	url      string
	ca       *testCA
	upstream map[string]string
	refused  atomic.Int32
}

func newRefusingProxy(t *testing.T, ca *testCA, upstream map[string]string) *refusingProxy {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	p := &refusingProxy{url: "http://" + ln.Addr().String(), ca: ca, upstream: upstream}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go p.serve(c)
		}
	}()
	return p
}

func (p *refusingProxy) serve(c net.Conn) {
	defer c.Close()
	connect, err := http.ReadRequest(bufio.NewReader(c))
	if err != nil || connect.Method != http.MethodConnect {
		return
	}
	host, _, _ := net.SplitHostPort(connect.Host)
	addr, ok := p.upstream[host]
	if !ok {
		_, _ = io.WriteString(c, "HTTP/1.1 502 Bad Gateway\r\n\r\n")
		return
	}
	_, _ = io.WriteString(c, "HTTP/1.1 200 Connection established\r\n\r\n")
	tc := tls.Server(c, &tls.Config{GetCertificate: func(h *tls.ClientHelloInfo) (*tls.Certificate, error) { return p.ca.leaf(h.ServerName) }})
	if err := tc.Handshake(); err != nil {
		return
	}
	br := bufio.NewReader(tc)
	req, err := http.ReadRequest(br)
	if err != nil {
		return
	}
	if strings.EqualFold(req.Header.Get("Upgrade"), "DERP") {
		p.refused.Add(1)
		_, _ = io.WriteString(tc, "HTTP/1.1 403 Forbidden\r\nContent-Length: 0\r\nConnection: close\r\n\r\n")
		return
	}
	up, err := net.Dial("tcp", addr)
	if err != nil {
		return
	}
	defer up.Close()
	if err := req.Write(up); err != nil {
		return
	}
	done := make(chan struct{}, 2)
	go func() { _, _ = io.Copy(up, br); done <- struct{}{} }()
	go func() { _, _ = io.Copy(tc, up); done <- struct{}{} }()
	<-done
}

// relayFixture is relays an outpost reaches with dial: directly with DERP's
// own upgrade, or, in the WebSocket run, through a proxy that refuses it.
type relayFixture struct {
	ws     bool
	relays map[string]*fakeRelay
	dial   func(context.Context, string) (net.Conn, error)
	proxy  *refusingProxy
}

func newRelayFixture(t *testing.T, ws bool, hosts ...string) *relayFixture {
	t.Helper()
	fx := &relayFixture{ws: ws, relays: map[string]*fakeRelay{}}
	upstream := map[string]string{}
	for _, h := range hosts {
		fx.relays[h] = newFakeRelay(t)
		upstream[h] = fx.relays[h].addr
	}
	if !ws {
		fx.dial = func(ctx context.Context, h string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "tcp", upstream[h])
		}
		return fx
	}
	ca := newTestCA(t)
	fx.proxy = newRefusingProxy(t, ca, upstream)
	dial, err := relayDialer(&Config{Proxy: fx.proxy.url, CAFile: ca.file})
	if err != nil {
		t.Fatal(err)
	}
	fx.dial = dial
	return fx
}

// overBothTransports runs test once with DERP's own upgrade and once with
// the WebSocket fallback, on the same input.
func overBothTransports(t *testing.T, test func(t *testing.T, ws bool)) {
	for _, ws := range []bool{false, true} {
		name := "derp"
		if ws {
			name = "websocket"
		}
		t.Run(name, func(t *testing.T) { test(t, ws) })
	}
}

func testRelaySet(t *testing.T, fx *relayFixture, hosts ...string) (*relaySet, key.NodePrivate) {
	t.Helper()
	priv := key.NewNode()
	s := newRelaySet(priv, fx.dial, t.Logf)
	s.set(hosts)
	t.Cleanup(s.closeAll)
	return s, priv
}

// A refused key is never held, since the relay sends its server info only
// to a key it admitted; it is asked again with backoff, and a refusal after
// the 101 never switches transport. Once admitted, it is held.
func TestARefusedKeyIsNeverHeldAndBacksOff(t *testing.T) {
	overBothTransports(t, func(t *testing.T, ws bool) {
		fx := newRelayFixture(t, ws, "relay-a.test")
		r := fx.relays["relay-a.test"]
		priv := key.NewNode()
		r.refuse(priv.Public(), true)
		s := newRelaySet(priv, fx.dial, t.Logf)
		s.set([]string{"relay-a.test"})
		t.Cleanup(s.closeAll)

		time.Sleep(3 * time.Second)
		if s.held() != 0 {
			t.Fatal("a refused key reads as held")
		}
		derpDials, wsDials := r.derpDials.Load(), r.wsDials.Load()
		dials := derpDials + wsDials
		if dials < 2 || dials > 3 {
			t.Fatalf("dials in 3 seconds = %d, want 2 or 3 (1s, then 2s, backoff)", dials)
		}
		if ws {
			if derpDials != 0 || fx.proxy.refused.Load() != wsDials {
				t.Fatalf("the relay saw %d DERP and %d WebSocket dials, the proxy refused %d DERP upgrades: want each dial refused DERP first, then a WebSocket", derpDials, wsDials, fx.proxy.refused.Load())
			}
		} else if wsDials != 0 {
			t.Fatalf("a refusal after the 101 fell back to a WebSocket %d times", wsDials)
		}
		if n := s.notes(); len(n) != 1 || n[0].Held || n[0].Error == "" {
			t.Fatalf("status shows %+v, want the relay not held with its error", n)
		}

		r.refuse(priv.Public(), false)
		eventually(t, 6*time.Second, func() bool { return s.held() == 1 }, "the admitted key is held")
	})
}

func TestARevokedKeyIsClosedAndNotHeldAgain(t *testing.T) {
	overBothTransports(t, func(t *testing.T, ws bool) {
		fx := newRelayFixture(t, ws, "relay-a.test")
		r := fx.relays["relay-a.test"]
		s, priv := testRelaySet(t, fx, "relay-a.test")
		eventually(t, 5*time.Second, func() bool { return s.held() == 1 }, "the outpost holds the relay")

		r.refuse(priv.Public(), true)
		r.closePeer(t, priv.Public())
		eventually(t, 5*time.Second, func() bool { return s.held() == 0 }, "the swept connection is not held")
		time.Sleep(1500 * time.Millisecond)
		if s.held() != 0 {
			t.Fatal("a revoked key is held again")
		}
	})
}

// A job's send to a key on a relay that stopped goes through the other
// relay the key also holds.
func TestASendFallsBackToTheOtherRelay(t *testing.T) {
	overBothTransports(t, func(t *testing.T, ws bool) {
		fx := newRelayFixture(t, ws, "relay-a.test", "relay-b.test")
		both := []string{"relay-a.test", "relay-b.test"}
		outpost, outpostKey := testRelaySet(t, fx, both...)
		got := make(chan string, 8)
		outpost.ctrl = func(host string, _ key.NodePublic, d []byte) []byte { got <- host + " " + string(d); return nil }
		job, _ := testRelaySet(t, fx, both...)
		eventually(t, 5*time.Second, func() bool { return outpost.held() == 2 && job.held() == 2 }, "both hold both relays")

		fx.relays["relay-a.test"].stop()
		eventually(t, 5*time.Second, func() bool { return job.held() == 1 }, "the job sees relay-a stop")
		if err := job.send(relayEndpoint{host: "relay-a.test", key: outpostKey.Public()}, []byte("hello")); err != nil {
			t.Fatalf("a send to the stopped relay: %v", err)
		}
		select {
		case m := <-got:
			if m != "relay-b.test hello" {
				t.Fatalf("the outpost got %q, want it through relay-b", m)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("the send never arrived")
		}
	})
}
