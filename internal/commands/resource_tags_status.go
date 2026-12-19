package commands

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/ronjatech/ronja-cli/internal/api"
	"github.com/ronjatech/ronja-cli/internal/taglist"
	"github.com/ronjatech/ronja-cli/internal/wfdir"
)

// manifestTagStatus is reconcileLiveTags' status half, on the row the folder is
// bound to (its id and lifecycle).
func manifestTagStatus(ctx context.Context, client *api.Client, f *folder, id, lifecycle string) (*tagStatus, bool) {
	file := manifestTaggedFile(f, id)
	if file.Tags == nil {
		return nil, false
	}
	if reason := tagsWaitReason(file.Noun, id, lifecycle, ""); reason != "" {
		out, pending := tagStatusOf(ctx, client, file, tagRecord{}, false)
		if pending {
			out.State, out.Reason = tagStateWaiting, reason
		}
		return out, pending
	}
	return tagStatusOf(ctx, client, file, f.tagRecordOf(file.Path, id), true)
}

// tagsChange is a pending tag change as every status line and a proposal's
// plan name it: "tags: +Finance −Sales".
func tagsChange(t *tagStatus) string {
	return "tags: " + describeTagChange(t.Add, t.Remove) + t.notSent()
}

// notSent is why a pending change would not be sent (overTagLimit); a waiting
// status's Reason is why it waits instead.
func (t *tagStatus) notSent() string {
	if t.State == tagStateWaiting || t.Reason == "" {
		return ""
	}
	return " — not sent: " + t.Reason
}

// withTagsChange is a dry-run unit whose resource's tags a push would change:
// an unchanged unit becomes an update, and its Detail names the change, as the
// plan a proposal shows does. A failed read leaves it an update that says so.
func withTagsChange(u *syncApplyUnitReport, tags *tagStatus) {
	switch {
	case tags == nil:
	case tags.State == tagStateUnread:
		u.Action, u.Detail = string(applyActionUpdate), joinDetail(u.Detail, "not compared: its tags could not be read ("+tags.Reason+")")
	case tags.State == tagStatePending, tags.State == tagStateWaiting, tags.State == tagStateDrifted:
		if len(tags.Add) > 0 || len(tags.Remove) > 0 {
			u.tags = tagsChange(tags)
			if u.Action == string(applyActionUnchanged) {
				u.Action, u.Detail = string(applyActionUpdate), ""
			}
		}
		if len(tags.Drifted) > 0 {
			u.tags = joinDetail(u.tags, tagNames(tags.Drifted)+" removed in Ronja since the last push: left off")
		}
		u.Detail = joinDetail(u.Detail, u.tags)
	}
}

func joinDetail(detail, more string) string {
	if detail == "" || more == "" {
		return detail + more
	}
	return detail + "; " + more
}

// compareFolderTags is withTagsChange for a workflow's or data app's folder,
// on its bound row; false when its tags would change.
func compareFolderTags(ctx context.Context, f *folder, u *syncApplyUnitReport) bool {
	if f.Manifest.Tags == nil {
		return true
	}
	id, lifecycle, err := boundRowLifecycle(ctx, f)
	if err != nil {
		withTagsChange(u, &tagStatus{State: tagStateUnread, Reason: err.Error()})
		return false
	}
	tags, pending := manifestTagStatus(ctx, f.client(), f, id, lifecycle)
	withTagsChange(u, tags)
	return !pending && (tags == nil || tags.State != tagStateUnread)
}

// boundRowLifecycle is the id and lifecycle of the row a workflow or data app
// folder is bound to; empty for none.
func boundRowLifecycle(ctx context.Context, f *folder) (string, string, error) {
	client := f.client()
	switch {
	case f.Kind.Name == wfdir.KindWorkflow && f.Binding.WorkflowID != "":
		row, err := client.GetWorkflow(ctx, f.Binding.WorkflowID)
		if err != nil {
			return "", "", err
		}
		return row.ID, row.Lifecycle, nil
	case f.Kind.Name == wfdir.KindDataApp && f.Binding.DataAppID != "":
		row, err := client.GetDataApp(ctx, f.Binding.DataAppID)
		if err != nil {
			return "", "", err
		}
		return row.ID, row.Lifecycle, nil
	}
	return "", "", nil
}

// tagStatusOf never writes: status changes nothing. exists is false for a
// resource a push would create, whose every listed tag is an add.
func tagStatusOf(ctx context.Context, client *api.Client, file taggedFile, record tagRecord, exists bool) (*tagStatus, bool) {
	if file.Tags == nil {
		return nil, false
	}
	fileTags := file.Tags.Names()
	if !exists {
		if len(fileTags) == 0 {
			return &tagStatus{State: tagStateInPlace}, false
		}
		return &tagStatus{State: tagStatePending, Add: fileTags}, true
	}
	if len(fileTags) == 0 && len(record.Applied) == 0 {
		return &tagStatus{State: tagStateInPlace}, false
	}
	if ctx.Err() != nil {
		return &tagStatus{State: tagStateUnread, Reason: interruptedMessage}, false
	}
	current, err := client.ListTags(ctx, file.Kind, file.ID)
	if err != nil {
		return &tagStatus{State: tagStateUnread, Reason: tagErrorReason(err, "read", file.Noun)}, false
	}
	plan := planTags(fileTags, current, record.Applied)
	out := &tagStatus{State: tagStateInPlace, Renamed: plan.Renamed}
	if plan.pending() {
		out.State, out.Add, out.Remove = tagStatePending, plan.Adds, plan.removeNamesList()
		out.Reason = overTagLimit(file, current, plan)
	}
	if len(plan.Drifted) > 0 {
		out.State, out.Drifted = tagStateDrifted, plan.Drifted
	}
	return out, plan.pending()
}

// sameTagNames reports two lists naming the same tags, in any order or case.
func sameTagNames(a, b []string) bool {
	fold := func(names []string) []string {
		out := make([]string, 0, len(names))
		for _, name := range names {
			out = append(out, taglist.Fold(name))
		}
		slices.Sort(out)
		return out
	}
	return slices.Equal(fold(a), fold(b))
}

func describeTagChange(added, removed []string) string {
	parts := make([]string, 0, len(added)+len(removed))
	for _, name := range added {
		parts = append(parts, "+"+name)
	}
	for _, name := range removed {
		parts = append(parts, "−"+name)
	}
	return escapeTerminal(strings.Join(parts, " "))
}

// tagNames is names as a report prints them: a tag name is anybody's text.
func tagNames(names []string) string { return escapeTerminal(strings.Join(names, ", ")) }

// tagNotes is a tag result as notes, for a folder whose report is one line
// plus notes (`sync apply`'s Agent arm).
func tagNotes(tags *tagResult) []string {
	if tags == nil {
		return nil
	}
	var out []string
	switch tags.Outcome {
	case tagOutcomeApplied:
		out = append(out, "tags "+describeTagChange(tags.Added, tags.Removed))
	case tagOutcomeFailed:
		if len(tags.Added) > 0 || len(tags.Removed) > 0 {
			out = append(out, "tags "+describeTagChange(tags.Added, tags.Removed))
		}
		out = append(out, "tags NOT applied — "+failedTagsText(tags))
	}
	for _, name := range tags.Created {
		out = append(out, fmt.Sprintf("created tag %q — it did not exist in this organization, so check the spelling", name))
	}
	for _, rename := range tags.Renamed {
		out = append(out, "tag renamed in the web app: "+escapeTerminal(rename)+" — update the file")
	}
	return out
}

// failedTagsText is a failed result's reason as printed: a write that failed
// is tried again; a tag removed in Ronja is not, and its reason says why.
func failedTagsText(tags *tagResult) string {
	if len(tags.drifted) > 0 {
		return tags.Reason
	}
	return tags.Reason + " (not recorded: the next push tries again)"
}

func printTagResult(out *os.File, tags *tagResult) {
	if tags == nil {
		return
	}
	switch tags.Outcome {
	case tagOutcomeApplied:
		fmt.Fprintf(out, "    Tags:   %s (on the live %s — tags are not drafted, so there is nothing to publish for them)\n",
			describeTagChange(tags.Added, tags.Removed), tags.noun)
	case tagOutcomeSkippedArchived:
		fmt.Fprintf(out, "    Tags:   not reconciled — %s (an admin can tag it in the web app)\n", tags.Reason)
	case tagOutcomeWaiting:
		fmt.Fprintf(out, "    Tags:   waiting — %s\n", tags.Reason)
	case tagOutcomeFailed:
		if len(tags.Added) > 0 || len(tags.Removed) > 0 {
			fmt.Fprintf(out, "    Tags:   %s (on the live %s)\n", describeTagChange(tags.Added, tags.Removed), tags.noun)
		}
		fmt.Fprintf(out, "    Tags:   NOT applied — %s\n", failedTagsText(tags))
	}
	for _, name := range tags.Created {
		fmt.Fprintf(out, "    Note:   created tag %q — it did not exist in this organization, so check the spelling\n", name)
	}
	if len(tags.AlreadyGone) > 0 {
		fmt.Fprintf(out, "    Note:   already gone from the %s: %s\n", tags.noun, tagNames(tags.AlreadyGone))
	}
	for _, rename := range tags.Renamed {
		fmt.Fprintf(out, "    Note:   renamed in the web app: %s — update the file\n", escapeTerminal(rename))
	}
}

// printTagStatus prints a file's tag line at indent, the depth of the block it
// sits in.
func printTagStatus(out *os.File, indent string, tags *tagStatus, noun string) {
	if tags == nil {
		return
	}
	switch tags.State {
	case tagStateInPlace:
		fmt.Fprintf(out, "%stags:   the %s holds every tag this file lists\n", indent, noun)
	case tagStatePending:
		fmt.Fprintf(out, "%stags:   a push would change the %s's tags: %s%s\n", indent, noun, describeTagChange(tags.Add, tags.Remove), tags.notSent())
	case tagStateWaiting:
		fmt.Fprintf(out, "%stags:   %s: %s\n", indent, tags.Reason, describeTagChange(tags.Add, tags.Remove))
	case tagStateDrifted:
		fmt.Fprintf(out, "%stags:   drifted — %s\n", indent, tagsDriftedReason(tags.Drifted, noun))
		if len(tags.Add) > 0 || len(tags.Remove) > 0 {
			fmt.Fprintf(out, "%stags:   a push would change the %s's tags: %s%s\n", indent, noun, describeTagChange(tags.Add, tags.Remove), tags.notSent())
		}
	case tagStateSkippedArchived:
		fmt.Fprintf(out, "%stags:   not reconciled — %s\n", indent, tags.Reason)
	case tagStateUnread:
		fmt.Fprintf(out, "%stags:   not checked (%s)\n", indent, tags.Reason)
	}
	for _, rename := range tags.Renamed {
		fmt.Fprintf(out, "%stags:   renamed in the web app: %s — update the file\n", indent, escapeTerminal(rename))
	}
}

// tableTagStatus is the status half of reconcileTableTags.
func tableTagStatus(ctx context.Context, client *api.Client, file taggedFile, record tagRecord, row *api.Table) (*tagStatus, bool) {
	if file.Tags == nil {
		return nil, false
	}
	if reason := archivedTagsReason(row, file.Noun); reason != "" {
		return &tagStatus{State: tagStateSkippedArchived, Reason: reason}, false
	}
	return tagStatusOf(ctx, client, file, record, true)
}

// metricTagStatus is the status half of reconcileMetricTags. `row` is nil for
// a file with no metric yet.
func metricTagStatus(ctx context.Context, client *api.Client, live liveHashes,
	file pipelineMetricFile, row *api.Table) (*tagStatus, bool) {

	if file.File.Tags == nil {
		return nil, false
	}
	if row == nil {
		return tagStatusOf(ctx, client, metricTaggedFile(file, ""), tagRecord{}, false)
	}
	metricID := row.IdentityID()
	return tableTagStatus(ctx, client, metricTaggedFile(file, metricID), live.tagRecordOf(file.Path, metricID), row)
}
