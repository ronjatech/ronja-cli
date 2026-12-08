package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
)

func TestTheNoticesAreCurrent(t *testing.T) {
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("no go toolchain on PATH; cannot list ronja-outpost's modules")
	}
	root, err := moduleRoot()
	if err != nil {
		t.Fatal(err)
	}
	want, err := generate(root)
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(root, noticesPath))
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("%s is not what ronja-outpost's modules say now (%v); run `go run ./internal/outpost/notices` in cli/ and commit the result", noticesPath, err)
	}
}

func TestOnlyLicenseFilesAreNotices(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"LICENSE", "COPYING.txt", "NOTICE.md", "license_test.go", "LICENSE.go", "NOTICE.html"} {
		if err := os.WriteFile(filepath.Join(dir, name), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	got, err := licenseFiles(dir)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"COPYING.txt", "LICENSE", "NOTICE.md"}; !slices.Equal(got, want) {
		t.Fatalf("license files %v, want %v", got, want)
	}
}
