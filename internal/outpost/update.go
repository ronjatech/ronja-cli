package outpost

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/ronjatech/ronja-cli/internal/update"
)

// The headers the server's download and release routes name a release in
// (backend/api/v2/outpost/download.go). The checksums travel base64.
const (
	headerReleaseVersion   = "X-Ronja-Outpost-Version"
	headerReleaseChecksums = "X-Ronja-Outpost-Checksums"
	headerReleaseSignature = "X-Ronja-Outpost-Signature"
)

const (
	maxBinary = 100 << 20
	minBinary = 1 << 20
)

// Platform is this build's name on the server's download and release routes.
func Platform() string {
	if runtime.GOOS == "windows" {
		return "windows-" + runtime.GOARCH + ".exe"
	}
	return runtime.GOOS + "-" + runtime.GOARCH
}

// Download fetches the release the server hands out to anyone (its newest)
// for platform into a new file in dir. Like FetchRelease, it keeps the file
// only once the release's checksums verify with a compiled-in release key and
// the file matches its signed checksum.
func (c *Client) Download(ctx context.Context, platform, dir string) (string, Release, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.routeURL("/api/v2/outpost/download/"+url.PathEscape(platform)), nil)
	if err != nil {
		return "", Release{}, err
	}
	return c.fetchRelease(req, platform, "", dir)
}

// FetchRelease fetches version for platform through the outpost's own release
// route, signed with its key as a report is, into a new file in dir, checked
// as Download checks it.
func (c *Client) FetchRelease(ctx context.Context, outpostID string, key ed25519.PrivateKey, version, platform, dir string) (string, Release, error) {
	path := "/api/v2/outpost/release/" + url.PathEscape(version) + "/" + url.PathEscape(platform)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.routeURL(path), nil)
	if err != nil {
		return "", Release{}, err
	}
	signRequest(req, key, outpostID, nil, c.now())
	return c.fetchRelease(req, platform, version, dir)
}

func (c *Client) routeURL(path string) string {
	u := *c.base
	u.Path = strings.TrimRight(c.base.Path, "/") + path
	return u.String()
}

// fetchRelease checks the release's signature before it reads the body, and
// the body against the signed checksum before it keeps it. A refusal answers
// a *refusedError with the release's version, when the server named one.
func (c *Client) fetchRelease(req *http.Request, platform, want, dir string) (string, Release, error) {
	req.Header.Set("User-Agent", "ronja-outpost/"+Version)
	resp, err := c.http.Do(req)
	if err != nil {
		return "", Release{}, fmt.Errorf("reach %s: %w", c.base.Host, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
		return "", Release{}, fmt.Errorf("fetch the release: HTTP %d: %s", resp.StatusCode, update.Safe(strings.TrimSpace(string(b))))
	}
	rel := Release{Version: resp.Header.Get(headerReleaseVersion), Signature: resp.Header.Get(headerReleaseSignature)}
	if !update.IsRelease(rel.Version) {
		return "", Release{}, refused("the server named no release version (%s)", update.Safe(rel.Version))
	}
	if want != "" && rel.Version != want {
		return "", rel, refused("the server sent release %s when %s was asked for", update.Safe(rel.Version), want)
	}
	rel.File = ReleaseFile(rel.Version, platform)
	if rel.Checksums, err = base64.StdEncoding.DecodeString(resp.Header.Get(headerReleaseChecksums)); err != nil || len(rel.Checksums) == 0 {
		return "", rel, refused("the server sent release %s without its checksums", rel.Version)
	}
	sum, err := rel.expectedSum()
	if err != nil {
		return "", rel, err
	}
	f, err := os.CreateTemp(dir, ".ronja-outpost-update-*")
	if err != nil {
		return "", rel, err
	}
	name := f.Name()
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(f, h), io.LimitReader(resp.Body, maxBinary+1))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	switch {
	case err != nil:
	case n > maxBinary:
		err = refused("release %s is larger than %d MiB", rel.Version, maxBinary>>20)
	case n < minBinary:
		err = refused("release %s is too small to be the program", rel.Version)
	case hex.EncodeToString(h.Sum(nil)) != sum:
		err = refused("%s does not match its signed checksum; nothing was changed", rel.File)
	}
	if err != nil {
		os.Remove(name)
		return "", rel, err
	}
	if err := os.Chmod(name, 0o755); err != nil && !isWindows {
		os.Remove(name)
		return "", rel, err
	}
	return name, rel, nil
}

// Update is `ronja-outpost update`, for IT that turned self-update off. It
// does not swap anything itself: it leaves a request for the running worker,
// restarts the service, and waits. The worker fetches the newest release,
// checks it and stages it, and the supervisor tries it and keeps it only if
// it reports within 2 minutes, exactly as for an update the server names.
func Update(ctx context.Context, out io.Writer) error {
	if err := requireAdmin(); err != nil {
		return err
	}
	p := DefaultPaths()
	if _, err := LoadConfig(p); err != nil {
		return err
	}
	if !update.IsRelease(Version) {
		return fmt.Errorf("this is a development build (%s); install a release instead", Version)
	}
	return requestUpdate(ctx, out, p, osService(), time.Now, sleepCtx)
}

// updateWait bounds how long update waits for the worker's first report, a
// fetch, a trial and a return.
const updateWait = reportTimeout + downloadTimeout + TrialWindow + time.Minute

func requestUpdate(ctx context.Context, out io.Writer, p Paths, svc service, now func() time.Time, sleep func(context.Context, time.Duration) bool) error {
	if LoadState(p.State).Revoked {
		return ErrRevoked
	}
	// Read whichever version wrote it: this program may not be the
	// installed one.
	before := readUpdateState(p.Versions)
	keyOwner, _, err := svc.owners()
	if err != nil {
		return err
	}
	if err := writeFileAtomic(p.UpdateRequest, []byte(now().UTC().Format(time.RFC3339)+"\n"), 0o644, keyOwner); err != nil {
		return fmt.Errorf("leave the update request for the service: %w", err)
	}
	if err := svc.stop(); err != nil {
		return err
	}
	if err := svc.start(); err != nil {
		return err
	}
	fmt.Fprintf(out, "Asked the outpost service for the newest release; waiting for it to fetch, check and try it (up to %s)…\n", updateWait)
	deadline := now().Add(updateWait)
	for {
		_, reqErr := os.Stat(p.UpdateRequest)
		if errors.Is(reqErr, os.ErrNotExist) && readVersionFile(filepath.Join(p.Versions, nextFile)) == "" && readUpdateState(p.Versions).Trial == "" {
			break
		}
		if now().After(deadline) {
			return fmt.Errorf("the update has not finished within %s; see ronja-outpost status", updateWait)
		}
		if !sleep(ctx, time.Second) {
			return ctx.Err()
		}
	}
	if LoadState(p.State).Revoked {
		return ErrRevoked
	}
	after := readUpdateState(p.Versions)
	switch {
	case after.running() != before.running():
		fmt.Fprintf(out, "Updated Ronja Outpost from %s to %s; it reported within %s.\n", before.running(), after.running(), TrialWindow)
	case !after.At.Equal(before.At) && after.Note != "":
		return fmt.Errorf("the update did not take: %s", after.Note)
	default:
		n := LoadState(p.State).Update
		switch {
		case n == nil:
			return errors.New("the service answered nothing; see ronja-outpost status")
		case n.Failed:
			return fmt.Errorf("the update did not take: %s", n.Note)
		}
		fmt.Fprintf(out, "Ronja Outpost: %s.\n", n.Note)
	}
	return nil
}
