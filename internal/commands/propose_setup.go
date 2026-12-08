package commands

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/ronjatech/ronja-cli/internal/api"
	"github.com/ronjatech/ronja-cli/internal/config"
	"github.com/ronjatech/ronja-cli/internal/wfdir"
)

// proposeSetup is what propose did to one folder before proposing it.
type proposeSetup struct {
	Folder    string `json:"folder"`
	Stack     string `json:"stack"`
	FeatureID string `json:"featureID"`
	// StackAdded reports that ronja.json gained the stack: the folder's
	// binding on this instance, named.
	StackAdded bool   `json:"stackAdded,omitempty"`
	FolderID   string `json:"folderID"`
	Claimed    int    `json:"claimed"`
	// TookOverFrom names each folder --take-over released the row from.
	TookOverFrom []string `json:"tookOverFrom,omitempty"`
	// adopted: the folder had its id already, so only --take-over claimed.
	adopted bool
	// lockChanged: naming a cloned folder's binding as a stack moves its ids
	// into ronja.lock.json, which is committed too.
	lockChanged bool
}

// setUpFolders sets up the folders under base that Ronja keeps no state for,
// in path order, a tree's folders that claim a draft last. On an error, the
// setups that landed before it are returned with it.
func setUpFolders(ctx context.Context, base string, found []discoveredFolder, resolved *config.Resolved) ([]proposeSetup, error) {
	if flagTakeOver || len(found) <= 1 {
		setup, err := setUpLoneFolder(ctx, base, found, resolved)
		if setup == nil {
			return nil, err
		}
		return []proposeSetup{*setup}, err
	}
	return setUpTree(ctx, base, found, resolved)
}

// treeFolderToSetUp is a new folder in a tree that passed every check: its
// stack named and its Space stamped in memory, nothing written yet.
type treeFolderToSetUp struct {
	folder discoveredFolder
	f      *folder
}

// setUpTree sets up every folder in a tree that Ronja keeps no state for: its
// stack goes into its ronja.json and it is adopted with a folder id, so its
// setup writes only its own ronja.json and sends Ronja only reads. The one
// exception is a folder recording only drafts it pushed itself and never
// published: its setup claims them, as a lone folder's does. Every folder is
// checked before the first write, and the refusals come together. A folder
// recording any other row, or its folder anchor, is a copy of something
// deployed, whose adoption writes to Ronja at once, before anyone approves: it
// is refused, naming the propose that sets it up on its own.
func setUpTree(ctx context.Context, base string, found []discoveredFolder, resolved *config.Resolved) ([]proposeSetup, error) {
	callerStack := flagStack
	defer func() { flagStack = callerStack }()
	var candidates bool
	for _, folder := range found {
		candidates = candidates || (!folder.notChecked() && folder.Manifest != nil && !folder.Manifest.Adopted())
	}
	if !candidates {
		return nil, nil
	}

	l := newSpaceLookup(ctx, resolved)
	key := wfdir.InstanceKey{URL: resolved.URL, TenantID: resolved.TenantID}
	var lines []string
	var todo []treeFolderToSetUp
	var credential error
	for _, folder := range found {
		if folder.notChecked() {
			lines = append(lines, fmt.Sprintf("  %s: %s — %s", folder.Rel, folder.Reason, folder.Detail))
			continue
		}
		if folder.Manifest == nil {
			continue
		}
		flagStack = callerStack
		if folder.Manifest.Adopted() {
			if line, ok := unadoptedLine(folder); ok {
				lines = append(lines, line)
			}
			continue
		}
		f, line, err := checkTreeFolder(ctx, l, key, folder, resolved, credential == nil)
		if err != nil {
			credential = err
			continue
		}
		if line != "" {
			lines = append(lines, "  "+folder.Rel+": "+line)
			continue
		}
		todo = append(todo, treeFolderToSetUp{folder: folder, f: f})
	}
	if credential != nil {
		if len(lines) == 0 {
			return nil, fmt.Errorf("nothing was proposed and no folder was set up: %v", credential)
		}
		return nil, fmt.Errorf("nothing was proposed and no folder was set up: %v.\nRonja does not keep the state of %s either, and propose sets up only a new folder in a tree. Do what is named for each too, commit, and propose again:\n%s",
			credential, agree(len(lines), "this folder", "these folders"), strings.Join(lines, "\n"))
	}
	if len(lines) > 0 {
		return nil, fmt.Errorf("nothing was proposed and no folder was set up: Ronja does not keep the state of %s, and propose sets up only a new folder in a tree. Do what is named for each, commit, and propose again:\n%s",
			agree(len(lines), "this folder", "these folders"), strings.Join(lines, "\n"))
	}

	// A claim is the one setup Ronja can refuse, so it comes after every other.
	slices.SortStableFunc(todo, func(a, b treeFolderToSetUp) int {
		return cmp.Compare(len(a.f.adoptableRows()), len(b.f.adoptableRows()))
	})
	var done []proposeSetup
	for _, t := range todo {
		setup, err := setUpTreeFolder(ctx, base, t, resolved)
		if err != nil {
			written := "No other folder was set up"
			if len(done) > 0 {
				names := make([]string, len(done))
				for i, s := range done {
					names[i] = s.Folder
				}
				written = fmt.Sprintf("Set up already, its %s changed (commit it): %s. Proposing again skips %s", wfdir.ManifestName, strings.Join(names, ", "), agree(len(done), "it", "them"))
			}
			if setup != nil {
				written += fmt.Sprintf(". %s's own %s changed too: commit it", t.folder.Rel, wfdir.ManifestName)
				done = append(done, *setup)
			}
			return done, fmt.Errorf("nothing was proposed: setting up %s stopped: %v. %s", t.folder.Rel, err, written)
		}
		done = append(done, *setup)
	}
	return done, nil
}

// checkTreeFolder is every check on a new folder in a tree before anything is
// written, with flagStack the caller's: the folder opened with its stack
// named, or the reason it cannot be set up here. With probe it ends with
// adopt's read of the folder's state, and a refusal that holds for every
// folder (credentialRefusal) is the error.
func checkTreeFolder(ctx context.Context, l *spaceLookup, key wfdir.InstanceKey, folder discoveredFolder, resolved *config.Resolved, probe bool) (*folder, string, error) {
	f, line := checkTreeFolderLocally(ctx, l, key, folder, resolved)
	if line != "" || !probe {
		return f, line, nil
	}
	id, err := wfdir.NewFolderID()
	if err != nil {
		return nil, fmt.Sprintf("propose sets it up first, and could not mint its folder id: %v", err), nil
	}
	if err := probeManagedState(ctx, resolved, f.Stack, f.Manifest.Stacks[f.Stack], id); err != nil {
		if errors.As(err, new(credentialRefusal)) {
			return nil, "", err
		}
		return nil, fmt.Sprintf("propose could not set it up on stack %q: %v", f.Stack, err), nil
	}
	return f, "", nil
}

// checkTreeFolderLocally is checkTreeFolder up to the probe.
func checkTreeFolderLocally(ctx context.Context, l *spaceLookup, key wfdir.InstanceKey, folder discoveredFolder, resolved *config.Resolved) (*folder, string) {
	f, err := openFolderNamingStack(ctx, l, folder, resolved)
	var noFeature noFeatureHere
	switch {
	case errors.As(err, &noFeature):
		return nil, noFeature.line(resolved, "to set it up in")
	case err != nil:
		return nil, "propose sets it up first, and " + err.Error()
	}
	featureID := f.Binding.FeatureID
	if len(f.Lock.FolderAnchor(f.Stack)) > 0 {
		return nil, copyRefusal(folder, f, fmt.Sprintf("its %s records its docs sidecars' or checks' state on stack %q from a deploy, which setting it up records in Ronja at once", wfdir.LockName, f.Stack))
	}
	if rows := f.adoptableRows(); len(rows) > 0 {
		own, err := recordsOnlyItsOwnDrafts(ctx, f, rows)
		if err != nil {
			return nil, fmt.Sprintf("propose sets it up first, and could not read the row it records: %v", err)
		}
		if !own {
			ids := make([]string, len(rows))
			for i, r := range rows {
				ids[i] = r.ID
			}
			return nil, copyRefusal(folder, f, fmt.Sprintf("it records %s live in Ronja (%s), which setting it up claims there at once", agree(len(rows), "a row", "rows"), strings.Join(ids, ", ")))
		}
	}
	if f.adoptPending {
		space, err := featureSpace(l, featureID)
		if err != nil {
			return nil, declareSpaceFailed(featureID, f.Stack, err).Error()
		}
		stampSpace(f.Manifest, f.Stack, recordedSpace(space))
	}
	if reason, detail := resolveStackForFolder(f.Manifest, f.Lock, key, f.Stack); reason != "" {
		return nil, fmt.Sprintf("propose could not set it up on stack %q (%s): %s", f.Stack, reason, detail)
	}
	return f, ""
}

// openFolderNamingStack opens folder to plan with its stack named: the one
// flagStack or its ronja.json names, or else its feature's default name, left
// in flagStack. An error reads after the caller's "propose ... first, and",
// except noFeatureHere.
func openFolderNamingStack(ctx context.Context, l *spaceLookup, folder discoveredFolder, resolved *config.Resolved) (*folder, error) {
	f, err := openFolderToPlanAt(ctx, folder.Root, resolved, folder.Kind)
	if err != nil {
		return nil, fmt.Errorf("could not read its binding here: %v", err)
	}
	if !f.Bound || f.Binding.FeatureID == "" {
		return nil, noFeatureHere{stack: f.Stack}
	}
	if f.Stack != "" {
		return f, nil
	}
	name, err := defaultStackName(l, f.Binding.FeatureID, f.Manifest.Stacks)
	if err != nil {
		return nil, fmt.Errorf("could not name its stack: %v", err)
	}
	flagStack = name
	if f, err = openFolderToPlanAt(ctx, folder.Root, resolved, folder.Kind); err != nil {
		return nil, fmt.Errorf("could not name its stack %q: %v", name, err)
	}
	return f, nil
}

// noFeatureHere is a folder whose ronja.json names no feature on this
// instance.
type noFeatureHere struct{ stack string }

func (e noFeatureHere) Error() string { return "no feature here" }

// line names the command that adds the folder's stack; toSetIn says what the
// feature is for.
func (e noFeatureHere) line(resolved *config.Resolved, toSetIn string) string {
	name := e.stack
	if name != "" {
		name += " "
	}
	return fmt.Sprintf("its %s names no feature on %s %s. Run `ronja sync stack add %s--feature <feature-id>` there (`ronja api /api/v2/feature/query` lists them)",
		wfdir.ManifestName, describeTarget(resolved), toSetIn, name)
}

// recordsOnlyItsOwnDrafts reports that every row a workflow, data app or
// module folder records is a draft never published, with no parent: what its
// own push created, which setting it up claims as a lone folder's setup does.
// A clone of a never-published draft passes too; the server still refuses a
// row another folder holds.
func recordsOnlyItsOwnDrafts(ctx context.Context, f *folder, rows []wfdir.ManagedAddress) (bool, error) {
	client := f.client()
	for _, r := range rows {
		var own bool
		switch f.Kind.Name {
		case wfdir.KindWorkflow:
			row, err := client.GetWorkflow(ctx, r.ID)
			if err != nil {
				return false, err
			}
			own = row.Lifecycle == api.LifecycleDraft && row.ParentWorkflowID == ""
		case wfdir.KindDataApp:
			row, err := client.GetDataApp(ctx, r.ID)
			if err != nil {
				return false, err
			}
			own = row.Lifecycle == api.LifecycleDraft && row.ParentDataAppID == ""
		case wfdir.KindModule:
			row, err := client.GetModule(ctx, r.ID)
			if err != nil {
				return false, err
			}
			own = moduleIsUnpublished(row)
			if !own && row.Lifecycle == api.LifecycleLive && row.ParentModuleID == "" {
				// A private feature's module is born live, and is never
				// published until a version of it exists.
				versions, err := client.ListModuleVersions(ctx, r.ID)
				if err != nil {
					return false, err
				}
				own = len(versions) == 0
			}
		}
		if !own {
			return false, nil
		}
	}
	return true, nil
}

// copyRefusal refuses a folder whose setup writes to Ronja at once, naming
// what sets it up on its own.
func copyRefusal(folder discoveredFolder, f *folder, why string) string {
	own := fmt.Sprintf("`ronja propose %s` on its own", proposePathOf(folder.Root))
	if len(folder.Manifest.Stacks) > 0 {
		return fmt.Sprintf("run `ronja sync adopt --stack %s` there, or %s: %s", f.Stack, own, why)
	}
	return fmt.Sprintf("run %s: %s", own, why)
}

// setUpTreeFolder writes one checked folder's stack and adopts it. A setup is
// returned with an error once its ronja.json changed.
func setUpTreeFolder(ctx context.Context, base string, t treeFolderToSetUp, resolved *config.Resolved) (*proposeSetup, error) {
	f, folder := t.f, t.folder
	flagStack = f.Stack
	lockBefore, _ := os.ReadFile(wfdir.LockPath(folder.Root))
	setup := &proposeSetup{Folder: folder.Rel, Stack: f.Stack, FeatureID: f.Binding.FeatureID}
	if f.adoptPending {
		if err := f.saveFolder(); err != nil {
			return nil, fmt.Errorf("record stack %q in %s: %w", f.Stack, wfdir.ManifestName, err)
		}
		f.adoptPending = false
		setup.StackAdded = true
	}
	folder.Manifest = f.Manifest
	line := syncManagedFolderReport{Path: folder.Rel, Root: folder.Root, Kind: folder.Kind.Name, Units: []syncManagedUnitView{}}
	syncAdoptFolder(withAddressWalkRoot(ctx, base), folder, resolved, &line)
	setup.FolderID, setup.Claimed = line.FolderID, len(line.Units)
	lockAfter, _ := os.ReadFile(wfdir.LockPath(folder.Root))
	setup.lockChanged = !bytes.Equal(lockBefore, lockAfter)
	if line.Verdict != verdictApplied {
		err := fmt.Errorf("adopting it on stack %q was refused (%s): %s", f.Stack, line.Reason, line.Detail)
		if !setup.StackAdded && !line.Minted {
			return nil, err
		}
		return setup, err
	}
	return setup, nil
}

// proposePathOf is root as the person names it to propose: relative to where
// they are when that is shorter to type.
func proposePathOf(root string) string {
	if wd, err := os.Getwd(); err == nil {
		if rel, err := filepath.Rel(wd, root); err == nil && filepath.IsLocal(rel) {
			return filepath.ToSlash(rel)
		}
	}
	return root
}

// setUpLoneFolder adopts the one folder under base when Ronja keeps no state
// for it and its ronja.json names the feature it deploys to here: it names
// that binding as a stack where it has none (--stack, or the default name),
// then adopts that folder alone, as `ronja sync adopt` does. Nothing marks a
// cloned folder apart from an initialized one, so the rule reads only the
// file. nil when there is nothing to set up; a folder it cannot set up is
// refused naming the one command that would.
//
// flagStack names the stack only while it sets up: the rest of propose plans
// as a later run does, with the folder's stack read from ronja.json, so a
// migrations folder bound without --stack is in the first list too.
//
// With --take-over it also runs on an adopted lone folder, so a propose that
// was refused claimed_elsewhere takes the row over when run again with the
// flag; the claim step then carries the takeover (syncAdoptFolder).
func setUpLoneFolder(ctx context.Context, base string, found []discoveredFolder, resolved *config.Resolved) (*proposeSetup, error) {
	if flagTakeOver && len(found) == 1 && found[0].notChecked() {
		return nil, fmt.Errorf("nothing was proposed: --take-over takes over the row of one folder, and %s could not be read (%s): %s",
			filepath.Join(base, found[0].Rel), found[0].Reason, found[0].Detail)
	}
	if flagTakeOver && len(found) != 1 {
		return nil, fmt.Errorf("nothing was proposed: --take-over takes over the row of one folder, and %s holds %d. Propose that folder on its own with --take-over", base, len(found))
	}
	if len(found) != 1 || found[0].notChecked() || (found[0].Manifest.Adopted() && !flagTakeOver) {
		return nil, nil
	}
	savedStack := flagStack
	defer func() { flagStack = savedStack }()
	folder := found[0]
	adopted := folder.Manifest.Adopted()
	lockBefore, _ := os.ReadFile(wfdir.LockPath(folder.Root))
	refuse := func(format string, args ...any) error {
		if adopted {
			return fmt.Errorf("nothing was proposed: %s", fmt.Sprintf(format, args...))
		}
		return fmt.Errorf("nothing was proposed: %s is not adopted, so Ronja does not keep its state and a deploy of a copy could create its resources twice; %s", folder.Rel, fmt.Sprintf(format, args...))
	}
	l := newSpaceLookup(ctx, resolved)
	f, err := openFolderNamingStack(ctx, l, folder, resolved)
	var noFeature noFeatureHere
	switch {
	case errors.As(err, &noFeature):
		return nil, refuse("propose adopts such a folder first, and %s, then propose again", noFeature.line(resolved, "to adopt it in"))
	case err != nil:
		return nil, refuse("propose adopts such a folder first, and %v", err)
	}
	featureID := f.Binding.FeatureID
	flagStack = f.Stack
	if flagTakeOver {
		if err := takeOverPrecheck(f); err != nil {
			return nil, refuse("%v", err)
		}
	}
	setup := &proposeSetup{Folder: folder.Rel, Stack: f.Stack, FeatureID: featureID, adopted: adopted}
	if f.adoptPending {
		space, err := featureSpace(l, featureID)
		if err != nil {
			return nil, refuse("%v", declareSpaceFailed(featureID, f.Stack, err))
		}
		stampSpace(f.Manifest, f.Stack, recordedSpace(space))
		if err := f.saveFolder(); err != nil {
			return nil, refuse("record stack %q in %s: %v", f.Stack, wfdir.ManifestName, err)
		}
		f.adoptPending = false
		setup.StackAdded = true
	}

	folder.Manifest = f.Manifest
	key := wfdir.InstanceKey{URL: resolved.URL, TenantID: resolved.TenantID}
	if reason, detail := resolveStackForFolder(folder.Manifest, f.Lock, key, f.Stack); reason != "" {
		return nil, refuse("propose could not adopt it on stack %q (%s): %s", f.Stack, reason, detail)
	}
	line := syncManagedFolderReport{Path: folder.Rel, Root: folder.Root, Kind: folder.Kind.Name, Units: []syncManagedUnitView{}}
	syncAdoptFolder(withAddressWalkRoot(ctx, base), folder, resolved, &line)
	if line.Verdict != verdictApplied {
		added := ""
		switch {
		case line.Minted && setup.StackAdded:
			added = fmt.Sprintf(" (%s now names stack %q and carries a folder id: commit it)", wfdir.ManifestName, f.Stack)
		case line.Minted:
			added = fmt.Sprintf(" (%s now carries a folder id: commit it)", wfdir.ManifestName)
		case setup.StackAdded:
			added = fmt.Sprintf(" (%s now names stack %q: commit it)", wfdir.ManifestName, f.Stack)
		}
		next := fmt.Sprintf("Once that is fixed, `ronja sync adopt --stack %s` there adopts it, or propose again", f.Stack)
		switch {
		case flagTakeOver:
			next = "Nothing was taken over"
		case line.Reason == syncReasonClaimedElsewhere && takesOver(f.Kind):
			next = fmt.Sprintf("If this folder is to continue that %s (a fresh clone of it, its old folder gone or abandoned), propose again with --take-over: it releases that folder's claim and claims the %s for this one, when that folder is not in a git repository and this one is based on the live version. That folder's next deploy is then refused", f.Kind.Label, f.Kind.Label)
		}
		return nil, refuse("propose could not adopt it on stack %q (%s): %s%s. %s",
			f.Stack, line.Reason, line.Detail, added, next)
	}
	setup.FolderID, setup.Claimed = line.FolderID, len(line.Units)
	for _, u := range line.Units {
		if u.TakenFrom != "" {
			setup.TookOverFrom = append(setup.TookOverFrom, u.TakenFrom)
		}
	}
	if adopted {
		if len(setup.TookOverFrom) == 0 {
			return nil, nil
		}
		setup.Claimed = len(setup.TookOverFrom)
	}
	lockAfter, _ := os.ReadFile(wfdir.LockPath(folder.Root))
	setup.lockChanged = !bytes.Equal(lockBefore, lockAfter)
	return setup, nil
}

// takesOver reports a kind whose folder holds one row, which --take-over can
// carry.
func takesOver(kind wfdir.Kind) bool {
	switch kind.Name {
	case wfdir.KindWorkflow, wfdir.KindDataApp, wfdir.KindModule:
		return true
	}
	return false
}

// takeOverPrecheck refuses a --take-over the server would refuse for want of
// what only the folder knows, before anything is written: the kind, and the
// live version the folder is based on, which the server compares with the
// row's.
func takeOverPrecheck(f *folder) error {
	if !takesOver(f.Kind) {
		return fmt.Errorf("--take-over is for an app, workflow or module folder: %s folder holds other rows a takeover cannot carry", f.Kind.LabelWithArticle())
	}
	if f.headVersion() != "" {
		return nil
	}
	id, _ := f.Binding.ResourceID(f.Kind)
	return fmt.Errorf("--take-over needs the version of the live %s this folder is based on, and %s records none for stack %q (it was cloned without --stack, or from your open draft). Clone the live %s again with `%s clone %s <dir> --stack %s`, apply your change there and propose that folder with --take-over",
		f.Kind.Label, wfdir.LockName, f.Stack, f.Kind.Label, f.Kind.Command, orUnknown(id), f.Stack)
}

func printProposeSetups(out io.Writer, setups []proposeSetup) {
	var set []proposeSetup
	for _, s := range setups {
		if s.adopted {
			for _, from := range s.TookOverFrom {
				fmt.Fprintf(out, "Took the row over for %s (folder id %s) from %s, whose next deploy is now refused.\n", folderLabel(s.Folder), s.FolderID, from)
			}
			continue
		}
		set = append(set, s)
	}
	switch len(set) {
	case 0:
		return
	case 1:
		printProposeSetup(out, set[0])
	default:
		fmt.Fprintf(out, "Set up %d folders for change lists first, once:\n", len(set))
		lockChanged := false
		for _, s := range set {
			added := fmt.Sprintf("added folder id %s to its %s, which named stack %q (feature %s) already", s.FolderID, wfdir.ManifestName, s.Stack, s.FeatureID)
			if s.StackAdded {
				added = fmt.Sprintf("added stack %q (feature %s) and folder id %s to its %s", s.Stack, s.FeatureID, s.FolderID, wfdir.ManifestName)
			}
			fmt.Fprintf(out, "  %s: %s\n", s.Folder, added)
			lockChanged = lockChanged || s.lockChanged
		}
		if lockChanged {
			fmt.Fprintf(out, "Their %s and %s files changed: commit them (until then they are uncommitted edits).\n", wfdir.ManifestName, wfdir.LockName)
			return
		}
		fmt.Fprintf(out, "Their %s files changed: commit them (until then they are uncommitted edits).\n", wfdir.ManifestName)
	}
}

func folderLabel(rel string) string {
	if rel == "." {
		return "this folder"
	}
	return rel
}

func printProposeSetup(out io.Writer, s proposeSetup) {
	folder := folderLabel(s.Folder)
	fmt.Fprintf(out, "Set up %s for change lists first, once:\n", folder)
	if s.StackAdded {
		fmt.Fprintf(out, "  1. added stack %q (feature %s) to %s\n", s.Stack, s.FeatureID, wfdir.ManifestName)
	} else {
		fmt.Fprintf(out, "  1. stack %q (feature %s) was already in %s\n", s.Stack, s.FeatureID, wfdir.ManifestName)
	}
	fmt.Fprintf(out, "  2. adopted it on stack %q: folder id %s written to %s, %d %s claimed in Ronja\n",
		s.Stack, s.FolderID, wfdir.ManifestName, s.Claimed, plural(s.Claimed, "row"))
	for _, from := range s.TookOverFrom {
		fmt.Fprintf(out, "     taken over from %s, whose next deploy is now refused\n", from)
	}
	if s.lockChanged {
		fmt.Fprintf(out, "%s and %s changed: commit them (until then they are uncommitted edits).\n", wfdir.ManifestName, wfdir.LockName)
		return
	}
	fmt.Fprintf(out, "%s changed: commit it (until then it is an uncommitted edit).\n", wfdir.ManifestName)
}
