package outpost

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// linuxTestService is the systemd service with its systemctl and useradd
// steps faked, so what it does to files runs as it would under root.
type linuxTestService struct {
	systemdService
	f *fakeService
}

func (s linuxTestService) prepare(p Paths) error { return s.f.prepare(p) }
func (s linuxTestService) start() error          { return s.f.start() }
func (s linuxTestService) stop() error           { return s.f.stop() }
func (s linuxTestService) remove(p Paths) error  { return s.f.remove(p) }
func (s linuxTestService) state() string         { return s.f.state() }

// The service user owns its state directory, so it can put a link where the
// key or the state file was; installing again as root must not follow it.
func TestInstallingAgainFollowsNoLinkInTheServicesDirectory(t *testing.T) {
	links := 0
	srv := fakeServer(t, &links)
	defer srv.Close()
	old := machineID
	t.Cleanup(func() { machineID = old })
	machineID = func() (string, error) { return "machine-a", nil }

	// A group of ours other than our own stands for the service's, so a
	// chown that follows the link shows in the target's group.
	gid := os.Getgid()
	serviceGID := gid
	if groups, err := os.Getgroups(); err == nil {
		for _, g := range groups {
			if g != gid {
				serviceGID = g
				break
			}
		}
	}
	if serviceGID == gid {
		t.Log("no second group: only the targets' modes are checked")
	}
	svc := linuxTestService{
		systemdService: systemdService{ids: func() (int, int, error) { return os.Getuid(), serviceGID, nil }},
		f:              &fakeService{},
	}
	dir := t.TempDir()
	p := Paths{Config: filepath.Join(dir, "etc", "config.json"), Key: filepath.Join(dir, "var", "key"), State: filepath.Join(dir, "var", "state.json")}
	all, _ := ParseReach(nil, true, nil)
	ctx := context.Background()
	if err := install(ctx, io.Discard, InstallOptions{Code: "QX7F-29KD-M4TA", URL: srv.URL}, all, p, svc); err != nil {
		t.Fatal(err)
	}
	if st := statT(t, p.Key); st.Gid != uint32(serviceGID) || os.FileMode(st.Mode).Perm() != 0o600 {
		t.Fatalf("the key: group %d mode %o, want %d and 600", st.Gid, os.FileMode(st.Mode).Perm(), serviceGID)
	}
	if st := statT(t, p.Config); st.Gid != uint32(serviceGID) || os.FileMode(st.Mode).Perm() != 0o640 {
		t.Fatalf("the config: group %d mode %o, want %d and 640", st.Gid, os.FileMode(st.Mode).Perm(), serviceGID)
	}

	outside := t.TempDir()
	targetKey, targetState := filepath.Join(outside, "key"), filepath.Join(outside, "state")
	key, err := os.ReadFile(p.Key)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{targetKey, targetState} {
		if err := os.WriteFile(f, key, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(f, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	_ = os.Remove(p.Key)
	_ = os.Remove(p.State)
	if err := os.Symlink(targetKey, p.Key); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(targetState, p.State); err != nil {
		t.Fatal(err)
	}

	if err := install(ctx, io.Discard, InstallOptions{}, all, p, svc); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{targetKey, targetState} {
		st := statT(t, f)
		if st.Gid != uint32(gid) || os.FileMode(st.Mode).Perm() != 0o644 {
			t.Errorf("%s, behind a link: group %d mode %o, want %d and 644 unchanged", filepath.Base(f), st.Gid, os.FileMode(st.Mode).Perm(), gid)
		}
	}
}

func statT(t *testing.T, path string) *syscall.Stat_t {
	t.Helper()
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return fi.Sys().(*syscall.Stat_t)
}
