package wfdir

import (
	"encoding/json"
	"strings"
	"testing"
)

// taggedRecords is one recorded resource per folder kind whose files list
// tags: where its record is keyed, and the binding that records its row.
var taggedRecords = map[string]struct {
	kind Kind
	path string
	bind func(l *Lock, id string)
}{
	"workflow": {WorkflowKind, "", func(l *Lock, id string) { l.SetBinding("dev", Binding{WorkflowID: id}) }},
	"data app": {DataAppKind, "", func(l *Lock, id string) { l.SetBinding("dev", Binding{DataAppID: id}) }},
	"automation": {AutomationKind, "nightly.json", func(l *Lock, id string) {
		l.SetBinding("dev", Binding{Automations: map[string]string{"nightly.json": id}})
	}},
	"Agent":      {AgentKind, "triage.json", func(l *Lock, id string) { l.SetAgentSeen("dev", "triage.json", id, "") }},
	"metric":     {PipelineKind, "metrics/aov.json", func(l *Lock, id string) { l.SetMetricSeen("dev", "metrics/aov.json", id, "", "") }},
	"table file": {PipelineKind, "tables/orders.json", func(l *Lock, id string) { l.SetTableDocsSeen("dev", "tables/orders.json", id, "", "") }},
}

// TestTagsRecordPerKind: every kind's record is read back only against the row
// it was taken from, rides on the anchor Ronja keeps (the claim's, or for a
// table file the folder's), and a row rebound drops it.
func TestTagsRecordPerKind(t *testing.T) {
	finance := []AppliedTag{{ID: "tag-fin", Name: "Finance"}}
	for name, tc := range taggedRecords {
		t.Run(name, func(t *testing.T) {
			l := &Lock{}
			tc.bind(l, "row-1")
			l.SetTagsApplied("dev", tc.kind, tc.path, "row-1", finance)
			if got := l.TagsApplied("dev", tc.kind, tc.path, "row-1"); len(got) != 1 || got[0].ID != "tag-fin" {
				t.Fatalf("record = %+v", got)
			}
			if got := l.TagsApplied("dev", tc.kind, tc.path, "row-2"); got != nil {
				t.Errorf("a record taken against row-1 answered for row-2: %+v", got)
			}

			// Ronja's copy: a lock rebuilt from the anchors alone has it.
			fresh := &Lock{}
			if tc.path == "tables/orders.json" {
				if err := fresh.SetFolderAnchor("dev", l.FolderAnchor("dev")); err != nil {
					t.Fatal(err)
				}
			} else if err := fresh.SetManaged("dev", tc.kind, tc.path, "row-1", l.Anchor("dev", tc.kind, tc.path)); err != nil {
				t.Fatal(err)
			}
			if got := fresh.TagsApplied("dev", tc.kind, tc.path, "row-1"); len(got) != 1 {
				t.Errorf("the anchor did not carry the record: %+v", got)
			}

			tc.bind(l, "row-2")
			if got := l.TagsApplied("dev", tc.kind, tc.path, "row-2"); got != nil {
				t.Errorf("a rebound row inherited the record: %+v", got)
			}
		})
	}
}

// TestAStackTagRecordForAnotherRowIsIgnored: a workflow's or data app's record
// sits on the stack, which an older CLI can rebind to another row while
// carrying the record forward; the record names its row, and answers only for
// that one.
func TestAStackTagRecordForAnotherRowIsIgnored(t *testing.T) {
	for _, tc := range []struct {
		kind  Kind
		field string
	}{{WorkflowKind, "workflowID"}, {DataAppKind, "dataAppID"}} {
		var l Lock
		raw := `{"stacks": {"dev": {"` + tc.field + `": "row-2", "tagsAppliedTo": "row-1",
			"tagsApplied": [{"id": "tag-fin", "name": "Finance"}]}}}`
		if err := json.Unmarshal([]byte(raw), &l); err != nil {
			t.Fatal(err)
		}
		if got := l.TagsApplied("dev", tc.kind, "", "row-2"); got != nil {
			t.Errorf("%s: a record taken against row-1 answered for row-2: %+v", tc.kind.Name, got)
		}
		if got := l.Anchor("dev", tc.kind, "")["tagsApplied"]; got != nil {
			t.Errorf("%s: the anchor carried a record taken against row-1: %+v", tc.kind.Name, got)
		}
	}
}

// TestTagsRecordOnAFolderWithNoStack: the local baseline keeps it, a new
// baseline carries it, and naming a stack is the caller's to move.
func TestTagsRecordOnAFolderWithNoStack(t *testing.T) {
	finance := []AppliedTag{{ID: "tag-fin", Name: "Finance"}}
	for _, tc := range []struct {
		kind Kind
		path string
	}{{WorkflowKind, ""}, {DataAppKind, ""}, {PipelineKind, "metrics/aov.json"}, {PipelineKind, "tables/orders.json"}} {
		inst := &InstanceState{}
		inst.SetTagsApplied(tc.kind, tc.path, "row-1", finance)
		if got := inst.TagsApplied(tc.kind, tc.path, "row-1"); len(got) != 1 {
			t.Errorf("%s %s: record = %+v", tc.kind.Name, tc.path, got)
		}
		if got := inst.TagsApplied(tc.kind, tc.path, "row-2"); got != nil {
			t.Errorf("%s %s: answered for another row: %+v", tc.kind.Name, tc.path, got)
		}
	}
	var st State
	key := BaselineKey{Key: InstanceKey{URL: "https://x.example"}}
	first := &InstanceState{}
	first.SetTagsApplied(WorkflowKind, "", "wf-1", finance)
	st.Set(key, first)
	st.Set(key, &InstanceState{SourceID: "wf-1"})
	if got := st.For(key).TagsApplied(WorkflowKind, "", "wf-1"); len(got) != 1 {
		t.Errorf("a new baseline dropped the tag record: %+v", got)
	}
}

// TestManifestTagsOnlyWhereTheFolderIsTheResource: a workflow's and a data
// app's ronja.json list the row's tags; a module's or a pipeline's has nothing
// to tag.
func TestManifestTagsOnlyWhereTheFolderIsTheResource(t *testing.T) {
	for _, kind := range AllKinds() {
		root := t.TempDir()
		write(t, root, ManifestName, `{"kind":"`+kind.Name+`","title":"x","entrypoint":"main.py","tags":["Finance"]}`)
		m, err := LoadManifest(root, kind)
		switch kind.Name {
		case KindWorkflow, KindDataApp:
			if err != nil || m.Tags == nil || strings.Join(m.Tags, ",") != "Finance" {
				t.Errorf("%s: tags = %v, err %v", kind.Name, m, err)
			}
		default:
			if err == nil || !strings.Contains(err.Error(), `"tags"`) {
				t.Errorf("%s: a manifest with tags was not refused (err %v)", kind.Name, err)
			}
		}
	}
}

// TestAnOlderReaderKeepsTheTagRecord: a CLI from before this one knows every
// key of these entries but `tagsApplied`, and keeps it as an unknown key, so
// a colleague on an older build does not drop the record from the lock.
func TestAnOlderReaderKeepsTheTagRecord(t *testing.T) {
	const record = `[{"id":"tag-fin","name":"Finance"}]`
	for name, known := range map[string]map[string]bool{
		"stack": lockStackKeys, "table docs": lockTableDocsKeys,
		"automation": lockAutomationKeys, "agent": lockAgentKeys, "metric": lockMetricKeys,
	} {
		if !known["tagsApplied"] {
			t.Errorf("%s: this build does not own tagsApplied", name)
			continue
		}
		older := map[string]bool{}
		for key := range known {
			if key != "tagsApplied" {
				older[key] = true
			}
		}
		var u unknownKeys
		u.capture([]byte(`{"tagsApplied":`+record+`}`), older)
		out, err := u.merge([]byte(`{}`))
		if err != nil {
			t.Fatal(err)
		}
		if got := string(out); !strings.Contains(strings.ReplaceAll(got, " ", ""), `"tagsApplied":`+record) {
			t.Errorf("%s: an older reader wrote back %s", name, got)
		}
	}
}
