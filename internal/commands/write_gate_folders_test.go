package commands

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ronjatech/ronja-cli/internal/api"
)

// The write gate, where validate resolves each folder target to its Folder's
// id and feature (missing when it does not exist).

func folderTarget(path, id, feature string) api.ValidateWriteTarget {
	return api.ValidateWriteTarget{Position: api.WritePositionFolderLiteral, TargetKind: api.WriteTargetFolder,
		Path: "main.py", Line: 9, Call: "saveFile", Arg: path, TargetPath: path, TargetID: id, TargetFeatureID: feature}
}

// A Folder of the stack's own feature is inside it; another feature's needs a
// folder write source bound to it in this stack, by its path, its id or its
// feature's address.
func TestWriteGateFoldersOfFeatures(t *testing.T) {
	boundTo := func(value string) writeAuthority {
		f := gateFolder()
		f.Bind["exports"] = value
		return f.writeAuthorityOf()
	}
	plain := gateFolder().writeAuthorityOf()
	missingOwn := folderTarget("/Exports", "", "collection-dev")
	missingOwn.Missing = true
	cases := []struct {
		name    string
		auth    writeAuthority
		target  api.ValidateWriteTarget
		refused bool
	}{
		{"a Folder of the stack's own feature", plain, folderTarget("/reports/2026", "fld-reports", "collection-dev"), false},
		{"a missing Folder of the stack's own feature", plain, missingOwn, false},
		{"a Folder of another feature", plain, folderTarget("/fld-fin/out", "fld-fin", "collection-finance"), true},
		{"another feature's Folder bound by its path", boundTo("/fld-fin/out"), folderTarget("/fld-fin/out", "fld-fin", "collection-finance"), false},
		{"another feature's Folder bound by its id", boundTo("fld-fin-default"), folderTarget("/Finance:/out", "fld-fin-default", "collection-finance"), false},
		{"another feature's Folder bound by its feature's address", boundTo("Finance:/"), folderTarget("/Finance:/out", "fld-fin-default", "collection-finance"), false},
		{"another feature's Folder bound to another Folder", boundTo("fld-other"), folderTarget("/fld-fin/out", "fld-fin", "collection-finance"), true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			o, refused := judgeWorkflowTarget(c.auth, c.target)
			if refused != c.refused {
				t.Fatalf("refused = %v (%+v), want %v", refused, o, c.refused)
			}
		})
	}

	r, ok := asManagedRefusal(gateWorkflowTargets(t.Context(), gateFolder(), &api.ValidateResult{WriteTargets: []api.ValidateWriteTarget{
		folderTarget("/fld-fin/out", "fld-fin", "collection-finance"),
	}}))
	if !ok || r.Reason != syncReasonWritesOutsideTarget {
		t.Fatalf("got %v, want writes_outside_target", r)
	}
	if !strings.Contains(r.Detail, "a Folder of feature collection-finance") || strings.Contains(r.Detail, "every feature") {
		t.Fatalf("the refusal does not say whose Folder it is:\n%s", r.Detail)
	}
}

// A bound path admits a write at or below it compared as the server names
// folders, segment by segment and case-insensitively, a Folder's id exactly.
func TestWriteGateMatchesABoundFolderPathAsTheServerNamesIt(t *testing.T) {
	boundTo := func(value string) writeAuthority {
		f := gateFolder()
		f.Bind["exports"] = value
		return f.writeAuthorityOf()
	}
	cases := []struct {
		name    string
		bind    string
		target  api.ValidateWriteTarget
		refused bool
	}{
		{"a feature's address in another case", "Finance:/", folderTarget("/finance:/out", "fld-fin-default", "collection-finance"), false},
		{"a path below the bound one in another case", "Reports/2026", folderTarget("/reports/2026/x", "fld-fin-reports", "collection-finance"), false},
		{"a sibling of the bound path", "Reports/2026", folderTarget("/reports/2027", "fld-fin-reports", "collection-finance"), true},
		{"a Folder id in another case", "fld-FIN/out", folderTarget("/fld-fin/out", "fld-fin", "collection-finance"), true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			o, refused := judgeWorkflowTarget(boundTo(c.bind), c.target)
			if refused != c.refused {
				t.Fatalf("refused = %v (%+v), want %v", refused, o, c.refused)
			}
		})
	}
}

// A folder its publish would refuse is refused where a deploy is planned, in
// the server's words, unless it is a Folder missing by name, which the deploy
// creates. The gate a pull, a run or a push makes lets both through.
func TestWriteGateRefusesAFolderThePublishWouldRefuseOnlyAtPlan(t *testing.T) {
	missing := folderTarget("/Exports/daily", "", "collection-dev")
	missing.Arg, missing.Missing = "Exports/daily", true
	missing.Refusal = `there is no Folder "Exports" in feature "Sales"`
	ambiguous := folderTarget("/Sales:/out", "", "")
	ambiguous.Line, ambiguous.Refusal = 12, `"Sales:" names more than one feature you reach`
	targets := []api.ValidateWriteTarget{missing, ambiguous}
	if err := gateWorkflowTargets(t.Context(), gateFolder(), &api.ValidateResult{WriteTargets: targets}); err != nil {
		t.Fatalf("the gate of a pull, run or push refused: %v", err)
	}
	if err := refuseRefusedFolders([]api.ValidateWriteTarget{missing}); err != nil {
		t.Fatalf("a Folder missing by name was refused at plan: %v", err)
	}
	r, ok := asManagedRefusal(refuseRefusedFolders(targets))
	if !ok || r.Reason != syncReasonFolderMissing {
		t.Fatalf("got %v, want %s", r, syncReasonFolderMissing)
	}
	for _, want := range []string{"main.py:12 (tools.saveFile) saves into /Sales:/out", ambiguous.Refusal, "Nothing was written"} {
		if !strings.Contains(r.Detail, want) {
			t.Fatalf("the refusal does not say %q:\n%s", want, r.Detail)
		}
	}
	for _, not := range []string{"createFolder", "/Exports/daily"} {
		if strings.Contains(r.Detail, not) {
			t.Fatalf("the refusal says %q:\n%s", not, r.Detail)
		}
	}
}

// A live workflow whose Folder was deleted can still be pulled, run and
// pushed: none of them deploys it. The dry run a proposal makes plans the
// Folder's create. The plan's gate and every push, a pull's anchoring push
// included, name the bound workflow, so the server resolves its folders as
// its publish would; a run's names none, and none refuses a missing Folder.
func TestAMissingFolderIsPlannedOnlyByTheDeploy(t *testing.T) {
	f, dir := gatedTree(t)
	f.wf.folders = []fakeFolder{{ID: "fld-reports", Name: "Reports", FeatureID: importFeature}}
	root := filepath.Join(dir, "workflows/sales-report")
	f.wf.files["workflow-report"][0].Content += `tools.saveFile(b, "y.csv", folder="Exports")` + "\n"
	f.wf.versions["workflow-report"] = append([]api.Workflow{{ID: "wfv-web", CommittedAt: webPublishedAt()}}, f.wf.versions["workflow-report"]...)
	f.wf.runScript = []api.RunResponse{finishedRun(api.RunStatusDone, api.RunHealthDone)}
	withFastPolling(t)

	namedTheWorkflow := func(label string, want bool) {
		t.Helper()
		f.wf.mu.Lock()
		defer f.wf.mu.Unlock()
		if got := slices.ContainsFunc(f.wf.validated, func(in api.ValidateInput) bool { return in.WorkflowID != "" }); got != want {
			t.Fatalf("%s: a validate named a workflow = %v, want %v: %+v", label, got, want, f.wf.validated)
		}
		f.wf.validated = nil
	}
	f.wf.mu.Lock()
	f.wf.validated = nil
	f.wf.mu.Unlock()
	for _, args := range [][]string{{"wf", "pull", "--force"}, {"wf", "run"}, {"wf", "push"}} {
		if out, err := runCLI(t, root, args...); err != nil {
			t.Fatalf("%v of a live row saving into a missing Folder: %v\n%s", args, err, out)
		}
		namedTheWorkflow(args[1], args[1] != "run")
	}
	report, err := applyStack(t, dir, "main", "--dry-run", "--allow-create")
	if err != nil || !slices.Contains(folderUnits(report), "workflows/sales-report create Exports") {
		t.Fatalf("the dry run did not plan the Folder (%v):\n%s", err, describeApply(report))
	}
	namedTheWorkflow("the dry run", true)
}

// End to end on the imported tree: a workflow saving into
// a Folder of its own feature plans and pushes, with no Folder to create.
func TestWriteGateOwnFoldersPlanAndPush(t *testing.T) {
	f, dir := gatedTree(t)
	f.wf.folders = []fakeFolder{{ID: "fld-reports", Name: "Reports", FeatureID: importFeature}}
	root := filepath.Join(dir, "workflows/sales-report")
	main := filepath.Join(root, "main.py")
	appendLine(t, main, `tools.saveFile(b, "x.csv", folder="reports/daily")`)
	report, err := applyStack(t, dir, "main", "--dry-run")
	if err != nil {
		t.Fatalf("a save into the stack's own Folder was refused at plan: %v\n%s", err, describeApply(report))
	}
	if got := folderUnits(report); !slices.Equal(got, []string{"workflows/sales-report unchanged reports"}) {
		t.Fatalf("Folder units %q, want Reports unchanged", got)
	}
	if out, err := runCLI(t, root, "wf", "push"); err != nil {
		t.Fatalf("a save into the stack's own Folder was refused at push: %v\n%s", err, out)
	}
}

// A plan whose bound workflow is gone, on a stack with a Space and no claim to
// say so first, gets the push's word for a stale binding, not a failed lookup.
func TestAPlanOfAWorkflowThatIsGoneNamesTheStaleBinding(t *testing.T) {
	for _, mode := range spaceGateModes {
		t.Run(mode, func(t *testing.T) {
			f, dir := spacedTree(t)
			asSpaceStack(t, filepath.Join(dir, "workflows/sales-report"), mode, nil)
			f.wf.mu.Lock()
			delete(f.wf.workflows, "workflow-report")
			f.wf.mu.Unlock()
			report, _ := applyStack(t, dir, "main", "--dry-run")
			for _, line := range report.Folders {
				if line.Path != "workflows/sales-report" {
					continue
				}
				if line.Reason != syncReasonLost || !strings.Contains(line.Detail, "workflow workflow-report no longer exists") || !strings.Contains(line.Detail, "remove the binding") {
					t.Fatalf("dry run: %s / %s — %s", line.Verdict, line.Reason, line.Detail)
				}
				return
			}
			t.Fatalf("the dry run has no line for the workflow:\n%s", describeApply(report))
		})
	}
}

// A plan whose bound workflow now lives in another feature, on a stack with a
// Space and no claim to say so first, is refused moved_out naming both
// features, not reported as a failed lookup.
func TestAPlanOfAWorkflowInAnotherFeatureNamesBothFeatures(t *testing.T) {
	for _, mode := range spaceGateModes {
		t.Run(mode, func(t *testing.T) {
			f, dir := spacedTree(t)
			asSpaceStack(t, filepath.Join(dir, "workflows/sales-report"), mode, nil)
			f.wf.mu.Lock()
			f.wf.workflows["workflow-report"].FeatureID = financeFeature
			f.wf.mu.Unlock()
			report, _ := applyStack(t, dir, "main", "--dry-run")
			for _, line := range report.Folders {
				if line.Path != "workflows/sales-report" {
					continue
				}
				if line.Reason != syncReasonMovedOut || !strings.Contains(line.Detail, financeFeature) || !strings.Contains(line.Detail, importFeature) {
					t.Fatalf("dry run: %s / %s — %s", line.Verdict, line.Reason, line.Detail)
				}
				return
			}
			t.Fatalf("the dry run has no line for the workflow:\n%s", describeApply(report))
		})
	}
}

// A missing folder the deploy does not create, one that starts with a Folder
// id, is refused at plan, whatever validate's words: the gate refuses every
// missing target the apply does not plan, by one predicate.
func TestWriteGateRefusesAMissingFolderItCannotCreate(t *testing.T) {
	gone := folderTarget("/fld-gone/out", "", "collection-dev")
	gone.Missing = true
	r, ok := asManagedRefusal(refuseRefusedFolders([]api.ValidateWriteTarget{gone}))
	if !ok || r.Reason != syncReasonFolderMissing || !strings.Contains(r.Detail, "/fld-gone/out: its Folder does not exist") {
		t.Fatalf("got %v, want %s naming /fld-gone/out", r, syncReasonFolderMissing)
	}
	if got := namedFoldersOf([]api.ValidateWriteTarget{gone}); len(got) != 0 {
		t.Fatalf("the deploy plans %+v for it", got)
	}
}
