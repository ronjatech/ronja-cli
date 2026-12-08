package outpost

import (
	"encoding/json"
	"os"
	"time"
)

// State is what the worker last learned, for status to print. It is a view,
// not a record: the server holds the outpost's state.
type State struct {
	Version      string     `json:"version"`
	UpdatedAt    time.Time  `json:"updatedAt"`
	LastReportAt *time.Time `json:"lastReportAt,omitempty"`
	// Confirmed and Revoked are the last report's answer.
	Confirmed bool    `json:"confirmed"`
	Revoked   bool    `json:"revoked"`
	LastError string  `json:"lastError,omitempty"`
	Checks    []Check `json:"checks,omitempty"`
	// Relays are the relays the last report's answer named, and whether the
	// outpost held each when it saved.
	Relays []RelayNote `json:"relays,omitempty"`
	// Update is the last update this worker tried.
	Update *UpdateNote `json:"update,omitempty"`
}

// UpdateNote is how an update the worker tried ended.
type UpdateNote struct {
	At   time.Time `json:"at"`
	Note string    `json:"note"`
	// Failed is a release refused, or one that could not be fetched.
	Failed bool `json:"failed,omitempty"`
}

// LoadState reads the state file; a missing or unreadable one reads as empty.
func LoadState(path string) State {
	var s State
	if b, err := os.ReadFile(path); err == nil {
		_ = json.Unmarshal(b, &s)
	}
	return s
}

func saveState(path string, s State) error {
	b, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(path, append(b, '\n'), 0o644, nil)
}
