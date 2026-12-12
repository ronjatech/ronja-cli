package commands

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ronjatech/ronja-cli/internal/api"
	"github.com/ronjatech/ronja-cli/internal/config"
)

// trustFake answers a trusted device flow, approving on the first poll, and
// the revoke of one's own token. It records the start's body and bearer and
// every revoked id.
type trustFake struct {
	url          string
	start        map[string]any
	bearer       string
	revoked      []string
	revokeBearer string
}

func newTrustFake(t *testing.T, tenantID string, expiresAt time.Time) *trustFake {
	t.Helper()
	f := &trustFake{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "POST" && r.URL.Path == "/api/v2/authentication/cli/device":
			f.bearer = r.Header.Get("Authorization")
			if err := json.NewDecoder(r.Body).Decode(&f.start); err != nil {
				t.Errorf("decode device start: %v", err)
			}
			writeJSON(w, api.DeviceStart{DeviceCode: "dev", UserCode: "ABCD-EFGH", ExpiresIn: 600,
				VerificationURI: "http://x/cli-auth", VerificationURIComplete: "http://x/cli-auth?code=ABCD-EFGH"})
		case r.Method == "POST" && r.URL.Path == "/api/v2/authentication/cli/token":
			writeJSON(w, api.DeviceToken{Token: "trusted-value", TokenID: "tok-trusted", TokenName: "ronja-cli on test",
				UserID: "user-1", TenantID: tenantID, ExpiresAt: expiresAt.UTC().Format(time.RFC3339)})
		case r.Method == "DELETE" && len(r.URL.Path) > len("/api/v2/authentication/token-mine/"):
			f.revoked = append(f.revoked, r.URL.Path[len("/api/v2/authentication/token-mine/"):])
			f.revokeBearer = r.Header.Get("Authorization")
			w.WriteHeader(http.StatusOK)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			http.Error(w, "not found", http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	f.url = srv.URL
	return f
}

func TestTrustStoresTheTokenBesideTheProfileAndEndRevokesIt(t *testing.T) {
	loginEnv(t)
	fake := newTrustFake(t, "ten-midas", time.Now().Add(time.Hour))
	writeProfiles(t, "midas", testProfile{Name: "midas", URL: fake.url, TenantID: "ten-midas", TenantName: "Midas", Token: "usual-value"})

	if _, err := runCLI(t, t.TempDir(), "trust", "--for", "2h", "--no-browser"); err != nil {
		t.Fatalf("trust: %v", err)
	}
	if fake.bearer != "Bearer usual-value" || fake.start["trustedFor"] != "2h0m0s" {
		t.Errorf("the start sent bearer %q, body %v; want the profile's usual token and trustedFor 2h", fake.bearer, fake.start)
	}
	p := loadProfiles(t).Profiles["midas"]
	if p == nil || p.Token != "usual-value" || p.Trusted == nil || p.Trusted.Token != "trusted-value" || p.Trusted.TokenID != "tok-trusted" {
		t.Fatalf("profile after trust = %+v; want the usual token kept and the trusted one beside it", p)
	}

	if _, err := runCLI(t, t.TempDir(), "trust", "end"); err != nil {
		t.Fatalf("trust end: %v", err)
	}
	if len(fake.revoked) != 1 || fake.revoked[0] != "tok-trusted" {
		t.Errorf("trust end revoked %v, want [tok-trusted]", fake.revoked)
	}
	if p := loadProfiles(t).Profiles["midas"]; p == nil || p.Trusted != nil || p.Token != "usual-value" {
		t.Errorf("profile after trust end = %+v; want the trusted token gone and the usual one kept", p)
	}
}

func TestTrustRefusesADurationPastEightHours(t *testing.T) {
	loginEnv(t)
	fake := newTrustFake(t, "ten-midas", time.Now().Add(time.Hour))
	writeProfiles(t, "midas", testProfile{Name: "midas", URL: fake.url, TenantID: "ten-midas", Token: "usual-value"})

	if _, err := runCLI(t, t.TempDir(), "trust", "--for", "9h", "--no-browser"); err == nil {
		t.Fatal("trust --for 9h succeeded, want it refused before any request")
	}
	if fake.start != nil {
		t.Errorf("a refused duration still started a sign-in: %v", fake.start)
	}
}

// withTrustedToken stores a live trusted token beside profile's usual one.
func withTrustedToken(t *testing.T, profile string) {
	t.Helper()
	if err := config.Update(func(f *config.File) error {
		f.Profiles[profile].Trusted = &config.TrustedToken{Token: "trusted-value", TokenID: "tok-trusted",
			ExpiresAt: time.Now().Add(time.Hour).UTC().Format(time.RFC3339)}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestEnvExportsTheTrustedTokenAndSaysUntilWhen(t *testing.T) {
	loginEnv(t)
	writeProfiles(t, "midas", testProfile{Name: "midas", URL: "http://midas.test", TenantID: "ten-midas", Token: "usual-value"})
	withTrustedToken(t, "midas")

	var out string
	var err error
	stderr := captureStderr(t, func() { out, err = runCLI(t, t.TempDir(), "env") })
	if err != nil {
		t.Fatalf("env: %v", err)
	}
	if !strings.Contains(out, "export RONJA_TOKEN='trusted-value'") {
		t.Errorf("env exported %q, want the trusted token", out)
	}
	if !strings.Contains(stderr, "trusted token") || !strings.Contains(stderr, "is rejected") || !strings.Contains(stderr, `eval "$(ronja env)" again`) {
		t.Errorf("env said %q on stderr, want that the token is trusted until a time and how to get the usual one back", stderr)
	}
}

func TestLogoutRevokesTheTrustedTokenWithTheUsualOne(t *testing.T) {
	loginEnv(t)
	fake := newTrustFake(t, "ten-midas", time.Now().Add(time.Hour))
	writeProfiles(t, "midas", testProfile{Name: "midas", URL: fake.url, TenantID: "ten-midas", Token: "usual-value"})
	withTrustedToken(t, "midas")

	if _, err := runCLI(t, t.TempDir(), "logout"); err != nil {
		t.Fatalf("logout: %v", err)
	}
	if len(fake.revoked) != 1 || fake.revoked[0] != "tok-trusted" || fake.revokeBearer != "Bearer usual-value" {
		t.Errorf("logout revoked %v with %q, want [tok-trusted] with the usual token", fake.revoked, fake.revokeBearer)
	}
	if p := loadProfiles(t).Profiles["midas"]; p != nil {
		t.Errorf("profile after logout = %+v, want it gone", p)
	}
}

// A fresh `ronja login` leaves a stored trusted token in front of the usual
// one, so a rejected trusted token is told the way back that works.
func TestARejectedTrustedTokenIsToldToEndTrust(t *testing.T) {
	loginEnv(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
	}))
	t.Cleanup(srv.Close)
	writeProfiles(t, "midas", testProfile{Name: "midas", URL: srv.URL, TenantID: "ten-midas", Token: "usual-value"})
	withTrustedToken(t, "midas")

	_, err := runCLI(t, t.TempDir(), "whoami")
	if err == nil || !strings.Contains(err.Error(), "trusted token") || !strings.Contains(err.Error(), "ronja trust end") {
		t.Errorf("whoami with a rejected trusted token: %v, want it named with ronja trust end", err)
	}

	newRootCmd() // unsets --url and --profile, which rejectedTokenHint reads
	hinted := rejectedTokenHint(&api.Error{Status: http.StatusUnauthorized})
	if !strings.Contains(hinted.Error(), "ronja trust end") || strings.Contains(hinted.Error(), "ronja login") {
		t.Errorf("a 401 from any command reads %q, want the trusted token's way back, not ronja login", hinted)
	}
	if other := errors.New("boom"); rejectedTokenHint(other) != other {
		t.Error("an error that is not a 401 was changed")
	}
}

// A server older than ronja trust ignores trustedFor and mints an ordinary
// 90-day token; the CLI must not store it as trusted, and revokes it with
// itself.
func TestTrustRefusesATokenTheServerDidNotMakeTrusted(t *testing.T) {
	loginEnv(t)
	fake := newTrustFake(t, "ten-midas", time.Now().Add(90*24*time.Hour))
	writeProfiles(t, "midas", testProfile{Name: "midas", URL: fake.url, TenantID: "ten-midas", TenantName: "Midas", Token: "usual-value"})

	_, err := runCLI(t, t.TempDir(), "trust", "--for", "1h", "--no-browser")
	if err == nil || !strings.Contains(err.Error(), "did not make this token trusted") || !strings.Contains(err.Error(), "revoked") {
		t.Fatalf("trust against a server that ignored trustedFor: %v, want refused saying it was not made trusted and was revoked", err)
	}
	if len(fake.revoked) != 1 || fake.revoked[0] != "tok-trusted" || fake.revokeBearer != "Bearer trusted-value" {
		t.Errorf("revoked %v with %q, want [tok-trusted] with the token itself", fake.revoked, fake.revokeBearer)
	}
	if p := loadProfiles(t).Profiles["midas"]; p == nil || p.Trusted != nil {
		t.Errorf("profile after the refusal = %+v, want no trusted token stored", p)
	}
}

func TestNotTrustedRefusalAllowsTheCollectionsSkew(t *testing.T) {
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	at := func(d time.Duration) string { return now.Add(d).Format(time.RFC3339) }
	for _, tc := range []struct {
		expiresAt string
		refused   bool
	}{
		{at(time.Hour), false},
		{at(time.Hour + 4*time.Minute), false},
		{at(time.Hour + 6*time.Minute), true},
		{at(90 * 24 * time.Hour), true},
		{"", true},
		{"tomorrow", true},
	} {
		if got := notTrustedRefusal(tc.expiresAt, time.Hour, now) != nil; got != tc.refused {
			t.Errorf("expiresAt %q for 1h: refused %v, want %v", tc.expiresAt, got, tc.refused)
		}
	}
}
