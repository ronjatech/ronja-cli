package outpost

import (
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/ronjatech/ronja-cli/internal/update"
)

// reporter is the server half of a report; a test fakes it.
type reporter interface {
	Report(ctx context.Context, outpostID string, key ed25519.PrivateKey, r Report) (ReportAnswer, error)
}

// releaser is the server half of an update (update.go); a test fakes it.
type releaser interface {
	FetchRelease(ctx context.Context, outpostID string, key ed25519.PrivateKey, version, platform, dir string) (string, Release, error)
	Download(ctx context.Context, platform, dir string) (string, Release, error)
}

// Worker reports to the server every ReportEvery, and backs off with jitter
// when a report fails.
//
// It also fetches the releases the server names in its answers, or the
// newest when IT asks with ronja-outpost update, checks them and stages them
// for the supervisor to try (supervisor.go); it never runs one itself.
type Worker struct {
	Config    *Config
	Keys      *Keys
	MachineID string
	System    string
	Client    reporter
	Releases  releaser
	StatePath string
	// Versions is the versions directory; "" takes no update.
	Versions string
	// RequestPath is where ronja-outpost update leaves its request.
	RequestPath string
	// Network is the outpost's tunnel; nil holds none.
	Network *Network
	// debugf, set only by Foreground, prints each report and its answer.
	debugf func(format string, args ...any)

	now   func() time.Time
	sleep func(context.Context, time.Duration) bool
	// retry holds back fetches of a release the server names after one
	// failed. It lives as long as the worker: a restart tries at once.
	retry fetchRetry
}

const (
	backoffFirst = 10 * time.Second
	backoffMax   = ReportEvery
	// reportTimeout and downloadTimeout bound a request whose answer
	// stalls after its headers, as a proxy that holds the body does: the
	// report loop waits on both, and the server's quiet rule on the loop.
	reportTimeout   = time.Minute
	downloadTimeout = 10 * time.Minute
)

// fetchRetry is the wait before a release is fetched again: 5 minutes after
// its first failed fetch, 30 after its second, then 2 hours. A fetch that
// fails is never recorded as a failed release, so a busy server or a proxy
// that cuts long downloads only slows an update, never suppresses it.
type fetchRetry struct {
	version  string
	failures int
	after    time.Time
}

var fetchRetryWaits = []time.Duration{5 * time.Minute, 30 * time.Minute, 2 * time.Hour}

func (r *fetchRetry) allows(version string, now time.Time) bool {
	return r.version != version || !now.Before(r.after)
}

// failed records a failed fetch of version and answers the wait before the
// next.
func (r *fetchRetry) failed(version string, now time.Time) time.Duration {
	if r.version != version {
		*r = fetchRetry{version: version}
	}
	wait := fetchRetryWaits[min(r.failures, len(fetchRetryWaits)-1)]
	r.failures++
	r.after = now.Add(wait)
	return wait
}

// Run reports until ctx ends (nil), the server says the outpost is revoked
// (ErrRevoked, after recording it so a restart stops at once), or it staged
// a release (errUpdateStaged).
func (w *Worker) Run(ctx context.Context) error {
	if w.now == nil {
		w.now = time.Now
	}
	now, sleep := w.now, w.sleep
	if sleep == nil {
		sleep = sleepCtx
	}
	st := LoadState(w.StatePath)
	if st.Revoked {
		return ErrRevoked
	}
	if w.Network != nil {
		defer w.Network.Close()
	}
	requested := w.requested()
	failures := 0
	for {
		r := Report{
			Version:       Version,
			System:        w.System,
			MachineID:     w.MachineID,
			Reach:         w.Config.Reach,
			Checks:        RunChecks(ctx, w.Config.Reach),
			SelfUpdate:    w.selfUpdate(),
			FailedVersion: w.failedVersion(now()),
		}
		if w.Network != nil {
			r.Tunnels = w.Network.Tunnels()
		}
		rctx, cancel := context.WithTimeout(ctx, reportTimeout)
		ans, err := w.Client.Report(rctx, w.Config.OutpostID, w.Keys.Outpost, r)
		cancel()
		if ctx.Err() != nil {
			return nil
		}
		w.debugReport(r, ans, err)
		at := now()
		st.Version, st.UpdatedAt = Version, at
		var wait time.Duration
		if err != nil {
			failures++
			st.LastError = explainReportError(err)
			wait = backoffDelay(failures)
		} else {
			failures = 0
			st.LastReportAt, st.Confirmed, st.Revoked, st.LastError, st.Checks = &at, ans.Confirmed, ans.Revoked, "", r.Checks
			wait = jitter(ReportEvery, 0.1)
			w.applyNetwork(ans, &st)
		}
		// The report is saved first: it is what keeps this release on trial.
		_ = saveState(w.StatePath, st)
		if st.Revoked {
			if requested {
				_ = os.Remove(w.RequestPath)
			}
			return ErrRevoked
		}
		// At most one update runs between two reports, and its time comes
		// off the wait, so the next report starts at most max(wait, update)
		// after this one ended: under about 11.2 minutes from this report's
		// start (checks ~12 s, report 1 minute, update 10), inside the
		// server's 15-minute quiet line. A staged release whose trial never
		// reports adds the trial window: about 13.3 minutes.
		var updated, staged bool
		switch v := ans.WantedVersion; {
		case requested:
			requested, updated = false, true
			staged = w.update(ctx, "", &st)
			_ = os.Remove(w.RequestPath)
		// Any signed release the server names is taken, an older one too.
		// See BL-e831.
		case err == nil && r.SelfUpdate && v != Version && v != r.FailedVersion && update.IsRelease(v) && w.retry.allows(v, now()):
			updated = true
			staged = w.update(ctx, v, &st)
		}
		if updated {
			// A state file the worker cannot write must not stop the
			// reports the server's quiet rule depends on; status says it
			// is stale.
			_ = saveState(w.StatePath, st)
			if staged {
				return errUpdateStaged
			}
			wait = max(0, wait-now().Sub(at))
		}
		if !sleep(ctx, wait) {
			return nil
		}
	}
}

// applyNetwork holds the relays the answer names while the outpost is
// confirmed and not revoked, and none otherwise. A failed report changes
// nothing: a server outage drops no tunnel.
func (w *Worker) applyNetwork(ans ReportAnswer, st *State) {
	if w.Network == nil {
		return
	}
	relays := ans.Relays
	if !ans.Confirmed || ans.Revoked {
		relays = nil
	}
	if err := w.Network.Set(relays, ans.PassKey); err != nil {
		st.LastError = "the tunnel: " + err.Error()
	}
	st.Relays = w.Network.Relays()
}

func (w *Worker) debugReport(r Report, ans ReportAnswer, err error) {
	if w.debugf == nil {
		return
	}
	answering := 0
	for _, c := range r.Checks {
		if c.Answers {
			answering++
		}
	}
	sent := fmt.Sprintf("report: version %s, %d relays held, %d of %d checks answer", r.Version, r.Tunnels, answering, len(r.Checks))
	if err != nil {
		w.debugf("%s → %v", sent, err)
		return
	}
	got := "not confirmed"
	switch {
	case ans.Revoked:
		got = "revoked"
	case ans.Confirmed:
		got = "confirmed"
	}
	if len(ans.Relays) > 0 {
		got += "; relays " + strings.Join(ans.Relays, ", ")
	}
	if ans.WantedVersion != "" {
		got += "; wants " + ans.WantedVersion
	}
	w.debugf("%s → Ronja: %s", sent, got)
}

// backoffDelay is the wait after the n-th failure in a row: 10 s doubling to
// 5 minutes, drawn from its upper half so many outposts do not retry together.
func backoffDelay(n int) time.Duration {
	d := backoffFirst
	for i := 1; i < n && d < backoffMax; i++ {
		d *= 2
	}
	d = min(d, backoffMax)
	return d/2 + time.Duration(rand.Int64N(int64(d/2)+1))
}

func jitter(d time.Duration, frac float64) time.Duration {
	span := int64(float64(d) * frac)
	return d - time.Duration(span) + time.Duration(rand.Int64N(2*span+1))
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

func explainReportError(err error) string {
	var api *APIError
	if errors.As(err, &api) && api.Code == "bad_signature" {
		return "Ronja does not accept this outpost's key: an Admin linked the outpost again, or removed it. Install again with the new code."
	}
	return err.Error()
}

// selfUpdate is whether this worker takes the releases the server names: not
// when IT turned it off at install, nor in a development build.
func (w *Worker) selfUpdate() bool {
	return w.Versions != "" && !w.Config.NoSelfUpdate && update.IsRelease(Version)
}

func (w *Worker) failedVersion(now time.Time) string {
	if w.Versions == "" {
		return ""
	}
	return readFailed(w.Versions, now)
}

func (w *Worker) requested() bool {
	if w.Versions == "" || w.RequestPath == "" {
		return false
	}
	_, err := os.Stat(w.RequestPath)
	return err == nil
}

// update fetches version (the newest the server hands out, when "") through
// the server, checks its signature and checksum, and stages it for the
// supervisor, answering whether it did. Its outcome is left in st.Update. A
// release that arrives and fails its checks is recorded as failed, so the
// next report names it; one the server named that could not be fetched or
// staged is asked for again after w.retry's wait.
func (w *Worker) update(ctx context.Context, version string, st *State) bool {
	ctx, cancel := context.WithTimeout(ctx, downloadTimeout)
	defer cancel()
	note := func(failed bool, format string, args ...any) bool {
		st.Update = &UpdateNote{At: w.now(), Note: fmt.Sprintf(format, args...), Failed: failed}
		return false
	}
	// retryLater notes a failure that is not the release's own; IT's
	// request ("" version) is not held back.
	retryLater := func(format string, args ...any) bool {
		msg := fmt.Sprintf(format, args...)
		if version != "" {
			msg += fmt.Sprintf("; it is fetched again in %s at the earliest", w.retry.failed(version, w.now()))
		}
		return note(true, "%s", msg)
	}
	if err := os.MkdirAll(w.Versions, 0o755); err != nil {
		return retryLater("could not make %s: %v", w.Versions, err)
	}
	var (
		tmp string
		rel Release
		err error
	)
	if version == "" {
		tmp, rel, err = w.Releases.Download(ctx, Platform(), w.Versions)
	} else {
		tmp, rel, err = w.Releases.FetchRelease(ctx, w.Config.OutpostID, w.Keys.Outpost, version, Platform(), w.Versions)
	}
	var ref *refusedError
	switch {
	case errors.As(err, &ref):
		v := rel.Version
		if v == "" {
			v = version
		}
		if update.IsRelease(v) {
			_ = writeVersionFile(filepath.Join(w.Versions, failedFile), v)
		}
		return note(true, "refused %s: %v; %s runs on", orNewest(v), err, Version)
	case err != nil:
		return retryLater("could not fetch %s: %v; %s runs on", orNewest(version), err, Version)
	}
	if newer, ok := update.Compare(Version, rel.Version); version == "" && (!ok || !newer) {
		os.Remove(tmp)
		return note(false, "%s is the newest release; nothing to update", Version)
	}
	if err := stageRelease(w.Versions, rel, tmp); err != nil {
		os.Remove(tmp)
		return retryLater("could not stage %s: %v; %s runs on", rel.Version, err, Version)
	}
	if err := writeVersionFile(filepath.Join(w.Versions, nextFile), rel.Version); err != nil {
		return retryLater("could not hand %s to the supervisor: %v; %s runs on", rel.Version, err, Version)
	}
	note(false, "fetched %s and checked its signature; the supervisor tries it", rel.Version)
	return true
}

func orNewest(v string) string {
	if v == "" {
		return "the newest release"
	}
	return v
}
