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

// pullDriftedManifestTags is the tag pass of a workflow's or data app's pull
// that leaves the folder's own changes alone: a name removed in Ronja since the
// last push leaves ronja.json's list, and its anchor drops the name's entry
// from the record.
func pullDriftedManifestTags(ctx context.Context, client *api.Client, f *folder, id string, plan *pullPlan) error {
	file := manifestTaggedFile(f, id)
	if file.Tags == nil {
		return nil
	}
	current, err := client.ListTags(ctx, file.Kind, id)
	if err != nil {
		return fmt.Errorf("read the tags of %s: %w", id, err)
	}
	record := f.tagRecordOf(file.Path, id)
	drifted := planTags(file.Tags.Names(), current, record.Applied).Drifted
	if len(drifted) == 0 {
		return nil
	}
	m, err := copyManifest(f.Manifest)
	if err != nil {
		return err
	}
	kept := slices.DeleteFunc(slices.Clone(m.Tags), func(name string) bool {
		return slices.ContainsFunc(drifted, func(d string) bool { return taglist.Fold(d) == taglist.Fold(name) })
	})
	m.Tags, plan.manifest = kept, m
	plan.anchor = func(context.Context, *folder) ([]string, error) {
		record.Set(settledRecord(kept, current, record.Applied))
		return nil, nil
	}
	return nil
}

// pulledTagList is the list a pull writes into a file that has one: the
// resource's tags now, and whether they differ from the file's (when they do
// not, the file's own order stands). Nil for a file with no list, which a pull
// leaves without one.
func pulledTagList(ctx context.Context, client *api.Client, kind, id string, have taglist.List) (taglist.List, bool, error) {
	if have == nil || id == "" {
		return have, false, nil
	}
	current, err := client.ListTags(ctx, kind, id)
	if err != nil {
		return nil, false, fmt.Errorf("read the tags of %s: %w", id, err)
	}
	names := make(taglist.List, 0, len(current))
	for _, tag := range current {
		names = append(names, tag.Name)
	}
	if sameTagNames(have, names) {
		return have, false, nil
	}
	slices.Sort(names)
	return names, true, nil
}

// clonedTags is a resource's tags as a clone writes and records them: nil when
// it has none, or when they could not be read (said in a note), so the file
// gets no `tags` key and the folder leaves them alone. Never `[]`: an empty
// list asserts no tags.
func clonedTags(ctx context.Context, client *api.Client, kind, id, what string) []wfdir.AppliedTag {
	live, err := client.ListTags(ctx, kind, id)
	if err != nil {
		fmt.Fprintf(os.Stderr, "  Note: the tags on %s could not be read (%v), so its file has no \"tags\" key and the folder leaves them alone.\n", what, err)
		return nil
	}
	var out []wfdir.AppliedTag
	for _, tag := range live {
		out = append(out, wfdir.AppliedTag{ID: tag.ID, Name: tag.Name})
	}
	return out
}

// recordedNames is a record's names, as the list a clone writes.
func recordedNames(applied []wfdir.AppliedTag) []string {
	out := make([]string, 0, len(applied))
	for _, tag := range applied {
		out = append(out, tag.Name)
	}
	return out
}
