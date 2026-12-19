package commands

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ronjatech/ronja-cli/internal/api"
	"github.com/ronjatech/ronja-cli/internal/wfdir"
)

// TestATagsOnlyTableFileOutsideTheFoldersReachIsGated: decision 4a — a table
// file's tags are written only where its description could be.
func TestATagsOnlyTableFileOutsideTheFoldersReachIsGated(t *testing.T) {
	fx := pipelineIdempotenceFixture(t)
	adoptFixture(t, fx)
	if code, line, _, out := applyOnce(t, fx); code != syncExitClean {
		t.Fatalf("first apply: exit %d %+v\n%s", code, line, out)
	}
	route := installTagRoute(&fx.pipeline.hook)
	f := fx.pipeline
	f.mu.Lock()
	f.AddFeature("collection-other", "Finance", "organization")
	f.tables["table-raw"].FeatureID = "collection-other"
	f.mu.Unlock()
	writeSidecar(t, fx.root, "fortnox_invoices", `{"tags": ["Finance"]}`)

	_, stderr, err := runPipelineCLI(t, fx.root, "pipeline", "push")
	if err == nil || !strings.Contains(err.Error(), "documents the table table-raw") {
		t.Fatalf("a tags-only file on a table outside the folder's reach was not refused: %v\n%s", err, stderr)
	}
	if calls, _ := route.counts(); calls != 0 {
		t.Fatalf("the refused push made %d tag call(s)", calls)
	}
}

// TestABuiltTablesTagsFile covers tables/<stem>.json beside a .sql file.
func TestABuiltTablesTagsFile(t *testing.T) {
	setup := func(t *testing.T) (*fakePipelineInstance, *fakeTagRoute, string) {
		f := newFakePipelineInstance(t)
		signInPipeline(t, f)
		root := builtTableFolder(t, f)
		return f, installTagRoute(&f.hook), root
	}
	t.Run("a table the push creates gets its tags, and the dry run lists them as added first", func(t *testing.T) {
		_, route, root := setup(t)
		writeBuiltTags(t, root, `["Finance","Sales"]`)
		out, stderr, err := runPipelineCLI(t, filepath.Dir(root), "sync", "apply", "--stack", "dev", "--dry-run", "--allow-create", "--json")
		if err != nil || !strings.Contains(out, "tags: +Finance +Sales") {
			t.Fatalf("the dry run does not list the tags as added: %v\n%s\n%s", err, out, stderr)
		}
		mustPipelinePush(t, root)
		if got := route.names(api.TagTargetTable + "/" + builtTableIDOf(t, root)); got != "Finance,Sales" {
			t.Fatalf("tags = %q", got)
		}
	})
	t.Run("naming the .sql file on a push names its tags file too", func(t *testing.T) {
		_, route, root := setup(t)
		mustPipelinePush(t, root)
		writeBuiltTags(t, root, `["Finance"]`)
		if out, stderr, err := runPipelineCLI(t, root, "pipeline", "push", "orders.sql", "--json"); err != nil {
			t.Fatalf("push orders.sql: %v\n%s\n%s", err, out, stderr)
		}
		if got := route.names(api.TagTargetTable + "/" + builtTableIDOf(t, root)); got != "Finance" {
			t.Fatalf("tags = %q", got)
		}
	})
	t.Run("a tag change makes no draft", func(t *testing.T) {
		f, route, root := setup(t)
		mustPipelinePush(t, root)
		drafts := func() int {
			f.mu.Lock()
			defer f.mu.Unlock()
			n := 0
			for _, row := range f.tables {
				if row.ParentModelID != "" {
					n++
				}
			}
			return n
		}
		before := drafts()
		writeBuiltTags(t, root, `["Finance"]`)
		mustPipelinePush(t, root)
		if got := route.names(api.TagTargetTable + "/" + builtTableIDOf(t, root)); got != "Finance" {
			t.Fatalf("tags = %q", got)
		}
		if after := drafts(); after != before {
			t.Fatalf("a tag change opened %d draft(s)", after-before)
		}
	})
	refused := []struct {
		name, path, body, want string
		files                  map[string]string
	}{
		{"a description is refused, pointing to the header", builtTagsPath, `{"description": "Orders.", "tags": ["Finance"]}`, "-- @table", nil},
		{"a name two .sql files share is refused", builtTagsPath, `{"tags": ["Finance"]}`, "ambiguous", map[string]string{"a/orders.sql": "SELECT 1 AS n\n", "b/orders.sql": "SELECT 2 AS n\n"}},
	}
	for _, c := range refused {
		t.Run(c.name, func(t *testing.T) {
			_, route, root := setup(t)
			for path, body := range c.files {
				writeLocal(t, root, path, body)
			}
			if c.files != nil {
				if err := os.Remove(filepath.Join(root, "orders.sql")); err != nil {
					t.Fatal(err)
				}
			}
			writeLocal(t, root, c.path, c.body)
			out, stderr, err := runPipelineCLI(t, root, "pipeline", "push", "--json")
			if err == nil || !strings.Contains(out+stderr, c.want) {
				t.Fatalf("not refused with %q: %v\n%s\n%s", c.want, err, out, stderr)
			}
			if _, patches := route.counts(); patches != 0 {
				t.Fatalf("a refused file sent %d PATCH(es)", patches)
			}
		})
	}
	t.Run("a file naming a built table by its id is refused", func(t *testing.T) {
		_, route, root := setup(t)
		mustPipelinePush(t, root)
		id := builtTableIDOf(t, root)
		writeLocal(t, root, "tables/"+id+".json", `{"tags": ["Finance"]}`)
		out, stderr, err := runPipelineCLI(t, root, "pipeline", "push", "--json")
		if err == nil || !strings.Contains(out+stderr, "already builds") {
			t.Fatalf("not refused: %v\n%s\n%s", err, out, stderr)
		}
		if _, patches := route.counts(); patches != 0 {
			t.Fatalf("a refused file sent %d PATCH(es)", patches)
		}
	})
	t.Run("a rename carries the record", func(t *testing.T) {
		_, route, root := setup(t)
		writeBuiltTags(t, root, `["Finance","Sales"]`)
		mustPipelinePush(t, root)
		id := builtTableIDOf(t, root)
		renameLocal(t, root, "orders.sql", "sales.sql")
		renameLocal(t, root, builtTagsPath, "tables/sales.json")
		editFolderManifest(t, root, wfdir.PipelineKind, func(m *wfdir.Manifest) {
			m.Moved = []wfdir.MovedEntry{{From: "orders.sql", To: "sales.sql"}}
		})
		writeLocal(t, root, "tables/sales.json", `{"tags": ["Finance"]}`)
		mustPipelinePush(t, root)
		if got := route.names(api.TagTargetTable + "/" + id); got != "Finance" {
			t.Fatalf("tags = %q, want Sales removed through the re-keyed record", got)
		}
	})
	t.Run("a rename that leaves the tags file behind is refused", func(t *testing.T) {
		_, _, root := setup(t)
		writeBuiltTags(t, root, `["Finance"]`)
		mustPipelinePush(t, root)
		renameLocal(t, root, "orders.sql", "sales.sql")
		editFolderManifest(t, root, wfdir.PipelineKind, func(m *wfdir.Manifest) {
			m.Moved = []wfdir.MovedEntry{{From: "orders.sql", To: "sales.sql"}}
		})
		out, stderr, err := runPipelineCLI(t, root, "pipeline", "push")
		if err == nil || !strings.Contains(out+stderr+err.Error(), "rename tables/orders.json to tables/sales.json") {
			t.Fatalf("not refused: %v\n%s\n%s", err, out, stderr)
		}
	})
}

func mustPipelinePush(t *testing.T, root string) {
	t.Helper()
	if out, stderr, err := runPipelineCLI(t, root, "pipeline", "push", "--json"); err != nil {
		t.Fatalf("push: %v\n%s\n%s", err, out, stderr)
	}
}

func renameLocal(t *testing.T, root, from, to string) {
	t.Helper()
	if err := os.Rename(filepath.Join(root, filepath.FromSlash(from)), filepath.Join(root, filepath.FromSlash(to))); err != nil {
		t.Fatal(err)
	}
}

// TestAnArchivedTablesTagsAreLeftAlone: a table file's table archived or
// hidden by its owner is skipped as a metric is: no write, no pending change,
// and the push does not fail on it.
func TestAnArchivedTablesTagsAreLeftAlone(t *testing.T) {
	type scene struct {
		f       *fakePipelineInstance
		route   *fakeTagRoute
		root    string
		dryRun  string
		tableID func(t *testing.T) string
		list    func(t *testing.T, raw string)
	}
	scenes := map[string]func(t *testing.T) scene{
		"table file": func(t *testing.T) scene {
			fx := pipelineIdempotenceFixture(t)
			adoptFixture(t, fx)
			if code, line, _, out := applyOnce(t, fx); code != syncExitClean {
				t.Fatalf("first apply: exit %d %+v\n%s", code, line, out)
			}
			return scene{f: fx.pipeline, route: installTagRoute(&fx.pipeline.hook), root: fx.root, dryRun: fx.tree,
				tableID: func(*testing.T) string { return "table-raw" },
				list: func(t *testing.T, raw string) {
					writeSidecar(t, fx.root, "fortnox_invoices", withTags(t, `{"description": "One row per invoice line.", "columns": {"amount": "line total"}}`, raw))
				}}
		},
		"built table": func(t *testing.T) scene {
			f := newFakePipelineInstance(t)
			signInPipeline(t, f)
			root := builtTableFolder(t, f)
			return scene{f: f, route: installTagRoute(&f.hook), root: root, dryRun: filepath.Dir(root),
				tableID: func(t *testing.T) string { return builtTableIDOf(t, root) },
				list:    func(t *testing.T, raw string) { writeBuiltTags(t, root, raw) }}
		},
	}
	for name, setup := range scenes {
		t.Run(name, func(t *testing.T) {
			s := setup(t)
			s.list(t, `["Finance"]`)
			mustPipelinePush(t, s.root)
			id := s.tableID(t)
			s.f.mu.Lock()
			s.f.tables[id].Archived = true
			s.f.mu.Unlock()
			s.list(t, `["Finance","Sales"]`)
			if out, stderr, _ := runPipelineCLI(t, s.root, "pipeline", "status"); !strings.Contains(out+stderr, "not reconciled — the table is archived or hidden") {
				t.Errorf("status does not say the tags are left alone:\n%s%s", out, stderr)
			}
			stack := "dev"
			if name == "table file" {
				stack = "prod"
			}
			if out, _, _ := runPipelineCLI(t, s.dryRun, "sync", "apply", "--stack", stack, "--dry-run", "--json"); strings.Contains(out, "+Sales") {
				t.Errorf("the dry run promises a tag change on an archived table:\n%s", out)
			}
			_, before := s.route.counts()
			if out, stderr, err := runPipelineCLI(t, s.root, "pipeline", "push", "--json"); err != nil || !strings.Contains(out, `"skipped_archived"`) {
				t.Fatalf("push: %v\n%s\n%s", err, out, stderr)
			}
			if _, after := s.route.counts(); after != before {
				t.Fatalf("an archived table's tags were written: %d PATCH(es)", after-before)
			}
		})
	}
}

// TestATagsFileWaitsForATableThePushDidNotCreate: a built table's tags file
// whose table this push did not create (the create failed) says its tags
// wait, never that they were applied.
func TestATagsFileWaitsForATableThePushDidNotCreate(t *testing.T) {
	f := newFakePipelineInstance(t)
	signInPipeline(t, f)
	root := builtTableFolder(t, f)
	route := installTagRoute(&f.hook)
	writeBuiltTags(t, root, `["Finance"]`)
	f.mu.Lock()
	f.failCreate = http.StatusInternalServerError
	f.mu.Unlock()
	out, stderr, err := runPipelineCLI(t, root, "pipeline", "push", "--json")
	if err == nil {
		t.Fatalf("a failed create pushed clean:\n%s", out)
	}
	if calls, _ := route.counts(); calls != 0 {
		t.Fatalf("%d tag call(s) for a table that does not exist", calls)
	}
	var docs []map[string]any
	for _, d := range decodeJSON(t, out)["docs"].([]any) {
		docs = append(docs, d.(map[string]any))
	}
	if len(docs) != 1 {
		t.Fatalf("docs = %v\n%s", docs, stderr)
	}
	if tags, _ := docs[0]["tags"].(map[string]any); tags["outcome"] != tagOutcomeWaiting || !strings.Contains(fmt.Sprint(tags["reason"]), "orders.sql") {
		t.Fatalf("the tags file reports %v, want waiting on orders.sql", docs[0])
	}
}
