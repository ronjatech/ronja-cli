package commands

import (
	"context"
	"fmt"
	"os"
	"slices"

	"github.com/ronjatech/ronja-cli/internal/api"
	"github.com/ronjatech/ronja-cli/internal/taglist"
	"github.com/ronjatech/ronja-cli/internal/wfdir"
)

// The `tags` list of a repository file: a metric's, a workflow's or data app's
// ronja.json, an automation's or Agent's file, a table file under tables/.
// Tags are NOT drafted: one PATCH on the live resource, a pass independent of
// the resource's own write in both directions. The rules (the folder asserts
// its names, following recorded tag ids) are in cli/README.md → "Tags"; push
// and status share planTags.

// Per-file tag outcomes, the --json `tags.outcome` values.
const (
	tagOutcomeApplied         = "applied"
	tagOutcomeUnchanged       = "unchanged"
	tagOutcomeSkippedArchived = "skipped_archived"
	// tagOutcomeWaiting is a resource a push cannot tag yet: a workflow or data
	// app that is not live (tagsWaitReason), or a table this push did not
	// create.
	tagOutcomeWaiting = "waiting"
	// tagOutcomeFailed makes the push exit non-zero so neither CI nor `sync
	// apply` reads the tag change as deployed. A failed write is never recorded
	// (a colleague's push may succeed); a file naming a tag removed in Ronja
	// (tagResult.drifted) is failed too, after its other changes are written
	// and recorded.
	tagOutcomeFailed = "failed"
)

// Status tag states, the --json `tags.state` values of `pipeline status`.
const (
	tagStateInPlace         = "in_place"
	tagStatePending         = "pending"
	tagStateSkippedArchived = "skipped_archived"
	// tagStateUnread is a failed read: "could not look" is not "nothing to
	// do", so the tree verdict counts it as unchecked.
	tagStateUnread = "unread"
	// tagStateWaiting is a workflow or data app that is not live, whose listed
	// tags wait for it to be (tagsWaitReason).
	tagStateWaiting = "waiting"
	// tagStateDrifted is a file naming a tag removed in Ronja since the folder
	// last pushed (tagPlan.Drifted): a change made in Ronja, read as drift.
	// Add and Remove still say what else a push would change.
	tagStateDrifted = "drifted"
)

// olderServerTagReason answers a 404 or 405 from the tag route.
const olderServerTagReason = "this organization's Ronja doesn't have tag support yet — push again after it's updated"

// tagResult is nil for a file with no `tags` key.
type tagResult struct {
	Outcome string `json:"outcome"`
	Reason  string `json:"reason,omitempty"`
	// Added and Removed are tag NAMES, as the server spells them now.
	Added   []string `json:"added,omitempty"`
	Removed []string `json:"removed,omitempty"`
	// Created is a HINT for the typo note, never read by anything else.
	Created     []string `json:"created,omitempty"`
	AlreadyGone []string `json:"unmatchedRemoves,omitempty"`
	Renamed     []string `json:"renamed,omitempty"`
	// noun names the resource in the printed lines ("metric", "workflow", …).
	noun string
	// cause is set when a `failed` write got no answer and may have landed,
	// which `sync apply` reports as unknown rather than refused.
	cause error
	// drifted is the names a `failed` push left off because they were removed
	// in Ronja; Added and Removed are what it wrote beside them.
	drifted []string
}

func (r *tagResult) failed() bool { return r != nil && r.Outcome == tagOutcomeFailed }

// tagsSettled is a list that changed nothing and needs nothing: an up-to-date
// resource whose tags changed (or failed to) is not up to date, since `sync
// apply` reads upToDate to decide whether anything was deployed.
func tagsSettled(r *tagResult) bool {
	return r == nil || (r.Outcome != tagOutcomeApplied && r.Outcome != tagOutcomeFailed)
}

type tagStatus struct {
	State   string   `json:"state"`
	Add     []string `json:"add,omitempty"`
	Remove  []string `json:"remove,omitempty"`
	Drifted []string `json:"drifted,omitempty"`
	Renamed []string `json:"renamed,omitempty"`
	Reason  string   `json:"reason,omitempty"`
}

// taggedFile is one file's `tags` list and the live resource it is written on.
type taggedFile struct {
	// Path is the file that lists the tags, which every message names.
	Path string
	// Tags is nil for a file with no key: nothing is read or sent.
	Tags taglist.List
	// Kind is the tag route's target kind (api.TagTarget*), Noun the resource
	// as a reader names it.
	Kind string
	Noun string
	ID   string
}

// tagRecord is the file's record (wfdir.LockMetric.TagsApplied) for the row it
// is reconciled on, and where to write the next one.
type tagRecord struct {
	Applied []wfdir.AppliedTag
	Set     func([]wfdir.AppliedTag)
	// unrecordedNoted is non-nil for a record kept in git-ignored local state,
	// which another checkout of the folder lacks, and true once a push has said
	// it found none.
	unrecordedNoted *bool
}

// tagRecordOf is a folder file's record for row id: the lock on a named stack,
// the local baseline otherwise (an automation folder with no stack refuses a
// list: refuseTagsWithNoStack). Set saves at once: the tag write already happened,
// and a record lost would leave the next push unable to remove.
func (f *folder) tagRecordOf(path, id string) tagRecord {
	if f.Stack != "" {
		return tagRecord{Applied: f.Lock.TagsApplied(f.Stack, f.Kind, path, id), Set: func(applied []wfdir.AppliedTag) {
			f.Lock.SetTagsApplied(f.Stack, f.Kind, path, id, applied)
			f.saveTagRecord()
		}}
	}
	inst := f.State.For(f.Baseline())
	return tagRecord{Applied: inst.TagsApplied(f.Kind, path, id), Set: func(applied []wfdir.AppliedTag) {
		inst.SetTagsApplied(f.Kind, path, id, applied)
		f.saveTagRecord()
	}, unrecordedNoted: &f.tagsUnrecordedNoted}
}

func (f *folder) saveTagRecord() {
	if err := f.saveBaseline(); err != nil {
		fmt.Fprintf(os.Stderr, "  Note: could not record the tags this push applied (%v) — the next push only adds, and removes nothing.\n", err)
	}
}

// tagRecordOf is the pipeline's record, on the lock/baseline fork every
// liveHashes answer takes; the pipeline push saves it with the rest.
func (h liveHashes) tagRecordOf(path, id string) tagRecord {
	if h.stack != "" {
		return tagRecord{Applied: h.lock.TagsApplied(h.stack, wfdir.PipelineKind, path, id), Set: func(applied []wfdir.AppliedTag) {
			h.lock.SetTagsApplied(h.stack, wfdir.PipelineKind, path, id, applied)
		}}
	}
	return tagRecord{Applied: h.inst.TagsApplied(wfdir.PipelineKind, path, id), Set: func(applied []wfdir.AppliedTag) {
		h.inst.SetTagsApplied(wfdir.PipelineKind, path, id, applied)
	}, unrecordedNoted: h.tagsNoted}
}

type tagPlan struct {
	// Adds are FILE names no live tag matches and no recorded id covers.
	Adds []string
	// RemoveIDs are RECORDED tags still on the resource whose recorded name and
	// current name are both absent from the file.
	RemoveIDs   []string
	removeNames map[string]string
	Renamed     []string
	// Drifted are FILE names whose recorded tag is gone from the resource and
	// that no live tag matches: removed in Ronja since the last push (or the
	// tag deleted). Never sent: a push never undoes a change made in Ronja.
	Drifted []string
}

func (p tagPlan) pending() bool { return len(p.Adds) > 0 || len(p.RemoveIDs) > 0 }

func (p tagPlan) removeNamesList() []string {
	out := make([]string, 0, len(p.RemoveIDs))
	for _, id := range p.RemoveIDs {
		out = append(out, p.removeNames[id])
	}
	return out
}

// planTags is the one predicate push and status share. A recorded id is
// removed only when NO recorded entry for it is named in the file, by recorded
// or current name — asked across every entry, since one id can be recorded
// twice (a renamed tag's old and new name). An unrecorded tag is never removed,
// and a recorded one gone from the resource is never added back.
func planTags(fileTags []string, live []api.Tag, applied []wfdir.AppliedTag) tagPlan {
	liveByID := make(map[string]api.Tag, len(live))
	liveByName := make(map[string]api.Tag, len(live))
	for _, tag := range live {
		liveByID[tag.ID] = tag
		liveByName[taglist.Fold(tag.Name)] = tag
	}
	inFile := make(map[string]bool, len(fileTags))
	for _, name := range fileTags {
		inFile[taglist.Fold(name)] = true
	}

	plan := tagPlan{removeNames: map[string]string{}}
	for _, name := range fileTags {
		fold := taglist.Fold(name)
		if _, on := liveByName[fold]; on {
			continue
		}
		if coveringRecord(applied, liveByID, fold) != nil {
			continue
		}
		if recordedUnder(applied, fold) != nil {
			plan.Drifted = append(plan.Drifted, name)
			continue
		}
		// Unrecorded, so a tag removed after a change list proposed it is added
		// back at the deploy. See BL-f344.
		plan.Adds = append(plan.Adds, name)
	}
	asserted := make(map[string]bool, len(applied))
	for _, entry := range applied {
		tag, on := liveByID[entry.ID]
		if !on {
			continue
		}
		recordedFold, currentFold := taglist.Fold(entry.Name), taglist.Fold(tag.Name)
		if inFile[recordedFold] || inFile[currentFold] {
			asserted[entry.ID] = true
		}
		if inFile[recordedFold] && currentFold != recordedFold {
			plan.Renamed = append(plan.Renamed, entry.Name+" → "+tag.Name)
		}
	}
	for _, entry := range applied {
		tag, on := liveByID[entry.ID]
		if !on || asserted[entry.ID] {
			continue
		}
		if _, planned := plan.removeNames[entry.ID]; planned {
			continue
		}
		plan.RemoveIDs = append(plan.RemoveIDs, entry.ID)
		plan.removeNames[entry.ID] = tag.Name
	}
	return plan
}

// recordedUnder is the first entry recorded under a name, live or not.
func recordedUnder(applied []wfdir.AppliedTag, fold string) *wfdir.AppliedTag {
	for i := range applied {
		if taglist.Fold(applied[i].Name) == fold {
			return &applied[i]
		}
	}
	return nil
}

func coveringRecord(applied []wfdir.AppliedTag, liveByID map[string]api.Tag, fold string) *wfdir.AppliedTag {
	for i := range applied {
		if taglist.Fold(applied[i].Name) != fold {
			continue
		}
		if _, on := liveByID[applied[i].ID]; on {
			return &applied[i]
		}
	}
	return nil
}

// appliedAfter keeps a name satisfied only through a renamed tag under its
// PRIOR (old) entry: recording the new name would make the next push re-mint
// the old one. A drifted name keeps its entry too, so the next push still
// reads it as removed in Ronja, until the name leaves the file.
func appliedAfter(fileTags []string, live []api.Tag, prior []wfdir.AppliedTag) []wfdir.AppliedTag {
	liveByID := make(map[string]api.Tag, len(live))
	liveByName := make(map[string]api.Tag, len(live))
	for _, tag := range live {
		liveByID[tag.ID] = tag
		liveByName[taglist.Fold(tag.Name)] = tag
	}
	out := make([]wfdir.AppliedTag, 0, len(fileTags))
	for _, name := range fileTags {
		fold := taglist.Fold(name)
		if tag, on := liveByName[fold]; on {
			out = append(out, wfdir.AppliedTag{ID: tag.ID, Name: tag.Name})
			continue
		}
		entry := coveringRecord(prior, liveByID, fold)
		if entry == nil {
			entry = recordedUnder(prior, fold)
		}
		if entry != nil {
			out = append(out, wfdir.AppliedTag{ID: entry.ID, Name: entry.Name})
		}
	}
	return out
}

// reconcileTags writes a file's list onto the live resource: it reads the
// resource's tags, plans against the file's record, and sends one PATCH of
// names to add and recorded ids to remove. A failure is reported, never
// recorded, and never stops the resource's own push.
func reconcileTags(ctx context.Context, client *api.Client, file taggedFile, record tagRecord) *tagResult {
	if file.Tags == nil || file.ID == "" {
		return nil
	}
	fileTags := file.Tags.Names()
	if len(fileTags) == 0 && len(record.Applied) == 0 {
		return &tagResult{Outcome: tagOutcomeUnchanged, noun: file.Noun}
	}
	if noted := record.unrecordedNoted; noted != nil && !*noted && len(record.Applied) == 0 {
		*noted = true
		fmt.Fprintf(os.Stderr, "  Note: this folder names no stack, so the tags its lists applied are recorded only in local state, kept out of git, and this checkout has no record for %s: this push can only add tags, and a name deleted from a list elsewhere is not removed. Name a stack with --stack <name> to record them in the committed lock.\n", file.Path)
	}
	fail := func(err error, reason string) *tagResult {
		fmt.Fprintf(os.Stderr, "  Note: %s — tags NOT applied (the next push tries again): %s\n", file.Path, reason)
		return &tagResult{Outcome: tagOutcomeFailed, Reason: reason, noun: file.Noun, cause: noAnswer(err)}
	}
	// A Ctrl-C stops quietly: a "tags NOT applied" note per remaining file
	// would describe the interrupt, not the files.
	interrupted := func() *tagResult {
		return &tagResult{Outcome: tagOutcomeFailed, Reason: interruptedMessage, noun: file.Noun}
	}

	// On tag_overlap (an add naming a tag this PATCH removes by id, so a rename
	// raced the read), re-read and re-plan ONCE; a repeat is `failed`.
	var plan tagPlan
	var result *api.PatchTagsResult
	for attempt := 0; ; attempt++ {
		if ctx.Err() != nil {
			return interrupted()
		}
		current, err := client.ListTags(ctx, file.Kind, file.ID)
		if err != nil && ctx.Err() != nil {
			return interrupted()
		}
		if err != nil {
			return fail(err, tagErrorReason(err, "read", file.Noun))
		}
		plan = planTags(fileTags, current, record.Applied)
		if !plan.pending() {
			record.Set(appliedAfter(fileTags, current, record.Applied))
			return withDrift(&tagResult{Outcome: tagOutcomeUnchanged, Renamed: plan.Renamed, noun: file.Noun}, file, plan)
		}
		if reason := overTagLimit(file, current, plan); reason != "" {
			return fail(nil, reason)
		}
		result, err = client.PatchTags(ctx, file.Kind, file.ID, api.PatchTagsInput{Add: plan.Adds, RemoveIDs: plan.RemoveIDs})
		if err == nil {
			break
		}
		if ctx.Err() != nil {
			// Aborted mid-request: whether it landed is unknown, so the record is
			// left as it was and the next push re-plans.
			res := interrupted()
			res.cause = err
			return res
		}
		if attempt == 0 && api.StatusOf(err) == 400 && api.WireCodeOf(err) == api.TagOverlapCode {
			continue
		}
		return fail(err, tagErrorReason(err, "write", file.Noun))
	}
	record.Set(appliedAfter(fileTags, result.Tags, record.Applied))
	out := &tagResult{
		Outcome: tagOutcomeApplied,
		Added:   result.Added,
		Removed: result.Removed,
		Created: result.Created,
		Renamed: plan.Renamed,
		noun:    file.Noun,
	}
	// The server echoes each unmatched id trimmed; the ids sent are its own.
	for _, id := range result.UnmatchedRemoves {
		name := plan.removeNames[id]
		if name == "" {
			name = id
		}
		out.AlreadyGone = append(out.AlreadyGone, name)
	}
	if len(out.Added) == 0 && len(out.Removed) == 0 {
		// A concurrent edit got there first.
		out.Outcome = tagOutcomeUnchanged
	}
	return withDrift(out, file, plan)
}

// withDrift fails a result whose file names a tag removed in Ronja: what else
// the push wrote stands, and the error names the file.
func withDrift(out *tagResult, file taggedFile, plan tagPlan) *tagResult {
	if len(plan.Drifted) == 0 {
		return out
	}
	out.Outcome, out.drifted = tagOutcomeFailed, plan.Drifted
	out.Reason = tagsDriftedReason(plan.Drifted, file.Noun)
	fmt.Fprintf(os.Stderr, "  Note: %s — %s\n", file.Path, out.Reason)
	return out
}

// recordHeldTags is a pull's tag pass: it writes nothing, and records the
// file's list where the resource already holds it, so the folder then reads as
// clean. A failed read records nothing: the next push only adds.
func recordHeldTags(ctx context.Context, client *api.Client, file taggedFile, record tagRecord) {
	if file.Tags == nil || file.ID == "" {
		return
	}
	current, err := client.ListTags(ctx, file.Kind, file.ID)
	if err != nil {
		return
	}
	names := file.Tags.Names()
	if !planTags(names, current, record.Applied).pending() {
		record.Set(appliedAfter(names, current, record.Applied))
	} else if settled := settledRecord(names, current, record.Applied); len(settled) != len(record.Applied) {
		record.Set(settled)
	}
}

// settledRecord is a record without the entries a pull settled: a tag gone
// from the resource whose name the file no longer lists. Kept, the entry would
// remove that tag the moment anyone put it back.
func settledRecord(fileTags []string, live []api.Tag, applied []wfdir.AppliedTag) []wfdir.AppliedTag {
	return slices.DeleteFunc(slices.Clone(applied), func(entry wfdir.AppliedTag) bool {
		fold := taglist.Fold(entry.Name)
		return !slices.ContainsFunc(live, func(tag api.Tag) bool { return tag.ID == entry.ID }) &&
			!slices.ContainsFunc(fileTags, func(name string) bool { return taglist.Fold(name) == fold })
	})
}

// tagsWaitReason is why a workflow's or data app's tags wait, or "" when they
// are written now. Only a live row is one a member can see, so a write on any
// other would be refused, and the rule is the same for everyone. publish names
// the command whose first publish writes them; "" says "its first publish".
func tagsWaitReason(noun, id, lifecycle, publish string) string {
	writer := "its first publish"
	if publish != "" {
		writer = "`" + publish + "`"
	}
	switch {
	case id == "" || lifecycle == api.LifecycleDraft:
		return fmt.Sprintf("the %s has never been published, and %s writes its tags", noun, writer)
	case lifecycle == api.LifecycleLive:
		return ""
	case lifecycle == api.LifecycleArchived:
		return fmt.Sprintf("the %s is archived, and its tags wait until it is live again", noun)
	case lifecycle == api.LifecycleProposed:
		return fmt.Sprintf("the %s is in review, and its tags wait until it is approved", noun)
	}
	return fmt.Sprintf("the %s is not live (%s), and its tags wait until it is", noun, api.DescribeLifecycle(lifecycle))
}

func tagsWait(id, lifecycle string) bool { return tagsWaitReason("", id, lifecycle, "") != "" }

// manifestTaggedFile is a workflow's or data app's ronja.json list on row id.
func manifestTaggedFile(f *folder, id string) taggedFile {
	kind, noun := api.TagTargetWorkflow, "workflow"
	if f.Kind.Name == wfdir.KindDataApp {
		kind, noun = api.TagTargetDataApp, "data app"
	}
	return taggedFile{Path: wfdir.ManifestName, Tags: f.Manifest.Tags, Kind: kind, Noun: noun, ID: id}
}

// --- metrics ------------------------------------------------------------------

func metricTaggedFile(file pipelineMetricFile, metricID string) taggedFile {
	return taggedFile{Path: file.Path, Tags: file.File.Tags, Kind: api.TagTargetTable, Noun: "metric", ID: metricID}
}

// reconcileMetricTags must run once the row is known to BE a metric and before
// every recipe step after the draft read (drift refusals, write, build, the
// up-to-date return), so none of those can skip it. `row` is nil only straight
// after a successful create; an ADOPTED name_taken row may be archived or hidden.
func reconcileMetricTags(ctx context.Context, client *api.Client, live liveHashes,
	file pipelineMetricFile, metricID string, row *api.Table) *tagResult {

	if file.File.Tags == nil || metricID == "" {
		return nil
	}
	return reconcileTableTags(ctx, client, metricTaggedFile(file, metricID), live.tagRecordOf(file.Path, metricID), row)
}

// reconcileTableTags reconciles a table's or metric's tags unless its row is
// archived or hidden: its owner hid it, so the folder leaves its tags alone.
func reconcileTableTags(ctx context.Context, client *api.Client, file taggedFile, record tagRecord, row *api.Table) *tagResult {
	if reason := archivedTagsReason(row, file.Noun); reason != "" {
		fmt.Fprintf(os.Stderr, "  Note: %s — %s, so its tags were left alone (an admin can tag it in the web app).\n", file.Path, reason)
		return &tagResult{Outcome: tagOutcomeSkippedArchived, Reason: reason, noun: file.Noun}
	}
	return reconcileTags(ctx, client, file, record)
}

func archivedTagsReason(row *api.Table, noun string) string {
	if row == nil || !(row.Archived || row.Hidden) {
		return ""
	}
	return "the " + noun + " is archived or hidden"
}
