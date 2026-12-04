package commands

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ronjatech/ronja-cli/internal/api"
	"github.com/ronjatech/ronja-cli/internal/markers"
	"github.com/ronjatech/ronja-cli/internal/wfdir"
)

// buildTree writes a build none of whose folders is set up: a migrations
// folder, a module, a workflow importing that module by address and an app.
func buildTree(t *testing.T, repo string) {
	t.Helper()
	if out, err := runCLI(t, repo, "app", "init", "apps/orders", "--feature", importFeature, "--title", "Orders"); err != nil {
		t.Fatalf("app init: %v\n%s", err, out)
	}
	mod := filepath.Join(repo, "modules", "orderlib")
	if err := os.MkdirAll(mod, 0o755); err != nil {
		t.Fatal(err)
	}
	if out, err := runCLI(t, mod, "module", "init", "orderlib", "--feature", importFeature); err != nil {
		t.Fatalf("module init: %v\n%s", err, out)
	}
	writeLocal(t, mod, "__init__.py", "def total(rows):\n    return len(rows)\n")
	if out, err := runCLI(t, repo, "wf", "init", "workflows/intake", "--feature", importFeature, "--title", "Intake"); err != nil {
		t.Fatalf("wf init: %v\n%s", err, out)
	}
	wf := filepath.Join(repo, "workflows", "intake")
	m := loadAnyManifest(t, wf)
	m.Dependencies = map[string]wfdir.Dependency{"orderlib": {Kind: markers.KindModule, From: "../../modules/orderlib"}}
	if err := wfdir.SaveManifest(wf, m); err != nil {
		t.Fatal(err)
	}
	writeLocal(t, wf, m.Entrypoint, "import {{ module('orderlib') }} as orderlib\n\nprint(orderlib.total([]))\n")
	writeLocal(t, filepath.Join(repo, "db", "orders"), "migrations/0001_orders.sql", "CREATE TABLE orders (id int);\n")
	for _, dir := range []string{"apps/orders", "modules/orderlib", "workflows/intake"} {
		if m := loadAnyManifest(t, filepath.Join(repo, dir)); m.ID != "" || len(m.Stacks) != 0 {
			t.Fatalf("%s was born set up, so this test proves nothing: %+v", dir, m)
		}
	}
}

// proposeWritesBesidesTheUpload is every write propose sent but the list's
// upload and the migrations dry run, which saves nothing.
func proposeWritesBesidesTheUpload(f *fakeImportInstance) []string {
	var writes []string
	for _, w := range f.writes() {
		if w == "POST /api/v2/change-list" || (strings.HasPrefix(w, "POST /api/v2/database/") && strings.HasSuffix(w, "/migrations")) {
			continue
		}
		writes = append(writes, w)
	}
	return writes
}

// A build's tree, none of it set up, proposes from its root in one command
// as one list: each new folder is set up in its own ronja.json, and Ronja is
// sent nothing but reads and the list's upload.
func TestProposeSetsUpATreeAndProposesItAsOneList(t *testing.T) {
	f, repo := setupFixture(t)
	buildTree(t, repo)
	f.resetRequests()

	out, err := runPropose_(t, repo, "--database", "mdb-1", "--json")
	if err != nil {
		t.Fatalf("propose: %v\n%s", err, out)
	}
	if writes := proposeWritesBesidesTheUpload(f); len(writes) != 0 {
		t.Fatalf("propose sent writes besides the upload: %v", writes)
	}
	var report proposeReport
	decodeJSONInto(t, out, &report)
	var folders []string
	for _, s := range report.Setup {
		folders = append(folders, s.Folder)
		m := loadAnyManifest(t, filepath.Join(repo, s.Folder))
		if s.Stack != "main" || s.FeatureID != importFeature || !s.StackAdded || s.Claimed != 0 || s.FolderID == "" ||
			m.ID != s.FolderID || m.Stacks["main"].FeatureID != importFeature {
			t.Errorf("setup %+v, ronja.json id %q stacks %+v", s, m.ID, m.Stacks)
		}
	}
	if got := strings.Join(folders, ","); got != "apps/orders,modules/orderlib,workflows/intake" {
		t.Fatalf("setup names %s, want the three folders in path order", got)
	}
	if n := len(f.changeLists.proposals); n != 1 {
		t.Fatalf("%d proposals, want 1", n)
	}
	var plan struct {
		Folders []struct {
			Path string `json:"path"`
		} `json:"folders"`
		Databases []proposeDatabase `json:"databases"`
	}
	if err := json.Unmarshal(f.changeLists.proposals[0].plan, &plan); err != nil {
		t.Fatal(err)
	}
	var planned []string
	for _, p := range plan.Folders {
		planned = append(planned, p.Path)
	}
	slices.Sort(planned)
	if got := strings.Join(planned, ","); got != "apps/orders,modules/orderlib,workflows/intake" {
		t.Fatalf("the list plans %s", got)
	}
	if len(plan.Databases) != 1 || plan.Databases[0].DatabaseID != "mdb-1" || len(plan.Databases[0].Migrations) != 1 {
		t.Fatalf("the list plans databases %+v, want the one migration", plan.Databases)
	}
	if report.Status != changeListUnsent || report.Counts.Created != 3 || report.Counts.Migrations != 1 {
		t.Fatalf("report status %q counts %+v", report.Status, report.Counts)
	}

	// Set up once: the next propose sets up nothing.
	out, err = runPropose_(t, repo, "--database", "mdb-1", "--json")
	if err != nil {
		t.Fatalf("propose again: %v\n%s", err, out)
	}
	var again proposeReport
	decodeJSONInto(t, out, &again)
	if len(again.Setup) != 0 {
		t.Fatalf("the second propose set folders up again: %+v", again.Setup)
	}
}

// A tree in which one new folder names no feature here sets none of them up:
// the refusal names that folder and the command that adds its stack, and
// Ronja is sent nothing but reads.
func TestProposeTreeSetupRefusesBeforeWritingWhenAFolderNamesNoFeature(t *testing.T) {
	f, repo := setupFixture(t)
	buildTree(t, repo)
	elsewhere := filepath.Join(repo, "apps", "elsewhere")
	writeLocal(t, elsewhere, "App.tsx", "export default function App() { return null }\n")
	writeLocal(t, elsewhere, wfdir.ManifestName, `{
  "kind": "dataapp",
  "title": "Elsewhere",
  "entrypoint": "App.tsx",
  "instances": [{"url": "https://other.example.com", "tenantID": "ten-other", "featureID": "collection-other"}]
}
`)
	dirs := []string{"apps/elsewhere", "apps/orders", "modules/orderlib", "workflows/intake"}
	before := map[string]string{}
	for _, d := range dirs {
		before[d] = readManifestBytes(t, filepath.Join(repo, d))
	}
	f.resetRequests()

	out, err := runPropose_(t, repo, "--database", "mdb-1")
	if err == nil {
		t.Fatalf("propose of a tree with a folder naming no feature succeeded:\n%s", out)
	}
	if !strings.Contains(err.Error(), "apps/elsewhere: ") || !strings.Contains(err.Error(), "Run `ronja sync stack add --feature <feature-id>` there") {
		t.Fatalf("the refusal does not name the folder and the command: %v", err)
	}
	for _, d := range dirs {
		if after := readManifestBytes(t, filepath.Join(repo, d)); after != before[d] {
			t.Errorf("%s's ronja.json changed:\n%s", d, after)
		}
	}
	if len(f.writes()) != 0 || len(f.changeLists.proposals) != 0 {
		t.Fatalf("propose sent %v", f.writes())
	}
}

// Each new folder in a tree is given its own feature's stack name: a stack
// named for one folder never carries over to the next. --stack names every
// folder's stack.
func TestProposeTreeSetupNamesEachFolderItsOwnStack(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		want map[string]string
	}{
		{"each feature's default", nil, map[string]string{"apps/finance": "dev", "apps/sales": "main"}},
		{"--stack", []string{"--stack", "staging"}, map[string]string{"apps/finance": "staging", "apps/sales": "staging"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, repo := setupFixture(t)
			f.featureSpace = map[string]string{importFeature: "space-main", financeFeature: "space-dev"}
			f.wf.spaceNames = map[string]string{"space-main": "Main", "space-dev": "Dev"}
			f.wf.defaultSpace = "space-main"
			f.inv.features[financeFeature] = "Finance"
			for _, app := range []struct{ dir, feature string }{{"apps/finance", financeFeature}, {"apps/sales", importFeature}} {
				root := filepath.Join(repo, app.dir)
				writeLocal(t, root, "App.tsx", "export default function App() { return null }\n")
				writeLocal(t, root, wfdir.ManifestName, fmt.Sprintf(`{
  "kind": "dataapp",
  "title": %q,
  "entrypoint": "App.tsx",
  "instances": [{"url": %q, "tenantID": %q, "featureID": %q}]
}
`, app.dir, f.URL(), testTenantID, app.feature))
			}

			out, err := runPropose_(t, repo, append(tc.args, "--json")...)
			if err != nil {
				t.Fatalf("propose: %v\n%s", err, out)
			}
			var report proposeReport
			decodeJSONInto(t, out, &report)
			got := map[string]string{}
			for _, s := range report.Setup {
				got[s.Folder] = s.Stack
			}
			if fmt.Sprint(got) != fmt.Sprint(tc.want) {
				t.Fatalf("setup named stacks %v, want %v", got, tc.want)
			}
			for dir, stack := range tc.want {
				if m := loadAnyManifest(t, filepath.Join(repo, dir)); len(m.Stacks) != 1 || m.Stacks[stack].FeatureID == "" {
					t.Errorf("%s's stacks: %+v, want only %q", dir, m.Stacks, stack)
				}
			}
			if len(f.changeLists.proposals) != 1 {
				t.Fatalf("%d proposals, want 1", len(f.changeLists.proposals))
			}
		})
	}
}

// A local write that fails part way stops the setup: the refusal and the
// --json report name the folders already set up, and proposing again skips
// them.
func TestProposeTreeSetupThatStopsNamesTheFoldersSetUp(t *testing.T) {
	f, repo := setupFixture(t)
	for _, name := range []string{"apps/one", "apps/two"} {
		if out, err := runCLI(t, repo, "app", "init", name, "--feature", importFeature, "--title", name); err != nil {
			t.Fatalf("init: %v\n%s", err, out)
		}
	}
	two := filepath.Join(repo, "apps", "two")
	if err := os.Chmod(two, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(two, 0o755) })
	if os.WriteFile(filepath.Join(two, "probe"), nil, 0o644) == nil {
		t.Skip("this user writes into a read-only directory")
	}

	out, err := runPropose_(t, repo, "--json")
	if err == nil {
		t.Fatalf("propose with an unwritable folder succeeded:\n%s", out)
	}
	if !strings.Contains(err.Error(), "setting up apps/two stopped") || !strings.Contains(err.Error(), "(commit it): apps/one. Proposing again skips it") {
		t.Fatalf("the refusal does not name the folder set up: %v", err)
	}
	var report proposeReport
	decodeJSONInto(t, out, &report)
	if report.Status != proposeStatusRefused || len(report.Setup) != 1 || report.Setup[0].Folder != "apps/one" || report.Setup[0].FolderID == "" {
		t.Fatalf("the --json report = %+v", report)
	}
	if len(f.changeLists.proposals) != 0 {
		t.Fatal("a list was uploaded")
	}

	if err := os.Chmod(two, 0o755); err != nil {
		t.Fatal(err)
	}
	out, err = runPropose_(t, repo, "--json")
	if err != nil {
		t.Fatalf("propose again: %v\n%s", err, out)
	}
	var again proposeReport
	decodeJSONInto(t, out, &again)
	if len(again.Setup) != 1 || again.Setup[0].Folder != "apps/two" || len(f.changeLists.proposals) != 1 {
		t.Fatalf("propose again set up %+v, %d proposals", again.Setup, len(f.changeLists.proposals))
	}
}

// A token that may not read the folders' state is refused once for the
// propose, before any folder is written, and the refusal asks for no commit.
func TestProposeTreeSetupRefusesBeforeWritingWhenTheTokenMayNotReadManagedState(t *testing.T) {
	f, repo := setupFixture(t)
	dirs := []string{"apps/one", "apps/two"}
	before := map[string]string{}
	for _, name := range dirs {
		if out, err := runCLI(t, repo, "app", "init", name, "--feature", importFeature, "--title", name); err != nil {
			t.Fatalf("init: %v\n%s", err, out)
		}
		before[name] = readManifestBytes(t, filepath.Join(repo, name))
	}
	f.managed.denied["structure:read"] = true
	f.resetRequests()

	out, err := runPropose_(t, repo, "--json")
	if err == nil {
		t.Fatalf("propose with a token that may not read the folders' state succeeded:\n%s", out)
	}
	if !strings.Contains(err.Error(), "no folder was set up") || strings.Count(err.Error(), "adopting needs the structure:read and structure:write scopes") != 1 ||
		strings.Contains(err.Error(), "commit") {
		t.Fatalf("the refusal is not the scope, once, before any write: %v", err)
	}
	for _, d := range dirs {
		if after := readManifestBytes(t, filepath.Join(repo, d)); after != before[d] {
			t.Errorf("%s's ronja.json changed:\n%s", d, after)
		}
	}
	if len(f.writes()) != 0 || len(f.changeLists.proposals) != 0 {
		t.Fatalf("propose sent %v", f.writes())
	}
}

// A setup Ronja refuses after the folder's stack was written (here its state
// cannot be read once its id is written) names that folder as changed, never
// as one proposing again skips.
func TestProposeTreeSetupRefusedAfterItsStackWasWrittenSaysSo(t *testing.T) {
	f, repo := setupFixture(t)
	for _, name := range []string{"apps/one", "apps/two"} {
		if out, err := runCLI(t, repo, "app", "init", name, "--feature", importFeature, "--title", name); err != nil {
			t.Fatalf("init: %v\n%s", err, out)
		}
	}
	f.managed.failFolderRereads = true

	out, err := runPropose_(t, repo, "--json")
	if err == nil {
		t.Fatalf("propose with a server that fails the folders' state succeeded:\n%s", out)
	}
	if !strings.Contains(err.Error(), "setting up apps/one stopped") || !strings.Contains(err.Error(), "No other folder was set up. apps/one's own ronja.json changed too: commit it") ||
		strings.Contains(err.Error(), "skips") {
		t.Fatalf("the refusal does not say apps/one's ronja.json changed: %v", err)
	}
	var report proposeReport
	decodeJSONInto(t, out, &report)
	if report.Status != proposeStatusRefused || len(report.Setup) != 1 || report.Setup[0].Folder != "apps/one" || !report.Setup[0].StackAdded {
		t.Fatalf("the --json report = %+v", report)
	}
	if m := loadAnyManifest(t, filepath.Join(repo, "apps", "two")); len(m.Stacks) != 0 {
		t.Fatalf("apps/two was set up: %+v", m)
	}
}

// A pipeline folder whose lock names a row only for a file since deleted (its
// removal declared, so the list plans) is set up in a tree: adopting it claims
// nothing, so it is no copy of live rows.
func TestProposeTreeSetsUpAPipelineWhoseLockNamesOnlyADeletedFile(t *testing.T) {
	f, repo := setupFixture(t)
	if out, err := runCLI(t, repo, "app", "init", "apps/new", "--feature", importFeature, "--title", "New"); err != nil {
		t.Fatalf("app init: %v\n%s", err, out)
	}
	if out, err := runCLI(t, repo, "pipeline", "init", "pipelines/sales", "--feature", importFeature); err != nil {
		t.Fatalf("pipeline init: %v\n%s", err, out)
	}
	pipe := filepath.Join(repo, "pipelines", "sales")
	m := loadAnyManifest(t, pipe)
	m.Stacks = map[string]wfdir.Stack{"main": {URL: m.Instances[0].URL, TenantID: m.Instances[0].TenantID, FeatureID: importFeature}}
	m.Instances = nil
	m.Removed = []string{"models/gone.sql"}
	if err := wfdir.SaveManifest(pipe, m); err != nil {
		t.Fatal(err)
	}
	if err := wfdir.SaveLock(pipe, &wfdir.Lock{Stacks: map[string]wfdir.LockStack{
		"main": {Tables: map[string]wfdir.LockTable{"models/gone.sql": {TableID: "table-daily"}}},
	}}); err != nil {
		t.Fatal(err)
	}
	if m := loadAnyManifest(t, pipe); m.Adopted() || m.Stacks["main"].FeatureID != importFeature {
		t.Fatalf("the pipeline is not a folder with a stack and no id, so this test proves nothing: %+v", m)
	}

	out, err := runPropose_(t, repo, "--json")
	if err != nil {
		t.Fatalf("propose: %v\n%s", err, out)
	}
	var report proposeReport
	decodeJSONInto(t, out, &report)
	var folders []string
	for _, s := range report.Setup {
		folders = append(folders, s.Folder)
	}
	if got := strings.Join(folders, ","); got != "apps/new,pipelines/sales" {
		t.Fatalf("setup names %s, want both folders", got)
	}
	if claims := f.managed.Claims(importFeature); len(claims) != 0 {
		t.Fatalf("setup claimed %v", claims)
	}
}

// A clone of a live app in a tree is not set up there, since its setup claims
// that app in Ronja at once: the refusal names the propose that sets it up on
// its own, nothing is written, and Ronja is sent nothing but reads.
func TestProposeTreeRefusesACloneNamingItsOwnPropose(t *testing.T) {
	for _, tc := range []struct {
		name  string
		clone []string
	}{
		{"no stack", nil},
		{"a stack", []string{"--stack", "main"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, repo := setupFixture(t)
			if out, err := runCLI(t, repo, "app", "init", "apps/new", "--feature", importFeature, "--title", "New"); err != nil {
				t.Fatalf("init: %v\n%s", err, out)
			}
			if out, err := runCLI(t, repo, append([]string{"app", "clone", "data_app-kpi", "apps/kpi"}, tc.clone...)...); err != nil {
				t.Fatalf("clone: %v\n%s", err, out)
			}
			dirs := []string{"apps/kpi", "apps/new"}
			before := map[string]string{}
			for _, d := range dirs {
				before[d] = readManifestBytes(t, filepath.Join(repo, d))
			}
			f.resetRequests()

			out, err := runPropose_(t, repo)
			if err == nil {
				t.Fatalf("propose of a tree holding a clone succeeded:\n%s", out)
			}
			if !strings.Contains(err.Error(), "`ronja propose apps/kpi` on its own") {
				t.Fatalf("the refusal does not name the clone's own propose: %v", err)
			}
			for _, d := range dirs {
				if after := readManifestBytes(t, filepath.Join(repo, d)); after != before[d] {
					t.Errorf("%s's ronja.json changed:\n%s", d, after)
				}
			}
			if len(f.writes()) != 0 || len(f.changeLists.proposals) != 0 || len(f.managed.Claims(importFeature)) != 0 {
				t.Fatalf("propose sent %v, claims %v", f.writes(), f.managed.Claims(importFeature))
			}
		})
	}
}

// A tree holding a folder ruled out before any comparison (an unreadable
// ronja.json, a copy carrying another folder's id) sets none of its new
// folders up: the refusal names each such folder and why, and Ronja is sent
// nothing but reads.
func TestProposeTreeSetupRefusesBeforeWritingWhenAFolderIsNotChecked(t *testing.T) {
	f, repo := setupFixture(t)
	buildTree(t, repo)
	writeLocal(t, filepath.Join(repo, "apps", "broken"), wfdir.ManifestName, "{ not json\n")
	for _, dir := range []string{"apps/dup-a", "apps/dup-b"} {
		root := filepath.Join(repo, dir)
		writeLocal(t, root, "App.tsx", "export default function App() { return null }\n")
		writeLocal(t, root, wfdir.ManifestName, fmt.Sprintf(`{
  "formatVersion": 6,
  "kind": "dataapp",
  "id": "5d1f0c1e-7b7a-4c1e-9a4e-2f6a3b1c0d9e",
  "title": "Dup",
  "entrypoint": "App.tsx",
  "stacks": {"main": {"url": %q, "tenantID": %q, "featureID": %q}}
}
`, f.URL(), testTenantID, importFeature))
	}
	dirs := []string{"apps/orders", "modules/orderlib", "workflows/intake"}
	before := map[string]string{}
	for _, d := range dirs {
		before[d] = readManifestBytes(t, filepath.Join(repo, d))
	}
	f.resetRequests()

	out, err := runPropose_(t, repo, "--database", "mdb-1")
	if err == nil {
		t.Fatalf("propose of a tree with a folder not checked succeeded:\n%s", out)
	}
	for _, want := range []string{
		"no folder was set up",
		"apps/broken: " + syncReasonUnreadable,
		"apps/dup-a: " + syncReasonDuplicateFolderID,
		"apps/dup-b: " + syncReasonDuplicateFolderID,
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the refusal does not say %q: %v", want, err)
		}
	}
	for _, d := range dirs {
		if after := readManifestBytes(t, filepath.Join(repo, d)); after != before[d] {
			t.Errorf("%s's ronja.json changed:\n%s", d, after)
		}
	}
	if len(f.writes()) != 0 || len(f.changeLists.proposals) != 0 {
		t.Fatalf("propose sent %v", f.writes())
	}
}

// A folder whose lock carries a folder anchor for the stack (here a pipeline
// whose lock names only a deleted file, and its docs sidecars' and checks'
// state) was deployed before: setting it up records that anchor in Ronja at
// once, so in a tree it is refused like a copy, naming its own propose.
func TestProposeTreeRefusesAFolderWithAFolderAnchorNamingItsOwnPropose(t *testing.T) {
	f, repo := setupFixture(t)
	if out, err := runCLI(t, repo, "app", "init", "apps/new", "--feature", importFeature, "--title", "New"); err != nil {
		t.Fatalf("app init: %v\n%s", err, out)
	}
	if out, err := runCLI(t, repo, "pipeline", "init", "pipelines/sales", "--feature", importFeature); err != nil {
		t.Fatalf("pipeline init: %v\n%s", err, out)
	}
	pipe := filepath.Join(repo, "pipelines", "sales")
	m := loadAnyManifest(t, pipe)
	m.Stacks = map[string]wfdir.Stack{"main": {URL: m.Instances[0].URL, TenantID: m.Instances[0].TenantID, FeatureID: importFeature}}
	m.Instances = nil
	m.Removed = []string{"models/gone.sql"}
	if err := wfdir.SaveManifest(pipe, m); err != nil {
		t.Fatal(err)
	}
	if err := wfdir.SaveLock(pipe, &wfdir.Lock{Stacks: map[string]wfdir.LockStack{
		"main": {
			Tables:    map[string]wfdir.LockTable{"models/gone.sql": {TableID: "table-daily"}},
			TableDocs: map[string]wfdir.LockTableDocs{"models/daily.docs.yml": {TableID: "table-daily", MetaSHA256: "abc"}},
			Checks:    map[string]wfdir.LockChecks{"models/daily.checks.yml": {TableID: "table-daily"}},
		},
	}}); err != nil {
		t.Fatal(err)
	}
	dirs := []string{"apps/new", "pipelines/sales"}
	before := map[string]string{}
	for _, d := range dirs {
		before[d] = readManifestBytes(t, filepath.Join(repo, d))
	}
	f.resetRequests()

	out, err := runPropose_(t, repo)
	if err == nil {
		t.Fatalf("propose of a tree holding a folder deployed before succeeded:\n%s", out)
	}
	if !strings.Contains(err.Error(), "pipelines/sales: ") || !strings.Contains(err.Error(), "`ronja propose pipelines/sales` on its own") {
		t.Fatalf("the refusal does not name the folder's own propose: %v", err)
	}
	for _, d := range dirs {
		if after := readManifestBytes(t, filepath.Join(repo, d)); after != before[d] {
			t.Errorf("%s's ronja.json changed:\n%s", d, after)
		}
	}
	if len(f.writes()) != 0 || len(f.changeLists.proposals) != 0 {
		t.Fatalf("propose sent %v", f.writes())
	}
}

// pushDraftIn writes a new workflow folder at dir under repo and pushes it, as
// an agent does before `wf test`: Ronja holds its never-published draft and
// the folder records it. It returns the folder and the draft's id.
func pushDraftIn(t *testing.T, repo, dir string) (string, string) {
	t.Helper()
	if out, err := runCLI(t, repo, "wf", "init", dir, "--feature", importFeature, "--title", "Drafty"); err != nil {
		t.Fatalf("wf init: %v\n%s", err, out)
	}
	root := filepath.Join(repo, dir)
	if out, err := runCLI(t, root, "wf", "push"); err != nil {
		t.Fatalf("wf push: %v\n%s", err, out)
	}
	m := loadAnyManifest(t, root)
	if m.ID != "" || len(m.Stacks) != 0 || len(m.Instances) != 1 || m.Instances[0].WorkflowID == "" {
		t.Fatalf("the pushed folder is not a new folder recording its draft, so this test proves nothing: %+v", m)
	}
	return root, m.Instances[0].WorkflowID
}

// A folder that pushed its own draft and never published it is set up in a
// tree as a lone folder is: its stack and id written, and its draft claimed in
// Ronja, the only write besides the list's upload.
func TestProposeTreeSetsUpAFolderThatPushedItsOwnDraft(t *testing.T) {
	f, repo := setupFixture(t)
	if out, err := runCLI(t, repo, "app", "init", "apps/new", "--feature", importFeature, "--title", "New"); err != nil {
		t.Fatalf("app init: %v\n%s", err, out)
	}
	_, draftID := pushDraftIn(t, repo, "workflows/drafty")
	if wf := f.wf.workflows[draftID]; wf == nil || wf.Lifecycle != api.LifecycleDraft || wf.ParentWorkflowID != "" {
		t.Fatalf("the push made %+v, not a never-published draft", wf)
	}
	f.resetRequests()

	out, err := runPropose_(t, repo, "--json")
	if err != nil {
		t.Fatalf("propose: %v\n%s", err, out)
	}
	var report proposeReport
	decodeJSONInto(t, out, &report)
	claimed := map[string]int{}
	for _, s := range report.Setup {
		claimed[s.Folder] = s.Claimed
	}
	if fmt.Sprint(claimed) != fmt.Sprint(map[string]int{"apps/new": 0, "workflows/drafty": 1}) {
		t.Fatalf("setup = %+v, want both folders, the draft claimed", report.Setup)
	}
	var claims []string
	for _, c := range f.managed.Claims(importFeature) {
		claims = append(claims, c.ResourceID)
	}
	if fmt.Sprint(claims) != fmt.Sprint([]string{draftID}) {
		t.Fatalf("claims %v, want the draft %s", claims, draftID)
	}
	if writes := proposeWritesBesidesTheUpload(f); fmt.Sprint(writes) != fmt.Sprint([]string{"POST /api/v2/managed/claim"}) {
		t.Fatalf("propose sent writes besides the upload: %v, want only the claim", writes)
	}
	if len(f.changeLists.proposals) != 1 || report.Status != changeListUnsent {
		t.Fatalf("report %+v, %d proposals", report, len(f.changeLists.proposals))
	}
}

// A folder recording a row that was published is a copy of something live:
// in a tree it is refused naming its own propose, and nothing is written.
func TestProposeTreeRefusesAFolderWhoseRecordedRowWasPublished(t *testing.T) {
	f, repo := setupFixture(t)
	if out, err := runCLI(t, repo, "app", "init", "apps/new", "--feature", importFeature, "--title", "New"); err != nil {
		t.Fatalf("app init: %v\n%s", err, out)
	}
	_, draftID := pushDraftIn(t, repo, "workflows/drafty")
	f.wf.workflows[draftID].Lifecycle = api.LifecycleLive
	dirs := []string{"apps/new", "workflows/drafty"}
	before := map[string]string{}
	for _, d := range dirs {
		before[d] = readManifestBytes(t, filepath.Join(repo, d))
	}
	f.resetRequests()

	out, err := runPropose_(t, repo)
	if err == nil {
		t.Fatalf("propose of a tree holding a folder of a published row succeeded:\n%s", out)
	}
	if !strings.Contains(err.Error(), "`ronja propose workflows/drafty` on its own") {
		t.Fatalf("the refusal does not name the folder's own propose: %v", err)
	}
	for _, d := range dirs {
		if after := readManifestBytes(t, filepath.Join(repo, d)); after != before[d] {
			t.Errorf("%s's ronja.json changed:\n%s", d, after)
		}
	}
	if len(f.writes()) != 0 || len(f.changeLists.proposals) != 0 || len(f.managed.Claims(importFeature)) != 0 {
		t.Fatalf("propose sent %v, claims %v", f.writes(), f.managed.Claims(importFeature))
	}
}

// A folder that claims its draft is set up after every folder that claims
// nothing, so a claim Ronja refuses stops the setup last, naming the folders
// already set up and the claiming folder's own changed ronja.json.
func TestProposeTreeSetupWhoseClaimIsRefusedNamesTheFoldersSetUp(t *testing.T) {
	f, repo := setupFixture(t)
	if out, err := runCLI(t, repo, "app", "init", "apps/new", "--feature", importFeature, "--title", "New"); err != nil {
		t.Fatalf("app init: %v\n%s", err, out)
	}
	_, draftID := pushDraftIn(t, repo, "apps/drafty")
	f.managed.gone = map[string]bool{draftID: true}

	out, err := runPropose_(t, repo, "--json")
	if err == nil {
		t.Fatalf("propose with a claim Ronja refuses succeeded:\n%s", out)
	}
	if !strings.Contains(err.Error(), "setting up apps/drafty stopped") || !strings.Contains(err.Error(), "(commit it): apps/new.") ||
		!strings.Contains(err.Error(), "apps/drafty's own ronja.json changed too: commit it") {
		t.Fatalf("the refusal does not name the folders set up: %v", err)
	}
	var report proposeReport
	decodeJSONInto(t, out, &report)
	var folders []string
	for _, s := range report.Setup {
		folders = append(folders, s.Folder)
	}
	if report.Status != proposeStatusRefused || strings.Join(folders, ",") != "apps/new,apps/drafty" {
		t.Fatalf("the --json report = %+v", report)
	}
	if len(f.changeLists.proposals) != 0 {
		t.Fatal("a list was uploaded")
	}
}
