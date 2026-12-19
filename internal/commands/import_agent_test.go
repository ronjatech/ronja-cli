package commands

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ronjatech/ronja-cli/internal/api"
	"github.com/ronjatech/ronja-cli/internal/markers"
	"github.com/ronjatech/ronja-cli/internal/wfdir"
)

// agentImportFixture is the import fixture with two Agents — Triage naming
// Helper, a table and its own feature — and an automation that runs Triage.
func agentImportFixture(t *testing.T) *fakeImportInstance {
	t.Helper()
	f := importFixture(t)
	f.agents.folders = map[string]string{"Inbox": "fld-inbox"}
	f.agents.AddAgent(&api.Agent{ID: agentTriageID, FeatureID: importFeature, Name: "Triage", Prompt: "File the inbox.\n",
		Concurrency: "skip", ApprovedTools: []string{"queryRonja"},
		AllowedFolders: []api.FolderListEntry{{Folder: "Inbox", FolderID: "fld-inbox", Role: api.FolderRoleRead}},
		References: []api.AgentReference{
			{ResourceID: "table-orders-clean", ResourceKind: "model"},
			{ResourceID: agentOtherID, ResourceKind: "agent"},
			{ResourceID: importFeature, ResourceKind: "feature"},
		}})
	f.agents.AddAgent(&api.Agent{ID: agentOtherID, FeatureID: importFeature, Name: "Helper", Prompt: "Help.\n"})
	f.auto.AddAutomation(&api.Automation{ID: "sjob-weekly", FeatureID: importFeature, Name: "weekly",
		TriggerKind: api.TriggerKindCron, CronExpr: "0 9 * * 1", Timezone: "UTC", Enabled: true,
		Action: &api.AutomationAction{ID: "act-w", ScheduledJobID: "sjob-weekly", Kind: api.ActionKindSavedAgent,
			Config: api.AutomationActionConfig{AgentID: agentTriageID}}})

	sales := func(kind, id, name, pos, dir, field string) api.ReferencePosition {
		return api.ReferencePosition{TargetKind: kind, TargetID: id, Readable: true, TargetName: name,
			TargetFeatureID: importFeature, Position: pos, Direction: dir, Field: field}
	}
	f.inv.add(importFeature, api.ReferenceResource{Kind: "agent", ID: agentTriageID, Name: "Triage", References: []api.ReferencePosition{
		sales("table", "table-orders-clean", "orders_clean", api.RefPosAgentReference, api.RefDirReadWrite, "references[0]"),
		sales("agent", agentOtherID, "Helper", api.RefPosAgentReference, api.RefDirRun, "references[1]"),
		sales("feature", importFeature, "Sales", api.RefPosAgentReference, api.RefDirReadWrite, "references[2]"),
	}})
	f.inv.add(importFeature, api.ReferenceResource{Kind: "agent", ID: agentOtherID, Name: "Helper"})
	f.inv.add(importFeature, api.ReferenceResource{Kind: "automation", ID: "sjob-weekly", Name: "weekly", References: []api.ReferencePosition{
		sales("agent", agentTriageID, "Triage", api.RefPosAutomationAction, api.RefDirRun, "action.agentID"),
	}})
	return f
}

// TestImportWritesAgentsNamedByPathAndAddress: the import writes each Agent as
// its two files, names a sibling Agent by its file, its own feature as
// "@feature", and gives an automation that runs one an address dependency
// into the Agent folder — and an apply of the tree writes nothing.
func TestImportWritesAgentsNamedByPathAndAddress(t *testing.T) {
	f := agentImportFixture(t)
	dir, report := runImport(t, f)

	triage := readFile(t, filepath.Join(dir, "agents/sales/triage.json"))
	for _, want := range []string{`"name": "Triage"`, `"concurrency": "skip"`, `"ref": "helper.json"`, `"ref": "@feature"`, `"ref": "orders_clean"`, `"folder": "Inbox"`} {
		if !strings.Contains(triage, want) {
			t.Fatalf("triage.json does not hold %s:\n%s", want, triage)
		}
	}
	if got := readFile(t, filepath.Join(dir, "agents/sales/triage.md")); got != "File the inbox.\n" {
		t.Fatalf("triage.md = %q", got)
	}
	agents := loadAnyManifest(t, filepath.Join(dir, "agents/sales"))
	assertDeps(t, "agents", agents.Dependencies, map[string]wfdir.Dependency{
		"orders_clean": {Kind: markers.KindTable, Write: true},
	})

	auto := loadAnyManifest(t, filepath.Join(dir, "automations/sales"))
	if dep := auto.Dependencies["triage"]; dep.Kind != markers.KindAgent || dep.From != "../../agents/sales" || dep.Address != "triage.json" {
		t.Fatalf("the automation names Triage as %+v, want an address into the Agent folder", dep)
	}
	if weekly := readFile(t, filepath.Join(dir, "automations/sales/weekly.json")); !strings.Contains(weekly, `"agentID": "triage"`) {
		t.Fatalf("weekly.json does not run Triage by address:\n%s", weekly)
	}
	claimed := 0
	for _, c := range report.Claims {
		if c.Kind == "agent" && c.Outcome == api.ManagedOutcomeClaimed {
			claimed++
		}
	}
	if claimed != 2 {
		t.Fatalf("claimed %d Agents, want 2: %+v", claimed, report.Claims)
	}

	f.resetRequests()
	apply, err := runCLI(t, dir, "sync", "apply", "--stack", "main", "--json")
	if err != nil {
		t.Fatalf("sync apply: %v\n%s", err, apply)
	}
	if writes := f.writes(); len(writes) != 0 {
		t.Fatalf("the first apply of an imported tree with Agents sent %v\n%s", writes, apply)
	}
}

// TestImportNotesAWorkflowAndAnAgentThatNameEachOther: a workflow and an Agent
// running each other are noted, since a fresh stack cannot deploy both in one
// run; two workflows naming each other are not (they deploy in two passes).
func TestImportNotesAWorkflowAndAnAgentThatNameEachOther(t *testing.T) {
	imp := &featureImport{
		folders: []*importFolder{
			{Kind: wfdir.WorkflowKind, Rel: "workflows/report"},
			{Kind: wfdir.WorkflowKind, Rel: "workflows/digest"},
			{Kind: wfdir.AgentKind, Rel: "agents/sales"},
		},
		addresses: []importAddress{
			{Folder: "workflows/report", From: "../../agents/sales", Address: "triage.json"},
			{Folder: "agents/sales", From: "../../workflows/report"},
			{Folder: "workflows/report", From: "../digest"},
			{Folder: "workflows/digest", From: "../report"},
		},
	}
	notes := imp.circleNotes()
	if len(notes) != 1 || !strings.HasPrefix(notes[0], "agents/sales and workflows/report name each other") ||
		!strings.Contains(notes[0], "remove one of the references for its first deploy") {
		t.Fatalf("notes = %q", notes)
	}
}

// TestImportLeavesAgentsOutOnAServerThatDoesNotManageThem: a server whose
// GET /managed names no kinds is older than Agent folders, so the import
// writes none, says why, and refuses --only naming one.
func TestImportLeavesAgentsOutOnAServerThatDoesNotManageThem(t *testing.T) {
	f := agentImportFixture(t)
	f.managed.noKinds = true
	dir, report := runImport(t, f)
	if _, err := os.Stat(filepath.Join(dir, "agents")); !os.IsNotExist(err) {
		t.Fatalf("the import wrote an Agent folder: %v", err)
	}
	skipped := 0
	for _, s := range report.NotImported {
		if s.Kind == "agent" && strings.Contains(s.Reason, "older than this ronja") {
			skipped++
		}
	}
	if skipped != 2 {
		t.Fatalf("not imported %+v, want both Agents with the older-server reason", report.NotImported)
	}

	out, err := runCLI(t, t.TempDir(), "import", "feature", filepath.Join(t.TempDir(), "repo"), "--stack", "main", "--only", agentOtherID)
	if err == nil || !strings.Contains(out+err.Error(), "older than this ronja") {
		t.Fatalf("--only an Agent on an older server was not refused: %v\n%s", err, out)
	}
}

// TestImportWritesAutomationAndAgentTags: an imported automation's and Agent's
// file lists the tags read once at import, and the lock records exactly those,
// so status reads clean and deleting a name is a removal; a row with no tags
// gets no key; one whose tags could not be read gets no key, a note and no
// record, as a clone does.
func TestImportWritesAutomationAndAgentTags(t *testing.T) {
	for _, k := range []struct {
		name, target, folder, path string
		kind                       wfdir.Kind
	}{
		{"automation", api.TagTargetAutomation + "/sjob-weekly", "automations/sales", "weekly.json", wfdir.AutomationKind},
		{"Agent", api.TagTargetAgent + "/" + agentTriageID, "agents/sales", "triage.json", wfdir.AgentKind},
	} {
		id := strings.SplitN(k.target, "/", 2)[1]
		recorded := func(t *testing.T, dir string) []wfdir.AppliedTag {
			t.Helper()
			lock, err := wfdir.LoadLock(filepath.Join(dir, k.folder))
			if err != nil {
				t.Fatal(err)
			}
			return lock.TagsApplied("main", k.kind, k.path, id)
		}
		t.Run(k.name+" tagged", func(t *testing.T) {
			f := agentImportFixture(t)
			f.tags.tagInWebApp(k.target, "Quarterly")
			dir, _ := runImport(t, f)
			if body := readFile(t, dir, k.folder, k.path); !strings.Contains(body, `"tags": [`) || !strings.Contains(body, `"Quarterly"`) {
				t.Fatalf("%s lists no tags:\n%s", k.path, body)
			}
			if got := recorded(t, dir); len(got) != 1 || got[0].Name != "Quarterly" {
				t.Fatalf("the lock records %+v, want Quarterly", got)
			}
			if out := statusOf(dir, "sync", "status", "--stack", "main")(t); strings.Contains(out, "Quarterly") {
				t.Fatalf("status after the import names the tag:\n%s", out)
			}
			body := readFile(t, dir, k.folder, k.path)
			writeLocal(t, filepath.Join(dir, k.folder), k.path, strings.Replace(body, `"Quarterly"`, ``, 1))
			if out := statusOf(dir, "sync", "status", "--stack", "main")(t); !strings.Contains(out, "−Quarterly") {
				t.Fatalf("status does not remove a tag deleted from the list:\n%s", out)
			}
		})
		t.Run(k.name+" untagged", func(t *testing.T) {
			dir, _ := runImport(t, agentImportFixture(t))
			if body := readFile(t, dir, k.folder, k.path); strings.Contains(body, `"tags"`) {
				t.Fatalf("%s of a row with no tags has a key:\n%s", k.path, body)
			}
		})
		t.Run(k.name+" unread", func(t *testing.T) {
			f := agentImportFixture(t)
			f.tags.tagInWebApp(k.target, "Quarterly")
			f.fail["GET /api/v2/tag/of/"+k.target] = http.StatusInternalServerError
			var dir string
			stderr := captureStderr(t, func() { dir, _ = runImport(t, f) })
			if body := readFile(t, dir, k.folder, k.path); strings.Contains(body, `"tags"`) {
				t.Fatalf("%s has a key though its tags could not be read:\n%s", k.path, body)
			}
			if !strings.Contains(stderr, "could not be read") || !strings.Contains(stderr, id) {
				t.Fatalf("no note names the unread tags:\n%s", stderr)
			}
			if got := recorded(t, dir); got != nil {
				t.Fatalf("the lock records %+v for tags it never read", got)
			}
		})
	}
}
