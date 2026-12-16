package commands

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ronjatech/ronja-cli/internal/api"
	"github.com/ronjatech/ronja-cli/internal/wfdir"
)

func limitPath(i int) string { return fmt.Sprintf("lib/f%d.ts", i) }

func overFileLimit(would, limit string) string {
	return "this app would have " + would + " files, over your organization's limit of " + limit + " files per app.\n  The usual cause is generated output"
}

const deletionsFirst = "1 of them is deleted by this folder, and a push adds before it deletes: publish the deletions on their own first (with `ronja propose`, wait until that change list has deployed), then add the files"

// swapLimitFile deletes the file from of a folder and adds the file to.
func swapLimitFile(t *testing.T, root string, from, to int) {
	t.Helper()
	if err := os.Remove(filepath.Join(root, limitPath(from))); err != nil {
		t.Fatal(err)
	}
	writeLocal(t, root, limitPath(to), "export {};\n")
}

// cloneAppOf150 is a folder cloned from a live app of 150 files.
func cloneAppOf150(t *testing.T, f *fakeAppInstance) (root string) {
	t.Helper()
	f.iconless = true
	live := []api.DataAppFile{{Path: "App.tsx", Content: "live\n"}}
	for i := 1; i < 150; i++ {
		live = append(live, api.DataAppFile{Path: limitPath(i), Content: "export {};\n"})
	}
	f.AddApp(&api.DataApp{ID: "app-1", Lifecycle: api.LifecycleLive}, live...)
	f.versions["app-1"] = []api.DataApp{{ID: "dav-1", CreatedBy: fakePrincipal}}
	signInAppProfile(t, f)
	out, err := runCLI(t, t.TempDir(), "app", "clone", "app-1", "--stack", "dev", "--json")
	if err != nil {
		t.Fatalf("clone: %v", err)
	}
	return decodeJSON(t, out)["root"].(string)
}

// signInAppProfile signs in with a stored profile, which names its
// organization, so /me is asked only for what a command wants from it.
func signInAppProfile(t *testing.T, f *fakeAppInstance) {
	t.Helper()
	signOutFrom(t, f.URL())
	writeProfiles(t, "test", testProfile{Name: "test", URL: f.URL(), TenantID: testTenantID, TenantName: "Test Org", Token: "test-token"})
}

func meReads(requests []string) int {
	n := 0
	for _, r := range requests {
		if r == "GET /api/v2/authentication/me" {
			n++
		}
	}
	return n
}

func TestAppPushHoldsANewAppToTheFileLimit(t *testing.T) {
	for name, c := range map[string]struct {
		files, limit, failMe int
		refused              string
		meReads              int
	}{
		"101 at 1,000":                   {files: 101, limit: 1000, meReads: 1},
		"1,001 at 1,000":                 {files: 1001, limit: 1000, meReads: 1, refused: overFileLimit("1,001", "1,000")},
		"100 at 100 asks nothing":        {files: 100, limit: 100},
		"101, no limits in the answer":   {files: 101, meReads: 1},
		"101, the token may not ask /me": {files: 101, limit: 100, failMe: http.StatusForbidden, meReads: 1},
		"101, /me answers with an error": {files: 101, limit: 100, failMe: http.StatusInternalServerError, meReads: 1},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeAppInstance(t)
			f.dataAppFiles, f.failMe = c.limit, c.failMe
			signInAppProfile(t, f)
			files := map[string]string{"App.tsx": "export default function App(){ return null; }\n"}
			for i := 1; i < c.files; i++ {
				files[limitPath(i)] = "export {};\n"
			}
			root := writeAppFolder(t, t.TempDir(), &wfdir.Manifest{Title: "Board"}, files)
			m := appManifestOf(t, root)
			m.SetBinding(f.Key(), wfdir.Binding{FeatureID: "feat-1"})
			if err := wfdir.SaveManifest(root, m); err != nil {
				t.Fatal(err)
			}

			out, err := runCLI(t, root, "app", "push")
			if got := meReads(f.Requests); got != c.meReads {
				t.Errorf("/me was read %d times, want %d", got, c.meReads)
			}
			if c.refused == "" {
				if err != nil || len(f.fileWrites) != c.files {
					t.Fatalf("push wrote %d files (%v), want %d\n%s", len(f.fileWrites), err, c.files, out)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), c.refused) {
				t.Errorf("push: %v, want it refused with %q", err, c.refused)
			}
			if len(f.created) != 0 || len(f.fileWrites) != 0 {
				t.Errorf("a refused push created %d apps and wrote %d files", len(f.created), len(f.fileWrites))
			}
		})
	}
}

// An app over a limit staff lowered is edited and pushed as before, and only a
// file it does not have is refused, judged against the row the push writes to.
func TestAppPushOverALoweredFileLimitRefusesOnlyAnAddedFile(t *testing.T) {
	for name, c := range map[string]struct {
		edit    func(t *testing.T, f *fakeAppInstance, root string)
		force   bool
		refused string
	}{
		"an edit": {edit: func(t *testing.T, _ *fakeAppInstance, root string) {
			writeLocal(t, root, limitPath(1), "export const edited = true;\n")
		}},
		"an added file": {refused: overFileLimit("151", "100"), edit: func(t *testing.T, _ *fakeAppInstance, root string) {
			writeLocal(t, root, limitPath(150), "export {};\n")
		}},
		"an added file, with --force": {force: true, refused: overFileLimit("151", "100"), edit: func(t *testing.T, _ *fakeAppInstance, root string) {
			writeLocal(t, root, limitPath(150), "export {};\n")
		}},
		"a file swapped for another": {refused: overFileLimit("151", "100"), edit: func(t *testing.T, _ *fakeAppInstance, root string) {
			swapLimitFile(t, root, 1, 150)
		}},
		"an edit of a file only the draft has": {edit: func(t *testing.T, f *fakeAppInstance, root string) {
			f.dataAppFiles = 1000
			writeLocal(t, root, limitPath(150), "export {};\n")
			if out, err := runCLI(t, root, "app", "push"); err != nil {
				t.Fatalf("push a file at the higher limit: %v\n%s", err, out)
			}
			f.dataAppFiles = 100
			writeLocal(t, root, limitPath(150), "export const edited = true;\n")
		}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeAppInstance(t)
			f.dataAppFiles = 100
			root := cloneAppOf150(t, f)
			c.edit(t, f, root)
			f.fileWrites = nil

			push := []string{"app", "push"}
			if c.force {
				push = append(push, "--force")
			}
			out, err := runCLI(t, root, push...)
			if c.refused == "" {
				if err != nil || len(f.fileWrites) != 1 {
					t.Errorf("push wrote %d files (%v), want the one that changed\n%s", len(f.fileWrites), err, out)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), c.refused) {
				t.Fatalf("push: %v, want it refused with %q", err, c.refused)
			}
			// Over the limit whatever it deletes, so deleting first makes no room.
			if strings.Contains(err.Error(), "deleted by this folder") {
				t.Errorf("push: %v, which advises deleting first", err)
			}
			if len(f.fileWrites) != 0 || len(f.draftOf) != 0 {
				t.Errorf("a refused push wrote %d files and left drafts %v", len(f.fileWrites), f.draftOf)
			}
		})
	}
}

// A folder that fits its limit is refused a swapped file, and doing what the
// refusal says gets it in.
func TestAppPushAtTheFileLimitSwapsAFileInTwoPublishes(t *testing.T) {
	f := newFakeAppInstance(t)
	f.dataAppFiles = 150
	root := cloneAppOf150(t, f)
	swapLimitFile(t, root, 1, 150)
	if _, err := runCLI(t, root, "app", "push"); err == nil || !strings.Contains(err.Error(), overFileLimit("151", "150")) || !strings.Contains(err.Error(), deletionsFirst) {
		t.Fatalf("push: %v, want it refused with %q", err, deletionsFirst)
	}
	if err := os.Remove(filepath.Join(root, limitPath(150))); err != nil {
		t.Fatal(err)
	}
	for _, step := range []string{"the deletion", "the added file"} {
		if step == "the added file" {
			writeLocal(t, root, limitPath(150), "export {};\n")
		}
		for _, verb := range []string{"push", "publish"} {
			if out, err := runCLI(t, root, "app", verb); err != nil {
				t.Fatalf("%s, %s: %v\n%s", step, verb, err, out)
			}
		}
	}
	live := f.files["app-1"]
	has := func(path string) bool {
		return slices.ContainsFunc(live, func(file api.DataAppFile) bool { return file.Path == path })
	}
	if len(live) != 150 || has(limitPath(1)) || !has(limitPath(150)) {
		t.Errorf("the live app has %d files, %s: %v, %s: %v; want 150 with the one swapped for the other",
			len(live), limitPath(1), has(limitPath(1)), limitPath(150), has(limitPath(150)))
	}
}

// A checkout with no baseline is refused for the open draft, not for a file the
// draft already has: --force pushes onto that draft and adds none.
func TestAppPushOverAnOpenDraftIsNotRefusedForTheFileLimit(t *testing.T) {
	fx := appIdempotenceFixture(t)
	atFileLimit(t, fx)
	draft := fx.app.AddDraft("app-1", "data_app-draft-own", slices.Clone(fx.app.files["app-1"])...)
	fx.app.putFile(draft.ID, limitPath(100), "work in progress\n")
	writeLocal(t, fx.root, limitPath(100), "export {};\n")
	dropLocalState(t, fx.root)

	if _, err := runCLI(t, fx.root, "app", "push"); err == nil || !strings.Contains(err.Error(), "push --force to overwrite it") {
		t.Errorf("push: %v, want it refused for the open draft", err)
	}
	if out, err := runCLI(t, fx.root, "app", "push", "--force"); err != nil || len(fx.app.fileWrites) != 1 {
		t.Errorf("push --force wrote %d files (%v), want the one that differs\n%s", len(fx.app.fileWrites), err, out)
	}
}

// stackWithAppOf150 is an imported tree whose app folder, root, has 150 files,
// not yet deployed to the stack dev.
func stackWithAppOf150(t *testing.T) (f *fakeImportInstance, dir, root string) {
	t.Helper()
	f, dir, _ = freshStackFixture(t)
	root = filepath.Join(dir, proposedApp)
	app, _, err := readLocalFiles(root, wfdir.DataAppKind)
	if err != nil {
		t.Fatal(err)
	}
	for i := len(app); i < 150; i++ {
		writeLocal(t, root, limitPath(i), "export {};\n")
	}
	return f, dir, root
}

// proposesOrIsRefused runs `ronja propose`; an empty refused wants a proposal.
func proposesOrIsRefused(t *testing.T, f *fakeImportInstance, dir, what, refused string) {
	t.Helper()
	f.changeLists.proposals = nil
	out, err := runPropose_(t, dir, "--stack", "dev")
	if refused == "" {
		if err != nil || len(f.changeLists.proposals) != 1 {
			t.Errorf("%s: %v, %d proposals, want it proposed\n%s", what, err, len(f.changeLists.proposals), out)
		}
		return
	}
	if err == nil || !strings.Contains(err.Error(), refused) || len(f.changeLists.proposals) != 0 {
		t.Errorf("%s: %v, %d proposals, want it refused with %q", what, err, len(f.changeLists.proposals), refused)
	}
}

// `ronja propose` counts against the live app, so a proposed deletion makes
// room only once it has deployed, as its refusal says.
func TestProposeAtTheFileLimitSwapsAFileInTwoDeploys(t *testing.T) {
	f, dir, root := stackWithAppOf150(t)
	f.wf.dataAppFiles = 150
	deploy := func(what string, extra ...string) {
		t.Helper()
		if report, err := applyStack(t, dir, "dev", extra...); err != nil || report.Verdict != verdictApplied {
			t.Fatalf("%s: %v\n%s", what, err, describeApply(report))
		}
		dropLocalState(t, dir)
	}
	deploy("the first deploy", "--allow-create")

	swapLimitFile(t, root, 149, 150)
	proposesOrIsRefused(t, f, dir, "a swapped file", overFileLimit("151", "150"))
	proposesOrIsRefused(t, f, dir, "a swapped file", deletionsFirst)
	if err := os.Remove(filepath.Join(root, limitPath(150))); err != nil {
		t.Fatal(err)
	}
	proposesOrIsRefused(t, f, dir, "the deletion", "")
	writeLocal(t, root, limitPath(150), "export {};\n")
	proposesOrIsRefused(t, f, dir, "the added file, the deletion only proposed", deletionsFirst)
	if err := os.Remove(filepath.Join(root, limitPath(150))); err != nil {
		t.Fatal(err)
	}
	deploy("the deletion")
	writeLocal(t, root, limitPath(150), "export {};\n")
	proposesOrIsRefused(t, f, dir, "the added file, the deletion deployed", "")
}

// `ronja propose` asks what its deploy will: files added to the live app, never
// the size of the folder, nor the proposer's own draft, which the deploy
// discards.
func TestProposeOverALoweredFileLimitRefusesOnlyAnAddedFile(t *testing.T) {
	f, dir, root := stackWithAppOf150(t)

	// A new app counts from none, in the dry run and before the row is made.
	f.wf.dataAppFiles = 149
	refusedNew := overFileLimit("150", "149")
	for _, extra := range [][]string{{"--allow-create", "--dry-run"}, {"--allow-create"}} {
		report, err := applyStack(t, dir, "dev", extra...)
		line := folderLine(t, report, proposedApp)
		if err == nil || line.Verdict != verdictRefused || line.Reason != syncReasonNotDeployed || !strings.Contains(line.Detail, refusedNew) {
			t.Errorf("apply %v of a new app of 150 files: %s (%s) %s, want it refused with %q", extra, line.Verdict, line.Reason, line.Detail, refusedNew)
		}
		if n := len(f.app.created); n != 0 {
			t.Fatalf("apply %v created %d apps", extra, n)
		}
	}

	f.wf.dataAppFiles = 150
	if report, err := applyStack(t, dir, "dev", "--allow-create"); err != nil || report.Verdict != verdictApplied {
		t.Fatalf("the first deploy: %v\n%s", err, describeApply(report))
	}
	dropLocalState(t, dir)
	f.wf.dataAppFiles = 100
	propose := func(what, refused string) {
		t.Helper()
		proposesOrIsRefused(t, f, dir, what, refused)
	}
	writeLocal(t, root, limitPath(149), "export const edited = true;\n")
	propose("an edit of an app of 150 files", "")
	writeLocal(t, root, limitPath(150), "export {};\n")
	propose("an added file", overFileLimit("151", "100"))

	live := mustLoadLock(t, root).Stacks["dev"].DataAppID
	draft := f.app.AddDraft(live, "data_app-draft-own", slices.Clone(f.app.files[live])...)
	f.app.putFile(draft.ID, limitPath(150), "work in progress\n")
	propose("an added file the proposer's own draft has", overFileLimit("151", "100"))
	if err := os.Remove(filepath.Join(root, limitPath(150))); err != nil {
		t.Fatal(err)
	}
	f.app.files[draft.ID] = f.app.files[draft.ID][:1]
	propose("an edit, with a draft that lacks the live app's files", "")

	// A change list's first deploy writes no lock back, so the folder it was
	// proposed from names no row and its unit is an adopt.
	f.app.dropDraft(draft.ID)
	if err := os.Remove(filepath.Join(root, wfdir.LockName)); err != nil {
		t.Fatal(err)
	}
	propose("an edit, with no row in the lock", "")
	writeLocal(t, root, limitPath(150), "export {};\n")
	propose("an added file, with no row in the lock", overFileLimit("151", "100"))
}
