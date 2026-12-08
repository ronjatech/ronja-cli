package outpost

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"os/signal"
	"syscall"
)

// RunWorker is `run --worker`: it loads the config and keys and reports until
// stopped. Its exit status tells the supervisor whether to start it again.
func RunWorker() int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	p := DefaultPaths()
	err := runWorker(ctx, p)
	switch {
	case errors.Is(err, ErrRevoked):
		fmt.Fprintln(os.Stderr, "ronja-outpost:", err)
		return ExitRevoked
	case errors.Is(err, errUpdateStaged):
		return ExitUpdate
	case err != nil:
		fmt.Fprintln(os.Stderr, "ronja-outpost:", err)
		st := LoadState(p.State)
		st.Version, st.LastError = Version, err.Error()
		_ = saveState(p.State, st)
		return 1
	}
	return 0
}

func runWorker(ctx context.Context, p Paths) error {
	cfg, err := LoadConfig(p)
	if err != nil {
		return err
	}
	id, err := machineID()
	if err != nil {
		return err
	}
	keys, err := LoadKeys(p.Key, id)
	if err != nil {
		return err
	}
	client, err := NewClient(cfg.URL, cfg.CAFile, cfg.Proxy)
	if err != nil {
		return err
	}
	network, err := NewNetwork(cfg, keys, log.New(os.Stderr, "ronja-outpost: ", 0).Printf)
	if err != nil {
		return err
	}
	w := &Worker{Config: cfg, Keys: keys, MachineID: id, System: osSystem(), Client: client, Releases: client,
		StatePath: p.State, Versions: p.Versions, RequestPath: p.UpdateRequest, Network: network}
	return w.Run(ctx)
}

// supervise runs the worker under the supervisor until ctx ends.
func supervise(ctx context.Context) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	logger := log.New(os.Stderr, "ronja-outpost: ", 0)
	p := DefaultPaths()
	s := &Supervisor{Start: ExecWorker, Logf: logger.Printf, Installed: exe, Versions: p.Versions, Reported: reportedSince(p.State)}
	return s.Run(ctx)
}
