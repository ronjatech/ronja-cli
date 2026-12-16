package commands

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ronjatech/ronja-cli/internal/api"
)

// asyncSync makes the fake's POST /:id/sync answer as an older server does,
// before the build is claimed: the 200 comes back while the row still reads as
// it was. The first read after the sync sees that; the second sees it building
// (and the fake lands it after serving).
func asyncSync(f *fakePipelineInstance) {
	synced, prev, reads := "", "", 0
	f.beforeServe = func(r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		const prefix = "/api/v2/feature/model/"
		p := r.URL.Path
		if r.Method == http.MethodPost && strings.HasPrefix(p, prefix) && strings.HasSuffix(p, "/sync") {
			synced = strings.TrimSuffix(strings.TrimPrefix(p, prefix), "/sync")
			if row := f.tables[synced]; row != nil {
				prev = row.Status
			}
			reads = 0
			return
		}
		if synced == "" || r.Method != http.MethodGet || p != prefix+synced {
			return
		}
		row := f.tables[synced]
		if row == nil {
			return
		}
		reads++
		switch reads {
		case 1:
			row.Status = prev
		case 2:
			row.Status = api.TableStatusBuilding
			synced = ""
		}
	}
}

func cloneOrdersFolder(t *testing.T) (*fakePipelineInstance, string, string) {
	f := newFakePipelineInstance(t)
	signInPipeline(t, f)
	f.AddFeature("collection-1", "Sales pipeline", "private")
	f.AddTable(&api.Table{ID: "table-orders", Name: "orders", FeatureID: "collection-1", Code: "SELECT * FROM raw"})
	dir := t.TempDir()
	if _, stderr, err := runPipelineCLI(t, dir, "pipeline", "clone", "collection-1", "out", "--stack", "prod", "--json"); err != nil {
		t.Fatalf("clone: %v\n%s", err, stderr)
	}
	return f, dir, filepath.Join(dir, "out")
}

// openBuiltDraft is a change list's copy over the proposer's own open, built
// draft: an earlier `ronja pipeline push` wrote it, and the copy has no
// .ronja/ to record it.
func openBuiltDraft(t *testing.T) (*fakePipelineInstance, string) {
	f, dir, root := cloneOrdersFolder(t)
	writeLocal(t, root, "orders.sql", "SELECT * FROM raw WHERE shipped")
	if _, stderr, err := runPipelineCLI(t, root, "pipeline", "push", "--json"); err != nil {
		t.Fatalf("agent push: %v\n%s", err, stderr)
	}
	if err := os.RemoveAll(filepath.Join(root, ".ronja")); err != nil {
		t.Fatal(err)
	}
	return f, dir
}

// Against a server that answers a sync before it claims the build, the
// publish in the table's turn meets the draft still building. The folder line,
// which is all a change list's page and `propose wait` print, names the file
// and that refusal.
func TestSyncApplyNamesTheDraftStillBuilding(t *testing.T) {
	f, dir := openBuiltDraft(t)
	asyncSync(f)

	report, err := applyStack(t, dir, "prod", "--allow-create")
	if err == nil {
		t.Fatalf("apply published over a draft still building:\n%s", describeApply(report))
	}
	line := folderLine(t, report, "out")
	if !strings.HasPrefix(line.Detail, "1 of 1 file(s) did not land: orders.sql: built, and not published: draft ") || !strings.Contains(line.Detail, "is still building") {
		t.Fatalf("folder line = %q, want the count, then orders.sql and its publish's refusal", line.Detail)
	}
}

// With the server's contract, the push's wait sees `building` at once and
// waits out this build, so the publish lands.
func TestSyncApplyPublishesIntoAnOpenBuiltDraft(t *testing.T) {
	f, dir := openBuiltDraft(t)
	f.claimOnSync = true

	out, stderr, err := runPipelineCLI(t, dir, "sync", "apply", "--stack", "prod", "--allow-create", "--json")
	if err != nil {
		t.Fatalf("apply into an open, built draft: %v\n%s\n%s", err, out, stderr)
	}
	if got := f.CodeOf("table-orders"); got != "SELECT * FROM raw WHERE shipped" {
		t.Fatalf("live = %q", got)
	}
}

// With no draft open the push checks one out (pending), so the wait cannot
// return before the build starts, even against the older server.
func TestSyncApplyPublishesWithNoOpenDraft(t *testing.T) {
	f, dir, root := cloneOrdersFolder(t)
	writeLocal(t, root, "orders.sql", "SELECT * FROM raw WHERE shipped")
	if err := os.RemoveAll(filepath.Join(root, ".ronja")); err != nil {
		t.Fatal(err)
	}
	asyncSync(f)

	out, stderr, err := runPipelineCLI(t, dir, "sync", "apply", "--stack", "prod", "--allow-create", "--json")
	if err != nil {
		t.Fatalf("apply: %v\n%s\n%s", err, out, stderr)
	}
	if got := f.CodeOf("table-orders"); got != "SELECT * FROM raw WHERE shipped" {
		t.Fatalf("live = %q", got)
	}
}
