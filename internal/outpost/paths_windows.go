package outpost

import (
	"os"
	"path/filepath"
)

// DefaultPaths are the Windows locations: the program under Program Files,
// and the config, sealed key and state under ProgramData, in a directory
// whose ACL admits only SYSTEM, Administrators and the service's account.
func DefaultPaths() Paths {
	data := filepath.Join(envOr("ProgramData", `C:\ProgramData`), "Ronja Outpost")
	return Paths{
		Config:        filepath.Join(data, "config.json"),
		Key:           filepath.Join(data, "key.bin"),
		State:         filepath.Join(data, "state.json"),
		Binary:        filepath.Join(envOr("ProgramFiles", `C:\Program Files`), "Ronja Outpost", "ronja-outpost.exe"),
		Versions:      filepath.Join(data, "versions"),
		UpdateRequest: filepath.Join(data, "update-request"),
	}
}

func envOr(name, fallback string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return fallback
}
