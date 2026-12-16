package main

import (
	"crypto/ed25519"
	"encoding/base64"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ronjatech/ronja-cli/internal/outpost"
)

func TestGenkeyNeverStartsWithASlash(t *testing.T) {
	for range 2000 {
		pub, seed, err := newKey()
		if err != nil {
			t.Fatal(err)
		}
		for _, half := range []string{pub, seed} {
			if strings.HasPrefix(half, "/") {
				t.Fatalf("newKey returned a half that starts with a slash: %s", half)
			}
		}
	}
}

func TestGenkeyPrintsAKeySignAccepts(t *testing.T) {
	out := stdoutOf(t, []string{"genkey"})
	lines := strings.Split(out, "\n")
	if len(lines) < 7 {
		t.Fatalf("genkey printed fewer than 7 lines:\n%s", out)
	}
	trim := func(s string) string { return strings.Trim(s, " \r") }
	pub, err := base64.StdEncoding.DecodeString(trim(lines[2]))
	if err != nil || len(pub) != ed25519.PublicKeySize {
		t.Fatalf("line 3 is not a public half: %q", lines[2])
	}
	t.Setenv(keyEnv, trim(lines[6]))

	f := filepath.Join(t.TempDir(), "checksums.txt")
	body := []byte("abc  ronja-outpost_0.0.2_windows_amd64.exe\n")
	if err := os.WriteFile(f, body, 0o644); err != nil {
		t.Fatal(err)
	}
	stdoutOf(t, []string{"sign", f})

	enc, err := os.ReadFile(f + ".sig")
	if err != nil {
		t.Fatal(err)
	}
	sig, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(enc)))
	if err != nil {
		t.Fatal(err)
	}
	if !ed25519.Verify(pub, outpost.ReleaseMessage(body), sig) {
		t.Fatal("the signature made with line 7 does not verify with line 3")
	}
}

// stdoutOf reads the pipe only after run returns, so run's output must fit in
// the pipe's buffer: a few lines here.
func stdoutOf(t *testing.T, args []string) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	orig := os.Stdout
	os.Stdout = w
	runErr := run(args)
	os.Stdout = orig
	w.Close()
	out, err := io.ReadAll(r)
	r.Close()
	if err != nil {
		t.Fatal(err)
	}
	if runErr != nil {
		t.Fatalf("run %v: %v", args, runErr)
	}
	return string(out)
}
