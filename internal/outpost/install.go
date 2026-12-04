package outpost

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
)

// InstallOptions are install's flags.
type InstallOptions struct {
	Code     string
	Allow    []string
	AllowAll bool
	DNS      []string
	URL      string
	CAFile   string
	// NoSelfUpdate turns updates the server names off (true) or on again
	// (false); nil keeps what an earlier install chose, off by default.
	NoSelfUpdate *bool
}

// service is the OS's service manager (service_*.go); a test fakes it.
type service interface {
	// prepare puts the program in place and registers the service, stopped,
	// with the user or account it runs as and the directories it owns.
	prepare(p Paths) error
	// owners are who owns the key, and the config and its CA, as install
	// writes them; nil keeps the writer's, where the directory's ACL decides.
	owners() (key, config *fileOwner, err error)
	start() error
	stop() error
	// remove stops and deletes the service, its keys, config and account.
	remove(p Paths) error
	// state is the service's state as the OS reports it.
	state() string
}

// Install links this machine with a code (or, without one, keeps the link
// and its key and replaces the list, or keeps that too when none is given)
// and starts the service.
func Install(ctx context.Context, out io.Writer, opts InstallOptions) error {
	reach, err := ParseReach(opts.Allow, opts.AllowAll, opts.DNS)
	if errors.Is(err, ErrNoList) && strings.TrimSpace(opts.Code) == "" && strings.TrimSpace(strings.Join(opts.DNS, "")) == "" {
		reach, err = Reach{}, nil
	}
	if err != nil {
		return err
	}
	if err := requireAdmin(); err != nil {
		return err
	}
	p := DefaultPaths()
	moved, err := claimDataDir(filepath.Dir(p.Key))
	if err != nil {
		return err
	}
	if moved != "" {
		fmt.Fprintf(out, "%s was not made by an install of the outpost; it is moved aside, unread, to %s.\n", filepath.Dir(p.Key), moved)
	}
	return install(ctx, out, opts, reach, p, osService())
}

func install(ctx context.Context, out io.Writer, opts InstallOptions, reach Reach, p Paths, svc service) error {
	existing, err := LoadConfig(p)
	if err != nil && !errors.Is(err, ErrNotInstalled) {
		return err
	}
	code := strings.TrimSpace(opts.Code)
	if code == "" && existing == nil {
		return errors.New("--code: give the link code an Admin got in Ronja on the Outposts page")
	}
	// An empty reach, which ParseReach never answers, keeps the installed
	// list; a new link needs its list stated.
	keepList := !reach.All && len(reach.Ranges) == 0
	if keepList && code != "" {
		return ErrNoList
	}
	if keepList {
		reach = existing.Reach
	}
	serverURL := strings.TrimSpace(opts.URL)
	switch {
	case serverURL == "" && existing != nil:
		serverURL = existing.URL
	case serverURL == "":
		serverURL = DefaultURL
	}
	if _, err := CheckServerURL(serverURL); err != nil {
		return err
	}
	if code == "" && strings.TrimRight(serverURL, "/") != strings.TrimRight(existing.URL, "/") {
		return fmt.Errorf("this outpost is linked to %s; moving it to %s needs a new link code from there", existing.URL, serverURL)
	}
	proxy := os.Getenv("HTTPS_PROXY")
	if proxy == "" {
		proxy = os.Getenv("https_proxy")
	}
	if proxy == "" && existing != nil {
		proxy = existing.Proxy
	}

	cfg := &Config{URL: serverURL, Proxy: proxy}
	if existing != nil {
		cfg.CAFile, cfg.NoSelfUpdate = existing.CAFile, existing.NoSelfUpdate
	}
	if opts.NoSelfUpdate != nil {
		cfg.NoSelfUpdate = *opts.NoSelfUpdate
	}
	linkCA := cfg.CAFile
	if opts.CAFile != "" {
		if _, err := certPool(opts.CAFile); err != nil {
			return err
		}
		linkCA = opts.CAFile
	}

	// Link (or check the key) before the service is touched, so a code that
	// fails leaves no service registered and an installed one running.
	id, err := machineID()
	if err != nil {
		return err
	}
	var sealed []byte
	if code != "" {
		keys, err := NewKeys()
		if err != nil {
			return err
		}
		client, err := NewClient(serverURL, linkCA, cfg.Proxy)
		if err != nil {
			return err
		}
		ans, err := client.Link(ctx, code, keys, describeMachine(serverURL, id))
		if err != nil {
			// The MSI stops the service before it runs install.
			if existing != nil {
				_ = svc.start()
			}
			return explainLinkError(serverURL, err)
		}
		if sealed, err = SealKeys(keys, id); err != nil {
			return err
		}
		cfg.OutpostID, cfg.Name = ans.OutpostID, ans.Name
	} else {
		if _, err := LoadKeys(p.Key, id); err != nil {
			return err
		}
		cfg.OutpostID, cfg.Name = existing.OutpostID, existing.Name
	}
	cfg.Reach = reach

	spent := func(err error) error {
		if code == "" {
			return err
		}
		return fmt.Errorf("%w (the code is spent: ask an Admin to link the outpost again)", err)
	}
	if err := svc.prepare(p); err != nil {
		return spent(err)
	}
	keyOwner, confOwner, err := svc.owners()
	if err != nil {
		return spent(err)
	}
	if opts.CAFile != "" {
		if cfg.CAFile, err = copyCAFile(opts.CAFile, p, confOwner); err != nil {
			return spent(err)
		}
	}
	if sealed != nil {
		if err := writeFileAtomic(p.Key, sealed, 0o600, keyOwner); err != nil {
			return spent(fmt.Errorf("save the outpost's key: %w", err))
		}
		_ = os.Remove(p.State)
	}
	if err := saveConfig(p, cfg, 0o640, confOwner); err != nil {
		return spent(err)
	}
	if err := svc.start(); err != nil {
		return err
	}
	name := cfg.Name
	if name == "" {
		name = cfg.OutpostID
	}
	if code != "" {
		fmt.Fprintf(out, "Linked as outpost %q; it reports to Ronja from now on. An Admin now confirms this machine in Ronja on the Outposts page.\n", name)
	} else {
		what := "replaced"
		if keepList {
			what = "kept"
		}
		fmt.Fprintf(out, "Outpost %q: the list on this machine is %s and the service restarted. Its key is unchanged.\n", name, what)
	}
	for _, line := range reach.Describe() {
		fmt.Fprintf(out, "  May reach: %s\n", line)
	}
	if cfg.NoSelfUpdate {
		fmt.Fprintln(out, "  Self-update: off; update with ronja-outpost update")
	} else {
		fmt.Fprintln(out, "  Self-update: on, to signed releases Ronja names")
	}
	return nil
}

// copyCAFile copies the proxy's CA beside the config, where the service can
// read it whatever the installer's home directory allows.
func copyCAFile(src string, p Paths, owner *fileOwner) (string, error) {
	b, err := os.ReadFile(src)
	if err != nil {
		return "", fmt.Errorf("--ca-file: %w", err)
	}
	if _, err := certPool(src); err != nil {
		return "", err
	}
	dst := filepath.Join(filepath.Dir(p.Config), "ca.pem")
	if err := writeFileAtomic(dst, b, 0o644, owner); err != nil {
		return "", fmt.Errorf("copy --ca-file: %w", err)
	}
	return dst, nil
}

func explainLinkError(serverURL string, err error) error {
	var api *APIError
	if errors.As(err, &api) {
		if api.Message != "" {
			return fmt.Errorf("linking failed: %s", api.Message)
		}
		return fmt.Errorf("linking failed: %w", api)
	}
	var netErr net.Error
	var opErr *net.OpError
	if errors.As(err, &netErr) || errors.As(err, &opErr) {
		return fmt.Errorf("linking failed: %w. This machine needs outbound HTTPS (port 443) to %s; behind a proxy, set HTTPS_PROXY before installing (on Windows, the WinHTTP proxy also works), and give --ca-file for a proxy that inspects TLS", err, hostOf(serverURL))
	}
	return fmt.Errorf("linking failed: %w", err)
}

func hostOf(serverURL string) string {
	if u, err := CheckServerURL(serverURL); err == nil {
		return u.Host
	}
	return serverURL
}

// Uninstall removes the service, its keys and its config.
func Uninstall(out io.Writer) error {
	if err := requireAdmin(); err != nil {
		return err
	}
	if err := osService().remove(DefaultPaths()); err != nil {
		return err
	}
	fmt.Fprintln(out, "The outpost service, its keys and its config are removed from this machine. An Admin removes the outpost in Ronja.")
	return nil
}
