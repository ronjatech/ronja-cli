package outpost

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// Config is what install writes and the worker reads. It holds no secret
// beyond what a proxy URL may carry; the keys live in their own sealed file.
type Config struct {
	URL       string `json:"url"`
	CAFile    string `json:"caFile,omitempty"`
	Proxy     string `json:"proxy,omitempty"`
	OutpostID string `json:"outpostId"`
	Name      string `json:"name,omitempty"`
	// Reach is the machine's own list, set by whoever installs it.
	Reach Reach `json:"reach"`
	// NoSelfUpdate is IT's opt-out at install: the outpost takes no release
	// the server names, only one IT asks for with ronja-outpost update.
	NoSelfUpdate bool `json:"noSelfUpdate,omitempty"`
}

// Paths are where an installed outpost keeps its files (paths_*.go); tests
// point them at a temporary directory.
type Paths struct {
	Config string
	Key    string
	State  string
	// Binary is where the service runs the program from.
	Binary string
	// Versions holds the releases the outpost updated itself to (versions.go).
	Versions string
	// UpdateRequest is the file ronja-outpost update leaves for the worker.
	UpdateRequest string
}

// ErrNotInstalled is what status, update and run answer on a machine with no
// installed outpost.
var ErrNotInstalled = errors.New("no outpost is installed on this machine; run ronja-outpost install --code … first")

// LoadConfig reads the config at p.
func LoadConfig(p Paths) (*Config, error) {
	b, err := os.ReadFile(p.Config)
	if errors.Is(err, os.ErrNotExist) {
		return nil, ErrNotInstalled
	}
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", p.Config, err)
	}
	var c Config
	if err := json.Unmarshal(b, &c); err != nil {
		return nil, fmt.Errorf("read %s: %w", p.Config, err)
	}
	if c.URL == "" || c.OutpostID == "" {
		return nil, fmt.Errorf("%s names no server or outpost; install again", p.Config)
	}
	return &c, nil
}

func saveConfig(p Paths, c *Config, mode os.FileMode, owner *fileOwner) error {
	b, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(p.Config), 0o755); err != nil {
		return err
	}
	return writeFileAtomic(p.Config, append(b, '\n'), mode, owner)
}
