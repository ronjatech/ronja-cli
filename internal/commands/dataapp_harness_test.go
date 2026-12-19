package commands

import (
	"cmp"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ronjatech/ronja-cli/internal/api"
	"github.com/ronjatech/ronja-cli/internal/wfdir"
)

// The data-app command harness.
//
// A SEPARATE fake from fakeInstance rather than an extension of it. The two
// surfaces look alike from a distance and behave differently in the three places
// these tests are about: a data-app file write reports a compile failure inside
// a 200, a data app has no persist-nothing dry run, and — the one worth a
// harness of its own — a draft is its own row, addressed by its own id.
// Folding that into the workflow fake would have meant a fake that lies about
// one kind or the other.
type fakeAppInstance struct {
	// managed is the server-side state behind an adopted folder
	// (managed_harness_test.go).
	managed *fakeManaged

	t *testing.T

	apps map[string]*api.DataApp
	// files is keyed by ROW id, so a draft has its own complete set — which is
	// what makes the live-vs-draft divergence expressible.
	files map[string][]api.DataAppFile
	// draftOf maps a live app id to the caller's open draft id.
	draftOf map[string]string
	// checkouts counts POST :id/checkout calls. A first push must not make one —
	// the created row is already the draft — and only a count can prove the
	// absence of a request that would otherwise be invisible in the result.
	checkouts int
	// beforeCheckout runs at the start of POST :id/checkout — a draft the same
	// user opened between a push's inspection and its checkout.
	beforeCheckout func(liveID string)
	// featureScope answers GET /feature/:id, which is how `app publish` learns
	// whether committing is admin-only.
	featureScope map[string]string
	// featureStatus is the status GET /feature/:id answers with, per id — the
	// existence check `app init` makes before it writes a manifest naming the
	// feature. Absent (0) is 200, since a reachable feature is the ordinary
	// case and a fake that defaulted otherwise would turn every init test into
	// a test of one refusal.
	featureStatus map[string]int
	// featureSpace is the Space GET /feature/:id reports per feature and
	// spaceNames what GET /space/:id answers, as on fakeInstance; spaceSeen
	// records each request that carried X-Ronja-Space.
	featureSpace map[string]string
	spaceNames   map[string]string
	spaceSeen    []string
	// privilegeLevel is the signed-in caller's role level (10 = admin, 50 =
	// ordinary user), mirroring sherlock's downward-counting scale.
	privilegeLevel int
	// maintains makes the caller a maintainer of every feature: a draft's
	// canDecide reads true and a shared-feature commit is not refused.
	maintains bool
	// omitCanDecide models a server that predates canDecide: drafts come
	// back without it.
	omitCanDecide bool
	// failMe answers the organization lookup with a status instead of an
	// identity; 0 is off. See the field of the same name on fakeInstance.
	failMe int
	// dataAppFiles is limits.dataAppFiles in the organization lookup; 0 sends
	// no limits, as an instance older than them.
	dataAppFiles int
	// meUserID is the user the organization lookup answers; empty is
	// fakePrincipal.
	meUserID string
	// noFrontendOrigin models an instance with no configured frontend origin —
	// every row comes back WITHOUT a `url`. See the field of the same name on
	// fakeInstance.
	noFrontendOrigin bool

	// kit is the embedded component kit as /docs/api/kit/<path> serves it:
	// kit-relative path to verbatim source. Unauthenticated and outside the
	// /api/v2 surface entirely, which is the point — a kit file is not an app
	// file, so nothing under /dataapp will ever list one.
	kit map[string]string
	// --- the preview harness ------------------------------------------------
	// previewAnswers is the queue POST :id/preview walks, one entry per call;
	// once it runs out the LAST entry repeats. That shape is what makes the two
	// busy cases expressible with the same field: [busy] repeats forever (busy
	// through the retry), [busy, ok] is a queue that clears.
	previewAnswers []fakePreviewAnswer
	previewCalls   int
	// previewRequests and previewTargets record what each call asked for and
	// which row id it was addressed to.
	previewRequests []api.PreviewRequest
	previewTargets  []string
	// previewBodies is each call's body as it crossed the wire, for the tests
	// that pin a json KEY rather than what the mirror decodes it into.
	previewBodies [][]byte

	// blobs backs the two-call frame fetch: GET /feature/file/:id for the row,
	// then GET /file/download/:key for the bytes. Keyed by FILE ID.
	blobs map[string]fakeBlob
	// fileRowCalls counts GET /feature/file/:id — the FALLBACK leg. It is the
	// only way to prove the preferred one-call path was taken: both legs end in
	// the same bytes on disk, so a client that quietly resolved every id would
	// look identical in the result and differ only in the requests it made (and
	// in whether a scoped token could have made them at all).
	fileRowCalls int
	// fileDownloadCalls counts GET /file/download/:key, the leg both paths end on.
	fileDownloadCalls int

	// kitNotFoundBody is what an unknown kit path answers with, modelling the
	// real instance's plain-text /docs/api breadcrumb rather than a JSON error.
	// A test that wants the near-miss case sets it to a body naming a real kit
	// route; the near-miss engine itself lives in the backend's route table and
	// is not worth reimplementing here.
	kitNotFoundBody string

	// compileAnswers is the queue POST /dataapp/compile walks, one entry per
	// call. Past its end the route compiles as the draft build would: not when
	// validateFails holds a compile refusal, else cleanly. compileBodies is each
	// call's body as it crossed the wire.
	compileAnswers []fakeCompileAnswer
	compileBodies  [][]byte

	// iconless makes AddApp add live apps with no icon, as an app made before
	// icons were required may be.
	iconless bool

	// --- failure injection -------------------------------------------------
	// compileFails maps a file path to the diagnostics its PUT reports. The
	// write still SUCCEEDS — that is the whole point of the 200 — so this
	// models an author's syntax error, not a rejected request.
	compileFails map[string]string
	// lintWarnings maps a file path to the write-time lint warnings its PUT
	// reports beside a CLEAN compile — the real server lints the whole set on
	// every successful write, so keying by the path written is how a test
	// stages "the set as it stood after this write". Never emitted beside a
	// compileFails entry for the same path, because the server lints on the
	// success path only.
	lintWarnings map[string][]api.CompileDiagnostic
	// validateFails, when non-empty, makes POST :id/validate answer with it.
	// The status is validateStatus, defaulting to 400 — a compile refusal, which
	// is what almost every test wants. Setting validateStatus to a 5xx models
	// the OTHER failure: an instance that never delivers a verdict at all, which
	// is not a statement about the author's files and must not be rendered as
	// one.
	validateFails  string
	validateStatus int
	// validateUnstamped makes POST :id/validate answer 200 with the row's
	// validated_at left nil — the OTHER shape a compile refusal arrives in,
	// which the CLI reads through IsValidated rather than through a status.
	validateUnstamped bool
	// failPut / failDelete map a path to a status code, for genuine request
	// failures as opposed to compile failures.
	failPut    map[string]int
	failDelete map[string]int
	// failGetFile maps a path to a status its GET answers with, which is how a
	// RECONCILING read is made to fail: the CLI asks what the server holds after
	// an uncertain write, and a read that fails too leaves the outcome unknown.
	failGetFile map[string]int
	// failGetApp maps a row id to a status its GET :id answers with.
	failGetApp map[string]int
	// failFileList maps a row id to a status its GET :id/files answers with.
	failFileList map[string]int
	// failPutAfterWrite fails a PUT with the given status AFTER the row has been
	// written, modelling the server's post-commit publish: rdataapp.UpsertFile
	// commits the file and then recompiles out of transaction, so an S3 or
	// throttle failure there is a 500 from a write that already landed.
	//
	// The distinction from failPut is the whole point — one means "the file is
	// not there", the other means "it is".
	failPutAfterWrite map[string]int
	// failDeleteAfterWrite is failPutAfterWrite for a DELETE: the row is gone by
	// the time the status is returned, so the failure comes from a removal that
	// already took effect.
	//
	// It exists because the reconcile's 404 semantics INVERT here — for a PUT a
	// missing file means the write missed, for a DELETE it means the write landed
	// — and failDelete, which fails before the row is touched, can only ever
	// stage the other half.
	failDeleteAfterWrite map[string]int
	// versions is what GET :id/versions answers with, keyed by PARENT id, newest
	// first — the drift anchor `app push` reads. Nil for an app nobody has ever
	// committed, which is the state the CLI resolves to the app's own id.
	versions map[string][]api.DataApp
	// versionsWithoutCaller answers GET :id/versions without createdByCaller,
	// as a server that predates it does.
	versionsWithoutCaller bool
	// versionFiles is each committed version's file set, by version id —
	// what GET :id/files answers for a version id (snapshotHead).
	versionFiles map[string][]api.DataAppFile
	// updates is what GET :id/updates answers with. Nil leaves the route
	// unserved, so it 404s the way an instance that predates it does.
	updates *fakeUpdatesAnswer
	// failCommit is the status POST :id/commit answers with; 0 is success. 400
	// is the shape that matters — the server's needs-review rejection.
	failCommit int
	// commitConflict, when set, is the JSON body of a 409 POST :id/commit
	// answers with instead of committing.
	commitConflict string
	// reviewConflict is commitConflict for POST :id/request-review.
	reviewConflict string
	// commitProposes makes POST :id/commit SUCCEED while reporting that nothing
	// went live — the server's answer when a non-admin publishes a brand-new app
	// into a shared feature, which raises a proposal instead. It is a 200, so a
	// client that reads only the status code calls it a publish.
	commitProposes bool
	// failCreate is the status POST /dataapp answers with, carrying
	// failCreateMessage as the `error` field. The two access refusals
	// (`admin required`, `feature not found`) are what push has to translate.
	failCreate        int
	failCreateMessage string
	// failPatch is the status PUT /dataapp/:id answers with, carrying
	// failPatchMessage as the `error` field: the server's refusal of a
	// capability name it does not know, on the access-patch path.
	failPatch        int
	failPatchMessage string

	// --- optimistic concurrency -------------------------------------------
	// fileWrites records every PUT/DELETE of a file WITH the precondition it
	// carried, which is the only way to tell "sent no precondition" from "sent
	// an empty one" — the difference between "overwrite whatever is there" and
	// "this file must not exist yet". Shares recordedFileWrite with the
	// workflow fake; the field means the same thing on both.
	fileWrites []recordedFileWrite
	// enforcePreconditions makes the fake behave like the real server: a
	// baseSha256 that does not describe what the TARGET row holds is answered
	// with a 409 and the write is not applied. ON by default
	// (newFakeAppInstance sets it), because a fake that ignored the field would
	// let a CLI sending the WRONG hash pass every test here.
	enforcePreconditions bool
	// beforeFileWrite, when set, runs at the top of every file PUT/DELETE.
	//
	// It is the only way to stage the race the preconditions exist for: a
	// change that lands AFTER the push read the file listing and BEFORE its own
	// write. Nothing a test can do from the outside hits that window, because
	// the CLI makes both calls back to back.
	beforeFileWrite func(method, path string)

	// --- test apps (PUT /dataapp/scratch) ----------------------------------
	// scratchApps holds each test app the fake made, true while unexpired.
	scratchApps map[string]bool
	// scratchSent is every push's body as decoded.
	scratchSent []scratchBody
	// scratchFail, when set, is the status every push answers with, carrying
	// scratchFailBody verbatim.
	scratchFail     int
	scratchFailBody string

	// --- what the fake was asked to do, for assertions ---------------------
	created   []api.CreateDataAppInput
	patches   []api.DataAppPatch
	committed []string
	// draftVersions records the ifDraftVersion of every commit.
	draftVersions []string
	// beforeServe, when set, runs before each request is answered.
	beforeServe func(r *http.Request)
	discarded   []string
	// deletedApps records every DELETE /dataapp/:id — the whole-app removal
	// `discard --delete-app` performs, which must never happen without it.
	deletedApps     []string
	reviewRequested []string
	validated       []string
	// FileReads records the row id every GET :id/files was addressed to.
	//
	// The assertion this exists for: with a draft open, the CLI must never ask
	// for the LIVE app's files. The server would answer with the draft's anyway
	// and say nothing about it, so a caller that did could not tell which row it
	// was looking at — and the baseline it wrote would name the wrong one.
	FileReads []string
	nextID    int

	server *httptest.Server
	hook   routeHook
	// Requests records every request served as "METHOD /path", in order — the
	// cheapest way to assert both that a command avoided a round trip and that
	// it made the ones it did in the right order (push writes the entrypoint
	// last).
	Requests []string
}

func newFakeAppInstance(t *testing.T) *fakeAppInstance {
	t.Helper()
	f := &fakeAppInstance{
		t:              t,
		apps:           map[string]*api.DataApp{},
		files:          map[string][]api.DataAppFile{},
		draftOf:        map[string]string{},
		featureScope:   map[string]string{},
		featureStatus:  map[string]int{},
		compileFails:   map[string]string{},
		lintWarnings:   map[string][]api.CompileDiagnostic{},
		failPut:        map[string]int{},
		failDelete:     map[string]int{},
		kit:            map[string]string{},
		blobs:          map[string]fakeBlob{},
		versions:       map[string][]api.DataApp{},
		versionFiles:   map[string][]api.DataAppFile{},
		scratchApps:    map[string]bool{},
		privilegeLevel: 50,

		enforcePreconditions: true,
	}
	f.managed = newFakeManaged(t, f.probeRow)
	f.managed.setRowFeature = func(_, id, feature string) { f.apps[id].FeatureID = feature }
	f.server = httptest.NewServer(f.hook.wrap(f.serve))
	t.Cleanup(f.server.Close)
	return f
}

// probeRow is the app fake's half of fakeManaged.
func (f *fakeAppInstance) probeRow(kind, id string) fakeRowFacts {
	if a := f.apps[id]; kind == "dataapp" && a != nil {
		return fakeRowFacts{Exists: true, FeatureID: a.FeatureID, Root: a.ParentDataAppID == "", Name: a.Name, Lifecycle: a.Lifecycle,
			Drafter: a.DrafterUserID, Head: fakeHead(id, len(f.versions[id]) > 0, func() string { return f.versions[id][0].ID })}
	}
	return fakeRowFacts{}
}

func (f *fakeAppInstance) URL() string { return f.server.URL }

func (f *fakeAppInstance) Key() wfdir.InstanceKey {
	return wfdir.InstanceKey{URL: f.server.URL, TenantID: testTenantID}
}

// writeRow answers a SINGLE-ROW route the way the real handler does: the stored
// row plus the `url` its view stamps (api/v2/dataapp.DataAppView), on a frontend
// origin that is not the API's — see fakeFrontendOrigin.
//
// Stamped HERE rather than on the stored row, which is what the fake used to do.
// GET /dataapp/query and GET :id/versions answer raw rows and carry no url,
// deliberately — a fake holding the link on the row would hand it to every route
// alike, and the first command to read one of those listings would pass a test
// the real server fails.
func (f *fakeAppInstance) writeRow(w http.ResponseWriter, app *api.DataApp) {
	if app == nil {
		writeJSON(w, nil)
		return
	}
	row := *app
	if !f.noFrontendOrigin {
		row.URL = fakeFrontendOrigin + "/apps/" + row.ID
	}
	writeJSON(w, row)
}

// AddApp registers a live row and its files, filling in the fields every command
// reads so a test only has to state what it is actually about.
func (f *fakeAppInstance) AddApp(app *api.DataApp, files ...api.DataAppFile) *api.DataApp {
	f.t.Helper()
	if app.Name == "" {
		app.Name = "Revenue explorer"
	}
	if app.Entrypoint == "" {
		app.Entrypoint = "App.tsx"
	}
	if app.FeatureID == "" {
		app.FeatureID = "feat-1"
	}
	if app.Lifecycle == "" {
		app.Lifecycle = api.LifecycleLive
	}
	if app.UpdatedAt.IsZero() {
		app.UpdatedAt = time.Date(2026, 8, 4, 10, 0, 0, 0, time.UTC)
	}
	if app.BundleFileKey == "" {
		app.BundleFileKey = "dataapp/" + app.ID + ".html"
	}
	app.Normalize()
	// A live app has an icon unless the test is about one made before icons
	// were required.
	if app.Lifecycle == api.LifecycleLive && !f.iconless && !slices.ContainsFunc(files, func(file api.DataAppFile) bool { return file.Path == appIconPath }) {
		files = append(files, api.DataAppFile{Path: appIconPath, Content: testAppIcon})
	}
	for i := range files {
		if files[i].UpdatedAt.IsZero() {
			files[i].UpdatedAt = app.UpdatedAt
		}
		files[i].DataAppID = app.ID
	}
	f.apps[app.ID] = app
	f.files[app.ID] = files
	return app
}

// AddDraft registers a draft of a live app, wired up the way the server does it:
// ParentDataAppID points at the live row, and GET <live>/draft returns it.
func (f *fakeAppInstance) AddDraft(liveID, draftID string, files ...api.DataAppFile) *api.DataApp {
	f.t.Helper()
	live := f.apps[liveID]
	if live == nil {
		f.t.Fatalf("AddDraft: no live data app %s", liveID)
	}
	validated := live.UpdatedAt.Add(time.Hour)
	draft := f.AddApp(&api.DataApp{
		ID:              draftID,
		ParentDataAppID: liveID,
		Lifecycle:       api.LifecycleDraft,
		Name:            live.Name,
		Description:     live.Description,
		ServerDataOnly:  live.ServerDataOnly,
		Entrypoint:      live.Entrypoint,
		FeatureID:       live.FeatureID,
		DataAppAccess:   live.DataAppAccess,
		ValidatedAt:     &validated,
		UpdatedAt:       validated,
	}, files...)
	f.draftOf[liveID] = draftID
	return draft
}

func (f *fakeAppInstance) serve(w http.ResponseWriter, r *http.Request) {
	f.Requests = append(f.Requests, r.Method+" "+r.URL.Path)
	if space := r.Header.Get(api.HeaderSpace); space != "" {
		f.spaceSeen = append(f.spaceSeen, r.Method+" "+r.URL.Path+" "+space)
	}
	echoSpace(w, r)
	if f.beforeServe != nil {
		f.beforeServe(r)
	}
	if f.managed.serve(w, r) {
		return
	}

	// The read-only component kit on the docs surface. Served BEFORE the auth
	// check below because the real one takes no credential either.
	if kitPath, ok := strings.CutPrefix(r.URL.Path, "/docs/api/kit/"); ok {
		f.serveKitFile(w, kitPath)
		return
	}

	if r.URL.Path == "/api/v2/authentication/me" {
		// The organization lookup, failing the way a revoked token makes it fail:
		// `app status` must degrade to a local report rather than abort.
		if f.failMe != 0 {
			http.Error(w, `{"error":"no"}`, f.failMe)
			return
		}
		body := map[string]any{
			"user":   map[string]any{"id": cmp.Or(f.meUserID, fakePrincipal), "email": "dev@example.com"},
			"role":   map[string]any{"name": "user", "privilegeLevel": f.privilegeLevel},
			"tenant": map[string]any{"id": testTenantID, "name": "Test Org"},
		}
		if f.dataAppFiles != 0 {
			body["limits"] = map[string]any{"dataAppFiles": f.dataAppFiles}
		}
		writeJSON(w, body)
		return
	}
	// The two legs of a preview frame fetch. BOTH must be matched before the
	// /feature/ branch below, which would otherwise swallow /feature/file/:id and
	// answer a file read with a feature.
	if fileID, ok := strings.CutPrefix(r.URL.Path, "/api/v2/feature/file/"); ok {
		f.serveFileRow(w, fileID)
		return
	}
	if key, ok := strings.CutPrefix(r.URL.Path, "/api/v2/file/download/"); ok {
		// r.URL.Path is DECODED, so the key's own slashes are back — which is
		// also the assertion: the client escaped the whole key into one segment
		// and it round-tripped.
		f.serveFileDownload(w, key)
		return
	}

	// GET /feature/:id — how publish learns whether the feature is shared.
	if featureID, ok := strings.CutPrefix(r.URL.Path, "/api/v2/feature/"); ok {
		switch status := f.featureStatus[featureID]; status {
		case 0:
		case http.StatusBadRequest:
			// The OLDER backend's answer for an id the caller cannot reach: the
			// raw table.ErrNoRows sentinel. A current one retyped that miss to
			// the 404 below, and this binary ships against both, so the arm
			// stays.
			http.Error(w, `{"error":"no rows"}`, status)
			return
		case http.StatusNotFound:
			http.Error(w, `{"error":"feature not found"}`, status)
			return
		default:
			http.Error(w, `{"error":"Internal server error"}`, status)
			return
		}
		scope, known := f.featureScope[featureID]
		if !known {
			scope = "private"
		}
		body := map[string]any{"id": featureID, "name": "Feature", "scope": scope}
		if space := f.featureSpace[featureID]; space != "" {
			body["spaceID"] = space
		}
		writeJSON(w, body)
		return
	}
	if spaceID, ok := strings.CutPrefix(r.URL.Path, "/api/v2/space/"); ok && r.Method == http.MethodGet {
		name, known := f.spaceNames[spaceID]
		if !known {
			http.Error(w, `{"error":"space not found"}`, http.StatusNotFound)
			return
		}
		writeJSON(w, map[string]any{"id": spaceID, "name": name, "isDefault": false})
		return
	}

	path := strings.TrimPrefix(r.URL.Path, "/api/v2/dataapp")
	path = strings.TrimPrefix(path, "/")

	if path == "scratch" && r.Method == http.MethodPut {
		f.serveScratch(w, r)
		return
	}

	// POST /dataapp — create.
	if path == "" && r.Method == http.MethodPost {
		f.serveCreate(w, r)
		return
	}

	if path == "compile" && r.Method == http.MethodPost {
		f.serveCompile(w, r)
		return
	}

	id, rest, _ := strings.Cut(path, "/")
	switch {
	case rest == "draft":
		draftID, ok := f.draftOf[id]
		if !ok {
			// The shape that matters: 200 with a null body, not a 404.
			writeJSON(w, nil)
			return
		}
		draft := *f.apps[draftID]
		if !f.omitCanDecide {
			decides := f.privilegeLevel <= 10 || f.maintains
			draft.CanDecide = &decides
		}
		f.writeRow(w, &draft)

	case rest == "checkout":
		f.checkouts++
		if f.beforeCheckout != nil {
			f.beforeCheckout(id)
		}
		f.serveCheckout(w, id)

	case rest == "validate":
		f.serveValidate(w, id)

	case rest == "preview":
		f.servePreview(w, r, id)

	case rest == "commit":
		var in api.CommitDraftInput
		decodeOptionalBody(f.t, r, &in)
		f.draftVersions = append(f.draftVersions, in.IfDraftVersion)
		if app := f.apps[id]; app != nil && refuseDraftAt(w, "app "+strconv.Quote(app.Name), in.IfDraftVersion, app.UpdatedAt) {
			return
		}
		if f.failCommit != 0 {
			http.Error(w, `{"error":"admin required to commit a shared data-app draft"}`, f.failCommit)
			return
		}
		if f.commitConflict != "" {
			http.Error(w, f.commitConflict, http.StatusConflict)
			return
		}
		f.committed = append(f.committed, id)
		if f.commitProposes {
			// Nothing is committed: the row becomes a proposal in place, so the
			// fake deliberately leaves the draft alone.
			writeJSON(w, api.DataAppCommitOutcome{DraftVersionEcho: echoOf(in.IfDraftVersion), DataAppID: id, FirstPublish: true, Proposed: true})
			return
		}
		f.commitDraft(id)
		writeJSON(w, api.DataAppCommitOutcome{DraftVersionEcho: echoOf(in.IfDraftVersion), DataAppID: id})

	case rest == "discard":
		f.discarded = append(f.discarded, id)
		f.dropDraft(id)
		writeJSON(w, nil)

	case rest == "request-review":
		if f.reviewConflict != "" {
			http.Error(w, f.reviewConflict, http.StatusConflict)
			return
		}
		f.reviewRequested = append(f.reviewRequested, id)
		writeJSON(w, nil)

	case rest == "updates" && f.updates != nil:
		if f.updates.Status != 0 {
			http.Error(w, `{"error":"`+http.StatusText(f.updates.Status)+`"}`, f.updates.Status)
			return
		}
		pending := f.updates.Pending
		if pending == nil {
			pending = []api.DataAppUpdate{}
		}
		writeJSON(w, map[string]any{
			"count":   f.updates.Count,
			"message": "Ronja's apps have changed since this app was built.",
			"pending": pending,
		})

	case rest == "files":
		f.serveFileList(w, id)

	case rest == "versions":
		// A LIST route: bare rows, and deliberately NOT through writeRow, since
		// the real one stamps no `url` on a listing. Newest first, which is the
		// order the drift anchor is read out of (element 0).
		rows := slices.Clone(f.versions[id])
		if rows == nil {
			rows = []api.DataApp{}
		}
		for i := range rows {
			if mine := rows[i].CreatedBy == fakePrincipal; !f.versionsWithoutCaller {
				rows[i].CreatedByCaller = &mine
			}
		}
		writeJSON(w, rows)

	case strings.HasPrefix(rest, "files/"):
		f.serveFile(w, r, id, strings.TrimPrefix(rest, "files/"))

	case rest == "" && r.Method == http.MethodPut:
		f.servePatch(w, r, id)

	case rest == "" && r.Method == http.MethodDelete:
		if _, ok := f.apps[id]; !ok {
			http.Error(w, `{"error":"not found"}`, http.StatusNotFound)
			return
		}
		f.deletedApps = append(f.deletedApps, id)
		delete(f.apps, id)
		delete(f.files, id)
		writeJSON(w, map[string]any{"dataAppID": id, "markedForDeletion": true})

	case rest == "":
		if status := f.failGetApp[id]; status != 0 {
			http.Error(w, `{"error":"boom"}`, status)
			return
		}
		app, ok := f.apps[id]
		if !ok {
			http.Error(w, `{"error":"not found"}`, http.StatusNotFound)
			return
		}
		// GET :id carries `managedBy` (backend/api/v2/dataapp/handler.go, the
		// single-row GET).
		row := *app
		row.ManagedBy = f.managed.managedBy("dataapp", app.ID, app.ParentDataAppID)
		f.writeRow(w, &row)

	default:
		http.Error(w, `{"error":"not found"}`, http.StatusNotFound)
	}
}

// scratchExpiry is when every test app the fake makes is deleted.
var scratchExpiry = time.Date(2026, 11, 25, 9, 41, 0, 0, time.UTC)

// serveScratch is PUT /dataapp/scratch: the sent id is kept while it names an
// unexpired test app of the fake's, and a new one is made otherwise.
func (f *fakeAppInstance) serveScratch(w http.ResponseWriter, r *http.Request) {
	var in scratchBody
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		f.t.Fatalf("decode scratch body: %v", err)
	}
	f.scratchSent = append(f.scratchSent, in)
	if f.scratchFail != 0 {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(f.scratchFail)
		_, _ = io.WriteString(w, f.scratchFailBody)
		return
	}
	id, previous := in.ID, ""
	switch {
	case id == "":
	case f.scratchApps[id]:
		previous = "kept"
	default:
		previous, id = "gone", ""
	}
	if id == "" {
		f.nextID++
		id = fmt.Sprintf("data_app-test-%d", f.nextID)
		f.scratchApps[id] = true
	}
	writeJSON(w, api.ScratchApp{ID: id, URL: fakeFrontendOrigin + "/apps/" + id, ExpiresAt: scratchExpiry,
		Previous: previous})
}

// fakePreviewAnswer is one canned answer to POST :id/preview.
//
// Body is sent VERBATIM, which is the point: the CLI writes report.json from
// the bytes rather than from a re-marshal, and only a fake that can send a body
// this package's mirror does not fully describe can prove it.
type fakePreviewAnswer struct {
	// Status is the HTTP status; 0 means 200.
	Status int
	Body   []byte
	// RetryAfter, when set, is sent as the header of the same name.
	RetryAfter string
}

// fakeUpdatesAnswer is GET :id/updates: a non-zero Status refuses with it,
// otherwise the route answers 200 with Count pending updates.
type fakeUpdatesAnswer struct {
	Status  int
	Count   int
	Pending []api.DataAppUpdate
}

// fakeBlob is one stored file: the row's storage key and its bytes.
type fakeBlob struct {
	Key  string
	Data []byte
}

// AnswerPreview appends one canned preview answer to the queue.
func (f *fakeAppInstance) AnswerPreview(answer fakePreviewAnswer) {
	f.previewAnswers = append(f.previewAnswers, answer)
}

// AnswerPreviewResult is AnswerPreview for an ordinary 200 observation.
func (f *fakeAppInstance) AnswerPreviewResult(result api.PreviewResult) {
	body, err := json.Marshal(result)
	if err != nil {
		f.t.Fatalf("encode preview result: %v", err)
	}
	f.AnswerPreview(fakePreviewAnswer{Body: body})
}

// AnswerPreviewBusy queues the 429 the endpoint answers a spent render pool
// with: a Retry-After header and a body carrying {busy: true}.
func (f *fakeAppInstance) AnswerPreviewBusy(message string) {
	body, err := json.Marshal(map[string]any{
		"busy": true, "message": message, "calibration": "a busy pool says nothing about your app",
	})
	if err != nil {
		f.t.Fatalf("encode busy body: %v", err)
	}
	f.AnswerPreview(fakePreviewAnswer{
		Status: http.StatusTooManyRequests, Body: body, RetryAfter: "15",
	})
}

// AddFileBlob registers a file row and its bytes, reachable by the two-call
// fetch a preview frame needs.
func (f *fakeAppInstance) AddFileBlob(fileID, key string, data []byte) {
	f.blobs[fileID] = fakeBlob{Key: key, Data: data}
}

func (f *fakeAppInstance) servePreview(w http.ResponseWriter, r *http.Request, id string) {
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		f.t.Fatalf("read preview body: %v", err)
	}
	f.previewBodies = append(f.previewBodies, raw)
	var in api.PreviewRequest
	if err := json.Unmarshal(raw, &in); err != nil {
		f.t.Fatalf("decode preview body: %v", err)
	}
	f.previewRequests = append(f.previewRequests, in)
	f.previewTargets = append(f.previewTargets, id)

	answer := fakePreviewAnswer{}
	if n := len(f.previewAnswers); n > 0 {
		idx := f.previewCalls
		if idx >= n {
			idx = n - 1
		}
		answer = f.previewAnswers[idx]
	}
	f.previewCalls++

	if answer.RetryAfter != "" {
		w.Header().Set("Retry-After", answer.RetryAfter)
	}
	status := answer.Status
	if status == 0 {
		status = http.StatusOK
	}
	body := answer.Body
	if body == nil {
		// The degenerate honest answer: a render that painted and saw nothing.
		body, _ = json.Marshal(api.PreviewResult{
			Rendered: true, Viewport: "desktop", DataAppID: id,
			Ops: []api.PreviewOp{}, Errors: []api.PreviewRuntimeError{},
			ConsoleErrors: []api.PreviewConsoleError{},
			Screenshots:   []api.PreviewScreenshot{},
		})
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

func (f *fakeAppInstance) serveFileRow(w http.ResponseWriter, fileID string) {
	f.fileRowCalls++
	blob, ok := f.blobs[fileID]
	if !ok {
		http.Error(w, `{"error":"not found"}`, http.StatusNotFound)
		return
	}
	writeJSON(w, api.File{
		ID: fileID, Name: "preview.png", FileKey: blob.Key,
		ContentType: "image/png", ContentSize: int64(len(blob.Data)),
	})
}

func (f *fakeAppInstance) serveFileDownload(w http.ResponseWriter, key string) {
	f.fileDownloadCalls++
	for _, blob := range f.blobs {
		if blob.Key == key {
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(blob.Data)
			return
		}
	}
	http.Error(w, `{"error":"not found"}`, http.StatusNotFound)
}

// AddKitFile registers one component-kit file at its import path.
func (f *fakeAppInstance) AddKitFile(path, source string) {
	f.kit[path] = source
}

// serveKitFile mirrors the docs route: verbatim source as text/plain, and a
// PLAIN-TEXT 404 breadcrumb for anything else — no route is mounted for a path
// that is not in the kit, so an unknown one falls through to the API's own
// not-found page rather than a JSON error envelope.
func (f *fakeAppInstance) serveKitFile(w http.ResponseWriter, path string) {
	source, ok := f.kit[path]
	if !ok {
		body := f.kitNotFoundBody
		if body == "" {
			body = "404 page not found\n\nThis is the Ronja API. Start at /llms.txt\n"
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(body))
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = w.Write([]byte(source))
}

func (f *fakeAppInstance) serveCreate(w http.ResponseWriter, r *http.Request) {
	var in api.CreateDataAppInput
	decodeBody(f.t, r, &in)
	f.created = append(f.created, in)
	if f.failCreate != 0 {
		http.Error(w, fmt.Sprintf(`{"error":%q}`, f.failCreateMessage), f.failCreate)
		return
	}
	f.nextID++
	// Created as a PARENTLESS DRAFT and empty, exactly as rdataapp.Create does
	// since migration 000495 — the same shape a workflow has always had. The row
	// the create returns IS the row the push writes to; there is no checkout.
	app := f.AddApp(&api.DataApp{
		ID:             fmt.Sprintf("data_app-new-%d", f.nextID),
		Name:           in.Name,
		FeatureID:      in.FeatureID,
		Lifecycle:      api.LifecycleDraft,
		DrafterUserID:  fakePrincipal,
		DataAppAccess:  in.DataAppAccess,
		AllowedFolders: fakeAppFolders(in.AllowedFolders),
		Description:    in.Description,
		ServerDataOnly: in.ServerDataOnly,
		// No bundle: nothing has compiled yet.
		BundleFileKey: " ",
	})
	app.BundleFileKey = ""
	if status, body := f.managed.createClaim("dataapp", in.FeatureID, app.ID, in.Managed); status != 0 {
		delete(f.apps, app.ID)
		delete(f.files, app.ID)
		writeCreateRefusal(w, status, body)
		return
	}
	f.writeRow(w, app)
}

func (f *fakeAppInstance) serveCheckout(w http.ResponseWriter, liveID string) {
	live, ok := f.apps[liveID]
	if !ok {
		http.Error(w, `{"error":"not found"}`, http.StatusNotFound)
		return
	}
	if draftID, exists := f.draftOf[liveID]; exists {
		// Idempotent, as EnsureDraftForCaller is.
		f.writeRow(w, f.apps[draftID])
		return
	}
	f.nextID++
	draftID := fmt.Sprintf("data_app-draft-%d", f.nextID)
	copied := append([]api.DataAppFile{}, f.files[liveID]...)
	for i := range copied {
		copied[i].DataAppID = draftID
	}
	draft := f.AddApp(&api.DataApp{
		ID:              draftID,
		ParentDataAppID: liveID,
		Lifecycle:       api.LifecycleDraft,
		Name:            live.Name,
		Description:     live.Description,
		ServerDataOnly:  live.ServerDataOnly,
		Entrypoint:      live.Entrypoint,
		FeatureID:       live.FeatureID,
		DataAppAccess:   live.DataAppAccess,
		AllowedFolders:  slices.Clone(live.AllowedFolders),
		UpdatedAt:       live.UpdatedAt.Add(time.Minute),
		BaseVersionID:   fakeHead(liveID, len(f.versions[liveID]) > 0, func() string { return f.versions[liveID][0].ID }),
		// buildDraftFromParent leaves bundle_file_key empty by design.
		BundleFileKey: " ",
	}, copied...)
	draft.BundleFileKey = ""
	f.draftOf[liveID] = draftID
	f.writeRow(w, draft)
}

// fakeCompileAnswer is one staged answer of POST /dataapp/compile.
type fakeCompileAnswer struct {
	status     int
	body       string
	retryAfter string
}

func (f *fakeAppInstance) serveCompile(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		f.t.Fatalf("read the compile body: %v", err)
	}
	f.compileBodies = append(f.compileBodies, body)
	if len(f.compileAnswers) > 0 {
		a := f.compileAnswers[0]
		f.compileAnswers = f.compileAnswers[1:]
		if a.retryAfter != "" {
			w.Header().Set("Retry-After", a.retryAfter)
		}
		w.Header().Set("Content-Type", "application/json")
		if !json.Valid([]byte(a.body)) {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		}
		w.WriteHeader(a.status)
		_, _ = io.WriteString(w, a.body)
		return
	}
	if f.validateFails != "" && f.validateStatus < 500 {
		writeJSON(w, map[string]any{"compiled": false, "compileError": map[string]any{"message": f.validateFails, "diagnostics": []any{}}})
		return
	}
	writeJSON(w, map[string]any{"compiled": true})
}

// serveValidate models the FIXED handler: it always recompiles, so a draft whose
// source does not compile is refused however stale its bundle key is.
func (f *fakeAppInstance) serveValidate(w http.ResponseWriter, id string) {
	f.validated = append(f.validated, id)
	app, ok := f.apps[id]
	if !ok {
		http.Error(w, `{"error":"not found"}`, http.StatusNotFound)
		return
	}
	if f.validateFails != "" {
		status := f.validateStatus
		if status == 0 {
			status = http.StatusBadRequest
		}
		http.Error(w, fmt.Sprintf(`{"error":%q}`, f.validateFails), status)
		return
	}
	if f.validateUnstamped {
		app.ValidatedAt = nil
		f.writeRow(w, app)
		return
	}
	stamped := app.UpdatedAt.Add(time.Second)
	app.ValidatedAt = &stamped
	app.BundleFileKey = "dataapp/" + id + "-fresh.html"
	f.writeRow(w, app)
}

// serveFileList answers with the files of EXACTLY the row named, as the real
// handler does (api/v2/dataapp resolveFileSourceID: "always the row that was
// named"; `?live` is a deprecated no-op). It used to model the OLD
// draft-preferring default — asked for a live app's files while the caller had
// a draft open, it answered with the draft's — after the server had stopped
// doing that, so a CLI reading live while a draft was open was tested against
// a server that no longer exists.
func (f *fakeAppInstance) serveFileList(w http.ResponseWriter, id string) {
	f.FileReads = append(f.FileReads, id)
	if status := f.failFileList[id]; status != 0 {
		http.Error(w, `{"error":"unavailable"}`, status)
		return
	}
	if _, ok := f.apps[id]; !ok {
		if files, isVersion := f.versionFiles[id]; isVersion {
			writeJSON(w, files)
			return
		}
		http.Error(w, `{"error":"not found"}`, http.StatusNotFound)
		return
	}
	files := f.files[id]
	if files == nil {
		files = []api.DataAppFile{}
	}
	writeJSON(w, files)
}

func (f *fakeAppInstance) serveFile(w http.ResponseWriter, r *http.Request, id, filePath string) {
	if f.beforeFileWrite != nil && (r.Method == http.MethodPut || r.Method == http.MethodDelete) {
		f.beforeFileWrite(r.Method, filePath)
	}
	switch r.Method {
	case http.MethodGet:
		if status := f.failGetFile[filePath]; status != 0 {
			http.Error(w, `{"error":"boom"}`, status)
			return
		}
		for _, file := range f.files[id] {
			if file.Path == filePath {
				writeJSON(w, file)
				return
			}
		}
		// 400 {"error":"no rows"}, NOT a 404, and it is the production answer
		// rather than a simplification: GET :id/files/*path is the one route
		// the backend deliberately kept on the old shape (api/v2/dataapp:
		// fileRouteMiss, pinned by TestFileRouteMissStaysA400), precisely
		// because reconcileUncertainAppWrite reads a 404 there as "this path is
		// gone" and drops it from the sync baseline. So that branch is DORMANT
		// against every shipped backend by design, and a fake that 404s here
		// would exercise a branch no server reaches while leaving the branch
		// every server DOES reach untested. TestAppReconcile404BranchIsDormant
		// covers the 404 half against a hypothetical future server.
		http.Error(w, `{"error":"no rows"}`, http.StatusBadRequest)

	case http.MethodPut:
		var body struct {
			Content    string  `json:"content"`
			BaseSha256 *string `json:"baseSha256"`
		}
		decodeBody(f.t, r, &body)
		f.fileWrites = append(f.fileWrites, recordedFileWrite{Method: "PUT", Path: filePath, BaseSha256: body.BaseSha256})
		if status := f.failPut[filePath]; status != 0 {
			http.Error(w, `{"error":"boom"}`, status)
			return
		}
		// The target is resolved BEFORE the precondition is checked, because
		// that is the server's own order: resolveMutationTarget may auto-fork a
		// draft, and rdataapp checks the assertion against the row the write
		// actually lands on. A fake that compared against the id in the URL
		// would pass a CLI that asserts the wrong row's bytes.
		target := f.mutationTarget(id)
		// Checked BEFORE the write and rolled back by simply not doing it,
		// which is what the server's in-transaction check amounts to from the
		// outside.
		if f.refusePrecondition(w, target, filePath, body.BaseSha256) {
			return
		}
		saved := f.putFile(target, filePath, body.Content)
		if status := f.failPutAfterWrite[filePath]; status != 0 {
			// The row is already written; only the recompile/upload failed.
			http.Error(w, `{"error":"upload bundle: boom"}`, status)
			return
		}
		resp := map[string]any{
			"id": saved.ID, "dataAppID": target, "path": filePath,
			"content": saved.Content, "updatedAt": saved.UpdatedAt,
		}
		// A failed recompile is reported INSIDE a 200 alongside the saved row:
		// the write committed before the compile ran.
		if message, fails := f.compileFails[filePath]; fails {
			resp["compileError"] = map[string]any{
				"message":     message,
				"diagnostics": []map[string]any{{"message": message, "line": 1, "column": 0, "file": filePath}},
			}
			f.apps[target].ValidatedAt = nil
		} else if warnings := f.lintWarnings[filePath]; len(warnings) > 0 {
			resp["warnings"] = warnings
		}
		// The server's icon answer: a root icon.svg compiles nothing, so its
		// 200 carries a status and never a compileError or warnings
		// (api/v2/dataapp FileSaveResponse). Staged by path because that is
		// the server's own rule; a test stages no compile or lint for it.
		if filePath == "icon.svg" {
			resp["status"] = "icon_saved"
		}
		writeJSON(w, resp)

	case http.MethodDelete:
		// A DELETE legitimately carries NO body at all — that is the shape the
		// route took before preconditions existed, and still the shape of an
		// unconditional delete.
		var body struct {
			BaseSha256 *string `json:"baseSha256"`
		}
		decodeOptionalBody(f.t, r, &body)
		f.fileWrites = append(f.fileWrites, recordedFileWrite{Method: "DELETE", Path: filePath, BaseSha256: body.BaseSha256})
		if status := f.failDelete[filePath]; status != 0 {
			http.Error(w, `{"error":"boom"}`, status)
			return
		}
		if filePath == appIconPath {
			http.Error(w, `{"error":"An app's icon can be replaced, never removed: write a new icon.svg to change it."}`, http.StatusBadRequest)
			return
		}
		target := f.mutationTarget(id)
		if f.refusePrecondition(w, target, filePath, body.BaseSha256) {
			return
		}
		f.deleteFile(target, filePath)
		if status := f.failDeleteAfterWrite[filePath]; status != 0 {
			// The row is already gone; only the recompile/upload failed.
			http.Error(w, `{"error":"upload bundle: boom"}`, status)
			return
		}
		writeJSON(w, map[string]any{"dataAppID": target})

	default:
		http.Error(w, `{"error":"not found"}`, http.StatusNotFound)
	}
}

func (f *fakeAppInstance) servePatch(w http.ResponseWriter, r *http.Request, id string) {
	var patch api.DataAppPatch
	decodeBody(f.t, r, &patch)
	f.patches = append(f.patches, patch)
	if f.failPatch != 0 {
		http.Error(w, fmt.Sprintf(`{"error":%q}`, f.failPatchMessage), f.failPatch)
		return
	}
	target := f.mutationTarget(id)
	app := f.apps[target]
	if app == nil {
		http.Error(w, `{"error":"not found"}`, http.StatusNotFound)
		return
	}
	if patch.Name != nil {
		app.Name = *patch.Name
	}
	if patch.Description != nil {
		app.Description = *patch.Description
	}
	if patch.ServerDataOnly != nil {
		app.ServerDataOnly = *patch.ServerDataOnly
	}
	if patch.AllowedTableIDs != nil {
		app.AllowedTableIDs = *patch.AllowedTableIDs
	}
	if patch.AllowedSecretIDs != nil {
		app.AllowedSecretIDs = *patch.AllowedSecretIDs
	}
	if patch.AllowedAgentIDs != nil {
		app.AllowedAgentIDs = *patch.AllowedAgentIDs
	}
	if patch.AllowedWorkflowIDs != nil {
		app.AllowedWorkflowIDs = *patch.AllowedWorkflowIDs
	}
	if patch.AllowedCodexIDs != nil {
		app.AllowedCodexIDs = *patch.AllowedCodexIDs
	}
	if patch.AllowedMetricIDs != nil {
		app.AllowedMetricIDs = *patch.AllowedMetricIDs
	}
	if patch.Capabilities != nil {
		app.Capabilities = *patch.Capabilities
	}
	if patch.AllowedFolders != nil {
		app.AllowedFolders = fakeAppFolders(*patch.AllowedFolders)
	}
	app.Normalize()
	f.writeRow(w, app)
}

// mutationTarget mirrors resolveMutationTarget: a write to a LIVE app lands on
// the caller's draft, forking one when there is none.
func (f *fakeAppInstance) mutationTarget(id string) string {
	app := f.apps[id]
	if app == nil || app.Lifecycle != api.LifecycleLive {
		return id
	}
	if draftID, ok := f.draftOf[id]; ok {
		return draftID
	}
	rec := httptest.NewRecorder()
	f.serveCheckout(rec, id)
	return f.draftOf[id]
}

func (f *fakeAppInstance) putFile(id, path, content string) api.DataAppFile {
	if app := f.apps[id]; app != nil {
		app.UpdatedAt = app.UpdatedAt.Add(time.Minute)
		// Every write clears validated_at; a clean compile re-stamps it.
		stamped := app.UpdatedAt
		app.ValidatedAt = &stamped
	}
	for i := range f.files[id] {
		if f.files[id][i].Path == path {
			f.files[id][i].Content = content
			return f.files[id][i]
		}
	}
	file := api.DataAppFile{
		ID: fmt.Sprintf("dataappfile-%s-%s", id, path), DataAppID: id,
		Path: path, Content: content,
		UpdatedAt: time.Date(2026, 8, 4, 12, 0, 0, 0, time.UTC),
	}
	f.files[id] = append(f.files[id], file)
	return file
}

func (f *fakeAppInstance) deleteFile(id, path string) {
	kept := f.files[id][:0]
	for _, file := range f.files[id] {
		if file.Path != path {
			kept = append(kept, file)
		}
	}
	f.files[id] = kept
}

// commitDraft moves a draft's content onto its parent and deletes the draft, the
// way commitDraftInTx does.
func (f *fakeAppInstance) commitDraft(draftID string) {
	draft := f.apps[draftID]
	if draft == nil {
		return
	}
	if draft.ParentDataAppID == "" {
		// A PARENTLESS draft — a created app never published — is promoted IN
		// PLACE: the same id becomes the live app (POST /dataapp mints the
		// draft, and its first commit is what makes it exist for everyone; see
		// resolveAppPushTarget). It files the app's first version.
		if draft.Lifecycle == api.LifecycleDraft {
			draft.Lifecycle = api.LifecycleLive
			f.versions[draft.ID] = append([]api.DataApp{{ID: fmt.Sprintf("dav-commit-%d", len(f.committed)),
				CreatedBy: fakePrincipal, CommittedAt: &draft.UpdatedAt}}, f.versions[draft.ID]...)
		}
		return
	}
	parent := f.apps[draft.ParentDataAppID]
	if parent != nil {
		parent.Name = draft.Name
		parent.Description, parent.ServerDataOnly = draft.Description, draft.ServerDataOnly
		parent.DataAppAccess = draft.DataAppAccess
		parent.AllowedFolders = draft.AllowedFolders
		parent.BundleFileKey = draft.BundleFileKey
		parent.ValidatedAt = draft.ValidatedAt
		parent.UpdatedAt = draft.UpdatedAt.Add(time.Minute)
		copied := append([]api.DataAppFile{}, f.files[draftID]...)
		for i := range copied {
			copied[i].DataAppID = parent.ID
		}
		f.files[parent.ID] = copied
		// Every commit files a version, as rdataapp's does — even one changing
		// nothing, which is the empty version an idempotent apply must never
		// mint. Newest first, so the head moves to it.
		f.versions[parent.ID] = append([]api.DataApp{versionOf(parent, fmt.Sprintf("dav-commit-%d", len(f.committed)), fakePrincipal, parent.UpdatedAt)},
			f.versions[parent.ID]...)
		f.versionFiles[f.versions[parent.ID][0].ID] = slices.Clone(copied)
	}
	f.dropDraft(draftID)
}

// versionOf is the version row a commit of app files: the app's settings, as
// rdataapp's version rows carry them.
func versionOf(app *api.DataApp, id, by string, at time.Time) api.DataApp {
	return api.DataApp{ID: id, CreatedBy: by, CommittedAt: &at, Name: app.Name, Description: app.Description,
		ServerDataOnly: app.ServerDataOnly, DataAppAccess: app.DataAppAccess, AllowedFolders: app.AllowedFolders}
}

// snapshotHead files the live app's current files under its head version, when
// no commit has (see fakeInstance.snapshotHead).
func (f *fakeAppInstance) snapshotHead(id string) {
	if versions := f.versions[id]; len(versions) > 0 {
		if _, ok := f.versionFiles[versions[0].ID]; !ok {
			f.versionFiles[versions[0].ID] = slices.Clone(f.files[id])
		}
	}
}

func (f *fakeAppInstance) dropDraft(draftID string) {
	draft := f.apps[draftID]
	if draft == nil {
		return
	}
	delete(f.draftOf, draft.ParentDataAppID)
	delete(f.apps, draftID)
	delete(f.files, draftID)
}

// refusePrecondition mirrors rdataapp.checkFilePrecondition, which is the
// point: a CLI that sends a hash of the wrong thing has to fail here the way it
// would in production, not be waved through by a fake that ignores the field.
//
// `id` is the row the write LANDS on (the auto-fork target), not the id in the
// URL — see the call site.
//
// It duplicates fakeInstance.refusePrecondition rather than sharing it because
// the two fakes are separate hand-written servers all the way down and neither
// has ever reached into the other; the shared thing is recordedFileWrite, which
// is data. Reports whether it answered (with a 409).
func (f *fakeAppInstance) refusePrecondition(w http.ResponseWriter, id, path string, want *string) bool {
	if want == nil || !f.enforcePreconditions {
		return false
	}
	content, exists := f.FileContents(id)[path]
	switch {
	case *want == "" && !exists:
		return false
	case *want == "":
		http.Error(w, `{"error":"`+path+` already exists on this data app, but the write asserted it did not"}`,
			http.StatusConflict)
	case exists && wfdir.HashString(content) == *want:
		return false
	case !exists:
		http.Error(w, `{"error":"`+path+` does not exist on this data app, but the write asserted its content hashed to `+*want+`"}`,
			http.StatusConflict)
	default:
		http.Error(w, `{"error":"`+path+` changed since you last read it (it now hashes to `+
			wfdir.HashString(content)+`, the write expected `+*want+`)"}`, http.StatusConflict)
	}
	return true
}

// writesFor returns the recorded file writes for one path, in order.
func (f *fakeAppInstance) writesFor(path string) []recordedFileWrite {
	var out []recordedFileWrite
	for _, w := range f.fileWrites {
		if w.Path == path {
			out = append(out, w)
		}
	}
	return out
}

// FileContents flattens one row's files for assertions.
func (f *fakeAppInstance) FileContents(id string) map[string]string {
	out := map[string]string{}
	for _, file := range f.files[id] {
		out[file.Path] = file.Content
	}
	return out
}

// signInApp points the CLI at a fake data-app instance with a credential in an
// isolated config dir.
func signInApp(t *testing.T, f *fakeAppInstance) {
	t.Helper()
	signInTo(t, f.URL())
}

// writeAppFolder lays out a data-app folder on disk: a manifest of the right
// kind, an optional binding, and the given files.
//
// Returns the root. The baseline is written separately by the tests that need
// one, because "has no baseline" is itself a state under test.
func writeAppFolder(t *testing.T, dir string, manifest *wfdir.Manifest, files map[string]string) string {
	t.Helper()
	if manifest.Kind == "" {
		manifest.Kind = wfdir.KindDataApp
	}
	if manifest.Entrypoint == "" {
		manifest.Entrypoint = wfdir.DataAppKind.DefaultEntrypoint
	}
	if err := wfdir.SaveManifest(dir, manifest); err != nil {
		t.Fatalf("write manifest: %v", err)
	}
	for path, content := range files {
		if err := wfdir.WriteFile(dir, path, content); err != nil {
			t.Fatalf("write %s: %v", path, err)
		}
	}
	return dir
}

// appManifestOf reads a folder's manifest back for assertions.
func appManifestOf(t *testing.T, root string) *wfdir.Manifest {
	t.Helper()
	m, err := wfdir.LoadManifest(root, wfdir.DataAppKind)
	if err != nil {
		t.Fatalf("load manifest: %v", err)
	}
	return m
}

// appStateOf reads a folder's baseline back for assertions.
func appStateOf(t *testing.T, root string) *wfdir.State {
	t.Helper()
	s, err := wfdir.LoadState(root)
	if err != nil {
		t.Fatalf("load state: %v", err)
	}
	return s
}

// decodeJSONInto is decodeJSON for a typed payload.
func decodeJSONInto(t *testing.T, out string, into any) {
	t.Helper()
	if err := json.Unmarshal([]byte(out), into); err != nil {
		t.Fatalf("output is not JSON (%v):\n%s", err, out)
	}
}
