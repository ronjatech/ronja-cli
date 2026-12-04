package outpost

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc"
	"golang.org/x/sys/windows/svc/mgr"
)

const (
	// ServiceName is the Windows service's name; its virtual account is
	// NT SERVICE\RonjaOutpost.
	ServiceName    = "RonjaOutpost"
	serviceAccount = `NT SERVICE\` + ServiceName
)

type windowsService struct{}

func osService() service { return windowsService{} }

func requireAdmin() error {
	if !windows.GetCurrentProcessToken().IsElevated() {
		return errors.New("installing, updating and removing the outpost changes a Windows service: run it from an elevated prompt (Run as administrator)")
	}
	return nil
}

func withService(fn func(m *mgr.Mgr, s *mgr.Service) error) error {
	m, err := mgr.Connect()
	if err != nil {
		return fmt.Errorf("open the service manager: %w", err)
	}
	defer m.Disconnect()
	s, err := m.OpenService(ServiceName)
	if err != nil {
		return fn(m, nil)
	}
	defer s.Close()
	return fn(m, s)
}

func (windowsService) prepare(p Paths) error {
	if err := stopService(); err != nil {
		return err
	}
	if err := placeBinary(p.Binary); err != nil {
		return err
	}
	cfg := mgr.Config{
		DisplayName:      "Ronja Outpost",
		Description:      "Links this machine to Ronja as an outpost and reports its state. Removing it: ronja-outpost uninstall, or the installer.",
		StartType:        mgr.StartAutomatic,
		ServiceStartName: serviceAccount,
		SidType:          windows.SERVICE_SID_TYPE_UNRESTRICTED,
		ErrorControl:     mgr.ErrorNormal,
	}
	err := withService(func(m *mgr.Mgr, s *mgr.Service) error {
		var err error
		if s == nil {
			s, err = m.CreateService(ServiceName, p.Binary, cfg, "run")
			if err != nil {
				return fmt.Errorf("register the service: %w", err)
			}
			defer s.Close()
		} else {
			cur, err := s.Config()
			if err != nil {
				return err
			}
			cur.DisplayName, cur.Description, cur.StartType = cfg.DisplayName, cfg.Description, cfg.StartType
			cur.ServiceStartName, cur.SidType, cur.ErrorControl = cfg.ServiceStartName, cfg.SidType, cfg.ErrorControl
			cur.BinaryPathName = `"` + p.Binary + `" run`
			if err := s.UpdateConfig(cur); err != nil {
				return fmt.Errorf("update the service: %w", err)
			}
		}
		// Restart always: a crash, or an exit with a non-zero code. The
		// revoked worker stops the service with code 0, which is neither.
		if err := s.SetRecoveryActions([]mgr.RecoveryAction{
			{Type: mgr.ServiceRestart, Delay: 5 * time.Second},
			{Type: mgr.ServiceRestart, Delay: 15 * time.Second},
			{Type: mgr.ServiceRestart, Delay: 60 * time.Second},
		}, 24*60*60); err != nil {
			return fmt.Errorf("set the service's recovery: %w", err)
		}
		return s.SetRecoveryActionsOnNonCrashFailures(true)
	})
	if err != nil {
		return err
	}
	return secureDataDir(filepath.Dir(p.Key))
}

// dataDirSD is the data directory's protected ACL: full control to SYSTEM
// and Administrators, modify to the service's own account once it is
// registered, nothing to anyone else. Files inside inherit it. DPAPI at
// machine scope opens for any account on the machine, so this ACL is what
// keeps the key the service's.
func dataDirSD(needService bool) (*windows.SECURITY_DESCRIPTOR, error) {
	sddl := "O:BAD:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)"
	sid, _, _, err := windows.LookupSID("", serviceAccount)
	switch {
	case err == nil:
		sddl += "(A;OICI;0x1301bf;;;" + sid.String() + ")"
	case needService:
		return nil, fmt.Errorf("look up %s: %w", serviceAccount, err)
	}
	return windows.SecurityDescriptorFromString(sddl)
}

// claimDataDir makes dir the outpost's before install reads anything in it,
// answering where it moved a folder it would not use.
//
// Anyone may make a folder in ProgramData, plant files in it and keep
// handles to it open, and no later change to its owner or ACL reaches an
// open handle. So a folder that is not one an install made (owned by
// Administrators or SYSTEM, with a protected ACL) is moved aside unread, and
// a fresh one is made with the protected ACL from the start. One an install
// made (a reinstall, the installer's Modify or upgrade) keeps its config and
// key; its contents are reset to Administrators' ownership and the folder's
// ACL.
func claimDataDir(dir string) (movedTo string, err error) {
	_ = enablePrivilege("SeTakeOwnershipPrivilege")
	ours, err := madeByInstall(dir)
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return "", err
	case ours:
		return "", resetDataDirContents(dir)
	default:
		movedTo = dir + ".moved-" + time.Now().Format("20060102-150405")
		if err := os.Rename(dir, movedTo); err != nil {
			return "", fmt.Errorf("%s was not made by an install of the outpost, so its maker could read the outpost's key, and it could not be moved aside: %w. Delete it and install again", dir, err)
		}
	}
	if err := os.MkdirAll(filepath.Dir(dir), 0o755); err != nil {
		return movedTo, err
	}
	sd, err := dataDirSD(false)
	if err != nil {
		return movedTo, err
	}
	name, err := windows.UTF16PtrFromString(dir)
	if err != nil {
		return movedTo, err
	}
	sa := &windows.SecurityAttributes{Length: uint32(unsafe.Sizeof(windows.SecurityAttributes{})), SecurityDescriptor: sd}
	if err := windows.CreateDirectory(name, sa); err != nil {
		if errors.Is(err, windows.ERROR_ALREADY_EXISTS) {
			return movedTo, fmt.Errorf("%s was made again by another account while installing: install again", dir)
		}
		return movedTo, fmt.Errorf("make %s: %w", dir, err)
	}
	return movedTo, nil
}

// madeByInstall reads dir itself, never a link or junction's target: a
// folder owned by Administrators or SYSTEM with a protected ACL.
func madeByInstall(dir string) (bool, error) {
	name, err := windows.UTF16PtrFromString(dir)
	if err != nil {
		return false, err
	}
	h, err := windows.CreateFile(name, windows.READ_CONTROL,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil, windows.OPEN_EXISTING,
		windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return false, os.ErrNotExist
	case errors.Is(err, windows.ERROR_ACCESS_DENIED):
		// A folder an install made grants Administrators full control.
		return false, nil
	case err != nil:
		return false, fmt.Errorf("open %s: %w", dir, err)
	}
	defer windows.CloseHandle(h)
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &info); err != nil {
		return false, fmt.Errorf("read %s: %w", dir, err)
	}
	if info.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY == 0 || info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return false, nil
	}
	sd, err := windows.GetSecurityInfo(h, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return false, fmt.Errorf("read the owner of %s: %w", dir, err)
	}
	owner, _, err := sd.Owner()
	if err != nil {
		return false, fmt.Errorf("read the owner of %s: %w", dir, err)
	}
	control, _, err := sd.Control()
	if err != nil {
		return false, fmt.Errorf("read the ACL of %s: %w", dir, err)
	}
	admin := owner.IsWellKnown(windows.WinBuiltinAdministratorsSid) || owner.IsWellKnown(windows.WinLocalSystemSid)
	return admin && control&windows.SE_DACL_PROTECTED != 0, nil
}

// resetDataDirContents gives everything under dir Administrators as owner
// and only the ACL it inherits from dir.
func resetDataDirContents(dir string) error {
	admins, err := windows.CreateWellKnownSid(windows.WinBuiltinAdministratorsSid)
	if err != nil {
		return err
	}
	empty, err := windows.SecurityDescriptorFromString("D:")
	if err != nil {
		return err
	}
	none, _, err := empty.DACL()
	if err != nil {
		return err
	}
	// A running worker replaces state.json by a rename, so a file may be gone
	// by the time it is reached.
	gone := func(err error) bool { return errors.Is(err, os.ErrNotExist) }
	return filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if gone(err) {
			return nil
		}
		if err != nil {
			return err
		}
		if path == dir {
			return nil
		}
		if d.Type()&(os.ModeSymlink|os.ModeIrregular) != 0 {
			return fmt.Errorf("%s is a link, which the outpost never makes: delete it and install again", path)
		}
		if err := windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT,
			windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION|windows.UNPROTECTED_DACL_SECURITY_INFORMATION,
			admins, nil, none, nil); err != nil && !gone(err) {
			return fmt.Errorf("reset %s: %w", path, err)
		}
		return nil
	})
}

// secureDataDir gives the data directory claimDataDir made its ACL with the
// service's account, now that the service is registered.
func secureDataDir(dir string) error {
	sd, err := dataDirSD(true)
	if err != nil {
		return err
	}
	dacl, _, err := sd.DACL()
	if err != nil {
		return err
	}
	if err := windows.SetNamedSecurityInfo(dir, windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, dacl, nil); err != nil {
		return fmt.Errorf("protect %s: %w", dir, err)
	}
	return nil
}

// enablePrivilege turns on a privilege the process's token holds; one it does
// not hold stays off, without an error.
func enablePrivilege(name string) error {
	var tok windows.Token
	if err := windows.OpenProcessToken(windows.CurrentProcess(), windows.TOKEN_ADJUST_PRIVILEGES|windows.TOKEN_QUERY, &tok); err != nil {
		return err
	}
	defer tok.Close()
	n, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return err
	}
	var luid windows.LUID
	if err := windows.LookupPrivilegeValue(nil, n, &luid); err != nil {
		return err
	}
	tp := windows.Tokenprivileges{PrivilegeCount: 1, Privileges: [1]windows.LUIDAndAttributes{{Luid: luid, Attributes: windows.SE_PRIVILEGE_ENABLED}}}
	return windows.AdjustTokenPrivileges(tok, false, &tp, 0, nil, nil)
}

func placeBinary(dest string) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	if strings.EqualFold(filepath.Clean(exe), filepath.Clean(dest)) {
		return nil
	}
	b, err := os.ReadFile(exe)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return err
	}
	return writeFileAtomic(dest, b, 0o755, nil)
}

func (windowsService) owners() (*fileOwner, *fileOwner, error) { return nil, nil, nil }

func (windowsService) start() error {
	return withService(func(_ *mgr.Mgr, s *mgr.Service) error {
		if s == nil {
			return errors.New("the outpost service is not registered")
		}
		if err := s.Start(); err != nil && !errors.Is(err, windows.ERROR_SERVICE_ALREADY_RUNNING) {
			return fmt.Errorf("start the service: %w", err)
		}
		return waitFor(s, svc.Running, 30*time.Second)
	})
}

func (windowsService) stop() error { return stopService() }

func stopService() error {
	return withService(func(_ *mgr.Mgr, s *mgr.Service) error {
		if s == nil {
			return nil
		}
		st, err := s.Query()
		if err != nil || st.State == svc.Stopped {
			return err
		}
		if _, err := s.Control(svc.Stop); err != nil && !errors.Is(err, windows.ERROR_SERVICE_NOT_ACTIVE) {
			return fmt.Errorf("stop the service: %w", err)
		}
		return waitFor(s, svc.Stopped, 30*time.Second)
	})
}

func waitFor(s *mgr.Service, want svc.State, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		st, err := s.Query()
		if err != nil {
			return err
		}
		if st.State == want {
			return nil
		}
		if want == svc.Running && st.State == svc.Stopped {
			return fmt.Errorf("the service stopped right after starting (exit code %d); see ronja-outpost status", st.Win32ExitCode)
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("the service did not reach state %d within %s", want, timeout)
		}
		time.Sleep(300 * time.Millisecond)
	}
}

func (windowsService) state() string {
	out := "not installed"
	_ = withService(func(_ *mgr.Mgr, s *mgr.Service) error {
		if s == nil {
			return nil
		}
		st, err := s.Query()
		if err != nil {
			out = "unknown: " + err.Error()
			return nil
		}
		out = map[svc.State]string{
			svc.Stopped: "stopped", svc.StartPending: "starting", svc.StopPending: "stopping",
			svc.Running: "running", svc.ContinuePending: "continuing", svc.PausePending: "pausing", svc.Paused: "paused",
		}[st.State]
		return nil
	})
	return out
}

func (windowsService) remove(p Paths) error {
	if err := stopService(); err != nil {
		return err
	}
	err := withService(func(_ *mgr.Mgr, s *mgr.Service) error {
		if s == nil {
			return nil
		}
		if err := s.Delete(); err != nil {
			return fmt.Errorf("delete the service: %w", err)
		}
		return nil
	})
	if err != nil {
		return err
	}
	return os.RemoveAll(filepath.Dir(p.Key))
}
