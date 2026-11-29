package api

// FolderListEntry is one entry of an automation's or a data app's Folder list
// (`allowedFolders`), mirrored from rdb.MachineFolder and
// rdb.DataAppFolderGrant: one Folder and the role the list gives there.
//
// A read carries FolderID always, and Folder where the reader may open the
// Folder, in the form a write takes back: its name in the row's own feature,
// a feature's address ("Sales:/") or, for one in no such form, nothing. A
// write sends Folder, which the server resolves in the row's feature at save,
// so a name stays portable across stacks where an id would not.
type FolderListEntry struct {
	Folder   string `json:"folder,omitempty"`
	FolderID string `json:"folderID,omitempty"`
	Role     string `json:"role"`
}

// The roles a Folder list gives, as the server spells them: an automation's
// read and add (rdb.MachineFolderRead / MachineFolderAdd), and an app's read
// and upload for its guests and server for its own code
// (rdataapp.FolderRole*).
const (
	FolderRoleRead   = "read"
	FolderRoleAdd    = "add"
	FolderRoleUpload = "upload"
	FolderRoleServer = "server"
)
