package outpost

import (
	"context"
	"net"
	"net/netip"
	"strconv"
	"sync"
	"time"
)

// Check is whether one listed address and port answered (routpost.Check).
type Check struct {
	Range    string `json:"range"`
	Port     int    `json:"port,omitempty"`
	Protocol string `json:"protocol,omitempty"`
	Answers  bool   `json:"answers"`
}

const (
	checkTimeout  = 3 * time.Second
	maxChecks     = 64
	checkParallel = 16
)

// dialer is the TCP dial a check makes; a test replaces it.
var dialer = func(ctx context.Context, addr string) (net.Conn, error) {
	var d net.Dialer
	return d.DialContext(ctx, "tcp", addr)
}

// RunChecks connects to every listed single address on each of its TCP ports
// and says whether it answered within a few seconds. Whole ranges, UDP and an
// entry with no ports are skipped: a check stays cheap, and a UDP service
// need not answer an empty datagram.
func RunChecks(ctx context.Context, r Reach) []Check {
	var out []Check
	for _, rg := range r.Ranges {
		p, err := netip.ParsePrefix(rg.CIDR)
		if err != nil || !p.IsSingleIP() || rg.Protocol == "udp" {
			continue
		}
		for _, port := range rg.Ports {
			if len(out) == maxChecks {
				break
			}
			out = append(out, Check{Range: rg.CIDR, Port: port, Protocol: "tcp"})
		}
	}
	var wg sync.WaitGroup
	sem := make(chan struct{}, checkParallel)
	for i := range out {
		wg.Add(1)
		sem <- struct{}{}
		go func(c *Check) {
			defer func() { <-sem; wg.Done() }()
			p := netip.MustParsePrefix(c.Range)
			cctx, cancel := context.WithTimeout(ctx, checkTimeout)
			defer cancel()
			conn, err := dialer(cctx, net.JoinHostPort(p.Addr().String(), strconv.Itoa(c.Port)))
			if err == nil {
				conn.Close()
				c.Answers = true
			}
		}(&out[i])
	}
	wg.Wait()
	return out
}
