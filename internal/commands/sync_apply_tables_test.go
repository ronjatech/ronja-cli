package commands

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ronjatech/ronja-cli/internal/api"
	"github.com/ronjatech/ronja-cli/internal/markers"
	"github.com/ronjatech/ronja-cli/internal/wfdir"
)

// Under `sync apply`, each changed pipeline table goes live in its turn,
// holding its readers until the run releases them (sync_apply_tables.go).

// chainFolder is a pipeline folder "out" on stack prod bound to tables, as a
// change list's copy (no .ronja/), with edit written over it.
func chainFolder(t *testing.T, edit map[string]string, tables ...*api.Table) (f *fakePipelineInstance, tree, root string) {
	t.Helper()
	f, tree, root = clonedTables(t, tables...)
	for path, code := range edit {
		writeLocal(t, root, path, code)
	}
	dropRonjaDir(t, root)
	return f, tree, root
}

// chainTables are a → m → b: m reads a, b reads m.
func chainTables() []*api.Table {
	return []*api.Table{
		{ID: "table-a", Name: "a", Code: "SELECT 1 AS id FROM raw"},
		{ID: "table-m", Name: "m", Code: "SELECT * FROM {{ ref('table-a') }}", InputModels: []string{"table-a"}},
		{ID: "table-b", Name: "b", Code: "SELECT * FROM {{ ref('table-m') }}", InputModels: []string{"table-m"}},
	}
}

const (
	newA = "SELECT 1 AS id, 2 AS added FROM raw"
	newM = "SELECT id, added FROM {{ ref('table-a') }}"
	newB = "SELECT id, added FROM {{ ref('table-m') }}"
)

// clonedTables is a pipeline folder "out" on stack prod cloned from a feature
// holding tables, its baseline kept.
func clonedTables(t *testing.T, tables ...*api.Table) (f *fakePipelineInstance, tree, root string) {
	t.Helper()
	f = newFakePipelineInstance(t)
	signInPipeline(t, f)
	f.AddFeature("collection-1", "Sales pipeline", "private")
	for _, table := range tables {
		f.AddTable(table)
	}
	tree = t.TempDir()
	if _, stderr, err := runPipelineCLI(t, tree, "pipeline", "clone", "collection-1", "out", "--stack", "prod", "--json"); err != nil {
		t.Fatalf("clone: %v\n%s", err, stderr)
	}
	return f, tree, filepath.Join(tree, "out")
}

func unitOf(t *testing.T, line syncApplyFolderReport, path string) syncApplyUnitReport {
	t.Helper()
	for _, u := range line.Units {
		if u.Path == path {
			return u
		}
	}
	t.Fatalf("no unit %s in %+v", path, line.Units)
	return syncApplyUnitReport{}
}

// commitsOf is each table commit, in order, as "table?cascade".
func commitsOf(f *fakePipelineInstance) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.cascades)
}

func releasesOf(f *fakePipelineInstance) [][]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.releases)
}

func builtOnOf(f *fakePipelineInstance, table, input string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.builtOn[table][input]
}

func applyReport(t *testing.T, tree string) *syncApplyReport {
	t.Helper()
	out, _, _ := runPipelineCLI(t, tree, "sync", "apply", "--stack", "prod", "--json")
	return applyReportOf(t, out)
}

func TestSyncApplyPublishesAChainInOrder(t *testing.T) {
	f, tree, _ := chainFolder(t, map[string]string{"a.sql": newA, "m.sql": newM}, chainTables()...)
	line := pipelineApplyLine(t, tree, false)
	if line.Verdict != verdictApplied {
		t.Fatalf("apply says %s (%s): %s", line.Verdict, line.Reason, line.Detail)
	}
	if got := commitsOf(f); !slices.Equal(got, []string{"table-a?defer", "table-m?defer"}) {
		t.Fatalf("commits %v, want a's then m's, each holding its readers", got)
	}
	if got := builtOnOf(f, "table-m", "table-a"); got != newA {
		t.Fatalf("m's draft built on a = %q, want a's new SQL, live before m built", got)
	}
	if got := f.CodeOf("table-m"); got != newM {
		t.Fatalf("live m = %q", got)
	}
}

func TestAnUnchangedMiddleTableIsRebuiltInItsTurn(t *testing.T) {
	f, tree, _ := chainFolder(t, map[string]string{"a.sql": newA, "b.sql": newB}, chainTables()...)
	dry := pipelineApplyLine(t, tree, true)
	if m := unitOf(t, dry, "m.sql"); m.Action != string(applyActionUpdate) || m.Detail != "rebuild only: reads out/a.sql" {
		t.Fatalf("the dry run plans m.sql as %s (%s), want update (rebuild only: reads out/a.sql)", m.Action, m.Detail)
	}

	line := pipelineApplyLine(t, tree, false)
	if line.Verdict != verdictApplied {
		t.Fatalf("apply says %s (%s): %s", line.Verdict, line.Reason, line.Detail)
	}
	if got := commitsOf(f); !slices.Equal(got, []string{"table-a?defer", "table-m?defer", "table-b?defer"}) {
		t.Fatalf("commits %v, want a, m and b in order", got)
	}
	if got := builtOnOf(f, "table-m", "table-a"); got != newA {
		t.Fatalf("m was rebuilt on a = %q, want a's new SQL", got)
	}
	// b's draft builds after m's rebuild went live: m's commit comes before
	// b's sync.
	requests := f.requestOrder()
	mCommit := slices.Index(requests, "POST /api/v2/feature/model/table-draft-2/commit")
	bSync := slices.Index(requests, "POST /api/v2/feature/model/table-draft-3/sync")
	if mCommit < 0 || bSync < 0 || mCommit > bSync {
		t.Fatalf("m's commit at %d, b's sync at %d, want m live before b builds", mCommit, bSync)
	}
	if got := unitOf(t, line, "m.sql"); got.Detail != "rebuild only: reads out/a.sql" || got.Outcome != unitOutcomeApplied {
		t.Errorf("apply reports m.sql as %+v", got)
	}
}

func TestAFailedTableHoldsBackOnlyItsReaders(t *testing.T) {
	f, tree, _ := chainFolder(t, map[string]string{
		"a.sql": newA, "m.sql": newM, "b.sql": newB, "other.sql": "SELECT 2 AS id FROM raw",
	}, append(chainTables(), &api.Table{ID: "table-other", Name: "other", Code: "SELECT 1 AS id FROM raw"})...)
	f.syncOutcome["table-m"] = "build_failed"
	line := pipelineApplyLine(t, tree, false)
	if line.Verdict != verdictRefused {
		t.Fatalf("apply says %s: %s; m's draft did not build", line.Verdict, line.Detail)
	}
	if got := f.CodeOf("table-a"); got != newA {
		t.Errorf("live a = %q; a built before m and stays live", got)
	}
	if got := f.CodeOf("table-other"); got != "SELECT 2 AS id FROM raw" {
		t.Errorf("live other = %q; it reads nothing that failed", got)
	}
	if f.draftOf["table-m"] == "" {
		t.Error("m's failed draft was not left open")
	}
	b := unitOf(t, line, "b.sql")
	if b.Outcome != unitOutcomeNotAttempted || b.OutcomeDetail != "waits on out/m.sql, which failed" {
		t.Errorf("b.sql reports %s: %q, want not attempted, waiting on out/m.sql", b.Outcome, b.OutcomeDetail)
	}
	if slices.Contains(f.checkouts, "table-b") {
		t.Error("b was drafted though the table it reads failed")
	}
	if got := f.CodeOf("table-b"); got != "SELECT * FROM {{ ref('table-m') }}" {
		t.Errorf("live b = %q", got)
	}
}

func TestAPublishHoldsReadersUntilTheRelease(t *testing.T) {
	f, tree, _ := chainFolder(t, map[string]string{"a.sql": newA, "m.sql": newM}, chainTables()...)
	var heldAtRelease []string
	f.beforeServe = func(r *http.Request) {
		if r.URL.Path == "/api/v2/feature/model/cascade" && heldAtRelease == nil {
			f.mu.Lock()
			for id := range f.held {
				heldAtRelease = append(heldAtRelease, id)
			}
			f.mu.Unlock()
			slices.Sort(heldAtRelease)
		}
	}
	line := pipelineApplyLine(t, tree, false)
	if line.Verdict != verdictApplied {
		t.Fatalf("apply says %s (%s): %s", line.Verdict, line.Reason, line.Detail)
	}
	if !slices.Equal(heldAtRelease, []string{"table-a", "table-m"}) {
		t.Fatalf("held at the release: %v, want a's and m's readers", heldAtRelease)
	}
	if got := releasesOf(f); len(got) != 1 || !slices.Equal(got[0], []string{"table-a", "table-m"}) {
		t.Fatalf("releases %v, want one release of [table-a table-m]", got)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.held) != 0 {
		t.Fatalf("readers still held after the run: %v", f.held)
	}
}

// The deploy job names its deadline in the environment. A deadline reached
// after a went live still releases a's readers, in the time a release gets
// past it.
func TestTheReleaseRunsAtTheDeadline(t *testing.T) {
	f, tree, _ := chainFolder(t, map[string]string{"a.sql": newA, "m.sql": newM}, chainTables()...)
	slept := false
	f.beforeServe = func(r *http.Request) {
		if !slept && r.URL.Path == "/api/v2/feature/model/table-draft-2/sync" {
			slept = true
			time.Sleep(2500 * time.Millisecond)
		}
	}
	time.Sleep(time.Until(time.Now().Truncate(time.Second).Add(time.Second)))
	t.Setenv(changeListDeadlineEnv, time.Now().Add(2*time.Second).Format(time.RFC3339))
	report := applyReport(t, tree)
	line := applyFolderLine(t, report, "out")
	if line.Reason != syncReasonInterrupted || !strings.Contains(line.Detail+unitOf(t, line, "m.sql").OutcomeDetail, "deadline") {
		t.Fatalf("apply says %s (%s): %s; want stopped at the deadline", line.Verdict, line.Reason, line.Detail)
	}
	if got := f.CodeOf("table-a"); got != newA {
		t.Fatalf("live a = %q, want a live before the deadline", got)
	}
	if got := releasesOf(f); len(got) != 1 || !slices.Equal(got[0], []string{"table-a"}) {
		t.Fatalf("releases %v, want a's readers released after the deadline", got)
	}
}

func TestAnUnparsableDeployDeadlineIsRefused(t *testing.T) {
	f, tree, _ := chainFolder(t, map[string]string{"a.sql": newA}, chainTables()...)
	before := len(f.requestOrder())
	t.Setenv(changeListDeadlineEnv, "in ten minutes")
	_, err := runCLI(t, tree, "sync", "apply", "--stack", "prod", "--json")
	if err == nil || !strings.Contains(err.Error(), changeListDeadlineEnv) {
		t.Fatalf("err = %v, want a refusal naming %s", err, changeListDeadlineEnv)
	}
	if after := len(f.requestOrder()); after != before {
		t.Fatalf("%d requests were made under a deadline that is not a time", after-before)
	}
}

// A folder the deploy's deadline stopped before says so, not that someone
// interrupted the run.
func TestTheDeadlineReportSaysTheDeadlineWasReached(t *testing.T) {
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	rest := []plannedFolder{{line: syncApplyFolderReport{Path: "out", Units: []syncApplyUnitReport{}}}}
	markApplyInterrupted(ctx, rest)
	if got := rest[0].line.Detail; !strings.Contains(got, "the deploy's deadline was reached") || strings.Contains(got, "interrupted") {
		t.Fatalf("detail = %q, want the deadline named", got)
	}
}

// A change list's copy plans a rebuild-only table holding a person's open
// draft as draft_open, carrying the draft its approval discards.
func TestAPersonsOpenDraftOnARebuildOnlyTableIsCarried(t *testing.T) {
	f, tree, _ := chainFolder(t, map[string]string{"a.sql": newA, "b.sql": newB}, chainTables()...)
	f.AddDraft("table-m", "table-m-draft", "SELECT id FROM {{ ref('table-a') }} WHERE id > 0")

	dry := pipelineApplyLine(t, tree, true)
	m := unitOf(t, dry, "m.sql")
	if m.Reason != syncReasonDraftOpen || m.Draft == nil || m.Draft.ID != "table-m-draft" {
		t.Fatalf("the dry run's m.sql is %+v, want draft_open carrying table-m-draft", m)
	}

	// The deploy's discard of the draft the approval named.
	f.mu.Lock()
	f.dropDraft("table-m-draft")
	f.mu.Unlock()

	line := pipelineApplyLine(t, tree, false)
	if line.Verdict != verdictApplied {
		t.Fatalf("apply after the discard says %s (%s): %s", line.Verdict, line.Reason, line.Detail)
	}
	if !slices.Contains(f.checkouts, "table-m") {
		t.Fatal("m was not rebuilt after its draft was discarded")
	}
	if got := f.CodeOf("table-m"); got != "SELECT * FROM {{ ref('table-a') }}" {
		t.Fatalf("live m = %q, want its own SQL", got)
	}
}

// With a local .ronja, an apply that would rebuild a table holding a person's
// open draft refuses it as that open draft, not as drift; a goes live before
// it, and b waits on it.
func TestAPersonsOpenDraftOnARebuildOnlyTableIsRefusedAsOpen(t *testing.T) {
	f, tree, root := clonedTables(t, chainTables()...)
	writeLocal(t, root, "a.sql", newA)
	writeLocal(t, root, "b.sql", newB)
	const theirs = "SELECT id FROM {{ ref('table-a') }} WHERE id > 0"
	f.AddDraft("table-m", "table-m-draft", theirs)

	line := pipelineApplyLine(t, tree, false)
	if line.Verdict != verdictRefused || line.Reason != syncReasonDraftOpen {
		t.Fatalf("apply says %s (%s): %s; want refused (draft_open)", line.Verdict, line.Reason, line.Detail)
	}
	if m := unitOf(t, line, "m.sql"); m.Outcome != unitOutcomeRefused || !strings.Contains(m.OutcomeDetail, "draft table-m-draft is open") {
		t.Errorf("m.sql reports %s: %q, want refused, naming its open draft", m.Outcome, m.OutcomeDetail)
	}
	if b := unitOf(t, line, "b.sql"); b.Outcome != unitOutcomeNotAttempted || b.OutcomeDetail != "waits on out/m.sql, which failed" {
		t.Errorf("b.sql reports %s: %q", b.Outcome, b.OutcomeDetail)
	}
	if f.CodeOf("table-m-draft") != theirs {
		t.Error("the person's draft was overwritten")
	}
	if got := f.CodeOf("table-a"); got != newA {
		t.Errorf("live a = %q", got)
	}
}

// A deferred commit is refused while the live table builds, since that
// build's landing would release the hold; the publish waits for it and
// commits again, at most commitAttempts times.
func TestACommitRefusedWhileBuildingIsRetriedWithinTheDeadline(t *testing.T) {
	f, tree, _ := chainFolder(t, map[string]string{"a.sql": newA, "m.sql": newM}, chainTables()...)
	f.buildingAtCommit["table-m"] = 1
	line := pipelineApplyLine(t, tree, false)
	if line.Verdict != verdictApplied {
		t.Fatalf("apply says %s (%s): %s", line.Verdict, line.Reason, line.Detail)
	}
	if got := commitsOf(f); !slices.Equal(got, []string{"table-a?defer", "table-m?defer", "table-m?defer"}) {
		t.Fatalf("commits %v, want a's, m's refused while building, and m's again", got)
	}
	if got := f.CodeOf("table-m"); got != newM {
		t.Fatalf("live m = %q", got)
	}

	f, tree, _ = chainFolder(t, map[string]string{"a.sql": newA, "m.sql": newM}, chainTables()...)
	f.buildingAtCommit["table-m"] = 5
	line = pipelineApplyLine(t, tree, false)
	if m := unitOf(t, line, "m.sql"); line.Verdict != verdictRefused || !strings.Contains(m.OutcomeDetail, "was still building at each of 3 commits") {
		t.Fatalf("apply says %s: %s (m.sql %q); want m refused as still building", line.Verdict, line.Detail, m.OutcomeDetail)
	}
	if got := commitsOf(f); len(got) != 1+commitAttempts {
		t.Fatalf("commits %v, want a's and m's %d", got, commitAttempts)
	}
}

func TestARefusedReleaseIsRetriedAndReported(t *testing.T) {
	f, tree, _ := chainFolder(t, map[string]string{"a.sql": newA}, chainTables()...)
	f.refuseRelease["table-a"] = 1
	report := applyReport(t, tree)
	if line := applyFolderLine(t, report, "out"); line.Verdict != verdictApplied {
		t.Fatalf("apply says %s (%s): %s", line.Verdict, line.Reason, line.Detail)
	}
	if got := releasesOf(f); len(got) != 1 || len(report.Warnings) != 0 {
		t.Fatalf("releases %v, warnings %+v; want the release made on its second try", got, report.Warnings)
	}

	f, tree, _ = chainFolder(t, map[string]string{"a.sql": newA}, chainTables()...)
	f.refuseRelease["table-a"] = -1
	report = applyReport(t, tree)
	if len(report.Warnings) != 1 || report.Warnings[0].Reason != syncWarningReadersNotReleased || report.Warnings[0].Path != "out/a.sql" ||
		!strings.Contains(report.Warnings[0].Detail, "within about 15 minutes") {
		t.Fatalf("warnings %+v, want out/a.sql's readers named as not released", report.Warnings)
	}
	if line := applyFolderLine(t, report, "out"); line.Verdict != verdictApplied {
		t.Fatalf("apply says %s: %s; a live a is applied whatever its release", line.Verdict, line.Detail)
	}
}

func TestAnOlderServerStopsThePublishes(t *testing.T) {
	f, tree, _ := chainFolder(t, map[string]string{"a.sql": newA, "m.sql": newM}, chainTables()...)
	f.olderCommit = true
	report := applyReport(t, tree)
	line := applyFolderLine(t, report, "out")
	if line.Verdict != verdictRefused {
		t.Fatalf("apply says %s: %s", line.Verdict, line.Detail)
	}
	if got := commitsOf(f); !slices.Equal(got, []string{"table-a?defer"}) {
		t.Fatalf("commits %v, want a's alone", got)
	}
	if m := unitOf(t, line, "m.sql"); m.Outcome != unitOutcomeNotAttempted || !strings.HasPrefix(m.OutcomeDetail, "Update Ronja, then apply again: ") {
		t.Errorf("m.sql reports %s: %q", m.Outcome, m.OutcomeDetail)
	}
	if len(report.Warnings) != 1 || report.Warnings[0].Reason != syncWarningOlderServer || report.Warnings[0].Path != "out/a.sql" {
		t.Errorf("warnings %+v, want the older server named", report.Warnings)
	}
}

// A commit whose answer never came, though it landed holding its readers, is
// released in a call of its own after the others.
func TestACommitWhoseAnswerNeverCameIsReleased(t *testing.T) {
	f, tree, _ := chainFolder(t, map[string]string{"a.sql": newA, "m.sql": newM}, chainTables()...)
	landOnceThenTimeOut(t, "POST", "/api/v2/feature/model/table-draft-2/commit")
	captureStderr(t, func() { pipelineApplyLine(t, tree, false) })
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.held) != 0 {
		t.Fatalf("readers still held: %v (releases %v)", f.held, f.releases)
	}
	if len(f.releases) != 2 || !slices.Equal(f.releases[0], []string{"table-a"}) || !slices.Equal(f.releases[1], []string{"table-m"}) {
		t.Errorf("releases %v, want table-a, then table-m on its own", f.releases)
	}
}

// A refused release of a commit whose answer never came does not keep the
// readers of the answered commits held.
func TestARefusedReleaseOfAnUnansweredCommitReleasesTheRest(t *testing.T) {
	f, tree, _ := chainFolder(t, map[string]string{"a.sql": newA, "m.sql": newM}, chainTables()...)
	landOnceThenTimeOut(t, "POST", "/api/v2/feature/model/table-draft-1/commit")
	f.refuseRelease["table-a"] = -1
	captureStderr(t, func() { pipelineApplyLine(t, tree, false) })
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.held["table-m"] {
		t.Fatalf("m's readers are still held behind a's refused release (releases %v)", f.releases)
	}
}

// In a diamond (m reads a and n, n reads a, b reads m) with a and b changed,
// m and n are rebuilt, and the apply reports what the dry run planned.
func TestADiamondsRebuildOnlyDetailIsTheSameInDryRunAndApply(t *testing.T) {
	f, tree, _ := chainFolder(t, map[string]string{"a.sql": newA, "b.sql": newB},
		&api.Table{ID: "table-a", Name: "a", Code: "SELECT 1 AS id FROM raw"},
		&api.Table{ID: "table-n", Name: "n", Code: "SELECT * FROM {{ ref('table-a') }}", InputModels: []string{"table-a"}},
		&api.Table{ID: "table-m", Name: "m", Code: "SELECT * FROM {{ ref('table-a') }} JOIN {{ ref('table-n') }} USING (id)", InputModels: []string{"table-a", "table-n"}},
		&api.Table{ID: "table-b", Name: "b", Code: "SELECT * FROM {{ ref('table-m') }}", InputModels: []string{"table-m"}},
	)
	dry := pipelineApplyLine(t, tree, true)
	line := pipelineApplyLine(t, tree, false)
	if line.Verdict != verdictApplied {
		t.Fatalf("apply says %s (%s): %s", line.Verdict, line.Reason, line.Detail)
	}
	for path, want := range map[string]string{"m.sql": "rebuild only: reads out/a.sql, out/n.sql", "n.sql": "rebuild only: reads out/a.sql"} {
		if got := unitOf(t, dry, path).Detail; got != want {
			t.Errorf("the dry run plans %s as %q, want %q", path, got, want)
		}
		if got := unitOf(t, line, path).Detail; got != want {
			t.Errorf("the apply reports %s as %q, want %q", path, got, want)
		}
	}
	if got := commitsOf(f); !slices.Equal(got, []string{"table-a?defer", "table-n?defer", "table-m?defer", "table-b?defer"}) {
		t.Fatalf("commits %v, want a, n, m, b", got)
	}
}

func TestTheReleaseOrderPrintsEachTableInItsTurn(t *testing.T) {
	_, tree, _ := chainFolder(t, map[string]string{"a.sql": newA, "b.sql": newB}, chainTables()...)
	out, _, _ := runPipelineCLI(t, tree, "sync", "apply", "--stack", "prod", "--dry-run")
	for _, want := range []string{"      1  a.sql\n", "      2  m.sql  rebuild only, after 1\n", "      3  b.sql  after 2\n"} {
		if !strings.Contains(out, want) {
			t.Fatalf("the release order lacks %q:\n%s", want, out)
		}
	}
}

// A folder whose push is refused before it writes anything (runPipelinePush
// answers no result) publishes nothing, a draft staged before the run
// included.
func TestAFolderRefusedBeforeItsPushPublishesNothing(t *testing.T) {
	f, tree, root := clonedTables(t, chainTables()...)
	writeLocal(t, root, "m.sql", newM)
	if _, stderr, err := runPipelineCLI(t, root, "pipeline", "push", "--stack", "prod", "--json"); err != nil {
		t.Fatalf("push: %v\n%s", err, stderr)
	}
	writeLocal(t, root, "a.sql", "SELECT 1 AS id -- "+strings.Repeat("x", maxFileBytes)+"\n")
	line := pipelineApplyLine(t, tree, false)
	if line.Verdict != verdictRefused {
		t.Errorf("apply says %s (%s): %s, want refused", line.Verdict, line.Reason, line.Detail)
	}
	if got := commitsOf(f); len(got) != 0 {
		t.Fatalf("commits %v, want none", got)
	}

	t.Chdir(root)
	stack := flagStack
	flagStack = "prod"
	t.Cleanup(func() { flagStack = stack })
	resolved, err := resolveInstance()
	if err != nil {
		t.Fatal(err)
	}
	folder, err := openFolder(context.Background(), resolved, wfdir.PipelineKind)
	if err != nil {
		t.Fatal(err)
	}
	if push, err := runPipelinePush(context.Background(), folder, nil, pipelinePushOptions{}); push != nil || err == nil {
		t.Fatalf("the push answered %+v, %v; want no result and a refusal", push, err)
	}
}

// failFirstDraftRead fails the first read of table's draft, the run's
// comparison with live, and serves the rest.
func failFirstDraftRead(f *fakePipelineInstance, table string) {
	reads := 0
	f.beforeServe = func(r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/api/v2/feature/model/"+table+"/draft" {
			return
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		if reads++; reads == 1 {
			f.failDraftGet[table] = http.StatusInternalServerError
		} else {
			delete(f.failDraftGet, table)
		}
	}
}

// A table between two changed ones whose comparison with live failed before
// the run is not labelled rebuild only: the table after it is held back,
// naming the read that failed.
func TestATableWhoseCompareFailedHoldsBackItsReadersWhenInTheMiddle(t *testing.T) {
	f, tree, _ := chainFolder(t, map[string]string{"a.sql": newA, "b.sql": newB}, chainTables()...)
	failFirstDraftRead(f, "table-m")
	line := pipelineApplyLine(t, tree, false)
	if m := unitOf(t, line, "m.sql"); strings.HasPrefix(m.Detail, "rebuild only") {
		t.Errorf("m.sql is labelled %q", m.Detail)
	}
	const want = "waits on out/m.sql, which could not be compared with live: your draft of table-m could not be read ("
	if b := unitOf(t, line, "b.sql"); b.Outcome != unitOutcomeNotAttempted || !strings.HasPrefix(b.OutcomeDetail, want) {
		t.Fatalf("b.sql reports %s: %q, want not attempted: %s…", b.Outcome, b.OutcomeDetail, want)
	}
	if got := f.CodeOf("table-b"); got == newB {
		t.Fatal("b went live on an m that was never rebuilt")
	}
}

// Such a table that its own turn publishes holds nothing back.
func TestAnUncomparedTablePublishedInItsTurnHoldsNothingBack(t *testing.T) {
	f, tree, _ := chainFolder(t, map[string]string{"a.sql": newA, "m.sql": newM, "b.sql": newB}, chainTables()...)
	failFirstDraftRead(f, "table-m")
	line := pipelineApplyLine(t, tree, false)
	if b := unitOf(t, line, "b.sql"); b.Outcome != unitOutcomeApplied {
		t.Fatalf("b.sql reports %s: %q, want applied on m published before it", b.Outcome, b.OutcomeDetail)
	}
}

// The release order numbers each table by its place in the run, whatever
// order the folders print in.
func TestTheReleaseOrderNumbersTablesByTheRun(t *testing.T) {
	var out strings.Builder
	printApplyOrder(&out, "Release order", []syncApplyFolderReport{
		{Path: "a-silver", tables: []tableStep{{file: "m.sql", step: 2, after: []int{1}}}},
		{Path: "z-bronze", tables: []tableStep{{file: "a.sql", step: 1}}},
	}, nil)
	want := "\n  Release order\n    a-silver\n      2  m.sql  after 1\n    z-bronze\n      1  a.sql\n"
	if out.String() != want {
		t.Fatalf("the release order reads\n%s\nwant\n%s", out.String(), want)
	}
}

// releaseStub is a server whose release answers each status of refusals in
// turn, then releases.
type releaseStub struct {
	mu       sync.Mutex
	refusals []int
	sent     [][]string
}

func (s *releaseStub) client(t *testing.T) *api.Client {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		switch r.Method + " " + r.URL.Path {
		case "GET /api/v2/feature/model/t1":
			writeJSON(w, api.Table{ID: "t1", Status: api.TableStatusBuilding})
		case "POST /api/v2/feature/model/cascade":
			var in struct {
				TableIDs []string `json:"tableIds"`
			}
			decodeBody(t, r, &in)
			s.sent = append(s.sent, in.TableIDs)
			if len(s.sent) <= len(s.refusals) {
				http.Error(w, `{"error":"t1 is still building"}`, s.refusals[len(s.sent)-1])
				return
			}
			writeJSON(w, map[string][]string{"released": in.TableIDs, "notPending": {}})
		default:
			http.Error(w, `{"error":"not found"}`, http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)
	client := api.New(server.URL, "token")
	client.TableBuild.Interval, client.TableBuild.MaxInterval = 10*time.Millisecond, 10*time.Millisecond
	return client
}

// A release that waits for a build until its window nearly ends still sends
// its last release, in the part of the window the wait leaves it.
func TestAReleaseWaitingPastTheDeadlineStillSendsItsLastRelease(t *testing.T) {
	stub := &releaseStub{refusals: []int{http.StatusConflict, http.StatusConflict}}
	ctx, cancel := context.WithTimeout(context.Background(), releaseLastSend+300*time.Millisecond)
	defer cancel()
	if err := releaseHeld(ctx, stub.client(t), []string{"t1"}); err == nil {
		t.Fatal("released, want the refusal reported")
	}
	if len(stub.sent) != 2 {
		t.Fatalf("sent %d releases, want the first and the one after the wait", len(stub.sent))
	}
}

// A release after an interrupt or the deadline still gets its time, so the
// readers the commits held rebuild now rather than when Ronja releases them;
// a run with time left releases within it.
func TestAReleaseAfterTheRunEndedStillGetsItsTime(t *testing.T) {
	ended, cancel := context.WithCancel(context.Background())
	cancel()
	past, cancelPast := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancelPast()
	for name, run := range map[string]context.Context{"an interrupt": ended, "the deadline": past} {
		ctx, done := releaseWindow(run)
		deadline, ok := ctx.Deadline()
		if ctx.Err() != nil || !ok || time.Until(deadline) > releaseTimeout || time.Until(deadline) < releaseTimeout-time.Second {
			t.Errorf("a release after %s runs with err %v and %s left, want %s", name, ctx.Err(), time.Until(deadline), releaseTimeout)
		}
		done()
	}
	long, cancelLong := context.WithTimeout(context.Background(), time.Hour)
	defer cancelLong()
	ctx, done := releaseWindow(long)
	defer done()
	if deadline, _ := ctx.Deadline(); time.Until(deadline) < 59*time.Minute {
		t.Fatalf("a release with an hour left was cut to %s", time.Until(deadline).Round(time.Second))
	}
}

// More held tables than Ronja releases in one call are released in calls of
// at most api.MaxReleaseSet.
func TestTheReleaseNamesAtMostTheSetRonjaTakes(t *testing.T) {
	stub := &releaseStub{}
	client := stub.client(t)
	d := newTableDeploy()
	for i := range api.MaxReleaseSet + 1 {
		d.holds = append(d.holds, tableHold{client: client, id: fmt.Sprintf("t%d", i), address: "out/x.sql"})
	}
	if warnings := d.release(context.Background()); len(warnings) != 0 {
		t.Fatalf("warnings %+v", warnings)
	}
	if len(stub.sent) != 2 || len(stub.sent[0]) != api.MaxReleaseSet || len(stub.sent[1]) != 1 {
		t.Fatalf("sent %d releases, want %d tables then 1", len(stub.sent), api.MaxReleaseSet)
	}
}

// layersTree is three pipeline folders read in turn by address, each live from
// a first apply: bronze's a (beside bronzeToo), silver's m reading a (beside
// silverToo), gold's b reading m. Then a and b change.
func layersTree(t *testing.T, bronzeToo, silverToo map[string]string) (f *fakeImportInstance, dir string, rows devRowsSeen) {
	t.Helper()
	bronze := map[string]string{"a.sql": "SELECT id FROM {{ ref('raw') }}\n"}
	maps.Copy(bronze, bronzeToo)
	silver := map[string]string{"m.sql": "SELECT * FROM {{ ref('a') }}\n"}
	maps.Copy(silver, silverToo)
	f, dir = orderTree(t)
	adoptedFolder(t, f, dir, "pipelines/bronze", &wfdir.Manifest{Kind: wfdir.KindPipeline, Title: "Bronze",
		Dependencies: map[string]wfdir.Dependency{"raw": {Kind: markers.KindTable}}},
		map[string]string{"raw": "table-raw-orders"}, bronze)
	adoptedFolder(t, f, dir, "pipelines/silver", &wfdir.Manifest{Kind: wfdir.KindPipeline, Title: "Silver",
		Dependencies: map[string]wfdir.Dependency{"a": {Kind: markers.KindTable, From: "../bronze", Address: "a.sql"}}},
		nil, silver)
	adoptedFolder(t, f, dir, "pipelines/gold", &wfdir.Manifest{Kind: wfdir.KindPipeline, Title: "Gold",
		Dependencies: map[string]wfdir.Dependency{"m": {Kind: markers.KindTable, From: "../silver", Address: "m.sql"}}},
		nil, map[string]string{"b.sql": "SELECT * FROM {{ ref('m') }}\n"})
	if report, err := applyStack(t, dir, "dev", "--allow-create"); err != nil || report.Verdict != verdictApplied {
		t.Fatalf("first apply: %v\n%s", err, describeApply(report))
	}
	rows = devRows(f, devFeature)
	if rows.tables["a"] == nil || rows.tables["m"] == nil || rows.tables["b"] == nil {
		t.Fatalf("the first apply made %v", keysOf(rows.tables))
	}
	writeLocal(t, filepath.Join(dir, "pipelines/bronze"), "a.sql", "SELECT id, 2 AS added FROM {{ ref('raw') }}\n")
	writeLocal(t, filepath.Join(dir, "pipelines/gold"), "b.sql", "SELECT id, added FROM {{ ref('m') }}\n")
	dropLocalState(t, dir)
	return f, dir, rows
}

// A changed table in one folder, an unchanged one reading it in a second and
// a changed one reading that in a third: the middle table is rebuilt in its
// folder's turn, so the last builds on the first's new data through it.
func TestAMiddleTableInAnotherFolderIsRebuiltInItsTurn(t *testing.T) {
	f, dir, rows := layersTree(t, nil, nil)
	a, m, b := rows.tables["a"], rows.tables["m"], rows.tables["b"]
	const want = "rebuild only: reads pipelines/bronze/a.sql"

	dry, err := applyStack(t, dir, "dev", "--dry-run")
	if u := unitOf(t, folderLine(t, dry, "pipelines/silver"), "m.sql"); u.Action != string(applyActionUpdate) || u.Detail != want {
		t.Fatalf("the dry run plans m.sql as %s (%s), want update (%s); err %v", u.Action, u.Detail, want, err)
	}
	out, _, _ := runPipelineCLI(t, dir, "sync", "apply", "--stack", "dev", "--dry-run")
	if !strings.Contains(out, "m.sql  rebuild only, after 1\n") || !strings.Contains(out, "b.sql  after 2\n") {
		t.Fatalf("the release order does not put m after a and b after m:\n%s", out)
	}

	commitsBefore := len(commitsOf(f.pipe))
	mLiveAtB := false
	f.pipe.beforeServe = func(r *http.Request) {
		id, ok := strings.CutSuffix(strings.TrimPrefix(r.URL.Path, "/api/v2/feature/model/"), "/sync")
		if !ok {
			return
		}
		f.pipe.mu.Lock()
		defer f.pipe.mu.Unlock()
		if row := f.pipe.tables[id]; row != nil && row.ParentModelID == b.ID {
			mLiveAtB = f.pipe.held[m.ID]
		}
	}
	report, err := applyStack(t, dir, "dev")
	if err != nil || report.Verdict != verdictApplied {
		t.Fatalf("apply: %v\n%s", err, describeApply(report))
	}
	if u := unitOf(t, folderLine(t, report, "pipelines/silver"), "m.sql"); u.Detail != want || u.Outcome != unitOutcomeApplied {
		t.Errorf("the apply reports m.sql as %+v", u)
	}
	if got := commitsOf(f.pipe)[commitsBefore:]; !slices.Equal(got, []string{a.ID + "?defer", m.ID + "?defer", b.ID + "?defer"}) {
		t.Fatalf("commits %v, want a, m and b in order", got)
	}
	if got := builtOnOf(f.pipe, m.ID, a.ID); got != f.pipe.CodeOf(a.ID) || !strings.Contains(got, "added") {
		t.Fatalf("m was rebuilt on a = %q, want a's new SQL", got)
	}
	if !mLiveAtB {
		t.Fatal("b's draft built before m's rebuild went live")
	}
}

// A middle table whose folder is refused before it runs did not go live, so
// the table reading it in a later folder is held back, naming it.
func TestAReaderOfARefusedMiddleFolderIsHeldBack(t *testing.T) {
	f, dir, rows := layersTree(t, nil, map[string]string{"old.sql": "SELECT 1 AS id\n"})
	refuseRemoval(t, f, filepath.Join(dir, "pipelines/silver"), "old.sql")

	report, _ := applyStack(t, dir, "dev")
	if line := folderLine(t, report, "pipelines/silver"); line.Verdict == verdictApplied {
		t.Fatalf("silver applied though its removal was refused:\n%s", describeApply(report))
	}
	if got := f.pipe.CodeOf(rows.tables["a"].ID); !strings.Contains(got, "added") {
		t.Fatalf("live a = %q, want a live before silver's turn", got)
	}
	b := unitOf(t, folderLine(t, report, "pipelines/gold"), "b.sql")
	if b.Outcome != unitOutcomeNotAttempted || b.OutcomeDetail != "waits on pipelines/silver/m.sql, which failed" {
		t.Fatalf("b.sql reports %s: %q, want not attempted, waiting on pipelines/silver/m.sql", b.Outcome, b.OutcomeDetail)
	}
	if got := f.pipe.CodeOf(rows.tables["b"].ID); strings.Contains(got, "added") {
		t.Fatalf("live b = %q, built on an m that was never rebuilt", got)
	}
}

// A chain across three folders is released in one call.
func TestTablesAcrossFoldersAreReleasedTogether(t *testing.T) {
	f, dir, rows := layersTree(t, nil, nil)
	writeLocal(t, filepath.Join(dir, "pipelines/silver"), "m.sql", "SELECT id, added FROM {{ ref('a') }}\n")
	before := len(releasesOf(f.pipe))
	if report, err := applyStack(t, dir, "dev"); err != nil || report.Verdict != verdictApplied || len(report.Warnings) != 0 {
		t.Fatalf("apply: %v\n%s", err, describeApply(report))
	}
	want := []string{rows.tables["a"].ID, rows.tables["m"].ID, rows.tables["b"].ID}
	if got := releasesOf(f.pipe)[before:]; len(got) != 1 || !slices.Equal(got[0], want) {
		t.Fatalf("releases %v, want one naming %v", got, want)
	}
}

// The release runs once the pipeline folders are done, before a workflow
// folder after them is pushed.
func TestTheReleaseRunsBeforeTheOtherKinds(t *testing.T) {
	f, dir, _ := layersTree(t, nil, nil)
	adoptedFolder(t, f, dir, "workflows/export", &wfdir.Manifest{Kind: wfdir.KindWorkflow, Title: "Export", Entrypoint: "main.py"},
		nil, map[string]string{"main.py": "print(1)\n"})
	workflowsAtRelease := -1
	f.pipe.beforeServe = func(r *http.Request) {
		if r.URL.Path != "/api/v2/feature/model/cascade" {
			return
		}
		f.wf.mu.Lock()
		defer f.wf.mu.Unlock()
		workflowsAtRelease = len(workflowsIn(f, devFeature))
	}
	if report, err := applyStack(t, dir, "dev", "--allow-create"); err != nil || report.Verdict != verdictApplied {
		t.Fatalf("apply: %v\n%s", err, describeApply(report))
	}
	if workflowsAtRelease != 0 {
		t.Fatalf("the release ran with %d workflow(s) in the feature, want it before the workflow folder", workflowsAtRelease)
	}
}

// refuseRemoval removes file from the folder at root, declared removed, and
// has Ronja refuse that removal, so the folder is refused before its push.
func refuseRemoval(t *testing.T, f *fakeImportInstance, root, file string) {
	t.Helper()
	if err := os.Remove(filepath.Join(root, file)); err != nil {
		t.Fatal(err)
	}
	m := loadAnyManifest(t, root)
	m.Removed = []string{file}
	if err := wfdir.SaveManifest(root, m); err != nil {
		t.Fatal(err)
	}
	f.managed.mu.Lock()
	f.managed.failUnmanageOnce = http.StatusBadRequest
	f.managed.mu.Unlock()
}

// A changed table whose folder is refused before its push did not go live,
// so a changed table reading it in a later folder is held back, naming it.
func TestAReaderOfAChangedTableInARefusedFolderIsHeldBack(t *testing.T) {
	f, dir, rows := layersTree(t, map[string]string{"old.sql": "SELECT 1 AS id\n"}, nil)
	refuseRemoval(t, f, filepath.Join(dir, "pipelines/bronze"), "old.sql")
	writeLocal(t, filepath.Join(dir, "pipelines/silver"), "m.sql", "SELECT id, added FROM {{ ref('a') }}\n")

	report, _ := applyStack(t, dir, "dev")
	if line := folderLine(t, report, "pipelines/bronze"); line.Verdict == verdictApplied {
		t.Fatalf("bronze applied though its removal was refused:\n%s", describeApply(report))
	}
	m := unitOf(t, folderLine(t, report, "pipelines/silver"), "m.sql")
	if m.Outcome != unitOutcomeNotAttempted || m.OutcomeDetail != "waits on pipelines/bronze/a.sql, which failed" {
		t.Fatalf("m.sql reports %s: %q, want not attempted, waiting on pipelines/bronze/a.sql", m.Outcome, m.OutcomeDetail)
	}
	if got := f.pipe.CodeOf(rows.tables["m"].ID); strings.Contains(got, "added") {
		t.Fatalf("live m = %q, built on an a that never went live", got)
	}
}

// On a copy with no baseline, a table that reads a failed one and has nothing
// to send keeps its outcome; a rebuild-only table reading it owes a rebuild,
// and is not attempted.
func TestOnlyAReaderWithSomethingToSendIsHeldBack(t *testing.T) {
	f, tree, _ := chainFolder(t, map[string]string{"a.sql": newA, "b.sql": newB},
		append(chainTables(), &api.Table{ID: "table-u", Name: "u", Code: "SELECT * FROM {{ ref('table-a') }}", InputModels: []string{"table-a"}})...)
	f.syncOutcome["table-a"] = "build_failed"
	line := pipelineApplyLine(t, tree, false)
	if u := unitOf(t, line, "u.sql"); u.Outcome != unitOutcomeApplied {
		t.Errorf("u.sql reports %s: %q; live holds it, so nothing waited", u.Outcome, u.OutcomeDetail)
	}
	if m := unitOf(t, line, "m.sql"); m.Outcome != unitOutcomeNotAttempted || m.OutcomeDetail != "waits on out/a.sql, which failed" {
		t.Errorf("m.sql reports %s: %q, want not attempted, waiting on out/a.sql", m.Outcome, m.OutcomeDetail)
	}
	if slices.Contains(f.checkouts, "table-m") {
		t.Error("m was drafted though the table it reads failed")
	}
}

// chainWithMetric is chainFolder with a metric k on m, as a change list's copy,
// with edit written over it.
func chainWithMetric(t *testing.T, edit map[string]string) (f *fakePipelineInstance, tree string) {
	t.Helper()
	f = newFakePipelineInstance(t)
	signInPipeline(t, f)
	f.AddFeature("collection-1", "Sales pipeline", "private")
	for _, table := range chainTables() {
		f.AddTable(table)
	}
	f.AddMetric("metric-k", "k", metricOnM("revenue / 2"))
	tree = t.TempDir()
	if _, stderr, err := runPipelineCLI(t, tree, "pipeline", "clone", "collection-1", "out", "--stack", "prod", "--json"); err != nil {
		t.Fatalf("clone: %v\n%s", err, stderr)
	}
	root := filepath.Join(tree, "out")
	for path, code := range edit {
		writeLocal(t, root, path, code)
	}
	dropRonjaDir(t, root)
	return f, tree
}

func metricOnM(value string) string {
	return `{"value":"` + value + `","source":"table-m","base_measures":[{"name":"revenue","agg":"sum","column":"amount"}]}`
}

func TestAMetricOfAFailedTableIsNotPublished(t *testing.T) {
	f, tree := chainWithMetric(t, map[string]string{"m.sql": newM, "metrics/k.json": metricFileBody(metricOnM("revenue / 3"))})
	f.syncOutcome["table-m"] = "build_failed"
	line := pipelineApplyLine(t, tree, false)
	if k := unitOf(t, line, "metrics/k.json"); k.Outcome != unitOutcomeNotAttempted || k.OutcomeDetail != "waits on out/m.sql, which failed" {
		t.Errorf("metrics/k.json reports %s: %q, want not attempted, waiting on out/m.sql", k.Outcome, k.OutcomeDetail)
	}
	if got := f.RecipeOf("metric-k"); strings.Contains(got, "revenue / 3") {
		t.Errorf("the metric of a table that failed was published: %s", got)
	}
}

// Once an older Ronja answered a's commit, a was published and nothing after
// it: a metric of m, which was not attempted, says so.
func TestAfterAnOlderServerAMetricWaitsOnThePublishedTable(t *testing.T) {
	f, tree := chainWithMetric(t, map[string]string{"a.sql": newA, "m.sql": newM, "metrics/k.json": metricFileBody(metricOnM("revenue / 3"))})
	f.olderCommit = true
	line := pipelineApplyLine(t, tree, false)
	const want = "waits on out/a.sql, published by a Ronja older than this CLI, so nothing after it was published"
	if k := unitOf(t, line, "metrics/k.json"); k.Outcome != unitOutcomeNotAttempted || k.OutcomeDetail != want {
		t.Errorf("metrics/k.json reports %s: %q, want not attempted: %s", k.Outcome, k.OutcomeDetail, want)
	}
}

// A table read by raw id from another folder is outside the tree: nothing
// orders the folders by it, so they run in path order here on purpose, the
// failed table's first. Its reader in the later folder is still held back.
func TestAReaderInAnotherFolderOfAFailedTableIsHeldBack(t *testing.T) {
	f := newFakePipelineInstance(t)
	signInPipeline(t, f)
	f.AddFeature("collection-1", "Sales pipeline", "private")
	f.AddFeature("collection-2", "Reports", "private")
	f.AddTable(&api.Table{ID: "table-a", Name: "a", Code: "SELECT 1 AS id FROM raw"})
	f.AddTable(&api.Table{ID: "table-r", Name: "r", FeatureID: "collection-2", Code: "SELECT * FROM {{ ref('table-a') }}", InputModels: []string{"table-a"}})
	tree := t.TempDir()
	for feature, name := range map[string]string{"collection-1": "1-sales", "collection-2": "2-reports"} {
		if _, stderr, err := runPipelineCLI(t, tree, "pipeline", "clone", feature, name, "--stack", "prod", "--json"); err != nil {
			t.Fatalf("clone %s: %v\n%s", feature, err, stderr)
		}
	}
	writeLocal(t, filepath.Join(tree, "1-sales"), "a.sql", newA)
	reports := filepath.Join(tree, "2-reports")
	writeLocal(t, reports, "r.sql", strings.Replace(readFile(t, reports, "r.sql"), "SELECT *", "SELECT id, added", 1))
	dropRonjaDir(t, filepath.Join(tree, "1-sales"))
	dropRonjaDir(t, reports)
	f.syncOutcome["table-a"] = "build_failed"

	report := applyReport(t, tree)
	if got := strings.Join(report.Sequence, ","); got != "1-sales,2-reports" {
		t.Fatalf("sequence %s, want the failed table's folder first", got)
	}
	r := unitOf(t, applyFolderLine(t, report, "2-reports"), "r.sql")
	if r.Outcome != unitOutcomeNotAttempted || r.OutcomeDetail != "waits on 1-sales/a.sql, which failed" {
		t.Errorf("r.sql reports %s: %q, want not attempted, waiting on 1-sales/a.sql", r.Outcome, r.OutcomeDetail)
	}
	if slices.Contains(f.checkouts, "table-r") {
		t.Error("r was drafted though the table it reads failed")
	}
}

// A table held back by one held back says which table failed.
func TestAHeldBackTableNamesWhatItWaitsOn(t *testing.T) {
	f, tree, _ := chainFolder(t, map[string]string{"a.sql": newA, "m.sql": newM, "b.sql": newB}, chainTables()...)
	f.syncOutcome["table-a"] = "build_failed"
	line := pipelineApplyLine(t, tree, false)
	if m := unitOf(t, line, "m.sql"); m.OutcomeDetail != "waits on out/a.sql, which failed" {
		t.Errorf("m.sql reports %s: %q", m.Outcome, m.OutcomeDetail)
	}
	if b := unitOf(t, line, "b.sql"); b.Outcome != unitOutcomeNotAttempted || b.OutcomeDetail != "waits on out/m.sql, which waits on out/a.sql, which failed" {
		t.Errorf("b.sql reports %s: %q, want not attempted, naming m and a", b.Outcome, b.OutcomeDetail)
	}
}

// Past the deadline, every send of the release, across Spaces and their
// unanswered commits, ends with one window.
func TestTheReleaseSendsWithinOneWindowPastTheDeadline(t *testing.T) {
	var mu sync.Mutex
	var ends []time.Time
	record := roundTrip(func(r *http.Request) (*http.Response, error) {
		end, _ := r.Context().Deadline()
		mu.Lock()
		ends = append(ends, end)
		mu.Unlock()
		return http.DefaultTransport.RoundTrip(r)
	})
	d := newTableDeploy()
	for _, space := range []string{"space-1", "space-2"} {
		client := (&releaseStub{}).client(t)
		client.HTTP = &http.Client{Transport: record}
		server := spaceLatchKey{url: client.BaseURL, spaceID: space}
		d.holds = append(d.holds, tableHold{client: client, server: server, id: "t1", address: "out/a.sql"},
			tableHold{client: client, server: server, id: "t2", address: "out/m.sql", unanswered: true})
	}
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	if warnings := d.release(ctx); len(warnings) != 0 {
		t.Fatalf("warnings %+v", warnings)
	}
	if len(ends) != 4 {
		t.Fatalf("%d sends, want 4", len(ends))
	}
	for _, end := range ends {
		if !end.Equal(ends[0]) || end.After(time.Now().Add(releaseTimeout)) {
			t.Fatalf("the sends end at %v, want one window of at most %s", ends, releaseTimeout)
		}
	}
}

// A table this run created and published in its turn has its data live, so a
// reader's "no data" build does not send the person to publish it.
func TestTheNoDataHintLeavesOutATablePublishedInItsTurn(t *testing.T) {
	f, tree, root := chainFolder(t, map[string]string{"m.sql": "SELECT id FROM {{ ref('n') }}"}, chainTables()...)
	writeLocal(t, root, "n.sql", "SELECT id FROM {{ ref('a') }}")
	f.syncOutcome["table-m"] = "build_failed"
	f.syncMessage["table-m"] = "no data found"
	_, stderr, _ := runPipelineCLI(t, tree, "sync", "apply", "--stack", "prod", "--allow-create", "--json")
	if !strings.Contains(stderr, "m.sql — this can be transient") || strings.Contains(stderr, "no published data yet") {
		t.Fatalf("the hint under m.sql's failure is not the transient one:\n%s", stderr)
	}
}
