package commands

import (
	"context"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ronjatech/ronja-cli/internal/api"
	"github.com/ronjatech/ronja-cli/internal/wfdir"
)

// The tag pass where a kind's deploy differs: a workflow or app never
// published, `sync apply`'s publish past a tag failure, and a folder with no
// named stack.

// tagOutcomeIn is the "tags" entry of a --json report.
func tagOutcomeIn(t *testing.T, out string) map[string]any {
	t.Helper()
	tags, _ := decodeJSON(t, out)["tags"].(map[string]any)
	return tags
}

// TestTagsWaitForTheFirstPublish: a workflow or app never published is seen
// by admins alone, so its push writes no tag and says they wait; its first
// publish writes them.
func TestTagsWaitForTheFirstPublish(t *testing.T) {
	t.Run("workflow", func(t *testing.T) {
		f := newFakeInstance(t)
		signIn(t, f)
		root := initFolder(t, f, map[string]string{"main.py": "x\n"})
		manifestTags(wfdir.WorkflowKind, root)(t, `["Finance"]`)
		route := installTagRoute(&f.hook)

		out, err := runCLI(t, root, "wf", "push", "--json")
		if err != nil {
			t.Fatalf("push: %v\n%s", err, out)
		}
		if tags := tagOutcomeIn(t, out); tags["outcome"] != tagOutcomeWaiting || !strings.Contains(tags["reason"].(string), "ronja workflow publish") {
			t.Fatalf("push tags = %v", tags)
		}
		if calls, _ := route.counts(); calls != 0 {
			t.Fatalf("a never-published workflow got %d tag call(s)", calls)
		}
		out, err = runCLI(t, root, "wf", "publish", "--json")
		if err != nil {
			t.Fatalf("publish: %v\n%s", err, out)
		}
		if tags := tagOutcomeIn(t, out); tags["outcome"] != tagOutcomeApplied {
			t.Fatalf("publish tags = %v", tags)
		}
		if got := route.names(api.TagTargetWorkflow + "/wf-new-1"); got != "Finance" {
			t.Fatalf("tags = %q", got)
		}
	})
	t.Run("data app", func(t *testing.T) {
		f := newFakeAppInstance(t)
		f.AddApp(&api.DataApp{ID: "data_app-new-1", Lifecycle: api.LifecycleDraft}, api.DataAppFile{Path: "App.tsx", Content: "x"})
		f.featureScope["feat-1"] = "private"
		signInApp(t, f)
		root := appFolderBoundTo(t, f, "data_app-new-1", map[string]string{"App.tsx": "x"})
		manifestTags(wfdir.DataAppKind, root)(t, `["Finance"]`)
		route := installTagRoute(&f.hook)

		out, err := runCLI(t, root, "app", "push", "--no-validate", "--json")
		if err != nil {
			t.Fatalf("push: %v\n%s", err, out)
		}
		if tags := tagOutcomeIn(t, out); tags["outcome"] != tagOutcomeWaiting {
			t.Fatalf("push tags = %v", tags)
		}
		if calls, _ := route.counts(); calls != 0 {
			t.Fatalf("a never-published app got %d tag call(s)", calls)
		}
		out, err = runCLI(t, root, "app", "publish", "--json")
		if err != nil {
			t.Fatalf("publish: %v\n%s", err, out)
		}
		if tags := tagOutcomeIn(t, out); tags["outcome"] != tagOutcomeApplied {
			t.Fatalf("publish tags = %v", tags)
		}
		if got := route.names(api.TagTargetDataApp + "/data_app-new-1"); got != "Finance" {
			t.Fatalf("tags = %q", got)
		}
	})
}

// draftKindTagFixtures are the two kinds whose `sync apply` publishes.
var draftKindTagFixtures = []struct {
	name   string
	kind   wfdir.Kind
	target string
	setup  func(t *testing.T) (idempotenceFixture, *fakeTagRoute)
}{
	{"workflow", wfdir.WorkflowKind, api.TagTargetWorkflow + "/wf-1", func(t *testing.T) (idempotenceFixture, *fakeTagRoute) {
		fx := workflowIdempotenceFixture(t)
		return fx, installTagRoute(&fx.wf.hook)
	}},
	{"data app", wfdir.DataAppKind, api.TagTargetDataApp + "/app-1", func(t *testing.T) (idempotenceFixture, *fakeTagRoute) {
		fx := appIdempotenceFixture(t)
		return fx, installTagRoute(&fx.app.hook)
	}},
}

// TestSyncApplyPublishesPastARefusedTag: the code is published and the folder
// says tags_not_applied after it.
func TestSyncApplyPublishesPastARefusedTag(t *testing.T) {
	for _, k := range draftKindTagFixtures {
		t.Run(k.name, func(t *testing.T) {
			fx, route := k.setup(t)
			adoptFixture(t, fx)
			manifestTags(k.kind, fx.root)(t, `["Finance"]`)
			route.failPatch = http.StatusForbidden
			fx.edit(t)
			code, line, _, out := applyOnce(t, fx)
			if code == syncExitClean || line.Reason != syncReasonTagsNotApplied {
				t.Fatalf("apply: exit %d, %s / %s — %s\n%s", code, line.Verdict, line.Reason, line.Detail, out)
			}
			if !fx.deployed() {
				t.Fatal("a refused tag held the code back")
			}
			if !strings.Contains(line.Detail, "ronja.json tags not applied") {
				t.Errorf("detail = %s", line.Detail)
			}
		})
	}
}

// TestSyncApplyChangesTagsOnAnUnchangedFolder: a folder whose code live
// already holds still deploys its tags, and opens no draft to do it.
func TestSyncApplyChangesTagsOnAnUnchangedFolder(t *testing.T) {
	for _, k := range draftKindTagFixtures {
		t.Run(k.name, func(t *testing.T) {
			fx, route := k.setup(t)
			adoptFixture(t, fx)
			if code, line, _, out := applyOnce(t, fx); code != syncExitClean {
				t.Fatalf("first apply: exit %d %+v\n%s", code, line, out)
			}
			manifestTags(k.kind, fx.root)(t, `["Finance"]`)
			code, line, _, out := applyOnce(t, fx)
			if code != syncExitClean || !strings.Contains(line.Detail, "changed the tags on the live") {
				t.Fatalf("apply: exit %d %+v\n%s", code, line, out)
			}
			if drafts := fx.drafts(); len(drafts) != 0 {
				t.Errorf("a tag-only change opened %v", drafts)
			}
			if got := route.names(k.target); got != "Finance" {
				t.Fatalf("tags = %q", got)
			}
			if _, line, _, _ := applyOnce(t, fx); line.Detail != applyNothingToPush {
				t.Errorf("the next apply: %+v", line)
			}
		})
	}
}

// TestTagsInAFolderWithNoNamedStackAreRecordedLocally: no lock to hold the
// record, so the local baseline does, and a dropped name is removed.
func TestTagsInAFolderWithNoNamedStackAreRecordedLocally(t *testing.T) {
	f := newFakeInstance(t)
	f.AddWorkflow(&api.Workflow{ID: "wf-1", Lifecycle: api.LifecycleLive, FeatureScope: "private"},
		api.WorkflowFile{Path: "main.py", Content: "x\n"})
	signIn(t, f)
	root := cloneFolder(t, f, "wf-1")
	route := installTagRoute(&f.hook)
	manifestTags(wfdir.WorkflowKind, root)(t, `["Finance","Sales"]`)
	if out, err := runCLI(t, root, "wf", "push", "--json"); err != nil {
		t.Fatalf("push: %v\n%s", err, out)
	}
	state, err := wfdir.LoadState(root)
	if err != nil {
		t.Fatal(err)
	}
	if got := appliedNames(stateForKey(state, f.Key()).TagsApplied(wfdir.WorkflowKind, "", "wf-1")); got != "Finance,Sales" {
		t.Fatalf("local record = %q", got)
	}
	manifestTags(wfdir.WorkflowKind, root)(t, `["Finance"]`)
	if out, err := runCLI(t, root, "wf", "push", "--json"); err != nil {
		t.Fatalf("push: %v\n%s", err, out)
	}
	if got := route.names(api.TagTargetWorkflow + "/wf-1"); got != "Finance" {
		t.Fatalf("tags = %q", got)
	}
}

// TestARefusedTagStillLetsAnAutomationAndAnAgentLand: their writes go live
// directly, and a tag failure after them is said without undoing them.
func TestARefusedTagStillLetsAnAutomationAndAnAgentLand(t *testing.T) {
	t.Run("automation", func(t *testing.T) {
		f := newFakeAutomationInstance(t)
		signInAutomation(t, f)
		f.AddAutomation(cronRow("nightly"))
		dir := t.TempDir()
		manifest, lock := automationStack(f, "collection-1",
			map[string]string{"nightly.json": "job-1"}, map[string]string{"nightly.json": anchoredAt(baseTime)})
		body := strings.Replace(taggedAutomationBody, "Refresh the nightly aggregates.", "Refresh them twice.", 1)
		writeAutomationFolder(t, dir, manifest, lock, map[string]string{"nightly.json": withTags(t, body, `["Finance"]`)})
		route := installTagRoute(&f.hook)
		route.failPatch = http.StatusForbidden
		_, stderr, err := runAutomationCLI(t, dir, "automation", "push")
		if err == nil || !strings.Contains(err.Error(), "nightly.json tags not applied") {
			t.Fatalf("push: %v\n%s", err, stderr)
		}
		if got := f.RowOf("job-1").Prompt; got != "Refresh them twice." {
			t.Fatalf("prompt = %q", got)
		}
	})
	t.Run("Agent", func(t *testing.T) {
		f := newFakeAgentInstance(t)
		signInAgent(t, f)
		f.AddAgent(&api.Agent{ID: agentTriageID, Name: "Triage", Prompt: "Read the inbox.\n"})
		root := agentFolder(t, f, map[string]string{
			"triage.json": `{"name": "Triage", "tags": ["Finance"]}`, "triage.md": "Read the inbox twice.\n",
		}, map[string]string{"triage.json": agentTriageID}, map[string]string{"triage.json": anchoredAt(baseTime)}, nil, nil)
		route := installTagRoute(&f.hook)
		route.failPatch = http.StatusForbidden
		out, stderr, err := applyAgents(t, root, "--json")
		if err == nil || !strings.Contains(out, syncReasonTagsNotApplied) || !strings.Contains(out, "triage.json tags not applied") {
			t.Fatalf("apply: %v\n%s\n%s", err, out, stderr)
		}
		if got := f.RowOf(agentTriageID).Prompt; got != "Read the inbox twice.\n" {
			t.Fatalf("prompt = %q", got)
		}
	})
}

// TestAPushRefusedForADroppedBindingWritesNoTag: its code landed, but the push
// exits non-zero, and a refused push writes no tag.
func TestAPushRefusedForADroppedBindingWritesNoTag(t *testing.T) {
	f := newFakeInstance(t)
	f.AddWorkflow(&api.Workflow{ID: "wf-1", Lifecycle: api.LifecycleLive, FeatureScope: "private"},
		api.WorkflowFile{Path: "main.py", Content: "x\n"})
	signIn(t, f)
	root := cloneFolder(t, f, "wf-1")
	route := installTagRoute(&f.hook)
	f.validate = &api.ValidateResult{Findings: []api.ValidateFinding{{
		Severity: "warning", Code: api.FindingSecretDropped,
		Message: `secret "secret-other-org" isn't reachable to you`, Path: "main.py",
	}}}
	writeLocal(t, root, "main.py", "y\n")
	manifestTags(wfdir.WorkflowKind, root)(t, `["Finance"]`)

	out, err := runCLI(t, root, "wf", "push", "--json")
	if err == nil || !strings.Contains(err.Error(), "--allow-dropped-bindings") {
		t.Fatalf("push: %v\n%s", err, out)
	}
	if pushed, _ := decodeJSON(t, out)["pushed"].([]any); len(pushed) != 1 {
		t.Fatalf("the code did not land: %s", out)
	}
	if calls, _ := route.counts(); calls != 0 {
		t.Fatalf("a refused push made %d tag call(s)", calls)
	}
	state, err := wfdir.LoadState(root)
	if err != nil {
		t.Fatal(err)
	}
	if got := stateForKey(state, f.Key()).TagsApplied(wfdir.WorkflowKind, "", "wf-1"); got != nil {
		t.Fatalf("a refused push recorded %v", got)
	}
}

// TestSyncApplySaysATagOnlyChangeOnAnAutomationAndAnAgent: the line reads as a
// workflow's or app's does, not as nothing written.
func TestSyncApplySaysATagOnlyChangeOnAnAutomationAndAnAgent(t *testing.T) {
	const want = "changed the tags on the live %s (+Finance); its code was already up to date"
	t.Run("automation", func(t *testing.T) {
		fx := automationIdempotenceFixture(t)
		installTagRoute(&fx.automation.hook)
		adoptFixture(t, fx)
		if code, line, _, out := applyOnce(t, fx); code != syncExitClean {
			t.Fatalf("first apply: exit %d %+v\n%s", code, line, out)
		}
		writeLocal(t, fx.root, "nightly.json", `{"cronExpr": "0 2 * * *", "tags": ["Finance"]}`)
		if code, line, _, out := applyOnce(t, fx); code != syncExitClean || line.Detail != fmt.Sprintf(want, "automation") {
			t.Fatalf("apply: exit %d, detail %q\n%s", code, line.Detail, out)
		}
	})
	t.Run("Agent", func(t *testing.T) {
		f := newFakeAgentInstance(t)
		signInAgent(t, f)
		f.AddAgent(&api.Agent{ID: agentTriageID, Name: "Triage", Prompt: "Read the inbox.\n"})
		root := agentFolder(t, f, map[string]string{
			"triage.json": `{"name": "Triage"}`, "triage.md": "Read the inbox.\n",
		}, map[string]string{"triage.json": agentTriageID}, map[string]string{"triage.json": anchoredAt(baseTime)}, nil, nil)
		installTagRoute(&f.hook)
		writeLocal(t, root, "triage.json", `{"name": "Triage", "tags": ["Finance"]}`)
		out, stderr, err := applyAgents(t, root, "--json")
		if err != nil {
			t.Fatalf("apply: %v\n%s\n%s", err, out, stderr)
		}
		if line := applyFolderLine(t, applyReportOf(t, out), filepath.Base(root)); line.Detail != fmt.Sprintf(want, "Agent") {
			t.Fatalf("detail %q\n%s", line.Detail, out)
		}
	})
}

// TestAnAutomationFolderWithNoNamedStackRefusesTags: it has nowhere to record
// what a list applied, so a list could only add; with no `tags` key it pushes.
func TestAnAutomationFolderWithNoNamedStackRefusesTags(t *testing.T) {
	f := newFakeAutomationInstance(t)
	signInAutomation(t, f)
	f.AddAutomation(cronRow("nightly"))
	dir := t.TempDir()
	writeAutomationFolder(t, dir, &wfdir.Manifest{Instances: []wfdir.Instance{{
		URL: f.URL(), TenantID: testTenantID,
		Binding: wfdir.Binding{FeatureID: "collection-1", Automations: map[string]string{"nightly.json": "job-1"}},
	}}}, nil, map[string]string{"nightly.json": withTags(t, taggedAutomationBody, `["Finance"]`)})
	route := installTagRoute(&f.hook)

	_, stderr, err := runAutomationCLI(t, dir, "automation", "push")
	if err == nil || !strings.Contains(err.Error(), "nightly.json lists tags") || !strings.Contains(err.Error(), "--stack") {
		t.Fatalf("push: %v\n%s", err, stderr)
	}
	if calls, _ := route.counts(); calls != 0 || f.RowOf("job-1").Prompt != "Refresh the nightly aggregates." {
		t.Fatalf("a refused push sent %d tag call(s), prompt %q", calls, f.RowOf("job-1").Prompt)
	}

	writeLocal(t, dir, "nightly.json", strings.Replace(taggedAutomationBody, "the nightly", "the", 1))
	if _, stderr, err := runAutomationCLI(t, dir, "automation", "push"); err != nil {
		t.Fatalf("push with no tags key: %v\n%s", err, stderr)
	}
	if got := f.RowOf("job-1").Prompt; got != "Refresh the aggregates." {
		t.Fatalf("prompt = %q", got)
	}
}

// TestAFolderWithNoNamedStackSaysItsListCanOnlyAdd: its record is local state,
// so a checkout without one says this push can only add, once, until a push
// records one.
func TestAFolderWithNoNamedStackSaysItsListCanOnlyAdd(t *testing.T) {
	f := newFakeInstance(t)
	f.AddWorkflow(&api.Workflow{ID: "wf-1", Lifecycle: api.LifecycleLive, FeatureScope: "private"},
		api.WorkflowFile{Path: "main.py", Content: "x\n"})
	signIn(t, f)
	root := cloneFolder(t, f, "wf-1")
	installTagRoute(&f.hook)
	manifestTags(wfdir.WorkflowKind, root)(t, `["Finance"]`)
	const note = "this push can only add tags, and a name deleted from a list elsewhere is not removed"
	for i, want := range []int{1, 0} {
		out, stderr, err := runAutomationCLI(t, root, "wf", "push")
		if err != nil {
			t.Fatalf("push %d: %v\n%s\n%s", i+1, err, out, stderr)
		}
		if got := strings.Count(stderr, note); got != want {
			t.Fatalf("push %d said the note %d time(s), want %d:\n%s", i+1, got, want, stderr)
		}
	}
}

// TestAProposalNamesATagOnlyChange: the plan a proposal is made from names the
// change on the unit, and keeps it where it says your draft is discarded.
func TestAProposalNamesATagOnlyChange(t *testing.T) {
	for _, k := range draftKindTagFixtures {
		t.Run(k.name, func(t *testing.T) {
			fx, _ := k.setup(t)
			adoptFixture(t, fx)
			if code, line, _, out := applyOnce(t, fx); code != syncExitClean {
				t.Fatalf("first apply: exit %d %+v\n%s", code, line, out)
			}
			manifestTags(k.kind, fx.root)(t, `["Finance"]`)
			out, _ := runCLI(t, fx.tree, "sync", "apply", "--stack", "prod", "--dry-run", "--json")
			line := applyFolderLine(t, applyReportOf(t, out), filepath.Base(fx.root))
			if len(line.Units) == 0 || line.Units[0].Action != string(applyActionUpdate) || !strings.Contains(line.Units[0].Detail, "tags: +Finance") {
				t.Fatalf("the dry run does not name the tag change: %+v", line)
			}
			if out, _ := runCLI(t, fx.tree, "sync", "status", "--stack", "prod"); !strings.Contains(out, "tags: +Finance") {
				t.Errorf("sync status does not name the tag change:\n%s", out)
			}
		})
	}
	t.Run("kept beside a discarded draft", func(t *testing.T) {
		u := syncApplyUnitReport{Action: string(applyActionRefuse), Reason: syncReasonDraftOpen,
			Draft: &openDraft{ID: "wf-draft"}, tags: "tags: +Finance"}
		folders := []syncApplyFolderReport{{Kind: wfdir.KindWorkflow, Verdict: verdictRefused, Reason: syncReasonDraftOpen, Units: []syncApplyUnitReport{u}}}
		if err := passOwnDrafts(context.Background(), nil, folders); err != nil {
			t.Fatal(err)
		}
		if got := folders[0].Units[0].Detail; !strings.Contains(got, "is discarded") || !strings.Contains(got, "tags: +Finance") {
			t.Fatalf("detail = %q", got)
		}
	})
}

// TestTagsWaitOnARowThatIsNotLive: only a live row is one a member can tag, so
// an archived workflow or one in review waits as a never-published one does,
// and says which it is. (A data app's status refuses such an app before its
// tags.)
func TestTagsWaitOnARowThatIsNotLive(t *testing.T) {
	for lifecycle, want := range map[string]string{api.LifecycleArchived: "is archived", api.LifecycleProposed: "is in review"} {
		t.Run(lifecycle, func(t *testing.T) {
			fx := workflowIdempotenceFixture(t)
			route := installTagRoute(&fx.wf.hook)
			manifestTags(wfdir.WorkflowKind, fx.root)(t, `["Finance"]`)
			fx.wf.mu.Lock()
			fx.wf.workflows["wf-1"].Lifecycle = lifecycle
			fx.wf.mu.Unlock()
			out, err := runCLI(t, fx.root, "wf", "status", "--json")
			if err != nil {
				t.Fatalf("status: %v\n%s", err, out)
			}
			remote, _ := decodeJSON(t, out)["remote"].(map[string]any)
			tags, _ := remote["tags"].(map[string]any)
			if tags["state"] != tagStateWaiting || !strings.Contains(fmt.Sprint(tags["reason"]), want) {
				t.Fatalf("status tags = %v, want waiting because the workflow %s", tags, want)
			}
			if calls, _ := route.counts(); calls != 0 {
				t.Fatalf("status sent %d tag call(s)", calls)
			}
		})
	}
}
