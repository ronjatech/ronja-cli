package commands

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/ronjatech/ronja-cli/internal/api"
	"github.com/ronjatech/ronja-cli/internal/wfdir"
)

// appIconPath is an app's icon. Only the root one is: a components/icon.svg
// is an ordinary file.
const appIconPath = "icon.svg"

var errNoAppIcon = errors.New("the app has no icon.svg at the root of this folder, and a new app is published only with one: " +
	"add one (the icon rules are in the data-apps-icon skill, /docs/api/skills/data-apps-icon.md), then run this again")

// fetchAppIconCommand writes app appID's icon, as the caller reads it (their
// open draft's, else live's), into the folder at root. It reads one file and
// writes one, where a pull would rewrite the whole folder from live. A clone
// writes the stored bytes; `ronja api --jq .content -r` would add a newline,
// and the folder would then never match the app.
func fetchAppIconCommand(appID, root string) string {
	dest := root
	if wd, err := os.Getwd(); err == nil {
		if rel, err := filepath.Rel(wd, root); err == nil && !strings.HasPrefix(rel, "..") {
			dest = rel
		}
	}
	return fmt.Sprintf(`d=$(mktemp -d) && ronja app clone %s "$d/app"%s && cp "$d/app/icon.svg" %s && rm -rf "$d"`,
		shellArg(appID), credentialFlags(), shellArg(dest+"/"))
}

// fetchAppIconDraftNote follows every fetchAppIconCommand a refusal names.
const fetchAppIconDraftNote = "The clone brings your open draft's icon when you have one: publish or discard the draft first to take the live one."

// refuseIconlessApp is what `sync apply`, and so `ronja propose`, says of a
// data-app folder with no root icon.svg that the run would create or update.
// A new app is refused: an unbound folder, or one bound to an app not yet
// live. A bound folder is refused only when the row the push writes to
// (FilesRow: your draft, else live) holds an icon, which the push would
// remove, and the refusal names its fetch, as app push does; a live app with
// none, made before icons were required, passes. A bound folder the live app
// already holds deploys nothing and is not judged; telling these apart takes
// a read, which is why this is not in decideApplyPushPreflight. A non-nil
// lookup is a read that failed; a binding whose app is gone is not judged.
func refuseIconlessApp(ctx context.Context, f *folder, local map[string]string) (refusal, lookup error) {
	if f.Kind.Name != wfdir.KindDataApp {
		return nil, nil
	}
	if _, ok := local[appIconPath]; ok {
		return nil, nil
	}
	id := f.Binding.DataAppID
	if id == "" {
		return errNoAppIcon, nil
	}
	client := f.client()
	row, err := client.GetDataApp(ctx, id)
	if api.StatusOf(err) == http.StatusNotFound {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	target := appTarget{App: row}
	switch row.Lifecycle {
	case api.LifecycleLive:
		files, err := client.ListDataAppFiles(ctx, id)
		if err != nil {
			return nil, err
		}
		if appRowHoldsFolder(f, row, appContentByPath(f.Codec, files), local) {
			return nil, nil
		}
		if target.Draft, err = client.GetDataAppDraft(ctx, id); err != nil {
			return nil, err
		}
		if target.Draft == nil {
			return iconlessRefusal(id, f, files, nil), nil
		}
	case api.LifecycleDraft:
	default:
		return errNoAppIcon, nil
	}
	files, err := client.ListDataAppFiles(ctx, target.FilesRow().ID)
	if err != nil {
		return nil, err
	}
	var otherwise error
	if row.Lifecycle != api.LifecycleLive {
		otherwise = errNoAppIcon
	}
	return iconlessRefusal(id, f, files, otherwise), nil
}

// iconlessRefusal is refuseIconlessApp's refusal, given the files of the row
// the push writes to: the fetch when they hold an icon, else otherwise.
func iconlessRefusal(appID string, f *folder, files []api.DataAppFile, otherwise error) error {
	for _, file := range files {
		if file.Path == appIconPath {
			return fmt.Errorf("the app has an icon.svg this folder lacks, and an app's icon is never removed: fetch it into the folder (%s), or add a new one, then run this again. %s",
				fetchAppIconCommand(appID, f.Root), fetchAppIconDraftNote)
		}
	}
	return otherwise
}

// refusePushDeletingAppIcon refuses a push from a folder without icon.svg to
// an app whose files hold one: the push would delete it, which the server
// refuses only after the push's other writes.
func refusePushDeletingAppIcon(ctx context.Context, client *api.Client, f *folder, existing appTarget, local map[string]string) error {
	if _, ok := local[appIconPath]; ok {
		return nil
	}
	row := existing.FilesRow()
	if row == nil {
		return nil
	}
	files, err := client.ListDataAppFiles(ctx, row.ID)
	if err != nil {
		return fmt.Errorf("read files of %s: %w", row.ID, err)
	}
	for _, file := range files {
		if file.Path == appIconPath {
			return fmt.Errorf("the app has an icon.svg this folder lacks: fetch it into the folder (%s), or add a new one, then push again. %s",
				fetchAppIconCommand(existing.App.ID, f.Root), fetchAppIconDraftNote)
		}
	}
	return nil
}
