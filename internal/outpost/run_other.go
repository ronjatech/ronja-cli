//go:build !windows

package outpost

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"syscall"
)

// RunService is `run`: the supervisor in the foreground, as systemd runs it.
// It exits with ExitRevoked once the outpost is revoked, which the unit does
// not restart.
func RunService() int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	err := supervise(ctx)
	switch {
	case errors.Is(err, ErrRevoked):
		fmt.Fprintln(os.Stderr, "ronja-outpost:", err)
		return ExitRevoked
	case err != nil:
		fmt.Fprintln(os.Stderr, "ronja-outpost:", err)
		return 1
	}
	return 0
}
