package outpost

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"
	"tailscale.com/types/key"
)

type testPasses struct {
	priv       ed25519.PrivateKey
	pub        ed25519.PublicKey
	outpostKey key.NodePublic
}

func newTestPasses(t *testing.T, outpostKey key.NodePublic) testPasses {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return testPasses{priv: priv, pub: pub, outpostKey: outpostKey}
}

func b64Key(k key.NodePublic) string {
	return base64.StdEncoding.EncodeToString(k.AppendTo(nil))
}

// pass is a valid pass for run's key at address, edited by edit.
func (tp testPasses) pass(run key.NodePublic, address string, edit func(*Pass)) Pass {
	p := Pass{V: 1, Outpost: "outpost-1", OutpostKey: b64Key(tp.outpostKey), Run: "run-1", RunKey: b64Key(run),
		Address: address, Ranges: []Range{{CIDR: "10.20.0.0/24", Ports: []int{1433}}}, DNS: []string{"factory.local"},
		Exp: time.Now().Add(time.Hour).Unix()}
	if edit != nil {
		edit(&p)
	}
	return p
}

func signTestPass(t *testing.T, priv ed25519.PrivateKey, p Pass) []byte {
	t.Helper()
	payload, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(SignedPass{
		Payload: base64.StdEncoding.EncodeToString(payload),
		Sig:     base64.StdEncoding.EncodeToString(ed25519.Sign(priv, append([]byte(passSigningVersion), payload...))),
	})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestAPassChecksEveryField(t *testing.T) {
	outpost, run, other := key.NewNode().Public(), key.NewNode().Public(), key.NewNode().Public()
	tp := newTestPasses(t, outpost)
	_, wrongSigner, _ := ed25519.GenerateKey(rand.Reader)
	for _, c := range []struct {
		name   string
		edit   func(*Pass)
		signer ed25519.PrivateKey
		sender key.NodePublic
		want   string
	}{
		{name: "valid"},
		{name: "another outpost", edit: func(p *Pass) { p.Outpost = "outpost-2" }, want: "is for outpost outpost-2"},
		{name: "another outpost key", edit: func(p *Pass) { p.OutpostKey = b64Key(other) }, want: "linked again"},
		{name: "another sender", sender: other, want: "another run's key"},
		{name: "a finished run", edit: func(p *Pass) { p.Exp = time.Now().Add(-time.Second).Unix() }, want: "expired"},
		{name: "a bad signature", signer: wrongSigner, want: "signature is not Ronja's"},
		{name: "the outpost's own address", edit: func(p *Pass) { p.Address = "198.19.0.1" }, want: "is not a run's address"},
		{name: "an address outside the tunnel", edit: func(p *Pass) { p.Address = "10.20.0.9" }, want: "is not a run's address"},
	} {
		t.Run(c.name, func(t *testing.T) {
			signer, sender := tp.priv, run
			if c.signer != nil {
				signer = c.signer
			}
			if !c.sender.IsZero() {
				sender = c.sender
			}
			raw := signTestPass(t, signer, tp.pass(run, "198.19.0.10", c.edit))
			a, err := verifyPass(raw, tp.pub, "outpost-1", outpost, sender, time.Now())
			switch {
			case c.want == "" && err != nil:
				t.Fatalf("refused a valid pass: %v", err)
			case c.want == "" && (a.address != netip.MustParseAddr("198.19.0.10") || len(a.ranges) != 1):
				t.Fatalf("admitted %+v", a)
			case c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)):
				t.Fatalf("got %v, want a refusal naming %q", err, c.want)
			case err != nil && strings.Contains(err.Error(), "\n"):
				t.Fatalf("the refusal is not one line: %q", err)
			}
		})
	}
}

// fakeDevice records peers as wireguard-go's IpcSet would hold them.
type fakeDevice struct {
	mu    sync.Mutex
	peers map[string]string
}

func (d *fakeDevice) ipcSet(cfg string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.peers == nil {
		d.peers = map[string]string{}
	}
	var pk string
	for _, line := range strings.Split(strings.TrimSpace(cfg), "\n") {
		k, v, _ := strings.Cut(line, "=")
		switch k {
		case "public_key":
			pk = v
		case "remove":
			delete(d.peers, pk)
		case "allowed_ip":
			d.peers[pk] = v
		}
	}
	return nil
}

func (d *fakeDevice) has(k key.NodePublic) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	_, ok := d.peers[wgHex(k)]
	return ok
}

func eventually(t *testing.T, within time.Duration, cond func() bool, what string) {
	t.Helper()
	deadline := time.Now().Add(within)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("not within %s: %s", within, what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestAPeerLivesAsLongAsItsPass(t *testing.T) {
	outpost := key.NewNode().Public()
	tp := newTestPasses(t, outpost)
	dev := &fakeDevice{}
	ps := newPeers("outpost-1", outpost, func() ed25519.PublicKey { return tp.pub }, dev.ipcSet, t.Logf)
	run, rival := key.NewNode().Public(), key.NewNode().Public()

	// Expires within two seconds: admitted, then removed at its expiry.
	short := signTestPass(t, tp.priv, tp.pass(run, "198.19.0.10", func(p *Pass) { p.Exp = time.Now().Unix() + 2 }))
	if got := ps.handle("relay-a", run, append([]byte("P"), short...)); string(got) != "A" {
		t.Fatalf("a valid pass got %q", got)
	}
	if !dev.has(run) {
		t.Fatal("the run is not a peer")
	}
	if _, ok := ps.pass(netip.MustParseAddr("198.19.0.10")); !ok {
		t.Fatal("the forwarder finds no pass for the run's address")
	}

	// Another key may not take a live run's address.
	taken := signTestPass(t, tp.priv, tp.pass(rival, "198.19.0.10", nil))
	if got := string(ps.handle("relay-a", rival, append([]byte("P"), taken...))); !strings.HasPrefix(got, "N") || !strings.Contains(got, "held by another run") {
		t.Fatalf("a pass for a held address got %q", got)
	}
	if dev.has(rival) {
		t.Fatal("the rival became a peer")
	}

	eventually(t, 4*time.Second, func() bool { return !dev.has(run) }, "the peer is removed at its pass's expiry")
	if _, ok := ps.pass(netip.MustParseAddr("198.19.0.10")); ok {
		t.Fatal("the forwarder still finds the expired pass")
	}

	// The finished run's pass, sent again, opens nothing.
	if got := string(ps.handle("relay-a", run, append([]byte("P"), short...))); !strings.Contains(got, "expired") {
		t.Fatalf("a finished run's pass got %q", got)
	}

	// The address is free again; a relay reporting the run gone removes it.
	if got := ps.handle("relay-a", rival, append([]byte("P"), taken...)); string(got) != "A" {
		t.Fatalf("a pass for a freed address got %q", got)
	}
	ps.gone(rival)
	if dev.has(rival) {
		t.Fatal("a run the relay reports gone is still a peer")
	}
}

func TestTheForwarderNeedsBothLists(t *testing.T) {
	machine, _ := machineRules(Reach{Ranges: []Range{{CIDR: "10.20.0.0/24", Ports: []int{1433, 445}}, {CIDR: "10.20.0.14/32", Ports: []int{161}, Protocol: "udp"}}})
	passRules, _ := compileRanges([]Range{{CIDR: "10.20.0.0/24", Ports: []int{1433, 22}}, {CIDR: "10.20.0.0/24", Protocol: "udp"}})
	src := netip.MustParseAddr("198.19.0.10")
	f := &forwarder{machine: machine, pass: func(a netip.Addr) (admitted, bool) {
		return admitted{run: "run-1", ranges: passRules}, a == src
	}}
	ip := netip.MustParseAddr("10.20.0.14")
	for _, c := range []struct {
		proto string
		port  uint16
		src   netip.Addr
		want  string
	}{
		{"tcp", 1433, src, ""},
		{"tcp", 445, src, "pass"},
		{"tcp", 22, src, "machine"},
		{"udp", 161, src, ""},
		{"udp", 162, src, "machine"},
		{"udp", 1433, src, "machine"},
		{"tcp", 1433, netip.MustParseAddr("198.19.0.11"), "no pass"},
	} {
		if got, _ := f.refusal(c.src, c.proto, ip, c.port); c.want == "" && got != "" || c.want != "" && !strings.Contains(got, c.want) {
			t.Errorf("%s %d from %s: refusal %q, want %q", c.proto, c.port, c.src, got, c.want)
		}
	}
	all, _ := machineRules(Reach{All: true})
	if !allows(all, "udp", netip.MustParseAddr("192.168.1.1"), 53) || allows(all, "tcp", netip.MustParseAddr("8.8.8.8"), 443) {
		t.Error("every private address is every private range, and nothing public")
	}
}

func dnsQuery(t *testing.T, name string) []byte {
	t.Helper()
	b := dnsmessage.NewBuilder(nil, dnsmessage.Header{ID: 7, RecursionDesired: true})
	_ = b.StartQuestions()
	_ = b.Question(dnsmessage.Question{Name: dnsmessage.MustNewName(name), Type: dnsmessage.TypeA, Class: dnsmessage.ClassINET})
	q, err := b.Finish()
	if err != nil {
		t.Fatal(err)
	}
	return q
}

func TestDNSAnswersOnlyNamesBothListsName(t *testing.T) {
	lookup := func(_ context.Context, host string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("10.20.0.14")}, nil
	}
	for _, c := range []struct {
		name       string
		machineAll bool
		machineDNS []string
		want       dnsmessage.RCode
	}{
		{"sql01.factory.local.", false, []string{"factory.local"}, dnsmessage.RCodeSuccess},
		{"sql01.office.local.", false, []string{"factory.local", "office.local"}, dnsmessage.RCodeRefused},
		{"sql01.factory.local.", false, []string{"office.local"}, dnsmessage.RCodeRefused},
		{"sql01.factory.local.", true, nil, dnsmessage.RCodeSuccess},
		{"example.com.", true, nil, dnsmessage.RCodeRefused},
	} {
		f := &forwarder{machineAll: c.machineAll, machineDNS: c.machineDNS, lookup: lookup, logf: t.Logf}
		var p dnsmessage.Parser
		h, err := p.Start(f.answerDNS(dnsQuery(t, c.name), "run-1", []string{"factory.local"}))
		if err != nil {
			t.Fatal(err)
		}
		if h.RCode != c.want {
			t.Errorf("%s (machine all %v, %v): %v, want %v", c.name, c.machineAll, c.machineDNS, h.RCode, c.want)
			continue
		}
		_ = p.SkipAllQuestions()
		answers, _ := p.AllAnswers()
		if c.want == dnsmessage.RCodeSuccess && (len(answers) != 1 || answers[0].Body.(*dnsmessage.AResource).A != [4]byte{10, 20, 0, 14}) {
			t.Errorf("%s: answers %v", c.name, answers)
		}
	}
}

// testRelay is a local relay reached with DERP's own upgrade.
func testRelay(t *testing.T) (host string, dial func(context.Context, string) (net.Conn, error)) {
	t.Helper()
	return "relay-a.test", newRelayFixture(t, false, "relay-a.test").dial
}

func testNetwork(t *testing.T, reach Reach, dial func(context.Context, string) (net.Conn, error)) (*Network, *Keys) {
	t.Helper()
	keys, err := NewKeys()
	if err != nil {
		t.Fatal(err)
	}
	n, err := NewNetwork(&Config{OutpostID: "outpost-1", Reach: reach}, keys, t.Logf)
	if err != nil {
		t.Fatal(err)
	}
	n.dial = dial
	t.Cleanup(n.Close)
	return n, keys
}

func TestTheWorkerHoldsRelaysOnlyWhileConfirmed(t *testing.T) {
	host, dial := testRelay(t)
	rep := &fakeReporter{answers: []ReportAnswer{
		{Confirmed: false, Relays: []string{host}},
		{Confirmed: true, Relays: []string{host}},
		{Confirmed: true, Relays: []string{host}},
		{Revoked: true, Relays: []string{host}},
	}}
	var sleeps []time.Duration
	w := testWorker(t, rep, &sleeps, 10)
	n, err := NewNetwork(w.Config, w.Keys, t.Logf)
	if err != nil {
		t.Fatal(err)
	}
	n.dial = dial
	w.Network = n
	w.sleep = func(context.Context, time.Duration) bool {
		switch len(rep.got) {
		case 1:
			if n.Relays() != nil {
				t.Error("an unconfirmed outpost holds a relay")
			}
		case 2:
			eventually(t, 5*time.Second, func() bool { return n.Tunnels() == 1 }, "the confirmed outpost holds the relay")
		case 3:
			if st := LoadState(w.StatePath); len(st.Relays) != 1 || st.Relays[0].Host != host || !st.Relays[0].Held {
				t.Errorf("status shows relays %+v", st.Relays)
			}
		}
		return true
	}
	if err := w.Run(context.Background()); !errors.Is(err, ErrRevoked) {
		t.Fatalf("got %v, want ErrRevoked", err)
	}
	if got := rep.got[2].Tunnels; got != 1 {
		t.Fatalf("the report after the relay was held sent tunnels %d", got)
	}
	if n.Tunnels() != 0 || n.Relays() != nil {
		t.Fatal("a revoked outpost still holds a relay")
	}
}

func TestStatusShowsTheRelaysHeld(t *testing.T) {
	var b strings.Builder
	st := State{Relays: []RelayNote{{Host: "relay-a.ronja.tech", Held: true}, {Host: "relay-b.ronja.tech", Error: "dial tcp: i/o timeout"}}}
	printStatus(&b, &Config{OutpostID: "outpost-1", URL: DefaultURL, Reach: Reach{All: true}}, "running", st, updateState{}, time.Now())
	for _, want := range []string{"Relays:       relay-a.ronja.tech: held\n", "relay-b.ronja.tech: not held: dial tcp: i/o timeout\n"} {
		if !strings.Contains(b.String(), want) {
			t.Errorf("status lacks %q:\n%s", want, b.String())
		}
	}
}

// The service's network has no debug printer and prints nothing new. With
// one, it prints each connection's target and bytes each way, the tunnel's
// handshake and each DNS answer: never what a connection carried, nor a key.
func TestTheDebugPrinterShowsTargetsAndBytesNeverPayload(t *testing.T) {
	const payload = "payload-7Rq2xV"
	for _, printer := range []bool{false, true} {
		t.Run(fmt.Sprintf("printer %v", printer), func(t *testing.T) {
			port, ended := lanServer(t)
			ranges := []Range{{CIDR: "10.20.0.0/24", Ports: []int{int(port)}}}
			logs, debug := &syncBuffer{}, &syncBuffer{}
			fx := newTunnelFixture(t, false, Reach{Ranges: ranges}, port, func(n *Network) {
				n.logf = logs.printf
				if printer {
					n.debugf = debug.printf
				}
			})
			fx.present(t, ranges)
			c, err := fx.dialTCP(port)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := c.Write([]byte(payload)); err != nil {
				t.Fatal(err)
			}
			buf := make([]byte, len(payload))
			_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
			if _, err := io.ReadFull(c, buf); err != nil {
				t.Fatal(err)
			}
			c.Close()
			select {
			case <-ended:
			case <-time.After(5 * time.Second):
				t.Fatal("the LAN connection did not end")
			}

			fx.n.mu.Lock()
			f := fx.n.fwd
			fx.n.mu.Unlock()
			f.lookup = func(context.Context, string) ([]netip.Addr, error) {
				return []netip.Addr{netip.MustParseAddr("10.20.0.14")}, nil
			}
			f.machineAll = true
			f.answerDNS(dnsQuery(t, "sql01.factory.local."), "run-1", []string{"factory.local"})

			target := fmt.Sprintf("10.20.0.14:%d", port)
			if printer {
				closed := fmt.Sprintf("run run-1 → tcp %s closed: %d bytes sent, %d received", target, len(payload), len(payload))
				eventually(t, 5*time.Second, func() bool { return strings.Contains(debug.String(), closed) }, "the printer shows the connection closed with its bytes")
				for _, want := range []string{"run run-1 → tcp " + target + " opened", "tunnel: ", "Received handshake initiation",
					"run run-1: DNS TypeA sql01.factory.local. → RCodeSuccess [10.20.0.14]"} {
					if !strings.Contains(debug.String(), want) {
						t.Errorf("the printer lacks %q:\n%s", want, debug)
					}
				}
			}
			for _, leak := range []string{target, "handshake", "DNS", "→"} {
				if strings.Contains(logs.String(), leak) {
					t.Errorf("the service's log prints %q:\n%s", leak, logs)
				}
			}
			for _, secret := range []string{payload, hex.EncodeToString(fx.n.privRaw), base64.StdEncoding.EncodeToString(fx.n.privRaw)} {
				if strings.Contains(logs.String()+debug.String(), secret) {
					t.Errorf("printed %q", secret)
				}
			}
		})
	}
}
