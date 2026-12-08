package commands

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// alertsFake answers the alert routes with whatever a test staged, and records
// each request so a test can see what was asked and sent.
type alertsFake struct {
	t      *testing.T
	server *httptest.Server

	mu       sync.Mutex
	requests []alertsRequest

	status int
	body   string
}

type alertsRequest struct {
	method, path, query, body string
}

func newAlertsFake(t *testing.T, status int, body string) *alertsFake {
	t.Helper()
	f := &alertsFake{t: t, status: status, body: body}
	f.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		f.requests = append(f.requests, alertsRequest{r.Method, r.URL.Path, r.URL.RawQuery, string(data)})
		f.mu.Unlock()
		if !strings.HasPrefix(r.URL.Path, "/api/v2/alerts") {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(f.status)
		_, _ = io.WriteString(w, f.body)
	}))
	t.Cleanup(f.server.Close)
	signInTo(t, f.server.URL)
	return f
}

func (f *alertsFake) only(t *testing.T) alertsRequest {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.requests) != 1 {
		t.Fatalf("want one request, got %d: %+v", len(f.requests), f.requests)
	}
	return f.requests[0]
}

const alertsListBody = `{"alerts":[
 {"id":"alert-1","source":"workflows","title":"Morning stock report failed","detail":"KeyError: 'sku'\nin step 2","resourceKind":"workflow","resourceId":"wf-1","featureId":"col-9","state":"open","openedAt":"2026-12-02T08:00:00Z","brokenSince":"2026-12-02T08:00:00Z","failures":3,"quiet":false,"featureWatched":true,"latestRunId":"run-7",
  "reason":{"askedBy":"Anna","askedAt":"2026-12-01T10:00:00Z","featureName":"Order sync"},
  "deliveries":[{"round":"r","step":"s","address":"anna@example.com","status":"pending","attempts":0,"createdAt":"2026-12-02T08:00:00Z"},{"round":"r","step":"s","address":"anna@example.com","status":"sent","attempts":1,"createdAt":"2026-12-02T08:00:00Z"},{"round":"r","step":"s","address":"bo@example.com","status":"held","attempts":0,"createdAt":"2026-12-02T08:00:00Z"}]},
 {"id":"alert-2","source":"table_checks","title":"Exactly 4,200 orders","resourceId":"chk-3","featureId":"col-9","state":"open","openedAt":"2026-11-20T08:00:00Z","brokenSince":"2026-11-20T08:00:00Z","quiet":true,"featureWatched":true,"deliveries":[]},
 {"id":"alert-3","source":"workflows","title":"Price import try 3","resourceId":"wf-2","featureId":"col-8","state":"ended","openedAt":"2026-11-10T08:00:00Z","brokenSince":"2026-11-10T08:00:00Z","endedAt":"2026-11-11T08:00:00Z","quiet":true,"featureWatched":false,"deliveries":[]}
],"truncated":true,"futureField":"kept"}`

func TestAlertsListsWithTheFiltersAsTheServerTakesThem(t *testing.T) {
	f := newAlertsFake(t, http.StatusOK, alertsListBody)

	out, err := runCLI(t, t.TempDir(), "alerts", "--feature", "col-9", "--state", "quiet", "--source", "workflows", "--key", "wf-1", "--since", "30d")
	if err != nil {
		t.Fatalf("alerts: %v", err)
	}
	req := f.only(t)
	if req.method != http.MethodGet || req.path != "/api/v2/alerts" {
		t.Errorf("asked %s %s, want GET /api/v2/alerts", req.method, req.path)
	}
	if want := "feature=col-9&key=wf-1&since=30d&source=workflows&state=quiet"; req.query != want {
		t.Errorf("query %q, want %q", req.query, want)
	}
	for _, want := range []string{
		"3 alerts, newest first.",
		"[open] Morning stock report failed",
		"workflows wf-1 · feature col-9 · alert alert-1",
		"3 failed runs",
		"    KeyError: 'sku'\n    in step 2\n",
		"Latest failed run: run-7",
		"  You are told because Anna asked Ronja on 2026-12-01 to watch the feature 'Order sync'.\n",
		"Told: anna@example.com (sent), bo@example.com (held)",
		"[open, quiet] Exactly 4,200 orders",
		"Quiet: this was already broken when the feature was watched. People are told the next time it breaks.",
		"[ended] Price import try 3",
		"Only the newest 3 are listed",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	// An ended alert's quiet says only that nobody was told, so it is not
	// explained.
	if strings.Count(out, "Quiet:") != 1 {
		t.Errorf("want one Quiet line (the open quiet alert's), got:\n%s", out)
	}
}

func TestAlertsSendsNoFilterItWasNotGiven(t *testing.T) {
	f := newAlertsFake(t, http.StatusOK, `{"alerts":[],"truncated":false}`)
	out, err := runCLI(t, t.TempDir(), "alerts")
	if err != nil {
		t.Fatalf("alerts: %v", err)
	}
	if q := f.only(t).query; q != "" {
		t.Errorf("query %q, want none", q)
	}
	if strings.TrimSpace(out) != "No alerts." {
		t.Errorf("got %q", out)
	}
}

func TestAlertsJSONIsTheServersAnswer(t *testing.T) {
	newAlertsFake(t, http.StatusOK, alertsListBody)
	out, err := runCLI(t, t.TempDir(), "alerts", "--json")
	if err != nil {
		t.Fatalf("alerts --json: %v", err)
	}
	var got, want any
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("not JSON: %v\n%s", err, out)
	}
	_ = json.Unmarshal([]byte(alertsListBody), &want)
	gotJSON, _ := json.Marshal(got)
	wantJSON, _ := json.Marshal(want)
	if string(gotJSON) != string(wantJSON) {
		t.Errorf("--json changed the answer:\n got %s\nwant %s", gotJSON, wantJSON)
	}
}

func TestAlertsSurfacesTheServersRefusal(t *testing.T) {
	newAlertsFake(t, http.StatusBadRequest, `{"error":"key names a thing within a source: send source with it"}`)
	code, stderr, _ := runQuiet(t, "alerts", "--key", "wf-1")
	if code == 0 || !strings.Contains(stderr, "key names a thing within a source: send source with it") {
		t.Errorf("exit %d, stderr %q", code, stderr)
	}
}

const featureUnwatchedBody = `{"featureId":"col-9","featureName":"Order sync","watched":false,"mayChange":true,"waiting":0,"candidates":[
 {"source":"workflows","key":"wf-1","name":"Morning stock report","brokenNow":false,"alerts30d":2,"failures30d":2},
 {"source":"table_checks","key":"chk-3","name":"Exactly 4,200 orders","brokenNow":true,"alerts30d":14,"failures30d":38,"since":"2026-11-20T12:00:00Z"}]}`

const featureWatchedBody = `{"featureId":"col-9","featureName":"Order sync","watched":true,"askedBy":"Anna","askedAt":"2026-12-01T10:00:00Z","mayChange":true,"waiting":1,
 "candidates":[{"source":"workflows","key":"wf-1","name":"Morning stock report","brokenNow":true,"alerts30d":2,"failures30d":2}]}`

func TestAlertsFeatureShowsAnUnwatchedFeatureWithItsReplay(t *testing.T) {
	f := newAlertsFake(t, http.StatusOK, featureUnwatchedBody)
	out, err := runCLI(t, t.TempDir(), "alerts", "feature", "col-9")
	if err != nil {
		t.Fatalf("alerts feature: %v", err)
	}
	if req := f.only(t); req.method != http.MethodGet || req.path != "/api/v2/alerts/feature/col-9" {
		t.Errorf("asked %s %s", req.method, req.path)
	}
	for _, want := range []string{
		"Feature Order sync (col-9) is not watched: nobody is told when something in it stops working.",
		"NOW     ALERTS  FAILURES  SOURCE        KEY    NAME",
		"BROKEN  14      38        table_checks  chk-3  Exactly 4,200 orders (new: record from 2026-11-20)",
		"works   2       2         workflows     wf-1   Morning stock report",
		"ronja alerts feature col-9 --watch",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
}

// A caller who may not watch the feature is not offered the command.
func TestAlertsFeatureOffersWatchOnlyToWhoMay(t *testing.T) {
	newAlertsFake(t, http.StatusOK, strings.Replace(featureUnwatchedBody, `"mayChange":true`, `"mayChange":false`, 1))
	out, err := runCLI(t, t.TempDir(), "alerts", "feature", "col-9")
	if err != nil {
		t.Fatalf("alerts feature: %v", err)
	}
	if strings.Contains(out, "--watch") {
		t.Errorf("offered --watch to a caller who may not:\n%s", out)
	}
}

func TestAlertsFeatureShowsAWatchedFeaturesAskerAndWaiting(t *testing.T) {
	newAlertsFake(t, http.StatusOK, featureWatchedBody)
	out, err := runCLI(t, t.TempDir(), "alerts", "feature", "col-9")
	if err != nil {
		t.Fatalf("alerts feature: %v", err)
	}
	for _, want := range []string{
		"Feature Order sync (col-9) is watched: people are told when something in it stops working.",
		"You are told because Anna asked Ronja on 2026-12-01 to watch the feature 'Order sync'.",
		"1 thing is already broken; people are told the next time it breaks.",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	if strings.Contains(out, "--watch") {
		t.Errorf("a watched feature is offered the watch command:\n%s", out)
	}
}

// --watch is a PUT with no body.
func TestAlertsFeatureWatchPutsNoBody(t *testing.T) {
	f := newAlertsFake(t, http.StatusOK, featureWatchedBody)
	out, err := runCLI(t, t.TempDir(), "alerts", "feature", "col-9", "--watch")
	if err != nil {
		t.Fatalf("alerts feature --watch: %v", err)
	}
	req := f.only(t)
	if req.method != http.MethodPut || req.path != "/api/v2/alerts/feature/col-9" {
		t.Errorf("asked %s %s, want PUT /api/v2/alerts/feature/col-9", req.method, req.path)
	}
	if req.body != "" {
		t.Errorf("sent %q, want no body", req.body)
	}
	if !strings.Contains(out, "is watched: people are told") {
		t.Errorf("got:\n%s", out)
	}
}

func TestAlertsFeatureWatchIsRefusedAsTheServerRefuses(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
		want   string
	}{
		{"may not", http.StatusForbidden, `{"error":"Forbidden"}`,
			"refused (HTTP 403): only an Admin, or someone with Edit or Manage on the whole feature, may watch it or stop"},
		{"scope", http.StatusForbidden, `{"error":"token scope \"automation\" does not permit write","code":"insufficient_scope"}`,
			`token scope "automation" does not permit write (HTTP 403)`},
		{"hidden", http.StatusNotFound, `{"error":"not found"}`,
			"no feature col-9 that you can read (HTTP 404)"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			newAlertsFake(t, c.status, c.body)
			code, stderr, stdout := runQuiet(t, "alerts", "feature", "col-9", "--watch")
			if code == 0 {
				t.Errorf("exit 0, want non-zero")
			}
			if !strings.Contains(stderr, c.want) {
				t.Errorf("stderr %q, want it to contain %q", stderr, c.want)
			}
			if stdout != "" {
				t.Errorf("stdout %q on a refusal", stdout)
			}
		})
	}
}

func TestAlertsFeatureOffStopsWatching(t *testing.T) {
	f := newAlertsFake(t, http.StatusOK, `{"watched":false}`)
	out, err := runCLI(t, t.TempDir(), "alerts", "feature", "col-9", "--off")
	if err != nil {
		t.Fatalf("alerts feature --off: %v", err)
	}
	if req := f.only(t); req.method != http.MethodDelete || req.path != "/api/v2/alerts/feature/col-9" {
		t.Errorf("asked %s %s, want DELETE", req.method, req.path)
	}
	if !strings.Contains(out, "Feature col-9 is not watched") {
		t.Errorf("got %q", out)
	}
}

func TestAlertsFeatureOffJSONIsTheServersAnswer(t *testing.T) {
	newAlertsFake(t, http.StatusOK, `{"watched":false}`)
	out, err := runCLI(t, t.TempDir(), "alerts", "feature", "col-9", "--off", "--json")
	if err != nil {
		t.Fatalf("alerts feature --off --json: %v", err)
	}
	var got map[string]any
	if err := json.Unmarshal([]byte(out), &got); err != nil || got["watched"] != false {
		t.Errorf("got %q (%v)", out, err)
	}
}

func TestAlertsFeatureTakesWatchOrOffNotBoth(t *testing.T) {
	f := newAlertsFake(t, http.StatusOK, `{}`)
	code, stderr, _ := runQuiet(t, "alerts", "feature", "col-9", "--off", "--watch")
	if code == 0 || !strings.Contains(stderr, "none of the others can be") {
		t.Errorf("exit %d, stderr %q", code, stderr)
	}
	if len(f.requests) != 0 {
		t.Errorf("sent %+v", f.requests)
	}
}

func TestContextPointsAtAlertsWhenSomethingIsNotWorking(t *testing.T) {
	f := newFakeInstance(t)
	signIn(t, f)
	out, err := runCLI(t, t.TempDir(), "context", "--no-docs")
	if err != nil {
		t.Fatalf("context: %v", err)
	}
	if !strings.Contains(out, "\n## When something is not working\n\nStart with `ronja alerts --feature <feature-id>`") {
		t.Errorf("no pointer to ronja alerts:\n%s", out)
	}
}
