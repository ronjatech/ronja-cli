package outpost

import (
	"bufio"
	"bytes"
	"fmt"
	"os/exec"
	"strings"
	"syscall"
)

// osMachineID is the Mac's hardware UUID, which survives reinstalls of
// macOS and is never stored, so a folder copied to another Mac does not open.
func osMachineID() (string, error) {
	out, err := exec.Command("/usr/sbin/ioreg", "-rd1", "-c", "IOPlatformExpertDevice").Output()
	if err != nil {
		return "", fmt.Errorf("read this Mac's hardware id with ioreg: %w", err)
	}
	sc := bufio.NewScanner(bytes.NewReader(out))
	for sc.Scan() {
		k, v, ok := strings.Cut(sc.Text(), "=")
		if ok && strings.TrimSpace(k) == `"IOPlatformUUID"` {
			if id := strings.Trim(strings.TrimSpace(v), `"`); id != "" {
				return id, nil
			}
		}
	}
	return "", fmt.Errorf("ioreg names no IOPlatformUUID for this Mac")
}

func osSystem() string {
	v, err := syscall.Sysctl("kern.osproductversion")
	if err != nil || v == "" {
		return "macOS"
	}
	return "macOS " + v
}
