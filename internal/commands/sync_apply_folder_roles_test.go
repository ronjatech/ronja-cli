package commands

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/ronjatech/ronja-cli/internal/api"
	"github.com/ronjatech/ronja-cli/internal/wfdir"
)

// A workflow's Folder roles are validate's forecast for its code beside the
// live workflow the folder deploys to: the dry run names that workflow, and
// reports what the instance answers, which for a workflow whose live version
// already saves into Reports is only its new read of Inbox. A create names no
// workflow, and gets every role.
func TestDryRunNamesTheFolderRolesAWorkflowGives(t *testing.T) {
	fx := workflowIdempotenceFixture(t)
	f := fx.wf
	inbox := api.ValidateFolderRole{Folder: "Inbox", FolderID: "fld-inbox", Feature: "collection-1", Role: "read"}
	reports := api.ValidateFolderRole{Folder: "Reports", FolderID: "fld-reports", Feature: "collection-1", Role: "add", Literal: "Reports/2026"}
	f.folderRoles = map[string][]api.ValidateFolderRole{"": {reports, inbox}, "wf-1": {inbox}}
	fx.edit(t)
	out, err := runCLI(t, fx.tree, "sync", "apply", "--stack", "prod", "--dry-run", "--allow-create", "--json")
	if err != nil {
		t.Fatalf("dry run: %v\n%s", err, out)
	}
	line := applyFolderLine(t, applyReportOf(t, out), filepath.Base(fx.root))
	want := []syncFolderRole{{Folder: "Inbox", FolderID: "fld-inbox", Feature: "collection-1", Role: "read"}}
	if len(line.Units) != 1 || !reflect.DeepEqual(line.Units[0].FolderRoles, want) {
		t.Fatalf("units %+v, want the update giving %+v", line.Units, want)
	}
	asked := f.validated[len(f.validated)-1]
	if asked.WorkflowID != "wf-1" || asked.Files == nil {
		t.Fatalf("the dry run asked validate about %q with %d files, want the live wf-1 and the folder's code", asked.WorkflowID, len(asked.Files))
	}

	created := t.TempDir()
	if _, err := runCLI(t, created, "wf", "init", "--feature", "collection-1", "--stack", "prod"); err != nil {
		t.Fatalf("init: %v", err)
	}
	writeLocal(t, created, "main.py", "body\n")
	out, err = runCLI(t, created, "sync", "apply", "--stack", "prod", "--dry-run", "--allow-create", "--json")
	if err != nil {
		t.Fatalf("dry run of a create: %v\n%s", err, out)
	}
	report := applyReportOf(t, out)
	if len(report.Folders) != 1 || len(report.Folders[0].Units) != 1 {
		t.Fatalf("the create's dry run: %+v", report.Folders)
	}
	u := report.Folders[0].Units[0]
	want = []syncFolderRole{{Folder: "Reports", FolderID: "fld-reports", Feature: "collection-1", Role: "add", Literal: "Reports/2026"}, want[0]}
	if u.Action != string(applyActionCreate) || !reflect.DeepEqual(u.FolderRoles, want) {
		t.Fatalf("the create (%s) gives %+v, want %+v", u.Action, u.FolderRoles, want)
	}
}

// An instance too old to forecast a workflow's Folder roles leaves its line
// unknown, naming why, rather than reporting that it gives none.
func TestDryRunOfAWorkflowOnAnInstanceWithoutFolderRolesIsUnknown(t *testing.T) {
	fx := workflowIdempotenceFixture(t)
	fx.wf.noFolderRoles = true
	fx.edit(t)
	out, _ := runCLI(t, fx.tree, "sync", "apply", "--stack", "prod", "--dry-run", "--allow-create", "--json")
	line := applyFolderLine(t, applyReportOf(t, out), filepath.Base(fx.root))
	if line.Verdict != verdictUnknown || line.Reason != syncReasonNoFolderRoles || !strings.Contains(line.Detail, "no folderRoles") {
		t.Fatalf("line %+v, want unknown %s naming the missing folderRoles", line, syncReasonNoFolderRoles)
	}
}

// A unit held back only by the proposer's own open draft is the update the
// deploy makes once it discards that draft, so its dry run names the Folder
// roles it gives beside live, and propose's pass over the draft keeps them.
func TestProposeKeepsTheFolderRolesBehindTheProposersOwnDraft(t *testing.T) {
	inbox := api.ValidateFolderRole{Folder: "Inbox", FolderID: "fld-inbox", Feature: "collection-1", Role: "read"}
	for name, c := range map[string]struct {
		folder string
		open   func(t *testing.T, f *fakeImportInstance, root string) string
		want   func(feature string) []syncFolderRole
	}{
		"workflow": {folder: "workflows/sales-report", open: func(t *testing.T, f *fakeImportInstance, root string) string {
			id := mustLoadLock(t, root).Stacks["dev"].WorkflowID
			f.wf.folderRoles = map[string][]api.ValidateFolderRole{id: {inbox}}
			writeLocal(t, root, "main.py", readFile(t, root, "main.py")+"\ninbox = {{ file('Inbox', 'read') }}\n")
			return f.wf.AddDraft(id, "draft-own", api.WorkflowFile{Path: "main.py", Content: "work in progress\n"}).ID
		}, want: func(string) []syncFolderRole {
			return []syncFolderRole{{Folder: "Inbox", FolderID: "fld-inbox", Feature: "collection-1", Role: "read"}}
		}},
		"data app": {folder: "apps/sales-dashboard", open: func(t *testing.T, f *fakeImportInstance, root string) string {
			m, err := wfdir.LoadManifest(root, wfdir.DataAppKind)
			if err != nil {
				t.Fatal(err)
			}
			m.AllowedFolders = &[]wfdir.FolderEntry{{Folder: "Inbox", Role: api.FolderRoleRead}}
			m.FormatVersion = m.StampedFormatVersion()
			if err := wfdir.SaveManifest(root, m); err != nil {
				t.Fatal(err)
			}
			id := mustLoadLock(t, root).Stacks["dev"].DataAppID
			return f.app.AddDraft(id, "data_app-draft-own", api.DataAppFile{Path: "App.tsx", Content: "work in progress\n"}).ID
		}, want: func(feature string) []syncFolderRole {
			return []syncFolderRole{{Folder: "Inbox", Feature: feature, Role: api.FolderRoleRead}}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			f, dir := proposeCase(t)
			root := filepath.Join(dir, c.folder)
			draftID := c.open(t, f, root)
			out, err := runPropose_(t, dir, "--stack", "dev", "--json")
			if err != nil {
				t.Fatalf("propose: %v\n%s", err, out)
			}
			plan := uploadedPlan(t, f.changeLists.proposals[0].plan)
			line := folderLine(t, syncApplyReport{Folders: plan.Folders}, c.folder)
			if len(line.Units) != 1 {
				t.Fatalf("the folder was uploaded as %+v", line)
			}
			u := line.Units[0]
			if want := c.want(line.Feature); u.Action != string(applyActionUpdate) || u.Draft == nil || u.Draft.ID != draftID || !reflect.DeepEqual(u.FolderRoles, want) {
				t.Fatalf("the unit was uploaded as %s over draft %+v giving %+v, want the update over %s giving %+v", u.Action, u.Draft, u.FolderRoles, draftID, want)
			}
		})
	}
}

// A unit held back only by the proposer's own open draft whose Folder roles
// can't be forecast is refused by propose, not let through over the draft
// with no roles to show: it would deploy roles nobody was shown.
func TestProposeRefusesAnOwnDraftWhoseFolderRolesFailed(t *testing.T) {
	f, dir := proposeCase(t)
	root := filepath.Join(dir, "workflows/sales-report")
	id := mustLoadLock(t, root).Stacks["dev"].WorkflowID
	writeLocal(t, root, "main.py", readFile(t, root, "main.py")+"\ninbox = {{ file('Inbox', 'read') }}\n")
	f.wf.AddDraft(id, "draft-own", api.WorkflowFile{Path: "main.py", Content: "work in progress\n"})
	f.wf.failForecast, f.wf.passForecasts = 500, 1
	out, err := runPropose_(t, dir, "--stack", "dev", "--json")
	if err == nil || len(f.changeLists.proposals) != 0 {
		t.Fatalf("propose over an own draft whose Folder roles failed was not refused (%v, %d uploads):\n%s", err, len(f.changeLists.proposals), out)
	}
	if msg := err.Error(); !strings.Contains(msg, "workflows/sales-report: unknown (lookup_failed)") || !strings.Contains(msg, "could not ask which Folder roles") {
		t.Fatalf("the refusal does not name the folder and the failed forecast: %v", err)
	}
}

// A line whose Folder roles can't be said is unknown where it would deploy,
// or would once propose passes the proposer's own draft; a line held back for
// another reason deploys nothing, so it keeps its own verdict and reason.
func TestUnknownFolderRolesKeepsAnotherRefusal(t *testing.T) {
	own := syncApplyUnitReport{Action: string(applyActionRefuse), Reason: syncReasonDraftOpen, Draft: &openDraft{ID: "draft-own"}}
	for name, c := range map[string]struct {
		line syncApplyFolderReport
		want syncApplyFolderReport
	}{
		"applied": {
			line: syncApplyFolderReport{Verdict: verdictApplied, Detail: "would push and publish", Units: []syncApplyUnitReport{{Action: string(applyActionUpdate)}}},
			want: syncApplyFolderReport{Verdict: verdictUnknown, Reason: syncReasonLookupFailed, Detail: "the forecast failed", Units: []syncApplyUnitReport{{Action: string(applyActionUpdate)}}}},
		"the proposer's own draft": {
			line: syncApplyFolderReport{Verdict: verdictRefused, Reason: syncReasonDraftOpen, Detail: "a draft is open", Units: []syncApplyUnitReport{own}},
			want: syncApplyFolderReport{Verdict: verdictUnknown, Reason: syncReasonLookupFailed, Detail: "the forecast failed", Units: []syncApplyUnitReport{own}}},
		"already unknown for another reason": {
			line: syncApplyFolderReport{Verdict: verdictUnknown, Reason: syncReasonUnreadable, Detail: "live could not be read", Units: []syncApplyUnitReport{{Action: string(applyActionUpdate)}}},
			want: syncApplyFolderReport{Verdict: verdictUnknown, Reason: syncReasonUnreadable, Detail: "live could not be read; the forecast failed", Units: []syncApplyUnitReport{{Action: string(applyActionUpdate)}}}},
	} {
		t.Run(name, func(t *testing.T) {
			line := c.line
			unknownFolderRoles(&line, syncReasonLookupFailed, "the forecast failed")
			if !reflect.DeepEqual(line, c.want) {
				t.Fatalf("line %+v, want %+v", line, c.want)
			}
		})
	}
}

// A live list the dry run can't read is taken as listing nothing: every
// declared entry is shown, since the click lets a unit give fewer roles than
// the plan shows, never more.
func TestDryRunShowsEveryFolderRoleItCannotCompare(t *testing.T) {
	fx := automationIdempotenceFixture(t)
	f := fx.automation
	f.folderNames = map[string]string{"folder-reports": "Reports"}
	f.rows["job-1"].AllowedFolders = []api.FolderListEntry{{FolderID: "folder-reports", Role: api.FolderRoleAdd}}
	writeLocal(t, fx.root, "nightly.json", `{"cronExpr": "0 3 * * *", "allowedFolders": [{"folder": "Reports", "role": "add"}]}`)
	f.failList = 500
	out, _ := runCLI(t, fx.tree, "sync", "apply", "--stack", "prod", "--dry-run", "--allow-create", "--json")
	line := applyFolderLine(t, applyReportOf(t, out), filepath.Base(fx.root))
	want := []syncFolderRole{{Folder: "Reports", Feature: "collection-1", Role: api.FolderRoleAdd}}
	if len(line.Units) != 1 || !reflect.DeepEqual(line.Units[0].FolderRoles, want) {
		t.Fatalf("units %+v, want nightly.json giving %+v", line.Units, want)
	}
}

// An automation folder whose files can't be read, or a written file that
// can't be parsed, leaves its line unknown, naming why: nothing can say which
// Folder roles it gives.
func TestAutomationFolderRolesOfAnUnreadableFileAreUnknown(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "nightly.json"), []byte(`{"cronExpr": `), 0o644); err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct {
		root, want string
	}{
		"a file that does not parse":  {root, "nightly.json can't be read as an automation"},
		"a folder that can't be read": {filepath.Join(root, "missing"), "could not read the automation files"},
	} {
		t.Run(name, func(t *testing.T) {
			plan := &plannedFolder{
				line: syncApplyFolderReport{Verdict: verdictApplied, Units: []syncApplyUnitReport{{Path: "nightly.json", Action: string(applyActionCreate)}}},
				f:    &folder{Root: c.root, Kind: wfdir.AutomationKind},
			}
			noteAutomationFolderRoles(context.Background(), plan)
			if line := plan.line; line.Verdict != verdictUnknown || line.Reason != syncReasonUnreadable || !strings.Contains(line.Detail, c.want) {
				t.Fatalf("line %+v, want unknown %s saying %q", line, syncReasonUnreadable, c.want)
			}
		})
	}
}

// An Agent's Folder roles are each entry of its file's list the live Agent's
// does not cover, add covering read, as an automation's: a new Agent gives
// every entry, and one holding add on Reports whose file keeps read there
// gives only its new read of Inbox. The comparison and the roles read the
// live Agent once between them, so they can't disagree about it.
func TestDryRunNamesTheFolderRolesAnAgentGives(t *testing.T) {
	f := newFakeAgentInstance(t)
	signInAgent(t, f)
	yes := true
	f.decide = &yes
	f.folders = map[string]string{"Inbox": "fld-inbox", "Reports": "fld-reports"}
	f.AddAgent(&api.Agent{ID: agentTriageID, Name: "triage", Prompt: "Hi.\n",
		AllowedFolders: []api.FolderListEntry{{Folder: "Reports", FolderID: "fld-reports", Role: api.FolderRoleAdd}}})
	root := agentFolder(t, f, map[string]string{
		"triage.json": `{"allowedFolders": [{"folder": "Reports", "role": "read"}, {"folder": "Inbox", "role": "read"}]}`, "triage.md": "Hi.\n",
		"intake.json": `{"allowedFolders": [{"folder": "Inbox", "role": "read"}]}`, "intake.md": "Hi.\n",
	}, map[string]string{"triage.json": agentTriageID}, map[string]string{"triage.json": anchoredAt(baseTime)}, nil, nil)
	var reads atomic.Int64
	f.hook.route = func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method == http.MethodGet && r.URL.Path == "/api/v2/agent/"+agentTriageID {
			reads.Add(1)
		}
		return false
	}

	report := dryRunAgents(t, root, "--allow-create")
	if len(report.Folders) != 1 || report.Folders[0].Verdict != verdictApplied {
		t.Fatalf("the dry run: %+v", report.Folders)
	}
	if n := reads.Load(); n != 1 {
		t.Errorf("the dry run read Agent %s %d times, want once", agentTriageID, n)
	}
	inbox := []syncFolderRole{{Folder: "Inbox", Feature: "collection-1", Role: api.FolderRoleRead}}
	want := map[string][]syncFolderRole{"triage.json": inbox, "intake.json": inbox}
	for _, u := range report.Folders[0].Units {
		if !reflect.DeepEqual(u.FolderRoles, want[u.Path]) {
			t.Errorf("%s (%s) gives %+v, want %+v", u.Path, u.Action, u.FolderRoles, want[u.Path])
		}
		delete(want, u.Path)
	}
	if len(want) != 0 {
		t.Fatalf("units %+v lack %v", report.Folders[0].Units, want)
	}
}

// A live Agent that can't be read leaves its folder's line unknown, naming
// why, rather than showing every entry: propose and the click each read it,
// so a guess on one side would refuse on the other with a misleading
// difference in roles.
func TestAgentFolderRolesOfAnUnreadableAgentAreUnknown(t *testing.T) {
	f := newFakeAgentInstance(t)
	signInAgent(t, f)
	yes := true
	f.decide = &yes
	f.folders = map[string]string{"Inbox": "fld-inbox"}
	f.AddAgent(&api.Agent{ID: agentTriageID, Name: "triage", Prompt: "Hi.\n"})
	root := agentFolder(t, f, map[string]string{
		"triage.json": `{"allowedFolders": [{"folder": "Inbox", "role": "read"}]}`, "triage.md": "Hi.\n",
	}, map[string]string{"triage.json": agentTriageID}, map[string]string{"triage.json": anchoredAt(baseTime)}, nil, nil)
	f.hook.route = func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method != http.MethodGet || r.URL.Path != "/api/v2/agent/"+agentTriageID {
			return false
		}
		http.Error(w, `{"error":"unavailable"}`, http.StatusServiceUnavailable)
		return true
	}

	report := dryRunAgents(t, root)
	if len(report.Folders) != 1 {
		t.Fatalf("the dry run: %+v", report.Folders)
	}
	line := report.Folders[0]
	if line.Verdict != verdictUnknown || line.Reason != syncReasonLookupFailed ||
		!strings.Contains(line.Detail, "could not read Agent "+agentTriageID) || !strings.Contains(line.Detail, "triage.json") {
		t.Fatalf("line %+v, want unknown %s naming the Agent it could not read", line, syncReasonLookupFailed)
	}
}
