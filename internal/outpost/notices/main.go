// Command notices writes the third-party notices that ship with every
// ronja-outpost distribution (the .deb, the .rpm, the MSI and the release):
// the license files of each module ronja-outpost links on Linux and Windows,
// and the Go standard library's. Never released. Run from cli/:
//
//	go run ./internal/outpost/notices
//
// It rewrites packaging/outpost/THIRD_PARTY_NOTICES.txt; a test fails while
// the checked-in file differs from what it writes.
package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
)

// noticesPath is where the notices live, relative to the module root.
const noticesPath = "packaging/outpost/THIRD_PARTY_NOTICES.txt"

// platforms are those ronja-outpost is released for (.goreleaser.yaml).
var platforms = []string{"linux", "windows"}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "notices:", err)
		os.Exit(1)
	}
}

func run() error {
	root, err := moduleRoot()
	if err != nil {
		return err
	}
	b, err := generate(root)
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(root, noticesPath), b, 0o644)
}

func moduleRoot() (string, error) {
	out, err := exec.Command("go", "env", "GOMOD").Output()
	if err != nil {
		return "", fmt.Errorf("go env GOMOD: %w", err)
	}
	gomod := strings.TrimSpace(string(out))
	if gomod == "" || gomod == os.DevNull {
		return "", errors.New("run inside the cli module")
	}
	return filepath.Dir(gomod), nil
}

type module struct {
	Path    string
	Version string
	Dir     string
	Main    bool
	Replace *module
}

// generate is the notices for the module at root.
func generate(root string) ([]byte, error) {
	mods := map[string]module{}
	for _, goos := range platforms {
		cmd := exec.Command("go", "list", "-deps", "-json=Module,Standard", "./cmd/ronja-outpost")
		cmd.Dir = root
		cmd.Env = append(os.Environ(), "GOOS="+goos, "GOARCH=amd64", "CGO_ENABLED=0")
		cmd.Stderr = os.Stderr
		out, err := cmd.Output()
		if err != nil {
			return nil, fmt.Errorf("go list for %s: %w", goos, err)
		}
		dec := json.NewDecoder(bytes.NewReader(out))
		for {
			var pkg struct {
				Standard bool
				Module   *module
			}
			if err := dec.Decode(&pkg); err == io.EOF {
				break
			} else if err != nil {
				return nil, fmt.Errorf("read go list: %w", err)
			}
			if pkg.Standard || pkg.Module == nil || pkg.Module.Main {
				continue
			}
			m := *pkg.Module
			if m.Replace != nil {
				m = *m.Replace
			}
			mods[m.Path] = m
		}
	}
	paths := make([]string, 0, len(mods))
	for p := range mods {
		paths = append(paths, p)
	}
	slices.Sort(paths)

	var b bytes.Buffer
	b.WriteString("Third-party software in Ronja Outpost\n\n")
	b.WriteString("ronja-outpost is built with the Go standard library and the modules below.\n")
	b.WriteString("Each is listed with its version and its license and notice files.\n")
	b.WriteString("Written by `go run ./internal/outpost/notices` in cli/; do not edit.\n")

	goroot, err := exec.Command("go", "env", "GOROOT").Output()
	if err != nil {
		return nil, fmt.Errorf("go env GOROOT: %w", err)
	}
	if err := section(&b, "The Go standard library", strings.TrimSpace(string(goroot)), []string{"LICENSE"}); err != nil {
		return nil, err
	}
	for _, p := range paths {
		m := mods[p]
		if m.Dir == "" {
			return nil, fmt.Errorf("%s %s is not in the module cache; run go mod download", m.Path, m.Version)
		}
		names, err := licenseFiles(m.Dir)
		if err != nil {
			return nil, err
		}
		if len(names) == 0 {
			return nil, fmt.Errorf("%s %s has no LICENSE, COPYING or NOTICE file in %s; add its license by hand before shipping it", m.Path, m.Version, m.Dir)
		}
		if err := section(&b, m.Path+" "+m.Version, m.Dir, names); err != nil {
			return nil, err
		}
	}
	return b.Bytes(), nil
}

func licenseFiles(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, e := range entries {
		stem := strings.ToUpper(e.Name())
		if ext := filepath.Ext(stem); ext == ".TXT" || ext == ".MD" {
			stem = strings.TrimSuffix(stem, ext)
		}
		if !e.IsDir() && (stem == "LICENSE" || stem == "COPYING" || stem == "NOTICE") {
			names = append(names, e.Name())
		}
	}
	slices.Sort(names)
	return names, nil
}

func section(b *bytes.Buffer, title, dir string, names []string) error {
	fmt.Fprintf(b, "\n%s\n%s\n", strings.Repeat("=", 80), title)
	for _, name := range names {
		text, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			return err
		}
		text = bytes.ReplaceAll(text, []byte("\r\n"), []byte("\n"))
		fmt.Fprintf(b, "%s\n%s:\n\n%s\n", strings.Repeat("-", 80), name, bytes.TrimRight(text, " \t\n"))
	}
	return nil
}
