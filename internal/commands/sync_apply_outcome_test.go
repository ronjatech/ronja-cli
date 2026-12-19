package commands

import (
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ronjatech/ronja-cli/internal/api"
	"github.com/ronjatech/ronja-cli/internal/wfdir"
)

func unitByPath(t *testing.T, line syncApplyFolderReport, path string) syncApplyUnitReport {
	t.Helper()
	for _, u := range line.Units {
		if u.Path == path {
			return u
		}
	}
	t.Fatalf("no unit %q in %+v", path, line.Units)
	return syncApplyUnitReport{}
}

// A folder whose automation loop created one file, was refused another and
// created a third reports each unit's own outcome under its refused verdict.
func TestSyncApplyReportsAPartlyAppliedAutomationFolder(t *testing.T) {
	f := newFakeAutomationInstance(t)
	signInAutomation(t, f)
	f.failCreateNamed = map[string]int{"b_nightly": http.StatusBadRequest}
	tree := t.TempDir()
	root := filepath.Join(tree, "orders")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	manifest, lock := automationStack(f, "collection-1", nil, nil)
	writeAutomationFolder(t, root, manifest, lock, map[string]string{
		"a_hook.json":    `{"triggerKind": "webhook", "prompt": "Handle the delivery."}`,
		"b_nightly.json": `{"cronExpr": "0 2 * * *", "prompt": "Run the nightly."}`,
		"c_daily.json":   `{"cronExpr": "0 6 * * *", "prompt": "Run the daily."}`,
	})

	out, err := runCLI(t, tree, "sync", "apply", "--stack", "prod", "--allow-create", "--json")
	if code := exitCodeOf(err); code != syncExitDrifted {
		t.Fatalf("exit = %d (%v), want %d\n%s", code, err, syncExitDrifted, out)
	}
	line := applyFolderLine(t, applyReportOf(t, out), "orders")
	if line.Verdict != verdictRefused {
		t.Fatalf("verdict = %s, want refused\n%s", line.Verdict, out)
	}
	for path, want := range map[string]string{
		"a_hook.json": unitOutcomeApplied, "b_nightly.json": unitOutcomeRefused, "c_daily.json": unitOutcomeApplied,
	} {
		if got := unitByPath(t, line, path); got.Outcome != want {
			t.Errorf("%s: outcome %q (%s), want %q", path, got.Outcome, got.OutcomeDetail, want)
		}
	}
	if got := unitByPath(t, line, "b_nightly.json").OutcomeDetail; got == "" {
		t.Error("the refused unit says nothing about why")
	}
}

// Each automation a real apply created is named on its unit; the refused
// create names none.
func TestSyncApplyNamesEachAutomationItCreated(t *testing.T) {
	f := newFakeAutomationInstance(t)
	signInAutomation(t, f)
	f.failCreateNamed = map[string]int{"b_nightly": http.StatusBadRequest}
	tree := t.TempDir()
	root := filepath.Join(tree, "orders")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	manifest, lock := automationStack(f, "collection-1", nil, nil)
	writeAutomationFolder(t, root, manifest, lock, map[string]string{
		"a_hook.json":    `{"triggerKind": "webhook", "prompt": "Handle the delivery."}`,
		"b_nightly.json": `{"cronExpr": "0 2 * * *", "prompt": "Run the nightly."}`,
	})

	out, _ := runCLI(t, tree, "sync", "apply", "--stack", "prod", "--allow-create", "--json")
	line := applyFolderLine(t, applyReportOf(t, out), "orders")
	f.mu.Lock()
	var hookID string
	for id, row := range f.rows {
		if row.Name == "a_hook" {
			hookID = id
		}
	}
	f.mu.Unlock()
	if hookID == "" {
		t.Fatalf("a_hook was not created\n%s", out)
	}
	if got := unitByPath(t, line, "a_hook.json"); got.Outcome != unitOutcomeApplied || got.ID != hookID {
		t.Errorf("a_hook.json: outcome %q, id %q, want applied with %s", got.Outcome, got.ID, hookID)
	}
	if got := unitByPath(t, line, "b_nightly.json"); got.Outcome != unitOutcomeRefused || got.ID != "" {
		t.Errorf("b_nightly.json: outcome %q, id %q, want refused with no id", got.Outcome, got.ID)
	}
}

// A table a real apply created and published is named on its unit; one it
// created but whose publish was refused exists, is not live, and names none.
func TestSyncApplyNamesOnlyTheCreatedTablesThatWentLive(t *testing.T) {
	f := newFakePipelineInstance(t)
	signInPipeline(t, f)
	seedFeature(f, "private")
	tree, _ := applyPipelineTree(t, f,
		map[string]string{
			"orders.sql":  "SELECT * FROM raw",
			"refunds.sql": "SELECT * FROM raw WHERE refunded",
			"returns.sql": "SELECT * FROM raw WHERE returned",
		},
		map[string]string{"orders.sql": "table-orders"},
		nil)
	f.beforeServe = func(r *http.Request) {
		id, ok := strings.CutSuffix(strings.TrimPrefix(r.URL.Path, "/api/v2/feature/model/"), "/commit")
		if !ok || r.Method != http.MethodPost {
			return
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		if row := f.tables[id]; row != nil {
			if parent := f.tables[row.ParentModelID]; parent != nil && parent.Name == "returns" {
				row.UpdatedAt = row.UpdatedAt.Add(time.Minute)
			}
		}
	}

	var out string
	captureStderr(t, func() {
		out, _ = runCLI(t, tree, "sync", "apply", "--stack", "prod", "--allow-create", "--json")
	})
	line := applyFolderLine(t, applyReportOf(t, out), "sales")
	ids := map[string]string{}
	f.mu.Lock()
	for id, row := range f.tables {
		if row.ParentModelID == "" {
			ids[row.Name] = id
		}
	}
	f.mu.Unlock()
	if ids["refunds"] == "" || ids["returns"] == "" {
		t.Fatalf("tables %v, want refunds and returns created\n%s", ids, out)
	}
	if got := unitByPath(t, line, "refunds.sql"); got.Outcome != unitOutcomeApplied || got.ID != ids["refunds"] {
		t.Errorf("refunds.sql: outcome %q, id %q, want applied with %s\n%s", got.Outcome, got.ID, ids["refunds"], out)
	}
	if got := unitByPath(t, line, "returns.sql"); got.Outcome != unitOutcomeRefused || got.ID != "" {
		t.Errorf("returns.sql: outcome %q, id %q, want refused with no id\n%s", got.Outcome, got.ID, out)
	}
}

// checks_not_applied refuses the folder with its tables live: the SQL units
// say applied.
func TestSyncApplyChecksNotAppliedKeepsTheTablesApplied(t *testing.T) {
	f := newFakePipelineInstance(t)
	signInPipeline(t, f)
	seedFeature(f, "private")
	f.AddTable(&api.Table{ID: "table-gl", Name: "gl_lines", FeatureID: "collection-1", Code: glSQL})
	gammal := f.AddCheck("table-gl", api.TableCheck{Name: "Gammal", Expression: "true", Enabled: true})
	tree, _ := checksApplyTree(t, f, "SELECT * FROM raw WHERE shipped", glSQL, oneCheck, gammal)

	out, _ := runCLI(t, tree, "sync", "apply", "--stack", "prod", "--json")
	line := applyFolderLine(t, applyReportOf(t, out), "sales")
	if line.Reason != syncReasonChecksNotApplied || strings.Contains(line.Detail, "\n") {
		t.Fatalf("line = %+v, want checks_not_applied on one line", line)
	}
	for _, u := range line.Units {
		if strings.HasSuffix(u.Path, ".sql") && u.Outcome != unitOutcomeApplied {
			t.Errorf("%s: outcome %q, want applied: its SQL was published", u.Path, u.Outcome)
		}
	}
}

// A dry run reports no outcome.
func TestSyncApplyDryRunHasNoUnitOutcome(t *testing.T) {
	f := newFakeAutomationInstance(t)
	signInAutomation(t, f)
	tree := t.TempDir()
	root := filepath.Join(tree, "orders")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	manifest, lock := automationStack(f, "collection-1", nil, nil)
	writeAutomationFolder(t, root, manifest, lock, map[string]string{"daily.json": `{"cronExpr": "0 6 * * *", "prompt": "Run."}`})
	out, _ := runCLI(t, tree, "sync", "apply", "--stack", "prod", "--allow-create", "--dry-run", "--json")
	for _, u := range applyFolderLine(t, applyReportOf(t, out), "orders").Units {
		if u.Outcome != "" {
			t.Fatalf("a dry run reported outcome %q for %s", u.Outcome, u.Path)
		}
	}
}

// A folder interrupted mid-write is unknown: its units get no outcome, since
// the write may have landed.
func TestSettleUnitOutcomesLeavesAnInterruptedWriteOpen(t *testing.T) {
	line := syncApplyFolderReport{Verdict: verdictUnknown, Reason: syncReasonInterrupted,
		Units: []syncApplyUnitReport{{Path: "main.py"}}}
	settleUnitOutcomes(&line, wfdir.WorkflowKind, nil, nil)
	if got := line.Units[0].Outcome; got != "" {
		t.Fatalf("outcome %q, want none: the write may have landed", got)
	}
}

// A checks file the server did not answer for is not live with the SQL that
// published beside it: under the folder's unknown checks_not_applied it gets
// no outcome.
func TestSettleUnitOutcomesLeavesAnUnansweredChecksFileOpen(t *testing.T) {
	line := syncApplyFolderReport{Verdict: verdictUnknown, Reason: syncReasonChecksNotApplied,
		Units: []syncApplyUnitReport{{Path: "orders.sql"}, {Path: "checks/orders.json"}}}
	err := &checksNotAppliedError{msg: "checks not applied", cause: errors.New("timeout")}
	settleUnitOutcomes(&line, wfdir.PipelineKind, nil, err)
	if got := line.Units[0].Outcome; got != unitOutcomeApplied {
		t.Errorf("orders.sql: outcome %q, want applied", got)
	}
	if got := line.Units[1].Outcome; got != "" {
		t.Errorf("checks/orders.json: outcome %q, want none: its checks may have landed", got)
	}
}

// A docs or checks file the push never reached because the run was
// interrupted was not refused: it reads not attempted.
func TestSettleUnitOutcomesMarksInterruptedDocsAndChecksNotAttempted(t *testing.T) {
	out := &applyFolderOut{}
	out.pipelinePushed(&pipelinePushResult{
		Docs:   []pipelineDocsFileResult{{Path: "tables/orders.json", Outcome: docsOutcomeRefused, Error: interruptedMessage}},
		Checks: []pipelineChecksResult{{Path: "checks/orders.json", Outcome: checksOutcomeRefused, Error: interruptedMessage}},
	})
	line := syncApplyFolderReport{Verdict: verdictUnknown, Reason: syncReasonInterrupted,
		Units: []syncApplyUnitReport{{Path: "tables/orders.json"}, {Path: "checks/orders.json"}}}
	settleUnitOutcomes(&line, wfdir.PipelineKind, out.outcomes, nil)
	for _, u := range line.Units {
		if u.Outcome != unitOutcomeNotAttempted {
			t.Errorf("%s: outcome %q, want not_attempted", u.Path, u.Outcome)
		}
	}
}

// Checks that wait on their table's first build, or on a draft's review, are
// not on the table: the file reads not_attempted with why, even when the
// folder itself applied. A publish that later applies them wins.
func TestChecksAppliedReadsAWaitingChecksFileNotAttempted(t *testing.T) {
	out := &applyFolderOut{}
	out.pipelinePushed(&pipelinePushResult{Checks: []pipelineChecksResult{
		{Path: "checks/orders.json", Checks: []pipelineCheckResult{
			{Name: "has rows", Outcome: checksOutcomeApplied},
			{Name: "no nulls", Outcome: checksOutcomePendingPublish, Error: "the table has not been built yet"},
		}},
		{Path: "checks/refunds.json", Outcome: checksOutcomePendingPublish, Error: "the draft went to review"},
		{Path: "checks/gl.json", Outcome: checksOutcomePendingPublish, Error: "the table is not published yet"},
	}})
	out.checksApplied([]pipelineChecksResult{
		{Path: "checks/gl.json", Checks: []pipelineCheckResult{{Name: "balanced", Outcome: checksOutcomeApplied}}},
	})
	line := syncApplyFolderReport{Verdict: verdictApplied, Units: []syncApplyUnitReport{
		{Path: "checks/orders.json"}, {Path: "checks/refunds.json"}, {Path: "checks/gl.json"},
	}}
	settleUnitOutcomes(&line, wfdir.PipelineKind, out.outcomes, nil)
	want := map[string][2]string{
		"checks/orders.json":  {unitOutcomeNotAttempted, `check "no nulls": the table has not been built yet`},
		"checks/refunds.json": {unitOutcomeNotAttempted, "the draft went to review"},
		"checks/gl.json":      {unitOutcomeApplied, ""},
	}
	for _, u := range line.Units {
		if w := want[u.Path]; u.Outcome != w[0] || u.OutcomeDetail != w[1] {
			t.Errorf("%s: %q (%q), want %q (%q)", u.Path, u.Outcome, u.OutcomeDetail, w[0], w[1])
		}
	}
}

// A pipeline folder that published part of itself, as the change-list job
// deploys one: a table and a metric published, a table live already held, and
// a table whose commit was refused. Each unit reports its own outcome under the
// folder's refused verdict.
func TestSyncApplyReportsAPartlyPublishedPipelineFolder(t *testing.T) {
	f := newFakePipelineInstance(t)
	signInPipeline(t, f)
	f.AddFeature("collection-1", "Sales pipeline", "private")
	f.AddTable(&api.Table{ID: "table-orders", Name: "orders", FeatureID: "collection-1", Code: "SELECT * FROM raw"})
	f.AddTable(&api.Table{ID: "table-refunds", Name: "refunds", FeatureID: "collection-1", Code: "SELECT * FROM raw WHERE refunded"})
	f.AddTable(&api.Table{ID: "table-gl", Name: "gl", FeatureID: "collection-1", Code: "SELECT * FROM raw WHERE booked"})
	f.AddMetric("metric-aov", "aov", strings.Replace(aovRecipe, `"source":"orders"`, `"source":"table-orders"`, 1)).
		ReportingTimezone = "Europe/Stockholm"
	dir := t.TempDir()
	if _, stderr, err := runPipelineCLI(t, dir, "pipeline", "clone", "collection-1", "out", "--stack", "prod", "--json"); err != nil {
		t.Fatalf("clone: %v\n%s", err, stderr)
	}
	root := filepath.Join(dir, "out")
	// As the deploy job's copy: no local baseline, so every file is asked
	// whether live already holds it.
	if err := os.RemoveAll(filepath.Join(root, ".ronja")); err != nil {
		t.Fatal(err)
	}
	writeLocal(t, root, "orders.sql", "SELECT * FROM raw WHERE shipped")
	writeLocal(t, root, "gl.sql", "SELECT * FROM raw WHERE booked AND posted")
	writeLocal(t, root, "metrics/aov.json", metricFileWithZone(
		`{"value":"revenue / orders","source":"table-orders","base_measures":[{"name":"revenue","agg":"sum","column":"net_amount"}]}`,
		"Europe/Stockholm"))
	// Someone writes gl's draft between the check and its commit, so the
	// server refuses that one commit.
	f.beforeServe = func(r *http.Request) {
		id, ok := strings.CutSuffix(strings.TrimPrefix(r.URL.Path, "/api/v2/feature/model/"), "/commit")
		if !ok || r.Method != http.MethodPost {
			return
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		if row := f.tables[id]; row != nil && row.ParentModelID == "table-gl" {
			row.UpdatedAt = row.UpdatedAt.Add(time.Minute)
		}
	}

	out, _ := runCLI(t, dir, "sync", "apply", "--stack", "prod", "--json")
	line := applyFolderLine(t, applyReportOf(t, out), "out")
	if line.Verdict != verdictRefused {
		t.Fatalf("verdict %s (%s), want refused\n%s", line.Verdict, line.Detail, out)
	}
	if f.CodeOf("table-orders") != "SELECT * FROM raw WHERE shipped" || !strings.Contains(f.RecipeOf("metric-aov"), "net_amount") {
		t.Fatalf("orders or aov did not go live\n%s", out)
	}
	for path, want := range map[string]string{
		"orders.sql":       unitOutcomeApplied,
		"refunds.sql":      unitOutcomeApplied,
		"metrics/aov.json": unitOutcomeApplied,
		"gl.sql":           unitOutcomeRefused,
	} {
		if got := unitByPath(t, line, path); got.Outcome != want {
			t.Errorf("%s: outcome %q (%s), want %q", path, got.Outcome, got.OutcomeDetail, want)
		}
	}
}

// A real apply reports a pipeline folder's docs file as a unit of its own,
// with its table and what the write did, as the preview lists it.
func TestSyncApplyReportsADocsFileItWrote(t *testing.T) {
	fx := pipelineIdempotenceFixture(t)
	writeSidecar(t, fx.root, "fortnox_invoices", `{"description": "One row per Fortnox invoice line.", "columns": {"amount": "line total"}}`)

	code, line, _, out := applyOnce(t, fx)
	if code != syncExitClean {
		t.Fatalf("apply: exit %d %+v\n%s", code, line, out)
	}
	u := unitByPath(t, line, "tables/fortnox_invoices.json")
	if u.ID != "table-raw" || u.Action != string(applyActionUpdate) || u.Outcome != unitOutcomeApplied {
		t.Fatalf("unit = %+v, want an update of table-raw, applied", u)
	}
}

// A docs write the server refuses reads refused with the write's own reason,
// not the folder's.
func TestSyncApplyReportsADocsFileItRefused(t *testing.T) {
	fx := pipelineIdempotenceFixture(t)
	writeSidecar(t, fx.root, "fortnox_invoices", `{"description": "One row per Fortnox invoice line.", "columns": {"amount": "line total"}}`)
	fx.pipeline.mu.Lock()
	fx.pipeline.failDocsPut["table-raw"] = http.StatusForbidden
	fx.pipeline.mu.Unlock()

	code, line, _, out := applyOnce(t, fx)
	if code == syncExitClean {
		t.Fatalf("apply: exit %d %+v, want the refused write to fail it\n%s", code, line, out)
	}
	u := unitByPath(t, line, "tables/fortnox_invoices.json")
	if u.Outcome != unitOutcomeRefused || u.OutcomeDetail == "" || u.OutcomeDetail == line.Detail {
		t.Fatalf("unit = %+v, want refused with the write's own reason (folder: %q)", u, line.Detail)
	}
}

// A checks file whose orphan the apply refuses to touch reads refused, while
// the SQL beside it, which published, reads applied.
func TestSyncApplyReportsAChecksFileThatDidNotApply(t *testing.T) {
	f := newFakePipelineInstance(t)
	signInPipeline(t, f)
	seedFeature(f, "private")
	f.AddTable(&api.Table{ID: "table-gl", Name: "gl_lines", FeatureID: "collection-1", Code: glSQL})
	gammal := f.AddCheck("table-gl", api.TableCheck{Name: "Gammal", Expression: "true", Enabled: true})
	tree, _ := checksApplyTree(t, f, "SELECT * FROM raw WHERE shipped", glSQL, oneCheck, gammal)

	out, _ := runCLI(t, tree, "sync", "apply", "--stack", "prod", "--json")
	line := applyFolderLine(t, applyReportOf(t, out), "sales")
	if line.Reason != syncReasonChecksNotApplied {
		t.Fatalf("line = %+v, want checks_not_applied", line)
	}
	if u := unitByPath(t, line, "checks/gl_lines.json"); u.ID != "table-gl" || u.Outcome != unitOutcomeRefused || !strings.Contains(u.OutcomeDetail, "Gammal") {
		t.Errorf("checks unit = %+v, want refused naming the orphan", u)
	}
	if u := unitByPath(t, line, "orders.sql"); u.Outcome != unitOutcomeApplied {
		t.Errorf("orders.sql = %+v, want applied: its SQL was published", u)
	}
}

// A checks file whose every check landed reads applied.
func TestSyncApplyReportsAChecksFileItApplied(t *testing.T) {
	f := newFakePipelineInstance(t)
	signInPipeline(t, f)
	tree, _ := checksApplyTree(t, f, "SELECT * FROM raw WHERE shipped", glSQL, oneCheck)

	out, err := runCLI(t, tree, "sync", "apply", "--stack", "prod", "--json")
	line := applyFolderLine(t, applyReportOf(t, out), "sales")
	if code := exitCodeOf(err); code != syncExitClean {
		t.Fatalf("apply: exit %d %+v\n%s", code, line, out)
	}
	if u := unitByPath(t, line, "checks/gl_lines.json"); u.ID != "table-gl" || u.Action != string(applyActionUpdate) || u.Outcome != unitOutcomeApplied {
		t.Errorf("checks unit = %+v, want an update of table-gl, applied", u)
	}
}
