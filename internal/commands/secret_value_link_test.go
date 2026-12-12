package commands

import (
	"encoding/json"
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

// The value-link fake answers POST /secret/pending and POST
// /secret/:id/value-link; any other request fails the test, above all a GET,
// since a link command waits for nothing.

const (
	linkSecretID = "secret-link-1"
	linkURL      = "https://app.ronja.test/connect/tok-SENTINEL-free"
)

var linkExpires = time.Date(2026, 12, 21, 14, 2, 0, 0, time.UTC)

type valueLinkFake struct {
	t        *testing.T
	mu       sync.Mutex
	requests []string
	bodies   map[string]map[string]any

	// linkStatus/linkBody replace the value-link success answer.
	linkStatus int
	linkBody   string
}

func newValueLinkFake(t *testing.T) *valueLinkFake {
	t.Helper()
	f := &valueLinkFake{t: t, bodies: map[string]map[string]any{}}
	server := httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(server.Close)
	signInTo(t, server.URL)
	return f
}

func (f *valueLinkFake) serve(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	defer f.mu.Unlock()
	req := r.Method + " " + r.URL.Path
	f.requests = append(f.requests, req)
	var body map[string]any
	_ = json.Unmarshal(raw, &body)
	f.bodies[req] = body

	switch req {
	case "POST /api/v2/secret/pending":
		writeJSON(w, map[string]any{
			"secret": map[string]any{
				"id": linkSecretID, "name": body["name"], "secretType": body["secretType"],
				"featureID": body["featureID"], "status": "pending",
			},
			"url": "https://app.ronja.test/secrets/" + linkSecretID, "reused": false, "existing": []any{},
		})
	case "POST /api/v2/secret/" + linkSecretID + "/value-link":
		if f.linkStatus != 0 {
			w.WriteHeader(f.linkStatus)
			_, _ = io.WriteString(w, f.linkBody)
			return
		}
		writeJSON(w, map[string]any{"secretID": linkSecretID, "url": linkURL, "expiresAt": linkExpires})
	default:
		f.t.Errorf("unexpected request %s", req)
		http.Error(w, "not found", http.StatusNotFound)
	}
}

func (f *valueLinkFake) sent() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.requests...)
}

func (f *valueLinkFake) body(req string) map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.bodies[req]
}

const linkRoute = "POST /api/v2/secret/" + linkSecretID + "/value-link"

func TestSecretNewValueLinkPrintsItOnceAndWaitsForNothing(t *testing.T) {
	opened := fakeBrowser(t)
	withTerminalStdin(t)
	f := newValueLinkFake(t)

	stdout, stderr, errText := runSecretCLI(t, "secret", "new-value", linkSecretID, "--link")
	if errText != "" {
		t.Fatalf("failed: %s", errText)
	}
	if stdout != linkURL+"\n" {
		t.Fatalf("stdout = %q, want the link alone", stdout)
	}
	when := linkExpires.Local().Format("2 Jan 2006 15:04")
	for _, want := range []string{
		"Send this link to whoever holds the value. Anyone holding it can enter it, with no Ronja login, until " + when + ".",
		"It is shown only this once. See how it went: ronja api /api/v2/secret/" + linkSecretID,
	} {
		if !strings.Contains(stderr, want) {
			t.Fatalf("stderr lacks %q:\n%s", want, stderr)
		}
	}
	if strings.Contains(stderr, linkURL) {
		t.Fatalf("the link is printed twice:\n%s", stderr)
	}
	if got := f.sent(); len(got) != 1 || got[0] != linkRoute {
		t.Fatalf("requests = %v, want the one prepare", got)
	}
	if replace, _ := f.body(linkRoute)["replace"].(bool); replace {
		t.Fatal("asked to replace without --replace")
	}
	if len(*opened) != 0 {
		t.Fatalf("opened %v", *opened)
	}
}

func TestSecretNewValueLinkReplaceAndJSON(t *testing.T) {
	fakeBrowser(t)
	withTerminalStdin(t)
	f := newValueLinkFake(t)

	stdout, _, errText := runSecretCLI(t, "secret", "new-value", linkSecretID, "--link", "--replace", "--json")
	if errText != "" {
		t.Fatalf("failed: %s", errText)
	}
	if replace, _ := f.body(linkRoute)["replace"].(bool); !replace {
		t.Fatal("--replace was not sent")
	}
	var out map[string]any
	if err := json.Unmarshal([]byte(stdout), &out); err != nil {
		t.Fatalf("--json is not JSON: %v\n%s", err, stdout)
	}
	if out["url"] != linkURL || out["secretID"] != linkSecretID || out["expiresAt"] == nil {
		t.Fatalf("--json = %v", out)
	}
}

func TestSecretNewValueLinkFlagRefusals(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"--no-browser with --link", []string{"--link", "--no-browser"}, "--link opens nothing; drop --no-browser"},
		{"--replace alone", []string{"--replace"}, "--replace applies only with --link"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opened := fakeBrowser(t)
			f := newValueLinkFake(t)
			_, _, errText := runSecretCLI(t, append([]string{"secret", "new-value", linkSecretID}, tc.args...)...)
			if !strings.Contains(errText, tc.want) {
				t.Fatalf("error = %q, want %q", errText, tc.want)
			}
			if len(f.sent()) != 0 || len(*opened) != 0 {
				t.Fatalf("a refusal sent %v / opened %v", f.sent(), *opened)
			}
		})
	}
}

func TestSecretNewValueLinkServerAnswers(t *testing.T) {
	refusal := "Only Anna Berg (its owner) or an Admin can change this secret."
	for _, tc := range []struct {
		name   string
		status int
		body   string
		want   string
	}{
		{"an older server has no route", 404, `404 page not found`, valueLinkOlderServer},
		{"405 is an older server too", 405, `405 method not allowed`, valueLinkOlderServer},
		{"404 from the API is the secret", 404, `{"error":"not found"}`, "secret " + linkSecretID + " was not found"},
		{"403 is the server's sentence", 403, `{"error":` + quoteJSON(refusal) + `}`, refusal},
		{"409 is the server's sentence", 409, `{"error":"this secret already has a link out; prepare it with replace to make a new one, which ends the old one"}`, "prepare it with replace"},
		{"a scoped token", 403, `{"error":"token scope \"secrets\" does not permit write","code":"insufficient_scope"}`, "needs secrets:write"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fakeBrowser(t)
			f := newValueLinkFake(t)
			f.linkStatus, f.linkBody = tc.status, tc.body
			stdout, _, errText := runSecretCLI(t, "secret", "new-value", linkSecretID, "--link")
			if !strings.Contains(errText, tc.want) {
				t.Fatalf("error = %q, want it to contain %q", errText, tc.want)
			}
			if stdout != "" {
				t.Fatalf("a refusal printed %q", stdout)
			}
		})
	}
}

func TestSecretCreateLinkMakesThePendingSecretThenItsLink(t *testing.T) {
	opened := fakeBrowser(t)
	noPrompt(t)
	withTerminalStdin(t)
	f := newValueLinkFake(t)

	stdout, stderr, errText := runSecretCLI(t, "secret", "create", "--feature", "collection-1", "--name", "Hosting",
		"--host", "api.hosting.example", "--field", "username", "--field", "password", "--link")
	if errText != "" {
		t.Fatalf("failed: %s", errText)
	}
	if got := f.sent(); len(got) != 2 || got[0] != "POST /api/v2/secret/pending" || got[1] != linkRoute {
		t.Fatalf("requests = %v, want the pending create then the prepare", got)
	}
	pending := f.body("POST /api/v2/secret/pending")
	if pending["secretType"] != "api_key" || pending["fieldSchema"] == nil {
		t.Fatalf("pending body = %v", pending)
	}
	lines := strings.Split(strings.TrimSuffix(stdout, "\n"), "\n")
	if len(lines) != 2 || !strings.HasPrefix(lines[0], linkSecretID+"  Hosting") || lines[1] != linkURL {
		t.Fatalf("stdout = %q, want the new id then the link", stdout)
	}
	if !strings.Contains(stderr, "Send this link to whoever holds the value.") {
		t.Fatalf("stderr:\n%s", stderr)
	}
	if len(*opened) != 0 {
		t.Fatalf("opened %v", *opened)
	}
}

func TestSecretCreateLinkClientCredentials(t *testing.T) {
	fakeBrowser(t)
	withTerminalStdin(t)
	f := newValueLinkFake(t)

	_, _, errText := runSecretCLI(t, "secret", "create", "--feature", "collection-1", "--name", "Visma",
		"--host", "identity.vismaonline.com", "--type", "client_credentials", "--link")
	if errText != "" {
		t.Fatalf("failed: %s", errText)
	}
	pending := f.body("POST /api/v2/secret/pending")
	if pending["secretType"] != "client_credentials" {
		t.Fatalf("secretType = %v", pending["secretType"])
	}
	if urls, _ := pending["allowedURLs"].([]any); len(urls) != 1 || urls[0] != "identity.vismaonline.com" {
		t.Fatalf("allowedURLs = %v", pending["allowedURLs"])
	}
	// The server supplies a pair's fields and refuses them beside the kind.
	if _, ok := pending["fieldSchema"]; ok {
		t.Fatalf("sent a fieldSchema: %v", pending)
	}
	if _, ok := pending["agentFields"]; ok {
		t.Fatalf("sent agentFields: %v", pending)
	}
}

func TestSecretCreateInBrowserClientCredentials(t *testing.T) {
	fastInBrowser(t, 5*time.Second)
	fakeBrowser(t)
	withTerminalStdin(t)
	f := newPendingFake(t, secretAnswer{status: "ready"})

	_, _, errText := runSecretCLI(t, "secret", "create", "--feature", "collection-1", "--name", "Visma",
		"--host", "identity.vismaonline.com", "--type", "client_credentials", "--in-browser")
	if errText != "" {
		t.Fatalf("failed: %s", errText)
	}
	body := f.createBodyJSON(t)
	if body["secretType"] != "client_credentials" || body["fieldSchema"] != nil {
		t.Fatalf("pending body = %v", body)
	}
}

func TestSecretCreateLinkRefusals(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v.txt")
	if err := os.WriteFile(path, []byte(secretSentinel), 0o600); err != nil {
		t.Fatal(err)
	}
	base := []string{"secret", "create", "--feature", "collection-1", "--name", "Hosting", "--host", "api.hosting.example"}
	with := func(extra ...string) []string { return append(append([]string{}, base...), extra...) }
	for _, tc := range []struct {
		name  string
		args  []string
		piped bool
		want  string
	}{
		{"with --in-browser", with("--link", "--in-browser"), false, "--link and --in-browser are two ways"},
		{"with --from-file", with("--link", "--from-file", path), false, "--link reads no value here"},
		{"with a piped value", with("--link"), true, "don't pipe one in"},
		{"a pair with --field", with("--type", "client_credentials", "--field", "apiKey", "--link"), false, "drop --dialect and --field"},
		{"a pair with --dialect", []string{"secret", "create", "--feature", "collection-1", "--name", "W", "--dialect", "postgres", "--type", "client_credentials", "--link"}, false, "drop --dialect and --field"},
		{"a pair with a typed value", with("--type", "client_credentials"), false, "pass --in-browser, or --link"},
		{"an unknown kind", with("--type", "oauth", "--link"), false, `--type "oauth" is not one this command makes`},
		{"a pair with no --host", []string{"secret", "create", "--feature", "collection-1", "--name", "W", "--type", "client_credentials", "--link"}, false, "pass --host <host> for a client-credentials pair's addresses"},
		{"an API key with --dialect", []string{"secret", "create", "--feature", "collection-1", "--name", "W", "--dialect", "postgres", "--type", "api_key", "--link"}, false, "--dialect makes a database login; drop --type api_key"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opened := fakeBrowser(t)
			noPrompt(t)
			if tc.piped {
				withStdin(t, secretSentinel)
			} else {
				withTerminalStdin(t)
			}
			f := newValueLinkFake(t)
			stdout, stderr, errText := runSecretCLI(t, tc.args...)
			if !strings.Contains(errText, tc.want) {
				t.Fatalf("error = %q, want %q", errText, tc.want)
			}
			if len(f.sent()) != 0 || len(*opened) != 0 {
				t.Fatalf("a refusal sent %v / opened %v", f.sent(), *opened)
			}
			assertNoSentinel(t, stdout, stderr, errText)
		})
	}
}

// An empty stdin carries no value, which is what an agent's harness hands a
// command it runs.
func TestSecretCreateLinkTakesAnEmptyStdin(t *testing.T) {
	fakeBrowser(t)
	withStdin(t, "")
	newValueLinkFake(t)
	_, _, errText := runSecretCLI(t, "secret", "create", "--feature", "collection-1", "--name", "Hosting",
		"--host", "api.hosting.example", "--link")
	if errText != "" {
		t.Fatalf("failed: %s", errText)
	}
}

func TestSecretCreateLinkOnAnOlderServerSaysTheSecretIsMade(t *testing.T) {
	fakeBrowser(t)
	withTerminalStdin(t)
	f := newValueLinkFake(t)
	f.linkStatus, f.linkBody = 404, `404 page not found`
	stdout, _, errText := runSecretCLI(t, "secret", "create", "--feature", "collection-1", "--name", "Hosting",
		"--host", "api.hosting.example", "--link")
	for _, want := range []string{"secret " + linkSecretID + " is made, with no value yet", valueLinkOlderServer} {
		if !strings.Contains(errText, want) {
			t.Fatalf("error = %q, want it to contain %q", errText, want)
		}
	}
	if stdout != "" {
		t.Fatalf("printed %q", stdout)
	}
}

func TestPipedValueOnAPipe(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	saved := os.Stdin
	os.Stdin = r
	t.Cleanup(func() {
		os.Stdin = saved
		r.Close()
		w.Close()
	})
	if !pipedValue() {
		t.Fatal("a pipe on stdin was not refused")
	}
}
