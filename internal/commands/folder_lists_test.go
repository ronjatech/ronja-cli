package commands

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/ronjatech/ronja-cli/internal/api"
	"github.com/ronjatech/ronja-cli/internal/wfdir"
)

// resolveFolders is the server's resolve of a Folder list at save
// (rfolder.ResolveMachineFoldersTx): each entry's folder, a name case folded
// or an id, to the Folder's id, refused naming the entry when none has it.
// The row stores the ids alone.
func (f *fakeAutomationInstance) resolveFolders(w http.ResponseWriter, in []api.FolderListEntry) ([]api.FolderListEntry, bool) {
	if in == nil {
		return nil, true
	}
	out := []api.FolderListEntry{}
	for _, e := range in {
		id := ""
		for folderID, name := range f.folderNames {
			if e.Folder == folderID || strings.EqualFold(e.Folder, name) {
				id = folderID
			}
		}
		if id == "" {
			http.Error(w, fmt.Sprintf(`{"error":%q}`, fmt.Sprintf("allowedFolders: %q names a folder that does not exist yet", e.Folder)), http.StatusBadRequest)
			return nil, false
		}
		out = append(out, api.FolderListEntry{FolderID: id, Role: e.Role})
	}
	return out, true
}

// namedFolders is a stored list as a read answers it: each id named again by
// its Folder's name now (MachineFoldersForReader).
func (f *fakeAutomationInstance) namedFolders(list []api.FolderListEntry) []api.FolderListEntry {
	if list == nil {
		return nil
	}
	out := make([]api.FolderListEntry, len(list))
	for i, e := range list {
		out[i] = api.FolderListEntry{Folder: f.folderNames[e.FolderID], FolderID: e.FolderID, Role: e.Role}
	}
	return out
}

// fakeAppFolders is an app's list as the fake stores and reads it: as sent,
// with an id for each name.
func fakeAppFolders(in []api.FolderListEntry) []api.FolderListEntry {
	if in == nil {
		return nil
	}
	out := make([]api.FolderListEntry, len(in))
	for i, e := range in {
		out[i] = e
		if out[i].FolderID == "" {
			out[i].FolderID = "folder-" + strings.ToLower(e.Folder)
		}
	}
	return out
}

// A pull writes an automation's Folder list by the names the read gives, a
// push of the pulled file then writes nothing, and the grants stay as they
// were. A Folder renamed since the file was written is not followed: the push
// sends the name the file says, and the server's refusal names the entry.
func TestAutomationFolderListRoundTripsThroughPull(t *testing.T) {
	inCleanGit(t)
	fx := automationIdempotenceFixture(t)
	f := fx.automation
	f.folderNames = map[string]string{"folder-reports": "Reports"}
	f.rows["job-1"].AllowedFolders = []api.FolderListEntry{{FolderID: "folder-reports", Role: api.FolderRoleAdd}}
	adoptFixture(t, fx)
	if code, line, _, out := applyOnce(t, fx); code != syncExitClean {
		t.Fatalf("first apply: exit %d %+v\n%s", code, line, out)
	}
	if err := os.Remove(filepath.Join(fx.root, "nightly.json")); err != nil {
		t.Fatal(err)
	}
	if out, err := runCLI(t, fx.root, "automation", "pull"); err != nil {
		t.Fatalf("pull: %v\n%s", err, out)
	}
	pulled, err := parseAutomationFile("nightly.json", readFile(t, fx.root, "nightly.json"))
	if err != nil {
		t.Fatal(err)
	}
	if want := []folderEntry{{Folder: "Reports", Role: api.FolderRoleAdd}}; pulled.AllowedFolders == nil || !reflect.DeepEqual(*pulled.AllowedFolders, want) {
		t.Fatalf("the pulled file's allowedFolders = %+v, want %+v", pulled.AllowedFolders, want)
	}
	if code, line, writes, out := applyOnce(t, fx); code != syncExitClean || len(writes) != 0 {
		t.Fatalf("apply after the pull: exit %d %+v %v\n%s", code, line, writes, out)
	}
	if got := f.RowOf("job-1").AllowedFolders; !reflect.DeepEqual(got, []api.FolderListEntry{{FolderID: "folder-reports", Role: api.FolderRoleAdd}}) {
		t.Fatalf("the row's list after the round trip = %+v", got)
	}

	f.mu.Lock()
	f.folderNames["folder-reports"] = "Reports 2026"
	f.mu.Unlock()
	code, line, _, out := applyOnce(t, fx)
	if code == syncExitClean || !strings.Contains(out, `allowedFolders: \"Reports\" names a folder that does not exist yet`) {
		t.Fatalf("a push naming a renamed Folder: exit %d %+v\n%s", code, line, out)
	}
	if got := f.RowOf("job-1").AllowedFolders; !reflect.DeepEqual(got, []api.FolderListEntry{{FolderID: "folder-reports", Role: api.FolderRoleAdd}}) {
		t.Fatalf("the refused push changed the row's list: %+v", got)
	}
}

// A pull that can only write a Folder by its id, since the read names it
// not, says so: the file then deploys that entry to this organization only.
func TestAPullWritingAFolderByItsIDWarns(t *testing.T) {
	inCleanGit(t)
	fx := automationIdempotenceFixture(t)
	f := fx.automation
	f.rows["job-1"].AllowedFolders = []api.FolderListEntry{{FolderID: "folder-secret", Role: api.FolderRoleRead}}
	adoptFixture(t, fx)
	if err := os.Remove(filepath.Join(fx.root, "nightly.json")); err != nil {
		t.Fatal(err)
	}
	var out string
	var err error
	said := captureStderr(t, func() { out, err = runCLI(t, fx.root, "automation", "pull") })
	if err != nil {
		t.Fatalf("pull: %v\n%s", err, out)
	}
	if !strings.Contains(said, "allowedFolders names folder-secret by its id") || !strings.Contains(said, "this organization only") {
		t.Fatalf("the pull said\n%s\nwant a warning naming folder-secret by its id", said)
	}
	if !strings.Contains(readFile(t, fx.root, "nightly.json"), `"folder-secret"`) {
		t.Fatalf("the pulled file:\n%s", readFile(t, fx.root, "nightly.json"))
	}
}

// A file without allowedFolders does not manage the list: a push sends no
// such key and the row keeps its Folders. That body is the one an older ronja,
// whose patch type has no such field, sends.
func TestAutomationFileWithoutAFolderListKeepsTheRows(t *testing.T) {
	fx := automationIdempotenceFixture(t)
	f := fx.automation
	f.folderNames = map[string]string{"folder-reports": "Reports"}
	kept := []api.FolderListEntry{{FolderID: "folder-reports", Role: api.FolderRoleAdd}}
	f.rows["job-1"].AllowedFolders = kept
	fx.edit(t)
	if code, line, _, out := applyOnce(t, fx); code != syncExitClean || !fx.deployed() {
		t.Fatalf("apply of a schedule change: exit %d %+v\n%s", code, line, out)
	}
	if len(f.updates) != 1 {
		t.Fatalf("updates = %+v, want the one", f.updates)
	}
	if _, sent := f.updates[0].Body["allowedFolders"]; sent {
		t.Fatalf("a file without allowedFolders sent one: %v", f.updates[0].Body)
	}
	if got := f.RowOf("job-1").AllowedFolders; !reflect.DeepEqual(got, kept) {
		t.Fatalf("the row's list = %+v, want it kept", got)
	}
	cron := "0 3 * * *"
	body, err := json.Marshal(api.AutomationPatch{CronExpr: &cron})
	if err != nil || strings.Contains(string(body), "allowedFolders") {
		t.Fatalf("a patch that leaves the list alone: %s (%v)", body, err)
	}
}

// An automation file's `"allowedFolders": []` manages the list as empty: the
// push sends the empty list, which clears the row's, where an absent key
// would keep it.
func TestAutomationFileWithAnEmptyFolderListClearsTheRows(t *testing.T) {
	fx := automationIdempotenceFixture(t)
	f := fx.automation
	f.folderNames = map[string]string{"folder-reports": "Reports"}
	f.rows["job-1"].AllowedFolders = []api.FolderListEntry{{FolderID: "folder-reports", Role: api.FolderRoleAdd}}
	writeLocal(t, fx.root, "nightly.json", `{"cronExpr": "0 2 * * *", "allowedFolders": []}`)
	if code, line, _, out := applyOnce(t, fx); code != syncExitClean {
		t.Fatalf("apply of an emptied list: exit %d %+v\n%s", code, line, out)
	}
	if len(f.updates) != 1 || string(f.updates[0].Body["allowedFolders"]) != "[]" {
		t.Fatalf("updates = %+v, want the one sending allowedFolders []", f.updates)
	}
	if got := f.RowOf("job-1").AllowedFolders; len(got) != 0 {
		t.Fatalf("the row's list = %+v, want it cleared", got)
	}
}

// A data app's `"allowedFolders": []` patches the row's list to empty, and
// says so as the change it is.
func TestAppManifestWithAnEmptyFolderListClearsTheRows(t *testing.T) {
	row := &api.DataApp{AllowedFolders: []api.FolderListEntry{{Folder: "Uploads", FolderID: "folder-u", Role: api.FolderRoleUpload}}}
	m := &wfdir.Manifest{Kind: wfdir.KindDataApp, AllowedFolders: &[]wfdir.FolderEntry{}}
	p := appSettingsPatch(m, row)
	body, err := json.Marshal(p)
	if err != nil || p.AllowedFolders == nil || !strings.Contains(string(body), `"allowedFolders":[]`) {
		t.Fatalf("an emptied list patched %s (%v)", body, err)
	}
	if got := appSettingsChanges(p, row); !reflect.DeepEqual(got, []string{"Folders: − upload Uploads"}) {
		t.Fatalf("the change reads %q", got)
	}
}

// The dry run names the Folder roles each unit gives beside live, as the file
// names them: an entry the live list covers (add covers read, a name case
// folded) gives nothing, and a create gives every entry. A name is read in the
// stack's feature; an address says its own.
func TestDryRunNamesTheFolderRolesAUnitGives(t *testing.T) {
	fx := automationIdempotenceFixture(t)
	f := fx.automation
	f.folderNames = map[string]string{"folder-inbox": "Inbox", "folder-reports": "Reports"}
	f.rows["job-1"].AllowedFolders = []api.FolderListEntry{{FolderID: "folder-inbox", Role: api.FolderRoleAdd}}
	writeLocal(t, fx.root, "nightly.json", `{"cronExpr": "0 2 * * *", "allowedFolders": [
		{"folder": "inbox", "role": "read"}, {"folder": "Reports", "role": "add"}, {"folder": "Sales:/", "role": "read"}]}`)
	writeLocal(t, fx.root, "weekly.json", `{"cronExpr": "0 4 * * 1", "allowedFolders": [{"folder": "Reports", "role": "read"}]}`)
	out, err := runCLI(t, fx.tree, "sync", "apply", "--stack", "prod", "--dry-run", "--allow-create", "--json")
	if err != nil {
		t.Fatalf("dry run: %v\n%s", err, out)
	}
	line := applyFolderLine(t, applyReportOf(t, out), filepath.Base(fx.root))
	want := map[string][]syncFolderRole{
		"nightly.json": {{Folder: "Reports", Feature: "collection-1", Role: api.FolderRoleAdd}, {Folder: "Sales:/", Role: api.FolderRoleRead}},
		"weekly.json":  {{Folder: "Reports", Feature: "collection-1", Role: api.FolderRoleRead}},
	}
	for _, u := range line.Units {
		if !reflect.DeepEqual(u.FolderRoles, want[u.Path]) {
			t.Errorf("%s (%s) gives %+v, want %+v", u.Path, u.Action, u.FolderRoles, want[u.Path])
		}
		delete(want, u.Path)
	}
	if len(want) != 0 {
		t.Fatalf("units %+v lack %v", line.Units, want)
	}
}

// An app's Folder list is a setting its folder manages on its own: absent,
// the push leaves the row's alone; declared, it is compared as a set by the
// names the read gives, and sent whole when it differs.
func TestAppFolderListIsASettingOfItsOwn(t *testing.T) {
	row := &api.DataApp{AllowedFolders: []api.FolderListEntry{{Folder: "Uploads", FolderID: "folder-u", Role: api.FolderRoleUpload}}}
	m := &wfdir.Manifest{Kind: wfdir.KindDataApp}
	if p := appSettingsPatch(m, row); !p.Empty() {
		t.Fatalf("a manifest without allowedFolders patched %+v", p)
	}
	m.AllowedFolders = &[]wfdir.FolderEntry{{Folder: "uploads", Role: api.FolderRoleUpload}}
	if p := appSettingsPatch(m, row); !p.Empty() {
		t.Fatalf("the same list, case folded, patched %+v", p)
	}
	m.AllowedFolders = &[]wfdir.FolderEntry{{Folder: "Uploads", Role: api.FolderRoleRead}}
	p := appSettingsPatch(m, row)
	if p.AllowedFolders == nil || !reflect.DeepEqual(*p.AllowedFolders, []api.FolderListEntry{{Folder: "Uploads", Role: api.FolderRoleRead}}) {
		t.Fatalf("a changed list patched %+v", p.AllowedFolders)
	}
	if got := appSettingsChanges(p, row); !reflect.DeepEqual(got, []string{"Folders: + read Uploads, − upload Uploads"}) {
		t.Fatalf("the change reads %q", got)
	}
	body, err := json.Marshal(api.DataAppPatch{})
	if err != nil || strings.Contains(string(body), "allowedFolders") {
		t.Fatalf("a patch that leaves the list alone: %s (%v)", body, err)
	}

	// A list changed in Ronja since the last sync is drift, not overwritten;
	// a rename of a Folder on it is not.
	baseline := &wfdir.InstanceState{AllowedFolders: &[]api.FolderListEntry{{Folder: "Uploads", FolderID: "folder-u", Role: api.FolderRoleUpload}}}
	renamed := &api.DataApp{AllowedFolders: []api.FolderListEntry{{Folder: "Uploads 2026", FolderID: "folder-u", Role: api.FolderRoleUpload}}}
	if drift := appSettingsDriftOf(baseline, renamed, appSettingsPatch(m, renamed)); len(drift) != 0 {
		t.Fatalf("a renamed Folder read as drift: %+v", drift)
	}
	moved := &api.DataApp{AllowedFolders: []api.FolderListEntry{{Folder: "Inbox", FolderID: "folder-i", Role: api.FolderRoleRead}}}
	if drift := appSettingsDriftOf(baseline, moved, appSettingsPatch(m, moved)); len(drift) != 1 || drift[0].Field != "Folders" ||
		drift[0].Baseline != "upload Uploads" || drift[0].Remote != "read Inbox" {
		t.Fatalf("a list changed in Ronja: %+v", drift)
	}
}

// A data app's Folder list needs format 11, which a save stamps and a hand
// edit must declare, so an older ronja refuses the folder rather than
// deploying the app without its Folders; and it holds an app's roles only.
func TestAppManifestFolderListNeedsItsFormatVersion(t *testing.T) {
	root := t.TempDir()
	m := &wfdir.Manifest{Kind: wfdir.KindDataApp, Title: "Board", Entrypoint: "App.tsx"}
	m.AllowedFolders = &[]wfdir.FolderEntry{{Folder: "Uploads", Role: api.FolderRoleUpload}}
	if err := wfdir.SaveManifest(root, m); err != nil {
		t.Fatal(err)
	}
	if raw := readFile(t, root, wfdir.ManifestName); !strings.Contains(raw, `"formatVersion": 11`) {
		t.Fatalf("a manifest with a Folder list was saved as\n%s", raw)
	}
	m.FormatVersion = 10
	if err := m.CheckDeclarations(); err == nil || !strings.Contains(err.Error(), `set "formatVersion": 11`) {
		t.Fatalf("a Folder list below 11: %v", err)
	}
	for name, body := range map[string]string{
		"an automation's role": `{"kind":"dataapp","formatVersion":11,"title":"x","entrypoint":"App.tsx","allowedFolders":[{"folder":"Uploads","role":"add"}],"instances":[]}`,
		"a workflow's list":    `{"kind":"workflow","formatVersion":11,"title":"x","entrypoint":"main.py","allowedFolders":[],"instances":[]}`,
	} {
		dir := t.TempDir()
		writeLocal(t, dir, wfdir.ManifestName, body)
		kind := wfdir.DataAppKind
		if strings.Contains(body, `"workflow"`) {
			kind = wfdir.WorkflowKind
		}
		if _, err := wfdir.LoadManifest(dir, kind); err == nil || !strings.Contains(err.Error(), "allowedFolders") {
			t.Errorf("%s: %v, want a refusal naming allowedFolders", name, err)
		}
	}
}

// An app's pull writes the list it manages by the names the live read gives,
// and a push of it then writes nothing.
func TestAppFolderListPulls(t *testing.T) {
	fx := appIdempotenceFixture(t)
	app := fx.app.apps["app-1"]
	pullCycle(t, fx, []string{"app", "pull"}, func(t *testing.T) {
		m := loadAnyManifest(t, fx.root)
		m.SetAllowedFolders(nil)
		if err := wfdir.SaveManifest(fx.root, m); err != nil {
			t.Fatal(err)
		}
	}, func(t *testing.T) {
		fx.draftKind.webPublish("live\n")
		app.AllowedFolders = []api.FolderListEntry{{Folder: "Uploads", FolderID: "folder-uploads", Role: api.FolderRoleUpload}}
	}, false)
	m := loadAnyManifest(t, fx.root)
	if want := []wfdir.FolderEntry{{Folder: "Uploads", Role: api.FolderRoleUpload}}; m.AllowedFolders == nil || !reflect.DeepEqual(*m.AllowedFolders, want) {
		t.Fatalf("the pulled manifest's allowedFolders = %+v, want %+v", m.AllowedFolders, want)
	}
	if code, line, writes, out := applyOnce(t, fx); code != syncExitClean || len(writes) != 0 {
		t.Fatalf("apply after the pull: exit %d %+v %v\n%s", code, line, writes, out)
	}
}

// An instance older than the Folder list reads automations with no
// allowedFolders key, and would drop one sent to it without a word: a file
// declaring a list is unknown in the dry run and refused by the apply, which
// writes nothing, and a pull keeps the file's list rather than rewrite it to
// none, saying it can't record the file as live.
func TestAnInstanceWithoutFolderListsNeverDropsTheFilesList(t *testing.T) {
	inCleanGit(t)
	fx := automationIdempotenceFixture(t)
	f := fx.automation
	f.folderNames = map[string]string{"folder-reports": "Reports"}
	adoptFixture(t, fx)
	if code, line, _, out := applyOnce(t, fx); code != syncExitClean {
		t.Fatalf("first apply: exit %d %+v\n%s", code, line, out)
	}
	f.mu.Lock()
	f.noFolderLists = true
	f.mu.Unlock()
	const declared = `{"cronExpr": "0 2 * * *", "allowedFolders": [{"folder": "Reports", "role": "add"}]}`
	writeLocal(t, fx.root, "nightly.json", declared)
	const refusal = "doesn't keep an automation's Folder list yet"

	out, _ := runCLI(t, fx.tree, "sync", "apply", "--stack", "prod", "--dry-run", "--json")
	if line := applyFolderLine(t, applyReportOf(t, out), filepath.Base(fx.root)); line.Verdict != verdictUnknown || line.Reason != syncReasonNoFolderRoles || !strings.Contains(line.Detail, refusal) {
		t.Fatalf("the dry run's line %+v, want unknown %s saying %q", line, syncReasonNoFolderRoles, refusal)
	}
	code, line, writes, out := applyOnce(t, fx)
	if code == syncExitClean || len(writes) != 0 || !strings.Contains(out, refusal) {
		t.Fatalf("the apply: exit %d, writes %v, line %+v, want refused saying %q, writing nothing\n%s", code, writes, line, refusal, out)
	}
	if out, err := runCLI(t, fx.root, "automation", "pull"); err == nil || !strings.Contains(err.Error(), refusal) {
		t.Fatalf("pull: %v, want it to say it can't record a list the instance would drop\n%s", err, out)
	}
	pulled, err := parseAutomationFile("nightly.json", readFile(t, fx.root, "nightly.json"))
	if err != nil {
		t.Fatal(err)
	}
	if want := []folderEntry{{Folder: "Reports", Role: api.FolderRoleAdd}}; pulled.AllowedFolders == nil || !reflect.DeepEqual(*pulled.AllowedFolders, want) {
		t.Fatalf("the pulled file's allowedFolders = %+v, want the file's own %+v", pulled.AllowedFolders, want)
	}
}
