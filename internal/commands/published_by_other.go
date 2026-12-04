package commands

import (
	"cmp"
	"context"
	"fmt"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ronjatech/ronja-cli/internal/api"
	"github.com/ronjatech/ronja-cli/internal/wfdir"
)

// appHistory is a data app's version list, read at most once per push and
// only when asked, and each version's files, read at most once each. One list
// serves the head anchor (head) and the published-by-other check.
type appHistory struct {
	appID    string
	versions func() ([]api.DataApp, error)
	// me answers whose version is live only from a server that sends no
	// createdByCaller. See BL-dbc6.
	me func() (*api.Me, error)
	// files reads a version's files in the codec the folder's files are in,
	// so the two compare.
	files func(versionID string) (map[string]string, error)
}

func newAppHistory(ctx context.Context, client *api.Client, appID string, codec aliasCodec) *appHistory {
	read := map[string]map[string]string{}
	return &appHistory{
		appID:    appID,
		versions: sync.OnceValues(func() ([]api.DataApp, error) { return client.ListDataAppVersions(ctx, appID) }),
		me:       sync.OnceValues(func() (*api.Me, error) { return client.Me(ctx) }),
		files: func(versionID string) (map[string]string, error) {
			if files, ok := read[versionID]; ok {
				return files, nil
			}
			raw, err := client.ListDataAppFiles(ctx, versionID)
			if err != nil {
				return nil, fmt.Errorf("read the files of version %s: %w", versionID, err)
			}
			read[versionID] = appContentByPath(codec, raw)
			return read[versionID], nil
		},
	}
}

// head is a headReader for this app, answered from the one list.
func (h *appHistory) head(_ context.Context, resourceID string) (string, error) {
	if resourceID != h.appID {
		return "", fmt.Errorf("the version history read is of %s, not %s", h.appID, resourceID)
	}
	versions, err := h.versions()
	if err != nil {
		return "", err
	}
	return api.DataAppHead(h.appID, versions), nil
}

// lastSeen is where the version this folder last synced sits in a version
// list (newest first): every version before At is newer. At is the list's
// length when every listed version is newer.
type lastSeen struct {
	At int
	// ID is the version the folder records, "" when it records none or
	// recorded the app before it had a version.
	ID string
	// Unversioned: the folder last synced before the app had a version.
	Unversioned bool
	// Unrecorded: the folder records no version at all.
	Unrecorded bool
}

// folderLastSeen resolves the folder's last-seen version: the lock's head,
// then the local seenVersionID, then, for a state file older than both, the
// baseline's legs (baselineSeen).
//
// The lock wins, and a lock version not in the list counts as older than it:
// an older commit checked out under newer local state must not read the
// versions in between as seen.
func folderLastSeen(f *folder, appID string, versions []api.DataApp, draft *api.DataApp) lastSeen {
	for _, recorded := range []string{f.headVersion(), f.seenVersion()} {
		switch recorded {
		case "":
			continue
		case appID:
			return lastSeen{At: len(versions), Unversioned: true}
		}
		if i := slices.IndexFunc(versions, func(v api.DataApp) bool { return v.ID == recorded }); i >= 0 {
			return lastSeen{At: i, ID: recorded}
		}
		return lastSeen{At: len(versions), ID: recorded}
	}
	if i := baselineSeen(f, appID, versions, draft); i >= 0 {
		return lastSeen{At: i, ID: versions[i].ID}
	}
	return lastSeen{At: len(versions), Unrecorded: true}
}

// seenVersion is the local record of the folder's last-seen version.
func (f *folder) seenVersion() string {
	if baseline := f.State.For(f.Baseline()); baseline != nil {
		return baseline.SeenVersionID
	}
	return ""
}

// baselineSeen is the index in versions of the version the folder's baseline
// last synced, -1 when it says nothing. Only a state file written before
// seenVersionID asks it.
//
// A baseline of the live app is held to its time, which RFC3339 truncates to
// the second, so a version committed within that second counts as seen. A
// baseline of a draft is not: the draft's files are the version it was opened
// from plus the folder's own pushes, so its time says nothing about versions
// published in between. That version is the open draft's base when the
// baseline is of that draft and the base names a version; otherwise nothing.
func baselineSeen(f *folder, appID string, versions []api.DataApp, draft *api.DataApp) int {
	baseline := f.State.For(f.Baseline())
	if baseline == nil {
		return -1
	}
	if baseline.SourceID != "" && baseline.SourceID != appID {
		if draft == nil || draft.ID != baseline.SourceID || draft.BaseVersionID == "" || draft.BaseVersionID == appID {
			return -1
		}
		return slices.IndexFunc(versions, func(v api.DataApp) bool { return v.ID == draft.BaseVersionID })
	}
	at, ok := baselineSyncedAt(baseline)
	if !ok {
		return -1
	}
	return slices.IndexFunc(versions, func(v api.DataApp) bool {
		return v.CommittedAt != nil && !v.CommittedAt.Truncate(time.Second).After(at)
	})
}

// baselineSyncedAt is the time of a local baseline.
func baselineSyncedAt(baseline *wfdir.InstanceState) (time.Time, bool) {
	if baseline.BaselineUpdatedAt == "" {
		return time.Time{}, false
	}
	at, err := time.Parse(time.RFC3339, baseline.BaselineUpdatedAt)
	return at, err == nil
}

// appField is one of a data app's settings a push writes, which the
// published-by-other check treats as a path of its own.
type appField struct {
	name string
	// of is the field's value on a row, comparable between two versions.
	of func(row *api.DataApp) string
	// holds reports whether m declares the field, and whether row holds what
	// it declares.
	holds func(f *folder, m *wfdir.Manifest, row *api.DataApp) (declared, holds bool)
}

// appFields are the fields runAppPush writes: the title, each setting
// appSettingsPatch writes, and each allowlist of the access block.
var appFields = func() []appField {
	fields := []appField{
		{name: "title", of: func(r *api.DataApp) string { return strings.TrimSpace(r.Name) },
			holds: func(_ *folder, m *wfdir.Manifest, r *api.DataApp) (bool, bool) {
				return m.Title != "", sameName(m.Title, r.Name)
			}},
		{name: "description", of: func(r *api.DataApp) string { return r.Description },
			holds: func(_ *folder, m *wfdir.Manifest, r *api.DataApp) (bool, bool) {
				return m.Description != nil, m.Description != nil && *m.Description == r.Description
			}},
		{name: "server-side data only", of: func(r *api.DataApp) string { return strconv.FormatBool(r.ServerDataOnly) },
			holds: func(_ *folder, m *wfdir.Manifest, r *api.DataApp) (bool, bool) {
				return m.ServerDataOnly != nil, m.ServerDataOnly != nil && *m.ServerDataOnly == r.ServerDataOnly
			}},
		{name: "Folders", of: func(r *api.DataApp) string {
			keys := make([]string, 0, len(r.AllowedFolders))
			for _, e := range r.AllowedFolders {
				keys = append(keys, e.FolderID+"\x00"+e.Role)
			}
			slices.Sort(keys)
			return strings.Join(keys, "\n")
		}, holds: func(_ *folder, m *wfdir.Manifest, r *api.DataApp) (bool, bool) {
			return m.AllowedFolders != nil, m.AllowedFolders != nil && sameFolderList(*m.AllowedFolders, r.AllowedFolders)
		}},
	}
	for i, slot := range accessSlots(api.DataAppAccess{}) {
		name := slot.Label + " allowlist"
		if slot.Label == "capability" {
			name = "capabilities"
		}
		fields = append(fields, appField{name: name,
			of: func(r *api.DataApp) string { return strings.Join(accessSlots(r.DataAppAccess)[i].IDs, "\n") },
			holds: func(f *folder, m *wfdir.Manifest, r *api.DataApp) (bool, bool) {
				if !m.ManagesAccess() {
					return false, false
				}
				return true, slices.Equal(accessSlots(f.Codec.accessToWire(m.DeclaredAccess()))[i].IDs, accessSlots(r.DataAppAccess)[i].IDs)
			}})
	}
	return fields
}()

// undone is what a push of this folder would change on the live app: the
// files whose content differs (added and deleted included), and the declared
// fields live does not hold.
type undone struct {
	files  map[string]bool
	fields map[string]bool
}

func folderUndoes(f *folder, live *api.DataApp, liveFiles, local map[string]string) undone {
	u := undone{files: map[string]bool{}, fields: map[string]bool{}}
	for path, content := range local {
		if remote, ok := liveFiles[path]; !ok || remote != content {
			u.files[path] = true
		}
	}
	for path := range liveFiles {
		if _, ok := local[path]; !ok {
			u.files[path] = true
		}
	}
	for _, field := range appFields {
		if declared, holds := field.holds(f, f.Manifest, live); declared && !holds {
			u.fields[field.name] = true
		}
	}
	return u
}

// otherPublish is a version someone other than the caller published since
// this folder last synced, which the push would undo.
type otherPublish struct {
	App     string
	Version api.DataApp
	// Paths are the files and fields it changed that the push would change
	// back.
	Paths []string
	Seen  lastSeen
	// DraftBefore: the caller's open draft was opened before the live
	// version, so continuing from theirs starts with discarding it.
	DraftBefore bool
}

// publishedByOther answers the newest version, newer than the one this folder
// last synced and published by someone other than the caller, that changed a
// file or field against the version before it which this folder differs from
// live on, and the head the answer was read at. A path holding exactly what
// this folder proposed (wfdir.LoadProposals) is the folder's own and excuses
// nothing. The oldest listed version has no predecessor, so all of its files
// and fields count.
//
// Live is always the live app, never the caller's draft. Versions are walked
// newest first and each one's files are read only when a file is in
// question, so the check costs the version list and, when someone else
// published, the files of the versions it reaches.
func (h *appHistory) publishedByOther(f *folder, app string, live *api.DataApp, liveFiles func() (map[string]string, error), local map[string]string, draft *api.DataApp) (*otherPublish, string, error) {
	versions, err := h.versions()
	if err != nil {
		return nil, "", fmt.Errorf("read the version history of %s: %w", h.appID, err)
	}
	head := api.DataAppHead(h.appID, versions)
	seen := folderLastSeen(f, h.appID, versions, draft)
	var counted []int
	for i := range seen.At {
		mine, err := h.callerPublished(versions[i])
		if err != nil {
			return nil, "", err
		}
		if !mine {
			counted = append(counted, i)
		}
	}
	if len(counted) == 0 {
		return nil, head, nil
	}
	lf, err := liveFiles()
	if err != nil {
		return nil, "", err
	}
	differs := folderUndoes(f, live, lf, local)
	if len(differs.files) == 0 && len(differs.fields) == 0 {
		return nil, head, nil
	}
	proposals := wfdir.LoadProposals(f.Root, f.Key)
	for _, i := range counted {
		paths, err := h.undoneBy(f, versions, i, differs, proposals)
		if err != nil {
			return nil, "", err
		}
		if len(paths) > 0 {
			return &otherPublish{App: app, Version: versions[i], Paths: paths, Seen: seen,
				DraftBefore: draft != nil && draft.ParentDataAppID != "" && draft.BaseVersionID != head}, head, nil
		}
	}
	return nil, head, nil
}

// undoneBy is what versions[i] changed against the version before it that
// the push would change back, less what this folder proposed.
func (h *appHistory) undoneBy(f *folder, versions []api.DataApp, i int, differs undone, proposals []wfdir.Proposal) ([]string, error) {
	v := &versions[i]
	var before *api.DataApp
	if i+1 < len(versions) {
		before = &versions[i+1]
	}
	var out []string
	for _, field := range appFields {
		if !differs.fields[field.name] || (before != nil && field.of(before) == field.of(v)) {
			continue
		}
		if slices.ContainsFunc(proposals, func(p wfdir.Proposal) bool {
			m := p.ParsedManifest()
			if m == nil {
				return false
			}
			declared, holds := field.holds(f, m, v)
			return declared && holds
		}) {
			continue
		}
		out = append(out, field.name)
	}
	if len(differs.files) > 0 {
		files, err := h.files(v.ID)
		if err != nil {
			return nil, err
		}
		var beforeFiles map[string]string
		if before != nil {
			if beforeFiles, err = h.files(before.ID); err != nil {
				return nil, err
			}
		}
		for path := range differs.files {
			now, has := files[path]
			if before == nil && !has {
				continue
			}
			if was, had := beforeFiles[path]; before != nil && has == had && now == was {
				continue
			}
			if slices.ContainsFunc(proposals, func(p wfdir.Proposal) bool {
				hash, proposed := p.Files[path]
				if has {
					return proposed && hash == contentHash(now)
				}
				return len(p.Files) > 0 && !proposed
			}) {
				continue
			}
			out = append(out, path)
		}
	}
	sort.Strings(out)
	return out, nil
}

// callerPublished reports that the signed-in credential published v.
func (h *appHistory) callerPublished(v api.DataApp) (bool, error) {
	if v.CreatedByCaller != nil {
		return *v.CreatedByCaller, nil
	}
	// A server older than createdByCaller. See BL-dbc6.
	me, err := h.me()
	if err != nil {
		return false, fmt.Errorf("read who is signed in, which decides whether version %s of %s is yours: %w", v.ID, h.appID, err)
	}
	return v.CreatedBy == me.User.ID, nil
}

// publisher names who published the version. The versions route names
// people of this organization only, so an id it leaves unnamed is a token's
// or a departed person's.
func (o *otherPublish) publisher() string {
	switch {
	case o.Version.CreatedByName != "":
		return o.Version.CreatedByName
	case o.Version.CreatedBy != "":
		return "a token, or a person no longer in this organization (" + o.Version.CreatedBy + ")"
	}
	return "someone"
}

func (o *otherPublish) publishedOn() string {
	if o.Version.CommittedAt == nil {
		return "an unknown date"
	}
	return o.Version.CommittedAt.UTC().Format(time.DateOnly)
}

// publishedByOtherRefusal is the push's refusal of a folder another person has
// published past. Typed so `--json` and `sync apply` report it by name.
type publishedByOtherRefusal struct {
	error
	Other otherPublish
}

func (r publishedByOtherRefusal) Unwrap() error { return r.error }

// changeListDeployEnv is set to "1" by a change list's deploy (echangelist),
// whose `sync apply` has no flag to offer: it chooses the refusal's words and
// no decision.
const changeListDeployEnv = "RONJA_CHANGE_LIST_DEPLOY"

// changeListRefusal is the refusal's wording for a change list, which never
// overwrites a version published since it was planned.
func changeListRefusal(other *otherPublish) error {
	//nolint:staticcheck // ST1005: a change list's failure shows the sentence whole.
	return publishedByOtherRefusal{fmt.Errorf("%s was published by %s on %s after this change list was planned: it never overwrites a version published since. Pull, re-apply and propose again.",
		other.App, other.publisher(), other.publishedOn()), *other}
}

// continueFromTheirs is the way to continue from someone else's version: a
// pull for a folder that can pull, otherwise a clone into a new folder, after
// discarding a draft opened before their version. A stack folder's lock is
// committed with the pulled files, or the next checkout reads their version
// as unseen again.
func continueFromTheirs(f *folder, draftBefore bool, again string) string {
	steps := fmt.Sprintf("`%s pull`, re-apply your work", f.Kind.Command)
	if f.Manifest != nil && f.adoptedHere() {
		steps += fmt.Sprintf(", commit the pulled files with %s", wfdir.LockName)
	} else {
		steps = fmt.Sprintf("`%s clone %s <new folder>`, re-apply your work there", f.Kind.Command, cmp.Or(f.Binding.DataAppID, "<id>"))
	}
	if draftBefore {
		steps = fmt.Sprintf("`%s discard`, then %s", f.Kind.Command, steps)
	}
	return steps + ", " + again
}

// refusePublishedByOther words the refusal for the command asking.
func refusePublishedByOther(f *folder, other *otherPublish, ask driftAsk) error {
	if ask.apply && (planningProposal || os.Getenv(changeListDeployEnv) == "1") {
		return changeListRefusal(other)
	}
	since := "after this folder last synced (version " + other.Seen.ID + ")"
	switch {
	case other.Seen.Unversioned:
		since = "after this folder last synced, before the app had a version"
	case other.Seen.Unrecorded:
		since = "and this folder records no version it last synced"
		if f.Stack == "" {
			since += " (`ronja sync adopt --stack <name>` gives it a committed record)"
		}
	}
	again := "push"
	takeOver := fmt.Sprintf("`%s push --take-over`, then `%s publish`", f.Kind.Command, f.Kind.Command)
	if ask.apply {
		again = "apply again"
		takeOver = fmt.Sprintf("run `%s push --take-over` and `%s publish` in this folder", f.Kind.Command, f.Kind.Command)
	}
	var paths strings.Builder
	for _, p := range other.Paths {
		paths.WriteString("    " + p + "\n")
	}
	//nolint:staticcheck // ST1005: the refusal ends on its last way on, a sentence.
	return publishedByOtherRefusal{fmt.Errorf("%s was published by %s on %s (version %s), %s. Pushing would undo their changes to:\n%s  To continue from their version: %s.\n  To replace their version with this folder on purpose: %s.",
		other.App, other.publisher(), other.publishedOn(), other.Version.ID, since, paths.String(), continueFromTheirs(f, other.DraftBefore, again), takeOver), *other}
}

// publishGuard asks publishedByOther once per push, and refuses, or under
// --take-over notes, a version someone else published that the push would
// undo. A nil history asks nothing.
type publishGuard struct {
	history  *appHistory
	takeOver bool
	asked    bool
	err      error
	// seen is the head a passing check read: the folder's last-seen version
	// once the push lands (recordSeen).
	seen string
}

// check asks the guard of a push writing local over live. liveFiles reads the
// live app's files, only when someone else published since. draft is the
// caller's open draft, nil when none is open.
func (g *publishGuard) check(f *folder, live *api.DataApp, liveFiles func() (map[string]string, error), local map[string]string, draft *api.DataApp, ask driftAsk) error {
	if g == nil || g.history == nil || live == nil {
		return nil
	}
	if g.asked {
		return g.err
	}
	g.asked = true
	other, head, err := g.history.publishedByOther(f, cmp.Or(live.Name, f.Binding.DataAppID), live, liveFiles, local, draft)
	switch {
	case err != nil && g.takeOver:
		fmt.Fprintf(os.Stderr, "  Note: --take-over — could not tell whose version is live (%v); replacing it.\n", err)
		return nil
	case err != nil:
		// A refusal rather than an unanswered request: the check was not
		// made, so the push does not go on.
		again := "Push again"
		if ask.apply {
			again = "Apply again; for a change list, approve a new proposal"
		}
		g.err = fmt.Errorf("could not read the version history of %s (%v), so nothing here shows whether this push would undo a version someone else published.\n  %s",
			g.history.appID, err, again)
		return g.err
	case other != nil && !g.takeOver:
		g.err = refusePublishedByOther(f, other, ask)
		return g.err
	case other != nil:
		noteTakingOver(f, other)
	}
	g.seen = head
	return nil
}

// recordSeen records the head a passing check read as the folder's last-seen
// version, once the push has landed.
func (g *publishGuard) recordSeen(f *folder) error {
	if g == nil || g.seen == "" {
		return nil
	}
	baseline := f.State.For(f.Baseline())
	if baseline == nil || baseline.SeenVersionID == g.seen {
		return nil
	}
	baseline.SeenVersionID = g.seen
	return wfdir.SaveState(f.Root, f.State)
}

// noteTakingOver says whose version --take-over replaces. A stack folder's
// lock records the version only once it is published and committed, so a
// fresh checkout would read theirs as unseen again until then.
func noteTakingOver(f *folder, other *otherPublish) {
	fmt.Fprintf(os.Stderr, "  Note: --take-over — replacing version %s, published by %s on %s.\n",
		other.Version.ID, other.publisher(), other.publishedOn())
	if f.Stack != "" {
		fmt.Fprintf(os.Stderr, "  After `%s publish`, commit %s so the next checkout knows this folder holds the version that publish makes.\n",
			f.Kind.Command, wfdir.LockName)
	}
}

// draftEditedElsewhere reports that the caller's draft holds edits this
// folder does not: it differs from both the local files and the version it
// was opened from. A base the list does not name (an older server's app id,
// or a version past the list) cannot be compared, and counts as edited.
func (h *appHistory) draftEditedElsewhere(ctx context.Context, client *api.Client, f *folder, draft *api.DataApp, local map[string]string) (bool, error) {
	raw, err := client.ListDataAppFiles(ctx, draft.ID)
	if err != nil {
		return false, fmt.Errorf("read the files of your draft %s: %w", draft.ID, err)
	}
	draftFiles := appContentByPath(f.Codec, raw)
	if appRowHoldsFolder(f, draft, draftFiles, local) {
		return false, nil
	}
	versions, err := h.versions()
	if err != nil {
		return false, fmt.Errorf("read the version history of %s: %w", h.appID, err)
	}
	i := slices.IndexFunc(versions, func(v api.DataApp) bool { return v.ID == draft.BaseVersionID })
	if i < 0 {
		return true, nil
	}
	baseFiles, err := h.files(versions[i].ID)
	if err != nil {
		return false, err
	}
	return !appDraftCopiesLive(&versions[i], draft, baseFiles, draftFiles), nil
}

// refuseTakeOverOverEdits is --take-over's refusal of a draft holding edits
// made outside this folder.
func refuseTakeOverOverEdits(f *folder, draft *api.DataApp) error {
	return fmt.Errorf("your draft %s holds changes made outside this folder (in the web app or a chat) since it was opened from version %s, and --take-over would throw them away.\n  Take them into this folder first, or run `%s discard` to throw them away, then push --take-over again",
		draft.ID, draft.BaseVersionID, f.Kind.Command)
}

// keptCheckout is a refusal whose freshly checked-out draft was kept because
// nothing could tell it from an edit, so a later publish would publish it.
func keptCheckout(refusal error, draftID string, why error) error {
	return fmt.Errorf("%w\n  The draft %s this push checked out was kept, because %v to tell it from an edit: run `ronja app discard` unless you mean to publish it",
		refusal, draftID, why)
}

// report is the --json shape of the refusal.
func (r publishedByOtherRefusal) report(f *folder) *appPushResult {
	return &appPushResult{
		DataAppID: f.Binding.DataAppID, Target: describeTarget(f.Resolved), Pushed: []string{}, Deleted: []string{},
		Error: r.Error(), Refusal: syncReasonPublishedByOther,
		PublishedBy: cmp.Or(r.Other.Version.CreatedByName, r.Other.Version.CreatedBy), VersionID: r.Other.Version.ID, PublishedAt: r.Other.Version.CommittedAt,
	}
}
