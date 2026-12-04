package outpost

import (
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/windows"
)

// madeByInstall needs both an Administrators or SYSTEM owner and a protected
// ACL: each case below differs from the folder an install makes in one of
// them only, and asserts that setup before the call.
func TestOnlyAFolderAnInstallMadeIsTheOutposts(t *testing.T) {
	if !windows.GetCurrentProcessToken().IsElevated() {
		t.Fatal("this test sets another account as a folder's owner: run it elevated")
	}
	if err := enablePrivilege("SeRestorePrivilege"); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name      string
		sddl      string
		info      windows.SECURITY_INFORMATION
		owner     windows.WELL_KNOWN_SID_TYPE
		protected bool
		ours      bool
	}{
		// SD (delete) only lets the test's cleanup remove the folder.
		{"owned by LOCAL SERVICE, protected, Administrators may read", "O:LSD:P(A;OICI;FRSD;;;BA)",
			windows.PROTECTED_DACL_SECURITY_INFORMATION, windows.WinLocalServiceSid, true, false},
		{"owned by Administrators, inherited and unprotected", "O:BAD:",
			windows.UNPROTECTED_DACL_SECURITY_INFORMATION, windows.WinBuiltinAdministratorsSid, false, false},
		{"owned by Administrators, protected", "O:BAD:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)",
			windows.PROTECTED_DACL_SECURITY_INFORMATION, windows.WinBuiltinAdministratorsSid, true, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "Ronja Outpost")
			if err := os.Mkdir(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			want, err := windows.SecurityDescriptorFromString(c.sddl)
			if err != nil {
				t.Fatal(err)
			}
			owner, _, err := want.Owner()
			if err != nil {
				t.Fatal(err)
			}
			dacl, _, err := want.DACL()
			if err != nil {
				t.Fatal(err)
			}
			if err := windows.SetNamedSecurityInfo(dir, windows.SE_FILE_OBJECT,
				windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION|c.info, owner, nil, dacl, nil); err != nil {
				t.Fatalf("set up %s: %v", dir, err)
			}

			// Read as madeByInstall reads it, so an Access denied there
			// cannot pass for a refusal.
			got, err := windows.GetNamedSecurityInfo(dir, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
			if err != nil {
				t.Fatalf("read the set-up %s: %v", dir, err)
			}
			gotOwner, _, err := got.Owner()
			if err != nil {
				t.Fatal(err)
			}
			control, _, err := got.Control()
			if err != nil {
				t.Fatal(err)
			}
			if !gotOwner.IsWellKnown(c.owner) || (control&windows.SE_DACL_PROTECTED != 0) != c.protected {
				t.Fatalf("set up %s owned by %s, protected %v; want the well-known owner %d, protected %v", dir, gotOwner, control&windows.SE_DACL_PROTECTED != 0, c.owner, c.protected)
			}

			ours, err := madeByInstall(dir)
			if err != nil || ours != c.ours {
				t.Fatalf("madeByInstall: %v, %v; want %v", ours, err, c.ours)
			}
		})
	}
}
