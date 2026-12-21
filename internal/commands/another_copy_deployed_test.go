package commands

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ronjatech/ronja-cli/internal/api"
	"github.com/ronjatech/ronja-cli/internal/wfdir"
)

// A DEPLOY OF THE SAME FOLDER FROM ANOTHER COPY IS NOT A CHANGE MADE IN RONJA.
// Checkout A applies; checkout B, the same files with no .ronja/, changes the
// main file and applies through the same stack; A takes B's file and edits on
// top. A's private record still describes the version A deployed, while the
// stack's record names B's, which is live.

// copyFolderWithoutState copies root's files (not .ronja/) into a new tree:
// another checkout of the same repository, on the same fake.
func copyFolderWithoutState(t *testing.T, fx idempotenceFixture) idempotenceFixture {
	t.Helper()
	tree := t.TempDir()
	dst := filepath.Join(tree, filepath.Base(fx.root))
	err := filepath.WalkDir(fx.root, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(fx.root, p)
		if d.IsDir() {
			if d.Name() == wfdir.StateDirName {
				return filepath.SkipDir
			}
			return os.MkdirAll(filepath.Join(dst, rel), 0o755)
		}
		body, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(dst, rel), body, 0o644)
	})
	if err != nil {
		t.Fatal(err)
	}
	return idempotenceFixture{tree: tree, root: dst, requests: fx.requests, resetRequests: fx.resetRequests}
}

// anotherCopyDeployed stages the history above and answers checkout A, with
// "theirs\nmine\n" in its main file.
func anotherCopyDeployed(t *testing.T, setup func(t *testing.T) idempotenceFixture) idempotenceFixture {
	t.Helper()
	fx := deployedFromAnotherCheckout(t, setup, func(main string) map[string]string { return map[string]string{main: "theirs\n"} })
	writeLocal(t, fx.root, mainFileOf(fx), "theirs\nmine\n")
	return fx
}

// deployedFromAnotherCheckout is the history above up to B's apply, B having
// written theirs (given the main file's path), and answers checkout A, which
// has taken none of it.
func deployedFromAnotherCheckout(t *testing.T, setup func(t *testing.T) idempotenceFixture, theirs func(main string) map[string]string) idempotenceFixture {
	t.Helper()
	inCleanGit(t)
	fx := setup(t)
	adoptFixture(t, fx)
	if code, line, _, out := applyOnce(t, fx); code != syncExitClean {
		t.Fatalf("A's apply: exit %d %+v\n%s", code, line, out)
	}
	other := copyFolderWithoutState(t, fx)
	for path, content := range theirs(mainFileOf(fx)) {
		writeLocal(t, other.root, path, content)
	}
	if code, line, _, out := applyOnce(t, other); code != syncExitClean {
		t.Fatalf("B's apply: exit %d %+v\n%s", code, line, out)
	}
	for path, content := range theirs(mainFileOf(fx)) {
		if got := liveFile(fx, path); got != content {
			t.Fatalf("after B's apply live %s = %q, want %q", path, got, content)
		}
	}
	return fx
}

// fileWritesOf is the file writes the fixture's fake has recorded.
func fileWritesOf(fx idempotenceFixture) []recordedFileWrite {
	switch {
	case fx.wf != nil:
		return fx.wf.fileWrites
	case fx.mod != nil:
		return fx.mod.fileWrites
	default:
		return fx.app.fileWrites
	}
}

// liveFile is one file of the fixture's live row.
func liveFile(fx idempotenceFixture, path string) string {
	switch {
	case fx.wf != nil:
		return fx.wf.FileContents("wf-1")[path]
	case fx.mod != nil:
		return fx.mod.ModuleFileContents("module-1")[path]
	default:
		return fx.app.FileContents("app-1")[path]
	}
}

// assertsLive reports that the writes since before include one of path that
// asserted it held content.
func assertsLive(fx idempotenceFixture, before int, path, content string) bool {
	for _, w := range fileWritesOf(fx)[before:] {
		if w.Path == path && w.BaseSha256 != nil && *w.BaseSha256 == wfdir.HashString(content) {
			return true
		}
	}
	return false
}

// notTakenInNote is what the push says of a file it puts this checkout's
// older copy back over (noteNotTakenIn).
const notTakenInNote = "changed in Ronja by a deploy from another checkout since this checkout last synced"

// kindStatus is `<kind> status --json` in the folder: its local diff and the
// remote drift.
func kindStatus(t *testing.T, fx idempotenceFixture) (local, drift wfdir.Diff) {
	t.Helper()
	out, err := runCLI(t, fx.root, fx.draftKind.push[0], "status", "--json")
	if err != nil {
		t.Fatalf("%s status: %v\n%s", fx.draftKind.push[0], err, out)
	}
	var report struct {
		Local  wfdir.Diff `json:"local"`
		Remote struct {
			Drift *wfdir.Diff `json:"drift"`
		} `json:"remote"`
	}
	if err := json.Unmarshal([]byte(out), &report); err != nil || report.Remote.Drift == nil {
		t.Fatalf("decode %s status: %v\n%s", fx.draftKind.push[0], err, out)
	}
	return report.Local, *report.Remote.Drift
}

func TestApplyAfterAnotherCopyDeployedThroughTheStack(t *testing.T) {
	for kind, setup := range draftKindFixtures() {
		t.Run(kind, func(t *testing.T) {
			t.Run("sync apply", func(t *testing.T) {
				fx := anotherCopyDeployed(t, setup)
				path := mainFileOf(fx)

				if code, line, _ := dryRunLine(t, fx); code != syncExitClean || line.Verdict != verdictApplied {
					t.Fatalf("A's dry run: exit %d, %s %s %s", code, line.Verdict, line.Reason, line.Detail)
				}
				if _, verdict, detail := statusFolderVerdict(t, fx); verdict != verdictDrifted ||
					!strings.Contains(detail, "never been deployed ("+path+")") || strings.Contains(detail, "changed on the server") {
					t.Errorf("sync status: %s %q, want A's edit waiting to deploy and nothing changed in Ronja", verdict, detail)
				}
				local, drift := kindStatus(t, fx)
				if drift.Dirty() || strings.Join(local.Modified, ",") != path || len(local.Added)+len(local.Deleted) != 0 {
					t.Errorf("%s status: local %+v, drift %+v, want %s modified here and no drift", kind, local, drift, path)
				}

				before := len(fileWritesOf(fx))
				var code int
				var line syncApplyFolderReport
				var out string
				stderr := captureStderr(t, func() { code, line, _, out = applyOnce(t, fx) })
				if code != syncExitClean || line.Verdict != verdictApplied {
					t.Fatalf("A's apply: exit %d %+v\n%s", code, line, out)
				}
				// A merged B's file and edited on top: nothing of B's is put back.
				if strings.Contains(stderr, notTakenInNote) {
					t.Errorf("A's apply over B's file it merged said it puts an older copy back:\n%s", stderr)
				}
				// The live listing stands in for the record: the write asserts
				// the live bytes, never nothing.
				if !assertsLive(fx, before, path, "theirs\n") {
					t.Errorf("A's write of %s did not assert the live bytes: %+v", path, fileWritesOf(fx)[before:])
				}
				if got := fx.draftKind.liveMain(); got != "theirs\nmine\n" {
					t.Errorf("live %s = %q, want A's file", path, got)
				}
				if _, verdict, detail := statusFolderVerdict(t, fx); verdict != verdictClean {
					t.Errorf("sync status after A's apply: %s %q, want clean (the record rewritten)", verdict, detail)
				}
			})
			t.Run("push", func(t *testing.T) {
				fx := anotherCopyDeployed(t, setup)
				path := mainFileOf(fx)
				before := len(fileWritesOf(fx))
				if out, err := runCLI(t, fx.root, fx.draftKind.push...); err != nil {
					t.Fatalf("%s: %v\n%s", strings.Join(fx.draftKind.push, " "), err, out)
				}
				if !assertsLive(fx, before, path, "theirs\n") {
					t.Errorf("A's write of %s did not assert the live bytes: %+v", path, fileWritesOf(fx)[before:])
				}
			})
			// A never takes B's change and edits nothing: the apply puts A's
			// older copy back over B's deploy, and says so once.
			t.Run("not taken in", func(t *testing.T) {
				fx := deployedFromAnotherCheckout(t, setup, func(main string) map[string]string { return map[string]string{main: "theirs\n"} })
				path := mainFileOf(fx)
				var code int
				var line syncApplyFolderReport
				var out string
				stderr := captureStderr(t, func() { code, line, _, out = applyOnce(t, fx) })
				if code != syncExitClean || line.Verdict != verdictApplied {
					t.Fatalf("A's apply: exit %d %+v\n%s", code, line, out)
				}
				if n := strings.Count(stderr, notTakenInNote); n != 1 || !strings.Contains(stderr, "Note: "+path+" "+notTakenInNote) {
					t.Errorf("the note naming %s, %d time(s) in:\n%s", path, n, stderr)
				}
				if got := fx.draftKind.liveMain(); got != "live\n" {
					t.Errorf("live %s = %q, want A's older copy", path, got)
				}
			})
		})
	}
}

// A push the live listing stood in for, that stops part-way, records every
// live file it had not written yet: the retry is on the draft it opened, so
// the record decides, and B's files are not someone else's change there.
func TestARetryAfterAStoodInPushStoppedPartWayLands(t *testing.T) {
	for kind, setup := range draftKindFixtures() {
		t.Run(kind, func(t *testing.T) {
			// Each kind's second write: a workflow's entrypoint and a module's
			// __init__.py go first, a data app's entrypoint last.
			other, failSecond := "lib/chart.tsx", func(fx idempotenceFixture, status int) { fx.draftKind.failPut(status) }
			switch kind {
			case "workflow":
				other, failSecond = "helper.py", func(fx idempotenceFixture, status int) { fx.wf.failPut["helper.py"] = status }
			case "module":
				other = "helpers.py"
			}
			fx := deployedFromAnotherCheckout(t, setup, func(main string) map[string]string {
				return map[string]string{main: "theirs\n", other: "theirs too\n"}
			})
			path := mainFileOf(fx)
			writeLocal(t, fx.root, path, "theirs\nmine\n")
			writeLocal(t, fx.root, other, "theirs too\nmine\n")

			failSecond(fx, http.StatusUnprocessableEntity)
			if code, line, writes, out := applyOnce(t, fx); code == syncExitClean || len(writes) == 0 {
				t.Fatalf("A's apply whose second write fails: exit %d %+v, writes %v\n%s", code, line, writes, out)
			}
			if len(fx.drafts()) != 1 {
				t.Fatalf("drafts open %v, want the one the stopped apply wrote into", fx.drafts())
			}
			failSecond(fx, 0)
			if code, line, _, out := applyOnce(t, fx); code != syncExitClean || line.Verdict != verdictApplied {
				t.Fatalf("the retry: exit %d %+v\n%s", code, line, out)
			}
			if liveFile(fx, path) != "theirs\nmine\n" || liveFile(fx, other) != "theirs too\nmine\n" {
				t.Errorf("live %s = %q, %s = %q, want A's files", path, liveFile(fx, path), other, liveFile(fx, other))
			}
		})
	}
}

// B re-points a binding and deploys; A takes B's ronja.json unchanged. Live
// already holds the binding, so status names no rebind and the folder is
// clean.
func TestABindingAnotherCheckoutDeployedIsNoRebindHere(t *testing.T) {
	for _, tc := range []struct {
		name, file, command string
		kind                wfdir.Kind
		setup               func(t *testing.T) idempotenceFixture
	}{
		{"workflow", "main.py", "wf", wfdir.WorkflowKind, workflowIdempotenceFixture},
		{"data app", "App.tsx", "app", wfdir.DataAppKind, appIdempotenceFixture},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fx := tc.setup(t)
			adoptFixture(t, fx)
			bind := func(root, id string) {
				t.Helper()
				m, err := wfdir.LoadManifest(root, tc.kind)
				if err != nil {
					t.Fatal(err)
				}
				m.Dependencies = tableDep()
				stack := m.Stacks["prod"]
				stack.Bind = map[string]string{"orders": id}
				m.Stacks["prod"] = stack
				if err := wfdir.SaveManifest(root, m); err != nil {
					t.Fatal(err)
				}
			}
			bind(fx.root, "table-orders")
			writeLocal(t, fx.root, tc.file, "q = \"{{ ref('orders') }}\"\n")
			if code, line, _, out := applyOnce(t, fx); code != syncExitClean {
				t.Fatalf("A's apply: exit %d %+v\n%s", code, line, out)
			}
			other := copyFolderWithoutState(t, fx)
			bind(other.root, "table-orders-2")
			if code, line, _, out := applyOnce(t, other); code != syncExitClean {
				t.Fatalf("B's apply: exit %d %+v\n%s", code, line, out)
			}
			if got := fx.draftKind.liveMain(); got != "q = \"{{ ref('table-orders-2') }}\"\n" {
				t.Fatalf("live holds %q", got)
			}
			writeLocal(t, fx.root, wfdir.ManifestName, readFile(t, other.root, wfdir.ManifestName))

			out, err := runCLI(t, fx.root, tc.command, "status", "--stack", "prod", "--json")
			if err != nil {
				t.Fatalf("status: %v\n%s", err, out)
			}
			if rebound, _ := decodeJSON(t, out)["rebound"].([]any); len(rebound) != 0 {
				t.Errorf("%s status names a rebind live already holds: %v", tc.command, rebound)
			}
			if code, verdict, detail := statusFolderVerdict(t, fx); code != syncExitClean || verdict != verdictClean {
				t.Errorf("sync status: exit %d %s %q, want clean", code, verdict, detail)
			}
		})
	}
}

// The guard: after B's deploy, a publish in Ronja makes a new version, so live
// is no longer the version the stack recorded.
func TestAPublishInRonjaAfterAnotherCopyDeployedIsStillRefused(t *testing.T) {
	for kind, setup := range draftKindFixtures() {
		t.Run(kind, func(t *testing.T) {
			fx := anotherCopyDeployed(t, setup)
			path := mainFileOf(fx)
			fx.draftKind.webPublish("fixed in the web app\n")

			if code, line, _ := dryRunLine(t, fx); code == syncExitClean || line.Verdict != verdictRefused || !strings.Contains(line.Detail, path) {
				t.Fatalf("A's dry run over a publish in Ronja: exit %d, %s %s", code, line.Verdict, line.Detail)
			}
			if _, verdict, detail := statusFolderVerdict(t, fx); verdict != verdictDrifted || !strings.Contains(detail, "changed on the server") {
				t.Errorf("sync status: %s %q, want the publish reported as a change in Ronja", verdict, detail)
			}
			if _, drift := kindStatus(t, fx); !drift.Dirty() {
				t.Errorf("%s status reports no drift over a publish in Ronja", kind)
			}

			out, err := runCLI(t, fx.root, pullArgsOf(kind)...)
			if err == nil || !strings.Contains(err.Error()+out, "--force") {
				t.Fatalf("pull over A's own edit: %v\n%s, want a refusal naming --force", err, out)
			}
			if out, err := runCLI(t, fx.root, append(pullArgsOf(kind), "--force")...); err != nil {
				t.Fatalf("pull --force: %v\n%s", err, out)
			}
			if code, line, _ := dryRunLine(t, fx); code != syncExitClean || line.Verdict == verdictRefused {
				t.Fatalf("A's dry run after pull --force: exit %d, %s %s", code, line.Verdict, line.Detail)
			}
		})
	}
}

// A never-published row has no live version behind it: its own id is its
// head, so a change made to it outside this checkout moves no version, and the
// push is held to the private record.
func TestAPushOntoANeverPublishedRowIsStillHeldToItsRecord(t *testing.T) {
	cases := map[string]func(t *testing.T) (root, path string, push []string, changeInRonja func()){
		"workflow": func(t *testing.T) (string, string, []string, func()) {
			f := newFakeInstance(t)
			f.AddWorkflow(&api.Workflow{ID: "wf-1", Lifecycle: api.LifecycleDraft, FeatureScope: "private"},
				api.WorkflowFile{Path: "main.py", Content: "first\n"}, api.WorkflowFile{Path: "helper.py", Content: "helper\n"})
			signIn(t, f)
			out, err := runCLI(t, t.TempDir(), "wf", "clone", "wf-1", "--stack", "dev", "--json")
			if err != nil {
				t.Fatalf("clone: %v\n%s", err, out)
			}
			return decodeJSON(t, out)["root"].(string), "main.py", []string{"wf", "push"}, func() { f.putFile("wf-1", "main.py", "web\n") }
		},
		"data app": func(t *testing.T) (string, string, []string, func()) {
			f := newFakeAppInstance(t)
			f.AddApp(&api.DataApp{ID: "app-1", Lifecycle: api.LifecycleDraft}, api.DataAppFile{Path: "App.tsx", Content: "first\n"})
			f.featureScope["feat-1"] = "private"
			signInApp(t, f)
			out, err := runCLI(t, t.TempDir(), "app", "clone", "app-1", "--stack", "dev", "--json")
			if err != nil {
				t.Fatalf("clone: %v\n%s", err, out)
			}
			return decodeJSON(t, out)["root"].(string), "App.tsx", []string{"app", "push", "--no-validate"}, func() { f.putFile("app-1", "App.tsx", "web\n") }
		},
	}
	for kind, setup := range cases {
		t.Run(kind, func(t *testing.T) {
			root, path, push, changeInRonja := setup(t)
			if lock := readFile(t, wfdir.LockPath(root)); !strings.Contains(lock, `"headVersionID"`) {
				t.Fatalf("the clone recorded no version, so this proves nothing:\n%s", lock)
			}
			changeInRonja()
			writeLocal(t, root, path, "mine\n")
			out, err := runCLI(t, root, push...)
			if err == nil || !strings.Contains(err.Error(), path) {
				t.Fatalf("a push over a change made to a never-published row: %v\n%s, want a refusal naming %s", err, out, path)
			}
		})
	}
}

// --force means "overwrite with what I have": a push in a checkout whose
// private record is behind the stack's, with nothing changed in Ronja, still
// sends no per-file assertion.
func TestForcePushStillBypassesTheWriteAssertions(t *testing.T) {
	for kind, setup := range draftKindFixtures() {
		t.Run(kind, func(t *testing.T) {
			fx := anotherCopyDeployed(t, setup)
			writes := func() []recordedFileWrite { return fileWritesOf(fx) }
			before := len(writes())
			if out, err := runCLI(t, fx.root, append(fx.draftKind.push, "--force")...); err != nil {
				t.Fatalf("push --force: %v\n%s", err, out)
			}
			sent := writes()[before:]
			if len(sent) == 0 {
				t.Fatal("nothing was written, so this proves nothing")
			}
			for _, w := range sent {
				if w.BaseSha256 != nil {
					t.Errorf("%s %s carried baseSha256=%q, want none", w.Method, w.Path, *w.BaseSha256)
				}
			}
		})
	}
}
