package commands

import (
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/ronjatech/ronja-cli/internal/api"
	"github.com/ronjatech/ronja-cli/internal/wfdir"
)

// A FOLDER LIST in a file: the `allowedFolders` an automation file and a data
// app's ronja.json may declare, each entry a Folder and the role the list
// gives the row there.
//
// An entry names a whole Folder as the server's writer naming rule reads it —
// a name in the row's own feature ("Inbox"), a feature's address ("Sales:/")
// or an id; the server refuses a path inside a Folder ("Inbox/2026"), naming
// the Folder — and is sent as written, so the server resolves it at
// save, in the stack's feature. A name therefore deploys to every stack, where
// an id would name one organization's Folder; and a Folder renamed since the
// file was written is refused at push, naming the entry, as a workflow's
// `folder="…"` literal is.
//
// Compared with the row by what a read gives back (api.FolderListEntry): an
// entry names a live one when it is that entry's id, or its name as the read
// shows it, case folded as the server names Folders. A read shows a name only
// where the reader may open the Folder, so a Folder the reader can't open is
// written, and compared, by its id.
//
// ABSENT IS UNMANAGED, as every other field of both files: a file without the
// key never sends one, so the row keeps its list, which is also all an older
// ronja can send.

// folderEntry is one entry of a Folder list as a file declares it.
type folderEntry = wfdir.FolderEntry

// folderListToWire is a declared list as a write sends it: never nil, since a
// nil slice marshals as null, which the server reads as "keep".
func folderListToWire(list []folderEntry) []api.FolderListEntry {
	out := make([]api.FolderListEntry, 0, len(list))
	for _, e := range list {
		out = append(out, api.FolderListEntry{Folder: strings.TrimSpace(e.Folder), Role: e.Role})
	}
	return out
}

// namesLiveFolder reports whether a declared folder names live: its id, or
// its name as the read shows it.
func namesLiveFolder(declared string, live api.FolderListEntry) bool {
	declared = strings.TrimSpace(declared)
	return declared == live.FolderID || (live.Folder != "" && strings.EqualFold(declared, live.Folder))
}

// sameFolderList reports whether a declared list and a row's give the same
// roles on the same Folders, as sets.
func sameFolderList(declared []folderEntry, live []api.FolderListEntry) bool {
	for _, d := range declared {
		if !slices.ContainsFunc(live, func(l api.FolderListEntry) bool { return l.Role == d.Role && namesLiveFolder(d.Folder, l) }) {
			return false
		}
	}
	for _, l := range live {
		if !slices.ContainsFunc(declared, func(d folderEntry) bool { return l.Role == d.Role && namesLiveFolder(d.Folder, l) }) {
			return false
		}
	}
	return true
}

// machineRoleCovers is an automation's role order: add covers read
// (rdb.RoleCovers).
func machineRoleCovers(held, want string) bool {
	return held == want || (held == api.FolderRoleAdd && want == api.FolderRoleRead)
}

// sameRole is an app's role order: each of read, upload and server covers
// only itself.
func sameRole(held, want string) bool { return held == want }

// addedFolderRoles is what a declared list gives beside live: each entry no
// live entry on its Folder covers, once, named as the file writes it. feature
// is the stack's, where a name is read; an address or an id says its own.
func addedFolderRoles(declared []folderEntry, live []api.FolderListEntry, covers func(held, want string) bool, feature string) []syncFolderRole {
	var out []syncFolderRole
	for _, d := range declared {
		if slices.ContainsFunc(live, func(l api.FolderListEntry) bool { return covers(l.Role, d.Role) && namesLiveFolder(d.Folder, l) }) {
			continue
		}
		r := syncFolderRole{Folder: strings.TrimSpace(d.Folder), Role: d.Role}
		if !strings.Contains(r.Folder, ":") && !namesAFolderByID(r.Folder) {
			r.Feature = feature
		}
		if !slices.Contains(out, r) {
			out = append(out, r)
		}
	}
	return out
}

// namesAFolderByID reports a Folder id, which a list may name a Folder by.
func namesAFolderByID(s string) bool {
	return strings.HasPrefix(s, "folder-") || strings.HasPrefix(s, "fld-")
}

// pulledFolderList is live's list as a file writes it: each entry in the
// file's own spelling where one of have's still names it at the same role,
// else as the read names it, else by its id, which it warns of: an id names
// the Folder in this organization only.
func pulledFolderList(have *[]folderEntry, live []api.FolderListEntry) []folderEntry {
	out := make([]folderEntry, 0, len(live))
	for _, l := range live {
		name := l.Folder
		if have != nil {
			if i := slices.IndexFunc(*have, func(d folderEntry) bool { return d.Role == l.Role && namesLiveFolder(d.Folder, l) }); i >= 0 {
				name = (*have)[i].Folder
			}
		}
		if name == "" {
			name = l.FolderID
			fmt.Fprintf(os.Stderr, "  Warning: allowedFolders names %s by its id: the read gave no name for it (a Folder you can't open, or a name that could not be read just now), and an id names it in this organization only. Write its name, or its address (\"<Feature>:/<path>\"), to deploy the file to every stack.\n", l.FolderID)
		}
		out = append(out, folderEntry{Folder: name, Role: l.Role})
	}
	return out
}

// describeFolderListChange names a list change as a push report and a card
// show it: each entry the declared list adds and each the row's loses.
func describeFolderListChange(declared []folderEntry, live []api.FolderListEntry) string {
	var added, removed []string
	for _, d := range declared {
		if !slices.ContainsFunc(live, func(l api.FolderListEntry) bool { return l.Role == d.Role && namesLiveFolder(d.Folder, l) }) {
			added = append(added, "+ "+d.Role+" "+strings.TrimSpace(d.Folder))
		}
	}
	for _, l := range live {
		if !slices.ContainsFunc(declared, func(d folderEntry) bool { return l.Role == d.Role && namesLiveFolder(d.Folder, l) }) {
			name := l.Folder
			if name == "" {
				name = l.FolderID
			}
			removed = append(removed, "− "+l.Role+" "+name)
		}
	}
	return "Folders: " + strings.Join(append(added, removed...), ", ")
}

// declaredAppFolders is a data app manifest's Folder list as a create sends
// it, nil when the folder does not manage one.
func declaredAppFolders(m *wfdir.Manifest) []api.FolderListEntry {
	if m.AllowedFolders == nil {
		return nil
	}
	return folderListToWire(*m.AllowedFolders)
}

// sameFolderIDs compares two lists a read gave as sets of (Folder id, role):
// the drift guard's comparison, which a rename does not move.
func sameFolderIDs(a, b []api.FolderListEntry) bool {
	key := func(list []api.FolderListEntry) []string {
		out := make([]string, 0, len(list))
		for _, e := range list {
			out = append(out, e.FolderID+"\x00"+e.Role)
		}
		slices.Sort(out)
		return slices.Compact(out)
	}
	return slices.Equal(key(a), key(b))
}

// describeFolderList names a list a read gave, for a drift line: "upload
// Uploads, read folder-x", or "none".
func describeFolderList(list []api.FolderListEntry) string {
	if len(list) == 0 {
		return "none"
	}
	parts := make([]string, 0, len(list))
	for _, e := range list {
		name := e.Folder
		if name == "" {
			name = e.FolderID
		}
		parts = append(parts, e.Role+" "+name)
	}
	return strings.Join(parts, ", ")
}
