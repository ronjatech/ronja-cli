package outpost

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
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

func TestInstallRefusesWithNeitherListOption(t *testing.T) {
	err := Install(context.Background(), io.Discard, InstallOptions{Code: "QX7F-29KD-M4TA"})
	if !errors.Is(err, ErrNoList) {
		t.Fatalf("install with neither --allow nor --allow-all: got %v, want ErrNoList", err)
	}
	for _, name := range []string{"--allow ", "--allow-all"} {
		if !strings.Contains(err.Error(), name) {
			t.Errorf("the refusal names %q: %s", name, err)
		}
	}
	if _, err := ParseReach([]string{"10.20.0.0/24:1433"}, true, nil); err == nil {
		t.Error("--allow with --allow-all is refused")
	}
}

func TestParseReach(t *testing.T) {
	got, err := ParseReach([]string{"10.20.0.0/24:1433,445 10.20.0.14:161/udp", "192.168.1.9:8000-8002;10.30.0.0/16"}, false, []string{"Factory.local, corp.example.com"})
	if err != nil {
		t.Fatal(err)
	}
	want := Reach{
		Ranges: []Range{
			{CIDR: "10.20.0.0/24", Ports: []int{445, 1433}, Protocol: "tcp"},
			{CIDR: "10.20.0.14/32", Ports: []int{161}, Protocol: "udp"},
			{CIDR: "192.168.1.9/32", Ports: []int{8000, 8001, 8002}, Protocol: "tcp"},
			{CIDR: "10.30.0.0/16", Protocol: "tcp"},
		},
		DNS: []string{"factory.local", "corp.example.com"},
	}
	gb, _ := json.Marshal(got)
	wb, _ := json.Marshal(want)
	if string(gb) != string(wb) {
		t.Fatalf("got  %s\nwant %s", gb, wb)
	}
	for _, bad := range []string{"8.8.8.8:53", "10.0.0.0/8:0", "10.0.0.1:70000", "fd00::1:22", "10.0.0.1:1-100"} {
		if _, err := ParseReach([]string{bad}, false, nil); err == nil {
			t.Errorf("--allow %s is refused", bad)
		}
	}
	if r, err := ParseReach(nil, true, nil); err != nil || !r.All {
		t.Errorf("--allow-all: %+v %v", r, err)
	}
}

// The same inputs and answers as the server's golden in
// backend/resource/routpost/routpost_test.go (TestSigningStringGolden); a
// change to either side's signing string fails both.
const (
	goldenPath      = "/api/v2/outpost/report"
	goldenOutpostID = "outpost-d4k2golden"
	goldenTimestamp = "1764583200"
	goldenBody      = `{"version":"v1.0.0","machineId":"m-1","tunnels":0,"reach":{"all":true}}`
	goldenString    = "ronja-outpost-v1\nPOST\n/api/v2/outpost/report\noutpost-d4k2golden\n1764583200\n41d9538d314b4da10269bc8b824b9a49a662fc212128d72810d68a546bbf75c4"
	goldenSignature = "eqcO0UfN6XFG3MbsuMEpem67n7JRGD8QE5N9rAwM/LPD7zx3Pfp4Y0cBeYsJ7tik5I4bnpUwcw7czUxHlRA9BA=="
)

func goldenKey() ed25519.PrivateKey {
	seed := make([]byte, ed25519.SeedSize)
	for i := range seed {
		seed[i] = byte(i + 1)
	}
	return ed25519.NewKeyFromSeed(seed)
}

func TestSigningStringMatchesTheServersGolden(t *testing.T) {
	got := SigningString("post", goldenPath, goldenOutpostID, goldenTimestamp, []byte(goldenBody))
	if string(got) != goldenString {
		t.Fatalf("signing string\n got %q\nwant %q", got, goldenString)
	}
	req := httptest.NewRequest(http.MethodPost, "https://cloud.ronja.tech"+goldenPath, nil)
	at := time.Unix(1764583200, 0)
	signRequest(req, goldenKey(), goldenOutpostID, []byte(goldenBody), at)
	if got := req.Header.Get(headerSignature); got != goldenSignature {
		t.Fatalf("signature\n got %s\nwant %s", got, goldenSignature)
	}
	if req.Header.Get(headerTimestamp) != goldenTimestamp || req.Header.Get(headerOutpost) != goldenOutpostID {
		t.Fatalf("headers: %v", req.Header)
	}
}

func TestAKeySealedOnOneMachineFailsToLoadUnderAnother(t *testing.T) {
	k, err := NewKeys()
	if err != nil {
		t.Fatal(err)
	}
	sealed, err := SealKeys(k, "machine-a")
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(sealed, k.Outpost.Seed()) {
		t.Fatal("the sealed file holds the key in the clear")
	}
	if _, err := OpenKeys(sealed, "machine-b"); !errors.Is(err, ErrKeyOtherMachine) {
		t.Fatalf("opened under another machine id: %v", err)
	}
	back, err := OpenKeys(sealed, "machine-a")
	if err != nil {
		t.Fatal(err)
	}
	if back.PublicKey() != k.PublicKey() || back.NetworkPublicKey() != k.NetworkPublicKey() {
		t.Fatal("the keys read back differ")
	}
}

type fakeReporter struct {
	mu      sync.Mutex
	answers []ReportAnswer
	errs    []error
	got     []Report
}

func (f *fakeReporter) Report(_ context.Context, _ string, _ ed25519.PrivateKey, r Report) (ReportAnswer, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	i := len(f.got)
	f.got = append(f.got, r)
	if i < len(f.errs) && f.errs[i] != nil {
		return ReportAnswer{}, f.errs[i]
	}
	if i < len(f.answers) {
		return f.answers[i], nil
	}
	return ReportAnswer{Confirmed: true}, nil
}

func testWorker(t *testing.T, rep reporter, sleeps *[]time.Duration, maxSleeps int) *Worker {
	t.Helper()
	k, err := NewKeys()
	if err != nil {
		t.Fatal(err)
	}
	return &Worker{
		Config:    &Config{URL: "https://cloud.ronja.tech", OutpostID: "outpost-x", Reach: Reach{All: true}},
		Keys:      k,
		MachineID: "machine-a",
		Client:    rep,
		StatePath: filepath.Join(t.TempDir(), "state.json"),
		sleep: func(_ context.Context, d time.Duration) bool {
			*sleeps = append(*sleeps, d)
			return len(*sleeps) < maxSleeps
		},
	}
}

func TestARevokedAnswerStopsTheWorker(t *testing.T) {
	rep := &fakeReporter{answers: []ReportAnswer{{Confirmed: true}, {Revoked: true}}}
	var sleeps []time.Duration
	w := testWorker(t, rep, &sleeps, 10)
	if err := w.Run(context.Background()); !errors.Is(err, ErrRevoked) {
		t.Fatalf("got %v, want ErrRevoked", err)
	}
	if len(rep.got) != 2 || len(sleeps) != 1 {
		t.Fatalf("reports %d, sleeps %d: the worker stops at the revoked answer", len(rep.got), len(sleeps))
	}
	if st := LoadState(w.StatePath); !st.Revoked {
		t.Fatal("the revoked answer is recorded")
	}
	// Started again, as a service would, it stops without reporting.
	if err := w.Run(context.Background()); !errors.Is(err, ErrRevoked) || len(rep.got) != 2 {
		t.Fatalf("a revoked worker started again: %v after %d reports", err, len(rep.got))
	}
}

func TestTheWorkerBacksOffWithJitterAndReportsEveryFiveMinutes(t *testing.T) {
	boom := errors.New("connection refused")
	rep := &fakeReporter{errs: []error{boom, boom, boom}}
	var sleeps []time.Duration
	w := testWorker(t, rep, &sleeps, 5)
	if err := w.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	for i, max := range []time.Duration{10 * time.Second, 20 * time.Second, 40 * time.Second} {
		if sleeps[i] < max/2 || sleeps[i] > max {
			t.Errorf("wait after failure %d: %s, want within [%s, %s]", i+1, sleeps[i], max/2, max)
		}
	}
	for _, d := range sleeps[3:] {
		if d < 270*time.Second || d > 330*time.Second {
			t.Errorf("wait after a report: %s, want about 5 minutes", d)
		}
	}
	st := LoadState(w.StatePath)
	if st.LastError != "" || !st.Confirmed || st.LastReportAt == nil {
		t.Fatalf("state after a good report: %+v", st)
	}
	if r := rep.got[0]; r.MachineID != "machine-a" || !r.Reach.All {
		t.Fatalf("report: %+v", r)
	}
}

type fakeProc struct {
	code    int
	stopped chan struct{}
}

func (p *fakeProc) Wait() int {
	if p.stopped != nil {
		<-p.stopped
	}
	return p.code
}
func (p *fakeProc) Stop() { close(p.stopped) }

func TestTheSupervisorRestartsACrashedWorkerWithBackoff(t *testing.T) {
	codes := []int{1, 2, -1, 1}
	starts := 0
	var sleeps []time.Duration
	clock := time.Unix(0, 0)
	s := &Supervisor{
		Versions: t.TempDir(),
		Start: func(context.Context, string) (process, error) {
			starts++
			if starts > len(codes) {
				return &fakeProc{code: ExitRevoked}, nil
			}
			return &fakeProc{code: codes[starts-1]}, nil
		},
		now: func() time.Time { return clock },
		sleep: func(_ context.Context, d time.Duration) bool {
			sleeps = append(sleeps, d)
			clock = clock.Add(d)
			return true
		},
	}
	if err := s.Run(context.Background()); !errors.Is(err, ErrRevoked) {
		t.Fatalf("got %v, want ErrRevoked once the worker exits revoked", err)
	}
	if starts != 5 {
		t.Fatalf("starts: %d, want 5", starts)
	}
	want := []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second}
	for i := range want {
		if sleeps[i] != want[i] {
			t.Fatalf("restart delays %v, want %v", sleeps, want)
		}
	}
}

func TestTheSupervisorResetsItsBackoffAfterAStableRun(t *testing.T) {
	clock := time.Unix(0, 0)
	runFor := []time.Duration{0, 0, 10 * time.Minute, 0}
	starts := 0
	var sleeps []time.Duration
	s := &Supervisor{
		Versions: t.TempDir(),
		Start: func(context.Context, string) (process, error) {
			starts++
			if starts > len(runFor) {
				return &fakeProc{code: ExitRevoked}, nil
			}
			clock = clock.Add(runFor[starts-1])
			return &fakeProc{code: 1}, nil
		},
		now:   func() time.Time { return clock },
		sleep: func(_ context.Context, d time.Duration) bool { sleeps = append(sleeps, d); return true },
	}
	_ = s.Run(context.Background())
	want := []time.Duration{time.Second, 2 * time.Second, time.Second, 2 * time.Second}
	for i := range want {
		if sleeps[i] != want[i] {
			t.Fatalf("restart delays %v, want %v", sleeps, want)
		}
	}
}

func TestTheSupervisorStopsItsWorkerWhenTheServiceStops(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	p := &fakeProc{stopped: make(chan struct{})}
	s := &Supervisor{Versions: t.TempDir(), Start: func(context.Context, string) (process, error) { return p, nil }}
	done := make(chan error)
	go func() { done <- s.Run(ctx) }()
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the supervisor did not stop")
	}
}

// helperEnv makes this test binary act as a worker that crashes until its
// count file holds 2 starts, then exits revoked.
const helperEnv = "RONJA_OUTPOST_TEST_WORKER"

func TestMain(m *testing.M) {
	if count := os.Getenv(helperEnv); count != "" {
		b, _ := os.ReadFile(count)
		n := len(b)
		_ = os.WriteFile(count, append(b, 'x'), 0o600)
		if n < 2 {
			os.Exit(3)
		}
		os.Exit(ExitRevoked)
	}
	os.Exit(m.Run())
}

func TestTheSupervisorRestartsARealCrashedProcess(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	count := filepath.Join(t.TempDir(), "starts")
	t.Setenv(helperEnv, count)
	var sleeps []time.Duration
	s := &Supervisor{
		Start:     ExecWorker,
		Installed: exe,
		Versions:  t.TempDir(),
		sleep:     func(_ context.Context, d time.Duration) bool { sleeps = append(sleeps, d); return len(sleeps) < 5 },
	}
	if err := s.Run(context.Background()); !errors.Is(err, ErrRevoked) {
		t.Fatalf("got %v, want ErrRevoked", err)
	}
	if b, _ := os.ReadFile(count); len(b) != 3 || len(sleeps) != 2 {
		t.Fatalf("starts %d, restarts %d: want the crashed worker started again twice", len(b), len(sleeps))
	}
}

func TestRunChecksConnectsOnlyToListedAddressesAndPorts(t *testing.T) {
	var mu sync.Mutex
	var dialed []string
	old := dialer
	t.Cleanup(func() { dialer = old })
	dialer = func(_ context.Context, addr string) (net.Conn, error) {
		mu.Lock()
		dialed = append(dialed, addr)
		mu.Unlock()
		if addr == "10.20.0.14:1433" {
			c1, c2 := net.Pipe()
			c2.Close()
			return c1, nil
		}
		return nil, errors.New("refused")
	}
	checks := RunChecks(context.Background(), Reach{Ranges: []Range{
		{CIDR: "10.20.0.14/32", Ports: []int{1433, 445}, Protocol: "tcp"},
		{CIDR: "10.20.0.0/24", Ports: []int{22}, Protocol: "tcp"},
		{CIDR: "10.20.0.15/32", Ports: []int{161}, Protocol: "udp"},
		{CIDR: "10.20.0.16/32", Protocol: "tcp"},
	}})
	if len(checks) != 2 || len(dialed) != 2 {
		t.Fatalf("checks %+v dialed %v: only the single address's TCP ports are checked", checks, dialed)
	}
	if !checks[0].Answers || checks[1].Answers {
		t.Fatalf("answers: %+v", checks)
	}
}

// fakeService counts what install asks of the service manager; prepare
// stops the service and registers it again, as the real ones do.
type fakeService struct {
	prepared, started int
	running           bool
}

func (f *fakeService) prepare(p Paths) error {
	f.prepared++
	f.running = false
	return os.MkdirAll(filepath.Dir(p.Key), 0o700)
}
func (*fakeService) owners() (*fileOwner, *fileOwner, error) { return nil, nil, nil }
func (f *fakeService) start() error                          { f.started++; f.running = true; return nil }
func (f *fakeService) stop() error                           { f.running = false; return nil }
func (*fakeService) remove(Paths) error                      { return nil }
func (*fakeService) state() string                           { return "running" }

// fakeServer is the server's link route: it checks the signature with the key
// the body names, as routpost.Link does.
func fakeServer(t *testing.T, links *int) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var in struct {
			Code      string `json:"code"`
			PublicKey string `json:"publicKey"`
			WG        string `json:"wgPublicKey"`
			Machine   struct {
				Name      string `json:"name"`
				MachineID string `json:"machineId"`
			} `json:"machine"`
		}
		if r.URL.Path != "/api/v2/outpost/link" || json.Unmarshal(body, &in) != nil {
			http.Error(w, `{"error":"bad request"}`, http.StatusBadRequest)
			return
		}
		pub, _ := base64.StdEncoding.DecodeString(in.PublicKey)
		sig, _ := base64.StdEncoding.DecodeString(r.Header.Get(headerSignature))
		if len(pub) != ed25519.PublicKeySize || r.Header.Get(headerOutpost) != "" ||
			!ed25519.Verify(pub, SigningString(r.Method, r.URL.Path, "", r.Header.Get(headerTimestamp), body), sig) {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"the request is not signed by this outpost's key","code":"bad_signature"}`))
			return
		}
		if in.Code != "QX7F-29KD-M4TA" {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"this link code is not known; check it, or ask an Admin for a new one","code":"link_code_unknown"}`))
			return
		}
		if in.Machine.MachineID == "" || in.WG == "" {
			http.Error(w, `{"error":"machine"}`, http.StatusBadRequest)
			return
		}
		*links++
		_, _ = w.Write([]byte(`{"outpostId":"outpost-d4k2","name":"Warehouse","confirmed":false}`))
	}))
}

func TestInstallLinksThenAgainReplacesTheListAndKeepsTheKey(t *testing.T) {
	links := 0
	srv := fakeServer(t, &links)
	defer srv.Close()
	dir := t.TempDir()
	p := Paths{Config: filepath.Join(dir, "etc", "config.json"), Key: filepath.Join(dir, "var", "key"), State: filepath.Join(dir, "var", "state.json")}
	old := machineID
	t.Cleanup(func() { machineID = old })
	machineID = func() (string, error) { return "machine-a", nil }
	svc := &fakeService{}
	ctx := context.Background()

	first, _ := ParseReach(nil, true, nil)
	if err := install(ctx, io.Discard, InstallOptions{Code: "QX7F-29KD-M4TA", URL: srv.URL}, first, p, svc); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(p)
	if err != nil || cfg.OutpostID != "outpost-d4k2" || !cfg.Reach.All || cfg.URL != srv.URL || links != 1 {
		t.Fatalf("after linking: %+v %v links=%d", cfg, err, links)
	}
	key1, _ := os.ReadFile(p.Key)

	second, _ := ParseReach([]string{"10.20.0.0/24:1433"}, false, []string{"factory.local"})
	if err := install(ctx, io.Discard, InstallOptions{}, second, p, svc); err != nil {
		t.Fatal(err)
	}
	cfg, _ = LoadConfig(p)
	key2, _ := os.ReadFile(p.Key)
	if links != 1 || !bytes.Equal(key1, key2) || cfg.Reach.All || cfg.Reach.Ranges[0].CIDR != "10.20.0.0/24" || cfg.OutpostID != "outpost-d4k2" {
		t.Fatalf("install again without a code: links=%d key kept=%v config %+v", links, bytes.Equal(key1, key2), cfg)
	}
	if svc.started != 2 {
		t.Fatalf("service started %d times, want 2", svc.started)
	}

	// The same files on another machine: the key does not open there.
	machineID = func() (string, error) { return "machine-b", nil }
	if err := install(ctx, io.Discard, InstallOptions{}, second, p, svc); !errors.Is(err, ErrKeyOtherMachine) {
		t.Fatalf("install again on another machine: %v", err)
	}

	// A wrong code is refused with the server's own sentence.
	err = install(ctx, io.Discard, InstallOptions{Code: "NOPE-NOPE-NOPE"}, second, p, svc)
	if err == nil || !strings.Contains(err.Error(), "link code is not known") {
		t.Fatalf("a wrong code: %v", err)
	}
}

// A code whose link fails changes nothing on the machine: a first install
// registers no service (an MSI rolled back would leave one pointing at a
// deleted program), and installing again leaves the old service running
// with its key and list.
func TestALinkThatFailsChangesNothing(t *testing.T) {
	links := 0
	srv := fakeServer(t, &links)
	defer srv.Close()
	old := machineID
	t.Cleanup(func() { machineID = old })
	machineID = func() (string, error) { return "machine-a", nil }
	dir := t.TempDir()
	p := Paths{Config: filepath.Join(dir, "etc", "config.json"), Key: filepath.Join(dir, "var", "key"), State: filepath.Join(dir, "var", "state.json")}
	all, _ := ParseReach(nil, true, nil)
	ctx := context.Background()

	svc := &fakeService{}
	if err := install(ctx, io.Discard, InstallOptions{Code: "NOPE-NOPE-NOPE", URL: srv.URL}, all, p, svc); err == nil {
		t.Fatal("a wrong code is refused")
	}
	if svc.prepared != 0 || svc.started != 0 {
		t.Fatalf("a first install whose link failed: prepared %d, started %d; want the service never registered", svc.prepared, svc.started)
	}
	if _, err := os.Stat(p.Config); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a first install whose link failed wrote its config: %v", err)
	}

	if err := install(ctx, io.Discard, InstallOptions{Code: "QX7F-29KD-M4TA", URL: srv.URL}, all, p, svc); err != nil {
		t.Fatal(err)
	}
	key, _ := os.ReadFile(p.Key)
	conf, _ := os.ReadFile(p.Config)
	prepared := svc.prepared
	narrow, _ := ParseReach([]string{"10.20.0.0/24:1433"}, false, nil)
	if err := install(ctx, io.Discard, InstallOptions{Code: "NOPE-NOPE-NOPE"}, narrow, p, svc); err == nil {
		t.Fatal("a wrong code is refused")
	}
	key2, _ := os.ReadFile(p.Key)
	conf2, _ := os.ReadFile(p.Config)
	if svc.prepared != prepared || !svc.running || !bytes.Equal(key, key2) || !bytes.Equal(conf, conf2) {
		t.Fatalf("installing again with a code whose link failed: prepared again %v, running %v, key kept %v, config kept %v",
			svc.prepared != prepared, svc.running, bytes.Equal(key, key2), bytes.Equal(conf, conf2))
	}
}

func TestInstallNeedsACodeTheFirstTime(t *testing.T) {
	dir := t.TempDir()
	p := Paths{Config: filepath.Join(dir, "config.json"), Key: filepath.Join(dir, "key"), State: filepath.Join(dir, "state.json")}
	r, _ := ParseReach(nil, true, nil)
	err := install(context.Background(), io.Discard, InstallOptions{}, r, p, &fakeService{})
	if err == nil || !strings.Contains(err.Error(), "--code") {
		t.Fatalf("got %v", err)
	}
}

func TestServerURLMustBeHTTPS(t *testing.T) {
	for _, ok := range []string{"https://cloud.ronja.tech", "https://dev.ronja.tech/", "http://localhost:8161", "http://127.0.0.1:9000"} {
		if _, err := CheckServerURL(ok); err != nil {
			t.Errorf("%s: %v", ok, err)
		}
	}
	for _, bad := range []string{"http://cloud.ronja.tech", "ftp://x", "cloud.ronja.tech", "https://u:p@cloud.ronja.tech"} {
		if _, err := CheckServerURL(bad); err == nil {
			t.Errorf("%s is accepted", bad)
		}
	}
}

func TestWinHTTPBypassEntries(t *testing.T) {
	list := []string{"<local>", "*.corp.example", "10.*", "192.168.*.5", "cloud.ronja.tech"}
	for host, want := range map[string]bool{
		"intranet":         true,
		"a.corp.example":   true,
		"10.20.0.14":       true,
		"192.168.1.5":      true,
		"Cloud.Ronja.Tech": true,
		"110.1.1.1":        false,
		"192.168.1.6":      false,
		"corp.example.com": false,
		"dev.ronja.tech":   false,
	} {
		if got := bypassed(host, list); got != want {
			t.Errorf("%s: bypassed %v, want %v", host, got, want)
		}
	}
}

// Installing again with neither a code nor a list (the MSI's NOSELFUPDATE
// alone) keeps the link, the key and the list, and applies the self-update
// choice; a list is still required with a code.
func TestInstallWithoutACodeOrAListKeepsTheList(t *testing.T) {
	links := 0
	srv := fakeServer(t, &links)
	defer srv.Close()
	old := machineID
	t.Cleanup(func() { machineID = old })
	machineID = func() (string, error) { return "machine-a", nil }
	dir := t.TempDir()
	p := Paths{Config: filepath.Join(dir, "etc", "config.json"), Key: filepath.Join(dir, "var", "key"), State: filepath.Join(dir, "var", "state.json")}
	list, err := ParseReach([]string{"10.20.0.0/24:1433"}, false, []string{"factory.local"})
	if err != nil {
		t.Fatal(err)
	}
	if err := install(context.Background(), io.Discard, InstallOptions{Code: "QX7F-29KD-M4TA", URL: srv.URL}, list, p, &fakeService{}); err != nil {
		t.Fatal(err)
	}
	off := true
	if err := install(context.Background(), io.Discard, InstallOptions{NoSelfUpdate: &off}, Reach{}, p, &fakeService{}); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(p)
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.NoSelfUpdate || len(cfg.Reach.Ranges) != 1 || cfg.Reach.Ranges[0].CIDR != "10.20.0.0/24" || len(cfg.Reach.DNS) != 1 {
		t.Fatalf("after installing with NOSELFUPDATE alone: noSelfUpdate %v, list %+v; want it off and the list kept", cfg.NoSelfUpdate, cfg.Reach)
	}
	if err := install(context.Background(), io.Discard, InstallOptions{Code: "QX7F-29KD-M4TB", URL: srv.URL}, Reach{}, p, &fakeService{}); !errors.Is(err, ErrNoList) {
		t.Fatalf("a new code with no list: %v, want ErrNoList", err)
	}
}
