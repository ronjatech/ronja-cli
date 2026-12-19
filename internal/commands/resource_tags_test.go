package commands

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"strconv"
	"strings"
	"testing"

	"github.com/ronjatech/ronja-cli/internal/wfdir"
)

// One table of cases for every kind whose file holds a `tags` list. Each kind
// runs against its own fake instance, whose tag route is fakeTagRoute: the
// server's merge, its 20-tag stop and its refusal of a name shaped like an id.

var tagCases = []struct {
	name string
	run  func(t *testing.T, k tagKind)
}{
	{"add", func(t *testing.T, k tagKind) {
		s := k.setup(t, `["Finance","Sales"]`)
		mustTagPush(t, s)
		if got := s.route.names(s.target(t)); got != "Finance,Sales" {
			t.Fatalf("tags = %q", got)
		}
	}},
	{"remove a deleted name", func(t *testing.T, k tagKind) {
		s := k.setup(t, `["Finance","Sales"]`)
		mustTagPush(t, s)
		s.setTags(t, `["Finance"]`)
		mustTagPush(t, s)
		if got := s.route.names(s.target(t)); got != "Finance" {
			t.Fatalf("tags = %q", got)
		}
	}},
	{"keep a name the list never had", func(t *testing.T, k tagKind) {
		s := k.setup(t, `["Finance"]`)
		mustTagPush(t, s)
		s.route.tagInWebApp(s.target(t), "Ops")
		s.setTags(t, `[]`)
		mustTagPush(t, s)
		if got := s.route.names(s.target(t)); got != "Ops" {
			t.Fatalf("tags = %q", got)
		}
	}},
	{"renamed in the app", func(t *testing.T, k tagKind) {
		s := k.setup(t, `["Finance"]`)
		mustTagPush(t, s)
		s.route.rename("Finance", "Money")
		_, before := s.route.counts()
		if out := mustTagPush(t, s); !strings.Contains(out, "Money") {
			t.Errorf("the rename was not said:\n%s", out)
		}
		if _, after := s.route.counts(); after != before {
			t.Errorf("a renamed tag was re-added: %d PATCH(es)", after-before)
		}
		// Followed by id: dropping the name removes the renamed tag.
		s.setTags(t, `[]`)
		mustTagPush(t, s)
		if got := s.route.names(s.target(t)); got != "" {
			t.Fatalf("tags = %q", got)
		}
	}},
	{"no list sends no tag call", func(t *testing.T, k tagKind) {
		s := k.setup(t, "")
		mustTagPush(t, s)
		if calls, _ := s.route.counts(); calls != 0 {
			t.Fatalf("a file with no tags key made %d tag call(s)", calls)
		}
	}},
	{"an empty list adds nothing and removes nothing it never put there", func(t *testing.T, k tagKind) {
		s := k.setup(t, "")
		mustTagPush(t, s)
		s.route.tagInWebApp(s.target(t), "Ops")
		s.setTags(t, `[]`)
		mustTagPush(t, s)
		if _, patches := s.route.counts(); patches != 0 {
			t.Errorf("[] sent %d PATCH(es)", patches)
		}
		if got := s.route.names(s.target(t)); got != "Ops" {
			t.Fatalf("tags = %q", got)
		}
	}},
	{"20 tags, then room again", func(t *testing.T, k tagKind) {
		s := k.setup(t, "")
		mustTagPush(t, s)
		for i := range 19 {
			s.route.tagInWebApp(s.target(t), fmt.Sprintf("web-%02d", i))
		}
		s.setTags(t, `["Finance","Sales"]`)
		if out := s.status(t); !strings.Contains(out, "over the 20-tag limit") {
			t.Fatalf("status does not say the list is over the limit:\n%s", out)
		}
		if s.dryRun != nil {
			if out := s.dryRun(t); !strings.Contains(out, "over the 20-tag limit") {
				t.Fatalf("the dry run does not say the list is over the limit:\n%s", out)
			}
		}
		_, before := s.route.counts()
		out, stderr, err := s.push(t)
		if err == nil || !strings.Contains(out+stderr+err.Error(), "over the 20-tag limit") || !strings.Contains(out+stderr+err.Error(), s.path) {
			t.Fatalf("a list past 20 was not refused naming %s: %v\n%s\n%s", s.path, err, out, stderr)
		}
		if _, after := s.route.counts(); after != before {
			t.Fatalf("a list past 20 was sent")
		}
		s.route.untagInWebApp(s.target(t), "web-00")
		mustTagPush(t, s)
		if got := s.route.names(s.target(t)); !strings.HasPrefix(got, "Finance,Sales,") {
			t.Fatalf("tags = %q", got)
		}
	}},
	{"an id is refused by the server, naming the file", func(t *testing.T, k tagKind) {
		s := k.setup(t, `["tag-1a2b3c"]`)
		out, stderr, err := s.push(t)
		all := out + stderr + fmt.Sprint(err)
		if err == nil || !strings.Contains(all, "has the shape of a resource id") || !strings.Contains(all, s.path) {
			t.Fatalf("an id-shaped name was not refused naming %s: %v\n%s\n%s", s.path, err, out, stderr)
		}
	}},
	{"an unchanged resource with changed tags", func(t *testing.T, k tagKind) {
		s := k.setup(t, `["Finance"]`)
		mustTagPush(t, s)
		s.setTags(t, `["Finance","Sales"]`)
		mustTagPush(t, s)
		if got := s.route.names(s.target(t)); got != "Finance,Sales" {
			t.Fatalf("tags = %q", got)
		}
	}},
	{"a drift-refused push", func(t *testing.T, k tagKind) {
		s := k.setup(t, "")
		s.drift(t, `["Finance"]`)
		calls, _ := s.route.counts()
		out, stderr, err := s.push(t)
		if err == nil {
			t.Fatalf("the drift was not refused:\n%s\n%s", out, stderr)
		}
		got := s.route.names(s.target(t))
		if k.tagsPastDrift {
			if got != "Finance" {
				t.Fatalf("tags = %q, want them applied past the drift refusal", got)
			}
			return
		}
		if after, _ := s.route.counts(); after != calls || got != "" {
			t.Fatalf("a drift-refused push made %d tag call(s); tags = %q", after-calls, got)
		}
	}},
	{"a tag-only change shows in status", func(t *testing.T, k tagKind) {
		s := k.setup(t, `["Finance"]`)
		mustTagPush(t, s)
		if out := s.status(t); !strings.Contains(out, "holds every tag") && !strings.Contains(out, "clean") {
			t.Errorf("status after the push does not say the tags are in place:\n%s", out)
		}
		s.setTags(t, `["Sales"]`)
		if out := s.status(t); !strings.Contains(out, "+Sales −Finance") {
			t.Fatalf("status does not name the tag change:\n%s", out)
		}
	}},
	{"a tag-only change shows in the plan a proposal is made from", func(t *testing.T, k tagKind) {
		s := k.setup(t, `["Finance"]`)
		if s.dryRun == nil {
			t.Skip("a classic folder's dry run compares no files")
		}
		mustTagPush(t, s)
		s.setTags(t, `["Sales"]`)
		if out := s.dryRun(t); !strings.Contains(out, "tags: +Sales −Finance") {
			t.Fatalf("the dry run does not name the tag change:\n%s", out)
		}
	}},
	{"a tag removed in Ronja is drift: left off until the file drops it", func(t *testing.T, k tagKind) {
		s := k.setup(t, `["Finance"]`)
		mustTagPush(t, s)
		s.route.untagInWebApp(s.target(t), "Finance")
		if out := s.status(t); !strings.Contains(out, "Finance was removed from the") {
			t.Fatalf("status does not read the removal as drift:\n%s", out)
		}
		s.edit(t, `["Finance","Sales"]`)
		for push := 1; push <= 2; push++ {
			_, before := s.route.counts()
			out, stderr, err := s.push(t)
			all := out + stderr + fmt.Sprint(err)
			if err == nil || !strings.Contains(all, s.path) || !strings.Contains(all, "or run `ronja sync pull`") {
				t.Fatalf("push %d did not fail naming %s and both settlements: %v\n%s\n%s", push, s.path, err, out, stderr)
			}
			if got := s.route.names(s.target(t)); got != "Sales" {
				t.Fatalf("push %d: tags = %q, want the file's other change and not the removed name", push, got)
			}
			if _, after := s.route.counts(); push == 2 && after != before {
				t.Fatalf("a second push with nothing new sent %d PATCH(es)", after-before)
			}
		}
		if !s.landed(t) {
			t.Fatal("the resource's own change did not land past the tag drift")
		}
		s.setTags(t, `["Sales"]`)
		mustTagPush(t, s)
		if out := s.status(t); strings.Contains(out, "removed from the") || strings.Contains(out, "+Finance") {
			t.Fatalf("deleting the name did not settle the drift:\n%s", out)
		}
	}},
	{"a tag removed in Ronja does not refuse the plan a proposal is made from", func(t *testing.T, k tagKind) {
		s := k.setup(t, `["Finance"]`)
		if s.dryRun == nil {
			t.Skip("a classic folder's dry run compares no files")
		}
		mustTagPush(t, s)
		s.route.untagInWebApp(s.target(t), "Finance")
		out := s.dryRun(t)
		if !strings.Contains(out, "Finance removed in Ronja since the last push: left off") {
			t.Fatalf("the dry run does not name the drifted tag:\n%s", out)
		}
		if strings.Contains(out, `"action": "refuse"`) || strings.Contains(out, `"action":"refuse"`) {
			t.Fatalf("a drifted tag refused the unit:\n%s", out)
		}
	}},
	{"a refused tag write fails the push and is not recorded", func(t *testing.T, k tagKind) {
		s := k.setup(t, `["Finance"]`)
		s.route.failPatch = http.StatusForbidden
		out, stderr, err := s.push(t)
		if err == nil || !strings.Contains(out+stderr+err.Error(), "your role can't change tags") {
			t.Fatalf("a refused tag write passed: %v\n%s\n%s", err, out, stderr)
		}
		s.route.failPatch = 0
		mustTagPush(t, s)
		if got := s.route.names(s.target(t)); got != "Finance" {
			t.Fatalf("tags = %q", got)
		}
	}},
}

// TestTagListsOnEveryKind runs every case against every kind.
func TestTagListsOnEveryKind(t *testing.T) {
	for _, k := range tagKinds {
		for _, tc := range tagCases {
			t.Run(k.name+"/"+tc.name, func(t *testing.T) { tc.run(t, k) })
		}
	}
}

// TestTagsUnheldNeverReadsAFailedTagReadAsClean: a fresh clone whose live row
// holds the folder is clean only while its tags read too.
func TestTagsUnheldNeverReadsAFailedTagReadAsClean(t *testing.T) {
	clean := folderVerdict{Verdict: verdictClean, Detail: "the live workflow holds this folder"}
	if got := tagsUnheld(clean, &tagStatus{State: tagStateUnread, Reason: "HTTP 503"}); got.Verdict != verdictUnknown || !strings.Contains(got.Detail, "HTTP 503") {
		t.Errorf("unread tags: %+v", got)
	}
	if got := tagsUnheld(clean, &tagStatus{State: tagStatePending, Add: []string{"Finance"}}); got.Verdict != verdictDrifted || !strings.Contains(got.Detail, "tags: +Finance") {
		t.Errorf("pending tags: %+v", got)
	}
	if got := tagsUnheld(clean, &tagStatus{State: tagStateInPlace}); got != clean {
		t.Errorf("tags in place: %+v", got)
	}
}

// TestTagKindsCoverEveryTagTarget is the guard: a tag target the CLI can write
// (an api.TagTarget* constant) with no kind in the table above fails here, and
// so does a folder kind whose manifest takes `tags` with none.
func TestTagKindsCoverEveryTagTarget(t *testing.T) {
	file, err := parser.ParseFile(token.NewFileSet(), "../api/tag.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	covered := map[string]bool{}
	for _, k := range tagKinds {
		covered[k.target] = true
	}
	found := 0
	ast.Inspect(file, func(n ast.Node) bool {
		spec, ok := n.(*ast.ValueSpec)
		if !ok {
			return true
		}
		for i, name := range spec.Names {
			if !strings.HasPrefix(name.Name, "TagTarget") || i >= len(spec.Values) {
				continue
			}
			found++
			lit, _ := spec.Values[i].(*ast.BasicLit)
			value, _ := strconv.Unquote(lit.Value)
			if !covered[value] {
				t.Errorf("%s (%q) has no kind in tagKinds", name.Name, value)
			}
		}
		return true
	})
	if found == 0 {
		t.Fatal("no TagTarget constants found in api/tag.go")
	}
	// Every folder kind: the rows that cover its files, or why it has none.
	byKind := map[string][]string{
		wfdir.KindWorkflow:   {"workflow"},
		wfdir.KindDataApp:    {"data app"},
		wfdir.KindAutomation: {"automation"},
		wfdir.KindAgent:      {"Agent"},
		wfdir.KindPipeline:   {"metric", "table file", "built table"},
		// A module has no tag route; a database folder (internal/dbdir) is no
		// wfdir kind and holds no file of its own.
		wfdir.KindModule: nil,
	}
	names := map[string]bool{}
	for _, k := range tagKinds {
		names[k.name] = true
	}
	for _, kind := range wfdir.AllKinds() {
		rows, known := byKind[kind.Name]
		if !known {
			t.Errorf("folder kind %s is new: add its tag rows to tagKinds, or say here why it has none", kind.Name)
		}
		for _, row := range rows {
			if !names[row] {
				t.Errorf("folder kind %s has no %q row in tagKinds", kind.Name, row)
			}
		}
	}
}
