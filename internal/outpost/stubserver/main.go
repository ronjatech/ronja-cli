// Command stubserver stands in for Ronja's outpost routes in the service
// tests of .github/workflows/cli_test.yml: it links any code, checks every
// signature as the server does, and counts reports. GET /stats answers the
// counts and what the last report said; POST /revoke makes every later report
// answer revoked. Never released.
//
// With -releases, it also serves releases as the server does, from
// <dir>/<version>/ (the release file, checksums.txt and checksums.txt.sig):
// POST /want?version=… names the wanted version in report answers, POST
// /newest?version=… is what the download route hands out, and POST
// /refuse?version=… refuses every report from that version, as a release
// that cannot report would fail.
package main

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"flag"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"sync"

	"github.com/ronjatech/ronja-cli/internal/outpost"
)

type stub struct {
	mu        sync.Mutex
	key       ed25519.PublicKey
	links     int
	reports   int
	revoked   bool
	machineID string

	releases                string
	want, newest, refuse    string
	lastVersion, lastFailed string
	lastSelfUpdate, fetched bool
}

func (s *stub) verify(r *http.Request, body []byte, outpostID string, key ed25519.PublicKey) bool {
	sig, err := base64.StdEncoding.DecodeString(r.Header.Get("X-Ronja-Signature"))
	return err == nil && len(key) == ed25519.PublicKeySize &&
		ed25519.Verify(key, outpost.SigningString(r.Method, r.URL.Path, outpostID, r.Header.Get("X-Ronja-Timestamp"), body), sig)
}

func (s *stub) link(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	var in struct {
		PublicKey string `json:"publicKey"`
		Machine   struct {
			MachineID string `json:"machineId"`
		} `json:"machine"`
	}
	_ = json.Unmarshal(body, &in)
	key, _ := base64.StdEncoding.DecodeString(in.PublicKey)
	if !s.verify(r, body, "", key) {
		http.Error(w, `{"error":"bad signature","code":"bad_signature"}`, http.StatusUnauthorized)
		return
	}
	s.mu.Lock()
	s.key, s.links, s.machineID, s.revoked = key, s.links+1, in.Machine.MachineID, false
	s.mu.Unlock()
	_, _ = w.Write([]byte(`{"outpostId":"outpost-stub","name":"Stub","confirmed":false}`))
}

func (s *stub) report(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	s.mu.Lock()
	defer s.mu.Unlock()
	var in struct {
		MachineID     string `json:"machineId"`
		Version       string `json:"version"`
		SelfUpdate    bool   `json:"selfUpdate"`
		FailedVersion string `json:"failedVersion"`
	}
	_ = json.Unmarshal(body, &in)
	if r.Header.Get("X-Ronja-Outpost") != "outpost-stub" || !s.verify(r, body, "outpost-stub", s.key) || in.MachineID != s.machineID {
		http.Error(w, `{"error":"bad signature","code":"bad_signature"}`, http.StatusUnauthorized)
		return
	}
	if in.Version != "" && in.Version == s.refuse {
		http.Error(w, `{"error":"this stub refuses reports from this version"}`, http.StatusServiceUnavailable)
		return
	}
	s.reports++
	s.lastVersion, s.lastFailed, s.lastSelfUpdate = in.Version, in.FailedVersion, in.SelfUpdate
	ans := map[string]any{"confirmed": !s.revoked, "revoked": s.revoked}
	if !s.revoked && in.SelfUpdate && s.want != "" && s.want != in.Version && s.want != in.FailedVersion {
		ans["wantedVersion"] = s.want
	}
	_ = json.NewEncoder(w).Encode(ans)
}

// serveRelease answers one release file with its version, checksums and
// signature in the headers the server's routes use.
func (s *stub) serveRelease(w http.ResponseWriter, version, platform string) {
	name := outpost.ReleaseFile(version, platform)
	dir := filepath.Join(s.releases, filepath.Base(version))
	body, err1 := os.ReadFile(filepath.Join(dir, name))
	sums, err2 := os.ReadFile(filepath.Join(dir, "checksums.txt"))
	sig, err3 := os.ReadFile(filepath.Join(dir, "checksums.txt.sig"))
	if err1 != nil || err2 != nil || err3 != nil {
		http.Error(w, `{"error":"no such release"}`, http.StatusNotFound)
		return
	}
	s.fetched = true
	w.Header().Set("X-Ronja-Outpost-Version", version)
	w.Header().Set("X-Ronja-Outpost-Checksums", base64.StdEncoding.EncodeToString(sums))
	w.Header().Set("X-Ronja-Outpost-Signature", string(sig))
	_, _ = w.Write(body)
}

func (s *stub) release(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if r.Header.Get("X-Ronja-Outpost") != "outpost-stub" || !s.verify(r, nil, "outpost-stub", s.key) {
		http.Error(w, `{"error":"bad signature","code":"bad_signature"}`, http.StatusUnauthorized)
		return
	}
	s.serveRelease(w, r.PathValue("version"), r.PathValue("platform"))
}

func (s *stub) download(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.serveRelease(w, s.newest, r.PathValue("platform"))
}

func (s *stub) set(field *string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		*field = r.URL.Query().Get("version")
		s.mu.Unlock()
	}
}

func main() {
	addr := flag.String("addr", "127.0.0.1:18761", "listen address")
	releases := flag.String("releases", "", "a directory of releases to serve, <dir>/<version>/")
	flag.Parse()
	s := &stub{releases: *releases}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/v2/outpost/link", s.link)
	mux.HandleFunc("POST /api/v2/outpost/report", s.report)
	mux.HandleFunc("GET /api/v2/outpost/release/{version}/{platform}", s.release)
	mux.HandleFunc("GET /api/v2/outpost/download/{platform}", s.download)
	mux.HandleFunc("POST /want", s.set(&s.want))
	mux.HandleFunc("POST /newest", s.set(&s.newest))
	mux.HandleFunc("POST /refuse", s.set(&s.refuse))
	mux.HandleFunc("POST /revoke", func(w http.ResponseWriter, _ *http.Request) {
		s.mu.Lock()
		s.revoked = true
		s.mu.Unlock()
	})
	mux.HandleFunc("GET /stats", func(w http.ResponseWriter, _ *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"links": s.links, "reports": s.reports, "revoked": s.revoked,
			"version": s.lastVersion, "failedVersion": s.lastFailed, "selfUpdate": s.lastSelfUpdate, "fetched": s.fetched})
	})
	log.Printf("stub outpost server on %s", *addr)
	log.Fatal(http.ListenAndServe(*addr, mux))
}
