package outpost

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/url"
	"os"
	"path/filepath"
	"strings"
)

// ForegroundOptions are the debug outpost's flags (devrun).
type ForegroundOptions struct {
	// Code links the folder afresh: new keys, and the old state gone.
	// Without one, the outpost the folder holds runs.
	Code  string
	Allow []string
	DNS   []string
	URL   string
	// Relays replace the relays the server names: https://<host>, or
	// http://<this machine>:<port>.
	Relays []string
	// Dir holds the config, the key sealed under this machine's id, the
	// state and the lock.
	Dir string
	Out io.Writer
}

var errLocked = errors.New("the lock is held")

// Foreground is the debug outpost (claude/design/architecture/outposts.md,
// its exception to signed releases): the worker run in the foreground until
// ctx ends, with no supervisor and no update, printing each step to Out.
func Foreground(ctx context.Context, opts ForegroundOptions) error {
	var relays []*url.URL
	for _, raw := range opts.Relays {
		u, err := CheckServerURL(raw)
		if err != nil || u.Path != "" || u.Scheme == "https" && u.Port() != "" && u.Port() != "443" {
			return fmt.Errorf("--relay %q: a relay is https://<host>, on port 443, or http://<this machine>:<port>", raw)
		}
		relays = append(relays, u)
	}
	code := strings.TrimSpace(opts.Code)
	reach, err := ParseReach(opts.Allow, false, opts.DNS)
	keepList := errors.Is(err, ErrNoList) && code == "" && len(opts.DNS) == 0
	switch {
	case keepList:
	case errors.Is(err, ErrNoList):
		return errors.New("--allow: say what this outpost may reach, once per range: <range>[:<ports>][/udp]")
	case err != nil:
		return err
	}

	if err := os.MkdirAll(opts.Dir, 0o700); err != nil {
		return err
	}
	unlock, err := lockFile(filepath.Join(opts.Dir, "lock"))
	if errors.Is(err, errLocked) {
		return fmt.Errorf("another debug outpost runs from %s; stop it, or give another --dir", opts.Dir)
	}
	if err != nil {
		return err
	}
	defer unlock()

	p := Paths{Config: filepath.Join(opts.Dir, "config.json"), Key: filepath.Join(opts.Dir, "key"), State: filepath.Join(opts.Dir, "state.json")}
	cfg, err := LoadConfig(p)
	if err != nil && !errors.Is(err, ErrNotInstalled) {
		return err
	}
	if code == "" && cfg == nil {
		return fmt.Errorf("--code: %s holds no outpost; give the link code an Admin got in Ronja on the Outposts page", opts.Dir)
	}
	serverURL := strings.TrimRight(strings.TrimSpace(opts.URL), "/")
	if serverURL == "" && cfg != nil {
		serverURL = cfg.URL
	}
	if _, err := CheckServerURL(serverURL); err != nil {
		return err
	}
	if code == "" && serverURL != strings.TrimRight(cfg.URL, "/") {
		return fmt.Errorf("%s holds an outpost linked to %s; linking to %s needs a link code from there", opts.Dir, cfg.URL, serverURL)
	}
	id, err := machineID()
	if err != nil {
		return err
	}
	client, err := NewClient(serverURL, "", "")
	if err != nil {
		return err
	}

	var keys *Keys
	if code != "" {
		if keys, err = NewKeys(); err != nil {
			return err
		}
		ans, err := client.Link(ctx, code, keys, describeMachine(serverURL, id))
		if err != nil {
			return explainLinkError(serverURL, err)
		}
		sealed, err := SealKeys(keys, id)
		if err != nil {
			return err
		}
		if err := writeFileAtomic(p.Key, sealed, 0o600, nil); err != nil {
			return fmt.Errorf("save the outpost's key: %w (the code is spent: ask an Admin to link the outpost again)", err)
		}
		if err := os.Remove(p.State); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		cfg = &Config{URL: serverURL, OutpostID: ans.OutpostID, Name: ans.Name}
		fmt.Fprintf(opts.Out, "Linked as outpost %q (%s). An Admin now confirms this machine in Ronja on the Outposts page.\n", ans.Name, ans.OutpostID)
	} else if keys, err = LoadKeys(p.Key, id); err != nil {
		return err
	}
	if !keepList {
		cfg.Reach = reach
	}
	if err := saveConfig(p, cfg, 0o600, nil); err != nil {
		return err
	}

	lg := log.New(opts.Out, "", log.Ltime)
	network, err := NewNetwork(cfg, keys, lg.Printf)
	if err != nil {
		return err
	}
	network.relayURLs, network.debugf = relays, lg.Printf
	fmt.Fprintf(opts.Out, "Outpost %s reports to %s from %s, and never updates itself.\n", cfg.OutpostID, cfg.URL, opts.Dir)
	for _, line := range cfg.Reach.Describe() {
		fmt.Fprintf(opts.Out, "  May reach: %s\n", line)
	}
	for _, u := range relays {
		fmt.Fprintf(opts.Out, "  Relay: %s, in place of those Ronja names\n", u)
	}
	w := &Worker{Config: cfg, Keys: keys, MachineID: id, System: osSystem(), Client: client, StatePath: p.State, Network: network, debugf: lg.Printf}
	return w.Run(ctx)
}
