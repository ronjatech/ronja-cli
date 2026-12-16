package commands

import (
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/ronjatech/ronja-cli/internal/api"
	"github.com/ronjatech/ronja-cli/internal/wfdir"
)

const testAppIcon = `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 64 64"><circle cx="32" cy="32" r="20" fill="ink"/></svg>`

// iconStackFolder is a data-app folder on stack "prod" holding files, bound to
// live when live is not empty, in a tree of its own. Returns the tree.
func iconStackFolder(t *testing.T, f *fakeAppInstance, live string, files map[string]string) string {
	t.Helper()
	tree := t.TempDir()
	root := filepath.Join(tree, "explorer")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	manifest := &wfdir.Manifest{
		Kind: wfdir.KindDataApp, Title: "Revenue explorer",
		Stacks: map[string]wfdir.Stack{"prod": {URL: f.URL(), TenantID: testTenantID, FeatureID: "feat-1"}},
	}
	writeAppFolder(t, root, manifest, files)
	if live != "" {
		lock := &wfdir.Lock{}
		lock.SetBinding("prod", wfdir.Binding{DataAppID: live, FeatureID: "feat-1"})
		if err := wfdir.SaveLock(root, lock); err != nil {
			t.Fatal(err)
		}
	}
	return tree
}

// A new app is published only with an icon, and an app that has one keeps
// one, so sync apply refuses such an app folder with no icon.svg that it would
// create or update, before any write, and its dry run says the same. An app
// made before icons were required deploys without one. A folder live already
// holds is not judged: it deploys nothing.
func TestSyncApplyRefusesAnAppFolderWithNoIcon(t *testing.T) {
	t.Run("a create", func(t *testing.T) {
		f := newFakeAppInstance(t)
		signInApp(t, f)
		tree := iconStackFolder(t, f, "", map[string]string{"App.tsx": "const x = 1;\n"})
		assertApplyAgrees(t, tree, "explorer", syncReasonMissingIcon, "--stack", "prod", "--allow-create")
		if len(f.created) != 0 || len(f.fileWrites) != 0 {
			t.Fatalf("created %d apps and wrote %d files, want none", len(f.created), len(f.fileWrites))
		}
	})

	t.Run("an update whose live app has no icon", func(t *testing.T) {
		f := newFakeAppInstance(t)
		f.iconless = true
		f.AddApp(&api.DataApp{ID: "data_app-1", Name: "Revenue explorer", Lifecycle: api.LifecycleLive},
			api.DataAppFile{Path: "App.tsx", Content: "const x = 1;\n"})
		signInApp(t, f)
		out, err := runCLI(t, t.TempDir(), "app", "clone", "data_app-1", "--stack", "prod", "--json")
		if err != nil {
			t.Fatalf("clone: %v\n%s", err, out)
		}
		root := decodeJSON(t, out)["root"].(string)
		writeLocal(t, root, "App.tsx", "const x = 2;\n")
		assertApplyAgrees(t, filepath.Dir(root), filepath.Base(root), "", "--stack", "prod")
		if got := f.FileContents("data_app-1"); got["App.tsx"] != "const x = 2;\n" {
			t.Fatalf("the update did not deploy: %v", got)
		}
		if _, ok := f.FileContents("data_app-1")[appIconPath]; ok || len(f.writesFor(appIconPath)) != 0 {
			t.Fatalf("the deploy wrote an icon: %v", f.fileWrites)
		}
	})

	t.Run("a first draft with no icon", func(t *testing.T) {
		f := newFakeAppInstance(t)
		f.AddApp(&api.DataApp{ID: "data_app-1", Name: "Revenue explorer", Lifecycle: api.LifecycleDraft},
			api.DataAppFile{Path: "App.tsx", Content: "const x = 1;\n"})
		signInApp(t, f)
		tree := iconStackFolder(t, f, "data_app-1", map[string]string{"App.tsx": "const x = 2;\n"})
		assertApplyAgrees(t, tree, "explorer", syncReasonMissingIcon, "--stack", "prod")
		if line := iconDryRunLine(t, tree); line.Detail != errNoAppIcon.Error() {
			t.Errorf("detail = %q, want %q", line.Detail, errNoAppIcon)
		}
		if len(f.fileWrites) != 0 {
			t.Fatalf("wrote %v, want nothing", f.fileWrites)
		}
	})

	t.Run("an update whose live app has an icon", func(t *testing.T) {
		f := newFakeAppInstance(t)
		f.AddApp(&api.DataApp{ID: "data_app-1", Name: "Revenue explorer", Lifecycle: api.LifecycleLive},
			api.DataAppFile{Path: "App.tsx", Content: "const x = 1;\n"}, api.DataAppFile{Path: "icon.svg", Content: testAppIcon})
		signInApp(t, f)
		tree := iconStackFolder(t, f, "data_app-1", map[string]string{"App.tsx": "const x = 1;\n"})
		assertApplyAgrees(t, tree, "explorer", syncReasonMissingIcon, "--stack", "prod")
		want := `d=$(mktemp -d) && ronja app clone data_app-1 "$d/app" && cp "$d/app/icon.svg" explorer/ && rm -rf "$d"`
		if line := iconDryRunLine(t, tree); !strings.Contains(line.Detail, want) || !strings.Contains(line.Detail, fetchAppIconDraftNote) {
			t.Errorf("detail = %q, want the fetch %q and what it brings from a draft", line.Detail, want)
		}
		if _, ok := f.FileContents("data_app-1")["icon.svg"]; !ok || len(f.fileWrites) != 0 {
			t.Fatalf("the live icon is gone or a file was written: %v", f.fileWrites)
		}
	})

	// The hint follows the row the push writes to, as app push's does: your
	// draft, else live.
	t.Run("an update whose live app has no icon but your draft has one", func(t *testing.T) {
		f := newFakeAppInstance(t)
		f.iconless = true
		f.AddApp(&api.DataApp{ID: "data_app-1", Name: "Revenue explorer", Lifecycle: api.LifecycleLive},
			api.DataAppFile{Path: "App.tsx", Content: "const x = 1;\n"})
		f.AddDraft("data_app-1", "data_app-draft-1",
			api.DataAppFile{Path: "App.tsx", Content: "const x = 1;\n"}, api.DataAppFile{Path: "icon.svg", Content: testAppIcon})
		signInApp(t, f)
		tree := iconStackFolder(t, f, "data_app-1", map[string]string{"App.tsx": "const x = 2;\n"})
		assertApplyAgrees(t, tree, "explorer", syncReasonMissingIcon, "--stack", "prod")
		want := `d=$(mktemp -d) && ronja app clone data_app-1 "$d/app" && cp "$d/app/icon.svg" explorer/ && rm -rf "$d"`
		if line := iconDryRunLine(t, tree); !strings.Contains(line.Detail, want) {
			t.Errorf("detail = %q, want the fetch %q", line.Detail, want)
		}
		if len(f.fileWrites) != 0 || f.checkouts != 0 {
			t.Fatalf("wrote %d files and made %d checkouts, want none", len(f.fileWrites), f.checkouts)
		}
	})

	t.Run("an update to a first draft that has an icon", func(t *testing.T) {
		f := newFakeAppInstance(t)
		f.AddApp(&api.DataApp{ID: "data_app-1", Name: "Revenue explorer", Lifecycle: api.LifecycleDraft},
			api.DataAppFile{Path: "App.tsx", Content: "const x = 1;\n"}, api.DataAppFile{Path: "icon.svg", Content: testAppIcon})
		signInApp(t, f)
		tree := iconStackFolder(t, f, "data_app-1", map[string]string{"App.tsx": "const x = 2;\n"})
		assertApplyAgrees(t, tree, "explorer", syncReasonMissingIcon, "--stack", "prod")
		want := `d=$(mktemp -d) && ronja app clone data_app-1 "$d/app" && cp "$d/app/icon.svg" explorer/ && rm -rf "$d"`
		if line := iconDryRunLine(t, tree); !strings.Contains(line.Detail, want) {
			t.Errorf("detail = %q, want the fetch %q", line.Detail, want)
		}
	})

	t.Run("a folder live holds is not judged", func(t *testing.T) {
		f := newFakeAppInstance(t)
		f.iconless = true
		f.AddApp(&api.DataApp{ID: "data_app-1", Name: "Revenue explorer", Lifecycle: api.LifecycleLive},
			api.DataAppFile{Path: "App.tsx", Content: "const x = 1;\n"})
		signInApp(t, f)
		tree := iconStackFolder(t, f, "data_app-1", map[string]string{"App.tsx": "const x = 1;\n"})
		assertApplyAgrees(t, tree, "explorer", "", "--stack", "prod")
		if len(f.fileWrites) != 0 {
			t.Fatalf("wrote %v, want nothing", f.fileWrites)
		}
	})
}

func iconDryRunLine(t *testing.T, tree string) syncApplyFolderReport {
	t.Helper()
	out, _ := runCLI(t, tree, "sync", "apply", "--dry-run", "--json", "--stack", "prod")
	return applyFolderLine(t, applyReportOf(t, out), "explorer")
}

// A push from a folder that lacks the app's icon would delete it, which the
// server refuses after the push's other writes: the push refuses before any
// write, and names the command that fetches the icon.
func TestAppPushRefusesAFolderLackingTheAppsIcon(t *testing.T) {
	f := newFakeAppInstance(t)
	f.AddApp(&api.DataApp{ID: "data_app-1", Lifecycle: api.LifecycleLive},
		api.DataAppFile{Path: "App.tsx", Content: "live\n"}, api.DataAppFile{Path: "icon.svg", Content: testAppIcon})
	signInApp(t, f)
	root := cloneApp(t, f, "data_app-1")
	writeLocal(t, root, "App.tsx", "changed\n")
	if err := os.Remove(filepath.Join(root, "icon.svg")); err != nil {
		t.Fatal(err)
	}

	_, err := runCLI(t, root, "app", "push")
	if err == nil {
		t.Fatal("a push that would delete the app's icon went through")
	}
	for _, want := range []string{"the app has an icon.svg this folder lacks: fetch it into the folder (", `d=$(mktemp -d) && ronja app clone data_app-1 "$d/app" && cp "$d/app/icon.svg" ./ && rm -rf "$d")`, fetchAppIconDraftNote} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the refusal must say %q, got: %v", want, err)
		}
	}
	if len(f.fileWrites) != 0 || f.checkouts != 0 {
		t.Fatalf("wrote %d files and made %d checkouts, want none", len(f.fileWrites), f.checkouts)
	}

	// A folder holding an icon of its own replaces the app's.
	writeLocal(t, root, "icon.svg", strings.Replace(testAppIcon, `r="20"`, `r="24"`, 1))
	if out, err := runCLI(t, root, "app", "push"); err != nil {
		t.Fatalf("a push with a new icon: %v\n%s", err, out)
	}
}

// A push of an app made before icons were required needs no icon.
func TestAppPushOfAnAppWithNoIcon(t *testing.T) {
	f := newFakeAppInstance(t)
	f.iconless = true
	f.AddApp(&api.DataApp{ID: "data_app-1", Lifecycle: api.LifecycleLive}, api.DataAppFile{Path: "App.tsx", Content: "live\n"})
	signInApp(t, f)
	root := cloneApp(t, f, "data_app-1")
	writeLocal(t, root, "App.tsx", "changed\n")
	if out, err := runCLI(t, root, "app", "push"); err != nil {
		t.Fatalf("a push of an app with no icon: %v\n%s", err, out)
	}
	if len(f.writesFor("App.tsx")) != 1 || len(f.writesFor(appIconPath)) != 0 {
		t.Fatalf("want one App.tsx write and no icon write: %v", f.fileWrites)
	}
}

// A push into the caller's open draft from a folder lacking the draft's icon
// is refused; the named command brings the draft's icon, and the push then
// writes the folder's change and leaves the icon alone.
func TestAppPushIntoADraftAfterTheNamedIconFetch(t *testing.T) {
	draftIcon := strings.Replace(testAppIcon, `r="20"`, `r="24"`, 1)
	f := newFakeAppInstance(t)
	f.AddApp(&api.DataApp{ID: "data_app-1", Lifecycle: api.LifecycleLive},
		api.DataAppFile{Path: "App.tsx", Content: "live\n"}, api.DataAppFile{Path: "icon.svg", Content: testAppIcon})
	f.AddDraft("data_app-1", "data_app-draft",
		api.DataAppFile{Path: "App.tsx", Content: "draft\n"}, api.DataAppFile{Path: "icon.svg", Content: draftIcon})
	signInApp(t, f)
	root := cloneApp(t, f, "data_app-1")
	writeLocal(t, root, "App.tsx", "changed\n")
	if err := os.Remove(filepath.Join(root, "icon.svg")); err != nil {
		t.Fatal(err)
	}

	_, err := runCLI(t, root, "app", "push")
	if err == nil || !strings.Contains(err.Error(), fetchAppIconDraftNote) {
		t.Fatalf("a push that would delete the draft's icon: %v", err)
	}
	runFetchAppIcon(t, root, err.Error())
	if got := readFile(t, root, appIconPath); got != draftIcon {
		t.Fatalf("the fetched icon is %q, want the open draft's %q", got, draftIcon)
	}

	if out, err := runCLI(t, root, "app", "push"); err != nil {
		t.Fatalf("the push after the fetch: %v\n%s", err, out)
	}
	if w := f.writesFor(appIconPath); len(w) != 0 {
		t.Errorf("the push wrote the icon: %v", w)
	}
	if len(f.writesFor("App.tsx")) != 1 || f.FileContents("data_app-draft")[appIconPath] != draftIcon {
		t.Errorf("want one App.tsx write and the draft's icon kept: %v %v", f.fileWrites, f.FileContents("data_app-draft"))
	}
}

// propose plans the folder as the deploy will, so it refuses an app with no
// icon on the person's machine and uploads nothing.
func TestProposeRefusesAnAppWithNoIcon(t *testing.T) {
	f, dir := proposeFixture(t)
	app := filepath.Join(dir, "apps/sales-dashboard")
	writeLocal(t, app, "App.tsx", readFile(t, app, "App.tsx")+"\n// changed\n")
	if err := os.Remove(filepath.Join(app, "icon.svg")); err != nil {
		t.Fatal(err)
	}

	out, err := runPropose_(t, dir, "--stack", "dev")
	if err == nil {
		t.Fatalf("propose of an app with no icon succeeded:\n%s", out)
	}
	if !strings.Contains(err.Error()+out, "apps/sales-dashboard") || !strings.Contains(err.Error()+out, "icon.svg") {
		t.Fatalf("the refusal does not name the folder and its icon: %v\n%s", err, out)
	}
	if len(f.changeLists.proposals) != 0 {
		t.Fatal("a list with an app with no icon was uploaded")
	}
}

// propose of a change to an app made before icons were required needs no
// icon.
func TestProposeOfAnAppWithNoIcon(t *testing.T) {
	f, dir := proposeFixture(t)
	app := filepath.Join(dir, "apps/sales-dashboard")
	lock, err := wfdir.LoadLock(app)
	if err != nil {
		t.Fatal(err)
	}
	liveID := lock.Binding("dev").DataAppID
	if liveID == "" {
		t.Fatal("the fixture's app is not bound on dev")
	}
	f.app.deleteFile(liveID, appIconPath)
	if err := os.Remove(filepath.Join(app, appIconPath)); err != nil {
		t.Fatal(err)
	}
	writeLocal(t, app, "App.tsx", readFile(t, app, "App.tsx")+"\n// changed\n")

	if out, err := runPropose_(t, dir, "--stack", "dev"); err != nil {
		t.Fatalf("propose of an app with no icon whose live app has none: %v\n%s", err, out)
	}
	if len(f.changeLists.proposals) != 1 {
		t.Fatalf("want one list uploaded, got %d", len(f.changeLists.proposals))
	}
}

// runAppInit is `ronja app init` in repo, with the icon an app needs to be
// published written into the new folder.
func runAppInit(t *testing.T, repo string, args ...string) (string, error) {
	t.Helper()
	out, err := runCLI(t, repo, append([]string{"app", "init"}, args...)...)
	if err == nil {
		writeLocal(t, filepath.Join(repo, args[0]), appIconPath, testAppIcon)
	}
	return out, err
}

var fetchAppIconPattern = regexp.MustCompile(`d=\$\(mktemp -d\) && ronja app clone (\S+) "\$d/app"((?: --\S+ \S+)*) && cp "\$d/app/icon\.svg" (\S+/) && rm -rf "\$d"`)

// runFetchAppIcon runs, from workdir, the command a refusal names, its clone
// through the fake, and answers the flags the clone was given.
func runFetchAppIcon(t *testing.T, workdir, refusal string) []string {
	t.Helper()
	m := fetchAppIconPattern.FindStringSubmatch(refusal)
	if m == nil {
		t.Fatalf("the refusal names no fetch command: %s", refusal)
	}
	d := t.TempDir()
	flags := strings.Fields(m[2])
	if out, err := runCLI(t, workdir, append([]string{"app", "clone", m[1], filepath.Join(d, "app")}, flags...)...); err != nil {
		t.Fatalf("the named clone: %v\n%s", err, out)
	}
	writeLocal(t, filepath.Join(workdir, m[3]), appIconPath, readFile(t, d, "app", appIconPath))
	return flags
}

// The command a missing_icon refusal names gives the folder the app's icon
// byte for byte, so the folder is then held: the run pushes nothing, and
// carries the run's --profile to the clone.
func TestTheNamedIconFetchGivesTheFolderTheAppsIcon(t *testing.T) {
	for name, profile := range map[string]bool{"signed in": false, "with --profile": true} {
		t.Run(name, func(t *testing.T) {
			f := newFakeAppInstance(t)
			f.AddApp(&api.DataApp{ID: "data_app-1", Name: "Revenue explorer", Lifecycle: api.LifecycleLive},
				api.DataAppFile{Path: "App.tsx", Content: "const x = 1;\n"}, api.DataAppFile{Path: "icon.svg", Content: testAppIcon})
			args := []string{"--stack", "prod"}
			if profile {
				signInAppProfile(t, f)
				args = append(args, "--profile", "test")
			} else {
				signInApp(t, f)
			}
			tree := iconStackFolder(t, f, "data_app-1", map[string]string{"App.tsx": "const x = 1;\n"})

			out, _ := runCLI(t, tree, append([]string{"sync", "apply", "--dry-run", "--json"}, args...)...)
			line := applyFolderLine(t, applyReportOf(t, out), "explorer")
			if line.Reason != syncReasonMissingIcon {
				t.Fatalf("dry run = %+v, want %s", line, syncReasonMissingIcon)
			}
			flags := runFetchAppIcon(t, tree, line.Detail)
			if want := map[bool]string{true: "--profile test"}[profile]; strings.Join(flags, " ") != want {
				t.Errorf("the clone was given %q, want %q", flags, want)
			}

			if got := readFile(t, tree, "explorer", appIconPath); got != testAppIcon {
				t.Fatalf("the fetched icon is %q, want the app's bytes %q", got, testAppIcon)
			}
			assertApplyAgrees(t, tree, "explorer", "", args...)
			out, _ = runCLI(t, tree, append([]string{"sync", "apply", "--json"}, args...)...)
			if line := applyFolderLine(t, applyReportOf(t, out), "explorer"); line.Detail != applyNothingToPush {
				t.Errorf("apply = %+v, want %q", line, applyNothingToPush)
			}
			if len(f.fileWrites) != 0 || f.checkouts != 0 {
				t.Fatalf("wrote %v and made %d checkouts, want nothing", f.fileWrites, f.checkouts)
			}
		})
	}
}

// The fetch brings the caller's open draft's icon when they have one, as the
// refusal says: the folder then holds the draft's icon, which the run writes.
func TestTheNamedIconFetchBringsTheOpenDraftsIcon(t *testing.T) {
	draftIcon := strings.Replace(testAppIcon, `r="20"`, `r="24"`, 1)
	f := newFakeAppInstance(t)
	f.AddApp(&api.DataApp{ID: "data_app-1", Name: "Revenue explorer", Lifecycle: api.LifecycleLive},
		api.DataAppFile{Path: "App.tsx", Content: "const x = 1;\n"}, api.DataAppFile{Path: "icon.svg", Content: testAppIcon})
	f.AddDraft("data_app-1", "data_app-draft",
		api.DataAppFile{Path: "App.tsx", Content: "const x = 1;\n"}, api.DataAppFile{Path: "icon.svg", Content: draftIcon})
	signInApp(t, f)
	tree := iconStackFolder(t, f, "data_app-1", map[string]string{"App.tsx": "const x = 1;\n"})

	line := iconDryRunLine(t, tree)
	if line.Reason != syncReasonMissingIcon || !strings.Contains(line.Detail, fetchAppIconDraftNote) {
		t.Fatalf("dry run = %+v, want %s saying what a draft brings", line, syncReasonMissingIcon)
	}
	runFetchAppIcon(t, tree, line.Detail)

	if got := readFile(t, tree, "explorer", appIconPath); got != draftIcon {
		t.Fatalf("the fetched icon is %q, want the open draft's %q", got, draftIcon)
	}
	if line := iconDryRunLine(t, tree); line.Reason != "" || line.Verdict != verdictApplied {
		t.Fatalf("dry run after the fetch = %+v, want an update", line)
	}
}

// A binding whose app is gone is not judged for its icon: the folder goes the
// way any folder whose bound app is gone goes. A lookup that fails is
// lookup_failed.
func TestSyncApplyIconCheckOfAGoneOrUnreadableApp(t *testing.T) {
	gone := func(t *testing.T) string {
		f := newFakeAppInstance(t)
		signInApp(t, f)
		return iconStackFolder(t, f, "data_app-gone", map[string]string{"App.tsx": "const x = 1;\n"})
	}
	tree := gone(t)
	writeLocal(t, filepath.Join(tree, "explorer"), appIconPath, testAppIcon)
	withIcon := iconDryRunLine(t, tree)
	if withIcon.Reason == syncReasonMissingIcon || withIcon.Reason == syncReasonLookupFailed {
		t.Fatalf("a folder with an icon bound to a gone app = %+v", withIcon)
	}

	t.Run("not found", func(t *testing.T) {
		if line := iconDryRunLine(t, gone(t)); line.Verdict != withIcon.Verdict || line.Reason != withIcon.Reason {
			t.Fatalf("dry run = %+v, want what a folder with an icon gets: %s/%s", line, withIcon.Verdict, withIcon.Reason)
		}
	})

	t.Run("a failed lookup", func(t *testing.T) {
		f := newFakeAppInstance(t)
		f.AddApp(&api.DataApp{ID: "data_app-1", Name: "Revenue explorer", Lifecycle: api.LifecycleLive},
			api.DataAppFile{Path: "App.tsx", Content: "const x = 1;\n"})
		f.failGetApp = map[string]int{"data_app-1": http.StatusInternalServerError}
		signInApp(t, f)
		tree := iconStackFolder(t, f, "data_app-1", map[string]string{"App.tsx": "const x = 2;\n"})
		if line := iconDryRunLine(t, tree); line.Verdict != verdictUnknown || line.Reason != syncReasonLookupFailed {
			t.Fatalf("dry run = %+v, want %s/%s", line, verdictUnknown, syncReasonLookupFailed)
		}
	})
}
