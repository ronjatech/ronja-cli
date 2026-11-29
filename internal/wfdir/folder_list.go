package wfdir

import (
	"fmt"
	"slices"
	"strings"

	"github.com/ronjatech/ronja-cli/internal/api"
)

// FolderEntry is one entry of a Folder list as a file declares it: a Folder,
// by its name in the row's feature, a feature's address ("Sales:/") or an
// id, and the role the list gives there.
type FolderEntry struct {
	Folder string `json:"folder"`
	Role   string `json:"role"`
}

// The roles each kind's Folder list gives, in the order a refusal names them.
var (
	AutomationFolderRoles = []string{api.FolderRoleRead, api.FolderRoleAdd}
	AppFolderRoles        = []string{api.FolderRoleRead, api.FolderRoleUpload, api.FolderRoleServer}
)

// CheckFolderList refuses an entry that names no Folder or a role the kind's
// list does not give, before any request.
func CheckFolderList(list *[]FolderEntry, roles []string) error {
	if list == nil {
		return nil
	}
	for i, e := range *list {
		if strings.TrimSpace(e.Folder) == "" {
			return fmt.Errorf("allowedFolders[%d] names no folder — write the Folder's name in this feature (\"Inbox\"), a feature's address (\"Sales:/\") or its id", i)
		}
		if !slices.Contains(roles, e.Role) {
			return fmt.Errorf("allowedFolders[%d].role is %q — the roles are %s", i, e.Role, strings.Join(roles, ", "))
		}
	}
	return nil
}
