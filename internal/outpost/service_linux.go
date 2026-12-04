package outpost

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
)

const (
	serviceUser = "ronja-outpost"
	unitName    = "ronja-outpost.service"
	unitPath    = "/etc/systemd/system/" + unitName
)

// systemdService's ids is the service user's uid and gid; a test gives its own.
type systemdService struct{ ids func() (int, int, error) }

func osService() service { return systemdService{ids: serviceIDs} }

// claimDataDir has nothing to do: only root can make a folder in /var/lib.
func claimDataDir(string) (string, error) { return "", nil }

func requireAdmin() error {
	if os.Geteuid() != 0 {
		return errors.New("installing, updating and removing the outpost changes a system service: run it with sudo")
	}
	return nil
}

func systemctl(args ...string) error {
	out, err := exec.Command("systemctl", args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("systemctl %s: %v: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return nil
}

// unitText is the service: its own user, restarted always except after the
// revoked status, with no write access outside its own state directory.
func unitText(binary, stateDir string) string {
	return `[Unit]
Description=Ronja Outpost
Documentation=https://ronja.tech/docs/guides/set-up-an-outpost/
Wants=network-online.target
After=network-online.target
StartLimitIntervalSec=0

[Service]
Type=simple
User=` + serviceUser + `
Group=` + serviceUser + `
ExecStart=` + binary + ` run
Restart=always
RestartSec=5
RestartPreventExitStatus=` + strconv.Itoa(ExitRevoked) + `
SuccessExitStatus=` + strconv.Itoa(ExitRevoked) + `
UMask=0077
NoNewPrivileges=yes
ProtectSystem=strict
ProtectHome=yes
PrivateTmp=yes
PrivateDevices=yes
ProtectKernelTunables=yes
ProtectKernelModules=yes
ProtectControlGroups=yes
RestrictSUIDSGID=yes
LockPersonality=yes
ReadWritePaths=` + stateDir + `

[Install]
WantedBy=multi-user.target
`
}

func (s systemdService) prepare(p Paths) error {
	if _, err := exec.LookPath("systemctl"); err != nil {
		return errors.New("an outpost runs as a systemd service, and this machine has no systemctl")
	}
	if _, err := user.Lookup(serviceUser); err != nil {
		shell := "/usr/sbin/nologin"
		if _, err := os.Stat(shell); err != nil {
			shell = "/sbin/nologin"
		}
		out, err := exec.Command("useradd", "--system", "--user-group", "--no-create-home",
			"--home-dir", filepath.Dir(p.Key), "--shell", shell, serviceUser).CombinedOutput()
		if err != nil {
			return fmt.Errorf("add the service user %s: %v: %s", serviceUser, err, strings.TrimSpace(string(out)))
		}
	}
	uid, gid, err := s.ids()
	if err != nil {
		return err
	}
	stateDir := filepath.Dir(p.Key)
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return err
	}
	if err := os.Lchown(stateDir, uid, gid); err != nil {
		return err
	}
	if err := os.Chmod(stateDir, 0o700); err != nil {
		return err
	}
	confDir := filepath.Dir(p.Config)
	if err := os.MkdirAll(confDir, 0o750); err != nil {
		return err
	}
	if err := os.Lchown(confDir, 0, gid); err != nil {
		return err
	}
	if err := placeBinary(p.Binary); err != nil {
		return err
	}
	_ = systemctl("stop", unitName)
	if err := writeFileAtomic(unitPath, []byte(unitText(p.Binary, stateDir)), 0o644, nil); err != nil {
		return fmt.Errorf("write %s: %w", unitPath, err)
	}
	if err := systemctl("daemon-reload"); err != nil {
		return err
	}
	return systemctl("enable", unitName)
}

func serviceIDs() (int, int, error) {
	u, err := user.Lookup(serviceUser)
	if err != nil {
		return 0, 0, fmt.Errorf("look up the service user %s: %w", serviceUser, err)
	}
	uid, err1 := strconv.Atoi(u.Uid)
	gid, err2 := strconv.Atoi(u.Gid)
	if err1 != nil || err2 != nil {
		return 0, 0, fmt.Errorf("the service user %s has no numeric ids", serviceUser)
	}
	return uid, gid, nil
}

// placeBinary copies the running program to where the unit runs it from,
// unless it already runs from there (a package, or a second install).
func placeBinary(dest string) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	if resolved, err := filepath.EvalSymlinks(exe); err == nil {
		exe = resolved
	}
	if exe == dest {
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

// owners are the service user for the key, and root with the service's group
// for the config and the CA, which the service reads and must not change.
func (s systemdService) owners() (*fileOwner, *fileOwner, error) {
	uid, gid, err := s.ids()
	if err != nil {
		return nil, nil, err
	}
	return &fileOwner{uid, gid}, &fileOwner{-1, gid}, nil
}

func (systemdService) start() error {
	_ = systemctl("reset-failed", unitName)
	return systemctl("restart", unitName)
}

func (systemdService) stop() error { return systemctl("stop", unitName) }

func (systemdService) state() string {
	out, _ := exec.Command("systemctl", "is-active", unitName).Output()
	if s := strings.TrimSpace(string(out)); s != "" {
		return s
	}
	return "not installed"
}

func (systemdService) remove(p Paths) error {
	_ = systemctl("disable", "--now", unitName)
	if err := os.Remove(unitPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	_ = systemctl("daemon-reload")
	for _, dir := range []string{filepath.Dir(p.Key), filepath.Dir(p.Config)} {
		if err := os.RemoveAll(dir); err != nil {
			return err
		}
	}
	if p.Binary == "/usr/local/bin/ronja-outpost" {
		if err := os.Remove(p.Binary); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	if _, err := user.Lookup(serviceUser); err == nil {
		if out, err := exec.Command("userdel", serviceUser).CombinedOutput(); err != nil {
			return fmt.Errorf("remove the service user %s: %v: %s", serviceUser, err, strings.TrimSpace(string(out)))
		}
	}
	return nil
}
