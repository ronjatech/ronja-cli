package commands

import (
	"context"
	"fmt"

	"github.com/ronjatech/ronja-cli/internal/api"
	"github.com/ronjatech/ronja-cli/internal/wfdir"
)

// THE FOLDER ROLES a dry run says each unit gives: for an automation file, an
// Agent's settings file and a data app folder that declare `allowedFolders`,
// each entry the live row's list does not already cover, as the file names it
// (addedFolderRoles); for a workflow, each role publishing its code gives
// beside the live workflow, as POST /workflow/validate's folderRoles
// forecasts it, on the Folder its grant lands on. A create gives every entry.
// A change list shows them to the person approving, and its deploy's re-plan
// is held to them (echangelist.CompareFolderRoles), so no Folder role deploys
// that the person was not shown.
//
// Reads only. A live automation or app that can't be read, or that the read
// does not hold, is taken as listing nothing, so every declared entry is
// shown: the click lets a unit give fewer roles than the plan shows, never
// more. A live Agent that can't be read leaves the line unknown instead
// (noteAgentFolderRoles).

// syncReasonNoFolderRoles — the instance is older than this CLI's Folder
// roles: it answered validate with no folderRoles at all, so nothing can say
// which roles publishing a workflow gives, or it reads automations with no
// allowedFolders, so it would drop a file's list. The dry run says so rather
// than "none". Machine contract: add, never rename.
const syncReasonNoFolderRoles = "no_folder_roles"

// dropsFolderLists reports a listing of automations the instance read with no
// allowedFolders key (api.Automation.NoFolderList): it keeps no Folder list,
// so one sent to it is dropped without a word.
func dropsFolderLists(rows map[string]*api.Automation) bool {
	for _, row := range rows {
		if row.NoFolderList {
			return true
		}
	}
	return false
}

// listsFolders reports a file whose Folder list names a Folder: one an
// instance without lists would drop (dropsFolderLists).
func listsFolders(file *automationFile) bool {
	return file.AllowedFolders != nil && len(*file.AllowedFolders) > 0
}

// automationFolderListUnkept refuses a file's Folder list on an instance that
// would drop it (dropsFolderLists).
func automationFolderListUnkept(f *folder) string {
	return fmt.Sprintf("this Ronja (%s) doesn't keep an automation's Folder list yet: it reads automations with no allowedFolders, so it is older than this CLI and would drop the file's list without a word. Nothing was written. Deploy once the instance is upgraded, or use a `ronja` that matches it",
		f.Resolved.URL)
}

// syncFolderRole is one Folder role a unit gives (echangelist.FolderRole).
type syncFolderRole struct {
	// Folder is the entry as the file writes it, or the Folder a workflow's
	// grant lands on as validate names it.
	Folder string `json:"folder"`
	// FolderID is the Folder a workflow's grant lands on; empty for a list
	// entry.
	FolderID string `json:"folderID,omitempty"`
	// Feature is the stack's feature, where a name is read; empty for an
	// address or an id.
	Feature string `json:"feature,omitempty"`
	Role    string `json:"role"`
	// Literal is a workflow's literal where it names the Folder otherwise.
	Literal string `json:"literal,omitempty"`
}

// noteFolderRoles fills in a dry run's Folder roles for a planned automation,
// Agent, data app or workflow folder.
func noteFolderRoles(ctx context.Context, plan *plannedFolder) {
	if plan.f == nil {
		return
	}
	switch plan.f.Kind.Name {
	case wfdir.KindAutomation:
		noteAutomationFolderRoles(ctx, plan)
	case wfdir.KindAgent:
		noteAgentFolderRoles(ctx, plan)
	case wfdir.KindDataApp:
		noteAppFolderRoles(ctx, plan)
	case wfdir.KindWorkflow:
		noteWorkflowFolderRoles(ctx, plan)
	}
}

// givesWrites reports a unit whose apply writes its row, so its list may
// give a role: one it would create, update or adopt, or one held back only
// by the proposer's own open draft, which `ronja propose` lets through and
// the deploy then updates (passOwnDrafts).
func givesWrites(u syncApplyUnitReport) bool {
	switch applyAction(u.Action) {
	case applyActionCreate, applyActionUpdate, applyActionAdopt:
		return true
	case applyActionRefuse:
		return u.Reason == syncReasonDraftOpen && u.Draft != nil
	}
	return false
}

// noteAutomationFolderRoles names each written file's Folder roles. A file
// that can't be read or parsed leaves the line unknown, naming it
// (unknownFolderRoles): nothing can say which roles it gives.
func noteAutomationFolderRoles(ctx context.Context, plan *plannedFolder) {
	line, f := &plan.line, plan.f
	files, _, err := readAutomationFiles(f.Root)
	if err != nil {
		unknownFolderRoles(line, syncReasonUnreadable, fmt.Sprintf("could not read the automation files to say which Folder roles they give: %v — nothing was written", err))
		return
	}
	for i := range line.Units {
		u := &line.Units[i]
		if !givesWrites(*u) {
			continue
		}
		file, err := parseAutomationFile(u.Path, files[u.Path])
		if err != nil {
			unknownFolderRoles(line, syncReasonUnreadable, fmt.Sprintf("%s can't be read as an automation, so nothing can say which Folder roles it gives: %v — nothing was written", u.Path, err))
			continue
		}
		if file.AllowedFolders == nil {
			continue
		}
		rows, _ := plan.automationRows(ctx)
		if listsFolders(file) && dropsFolderLists(rows) {
			unknownFolderRoles(line, syncReasonNoFolderRoles, fmt.Sprintf("%s: %s", u.Path, automationFolderListUnkept(f)))
			continue
		}
		var live []api.FolderListEntry
		if row := rows[u.ID]; u.ID != "" && row != nil {
			live = row.AllowedFolders
		}
		u.FolderRoles = addedFolderRoles(*file.AllowedFolders, live, machineRoleCovers, f.Binding.FeatureID)
	}
}

// noteAgentFolderRoles names each written Agent's Folder roles as an
// automation's are named (add covers read). A settings file or live Agent
// that can't be read leaves the line unknown, naming why: propose and the
// click each read the live Agent, so a guess on one side would refuse on the
// other as a difference in roles.
func noteAgentFolderRoles(ctx context.Context, plan *plannedFolder) {
	line, f := &plan.line, plan.f
	files, _, err := readAgentFolder(f.Root)
	if err != nil {
		unknownFolderRoles(line, syncReasonUnreadable, fmt.Sprintf("could not read the Agent files to say which Folder roles they give: %v — nothing was written", err))
		return
	}
	parsed, problems := files.parse()
	for i := range line.Units {
		u := &line.Units[i]
		if !givesWrites(*u) {
			continue
		}
		if err := problems[u.Path]; err != nil {
			unknownFolderRoles(line, syncReasonUnreadable, fmt.Sprintf("%s can't be read as an Agent, so nothing can say which Folder roles it gives: %v — nothing was written", u.Path, err))
			continue
		}
		file := parsed[u.Path]
		if file == nil || file.AllowedFolders == nil {
			continue
		}
		var live []api.FolderListEntry
		if u.ID != "" {
			row, err := plan.agentRow(ctx, u.ID)
			if err != nil {
				unknownFolderRoles(line, syncReasonLookupFailed, fmt.Sprintf("could not read Agent %s to say which Folder roles %s gives: %v — nothing was written", u.ID, u.Path, err))
				continue
			}
			live = row.AllowedFolders
		}
		u.FolderRoles = addedFolderRoles(*file.AllowedFolders, live, machineRoleCovers, f.Binding.FeatureID)
	}
}

func noteAppFolderRoles(ctx context.Context, plan *plannedFolder) {
	line, f := &plan.line, plan.f
	if f.Manifest.AllowedFolders == nil || len(line.Units) != 1 || !givesWrites(line.Units[0]) {
		return
	}
	u := &line.Units[0]
	var live []api.FolderListEntry
	if u.ID != "" {
		if row, err := f.client().GetDataApp(ctx, u.ID); err == nil && row.Lifecycle == api.LifecycleLive {
			live = row.AllowedFolders
		}
	}
	u.FolderRoles = addedFolderRoles(*f.Manifest.AllowedFolders, live, sameRole, f.Binding.FeatureID)
}

// noteWorkflowFolderRoles asks validate what publishing the folder's code, as
// its push sends it, gives beside the live workflow the unit names: the
// server's own resolution, so this CLI keeps no scanner of its own. A failed
// call, or an instance too old to answer folderRoles, leaves the line
// unknown, naming why (unknownFolderRoles).
func noteWorkflowFolderRoles(ctx context.Context, plan *plannedFolder) {
	line, f := &plan.line, plan.f
	if len(line.Units) != 1 || !givesWrites(line.Units[0]) {
		return
	}
	u := &line.Units[0]
	unknown := func(reason, detail string) { unknownFolderRoles(line, reason, detail) }
	files, _, err := readLocalFiles(f.Root, f.Kind)
	if err != nil {
		unknown(syncReasonUnreadable, err.Error())
		return
	}
	_, result, err := validateForGate(ctx, f, files, u.ID)
	switch {
	case err != nil:
		unknown(syncReasonLookupFailed, fmt.Sprintf("could not ask which Folder roles publishing this workflow gives (POST /workflow/validate): %v — nothing was written", err))
	case result.FolderRoles == nil:
		unknown(syncReasonNoFolderRoles, fmt.Sprintf(
			"this Ronja instance (%s) does not say which Folder roles publishing a workflow gives — POST /workflow/validate answered no folderRoles — so it is older than this CLI, and nothing here can show them to the person approving. Nothing was written. Deploy once the instance is upgraded, or use a `ronja` that matches it",
			f.Resolved.URL))
	default:
		u.FolderRoles = make([]syncFolderRole, len(result.FolderRoles))
		for i, r := range result.FolderRoles {
			u.FolderRoles[i] = syncFolderRole{Folder: r.Folder, FolderID: r.FolderID, Feature: r.Feature, Role: r.Role, Literal: r.Literal}
		}
	}
}

// unknownFolderRoles marks a line whose Folder roles can't be said: unknown,
// naming why, where the line would deploy, or would once `ronja propose`
// passes the proposer's own draft (passOwnDrafts), since either would deploy
// roles nobody was shown. A line refused for another reason deploys nothing,
// so it keeps its verdict and the reason is added to what it says.
func unknownFolderRoles(line *syncApplyFolderReport, reason, detail string) {
	passable := heldOnlyByOwnDrafts(*line) != nil
	if line.Verdict == verdictApplied || passable {
		line.Verdict, line.Reason, line.Detail = verdictUnknown, reason, detail
		return
	}
	line.Detail += "; " + detail
}
