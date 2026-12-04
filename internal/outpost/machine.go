package outpost

import (
	"net"
	"net/url"
	"os"
	"time"
)

// machineID reads the machine's id from the OS. It is read at every start
// and never stored with the key; a test replaces it.
var machineID = osMachineID

// machineInfo is the machine as the link describes it for an Admin to confirm.
type machineInfo struct {
	Name      string `json:"name"`
	Address   string `json:"address,omitempty"`
	System    string `json:"system,omitempty"`
	MachineID string `json:"machineId"`
}

func describeMachine(serverURL, id string) machineInfo {
	name, _ := os.Hostname()
	return machineInfo{Name: name, Address: outboundAddress(serverURL), System: osSystem(), MachineID: id}
}

// outboundAddress is the local address the machine would use toward the
// server, which is the one an Admin recognises. A UDP "dial" sends nothing.
func outboundAddress(serverURL string) string {
	u, err := url.Parse(serverURL)
	if err != nil || u.Hostname() == "" {
		return ""
	}
	port := u.Port()
	if port == "" {
		port = "443"
	}
	conn, err := net.DialTimeout("udp", net.JoinHostPort(u.Hostname(), port), 2*time.Second)
	if err != nil {
		return ""
	}
	defer conn.Close()
	if a, ok := conn.LocalAddr().(*net.UDPAddr); ok && !a.IP.IsLoopback() {
		return a.IP.String()
	}
	return ""
}
