package commands

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ronjatech/ronja-cli/internal/api"
	"github.com/ronjatech/ronja-cli/internal/markers"
	"github.com/ronjatech/ronja-cli/internal/wfdir"
)

// validatedBodies are the validate requests the fake has recorded, as their
// wire bytes, and forgets them.
func validatedBodies(t *testing.T, f *fakeInstance) []string {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, in := range f.validated {
		b, err := json.Marshal(in)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, string(b))
	}
	f.validated = nil
	return out
}

// The dry run asks validate what the deploy's push asks it, byte for byte, so
// the two cannot read one folder differently. The apply's requests are those
// before its first write: the publish after it gates the stored draft, a
// request of its own (gateWorkflowRow). A folder that names no runtime is
// checked against the row's, or on a create the instance's default.
func TestDryRunAndApplySendOneValidateRequest(t *testing.T) {
	for name, c := range map[string]struct {
		unpinned bool
		runtime  string
	}{
		"pinned":                       {false, `"runtimeVersion":1`},
		"unpinned, on a runtime-3 row": {true, `"runtimeVersion":3`},
	} {
		t.Run(name, func(t *testing.T) {
			fx := workflowIdempotenceFixture(t)
			adoptLine(t, fx.tree, "prod", filepath.Base(fx.root))
			m, err := wfdir.LoadManifest(fx.root, wfdir.WorkflowKind)
			if err != nil {
				t.Fatal(err)
			}
			m.SetPipPackages([]string{"requests"})
			if c.unpinned {
				m.Runtime = 0
				fx.wf.workflows["wf-1"].RuntimeVersion = wfdir.RuntimeQuery
			}
			if err := wfdir.SaveManifest(fx.root, m); err != nil {
				t.Fatal(err)
			}
			fx.edit(t)
			dropLocalState(t, fx.root)
			validatedBodies(t, fx.wf)

			if dry := previewLine(t, fx); dry.Verdict != verdictApplied {
				t.Fatalf("the dry run: %s (%s) %s", dry.Verdict, dry.Reason, dry.Detail)
			}
			dry := validatedBodies(t, fx.wf)
			if _, line, _, _ := applyOnce(t, fx); line.Verdict != verdictApplied {
				t.Fatalf("the apply: %s (%s) %s", line.Verdict, line.Reason, line.Detail)
			}
			applied := validatedBodies(t, fx.wf)[:validatesBeforeFirstWrite(fx.requests())]
			sameRequests(t, dry, applied)
			if !strings.Contains(dry[0], `"workflowID":"wf-1"`) || !strings.Contains(dry[0], `"pipPackages":["requests"]`) || !strings.Contains(dry[0], c.runtime) {
				t.Errorf("the request names no workflow, no pip packages or not %s: %s", c.runtime, dry[0])
			}
		})
	}
	t.Run("unpinned create", func(t *testing.T) {
		f, dir := orderTree(t)
		f.wf.defaults = &api.WorkflowDefaults{RuntimeVersion: wfdir.RuntimeMain, EntrypointStarter: "x\n"}
		adoptedFolder(t, f, dir, "workflows/flow", &wfdir.Manifest{Kind: wfdir.KindWorkflow, Title: "Flow", Entrypoint: "main.py"},
			nil, map[string]string{"main.py": "print(1)\n"})

		if report, err := applyStack(t, dir, "dev", "--allow-create", "--dry-run"); err != nil || report.Verdict != verdictApplied {
			t.Fatalf("the dry run: %v\n%s", err, describeApply(report))
		}
		dry := validatedBodies(t, f.wf)
		f.resetRequests()
		if report, err := applyStack(t, dir, "dev", "--allow-create"); err != nil || report.Verdict != verdictApplied {
			t.Fatalf("the apply: %v\n%s", err, describeApply(report))
		}
		f.mu.Lock()
		before := validatesBeforeFirstWrite(f.requests)
		f.mu.Unlock()
		applied := validatedBodies(t, f.wf)[:before]
		sameRequests(t, dry, applied)
		if !strings.Contains(dry[0], `"runtimeVersion":4`) {
			t.Errorf("the request is not checked against the runtime the create pins: %s", dry[0])
		}
	})
}

// sameRequests fails unless the dry run and the apply both sent validate
// requests, and every one is the dry run's first.
func sameRequests(t *testing.T, dry, applied []string) {
	t.Helper()
	if len(dry) == 0 || len(applied) == 0 {
		t.Fatalf("the dry run sent %d validate requests, the apply %d", len(dry), len(applied))
	}
	for _, body := range slices.Concat(dry, applied) {
		if body != dry[0] {
			t.Errorf("two validate requests for one folder:\n  %s\n  %s", dry[0], body)
		}
	}
}

// validatesBeforeFirstWrite counts the validate requests sent before the
// first other non-GET request.
func validatesBeforeFirstWrite(requests []string) int {
	n := 0
	for _, r := range requests {
		switch {
		case r == "POST /api/v2/workflow/validate":
			n++
		case !strings.HasPrefix(r, "GET "):
			return n
		}
	}
	return n
}

// Decision 2a: a name a list may create, or an alias it creates first, never
// refuses at propose; an id, or an alias no row of the run has, does. The
// deploy's push refuses each, as it always has. The server calls a non-id in
// an id-only family malformed_marker, not unresolved.
func TestDryRunNotesAnUnresolvedNameAndRefusesAnUnresolvedID(t *testing.T) {
	for name, c := range map[string]struct {
		code, marker string
		refused      bool
	}{
		"a name":              {"unresolved_ref", "{{ ref('Sales.orders') }}", false},
		"an alias no row has": {"malformed_marker", "{{ module('sales_helpers') }}", true},
		"an id":               {"unresolved_module", "{{ module('module-gone') }}", true},
	} {
		t.Run(name, func(t *testing.T) {
			fx := workflowIdempotenceFixture(t)
			adoptLine(t, fx.tree, "prod", filepath.Base(fx.root))
			message := c.marker + " names nothing you can read"
			fx.wf.validate = &api.ValidateResult{Findings: []api.ValidateFinding{{Severity: api.SeverityError, Code: c.code,
				Path: "main.py", Message: message, Marker: c.marker}}}
			fx.edit(t)
			dropLocalState(t, fx.root)

			dry := previewLine(t, fx)
			if c.refused {
				if dry.Verdict != verdictRefused || dry.Reason != syncReasonNotDeployed || !strings.Contains(dry.Detail, message) {
					t.Errorf("the dry run: %s (%s) %s", dry.Verdict, dry.Reason, dry.Detail)
				}
			} else if dry.Verdict != verdictApplied || !slices.ContainsFunc(dry.Notes, func(n string) bool { return strings.Contains(n, message) }) {
				t.Errorf("the dry run: %s (%s) %s, notes %q", dry.Verdict, dry.Reason, dry.Detail, dry.Notes)
			}
			if _, line, _, _ := applyOnce(t, fx); line.Verdict != verdictRefused || line.Reason != syncReasonNotDeployed {
				t.Errorf("the apply: %s (%s) %s", line.Verdict, line.Reason, line.Detail)
			}
		})
	}
}

// An alias in an id-only family whose row another folder of the run creates
// first reaches validate unrewritten, which calls it malformed: the dry run
// notes it, and the deploy, which rewrites it to the new row's id, deploys.
func TestDryRunNotesAMalformedAliasThisRunCreates(t *testing.T) {
	for name, c := range map[string]struct {
		depRel, marker, main string
		dep                  *wfdir.Manifest
		files                map[string]string
		kind                 string
	}{
		"a module": {"modules/helpers", "{{ module('helpers') }}", "import {{ module('helpers') }} as helpers\n",
			&wfdir.Manifest{Kind: wfdir.KindModule, Name: "helpers", Title: "Helpers"}, map[string]string{"__init__.py": "X = 1\n"}, markers.KindModule},
		"a workflow": {"workflows/helpers", "{{ workflow('helpers') }}", "tools.runWorkflow({{ workflow('helpers') }})\n",
			&wfdir.Manifest{Kind: wfdir.KindWorkflow, Title: "Helpers", Entrypoint: "main.py"}, map[string]string{"main.py": "print(1)\n"}, markers.KindWorkflow},
	} {
		t.Run(name, func(t *testing.T) {
			f, dir := orderTree(t)
			adoptedFolder(t, f, dir, c.depRel, c.dep, nil, c.files)
			adoptedFolder(t, f, dir, "workflows/flow", &wfdir.Manifest{Kind: wfdir.KindWorkflow, Title: "Flow", Entrypoint: "main.py",
				Dependencies: map[string]wfdir.Dependency{"helpers": {Kind: c.kind, From: "../../" + c.depRel}}},
				nil, map[string]string{"main.py": c.main})
			message := c.marker + " is not an id"
			f.wf.validateFor = func(in api.ValidateInput) *api.ValidateResult {
				for _, file := range in.Files {
					if strings.Contains(file.Content, c.marker) {
						return &api.ValidateResult{Findings: []api.ValidateFinding{{Severity: api.SeverityError, Code: "malformed_marker",
							Path: file.Path, Message: message, Marker: c.marker}}}
					}
				}
				return nil
			}

			dry, err := applyStack(t, dir, "dev", "--allow-create", "--dry-run")
			if err != nil || dry.Verdict != verdictApplied {
				t.Fatalf("the dry run: %v\n%s", err, describeApply(dry))
			}
			if line := applyFolderLine(t, &dry, "workflows/flow"); !slices.ContainsFunc(line.Notes, func(n string) bool { return strings.Contains(n, message) }) {
				t.Errorf("the dry run did not note the alias: %q", line.Notes)
			}
			if report, err := applyStack(t, dir, "dev", "--allow-create"); err != nil || report.Verdict != verdictApplied {
				t.Fatalf("the apply: %v\n%s", err, describeApply(report))
			}
		})
	}
}

// The deploy validates an adopted workflow only when it writes it: an error in
// one live holds already refuses no list.
func TestDryRunJudgesAnAdoptedWorkflowTheDeployWrites(t *testing.T) {
	for name, edited := range map[string]bool{"differs from live": true, "live holds it": false} {
		t.Run(name, func(t *testing.T) {
			fx := workflowIdempotenceFixture(t)
			adoptLine(t, fx.tree, "prod", filepath.Base(fx.root))
			if err := os.Remove(wfdir.LockPath(fx.root)); err != nil {
				t.Fatal(err)
			}
			dropLocalState(t, fx.root)
			if edited {
				fx.edit(t)
			}
			fx.wf.validate = &api.ValidateResult{Findings: []api.ValidateFinding{{Severity: api.SeverityError, Code: "unresolved_ref",
				Path: "main.py", Message: "no table table-gone you can read", Marker: "{{ ref('table-gone') }}"}}}

			dry := previewLine(t, fx)
			if len(dry.Units) != 1 || dry.Units[0].Action != string(applyActionAdopt) {
				t.Fatalf("units %+v, want one adopt", dry.Units)
			}
			if refused := dry.Verdict == verdictRefused && strings.Contains(dry.Detail, "table-gone"); refused != edited {
				t.Errorf("the dry run: %s (%s) %s", dry.Verdict, dry.Reason, dry.Detail)
			}
		})
	}
}

// A push whose validate is refused because the workflow moved to another
// feature, or is gone, says so, as the write gate does: skipping validation
// would not help.
func TestPushSaysAWorkflowMovedOrGoneAtValidate(t *testing.T) {
	for name, c := range map[string]struct {
		stage func(f *fakeInstance)
		says  string
	}{
		"moved": {func(f *fakeInstance) { f.workflows["wf-1"].FeatureID = "feat-other" }, "now lives in feature feat-other"},
		"gone": {func(f *fakeInstance) {
			f.beforeServe = func(r *http.Request) {
				if r.URL.Path == "/api/v2/workflow/validate" {
					f.mu.Lock()
					delete(f.workflows, "wf-1")
					f.mu.Unlock()
				}
			}
		}, "workflow wf-1 no longer exists"},
	} {
		t.Run(name, func(t *testing.T) {
			fx := workflowIdempotenceFixture(t)
			fx.edit(t)
			c.stage(fx.wf)
			out, err := runCLI(t, fx.root, "wf", "push")
			if err == nil || !strings.Contains(err.Error(), c.says) || strings.Contains(err.Error(), "--no-validate") {
				t.Errorf("wf push: %v\n%s", err, out)
			}
		})
	}
}
