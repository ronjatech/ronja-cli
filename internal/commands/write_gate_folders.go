package commands

import (
	"fmt"
	"sort"
	"strings"

	"github.com/ronjatech/ronja-cli/internal/api"
	"github.com/ronjatech/ronja-cli/internal/markers"
)

// syncReasonFolderMissing — in an organization whose files are in Folders,
// the workflow saves into a folder its publish would refuse and the deploy
// cannot create: one validate cannot resolve (a gone Folder id, an ambiguous
// feature address), or an existing Folder the caller may not grant add on. A
// Folder missing by name is created by the apply instead.
// Machine contract: add, never rename.
const syncReasonFolderMissing = "folder_missing"

// boundFolder answers the alias a folder write source binds folder target t
// to here: bound to its normalized path, or, once the organization's files are
// in Folders, to its Folder's id or to a path it is at or below, compared
// segment by segment as the server names folders (case-insensitively, a
// Folder's id exactly), so a bind of "Sales:/" admits a write anywhere in that
// Folder. Of several such binds the deepest answers.
func (a writeAuthority) boundFolder(t api.ValidateWriteTarget, path string) (string, bool) {
	if path == "" {
		return "", false
	}
	if alias, ok := a.boundAs(markers.KindFolder, path); ok || !inFolders(t) {
		return alias, ok
	}
	if t.TargetID != "" {
		if alias, ok := a.boundAs(markers.KindFolder, "/"+t.TargetID); ok {
			return alias, true
		}
	}
	segs := folderSegments(path)
	best, depth := "", 0
	for bound, alias := range a.bound[markers.KindFolder] {
		b := folderSegments(bound)
		if !folderPathWithin(segs, b) {
			continue
		}
		if len(b) > depth || len(b) == depth && alias < best {
			best, depth = alias, len(b)
		}
	}
	return best, depth > 0
}

func folderSegments(path string) []string {
	trimmed := strings.Trim(path, "/")
	if trimmed == "" {
		return nil
	}
	return strings.Split(trimmed, "/")
}

// folderPathWithin reports whether the folder path segs is bound or below it.
func folderPathWithin(segs, bound []string) bool {
	if len(bound) == 0 || len(bound) > len(segs) {
		return false
	}
	for i, b := range bound {
		if isFolderID(b) {
			if b != segs[i] {
				return false
			}
		} else if !strings.EqualFold(b, segs[i]) {
			return false
		}
	}
	return true
}

func isFolderID(segment string) bool {
	return strings.HasPrefix(segment, "fld-") || strings.HasPrefix(segment, "folder-")
}

// inFolders reports whether validate resolved folder target t to a Folder or
// refused it as one, which it does only in an organization whose files are in
// Folders.
func inFolders(t api.ValidateWriteTarget) bool {
	return t.TargetFeatureID != "" || t.Missing || t.Refusal != ""
}

// refuseRefusedFolders refuses a workflow that saves into a folder its publish
// would refuse and the deploy cannot create, after the deploy had written
// everything else. A Folder the apply creates (creatableFolder) is not
// refused. It runs only where a deploy is planned (planWriteGate, and a real
// apply's validateNamedFolders): a pull, a run or a push of a draft writes
// nothing such a folder breaks.
func refuseRefusedFolders(targets []api.ValidateWriteTarget) error {
	var lines []string
	for _, t := range targets {
		if t.TargetKind != api.WriteTargetFolder || !t.Missing && t.Refusal == "" || creatableFolder(t) {
			continue
		}
		why := t.Refusal
		if why == "" {
			why = "its Folder does not exist"
		}
		lines = append(lines, fmt.Sprintf("    %s saves into %s: %s", workflowTargetWhere(t), orUnknown(t.TargetPath), why))
	}
	if len(lines) == 0 {
		return nil
	}
	sort.Strings(lines)
	return &managedRefusal{Reason: syncReasonFolderMissing, Detail: fmt.Sprintf(
		"this folder's code saves into a folder its publish would refuse:\n%s\n  Change the folder each save names, then deploy again. Nothing was written",
		strings.Join(lines, "\n"))}
}
