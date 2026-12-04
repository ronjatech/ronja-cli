package outpost

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/ronjatech/ronja-cli/internal/update"
)

// The versions directory holds the releases an outpost updated itself to,
// one folder each (<versions>/v1.2.3/ronja-outpost with its release.json),
// and three small files:
//
//   - update.json: which release the worker runs, written only by the
//     supervisor (updateState);
//   - next: a release the worker fetched and checked, for the supervisor to
//     try; written by the worker just before it exits with ExitUpdate;
//   - failed: the last release that was refused or did not report in time,
//     which every report names for failedFor so the server stops asking for
//     it (readFailed).
//
// The installed program is the supervisor and never changes here.
const (
	updateFile   = "update.json"
	nextFile     = "next"
	failedFile   = "failed"
	releaseJSON  = "release.json"
	workerBinary = "ronja-outpost"
	// failedFor is how long a failed release stays failed: long enough that
	// a broken release is not tried at every report, short enough that one
	// that failed only because the network or Ronja was down during the
	// rollout is tried again the next day.
	failedFor = 24 * time.Hour
)

// updateState is update.json.
type updateState struct {
	// Supervisor is the installed program's version that wrote this state.
	// Under another (a reinstall, a package upgrade) the state reads as
	// empty, so the worker starts again from the installed program.
	Supervisor string `json:"supervisor"`
	// Current is the release the worker runs; "" is the installed program.
	Current string `json:"current,omitempty"`
	// Previous is the release before Current, kept on disk.
	Previous string `json:"previous,omitempty"`
	// Trial is the release on trial now, until it reports or 2 minutes pass.
	Trial string `json:"trial,omitempty"`
	// Attempts is how many times Trial was started, a start the whole
	// service died during among them.
	Attempts int `json:"attempts,omitempty"`
	// Note is the last update's outcome, in words, written At.
	Note string    `json:"note,omitempty"`
	At   time.Time `json:"at,omitempty"`
}

func exeName() string {
	if isWindows {
		return workerBinary + ".exe"
	}
	return workerBinary
}

// loadUpdate is update.json as the supervisor of this version reads it.
func loadUpdate(dir string) updateState {
	u := readUpdateState(dir)
	if u.Supervisor != Version {
		return updateState{Supervisor: Version}
	}
	return u
}

// readUpdateState is update.json whichever version wrote it, for a program
// that watches the service rather than runs it (ronja-outpost update).
func readUpdateState(dir string) updateState {
	var u updateState
	if b, err := os.ReadFile(filepath.Join(dir, updateFile)); err == nil {
		_ = json.Unmarshal(b, &u)
	}
	for _, v := range []*string{&u.Current, &u.Previous, &u.Trial} {
		if *v != "" && !update.IsRelease(*v) {
			*v = ""
		}
	}
	return u
}

func saveUpdate(dir string, u updateState) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	u.Supervisor = Version
	b, err := json.MarshalIndent(u, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(filepath.Join(dir, updateFile), append(b, '\n'), 0o644, nil)
}

// running is the version the worker runs under u: Current, or else the
// installed program that wrote u.
func (u updateState) running() string {
	switch {
	case u.Current != "":
		return u.Current
	case u.Supervisor != "":
		return u.Supervisor
	}
	return Version
}

// readVersionFile reads next or failed: a release version, or "".
func readVersionFile(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	if v := strings.TrimSpace(string(b)); update.IsRelease(v) {
		return v
	}
	return ""
}

// readFailed is the failed release, until failedFor after it was recorded.
func readFailed(dir string, now time.Time) string {
	path := filepath.Join(dir, failedFile)
	fi, err := os.Stat(path)
	if err != nil || now.Sub(fi.ModTime()) >= failedFor {
		return ""
	}
	return readVersionFile(path)
}

func writeVersionFile(path, version string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return writeFileAtomic(path, []byte(version+"\n"), 0o644, nil)
}

// stageRelease moves a fetched and checked release file (tmp, in dir) into
// its own folder with its release.json, where the supervisor checks it again
// before it runs it.
func stageRelease(dir string, rel Release, tmp string) error {
	if !update.IsRelease(rel.Version) {
		return fmt.Errorf("%s is not a release version", update.Safe(rel.Version))
	}
	vdir := filepath.Join(dir, rel.Version)
	if err := os.RemoveAll(vdir); err != nil {
		return err
	}
	if err := os.MkdirAll(vdir, 0o755); err != nil {
		return err
	}
	b, err := json.Marshal(rel)
	if err != nil {
		return err
	}
	if err := writeFileAtomic(filepath.Join(vdir, releaseJSON), b, 0o644, nil); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(vdir, exeName()))
}

// verifyStaged checks a staged release again: its signature with this
// program's keys, then its file against the signed checksum of this
// platform's file of version, whatever name release.json gives it. The
// supervisor then starts the file by its path, not the file checked here.
// See BL-dbd9.
func verifyStaged(dir, version string) error {
	vdir := filepath.Join(dir, version)
	b, err := os.ReadFile(filepath.Join(vdir, releaseJSON))
	if err != nil {
		return refused("release %s is not staged: %v", version, err)
	}
	var rel Release
	if err := json.Unmarshal(b, &rel); err != nil || rel.Version != version {
		return refused("release %s's record is unreadable", version)
	}
	rel.File = ReleaseFile(version, Platform())
	return rel.verifyFile(filepath.Join(vdir, exeName()))
}

// cleanVersions removes every release folder but keep's, and any file a
// fetch left behind, which only a moment with no worker allows.
func cleanVersions(dir string, keep ...string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		name := e.Name()
		switch {
		case e.IsDir() && update.IsRelease(name):
			kept := false
			for _, k := range keep {
				kept = kept || k == name
			}
			if !kept {
				_ = os.RemoveAll(filepath.Join(dir, name))
			}
		case strings.HasPrefix(name, ".ronja-outpost-update-"):
			_ = os.Remove(filepath.Join(dir, name))
		}
	}
}

// errUpdateStaged is the worker's answer once it staged a release for the
// supervisor to try; it exits with ExitUpdate.
var errUpdateStaged = errors.New("a new release is staged for the supervisor to try")
