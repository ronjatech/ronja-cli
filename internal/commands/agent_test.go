package commands

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ronjatech/ronja-cli/internal/api"
	"github.com/ronjatech/ronja-cli/internal/config"
	"github.com/ronjatech/ronja-cli/internal/markers"
	"github.com/ronjatech/ronja-cli/internal/wfdir"
)

const (
	agentTriageID = "agent-triage00000000000000"
	agentOtherID  = "agent-other000000000000000"
	tableOrdersA  = "table-ordersa0000000000000"
	tableOrdersB  = "table-ordersb0000000000000"
)

func init() {
	// The ids above are shaped as the server mints them, so the prompt codec
	// and IsResourceID read them as ids.
	for _, id := range []string{agentTriageID, agentOtherID} {
		if !markers.IsResourceID(markers.KindAgent, id) {
			panic(id + " is not agent-shaped")
		}
	}
	for _, id := range []string{tableOrdersA, tableOrdersB} {
		if !markers.IsResourceID(markers.KindTable, id) {
			panic(id + " is not table-shaped")
		}
	}
}

// applyAgents runs `sync apply --stack prod` over the tree holding root.
func applyAgents(t *testing.T, root string, args ...string) (string, string, error) {
	t.Helper()
	return runAgentCLI(t, filepath.Dir(root), append([]string{"sync", "apply", "--stack", "prod"}, args...)...)
}

// dryRunAgents is `sync apply --dry-run --json`, decoded.
func dryRunAgents(t *testing.T, root string, args ...string) syncApplyReport {
	t.Helper()
	out, _, _ := applyAgents(t, root, append([]string{"--dry-run", "--json"}, args...)...)
	var report syncApplyReport
	if err := json.Unmarshal([]byte(out), &report); err != nil {
		t.Fatalf("decode the dry run: %v\n%s", err, out)
	}
	return report
}

func agentLock(t *testing.T, root string) (id, seen string) {
	t.Helper()
	lock := lockOf(t, root)
	return lock.AgentSeen("prod", "triage.json")
}

// TestAgentFolderCreatesUpdatesAndThenWritesNothing: a new file creates its
// Agent with a claim, an unchanged folder sends no write, and an edited
// prompt is one PUT carrying only the prompt.
func TestAgentFolderCreatesUpdatesAndThenWritesNothing(t *testing.T) {
	f := newFakeAgentInstance(t)
	signInAgent(t, f)
	root := agentFolder(t, f, map[string]string{
		"triage.json": `{"description": "Sorts the inbox", "concurrency": "skip"}`,
		"triage.md":   "Read the inbox and file each mail.\n",
	}, nil, nil, nil, nil)

	if _, stderr, err := applyAgents(t, root, "--allow-create"); err != nil {
		t.Fatalf("apply: %v\n%s", err, stderr)
	}
	if len(f.created) != 1 {
		t.Fatalf("created %d Agents, want 1", len(f.created))
	}
	in := f.created[0]
	if in.Name != "triage" || in.Prompt != "Read the inbox and file each mail.\n" || in.Managed == nil || in.Managed.Address != "triage.json" {
		t.Fatalf("create sent %+v", in)
	}
	id, seen := agentLock(t, root)
	if id == "" || seen == "" {
		t.Fatalf("the lock records no Agent (%q) or anchor (%q)", id, seen)
	}
	if c := f.managed.ClaimAt("collection-1", folderIDOf(t, root), "triage.json"); c == nil || c.ResourceID != id {
		t.Fatalf("no claim for triage.json: %+v", c)
	}

	f.Requests = nil
	if _, stderr, err := applyAgents(t, root); err != nil {
		t.Fatalf("second apply: %v\n%s", err, stderr)
	}
	if w := f.writes(); len(w) != 0 {
		t.Fatalf("an unchanged folder sent %v", w)
	}

	writeLocal(t, root, "triage.md", "Read the inbox, then file each mail.\n")
	if _, stderr, err := applyAgents(t, root); err != nil {
		t.Fatalf("apply the edit: %v\n%s", err, stderr)
	}
	if len(f.updates) != 1 || len(f.updates[0]) != 1 || f.updates[0]["prompt"] == nil {
		t.Fatalf("the edit sent %v, want one PUT of the prompt alone", f.updates)
	}
	if got := f.RowOf(id).Prompt; got != "Read the inbox, then file each mail.\n" {
		t.Fatalf("prompt = %q", got)
	}
}

// TestAgentDriftIsRefusedAndPullTakesItIn: a change made in Ronja is refused
// as drift naming `ronja sync pull`; the pull writes it into the folder, and
// the next apply writes nothing.
func TestAgentDriftIsRefusedAndPullTakesItIn(t *testing.T) {
	f := newFakeAgentInstance(t)
	signInAgent(t, f)
	f.AddAgent(&api.Agent{ID: agentTriageID, Name: "Triage", Prompt: "Read the inbox.\n"})
	root := agentFolder(t, f, map[string]string{
		"triage.json": `{"name": "Triage"}`,
		"triage.md":   "Read the inbox.\n",
	}, map[string]string{"triage.json": agentTriageID}, map[string]string{"triage.json": anchoredAt(baseTime)}, nil, nil)

	f.EditInRonja(agentTriageID, "Read the inbox twice.\n")
	writeLocal(t, root, "triage.md", "Read the inbox carefully.\n")
	if u := dryRunAgents(t, root).Folders[0].Units[0]; !strings.Contains(u.Detail, "check `git diff` before applying again") {
		t.Fatalf("the dry run's drift line = %q", u.Detail)
	}
	_, stderr, err := applyAgents(t, root)
	if err == nil || !strings.Contains(err.Error()+stderr, "commit your change, `ronja sync pull`, then check `git diff`") {
		t.Fatalf("drift was not refused naming the pull: %v\n%s", err, stderr)
	}
	if len(f.updates) != 0 {
		t.Fatalf("a drifted Agent was written: %v", f.updates)
	}

	if out, stderr, err := runAgentCLI(t, root, "sync", "pull", "--stack", "prod", "--force"); err != nil {
		t.Fatalf("pull: %v\n%s\n%s", err, out, stderr)
	}
	if got := string(readBytes(t, filepath.Join(root, "triage.md"))); got != "Read the inbox twice.\n" {
		t.Fatalf("triage.md = %q after the pull", got)
	}
	if _, seen := agentLock(t, root); seen != f.RowOf(agentTriageID).Stamp() {
		t.Fatalf("the pull anchored %q, want %q", seen, f.RowOf(agentTriageID).Stamp())
	}
	f.Requests = nil
	if _, stderr, err := applyAgents(t, root); err != nil {
		t.Fatalf("apply after the pull: %v\n%s", err, stderr)
	}
	if w := f.writes(); len(w) != 0 {
		t.Fatalf("the apply after a pull sent %v", w)
	}
}

// TestAgentPullWritesAClaimedAgentWhole: a claimed Agent with no files is
// written whole, its ids in alias form, and reads back unchanged.
func TestAgentPullWritesAClaimedAgentWhole(t *testing.T) {
	f := newFakeAgentInstance(t)
	signInAgent(t, f)
	f.AddAgent(&api.Agent{ID: agentTriageID, Name: "Triage", Prompt: "Count " + tableOrdersA + " daily.",
		ApprovedTools: []string{"queryRonja"}, OutputSchema: json.RawMessage(`{"properties":{"n":{"type":"number"}}}`),
		References: []api.AgentReference{{ResourceID: tableOrdersA, ResourceKind: "model"}, {ResourceID: "collection-1", ResourceKind: "feature"}}})
	root := agentFolder(t, f, map[string]string{"keep.json": `{}`, "keep.md": "x"}, nil, nil,
		map[string]wfdir.Dependency{"orders": {Kind: markers.KindTable, Write: true}}, map[string]string{"orders": tableOrdersA})
	f.managed.stage("collection-1", folderIDOf(t, root), "triage.json", "agent", agentTriageID, "")
	lock := lockOf(t, root)
	lock.SetBinding("prod", wfdir.Binding{Agents: map[string]string{"triage.json": agentTriageID}})
	if err := wfdir.SaveLock(root, lock); err != nil {
		t.Fatal(err)
	}

	if out, stderr, err := runAgentCLI(t, root, "sync", "pull", "--stack", "prod", "--force"); err != nil {
		t.Fatalf("pull: %v\n%s\n%s", err, out, stderr)
	}
	var file map[string]any
	if err := json.Unmarshal(readBytes(t, filepath.Join(root, "triage.json")), &file); err != nil {
		t.Fatal(err)
	}
	refs, _ := json.Marshal(file["references"])
	if string(refs) != `[{"kind":"table","ref":"orders"},{"kind":"feature","ref":"@feature"}]` {
		t.Fatalf("references = %s", refs)
	}
	if got := string(readBytes(t, filepath.Join(root, "triage.md"))); got != "Count {{table:orders}} daily." {
		t.Fatalf("prompt = %q", got)
	}
	f.Requests = nil
	report := dryRunAgents(t, root, "--allow-create")
	for _, folder := range report.Folders {
		for _, u := range folder.Units {
			if u.Path == "triage.json" && u.Action != string(applyActionUnchanged) {
				t.Fatalf("the pulled Agent reads as %s: %s", u.Action, u.Detail)
			}
		}
	}
}

// TestAgentMaintainerCommitsTheDraftItForks: a maintainer's PUT forks a
// draft, which the deploy commits at once.
func TestAgentMaintainerCommitsTheDraftItForks(t *testing.T) {
	f := newFakeAgentInstance(t)
	signInAgent(t, f)
	f.AddAgent(&api.Agent{ID: agentTriageID, Name: "Triage", Prompt: "Old.\n"})
	root := agentFolder(t, f, map[string]string{"triage.json": `{}`, "triage.md": "New.\n"},
		map[string]string{"triage.json": agentTriageID}, map[string]string{"triage.json": anchoredAt(baseTime)}, nil, nil)
	f.maintainer = true

	if _, stderr, err := applyAgents(t, root); err != nil {
		t.Fatalf("apply: %v\n%s", err, stderr)
	}
	if len(f.committed) != 1 || f.RowOf(agentTriageID).Prompt != "New.\n" {
		t.Fatalf("committed %v, prompt %q", f.committed, f.RowOf(agentTriageID).Prompt)
	}
	if _, seen := agentLock(t, root); seen != f.RowOf(agentTriageID).Stamp() {
		t.Fatalf("anchor %q, want the committed row's %q", seen, f.RowOf(agentTriageID).Stamp())
	}
}

// TestAgentSelfApprovalRefusalDiscardsTheDraft: a commit the policy refuses
// discards the draft and names who can take it live.
func TestAgentSelfApprovalRefusalDiscardsTheDraft(t *testing.T) {
	f := newFakeAgentInstance(t)
	signInAgent(t, f)
	f.AddAgent(&api.Agent{ID: agentTriageID, Name: "Triage", Prompt: "Old.\n"})
	root := agentFolder(t, f, map[string]string{"triage.json": `{}`, "triage.md": "New.\n"},
		map[string]string{"triage.json": agentTriageID}, map[string]string{"triage.json": anchoredAt(baseTime)}, nil, nil)
	f.maintainer, f.refuseCommit = true, true

	_, stderr, err := applyAgents(t, root)
	if err == nil || !strings.Contains(err.Error()+stderr, "an Admin, or a maintainer where your organization allows approving your own work") {
		t.Fatalf("the refusal does not name who decides: %v\n%s", err, stderr)
	}
	if len(f.discarded) != 1 || len(f.drafts) != 0 {
		t.Fatalf("discarded %v, drafts left %v", f.discarded, f.drafts)
	}
	if f.RowOf(agentTriageID).Prompt != "Old.\n" {
		t.Fatal("the live Agent changed")
	}
}

// TestAgentChangeSomeoneElseDecidesIsRefusedBeforeTheWrite: a live Agent
// that says the caller's change would not go live is refused by apply as the
// dry run refuses it, before a draft is forked.
func TestAgentChangeSomeoneElseDecidesIsRefusedBeforeTheWrite(t *testing.T) {
	f := newFakeAgentInstance(t)
	signInAgent(t, f)
	f.AddAgent(&api.Agent{ID: agentTriageID, Name: "Triage", Prompt: "Old.\n"})
	root := agentFolder(t, f, map[string]string{"triage.json": `{}`, "triage.md": "New.\n"},
		map[string]string{"triage.json": agentTriageID}, map[string]string{"triage.json": anchoredAt(baseTime)}, nil, nil)
	no := false
	f.maintainer, f.decide = true, &no

	out, _, err := applyAgents(t, root, "--json")
	if err == nil {
		t.Fatal("apply wrote a change someone else must decide")
	}
	var report syncApplyReport
	if jerr := json.Unmarshal([]byte(out), &report); jerr != nil {
		t.Fatalf("decode: %v\n%s", jerr, out)
	}
	if len(report.Folders) != 1 || report.Folders[0].Reason != syncReasonNeedsDecision ||
		!strings.Contains(report.Folders[0].Detail, "an Admin, or a maintainer where your organization allows approving your own work") {
		t.Fatalf("folder = %+v, want needs_decision in the policy's words", report.Folders)
	}
	if len(f.updates) != 0 || len(f.drafts) != 0 {
		t.Fatalf("a write was sent: updates %v, drafts %v", f.updates, f.drafts)
	}
}

// TestAgentCommitWhoseAnswerIsLostButLanded: a commit that took the draft
// live and then answered 503 is read back and recorded as written, with a
// note on the folder's line, and nothing is discarded.
func TestAgentCommitWhoseAnswerIsLostButLanded(t *testing.T) {
	f := newFakeAgentInstance(t)
	signInAgent(t, f)
	f.AddAgent(&api.Agent{ID: agentTriageID, Name: "Triage", Prompt: "Old.\n"})
	root := agentFolder(t, f, map[string]string{"triage.json": `{}`, "triage.md": "New.\n"},
		map[string]string{"triage.json": agentTriageID}, map[string]string{"triage.json": anchoredAt(baseTime)}, nil, nil)
	f.maintainer, f.commitStatus, f.commitLands = true, http.StatusServiceUnavailable, true

	out, stderr, err := applyAgents(t, root, "--json")
	if err != nil {
		t.Fatalf("apply: %v\n%s\n%s", err, out, stderr)
	}
	if len(f.discarded) != 0 || f.RowOf(agentTriageID).Prompt != "New.\n" {
		t.Fatalf("discarded %v, prompt %q", f.discarded, f.RowOf(agentTriageID).Prompt)
	}
	if _, seen := agentLock(t, root); seen != f.RowOf(agentTriageID).Stamp() {
		t.Fatalf("anchor %q, want the committed row's %q", seen, f.RowOf(agentTriageID).Stamp())
	}
	var report syncApplyReport
	if jerr := json.Unmarshal([]byte(out), &report); jerr != nil {
		t.Fatalf("decode: %v\n%s", jerr, out)
	}
	if len(report.Folders) != 1 || !strings.Contains(strings.Join(report.Folders[0].Notes, "\n"), "triage.json: taking it live did not answer") {
		t.Fatalf("the folder's line does not carry the file's note: %+v", report.Folders)
	}
}

// TestAgentCommitThat503sWithNothingLiveAndAFailedDiscard: a commit that
// answered 503 and did not land, whose draft cannot be discarded, never says
// nothing was changed: it names the open draft and stops the folder.
func TestAgentCommitThat503sWithNothingLiveAndAFailedDiscard(t *testing.T) {
	f := newFakeAgentInstance(t)
	signInAgent(t, f)
	f.AddAgent(&api.Agent{ID: agentTriageID, Name: "Triage", Prompt: "Old.\n"})
	root := agentFolder(t, f, map[string]string{"triage.json": `{}`, "triage.md": "New.\n"},
		map[string]string{"triage.json": agentTriageID}, map[string]string{"triage.json": anchoredAt(baseTime)}, nil, nil)
	f.maintainer, f.commitStatus, f.discardStatus = true, http.StatusServiceUnavailable, http.StatusInternalServerError

	_, stderr, err := applyAgents(t, root)
	if err == nil {
		t.Fatal("apply reported success for a commit that did not land")
	}
	msg := err.Error() + stderr
	if strings.Contains(msg, "Nothing was changed") || !strings.Contains(msg, "agentdraft-1") || !strings.Contains(msg, "still open") {
		t.Fatalf("the refusal does not name the open draft: %s", msg)
	}
	if f.RowOf(agentTriageID).Prompt != "Old.\n" || len(f.drafts) != 1 {
		t.Fatalf("prompt %q, drafts %v", f.RowOf(agentTriageID).Prompt, f.drafts)
	}
	if _, seen := agentLock(t, root); seen != anchoredAt(baseTime) {
		t.Fatalf("anchor %q, want the folder's last one kept", seen)
	}

	f.discardStatus = 0
	_, stderr, err = applyAgents(t, root)
	if err == nil || !strings.Contains(err.Error()+stderr, "Nothing was changed") {
		t.Fatalf("a discarded draft is not reported as nothing changed: %v\n%s", err, stderr)
	}
}

// TestAgentMemberCreateInASharedFeature: a caller who may not write the
// feature is refused a new Agent before anything is written, by the dry run
// (what propose runs) and by apply; an older server that does not say is
// refused by the create's coded 403, mapped.
func TestAgentMemberCreateInASharedFeature(t *testing.T) {
	f := newFakeAgentInstance(t)
	signInAgent(t, f)
	f.managed.readOnlyFeatures = map[string]bool{"collection-1": true}
	root := agentFolder(t, f, map[string]string{"triage.json": `{}`, "triage.md": "Hi.\n"}, nil, nil, nil, nil)

	report := dryRunAgents(t, root, "--allow-create")
	if len(report.Folders) != 1 || report.Folders[0].Reason != syncReasonCreateNeedsWrite ||
		!strings.Contains(report.Folders[0].Detail, "you may not write feature collection-1") || !strings.Contains(report.Folders[0].Detail, "ask one to run this apply") {
		t.Fatalf("the dry run did not refuse the create in its own words: %+v", report.Folders)
	}
	if _, _, err := applyAgents(t, root, "--allow-create"); err == nil {
		t.Fatal("apply created an Agent the server would refuse")
	}
	if len(f.created) != 0 || strings.Contains(strings.Join(f.writes(), " "), "POST /api/v2/agent") {
		t.Fatalf("a refused create was sent: %v", f.writes())
	}

	f.managed.noCanWrite = true
	_, stderr, err := applyAgents(t, root, "--allow-create")
	if err == nil || !strings.Contains(err.Error()+stderr, "deploys it with their own `ronja sync apply` or `ronja propose`; nothing was created; ask one of them to deploy it") {
		t.Fatalf("the coded 403 was not mapped to the server's sentence: %v\n%s", err, stderr)
	}
	if strings.Contains(err.Error()+stderr, "ask one to run this apply") {
		t.Fatalf("the server's sentence was repeated in the CLI's words: %v\n%s", err, stderr)
	}
}

// TestAgentChangeNobodyCanVouchFor: a live Agent that does not say whether
// the caller's change would go live is refused by the dry run as "cannot
// tell", one that says no as needing a decision, and apply lets the server
// decide.
func TestAgentChangeNobodyCanVouchFor(t *testing.T) {
	f := newFakeAgentInstance(t)
	signInAgent(t, f)
	f.AddAgent(&api.Agent{ID: agentTriageID, Name: "Triage", Prompt: "Old.\n"})
	root := agentFolder(t, f, map[string]string{"triage.json": `{}`, "triage.md": "New.\n"},
		map[string]string{"triage.json": agentTriageID}, map[string]string{"triage.json": anchoredAt(baseTime)}, nil, nil)

	unit := func() syncApplyUnitReport {
		report := dryRunAgents(t, root)
		for _, folder := range report.Folders {
			for _, u := range folder.Units {
				if u.Path == "triage.json" {
					return u
				}
			}
		}
		t.Fatalf("no unit for triage.json: %+v", report)
		return syncApplyUnitReport{}
	}
	if u := unit(); u.Reason != syncReasonCannotTell {
		t.Fatalf("unit = %+v, want cannot_tell", u)
	}
	no := false
	f.decide = &no
	if u := unit(); u.Reason != syncReasonNeedsDecision || !strings.Contains(u.Detail, "an Admin, or a maintainer where your organization allows approving your own work") {
		t.Fatalf("unit = %+v, want needs_decision in the policy's words", u)
	}
	f.decide = nil
	if _, stderr, err := applyAgents(t, root); err != nil {
		t.Fatalf("apply: %v\n%s", err, stderr)
	}
	if f.RowOf(agentTriageID).Prompt != "New.\n" {
		t.Fatal("apply did not write the change")
	}
}

// TestAgentCreateNameTaken: --allow-create refuses a new Agent named like a
// live one of the feature.
func TestAgentCreateNameTaken(t *testing.T) {
	f := newFakeAgentInstance(t)
	signInAgent(t, f)
	f.managed.inventory = func(string) []api.ReferenceResource {
		return []api.ReferenceResource{{Kind: api.RefKindAgent, ID: agentOtherID, Name: "Triage"}}
	}
	root := agentFolder(t, f, map[string]string{"triage.json": `{"name": "Triage"}`, "triage.md": "Hi.\n"}, nil, nil, nil, nil)
	out, stderr, err := applyAgents(t, root, "--allow-create")
	if err == nil || !strings.Contains(err.Error()+stderr+out, "already has an Agent called Triage") {
		t.Fatalf("not refused as a twin: %v\n%s", err, stderr)
	}
	if len(f.created) != 0 {
		t.Fatal("the twin was created")
	}
}

// TestAgentRunsOutsideTarget: an Agent that names another feature's Agent no
// "run": true dependency binds is refused by the write gate.
func TestAgentRunsOutsideTarget(t *testing.T) {
	f := newFakeAgentInstance(t)
	signInAgent(t, f)
	f.AddAgent(&api.Agent{ID: agentOtherID, Name: "Elsewhere", Prompt: "x", FeatureID: "collection-2"})
	root := agentFolder(t, f, map[string]string{
		"triage.json": `{"references": [{"kind": "agent", "ref": "` + agentOtherID + `"}]}`,
		"triage.md":   "Hi.\n",
	}, nil, nil, nil, nil)
	report := dryRunAgents(t, root, "--allow-create")
	if len(report.Folders) != 1 || report.Folders[0].Reason != syncReasonRunsOutsideTarget {
		t.Fatalf("not refused runs_outside_target: %+v", report.Folders)
	}
}

// TestAgentSiblingOrderAndCycle: a file naming a sibling by its path is
// created after it, with its id; two that name each other are refused.
func TestAgentSiblingOrderAndCycle(t *testing.T) {
	f := newFakeAgentInstance(t)
	signInAgent(t, f)
	root := agentFolder(t, f, map[string]string{
		"a.json": `{"references": [{"kind": "agent", "ref": "b.json"}]}`, "a.md": "A\n",
		"b.json": `{}`, "b.md": "B\n",
	}, nil, nil, nil, nil)
	if _, stderr, err := applyAgents(t, root, "--allow-create"); err != nil {
		t.Fatalf("apply: %v\n%s", err, stderr)
	}
	if len(f.created) != 2 || f.created[0].Name != "b" || len(f.created[1].References) != 1 {
		t.Fatalf("created %+v, want b first and a naming it", f.created)
	}
	if ref := f.created[1].References[0]; ref.ResourceKind != "agent" || f.rows[ref.ResourceID] == nil || f.rows[ref.ResourceID].Name != "b" {
		t.Fatalf("a names %+v", ref)
	}

	// Both exist now, so naming each other in a circle deploys.
	writeLocal(t, root, "b.json", `{"references": [{"kind": "agent", "ref": "a.json"}]}`)
	if _, stderr, err := applyAgents(t, root); err != nil {
		t.Fatalf("a circle among Agents that exist was refused: %v\n%s", err, stderr)
	}
	b := f.created[0].Name
	for _, row := range f.rows {
		if row.Name == b && (len(row.References) != 1 || f.rows[row.References[0].ResourceID].Name != "a") {
			t.Fatalf("b names %+v, want a", row.References)
		}
	}

	fresh := agentFolder(t, f, map[string]string{
		"c.json": `{"references": [{"kind": "agent", "ref": "d.json"}]}`, "c.md": "C\n",
		"d.json": `{"references": [{"kind": "agent", "ref": "c.json"}]}`, "d.md": "D\n",
	}, nil, nil, nil, nil)
	report := dryRunAgents(t, fresh, "--allow-create")
	if len(report.Folders) != 1 || report.Folders[0].Reason != syncReasonCyclicDependency ||
		!strings.Contains(report.Folders[0].Detail, "drop one of the references for the first deploy") {
		t.Fatalf("a circle among new Agents was not refused: %+v", report.Folders)
	}
}

// TestAgentNamingItselfBeforeItExists: a new Agent naming itself is refused
// while planning, by the dry run and by sync check, with the way through; once
// it exists, the same reference deploys.
func TestAgentNamingItselfBeforeItExists(t *testing.T) {
	f := newFakeAgentInstance(t)
	signInAgent(t, f)
	root := agentFolder(t, f, map[string]string{
		"a.json": `{"references": [{"kind": "agent", "ref": "a.json"}]}`, "a.md": "A\n",
	}, nil, nil, nil, nil)
	report := dryRunAgents(t, root, "--allow-create")
	if len(report.Folders) != 1 || report.Folders[0].Reason != syncReasonCyclicDependency ||
		!strings.Contains(report.Folders[0].Detail, "a.json names itself") || !strings.Contains(report.Folders[0].Detail, "drop the reference for the first deploy, then add it back") {
		t.Fatalf("a new Agent naming itself was not refused while planning: %+v", report.Folders)
	}
	out, _, _ := runAgentCLI(t, filepath.Dir(root), "sync", "check", "--stack", "prod", "--json")
	if !strings.Contains(out, syncReasonCyclicDependency) || !strings.Contains(out, "a.json names itself") {
		t.Fatalf("sync check did not refuse it:\n%s", out)
	}
	if _, _, err := applyAgents(t, root, "--allow-create"); err == nil || len(f.created) != 0 {
		t.Fatalf("apply created %+v", f.created)
	}

	writeLocal(t, root, "a.json", `{}`)
	if _, stderr, err := applyAgents(t, root, "--allow-create"); err != nil {
		t.Fatalf("apply: %v\n%s", err, stderr)
	}
	writeLocal(t, root, "a.json", `{"references": [{"kind": "agent", "ref": "a.json"}]}`)
	if _, stderr, err := applyAgents(t, root); err != nil {
		t.Fatalf("an existing Agent naming itself was refused: %v\n%s", err, stderr)
	}
	id := f.created[0].Name
	for _, row := range f.rows {
		if row.Name == id && (len(row.References) != 1 || row.References[0].ResourceID != row.ID) {
			t.Fatalf("a names %+v, want itself", row.References)
		}
	}
}

// TestAgentPromptAliasCrossesStacks: a prompt naming a table by alias deploys
// each stack's own id, and a live prompt reads back into the alias.
func TestAgentPromptAliasCrossesStacks(t *testing.T) {
	deps := map[string]wfdir.Dependency{"orders": {Kind: markers.KindTable}}
	dev := newAliasCodec(deps, map[string]string{"orders": tableOrdersA})
	prod := newAliasCodec(deps, map[string]string{"orders": tableOrdersB})

	disk := promptToDisk(dev, normalizePrompt("Sum "+tableOrdersA+" and {{"+tableOrdersB+"}}."))
	if disk != "Sum {{table:orders}} and {{"+tableOrdersB+"}}." {
		t.Fatalf("disk form = %q", disk)
	}
	wire, err := promptToWire(prod, disk)
	if err != nil || wire != "Sum {{"+tableOrdersB+"}} and {{"+tableOrdersB+"}}." {
		t.Fatalf("prod wire = %q, %v", wire, err)
	}
	live := "Sum {{ " + tableOrdersA + " }}."
	if spaced := promptToDisk(dev, live); spaced != "Sum {{ table:orders }}." {
		t.Fatalf("a spaced block's disk form = %q", spaced)
	} else if back, err := promptToWire(dev, spaced); err != nil || back != live {
		t.Fatalf("a spaced block did not round-trip: %q, %v", back, err)
	}
	if _, err := promptToWire(newAliasCodec(deps, nil), disk); err == nil || !strings.Contains(err.Error(), `alias "orders"`) {
		t.Fatalf("an unbound alias was sent: %v", err)
	}

	f := newFakeAgentInstance(t)
	signInAgent(t, f)
	// An id the stack binds is refused as a literal (literalBindTargets), so
	// the folder names it only by alias.
	root := agentFolder(t, f, map[string]string{"triage.json": `{}`, "triage.md": "Sum {{table:orders}}."}, nil, nil,
		deps, map[string]string{"orders": tableOrdersB})
	if out, stderr, err := applyAgents(t, root, "--allow-create"); err != nil {
		t.Fatalf("apply: %v\n%s\n%s", err, out, stderr)
	}
	if want := "Sum {{" + tableOrdersB + "}}."; len(f.created) != 1 || f.created[0].Prompt != want {
		t.Fatalf("created %+v, want the prompt %q", f.created, want)
	}
	f.Requests = nil
	if _, stderr, err := applyAgents(t, root); err != nil {
		t.Fatalf("second apply: %v\n%s", err, stderr)
	}
	if w := f.writes(); len(w) != 0 {
		t.Fatalf("the server's normalised prompt read as a change: %v", w)
	}
}

// TestAgentFolderOnAnOlderServer: a server whose GET /managed does not list
// "agent" records no Agent claim, so nothing is deployed.
func TestAgentFolderOnAnOlderServer(t *testing.T) {
	f := newFakeAgentInstance(t)
	signInAgent(t, f)
	f.managed.noKinds = true
	root := agentFolder(t, f, map[string]string{"triage.json": `{}`, "triage.md": "Hi.\n"}, nil, nil, nil, nil)
	out, stderr, err := applyAgents(t, root, "--allow-create")
	if err == nil || !strings.Contains(err.Error()+stderr+out, "update Ronja first") {
		t.Fatalf("an older server was not refused: %v\n%s", err, stderr)
	}
	if len(f.created) != 0 {
		t.Fatal("an Agent was created on a server that cannot record it")
	}
}

// TestAgentFolderUnderAnOlderCLI: a build whose registry lacks a folder's
// kind (an older CLI meeting an Agent folder) refuses the folder by name in
// a walk, and nothing an Agent folder records sits where such a build reads
// a row id.
func TestAgentFolderUnderAnOlderCLI(t *testing.T) {
	f := newFakeAgentInstance(t)
	signInAgent(t, f)
	f.AddAgent(&api.Agent{ID: agentTriageID, Name: "Triage", Prompt: "Hi.\n"})
	root := agentFolder(t, f, map[string]string{"triage.json": `{}`, "triage.md": "Hi.\n"},
		map[string]string{"triage.json": agentTriageID}, map[string]string{"triage.json": anchoredAt(baseTime)}, nil, nil)

	var lock map[string]map[string]map[string]json.RawMessage
	if err := json.Unmarshal(readBytes(t, wfdir.LockPath(root)), &lock); err != nil {
		t.Fatal(err)
	}
	for key := range lock["stacks"]["prod"] {
		if key != "agents" {
			t.Errorf("the lock's stack carries %q, which an older build may read as its own", key)
		}
	}

	raw := strings.Replace(string(readBytes(t, wfdir.ManifestPath(root))), `"kind": "agent"`, `"kind": "agent-from-a-newer-build"`, 1)
	if err := os.WriteFile(wfdir.ManifestPath(root), []byte(raw), 0o644); err != nil {
		t.Fatal(err)
	}
	out, _, err := runAgentCLI(t, filepath.Dir(root), "sync", "status", "--stack", "prod", "--json")
	if err == nil || !strings.Contains(out, "does not declare a kind this build understands") {
		t.Fatalf("an unknown kind was not refused by name: %v\n%s", err, out)
	}
}

// TestAddressAppliesLaterRefusesAWorkflowNamingANewAgent: a workflow waits on
// an Agent the same run creates after it, so it is refused rather than run
// with a reference that cannot resolve yet.
func TestAddressAppliesLaterRefusesAWorkflowNamingANewAgent(t *testing.T) {
	tree := t.TempDir()
	agents := filepath.Join(tree, "agents")
	planned := []plannedFolder{
		{f: &folder{}, line: syncApplyFolderReport{Kind: wfdir.KindWorkflow, Path: "workflows/report", Root: filepath.Join(tree, "workflows", "report")},
			pending: []addressPending{{Alias: "triage", Kind: markers.KindAgent, FromRoot: agents, Address: "triage.json"}}},
		{f: &folder{}, line: syncApplyFolderReport{Kind: wfdir.KindAgent, Path: "agents", Root: agents}},
	}
	groups := applySequence(planned)
	if planned[0].line.Reason != syncReasonAddressAppliesLater || planned[0].f != nil {
		t.Fatalf("the workflow was not refused: %+v", planned[0].line)
	}
	if !strings.Contains(planned[0].line.Detail, "agents/triage.json") {
		t.Errorf("the refusal does not name the Agent: %s", planned[0].line.Detail)
	}
	if len(groups.agents) != 1 || groups.agents[0] != 1 {
		t.Errorf("agents group = %v", groups.agents)
	}
	if strings.Contains(planned[0].line.Detail, "names workflows/report too") {
		t.Errorf("the refusal names a circle there is none of: %s", planned[0].line.Detail)
	}

	// The Agent runs the workflow too: neither can go first.
	planned[0].f, planned[0].line.Reason, planned[0].line.Detail = &folder{}, "", ""
	planned[1].pending = []addressPending{{Alias: "report", Kind: markers.KindWorkflow, FromRoot: planned[0].line.Root}}
	applySequence(planned)
	if !strings.Contains(planned[0].line.Detail, "agents names workflows/report too") ||
		!strings.Contains(planned[0].line.Detail, "remove one of the two references for the first deploy") {
		t.Errorf("the refusal does not give the way through a circle: %s", planned[0].line.Detail)
	}
}

// TestSyncRegistersPull: `ronja sync pull` exists, acts on one folder.
func TestSyncRegistersPull(t *testing.T) {
	cmd, _, err := newSyncCmd().Find([]string{"pull"})
	if err != nil || cmd.Name() != "pull" {
		t.Fatalf("sync has no pull: %v", err)
	}
	if !strings.Contains(cmd.Long, "ONE repository folder") {
		t.Errorf("sync pull's help does not say it acts on a single folder:\n%s", cmd.Long)
	}
}

// TestAgentKindNamesNoVerbItLacks: an Agent folder's Kind.Command is `ronja
// sync`, right for pull and status and wrong for every per-kind verb. Each
// message an Agent folder can reach that names a command names one that
// exists, and none leaves the command out.
func TestAgentKindNamesNoVerbItLacks(t *testing.T) {
	root := t.TempDir()
	f := &folder{Root: root, Kind: wfdir.AgentKind, Stack: "prod", Resolved: &config.Resolved{},
		Manifest: &wfdir.Manifest{Kind: wfdir.KindAgent, Stacks: map[string]wfdir.Stack{"prod": {Unmanaged: true}}},
		Lock:     &wfdir.Lock{}, State: &wfdir.State{}}
	var texts []string
	say := func(err error) {
		if err != nil {
			texts = append(texts, err.Error())
		}
	}
	_, detail := wouldCreateRefusal(f, []string{"triage.json"})
	texts = append(texts, detail, reboundWayPast(f), agentDecideDetail, agentCreateNeedsWriteDetail(f, ""))
	say(refuseUnpullable(f))
	say(agentFolderNeedsID(f))
	say(refuseUncommitted(f))
	id, err := wfdir.NewFolderID()
	if err != nil {
		t.Fatal(err)
	}
	f.Manifest.ID = id
	say(refuseUnpullable(f))
	say(agentFolderNeedsID(f))
	texts = append(texts, f.pullHint(""))
	t.Chdir(t.TempDir())
	_, err = folderRootHere(wfdir.AgentKind)
	say(err)

	for _, text := range texts {
		for _, verb := range []string{"push", "clone", "init", "publish", "discard"} {
			if strings.Contains(text, "ronja sync "+verb) {
				t.Errorf("an Agent folder is told to run `ronja sync %s`, which does not exist: %s", verb, text)
			}
		}
		if strings.Contains(text, "``") {
			t.Errorf("an empty command span: %s", text)
		}
	}
	if len(texts) < 9 {
		t.Fatalf("only %d messages were walked", len(texts))
	}
}

// TestAgentFolderWithoutAnIDIsAdoptedThenDeploys: an Agent folder deploys only
// once adopted; the refusal names `ronja sync adopt`, which mints the id.
func TestAgentFolderWithoutAnIDIsAdoptedThenDeploys(t *testing.T) {
	f := newFakeAgentInstance(t)
	signInAgent(t, f)
	root := agentFolder(t, f, map[string]string{"triage.json": `{}`, "triage.md": "Hi.\n"}, nil, nil, nil, nil)
	m := loadAnyManifest(t, root)
	m.RemoveFolderID()
	if err := wfdir.SaveManifest(root, m); err != nil {
		t.Fatal(err)
	}
	out, stderr, err := applyAgents(t, root, "--allow-create")
	if err == nil || !strings.Contains(out+stderr+err.Error(), "ronja sync adopt") {
		t.Fatalf("an unadopted Agent folder was not refused naming adopt: %v\n%s\n%s", err, out, stderr)
	}
	if out, err := runCLI(t, filepath.Dir(root), "sync", "adopt", "--stack", "prod"); err != nil {
		t.Fatalf("adopt: %v\n%s", err, out)
	}
	if _, stderr, err := applyAgents(t, root, "--allow-create"); err != nil {
		t.Fatalf("apply after adopt: %v\n%s", err, stderr)
	}
	if len(f.created) != 1 {
		t.Fatalf("created %d", len(f.created))
	}
}

// TestAgentFolderOnAStackRonjaKeepsNoRecordOf: an Agent folder whose stack is
// marked unmanaged, or names no feature, is refused under its own reason by
// apply, the dry run, propose and `sync status`, and creates nothing.
func TestAgentFolderOnAStackRonjaKeepsNoRecordOf(t *testing.T) {
	for _, tc := range []struct {
		name   string
		stack  func(*wfdir.Stack)
		reason string
		says   string
	}{
		{"unmanaged", func(s *wfdir.Stack) { s.Unmanaged = true }, syncReasonNotAdopted, "ronja sync adopt --stack prod"},
		{"no feature", func(s *wfdir.Stack) { s.FeatureID = "" }, syncReasonNoFeature, "featureID"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeAgentInstance(t)
			signInAgent(t, f)
			root := agentFolder(t, f, map[string]string{"triage.json": `{}`, "triage.md": "Hi.\n"}, nil, nil, nil, nil)
			m := loadAnyManifest(t, root)
			stack := m.Stacks["prod"]
			tc.stack(&stack)
			m.Stacks["prod"] = stack
			if err := wfdir.SaveManifest(root, m); err != nil {
				t.Fatal(err)
			}

			out, stderr, err := applyAgents(t, root, "--allow-create")
			if err == nil || !strings.Contains(out+stderr+err.Error(), tc.says) {
				t.Fatalf("apply was not refused naming %q: %v\n%s\n%s", tc.says, err, out, stderr)
			}
			report := dryRunAgents(t, root, "--allow-create")
			if len(report.Folders) != 1 || report.Folders[0].Reason != tc.reason {
				t.Fatalf("the dry run did not refuse %s: %+v", tc.reason, report.Folders)
			}
			if out, err := runPropose_(t, filepath.Dir(root), "--stack", "prod"); err == nil {
				t.Fatalf("propose was not refused:\n%s", out)
			}
			out, _, _ = runAgentCLI(t, filepath.Dir(root), "sync", "status", "--stack", "prod", "--json")
			var status syncStatusReport
			if err := json.Unmarshal([]byte(out), &status); err != nil {
				t.Fatalf("decode the status: %v\n%s", err, out)
			}
			if len(status.Folders) != 1 || status.Folders[0].Reason != tc.reason || status.Folders[0].Verdict != verdictUnknown {
				t.Fatalf("sync status = %+v, want unknown %s", status.Folders, tc.reason)
			}
			if len(f.created) != 0 || strings.Contains(strings.Join(f.writes(), " "), "POST /api/v2/agent") {
				t.Fatalf("an Agent was created with no claim: %v", f.writes())
			}
		})
	}
}

// TestAgentGateSeesPastASiblingReference: a file naming a sibling the run
// creates first is still gated on every other reference before anything is
// written, by the dry run, propose and apply; the sibling alone deploys.
func TestAgentGateSeesPastASiblingReference(t *testing.T) {
	f := newFakeAgentInstance(t)
	signInAgent(t, f)
	root := agentFolder(t, f, map[string]string{
		"a.json": `{"references": [{"kind": "agent", "ref": "b.json"}, {"kind": "table", "ref": "` + tableOrdersA + `"}]}`, "a.md": "A\n",
		"b.json": `{}`, "b.md": "B\n",
	}, nil, nil, nil, nil)

	report := dryRunAgents(t, root, "--allow-create")
	if len(report.Folders) != 1 || report.Folders[0].Reason != syncReasonWritesOutsideTarget {
		t.Fatalf("the dry run did not refuse writes_outside_target: %+v", report.Folders)
	}
	if out, err := runPropose_(t, filepath.Dir(root), "--stack", "prod"); err == nil || !strings.Contains(err.Error(), syncReasonWritesOutsideTarget) {
		t.Fatalf("propose was not refused writes_outside_target: %v\n%s", err, out)
	}
	out, stderr, err := applyAgents(t, root, "--allow-create")
	if err == nil || !strings.Contains(out+stderr+err.Error(), "a.json → references[1] writes the table "+tableOrdersA) {
		t.Fatalf("apply did not refuse the table at its position: %v\n%s\n%s", err, out, stderr)
	}
	if len(f.created) != 0 {
		t.Fatalf("created %d Agents before the gate refused", len(f.created))
	}

	writeLocal(t, root, "a.json", `{"references": [{"kind": "agent", "ref": "b.json"}]}`)
	if _, stderr, err := applyAgents(t, root, "--allow-create"); err != nil {
		t.Fatalf("a sibling reference alone was refused: %v\n%s", err, stderr)
	}
	if len(f.created) != 2 {
		t.Fatalf("created %d Agents, want 2", len(f.created))
	}
}

// TestAgentPathReferenceToAManagedRowElsewhere: a workflow another folder of
// the repository manages, named by its path, is a row this repository manages
// in the stack, so the gate admits it whatever feature that folder's stack
// names.
func TestAgentPathReferenceToAManagedRowElsewhere(t *testing.T) {
	const workflowPeer = "workflow-peer"
	f := newFakeAgentInstance(t)
	signInAgent(t, f)
	f.workflows = map[string]string{workflowPeer: "collection-2"}
	root := agentFolder(t, f, map[string]string{
		"triage.json": `{"references": [{"kind": "workflow", "ref": "../wf"}]}`, "triage.md": "Hi.\n",
	}, nil, nil, nil, nil)
	tree := filepath.Dir(root)
	if err := os.Mkdir(filepath.Join(tree, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	wfID, err := wfdir.NewFolderID()
	if err != nil {
		t.Fatal(err)
	}
	wf := &wfdir.Manifest{ID: wfID, Kind: wfdir.KindWorkflow, Title: "Peer",
		Stacks: map[string]wfdir.Stack{"prod": {URL: f.URL(), TenantID: testTenantID, FeatureID: "collection-2"}}}
	if err := wfdir.SaveFolder(filepath.Join(tree, "wf"), wf, &wfdir.Lock{}); err != nil {
		t.Fatal(err)
	}
	f.managed.stage("collection-2", wfID, "", "workflow", workflowPeer, "")

	out, stderr, err := runAgentCLI(t, root, "sync", "apply", "--stack", "prod", "--allow-create")
	if err != nil {
		t.Fatalf("a path reference to a managed workflow was refused: %v\n%s\n%s", err, out, stderr)
	}
	if !strings.Contains(out+stderr, "it is named by its path in this repository") {
		t.Errorf("the row outside the stack's feature was not noted by its path:\n%s\n%s", out, stderr)
	}
	if len(f.created) != 1 || len(f.created[0].References) != 1 || f.created[0].References[0].ResourceID != workflowPeer {
		t.Fatalf("created %+v, want the Agent naming %s", f.created, workflowPeer)
	}
}

// TestAgentScalarsAreTrimmedAndChecked: a scalar with surrounding spaces is
// deployed as the server stores it, so the next apply writes nothing, and a
// modelTier or effort the server would refuse is refused before any write.
func TestAgentScalarsAreTrimmedAndChecked(t *testing.T) {
	for _, settings := range []string{
		`{"effort": " med "}`,
		`{"modelTier": " standard "}`,
		`{"description": " Sorts the inbox ", "icon": " inbox "}`,
	} {
		t.Run(settings, func(t *testing.T) {
			f := newFakeAgentInstance(t)
			signInAgent(t, f)
			root := agentFolder(t, f, map[string]string{"triage.json": settings, "triage.md": "Hi.\n"}, nil, nil, nil, nil)
			if _, stderr, err := applyAgents(t, root, "--allow-create"); err != nil {
				t.Fatalf("apply: %v\n%s", err, stderr)
			}
			f.Requests = nil
			if _, stderr, err := applyAgents(t, root); err != nil {
				t.Fatalf("second apply: %v\n%s", err, stderr)
			}
			if w := f.writes(); len(w) != 0 {
				t.Fatalf("the second apply sent %v", w)
			}
		})
	}

	for settings, want := range map[string]string{
		`{"effort": "max"}`:      `"effort" is "max" — it is one of "off", "med" or "high"`,
		`{"modelTier": "large"}`: `"modelTier" is "large" — it is one of "fast", "standard" or "mega"`,
	} {
		f := newFakeAgentInstance(t)
		signInAgent(t, f)
		root := agentFolder(t, f, map[string]string{"triage.json": settings, "triage.md": "Hi.\n"}, nil, nil, nil, nil)
		out, stderr, err := applyAgents(t, root, "--allow-create")
		if err == nil || !strings.Contains(out+stderr+err.Error(), want) {
			t.Fatalf("%s was not refused at parse: %v\n%s\n%s", settings, err, out, stderr)
		}
		if len(f.created) != 0 {
			t.Fatalf("%s was created", settings)
		}
	}
}

// TestAgentFileNamingARowTwiceIsRefused: two references that resolve to one
// row, here by alias and by id, are refused naming both positions before the
// create is sent.
func TestAgentFileNamingARowTwiceIsRefused(t *testing.T) {
	f := newFakeAgentInstance(t)
	signInAgent(t, f)
	root := agentFolder(t, f, map[string]string{
		"triage.json": `{"references": [{"kind": "feature", "ref": "@feature"}, {"kind": "feature", "ref": "collection-1"}]}`,
		"triage.md":   "Hi.\n",
	}, nil, nil, nil, nil)
	out, stderr, err := applyAgents(t, root, "--allow-create")
	want := `references[1] (feature "collection-1"): names the feature collection-1, as references[0] (feature "@feature") does`
	if err == nil || !strings.Contains(out+stderr+err.Error(), want) {
		t.Fatalf("a row named twice was not refused naming both: %v\n%s\n%s", err, out, stderr)
	}
	if len(f.created) != 0 {
		t.Fatal("an Agent naming a row twice was created")
	}
}

// TestAgentFolderReadSaysNothingOfItsPromptsAndRefusesMetrics: a paired
// prompt is not reported as skipped, and a settings file under metrics/, the
// address a metric takes, is refused before any request.
func TestAgentFolderReadSaysNothingOfItsPromptsAndRefusesMetrics(t *testing.T) {
	f := newFakeAgentInstance(t)
	signInAgent(t, f)
	root := agentFolder(t, f, map[string]string{"triage.json": `{}`, "triage.md": "Hi.\n", "README.md": "Agents.\n"}, nil, nil, nil, nil)
	out, stderr, err := applyAgents(t, root, "--allow-create")
	if err != nil {
		t.Fatalf("apply: %v\n%s", err, stderr)
	}
	if strings.Contains(out+stderr, "skipping") {
		t.Fatalf("a paired prompt was reported as skipped:\n%s\n%s", out, stderr)
	}

	writeLocal(t, root, "metrics/revenue.json", `{}`)
	writeLocal(t, root, "metrics/revenue.md", "Count.\n")
	f.Requests = nil
	report := dryRunAgents(t, root, "--allow-create")
	if len(report.Folders) != 1 || report.Folders[0].Verdict == verdictApplied || !strings.Contains(report.Folders[0].Detail, "metrics/revenue.json: an Agent folder holds no settings file under metrics/") {
		t.Fatalf("the dry run did not refuse metrics/: %+v", report.Folders)
	}
	if _, _, err := applyAgents(t, root, "--allow-create"); err == nil {
		t.Fatal("apply deployed a file under metrics/")
	}
	if len(f.created) != 1 {
		t.Fatalf("created %d Agents, want only triage", len(f.created))
	}
}

// TestAgentReferenceNoRunResolvesIsRefusedAtPlan: a file with a reference no
// run of the stack resolves is refused by the dry run and propose in the
// resolver's own words, on a create and on an update, before any write.
func TestAgentReferenceNoRunResolvesIsRefusedAtPlan(t *testing.T) {
	const unknownAlias = `alias "orders" has no bind in stack "prod"`
	for _, tc := range []struct {
		name     string
		settings string
		live     bool
		says     string
	}{
		{"unknown alias on a create", `{"references": [{"kind": "table", "ref": "orders"}]}`, false, unknownAlias},
		{"unknown alias on an update", `{"references": [{"kind": "table", "ref": "orders"}]}`, true, unknownAlias},
		{"a row named twice on a create", `{"references": [{"kind": "feature", "ref": "@feature"}, {"kind": "feature", "ref": "collection-1"}]}`, false,
			`names the feature collection-1, as references[0] (feature "@feature") does`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeAgentInstance(t)
			signInAgent(t, f)
			yes := true
			f.decide = &yes
			var bound, seen map[string]string
			if tc.live {
				f.AddAgent(&api.Agent{ID: agentTriageID, Name: "Triage", Prompt: "Hi.\n"})
				bound, seen = map[string]string{"triage.json": agentTriageID}, map[string]string{"triage.json": anchoredAt(baseTime)}
			}
			root := agentFolder(t, f, map[string]string{"triage.json": tc.settings, "triage.md": "Hi.\n"}, bound, seen, nil, nil)

			report := dryRunAgents(t, root, "--allow-create")
			if len(report.Folders) != 1 || report.Folders[0].Verdict != verdictRefused || len(report.Folders[0].Units) != 1 {
				t.Fatalf("the dry run did not refuse the folder: %+v", report.Folders)
			}
			if u := report.Folders[0].Units[0]; u.Action != string(applyActionRefuse) || u.Reason != syncReasonNotDeployed || !strings.Contains(u.Detail, tc.says) {
				t.Fatalf("unit = %+v, want refused saying %q", u, tc.says)
			}
			out, err := runPropose_(t, filepath.Dir(root), "--stack", "prod")
			if err == nil || !strings.Contains(out+err.Error(), tc.says) {
				t.Fatalf("propose was not refused saying %q: %v\n%s", tc.says, err, out)
			}
			if w := f.writes(); len(w) != 0 {
				t.Fatalf("the plan sent %v", w)
			}
		})
	}
}

// TestAgentSiblingReferenceStillPlans: a reference to a sibling the run
// creates first is deferred, not refused: the new file plans as a create, and
// a live Agent gaining it plans as an update that differs in its references.
func TestAgentSiblingReferenceStillPlans(t *testing.T) {
	f := newFakeAgentInstance(t)
	signInAgent(t, f)
	yes := true
	f.decide = &yes
	f.AddAgent(&api.Agent{ID: agentTriageID, Name: "Triage", Prompt: "Hi.\n"})
	root := agentFolder(t, f, map[string]string{
		"triage.json": `{"references": [{"kind": "agent", "ref": "b.json"}]}`, "triage.md": "Hi.\n",
		"a.json": `{"references": [{"kind": "agent", "ref": "b.json"}]}`, "a.md": "A\n",
		"b.json": `{}`, "b.md": "B\n",
	}, map[string]string{"triage.json": agentTriageID}, map[string]string{"triage.json": anchoredAt(baseTime)}, nil, nil)

	report := dryRunAgents(t, root, "--allow-create")
	if len(report.Folders) != 1 || report.Folders[0].Verdict != verdictApplied {
		t.Fatalf("the dry run refused a sibling reference: %+v", report.Folders)
	}
	units := map[string]syncApplyUnitReport{}
	for _, u := range report.Folders[0].Units {
		units[u.Path] = u
	}
	if u := units["a.json"]; u.Action != string(applyActionCreate) {
		t.Fatalf("a.json = %+v, want a create", u)
	}
	if u := units["triage.json"]; u.Action != string(applyActionUpdate) || !strings.Contains(u.Detail, "differs from this file in references") {
		t.Fatalf("triage.json = %+v, want an update differing in references", u)
	}
	if w := f.writes(); len(w) != 0 {
		t.Fatalf("the dry run sent %v", w)
	}
}

// TestAgentReferenceToAnotherFoldersNewRow: a path reference to an Agent
// another folder of the run creates first is deferred, and the rest of the
// file is still resolved: an unknown alias beside it is refused.
func TestAgentReferenceToAnotherFoldersNewRow(t *testing.T) {
	f := newFakeAgentInstance(t)
	signInAgent(t, f)
	root := agentFolder(t, f, map[string]string{"triage.json": `{}`, "triage.md": "Hi.\n"}, nil, nil, nil, nil)
	tree := filepath.Dir(root)
	if err := os.Mkdir(filepath.Join(tree, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	otherID, err := wfdir.NewFolderID()
	if err != nil {
		t.Fatal(err)
	}
	other := &wfdir.Manifest{ID: otherID, Kind: wfdir.KindAgent, Title: "Other",
		Stacks: map[string]wfdir.Stack{"prod": {URL: f.URL(), TenantID: testTenantID, FeatureID: "collection-1"}}}
	otherRoot := filepath.Join(tree, "other")
	if err := wfdir.SaveFolder(otherRoot, other, &wfdir.Lock{}); err != nil {
		t.Fatal(err)
	}
	writeLocal(t, otherRoot, "x.md", "X\n")

	plan := func(settings string) syncApplyFolderReport {
		t.Helper()
		writeLocal(t, otherRoot, "x.json", settings)
		for _, folder := range dryRunAgents(t, root, "--allow-create").Folders {
			if folder.Path == "other" {
				return folder
			}
		}
		t.Fatal("no line for the other folder")
		return syncApplyFolderReport{}
	}
	if line := plan(`{"references": [{"kind": "agent", "ref": "../agents/triage.json"}]}`); line.Verdict != verdictApplied {
		t.Fatalf("a reference to a row the run creates first was refused: %+v", line)
	}
	line := plan(`{"references": [{"kind": "agent", "ref": "../agents/triage.json"}, {"kind": "table", "ref": "orders"}]}`)
	if line.Verdict != verdictRefused || !strings.Contains(line.Detail, `references[1] (table "orders"): alias "orders" has no bind`) ||
		strings.Contains(line.Detail, "references[0]") {
		t.Fatalf("the other folder = %+v, want refused for the alias alone", line)
	}
	if w := f.writes(); len(w) != 0 {
		t.Fatalf("the dry run sent %v", w)
	}
}

// TestProposePacksAnAgentFoldersPrompts: the copy a change list deploys holds
// each Agent's prompt beside its settings file, and not the folder's README.
func TestProposePacksAnAgentFoldersPrompts(t *testing.T) {
	f := newFakeAgentInstance(t)
	root := agentFolder(t, f, map[string]string{
		"triage.json": `{}`, "triage.md": "Hi.\n",
		"sub/route.json": `{}`, "sub/route.md": "Route.\n",
		"README.md": "how these Agents work\n",
	}, nil, nil, nil, nil)
	tree := filepath.Dir(root)
	found, err := discoverFolders(tree)
	if err != nil {
		t.Fatal(err)
	}
	archive, _, err := packProposal(tree, found, nil)
	if err != nil {
		t.Fatal(err)
	}
	files := archiveFiles(t, archive)
	for _, want := range []string{"agents/triage.json", "agents/triage.md", "agents/sub/route.json", "agents/sub/route.md"} {
		if _, ok := files[want]; !ok {
			t.Errorf("the copy lacks %s", want)
		}
	}
	if _, ok := files["agents/README.md"]; ok {
		t.Error("the copy carries the folder's README, which no deploy reads")
	}
}

// TestAgentAdoptUnitIsComparedAndDecided: a checkout whose lock records no
// Agent, where the server's claim names one (every checkout a change list
// deployed from, since the deploy ran on a copy), plans the unit as adopt.
// The dry run still compares it, so a file live holds plans unchanged, and
// still refuses a change the caller cannot take live.
func TestAgentAdoptUnitIsComparedAndDecided(t *testing.T) {
	f := newFakeAgentInstance(t)
	signInAgent(t, f)
	f.AddAgent(&api.Agent{ID: agentTriageID, Name: "triage", Prompt: "Old.\n", UpdatedAt: baseTime})
	root := agentFolder(t, f, map[string]string{"triage.json": `{}`, "triage.md": "Old.\n"}, nil, nil, nil, nil)
	c := f.managed.stage("collection-1", folderIDOf(t, root), "triage.json", "agent", agentTriageID, "")
	c.Applied = map[string]any{"updatedAt": anchoredAt(baseTime)}

	unit := func() syncApplyUnitReport {
		t.Helper()
		for _, folder := range dryRunAgents(t, root).Folders {
			for _, u := range folder.Units {
				if u.Path == "triage.json" {
					return u
				}
			}
		}
		t.Fatal("no unit for triage.json")
		return syncApplyUnitReport{}
	}
	if u := unit(); u.Action != string(applyActionUnchanged) {
		t.Fatalf("a file live holds planned %+v, want unchanged", u)
	}
	writeLocal(t, root, "triage.md", "New.\n")
	no := false
	f.decide = &no
	if u := unit(); u.Reason != syncReasonNeedsDecision {
		t.Fatalf("a change the caller cannot take live planned %+v, want needs_decision", u)
	}
}

// TestAgentFolderListIsCarried: a settings file's allowedFolders is sent on
// create, reads back unchanged by name, is sent whole when it changes, and a
// pull writes it by name.
func TestAgentFolderListIsCarried(t *testing.T) {
	f := newFakeAgentInstance(t)
	signInAgent(t, f)
	f.folders = map[string]string{"Inbox": "fld-inbox", "Reports": "fld-reports"}
	root := agentFolder(t, f, map[string]string{
		"triage.json": `{"allowedFolders": [{"folder": "Inbox", "role": "read"}]}`, "triage.md": "Hi.\n",
	}, nil, nil, nil, nil)
	if _, stderr, err := applyAgents(t, root, "--allow-create"); err != nil {
		t.Fatalf("apply: %v\n%s", err, stderr)
	}
	if len(f.created) != 1 || len(f.created[0].AllowedFolders) != 1 || f.created[0].AllowedFolders[0].Folder != "Inbox" {
		t.Fatalf("created %+v", f.created)
	}
	if u := dryRunAgents(t, root).Folders[0].Units; len(u) != 1 || u[0].Action != string(applyActionUnchanged) {
		t.Fatalf("units after the create = %+v, want unchanged", u)
	}

	writeLocal(t, root, "triage.json", `{"allowedFolders": [{"folder": "Inbox", "role": "read"}, {"folder": "Reports", "role": "add"}]}`)
	if _, stderr, err := applyAgents(t, root); err != nil {
		t.Fatalf("apply: %v\n%s", err, stderr)
	}
	last := f.updates[len(f.updates)-1]
	if _, ok := last["allowedFolders"]; !ok || len(last) != 1 {
		t.Fatalf("the update sent %v, want the Folder list alone", last)
	}

	writeLocal(t, root, "triage.json", `{"allowedFolders": [{"folder": "Inbox", "role": "bogus"}]}`)
	if out, stderr, err := applyAgents(t, root); err == nil || !strings.Contains(out+stderr, "allowedFolders[0].role") {
		t.Fatalf("a bad role was not refused at parse: %v\n%s%s", err, out, stderr)
	}
	writeLocal(t, root, "triage.json", `{"allowedFolders": []}`)
	if _, stderr, err := runAgentCLI(t, root, "sync", "pull", "--stack", "prod", "--force"); err != nil {
		t.Fatalf("pull: %v\n%s", err, stderr)
	}
	if got := readFile(t, filepath.Join(root, "triage.json")); !strings.Contains(got, `"folder": "Reports"`) || strings.Contains(got, "fld-") {
		t.Fatalf("a pull did not write the live list by name:\n%s", got)
	}
	writeLocal(t, root, "triage.json", `{}`)
	if _, stderr, err := runAgentCLI(t, root, "sync", "pull", "--stack", "prod", "--force"); err != nil {
		t.Fatalf("pull: %v\n%s", err, stderr)
	}
	if got := readFile(t, filepath.Join(root, "triage.json")); strings.Contains(got, "allowedFolders") {
		t.Fatalf("a pull wrote a key the file does not manage:\n%s", got)
	}
}

// TestAgentStatusOnAReferenceToANewSibling: a deployed Agent naming a sibling
// with no Agent yet is a change the deploy makes after creating the sibling,
// not a file it refuses.
func TestAgentStatusOnAReferenceToANewSibling(t *testing.T) {
	f := newFakeAgentInstance(t)
	signInAgent(t, f)
	f.AddAgent(&api.Agent{ID: agentTriageID, Name: "Triage", Prompt: "Hi.\n", UpdatedAt: baseTime})
	root := agentFolder(t, f, map[string]string{
		"triage.json": `{"references": [{"kind": "agent", "ref": "helper.json"}]}`, "triage.md": "Hi.\n",
		"helper.json": `{}`, "helper.md": "Help.\n",
	}, map[string]string{"triage.json": agentTriageID}, map[string]string{"triage.json": anchoredAt(baseTime)}, nil, nil)
	out, _, _ := runAgentCLI(t, filepath.Dir(root), "sync", "status", "--stack", "prod", "--json")
	if !strings.Contains(out, "creates that one first and then updates it") || strings.Contains(out, "refuses it") {
		t.Fatalf("status on a reference to a new sibling:\n%s", out)
	}
}
