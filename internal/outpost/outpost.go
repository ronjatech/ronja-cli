// Package outpost is the ronja-outpost program: a service a company installs
// on a machine inside its own network, which links to Ronja with a one-time
// code and then reports every 5 minutes (claude/design/architecture/outposts.md).
//
// The installed service is a small supervisor (supervisor.go) that runs the
// worker (worker.go) as a child process and restarts it with backoff, so the
// part that changes only on reinstall stays small. The worker holds no Ronja
// access: its key opens only the outpost's own routes.
//
// It talks only to the server and the relays, over HTTPS, and never imports
// internal/api, whose client carries a person's Ronja credential.
package outpost

import (
	"errors"
	"runtime"
	"time"
)

// Version is stamped by the release (.goreleaser.yaml ldflags).
var Version = "dev"

const (
	// DefaultURL is the server an outpost links to unless --url names another.
	DefaultURL = "https://cloud.ronja.tech"

	// ReportEvery is the report interval the server's quiet rule assumes.
	ReportEvery = 5 * time.Minute

	// ExitRevoked is the worker's and the Linux service's exit status once the
	// outpost is revoked. The systemd unit lists it in RestartPreventExitStatus,
	// so Restart=always does not start a revoked outpost again.
	ExitRevoked = 78

	// ExitUpdate is the worker's exit status once it staged a release for
	// the supervisor to try (supervisor.go).
	ExitUpdate = 75
)

const isWindows = runtime.GOOS == "windows"

// ErrRevoked is the worker's answer when the server says the outpost was
// revoked or removed. It never runs again on this machine.
var ErrRevoked = errors.New("this outpost was revoked in Ronja; the service stays stopped. An Admin makes a new outpost, and you install again with its code")
