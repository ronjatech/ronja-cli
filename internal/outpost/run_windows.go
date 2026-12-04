package outpost

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"

	"golang.org/x/sys/windows/svc"
)

// RunService is `run`: under the service manager, the service; from a
// prompt, the supervisor in the foreground.
func RunService() int {
	isService, err := svc.IsWindowsService()
	if err != nil {
		fmt.Fprintln(os.Stderr, "ronja-outpost:", err)
		return 1
	}
	if !isService {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
		defer stop()
		if err := supervise(ctx); err != nil {
			fmt.Fprintln(os.Stderr, "ronja-outpost:", err)
			if errors.Is(err, ErrRevoked) {
				return ExitRevoked
			}
			return 1
		}
		return 0
	}
	if err := svc.Run(ServiceName, serviceHandler{}); err != nil {
		return 1
	}
	return 0
}

type serviceHandler struct{}

// Execute stops the service with code 0 once the outpost is revoked, which
// the recovery actions do not restart; any other end of the supervisor is a
// failure, which they do.
func (serviceHandler) Execute(_ []string, req <-chan svc.ChangeRequest, status chan<- svc.Status) (bool, uint32) {
	status <- svc.Status{State: svc.StartPending}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- supervise(ctx) }()
	status <- svc.Status{State: svc.Running, Accepts: svc.AcceptStop | svc.AcceptShutdown}
	for {
		select {
		case err := <-done:
			if err == nil || errors.Is(err, ErrRevoked) {
				return false, 0
			}
			return true, 1
		case c := <-req:
			switch c.Cmd {
			case svc.Interrogate:
				status <- c.CurrentStatus
			case svc.Stop, svc.Shutdown:
				status <- svc.Status{State: svc.StopPending}
				cancel()
				<-done
				return false, 0
			}
		}
	}
}
