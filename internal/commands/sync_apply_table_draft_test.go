package commands

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ronjatech/ronja-cli/internal/api"
	"github.com/ronjatech/ronja-cli/internal/wfdir"
)

// A change list's copy has no .ronja/, so it never records the table draft an
// agent pushed into before proposing. The dry run names that draft as
// draft_open, as for a workflow's, and `sync apply` refuses it the same way;
// once the deploy discards it, apply checks out a fresh draft and publishes.

// The backend's tableDraftFingerprint (engine/echangelist) pins the same
// vector: the deploy compares the fingerprint this dry run takes with the one
// it takes from the same route.
func TestTableDraftFingerprintGoldenVector(t *testing.T) {
	got := tableDraftFingerprint("SELECT a\nFROM t WHERE x < 1 & y > 2", "orders <paid>", "Paid \"orders\", one row each")
	const want = "v1:fcdaf3b6956cef427fd097cacd677d1e9bff378799bfd1ba3efce4cdd35acdbe"
	if got != want {
		t.Fatalf("tableDraftFingerprint = %s, want %s", got, want)
	}
}

// tableDraftFolder is a pipeline folder bound to one live table, on stack prod,
// whose orders.sql already differs from live.
func tableDraftFolder(t *testing.T) (f *fakePipelineInstance, tree, root string) {
	t.Helper()
	f = newFakePipelineInstance(t)
	signInPipeline(t, f)
	f.AddFeature("collection-1", "Sales pipeline", "private")
	f.AddTable(&api.Table{ID: "table-orders", Name: "orders", FeatureID: "collection-1", Code: "SELECT * FROM raw"})
	tree = t.TempDir()
	if _, stderr, err := runPipelineCLI(t, tree, "pipeline", "clone", "collection-1", "out", "--stack", "prod", "--json"); err != nil {
		t.Fatalf("clone: %v\n%s", err, stderr)
	}
	root = filepath.Join(tree, "out")
	writeLocal(t, root, "orders.sql", "SELECT * FROM raw WHERE shipped")
	return f, tree, root
}

func pipelineApplyLine(t *testing.T, tree string, dryRun bool) syncApplyFolderReport {
	t.Helper()
	args := []string{"sync", "apply", "--stack", "prod", "--json"}
	if dryRun {
		args = append(args, "--dry-run")
	}
	out, _, _ := runPipelineCLI(t, tree, args...)
	return applyFolderLine(t, applyReportOf(t, out), "out")
}

func dropRonjaDir(t *testing.T, root string) {
	t.Helper()
	if err := os.RemoveAll(filepath.Join(root, ".ronja")); err != nil {
		t.Fatal(err)
	}
}

func TestSyncApplyRefusesAnUnrecordedTableDraftUntilItIsDiscarded(t *testing.T) {
	f, tree, root := tableDraftFolder(t)
	const older = "SELECT * FROM raw WHERE created_at > now()"
	f.AddDraft("table-orders", "table-orders-draft", older)
	dropRonjaDir(t, root)

	dry := pipelineApplyLine(t, tree, true)
	if dry.Verdict != verdictRefused || dry.Reason != syncReasonDraftOpen {
		t.Fatalf("the dry run says %s (%s): %s; want refused (draft_open)", dry.Verdict, dry.Reason, dry.Detail)
	}
	var unit *syncApplyUnitReport
	for i := range dry.Units {
		if dry.Units[i].Path == "orders.sql" {
			unit = &dry.Units[i]
		}
	}
	if unit == nil || unit.Draft == nil || unit.Draft.ID != "table-orders-draft" || unit.Draft.ContentSHA256 != tableDraftFingerprint(older, "orders", "") {
		t.Fatalf("the dry run's unit does not carry the draft and its SQL fingerprint: %+v", unit)
	}

	applied := pipelineApplyLine(t, tree, false)
	if applied.Verdict != verdictRefused || applied.Reason != syncReasonDraftOpen {
		t.Fatalf("apply says %s (%s): %s; want refused (draft_open), as the dry run", applied.Verdict, applied.Reason, applied.Detail)
	}
	if want := "1 of 1 file(s) did not land: orders.sql: " + firstLine(&unit.Detail); applied.Detail != want {
		t.Fatalf("apply's folder line = %q, want the file and its refusal, %q", applied.Detail, want)
	}
	if got := f.CodeOf("table-orders-draft"); got != older {
		t.Fatalf("apply wrote into the draft it refused: %q", got)
	}
	if got := f.CodeOf("table-orders"); got != "SELECT * FROM raw" {
		t.Fatalf("live = %q", got)
	}

	// The deploy's discard.
	f.mu.Lock()
	f.dropDraft("table-orders-draft")
	f.mu.Unlock()

	applied = pipelineApplyLine(t, tree, false)
	if applied.Verdict != verdictApplied {
		t.Fatalf("apply after the discard says %s (%s): %s", applied.Verdict, applied.Reason, applied.Detail)
	}
	if got := f.CodeOf("table-orders"); got != "SELECT * FROM raw WHERE shipped" {
		t.Fatalf("live after the deploy = %q", got)
	}
}

// The preview agrees with apply on every shape of open table draft, and only a
// draft this checkout cannot account for is refused: a person's own pushed
// draft, one holding the file, and one nobody edited are pushed into, as before.
func TestDryRunAgreesWithApplyForAPipelineWithAnOpenDraft(t *testing.T) {
	rows := map[string]struct {
		stage     func(t *testing.T, f *fakePipelineInstance, root string)
		refused   bool
		draftOpen bool
	}{
		"copy: own draft holding other SQL": {func(t *testing.T, f *fakePipelineInstance, root string) {
			f.AddDraft("table-orders", "table-orders-draft", "SELECT * FROM raw WHERE created_at > now()")
			dropRonjaDir(t, root)
		}, true, false},
		"copy: own draft holding this file": {func(t *testing.T, f *fakePipelineInstance, root string) {
			f.AddDraft("table-orders", "table-orders-draft", "SELECT * FROM raw WHERE shipped")
			dropRonjaDir(t, root)
		}, false, false},
		"copy: own draft nobody edited": {func(t *testing.T, f *fakePipelineInstance, root string) {
			f.AddDraft("table-orders", "table-orders-draft", "SELECT * FROM raw")
			dropRonjaDir(t, root)
		}, false, false},
		// Live drifted too: apply refuses the drift before it asks about the
		// draft, so the preview must not offer the draft as all that stands in
		// the way (the deploy would discard it and then refuse anyway).
		"copy: own draft holding other SQL, live renamed since": {func(t *testing.T, f *fakePipelineInstance, root string) {
			writeLocal(t, root, "orders.sql", "-- @name orders\nSELECT * FROM raw WHERE shipped")
			f.AddDraft("table-orders", "table-orders-draft", "SELECT * FROM raw WHERE created_at > now()")
			f.tables["table-orders"].Name = "orders_v2"
			dropRonjaDir(t, root)
		}, true, false},
		"copy: own draft holding other SQL, live SQL moved since": {func(t *testing.T, f *fakePipelineInstance, root string) {
			f.AddDraft("table-orders", "table-orders-draft", "SELECT * FROM raw WHERE created_at > now()")
			f.tables["table-orders"].Code = "SELECT * FROM raw WHERE paid"
			dropRonjaDir(t, root)
		}, true, false},
		// A draft this checkout never wrote is discarded by the deploy, so its
		// own name is no drift of live's: it is refused as the draft it is.
		"checkout: a draft it never wrote, holding other SQL, renamed": {func(t *testing.T, f *fakePipelineInstance, root string) {
			writeLocal(t, root, "orders.sql", "-- @name orders\nSELECT * FROM raw WHERE shipped")
			f.AddDraft("table-orders", "table-orders-draft", "SELECT * FROM raw WHERE created_at > now()").Name = "orders_v2"
		}, true, true},
		"checkout: a draft it never wrote, renamed only": {func(t *testing.T, f *fakePipelineInstance, root string) {
			writeLocal(t, root, "orders.sql", "-- @name orders\nSELECT * FROM raw WHERE shipped")
			f.AddDraft("table-orders", "table-orders-draft", "SELECT * FROM raw").Name = "orders_v2"
		}, true, true},
		"checkout: its own pushed draft, then edited": {func(t *testing.T, f *fakePipelineInstance, root string) {
			writeLocal(t, root, "orders.sql", "SELECT * FROM raw WHERE created_at > now()")
			if _, stderr, err := runPipelineCLI(t, root, "pipeline", "push", "--json"); err != nil {
				t.Fatalf("push: %v\n%s", err, stderr)
			}
			writeLocal(t, root, "orders.sql", "SELECT * FROM raw WHERE shipped")
		}, false, false},
	}
	for name, r := range rows {
		t.Run(name, func(t *testing.T) {
			f, tree, root := tableDraftFolder(t)
			r.stage(t, f, root)
			dry := pipelineApplyLine(t, tree, true)
			applied := pipelineApplyLine(t, tree, false)
			if (applied.Verdict == verdictRefused) != r.refused {
				t.Fatalf("the fixture is wrong: apply answered %s (%s) %s", applied.Verdict, applied.Reason, applied.Detail)
			}
			if (dry.Verdict == verdictRefused) != r.refused || dry.Reason != applied.Reason || dry.Reason == syncReasonDraftOpen && strings.Contains(name, "since") {
				t.Errorf("the dry run says %s (%s) %s; apply says %s (%s) %s",
					dry.Verdict, dry.Reason, dry.Detail, applied.Verdict, applied.Reason, applied.Detail)
			}
			if r.draftOpen && applied.Reason != syncReasonDraftOpen {
				t.Errorf("apply refused it as %s (%s), want %s", applied.Reason, applied.Detail, syncReasonDraftOpen)
			}
			if !r.refused && f.CodeOf("table-orders") != "SELECT * FROM raw WHERE shipped" {
				t.Errorf("live = %q", f.CodeOf("table-orders"))
			}
		})
	}
}

// Propose lets a pipeline folder through with one of the proposer's table
// drafts per table, and each unit says its draft is discarded at deploy. A
// folder held back by anything else stays refused.
func TestProposePassesEveryOwnTableDraftOfAPipelineFolder(t *testing.T) {
	held := func(path, id string) syncApplyUnitReport {
		return syncApplyUnitReport{Path: path, ID: "table-" + id, Action: string(applyActionRefuse), Reason: syncReasonDraftOpen,
			Detail: "draft open", Draft: &openDraft{ID: "draft-" + id, ContentSHA256: "x"}}
	}
	line := func(units ...syncApplyUnitReport) syncApplyFolderReport {
		return syncApplyFolderReport{Path: "out", Kind: wfdir.KindPipeline, Verdict: verdictRefused, Reason: syncReasonDraftOpen, Units: units}
	}
	folders := []syncApplyFolderReport{
		line(held("orders.sql", "orders"), held("customers.sql", "customers"),
			syncApplyUnitReport{Path: "items.sql", ID: "table-items", Action: string(applyActionUnchanged)}),
		line(held("orders.sql", "orders"),
			syncApplyUnitReport{Path: "checks/orders.json", Action: string(applyActionRefuse), Reason: syncReasonNotDeployed}),
	}
	if err := passOwnDrafts(t.Context(), nil, folders); err != nil {
		t.Fatal(err)
	}
	if got := folders[0]; got.Verdict != verdictApplied {
		t.Fatalf("a folder held only by own drafts: %s (%s) %s", got.Verdict, got.Reason, got.Detail)
	}
	for _, u := range folders[0].Units[:2] {
		if u.Action != string(applyActionUpdate) || u.Draft == nil || !strings.Contains(u.Detail, "is discarded when this list deploys") {
			t.Errorf("unit %s: %s %q", u.Path, u.Action, u.Detail)
		}
	}
	if got := folders[1]; got.Verdict != verdictRefused {
		t.Errorf("a folder also refused for a checks file was let through: %s", got.Detail)
	}
}

// proposedTableUnit proposes the fresh-stack tree to dev and returns the
// uploaded plan's unit for pipelines/sales/orders_clean.sql.
func proposedTableUnit(t *testing.T, f *fakeImportInstance, dir string) syncApplyUnitReport {
	t.Helper()
	if out, err := runPropose_(t, dir, "--stack", "dev", "--json"); err != nil {
		t.Fatalf("propose: %v\n%s", err, out)
	}
	if n := len(f.changeLists.proposals); n != 1 {
		t.Fatalf("%d proposals were uploaded, want 1", n)
	}
	var plan struct {
		Folders []struct {
			Path  string                `json:"path"`
			Units []syncApplyUnitReport `json:"units"`
		} `json:"folders"`
	}
	if err := json.Unmarshal(f.changeLists.proposals[0].plan, &plan); err != nil {
		t.Fatal(err)
	}
	for _, folder := range plan.Folders {
		for _, u := range folder.Units {
			if folder.Path == "pipelines/sales" && u.Path == "orders_clean.sql" {
				return u
			}
		}
	}
	t.Fatalf("the plan has no unit for pipelines/sales/orders_clean.sql: %s", f.changeLists.proposals[0].plan)
	return syncApplyUnitReport{}
}

// wantCarried checks that a proposed unit carries the person's open draft of
// table, fingerprinted as the deploy reads it, and says it is discarded.
func wantCarried(t *testing.T, f *fakeImportInstance, u syncApplyUnitReport, table string) {
	t.Helper()
	f.pipe.mu.Lock()
	draft := f.pipe.tables[f.pipe.draftOf[table]]
	f.pipe.mu.Unlock()
	if draft == nil {
		t.Fatalf("no draft of %s is open", table)
	}
	if u.Action != string(applyActionUpdate) || u.Draft == nil || u.Draft.ID != draft.ID ||
		u.Draft.ContentSHA256 != tableDraftFingerprint(draft.Code, draft.Name, draft.Description) {
		t.Fatalf("the unit does not carry draft %s with its fingerprint: %+v (draft %+v)", draft.ID, u, u.Draft)
	}
	if !strings.Contains(u.Detail, "is discarded when this list deploys") {
		t.Errorf("the unit says %q, want that its draft is discarded", u.Detail)
	}
}

// The usual path: the agent pushes a pipeline file into its own draft to test
// it, edits the file again, and proposes. The checkout records that draft, but
// the copy the deploy runs on does not, so propose carries it.
func TestProposeCarriesTheTableDraftItsOwnPushLeft(t *testing.T) {
	f, dir := proposeFixture(t)
	sales := filepath.Join(dir, "pipelines/sales")
	original := readFile(t, sales, "orders_clean.sql")
	writeLocal(t, sales, "orders_clean.sql", original+"\n-- first try\n")
	if out, err := runCLI(t, sales, "pipeline", "push", "orders_clean.sql", "--stack", "dev"); err != nil {
		t.Fatalf("push: %v\n%s", err, out)
	}
	writeLocal(t, sales, "orders_clean.sql", original+"\n-- second try\n")
	f.resetRequests()

	wantCarried(t, f, proposedTableUnit(t, f, dir), devRows(f, devFeature).tables["orders_clean"].ID)
}

// A file unchanged since this checkout last pushed it is skipped by the
// checkout's own apply, but the copy has no record of that push and visits it:
// an own draft opened elsewhere (chat, another clone) is carried, not met by
// the deploy as a draft the approval never saw.
func TestProposeCarriesAnOwnTableDraftOfAnUnchangedFile(t *testing.T) {
	f, dir := proposeFixture(t)
	clean := devRows(f, devFeature).tables["orders_clean"]
	f.pipe.mu.Lock()
	f.pipe.AddDraft(clean.ID, clean.ID+"-draft", "SELECT 99 AS opened_in_chat")
	f.pipe.mu.Unlock()

	wantCarried(t, f, proposedTableUnit(t, f, dir), clean.ID)
}

// A file renamed after the push, with live's name unmoved: only the draft holds
// the old name, and the deploy discards the draft before it pushes, so propose
// carries it rather than refusing the rename.
func TestProposeCarriesATableDraftWhoseFileRenamesItAfterThePush(t *testing.T) {
	f, dir := proposeFixture(t)
	sales := filepath.Join(dir, "pipelines/sales")
	original := readFile(t, sales, "orders_clean.sql")
	writeLocal(t, sales, "orders_clean.sql", "-- @name orders_tried\n"+original+"\n-- first try\n")
	if out, err := runCLI(t, sales, "pipeline", "push", "orders_clean.sql", "--stack", "dev"); err != nil {
		t.Fatalf("push: %v\n%s", err, out)
	}
	writeLocal(t, sales, "orders_clean.sql", "-- @name orders_final\n"+original+"\n-- second try\n")
	f.resetRequests()

	wantCarried(t, f, proposedTableUnit(t, f, dir), devRows(f, devFeature).tables["orders_clean"].ID)
}
