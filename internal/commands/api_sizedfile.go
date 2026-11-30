package commands

import (
	"errors"
	"fmt"
	"io"
	"os"
)

// sizedFile is a file cut at the size measured when the request was built,
// which is its Content-Length. Go's client reads past Content-Length to check
// for leftovers, and whether that read sees growth depends on timing: it either
// fails the request after the instance already has all of it, losing the
// answer, or passes. With the cut, the probe in Read catches growth before the
// last bytes go out, checkFilesUnchanged catches growth after them and a
// same-size rewrite, and explainBodySizeChange names an HTTP/1.1 shrink; the
// cases are in cli/README.md ("Stat-then-send is a window").
//
// It holds the file rather than embedding it: an embedded *os.File would hand
// net/http WriteTo and ReadFrom paths that read straight past the cut.
type sizedFile struct {
	file *os.File
	path string
	size int64
	left int64
}

// newSizedFile relies on size >= 1: the probe runs only after a read that
// returned bytes, so a 0-byte cut would never probe. classifyBodyPath keeps
// that true by reading a regular file measured at 0 bytes into memory instead.
func newSizedFile(file *os.File, path string, size int64) *sizedFile {
	return &sizedFile{file: file, path: path, size: size, left: size}
}

func (s *sizedFile) Read(p []byte) (int, error) {
	if s.left <= 0 {
		return 0, io.EOF
	}
	if int64(len(p)) > s.left {
		p = p[:s.left]
	}
	n, err := s.file.Read(p)
	s.left -= int64(n)
	if s.left == 0 && n > 0 {
		// After the final read, so growth up to the moment the last bytes would
		// be handed over is caught; ReadAt leaves the file position alone.
		var b [1]byte
		m, probeErr := s.file.ReadAt(b[:], s.size)
		if m > 0 {
			return 0, s.grew()
		}
		if probeErr != nil && !errors.Is(probeErr, io.EOF) {
			// Unchecked is not unchanged: the last bytes stay withheld.
			return 0, fmt.Errorf("could not check whether %s grew while it was being sent: %w", s.path, probeErr)
		}
	}
	return n, err
}

func (s *sizedFile) Close() error { return s.file.Close() }

func (s *sizedFile) grew() *fileGrewError {
	e := &fileGrewError{path: s.path, size: s.size}
	if fi, err := s.file.Stat(); err == nil {
		e.now = fi.Size()
	}
	return e
}

// fileGrewError is a request stopped because a file grew before its last bytes
// went out. Its message is the whole report: send returns it without the
// transport's wrapping.
type fileGrewError struct {
	path string
	size int64
	// now is what a stat found at the stop; zero when the stat failed.
	now int64
}

func (e *fileGrewError) Error() string {
	sizes := ""
	if e.now > e.size {
		sizes = fmt.Sprintf(" (%d → %d bytes)", e.size, e.now)
	}
	return fmt.Sprintf("%s grew while it was being sent%s — the CLI stopped this attempt before its last bytes went out, so the instance did not receive it complete; send it again once the file is complete",
		e.path, sizes)
}
