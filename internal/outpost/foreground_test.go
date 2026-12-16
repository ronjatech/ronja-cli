package outpost

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// syncBuffer is an output written from several goroutines.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func (s *syncBuffer) printf(format string, args ...any) { fmt.Fprintf(s, format+"\n", args...) }

// foregroundServer links any code starting GOOD- and answers every report
// with answer.
type foregroundServer struct {
	*httptest.Server
	mu             sync.Mutex
	links, reports int
	answer         ReportAnswer
}

func newForegroundServer(t *testing.T) *foregroundServer {
	t.Helper()
	s := &foregroundServer{answer: ReportAnswer{Confirmed: true}}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		s.mu.Lock()
		defer s.mu.Unlock()
		switch r.URL.Path {
		case "/api/v2/outpost/link":
			var in struct {
				Code string `json:"code"`
			}
			_ = json.Unmarshal(body, &in)
			if !strings.HasPrefix(in.Code, "GOOD-") {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":"this link code is not known; check it, or ask an Admin for a new one","code":"link_code_unknown"}`))
				return
			}
			s.links++
			_ = json.NewEncoder(w).Encode(LinkAnswer{OutpostID: fmt.Sprintf("outpost-%d", s.links), Name: "Mac test"})
		case "/api/v2/outpost/report":
			s.reports++
			_ = json.NewEncoder(w).Encode(s.answer)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *foregroundServer) counts() (links, reports int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.links, s.reports
}

func (s *foregroundServer) setAnswer(a ReportAnswer) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.answer = a
}

func onMachine(t *testing.T, id string) {
	t.Helper()
	old := machineID
	t.Cleanup(func() { machineID = old })
	machineID = func() (string, error) { return id, nil }
}

// runForeground runs Foreground until it returns or until holds, then
// stops it, and answers its error and output.
func runForeground(t *testing.T, opts ForegroundOptions, until func(out string) bool) (string, error) {
	t.Helper()
	out := &syncBuffer{}
	opts.Out = out
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- Foreground(ctx, opts) }()
	deadline := time.After(10 * time.Second)
	for {
		select {
		case err := <-done:
			return out.String(), err
		case <-deadline:
			t.Fatalf("the debug outpost did not get there within 10 s:\n%s", out)
		case <-time.After(20 * time.Millisecond):
			if until(out.String()) {
				cancel()
				return out.String(), <-done
			}
		}
	}
}

func (s *foregroundServer) reported(n int) func(string) bool {
	return func(string) bool { _, r := s.counts(); return r >= n }
}

func TestTheDebugOutpostLinksThenRunsWhatItsFolderHolds(t *testing.T) {
	srv := newForegroundServer(t)
	onMachine(t, "machine-a")
	dir := filepath.Join(t.TempDir(), "outpost")

	// Waits for the printed answer, not the server's count: the server
	// counts a report before the outpost has read and printed its answer.
	out, err := runForeground(t, ForegroundOptions{Code: "GOOD-1", Allow: []string{"10.20.0.0/24:1433"}, URL: srv.URL, Dir: dir}, func(out string) bool { return strings.Contains(out, "→ Ronja:") })
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, `Linked as outpost "Mac test" (outpost-1)`) || !strings.Contains(out, "report: version dev, 0 relays held, 0 of 0 checks answer → Ronja: confirmed") {
		t.Fatalf("output:\n%s", out)
	}
	key1, err := os.ReadFile(filepath.Join(dir, "key"))
	if err != nil {
		t.Fatal(err)
	}

	// Again with no code, list or --url: the folder's outpost, key and list.
	if _, err := runForeground(t, ForegroundOptions{Dir: dir}, srv.reported(2)); err != nil {
		t.Fatal(err)
	}
	key2, _ := os.ReadFile(filepath.Join(dir, "key"))
	cfg, err := LoadConfig(Paths{Config: filepath.Join(dir, "config.json")})
	if links, _ := srv.counts(); links != 1 || !bytes.Equal(key1, key2) || err != nil || cfg.OutpostID != "outpost-1" || cfg.Reach.Ranges[0].CIDR != "10.20.0.0/24" {
		t.Fatalf("a second run: links %d, key kept %v, config %+v %v", links, bytes.Equal(key1, key2), cfg, err)
	}

	// One run per folder.
	_, err = runForeground(t, ForegroundOptions{Dir: dir}, func(string) bool {
		if _, reports := srv.counts(); reports < 3 {
			return false
		}
		_, err := runForeground(t, ForegroundOptions{Dir: dir}, func(string) bool { return true })
		if err == nil || !strings.Contains(err.Error(), "another debug outpost runs from "+dir) {
			t.Errorf("a second run on the same folder: %v", err)
		}
		return true
	})
	if err != nil {
		t.Fatal(err)
	}

	// A folder linked to one server does not move to another without a code.
	if _, err := runForeground(t, ForegroundOptions{Dir: dir, URL: "https://dev.ronja.tech"}, func(string) bool { return true }); err == nil || !strings.Contains(err.Error(), "needs a link code") {
		t.Fatalf("another --url without a code: %v", err)
	}
}

func TestTheDebugOutpostStartsOverOnANewCode(t *testing.T) {
	srv := newForegroundServer(t)
	onMachine(t, "machine-a")
	dir := t.TempDir()
	srv.setAnswer(ReportAnswer{Revoked: true})
	opts := ForegroundOptions{Code: "GOOD-1", Allow: []string{"10.20.0.0/24:1433"}, URL: srv.URL, Dir: dir}
	if _, err := runForeground(t, opts, func(string) bool { return false }); !errors.Is(err, ErrRevoked) {
		t.Fatalf("a revoked answer: %v", err)
	}
	if _, err := runForeground(t, ForegroundOptions{Dir: dir}, func(string) bool { return false }); !errors.Is(err, ErrRevoked) {
		t.Fatalf("a revoked folder run again: %v", err)
	}
	if _, reports := srv.counts(); reports != 1 {
		t.Fatalf("a revoked folder reported again: %d reports", reports)
	}

	srv.setAnswer(ReportAnswer{Confirmed: true})
	opts.Code = "GOOD-2"
	if _, err := runForeground(t, opts, srv.reported(2)); err != nil {
		t.Fatalf("a new code on a revoked folder: %v", err)
	}
	if st := LoadState(filepath.Join(dir, "state.json")); st.Revoked || !st.Confirmed {
		t.Fatalf("the state after a new code: %+v", st)
	}
}

func TestTheDebugOutpostRefusesAFolderSealedOnAnotherMachine(t *testing.T) {
	srv := newForegroundServer(t)
	onMachine(t, "machine-a")
	dir := t.TempDir()
	if _, err := runForeground(t, ForegroundOptions{Code: "GOOD-1", Allow: []string{"10.20.0.0/24:1433"}, URL: srv.URL, Dir: dir}, srv.reported(1)); err != nil {
		t.Fatal(err)
	}
	onMachine(t, "machine-b")
	if _, err := runForeground(t, ForegroundOptions{Dir: dir}, func(string) bool { return false }); !errors.Is(err, ErrKeyOtherMachine) {
		t.Fatalf("a folder sealed on another machine: %v", err)
	}
}

// --relay replaces the relays Ronja names, and plain HTTP reaches only this
// machine.
func TestTheDebugOutpostHoldsTheRelayItIsGiven(t *testing.T) {
	srv := newForegroundServer(t)
	onMachine(t, "machine-a")
	r := newFakeRelay(t)
	srv.setAnswer(ReportAnswer{Confirmed: true, Relays: []string{"relay.invalid"}})
	held := "relay " + r.addr + ": held"
	out, err := runForeground(t, ForegroundOptions{Code: "GOOD-1", Allow: []string{"10.20.0.0/24:1433"}, URL: srv.URL, Dir: t.TempDir(),
		Relays: []string{"http://" + r.addr}}, func(out string) bool { return strings.Contains(out, held) })
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, "relay.invalid:") || r.derpDials.Load() == 0 {
		t.Fatalf("dials %d; output:\n%s", r.derpDials.Load(), out)
	}

	dir := t.TempDir()
	for _, bad := range []string{"http://10.20.0.5:8090", "https://relay.example:8443", "http://localhost:8090/derp"} {
		_, err := runForeground(t, ForegroundOptions{Code: "GOOD-2", Allow: []string{"10.20.0.0/24:1433"}, URL: srv.URL, Dir: dir, Relays: []string{bad}}, func(string) bool { return true })
		if err == nil || !strings.Contains(err.Error(), "--relay") {
			t.Errorf("--relay %s: %v", bad, err)
		}
	}
	if links, _ := srv.counts(); links != 1 {
		t.Fatalf("a refused --relay linked: %d links", links)
	}
	if _, err := os.Stat(filepath.Join(dir, "config.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a refused --relay wrote the folder: %v", err)
	}
}

// The service's network, given no override, takes a report answer's entry
// as a host name: an http:// entry is dialed with TLS on 443, never in plain
// HTTP.
func TestAReportAnswersHTTPEntryIsDialedWithTLSOn443(t *testing.T) {
	type dialed struct {
		addr  string
		first byte
	}
	got := make(chan dialed, 8)
	old := relayTCPDial
	t.Cleanup(func() { relayTCPDial = old })
	relayTCPDial = func(_ context.Context, _, addr string) (net.Conn, error) {
		c, remote := net.Pipe()
		go func() {
			defer remote.Close()
			b := make([]byte, 1)
			_, _ = io.ReadFull(remote, b)
			got <- dialed{addr, b[0]}
		}()
		return c, nil
	}
	entry := "http://127.0.0.1:8090"
	rep := &fakeReporter{answers: []ReportAnswer{{Confirmed: true, Relays: []string{entry}}}}
	stop := make(chan struct{})
	w := testWorker(t, rep, new([]time.Duration), 2)
	w.sleep = func(context.Context, time.Duration) bool { <-stop; return false }
	// Not t.Logf: the relay's redial goroutine can log after the test ends.
	n, err := NewNetwork(w.Config, w.Keys, func(string, ...any) {})
	if err != nil {
		t.Fatal(err)
	}
	w.Network = n
	done := make(chan error, 1)
	go func() { done <- w.Run(context.Background()) }()
	defer func() { close(stop); <-done }()
	select {
	case d := <-got:
		if d.addr != net.JoinHostPort(entry, "443") || d.first != 0x16 {
			t.Fatalf("the entry was dialed at %q, first byte %#x; want %q and a TLS handshake", d.addr, d.first, net.JoinHostPort(entry, "443"))
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the entry was never dialed")
	}
}
