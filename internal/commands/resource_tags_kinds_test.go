package commands

import (
	"encoding/json"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ronjatech/ronja-cli/internal/api"
	"github.com/ronjatech/ronja-cli/internal/taglist"
	"github.com/ronjatech/ronja-cli/internal/wfdir"
)

// tagScene is one kind's folder, holding a list, and its live resource.
type tagScene struct {
	route *fakeTagRoute
	// path is the file that lists the tags, which messages name.
	path string
	// target is the route's "<kind>/<id>" of the live resource, read after the
	// first push (a metric is created by it).
	target func(t *testing.T) string
	// setTags rewrites the list; "" removes the key.
	setTags func(t *testing.T, raw string)
	// push is the kind's deploy: its output, stderr and error.
	push func(t *testing.T) (string, string, error)
	// drift is a colleague's change on the server beside one in the folder,
	// whose file then lists raw: the next push is refused as drift.
	drift func(t *testing.T, raw string)
	// edit changes the resource's own content beside a list raw, and landed
	// reports that a push wrote it.
	edit   func(t *testing.T, raw string)
	landed func(t *testing.T) bool
	// status is the folder's status as a person reads it.
	status func(t *testing.T) string
	// dryRun is `sync apply --dry-run --json`, the plan a proposal is made
	// from; nil for a classic workflow or app folder, whose dry run compares
	// no files (TestAProposalNamesATagOnlyChange covers the adopted one).
	dryRun func(t *testing.T) string
}

type tagKind struct {
	name   string
	target string // api.TagTarget*
	// stackless is a folder with no named stack, whose record is the local
	// baseline's.
	stackless bool
	// tagsPastDrift is a kind whose tags apply before its drift refusal (a
	// metric, a table file); the others' wait for the push to land.
	tagsPastDrift bool
	setup         func(t *testing.T, raw string) *tagScene
}

func tagListOf(t *testing.T, raw string) taglist.List {
	t.Helper()
	if raw == "" {
		return nil
	}
	var list taglist.List
	if err := json.Unmarshal([]byte(raw), &list); err != nil {
		t.Fatalf("tags %s: %v", raw, err)
	}
	return list
}

// withTags is a JSON object with its "tags" key set to raw, or removed.
func withTags(t *testing.T, body, raw string) string {
	t.Helper()
	var doc map[string]any
	if err := json.Unmarshal([]byte(body), &doc); err != nil {
		t.Fatal(err)
	}
	delete(doc, "tags")
	if raw != "" {
		var list any
		if err := json.Unmarshal([]byte(raw), &list); err != nil {
			t.Fatal(err)
		}
		doc["tags"] = list
	}
	return marshalJSON(t, doc)
}

func manifestTags(kind wfdir.Kind, root string) func(t *testing.T, raw string) {
	return func(t *testing.T, raw string) {
		editFolderManifest(t, root, kind, func(m *wfdir.Manifest) { m.Tags = tagListOf(t, raw) })
	}
}

func fixedTarget(kind, id string) func(*testing.T) string {
	return func(*testing.T) string { return kind + "/" + id }
}

const taggedAutomationBody = `{"triggerKind": "cron", "cronExpr": "0 2 * * *", "prompt": "Refresh the nightly aggregates."}`

var tagKinds = []tagKind{
	{name: "workflow", target: api.TagTargetWorkflow, stackless: true, setup: func(t *testing.T, raw string) *tagScene {
		f := newFakeInstance(t)
		f.AddWorkflow(&api.Workflow{ID: "wf-1", Lifecycle: api.LifecycleLive, FeatureScope: "private"},
			api.WorkflowFile{Path: "main.py", Content: "x\n"})
		signIn(t, f)
		root := cloneFolder(t, f, "wf-1")
		s := &tagScene{route: installTagRoute(&f.hook), path: wfdir.ManifestName,
			target: fixedTarget(api.TagTargetWorkflow, "wf-1"), setTags: manifestTags(wfdir.WorkflowKind, root),
			push: func(t *testing.T) (string, string, error) { return runAutomationCLI(t, root, "wf", "push", "--json") },
			edit: func(t *testing.T, raw string) {
				writeLocal(t, root, "main.py", "mine\n")
				manifestTags(wfdir.WorkflowKind, root)(t, raw)
			},
			landed: func(*testing.T) bool {
				return slices.ContainsFunc(slices.Collect(maps.Values(f.files)), func(files []api.WorkflowFile) bool {
					return slices.ContainsFunc(files, func(w api.WorkflowFile) bool { return w.Path == "main.py" && w.Content == "mine\n" })
				})
			},
			status: statusOf(root, "wf", "status"),
			drift: func(t *testing.T, raw string) {
				f.putFile("wf-1", "main.py", "theirs\n")
				writeLocal(t, root, "main.py", "mine\n")
				manifestTags(wfdir.WorkflowKind, root)(t, raw)
			}}
		s.setTags(t, raw)
		return s
	}},
	{name: "data app", target: api.TagTargetDataApp, setup: func(t *testing.T, raw string) *tagScene {
		f := newFakeAppInstance(t)
		root := cloneTitledApp(t, f)
		s := &tagScene{route: installTagRoute(&f.hook), path: wfdir.ManifestName,
			target: fixedTarget(api.TagTargetDataApp, "app-1"), setTags: manifestTags(wfdir.DataAppKind, root),
			push: func(t *testing.T) (string, string, error) {
				return runAutomationCLI(t, root, "app", "push", "--no-validate", "--json")
			},
			edit: func(t *testing.T, raw string) {
				writeLocal(t, root, "App.tsx", "mine\n")
				manifestTags(wfdir.DataAppKind, root)(t, raw)
			},
			landed: func(*testing.T) bool {
				return slices.ContainsFunc(slices.Collect(maps.Values(f.files)), func(files []api.DataAppFile) bool {
					return slices.ContainsFunc(files, func(w api.DataAppFile) bool { return w.Path == "App.tsx" && w.Content == "mine\n" })
				})
			},
			status: statusOf(root, "app", "status"),
			drift: func(t *testing.T, raw string) {
				// A publish in Ronja: a change to a live app's files is a new version.
				f.snapshotHead("app-1")
				f.putFile("app-1", "App.tsx", "theirs\n")
				f.versions["app-1"] = append([]api.DataApp{{ID: "dav-web", CreatedBy: fakePrincipal, CommittedAt: webPublishedAt()}}, f.versions["app-1"]...)
				writeLocal(t, root, "App.tsx", "mine\n")
				manifestTags(wfdir.DataAppKind, root)(t, raw)
			}}
		s.setTags(t, raw)
		return s
	}},
	{name: "automation", target: api.TagTargetAutomation, setup: func(t *testing.T, raw string) *tagScene {
		f := newFakeAutomationInstance(t)
		signInAutomation(t, f)
		f.AddAutomation(cronRow("nightly"))
		dir := t.TempDir()
		manifest, lock := automationStack(f, "collection-1",
			map[string]string{"nightly.json": "job-1"}, map[string]string{"nightly.json": anchoredAt(baseTime)})
		writeAutomationFolder(t, dir, manifest, lock, map[string]string{"nightly.json": withTags(t, taggedAutomationBody, raw)})
		return &tagScene{route: installTagRoute(&f.hook), path: "nightly.json",
			target: fixedTarget(api.TagTargetAutomation, "job-1"),
			setTags: func(t *testing.T, raw string) {
				writeLocal(t, dir, "nightly.json", withTags(t, taggedAutomationBody, raw))
			},
			push: func(t *testing.T) (string, string, error) {
				return runAutomationCLI(t, dir, "automation", "push", "--json")
			},
			edit: func(t *testing.T, raw string) {
				writeLocal(t, dir, "nightly.json", withTags(t, strings.Replace(taggedAutomationBody, "the nightly aggregates", "them twice", 1), raw))
			},
			landed: func(*testing.T) bool { return f.RowOf("job-1").Prompt == "Refresh them twice." },
			status: statusOf(dir, "automation", "status"),
			dryRun: statusOf(dir, "sync", "apply", "--stack", "prod", "--dry-run", "--json"),
			drift: func(t *testing.T, raw string) {
				f.Touch("job-1", baseTime.Add(time.Hour))
				body := strings.Replace(taggedAutomationBody, "Refresh the nightly aggregates.", "Refresh them twice.", 1)
				writeLocal(t, dir, "nightly.json", withTags(t, body, raw))
			}}
	}},
	{name: "Agent", target: api.TagTargetAgent, setup: func(t *testing.T, raw string) *tagScene {
		f := newFakeAgentInstance(t)
		signInAgent(t, f)
		f.AddAgent(&api.Agent{ID: agentTriageID, Name: "Triage", Prompt: "Read the inbox.\n"})
		root := agentFolder(t, f, map[string]string{
			"triage.json": withTags(t, `{"name": "Triage"}`, raw), "triage.md": "Read the inbox.\n",
		}, map[string]string{"triage.json": agentTriageID}, map[string]string{"triage.json": anchoredAt(baseTime)}, nil, nil)
		return &tagScene{route: installTagRoute(&f.hook), path: "triage.json",
			target: fixedTarget(api.TagTargetAgent, agentTriageID),
			setTags: func(t *testing.T, raw string) {
				writeLocal(t, root, "triage.json", withTags(t, `{"name": "Triage"}`, raw))
			},
			push: func(t *testing.T) (string, string, error) { return applyAgents(t, root) },
			edit: func(t *testing.T, raw string) {
				writeLocal(t, root, "triage.md", "Read the inbox carefully.\n")
				writeLocal(t, root, "triage.json", withTags(t, `{"name": "Triage"}`, raw))
			},
			landed: func(*testing.T) bool { return f.RowOf(agentTriageID).Prompt == "Read the inbox carefully.\n" },
			status: statusOf(filepath.Dir(root), "sync", "status", "--stack", "prod"),
			dryRun: statusOf(filepath.Dir(root), "sync", "apply", "--stack", "prod", "--dry-run", "--json"),
			drift: func(t *testing.T, raw string) {
				f.EditInRonja(agentTriageID, "Read the inbox twice.\n")
				writeLocal(t, root, "triage.md", "Read the inbox carefully.\n")
				writeLocal(t, root, "triage.json", withTags(t, `{"name": "Triage"}`, raw))
			}}
	}},
	{name: "metric", target: api.TagTargetTable, tagsPastDrift: true, setup: func(t *testing.T, raw string) *tagScene {
		f := newFakePipelineInstance(t)
		signInPipeline(t, f)
		root := seedTaggedStack(t, f, raw)
		return &tagScene{route: installTagRoute(&f.hook), path: taggedPath,
			target:  func(t *testing.T) string { return api.TagTargetTable + "/" + metricIDOf(t, root) },
			setTags: func(t *testing.T, raw string) { setTags(t, root, raw) },
			push: func(t *testing.T) (string, string, error) {
				return runPipelineCLI(t, root, "pipeline", "push", "--json")
			},
			edit: func(t *testing.T, raw string) {
				writeLocal(t, root, taggedPath, `{"recipe":{"source":"table-orders","value":"margin"},"tags":`+raw+`}`)
			},
			landed: func(t *testing.T) bool {
				return pipelineRowHolds(f, metricIDOf(t, root), func(row *api.Table) bool { return strings.Contains(string(row.MetricRecipe), "margin") })
			},
			status: statusOf(root, "pipeline", "status"),
			dryRun: statusOf(filepath.Dir(root), "sync", "apply", "--stack", "dev", "--dry-run", "--json"),
			drift: func(t *testing.T, raw string) {
				if out, stderr, err := runPipelineCLI(t, root, "pipeline", "push"); err != nil {
					t.Fatalf("create: %v\n%s\n%s", err, out, stderr)
				}
				f.mu.Lock()
				f.tables[metricIDOf(t, root)].MetricRecipe = canonicalRecipe(t, json.RawMessage(`{"source":"table-orders","value":"cost"}`))
				f.mu.Unlock()
				setTags(t, root, raw)
			}}
	}},
	{name: "table file", target: api.TagTargetTable, tagsPastDrift: true, setup: func(t *testing.T, raw string) *tagScene {
		fx := pipelineIdempotenceFixture(t)
		adoptFixture(t, fx)
		if code, line, _, out := applyOnce(t, fx); code != syncExitClean {
			t.Fatalf("first apply: exit %d %+v\n%s", code, line, out)
		}
		const body = `{"description": "One row per invoice line.", "columns": {"amount": "line total"}}`
		s := &tagScene{route: installTagRoute(&fx.pipeline.hook), path: "tables/fortnox_invoices.json",
			target: fixedTarget(api.TagTargetTable, "table-raw"),
			setTags: func(t *testing.T, raw string) {
				writeSidecar(t, fx.root, "fortnox_invoices", withTags(t, body, raw))
			},
			push: func(t *testing.T) (string, string, error) {
				return runPipelineCLI(t, fx.root, "pipeline", "push", "--json")
			},
			edit: func(t *testing.T, raw string) {
				writeSidecar(t, fx.root, "fortnox_invoices", withTags(t, strings.Replace(body, "per invoice line", "per line", 1), raw))
			},
			landed: func(*testing.T) bool {
				return pipelineRowHolds(fx.pipeline, "table-raw", func(row *api.Table) bool { return row.Description == "One row per line." })
			},
			status: statusOf(fx.root, "pipeline", "status"),
			dryRun: statusOf(fx.tree, "sync", "apply", "--stack", "prod", "--dry-run", "--json"),
			drift: func(t *testing.T, raw string) {
				fx.pipeline.mu.Lock()
				fx.pipeline.tables["table-raw"].Description = "Changed in the web app."
				fx.pipeline.mu.Unlock()
				writeSidecar(t, fx.root, "fortnox_invoices", withTags(t, strings.Replace(body, "per invoice line", "per line", 1), raw))
			}}
		s.setTags(t, raw)
		return s
	}},
	{name: "built table", target: api.TagTargetTable, tagsPastDrift: true, setup: func(t *testing.T, raw string) *tagScene {
		f := newFakePipelineInstance(t)
		signInPipeline(t, f)
		root := builtTableFolder(t, f)
		s := &tagScene{route: installTagRoute(&f.hook), path: builtTagsPath,
			target:  func(t *testing.T) string { return api.TagTargetTable + "/" + builtTableIDOf(t, root) },
			setTags: func(t *testing.T, raw string) { writeBuiltTags(t, root, raw) },
			push: func(t *testing.T) (string, string, error) {
				return runPipelineCLI(t, root, "pipeline", "push", "--json")
			},
			edit: func(t *testing.T, raw string) {
				writeLocal(t, root, "orders.sql", "SELECT 3 AS mine\n")
				writeBuiltTags(t, root, raw)
			},
			landed: func(t *testing.T) bool {
				return pipelineRowHolds(f, builtTableIDOf(t, root), func(row *api.Table) bool { return strings.Contains(row.Code, "mine") })
			},
			status: statusOf(root, "pipeline", "status"),
			dryRun: statusOf(filepath.Dir(root), "sync", "apply", "--stack", "dev", "--dry-run", "--json"),
			drift: func(t *testing.T, raw string) {
				if out, stderr, err := runPipelineCLI(t, root, "pipeline", "push"); err != nil {
					t.Fatalf("create: %v\n%s\n%s", err, out, stderr)
				}
				f.mu.Lock()
				f.tables[builtTableIDOf(t, root)].Code = "SELECT 2 AS theirs"
				f.mu.Unlock()
				writeLocal(t, root, "orders.sql", "SELECT 3 AS mine\n")
				writeBuiltTags(t, root, raw)
			}}
		s.setTags(t, raw)
		return s
	}},
}

const builtTagsPath = "tables/orders.json"

// pipelineRowHolds asks a live row and the caller's open draft of it.
func pipelineRowHolds(f *fakePipelineInstance, id string, holds func(*api.Table) bool) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, rowID := range []string{id, f.draftOf[id]} {
		if row := f.tables[rowID]; row != nil && holds(row) {
			return true
		}
	}
	return false
}

// builtTableFolder is a named-stack pipeline folder building orders.sql, whose
// table its first push creates.
func builtTableFolder(t *testing.T, f *fakePipelineInstance) string {
	t.Helper()
	f.AddFeature("collection-1", "Sales pipeline", "private")
	root := filepath.Join(t.TempDir(), "sales")
	manifest := &wfdir.Manifest{Kind: wfdir.KindPipeline, Title: "Sales pipeline",
		Stacks: map[string]wfdir.Stack{"dev": {URL: f.URL(), TenantID: testTenantID, FeatureID: "collection-1"}}}
	writePipelineFolder(t, root, manifest, map[string]string{"orders.sql": "SELECT 1 AS n\n"})
	return root
}

func writeBuiltTags(t *testing.T, root, raw string) {
	t.Helper()
	if raw == "" {
		writeLocal(t, root, builtTagsPath, "{}\n")
		return
	}
	writeLocal(t, root, builtTagsPath, `{"tags": `+raw+"}\n")
}

func builtTableIDOf(t *testing.T, root string) string {
	t.Helper()
	lock, err := wfdir.LoadLock(root)
	if err != nil {
		t.Fatal(err)
	}
	id := lock.Stacks["dev"].Tables["orders.sql"].TableID
	if id == "" {
		t.Fatal("orders.sql has no table")
	}
	return id
}

func statusOf(dir string, args ...string) func(t *testing.T) string {
	return func(t *testing.T) string {
		out, stderr, _ := runAutomationCLI(t, dir, args...)
		return out + stderr
	}
}

func mustTagPush(t *testing.T, s *tagScene) string {
	t.Helper()
	out, stderr, err := s.push(t)
	if err != nil {
		t.Fatalf("push: %v\n%s\n%s", err, out, stderr)
	}
	return out + stderr
}
