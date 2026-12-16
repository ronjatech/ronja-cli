package outpost

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// releaseKeysForTest makes a primary and a backup release key, trusts their
// public halves for the test, and answers the private halves.
func releaseKeysForTest(t *testing.T) (primary, backup ed25519.PrivateKey) {
	t.Helper()
	pub1, priv1, _ := ed25519.GenerateKey(nil)
	pub2, priv2, _ := ed25519.GenerateKey(nil)
	oldP, oldB := releaseKeyPrimary, releaseKeyBackup
	t.Cleanup(func() { releaseKeyPrimary, releaseKeyBackup = oldP, oldB })
	releaseKeyPrimary = base64.StdEncoding.EncodeToString(pub1)
	releaseKeyBackup = base64.StdEncoding.EncodeToString(pub2)
	return priv1, priv2
}

// asVersion runs the test as a release build of version.
func asVersion(t *testing.T, version string) {
	t.Helper()
	old := Version
	t.Cleanup(func() { Version = old })
	Version = version
}

// program is a stand-in release file, as large as a program must be.
func program(tag string) []byte {
	return append(bytes.Repeat([]byte{0x7f}, minBinary), []byte(tag)...)
}

func sumOf(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

// fakeRelease is one release on the fake server: the file it serves, the
// checksums it sends and their signature.
type fakeRelease struct {
	version   string
	body      []byte
	checksums []byte
	signature string
}

// signedRelease lists body under its file name for version among other
// lines, and signs the list with key (no key: no signature).
func signedRelease(version string, body []byte, key ed25519.PrivateKey) fakeRelease {
	sums := []byte(sumOf([]byte("the cli")) + "  ronja_" + strings.TrimPrefix(version, "v") + "_linux_amd64.tar.gz\n" +
		sumOf(body) + "  " + ReleaseFile(version, Platform()) + "\n")
	r := fakeRelease{version: version, body: body, checksums: sums}
	if key != nil {
		r.signature = base64.StdEncoding.EncodeToString(ed25519.Sign(key, ReleaseMessage(sums)))
	}
	return r
}

// releaseServer serves the download route (newest) and the release route
// (by version, signed by outpostKey), and counts what it served.
type releaseServer struct {
	*httptest.Server
	mu       sync.Mutex
	releases map[string]fakeRelease
	newest   string
	fetches  int
}

func newReleaseServer(t *testing.T, outpostKey ed25519.PublicKey, releases ...fakeRelease) *releaseServer {
	t.Helper()
	rs := &releaseServer{releases: map[string]fakeRelease{}}
	for _, r := range releases {
		rs.releases[r.version] = r
		rs.newest = r.version
	}
	rs.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rs.mu.Lock()
		defer rs.mu.Unlock()
		var rel fakeRelease
		switch {
		case r.URL.Path == "/api/v2/outpost/download/"+Platform():
			rel = rs.releases[rs.newest]
		case strings.HasPrefix(r.URL.Path, "/api/v2/outpost/release/"):
			sig, _ := base64.StdEncoding.DecodeString(r.Header.Get(headerSignature))
			if r.Header.Get(headerOutpost) != "outpost-x" ||
				!ed25519.Verify(outpostKey, SigningString(r.Method, r.URL.Path, "outpost-x", r.Header.Get(headerTimestamp), nil), sig) {
				http.Error(w, `{"error":"bad signature"}`, http.StatusUnauthorized)
				return
			}
			parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/api/v2/outpost/release/"), "/")
			if len(parts) != 2 || parts[1] != Platform() {
				http.NotFound(w, r)
				return
			}
			var ok bool
			if rel, ok = rs.releases[parts[0]]; !ok {
				http.NotFound(w, r)
				return
			}
		default:
			http.NotFound(w, r)
			return
		}
		rs.fetches++
		w.Header().Set(headerReleaseVersion, rel.version)
		w.Header().Set(headerReleaseChecksums, base64.StdEncoding.EncodeToString(rel.checksums))
		w.Header().Set(headerReleaseSignature, rel.signature)
		_, _ = w.Write(rel.body)
	}))
	t.Cleanup(rs.Close)
	return rs
}

func (rs *releaseServer) served() int {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	return rs.fetches
}

// updateWorker is a worker whose reports are answered by rep and whose
// releases come from srv through the real client.
func updateWorker(t *testing.T, rep reporter, srv *releaseServer, keys *Keys, sleeps *[]time.Duration, maxSleeps int) *Worker {
	t.Helper()
	client, err := NewClient(srv.URL, "", "")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	return &Worker{
		Config:      &Config{URL: srv.URL, OutpostID: "outpost-x", Reach: Reach{All: true}},
		Keys:        keys,
		MachineID:   "machine-a",
		Client:      rep,
		Releases:    client,
		StatePath:   filepath.Join(dir, "state.json"),
		Versions:    filepath.Join(dir, "versions"),
		RequestPath: filepath.Join(dir, "update-request"),
		sleep: func(_ context.Context, d time.Duration) bool {
			*sleeps = append(*sleeps, d)
			return len(*sleeps) < maxSleeps
		},
	}
}

func mustKeys(t *testing.T) *Keys {
	t.Helper()
	k, err := NewKeys()
	if err != nil {
		t.Fatal(err)
	}
	return k
}

// A release that arrives with a bad signature, a signature by a key the
// outpost does not trust, no signature, or a file that does not match its
// signed checksum is refused: nothing is staged, the old version keeps
// running, and the next report names it as failed, so it is not fetched again.
func TestARefusedReleaseLeavesTheOldVersionRunning(t *testing.T) {
	asVersion(t, "v1.0.0")
	primary, _ := releaseKeysForTest(t)
	_, stranger, _ := ed25519.GenerateKey(nil)
	good := program("v1.1.0")
	tampered := signedRelease("v1.1.0", good, primary)
	tampered.body = program("v1.1.0 with something else in it")
	garbled := signedRelease("v1.1.0", good, primary)
	garbled.signature = base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{1}, ed25519.SignatureSize))
	unlisted := signedRelease("v1.1.0", good, nil)
	unlisted.checksums = []byte(sumOf(good) + "  ronja-outpost_1.1.0_plan9_amd64\n")
	unlisted.signature = base64.StdEncoding.EncodeToString(ed25519.Sign(primary, ReleaseMessage(unlisted.checksums)))

	for _, c := range []struct {
		name string
		rel  fakeRelease
		want string
	}{
		{"a bad signature", garbled, "not signed by a Ronja release key"},
		{"a signature by an unknown key", signedRelease("v1.1.0", good, stranger), "not signed by a Ronja release key"},
		{"no signature", signedRelease("v1.1.0", good, nil), "carries no signature"},
		{"a bad checksum", tampered, "does not match its signed checksum"},
		{"checksums that do not list the file", unlisted, "do not list"},
	} {
		t.Run(c.name, func(t *testing.T) {
			keys := mustKeys(t)
			srv := newReleaseServer(t, keys.Outpost.Public().(ed25519.PublicKey), c.rel)
			rep := &fakeReporter{answers: []ReportAnswer{{Confirmed: true, WantedVersion: "v1.1.0"}, {Confirmed: true, WantedVersion: "v1.1.0"}}}
			var sleeps []time.Duration
			w := updateWorker(t, rep, srv, keys, &sleeps, 2)
			if err := w.Run(context.Background()); err != nil {
				t.Fatalf("Run: %v; want the old version to keep reporting", err)
			}
			if len(rep.got) != 2 {
				t.Fatalf("reports: %d, want 2: the old version keeps reporting", len(rep.got))
			}
			if got := rep.got[1].FailedVersion; got != "v1.1.0" {
				t.Fatalf("the next report names %q as failed, want v1.1.0", got)
			}
			if n := srv.served(); n != 1 {
				t.Fatalf("the release was fetched %d times, want once", n)
			}
			if _, err := os.Stat(filepath.Join(w.Versions, nextFile)); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("a refused release was handed to the supervisor")
			}
			left, _ := filepath.Glob(filepath.Join(w.Versions, "*v1.1.0*"))
			temps, _ := filepath.Glob(filepath.Join(w.Versions, ".ronja-outpost-update-*"))
			if left = append(left, temps...); len(left) != 0 {
				t.Fatalf("a refused release left %v behind", left)
			}
			st := LoadState(w.StatePath)
			if st.Update == nil || !st.Update.Failed || !strings.Contains(st.Update.Note, c.want) {
				t.Fatalf("the worker's note: %+v, want a refusal saying %q", st.Update, c.want)
			}
		})
	}
}

// A release signed by the backup key is taken: the worker stages it with its
// release record and hands it to the supervisor.
func TestASignatureByTheBackupKeyIsAccepted(t *testing.T) {
	asVersion(t, "v1.0.0")
	_, backup := releaseKeysForTest(t)
	keys := mustKeys(t)
	srv := newReleaseServer(t, keys.Outpost.Public().(ed25519.PublicKey), signedRelease("v1.1.0", program("v1.1.0"), backup))
	rep := &fakeReporter{answers: []ReportAnswer{{Confirmed: true, WantedVersion: "v1.1.0"}}}
	var sleeps []time.Duration
	w := updateWorker(t, rep, srv, keys, &sleeps, 5)
	if err := w.Run(context.Background()); !errors.Is(err, errUpdateStaged) {
		t.Fatalf("Run: %v, want the release staged", err)
	}
	if next := readVersionFile(filepath.Join(w.Versions, nextFile)); next != "v1.1.0" {
		t.Fatalf("handed %q to the supervisor, want v1.1.0", next)
	}
	if err := verifyStaged(w.Versions, "v1.1.0"); err != nil {
		t.Fatalf("the staged release does not check: %v", err)
	}
	if !rep.got[0].SelfUpdate {
		t.Fatal("the report says self-update is off")
	}
}

// An outpost IT installed with --no-self-update says so in every report and
// fetches nothing the server names.
func TestAnOptedOutOutpostTakesNoWantedVersion(t *testing.T) {
	asVersion(t, "v1.0.0")
	primary, _ := releaseKeysForTest(t)
	keys := mustKeys(t)
	srv := newReleaseServer(t, keys.Outpost.Public().(ed25519.PublicKey), signedRelease("v1.1.0", program("v1.1.0"), primary))
	rep := &fakeReporter{answers: []ReportAnswer{{Confirmed: true, WantedVersion: "v1.1.0"}}}
	var sleeps []time.Duration
	w := updateWorker(t, rep, srv, keys, &sleeps, 2)
	w.Config.NoSelfUpdate = true
	if err := w.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if rep.got[0].SelfUpdate || srv.served() != 0 {
		t.Fatalf("selfUpdate %v, fetches %d: want off, and nothing fetched", rep.got[0].SelfUpdate, srv.served())
	}
}

// stagedForTrial stages version, signed by key, in a new versions directory
// and hands it to the supervisor.
func stagedForTrial(t *testing.T, version string, key ed25519.PrivateKey) string {
	t.Helper()
	dir := t.TempDir()
	body := program(version)
	r := signedRelease(version, body, key)
	tmp := filepath.Join(dir, ".ronja-outpost-update-test")
	if err := os.WriteFile(tmp, body, 0o755); err != nil {
		t.Fatal(err)
	}
	rel := Release{Version: version, File: ReleaseFile(version, Platform()), Checksums: r.checksums, Signature: r.signature}
	if err := stageRelease(dir, rel, tmp); err != nil {
		t.Fatal(err)
	}
	if err := writeVersionFile(filepath.Join(dir, nextFile), version); err != nil {
		t.Fatal(err)
	}
	return dir
}

// stopClock is a process that notes the fake clock when it is stopped.
type stopClock struct {
	*fakeProc
	clock, at *time.Time
}

func (p stopClock) Stop() { *p.at = *p.clock; p.fakeProc.Stop() }

// startLog is a supervisor's Start that records each binary it starts. The
// first len(procs) starts get those processes; later ones exit revoked, which
// ends the supervisor.
type startLog struct {
	binaries []string
	procs    []process
}

func (l *startLog) start(_ context.Context, binary string) (process, error) {
	l.binaries = append(l.binaries, binary)
	if i := len(l.binaries) - 1; i < len(l.procs) {
		return l.procs[i], nil
	}
	return &fakeProc{code: ExitRevoked}, nil
}

// A new release that never reports is stopped once 2 minutes pass, the old
// one starts again, the release is recorded as failed, and the next report
// names it.
func TestANewReleaseThatNeverReportsRollsBackWithinTwoMinutes(t *testing.T) {
	asVersion(t, "v1.0.0")
	primary, _ := releaseKeysForTest(t)
	dir := stagedForTrial(t, "v1.1.0", primary)
	clock := time.Unix(0, 0)
	var stoppedAt time.Time
	silent := stopClock{&fakeProc{code: 1, stopped: make(chan struct{})}, &clock, &stoppedAt}
	log := &startLog{procs: []process{silent}}
	s := &Supervisor{
		Start:     log.start,
		Installed: "/opt/installed/ronja-outpost",
		Versions:  dir,
		Reported:  func(string, time.Time) bool { return false },
		now:       func() time.Time { return clock },
		sleep: func(_ context.Context, d time.Duration) bool {
			clock = clock.Add(d)
			return true
		},
	}
	if err := s.Run(context.Background()); !errors.Is(err, ErrRevoked) {
		t.Fatalf("Run: %v", err)
	}
	if len(log.binaries) != 2 || log.binaries[0] != filepath.Join(dir, "v1.1.0", exeName()) || log.binaries[1] != s.Installed {
		t.Fatalf("started %v; want the new release, then the installed program again", log.binaries)
	}
	if stoppedAt.IsZero() || stoppedAt.Sub(time.Unix(0, 0)) > TrialWindow+trialPoll {
		t.Fatalf("the silent release was stopped after %s; want within %s", stoppedAt.Sub(time.Unix(0, 0)), TrialWindow)
	}
	if got := readVersionFile(filepath.Join(dir, failedFile)); got != "v1.1.0" {
		t.Fatalf("failed: %q, want v1.1.0", got)
	}
	u := loadUpdate(dir)
	if u.Current != "" || u.Trial != "" || !strings.Contains(u.Note, "did not report within 2m0s") {
		t.Fatalf("update state after the rollback: %+v", u)
	}
	if _, err := os.Stat(filepath.Join(dir, "v1.1.0")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("the failed release is still on disk")
	}

	keys := mustKeys(t)
	rep := &fakeReporter{answers: []ReportAnswer{{Confirmed: true, WantedVersion: "v1.1.0"}}}
	var sleeps []time.Duration
	w := updateWorker(t, rep, newReleaseServer(t, keys.Outpost.Public().(ed25519.PublicKey)), keys, &sleeps, 1)
	w.Versions = dir
	if err := w.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if rep.got[0].FailedVersion != "v1.1.0" {
		t.Fatalf("the next report names %q as failed, want v1.1.0", rep.got[0].FailedVersion)
	}
}

// A new release that reports within 2 minutes is kept: it becomes the
// current release, the old one the previous, and it runs on.
func TestANewReleaseThatReportsIsKept(t *testing.T) {
	asVersion(t, "v1.0.0")
	primary, _ := releaseKeysForTest(t)
	dir := stagedForTrial(t, "v1.1.0", primary)
	if err := os.MkdirAll(filepath.Join(dir, "v0.9.0"), 0o755); err != nil {
		t.Fatal(err)
	}
	clock := time.Unix(0, 0)
	reported := make(chan struct{})
	fresh := &fakeProc{code: ExitRevoked, stopped: reported}
	log := &startLog{procs: []process{fresh}}
	polls := 0
	s := &Supervisor{
		Start:     log.start,
		Installed: "/opt/installed/ronja-outpost",
		Versions:  dir,
		Reported: func(v string, _ time.Time) bool {
			polls++
			if polls == 3 && v == "v1.1.0" {
				close(reported)
				return true
			}
			return false
		},
		now:   func() time.Time { return clock },
		sleep: func(_ context.Context, d time.Duration) bool { clock = clock.Add(d); return true },
	}
	if err := s.Run(context.Background()); !errors.Is(err, ErrRevoked) {
		t.Fatalf("Run: %v", err)
	}
	if len(log.binaries) != 1 {
		t.Fatalf("started %v; want the new release only", log.binaries)
	}
	u := loadUpdate(dir)
	if u.Current != "v1.1.0" || u.Previous != "" || u.Trial != "" {
		t.Fatalf("update state after keeping: %+v", u)
	}
	if _, err := os.Stat(filepath.Join(dir, "v0.9.0")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("an old release folder was kept beside the current and previous ones")
	}
	if s.binary(loadUpdate(dir).Current) != filepath.Join(dir, "v1.1.0", exeName()) {
		t.Fatal("the next worker would not start from the kept release")
	}
}

// A staged release whose file changed after the worker checked it is never
// started: the supervisor checks it again with its own keys.
func TestTheSupervisorChecksAStagedReleaseAgain(t *testing.T) {
	asVersion(t, "v1.0.0")
	primary, _ := releaseKeysForTest(t)
	dir := stagedForTrial(t, "v1.1.0", primary)
	if err := os.WriteFile(filepath.Join(dir, "v1.1.0", exeName()), program("not what was signed"), 0o755); err != nil {
		t.Fatal(err)
	}
	log := &startLog{}
	s := &Supervisor{Start: log.start, Installed: "/opt/installed/ronja-outpost", Versions: dir,
		sleep: func(context.Context, time.Duration) bool { return true }}
	if err := s.Run(context.Background()); !errors.Is(err, ErrRevoked) {
		t.Fatalf("Run: %v", err)
	}
	if len(log.binaries) != 1 || log.binaries[0] != s.Installed {
		t.Fatalf("started %v; want only the installed program", log.binaries)
	}
	if got := readVersionFile(filepath.Join(dir, failedFile)); got != "v1.1.0" {
		t.Fatalf("failed: %q, want v1.1.0", got)
	}
}

// A state written under another installed version (a reinstall, a package
// upgrade) reads as empty, so the worker starts from the installed program.
func TestAReinstallStartsFromTheInstalledProgram(t *testing.T) {
	asVersion(t, "v1.0.0")
	dir := t.TempDir()
	if err := saveUpdate(dir, updateState{Current: "v1.1.0"}); err != nil {
		t.Fatal(err)
	}
	Version = "v1.2.0"
	if u := loadUpdate(dir); u.Current != "" {
		t.Fatalf("after a reinstall the worker runs %q, want the installed program", u.Current)
	}
}

// itService is the service manager for IT's update: starting it runs the
// worker, which finds the request, and then the supervisor, as the real
// service does.
type itService struct {
	fakeService
	worker *Worker
	sup    *Supervisor
	runErr error
}

func (s *itService) start() error {
	s.started++
	if err := s.worker.Run(context.Background()); !errors.Is(err, errUpdateStaged) {
		s.runErr = fmt.Errorf("the worker: %v", err)
		return nil
	}
	s.runErr = s.sup.Run(context.Background())
	return nil
}

// ronja-outpost update swaps nothing itself: the running worker fetches the
// newest release, checks its signature and stages it, and the supervisor
// tries it and keeps it only once it reports, as for an update the server
// names. A badly signed newest release is refused the same way.
func TestITsUpdateUsesTheSameVerifiedSwap(t *testing.T) {
	asVersion(t, "v1.0.0")
	primary, _ := releaseKeysForTest(t)
	_, stranger, _ := ed25519.GenerateKey(nil)
	for _, c := range []struct {
		name    string
		key     ed25519.PrivateKey
		current string
		err     string
	}{
		{"signed", primary, "v1.1.0", ""},
		{"signed by an unknown key", stranger, "", "not signed by a Ronja release key"},
	} {
		t.Run(c.name, func(t *testing.T) {
			keys := mustKeys(t)
			srv := newReleaseServer(t, keys.Outpost.Public().(ed25519.PublicKey), signedRelease("v1.1.0", program("v1.1.0"), c.key))
			var sleeps []time.Duration
			w := updateWorker(t, &fakeReporter{}, srv, keys, &sleeps, 1)
			p := Paths{State: w.StatePath, Versions: w.Versions, UpdateRequest: w.RequestPath}
			reported := make(chan struct{})
			sup := &Supervisor{
				Installed: "/opt/installed/ronja-outpost",
				Versions:  w.Versions,
				Start: func(context.Context, string) (process, error) {
					return &fakeProc{code: ExitRevoked, stopped: reported}, nil
				},
				Reported: func(string, time.Time) bool { close(reported); return true },
				sleep:    func(context.Context, time.Duration) bool { return true },
			}
			svc := &itService{worker: w, sup: sup}
			var out bytes.Buffer
			err := requestUpdate(context.Background(), &out, p, svc, time.Now, func(context.Context, time.Duration) bool { return true })
			if c.err == "" {
				if err != nil || !strings.Contains(out.String(), "Updated Ronja Outpost from v1.0.0 to v1.1.0") {
					t.Fatalf("update: %v\n%s", err, out.String())
				}
			} else if err == nil || !strings.Contains(err.Error(), c.err) {
				t.Fatalf("update: %v, want a refusal saying %q", err, c.err)
			}
			if got := loadUpdate(w.Versions).Current; got != c.current {
				t.Fatalf("the worker runs %q, want %q", got, c.current)
			}
			if _, err := os.Stat(p.UpdateRequest); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("the request was left for the next start")
			}
		})
	}
}

// Download keeps a release only when the server sent its version, its
// checksums signed by a release key, and a file of a program's size matching
// its signed checksum; otherwise it leaves nothing behind.
func TestDownloadChecksTheReleaseBeforeKeepingIt(t *testing.T) {
	primary, _ := releaseKeysForTest(t)
	body := program("v1.2.3")
	good := signedRelease("v1.2.3", body, primary)
	small := signedRelease("v1.2.3", []byte("tiny"), primary)
	for _, c := range []struct {
		name, version string
		rel           fakeRelease
		want          string
	}{
		{"kept", "v1.2.3", good, ""},
		{"no version", "", good, "named no release version"},
		{"not a release version", "latest", good, "named no release version"},
		{"no checksums", "v1.2.3", fakeRelease{body: body, signature: good.signature}, "without its checksums"},
		{"too small", "v1.2.3", small, "too small"},
	} {
		t.Run(c.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/api/v2/outpost/download/"+Platform() {
					http.NotFound(w, r)
					return
				}
				w.Header().Set(headerReleaseVersion, c.version)
				if len(c.rel.checksums) > 0 {
					w.Header().Set(headerReleaseChecksums, base64.StdEncoding.EncodeToString(c.rel.checksums))
				}
				w.Header().Set(headerReleaseSignature, c.rel.signature)
				_, _ = io.Copy(w, bytes.NewReader(c.rel.body))
			}))
			defer srv.Close()
			client, err := NewClient(srv.URL, "", "")
			if err != nil {
				t.Fatal(err)
			}
			dir := t.TempDir()
			path, rel, err := client.Download(context.Background(), Platform(), dir)
			left, _ := os.ReadDir(dir)
			if c.want == "" {
				if err != nil || rel.Version != "v1.2.3" || len(left) != 1 || filepath.Dir(path) != dir {
					t.Fatalf("got %q %+v %v, %d files", path, rel, err, len(left))
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("got %v, want an error saying %q", err, c.want)
			}
			if len(left) != 0 {
				t.Fatalf("a refused download left %d files behind", len(left))
			}
		})
	}
}

// A build whose release keys are still the placeholders takes nothing.
func TestPlaceholderReleaseKeysTrustNothing(t *testing.T) {
	oldP, oldB := releaseKeyPrimary, releaseKeyBackup
	t.Cleanup(func() { releaseKeyPrimary, releaseKeyBackup = oldP, oldB })
	releaseKeyPrimary = "PLACEHOLDER: no production release key yet"
	releaseKeyBackup = "PLACEHOLDER: no production release key yet"
	_, priv, _ := ed25519.GenerateKey(nil)
	r := signedRelease("v1.2.3", program("x"), priv)
	rel := Release{Version: "v1.2.3", File: ReleaseFile("v1.2.3", Platform()), Checksums: r.checksums, Signature: r.signature}
	if _, err := rel.expectedSum(); !errors.Is(err, ErrNoReleaseKey) {
		t.Fatalf("got %v, want ErrNoReleaseKey", err)
	}
}

func TestReleaseFileNamesTheGoreleaserFile(t *testing.T) {
	for platform, want := range map[string]string{
		"linux-amd64":       "ronja-outpost_1.2.3_linux_amd64",
		"windows-amd64.exe": "ronja-outpost_1.2.3_windows_amd64.exe",
	} {
		if got := ReleaseFile("v1.2.3", platform); got != want {
			t.Errorf("%s: %q, want %q", platform, got, want)
		}
	}
}

// --no-self-update is recorded in the config; installing again without the
// flag keeps it, and --no-self-update=false turns updates on again.
func TestInstallRecordsTheSelfUpdateOptOut(t *testing.T) {
	links := 0
	srv := fakeServer(t, &links)
	defer srv.Close()
	old := machineID
	t.Cleanup(func() { machineID = old })
	machineID = func() (string, error) { return "machine-a", nil }
	dir := t.TempDir()
	p := Paths{Config: filepath.Join(dir, "etc", "config.json"), Key: filepath.Join(dir, "var", "key"), State: filepath.Join(dir, "var", "state.json")}
	all, _ := ParseReach(nil, true, nil)
	on, off := false, true
	for i, c := range []struct {
		opts InstallOptions
		want bool
	}{
		{InstallOptions{Code: "QX7F-29KD-M4TA", URL: srv.URL, NoSelfUpdate: &off}, true},
		{InstallOptions{}, true},
		{InstallOptions{NoSelfUpdate: &on}, false},
	} {
		if err := install(context.Background(), io.Discard, c.opts, all, p, &fakeService{}); err != nil {
			t.Fatal(err)
		}
		if cfg, err := LoadConfig(p); err != nil || cfg.NoSelfUpdate != c.want {
			t.Fatalf("install %d: noSelfUpdate %v (%v), want %v", i+1, cfg.NoSelfUpdate, err, c.want)
		}
	}
}

// keptRelease stages version, signed by key, as the release the worker runs.
func keptRelease(t *testing.T, version string, key ed25519.PrivateKey) string {
	t.Helper()
	dir := stagedForTrial(t, version, key)
	if err := os.Remove(filepath.Join(dir, nextFile)); err != nil {
		t.Fatal(err)
	}
	if err := saveUpdate(dir, updateState{Current: version}); err != nil {
		t.Fatal(err)
	}
	return dir
}

// The release the worker runs is checked again at every start: one whose
// file changed on disk since it was kept is refused, recorded as failed and
// removed, and the installed program runs instead.
func TestTheSupervisorChecksTheKeptReleaseAtEveryStart(t *testing.T) {
	asVersion(t, "v1.0.0")
	primary, _ := releaseKeysForTest(t)
	dir := keptRelease(t, "v1.1.0", primary)
	if err := os.WriteFile(filepath.Join(dir, "v1.1.0", exeName()), program("not what was signed"), 0o755); err != nil {
		t.Fatal(err)
	}
	var logged []string
	log := &startLog{}
	s := &Supervisor{Start: log.start, Installed: "/opt/installed/ronja-outpost", Versions: dir,
		Logf:  func(format string, args ...any) { logged = append(logged, fmt.Sprintf(format, args...)) },
		sleep: func(context.Context, time.Duration) bool { return true }}
	if err := s.Run(context.Background()); !errors.Is(err, ErrRevoked) {
		t.Fatalf("Run: %v", err)
	}
	if len(log.binaries) != 1 || log.binaries[0] != s.Installed {
		t.Fatalf("started %v; want only the installed program", log.binaries)
	}
	if got := readVersionFile(filepath.Join(dir, failedFile)); got != "v1.1.0" {
		t.Fatalf("failed: %q, want v1.1.0", got)
	}
	if u := loadUpdate(dir); u.Current != "" {
		t.Fatalf("the worker still runs %q", u.Current)
	}
	if _, err := os.Stat(filepath.Join(dir, "v1.1.0")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("the refused release is still on disk")
	}
	if !strings.Contains(strings.Join(logged, "\n"), "v1.1.0") {
		t.Fatalf("the log does not name the refused release: %q", logged)
	}

	// An unchanged kept release starts as before.
	dir = keptRelease(t, "v1.1.0", primary)
	log = &startLog{}
	s = &Supervisor{Start: log.start, Installed: "/opt/installed/ronja-outpost", Versions: dir,
		sleep: func(context.Context, time.Duration) bool { return true }}
	if err := s.Run(context.Background()); !errors.Is(err, ErrRevoked) {
		t.Fatalf("Run: %v", err)
	}
	if len(log.binaries) != 1 || log.binaries[0] != filepath.Join(dir, "v1.1.0", exeName()) {
		t.Fatalf("started %v; want the kept release", log.binaries)
	}
}

// exitProc exits with code once released, and closes exited once its exit
// is known. It is held until the supervisor's first poll: released at once,
// the supervisor could see the exit before that poll, and the poll would
// rightly find no report.
type exitProc struct {
	code            int
	release, exited chan struct{}
	once            sync.Once
}

func newExitProc(code int) *exitProc {
	return &exitProc{code: code, release: make(chan struct{}), exited: make(chan struct{})}
}

func (p *exitProc) Wait() int { <-p.release; close(p.exited); return p.code }
func (p *exitProc) Stop()     { p.once.Do(func() { close(p.release) }) }

// exitInSleep is the supervisor's sleep between polls: p exits, and the
// sleep ends once the supervisor can see that exit.
func (p *exitProc) exitInSleep() {
	p.Stop()
	<-p.exited
	time.Sleep(20 * time.Millisecond)
}

// A new release that reports and then exits within one poll, as it does
// when it stages the next release at once, is kept, not recorded as failed.
func TestATrialThatReportsAndExitsWithinOnePollIsKept(t *testing.T) {
	asVersion(t, "v1.0.0")
	primary, _ := releaseKeysForTest(t)
	dir := stagedForTrial(t, "v1.1.0", primary)
	quick := newExitProc(ExitUpdate)
	log := &startLog{procs: []process{quick}}
	polls := 0
	s := &Supervisor{
		Start:     log.start,
		Installed: "/opt/installed/ronja-outpost",
		Versions:  dir,
		// The report lands only after the exit, so the supervisor learns of
		// the exit first.
		Reported: func(string, time.Time) bool { polls++; return polls > 1 },
		sleep: func(context.Context, time.Duration) bool {
			quick.exitInSleep()
			return true
		},
	}
	if err := s.Run(context.Background()); !errors.Is(err, ErrRevoked) {
		t.Fatalf("Run: %v", err)
	}
	if got := readVersionFile(filepath.Join(dir, failedFile)); got != "" {
		t.Fatalf("failed: %q, want none", got)
	}
	if u := loadUpdate(dir); u.Current != "v1.1.0" {
		t.Fatalf("update state: %+v, want v1.1.0 kept", u)
	}
}

// stageNext stages version, signed by key, in dir and hands it to the
// supervisor, as a worker does before it exits with ExitUpdate.
func stageNext(t *testing.T, dir, version string, key ed25519.PrivateKey) {
	t.Helper()
	body := program(version)
	r := signedRelease(version, body, key)
	tmp := filepath.Join(dir, ".ronja-outpost-update-"+version)
	if err := os.WriteFile(tmp, body, 0o755); err != nil {
		t.Error(err)
		return
	}
	rel := Release{Version: version, File: ReleaseFile(version, Platform()), Checksums: r.checksums, Signature: r.signature}
	if err := stageRelease(dir, rel, tmp); err != nil {
		t.Error(err)
		return
	}
	if err := writeVersionFile(filepath.Join(dir, nextFile), version); err != nil {
		t.Error(err)
	}
}

// keptThenExits is a trial worker that exits with ExitUpdate once the
// supervisor has recorded it kept.
type keptThenExits struct{ dir string }

func (p keptThenExits) Wait() int {
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		if readUpdateState(p.dir).Current == "v1.1.0" {
			return ExitUpdate
		}
	}
	return 1
}
func (keptThenExits) Stop() {}

// A trial that reports and at once stages the next release the server names
// is kept, and the next release is tried, not recorded as failed: whether it
// exits before the supervisor's poll sees the report, or after the poll kept
// it.
func TestATrialThatStagesTheNextReleaseHasItTried(t *testing.T) {
	asVersion(t, "v1.0.0")
	primary, _ := releaseKeysForTest(t)
	for _, c := range []struct {
		name string
		proc func(dir string) process
		// reported answers the supervisor's polls for v1.1.0; sleep is its
		// wait between them.
		reported func() bool
		sleep    func(p process)
	}{
		{
			// The report lands only after the exit, so the supervisor learns
			// of the exit first.
			name:     "exits within one poll",
			proc:     func(string) process { return newExitProc(ExitUpdate) },
			reported: func() func() bool { polls := 0; return func() bool { polls++; return polls > 1 } }(),
			sleep: func(p process) {
				if e, ok := p.(*exitProc); ok {
					e.exitInSleep()
				}
			},
		},
		{
			name:     "exits after the poll kept it",
			proc:     func(dir string) process { return keptThenExits{dir} },
			reported: func() bool { return true },
			sleep:    func(process) {},
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := stagedForTrial(t, "v1.1.0", primary)
			trialPath, nextPath := filepath.Join(dir, "v1.1.0", exeName()), filepath.Join(dir, "v1.2.0", exeName())
			trialProc := c.proc(dir)
			var started []string
			s := &Supervisor{
				Start: func(_ context.Context, binary string) (process, error) {
					started = append(started, binary)
					if binary == trialPath && len(started) == 1 {
						stageNext(t, dir, "v1.2.0", primary)
						return trialProc, nil
					}
					return &fakeProc{code: ExitRevoked}, nil
				},
				Installed: "/opt/installed/ronja-outpost",
				Versions:  dir,
				Reported:  func(v string, _ time.Time) bool { return v == "v1.1.0" && c.reported() },
				sleep:     func(context.Context, time.Duration) bool { c.sleep(trialProc); return true },
			}
			if err := s.Run(context.Background()); !errors.Is(err, ErrRevoked) {
				t.Fatalf("Run: %v", err)
			}
			if got := readVersionFile(filepath.Join(dir, failedFile)); got != "" {
				t.Fatalf("failed: %q, want none", got)
			}
			if len(started) != 2 || started[0] != trialPath || started[1] != nextPath {
				t.Fatalf("started %v; want v1.1.0, then v1.2.0", started)
			}
		})
	}
}

// The first report of a release on trial is saved before the worker fetches
// a newer release the server names in its answer, so the supervisor sees the
// trial report while the fetch runs and keeps the release.
func TestATrialToldToFetchANewerReleaseAtOnceHasReportedFirst(t *testing.T) {
	asVersion(t, "v1.1.0")
	keys := mustKeys(t)
	rep := &fakeReporter{answers: []ReportAnswer{{Confirmed: true, WantedVersion: "v1.2.0"}}}
	var sleeps []time.Duration
	w := updateWorker(t, rep, newReleaseServer(t, keys.Outpost.Public().(ed25519.PublicKey)), keys, &sleeps, 1)
	started := time.Now()
	fetch := &checkingReleaser{check: func() bool { return reportedSince(w.StatePath)("v1.1.0", started) }}
	w.Releases = fetch
	if err := w.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if fetch.calls != 1 || !fetch.reported {
		t.Fatalf("fetches %d, report saved before the fetch: %v; want one fetch, after the report was saved", fetch.calls, fetch.reported)
	}
}

// checkingReleaser runs check when a release is fetched or downloaded, and
// fails the fetch.
type checkingReleaser struct {
	check    func() bool
	calls    int
	reported bool
}

func (r *checkingReleaser) FetchRelease(context.Context, string, ed25519.PrivateKey, string, string, string) (string, Release, error) {
	r.calls++
	r.reported = r.check()
	return "", Release{}, errors.New("unreachable")
}

func (r *checkingReleaser) Download(ctx context.Context, platform, dir string) (string, Release, error) {
	return r.FetchRelease(ctx, "", nil, "", platform, dir)
}

// The supervisor checks the staged file under the name the release gives
// this platform, not the name release.json claims.
func TestTheStagedFileIsCheckedUnderItsOwnName(t *testing.T) {
	asVersion(t, "v1.0.0")
	primary, _ := releaseKeysForTest(t)
	dir := t.TempDir()
	body := program("v1.1.0")
	other := program("another platform's file")
	sums := []byte(sumOf(body) + "  " + ReleaseFile("v1.1.0", Platform()) + "\n" +
		sumOf(other) + "  ronja-outpost_1.1.0_plan9_amd64\n")
	rel := Release{Version: "v1.1.0", File: "ronja-outpost_1.1.0_plan9_amd64", Checksums: sums,
		Signature: base64.StdEncoding.EncodeToString(ed25519.Sign(primary, ReleaseMessage(sums)))}
	tmp := filepath.Join(dir, ".ronja-outpost-update-test")
	if err := os.WriteFile(tmp, other, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := stageRelease(dir, rel, tmp); err != nil {
		t.Fatal(err)
	}
	if err := verifyStaged(dir, "v1.1.0"); err == nil {
		t.Fatal("another platform's file was accepted under the name release.json gave it")
	}
}

// A failed release is named in reports for 24 hours; after that the worker
// takes it again, so an outage during a rollout does not strand the fix.
func TestAFailedReleaseIsTriedAgainAfterADay(t *testing.T) {
	asVersion(t, "v1.0.0")
	primary, _ := releaseKeysForTest(t)
	for _, c := range []struct {
		name   string
		age    time.Duration
		failed string
	}{
		{"failed an hour ago", time.Hour, "v1.1.0"},
		{"failed 25 hours ago", 25 * time.Hour, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			keys := mustKeys(t)
			srv := newReleaseServer(t, keys.Outpost.Public().(ed25519.PublicKey), signedRelease("v1.1.0", program("v1.1.0"), primary))
			rep := &fakeReporter{answers: []ReportAnswer{{Confirmed: true, WantedVersion: "v1.1.0"}}}
			var sleeps []time.Duration
			w := updateWorker(t, rep, srv, keys, &sleeps, 1)
			path := filepath.Join(w.Versions, failedFile)
			if err := writeVersionFile(path, "v1.1.0"); err != nil {
				t.Fatal(err)
			}
			at := time.Now().Add(-c.age)
			if err := os.Chtimes(path, at, at); err != nil {
				t.Fatal(err)
			}
			err := w.Run(context.Background())
			if got := rep.got[0].FailedVersion; got != c.failed {
				t.Fatalf("the report names %q as failed, want %q", got, c.failed)
			}
			if staged := errors.Is(err, errUpdateStaged); staged != (c.failed == "") {
				t.Fatalf("Run: %v; want the release staged only once its failure expired", err)
			}
		})
	}
}

// A trial the whole service dies with (the machine stops, the new release
// takes the service down) is started at most 3 times; then it is recorded as
// failed and the old release runs.
func TestATrialTheServiceDiesWithIsStartedAtMostThreeTimes(t *testing.T) {
	asVersion(t, "v1.0.0")
	primary, _ := releaseKeysForTest(t)
	for _, c := range []struct {
		attempts int
		tried    bool
	}{{2, true}, {3, false}} {
		t.Run(fmt.Sprintf("after %d", c.attempts), func(t *testing.T) {
			dir := stagedForTrial(t, "v1.1.0", primary)
			if err := os.Remove(filepath.Join(dir, nextFile)); err != nil {
				t.Fatal(err)
			}
			if err := saveUpdate(dir, updateState{Trial: "v1.1.0", Attempts: c.attempts}); err != nil {
				t.Fatal(err)
			}
			log := &startLog{}
			s := &Supervisor{Start: log.start, Installed: "/opt/installed/ronja-outpost", Versions: dir,
				Reported: func(string, time.Time) bool { return false },
				sleep:    func(context.Context, time.Duration) bool { return true }}
			if err := s.Run(context.Background()); !errors.Is(err, ErrRevoked) {
				t.Fatalf("Run: %v", err)
			}
			if tried := log.binaries[0] == filepath.Join(dir, "v1.1.0", exeName()); tried != c.tried {
				t.Fatalf("started %v; want the trial started again: %v", log.binaries, c.tried)
			}
			if !c.tried {
				if got := readVersionFile(filepath.Join(dir, failedFile)); got != "v1.1.0" {
					t.Fatalf("failed: %q, want v1.1.0", got)
				}
				if log.binaries[0] != s.Installed {
					t.Fatalf("started %v; want the installed program", log.binaries)
				}
			}
		})
	}
}

// ronja-outpost update run from a program of another version than the
// installed one still waits for the trial the service runs.
func TestITsUpdateFromAnotherVersionWaitsForTheTrial(t *testing.T) {
	asVersion(t, "v1.0.0")
	dir := t.TempDir()
	p := Paths{State: filepath.Join(dir, "state.json"), Versions: filepath.Join(dir, "versions"), UpdateRequest: filepath.Join(dir, "update-request")}
	write := func(u updateState) {
		t.Helper()
		b, _ := json.Marshal(u)
		if err := os.MkdirAll(p.Versions, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(p.Versions, updateFile), b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(updateState{Supervisor: "v0.9.0"})
	sleeps := 0
	sleep := func(context.Context, time.Duration) bool {
		sleeps++
		switch sleeps {
		case 1:
			write(updateState{Supervisor: "v0.9.0", Trial: "v1.1.0", Attempts: 1})
			_ = os.Remove(p.UpdateRequest)
		case 3:
			write(updateState{Supervisor: "v0.9.0", Current: "v1.1.0", At: time.Now(), Note: "updated to v1.1.0"})
		}
		return true
	}
	var out bytes.Buffer
	if err := requestUpdate(context.Background(), &out, p, &fakeService{}, time.Now, sleep); err != nil {
		t.Fatalf("update: %v\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), "Updated Ronja Outpost from v0.9.0 to v1.1.0") {
		t.Fatalf("update said:\n%s", out.String())
	}
}

// deadlineReleaser records the deadline of each fetch and fails it as an
// unreachable server would, or as fail says.
type deadlineReleaser struct {
	now       func() time.Time
	deadlines []time.Duration
	at        []time.Time
	fail      func() error
}

func (r *deadlineReleaser) FetchRelease(ctx context.Context, _ string, _ ed25519.PrivateKey, _, _, _ string) (string, Release, error) {
	d, ok := ctx.Deadline()
	if !ok {
		d = time.Time{}
	}
	r.deadlines = append(r.deadlines, time.Until(d))
	r.at = append(r.at, r.now())
	if r.fail != nil {
		return "", Release{}, r.fail()
	}
	return "", Release{}, errors.New("fetch the release: HTTP 503: busy")
}

func (r *deadlineReleaser) Download(ctx context.Context, _, _ string) (string, Release, error) {
	return r.FetchRelease(ctx, "", nil, "", "", "")
}

// deadlineReporter records each report's deadline.
type deadlineReporter struct {
	fakeReporter
	deadlines []time.Duration
}

func (r *deadlineReporter) Report(ctx context.Context, id string, key ed25519.PrivateKey, rep Report) (ReportAnswer, error) {
	d, ok := ctx.Deadline()
	if !ok {
		d = time.Time{}
	}
	r.deadlines = append(r.deadlines, time.Until(d))
	return r.fakeReporter.Report(ctx, id, key, rep)
}

// A report that stalls is cut after a minute and a release download after
// ten, so neither holds back the reports the server's quiet rule reads.
func TestEachReportAndDownloadHasADeadline(t *testing.T) {
	asVersion(t, "v1.0.0")
	keys := mustKeys(t)
	rep := &deadlineReporter{fakeReporter: fakeReporter{answers: []ReportAnswer{{Confirmed: true, WantedVersion: "v1.1.0"}}}}
	var sleeps []time.Duration
	w := updateWorker(t, rep, newReleaseServer(t, keys.Outpost.Public().(ed25519.PublicKey)), keys, &sleeps, 1)
	rel := &deadlineReleaser{now: time.Now}
	w.Releases = rel
	if err := w.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(rep.deadlines) != 1 || rep.deadlines[0] <= 0 || rep.deadlines[0] > time.Minute {
		t.Fatalf("report deadlines %v, want one within a minute", rep.deadlines)
	}
	if len(rel.deadlines) != 1 || rel.deadlines[0] <= 9*time.Minute || rel.deadlines[0] > 10*time.Minute {
		t.Fatalf("download deadlines %v, want one of ten minutes", rel.deadlines)
	}
}

// A release that cannot be fetched (a busy server, a proxy that cuts long
// downloads) is fetched again after 5 minutes, then 30, then every 2 hours,
// and is never recorded as failed, so the server keeps naming it. The note
// status prints carries the worker's clock.
func TestAFailingDownloadBacksOffPerVersion(t *testing.T) {
	asVersion(t, "v1.0.0")
	keys := mustKeys(t)
	rep := &fakeReporter{}
	for range 100 {
		rep.answers = append(rep.answers, ReportAnswer{Confirmed: true, WantedVersion: "v1.1.0"})
	}
	clock := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	var sleeps []time.Duration
	w := updateWorker(t, rep, newReleaseServer(t, keys.Outpost.Public().(ed25519.PublicKey)), keys, &sleeps, 100)
	w.now = func() time.Time { return clock }
	w.sleep = func(_ context.Context, d time.Duration) bool {
		sleeps = append(sleeps, d)
		clock = clock.Add(d)
		return len(sleeps) < 100
	}
	rel := &deadlineReleaser{now: w.now}
	w.Releases = rel
	if err := w.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	want := []time.Duration{5 * time.Minute, 30 * time.Minute, 2 * time.Hour, 2 * time.Hour}
	if len(rel.at) < len(want)+1 {
		t.Fatalf("fetched at %v; want a fetch after each wait %v", rel.at, want)
	}
	for i, min := range want {
		if gap := rel.at[i+1].Sub(rel.at[i]); gap < min || gap > min+ReportEvery+ReportEvery/10 {
			t.Errorf("wait before fetch %d: %s, want %s, give or take a report", i+2, gap, min)
		}
	}
	for i, r := range rep.got {
		if r.FailedVersion != "" {
			t.Fatalf("report %d names %q as failed; a fetch that fails is not a failed release", i+1, r.FailedVersion)
		}
	}
	st := LoadState(w.StatePath)
	if st.Update == nil || !st.Update.At.Equal(rel.at[len(rel.at)-1]) {
		t.Fatalf("the note %+v, want it stamped at the last fetch %s", st.Update, rel.at[len(rel.at)-1])
	}
}

// A release that arrives and fails its signature is refused at once, with no
// backoff: the next report names it failed.
func TestARefusalIsNotBackedOff(t *testing.T) {
	asVersion(t, "v1.0.0")
	keys := mustKeys(t)
	rep := &fakeReporter{answers: []ReportAnswer{{Confirmed: true, WantedVersion: "v1.1.0"}, {Confirmed: true, WantedVersion: "v1.1.0"}}}
	var sleeps []time.Duration
	w := updateWorker(t, rep, newReleaseServer(t, keys.Outpost.Public().(ed25519.PublicKey)), keys, &sleeps, 2)
	w.Releases = &deadlineReleaser{now: time.Now, fail: func() error { return refused("not signed by a Ronja release key") }}
	if err := w.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := rep.got[1].FailedVersion; got != "v1.1.0" {
		t.Fatalf("the next report names %q as failed, want v1.1.0", got)
	}
}

// clockReporter answers as fakeReporter does, records when each report
// starts, and takes a minute of the test's clock, as a report that runs into
// its deadline does.
type clockReporter struct {
	fakeReporter
	clock   *time.Time
	started []time.Time
}

func (r *clockReporter) Report(ctx context.Context, id string, key ed25519.PrivateKey, rep Report) (ReportAnswer, error) {
	r.started = append(r.started, *r.clock)
	*r.clock = r.clock.Add(reportTimeout)
	return r.fakeReporter.Report(ctx, id, key, rep)
}

// clockWorker is an updateWorker on a test clock that each sleep advances,
// and whose fetches run into their deadline.
func clockWorker(t *testing.T, rep *clockReporter, maxSleeps int) (*Worker, *[]time.Duration) {
	t.Helper()
	keys := mustKeys(t)
	clock := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	rep.clock = &clock
	var sleeps []time.Duration
	w := updateWorker(t, rep, newReleaseServer(t, keys.Outpost.Public().(ed25519.PublicKey)), keys, &sleeps, maxSleeps)
	w.now = func() time.Time { return clock }
	w.sleep = func(_ context.Context, d time.Duration) bool {
		sleeps = append(sleeps, d)
		clock = clock.Add(d)
		return len(sleeps) < maxSleeps
	}
	w.Releases = &deadlineReleaser{now: w.now, fail: func() error {
		clock = clock.Add(downloadTimeout)
		return context.DeadlineExceeded
	}}
	return w, &sleeps
}

// A download that runs into its ten-minute deadline is waited out of the
// next report's wait, so the next report starts inside the server's
// 15-minute quiet line.
func TestASlowDownloadDoesNotDelayTheNextReportPastTheQuietLine(t *testing.T) {
	asVersion(t, "v1.0.0")
	rep := &clockReporter{fakeReporter: fakeReporter{answers: []ReportAnswer{{Confirmed: true, WantedVersion: "v1.1.0"}}}}
	w, sleeps := clockWorker(t, rep, 2)
	if err := w.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if (*sleeps)[0] != 0 {
		t.Fatalf("slept %s after a ten-minute download, want 0", (*sleeps)[0])
	}
	if len(rep.started) < 2 {
		t.Fatalf("reports started at %v, want two", rep.started)
	}
	if gap := rep.started[1].Sub(rep.started[0]); gap >= 15*time.Minute {
		t.Fatalf("the next report started %s after the previous, want under 15 minutes", gap)
	}
}

// A failing report's backoff does not shrink by the time the report took.
func TestAFailingReportsBackoffIsNotShortenedByTheReport(t *testing.T) {
	asVersion(t, "v1.0.0")
	rep := &clockReporter{fakeReporter: fakeReporter{errs: []error{errors.New("connection refused")}}}
	w, sleeps := clockWorker(t, rep, 1)
	if err := w.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if d := (*sleeps)[0]; d < backoffFirst/2 || d > backoffFirst {
		t.Fatalf("waited %s after a failed report, want within [%s, %s]", d, backoffFirst/2, backoffFirst)
	}
}

// IT's update request is taken after the first report, so the report the
// server's quiet rule reads is not held back by a download.
func TestITsRequestIsTakenAfterTheFirstReport(t *testing.T) {
	asVersion(t, "v1.0.0")
	rep := &fakeReporter{}
	var sleeps []time.Duration
	keys := mustKeys(t)
	w := updateWorker(t, rep, newReleaseServer(t, keys.Outpost.Public().(ed25519.PublicKey)), keys, &sleeps, 1)
	if err := os.WriteFile(w.RequestPath, []byte("now\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	fetch := &checkingReleaser{check: func() bool {
		rep.mu.Lock()
		defer rep.mu.Unlock()
		return len(rep.got) == 1
	}}
	w.Releases = fetch
	if err := w.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if fetch.calls != 1 || !fetch.reported {
		t.Fatalf("fetches %d, after the first report: %v; want one fetch, after it", fetch.calls, fetch.reported)
	}
	if _, err := os.Stat(w.RequestPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("the request was left for the next start")
	}
}
