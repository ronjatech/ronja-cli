// Command releasesign is the release tooling around Ronja's outpost release
// signing keys (cli/internal/outpost/releasekeys.go). Never released.
//
// The production keys live in AWS KMS and are used only by
// cli/packaging/sign-release.sh, which calls message and verify:
//
//	go run ./internal/outpost/releasesign message <file>
//
// writes the bytes a release signature covers for <file> to stdout.
//
//	go run ./internal/outpost/releasesign verify <file>…
//
// checks each <file>.sig against the release keys compiled into this build
// and names the one that signed it, or fails.
//
// genkey and sign make and use a throwaway key, for tests and local
// rehearsals only:
//
//	go run ./internal/outpost/releasesign genkey
//
// prints a key pair, writing nothing to disk: the public half to stamp into a
// test build with -ldflags -X, the private half for RELEASESIGN_KEY.
// .github/workflows/cli_test.yml reads them from lines 3 and 7. Neither half
// starts with "/", which Git Bash would rewrite into a Windows path.
//
//	RELEASESIGN_KEY=… go run ./internal/outpost/releasesign sign <file>…
//
// writes <file>.sig beside each file.
package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/ronjatech/ronja-cli/internal/outpost"
)

const keyEnv = "RELEASESIGN_KEY"

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "releasesign:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: releasesign message <file> | verify <file>… | genkey | sign <file>…")
	}
	switch args[0] {
	case "message":
		if len(args) != 2 {
			return errors.New("message: name one file")
		}
		b, err := os.ReadFile(args[1])
		if err != nil {
			return err
		}
		_, err = os.Stdout.Write(outpost.ReleaseMessage(b))
		return err
	case "verify":
		if len(args) < 2 {
			return errors.New("verify: name the signed files")
		}
		for _, name := range args[1:] {
			b, err := os.ReadFile(name)
			if err != nil {
				return err
			}
			sig, err := os.ReadFile(name + ".sig")
			if err != nil {
				return err
			}
			key, err := outpost.SignedBy(b, string(sig))
			if err != nil {
				return fmt.Errorf("%s.sig: %w", name, err)
			}
			fmt.Printf("%s.sig verifies with the %s release key.\n", name, key)
		}
		return nil
	case "genkey":
		pub, seed, err := newKey()
		if err != nil {
			return err
		}
		fmt.Printf("Public half, for a test build's -ldflags -X:\n\n  %s\n\n", pub)
		fmt.Printf("Private half, for %s in tests and rehearsals only (the production keys live in AWS KMS):\n\n  %s\n", keyEnv, seed)
		return nil
	case "sign":
		if len(args) < 2 {
			return errors.New("sign: name the files to sign")
		}
		seed, err := base64.StdEncoding.DecodeString(strings.TrimSpace(os.Getenv(keyEnv)))
		if err != nil || len(seed) != ed25519.SeedSize {
			return fmt.Errorf("%s holds no private half that genkey printed", keyEnv)
		}
		key := ed25519.NewKeyFromSeed(seed)
		for _, name := range args[1:] {
			b, err := os.ReadFile(name)
			if err != nil {
				return err
			}
			sig := ed25519.Sign(key, outpost.ReleaseMessage(b))
			if err := os.WriteFile(name+".sig", []byte(base64.StdEncoding.EncodeToString(sig)+"\n"), 0o644); err != nil {
				return err
			}
			fmt.Printf("Signed %s with the key whose public half is %s.\n", name, base64.StdEncoding.EncodeToString(key.Public().(ed25519.PublicKey)))
		}
		return nil
	}
	return fmt.Errorf("%q: the commands are message, verify, genkey and sign", args[0])
}

// Git Bash rewrites a value, or the part of one after an "=", that starts
// with "/" into a Windows path when it hands it to a Windows program, as
// cli_test.yml's outpost-windows job does with both halves.
func newKey() (pub, seed string, err error) {
	for {
		pk, sk, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			return "", "", err
		}
		pub, seed = base64.StdEncoding.EncodeToString(pk), base64.StdEncoding.EncodeToString(sk.Seed())
		if !strings.HasPrefix(pub, "/") && !strings.HasPrefix(seed, "/") {
			return pub, seed, nil
		}
	}
}
