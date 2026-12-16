package commands

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ronjatech/ronja-cli/internal/api"
	"github.com/ronjatech/ronja-cli/internal/markers"
	"github.com/ronjatech/ronja-cli/internal/wfdir"
)

// What the dry run makes of each answer of POST /dataapp/compile, for an app
// whose live files differ from the folder.
func TestDryRunCompilesAChangedApp(t *testing.T) {
	busy := fakeCompileAnswer{status: 429, body: `{"error":"this Ronja server is compiling as many apps as it can: try again shortly"}`, retryAfter: "1"}
	for name, c := range map[string]struct {
		answers         []fakeCompileAnswer
		verdict, reason string
		says            string
		calls           int
	}{
		"compiles":              {nil, verdictApplied, "", "", 1},
		"does not":              {[]fakeCompileAnswer{{200, `{"compiled":false,"compileError":{"message":"App.tsx:1:1: Unexpected token","diagnostics":[]}}`, ""}}, verdictRefused, syncReasonNotDeployed, "the app does not compile: App.tsx:1:1: Unexpected token", 1},
		"an older Ronja":        {[]fakeCompileAnswer{{404, "404 page not found", ""}}, verdictApplied, "", "not compiled: this Ronja cannot compile an app without saving it; the deploy compiles it", 1},
		"a JSON 404":            {[]fakeCompileAnswer{{404, `{"error":"no feature feat-1 you can read"}`, ""}}, verdictRefused, syncReasonNotDeployed, "no feature feat-1 you can read", 1},
		"the app is gone":       {[]fakeCompileAnswer{{404, `{"error":"dataAppID \"app-1\" names no data app you can read","code":"data_app_not_found"}`, ""}}, verdictRefused, syncReasonLost, "app-1", 1},
		"refused":               {[]fakeCompileAnswer{{400, `{"error":"this app's access adds what you cannot give it: the table tbl-9"}`, ""}}, verdictRefused, syncReasonNotDeployed, "this app's access adds what you cannot give it: the table tbl-9", 1},
		"forbidden":             {[]fakeCompileAnswer{{403, `{"error":"Forbidden"}`, ""}}, verdictRefused, syncReasonNotDeployed, "Forbidden", 1},
		"busy, then free":       {[]fakeCompileAnswer{busy}, verdictApplied, "", "", 2},
		"busy thrice":           {[]fakeCompileAnswer{busy, busy, busy}, verdictApplied, "", "", 4},
		"busy past three waits": {[]fakeCompileAnswer{busy, busy, busy, busy}, verdictUnknown, "", "could not compile now: this Ronja is compiling other apps; try again", 4},
		"down":                  {[]fakeCompileAnswer{{502, `{"error":"Bad gateway"}`, ""}}, verdictUnknown, "", "", 1},
	} {
		t.Run(name, func(t *testing.T) {
			fx := appIdempotenceFixture(t)
			adoptLine(t, fx.tree, "prod", filepath.Base(fx.root))
			fx.edit(t)
			dropLocalState(t, fx.root)
			fx.app.compileAnswers = c.answers

			dry := previewLine(t, fx)
			said := strings.Join(append([]string{dry.Detail}, dry.Notes...), "\n")
			if dry.Verdict != c.verdict || (c.reason != "" && dry.Reason != c.reason) || !strings.Contains(said, c.says) {
				t.Errorf("the dry run: %s (%s) %s, notes %q", dry.Verdict, dry.Reason, dry.Detail, dry.Notes)
			}
			if n := len(fx.app.compileBodies); n != c.calls {
				t.Fatalf("%d compile requests, want %d", n, c.calls)
			}
			var sent struct {
				FeatureID, DataAppID, Entrypoint string
				Files                            []struct{ Path, Content string }
			}
			if err := json.Unmarshal(fx.app.compileBodies[0], &sent); err != nil {
				t.Fatal(err)
			}
			if sent.FeatureID != "feat-1" || sent.DataAppID != "app-1" || sent.Entrypoint != "App.tsx" ||
				!slices.ContainsFunc(sent.Files, func(f struct{ Path, Content string }) bool { return f.Path == "App.tsx" && f.Content == "deployed\n" }) {
				t.Errorf("the compile was sent %s", fx.app.compileBodies[0])
			}
		})
	}
}

// Live already holds the folder: the deploy writes nothing, so the dry run
// compiles nothing.
func TestDryRunCompilesNoUnchangedApp(t *testing.T) {
	fx := appIdempotenceFixture(t)
	adoptLine(t, fx.tree, "prod", filepath.Base(fx.root))
	dropLocalState(t, fx.root)
	fx.app.validateFails = "the draft does not compile"

	if dry := previewLine(t, fx); dry.Verdict != verdictApplied {
		t.Errorf("the dry run: %s (%s) %s", dry.Verdict, dry.Reason, dry.Detail)
	}
	if n := len(fx.app.compileBodies); n != 0 {
		t.Errorf("%d compile requests for an app live already holds", n)
	}
}

// A change list's first deploy writes no lock, so the folder it was proposed
// from holds an adopt, which the deploy writes as an update unless live holds
// it already: the dry run compiles it exactly then.
func TestDryRunCompilesAnAdoptedAppTheDeployWrites(t *testing.T) {
	for name, edited := range map[string]bool{"differs from live": true, "live holds it": false} {
		t.Run(name, func(t *testing.T) {
			fx := appIdempotenceFixture(t)
			adoptLine(t, fx.tree, "prod", filepath.Base(fx.root))
			if err := os.Remove(wfdir.LockPath(fx.root)); err != nil {
				t.Fatal(err)
			}
			dropLocalState(t, fx.root)
			if edited {
				fx.edit(t)
			}

			dry := previewLine(t, fx)
			if dry.Verdict != verdictApplied || len(dry.Units) != 1 || dry.Units[0].Action != string(applyActionAdopt) {
				t.Fatalf("the dry run: %s (%s) %s, units %+v", dry.Verdict, dry.Reason, dry.Detail, dry.Units)
			}
			if n, want := len(fx.app.compileBodies), map[bool]int{true: 1, false: 0}[edited]; n != want {
				t.Errorf("%d compile requests, want %d", n, want)
			}
		})
	}
}

// A busy compile waits what the server asks, 5 s when it asks nothing, never
// past 10 s at a time or 20 s in all.
func TestCompileRetryWait(t *testing.T) {
	for _, c := range []struct{ asked, waited, want time.Duration }{
		{0, 0, 5 * time.Second},
		{time.Second, 0, time.Second},
		{time.Hour, 0, 10 * time.Second},
		{time.Hour, 10 * time.Second, 10 * time.Second},
		{time.Hour, 15 * time.Second, 5 * time.Second},
		{time.Second, 20 * time.Second, 0},
	} {
		if got := compileRetryWait(c.asked, c.waited); got != c.want {
			t.Errorf("Retry-After %s after %s waits %s, want %s", c.asked, c.waited, got, c.want)
		}
	}
}

// pendingAppTree is an app that names, by address, a workflow, a pipeline's
// table and a module other folders of the tree create: its access lists the
// workflow and the table, and a server function reads the table. orders.ts
// holds what the function reads.
func pendingAppTree(t *testing.T, orders string) (*fakeImportInstance, string) {
	t.Helper()
	f, dir := orderTree(t)
	f.app.privilegeLevel = adminPrivilegeLevel
	f.app.featureScope[devFeature] = "organization"
	adoptedFolder(t, f, dir, "workflows/helpers", &wfdir.Manifest{Kind: wfdir.KindWorkflow, Title: "Helpers", Entrypoint: "main.py"},
		nil, map[string]string{"main.py": "print(1)\n"})
	adoptedFolder(t, f, dir, "pipelines/base", &wfdir.Manifest{Kind: wfdir.KindPipeline, Title: "Base"},
		nil, map[string]string{"base.sql": "SELECT 1 AS n\n"})
	adoptedFolder(t, f, dir, "modules/lib", &wfdir.Manifest{Kind: wfdir.KindModule, Name: "lib", Title: "Lib"},
		nil, map[string]string{"__init__.py": "X = 1\n"})
	entry := wfdir.DataAppKind.DefaultEntrypoint
	adoptedFolder(t, f, dir, "apps/board", &wfdir.Manifest{Kind: wfdir.KindDataApp, Title: "Board", Entrypoint: entry,
		Dependencies: map[string]wfdir.Dependency{
			"helpers": {Kind: markers.KindWorkflow, From: "../../workflows/helpers"},
			"base":    {Kind: markers.KindTable, From: "../../pipelines/base", Address: "base.sql"},
			"lib":     {Kind: markers.KindModule, From: "../../modules/lib"},
		},
		Access: &api.DataAppAccess{AllowedWorkflowIDs: []string{"helpers"}, AllowedTableIDs: []string{"base"}}},
		nil, map[string]string{entry: "export default function App() { return null }\n", "api/orders.ts": orders,
			"icon.svg": `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 64 64"><circle cx="32" cy="32" r="20" fill="ink"/></svg>`})
	return f, dir
}

// An app naming rows the same list creates is compiled at propose, with those
// names sent as pending; a module, which no access list holds, is not sent.
func TestDryRunCompilesAnAppNamingRowsTheRunCreates(t *testing.T) {
	f, dir := pendingAppTree(t, "export default () => sql`SELECT * FROM {{ ref('base') }}`\n")

	dry, err := applyStack(t, dir, "dev", "--allow-create", "--dry-run")
	if err != nil || dry.Verdict != verdictApplied {
		t.Fatalf("the dry run: %v\n%s", err, describeApply(dry))
	}
	if line := applyFolderLine(t, &dry, "apps/board"); slices.ContainsFunc(line.Notes, func(n string) bool { return strings.Contains(n, "not compiled") }) {
		t.Errorf("the app was not compiled: %q", line.Notes)
	}
	if n := len(f.app.compileBodies); n != 1 {
		t.Fatalf("%d compile requests, want 1", n)
	}
	var sent struct {
		Access  api.DataAppAccess
		Pending json.RawMessage
	}
	if err := json.Unmarshal(f.app.compileBodies[0], &sent); err != nil {
		t.Fatal(err)
	}
	if want := `[{"kind":"table","alias":"base"},{"kind":"workflow","alias":"helpers"}]`; string(sent.Pending) != want {
		t.Errorf("pending %s, want %s", sent.Pending, want)
	}
	if !slices.Equal(sent.Access.AllowedWorkflowIDs, []string{"helpers"}) || !slices.Equal(sent.Access.AllowedTableIDs, []string{"base"}) {
		t.Errorf("access %+v, want the pending aliases as written", sent.Access)
	}
}

// A name no row of the run has is not pending: the compile checks it as it
// always has, and its refusal refuses the line.
func TestDryRunRefusesAnAppWhoseCompileRefusesATypo(t *testing.T) {
	f, dir := pendingAppTree(t, "export default () => sql`SELECT * FROM {{ ref('base') }}`\n")
	app := filepath.Join(dir, "apps/board")
	m := loadAnyManifest(t, app)
	m.Access.AllowedTableIDs = []string{"base", "bsae"}
	if err := wfdir.SaveManifest(app, m); err != nil {
		t.Fatal(err)
	}
	f.app.compileAnswers = []fakeCompileAnswer{{400, `{"error":"no table bsae you can read"}`, ""}}

	dry, _ := applyStack(t, dir, "dev", "--allow-create", "--dry-run")
	line := applyFolderLine(t, &dry, "apps/board")
	if line.Verdict != verdictRefused || line.Reason != syncReasonNotDeployed || line.Detail != "no table bsae you can read" {
		t.Errorf("the app's line: %s (%s) %s, notes %q", line.Verdict, line.Reason, line.Detail, line.Notes)
	}
	if n := len(f.app.compileBodies); n != 1 {
		t.Fatalf("%d compile requests, want 1", n)
	}
	if !strings.Contains(string(f.app.compileBodies[0]), `"allowedTableIDs":["base","bsae"]`) || strings.Contains(string(f.app.compileBodies[0]), `"alias":"bsae"`) {
		t.Errorf("the compile was sent %s", f.app.compileBodies[0])
	}
}

// The compile is sent the Folder list the app's folder declares, which is the
// list the deploy sets, and a Folder that list names which the run creates
// first is sent as pending, by the entry's spelling.
func TestDryRunCompilesAnAppWithItsDeclaredFolders(t *testing.T) {
	f, dir := movedGatedTree(t)
	appendLine(t, filepath.Join(dir, "workflows/sales-report", "main.py"), `tools.saveFile(b, "y.csv", folder="Exports")`)
	app := filepath.Join(dir, "apps/sales-dashboard")
	m := loadAnyManifest(t, app)
	m.SetAllowedFolders([]wfdir.FolderEntry{{Folder: "Exports", Role: api.FolderRoleServer}, {Folder: "Reports", Role: api.FolderRoleRead}})
	if err := wfdir.SaveManifest(app, m); err != nil {
		t.Fatal(err)
	}
	writeLocal(t, app, "App.tsx", "export default function App() { return null }\n")

	report, err := applyStack(t, dir, "main", "--dry-run", "--allow-create")
	if err != nil {
		t.Fatalf("the dry run: %v\n%s", err, describeApply(report))
	}
	if n := len(f.app.compileBodies); n != 1 {
		t.Fatalf("%d compile requests, want 1", n)
	}
	var sent struct {
		AllowedFolders []api.FolderListEntry
		Pending        json.RawMessage
	}
	if err := json.Unmarshal(f.app.compileBodies[0], &sent); err != nil {
		t.Fatal(err)
	}
	if want := []api.FolderListEntry{{Folder: "Exports", Role: api.FolderRoleServer}, {Folder: "Reports", Role: api.FolderRoleRead}}; !slices.Equal(sent.AllowedFolders, want) {
		t.Errorf("allowedFolders %+v, want %+v", sent.AllowedFolders, want)
	}
	if want := `[{"kind":"folder","alias":"Exports"}]`; string(sent.Pending) != want {
		t.Errorf("pending %s, want %s", sent.Pending, want)
	}
}

// A folder that manages its Folder list and gives none sends [], which is not
// the app's own list; one that does not manage it sends nothing.
func TestDryRunCompileSendsAnEmptyFolderList(t *testing.T) {
	for name, managed := range map[string]bool{"managed, empty": true, "not managed": false} {
		t.Run(name, func(t *testing.T) {
			fx := appIdempotenceFixture(t)
			adoptLine(t, fx.tree, "prod", filepath.Base(fx.root))
			if managed {
				m := loadAnyManifest(t, fx.root)
				m.SetAllowedFolders([]wfdir.FolderEntry{})
				if err := wfdir.SaveManifest(fx.root, m); err != nil {
					t.Fatal(err)
				}
			}
			fx.edit(t)
			dropLocalState(t, fx.root)
			previewLine(t, fx)
			if n := len(fx.app.compileBodies); n != 1 {
				t.Fatalf("%d compile requests, want 1", n)
			}
			if got := strings.Contains(string(fx.app.compileBodies[0]), `"allowedFolders":[]`); got != managed {
				t.Errorf("the compile was sent %s", fx.app.compileBodies[0])
			}
		})
	}
}

// A folder the write gate does not cover, not adopted and in no Space, is
// not compiled, as its workflow sibling is not validated.
func TestDryRunCompilesNoAppOutsideTheGate(t *testing.T) {
	fx := appIdempotenceFixture(t)
	dropLocalState(t, fx.root)

	if dry := previewLine(t, fx); dry.Verdict == verdictRefused {
		t.Errorf("the dry run: %s (%s) %s", dry.Verdict, dry.Reason, dry.Detail)
	}
	if n := len(fx.app.compileBodies); n != 0 {
		t.Errorf("%d compile requests for a folder outside the gate", n)
	}
}
