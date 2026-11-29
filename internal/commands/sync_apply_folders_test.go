package commands

import (
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ronjatech/ronja-cli/internal/api"
)

// folderUnits are the Folder units of every folder in a report, as
// "<folder path> <action> <name>".
func folderUnits(r syncApplyReport) []string {
	var out []string
	for _, line := range r.Folders {
		for _, u := range line.Units {
			if u.Kind == unitKindFolder {
				out = append(out, line.Path+" "+u.Action+" "+u.Path)
			}
		}
	}
	return out
}

// movedGatedTree is the imported tree in an organization whose files are in
// Folders, its Sales feature holding the Folder Reports.
func movedGatedTree(t *testing.T) (*fakeImportInstance, string) {
	t.Helper()
	f, dir := gatedTree(t)
	f.wf.movedFolders = []fakeFolder{{ID: "fld-reports", Name: "Reports", FeatureID: importFeature}}
	return f, dir
}

// The dry run a proposal makes plans a Folder the code names that does not
// exist as a create unit of the workflow folder, once however many workflows
// name it and however they spell it; a Folder that exists, named in another
// case, is unchanged; and nothing is written.
func TestADryRunPlansOneCreateForEachNewFolder(t *testing.T) {
	f, dir := movedGatedTree(t)
	main := filepath.Join(dir, "workflows/sales-report", "main.py")
	appendLine(t, main, `tools.saveFile(b, "x.csv", folder="reports/daily")`)
	appendLine(t, main, `tools.saveFile(b, "y.csv", folder="Exports")`)
	appendLine(t, main, `tools.saveFile(b, "z.csv", folder="exports/2026")`)
	daily := filepath.Join(dir, "workflows", "daily")
	if err := os.MkdirAll(daily, 0o755); err != nil {
		t.Fatal(err)
	}
	if out, err := runCLI(t, daily, "wf", "init", "--stack", "main", "--feature", importFeature, "--title", "Daily"); err != nil {
		t.Fatalf("wf init: %v\n%s", err, out)
	}
	appendLine(t, filepath.Join(daily, "main.py"), "import tools\n"+`tools.saveFile(b"x", "d.csv", folder="EXPORTS")`)
	f.resetRequests()

	report, err := applyStack(t, dir, "main", "--dry-run", "--allow-create")
	if err != nil {
		t.Fatalf("the dry run refused a save into a new Folder: %v\n%s", err, describeApply(report))
	}
	got := folderUnits(report)
	creates := 0
	for _, u := range got {
		if strings.Contains(u, " create ") {
			creates++
			if !strings.HasSuffix(strings.ToLower(u), " exports") {
				t.Fatalf("a create of another Folder: %q", u)
			}
		}
	}
	if creates != 1 || !slices.Contains(got, "workflows/sales-report unchanged reports") {
		t.Fatalf("Folder units %q, want one create of Exports and Reports unchanged", got)
	}
	if report.Summary.Created != report.Summary.Creates {
		t.Fatalf("summary would create %d, want every create unit, the Folder's too: %d", report.Summary.Created, report.Summary.Creates)
	}
	if writes := workflowWrites(f); len(writes) != 0 {
		t.Fatalf("the dry run sent %v", writes)
	}
}

// A folder its publish would refuse that is not a Folder missing by name, an
// address naming no feature, is still refused at plan, in the server's words,
// and plans no Folder.
func TestADryRunStillRefusesAFolderItCannotCreate(t *testing.T) {
	_, dir := movedGatedTree(t)
	appendLine(t, filepath.Join(dir, "workflows/sales-report", "main.py"), `tools.saveFile(b, "y.csv", folder="Nowhere:/out")`)
	report, err := applyStack(t, dir, "main", "--dry-run", "--allow-create")
	if err == nil {
		t.Fatalf("the dry run passed a save it cannot create a Folder for:\n%s", describeApply(report))
	}
	for _, line := range report.Folders {
		if line.Path == "workflows/sales-report" && (line.Reason != syncReasonFolderMissing || !strings.Contains(line.Detail, `"Nowhere:" names no feature`) || strings.Contains(line.Detail, "createFolder")) {
			t.Fatalf("dry run: %s / %s — %s", line.Verdict, line.Reason, line.Detail)
		}
	}
	if got := folderUnits(report); len(got) != 0 {
		t.Fatalf("Folder units %q, want none", got)
	}
}

// A real apply creates the Folder first, before any workflow write, in the
// workflow's feature, names it on stderr before it does, and reports it
// applied on the workflow's line. Without --allow-create it creates nothing
// and says so.
func TestApplyCreatesAMissingFolderFirst(t *testing.T) {
	f, dir := movedGatedTree(t)
	appendLine(t, filepath.Join(dir, "workflows/sales-report", "main.py"), `tools.saveFile(b, "y.csv", folder="Exports")`)

	report, err := applyStack(t, dir, "main")
	if err == nil || len(f.createdFolders) != 0 {
		t.Fatalf("an apply without --allow-create created %v (err %v)\n%s", f.createdFolders, err, describeApply(report))
	}
	for _, line := range report.Folders {
		if line.Path == "workflows/sales-report" && (line.Reason != syncReasonWouldCreate || !strings.Contains(line.Detail, `Folder "Exports"`)) {
			t.Fatalf("without --allow-create: %s / %s — %s", line.Verdict, line.Reason, line.Detail)
		}
	}

	f.resetRequests()
	stderr := captureStderr(t, func() {
		report, err = applyStack(t, dir, "main", "--allow-create")
	})
	if err != nil {
		t.Fatalf("apply: %v\n%s", err, describeApply(report))
	}
	if want := `--allow-create: creating the Folder "Exports" in feature ` + importFeature + "."; !strings.Contains(stderr, want) {
		t.Fatalf("stderr does not say %q:\n%s", want, stderr)
	}
	if len(f.createdFolders) != 1 || f.createdFolders[0].Name != "Exports" || f.createdFolders[0].FeatureID != importFeature {
		t.Fatalf("created %+v, want Exports in %s", f.createdFolders, importFeature)
	}
	writes := workflowWrites(f)
	if len(writes) < 2 || writes[0] != "POST /api/v2/filesystem/folders" {
		t.Fatalf("writes %v, want the Folder created before anything else", writes)
	}
	for _, line := range report.Folders {
		for _, u := range line.Units {
			if u.Kind == unitKindFolder && (line.Path != "workflows/sales-report" || u.Path != "Exports" || u.Action != string(applyActionCreate) || u.Outcome != unitOutcomeApplied) {
				t.Fatalf("the Folder unit on %s: %+v", line.Path, u)
			}
		}
	}
	if got := folderUnits(report); len(got) != 1 {
		t.Fatalf("Folder units %q, want the create", got)
	}
	if report.Summary.Created != 1 {
		t.Fatalf("summary created = %d, want the Folder", report.Summary.Created)
	}
}

// A Folder created since the plan is not created again: the apply asks
// validate first and creates only what it still reports missing. The report
// still names it, unchanged and applied, so the plan's create row reads done.
func TestApplySkipsAFolderCreatedMeanwhile(t *testing.T) {
	f, dir := movedGatedTree(t)
	appendLine(t, filepath.Join(dir, "workflows/sales-report", "main.py"), `tools.saveFile(b, "y.csv", folder="Exports")`)
	if report, err := applyStack(t, dir, "main", "--dry-run", "--allow-create"); err != nil || !slices.Contains(folderUnits(report), "workflows/sales-report create Exports") {
		t.Fatalf("the plan: %v\n%s", err, describeApply(report))
	}
	f.wf.mu.Lock()
	f.wf.movedFolders = append(f.wf.movedFolders, fakeFolder{ID: "fld-exports", Name: "exports", FeatureID: importFeature})
	f.wf.mu.Unlock()
	report, err := applyStack(t, dir, "main", "--allow-create")
	if err != nil {
		t.Fatalf("apply: %v\n%s", err, describeApply(report))
	}
	if slices.Contains(f.writes(), "POST /api/v2/filesystem/folders") {
		t.Fatalf("the apply created a Folder that exists: %v", f.writes())
	}
	u, ok := folderUnitOf(report, "workflows/sales-report", "Exports")
	if !ok || u.Action != string(applyActionUnchanged) || u.Outcome != unitOutcomeApplied {
		t.Fatalf("the Exports unit: %+v (%v)\n%s", u, ok, describeApply(report))
	}
}

// A credential that may not create a Folder, as a computer's may not, is a
// loud refusal of every folder that saves into it, with the server's words,
// and nothing of it is pushed.
func TestApplyRefusesLoudlyWhenTheFolderCannotBeCreated(t *testing.T) {
	f, dir := movedGatedTree(t)
	appendLine(t, filepath.Join(dir, "workflows/sales-report", "main.py"), `tools.saveFile(b, "y.csv", folder="Exports")`)
	f.fail["POST /api/v2/filesystem/folders"] = 403
	report, err := applyStack(t, dir, "main", "--allow-create")
	if err == nil {
		t.Fatalf("the apply passed a Folder it could not create:\n%s", describeApply(report))
	}
	for _, line := range report.Folders {
		if line.Path != "workflows/sales-report" {
			continue
		}
		if line.Verdict != verdictRefused || line.Reason != syncReasonFolderNotCreated || !strings.Contains(line.Detail, `Folder "Exports"`) || !strings.Contains(line.Detail, "boom") {
			t.Fatalf("the workflow: %s / %s — %s", line.Verdict, line.Reason, line.Detail)
		}
		for _, u := range line.Units {
			if u.Kind == unitKindFolder && u.Outcome != unitOutcomeRefused {
				t.Fatalf("the Folder unit: %+v", u)
			}
			if u.Kind == "" && u.Outcome != unitOutcomeNotAttempted {
				t.Fatalf("the workflow unit: %+v", u)
			}
		}
	}
	for _, w := range workflowWrites(f) {
		if strings.Contains(w, "/workflow") {
			t.Fatalf("the workflow was written after its Folder was refused: %v", workflowWrites(f))
		}
	}
}

// folderUnitOf is the Folder unit name on the folder at path, and whether
// there is one.
func folderUnitOf(r syncApplyReport, path, name string) (syncApplyUnitReport, bool) {
	for _, line := range r.Folders {
		for _, u := range line.Units {
			if line.Path == path && u.Kind == unitKindFolder && u.Path == name {
				return u, true
			}
		}
	}
	return syncApplyUnitReport{}, false
}

// newWorkflowFolder is a workflow folder at workflows/<name> of the tree,
// saving with the given lines.
func newWorkflowFolder(t *testing.T, dir, name string, lines ...string) {
	t.Helper()
	root := filepath.Join(dir, "workflows", name)
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	if out, err := runCLI(t, root, "wf", "init", "--stack", "main", "--feature", importFeature, "--title", name); err != nil {
		t.Fatalf("wf init: %v\n%s", err, out)
	}
	appendLine(t, filepath.Join(root, "main.py"), "import tools\n"+strings.Join(lines, "\n"))
}

// A workflow saving into two Folders neither of which can be created is
// refused once, in the server's words: the first create is refused, the
// second is not attempted, since nothing that saves into it is deployed, and
// --json still prints one report (applyStack decodes it).
func TestApplyRefusesAWorkflowWhoseFoldersCannotBeCreated(t *testing.T) {
	f, dir := movedGatedTree(t)
	main := filepath.Join(dir, "workflows/sales-report", "main.py")
	appendLine(t, main, `tools.saveFile(b, "y.csv", folder="Exports")`)
	appendLine(t, main, `tools.saveFile(b, "z.csv", folder="Archive")`)
	f.fail["POST /api/v2/filesystem/folders"] = 403
	report, err := applyStack(t, dir, "main", "--allow-create")
	if err == nil {
		t.Fatalf("the apply passed Folders it could not create:\n%s", describeApply(report))
	}
	exports, ok := folderUnitOf(report, "workflows/sales-report", "Exports")
	if !ok || exports.Outcome != unitOutcomeRefused || !strings.Contains(exports.OutcomeDetail, "boom") {
		t.Fatalf("the Exports unit: %+v (%v)\n%s", exports, ok, describeApply(report))
	}
	archive, ok := folderUnitOf(report, "workflows/sales-report", "Archive")
	if !ok || archive.Outcome != unitOutcomeNotAttempted || !strings.Contains(archive.OutcomeDetail, "no folder that saves into it is being deployed") {
		t.Fatalf("the Archive unit: %+v (%v)\n%s", archive, ok, describeApply(report))
	}
	for _, line := range report.Folders {
		if line.Path == "workflows/sales-report" && (line.Verdict != verdictRefused || line.Reason != syncReasonFolderNotCreated || !strings.Contains(line.Detail, `Folder "Exports"`) || !strings.Contains(line.Detail, "boom")) {
			t.Fatalf("the workflow: %s / %s — %s", line.Verdict, line.Reason, line.Detail)
		}
	}
	if n := strings.Count(strings.Join(f.writes(), "\n"), "POST /api/v2/filesystem/folders"); n != 1 {
		t.Fatalf("%d Folder creates, want the first only: %v", n, f.writes())
	}
	for _, w := range workflowWrites(f) {
		if strings.Contains(w, "/workflow") {
			t.Fatalf("the workflow was written after its Folders were refused: %v", workflowWrites(f))
		}
	}
}

// A Folder that cannot be created stops only the folders that save into it:
// another workflow folder, saving into a Folder that exists, is deployed.
func TestAFolderThatCannotBeCreatedStopsOnlyItsWorkflows(t *testing.T) {
	f, dir := movedGatedTree(t)
	main := filepath.Join(dir, "workflows/sales-report", "main.py")
	appendLine(t, main, `tools.saveFile(b, "y.csv", folder="Exports")`)
	appendLine(t, main, `tools.saveFile(b, "z.csv", folder="Archive")`)
	newWorkflowFolder(t, dir, "daily", `tools.saveFile(b"x", "d.csv", folder="Reports")`)
	f.fail["POST /api/v2/filesystem/folders"] = 403
	report, err := applyStack(t, dir, "main", "--allow-create")
	if err == nil {
		t.Fatalf("the apply passed Folders it could not create:\n%s", describeApply(report))
	}
	for _, line := range report.Folders {
		switch line.Path {
		case "workflows/sales-report":
			if line.Reason != syncReasonFolderNotCreated {
				t.Fatalf("the workflow saving into Exports: %s / %s — %s", line.Verdict, line.Reason, line.Detail)
			}
		case "workflows/daily":
			if line.Verdict != verdictApplied {
				t.Fatalf("the workflow saving into Reports: %s / %s — %s", line.Verdict, line.Reason, line.Detail)
			}
		}
	}
	if !slices.Contains(f.writes(), "POST /api/v2/workflow") {
		t.Fatalf("the other workflow was not created: %v", f.writes())
	}
	if u, ok := folderUnitOf(report, "workflows/daily", "Reports"); !ok || u.Action != string(applyActionUnchanged) || u.Outcome != unitOutcomeApplied {
		t.Fatalf("the Reports unit: %+v (%v)\n%s", u, ok, describeApply(report))
	}
}

// A Folder another deploy created between this apply's validate and its
// create answers the create 409: it exists, so the apply carries on and
// pushes the workflow, the Folder unchanged.
func TestApplyCarriesOnWhenTheFolderWasCreatedConcurrently(t *testing.T) {
	f, dir := movedGatedTree(t)
	appendLine(t, filepath.Join(dir, "workflows/sales-report", "main.py"), `tools.saveFile(b, "y.csv", folder="Exports")`)
	f.fail["POST /api/v2/filesystem/folders"] = 409
	report, err := applyStack(t, dir, "main", "--allow-create")
	if err != nil {
		t.Fatalf("apply: %v\n%s", err, describeApply(report))
	}
	u, ok := folderUnitOf(report, "workflows/sales-report", "Exports")
	if !ok || u.Action != string(applyActionUnchanged) || u.Outcome != unitOutcomeApplied {
		t.Fatalf("the Exports unit: %+v (%v)\n%s", u, ok, describeApply(report))
	}
	if !slices.ContainsFunc(workflowWrites(f), func(w string) bool { return strings.Contains(w, "/workflow") }) {
		t.Fatalf("the workflow was not pushed: %v", workflowWrites(f))
	}
}

// A real apply of a live workflow, which no plan-time gate validates, refuses
// a folder its publish would refuse and the deploy cannot create before
// anything is pushed, not at the publish after migrations.
func TestApplyRefusesAFolderItCannotCreateBeforeAnyPush(t *testing.T) {
	f, dir := movedGatedTree(t)
	appendLine(t, filepath.Join(dir, "workflows/sales-report", "main.py"), `tools.saveFile(b, "y.csv", folder="Nowhere:/out")`)
	report, err := applyStack(t, dir, "main", "--allow-create")
	if err == nil {
		t.Fatalf("the apply passed a save it cannot create a Folder for:\n%s", describeApply(report))
	}
	for _, line := range report.Folders {
		if line.Path == "workflows/sales-report" && (line.Verdict != verdictRefused || line.Reason != syncReasonFolderMissing || !strings.Contains(line.Detail, `"Nowhere:" names no feature`)) {
			t.Fatalf("the workflow: %s / %s — %s", line.Verdict, line.Reason, line.Detail)
		}
	}
	for _, w := range workflowWrites(f) {
		if strings.Contains(w, "/workflow") {
			t.Fatalf("the workflow was written: %v", workflowWrites(f))
		}
	}
}

// A real apply whose validate before the Folders fails does not refuse the
// folder over it: before Folders were created a real apply asked no such
// validate. Its Folders are not collected, and the push carries on.
func TestApplyCarriesOnWhenTheFolderValidateFails(t *testing.T) {
	f, dir := movedGatedTree(t)
	appendLine(t, filepath.Join(dir, "workflows/sales-report", "main.py"), `tools.saveFile(b, "x.csv", folder="Reports")`)
	f.mu.Lock()
	f.failOnce["POST /api/v2/workflow/validate"] = 500
	f.mu.Unlock()
	report, err := applyStack(t, dir, "main", "--allow-create")
	if err != nil {
		t.Fatalf("apply: %v\n%s", err, describeApply(report))
	}
	if got := folderUnits(report); len(got) != 0 {
		t.Fatalf("Folder units %q, want none: the validate that names them failed", got)
	}
	if !slices.ContainsFunc(workflowWrites(f), func(w string) bool { return strings.Contains(w, "/workflow") }) {
		t.Fatalf("the workflow was not pushed: %v", workflowWrites(f))
	}
}

// A Folder create that fails stops only the folders that need it: a live
// workflow reaching the same name through its stored address, a Folder
// renamed since its publish, is deployed.
func TestAFailedFolderCreateStopsOnlyTheFoldersThatNeedIt(t *testing.T) {
	f, dir := movedGatedTree(t)
	f.wf.movedFolders = append(f.wf.movedFolders, fakeFolder{ID: "fld-archive", Name: "Archive", FeatureID: importFeature, StoredBy: "workflow-report", StoredAs: "Exports"})
	appendLine(t, filepath.Join(dir, "workflows/sales-report", "main.py"), `tools.saveFile(b, "y.csv", folder="Exports")`)
	newWorkflowFolder(t, dir, "daily", `tools.saveFile(b"x", "d.csv", folder="Exports")`)
	f.fail["POST /api/v2/filesystem/folders"] = 403
	report, err := applyStack(t, dir, "main", "--allow-create")
	if err == nil {
		t.Fatalf("the apply passed a Folder it could not create:\n%s", describeApply(report))
	}
	for _, line := range report.Folders {
		switch line.Path {
		case "workflows/daily":
			if line.Reason != syncReasonFolderNotCreated {
				t.Fatalf("the workflow that needs the Folder: %s / %s — %s", line.Verdict, line.Reason, line.Detail)
			}
		case "workflows/sales-report":
			if line.Verdict != verdictApplied {
				t.Fatalf("the workflow saving into its renamed Folder: %s / %s — %s", line.Verdict, line.Reason, line.Detail)
			}
		}
	}
}

// A create's Folders are the ones its plan-time gate collected: the Folder
// pass does not ask validate again for it, so a validate that fails there
// cannot drop its Folders and leave an empty, claimed row.
func TestApplyTakesACreatesFoldersFromItsPlan(t *testing.T) {
	f, dir := movedGatedTree(t)
	newWorkflowFolder(t, dir, "daily", `tools.saveFile(b"x", "d.csv", folder="Exports")`)
	report, err := applyStack(t, dir, "main", "--allow-create")
	if err != nil {
		t.Fatalf("apply: %v\n%s", err, describeApply(report))
	}
	if len(f.createdFolders) != 1 || f.createdFolders[0].Name != "Exports" {
		t.Fatalf("created %+v, want Exports", f.createdFolders)
	}
	f.wf.mu.Lock()
	defer f.wf.mu.Unlock()
	beforeCreate := 0
	for _, in := range f.wf.validated[:f.validatedAtCreate[0]] {
		if slices.ContainsFunc(in.Files, func(file api.ValidateFile) bool { return strings.Contains(file.Content, `folder="Exports"`) }) {
			beforeCreate++
		}
	}
	if beforeCreate != 1 {
		t.Fatalf("%d validates of the new workflow before its Folder was created, want the plan gate's only", beforeCreate)
	}
}

// A Folder create that got no answer may have landed: its unit is not
// confirmed either way, and the workflows that save into it are unknown, not
// refused.
func TestAnUnansweredFolderCreateIsNotConfirmed(t *testing.T) {
	_, dir := movedGatedTree(t)
	appendLine(t, filepath.Join(dir, "workflows/sales-report", "main.py"), `tools.saveFile(b, "y.csv", folder="Exports")`)
	landOnceThenTimeOut(t, "POST", "/api/v2/filesystem/folders")
	report, _ := applyStack(t, dir, "main", "--allow-create")
	u, ok := folderUnitOf(report, "workflows/sales-report", "Exports")
	if !ok || u.Outcome != "" {
		t.Fatalf("the Exports unit: %+v (%v), want no outcome\n%s", u, ok, describeApply(report))
	}
	for _, line := range report.Folders {
		if line.Path == "workflows/sales-report" && (line.Verdict != verdictUnknown || line.Reason != syncReasonUnanswered) {
			t.Fatalf("the workflow: %s / %s — %s", line.Verdict, line.Reason, line.Detail)
		}
	}
}

// An interrupt during the Folder creates is an interrupted run, not a Folder
// that could not be created: the create in flight is not confirmed, the next
// is not attempted, and the workflows are reported interrupted.
func TestAnInterruptDuringTheFolderCreatesIsReportedInterrupted(t *testing.T) {
	f, dir := movedGatedTree(t)
	main := filepath.Join(dir, "workflows/sales-report", "main.py")
	appendLine(t, main, `tools.saveFile(b, "y.csv", folder="Exports")`)
	appendLine(t, main, `tools.saveFile(b, "z.csv", folder="Archive")`)
	var once sync.Once
	f.onCreateFolder = func(r *http.Request) {
		once.Do(func() {
			if self, err := os.FindProcess(os.Getpid()); err == nil {
				_ = self.Signal(os.Interrupt)
			}
			select {
			case <-r.Context().Done():
			case <-time.After(5 * time.Second):
			}
		})
	}
	report, _ := applyStack(t, dir, "main", "--allow-create")
	if n := strings.Count(strings.Join(f.writes(), "\n"), "POST /api/v2/filesystem/folders"); n != 1 {
		t.Fatalf("%d Folder creates, want the one in flight only: %v", n, f.writes())
	}
	for _, line := range report.Folders {
		if line.Path != "workflows/sales-report" {
			continue
		}
		if line.Verdict != verdictUnknown || line.Reason != syncReasonInterrupted {
			t.Fatalf("the workflow: %s / %s — %s", line.Verdict, line.Reason, line.Detail)
		}
		for _, u := range line.Units {
			if u.Kind == unitKindFolder && u.Outcome == unitOutcomeRefused {
				t.Fatalf("the Folder unit %s reads refused: %+v", u.Path, u)
			}
		}
	}
}
