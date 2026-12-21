package commands

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ronjatech/ronja-cli/internal/api"
	"github.com/ronjatech/ronja-cli/internal/wfdir"
)

// WHAT THIS FOLDER ITSELF PROPOSED IS NEVER DRIFT, and a version published in
// Ronja after it still is. The tests that deploy stage the same history: the
// folder deployed directly, so each workflow, data app and module has a local
// baseline; it then proposed a change list, and the person approved it, which
// deployed a COPY of the folder. The folder's baselines still describe the
// server before the list; the stack records the list's version. The rest
// cover the data app's history of what it proposed (.ronja/proposed.json).

// ownFolders are the proposeFixture folders whose drift guard compares a local
// baseline, and the file each one changes.
var ownFolders = []struct{ path, file string }{
	{"workflows/sales-report", "main.py"},
	{"apps/sales-dashboard", "App.tsx"},
	{"modules/sales_helpers", "money.py"},
}

// editOwnFolders changes the same file of each folder, and retitles the
// workflow.
func editOwnFolders(t *testing.T, dir, tag string) {
	t.Helper()
	for _, o := range ownFolders {
		root := filepath.Join(dir, o.path)
		writeLocal(t, root, o.file, readFile(t, root, o.file)+"\n# "+tag+"\n")
		if o.path != "workflows/sales-report" {
			continue
		}
		m := loadAnyManifest(t, root)
		m.Title = "Sales " + tag
		if err := wfdir.SaveManifest(root, m); err != nil {
			t.Fatal(err)
		}
	}
}

// unpackCopy writes an archive's files into a fresh directory.
func unpackCopy(t *testing.T, archive []byte) string {
	t.Helper()
	copyDir := t.TempDir()
	for name, body := range archiveFiles(t, archive) {
		path := filepath.Join(copyDir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return copyDir
}

// deployCopy unpacks a change list's copy into a fresh directory and applies
// it, as the deploy job does once the person approves. It answers the copy.
func deployCopy(t *testing.T, archive []byte) string {
	t.Helper()
	copyDir := unpackCopy(t, archive)
	if report, err := applyStack(t, copyDir, "dev", "--allow-create"); err != nil || report.Verdict != verdictApplied {
		t.Fatalf("the approved copy did not deploy: %v\n%s", err, describeApply(report))
	}
	return copyDir
}

// proposeAndApprove is the history every test here starts from.
func proposeAndApprove(t *testing.T) (*fakeImportInstance, string, string) {
	t.Helper()
	f, dir := proposeFixture(t)
	editOwnFolders(t, dir, "direct")
	if report, err := applyStack(t, dir, "dev", "--allow-create"); err != nil || report.Verdict != verdictApplied {
		t.Fatalf("the direct deploy: %v\n%s", err, describeApply(report))
	}
	editOwnFolders(t, dir, "proposed")
	if out, err := runPropose_(t, dir, "--stack", "dev", "--json"); err != nil {
		t.Fatalf("propose: %v\n%s", err, out)
	}
	copyDir := deployCopy(t, f.changeLists.proposals[0].archive)
	return f, dir, copyDir
}

// The folder edits the same files and titles again after its list deployed:
// the next proposal plans clean, and the folder's own apply pushes over what
// the list put live, leaving nothing to write.
func TestWhatThisFolderProposedIsNotDrift(t *testing.T) {
	f, dir, _ := proposeAndApprove(t)
	for _, o := range ownFolders {
		recorded := wfdir.LoadProposals(filepath.Join(dir, o.path), wfdir.InstanceKey{URL: f.URL(), TenantID: testTenantID})
		if o.path != "apps/sales-dashboard" {
			if len(recorded) != 0 {
				t.Errorf("%s recorded %+v, which nothing reads", o.path, recorded)
			}
			continue
		}
		if len(recorded) != 1 || recorded[0].ListID != "changelist-1" || recorded[0].Files[o.file] == "" {
			t.Fatalf("%s recorded %+v, want the list and the hash of %s", o.path, recorded, o.file)
		}
	}
	editOwnFolders(t, dir, "later")

	if out, err := runPropose_(t, dir, "--stack", "dev", "--json"); err != nil {
		t.Errorf("the folder's own approved list was refused as drift:\n%v\n%s", err, out)
	}
	report, _ := applyStack(t, dir, "dev")
	for _, o := range ownFolders {
		if line := folderLine(t, report, o.path); line.Verdict != verdictApplied {
			t.Errorf("%s: the folder's own apply over its approved list: %s %s", o.path, line.Verdict, line.Detail)
		}
	}
	if t.Failed() {
		t.FailNow()
	}
	out, _ := runCLI(t, dir, "sync", "apply", "--stack", "dev", "--dry-run", "--json")
	var after syncApplyReport
	decodeJSONInto(t, out, &after)
	for _, line := range after.Folders {
		for _, u := range line.Units {
			if u.Action != string(applyActionUnchanged) {
				t.Errorf("%s still has %s to write after the apply: the later edits did not land", line.Path, u.Action)
			}
		}
	}
}

func folderLine(t *testing.T, report syncApplyReport, path string) syncApplyFolderReport {
	t.Helper()
	for _, line := range report.Folders {
		if line.Path == path {
			return line
		}
	}
	t.Fatalf("no line for %s:\n%s", path, describeApply(report))
	return syncApplyFolderReport{}
}

// The title leg alone: the list retitled the workflow, and the folder
// retitles it again without touching a file.
func TestATitleThisFolderProposedIsNotDrift(t *testing.T) {
	_, dir, _ := proposeAndApprove(t)
	root := filepath.Join(dir, "workflows/sales-report")
	m := loadAnyManifest(t, root)
	m.Title = "Sales retitled"
	if err := wfdir.SaveManifest(root, m); err != nil {
		t.Fatal(err)
	}
	report, err := applyStack(t, dir, "dev")
	if err != nil || report.Verdict != verdictApplied {
		t.Fatalf("a title the folder's own list set was refused as drift: %v\n%s", err, describeApply(report))
	}
}

// The history keeps the newest proposals per instance and organization, and
// leaves every other instance's alone.
func TestRecordProposalKeepsABoundedHistory(t *testing.T) {
	root := t.TempDir()
	here := wfdir.InstanceKey{URL: "https://a.example", TenantID: "t1"}
	other := wfdir.InstanceKey{URL: "https://b.example", TenantID: "t1"}
	if err := wfdir.RecordProposal(root, wfdir.Proposal{URL: other.URL, TenantID: other.TenantID, ListID: "other"}); err != nil {
		t.Fatal(err)
	}
	for i := range wfdir.MaxProposals + 2 {
		if err := wfdir.RecordProposal(root, wfdir.Proposal{URL: here.URL, TenantID: here.TenantID, ListID: string(rune('a' + i))}); err != nil {
			t.Fatal(err)
		}
	}
	got := wfdir.LoadProposals(root, here)
	var ids []string
	for _, p := range got {
		ids = append(ids, p.ListID)
	}
	if strings.Join(ids, "") != "gfedc" {
		t.Errorf("kept %v, want the newest %d, newest first", ids, wfdir.MaxProposals)
	}
	if o := wfdir.LoadProposals(root, other); len(o) != 1 || o[0].ListID != "other" {
		t.Errorf("the other instance's history: %+v", o)
	}
}

// A proposed.json that does not parse is no history: it excuses nothing, and
// the next proposal replaces it.
func TestACorruptProposalHistoryExcusesNothing(t *testing.T) {
	root := t.TempDir()
	key := wfdir.InstanceKey{URL: "https://a.example", TenantID: "t1"}
	if err := os.MkdirAll(filepath.Join(root, wfdir.StateDirName), 0o755); err != nil {
		t.Fatal(err)
	}
	writeLocal(t, root, ".ronja/"+wfdir.ProposedFileName, `{"proposals": [{"url": `)
	if got := wfdir.LoadProposals(root, key); got != nil {
		t.Fatalf("a corrupt history loaded %+v, want none", got)
	}
	if err := wfdir.RecordProposal(root, wfdir.Proposal{URL: key.URL, TenantID: key.TenantID, ListID: "changelist-1"}); err != nil {
		t.Fatal(err)
	}
	if got := wfdir.LoadProposals(root, key); len(got) != 1 || got[0].ListID != "changelist-1" {
		t.Fatalf("after a new proposal: %+v, want only it", got)
	}
}

// Guards against strict decoding (DisallowUnknownFields): an older CLI's file
// carries keys this one no longer has.
func TestAProposalAnOlderCLIRecordedStillLoads(t *testing.T) {
	root := t.TempDir()
	key := wfdir.InstanceKey{URL: "https://a.example", TenantID: "t1"}
	writeLocal(t, root, ".ronja/"+wfdir.ProposedFileName,
		`{"proposals": [{"url": "https://a.example", "tenantID": "t1", "listID": "changelist-1", "files": {"main.py": "abc"}, "over": "def"}]}`)
	if got := wfdir.LoadProposals(root, key); len(got) != 1 || got[0].Files["main.py"] != "abc" {
		t.Fatalf("an older history loaded %+v, want its one proposal", got)
	}
}

// proposeAndDeploy proposes dir and deploys the list's copy, as the person's
// approval does.
func proposeAndDeploy(t *testing.T, f *fakeImportInstance, dir string) {
	t.Helper()
	if out, err := runPropose_(t, dir, "--stack", "dev", "--json"); err != nil {
		t.Fatalf("propose: %v\n%s", err, out)
	}
	deployCopy(t, f.changeLists.proposals[len(f.changeLists.proposals)-1].archive)
}

const salesReport = "workflows/sales-report"

func editLine(t *testing.T, root, file, line string) {
	t.Helper()
	writeLocal(t, root, file, readFile(t, root, file)+"\n# "+line+"\n")
}

// L1 and L2 deploy, then a colleague publishes L1's bytes back in Ronja: the
// version moved past the one this stack recorded, so the next proposal is
// refused naming main.py.
func TestARollbackPublishedInRonjaAfterAListDeployedIsRefused(t *testing.T) {
	f, dir, l1 := proposeAndApprove(t)
	wf := filepath.Join(dir, salesReport)
	editLine(t, wf, "main.py", "l2")
	proposeAndDeploy(t, f, dir)

	lock, err := wfdir.LoadLock(wf)
	if err != nil {
		t.Fatal(err)
	}
	id := lock.Stacks["dev"].WorkflowID
	client := api.New(f.URL(), "test-token")
	ctx := t.Context()
	draft, err := client.CheckoutWorkflow(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.PutWorkflowFile(ctx, draft.ID, "main.py", readFile(t, l1, salesReport, "main.py"), nil); err != nil {
		t.Fatal(err)
	}
	if _, err := client.CommitWorkflowDraft(ctx, draft.ID, "", ""); err != nil {
		t.Fatal(err)
	}

	editLine(t, wf, "main.py", "l3")
	out, err := runPropose_(t, dir, "--stack", "dev", "--json")
	if err == nil || !strings.Contains(err.Error(), "main.py") {
		t.Fatalf("a rollback published in Ronja to L1's bytes: %v\n%s, want a refusal naming main.py", err, out)
	}
}
