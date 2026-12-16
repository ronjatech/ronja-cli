package commands

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ronjatech/ronja-cli/internal/api"
	"github.com/ronjatech/ronja-cli/internal/wfdir"
)

// publishLive files app-1 as it is live now as version id, by `by`, with its
// files and settings, as a commit does.
func publishLive(f *fakeAppInstance, id, by, name string, at time.Time) {
	live := f.apps["app-1"]
	live.UpdatedAt = at
	v := versionOf(live, id, by, at)
	v.CreatedByName = name
	f.versions["app-1"] = append([]api.DataApp{v}, f.versions["app-1"]...)
	f.versionFiles[id] = slices.Clone(f.files["app-1"])
}

// setLiveFile puts content live at path, keeping the other files.
func setLiveFile(f *fakeAppInstance, path, content string) {
	files := slices.DeleteFunc(slices.Clone(f.files["app-1"]), func(file api.DataAppFile) bool { return file.Path == path })
	f.files["app-1"] = append(files, api.DataAppFile{Path: path, Content: content, DataAppID: "app-1"})
}

// setLocalSeenVersion writes seenVersionID into the folder's one baseline
// as a newer CLI would, through the file, so the test reads the same on a
// CLI that does not know the field.
func setLocalSeenVersion(t *testing.T, root, versionID, syncedAt string) {
	t.Helper()
	path := filepath.Join(root, wfdir.StateDirName, "state.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var state map[string]any
	if err := json.Unmarshal(raw, &state); err != nil {
		t.Fatal(err)
	}
	for _, inst := range state["instances"].([]any) {
		baseline := inst.(map[string]any)["state"].(map[string]any)
		baseline["seenVersionID"] = versionID
		baseline["baselineUpdatedAt"] = syncedAt
	}
	if raw, err = json.Marshal(state); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o644); err != nil {
		t.Fatal(err)
	}
}

// The strict rule: a push refuses to change a file or field that someone
// else's version, newer than the one this folder last synced, changed, while
// the folder differs from live there; versions of the caller's own excuse
// nothing.
func TestAppPushRefusesToUndoAnotherPersonsChange(t *testing.T) {
	t.Run("your own later version does not excuse theirs", func(t *testing.T) {
		f := newFakeAppInstance(t)
		root := clonedApp(t, f)
		kevinPublishes(f)
		// The same person, in the web app, on top of Kevin's.
		setLiveFile(f, "App.tsx", "kevin, then mine in the web app\n")
		publishLive(f, "dav-3", fakePrincipal, "Dev", v3At)

		_, err := runCLI(t, root, "app", "push", "--force", "--no-validate")
		if err == nil {
			t.Fatal("--force undid Kevin's version because a later one was the pusher's own")
		}
		for _, want := range []string{"published by Kevin", "dav-2", "    App.tsx\n"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("refusal is missing %q:\n%v", want, err)
			}
		}
	})

	t.Run("someone else's version this folder already holds passes", func(t *testing.T) {
		f := newFakeAppInstance(t)
		root := clonedApp(t, f)
		// An approver's deploy of this folder's own change list.
		kevinPublishes(f)
		writeLocal(t, root, "App.tsx", "kevin\n")
		writeLocal(t, root, "Chart.tsx", "new\n")

		if _, err := runCLI(t, root, "app", "push", "--no-validate"); err != nil {
			t.Fatalf("a push that changes only what Kevin's version left alone was refused: %v", err)
		}
	})

	t.Run("a field someone else changed is refused like a file", func(t *testing.T) {
		f := newFakeAppInstance(t)
		root := clonedApp(t, f)
		f.snapshotHead("app-1")
		f.apps["app-1"].Name = "Tid och attest"
		publishLive(f, "dav-2", otherPublisher, "Kevin", v2At)

		_, err := runCLI(t, root, "app", "push", "--force", "--no-validate")
		if err == nil || !strings.Contains(err.Error(), "published by Kevin") || !strings.Contains(err.Error(), "    title\n") {
			t.Fatalf("push --force over Kevin's retitle = %v, want refused naming the title", err)
		}
		if got := f.apps["app-1"].Name; got != "Tid och attest" {
			t.Errorf("live title = %q", got)
		}
	})

	t.Run("CI: a stale lock is refused only where the repository lacks their change", func(t *testing.T) {
		f := newFakeAppInstance(t)
		root := clonedApp(t, f)
		freshCheckout(t, root)
		kevinPublishes(f)

		if _, err := runCLI(t, root, "app", "push", "--force", "--no-validate"); err == nil || !strings.Contains(err.Error(), "published by Kevin") {
			t.Fatalf("a checkout without Kevin's change = %v, want refused", err)
		}

		// The repository took Kevin's change; the lock was not committed.
		freshCheckout(t, root)
		writeLocal(t, root, "App.tsx", "kevin\n")
		writeLocal(t, root, "Chart.tsx", "ci\n")
		if _, err := runCLI(t, root, "app", "push", "--force", "--no-validate"); err != nil {
			t.Fatalf("a checkout holding Kevin's change was refused: %v", err)
		}
	})

	t.Run("CI: a stale lock refuses a later edit of their file until it is committed", func(t *testing.T) {
		f := newFakeAppInstance(t)
		root := clonedApp(t, f)
		freshCheckout(t, root)
		kevinPublishes(f)
		writeLocal(t, root, "App.tsx", "kevin, then edited in the repository\n")

		if _, err := runCLI(t, root, "app", "push", "--force", "--no-validate"); err == nil || !strings.Contains(err.Error(), "published by Kevin") {
			t.Fatalf("an edit of Kevin's file under a lock older than his version = %v, want refused", err)
		}

		lock, err := wfdir.LoadLock(root)
		if err != nil {
			t.Fatal(err)
		}
		lock.SetHeadVersion("dev", "dav-2")
		if err := wfdir.SaveLock(root, lock); err != nil {
			t.Fatal(err)
		}
		freshCheckout(t, root)
		if _, err := runCLI(t, root, "app", "push", "--force", "--no-validate"); err != nil {
			t.Fatalf("the same edit once the lock records Kevin's version: %v", err)
		}
	})

	t.Run("CI: after a take-over the next run passes", func(t *testing.T) {
		f := newFakeAppInstance(t)
		root := clonedApp(t, f)
		freshCheckout(t, root)
		kevinPublishes(f)

		if _, err := runCLI(t, root, "app", "push", "--take-over", "--no-validate"); err != nil {
			t.Fatalf("push --take-over: %v", err)
		}
		if _, err := runCLI(t, root, "app", "publish"); err != nil {
			t.Fatalf("publish: %v", err)
		}
		// The next run's checkout: the lock as the repository has it.
		lock, err := wfdir.LoadLock(root)
		if err != nil {
			t.Fatal(err)
		}
		lock.SetHeadVersion("dev", "dav-1")
		if err := wfdir.SaveLock(root, lock); err != nil {
			t.Fatal(err)
		}
		freshCheckout(t, root)
		if _, err := runCLI(t, root, "app", "push", "--force", "--no-validate"); err != nil {
			t.Fatalf("the run after a take-over: %v", err)
		}
	})

	t.Run("a stack folder that discards keeps what it last saw", func(t *testing.T) {
		f := newFakeAppInstance(t)
		root := clonedApp(t, f)
		if _, err := runCLI(t, root, "app", "push", "--no-validate"); err != nil {
			t.Fatalf("push: %v", err)
		}
		kevinPublishes(f)
		if _, err := runCLI(t, root, "app", "discard", "--yes"); err != nil {
			t.Fatalf("discard: %v", err)
		}

		_, err := runCLI(t, root, "app", "push", "--no-validate")
		if err == nil || !strings.Contains(err.Error(), "published by Kevin") {
			t.Fatalf("a plain push after a discard over Kevin's version = %v, want refused", err)
		}
		if got := f.FileContents("app-1")["App.tsx"]; got != "kevin\n" {
			t.Errorf("live App.tsx = %q", got)
		}
	})

	t.Run("a legacy folder that discards keeps what it last saw, and a clone continues", func(t *testing.T) {
		f := newFakeAppInstance(t)
		root := legacyAppFolder(t, f)
		writeLocal(t, root, "App.tsx", "mine\n")
		if _, err := runCLI(t, root, "app", "push", "--no-validate"); err != nil {
			t.Fatalf("push: %v", err)
		}
		kevinPublishes(f)
		if _, err := runCLI(t, root, "app", "discard", "--yes"); err != nil {
			t.Fatalf("discard: %v", err)
		}

		_, err := runCLI(t, root, "app", "push", "--no-validate")
		if err == nil || !strings.Contains(err.Error(), "published by Kevin") {
			t.Fatalf("a plain push after a discard over Kevin's version = %v, want refused", err)
		}

		out, err := runCLI(t, t.TempDir(), "app", "clone", "app-1", "--json")
		if err != nil {
			t.Fatalf("clone: %v", err)
		}
		fresh := decodeJSON(t, out)["root"].(string)
		writeLocal(t, fresh, "App.tsx", "kevin, then mine\n")
		if _, err := runCLI(t, fresh, "app", "push", "--no-validate"); err != nil {
			t.Fatalf("a push from a clone of Kevin's version: %v", err)
		}
	})

	t.Run("an adopted folder discards, pulls and pushes", func(t *testing.T) {
		fx := appIdempotenceFixture(t)
		adoptFixture(t, fx)
		f := fx.app
		if code, _, _, out := applyOnce(t, fx); code != syncExitClean {
			t.Fatalf("first apply: exit %d\n%s", code, out)
		}
		kevinPublishes(f)
		fx.edit(t)
		if _, err := runCLI(t, fx.root, "app", "push", "--no-validate"); err == nil || !strings.Contains(err.Error(), "published by Kevin") {
			t.Fatalf("push over Kevin's version = %v, want refused", err)
		} else if !strings.Contains(err.Error(), "commit the pulled files with ronja.lock.json") {
			t.Errorf("an adopted folder's refusal must say to commit the lock with the pulled files:\n%v", err)
		}
		if _, err := runCLI(t, fx.root, "app", "discard", "--yes"); err != nil {
			t.Fatalf("discard: %v", err)
		}
		if out, err := runCLI(t, fx.root, "app", "pull", "--force"); err != nil {
			t.Fatalf("pull: %v\n%s", err, out)
		}
		writeLocal(t, fx.root, "App.tsx", "kevin, then mine\n")
		if _, err := runCLI(t, fx.root, "app", "push", "--no-validate"); err != nil {
			t.Fatalf("push after pulling Kevin's version: %v", err)
		}
	})

	t.Run("a lock older than the list counts every listed version as newer", func(t *testing.T) {
		f := newFakeAppInstance(t)
		root := clonedApp(t, f)
		kevinPublishes(f)
		// An older commit of the repository, checked out under local state
		// that has seen Kevin's version.
		lock, err := wfdir.LoadLock(root)
		if err != nil {
			t.Fatal(err)
		}
		lock.SetHeadVersion("dev", "dav-0")
		if err := wfdir.SaveLock(root, lock); err != nil {
			t.Fatal(err)
		}
		setLocalSeenVersion(t, root, "dav-2", "2026-11-29T00:00:00Z")

		_, err = runCLI(t, root, "app", "push", "--force", "--no-validate")
		if err == nil || !strings.Contains(err.Error(), "published by Kevin") || !strings.Contains(err.Error(), "(version dav-0)") {
			t.Fatalf("push --force under a lock older than the list = %v, want refused", err)
		}
	})

	t.Run("a folder with no record names sync adopt", func(t *testing.T) {
		f := newFakeAppInstance(t)
		f.iconless = true
		live := f.AddApp(&api.DataApp{ID: "app-1", Name: "Tid & Attest", UpdatedAt: v1At},
			api.DataAppFile{Path: "App.tsx", Content: "v1\n"})
		publishLive(f, "dav-1", fakePrincipal, "Dev", v1At)
		kevinPublishes(f)
		signInApp(t, f)
		root := appFolderBoundTo(t, f, live.ID, map[string]string{"App.tsx": "mine\n"})

		_, err := runCLI(t, root, "app", "push", "--force", "--no-validate")
		if err == nil || !strings.Contains(err.Error(), "records no version it last synced") ||
			!strings.Contains(err.Error(), "`ronja sync adopt --stack <name>`") {
			t.Fatalf("push --force from a folder with no record = %v, want refused naming sync adopt", err)
		}
	})

	t.Run("take-over refuses over your draft's web edits", func(t *testing.T) {
		f := newFakeAppInstance(t)
		root := clonedApp(t, f)
		stale := f.AddDraft("app-1", "data_app-stale", api.DataAppFile{Path: "App.tsx", Content: "edited in the web app\n"})
		stale.BaseVersionID = "dav-1"
		kevinPublishes(f)

		_, err := runCLI(t, root, "app", "push", "--take-over", "--no-validate")
		if err == nil || !strings.Contains(err.Error(), "data_app-stale") || !strings.Contains(err.Error(), "`ronja app discard`") {
			t.Fatalf("push --take-over over a web-edited draft = %v, want refused naming the draft and discard", err)
		}
		if len(f.discarded) != 0 {
			t.Errorf("discarded = %v: the web edits must be kept", f.discarded)
		}
	})

	t.Run("an agent editing again what its approved change list put live passes", func(t *testing.T) {
		f := newFakeAppInstance(t)
		root := clonedApp(t, f)
		writeLocal(t, root, "App.tsx", "agent v1\n")
		local, _, err := readLocalFiles(root, wfdir.DataAppKind)
		if err != nil {
			t.Fatal(err)
		}
		hashes := map[string]string{}
		for path, content := range local {
			hashes[path] = contentHash(content)
		}
		if err := wfdir.RecordProposal(root, wfdir.Proposal{URL: f.URL(), TenantID: testTenantID, ListID: "cl-1", Files: hashes}); err != nil {
			t.Fatal(err)
		}
		// Kevin approved the list; its deploy published as him.
		f.snapshotHead("app-1")
		setLiveFile(f, "App.tsx", "agent v1\n")
		publishLive(f, "dav-2", otherPublisher, "Kevin", v2At)

		writeLocal(t, root, "App.tsx", "agent v2\n")
		if _, err := runCLI(t, root, "app", "push", "--force", "--no-validate"); err != nil {
			t.Fatalf("the agent's next edit of its own approved change was refused: %v", err)
		}
	})

	t.Run("the propose preview asks", func(t *testing.T) {
		fx := appIdempotenceFixture(t)
		adoptFixture(t, fx)
		f := fx.app
		if code, _, _, out := applyOnce(t, fx); code != syncExitClean {
			t.Fatalf("first apply: exit %d\n%s", code, out)
		}
		if _, err := runCLI(t, fx.root, "app", "push", "--no-validate"); err != nil {
			t.Fatalf("push: %v", err)
		}
		kevinPublishes(f)
		if _, err := runCLI(t, fx.root, "app", "discard", "--yes"); err != nil {
			t.Fatalf("discard: %v", err)
		}
		fx.edit(t)

		out, _ := runCLI(t, fx.tree, "sync", "apply", "--stack", "prod", "--dry-run", "--json")
		line := applyFolderLine(t, applyReportOf(t, out), filepath.Base(fx.root))
		if line.Reason != syncReasonPublishedByOther {
			t.Errorf("preview reason = %s (%s), want %s:\n%s", line.Reason, line.Detail, syncReasonPublishedByOther, out)
		}
	})
}

// publishedSinceDraft409 is the server's refusal of a draft opened before
// Kevin's dav-2.
const publishedSinceDraft409 = `{"error":"This app was published by Kevin.","code":"published_since_draft","headVersionID":"dav-2","publishedBy":"Kevin","publishedAt":"2026-11-27T14:30:00Z"}`

func TestAppPublishAnswersAStaleDraftOnEveryRoute(t *testing.T) {
	t.Run("submitting for review", func(t *testing.T) {
		f := newFakeAppInstance(t)
		live := f.AddApp(&api.DataApp{ID: "app-1", Name: "Tid & Attest"})
		f.AddDraft(live.ID, "data_app-mine", api.DataAppFile{Path: "App.tsx", Content: "x"})
		f.featureScope["feat-1"] = "organization"
		f.reviewConflict = publishedSinceDraft409
		signInApp(t, f)
		root := appFolderBoundTo(t, f, live.ID, map[string]string{"App.tsx": "x"})

		out, err := runCLI(t, root, "app", "publish", "--json")
		if err == nil || !strings.Contains(err.Error(), "your draft was opened before version dav-2 (published by Kevin on 2026-11-27)") {
			t.Fatalf("publish of a stale draft into review = %v, want the refusal", err)
		}
		if payload := decodeJSON(t, out); payload["refusal"] != syncReasonPublishedByOther || payload["versionID"] != "dav-2" {
			t.Errorf("--json = %v, want refusal %s naming dav-2", payload, syncReasonPublishedByOther)
		}
		if len(f.reviewRequested) != 0 {
			t.Errorf("reviewRequested = %v", f.reviewRequested)
		}
	})

	t.Run("a change list's deploy that lost the race to a publish", func(t *testing.T) {
		f := newFakeAppInstance(t)
		root := clonedApp(t, f)
		f.AddDraft("app-1", "data_app-mine", api.DataAppFile{Path: "App.tsx", Content: "mine\n"})
		f.commitConflict = publishedSinceDraft409
		t.Setenv(changeListDeployEnv, "1")

		_, err := runCLI(t, root, "app", "publish")
		want := "Tid & Attest was published by Kevin on 2026-11-27 after this change list was planned: it never overwrites a version published since. Pull, re-apply and propose again."
		if err == nil || err.Error() != want {
			t.Errorf("publish = %v\nwant %s", err, want)
		}
		if !errors.As(err, new(publishedByOtherRefusal)) {
			t.Error("the refusal is not typed, so the apply cannot report it as published_by_other")
		}
	})
}
