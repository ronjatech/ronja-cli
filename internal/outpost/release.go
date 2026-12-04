package outpost

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/ronjatech/ronja-cli/internal/update"
)

// releaseSigningContext starts every message a release key signs, so a
// signature over checksums never verifies as anything else. The server
// (backend/lib/clirelease/releasekeys.go) and the signer (releasesign) use
// the same bytes.
const releaseSigningContext = "ronja-outpost-release-v1\n"

// ReleaseMessage is what a release signature covers: the context, then the
// checksums file (checksums.txt, or the MSI's .sha256) byte for byte.
func ReleaseMessage(checksums []byte) []byte {
	return append([]byte(releaseSigningContext), checksums...)
}

// Release is one release file as the server hands it out: its version, the
// name it has in the release, and the release's checksums with their
// detached signature.
type Release struct {
	Version   string `json:"version"`
	File      string `json:"file"`
	Checksums []byte `json:"checksums"`
	// Signature is base64 of the 64-byte ed25519 signature over
	// ReleaseMessage(Checksums).
	Signature string `json:"signature"`
}

// ErrNoReleaseKey is every verification's answer in a build whose release
// keys are placeholders.
var ErrNoReleaseKey = errors.New("this build of ronja-outpost trusts no release key, so it takes no update; install a release from Ronja")

// refusedError is a release that arrived and failed its checks. The worker
// reports its version as failed, so the server stops asking for it; a fetch
// that failed on the way is tried again at the next report instead.
type refusedError struct{ err error }

func (e *refusedError) Error() string { return e.err.Error() }
func (e *refusedError) Unwrap() error { return e.err }

func refused(format string, args ...any) error {
	return &refusedError{fmt.Errorf(format, args...)}
}

var (
	errNoSignature = errors.New("the signature is not base64 of a 64-byte ed25519 signature")
	errNotSigned   = errors.New("the signature is by no release key this build trusts")
)

// SignedBy answers which compiled-in release key, "primary" or "backup",
// signed checksums: sig is the .sig file, base64 of the 64-byte signature
// over ReleaseMessage(checksums). A build with placeholder keys answers
// ErrNoReleaseKey.
func SignedBy(checksums []byte, sig string) (string, error) {
	type named struct {
		name string
		key  ed25519.PublicKey
	}
	var keys []named
	for _, k := range []struct{ name, b64 string }{{"primary", releaseKeyPrimary}, {"backup", releaseKeyBackup}} {
		if b, err := base64.StdEncoding.DecodeString(strings.TrimSpace(k.b64)); err == nil && len(b) == ed25519.PublicKeySize {
			keys = append(keys, named{k.name, ed25519.PublicKey(b)})
		}
	}
	if len(keys) == 0 {
		return "", ErrNoReleaseKey
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(sig))
	if err != nil || len(raw) != ed25519.SignatureSize {
		return "", errNoSignature
	}
	msg := ReleaseMessage(checksums)
	for _, k := range keys {
		if ed25519.Verify(k.key, msg, raw) {
			return k.name, nil
		}
	}
	return "", errNotSigned
}

// ReleaseFile is a platform's file name in a release, as cli/.goreleaser.yaml
// names it: ronja-outpost_1.2.3_linux_amd64, ronja-outpost_1.2.3_windows_amd64.exe.
func ReleaseFile(version, platform string) string {
	ext := ""
	if strings.HasSuffix(platform, ".exe") {
		ext, platform = ".exe", strings.TrimSuffix(platform, ".exe")
	}
	return "ronja-outpost_" + strings.TrimPrefix(version, "v") + "_" + strings.ReplaceAll(platform, "-", "_") + ext
}

// expectedSum checks, in this order, that the checksums are signed by one of
// the compiled-in release keys and that they list r.File once, and answers
// its SHA-256. Every failure is a refusal.
func (r Release) expectedSum() (string, error) {
	switch _, err := SignedBy(r.Checksums, r.Signature); {
	case errors.Is(err, ErrNoReleaseKey):
		return "", &refusedError{ErrNoReleaseKey}
	case errors.Is(err, errNoSignature):
		return "", refused("release %s carries no signature; it is not taken", update.Safe(r.Version))
	case err != nil:
		return "", refused("release %s is not signed by a Ronja release key this outpost trusts; it is not taken", update.Safe(r.Version))
	}
	sum, err := update.ChecksumFor(r.Checksums, r.File)
	if err != nil {
		return "", refused("release %s's signed checksums do not list %s once: %v", update.Safe(r.Version), r.File, err)
	}
	return strings.ToLower(sum), nil
}

// verifyFile checks the release's signature, then the file at path against
// its signed checksum.
func (r Release) verifyFile(path string) error {
	want, err := r.expectedSum()
	if err != nil {
		return err
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return err
	}
	if hex.EncodeToString(h.Sum(nil)) != want {
		return refused("%s does not match its signed checksum; it is not taken", r.File)
	}
	return nil
}
