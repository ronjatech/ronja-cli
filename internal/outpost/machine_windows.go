package outpost

import (
	"fmt"
	"strings"

	"golang.org/x/sys/windows/registry"
)

// osMachineID is Windows' install id, which survives reboots, moves of a
// virtual machine and restores from backup.
func osMachineID() (string, error) {
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, `SOFTWARE\Microsoft\Cryptography`, registry.QUERY_VALUE|registry.WOW64_64KEY)
	if err != nil {
		return "", fmt.Errorf("read this machine's id: %w", err)
	}
	defer k.Close()
	id, _, err := k.GetStringValue("MachineGuid")
	if err != nil || strings.TrimSpace(id) == "" {
		return "", fmt.Errorf("read this machine's id (MachineGuid): %v", err)
	}
	return strings.TrimSpace(id), nil
}

func osSystem() string {
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, `SOFTWARE\Microsoft\Windows NT\CurrentVersion`, registry.QUERY_VALUE|registry.WOW64_64KEY)
	if err != nil {
		return "Windows"
	}
	defer k.Close()
	name, _, _ := k.GetStringValue("ProductName")
	build, _, _ := k.GetStringValue("CurrentBuild")
	if name == "" {
		name = "Windows"
	}
	if build != "" {
		return name + " (build " + build + ")"
	}
	return name
}
