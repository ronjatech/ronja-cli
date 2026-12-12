package commands

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/ronjatech/ronja-cli/internal/api"
	"github.com/ronjatech/ronja-cli/internal/markers"
	"github.com/ronjatech/ronja-cli/internal/wfdir"
)

// Dependency order, two passes and in-run resolution (sync_apply_order.go), on
// hand-written ADOPTED trees deployed to an empty feature on the import
// fixture's one instance.

// orderTree is an empty repository (under git) on the import fixture's
// instance, with an empty `dev` feature.
func orderTree(t *testing.T) (*fakeImportInstance, string) {
	t.Helper()
	f := importFixture(t)
	f.pipe.privilegeLevel = adminPrivilegeLevel
	f.pipe.AddFeature(devFeature, "Sales dev", "organization")
	f.inv.features[devFeature] = "Sales dev"
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	return f, dir
}

// adoptedFolder writes an adopted folder of kind at rel with stack dev on the
// dev feature, its dependencies and binds, and files.
func adoptedFolder(t *testing.T, f *fakeImportInstance, dir, rel string, m *wfdir.Manifest, bind map[string]string, files map[string]string) string {
	t.Helper()
	root := filepath.Join(dir, filepath.FromSlash(rel))
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	m.ID = testFolderID(rel)
	m.FormatVersion = wfdir.ManifestFormatVersion
	m.Stacks = map[string]wfdir.Stack{"dev": {URL: f.URL(), TenantID: testTenantID, FeatureID: devFeature, Bind: bind}}
	if err := wfdir.SaveFolder(root, m, &wfdir.Lock{}); err != nil {
		t.Fatal(err)
	}
	for path, content := range files {
		writeLocal(t, root, path, content)
	}
	return root
}

func workflowsIn(f *fakeImportInstance, feature string) []*api.Workflow {
	var out []*api.Workflow
	for _, wf := range f.wf.workflows {
		if wf.FeatureID == feature {
			out = append(out, wf)
		}
	}
	return out
}

// cycleTree is two workflows that run each other by address — A→B→A.
func cycleTree(t *testing.T) (*fakeImportInstance, string) {
	f, dir := orderTree(t)
	for _, pair := range [][2]string{{"a", "b"}, {"b", "a"}} {
		adoptedFolder(t, f, dir, "workflows/"+pair[0], &wfdir.Manifest{Kind: wfdir.KindWorkflow, Title: "Flow " + pair[0], Entrypoint: "main.py",
			Dependencies: map[string]wfdir.Dependency{"next": {Kind: markers.KindWorkflow, From: "../" + pair[1]}}},
			nil, map[string]string{"main.py": "tools.runWorkflow({{ workflow('next') }})\n"})
	}
	return f, dir
}

// TestFreshStackWorkflowCycleNeedsNoOrder: a `{{ workflow }}` cycle stands up
// in one apply — pass one creates both rows, so each one's code names the
// other's new id — and a second apply writes nothing.
func TestFreshStackWorkflowCycleNeedsNoOrder(t *testing.T) {
	f, dir := cycleTree(t)
	report, err := applyStack(t, dir, "dev", "--allow-create")
	if err != nil || report.Verdict != verdictApplied {
		t.Fatalf("the cycle did not go up in one apply: %v\n%s", err, describeApply(report))
	}
	flows := workflowsIn(f, devFeature)
	if len(flows) != 2 {
		t.Fatalf("%d workflows in the dev feature, want 2", len(flows))
	}
	byTitle := map[string]*api.Workflow{}
	for _, wf := range flows {
		byTitle[wf.Title] = wf
	}
	a, b := byTitle["Flow a"], byTitle["Flow b"]
	if got := f.wf.FileContents(a.ID)["main.py"]; !strings.Contains(got, "{{ workflow('"+b.ID+"') }}") {
		t.Fatalf("a does not run b's new id %s:\n%s", b.ID, got)
	}
	if got := f.wf.FileContents(b.ID)["main.py"]; !strings.Contains(got, "{{ workflow('"+a.ID+"') }}") {
		t.Fatalf("b does not run a's new id %s:\n%s", a.ID, got)
	}
	if report.Summary.Created != 2 {
		t.Fatalf("created = %d, want 2", report.Summary.Created)
	}
	// Pass one made the rows, and each folder's unit still names its own.
	for _, line := range report.Folders {
		want := map[string]string{"workflows/a": a.ID, "workflows/b": b.ID}[line.Path]
		if len(line.Units) != 1 || line.Units[0].ID != want {
			t.Fatalf("%s: units %+v, want the create to name %s", line.Path, line.Units, want)
		}
	}
	f.resetRequests()
	if again, err := applyStack(t, dir, "dev", "--allow-create"); err != nil || again.Verdict != verdictApplied {
		t.Fatalf("second apply: %v\n%s", err, describeApply(again))
	}
	if writes := f.writes(); len(writes) != 0 {
		t.Fatalf("the second apply sent %v", writes)
	}
}

// TestPassOnePinsAnUnpinnedWorkflowsRuntime: pass one creates an adopted
// workflow without going through the folder's push, and still names the
// instance's runtime on the create, pins it in ronja.json and says so — as a
// `wf push` create does.
func TestPassOnePinsAnUnpinnedWorkflowsRuntime(t *testing.T) {
	f, dir := cycleTree(t)
	f.wf.defaults = &api.WorkflowDefaults{RuntimeVersion: wfdir.RuntimeMain, EntrypointStarter: "x\n"}
	report, err := applyStack(t, dir, "dev", "--allow-create")
	if err != nil || report.Verdict != verdictApplied {
		t.Fatalf("apply: %v\n%s", err, describeApply(report))
	}
	if len(f.wf.created) != 2 {
		t.Fatalf("created %+v, want both workflows", f.wf.created)
	}
	for _, c := range f.wf.created {
		if c.RuntimeVersion != wfdir.RuntimeMain {
			t.Errorf("create of %q sent runtime %d, want the instance's 4", c.Title, c.RuntimeVersion)
		}
	}
	for _, line := range report.Folders {
		root := filepath.Join(dir, filepath.FromSlash(line.Path))
		if m, err := wfdir.LoadManifest(root, wfdir.WorkflowKind); err != nil || m.Runtime != wfdir.RuntimeMain {
			t.Errorf("%s: manifest after the create %v (err %v), want runtime 4 pinned", line.Path, m, err)
		}
		if want := runtimePinnedNote(wfdir.RuntimeMain); !strings.Contains(strings.Join(line.Notes, "\n"), want) {
			t.Errorf("%s: notes %q do not say %q", line.Path, line.Notes, want)
		}
	}
}

// TestFreshStackCrashBetweenPassesThenRerun: pass one creates both workflows,
// and pass two fails on every file write — the run stops with the rows created
// and claimed but holding no code. A rerun from a checkout that lost every
// lock (CI) finds both rows through their claims and finishes them: no second
// copy of either.
func TestFreshStackCrashBetweenPassesThenRerun(t *testing.T) {
	f, dir := cycleTree(t)
	f.wf.failPut["main.py"] = 500
	if report, err := applyStack(t, dir, "dev", "--allow-create"); err == nil {
		t.Fatalf("an apply whose every file write failed went through:\n%s", describeApply(report))
	}
	if n := len(workflowsIn(f, devFeature)); n != 2 {
		t.Fatalf("pass one made %d workflows, want 2", n)
	}
	for _, rel := range []string{"workflows/a", "workflows/b"} {
		if err := os.Remove(wfdir.LockPath(filepath.Join(dir, rel))); err != nil {
			t.Fatal(err)
		}
	}
	dropLocalState(t, dir)
	delete(f.wf.failPut, "main.py")

	report, err := applyStack(t, dir, "dev", "--allow-create")
	if err != nil || report.Verdict != verdictApplied {
		t.Fatalf("the rerun: %v\n%s", err, describeApply(report))
	}
	if n := len(workflowsIn(f, devFeature)); n != 2 {
		t.Fatalf("the rerun left %d workflows in the dev feature, want the same 2", n)
	}
	if report.Summary.Created != 0 {
		t.Fatalf("the rerun created %d rows", report.Summary.Created)
	}
}

// pipelineTree: pipelines/a-report reads pipelines/b-base's table by address,
// so PATH order would build the report before the table it reads.
func pipelineTree(t *testing.T) (*fakeImportInstance, string) {
	f, dir := orderTree(t)
	adoptedFolder(t, f, dir, "pipelines/b-base", &wfdir.Manifest{Kind: wfdir.KindPipeline, Title: "Base",
		Dependencies: map[string]wfdir.Dependency{"raw": {Kind: markers.KindTable}}},
		map[string]string{"raw": "table-raw-orders"}, map[string]string{"base.sql": "SELECT * FROM {{ ref('raw') }}\n"})
	adoptedFolder(t, f, dir, "pipelines/a-report", &wfdir.Manifest{Kind: wfdir.KindPipeline, Title: "Report",
		Dependencies: map[string]wfdir.Dependency{"base": {Kind: markers.KindTable, From: "../b-base", Address: "base.sql"}}},
		nil, map[string]string{"report.sql": "SELECT * FROM {{ ref('base') }}\n"})
	return f, dir
}

// TestApplyBuildsPipelinesInTheOrderTheirTablesAreRead: a table read by address
// is a build edge — the base folder runs first, and the report's table reads
// the base table this run created.
func TestApplyBuildsPipelinesInTheOrderTheirTablesAreRead(t *testing.T) {
	f, dir := pipelineTree(t)
	report, err := applyStack(t, dir, "dev", "--allow-create")
	if err != nil || report.Verdict != verdictApplied {
		t.Fatalf("apply: %v\n%s", err, describeApply(report))
	}
	if got := strings.Join(report.Sequence, ","); got != "pipelines/b-base,pipelines/a-report" {
		t.Fatalf("sequence = %s, want the base first", got)
	}
	rows := devRows(f, devFeature)
	base, rep := rows.tables["base"], rows.tables["report"]
	if base == nil || rep == nil || !strings.Contains(rep.Code, "{{ ref('"+base.ID+"') }}") {
		t.Fatalf("the report does not read the base table this run made: %+v / %+v", base, rep)
	}
}

// TestApplyRefusesAPipelineReadCycle: two pipeline folders reading each
// other's tables have no build order, so both are refused cyclic_dependency
// and nothing is created.
func TestApplyRefusesAPipelineReadCycle(t *testing.T) {
	f, dir := pipelineTree(t)
	root := filepath.Join(dir, "pipelines/b-base")
	m := loadAnyManifest(t, root)
	m.Dependencies["report"] = wfdir.Dependency{Kind: markers.KindTable, From: "../a-report", Address: "report.sql"}
	if err := wfdir.SaveManifest(root, m); err != nil {
		t.Fatal(err)
	}
	writeLocal(t, root, "loop.sql", "SELECT * FROM {{ ref('report') }}\n")
	f.resetRequests()
	report, err := applyStack(t, dir, "dev", "--allow-create")
	if err == nil {
		t.Fatalf("a read cycle applied:\n%s", describeApply(report))
	}
	for _, line := range report.Folders {
		if line.Reason != syncReasonCyclicDependency || !strings.Contains(line.Detail, "pipelines/a-report, pipelines/b-base") {
			t.Fatalf("%s: %s / %s, want cyclic_dependency naming both", line.Path, line.Reason, line.Detail)
		}
	}
	if writes := f.writes(); len(writes) != 0 {
		t.Fatalf("a refused cycle sent %v", writes)
	}
}

// TestAddressResolvesInMemoryToARowThisRunMade: a row the run recorded answers
// an address with no claim read at all — the resolution needs no credential.
func TestAddressResolvesInMemoryToARowThisRunMade(t *testing.T) {
	f, dir := pipelineTree(t)
	_ = f
	report := filepath.Join(dir, "pipelines/a-report")
	m := loadAnyManifest(t, report)
	overlay := newAddressOverlay()
	overlay.record(devFeature, testFolderID("pipelines/b-base"), "base.sql", wfdir.ManagedTable, "table-made-this-run")
	ctx := withAddressOverlay(withAddressWalkRoot(t.Context(), dir), overlay)
	bind, errs, edges, pending := resolveAddressDeps(ctx, nil, nil, report, m, "dev")
	if bind["base"] != "table-made-this-run" || len(errs) != 0 || len(pending) != 0 {
		t.Fatalf("bind %v errs %v pending %v", bind, errs, pending)
	}
	if len(edges) != 1 || edges[0].ID != "table-made-this-run" {
		t.Fatalf("edges = %+v", edges)
	}
	// A kind the declaration does not hold is refused, as a claim's is.
	overlay.record(devFeature, testFolderID("pipelines/b-base"), "base.sql", wfdir.ManagedWorkflow, "workflow-x")
	if _, errs, _, _ := resolveAddressDeps(ctx, nil, nil, report, m, "dev"); errs["base"].Reason != syncReasonAddressUnresolved {
		t.Fatalf("a row of the wrong kind resolved: %v", errs)
	}
}

// TestApplyDefersAnAddressOnlyToARowTheRunDeploys: a folder reading by address
// a row nothing in this run deploys is refused before any write, under
// --allow-create too.
func TestApplyDefersAnAddressOnlyToARowTheRunDeploys(t *testing.T) {
	f, dir := pipelineTree(t)
	f.resetRequests()
	report, err := applyStack(t, filepath.Join(dir, "pipelines/a-report"), "dev", "--allow-create")
	if err == nil || report.Folders[0].Reason != syncReasonAddressUnresolved || !strings.Contains(report.Folders[0].Detail, "does not deploy") {
		t.Fatalf("err %v\n%s", err, describeApply(report))
	}
	if writes := f.writes(); len(writes) != 0 {
		t.Fatalf("sent %v", writes)
	}
}

// TestADependentOfAFailedFolderIsNotResolvedToItsRows: the base folder creates
// its table, with its claim, and the table's build fails, so it never goes
// live. The report deferred its address to that table: it is not attempted,
// naming the base folder, rather than built on a row that never went live.
func TestADependentOfAFailedFolderIsNotResolvedToItsRows(t *testing.T) {
	f, dir := pipelineTree(t)
	f.pipe.syncOutcomeByName["base"] = "build_failed"
	report, err := applyStack(t, dir, "dev", "--allow-create")
	if err == nil {
		t.Fatalf("a run whose base table failed to build applied:\n%s", describeApply(report))
	}
	byPath := map[string]syncApplyFolderReport{}
	for _, line := range report.Folders {
		byPath[line.Path] = line
	}
	if base := byPath["pipelines/b-base"]; base.Verdict == verdictApplied {
		t.Fatalf("the base folder applied:\n%s", describeApply(report))
	}
	rep := byPath["pipelines/a-report"]
	if rep.Verdict != verdictRefused || rep.Reason != syncReasonAddressUnresolved || !strings.Contains(rep.Detail, "pipelines/b-base") {
		t.Fatalf("the report: %s / %s / %s, want refused address_unresolved naming pipelines/b-base", rep.Verdict, rep.Reason, rep.Detail)
	}
	for _, u := range rep.Units {
		if u.Outcome != unitOutcomeNotAttempted {
			t.Fatalf("the report's %s reads %q, want not attempted", u.Path, u.Outcome)
		}
	}
	if row := devRows(f, devFeature).tables["report"]; row != nil {
		t.Fatalf("the report's table was created on a base that never went live: %+v", row)
	}
}

// TestADependentOfAHeldBackFolderIsHeldBackToo: a third folder reads the
// report's table by address. The base fails, so the report is not attempted,
// and the third folder, waiting on the report, is not attempted either,
// naming the report.
func TestADependentOfAHeldBackFolderIsHeldBackToo(t *testing.T) {
	f, dir := pipelineTree(t)
	adoptedFolder(t, f, dir, "pipelines/0-top", &wfdir.Manifest{Kind: wfdir.KindPipeline, Title: "Top",
		Dependencies: map[string]wfdir.Dependency{"report": {Kind: markers.KindTable, From: "../a-report", Address: "report.sql"}}},
		nil, map[string]string{"top.sql": "SELECT * FROM {{ ref('report') }}\n"})
	f.pipe.syncOutcomeByName["base"] = "build_failed"
	report, err := applyStack(t, dir, "dev", "--allow-create")
	if err == nil {
		t.Fatalf("a run whose base table failed to build applied:\n%s", describeApply(report))
	}
	if got := strings.Join(report.Sequence, ","); got != "pipelines/b-base,pipelines/a-report,pipelines/0-top" {
		t.Fatalf("sequence = %s, want base, report, top", got)
	}
	var top syncApplyFolderReport
	for _, line := range report.Folders {
		if line.Path == "pipelines/0-top" {
			top = line
		}
	}
	if top.Verdict != verdictRefused || top.Reason != syncReasonAddressUnresolved || !strings.Contains(top.Detail, "pipelines/a-report") {
		t.Fatalf("the top folder: %s / %s / %s, want refused address_unresolved naming pipelines/a-report", top.Verdict, top.Reason, top.Detail)
	}
	for _, u := range top.Units {
		if u.Outcome != unitOutcomeNotAttempted {
			t.Fatalf("the top folder's %s reads %q, want not attempted", u.Path, u.Outcome)
		}
	}
	if row := devRows(f, devFeature).tables["top"]; row != nil {
		t.Fatalf("the top table was created on a report that was never made: %+v", row)
	}
}

// TestASkippedRowOfAFailedFolderStillResolves: the base folder has applied
// before, so its local baseline marks keep.sql pushed; keep.sql's claim is
// gone, so the report's address to it defers to this run. base.sql changes and
// its build fails. The push skipped keep.sql, whose row is live, so the
// report resolves to it and deploys rather than being refused over the base.
func TestASkippedRowOfAFailedFolderStillResolves(t *testing.T) {
	skippedRowOfAFailedFolder(t, false)
}

// TestASkippedRowOfAFailedFolderStillResolvesWithNoLocalState is the same
// from a checkout with no .ronja/, as a deploy job's is: no baseline marks
// keep.sql pushed, and the push still finds its row up to date.
func TestASkippedRowOfAFailedFolderStillResolvesWithNoLocalState(t *testing.T) {
	skippedRowOfAFailedFolder(t, true)
}

func skippedRowOfAFailedFolder(t *testing.T, freshCheckout bool) {
	t.Helper()
	f, dir := orderTree(t)
	base := adoptedFolder(t, f, dir, "pipelines/b-base", &wfdir.Manifest{Kind: wfdir.KindPipeline, Title: "Base",
		Dependencies: map[string]wfdir.Dependency{"raw": {Kind: markers.KindTable}}},
		map[string]string{"raw": "table-raw-orders"}, map[string]string{
			"base.sql": "SELECT * FROM {{ ref('raw') }}\n",
			"keep.sql": "SELECT * FROM {{ ref('raw') }}\n",
		})
	adoptedFolder(t, f, dir, "pipelines/a-report", &wfdir.Manifest{Kind: wfdir.KindPipeline, Title: "Report",
		Dependencies: map[string]wfdir.Dependency{"keep": {Kind: markers.KindTable, From: "../b-base", Address: "keep.sql"}}},
		nil, map[string]string{"report.sql": "SELECT * FROM {{ ref('keep') }}\n"})
	if report, err := applyStack(t, dir, "dev", "--allow-create"); err != nil || report.Verdict != verdictApplied {
		t.Fatalf("first apply: %v\n%s", err, describeApply(report))
	}
	rows := devRows(f, devFeature)
	keep, baseRow := rows.tables["keep"], rows.tables["base"]
	if keep == nil || baseRow == nil {
		t.Fatalf("the first apply made no keep or base table: %v", keysOf(rows.tables))
	}
	f.managed.mu.Lock()
	dropped := false
	for id, c := range f.managed.claims {
		if c.FolderID == testFolderID("pipelines/b-base") && c.Address == "keep.sql" {
			delete(f.managed.claims, id)
			dropped = true
		}
	}
	f.managed.mu.Unlock()
	if !dropped {
		t.Fatal("no claim for keep.sql to drop")
	}
	writeLocal(t, base, "base.sql", "SELECT id FROM {{ ref('raw') }}\n")
	f.pipe.syncOutcome[baseRow.ID] = "build_failed"
	if freshCheckout {
		dropLocalState(t, dir)
	}

	report, err := applyStack(t, dir, "dev", "--allow-create")
	if err == nil {
		t.Fatalf("a run whose base table failed to build applied:\n%s", describeApply(report))
	}
	byPath := map[string]syncApplyFolderReport{}
	for _, line := range report.Folders {
		byPath[line.Path] = line
	}
	if line := byPath["pipelines/b-base"]; line.Verdict == verdictApplied {
		t.Fatalf("the base folder applied:\n%s", describeApply(report))
	} else {
		for _, u := range line.Units {
			if u.Path == "keep.sql" && u.Outcome != unitOutcomeApplied {
				t.Fatalf("the skipped keep.sql reads %q, want applied:\n%s", u.Outcome, describeApply(report))
			}
		}
	}
	if rep := byPath["pipelines/a-report"]; rep.Verdict != verdictApplied {
		t.Fatalf("the report: %s / %s / %s, want applied on the live keep table", rep.Verdict, rep.Reason, rep.Detail)
	}
	if row := devRows(f, devFeature).tables["report"]; row == nil || !strings.Contains(row.Code, keep.ID) {
		t.Fatalf("the report table does not read the live keep table %s: %+v", keep.ID, row)
	}
}

// testFolderID is a stable folder id (a UUID's shape) for a folder path.
func testFolderID(rel string) string {
	h := hex.EncodeToString(func() []byte { s := sha256.Sum256([]byte(rel)); return s[:] }())
	return h[0:8] + "-" + h[8:12] + "-4" + h[13:16] + "-8" + h[17:20] + "-" + h[20:32]
}

// TestAnUnboundOutputReadByRefResolvesToTheRunsOutput: an `output` this stack
// does not bind, read with `{{ ref() }}`, goes out as the table the workflow's
// runs made under that name — so the server stores the id it would have
// resolved the name to anyway, and the folder reads it back as the name: no
// permanent drift once the output exists.
func TestAnUnboundOutputReadByRefResolvesToTheRunsOutput(t *testing.T) {
	f := importFixture(t)
	dir, _ := runImport(t, f)
	if err := os.Mkdir(filepath.Join(dir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	// table-daily is the workflow's own output, as its runs made it.
	f.pipe.outputOf["table-daily"] = [2]string{"workflow-report", "orders_daily"}
	root := filepath.Join(dir, "workflows/sales-report")
	m := loadAnyManifest(t, root)
	delete(m.Stacks["main"].Bind, "orders_daily")
	if err := wfdir.SaveManifest(root, m); err != nil {
		t.Fatal(err)
	}
	writeLocal(t, root, "main.py", readFile(t, filepath.Join(root, "main.py"))+
		"prev = tools.query(\"SELECT * FROM {{ ref('orders_daily') }}\")\n")
	if out, err := runCLI(t, root, "wf", "push"); err != nil {
		t.Fatalf("push: %v\n%s", err, out)
	}
	sent := f.wf.FileContents(f.wf.draftOf["workflow-report"])["main.py"]
	if !strings.Contains(sent, "{{ ref('table-daily') }}") || strings.Contains(sent, "{{ ref('orders_daily') }}") {
		t.Fatalf("the read of the unbound output did not go out as the output's id:\n%s", sent)
	}
	status, err := runCLI(t, root, "wf", "status", "--json")
	var st struct {
		Local  struct{ Modified []string } `json:"local"`
		Remote struct {
			Drift struct{ Modified []string } `json:"drift"`
		} `json:"remote"`
	}
	if jerr := json.Unmarshal([]byte(status), &st); err != nil || jerr != nil || len(st.Local.Modified) != 0 || len(st.Remote.Drift.Modified) != 0 {
		t.Fatalf("the folder reads as drifted after the push: %v %v\n%s", err, jerr, status)
	}
}

// TestAnUnboundOutputReadByRefResolvesWithNoLock is the same promise for a
// checkout with no ronja.lock.json — a CI runner, or a stack a CI run stood up
// — where only the server's claims name the workflow: the output still goes
// out as its id, by a single-folder push and by `sync apply`, and the folder
// does not read as drifted afterwards.
func TestAnUnboundOutputReadByRefResolvesWithNoLock(t *testing.T) {
	f := importFixture(t)
	dir, _ := runImport(t, f)
	if err := os.Mkdir(filepath.Join(dir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	f.pipe.outputOf["table-daily"] = [2]string{"workflow-report", "orders_daily"}
	root := filepath.Join(dir, "workflows/sales-report")
	m := loadAnyManifest(t, root)
	delete(m.Stacks["main"].Bind, "orders_daily")
	if err := wfdir.SaveManifest(root, m); err != nil {
		t.Fatal(err)
	}
	writeLocal(t, root, "main.py", readFile(t, filepath.Join(root, "main.py"))+
		"prev = tools.query(\"SELECT * FROM {{ ref('orders_daily') }}\")\n")
	dropLock := func() {
		t.Helper()
		if err := os.Remove(filepath.Join(root, wfdir.LockName)); err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		if err := os.RemoveAll(filepath.Join(root, ".ronja")); err != nil {
			t.Fatal(err)
		}
	}
	dropLock()
	if out, err := runCLI(t, root, "wf", "push"); err != nil {
		t.Fatalf("push: %v\n%s", err, out)
	}
	sent := f.wf.FileContents(f.wf.draftOf["workflow-report"])["main.py"]
	if !strings.Contains(sent, "{{ ref('table-daily') }}") || strings.Contains(sent, "{{ ref('orders_daily') }}") {
		t.Fatalf("with no lock, the read of the unbound output did not go out as the output's id:\n%s", sent)
	}
	if out, err := runCLI(t, root, "wf", "discard", "--yes"); err != nil {
		t.Fatalf("discard: %v\n%s", err, out)
	}

	dropLock()
	if report, err := applyStack(t, dir, "main"); err != nil {
		t.Fatalf("apply with no lock: %v\n%s", err, describeApply(report))
	}
	live := f.wf.FileContents("workflow-report")["main.py"]
	if !strings.Contains(live, "{{ ref('table-daily') }}") {
		t.Fatalf("with no lock, apply published the output's name rather than its id:\n%s", live)
	}
	dropLock()
	f.resetRequests()
	if report, err := applyStack(t, dir, "main"); err != nil {
		t.Fatalf("second apply with no lock: %v\n%s", err, describeApply(report))
	}
	if writes := workflowWrites(f); len(writes) != 0 {
		t.Fatalf("the second lockless apply of an unchanged tree sent %v — the folder reads as drifted", writes)
	}
}

// TestAnUnboundOutputWhoseLookupFailsIsRefused: when listing the feature's
// tables fails, the unbound output the code reads by ref is NOT sent as its
// name — the server would store an id, and the folder would read as drifted
// from then on — but refused lookup_failed before anything is written, by a
// single-folder push and by `sync apply`.
func TestAnUnboundOutputWhoseLookupFailsIsRefused(t *testing.T) {
	f := importFixture(t)
	dir, _ := runImport(t, f)
	if err := os.Mkdir(filepath.Join(dir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	f.pipe.outputOf["table-daily"] = [2]string{"workflow-report", "orders_daily"}
	root := filepath.Join(dir, "workflows/sales-report")
	m := loadAnyManifest(t, root)
	delete(m.Stacks["main"].Bind, "orders_daily")
	if err := wfdir.SaveManifest(root, m); err != nil {
		t.Fatal(err)
	}
	writeLocal(t, root, "main.py", readFile(t, filepath.Join(root, "main.py"))+
		"prev = tools.query(\"SELECT * FROM {{ ref('orders_daily') }}\")\n")
	f.fail["GET /api/v2/feature/model"] = 500
	f.resetRequests()
	out, err := runCLI(t, root, "wf", "push")
	if err == nil || !strings.Contains(err.Error(), `output "orders_daily" is read with {{ ref() }}`) || !strings.Contains(err.Error(), "nothing was written") {
		t.Fatalf("a failed output lookup did not refuse the push: %v\n%s", err, out)
	}
	if writes := workflowWrites(f); len(writes) != 0 {
		t.Fatalf("the refused push sent %v", writes)
	}
	report, err := applyStack(t, dir, "main")
	if err == nil {
		t.Fatalf("apply deployed it:\n%s", describeApply(report))
	}
	for _, line := range report.Folders {
		if line.Path == "workflows/sales-report" && line.Reason != syncReasonLookupFailed {
			t.Fatalf("apply: %s / %s — %s", line.Verdict, line.Reason, line.Detail)
		}
	}
	if writes := workflowWrites(f); len(writes) != 0 {
		t.Fatalf("apply sent %v", writes)
	}
}

const devFeature = "collection-dev"

// applyStack runs `sync apply --stack <stack> --allow-create --json` and
// decodes the report.
func applyStack(t *testing.T, dir, stack string, extra ...string) (syncApplyReport, error) {
	t.Helper()
	out, err := runCLI(t, dir, append([]string{"sync", "apply", "--stack", stack, "--json"}, extra...)...)
	var report syncApplyReport
	if jerr := json.Unmarshal([]byte(out), &report); jerr != nil {
		t.Fatalf("decode the apply report: %v (err %v)\n%s", jerr, err, out)
	}
	return report, err
}

func describeApply(r syncApplyReport) string {
	b, _ := json.MarshalIndent(r, "", "  ")
	return string(b)
}

// devRows collects what the run made in the dev feature.
type devRowsSeen struct {
	tables      map[string]*api.Table // by name
	workflows   []*api.Workflow
	apps        []*api.DataApp
	automations map[string]*api.Automation // by name
}

func devRows(f *fakeImportInstance, feature string) devRowsSeen {
	out := devRowsSeen{tables: map[string]*api.Table{}, automations: map[string]*api.Automation{}}
	for _, row := range f.pipe.tables {
		if row.FeatureID == feature && row.ParentModelID == "" {
			out.tables[row.Name] = row
		}
	}
	for _, wf := range f.wf.workflows {
		if wf.FeatureID == feature {
			out.workflows = append(out.workflows, wf)
		}
	}
	for _, app := range f.app.apps {
		if app.FeatureID == feature {
			out.apps = append(out.apps, app)
		}
	}
	for _, a := range f.auto.rows {
		if a.FeatureID == feature {
			out.automations[a.Name] = a
		}
	}
	return out
}

func keysOf[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// dropLocalState removes every folder's .ronja/ — what a fresh checkout of the
// repository holds.
func dropLocalState(t *testing.T, dir string) {
	t.Helper()
	var states []string
	_ = filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err == nil && d.IsDir() && d.Name() == wfdir.StateDirName {
			states = append(states, path)
			return filepath.SkipDir
		}
		return err
	})
	for _, s := range states {
		if err := os.RemoveAll(s); err != nil {
			t.Fatal(err)
		}
	}
}

// TestPassOneCreatesNothingAFolderWouldBeRefusedFor: pass one creates a
// workflow early only when another workflow names it, and only when what it
// waits on exists by then. Here `a` reads the base pipeline's table and runs
// `b`, `b` runs `a`; the base pipeline's create fails, so `a` — waiting on a
// table that is not there — is not created in pass one, its own push refuses
// it before any write, and `b`, whose run target never appeared, is refused
// too, as is the chain x → y → b. No empty, claimed row is left behind.
func TestPassOneCreatesNothingAFolderWouldBeRefusedFor(t *testing.T) {
	f, dir := pipelineTree(t)
	adoptedFolder(t, f, dir, "workflows/a", &wfdir.Manifest{Kind: wfdir.KindWorkflow, Title: "Flow a", Entrypoint: "main.py",
		Dependencies: map[string]wfdir.Dependency{
			"next": {Kind: markers.KindWorkflow, From: "../b"},
			"base": {Kind: markers.KindTable, From: "../../pipelines/b-base", Address: "base.sql"},
		}},
		nil, map[string]string{"main.py": "tools.query(\"SELECT * FROM {{ ref('base') }}\")\ntools.runWorkflow({{ workflow('next') }})\n"})
	adoptedFolder(t, f, dir, "workflows/b", &wfdir.Manifest{Kind: wfdir.KindWorkflow, Title: "Flow b", Entrypoint: "main.py",
		Dependencies: map[string]wfdir.Dependency{"next": {Kind: markers.KindWorkflow, From: "../a"}}},
		nil, map[string]string{"main.py": "tools.runWorkflow({{ workflow('next') }})\n"})
	// And a chain onto b: x runs y, y runs b — neither may be made early for
	// a b that is itself waiting on a.
	for _, pair := range [][2]string{{"x", "y"}, {"y", "b"}} {
		adoptedFolder(t, f, dir, "workflows/"+pair[0], &wfdir.Manifest{Kind: wfdir.KindWorkflow, Title: "Flow " + pair[0], Entrypoint: "main.py",
			Dependencies: map[string]wfdir.Dependency{"next": {Kind: markers.KindWorkflow, From: "../" + pair[1]}}},
			nil, map[string]string{"main.py": "tools.runWorkflow({{ workflow('next') }})\n"})
	}
	f.pipe.failCreate = 500
	report, err := applyStack(t, dir, "dev", "--allow-create")
	if err == nil {
		t.Fatalf("applied with a failed pipeline:\n%s", describeApply(report))
	}
	if wfs := workflowsIn(f, devFeature); len(wfs) != 0 {
		t.Fatalf("pass one left %d workflow(s) behind for folders that were then refused:\n%s", len(wfs), describeApply(report))
	}
	for _, line := range report.Folders {
		if strings.HasPrefix(line.Path, "workflows/") && line.Verdict == verdictApplied {
			t.Fatalf("%s applied", line.Path)
		}
	}
}

// TestAHeldBackWorkflowSaysItsRowWasCreated: a and b run each other, so pass
// one creates both rows. a's code then fails to land, and b, waiting on a, is
// held back with its empty row standing: its refusal says so, and names a.
func TestAHeldBackWorkflowSaysItsRowWasCreated(t *testing.T) {
	f, dir := cycleTree(t)
	writeLocal(t, filepath.Join(dir, "workflows/a"), "extra.py", "x = 1\n")
	f.wf.failPut["extra.py"] = 500
	report, err := applyStack(t, dir, "dev", "--allow-create")
	if err == nil {
		t.Fatalf("applied with a's code refused:\n%s", describeApply(report))
	}
	if wfs := workflowsIn(f, devFeature); len(wfs) != 2 {
		t.Fatalf("pass one made %d workflow row(s), want both:\n%s", len(wfs), describeApply(report))
	}
	for _, line := range report.Folders {
		if line.Path != "workflows/b" {
			continue
		}
		if line.Verdict != verdictRefused || line.Reason != syncReasonAddressUnresolved ||
			!strings.Contains(line.Detail, "its row was created before any code was written; the next apply writes its code whether or not workflows/a goes live") {
			t.Fatalf("b: %s / %s — %s", line.Verdict, line.Reason, line.Detail)
		}
		return
	}
	t.Fatalf("no line for workflows/b:\n%s", describeApply(report))
}

// unansweredPassOneTree is two workflows, dependent naming upstream by
// address, so pass one creates upstream's row, and that create commits with
// its claim while its answer times out.
func unansweredPassOneTree(t *testing.T, dependent, upstream string) (*fakeImportInstance, string) {
	t.Helper()
	f, dir := orderTree(t)
	adoptedFolder(t, f, dir, "workflows/"+dependent, &wfdir.Manifest{Kind: wfdir.KindWorkflow, Title: "Flow " + dependent, Entrypoint: "main.py",
		Dependencies: map[string]wfdir.Dependency{"next": {Kind: markers.KindWorkflow, From: "../" + upstream}}},
		nil, map[string]string{"main.py": "tools.runWorkflow({{ workflow('next') }})\n"})
	adoptedFolder(t, f, dir, "workflows/"+upstream, &wfdir.Manifest{Kind: wfdir.KindWorkflow, Title: "Flow " + upstream, Entrypoint: "main.py"},
		nil, map[string]string{"main.py": "print('" + upstream + "')\n"})
	landOnceThenTimeOut(t, "POST", "/api/v2/workflow")
	return f, dir
}

// assertHeldBackOnUnansweredCreate: the upstream's row and claim exist, but
// its create was never answered, so the dependent is refused naming it rather
// than built on a row that holds no code.
func assertHeldBackOnUnansweredCreate(t *testing.T, f *fakeImportInstance, dir, dependent, upstream string) {
	t.Helper()
	report, err := applyStack(t, dir, "dev", "--allow-create")
	if err == nil {
		t.Fatalf("applied with an unanswered create:\n%s", describeApply(report))
	}
	if wfs := workflowsIn(f, devFeature); len(wfs) != 1 || wfs[0].Title != "Flow "+upstream {
		t.Fatalf("want only %s's row, committed by the unanswered create; have %d:\n%s", upstream, len(wfs), describeApply(report))
	}
	if up := applyFolderLine(t, &report, "workflows/"+upstream); up.Verdict != verdictUnknown || up.Reason != syncReasonUnanswered {
		t.Fatalf("%s: %s / %s — %s", upstream, up.Verdict, up.Reason, up.Detail)
	}
	dep := applyFolderLine(t, &report, "workflows/"+dependent)
	if dep.Verdict != verdictRefused || dep.Reason != syncReasonAddressUnresolved || !strings.Contains(dep.Detail, "workflows/"+upstream+"'s row") {
		t.Fatalf("%s: %s / %s — %s, want refused address_unresolved naming workflows/%s", dependent, dep.Verdict, dep.Reason, dep.Detail, upstream)
	}
}

// TestAWorkflowWhosePassOneCreateWasNotAnsweredHoldsBackItsDependents: a
// runs b by address and sorts before it, so a runs in pass two before b does.
func TestAWorkflowWhosePassOneCreateWasNotAnsweredHoldsBackItsDependents(t *testing.T) {
	f, dir := unansweredPassOneTree(t, "a", "b")
	assertHeldBackOnUnansweredCreate(t, f, dir, "a", "b")
}

// TestAWorkflowWhosePassOneCreateWasNotAnsweredHoldsBackALaterDependent: the
// same, with the dependent sorting after the workflow it runs.
func TestAWorkflowWhosePassOneCreateWasNotAnsweredHoldsBackALaterDependent(t *testing.T) {
	f, dir := unansweredPassOneTree(t, "b", "a")
	assertHeldBackOnUnansweredCreate(t, f, dir, "b", "a")
}

// TestPlanGateRefusesAWorkflowPassOneWouldCreate: `b` is named by `a` by
// address, so pass one would create b's row before any code is written — and
// b's code writes a Finance table. planWriteGate refuses b at plan time, so a,
// waiting on b, is refused too, and no row is created in the dev feature.
// Without the plan-time gate pass one creates b's empty, claimed row, and only
// b's own push refuses it — the row stays behind.
func TestPlanGateRefusesAWorkflowPassOneWouldCreate(t *testing.T) {
	f, dir := orderTree(t)
	adoptedFolder(t, f, dir, "workflows/a", &wfdir.Manifest{Kind: wfdir.KindWorkflow, Title: "Flow a", Entrypoint: "main.py",
		Dependencies: map[string]wfdir.Dependency{"next": {Kind: markers.KindWorkflow, From: "../b"}}},
		nil, map[string]string{"main.py": "tools.runWorkflow({{ workflow('next') }})\n"})
	adoptedFolder(t, f, dir, "workflows/b", &wfdir.Manifest{Kind: wfdir.KindWorkflow, Title: "Flow b", Entrypoint: "main.py"},
		nil, map[string]string{"main.py": "df = tools.query(\"SELECT 1\")\ntools.appendToTable(df, \"table-ledger\")\n"})
	report, err := applyStack(t, dir, "dev", "--allow-create")
	if err == nil {
		t.Fatalf("applied a workflow writing Finance:\n%s", describeApply(report))
	}
	if wfs := workflowsIn(f, devFeature); len(wfs) != 0 {
		t.Fatalf("%d workflow row(s) left in dev for folders that were refused:\n%s", len(wfs), describeApply(report))
	}
	for _, line := range report.Folders {
		switch line.Path {
		case "workflows/b":
			if line.Verdict != verdictRefused || line.Reason != syncReasonWritesOutsideTarget || !strings.Contains(line.Detail, "table-ledger") {
				t.Fatalf("b: %s / %s — %s", line.Verdict, line.Reason, line.Detail)
			}
		case "workflows/a":
			if line.Verdict != verdictRefused || line.Reason != syncReasonAddressUnresolved {
				t.Fatalf("a: %s / %s — %s", line.Verdict, line.Reason, line.Detail)
			}
		}
	}
}
