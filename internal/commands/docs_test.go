package commands

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
)

// docsFake answers the docs routes with whatever a test staged and records the
// queries asked.
type docsFake struct {
	mu     sync.Mutex
	asked  []string
	status int
	search string
	page   string
	server *httptest.Server
}

func newDocsFake(t *testing.T, status int, search, page string) *docsFake {
	t.Helper()
	f := &docsFake{status: status, search: search, page: page}
	f.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.asked = append(f.asked, r.Method+" "+r.URL.Path+"?"+r.URL.RawQuery)
		f.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(f.status)
		switch r.URL.Path {
		case "/api/v2/docs/search":
			_, _ = io.WriteString(w, f.search)
		case "/api/v2/docs/page":
			_, _ = io.WriteString(w, f.page)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
	}))
	t.Cleanup(f.server.Close)
	signInTo(t, f.server.URL)
	return f
}

func (f *docsFake) only(t *testing.T) url.Values {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.asked) != 1 {
		t.Fatalf("want one request, got %v", f.asked)
	}
	u, err := url.Parse(strings.TrimPrefix(f.asked[0], "GET "))
	if err != nil || !strings.HasPrefix(f.asked[0], "GET /api/v2/docs/") {
		t.Fatalf("asked %q", f.asked[0])
	}
	return u.Query()
}

const docsAnswerBody = `{"passages":[
 {"source":"API guide","title":"Automations","page":"/docs/api/guides/automations.md","heading":"Automations > Triggers > Schedule","text":"A cron schedule runs a workflow every night."},
 {"source":"built-in skill","title":"Sharing","page":"/docs/api/skills/sharing.md","heading":"","text":"Share an app with a group."},
 {"source":"built-in skill","title":"Sharing","page":"/docs/api/skills/sharing.md","heading":"Nightly","text":"Share a report nightly."}
],"skillCaveat":"Ids with :: are in-app only.","ranking":"meaning","release":"abc1234","endpoints":"- GET /api/v2/workflow — List workflows","notes":["These are the nearest passages, not a guaranteed answer."],"futureField":"kept"}`

func TestDocsPrintsEachPassageThenTheRankingNotesAndPageHint(t *testing.T) {
	f := newDocsFake(t, http.StatusOK, docsAnswerBody, "")
	out, err := runCLI(t, t.TempDir(), "docs", "run", "a", "workflow", "every", "night")
	if err != nil {
		t.Fatalf("docs: %v", err)
	}
	if q := f.only(t).Get("q"); q != "run a workflow every night" {
		t.Errorf("asked q=%q, want the words joined", q)
	}
	if !strings.HasPrefix(out, "Ids with :: are in-app only.\n\nAPI guide · ") || strings.Count(out, "Ids with ::") != 1 {
		t.Errorf("the skill caveat is not printed once above the passages:\n%s", out)
	}
	for _, want := range []string{
		"API guide · Automations › Triggers › Schedule\n/docs/api/guides/automations.md\n\nA cron schedule runs a workflow every night.",
		"built-in skill · Sharing\n/docs/api/skills/sharing.md\n\nShare an app with a group.",
		"built-in skill · Sharing › Nightly\n/docs/api/skills/sharing.md\n\nShare a report nightly.",
		"- GET /api/v2/workflow — List workflows",
		"Ranked by meaning · docs of release abc1234\nThese are the nearest passages, not a guaranteed answer.\nRead a whole page: ronja docs --page /docs/api/guides/automations.md\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
}

func TestDocsJSONPrintsTheRouteAnswerUnchanged(t *testing.T) {
	newDocsFake(t, http.StatusOK, docsAnswerBody, "")
	out, err := runCLI(t, t.TempDir(), "docs", "--json", "schedule a workflow")
	if err != nil {
		t.Fatalf("docs --json: %v", err)
	}
	var got, want map[string]any
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("not JSON: %v\n%s", err, out)
	}
	_ = json.Unmarshal([]byte(docsAnswerBody), &want)
	if g, w := mustJSON(t, got), mustJSON(t, want); g != w {
		t.Errorf("--json changed the answer:\n%s\nwant\n%s", g, w)
	}
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func TestDocsPageReadsAPartAndSaysHowToReadOn(t *testing.T) {
	f := newDocsFake(t, http.StatusOK, "", `{"page":"/docs/api/guides/automations.md","source":"API guide","title":"Automations","offset":65536,"totalBytes":200000,"content":"# Part two","nextOffset":131072}`)
	out, err := runCLI(t, t.TempDir(), "docs", "--page", "/docs/api/guides/automations.md", "--offset", "65536")
	if err != nil {
		t.Fatalf("docs --page: %v", err)
	}
	q := f.only(t)
	if q.Get("id") != "/docs/api/guides/automations.md" || q.Get("offset") != "65536" {
		t.Errorf("asked %v", q)
	}
	if want := "# Part two\n\nThe page goes on: ronja docs --page /docs/api/guides/automations.md --offset 131072\n"; out != want {
		t.Errorf("output %q, want %q", out, want)
	}
}

func TestDocsRefusesBeforeAskingTheServer(t *testing.T) {
	f := newDocsFake(t, http.StatusOK, docsAnswerBody, "")
	for _, args := range [][]string{
		{"docs"},
		{"docs", "--offset", "10", "workflow"},
		{"docs", "--page", "/docs/x.md", "workflow"},
	} {
		if _, err := runCLI(t, t.TempDir(), args...); err == nil {
			t.Errorf("%v: want a refusal", args)
		}
	}
	if len(f.asked) != 0 {
		t.Errorf("asked the server: %v", f.asked)
	}
}

func TestDocsOnAnInstanceWithoutTheRouteSaysSo(t *testing.T) {
	newDocsFake(t, http.StatusNotFound, "404 — no matching route.\n", "404 — no matching route.\n")
	for _, args := range [][]string{{"docs", "workflow"}, {"docs", "--page", "/docs/api/guides/automations.md"}} {
		if _, err := runCLI(t, t.TempDir(), args...); err == nil || !strings.Contains(err.Error(), "no documentation search yet") {
			t.Errorf("%v: err = %v, want the instance named as lacking the search", args, err)
		}
	}
}

func TestDocsPassesTheServersRefusalOn(t *testing.T) {
	newDocsFake(t, http.StatusBadRequest, `{"error":"q must be at most 500 characters"}`, "")
	if _, err := runCLI(t, t.TempDir(), "docs", strings.Repeat("x", 501)); err == nil || !strings.Contains(err.Error(), "at most 500 characters") {
		t.Errorf("err = %v, want the server's refusal", err)
	}
}
