package main

import (
	"os/exec"
	"strings"
	"testing"
)

// The outpost's network (tailscale.com, WireGuard, gVisor) is several
// megabytes and many modules; ronja ships often to every agent's machine and
// must not carry it.
func TestDoesNotLinkTheOutpostNetwork(t *testing.T) {
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("no go toolchain on PATH; cannot resolve the dependency closure")
	}
	out, err := exec.Command("go", "list", "-deps", ".").CombinedOutput()
	if err != nil {
		t.Fatalf("go list -deps: %v\n%s", err, out)
	}
	for _, dep := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		for _, forbidden := range []string{"tailscale.com", "golang.zx2c4.com/wireguard", "gvisor.dev"} {
			if dep == forbidden || strings.HasPrefix(dep, forbidden+"/") {
				t.Errorf("ronja links %s; the outpost's network belongs to ronja-outpost alone", dep)
			}
		}
	}
}
