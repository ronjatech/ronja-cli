package commands

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/ronjatech/ronja-cli/internal/api"
	"github.com/ronjatech/ronja-cli/internal/config"
	"github.com/ronjatech/ronja-cli/internal/wfdir"
)

// unknownFolderKind is a kind no switch has an arm for: what a new kind looks
// like to every switch that was not taught it.
var unknownFolderKind = wfdir.Kind{Name: "not-a-kind", Label: "not-a-kind"}

func namesUnknownKind(s string) bool { return strings.Contains(s, `"not-a-kind"`) }

// TestKindSwitchesRefuseAnUnknownKind drives each folder-kind switch that once
// ran a workflow's branch, did nothing or answered nil for a kind it had no
// arm for.
func TestKindSwitchesRefuseAnUnknownKind(t *testing.T) {
	ctx := context.Background()
	unknownFolder := func() *folder {
		return &folder{Root: t.TempDir(), Kind: unknownFolderKind, Manifest: &wfdir.Manifest{},
			Lock: &wfdir.Lock{}, Resolved: &config.Resolved{}, Stack: "main"}
	}

	t.Run("status", func(t *testing.T) {
		v := statusVerdictOfFolder(ctx, discoveredFolder{Root: t.TempDir(), Kind: unknownFolderKind}, &config.Resolved{})
		if v.Verdict != verdictUnknown || !namesUnknownKind(v.Detail) {
			t.Errorf("verdict = %+v, want unknown naming the kind", v)
		}
	})
	t.Run("check", func(t *testing.T) {
		_, _, _, reason, detail := folderReferences(ctx, unknownFolder(), nil)
		if reason != syncReasonUnreadable || !namesUnknownKind(detail) {
			t.Errorf("reason, detail = %q, %q", reason, detail)
		}
	})
	t.Run("apply preflight", func(t *testing.T) {
		reason, detail := decideApplyPushPreflight(unknownFolder(), nil)
		if reason != syncReasonUnreadable || !namesUnknownKind(detail) {
			t.Errorf("reason, detail = %q, %q", reason, detail)
		}
	})
	t.Run("apply decision", func(t *testing.T) {
		got := applyDecisionsFor(unknownFolder(), []string{"a.json"})
		if len(got) != 1 || !got[0].Refused() || !namesUnknownKind(got[0].Detail) {
			t.Errorf("decisions = %+v, want one refusal naming the kind", got)
		}
	})
	t.Run("apply", func(t *testing.T) {
		_, _, _, _, err := applyFolder(ctx, unknownFolder(), &applyFolderOut{})
		if err == nil || !namesUnknownKind(err.Error()) {
			t.Errorf("err = %v", err)
		}
	})
	t.Run("dry run", func(t *testing.T) {
		plan := &plannedFolder{f: unknownFolder()}
		describeAgainstLive(ctx, plan)
		if plan.line.Verdict != verdictUnknown || !namesUnknownKind(plan.line.Detail) {
			t.Errorf("line = %+v", plan.line)
		}
	})
	t.Run("adopt", func(t *testing.T) {
		if _, err := unknownFolder().adoptLiveVersion(ctx); err == nil || !namesUnknownKind(err.Error()) {
			t.Errorf("err = %v", err)
		}
	})
	t.Run("raw-id lift", func(t *testing.T) {
		_, _, err := planRawIDLifts(ctx, &config.Resolved{}, nil, []discoveredFolder{{Root: t.TempDir(), Kind: unknownFolderKind}})
		if err == nil || !namesUnknownKind(err.Error()) {
			t.Errorf("err = %v", err)
		}
	})
	t.Run("propose", func(t *testing.T) {
		root := t.TempDir()
		plan := proposePlan{Folders: []syncApplyFolderReport{{Root: root, Units: []syncApplyUnitReport{{Action: string(applyActionCreate)}}}}}
		notes := recordProposals([]discoveredFolder{{Root: root, Rel: "not-a-kind", Kind: unknownFolderKind}}, plan, nil, wfdir.InstanceKey{}, "list-1")
		if len(notes) != 1 || !namesUnknownKind(notes[0]) {
			t.Errorf("notes = %q, want one naming the kind", notes)
		}
	})
	t.Run("import read", func(t *testing.T) {
		f := newImportFolder(unknownFolderKind, "not-a-kind", t.TempDir())
		f.rows = []*importRow{{res: api.ReferenceResource{ID: "row-1"}}}
		if err := (&featureImport{ctx: ctx}).fetchSingle(f); err == nil || !namesUnknownKind(err.Error()) {
			t.Errorf("err = %v", err)
		}
	})
	t.Run("import rewrite", func(t *testing.T) {
		f := newImportFolder(unknownFolderKind, "not-a-kind", t.TempDir())
		if err := (&featureImport{ctx: ctx}).rewrite(f); err == nil || !namesUnknownKind(err.Error()) {
			t.Errorf("err = %v", err)
		}
	})
	t.Run("pull", func(t *testing.T) {
		if render, err := pullRendererFor(unknownFolderKind); render != nil || err == nil || !namesUnknownKind(err.Error()) {
			t.Errorf("render != nil: %v, err = %v", render != nil, err)
		}
	})
	for name, call := range map[string]func(){
		"folder stems":  func() { folderStems(unknownFolderKind, nil) },
		"import seed":   func() { newImportFolder(unknownFolderKind, "not-a-kind", t.TempDir()).seedTaken() },
		"import replan": func() { newImportFolder(unknownFolderKind, "not-a-kind", t.TempDir()).replanWithout(nil) },
	} {
		t.Run(name, func(t *testing.T) {
			defer func() {
				msg, _ := recover().(string)
				if !namesUnknownKind(msg) {
					t.Errorf("recovered %q, want a panic naming the kind", msg)
				}
			}()
			call()
		})
	}
}

// TestFolderStemsHasAnArmForEveryKind: folderStems, seedTaken and
// replanWithout panic on a kind with no arm, so a kind added to the registry
// without one fails here.
func TestFolderStemsHasAnArmForEveryKind(t *testing.T) {
	for _, kind := range wfdir.AllKinds() {
		t.Run(kind.Name, func(t *testing.T) {
			folderStems(kind, nil)
			f := newImportFolder(kind, "x", t.TempDir())
			f.pipeline, f.pristine = &pipelineCloneSet{}, &pipelineCloneSet{}
			f.seedTaken()
			f.replanWithout(nil)
		})
	}
}

// TestEveryKindHasAnApplyGroup: applySequence's `rest` holds folders ruled out
// before they loaded, and runs last. A kind that fell there would deploy after
// everything that names it.
func TestEveryKindHasAnApplyGroup(t *testing.T) {
	for _, kind := range wfdir.AllKinds() {
		if rest := applySequence([]plannedFolder{{line: syncApplyFolderReport{Kind: kind.Name}}}).rest; len(rest) != 0 {
			t.Errorf("a %s folder has no apply group: it falls into the rest", kind.Name)
		}
	}
	if rest := applySequence([]plannedFolder{{line: syncApplyFolderReport{Kind: unknownFolderKind.Name}}}).rest; len(rest) != 1 {
		t.Errorf("an unknown kind left the rest group: %v", rest)
	}
}

// TestErrorReturningKindSwitchesHaveAnArmForEveryKind: these switches refuse a
// kind with no arm instead of panicking, so the registry walk above cannot
// catch a missing arm; the refusal's shared phrase can. Not walked, because on
// a real kind they reach the edge checker, a credential or the network
// (folderReferences, statusVerdictOfFolder, planRawIDLifts, applyFolder,
// describeAgainstLive), need a live client (adoptLiveVersion, fetchSingle) or
// an import plan (rewrite): their loud runtime refusal is the guard.
func TestErrorReturningKindSwitchesHaveAnArmForEveryKind(t *testing.T) {
	for _, kind := range wfdir.AllKinds() {
		t.Run(kind.Name, func(t *testing.T) {
			noArm := fmt.Sprintf("folder kind %q", kind.Name)
			if _, err := pullRendererFor(kind); err != nil && strings.Contains(err.Error(), noArm) {
				t.Errorf("pull: %v", err)
			}
			f := &folder{Root: t.TempDir(), Kind: kind, Manifest: &wfdir.Manifest{Name: "m"},
				Lock: &wfdir.Lock{}, State: &wfdir.State{}, Resolved: &config.Resolved{}, Stack: "main",
				Binding: wfdir.Binding{FeatureID: "feature-1"}}
			for _, d := range applyDecisionsFor(f, []string{"a.json"}) {
				if strings.Contains(d.Detail, noArm) {
					t.Errorf("apply decision: %s", d.Detail)
				}
			}
			if _, detail := decideApplyPushPreflight(f, map[string]string{}); strings.Contains(detail, noArm) {
				t.Errorf("apply preflight: %s", detail)
			}
			plan := proposePlan{Folders: []syncApplyFolderReport{{Root: f.Root, Units: []syncApplyUnitReport{{Action: string(applyActionCreate)}}}}}
			for _, note := range recordProposals([]discoveredFolder{{Root: f.Root, Rel: "x", Kind: kind}}, plan, nil, wfdir.InstanceKey{}, "list-1") {
				if strings.Contains(note, noArm) {
					t.Errorf("propose: %s", note)
				}
			}
		})
	}
}
