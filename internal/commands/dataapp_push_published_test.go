package commands

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/ronjatech/ronja-cli/internal/api"
	"github.com/ronjatech/ronja-cli/internal/wfdir"
)

// otherPublisher is a colleague of fakePrincipal's in the fake organization.
const otherPublisher = "usr-kevin"

var (
	v1At = time.Date(2026, 11, 20, 9, 0, 0, 0, time.UTC)
	v2At = time.Date(2026, 11, 27, 14, 30, 0, 0, time.UTC)
	v3At = time.Date(2026, 11, 28, 8, 0, 0, 0, time.UTC)
)

func appVersion(id, by, name string, at time.Time) api.DataApp {
	return api.DataApp{ID: id, CreatedBy: by, CreatedByName: name, CommittedAt: &at}
}

// clonedApp is a stack folder cloned at dav-1 (published by the signed-in
// person), with a local edit.
func clonedApp(t *testing.T, f *fakeAppInstance) string {
	t.Helper()
	f.AddApp(&api.DataApp{ID: "app-1", Name: "Tid & Attest", UpdatedAt: v1At},
		api.DataAppFile{Path: "App.tsx", Content: "v1\n"})
	publishLive(f, "dav-1", fakePrincipal, "Dev", v1At)
	signInApp(t, f)
	out, err := runCLI(t, t.TempDir(), "app", "clone", "app-1", "--stack", "dev", "--json")
	if err != nil {
		t.Fatalf("clone: %v", err)
	}
	root := decodeJSON(t, out)["root"].(string)
	writeLocal(t, root, "App.tsx", "mine\n")
	return root
}

// legacyAppFolder is a folder with no stack, synced with live at dav-1, which
// someone other than the signed-in person published.
func legacyAppFolder(t *testing.T, f *fakeAppInstance) string {
	t.Helper()
	live := f.AddApp(&api.DataApp{ID: "app-1", Name: "Tid & Attest", UpdatedAt: v1At},
		api.DataAppFile{Path: "App.tsx", Content: "v1\n"})
	publishLive(f, "dav-1", otherPublisher, "Kevin", v1At)
	signInApp(t, f)
	root := appFolderBoundTo(t, f, live.ID, map[string]string{"App.tsx": "v1\n"})
	legacySync(t, f, root)
	return root
}

// legacySync puts live's files and baseline into a legacy folder, as a pull
// into it would.
func legacySync(t *testing.T, f *fakeAppInstance, root string) {
	t.Helper()
	files := f.files["app-1"]
	for _, file := range files {
		writeLocal(t, root, file.Path, file.Content)
	}
	state := &wfdir.State{}
	stateSetKey(state, f.Key(), baselineFromApp(aliasCodec{}, f.apps["app-1"], files))
	if err := wfdir.SaveState(root, state); err != nil {
		t.Fatal(err)
	}
}

// kevinPublishes moves live onto dav-2, Kevin's, which changes App.tsx.
func kevinPublishes(f *fakeAppInstance) {
	f.snapshotHead("app-1")
	setLiveFile(f, "App.tsx", "kevin\n")
	publishLive(f, "dav-2", otherPublisher, "Kevin", v2At)
}

func TestAppPushRefusesOtherPersonsPublish(t *testing.T) {
	t.Run("force is refused and opens no draft", func(t *testing.T) {
		f := newFakeAppInstance(t)
		root := clonedApp(t, f)
		kevinPublishes(f)

		_, err := runCLI(t, root, "app", "push", "--force", "--no-validate")
		if err == nil {
			t.Fatal("--force overwrote a version another person published since this folder last synced")
		}
		for _, want := range []string{"Tid & Attest was published by Kevin on 2026-11-27", "dav-2", "dav-1", "    App.tsx\n",
			"`ronja app clone app-1 <new folder>`", "`ronja app push --take-over`", "`ronja app publish`"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("refusal is missing %q:\n%v", want, err)
			}
		}
		if f.checkouts != 0 {
			t.Errorf("the refusal checked out %d draft(s), want none", f.checkouts)
		}
		if got := f.FileContents("app-1")["App.tsx"]; got != "kevin\n" {
			t.Errorf("live App.tsx = %q", got)
		}
		if _, err := runCLI(t, root, "app", "publish"); err == nil || !strings.Contains(err.Error(), "no open draft") {
			t.Errorf("publish after the refusal = %v, want no draft to publish", err)
		}
	})

	t.Run("json names the refusal", func(t *testing.T) {
		f := newFakeAppInstance(t)
		root := clonedApp(t, f)
		kevinPublishes(f)

		out, err := runCLI(t, root, "app", "push", "--force", "--json", "--no-validate")
		if err == nil {
			t.Fatal("push was not refused")
		}
		payload := decodeJSON(t, out)
		for key, want := range map[string]any{"refusal": "published_by_other", "publishedBy": "Kevin", "versionID": "dav-2",
			"publishedAt": v2At.Format(time.RFC3339)} {
			if payload[key] != want {
				t.Errorf("%s = %v, want %v", key, payload[key], want)
			}
		}
	})

	t.Run("take-over replaces their version", func(t *testing.T) {
		f := newFakeAppInstance(t)
		root := clonedApp(t, f)
		kevinPublishes(f)

		var err error
		narration := captureStderr(t, func() { _, err = runCLI(t, root, "app", "push", "--take-over", "--no-validate") })
		if err != nil {
			t.Fatalf("push --take-over: %v", err)
		}
		if !strings.Contains(narration, "Kevin") || !strings.Contains(narration, "dav-2") {
			t.Errorf("--take-over must say whose version it replaces:\n%s", narration)
		}
		if !strings.Contains(narration, "commit ronja.lock.json") {
			t.Errorf("--take-over in a stack folder must say to commit the lock:\n%s", narration)
		}
		if got := f.FileContents(f.draftOf["app-1"])["App.tsx"]; got != "mine\n" {
			t.Errorf("draft App.tsx = %q, want this folder's", got)
		}
		if _, err := runCLI(t, root, "app", "publish"); err != nil {
			t.Fatalf("publish after --take-over: %v", err)
		}
		// Live is now this person's newest, so the next push is an ordinary one.
		writeLocal(t, root, "App.tsx", "mine again\n")
		if _, err := runCLI(t, root, "app", "push", "--no-validate"); err != nil {
			t.Fatalf("the next push from the folder that took over: %v", err)
		}
	})

	t.Run("take-over discards an own draft opened before the live version", func(t *testing.T) {
		f := newFakeAppInstance(t)
		root := clonedApp(t, f)
		stale := f.AddDraft("app-1", "data_app-stale", api.DataAppFile{Path: "App.tsx", Content: "v1\n"}, api.DataAppFile{Path: appIconPath, Content: testAppIcon})
		stale.BaseVersionID = "dav-1"
		kevinPublishes(f)

		var err error
		narration := captureStderr(t, func() { _, err = runCLI(t, root, "app", "push", "--take-over", "--no-validate") })
		if err != nil {
			t.Fatalf("push --take-over: %v", err)
		}
		if len(f.discarded) != 1 || f.discarded[0] != "data_app-stale" {
			t.Errorf("discarded = %v, want the stale draft", f.discarded)
		}
		if f.checkouts != 1 || f.draftOf["app-1"] == "data_app-stale" {
			t.Errorf("checkouts = %d, draft = %s: want one fresh draft", f.checkouts, f.draftOf["app-1"])
		}
		if !strings.Contains(narration, "data_app-stale") {
			t.Errorf("the discard must be said out loud:\n%s", narration)
		}
	})

	t.Run("a folder synced before the app had a version holds every version newer", func(t *testing.T) {
		f := newFakeAppInstance(t)
		root := clonedApp(t, f)
		f.versions["app-1"] = nil
		lock, _ := wfdir.LoadLock(root)
		lock.SetHeadVersion("dev", "app-1")
		if err := wfdir.SaveLock(root, lock); err != nil {
			t.Fatal(err)
		}
		// Published within the second the baseline records: only the lock tells.
		kevinPublishes(f)
		f.versions["app-1"][0].CommittedAt = &v1At

		_, err := runCLI(t, root, "app", "push", "--force", "--no-validate")
		if err == nil || !strings.Contains(err.Error(), "before the app had a version") {
			t.Fatalf("push --force = %v, want refused", err)
		}
	})

	t.Run("a stale lock whose every newer version is the login's own passes", func(t *testing.T) {
		f := newFakeAppInstance(t)
		root := clonedApp(t, f)
		freshCheckout(t, root)
		setLiveFile(f, "App.tsx", "ci\n")
		publishLive(f, "dav-3", fakePrincipal, "CI", v3At)

		if _, err := runCLI(t, root, "app", "push", "--force", "--no-validate"); err != nil {
			t.Fatalf("a CI login whose own versions are the only newer ones was refused: %v", err)
		}
	})

	t.Run("own newest version is told by createdByCaller, not by who is signed in", func(t *testing.T) {
		f := newFakeAppInstance(t)
		root := clonedApp(t, f)
		freshCheckout(t, root)
		setLiveFile(f, "App.tsx", "ci\n")
		publishLive(f, "dav-3", fakePrincipal, "CI", v3At)
		// An API token published dav-3; who it signs in as is its minting user.
		f.meUserID = "usr-minter"

		if _, err := runCLI(t, root, "app", "push", "--force", "--no-validate"); err != nil {
			t.Fatalf("a token whose own version is live was refused: %v", err)
		}
	})

	t.Run("a server without createdByCaller is answered by who is signed in", func(t *testing.T) {
		f := newFakeAppInstance(t)
		root := clonedApp(t, f)
		freshCheckout(t, root)
		setLiveFile(f, "App.tsx", "ci\n")
		publishLive(f, "dav-3", fakePrincipal, "CI", v3At)
		f.versionsWithoutCaller = true

		f.meUserID = otherPublisher
		if _, err := runCLI(t, root, "app", "push", "--force", "--no-validate"); err == nil || !strings.Contains(err.Error(), "published by CI") {
			t.Fatalf("push --force signed in as someone other than dav-3's publisher = %v, want refused", err)
		}
		f.meUserID = ""
		if _, err := runCLI(t, root, "app", "push", "--force", "--no-validate"); err != nil {
			t.Fatalf("push --force signed in as dav-3's publisher: %v", err)
		}
	})

	t.Run("legacy folder holds to its baseline's time", func(t *testing.T) {
		f := newFakeAppInstance(t)
		f.iconless = true
		live := f.AddApp(&api.DataApp{ID: "app-1", Name: "Tid & Attest", UpdatedAt: v1At},
			api.DataAppFile{Path: "App.tsx", Content: "v1\n"})
		publishLive(f, "dav-1", otherPublisher, "Kevin", v1At)
		signInApp(t, f)
		root := appFolderBoundTo(t, f, live.ID, map[string]string{"App.tsx": "v1\n"})
		state := &wfdir.State{}
		stateSetKey(state, f.Key(), baselineFromApp(aliasCodec{}, live, []api.DataAppFile{{Path: "App.tsx", Content: "v1\n"}}))
		if err := wfdir.SaveState(root, state); err != nil {
			t.Fatal(err)
		}
		writeLocal(t, root, "App.tsx", "mine\n")
		kevinPublishes(f)
		after := v1At.Add(time.Hour)
		f.versions["app-1"][0].CommittedAt = &after

		if _, err := runCLI(t, root, "app", "push", "--force", "--no-validate"); err == nil || !strings.Contains(err.Error(), "published by Kevin") {
			t.Fatalf("legacy --force over a version published after its baseline = %v, want refused", err)
		}
		if f.checkouts != len(f.discarded) {
			t.Errorf("checkouts = %d, discarded = %v: a refused push must not leave its draft behind", f.checkouts, f.discarded)
		}

		// Kevin's v1 is what this folder last synced: --force overwrites it.
		f.versions["app-1"] = f.versions["app-1"][1:]
		if _, err := runCLI(t, root, "app", "push", "--force", "--no-validate"); err != nil {
			t.Fatalf("legacy --force over the version it synced: %v", err)
		}
	})

	// A baseline of the folder's own draft says nothing by its time: the
	// draft's base is the version it last saw.
	t.Run("legacy folder pushing into its own draft opened at the live version passes --force", func(t *testing.T) {
		f := newFakeAppInstance(t)
		root := legacyAppFolder(t, f)
		kevinPublishes(f)
		legacySync(t, f, root)
		writeLocal(t, root, "App.tsx", "mine\n")
		if _, err := runCLI(t, root, "app", "push", "--no-validate"); err != nil {
			t.Fatalf("push: %v", err)
		}
		draft := f.draftOf["app-1"]
		f.putFile(draft, "App.tsx", "edited in the web builder\n")
		writeLocal(t, root, "App.tsx", "mine again\n")

		if _, err := runCLI(t, root, "app", "push", "--force", "--no-validate"); err != nil {
			t.Fatalf("--force over an edit in the folder's own draft opened at the live version: %v", err)
		}
	})

	t.Run("legacy folder pushing into its own draft opened before their version is refused", func(t *testing.T) {
		f := newFakeAppInstance(t)
		root := legacyAppFolder(t, f)
		writeLocal(t, root, "App.tsx", "mine\n")
		if _, err := runCLI(t, root, "app", "push", "--no-validate"); err != nil {
			t.Fatalf("push: %v", err)
		}
		kevinPublishes(f)
		writeLocal(t, root, "App.tsx", "mine again\n")

		_, err := runCLI(t, root, "app", "push", "--no-validate")
		if err == nil || !strings.Contains(err.Error(), "published by Kevin") {
			t.Fatalf("push into the draft opened before Kevin's version = %v, want refused", err)
		}
		if want := "`ronja app discard`, then `ronja app clone app-1 <new folder>`"; !strings.Contains(err.Error(), want) {
			t.Errorf("refusal is missing %q:\n%v", want, err)
		}
		if got := f.FileContents("app-1")["App.tsx"]; got != "kevin\n" {
			t.Errorf("live App.tsx = %q", got)
		}
	})

	t.Run("a refused push that cannot compare its checkout keeps it out loud", func(t *testing.T) {
		f := newFakeAppInstance(t)
		root := legacyAppFolder(t, f)
		writeLocal(t, root, "App.tsx", "mine\n")
		kevinPublishes(f)
		f.failFileList = map[string]int{"app-1": 503}

		_, err := runCLI(t, root, "app", "push", "--force", "--no-validate")
		if err == nil || !strings.Contains(err.Error(), "published by Kevin") {
			t.Fatalf("push --force = %v, want refused", err)
		}
		draft := f.draftOf["app-1"]
		if draft == "" || len(f.discarded) != 0 {
			t.Fatalf("draft = %q, discarded = %v: a checkout nothing compared must be kept", draft, f.discarded)
		}
		for _, want := range []string{"The draft " + draft + " this push checked out was kept", "the live files could not be read", "`ronja app discard`"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("refusal is missing %q:\n%v", want, err)
			}
		}
	})

	t.Run("change list wording", func(t *testing.T) {
		planningProposal = true
		defer func() { planningProposal = false }()
		f := &folder{Kind: wfdir.DataAppKind}
		other := &otherPublish{App: "Tid & Attest", Version: appVersion("dav-2", otherPublisher, "Kevin", v2At), Seen: lastSeen{ID: "dav-1"}}
		err := refusePublishedByOther(f, other, driftAsk{apply: true})
		want := "Tid & Attest was published by Kevin on 2026-11-27 after this change list was planned: it never overwrites a version published since. Pull, re-apply and propose again."
		if err == nil || err.Error() != want {
			t.Errorf("refusal = %v\nwant %s", err, want)
		}
		if strings.Contains(err.Error(), "--") {
			t.Errorf("a change list's refusal names no flag: %v", err)
		}
		var r publishedByOtherRefusal
		if !errors.As(err, &r) {
			t.Error("the refusal is not typed")
		}
	})

	t.Run("a publisher the organization cannot name is not printed as a name", func(t *testing.T) {
		f := &folder{Kind: wfdir.DataAppKind}
		other := &otherPublish{App: "Tid & Attest", Version: appVersion("dav-2", "tok-gone", "", v2At), Seen: lastSeen{ID: "dav-1"}}
		err := refusePublishedByOther(f, other, driftAsk{})
		if want := "published by a token, or a person no longer in this organization (tok-gone) on 2026-11-27"; err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("refusal = %v\nwant it to say %s", err, want)
		}
	})

	t.Run("publish names the version its draft was opened before", func(t *testing.T) {
		f := newFakeAppInstance(t)
		root := clonedApp(t, f)
		f.AddDraft("app-1", "data_app-mine", api.DataAppFile{Path: "App.tsx", Content: "mine\n"})
		f.commitConflict = `{"error":"This app was published by Kevin.","code":"published_since_draft","headVersionID":"dav-2","publishedBy":"Kevin","publishedAt":"2026-11-27T14:30:00Z"}`

		_, err := runCLI(t, root, "app", "publish")
		want := "your draft was opened before version dav-2 (published by Kevin on 2026-11-27): `ronja app push --take-over` replaces it with this folder; to continue from theirs: `ronja app discard`, then `ronja app clone app-1 <new folder>`, re-apply your work there, push"
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("publish = %v\nwant it to say %s", err, want)
		}
	})
}

// A change list's deploy re-plans its copy as a dry-run `sync apply`. The
// refusal reaches the job through the unit's Detail, so the Detail is the
// refusal itself, worded for a change list.
func TestSyncApplyDryRunNamesWhoPublishedForAChangeList(t *testing.T) {
	fx := appIdempotenceFixture(t)
	adoptFixture(t, fx)
	f := fx.app
	freshCheckout(t, fx.root)
	fx.edit(t)
	kevinPublishes(f)
	t.Setenv(changeListDeployEnv, "1")

	out, _ := runCLI(t, fx.tree, "sync", "apply", "--dry-run", "--json", "--allow-create")
	folders, _ := decodeJSON(t, out)["folders"].([]any)
	if len(folders) != 1 {
		t.Fatalf("folders = %v, want one:\n%s", folders, out)
	}
	folder := folders[0].(map[string]any)
	if folder["reason"] != syncReasonPublishedByOther {
		t.Errorf("folder reason = %v, want %s:\n%s", folder["reason"], syncReasonPublishedByOther, out)
	}
	unit := folder["units"].([]any)[0].(map[string]any)
	detail, _ := unit["detail"].(string)
	for _, want := range []string{"published by Kevin on 2026-11-27 after this change list was planned", "propose again"} {
		if !strings.Contains(detail, want) {
			t.Errorf("unit detail is missing %q: %q", want, detail)
		}
	}
	if strings.Contains(detail, "--") {
		t.Errorf("a change list's refusal names no flag: %q", detail)
	}
}
