package commands

import (
	"context"
	"errors"
	"fmt"
	"strconv"
)

// appFilesAlwaysAllowed is the data_app_files quota's minimum
// (backend/resource/rquota/quotadef): no organization's limit is lower.
const appFilesAlwaysAllowed = 100

// appFilesRefusal is a type so a dry run can tell it from the push's other
// refusals (describeAgainstLive).
type appFilesRefusal struct{ error }

// refuseAppFilesOverLimit is rdataapp.refuseFilesOverLimit, asked before
// anything is written; the two must agree. have is the files of the row the
// push writes to, nil for a new app. A limit that cannot be read refuses
// nothing, and the server decides.
func refuseAppFilesOverLimit(ctx context.Context, f *folder, have, local map[string]string) error {
	added := 0
	for path := range local {
		if _, ok := have[path]; !ok {
			added++
		}
	}
	would := len(have) + added
	if added == 0 || would <= appFilesAlwaysAllowed {
		return nil
	}
	me, err := f.client().Me(ctx)
	if err != nil || me.Limits.DataAppFiles <= 0 || would <= me.Limits.DataAppFiles {
		return nil
	}
	limit := me.Limits.DataAppFiles
	refusal := fmt.Sprintf("this app would have %s files, over your organization's limit of %s files per app.\n  The usual cause is generated output or a dependency tree that is not excluded by name — check `ronja app status`, which lists everything being skipped, and move what is left out of the folder",
		grouped(would), grouped(limit))
	// A folder over the limit itself is refused whatever it deletes first.
	if len(local) <= limit {
		deleted := would - len(local)
		refusal += fmt.Sprintf("\n  %s of them %s deleted by this folder, and a push adds before it deletes: publish the deletions on their own first (with `ronja propose`, wait until that change list has deployed), then add the files",
			grouped(deleted), agree(deleted, "is", "are"))
	}
	return appFilesRefusal{errors.New(refusal)}
}

func grouped(n int) string {
	s := strconv.Itoa(n)
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return s
}
