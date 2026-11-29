package commands

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"slices"
	"strings"

	"github.com/ronjatech/ronja-cli/internal/api"
	"github.com/ronjatech/ronja-cli/internal/wfdir"
)

// THE FOLDERS A TREE'S WORKFLOWS SAVE INTO, in an organization whose files are
// in Folders. Each Folder a workflow's code names by its name in its own
// feature is one unit, kind Folder, of the first workflow folder in the run
// that names it: create while validate reports it missing, unchanged once it
// exists. A real apply creates the missing ones first, before any folder is
// pushed, from what validate reports missing then, so one created meanwhile is
// skipped and one deleted since the plan is made again. It never renames or
// deletes a Folder, and a failed push later leaves the Folder it made.

// unitKindFolder is a Folder unit's kind (echangelist.UnitKindFolder).
const unitKindFolder = "Folder"

// syncReasonFolderNotCreated — a Folder this folder's workflow saves into
// does not exist and the apply could not create it, so the folder was not
// pushed. Machine contract: add, never rename.
const syncReasonFolderNotCreated = "folder_not_created"

// namedFolder is one Folder a workflow folder's code saves into by its name.
type namedFolder struct {
	feature, name string
	missing       bool
}

// namedFoldersOf are the Folders targets name by name, as validate resolved
// them: one it found, or one the deploy creates (creatableFolder). An id, a
// feature's address or any other refusal is not one: the write gate judges
// those.
func namedFoldersOf(targets []api.ValidateWriteTarget) []namedFolder {
	out := []namedFolder{}
	for _, t := range targets {
		name := folderNameOf(t)
		switch {
		case creatableFolder(t):
			out = append(out, namedFolder{feature: t.TargetFeatureID, name: name, missing: true})
		case t.TargetKind == api.WriteTargetFolder && !t.Missing && t.TargetFeatureID != "" && t.TargetID != "" && t.Refusal == "" && name != "":
			out = append(out, namedFolder{feature: t.TargetFeatureID, name: name})
		}
	}
	return out
}

// creatableFolder reports whether a deploy creates folder target t: one
// validate reports missing by its name in a feature, which creating it there
// answers. The write gate refuses every other missing or refused folder
// (refuseRefusedFolders), and the apply plans exactly these.
func creatableFolder(t api.ValidateWriteTarget) bool {
	return t.TargetKind == api.WriteTargetFolder && t.Missing && t.TargetFeatureID != "" && folderNameOf(t) != ""
}

// folderNameOf is the Folder a folder target's path names by name, "" when it
// starts with a Folder id or a feature's address.
func folderNameOf(t api.ValidateWriteTarget) string {
	first, _, _ := strings.Cut(strings.TrimPrefix(t.TargetPath, "/"), "/")
	if first == "" || strings.HasSuffix(first, ":") || isFolderID(first) {
		return ""
	}
	return first
}

// plannedNamedFolder is one Folder the run's workflows save into: the planned
// folder whose unit it is, and the ones that need it created.
type plannedNamedFolder struct {
	namedFolder
	owner int
	// via is the owner's folder, whose client creates the Folder: a refusal
	// clears planned[owner].f, and a later create must not reach through it.
	via *folder
	// users are the folders validate reports it missing for, which its create
	// answers; one that reaches the same name through its stored address, a
	// Folder renamed since its publish, does not need it.
	users []int
	// outcome and detail are what a real apply did with the Folder, applied
	// for one that already exists.
	outcome, detail string
}

// planNamedFolders collects the Folders the workflow folders that will run
// save into, one per feature and name compared case-insensitively. A real
// apply takes a create's from its plan-time gate (planWriteGate), which
// validated it moments before, and asks validate for every other's, which no
// gate has, then creates the missing ones; a folder whose Folder could not be
// created, or that saves into one it cannot create, is answered here and not
// run.
func planNamedFolders(ctx context.Context, planned []plannedFolder) []*plannedNamedFolder {
	var out []*plannedNamedFolder
	byKey := map[[2]string]*plannedNamedFolder{}
	for i := range planned {
		f := planned[i].f
		if f == nil || f.Kind.Name != wfdir.KindWorkflow || !f.gateApplies() {
			continue
		}
		if !flagSyncDryRun && !createsRow(planned[i].decisions) {
			named, checked, refusal := validateNamedFolders(ctx, f)
			if refusal != nil {
				line := &planned[i].line
				line.Verdict, line.Reason, line.Detail = verdictRefused, refusal.Reason, refusal.Detail
				planned[i].f = nil
				continue
			}
			if !checked {
				continue
			}
			f.namedFolders = named
		}
		for _, n := range f.namedFolders {
			key := [2]string{n.feature, strings.ToLower(n.name)}
			p := byKey[key]
			if p == nil {
				p = &plannedNamedFolder{namedFolder: n, owner: i, via: f}
				byKey[key] = p
				out = append(out, p)
			}
			p.missing = p.missing || n.missing
			if n.missing && !slices.Contains(p.users, i) {
				p.users = append(p.users, i)
			}
		}
	}
	for _, p := range out {
		if !p.missing {
			if !flagSyncDryRun {
				p.outcome = unitOutcomeApplied
			}
			continue
		}
		var verdict, reason, detail string
		switch {
		case !flagSyncAllowCreate:
			verdict, reason = verdictRefused, syncReasonWouldCreate
			detail = fmt.Sprintf("this folder's code saves into the Folder %q, which does not exist in feature %s yet, so the apply would CREATE it. `ronja sync apply` never creates by default: re-run with --allow-create, which names what it is about to make first", p.name, p.feature)
		case flagSyncDryRun:
			continue
		case !slices.ContainsFunc(p.users, func(i int) bool { return planned[i].f != nil }):
			p.outcome, p.detail = unitOutcomeNotAttempted, "not created: no folder that saves into it is being deployed"
			continue
		case ctx.Err() != nil:
			// The run marks the folders that need it interrupted when it
			// reaches them.
			p.outcome, p.detail = unitOutcomeNotAttempted, "not attempted — the run was interrupted"
			continue
		default:
			fmt.Fprintf(os.Stderr, "  --allow-create: creating the Folder %q in feature %s.\n", p.name, p.feature)
			// Outside inSpaceStep: a Space refusal reads as folder_not_created,
			// in the Space error's words.
			_, err := p.via.client().CreateFeatureFolder(ctx, p.feature, p.name)
			var spaceErr *api.SpaceError
			if err == nil || api.StatusOf(err) == http.StatusConflict && !errors.As(err, &spaceErr) {
				// A 409 is a Folder of that name the feature holds: another
				// deploy made it since this one's validate.
				p.missing = err == nil
				p.outcome = unitOutcomeApplied
				continue
			}
			verdict, reason = verdictRefused, syncReasonFolderNotCreated
			detail = fmt.Sprintf("this folder's code saves into the Folder %q, which does not exist in feature %s, and creating it failed: %v. Nothing of this folder was pushed", p.name, p.feature, err)
			switch {
			case ctx.Err() != nil:
				verdict, reason = verdictUnknown, syncReasonInterrupted
				detail = fmt.Sprintf("the run was interrupted while creating the Folder %q in feature %s, which may exist now. Nothing of this folder was pushed; the next apply finishes it", p.name, p.feature)
			case api.Unanswered(err) || api.IsTimeout(err):
				verdict, reason = verdictUnknown, syncReasonUnanswered
			}
		}
		// A create that got no answer may have landed: its unit stays
		// unconfirmed, as settleUnitOutcomes leaves an unknown folder's.
		if !flagSyncDryRun && verdict == verdictRefused {
			p.outcome, p.detail = unitOutcomeRefused, detail
		}
		for _, i := range p.users {
			if planned[i].f == nil {
				continue
			}
			line := &planned[i].line
			line.Verdict, line.Reason, line.Detail = verdict, reason, detail
			planned[i].f = nil
		}
	}
	return out
}

// validateNamedFolders asks validate which Folders a workflow folder's code
// saves into by name, as its plan-time gate asks it, and refuses a folder its
// publish would refuse that the deploy cannot create: an update has no
// plan-time gate in a real apply.
//
// A validate that fails (unchecked) refuses nothing and names no Folder, so a
// transient failure cannot stop a deploy that needs none; a Folder that is
// really missing is then refused by the publish, in the server's words.
func validateNamedFolders(ctx context.Context, f *folder) (named []namedFolder, checked bool, refusal *managedRefusal) {
	files, _, err := readLocalFiles(f.Root, f.Kind)
	if err != nil {
		return nil, false, nil
	}
	_, result, err := validateForGate(ctx, f, files, f.Binding.WorkflowID)
	if err != nil {
		return nil, false, nil
	}
	if r, ok := asManagedRefusal(refuseRefusedFolders(result.WriteTargets)); ok {
		return nil, true, r
	}
	return namedFoldersOf(result.WriteTargets), true, nil
}

// addNamedFolderUnits puts each Folder unit on its owner's line, a create or
// unchanged, the same set in a dry run and a real apply: the real apply cannot
// know which the approved plan showed. In a real apply each carries its own
// outcome, whatever its owner's verdict; one that already existed is applied.
func addNamedFolderUnits(planned []plannedFolder, named []*plannedNamedFolder) {
	for _, p := range named {
		u := syncApplyUnitReport{Kind: unitKindFolder, Path: p.name, Action: string(applyActionCreate)}
		if !p.missing {
			u.Action = string(applyActionUnchanged)
		}
		if !flagSyncDryRun {
			u.Outcome, u.OutcomeDetail = p.outcome, p.detail
		}
		line := &planned[p.owner].line
		line.Units = append(line.Units, u)
	}
}

// createdFolders is how many Folders the run created, or in a dry run would
// create.
func createdFolders(named []*plannedNamedFolder) int {
	n := 0
	for _, p := range named {
		if p.missing && (flagSyncDryRun || p.outcome == unitOutcomeApplied) {
			n++
		}
	}
	return n
}

// rowUnits are a folder's units that are not Folders.
func rowUnits(units []syncApplyUnitReport) []syncApplyUnitReport {
	var out []syncApplyUnitReport
	for _, u := range units {
		if u.Kind == "" {
			out = append(out, u)
		}
	}
	return out
}
