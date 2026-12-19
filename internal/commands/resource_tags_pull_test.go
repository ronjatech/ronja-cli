package commands

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ronjatech/ronja-cli/internal/api"
	"github.com/ronjatech/ronja-cli/internal/wfdir"
)

// TestAPullWritesNoTag: a pull writes no tag, and takes the live tags into a
// file that has a list.
func TestAPullWritesNoTag(t *testing.T) {
	cases := []struct {
		kind    string
		target  string
		file    string
		hook    func(fx idempotenceFixture) *routeHook
		setTags func(t *testing.T, fx idempotenceFixture)
	}{
		{"workflow", api.TagTargetWorkflow + "/wf-1", wfdir.ManifestName, func(fx idempotenceFixture) *routeHook { return &fx.wf.hook }, func(t *testing.T, fx idempotenceFixture) {
			manifestTags(wfdir.WorkflowKind, fx.root)(t, `["Finance"]`)
		}},
		{"data app", api.TagTargetDataApp + "/app-1", wfdir.ManifestName, func(fx idempotenceFixture) *routeHook { return &fx.app.hook }, func(t *testing.T, fx idempotenceFixture) {
			manifestTags(wfdir.DataAppKind, fx.root)(t, `["Finance"]`)
		}},
		{"automation", api.TagTargetAutomation + "/job-1", "nightly.json", func(fx idempotenceFixture) *routeHook { return &fx.automation.hook }, func(t *testing.T, fx idempotenceFixture) {
			writeLocal(t, fx.root, "nightly.json", `{"cronExpr": "0 2 * * *", "tags": ["Finance"]}`)
		}},
	}
	for _, c := range cases {
		t.Run(c.kind, func(t *testing.T) {
			inCleanGit(t)
			fx := idempotenceFixtures()[c.kind](t)
			route := installTagRoute(c.hook(fx))
			adoptFixture(t, fx)
			if code, line, _, out := applyOnce(t, fx); code != syncExitClean {
				t.Fatalf("first apply: exit %d %+v\n%s", code, line, out)
			}
			c.setTags(t, fx)
			webEditOf(t, c.kind, fx)
			route.tagInWebApp(c.target, "Ops")
			if out, err := runCLI(t, fx.root, append(pullArgsOf(c.kind), "--json")...); err != nil {
				t.Fatalf("pull: %v\n%s", err, out)
			}
			if _, patches := route.counts(); patches != 0 {
				t.Fatalf("a pull sent %d tag PATCH(es)", patches)
			}
			if body := readLocal(t, fx.root, c.file); !strings.Contains(body, `"Ops"`) || strings.Contains(body, `"Finance"`) {
				t.Fatalf("the pull did not take the live tags into %s:\n%s", c.file, body)
			}
		})
	}
}

// TestAPullTakesTheLiveTagsIntoAnAgentFile: the Agent kind of TestAPullWritesNoTag.
func TestAPullTakesTheLiveTagsIntoAnAgentFile(t *testing.T) {
	f := newFakeAgentInstance(t)
	signInAgent(t, f)
	f.AddAgent(&api.Agent{ID: agentTriageID, Name: "Triage", Prompt: "Read the inbox.\n"})
	root := agentFolder(t, f, map[string]string{
		"triage.json": `{"name": "Triage", "tags": ["Finance"]}`, "triage.md": "Read the inbox.\n",
	}, map[string]string{"triage.json": agentTriageID}, map[string]string{"triage.json": anchoredAt(baseTime)}, nil, nil)
	route := installTagRoute(&f.hook)
	if out, stderr, err := applyAgents(t, root); err != nil {
		t.Fatalf("apply: %v\n%s\n%s", err, out, stderr)
	}
	route.tagInWebApp(api.TagTargetAgent+"/"+agentTriageID, "Ops")
	_, before := route.counts()
	if out, stderr, err := runAgentCLI(t, root, "sync", "pull", "--stack", "prod", "--force"); err != nil {
		t.Fatalf("pull: %v\n%s\n%s", err, out, stderr)
	}
	if _, after := route.counts(); after != before {
		t.Fatalf("a pull sent %d tag PATCH(es)", after-before)
	}
	if body := readLocal(t, root, "triage.json"); !strings.Contains(body, `"Ops"`) || !strings.Contains(body, `"Finance"`) {
		t.Fatalf("the pull did not take the live tags into triage.json:\n%s", body)
	}
}

// TestACloneReadsAsCleanWithItsTags: a clone writes the tags it found and
// records them, so status then has nothing to change.
func TestACloneReadsAsCleanWithItsTags(t *testing.T) {
	t.Run("workflow", func(t *testing.T) {
		f := newFakeInstance(t)
		f.AddWorkflow(&api.Workflow{ID: "wf-1", Lifecycle: api.LifecycleLive, FeatureScope: "private"},
			api.WorkflowFile{Path: "main.py", Content: "x\n"})
		signIn(t, f)
		route := installTagRoute(&f.hook)
		route.tagInWebApp(api.TagTargetWorkflow+"/wf-1", "Finance")
		root := cloneFolder(t, f, "wf-1")
		if body := readLocal(t, root, wfdir.ManifestName); !strings.Contains(body, `"Finance"`) {
			t.Fatalf("the clone wrote no list:\n%s", body)
		}
		if out, stderr, _ := runAutomationCLI(t, root, "wf", "status"); !strings.Contains(out+stderr, "holds every tag") {
			t.Fatalf("status after the clone:\n%s%s", out, stderr)
		}
		// Recorded: deleting the name removes the tag.
		manifestTags(wfdir.WorkflowKind, root)(t, `[]`)
		if out, stderr, err := runAutomationCLI(t, root, "wf", "push"); err != nil {
			t.Fatalf("push: %v\n%s\n%s", err, out, stderr)
		}
		if got := route.names(api.TagTargetWorkflow + "/wf-1"); got != "" {
			t.Fatalf("tags = %q", got)
		}
	})
	t.Run("built table", func(t *testing.T) {
		f := newFakePipelineInstance(t)
		signInPipeline(t, f)
		f.AddFeature("collection-1", "Sales pipeline", "private")
		f.AddTable(&api.Table{ID: "table-orders", Name: "orders", FeatureID: "collection-1", Code: "SELECT 1 AS n"})
		f.AddTable(&api.Table{ID: "table-items", Name: "items", FeatureID: "collection-1", Code: "SELECT 2 AS n"})
		route := installTagRoute(&f.hook)
		route.tagInWebApp(api.TagTargetTable+"/table-orders", "Finance")
		root := filepath.Join(t.TempDir(), "sales")
		if out, stderr, err := runPipelineCLI(t, filepath.Dir(root), "pipeline", "clone", "collection-1", root); err != nil {
			t.Fatalf("clone: %v\n%s\n%s", err, out, stderr)
		}
		if body := readLocal(t, root, "tables/orders.json"); !strings.Contains(body, `"Finance"`) {
			t.Fatalf("tables/orders.json:\n%s", body)
		}
		if _, err := os.Stat(filepath.Join(root, "tables", "items.json")); !os.IsNotExist(err) {
			t.Fatalf("a table with no tags got a tags file (%v)", err)
		}
		out, stderr, _ := runPipelineCLI(t, root, "pipeline", "status")
		if !strings.Contains(out+stderr, "holds every tag") || strings.Contains(out+stderr, "a push would change") {
			t.Fatalf("status after the clone:\n%s%s", out, stderr)
		}
	})
}

// TestAPullTakesATagRemovedInRonjaOutOfTheFile: a pull drops a recorded name
// whose tag was removed in Ronja from the file's list and the record, also
// from a file whose own changes it keeps; the next deploy then writes no tag,
// and leaves the tag alone when someone has put it back.
func TestAPullTakesATagRemovedInRonjaOutOfTheFile(t *testing.T) {
	type scene struct {
		hook   func(fx idempotenceFixture) *routeHook
		target string
		file   string
		list   func(t *testing.T, fx idempotenceFixture, raw string)
		// local is a change of the file's own, which the pull keeps; nil for none.
		local func(t *testing.T, fx idempotenceFixture)
		kept  string
		kind  string
	}
	aovWith := func(recipe, raw string) string {
		return `{"recipe":` + recipe + `,"reportingTimezone":"Europe/Stockholm","tags":` + raw + `}`
	}
	const sidecar = `{"description": "One row per invoice line.", "columns": {"amount": "line total"}}`
	scenes := map[string]scene{
		"workflow": {func(fx idempotenceFixture) *routeHook { return &fx.wf.hook }, api.TagTargetWorkflow + "/wf-1", wfdir.ManifestName,
			func(t *testing.T, fx idempotenceFixture, raw string) {
				manifestTags(wfdir.WorkflowKind, fx.root)(t, raw)
			}, nil, "", "workflow"},
		"data app": {func(fx idempotenceFixture) *routeHook { return &fx.app.hook }, api.TagTargetDataApp + "/app-1", wfdir.ManifestName,
			func(t *testing.T, fx idempotenceFixture, raw string) {
				manifestTags(wfdir.DataAppKind, fx.root)(t, raw)
			}, nil, "", "data app"},
		"automation": {func(fx idempotenceFixture) *routeHook { return &fx.automation.hook }, api.TagTargetAutomation + "/job-1", "nightly.json",
			func(t *testing.T, fx idempotenceFixture, raw string) {
				writeLocal(t, fx.root, "nightly.json", `{"cronExpr": "0 2 * * *", "tags": `+raw+`}`)
			}, nil, "", "automation"},
		"metric": {func(fx idempotenceFixture) *routeHook { return &fx.pipeline.hook }, api.TagTargetTable + "/metric-aov", "metrics/aov.json",
			func(t *testing.T, fx idempotenceFixture, raw string) {
				writeLocal(t, fx.root, "metrics/aov.json", aovWith(fx.pipeline.RecipeOf("metric-aov"), raw))
			}, nil, "", "pipeline"},
		"metric changed here": {func(fx idempotenceFixture) *routeHook { return &fx.pipeline.hook }, api.TagTargetTable + "/metric-aov", "metrics/aov.json",
			func(t *testing.T, fx idempotenceFixture, raw string) {
				writeLocal(t, fx.root, "metrics/aov.json", aovWith(fx.pipeline.RecipeOf("metric-aov"), raw))
			}, func(t *testing.T, fx idempotenceFixture) {
				writeLocal(t, fx.root, "metrics/aov.json", aovWith(`{"value":"revenue / orders","source":"table-orders","base_measures":[{"name":"revenue","agg":"sum","column":"net_amount"}]}`, `["Finance","Sales"]`))
			}, "net_amount", "pipeline"},
		"table file changed here": {func(fx idempotenceFixture) *routeHook { return &fx.pipeline.hook }, api.TagTargetTable + "/table-raw", "tables/fortnox_invoices.json",
			func(t *testing.T, fx idempotenceFixture, raw string) {
				writeSidecar(t, fx.root, "fortnox_invoices", withTags(t, sidecar, raw))
			}, func(t *testing.T, fx idempotenceFixture) {
				writeSidecar(t, fx.root, "fortnox_invoices", withTags(t, strings.Replace(sidecar, "per invoice line", "per line", 1), `["Finance","Sales"]`))
			}, "One row per line.", "pipeline"},
	}
	for name, c := range scenes {
		t.Run(name, func(t *testing.T) {
			inCleanGit(t)
			fx := idempotenceFixtures()[c.kind](t)
			route := installTagRoute(c.hook(fx))
			adoptFixture(t, fx)
			c.list(t, fx, `["Finance","Sales"]`)
			if code, line, _, out := applyOnce(t, fx); code != syncExitClean {
				t.Fatalf("first apply: exit %d %+v\n%s", code, line, out)
			}
			route.untagInWebApp(c.target, "Finance")
			if c.local != nil {
				c.local(t, fx)
			}
			_, before := route.counts()
			if out, err := runCLI(t, fx.root, append(pullArgsOf(c.kind), "--json")...); err != nil {
				t.Fatalf("pull: %v\n%s", err, out)
			}
			if _, after := route.counts(); after != before {
				t.Fatalf("a pull sent %d tag PATCH(es)", after-before)
			}
			body := readLocal(t, fx.root, c.file)
			if strings.Contains(body, `"Finance"`) || !strings.Contains(body, `"Sales"`) {
				t.Fatalf("the pull did not take the removed name out of %s:\n%s", c.file, body)
			}
			if c.kept != "" && !strings.Contains(body, c.kept) {
				t.Fatalf("the pull lost the file's own change:\n%s", body)
			}
			route.tagInWebApp(c.target, "Finance")
			if code, line, _, out := applyOnce(t, fx); code != syncExitClean {
				t.Fatalf("the apply after the pull: exit %d %+v\n%s", code, line, out)
			}
			if _, after := route.counts(); after != before || route.names(c.target) != "Finance,Sales" {
				t.Fatalf("the apply after the pull sent %d tag PATCH(es), leaving %q", after-before, route.names(c.target))
			}
		})
	}
}
