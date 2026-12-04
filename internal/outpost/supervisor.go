package outpost

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"time"
)

// process is a running worker.
type process interface {
	// Wait blocks until the worker exits and answers its exit code. It is
	// called once.
	Wait() int
	// Stop asks the worker to end, and kills it if it does not.
	Stop()
}

// Supervisor is the installed service: it runs the worker as a child process
// and starts it again with backoff whenever it exits, until the service stops
// or the worker exits with ExitRevoked. It changes only on reinstall.
//
// It also owns the update swap. The worker runs the installed program, or the
// release it last updated to under Versions. When the worker stages a new
// release (versions.go) and exits with ExitUpdate, the supervisor checks the
// release's signature again, starts it, and keeps it only if it reports
// within TrialWindow; otherwise it records it as failed and starts the old
// one again. It checks the kept release again before every start too.
type Supervisor struct {
	Start func(ctx context.Context, binary string) (process, error)
	Logf  func(format string, args ...any)
	// Installed is the program the service runs from.
	Installed string
	// Versions is the versions directory (versions.go).
	Versions string
	// Reported answers whether version made a successful report since then.
	Reported func(version string, since time.Time) bool

	now   func() time.Time
	sleep func(context.Context, time.Duration) bool
}

const (
	restartFirst = time.Second
	restartMax   = time.Minute
	// stableAfter is how long a worker must run before its exit counts as
	// a fresh failure rather than the next in a crash loop.
	stableAfter = 2 * time.Minute
	// TrialWindow is how long a new release has to make a successful report
	// before the supervisor returns to the old one.
	TrialWindow = 2 * time.Minute
	trialPoll   = 2 * time.Second
	// maxAttempts bounds how often a trial starts when the whole service
	// stops before it reports, which no rollback inside one run catches.
	maxAttempts = 3
	// rolledBack is runOnce's code for a trial that ended in a return to the
	// old release, which fail has logged.
	rolledBack = -1000
)

// Run supervises until ctx ends (nil) or the worker says the outpost is
// revoked (ErrRevoked).
func (s *Supervisor) Run(ctx context.Context) error {
	if s.now == nil {
		s.now = time.Now
	}
	if s.sleep == nil {
		s.sleep = sleepCtx
	}
	if s.Logf == nil {
		s.Logf = func(string, ...any) {}
	}
	u := loadUpdate(s.Versions)
	if u.Trial != "" && readVersionFile(s.path(nextFile)) == "" {
		// The service stopped during a trial: try it again.
		_ = writeVersionFile(s.path(nextFile), u.Trial)
	}
	var delay time.Duration
	for {
		started := s.now()
		code, stopped, err := s.runOnce(ctx)
		if stopped {
			return nil
		}
		if code == ExitRevoked {
			return ErrRevoked
		}
		switch {
		case err != nil:
			s.Logf("start the worker: %v", err)
		case code == rolledBack:
		case code == ExitUpdate && readVersionFile(s.path(nextFile)) != "":
			continue
		default:
			s.Logf("the worker exited with status %d", code)
		}
		if s.now().Sub(started) >= stableAfter || delay == 0 {
			delay = restartFirst
		} else {
			delay = min(delay*2, restartMax)
		}
		s.Logf("starting the worker again in %s", delay)
		if !s.sleep(ctx, delay) {
			return nil
		}
	}
}

func (s *Supervisor) path(name string) string { return filepath.Join(s.Versions, name) }

func (s *Supervisor) binary(version string) string {
	if version == "" {
		return s.Installed
	}
	return filepath.Join(s.Versions, version, exeName())
}

// runOnce runs one worker to its end: the staged release on trial when there
// is one, otherwise the current release once it checks again. A kept release
// that no longer checks was changed on disk after it was kept; it is
// recorded as failed and the installed program runs instead.
//
// It is the only place that removes old releases, since no worker runs here
// to be staging one.
func (s *Supervisor) runOnce(ctx context.Context) (code int, stopped bool, err error) {
	next := readVersionFile(s.path(nextFile))
	u := loadUpdate(s.Versions)
	cleanVersions(s.Versions, u.Current, u.Previous, next)
	if next != "" {
		return s.trial(ctx, next)
	}
	_ = os.Remove(s.path(nextFile))
	if kept := u.Current; kept != "" {
		if err := verifyStaged(s.Versions, kept); err != nil {
			u.Current = ""
			s.fail(u, kept, fmt.Sprintf("REFUSED the kept release %s, which no longer matches its signed checksum: %v; the installed program %s runs instead", kept, err, Version))
		}
	}
	p, err := s.Start(ctx, s.binary(u.Current))
	if err != nil {
		return 0, false, err
	}
	code, stopped = waitOrStop(ctx, p, exitOf(p))
	return code, stopped, nil
}

// trial starts version and keeps it once it reports; it returns to the old
// release when the new one fails its check, exits, or stays silent for
// TrialWindow.
func (s *Supervisor) trial(ctx context.Context, version string) (int, bool, error) {
	u := loadUpdate(s.Versions)
	old := u.running()
	// Trial stands for next from here, so the release is tried once and IT's
	// update sees a trial in progress throughout.
	if u.Trial != version {
		u.Trial, u.Attempts = version, 0
	}
	if u.Attempts >= maxAttempts {
		s.fail(u, version, fmt.Sprintf("%s was started %d times and the service stopped each time before it reported; %s runs again", version, u.Attempts, old))
		return rolledBack, false, nil
	}
	u.Attempts++
	if err := saveUpdate(s.Versions, u); err != nil {
		s.Logf("record the trial of %s: %v", version, err)
	}
	_ = os.Remove(s.path(nextFile))
	if err := verifyStaged(s.Versions, version); err != nil {
		s.fail(u, version, fmt.Sprintf("%s was refused: %v; %s runs on", version, err, old))
		return rolledBack, false, nil
	}
	s.Logf("trying %s; it must report within %s, or %s runs again", version, TrialWindow, old)
	started := s.now()
	p, err := s.Start(ctx, s.binary(version))
	if err != nil {
		s.fail(u, version, fmt.Sprintf("%s did not start: %v; %s runs again", version, err, old))
		return rolledBack, false, nil
	}
	done := exitOf(p)
	for {
		select {
		case code := <-done:
			if code == ExitRevoked {
				u.Trial, u.Attempts = "", 0
				_ = saveUpdate(s.Versions, u)
				return code, false, nil
			}
			// A release that reported and exited within one poll, as it
			// does when it stages the next release at once, reported.
			if s.Reported != nil && s.Reported(version, started) {
				s.keep(u, version)
				return code, false, nil
			}
			s.fail(u, version, fmt.Sprintf("%s exited with status %d before it reported; %s runs again", version, code, old))
			return rolledBack, false, nil
		default:
		}
		if s.Reported != nil && s.Reported(version, started) {
			s.keep(u, version)
			code, stopped := waitOrStop(ctx, p, done)
			return code, stopped, nil
		}
		if s.now().Sub(started) >= TrialWindow {
			p.Stop()
			<-done
			s.fail(u, version, fmt.Sprintf("%s did not report within %s; %s runs again", version, TrialWindow, old))
			return rolledBack, false, nil
		}
		if !s.sleep(ctx, trialPoll) {
			p.Stop()
			<-done
			_ = writeVersionFile(s.path(nextFile), version)
			return 0, true, nil
		}
	}
}

func (s *Supervisor) keep(u updateState, version string) {
	if u.Current != version {
		u.Previous = u.Current
	}
	u.Current, u.Trial, u.Attempts, u.At = version, "", 0, s.now()
	u.Note = fmt.Sprintf("updated to %s: it reported within %s", version, TrialWindow)
	if err := saveUpdate(s.Versions, u); err != nil {
		s.Logf("record the update to %s: %v", version, err)
	}
	if readVersionFile(s.path(failedFile)) == version {
		_ = os.Remove(s.path(failedFile))
	}
	s.Logf("%s", u.Note)
}

func (s *Supervisor) fail(u updateState, version, note string) {
	u.Trial, u.Attempts, u.Note, u.At = "", 0, note, s.now()
	if err := saveUpdate(s.Versions, u); err != nil {
		s.Logf("record the failed update to %s: %v", version, err)
	}
	if err := writeVersionFile(s.path(failedFile), version); err != nil {
		s.Logf("record %s as failed: %v", version, err)
	}
	if version != u.Current && version != u.Previous {
		_ = os.RemoveAll(filepath.Join(s.Versions, version))
	}
	s.Logf("%s", note)
}

func exitOf(p process) <-chan int {
	done := make(chan int, 1)
	go func() { done <- p.Wait() }()
	return done
}

// waitOrStop waits for done, stopping p when ctx ends first.
func waitOrStop(ctx context.Context, p process, done <-chan int) (code int, stopped bool) {
	select {
	case code := <-done:
		return code, false
	case <-ctx.Done():
		p.Stop()
		<-done
		return 0, true
	}
}

// reportedSince reads the worker's state file: version made a successful
// report at or after since. Not strictly after: Windows' clock can stamp the
// trial's start and a fast first report alike.
func reportedSince(statePath string) func(string, time.Time) bool {
	return func(version string, since time.Time) bool {
		st := LoadState(statePath)
		return st.Version == version && st.LastReportAt != nil && !st.LastReportAt.Before(since)
	}
}

// ExecWorker starts `<binary> run --worker` as the worker, its output on the
// supervisor's.
func ExecWorker(_ context.Context, binary string) (process, error) {
	cmd := exec.Command(binary, "run", "--worker")
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	prepareChild(cmd)
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start %s: %w", binary, err)
	}
	if err := adoptChild(cmd); err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return nil, err
	}
	return &execProcess{cmd: cmd}, nil
}

type execProcess struct{ cmd *exec.Cmd }

func (p *execProcess) Wait() int {
	err := p.cmd.Wait()
	if p.cmd.ProcessState != nil {
		return p.cmd.ProcessState.ExitCode()
	}
	if err != nil {
		return -1
	}
	return 0
}

func (p *execProcess) Stop() { stopChild(p.cmd) }
