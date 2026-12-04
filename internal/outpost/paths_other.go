//go:build !windows

package outpost

import (
	"os"
	"path/filepath"
	"strings"
)

// DefaultPaths are the Linux locations: the config under /etc, readable by
// the service user; the key and state under /var/lib, the service user's own.
func DefaultPaths() Paths {
	return Paths{
		Config: "/etc/ronja-outpost/config.json",
		Key:    "/var/lib/ronja-outpost/key",
		State:  "/var/lib/ronja-outpost/state.json",
		Binary: installedBinary(),
		// Under the service user's own directory, the one the unit lets it
		// write: the worker stages a release there, the supervisor runs it.
		Versions:      "/var/lib/ronja-outpost/versions",
		UpdateRequest: "/var/lib/ronja-outpost/update-request",
	}
}

// installedBinary is the package's binary when a .deb or .rpm put it in
// /usr/bin, otherwise /usr/local/bin, where install copies itself.
func installedBinary() string {
	if exe, err := os.Executable(); err == nil {
		if resolved, err := filepath.EvalSymlinks(exe); err == nil && strings.HasPrefix(resolved, "/usr/bin/") {
			return resolved
		}
	}
	return "/usr/local/bin/ronja-outpost"
}
